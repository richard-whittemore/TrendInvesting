package shadow

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// inputOutcome leaves the surrounding closes quiet and accepted, so the
// refusal alone can decide the result (docs/manual/shadow-replay.md,
// "Reading the result").
type inputOutcome struct {
	id        string
	decisions []event.Envelope
	err       error
}

func (h inputOutcome) Apply(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
	if in.ID == h.id {
		return h.decisions, h.err
	}
	return nil, nil
}

func replayRefusal(t *testing.T, in event.Envelope, production, candidate []event.Envelope, reason string) LogReport {
	t.Helper()
	inputs := sessionInputs(t)
	inputs[1] = in
	recovery := recorded(t, inputOutcome{id: in.ID, decisions: production}, inputs)
	run, err := Replay(t.Context(), recovery, inputOutcome{in.ID, candidate, errors.New(reason)}, testVersion)
	// A candidate group holding a processing failure's mark stops the replay
	// there, whatever error the handler returned (ADR 0027, note of 2026-12-17).
	stops := slices.ContainsFunc(candidate, func(d event.Envelope) bool {
		return d.Type == event.InputRefusedEventType && d.SchemaVersion == event.InputProcessingFailedVersion
	})
	if stops {
		if err != nil || run.Stopped == "" || run.Refusals != 1 || run.Inputs != 2 || run.Decisions != len(production) ||
			!slices.Equal(run.Sessions, []string{"2026-01-05"}) || len(run.RefusedCloses) != 0 {
			t.Fatalf("want a stop after the failed input with the later close not applied, got %+v, %v", run, err)
		}
	} else if err != nil || run.Stopped != "" || run.Refusals != 1 || run.Inputs != 3 || run.Decisions != len(production) ||
		!slices.Equal(run.Sessions, []string{"2026-01-05", "2026-01-07"}) || len(run.RefusedCloses) != 0 {
		t.Fatalf("want one refusal between two accepted closes, got %+v, %v", run, err)
	}
	return LogReport{Name: "test.log", Strategy: "boost", Account: "joint", RecordedStrategy: "boost", RecordedRules: "1.0.0", Run: run}
}

func refusalReport(t *testing.T, wantPass bool, logs ...LogReport) string {
	t.Helper()
	var out bytes.Buffer
	pass, err := WriteReport(&out, "candidate", logs)
	if err != nil || pass != wantPass {
		t.Fatalf("want pass=%v, got %v, %v\n%s", wantPass, pass, err, out.String())
	}
	return out.String()
}

func markInput(t *testing.T) event.Envelope {
	t.Helper()
	return envelope(t, "mark:a", event.MarkRecordedEventType, sessionInputs(t)[1].EventTime, 2, struct{}{})
}

func fillInput(t *testing.T) event.Envelope {
	t.Helper()
	return envelope(t, "fill:a", event.FillEventType, sessionInputs(t)[1].EventTime, 2, struct{}{})
}

func refusalMark(t *testing.T, in event.Envelope, reason string) event.Envelope {
	t.Helper()
	return envelope(t, "input-refused:"+in.ID, event.InputRefusedEventType, in.EventTime, 0,
		event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason})
}

func TestARefusedInputWithNoDecisionFailsItsLog(t *testing.T) {
	log := replayRefusal(t, markInput(t), nil, nil, "stale")
	want := Difference{Session: "2026-01-06", Record: 2, Input: "mark:a", InputType: event.MarkRecordedEventType, Detail: "stale"}
	if !slices.Equal(log.Run.UnmatchedRefusedInputs, []Difference{want}) {
		t.Errorf("unmatched inputs = %+v, want %+v", log.Run.UnmatchedRefusedInputs, want)
	}
	report := refusalReport(t, false, log)
	if len(log.Run.Differences) != 0 || !strings.Contains(report, `record 2 ("market.mark.recorded" "mark:a"): "stale"`) ||
		!strings.Contains(report, "FAIL: 1 log(s) lack sufficient evidence for a candidate refusal. Do not approve installing this build. Repair the defect or obtain complete, valid evidence. (docs/manual/shadow-replay.md)") {
		t.Fatalf("want only the refusal to fail the log, with repair advice:\n%s", report)
	}
}

