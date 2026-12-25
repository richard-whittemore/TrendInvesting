package targetweight_test

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// retiredAt is the adapter's execution.order.retired for the released order
// o, at session's close: an order the adapter never sent, its session over.
func retiredAt(t *testing.T, s *stream, id, session string, o event.OrderReleasedPayload) event.Envelope {
	t.Helper()
	return s.envelope(t, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, id, closeOf(session),
		event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
			Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "released for an earlier session",
			RetiredBy: event.OrderRetiredByAdapter, RetiredAt: closeOf(session)})
}

// januaryReleases returns the orders January's rebalance released into a
// venue that never reports on them.
func januaryReleases(t *testing.T) []event.OrderReleasedPayload {
	t.Helper()
	all := released(t, simulateMomentum(t, momentumOptions{silentVenue: true, stopAfter: "2025-01-31"}).decisions)
	if len(all) == 0 {
		t.Fatal("setup: January's rebalance released nothing")
	}
	return all
}

// TestRetiredOrdersEndARebalanceInProgress: January's orders are released
// but never sent, so February's decision would be withheld
// (rebalance-in-progress) while they are not terminal. The adapter retires
// each as an order whose session is over (execution.order.retired): no
// venue received it, so it is terminal with nothing filled, the rebalance
// ends, and February decides and plans afresh (the owner's decision of
// 2026-10-22; ADR 0026, point 5).
func TestRetiredOrdersEndARebalanceInProgress(t *testing.T) {
	orders := januaryReleases(t)
	r := simulateMomentum(t, momentumOptions{silentVenue: true, beforeClose: func(s *stream, session string) []event.Envelope {
		if session != "2025-02-28" {
			return nil
		}
		var out []event.Envelope
		for _, o := range orders {
			out = append(out, retiredAt(t, s, "retired:"+o.ClientOrderID, session, o))
		}
		return out
	}})
	if got := withheldReasons(t, r); !equalStrings(got, []string{"decided:", "decided:"}) {
		t.Fatalf("decisions %v, want February decided once January's orders are retired", got)
	}
	var february int
	for _, o := range planned(t, r.decisions) {
		if o.Tag != januaryDecision {
			february++
		}
	}
	if february == 0 {
		t.Error("February planned no orders after the retirements")
	}
}

// TestAMomentumRetirementMustNameAnOrderNoVenueReceived: a retirement is
// refused, and the hold stands, unless it is for this account and names an
// order the run released, as released, that is not terminal; a dry-run,
// which sends nothing and ends each release itself, refuses every one.
func TestAMomentumRetirementMustNameAnOrderNoVenueReceived(t *testing.T) {
	orders := januaryReleases(t)
	o := orders[0]
	other, moved, unknown := o, o, o
	other.AccountID = "joint"
	moved.Quantity++
	unknown.ClientOrderID = "tw-nothing"
	r := simulateMomentum(t, momentumOptions{
		silentVenue: true,
		refusals: map[string]string{
			"other account": "is for account",
			"moved":         "describes no order",
			"unknown":       "never released",
			"twice":         "already terminal",
			"other version": "schema version",
		},
		beforeClose: func(s *stream, session string) []event.Envelope {
			if session != "2025-02-28" {
				return nil
			}
			bad := retiredAt(t, s, "other version", session, o)
			bad.SchemaVersion = 2
			return []event.Envelope{
				bad,
				retiredAt(t, s, "other account", session, other),
				retiredAt(t, s, "moved", session, moved),
				retiredAt(t, s, "unknown", session, unknown),
				retiredAt(t, s, "once", session, o),
				retiredAt(t, s, "twice", session, o),
			}
		},
	})
	if len(orders) > 1 {
		if got := withheldReasons(t, r); !equalStrings(got, []string{"decided:", "withheld:rebalance-in-progress"}) {
			t.Fatalf("decisions %v, want February still held while January's other orders work", got)
		}
	}

	dry := dryRun(event.TradingModeDryRun)
	all := released(t, simulateMomentum(t, dry).decisions)
	if len(all) == 0 {
		t.Fatal("setup: the dry-run released nothing")
	}
	dry.refusals = map[string]string{"dry": "dry-run"}
	dry.beforeClose = func(s *stream, session string) []event.Envelope {
		if session != "2025-02-28" {
			return nil
		}
		return []event.Envelope{retiredAt(t, s, "dry", session, all[0])}
	}
	simulateMomentum(t, dry)
}

