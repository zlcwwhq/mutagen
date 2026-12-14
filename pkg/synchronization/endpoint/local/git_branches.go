package local

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/mutagen-io/mutagen/pkg/git"
	"github.com/mutagen-io/mutagen/pkg/synchronization"
	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
)

// rootBranches lists the branches of the repository at the root for a scan in
// Git mode (see core.Snapshot.Branches), without those that the session
// ignores and those whose names can't be transmitted.
func (e *endpoint) rootBranches(ctx context.Context) ([]*core.RepositoryBranch, error) {
	branches, err := git.Branches(ctx, e.root)
	if err != nil {
		return nil, err
	}
	var result []*core.RepositoryBranch
	for _, branch := range branches {
		described := &core.RepositoryBranch{Name: branch.Name, Commit: branch.Commit}
		if !utf8.ValidString(branch.Name) || described.EnsureValid() != nil || e.branchIgnorer(branch.Name) {
			continue
		}
		result = append(result, described)
	}
	return result, nil
}

// gitMissingHistory returns those of the specified commits, in hexadecimal
// form, that the repository in a directory doesn't have along with everything
// that they need (see gitHasHistory). The usual case, in which it has all of
// them, only takes a single command.
func gitMissingHistory(ctx context.Context, directory string, commits []string) map[string]bool {
	if len(commits) == 0 {
		return nil
	} else if _, err := git.RunWithInput(ctx, directory, strings.Join(commits, "\n")+"\n",
		"rev-list", "--objects", "--quiet", "--stdin", "--not", "--all",
	); err == nil {
		return nil
	}
	missing := make(map[string]bool)
	for _, commit := range commits {
		if !gitHasHistory(ctx, directory, commit) {
			missing[commit] = true
		}
	}
	return missing
}

// StageCommits implements synchronization.Endpoint.StageCommits.
func (e *endpoint) StageCommits(ctx context.Context, commits [][]byte) ([][]byte, [][]byte, synchronization.RepositoryReceiver, error) {
	// Verify that the commits can be received.
	if err := e.checkRepositoryWritable(); err != nil {
		return nil, nil, nil, err
	}

	// Forget about any previous staging.
	e.abandonRepositoryReceiver()
	e.repositoryProblem = ""

	// Determine the commits that are missing.
	names := make([]string, len(commits))
	for c, commit := range commits {
		names[c] = hex.EncodeToString(commit)
	}
	missingNames := gitMissingHistory(ctx, e.root, names)
	var missing [][]byte
	for c, commit := range commits {
		if missingNames[names[c]] {
			missing = append(missing, commit)
		}
	}
	if len(missing) == 0 {
		return nil, nil, nil, nil
	}

	// Determine the commits that can be left out of the pack, along with their
	// history, which are those that HEAD and the branches identify. If that
	// fails, then the pack is just larger than necessary.
	var haves [][]byte
	if head, _, err := git.Head(ctx, e.root); err == nil && head != nil {
		haves = append(haves, head)
	}
	if branches, err := git.Branches(ctx, e.root); err == nil {
		for _, branch := range branches {
			haves = append(haves, branch.Commit)
		}
	}

	// Start the receiver.
	if receiver := e.startRepositoryReceiver(e.root, ""); receiver != nil {
		return missing, haves, receiver, nil
	}
	return missing, nil, nil, nil
}

// TransitionBranches implements synchronization.Endpoint.TransitionBranches.
func (e *endpoint) TransitionBranches(ctx context.Context, actions []*core.RepositoryBranchAction) ([]*core.RepositoryResult, error) {
	// Verify that the actions can be applied.
	if err := e.checkRepositoryWritable(); err != nil {
		return nil, err
	}
	for _, action := range actions {
		if err := action.EnsureValid(); err != nil {
			return nil, fmt.Errorf("invalid branch action: %w", err)
		}
	}

	// Stop any receiver that wasn't finished.
	e.abandonRepositoryReceiver()

	// Determine the target commits that aren't available, and the branches that
	// are checked out, which can't be changed.
	var targets []string
	for _, target := range core.RepositoryBranchTargets(actions) {
		targets = append(targets, hex.EncodeToString(target))
	}
	missing := gitMissingHistory(ctx, e.root, targets)
	worktrees, worktreesErr := gitBranchWorktrees(ctx, e.root)

	// Apply the actions, starting with deletions, since Git doesn't allow a
	// branch to be created beneath the name of an existing one, or vice versa.
	results := make([]*core.RepositoryResult, len(actions))
	for _, deletions := range []bool{true, false} {
		for a, action := range actions {
			if (len(action.Target) == 0) != deletions {
				continue
			} else if worktreesErr != nil {
				results[a] = gitBranchFailure(action, false, "Git couldn't list worktrees here: %v", worktreesErr)
			} else if missing[hex.EncodeToString(action.Target)] {
				reason := e.repositoryProblem
				if reason == "" {
					reason = "it didn't arrive from the other endpoint in full"
				}
				results[a] = gitBranchFailure(action, false, "the commit isn't available here: %s", reason)
			} else {
				results[a] = e.applyBranchAction(ctx, action, worktrees[action.Name])
			}
		}
	}

	// Forget about the staging.
	e.repositoryProblem = ""
	return results, nil
}

