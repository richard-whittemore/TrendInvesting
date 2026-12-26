package shadow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

const (
	testVersion     = "boost/1.0.0+recorded"
	composedVersion = "boost/1.2.0+candidate"
)

// envelope is a valid envelope of type eventType carrying payload.
func envelope(t *testing.T, id, eventType string, at time.Time, sequence uint64, payload any) event.Envelope {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return event.Envelope{
		ID: id, Type: eventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: 1,
		EventTime: at, RecordedAt: at, Sequence: sequence, Source: "test",
		StrategyVersion: testVersion, ConfigurationHash: "sha256:test",
		PayloadHash: event.HashPayload(raw), Payload: raw,
	}
}

// echo is a handler deciding one record per input: a "decided" record
// naming the input, at the input's time, built by build when it is set.
type echo struct {
	version string
	build   func(in event.Envelope) []event.Envelope
	refuse  string
}

func (e echo) Apply(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
	if in.ID == e.refuse {
		return nil, errors.New("refused by the candidate")
	}
	if e.build != nil {
		return e.build(in), nil
	}
	raw, _ := json.Marshal(map[string]any{"input": in.ID, "weight": 0.5})
	return []event.Envelope{{
		ID: "decided:" + in.ID, Type: event.TargetsDecidedEventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: 1,
		EventTime: in.EventTime, RecordedAt: in.RecordedAt, Source: "test", StrategyVersion: e.version,
		ConfigurationHash: "sha256:test", PayloadHash: event.HashPayload(raw), Payload: raw,
	}}, nil
}

// recorded runs handler over inputs exactly as the engine records a run
// (a Recorder behind a replay.Engine) and returns what a durable log of it
// recovers.
func recorded(t *testing.T, handler replay.Handler, inputs []event.Envelope) journal.Recovery {
	t.Helper()
	recorder := journal.NewRecorder(handler)
	engine, err := replay.New(recorder)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range inputs {
		_, _ = engine.Apply(context.Background(), in)
	}
	return journal.Recovery{Header: journal.NewLogHeader("sha256:test", testVersion), Entries: recorder.Entries()}
}

func sessionInputs(t *testing.T) []event.Envelope {
	t.Helper()
	day := time.Date(2026, time.January, 5, 21, 0, 0, 0, time.UTC)
	var out []event.Envelope
	for i := 0; i < 3; i++ {
		at := day.AddDate(0, 0, i)
		out = append(out, envelope(t, "session:"+at.Format("2006-01-02"), event.SessionClosedEventType, at, uint64(i+1), map[string]any{"period_end": at}))
	}
	return out
}

func TestAnIdenticalCandidateMatchesEveryRecord(t *testing.T) {
	recovery := recorded(t, echo{version: testVersion}, sessionInputs(t))
	candidate := echo{version: "boost/1.0.0+candidate"}
	run, err := Replay(context.Background(), recovery, candidate, candidate.version)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Differences) != 0 || run.Inputs != 3 || run.Decisions != 3 || len(run.Sessions) != 3 || run.Sessions[0] != "2026-01-05" {
		t.Fatalf("run = %+v, want three sessions matched with no difference", run)
	}
}

func TestAChangedDecisionIsNamedBySessionAndRecord(t *testing.T) {
	inputs := sessionInputs(t)
	recovery := recorded(t, echo{version: testVersion}, inputs)
	changed := echo{version: testVersion, build: func(in event.Envelope) []event.Envelope {
		out, _ := echo{version: testVersion}.Apply(context.Background(), in)
		if in.ID == inputs[1].ID {
			raw := []byte(`{"input":"` + in.ID + `","weight":0.25}`)
			out[0].Payload, out[0].PayloadHash = raw, event.HashPayload(raw)
		}
		return out
	}}
	run, err := Replay(context.Background(), recovery, changed, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Differences) != 1 {
		t.Fatalf("differences = %+v, want one", run.Differences)
	}
	d := run.Differences[0]
	if d.Kind != KindChanged || d.Session != "2026-01-06" || d.Record != 4 || d.ID != "decided:"+inputs[1].ID ||
		!strings.Contains(d.Detail, "payload.weight: recorded 0.5, candidate 0.25") {
		t.Fatalf("difference = %+v, want record 4 of session 2026-01-06 changed in payload.weight", d)
	}
}

