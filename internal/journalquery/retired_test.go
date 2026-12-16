package journalquery_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// retiredPayload is the adapter's retirement of sell order c1 of account I,
// whose session was over before it could be sent.
func retiredPayload(quantity, scale int64, when time.Time) event.OrderRetiredPayload {
	return event.OrderRetiredPayload{AccountID: "I", ClientOrderID: "c1", InstrumentID: "AAA", Side: event.OrderSideSell,
		Quantity: quantity, QuantityScale: scale, LimitPrice: 2.5, Reason: event.OrderRetiredSessionOver,
		Detail: "released for an earlier session", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: when}
}

func retiredRec(p event.OrderRetiredPayload) rec {
	return rec{journal.KindInput, event.OrderRetiredEventType, p.SchemaVersion(), p.RetiredAt, p}
}

// TestARetiredOrderIsListedAfterItsRelease: an order the adapter retired
// without sending shows the retirement after its release, with the order's
// client order ID, the recorded reason, who retired it, when and why (ADR
// 0026, point 2, "Boost", amended 2026-10-22), in whole shares and fractions.
func TestARetiredOrderIsListedAfterItsRelease(t *testing.T) {
	d, next := at(time.March, 2), at(time.March, 3)
	for name, tt := range map[string]struct {
		quantity, scale int64
		byOwner         bool
		shares, note    string
	}{
		"by the adapter, whole shares": {5, 0, false, "5", "c1: session over, by adapter at 2026-03-03T21:00:00Z: released for an earlier session"},
		"by the owner, fractional":     {72500, event.FractionalQuantityScale, true, "7.25", "c1: owner retired, by owner at 2026-03-03T21:00:00Z: no contract ID"},
	} {
		t.Run(name, func(t *testing.T) {
			released := event.OrderReleasedPayload{AccountID: "I", ClientOrderID: "c1", PlanID: "p", Tag: "t", InstrumentID: "AAA", Side: "sell",
				Quantity: tt.quantity, QuantityScale: tt.scale, LimitPrice: 2.5, Mode: "paper", Send: true, Figures: cashFigures}
			p := retiredPayload(tt.quantity, tt.scale, next)
			if tt.byOwner {
				p.Reason, p.RetiredBy, p.Detail = event.OrderRetiredByOwnerReason, "owner", "no contract ID"
			}
			js := []journalquery.Journal{load(t, "j", build(t, rec{journal.KindInput, "other.thing", 1, d, 1},
				dec(event.OrderReleasedEventType, released.SchemaVersion(), d, released), retiredRec(p)))}
			o, err := journalquery.Orders(js, journalquery.Filter{})
			if err != nil || len(o.Rows) != 2 || cell(o, 0, "event") != "released" {
				t.Fatalf("orders: %v %+v", err, o.Rows)
			}
			for column, want := range map[string]string{"seq": "3", "time": "2026-03-03", "account": "I", "instrument": "AAA",
				"event": "retired", "side": "sell", "quantity": tt.shares, "price": "2.50", "note": tt.note} {
				if got := cell(o, 1, column); got != want {
					t.Errorf("%s = %q, want %q", column, got, want)
				}
			}
			for other, f := range map[string]journalquery.Filter{"instrument": {Instrument: "BBB"}, "account": {Account: "J"}} {
				if o, err := journalquery.Orders(js, f); err != nil || len(o.Rows) != 0 {
					t.Errorf("another %s: %v %v", other, err, o.Rows)
				}
			}
		})
	}
}

// TestAnUnreadableRetirementIsRefusedByRecord: a retirement at a version this
// build does not know, one whose units are not its version's, and one that
// does not validate are errors naming the record, never passed over (ADR 0015).
func TestAnUnreadableRetirementIsRefusedByRecord(t *testing.T) {
	d := at(time.March, 2)
	good, invalid, fractional := retiredPayload(5, 0, d), retiredPayload(5, 0, d), retiredPayload(72500, event.FractionalQuantityScale, d)
	invalid.Reason = "expired"
	for name, tt := range map[string]struct {
		version uint32
		payload any
		want    string
	}{
		"an unknown version":        {event.OrderRetiredFractionalVersion + 1, fractional, "does not read"},
		"fractions at version 1":    {event.OrderRetiredSchemaVersion, fractional, event.OrderRetiredEventType},
		"whole shares at version 2": {event.OrderRetiredFractionalVersion, good, event.OrderRetiredEventType},
		"an unknown reason":         {event.OrderRetiredSchemaVersion, invalid, "invalid order retired payload"},
		"not an object":             {event.OrderRetiredSchemaVersion, 1, "decode " + event.OrderRetiredEventType},
	} {
		js := []journalquery.Journal{load(t, "j", build(t, rec{journal.KindInput, "other.thing", 1, d, 1},
			rec{journal.KindInput, event.OrderRetiredEventType, tt.version, d, tt.payload}))}
		if _, err := journalquery.Orders(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "j: record 2: ") || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error %v, want record 2 refused with %q", name, err, tt.want)
		}
	}
}

// TestARetirementDeclaresTheAccountScale: a retirement states the order's
// share units as every order record does, so a whole-share one after
// fractional units is refused, and a fractional one shows its account's TOTAL
// (ADR 0026, D7-F).
func TestARetirementDeclaresTheAccountScale(t *testing.T) {
	d := at(time.March, 2)
	mixed := []journalquery.Journal{load(t, "mixed", build(t, scaledSnapshot("I", 50000, event.FractionalQuantityScale, d), retiredRec(retiredPayload(5, 0, d))))}
	if _, err := journalquery.Totals(mixed, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "mixed quantity scales") {
		t.Errorf("a whole-share retirement after fractional units: %v", err)
	}
	alone := []journalquery.Journal{load(t, "alone", build(t, retiredRec(retiredPayload(72500, event.FractionalQuantityScale, d))))}
	tot, err := journalquery.Totals(alone, journalquery.Filter{Instrument: "AAA"})
	if err != nil || len(tot.Rows) != 1 || strings.Join(tot.Rows[0], " ") != "I TOTAL all 0 0 0 0.00" {
		t.Errorf("totals: %v %v", err, tot.Rows)
	}
}

// TestARetirementShowsTheAccountCountsTheBrokersShares: only a target-weight
// run's order is retired, so a split converts the account's holding at its
// ratio (ADR 0026; ADR 0019).
func TestARetirementShowsTheAccountCountsTheBrokersShares(t *testing.T) {
	js := []journalquery.Journal{load(t, "j", build(t,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		retiredRec(retiredPayload(5, 0, at(time.March, 2))),
		split("AAA", 0, at(time.March, 3)),
	))}
	pos, err := journalquery.Positions(js, journalquery.Filter{})
	if err != nil || len(pos.Rows) != 1 || cell(pos, 0, "kind") != "split" || cell(pos, 0, "position") != "15" {
		t.Errorf("positions: %v %v", err, pos.Rows)
	}
}
