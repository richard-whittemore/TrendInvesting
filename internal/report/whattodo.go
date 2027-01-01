package report

import (
	"regexp"
	"sort"
	"strings"
)

// whatToDoEntry is one row of whatToDo: the title's format, the sentence, the
// clauses by the title's last value, and the byHand mark.
type whatToDoEntry struct {
	format, do string
	by         map[string]string
	byHand     *byHand
}

// byHand marks a page whose text may speak of a sale the owner makes by hand,
// which a program order could cross: each of its clauses carries the guard
// steps, to stop the adapter, then the engine, and no word of a sale before
// them (states-and-kill-switch.md, "Selling by hand safely", step 1). A page
// whose text says sell, sale, "by hand" or "hand sale" and is not marked fails
// the table's test, so such a page cannot be added without the mark; a clause
// that only mentions a sale without ordering one is named in exempt, with the
// reason it needs no guard and the phrases it may keep, and a guarded clause
// that tells of a sale before its guard names the phrases in describes with
// the reason. The test checks the words of the text and their order; it
// cannot tell an order to sell worded without them, which review catches.
type byHand struct {
	// exempt and describes map a clause (a key of the entry's by, or "" for
	// the sentence alone and any value the table does not know).
	exempt, describes map[string]allowance
}

// allowance is the reason a clause may keep some words of a sale, and the
// phrases it keeps; the test fails the clause if it says more, or no longer
// says a phrase.
type allowance struct {
	reason  string
	phrases []string
}

// acknowledgeAlert points to the server procedure for identifying a masked
// key (alerts-and-dashboard.md, "Account numbers on the phone").
const acknowledgeAlert = `Run operator acknowledge with the full key, looking it up on the server if the phone shows [redacted] (alerts and dashboard, "Account numbers on the phone")`

// readFullAlertFirst opens the phone line of every page whose body can say
// approval from this history is blocked: Pushover sends only the title, one
// line, where the full text is and the key, so the line names no stop,
// order, resume or fresh run before the owner reads the full alert, and the
// orderRef check only once it can be read (ADR 0019, amended 2026-10-17,
// reading 4; docs/manual/alerts-and-dashboard.md, "Pushover details").
const readFullAlertFirst = "Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it"

// readEveryAlertFirst opens the phone line of every page whose body cannot
// say approval from this history is blocked but whose line names an order, a
// cancel, a fresh run, a resume, an engine or adapter start, a hand sale, or
// a runbook, manual row or table that leads to one: only another alert can
// say the history is blocked, so the line holds the owner from all of those
// until every alert is read, and fails closed when they cannot all be read
// (ADR 0019, amended 2026-10-17, reading 4; fail closed, AGENTS.md;
// docs/manual/alerts-and-dashboard.md, "Pushover details"). A listing that
// blocks the history raises its own page (KindHistoryBlocked); a refusal of
// the operator tool's for another reason is not announced.
const readEveryAlertFirst = "Read this alert and every other alert first: if any says approval from this history is blocked or \"check IBKR by orderRef first\", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it"

// everyAlertFirst puts line behind readEveryAlertFirst: the line's own steps
// come only after "; otherwise ", with its first letter lowercased.
func everyAlertFirst(line string) string {
	return readEveryAlertFirst + "; otherwise " + strings.ToLower(line[:1]) + line[1:]
}

// handSaleStop is the guard a hand sale waits for (states-and-kill-switch.md,
// "Selling by hand safely", step 1).
const handSaleStop = "stop the adapter, then the engine (\"Selling by hand safely\", step 1, with its guard)"

// recheckAfterCancel follows a cancel: the earlier sale may have filled, so
// the executions are checked by orderRef before any sale, and where they
// cannot be, both stay stopped (states-and-kill-switch.md, "Selling by hand
// safely", step 5; fail closed, AGENTS.md).
const recheckAfterCancel = "check IBKR's executions by orderRef and the holding again, and sell by hand only the part over 98% of net liquidation; if you cannot check them, keep both stopped and raise it"

