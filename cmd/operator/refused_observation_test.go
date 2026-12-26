package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// refusalMark is the engine's strategy.input.refused record of in, at
// version, recorded in in's own group.
func refusalMark(t *testing.T, in event.Envelope, version uint32) event.Envelope {
	payload := map[string]string{"input_id": in.ID, "input_type": in.Type, "reason": "synthetic refusal"}
	prefix := "input-refused:"
	if version == event.InputProcessingFailedVersion {
		payload["outcome"] = event.OutcomeProcessingFailed
		prefix = "input-processing-failed:"
	}
	return event.Envelope{ID: prefix + in.ID, Type: event.InputRefusedEventType, SchemaVersion: version,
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
			[]string{"its engine counted " + event.BrokerSnapshotEventType + " a:snapshot and then failed (record input-processing-failed:a:snapshot)"}},
		{"a mark in another group naming the snapshot", []journal.Entry{input(snapshot), input(session), decision(misplaced)},
			append([]string{"record input-refused:a:snapshot", event.SessionClosedEventType + " session:2"}, unverifiable...)},
		{"a misplaced mark with a damaged input type", []journal.Entry{input(snapshot), input(session),
			decision(withPayload(misplaced, `{"input_id":"a:snapshot","input_type":7,"reason":"synthetic refusal"}`))}, unverifiable},
		{"a misplaced mark with no input type", []journal.Entry{input(snapshot), input(session),
			decision(withPayload(misplaced, `{"input_id":"a:snapshot","reason":"synthetic refusal"}`))}, unverifiable},
		{"an unreadable mark", []journal.Entry{input(snapshot), decision(withPayload(misplaced, `{not json`))}, unverifiable},
		{"an unreadable mark beside a fill", []journal.Entry{input(fill), decision(withPayload(refusalMark(t, fill, event.InputRefusedSchemaVersion), `{not json`))}, unverifiable},
		{"a mark recorded as an input", []journal.Entry{input(session), input(misplaced)},
			append([]string{event.InputRefusedEventType + " record input-refused:a:snapshot", "recorded as an input"}, unverifiable...)},
		{"a refusal then a processing failure on one snapshot", []journal.Entry{input(snapshot), decision(refusalMark(t, snapshot, event.InputRefusedSchemaVersion)),
			decision(refusalMark(t, snapshot, event.InputProcessingFailedVersion))}, append([]string{"more than one refusal mark"}, unverifiable...)},
		{"a processing failure then a refusal on one snapshot", []journal.Entry{input(snapshot), decision(refusalMark(t, snapshot, event.InputProcessingFailedVersion)),
			decision(refusalMark(t, snapshot, event.InputRefusedSchemaVersion))}, append([]string{"more than one refusal mark"}, unverifiable...)},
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
			if c.name == "a mark recorded as an input" && strings.Contains(err.Error(), "session:2") {
				t.Errorf("refusal %q names the previous group's input for a mark recorded as an input", err)
			}
			if strings.Contains(err.Error(), "its engine counted") || strings.Contains(err.Error(), "its engine refused") {
				if strings.Contains(c.name, "on one snapshot") {
					t.Errorf("refusal %q gives a definite account of an observation whose marks disagree", err)
				}
			}
			if strings.Contains(err.Error(), "counted") && strings.Contains(err.Error(), "its engine refused") {
				t.Errorf("refusal %q says both that the engine refused and counted the input", err)
			}
		})
	}
}

// TestALogWhoseLineRepeatsAKeyIsRefused: the engine stops both starts on a
// committed record whose line repeats a key (docs/manual/restart.md, "A log
// with a complete line that repeats a key stops both starts for a person").
// refusedObservation leaves that arm to the log reader, which refuses such a
// log before decoding it, so `operator approve -log` writes no approval from
// it and says to stop for a person (fail closed, AGENTS.md).
func TestALogWhoseLineRepeatsAKeyIsRefused(t *testing.T) {
	dir := t.TempDir()
	path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
	observed := event.Envelope{ID: "a:fill", Type: event.FillEventType, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
	endedLogReleasing(t, path, event.TargetWeightStrategyBoost, nil, nil, observed)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, "{") {
		t.Fatalf("last line %q is not an object", last)
	}
	lines[len(lines)-1] = `{"repeated":1,"repeated":1,` + last[1:]
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	said, err := invoke(t, "approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
	if err == nil {
		t.Fatalf("approved from a log whose line repeats a key; printed %q", said)
	}
	for _, want := range []string{"cannot be read as a durable log", `states "repeated" twice in one object`, "stop for a person"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not contain %q", err, want)
		}
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Errorf("an approval was written (%v)", statErr)
	}
}

// TestALogOfOnlyARefusalMarkIsNotResumed: a log whose only committed record
// is a refusal mark is no start cut short: the engine stops both starts on
// it for a person, so `operator approve -log` says so, never says to resume
// it, and writes nothing (docs/manual/restart.md, "Any refusal mark that
// cannot be fully validated also stops both starts for a person"; fail
// closed, AGENTS.md).
func TestALogOfOnlyARefusalMarkIsNotResumed(t *testing.T) {
	for name, fragment := range map[string]string{"read in full": "", "behind an overlong fragment": strings.Repeat("x", 8<<20+1)} {
		t.Run(name, func(t *testing.T) { refuseALoneRefusalMark(t, fragment) })
	}
}

