package restart_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// rawMark is a refusal mark of kind whose payload is written byte for byte,
// so a test can case or repeat a field name as no struct would marshal it.
// cause is its envelope's causation ID: the engine stamps every mark with
// its group's input ID (replay.Stamp), so a fixture states it too.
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

// wantReadBack fails unless err refuses, naming the mark id and saying
// run-1.log cannot be read back.
func wantReadBack(t *testing.T, reader string, err error, id string) {
	t.Helper()
	wantNamed(t, reader, err, id)
	const want = "engine: run-1.log cannot be read back"
	if err != nil && !strings.HasPrefix(err.Error(), want) {
		t.Errorf("%s = %v, want it to begin %q", reader, err, want)
	}
}

// asInputMark is a refusal mark of input, recorded as an input under id,
// an ID that does not contain input's, so a refusal naming id names the mark.
func asInputMark(t *testing.T, id string, input journal.Entry) journal.Entry {
	mark := caused(refusalMark(t, input), input)
	mark.Kind, mark.Envelope.ID = journal.KindInput, id
	return mark
}

// boostMarkCase is a Boost log ending with an unsent incident sale, then
// tail, which holds one refusal mark recorded as an input, under mark.
type boostMarkCase struct {
	name, mark string
	tail       []journal.Entry
}

// boostMarkCases are the Boost logs that hold a refusal mark recorded as an
// input and record a retirement, fill or order status, whatever input ID
// the mark states, wherever it stands and whichever version it is.
func boostMarkCases(t *testing.T) []boostMarkCase {
	const sale = "joint-sale-1"
	retired := retiredEntry(t, sale)
	fill := fillOf(t, sale, "joint")
	status := saleReported(t, sale)
	session := sessionInput(t, "session:2")
	rid, rtype := retired.Envelope.ID, retired.Envelope.Type
	tailed := func(payload string) string {
		return `{` + payload + `"input_type":"` + rtype + `","reason":"refused by the gate"}`
	}
	sessionNamed := asInputMark(t, "mark:1", session)
	sessionNamed.Envelope.CausationID = rid
	failed := failedRetirementMark(t, retired)
	failed.Kind, failed.Envelope.ID = journal.KindInput, "mark:failed"
	decided := saleReported(t, sale)
	decided.Kind, decided.Envelope.ID = journal.KindDecision, "lifecycle:synthetic"
	return []boostMarkCase{
		{"causation_retirement_payload_session", "mark:1", []journal.Entry{session, retired, sessionNamed}},
		{"names_the_retirement", "mark:1", []journal.Entry{retired, asInputMark(t, "mark:1", retired)}},
		{"names_the_fill", "mark:1", []journal.Entry{fill, asInputMark(t, "mark:1", fill), retired}},
		{"names_the_order_status", "mark:1", []journal.Entry{status, asInputMark(t, "mark:1", status), retired}},
		// A fill or venue order status refuses on its own, with no
		// retirement in the log.
		{"fill_alone", "mark:1", []journal.Entry{fill, asInputMark(t, "mark:1", fill)}},
		{"order_status_alone", "mark:1", []journal.Entry{status, asInputMark(t, "mark:1", status)}},
		{"names_unknown_input", "mark:unknown", []journal.Entry{retired, rawMark(journal.KindInput, "mark:unknown", rid, tailed(`"input_id":"`+strings.ToUpper(rid)+`",`))}},
		{"names_another_mark", "mark:other", []journal.Entry{retired, rawMark(journal.KindInput, "mark:other", rid, tailed(`"input_id":"mark:other",`))}},
		{"empty_id", "mark:empty", []journal.Entry{retired, rawMark(journal.KindInput, "mark:empty", rid, tailed(`"input_id":"",`))}},
		{"no_id", "mark:no-id", []journal.Entry{retired, rawMark(journal.KindInput, "mark:no-id", rid, tailed(``))}},
		{"payload_not_json", "mark:not-json", []journal.Entry{retired, rawMark(journal.KindInput, "mark:not-json", rid, `not json`)}},
		{"repeated_id", "mark:repeated", []journal.Entry{session, retired, rawMark(journal.KindInput, "mark:repeated", rid, tailed(`"input_id":"`+rid+`","input_id":"session:2",`))}},
		{"cased_id", "mark:cased", []journal.Entry{retired, rawMark(journal.KindInput, "mark:cased", rid, tailed(`"Input_ID":"`+rid+`",`))}},
		{"before_the_retirement", "mark:1", []journal.Entry{asInputMark(t, "mark:1", retired), retired}},
		{"version_2_mark", "mark:failed", []journal.Entry{retired, failed}},
		// A run's own order status decision counts as one too, so a dry
		// run's log is read by the same rule.
		{"order_status_decision", "mark:1", []journal.Entry{decided, asInputMark(t, "mark:1", decided)}},
	}
}

