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
// cleared nothing, and says so with the engine's reason, masked
// (docs/manual/engine.md, "A venue report the engine refuses").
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
			case it.rejected != nil && it.rejected.cleared != nil:
				p := it.rejected.cleared
				// A refused clearance can name another account, in its
				// decision ID or its detail too, so every cell is masked
				// (ADR 0028).
				row = []string{"rebalance-cleared", maskAccounts(fmt.Sprintf("refused, not cleared %s: %s: %s", p.DecisionID, strings.Join(p.ClientOrderIDs, ";"), it.rejected.reason)), maskAccounts(p.Operator), maskAccounts(p.Detail)}
			case it.approved != nil:
				p := it.approved
				// An IRA approval states its rebalance in progress, Boost's
				// its latch (ADR 0026, point 5).
				var action string
				switch r := p.Momentum; {
				case r == nil:
					action = fmt.Sprintf("after %s, latched %t; ", p.PreviousLog, *p.Boost.Latched)
				case r.RebalanceInProgress == nil:
					action = fmt.Sprintf("after %s, no rebalance in progress; ", p.PreviousLog)
				default:
					action = fmt.Sprintf("after %s, rebalance %s in progress (%s: %s); ", p.PreviousLog, r.RebalanceInProgress.DecisionID,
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
					action += fmt.Sprintf(", sale attempted %t", *in.SaleAttempted)
				default:
					action += "no incident"
				}
				row = []string{"run-approved", action, p.ApprovedBy, "-"}
			default:
				continue
			}
			if !f.keepAccount(it) || !f.keepTime(it.at) {
				continue
			}
			t.Rows = append(t.Rows, append([]string{
				it.journal, strconv.FormatUint(it.seq, 10), it.at.UTC().Format(time.RFC3339), it.accountColumn(),
			}, row...))
		}
	}
	return t, nil
}