// TestRetiringARebalancesSellsNeverStartsItsBuys: the IRA holds FFF, which
// January's rebalance sells, and its buys wait on that sell. The sell is
// never sent, and the adapter retires it at February's close as an order
// whose session is over. The retirement ends the rebalance: its buy phase,
// planned from January's targets, prices and cash, is never started, and
// February decides and plans afresh (the owner's decision of 2026-10-22;
// ADR 0026, point 5, amended 2026-10-22).
func TestRetiringARebalancesSellsNeverStartsItsBuys(t *testing.T) {
	setup := momentumOptions{silentVenue: true, held: map[string]int64{"FFF": 100}, stopAfter: "2025-01-31"}
	january := released(t, simulateMomentum(t, setup).decisions)
	var sells []event.OrderReleasedPayload
	for _, o := range january {
		if o.Side != event.OrderSideSell {
			t.Fatalf("setup: January released %s %s before its sells ended", o.Side, o.InstrumentID)
		}
		sells = append(sells, o)
	}
	if len(sells) == 0 {
		t.Fatal("setup: January's rebalance released no sell")
	}
	r := simulateMomentum(t, momentumOptions{silentVenue: true, held: map[string]int64{"FFF": 100}, beforeClose: func(s *stream, session string) []event.Envelope {
		if session != "2025-02-28" {
			return nil
		}
		var out []event.Envelope
		for _, o := range sells {
			out = append(out, retiredAt(t, s, "retired:"+o.ClientOrderID, session, o))
		}
		return out
	}})
	for _, o := range planned(t, r.decisions) {
		if o.Tag == januaryDecision && o.Side == event.OrderSideBuy {
			t.Errorf("January's buy of %s was planned after its sells were retired", o.InstrumentID)
		}
	}
	if got := withheldReasons(t, r); !equalStrings(got, []string{"decided:", "decided:"}) {
		t.Fatalf("decisions %v, want February decided once January's sells are retired", got)
	}
	var february int
	for _, o := range planned(t, r.decisions) {
		if o.Tag != januaryDecision {
			february++
		}
	}
	if february == 0 {
		t.Error("February planned no orders after the retirements")
	}
}

// listingAt is an accepted IRA broker snapshot at session's close that lists
// the released order o, as IBKR would once it holds it.
func listingAt(t *testing.T, s *stream, session, account string, o event.OrderReleasedPayload) event.Envelope {
	t.Helper()
	at := closeOf(session)
	return s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:"+session, at,
		event.BrokerSnapshotPayload{AccountID: account, AsOf: at, NetLiquidation: 10000, ExcessLiquidity: 10000,
			Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{{BrokerOrderID: "ib-1", ClientOrderID: o.ClientOrderID,
				InstrumentID: o.InstrumentID, Side: o.Side, RemainingQuantity: o.Quantity, Status: event.BrokerOrderWorking}}})
}

// An exact row of an accepted IRA broker snapshot shows the order reached
// IBKR, even after a later snapshot leaves it out: its retirement as never
// sent, by the adapter or the owner, is refused and only it keeps the
// rebalance open, while an unlisted order of the same rebalance still
// retires. A row on another order, instrument or account names nothing
// (ADR 0026, point 2, note of 2026-12-24).
func TestMomentumRetirementAfterIBKRListing(t *testing.T) {
	orders := januaryReleases(t)
	if len(orders) < 2 {
		t.Fatal("setup: January released fewer than two orders")
	}
	first := orders[0]
	otherID, otherInstrument, otherAccount := first, first, first
	otherID.ClientOrderID, otherInstrument.InstrumentID = "another-order", "OTHER"
	const held = "withheld:rebalance-in-progress"
	for _, tc := range []struct {
		name            string
		listed          event.OrderReleasedPayload
		account         string
		owner, february string
	}{
		{"listed", first, iraAccount, "", held},
		{"owner", first, iraAccount, "owner", held},
		{"unlisted", otherID, iraAccount, "", "decided:"},
		{"other instrument", otherInstrument, iraAccount, "", "decided:"},
		{"other account", otherAccount, "joint", "", "decided:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusals := map[string]string{}
			if tc.february == held {
				refusals["retired:"+first.ClientOrderID] = "a venue record names"
			}
			if tc.account != iraAccount {
				refusals["broker:2025-02-26"] = "broker snapshot for account"
			}
			r := simulateMomentum(t, momentumOptions{silentVenue: true, refusals: refusals, beforeClose: func(s *stream, session string) []event.Envelope {
				switch session {
				case "2025-02-26":
					return []event.Envelope{listingAt(t, s, session, tc.account, tc.listed)}
				case "2025-02-27":
					at := closeOf(session)
					return []event.Envelope{s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:"+session, at,
						event.BrokerSnapshotPayload{AccountID: iraAccount, AsOf: at, NetLiquidation: 10000, ExcessLiquidity: 10000,
							Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}})}
				case "2025-02-28":
					var out []event.Envelope
					for _, o := range orders {
						in := retired(t, s, o, closeOf(session), tc.owner)
						in.ID = "retired:" + o.ClientOrderID
						out = append(out, in)
					}
					return out
				}
				return nil
			}})
			if got := withheldReasons(t, r); !equalStrings(got, []string{"decided:", tc.february}) {
				t.Errorf("decisions %v, want February %s", got, tc.february)
			}
			if tc.february == held {
				for _, o := range orders[1:] {
					if ro, _ := r.handler.MomentumOrder(o.ClientOrderID); !ro.Terminal {
						t.Errorf("unlisted order %s is not retired", o.ClientOrderID)
					}
				}
			}
		})
	}
}

