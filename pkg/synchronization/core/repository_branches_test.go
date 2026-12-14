package core

import (
	"fmt"
	"strings"
	"testing"
)

// testingBranches creates a list of branches from a description that consists
// of the name of each branch, an equals sign, and the number of its commit (see
// testingRepositoryCommit), separated by spaces, e.g. "main=1 topic=2".
func testingBranches(description string) []*RepositoryBranch {
	var branches []*RepositoryBranch
	for _, branch := range strings.Fields(description) {
		name, commit, _ := strings.Cut(branch, "=")
		branches = append(branches, &RepositoryBranch{Name: name, Commit: testingRepositoryCommit(commit[0] - '0')})
	}
	return branches
}

// describeBranches reverses testingBranches.
func describeBranches(branches []*RepositoryBranch) string {
	var descriptions []string
	for _, branch := range branches {
		descriptions = append(descriptions, fmt.Sprintf("%s=%d", branch.Name, branch.Commit[0]))
	}
	return strings.Join(descriptions, " ")
}

// testingBranchSnapshot creates a snapshot of a root whose repository has a
// branch checked out (or no repository if it's empty), and has the branches
// with the specified description (see testingBranches), including that one,
// unless it doesn't have any commits.
func testingBranchSnapshot(head, branches string) *Snapshot {
	if head == "" {
		return &Snapshot{}
	}
	snapshot := &Snapshot{Repository: &Repository{Branch: head}, Branches: testingBranches(branches)}
	for _, branch := range snapshot.Branches {
		if branch.Name == head {
			snapshot.Repository.Commit = branch.Commit
		}
	}
	return snapshot
}

// describeBranchActions describes branch actions, separated by commas: the name
// of each branch, its old and target commits, and the policy, if it isn't
// RepositoryPolicy_Follow.
func describeBranchActions(t *testing.T, actions []*RepositoryBranchAction) string {
	t.Helper()
	commit := func(commit []byte) string {
		if len(commit) == 0 {
			return "none"
		}
		return fmt.Sprint(commit[0])
	}
	var descriptions []string
	for _, action := range actions {
		if err := action.EnsureValid(); err != nil {
			t.Errorf("invalid action: %v", err)
		}
		description := fmt.Sprintf("%s %s->%s", action.Name, commit(action.Old), commit(action.Target))
		switch action.Policy {
		case RepositoryPolicy_FastForward:
			description += " ff"
		case RepositoryPolicy_FastForwardOrFollow:
			description += " ff-or-follow"
		}
		descriptions = append(descriptions, description)
	}
	return strings.Join(descriptions, ", ")
}