func TestAMissingANewAndAReorderedDecisionAreEachNamed(t *testing.T) {
	inputs := sessionInputs(t)
	two := func(in event.Envelope, ids ...string) []event.Envelope {
		var out []event.Envelope
		for _, id := range ids {
			d, _ := echo{version: testVersion}.Apply(context.Background(), in)
			d[0].ID = id + ":" + in.ID
			out = append(out, d[0])
		}
		return out
	}
	recovery := recorded(t, echo{version: testVersion, build: func(in event.Envelope) []event.Envelope { return two(in, "a", "b") }}, inputs)
	for _, tc := range []struct {
		name string
		ids  []string
		kind string
	}{
		{"missing", []string{"a"}, KindMissing},
		{"new", []string{"a", "b", "c"}, KindNew},
		{"reordered", []string{"b", "a"}, KindReordered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := echo{version: testVersion, build: func(in event.Envelope) []event.Envelope {
				if in.ID == inputs[0].ID {
					return two(in, tc.ids...)
				}
				return two(in, "a", "b")
			}}
			run, err := Replay(context.Background(), recovery, candidate, testVersion)
			if err != nil {
				t.Fatal(err)
			}
			if len(run.Differences) != 1 || run.Differences[0].Kind != tc.kind || run.Differences[0].Session != "2026-01-05" {
				t.Fatalf("differences = %+v, want one %s in session 2026-01-05", run.Differences, tc.kind)
			}
		})
	}
}

