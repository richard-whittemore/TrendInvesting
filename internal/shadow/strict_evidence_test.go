package shadow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// duplicatedInputID is mark with input_id stated twice, another input's
// first: encoding/json keeps the last copy, so a lenient read finds the
// mark's own input in it (ADR 0015, fail closed).
func duplicatedInputID(t *testing.T, mark event.Envelope) event.Envelope {
	t.Helper()
	out := mark
	out.Payload = bytes.Replace(mark.Payload, []byte(`"input_id":`), []byte(`"input_id":"fill:b","input_id":`), 1)
	if bytes.Equal(out.Payload, mark.Payload) {
		t.Fatal("the mark has no input_id to duplicate")
	}
	out.PayloadHash = event.HashPayload(out.Payload)
	return out
}

// TestAVersion1MarkWithAConflictingDuplicateInputIDIsNotEvidence: a
// candidate's version 1 mark stating input_id twice is ambiguous, so it is
// no evidence of the refusal even when the server's declaration covers the
// new mark (docs/manual/shadow-replay.md, "Reading the result").
func TestAVersion1MarkWithAConflictingDuplicateInputIDIsNotEvidence(t *testing.T) {
	in := fillInput(t)
	const reason = "unknown order"
	conflicting := duplicatedInputID(t, refusalMark(t, in, reason))
	log := replayRefusal(t, in, nil, []event.Envelope{conflicting}, reason)
	Declare("boost", "run-1.log", &log.Run, venueDeclarations(t), map[int]bool{})
	if len(log.Run.UnmatchedRefusedInputs) != 1 {
		t.Errorf("unmatched inputs = %+v, want the conflicting mark refused as evidence", log.Run.UnmatchedRefusedInputs)
	}
	report := refusalReport(t, false, log)
	if !strings.Contains(report, "no single readable candidate mark") {
		t.Fatalf("want the conflicting mark named as unreadable:\n%s", report)
	}
}

// TestProductionsVersion1MarkMustDecodeStrictly: production's mark is read
// as strictly as the candidate's, so a duplicated field is not the same
// refusal, whatever the lenient read found (fail closed, AGENTS.md).
func TestProductionsVersion1MarkMustDecodeStrictly(t *testing.T) {
	in := fillInput(t)
	const reason = "unknown order"
	mark := refusalMark(t, in, reason)
	marks := map[int]journal.Refusal{0: {Reason: reason}}
	group := func(m event.Envelope) []journal.Entry {
		return []journal.Entry{{Kind: journal.KindInput, Envelope: in}, {Kind: journal.KindDecision, Envelope: m}}
	}
	if !sameRecordedRefusal(marks, 0, reason, group(mark)) {
		t.Fatal("a well-formed mark with the same reason should be the same refusal")
	}
	if sameRecordedRefusal(marks, 0, reason, group(duplicatedInputID(t, mark))) {
		t.Fatal("a mark with a duplicated input_id was taken as the same refusal")
	}
}

// failingFill counts the fill it is given, as a handler that met
// event.ProcessingFailedError would, and counts every input that reaches it.
type failingFill struct {
	id    string
	mark  event.Envelope
	calls *[]string
}

func (h failingFill) Apply(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
	*h.calls = append(*h.calls, in.ID)
	if in.ID == h.id {
		return []event.Envelope{h.mark}, &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New("counted")}
	}
	return nil, nil
}

