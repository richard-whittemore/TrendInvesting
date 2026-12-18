package event_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func TestStageReleasesKeepsNewOrdersOutOfTheLiveBook(t *testing.T) {
	live := event.NewOrderReports()
	staged := live.StageReleases()
	staged.Release(event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: "tw-1", InstrumentID: "AAA", Side: event.OrderSideSell, Quantity: 9, LimitPrice: 10})
	if got := staged.Working(); !slices.Equal(got, []string{"tw-1"}) {
		t.Fatalf("staged working orders %v, want [tw-1]", got)
	}
	if _, ok := live.Order("tw-1"); ok {
		t.Error("staged release reached the live book")
	}
}

// Discarding a staged rebalance must leave even a reused order ID and both
// indexes of its executions as they were (ADR 0017).
func TestStageReleasesIsolatesReportsOnAnExistingOrder(t *testing.T) {
	at := time.Date(2025, 2, 3, 21, 0, 0, 0, time.UTC)
	order := event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: "tw-1", InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 10}
	first := event.TargetWeightFillPayload{AccountID: "ira", ClientOrderID: "tw-1", FillID: "f1", InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: 2, Price: 10, FilledAt: at}
	live := event.NewOrderReports()
	live.Release(order)
	if _, _, err := live.Fill(first); err != nil {
		t.Fatal(err)
	}

	staged := live.StageReleases()
	staged.Release(order)
	if _, seen, err := staged.CheckFill(first); err != nil || !seen {
		t.Fatalf("staged book lost the first execution: redelivery %v, %v", seen, err)
	}
	second := first
	second.FillID = "f2"
	if _, seen, err := staged.Fill(second); err != nil || seen {
		t.Fatalf("staged second execution: redelivery %v, %v", seen, err)
	}
	canceled := event.LimitOrderLifecyclePayload{AccountID: "ira", ClientOrderID: "tw-1", InstrumentID: "AAA", Side: event.OrderSideBuy,
		Status: event.OrderLifecycleStatusCanceled, Quantity: 9, LimitPrice: 10, OccurredAt: at, OrderID: "7"}
	if o, err := staged.Lifecycle(canceled); err != nil || !o.Terminal || o.Filled != 4 || len(o.Fills) != 2 {
		t.Fatalf("staged cancellation: %+v, %v", o, err)
	}
	if o, ok := live.Order("tw-1"); !ok || o.Terminal || o.Filled != 2 || len(o.Fills) != 1 || o.Fills["f1"] != first {
		t.Errorf("live order changed: %+v", o)
	}
	if _, seen, err := live.CheckFill(second); err != nil || seen {
		t.Errorf("live book must still accept the second execution as new: redelivery %v, %v", seen, err)
	}
}

