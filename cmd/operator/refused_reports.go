package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// writeRefusedSaleReports writes, before what the approval states, each
// report from IBKR in the ended log that its engine refused and that names a
// sale the log released, or whose order the log does not name, with what was
// refused, and tells the person to check IBKR first
// (docs/manual/operator.md, "A refused report on a sale"). It writes nothing
// when there is none.
//
// The log keeps a refused input with no mark of it, so the reports are read
// by the rule the reporter pages an unread report by
// (report.OrderLifecycles). A refused report moved nothing in the log (ADR
// 0019, "Explained means"), so neither the approval nor the fresh run holds
// what it says, and a margin alarm's sale made while the account was Normal
// belongs to no incident, so the approval does not state that sale either.
// A status the log already read of a sale it counts as filled in full adds
// nothing and is left out (repeatsAFilledSale). A report that itself says
// sell is named whatever the log released under its order ID.
//
// Invariant: it changes what is printed, never what is approved. A log whose
// order records this build does not read is approved as before, and the text
// says the reports could not be looked for.
func writeRefusedSaleReports(b *strings.Builder, name string, entries []journal.Entry, end restart.EndState, bookStated bool) {
	strategy := event.TargetWeightStrategyBoost
	if end.Momentum {
		strategy = event.TargetWeightStrategyMomentum
	}
	const first = "CHECK IBKR FIRST: "
	orders, unread, err := report.OrderLifecycles(entries, strategy)
	if err != nil {
		fmt.Fprintf(b, "%s%s could not be read for reports from IBKR on a sale that the engine refused (%v): before you start the fresh run, check IBKR's open orders, trades and holdings against the orders it released, and wait until IBKR shows each sale filled or cancelled\n", first, name, err)
		return
	}
	released := map[string]report.Order{}
	for _, o := range orders {
		released[o.ClientOrderID] = o
	}
	payloads := map[string]json.RawMessage{}
	for _, entry := range entries {
		if entry.Kind == journal.KindInput {
			payloads[entry.Envelope.ID] = entry.Envelope.Payload
		}
	}
	var lines []string
	for _, u := range unread {
		if u.Type != event.FillEventType && u.Type != event.OrderLifecycleEventType {
			continue // the owner's clearance, not a report from IBKR
		}
		// A report at a version this build does not read still names its
		// order when it carries the ID where every version has.
		var named struct {
			ClientOrderID string `json:"client_order_id"`
			Side          string `json:"side"`
		}
		_ = json.Unmarshal(payloads[u.InputID], &named) // one that does not decode names no order
		what := "an order the log does not name, which may be a sale"
		if o, ok := released[named.ClientOrderID]; ok {
			order := fmt.Sprintf("%s (%s %s)", o.ClientOrderID, event.FormatQuantity(o.Quantity, o.QuantityScale), o.InstrumentID)
			switch {
			case o.Side == event.OrderSideSell && repeatsAFilledSale(entries, unread, o, u.InputID):
				continue
			case o.Side == event.OrderSideSell:
				what = "sale " + order
			case named.Side == event.OrderSideSell:
				what = "order " + order + ", released as a buy, which the report calls a sale"
			default:
				continue
			}
		}
		lines = append(lines, fmt.Sprintf("  %s: %s %s, refused: %s\n", what, u.Type, u.InputID, u.Reason))
	}
	if len(lines) == 0 {
		return
	}
	fmt.Fprintf(b, "%sthe engine refused report(s) from IBKR that may be about a sale, so it may have filled or may still be working, and the fresh run knows nothing of what they say:\n%s", first, strings.Join(lines, ""))
	b.WriteString("before you start the fresh run, find the order in IBKR's open orders and trades (its orderRef is the ID above), cancel what is still working, wait until IBKR shows it filled or cancelled, and only then read the holdings and cash; ")
	if bookStated {
		b.WriteString("the book you stated must be the one after that")
	} else {
		b.WriteString("if it sold anything, approve again, to a new -out file, with the book after it: -positions, -cash and -currency")
	}
	b.WriteString(" (docs/manual/operator.md, \"A refused report on a sale\")\n")
}

// repeatsAFilledSale reports whether refused, one of unread, only repeats
// what the engine had read of sale o, whose every share the log counts as
// filled: the fills the engine read before it are the whole order, and it is
// a status report equal, but for its time, to one the engine read. Nothing
// more of the order can then execute, and the report says nothing new, so
// there is nothing for a person to check.
//
// Invariant: any doubt is false, and the report is named (fail closed,
// AGENTS.md). A refused fill on the order, before or after, is a doubt about
// its count; a cancellation without the whole fill does not prove every fill
// was read (ADR 0022: a fill may follow a cancel); another venue order ID,
// quantity, status or schema version is something new.
func repeatsAFilledSale(entries []journal.Entry, unread []report.UnreadReport, o report.Order, refused string) bool {
	notRead := map[string]bool{}
	for _, u := range unread {
		notRead[u.InputID] = true
	}
	type status struct {
		version uint32
		report  event.LimitOrderLifecyclePayload
	}
	read := map[status]bool{}
	fills := map[string]int64{} // the shares of each execution read, by fill ID
	var repeated bool
	for _, entry := range entries {
		e := entry.Envelope
		if entry.Kind != journal.KindInput {
			continue
		}
		switch e.Type {
		case event.FillEventType:
			var p event.TargetWeightFillPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil || p.ClientOrderID != o.ClientOrderID {
				continue
			}
			if notRead[e.ID] {
				return false
			}
			if !repeated {
				fills[p.FillID] = p.Quantity
			}
		case event.OrderLifecycleEventType:
			s := status{version: e.SchemaVersion}
			if err := json.Unmarshal(e.Payload, &s.report); err != nil || s.report.ClientOrderID != o.ClientOrderID {
				continue
			}
			s.report.OccurredAt = time.Time{}
			switch {
			case e.ID == refused:
				repeated = read[s]
			case !notRead[e.ID]:
				read[s] = true
			}
		}
	}
	var filled int64
	for _, shares := range fills {
		filled += shares
	}
	return repeated && filled == o.Quantity
}
