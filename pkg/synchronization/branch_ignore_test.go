package synchronization

import (
	"strings"
	"testing"
)

// TestNewBranchIgnorer tests the matching of branch names against patterns.
func TestNewBranchIgnorer(t *testing.T) {
	for _, test := range []struct {
		// patterns are the patterns, separated by spaces.
		patterns string
		// ignored and synchronized are branches, separated by spaces.
		ignored, synchronized string
	}{
		{"", "", "main local/a"},
		{"local/*", "local/a local/a/b", "local locale/a my/local/a Local/a main"},
		{"local/**", "local/a local/a/b", "main"},
		{"local", "local", "local/a a/local"},
		{"*", "main local/a", ""},
		{"wip-?", "wip-1", "wip-12 wip- a/wip-1"},
		{"*-wip", "a-wip a/b-wip", "wip a-wip-b"},
		{"[ab]/* {x,y}z", "a/1 b/c xz yz", "c/1 z xyz"},
		{"local/* !local/shared", "local/a local/shared/a", "local/shared main"},
		{"!local/shared local/*", "local/a local/shared", "main"},
		{"* !main !release/*", "topic", "main release/1 release/1/2"},
		{`a\*`, "a*", "ab"},
	} {
		ignored, err := NewBranchIgnorer(strings.Fields(test.patterns))
		if err != nil {
			t.Errorf("patterns %q rejected: %v", test.patterns, err)
			continue
		}
		for _, branch := range strings.Fields(test.ignored) {
			if !ignored(branch) {
				t.Errorf("branch %s not ignored by %q", branch, test.patterns)
			}
		}
		for _, branch := range strings.Fields(test.synchronized) {
			if ignored(branch) {
				t.Errorf("branch %s ignored by %q", branch, test.patterns)
			}
		}
	}

	// Patterns that can't match anything are refused, rather than having no
	// effect.
	for _, pattern := range []string{"", "!", "local/", "!local/", "[a", "{a"} {
		if _, err := NewBranchIgnorer([]string{"main", pattern}); err == nil {
			t.Errorf("invalid pattern %q accepted", pattern)
		}
	}
	if _, err := NewBranchIgnorer([]string{"local/"}); err == nil || !strings.Contains(err.Error(), `"local/*"`) {
		t.Error("error for directory pattern doesn't suggest a wildcard:", err)
	}
}
