package main

import (
	"bytes"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestAnUnreadableSnapshotPagesOnceAcrossFiringsAndStateFiles: the page for a
// broker snapshot's unreadable open orders is sent once however often the log
// is read again; a channel that begins later is still sent it while it
// stands, marked as from before its start, and not once a later snapshot has
// read them (ADR 0019, "Alerting").
func TestAnUnreadableSnapshotPagesOnceAcrossFiringsAndStateFiles(t *testing.T) {
	withBaseline(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "joint.journal")
	entries := haltedEntries(t)[:3]
	write := func() {
		t.Helper()
		var buf bytes.Buffer
		if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), entries[len(entries)-1].Envelope.EventTime), entries); err != nil {
			t.Fatal(err)
		}
		writeFileT(t, path, buf.String())
	}
	snapshot := func(id string, at time.Time, unread ...string) {
		p := event.BrokerSnapshotPayload{AccountID: "joint", AsOf: at, NetLiquidation: 4000, ExcessLiquidity: 4000,
			Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, Unreadable: unread}
		if len(unread) > 0 {
			p.OpenOrders = nil
		}
		entries = append(entries, journal.Entry{Kind: journal.KindInput,
			Envelope: envelope(t, uint64(len(entries)+1), event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, id, at, p)})
		write()
	}
	r := &relay{sent: map[string][]string{}}
	now := t0.Add(time.Minute)
	fire := func(state string) (pages []string) {
		t.Helper()
		before := len(r.to("ntfy.test"))
		args := []string{"-journal", path, "-account", "boost", "-state", filepath.Join(dir, state), "-channel", "ntfy"}
		if err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}),
			func() time.Time { return now }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
		for _, body := range r.to("ntfy.test")[before:] {
			if title, _, _ := strings.Cut(body, "\n"); strings.Contains(title, "broker snapshot could not read open orders") {
				pages = append(pages, title)
			}
		}
		return pages
	}
	write()
	if got := fire("state.json"); len(got) != 0 {
		t.Fatalf("paged before any such snapshot: %q", got)
	}
	snapshot("broker:1", now, event.BrokerComponentOpenOrders)
	if got := fire("state.json"); len(got) != 1 {
		t.Errorf("first firing paged %q, want one", got)
	}
	if got := fire("state.json"); len(got) != 0 {
		t.Errorf("a later firing paged again: %q", got)
	}
	if got := fire("new.json"); len(got) != 1 || !strings.Contains(got[0], "state at reporter start: ") {
		t.Errorf("a new channel was sent %q, want the standing page once", got)
	}
	if got := fire("new.json"); len(got) != 0 {
		t.Errorf("the new channel was sent it again: %q", got)
	}
	snapshot("broker:2", now)
	for _, state := range []string{"state.json", "newer.json"} {
		if got := fire(state); len(got) != 0 {
			t.Errorf("%s: paged %q after the orders were read", state, got)
		}
	}
}
