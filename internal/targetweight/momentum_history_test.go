package targetweight

import (
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight/momentum"
)

func TestMomentumRankingFailureIsNotAnEmptyUniverse(t *testing.T) {
	const last, cancelled, next = "2025-01-30", "2025-01-31", "2025-02-03"
	for _, input := range []string{event.UniverseInputBars, event.UniverseInputCompact} {
		t.Run(input, func(t *testing.T) {
			// Bypass snapshot validation to exercise RankUniverse's own refusal.
			row := event.UniverseRow{InstrumentID: "AAA", Type: "CS", Close: 20, Volume: 100}
			r := momentumRun{
				h: &Handler{}, rule: momentum.FCombo(), compact: input == event.UniverseInputCompact,
				last: last, calendar: []string{last, cancelled, next}, retracted: map[string]bool{},
				universe: &event.UniverseSnapshotPayload{Session: last, Rows: []event.UniverseRow{row, row}},
			}
			const want = "universe row AAA repeated"
			if reason, detail, err := r.mergeHistories(last); err == nil || !strings.Contains(err.Error(), want) || reason != "" || detail != "" {
				t.Errorf("mergeHistories returned %q, %q, %v, want only %q", reason, detail, err, want)
			}
			in := reportOf(t, r.h, "retract", event.SessionRetractedEventType, event.SessionRetractedSchemaVersion,
				event.SessionRetractedPayload{Source: "fixture", Session: cancelled, Reason: "exchange closed"})
			if out, err := r.applyRetraction(in); err == nil || !strings.Contains(err.Error(), want) || len(out) != 0 {
				t.Errorf("retraction returned %d records, %v, want only %q", len(out), err, want)
			}
			if !slices.Equal(r.calendar, []string{last, cancelled, next}) || r.retracted[cancelled] || r.pending != nil {
				t.Error("a failed ranking changed the calendar or pending decision")
			}
		})
	}
}
