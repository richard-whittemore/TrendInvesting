package main

import (
	"encoding/json"
	"fmt"
	"strings"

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
		fmt.Fprintf(b, "%s%s could not be read for reports from IBKR on a sale that the engine refused (%v): before you start the fresh run, check IBKR's open orders, trades and holdings against the orders it released\n", first, name, err)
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
		}
		if named.ClientOrderID = u.ClientOrderID; named.ClientOrderID == "" {
			_ = json.Unmarshal(payloads[u.InputID], &named) // one that does not decode names no order
		}
		what := "an order the log does not name, which may be a sale"
		if o, ok := released[named.ClientOrderID]; ok {
			if o.Side != event.OrderSideSell {
				continue
			}
			what = fmt.Sprintf("sale %s (%s %s)", o.ClientOrderID, event.FormatQuantity(o.Quantity, o.QuantityScale), o.InstrumentID)
		}
		lines = append(lines, fmt.Sprintf("  %s: %s %s, refused: %s\n", what, u.Type, u.InputID, u.Reason))
	}
	if len(lines) == 0 {
		return
	}
	fmt.Fprintf(b, "%sthe engine refused report(s) from IBKR that may be about a sale, so it may have filled or may still be working, and the fresh run knows nothing of what they say:\n%s", first, strings.Join(lines, ""))
	b.WriteString("before you start the fresh run, find the order in IBKR's open orders and trades (its orderRef is the sale's ID above), cancel what is still working, and read the holdings and cash; ")
	if bookStated {
		b.WriteString("the book you stated must be the one after that")
	} else {
		b.WriteString("if it sold anything, approve again, to a new -out file, with the book after it: -positions, -cash and -currency")
	}
	b.WriteString(" (docs/manual/operator.md, \"A refused report on a sale\")\n")
}
