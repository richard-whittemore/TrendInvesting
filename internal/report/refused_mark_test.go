package report_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// sharedVenueID is the venue order ID one order carries and a report on
// another repeats, which the engine refuses though the reader's rule for its
// orders accepts the report.
const sharedVenueID = "order:11:7"

// Synthetic paper accounts.
const (
	paperIRA   = "DUIRA"
	paperJoint = "DUBOOST"
)

// engineRun records inputs through the real target-weight handler, as the
// engine does: a refused venue report with the mark of its refusal.
type engineRun struct {
	t        *testing.T
	recorder *journal.Recorder
	hash     string
	sequence uint64
}

func newEngineRun(t *testing.T, path, account string, from time.Time) *engineRun {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Mode, cfg.AccountID = event.TradingModePaper, account
	if cfg.StrategyID == event.TargetWeightStrategyBoost {
		cfg.Boost.TrendDays, cfg.Boost.RSIEntry, cfg.Boost.WarmUpStart = 10, 30, "2024-01-02"
	}
	h, err := targetweight.New("strategy/test", cfg, targetweight.Options{DecideFrom: from})
	if err != nil {
		t.Fatal(err)
	}
	r := &engineRun{t: t, recorder: journal.NewRecorder(h), hash: h.ConfigurationHash()}
	r.read("configuration", event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), from.Add(-time.Hour), cfg)
	return r
}

func (r *engineRun) apply(id, eventType string, version uint32, at time.Time, payload any) error {
	r.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		r.t.Fatal(err)
	}
	r.sequence++
	_, err = r.recorder.Apply(context.Background(), event.Envelope{ID: id, Type: eventType, SchemaVersion: version, EnvelopeVersion: event.CurrentEnvelopeVersion,
		EventTime: at, RecordedAt: at, Sequence: r.sequence, Source: "test", StrategyVersion: "strategy/test", ConfigurationHash: r.hash,
		PayloadHash: event.HashPayload(raw), Payload: raw})
	return err
}

// read applies an input the engine must read.
func (r *engineRun) read(id, eventType string, version uint32, at time.Time, payload any) {
	r.t.Helper()
	if err := r.apply(id, eventType, version, at, payload); err != nil {
		r.t.Fatalf("setup: the engine refused %s: %v", id, err)
	}
}

func (r *engineRun) status(id, venueID, status string, at time.Time, o event.OrderReleasedPayload) error {
	r.t.Helper()
	return r.apply(id, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, at, event.LimitOrderLifecyclePayload{
		AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: venueID, InstrumentID: o.InstrumentID, Side: o.Side,
		Status: status, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at})
}

// collide feeds a report of status on o under sharedVenueID, which the engine
// must refuse.
func (r *engineRun) collide(status string, at time.Time, o event.OrderReleasedPayload) {
	r.t.Helper()
	if err := r.status("colliding", sharedVenueID, status, at, o); err == nil || !strings.Contains(err.Error(), "already carries") {
		r.t.Fatalf("setup: the colliding report: %v, want it refused", err)
	}
}

func (r *engineRun) released() (out []event.OrderReleasedPayload) {
	r.t.Helper()
	for _, e := range r.recorder.Entries() {
		if e.Envelope.Type == event.OrderReleasedEventType {
			var p event.OrderReleasedPayload
			if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
				r.t.Fatal(err)
			}
			out = append(out, p)
		}
	}
	return out
}

func unmarked(entries []journal.Entry) []journal.Entry {
	return slices.DeleteFunc(slices.Clone(entries), func(e journal.Entry) bool { return e.Envelope.Type == event.InputRefusedEventType })
}

var february = time.Date(2025, time.February, 3, 15, 0, 0, 0, time.UTC)

