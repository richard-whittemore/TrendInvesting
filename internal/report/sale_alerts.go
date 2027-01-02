package report

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// marginAlarmAlert states one change of the margin-cushion alarm's level
// (plan.md section 5, "A margin-cushion alarm"; ADR 0026, point 6): a warning
// the owner checks the same day, an urgent level on which the program sells
// back to 98% once, and the clear. The engine records the alarm only when its
// level changes, so each record is one alert, keyed by the record. fromReading
// says the alarm was evaluated from an intraday margin reading, not a broker
// snapshot; waits says its sale was withheld as stale (waitingSales), so the
// page promises no sale and gives the hand-sale steps with attempt, the
// attempt being unspent (ADR 0026, point 6, note of 2026-12-15). The page can
// arrive after that sale has gone, since the adapter tries one extra full
// snapshot at once (docs/manual/ibkr-adapter.md, "The extra full snapshot for
// an urgent sale"), so it must never say the sale still waits. On a blocked
// history (attemptAdvice.blocked) the urgent page gives no stop and no sale
// by hand, only the sale-pending tail: the alarm's own sale may still go out,
// and a stop between its release and its send would strand it
// (docs/manual/states-and-kill-switch.md, "Selling by hand safely").
func marginAlarmAlert(account, instance string, e event.Envelope, p event.MarginAlarmPayload, fromReading, waits bool, attempt attemptAdvice) Alert {
	severity := Routine
	var reading string
	detail := p.Detail + " "
	switch p.Cause {
	case event.MarginAlarmCauseNoReading:
		// The engine's recorded detail for this cause states the gap as the
		// stale period exactly, which noReadingAccount corrects, so the page
		// leaves it out rather than say both.
		detail = ""
		reading = noReadingAccount(p)
	case event.MarginAlarmCauseNonPositive:
		reading = fmt.Sprintf("a net liquidation of %.2f, zero or less", p.NetLiquidation)
	default:
		reading = fmt.Sprintf("Excess Liquidity %.2f of net liquidation %.2f, %.2f%%", p.ExcessLiquidity, p.NetLiquidation, p.Ratio*100)
	}
	thresholds := fmt.Sprintf("warning below %.0f%%, urgent below %.0f%%", p.Warning*100, p.Urgent*100)
	action := "Check the account at IBKR the same day: docs/runbooks/margin-warning.md, \"A warning\"."
	switch p.Level {
	case event.MarginAlarmUrgent:
		severity = Urgent
		action = "The program sells back to 98% of net liquidation once for this alarm; watch for the sale's alerts, and act by hand if it is withheld: docs/runbooks/margin-warning.md, \"An urgent alarm\"."
		if attempt.blocked() {
			action = "The program sells back to 98% of net liquidation once for this alarm; watch for the sale's alerts. " + salePendingTail(attempt.checkRefs)
		}
		if waits {
			const raised = "When this alarm was raised, the automatic sale was withheld to wait for a fresh account reading. The program may have released it since. In your alerts, look first for \"sale back to 98% released for sending\". Check the order reference at IBKR before you act. "
			const sized = "The latest full IBKR snapshot was too old to size the sale back to 98% of net liquidation, so it was withheld without spending its one attempt. While the market is open the adapter tries one extra full snapshot at once, and the program decides the sale from it; if that fails, the next scheduled full snapshot, normally the one after the close, decides it, while the alarm is still urgent (docs/runbooks/margin-warning.md, \"An urgent alarm\"). "
			action = raised + "If you need to sell by hand now, follow the stops below first. " + sized + handSaleSteps(account, instance, attempt)
			if attempt.blocked() {
				action = raised + sized + salePendingTail(attempt.checkRefs)
			}
		}
	case event.MarginAlarmClear:
		action = "The alarm has cleared; nothing to do."
	}
	source := "broker snapshot"
	if fromReading {
		source = "margin reading"
	}
	return Alert{
		Key: "margin-alarm:" + e.ID + "@" + account, Kind: KindMarginAlarm, Severity: severity, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: margin cushion %s", account, p.Level),
		Body: fmt.Sprintf("The margin-cushion alarm is %s since %s: %s (%s; %s %s). %s%s",
			p.Level, p.AsOf.UTC().Format(time.RFC3339), reading, thresholds, source, p.SnapshotID, detail, action),
	}
}

// noReadingAccount is what triggered margin-cushion alarm p raised for want
// of a reading: a full snapshot taken with the market open that cannot read
// the cushion, stamped at least the stale period after the latest reading's
// stamp, or after the run's first full snapshot when there is none (plan.md
// section 5). The engine compares as-of stamps, and the time between counts
// closed-market hours, so it never says the gap was the stale period exactly.
func noReadingAccount(p event.MarginAlarmPayload) string {
	last, after := "none in this run", "the run's first full snapshot"
	if p.LastReadingSet {
		last, after = p.LastReadingAt.UTC().Format(time.RFC3339), "the latest reading's stamp"
	}
	return fmt.Sprintf("a full IBKR snapshot taken while the market is open could not read Excess Liquidity or net liquidation, stamped at least %d minutes after %s (last reading: %s; that time counts closed-market hours too, so it can be far longer than %d minutes)", p.StaleMinutes, after, last, p.StaleMinutes)
}