// TestBoostMarkAsInputRefusesWhateverItNames: a refusal mark is a decision
// of its input's group (ADR 0027, note of 2026-12-17, "a refused venue
// report is marked in the log"); one recorded as an input marks nothing, so
// in a Boost log that records a retirement, fill or order status, whatever
// input ID it states, the incident's one sale could read as freed (ADR
// 0019, amended 2026-10-15). ReadEndState refuses, naming the mark (fail
// closed, AGENTS.md).
func TestBoostMarkAsInputRefusesWhateverItNames(t *testing.T) {
	for _, c := range boostMarkCases(t) {
		t.Run(c.name, func(t *testing.T) {
			entries := started(append(endedWithAnUnsentSale(t), c.tail...)...)
			_, err := restart.ReadEndState(entries, "joint", "run-1.log")
			wantNamed(t, "ReadEndState", err, c.mark)
		})
	}
}

// TestBoostMarkAsInputRefusesEveryApprovalReader: every reader of a Boost
// log's sale attempt, latch, incident and pending cash refuses each such
// log, naming the mark, before any starting book can supersede it
// (ADR 0019, amended 2026-10-15 and 2026-10-21; ADR 0026, point 5). The
// refusal says the log cannot be read back, not which reading failed, as
// every reader shares it.
func TestBoostMarkAsInputRefusesEveryApprovalReader(t *testing.T) {
	for _, c := range boostMarkCases(t) {
		t.Run(c.name, func(t *testing.T) {
			entries := started(append(endedWithAnUnsentSale(t), c.tail...)...)
			wantReadBack(t, "CheckSaleAttempt unspent", restart.CheckSaleAttempt(entries, saleApproval(false, 1), "run-1.log"), c.mark)
			wantReadBack(t, "CheckSaleAttempt spent", restart.CheckSaleAttempt(entries, saleApproval(true, 0), "run-1.log"), c.mark)
			cleared := event.OperatorRunApprovedPayload{AccountID: "joint", IncidentID: incidentID}
			wantReadBack(t, "CheckSaleAttempt cleared", restart.CheckSaleAttempt(entries, cleared, "run-1.log"), c.mark)
			latched := saleApproval(true, 0)
			latched.Boost.Latched = new(false)
			wantReadBack(t, "CheckApprovedLatch", restart.CheckApprovedLatch(entries, latched, "run-1.log"), c.mark)
			wantReadBack(t, "CheckIncidentInForce", restart.CheckIncidentInForce(entries, saleApproval(true, 0), "run-1.log"), c.mark)
			wantReadBack(t, "CheckPendingCash", restart.CheckPendingCash(entries, saleApproval(true, 0), "run-1.log"), c.mark)
			booked := saleApproval(true, 0)
			booked.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
			wantReadBack(t, "CheckPendingCash book stated", restart.CheckPendingCash(entries, booked, "run-1.log"), c.mark)
		})
	}
}

// withConfiguration is entries with its configuration's payload replaced.
func withConfiguration(entries []journal.Entry, payload string) []journal.Entry {
	entries = slices.Clone(entries)
	entries[0].Envelope.Payload = json.RawMessage(payload)
	return entries
}

// TestMarkAsInputRefusesWhenTheStrategyIsUnknown: a log whose strategy is
// missing or unknown gets Momentum's strict check, so a refusal mark
// recorded as an input beside a retirement, fill or order status refuses
// every approval
// reader (sale attempt, latch, incident, pending cash), naming the mark and
// saying the log cannot be read back (ADR 0019, amended 2026-10-15; fail
// closed, AGENTS.md; docs/manual/restart.md, "A refusal mark recorded as an
// input"). RebalanceAtEnd refuses any such mark in such a log.
func TestMarkAsInputRefusesWhenTheStrategyIsUnknown(t *testing.T) {
	retired := retiredEntry(t, "joint-sale-1")
	base := started(append(endedWithAnUnsentSale(t), retired, asInputMark(t, "mark:1", retired))...)
	for name, payload := range map[string]string{
		"strategy_missing": `{"account_id":"joint"}`,
		"strategy_unknown": `{"strategy_id":"other","account_id":"joint"}`,
	} {
		t.Run(name, func(t *testing.T) {
			entries := withConfiguration(base, payload)
			_, err := restart.ReadEndState(entries, "joint", "run-1.log")
			wantNamed(t, "ReadEndState", err, "mark:1")
			wantReadBack(t, "CheckSaleAttempt", restart.CheckSaleAttempt(entries, saleApproval(false, 1), "run-1.log"), "mark:1")
			latched := saleApproval(true, 0)
			latched.Boost.Latched = new(false)
			wantReadBack(t, "CheckApprovedLatch", restart.CheckApprovedLatch(entries, latched, "run-1.log"), "mark:1")
			wantReadBack(t, "CheckIncidentInForce", restart.CheckIncidentInForce(entries, saleApproval(true, 0), "run-1.log"), "mark:1")
			wantReadBack(t, "CheckPendingCash", restart.CheckPendingCash(entries, saleApproval(true, 0), "run-1.log"), "mark:1")
		})
	}
}