// TestOrderReportsReadsAReportAsTheMomentumRunDoes: the one rule by which a
// run that reads fills reads the venue's reports on its released orders. A
// report naming no released order is ErrNotReleased; one that does not
// describe the order, takes it past its quantity in total, reuses a fill id
// for another execution, or arrives once the order is terminal is refused;
// the same execution again is a redelivery that changes nothing.
func TestOrderReportsReadsAReportAsTheMomentumRunDoes(t *testing.T) {
	at := time.Date(2025, 2, 3, 21, 0, 0, 0, time.UTC)
	released := event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: "tw-1", InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 10}
	fill := func(id string, quantity int64) event.TargetWeightFillPayload {
		return event.TargetWeightFillPayload{AccountID: "ira", ClientOrderID: "tw-1", FillID: id, InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: quantity, Price: 10, FilledAt: at}
	}
	lifecycle := event.LimitOrderLifecyclePayload{AccountID: "ira", ClientOrderID: "tw-1", OrderID: "7", InstrumentID: "AAA", Side: event.OrderSideBuy,
		Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 10 + 1e-9, OccurredAt: at}
	refused := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v, want one mentioning %q", err, want)
		}
	}

	r := event.NewOrderReports()
	r.Release(released)
	again := released
	again.Quantity = 5
	r.Release(again)
	if o, ok := r.Order("tw-1"); !ok || o.Released.Quantity != 9 {
		t.Fatalf("order %+v, want its first release kept", o)
	}
	if _, err := r.Lifecycle(lifecycle); err != nil {
		t.Fatalf("a lifecycle report that describes the order: %v", err)
	}
	other := lifecycle
	other.ClientOrderID = "tw-other"
	if _, err := r.Lifecycle(other); !errors.Is(err, event.ErrNotReleased) {
		t.Errorf("a report naming no released order: %v, want ErrNotReleased", err)
	}
	moved := lifecycle
	moved.Quantity++
	_, err := r.Lifecycle(moved)
	refused(err, "as released")
	sold := fill("f0", 1)
	sold.Side = event.OrderSideSell
	_, _, err = r.Fill(sold)
	refused(err, "describes")
	_, _, err = r.Fill(fill("f0", 10))
	refused(err, "past its")

	if o, redelivery, err := r.Fill(fill("f1", 5)); err != nil || redelivery || o.Filled != 5 || o.Terminal {
		t.Fatalf("first fill: %+v %v %v", o, redelivery, err)
	}
	if _, redelivery, err := r.Fill(fill("f1", 5)); err != nil || !redelivery {
		t.Errorf("the same execution again: redelivery %v, %v; want a redelivery", redelivery, err)
	}
	_, _, err = r.Fill(fill("f1", 1))
	refused(err, "reuses fill id")
	_, _, err = r.Fill(fill("f2", 5))
	refused(err, "past its")
	o, _, err := r.Fill(fill("f3", 4))
	if err != nil || !o.Terminal || len(o.Fills) != 2 {
		t.Fatalf("the fill that completes it: %+v %v, want it terminal with two fills", o, err)
	}
	_, err = r.Lifecycle(lifecycle)
	refused(err, "already terminal")
	_, _, err = r.Fill(fill("f4", 1))
	refused(err, "already terminal")

	r.Release(event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: "tw-2", InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 10})
	r.Release(event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: "tw-0", InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: 1, LimitPrice: 10})
	if got := r.Working(); !slices.Equal(got, []string{"tw-0", "tw-2"}) {
		t.Errorf("working %v, want the orders not terminal, sorted", got)
	}
	cancelled := lifecycle
	cancelled.ClientOrderID, cancelled.Status, cancelled.LimitPrice = "tw-2", event.OrderLifecycleStatusCanceled, 10
	if o, err := r.Lifecycle(cancelled); err != nil || !o.Terminal {
		t.Errorf("a cancellation: %+v %v, want the order terminal", o, err)
	}
}

// TestOrderReportsRefusesAFillPastTheOrderWhateverItsSize: a fill quantity
// so large that the order's filled total would wrap past int64 is still
// past the order, never read as a fill within it.
func TestOrderReportsRefusesAFillPastTheOrderWhateverItsSize(t *testing.T) {
	at := time.Date(2025, 2, 3, 21, 0, 0, 0, time.UTC)
	r := event.NewOrderReports()
	r.Release(event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: "tw-1", InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 10})
	fill := func(id string, quantity int64) event.TargetWeightFillPayload {
		return event.TargetWeightFillPayload{AccountID: "ira", ClientOrderID: "tw-1", FillID: id, InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: quantity, Price: 10, FilledAt: at}
	}
	if _, _, err := r.Fill(fill("f1", 5)); err != nil {
		t.Fatalf("first fill: %v", err)
	}
	if _, _, err := r.Fill(fill("f2", math.MaxInt64)); err == nil || !strings.Contains(err.Error(), "past its") {
		t.Fatalf("a fill of MaxInt64 shares on a part-filled order: %v, want it refused as past the order", err)
	}
	if o, _ := r.Order("tw-1"); o.Filled != 5 || o.Terminal {
		t.Errorf("order %+v, want it left at 5 filled and working", o)
	}
}