func TestRefusedInputListingQuotesAndMasksEachField(t *testing.T) {
	in := markInput(t)
	in.Type = "market.\x1b[31m"
	in.ID = "mark:a\nPASS: forged"
	log := replayRefusal(t, in, nil, nil, "stale\r\nDU1234567\x1b[0m")
	report := refusalReport(t, false, log)
	const want = `record 2 ("market.\x1b[31m" "mark:a\nPASS: forged"): "stale\r\n<account …67>\x1b[0m"`
	if !strings.Contains(report, want) || strings.ContainsAny(report, "\r\x1b") ||
		strings.Contains(report, "\nPASS:") || strings.Contains(report, "DU1234567") {
		t.Fatalf("want one escaped, masked refusal on a single line:\n%s", report)
	}
}

func TestARefusalThatDecidedNothingFailsWhatEverIsDeclared(t *testing.T) {
	in := markInput(t)
	for _, d := range []event.Envelope{
		envelope(t, "decision", event.TargetsDecidedEventType, in.EventTime, 0, struct{}{}),
		refusalMark(t, in, "stale"),
	} {
		t.Run(d.Type, func(t *testing.T) {
			log := replayRefusal(t, in, []event.Envelope{d}, nil, "stale")
			report := refusalReport(t, false, log)
			if !strings.Contains(report, "Declare only") || !strings.Contains(report, "Repair the defect") {
				t.Errorf("want both instructions:\n%s", report)
			}
			Declare("boost", "run-1.log", &log.Run, []Declaration{{Strategy: "boost", RecordType: d.Type, Kind: KindMissing}}, map[int]bool{})
			report = refusalReport(t, false, log)
			if !strings.Contains(report, "declared difference:") || strings.Contains(report, "Declare only") || !strings.Contains(report, "Repair the defect") {
				t.Errorf("want repair alone after declaration:\n%s", report)
			}
		})
	}
}

// The engine's recorder records no refusal without text, so the input is
// not recorded and the replay stops there (docs/manual/shadow-replay.md,
// "Reading the result"; docs/manual/engine.md, "Apply error inspection").
func TestAnInputRefusedWithAnEmptyReasonFails(t *testing.T) {
	for _, in := range []event.Envelope{markInput(t), fillInput(t)} {
		t.Run(in.Type, func(t *testing.T) {
			d := envelope(t, "decision", event.TargetsDecidedEventType, in.EventTime, 0, struct{}{})
			inputs := sessionInputs(t)
			inputs[1] = in
			recovery := recorded(t, inputOutcome{id: in.ID, decisions: []event.Envelope{d}}, inputs)
			run, err := Replay(t.Context(), recovery, inputOutcome{in.ID, []event.Envelope{d}, errors.New("")}, testVersion)
			if err != nil || run.Refusals != 0 || run.Stopped == "" || len(run.UnmatchedRefusedInputs) != 0 ||
				!slices.Equal(run.Sessions, []string{"2026-01-05"}) || len(run.Differences) != 1 ||
				run.Differences[0].Kind != KindNotRecorded || run.Differences[0].Record != 2 ||
				!strings.Contains(run.Differences[0].Detail, "refused without a reason") {
				t.Fatalf("want the input not recorded and the replay stopped there, got %+v, %v", run, err)
			}
			refusalReport(t, false, LogReport{Name: "test.log", Strategy: "boost", Account: "joint", RecordedStrategy: "boost", RecordedRules: "1.0.0", Run: run})
		})
	}
}

func TestAVenueReportRefusedWithoutItsMarkFails(t *testing.T) {
	in := fillInput(t)
	for _, inputType := range []string{event.FillEventType, event.OrderLifecycleEventType, event.OrderRetiredEventType, event.RebalanceClearedEventType} {
		t.Run(inputType, func(t *testing.T) {
			in.Type = inputType
			log := replayRefusal(t, in, nil, nil, "unknown order")
			report := refusalReport(t, false, log)
			if len(log.Run.Differences) != 0 || !strings.Contains(report, "no single readable candidate mark") {
				t.Fatalf("want a missing candidate mark and no decision differences:\n%s", report)
			}
		})
	}
}

// Use the same ID prefixes as the server log declarations
// (docs/manual/shadow-replay.md, "Declaring an expected difference").
func venueDeclarations(t *testing.T) []Declaration {
	t.Helper()
	var all []Declaration
	for _, version := range []string{"1.43.0", "1.44.0"} {
		data, err := os.ReadFile("../../cmd/engine/testdata/shadow-replay-declared/" + version + ".json")
		if err != nil {
			t.Fatal(err)
		}
		ds, err := ReadDeclarations(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, ds...)
	}
	return all
}

