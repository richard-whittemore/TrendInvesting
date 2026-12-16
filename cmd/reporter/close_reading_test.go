package main

import (
	"bytes"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// iraReadings is a Traditional IRA run's journal at path, after its
// configuration: each call of the returned function adds one ordinary
// session's batch, its reading after the close failed with why unless empty.
func iraReadings(t *testing.T, path string) func(id string, end time.Time, why string) {
	t.Helper()
	add := iraBatches(t, path)
	return func(id string, end time.Time, why string) {
		t.Helper()
		add(id, end, why, true)
	}
}

// iraBatches is iraReadings for batches that may stop: one not finished
// holds its two snapshots alone, with no mark and no close after them.
func iraBatches(t *testing.T, path string) func(id string, end time.Time, why string, finished bool) {
	t.Helper()
	entries := iraEntries(t, "trad-ira")[:1]
	latest := t0
	return func(id string, end time.Time, why string, finished bool) {
		t.Helper()
		readAt := end.Add(12 * time.Hour)
		asOf := end
		if why != "" {
			asOf = readAt
		}
		settled := 4000.0
		add := func(typ string, version uint32, id string, at time.Time, p any) {
			if at.After(latest) {
				latest = at
			}
			entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, uint64(len(entries)+1), typ, version, id, at, p)})
		}
		add(event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, id+":account.snapshot", asOf, event.AccountCashSnapshotPayload{
			AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: "trad-ira", AsOf: asOf, Currency: "USD", NetLiquidation: 4000},
			TotalCash:                       4000, SettledCash: &settled})
		add(event.BrokerSnapshotEventType, event.BrokerSnapshotReadAtVersion, id, asOf, event.BrokerSnapshotPayload{
			AccountID: "trad-ira", AsOf: asOf, ReadAt: readAt, AsOfClose: why == "", NotAsOfClose: why, NetLiquidation: 4000, ReadNetLiquidation: 4000,
			Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}})
		if finished {
			add(event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, id+":mark", end, event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: end, Price: 100, Source: "test"})
			add(event.SessionClosedEventType, event.SessionClosedSchemaVersion, id+":close", end, event.SessionClosedPayload{PeriodEnd: end, InstrumentIDs: []string{"SPY"}})
		}
		var buf bytes.Buffer
		if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), latest), entries); err != nil {
			t.Fatal(err)
		}
		writeFileT(t, path, buf.String())
	}
}

// TestAFailedReadingPagesTheIRAOnceAcrossFiringsAndRuns: one page for a run
// of failed readings however often the log is read; a channel that begins
// later is told while it lasts and not after a reading stands for the close.
// A fresh run writes a new log, whose first failed reading pages again (ADR
// 0019, "Alerting"; docs/manual/market-data.md, "When a failed reading pages
// you").
func TestAFailedReadingPagesTheIRAOnceAcrossFiringsAndRuns(t *testing.T) {
	withBaseline(t)
	const why = "IBKR's executions could not be read in full"
	dir := t.TempDir()
	day := func(n int) time.Time { return t0.Add(time.Duration(n) * 24 * time.Hour) }
	now := day(0).Add(13 * time.Hour)
	r := &relay{sent: map[string][]string{}}
	fire := func(path, state string) (pages []string) {
		t.Helper()
		before := len(r.to("ntfy.test"))
		args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, state), "-channel", "ntfy"}
		if err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}),
			func() time.Time { return now }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		for _, body := range r.to("ntfy.test")[before:] {
			if title, _, _ := strings.Cut(body, "\n"); strings.Contains(title, "reading after the close could not stand for the close") {
				pages = append(pages, body)
			}
		}
		return pages
	}
	path := filepath.Join(dir, "first.journal")
	add := iraReadings(t, path)
	add("broker:0", day(0), "")
	if got := fire(path, "state.json"); len(got) != 0 {
		t.Fatalf("paged for a reading that stands: %q", got)
	}
	for n, want := range []int{1, 0, 0} {
		now = day(n + 1).Add(13 * time.Hour)
		add("broker:"+string(rune('1'+n)), day(n+1), why)
		if got := fire(path, "state.json"); len(got) != want || want == 1 && !strings.Contains(got[0], why) {
			t.Errorf("failure %d paged %q, want %d with the reason", n+1, got, want)
		}
		if got := fire(path, "state.json"); len(got) != 0 {
			t.Errorf("failure %d paged again when the log was read again: %q", n+1, got)
		}
	}
	if got := fire(path, "new.json"); len(got) != 1 || !strings.Contains(got[0], "state at reporter start: ") {
		t.Errorf("a new channel was sent %q, want the standing page once", got)
	}
	second := filepath.Join(dir, "second.journal")
	now = day(4).Add(13 * time.Hour)
	addFresh := iraReadings(t, second)
	addFresh("broker:fresh", day(4), why)
	if got := fire(second, "state.json"); len(got) != 1 || !strings.Contains(got[0], "broker:fresh") {
		t.Errorf("the fresh run's first failure paged %q, want one", got)
	}
	now = day(5).Add(13 * time.Hour)
	addFresh("broker:5", day(5), "")
	for _, state := range []string{"state.json", "newer.json"} {
		if got := fire(second, state); len(got) != 0 {
			t.Errorf("%s: paged %q after a reading stood for the close", state, got)
		}
	}
}

