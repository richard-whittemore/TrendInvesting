package event_test

import (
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