func TestAVenueReportRefusalEvidencedInItsRecordsIsJudgedByThem(t *testing.T) {
	in := fillInput(t)
	const reason = "unknown order"
	v1 := refusalMark(t, in, reason)
	changed := refusalMark(t, in, "other reason")
	v2 := envelope(t, "input-processing-failed:"+in.ID, event.InputRefusedEventType, in.EventTime, 0,
		event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: reason})
	v2.SchemaVersion = event.InputProcessingFailedVersion
	conflicting := v2
	conflicting.Payload = bytes.Replace(v2.Payload, []byte(`"input_id":`), []byte(`"input_id":"fill:b","input_id":`), 1)
	conflicting.PayloadHash = event.HashPayload(conflicting.Payload)
	invalid := v1
	invalid.ID, invalid.SchemaVersion = v2.ID, event.InputProcessingFailedVersion
	other := in
	other.ID = "fill:b"
	misplaced := refusalMark(t, other, reason)
	bad := refusalMark(t, in, "")
	one := func(d event.Envelope) []event.Envelope { return []event.Envelope{d} }
	both := []event.Envelope{v1, v2}
	declarations := venueDeclarations(t)
	for _, tc := range []struct {
		name                  string
		production, candidate []event.Envelope
		reason                string
		unmatched             bool
		kinds                 []string
	}{
		{"same v1", one(v1), one(v1), reason, false, nil},
		{"different reason", one(v1), one(changed), "other reason", false, []string{KindChanged}},
		{"same reason without mark", one(v1), nil, reason, true, []string{KindMissing}},
		{"different reason without mark", one(v1), nil, "other reason", true, []string{KindMissing}},
		{"new v1", nil, one(v1), reason, false, []string{KindNew}},
		{"new v2", nil, one(v2), reason, true, []string{KindNew}},
		{"conflicting v2 input IDs", nil, one(conflicting), reason, true, []string{KindNew}},
		{"v1 to v2", one(v1), one(v2), reason, true, []string{KindMissing, KindNew}},
		{"v2 to v1", one(v2), one(v1), reason, false, []string{KindMissing, KindNew}},
		{"same v2", one(v2), one(v2), reason, true, nil},
		{"lost v2", one(v2), nil, reason, true, []string{KindMissing}},
		{"damaged production", both, one(v1), reason, false, []string{KindMissing}},
		{"repeated damage", one(bad), one(bad), reason, true, nil},
		{"invalid v2", nil, one(invalid), reason, true, []string{KindNew}},
		{"another input", nil, one(misplaced), reason, true, []string{KindNew}},
		{"duplicate marks", one(v1), both, reason, true, []string{KindNew}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := replayRefusal(t, in, tc.production, tc.candidate, tc.reason)
			run := &log.Run
			if (len(run.UnmatchedRefusedInputs) == 1) != tc.unmatched {
				t.Errorf("unmatched inputs = %+v, want unmatched=%v", run.UnmatchedRefusedInputs, tc.unmatched)
			}
			Declare("boost", "run-1.log", run, declarations, map[int]bool{})
			var kinds []string
			var remaining []Declaration
			for _, d := range run.Differences {
				kinds = append(kinds, d.Kind)
				if (d.Declared != nil) != (d.Kind == KindNew) {
					t.Fatalf("server declarations should cover only new marks: %+v", d)
				}
				if d.Declared == nil {
					remaining = append(remaining, Declaration{Strategy: "boost", RecordType: d.Type, RecordID: d.ID, Kind: d.Kind})
				}
			}
			if !slices.Equal(kinds, tc.kinds) {
				t.Fatalf("differences = %+v, want %v", run.Differences, tc.kinds)
			}
			report := refusalReport(t, !tc.unmatched && len(remaining) == 0, log)
			if strings.Contains(report, "below") != tc.unmatched || strings.Contains(report, "no single readable candidate mark") != tc.unmatched ||
				strings.Contains(report, "production's log does not record") {
				t.Errorf("want unmatched=%v and only corresponding listings:\n%s", tc.unmatched, report)
			}
			Declare("boost", "run-1.log", run, remaining, map[int]bool{})
			report = refusalReport(t, !tc.unmatched, log)
			if strings.Contains(report, "undeclared difference") {
				t.Fatalf("all decision differences were declared:\n%s", report)
			}
		})
	}
}