// TestACandidateProcessingFailureStopsTheReplay: after the candidate's
// engine counts a report and then fails, its books are unfinished, so no
// later input is applied or compared, and the log fails (ADR 0027, note of
// 2026-12-17; docs/manual/shadow-replay.md, "Reading the result").
func TestACandidateProcessingFailureStopsTheReplay(t *testing.T) {
	inputs := sessionInputs(t)
	in := fillInput(t)
	inputs[1] = in
	v2 := envelope(t, "input-processing-failed:"+in.ID, event.InputRefusedEventType, in.EventTime, 0,
		event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: "counted"})
	v2.SchemaVersion = event.InputProcessingFailedVersion
	var production, candidate []string
	recovery := recorded(t, failingFill{in.ID, v2, &production}, inputs)
	run, err := Replay(t.Context(), recovery, failingFill{in.ID, v2, &candidate}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(candidate, []string{inputs[0].ID, in.ID}) {
		t.Errorf("candidate was given %v, want nothing after the failed fill", candidate)
	}
	want := fmt.Sprintf("the candidate's engine failed processing input %q at record 2, so the 1 input(s) after it were not compared", in.ID)
	if run.Stopped != want || run.Inputs != 2 || run.Refusals != 1 || len(run.UnmatchedRefusedInputs) != 1 ||
		!slices.Equal(run.Sessions, []string{"2026-01-05"}) {
		t.Fatalf("run = %+v, want a stop after the failed fill with the later close neither applied nor counted", run)
	}
	report := refusalReport(t, false, LogReport{Name: "test.log", Strategy: "boost", Account: "joint", RecordedStrategy: "boost", RecordedRules: "1.0.0", Run: run})
	if !strings.Contains(report, "stopped: "+want) {
		t.Fatalf("want the stop named:\n%s", report)
	}
	// The input and decision counts are of the groups reached, so a stopped
	// log labels them as such (docs/manual/shadow-replay.md, "Reading the result").
	if !strings.Contains(report, "decision(s) reached before the stop") {
		t.Fatalf("want the counts labelled as reached before the stop:\n%s", report)
	}
}

// TestAMarkWithANonCanonicalKeyIsNotEvidence: encoding/json matches keys
// case-insensitively, so INPUT_TYPE reads as input_type; a mark that does
// not state exactly its declared fields, in their recorded case, is no
// evidence (ADR 0015, fail closed).
func TestAMarkWithANonCanonicalKeyIsNotEvidence(t *testing.T) {
	in := fillInput(t)
	const reason = "unknown order"
	mark := refusalMark(t, in, reason)
	mark.Payload = bytes.Replace(mark.Payload, []byte(`"input_type":`), []byte(`"INPUT_TYPE":`), 1)
	mark.PayloadHash = event.HashPayload(mark.Payload)
	log := replayRefusal(t, in, nil, []event.Envelope{mark}, reason)
	Declare("boost", "run-1.log", &log.Run, venueDeclarations(t), map[int]bool{})
	if len(log.Run.UnmatchedRefusedInputs) != 1 {
		t.Fatalf("unmatched inputs = %+v, want the non-canonical mark refused as evidence", log.Run.UnmatchedRefusedInputs)
	}
}

// TestAProcessingFailureMarkStopsTheReplayWhateverTheError: the candidate's
// group holding a processing failure's mark stops the replay even when the
// handler returned a plain error or none (ADR 0027, note of 2026-12-17).
func TestAProcessingFailureMarkStopsTheReplayWhateverTheError(t *testing.T) {
	for name, applyErr := range map[string]error{"plain error": errors.New("counted"), "no error": nil} {
		t.Run(name, func(t *testing.T) {
			inputs := sessionInputs(t)
			in := fillInput(t)
			inputs[1] = in
			v2 := envelope(t, "input-processing-failed:"+in.ID, event.InputRefusedEventType, in.EventTime, 0,
				event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: "counted"})
			v2.SchemaVersion = event.InputProcessingFailedVersion
			recovery := recorded(t, inputOutcome{id: in.ID}, inputs)
			run, err := Replay(t.Context(), recovery, inputOutcome{in.ID, []event.Envelope{v2}, applyErr}, testVersion)
			if err != nil || run.Stopped == "" || run.Inputs != 2 || !slices.Equal(run.Sessions, []string{"2026-01-05"}) {
				t.Fatalf("run = %+v, %v; want a stop after the failed fill", run, err)
			}
		})
	}
}