// adapterRecord is one input as the IBKR adapter's paper sender journals it
// (adapter/ibkr/reports.py): its event type, schema version and payload.
type adapterRecord struct {
	EventType     string          `json:"event_type"`
	SchemaVersion uint32          `json:"schema_version"`
	Payload       json.RawMessage `json:"payload"`
}

// readAdapterFile decodes one of the IBKR adapter's test files, refusing a
// field the engine does not know.
func readAdapterFile(t *testing.T, name string, into any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "adapter", "ibkr", "tests", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	strict(t, name, raw, into)
}

func strict(t *testing.T, name string, raw []byte, into any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// TestTheIBKRAdaptersPaperReportsAreReadByOrderReports is the contract with
// the IBKR adapter's paper sender: its test sends the released order in
// paper_released.json to the fake gateway and journals exactly the records
// in each reports file, and the engine reads every one of them by the rule
// it reads a venue's reports by (OrderReports), at the versions it reads a
// venue's reports at (lifecycle version 2, fill version 5), to the order's
// end: filled in two executions, or refused by IBKR.
func TestTheIBKRAdaptersPaperReportsAreReadByOrderReports(t *testing.T) {
	var released event.OrderReleasedPayload
	readAdapterFile(t, "paper_released.json", &released)
	if err := released.ValidateSchema(released.SchemaVersion()); err != nil {
		t.Fatal(err)
	}
	if released.Mode != event.TradingModePaper || !released.Send || !strings.HasPrefix(released.AccountID, event.PaperAccountPrefix) {
		t.Fatalf("released %+v, want a paper release to send to a paper account", released)
	}
	for _, tc := range []struct {
		file             string
		lifecycles       int
		fills            int
		filled           int64
		finalStatusWants string
	}{
		{"paper_reports.json", 1, 2, released.Quantity, event.OrderLifecycleStatusSubmitted},
		{"paper_rejected.json", 1, 0, 0, event.OrderLifecycleStatusInvalid},
	} {
		t.Run(tc.file, func(t *testing.T) {
			var records []adapterRecord
			readAdapterFile(t, tc.file, &records)
			r := event.NewOrderReports()
			r.Release(released)
			var lifecycles, fills int
			var last string
			for i, rec := range records {
				switch rec.EventType {
				case event.OrderLifecycleEventType:
					var p event.LimitOrderLifecyclePayload
					strict(t, tc.file, rec.Payload, &p)
					if rec.SchemaVersion != event.OrderLifecycleLimitVersion || p.SchemaVersion() != rec.SchemaVersion {
						t.Fatalf("record %d: lifecycle at version %d, want a venue's report at %d", i, rec.SchemaVersion, event.OrderLifecycleLimitVersion)
					}
					if err := p.ValidateSchema(rec.SchemaVersion); err != nil {
						t.Fatalf("record %d: %v", i, err)
					}
					if _, err := r.Lifecycle(p); err != nil {
						t.Fatalf("record %d: OrderReports refused the lifecycle report: %v", i, err)
					}
					lifecycles++
					last = p.Status
				case event.FillEventType:
					var p event.TargetWeightFillPayload
					strict(t, tc.file, rec.Payload, &p)
					if rec.SchemaVersion != event.FillTargetWeightVersion {
						t.Fatalf("record %d: fill at version %d, want %d", i, rec.SchemaVersion, event.FillTargetWeightVersion)
					}
					if err := p.Validate(); err != nil {
						t.Fatalf("record %d: %v", i, err)
					}
					if _, redelivery, err := r.Fill(p); err != nil || redelivery {
						t.Fatalf("record %d: OrderReports read the fill as redelivery %v, err %v", i, redelivery, err)
					}
					fills++
				default:
					t.Fatalf("record %d: event type %q is neither a lifecycle report nor a fill", i, rec.EventType)
				}
			}
			o, _ := r.Order(released.ClientOrderID)
			if lifecycles != tc.lifecycles || fills != tc.fills || o.Filled != tc.filled || !o.Terminal || last != tc.finalStatusWants {
				t.Errorf("%d lifecycle reports (last %q), %d fills, %d filled, terminal %v; want %d (last %q), %d, %d, terminal",
					lifecycles, last, fills, o.Filled, o.Terminal, tc.lifecycles, tc.finalStatusWants, tc.fills, tc.filled)
			}
		})
	}
}

// TestOrderReportsClearsExactlyTheOrdersNotTerminal: the owner's clearance
// is read by the same rule as the venue's reports, so the engine and the
// reporter agree on which orders it made terminal. It is refused unless an
// order is working and it is for their account, names their rebalance and
// every one of them not terminal, exactly; once read, each is terminal, and
// a later venue report on one is refused as on a terminal order (ADR 0026,
// point 5; ADR 0019, "Alerting").
func TestOrderReportsClearsExactlyTheOrdersNotTerminal(t *testing.T) {
	at := time.Date(2025, 2, 3, 21, 0, 0, 0, time.UTC)
	order := func(id string) event.OrderReleasedPayload {
		return event.OrderReleasedPayload{AccountID: "ira", Tag: "decision", ClientOrderID: id, InstrumentID: "AAA", Side: event.OrderSideSell, Quantity: 9, LimitPrice: 10}
	}
	cleared := func(account, decision string, ids ...string) event.RebalanceClearedPayload {
		return event.RebalanceClearedPayload{AccountID: account, AsOf: at, DecisionID: decision, ClientOrderIDs: ids, Operator: "owner", Detail: "cancelled"}
	}
	r := event.NewOrderReports()
	if err := r.Clear(cleared("ira", "decision", "tw-1")); err == nil || !strings.Contains(err.Error(), "no rebalance is in progress") {
		t.Errorf("a clearance with nothing working: %v, want it refused", err)
	}
	r.Release(order("tw-1"))
	r.Release(order("tw-2"))
	for want, p := range map[string]event.RebalanceClearedPayload{
		"is for account":                        cleared("joint", "decision", "tw-1", "tw-2"),
		"the rebalance in progress is decision": cleared("ira", "other", "tw-1", "tw-2"),
		"name exactly":                          cleared("ira", "decision", "tw-1"),
	} {
		if err := r.Clear(p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("clearance %+v: %v, want it refused mentioning %q", p, err, want)
		}
	}
	if got := r.Working(); !slices.Equal(got, []string{"tw-1", "tw-2"}) {
		t.Fatalf("working %v after refused clearances, want both orders", got)
	}
	if err := r.Clear(cleared("ira", "decision", "tw-1", "tw-2")); err != nil {
		t.Fatalf("the clearance naming every order working: %v", err)
	}
	if got := r.Working(); len(got) != 0 {
		t.Errorf("working %v after the clearance, want none", got)
	}
	late := event.LimitOrderLifecyclePayload{AccountID: "ira", ClientOrderID: "tw-1", OrderID: "7", InstrumentID: "AAA", Side: event.OrderSideSell,
		Status: event.OrderLifecycleStatusCanceled, Quantity: 9, LimitPrice: 10, OccurredAt: at}
	if _, err := r.Lifecycle(late); err == nil || !strings.Contains(err.Error(), "already terminal") {
		t.Errorf("a venue report on a cleared order: %v, want it refused as on a terminal order", err)
	}
}

// TestAPaperOrderTheAdapterNeverSentIsWorkingUntilTheOwnersClearance is the
// engine's side of an order the IBKR adapter's sender refused for good and
// the owner settled as never sent: the adapter journals nothing for it, as
// paper never records a synthetic terminal report (ADR 0026, point 3,
// "Mode"), so the release in paper_released.json stays working, which
// withholds the next rebalance (ADR 0026, point 5), until the owner's
// clearance naming its rebalance and the order ends it.
func TestAPaperOrderTheAdapterNeverSentIsWorkingUntilTheOwnersClearance(t *testing.T) {
	var released event.OrderReleasedPayload
	readAdapterFile(t, "paper_released.json", &released)
	r := event.NewOrderReports()
	r.Release(released)
	if got := r.Working(); !slices.Equal(got, []string{released.ClientOrderID}) {
		t.Fatalf("working %v with no venue report, want the release %s", got, released.ClientOrderID)
	}
	if err := r.Clear(event.RebalanceClearedPayload{AccountID: released.AccountID, AsOf: time.Date(2026, 10, 17, 20, 0, 0, 0, time.UTC),
		DecisionID: released.Tag, ClientOrderIDs: []string{released.ClientOrderID}, Operator: "owner",
		Detail: "never sent: refused as stale by the adapter, settled with relay.py resolve --never-sent"}); err != nil {
		t.Fatalf("the owner's clearance of the never-sent order: %v", err)
	}
	if o, _ := r.Order(released.ClientOrderID); !o.Terminal || o.Filled != 0 || len(r.Working()) != 0 {
		t.Errorf("order %+v, working %v after the clearance; want it ended unfilled and nothing working", o, r.Working())
	}
}

// TestOrderReportsRetiresOnlyAnOrderNoVenueReceived: the adapter's or the
// owner's retirement of a released order ends it as terminal, but only for
// an order no venue has said anything of: one a lifecycle report or a fill
// named reached the venue, so it is not an order the adapter never sent
// (the owner's decision of 2026-10-22; ADR 0026, point 2, "Boost", amended
// 2026-10-22). A retirement naming no released order is ErrNotReleased, and
// one that does not describe the order, or arrives once it is terminal, is
// refused. A venue's later report on a retired order is refused as on any
// terminal order.
func TestOrderReportsRetiresOnlyAnOrderNoVenueReceived(t *testing.T) {
	at := time.Date(2025, 2, 3, 21, 0, 0, 0, time.UTC)
	release := func(id string) event.OrderReleasedPayload {
		return event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: id, InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 10}
	}
	retire := func(id string) event.OrderRetiredPayload {
		return event.OrderRetiredPayload{AccountID: "ira", ClientOrderID: id, InstrumentID: "AAA", Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 10,
			Reason: event.OrderRetiredSessionOver, Detail: "released for an earlier session", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
	}
	r := event.NewOrderReports()
	for _, id := range []string{"tw-1", "tw-2", "tw-3", "tw-4"} {
		r.Release(release(id))
	}
	o, err := r.Retire(retire("tw-1"))
	if err != nil || !o.Terminal || o.Filled != 0 {
		t.Fatalf("the retirement of an order no venue named: %+v %v, want it terminal with nothing filled", o, err)
	}
	if got := r.Working(); !slices.Equal(got, []string{"tw-2", "tw-3", "tw-4"}) {
		t.Errorf("working %v, want the retired order gone", got)
	}
	lifecycle := event.LimitOrderLifecyclePayload{AccountID: "ira", ClientOrderID: "tw-1", OrderID: "7", InstrumentID: "AAA", Side: event.OrderSideBuy,
		Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 10, OccurredAt: at}
	if _, err := r.Lifecycle(lifecycle); err == nil || !strings.Contains(err.Error(), "already terminal") {
		t.Errorf("a venue report on the retired order: %v, want it refused as on a terminal order", err)
	}
	if _, err := r.Retire(retire("tw-1")); err == nil || !strings.Contains(err.Error(), "already terminal") {
		t.Errorf("a second retirement: %v, want it refused", err)
	}

	lifecycle.ClientOrderID = "tw-2"
	if _, err := r.Lifecycle(lifecycle); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retire(retire("tw-2")); err == nil || !strings.Contains(err.Error(), "venue") {
		t.Errorf("the retirement of an order the venue acknowledged: %v, want it refused", err)
	}
	if _, _, err := r.Fill(event.TargetWeightFillPayload{AccountID: "ira", ClientOrderID: "tw-3", FillID: "f1", InstrumentID: "AAA",
		Side: event.OrderSideBuy, Quantity: 2, Price: 10, FilledAt: at}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Retire(retire("tw-3")); err == nil || !strings.Contains(err.Error(), "venue") {
		t.Errorf("the retirement of an order the venue filled: %v, want it refused", err)
	}
	moved := retire("tw-4")
	moved.Quantity = 8
	if _, err := r.Retire(moved); err == nil || !strings.Contains(err.Error(), "as released") {
		t.Errorf("a retirement that does not describe the order: %v, want it refused", err)
	}
	if _, err := r.Retire(retire("tw-9")); !errors.Is(err, event.ErrNotReleased) {
		t.Errorf("a retirement naming no released order: %v, want ErrNotReleased", err)
	}
	if got := r.Working(); !slices.Equal(got, []string{"tw-2", "tw-3", "tw-4"}) {
		t.Errorf("working %v, want every refused retirement to change nothing", got)
	}
}

// TestTheIBKRAdaptersRetirementIsReadByOrderReports is the contract with
// the IBKR adapter's relay: its test asks again, a session later, for the
// input that released the order in paper_released.json, and the relay
// retires the order, its session over, recording exactly the input in
// paper_retired.json. The engine reads it at the version it reads one at,
// by the shared report rule, and the order ends with nothing filled (the
// owner's decision of 2026-10-22).
func TestTheIBKRAdaptersRetirementIsReadByOrderReports(t *testing.T) {
	var released event.OrderReleasedPayload
	readAdapterFile(t, "paper_released.json", &released)
	var records []adapterRecord
	readAdapterFile(t, "paper_retired.json", &records)
	if len(records) != 1 || records[0].EventType != event.OrderRetiredEventType || records[0].SchemaVersion != event.OrderRetiredSchemaVersion {
		t.Fatalf("records %+v, want one %s at version %d", records, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion)
	}
	var p event.OrderRetiredPayload
	strict(t, "paper_retired.json", records[0].Payload, &p)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.Reason != event.OrderRetiredSessionOver || p.RetiredBy != event.OrderRetiredByAdapter {
		t.Errorf("retired for %q by %q, want the session over, by the adapter", p.Reason, p.RetiredBy)
	}
	r := event.NewOrderReports()
	r.Release(released)
	o, err := r.Retire(p)
	if err != nil || !o.Terminal || o.Filled != 0 {
		t.Fatalf("the retirement: %+v %v, want the order terminal with nothing filled", o, err)
	}
}

func TestReplayListingsChecksWholeSnapshotBeforeLearning(t *testing.T) {
	var history event.ListingHistory
	book := event.NewOrderReports()
	for _, id := range []string{"a", "b", "retired"} {
		book.Release(event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: id, InstrumentID: "AAA", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 10})
	}
	retired, _ := book.Order("retired")
	retired.Retired = true
	listed := func(client, venue string) event.BrokerOrder {
		return event.BrokerOrder{ClientOrderID: client, BrokerOrderID: venue, InstrumentID: "AAA", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 5}
	}
	replay := func(n int, rows ...event.BrokerOrder) {
		p := event.BrokerSnapshotPayload{AccountID: "ira", AsOf: twSession.Add(time.Duration(n) * time.Minute), NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}, OpenOrders: rows}
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		history.ReadListings(event.Envelope{ID: "broker", SchemaVersion: event.BrokerSnapshotSchemaVersion, Payload: data}, "ira", book)
	}
	history.ReadListings(event.Envelope{}, "ira", book)
	history.Remember("a", "")
	replay(1, listed("a", "v1"), listed("a", "v2"), listed("foreign", "v3"))
	a, _ := book.Order("a")
	b, _ := book.Order("b")
	if !a.Venue || b.Venue {
		t.Fatal("first listing must name only a")
	}
	replay(1, listed("b", "v3"))
	replay(2, listed("b", "v1"))
	replay(2, listed("b", "v2"))
	replay(2, listed("b", "v3"), listed("retired", "v4"))
	if b.Venue {
		t.Fatal("a refused snapshot named b")
	}
	replay(2, listed("b", "v3"))
	if !b.Venue {
		t.Fatal("refusals consumed the timestamp or foreign echo claimed the venue")
	}
}