// recheckListed follows the cancel of every sell listed beside a withheld
// sale (unknown-working-sell), never left to fill, since its fill on a flat
// or short holding, or past the excess, oversells ("Selling by hand safely",
// step 3): a listed sell, perhaps the program's own, may have filled first, and the withhold is decided before the holding is looked at,
// so the account may be flat or short; the owner checks IBKR's fills and
// holding and recalculates before any hand sale, and sells nothing at or
// under 98%, which a flat or short holding is too (ADR 0019, note of
// 2026-12-25, rules 1 and 2; states-and-kill-switch.md, "Selling by hand
// safely", step 5; fail closed, AGENTS.md). The phone line has no room for
// more: the page's full text says it in full.
const recheckListed = "check fills and holding, recalculate: at or under 98%, sell nothing, else sell by hand only the excess; if you cannot check, keep both stopped, raise it"

// noResumeTail ends a hand sale's line: the full alert gives the approval
// command, the phone does not (states-and-kill-switch.md, "Selling by hand
// safely", step 6).
const noResumeTail = "never resume the stopped run; the full alert says how to start again"

// blockedAdvice is the end of both blocked lines: the full alert and the
// orderRef check, then the hand-off (docs/manual/restart.md).
const blockedAdvice = "place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (docs/manual/restart.md)."

// blockedStopFirst is the stop of a blocked page whose sale the program will
// not make, as the refusal orders it (ADR 0019, amended 2026-10-17, reading 4).
const blockedStopFirst = "first " + handSaleStop + ", and keep both stopped."

