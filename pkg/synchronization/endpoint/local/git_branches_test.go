package local

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutagen-io/mutagen/pkg/synchronization"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
)

// commitOn creates an empty commit with the specified parent on a branch of a
// repository, which is created if necessary, without checking it out, and
// returns the commit's identifier, which differs between repositories.
func commitOn(t *testing.T, directory, branch, parent string) string {
	t.Helper()
	commit := mustGit(t, directory, "commit-tree", "-p", parent, "-m", "commit on "+branch+" in "+filepath.Base(directory), parent+"^{tree}")
	mustGit(t, directory, "update-ref", "refs/heads/"+branch, commit)
	return commit
}

// branchTip returns the commit of a branch in a repository, or an empty string
// if it doesn't exist.
func branchTip(directory, branch string) string {
	output, err := runGit(directory, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return output
}

// rawCommit converts a commit's hexadecimal identifier, which can be empty, to
// its raw form.
func rawCommit(t *testing.T, commit string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(commit)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// branchAction creates a branch action from hexadecimal identifiers.
func branchAction(t *testing.T, name, old, target string, policy core.RepositoryPolicy) *core.RepositoryBranchAction {
	t.Helper()
	return &core.RepositoryBranchAction{Name: name, Old: rawCommit(t, old), Target: rawCommit(t, target), Policy: policy}
}

// transitionBranches performs the steps by which the controller applies actions
// to the follower's branches: it stages their targets on the follower, supplies
// them from the source, and transitions the follower. It returns the number of
// commits that the follower was missing, the size of the pack, and the results.
func (f *rootFixture) transitionBranches(actions ...*core.RepositoryBranchAction) (int, int, []*core.RepositoryResult) {
	f.t.Helper()
	ctx := context.Background()
	missing, haves, receiver, err := f.follower.StageCommits(ctx, core.RepositoryBranchTargets(actions))
	if err != nil {
		f.t.Fatal("unable to stage:", err)
	}
	var size int
	if receiver != nil {
		counter := &countingReceiver{receiver: receiver}
		if _, err := f.source.SupplyRepository(ctx, missing, haves, counter); err != nil {
			f.t.Fatal("unable to supply:", err)
		}
		size = counter.size
	}
	results, err := f.follower.TransitionBranches(ctx, actions)
	if err != nil {
		f.t.Fatal("unable to transition:", err)
	} else if len(results) != len(actions) {
		f.t.Fatal("incorrect number of results:", len(results))
	}
	for _, result := range results {
		if err := result.EnsureValid(); err != nil {
			f.t.Fatal("invalid result:", err)
		}
	}
	return len(missing), size, results
}

// TestEndpointGitModeBranchScan tests the branches in snapshots, and the
// warnings about a HEAD that isn't synchronized.
func TestEndpointGitModeBranchScan(t *testing.T) {
	f := newRootFixture(t, false)
	second := commitOn(t, f.sourceRoot, "topic/a", f.first)
	mustGit(t, f.sourceRoot, "branch", "local/a/b", f.first)
	mustGit(t, f.sourceRoot, "branch", "local/shared", f.first)
	mustGit(t, f.sourceRoot, "symbolic-ref", "refs/heads/alias", "refs/heads/main")
	mustGit(t, f.sourceRoot, "tag", "v1")
	e := newConfiguredGitModeEndpoint(t, f.sourceRoot, &synchronization.Configuration{
		WatchMode:     synchronization.WatchMode_WatchModeNoWatch,
		BranchIgnores: []string{"local/*", "!local/shared"},
	})

	// verify scans the endpoint and verifies the snapshot's branches, and that
	// it has a warning about the repository with the specified contents, or
	// none if they're empty.
	verify := func(warning string, expected ...string) *core.Snapshot {
		t.Helper()
		snapshot := scanEndpoint(t, e, true)
		if err := snapshot.EnsureValid(); err != nil {
			t.Error("invalid snapshot:", err)
		}
		var branches []string
		for _, branch := range snapshot.Branches {
			branches = append(branches, branch.Name+" "+hex.EncodeToString(branch.Commit))
		}
		if !slices.Equal(branches, expected) {
			t.Errorf("incorrect branches: %v != %v", branches, expected)
		}
		var warnings []string
		for _, problem := range snapshot.Warnings {
			if problem.Path == ".git" && problem.Warning {
				warnings = append(warnings, problem.Error)
			}
		}
		if warning == "" && len(warnings) > 0 {
			t.Error("unexpected warnings:", warnings)
		} else if warning != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], warning)) {
			t.Errorf("incorrect warnings, without %q: %v", warning, warnings)
		}
		return snapshot
	}
	all := []string{"local/shared " + f.first, "main " + f.first, "topic/a " + second}
	if verify("", all...).Repository.BranchIgnored {
		t.Error("main reported as ignored")
	}

	// While an ignored branch is checked out, the others are still reported.
	mustGit(t, f.sourceRoot, "checkout", "--quiet", "local/a/b")
	if !verify("while branch local/a/b is checked out here", all...).Repository.BranchIgnored {
		t.Error("ignored branch not reported as such")
	}
	mustGit(t, f.sourceRoot, "checkout", "--quiet", "main")

	// While an operation is in progress, nothing is reported but the reason.
	rebase := filepath.Join(f.sourceRoot, ".git", "rebase-merge")
	if err := os.Mkdir(rebase, 0700); err != nil {
		t.Fatal(err)
	}
	verify("a rebase is in progress")
	if err := os.Remove(rebase); err != nil {
		t.Fatal(err)
	}
	verify("", all...)
}