// A listing replay accepts only a snapshot the engine would accept under the
// account's quantity policy, read from the log's configuration input (ADR
// 0026, D7-F): one the engine refused is journalled unmarked.
func TestReplayListingsFollowsTheAccountsQuantityPolicy(t *testing.T) {
	config := func(shares string) event.Envelope {
		data, err := json.Marshal(map[string]any{"execution": map[string]any{"share_quantity": shares}})
		if err != nil {
			t.Fatal(err)
		}
		return event.Envelope{ID: "config", Type: event.TargetWeightConfigurationEventType, Payload: data}
	}
	snapshot := func(scale int64, held int64) event.Envelope {
		version := event.BrokerSnapshotSchemaVersion
		if scale != 0 {
			version = event.BrokerSnapshotFractionalVersion
		}
		p := event.BrokerSnapshotPayload{AccountID: "ira", AsOf: twSession.Add(time.Minute), NetLiquidation: 10000, ExcessLiquidity: 10000, QuantityScale: scale,
			Positions:  []event.BrokerPosition{{InstrumentID: "BBB", Quantity: held}},
			OpenOrders: []event.BrokerOrder{{ClientOrderID: "a", BrokerOrderID: "v1", InstrumentID: "AAA", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 5}}}
		if scale != 0 {
			p.ReadAt, p.NotAsOfClose, p.ReadNetLiquidation = p.AsOf, "read during the session", p.NetLiquidation
		}
		if err := p.ValidateSchema(version); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return event.Envelope{ID: "broker", Type: event.BrokerSnapshotEventType, SchemaVersion: version, Payload: data}
	}
	for _, c := range []struct {
		name, shares string
		scale, held  int64
		listed       bool
	}{
		{"whole-share account, fractional snapshot", "", event.FractionalQuantityScale, 10000, false},
		{"fractional account, negative whole-share holding", event.ShareQuantityFractional, 0, -1, false},
		{"fractional account, whole-share overflow", event.ShareQuantityFractional, 0, math.MaxInt64 / 1000, false},
		{"fractional account, whole-share upcast", event.ShareQuantityFractional, 0, 3, true},
		{"whole-share account, whole-share snapshot", "", 0, 3, true},
		{"no configuration read, fractional snapshot", "none", event.FractionalQuantityScale, 10000, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var history event.ListingHistory
			book := event.NewOrderReports()
			book.Release(event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: "a", InstrumentID: "AAA", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 10})
			if c.shares != "none" {
				history.ReadListings(config(c.shares), "ira", book)
			}
			history.ReadListings(snapshot(c.scale, c.held), "ira", book)
			if a, _ := book.Order("a"); a.Venue != c.listed {
				t.Fatalf("listed %v, want %v", a.Venue, c.listed)
			}
		})
	}
}

