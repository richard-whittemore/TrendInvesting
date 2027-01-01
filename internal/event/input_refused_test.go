package event_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

func validInputRefused() event.InputRefusedPayload {
	return event.InputRefusedPayload{InputID: "fill:1", InputType: event.FillEventType, Reason: "names an order never released"}
}

// TestAnInputRefusedRecordNamesTheReportAndWhy: the record names a venue
// report's input, its type and the reason, and is invalid without any of
// them or for an input whose refusal is not recorded.
func TestAnInputRefusedRecordNamesTheReportAndWhy(t *testing.T) {
	if event.InputRefusedEventType != "strategy.input.refused" || event.InputRefusedSchemaVersion != 1 {
		t.Errorf("type %q version %d", event.InputRefusedEventType, event.InputRefusedSchemaVersion)
	}
	good := validInputRefused()
	for _, reportType := range []string{event.FillEventType, event.OrderLifecycleEventType, event.OrderRetiredEventType, event.RebalanceClearedEventType} {
		p := good
		p.InputType = reportType
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", reportType, err)
		}
	}
	for want, change := range map[string]func(*event.InputRefusedPayload){
		"input id is required": func(p *event.InputRefusedPayload) { p.InputID = "" },
		"input type":           func(p *event.InputRefusedPayload) { p.InputType = event.OperatorRunApprovedEventType },
		"reason is required":   func(p *event.InputRefusedPayload) { p.Reason = " " },
	} {
		p := good
		change(&p)
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: error %v, want one mentioning %q", p, err, want)
		}
	}
}

