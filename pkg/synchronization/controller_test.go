package synchronization

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutagen-io/mutagen/pkg/encoding"
	"github.com/mutagen-io/mutagen/pkg/remote"
	"github.com/mutagen-io/mutagen/pkg/state"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
	"github.com/mutagen-io/mutagen/pkg/synchronization/rsync"
)

// TODO: Implement tests for the remaining controller behavior.

const (
	// testingControllerTimeout is the maximum amount of time that controller
	// tests will wait for the synchronization loop.
	testingControllerTimeout = 30 * time.Second
	// testingFileRules is a name for a file that provides ignore rules.
	testingFileRules = ".gitignore"
)

// testingFile is a file entry with arbitrary content.
var testingFile = &core.Entry{Kind: core.EntryKind_File, Digest: []byte{1}}

// testingEndpoint is an in-memory implementation of Endpoint, which reflects
// the essentials of Git mode: once its root has a rule file, certain entries in
// the root are untracked. Rule files at other locations have no effect on it.
type testingEndpoint struct {
	// polling receives a value each time the synchronization loop polls, which
	// means that it has finished performing synchronization cycles.
	polling chan struct{}
	// wake causes the current poll operation to return.
	wake chan struct{}
	// lock serializes access to the fields below.
	lock sync.Mutex
	// rootMissing indicates that the root doesn't exist, in which case contents
	// should be empty.
	rootMissing bool
	// contents are the contents of the root.
	contents map[string]*core.Entry
	// ruleTargets are the names of entries that are untracked if the root has a
	// rule file.
	ruleTargets []string
	// excluded are the names of entries that are untracked regardless, as if
	// the endpoint's own exclude file, which isn't synchronized, ignored them.
	excluded []string
	// warnings are the warnings to include in snapshots.
	warnings []*core.Problem
	// failing indicates that transitions for rule files in the root should
	// fail.
	failing bool
	// scans is the number of scans.
	scans int
	// fullScans is the number of scans that were requested to be full.
	fullScans int
	// staged are the paths that have been staged, sorted, in each of the
	// staging operations that have been performed. A synchronization cycle
	// performs at most one such operation on an endpoint, and only if it needs
	// to stage.
	staged [][]string
	// transitioned are the paths at which transitions were attempted, sorted,
	// in each of the transition operations that have been performed. A
	// synchronization cycle performs at most one such operation on an endpoint,
	// and only if it has transitions.
	transitioned [][]string
	// populations maps paths to the results of the transitions that populate
	// submodules at them, which are what clones contain, rather than what was
	// requested. A nil result is a failed population, which yields the old
	// content. Transitions for other paths yield what was requested.
	populations map[string]*core.Entry
	// seeds are the populations that the endpoint reports in its snapshots
	// (see core.Snapshot.Seeds). Like an endpoint's records of populations,
	// each is discarded by the first scan that receives its seed.
	seeds map[string]*core.Entry
	// scanSeeds are the seeds that each scan has received, sorted.
	scanSeeds [][]string
	// repository is the repository at the root, which snapshots report.
	repository *core.Repository
	// commits maps the commits that the endpoint's repository has to their
	// parents (with an empty parent for a commit without one), in their string
	// forms. They determine the outcomes of fast-forwards, and the endpoint
	// receives a pack (which consists of the history of the target commit)
	// for an action whose target commit isn't among them.
	commits map[string]string
	// supplyProblem is the problem that prevents the endpoint from supplying
	// objects, if any.
	supplyProblem string
	// repositoryFailure is the problem with which repository actions fail on
	// the endpoint, if any.
	repositoryFailure string
	// repositoryActions are the repository actions that have been applied to
	// the endpoint.
	repositoryActions []*core.RepositoryAction
	// repositoryActionScans are the numbers of scans that had been performed
	// when each repository action was applied.
	repositoryActionScans []int
	// packs is the number of packs that the endpoint has received.
	packs int
	// branches maps the branches of the repository to their commits, in their
	// string forms, without the one that HEAD refers to, which snapshots report
	// along with them.
	branches map[string]string
	// branchActions are the branch actions that have been applied to the
	// endpoint.
	branchActions []*core.RepositoryBranchAction
	// branchError is the error with which branch actions fail, if any.
	branchError error
}

// newTestingEndpoint creates a new testing endpoint with the specified
// contents.
func newTestingEndpoint(contents map[string]*core.Entry, ruleTargets ...string) *testingEndpoint {
	if contents == nil {
		contents = make(map[string]*core.Entry)
	}
	return &testingEndpoint{
		polling:     make(chan struct{}, 1024),
		wake:        make(chan struct{}),
		contents:    contents,
		ruleTargets: ruleTargets,
	}
}

// Poll implements Endpoint.Poll.
func (e *testingEndpoint) Poll(ctx context.Context) error {
	e.polling <- struct{}{}
	select {
	case <-ctx.Done():
	case <-e.wake:
	}
	return nil
}

// Scan implements Endpoint.Scan.
func (e *testingEndpoint) Scan(_ context.Context, _ *core.Entry, submodules map[string]*core.Entry, full bool) (*core.Snapshot, error, bool) {
	e.lock.Lock()
	defer e.lock.Unlock()
	e.scans++
	if full {
		e.fullScans++
	}
	var seeds []string
	for _, link := range submodules {
		if link.Seed != "" {
			seeds = append(seeds, link.Seed)
		}
	}
	e.scanSeeds = append(e.scanSeeds, slices.Sorted(slices.Values(seeds)))
	for path, population := range e.seeds {
		if slices.Contains(seeds, population.Contents[core.GitLinkName].Seed) {
			delete(e.seeds, path)
		}
	}
	if e.rootMissing {
		return &core.Snapshot{Warnings: e.warnings}, nil, false
	}
	contents := make(map[string]*core.Entry, len(e.contents))
	for name, entry := range e.contents {
		contents[name] = entry
		if e.contents[testingFileRules] != nil && slices.Contains(e.ruleTargets, name) {
			contents[name] = &core.Entry{Kind: core.EntryKind_Untracked}
		} else if slices.Contains(e.excluded, name) {
			contents[name] = &core.Entry{Kind: core.EntryKind_Untracked}
		}
	}
	var reported map[string]*core.Entry
	if len(e.seeds) > 0 {
		reported = maps.Clone(e.seeds)
	}
	return &core.Snapshot{
		Content:    &core.Entry{Kind: core.EntryKind_Directory, Contents: contents},
		Warnings:   e.warnings,
		Seeds:      reported,
		Repository: e.repository,
		Branches:   e.listBranches(),
	}, nil, false
}

// listBranches lists the branches of the endpoint's repository for a snapshot.
// The lock must be held.
func (e *testingEndpoint) listBranches() []*core.RepositoryBranch {
	if e.repository == nil || e.repository.Unavailable != "" {
		return nil
	}
	commits := maps.Clone(e.branches)
	if commits == nil {
		commits = make(map[string]string)
	}
	if e.repository.Branch != "" && len(e.repository.Commit) > 0 && !e.repository.BranchIgnored {
		commits[e.repository.Branch] = string(e.repository.Commit)
	}
	var branches []*core.RepositoryBranch
	for _, name := range slices.Sorted(maps.Keys(commits)) {
		branches = append(branches, &core.RepositoryBranch{Name: name, Commit: []byte(commits[name])})
	}
	return branches
}

// Stage implements Endpoint.Stage. It behaves as if all files were available.
func (e *testingEndpoint) Stage(paths []string, _ [][]byte) ([]string, []*rsync.Signature, rsync.Receiver, error) {
	e.lock.Lock()
	defer e.lock.Unlock()
	e.staged = append(e.staged, slices.Sorted(slices.Values(paths)))
	return nil, nil, nil, nil
}

// Supply implements Endpoint.Supply.
func (e *testingEndpoint) Supply(_ []string, _ []*rsync.Signature, _ rsync.Receiver) error {
	return nil
}

// Transition implements Endpoint.Transition.
func (e *testingEndpoint) Transition(_ context.Context, transitions []*core.Change) ([]*core.Entry, []*core.Problem, bool, error) {
	e.lock.Lock()
	defer e.lock.Unlock()
	results := make([]*core.Entry, len(transitions))
	var problems []*core.Problem
	var transitioned []string
	for t, transition := range transitions {
		transitioned = append(transitioned, transition.Path)
		if e.failing && transition.Path == testingFileRules {
			results[t] = transition.Old
			problems = append(problems, &core.Problem{Path: transition.Path, Error: "unable to write"})
			continue
		}
		results[t] = transition.New
		if population, ok := e.populations[transition.Path]; ok && transition.New.IsSubmodule() {
			results[t] = population
			if population == nil {
				results[t] = transition.Old
			}
		}
		var root *core.Entry
		if !e.rootMissing {
			root = &core.Entry{Kind: core.EntryKind_Directory, Contents: e.contents}
		}
		root, err := core.Apply(root, []*core.Change{{Path: transition.Path, New: results[t]}})
		if err != nil {
			return nil, nil, false, err
		}
		e.rootMissing = root == nil
		e.contents = make(map[string]*core.Entry)
		for name, entry := range root.GetContents() {
			e.contents[name] = entry
		}
	}
	e.transitioned = append(e.transitioned, slices.Sorted(slices.Values(transitioned)))
	return results, problems, false, nil
}

// testingCommitSize is the size of commit identifiers in testing endpoints.
const testingCommitSize = 20

// testingCommit creates a commit identifier for a testing endpoint from a
// non-zero number.
func testingCommit(number byte) []byte {
	return bytes.Repeat([]byte{number}, testingCommitSize)
}

// testingCommits creates the commits of a testing endpoint from the numbers of
// commits (see testingCommit) and their parents, which are zero for commits
// without a parent.
func testingCommits(parents map[byte]byte) map[string]string {
	commits := make(map[string]string, len(parents))
	for commit, parent := range parents {
		commits[string(testingCommit(commit))] = ""
		if parent != 0 {
			commits[string(testingCommit(commit))] = string(testingCommit(parent))
		}
	}
	return commits
}

// testingRepositoryAt creates a repository with the specified branch and commit
// (see testingCommit).
func testingRepositoryAt(branch string, commit byte) *core.Repository {
	return &core.Repository{Commit: testingCommit(commit), Branch: branch}
}

// contains determines whether or not a commit's history contains another
// commit. The lock must be held.
func (e *testingEndpoint) contains(descendant, ancestor string) bool {
	for commit := descendant; commit != ""; commit = e.commits[commit] {
		if commit == ancestor {
			return true
		}
	}
	return false
}