// sale is one sale back to 98% the log records: its plan, its release once
// the gate passed it, and the executions read for it.
type sale struct {
	planned       event.OrderPlannedPayload
	released      *event.OrderReleasedPayload
	releasePage   int  // index of the release in the alerts
	successor     bool // a failed or refused sale raised after the release
	filled        int64
	fills         map[string]event.TargetWeightFillPayload
	failed        bool
	unreconciled  bool
	unmatchedFill bool
	// disputed: the count itself may be wrong (no verdict, a conflicting
	// resend), so a full count is no evidence the sale is complete.
	disputed bool
	// markedEnd: a refusal mark names a terminal report on the sale,
	// directly or because it puts every input in doubt (refusalMarks).
	// The sale may still be working or be made again.
	markedEnd bool
}

// sales follows the log's sales back to 98% by client order ID, for the
// steps plan.md decision D6 tells the owner of.
type sales map[string]*sale

// plan records a planned order that carries sale figures; any other order
// is not a sale and is ignored.
func (s sales) plan(p event.OrderPlannedPayload) {
	if p.Sale == (event.SaleFigures{}) {
		return
	}
	if _, ok := s[p.ClientOrderID]; !ok {
		s[p.ClientOrderID] = &sale{planned: p, fills: map[string]event.TargetWeightFillPayload{}}
	}
}

// release returns the alert that a planned sale was released once for sending
// in paper or live, or recorded only in dry-run (ADR 0026, point 3,
// "Mode"). The log is written before the send, so a release is "send
// requested", never known to be sent (ADR 0027, section 4).
func (s sales) release(account string, e event.Envelope, p event.OrderReleasedPayload) (Alert, bool) {
	sl, ok := s[p.ClientOrderID]
	if !ok || sl.released != nil {
		return Alert{}, false
	}
	sl.released = &p
	order := fmt.Sprintf("sell %s %s, limit %.2f, client order ID %s", event.FormatQuantity(p.Quantity, p.QuantityScale), p.InstrumentID, p.LimitPrice, p.ClientOrderID)
	why := fmt.Sprintf("%s sale fired by %s", sl.planned.Sale.Kind, sl.planned.Sale.Trigger)
	a := Alert{
		Key: "sale-sent:" + p.ClientOrderID + "@" + account, Kind: KindSaleSent, Lifecycle: LifecycleOwnOrAcknowledge, Severity: Routine, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: sale back to 98%% released for sending (%s)", account, p.InstrumentID),
		Body: fmt.Sprintf("The sale back to 98%% of net liquidation (%s) was released to be sent at %s: %s, sized from broker snapshot %s. The log is written before the send, so check IBKR for an order whose orderRef is %s; you are told when it fills or IBKR ends it.",
			why, e.EventTime.UTC().Format(time.RFC3339), order, sl.planned.Sale.SnapshotID, p.ClientOrderID),
	}
	if !p.Send {
		a.Lifecycle = LifecycleNotice
		a.Title = fmt.Sprintf("%s: sale back to 98%% released, not sent (%s)", account, p.Mode)
		a.Body = fmt.Sprintf("The sale back to 98%% of net liquidation (%s) was released at %s in %s mode, which sends nothing: %s.",
			why, e.EventTime.UTC().Format(time.RFC3339), p.Mode, order)
	}
	return a, true
}

// unknownOutcome gives the checks before any hand sale when the log
// cannot establish the result at IBKR (ADR 0019, amended 2026-10-15;
// docs/manual/states-and-kill-switch.md, "Selling by hand safely"). On a
// blocked history it gives the orderRef check and the refusal in place of a
// hand sale.
func (sl *sale) unknownOutcome(account, instance string, incident *incidentSale) string {
	attempt := incident.adviceFor(sl.planned.Tag)
	hand := "If a hand sale is needed, follow the stops below first. Once no order is working, recheck executions and recalculate from IBKR's current holding, net liquidation and price. At or below 98% of net liquidation, sell nothing."
	if attempt.blocked() {
		hand = blockedLeadInSentence + "."
	}
	return fmt.Sprintf(" For the automatic sale back to 98%% (orderRef %s, %s), the final fill count and whether the order ended are unknown from this record. It may have ended unfilled. The program does not retry a failed sale. Check IBKR for this order and its executions. %s %s",
		sl.released.ClientOrderID, sl.released.InstrumentID, hand, handSaleSteps(account, instance, attempt))
}

// complete reports whether the log shows the sale filled in full with
// nothing disputing the count; any doubt is not completion (fail closed,
// AGENTS.md).
func (sl *sale) complete() bool {
	return sl.filled >= sl.released.Quantity && !sl.disputed && !sl.unmatchedFill
}

// completeOutcome is what a refused report on a sale the log shows filled in
// full can mean: more shares sold than planned, never an unfilled sale (ADR
// 0019, amended 2026-10-15).
func (sl *sale) completeOutcome() string {
	return fmt.Sprintf(" For the automatic sale back to 98%% (orderRef %s, %s), the log shows the sale complete, so the risk of this report is more shares sold than planned, not an unfilled sale. The program sells no more. Check IBKR for this order and its executions, and compare IBKR's current holding with the planned sale before acting.",
		sl.released.ClientOrderID, sl.released.InstrumentID)
}