// TestOnlyAnOpenRunPagesWhenTheReporterFirstReadsAnOldLog: a channel that
// took alerts before this page existed is sent everything the log has held
// since its baseline, so a run of failed readings that a later one ended must
// be no page by then; one still open pages, on such a channel and on a new
// one, and only once (ADR 0019, "Alerting"; docs/manual/market-data.md, "When
// a failed reading pages you").
func TestOnlyAnOpenRunPagesWhenTheReporterFirstReadsAnOldLog(t *testing.T) {
	withBaseline(t)
	const why = "IBKR's executions could not be read in full"
	for _, c := range []struct {
		name     string
		readings string // the sessions after the state file's first: f failed, s stood
		want     string // the one page's broker snapshot, or "" for none
	}{
		{"one failure ended by the next reading", "fs", ""},
		{"one failure days ago, ended by the first of four", "fssss", ""},
		{"an ended run, then one still open", "fsff", "broker:3"},
		{"a run still open", "sff", "broker:2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "ira.journal")
			day := func(n int) time.Time { return t0.Add(time.Duration(n) * 24 * time.Hour) }
			now := day(0).Add(13 * time.Hour)
			r := &relay{sent: map[string][]string{}}
			fire := func(state string) (pages []string) {
				t.Helper()
				before := len(r.to("ntfy.test"))
				args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, state), "-channel", "ntfy"}
				if err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}),
					func() time.Time { return now }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
					t.Fatal(err)
				}
				for _, body := range r.to("ntfy.test")[before:] {
					if title, _, _ := strings.Cut(body, "\n"); strings.Contains(title, "reading after the close could not stand for the close") {
						pages = append(pages, body)
					}
				}
				return pages
			}
			add := iraReadings(t, path)
			add("broker:0", day(0), "")
			fire("old.json") // the channel's baseline, before every failure
			for i, reading := range c.readings {
				reason := ""
				if reading == 'f' {
					reason = why
				}
				add(fmt.Sprintf("broker:%d", i+1), day(i+1), reason)
			}
			now = day(len(c.readings)).Add(13 * time.Hour)
			for _, state := range []string{"old.json", "new.json"} {
				got := fire(state)
				if c.want == "" && len(got) != 0 {
					t.Errorf("%s: paged %q for an ended run", state, got)
				}
				if c.want != "" && (len(got) != 1 || !strings.Contains(got[0], "broker snapshot "+c.want+",")) {
					t.Errorf("%s: paged %q, want %s's page", state, got, c.want)
				}
				if got := fire(state); len(got) != 0 {
					t.Errorf("%s: paged again: %q", state, got)
				}
			}
		})
	}
}