// testingRepositoryReceiver implements RepositoryReceiver for testingEndpoint.
// Packs consist of pairs of commits and their parents, with zeroed parents for
// commits without one.
type testingRepositoryReceiver struct {
	// endpoint is the endpoint receiving the pack.
	endpoint *testingEndpoint
	// pack is the pack data received so far.
	pack []byte
}

// Receive implements RepositoryReceiver.Receive.
func (r *testingRepositoryReceiver) Receive(data []byte) error {
	r.pack = append(r.pack, data...)
	return nil
}

// Finish implements RepositoryReceiver.Finish.
func (r *testingRepositoryReceiver) Finish(problem string) error {
	if problem != "" {
		return nil
	} else if len(r.pack)%(2*testingCommitSize) != 0 {
		return errors.New("invalid pack")
	}
	r.endpoint.lock.Lock()
	defer r.endpoint.lock.Unlock()
	for len(r.pack) > 0 {
		commit, parent := string(r.pack[:testingCommitSize]), string(r.pack[testingCommitSize:2*testingCommitSize])
		if parent == string(make([]byte, testingCommitSize)) {
			parent = ""
		}
		r.endpoint.commits[commit] = parent
		r.pack = r.pack[2*testingCommitSize:]
	}
	r.endpoint.packs++
	return nil
}

// StageRepository implements Endpoint.StageRepository.
func (e *testingEndpoint) StageRepository(_ context.Context, action *core.RepositoryAction) ([][]byte, RepositoryReceiver, error) {
	e.lock.Lock()
	defer e.lock.Unlock()
	if _, ok := e.commits[string(action.Target.Commit)]; ok {
		return nil, nil, nil
	} else if e.commits == nil {
		e.commits = make(map[string]string)
	}
	var haves [][]byte
	if commit := e.repository.GetCommit(); len(commit) > 0 {
		haves = append(haves, commit)
	}
	return haves, &testingRepositoryReceiver{endpoint: e}, nil
}

// SupplyRepository implements Endpoint.SupplyRepository.
func (e *testingEndpoint) SupplyRepository(_ context.Context, commits, _ [][]byte, receiver RepositoryReceiver) (*core.Problem, error) {
	e.lock.Lock()
	defer e.lock.Unlock()
	if e.supplyProblem != "" {
		if err := receiver.Finish(e.supplyProblem); err != nil {
			return nil, err
		}
		return &core.Problem{Path: ".git", Error: e.supplyProblem}, nil
	}
	var pack []byte
	for _, commit := range commits {
		for current := string(commit); current != ""; current = e.commits[current] {
			if _, ok := e.commits[current]; !ok {
				break
			}
			pack = append(pack, current...)
			if parent := e.commits[current]; parent != "" {
				pack = append(pack, parent...)
			} else {
				pack = append(pack, make([]byte, testingCommitSize)...)
			}
		}
	}
	if err := receiver.Receive(pack); err != nil {
		return nil, err
	}
	return nil, receiver.Finish("")
}

// TransitionRepository implements Endpoint.TransitionRepository.
func (e *testingEndpoint) TransitionRepository(_ context.Context, action *core.RepositoryAction) (*core.RepositoryResult, error) {
	e.lock.Lock()
	defer e.lock.Unlock()
	if err := action.EnsureValid(); err != nil {
		return nil, err
	}
	e.repositoryActions = append(e.repositoryActions, action)
	e.repositoryActionScans = append(e.repositoryActionScans, e.scans)
	failed := func(problem string) *core.RepositoryResult {
		return &core.RepositoryResult{Problem: &core.Problem{Path: ".git", Error: problem}}
	}
	target, current := string(action.Target.Commit), string(e.repository.GetCommit())
	if e.repositoryFailure != "" {
		return failed(e.repositoryFailure), nil
	} else if !action.Old.Equal(e.repository) {
		return failed("the repository changed"), nil
	} else if _, ok := e.commits[target]; !ok {
		return failed("the target commit is missing"), nil
	} else if action.Policy != core.RepositoryPolicy_Follow && current != "" && !e.contains(target, current) {
		if e.contains(current, target) {
			return &core.RepositoryResult{Outcome: core.RepositoryOutcome_Ahead}, nil
		} else if action.Policy == core.RepositoryPolicy_FastForward {
			return &core.RepositoryResult{Outcome: core.RepositoryOutcome_Diverged}, nil
		}
	}
	if e.branches == nil {
		e.branches = make(map[string]string)
	}
	if current != "" && e.repository.Branch != "" {
		e.branches[e.repository.Branch] = current
	}
	delete(e.branches, action.Target.Branch)
	e.repository = &core.Repository{Commit: action.Target.Commit, Branch: action.Target.Branch}
	return &core.RepositoryResult{Outcome: core.RepositoryOutcome_Moved}, nil
}

// StageCommits implements Endpoint.StageCommits.
func (e *testingEndpoint) StageCommits(_ context.Context, commits [][]byte) ([][]byte, [][]byte, RepositoryReceiver, error) {
	e.lock.Lock()
	defer e.lock.Unlock()
	var missing [][]byte
	for _, commit := range commits {
		if _, ok := e.commits[string(commit)]; !ok {
			missing = append(missing, commit)
		}
	}
	if len(missing) == 0 {
		return nil, nil, nil, nil
	}
	return missing, nil, &testingRepositoryReceiver{endpoint: e}, nil
}

// TransitionBranches implements Endpoint.TransitionBranches.
func (e *testingEndpoint) TransitionBranches(_ context.Context, actions []*core.RepositoryBranchAction) ([]*core.RepositoryResult, error) {
	e.lock.Lock()
	defer e.lock.Unlock()
	if e.branchError != nil {
		return nil, e.branchError
	} else if e.branches == nil {
		e.branches = make(map[string]string)
	}
	e.branchActions = append(e.branchActions, actions...)
	results := make([]*core.RepositoryResult, len(actions))
	for a, action := range actions {
		if err := action.EnsureValid(); err != nil {
			return nil, err
		}
		failed := func(problem string) *core.RepositoryResult {
			return &core.RepositoryResult{Problem: &core.Problem{Path: ".git", Error: problem}}
		}
		old, target := string(action.Old), string(action.Target)
		_, available := e.commits[target]
		if action.Name == e.repository.GetBranch() {
			results[a] = failed("the branch is checked out")
		} else if e.branches[action.Name] != old {
			results[a] = failed("the branch changed")
		} else if target != "" && !available {
			results[a] = failed("the target commit is missing")
		} else if action.Policy != core.RepositoryPolicy_Follow && e.contains(old, target) {
			results[a] = &core.RepositoryResult{Outcome: core.RepositoryOutcome_Ahead}
		} else if action.Policy == core.RepositoryPolicy_FastForward && !e.contains(target, old) {
			results[a] = &core.RepositoryResult{Outcome: core.RepositoryOutcome_Diverged}
		} else {
			if target == "" {
				delete(e.branches, action.Name)
			} else {
				e.branches[action.Name] = target
			}
			results[a] = &core.RepositoryResult{Outcome: core.RepositoryOutcome_Moved}
		}
	}
	return results, nil
}

// Shutdown implements Endpoint.Shutdown.
func (e *testingEndpoint) Shutdown() error {
	return nil
}

// update performs a modification of the endpoint's fields.
func (e *testingEndpoint) update(modify func()) {
	e.lock.Lock()
	defer e.lock.Unlock()
	modify()
}

// status returns the endpoint's statistics.
func (e *testingEndpoint) status() (scans, fullScans int, staged, transitioned [][]string) {
	e.lock.Lock()
	defer e.lock.Unlock()
	return e.scans, e.fullScans, slices.Clone(e.staged), slices.Clone(e.transitioned)
}

// testingLoop is a synchronization loop running for a test.
type testingLoop struct {
	// t is the test.
	t *testing.T
	// controller is the controller running the loop.
	controller *controller
	// alpha is the alpha endpoint.
	alpha *testingEndpoint
	// beta is the beta endpoint.
	beta *testingEndpoint
	// done is closed once the loop has terminated.
	done <-chan struct{}
}

// startTestingLoop starts a synchronization loop between two testing endpoints,
// which is terminated when the test completes.
func startTestingLoop(t *testing.T, configuration *Configuration, alpha, beta *testingEndpoint) *testingLoop {
	t.Helper()
	return startTestingLoopWithAncestor(t, configuration, nil, alpha, beta)
}

// startTestingLoopWithAncestor is a variant of startTestingLoop for a session
// whose archive already has an ancestor.
func startTestingLoopWithAncestor(t *testing.T, configuration *Configuration, ancestor *core.Entry, alpha, beta *testingEndpoint) *testingLoop {
	t.Helper()
	return startTestingLoopWithRecord(t, configuration, ancestor, nil, alpha, beta)
}

// startTestingLoopWithRecord is a variant of startTestingLoopWithAncestor for a
// session that has already saved a replica record, unless it's nil.
func startTestingLoopWithRecord(t *testing.T, configuration *Configuration, ancestor *core.Entry, record *ReplicaRecord, alpha, beta *testingEndpoint) *testingLoop {
	t.Helper()
	return startTestingLoopWithArchive(t, configuration, &core.Archive{Content: ancestor}, record, alpha, beta)
}

// startTestingLoopWithArchive is a variant of startTestingLoopWithRecord for a
// session with the specified archive.
func startTestingLoopWithArchive(t *testing.T, configuration *Configuration, archive *core.Archive, record *ReplicaRecord, alpha, beta *testingEndpoint) *testingLoop {
	t.Helper()

	// Create the archive and the replica record.
	directory := t.TempDir()
	archivePath := filepath.Join(directory, "archive")
	if err := encoding.MarshalAndSaveProtobuf(archivePath, archive); err != nil {
		t.Fatal("unable to create archive:", err)
	}
	replicaRecordPath := filepath.Join(directory, "replica")
	if record != nil {
		if err := encoding.MarshalAndSaveProtobuf(replicaRecordPath, record); err != nil {
			t.Fatal("unable to create replica record:", err)
		}
	}

	// Create the controller.
	session := &Session{Identifier: "testing", Version: Version_Version1, Configuration: configuration}
	c := &controller{
		archivePath:              archivePath,
		replicaRecordPath:        replicaRecordPath,
		stateLock:                state.NewTrackingLock(state.NewTracker()),
		session:                  session,
		mergedAlphaConfiguration: configuration,
		mergedBetaConfiguration:  configuration,
		state:                    &State{Session: session, AlphaState: &EndpointState{}, BetaState: &EndpointState{}},
		flushRequests:            make(chan chan error, 1),
	}

	// Run the synchronization loop until the test completes.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.synchronize(ctx, alpha, beta)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return &testingLoop{t, c, alpha, beta, done}
}