// TestReconcileRepositoryBranches tests ReconcileRepositoryBranches and
// Resolve.
func TestReconcileRepositoryBranches(t *testing.T) {
	safe := SynchronizationMode_SynchronizationModeTwoWaySafe
	resolved := SynchronizationMode_SynchronizationModeTwoWayResolved
	oneWay := SynchronizationMode_SynchronizationModeOneWaySafe
	replica := SynchronizationMode_SynchronizationModeOneWayReplica
	testCases := []struct {
		description string
		modes       []SynchronizationMode
		// ancestor, alpha, and beta describe branches (see testingBranches).
		ancestor, alpha, beta string
		// alphaHead and betaHead are the branches that are checked out, which
		// default to main. A dash means that there's no repository.
		alphaHead, betaHead string
		// agreed describes the branch on which HEADs agree, if they do.
		agreed string
		// alphaMissing and betaMissing are the commits that the endpoints are
		// missing.
		alphaMissing, betaMissing [][]byte
		// alphaActions and betaActions describe the expected actions (see
		// describeBranchActions).
		alphaActions, betaActions string
		// expected is the expected ancestor without any results.
		expected string
	}{
		{description: "agreement", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			alpha: "main=1 topic=2", beta: "main=1 topic=2", agreed: "main=1",
			expected: "main=1 topic=2"},
		{description: "creation on alpha", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			ancestor: "main=1", alpha: "main=1 topic=2", beta: "main=1", agreed: "main=1",
			betaActions: "topic none->2", expected: "main=1"},
		{description: "creation on beta", modes: []SynchronizationMode{safe, resolved},
			ancestor: "main=1", alpha: "main=1", beta: "main=1 topic=2", agreed: "main=1",
			alphaActions: "topic none->2", expected: "main=1"},
		{description: "creation on beta in one-way modes", modes: []SynchronizationMode{oneWay, replica},
			ancestor: "main=1", alpha: "main=1", beta: "main=1 topic=2", agreed: "main=1",
			expected: "main=1"},
		{description: "move on alpha", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=3", beta: "main=1 topic=2", agreed: "main=1",
			betaActions: "topic 2->3", expected: "main=1 topic=2"},
		{description: "move on beta", modes: []SynchronizationMode{safe, resolved},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=2", beta: "main=1 topic=3", agreed: "main=1",
			alphaActions: "topic 2->3", expected: "main=1 topic=2"},
		{description: "move on beta of a replica", modes: []SynchronizationMode{replica},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=2", beta: "main=1 topic=3", agreed: "main=1",
			betaActions: "topic 3->2", expected: "main=1 topic=2"},
		{description: "moves on both", modes: []SynchronizationMode{safe},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=3", beta: "main=1 topic=4", agreed: "main=1",
			alphaActions: "topic 3->4 ff", betaActions: "topic 4->3 ff", expected: "main=1 topic=2"},
		{description: "moves on both, with alpha winning", modes: []SynchronizationMode{resolved},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=3", beta: "main=1 topic=4", agreed: "main=1",
			alphaActions: "topic 3->4 ff", betaActions: "topic 4->3 ff-or-follow", expected: "main=1 topic=2"},
		{description: "no agreement", modes: []SynchronizationMode{safe, resolved},
			alpha: "main=1 topic=3", beta: "main=1 topic=4", agreed: "main=1",
			alphaActions: "topic 3->4 ff", betaActions: "topic 4->3 ff", expected: "main=1"},
		{description: "deletion on alpha", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			ancestor: "main=1 topic=2", alpha: "main=1", beta: "main=1 topic=2", agreed: "main=1",
			betaActions: "topic 2->none", expected: "main=1 topic=2"},
		{description: "deletion on beta", modes: []SynchronizationMode{safe, resolved},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=2", beta: "main=1", agreed: "main=1",
			alphaActions: "topic 2->none", expected: "main=1 topic=2"},
		{description: "deletion on beta in one-way modes", modes: []SynchronizationMode{oneWay, replica},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=2", beta: "main=1", agreed: "main=1",
			betaActions: "topic none->2", expected: "main=1 topic=2"},
		{description: "deletion on both", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			ancestor: "main=1 topic=2", alpha: "main=1", beta: "main=1", agreed: "main=1",
			expected: "main=1"},
		{description: "deletion on alpha of a branch with new commits", modes: []SynchronizationMode{safe, resolved},
			ancestor: "main=1 topic=2", alpha: "main=1", beta: "main=1 topic=3", agreed: "main=1",
			alphaActions: "topic none->3", expected: "main=1 topic=2"},
		{description: "deletion on alpha of a branch with new commits, one-way", modes: []SynchronizationMode{oneWay},
			ancestor: "main=1 topic=2", alpha: "main=1", beta: "main=1 topic=3", agreed: "main=1",
			expected: "main=1"},
		{description: "deletion on alpha of a branch with new commits on a replica", modes: []SynchronizationMode{replica},
			ancestor: "main=1 topic=2", alpha: "main=1", beta: "main=1 topic=3", agreed: "main=1",
			betaActions: "topic 3->none", expected: "main=1 topic=2"},
		{description: "deletion on beta of a branch with new commits", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=3", beta: "main=1", agreed: "main=1",
			betaActions: "topic none->3", expected: "main=1 topic=2"},
		{description: "alpha replaced by another clone", modes: []SynchronizationMode{safe, resolved},
			ancestor: "main=1 topic=2", alpha: "main=1", beta: "main=1 topic=2", agreed: "main=1",
			alphaMissing: [][]byte{testingRepositoryCommit(2)},
			alphaActions: "topic none->2", expected: "main=1"},
		{description: "beta replaced by another clone", modes: []SynchronizationMode{safe, resolved},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=2", beta: "main=1", agreed: "main=1",
			betaMissing: [][]byte{testingRepositoryCommit(2)},
			betaActions: "topic none->2", expected: "main=1"},
		{description: "attached repository", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=2", betaHead: "-", agreed: "main=1",
			betaActions: "topic none->2", expected: "main=1"},
		{description: "new repository without commits", modes: []SynchronizationMode{safe, resolved},
			ancestor: "main=1 topic=2", alpha: "main=1 topic=2", agreed: "main=1",
			betaActions: "topic none->2", expected: "main=1"},
		{description: "HEAD moved to a new branch", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			ancestor: "main=1", alpha: "main=2 topic=3", beta: "main=1", alphaHead: "topic", agreed: "topic=3",
			betaActions: "main 1->2", expected: "main=1 topic=3"},
		{description: "different branches checked out", modes: []SynchronizationMode{safe, resolved},
			ancestor: "a=1 b=1", alpha: "a=2 b=1", beta: "a=1 b=3", alphaHead: "a", betaHead: "b",
			alphaActions: "b 1->3", betaActions: "a 1->2", expected: "a=1 b=1"},
		{description: "checked out where it would change", modes: []SynchronizationMode{safe, resolved},
			ancestor: "a=1 b=1", alpha: "a=1 b=3", beta: "a=2", alphaHead: "a", betaHead: "b",
			expected: "a=1 b=1"},
		{description: "deleted, but checked out", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			ancestor: "a=1 b=1", alpha: "a=1", beta: "a=1 b=1", alphaHead: "a", betaHead: "b",
			expected: "a=1 b=1"},
		{description: "checked out on both while they disagree", modes: []SynchronizationMode{safe, resolved, oneWay, replica},
			ancestor: "main=1", alpha: "main=2", beta: "main=3",
			expected: "main=1"},
	}
	for _, test := range testCases {
		for _, mode := range test.modes {
			t.Run(test.description+"/"+mode.Description(), func(t *testing.T) {
				snapshot := func(head, branches string) *Snapshot {
					if head == "" {
						head = "main"
					} else if head == "-" {
						head = ""
					}
					return testingBranchSnapshot(head, branches)
				}
				var agreed *Repository
				if test.agreed != "" {
					branch := testingBranches(test.agreed)[0]
					agreed = &Repository{Commit: branch.Commit, Branch: branch.Name}
				}
				result := ReconcileRepositoryBranches(
					testingBranches(test.ancestor),
					snapshot(test.alphaHead, test.alpha), snapshot(test.betaHead, test.beta),
					agreed, nil, mode,
				)
				if result == nil {
					t.Fatal("no reconciliation")
				}
				for range 2 {
					result.Resolve(test.alphaMissing, test.betaMissing)
					if actions := describeBranchActions(t, result.AlphaActions()); actions != test.alphaActions {
						t.Errorf("incorrect alpha actions: %q != %q", actions, test.alphaActions)
					}
					if actions := describeBranchActions(t, result.BetaActions()); actions != test.betaActions {
						t.Errorf("incorrect beta actions: %q != %q", actions, test.betaActions)
					}
				}
				ancestor, conflicts := result.Complete(nil, nil)
				if actual := describeBranches(ancestor); actual != test.expected {
					t.Errorf("incorrect ancestor: %q != %q", actual, test.expected)
				} else if err := ensureValidBranches(ancestor); err != nil {
					t.Error("invalid ancestor:", err)
				}
				if len(conflicts) > 0 {
					t.Error("unexpected conflicts:", conflicts)
				}
			})
		}
	}
}

