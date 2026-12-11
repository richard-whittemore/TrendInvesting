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
	recovery := recorded(t, echo{version: "v"}, sessionInputs(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Replay(ctx, recovery, echo{version: "v"}); !errors.Is(err, context.Canceled) {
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
	Declare("boost", &run, declarations, used)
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

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestTheReportStatesRefusalsStopsAndUnusedDeclarations(t *testing.T) {
	logs := []LogReport{{Name: "a.log", Strategy: "momentum", Account: "trad-ira", Mode: "paper", Torn: &journal.TornTail{Offset: 100, Length: 7},
		Run: Run{Records: 4, Inputs: 2, Decisions: 2, Sessions: []string{"2026-01-05"}, Refusals: 2}}}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "b", logs, Declaration{Reference: "docs/manual/a.md#s", Reason: "never seen", Strategy: "momentum", RecordType: "t"})
	if err != nil || !pass {
		t.Fatalf("WriteReport = %v, %v:\n%s", pass, err, out.String())
	}
	for _, want := range []string{
		"refused 2 input(s)", "left out a torn tail of 7 byte(s) at byte 100", "declared but not seen: momentum t (docs/manual/a.md#s): never seen",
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