// fill reports shares sold once per fill ID (execution.fill versions 5 and
// 6, ADR 0026 D7-F). The journal path requires orderLifecycles' acceptance.
// A missing verdict, conflicting resend or excess quantity makes the
// remainder uncertain without adding shares (ADR 0019, "Alerting"), and so
// does a refused fill that names a released sale, or one naming another
// account: the log then holds evidence those shares may have sold. A fill ID
// is the account's, not one order's (risklimit.CheckFill), so fillOrders
// remembers the order for each accepted or undecided fill. Reuse under
// another order puts both sales in doubt and counts nothing.
// The envelope-only path uses boostRejections.readsFill and passes a fill
// the log marks refused as undecided. An unreadable fill or one with no
// exact match puts every sale released so far in doubt
// (docs/manual/alerts-and-dashboard.md, "What triggers an alert"). Never
// trust a partially decoded order ID. An ordinary order matches only if
// this log released it.
func (s sales) fill(account string, e event.Envelope, accepted, decided bool, releasedIDs map[string]bool, fillOrders map[string]string) (func() Alert, bool) {
	var p event.TargetWeightFillPayload
	err := read(e, targetWeightFillVersions, &p)
	sl := s[p.ClientOrderID]
	reused := err == nil && s.reused(fillOrders, p)
	if err == nil && !reused && !decided {
		fillOrders[p.FillID] = p.ClientOrderID
	}
	if err == nil && sl == nil && releasedIDs[p.ClientOrderID] {
		if !reused && decided && accepted && p.AccountID == account {
			fillOrders[p.FillID] = p.ClientOrderID
		}
		return nil, false
	}
	if err != nil || sl == nil || sl.released == nil {
		for _, candidate := range s {
			if candidate.released != nil {
				candidate.unreconciled = true
				candidate.unmatchedFill = true
			}
		}
		return nil, false
	}
	if reused {
		return nil, false
	}
	if !decided {
		sl.unreconciled, sl.disputed = true, true
		return nil, false
	}
	// A report again under a counted fill ID is a resend before it is
	// another account's fill: one that differs in anything, the account
	// included, disputes the count (risklimit.CheckFill).
	if counted, ok := sl.fills[p.FillID]; ok {
		if !counted.SameExecution(p) {
			sl.unreconciled, sl.disputed = true, true
		}
		return nil, false
	}
	if p.AccountID != account {
		sl.unreconciled = true
		return nil, false
	}
	if p.QuantityScale != sl.released.QuantityScale || p.Quantity > sl.released.Quantity-sl.filled {
		sl.unreconciled = true
		return nil, false
	}
	if !accepted {
		sl.unreconciled = true
		return nil, false
	}
	fillOrders[p.FillID] = p.ClientOrderID
	sl.fills[p.FillID] = p
	sl.filled += p.Quantity
	want, got := sl.released.Quantity, sl.filled
	filled, wanted := event.FormatQuantity(got, p.QuantityScale), event.FormatQuantity(want, p.QuantityScale)
	// The notice is written once the whole log is read: a firm remainder
	// only while the order may still fill and nothing in the log disputes
	// the count, and completion only while nothing disputes it
	// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
	return func() Alert {
		var state string
		switch {
		case sl.unreconciled:
			state = "but the reported fill quantities cannot be reconciled, so Check IBKR for this order and all its executions"
		case got >= want:
			state = "the sale is complete"
		case sl.complete():
			state = "and later fills in the log complete the sale"
		case sl.failed:
			state = "but IBKR has already ended the order, so the rest may never fill; Check IBKR for its executions before acting"
		case sl.filled > got:
			state = fmt.Sprintf("and later fills in the log bring it to %s, so %s still to fill", event.FormatQuantity(sl.filled, p.QuantityScale), event.FormatQuantity(want-sl.filled, p.QuantityScale))
		default:
			state = fmt.Sprintf("%s still to fill", event.FormatQuantity(want-got, p.QuantityScale))
		}
		return Alert{
			Key: "sale-filled:" + e.ID + "@" + account, Kind: KindSaleFilled, Lifecycle: LifecycleNotice, Severity: Routine, AccountID: account, At: e.EventTime,
			Title: fmt.Sprintf("%s: sale back to 98%% filled %s of %s (%s)", account, filled, wanted, p.InstrumentID),
			Body: fmt.Sprintf("Order %s sold %s %s at %.2f at %s (fill %s): %s of %s filled, %s.",
				p.ClientOrderID, event.FormatQuantity(p.Quantity, p.QuantityScale), p.InstrumentID, p.Price, p.FilledAt.UTC().Format(time.RFC3339), p.FillID, filled, wanted, state),
		}
	}, true
}

// reused reports whether the engine counted or may have counted p's fill
// ID for another order. If so, both sales are in doubt (risklimit.CheckFill,
// fail closed, AGENTS.md).
func (s sales) reused(fillOrders map[string]string, p event.TargetWeightFillPayload) bool {
	order, ok := fillOrders[p.FillID]
	if !ok || order == p.ClientOrderID {
		return false
	}
	for _, id := range []string{order, p.ClientOrderID} {
		if sl := s[id]; sl != nil && sl.released != nil {
			sl.unreconciled, sl.disputed = true, true
		}
	}
	return true
}