// refuseALoneRefusalMark writes a log whose only record is a refusal mark,
// with no configuration input, followed by fragment, and wants approve to
// stop for a person on it, never resume it and never refuse it for its
// identity first: the damaged path rules out a start cut short before the
// identity check, as the clean path does (docs/manual/restart.md, "A
// previous run of another account"; ADR 0027, note of 2026-12-25, second).
func refuseALoneRefusalMark(t *testing.T, fragment string) {
	t.Helper()
	dir := t.TempDir()
	path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	log, err := journal.CreateLog(file, journal.NewLogHeader("sha256:cfg", "boost/1.6.0+test"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot := event.Envelope{ID: "a:snapshot", Type: event.BrokerSnapshotEventType, SchemaVersion: 1}
	mark := refusalMark(t, snapshot, event.InputRefusedSchemaVersion)
	when := time.Date(2026, time.October, 16, 20, 0, 0, 0, time.UTC)
	mark.EnvelopeVersion, mark.EventTime, mark.RecordedAt, mark.Sequence, mark.Source = event.CurrentEnvelopeVersion, when, when, 1, "engine"
	mark.StrategyVersion, mark.ConfigurationHash, mark.PayloadHash = "boost/1.6.0+test", "sha256:cfg", event.HashPayload(mark.Payload)
	if err := log.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: mark}}); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(fragment); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	said, err := invoke(t, "approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
	if err == nil {
		t.Fatalf("approved from a log of only a refusal mark; printed %q", said)
	}
	if !strings.Contains(err.Error(), "Stop for a person") || strings.Contains(err.Error(), "resume") || strings.Contains(err.Error(), "refused as the previous run") {
		t.Errorf("refusal %q, want a stop for a person and no resume", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Errorf("an approval was written (%v)", statErr)
	}
}

// TestAnOverlongFragmentKeepsTheRefusedObservationStop: a final fragment
// longer than any line the writer writes is damage, but `operator approve
// -log` never lets it hide a committed refusal, whether or not it begins
// with the mark of a clean stop: the approval is refused with the same stop
// for a person, never the durable-log recovery procedure that sets the log
// aside (ADR 0027, note of 2026-12-25, second; docs/manual/restart.md, "When
// the engine refuses a broker snapshot or reconciliation"; fail closed,
// AGENTS.md).
func TestAnOverlongFragmentKeepsTheRefusedObservationStop(t *testing.T) {
	fragments := map[string]func(journal.Recovery) []byte{
		"plain bytes": func(journal.Recovery) []byte { return []byte(strings.Repeat("x", 8<<20+1)) },
		"after the stop mark": func(recovery journal.Recovery) []byte {
			mark := fmt.Sprintf(`{"stopped":{"sequence":%d,"record_hash":%q}}`, len(recovery.Entries), recovery.FinalRecordHash)
			return append([]byte(mark), make([]byte, 9<<20)...)
		},
	}
	for name, fragment := range fragments {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
			kind := event.BrokerSnapshotEventType
			observed := event.Envelope{ID: "a:" + kind, Type: kind, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
			endedLogReleasing(t, path, event.TargetWeightStrategyBoost, nil, map[string]event.Envelope{observed.ID: refusalMark(t, observed, event.InputRefusedSchemaVersion)}, observed)
			held, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			recovery, err := journal.RecoverLog(bytes.NewReader(held))
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write(fragment(recovery)); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			said, err := invoke(t, "approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
			if err == nil {
				t.Fatalf("approved past a refused %s behind an overlong fragment; printed %q", kind, said)
			}
			for _, want := range []string{"run-1.log", kind + " " + observed.ID, "Stop for a person", "keep the log and the adapter's pending input unchanged"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not contain %q", err, want)
				}
			}
			for _, advice := range []string{"cannot be read as a durable log", "quarantine/", "and start again"} {
				if strings.Contains(err.Error(), advice) {
					t.Errorf("refusal %q gives advice for another case, %q", err, advice)
				}
			}
			if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
				t.Errorf("an approval was written: %v", statErr)
			}
		})
	}
}

// TestAForeignLogBehindAnOverlongFragmentIsRefusedForItsIdentityFirst:
// another account's log whose committed refusal sits behind an overlong
// fragment is refused for its identity, never for that refusal, so another
// account's stop never answers in place of the identity refusal, and no
// approval is written (docs/manual/restart.md, "A previous run of another
// account"; fail closed, AGENTS.md).
func TestAForeignLogBehindAnOverlongFragmentIsRefusedForItsIdentityFirst(t *testing.T) {
	dir := t.TempDir()
	path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
	kind := event.BrokerSnapshotEventType
	observed := event.Envelope{ID: "a:" + kind, Type: kind, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
	endedLogReleasing(t, path, event.TargetWeightStrategyBoost, nil, map[string]event.Envelope{observed.ID: refusalMark(t, observed, event.InputRefusedSchemaVersion)}, observed)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(strings.Repeat("x", 8<<20+1)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = invoke(t, "approve", "-log", path, "-account", "other", "-by", "owner", "-out", out, "-at", at)
	if err == nil || !strings.Contains(err.Error(), "run-1.log is refused as the previous run") || strings.Contains(err.Error(), "Stop for a person") {
		t.Errorf("approve = %v, want the identity refusal of run-1.log, not its own refusal", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Errorf("an approval was written: %v", statErr)
	}
}