// TestEndpointGitModeBranchTransition tests that branches are created, moved,
// and deleted, with the commits that they need, without affecting HEAD or the
// working tree.
func TestEndpointGitModeBranchTransition(t *testing.T) {
	f := newRootFixture(t, true)
	before := workingTree(t, f.followerRoot)

	// Create two branches. The pack doesn't include what the follower has.
	a, b := commitOn(t, f.sourceRoot, "a", f.first), commitOn(t, f.sourceRoot, "b/c", f.first)
	missing, size, results := f.transitionBranches(
		branchAction(t, "a", "", a, core.RepositoryPolicy_Follow),
		branchAction(t, "b/c", "", b, core.RepositoryPolicy_Follow),
		branchAction(t, "same", "", f.first, core.RepositoryPolicy_Follow),
	)
	for _, result := range results {
		verifyRootOutcome(t, result, core.RepositoryOutcome_Moved, false)
	}
	if missing != 2 {
		t.Errorf("incorrect number of missing commits: %d", missing)
	} else if size == 0 || size > 1024 {
		t.Errorf("unexpected pack size: %d", size)
	}
	if branchTip(f.followerRoot, "a") != a || branchTip(f.followerRoot, "b/c") != b || branchTip(f.followerRoot, "same") != f.first {
		t.Error("branches not created")
	}
	mustGit(t, f.followerRoot, "fsck", "--strict", "--no-dangling")
	if message := mustGit(t, f.followerRoot, "reflog", "-1", "--format=%gs", "refs/heads/a"); message != gitFollowMessage {
		t.Errorf("incorrect reflog message: %q", message)
	}

	// Move one and replace the other by one whose name Git doesn't allow at the
	// same time, which requires deleting it first. The deleted branch's commit
	// remains.
	next := commitOn(t, f.sourceRoot, "a", a)
	missing, _, results = f.transitionBranches(
		branchAction(t, "a", a, next, core.RepositoryPolicy_FastForward),
		branchAction(t, "b", "", b, core.RepositoryPolicy_Follow),
		branchAction(t, "b/c", b, "", core.RepositoryPolicy_Follow),
	)
	for _, result := range results {
		verifyRootOutcome(t, result, core.RepositoryOutcome_Moved, false)
	}
	if missing != 1 {
		t.Errorf("incorrect number of missing commits: %d", missing)
	}
	if branchTip(f.followerRoot, "a") != next || branchTip(f.followerRoot, "b") != b || branchTip(f.followerRoot, "b/c") != "" {
		t.Error("branches not updated")
	}

	// Actions that have already been applied have no effect.
	_, _, results = f.transitionBranches(
		branchAction(t, "a", a, next, core.RepositoryPolicy_Follow),
		branchAction(t, "b/c", b, "", core.RepositoryPolicy_Follow),
	)
	for _, result := range results {
		verifyRootOutcome(t, result, core.RepositoryOutcome_Moved, false)
	}

	// Nothing else has changed.
	verifyHead(t, f.followerRoot, f.first, "main")
	verifyUntouched(t, f.followerRoot, before)
	if status := mustGit(t, f.followerRoot, "status", "--porcelain"); status != "" {
		t.Error("status changed:", status)
	}
}

// TestEndpointGitModeBranchPolicies tests the outcomes of branch actions for
// branches that both endpoints have moved.
func TestEndpointGitModeBranchPolicies(t *testing.T) {
	f := newRootFixture(t, true)
	theirs := commitOn(t, f.sourceRoot, "topic", f.first)
	ours := commitOn(t, f.followerRoot, "topic", commitOn(t, f.followerRoot, "topic", f.first))
	for _, test := range []struct {
		target  string
		policy  core.RepositoryPolicy
		outcome core.RepositoryOutcome
	}{
		{f.first, core.RepositoryPolicy_FastForward, core.RepositoryOutcome_Ahead},
		{f.first, core.RepositoryPolicy_FastForwardOrFollow, core.RepositoryOutcome_Ahead},
		{theirs, core.RepositoryPolicy_FastForward, core.RepositoryOutcome_Diverged},
		{theirs, core.RepositoryPolicy_FastForwardOrFollow, core.RepositoryOutcome_Moved},
	} {
		_, _, results := f.transitionBranches(branchAction(t, "topic", ours, test.target, test.policy))
		verifyRootOutcome(t, results[0], test.outcome, false)
		expected := ours
		if test.outcome == core.RepositoryOutcome_Moved {
			expected = theirs
		}
		if tip := branchTip(f.followerRoot, "topic"); tip != expected {
			t.Errorf("incorrect commit after %s to %s: %s", test.policy, test.target, tip)
		}
	}
}

