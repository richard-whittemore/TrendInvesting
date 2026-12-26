package journalquery

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	eventpkg "github.com/richard-whittemore/TrendInvesting/internal/event"
)

// Orders lists the orders the run planned, released and refused, the trades
// it skipped (ADR 0026, point 8: sized but not ordered, so no share is
// ordered and the note gives the reason and the shares the rule
// asked for), the order lifecycle changes it recorded, and the released
// orders the log retires (ADR 0026, point 2, "Boost", amended 2026-10-22),
// for the records that pass f. A retired row is the recorded retirement, not
// proof the order stayed off the venue: a Boost order may have reached IBKR,
// so check IBKR by orderRef (docs/manual/order-lifecycle.md). The query never treats a marked
// status or retirement as ending the order, even under rules 1.43.0, when
// the engine could have counted it before failing (journal.Refusals).
// Marked files show only positions and fixed verdicts
// (docs/manual/journal-query.md, "Refused reports").
func Orders(journals []Journal, f Filter) (Table, error) {
	if err := distinct(journals); err != nil {
		return Table{}, err
	}
	t := Table{Columns: []string{"journal", "seq", "time", "account", "instrument", "event", "side", "quantity", "price", "note"}}
	for _, j := range journals {
		items, err := decode(j)
		if err != nil {
			return Table{}, err
		}
		for _, it := range items {
			var instrument, event, side, note string
			var quantity, scale int64
			var price float64
			if r := it.rejected; r != nil {
				if (r.lifecycle != nil || r.retired != nil) && f.keep(it, r.instrument()) {
					event = "engine-refused-lifecycle"
					if r.retired != nil {
						event = "engine-refused-retired"
					}
					t.addWithheld(it, "event", event)
				}
				continue
			}
			switch {
			case it.planned != nil:
				p := it.planned
				scale = p.QuantityScale
				instrument, event, side, quantity, price, note = p.InstrumentID, "planned", p.Side, p.Quantity, p.LimitPrice, p.Tag
			case it.released != nil:
				p := it.released
				scale = p.QuantityScale
				instrument, event, side, quantity, price = p.InstrumentID, "released", p.Side, p.Quantity, p.LimitPrice
				note = fmt.Sprintf("mode=%s,send=%t,client_order_id=%s", p.Mode, p.Send, p.ClientOrderID)
			case it.refused != nil:
				p := it.refused
				scale = p.QuantityScale
				instrument, event, side, quantity, price, note = p.InstrumentID, "refused", p.Side, p.Quantity, p.LimitPrice, p.Reason
			case it.skipped != nil:
				p := it.skipped
				instrument, event, side, price = p.InstrumentID, "skipped", p.Side, p.ReferencePrice
				note = p.Reason + ": " + p.WantedText() + " wanted"
			case it.lifecycle != nil:
				p := it.lifecycle
				scale = p.QuantityScale
				instrument, event, side, quantity, price, note = p.InstrumentID, "lifecycle-"+p.Status, p.Side, p.Quantity, p.Price, p.Note
				if p.Synthetic {
					// A dry-run engine's own report, never a venue's.
					event = "synthetic-" + event
				}
			case it.retired != nil:
				p := it.retired
				scale = p.QuantityScale
				instrument, event, side, quantity, price = p.InstrumentID, "retired", p.Side, p.Quantity, p.LimitPrice
				note = fmt.Sprintf("%s: %s, by %s at %s: %s", p.ClientOrderID, p.Reason, p.RetiredBy, p.RetiredAt.UTC().Format(time.RFC3339), p.Detail)
			default:
				continue
			}
			if !f.keep(it, instrument) {
				continue
			}
			if it.line != 0 {
				t.addWithheld(it, "", "")
				continue
			}
			t.Rows = append(t.Rows, []string{
				it.journal, strconv.FormatUint(it.seq, 10), it.at.UTC().Format("2006-01-02"), dash(it.account), instrument,
				event, dash(side), eventpkg.FormatQuantity(quantity, scale), money(price), note,
			})
		}
	}
	return t, nil
}

// Refusals lists the orders the risk gate refused, the sales back to 98% it
// withheld (a lapse included), and the engine-state changes (degraded,
// halted) for the records that pass f, and each fill, order status,
// retirement or clearance the engine marked refused (docs/manual/journal-query.md,
// "Refused reports"). An instrument filter drops a clearance, which has
// no instrument, and keeps a state change that covers the whole engine.
func Refusals(journals []Journal, f Filter) (Table, error) {
	if err := distinct(journals); err != nil {
		return Table{}, err
	}
	t := Table{Columns: []string{"journal", "seq", "time", "account", "instrument", "event", "reason", "detail"}}
	for _, j := range journals {
		items, err := decode(j)
		if err != nil {
			return Table{}, err
		}
		for _, it := range items {
			var instrument, event, reason, detail string
			switch {
			case it.refused != nil:
				p := it.refused
				if !f.keep(it, p.InstrumentID) {
					continue
				}
				instrument, event, reason, detail = p.InstrumentID, "refused", p.Reason, p.Detail
			case it.withheld != nil:
				p := it.withheld
				if !f.keep(it, p.InstrumentID) {
					continue
				}
				instrument, event, reason, detail = p.InstrumentID, "sale-withheld", p.Reason, p.Detail
			case it.rejected != nil:
				r := it.rejected
				if !f.keep(it, r.instrument()) {
					continue
				}
				event = "report-refused"
			case it.engine != nil:
				p := it.engine
				if !engineInScope(p.ScopeInstrumentIDs, f.Instrument) || !f.keepAccount(it) || !f.keepTime(it.at) {
					continue
				}
				instrument, event, reason, detail = dash(strings.Join(p.ScopeInstrumentIDs, ";")), "engine-state", p.State+":"+p.Reason, p.Detail
			default:
				continue
			}
			if it.line != 0 {
				t.addWithheld(it, "event", event)
				continue
			}
			t.Rows = append(t.Rows, []string{
				it.journal, strconv.FormatUint(it.seq, 10), it.at.UTC().Format("2006-01-02"), dash(it.account),
				instrument, event, reason, detail,
			})
		}
	}
	return t, nil
}

func engineInScope(scope []string, instrument string) bool {
	if instrument == "" || len(scope) == 0 {
		return true
	}
	for _, id := range scope {
		if id == instrument {
			return true
		}
	}
	return false
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
