package core

import (
	"bytes"
	"errors"
	"slices"
)

// EnsureValid ensures that RepositoryBranch's invariants are respected.
func (b *RepositoryBranch) EnsureValid() error {
	if b == nil {
		return errors.New("nil branch")
	} else if !validBranch(b.Name) {
		return errors.New("invalid branch name")
	} else if !validCommit(b.Commit) {
		return errors.New("invalid branch commit")
	}
	return nil
}

// ensureValidBranches ensures that a list of branches consists of valid
// branches that are sorted by name, without duplicates.
func ensureValidBranches(branches []*RepositoryBranch) error {
	for b, branch := range branches {
		if err := branch.EnsureValid(); err != nil {
			return err
		} else if b > 0 && branches[b-1].Name >= branch.Name {
			return errors.New("branches not in order")
		}
	}
	return nil
}

// RepositoryBranchesEqual determines whether or not two lists of branches,
// which must be sorted by name, have the same branches at the same commits.
func RepositoryBranchesEqual(first, second []*RepositoryBranch) bool {
	return slices.EqualFunc(first, second, func(first, second *RepositoryBranch) bool {
		return first.Name == second.Name && bytes.Equal(first.Commit, second.Commit)
	})
}

// EnsureValid ensures that RepositoryBranchAction's invariants are respected.
func (a *RepositoryBranchAction) EnsureValid() error {
	// A nil action is not valid.
	if a == nil {
		return errors.New("nil branch action")
	}

	// Ensure that the name and the commits are valid, and that there's at
	// least one commit, since there's otherwise nothing to do.
	if !validBranch(a.Name) {
		return errors.New("invalid branch name")
	} else if len(a.Old) > 0 && !validCommit(a.Old) {
		return errors.New("invalid old commit")
	} else if len(a.Target) > 0 && !validCommit(a.Target) {
		return errors.New("invalid target commit")
	} else if len(a.Old) == 0 && len(a.Target) == 0 {
		return errors.New("branch action without commits")
	}

	// Ensure that the policy is valid. Creation and deletion are always
	// unconditional.
	if !a.Policy.Supported() {
		return errors.New("invalid repository policy")
	} else if (len(a.Old) == 0 || len(a.Target) == 0) && a.Policy != RepositoryPolicy_Follow {
		return errors.New("conditional creation or deletion of branch")
	}

	// Success.
	return nil
}

// branchReconciliation is the part of a RepositoryBranchReconciliation that
// concerns a single branch.
type branchReconciliation struct {
	// name is the name of the branch.
	name string
	// ancestor is the commit on which both endpoints last agreed for the
	// branch, or nil if they never have, or if the agreement is void.
	ancestor []byte
	// both is the reconciliation of the branch's commits if both endpoints
	// have the branch, as if each had it checked out, and nil otherwise. Its
	// actions are those that alpha and beta are based on.
	both *RepositoryReconciliation
	// alpha and beta are the actions to apply on each endpoint, if any.
	alpha, beta *RepositoryBranchAction
	// deleted indicates that one endpoint doesn't have the branch anymore,
	// while the other still has it at the ancestor, in a mode in which either
	// endpoint's changes are propagated. The former's action then restores the
	// branch, and the latter's, if any, deletes it, until Resolve removes one
	// of them.
	deleted bool
}

// RepositoryBranchReconciliation is the result of reconciling the branches of
// the repositories at both endpoints' synchronization roots in Git mode (see
// ReconcileRepositoryBranches). It consists of the actions to apply to them,
// and determines the new ancestor and conflicts once they've been applied (see
// Complete).
type RepositoryBranchReconciliation struct {
	// branches are the reconciliations of the individual branches, sorted by
	// name.
	branches []*branchReconciliation
}

// branchCommits converts a list of branches to a map from their names to their
// commits.
func branchCommits(branches []*RepositoryBranch) map[string][]byte {
	result := make(map[string][]byte, len(branches))
	for _, branch := range branches {
		result[branch.Name] = branch.Commit
	}
	return result
}