// whatToDo pairs each alert title's format with what the owner does now: the
// first sentence of the "What you do" cell of that title's row in the owner's
// manual, as a phone shows it (a link's text without its target, no backticks
// or bold). Pushover, the size-capped channel, sends this sentence in place
// of the full text (docs/manual/alerts-and-dashboard.md, "Pushover details").
// The IBKR-unreachable page opens with the refusal, then gives the healer
// journal for diagnosis, the scheduled wait and the developer hand-off.
// The stand-down explanation stays in the manual ("Pushover details").
// A row whose cell gives one clause per value of the title's last value (a
// margin cushion's level, a withheld sale's reason) has them in by, keyed by
// that value, after the cell's first sentence in do when the cell opens with
// one; a value by does not know takes the fallback. internal/manualaudit
// holds every internal/report title to its row's sentence, so a title or a
// row changed alone fails the audit.
var whatToDo = []whatToDoEntry{
	{"%s: reconciliation %s (%s)",
		everyAlertFirst("Follow docs/runbooks/reconciliation.md, \"First, in every case\"."), nil, nil},
	{"%s: order refused (%s)",
		everyAlertFirst("Look the reason up in \"Which chapter explains each alert\" in the alerts chapter; that chapter's table says what to do."), nil, nil},
	{"%s: no recorded mark for %s",
		everyAlertFirst("Check the adapter is receiving prices (journalctl -u ti-adapter-boost, or ti-adapter@<instance> for an IRA); then the runbook."), nil, nil},
	{"%s: sale of %s withheld (%s)",
		readFullAlertFirst + "; otherwise check the Gateway and the adapter; if snapshots stay old and you must sell by hand, first stop the adapter, then the engine (\"Selling by hand safely\", step 1, with its guard), or the sale decided from the next good snapshot can go out beside yours.", nil, &byHand{}},
	{"%s: engine %s (%s)",
		everyAlertFirst(acknowledgeAlert + ", then follow the halted-account runbook."), nil, nil},
	{"%s: order %s rejected, two orders in a row; Boost buys stopped",
		readFullAlertFirst + "; otherwise find the reason in IBKR's order log (journal-query orders lists the rejections) and fix it.", nil, nil},
	{"%s: order %s rejected: another rejection while Boost's buys are stopped (%s since the stop)",
		readFullAlertFirst + "; otherwise find the reason in IBKR's order log (journal-query orders lists the rejections), fix it, then read the full alert for how to start again.", nil, nil},
	{"%s: decision withheld (%s)",
		everyAlertFirst("Look the reason up in \"Why a decision was withheld\" in the alerts chapter; that chapter says what to do."), nil, nil},
	{"%s: no engine heartbeat",
		"systemctl status ti-engine@<instance> and journalctl -u ti-engine@<instance>.", nil, nil},
	{"%s: the orders in the journal cannot be read",
		readFullAlertFirst + "; otherwise check all open orders and executions at IBKR, and each order reference the warning names.", nil, nil},
	{"%s: the reporter cannot read the journal",
		"Check the file with sudo -u ti-trader journal-query (journal-query); never edit it.", nil, nil},
	{"%s: the run's settings file is missing",
		everyAlertFirst("Write run.env back as docs/runbooks/durable-log.md, \"Restarting an engine\", says; the next firing follows the log."), nil, nil},
	{"%s: the reporter cannot check the heartbeat",
		"Install a build whose calendar covers the year.", nil, nil},
	{"%s: the reporter cannot deliver to %s",
		"Fix that channel's line in secrets.env (alerts and dashboard, \"Where alerts go\", names each channel's), or the unit's -channel; the next firing delivers to it everything it missed.", nil, nil},
	{"%s: the reporter's -channel names %s more than once",
		"Remove the extra entry from the unit's -channel; the first entry is the one used.", nil, nil},
	{"%s: Flex token expiry date %s",
		"Record the expiry date from this account's paper login in reporter.env as YYYY-MM-DD.", nil, nil},
	{"%s: Flex token %s on %s",
		"Generate a new token with this account's paper login and update the expiry date in reporter.env.", nil, nil},
	{"%s: no Flex reading began on the last trading morning (ti-flex@%s.service)",
		"Read journalctl -u ti-flex@<instance>: if the reader failed before it began, its failed-unit page says why; otherwise unlock the secrets if a boot left them locked, enable the reader's timer again if systemctl list-timers does not list it, then sudo systemctl start ti-flex@<instance> and check it read.", nil, nil},
	{"%s: the history of earlier runs is unavailable",
		everyAlertFirst("If the reason says the earlier log repeats a key, leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it (docs/runbooks/durable-log.md, \"A log that repeats a key\"); if the full text names no earlier log, keep the log it names unchanged and stop for a person, unless the full text says otherwise; otherwise restore the earlier log as the full text says, before any restart."), nil, nil},
	{"%s: a restored log looks newer than the current run",
		everyAlertFirst("Before any restart, restore the log again from its backup with sudo rsync -a --chown=ti-trader:ti-trader (or sudo cp -p then sudo chown ti-trader:ti-trader), or set its time back with sudo touch -d '<a time before the current log's>' <restored log>, and check with ls -l --time-style=full-iso that it is older than the current log (alerts and dashboard, \"The history across restarts\")."), nil, nil},
	{"%s: rebalance withheld (%s)",
		everyAlertFirst("Read the reason in the title and the row of that reason in the chapter that explains it."), nil, nil},
	{"%s: reading after the close could not stand for the close",
		"Read this alert's full text on the reporter's other channels for the reason, and fix its cause before the month's last session.", nil, nil},
	{"%s: %s withheld this month (missing mark: %s — %s)",
		acknowledgeAlert + ".", nil, nil},
	{"%s: the server's clock failed its check",
		"Run the check by hand and fix the time syncing, or on the Mac mini turn on the Mac's automatic date and time (server, \"The clock\").", nil, &byHand{exempt: map[string]allowance{"": {"the clock check run by hand, not an order", []string{"Run the check by hand"}}}}},
	{"%s: IB Gateway is logged out",
		everyAlertFirst("Check the selected login on IBKR's website, log out of any other session with the paper username; only if the Gateway's journal says login retries stopped, delete /var/lib/ti-gateway/login-failures; then run sudo systemctl restart ti-gateway (server, \"The Gateway is logged out\")."), nil, nil},
	{"%s: sell of %s incomplete after the session ending %s (%s shares outstanding)",
		"Stop the account's adapter (sudo systemctl stop ti-adapter@<instance>), then its engine (sudo systemctl stop ti-engine@<instance>).", nil, nil},
	{"%s: sell of %s released for sending, state unverified (latest session read ending %s)",
		"Stop the account's adapter (sudo systemctl stop ti-adapter@<instance>), then its engine (sudo systemctl stop ti-engine@<instance>).", nil, nil},
	{"%s: operator clearance %s refused",
		"Read the order IDs this clearance names in the full text, check which of them IBKR never received, then journal a corrected clearance.", nil, nil},
	{"%s: operator clearance %s not read",
		"Read the order IDs this clearance names in the full text, check which of them IBKR never received, then journal a corrected clearance.", nil, nil},
	{"%s: venue report %s not read",
		readFullAlertFirst + "; otherwise look in IBKR at the order this report names in the full text, or at every order around the time the full text gives when the ID is empty.", nil, nil},
	{"%s: order %s retired (%s)",
		"Before acting, check IBKR open orders and executions by orderRef (the client order ID), since the order may have reached IBKR, and never approve a fresh run from this notice alone; heed any page saying approval from this history is blocked, and if it was retired because its session was over, find out why it could not go out on its day (usually the link to IBKR was down; see paper trading).", nil, nil},
	{"%s: order %s acknowledged",
		"Nothing.", nil, nil},
	{"%s: order %s not acknowledged",
		"Look in IBKR for an order whose orderRef is the client order ID before placing anything by hand: a second order with the same tag is one reconciliation cannot explain.", nil, &byHand{exempt: map[string]allowance{"": {"it asks for a look in IBKR before any hand order, not a sale", []string{"placing anything by hand"}}}}},
	{"%s: IB Gateway reset wait",
		"Let the bounded reset wait finish.", nil, nil},
	{"%s: margin cushion %s", "", map[string]string{
		"warning": "Warning: check the account at IBKR the same day.",
		"urgent":  "Urgent: " + strings.ToLower(readFullAlertFirst[:1]) + readFullAlertFirst[1:] + "; otherwise the automatic sale may go at once, wait for a fresh account reading, or be left to you, so read this alert's full text and the sale's own alerts; if they say it waits and it matters now, or that you must sell, first stop the adapter, then the engine (\"Selling by hand safely\", step 1, with its guard), and only then sell back to 98% by hand.",
		"clear":   "Clear: nothing (docs/runbooks/margin-warning.md).",
	}, &byHand{exempt: map[string]allowance{
		"":        {"an unknown level takes the fallback, which names no sale", nil},
		"warning": {"it asks for a look at the account the same day, with no sale", nil},
		"clear":   {"the cushion is back, so there is no sale to make", nil},
	},
		describes: map[string]allowance{
			"urgent": {"it tells of the program's own sale, which the page cannot say went, waits or is left to the owner, before the guard that any sale by hand waits for", []string{"the automatic sale may go at once", "the sale's own alerts"}},
		}}},
	{"%s: broker snapshot could not read %s",
		"Read the values the title names in IBKR's own app, then check IB Gateway and the adapter's journal (journalctl -u ti-adapter-boost, or ti-adapter@<instance> for an IRA).", nil, nil},
	{"%s: broker snapshot record could not be read",
		everyAlertFirst("Look at the account in IBKR's own app and read the adapter's journal (journalctl -u ti-adapter-boost, or ti-adapter@<instance> for an IRA); if the adapter has stopped, settle it by the IBKR adapter chapter, \"Every stop, and the command that settles it\", the row \"the engine refused the input\", then, after an approved fresh run of the engine, the row \"awaits its reply from an earlier engine run\"."), nil, nil},
	{"%s: sale back to 98%% released for sending (%s)",
		"Find the client order ID in the full alert on your private ntfy server or the dashboard, then check IBKR for an order with that order reference.", nil, nil},
	{"%s: sale back to 98%% released, not sent (%s)",
		everyAlertFirst("If the account really is borrowed and needs it, stop the adapter, then the engine (\"Selling by hand safely\", step 1, with its guard), and only then sell back to 98% by hand at IBKR."), nil, &byHand{}},
	{"%s: sale back to 98%% filled %s of %s (%s)",
		"Check IBKR for this order and its executions before acting: a fill after IBKR ended the order, or one whose count is in doubt, may bring no further alert.", nil, nil},
	{"%s: sale back to 98%% failed (%s, %s)",
		readFullAlertFirst + "; otherwise check the account at IBKR; if it is still above 98%, stop the adapter, then the engine, before any hand sale (\"Selling by hand safely\", step 1; the kill switch does not stop the sale back to 98%).", nil, &byHand{}},
	{"%s: sale back to 98%% complete after IBKR reported %s (%s)",
		"Check IBKR's executions and do not place another order.", nil, nil},
	{"%s: sale back to 98%% refused, sell by hand (%s)",
		readFullAlertFirst + "; otherwise, before any hand sale, " + handSaleStop + "; then check the holding at IBKR and, if the account is still above 98%, cancel every open order on the instrument, confirm none is open, " + recheckAfterCancel + "; " + noResumeTail + ".", nil, &byHand{}},
	{"%s: sale back to 98%% refused, check IBKR by orderRef first (%s)",
		"Approval from this history is blocked: " + handSaleStop + ", keep both stopped, " + blockedAdvice, nil, nil},
	{"%s: sale of %s withheld, sell by hand (%s)",
		readFullAlertFirst + "; otherwise, before any hand sale, " + handSaleStop + ".", map[string]string{
			"broker-values-unreadable":   "broker-values-unreadable: no retry; cancel every open order on the instrument, confirm none is open, " + recheckAfterCancel + "; " + noResumeTail + ".",
			"non-positive-broker-values": "non-positive-broker-values: the program decides the sale again from the next positive IBKR snapshot; check the account at IBKR, and sell by hand only after those two stops, or its sale can go out beside yours.",
		}, &byHand{}},
	{"%s: sale of %s withheld, check IBKR before any sale (%s)",
		readFullAlertFirst + "; otherwise, before any hand sale, " + handSaleStop + ".", map[string]string{
			"unknown-working-sell": "unknown-working-sell: CONTAINMENT REQUIRED: a listed sell may be this program's; cancel each until none is open, " + recheckListed + "; " + noResumeTail + ".",
		}, &byHand{}},
	{"%s: approval from this history is blocked, check IBKR by orderRef first",
		"Approval from this history is blocked: " + blockedAdvice, nil, nil},
	{"%s: state at reporter start (approval from this history is blocked): %s",
		"Approval from this history is blocked: " + blockedAdvice, nil, nil},
	{"%s: sale of %s withheld, check IBKR by orderRef first (%s)",
		"Approval from this history is blocked: " + blockedAdvice, map[string]string{
			"broker-values-unreadable":   "broker-values-unreadable: " + blockedStopFirst,
			"unknown-working-sell":       "unknown-working-sell: " + blockedStopFirst,
			"non-positive-broker-values": "non-positive-broker-values: do not stop the program and place no order: it may still act on the next positive IBKR snapshot.",
		}, &byHand{exempt: map[string]allowance{
			"":                           {"an unknown reason takes the fallback, which names no sale", nil},
			"non-positive-broker-values": {"the program's own sale may still go, so the page gives no stop and no sale", nil},
		}, describes: map[string]allowance{
			"unknown-working-sell": {"the reason's own name, which orders no sale, comes before the guard", []string{"unknown-working-sell"}},
		}}},
	{"%s: sell of %s ended %s, %s shares still held",
		everyAlertFirst("Either leave the shares (the next month-end decides afresh from IBKR's holdings) or, if you sell them by hand now, first stop the adapter, then the engine (sudo systemctl stop ti-adapter@<instance>, then sudo systemctl stop ti-engine@<instance>), and only then sell as docs/runbooks/missed-rebalance.md, \"A sell that ended without filling in full\", says."), nil, &byHand{}},
	{"%s: sell of %s ended %s, %s shares unsold at its end; a later rebalance has since been decided",
		everyAlertFirst("Check the account's actual position at IBKR first: a later rebalance has since been decided from IBKR's holdings and may already have sold the shares; if shares you do not want remain, first stop the adapter, then the engine (sudo systemctl stop ti-adapter@<instance>, then sudo systemctl stop ti-engine@<instance>), and only then sell as docs/runbooks/missed-rebalance.md, \"A sell that ended without filling in full\", says."), nil, &byHand{describes: map[string]allowance{
			"": {"it tells that a later rebalance may already have sold the shares, which is why the owner looks at IBKR before the guard", []string{"may already have sold the shares"}},
		}}},
	{"%s: sell of %s ended %s, %s shares unsold at its end; a later decision's session cannot be told",
		everyAlertFirst("Check the account's actual position at IBKR first: a later decision may already have sold the shares; if shares you do not want remain, first stop the adapter, then the engine (sudo systemctl stop ti-adapter@<instance>, then sudo systemctl stop ti-engine@<instance>), and only then sell as docs/runbooks/missed-rebalance.md, \"A sell that ended without filling in full\", says."), nil, &byHand{describes: map[string]allowance{
			"": {"it tells that a later decision may already have sold the shares, which is why the owner looks at IBKR before the guard", []string{"may already have sold the shares"}},
		}}},
	{"%s: sell of %s held back, %s of its %s shares counted as already being sold",
		everyAlertFirst("If the engine is Halted, or Degraded on it, clear that incident first (docs/runbooks/halted-account.md), or a fresh run leaves the sell refused; then check IBKR for an open sell of it from any client: let one you placed yourself fill, or cancel it; if none is open and the sell ended, start a fresh run to release it, as docs/runbooks/missed-rebalance.md, \"A sell held back\", says."), nil, &byHand{exempt: map[string]allowance{
			"": {"it clears an incident and starts a fresh run to release the held sell, and orders no sale by hand", []string{"leaves the sell refused", "an open sell of it", "the sell ended", "\"A sell held back\""}},
		}}},
	{"%s: state at reporter start: %s",
		"Read this alert's full text on the reporter's other channels and act on each open alert it lists as you would on its first page; acknowledge each with operator acknowledge and its full key, read on the server (operator, \"Acknowledging an alert\").", nil, nil},
	{"%s: %s failed and recovered",
		everyAlertFirst("Check the unit's current state and read journalctl -u <unit> for the failed run."), nil, nil},
	{"%s: %s failed",
		everyAlertFirst("Read the unit's row in its chapter (the engine's or the adapter's; for the data job, server, \"The data job fails\"), journalctl -u <unit> for the whole reason, then start the engine or the adapter as that row says."), nil, nil},
	{"%s: %s still failing",
		everyAlertFirst("Act on the first page's manual row; for the reporter, the row of its error (journalctl -u ti-reporter@boost), such as starting the engine once or fixing a channel."), nil, nil},
	{"%s: waiting for a complete IBKR reading since %s",
		everyAlertFirst("Check IB Gateway is logged in and reaches IBKR's servers (gateway login runbook); the adapter reads again on its own and sends nothing that waits for it until a reading is complete."), nil, nil},
	{"%s: delivery %s waits for a complete IBKR reading",
		everyAlertFirst("Check IB Gateway is logged in and reaches IBKR's servers (gateway login runbook); the delivery goes to the engine on its own once a reading is complete."), nil, nil},
	{"%s: %d deliveries wait for a complete IBKR reading",
		everyAlertFirst("Check IB Gateway is logged in and reaches IBKR's servers (gateway login runbook); the delivery goes to the engine on its own once a reading is complete."), nil, nil},
	{"%s: the reporter cannot read the adapter's incomplete-read record",
		"Read the adapter's journal for \"waiting for a complete IBKR reading\" and check IB Gateway yourself until the record reads again; never edit or remove the record.", nil, nil},
	// The titles cmd/reporter sets itself: the account boundary, the summary
	// with no channel, the Gateway's session and reachability, and a log of the
	// engine's folder that repeats a key.
	{"%s: account changed",
		"Nothing, if the account changed as intended.", nil, nil},
	{"%s: the daily summary has no channel: name your own ntfy server",
		"Set up your own ntfy server (server, \"Your own ntfy server\"), put its URL in TI_NTFY_SERVER and keep ntfy in the unit's -channel.", nil, nil},
	{"%s: %s session used by another login",
		"Stop using that username elsewhere.", nil, nil},
	{"%s: IB Gateway is logged in but IBKR's servers are unreachable",
		"Do not restart the Gateway or start the adapters yourself. Read the healer journal (journalctl -u ti-gateway-heal@ti-adapter-boost.service.service); inside a window wait for the healer; otherwise stop and tell the developer (give them the healer's row).", nil, nil},
	{"%s: a log in the engine's folder repeats a key",
		"Stop for a person. Keep the log unchanged: do not quarantine, edit, delete, resume or restore over it (docs/runbooks/durable-log.md, \"A log that repeats a key\").", nil, nil},
	{"%s: IB Gateway: IBKR's servers treated as unreachable (login status unknown)",
		"Do not restart the Gateway or start its adapters yourself. Read the healer journal (journalctl -u ti-gateway-heal@ti-adapter-boost.service.service) for diagnosis only, then stop and tell the developer (give them the healer's row, if any).", nil, nil},
}

