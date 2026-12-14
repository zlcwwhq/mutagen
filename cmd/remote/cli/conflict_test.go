package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mutagen-io/mutagen/pkg/filesystem"
	"github.com/mutagen-io/mutagen/pkg/remote"
)

// testRouter creates a router that submits operations from a directory, pinned
// to a target if it's non-nil, and prints diagnostics to stderr.
func testRouter(ctx context.Context, directory string, target *remote.Target, stderr io.Writer) *router {
	return &router{ctx: ctx, directory: directory, selection: &remote.Selection{Target: target}, stderr: stderr}
}

func TestDirectoryWorkspaceRejected(t *testing.T) {
	// Existing workspaces must not bypass the rejection of directory
	// conflicts, even when their conflict is no longer listed.
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	ctx := context.Background()
	for _, localDirectory := range []bool{false, true} {
		t.Run(fmt.Sprintf("localDirectory=%t", localDirectory), func(t *testing.T) {
			root := t.TempDir()
			local := filepath.Join(root, "conflict")
			directory, err := workspaceDirectory(local)
			if err != nil {
				t.Fatal(err)
			} else if err := os.Mkdir(directory, 0700); err != nil {
				t.Fatal(err)
			}
			w := &workspace{
				Session: "session", Path: "conflict", directory: directory,
				Local: &remote.Entry{Kind: remote.EntryFile}, Remote: &remote.Entry{Kind: remote.EntryDirectory},
				Take: []string{sideLocal, sideRemote},
			}
			if localDirectory {
				w.Local, w.Remote = w.Remote, w.Local
			}
			if err := w.save(); err != nil {
				t.Fatal(err)
			}
			target := &remote.Target{Session: "session", Root: root}
			if _, err := checkout(testRouter(ctx, root, nil, io.Discard), &options{}, &remote.Listing{}, target, local); !errors.Is(err, errDirectoryConflict) {
				t.Fatal("directory workspace reused:", err)
			}
			for _, side := range []string{sideLocal, sideRemote} {
				o := &options{conflictOptions: conflictOptions{take: side}}
				_, unlock, err := apply(testRouter(ctx, root, nil, io.Discard), o, local, local, directory, func() (*remote.Listing, *remote.Target, error) {
					t.Fatal("conflicts listed for a directory workspace")
					return nil, nil, nil
				})
				if unlock != nil {
					unlock()
				}
				if !errors.Is(err, errDirectoryConflict) {
					t.Fatal("directory workspace not rejected before dialing:", err)
				}
			}
			// Without a daemon, the workspace is set aside, but its checkout
			// can't be released, which is reported.
			if _, err := discard(testRouter(ctx, filepath.Dir(local), nil, io.Discard), local); err == nil || !strings.Contains(err.Error(), "unable to release its checkout") {
				t.Fatal("unreleased checkout not reported:", err)
			} else if _, err := loadWorkspace(directory); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("directory workspace can't be discarded:", err)
			}
		})
	}
}

func TestInterruptedCheckoutReleased(t *testing.T) {
	// A checkout that fails because remote was interrupted or timed out after
	// claiming the conflict still releases its claim, which would otherwise
	// keep the opposite endpoint from checking the conflict out until conflicts
	// are listed again.
	data, err := os.MkdirTemp("", "mr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(data) })
	t.Setenv("MUTAGEN_DATA_DIRECTORY", data)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	channel, err := remote.NewLocalChannel(nil, &remote.Endpoint{Session: "sync_claim", Root: root, Alpha: true, Submit: true})
	if err != nil {
		t.Fatal(err)
	}

	// Relay claims and releases, and interrupt the download of the remote
	// copy.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	released := make(chan string, 1)
	var handlers sync.WaitGroup
	handlers.Add(1)
	go func() {
		defer handlers.Done()
		for {
			connection, err := channel.Accept()
			if err != nil {
				return
			}
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				header, err := remote.ReceiveSubmission(context.Background(), connection)
				if err != nil {
					connection.Close()
				} else if header.Operation != remote.OperationClaim && header.Operation != remote.OperationRelease {
					cancel()
					remote.Reject(connection, errors.New("interrupted"))
				} else if path, token, err := remote.ReceiveCheckout(context.Background(), connection); err != nil {
					remote.RespondToCheckout(connection, remote.CheckoutStatus{}, err)
				} else if header.Operation == remote.OperationClaim {
					remote.RespondToCheckout(connection, remote.CheckoutStatus{Sequence: 1}, nil)
				} else {
					released <- path
					remote.RespondToCheckout(connection, remote.CheckoutStatus{Held: true, Token: token}, nil)
				}
			}()
		}
	}()
	t.Cleanup(func() { channel.Close(); handlers.Wait() })
	target := &remote.Target{Session: "sync_claim", Alpha: true, Root: root}
	listing := &remote.Listing{Conflicts: []remote.ConflictRoot{{Path: "conflict", AlphaTakable: true, BetaTakable: true}}}
	if _, err := checkout(testRouter(ctx, root, target, io.Discard), &options{}, listing, target, filepath.Join(root, "conflict")); err == nil {
		t.Fatal("interrupted checkout succeeded")
	}
	select {
	case path := <-released:
		if path != "conflict" {
			t.Fatal("incorrect checkout released:", path)
		}
	default:
		t.Fatal("claim of the interrupted checkout not released")
	}
}

