package report

import (
	"regexp"
	"sort"
	"strings"
)

// whatToDo pairs each alert title's format with what the owner does now: the
// first sentence of the "What you do" cell of that title's row in the owner's
// manual, as a phone shows it (a link's text without its target, no backticks
// or bold). Pushover, the size-capped channel, sends this sentence in place
// of the full text (ADR 0019, "Alerting": the same channels and urgency, a
// shorter text on the size-capped channel; docs/manual/alerts-and-dashboard.md,
// "Where alerts go"). internal/manualaudit holds every internal/report title
// to its row's sentence, so a title or a row changed alone fails the audit.
var whatToDo = []struct{ format, do string }{
	{"%s: reconciliation %s (%s)",
		"Follow docs/runbooks/reconciliation.md, \"First, in every case\"."},
	{"%s: order refused (%s)",
		"Look the reason up in \"Which chapter explains each alert\" in the alerts chapter; that chapter's table says what to do."},
	{"%s: no recorded mark for %s",
		"Check the adapter is receiving prices (journalctl -u ti-adapter-boost); then the runbook."},
	{"%s: sale of %s withheld (%s)",
		"Check the Gateway and the adapter."},
	{"%s: engine %s (%s)",
		"Acknowledge it with the key at the end of its text (operator acknowledge, operator), then work the halted-account runbook."},
	{"%s: order %s rejected, two orders in a row; Boost buys stopped",
		"Find the reason in IBKR's order log (journal-query orders lists the rejections) and fix it."},
	{"%s: order %s rejected: another rejection while Boost's buys are stopped (%s since the stop)",
		"As the row above: find the reason in IBKR's order log, fix it, start a fresh run you approve."},
	{"%s: decision withheld (%s)",
		"Look the reason up in \"Why a decision was withheld\" in the alerts chapter; that chapter says what to do."},
	{"%s: no engine heartbeat",
		"systemctl status ti-engine@<instance> and journalctl -u ti-engine@<instance>."},
	{"%s: the reporter cannot read the journal",
		"Check the file with sudo -u ti-trader journal-query (journal-query); never edit it."},
	{"%s: the run's settings file is missing",
		"Write run.env back as docs/runbooks/durable-log.md, \"Restarting an engine\", says; the next firing follows the log."},
	{"%s: the reporter cannot check the heartbeat",
		"Install a build whose calendar covers the year."},
	{"%s: the reporter cannot deliver to %s",
		"Fix that channel's line in secrets.env (the rows below say which), or the unit's -channel; the next firing delivers to it everything it missed."},
	{"%s: the history of earlier runs is unavailable",
		"Before any restart, restore the named earlier log from a backup of it as the engine wrote it, keeping its modification time and owned by ti-trader (sudo rsync -a --chown=ti-trader:ti-trader, or sudo cp -p then sudo chown ti-trader:ti-trader), and check with ls -l --time-style=full-iso that it is older than the current log and owned by ti-trader (\"The history across restarts\", above)."},
	{"%s: a restored log looks newer than the current run",
		"Before any restart, restore the log again from its backup with sudo rsync -a --chown=ti-trader:ti-trader (or sudo cp -p then sudo chown ti-trader:ti-trader), or set its time back with sudo touch -d '<a time before the current log's>' <restored log>, and check with ls -l --time-style=full-iso that it is older than the current log (\"The history across restarts\", above)."},
	{"%s: rebalance withheld (%s)",
		"Read the reason in the page and the row of that reason in the chapter that explains it."},
	{"%s: %s withheld this month (missing mark: %s — %s)",
		"Acknowledge the page."},
	{"%s: the server's clock failed its check",
		"Run the check by hand and fix the time syncing, or on the Mac mini turn on the Mac's automatic date and time (server, \"The clock\")."},
	{"%s: IB Gateway is logged out",
		"\"The Gateway is logged out\", above: check the selected login on IBKR's website, log out of any other session with the paper username, delete /var/lib/ti-gateway/login-failures, sudo systemctl restart ti-gateway."},
	{"%s: sell of %s incomplete after the session ending %s (%s shares outstanding)",
		"Stop the account's adapter (sudo systemctl stop ti-adapter@<instance>), then its engine (sudo systemctl stop ti-engine@<instance>)."},
	{"%s: operator clearance %s refused",
		"Check which of those orders IBKR never received, then journal a corrected clearance."},
	{"%s: operator clearance %s not read",
		"Check which of those orders IBKR never received, then journal a corrected clearance."},
	{"%s: venue report %s not read",
		"Look in IBKR at the order the alert names, or at every order around the time it was recorded when the ID is empty."},
	{"%s: order %s retired (%s)",
		"Nothing for session over, beyond finding out why the order could not go out on its day (usually the link to IBKR was down; see paper trading)."},
	{"%s: order %s acknowledged",
		"Nothing."},
	{"%s: order %s not acknowledged",
		"In both cases, look in IBKR for an order whose orderRef is the client order ID before placing anything by hand: a second order with the same tag is one reconciliation cannot explain."},
	{"%s: IB Gateway reset wait",
		"Let the bounded reset wait finish."},
	{"%s: margin cushion %s",
		"Warning: check the account at IBKR the same day."},
	{"%s: sale back to 98%% sent (%s)",
		"Check IBKR for the order whose order reference is the client order ID in the alert."},
	{"%s: sale back to 98%% released, not sent (%s)",
		"If the account really is borrowed and needs it, sell back to 98% by hand at IBKR, following \"Selling by hand safely\"."},
	{"%s: sale back to 98%% filled %s of %s (%s)",
		"Nothing, unless it stops partway (next row)."},
	{"%s: sale back to 98%% failed (%s, %s)",
		"Check the account at IBKR."},
	{"%s: sale back to 98%% refused, sell by hand (%s)",
		"Check the holding at IBKR."},
	{"%s: sale of %s withheld, sell by hand (%s)",
		"Act by hand at IBKR now: sell back to 98% of net liquidation, following the steps the page gives (\"Selling by hand safely\"; docs/runbooks/margin-warning.md)."},
	{"%s: sell of %s ended %s, %s shares still held",
		"Either leave the shares (the next month-end decides afresh from IBKR's holdings) or sell them by hand now, as docs/runbooks/missed-rebalance.md, \"A sell that ended without filling in full\", says."},
	{"%s: state at reporter start: %s",
		"Read the page and act on each open alert as you would on its first page; acknowledge each with operator acknowledge and the key it gives (operator, \"Acknowledging an alert\")."},
	{"%s: %s failed",
		"Read the manual row the page names (the engine's or the adapter's chapter; for the data job, server, \"The data job fails\"), journalctl -u <unit> for the whole reason, then start the engine or the adapter as that row says."},
	{"%s: %s still failing",
		"Act on the first page's manual row; for the reporter, the row of its error (journalctl -u ti-reporter@boost), such as starting the engine once or fixing a channel."},
	// The titles cmd/reporter sets itself: the account boundary, the summary
	// with no channel, and the Gateway's session and reachability.
	{"%s: account changed",
		"Nothing, if the account changed as intended."},
	{"%s: the daily summary has no channel: name your own ntfy server",
		"Set up your own ntfy server (server, \"Your own ntfy server\"), put its URL in TI_NTFY_SERVER and keep ntfy in the unit's -channel."},
	{"%s: %s session used by another login",
		"Stop using that username elsewhere."},
	{"%s: IB Gateway is logged in but IBKR's servers are unreachable",
		"Inside a scheduled IBKR window, wait for the Gateway healer; outside one, check IBKR's system status, then sudo systemctl restart ti-gateway, approve any phone prompt and start the affected adapters (server.md, “Gateway healer”)."},
}

