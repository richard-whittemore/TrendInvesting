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

func TestACancelledReplayStops(t *testing.T) {
	recovery := recorded(t, echo{version: testVersion}, sessionInputs(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Replay(ctx, recovery, echo{version: testVersion}, testVersion); !errors.Is(err, context.Canceled) {
		t.Fatalf("Replay = %v, want the cancellation", err)
	}
}

func TestFirstDifferenceNamesThePathAndBothValues(t *testing.T) {
	at := time.Date(2026, time.January, 5, 21, 0, 0, 0, time.UTC)
	with := func(payload string) event.Envelope {
		e := envelope(t, "d", "t", at, 1, nil)
		e.Payload, e.PayloadHash = json.RawMessage(payload), event.HashPayload([]byte(payload))
		return e
	}
	long := strings.Repeat("x", 200)
	for _, tc := range []struct{ want, got, says string }{
		{`{"a":1}`, `{"a":1}`, ""},
		{`{"a":{"b":1},"c":[1],"d":1}`, `{"a":{"b":1},"c":[1],"d":2}`, "payload.d: recorded 1, candidate 2"},
		{`{"a":{"b":1}}`, `{"a":2}`, `payload.a: recorded {"b":1}, candidate 2`},
		{`{"a":[1,2]}`, `{"a":[1,3]}`, "payload.a[1]: recorded 2, candidate 3"},
		{`{"a":[1,2]}`, `{"a":[1]}`, "payload.a: recorded 2 item(s), candidate 1"},
		{`{"a":[1]}`, `{"a":"x"}`, `payload.a: recorded [1], candidate "x"`},
		{`{"a":1}`, `{"a":1,"b":2}`, "payload.b: not recorded, candidate 2"},
		{`{"a":1,"b":2}`, `{"a":1}`, "payload.b: recorded 2, candidate has none"},
		{`{"a":"` + long + `"}`, `{"a":"y"}`, `payload.a: recorded "` + strings.Repeat("x", 159) + "…"},
		{`{"a":1}`, `not json`, `the record: recorded {`},
		{`not json`, `still not json`, "the canonical bytes differ"},
		// Two account IDs ending alike mask alike, and still differ.
		{`{"a":"DU1234567"}`, `{"a":"DU7654367"}`, `payload.a: recorded "<account …67>", candidate "<account …67>"`},
	} {
		says := FirstDifference(with(tc.want), with(tc.got))
		if !strings.HasPrefix(says, tc.says) || (tc.says == "" && says != "") {
			t.Errorf("FirstDifference(%s, %s) = %q, want it to begin %q", tc.want, tc.got, says, tc.says)
		}
	}
}

func TestDeclareMarksEachCoveredDifferenceAndTheDeclarationsUsed(t *testing.T) {
	declarations := []Declaration{
		{Reference: "docs/manual/a.md#s", Reason: "r", Strategy: "boost", RecordType: "t", Kind: KindNew},
		{Reference: "docs/adr/b.md#s", Reason: "r", Strategy: "boost", RecordType: "t", Kind: KindChanged, RecordID: "x"},
		{Reference: "docs/adr/c.md#s", Reason: "r", Strategy: "boost", RecordType: "u", Kind: KindNotRecorded},
	}
	run := Run{Differences: []Difference{
		{Kind: KindChanged, Type: "t", ID: "x"},
		{Kind: KindChanged, Type: "t", ID: "y"},
		{Kind: KindNotRecorded, Type: "u", ID: "z"},
	}}
	used := map[int]bool{}
	Declare("boost", "run-1.log", &run, declarations, used)
	if run.Differences[0].Declared != &declarations[1] || run.Differences[1].Declared != nil || run.Differences[2].Declared != nil {
		t.Fatalf("declared %+v", run.Differences)
	}
	if !used[1] || used[0] || used[2] {
		t.Fatalf("used = %v, want only the second declaration", used)
	}
	if declarations[1].File() != "docs/adr/b.md" || declarations[1].Section() != "s" {
		t.Fatalf("File() = %q, Section() = %q", declarations[1].File(), declarations[1].Section())
	}
}

func TestDeclareRepeatedDifferences(t *testing.T) {
	// Both committed Momentum 1.43.0 logs record this release on the
	// same date with different payloads (docs/manual/shadow-replay.md,
	// "Declaring an expected difference").
	diff := Difference{Kind: KindChanged, Type: event.OrderReleasedEventType,
		Session: "2025-01-31", ID: "risk-order-released:tw-7b9fecbc0909ec2bb6afb26f"}
	exact := Declaration{Strategy: "momentum", RecordType: diff.Type, Kind: diff.Kind,
		Session: diff.Session, RecordID: diff.ID}

	t.Run("one entry across two logs", func(t *testing.T) {
		declarations := []Declaration{exact}
		logs := []LogReport{
			{Name: "momentum-1.43.0-held.log", Strategy: "momentum", Account: "trad-ira"},
			{Name: "momentum-1.43.0.log", Strategy: "momentum", Account: "trad-ira"},
		}
		used := map[int]bool{}
		for i := range logs {
			logs[i].Run = Run{Sessions: []string{diff.Session}, Differences: []Difference{diff}}
			Declare(logs[i].Strategy, logs[i].Name, &logs[i].Run, declarations, used)
		}
		if logs[0].Run.Differences[0].Declared != &declarations[0] || logs[1].Run.Differences[0].Declared != nil {
			t.Error("one exact declaration must cover only the first log's difference")
		}
		var out bytes.Buffer
		pass, err := WriteReport(&out, "candidate", logs)
		if err != nil || pass || !strings.Contains(out.String(), "FAIL: 1 undeclared difference(s)") {
			t.Errorf("WriteReport = %v, %v, want one undeclared difference:\n%s", pass, err, out.String())
		}
	})

	t.Run("one entry within a log", func(t *testing.T) {
		declarations := []Declaration{exact}
		run := Run{Differences: []Difference{diff, diff}}
		Declare("momentum", "run-1.log", &run, declarations, map[int]bool{})
		if run.Differences[0].Declared != &declarations[0] || run.Differences[1].Declared != nil {
			t.Error("one exact declaration must cover only the first difference in the log")
		}
	})

	t.Run("two identical entries", func(t *testing.T) {
		declarations := []Declaration{exact, exact}
		run := Run{Differences: []Difference{diff, diff}}
		used := map[int]bool{}
		Declare("momentum", "run-1.log", &run, declarations, used)
		for i, d := range run.Differences {
			if d.Declared != &declarations[i] || !used[i] {
				t.Errorf("difference %d should use declaration %d, used = %v", i, i, used)
			}
		}
	})

	for _, tc := range []struct{ name, session, id string }{
		{"no session", "", diff.ID},
		{"no record ID", diff.Session, ""},
		{"record prefix", diff.Session, "risk-order-released:*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broad := exact
			broad.Session, broad.RecordID = tc.session, tc.id
			declarations := []Declaration{broad}
			run := Run{Differences: []Difference{diff, diff}}
			Declare("momentum", "run-1.log", &run, declarations, map[int]bool{})
			for i, d := range run.Differences {
				if d.Declared != &declarations[0] {
					t.Errorf("broad declaration missed difference %d", i)
				}
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// TestFailureAdviceMatchesTheCause checks the final verdict against
// docs/manual/shadow-replay.md, "Reading the result" and "Declaring an
// expected difference". A declaration cannot repair missing evidence.
func TestFailureAdviceMatchesTheCause(t *testing.T) {
	const (
		repair   = "Repair the defect or obtain complete, valid evidence."
		review   = "Fix unintended differences. Declare only reviewed, intentional changes."
		copyLogs = "Copy the complete running logs and re-run."
		// An account with no compared session has the manual's own remedies
		// beside copying ("Logs under a former account name").
		noSession = "For an account with no session compared: after an upgrade with no session closed yet, wait for one close; " +
			"for an account name no engine runs any more, follow \"Logs under a former account name\"."
	)
	current := LogReport{Name: "run.log", Strategy: "boost", Account: "joint", Run: Run{Sessions: []string{"2026-01-05"}}}
	unreadable := LogReport{Name: "damaged.log", Failure: "the log cannot be read"}
	missing := LogReport{Name: "missing.log", Failure: "no such file", Missing: true}
	empty := LogReport{Name: "ira.log", Strategy: "momentum", Account: "trad-ira"}
	changed := current
	changed.Run.Differences = []Difference{{Kind: KindChanged}}
	stopped := current
	stopped.Run.Stopped = "duplicate input"
	refused := current
	refused.Run.UnmatchedRefusedCloses = []string{"2026-01-06"}
	refused.Run.Differences = []Difference{{Kind: KindChanged, Declared: &Declaration{}}}
	unrecorded := current
	unrecorded.Run.Stopped = "input not recorded"
	unrecorded.Run.Differences = []Difference{{Kind: KindNotRecorded}}
	identity := current
	identity.Run.Differences = []Difference{{Kind: KindIdentity}}
	rehashed := empty
	rehashed.Undeclarable = true
	rehashed.Run.Stopped = "configuration hash mismatch"
	rehashed.Run.Differences = []Difference{{Kind: KindConfiguration}}
	unnamed := LogReport{Name: "old.log", OlderRules: true, Failure: "cannot read account"}
	olderIdentity := current
	olderIdentity.Name = "older.log"
	olderIdentity.OlderRules = true
	olderIdentity.Run.Differences = []Difference{{Kind: KindIdentity}}
	olderRefused := LogReport{Name: "older.log", Strategy: "boost", Account: "joint", OlderRules: true, IdentityRefused: true, Failure: "the candidate composed strategy_id"}

	for _, tc := range []struct {
		name   string
		logs   []LogReport
		advice string
	}{
		{"no log", nil, copyLogs},
		{"no session", []LogReport{current, empty}, copyLogs + " " + noSession},
		{"missing file beside a valid run", []LogReport{current, missing}, copyLogs},
		{"unreadable log", []LogReport{unreadable}, repair},
		{"stopped replay", []LogReport{stopped}, repair},
		{"refused close with declared difference", []LogReport{refused}, repair},
		{"older log missing account", []LogReport{current, unnamed}, repair},
		{"input not recorded", []LogReport{unrecorded}, repair},
		{"wrong strategy identity", []LogReport{identity}, repair},
		{"older log with a strategy identity difference", []LogReport{current, olderIdentity}, repair},
		{"older log whose candidate identity was refused", []LogReport{current, olderRefused}, repair},
		{"configuration hash mismatch", []LogReport{rehashed}, repair + " " + copyLogs + " " + noSession},
		{"undeclared difference", []LogReport{changed}, review},
		{"multiple causes", []LogReport{changed, unreadable, missing}, repair + " " + review + " " + copyLogs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			pass, err := WriteReport(&out, "b", tc.logs)
			text := out.String()
			lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
			last := lines[len(lines)-1]
			if err != nil || pass || strings.Count(text, "\nFAIL: ") != 1 || !strings.HasPrefix(last, "FAIL: ") {
				t.Fatalf("want a single final FAIL line, got %v, %v\n%s", pass, err, text)
			}
			want := "Do not approve installing this build. " + tc.advice + " (docs/manual/shadow-replay.md)"
			if !strings.HasSuffix(last, want) {
				t.Errorf("want advice %q, got %q", want, last)
			}
		})
	}
}

func TestTheReportStatesRefusalsStopsAndUnusedDeclarations(t *testing.T) {
	logs := []LogReport{{Name: "a.log", Strategy: "momentum", Account: "trad-ira", Mode: "paper", Torn: &journal.TornTail{Offset: 100, Length: 7},
		Run: Run{Records: 4, Inputs: 2, Decisions: 2, Sessions: []string{"2026-01-05"}, Refusals: 2}}}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "b", logs, Declaration{Reference: "docs/manual/a.md#s", Reason: "never seen", Strategy: "momentum", RecordType: "t"},
		Declaration{Reference: "docs/manual/a.md#s", Reason: "never seen", Strategy: "momentum", RecordType: "t", Log: "b.log"})
	if err != nil || !pass {
		t.Fatalf("WriteReport = %v, %v:\n%s", pass, err, out.String())
	}
	for _, want := range []string{
		"refused 2 input(s)", "left out a torn tail of 7 byte(s) at byte 100", "declared but not seen: momentum t (docs/manual/a.md#s): never seen\n",
		"declared but not seen: momentum t in b.log (docs/manual/a.md#s): never seen\n",
		"PASS: every decision of 1 session(s) in 1 log(s) matched production's exactly",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report does not state %q:\n%s", want, out.String())
		}
	}
	logs[0].Run.Stopped = "the candidate did not record input x"
	out.Reset()
	if pass, _ := WriteReport(&out, "b", logs); pass || !strings.Contains(out.String(), "stopped: the candidate did not record input x") {
		t.Fatalf("a stopped replay passed:\n%s", out.String())
	}
	if _, err := WriteReport(failingWriter{}, "b", logs); err == nil {
		t.Fatal("a report that could not be written was reported written")
	}
}