// A snapshot that lists an order already retired as never sent proves the
// retirement wrong: the run refuses it, marks it, and counts nothing from it
// (ADR 0026, point 2, note of 2026-12-24; fail closed, AGENTS.md).
func TestMomentumSnapshotListingARetiredOrderIsRefused(t *testing.T) {
	orders := januaryReleases(t)
	first := orders[0]
	r := simulateMomentum(t, momentumOptions{silentVenue: true, refusals: map[string]string{"broker:2025-02-27": "retired as never sent"},
		beforeClose: func(s *stream, session string) []event.Envelope {
			switch session {
			case "2025-02-26":
				var out []event.Envelope
				for _, o := range orders {
					out = append(out, retired(t, s, o, closeOf(session), ""))
				}
				return out
			case "2025-02-27":
				return []event.Envelope{listingAt(t, s, session, iraAccount, first)}
			}
			return nil
		}})
	c, ok := r.recorder.Committed("broker:2025-02-27")
	if !ok || len(c.Decisions) != 1 || c.Decisions[0].Type != event.InputRefusedEventType || c.Decisions[0].SchemaVersion != event.InputRefusedSchemaVersion {
		t.Fatalf("the refused snapshot's record = %+v, want one %s version %d mark", c, event.InputRefusedEventType, event.InputRefusedSchemaVersion)
	}
	if !strings.Contains(c.Refusal, first.ClientOrderID) {
		t.Errorf("refusal %q does not name order %s", c.Refusal, first.ClientOrderID)
	}
	if o, _ := r.handler.MomentumOrder(first.ClientOrderID); o.Venue || !o.Terminal {
		t.Errorf("order after the refused snapshot = %+v, want it as retired", o)
	}
}

// ADR 0026 points 2 and 5 require the original order rows to be unambiguous
// and every literal tw- ID to have a preceding release in this Momentum run.
func TestMomentumChecksTheOriginalListingBeforeObservation(t *testing.T) {
	for _, tc := range []struct{ name, account, fields, want string }{
		{"no suffix", iraAccount, `"client_order_id":"tw-"`, "this run has no release for tw-"},
		{"another instrument", iraAccount, `"client_order_id":"tw-old"`, "this run has no release for tw-old"},
		{"wrong account", "joint", `"client_order_id":"tw-old"`, "broker snapshot for account"},
		{"omitted", iraAccount, `"note":"hand"`, ""},
		{"empty", iraAccount, `"client_order_id":""`, ""},
		{"upper case", iraAccount, `"client_order_id":"TW-old"`, ""},
		{"space", iraAccount, `"client_order_id":" tw-old"`, ""},
		{"hidden", iraAccount, `"client_order_id":"tw-old","CLIENT_ORDER_ID":"hand"`, `account.broker.snapshot payload: a key is stated more than once, at <a key>[0].<a key>`},
		{"reverse", iraAccount, `"client_order_id":"hand","client_order_\u0069d":"tw-old"`, `account.broker.snapshot payload: key "client_order_id" is stated more than once, at <a key>[0].client_order_id`},
		{"identical", iraAccount, `"instrument_id":"OTHER"`, `account.broker.snapshot payload: key "instrument_id" is stated more than once, at <a key>[0].instrument_id`},
		{"conflicting", iraAccount, `"Instrument_ID":"AAA"`, `account.broker.snapshot payload: a key is stated more than once, at <a key>[0].<a key>`},
		{"boost", "joint", `"client_order_id":"tw-old","client_order_id":"tw-old"`, `account.broker.snapshot payload: key "client_order_id" is stated more than once, at <a key>[0].client_order_id`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, s := momentumHandler(t)
			if tc.name == "boost" {
				h, s = configured(t)
			}
			at := closeOf("2025-01-03")
			raw := json.RawMessage(`{"account_id":"` + tc.account + `","market_open":true,"as_of":"2025-01-03T21:00:00Z",
				"net_liquidation":10000,"excess_liquidity":10000,"positions":[],"OPEN_ORDERS":[{"broker_order_id":"broker",
				"instrument_id":"OTHER","status":"cancel-pending","side":"sell","remaining_quantity":1,` + tc.fields + `}]}`)
			in := s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker", at, raw)
			if tc.want == "" {
				mustApply(t, h, in)
				return
			}
			mustRefuse(t, h, in, tc.want)
		})
	}
}

