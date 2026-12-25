package restart_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// rawMark is a refusal mark of kind whose payload is written byte for byte,
// so a test can case a field name as no struct would marshal it. cause is
// its envelope's causation ID: the engine stamps every mark with its
// group's input ID (replay.Stamp), so a fixture states it too.
func rawMark(kind, id, cause, payload string) journal.Entry {
	return journal.Entry{Kind: kind, Envelope: event.Envelope{ID: id, Type: event.InputRefusedEventType,
		SchemaVersion: event.InputRefusedSchemaVersion, CausationID: cause, Payload: json.RawMessage(payload)}}
}

// caused is mark stamped, as the engine stamps it, with input's ID as cause.
func caused(mark, input journal.Entry) journal.Entry {
	mark.Envelope.CausationID = input.Envelope.ID
	return mark
}

// wantNamed fails unless err refuses, naming the mark id.
func wantNamed(t *testing.T, reader string, err error, id string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), id) {
		t.Errorf("%s = %v, want a refusal naming the mark %s", reader, err, id)
	}
}

// asInputMark is a refusal mark of input, recorded as an input under id,
// an ID that does not contain input's, so a refusal naming id names the mark.
func asInputMark(t *testing.T, id string, input journal.Entry) journal.Entry {
	mark := caused(refusalMark(t, input), input)
	mark.Kind, mark.Envelope.ID = journal.KindInput, id
	return mark
}

// A refusal mark recorded as an input, not among the decisions of the
// input it names, never lets the incident sale's retirement, fill or order
// status free the sale attempt: when it names one of them, names an input
// the log does not record, or names none readably while the log records any
// of them, ReadEndState (and so `operator approve`, book stated or not),
// CheckSaleAttempt (unspent, spent or cleared), CheckApprovedLatch,
// CheckIncidentInForce and CheckPendingCash refuse, naming the mark. A
// cased or repeated input_id in a mark recorded as a decision refuses
// ReadEndState and CheckSaleAttempt the same way (ADR 0019, amended 2026-10-15; ADR 0027, note of
// 2026-12-17, "a refused venue report is marked in the log"; fail closed,
// AGENTS.md).
func TestMarkRecordedAsAnInputNeverFreesTheSale(t *testing.T) {
	const sale = "joint-sale-1"
	retired := retiredEntry(t, sale)
	fill := fillOf(t, sale, "joint")
	status := saleReported(t, sale)
	session := sessionInput(t, "session:2")
	rid, rtype := retired.Envelope.ID, retired.Envelope.Type
	sid := session.Envelope.ID
	unnamed := sessionInput(t, "")
	for _, c := range []struct {
		name     string
		tail     []journal.Entry
		decision bool
	}{
		{"names the retirement", []journal.Entry{retired, asInputMark(t, "mark:1", retired)}, false},
		{"names the fill", []journal.Entry{fill, asInputMark(t, "mark:1", fill), retired}, false},
		{"names the order status", []journal.Entry{status, asInputMark(t, "mark:1", status), retired}, false},
		{"no input ID", []journal.Entry{retired, rawMark(journal.KindInput, "mark:no-id", rid,
			`{"input_type":"`+rtype+`","reason":"refused by the gate"}`)}, false},
		{"no input ID beside an input with no ID", []journal.Entry{retired, unnamed, rawMark(journal.KindInput, "mark:no-id", rid,
			`{"input_type":"`+rtype+`","reason":"refused by the gate"}`)}, false},
		{"names no input the log records", []journal.Entry{retired, rawMark(journal.KindInput, "mark:unknown", rid,
			`{"input_id":"`+strings.ToUpper(rid)+`","input_type":"`+rtype+`","reason":"refused by the gate"}`)}, false},
		{"names another mark", []journal.Entry{retired, rawMark(journal.KindInput, "mark:other", rid,
			`{"input_id":"mark:other","input_type":"`+rtype+`","reason":"refused by the gate"}`)}, false},
		{"decision with a repeated ID, cased", []journal.Entry{retired, rawMark(journal.KindDecision, "refused:cased-repeat", rid,
			`{"input_id":"`+rid+`","input_type":"`+rtype+`","reason":"refused by the gate","Input_ID":"`+rid+`"}`)}, true},
		{"decision with a cased ID", []journal.Entry{retired, rawMark(journal.KindDecision, "refused:cased", rid,
			`{"Input_ID":"`+rid+`","input_type":"`+rtype+`","reason":"refused by the gate"}`)}, true},
		{"decision with a cased ID in another group", []journal.Entry{retired, session, rawMark(journal.KindDecision, "refused:elsewhere", sid,
			`{"Input_ID":"`+rid+`","input_type":"`+rtype+`","reason":"refused by the gate"}`)}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := c.tail[slices.IndexFunc(c.tail, func(e journal.Entry) bool { return e.Envelope.Type == event.InputRefusedEventType })].Envelope.ID
			entries := started(append(endedWithAnUnsentSale(t), c.tail...)...)
			_, err := restart.ReadEndState(slices.Clone(entries), "joint", "run-1.log")
			wantNamed(t, "ReadEndState", err, id)
			wantNamed(t, "CheckSaleAttempt unspent", restart.CheckSaleAttempt(entries, saleApproval(false, 1), "run-1.log"), id)
			wantNamed(t, "CheckSaleAttempt spent", restart.CheckSaleAttempt(entries, saleApproval(true, 0), "run-1.log"), id)
			cleared := event.OperatorRunApprovedPayload{AccountID: "joint", IncidentID: incidentID}
			wantNamed(t, "CheckSaleAttempt clear", restart.CheckSaleAttempt(entries, cleared, "run-1.log"), id)
			if c.decision {
				return
			}
			latched := saleApproval(true, 0)
			latched.Boost.Latched = new(false)
			wantNamed(t, "CheckApprovedLatch", restart.CheckApprovedLatch(entries, latched, "run-1.log"), id)
			wantNamed(t, "CheckIncidentInForce", restart.CheckIncidentInForce(entries, saleApproval(true, 0), "run-1.log"), id)
			wantNamed(t, "CheckPendingCash", restart.CheckPendingCash(entries, saleApproval(true, 0), "run-1.log"), id)
		})
	}
}

