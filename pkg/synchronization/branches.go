package synchronization

import (
	"context"
	"fmt"

	"github.com/mutagen-io/mutagen/pkg/synchronization/core"
)

// branchSynchronization is the result of synchronizing the branches of the
// repositories at the endpoints' synchronization roots.
type branchSynchronization struct {
	// ancestor is the new ancestor.
	ancestor []*core.RepositoryBranch
	// conflicts are the conflicts between branches.
	conflicts []*core.RepositoryConflict
	// alphaProblems and betaProblems are the problems that prevented actions
	// from being applied on each endpoint.
	alphaProblems, betaProblems []*core.Problem
}

// synchronizeBranches synchronizes the branches of the repositories at the
// endpoints' synchronization roots in Git mode, other than those that the
// endpoints have checked out (see core.ReconcileRepositoryBranches), given the
// ancestor, the endpoints' snapshots, and the commit and branch that both
// endpoints have checked out by now, if they agree. It returns nil if the
// branches can't be compared, in which case the ancestor and any conflicts
// remain as they are. If an endpoint fails, then the result is returned along
// with the error, because some agreements may have become void (see
// core.RepositoryBranchReconciliation.Resolve), which has to be saved.
func (c *controller) synchronizeBranches(
	ctx context.Context,
	alpha, beta Endpoint,
	ancestor []*core.RepositoryBranch,
	αSnapshot, βSnapshot *core.Snapshot,
	agreed *core.Repository,
	mode core.SynchronizationMode,
) (*branchSynchronization, error) {
	// Reconcile the branches.
	c.stateLock.Lock()
	previousConflicts := c.state.BranchConflicts
	c.stateLock.UnlockWithoutNotify()
	reconciliation := core.ReconcileRepositoryBranches(ancestor, αSnapshot, βSnapshot, agreed, previousConflicts, mode)
	if reconciliation == nil {
		return nil, nil
	}

	// Stage the commits that each endpoint's actions need. What an endpoint is
	// missing also determines whether branches that it doesn't have anymore
	// are deleted on the other endpoint or restored.
	result := &branchSynchronization{conflicts: previousConflicts}
	var αMissing, βMissing [][]byte
	failure := func(format string, err error) (*branchSynchronization, error) {
		reconciliation.Resolve(αMissing, βMissing)
		result.ancestor, _ = reconciliation.Complete(nil, nil)
		return result, fmt.Errorf(format, err)
	}
	αMissing, αProblem, err := stageCommits(ctx, alpha, beta, reconciliation.AlphaActions())
	if err != nil {
		return failure("unable to stage commits on alpha: %w", err)
	} else if αProblem != nil {
		result.alphaProblems = append(result.alphaProblems, αProblem)
	}
	βMissing, βProblem, err := stageCommits(ctx, beta, alpha, reconciliation.BetaActions())
	if err != nil {
		return failure("unable to stage commits on beta: %w", err)
	} else if βProblem != nil {
		result.betaProblems = append(result.betaProblems, βProblem)
	}
	reconciliation.Resolve(αMissing, βMissing)

	// Apply the actions. Those whose commits couldn't be supplied are skipped,
	// since they could only fail for that reason, which has been reported.
	if αProblem == nil {
		αMissing = nil
	}
	αResults, αProblems, err := transitionBranches(ctx, alpha, reconciliation.AlphaActions(), αMissing)
	if err != nil {
		return failure("unable to change branches on alpha: %w", err)
	}
	result.alphaProblems = append(result.alphaProblems, αProblems...)
	if βProblem == nil {
		βMissing = nil
	}
	βResults, βProblems, err := transitionBranches(ctx, beta, reconciliation.BetaActions(), βMissing)
	if err != nil {
		return failure("unable to change branches on beta: %w", err)
	}
	result.betaProblems = append(result.betaProblems, βProblems...)

	// Determine the new ancestor and conflicts.
	result.ancestor, result.conflicts = reconciliation.Complete(αResults, βResults)
	return result, nil
}

// stageCommits stages the commits that branch actions need on the endpoint
// that they apply to (the follower), which the other endpoint (the source)
// supplies if the follower doesn't have them. It returns the commits that the
// follower was missing, if that's known, including on failure, and the problem
// that prevented the source from supplying them, if any.
func stageCommits(ctx context.Context, follower, source Endpoint, actions []*core.RepositoryBranchAction) ([][]byte, *core.Problem, error) {
	commits := core.RepositoryBranchTargets(actions)
	if len(commits) == 0 {
		return nil, nil, nil
	}
	missing, haves, receiver, err := follower.StageCommits(ctx, commits)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to begin staging: %w", err)
	} else if receiver == nil {
		return missing, nil, nil
	}
	problem, err := source.SupplyRepository(ctx, missing, haves, receiver)
	if err != nil {
		return missing, nil, fmt.Errorf("unable to supply objects: %w", err)
	}
	return missing, problem, nil
}

// transitionBranches applies branch actions on an endpoint, except for those
// whose targets are among the specified unavailable commits. It returns the
// results, in the order of the actions, which are nil for those that weren't
// applied, and any problems that they include.
func transitionBranches(ctx context.Context, endpoint Endpoint, actions []*core.RepositoryBranchAction, unavailable [][]byte) ([]*core.RepositoryResult, []*core.Problem, error) {
	// Determine the actions to apply.
	skipped := make(map[string]bool, len(unavailable))
	for _, commit := range unavailable {
		skipped[string(commit)] = true
	}
	var applied []*core.RepositoryBranchAction
	var indices []int
	for a, action := range actions {
		if !skipped[string(action.Target)] {
			applied = append(applied, action)
			indices = append(indices, a)
		}
	}
	results := make([]*core.RepositoryResult, len(actions))
	if len(applied) == 0 {
		return results, nil, nil
	}

	// Apply them.
	appliedResults, err := endpoint.TransitionBranches(ctx, applied)
	if err != nil {
		return nil, nil, err
	}
	var problems []*core.Problem
	for r, result := range appliedResults {
		results[indices[r]] = result
		if problem := result.GetProblem(); problem != nil {
			problems = append(problems, problem)
		}
	}
	return results, problems, nil
}
