package synchronization

import (
	"errors"
	"fmt"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// branchSeparatorReplacement replaces the slashes in the names of branches and
// in patterns for matching. It's a character that branch names can't contain.
const branchSeparatorReplacement = "\x01"

// branchIgnorePattern is a pattern for the names of branches.
type branchIgnorePattern struct {
	// negated indicates that the pattern excludes the branches that it matches
	// from those that previous patterns ignore.
	negated bool
	// pattern is the pattern, with replaced slashes.
	pattern string
}

// NewBranchIgnorer creates a function that determines whether or not Git mode
// ignores a branch, specified by its short name, given a session's branch
// ignore patterns (see Configuration.BranchIgnores). Patterns match whole
// names, and as in Git's own patterns for branches (such as those of git branch
// --list), their wildcards also match slashes, so that local/* matches every
// branch beneath local. A pattern that starts with an exclamation point negates
// the previous ones for the branches that it matches.
func NewBranchIgnorer(patterns []string) (func(string) bool, error) {
	// Parse the patterns.
	parsed := make([]branchIgnorePattern, 0, len(patterns))
	for _, pattern := range patterns {
		name, negated := strings.CutPrefix(pattern, "!")
		if name == "" {
			return nil, errors.New("empty branch ignore pattern")
		} else if strings.HasSuffix(name, "/") {
			return nil, fmt.Errorf("branch ignore pattern %q can't match any branch, whose names don't end with a slash (use %q for those beneath it)", pattern, pattern+"*")
		}
		name = strings.ReplaceAll(name, "/", branchSeparatorReplacement)
		if !doublestar.ValidatePattern(name) {
			return nil, fmt.Errorf("invalid branch ignore pattern %q", pattern)
		}
		parsed = append(parsed, branchIgnorePattern{negated: negated, pattern: name})
	}

	// Create the ignorer. The last pattern that matches decides.
	return func(branch string) bool {
		branch = strings.ReplaceAll(branch, "/", branchSeparatorReplacement)
		for p := len(parsed) - 1; p >= 0; p-- {
			if match, _ := doublestar.Match(parsed[p].pattern, branch); match {
				return !parsed[p].negated
			}
		}
		return false
	}, nil
}
