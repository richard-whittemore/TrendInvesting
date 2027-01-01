package shadow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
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
			run, err := Replay(context.Background(), recovery, quiet{refuse: tc.refuse}, testVersion)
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
	recovery := recorded(t, echo{version: testVersion, refuse: "none"}, inputs)
	partial := partialRefusal{echo{version: testVersion}}
	run, err := Replay(context.Background(), recovery, partial, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if run.Refusals != 1 || len(run.Sessions) != 0 || strings.Join(run.UnmatchedRefusedCloses, ",") != "2026-01-05" {
		t.Fatalf("run = %+v, want one refusal, no session compared and 2026-01-05 failing its log", run)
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
	recovery := recorded(t, echo{version: testVersion}, inputs)
	// A sequence gap: the third close is refused before it is recorded.
	recovery.Entries[4].Envelope.Sequence = 9
	run, err := Replay(context.Background(), recovery, echo{version: testVersion}, testVersion)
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
	run, err := Replay(context.Background(), recorded(t, quiet{}, inputs), quiet{refuse: map[string]bool{inputs[0].ID: true}}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	if err != nil || pass || !strings.Contains(out.String(), "account joint (boost): no session compared") ||
		!strings.Contains(out.String(), "1 log(s) lack sufficient evidence for a candidate refusal") {
		t.Fatalf("WriteReport = %v, %v, want a FAIL naming no session compared:\n%s", pass, err, out.String())
	}
}

// TestACloseRefusedWithAnEmptyReasonIsNotASessionCompared: the engine's
// recorder records no refusal without text, so the close is not recorded,
// is not a session compared, and the log fails (docs/manual/shadow-replay.md,
// "Reading the result"; docs/manual/engine.md, "Apply error inspection").
func TestACloseRefusedWithAnEmptyReasonIsNotASessionCompared(t *testing.T) {
	inputs := sessionInputs(t)[:1]
	run, err := Replay(context.Background(), recorded(t, quiet{}, inputs), silentRefusal{}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if run.Refusals != 0 || len(run.Sessions) != 0 || len(run.RefusedCloses) != 0 || run.Stopped == "" ||
		len(run.Differences) != 1 || run.Differences[0].Kind != KindNotRecorded ||
		!strings.Contains(run.Differences[0].Detail, "refused without a reason") {
		t.Fatalf("run = %+v, want the close not recorded, no session compared and the replay stopped", run)
	}
	logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
	var out bytes.Buffer
	if pass, err := WriteReport(&out, "c", logs); err != nil || pass {
		t.Fatalf("WriteReport = %v, %v, want a FAIL:\n%s", pass, err, out.String())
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
	run, err := Replay(context.Background(), recorded(t, quiet{}, inputs), quiet{refuse: refuse}, testVersion)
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
	want := "the candidate refused the close of 2 session(s) production's log does not record as refused the same way, so this log fails: 2026-01-06, 2026-01-07"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("report does not name the refused closes (%q):\n%s", want, out.String())
	}
	// Each close is named once, and a close that fails its log is never
	// described as something a PASS could hold.
	if n := strings.Count(out.String(), "2026-01-06"); n != 1 || strings.Contains(out.String(), "even on a PASS") {
		t.Fatalf("report names 2026-01-06 %d time(s), or says \"even on a PASS\", want once and never:\n%s", n, out.String())
	}
}

// TestRefusedClosesCountInputsButNameEachNewYorkDateOnce: two closes
// straddling midnight UTC can share a session date (docs/manual/shadow-replay.md,
// "Reading the result").
func TestRefusedClosesCountInputsButNameEachNewYorkDateOnce(t *testing.T) {
	inputs := sessionInputs(t)
	at := inputs[1].EventTime.Add(4 * time.Hour)
	inputs[2] = envelope(t, "session:second", event.SessionClosedEventType, at, 3, map[string]any{"period_end": at})
	refuse := map[string]bool{inputs[1].ID: true, inputs[2].ID: true}
	run, err := Replay(context.Background(), recorded(t, quiet{}, inputs), quiet{refuse: refuse}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	want := "the candidate refused the close of 1 session(s) production's log does not record as refused the same way, so this log fails: 2026-01-06"
	if err != nil || pass || !strings.Contains(out.String(), "the candidate refused 2 input(s)") ||
		!strings.Contains(out.String(), want) || strings.Count(out.String(), "2026-01-06") != 1 {
		t.Fatalf("WriteReport = %v, %v, want a FAIL with two refused inputs and one refused date:\n%s", pass, err, out.String())
	}
}

// TestRefusalCountPointsToListedRefusals checks both displays
// (docs/manual/shadow-replay.md, "Reading the result").
func TestRefusalCountPointsToListedRefusals(t *testing.T) {
	const count = "  the candidate refused 1 input(s). The replay compares the records each refusal changed, and each refusal listed below is judged separately"
	for _, tc := range []struct {
		name, inputType string
	}{
		{"fill", event.FillEventType},
		{"close", event.SessionClosedEventType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := sessionInputs(t)[:2]
			inputs[1].Type = tc.inputType
			candidate := quiet{refuse: map[string]bool{inputs[1].ID: true}}
			run, err := Replay(context.Background(), recorded(t, quiet{}, inputs), candidate, testVersion)
			if err != nil {
				t.Fatal(err)
			}
			logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
			var out bytes.Buffer
			if _, err := WriteReport(&out, "c", logs); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), count+"\n") {
				t.Fatalf("want refusal line %q:\n%s", count, out.String())
			}
		})
	}
}

// TestARefusedCloseThatChangesADecisionFailsTheReplay: a refused close is
// still compared through the records it changed (docs/manual/shadow-replay.md,
// "Reading the result"), so a changed decision on it fails the replay even
// when another close was accepted.
func TestARefusedCloseThatChangesADecisionFailsTheReplay(t *testing.T) {
	inputs := sessionInputs(t)[:2]
	recovery := recorded(t, echo{version: testVersion}, inputs)
	candidate := changedRefusal{refuse: inputs[1].ID}
	run, err := Replay(context.Background(), recovery, candidate, testVersion)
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
		return echo{version: testVersion}.Apply(ctx, in)
	}
	out := echo{version: testVersion, build: func(in event.Envelope) []event.Envelope {
		raw, _ := json.Marshal(map[string]any{"input": in.ID, "weight": 0.9})
		return []event.Envelope{{
			ID: "decided:" + in.ID, Type: event.TargetsDecidedEventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: 1,
			EventTime: in.EventTime, RecordedAt: in.RecordedAt, Source: "test", StrategyVersion: testVersion,
			ConfigurationHash: "sha256:test", PayloadHash: event.HashPayload(raw), Payload: raw,
		}}
	}}
	decided, _ := out.Apply(ctx, in)
	return decided, errors.New("refused by the candidate after a changed decision")
}

