package restart_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// sharedVenueID is the venue order ID the first sell carries and a report on
// the second repeats, which the risk gate alone refuses.
const sharedVenueID = "order:11:7"

// twoSells is a momentum run whose January rebalance releases two sells.
func twoSells(t *testing.T) (*handlerRun, []event.OrderReleasedPayload) {
	t.Helper()
	run, _ := newHandlerRun(t)
	sells := run.monthHolding([]event.AccountPosition{{InstrumentID: "DDD", Quantity: 100}, {InstrumentID: "EEE", Quantity: 40}})
	if len(sells) != 2 || sells[0].Side != event.OrderSideSell || sells[1].Side != event.OrderSideSell {
		t.Fatalf("setup: January released %+v, want two sells", sells)
	}
	// By client order ID, as a clearance names them.
	slices.SortFunc(sells, func(a, b event.OrderReleasedPayload) int { return strings.Compare(a.ClientOrderID, b.ClientOrderID) })
	return run, sells
}

func (r *handlerRun) status(id, venueID, status string, o event.OrderReleasedPayload) {
	r.apply(id, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, r.hash, afterMonth, event.LimitOrderLifecyclePayload{
		AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: venueID, InstrumentID: o.InstrumentID, Side: o.Side,
		Status: status, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: afterMonth})
}

// collide feeds a report of status on o under sharedVenueID, which the gate
// must refuse.
func (r *handlerRun) collide(status string, o event.OrderReleasedPayload) {
	r.t.Helper()
	r.status("colliding", sharedVenueID, status, o)
	if err := r.errs["colliding"]; err == nil || !strings.Contains(err.Error(), "already carries") {
		r.t.Fatalf("setup: the colliding report: %v, want the gate's refusal", err)
	}
}

// mustRead fails when the run refused input id.
func (r *handlerRun) mustRead(id string) {
	r.t.Helper()
	if err, applied := r.errs[id]; !applied || err != nil {
		r.t.Fatalf("setup: the run refused %s: %v", id, err)
	}
}

func sellsWorking(sells ...event.OrderReleasedPayload) *event.RebalanceInProgress {
	return &event.RebalanceInProgress{DecisionID: janDecision, DecisionTime: time.Date(2025, time.January, 31, 21, 0, 0, 0, time.UTC),
		Phase: event.RebalancePhaseSellsWorking, ClientOrderIDs: ids(sells)}
}

// unmarked is entries as rules before 1.43.0 recorded them: with no mark of a
// refusal.
func unmarked(entries []journal.Entry) []journal.Entry {
	return slices.DeleteFunc(slices.Clone(entries), func(e journal.Entry) bool { return e.Envelope.Type == event.InputRefusedEventType })
}

// TestAReportOnlyTheGateRefusedEndsNoOrderAtTheLogsEnd: the run's log marks
// each venue report it refused (strategy.input.refused), and recovery counts
// nothing from one so marked, as the run did not, though the shared report
// rule accepts it (event.OrderReports; docs/manual/engine.md, "When two sells
// carry one IBKR order ID"). A log of rules before 1.43.0 holds no mark and
// reads by that rule alone.
func TestAReportOnlyTheGateRefusedEndsNoOrderAtTheLogsEnd(t *testing.T) {
	for name, c := range map[string]struct {
		run            func(r *handlerRun, sells []event.OrderReleasedPayload) *event.RebalanceInProgress
		withoutTheMark func(sells []event.OrderReleasedPayload) *event.RebalanceInProgress
	}{
		"the first sell had ended": {
			run: func(r *handlerRun, sells []event.OrderReleasedPayload) *event.RebalanceInProgress {
				r.status("first", sharedVenueID, event.OrderLifecycleStatusCanceled, sells[0])
				r.mustRead("first")
				r.collide(event.OrderLifecycleStatusCanceled, sells[1])
				return sellsWorking(sells[1])
			},
			withoutTheMark: func([]event.OrderReleasedPayload) *event.RebalanceInProgress { return nil },
		},
		"both unfinished, then cleared": {
			run: func(r *handlerRun, sells []event.OrderReleasedPayload) *event.RebalanceInProgress {
				r.status("first", sharedVenueID, event.OrderLifecycleStatusSubmitted, sells[0])
				r.collide(event.OrderLifecycleStatusCanceled, sells[1])
				r.clear(iraLogAccount, janDecision, ids(sells))
				r.mustRead("cleared:" + janDecision + ":" + iraLogAccount)
				return nil
			},
			withoutTheMark: func(sells []event.OrderReleasedPayload) *event.RebalanceInProgress { return sellsWorking(sells[0]) },
		},
		"the true cancellation follows": {
			run: func(r *handlerRun, sells []event.OrderReleasedPayload) *event.RebalanceInProgress {
				r.status("first", sharedVenueID, event.OrderLifecycleStatusSubmitted, sells[0])
				r.collide(event.OrderLifecycleStatusCanceled, sells[1])
				r.status("second", "order:11:8", event.OrderLifecycleStatusCanceled, sells[1])
				r.mustRead("second")
				return sellsWorking(sells[0])
			},
			withoutTheMark: func(sells []event.OrderReleasedPayload) *event.RebalanceInProgress { return sellsWorking(sells[0]) },
		},
		// The refused report still names its order, so the run refuses its
		// retirement as never sent, and so does recovery (ADR 0026, point 2,
		// "Boost", clarified 2026-12-16).
		"a refused submitted, then a retirement": {
			run: func(r *handlerRun, sells []event.OrderReleasedPayload) *event.RebalanceInProgress {
				r.status("first", sharedVenueID, event.OrderLifecycleStatusCanceled, sells[0])
				r.collide(event.OrderLifecycleStatusSubmitted, sells[1])
				r.retire(sells[1])
				if r.errs["retired:"+sells[1].ClientOrderID] == nil {
					r.t.Fatal("setup: the run read the retirement")
				}
				return sellsWorking(sells[1])
			},
			withoutTheMark: func(sells []event.OrderReleasedPayload) *event.RebalanceInProgress { return sellsWorking(sells[1]) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			run, sells := twoSells(t)
			want := c.run(run, sells)
			entries := run.recorder.Entries()
			got, err := restart.RebalanceAtEnd(entries, "run-1.log")
			if err != nil || describeRebalance(got) != describeRebalance(want) {
				t.Errorf("rebalance in progress = %s, %v; the run held %s", describeRebalance(got), err, describeRebalance(want))
			}
			got, err = restart.RebalanceAtEnd(unmarked(entries), "run-1.log")
			if want := c.withoutTheMark(sells); err != nil || describeRebalance(got) != describeRebalance(want) {
				t.Errorf("without the mark = %s, %v; want it read as before the mark, %s", describeRebalance(got), err, describeRebalance(want))
			}
		})
	}
}

