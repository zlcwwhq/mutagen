package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mutagen-io/mutagen/pkg/synchronization"
)

// gitModeCommitOn creates an empty commit on a branch of a repository, which
// doesn't have to exist, without checking it out, and returns the commit.
func gitModeCommitOn(t *testing.T, directory, branch string) string {
	t.Helper()
	parent, err := gitModeTry(directory, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		parent = gitModeHead(t, directory)
	}
	message := "commit on " + branch + " in " + filepath.Base(directory)
	commit := gitModeRun(t, directory, "commit-tree", "-p", parent, "-m", message, parent+"^{tree}")
	gitModeRun(t, directory, "update-ref", "refs/heads/"+branch, commit)
	return commit
}

// gitModeBranches lists the branches of a repository, each followed by its
// commit.
func gitModeBranches(t *testing.T, directory string) string {
	t.Helper()
	return gitModeRun(t, directory, "for-each-ref", "--format=%(refname:short) %(objectname)", "refs/heads")
}

// expectBranches verifies the branches at both roots, each of which is followed
// by its commit.
func (s *gitModeSession) expectBranches(branches ...string) {
	s.t.Helper()
	expected := strings.Join(branches, "\n")
	for _, root := range []string{s.alpha, s.beta} {
		if actual := gitModeBranches(s.t, root); actual != expected {
			s.t.Errorf("incorrect branches at %s:\n%s\nexpected:\n%s", root, actual, expected)
		}
	}
}

// TestGitModeBranches tests that the branches that aren't checked out are
// created, moved, renamed, and deleted on the other endpoint, together with
// their commits, and that diverging commits conflict until they're merged.
func TestGitModeBranches(t *testing.T) {
	for _, remote := range []bool{false, true} {
		name := "local"
		if remote {
			name = "remote"
		}
		t.Run(name, func(t *testing.T) {
			// Beta doesn't have a repository, and gets one with every branch.
			var existing string
			session, first := newGitRootSession(t, gitModeOptions{
				remoteBeta: remote,
				prepare: func(session *gitModeSession) {
					existing = gitModeCommitOn(t, session.alpha, "existing")
				},
			})
			session.flush()
			session.expectBranches("existing "+existing, "main "+first)

			// Create a branch with files on alpha, and go back to main, and
			// create another branch on beta.
			gitModeRun(t, session.alpha, "switch", "--quiet", "--create", "topic/a")
			topic := gitModeCommit(t, session.alpha, "topic", "committed on topic")
			gitModeRun(t, session.alpha, "switch", "--quiet", "main")
			other := gitModeCommitOn(t, session.beta, "other")
			session.flush()
			session.expectBranches("existing "+existing, "main "+first, "other "+other, "topic/a "+topic)
			session.expectRepository(session.alpha, first, "main")
			session.expectRepository(session.beta, first, "main")
			if contents := gitModeRun(t, session.beta, "show", "topic/a:topic"); contents != "committed on topic" {
				t.Errorf("incorrect contents on beta's branch: %q", contents)
			}

			// Move, rename, and delete branches.
			topic = gitModeCommitOn(t, session.beta, "topic/a")
			gitModeRun(t, session.alpha, "branch", "--move", "other", "renamed")
			gitModeRun(t, session.beta, "branch", "--delete", "--force", "existing")
			session.flush()
			session.expectBranches("main "+first, "renamed "+other, "topic/a "+topic)

			// Commit on the same branch on both endpoints.
			alpha := gitModeCommitOn(t, session.alpha, "topic/a")
			beta := gitModeCommitOn(t, session.beta, "topic/a")
			state := session.flushAllowingProblems()
			if len(state.BranchConflicts) != 1 || state.BranchConflicts[0].Alpha.Branch != "topic/a" || state.RepositoryConflict != nil {
				t.Fatal("divergence not reported as a conflict:", state.BranchConflicts)
			}
			if tip := gitModeRun(t, session.alpha, "rev-parse", "topic/a"); tip != alpha {
				t.Error("alpha's branch moved to", tip)
			}
			if tip := gitModeRun(t, session.beta, "rev-parse", "topic/a"); tip != beta {
				t.Error("beta's branch moved to", tip)
			}

			// Merge beta's commit on alpha, which has it.
			merge := gitModeRun(t, session.alpha, "commit-tree", "-p", alpha, "-p", beta, "-m", "merge", alpha+"^{tree}")
			gitModeRun(t, session.alpha, "update-ref", "refs/heads/topic/a", merge)
			session.flush()
			session.expectBranches("main "+first, "renamed "+other, "topic/a "+merge)

			// There's nothing left to do.
			session.verifySettled()
			for _, root := range []string{session.alpha, session.beta} {
				gitModeRun(t, root, "fsck", "--strict", "--no-dangling")
			}
		})
	}
}