// A Boost refusal mark recorded as an input that names an input the log
// records other than a retirement, fill or order status, or that names
// none readably in a log recording none of them, leaves the Boost reading
// as the log reads without it: that input cannot free the sale attempt,
// and the engine's start check refuses every such mark. RebalanceAtEnd
// still refuses it, naming the mark, for a log of any strategy
// (checkRebalanceMarkAsInput).
func TestBoostMarkAsInputOfAnotherInputReadsAsBefore(t *testing.T) {
	const sale = "joint-sale-1"
	retired := retiredEntry(t, sale)
	session := sessionInput(t, "session:2")
	for _, c := range []struct {
		name       string
		tail, mark []journal.Entry
	}{
		{"names the session input", []journal.Entry{retired, session}, []journal.Entry{asInputMark(t, "mark:1", session)}},
		{"no input ID, no retirement, fill or status", []journal.Entry{session}, []journal.Entry{rawMark(journal.KindInput, "mark:no-id", session.Envelope.ID,
			`{"input_type":"`+session.Envelope.Type+`","reason":"refused by the gate"}`)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := started(append(endedWithAnUnsentSale(t), c.tail...)...)
			marked := append(slices.Clone(base), c.mark...)
			want, wantErr := restart.ReadEndState(slices.Clone(base), "joint", "run-1.log")
			got, err := restart.ReadEndState(slices.Clone(marked), "joint", "run-1.log")
			if wantErr != nil || err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("ReadEndState = %+v, %v; want %+v, %v as without the mark", got, err, want, wantErr)
			}
			approval := saleApproval(want.SaleAttempted, want.SaleRetiredAttempts)
			approval.Boost.Latched = new(false)
			for name, check := range map[string]func([]journal.Entry, event.OperatorRunApprovedPayload, string) error{
				"CheckSaleAttempt": restart.CheckSaleAttempt, "CheckApprovedLatch": restart.CheckApprovedLatch,
				"CheckIncidentInForce": restart.CheckIncidentInForce, "CheckPendingCash": restart.CheckPendingCash,
			} {
				if got, want := check(marked, approval, "run-1.log"), check(base, approval, "run-1.log"); fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("%s = %v, want %v as without the mark", name, got, want)
				}
			}
			_, err = restart.RebalanceAtEnd(marked, "run-1.log")
			wantNamed(t, "RebalanceAtEnd", err, c.mark[0].Envelope.ID)
		})
	}
}

