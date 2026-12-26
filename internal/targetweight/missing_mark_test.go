package targetweight_test

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// ADR 0026, amendment of 2026-10-29: replay preserves the adapter's
// exact reason; lack of evidence is never classified as a final refusal.
func TestMomentumWithheldPickPreservesAdapterEvidence(t *testing.T) {
	for _, tc := range []struct{ failure, detail string }{
		{event.MarkFailureTransient, "IBKR's answer to its contract request did not end within 5s, asked twice"},
		{event.MarkFailureFinal, "IBKR answered its contract request with error 200: No security definition"},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			r := simulateMomentum(t, momentumOptions{noMark: map[string]string{"2025-01-31": "AAA"}, stopAfter: "2025-01-31",
				beforeClose: func(s *stream, session string) []event.Envelope {
					if session != "2025-01-31" {
						return nil
					}
					at := closeOf(session)
					return []event.Envelope{s.envelope(t, event.MarkUnavailableEventType, event.MarkUnavailableSchemaVersion, "unavailable", at,
						event.MarkUnavailablePayload{InstrumentID: "AAA", AsOf: at, Source: event.AdapterIBKR, Failure: tc.failure, Detail: tc.detail})}
				}})
			p := targets(t, r.decisions)[0]
			if len(p.WithheldPicks) != 1 || p.WithheldPicks[0].Detail != tc.detail || p.WithheldPicks[0].Failure != tc.failure {
				t.Fatalf("evidence: %+v", p.WithheldPicks)
			}
		})
	}
}

func TestMomentumUnavailableMarkObservationsAdvance(t *testing.T) {
	h, s := momentumHandler(t)
	at := closeOf("2025-01-02")
	failure := func(id string, when time.Time) event.Envelope {
		return s.envelope(t, event.MarkUnavailableEventType, event.MarkUnavailableSchemaVersion, id, when,
			event.MarkUnavailablePayload{InstrumentID: "AAA", AsOf: when, Source: event.AdapterIBKR, Failure: event.MarkFailureTransient, Detail: "timeout"})
	}
	mark := func(id string, when time.Time) event.Envelope {
		return s.envelope(t, event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, id, when,
			event.MarkRecordedPayload{InstrumentID: "AAA", AsOf: when, Source: event.AdapterIBKR, Price: 100})
	}
	mustApply(t, h, failure("failed", at))
	mustRefuse(t, h, failure("repeated", at), "does not follow")
	mustRefuse(t, h, mark("old-mark", at), "does not follow")
	mustApply(t, h, mark("resolved", at.Add(time.Minute)))
	mustRefuse(t, h, failure("old-failure", at.Add(time.Minute)), "does not follow")
	bad := s.envelope(t, event.MarkUnavailableEventType, event.MarkUnavailableSchemaVersion, "invalid", at, event.MarkUnavailablePayload{})
	mustRefuse(t, h, bad, "invalid")
}

func TestRulesVersionDeclaresPickWithholding(t *testing.T) {
	if targetweight.BoostRulesVersion == "1.28.0" {
		t.Fatal("ADR 0016: withholding an IRA pick changes decisions and requires a rules bump")
	}
}

