package main

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// The sender is admitted. Only the observation itself is refused, by
// the ordinary handler (ADR 0026 points 2 and 5, ADR 0030 §§1, 3).
func TestStoppingRefusalCommitsItsMarkBeforeExit(t *testing.T) {
	for _, kind := range []string{"broker", "reconciliation", "retired_listing"} {
		for _, strategy := range []string{"boost", "momentum"} {
			t.Run(kind+"/"+strategy, func(t *testing.T) {
				if kind != "retired_listing" {
					fsForeign(t, strategy, kind).exercise(t)
					return
				}
				for _, where := range []string{"first", "after_good"} {
					t.Run(where, func(t *testing.T) { fsRetiredListing(t, strategy, where).exercise(t) })
				}
			})
		}
	}
	for _, variant := range []string{"unknown", "carried"} {
		t.Run("unreleased/"+variant, func(t *testing.T) { fsUnreleased(t, variant).exercise(t) })
	}
}

func fsRow(id, instrument string) event.BrokerOrder {
	return event.BrokerOrder{ClientOrderID: id, InstrumentID: instrument, Side: event.OrderSideBuy, Status: event.BrokerOrderWorking, RemainingQuantity: 1}
}

func (c *fsCase) broker(t *testing.T, id, account string, at time.Time, orders ...event.BrokerOrder) event.Envelope {
	p := event.BrokerSnapshotPayload{AccountID: account, AsOf: at, MarketOpen: true, Unreadable: []string{}, NetLiquidation: 10000, ExcessLiquidity: 10000,
		Positions: []event.BrokerPosition{}, OpenOrders: append([]event.BrokerOrder{}, orders...)}
	for i := range p.OpenOrders {
		p.OpenOrders[i].BrokerOrderID = fmt.Sprintf("ib-%d", i+1)
	}
	return c.envelope(t, id, event.BrokerSnapshotEventType, 1, at, fsPayload(t, 1, p))
}

func fsForeign(t *testing.T, strategy, kind string) *fsCase {
	c := fsOpen(t, firstFixture(t, strategy, "config"))
	at := mustAsOf(t, c.opts.asOf)
	other := fixtureAccount
	book := event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
		AccountID: c.cfg.AccountID, AsOf: at, Currency: "USD", NetLiquidation: 5000, Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 10}}},
		SettledCash: new(float64(1000)), TotalCash: 1000}
	if strategy == "momentum" {
		other = "joint"
		snapshot := readMonth(t, momentumMonthPath)[9]
		if snapshot.Type != event.AccountSnapshotEventType || snapshot.SchemaVersion != 4 || !snapshot.EventTime.Equal(at) {
			t.Fatal("wrong first cash snapshot")
		}
		startCheck(t, event.DecodeStrict(snapshot.Payload, &book))
	}
	c.add(t, "book", event.AccountSnapshotEventType, 4, at, book)
	at = at.Add(23 * time.Hour)
	reading := func(account string) event.Envelope {
		if kind == "broker" {
			return c.broker(t, "broker", account, at)
		}
		p := event.ReconciliationPayload{AccountID: account, ReconciliationID: "morning", Trigger: event.ReconciliationTriggerMorning, AsOf: at,
			Unreadable: []string{}, Positions: append([]event.AccountPosition{}, book.Positions...), TotalCash: book.TotalCash, Currency: "USD"}
		return c.envelope(t, "morning", event.ReconciliationEventType, p.SchemaVersion(), at, fsPayload(t, p.SchemaVersion(), p))
	}
	c.control(t, append(slices.Clone(c.inputs), reading(c.cfg.AccountID)))
	c.inputs = append(c.inputs, reading(other))
	if kind == "broker" {
		kind = "broker snapshot"
	}
	c.diagnostic = fmt.Sprintf("risklimit: %s for account %q; this gate is %q", kind, other, c.cfg.AccountID)
	return c
}

func fsRetiredListing(t *testing.T, strategy, where string) *fsCase {
	c, o := fsReleased(t, strategy, false)
	c.retire(t, o, c.last().EventTime.Add(time.Minute))
	at := c.last().EventTime.Add(time.Minute)
	good, bad := fsRow("hand", "SPY"), fsRow(o.ClientOrderID, o.InstrumentID)
	c.control(t, append(slices.Clone(c.inputs), c.broker(t, "listed", o.AccountID, at, good)))
	rows := []event.BrokerOrder{bad, good}
	if where == "after_good" {
		slices.Reverse(rows)
	}
	c.inputs = append(c.inputs, c.broker(t, "listed", o.AccountID, at, rows...))
	c.diagnostic = "lists order " + o.ClientOrderID + ", which was retired as never sent"
	return c
}

// A working order carried by approval still has no release in this
// run (ADR 0026, note of 2026-12-24, ADR 0030 §2).
func fsUnreleased(t *testing.T, variant string) *fsCase {
	rows := []event.BrokerOrder{fsRow("tw-z", "AAA"), fsRow("tw-a", "CCC")}
	var c *fsCase
	if variant == "unknown" {
		c = fsOpen(t, firstFixture(t, "momentum", "empty"))
	} else {
		// Build the earlier paper month with the ordinary durable recorder
		// and propose its approval exactly as for a carried start (ADR 0027).
		prior := fsPaper(t, "momentum", false)
		r, raw := prior.control(t, prior.inputs)
		f := prior.startFixture
		f.prior = raw
		const name = "earlier.log"
		end, err := restart.ReadEndState(r.Entries, f.cfg.AccountID, name)
		startCheck(t, err)
		if end.Rebalance == nil || end.Rebalance.Phase != event.RebalancePhaseBuysWorking {
			t.Fatal("prior run did not leave working buys")
		}
		f.approval, err = restart.ProposeApproval(end, restart.ApprovalRequest{AccountID: f.cfg.AccountID, PreviousLog: name, PreviousLogFinalHash: r.FinalRecordHash,
			ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC)})
		startCheck(t, err)
		f.opts.asOf = "2025-02-03T21:00:00Z"
		f.opts.approvalPath = writeJSON(t, "carry.json", f.approval)
		f.group = f.decisionGroup(t, false)
		c = fsOpen(t, f)
		reb := c.approval.Momentum.RebalanceInProgress
		rows = nil
		for _, e := range r.Entries {
			if e.Envelope.Type != event.OrderReleasedEventType {
				continue
			}
			o := fsOrder(t, e.Envelope, c.cfg.AccountID)
			if o.Tag == reb.DecisionID && o.Side == event.OrderSideBuy && slices.Contains(reb.ClientOrderIDs, o.ClientOrderID) {
				rows = []event.BrokerOrder{fsRow(o.ClientOrderID, o.InstrumentID)}
				break
			}
		}
		if len(rows) != 1 {
			t.Fatal("no prior release for a carried working buy")
		}
	}
	at := c.approval.ApprovedAt.Add(time.Minute)
	c.inputs = append(c.inputs, c.broker(t, "listed", c.cfg.AccountID, at, rows...))
	c.diagnostic = "this run has no release for " + rows[0].ClientOrderID
	return c
}