// TestTheRefusedInputsLogFixtureDecodes: the log the adapter's reader is
// tested against (adapter/ibkr/tests/test_engine_log.py) is a whole durable
// log, and each refusal in it is version 1 of the record and names the input
// of its own group.
func TestTheRefusedInputsLogFixtureDecodes(t *testing.T) {
	file, err := os.Open(filepath.Join("..", "..", "adapter", "ibkr", "tests", "testdata", "engine_log_refused.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	recovery, err := journal.RecoverLog(file)
	if err != nil {
		t.Fatal(err)
	}
	var input event.Envelope
	refused := map[string]bool{}
	for _, entry := range recovery.Entries {
		e := entry.Envelope
		if entry.Kind == journal.KindInput {
			input = e
			continue
		}
		if e.Type != event.InputRefusedEventType {
			continue
		}
		var p event.InputRefusedPayload
		if err := event.DecodeStrict(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if err := p.Validate(); err != nil || e.SchemaVersion != event.InputRefusedSchemaVersion || p.InputID != input.ID || p.InputType != input.Type || e.CausationID != input.ID {
			t.Errorf("refusal %+v of input %s (%s): %v", p, input.ID, input.Type, err)
		}
		refused[p.InputType] = true
	}
	if len(refused) != 4 {
		t.Errorf("the fixture records refusals of %v, want a fill, a lifecycle report, a retirement and a clearance", refused)
	}
}

func validInputProcessingFailed() event.InputProcessingFailedPayload {
	return event.InputProcessingFailedPayload{InputID: "fill:1", InputType: event.FillEventType, Outcome: event.OutcomeProcessingFailed, Reason: "the buys could not be planned"}
}

// TestAProcessingFailedRecordNamesTheReportAndWhy: it is a version of the
// refusal's own record, so a reader of version 1 alone refuses it (ADR 0015),
// and it states a venue report, the one outcome and a reason.
func TestAProcessingFailedRecordNamesTheReportAndWhy(t *testing.T) {
	if event.InputProcessingFailedVersion != 2 {
		t.Errorf("version %d, want the refusal record's 2", event.InputProcessingFailedVersion)
	}
	if err := validInputProcessingFailed().Validate(); err != nil {
		t.Error(err)
	}
	for want, change := range map[string]func(*event.InputProcessingFailedPayload){
		"input id is required": func(p *event.InputProcessingFailedPayload) { p.InputID = "" },
		"input type":           func(p *event.InputProcessingFailedPayload) { p.InputType = event.OperatorRunApprovedEventType },
		"outcome":              func(p *event.InputProcessingFailedPayload) { p.Outcome = "" },
		"reason is required":   func(p *event.InputProcessingFailedPayload) { p.Reason = " " },
	} {
		p := validInputProcessingFailed()
		change(&p)
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: error %v, want one mentioning %q", p, err, want)
		}
	}
}

// TestTheProcessingFailureLogFixtureDecodes: the log the adapter's readers are
// tested against (adapter/ibkr/tests/test_engine_log.py) is a whole durable
// log, its one mark version 2 of the record on the fill beside it.
func TestTheProcessingFailureLogFixtureDecodes(t *testing.T) {
	file, err := os.Open(filepath.Join("..", "..", "adapter", "ibkr", "tests", "testdata", "engine_log_processing_failed.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	recovery, err := journal.RecoverLog(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovery.Entries) != 2 {
		t.Fatalf("the fixture holds %d records, want the fill and its mark", len(recovery.Entries))
	}
	input, mark := recovery.Entries[0].Envelope, recovery.Entries[1].Envelope
	var p event.InputProcessingFailedPayload
	if err := event.DecodeStrict(mark.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil || mark.Type != event.InputRefusedEventType || mark.SchemaVersion != event.InputProcessingFailedVersion || p.InputID != input.ID || p.InputType != input.Type {
		t.Errorf("mark %+v (version %d) of input %s: %v", p, mark.SchemaVersion, input.ID, err)
	}
}

// TestAProcessingFailedErrorNamesTheReportAndKeepsItsCause: the adapter and
// the person are told which report was counted and why the engine then failed.
func TestAProcessingFailedErrorNamesTheReportAndKeepsItsCause(t *testing.T) {
	cause := errors.New("the buys could not be planned")
	err := error(&event.ProcessingFailedError{InputID: "fill:1", InputType: event.FillEventType, Err: cause})
	if want := "the engine counted execution.fill fill:1 and then failed, so its state needs investigation: the buys could not be planned"; err.Error() != want {
		t.Errorf("says %q, want %q", err, want)
	}
	if !errors.Is(err, cause) {
		t.Error("the cause is lost")
	}
}

func TestARefusedObservationNamesTheInputWithoutClaimingItWasCounted(t *testing.T) {
	cause := errors.New("duplicate key")
	for _, typ := range []string{event.BrokerSnapshotEventType, event.ReconciliationEventType} {
		err := &event.ProcessingFailedError{InputID: "reading", InputType: typ, Err: cause, Refused: true}
		want := "the engine refused " + typ + " reading, so its state needs investigation: duplicate key"
		if err.Error() != want || !errors.Is(err, cause) {
			t.Errorf("got %v, want %q with its cause", err, want)
		}
	}
}

// A restart can use only a reason read from an unambiguous mark for its
// own input (docs/manual/restart.md).
func TestRefusalMarkReasonRequiresAnExactMark(t *testing.T) {
	in := event.Envelope{ID: "f", Type: event.FillEventType}
	const fields = `"input_id":"f","input_type":"execution.fill","reason":"bad"`
	for _, test := range []struct {
		name      string
		version   uint32
		raw, want string
	}{
		{"refused", 1, `{` + fields + `}`, "bad"},
		{"failed", 2, `{` + fields + `,"outcome":"processing_failed"}`, "bad"},
		{"duplicate", 1, `{"input_id":"other",` + fields + `}`, ""},
		{"unreadable", 1, `[]`, ""},
		{"misplaced", 1, `{"input_id":"other","input_type":"execution.fill","reason":"bad"}`, ""},
		{"unknown field", 1, `{` + fields + `,"extra":null}`, ""},
		{"invalid outcome", 2, `{` + fields + `,"outcome":"refused"}`, ""},
		{"blank reason", 1, `{"input_id":"f","input_type":"execution.fill","reason":" "}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			mark := event.Envelope{Type: event.InputRefusedEventType, SchemaVersion: test.version, CausationID: in.ID, Payload: []byte(test.raw)}
			reason, err := event.RefusalMarkReason(in, mark)
			if reason != test.want || (err == nil) != (test.want != "") {
				t.Errorf("got %q, %v, want %q and an error only for an invalid mark", reason, err, test.want)
			}
		})
	}
}

// A mark whose text Go's decoder would rewrite to U+FFFD (invalid UTF-8, a
// lone surrogate escape) is refused, as the adapter refuses text that is not
// valid UTF-8; a paired surrogate escape is valid text (docs/manual/restart.md).
func TestRefusalMarkReasonRefusesTextTheDecoderWouldRewrite(t *testing.T) {
	for _, test := range []struct {
		name, inputID, raw string
		ok                 bool
	}{
		{"lone high surrogate id", "\ufffd", `{"input_id":"\ud800","input_type":"execution.fill","reason":"bad"}`, false},
		{"lone low surrogate reason", "f", `{"input_id":"f","input_type":"execution.fill","reason":"bad \udc00"}`, false},
		{"high surrogate then text", "f", `{"input_id":"f","input_type":"execution.fill","reason":"\ud83dx"}`, false},
		{"two high surrogates", "f", `{"input_id":"f","input_type":"execution.fill","reason":"\ud83d\ud83d"}`, false},
		{"invalid utf-8 reason", "f", "{\"input_id\":\"f\",\"input_type\":\"execution.fill\",\"reason\":\"bad \xff\"}", false},
		{"invalid utf-8 id", "\ufffd", "{\"input_id\":\"\xc3\",\"input_type\":\"execution.fill\",\"reason\":\"bad\"}", false},
		{"paired surrogates", "f", `{"input_id":"f","input_type":"execution.fill","reason":"\ud83d\ude00 bad"}`, true},
		{"upper-case paired surrogates", "f", `{"input_id":"f","input_type":"execution.fill","reason":"\uD83D\uDE00 bad"}`, true},
		{"upper-case lone surrogate", "f", `{"input_id":"f","input_type":"execution.fill","reason":"\uDFFF bad"}`, false},
		{"high surrogate then an escaped backslash", "f", `{"input_id":"f","input_type":"execution.fill","reason":"\ud83d\\udc00"}`, false},
		{"other escapes", "f", `{"input_id":"f","input_type":"execution.fill","reason":"caf\u00e9\n\"bad\""}`, true},
		{"escaped backslash before u", "f", `{"input_id":"f","input_type":"execution.fill","reason":"\\ud800"}`, true},
		{"replacement character written plainly", "\ufffd", `{"input_id":"` + "\ufffd" + `","input_type":"execution.fill","reason":"bad"}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := event.Envelope{ID: test.inputID, Type: event.FillEventType}
			mark := event.Envelope{Type: event.InputRefusedEventType, SchemaVersion: 1, CausationID: in.ID, Payload: []byte(test.raw)}
			_, err := event.RefusalMarkReason(in, mark)
			if (err == nil) != test.ok {
				t.Errorf("error %v, want an error: %v", err, !test.ok)
			}
		})
	}
}

// A mark stating more fields than any version has is refused once the
// fields seen pass that count, before the rest of the payload is read.
func TestRefusalMarkReasonRefusesTooManyFieldsBeforeReadingThemAll(t *testing.T) {
	const five = `{"input_id":"f","input_type":"execution.fill","reason":"bad","outcome":"processing_failed","e":1,`
	var many strings.Builder
	many.WriteString(`{"input_id":"f","input_type":"execution.fill","reason":"bad"`)
	for i := range 100000 {
		many.WriteString(`,"k` + strconv.Itoa(i) + `":1`)
	}
	many.WriteString("}")
	in := event.Envelope{ID: "f", Type: event.FillEventType}
	for name, raw := range map[string]string{
		"a fifth field then unreadable bytes": five + `!!!`,
		"a hundred thousand fields":           many.String(),
	} {
		t.Run(name, func(t *testing.T) {
			mark := event.Envelope{Type: event.InputRefusedEventType, SchemaVersion: 2, CausationID: in.ID, Payload: []byte(raw)}
			_, err := event.RefusalMarkReason(in, mark)
			if err == nil || !strings.Contains(err.Error(), "states more than 4 fields") {
				t.Errorf("error %v, want one saying it states more than 4 fields", err)
			}
		})
	}
}

// A refusal mark's line stating causation_id twice, the second in another
// letter case, is refused by the durable log's reader before any mark is
// read (ADR 0027, "How it is read"; docs/manual/restart.md).
func TestALogRepeatingCausationIDInAnotherCaseIsRefused(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "adapter", "ibkr", "tests", "testdata", "engine_log_refused.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.RecoverLog(strings.NewReader(string(raw))); err != nil {
		t.Fatalf("the plain fixture: %v", err)
	}
	const once = `"causation_id":"fill:late"`
	repeated := strings.Replace(string(raw), once, once+`,"Causation_ID":"fill:late"`, 1)
	if repeated == string(raw) {
		t.Fatal("the fixture holds no refusal mark caused by fill:late")
	}
	_, err = journal.RecoverLog(strings.NewReader(repeated))
	var key *journal.RepeatedKeyError
	if !errors.As(err, &key) || key.Line != 5 || key.Path != "record.envelope.<a key>" || key.Quoted {
		t.Errorf("error %v, want the mark's line 5 refused for a repeated envelope key, not quoted", err)
	}
}

// A reason of only characters Python's str.strip removes is blank, so both
// records refuse it as the adapter does: U+001C to U+001F included, which
// Go's unicode.IsSpace does not count (docs/manual/restart.md).
func TestAReasonOfOnlySeparatorsIsBlank(t *testing.T) {
	for _, reason := range []string{"\x1c", "\x1d\x1e\x1f", " \x1f\t", "\u3000\x1c\u0085"} {
		refused := validInputRefused()
		refused.Reason = reason
		if err := refused.Validate(); err == nil || !strings.Contains(err.Error(), "reason is required") {
			t.Errorf("refusal %q: error %v, want reason is required", reason, err)
		}
		failed := validInputProcessingFailed()
		failed.Reason = reason
		if err := failed.Validate(); err == nil || !strings.Contains(err.Error(), "reason is required") {
			t.Errorf("processing failure %q: error %v, want reason is required", reason, err)
		}
	}
	refused := validInputRefused()
	refused.Reason = "\x1cbad\x1f"
	if err := refused.Validate(); err != nil {
		t.Errorf("a reason with text between separators: %v", err)
	}
}

// RefuseRewrittenText is the same check for a strategy's own payloads
// (ADR 0015, fail closed).
func TestRefuseRewrittenTextExported(t *testing.T) {
	for raw, want := range map[string]bool{`{"a":"ok"}`: true, `{"a":"\ud800"}`: false, "{\"a\":\"\xff\"}": false} {
		if got := event.RefuseRewrittenText([]byte(raw)) == nil; got != want {
			t.Errorf("%q: accepted %v, want %v", raw, got, want)
		}
	}
}
