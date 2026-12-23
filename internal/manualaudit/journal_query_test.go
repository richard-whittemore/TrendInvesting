package manualaudit

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// versionPhrases returns the ways the manual writes a list of schema versions
// that runs 1..N without a gap: "1 and 2" for two, "1, 2 and 3" or
// "1 through 3" for three, "1 through N" beyond. A list with a gap, not
// starting at 1, or shorter than two is an error.
func versionPhrases(vs []uint32) (string, error) {
	if len(vs) < 2 {
		return "", fmt.Errorf("version list %v has fewer than two versions", vs)
	}
	for i, v := range vs {
		if v != uint32(i+1) {
			return "", fmt.Errorf("version list %v is not 1 to %d without gaps", vs, len(vs))
		}
	}
	n := len(vs)
	switch n {
	case 2:
		return "1 and 2", nil
	case 3:
		return "1, 2 and 3|1 through 3", nil
	}
	return fmt.Sprintf("1 through %d", n), nil
}

func versionList(t *testing.T, vs []uint32) string {
	t.Helper()
	got, err := versionPhrases(vs)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestVersionPhrasesRefusesIrregularLists(t *testing.T) {
	for _, c := range []struct {
		name string
		vs   []uint32
		ok   bool
	}{
		{"gap", []uint32{1, 2, 3, 4, 6}, false},
		{"not from one", []uint32{2, 3, 4}, false},
		{"empty", nil, false},
		{"one element", []uint32{1}, false},
		{"two", []uint32{1, 2}, true},
		{"five", []uint32{1, 2, 3, 4, 5}, true},
	} {
		if _, err := versionPhrases(c.vs); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// TestJournalQueryManualListsFractionalSchemas guards the reader's inventory
// against the fixed-point schema families introduced by ADR 0026 D7-F. Each
// version is read from the event package that owns it and required in the
// manual's "What it reads, and what it does not" section, which lists them.
func TestJournalQueryManualListsFractionalSchemas(t *testing.T) {
	const reads = "What it reads, and what it does not"
	manual := manualSection(t, "journal-query.md", reads)
	for _, c := range []struct {
		version uint32
		what    string
	}{
		{event.FillTargetWeightFractionalVersion, "fractional target-weight"},
		{event.OrderLifecycleFractionalVersion, "fractional venue reports"},
		{event.OrderLifecycleFractionalSyntheticVersion, "fractional synthetic reports"},
		{event.AccountSnapshotFractionalPositionsVersion, "fractional positions"},
		{event.AccountSnapshotFractionalCashVersion, "fractional positions and cash"},
	} {
		requireIn(t, manual, reads, fmt.Sprintf(`\b%d \(%s\)`, c.version, c.what), "the "+c.what+" schema version")
	}
	for _, c := range []struct {
		kind     string
		versions []uint32
	}{
		{"planned orders of versions", event.OrderPlannedVersions()},
		{"releases of versions", event.OrderReleasedVersions()},
		{"refusals of versions", event.OrderRefusedVersions()},
		{"skipped trades of versions", event.OrderSkippedVersions()},
		{"retired orders of versions", event.OrderRetiredVersions()},
	} {
		requireIn(t, manual, reads, c.kind+` (?:`+versionList(t, c.versions)+`)\b`, c.kind+" the build reads")
	}
}

// TestJournalQueryManualExplainsScaleCutoverAndRefusals preserves the operator's
// account of checked legacy upcasts and invalid histories (ADR 0026 D7-F). The
// refusals keep the owner from trusting a history that cannot be summed, so each
// stays pinned in the section that explains them, "Running it".
func TestJournalQueryManualExplainsScaleCutoverAndRefusals(t *testing.T) {
	const running = "Running it"
	manual := manualSection(t, "journal-query.md", running)
	for _, want := range []string{
		"legacy whole-share records are upcast to ticks with overflow checked",
		"refuse negative legacy holdings during upcast",
		"fractional record followed by a whole-share record",
		"two different nonzero scales",
		"Only files without marks can",
		"name the account in an error",
		"before applying filters",
	} {
		requireIn(t, manual, running, regexp.QuoteMeta(want), "the scale behavior "+want)
	}
}