// twoSellRun is the synthetic month (invented prices) of an IRA that holds
// two names outside its targets, so January's rebalance releases two sells.
// The first carries sharedVenueID.
func twoSellRun(t *testing.T) (*engineRun, []event.OrderReleasedPayload) {
	t.Helper()
	r := newEngineRun(t, "../../cmd/engine/testdata/momentum-dry-run.json", paperIRA, time.Date(2025, time.January, 2, 21, 0, 0, 0, time.UTC))
	file, err := os.Open("../../cmd/engine/testdata/momentum-month.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	positions, err := json.Marshal([]event.AccountPosition{{InstrumentID: "DDD", Quantity: 100}, {InstrumentID: "EEE", Quantity: 40}})
	if err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		var in struct {
			Type          string          `json:"type"`
			SchemaVersion uint32          `json:"schema_version"`
			ID            string          `json:"id"`
			EventTime     time.Time       `json:"event_time"`
			Payload       json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &in); err != nil {
			t.Fatal(err)
		}
		raw := bytes.ReplaceAll(in.Payload, []byte(`"account_id":"trad-ira"`), []byte(`"account_id":"`+paperIRA+`"`))
		raw = bytes.ReplaceAll(raw, []byte(`"positions":null`), append([]byte(`"positions":`), positions...))
		r.read(in.ID, in.Type, in.SchemaVersion, in.EventTime, json.RawMessage(raw))
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	sells := r.released()
	if len(sells) != 2 || sells[0].Side != event.OrderSideSell || sells[1].Side != event.OrderSideSell {
		t.Fatalf("setup: January released %+v, want two sells", sells)
	}
	slices.SortFunc(sells, func(a, b event.OrderReleasedPayload) int { return strings.Compare(a.ClientOrderID, b.ClientOrderID) })
	if err := r.status("first", sharedVenueID, event.OrderLifecycleStatusSubmitted, february, sells[0]); err != nil {
		t.Fatal(err)
	}
	return r, sells
}

// closeFebruary records the close of the session after the sells' release.
// The reader takes the session from the input, read by the engine or not.
func (r *engineRun) closeFebruary() {
	r.t.Helper()
	at := february.Add(6 * time.Hour)
	_ = r.apply("session:2025-02-03", event.SessionClosedEventType, event.SessionClosedSchemaVersion, at, event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
}

func lifecyclesOf(t *testing.T, entries []journal.Entry, strategy string) (byID map[string]report.Order, byInput map[string]report.UnreadReport) {
	t.Helper()
	orders, unread, err := report.OrderLifecycles(entries, strategy)
	if err != nil {
		t.Fatal(err)
	}
	byID, byInput = map[string]report.Order{}, map[string]report.UnreadReport{}
	for _, o := range orders {
		byID[o.ClientOrderID] = o
	}
	for _, u := range unread {
		byInput[u.InputID] = u
	}
	return byID, byInput
}

// TestAFillAfterACancellationTheGateRefusedIsRead: the engine keeps a sell
// working when its gate alone refuses a cancellation of it, and counts the
// fill that follows, so the reporter does too: the cancellation is the one
// report not read, and no page says the sell ended (docs/manual/engine.md,
// "When two sells carry one IBKR order ID"). Without the mark, as rules before
// 1.43.0 recorded it, the log reads by the shared rule alone.
func TestAFillAfterACancellationTheGateRefusedIsRead(t *testing.T) {
	r, sells := twoSellRun(t)
	second := sells[1]
	r.collide(event.OrderLifecycleStatusCanceled, february, second)
	if got := report.SellEndedAlerts(iraInstance, r.recorder.Entries(), event.TargetWeightStrategyMomentum); len(got) != 0 {
		t.Errorf("the refused cancellation paged a sell as ended: %+v", got)
	}
	fill := event.TargetWeightFillPayload{AccountID: second.AccountID, ClientOrderID: second.ClientOrderID, FillID: "e.1.01", InstrumentID: second.InstrumentID,
		Side: second.Side, Quantity: second.Quantity, Price: second.LimitPrice, FilledAt: february}
	r.read("fill", event.FillEventType, event.FillTargetWeightVersion, february, fill)
	r.closeFebruary()
	entries := r.recorder.Entries()

	orders, unread := lifecyclesOf(t, entries, event.TargetWeightStrategyMomentum)
	if u, ok := unread["fill"]; ok {
		t.Errorf("the fill the engine counted is unread: %+v", u)
	}
	if u, ok := unread["colliding"]; !ok || u.ClientOrderID != second.ClientOrderID || !strings.Contains(u.Reason, "already carries") {
		t.Errorf("the refused cancellation is %+v, %t; want it unread with the engine's reason", u, ok)
	}
	if o := orders[second.ClientOrderID]; o.State != report.LifecycleAcknowledged || o.Acknowledgement != "fill" {
		t.Errorf("the second sell is %s by %q, want it acknowledged by its fill", o.State, o.Acknowledgement)
	}
	pages := report.IncompleteSellAlerts(iraInstance, entries, event.TargetWeightStrategyMomentum)
	if len(pages) != 1 || !strings.Contains(pages[0].Key, sells[0].ClientOrderID) {
		t.Errorf("incomplete sells %+v, want the first alone: the second's fill is counted", pages)
	}

	old := unmarked(entries)
	orders, unread = lifecyclesOf(t, old, event.TargetWeightStrategyMomentum)
	if _, ok := unread["colliding"]; ok || orders[second.ClientOrderID].Acknowledgement != event.OrderLifecycleStatusCanceled {
		t.Errorf("without the mark: %+v, unread %+v; want the cancellation read", orders[second.ClientOrderID], unread)
	}
	if _, ok := unread["fill"]; !ok {
		t.Error("without the mark: the fill after the cancellation is read, want it unread")
	}
	if got := report.SellEndedAlerts(iraInstance, old, event.TargetWeightStrategyMomentum); len(got) != 1 {
		t.Errorf("without the mark: %d sells ended, want the cancelled one", len(got))
	}
}

// TestAClearanceOfBothSellsStopsTheIncompletePages: once the engine applied
// the clearance naming both sells, neither pages as incomplete.
func TestAClearanceOfBothSellsStopsTheIncompletePages(t *testing.T) {
	r, sells := twoSellRun(t)
	r.collide(event.OrderLifecycleStatusCanceled, february, sells[1])
	r.closeFebruary()
	if got := report.IncompleteSellAlerts(iraInstance, r.recorder.Entries(), event.TargetWeightStrategyMomentum); len(got) != 2 {
		t.Errorf("before the clearance %d sells page as incomplete, want both", len(got))
	}
	at := february.Add(7 * time.Hour)
	r.read("cleared", event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, at, event.RebalanceClearedPayload{
		AccountID: paperIRA, AsOf: at, DecisionID: sells[0].Tag, ClientOrderIDs: []string{sells[0].ClientOrderID, sells[1].ClientOrderID},
		Operator: "owner", Detail: "cancelled at IBKR"})
	entries := r.recorder.Entries()
	if got := report.IncompleteSellAlerts(iraInstance, entries, event.TargetWeightStrategyMomentum); len(got) != 0 {
		t.Errorf("after the clearance %+v page, want none", got)
	}
	if got := report.IncompleteSellAlerts(iraInstance, unmarked(entries), event.TargetWeightStrategyMomentum); len(got) != 1 {
		t.Errorf("without the mark %d page, want the first sell as before", len(got))
	}
}

// TestASubmittedReportTheGateRefusedAcknowledgesNothing: the order stays
// unacknowledged. The report still names it, so the engine refuses its
// retirement as never sent, and so does the reporter (ADR 0026, point 2,
// "Boost", clarified 2026-12-16).
func TestASubmittedReportTheGateRefusedAcknowledgesNothing(t *testing.T) {
	r, sells := twoSellRun(t)
	o := sells[1]
	r.collide(event.OrderLifecycleStatusSubmitted, february, o)
	if err := r.apply("retired", event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, february, event.OrderRetiredPayload{
		AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, LimitPrice: o.LimitPrice,
		Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: february}); err == nil {
		t.Fatal("setup: the engine read the retirement")
	}
	orders, unread := lifecyclesOf(t, r.recorder.Entries(), event.TargetWeightStrategyMomentum)
	if got := orders[o.ClientOrderID].State; got != report.LifecycleReleased {
		t.Errorf("the order is %s, want it released: neither acknowledged nor retired", got)
	}
	if _, ok := unread["colliding"]; !ok {
		t.Error("the refused report is not returned as unread")
	}
	if orders, _ := lifecyclesOf(t, unmarked(r.recorder.Entries()), event.TargetWeightStrategyMomentum); orders[o.ClientOrderID].State != report.LifecycleAcknowledged {
		t.Errorf("without the mark the order is %s, want it acknowledged as before", orders[o.ClientOrderID].State)
	}
}

// TestADamagedRefusalMarkIsNeverReadAsAReportCounted: whether the engine
// counted the report is then unknown, so the orders do not read, as for any
// order record that does not, and the sells' pages count nothing from it
// (fail closed, AGENTS.md; ADR 0015).
func TestADamagedRefusalMarkIsNeverReadAsAReportCounted(t *testing.T) {
	for name, damage := range map[string]func(*event.Envelope){
		"not an object":   func(e *event.Envelope) { e.Payload = json.RawMessage(`"x"`) },
		"unknown version": func(e *event.Envelope) { e.SchemaVersion = 99 },
		"another input": func(e *event.Envelope) {
			e.Payload = bytes.Replace(e.Payload, []byte(`"colliding"`), []byte(`"first"`), 1)
		},
		"another input type": func(e *event.Envelope) {
			e.Payload = bytes.Replace(e.Payload, []byte(event.OrderLifecycleEventType), []byte(event.FillEventType), 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, sells := twoSellRun(t)
			r.collide(event.OrderLifecycleStatusCanceled, february, sells[1])
			entries := slices.Clone(r.recorder.Entries())
			damage(&entries[len(entries)-1].Envelope)
			if _, _, err := report.OrderLifecycles(entries, event.TargetWeightStrategyMomentum); err == nil || !strings.Contains(err.Error(), event.InputRefusedEventType) {
				t.Errorf("OrderLifecycles: %v, want the mark named", err)
			}
			if got := report.SellEndedAlerts(iraInstance, entries, event.TargetWeightStrategyMomentum); len(got) != 0 {
				t.Errorf("a sell paged as ended by it: %+v", got)
			}
		})
	}
}

// TestABoostReportUnderAnotherOrdersVenueIDAcknowledgesNothing: the Boost
// engine refuses it by its own check of venue order IDs, before its gate's
// (ADR 0026, point 5, amended 2026-10-18).
func TestABoostReportUnderAnotherOrdersVenueIDAcknowledgesNothing(t *testing.T) {
	r := newEngineRun(t, "../../cmd/engine/testdata/boost-dry-run.json", paperJoint, day(0))
	// Invented closes: a rising trend, then a dip that turns the boost on, so
	// a second order is released while the first still works.
	var closes []float64
	for n := range 16 {
		closes = append(closes, float64(100+4*n))
	}
	closes = append(closes, 150.5)
	for n, price := range closes {
		at := day(n)
		view := func(label string) event.PriceView {
			return event.PriceView{View: label, Open: price, High: price, Low: price, Close: price, Volume: 1e6}
		}
		r.read(fmt.Sprintf("bar:%d", n), event.CompletedBarEventType, event.CompletedBarAdjustedVersion, at, event.CompletedBarAdjustedPayload{
			CompletedBarPayload: event.CompletedBarPayload{InstrumentID: "SPY", PeriodEnd: at, SplitAdjusted: view(event.ViewSplitAdjusted), Raw: view(event.ViewRaw)},
			Adjusted:            view(event.ViewAdjusted), AdjustedBase: "2024-01-02"})
		r.read(fmt.Sprintf("snapshot:%d", n), event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, at,
			event.AccountPositionsSnapshotPayload{AccountID: paperJoint, AsOf: at, Currency: "USD", NetLiquidation: 4000})
		r.read(fmt.Sprintf("mark:%d", n), event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, at,
			event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: price, Source: event.AdapterIBKR})
		r.read(fmt.Sprintf("session:%d", n), event.SessionClosedEventType, event.SessionClosedSchemaVersion, at,
			event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
		if n == 0 {
			if err := r.status("first", sharedVenueID, event.OrderLifecycleStatusSubmitted, at.Add(time.Hour), r.released()[0]); err != nil {
				t.Fatal(err)
			}
		}
	}
	orders := r.released()
	if len(orders) != 2 {
		t.Fatalf("setup: released %+v, want two orders", orders)
	}
	r.collide(event.OrderLifecycleStatusSubmitted, day(len(closes)-1).Add(time.Hour), orders[1])
	entries := r.recorder.Entries()
	states, unread := lifecyclesOf(t, entries, event.TargetWeightStrategyBoost)
	if got := states[orders[1].ClientOrderID].State; got != report.LifecycleReleased {
		t.Errorf("the second order is %s, want it released and unacknowledged", got)
	}
	if u, ok := unread["colliding"]; !ok || !strings.Contains(u.Reason, "already carries") {
		t.Errorf("the refused report is %+v, %t; want it unread with the engine's reason", u, ok)
	}
	// A fill of it that the reader's rule accepts and the log marks as refused
	// acknowledges nothing either; unmarked, it does. The engine's own rule
	// for a fill is the reader's, so both records are made by hand.
	o := orders[1]
	at := day(len(closes) - 1).Add(2 * time.Hour)
	hand := &logRun{t: t, out: slices.Clone(entries)}
	hand.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill", at, event.TargetWeightFillPayload{AccountID: o.AccountID,
		ClientOrderID: o.ClientOrderID, FillID: "e.1.01", InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, Price: o.LimitPrice, FilledAt: at})
	if states, unread := lifecyclesOf(t, hand.out, event.TargetWeightStrategyBoost); states[o.ClientOrderID].State != report.LifecycleAcknowledged || len(unread) != 1 {
		t.Errorf("with an unmarked fill: %+v, unread %+v; want it acknowledged", states[o.ClientOrderID], unread)
	}
	hand.markRefused("fill", event.FillEventType, at)
	states, unread = lifecyclesOf(t, hand.out, event.TargetWeightStrategyBoost)
	if u, ok := unread["fill"]; !ok || u.Reason != markedReason || states[o.ClientOrderID].State != report.LifecycleReleased {
		t.Errorf("with a marked fill: %+v, unread %+v; want it unread for the reason marked", states[o.ClientOrderID], unread)
	}
	if states, unread := lifecyclesOf(t, unmarked(entries), event.TargetWeightStrategyBoost); states[orders[1].ClientOrderID].State != report.LifecycleAcknowledged || len(unread) != 0 {
		t.Errorf("without the mark: %+v, unread %+v; want it acknowledged as before", states[orders[1].ClientOrderID], unread)
	}
}

