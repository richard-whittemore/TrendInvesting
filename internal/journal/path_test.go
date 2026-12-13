package journal_test

import (
	"path/filepath"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestSplitAsSpelledKeepsEveryComponent: the directory part is the path as
// written up to its last separator, never cleaned, because a ".." after a
// symbolic link climbs from the link's target (POSIX pathname resolution); a bare name's
// directory is the current one.
func TestSplitAsSpelledKeepsEveryComponent(t *testing.T) {
	t.Parallel()

	sep := string(filepath.Separator)
	for _, tc := range []struct{ path, dir, name string }{
		{"root" + sep + "link" + sep + ".." + sep + "run.journal", "root" + sep + "link" + sep + ".." + sep, "run.journal"},
		{"run.journal", ".", "run.journal"},
		{sep + "run.journal", sep, "run.journal"},
	} {
		dir, name := journal.SplitAsSpelled(tc.path)
		if dir != tc.dir || name != tc.name {
			t.Errorf("SplitAsSpelled(%q) = (%q, %q), want (%q, %q)", tc.path, dir, name, tc.dir, tc.name)
		}
	}
}
