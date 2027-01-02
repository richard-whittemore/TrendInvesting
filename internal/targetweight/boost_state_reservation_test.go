package targetweight

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// TestBoostReservationAfterRelease pins the working-sell entry a later
// accepted account snapshot states for an open or owner-cleared sell, and the
// refusals for every history the bounded rule does not cover (ADR 0030 §2,
// working sells; docs/manual/engine.md, "Account state in tests").
func TestBoostReservationAfterRelease(t *testing.T) {
	sellEntry := func(r *laterRun, quantity int64, snapshot string) []event.StateWorkingSell {
		return []event.StateWorkingSell{{InstrumentID: "SPY", Quantity: new(quantity), ListingIDs: []string{},
			ClientOrderIDs: []string{paperSell.want(r).ClientOrderID}, SnapshotID: new(snapshot)}}
	}
	t.Run("snapshot/open", func(t *testing.T) {
		r := paperSell.committed(t)
		in := orderReport(t, r, "snapshot_while_selling")
		s, reason := r.commitBook(t, in)
		if reason != "" || !reflect.DeepEqual(s.WorkingSells, sellEntry(r, 22, in.ID)) {
			t.Fatalf("working sells %s: %+v", reason, s.WorkingSells)
		}
		if r.gate.PendingSells("SPY") != 22 {
			t.Fatal("gate reservation moved")
		}
		t.Run("replay", func(t *testing.T) { paperSell.resume(t, r.log.Bytes()) })
		t.Run("zero_again", func(t *testing.T) {
			next := editSnapshot(t, in, func(p *event.AccountCashSnapshotPayload) { p.AsOf = p.AsOf.Add(time.Hour) })
			next.ID, next.Sequence = "s3:account.snapshot", 8
			s, reason := r.commitBook(t, next)
			if reason != "" || !reflect.DeepEqual(s.WorkingSells, sellEntry(r, 22, next.ID)) {
				t.Fatalf("working sells %s: %+v", reason, s.WorkingSells)
			}
		})
	})
	t.Run("snapshot/holding_changed", func(t *testing.T) {
		r := paperSell.committed(t)
		in := editSnapshot(t, orderReport(t, r, "snapshot_while_selling"), func(p *event.AccountCashSnapshotPayload) {
			p.Positions[0].Quantity--
			p.TotalCash += 100
		})
		// The gate already raises an incident for a holding change with no
		// fill; the unit case "holding" pins the rule's own refusal.
		failOrder(t, r, in, "cannot state a Boost incident", nil)
	})
	t.Run("snapshot/refused", func(t *testing.T) {
		r := paperSell.committed(t)
		failOrder(t, r, orderReport(t, r, "refused_snapshot_while_selling"), "cannot change a stated Boost sell reservation", nil)
	})
	t.Run("snapshot/after_clearance", func(t *testing.T) {
		r := paperSell.committed(t)
		o := paperSell.want(r)
		clearance := clearanceInput(t, r, o)
		clearance.Sequence = 7
		if _, reason := r.commitBook(t, clearance); reason != "" {
			t.Fatal(reason)
		}
		in := orderReport(t, r, "snapshot_while_selling")
		in.Sequence = 8
		s, reason := r.commitBook(t, in)
		if reason != "" || !reflect.DeepEqual(s.WorkingSells, sellEntry(r, 22, in.ID)) {
			t.Fatalf("working sells %s: %+v", reason, s.WorkingSells)
		}
	})
	for _, kind := range []string{"venue_id", "acknowledged", "named", "ended", "other_instrument", "scale", "no_basis", "no_next_basis", "holding"} {
		t.Run("snapshot/refuse/"+kind, func(t *testing.T) {
			r := paperSell.committed(t)
			e := boostOrder{release: r.released[paperSell.want(r).ClientOrderID], state: paperSell.want(r)}
			basis := boostBasis{p: event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
				Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 120}}}}}
			prior, next := &basis, &basis
			switch kind {
			case "venue_id":
				e.state.VenueID = new("venue:1")
			case "acknowledged":
				e.state.FirstAcknowledgement = &event.StateAcknowledgement{}
			case "named":
				e.state.PossibleNamingInputIDs = []string{"status:1"}
			case "ended":
				e.state.End = &event.StateOrderEnd{Status: "canceled"}
			case "other_instrument":
				e.release.InstrumentID = "QQQ"
			case "scale":
				e.release.QuantityScale = 100
			case "no_basis":
				prior = nil
			case "no_next_basis":
				next = nil
			case "holding":
				changed := basis
				changed.p.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: 119}}
				next = &changed
			}
			l := boostOrders{h: r.Handler, entries: []boostOrder{e}}
			if _, err := l.reservation(prior, next); err == nil || !strings.Contains(err.Error(), "stops for a person") {
				t.Fatalf("reservation: %v", err)
			}
		})
	}
	t.Run("second_sell/unit_instrument_level", func(t *testing.T) {
		r := paperSell.committed(t)
		first := boostOrder{release: r.released[paperSell.want(r).ClientOrderID], state: paperSell.want(r)}
		second := first
		second.release.ClientOrderID, second.state.ClientOrderID, second.release.Quantity = "a-second", "a-second", 5
		bought := first
		bought.release.Side, bought.release.ClientOrderID = event.OrderSideBuy, "b-buy"
		basis := &boostBasis{in: event.Envelope{ID: "s1:account.snapshot"}, p: event.AccountCashSnapshotPayload{
			AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 120}}}}}
		l := boostOrders{h: r.Handler, entries: []boostOrder{first, bought, second}}
		got, err := l.reservation(basis, basis)
		want := event.StateWorkingSell{InstrumentID: "SPY", Quantity: new(int64(27)), ListingIDs: []string{},
			ClientOrderIDs: []string{"a-second", first.release.ClientOrderID}, SnapshotID: new("s1:account.snapshot")}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("reservation %v: %+v", err, got)
		}
	})
	// A no-reading alarm keeps the later-input refusal even with no margin
	// reading; the broker-view reservation is not stated (ADR 0030 §2).
	t.Run("broker/alarm_no_reading", func(t *testing.T) {
		g := risklimit.StandingSnapshot{State: risklimit.StateNormal, AlarmLevel: event.MarginAlarmUrgent, AlarmID: "alarm:1"}
		if _, err := boostLaterStanding(g, false); err == nil || !strings.Contains(err.Error(), "reading evidence on a later input") {
			t.Fatalf("standing: %v", err)
		}
	})
	// A deciding close already stops at checkCleanHistory after clearance.
	// Exercise the release writer itself with the reservation still in force
	// (ADR 0030 §2, working sells).
	t.Run("second_release", func(t *testing.T) {
		s := beginReports(t, paperSell)
		cid := s.order.ClientOrderID
		s.apply(t, clearedStep(clearanceInput(t, s.r, s.order), cid))
		if s.r.gate.PendingSells("SPY") != s.order.Quantity {
			t.Fatal("clearance lost the sell reservation")
		}
		basis, err := readBoostBasis(paperSell.snapshot(t, s.r))
		if err != nil {
			t.Fatal(err)
		}
		first := boostOrder{release: s.r.released[cid], state: s.order}
		l := boostOrders{h: s.r.Handler, snapshot: &basis, entries: []boostOrder{first}}
		second := boostOrder{release: first.release, state: paperSell.want(s.r)}
		second.release.ClientOrderID, second.state.ClientOrderID = "tw-second", "tw-second"
		second.state.ReleaseDecisionID = "risk-order-released:tw-second"
		var state event.AccountStatePayload
		if err := l.writeRelease(&second, &state); !errors.Is(err, errReservationOutside) || len(l.entries) != 1 ||
			len(state.Orders) != 0 || len(state.WorkingSells) != 0 {
			t.Fatalf("second release: %v, %d entries, working sells %+v", err, len(l.entries), state.WorkingSells)
		}
	})
}