const markedReason = "the engine refused it"

// A refused report on the automatic sale pages as unread even when it
// describes the release exactly (docs/manual/alerts-and-dashboard.md).
func TestJournalAlertsRefusedBoostSaleReports(t *testing.T) {
	for _, typ := range []string{event.OrderLifecycleEventType, event.FillEventType} {
		t.Run(typ, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			if typ == event.FillEventType {
				s.twFill(1, "refused", "sale", 20)
			} else {
				s.lifecycle(1, "refused", "sale", event.OrderLifecycleStatusCanceled)
			}
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:refused", day(1),
				event.InputRefusedPayload{InputID: "refused", InputType: typ, Reason: markedReason})
			if typ == event.FillEventType {
				s.twFill(2, "accepted", "sale", 5)
				s.lifecycle(2, "ended", "sale", event.OrderLifecycleStatusCanceled)
			}

			got, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
			if err != nil {
				t.Fatal(err)
			}
			want := report.UnreadReportAlerts("joint", []report.UnreadReport{{
				InputID: "refused", Type: typ, ClientOrderID: "sale", At: day(1), Reason: markedReason,
			}})
			pages := ofKind(got, report.KindVenueReportUnread)
			if len(pages) != 1 || !strings.HasPrefix(pages[0].Body, want[0].Body) {
				t.Fatalf("want the unread warning with sale advice, got %+v", pages)
			}
			checkUnknownSale(t, pages[0], "sale")
			if pages[0].Key != want[0].Key || pages[0].Title != want[0].Title || !pages[0].At.Equal(want[0].At) {
				t.Errorf("changed the unread incident: %+v", pages[0])
			}
			failed := ofKind(got, report.KindSaleFailed)
			if typ == event.OrderLifecycleEventType {
				if len(failed) != 0 {
					t.Errorf("refused cancellation raised %q", failed[0].Title)
				}
				return
			}
			if fills := ofKind(got, report.KindSaleFilled); len(fills) != 1 || fills[0].Key != "sale-filled:accepted@joint" || !strings.Contains(fills[0].Body, "5 of 20 filled") {
				t.Errorf("fill alerts = %+v, want only the accepted 5 of 20", fills)
			}
			if len(failed) != 1 || !strings.Contains(failed[0].Body, "5 of 20 filled") {
				t.Errorf("failure alerts = %+v, want the accepted cancellation with 5 of 20 filled", failed)
			}
		})
	}
}

func checkUnknownSale(t *testing.T, page report.Alert, id string) {
	t.Helper()
	if page.Severity != report.Urgent || !strings.Contains(page.Body, "automatic sale back to 98%") ||
		!strings.Contains(page.Body, "orderRef "+id) || !strings.Contains(page.Body, "unknown") ||
		!strings.Contains(page.Body, "Check IBKR") || !strings.Contains(page.Body, "executions") {
		t.Errorf("missing urgent sale uncertainty or execution check for %s: %s", id, page.Body)
		return
	}
	carriesHandSaleSteps(t, id, page.Body)
}