// whatToDoFallback is what to do for a title the table does not know: find
// its row in the manual's index of alerts.
const whatToDoFallback = "Find this alert's title in the manual, \"Which chapter explains each alert\" (docs/manual/alerts-and-dashboard.md), and do what its row says."

// titleVerb matches one fmt verb in a title's format.
var titleVerb = regexp.MustCompile(`%[-+# 0-9.]*[a-zA-Z%]`)

type titleMatcher struct {
	format, do string
	pattern    *regexp.Regexp
	literal    int
}

// whatToDoMatchers are the table's formats as anchored patterns, a value the
// reporter fills in matching any text, the format with the most fixed text
// first, so a title that two formats match ("order X acknowledged" and
// "order X not acknowledged") takes the more specific one.
var whatToDoMatchers = func() []titleMatcher {
	out := make([]titleMatcher, 0, len(whatToDo))
	for _, w := range whatToDo {
		var b strings.Builder
		b.WriteString("^")
		last, literal := 0, 0
		for _, loc := range titleVerb.FindAllStringIndex(w.format, -1) {
			b.WriteString(regexp.QuoteMeta(w.format[last:loc[0]]))
			literal += loc[0] - last
			if w.format[loc[0]:loc[1]] == "%%" {
				b.WriteString("%")
				literal++
			} else {
				b.WriteString("(?s:.+)")
			}
			last = loc[1]
		}
		b.WriteString(regexp.QuoteMeta(w.format[last:]))
		literal += len(w.format) - last
		b.WriteString("$")
		out = append(out, titleMatcher{w.format, w.do, regexp.MustCompile(b.String()), literal})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].literal > out[j].literal })
	return out
}()

// WhatToDo returns what the owner does now about an alert with this title:
// the first sentence of its manual row (whatToDo), or, for a title the table
// does not know, where in the manual to find its row. It is never empty.
func WhatToDo(title string) string {
	for _, m := range whatToDoMatchers {
		if m.pattern.MatchString(title) {
			return m.do
		}
	}
	return whatToDoFallback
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
