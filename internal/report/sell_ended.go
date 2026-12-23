package report

import (
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// KindSellEnded pages, once per order, a momentum rebalance's sell that
// ended with shares unsold: cancelled or rejected by the venue, part-filled
// then ended, or retired as never sent. The buys wait for every sell to
// finish and then fit the cash available, and a retired sell or the owner's
// clearance means the buy phase never starts, so the account can sit
// half-rebalanced until the next month-end (docs/manual/momentum.md; ADR 0026,
// point 5, amended 2026-10-22). The page is the owner's decision of ADR 0026,
// amendment of 2026-12-05, "a Momentum sell that ends unfilled pages once";
// the retirement notice itself stays routine.
const KindSellEnded Kind = "sell-ended"

// SellEndedAlerts returns one urgent page for each released sell of a
// momentum run that a venue's terminal report or a retirement ended with
// shares unsold, keyed by the order alone so it is delivered once. Orders
// are followed by the rule the engine applies to the venue's reports
// (event.OrderReports), so a report it refused ends nothing, nor one the log
// marks as refused (readSells). A sell that
// fills in full, one the owner's clearance ends and a dry-run's synthetic
// cancel page nothing, nor does a run of any other strategy. A sell still
// working is IncompleteSellAlerts' page; once it ends, that page stops and
// this one follows. A retired sell is paged here, urgent, though its
// retirement notice is routine (ADR 0026, amendments of 2026-10-22, "an
// order the adapter can never send is retired", and 2026-12-05, "a Momentum
// sell that ends unfilled pages once"). An ended sell is current only until
// a decided momentum record of the sell's own account, under a rebalance ID
// other than the sell's own, is recorded after it ended: the page says "the
// next month-end decides afresh from IBKR's holdings"
// (docs/manual/alerts-and-dashboard.md, the sell-ended row; ADR 0026, point
// 5, amended 2026-10-22). After that its alert is still returned, marked
// History, and worded as of the sell's end: the dashboard lists it no more,
// but a reporter that has not yet delivered the page still sends it once,
// so a sell that ends and is superseded between two deliveries is paged all
// the same; a reporter whose state is new holds it back by its channel
// baseline (ADR 0019, "Alerting"). A withheld decision, the owner's
// clearance, the sell's own decision recorded again and a record that
// cannot be read supersede nothing: the shares may still be held. entries
// are the log's committed records in recording order. The caller supplies
// the deployment instance, never the journal's broker account ID; empty or
// invalid means unknown and omits unit commands (ADR 0019, "Alerting";
// docs/live-trading/lessons-2026-10.md L8).
func SellEndedAlerts(instance string, entries []journal.Entry, strategyID string) []Alert {
	if !isMomentum(strategyID) {
		return nil
	}
	if !deploymentInstancePattern.MatchString(instance) {
		instance = ""
	}
	log := readSells(entries)
	var out []Alert
	for _, id := range log.order {
		end, ok := log.ended[id]
		if !ok {
			continue
		}
		o, _ := log.reports.Order(id)
		a := sellEndedAlert(instance, end, o, log.buyPhase(o.Released.Tag), log.history[id])
		if log.contradicted {
			// IBKR's listing disproved a retirement in this log, so the
			// page names the listed order, states no order as ended or
			// never sent and gives no hand-sale steps (ADR 0026, point 2,
			// note of 2026-12-18; fail closed, AGENTS.md).
			r := o.Released
			label, stop := stopUnits(instance)
			a.Title = fmt.Sprintf("%s: IBKR listed an order retired as never sent; reconcile before any run", label)
			a.Body = fmt.Sprintf("%s %s Order %s, the rebalance's sell of %s, is not shown ended here until the account is reconciled. To act safely: %s; sell nothing by hand until IBKR shows no open order for the account from any client.", log.buyPhase(r.Tag), log.contradiction, r.ClientOrderID, r.InstrumentID, stop)
		}
		out = append(out, a)
	}
	return out
}

// buyPhase says what the rebalance tagged tag does about its buys, from the
// log as it stands: the buys are planned only once every sell has finished,
// and never once a sell of it was retired as never sent
// (docs/manual/momentum.md; ADR 0026, point 5, amended 2026-10-22), nor once
// the owner's clearance ended its remaining sells, since the engine then
// plans nothing more for it (ADR 0026, point 5). A retirement's sentence
// takes precedence over a clearance's; both mean no buy phase.
//
// Once every sell has finished the engine releases the buys at once, but
// orders go out only within their session's regular hours, so buys reaching
// the sender within 5 minutes of the close or after it are retired as session
// over, never sent (ADR 0026, amendment of 2026-12-05, "orders go out only
// within their session's regular hours", and amendment of 2026-12-10, the
// 5-minute pre-close send margin). A session-over retirement therefore does
// not mean the release came after the close, and the page never says it did.
// The page therefore says the buy phase went ahead only
// once a venue reported on one of its buys; with no buy outcome in the log it
// says the buys are planned now and may yet be retired.
//
// An engine that counted a report and then failed has stopped, and its log
// can start no run until a person has found the cause (ADR 0027, note of
// 2026-12-17), so the page says that in place of anything else about the buys.
// A report marked more than once may have been counted, so its page says the
// count is unknown and the engine may have stopped. A listing of an order
// retired as never sent shows the retirement wrong, so the page says to
// reconcile before any run (ADR 0026, point 2, note of 2026-12-18).
func (l sellLog) buyPhase(tag string) string {
	if l.contradicted {
		return "IBKR listed an order retired as never sent, so that retirement was wrong and the order reached IBKR; the engine refused the listing. Take no buys as planned and no order here as never sent. Start no run from this log until the account is reconciled with IBKR: docs/manual/restart.md, 'An order IBKR listed after it was retired', says what to do."
	}
	if l.markedTwice {
		return "A report from IBKR or the adapter carries more than one mark in the log, so whether the engine counted it is unknown; it is read here as counted, and the engine may have stopped, so take no buys as planned. Start no run from this log, step (4) below included, until the cause is found: docs/manual/engine.md, 'A report marked more than once', says what to do."
	}
	if l.failed {
		return "The engine counted a report from IBKR or the adapter, then failed and stopped, so it plans no more buys. Start no run from this log, step (4) below included, until the cause is found: docs/manual/engine.md, 'A report counted before the engine failed', says what to do."
	}
	if l.retiredTags[tag] {
		return "The rebalance's buy phase never starts, since a sell of it was retired as never sent: the account holds that cash until the next month-end decides afresh."
	}
	if l.clearedTags[tag] {
		return "The owner's clearance ended the rebalance's remaining sells, so its buy phase is never planned: the account holds that cash until the next month-end decides afresh."
	}
	for _, id := range l.order {
		if o, _ := l.reports.Order(id); o.Released.Tag == tag && !o.Terminal {
			return "The buys wait for the rebalance's other sells to finish; then the buy phase goes ahead on the cash available, which lacks this sale's unsold proceeds (a Degraded or Halted engine refuses its buys)."
		}
	}
	retired := "retired as never sent"
	if l.buysRetiredLate[tag] == l.buysRetired[tag] {
		retired = "retired as session over (they reached the sender within 5 minutes of their session's close or after it), never sent"
	}
	switch {
	case l.buysRetired[tag] > 0 && l.buysSent[tag]:
		return fmt.Sprintf("Every sell of the rebalance has finished, so the buy phase went ahead on the cash available, which lacks this sale's unsold proceeds, but %d of its buys were %s: the account holds their cash until the next month-end decides afresh.", l.buysRetired[tag], retired)
	case l.buysRetired[tag] > 0:
		return fmt.Sprintf("Every sell of the rebalance has finished, but its buys were %s, so nothing was bought: the account holds that cash until the next month-end decides afresh.", retired)
	case l.buysSent[tag]:
		return "Every sell of the rebalance has finished, so the buy phase went ahead on the cash available, which lacks this sale's unsold proceeds."
	}
	return "Every sell of the rebalance has finished, so the buys are planned now on the cash available, which lacks this sale's unsold proceeds (a Degraded or Halted engine refuses its buys); if this report reached the engine within 5 minutes of the session's close or after it they are retired as session over, never sent, and the account holds that cash until the next month-end decides afresh."
}

// sellEndedAlert is the page for one ended sell. A history page (Alert.History)
// differs from the current one in its title and body alone: its key, urgency
// and time are the same, so the order still pages once per channel (ADR 0026,
// amendment of 2026-12-05, "a Momentum sell that ends unfilled pages once").
func sellEndedAlert(instance string, end sellEnd, o *event.ReportedOrder, buyPhase string, history bool) Alert {
	r := o.Released
	unsold := event.FormatQuantity(r.Quantity-o.Filled, r.QuantityScale)
	short, how := "retired", "retired as never sent"
	if end.status != "" {
		short = "cancelled"
		if end.status == event.OrderLifecycleStatusInvalid {
			short = "rejected"
		}
		how = short
		if short == "rejected" {
			how = "rejected by the venue as invalid"
		}
		if o.Filled > 0 {
			how = fmt.Sprintf("part-filled (%s of %s shares), then %s", event.FormatQuantity(o.Filled, r.QuantityScale), event.FormatQuantity(r.Quantity, r.QuantityScale), short)
			short = "part-filled"
		}
	}
	label, stop := stopUnits(instance)
	// Urgent even when retired: ADR 0026, amendment of 2026-12-05, "a Momentum
	// sell that ends unfilled pages once".
	a := Alert{
		Key: fmt.Sprintf("sell-ended:%s@%s", r.ClientOrderID, r.AccountID), Kind: KindSellEnded, Severity: Urgent,
		AccountID: r.AccountID, At: end.at.EventTime, History: history,
		Title: fmt.Sprintf("%s: sell of %s ended %s, %s shares still held", label, r.InstrumentID, short, unsold),
		Body: fmt.Sprintf("Order %s, the rebalance's sell of %s, ended without filling in full: it was %s, so it is no longer working and %s of its %s shares are still held. %s The program sends nothing more for this sale. If a still-working page came for this order, this page supersedes it. Either leave the shares, and the next month-end decides afresh from IBKR's holdings, or check how much to sell by hand now as docs/runbooks/missed-rebalance.md, 'A sell that ended without filling in full', says: (1) %s; (2) in IBKR confirm no open order exists for the account from any client, including cancel-pending orders, then check this order's executions and the actual position. (3) "+iraHandSale+" (4) only after the manual order has filled or been cancelled, start a fresh run approved with the post-sale book; if that approval states a rebalance still in progress, record the clearance it prints with operator rebalance-cleared. This page comes once for this order.",
			r.ClientOrderID, r.InstrumentID, how, unsold, event.FormatQuantity(r.Quantity, r.QuantityScale), buyPhase, stop),
	}
	if history {
		// The later decision read IBKR's holdings after this sell ended, so
		// neither the holding, the buy phase nor the wait for the next
		// month-end may be stated as current (ADR 0026, point 5, amended
		// 2026-10-22).
		a.Title = fmt.Sprintf("%s: sell of %s ended %s, %s shares unsold at its end; a later rebalance has since been decided", label, r.InstrumentID, short, unsold)
		a.Body = fmt.Sprintf("Order %s, a rebalance's sell of %s, ended without filling in full: it was %s, so it is no longer working and %s of its %s shares were unsold when it ended. A later month-end rebalance of this account has since been decided, from IBKR's holdings, and may already have sold them: the share count is as of the sell's end, not now. The program sends nothing more for this sale. If a still-working page came for this order, this page supersedes it. First check the actual position in IBKR. Either leave any shares that remain to the later rebalance, or, if you do not want them, sell them by hand as docs/runbooks/missed-rebalance.md, 'A sell that ended without filling in full', says: (1) %s; (2) in IBKR confirm no open order exists for the account from any client, including cancel-pending orders, then check the actual position again; (3) only then sell the shares by hand; (4) only after the manual order has filled or been cancelled, start a fresh run approved with the post-sale book; if that approval states a rebalance still in progress, record the clearance it prints with operator rebalance-cleared. This page comes once for this order.",
			r.ClientOrderID, r.InstrumentID, how, unsold, event.FormatQuantity(r.Quantity, r.QuantityScale), stop)
	}
	return a
}