// TestReconcileRepositoryBranchesIncomparable tests that there's no
// reconciliation if a repository is unavailable or missing.
func TestReconcileRepositoryBranchesIncomparable(t *testing.T) {
	mode := SynchronizationMode_SynchronizationModeTwoWaySafe
	available := testingBranchSnapshot("main", "main=1 topic=2")
	unavailable := &Snapshot{Repository: &Repository{Unavailable: "a rebase is in progress"}}
	for _, other := range []*Snapshot{unavailable, {}} {
		if ReconcileRepositoryBranches(nil, available, other, nil, nil, mode) != nil {
			t.Error("reconciliation with beta:", other)
		}
		if ReconcileRepositoryBranches(nil, other, available, nil, nil, mode) != nil {
			t.Error("reconciliation with alpha:", other)
		}
	}
}

// TestReconcileRepositoryBranchesComplete tests the ancestor and conflicts that
// result from the results of actions.
func TestReconcileRepositoryBranchesComplete(t *testing.T) {
	result := func(outcome RepositoryOutcome) *RepositoryResult { return &RepositoryResult{Outcome: outcome} }
	moved, ahead := result(RepositoryOutcome_Moved), result(RepositoryOutcome_Ahead)
	diverged, failed := result(RepositoryOutcome_Diverged), result(RepositoryOutcome_Failed)

	// Create a reconciliation with each kind of action. The diverged branch
	// conflicts, and the one that's ahead on alpha is fast-forwarded on beta.
	ancestor := testingBranches("ahead=1 deleted=1 diverged=1 failed=1 main=1 moved=1")
	alpha := testingBranchSnapshot("main", "ahead=2 created=2 diverged=2 failed=2 main=1 moved=1")
	beta := testingBranchSnapshot("main", "ahead=3 deleted=1 diverged=3 failed=1 main=1 moved=2")
	main := testingRepository("main", 1)
	mode := SynchronizationMode_SynchronizationModeTwoWaySafe
	reconcile := func(conflicts []*RepositoryConflict) *RepositoryBranchReconciliation {
		result := ReconcileRepositoryBranches(ancestor, alpha, beta, main, conflicts, mode)
		result.Resolve(nil, nil)
		return result
	}
	reconciliation := reconcile(nil)
	if actions := describeBranchActions(t, reconciliation.AlphaActions()); actions != "ahead 2->3 ff, diverged 2->3 ff, moved 1->2" {
		t.Fatal("incorrect alpha actions:", actions)
	} else if actions := describeBranchActions(t, reconciliation.BetaActions()); actions != "ahead 3->2 ff, created none->2, deleted 1->none, diverged 3->2 ff, failed 1->2" {
		t.Fatal("incorrect beta actions:", actions)
	}
	newAncestor, conflicts := reconciliation.Complete(
		[]*RepositoryResult{ahead, diverged, moved},
		[]*RepositoryResult{moved, moved, moved, diverged, failed},
	)
	if actual := describeBranches(newAncestor); actual != "ahead=2 created=2 diverged=1 failed=1 main=1 moved=2" {
		t.Error("incorrect ancestor:", actual)
	}
	if len(conflicts) != 1 || conflicts[0].Alpha.Branch != "diverged" || conflicts[0].Alpha.Commit[0] != 2 ||
		conflicts[0].Beta.Commit[0] != 3 || conflicts[0].Ancestor.GetCommit()[0] != 1 {
		t.Fatal("incorrect conflicts:", conflicts)
	} else if err := EnsureRepositoryBranchConflictsValid(conflicts); err != nil {
		t.Error("invalid conflicts:", err)
	}

	// The conflict remains without comparing the same commits again, until one
	// of them changes.
	reconciliation = reconcile(conflicts)
	if actions := describeBranchActions(t, reconciliation.AlphaActions()); strings.Contains(actions, "diverged") {
		t.Error("known conflict has alpha action:", actions)
	} else if actions := describeBranchActions(t, reconciliation.BetaActions()); strings.Contains(actions, "diverged") {
		t.Error("known conflict has beta action:", actions)
	}
	if newAncestor, again := reconciliation.Complete(nil, nil); len(again) != 1 || again[0] != conflicts[0] {
		t.Error("incorrect conflicts after known conflict:", again)
	} else if !strings.Contains(describeBranches(newAncestor), "diverged=1") {
		t.Error("ancestor not kept for known conflict:", describeBranches(newAncestor))
	}
	beta = testingBranchSnapshot("main", "ahead=3 deleted=1 diverged=4 failed=1 main=1 moved=2")
	if actions := describeBranchActions(t, reconcile(conflicts).AlphaActions()); !strings.Contains(actions, "diverged 2->4 ff") {
		t.Error("changed conflict has no alpha action:", actions)
	}

	// In the one-way-safe mode, beta's commits conflict without any actions.
	reconciliation = ReconcileRepositoryBranches(
		testingBranches("topic=1"), testingBranchSnapshot("main", "main=1 topic=1"), testingBranchSnapshot("main", "main=1 topic=2"),
		main, nil, SynchronizationMode_SynchronizationModeOneWaySafe,
	)
	if len(reconciliation.AlphaActions()) > 0 || len(reconciliation.BetaActions()) > 0 {
		t.Error("actions for beta's commits in one-way-safe mode")
	}
	if _, conflicts := reconciliation.Complete(nil, nil); len(conflicts) != 1 {
		t.Error("beta's commits don't conflict in one-way-safe mode:", conflicts)
	}
}

