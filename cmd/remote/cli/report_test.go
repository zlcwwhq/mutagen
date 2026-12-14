package cli

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mutagen-io/mutagen/pkg/remote"
)

func TestPerspective(t *testing.T) {
	// Values of alpha and beta are ordered as local and remote ones and back,
	// and each endpoint is named from the submitting endpoint's perspective.
	for submitter, expected := range map[bool][2]string{true: {"alpha", "beta"}, false: {"beta", "alpha"}} {
		if local, opposite := orient(submitter, "alpha", "beta"); local != expected[0] || opposite != expected[1] {
			t.Errorf("incorrect order for submitter alpha=%t: %s, %s", submitter, local, opposite)
		} else if alpha, beta := orient(submitter, local, opposite); alpha != "alpha" || beta != "beta" {
			t.Errorf("order not restored for submitter alpha=%t: %s, %s", submitter, alpha, beta)
		} else if sideOf(submitter, submitter) != sideLocal || sideOf(!submitter, submitter) != sideRemote {
			t.Errorf("incorrect sides for submitter alpha=%t", submitter)
		}
	}
}

func TestLocator(t *testing.T) {
	root := t.TempDir()
	inside := &locator{root: root, base: "sub", contained: true}
	outside := &locator{root: root}

	// Paths are displayed relative to the working directory inside the root.
	for _, test := range []struct {
		locator           *locator
		relative, display string
	}{
		{inside, "sub/a", "a"},
		{inside, "other/b", filepath.Join("..", "other", "b")},
		{inside, "", ".."},
		{inside, "x\x1b", filepath.Join("..", "x^[")},
		{outside, "sub/a", filepath.Join(root, "sub", "a")},
	} {
		if display := test.locator.display(test.relative); display != test.display {
			t.Errorf("%q displayed as %q instead of %q", test.relative, display, test.display)
		}
	}

	// Arguments are resolved against the working directory inside the root,
	// and against the root otherwise.
	for _, test := range []struct {
		locator            *locator
		argument, relative string
	}{
		{inside, "a", "sub/a"},
		{inside, ".", "sub"},
		{inside, filepath.Join("..", "x"), "x"},
		{inside, "..", ""},
		{inside, filepath.Join(root, "sub", "a"), "sub/a"},
		{outside, "a", "a"},
	} {
		if relative, err := test.locator.resolve(test.argument); err != nil || relative != test.relative {
			t.Errorf("%q resolved to %q instead of %q: %v", test.argument, relative, test.relative, err)
		}
	}
	for _, argument := range []string{filepath.Join("..", ".."), filepath.Dir(root), filepath.Join(root+"-sibling", "a")} {
		if _, err := inside.resolve(argument); err == nil {
			t.Errorf("%q outside the root accepted", argument)
		}
	}
}