// Correctly placed marks keep their reading beside the input-case refusal:
// a placed refusal leaves the sale attempted, a placed processing failure
// keeps ErrProcessingFailed, and two placed marks keep ErrMoreThanOneMark
// without ErrProcessingFailed (journal.Refusals).
func TestPlacedMarksKeepTheirReading(t *testing.T) {
	const sale = "joint-sale-1"
	retired := retiredEntry(t, sale)
	refused := caused(refusalMark(t, retired), retired)
	failed := caused(failedRetirementMark(t, retired), retired)
	read := func(tail ...journal.Entry) ([]journal.Entry, restart.EndState, error) {
		entries := started(append(endedWithAnUnsentSale(t), tail...)...)
		end, err := restart.ReadEndState(slices.Clone(entries), "joint", "run-1.log")
		return entries, end, err
	}
	if _, end, err := read(retired, refused); err != nil || !end.SaleAttempted {
		t.Errorf("placed refusal: attempted=%v, %v; want the sale attempted", end.SaleAttempted, err)
	}
	if _, _, err := read(retired, failed); !errors.Is(err, journal.ErrProcessingFailed) {
		t.Errorf("placed processing failure = %v, want ErrProcessingFailed", err)
	}
	second := refused
	second.Envelope.ID = "refused:second"
	entries, _, err := read(retired, refused, second)
	if !errors.Is(err, journal.ErrMoreThanOneMark) || errors.Is(err, journal.ErrProcessingFailed) {
		t.Errorf("two placed marks = %v, want ErrMoreThanOneMark only", err)
	}
	if err := restart.CheckSaleAttempt(entries, saleApproval(true, 0), "run-1.log"); !errors.Is(err, journal.ErrMoreThanOneMark) {
		t.Errorf("CheckSaleAttempt on two placed marks = %v, want ErrMoreThanOneMark", err)
	}
}

// The IRA (Momentum) reading: the gate refused the colliding cancellation
// and marked it, so the second sell is still working. Its mark recorded as
// an input, not among the cancellation's decisions, never reads as no
// rebalance in progress: RebalanceAtEnd, ReadEndState and
// CheckRebalanceInProgress refuse, naming the mark (ADR 0026, point 5; ADR
// 0027, note of 2026-12-17, "a refused venue report is marked in the log";
// fail closed, AGENTS.md).
func TestIRAMarkRecordedAsAnInputRefusesTheReading(t *testing.T) {
	run, sells := twoSells(t)
	run.status("first", sharedVenueID, event.OrderLifecycleStatusCanceled, sells[0])
	run.mustRead("first")
	run.collide(event.OrderLifecycleStatusCanceled, sells[1])
	entries := slices.Clone(run.recorder.Entries())
	mark := &entries[len(entries)-1]
	if mark.Envelope.Type != event.InputRefusedEventType {
		t.Fatalf("setup: last record is %s, want the gate's mark", mark.Envelope.Type)
	}
	if got, err := restart.RebalanceAtEnd(entries, "run-1.log"); err != nil || describeRebalance(got) != describeRebalance(sellsWorking(sells[1])) {
		t.Fatalf("setup: placed mark reads %s, %v", describeRebalance(got), err)
	}
	mark.Kind = journal.KindInput
	_, err := restart.RebalanceAtEnd(entries, "run-1.log")
	wantNamed(t, "RebalanceAtEnd", err, mark.Envelope.ID)
	_, err = restart.ReadEndState(entries, sells[1].AccountID, "run-1.log")
	wantNamed(t, "ReadEndState", err, mark.Envelope.ID)
	none := event.OperatorRunApprovedPayload{AccountID: sells[1].AccountID, Momentum: &event.MomentumStateInForce{}}
	wantNamed(t, "CheckRebalanceInProgress", restart.CheckRebalanceInProgress(entries, none, "run-1.log"), mark.Envelope.ID)
}