func TestAnInputTheCandidateRefusesIsCountedAndItsMissingDecisionNamed(t *testing.T) {
	inputs := sessionInputs(t)
	recovery := recorded(t, echo{version: testVersion}, inputs)
	run, err := Replay(context.Background(), recovery, echo{version: testVersion, refuse: inputs[2].ID}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if run.Refusals != 1 || len(run.Differences) != 1 || run.Differences[0].Kind != KindMissing || run.Differences[0].Record != 6 ||
		!strings.Contains(run.Differences[0].Detail, "refused by the candidate") {
		t.Fatalf("run = %+v, want the refused input's recorded decision named missing with the refusal", run)
	}
}

func TestAnInputTheCandidateCannotRecordStopsTheLog(t *testing.T) {
	inputs := sessionInputs(t)
	recovery := recorded(t, echo{version: testVersion}, inputs)
	// A gap in the recorded inputs: the candidate's engine refuses it before
	// the handler sees it, so nothing after it can be compared.
	recovery.Entries = append(recovery.Entries[:2:2], recovery.Entries[4:]...)
	run, err := Replay(context.Background(), recovery, echo{version: testVersion}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if run.Stopped == "" || len(run.Differences) == 0 || run.Differences[0].Kind != KindNotRecorded {
		t.Fatalf("run = %+v, want the replay stopped at the input it could not record", run)
	}
}

func TestADecisionBeforeAnyInputIsRefused(t *testing.T) {
	recovery := recorded(t, echo{version: testVersion}, sessionInputs(t))
	recovery.Entries = recovery.Entries[1:]
	if _, err := Replay(context.Background(), recovery, echo{version: testVersion}, testVersion); err == nil {
		t.Fatal("a log whose first record is a decision replayed")
	}
	if _, err := Replay(context.Background(), journal.Recovery{}, echo{version: testVersion}, testVersion); err == nil {
		t.Fatal("a log with no record replayed")
	}
}

func TestMaskHidesEveryBrokerAccountID(t *testing.T) {
	for in, want := range map[string]string{
		"account DU1234567 differs":            "account <account …67> differs",
		"broker_U1234567_snapshot":             "broker_<account …67>_snapshot",
		"DF7654321 and U7654321":               "<account …21> and <account …21>",
		`{"account_id":"joint","x":1}`:         `{"account_id":"<account>","x":1}`,
		`"account_id": "trad-ira"`:             `"account_id": "<account>"`,
		"DUK DUOL U12 EDUCATING prefixDUSYNTH": "DUK DUOL U12 EDUCATING prefixDUSYNTH",
	} {
		if got := Mask(in); got != want {
			t.Errorf("Mask(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeclarationsAreReadStrictlyAndMatched(t *testing.T) {
	good := `{"declarations":[{"reference":"docs/adr/0026-x.md#point-3","reason":"the rounding changed","strategy":"boost","record_type":"strategy.targets.decided","kind":"changed","session":"2026-01-06","record_id":"decided:*"}]}`
	declared, err := ReadDeclarations(strings.NewReader(good))
	if err != nil {
		t.Fatal(err)
	}
	d := Difference{Kind: KindChanged, Session: "2026-01-06", Type: event.TargetsDecidedEventType, ID: "decided:session:1"}
	if !declared[0].Matches("boost", "run-1.log", d) {
		t.Fatal("the declaration does not match its difference")
	}
	for name, other := range map[string]Difference{
		"session": {Kind: KindChanged, Session: "2026-01-07", Type: d.Type, ID: d.ID},
		"type":    {Kind: KindChanged, Session: d.Session, Type: "x", ID: d.ID},
		"id":      {Kind: KindChanged, Session: d.Session, Type: d.Type, ID: "other"},
	} {
		if declared[0].Matches("boost", "run-1.log", other) {
			t.Errorf("the declaration matches a difference of another %s", name)
		}
	}
	if declared[0].Matches("momentum", "run-1.log", d) {
		t.Error("the declaration matches another strategy's difference")
	}
	for name, bad := range map[string]string{
		"unknown field":     `{"declarations":[{"reference":"docs/adr/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed","account":"DU1"}]}`,
		"no section":        `{"declarations":[{"reference":"docs/adr/a.md","reason":"r","strategy":"boost","record_type":"t","kind":"changed"}]}`,
		"not adr or manual": `{"declarations":[{"reference":"docs/research/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed"}]}`,
		"climbs out":        `{"declarations":[{"reference":"docs/adr/../../../outside.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed"}]}`,
		"dot segment":       `{"declarations":[{"reference":"docs/adr/./a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed"}]}`,
		"no reason":         `{"declarations":[{"reference":"docs/manual/a.md#s","reason":" ","strategy":"boost","record_type":"t","kind":"changed"}]}`,
		"no strategy":       `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","record_type":"t","kind":"changed"}]}`,
		"no type":           `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","kind":"changed"}]}`,
		"no kind":           `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t"}]}`,
		"bad kind":          `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"x"}]}`,
		"unrecorded kind":   `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"input not recorded"}]}`,
		"log in a folder":   `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed","log":"logs/a.log"}]}`,
		"log climbs out":    `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed","log":".."}]}`,
		"log a dot":         `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed","log":"."}]}`,
		"log backslash":     `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed","log":"logs\\a.log"}]}`,
		"log spaced":        `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed","log":" a.log"}]}`,
		"none":              `{"declarations":[]}`,
		"not json":          `declarations`,
		"trailing":          `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed"}]} {}`,
	} {
		if _, err := ReadDeclarations(strings.NewReader(bad)); err == nil {
			t.Errorf("%s: a malformed declaration file was read", name)
		}
	}
	fault := errors.New("disk fault")
	if _, err := ReadDeclarations(io.MultiReader(strings.NewReader(good), iotest.ErrReader(fault))); !errors.Is(err, fault) {
		t.Errorf("a file with a read fault after its declarations: error = %v, want the fault", err)
	}
}

// TestADeclarationNamingALogCoversOnlyThatLog: a declaration that names the
// base name of the log it covers matches a difference in that log alone,
// and one that names no log matches in any log (docs/manual/shadow-replay.md,
// "Declaring an expected difference").
func TestADeclarationNamingALogCoversOnlyThatLog(t *testing.T) {
	declared, err := ReadDeclarations(strings.NewReader(`{"declarations":[{"reference":"docs/adr/a.md#s","reason":"r","strategy":"boost",` +
		`"record_type":"t","kind":"changed","session":"2026-01-06","record_id":"x","log":"boost-1.49.0.log"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if declared[0].Log != "boost-1.49.0.log" {
		t.Fatalf("Log = %q, want the named log", declared[0].Log)
	}
	diff := Difference{Kind: KindChanged, Session: "2026-01-06", Type: "t", ID: "x"}
	if !declared[0].Matches("boost", "boost-1.49.0.log", diff) {
		t.Error("the declaration does not match its difference in the log it names")
	}
	if declared[0].Matches("boost", "boost-1.49.0-held.log", diff) {
		t.Error("the declaration matches the same record in a log it does not name")
	}
	unbound := declared[0]
	unbound.Log = ""
	if !unbound.Matches("boost", "boost-1.49.0-held.log", diff) {
		t.Error("a declaration naming no log does not match in every log")
	}

	// Across a replay, the bound declaration is used by its own log and
	// left unused by the other, whichever is replayed first.
	used := map[int]bool{}
	other := Run{Differences: []Difference{diff}}
	Declare("boost", "boost-1.49.0-held.log", &other, declared, used)
	if other.Differences[0].Declared != nil || used[0] {
		t.Fatalf("the declaration covered a log it does not name: %+v, used %v", other.Differences, used)
	}
	own := Run{Differences: []Difference{diff}}
	Declare("boost", "boost-1.49.0.log", &own, declared, used)
	if own.Differences[0].Declared != &declared[0] || !used[0] {
		t.Fatalf("the declaration did not cover its own log: %+v, used %v", own.Differences, used)
	}
}

// A declaration naming the run's log is tried before one naming none, so
// an unbound exact entry listed first cannot take the difference a later
// entry is bound to and leave another log's difference undeclared
// (docs/manual/shadow-replay.md, "Declaring an expected difference").
func TestADeclarationNamingTheLogIsTriedBeforeOneNamingNone(t *testing.T) {
	declared, err := ReadDeclarations(strings.NewReader(`{"declarations":[` +
		`{"reference":"docs/adr/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed","session":"2026-01-06","record_id":"x"},` +
		`{"reference":"docs/adr/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"changed","session":"2026-01-06","record_id":"x","log":"run-1.log"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	diff := Difference{Kind: KindChanged, Session: "2026-01-06", Type: "t", ID: "x"}
	used := map[int]bool{}
	first := Run{Differences: []Difference{diff}}
	Declare("boost", "run-1.log", &first, declared, used)
	second := Run{Differences: []Difference{diff}}
	Declare("boost", "run-2.log", &second, declared, used)
	if first.Differences[0].Declared != &declared[1] {
		t.Errorf("run-1.log's difference was not covered by the entry naming run-1.log: %+v", first.Differences[0].Declared)
	}
	if second.Differences[0].Declared != &declared[0] {
		t.Errorf("run-2.log's difference was not covered by the entry naming no log: %+v", second.Differences[0].Declared)
	}
	if !used[0] || !used[1] {
		t.Errorf("used = %v, want both entries used", used)
	}
}

// Within each group an exact entry is tried before a broad one, so a broad
// entry listed first cannot take the one difference an exact entry names
// and leave the exact entry unused (docs/manual/shadow-replay.md,
// "Declaring an expected difference").
func TestAnExactDeclarationIsTriedBeforeABroadOneWhateverTheirOrder(t *testing.T) {
	for _, log := range []string{"", "run-1.log"} {
		broad := Declaration{Reference: "docs/adr/a.md#s", Reason: "r", Strategy: "boost", RecordType: "t", Kind: KindChanged, Log: log}
		exact := broad
		exact.Session, exact.RecordID = "2026-01-06", "x"
		declared := []Declaration{broad, exact}
		run := Run{Differences: []Difference{
			{Kind: KindChanged, Session: "2026-01-06", Type: "t", ID: "x"},
			{Kind: KindChanged, Session: "2026-01-06", Type: "t", ID: "y"},
		}}
		used := map[int]bool{}
		Declare("boost", "run-1.log", &run, declared, used)
		if run.Differences[0].Declared != &declared[1] {
			t.Errorf("log %q: the difference the exact entry names was not covered by it: %+v", log, run.Differences[0].Declared)
		}
		if run.Differences[1].Declared != &declared[0] {
			t.Errorf("log %q: the other difference was not covered by the broad entry: %+v", log, run.Differences[1].Declared)
		}
		if !used[0] || !used[1] {
			t.Errorf("log %q: used = %v, want both entries used", log, used)
		}
	}
}

// Every exact entry is tried before any broad one, whether either names a
// log, so a broad entry naming the log cannot take the one difference an
// exact entry naming no log names. That exact entry covers the first
// matching difference in the order the logs are given: with run-1.log
// first it takes run-1.log's, the identical difference in run-2.log stays
// undeclared and fails the replay, and the broad entry is listed as
// declared but not seen; with run-2.log first it takes run-2.log's, and
// the broad entry naming run-1.log covers run-1.log's, so both are covered
// (docs/manual/shadow-replay.md, "Declaring an expected difference").
func TestAnExactDeclarationNamingNoLogIsTriedBeforeABroadOneNamingTheLog(t *testing.T) {
	broad := Declaration{Reference: "docs/adr/a.md#s", Reason: "r", Strategy: "boost", RecordType: "t", Kind: KindChanged, Log: "run-1.log"}
	exact := broad
	exact.Log, exact.Session, exact.RecordID = "", "2026-01-06", "x"
	declared := []Declaration{broad, exact}
	diff := Difference{Kind: KindChanged, Session: "2026-01-06", Type: "t", ID: "x"}

	t.Run("run-1.log first", func(t *testing.T) {
		used := map[int]bool{}
		first := Run{Differences: []Difference{diff}}
		Declare("boost", "run-1.log", &first, declared, used)
		second := Run{Differences: []Difference{diff}}
		Declare("boost", "run-2.log", &second, declared, used)
		if first.Differences[0].Declared != &declared[1] {
			t.Errorf("run-1.log's difference was not covered by the exact entry naming it: %+v", first.Differences[0].Declared)
		}
		if second.Differences[0].Declared != nil {
			t.Errorf("run-2.log's unexpected difference was covered: %+v", second.Differences[0].Declared)
		}
		if used[0] || !used[1] {
			t.Errorf("used = %v, want only the exact entry used", used)
		}
	})

	t.Run("run-2.log first", func(t *testing.T) {
		used := map[int]bool{}
		first := Run{Differences: []Difference{diff}}
		Declare("boost", "run-2.log", &first, declared, used)
		second := Run{Differences: []Difference{diff}}
		Declare("boost", "run-1.log", &second, declared, used)
		if first.Differences[0].Declared != &declared[1] {
			t.Errorf("run-2.log's difference was not covered by the exact entry naming no log: %+v", first.Differences[0].Declared)
		}
		if second.Differences[0].Declared != &declared[0] {
			t.Errorf("run-1.log's difference was not covered by the broad entry naming it: %+v", second.Differences[0].Declared)
		}
		if !used[0] || !used[1] {
			t.Errorf("used = %v, want both entries used", used)
		}
	})
}

func TestTheReportStatesPassOnlyWhenEveryDecisionMatched(t *testing.T) {
	declaration := Declaration{Reference: "docs/adr/0026-x.md#point-3", Reason: "the rounding changed", Strategy: "boost", RecordType: "t", Kind: KindChanged}
	logs := []LogReport{{
		Name: "run-1.log", Strategy: "boost", Account: "DU1234567", Mode: "paper",
		RecordedVersion: "boost/1+old", CandidateVersion: "boost/1+new",
		Run: Run{Records: 9, Inputs: 6, Decisions: 3, Sessions: []string{"2026-01-05", "2026-01-06"},
			Differences: []Difference{{Kind: KindChanged, Session: "2026-01-06", Record: 4, Input: "session:2", InputType: event.SessionClosedEventType, Type: "t", ID: "id-DU1234567", Detail: "payload.account_id: recorded \"DU1234567\"", Declared: &declaration}}},
	}}
	var out bytes.Buffer
	report := func(logs []LogReport) bool {
		t.Helper()
		pass, err := WriteReport(&out, "new", logs)
		if err != nil {
			t.Fatal(err)
		}
		return pass
	}
	if !report(logs) {
		t.Fatalf("a declared difference failed the replay:\n%s", out.String())
	}
	text := out.String()
	for _, want := range []string{"PASS", "1 declared", "docs/adr/0026-x.md#point-3", "the rounding changed", "session 2026-01-06", "record 4"} {
		if !strings.Contains(text, want) {
			t.Errorf("the report does not state %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "DU1234567") {
		t.Fatalf("the report prints an account ID:\n%s", text)
	}

	logs[0].Run.Differences[0].Declared = nil
	out.Reset()
	if report(logs) || !strings.Contains(out.String(), "FAIL") {
		t.Fatalf("an undeclared difference passed:\n%s", out.String())
	}
	out.Reset()
	if report([]LogReport{{Name: "a.log", Failure: "the durable log is empty"}}) || !strings.Contains(out.String(), "cannot be replayed") {
		t.Fatalf("an unreadable log passed:\n%s", out.String())
	}
	out.Reset()
	if report([]LogReport{{Name: "a.log", Strategy: "boost"}}) || !strings.Contains(out.String(), "no session") {
		t.Fatalf("a replay of no session passed:\n%s", out.String())
	}
	out.Reset()
	if report(nil) {
		t.Fatal("a replay of no log passed")
	}
}

func TestAChangeDeclarationNeverCoversAStoppedOrder(t *testing.T) {
	// A declaration states its kind, so one expecting changed orders does
	// not cover a candidate that stops planning them.
	declared, err := ReadDeclarations(strings.NewReader(`{"declarations":[{"reference":"docs/adr/a.md#s","reason":"r","strategy":"boost","record_type":"` +
		event.OrderPlannedEventType + `","kind":"changed"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	inputs := sessionInputs(t)
	planned := func(in event.Envelope) []event.Envelope {
		d, _ := echo{version: testVersion}.Apply(context.Background(), in)
		d[0].Type = event.OrderPlannedEventType
		return d
	}
	recovery := recorded(t, echo{version: testVersion, build: planned}, inputs)
	run, err := Replay(context.Background(), recovery, echo{version: testVersion, build: func(event.Envelope) []event.Envelope { return nil }}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	Declare("boost", "run-1.log", &run, declared, map[int]bool{})
	if len(run.Differences) != 3 {
		t.Fatalf("differences = %+v, want the three orders not re-decided", run.Differences)
	}
	for _, d := range run.Differences {
		if d.Kind != KindMissing || d.Declared != nil {
			t.Fatalf("difference %+v is covered by a declaration of changed orders", d)
		}
	}
}

func TestADeclaredChangeDoesNotHideAReorder(t *testing.T) {
	inputs := sessionInputs(t)
	pair := func(in event.Envelope, changeA bool, ids ...string) []event.Envelope {
		var out []event.Envelope
		for _, id := range ids {
			d, _ := echo{version: testVersion}.Apply(context.Background(), in)
			d[0].ID = id + ":" + in.ID
			if changeA && id == "a" {
				raw := []byte(`{"changed":true}`)
				d[0].Payload, d[0].PayloadHash = raw, event.HashPayload(raw)
			}
			out = append(out, d[0])
		}
		return out
	}
	recovery := recorded(t, echo{version: testVersion, build: func(in event.Envelope) []event.Envelope { return pair(in, false, "a", "b") }}, inputs)
	candidate := echo{version: testVersion, build: func(in event.Envelope) []event.Envelope {
		if in.ID == inputs[0].ID {
			return pair(in, true, "b", "a")
		}
		return pair(in, false, "a", "b")
	}}
	run, err := Replay(context.Background(), recovery, candidate, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, d := range run.Differences {
		kinds[d.Kind] = true
	}
	if len(run.Differences) != 2 || !kinds[KindChanged] || !kinds[KindReordered] {
		t.Fatalf("differences = %+v, want the change and the reorder each named", run.Differences)
	}
}

func TestSectionsAreTheHeadingsAnchorsAsGitHubWritesThem(t *testing.T) {
	doc := "# Title\n\n## Amendment (2026-10-31): owner decision — momentum IRA cash buffer\n" +
		"## The `ti` [command](x.md) runs\n## Repeated\n## Repeated\n### Under_score and CAPS ##\n" +
		"```text\n## Not a heading\n```\n    ## indented code\n#NoSpace\n"
	sections := Sections(doc)
	for _, want := range []string{
		"title", "amendment-2026-10-31-owner-decision--momentum-ira-cash-buffer", "the-ti-command-runs",
		"repeated", "repeated-1", "under_score-and-caps",
	} {
		if !sections[want] {
			t.Errorf("Sections lacks %q: %v", want, sections)
		}
	}
	for _, not := range []string{"not-a-heading", "indented-code", "nospace"} {
		if sections[not] {
			t.Errorf("Sections holds %q, which is not a heading", not)
		}
	}
}

func TestRecordingFailureStopsShadowEvenWithMatchingPrefix(t *testing.T) {
	inputs := sessionInputs(t)
	base := echo{version: testVersion}
	recovery := recorded(t, base, inputs)
	candidate := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		out, err := base.Apply(ctx, in)
		if in.Sequence == 2 {
			invalid := out[0]
			invalid.StrategyVersion = ""
			out = append(out, invalid)
		}
		return out, err
	})
	run, err := Replay(t.Context(), recovery, candidate, testVersion)
	if err != nil || run.Stopped == "" || run.Inputs != 2 || run.Refusals != 0 || len(run.Differences) != 1 || run.Differences[0].Kind != KindNotRecorded || run.Differences[0].Record != 3 {
		t.Fatalf("shadow run = %+v, err=%v", run, err)
	}
}

func TestDecisionIdentityUsesComposedRules(t *testing.T) {
	inputs := sessionInputs(t)
	recordedVersion := inputs[0].StrategyVersion
	recovery := recorded(t, echo{version: recordedVersion}, inputs)
	for _, version := range []string{
		"boost/1.2.0+other/build+stamp", "momentum/1.2.0+candidate", recordedVersion,
		"boost/1.2+candidate", "momentum/2+other", "v", "boost/1+", "../1+x", "boost/1/2+x",
	} {
		t.Run(version, func(t *testing.T) {
			candidate := echo{build: func(in event.Envelope) []event.Envelope {
				if in.StrategyVersion != recordedVersion {
					t.Fatalf("input version changed to %q", in.StrategyVersion)
				}
				out, _ := echo{version: version}.Apply(t.Context(), in)
				return out
			}}
			run, err := Replay(t.Context(), recovery, candidate, composedVersion)
			if err != nil || run.Inputs != 3 || run.Decisions != 3 || run.Stopped != "" {
				t.Fatalf("run = %+v, err = %v", run, err)
			}
			if version == "boost/1.2.0+other/build+stamp" {
				if len(run.Differences) != 0 {
					t.Fatalf("build or rules transition alone differed: %+v", run.Differences)
				}
				return
			}
			if len(run.Differences) != len(inputs) {
				t.Fatalf("want one identity difference per decision, got %+v", run.Differences)
			}
			id, rules, _, parseErr := event.DecomposeStrategyVersion(version)
			actual := "candidate emitted " + id + "/" + rules
			if parseErr != nil {
				actual = parseErr.Error()
			}
			for i, d := range run.Differences {
				in := inputs[i]
				if d.Kind != KindIdentity || d.Record != 2*i+2 || d.Session != SessionOf(in.EventTime) ||
					d.Input != in.ID || d.InputType != in.Type || d.ID != "decided:"+in.ID || d.Type != event.TargetsDecidedEventType ||
					!strings.Contains(d.Detail, "boost/1.2.0") || !strings.Contains(d.Detail, actual) {
					t.Errorf("wrong identity finding: %+v", d)
				}
			}
		})
	}
}

func TestIdentityIsIndependentOfOtherDecisionDifferences(t *testing.T) {
	inputs := sessionInputs(t)[:1]
	type finding struct {
		kind, id string
		record   int
	}
	for _, tc := range []struct {
		name, recordedIDs, candidateIDs string
		badIndex                        int
		want                            []finding
	}{
		{"later", "ab", "ab", 1, []finding{{KindIdentity, "b", 3}}},
		{"both", "ab", "ab", -1, []finding{{KindIdentity, "a", 2}, {KindIdentity, "b", 3}}},
		{"missing", "ab", "b", 0, []finding{{KindMissing, "a", 2}, {KindIdentity, "b", 3}}},
		{"extra", "", "c", 0, []finding{{KindNew, "c", 1}, {KindIdentity, "c", 1}}},
		{"duplicate", "a", "aa", 1, []finding{{KindNew, "a", 2}, {KindIdentity, "a", 2}}},
		{"replacement", "a", "c", 0, []finding{{KindMissing, "a", 2}, {KindNew, "c", 2}, {KindIdentity, "c", 2}}},
		{"reorder", "ab", "ba", 0, []finding{{KindReordered, "a", 2}, {KindIdentity, "b", 3}}},
		{"changed", "a", "a", 0, []finding{{KindChanged, "a", 2}, {KindIdentity, "a", 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decisions := func(ids string, candidate bool) echo {
				return echo{build: func(in event.Envelope) []event.Envelope {
					var out []event.Envelope
					for i, id := range ids {
						e := envelope(t, string(id), event.TargetsDecidedEventType, in.EventTime, 0, map[string]bool{"changed": candidate && tc.name == "changed"})
						if candidate {
							e.StrategyVersion = composedVersion
							if tc.badIndex == -1 || tc.badIndex == i {
								e.StrategyVersion = "v"
							}
						}
						out = append(out, e)
					}
					return out
				}}
			}
			recovery := recorded(t, decisions(tc.recordedIDs, false), inputs)
			run, err := Replay(t.Context(), recovery, decisions(tc.candidateIDs, true), composedVersion)
			if err != nil || run.Decisions != len(tc.recordedIDs) || len(run.Differences) != len(tc.want) {
				t.Fatalf("want %v, got %+v, err = %v", tc.want, run, err)
			}
			var declarations []Declaration
			for _, want := range tc.want {
				declarations = append(declarations, Declaration{Strategy: "boost", Kind: want.kind, RecordType: event.TargetsDecidedEventType, Session: "2026-01-05", RecordID: want.id})
			}
			used := map[int]bool{}
			Declare("boost", "run-1.log", &run, declarations, used)
			got := map[finding]bool{}
			for _, d := range run.Differences {
				got[finding{d.Kind, d.ID, d.Record}] = d.Declared != nil
			}
			for i, want := range tc.want {
				shouldDeclare := want.kind != KindIdentity
				if declared, ok := got[want]; !ok || declared != shouldDeclare || used[i] != shouldDeclare {
					t.Errorf("want %v declared=%v, got %+v, used %v", want, shouldDeclare, run.Differences, used)
				}
			}
		})
	}
}

func TestIdentityCannotBeDeclared(t *testing.T) {
	raw := `{"declarations":[{"reference":"docs/manual/a.md#s","reason":"r","strategy":"boost","record_type":"t","kind":"strategy identity"}]}`
	if _, err := ReadDeclarations(strings.NewReader(raw)); err == nil {
		t.Error("accepted a strategy identity declaration")
	}
	diff := Difference{Kind: KindIdentity, Type: "t", ID: "decision", Session: "2026-01-05"}
	for _, id := range []string{"decision", "dec*", ""} {
		d := Declaration{Kind: diff.Kind, RecordType: diff.Type, Strategy: "boost", Session: diff.Session, RecordID: id}
		if d.Matches("boost", "run-1.log", diff) {
			t.Errorf("matched an identity difference with %+v", d)
		}
	}
}

func TestRefusalDoesNotHideDecisionIdentity(t *testing.T) {
	inputs := sessionInputs(t)[:1]
	recovery := recorded(t, echo{version: inputs[0].StrategyVersion}, inputs)
	run, err := Replay(t.Context(), recovery, partialRefusal{echo{version: "DU1234567/1+build"}}, composedVersion)
	if err != nil || run.Refusals != 1 || len(run.UnmatchedRefusedCloses) != 1 || len(run.Sessions) != 0 ||
		len(run.Differences) != 1 || run.Differences[0].Kind != KindIdentity {
		t.Fatalf("run = %+v, err = %v", run, err)
	}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "build", []LogReport{{Strategy: "boost", Account: "joint", Run: run}})
	if err != nil || pass || !strings.Contains(out.String(), "1 undeclared difference") || strings.Contains(out.String(), "DU1234567") || strings.Contains(out.String(), "Declare only") {
		t.Fatalf("report = %s, err = %v", out.String(), err)
	}
}

// The configuration and decision checks use the same validated strategy
// and rules, excluding the build (ADR 0016).
func TestCheckComposedVersionReturnsIdentity(t *testing.T) {
	id, rules, err := CheckComposedVersion(composedVersion + "/other+stamp")
	if err != nil || id != "boost" || rules != "1.2.0" {
		t.Fatalf("got strategy %q, rules %q, err %v", id, rules, err)
	}
	for _, version := range []string{"garbage", "boost/1.x+candidate"} {
		id, rules, err := CheckComposedVersion(version)
		if !errors.Is(err, ErrComposedIdentity) || id != "" || rules != "" {
			t.Errorf("want no identity for %q, got %q, %q, %v", version, id, rules, err)
		}
	}
}

func TestReplayRefusesNonNumericComposedRules(t *testing.T) {
	recovery := recorded(t, echo{version: testVersion}, sessionInputs(t))
	candidate := echo{version: "boost/1.x+candidate"}
	applied := false
	handler := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		applied = true
		return candidate.Apply(ctx, in)
	})
	run, err := Replay(t.Context(), recovery, handler, candidate.version)
	if applied || err == nil || !strings.Contains(err.Error(), "1.x") {
		t.Fatalf("want refusal before replay, applied = %v, run = %+v, err = %v", applied, run, err)
	}
}

func TestReplayRefusesUnreadableCompositionWithoutDecisions(t *testing.T) {
	recovery := recorded(t, quiet{}, sessionInputs(t))
	for _, version := range []string{"", "v", "boost/1+"} {
		if _, err := Replay(t.Context(), recovery, quiet{}, version); err == nil {
			t.Errorf("accepted unreadable composed version %q", version)
		}
	}
}
