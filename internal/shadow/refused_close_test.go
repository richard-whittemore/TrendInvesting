package shadow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// quiet decides nothing for any input, as a close with nothing to do does,
// and refuses the inputs named in refuse.
type quiet struct{ refuse map[string]bool }

func (q quiet) Apply(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
	if q.refuse[in.ID] {
		return nil, errors.New("refused by the candidate")
	}
	return nil, nil
}

// TestOnlyACloseTheCandidateAcceptsIsASessionCompared: a session counts
// toward the replay's result only when the candidate recorded and accepted
// its close (docs/manual/shadow-replay.md, "Reading the result"). A refused
// close with no decision either side matches the log exactly, so it must not
// be what lets the replay pass.
func TestOnlyACloseTheCandidateAcceptsIsASessionCompared(t *testing.T) {
	inputs := sessionInputs(t)[:2]
	first, second := inputs[0].ID, inputs[1].ID
	for _, tc := range []struct {
		name   string
		inputs []event.Envelope
		refuse map[string]bool
		want   []string
	}{
		{"a lone refused close", inputs[:1], map[string]bool{first: true}, nil},
		{"a lone accepted quiet close", inputs[:1], nil, []string{"2026-01-05"}},
		{"refused then accepted", inputs, map[string]bool{first: true}, []string{"2026-01-06"}},
		{"accepted then refused", inputs, map[string]bool{second: true}, []string{"2026-01-05"}},
		{"both refused", inputs, map[string]bool{first: true, second: true}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recovery := recorded(t, quiet{}, tc.inputs)
			run, err := Replay(context.Background(), recovery, quiet{refuse: tc.refuse})
			if err != nil {
				t.Fatal(err)
			}
			if len(run.Differences) != 0 || run.Refusals != len(tc.refuse) || run.Stopped != "" {
				t.Fatalf("run = %+v, want no difference, %d refusal(s) and no stop", run, len(tc.refuse))
			}
			if strings.Join(run.Sessions, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("sessions = %v, want %v", run.Sessions, tc.want)
			}
		})
	}
}

// TestACloseRefusedAfterDecidingIsNotASessionCompared: a handler that
// returns decisions with its refusal is still a refusal, and its close is
// not a session compared (docs/manual/shadow-replay.md, "Reading the result").
func TestACloseRefusedAfterDecidingIsNotASessionCompared(t *testing.T) {
	inputs := sessionInputs(t)[:1]
	recovery := recorded(t, echo{version: "v", refuse: "none"}, inputs)
	partial := partialRefusal{echo{version: "v"}}
	run, err := Replay(context.Background(), recovery, partial)
	if err != nil {
		t.Fatal(err)
	}
	if run.Refusals != 1 || len(run.Sessions) != 0 {
		t.Fatalf("run = %+v, want one refusal and no session compared", run)
	}
}

type partialRefusal struct{ echo }

func (p partialRefusal) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	out, _ := p.echo.Apply(ctx, in)
	return out, errors.New("refused by the candidate after deciding")
}