// TestReconcileRepositoryIgnoredBranch tests that HEADs are independent while
// either endpoint has an ignored branch checked out, in which case there's no
// agreement either.
func TestReconcileRepositoryIgnoredBranch(t *testing.T) {
	main1, main2 := testingRepository("main", 1), testingRepository("main", 2)
	ignored := &Repository{Commit: testingRepositoryCommit(3), Branch: "local/topic", BranchIgnored: true}
	for _, endpoints := range [][2]*Repository{{ignored, main2}, {main2, ignored}, {ignored, nil}, {ignored, ignored}} {
		reconciliation := ReconcileRepository(main1, endpoints[0], endpoints[1], SynchronizationMode_SynchronizationModeTwoWaySafe)
		if reconciliation == nil || reconciliation.AlphaAction != nil || reconciliation.BetaAction != nil {
			t.Error("incorrect reconciliation:", reconciliation)
			continue
		}
		if ancestor, conflict := reconciliation.Complete(nil, nil); !ancestor.Equal(main1) || conflict != nil {
			t.Errorf("incorrect ancestor or conflict: %v, %v", ancestor, conflict)
		} else if reconciliation.Agreed() != nil {
			t.Error("agreement with an ignored branch:", reconciliation.Agreed())
		}
	}
}

// TestRepositoryBranchValidation tests the validation of branches, of actions
// on them, and of conflicts about them.
func TestRepositoryBranchValidation(t *testing.T) {
	commit := testingRepositoryCommit(1)
	for _, branches := range [][]*RepositoryBranch{
		{nil},
		{{Name: "", Commit: commit}},
		{{Name: "-f", Commit: commit}},
		{{Name: "main"}},
		{{Name: "main", Commit: commit[1:]}},
		testingBranches("b=1 a=1"),
		testingBranches("a=1 a=1"),
	} {
		if ensureValidBranches(branches) == nil {
			t.Error("invalid branches accepted:", branches)
		}
	}
	for _, action := range []*RepositoryBranchAction{
		nil,
		{Name: "a..b", Target: commit},
		{Name: "a"},
		{Name: "a", Old: commit[1:], Target: commit},
		{Name: "a", Old: commit, Target: commit[1:]},
		{Name: "a", Old: commit, Target: commit, Policy: 5},
		{Name: "a", Target: commit, Policy: RepositoryPolicy_FastForward},
		{Name: "a", Old: commit, Policy: RepositoryPolicy_FastForwardOrFollow},
	} {
		if action.EnsureValid() == nil {
			t.Error("invalid action accepted:", action)
		}
	}
	for _, conflict := range []*RepositoryConflict{
		nil,
		{Alpha: testingRepository("a", 1), Beta: testingRepository("b", 2)},
		{Alpha: testingRepository("", 1), Beta: testingRepository("", 2)},
	} {
		if EnsureRepositoryBranchConflictsValid([]*RepositoryConflict{conflict}) == nil {
			t.Error("invalid conflict accepted:", conflict)
		}
	}

	// Branches are only valid in a snapshot with an available repository, and
	// in an archive if they're in order.
	if (&Snapshot{Branches: testingBranches("a=1")}).EnsureValid() == nil {
		t.Error("snapshot with branches but no repository accepted")
	} else if err := testingBranchSnapshot("a", "a=1 b=2").EnsureValid(); err != nil {
		t.Error("valid snapshot rejected:", err)
	} else if (&Archive{Branches: testingBranches("b=1 a=1")}).EnsureValid(true) == nil {
		t.Error("archive with unordered branches accepted")
	}
}