func TestBrokerSnapshotConvertsToRefusesAnOpenOrderThatCannotUpcast(t *testing.T) {
	p := event.BrokerSnapshotPayload{OpenOrders: []event.BrokerOrder{{RemainingQuantity: math.MaxInt64/event.FractionalQuantityScale + 1}}}
	if p.ConvertsTo(event.FractionalQuantityScale) {
		t.Fatal("an open order beyond four-place shares cannot be upcast")
	}
	p.OpenOrders[0].RemainingQuantity = 1
	if !p.ConvertsTo(event.FractionalQuantityScale) || p.ConvertsTo(7) {
		t.Fatal("whole shares upcast to D7-F's ticks only")
	}
}

func TestRestoreBoostDistinguishesOwnersFromListingClaims(t *testing.T) {
	var h event.ListingHistory
	b := event.BoostFigures{
		InstrumentID:   "SPY",
		RejectedInARow: []event.BoostRejectedOrder{{ClientOrderID: "rejected", VenueOrderID: "v1"}},
		VenueEchoes:    []event.BoostVenueEcho{{ClientOrderID: "sell", VenueOrderID: "v2"}},
	}
	orders := []event.BoostWatchedOrder{{}, {ClientOrderID: "sell", Side: event.OrderSideSell}}
	early := []event.BrokerOrder{
		{BrokerOrderID: "external"},
		{ClientOrderID: "unknown", BrokerOrderID: "other"},
		{ClientOrderID: "sell", BrokerOrderID: "wrong-side", InstrumentID: "SPY", Side: event.OrderSideBuy},
		{ClientOrderID: "sell", BrokerOrderID: "first", InstrumentID: "SPY", Side: event.OrderSideSell},
		{ClientOrderID: "sell", BrokerOrderID: "later", InstrumentID: "SPY", Side: event.OrderSideSell},
	}
	if !h.RestoreBoost(b, orders, early) {
		t.Fatal("compatible listings refused")
	}
	if !h.AcceptsVenue("sell", "first") || h.AcceptsVenue("sell", "later") || h.AcceptsVenue("sell", "wrong-side") {
		t.Error("only the first matching listing should establish the sell's venue")
	}
	for _, venue := range []string{"v1", "v2", "first", "later", "wrong-side"} {
		if h.AcceptsVenue("another", venue) {
			t.Errorf("another order could claim %s", venue)
		}
	}
	for _, venue := range []string{"external", "other"} {
		if !h.AcceptsVenue("another", venue) {
			t.Errorf("unrelated listing reserved %s", venue)
		}
	}
}