func TestReporter(t *testing.T) {
	// Reports are described from the submitting endpoint's perspective.
	var output strings.Builder
	reports := newReporter(&output, &remote.Target{Root: t.TempDir(), Alpha: true, Path: "sub", Contained: true}, "remote")
	conflict := remote.Conflict{
		Root:  "sub/out",
		Alpha: []remote.Change{{Path: "sub/out", Old: "directory"}},
		Beta: []remote.Change{
			{Path: "sub/out/log", Old: "file", New: "file"},
			{Path: "sub/out/new", New: "symbolic link"},
			{Path: "sub/out/run", Old: "file", New: "executable file"},
		},
	}
	report := &remote.Report{
		Conflicts:  []remote.Conflict{conflict},
		Problems:   []remote.Problem{{Alpha: true, Path: "sub/secret", Error: "permission denied"}, {Path: "data", Error: "unreadable"}},
		Resolution: true,
	}
	reports.print(report)
	expected := "remote: warning: these conflicts aren't synchronized until resolved (see remote --diff and remote --help conflicts):\n" +
		"remote:   out: deleted directory locally, modified file " + filepath.Join("out", "log") + " remotely, " +
		"created symbolic link " + filepath.Join("out", "new") + " remotely, changed file to executable file " + filepath.Join("out", "run") + " remotely\n" +
		"remote: warning: this content couldn't be synchronized:\n" +
		"remote:   secret (local): permission denied\n" +
		"remote:   " + filepath.Join("..", "data") + " (remote): unreadable\n"
	if output.String() != expected {
		t.Fatalf("incorrect report:\n%s\nexpected:\n%s", output.String(), expected)
	}

	// Only new lines are printed by subsequent reports.
	output.Reset()
	reports.print(report)
	if output.Len() != 0 {
		t.Fatal("report repeated:", output.String())
	}
	report.Conflicts = append(report.Conflicts, remote.Conflict{
		Root:  "sub/a",
		Alpha: []remote.Change{{Path: "sub/a", New: "file"}},
		Beta:  []remote.Change{{Path: "sub/a", New: "file"}},
	})
	report.ExcludedConflicts = 3
	reports.print(report)
	expected = "remote: warning: these conflicts aren't synchronized until resolved (see remote --diff and remote --help conflicts):\n" +
		"remote:   a: created file locally, created file remotely\n" +
		"remote:   ...and 3 more conflicts\n"
	if output.String() != expected {
		t.Fatalf("incorrect subsequent report:\n%s\nexpected:\n%s", output.String(), expected)
	}

	// Beta's perspective is the reverse, and the paths of conflicting changes
	// are listed once each. Sessions that don't support resolution don't
	// refer to it. Suggested commands keep the node that selected the
	// destination.
	output.Reset()
	newReporter(&output, &remote.Target{Root: t.TempDir(), Alpha: false}, "remote --node gpu").print(&remote.Report{Conflicts: []remote.Conflict{conflict}})
	if !strings.Contains(output.String(), "deleted directory remotely") {
		t.Fatal("beta perspective not applied:", output.String())
	} else if !strings.Contains(output.String(), "one side's copy is deleted (see remote --node gpu --diff):") {
		t.Fatal("resolution referenced without support:", output.String())
	} else if paths := conflictPaths(report); strings.Join(paths, ",") != "sub/out,sub/out/log,sub/out/new,sub/out/run,sub/a" {
		t.Fatal("incorrect conflict paths:", paths)
	}
}

func TestReporterWarnings(t *testing.T) {
	// Content that isn't synchronized by design isn't described as content that
	// couldn't be synchronized, and neither heading appears without any content.
	report := func(problems []remote.Problem, excluded uint64) string {
		var output strings.Builder
		newReporter(&output, &remote.Target{Root: t.TempDir(), Alpha: true, Contained: true}, "remote").print(&remote.Report{Problems: problems, ExcludedProblems: excluded})
		return output.String()
	}
	const failed = "remote: warning: this content couldn't be synchronized:\n"
	const byDesign = "remote: warning: this content isn't synchronized, by design:\n"
	problem := remote.Problem{Alpha: true, Path: "unreadable", Error: "permission denied"}
	warning := remote.Problem{Path: "ignored", Error: "ignored by this endpoint's own rules", Warning: true}
	problemLine := "remote:   unreadable (local): permission denied\n"
	warningLine := "remote:   ignored (remote): ignored by this endpoint's own rules\n"
	for _, test := range []struct {
		description string
		problems    []remote.Problem
		excluded    uint64
		expected    string
	}{
		{"problem", []remote.Problem{problem}, 0, failed + problemLine},
		{"warning", []remote.Problem{warning}, 0, byDesign + warningLine},
		{"both", []remote.Problem{warning, problem}, 0, failed + problemLine + byDesign + warningLine},
		{"omitted problems", []remote.Problem{warning}, 2, failed + "remote:   ...and 2 more problems\n" + byDesign + warningLine},
	} {
		if output := report(test.problems, test.excluded); output != test.expected {
			t.Errorf("%s: incorrect report:\n%s\nexpected:\n%s", test.description, output, test.expected)
		}
	}
}

