package main

import (
	"bytes"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// unreadableRun is a Boost run's journal that grows by broker snapshots:
// snapshot journals one as of asOf, its open orders unreadable when unread
// names them, and fire runs the reporter on the state file and returns the
// pages its channel took about a broker snapshot. Each firing is an hour
// after the last; clock gives the next one's time.
func unreadableRun(t *testing.T) (snapshot func(id string, asOf time.Time, unread ...string), fire func(state string) []string, clock func() time.Time) {
	t.Helper()
	withBaseline(t)
	now := t0.Add(time.Minute)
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
	snapshot = func(id string, asOf time.Time, unread ...string) {
		p := event.BrokerSnapshotPayload{AccountID: "joint", AsOf: asOf, NetLiquidation: 4000, ExcessLiquidity: 4000,
			Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, Unreadable: unread}
		if len(unread) > 0 {
			p.OpenOrders = nil
		}
		entries = append(entries, journal.Entry{Kind: journal.KindInput,
			Envelope: envelope(t, uint64(len(entries)+1), event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, id, now, p)})
		write()
	}
	r := &relay{sent: map[string][]string{}}
	fire = func(state string) (pages []string) {
		t.Helper()
		before := len(r.to("ntfy.test"))
		args := []string{"-journal", path, "-account", "boost", "-state", filepath.Join(dir, state), "-channel", "ntfy"}
		if err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}),
			func() time.Time { return now }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
		for _, body := range r.to("ntfy.test")[before:] {
			if title, _, _ := strings.Cut(body, "\n"); strings.Contains(title, ": broker snapshot ") {
				pages = append(pages, body)
			}
		}
		return pages
	}
	write()
	return snapshot, fire, func() time.Time { return now }
}

// TestAnUnreadableSnapshotPagesOnceAcrossFiringsAndStateFiles: the page for a
// broker snapshot's unreadable open orders is sent once however often the log
// is read again; a channel that begins later is still sent it while it
// stands, marked as from before its start, and not once a later snapshot has
// read them (ADR 0019, "Alerting").
func TestAnUnreadableSnapshotPagesOnceAcrossFiringsAndStateFiles(t *testing.T) {
	snapshot, fire, clock := unreadableRun(t)
	if got := fire("state.json"); len(got) != 0 {
		t.Fatalf("paged before any such snapshot: %q", got)
	}
	snapshot("broker:1", clock(), event.BrokerComponentOpenOrders)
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
	snapshot("broker:2", clock())
	for _, state := range []string{"state.json", "newer.json"} {
		if got := fire(state); len(got) != 0 {
			t.Errorf("%s: paged %q after the orders were read", state, got)
		}
	}
}

// TestALateMissReachesAChannelThatTookTheEndedPage: a snapshot recorded after
// the page ended, but no later than the reading that ended it, that misses
// the open orders again is a new page for every channel: one that took the
// first page as it stood, and one that took only its ended text.
func TestALateMissReachesAChannelThatTookTheEndedPage(t *testing.T) {
	snapshot, fire, clock := unreadableRun(t)
	for _, state := range []string{"prompt.json", "slow.json"} {
		if got := fire(state); len(got) != 0 {
			t.Fatalf("%s: paged before any such snapshot: %q", state, got)
		}
	}
	missed := clock()
	snapshot("broker:1", missed, event.BrokerComponentOpenOrders)
	if got := fire("prompt.json"); len(got) != 1 || strings.Contains(got[0], "This has ended") {
		t.Fatalf("the prompt channel took %q, want the standing page", got)
	}
	snapshot("broker:2", clock())
	if got := fire("prompt.json"); len(got) != 0 {
		t.Errorf("the prompt channel took %q when the page ended, want nothing", got)
	}
	if got := fire("slow.json"); len(got) != 1 || !strings.Contains(got[0], "This has ended") {
		t.Fatalf("the slow channel took %q, want the ended text once", got)
	}
	snapshot("broker:3", missed.Add(time.Minute), event.BrokerComponentOpenOrders)
	for _, state := range []string{"prompt.json", "slow.json"} {
		if got := fire(state); len(got) != 1 || !strings.Contains(got[0], "broker:3") || strings.Contains(got[0], "This has ended") {
			t.Errorf("%s took %q after the late miss, want one new standing page", state, got)
		}
		if got := fire(state); len(got) != 0 {
			t.Errorf("%s took it again: %q", state, got)
		}
	}
}