// waitForPolling waits until the loop finishes its synchronization cycles and
// begins polling.
func (l *testingLoop) waitForPolling() {
	l.t.Helper()
	select {
	case <-l.alpha.polling:
	case <-time.After(testingControllerTimeout):
		l.t.Fatal("timed out waiting for synchronization loop to start polling")
	}
}

// wakeFromPolling triggers another synchronization cycle in a loop that's
// polling.
func (l *testingLoop) wakeFromPolling() {
	l.t.Helper()
	select {
	case l.alpha.wake <- struct{}{}:
	case <-time.After(testingControllerTimeout):
		l.t.Fatal("timed out waiting to wake synchronization loop")
	}
}

// flush submits a flush request and waits for its response.
func (l *testingLoop) flush() {
	l.t.Helper()
	request := make(chan error, 1)
	select {
	case l.controller.flushRequests <- request:
	case <-time.After(testingControllerTimeout):
		l.t.Fatal("timed out sending flush request")
	}
	select {
	case err := <-request:
		if err != nil {
			l.t.Fatal("flush failed:", err)
		}
	case <-time.After(testingControllerTimeout):
		l.t.Fatal("timed out waiting for flush response")
	}
}

// fail requests a synchronization cycle that's expected to fail, and waits for
// the loop to terminate.
func (l *testingLoop) fail() {
	l.t.Helper()
	l.controller.flushRequests <- make(chan error, 1)
	select {
	case <-l.done:
	case <-time.After(testingControllerTimeout):
		l.t.Fatal("timed out waiting for synchronization loop to fail")
	}
}

// cycles returns the number of successful synchronization cycles.
func (l *testingLoop) cycles() uint64 {
	l.controller.stateLock.Lock()
	defer l.controller.stateLock.UnlockWithoutNotify()
	return l.controller.state.SuccessfulCycles
}

// ancestor loads the ancestor that the loop has saved.
func (l *testingLoop) ancestor() *core.Entry {
	l.t.Helper()
	archive := &core.Archive{}
	if err := encoding.LoadAndUnmarshalProtobuf(l.controller.archivePath, archive); err != nil {
		l.t.Fatal("unable to load archive:", err)
	}
	return archive.Content
}

// replicaRecord loads the replica record that the loop has saved, which is
// empty if it hasn't saved one.
func (l *testingLoop) replicaRecord() *ReplicaRecord {
	l.t.Helper()
	record, err := loadReplicaRecord(l.controller.replicaRecordPath)
	if err != nil {
		l.t.Fatal("unable to load replica record:", err)
	}
	return record
}

// betaTransitionProblems returns beta's transition problems from the loop's
// last synchronization cycle.
func (l *testingLoop) betaTransitionProblems() []*core.Problem {
	l.controller.stateLock.Lock()
	defer l.controller.stateLock.UnlockWithoutNotify()
	return slices.Clone(l.controller.state.BetaState.TransitionProblems)
}

// verifyCycles verifies the synchronization cycle count.
func (l *testingLoop) verifyCycles(cycles uint64) {
	l.t.Helper()
	if actual := l.cycles(); actual != cycles {
		l.t.Errorf("incorrect cycle count: %d != %d", actual, cycles)
	}
}

// verifyOperations verifies the paths in each of the staging and transition
// operations that have been performed on an endpoint.
func (l *testingLoop) verifyOperations(name string, endpoint *testingEndpoint, staged, transitioned [][]string) {
	l.t.Helper()
	_, _, actualStaged, actualTransitioned := endpoint.status()
	if !slices.EqualFunc(actualStaged, staged, slices.Equal[[]string]) {
		l.t.Errorf("incorrect paths staged on %s: %v != %v", name, actualStaged, staged)
	}
	if !slices.EqualFunc(actualTransitioned, transitioned, slices.Equal[[]string]) {
		l.t.Errorf("incorrect paths transitioned on %s: %v != %v", name, actualTransitioned, transitioned)
	}
}

// verify verifies the synchronization cycle count and the paths in each of the
// transition operations performed on each endpoint, as well as that the same
// paths have been staged (since staging is what transfers content). This only
// applies to tests where every transition creates a file.
func (l *testingLoop) verify(cycles uint64, alphaOperations, betaOperations [][]string) {
	l.t.Helper()
	l.verifyCycles(cycles)
	l.verifyOperations("alpha", l.alpha, alphaOperations, alphaOperations)
	l.verifyOperations("beta", l.beta, betaOperations, betaOperations)
}

// testingGitMode is a configuration with Git mode enabled.
var testingGitMode = &Configuration{GitMode: GitMode_GitModeEnabled}

// testingDirectory creates a directory entry containing files with the
// specified names.
func testingDirectory(names ...string) *core.Entry {
	contents := make(map[string]*core.Entry, len(names))
	for _, name := range names {
		contents[name] = testingFile
	}
	return &core.Entry{Kind: core.EntryKind_Directory, Contents: contents}
}

// TestSynchronizeRuleOnlyCycle tests that a cycle that delivers ignore rules to
// either endpoint transfers nothing else, in either direction, and that the
// transitions that it drops are recomputed immediately, without waiting for an
// event, and in light of the new rules.
func TestSynchronizeRuleOnlyCycle(t *testing.T) {
	rules := func() map[string]*core.Entry {
		return map[string]*core.Entry{testingFileRules: testingFile, "other": testingFile}
	}
	content := func() map[string]*core.Entry {
		return map[string]*core.Entry{"data": testingFile, "keep": testingFile}
	}

	t.Run("beta receives rules", func(t *testing.T) {
		alpha, beta := newTestingEndpoint(rules()), newTestingEndpoint(content(), "data")
		loop := startTestingLoop(t, testingGitMode, alpha, beta)
		loop.waitForPolling()
		loop.verify(2, [][]string{{"keep"}}, [][]string{{testingFileRules}, {"other"}})
	})

	t.Run("alpha receives rules", func(t *testing.T) {
		alpha, beta := newTestingEndpoint(content(), "data"), newTestingEndpoint(rules())
		loop := startTestingLoop(t, testingGitMode, alpha, beta)
		loop.waitForPolling()
		loop.verify(2, [][]string{{testingFileRules}, {"other"}}, [][]string{{"keep"}})
	})
}

// TestSynchronizeRuleOnlyCycleNothingDropped tests that a cycle that delivers
// ignore rules forces the next cycle even if it has nothing else to drop, since
// the new rules may change what's synchronized.
func TestSynchronizeRuleOnlyCycleNothingDropped(t *testing.T) {
	alpha := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile})
	beta := newTestingEndpoint(nil)
	loop := startTestingLoop(t, testingGitMode, alpha, beta)
	loop.waitForPolling()
	loop.verify(2, nil, [][]string{{testingFileRules}})
}

// TestSynchronizeRuleOnlyCycleProtectsDeletion tests that content that's
// missing on an endpoint with new rules isn't deleted on the opposite endpoint,
// which hasn't yet received those rules, in a mode that mirrors content.
func TestSynchronizeRuleOnlyCycleProtectsDeletion(t *testing.T) {
	alpha := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile})
	beta := newTestingEndpoint(map[string]*core.Entry{"data": testingFile}, "data")
	configuration := &Configuration{
		GitMode:             GitMode_GitModeEnabled,
		SynchronizationMode: core.SynchronizationMode_SynchronizationModeOneWayReplica,
	}
	loop := startTestingLoop(t, configuration, alpha, beta)
	loop.waitForPolling()
	loop.verify(2, nil, [][]string{{testingFileRules}})
	beta.update(func() {
		if beta.contents["data"] == nil {
			t.Error("content deleted")
		}
	})
}

// TestSynchronizeRuleOnlyCycleForRemoval tests that the removal of a rule file
// is delivered by itself, like any other change to the rules, and that a flush
// covers the content that it exposes.
func TestSynchronizeRuleOnlyCycleForRemoval(t *testing.T) {
	alpha := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile, "data": testingFile}, "data")
	beta := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile})
	loop := startTestingLoop(t, testingGitMode, alpha, beta)
	loop.waitForPolling()
	loop.verify(1, nil, nil)

	// Remove the rules, which exposes the content.
	alpha.update(func() { delete(alpha.contents, testingFileRules) })
	loop.flush()

	// The removal isn't staged, because it doesn't transfer anything.
	loop.verifyCycles(3)
	loop.verifyOperations("alpha", alpha, nil, nil)
	loop.verifyOperations("beta", beta, [][]string{{"data"}}, [][]string{{testingFileRules}, {"data"}})
}

// testingReplica is a configuration with Git mode enabled in the
// one-way-replica mode.
var testingReplica = &Configuration{
	GitMode:             GitMode_GitModeEnabled,
	SynchronizationMode: core.SynchronizationMode_SynchronizationModeOneWayReplica,
}

// testingOtherFile is a file entry with content other than testingFile's.
var testingOtherFile = &core.Entry{Kind: core.EntryKind_File, Digest: []byte{2}}

// verifyExposedContentKept verifies that beta has the specified content at a
// path that a change of rules has exposed, that the replica record says so, and
// that beta reports it as a problem.
func (l *testingLoop) verifyExposedContentKept(path string, content *core.Entry) {
	l.t.Helper()
	l.beta.update(func() {
		if !l.beta.contents[path].Equal(content, true) {
			l.t.Errorf("exposed content at %s not kept: %v", path, l.beta.contents[path])
		}
	})
	if record := l.replicaRecord(); !slices.Equal(record.Exposed, []string{path}) {
		l.t.Errorf("incorrect exposed paths: %v", record.Exposed)
	}
	problems := l.betaTransitionProblems()
	if len(problems) != 1 || problems[0].Path != path || problems[0].Warning || problems[0].Error != exposedContentProblem {
		l.t.Errorf("incorrect problems for exposed content: %v", problems)
	}
}