// TestACloseNotRecordedIsNotASessionCompared: a close the candidate's engine
// refuses before recording stops the log, and its date is not counted
// (docs/manual/shadow-replay.md, "Reading the result").
func TestACloseNotRecordedIsNotASessionCompared(t *testing.T) {
	inputs := sessionInputs(t)
	recovery := recorded(t, echo{version: "v"}, inputs)
	// A sequence gap: the third close is refused before it is recorded.
	recovery.Entries[4].Envelope.Sequence = 9
	run, err := Replay(context.Background(), recovery, echo{version: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if run.Stopped == "" || strings.Join(run.Sessions, ",") != "2026-01-05,2026-01-06" {
		t.Fatalf("run = %+v, want a stop and only the two recorded closes counted", run)
	}
}

// TestALogWhoseOnlyCloseWasRefusedFailsTheReplay: end to end, a log whose
// sole close the candidate refused, with no decision on either side, holds
// no session compared, so the replay fails (docs/manual/shadow-replay.md,
// "Reading the result").
func TestALogWhoseOnlyCloseWasRefusedFailsTheReplay(t *testing.T) {
	inputs := sessionInputs(t)[:1]
	run, err := Replay(context.Background(), recorded(t, quiet{}, inputs), quiet{refuse: map[string]bool{inputs[0].ID: true}})
	if err != nil {
		t.Fatal(err)
	}
	logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	if err != nil || pass || !strings.Contains(out.String(), "account joint (boost): no session compared") {
		t.Fatalf("WriteReport = %v, %v, want a FAIL naming no session compared:\n%s", pass, err, out.String())
	}
}

// TestACloseRefusedWithAnEmptyReasonIsNotASessionCompared: a refusal is the
// handler's error, whatever its message says, and its close is not a session
// compared (docs/manual/shadow-replay.md, "Reading the result").
func TestACloseRefusedWithAnEmptyReasonIsNotASessionCompared(t *testing.T) {
	inputs := sessionInputs(t)[:1]
	run, err := Replay(context.Background(), recorded(t, quiet{}, inputs), silentRefusal{})
	if err != nil {
		t.Fatal(err)
	}
	if run.Refusals != 1 || len(run.Sessions) != 0 {
		t.Fatalf("run = %+v, want one refusal and no session compared", run)
	}
}

type silentRefusal struct{}

func (silentRefusal) Apply(context.Context, event.Envelope) ([]event.Envelope, error) {
	return nil, errors.New("")
}

// TestEachLogNamesTheClosesTheCandidateRefused: a refused close is not a
// session compared, so the log's paragraph names its date next to the
// session count (docs/manual/shadow-replay.md, "Reading the result").
func TestEachLogNamesTheClosesTheCandidateRefused(t *testing.T) {
	inputs := sessionInputs(t)
	refuse := map[string]bool{inputs[1].ID: true, inputs[2].ID: true}
	run, err := Replay(context.Background(), recorded(t, quiet{}, inputs), quiet{refuse: refuse})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(run.RefusedCloses, ",") != "2026-01-06,2026-01-07" {
		t.Fatalf("refused closes = %v, want 2026-01-06,2026-01-07", run.RefusedCloses)
	}
	logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
	var out bytes.Buffer
	if _, err := WriteReport(&out, "c", logs); err != nil {
		t.Fatal(err)
	}
	want := "the candidate refused the close of 2 session(s), not compared: 2026-01-06, 2026-01-07"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("report does not name the refused closes (%q):\n%s", want, out.String())
	}
}

// TestARefusedCloseThatChangesADecisionFailsTheReplay: a refused close is
// still compared through the records it changed (docs/manual/shadow-replay.md,
// "Reading the result"), so a changed decision on it fails the replay even
// when another close was accepted.
func TestARefusedCloseThatChangesADecisionFailsTheReplay(t *testing.T) {
	inputs := sessionInputs(t)[:2]
	recovery := recorded(t, echo{version: "v"}, inputs)
	candidate := changedRefusal{refuse: inputs[1].ID}
	run, err := Replay(context.Background(), recovery, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if run.Refusals != 1 || strings.Join(run.Sessions, ",") != "2026-01-05" {
		t.Fatalf("run = %+v, want one refusal and only 2026-01-05 compared", run)
	}
	if len(run.Differences) != 1 {
		t.Fatalf("differences = %+v, want one", run.Differences)
	}
	d := run.Differences[0]
	if d.Kind != KindChanged || d.Session != "2026-01-06" || d.ID != "decided:"+inputs[1].ID {
		t.Fatalf("difference = %+v, want a changed decided:%s on 2026-01-06", d, inputs[1].ID)
	}
	logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	if err != nil || pass {
		t.Fatalf("WriteReport = %v, %v, want a FAIL:\n%s", pass, err, out.String())
	}
}

// changedRefusal decides as echo does, except that for the input refuse it
// decides a different weight and refuses it.
type changedRefusal struct{ refuse string }

func (c changedRefusal) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	if in.ID != c.refuse {
		return echo{version: "v"}.Apply(ctx, in)
	}
	out := echo{version: "v", build: func(in event.Envelope) []event.Envelope {
		raw, _ := json.Marshal(map[string]any{"input": in.ID, "weight": 0.9})
		return []event.Envelope{{
			ID: "decided:" + in.ID, Type: event.TargetsDecidedEventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: 1,
			EventTime: in.EventTime, RecordedAt: in.RecordedAt, Source: "test", StrategyVersion: "v",
			ConfigurationHash: "sha256:test", PayloadHash: event.HashPayload(raw), Payload: raw,
		}}
	}}
	decided, _ := out.Apply(ctx, in)
	return decided, errors.New("refused by the candidate after a changed decision")
}
