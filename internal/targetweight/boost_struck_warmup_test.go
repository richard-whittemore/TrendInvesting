package targetweight_test

import (
	"fmt"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// TestBoostStruckWarmUpSessionLeavesNoGap shows why the adapter stops at
// a settled input absent from the run log (docs/manual/market-data.md,
// "When a warm-up repeats a settled input"). Without both bar and close,
// Boost sees no session to record as a gap (ADR 0026, point 5).
func TestBoostStruckWarmUpSessionLeavesNoGap(t *testing.T) {
	cfg := testConfiguration()
	h, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: sessionEnd(13)})
	if err != nil {
		t.Fatal(err)
	}
	s := &stream{hash: h.ConfigurationHash()}
	mustApply(t, h, s.envelope(t, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion,
		"configuration", sessionEnd(0), cfg))
	for i, price := range syntheticCloses()[:14] {
		if i == 12 {
			continue
		}
		at := sessionEnd(i)
		mustApply(t, h, s.envelope(t, event.CompletedBarEventType, event.CompletedBarAdjustedVersion,
			fmt.Sprintf("bar:%d", i), at, bar(price, at)))
		if i == 13 {
			acct := account{cash: 4000}
			mustApply(t, h, s.envelope(t, event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion,
				"snapshot:13", at, acct.snapshot(at, price)))
		}
		out := mustApply(t, h, s.envelope(t, event.SessionClosedEventType, event.SessionClosedSchemaVersion,
			fmt.Sprintf("session:%d", i), at, event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}}))
		if i < 13 {
			if len(out) != 0 {
				t.Fatalf("warm-up session %d emitted %d events", i, len(out))
			}
			continue
		}
		decisions := targets(t, out)
		if len(decisions) != 1 {
			t.Fatalf("session 13 produced %d decisions, want one", len(decisions))
		}
		d := decisions[0]
		if !d.SessionPeriodEnd.Equal(at) || d.Outcome != event.TargetsOutcomeDecided {
			t.Fatalf("want session 13 decided, got %+v", d)
		}
		if len(d.Boost.GapSessions) != 0 || d.Boost.ExitMean != 436.0/3 {
			t.Errorf("gaps %v, exit mean %v, want no gaps and (140 + 144 + 152) / 3", d.Boost.GapSessions, d.Boost.ExitMean)
		}
	}
}