// TestSynchronizeReplicaKeepsExposedContent tests that, in the one-way-replica
// mode, content that beta's rules ignored isn't removed or overwritten once a
// change of rules exposes it, whether the session itself removes the rules from
// beta or delivers their removal from alpha, and that beta reports it.
func TestSynchronizeReplicaKeepsExposedContent(t *testing.T) {
	t.Run("rules only on beta", func(t *testing.T) {
		// The rule file only exists on beta, so the session removes it in a
		// cycle that only does that, after which the content that it ignored is
		// tracked, but missing from alpha.
		alpha := newTestingEndpoint(map[string]*core.Entry{"src": testingFile})
		beta := newTestingEndpoint(map[string]*core.Entry{
			"src":            testingFile,
			testingFileRules: testingFile,
			"data":           testingDirectory("big"),
		}, "data")
		loop := startTestingLoopWithAncestor(t, testingReplica, testingDirectory("src"), alpha, beta)
		loop.waitForPolling()
		loop.verifyCycles(2)
		loop.verifyOperations("beta", beta, nil, [][]string{{testingFileRules}})
		loop.verifyExposedContentKept("data", testingDirectory("big"))

		// Nothing changes in further cycles, and the ancestor doesn't record
		// the content.
		loop.flush()
		loop.verifyOperations("beta", beta, nil, [][]string{{testingFileRules}})
		loop.verifyExposedContentKept("data", testingDirectory("big"))
		if loop.ancestor().Contents["data"] != nil {
			t.Error("ancestor records exposed content")
		}
	})

	t.Run("rule removed on alpha", func(t *testing.T) {
		// Both endpoints ignore beta's content, until alpha's rule is removed,
		// which the session delivers to beta.
		alpha := newTestingEndpoint(map[string]*core.Entry{"src": testingFile, testingFileRules: testingFile})
		beta := newTestingEndpoint(map[string]*core.Entry{
			"src":            testingFile,
			testingFileRules: testingFile,
			"data":           testingDirectory("big"),
		}, "data")
		loop := startTestingLoopWithAncestor(t, testingReplica, testingDirectory("src", testingFileRules), alpha, beta)
		loop.waitForPolling()
		if record := loop.replicaRecord(); !slices.Equal(record.Untracked, []string{"data"}) || len(record.Exposed) != 0 {
			t.Errorf("incorrect replica record: %v", record)
		}
		alpha.update(func() { delete(alpha.contents, testingFileRules) })
		loop.flush()
		loop.verifyOperations("beta", beta, nil, [][]string{{testingFileRules}})
		loop.verifyExposedContentKept("data", testingDirectory("big"))
	})

	t.Run("different content on alpha", func(t *testing.T) {
		// Both endpoints ignore their own content at the same path, until
		// alpha's rule is removed, which would overwrite beta's.
		alpha := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile, "data": testingOtherFile}, "data")
		beta := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile, "data": testingFile}, "data")
		loop := startTestingLoopWithAncestor(t, testingReplica, testingDirectory(testingFileRules), alpha, beta)
		loop.waitForPolling()
		alpha.update(func() { delete(alpha.contents, testingFileRules) })
		loop.flush()
		loop.verifyOperations("beta", beta, nil, [][]string{{testingFileRules}})
		loop.verifyExposedContentKept("data", testingFile)
	})

	t.Run("identical content on alpha", func(t *testing.T) {
		// Content that's identical to alpha's isn't exposed, but synchronized.
		alpha := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile, "data": testingFile}, "data")
		beta := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile, "data": testingFile}, "data")
		loop := startTestingLoopWithAncestor(t, testingReplica, testingDirectory(testingFileRules), alpha, beta)
		loop.waitForPolling()
		alpha.update(func() { delete(alpha.contents, testingFileRules) })
		loop.flush()
		if record := loop.replicaRecord(); len(record.Untracked) != 0 || len(record.Exposed) != 0 {
			t.Errorf("incorrect replica record: %v", record)
		}
		if problems := loop.betaTransitionProblems(); len(problems) != 0 {
			t.Error("unexpected problems:", problems)
		}
		if !loop.ancestor().Contents["data"].Equal(testingFile, true) {
			t.Error("ancestor doesn't record synchronized content")
		}
	})
}

// TestSynchronizeReplicaExposedContentAfterRestart tests that the protection of
// exposed content survives a restart of the synchronization loop, both between
// the cycle in which the content was untracked and the one in which it's
// exposed, and after it's been exposed, while content that beta has created at
// other paths is still removed.
func TestSynchronizeReplicaExposedContentAfterRestart(t *testing.T) {
	records := map[string]*ReplicaRecord{
		"untracked": {Untracked: []string{"data"}},
		"exposed":   {Exposed: []string{"data"}},
	}
	for name, record := range records {
		t.Run(name, func(t *testing.T) {
			alpha := newTestingEndpoint(map[string]*core.Entry{"src": testingFile})
			beta := newTestingEndpoint(map[string]*core.Entry{
				"src":   testingFile,
				"data":  testingDirectory("big"),
				"other": testingFile,
			})
			loop := startTestingLoopWithRecord(t, testingReplica, testingDirectory("src"), record, alpha, beta)
			loop.waitForPolling()
			loop.verifyOperations("beta", beta, nil, [][]string{{"other"}})
			loop.verifyExposedContentKept("data", testingDirectory("big"))
			beta.update(func() {
				if beta.contents["other"] != nil {
					t.Error("content created on beta not removed")
				}
			})
		})
	}
}

// TestSynchronizeReplicaExposedContentReleased tests that exposed content is no
// longer protected once it's gone from beta, identical to alpha's, or ignored
// again, and that beta stops reporting it.
func TestSynchronizeReplicaExposedContentReleased(t *testing.T) {
	tests := []struct {
		// name is the name of the test.
		name string
		// release releases the exposed content.
		release func(alpha, beta *testingEndpoint)
		// untracked are the expected untracked paths in the record.
		untracked []string
		// data is the expected content at the exposed path on beta afterward.
		data *core.Entry
	}{
		{"deleted", func(_, beta *testingEndpoint) { delete(beta.contents, "data") }, nil, nil},
		{"identical", func(alpha, _ *testingEndpoint) { alpha.contents["data"] = testingDirectory("big") }, nil, testingDirectory("big")},
		{"ignored again", func(_, beta *testingEndpoint) { beta.excluded = []string{"data"} }, []string{"data"}, testingDirectory("big")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			alpha := newTestingEndpoint(map[string]*core.Entry{"src": testingFile})
			beta := newTestingEndpoint(map[string]*core.Entry{"src": testingFile, "data": testingDirectory("big")})
			record := &ReplicaRecord{Exposed: []string{"data"}}
			loop := startTestingLoopWithRecord(t, testingReplica, testingDirectory("src"), record, alpha, beta)
			loop.waitForPolling()
			loop.verifyExposedContentKept("data", testingDirectory("big"))

			// Release the content.
			alpha.update(func() {
				beta.update(func() { test.release(alpha, beta) })
			})
			loop.flush()
			if record := loop.replicaRecord(); !slices.Equal(record.Untracked, test.untracked) || len(record.Exposed) != 0 {
				t.Errorf("incorrect replica record: %v", record)
			}
			if problems := loop.betaTransitionProblems(); len(problems) != 0 {
				t.Error("unexpected problems:", problems)
			}
			beta.update(func() {
				if !beta.contents["data"].Equal(test.data, true) {
					t.Error("incorrect content on beta:", beta.contents["data"])
				}
			})

			// Content that beta creates there from now on is removed, unless
			// it's ignored.
			if test.untracked == nil {
				beta.update(func() { beta.contents["data"] = testingDirectory("new") })
				loop.flush()
				beta.update(func() {
					if !beta.contents["data"].Equal(test.data, true) {
						t.Error("content created on beta not replaced:", beta.contents["data"])
					}
				})
			}
		})
	}
}

// TestSynchronizeNoReplicaRecordInOtherModes tests that sessions in other modes
// don't keep a replica record, and that exposed content is synchronized as
// before.
func TestSynchronizeNoReplicaRecordInOtherModes(t *testing.T) {
	alpha := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile})
	beta := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile, "data": testingFile}, "data")
	loop := startTestingLoopWithAncestor(t, testingGitMode, testingDirectory(testingFileRules), alpha, beta)
	loop.waitForPolling()
	alpha.update(func() { delete(alpha.contents, testingFileRules) })
	loop.flush()
	alpha.update(func() {
		if !alpha.contents["data"].Equal(testingFile, true) {
			t.Error("exposed content not synchronized:", alpha.contents["data"])
		}
	})
	if _, err := os.Lstat(loop.controller.replicaRecordPath); !os.IsNotExist(err) {
		t.Error("replica record saved:", err)
	}
}

// TestSynchronizeNoRuleOnlyCycleWithoutGitMode tests that behavior is unchanged
// if Git mode isn't enabled.
func TestSynchronizeNoRuleOnlyCycleWithoutGitMode(t *testing.T) {
	alpha := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile})
	beta := newTestingEndpoint(map[string]*core.Entry{"data": testingFile, "keep": testingFile}, "data")
	loop := startTestingLoop(t, &Configuration{}, alpha, beta)
	loop.waitForPolling()
	loop.verify(1, [][]string{{"data", "keep"}}, [][]string{{testingFileRules}})
}

// TestSynchronizeNoRuleOnlyCycleWithoutDeliveries tests that a cycle isn't
// limited if its changes merely involve rule files without delivering them.
func TestSynchronizeNoRuleOnlyCycleWithoutDeliveries(t *testing.T) {
	// Start with content that can then be changed in ways that aren't
	// deliveries.
	alpha := newTestingEndpoint(map[string]*core.Entry{
		"deleted":  testingDirectory(testingFileRules, "a"),
		"replaced": testingFile,
	})
	beta := newTestingEndpoint(nil)
	loop := startTestingLoop(t, testingGitMode, alpha, beta)
	loop.waitForPolling()
	loop.verifyCycles(2)
	beta.update(func() { beta.staged, beta.transitioned = nil, nil })

	// Perform the changes.
	alpha.update(func() {
		alpha.contents[testingFileRules] = &core.Entry{Kind: core.EntryKind_SymbolicLink, Target: "target"}
		alpha.contents["replaced"] = testingDirectory(testingFileRules, "a")
		delete(alpha.contents, "deleted")
	})
	loop.flush()

	// All of them have to take place in the same, single cycle.
	loop.verifyCycles(3)
	loop.verifyOperations("alpha", alpha, nil, nil)
	loop.verifyOperations(
		"beta", beta,
		[][]string{{"replaced/" + testingFileRules, "replaced/a"}},
		[][]string{{testingFileRules, "deleted", "replaced"}},
	)
}

// TestSynchronizeBothReceiveRules tests that both endpoints only receive rule
// files if both have rules to receive, including rule files in new directories,
// and that the remainder of those directories then follows.
func TestSynchronizeBothReceiveRules(t *testing.T) {
	alpha := newTestingEndpoint(map[string]*core.Entry{"first": testingDirectory(testingFileRules, "data")})
	beta := newTestingEndpoint(map[string]*core.Entry{"second": testingDirectory(testingFileRules, "data")})
	loop := startTestingLoop(t, testingGitMode, alpha, beta)
	loop.waitForPolling()
	loop.verifyCycles(2)
	loop.verifyOperations("alpha", alpha,
		[][]string{{"second/" + testingFileRules}, {"second/data"}},
		[][]string{{"second"}, {"second/data"}},
	)
	loop.verifyOperations("beta", beta,
		[][]string{{"first/" + testingFileRules}, {"first/data"}},
		[][]string{{"first"}, {"first/data"}},
	)
}