// ReconcileRepositoryBranches reconciles the branches of the repositories at
// both endpoints' synchronization roots in Git mode (see Snapshot.Branches)
// with the commits on which they last agreed for each branch (the ancestor),
// according to the synchronization mode. It's used once the action that moves
// HEAD (see ReconcileRepository), if any, has been applied, and agreed is the
// commit and branch that both endpoints then have checked out, or nil if they
// still disagree. The conflicts are those that the previous reconciliation
// determined, which saves comparing the same commits again. It returns nil if
// there's nothing to compare, because a repository is unavailable or missing.
//
// The branch on which HEADs agree is up to date by definition, and a branch
// that only one endpoint has checked out is never changed there, since that
// would change what HEAD identifies without its index. Each other branch is
// treated like HEAD's: a branch that only one endpoint moved is followed by the
// other, and if both moved it, or if they never agreed, then it's
// fast-forwarded to whichever commit contains the other, and otherwise
// conflicts, unless alpha takes precedence (see ReconcileRepository). A branch
// that only one endpoint has is created on the other, unless they've agreed on
// it, in which case it's been deleted, and it's deleted on the other, too,
// unless it has new commits there, in which case it's created again. In one-way
// modes, branches are only created on beta, those that only beta has are left
// alone, and beta deleting a branch is undone. In the one-way-replica mode,
// alpha deleting a branch takes precedence over beta's commits.
func ReconcileRepositoryBranches(
	ancestor []*RepositoryBranch,
	alpha, beta *Snapshot,
	agreed *Repository,
	conflicts []*RepositoryConflict,
	mode SynchronizationMode,
) *RepositoryBranchReconciliation {
	// If either repository is unavailable or missing, then there's nothing to
	// compare, unless the missing one has just been attached, in which case it
	// only has the branch on which HEADs agree.
	alphaRepository, betaRepository := alpha.Repository, beta.Repository
	if alphaRepository.GetUnavailable() != "" || betaRepository.GetUnavailable() != "" {
		return nil
	} else if (alphaRepository == nil || betaRepository == nil) && agreed == nil {
		return nil
	}

	// If either repository is new, then it hasn't deleted any branches, so
	// previous agreements, which were with another repository, are void.
	ancestorCommits := branchCommits(ancestor)
	alphaCommits, betaCommits := branchCommits(alpha.Branches), branchCommits(beta.Branches)
	if (len(alphaRepository.GetCommit()) == 0 && len(alphaCommits) == 0) ||
		(len(betaRepository.GetCommit()) == 0 && len(betaCommits) == 0) {
		ancestorCommits = nil
	}

	// Determine the branch that each endpoint has checked out.
	alphaHead, betaHead := alphaRepository.GetBranch(), betaRepository.GetBranch()
	if agreed != nil {
		alphaHead, betaHead = agreed.Branch, agreed.Branch
	}

	// Index the previous conflicts by branch.
	previous := make(map[string]*RepositoryConflict, len(conflicts))
	for _, conflict := range conflicts {
		previous[conflict.Alpha.Branch] = conflict
	}

	// Determine the names of all branches.
	var names []string
	for _, commits := range []map[string][]byte{ancestorCommits, alphaCommits, betaCommits} {
		for name := range commits {
			names = append(names, name)
		}
	}
	if agreed != nil && agreed.Branch != "" {
		names = append(names, agreed.Branch)
	}
	slices.Sort(names)
	names = slices.Compact(names)

	// Reconcile each branch.
	result := &RepositoryBranchReconciliation{}
	for _, name := range names {
		branch := &branchReconciliation{name: name, ancestor: ancestorCommits[name]}
		result.branches = append(result.branches, branch)
		alphaCommit, betaCommit := alphaCommits[name], betaCommits[name]

		// If HEADs agree on the branch, then so do the endpoints. If both have
		// it checked out, but disagree, then that's for ReconcileRepository to
		// resolve. A branch that an endpoint has checked out, but doesn't
		// have, has no commits yet, and it can't be created without affecting
		// HEAD.
		if agreed != nil && name == agreed.Branch {
			branch.ancestor = agreed.Commit
			continue
		} else if name == alphaHead && (name == betaHead || alphaCommit == nil) {
			continue
		} else if name == betaHead && betaCommit == nil {
			continue
		}

		// Reconcile the branch, without changing it where it's checked out.
		branch.reconcile(alphaCommit, betaCommit, previous[name], mode)
		if name == alphaHead {
			branch.alpha = nil
		} else if name == betaHead {
			branch.beta = nil
		}
	}
	return result
}