// A damaged mark stops the order reading (ADR 0015). Even an exact match
// after that point cannot establish a fill or cancellation.
func TestDashboardDamagedBoostSaleRefusal(t *testing.T) {
	for _, earlier := range []bool{false, true} {
		t.Run(fmt.Sprintf("earlier=%t", earlier), func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale-open")
			s.saleReleased(0, "sale-open", true)
			if earlier {
				s.lifecycle(1, "stray", "unrelated", event.OrderLifecycleStatusSubmitted)
			} else {
				s.lifecycle(1, "ended", "sale-open", event.OrderLifecycleStatusCanceled)
			}
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:another", day(1),
				event.InputRefusedPayload{InputID: "another", InputType: event.OrderLifecycleEventType, Reason: markedReason})
			if earlier {
				s.twFill(2, "part", "sale-open", 5)
				s.lifecycle(2, "ended", "sale-open", event.OrderLifecycleStatusCanceled)
			}
			entries := entriesOf(s)
			if _, _, err := report.JournalAlerts(s.out, entries, "boost"); err == nil {
				t.Error("reporter accepted the damaged mark")
			}
			got, err := report.JournalAlertsForDashboard(s.out, entries, "boost")
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 2 || got[0].Kind != report.KindSaleSent || got[1].Kind != report.KindJournalRefused {
				t.Fatalf("want only release and urgent unreadable orders warning, got %+v", got)
			}
			checkUnknownSale(t, got[1], "sale-open")
		})
	}
}

// A misplaced refusal disputes the fill it names even when the next
// input's group holds the mark (ADR 0027). The orders then do not read:
// the page keeps no verdict, so the disputed fill completes nothing, and
// warns urgently with the sale's outcome unknown (fail closed, AGENTS.md).
func TestDashboardMisplacedRefusalDisputesLateFullFill(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(2, "late", "sale", 20)
	s.broker(3, "", false)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:late", day(3),
		event.InputRefusedPayload{InputID: "late", InputType: event.FillEventType, Reason: markedReason})
	got, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "boost")
	if err != nil {
		t.Fatal(err)
	}
	warnings := ofKind(got, report.KindJournalRefused)
	if len(warnings) != 1 || len(ofKind(got, report.KindSaleFilled)) != 0 || len(ofKind(got, report.KindSaleFailed)) != 0 {
		t.Fatalf("want only the unreadable orders warning, got %+v", got)
	}
	checkUnknownSale(t, warnings[0], "sale")

	// Without a readable ID the mark could name even the cancellation.
	s.rewrite(len(s.out)-1, map[string]int{"input_id": 7})
	got, err = report.JournalAlertsForDashboard(s.out, entriesOf(s), "boost")
	if err != nil {
		t.Fatal(err)
	}
	if len(ofKind(got, report.KindSaleFailed)) != 0 || len(ofKind(got, report.KindSaleFilled)) != 0 {
		t.Error("dashboard retained a verdict despite an unreadable input ID")
	}
}

// A damaged mark leaves that fill and later fills undecided. It does
// not undo a known refusal earlier in the log (journal.Refusals).
func TestDashboardUndecidableLateFill(t *testing.T) {
	s := newStream(t)
	for _, id := range []string{"refused", "damaged", "later"} {
		s.salePlanned(0, id)
		s.saleReleased(0, id, true)
		s.twFill(0, "first:"+id, id, 5)
		s.lifecycle(0, "end:"+id, id, event.OrderLifecycleStatusCanceled)
	}
	s.twFill(1, "known", "refused", 15)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:known", day(1),
		event.InputRefusedPayload{InputID: "known", InputType: event.FillEventType, Reason: markedReason})
	s.twFill(2, "late", "damaged", 15)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:late", day(2),
		event.InputRefusedPayload{InputID: "late", InputType: event.FillEventType, Reason: markedReason})
	s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-processing-failed:late", day(2),
		event.InputProcessingFailedPayload{InputID: "late", InputType: event.FillEventType, Outcome: event.OutcomeProcessingFailed, Reason: "processing failed"})
	s.twFill(3, "last", "later", 15)
	entries := entriesOf(s)
	if _, _, err := report.JournalAlerts(s.out, entries, "boost"); !errors.Is(err, journal.ErrMoreThanOneMark) {
		t.Fatalf("reporter error = %v, want journal refused for two marks", err)
	}
	got, err := report.JournalAlertsForDashboard(s.out, entries, "boost")
	if err != nil {
		t.Fatal(err)
	}
	failed := ofKind(got, report.KindSaleFailed)
	if len(failed) != 3 || len(ofKind(got, report.KindSaleFilled)) != 3 || len(ofKind(got, report.KindJournalRefused)) != 1 {
		t.Fatal("want three cancellations, only the original fills and the unreadable orders warning")
	}
	// A refused fill that names a sale and fits puts it in doubt too.
	for _, a := range failed {
		checkUnreconciledSale(t, a, "5 of 20 filled", "15 unfilled")
	}
}

// A processing failure proves the engine counted that input, but still
// refuses the journal for orders (ADR 0027, note of 2026-12-17).
func TestDashboardBoostSaleCountedBeforeFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		quantity int64
		want     report.Kind
		text     string
		unknown  bool
	}{
		{"canceled", 0, report.KindSaleFailed, "15 unfilled", false},
		{"complete", 20, report.KindSaleFilled, "the sale is complete", false},
		{"partial", 5, report.KindSaleFilled, "15 still to fill", true},
		{"overfill", 21, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale-open")
			s.saleReleased(0, "sale-open", true)
			if tc.quantity == 0 {
				s.twFill(1, "part", "sale-open", 5)
				s.lifecycle(2, "last", "sale-open", event.OrderLifecycleStatusCanceled)
			} else {
				s.twFill(2, "last", "sale-open", tc.quantity)
			}
			s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-processing-failed:last", day(2),
				event.InputProcessingFailedPayload{InputID: "last", InputType: s.out[len(s.out)-1].Type, Outcome: event.OutcomeProcessingFailed, Reason: "processing failed"})
			entries := entriesOf(s)
			if _, _, err := report.JournalAlerts(s.out, entries, "boost"); !errors.Is(err, journal.ErrProcessingFailed) {
				t.Fatalf("reporter error = %v", err)
			}
			got, err := report.JournalAlertsForDashboard(s.out, entries, "boost")
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(ofKind(got, report.KindSaleFilled)) != 0 {
					t.Error("counted an overfill")
				}
			} else if a := ofKind(got, tc.want); len(a) != 1 || !strings.Contains(a[0].Body, tc.text) {
				t.Errorf("want %s saying %q, got %+v", tc.want, tc.text, a)
			}
			warnings := ofKind(got, report.KindJournalRefused)
			if len(warnings) != 1 || warnings[0].Severity != report.Urgent {
				t.Fatalf("order warnings = %+v", warnings)
			}
			if tc.unknown {
				checkUnknownSale(t, warnings[0], "sale-open")
			} else if strings.Contains(warnings[0].Body, "sale-open") {
				t.Error("sale outcome already known")
			}
		})
	}
}