// TestAnUnreadSnapshotRecordPagesOncePerRunAcrossFirings: the page for broker
// snapshot records that do not read is sent once for a run of them, however
// often the reporter starts and however the run grows between firings; a
// channel that begins later is sent it while it stands; a snapshot that reads
// sends nothing; and the next record that does not read pages again. A run
// that began and ended between two firings is still sent, once (ADR 0019,
// "Alerting").
func TestAnUnreadSnapshotRecordPagesOncePerRunAcrossFirings(t *testing.T) {
	const unknown, title = "synthetic-component", "broker snapshot record could not be read"
	snapshot, fire, clock := unreadableRun(t)
	want := func(when, state string, texts ...string) {
		t.Helper()
		got := fire(state)
		if len(got) != len(texts) {
			t.Fatalf("%s: %s took %q, want %d", when, state, got, len(texts))
		}
		for i, text := range texts {
			if !strings.Contains(got[i], title) || !strings.Contains(got[i], text) {
				t.Errorf("%s: %s took %q, want %q", when, state, got[i], text)
			}
		}
	}
	snapshot("broker:1", clock())
	want("a readable log", "state.json")
	want("a readable log", "slow.json")
	snapshot("broker:2", clock(), unknown)
	want("the first unread record", "state.json", "broker:2")
	want("the same log", "state.json")
	snapshot("broker:3", clock(), unknown)
	want("a second in a row", "state.json")
	want("a new channel", "new.json", "state at reporter start: ")
	want("a new channel again", "new.json")
	snapshot("broker:4", clock())
	want("one that reads", "state.json")
	want("the run ended before this firing", "slow.json", "This has ended")
	want("a channel begun after the end", "newer.json")
	snapshot("broker:5", clock(), unknown)
	for _, state := range []string{"state.json", "slow.json", "new.json"} {
		want("a new run", state, "broker:5")
		want("the same new run", state)
	}
}

