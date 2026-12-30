package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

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

// renumberDecisions keeps output order valid when a fixture adds or
// removes a decision to test a different group invariant (ADR 0030 §4).
func renumberDecisions(entries []journal.Entry) []journal.Entry {
	var output uint64
	for i := range entries {
		if entries[i].Kind == journal.KindDecision {
			output++
			entries[i].Envelope.Sequence = output
		}
	}
	return entries
}

func TestGroupConclusions(t *testing.T) {
	e := recording(t, "boost")
	groupRefusal(t, "missing-final", e[:4], 3, "record 4: missing account state")
	missing := slices.Delete(slices.Clone(e), 2, 3)
	groupRefusal(t, "missing-earlier", renumberDecisions(missing), 3, "record 2: missing account state")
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

func changeState(t *testing.T, d *event.Envelope, change func(*event.AccountStatePayload)) {
	t.Helper()
	p, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	check(t, err)
	change(&p)
	setPayload(t, d, p)
	_, err = event.DecodeAccountState(d.Payload, d.SchemaVersion)
	check(t, err)
}

func TestDecisionSequence(t *testing.T) {
	e := recording(t, "boost")
	e[4].Envelope.Sequence = 1
	groupRefusal(t, "duplicate-output", e, 3, "record 5: decision sequence 1, want 2")
	e[4].Envelope.Sequence = 3
	groupRefusal(t, "skipped-output", e, 3, "record 5: decision sequence 3, want 2")
	e = ordinaryBeforeState(t, "boost")
	e[2].Envelope.Sequence, e[3].Envelope.Sequence = 2, 1
	groupRefusal(t, "reversed-outputs", e, 3, "record 3: decision sequence 2, want 1")
	e = markedGroup(t, event.OrderLifecycleEventType)
	e[2].Envelope.Sequence = 2
	groupRefusal(t, "mark-output", e, 3, "record 3: decision sequence 2, want 1")
}

func TestInputSequenceGap(t *testing.T) {
	e := recording(t, "boost")
	e[3].Envelope.Sequence = 4
	e[4].Envelope.ID = "account-state:4"
	changeState(t, &e[4].Envelope, func(p *event.AccountStatePayload) {
		p.InputSequence = 4
	})
	groupRefusal(t, "skipped-input", e, 4, "record 4: input sequence 4, want 3")
	groupRefusal(t, "later-skipped-input", e, 2, "record 4: input sequence 4, want 3")
}

func TestRunStamps(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []journal.Entry
		index   int
		reason  string
	}{
		{"input", recording(t, "boost"), 1, "record 2: "},
		{"decision", ordinaryBeforeState(t, "boost"), 2, "record 3: "},
		{"mark", markedGroup(t, event.OrderLifecycleEventType), 2, "record 3: "},
		{"later-input", recording(t, "boost"), 3, "record 4: "},
		{"later-state", recording(t, "boost"), 4, "record 5: "},
	} {
		d := &tc.entries[tc.index].Envelope
		d.ConfigurationHash = "other"
		groupRefusal(t, tc.name+"-hash", tc.entries, 2, tc.reason+"configuration hash mismatch")
		d.ConfigurationHash = tc.entries[0].Envelope.ConfigurationHash
		d.StrategyVersion += "-other"
		groupRefusal(t, tc.name+"-version", tc.entries, 2, tc.reason+"strategy version mismatch")
	}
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
		{"correlation", func(_ *event.AccountStatePayload, d *event.Envelope) { d.CorrelationID = "other" }},
		{"source", func(_ *event.AccountStatePayload, d *event.Envelope) { d.Source = "adapter" }},
		{"event time", func(_ *event.AccountStatePayload, d *event.Envelope) { d.EventTime = d.EventTime.Add(time.Hour) }},
		{"recorded at", func(_ *event.AccountStatePayload, d *event.Envelope) { d.RecordedAt = d.RecordedAt.Add(time.Hour) }},
		{"configuration hash", func(_ *event.AccountStatePayload, d *event.Envelope) { d.ConfigurationHash = "other" }},
		{"strategy version", func(_ *event.AccountStatePayload, d *event.Envelope) { d.StrategyVersion += "-other" }},
		{"account", func(p *event.AccountStatePayload, _ *event.Envelope) {
			p.AccountID, p.Standing[0].AccountID = "other", "other"
		}},
		{"strategy", func(p *event.AccountStatePayload, _ *event.Envelope) {
			p.StrategyID = event.TargetWeightStrategyBoost
			p.Strategy.Momentum, p.CashAccount, p.Releases = nil, nil, nil
			p.Strategy.Boost = &event.StateBoost{UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
		}},
		{"state ID", func(_ *event.AccountStatePayload, d *event.Envelope) { d.ID = "other" }},
		{"predecessor", func(p *event.AccountStatePayload, _ *event.Envelope) { p.PreviousStateID = new("other") }},
	} {
		e := recording(t, "momentum")
		d := &e[4].Envelope
		changeState(t, d, func(p *event.AccountStatePayload) { tc.change(p, d) })
		groupRefusal(t, "link-"+tc.name, e, 3, "record 5: "+tc.name+" mismatch")
	}
}