// TestSynchronizeRootCreationDeliversRulesFirst tests that the creation of a
// root is limited to rule files, with the remainder following in the next cycle
// without any conflicts.
func TestSynchronizeRootCreationDeliversRulesFirst(t *testing.T) {
	alpha := newTestingEndpoint(map[string]*core.Entry{
		testingFileRules: testingFile,
		"other":          testingFile,
		"sub":            testingDirectory(testingFileRules, "data"),
	})
	beta := newTestingEndpoint(nil)
	beta.rootMissing = true
	loop := startTestingLoop(t, testingGitMode, alpha, beta)
	loop.waitForPolling()
	loop.verifyCycles(2)
	loop.verifyOperations("alpha", alpha, nil, nil)
	loop.verifyOperations("beta", beta,
		[][]string{{testingFileRules, "sub/" + testingFileRules}, {"other", "sub/data"}},
		[][]string{{""}, {"other", "sub/data"}},
	)
	if conflicts := loop.controller.remoteReport().Conflicts; len(conflicts) != 0 {
		t.Errorf("unexpected conflicts: %v", conflicts)
	}
	beta.update(func() {
		if len(beta.contents) != 3 || len(beta.contents["sub"].GetContents()) != 2 {
			t.Errorf("incomplete contents: %v", beta.contents)
		}
	})
}

// TestSynchronizeRuleOnlyFailsClosed tests that a rule file that can't be
// delivered blocks every other transition, on both endpoints, for as long as it
// can't be delivered, even when events occur, that the failure stays visible,
// and that it doesn't result in a loop of synchronization cycles.
func TestSynchronizeRuleOnlyFailsClosed(t *testing.T) {
	alpha := newTestingEndpoint(map[string]*core.Entry{testingFileRules: testingFile, "other": testingFile})
	beta := newTestingEndpoint(map[string]*core.Entry{"data": testingFile, "keep": testingFile}, "data")
	beta.failing = true
	loop := startTestingLoop(t, testingGitMode, alpha, beta)

	// verifyProblem verifies that the failure is visible.
	verifyProblem := func() {
		t.Helper()
		loop.controller.stateLock.Lock()
		problems := loop.controller.state.BetaState.TransitionProblems
		loop.controller.stateLock.UnlockWithoutNotify()
		if len(problems) != 1 || problems[0].Path != testingFileRules {
			t.Errorf("incorrect transition problems: %v", problems)
		}
	}

	// repeated creates an expected list of operations that only have rules.
	repeated := func(count int) [][]string {
		return slices.Repeat([][]string{{testingFileRules}}, count)
	}

	// The initial cycle only delivers rules, which forces one more cycle. That
	// cycle does the same because the delivery failed, but it mustn't force
	// another.
	loop.waitForPolling()
	loop.verify(2, nil, repeated(2))
	if scans, _, _, _ := alpha.status(); scans != 2 {
		t.Errorf("incorrect scan count while delivery is failing: %d", scans)
	}
	verifyProblem()

	// An event may trigger more cycles, but they have to stop as well, and the
	// other transitions have to remain blocked.
	loop.wakeFromPolling()
	loop.waitForPolling()
	loop.verify(4, nil, repeated(4))
	verifyProblem()

	// A flush is still answered, after its second cycle.
	loop.flush()
	loop.verify(6, nil, repeated(6))
	verifyProblem()
	loop.waitForPolling()

	// If delivery starts to work, then the next event completes synchronization
	// and the failure goes away. The content that the rules ignore stays put.
	beta.update(func() { beta.failing = false })
	loop.wakeFromPolling()
	loop.waitForPolling()
	loop.verify(8, [][]string{{"keep"}}, append(repeated(7), []string{"other"}))
	loop.controller.stateLock.Lock()
	problems := loop.controller.state.BetaState.TransitionProblems
	loop.controller.stateLock.UnlockWithoutNotify()
	if len(problems) != 0 {
		t.Errorf("transition problems remain after recovery: %v", problems)
	}
}

// TestSynchronizeFlushHeldForRuleOnlyCycle tests that a flush isn't answered by
// a synchronization cycle that only delivered rules, but rather by the
// immediately following one, which has performed the remaining transitions.
func TestSynchronizeFlushHeldForRuleOnlyCycle(t *testing.T) {
	alpha, beta := newTestingEndpoint(nil), newTestingEndpoint(nil, "data")
	loop := startTestingLoop(t, testingGitMode, alpha, beta)
	loop.waitForPolling()
	loop.verify(1, nil, nil)

	// Create content that requires a rule-only cycle and flush.
	alpha.update(func() { alpha.contents[testingFileRules] = testingFile })
	beta.update(func() {
		beta.contents["data"] = testingFile
		beta.contents["keep"] = testingFile
	})
	loop.flush()

	// The flush must have seen the second cycle and the transitions in it.
	// Since the response is sent at the end of the cycle, this is reliable.
	loop.verify(3, [][]string{{"keep"}}, [][]string{{testingFileRules}})

	// Both cycles of the flush must have forced full scans on both endpoints.
	if _, fullScans, _, _ := alpha.status(); fullScans != 2 {
		t.Errorf("incorrect alpha full scan count: %d", fullScans)
	}
	if _, fullScans, _, _ := beta.status(); fullScans != 2 {
		t.Errorf("incorrect beta full scan count: %d", fullScans)
	}

	// No more cycles occur on their own, and the next flush only takes one.
	loop.waitForPolling()
	loop.flush()
	loop.verify(4, [][]string{{"keep"}}, [][]string{{testingFileRules}})
}

// TestSynchronizeFlushHeldWithNothingDropped tests that a flush is held by a
// cycle that delivers rules even if it has nothing else to drop.
func TestSynchronizeFlushHeldWithNothingDropped(t *testing.T) {
	alpha, beta := newTestingEndpoint(nil), newTestingEndpoint(nil)
	loop := startTestingLoop(t, testingGitMode, alpha, beta)
	loop.waitForPolling()
	loop.verify(1, nil, nil)

	alpha.update(func() { alpha.contents[testingFileRules] = testingFile })
	loop.flush()
	loop.verify(3, nil, [][]string{{testingFileRules}})
}

// TestSynchronizeFlushAnsweredDespiteContinuedRuleOnlyCycles tests that a flush
// is held for only one synchronization cycle, so that it can't wait
// indefinitely if rules can't be delivered.
func TestSynchronizeFlushAnsweredDespiteContinuedRuleOnlyCycles(t *testing.T) {
	alpha, beta := newTestingEndpoint(nil), newTestingEndpoint(nil, "data")
	beta.failing = true
	loop := startTestingLoop(t, testingGitMode, alpha, beta)
	loop.waitForPolling()

	// Create content that requires a rule-only cycle and flush.
	alpha.update(func() { alpha.contents[testingFileRules] = testingFile })
	beta.update(func() {
		beta.contents["data"] = testingFile
		beta.contents["keep"] = testingFile
	})
	loop.flush()
	loop.verifyCycles(3)

	// The loop must go back to polling, and not lose subsequent flushes, each
	// of which are handled in the same way. Nothing can be transferred to
	// alpha.
	loop.waitForPolling()
	loop.flush()
	loop.verifyCycles(5)
	loop.waitForPolling()
	loop.verifyOperations("alpha", alpha, nil, nil)
}

// TestSynchronizeFlushNotHeldWithoutDeliveries tests that a flush is answered
// by its first synchronization cycle if it doesn't deliver rules.
func TestSynchronizeFlushNotHeldWithoutDeliveries(t *testing.T) {
	for _, configuration := range []*Configuration{{}, testingGitMode} {
		alpha, beta := newTestingEndpoint(nil), newTestingEndpoint(nil)
		loop := startTestingLoop(t, configuration, alpha, beta)
		loop.waitForPolling()

		// A cycle that transfers content in both directions isn't special.
		alpha.update(func() { alpha.contents["first"] = testingFile })
		beta.update(func() { beta.contents["second"] = testingFile })
		loop.flush()
		loop.verify(2, [][]string{{"second"}}, [][]string{{"first"}})
	}
}

// TestSynchronizeWarnings tests that snapshot warnings are reported as scan
// problems, along with the problems in the snapshot's content, that they're
// sorted after those problems and truncated like them, that they remain
// identifiable as warnings, and that they don't outlive the snapshot.
func TestSynchronizeWarnings(t *testing.T) {
	alpha := newTestingEndpoint(map[string]*core.Entry{"problematic": {Kind: core.EntryKind_Problematic, Problem: "unreadable"}})
	alpha.warnings = []*core.Problem{{Path: "warned", Error: "warning", Warning: true}, {Path: "a", Error: "another warning", Warning: true}}
	beta := newTestingEndpoint(map[string]*core.Entry{"file": testingFile})
	beta.warnings = []*core.Problem{{Path: "file", Error: "beta warning", Warning: true}}
	loop := startTestingLoop(t, testingGitMode, alpha, beta)
	loop.waitForPolling()

	// Verify the state.
	loop.controller.stateLock.Lock()
	alphaProblems := core.CopyProblems(loop.controller.state.AlphaState.ScanProblems)
	betaProblems := core.CopyProblems(loop.controller.state.BetaState.ScanProblems)
	loop.controller.stateLock.UnlockWithoutNotify()
	core.SortProblems(alphaProblems)
	if len(alphaProblems) != 3 ||
		alphaProblems[0].Path != "problematic" || alphaProblems[1].Path != "a" || alphaProblems[2].Path != "warned" {
		t.Errorf("incorrect alpha scan problems: %v", alphaProblems)
	}
	if len(betaProblems) != 1 || betaProblems[0].Error != "beta warning" {
		t.Errorf("incorrect beta scan problems: %v", betaProblems)
	}

	// Verify that the report sorts them, without affecting the snapshots, and
	// that it distinguishes them from the problem that isn't a warning.
	report := loop.controller.remoteReport()
	var paths []string
	var warnings []bool
	for _, problem := range report.Problems {
		paths = append(paths, problem.Path)
		warnings = append(warnings, problem.Warning)
	}
	if !slices.Equal(paths, []string{"problematic", "a", "warned", "file"}) {
		t.Errorf("incorrect report paths: %v", paths)
	}
	if !slices.Equal(warnings, []bool{false, true, true, true}) {
		t.Errorf("incorrect report warning indications: %v", warnings)
	}
	if alpha.warnings[0].Path != "warned" {
		t.Error("snapshot warnings modified")
	}

	// Verify that the conflict listing distinguishes them as well.
	listing, err := loop.controller.remoteConflicts("sha256")
	if err != nil {
		t.Fatal("unable to list conflicts:", err)
	}
	listed := make(map[string]bool)
	for _, problem := range listing.Problems {
		listed[problem.Path] = problem.Warning
	}
	if len(listed) != 4 || !listed["a"] || listed["problematic"] || !listed["warned"] || !listed["file"] {
		t.Errorf("incorrect listing warning indications: %v", listed)
	}

	// Verify that warnings are truncated in reports.
	alpha.update(func() {
		alpha.warnings = nil
		for i := 0; i <= maximumListScanProblems; i++ {
			alpha.warnings = append(alpha.warnings, &core.Problem{Path: "w" + string(rune('a'+i)), Error: "warning", Warning: true})
		}
	})
	loop.flush()
	report = loop.controller.remoteReport()
	if report.ExcludedProblems != 2 {
		t.Errorf("incorrect excluded problem count: %d", report.ExcludedProblems)
	}

	// Verify that warnings disappear with the next snapshot.
	alpha.update(func() { alpha.warnings = nil })
	loop.waitForPolling()
	loop.flush()
	loop.controller.stateLock.Lock()
	alphaProblems = core.CopyProblems(loop.controller.state.AlphaState.ScanProblems)
	loop.controller.stateLock.UnlockWithoutNotify()
	if len(alphaProblems) != 1 || alphaProblems[0].Path != "problematic" {
		t.Errorf("incorrect alpha scan problems after warnings removed: %v", alphaProblems)
	}
}

