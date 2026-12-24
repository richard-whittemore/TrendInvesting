package journalquery

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// Operator lists every operator input the journals record, in record
// order: the kill switch engaged or released (ADR 0026, point 3), a fresh
// run's approval with the state it starts from (ADR 0027, amended
// 2026-10-17), and a rebalance clearance (ADR 0026, point 5), each with who
// recorded it and why, to the second. A clearance the engine marked refused
// cleared nothing. Marked files show only positions and fixed verdicts
// (docs/manual/journal-query.md, "Refused reports").
func Operator(journals []Journal, f Filter) (Table, error) {
	if err := distinct(journals); err != nil {
		return Table{}, err
	}
	t := Table{Columns: []string{"journal", "seq", "time", "account", "input", "action", "by", "detail"}}
	for _, j := range journals {
		items, err := decode(j)
		if err != nil {
			return Table{}, err
		}
		for _, it := range items {
			if !f.keepAccount(it) || !f.keepTime(it.at) {
				continue
			}
			if it.line != 0 {
				switch {
				case it.rejected != nil && it.rejected.cleared != nil:
					t.addWithheld(it, "action", "refused, not cleared")
				case it.killed != nil, it.cleared != nil, it.approved != nil:
					t.addWithheld(it, "", "")
				}
				continue
			}
			var row []string
			switch {
			case it.killed != nil:
				action := "released"
				if it.killed.Engaged {
					action = "engaged"
				}
				row = []string{"kill-switch", action, it.killed.Operator, it.killed.Detail}
			case it.cleared != nil:
				p := it.cleared
				row = []string{"rebalance-cleared", fmt.Sprintf("cleared %s: %s", p.DecisionID, strings.Join(p.ClientOrderIDs, ";")), p.Operator, p.Detail}
			case it.approved != nil:
				p := it.approved
				// A first run's approval names no previous log (ADR 0027,
				// amended 2026-10-18). An IRA approval states its rebalance
				// in progress, Boost's its latch (ADR 0026, point 5).
				action := "after " + p.PreviousLog
				if p.PreviousLog == "" {
					action = "first run, no previous log"
				}
				switch r := p.Momentum; {
				case r == nil:
					action += fmt.Sprintf(", latched %t; ", *p.Boost.Latched)
				case r.RebalanceInProgress == nil:
					action += ", no rebalance in progress; "
				default:
					action += fmt.Sprintf(", rebalance %s in progress (%s: %s); ", r.RebalanceInProgress.DecisionID,
						r.RebalanceInProgress.Phase, strings.Join(r.RebalanceInProgress.ClientOrderIDs, ";"))
				}
				switch in := p.IncidentInForce; {
				case p.IncidentID != "":
					action += "clears incident " + p.IncidentID
				case in != nil:
					action += fmt.Sprintf("incident %s in force, %s", in.IncidentID, in.State)
					if scope := slices.Concat(in.ScopeInstrumentIDs, in.ScopeCashComponents); len(scope) > 0 {
						action += " on " + strings.Join(scope, ";")
					}
					// An order freezes its instrument, or every one when
					// that is not stated (risklimit.Gate.frozen; ADR 0019,
					// amended 2026-09-24).
					if orders := event.DescribeOrderScope(in.ScopeOrderIDs, in.ScopeOrderInstruments, in.OrdersUnknown, ";"); orders != "" {
						action += ", " + orders
					}
					// The one sale back to 98% is the joint account's margin
					// rule, which an IRA never makes (docs/manual/
					// states-and-kill-switch.md, "The one sale back to 98%");
					// an IRA's approval stating it attempted is refused
					// (event.OperatorRunApprovedPayload.Validate).
					if p.Momentum == nil {
						action += fmt.Sprintf(", sale attempted %t", *in.SaleAttempted)
					}
				default:
					action += "no incident"
				}
				// The book the adapter compares the fresh run's first
				// reading with (ADR 0019 and ADR 0027, amended 2026-10-18).
				if b := p.StartingBook; b != nil {
					holdings := make([]string, 0, len(b.Positions))
					for _, position := range b.Positions {
						holdings = append(holdings, fmt.Sprintf("%s %d", position.InstrumentID, position.Quantity))
					}
					if len(holdings) == 0 {
						holdings = append(holdings, "none")
					}
					action += fmt.Sprintf("; starting book holdings %s, total cash %s %s", strings.Join(holdings, ";"), strconv.FormatFloat(b.TotalCash, 'f', -1, 64), b.Currency)
				}
				row = []string{"run-approved", action, p.ApprovedBy, "-"}
			default:
				continue
			}
			t.Rows = append(t.Rows, append([]string{
				it.journal, strconv.FormatUint(it.seq, 10), it.at.UTC().Format(time.RFC3339), dash(it.account),
			}, row...))
		}
	}
	return t, nil
}
