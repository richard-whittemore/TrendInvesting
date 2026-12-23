package event_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

func validInputRefused() event.InputRefusedPayload {
	return event.InputRefusedPayload{InputID: "fill:1", InputType: event.FillEventType, Reason: "names an order never released"}
}

func TestRefusalMarkReasonRejectsRepeatedEnvelopeFields(t *testing.T) {
	in := event.Envelope{ID: "fill", Type: event.FillEventType}
	for _, fields := range []string{
		`"causation_id":"obs","causation_id":"fill"`,
		`"causation_id":"fill","causation_id":"obs"`,
		`"causation_id":"fill","id":"mark","id":"mark"`,
	} {
		raw := `{"type":"strategy.input.refused","schema_version":1,` + fields +
			`,"payload":{"input_id":"fill","input_type":"execution.fill","reason":"bad"}}`
		var mark event.Envelope
		if err := json.Unmarshal([]byte(raw), &mark); err != nil {
			t.Fatal(err)
		}
		mark.RawRefusalEnvelope = []byte(raw)
		if reason, err := event.RefusalMarkReason(in, mark); err == nil || !strings.Contains(err.Error(), "stated more than once") {
			t.Errorf("%s: got %q, %v, want a repeated field error", fields, reason, err)
		}
	}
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