// markRefused adds the mark of a refusal of input id, the log's last.
func (r *logRun) markRefused(id, inputType string, at time.Time) {
	r.t.Helper()
	r.add(journal.KindDecision, event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:"+id, at,
		event.InputRefusedPayload{InputID: id, InputType: inputType, Reason: markedReason})
}

// TestALastSellsReportCountedThenMarkedReadsAsUnfinished: an engine of
// rules 1.43.0 that counts the report ending a rebalance's last sell and then
// fails to plan the buys marks that report as any refused one.
// The readers cannot tell, so they hold the sell as unfinished: the approval
// states its rebalance in progress, the sell pages as incomplete each session,
// and a later rebalance with an order working leaves the log unreadable
// (docs/manual/engine.md, "A report counted before the engine failed").
// The real engine plans the buys here, so the mark stands by hand in place of
// what it recorded on the fill.
func TestALastSellsReportCountedThenMarkedReadsAsUnfinished(t *testing.T) {
	r, sells := twoSellRun(t)
	if err := r.status("ended", sharedVenueID, event.OrderLifecycleStatusCanceled, february, sells[0]); err != nil {
		t.Fatal(err)
	}
	last := sells[1]
	r.read("fill", event.FillEventType, event.FillTargetWeightVersion, february, event.TargetWeightFillPayload{AccountID: last.AccountID, ClientOrderID: last.ClientOrderID,
		FillID: "e.1.01", InstrumentID: last.InstrumentID, Side: last.Side, Quantity: last.Quantity, Price: last.LimitPrice, FilledAt: february})
	entries := r.recorder.Entries()
	at := slices.IndexFunc(entries, func(e journal.Entry) bool { return e.Envelope.ID == "fill" })
	log := &logRun{t: t, out: slices.Clone(entries[:at+1])}
	log.markRefused("fill", event.FillEventType, february)

	for n := range 2 {
		end := february.Add(6*time.Hour).AddDate(0, 0, n)
		log.add(journal.KindInput, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session:"+end.Format(time.DateOnly), end,
			event.SessionClosedPayload{PeriodEnd: end, InstrumentIDs: []string{"SPY"}})
		pages := report.IncompleteSellAlerts(paperIRA, log.out, event.TargetWeightStrategyMomentum)
		if len(pages) != 1 || !strings.Contains(pages[0].Key, last.ClientOrderID+":"+end.Format(time.DateOnly)) {
			t.Errorf("session %d pages %+v, want the last sell incomplete", n, pages)
		}
	}
	got, err := restart.RebalanceAtEnd(log.out, "run-1.log")
	if err != nil || got == nil || got.DecisionID != last.Tag || !slices.Equal(got.ClientOrderIDs, []string{last.ClientOrderID}) {
		t.Errorf("rebalance in progress %+v, %v; want January's with the last sell", got, err)
	}

	later := last
	later.ClientOrderID, later.PlanID, later.Tag = "tw-later", "order-planned:tw-later", "targets-decided:later"
	log.add(journal.KindDecision, event.OrderReleasedEventType, later.SchemaVersion(), "released:later", february.AddDate(0, 0, 25), later)
	if _, err := restart.RebalanceAtEnd(log.out, "run-1.log"); err == nil || !strings.Contains(err.Error(), "orders of two rebalances not terminal") {
		t.Errorf("with a later rebalance working: %v, want the log refused", err)
	}
}

// failedOn adds report id to the log and then the engine's record that it
// counted the report and failed, the last thing an engine writes (ADR 0027,
// note of 2026-12-17).
func (r *logRun) failedOn(id, inputType string, version uint32, at time.Time, payload any) {
	r.t.Helper()
	r.add(journal.KindInput, inputType, version, id, at, payload)
	r.add(journal.KindDecision, event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-processing-failed:"+id, at,
		event.InputProcessingFailedPayload{InputID: id, InputType: inputType, Outcome: event.OutcomeProcessingFailed, Reason: "no buys planned"})
}

// TestAProcessingFailureIsNeverReadAsARefusal: the engine counted the report
// and then failed, so neither strategy's orders read, and the reason reaches
// the page that says so (fail closed, AGENTS.md; ADR 0027, note of
// 2026-12-17). The sell it filled is not paged as unfinished.
func TestAProcessingFailureIsNeverReadAsARefusal(t *testing.T) {
	r, sells := twoSellRun(t)
	last := sells[1]
	log := &logRun{t: t, out: slices.Clone(r.recorder.Entries())}
	closed := february.Add(6 * time.Hour)
	log.add(journal.KindInput, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session:2025-02-03", closed, event.SessionClosedPayload{PeriodEnd: closed, InstrumentIDs: []string{"SPY"}})
	filled := february.AddDate(0, 0, 1)
	log.failedOn("fill", event.FillEventType, event.FillTargetWeightVersion, filled, event.TargetWeightFillPayload{AccountID: last.AccountID, ClientOrderID: last.ClientOrderID,
		FillID: "e.1.01", InstrumentID: last.InstrumentID, Side: last.Side, Quantity: last.Quantity, Price: last.LimitPrice, FilledAt: filled})
	for _, strategy := range []string{event.TargetWeightStrategyMomentum, event.TargetWeightStrategyBoost} {
		if orders, unread, err := report.OrderLifecycles(log.out, strategy); !errors.Is(err, journal.ErrProcessingFailed) || !strings.Contains(err.Error(), "no buys planned") {
			t.Errorf("%s: read %+v, unread %+v, %v; want the log refused as one to investigate", strategy, orders, unread, err)
		}
	}
	if got := report.SellEndedAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum); len(got) != 0 {
		t.Errorf("a sell paged as ended by it: %+v", got)
	}
	pages := report.IncompleteSellAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum)
	if len(pages) != 1 || !strings.Contains(pages[0].Key, sells[0].ClientOrderID) {
		t.Errorf("incomplete sells %+v, want the first alone: the engine counted the second's fill", pages)
	}
}