// reconcile determines the actions for a branch, given its commit on each
// endpoint (which is nil if the endpoint doesn't have it) and the conflict that
// the previous reconciliation determined for it, if any.
func (b *branchReconciliation) reconcile(alpha, beta []byte, previous *RepositoryConflict, mode SynchronizationMode) {
	// Create a function that describes a commit like a repository that has the
	// branch checked out, which is nil for a nil commit.
	repository := func(commit []byte) *Repository {
		if commit == nil {
			return nil
		}
		return &Repository{Commit: commit, Branch: b.name}
	}

	// If both endpoints have the branch, then treat it like HEAD. Commits that
	// have conflicted before still do, so there's no need for the endpoints to
	// compare them again.
	if alpha != nil && beta != nil {
		if previous != nil && bytes.Equal(previous.Alpha.Commit, alpha) && bytes.Equal(previous.Beta.Commit, beta) {
			b.both = &RepositoryReconciliation{ancestor: repository(b.ancestor), conflict: previous, immediate: true}
			return
		}
		b.both = ReconcileRepository(repository(b.ancestor), repository(alpha), repository(beta), mode)
		if action := b.both.AlphaAction; action != nil {
			b.alpha = &RepositoryBranchAction{Name: b.name, Old: alpha, Target: beta, Policy: action.Policy}
		}
		if action := b.both.BetaAction; action != nil {
			b.beta = &RepositoryBranchAction{Name: b.name, Old: beta, Target: alpha, Policy: action.Policy}
		}
		return
	}

	// If neither endpoint has the branch anymore, then there's nothing to
	// remember.
	if alpha == nil && beta == nil {
		b.ancestor = nil
		return
	}

	// Handle one-way modes, in which only beta changes. A branch that only beta
	// has is deleted if alpha deleted it, as long as beta hasn't moved it or is
	// a replica, and it's otherwise none of the session's business.
	create := func(commit []byte) *RepositoryBranchAction {
		return &RepositoryBranchAction{Name: b.name, Target: commit}
	}
	remove := func(commit []byte) *RepositoryBranchAction {
		return &RepositoryBranchAction{Name: b.name, Old: commit}
	}
	replica := mode == SynchronizationMode_SynchronizationModeOneWayReplica
	if replica || mode == SynchronizationMode_SynchronizationModeOneWaySafe {
		if alpha != nil {
			b.beta = create(alpha)
		} else if b.ancestor != nil && (replica || bytes.Equal(beta, b.ancestor)) {
			b.beta = remove(beta)
		} else {
			b.ancestor = nil
		}
		return
	}

	// In two-way modes, a branch that one endpoint is missing is created there,
	// unless that endpoint deleted it while the other didn't move it, which
	// Resolve has to confirm.
	if alpha == nil {
		b.alpha = create(beta)
		if b.deleted = bytes.Equal(beta, b.ancestor); b.deleted {
			b.beta = remove(beta)
		}
	} else {
		b.beta = create(alpha)
		if b.deleted = bytes.Equal(alpha, b.ancestor); b.deleted {
			b.alpha = remove(alpha)
		}
	}
}

// AlphaActions returns the actions to apply on alpha, sorted by branch name.
func (r *RepositoryBranchReconciliation) AlphaActions() []*RepositoryBranchAction {
	var actions []*RepositoryBranchAction
	for _, branch := range r.branches {
		if branch.alpha != nil {
			actions = append(actions, branch.alpha)
		}
	}
	return actions
}

// BetaActions returns the actions to apply on beta, sorted by branch name.
func (r *RepositoryBranchReconciliation) BetaActions() []*RepositoryBranchAction {
	var actions []*RepositoryBranchAction
	for _, branch := range r.branches {
		if branch.beta != nil {
			actions = append(actions, branch.beta)
		}
	}
	return actions
}