// A decided month's withholding survives the sell/buy boundary even if
// a later observation resolves the name (ADR 0026, 2026-10-29).
func TestMomentumWithheldPickStaysCashAfterSellsAndALaterMark(t *testing.T) {
	r := simulateMomentum(t, momentumOptions{noMark: map[string]string{"2025-02-28": "BBB"}, stopAfter: "2025-03-03"})
	h, s := momentumHandler(t)
	var decisions []event.Envelope
	inserted := false
	for _, in := range r.inputs {
		if in.Type == event.TargetWeightConfigurationEventType {
			continue
		}
		decisions = append(decisions, mustApply(t, h, s.envelope(t, in.Type, in.SchemaVersion, in.ID, in.EventTime, in.Payload))...)
		if in.ID == "session:2025-02-28" {
			at := closeOf("2025-02-28").Add(time.Hour)
			decisions = append(decisions, mustApply(t, h, s.envelope(t, event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, "late-BBB", at,
				event.MarkRecordedPayload{InstrumentID: "BBB", AsOf: at, Source: event.AdapterIBKR, Price: 100}))...)
			inserted = true
		}
	}
	if !inserted {
		t.Fatal("fixture never crossed the two-phase decision")
	}
	feb := targets(t, decisions)[1]
	if len(feb.WithheldPicks) != 1 || feb.WithheldPicks[0].InstrumentID != "BBB" {
		t.Fatalf("February: %+v", feb.WithheldPicks)
	}
	refusals := ofType(decisions, event.OrderRefusedEventType)
	if len(refusals) != 1 {
		t.Fatalf("refusals: %d", len(refusals))
	}
	var p event.OrderRefusedPayload
	decode(t, refusals[0], &p)
	if p.InstrumentID != "BBB" || p.Reason != event.RefusedMissingMark {
		t.Fatalf("late mark restored withheld buy: %+v", p)
	}
	if len(ofType(decisions, event.EngineStateEventType)) != 0 {
		t.Fatal("withholding degraded")
	}
	for _, buy := range released(t, decisions) {
		if buy.Side == event.OrderSideBuy && buy.InstrumentID == "IEF" {
			return
		}
	}
	t.Fatal("other buy after the sell phase was not released")
}

// ADR 0026, amendment of 2026-10-29: a buy needs an available mark
// when the sell phase ends, even if its mark was valid at the decision.
func TestMomentumLaterUnavailableMarkWithholdsDelayedBuy(t *testing.T) {
	for _, tc := range []struct{ failure, detail string }{
		{event.MarkFailureTransient, "mark lookup timed out"},
		{event.MarkFailureFinal, "IBKR answered its contract request with error 200: No security definition"},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			testMomentumLaterUnavailableMark(t, tc.failure, tc.detail)
		})
	}
}