func TestReporterRepositoryConflict(t *testing.T) {
	// Repository conflicts are described from the submitting endpoint's
	// perspective, with the Git commands that resolve them on either side, or
	// only on beta in one-way sessions.
	alphaCommit, betaCommit := strings.Repeat("1a", 20), strings.Repeat("2b", 20)
	ancestor := &remote.Repository{Commit: strings.Repeat("0c", 20), Branch: "main"}
	report := func(alpha bool, conflict *remote.RepositoryConflict) string {
		var output strings.Builder
		newReporter(&output, &remote.Target{Root: t.TempDir(), Alpha: alpha, Contained: true}, "remote --node gpu").print(&remote.Report{Repository: conflict})
		return output.String()
	}
	heading := "remote: warning: " + repositoryConflictHeading + "\n"
	for _, test := range []struct {
		description string
		alpha       bool
		conflict    *remote.RepositoryConflict
		expected    string
	}{
		{
			"diverged", true,
			&remote.RepositoryConflict{
				Alpha:    remote.Repository{Commit: alphaCommit, Branch: "main"},
				Beta:     remote.Repository{Commit: betaCommit, Branch: "main"},
				Ancestor: ancestor,
			},
			heading +
				"remote:   local main at 1a1a1a1a1a1a, remote main at 2b2b2b2b2b2b (they last agreed on main at 0c0c0c0c0c0c)\n" +
				"remote:   to resolve it, run git reset 2b2b2b2b2b2b here (which keeps the files) and commit again, " +
				"or remote --node gpu git reset 1a1a1a1a1a1a and commit again there\n",
		},
		{
			"different branches from beta", false,
			&remote.RepositoryConflict{
				Alpha: remote.Repository{Commit: alphaCommit, Branch: "main"},
				Beta:  remote.Repository{Commit: betaCommit, Branch: "feature;x"},
			},
			heading +
				"remote:   local feature;x at 2b2b2b2b2b2b, remote main at 1a1a1a1a1a1a (they never agreed)\n" +
				"remote:   to resolve it, run git switch -C main, then git reset 1a1a1a1a1a1a here (which keeps the files) and commit again, " +
				"or remote --node gpu git switch -C 'feature;x', then remote --node gpu git reset 2b2b2b2b2b2b and commit again there\n",
		},
		{
			"detached", true,
			&remote.RepositoryConflict{
				Alpha: remote.Repository{Commit: alphaCommit},
				Beta:  remote.Repository{Commit: betaCommit, Branch: "main"},
			},
			heading +
				"remote:   local detached HEAD at 1a1a1a1a1a1a, remote main at 2b2b2b2b2b2b (they never agreed)\n" +
				"remote:   to resolve it, run git switch -C main, then git reset 2b2b2b2b2b2b here (which keeps the files) and commit again, " +
				"or remote --node gpu git switch --detach, then remote --node gpu git reset 1a1a1a1a1a1a and commit again there\n",
		},
		{
			"one way from alpha", true,
			&remote.RepositoryConflict{
				Alpha:  remote.Repository{Commit: alphaCommit, Branch: "main"},
				Beta:   remote.Repository{Commit: betaCommit, Branch: "main"},
				OneWay: true,
			},
			heading +
				"remote:   local main at 1a1a1a1a1a1a, remote main at 2b2b2b2b2b2b (they never agreed)\n" +
				"remote:   to resolve it, run remote --node gpu git reset 1a1a1a1a1a1a (which keeps the files there; alpha never takes beta's commits)\n",
		},
		{
			"one way from beta", false,
			&remote.RepositoryConflict{
				Alpha:  remote.Repository{Commit: alphaCommit, Branch: "main"},
				Beta:   remote.Repository{Commit: betaCommit, Branch: "main"},
				OneWay: true,
			},
			heading +
				"remote:   local main at 2b2b2b2b2b2b, remote main at 1a1a1a1a1a1a (they never agreed)\n" +
				"remote:   to resolve it, run git reset 1a1a1a1a1a1a here (which keeps the files; alpha never takes beta's commits)\n",
		},
	} {
		if output := report(test.alpha, test.conflict); output != test.expected {
			t.Errorf("%s: incorrect report:\n%s\nexpected:\n%s", test.description, output, test.expected)
		}
	}
}