// TestGitModeBranchIgnores tests that ignored branches stay where they are, and
// that nothing but their own commits is affected while they're checked out.
func TestGitModeBranchIgnores(t *testing.T) {
	for _, remote := range []bool{false, true} {
		name := "local"
		if remote {
			name = "remote"
		}
		t.Run(name, func(t *testing.T) {
			session, first := newGitRootSession(t, gitModeOptions{
				remoteBeta:    remote,
				branchIgnores: []string{"local/*"},
			})
			session.flush()
			private := gitModeCommitOn(t, session.alpha, "local/a/b")
			topic := gitModeCommitOn(t, session.alpha, "topic")
			session.flush()
			if branches := gitModeBranches(t, session.beta); branches != "main "+first+"\ntopic "+topic {
				t.Errorf("incorrect branches on beta:\n%s", branches)
			}
			if _, err := gitModeTry(session.beta, "cat-file", "-e", private); err == nil {
				t.Error("beta has a commit of an ignored branch")
			}

			// Check out an ignored branch on alpha, and commit on it. Files are
			// synchronized, but beta stays on main.
			gitModeRun(t, session.alpha, "switch", "--quiet", "local/a/b")
			gitModeCommit(t, session.alpha, "file", "second")
			topic = gitModeCommitOn(t, session.beta, "topic")
			state := session.flushAllowingProblems()
			if state.RepositoryConflict != nil || len(state.BranchConflicts) > 0 {
				t.Error("unexpected conflicts:", state.RepositoryConflict, state.BranchConflicts)
			}
			if problem := gitModeProblem(t, state.AlphaState.ScanProblems, ".git", "local/a/b"); !problem.Warning {
				t.Error("ignored branch not reported with a warning:", problem)
			}
			session.expect(session.beta, map[string]string{"file": "second"})
			if head, branch := gitModeHead(t, session.beta), gitModeBranch(t, session.beta); head != first || branch != "main" {
				t.Errorf("beta's HEAD moved to %s on %s", head, branch)
			}
			if tip := gitModeRun(t, session.alpha, "rev-parse", "topic"); tip != topic {
				t.Errorf("alpha's topic branch didn't follow: %s", tip)
			}

			// Beta follows again once alpha is back on main.
			gitModeRun(t, session.alpha, "switch", "--quiet", "main")
			second := gitModeCommit(t, session.alpha, "file", "third")
			session.flush()
			session.expectRepository(session.beta, second, "main")
			if _, err := gitModeTry(session.beta, "rev-parse", "--verify", "--quiet", "refs/heads/local/a/b"); err == nil {
				t.Error("ignored branch created on beta")
			}
			session.verifySettled()
		})
	}
}

// TestGitModeBranchesReplacedRepository tests that replacing an endpoint's
// repository by a clone without the other branches, or removing it, restores
// those branches, rather than deleting them on the other endpoint.
func TestGitModeBranchesReplacedRepository(t *testing.T) {
	session, first := newGitRootSession(t, gitModeOptions{})
	topic := gitModeCommitOn(t, session.alpha, "topic")
	session.flush()
	session.expectBranches("main "+first, "topic "+topic)

	// Replace beta's repository by a clone of main.
	clone := filepath.Join(filepath.Dir(session.beta), "clone")
	gitModeRun(t, session.alpha, "clone", "--quiet", "--no-local", "--single-branch", "--branch=main", session.alpha, clone)
	git := filepath.Join(session.beta, ".git")
	if err := os.RemoveAll(git); err != nil {
		t.Fatal(err)
	} else if err := os.Rename(filepath.Join(clone, ".git"), git); err != nil {
		t.Fatal(err)
	}
	session.flush()
	session.expectBranches("main "+first, "topic "+topic)

	// Remove it.
	if err := os.RemoveAll(git); err != nil {
		t.Fatal(err)
	}
	session.flush()
	session.expectBranches("main "+first, "topic "+topic)

	// Afterwards, deletions are propagated again.
	gitModeRun(t, session.beta, "branch", "--delete", "--force", "topic")
	session.flush()
	session.expectBranches("main " + first)
}

// TestGitModeBranchesWatching tests that creating a branch, which doesn't
// change any file, wakes a session that watches for changes.
func TestGitModeBranchesWatching(t *testing.T) {
	session, first := newGitRootSession(t, gitModeOptions{
		watch:     true,
		watchMode: synchronization.WatchMode_WatchModePortable,
	})
	session.flush()
	gitModeRun(t, session.beta, "branch", "topic")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if tip, _ := gitModeTry(session.alpha, "rev-parse", "--verify", "--quiet", "refs/heads/topic"); tip == first {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("alpha didn't get beta's branch")
		}
	}
}