// TestARefusedCloseFailsTheLogBesideAnAcceptedOne: a close the candidate
// refused was never re-decided, so the replay cannot vouch for it and its log
// fails, even when every other close matched exactly
// (docs/manual/shadow-replay.md, "Reading the result").
func TestARefusedCloseFailsTheLogBesideAnAcceptedOne(t *testing.T) {
	inputs := sessionInputs(t)[:2]
	run, err := Replay(context.Background(), recorded(t, quiet{}, inputs), quiet{refuse: map[string]bool{inputs[1].ID: true}}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(run.UnmatchedRefusedCloses, ",") != "2026-01-06" {
		t.Fatalf("unmatched refused closes = %v, want 2026-01-06", run.UnmatchedRefusedCloses)
	}
	logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	if err != nil || pass {
		t.Fatalf("WriteReport = %v, %v, want a FAIL:\n%s", pass, err, out.String())
	}
	for _, want := range []string{
		"the candidate refused the close of 1 session(s) production's log does not record as refused the same way, so this log fails: 2026-01-06",
		"1 log(s) lack sufficient evidence for a candidate refusal",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("report does not say %q:\n%s", want, out.String())
		}
	}
}

// TestARefusedCloseFailsEvenBesideAMarkWithTheSameReason: production's log
// records a refusal only for the input types event.RecordsRefusal names, and
// a session close is not one, so a refusal mark beside a close cannot be read
// as production's refusal (journal.Refusals) and the close still fails its
// log (docs/manual/shadow-replay.md, "Reading the result").
func TestARefusedCloseFailsEvenBesideAMarkWithTheSameReason(t *testing.T) {
	inputs := sessionInputs(t)[:1]
	const reason = "refused by the candidate"
	marked := markedClose{reason: reason}
	recovery := recorded(t, marked, inputs)
	run, err := Replay(context.Background(), recovery, markedClose{reason: reason, refuse: true}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Differences) != 0 || run.Refusals != 1 {
		t.Fatalf("run = %+v, want one refusal and no difference", run)
	}
	if strings.Join(run.UnmatchedRefusedCloses, ",") != "2026-01-05" {
		t.Fatalf("unmatched refused closes = %v, want 2026-01-05", run.UnmatchedRefusedCloses)
	}
}