// TestMarkAsInputAloneRefusesWhenTheStrategyIsUnknown: a log whose strategy
// is missing or unknown is read by Momentum's strict check, never Boost's
// looser one, so a refusal mark recorded as an input refuses every approval
// reader (sale attempt, latch, incident, pending cash) even with no
// retirement, fill or order status in the log, naming the mark and saying
// the log cannot be read back (ADR 0026, point 5; fail closed, AGENTS.md;
// docs/manual/restart.md, "A refusal mark recorded as an input").
func TestMarkAsInputAloneRefusesWhenTheStrategyIsUnknown(t *testing.T) {
	session := sessionInput(t, "session:2")
	base := started(append(endedWithAnUnsentSale(t), session, asInputMark(t, "mark:1", session))...)
	for name, payload := range map[string]string{
		"strategy_missing": `{"account_id":"joint"}`,
		"strategy_unknown": `{"strategy_id":"other","account_id":"joint"}`,
	} {
		t.Run(name, func(t *testing.T) {
			entries := withConfiguration(base, payload)
			wantReadBack(t, "CheckSaleAttempt", restart.CheckSaleAttempt(entries, saleApproval(false, 1), "run-1.log"), "mark:1")
			latched := saleApproval(true, 0)
			latched.Boost.Latched = new(false)
			wantReadBack(t, "CheckApprovedLatch", restart.CheckApprovedLatch(entries, latched, "run-1.log"), "mark:1")
			wantReadBack(t, "CheckIncidentInForce", restart.CheckIncidentInForce(entries, saleApproval(true, 0), "run-1.log"), "mark:1")
			wantReadBack(t, "CheckPendingCash", restart.CheckPendingCash(entries, saleApproval(true, 0), "run-1.log"), "mark:1")
		})
	}
}

// boostBoundaryCases are Boost logs holding a refusal mark recorded as an
// input and no retirement, fill or order status record: base without the
// mark, mark the mark.
func boostBoundaryCases(t *testing.T) map[string][2][]journal.Entry {
	session := sessionInput(t, "session:2")
	noID := rawMark(journal.KindInput, "mark:no-id", session.Envelope.ID,
		`{"input_type":"`+session.Envelope.Type+`","reason":"refused by the gate"}`)
	return map[string][2][]journal.Entry{
		"names_the_session_input": {{session}, {asInputMark(t, "mark:1", session)}},
		"no_input_id":             {{session}, {noID}},
	}
}

// TestBoostMarkAsInputReadsAsWithoutTheMarkWhenNoRetirementFillOrStatus: a Boost
// log holding a refusal mark recorded as an input but no retirement, fill
// or order status record reads as it does without the mark: no record of
// the log can free the sale. The engine's start check still refuses such
// a log (docs/manual/restart.md, "A refusal mark recorded as an input").
func TestBoostMarkAsInputReadsAsWithoutTheMarkWhenNoRetirementFillOrStatus(t *testing.T) {
	for name, c := range boostBoundaryCases(t) {
		t.Run(name, func(t *testing.T) {
			base := started(append(endedWithAnUnsentSale(t), c[0]...)...)
			marked := append(slices.Clone(base), c[1]...)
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
		})
	}
}

// TestRebalanceAtEndRefusesMarkAsInputForAnyStrategy: RebalanceAtEnd
// refuses every damaged mark, so it refuses a refusal mark recorded as an
// input in a log of any strategy, Boost's, a missing one or an unknown
// one, naming the mark (ADR 0026, point 5; fail closed, AGENTS.md).
func TestRebalanceAtEndRefusesMarkAsInputForAnyStrategy(t *testing.T) {
	retired := retiredEntry(t, "joint-sale-1")
	logs := map[string][]journal.Entry{
		"boost_with_retirement": started(append(endedWithAnUnsentSale(t), retired, asInputMark(t, "mark:1", retired))...),
	}
	for name, c := range boostBoundaryCases(t) {
		logs["boost_"+name] = started(append(append(endedWithAnUnsentSale(t), c[0]...), c[1]...)...)
	}
	logs["strategy_missing"] = withConfiguration(logs["boost_with_retirement"], `{"account_id":"joint"}`)
	logs["strategy_unknown"] = withConfiguration(logs["boost_with_retirement"], `{"strategy_id":"other","account_id":"joint"}`)
	for name, entries := range logs {
		t.Run(name, func(t *testing.T) {
			mark := entries[slices.IndexFunc(entries, func(e journal.Entry) bool {
				return e.Kind == journal.KindInput && e.Envelope.Type == event.InputRefusedEventType
			})].Envelope.ID
			_, err := restart.RebalanceAtEnd(entries, "run-1.log")
			wantNamed(t, "RebalanceAtEnd", err, mark)
		})
	}
}