func TestTruncatedConflict(t *testing.T) {
	conflict := remote.Conflict{
		Root:            "d",
		Beta:            []remote.Change{{Path: "d/file", Old: "file", New: "file"}},
		ExcludedChanges: 42,
	}
	report := &remote.Report{Conflicts: []remote.Conflict{conflict}}
	var output strings.Builder
	newReporter(&output, &remote.Target{Root: t.TempDir(), Contained: true}, "remote --node gpu").print(report)
	if !strings.Contains(output.String(), "42 more changes") || !strings.Contains(output.String(), "specify paths with remote --node gpu --diff") {
		t.Fatal("omissions weren't explained:", output.String())
	} else if paths := conflictPaths(report); strings.Join(paths, ",") != "d,d/file" {
		t.Fatal("truncated conflict root wasn't compared:", paths)
	}
}

func TestConflictRootSummary(t *testing.T) {
	// Listings retain actual change history, including omitted changes, and
	// use the warning formatter from either endpoint's perspective. Control
	// characters in roots and descendant paths are neutralized only for text.
	conflict := &remote.ConflictRoot{
		Path:            "sub/d\x1b",
		AlphaChanges:    []remote.Change{{Path: "sub/d\x1b", Old: "directory", New: "file"}},
		BetaChanges:     []remote.Change{{Path: "sub/d\x1b/child\x1b", New: "symbolic link"}},
		ExcludedChanges: 42,
	}
	for _, alpha := range []bool{true, false} {
		reports := newReporter(nil, &remote.Target{Root: t.TempDir(), Alpha: alpha, Contained: true, Path: "sub"}, "remote")
		summary := reports.describeConflict(conflict.Changes())
		side := "locally"
		if !alpha {
			side = "remotely"
		}
		if !strings.HasPrefix(summary, "d^[: ") || !strings.Contains(summary, "changed directory to file "+side) ||
			!strings.Contains(summary, "created symbolic link "+filepath.Join("d^[", "child^[")) ||
			!strings.Contains(summary, "42 more changes") || strings.Contains(summary, "\x1b") {
			t.Fatalf("incorrect summary: %q", summary)
		}
	}
}

func TestListedConflictChangesLimited(t *testing.T) {
	// Text listings describe a bounded number of each endpoint's changes,
	// keeping the first ones, such as the root's, and counting the rest with
	// those that the daemon already omitted, without modifying the listing.
	root := &remote.ConflictRoot{Path: "out", AlphaChanges: []remote.Change{{Path: "out", Old: "directory"}}, ExcludedChanges: 3}
	for i := range 11 {
		root.AlphaChanges = append(root.AlphaChanges, remote.Change{Path: fmt.Sprintf("out/%d", i), Old: "file"})
	}
	root.BetaChanges = []remote.Change{{Path: "out/0", Old: "file", New: "file"}, {Path: "out/1", Old: "file", New: "file"}}
	limited := limitChanges(root.Changes(), listedChanges)
	if len(limited.Alpha) != listedChanges || limited.Alpha[0].Path != "out" || len(limited.Beta) != 2 ||
		limited.ExcludedChanges != 3+12-listedChanges {
		t.Fatalf("incorrect limit: %+v", limited)
	} else if len(root.AlphaChanges) != 12 || root.ExcludedChanges != 3 {
		t.Fatal("listing modified:", root)
	}
	reports := newReporter(nil, &remote.Target{Root: t.TempDir(), Alpha: true, Contained: true}, "remote")
	if summary := reports.describeConflict(limited); !strings.HasPrefix(summary, "out: deleted directory locally") ||
		!strings.Contains(summary, "...and 10 more changes") || strings.Contains(summary, "out/5") {
		t.Fatalf("incorrect summary: %q", summary)
	}
}