// gitBranchFailure creates the result of a branch action that couldn't be
// applied, given the reason, which is a warning if the condition is transient.
func gitBranchFailure(action *core.RepositoryBranchAction, warning bool, format string, arguments ...any) *core.RepositoryResult {
	description := fmt.Sprintf("branch %s didn't follow the other endpoint to commit %s",
		action.Name, gitShortCommit(hex.EncodeToString(action.Target)))
	if len(action.Target) == 0 {
		description = fmt.Sprintf("branch %s was deleted on the other endpoint, but not here", action.Name)
	}
	return gitRootResult(core.RepositoryOutcome_Failed, description+", because "+fmt.Sprintf(format, arguments...), warning)
}

// applyBranchAction applies a branch action whose target commit is available,
// if it has one, for TransitionBranches. The worktree is the one that has the
// branch checked out, if any.
func (e *endpoint) applyBranchAction(ctx context.Context, action *core.RepositoryBranchAction, worktree string) *core.RepositoryResult {
	old, target := hex.EncodeToString(action.Old), hex.EncodeToString(action.Target)

	// Don't change a branch that's checked out, which would change what the
	// worktree's HEAD identifies, but not its index and files. The session
	// doesn't request that for the branch that the root has checked out, so if
	// it's that one, then it's only just been checked out.
	if worktree != "" {
		if head, err := git.Run(ctx, e.root, "symbolic-ref", "--quiet", "HEAD"); err == nil && head == "refs/heads/"+action.Name {
			return gitBranchFailure(action, true, "it was checked out here since the scan; the next synchronization cycle takes that into account")
		}
		return gitBranchFailure(action, false,
			"it's checked out in another worktree here (%s); switch that worktree to another branch (or run git worktree prune if it no longer exists), and the branch follows",
			worktree,
		)
	}

	// Apply the policy.
	if outcome, err := gitPolicyOutcome(ctx, e.root, action.Policy, old, target); err != nil {
		return gitBranchFailure(action, false, "Git couldn't compare the commits: %v", err)
	} else if outcome != core.RepositoryOutcome_Moved {
		return gitRootResult(outcome, "", false)
	}

	// Change the branch, as long as it's still at the old commit, or doesn't
	// exist if there's none.
	reference := "refs/heads/" + action.Name
	arguments := []string{"update-ref", "-m", gitFollowMessage, reference, target, old}
	if target == "" {
		arguments = []string{"update-ref", "-m", gitFollowMessage, "-d", reference, old}
	}
	if _, err := git.Run(ctx, e.root, arguments...); err != nil {
		// Determine whether the branch has changed since the scan, possibly
		// to the target, such as by another session with the same root. The
		// output is empty if it doesn't exist.
		current, currentErr := git.Run(ctx, e.root, "rev-parse", "--verify", "--quiet", reference)
		if currentErr != nil && !git.ExitedWith(currentErr, 1) {
			return gitBranchFailure(action, false, "Git couldn't examine it: %v", currentErr)
		} else if current == target {
			return gitRootResult(core.RepositoryOutcome_Moved, "", false)
		} else if current != old {
			return gitBranchFailure(action, true, "it changed here since the scan; the next synchronization cycle takes the change into account")
		}
		return gitBranchFailure(action, false, "Git couldn't change it: %v", err)
	}

	// Record a deletion, like git branch does, since the commit is all that's
	// needed to undo it, and deleting a branch also deletes its reflog.
	if target == "" {
		e.logger.Infof("Deleted branch %s (was %s) at the root, like the other endpoint", action.Name, old)
	}
	return gitRootResult(core.RepositoryOutcome_Moved, "", false)
}

// checkRepositoryWritable verifies that the endpoint can change the repository
// at its root. Failures indicate that the controller is malfunctioning.
func (e *endpoint) checkRepositoryWritable() error {
	if !e.gitMode {
		return errors.New("repository actions require Git mode")
	} else if e.readOnly {
		return errors.New("endpoint is in read-only mode")
	}
	return nil
}

// gitPolicyOutcome determines what a policy does about moving a reference in
// the repository in a directory from one commit to another, both of which it
// has, specified by their hexadecimal identifiers. It can always be moved if
// either is empty, i.e. if the reference is created or deleted. The outcome is
// core.RepositoryOutcome_Moved if the reference is to be moved.
func gitPolicyOutcome(ctx context.Context, directory string, policy core.RepositoryPolicy, old, target string) (core.RepositoryOutcome, error) {
	if policy == core.RepositoryPolicy_Follow || old == "" || target == "" {
		return core.RepositoryOutcome_Moved, nil
	} else if contained, err := gitIsAncestor(ctx, directory, old, target); err != nil {
		return core.RepositoryOutcome_Failed, err
	} else if contained {
		return core.RepositoryOutcome_Moved, nil
	} else if ahead, err := gitIsAncestor(ctx, directory, target, old); err != nil {
		return core.RepositoryOutcome_Failed, err
	} else if ahead {
		return core.RepositoryOutcome_Ahead, nil
	} else if policy == core.RepositoryPolicy_FastForward {
		return core.RepositoryOutcome_Diverged, nil
	}
	return core.RepositoryOutcome_Moved, nil
}