func testMomentumLaterUnavailableMark(t *testing.T, failure, detail string) {
	t.Helper()
	r := simulateMomentum(t, momentumOptions{stopAfter: "2025-03-03"})
	h, s := momentumHandler(t)
	var decisions, buyPhase []event.Envelope
	inserted := false
	for _, in := range r.inputs {
		if in.Type == event.TargetWeightConfigurationEventType {
			continue
		}
		out := mustApply(t, h, s.envelope(t, in.Type, in.SchemaVersion, in.ID, in.EventTime, in.Payload))
		decisions = append(decisions, out...)
		if in.ID == "session:2025-02-28" {
			at := closeOf("2025-03-03").Add(-390 * time.Minute)
			for _, instrument := range []string{"IEF", "BBB"} {
				mustApply(t, h, s.envelope(t, event.MarkUnavailableEventType, event.MarkUnavailableSchemaVersion, "later-unavailable-"+instrument, at,
					event.MarkUnavailablePayload{InstrumentID: instrument, AsOf: at, Source: event.AdapterIBKR, Failure: failure, Detail: detail}))
			}
			inserted = true
			continue
		}
		if inserted && len(ofType(out, event.OrderPlannedEventType)) != 0 {
			buyPhase = out
			break
		}
	}
	if !inserted || len(buyPhase) == 0 {
		t.Fatal("fixture never crossed the sell/buy boundary after the unavailable observation")
	}
	feb := targets(t, decisions)[1]
	if len(feb.WithheldPicks) != 0 {
		t.Fatalf("mark was already missing at the decision: %+v", feb.WithheldPicks)
	}
	refusals := ofType(buyPhase, event.OrderRefusedEventType)
	if len(refusals) != 2 {
		t.Fatalf("delayed buy refusals: %d, want two for superseded marks; released: %+v", len(refusals), released(t, buyPhase))
	}
	refused := make(map[string]int)
	for _, refusal := range refusals {
		var p event.OrderRefusedPayload
		decode(t, refusal, &p)
		refused[p.InstrumentID]++
		if p.Reason != event.RefusedMissingMark || p.Figures.MarkSet {
			t.Errorf("superseded mark did not withhold buy: %+v", p)
		}
	}
	if !reflect.DeepEqual(refused, map[string]int{"BBB": 1, "IEF": 1}) {
		t.Errorf("refused instruments: %v", refused)
	}
	// The original decision remains immutable; later withholding records the
	// same targets and session with the adapter's evidence before its refusal.
	late := targets(t, buyPhase)
	wantWithheld := []event.WithheldPick{
		{InstrumentID: "BBB", Reason: event.RefusedMissingMark, Failure: failure, Detail: detail},
		{InstrumentID: "IEF", Reason: event.RefusedMissingMark, Failure: failure, Detail: detail},
	}
	if len(late) != 1 || !reflect.DeepEqual(late[0].Targets, feb.Targets) || !late[0].SessionPeriodEnd.Equal(feb.SessionPeriodEnd) ||
		!reflect.DeepEqual(late[0].WithheldPicks, wantWithheld) {
		t.Errorf("later withholding evidence: %+v, want original targets/session and sorted missing-mark evidence: %+v", late, wantWithheld)
	}
	journal := append([]event.Envelope{r.inputs[0]}, decisions...)
	alerts, err := report.Alerts(journal, "momentum-ira")
	if err != nil {
		t.Fatal(err)
	}
	pages := make(map[string]int)
	var generic int
	for _, a := range alerts {
		switch a.Kind {
		case report.KindPickWithheld:
			pages[a.Key]++
			if !a.Repeat || a.Severity != report.Urgent ||
				!strings.Contains(a.Title, failure) || !strings.Contains(a.Title, detail) {
				t.Errorf("later withholding page: %+v", a)
			}
		case report.KindRefusal, report.KindMissingData:
			generic++
		}
	}
	for _, instrument := range []string{"BBB", "IEF"} {
		count := 0
		for key, n := range pages {
			if strings.Contains(key, "2025-02:"+instrument) {
				count += n
			}
		}
		if count != 1 {
			t.Errorf("later unavailable mark: %s pages=%d, want 1; alerts: %+v", instrument, count, alerts)
		}
	}
	if len(pages) != 2 || generic != 0 {
		t.Errorf("later unavailable mark: per-pick pages=%v generic pages=%d, want two picks and no generic pages; alerts: %+v", pages, generic, alerts)
	}
	buys := released(t, buyPhase)
	if len(buys) != 0 {
		t.Fatalf("withheld buys released after the sell phase: %+v", buys)
	}
	if len(ofType(decisions, event.EngineStateEventType)) != 0 {
		t.Fatal("withholding degraded")
	}
}

// TestTheHandlerReadsTheAdaptersUnavailableMarkFixture: the momentum handler
// takes the failed lookup the IBKR adapter's test sends
// (adapter/ibkr/tests/test_ira.py) as BBB's last observation, so a second one
// at the same time is refused (ADR 0026, amendment of 2026-10-29; ADR 0015).
func TestTheHandlerReadsTheAdaptersUnavailableMarkFixture(t *testing.T) {
	raw, err := os.ReadFile("../../adapter/ibkr/tests/testdata/mark_unavailable.json")
	if err != nil {
		t.Fatal(err)
	}
	h, s := momentumHandler(t)
	at := time.Date(2027, time.January, 14, 21, 0, 0, 0, time.UTC)
	observed := func(id string) event.Envelope {
		return s.envelope(t, event.MarkUnavailableEventType, event.MarkUnavailableSchemaVersion, id, at, json.RawMessage(raw))
	}
	mustApply(t, h, observed("unavailable"))
	mustRefuse(t, h, observed("unavailable-again"), "unavailable mark for BBB does not follow its last observation")
}