// TestABlockedHistoryReachesAChannelThatBeginsLater: the page a broker
// listing raises when it blocks approval from the history repeats on a
// channel until acknowledged; a channel that begins later is sent it, marked
// as from before its start, beside the state at reporter start, whose title
// carries the block; once it is acknowledged, a channel that begins after
// that is still told by that state page, with the sale to check, and the
// page itself repeats no more (ADR 0019, "Alerting" and amended 2026-10-17,
// reading 4; docs/manual/alerts-and-dashboard.md, the state at reporter
// start row). The fixtures are synthetic.
func TestABlockedHistoryReachesAChannelThatBeginsLater(t *testing.T) {
	const page = "joint: approval from this history is blocked, check IBKR by orderRef first"
	const state = "joint: state at reporter start (approval from this history is blocked): Degraded"
	withBaseline(t)
	now := t0.Add(time.Minute)
	dir := t.TempDir()
	path := filepath.Join(dir, "joint.journal")
	entries := haltedEntries(t)[:3]
	add := func(kind string, eventType string, version uint32, id string, payload any) {
		entries = append(entries, journal.Entry{Kind: kind, Envelope: envelope(t, uint64(len(entries)+1), eventType, version, id, t0, payload)})
	}
	add(journal.KindDecision, event.EngineStateEventType, event.EngineStateScopedVersion, "incident-1", event.EngineStatePayload{
		State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "a limit broke", ScopeInstrumentIDs: []string{"SPY"}})
	add(journal.KindDecision, event.OrderPlannedEventType, event.OrderPlannedSafetyVersion, "plan:sale-1", event.OrderPlannedPayload{
		AccountID: "joint", Tag: "incident-1", ClientOrderID: "sale-1", InstrumentID: "SPY",
		Side: event.OrderSideSell, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, Quantity: 20, LimitPrice: 95,
		TargetWeight: 0.98, NetLiquidation: 4000, HeldQuantity: 60, ReferencePrice: 100, PriceBand: 0.05,
		Sale: event.SaleFigures{Kind: event.SaleKindUrgent, Trigger: event.SaleTriggerMarginUrgent, SnapshotID: "broker:u",
			KeepShares: 40, ToTarget: 20, WithinHolding: 60, NeverBelow: 20}})
	add(journal.KindDecision, event.OrderReleasedEventType, event.OrderReleasedSafetyVersion, "release:sale-1", event.OrderReleasedPayload{
		AccountID: "joint", PlanID: "plan:sale-1", Tag: "incident-1", ClientOrderID: "sale-1",
		InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95, Mode: event.TradingModePaper, Send: true,
		Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, ExposureBefore: 1.5, ExposureAfter: 0.98,
			OrderFraction: 0.5, OrdersInDecision: 1, RiskReducing: true, BrokerSet: true, BrokerHolding: 60}})
	add(journal.KindInput, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:1", event.BrokerSnapshotPayload{
		AccountID: "joint", AsOf: t0, NetLiquidation: 4000, ExcessLiquidity: 4000, Positions: []event.BrokerPosition{},
		Unreadable: []string{event.BrokerComponentOpenOrders}})
	write := func() {
		t.Helper()
		var buf bytes.Buffer
		if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), entries[len(entries)-1].Envelope.EventTime), entries); err != nil {
			t.Fatal(err)
		}
		writeFileT(t, path, buf.String())
	}
	write()
	r := &relay{sent: map[string][]string{}}
	fire := func(stateFile string) (titles []string, bodies map[string]string) {
		t.Helper()
		before := len(r.to("ntfy.test"))
		args := []string{"-journal", path, "-account", "boost", "-state", filepath.Join(dir, stateFile), "-channel", "ntfy"}
		if err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}),
			func() time.Time { return now }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
		bodies = map[string]string{}
		for _, body := range r.to("ntfy.test")[before:] {
			title, _, _ := strings.Cut(body, "\n")
			if strings.Contains(title, "approval from this history is blocked") {
				titles = append(titles, title)
				bodies[title] = body
			}
		}
		return titles, bodies
	}
	has := func(titles []string, want string) bool {
		return slices.ContainsFunc(titles, func(s string) bool { return strings.Contains(s, want) })
	}
	if got, _ := fire("state.json"); !has(got, page) {
		t.Fatalf("first firing sent %q, want the blocked page", got)
	}
	if got, _ := fire("state.json"); !has(got, page) {
		t.Fatalf("after the repeat interval sent %q, want the blocked page again", got)
	}
	got, bodies := fire("new.json")
	if !has(got, "state at reporter start: "+page) || !has(got, state) {
		t.Fatalf("a channel that begins later took %q, want the marked page and %q", got, state)
	}
	if !strings.Contains(bodies[state], page) {
		t.Errorf("the state page does not name the blocked page:\n%s", bodies[state])
	}
	key := ""
	for _, e := range entries {
		if e.Envelope.ID == "broker:1" {
			key = fmt.Sprintf("history-blocked:broker:1:%d@joint", e.Envelope.Sequence)
		}
	}
	add(journal.KindInput, event.AlertAcknowledgedEventType, event.AlertAcknowledgedSchemaVersion, "ack", event.AlertAcknowledgedPayload{
		AccountID: "joint", AlertKey: key, AcknowledgedBy: "owner", AcknowledgedAt: t0})
	write()
	if got, _ := fire("state.json"); len(got) != 0 {
		t.Errorf("an acknowledged blocked page was sent again: %q", got)
	}
	got, bodies = fire("newer.json")
	if !has(got, state) {
		t.Fatalf("a channel begun after the acknowledgement took %q, want only %q", got, state)
	}
	if has(got, "state at reporter start: "+page) {
		t.Errorf("the acknowledged page was re-sent to the later channel: %q", got)
	}
	if !strings.Contains(bodies[state], "by orderRef for sale-1") {
		t.Errorf("the state page does not name the sale to check:\n%s", bodies[state])
	}
}