// lifecycle marks the first report that IBKR ended a released sale:
// canceled or invalid, by a venue's report (versions 2 and 4) that
// describes the order as released. The journal path requires orderLifecycles'
// acceptance even for an exact match. The envelope-only path cannot judge
// the engine's verdict and passes every decodable lifecycle report. The
// sale is not retried (ADR 0019, amended 2026-10-15: once per incident), so
// the owner checks the quantity again at IBKR
// (docs/manual/states-and-kill-switch.md, "Selling by hand safely", step 5).
// Every such report pages, a sale the log counts in full included: the
// count cannot rule out a doubt the log shows only later, so a full count
// changes the page's text, never whether it is raised. A terminal report
// naming a released sale on terms that contradict its release ends nothing
// but leaves that sale in doubt, an earlier report's failure notwithstanding
// (fail closed, AGENTS.md).
func (s sales) lifecycle(p event.LimitOrderLifecyclePayload) *sale {
	sl, ok := s[p.ClientOrderID]
	if !ok || sl.released == nil || !p.Terminal() {
		return nil
	}
	if !p.Describes(*sl.released) {
		sl.unreconciled = true
		return nil
	}
	if sl.failed {
		return nil
	}
	sl.failed, sl.successor = true, true
	return sl
}

// failureAlert keeps the original terminal report and attempt advice, but
// counts all accepted executions through the end of the log, including
// Boost's late fills (docs/manual/order-lifecycle.md, "What it does").
// An unreconciled subtotal cannot establish the engine's count
// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
// On a blocked history the page gives the orderRef check and the refusal in
// place of the recalculation and hand sale; a sale whose end the log may mark
// refused may be made again, so it gets the sale-pending tail and no stop.
func (sl *sale) failureAlert(account, instance string, e event.Envelope, p event.LimitOrderLifecyclePayload, attempt attemptAdvice) Alert {
	want, scale := sl.released.Quantity, sl.released.QuantityScale
	quantity := fmt.Sprintf("%s of %s filled.", event.FormatQuantity(sl.filled, scale), event.FormatQuantity(want, scale))
	count := "The engine counted " + quantity
	if sl.unreconciled {
		count = "This reader could verify " + quantity + " The engine may have counted more."
	}
	a := Alert{
		Key: "sale-failed:" + p.ClientOrderID + "@" + account, Kind: KindSaleFailed, Lifecycle: LifecycleAcknowledge, Severity: Urgent, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: sale back to 98%% failed (%s, %s)", account, p.Status, p.InstrumentID),
		Body: fmt.Sprintf("IBKR reported order %s %s at %s (%s). %s",
			p.ClientOrderID, p.Status, p.OccurredAt.UTC().Format(time.RFC3339), p.Message, count),
	}
	if sl.markedEnd {
		// risklimit.Gate.RetireSale frees the attempt of a sale retired as
		// never sent, so a refused report promises nothing (fail closed,
		// AGENTS.md).
		a.Body += " The log may mark this report refused, so the sale may still be working at IBKR, or the program may make it again under a new order reference: check IBKR's open orders for the instrument before acting."
	} else {
		a.Body += " The program will not try the sale again."
	}
	if sl.unmatchedFill {
		a.Body += " A fill could not be read or matched to a released sale. The reported fill quantities cannot be reconciled. Check IBKR for the executions of every sale released before that fill was logged."
	} else if sl.unreconciled {
		a.Body += " The reported fill quantities cannot be reconciled. Check IBKR for this order and all its executions."
	}
	// A full count is completion only when nothing disputes the count; an
	// excess fill still leaves the sale complete (more sold, not less).
	if sl.complete() {
		a.Title = fmt.Sprintf("%s: sale back to 98%% complete after IBKR reported %s (%s)", account, p.Status, p.InstrumentID)
		a.Body += " Counting every accepted fill in the log, the sale is complete. Do not place another order. Verify the executions at IBKR."
		a.Lifecycle = LifecycleNotice
		return a
	}
	a.Body += " After confirming nothing is working, check IBKR's executions for this order. This count leaves out any fill the engine refused."
	if sl.unreconciled {
		a.Body += " Do not rely on the quantity unfilled in the log."
	} else {
		a.Body += fmt.Sprintf(" Use the %s unfilled in the log as a cross-check only.", event.FormatQuantity(want-sl.filled, scale))
	}
	switch {
	case attempt.blocked() && sl.markedEnd:
		a.Body += " " + salePendingTail(attempt.checkRefs)
	case attempt.blocked():
		a.Body += " " + blockedLeadInSentence + ". " + handSaleSteps(account, instance, attempt)
	default:
		a.Body += " Before selling by hand, recalculate from IBKR's current holding, net liquidation and price (docs/manual/states-and-kill-switch.md, 'Selling by hand safely', step 5). At or below 98% of net liquidation, sell nothing. " + handSaleSteps(account, instance, attempt)
	}
	return a
}