// TestPlacedMarksKeepTheirReading: correctly placed marks keep their
// reading: a placed refusal leaves the sale attempted, a placed processing
// failure keeps ErrProcessingFailed, and two placed marks keep
// ErrMoreThanOneMark without ErrProcessingFailed (journal.Refusals).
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

// TestIRAMarkRecordedAsAnInputRefusesTheReading: the gate refused the
// colliding cancellation and marked it, so the second sell is still
// working. Its mark recorded as an input, not among the cancellation's
// decisions, never reads as no rebalance in progress: RebalanceAtEnd,
// ReadEndState and CheckRebalanceInProgress refuse, naming the mark, and so
// do CheckSaleAttempt, CheckIncidentInForce and CheckPendingCash (ADR 0026,
// point 5; ADR 0027, note of 2026-12-17, "a refused venue report is marked
// in the log"; fail closed, AGENTS.md).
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
	id := mark.Envelope.ID
	_, err := restart.RebalanceAtEnd(entries, "run-1.log")
	wantReadBack(t, "RebalanceAtEnd", err, id)
	_, err = restart.ReadEndState(entries, sells[1].AccountID, "run-1.log")
	wantNamed(t, "ReadEndState", err, id)
	none := event.OperatorRunApprovedPayload{AccountID: sells[1].AccountID, Momentum: &event.MomentumStateInForce{}}
	wantReadBack(t, "CheckRebalanceInProgress", restart.CheckRebalanceInProgress(entries, none, "run-1.log"), id)
	wantReadBack(t, "CheckSaleAttempt", restart.CheckSaleAttempt(entries, none, "run-1.log"), id)
	wantReadBack(t, "CheckIncidentInForce", restart.CheckIncidentInForce(entries, none, "run-1.log"), id)
	wantReadBack(t, "CheckPendingCash", restart.CheckPendingCash(entries, none, "run-1.log"), id)
}

// TestIRAMarkAsInputRefusesWithNoVenueRecord: in a Momentum log any refusal
// mark recorded as an input refuses every reading of the log, wherever it
// stands, so one naming a session input refuses even where the log records
// no retirement, fill or order status, which a Boost log would read as
// without the mark (docs/manual/restart.md, "A refusal mark recorded as an
// input"; ADR 0026, point 5; fail closed, AGENTS.md).
func TestIRAMarkAsInputRefusesWithNoVenueRecord(t *testing.T) {
	run, _ := newHandlerRun(t)
	run.approve("approval", run.hash, december())
	run.apply("calendar:1", event.SessionCalendarEventType, event.SessionCalendarSchemaVersion, run.hash, time.Date(2025, time.January, 2, 10, 0, 0, 0, time.UTC),
		event.SessionCalendarPayload{Source: "fixture", Sessions: []string{"2025-01-02", "2025-01-03"}})
	base := slices.Clone(run.recorder.Entries())
	session := base[slices.IndexFunc(base, func(e journal.Entry) bool { return e.Envelope.ID == "calendar:1" })]
	marked := append(slices.Clone(base), asInputMark(t, "mark:1", session))
	approval := event.OperatorRunApprovedPayload{AccountID: iraLogAccount, Momentum: &event.MomentumStateInForce{RebalanceInProgress: december()}}
	for name, check := range map[string]func([]journal.Entry, event.OperatorRunApprovedPayload, string) error{
		"CheckSaleAttempt": restart.CheckSaleAttempt, "CheckIncidentInForce": restart.CheckIncidentInForce,
		"CheckPendingCash": restart.CheckPendingCash, "CheckRebalanceInProgress": restart.CheckRebalanceInProgress,
	} {
		if err := check(base, approval, "run-1.log"); err != nil {
			t.Fatalf("setup: %s without the mark = %v, want nil", name, err)
		}
		wantReadBack(t, name, check(marked, approval, "run-1.log"), "mark:1")
	}
}