// repositoryAncestor loads the repository ancestor that the loop has saved.
func (l *testingLoop) repositoryAncestor() *core.Repository {
	l.t.Helper()
	archive := &core.Archive{}
	if err := encoding.LoadAndUnmarshalProtobuf(l.controller.archivePath, archive); err != nil {
		l.t.Fatal("unable to load archive:", err)
	}
	return archive.Repository
}

// repositoryConflict returns the loop's repository conflict.
func (l *testingLoop) repositoryConflict() *core.RepositoryConflict {
	l.controller.stateLock.Lock()
	defer l.controller.stateLock.UnlockWithoutNotify()
	return l.controller.state.RepositoryConflict
}

// verifyRepositories verifies the repository ancestor that the loop has saved,
// the repositories at the endpoints, and the loop's repository conflict, if
// any, which must be between the specified repositories.
func (l *testingLoop) verifyRepositories(ancestor, alpha, beta *core.Repository, conflict bool) {
	l.t.Helper()
	if actual := l.repositoryAncestor(); !actual.Equal(ancestor) {
		l.t.Errorf("incorrect repository ancestor: %v != %v", actual, ancestor)
	}
	for _, endpoint := range []struct {
		name       string
		endpoint   *testingEndpoint
		repository *core.Repository
	}{{"alpha", l.alpha, alpha}, {"beta", l.beta, beta}} {
		endpoint.endpoint.update(func() {
			if !endpoint.endpoint.repository.Equal(endpoint.repository) ||
				endpoint.endpoint.repository.GetUnavailable() != endpoint.repository.GetUnavailable() {
				l.t.Errorf("incorrect %s repository: %v != %v", endpoint.name, endpoint.endpoint.repository, endpoint.repository)
			}
		})
	}
	actual := l.repositoryConflict()
	if !conflict {
		if actual != nil {
			l.t.Errorf("unexpected repository conflict: %v", actual)
		}
	} else if actual == nil {
		l.t.Error("repository conflict not reported")
	} else if err := actual.EnsureValid(); err != nil {
		l.t.Error("invalid repository conflict:", err)
	} else if !actual.Alpha.Equal(alpha) || !actual.Beta.Equal(beta) || !actual.Ancestor.Equal(ancestor) {
		l.t.Errorf("incorrect repository conflict: %v", actual)
	}
}

// repositoryStatus returns the number of repository actions that have been
// applied to an endpoint and the number of packs that it has received.
func (e *testingEndpoint) repositoryStatus() (int, int) {
	e.lock.Lock()
	defer e.lock.Unlock()
	return len(e.repositoryActions), e.packs
}

// verifyRepositoryOperations verifies the number of repository actions that
// have been applied to each endpoint and the number of packs that each has
// received.
func (l *testingLoop) verifyRepositoryOperations(alphaActions, alphaPacks, betaActions, betaPacks int) {
	l.t.Helper()
	if actions, packs := l.alpha.repositoryStatus(); actions != alphaActions || packs != alphaPacks {
		l.t.Errorf("incorrect alpha repository operations: %d actions, %d packs", actions, packs)
	}
	if actions, packs := l.beta.repositoryStatus(); actions != betaActions || packs != betaPacks {
		l.t.Errorf("incorrect beta repository operations: %d actions, %d packs", actions, packs)
	}
}

// newTestingRepositoryEndpoint creates a testing endpoint with the specified
// contents and repository, whose commits are specified as for testingCommits.
func newTestingRepositoryEndpoint(contents map[string]*core.Entry, repository *core.Repository, commits map[byte]byte) *testingEndpoint {
	endpoint := newTestingEndpoint(contents)
	endpoint.repository = repository
	endpoint.commits = testingCommits(commits)
	return endpoint
}

// testingEmptyArchive is an archive for a session whose roots are empty
// directories, with the specified repository ancestor.
func testingEmptyArchive(repository *core.Repository) *core.Archive {
	return &core.Archive{Content: testingDirectory(), Repository: repository}
}

// TestSynchronizeRepositoryAgreement tests that repositories that agree from the
// start have their agreement recorded, even though no content changes.
func TestSynchronizeRepositoryAgreement(t *testing.T) {
	main1 := testingRepositoryAt("main", 1)
	alpha := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	loop := startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(nil), nil, alpha, beta)
	loop.waitForPolling()
	loop.verify(1, nil, nil)
	loop.verifyRepositories(main1, main1, main1, false)
	loop.verifyRepositoryOperations(0, 0, 0, 0)
	if !loop.ancestor().Equal(testingDirectory(), true) {
		t.Error("incorrect content ancestor:", loop.ancestor())
	}
}

// TestSynchronizeRepositoryFollow tests that a repository follows the other one
// when only that one has moved, in either direction, receiving the objects that
// it needs, and that a flush covers it.
func TestSynchronizeRepositoryFollow(t *testing.T) {
	main1, main2, main3 := testingRepositoryAt("main", 1), testingRepositoryAt("main", 2), testingRepositoryAt("main", 3)
	alpha := newTestingRepositoryEndpoint(nil, main2, map[byte]byte{1: 0, 2: 1})
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	loop := startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(main1), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(main2, main2, main2, false)
	loop.verifyRepositoryOperations(0, 0, 1, 1)

	// Commit on beta, which alpha follows, and then switch to another branch.
	beta.update(func() {
		beta.commits[string(testingCommit(3))] = string(testingCommit(2))
		beta.repository = main3
	})
	loop.flush()
	loop.verifyRepositories(main3, main3, main3, false)
	loop.verifyRepositoryOperations(1, 1, 1, 1)
	dev3 := testingRepositoryAt("dev", 3)
	beta.update(func() { beta.repository = dev3 })
	loop.flush()
	loop.verifyRepositories(dev3, dev3, dev3, false)
	loop.verifyRepositoryOperations(2, 1, 1, 1)
}

// TestSynchronizeRepositoryDivergence tests that repositories with commits that
// have diverged conflict without either moving, while their content is still
// synchronized, and that the conflict is resolved by resetting one of them to
// the other's commit and committing again.
func TestSynchronizeRepositoryDivergence(t *testing.T) {
	main1, main2, main3, main4 := testingRepositoryAt("main", 1), testingRepositoryAt("main", 2),
		testingRepositoryAt("main", 3), testingRepositoryAt("main", 4)
	alpha := newTestingRepositoryEndpoint(map[string]*core.Entry{"new": testingFile}, main2, map[byte]byte{1: 0, 2: 1})
	beta := newTestingRepositoryEndpoint(nil, main3, map[byte]byte{1: 0, 3: 1})
	loop := startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(main1), nil, alpha, beta)
	loop.waitForPolling()
	loop.verify(1, nil, [][]string{{"new"}})
	loop.verifyRepositories(main1, main2, main3, true)

	// Both endpoints have received each other's objects, so that either can
	// be reset to the other's commit.
	loop.verifyRepositoryOperations(1, 1, 1, 1)

	// The conflict is reported to remote, both after flushes and in conflict
	// listings.
	expected := &remote.RepositoryConflict{
		Alpha:    remote.Repository{Commit: strings.Repeat("02", 20), Branch: "main"},
		Beta:     remote.Repository{Commit: strings.Repeat("03", 20), Branch: "main"},
		Ancestor: &remote.Repository{Commit: strings.Repeat("01", 20), Branch: "main"},
	}
	if report := loop.controller.remoteReport(); !reflect.DeepEqual(report.Repository, expected) {
		t.Errorf("incorrect reported repository conflict: %+v", report.Repository)
	}
	if listing, err := loop.controller.remoteConflicts("sha256"); err != nil {
		t.Fatal("unable to list conflicts:", err)
	} else if !reflect.DeepEqual(listing.Repository, expected) || len(listing.Conflicts) != 0 {
		t.Errorf("incorrect listed repository conflict: %+v", listing.Repository)
	}

	// Further cycles report the conflict again, without transferring the
	// objects again.
	alpha.update(func() { alpha.contents["other"] = testingFile })
	loop.flush()
	loop.verify(2, nil, [][]string{{"new"}, {"other"}})
	loop.verifyRepositories(main1, main2, main3, true)
	loop.verifyRepositoryOperations(2, 1, 2, 1)

	// Reset beta to alpha's commit and commit again, which alpha then
	// fast-forwards to.
	beta.update(func() {
		beta.commits[string(testingCommit(4))] = string(testingCommit(2))
		beta.repository = main4
	})
	loop.flush()
	loop.verifyRepositories(main4, main4, main4, false)
	loop.verifyRepositoryOperations(3, 2, 3, 1)
}