// TestTheOwnerIsNotPagedForAnUnfinishedBatchsFailureThatTheNextReadingEnds
// pins a page the owner does not get, though every channel works: a failed
// reading whose batch never reached its last close sends nothing while it is
// the latest, since whether it withheld a rebalance is not known, and nothing
// once the next reading stands for the close, since its run is over. A next
// reading that fails too pages, naming the first (docs/manual/market-data.md,
// "When a failed reading pages you").
func TestTheOwnerIsNotPagedForAnUnfinishedBatchsFailureThatTheNextReadingEnds(t *testing.T) {
	withBaseline(t)
	const why = "IBKR's executions could not be read in full"
	for name, c := range map[string]struct {
		next  string // why the next reading failed, or "" when it stands
		pages int
	}{
		"the next reading stands": {"", 0},
		"the next fails too":      {why, 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "ira.journal")
			day := func(n int) time.Time { return t0.Add(time.Duration(n) * 24 * time.Hour) }
			r := &relay{sent: map[string][]string{}}
			fire := func(now time.Time) (pages []string) {
				t.Helper()
				before := len(r.to("ntfy.test"))
				args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, "state.json"), "-channel", "ntfy"}
				if err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}),
					func() time.Time { return now }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
					t.Fatal(err)
				}
				for _, body := range r.to("ntfy.test")[before:] {
					if title, _, _ := strings.Cut(body, "\n"); strings.Contains(title, "reading after the close could not stand for the close") {
						pages = append(pages, body)
					}
				}
				return pages
			}
			add := iraBatches(t, path)
			add("broker:0", day(0), "", true)
			fire(day(0).Add(13 * time.Hour)) // the channel's baseline
			add("broker:1", day(1), why, false)
			for _, later := range []time.Duration{13 * time.Hour, 20 * time.Hour} {
				if got := fire(day(1).Add(later)); len(got) != 0 {
					t.Errorf("paged %q before the batch's last close", got)
				}
			}
			add("broker:2", day(2), c.next, true)
			got := fire(day(2).Add(13 * time.Hour))
			if len(got) != c.pages || c.pages == 1 && !strings.Contains(got[0], "broker snapshot broker:1,") {
				t.Errorf("paged %q after the next reading, want %d naming broker:1", got, c.pages)
			}
		})
	}
}

// TestTheSummarySentAfterAFailedReadingSaysSoOnce: the reporter's summary for
// the latest closed session states that session's own failed reading, taken
// the next morning, with its reason; it is sent once, and the next session's
// good reading brings that session's summary and no second one of the day
// before (docs/manual/alerts-and-dashboard.md, "What the summary shows, and
// its limits").
func TestTheSummarySentAfterAFailedReadingSaysSoOnce(t *testing.T) {
	const why = "IBKR's executions could not be read in full"
	dir := t.TempDir()
	path := filepath.Join(dir, "ira.journal")
	add := iraReadings(t, path)
	fakeEnv, fakeClient := acceptingNtfy(t)
	for n, reason := range []string{"", why, ""} {
		end := t0.AddDate(0, 0, n)
		add("broker:"+string(rune('0'+n)), end, reason)
		args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy", "-summary"}
		for firing := range 2 {
			var out bytes.Buffer
			if err := run(args, fakeEnv, func() time.Time { return end.Add(13 * time.Hour) }, &out, fakeClient); err != nil {
				t.Fatal(err)
			}
			sent := strings.Count(out.String(), "daily summary, ")
			if firing == 1 {
				if sent != 0 {
					t.Errorf("session %d's summary repeated:\n%s", n, out.String())
				}
				continue
			}
			if sent != 1 || !strings.Contains(out.String(), "daily summary, "+end.Format(time.DateOnly)) {
				t.Fatalf("session %d: %d summaries:\n%s", n, sent, out.String())
			}
			failed := strings.Contains(out.String(), "Cash drift: not checked (the reading after this session's close could not stand for the close: "+why+")")
			if good := strings.Contains(out.String(), "Cash drift since the previous close"); failed != (reason != "") || good != (reason == "") {
				t.Errorf("session %d, reading %q: wrong cash line:\n%s", n, reason, out.String())
			}
		}
	}
}