func TestReporterAcrossEdges(t *testing.T) {
	// For a destination reached through the center, the submitting node's
	// edge names the center as its other side and suggests resolving its
	// conflicts through that edge, while the destination's edge names both of
	// its nodes and says where its conflicts can be resolved.
	var output strings.Builder
	target := &remote.Target{Root: t.TempDir(), Contained: true, Alpha: false, Node: "gpu", Via: "local"}
	conflict := remote.Conflict{
		Root:  "a",
		Alpha: []remote.Change{{Path: "a", Old: "file", New: "file"}},
		Beta:  []remote.Change{{Path: "a", Old: "file"}},
	}
	report := &remote.Report{
		Conflicts:  []remote.Conflict{conflict},
		Problems:   []remote.Problem{{Alpha: true, Path: "x", Error: "unreadable"}},
		Resolution: true,
		Destination: &remote.Report{
			Conflicts:  []remote.Conflict{{Root: "b", Alpha: []remote.Change{{Path: "b", New: "file"}}, Beta: []remote.Change{{Path: "b", New: "directory"}}}},
			Problems:   []remote.Problem{{Path: "y", Error: "too large", Warning: true}},
			Resolution: true,
			Repository: &remote.RepositoryConflict{Alpha: remote.Repository{Commit: "1111", Branch: "main"}, Beta: remote.Repository{Commit: "2222", Branch: "main"}},
		},
	}
	newReporter(&output, target, "remote --node gpu").print(report)
	expected := "remote: warning: on the edge to the center local, these conflicts aren't synchronized until resolved (see remote --diff and remote --help conflicts):\n" +
		"remote:   a: deleted file locally, modified file on the center local\n" +
		"remote: warning: this content couldn't be synchronized:\n" +
		"remote:   x (center local): unreadable\n" +
		"remote: warning: on gpu's edge with the center local, these conflicts aren't synchronized until resolved there " +
		"(list them with remote --node gpu --conflicts on the center local, or with remote --conflicts on gpu, and see remote --help conflicts):\n" +
		"remote:   b: created file on the center local, created directory on gpu\n" +
		"remote: warning: on gpu's edge with the center local, " + repositoryConflictHeading + "\n" +
		"remote:   center local main at 1111, gpu main at 2222 (they never agreed)\n" +
		"remote:   to resolve it, run remote --node gpu on the center local, or remote on gpu, which explain how\n" +
		"remote: warning: on gpu's edge with the center local, this content isn't synchronized, by design:\n" +
		"remote:   y (gpu): too large\n"
	if output.String() != expected {
		t.Fatalf("incorrect report:\n%s\nexpected:\n%s", output.String(), expected)
	} else if paths := conflictPaths(report); strings.Join(paths, ",") != "a,b" {
		t.Fatal("incorrect conflict paths:", paths)
	}
}

func TestReporterBranchConflicts(t *testing.T) {
	// Branches that conflict are named on one line, which refers to the listing
	// that explains how to resolve them.
	var output strings.Builder
	report := &remote.Report{BranchConflicts: []string{"a", "b/c"}, ExcludedBranchConflicts: 3}
	newReporter(&output, &remote.Target{Alpha: true}, "remote").print(report)
	expected := "remote: warning: these Git branches conflict, so they aren't synchronized until both sides have the same commit (see remote --conflicts):\n" +
		"remote:   a, b/c, and 3 more\n"
	if output.String() != expected {
		t.Errorf("incorrect report:\n%s\nexpected:\n%s", output.String(), expected)
	}

	// Those of a destination's edge are resolved there.
	output.Reset()
	target := &remote.Target{Alpha: false, Node: "gpu", Via: "local"}
	newReporter(&output, target, "remote --node gpu").print(&remote.Report{Destination: &remote.Report{BranchConflicts: []string{"a"}}})
	expected = "remote: warning: on gpu's edge with the center local, these Git branches conflict, so they aren't synchronized until both sides have the same commit " +
		"(list them with remote --node gpu --conflicts on the center local, or with remote --conflicts on gpu):\n" +
		"remote:   a\n"
	if output.String() != expected {
		t.Errorf("incorrect destination report:\n%s\nexpected:\n%s", output.String(), expected)
	}
}