func TestFirstStateAccount(t *testing.T) {
	e := recording(t, "boost")
	changeState(t, &e[2].Envelope, func(p *event.AccountStatePayload) {
		p.AccountID, p.Standing[0].AccountID = "other", "other"
	})
	groupRefusal(t, "foreign-first-account", e, 3, "record 3: account mismatch")
}

func TestOpeningIdentity(t *testing.T) {
	e := recording(t, "boost")
	e[0].Envelope.Source = "adapter"
	groupRefusal(t, "configuration-source", e, 3, "record 1: configuration source mismatch")
	e = recording(t, "boost")
	setPayload(t, &e[0].Envelope, []string{"invalid"})
	groupRefusal(t, "configuration-payload", e, 3, "record 1: invalid configuration")
	e = recording(t, "boost")
	e[0].Envelope.SchemaVersion++
	groupRefusal(t, "configuration-schema", e, 3, "record 1: invalid configuration")
	e = recording(t, "boost")
	e[0].Envelope.ConfigurationHash = "other"
	groupRefusal(t, "configuration-stamp", e, 3, "record 1: configuration hash mismatch")
	e = recording(t, "boost")
	e[0].Envelope.StrategyVersion = recording(t, "momentum")[0].Envelope.StrategyVersion
	groupRefusal(t, "configuration-strategy", e, 3, "record 1: strategy version mismatch")
}

func TestOpeningMatchesHeader(t *testing.T) {
	e := recording(t, "boost")
	first := e[0].Envelope
	for _, format := range []string{"log", "journal"} {
		t.Run(format+"/hash", func(t *testing.T) {
			data := controlWithIdentity(t, format, e, "other", first.StrategyVersion)
			checkRefusal(t, "header-hash", format, data, 3, "record 1: header configuration hash mismatch")
		})
		t.Run(format+"/version", func(t *testing.T) {
			data := controlWithIdentity(t, format, e, first.ConfigurationHash, first.StrategyVersion+"-other")
			checkRefusal(t, "header-version", format, data, 3, "record 1: header strategy version mismatch")
		})
	}
}

func TestOpeningIdentityFields(t *testing.T) {
	for _, key := range []string{"account_id", "strategy_id"} {
		e := recording(t, "boost")
		in := &e[0].Envelope
		setPayload(t, in, json.RawMessage(strings.Replace(string(in.Payload), key, strings.ToUpper(key), 1)))
		groupRefusal(t, "case-"+key, e, 3, "record 1: invalid configuration identity")
		for _, tc := range []struct{ name, value string }{{"null", "null"}, {"empty", `""`}} {
			e := recording(t, "boost")
			in := &e[0].Envelope
			var fields map[string]json.RawMessage
			check(t, json.Unmarshal(in.Payload, &fields))
			fields[key] = json.RawMessage(tc.value)
			setPayload(t, in, fields)
			groupRefusal(t, tc.name+"-"+key, e, 3, "record 1: invalid configuration identity")
		}
	}
	for _, tc := range []struct{ name, account string }{
		{"padded", " synthetic-boost"},
		{"replacement", "synthetic-\uFFFD"},
	} {
		e := recording(t, "boost")
		var cfg event.TargetWeightConfigurationPayload
		check(t, event.DecodeStrict(e[0].Envelope.Payload, &cfg))
		cfg.AccountID = tc.account
		setPayload(t, &e[0].Envelope, cfg)
		hash := event.TargetWeightConfigurationHash(cfg)
		for i := range e {
			e[i].Envelope.ConfigurationHash = hash
		}
		changeState(t, &e[2].Envelope, func(p *event.AccountStatePayload) {
			p.AccountID, p.Standing[0].AccountID = tc.account, tc.account
		})
		groupRefusal(t, tc.name+"-account", e, 2, "record 1: invalid configuration identity")
	}
}