// whatToDoFallback is what to do for a title the table does not know: find
// its row in the manual's index of alerts, and until then read the full alert
// and act on nothing, with no stop, since the page may be one whose own sale
// may still go (fail closed, AGENTS.md; alerts-and-dashboard.md, "Pushover
// details").
const whatToDoFallback = "Find this alert's title in the manual, \"Which chapter explains each alert\" (docs/manual/alerts-and-dashboard.md), and do what its row says; until then read the full alert on the reporter's other channels, place no order, start no fresh run and never resume a stopped run."

// titleVerb matches one fmt verb in a title's format.
var titleVerb = regexp.MustCompile(`%[-+# 0-9.]*[a-zA-Z%]`)

type titleMatcher struct {
	format, do string
	by         map[string]string
	pattern    *regexp.Regexp
	// lead is the length of the fixed text after the account or host, up to
	// the next value; literal is the format's whole fixed text.
	lead, literal int
}

// whatToDoMatchers are the table's formats as anchored patterns, the leading
// account or host matching text with no colon and any other value the
// reporter fills in matching any text. The format with the longest fixed
// text right after the account comes first, so a value holding another
// format's words cannot take the title over (a reconciliation's reason
// ending "withheld this month" is still a reconciliation); among those, the
// one with the most fixed text, so a title that two formats match ("order X acknowledged" and
// "order X not acknowledged") takes the more specific one.
var whatToDoMatchers = func() []titleMatcher {
	out := make([]titleMatcher, 0, len(whatToDo))
	for _, w := range whatToDo {
		var b strings.Builder
		b.WriteString("^")
		last, literal, lead := 0, 0, -1
		for n, loc := range titleVerb.FindAllStringIndex(w.format, -1) {
			b.WriteString(regexp.QuoteMeta(w.format[last:loc[0]]))
			literal += loc[0] - last
			if n == 1 {
				lead = loc[0] - last
			}
			switch {
			case w.format[loc[0]:loc[1]] == "%%":
				b.WriteString("%")
				literal++
			case n == 0 && loc[0] == 0:
				// The account or host, which never holds a colon, so the
				// text after it decides the format.
				b.WriteString("([^:\n]+)")
			default:
				b.WriteString("((?s:.+))")
			}
			last = loc[1]
		}
		b.WriteString(regexp.QuoteMeta(w.format[last:]))
		literal += len(w.format) - last
		if lead < 0 {
			lead = len(w.format) - last
		}
		b.WriteString("$")
		out = append(out, titleMatcher{w.format, w.do, w.by, regexp.MustCompile(b.String()), lead, literal})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].lead != out[j].lead {
			return out[i].lead > out[j].lead
		}
		return out[i].literal > out[j].literal
	})
	return out
}()

