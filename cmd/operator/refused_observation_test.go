package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// refusalMark is the engine's strategy.input.refused record of in, at
// version, recorded in in's own group.
func refusalMark(t *testing.T, in event.Envelope, version uint32) event.Envelope {
	payload := map[string]string{"input_id": in.ID, "input_type": in.Type, "reason": "synthetic refusal"}
	if version == event.InputProcessingFailedVersion {
		payload["outcome"] = event.OutcomeProcessingFailed
	}
	return event.Envelope{ID: "input-refused:" + in.ID, Type: event.InputRefusedEventType, SchemaVersion: version,
		CausationID: in.ID, Payload: encoded(t, payload)}
}

// TestAFreshRunIsNotApprovedPastARefusedObservation: a refused broker
// snapshot or reconciliation stops its run for a person, and the log cannot
// say what the refused reading showed (docs/manual/restart.md, "When the
// engine refuses a broker snapshot or reconciliation"). So `operator approve
// -log` writes no fresh run's approval from that log, for Boost or an IRA,
// with or without a stated book, and no route on from that log is built yet:
// the refusal says to stop for a person and keep the log and the adapter's
// pending input unchanged, never to approve a first run. It names the log and
// the refused observation, and leaves nothing written (fail closed,
// AGENTS.md).
func TestAFreshRunIsNotApprovedPastARefusedObservation(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		for _, kind := range []string{event.BrokerSnapshotEventType, event.ReconciliationEventType} {
			for _, version := range []uint32{event.InputRefusedSchemaVersion, event.InputProcessingFailedVersion} {
				for _, book := range []bool{false, true} {
					name := strategy + "/" + kind
					if version == event.InputProcessingFailedVersion {
						name += "/processing-failed"
					}
					if book {
						name += "/stated-book"
					}
					t.Run(name, func(t *testing.T) {
						dir := t.TempDir()
						path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
						observed := event.Envelope{ID: "a:" + kind, Type: kind, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
						endedLogReleasing(t, path, strategy, nil, map[string]event.Envelope{observed.ID: refusalMark(t, observed, version)}, observed)
						args := []string{"approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at}
						if book {
							args = append(args, "-positions", "", "-cash", "100", "-currency", "USD")
						}
						said, err := invoke(t, args...)
						if err == nil {
							t.Fatalf("approved past a refused %s; printed %q", kind, said)
						}
						for _, want := range []string{"run-1.log", kind + " " + observed.ID, "Stop for a person", "keep the log and the adapter's pending input unchanged", "no built route on from this log yet",
							`docs/manual/restart.md, "When the engine refuses a broker snapshot or reconciliation"`} {
							if !strings.Contains(err.Error(), want) {
								t.Errorf("refusal %q does not contain %q", err, want)
							}
						}
						if strings.Contains(err.Error(), "quarantine") {
							t.Errorf("refusal %q names the quarantine procedure", err)
						}
						for _, never := range []string{"first-run", "first run"} {
							if strings.Contains(err.Error(), never) {
								t.Errorf("refusal %q suggests a first run (%q)", err, never)
							}
						}
						left, readErr := os.ReadDir(dir)
						if readErr != nil {
							t.Fatal(readErr)
						}
						if said != "" || len(left) != 1 {
							t.Errorf("printed %q and left %v, want nothing printed and only the log", said, left)
						}
					})
				}
			}
		}
	}
}

// TestAnyUnverifiableMarkRefusesTheApproval: `operator approve -log` applies
// the engine's own rule to every strategy.input.refused record before it
// writes a fresh run's approval: one that cannot be fully validated against
// its own group's input stops both starts for a person, wherever it stands
// and whatever it names, and so does a valid mark of a broker snapshot or
// reconciliation (docs/manual/restart.md, "Any refusal mark that cannot be
// fully validated also stops both starts for a person"; fail closed,
// AGENTS.md). A valid mark of a refused fill stops neither start, so it
// lets the approval through, as the engine does. The refusal says which of
// the three it found: a refusal, a processing failure, or a mark it cannot
// verify.
func TestAnyUnverifiableMarkRefusesTheApproval(t *testing.T) {
	snapshot := event.Envelope{ID: "a:snapshot", Type: event.BrokerSnapshotEventType, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
	fill := event.Envelope{ID: "a:fill", Type: event.FillEventType, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
	session := event.Envelope{ID: "session:2", Type: event.SessionClosedEventType, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
	input := func(e event.Envelope) journal.Entry { return journal.Entry{Kind: journal.KindInput, Envelope: e} }
	decision := func(e event.Envelope) journal.Entry { return journal.Entry{Kind: journal.KindDecision, Envelope: e} }
	withPayload := func(mark event.Envelope, raw string) event.Envelope {
		mark.Payload = json.RawMessage(raw)
		return mark
	}
	withCausation := func(mark event.Envelope, id string) event.Envelope {
		mark.CausationID = id
		return mark
	}
	misplaced := refusalMark(t, snapshot, event.InputRefusedSchemaVersion)
	unverifiable := []string{"cannot be verified against its own group's input", "whether the engine refused that input or counted it is unknown"}
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		want    []string // nil: the approval goes on
	}{
		{"a refused snapshot", []journal.Entry{input(snapshot), decision(refusalMark(t, snapshot, event.InputRefusedSchemaVersion))},
			[]string{"its engine refused " + event.BrokerSnapshotEventType + " a:snapshot (record input-refused:a:snapshot)"}},
		{"a snapshot counted and then failed", []journal.Entry{input(snapshot), decision(withPayload(refusalMark(t, snapshot, event.InputProcessingFailedVersion),
			`{"input_id":"a:snapshot","input_type":"account.broker.snapshot","outcome":"processing_failed","reason":"synthetic failure"}`))},
			[]string{"its engine counted " + event.BrokerSnapshotEventType + " a:snapshot and then failed (record input-refused:a:snapshot)"}},
		{"a mark in another group naming the snapshot", []journal.Entry{input(snapshot), input(session), decision(misplaced)},
			append([]string{"record input-refused:a:snapshot", event.SessionClosedEventType + " session:2"}, unverifiable...)},
		{"a misplaced mark with a damaged input type", []journal.Entry{input(snapshot), input(session),
			decision(withPayload(misplaced, `{"input_id":"a:snapshot","input_type":7,"reason":"synthetic refusal"}`))}, unverifiable},
		{"a misplaced mark with no input type", []journal.Entry{input(snapshot), input(session),
			decision(withPayload(misplaced, `{"input_id":"a:snapshot","reason":"synthetic refusal"}`))}, unverifiable},
		{"an unreadable mark", []journal.Entry{input(snapshot), decision(withPayload(misplaced, `{not json`))}, unverifiable},
		{"an unreadable mark beside a fill", []journal.Entry{input(fill), decision(withPayload(refusalMark(t, fill, event.InputRefusedSchemaVersion), `{not json`))}, unverifiable},
		{"a mark recorded as an input", []journal.Entry{input(session), input(misplaced)}, unverifiable},
		{"a mark whose causation names another input", []journal.Entry{input(snapshot), decision(withCausation(misplaced, "session:2"))}, unverifiable},
		{"a refused fill's valid mark", []journal.Entry{input(fill), decision(refusalMark(t, fill, event.InputRefusedSchemaVersion))}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := refusedObservation("run-1.log", c.entries)
			if c.want == nil {
				if err != nil {
					t.Fatalf("refusedObservation() = %v, want the approval to go on", err)
				}
				return
			}
			if err == nil {
				t.Fatal("refusedObservation() = nil, want the approval refused")
			}
			for _, want := range append(c.want, "no approval is written from run-1.log", "Stop for a person", "keep the log and the adapter's pending input unchanged", "no built route on from this log yet",
				`docs/manual/restart.md, "When the engine refuses a broker snapshot or reconciliation"`) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not contain %q", err, want)
				}
			}
			for _, never := range []string{"first-run", "first run", "quarantine"} {
				if strings.Contains(err.Error(), never) {
					t.Errorf("refusal %q names %q", err, never)
				}
			}
			if strings.Contains(err.Error(), "counted") && strings.Contains(err.Error(), "its engine refused") {
				t.Errorf("refusal %q says both that the engine refused and counted the input", err)
			}
		})
	}
}