// CheckMomentumListings still refuses an ambiguous open-order row itself:
// the restart path's listing check reads a snapshot no live refusal
// stopped (ADR 0026, points 2 and 5).
func TestCheckMomentumListingsRefusesAnAmbiguousRow(t *testing.T) {
	for _, tc := range []struct{ name, fields, want string }{
		{"hidden", `"client_order_id":"tw-old","CLIENT_ORDER_ID":"hand"`, `open order 1: key "CLIENT_ORDER_ID"`},
		{"reverse", `"client_order_id":"hand","client_order_\u0069d":"tw-old"`, `open order 1: key "client_order_id"`},
		{"identical", `"instrument_id":"OTHER"`, `open order 1: key "instrument_id"`},
		{"conflicting", `"Instrument_ID":"AAA"`, `open order 1: key "Instrument_ID"`},
		{"clean", `"note":"hand"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(`{"open_orders":[{"broker_order_id":"broker","instrument_id":"OTHER","status":"cancel-pending",` + tc.fields + `}]}`)
			err := targetweight.CheckMomentumListings(event.NewOrderReports(), event.BrokerSnapshotPayload{}, raw)
			if tc.want == "" {
				if err != nil {
					t.Errorf("clean row: %v, want it passed", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}

// Refuse the whole snapshot in row order, giving an exact retirement
// contradiction precedence over an absent ID (ADR 0026, points 2 and 5).
func TestMomentumMixedListingsLearnNothing(t *testing.T) {
	orders := januaryReleases(t)
	for _, retiredFirst := range []bool{false, true} {
		want := "this run has no release for tw-z"
		if retiredFirst {
			want = "retired as never sent"
		}
		r := simulateMomentum(t, momentumOptions{silentVenue: true, refusals: map[string]string{"broker:mixed": want},
			beforeClose: func(s *stream, session string) []event.Envelope {
				if session == "2025-02-25" && retiredFirst {
					return []event.Envelope{retired(t, s, orders[0], closeOf(session), "")}
				}
				if session != "2025-02-26" {
					return nil
				}
				p := event.BrokerSnapshotPayload{AccountID: iraAccount, AsOf: closeOf(session), NetLiquidation: 10000,
					ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}}
				ids := []string{orders[0].ClientOrderID, "hand", "tw-z", "tw-a"}
				if retiredFirst {
					ids[0], ids[2] = ids[2], ids[0]
				}
				for i, id := range ids {
					p.OpenOrders = append(p.OpenOrders, event.BrokerOrder{BrokerOrderID: strconv.Itoa(i), ClientOrderID: id,
						InstrumentID: orders[0].InstrumentID, Side: orders[0].Side, RemainingQuantity: 1, Status: event.BrokerOrderPending})
				}
				return []event.Envelope{s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:mixed", p.AsOf, p)}
			}})
		if o, ok := r.handler.MomentumOrder(orders[0].ClientOrderID); !ok || o.Venue || o.Retired != retiredFirst {
			t.Errorf("refused snapshot changed the local order: %+v", o)
		}
	}
}

// Carrying or clearing a rebalance supplies no release (ADR 0026, point 5).
func TestCarriedMomentumOrderStillNeedsALocalRelease(t *testing.T) {
	for _, cleared := range []bool{false, true} {
		hold := december()
		hold.ClientOrderIDs = []string{"tw-carried"}
		simulateMomentum(t, momentumOptions{approval: iraApproval(hold), stopAfter: "2025-01-31",
			refusals: map[string]string{"broker:2025-01-30": "this run has no release for tw-carried"},
			beforeClose: func(s *stream, session string) []event.Envelope {
				if cleared && session == "2025-01-29" {
					return []event.Envelope{clearedAt(t, s, "clear", session, iraAccount, hold.DecisionID, hold.ClientOrderIDs)}
				}
				if session != "2025-01-30" {
					return nil
				}
				return []event.Envelope{listingAt(t, s, session, iraAccount, event.OrderReleasedPayload{
					ClientOrderID: hold.ClientOrderIDs[0], InstrumentID: "AAA", Side: event.OrderSideSell, Quantity: 1})}
			}})
	}
}

func TestMomentumListingCheckRefusesUnreadableRows(t *testing.T) {
	if err := targetweight.CheckMomentumListings(event.NewOrderReports(), event.BrokerSnapshotPayload{}, json.RawMessage(`{"open_orders":{}}`)); err == nil {
		t.Fatal("unreadable original order rows passed the listing check")
	}
}