// gatewayInstanceTitle is a per-instance Gateway's name in a title, as the
// reporter writes it (server.md, "The Traditional IRA's Gateway").
var gatewayInstanceTitle = regexp.MustCompile(`IB Gateway \(([a-z0-9][a-z0-9-]*)\)`)

// StateNotSavedTitle is how the title of a page begins when the reporter
// delivered it after its state could not be saved (a write of its state file
// failed, or its folder could not be flushed to disk) (alerts-and-dashboard.md, the "Reporter state not saved." row). It is the
// outermost part of the title, since Pushover sends no body; it holds no
// colon, so a format whose account or host leads still reads the title
// (whatToDoMatchers).
const StateNotSavedTitle = "Reporter state not saved. "

// WhatToDo returns what the owner does now about an alert with this title:
// the first sentence of its manual row (whatToDo), or the instructions through the
// developer hand-off for the IBKR-unreachable notice ("Pushover details").
// For an unknown title it says where in the manual to find its row.
// A per-instance Gateway uses its own unit, healer journal and login-failures
// file. An open alert re-sent at the reporter's start (StateAtStartTitle)
// keeps its own instructions (alerts-and-dashboard.md, the state at reporter
// start row), and so does a page that says the reporter's state was not saved
// (StateNotSavedTitle), which is trimmed first since it is outermost. The
// result is never empty.
func WhatToDo(title string) string {
	title = strings.TrimPrefix(title, StateNotSavedTitle)
	title = strings.TrimPrefix(title, StateAtStartTitle)
	instance := ""
	if m := gatewayInstanceTitle.FindStringSubmatch(title); m != nil {
		instance = m[1]
		title = strings.Replace(title, m[0], "IB Gateway", 1)
	}
	do := whatToDoOf(title)
	if instance != "" {
		do = strings.NewReplacer(
			"/var/lib/ti-gateway/login-failures", "/var/lib/ti-gateway-"+instance+"/login-failures",
			"systemctl restart ti-gateway", "systemctl restart ti-gateway@"+instance,
			"journalctl -u ti-gateway-heal@ti-adapter-boost.service.service", "journalctl -u ti-gateway-heal@ti-adapter@"+instance+".service.service",
		).Replace(do)
	}
	return do
}