func TestUnreadableWorkspaceDiscarded(t *testing.T) {
	// Workspaces that can't be read, such as those whose metadata was modified
	// or removed, can be neither checked out again nor applied, so errors point
	// to discarding them, which sets them aside regardless. Whether anything
	// was applied through them is unknown, so errors and discard say to check
	// the copies against their files if anything was.
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	ctx := context.Background()
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%t", missing), func(t *testing.T) {
			root := t.TempDir()
			local := filepath.Join(root, "conflict")
			directory, err := workspaceDirectory(local)
			if err != nil {
				t.Fatal(err)
			} else if err := os.Mkdir(directory, 0700); err != nil {
				t.Fatal(err)
			} else if err := os.WriteFile(filepath.Join(directory, localName), []byte("local\n"), 0600); err != nil {
				t.Fatal(err)
			} else if !missing {
				if err := os.WriteFile(filepath.Join(directory, metadataName), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			const check = "if anything was applied through it, check the copies against its files"
			reported := func(err error) bool {
				return err != nil && strings.Contains(err.Error(), directory) && strings.Contains(err.Error(), "discard it") &&
					strings.Contains(err.Error(), check)
			}
			target := &remote.Target{Session: "session", Root: root}
			if _, err := checkout(testRouter(ctx, root, nil, io.Discard), &options{}, &remote.Listing{}, target, local); !reported(err) {
				t.Fatal("unreadable workspace not reported by checkout:", err)
			}
			_, unlock, err := apply(testRouter(ctx, root, nil, io.Discard), &options{}, local, local, directory, func() (*remote.Listing, *remote.Target, error) {
				t.Fatal("conflicts listed for an unreadable workspace")
				return nil, nil, nil
			})
			if unlock != nil {
				unlock()
			}
			if !reported(err) {
				t.Fatal("unreadable workspace not reported by apply:", err)
			}
			// Without a daemon, the workspace is set aside, but its checkout
			// can't be released, which is reported.
			if _, err := discard(testRouter(ctx, filepath.Dir(local), nil, io.Discard), local); err == nil || !strings.Contains(err.Error(), "unable to release its checkout") {
				t.Fatal("unreleased checkout not reported:", err)
			} else if !strings.Contains(err.Error(), check) {
				t.Fatal("copies not to be checked against the workspace:", err)
			} else if _, err := loadWorkspace(directory); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unreadable workspace not set aside:", err)
			}
			backups, err := filesystem.Mutagen(false, workspacesDirectoryName, backupsDirectoryName)
			if err != nil {
				t.Fatal(err)
			} else if kept, _ := filepath.Glob(filepath.Join(backups, "*-"+filepath.Base(directory), localName)); len(kept) != 1 {
				t.Fatal("unreadable workspace not kept:", kept)
			}
		})
	}
}

func TestDiscardAppliedWorkspace(t *testing.T) {
	// Discarding a workspace through which results were applied changes
	// neither copy, but its resolution was unfinished, so a copy may still
	// have a result, or synchronization may have copied one original copy over
	// the other, which then exists only in the workspace. Discard says so,
	// including when it's unable to release the checkout, since a retry finds
	// no workspace.
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	ctx := context.Background()
	file := &remote.Entry{Kind: remote.EntryFile}
	for _, applied := range []bool{false, true} {
		t.Run(fmt.Sprintf("applied=%t", applied), func(t *testing.T) {
			local := filepath.Join(t.TempDir(), "file")
			directory, err := workspaceDirectory(local)
			if err != nil {
				t.Fatal(err)
			} else if err := os.Mkdir(directory, 0700); err != nil {
				t.Fatal(err)
			}
			w := &workspace{Session: "session", Path: "file", Local: file, Remote: file, directory: directory}
			if applied {
				w.Applied = []*remote.Entry{{Kind: remote.EntryMissing}}
			}
			if err := w.save(); err != nil {
				t.Fatal(err)
			}
			// Without a daemon, the workspace is set aside, but its checkout
			// can't be released, which is reported.
			if _, err := discard(testRouter(ctx, filepath.Dir(local), nil, io.Discard), local); err == nil || !strings.Contains(err.Error(), "unable to release its checkout") {
				t.Fatal("unreleased checkout not reported:", err)
			} else if strings.Contains(err.Error(), "since results were applied through it") != applied {
				t.Fatal("applied results misreported:", err)
			} else if _, err := loadWorkspace(directory); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("workspace not set aside:", err)
			}
		})
	}

	// Once the checkout is released, discard locates the workspace's copies in
	// the backup.
	note := appliedNote("backup")
	for _, name := range []string{localName, remoteName} {
		if !strings.Contains(note, filepath.Join("backup", name)) {
			t.Fatalf("%s copy not located: %s", name, note)
		}
	}
}

func TestNoConflictsWithWarnings(t *testing.T) {
	// The listing says that there are no conflicts, which agents and scripts
	// look for, unless something else may hide one. Warnings describe content
	// that isn't synchronized by design, such as paths that an endpoint's own
	// rules exclude, and can persist for as long as a session runs, so they
	// don't suppress it. Other problems do, since an unreadable path may hide a
	// conflict, and the listing doesn't say that there are none then.
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	ctx := context.Background()
	root := t.TempDir()
	target := &remote.Target{Session: "session", Alpha: true, Root: root, Contained: true}
	warning := remote.Problem{Alpha: true, Path: "ignored", Error: "tracked by Git, but ignored", Warning: true}
	problem := remote.Problem{Path: "unreadable", Error: "permission denied"}
	conflict := remote.ConflictRoot{
		Path:         "file",
		Files:        true,
		AlphaChanges: []remote.Change{{Path: "file", Old: "file", New: "file"}},
		BetaChanges:  []remote.Change{{Path: "file", Old: "file", New: "file"}},
	}
	const none = "No conflicts.\n"
	const unknown = "Conflicts can't be ruled out, because some content couldn't be synchronized (see the warnings).\n"
	for _, test := range []struct {
		description string
		listing     *remote.Listing
		// reported indicates whether the listing says that there are no
		// conflicts.
		reported bool
		// conflicts indicates whether the listing describes the conflict.
		conflicts bool
		// problems are the problems that the warnings on the error output
		// must include.
		problems []remote.Problem
	}{
		{"nothing", &remote.Listing{}, true, false, nil},
		{"warning", &remote.Listing{Problems: []remote.Problem{warning}}, true, false, nil},
		{"warnings on both endpoints", &remote.Listing{Problems: []remote.Problem{warning, {Path: "ignored", Error: "ignored too", Warning: true}}}, true, false, nil},
		{"problem", &remote.Listing{Problems: []remote.Problem{problem}}, false, false, []remote.Problem{problem}},
		{"warning and problem", &remote.Listing{Problems: []remote.Problem{warning, problem}}, false, false, []remote.Problem{problem}},
		{"problem and warning", &remote.Listing{Problems: []remote.Problem{problem, warning}}, false, false, []remote.Problem{problem}},
		{"conflict", &remote.Listing{Conflicts: []remote.ConflictRoot{conflict}}, false, true, nil},
		{"warning and conflict", &remote.Listing{Conflicts: []remote.ConflictRoot{conflict}, Problems: []remote.Problem{warning}}, false, true, nil},
		{"warning, problem, and conflict", &remote.Listing{Conflicts: []remote.ConflictRoot{conflict}, Problems: []remote.Problem{warning, problem}}, false, true, []remote.Problem{problem}},
	} {
		var output, errorOutput strings.Builder
		if err := renderConflicts(testRouter(ctx, root, nil, &errorOutput), &options{}, &output, test.listing, target); err != nil {
			t.Fatalf("%s: unable to list conflicts: %v", test.description, err)
		}
		if test.reported {
			if output.String() != none {
				t.Errorf("%s: no conflicts not reported: %q", test.description, output.String())
			}
		} else if strings.Contains(output.String(), none) {
			t.Errorf("%s: no conflicts reported: %q", test.description, output.String())
		}
		if described := strings.Contains(output.String(), "file: "); described != test.conflicts {
			t.Errorf("%s: conflict described: %t, listing: %q", test.description, described, output.String())
		}
		// A listing without anything to list says what it means, rather than
		// leaving its output empty, if problems may be hiding conflicts.
		if !test.reported && !test.conflicts && output.String() != unknown {
			t.Errorf("%s: possibility of hidden conflicts not reported: %q", test.description, output.String())
		} else if test.conflicts && strings.Contains(output.String(), unknown) {
			t.Errorf("%s: conflicts reported as unknown: %q", test.description, output.String())
		}
		// Problems are never dropped from the text listing: they're warned
		// about on the error output.
		for _, listed := range test.problems {
			if !strings.Contains(errorOutput.String(), listed.Path) || !strings.Contains(errorOutput.String(), listed.Error) {
				t.Errorf("%s: problem not warned about: %q", test.description, errorOutput.String())
			}
		}
	}
}