// TestAnAccountAfterAPreQuotedEscapeIsMasked: a handler that quoted its
// reason with %q leaves an escape such as \n against the account number,
// which must still be masked (docs/manual/shadow-replay.md, "What it never
// prints").
func TestAnAccountAfterAPreQuotedEscapeIsMasked(t *testing.T) {
	reason := fmt.Sprintf("refused %q", "stale\nDU1234567")
	log := replayRefusal(t, markInput(t), nil, nil, reason)
	report := refusalReport(t, false, log)
	if strings.Contains(report, "1234567") || !strings.Contains(report, `\\n<account …67>`) {
		t.Fatalf("want the account after the escape masked:\n%s", report)
	}
}

// TestStatesAKeyTwiceFailsClosed: a key stated twice, in any case, or a
// payload the scan cannot read, is never taken as a mark stating each field
// once (ADR 0015, fail closed).
func TestStatesAKeyTwiceFailsClosed(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"input_id":"a","reason":"b"}`:   false,
		`{"input_id":"a","INPUT_ID":"b"}`: true,
		`["input_id"]`:                    true,
		``:                                true,
		`{"input_id":"a",`:                true,
		`{"input_id":}`:                   true,
	} {
		if got := statesAKeyTwice([]byte(raw)); got != want {
			t.Errorf("statesAKeyTwice(%q) = %v, want %v", raw, got, want)
		}
	}
}

// TestMaskReadsEachEscapeBeforeAnAccount: the escape itself stays readable
// when it parses; one that does not parse fails closed, masking the whole
// run after the backslash when it holds an account-shaped tail
// (docs/manual/shadow-replay.md, "What it never prints").
func TestMaskReadsEachEscapeBeforeAnAccount(t *testing.T) {
	for in, want := range map[string]string{
		`a\nDU1234567 b`:   `a\n<account …67> b`,
		`a\tU1234567`:      `a\t<account …67>`,
		`a\x41DU1234567`:   `a\x41<account …67>`,
		`a\u00e9DU1234567`: `a\u00e9<account …67>`,
		`a\qDU1234567`:     `a\<account …67>`,
		`a\nstale \qstale`: `a\nstale \qstale`,
		`a\\nDU1234567`:    `a\\n<account …67>`,
		`a\"DU1234567\"`:   `a\"<account …67>\"`,
		`a\nDURATION`:      `a\nDURATION`,
	} {
		if got := Mask(in); got != want {
			t.Errorf("Mask(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestStatesExactlyFailsClosed: a mark missing a declared field, stating
// another, or not an object is never taken as stating exactly its fields
// (ADR 0015, fail closed).
func TestStatesExactlyFailsClosed(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"input_id":"a","input_type":"b","reason":"c"}`: true,
		`{"input_id":"a","input_type":"b","note":"c"}`:   false,
		`{"input_id":"a","input_type":"b"}`:              false,
		`["input_id"]`:                                   false,
	} {
		if got := statesExactly([]byte(raw), refusalMarkKeys); got != want {
			t.Errorf("statesExactly(%q) = %v, want %v", raw, got, want)
		}
	}
}

// TestAProcessingFailureOnTheLastInputSaysSo: a stop at the log's last
// input names it as the last, not as leaving inputs uncompared
// (docs/manual/shadow-replay.md, "Reading the result").
func TestAProcessingFailureOnTheLastInputSaysSo(t *testing.T) {
	inputs := sessionInputs(t)[:2]
	in := fillInput(t)
	inputs[1] = in
	v2 := envelope(t, "input-processing-failed:"+in.ID, event.InputRefusedEventType, in.EventTime, 0,
		event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: "counted"})
	v2.SchemaVersion = event.InputProcessingFailedVersion
	recovery := recorded(t, inputOutcome{id: in.ID}, inputs)
	run, err := Replay(t.Context(), recovery, inputOutcome{in.ID, []event.Envelope{v2}, nil}, testVersion)
	want := fmt.Sprintf("the candidate's engine failed processing input %q at record 2, the log's last input", in.ID)
	if err != nil || run.Stopped != want {
		t.Fatalf("stopped = %q, %v; want %q", run.Stopped, err, want)
	}
}