func TestARefusalWithDifferingDecisionsKeepsEveryDifferenceAndFails(t *testing.T) {
	in := markInput(t)
	a := envelope(t, "a", event.TargetsDecidedEventType, in.EventTime, 0, struct{}{})
	b, c := a, a
	b.ID, c.ID = "b", "c"
	changed := envelope(t, "b", b.Type, in.EventTime, 0, "changed")
	wrong := a
	wrong.StrategyVersion = composedVersion
	damaged := refusalMark(t, in, "stale")
	for _, tc := range []struct {
		name                  string
		production, candidate []event.Envelope
		kinds                 []string
	}{
		{"identical records", []event.Envelope{a}, []event.Envelope{a}, nil},
		{"same damaged mark", []event.Envelope{damaged}, []event.Envelope{damaged}, nil},
		{"new", nil, []event.Envelope{a}, []string{KindNew}},
		{"changed and reordered with one missing", []event.Envelope{a, b, c}, []event.Envelope{changed, a}, []string{KindChanged, KindMissing, KindReordered}},
		{"wrong identity", []event.Envelope{a}, []event.Envelope{wrong}, []string{KindIdentity}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := replayRefusal(t, in, tc.production, tc.candidate, "stale")
			var kinds []string
			var declarations []Declaration
			for _, d := range log.Run.Differences {
				kinds = append(kinds, d.Kind)
				declarations = append(declarations, Declaration{Strategy: "boost", RecordType: d.Type, Kind: d.Kind})
			}
			if !slices.Equal(kinds, tc.kinds) {
				t.Fatalf("differences = %+v, want %v", log.Run.Differences, tc.kinds)
			}
			Declare("boost", "run-1.log", &log.Run, declarations, map[int]bool{})
			report := refusalReport(t, false, log)
			if !strings.Contains(report, `record 2 ("market.mark.recorded" "mark:a"): "stale"`) ||
				strings.Count(report, "difference: account") != len(tc.kinds) ||
				strings.Contains(report, "undeclared difference") != slices.Contains(tc.kinds, KindIdentity) {
				t.Fatalf("want the refusal and every difference, only identity undeclared:\n%s", report)
			}
		})
	}
}

func TestRefusedInputsAreListedEachAndClosesByDateOnce(t *testing.T) {
	inputs := sessionInputs(t)[:1]
	at := markInput(t).EventTime
	inputs = append(inputs, markInput(t),
		envelope(t, "mark:b", event.MarkRecordedEventType, at, 3, struct{}{}),
		envelope(t, "close:a", event.SessionClosedEventType, at, 4, struct{}{}),
		envelope(t, "close:b", event.SessionClosedEventType, at, 5, struct{}{}))
	candidate := quiet{refuse: map[string]bool{"mark:a": true, "mark:b": true, "close:a": true, "close:b": true}}
	run, err := Replay(t.Context(), recorded(t, quiet{}, inputs), candidate, testVersion)
	if err != nil || run.Refusals != 4 || len(run.UnmatchedRefusedCloses) != 2 || len(run.Differences) != 0 {
		t.Fatalf("want four refusals including two closes: %+v, %v", run, err)
	}
	log := LogReport{Name: "first.log", Strategy: "boost", Account: "joint", Run: run}
	copyLog := log
	copyLog.Name = "resumed.log"
	report := refusalReport(t, false, log, copyLog)
	for _, want := range []string{
		"the candidate refused 4 input(s)",
		`record 2 ("market.mark.recorded" "mark:a"): "refused by the candidate", ` +
			`record 3 ("market.mark.recorded" "mark:b"): "refused by the candidate"`,
		"2026-01-06",
	} {
		if strings.Count(report, want) != 2 {
			t.Errorf("want %q once per log:\n%s", want, report)
		}
	}
	if !strings.Contains(report, "FAIL: 2 log(s) lack sufficient evidence for a candidate refusal.") {
		t.Errorf("want each log counted once:\n%s", report)
	}
}

func TestARefusedInputUnderOlderRulesIsReportedOnly(t *testing.T) {
	old := replayRefusal(t, markInput(t), nil, nil, "stale")
	logs := []LogReport{old}
	ClassifyRules(logs)
	refusalReport(t, false, logs...)

	current := LogReport{Name: "current.log", Strategy: "boost", Account: "joint", RecordedStrategy: "boost", RecordedRules: "1.2.0", Run: Run{Sessions: []string{"2026-01-07"}}}
	logs = append(logs, current)
	ClassifyRules(logs)
	report := refusalReport(t, true, logs...)
	if !strings.Contains(report, "reported for investigation") || !strings.Contains(report, `record 2 ("market.mark.recorded" "mark:a"): "stale"`) || strings.Contains(report, "so this log fails") {
		t.Fatalf("want the older refusal reported only:\n%s", report)
	}
	logs[0].Run.Differences = []Difference{{Kind: KindIdentity}}
	report = refusalReport(t, false, logs...)
	if !strings.Contains(report, "FAIL: a log recorded under older rules holds a strategy identity difference") {
		t.Fatalf("want identity alone to fail the replay:\n%s", report)
	}
}
