package restart_test

import (
	"encoding/json"
	"errors"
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

// A refusal mark of the incident sale's retirement recorded as an input,
// not among the retirement's decisions, never lets the retirement free the
// sale attempt: ReadEndState (and so `operator approve`, book stated or
// not) and CheckSaleAttempt, unspent, spent or cleared, refuse, naming the
// mark (ADR 0019, amended 2026-10-15; ADR 0027, note of 2026-12-17, "a
// refused venue report is marked in the log"; fail closed, AGENTS.md). The
// cased-ID cases were refused before the input case was, and stay refused
// by name.
func TestMarkRecordedAsAnInputNeverFreesTheSale(t *testing.T) {
	const sale = "joint-sale-1"
	retired := retiredEntry(t, sale)
	session := sessionInput(t, "session:2")
	rid, rtype := retired.Envelope.ID, retired.Envelope.Type
	sid := session.Envelope.ID
	asInput := caused(refusalMark(t, retired), retired)
	asInput.Kind = journal.KindInput
	for _, c := range []struct {
		name string
		tail []journal.Entry
	}{
		{"refusal recorded as an input after the retirement", []journal.Entry{retired, asInput}},
		// With no readable input ID it could name the retirement.
		{"refusal with no input ID recorded as an input", []journal.Entry{retired, rawMark(journal.KindInput, "refused:no-id", rid,
			`{"input_type":"`+rtype+`","reason":"refused by the gate"}`)}},
		// Already refused before the input case was.
		{"repeated ID beside the retirement, cased", []journal.Entry{retired, rawMark(journal.KindDecision, "refused:cased-repeat", rid,
			`{"input_id":"`+rid+`","input_type":"`+rtype+`","reason":"refused by the gate","Input_ID":"`+rid+`"}`)}},
		{"cased ID beside the retirement", []journal.Entry{retired, rawMark(journal.KindDecision, "refused:cased", rid,
			`{"Input_ID":"`+rid+`","input_type":"`+rtype+`","reason":"refused by the gate"}`)}},
		{"cased ID in another group", []journal.Entry{retired, session, rawMark(journal.KindDecision, "refused:elsewhere", sid,
			`{"Input_ID":"`+rid+`","input_type":"`+rtype+`","reason":"refused by the gate"}`)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := c.tail[len(c.tail)-1].Envelope.ID
			entries := started(append(endedWithAnUnsentSale(t), c.tail...)...)
			end, err := restart.ReadEndState(slices.Clone(entries), "joint", "run-1.log")
			if err == nil {
				t.Logf("ReadEndState: attempted=%v order=%q retired=%d", end.SaleAttempted, end.SaleClientOrderID, end.SaleRetiredAttempts)
			}
			wantNamed(t, "ReadEndState", err, id)
			wantNamed(t, "CheckSaleAttempt unspent", restart.CheckSaleAttempt(entries, saleApproval(false, 1), "run-1.log"), id)
			wantNamed(t, "CheckSaleAttempt spent", restart.CheckSaleAttempt(entries, saleApproval(true, 0), "run-1.log"), id)
			cleared := event.OperatorRunApprovedPayload{AccountID: "joint", IncidentID: incidentID}
			wantNamed(t, "CheckSaleAttempt clear", restart.CheckSaleAttempt(entries, cleared, "run-1.log"), id)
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
	got, err := restart.RebalanceAtEnd(entries, "run-1.log")
	if err == nil {
		t.Logf("RebalanceAtEnd: %s", describeRebalance(got))
	}
	wantNamed(t, "RebalanceAtEnd", err, mark.Envelope.ID)
	_, err = restart.ReadEndState(entries, sells[1].AccountID, "run-1.log")
	wantNamed(t, "ReadEndState", err, mark.Envelope.ID)
	none := event.OperatorRunApprovedPayload{AccountID: sells[1].AccountID, Momentum: &event.MomentumStateInForce{}}
	wantNamed(t, "CheckRebalanceInProgress", restart.CheckRebalanceInProgress(entries, none, "run-1.log"), mark.Envelope.ID)
}
