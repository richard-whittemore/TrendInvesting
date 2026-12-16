package manualaudit

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// versionList writes schema versions the way the manual does: "1 and 2" for two,
// and "1, 2 and 3" or "1 through 3" for a run from 1.
func versionList(vs []uint32) string {
	switch len(vs) {
	case 2:
		return fmt.Sprintf("%d and %d", vs[0], vs[1])
	case 3:
		return fmt.Sprintf("%d, %d and %d|1 through 3", vs[0], vs[1], vs[2])
	}
	return fmt.Sprintf("1 through %d", vs[len(vs)-1])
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
		requireIn(t, manual, reads, c.kind+` (?:`+versionList(c.versions)+`)\b`, c.kind+" the build reads")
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
		"before applying filters",
	} {
		requireIn(t, manual, running, regexp.QuoteMeta(want), "the scale behavior "+want)
	}
}