// refused returns the page that the gate refused a planned sale as
// broker-holding, once: a sale refused at the gate spends its one attempt
// (ADR 0019, amended 2026-10-15), so the program never makes it again in that
// incident, engagement or alarm and the owner sells by hand, following the
// hand-sale steps. A refusal of an ordinary order, or of a sale for another
// reason, is the refusal alert alone. On a blocked history the page leads
// with the orderRef check and gives the refusal, not a sale by hand, and so
// does its title, which Pushover sends with one line
// (docs/manual/alerts-and-dashboard.md, "Pushover details").
func (s sales) refused(account, instance string, e event.Envelope, p event.OrderRefusedPayload, attempt attemptAdvice) (Alert, bool) {
	sl, ok := s[p.ClientOrderID]
	if !ok || sl.failed || p.Reason != event.RefusedBrokerHolding {
		return Alert{}, false
	}
	sl.failed = true
	sl.successor = sl.released != nil && p.AccountID == account
	hand := "if the account is still above 98% of net liquidation, sell back to 98% by hand (docs/runbooks/margin-warning.md)"
	if attempt.blocked() {
		hand = blockedLeadIn
	}
	a := Alert{
		Key: "sale-refused:" + p.ClientOrderID + "@" + account, Kind: KindSaleByHand, Lifecycle: LifecycleAcknowledge, Severity: Urgent, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: sale back to 98%% refused, sell by hand (%s)", account, p.InstrumentID),
		Body: fmt.Sprintf("The risk gate refused the %s sale back to 98%% of net liquidation (%s, order %s, sell %s %s) as %s: it is larger than IBKR's holding net of working sells. %s. The refusal spends this incident's one attempt, so the program will not try again: %s. %s",
			sl.planned.Sale.Kind, sl.planned.Sale.Trigger, p.ClientOrderID, event.FormatQuantity(p.Quantity, p.QuantityScale), p.InstrumentID, p.Reason, p.Detail, hand, handSaleSteps(account, instance, attempt)),
	}
	if attempt.blocked() {
		a.Title = fmt.Sprintf("%s: sale back to 98%% refused, check IBKR by orderRef first (%s)", account, p.InstrumentID)
	}
	return a, true
}

// byHandAlert states a sale back to 98% withheld for a reason that counts as
// the attempt (event.SaleWithheldPayload.Attempted): the program never tries
// it again automatically, so the owner sells by hand (ADR 0019, amended
// 2026-10-15, "No order when it cannot be checked"). A sale withheld because
// IBKR's net liquidation or mark is not strictly positive is not an attempt,
// but nothing sells until a positive snapshot comes, so it pages too, once
// per sale (its tag and instrument): the hand-sale steps stop the adapter,
// then the engine, first, so the sale decided again cannot go out beside the
// owner's. A sale withheld beside a listed sell (unknown-working-sell) says
// the listed sell may be the program's own and recalculates before any hand
// sale (listedSellHand). Any other reason decides again, has nothing to
// sell, or lapsed, and raises no alert here: a lapse goes in the daily
// summary. On a blocked
// history the not-positive page gives the sale-pending tail and no stop, as
// its sale may still go out; the attempted pages lead with the orderRef check
// and give the refusal, and an unknown working sell is not to be cancelled or
// settled before that check, since it may be the earlier sale itself. On a
// blocked history the title leads with the orderRef check too, since Pushover
// sends the title and one line (docs/manual/alerts-and-dashboard.md,
// "Pushover details").
func byHandAlert(account, instance string, e event.Envelope, p event.SaleWithheldPayload, attempt attemptAdvice) (Alert, bool) {
	if p.Reason == event.SaleWithheldNotPositive {
		hand := "; if you must sell by hand now: " + handSaleSteps(account, instance, attempt)
		if attempt.blocked() {
			hand = ". " + salePendingTail(attempt.checkRefs)
		}
		a := Alert{
			Key: "sale-by-hand:" + p.Reason + ":" + p.Tag + ":" + p.InstrumentID + "@" + account, Kind: KindSaleByHand, Lifecycle: LifecycleAcknowledge, Severity: Urgent, AccountID: account, At: e.EventTime,
			Title: fmt.Sprintf("%s: sale of %s withheld, sell by hand (%s)", account, p.InstrumentID, p.Reason),
			Body: fmt.Sprintf("The %s sale back to 98%% of %s (%s, order %s) was not placed: IBKR reported a net liquidation or mark of zero or less, so the shares to keep cannot be worked out. %s. It is not an attempt: the sale is decided again from the next positive IBKR snapshot while what fired it is in force, and until one comes nothing sells. Check the account at IBKR%s",
				p.Kind, p.InstrumentID, p.Trigger, p.ClientOrderID, p.Detail, hand),
		}
		if attempt.blocked() {
			a.Title = fmt.Sprintf("%s: sale of %s withheld, check IBKR by orderRef first (%s)", account, p.InstrumentID, p.Reason)
		}
		return a, true
	}
	if !p.Attempted() {
		return Alert{}, false
	}
	check := "IBKR's values could not be read"
	hand := "act by hand at IBKR now and sell back to 98% of net liquidation (docs/runbooks/margin-warning.md)"
	if p.Reason == event.SaleWithheldUnknownWorkingSell {
		check = fmt.Sprintf("CONTAINMENT REQUIRED: IBKR lists a sell of %s, which may be this program's own released sale or one placed elsewhere", p.InstrumentID)
		hand = listedSellHand
	}
	if attempt.blocked() {
		hand = blockedLeadIn
	}
	a := Alert{
		Key: "sale-by-hand:" + e.ID + "@" + account, Kind: KindSaleByHand, Lifecycle: LifecycleAcknowledge, Severity: Urgent, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: sale of %s withheld, sell by hand (%s)", account, p.InstrumentID, p.Reason),
		Body: fmt.Sprintf("The %s sale back to 98%% of %s (%s, order %s) was not placed: %s. %s. It counts as this incident's one attempt, so the program will not try again: %s. %s",
			p.Kind, p.InstrumentID, p.Trigger, p.ClientOrderID, check, p.Detail, hand, handSaleSteps(account, instance, attempt)),
	}
	if p.Reason == event.SaleWithheldUnknownWorkingSell {
		// The listed sell's holding may be flat, short or already covered,
		// and Pushover shows the title and one line, so the title sends the
		// owner to IBKR before any hand sale (ADR 0019, note of 2026-12-25,
		// rule 2: "check IBKR and decide by hand";
		// docs/manual/alerts-and-dashboard.md, "Pushover details").
		a.Title = fmt.Sprintf("%s: sale of %s withheld, check IBKR before any sale (%s)", account, p.InstrumentID, p.Reason)
	}
	if attempt.blocked() {
		a.Title = fmt.Sprintf("%s: sale of %s withheld, check IBKR by orderRef first (%s)", account, p.InstrumentID, p.Reason)
	}
	return a, true
}