func TestInheritedCorrelation(t *testing.T) {
	e := recording(t, "boost")
	e[3].Envelope.CorrelationID = "operator-request"
	groupRefusal(t, "lost-correlation", e, 3, "record 5: correlation mismatch")
	e[4].Envelope.CorrelationID = e[3].Envelope.CorrelationID
	_, err := stateAt(e, 3)
	check(t, err)

	e = markedGroup(t, event.OrderLifecycleEventType)
	for i := 1; i <= 3; i++ {
		e[i].Envelope.CorrelationID = "venue-report"
		e[i].Envelope.RecordedAt = e[i].Envelope.EventTime.Add(time.Second)
	}
	_, err = stateAt(e, 3)
	check(t, err)
	e[2].Envelope.CorrelationID = e[1].Envelope.ID
	groupRefusal(t, "lost-mark-correlation", e, 3, "record 3: correlation mismatch")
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

func TestRefusalMarkStamp(t *testing.T) {
	for _, tc := range []struct {
		field  string
		change func(*event.Envelope)
	}{
		{"source", func(d *event.Envelope) { d.Source = "operator" }},
		{"configuration hash", func(d *event.Envelope) { d.ConfigurationHash = "other" }},
		{"strategy version", func(d *event.Envelope) { d.StrategyVersion += "-other" }},
		{"event time", func(d *event.Envelope) { d.EventTime = d.EventTime.Add(time.Second) }},
		{"recorded at", func(d *event.Envelope) { d.RecordedAt = d.RecordedAt.Add(time.Second) }},
		{"correlation", func(d *event.Envelope) { d.CorrelationID = "other" }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			e := markedGroup(t, event.OrderLifecycleEventType)
			links, err := openingLinks(e[0].Envelope)
			check(t, err)
			tc.change(&e[2].Envelope)
			want := "record 3: " + tc.field + " mismatch"
			// Check the group directly too. The run-wide checks already
			// reject a foreign hash or version (ADR 0030 §4).
			state, err := groupState(e[1:4], 2, links)
			if state != nil || err == nil || err.Error() != want {
				t.Errorf("want %q without state, got state present %t, error %v", want, state != nil, err)
			}
			groupRefusal(t, "refusal-"+tc.field, e, 3, want)
		})
	}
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
	groupRefusal(t, "missing-mark", renumberDecisions(slices.Delete(ordinary(), 2, 3)), 3, "refusal mark mismatch")
	unnamed := ordinary()
	changeState(t, &unnamed[3].Envelope, func(p *event.AccountStatePayload) {
		p.Report.Outcome, p.Report.RefusalDecisionID = "applied", nil
	})
	groupRefusal(t, "unnamed-mark", unnamed, 3, "record 4: refusal mark mismatch")
	sw := ordinaryBeforeState(t, "boost")
	sw[2] = e[2]
	setPayload(t, &sw[2].Envelope, event.InputRefusedPayload{
		InputID: sw[1].Envelope.ID, InputType: sw[1].Envelope.Type, Reason: "synthetic refusal",
	})
	groupRefusal(t, "switch-mark", sw, 3, "is not one whose refusal is recorded")
	renamed := ordinary()
	renamed[2].Envelope.ID = "other"
	changeState(t, &renamed[3].Envelope, func(p *event.AccountStatePayload) {
		p.Report.RefusalDecisionID = new(renamed[2].Envelope.ID)
	})
	groupRefusal(t, "renamed-mark", renamed, 3, "record 4: refusal mark mismatch")
	two := slices.Insert(ordinary(), 3, e[2])
	groupRefusal(t, "two-marks", renumberDecisions(two), 3, "more than one mark")
	misplaced := slices.Insert(ordinary(), 3, ordinaryBeforeState(t, "boost")[2])
	groupRefusal(t, "misplaced-mark", renumberDecisions(misplaced), 3, "immediately before")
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
	first, err := event.DecodeAccountState(e[2].Envelope.Payload, e[2].Envelope.SchemaVersion)
	check(t, err)
	changeState(t, &e[4].Envelope, func(p *event.AccountStatePayload) {
		p.PreviousStateID = nil
		p.Start, p.Book = first.Start, first.Book
	})
	groupRefusal(t, "second-start", e, 3, "record 5: start mismatch")
	// Keep just the start at input 3 after a configuration at 2, so
	// the input order and the predecessor chain are valid (ADR 0030 §1).
	late := []journal.Entry{e[0], e[3], e[4]}
	late[0].Envelope.Sequence, late[2].Envelope.Sequence = 2, 1
	groupRefusal(t, "late-configuration", late, 3, "record 1: expected configuration at sequence 1")
	e = recording(t, "boost")
	changeState(t, &e[2].Envelope, func(p *event.AccountStatePayload) {
		p.Start, p.PreviousStateID = nil, new("account-state:1")
	})
	groupRefusal(t, "missing-start", e, 3, "record 3: start mismatch")
	// An empty string is not the null predecessor of a start (ADR 0030 §2).
	first.Start, first.PreviousStateID = nil, new("")
	setPayload(t, &e[2].Envelope, first)
	groupRefusal(t, "empty-predecessor", e, 3, "previous_state_id must be nonblank")
	links, err := openingLinks(e[0].Envelope)
	check(t, err)
	if field := linkMismatch(e[1].Envelope, e[2].Envelope, &first, links, ""); field != "start" {
		t.Errorf("first state without a start: want start mismatch, got %q", field)
	}
}