// TestAProcessingFailureMarkOnASessionCloseFailsClosed: a processing
// failure's mark is valid only beside an input whose outcome is recorded
// (event.RecordsRefusal), so one beside a session close is damaged, not read
// as the engine having counted the close and failed. Its orders do not read,
// the reporter refuses the log, the dashboard shows the urgent warning that
// the orders cannot be read, and a fresh run's approval cannot read the
// rebalance back (journal.Refusals' invariant; ADR 0027, note of 2026-12-17;
// fail closed, AGENTS.md). The placement check cannot place the mark either,
// so the dashboard's Momentum sell cards are withheld, stating no quantity
// and naming the latest session read, which may be the marked close, and no
// sell-ended page goes out (docs/manual/alerts-and-dashboard.md, the
// paragraph on a mark the reader cannot place).
func TestAProcessingFailureMarkOnASessionCloseFailsClosed(t *testing.T) {
	log, _ := twoSellLog(t)
	closed := february.Add(6 * time.Hour)
	id := "session:" + closed.Format(time.DateOnly)
	// Control: the same close unmarked reads, so each refusal below is the mark's.
	control := &logRun{t: t, out: slices.Clone(log.out)}
	control.closeAt(closed)
	if _, _, err := report.OrderLifecycles(control.out, event.TargetWeightStrategyMomentum); err != nil {
		t.Fatalf("setup: the unmarked log's orders do not read: %v", err)
	}
	if _, _, err := report.JournalAlerts(envelopesOf(control.out), control.out, iraInstance); err != nil {
		t.Fatalf("setup: the reporter refuses the unmarked log: %v", err)
	}
	if _, err := restart.RebalanceAtEnd(control.out, "run-1.log"); err != nil {
		t.Fatalf("setup: the unmarked log's rebalance does not read back: %v", err)
	}
	log.failedOn(id, event.SessionClosedEventType, event.SessionClosedSchemaVersion, closed, event.SessionClosedPayload{PeriodEnd: closed, InstrumentIDs: []string{"SPY"}})

	marks := journal.Refusals(log.out)
	mark, ok := marks[len(log.out)-2]
	if !ok || mark.Damaged == nil || errors.Is(mark.Damaged, journal.ErrProcessingFailed) || mark.Reason != "" {
		t.Fatalf("mark = %+v (found %v), want it damaged and not read as a processing failure", mark, ok)
	}
	for _, strategy := range []string{event.TargetWeightStrategyMomentum, event.TargetWeightStrategyBoost} {
		if orders, unread, err := report.OrderLifecycles(log.out, strategy); err == nil {
			t.Errorf("%s: read %+v, unread %+v; want the orders refused", strategy, orders, unread)
		}
	}
	if got, orders, err := report.JournalAlerts(envelopesOf(log.out), log.out, iraInstance); err == nil || len(got) != 0 || len(orders) != 0 {
		t.Errorf("the reporter read the log: %d alerts, %d orders, %v; want it refused", len(got), len(orders), err)
	}
	dashboard, err := report.JournalAlertsForDashboard(envelopesOf(log.out), log.out, iraInstance)
	if err != nil || !slices.ContainsFunc(dashboard, func(a report.Alert) bool {
		return a.Key == "orders-unreadable@"+paperIRA && a.Severity == report.Urgent
	}) {
		t.Errorf("dashboard alerts %+v, %v; want the urgent warning that the orders cannot be read", dashboard, err)
	}
	if _, err := restart.RebalanceAtEnd(log.out, "run-1.log"); err == nil {
		t.Error("a fresh run's approval read the rebalance back from a log with a damaged mark")
	}
	checkNoVerdict(t, log.out, bothSells...)
}

// TestASellEndedByACountedReportPagesThatTheEngineStopped: the engine counted
// the cancellation or retirement that ended a sell and then failed, so the
// sell-ended page goes out and says no buys are planned and no run starts
// until the log is investigated, never that the buys follow (docs/manual/engine.md,
// "A report counted before the engine failed"; ADR 0027, note of 2026-12-17).
func TestASellEndedByACountedReportPagesThatTheEngineStopped(t *testing.T) {
	canceled := func(log *logRun, o event.OrderReleasedPayload) {
		log.failedOn("canceled", event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, february, event.LimitOrderLifecyclePayload{AccountID: o.AccountID,
			ClientOrderID: o.ClientOrderID, OrderID: "9.1.2", InstrumentID: o.InstrumentID, Side: o.Side, Status: event.OrderLifecycleStatusCanceled,
			Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: february})
	}
	retired := func(log *logRun, o event.OrderReleasedPayload) {
		log.failedOn("retired", event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, february, event.OrderRetiredPayload{AccountID: o.AccountID,
			ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, LimitPrice: o.LimitPrice,
			Reason: event.OrderRetiredSessionOver, Detail: "the session is over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: february})
	}
	afterABuy := func(log *logRun, o event.OrderReleasedPayload) {
		buy := o
		buy.ClientOrderID, buy.PlanID, buy.Side = "tw-buy", "order-planned:tw-buy", event.OrderSideBuy
		buy.Figures.RiskReducing, buy.Figures.CashChecked = false, true
		buy.Figures.BuyCost, buy.Figures.CashAvailable = 1700, 5000
		buy.Figures.ExposureBefore, buy.Figures.ExposureAfter = buy.Figures.ExposureAfter, buy.Figures.ExposureBefore
		if err := buy.Validate(); err != nil {
			log.t.Fatal(err)
		}
		log.add(journal.KindDecision, event.OrderReleasedEventType, buy.SchemaVersion(), "released:buy", february, buy)
		log.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "buy", february, event.LimitOrderLifecyclePayload{AccountID: buy.AccountID,
			ClientOrderID: buy.ClientOrderID, OrderID: "9.1.3", InstrumentID: buy.InstrumentID, Side: buy.Side, Status: event.OrderLifecycleStatusSubmitted,
			Quantity: buy.Quantity, LimitPrice: buy.LimitPrice, OccurredAt: february})
		canceled(log, o)
	}
	for name, tc := range map[string]struct {
		end        func(*logRun, event.OrderReleasedPayload)
		firstEnded bool
		pages      int
	}{
		"the last sell canceled":          {canceled, true, 2},
		"the last sell retired":           {retired, true, 2},
		"canceled, the other one working": {canceled, false, 1},
		"canceled, a buy already sent":    {afterABuy, true, 2},
	} {
		t.Run(name, func(t *testing.T) {
			r, sells := twoSellRun(t)
			if tc.firstEnded {
				if err := r.status("ended", sharedVenueID, event.OrderLifecycleStatusCanceled, february, sells[0]); err != nil {
					t.Fatal(err)
				}
			}
			log := &logRun{t: t, out: slices.Clone(r.recorder.Entries())}
			tc.end(log, sells[1])
			pages := report.SellEndedAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum)
			if len(pages) != tc.pages {
				t.Fatalf("pages %+v, want %d", pages, tc.pages)
			}
			for _, page := range pages {
				if !strings.Contains(page.Body, "then failed and stopped, so it plans no more buys") || !strings.Contains(page.Body, "Start no run from this log") {
					t.Errorf("page %q doesn't say the engine stopped", page.Body)
				}
				for _, wrong := range []string{"planned now", "goes ahead", "went ahead"} {
					if strings.Contains(page.Body, wrong) {
						t.Errorf("page says the buys follow (%q): %q", wrong, page.Body)
					}
				}
			}
		})
	}
}

// A dry run sends no order (ADR 0026, point 3, "Mode"), so a report its
// engine refused, or its unreadable orders, never page about the sale back
// to 98% or name the order as one whose outcome is unknown.
func TestNoSaleAdviceForADryRunsRefusedReport(t *testing.T) {
	for _, typ := range []string{event.OrderLifecycleEventType, event.FillEventType} {
		t.Run(typ, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", false)
			if typ == event.FillEventType {
				s.twFill(1, "refused", "sale", 20)
			} else {
				s.lifecycle(1, "refused", "sale", event.OrderLifecycleStatusCanceled)
			}
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:refused", day(1),
				event.InputRefusedPayload{InputID: "refused", InputType: typ, Reason: markedReason})
			got, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
			if err != nil {
				t.Fatal(err)
			}
			pages := ofKind(got, report.KindVenueReportUnread)
			if len(pages) != 1 || strings.Contains(pages[0].Body, "automatic sale back to 98%") || strings.Contains(pages[0].Body, "orderRef sale") {
				t.Errorf("want only the plain unread page, got %+v", pages)
			}
		})
	}
	s := newStream(t)
	s.salePlanned(0, "sale-open")
	s.saleReleased(0, "sale-open", false)
	s.lifecycle(1, "stray", "unrelated", event.OrderLifecycleStatusSubmitted)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:another", day(1),
		event.InputRefusedPayload{InputID: "another", InputType: event.OrderLifecycleEventType, Reason: markedReason})
	got, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "boost")
	if err != nil {
		t.Fatal(err)
	}
	warnings := ofKind(got, report.KindJournalRefused)
	if len(warnings) != 1 || strings.Contains(warnings[0].Body, "automatic sale back to 98%") || strings.Contains(warnings[0].Body, "sale-open") {
		t.Errorf("dry run's unreadable warning = %+v, want no sale named", warnings)
	}
}