// TestSynchronizeRepositoryAttach tests that an endpoint without a repository
// gets one, and that an endpoint without a commit gets the other's, but that
// one-way modes never change alpha's repository.
func TestSynchronizeRepositoryAttach(t *testing.T) {
	main1 := testingRepositoryAt("main", 1)
	unborn := &core.Repository{Branch: "main"}
	modes := []core.SynchronizationMode{
		core.SynchronizationMode_SynchronizationModeTwoWaySafe,
		core.SynchronizationMode_SynchronizationModeOneWaySafe,
	}
	for _, mode := range modes {
		configuration := &Configuration{GitMode: GitMode_GitModeEnabled, SynchronizationMode: mode}
		for _, initial := range []*core.Repository{nil, unborn} {
			// Attach a repository to beta, or give it alpha's commit.
			alpha := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
			beta := newTestingRepositoryEndpoint(nil, initial, nil)
			loop := startTestingLoopWithArchive(t, configuration, testingEmptyArchive(nil), nil, alpha, beta)
			loop.waitForPolling()
			loop.verifyRepositories(main1, main1, main1, false)
			loop.verifyRepositoryOperations(0, 0, 1, 1)

			// The same happens to alpha, but only in two-way modes.
			alpha = newTestingRepositoryEndpoint(nil, initial, nil)
			beta = newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
			loop = startTestingLoopWithArchive(t, configuration, testingEmptyArchive(nil), nil, alpha, beta)
			loop.waitForPolling()
			if mode == core.SynchronizationMode_SynchronizationModeOneWaySafe {
				loop.verifyRepositories(nil, initial, main1, false)
				loop.verifyRepositoryOperations(0, 0, 0, 0)
			} else {
				loop.verifyRepositories(main1, main1, main1, false)
				loop.verifyRepositoryOperations(1, 1, 0, 0)
			}
		}
	}
}

// TestSynchronizeRepositoryOneWay tests that a commit on beta conflicts in the
// one-way-safe mode, without changing alpha, and is undone in the
// one-way-replica mode.
func TestSynchronizeRepositoryOneWay(t *testing.T) {
	main1, main2 := testingRepositoryAt("main", 1), testingRepositoryAt("main", 2)

	// In the one-way-safe mode, beta's commit conflicts.
	safe := &Configuration{
		GitMode:             GitMode_GitModeEnabled,
		SynchronizationMode: core.SynchronizationMode_SynchronizationModeOneWaySafe,
	}
	alpha := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	beta := newTestingRepositoryEndpoint(nil, main2, map[byte]byte{1: 0, 2: 1})
	loop := startTestingLoopWithArchive(t, safe, testingEmptyArchive(main1), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(main1, main1, main2, true)
	loop.verifyRepositoryOperations(0, 0, 0, 0)
	if report := loop.controller.remoteReport(); report.Repository == nil || !report.Repository.OneWay {
		t.Errorf("repository conflict not reported as one-way: %+v", report.Repository)
	}

	// Resetting beta to alpha's commit resolves the conflict.
	beta.update(func() { beta.repository = main1 })
	loop.flush()
	loop.verifyRepositories(main1, main1, main1, false)

	// In the one-way-replica mode, beta goes back to alpha's commit.
	alpha = newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	beta = newTestingRepositoryEndpoint(nil, main2, map[byte]byte{1: 0, 2: 1})
	loop = startTestingLoopWithArchive(t, testingReplica, testingEmptyArchive(main1), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(main1, main1, main1, false)
	loop.verifyRepositoryOperations(0, 0, 1, 0)
}

// TestSynchronizeRepositoryWithoutAncestor tests that repositories that have
// never agreed, as in sessions created by earlier versions, are only
// fast-forwarded, even in the two-way-resolved mode, and that commits that have
// diverged conflict.
func TestSynchronizeRepositoryWithoutAncestor(t *testing.T) {
	main1, main2, main3 := testingRepositoryAt("main", 1), testingRepositoryAt("main", 2), testingRepositoryAt("main", 3)
	resolved := &Configuration{
		GitMode:             GitMode_GitModeEnabled,
		SynchronizationMode: core.SynchronizationMode_SynchronizationModeTwoWayResolved,
	}

	// Beta is fast-forwarded to alpha's commit.
	alpha := newTestingRepositoryEndpoint(nil, main2, map[byte]byte{1: 0, 2: 1})
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	loop := startTestingLoopWithArchive(t, resolved, testingEmptyArchive(nil), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(main2, main2, main2, false)

	// Commits that have diverged conflict.
	alpha = newTestingRepositoryEndpoint(nil, main2, map[byte]byte{1: 0, 2: 1})
	beta = newTestingRepositoryEndpoint(nil, main3, map[byte]byte{1: 0, 3: 1})
	loop = startTestingLoopWithArchive(t, resolved, testingEmptyArchive(nil), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(nil, main2, main3, true)
}

// TestSynchronizeRepositoryUnavailable tests that nothing happens to the
// repositories while one of them is unavailable, and that an existing conflict
// is kept.
func TestSynchronizeRepositoryUnavailable(t *testing.T) {
	main1, main2, main3 := testingRepositoryAt("main", 1), testingRepositoryAt("main", 2), testingRepositoryAt("main", 3)
	unavailable := &core.Repository{Unavailable: "a rebase is in progress"}

	// Nothing follows an unavailable repository, or is followed by it.
	alpha := newTestingRepositoryEndpoint(nil, main2, map[byte]byte{1: 0, 2: 1})
	beta := newTestingRepositoryEndpoint(nil, unavailable, map[byte]byte{1: 0})
	loop := startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(main1), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(main1, main2, unavailable, false)
	loop.verifyRepositoryOperations(0, 0, 0, 0)

	// A conflict is kept while a repository is unavailable, and it's
	// reevaluated once it's available again.
	alpha = newTestingRepositoryEndpoint(nil, main2, map[byte]byte{1: 0, 2: 1})
	beta = newTestingRepositoryEndpoint(nil, main3, map[byte]byte{1: 0, 3: 1})
	loop = startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(main1), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(main1, main2, main3, true)
	beta.update(func() { beta.repository = unavailable })
	loop.flush()
	if conflict := loop.repositoryConflict(); conflict == nil || !conflict.Beta.Equal(main3) {
		t.Error("conflict not kept:", conflict)
	}
	loop.verifyRepositoryOperations(1, 1, 1, 1)
	beta.update(func() { beta.repository = main2 })
	loop.flush()
	loop.verifyRepositories(main2, main2, main2, false)
}

// TestSynchronizeRepositoryRuleOnlyCycle tests that repository actions aren't
// held back by cycles that only deliver ignore rules.
func TestSynchronizeRepositoryRuleOnlyCycle(t *testing.T) {
	main1, main2 := testingRepositoryAt("main", 1), testingRepositoryAt("main", 2)
	alpha := newTestingRepositoryEndpoint(
		map[string]*core.Entry{testingFileRules: testingFile, "other": testingFile},
		main2, map[byte]byte{1: 0, 2: 1},
	)
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	loop := startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(main1), nil, alpha, beta)
	loop.waitForPolling()
	loop.verify(2, nil, [][]string{{testingFileRules}, {"other"}})
	loop.verifyRepositories(main2, main2, main2, false)
	beta.update(func() {
		if !slices.Equal(beta.repositoryActionScans, []int{1}) {
			t.Error("repository action not applied in the first cycle:", beta.repositoryActionScans)
		}
	})
}

// TestSynchronizeRepositoryProblems tests that problems supplying objects and
// applying actions are reported for the endpoint that the action applies to,
// leave the ancestor as it is without a conflict, and don't stop
// synchronization, and that the action succeeds once they're gone.
func TestSynchronizeRepositoryProblems(t *testing.T) {
	main1, main2 := testingRepositoryAt("main", 1), testingRepositoryAt("main", 2)
	alpha := newTestingRepositoryEndpoint(nil, main2, map[byte]byte{1: 0, 2: 1})
	alpha.supplyProblem = "the repository is shallow"
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	loop := startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(main1), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(main1, main2, main1, false)
	loop.verifyRepositoryOperations(0, 0, 0, 0)
	verifyProblem := func(message string) {
		t.Helper()
		if problems := loop.betaTransitionProblems(); len(problems) != 1 ||
			problems[0].Path != ".git" || problems[0].Error != message {
			t.Errorf("incorrect beta transition problems: %v", problems)
		}
	}
	verifyProblem("the repository is shallow")

	// A failing action is reported as well.
	alpha.update(func() { alpha.supplyProblem = "" })
	beta.update(func() { beta.repositoryFailure = "unable to lock the index" })
	loop.flush()
	loop.verifyRepositories(main1, main2, main1, false)
	loop.verifyRepositoryOperations(0, 0, 1, 1)
	verifyProblem("unable to lock the index")

	// Once the problems are gone, beta follows.
	beta.update(func() { beta.repositoryFailure = "" })
	loop.flush()
	loop.verifyRepositories(main2, main2, main2, false)
	if problems := loop.betaTransitionProblems(); len(problems) != 0 {
		t.Error("problems remain:", problems)
	}
}

// TestSynchronizeRepositoryWithoutGitMode tests that repositories are left
// alone if Git mode isn't enabled.
func TestSynchronizeRepositoryWithoutGitMode(t *testing.T) {
	main1, main2 := testingRepositoryAt("main", 1), testingRepositoryAt("main", 2)
	alpha := newTestingRepositoryEndpoint(nil, main2, map[byte]byte{1: 0, 2: 1})
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	loop := startTestingLoopWithArchive(t, &Configuration{}, testingEmptyArchive(main1), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(main1, main2, main1, false)
	loop.verifyRepositoryOperations(0, 0, 0, 0)
}

// testingBranchCommits creates the branches of a testing endpoint from the
// numbers of their commits (see testingCommit).
func testingBranchCommits(commits map[string]byte) map[string]string {
	branches := make(map[string]string, len(commits))
	for name, commit := range commits {
		branches[name] = string(testingCommit(commit))
	}
	return branches
}

// verifyBranches verifies the commits of an endpoint's branches, without the
// one that's checked out (see testingBranchCommits).
func (e *testingEndpoint) verifyBranches(t *testing.T, commits map[string]byte) {
	t.Helper()
	e.lock.Lock()
	defer e.lock.Unlock()
	if !maps.Equal(e.branches, testingBranchCommits(commits)) {
		t.Errorf("incorrect branches: %q, not %v", e.branches, commits)
	}
}

// verifyBranchState verifies the names and commits of the branches in the
// ancestor that the loop has saved (see testingBranchCommits), and the names of
// the branches that conflict.
func (l *testingLoop) verifyBranchState(ancestor map[string]byte, conflicts ...string) {
	l.t.Helper()
	archive := &core.Archive{}
	if err := encoding.LoadAndUnmarshalProtobuf(l.controller.archivePath, archive); err != nil {
		l.t.Fatal("unable to load archive:", err)
	} else if err := archive.EnsureValid(true); err != nil {
		l.t.Error("invalid archive:", err)
	}
	branches := make(map[string]string)
	for _, branch := range archive.Branches {
		branches[branch.Name] = string(branch.Commit)
	}
	if !maps.Equal(branches, testingBranchCommits(ancestor)) {
		l.t.Errorf("incorrect branch ancestor: %q, not %v", branches, ancestor)
	}
	l.controller.stateLock.Lock()
	defer l.controller.stateLock.UnlockWithoutNotify()
	if err := core.EnsureRepositoryBranchConflictsValid(l.controller.state.BranchConflicts); err != nil {
		l.t.Error("invalid branch conflicts:", err)
	}
	var names []string
	for _, conflict := range l.controller.state.BranchConflicts {
		names = append(names, conflict.Alpha.Branch)
	}
	if !slices.Equal(names, conflicts) {
		l.t.Errorf("incorrect branch conflicts: %v != %v", names, conflicts)
	}
}

// TestSynchronizeBranches tests that branches that aren't checked out are
// created, moved, and deleted in both directions, together with their commits,
// and that a branch that diverged conflicts until its commits agree.
func TestSynchronizeBranches(t *testing.T) {
	main1 := testingRepositoryAt("main", 1)
	alpha := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0, 2: 1})
	alpha.branches = testingBranchCommits(map[string]byte{"topic": 2})
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0, 3: 1})
	beta.branches = testingBranchCommits(map[string]byte{"other": 3})
	loop := startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(nil), nil, alpha, beta)
	loop.waitForPolling()
	both := map[string]byte{"topic": 2, "other": 3}
	alpha.verifyBranches(t, both)
	beta.verifyBranches(t, both)
	loop.verifyBranchState(map[string]byte{"main": 1, "topic": 2, "other": 3})
	loop.verifyRepositories(main1, main1, main1, false)

	// Move one branch and delete the other.
	alpha.update(func() {
		alpha.commits[string(testingCommit(4))] = string(testingCommit(2))
		alpha.branches = testingBranchCommits(map[string]byte{"topic": 4})
	})
	loop.flush()
	beta.verifyBranches(t, map[string]byte{"topic": 4})
	loop.verifyBranchState(map[string]byte{"main": 1, "topic": 4})

	// Nothing happens without changes.
	operations := func() (int, int) { return len(alpha.branchActions), len(beta.branchActions) }
	alphaActions, betaActions := operations()
	loop.flush()
	if a, b := operations(); a != alphaActions || b != betaActions {
		t.Error("actions without changes:", alpha.branchActions, beta.branchActions)
	}

	// Let the branch diverge, which conflicts without stopping other branches.
	alpha.update(func() {
		alpha.commits[string(testingCommit(5))] = string(testingCommit(4))
		alpha.branches = testingBranchCommits(map[string]byte{"topic": 5, "new": 1})
	})
	beta.update(func() {
		beta.commits[string(testingCommit(6))] = string(testingCommit(4))
		beta.branches = testingBranchCommits(map[string]byte{"topic": 6})
	})
	loop.flush()
	alpha.verifyBranches(t, map[string]byte{"topic": 5, "new": 1})
	beta.verifyBranches(t, map[string]byte{"topic": 6, "new": 1})
	loop.verifyBranchState(map[string]byte{"main": 1, "new": 1, "topic": 4}, "topic")
	if report := loop.controller.remoteReport(); !slices.Equal(report.BranchConflicts, []string{"topic"}) || report.Empty() {
		t.Error("incorrect report:", report)
	}
	if listing, err := loop.controller.remoteConflicts("sha256"); err != nil {
		t.Error("unable to list conflicts:", err)
	} else if len(listing.Branches) != 1 || listing.Branches[0].Alpha.Branch != "topic" || listing.Branches[0].OneWay {
		t.Error("incorrect listing:", listing.Branches)
	}

	// The conflict remains without another comparison.
	alphaActions, betaActions = operations()
	loop.flush()
	if a, b := operations(); a != alphaActions || b != betaActions {
		t.Error("known conflict compared again:", alpha.branchActions, beta.branchActions)
	}
	loop.verifyBranchState(map[string]byte{"main": 1, "new": 1, "topic": 4}, "topic")

	// Once alpha's branch contains beta's commit, beta's follows.
	alpha.update(func() {
		alpha.commits[string(testingCommit(7))] = string(testingCommit(6))
		alpha.branches = testingBranchCommits(map[string]byte{"topic": 7, "new": 1})
	})
	loop.flush()
	beta.verifyBranches(t, map[string]byte{"topic": 7, "new": 1})
	loop.verifyBranchState(map[string]byte{"main": 1, "new": 1, "topic": 7})
}