// attemptAdvice is what a page's hand-sale steps say of operator approve's
// -sale-attempted (text), or, on a blocked history, the earlier sales of the
// incident that a listing after their release could name (checkRefs): the
// operator tool then refuses approval from the log (restart.ReadEndState;
// ADR 0019, amended 2026-10-17, reading 4), so the page says no approval
// step and names those sales for the orderRef check instead. checkRefs is
// the page's own copy, taken when the advice is given, so a later listing
// cannot rewrite a page already raised.
type attemptAdvice struct {
	text      string
	checkRefs []string
}

// blocked reports whether the advice is from a blocked history.
func (a attemptAdvice) blocked() bool { return len(a.checkRefs) > 0 }

var (
	// attemptUnspent is for a sale that is the incident's one sale back to
	// 98%, with no attempt of it in the log: the tool accepts the flag.
	attemptUnspent = attemptAdvice{text: "Also add -sale-attempted to that command: your sale stands for the incident's one sale back to 98%, and the log records no attempt of it, so without the flag the fresh run could make that sale too. Leave it out only if you clear the incident (-clear-incident), or if the tool says the log has recorded an attempt since."}
	// attemptSpent is for an incident's sale whose attempt the log records:
	// the tool refuses the flag and carries the attempt itself, unless the
	// adapter's settlement takes the attempt back (restart.ReadEndState).
	attemptSpent = attemptAdvice{text: "In that command leave -sale-attempted out: the log already records the attempt of this incident's one sale back to 98%, so the tool carries it and refuses the flag. Only if you also give -never-sent, and it settles this very sale as never sent, add -sale-attempted after all."}
	// attemptHeld is for an incident's sale whose attempt stays spent for the
	// rest of the log (incidentSale.held): no settlement takes it back, so
	// the tool refuses the flag even with -never-sent
	// (restart.ReadEndState).
	attemptHeld = attemptAdvice{text: "In that command leave -sale-attempted out: the log already records the attempt of this incident's one sale back to 98%, so the tool carries it and refuses the flag. A sale of this incident may have reached IBKR, so the attempt stays spent even with -never-sent: leave the flag out then too."}
	// attemptNotIncidents is for any other sale: the flag would state an
	// incident's sale, and the tool refuses it on a log that ended Normal.
	attemptNotIncidents = attemptAdvice{text: "In that command leave -sale-attempted out: the flag states an incident's one sale back to 98%, and this is not an incident's sale."}
)

// listedSellHand is what a page withheld beside a listed sell
// (unknown-working-sell) tells the owner to do on a history that is not
// blocked. The engine withholds an incident's or engagement's sale beside any
// listed sell of the instrument, whoever placed it, the program's own
// released sale included, and before any sizing check, so with the account
// flat or short too (ADR 0019, note of 2026-12-25, rule 1). The listed sell
// may fill, so the page never says who released it and never sizes a sale:
// after the stops the owner cancels every listed sell, never leaving one to
// fill, since on a flat or short holding, or past the excess, its fill
// oversells ("Selling by hand safely", step 3), then checks IBKR's open
// orders, executions and current holding, recalculates, and sells by hand
// only what is still over 98% (rule 2, "check IBKR and decide by hand";
// docs/manual/states-and-kill-switch.md, "Selling by hand safely", steps 1
// and 5).
const listedSellHand = "sell nothing by hand yet: first stop the adapter, then the engine (steps below), cancel every listed sell and confirm none is open, cancel-pending included; then check IBKR's open orders, executions (fills) and the current holding, since a listed sell may have filled before its cancel, and recalculate from IBKR's current holding, net liquidation and price (docs/manual/states-and-kill-switch.md, 'Selling by hand safely', step 5); if the holding is at or below 98% of net liquidation, flat or short included, sell nothing; only if a sale is still needed, sell back to 98% by hand the part over 98% (docs/runbooks/margin-warning.md)"