func whatToDoOf(title string) string {
	m, values := match(title)
	if m == nil {
		return whatToDoFallback
	}
	if m.by == nil {
		return m.do
	}
	clause, ok := m.by[values[len(values)-1]]
	if !ok {
		clause = whatToDoFallback
	}
	return strings.TrimSpace(m.do + " " + clause)
}

// match is the matcher a title takes, and the values it fills in; nil when
// none takes it.
func match(title string) (m *titleMatcher, values []string) {
	for i := range whatToDoMatchers {
		if v := whatToDoMatchers[i].pattern.FindStringSubmatch(title); v != nil {
			return &whatToDoMatchers[i], v[1:]
		}
	}
	return nil, nil
}

// matchFormat is the format a title takes, or "" when none does.
func matchFormat(title string) string {
	if m, _ := match(title); m != nil {
		return m.format
	}
	return ""
}

// WhatToDoTitles returns the title formats WhatToDo knows, in the table's
// order.
func WhatToDoTitles() []string {
	out := make([]string, 0, len(whatToDo))
	for _, w := range whatToDo {
		out = append(out, w.format)
	}
	return out
}

// WhatToDoValues returns the values of a title format's last value that
// whatToDo gives a clause of their own (its by keys), in no set order; none
// for a format without them or one the table does not know.
func WhatToDoValues(format string) []string {
	var out []string
	for _, w := range whatToDo {
		if w.format == format {
			for v := range w.by {
				out = append(out, v)
			}
		}
	}
	return out
}