// A refused report on a sale the log shows filled in full can only mean more
// shares sold than planned, so its page says that and not that the sale may
// have ended unfilled (ADR 0019, amended 2026-10-15).
func TestARefusedReportOnACompleteSaleSaysSo(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "full", "sale", 20)
	s.twFill(2, "extra", "sale", 5)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:extra", day(2),
		event.InputRefusedPayload{InputID: "extra", InputType: event.FillEventType, Reason: markedReason})
	got, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
	if err != nil {
		t.Fatal(err)
	}
	pages := ofKind(got, report.KindVenueReportUnread)
	if len(pages) != 1 {
		t.Fatalf("unread pages = %+v, want one", pages)
	}
	body := pages[0].Body
	for _, want := range []string{"automatic sale back to 98%", "orderRef sale", "shows the sale complete", "more shares sold than planned", "Check IBKR", "executions"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, "ended unfilled") {
		t.Errorf("page says a complete sale may have ended unfilled: %s", body)
	}
}

// One report marked twice, a refusal and a processing failure in either
// order, leaves unknown whether the engine counted it, so neither reader
// counts its fill, and the sale is named as one whose outcome is unknown
// (fail closed, AGENTS.md; ADR 0027, note of 2026-12-17).
func TestABoostSaleFillMarkedTwiceCountsNothing(t *testing.T) {
	refused := func(s *stream) {
		s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:last", day(1),
			event.InputRefusedPayload{InputID: "last", InputType: event.FillEventType, Reason: markedReason})
	}
	failed := func(s *stream) {
		s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-processing-failed:last", day(1),
			event.InputProcessingFailedPayload{InputID: "last", InputType: event.FillEventType, Outcome: event.OutcomeProcessingFailed, Reason: "processing failed"})
	}
	for name, marks := range map[string][]func(*stream){"refused, then failed": {refused, failed}, "failed, then refused": {failed, refused}} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale-open")
			s.saleReleased(0, "sale-open", true)
			s.twFill(1, "last", "sale-open", 20)
			for _, mark := range marks {
				mark(s)
			}
			entries := entriesOf(s)
			if _, _, err := report.JournalAlerts(s.out, entries, "boost"); !errors.Is(err, journal.ErrMoreThanOneMark) || errors.Is(err, journal.ErrProcessingFailed) {
				t.Fatalf("reporter error = %v, want the log refused for a report marked twice", err)
			}
			got, err := report.JournalAlertsForDashboard(s.out, entries, "boost")
			if err != nil {
				t.Fatal(err)
			}
			if fills := ofKind(got, report.KindSaleFilled); len(fills) != 0 {
				t.Errorf("counted the fill marked twice: %+v", fills)
			}
			warnings := ofKind(got, report.KindJournalRefused)
			if len(warnings) != 1 {
				t.Fatalf("order warnings = %+v", warnings)
			}
			checkUnknownSale(t, warnings[0], "sale-open")
		})
	}
}

// TestASellReportMarkedTwiceIsNeverReadAsUncounted: a report carrying a
// processing failure and a second mark leaves unknown whether the engine
// counted it, so the Momentum sell pages read it as counted, never as
// shares still outstanding, and say the engine may have stopped (fail
// closed, AGENTS.md; ADR 0027, note of 2026-12-17: no reader takes such a
// report as uncounted).
func TestASellReportMarkedTwiceIsNeverReadAsUncounted(t *testing.T) {
	for name, refusedFirst := range map[string]bool{"refused, then failed": true, "failed, then refused": false} {
		t.Run(name, func(t *testing.T) {
			r, sells := twoSellRun(t)
			if err := r.status("ended", sharedVenueID, event.OrderLifecycleStatusCanceled, february, sells[0]); err != nil {
				t.Fatal(err)
			}
			o := sells[1]
			log := &logRun{t: t, out: slices.Clone(r.recorder.Entries())}
			log.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "canceled", february, event.LimitOrderLifecyclePayload{AccountID: o.AccountID,
				ClientOrderID: o.ClientOrderID, OrderID: "9.1.2", InstrumentID: o.InstrumentID, Side: o.Side, Status: event.OrderLifecycleStatusCanceled,
				Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: february})
			failed := func() {
				log.add(journal.KindDecision, event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-processing-failed:canceled", february,
					event.InputProcessingFailedPayload{InputID: "canceled", InputType: event.OrderLifecycleEventType, Outcome: event.OutcomeProcessingFailed, Reason: "no buys planned"})
			}
			if refusedFirst {
				log.markRefused("canceled", event.OrderLifecycleEventType, february)
				failed()
			} else {
				failed()
				log.markRefused("canceled", event.OrderLifecycleEventType, february)
			}
			closed := february.Add(6 * time.Hour)
			log.add(journal.KindInput, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session:2025-02-03", closed,
				event.SessionClosedPayload{PeriodEnd: closed, InstrumentIDs: []string{"SPY"}})
			if pages := report.IncompleteSellAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum); len(pages) != 0 {
				t.Errorf("incomplete-sell pages %+v, want none: the report may have been counted", pages)
			}
			pages := report.SellEndedAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum)
			if len(pages) != 2 {
				t.Fatalf("sell-ended pages %+v, want both sells", pages)
			}
			for _, page := range pages {
				if !strings.Contains(page.Body, "more than one mark") || !strings.Contains(page.Body, "Start no run from this log") {
					t.Errorf("page %q doesn't say the count is unknown and the engine may have stopped", page.Body)
				}
				for _, wrong := range []string{"planned now", "goes ahead", "went ahead"} {
					if strings.Contains(page.Body, wrong) {
						t.Errorf("page says the buys follow (%q): %q", wrong, page.Body)
					}
				}
			}
		})
	}
}

// A mark whose ID or type field the placement check cannot read leaves no
// verdict it can trust, though the case-insensitive mark decoder may accept
// it: the orders do not read, so the reporter refuses the log and the page
// warns urgently rather than leaving the sale's outcome out (fail closed,
// AGENTS.md; ADR 0027, note of 2026-12-17).
func TestAMarkTheCheckCannotPlaceLeavesTheOrdersUnreadable(t *testing.T) {
	for name, mark := range map[string]map[string]string{
		"ID":   {"INPUT_ID": "end", "input_type": event.OrderLifecycleEventType, "reason": markedReason},
		"type": {"input_id": "end", "INPUT_TYPE": event.OrderLifecycleEventType, "reason": markedReason},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 5)
			s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:end", day(2), mark)
			entries := entriesOf(s)
			if _, _, err := report.JournalAlerts(s.out, entries, "boost"); err == nil {
				t.Fatal("the reporter read orders whose refusal mark it cannot place")
			}
			got, err := report.JournalAlertsForDashboard(s.out, entries, "boost")
			if err != nil {
				t.Fatal(err)
			}
			if warnings := ofKind(got, report.KindJournalRefused); len(warnings) != 1 || warnings[0].Severity != report.Urgent {
				t.Fatalf("order warnings = %+v", warnings)
			}
		})
	}
}