// TestSynchronizeBranchesWithHead tests that a branch that's created, committed
// to, and checked out on one endpoint is followed along with HEAD, and that the
// branch that was checked out before is moved in the same cycle.
func TestSynchronizeBranchesWithHead(t *testing.T) {
	main1, topic3 := testingRepositoryAt("main", 1), testingRepositoryAt("topic", 3)
	alpha := newTestingRepositoryEndpoint(nil, topic3, map[byte]byte{1: 0, 2: 1, 3: 2})
	alpha.branches = testingBranchCommits(map[string]byte{"main": 2})
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	archive := testingEmptyArchive(main1)
	archive.Branches = []*core.RepositoryBranch{{Name: "main", Commit: testingCommit(1)}}
	loop := startTestingLoopWithArchive(t, testingGitMode, archive, nil, alpha, beta)
	loop.waitForPolling()
	loop.flush()
	loop.verifyRepositories(topic3, topic3, topic3, false)
	beta.verifyBranches(t, map[string]byte{"main": 2})
	loop.verifyBranchState(map[string]byte{"main": 2, "topic": 3})
}

// TestSynchronizeBranchesReplacedRepository tests that branches are restored,
// rather than deleted on the other endpoint, if a repository was replaced by
// one that doesn't have their commits.
func TestSynchronizeBranchesReplacedRepository(t *testing.T) {
	main1 := testingRepositoryAt("main", 1)
	alpha := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0, 2: 1})
	alpha.branches = testingBranchCommits(map[string]byte{"topic": 2})
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0, 2: 1})
	beta.branches = testingBranchCommits(map[string]byte{"topic": 2})
	loop := startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(nil), nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyBranchState(map[string]byte{"main": 1, "topic": 2})

	// Replace beta's repository, whose branch is restored.
	replace := func() {
		beta.update(func() {
			beta.branches = nil
			beta.commits = testingCommits(map[byte]byte{1: 0})
		})
	}
	replace()
	loop.flush()
	alpha.verifyBranches(t, map[string]byte{"topic": 2})
	beta.verifyBranches(t, map[string]byte{"topic": 2})
	loop.verifyBranchState(map[string]byte{"main": 1, "topic": 2})

	// If synchronization fails once beta has received the commits, then they
	// don't indicate that the repository was replaced anymore, but the
	// agreement isn't kept, so the branch is still restored afterwards.
	replace()
	beta.update(func() { beta.branchError = errors.New("connection lost") })
	loop.fail()
	alpha.verifyBranches(t, map[string]byte{"topic": 2})
	beta.verifyBranches(t, nil)
	loop.verifyBranchState(map[string]byte{"main": 1})
	archive := &core.Archive{}
	if err := encoding.LoadAndUnmarshalProtobuf(loop.controller.archivePath, archive); err != nil {
		t.Fatal("unable to load archive:", err)
	}
	beta.update(func() { beta.branchError = nil })
	loop = startTestingLoopWithArchive(t, testingGitMode, archive, nil, alpha, beta)
	loop.flush()
	alpha.verifyBranches(t, map[string]byte{"topic": 2})
	beta.verifyBranches(t, map[string]byte{"topic": 2})

	// A deletion in the same repository is propagated.
	beta.update(func() { beta.branches = nil })
	loop.flush()
	alpha.verifyBranches(t, nil)
	loop.verifyBranchState(map[string]byte{"main": 1})
}

// TestSynchronizeBranchesProblems tests that a problem supplying commits is
// reported once, for the endpoint that needs them, without affecting branches
// whose commits are available, and that branches are left alone while a
// repository is unavailable.
func TestSynchronizeBranchesProblems(t *testing.T) {
	main1 := testingRepositoryAt("main", 1)
	alpha := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0, 2: 1})
	alpha.branches = testingBranchCommits(map[string]byte{"a": 2, "b": 2, "c": 1})
	alpha.supplyProblem = "the repository is shallow"
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	loop := startTestingLoopWithArchive(t, testingGitMode, testingEmptyArchive(nil), nil, alpha, beta)
	loop.waitForPolling()
	beta.verifyBranches(t, map[string]byte{"c": 1})
	loop.verifyBranchState(map[string]byte{"main": 1, "c": 1})
	if problems := loop.betaTransitionProblems(); len(problems) != 1 || problems[0].Error != alpha.supplyProblem {
		t.Error("incorrect problems:", problems)
	}

	// Nothing changes while alpha's repository is unavailable.
	alpha.update(func() {
		alpha.supplyProblem = ""
		alpha.repository = &core.Repository{Unavailable: "a rebase is in progress"}
	})
	loop.flush()
	beta.verifyBranches(t, map[string]byte{"c": 1})
	loop.verifyBranchState(map[string]byte{"main": 1, "c": 1})

	// Once it's available again, the branches are created.
	alpha.update(func() { alpha.repository = main1 })
	loop.flush()
	beta.verifyBranches(t, map[string]byte{"a": 2, "b": 2, "c": 1})
	if problems := loop.betaTransitionProblems(); len(problems) != 0 {
		t.Error("problems remain:", problems)
	}
}

// TestSynchronizeIgnoredHead tests that HEADs are independent while an endpoint
// has an ignored branch checked out, while other branches are synchronized.
func TestSynchronizeIgnoredHead(t *testing.T) {
	main1, main2 := testingRepositoryAt("main", 1), testingRepositoryAt("main", 2)
	ignored := testingRepositoryAt("local/topic", 3)
	ignored.BranchIgnored = true
	alpha := newTestingRepositoryEndpoint(nil, ignored, map[byte]byte{1: 0, 2: 1, 3: 2})
	alpha.branches = testingBranchCommits(map[string]byte{"main": 1, "topic": 2})
	beta := newTestingRepositoryEndpoint(nil, main1, map[byte]byte{1: 0})
	archive := testingEmptyArchive(main1)
	archive.Branches = []*core.RepositoryBranch{{Name: "main", Commit: testingCommit(1)}}
	loop := startTestingLoopWithArchive(t, testingGitMode, archive, nil, alpha, beta)
	loop.waitForPolling()
	loop.verifyRepositories(main1, ignored, main1, false)
	beta.verifyBranches(t, map[string]byte{"topic": 2})
	loop.verifyBranchState(map[string]byte{"main": 1, "topic": 2})

	// Once alpha is back on a synchronized branch, beta follows.
	alpha.update(func() {
		alpha.repository = main2
		alpha.branches = testingBranchCommits(map[string]byte{"topic": 2})
	})
	loop.flush()
	loop.verifyRepositories(main2, main2, main2, false)
}