func TestRepeatedConfiguration(t *testing.T) {
	e := recording(t, "boost")
	e = append(e, e[3], e[4])
	e[5].Envelope.Sequence = 4
	e[6].Envelope.Sequence, e[6].Envelope.ID = 3, "account-state:4"
	changeState(t, &e[6].Envelope, func(p *event.AccountStatePayload) {
		p.InputSequence, p.PreviousStateID = 4, new("account-state:3")
	})
	e[3] = e[0]
	e[3].Envelope.ID, e[3].Envelope.Sequence = "configuration:again", 3
	e[3].Envelope.EventTime, e[3].Envelope.RecordedAt = e[4].Envelope.EventTime, e[4].Envelope.RecordedAt
	e[4].Envelope.CausationID, e[4].Envelope.CorrelationID = e[3].Envelope.ID, e[3].Envelope.ID
	first, err := event.DecodeAccountState(e[2].Envelope.Payload, e[2].Envelope.SchemaVersion)
	check(t, err)
	changeState(t, &e[4].Envelope, func(p *event.AccountStatePayload) {
		p.InputID, p.InputType = e[3].Envelope.ID, e[3].Envelope.Type
		p.Standing = first.Standing
	})
	groupRefusal(t, "another-configuration", e, 3, "record 4: repeated configuration")
	groupRefusal(t, "after-configuration", e, 4, "record 4: repeated configuration")
	for _, format := range []string{"log", "journal"} {
		t.Run("before-configuration/"+format, func(t *testing.T) {
			_, status, out, diagnostic := runFile(t, "before-configuration", format, control(t, format, e), 2)
			if status != 0 || diagnostic != "" || out != string(e[2].Envelope.Payload)+"\n" {
				t.Fatalf("want input 2 before repeated configuration, got status %d, stderr %s", status, diagnostic)
			}
		})
	}
}

func TestAmbiguousRefusalStops(t *testing.T) {
	e := markedGroup(t, event.OrderLifecycleEventType)
	setPayload(t, &e[1].Envelope, json.RawMessage(`{"a":1,"A":2}`))
	// Check the stopping rule directly (ADR 0030 §3). Both file readers
	// reject the repeated key before grouping (ADR 0027).
	state, err := stateAt(e, 3)
	if state != nil || err == nil || err.Error() != "record 2: stopping refusal: state needs investigation" {
		t.Fatalf("want a stopping refusal without state, got state present %t, error %v", state != nil, err)
	}
	groupRefusal(t, "ambiguous-refusal", e, 3, "states a key twice")
}
