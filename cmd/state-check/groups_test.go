package main

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

func groupRefusal(t *testing.T, name string, entries []journal.Entry, want uint64, reason string) {
	t.Helper()
	for _, format := range []string{"log", "journal"} {
		t.Run(name+"/"+format, func(t *testing.T) {
			checkRefusal(t, name, format, control(t, format, entries), want, reason)
		})
	}
}

func TestGroupConclusions(t *testing.T) {
	e := recording(t, "boost")
	groupRefusal(t, "missing-final", e[:4], 3, "record 4: missing account state")
	groupRefusal(t, "missing-earlier", slices.Delete(slices.Clone(e), 2, 3), 3, "record 2: missing account state")
	groupRefusal(t, "configuration-state", []journal.Entry{e[0], e[2]}, 1, "configuration must stand alone")
	ordinary := ordinaryBeforeState(t, "boost")
	ordinary[1], ordinary[2] = ordinary[2], ordinary[1]
	groupRefusal(t, "configuration-decision", ordinary, 3, "configuration must stand alone")
	groupRefusal(t, "no-configuration", e[1:], 3, "expected configuration")
	e[2], e[4] = e[4], e[2]
	e[2].Envelope.Sequence, e[4].Envelope.Sequence = 1, 2
	groupRefusal(t, "swapped", e, 3, "record 3: input ID mismatch")
}

func setPayload(t *testing.T, e *event.Envelope, p any) {
	t.Helper()
	raw, err := json.Marshal(p)
	check(t, err)
	e.Payload, e.PayloadHash = raw, event.HashPayload(raw)
}

func TestStateLinks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*event.AccountStatePayload, *event.Envelope)
	}{
		{"input ID", func(p *event.AccountStatePayload, _ *event.Envelope) { p.InputID = "other" }},
		{"input type", func(p *event.AccountStatePayload, _ *event.Envelope) { p.InputType = event.BrokerSnapshotEventType }},
		{"input sequence", func(p *event.AccountStatePayload, _ *event.Envelope) { p.InputSequence++ }},
		{"causation", func(_ *event.AccountStatePayload, d *event.Envelope) { d.CausationID = "other" }},
		{"state ID", func(_ *event.AccountStatePayload, d *event.Envelope) { d.ID = "other" }},
		{"predecessor", func(p *event.AccountStatePayload, _ *event.Envelope) { p.PreviousStateID = new("other") }},
	} {
		e := recording(t, "momentum")
		d := &e[4].Envelope
		p, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		check(t, err)
		tc.change(&p, d)
		setPayload(t, d, p)
		groupRefusal(t, "link-"+tc.name, e, 3, "record 5: "+tc.name+" mismatch")
	}
}

// Model an ordinary refused lifecycle report and its replacement (ADR 0030 §3).
func markedGroup(t *testing.T, typ string) []journal.Entry {
	e := ordinaryBeforeState(t, "boost")
	in, mark, d := &e[1].Envelope, &e[2].Envelope, &e[3].Envelope
	in.Type = typ
	setPayload(t, in, struct{}{})
	mark.Type, mark.ID, mark.SchemaVersion = event.InputRefusedEventType, "input-refused:"+in.ID, event.InputRefusedSchemaVersion
	setPayload(t, mark, event.InputRefusedPayload{InputID: in.ID, InputType: typ, Reason: "synthetic refusal"})
	p, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	check(t, err)
	p.InputType = typ
	if !event.RefusalStopsRun(typ) {
		p.Report = &event.StateReport{Outcome: "refused", RefusalDecisionID: new(mark.ID), ClientOrderIDs: []string{}, PossibleVenueOrderIDs: []string{}}
	}
	setPayload(t, d, p)
	return e
}

func TestRefusalGroups(t *testing.T) {
	ordinary := func() []journal.Entry { return markedGroup(t, event.OrderLifecycleEventType) }
	e := ordinary()
	for _, format := range []string{"log", "journal"} {
		_, status, out, diagnostic := runFile(t, "ordinary-mark", format, control(t, format, e), 3)
		if status != 0 || out != string(e[5].Envelope.Payload)+"\n" {
			t.Fatalf("ordinary refusal stopped continuation: %s", diagnostic)
		}
	}
	groupRefusal(t, "missing-mark", slices.Delete(ordinary(), 2, 3), 3, "refusal mark mismatch")
	groupRefusal(t, "two-marks", slices.Insert(ordinary(), 3, e[2]), 3, "more than one mark")
	groupRefusal(t, "misplaced-mark", slices.Insert(ordinary(), 3, ordinaryBeforeState(t, "boost")[2]), 3, "immediately before")
	e[2].Kind = journal.KindInput
	e[2].Envelope.Sequence = 3
	groupRefusal(t, "mark-input", e[:4], 3, "refusal mark must be a decision")
	e = ordinary()
	e[2].Envelope.CausationID = "other"
	groupRefusal(t, "mark-cause", e, 3, "does not match")
	e = ordinary()
	setPayload(t, &e[2].Envelope, event.InputRefusedPayload{InputID: "other", InputType: e[1].Envelope.Type, Reason: "synthetic"})
	groupRefusal(t, "foreign-mark", e, 3, "recorded beside")
	e = ordinary()
	e[2].Envelope.SchemaVersion = event.InputProcessingFailedVersion
	setPayload(t, &e[2].Envelope, event.InputProcessingFailedPayload{InputID: e[1].Envelope.ID, InputType: e[1].Envelope.Type, Outcome: event.OutcomeProcessingFailed, Reason: "synthetic"})
	groupRefusal(t, "failed-with-state", e, 3, "state needs investigation")
	groupRefusal(t, "failed-stop", e[:3], 2, "state needs investigation")
	e = markedGroup(t, event.BrokerSnapshotEventType)
	groupRefusal(t, "stop-with-state", e, 3, "state needs investigation")
	groupRefusal(t, "stopping-mark", e[:3], 2, "state needs investigation")
}

func TestConfigurationLinks(t *testing.T) {
	e := recording(t, "boost")
	e[0].Envelope.ID = "other"
	groupRefusal(t, "foreign-start", e, 3, "record 3: start mismatch")
	e = recording(t, "boost")
	d := &e[4].Envelope
	p, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	check(t, err)
	e[3].Envelope.Type = event.TargetWeightConfigurationEventType
	p.InputType = e[3].Envelope.Type
	setPayload(t, d, p)
	groupRefusal(t, "another-configuration", e, 3, "record 4: repeated configuration")
}

func TestAmbiguousRefusalStops(t *testing.T) {
	e := markedGroup(t, event.OrderLifecycleEventType)
	setPayload(t, &e[1].Envelope, json.RawMessage(`{"a":1,"A":2}`))
	groupRefusal(t, "ambiguous-refusal", e, 3, "states a key twice")
}