// markedClose records a strategy.input.refused mark naming each input with
// reason, and refuses the input when refuse is set.
type markedClose struct {
	reason string
	refuse bool
}

func (m markedClose) Apply(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
	raw, _ := json.Marshal(event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: m.reason})
	out := []event.Envelope{{
		ID: "refused:" + in.ID, Type: event.InputRefusedEventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: event.InputRefusedSchemaVersion,
		EventTime: in.EventTime, RecordedAt: in.RecordedAt, Source: "test", StrategyVersion: testVersion,
		ConfigurationHash: "sha256:test", PayloadHash: event.HashPayload(raw), Payload: raw,
	}}
	if m.refuse {
		return out, errors.New(m.reason)
	}
	return out, nil
}

// TestOneLogWithARefusedCloseFailsAReplayOfSeveral: each log is judged on
// its own closes, so one log's refused close fails the replay however many
// other logs pass (docs/manual/shadow-replay.md, "Reading the result").
func TestOneLogWithARefusedCloseFailsAReplayOfSeveral(t *testing.T) {
	inputs := sessionInputs(t)
	clean, err := Replay(context.Background(), recorded(t, quiet{}, inputs[:2]), quiet{}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	refused, err := Replay(context.Background(), recorded(t, quiet{}, inputs), quiet{refuse: map[string]bool{inputs[2].ID: true}}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	logs := []LogReport{
		{Name: "a.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: clean},
		{Name: "b.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: refused},
	}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	if err != nil || pass || !strings.Contains(out.String(), "FAIL") {
		t.Fatalf("WriteReport = %v, %v, want a FAIL:\n%s", pass, err, out.String())
	}
}

// TestARefusedCloseInALogUnderOlderRulesIsReportedOnly: a log under older
// rules does not decide the result, so its refused close is named and does
// not fail a replay whose current log passes (docs/manual/shadow-replay.md,
// "Logs recorded under older rules").
func TestARefusedCloseInALogUnderOlderRulesIsReportedOnly(t *testing.T) {
	inputs := sessionInputs(t)
	current, err := Replay(context.Background(), recorded(t, quiet{}, inputs[:1]), quiet{}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	old, err := Replay(context.Background(), recorded(t, quiet{}, inputs[1:2]), quiet{refuse: map[string]bool{inputs[1].ID: true}}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	logs := []LogReport{
		{Name: "new.log", Strategy: "boost", Account: "joint", Mode: "paper", RecordedStrategy: "boost", RecordedRules: "1.2.0", Run: current},
		{Name: "old.log", Strategy: "boost", Account: "joint", Mode: "paper", RecordedStrategy: "boost", RecordedRules: "1.1.0", Run: old},
	}
	ClassifyRules(logs)
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	want := "the candidate refused the close of 1 session(s) production's log does not record as refused the same way; reported for investigation, and the refused close itself does not decide the result: 2026-01-06"
	if err != nil || !pass || !strings.Contains(out.String(), want) || strings.Contains(out.String(), "so this log fails") {
		t.Fatalf("WriteReport = %v, %v, want a PASS naming old.log's refused close as reported only (%q):\n%s", pass, err, want, out.String())
	}
}

// TestARefusedCloseFailsTheLogWhatEverIsDeclared: a declaration explains a
// difference in what the candidate decided; a refused close was not decided
// at all, so no declaration lets its log pass (docs/manual/shadow-replay.md,
// "Reading the result").
func TestARefusedCloseFailsTheLogWhatEverIsDeclared(t *testing.T) {
	run := Run{
		Records: 4, Inputs: 2, Decisions: 2,
		Sessions:               []string{"2026-01-05"},
		RefusedCloses:          []string{"2026-01-06"},
		UnmatchedRefusedCloses: []string{"2026-01-06"},
		Refusals:               1,
		Differences: []Difference{{
			Kind: KindChanged, Session: "2026-01-06", Record: 4, Type: event.TargetsDecidedEventType, ID: "decided:x",
			Declared: &Declaration{Strategy: "boost", RecordType: event.TargetsDecidedEventType, Reference: "ADR 0016", Reason: "declared"},
		}},
	}
	logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	if err != nil || pass {
		t.Fatalf("WriteReport = %v, %v, want a FAIL:\n%s", pass, err, out.String())
	}
}

// TestSameRecordedRefusal: a refused close is exempt only when production's
// log marks that very input as refused, readably, with the same non-empty
// reason (fail closed, AGENTS.md; docs/manual/shadow-replay.md, "Reading the
// result"). The marks are journal.Refusals' own, read from a log whose fill
// at position 1 carries a mark, so the position convention is the one Replay
// is given.
func TestSameRecordedRefusal(t *testing.T) {
	at := sessionInputs(t)[0]
	fill := at
	fill.ID, fill.Type = "fill:1", event.FillEventType
	const reason = "refused by production"
	mark := func(id, inputType, why string) journal.Entry {
		raw, _ := json.Marshal(event.InputRefusedPayload{InputID: id, InputType: inputType, Reason: why})
		return journal.Entry{Kind: journal.KindDecision, Envelope: event.Envelope{
			ID: "refused:" + id, Type: event.InputRefusedEventType, SchemaVersion: event.InputRefusedSchemaVersion, Payload: raw,
		}}
	}
	readable := journal.Refusals([]journal.Entry{
		{Kind: journal.KindInput, Envelope: at},
		{Kind: journal.KindInput, Envelope: fill},
		mark(fill.ID, fill.Type, reason),
	})
	damaged := journal.Refusals([]journal.Entry{
		{Kind: journal.KindInput, Envelope: fill},
		mark("another", fill.Type, reason),
	})
	if readable[1].Damaged != nil || damaged[0].Damaged == nil {
		t.Fatalf("fixture marks = %+v and %+v, want one readable at 1 and one damaged at 0", readable, damaged)
	}
	for _, tc := range []struct {
		name     string
		marks    map[int]journal.Refusal
		position int
		reason   string
		want     bool
	}{
		{"the same reason at the input's own position", readable, 1, reason, true},
		{"another position", readable, 0, reason, false},
		{"a position past the log", readable, 2, reason, false},
		{"another reason", readable, 1, "refused by the candidate", false},
		{"an empty reason", readable, 1, "", false},
		{"a damaged mark", damaged, 0, reason, false},
		{"no mark at all", map[int]journal.Refusal{}, 1, reason, false},
		{"a mark with an empty reason", map[int]journal.Refusal{1: {}}, 1, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := []journal.Entry{{Kind: journal.KindInput, Envelope: fill}, mark(fill.ID, fill.Type, reason)}
			if got := sameRecordedRefusal(tc.marks, tc.position, tc.reason, group); got != tc.want {
				t.Fatalf("sameRecordedRefusal = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestARefusedCloseProductionRefusedTheSameWayIsNamedAndDoesNotFail: a close
// production's log records as refused with the same reason is not a session
// compared and does not fail its log; the paragraph names it once for
// investigation (docs/manual/shadow-replay.md, "Reading the result").
func TestARefusedCloseProductionRefusedTheSameWayIsNamedAndDoesNotFail(t *testing.T) {
	run := Run{
		Records: 3, Inputs: 3, Refusals: 2,
		Sessions:      []string{"2026-01-05"},
		RefusedCloses: []string{"2026-01-06", "2026-01-06"},
	}
	logs := []LogReport{{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run}}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	want := "the candidate refused the close of 1 session(s) production's log records as refused the same way, not compared: 2026-01-06"
	if err != nil || !pass || !strings.Contains(out.String(), want) || strings.Count(out.String(), "2026-01-06") != 1 {
		t.Fatalf("WriteReport = %v, %v, want a PASS naming 2026-01-06 once (%q):\n%s", pass, err, want, out.String())
	}
}