// blockedLeadIn opens the advice of a page on a blocked history where the
// program will not make the sale: an earlier sale of the incident may have
// filled, so the owner checks IBKR by orderRef before anything else (ADR
// 0019, amended 2026-10-17, reading 4); blockedLeadInSentence is it as a
// sentence of its own.
const (
	blockedLeadIn         = "an earlier sale may have filled, so check IBKR by orderRef first (steps below)"
	blockedLeadInSentence = "An earlier sale may have filled, so check IBKR by orderRef first (steps below)"
)

// salePendingTail closes a blocked history's page on which the program's own
// protective sale may still go out: an urgent alarm, a sale withheld as stale
// or for values that are not positive, a rejection while the program's sells
// still go, or a failure whose end the log may mark refused. It gives no stop
// command and no unit, since a stop between the sale's release and its send
// strands it, and no sale by hand, since approval from the log is blocked:
// the owner checks the earlier sales refs by orderRef and raises it
// (docs/manual/restart.md, "A listing that could name the sale";
// docs/manual/states-and-kill-switch.md, "Selling by hand safely").
func salePendingTail(refs []string) string {
	return "If the sale is withheld, do not sell by hand: approval from this history is blocked. Check IBKR open orders and executions by orderRef for " + strings.Join(refs, ", ") + ", and raise it (docs/manual/restart.md, \"A listing that could name the sale\")."
}

// incidentSale follows the incident the log is in, as restart.ReadEndState
// folds it, and whether its one sale back to 98% was attempted, so a page
// names -sale-attempted only where restart.ProposeApproval accepts it (ADR
// 0019, amended 2026-10-15; docs/manual/states-and-kill-switch.md, "Selling
// by hand safely", step 6).
type incidentSale struct {
	id          string
	attempted   bool
	order       string // the client order ID of the attempt this log planned
	retirements restart.SaleRetirements
	// refused holds the orders a retirement the log marks refused names:
	// no later retirement of them takes the attempt back. held is set once
	// the attempt's own retirement is so refused: that sale may have reached
	// the venue, so the attempt stays spent whatever becomes of a later sale
	// (restart.ReadEndState; ADR 0019, amended 2026-10-15).
	refused map[string]bool
	held    bool
	// sales are the incident's sales this log planned; passed those whose
	// retirement the log or the engine's rule refused and that no applied
	// retirement has counted since (counted). The next sale planned spends
	// the attempt for each one passed: it may have reached the venue
	// (restart.ReadEndState, countPassed; ADR 0019, amended 2026-10-15).
	sales, passed, counted map[string]bool
	// blocked holds, sorted, the incident's sales this log planned that a
	// broker listing after their release could name without identifying
	// them: the operator tool then refuses approval from the log, whatever
	// follows (restart.ReadEndState; ADR 0019, amended 2026-10-17, reading
	// 4). It is read from the log alone and only grows within a read.
	blocked []string
}

// listed takes the orders a listing could name (restart.SaleRetirements.Observe)
// and keeps those that are the incident's sales. Any other order, an
// ordinary one or an alarm's or a kill-switch engagement's sale, does not
// block the incident's approval.
func (i *incidentSale) listed(could []string) {
	for _, id := range could {
		if i.sales[id] && !slices.Contains(i.blocked, id) {
			i.blocked = append(i.blocked, id)
		}
	}
	slices.Sort(i.blocked)
}

// KindHistoryBlocked is the page a broker listing raises when it could name
// an incident's sale released before it without identifying it: the operator
// tool then refuses approval from the log whatever follows (restart.ReadEndState;
// ADR 0019, amended 2026-10-17, reading 4; docs/manual/restart.md, "A listing
// that could name the sale").
const KindHistoryBlocked Kind = "history-blocked"

// blockedAlert is the page record e raises when it adds to the sales the
// history holds blocked: it names every one as an orderRef to check, so the
// latest such page names at least the operator tool's list. Its title carries
// both cues the phone lines' openers name (readFullAlertFirst,
// readEveryAlertFirst). It gives no stop: a running engine is unchanged by
// the block and only a new approval is refused, and a stop would strand the
// program's own protective sale (docs/manual/restart.md, "A listing that
// could name the sale"). The key carries the record's place in the log, so a
// record delivered again is a new page that no earlier acknowledgement
// covers. It repeats until acknowledged and never ends within the log: only
// a first run, which begins a new log, ends the block.
func (i *incidentSale) blockedAlert(e event.Envelope, account string) Alert {
	key := fmt.Sprintf("%s:%s:%d@%s", KindHistoryBlocked, e.ID, e.Sequence, account)
	refs := strings.Join(i.blocked, ", ")
	body := fmt.Sprintf("Broker snapshot record %s, recorded at %s, could list the incident's sale(s) %s, released before it, without identifying them, so the operator tool refuses approval from this log whatever follows: approval from this history is blocked. A running engine is unchanged by it and only a new approval is refused. This page gives no stop, although the tool's refusal says to keep the adapter and engine stopped: a running engine's own sale (Boost's exit, the margin alarm's sale back to 98%%) may still go, and a stop would strand it. Place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run. Check IBKR open orders and executions by orderRef for %s, and raise it (docs/manual/restart.md, \"A listing that could name the sale\").",
		e.ID, e.RecordedAt.UTC().Format(time.RFC3339), refs, refs)
	return Alert{
		Key: key, Kind: KindHistoryBlocked, Lifecycle: LifecycleRepeat, Severity: Urgent, AccountID: account, At: e.EventTime, Repeat: true,
		Title: fmt.Sprintf("%s: approval from this history is blocked, check IBKR by orderRef first", account),
		Body:  body + acknowledgeLine(key), blockedRefs: refs,
	}
}