// TestARebalanceAfterAClearedCollisionIsReadBack: the clearance the run
// applied ends both January sells, so a later rebalance with orders not
// terminal is the only one in progress. February's decision and order are
// January's records restated, added to the log the run wrote.
func TestARebalanceAfterAClearedCollisionIsReadBack(t *testing.T) {
	run, sells := twoSells(t)
	run.status("first", sharedVenueID, event.OrderLifecycleStatusSubmitted, sells[0])
	run.collide(event.OrderLifecycleStatusCanceled, sells[1])
	run.clear(iraLogAccount, janDecision, ids(sells))
	run.mustRead("cleared:" + janDecision + ":" + iraLogAccount)
	february := decidedRecord(t, janDecision)
	february.Envelope.Payload = bytes.ReplaceAll(february.Envelope.Payload, []byte("2025-01-31T21:00:00Z"), []byte("2025-02-28T21:00:00Z"))
	february.Envelope.ID = strings.Replace(janDecision, "2025-01-31", "2025-02-28", 1)
	entries := append(run.recorder.Entries(), february, releasedRecord(t, "DUIRA-feb", february.Envelope.ID, event.OrderSideSell))
	got, err := restart.RebalanceAtEnd(entries, "run-1.log")
	if err != nil || got == nil || got.DecisionID != february.Envelope.ID || !slices.Equal(got.ClientOrderIDs, []string{"DUIRA-feb"}) {
		t.Fatalf("rebalance in progress = %s, %v; want February's alone", describeRebalance(got), err)
	}
}

// TestADamagedRefusalMarkRefusesTheLog: a mark recovery cannot read, or that
// names another input than its group's, leaves unknown whether the run
// counted the report, so the log cannot be read back (fail closed, AGENTS.md;
// ADR 0015).
func TestADamagedRefusalMarkRefusesTheLog(t *testing.T) {
	for name, damage := range map[string]func(*event.Envelope){
		"not an object":   func(e *event.Envelope) { e.Payload = json.RawMessage(`"x"`) },
		"null":            func(e *event.Envelope) { e.Payload = json.RawMessage(`null`) },
		"unknown version": func(e *event.Envelope) { e.SchemaVersion = 99 },
		"another input": func(e *event.Envelope) {
			e.Payload = bytes.Replace(e.Payload, []byte(`"colliding"`), []byte(`"first"`), 1)
		},
		"another input type": func(e *event.Envelope) {
			e.Payload = bytes.Replace(e.Payload, []byte(event.OrderLifecycleEventType), []byte(event.FillEventType), 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			run, sells := twoSells(t)
			run.status("first", sharedVenueID, event.OrderLifecycleStatusCanceled, sells[0])
			run.collide(event.OrderLifecycleStatusCanceled, sells[1])
			entries := slices.Clone(run.recorder.Entries())
			damage(&entries[len(entries)-1].Envelope)
			if got, err := restart.RebalanceAtEnd(entries, "run-1.log"); err == nil || !strings.Contains(err.Error(), "cannot be read back") {
				t.Errorf("read as %s, %v; want it refused as one that cannot be read back", describeRebalance(got), err)
			}
		})
	}
}

// TestAProcessingFailureIsNeverReadAsARefusal: the run counted the report and
// then failed, so recovery does not say what it held (fail closed, AGENTS.md;
// ADR 0027, note of 2026-12-17).
func TestAProcessingFailureIsNeverReadAsARefusal(t *testing.T) {
	run, sells := twoSells(t)
	run.status("first", sharedVenueID, event.OrderLifecycleStatusCanceled, sells[0])
	run.collide(event.OrderLifecycleStatusCanceled, sells[1])
	entries := slices.Clone(run.recorder.Entries())
	mark := &entries[len(entries)-1].Envelope
	payload, err := json.Marshal(event.InputProcessingFailedPayload{InputID: "colliding", InputType: event.OrderLifecycleEventType, Outcome: event.OutcomeProcessingFailed, Reason: "no buys planned"})
	if err != nil {
		t.Fatal(err)
	}
	mark.SchemaVersion, mark.Payload = event.InputProcessingFailedVersion, payload
	got, err := restart.RebalanceAtEnd(entries, "run-1.log")
	if !errors.Is(err, journal.ErrProcessingFailed) || !strings.Contains(err.Error(), "cannot be read back") || !strings.Contains(err.Error(), "no buys planned") {
		t.Errorf("read as %s, %v; want it refused as one to investigate", describeRebalance(got), err)
	}
}