// Every placement problem refuses the order read, through the exported
// reader too: a mark naming an input no record carries, cased, repeated or
// folded field names, a field its version does not declare, a record naming
// no cause or another input as its cause (in either mark version), a mark
// of any version beside a session close, an input whose outcome no run
// records (event.RecordsRefusal), and a refusal record filed as an input
// (fail closed, AGENTS.md; ADR 0027, note of 2026-12-17).
func TestEveryPlacementProblemRefusesTheOrderRead(t *testing.T) {
	marked := func(raw string) func(*stream) {
		return func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:end", day(2), nil)
			s.out[len(s.out)-1].Payload = json.RawMessage(raw)
			s.out[len(s.out)-1].PayloadHash = event.HashPayload(json.RawMessage(raw))
			s.out[len(s.out)-1].CausationID = "end"
		}
	}
	uncaused := func(version uint32, payload any) func(*stream) {
		return func(s *stream) {
			s.add(event.InputRefusedEventType, version, "input-refused:end", day(2), payload)
			s.out[len(s.out)-1].CausationID = ""
		}
	}
	besideAClose := func(version uint32, payload any) func(*stream) {
		return func(s *stream) {
			s.add(event.SessionClosedEventType, event.SessionClosedSchemaVersion, "close", day(3), event.SessionClosedPayload{PeriodEnd: day(3), InstrumentIDs: []string{"SPY"}})
			s.add(event.InputRefusedEventType, version, "input-refused:close", day(3), payload)
			s.out[len(s.out)-1].CausationID = "close"
		}
	}
	cases := map[string]struct {
		mark  func(*stream)
		input bool // the mark is filed as an input
		close bool // the record before the mark, a session close, is filed as an input
	}{
		"an absent input beside a cased ID":               {mark: marked(`{"input_id":"ghost","INPUT_ID":"end","input_type":"` + event.OrderLifecycleEventType + `","reason":"r"}`)},
		"a cased ID":                                      {mark: marked(`{"INPUT_ID":"end","input_type":"` + event.OrderLifecycleEventType + `","reason":"r"}`)},
		"a cased alias before the ID":                     {mark: marked(`{"INPUT_ID":"first","input_id":"end","input_type":"` + event.OrderLifecycleEventType + `","reason":"r"}`)},
		"a repeated ID":                                   {mark: marked(`{"input_id":"first","input_id":"end","input_type":"` + event.OrderLifecycleEventType + `","reason":"r"}`)},
		"a repeated type":                                 {mark: marked(`{"input_id":"end","input_type":"` + event.FillEventType + `","input_type":"` + event.OrderLifecycleEventType + `","reason":"r"}`)},
		"a repeated empty name first":                     {mark: marked(`{"":0,"":1,"input_id":"first","input_id":"end","input_type":"` + event.OrderLifecycleEventType + `","reason":"r"}`)},
		"a folded alias of a name":                        {mark: marked(`{"input_id":"end","input_type":"` + event.OrderLifecycleEventType + `","reason":"r","rea\u017fon":"s"}`)},
		"a version 1 mark declaring a processing failure": {mark: marked(`{"input_id":"end","input_type":"` + event.OrderLifecycleEventType + `","outcome":"` + event.OutcomeProcessingFailed + `","reason":"r"}`)},
		"a version 1 mark naming no cause": {mark: uncaused(event.InputRefusedSchemaVersion,
			event.InputRefusedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Reason: markedReason})},
		"a version 2 mark naming no cause": {mark: uncaused(event.InputProcessingFailedVersion,
			event.InputProcessingFailedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Outcome: event.OutcomeProcessingFailed, Reason: "r"})},
		"an unknown version naming no cause": {mark: uncaused(99,
			event.InputRefusedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Reason: markedReason})},
		"an unknown version naming another input as its cause": {mark: func(s *stream) {
			s.add(event.InputRefusedEventType, 99, "input-refused:end", day(2),
				event.InputRefusedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Reason: markedReason})
			s.out[len(s.out)-1].CausationID = "first"
		}},
		"a cause naming another input": {mark: func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:end", day(2),
				event.InputRefusedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Reason: markedReason})
			s.out[len(s.out)-1].CausationID = "first"
		}},
		"a version 1 mark beside a session close": {mark: besideAClose(event.InputRefusedSchemaVersion,
			event.InputRefusedPayload{InputID: "close", InputType: event.SessionClosedEventType, Reason: markedReason}), close: true},
		"a version 2 mark beside a session close": {mark: besideAClose(event.InputProcessingFailedVersion,
			event.InputProcessingFailedPayload{InputID: "close", InputType: event.SessionClosedEventType, Outcome: event.OutcomeProcessingFailed, Reason: "r"}), close: true},
		"an unknown version beside a session close": {mark: besideAClose(99,
			event.InputRefusedPayload{InputID: "close", InputType: event.SessionClosedEventType, Reason: markedReason}), close: true},
		"a mark filed as an input": {mark: func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:first", day(2),
				event.InputRefusedPayload{InputID: "first", InputType: event.FillEventType, Reason: markedReason})
		}, input: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 20)
			s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusSubmitted)
			tc.mark(s)
			entries := entriesOf(s)
			if tc.input {
				entries[len(entries)-1].Kind = journal.KindInput
			}
			if tc.close {
				entries[len(entries)-2].Kind = journal.KindInput
			}
			if report.PlacementProblem(entries) == nil {
				t.Error("the placement check places the mark")
			}
			if _, _, err := report.OrderLifecycles(entries, event.TargetWeightStrategyBoost); err == nil {
				t.Error("the exported reader read the orders")
			}
			if _, _, err := report.JournalAlerts(s.out, entries, "boost"); err == nil {
				t.Error("the reporter read the orders")
			}
			got, err := report.JournalAlertsForDashboard(s.out, entries, "boost")
			if err != nil {
				t.Fatal(err)
			}
			if len(ofKind(got, report.KindSaleFilled)) != 0 || len(ofKind(got, report.KindJournalRefused)) != 1 {
				t.Errorf("want no sale verdict and one unreadable-orders warning, got %+v", got)
			}
		})
	}
}

// TestAMarkBeforeAnyInputThatNamesACauseIsUnplaced: a refusal mark the log
// holds before any input cannot carry its input's ID as its cause, so one
// that names a cause refuses the order read (fail closed, AGENTS.md; ADR
// 0027, note of 2026-12-17).
func TestAMarkBeforeAnyInputThatNamesACauseIsUnplaced(t *testing.T) {
	s := newStream(t)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:end", day(1),
		event.InputRefusedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Reason: markedReason})
	entries := entriesOf(s)
	_, _, err := report.OrderLifecycles(entries[len(entries)-1:], event.TargetWeightStrategyBoost)
	if err == nil || !strings.Contains(err.Error(), "follows no input") {
		t.Errorf("read %v, want the mark refused as following no input", err)
	}
}
