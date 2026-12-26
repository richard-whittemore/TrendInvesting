package targetweight_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// handSellOfHHH is IBKR's snapshot at session's close: 100 HHH held, all in a
// sell the owner placed by hand, so a decision that exits HHH holds it back
// (ADR 0026, point 2.5).
func handSellOfHHH(t *testing.T, s *stream, session string) event.Envelope {
	t.Helper()
	at := closeOf(session)
	return s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:"+session, at, event.BrokerSnapshotPayload{
		AccountID: iraAccount, AsOf: at, Unreadable: []string{}, NetLiquidation: 12500, ExcessLiquidity: 12500,
		Positions:  []event.BrokerPosition{{InstrumentID: "HHH", Quantity: 100, Mark: 25, MarkSet: true}},
		OpenOrders: []event.BrokerOrder{{BrokerOrderID: "hand-1", InstrumentID: "HHH", Side: event.OrderSideSell, RemainingQuantity: 100, Status: event.BrokerOrderWorking}},
	})
}

// heldBackPages are the held-back sell pages the reporter reads from run r's
// log.
func heldBackPages(t *testing.T, r momentumResult) []report.Alert {
	t.Helper()
	var log []event.Envelope
	for _, e := range r.inputs {
		if e.Type == event.TargetWeightConfigurationEventType || e.Type == event.OperatorRunApprovedEventType {
			log = append(log, e)
		}
	}
	// The handler's decisions are unstamped; the recorder stamps the
	// acceptance with the approval it decided on, which every reader checks
	// (docs/manual/restart.md, "The IRA records which approval it accepted").
	for _, e := range r.decisions {
		if e.Type == event.RunApprovalAcceptedEventType {
			e.CausationID = log[len(log)-1].ID
		}
		log = append(log, e)
	}
	alerts, err := report.Alerts(log, "trad-ira")
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(alerts, func(a report.Alert) bool { return a.Kind != report.KindSellHeldBack })
}

// TestAFailedReconciliationWithNoStateRecordNeverReadsAsNormal: the gate
// journals no engine-state record for a failed reconciliation only when the
// state it would enter is already in force (ADR 0019, amended 2026-09-24),
// so the log already states it, by a record or by the run's approval, and
// the held-back page names it.
func TestAFailedReconciliationWithNoStateRecordNeverReadsAsNormal(t *testing.T) {
	for name, c := range map[string]struct {
		unreadable []string
		carried    *event.IncidentInForce
		actions    []string // each failed reconciliation's, in order
		states     int
		want       string
	}{
		"Degraded, then the same difference":  {nil, nil, []string{event.ReconciliationActionDegrade, event.ReconciliationActionDegrade}, 1, "but the engine is Degraded on instruments [HHH]"},
		"Halted, then unverifiable again":     {[]string{event.ReconciliationComponentPositions}, nil, []string{event.ReconciliationActionHalt, event.ReconciliationActionHalt}, 1, "but the engine is Halted"},
		"carried Halted, then a difference":   {nil, &event.IncidentInForce{State: event.EngineStateHalted}, []string{event.ReconciliationActionDegrade, event.ReconciliationActionDegrade}, 0, "but the engine is Halted"},
		"carried Degraded on that difference": {nil, &event.IncidentInForce{State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"HHH"}}, []string{event.ReconciliationActionDegrade, event.ReconciliationActionDegrade}, 0, "but the engine is Degraded on instruments [HHH]"},
	} {
		t.Run(name, func(t *testing.T) {
			approval := iraApproval(nil)
			if c.carried != nil {
				c.carried.IncidentID, c.carried.SaleAttempted = "engine-state:"+iraAccount+":1", new(false)
				approval.IncidentInForce = c.carried
			}
			r := simulateMomentum(t, momentumOptions{approval: approval, held: map[string]int64{"HHH": 100}, stopAfter: "2025-01-31",
				beforeClose: func(s *stream, session string) []event.Envelope {
					if session != "2025-01-31" {
						return nil
					}
					var in []event.Envelope
					for i, id := range []string{"reading:1", "reading:2"} {
						at := closeOf(session).Add(time.Duration(i+1) * time.Minute)
						p := event.ReconciliationPayload{AccountID: iraAccount, ReconciliationID: id, Trigger: event.ReconciliationTriggerMorning, AsOf: at,
							Unreadable: []string{}, Positions: []event.AccountPosition{{InstrumentID: "HHH", Quantity: 90}}, TotalCash: 10000, Currency: "USD"}
						if c.unreadable != nil {
							p.Unreadable, p.Positions = c.unreadable, []event.AccountPosition{}
						}
						in = append(in, s.envelope(t, event.ReconciliationEventType, event.ReconciliationSchemaVersion, id, at, p))
					}
					return append(in, handSellOfHHH(t, s, session))
				}})
			var actions []string
			for _, e := range ofType(r.decisions, event.ReconciliationResultEventType) {
				var p event.ReconciliationResultPayload
				decode(t, e, &p)
				if p.Action != event.ReconciliationActionContinue {
					actions = append(actions, p.Action)
				}
			}
			if states := len(ofType(r.decisions, event.EngineStateEventType)); !slices.Equal(actions, c.actions) || states != c.states {
				t.Fatalf("setup: failed reconciliations %v and %d state records, want %v and %d", actions, states, c.actions, c.states)
			}
			pages := heldBackPages(t, r)
			if len(pages) != 1 || !strings.Contains(pages[0].Body, c.want) {
				t.Errorf("pages %+v, want one that says %q", pages, c.want)
			}
		})
	}
}