func TestRestoreBoostRejectsConflictsAtomically(t *testing.T) {
	for _, conflict := range []string{"retired", "cleared", "listed owner", "echo against decision", "echo against history", "changed venue"} {
		t.Run(conflict, func(t *testing.T) {
			var h event.ListingHistory
			h.Remember("prior", "old")
			b := event.BoostFigures{InstrumentID: "SPY"}
			orders := []event.BoostWatchedOrder{{ClientOrderID: "new", VenueOrderID: "reserved", Side: event.OrderSideSell}}
			row := event.BrokerOrder{ClientOrderID: "listed", BrokerOrderID: "reserved", InstrumentID: "SPY", Side: event.OrderSideSell}
			var early []event.BrokerOrder
			switch conflict {
			case "retired":
				b.RetiredOrders = []event.BoostRetiredOrder{{ClientOrderID: row.ClientOrderID}}
				early = append(early, row)
			case "cleared":
				b.ClearedOrders = []event.BoostUndecidedOrder{{ClientOrderID: row.ClientOrderID}}
				early = append(early, row)
			case "listed owner", "echo against decision", "echo against history":
				orders = append(orders, event.BoostWatchedOrder{ClientOrderID: row.ClientOrderID, Side: row.Side})
				if conflict != "listed owner" {
					row.Side = event.OrderSideBuy
				}
				if conflict == "echo against history" {
					row.BrokerOrderID = "old"
				}
				early = append(early, row)
			case "changed venue":
				orders = append(orders, event.BoostWatchedOrder{ClientOrderID: "prior", VenueOrderID: "changed"})
			}
			if h.RestoreBoost(b, orders, early) {
				t.Fatal("accepted contradictory decision")
			}
			if !h.AcceptsVenue("prior", "old") || h.AcceptsVenue("another", "old") || !h.AcceptsVenue("another", "reserved") {
				t.Error("refused decision changed the listing history")
			}
		})
	}
}