func TestConflictOptions(t *testing.T) {
	for _, args := range [][]string{
		{"--conflicts", "--json"},
		{"--conflict-checkout", "--json", "a b"},
		{"--conflict-checkout", "--base", "base", "file"},
		{"--conflict-apply", "--take", "remote", "file", "other"},
		{"--conflict-apply", "--executable", "false", "file"},
		{"--conflict-apply", "--delete", "file"},
		{"--conflict-discard", "file", "./-file"},
	} {
		if _, err := parse(args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{
		{"--conflicts", "--diff"}, {"--conflicts", "echo"}, {"--conflict-checkout", "--no-flush", "file"},
		{"--take", "remote", "echo"}, {"--conflict-apply", "--take", "alpha", "file"},
		{"--conflict-apply", "--delete", "--take", "local", "file"},
		{"--conflict-apply", "--conflict-discard", "file"}, {"--json", "echo"},
		{"--conflict-checkout"}, {"--conflict-apply", "file", "--take", "local"},
		{"--conflict-checkout", "--base", "base", "file", "other"}, {"--conflict-apply", "--base", "base", "file"},
		{"--conflict-apply", "-C", "sub", "file"},
	} {
		if _, err := parse(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestMarkedMerge(t *testing.T) {
	markers := markersFor("test")
	for _, pair := range [][2]string{{"same\na\nend\n", "same\nb\nend\n"}, {"", "add"}, {"a", ""}, {"a", "b"}, {"same\n", "same\n"}} {
		merged := markedMerge([]byte(pair[0]), []byte(pair[1]), markers)
		if pair[0] == pair[1] {
			if merged != pair[0] {
				t.Fatal("equal contents changed")
			}
			continue
		}
		for _, marker := range []string{markers.local, markers.separator, markers.remote} {
			if !strings.Contains(merged, marker) {
				t.Fatal("missing marker")
			}
		}
		if strings.Contains(merged, markers.base) {
			t.Fatal("base marked without a base")
		}
		if strings.HasPrefix(pair[0], "same\n") && !strings.HasPrefix(merged, "same\n") {
			t.Fatal("shared prefix lost")
		}
	}
	path := filepath.Join(t.TempDir(), "merged")
	for _, marker := range markers.all() {
		os.WriteFile(path, []byte(strings.Repeat("a", 65530)+marker+"tail"), 0600)
		if found, err := containsMarkers(path, "test"); err != nil || !found {
			t.Fatalf("marker crossing read boundary missed: %v", err)
		}
	}

	// Markers are counted once, including when they cross read boundaries.
	data := strings.Repeat(markers.local+"\n", 3) + strings.Repeat("a", 65536-3*len(markers.local+"\n")-5) + markers.local + "\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	} else if count, err := countMarkers(path, markers.local); err != nil || count != 4 {
		t.Fatalf("counted %d markers: %v", count, err)
	}
}

func TestMergeThreeWay(t *testing.T) {
	markers := markersFor("test")
	lines := func(values ...string) []byte {
		return []byte(strings.Join(values, "\n") + "\n")
	}
	base := lines("1", "2", "3", "4", "5")
	for _, test := range []struct {
		description           string
		local, remote, merged []byte
		regions               int
	}{
		{"separate changes", lines("1", "two", "3", "4", "5"), lines("1", "2", "3", "4", "five"), lines("1", "two", "3", "4", "five"), 0},
		{"addition and deletion", lines("0", "1", "2", "3", "4", "5"), lines("1", "2", "4", "5"), lines("0", "1", "2", "4", "5"), 0},
		{"identical changes", lines("1", "2", "three", "4", "5"), lines("1", "2", "three", "4", "5"), lines("1", "2", "three", "4", "5"), 0},
		{"one side unchanged", base, lines("1", "2", "3", "4"), lines("1", "2", "3", "4"), 0},
		{"overlapping changes", lines("1", "2", "local", "4", "5"), lines("1", "2", "remote", "4", "5"), []byte(
			"1\n2\n" + markers.local + "\nlocal\n" + markers.base + "\n3\n" + markers.separator + "\nremote\n" + markers.remote + "\n4\n5\n"), 1},
		{"insertions at the same place", lines("1", "2", "3", "4", "5", "local"), lines("1", "2", "3", "4", "5", "remote"), []byte(
			"1\n2\n3\n4\n5\n" + markers.local + "\nlocal\n" + markers.base + "\n" + markers.separator + "\nremote\n" + markers.remote + "\n"), 1},
	} {
		if merged, regions := mergeThreeWay(base, test.local, test.remote, markers); merged != string(test.merged) || regions != test.regions {
			t.Fatalf("%s: merged into %q with %d regions", test.description, merged, regions)
		}
	}
}

func TestConflictOverlap(t *testing.T) {
	// A conflict at an ancestor, such as a directory replaced by a file on one
	// endpoint, or at a descendant involves the file just as one at its path.
	for _, path := range []string{"sub/file", "sub", "", "sub/file/child"} {
		if !overlaps(path, "sub/file") {
			t.Fatalf("%q doesn't overlap", path)
		}
	}
	for _, path := range []string{"sub/other", "sub/file2", "su", "other/sub/file"} {
		if overlaps(path, "sub/file") {
			t.Fatalf("%q overlaps", path)
		}
	}
}

func TestChangedSinceCheckout(t *testing.T) {
	// Listings identify copies changed since checkout by their digests, which
	// are listed for alpha and beta and checked out as local and remote.
	file := &remote.Entry{Kind: remote.EntryFile}
	listing := func(alpha, beta string) *remote.ConflictRoot {
		return &remote.ConflictRoot{Files: true, AlphaDigest: alpha, BetaDigest: beta}
	}
	for _, alpha := range []bool{true, false} {
		w := &workspace{Alpha: alpha, Local: file, Remote: file, ListedLocal: "local", ListedRemote: "remote"}
		swap := func(local, opposite string) *remote.ConflictRoot {
			if !alpha {
				return listing(opposite, local)
			}
			return listing(local, opposite)
		}
		for _, test := range []struct {
			conflict *remote.ConflictRoot
			expected string
		}{
			{swap("local", "remote"), ""},
			{swap("edited", "remote"), "local copy"},
			{swap("local", "edited"), "remote copy"},
			{swap("edited", "edited"), "local and remote copies"},
			{&remote.ConflictRoot{AlphaTakable: true}, "copies"},
		} {
			if changed := w.changedSince(test.conflict); changed != test.expected {
				t.Fatalf("alpha=%t: %+v: expected %q, got %q", alpha, test.conflict, test.expected, changed)
			}
		}
	}

	// Nothing is reported once something was applied, which changes the copies
	// itself, or without the digests of verified copies.
	w := &workspace{Alpha: true, Local: file, Remote: file, ListedLocal: "local", ListedRemote: "remote", Applied: []*remote.Entry{file}}
	if changed := w.changedSince(listing("edited", "edited")); changed != "" {
		t.Fatal("change reported after apply:", changed)
	}
	w = &workspace{Alpha: true, Local: file, Remote: file}
	if changed := w.changedSince(listing("edited", "edited")); changed != "" {
		t.Fatal("change reported without verified digests:", changed)
	}
}

func TestCheckedOutAgain(t *testing.T) {
	// A conflict with a workspace can't be checked out again, and the error
	// says what to do with the workspace.
	file := &remote.Entry{Kind: remote.EntryFile}
	target := &remote.Target{Session: "session", Alpha: true}
	listed := &remote.ConflictRoot{Path: "file", Files: true, AlphaDigest: "local", BetaDigest: "remote"}
	changed := &remote.ConflictRoot{Path: "file", Files: true, AlphaDigest: "local", BetaDigest: "edited"}
	w := func(applied bool) *workspace {
		w := &workspace{Session: "session", Alpha: true, Path: "file", Local: file, Remote: file, ListedLocal: "local", ListedRemote: "remote", directory: "workspace"}
		if applied {
			w.Applied = []*remote.Entry{file}
		}
		return w
	}
	for _, test := range []struct {
		description string
		w           *workspace
		conflict    *remote.ConflictRoot
		expected    []string
		unexpected  []string
	}{
		// Another agent or the user may have checked the conflict out, and a
		// checkout after discarding their workspace would reuse its files.
		{"checked out", w(false), listed, []string{
			"is already checked out in workspace, possibly by another agent or the user",
			"if you checked it out, apply it, or discard the workspace", "otherwise, leave it, or ask the user",
		}, nil},
		{"changed", w(false), changed, []string{"the remote copy changed since checkout: discard the workspace"}, nil},
		// A conflict that's no longer listed may have been ended by a change
		// after checkout, which isn't detected, rather than resolved.
		{"ended", w(false), nil, []string{
			"resolved some other way, or ended by a change after checkout", "one side's changes only in the workspace",
			"compare the current file with the workspace's local and remote files before discarding it", "deleted after 7 days",
		}, nil},
		// Partially applied resolutions are finished by applying again, whether
		// or not their conflicts are still listed, rather than discarded, and
		// the copy that apply updated isn't taken for a change since checkout.
		{"unfinished", w(true), nil, []string{"apply again to finish resolving it"}, []string{"discard"}},
		{"partially applied", w(true), listed, []string{"a result was partially applied through it: apply again to finish resolving it"}, []string{"discard"}},
		{"partially applied and updated", w(true), changed, []string{"apply again to finish resolving it"}, []string{"discard", "changed since"}},
		{"unrelated", &workspace{Session: "other", Alpha: true, Path: "file", Local: file, Remote: file}, listed, []string{"an unrelated workspace exists"}, nil},
		{"directory", &workspace{Session: "session", Alpha: true, Path: "file", Local: file, Remote: &remote.Entry{Kind: remote.EntryDirectory}}, listed, []string{"aren't supported"}, nil},
	} {
		err := checkedOut(test.w, test.conflict, target, "file")
		if err == nil {
			t.Fatalf("%s: checking out again allowed", test.description)
		}
		for _, expected := range test.expected {
			if !strings.Contains(err.Error(), expected) {
				t.Fatalf("%s: expected %q, got %v", test.description, expected, err)
			}
		}
		for _, unexpected := range test.unexpected {
			if strings.Contains(err.Error(), unexpected) {
				t.Fatalf("%s: unexpected %q in %v", test.description, unexpected, err)
			}
		}
	}
}

func TestUnsettledResolution(t *testing.T) {
	// Verification fails if a conflict or a problem involves the conflict
	// root, at its path, an ancestor, or a descendant. Problems, such as a
	// symbolic link that synchronization can't propagate, may leave the copies
	// unsynchronized without a conflict.
	target := &remote.Target{Alpha: true, Root: t.TempDir()}
	a := &application{w: &workspace{Path: "sub/link"}, target: target, locator: newLocator(target)}
	if err := a.unsettled(&remote.Listing{
		Conflicts: []remote.ConflictRoot{{Path: "sub/other"}},
		Problems:  []remote.Problem{{Path: "sub/link2", Error: "unrelated"}, {Path: "other/sub/link", Error: "unrelated"}},
	}); err != nil {
		t.Fatal("unrelated conflict or problem blocked verification:", err)
	}
	for _, problem := range []remote.Problem{
		{Path: "sub/link", Error: "invalid symbolic link: backslash in target"},
		{Alpha: true, Path: "sub", Error: "permission denied"},
		{Path: "", Error: "unreadable root"},
		{Alpha: true, Path: "sub/link/child", Error: "permission denied"},
	} {
		side := "remote"
		if problem.Alpha {
			side = "local"
		}
		err := a.unsettled(&remote.Listing{Problems: []remote.Problem{problem}})
		if err == nil || !strings.Contains(err.Error(), "isn't verified") || !strings.Contains(err.Error(), problem.Error) ||
			!strings.Contains(err.Error(), a.locator.display(problem.Path)+" on the "+side+" endpoint") {
			t.Fatalf("problem at %q didn't block verification: %v", problem.Path, err)
		}
	}
	if err := a.unsettled(&remote.Listing{Conflicts: []remote.ConflictRoot{{Path: "sub"}}}); err == nil || !strings.Contains(err.Error(), "conflicts again") {
		t.Fatal("conflict at an ancestor didn't block verification:", err)
	}

	// Warnings describe content that isn't synchronized by design, so they
	// don't block verification, whether they overlap the conflict root in any
	// way or not, while an ordinary problem at the same path still does.
	for _, path := range []string{"sub/link", "sub", "", "sub/link/child", "unrelated"} {
		for _, alpha := range []bool{true, false} {
			warning := remote.Problem{Alpha: alpha, Path: path, Error: "tracked by Git, but ignored", Warning: true}
			if err := a.unsettled(&remote.Listing{Problems: []remote.Problem{warning}}); err != nil {
				t.Errorf("warning at %q blocked verification: %v", path, err)
			}
		}
	}
	mixed := []remote.Problem{
		{Path: "sub/link", Error: "tracked by Git, but ignored", Warning: true},
		{Path: "sub/link", Error: "permission denied"},
	}
	if err := a.unsettled(&remote.Listing{Problems: mixed}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Error("problem following a warning didn't block verification:", err)
	}
	if err := a.unsettled(&remote.Listing{
		Conflicts: []remote.ConflictRoot{{Path: "sub/link"}},
		Problems:  []remote.Problem{{Path: "sub/link", Error: "tracked by Git, but ignored", Warning: true}},
	}); err == nil || !strings.Contains(err.Error(), "conflicts again") {
		t.Error("conflict with a warning didn't block verification:", err)
	}
}

// newTestWorkspace creates a workspace with the specified copies.
func newTestWorkspace(t *testing.T, local, opposite string) *workspace {
	t.Helper()
	w := &workspace{Path: "file", Token: "token", directory: t.TempDir()}
	return newTestWorkspaceWithBase(t, w, local, opposite, "")
}

// newTestWorkspaceWithBase prepares a workspace with the specified copies and,
// if specified, base.
func newTestWorkspaceWithBase(t *testing.T, w *workspace, local, opposite, base string) *workspace {
	t.Helper()
	if base != "" {
		w.BaseSource = "test"
		if err := os.WriteFile(w.file(baseName), []byte(base), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, copy := range []struct {
		name, data string
		entry      **remote.Entry
	}{{localName, local, &w.Local}, {remoteName, opposite, &w.Remote}} {
		path := w.file(copy.name)
		if err := os.WriteFile(path, []byte(copy.data), 0600); err != nil {
			t.Fatal(err)
		}
		entry, err := remote.ReadEntry(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		entry.Data = nil
		*copy.entry = entry
	}
	if err := prepareMerged(w); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestLargeConflictWorkspace(t *testing.T) {
	w := newTestWorkspace(t, strings.Repeat("a", maximumMergeInput+10), strings.Repeat("b", maximumMergeInput+10))
	data, err := os.ReadFile(w.file(mergedName))
	if err != nil {
		t.Fatal(err)
	} else if len(data) < 2*(maximumMergeInput+10) || !strings.Contains(string(data), "======= token") {
		t.Fatal("large merge truncated")
	}
	if _, _, err := resolution(context.Background(), w, &options{}); err == nil {
		t.Fatal("unresolved markers accepted")
	}
	if result, source, err := resolution(context.Background(), w, &options{conflictOptions: conflictOptions{take: "remote"}}); err != nil ||
		result.Digest != w.Remote.Digest || source != w.file(remoteName) {
		t.Fatalf("take failed: %v", err)
	}
}

func TestBinaryAndExecutableResolution(t *testing.T) {
	ctx := context.Background()
	w := newTestWorkspace(t, "\x00local", "\x00remote")
	if _, err := os.Stat(w.file(mergedName)); !os.IsNotExist(err) {
		t.Fatal("binary copies given conflict markers")
	}
	if _, _, err := resolution(ctx, w, &options{}); err == nil {
		t.Fatal("missing merged file accepted")
	}
	take := &options{conflictOptions: conflictOptions{take: "remote"}}
	if result, _, err := resolution(ctx, w, take); err != nil || result.Digest != w.Remote.Digest {
		t.Fatalf("binary selection failed: %v", err)
	}
	os.WriteFile(w.file(remoteName), []byte("changed copy"), 0600)
	if _, _, err := resolution(ctx, w, take); err == nil {
		t.Fatal("modified original accepted as --take")
	}
	if result, source, err := resolution(ctx, w, &options{conflictOptions: conflictOptions{delete: true}}); err != nil ||
		result.Kind != remote.EntryMissing || source != "" {
		t.Fatalf("deletion failed: %v", err)
	}

	// Copies differing only in executability get an unmarked merged file, but
	// require an explicit choice of executability.
	w = newTestWorkspace(t, "same\n", "same\n")
	w.Remote.Executable = true
	if data, err := os.ReadFile(w.file(mergedName)); err != nil || string(data) != "same\n" {
		t.Fatalf("identical contents not copied: %v", err)
	}
	if _, _, err := resolution(ctx, w, &options{}); err == nil {
		t.Fatal("ambiguous executability accepted")
	}
	if result, _, err := resolution(ctx, w, &options{conflictOptions: conflictOptions{executable: "true"}}); err != nil || !result.Executable {
		t.Fatalf("explicit executability failed: %v", err)
	}
}

func TestEmptyMergedResolution(t *testing.T) {
	// A merged file that was emptied, such as by a command reading it with its
	// output redirected to it, has no markers left, but it's refused as long as
	// neither copy is empty, as is one created empty for binary copies.
	ctx := context.Background()
	empty := func(w *workspace) {
		t.Helper()
		if err := os.WriteFile(w.file(mergedName), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, copies := range [][2]string{{"local\n", "remote\n"}, {"same\n", "same\n"}, {"\x00local", "\x00remote"}} {
		w := newTestWorkspace(t, copies[0], copies[1])
		empty(w)
		if _, _, err := resolution(ctx, w, &options{}); !errors.Is(err, errEmptyMerged) || !strings.Contains(err.Error(), "check it out again") {
			t.Fatalf("empty merged file accepted for %q: %v", copies, err)
		}
	}

	// Discarding isn't suggested once a result was applied, since that would
	// leave the resolution unfinished.
	w := newTestWorkspace(t, "local\n", "remote\n")
	w.Applied = []*remote.Entry{w.Local}
	empty(w)
	if _, _, err := resolution(ctx, w, &options{}); !errors.Is(err, errEmptyMerged) || strings.Contains(err.Error(), "check it out again") {
		t.Fatalf("empty merged file accepted or discard suggested after a result was applied: %v", err)
	}

	// If a copy is empty, an empty result is as plausible as any other.
	w = newTestWorkspace(t, "", "remote\n")
	empty(w)
	if result, source, err := resolution(ctx, w, &options{}); err != nil || result.Size != 0 || source != w.file(mergedName) {
		t.Fatalf("empty result with an empty copy refused: %v", err)
	}
}

func TestWorkspaceMetadata(t *testing.T) {
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	local := filepath.Join(t.TempDir(), "file")
	directory, err := workspaceDirectory(local)
	if err != nil {
		t.Fatal(err)
	} else if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	file := &remote.Entry{Kind: remote.EntryFile, Size: 1, Digest: strings.Repeat("0", 64)}
	w := &workspace{Path: "file", Local: file, Remote: file, Applied: []*remote.Entry{file}, directory: directory}
	if err := w.save(); err != nil {
		t.Fatal(err)
	} else if loaded, err := loadWorkspace(directory); err != nil || len(loaded.Applied) != 1 || !remote.SameFile(loaded.Applied[0], file) {
		t.Fatalf("applied results not saved: %v", err)
	} else if entries, _ := os.ReadDir(directory); len(entries) != 1 {
		t.Fatal("saving left files behind:", entries)
	}
	// Deletions and symbolic links are results too, but directories aren't.
	w.Applied = append(w.Applied, &remote.Entry{Kind: remote.EntryMissing}, &remote.Entry{Kind: remote.EntrySymbolicLink, Target: "target"})
	if err := w.save(); err != nil {
		t.Fatal(err)
	} else if loaded, err := loadWorkspace(directory); err != nil || len(loaded.Applied) != 3 || !loaded.applied() {
		t.Fatalf("applied results not saved: %v", err)
	}
	w.Applied = append(w.Applied, &remote.Entry{Kind: remote.EntryDirectory})
	if err := w.save(); err != nil {
		t.Fatal(err)
	} else if _, err := loadWorkspace(directory); err == nil {
		t.Fatal("invalid applied result accepted")
	}
	w = &workspace{Path: "file", Local: file, Remote: file, directory: directory}
	if err := w.save(); err != nil {
		t.Fatal(err)
	} else if loaded, err := loadWorkspace(directory); err != nil || loaded.applied() {
		t.Fatalf("unapplied workspace considered applied: %v", err)
	}
}

func TestTakeResolution(t *testing.T) {
	// Copies that aren't both files can only be taken as checked out: a
	// symbolic link by its target, and a file from the workspace, unmodified.
	ctx := context.Background()
	w := &workspace{Path: "file", Token: "token", directory: t.TempDir(), Take: []string{sideLocal, sideRemote}}
	if err := os.WriteFile(w.file(localName), []byte("local\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var err error
	if w.Local, err = remote.ReadEntry(ctx, w.file(localName)); err != nil {
		t.Fatal(err)
	}
	w.Local.Data = nil
	w.Remote = &remote.Entry{Kind: remote.EntrySymbolicLink, Target: "target"}
	for _, o := range []conflictOptions{{}, {delete: true}, {take: sideLocal, executable: "false"}} {
		if _, _, err := resolution(ctx, w, &options{conflictOptions: o}); err == nil || !strings.Contains(err.Error(), "can only be resolved with --take") {
			t.Fatalf("%+v accepted: %v", o, err)
		}
	}
	if result, source, err := resolution(ctx, w, &options{conflictOptions: conflictOptions{take: sideRemote}}); err != nil ||
		result.Kind != remote.EntrySymbolicLink || result.Target != "target" || source != "" {
		t.Fatalf("symbolic link not taken: %+v: %v", result, err)
	}
	if result, source, err := resolution(ctx, w, &options{conflictOptions: conflictOptions{take: sideLocal}}); err != nil ||
		!remote.SameFile(result, w.Local) || source != w.file(localName) {
		t.Fatalf("file not taken: %+v: %v", result, err)
	}
	if err := os.WriteFile(w.file(localName), []byte("edited\n"), 0600); err != nil {
		t.Fatal(err)
	} else if _, _, err := resolution(ctx, w, &options{conflictOptions: conflictOptions{take: sideLocal}}); err == nil || !strings.Contains(err.Error(), "as checked out") {
		t.Fatalf("modified copy taken: %v", err)
	}
	w.Take = []string{sideLocal}
	if _, _, err := resolution(ctx, w, &options{conflictOptions: conflictOptions{take: sideRemote}}); err == nil || !strings.Contains(err.Error(), "can't be taken") {
		t.Fatalf("copy that can't be taken accepted: %v", err)
	}
}

func TestWorkspaceLock(t *testing.T) {
	// POSIX record locks don't exclude other locks held by the same process,
	// so a helper process holds the lock until its input closes.
	if directory := os.Getenv("MUTAGEN_TEST_WORKSPACE_LOCK"); directory != "" {
		unlock, err := lockWorkspace(directory)
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Println("locked")
		io.Copy(io.Discard, os.Stdin)
		unlock()
		os.Exit(0)
	}
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	directory, err := workspaceDirectory(filepath.Join(t.TempDir(), "file"))
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(os.Args[0], "-test.run=^TestWorkspaceLock$")
	helper.Env = append(os.Environ(), "MUTAGEN_TEST_WORKSPACE_LOCK="+directory)
	input, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	} else if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("helper unable to lock: %q: %v", line, err)
	}
	if unlock, err := lockWorkspace(directory); err == nil {
		unlock()
		t.Fatal("concurrent operation allowed")
	} else if !strings.Contains(err.Error(), "in progress") {
		t.Fatal("unexpected error:", err)
	}
	input.Close()
	if err := helper.Wait(); err != nil {
		t.Fatal("helper failed:", err)
	}
	unlock, err := lockWorkspace(directory)
	if err != nil {
		t.Fatal("unable to lock after release:", err)
	}
	unlock()
}

func TestWriteCopyVerifiesContents(t *testing.T) {
	// Copies are written as received, but must have the contents read at
	// their source.
	directory := t.TempDir()
	entry := &remote.Entry{Kind: remote.EntryFile, Size: 5, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte("data\n")))}
	for name, data := range map[string]string{"intact": "data\n", "corrupted": "dat4\n", "truncated": "data"} {
		_, err := writeCopy(filepath.Join(directory, name), func(file io.Writer) (*remote.Entry, error) {
			_, err := io.WriteString(file, data)
			return entry, err
		})
		if (err == nil) != (name == "intact") {
			t.Fatalf("%s copy: %v", name, err)
		}
	}
}

func TestUnterminatedCopies(t *testing.T) {
	// Copies that don't end with a newline are noted, since conflict markers
	// add one to the merged file.
	for _, test := range []struct {
		local, remote, note string
	}{
		{"same\nlocal", "same\nremote\n", "The local copy doesn't end with a newline"},
		{"same\nlocal\n", "same\nremote", "The remote copy doesn't end with a newline"},
		{"local", "remote", "Neither copy ends with a newline"},
		{"local\n", "remote\n", ""},
	} {
		result, err := describe(newTestWorkspace(t, test.local, test.remote), "file")
		if err != nil {
			t.Fatal(err)
		}
		output := strings.Join(result.lines, "\n")
		if test.note == "" && strings.Contains(output, "newline") {
			t.Fatalf("%q and %q noted: %s", test.local, test.remote, output)
		} else if !strings.Contains(output, test.note) {
			t.Fatalf("%q and %q not noted: %s", test.local, test.remote, output)
		}
	}
}

func TestAutomaticCheckoutKeepsWorkspaceLock(t *testing.T) {
	// Automatic checkout retains the local lock from its initial check until
	// the batch completes. POSIX record locks require another process to
	// check exclusion (see TestWorkspaceLock).
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	local := filepath.Join(t.TempDir(), "file")
	directory, err := workspaceDirectory(local)
	if err != nil {
		t.Fatal(err)
	}
	check := func(held bool) {
		t.Helper()
		helper := exec.Command(os.Args[0], "-test.run=^TestWorkspaceLock$")
		helper.Env = append(os.Environ(), "MUTAGEN_TEST_WORKSPACE_LOCK="+directory)
		output, err := helper.CombinedOutput()
		if held && (err == nil || !strings.Contains(string(output), "in progress")) {
			t.Fatalf("workspace lock not retained: %s, %v", output, err)
		} else if !held && (err != nil || string(output) != "locked\n") {
			t.Fatalf("workspace lock not released: %s, %v", output, err)
		}
	}
	expected := errors.New("listing failed")
	_, unlock, err := apply(testRouter(context.Background(), filepath.Dir(local), nil, io.Discard), &options{conflictOptions: conflictOptions{take: sideLocal}}, local, local, directory,
		func() (*remote.Listing, *remote.Target, error) {
			check(true)
			return nil, nil, expected
		})
	if unlock == nil || !errors.Is(err, expected) {
		t.Fatalf("listing error or lock lost: %v", err)
	}
	check(true)
	unlock()
	check(false)
}

func TestAutomaticCheckoutChecksTake(t *testing.T) {
	// Automatic checkout refuses --take and --executable options that the
	// listed conflict can't use before claiming it, which would fail here
	// without a daemon, so that no claim or workspace is left behind.
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	ctx := context.Background()
	root := t.TempDir()
	local := filepath.Join(root, "conflict")
	directory, err := workspaceDirectory(local)
	if err != nil {
		t.Fatal(err)
	}
	target := &remote.Target{Session: "session", Alpha: true, Root: root}
	listing := &remote.Listing{Conflicts: []remote.ConflictRoot{{Path: "conflict", AlphaTakable: true}}}
	for _, test := range []struct {
		options  conflictOptions
		expected string
	}{
		{conflictOptions{apply: true, take: sideRemote}, "the remote copy can't be taken"},
		{conflictOptions{apply: true, take: sideLocal, executable: "true"}, "can only be resolved with --take"},
		{conflictOptions{apply: true, take: sideLocal}, ""},
	} {
		_, unlock, err := apply(testRouter(ctx, root, nil, io.Discard), &options{conflictOptions: test.options}, local, local, directory,
			func() (*remote.Listing, *remote.Target, error) {
				return listing, target, nil
			})
		if unlock != nil {
			unlock()
		}
		if test.expected != "" && (err == nil || !strings.Contains(err.Error(), test.expected)) {
			t.Errorf("%+v not refused before claiming: %v", test.options, err)
		} else if test.expected == "" && (err == nil || strings.Contains(err.Error(), "can't be taken") || strings.Contains(err.Error(), "can only be resolved")) {
			t.Errorf("%+v refused, rather than claimed: %v", test.options, err)
		}
		if _, err := loadWorkspace(directory); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%+v left a workspace: %v", test.options, err)
		}
	}
}

func TestRepositoryConflictListing(t *testing.T) {
	// A repository conflict is listed as a conflict of the root's .git, with
	// what resolves it, so that the listing doesn't say that there are no
	// conflicts, and it's included in the JSON listing from the submitting
	// endpoint's perspective.
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	ctx := context.Background()
	root := t.TempDir()
	target := &remote.Target{Session: "session", Alpha: false, Root: root, Path: "sub", Contained: true}
	alpha := remote.Repository{Commit: strings.Repeat("1a", 20), Branch: "main"}
	beta := remote.Repository{Commit: strings.Repeat("2b", 20), Branch: "main"}
	listing := &remote.Listing{Repository: &remote.RepositoryConflict{Alpha: alpha, Beta: beta}}
	var output, errorOutput strings.Builder
	if err := renderConflicts(testRouter(ctx, root, nil, &errorOutput), &options{}, &output, listing, target); err != nil {
		t.Fatal("unable to list conflicts:", err)
	}
	expected := filepath.Join("..", ".git") + ": the commits and branches conflict, which remote can't resolve: " +
		"local main at 2b2b2b2b2b2b, remote main at 1a1a1a1a1a1a (they never agreed); " +
		"to resolve it, run git reset 1a1a1a1a1a1a here (which keeps the files) and commit again, " +
		"or remote git reset 2b2b2b2b2b2b and commit again there\n"
	if output.String() != expected {
		t.Errorf("incorrect listing:\n%s\nexpected:\n%s", output.String(), expected)
	} else if errorOutput.Len() != 0 {
		t.Error("unexpected warnings:", errorOutput.String())
	}

	// The JSON listing describes it as well.
	output.Reset()
	if err := renderConflicts(testRouter(ctx, root, nil, &errorOutput), &options{conflictOptions: conflictOptions{json: true}}, &output, listing, target); err != nil {
		t.Fatal("unable to list conflicts as JSON:", err)
	}
	var listed struct {
		Repository *listedRepositoryConflict
	}
	if err := json.Unmarshal([]byte(output.String()), &listed); err != nil {
		t.Fatal("unable to decode JSON listing:", err)
	} else if listed.Repository == nil || listed.Repository.Local != beta || listed.Repository.Remote != alpha ||
		listed.Repository.Ancestor != nil || !strings.Contains(listed.Repository.Resolution, "git reset 1a1a1a1a1a1a here") {
		t.Errorf("incorrect JSON repository conflict: %+v", listed.Repository)
	}

	// Without a repository conflict, the key is omitted.
	output.Reset()
	if err := renderConflicts(testRouter(ctx, root, nil, &errorOutput), &options{conflictOptions: conflictOptions{json: true}}, &output, &remote.Listing{}, target); err != nil {
		t.Fatal("unable to list conflicts as JSON:", err)
	} else if strings.Contains(output.String(), "Repository") {
		t.Error("repository conflict key present without a conflict:", output.String())
	}
}

func TestBranchConflictListing(t *testing.T) {
	// A conflict about a branch that isn't checked out is listed with what
	// resolves it, which, in one-way sessions, is only possible on beta.
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	ctx := context.Background()
	root := t.TempDir()
	ours := remote.Repository{Commit: strings.Repeat("1a", 20), Branch: "it's"}
	theirs := remote.Repository{Commit: strings.Repeat("2b", 20), Branch: "it's"}
	ancestor := &remote.Repository{Commit: strings.Repeat("0c", 20), Branch: "it's"}
	here := `git branch -f 'it'\''s' 2b2b2b2b2b2b`
	there := `remote git branch -f 'it'\''s' 1a1a1a1a1a1a`
	for _, test := range []struct {
		alpha, oneWay bool
		resolution    string
	}{
		{true, false, "merge commit 2b2b2b2b2b2b into the branch here, or give up one side's commits with " + here + " here or with " + there},
		{false, false, "merge commit 2b2b2b2b2b2b into the branch here, or give up one side's commits with " + here + " here or with " + there},
		{true, true, "run " + there + " (which gives up the commits there; alpha never takes beta's commits)"},
		{false, true, "run " + here + " here (which gives up the commits here; alpha never takes beta's commits)"},
	} {
		target := &remote.Target{Session: "session", Alpha: test.alpha, Root: root, Contained: true}
		conflict := remote.RepositoryConflict{Alpha: ours, Beta: theirs, Ancestor: ancestor, OneWay: test.oneWay}
		if !test.alpha {
			conflict.Alpha, conflict.Beta = theirs, ours
		}
		listing := &remote.Listing{Branches: []remote.RepositoryConflict{conflict}}
		var output, errorOutput strings.Builder
		if err := renderConflicts(testRouter(ctx, root, nil, &errorOutput), &options{}, &output, listing, target); err != nil {
			t.Fatal("unable to list conflicts:", err)
		}
		expected := ".git: branch it's conflicts, which remote can't resolve: " +
			"local at 1a1a1a1a1a1a, remote at 2b2b2b2b2b2b (they last agreed on 0c0c0c0c0c0c); to resolve it, " + test.resolution + "\n"
		if output.String() != expected {
			t.Errorf("incorrect listing:\n%s\nexpected:\n%s", output.String(), expected)
		}

		// The JSON listing describes it as well.
		output.Reset()
		if err := renderConflicts(testRouter(ctx, root, nil, &errorOutput), &options{conflictOptions: conflictOptions{json: true}}, &output, listing, target); err != nil {
			t.Fatal("unable to list conflicts as JSON:", err)
		}
		var listed struct{ Branches []listedRepositoryConflict }
		if err := json.Unmarshal([]byte(output.String()), &listed); err != nil {
			t.Fatal("unable to decode JSON listing:", err)
		} else if len(listed.Branches) != 1 || listed.Branches[0].Local != ours || listed.Branches[0].Remote != theirs ||
			*listed.Branches[0].Ancestor != *ancestor || !strings.Contains(listed.Branches[0].Resolution, test.resolution) {
			t.Errorf("incorrect JSON branch conflicts: %+v", listed.Branches)
		}
	}
}

func TestSubmoduleConflictListing(t *testing.T) {
	// A conflict between the commits that both sides checked out in a
	// submodule is described by its commits, with what resolves it, both in
	// the listing and when it's checked out, which remote refuses.
	t.Setenv("MUTAGEN_DATA_DIRECTORY", t.TempDir())
	ctx := context.Background()
	root := t.TempDir()
	target := &remote.Target{Session: "session", Alpha: true, Root: root, Contained: true}
	listing := &remote.Listing{Conflicts: []remote.ConflictRoot{{
		Path:         "sub",
		Submodule:    true,
		AlphaChanges: []remote.Change{{Path: "sub/.git", Old: "submodule commit 010000000000", New: "submodule commit 020000000000"}},
		BetaChanges:  []remote.Change{{Path: "sub/.git", Old: "submodule commit 010000000000", New: "submodule commit 030000000000"}},
	}}}
	var output, errorOutput strings.Builder
	if err := renderConflicts(testRouter(ctx, root, nil, &errorOutput), &options{}, &output, listing, target); err != nil {
		t.Fatal("unable to list conflicts:", err)
	}
	for _, expected := range []string{
		"sub: changed submodule commit 010000000000 to submodule commit 020000000000",
		"check out the same commit",
	} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("listing doesn't contain %q: %q", expected, output.String())
		}
	}
	if strings.Contains(output.String(), "involves a directory") {
		t.Errorf("submodule conflict described as a directory conflict: %q", output.String())
	}
	if _, err := checkout(testRouter(ctx, root, nil, io.Discard), &options{}, listing, target, filepath.Join(root, "sub")); err == nil ||
		!strings.Contains(err.Error(), "check out the same commit") {
		t.Fatal("submodule conflict checkout not refused with an explanation:", err)
	}
}