// RepositoryBranchTargets returns the commits that branch actions need, sorted
// and without duplicates.
func RepositoryBranchTargets(actions []*RepositoryBranchAction) [][]byte {
	var commits [][]byte
	for _, action := range actions {
		if len(action.Target) > 0 {
			commits = append(commits, action.Target)
		}
	}
	slices.SortFunc(commits, bytes.Compare)
	return slices.CompactFunc(commits, bytes.Equal)
}

// Resolve determines what to do about branches that an endpoint no longer has,
// given the targets of each endpoint's actions (see RepositoryBranchTargets)
// that the endpoint was missing before any were supplied. It has to be called
// before any action is applied, and it removes the ones that don't apply.
// Calling it again has no effect.
//
// Deleting a branch doesn't remove its commit, which Git keeps for weeks. So an
// endpoint that still has the commit has deleted the branch, and the other
// endpoint deletes it as well. But if the commit is gone, too, then it's the
// repository that was replaced, such as by cloning it again, and the new one
// just never had the branch. Deleting it on the other endpoint could then lose
// the only copy of its commits, so it's restored instead, and the agreement is
// void, since the endpoint has the commit from now on. A new repository that
// does have the commit, such as from a remote-tracking branch, can't be told
// apart, but then no commits can be lost.
func (r *RepositoryBranchReconciliation) Resolve(alphaMissing, betaMissing [][]byte) {
	for _, branch := range r.branches {
		if !branch.deleted {
			continue
		}
		branch.deleted = false
		restoration, removal, missing := &branch.alpha, &branch.beta, alphaMissing
		if branch.alpha == nil || len(branch.alpha.Target) == 0 {
			restoration, removal, missing = &branch.beta, &branch.alpha, betaMissing
		}
		if slices.ContainsFunc(missing, func(commit []byte) bool { return bytes.Equal(commit, branch.ancestor) }) {
			*removal = nil
			branch.ancestor = nil
		} else {
			*restoration = nil
		}
	}
}

// Complete determines the new ancestor and conflicts once the reconciliation's
// actions have been applied, given their results, in the order of AlphaActions
// and BetaActions. A nil result means that an action wasn't applied, and nil
// results mean that none of the endpoint's actions were. Actions that failed
// leave the branch's ancestor as it is, so that the next synchronization cycle
// tries again.
func (r *RepositoryBranchReconciliation) Complete(alphaResults, betaResults []*RepositoryResult) ([]*RepositoryBranch, []*RepositoryConflict) {
	var ancestor []*RepositoryBranch
	var conflicts []*RepositoryConflict
	for _, branch := range r.branches {
		// Extract the results of the branch's actions.
		var alpha, beta *RepositoryResult
		if branch.alpha != nil && len(alphaResults) > 0 {
			alpha, alphaResults = alphaResults[0], alphaResults[1:]
		}
		if branch.beta != nil && len(betaResults) > 0 {
			beta, betaResults = betaResults[0], betaResults[1:]
		}

		// Determine the commit on which the endpoints now agree. If both have
		// the branch, then that's determined like for HEAD, using only the
		// actions that weren't removed, whose missing results count as
		// failures. Otherwise, an action that's been applied makes them agree
		// on its target, or on the branch not existing.
		commit := branch.ancestor
		if branch.both != nil {
			agreement, conflict := branch.both.Complete(alpha, beta)
			commit = agreement.GetCommit()
			if conflict != nil {
				conflicts = append(conflicts, conflict)
			}
		} else if alpha.GetOutcome() == RepositoryOutcome_Moved {
			commit = branch.alpha.Target
		} else if beta.GetOutcome() == RepositoryOutcome_Moved {
			commit = branch.beta.Target
		}
		if len(commit) > 0 {
			ancestor = append(ancestor, &RepositoryBranch{Name: branch.name, Commit: commit})
		}
	}
	return ancestor, conflicts
}

// EnsureRepositoryBranchConflictsValid ensures that a list of conflicts consists
// of valid conflicts about a single branch each.
func EnsureRepositoryBranchConflictsValid(conflicts []*RepositoryConflict) error {
	for _, conflict := range conflicts {
		if err := conflict.EnsureValid(); err != nil {
			return err
		} else if conflict.Alpha.Branch == "" || conflict.Alpha.Branch != conflict.Beta.Branch {
			return errors.New("conflict between different branches")
		}
	}
	return nil
}