// TestAHeldBackPageStaysWithItsRunsLog: a fresh run decides nothing before
// its declared start, so its log repeats no earlier month-end's page; one its
// own month-end raises names the state its approval put in force (ADR 0019,
// amended 2026-09-24, "The state survives a restart").
func TestAHeldBackPageStaysWithItsRunsLog(t *testing.T) {
	const normal = "the month's other sells and its buys go ahead"
	for name, c := range map[string]struct {
		in   *event.IncidentInForce
		want string
	}{
		"the incident cleared": {nil, normal},
		"carried Halted":       {&event.IncidentInForce{State: event.EngineStateHalted}, "but the engine is Halted"},
		"carried Degraded":     {&event.IncidentInForce{State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"HHH"}}, "but the engine is Degraded on instruments [HHH]"},
	} {
		t.Run(name, func(t *testing.T) {
			approval := iraApproval(nil)
			if c.in != nil {
				c.in.IncidentID, c.in.SaleAttempted = "engine-state:"+iraAccount+":1", new(false)
				approval.IncidentInForce = c.in
			}
			opts := momentumOptions{approval: approval, decideFrom: "2025-02-03", held: map[string]int64{"HHH": 100}, stopAfter: "2025-01-31",
				beforeClose: func(s *stream, session string) []event.Envelope {
					if session != "2025-01-31" && session != "2025-02-28" {
						return nil
					}
					return []event.Envelope{handSellOfHHH(t, s, session)}
				}}
			if pages := heldBackPages(t, simulateMomentum(t, opts)); len(pages) != 0 {
				t.Errorf("the fresh run's log pages for a month-end before its start: %+v", pages)
			}
			opts.stopAfter = "2025-02-28"
			pages := heldBackPages(t, simulateMomentum(t, opts))
			if len(pages) != 1 || !strings.Contains(pages[0].Body, "the session ending 2025-02-28") || !strings.Contains(pages[0].Body, c.want) {
				t.Fatalf("pages %+v, want February's, saying %q", pages, c.want)
			}
			if c.in != nil && strings.Contains(pages[0].Body, normal) {
				t.Errorf("the page reads the carried state as Normal:\n%s", pages[0].Body)
			}
		})
	}
}