// approved takes the incident the run's approval carries in force. An
// approval that carries none changes nothing, as the tool folds it.
func (i *incidentSale) approved(in *event.IncidentInForce) {
	if in == nil {
		return
	}
	i.opened(in.IncidentID)
	if in.IncidentID == i.id {
		i.attempted, i.order = in.SaleAttempted != nil && *in.SaleAttempted, ""
	}
}

// opened takes a strategy.engine.state record: the first one out of Normal is
// the incident, and later ones are the same incident.
func (i *incidentSale) opened(recordID string) {
	if i.id == "" {
		i.id = recordID
	}
}

// planned and withheld record an attempt of the incident's sale, and retired
// takes back the one this log planned, when the engine applies the retirement
// (targetweight.RetirementVerdict): any other leaves it spent (fail closed,
// AGENTS.md). Rules 1.41.0 and earlier could plan a later sale after a
// refused retirement (targetweight.BoostRulesVersion), so a sale planned after one
// leaves the attempt spent for the rest of the log, whatever becomes of the
// later sale, as the operator tool reads it (restart.ReadEndState).
func (i *incidentSale) planned(p event.OrderPlannedPayload) {
	if p.Sale != (event.SaleFigures{}) && i.id != "" && p.Tag == i.id {
		for id := range i.passed {
			if id != p.ClientOrderID {
				i.count(id)
				i.held = true
			}
		}
		i.attempted, i.order = true, p.ClientOrderID
		if i.sales == nil {
			i.sales = map[string]bool{}
		}
		i.sales[p.ClientOrderID] = true
	}
}

// refuse records that a retirement of the incident's sale id retired
// nothing, unless an applied retirement counted the sale already.
func (i *incidentSale) refuse(id string) {
	if !i.sales[id] || i.counted[id] {
		return
	}
	if i.passed == nil {
		i.passed = map[string]bool{}
	}
	i.passed[id] = true
}

// count records that the incident's sale id is retired, and no longer
// passed.
func (i *incidentSale) count(id string) {
	delete(i.passed, id)
	if i.counted == nil {
		i.counted = map[string]bool{}
	}
	i.counted[id] = true
}

func (i *incidentSale) withheld(p event.SaleWithheldPayload) {
	if i.id != "" && p.Tag == i.id && p.Attempted() {
		i.attempted = true
	}
}

func (i *incidentSale) retired(inputID string, p event.OrderRetiredPayload) {
	id := p.ClientOrderID
	if i.refused[id] {
		i.refuse(id)
		if i.attempted && id == i.order {
			i.held = true
		}
		return
	}
	if i.held {
		return
	}
	if !i.retirements.Retire(inputID, p) {
		i.refuse(id)
		return
	}
	if i.sales[id] {
		i.count(id)
	}
	if i.attempted && id == i.order {
		i.attempted, i.order = false, ""
	}
}

// refusedRetirement takes retirement e, which the log marks refused: it
// retired nothing, whatever its schema version, and no later retirement of
// its order takes the attempt back, as restart.ReadEndState reads it (ADR
// 0027, note of 2026-12-17). One whose order ID does not decode may be the
// attempt's, and the tool refuses the log at it, so no later retirement takes
// the attempt back (fail closed, AGENTS.md).
func (i *incidentSale) refusedRetirement(e event.Envelope) {
	var named struct {
		ClientOrderID string `json:"client_order_id"`
	}
	if json.Unmarshal(e.Payload, &named) != nil {
		i.held = true
		return
	}
	if i.refused == nil {
		i.refused = map[string]bool{}
	}
	i.refused[named.ClientOrderID] = true
	i.refuse(named.ClientOrderID)
	if i.attempted && named.ClientOrderID == i.order {
		i.held = true
	}
}

// adviceFor is the advice for a hand sale in place of the program's sale
// tagged tag: the incident's ID, or a kill-switch engagement's or an alarm's
// (risklimit.Gate.SaleTag). A blocked history comes first, whatever the
// tag: the operator tool refuses approval from the whole log.
func (i *incidentSale) adviceFor(tag string) attemptAdvice {
	switch {
	case len(i.blocked) > 0:
		return attemptAdvice{checkRefs: slices.Clone(i.blocked)}
	case i.id == "" || tag != i.id:
		return attemptNotIncidents
	case i.attempted && i.held:
		return attemptHeld
	case i.attempted:
		return attemptSpent
	}
	return attemptUnspent
}

// adviceOn is the advice for a hand sale of instrument on a page about no
// sale back to 98%: the incident's when the state in force freezes the
// instrument, as the gate tags a sale then. A blocked history comes first,
// as in adviceFor.
func (i *incidentSale) adviceOn(instrument string, inForce *gateState) attemptAdvice {
	if len(i.blocked) == 0 && (inForce == nil || !inForce.freezes(instrument)) {
		return attemptNotIncidents
	}
	return i.adviceFor(i.id)
}