// TestEndpointGitModeBranchFailures tests that a branch that's checked out, or
// that has changed since the scan, is left alone, and that this doesn't prevent
// other actions from being applied.
func TestEndpointGitModeBranchFailures(t *testing.T) {
	f := newRootFixture(t, true)
	next := commitOn(t, f.sourceRoot, "next", f.first)
	for _, branch := range []string{"changed", "linked", "linked-deleted"} {
		mustGit(t, f.followerRoot, "branch", branch, f.first)
	}
	mustGit(t, f.followerRoot, "worktree", "add", "--quiet", filepath.Join(f.base, "linked"), "linked")
	mustGit(t, f.followerRoot, "worktree", "add", "--quiet", filepath.Join(f.base, "deleted"), "linked-deleted")
	changed := commitOn(t, f.followerRoot, "changed", f.first)
	unknown := strings.Repeat("12", len(f.first)/2)

	_, _, results := f.transitionBranches(
		branchAction(t, "changed", f.first, next, core.RepositoryPolicy_Follow),
		branchAction(t, "created", "", next, core.RepositoryPolicy_Follow),
		branchAction(t, "linked", f.first, next, core.RepositoryPolicy_Follow),
		branchAction(t, "linked-deleted", f.first, "", core.RepositoryPolicy_Follow),
		branchAction(t, "main", f.first, next, core.RepositoryPolicy_Follow),
		branchAction(t, "main/nested", "", next, core.RepositoryPolicy_Follow),
	)
	failed := core.RepositoryOutcome_Failed
	verifyRootOutcome(t, results[0], failed, true, "branch changed didn't follow", "changed here since the scan")
	verifyRootOutcome(t, results[1], core.RepositoryOutcome_Moved, false)
	verifyRootOutcome(t, results[2], failed, false, "branch linked didn't follow", "another worktree here", "linked")
	verifyRootOutcome(t, results[3], failed, false, "branch linked-deleted was deleted on the other endpoint", "another worktree here")
	verifyRootOutcome(t, results[4], failed, true, "branch main didn't follow", "checked out here since the scan")
	verifyRootOutcome(t, results[5], failed, false, "branch main/nested didn't follow", "Git couldn't change it")
	for branch, commit := range map[string]string{
		"changed": changed, "created": next, "linked": f.first, "linked-deleted": f.first, "main": f.first, "main/nested": "",
	} {
		if tip := branchTip(f.followerRoot, branch); tip != commit {
			t.Errorf("incorrect commit of branch %s: %q != %q", branch, tip, commit)
		}
	}

	// A commit that the source can't supply only affects the branches that
	// need it.
	_, _, results = f.transitionBranches(
		branchAction(t, "other", "", next, core.RepositoryPolicy_Follow),
		branchAction(t, "unknown", "", unknown, core.RepositoryPolicy_Follow),
	)
	verifyRootOutcome(t, results[0], core.RepositoryOutcome_Moved, false)
	verifyRootOutcome(t, results[1], failed, false, "branch unknown didn't follow", "isn't available here", "couldn't be supplied")
	if branchTip(f.followerRoot, "other") != next || branchTip(f.followerRoot, "unknown") != "" {
		t.Error("incorrect branches after failure to supply")
	}

	// Invalid actions are errors.
	if _, err := f.follower.TransitionBranches(context.Background(), []*core.RepositoryBranchAction{{Name: "a"}}); err == nil {
		t.Error("invalid action accepted")
	}
}

// TestEndpointGitModeBranchPollChange tests that poll-based watching wakes the
// session when a branch that isn't checked out changes.
func TestEndpointGitModeBranchPollChange(t *testing.T) {
	f := newRootFixture(t, false)
	e := newGitModeEndpoint(t, f.sourceRoot, synchronization.WatchMode_WatchModeForcePoll)
	ctx := context.Background()
	fingerprint := e.rootHeadFingerprint(ctx)
	if fingerprint == "" || strings.HasPrefix(fingerprint, "failed") {
		t.Fatal("no fingerprint:", fingerprint)
	}
	for _, change := range []func(){
		func() { mustGit(t, f.sourceRoot, "branch", "topic") },
		func() { commitOn(t, f.sourceRoot, "topic", f.first) },
		func() { mustGit(t, f.sourceRoot, "branch", "--move", "topic", "renamed") },
		func() { mustGit(t, f.sourceRoot, "branch", "--delete", "--force", "renamed") },
	} {
		change()
		next := e.rootHeadFingerprint(ctx)
		if next == fingerprint {
			t.Error("fingerprint unchanged:", next)
		}
		fingerprint = next
	}

	// Wait until polling has settled, and then for it to notice a branch.
	signals := e.pollSignal.Signals()
	for settled := false; !settled; {
		select {
		case <-signals:
		case <-time.After(2500 * time.Millisecond):
			settled = true
		}
	}
	mustGit(t, f.sourceRoot, "branch", "topic")
	select {
	case <-signals:
	case <-time.After(30 * time.Second):
		t.Error("branch didn't wake the session")
	}
}
