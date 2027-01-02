package report

import (
	"fmt"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// KindCloseReadingFailed is a momentum account's reading after the close
// that could not stand for the close on a day that withheld no decision.
const KindCloseReadingFailed Kind = "close-reading-failed"

// closeReadings follows whether a momentum account's readings after the
// close can stand for it (ADR 0019, amended 2026-10-18 and 2026-10-27). A
// failed one withholds the decision due, whose page states the reason; such
// an account decides only at a month's last session (ADR 0026, point 1), so
// on any other day this is the only page. A run of failures pages once, at
// its first, and ends at the first reading that stands for the close; only a
// run still open is sent to a channel, so its page is Ended from then on
// (docs/manual/market-data.md, "When a failed reading pages you"). The joint
// account decides at every session and is not followed.
//
// Only a reading after the close (afterClose) pages or ends a run; one taken
// during the session does neither.
//
// The page waits for the batch's last close, which the batch's marks
// precede, and for what that close decided: only then is it known whether a
// withheld rebalance is the page. A batch that never got that far pages only
// if the next reading fails too, naming the first failure; if the next
// stands for the close, the run opens and ends at once and is no page.
//
// A reading no later than the last can page but never end a run. One the log
// marks (refused, failed in processing or damaged, event.RecordsRefusal) can
// page but never end a run whose close-reading page stands: the engine
// refuses or stops on such a snapshot (risklimit.Gate.ObserveBroker), though
// the log keeps it, and decides nothing from it. A marked reading that stands
// for the close does end a run whose page was a withheld rebalance, which
// leaves no close-reading page standing: kept open, that run would let no
// later failed reading page (fail toward paging, ADR 0019 "Alerting"). A log
// written before target-weight rules 1.46.0 marks none, so there a refused,
// later reading that stands for the close ends a run early
// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
//
// The adapter writes no reading that is no later than the last: after a
// failed reading stamped later than the next session's close, that close's
// reading fails too, since the engine already holds a later snapshot
// (adapter/ibkr/loop.py, _not_as_of_close). A fresh run's log starts afresh:
// its first failure pages though the earlier run's last reading failed too.
type closeReadings struct {
	account  string
	momentum bool
	afterClose
	// failed is the failed reading not yet paged, if any: its envelope and
	// reason, whether its batch's marks have come, and its last close.
	failed *failedReading
	// open holds while a run that has been paged lasts; page is its page's
	// index in the alerts, or -1 when the page was a withheld rebalance.
	open bool
	page int
	// A withheld rebalance leaves the failure without its own page. A
	// marked reading can reset paging but cannot settle that incident
	// (docs/manual/alerts-and-dashboard.md, "When an incident ends").
	unpaged bool
}

type failedReading struct {
	position int
	envelope event.Envelope
	readAt   time.Time
	reason   string
	marked   bool
	closeID  string
}

// settle adds the page for a failed reading once every record its batch's
// last close caused is read; next is the record about to be read, nil at the
// journal's end.
func (c *closeReadings) settle(out []Alert, next *event.Envelope) []Alert {
	if c.failed == nil || c.failed.closeID == "" || next != nil && next.CausationID == c.failed.closeID {
		return out
	}
	return c.raise(out)
}

func (c *closeReadings) raise(out []Alert) []Alert {
	c.open, c.page, c.unpaged = true, len(out), false
	out = append(out, closeReadingAlert(c.account, *c.failed))
	c.failed = nil
	return out
}

// observe applies broker snapshot p, recorded as e: it begins a failure,
// ends the run, or is no reading after the close. A snapshot the log marks,
// or one whose mark cannot be ruled out because a mark in the log does not
// read (refused), ends no run whose close-reading page stands, but does end
// one whose page was a withheld rebalance (fail toward paging).
func (c *closeReadings) observe(out []Alert, position int, e event.Envelope, p event.BrokerSnapshotPayload, refused bool) []Alert {
	if !c.momentum || p.AccountID != c.account {
		return out
	}
	reading, follows := c.brokerSnapshot(p)
	if !reading {
		return out
	}
	if c.failed != nil {
		out = c.raise(out)
	}
	if p.AsOfClose && follows && !refused {
		c.unpaged = false
	}
	follows = follows && (!refused || c.page < 0)
	switch {
	case !p.AsOfClose && !c.open:
		c.failed = &failedReading{position: position, envelope: e, readAt: p.ReadAt, reason: p.NotAsOfClose}
	case p.AsOfClose && follows && c.open:
		if c.page >= 0 {
			out[c.page].IncidentEnded = true
			out[c.page].History, out[c.page].Ended, out[c.page].Standing = true, true, false
			ended := fmt.Sprintf(" This has ended: broker snapshot %s stands for its close.", e.ID)
			out[c.page].Body += ended
			out[c.page].PublicBody += ended
		}
		c.open = false
	}
	return out
}

// mark notes a mark: the next close is the batch's last.
func (c *closeReadings) mark() {
	if c.failed != nil {
		c.failed.marked = true
	}
}

// closed notes the session close recorded as e.
func (c *closeReadings) closed(e event.Envelope) {
	if c.failed != nil && c.failed.marked {
		c.failed.closeID = e.ID
	}
}

// withheld notes that a, the page of a rebalance withheld for reason, is the
// failed reading's page too. A rebalance withheld as stale-account-snapshot
// states the reading's reason already; for any other, a says it as well, its
// public text without the reason.
func (c *closeReadings) withheld(a Alert, reason string) Alert {
	if c.failed == nil {
		return a
	}
	if reason != event.WithheldStaleAccountSnapshot {
		a.PublicBody = a.Body + " The adapter's reading after the close could not stand for the close either; the reason is in the private channel."
		a.Body += fmt.Sprintf(" The adapter's reading after the close could not stand for the close either (broker snapshot %s): %s.", c.failed.envelope.ID, c.failed.reason)
	}
	c.failed, c.open, c.page, c.unpaged = nil, true, -1, true
	return a
}

// closeReadingAlert states the first failed reading of a run. Its public
// text leaves out the reason, which can state cash (owner decision
// 2026-10-17, docs/live-trading/plan.md section 7). It is standing, so a
// channel that begins later is told while the run lasts.
func closeReadingAlert(account string, f failedReading) Alert {
	head := fmt.Sprintf("The adapter's reading after the close (broker snapshot %s, read at %s) could not stand for the close", f.envelope.ID, f.readAt.UTC().Format(time.RFC3339))
	tail := " No decision was due, so nothing was withheld or ordered. If this lasts to the month's last session, that month's rebalance is withheld. This page comes once, with no reminder, until a later reading stands for the close: docs/manual/market-data.md, \"When a failed reading pages you\"."
	return Alert{
		Key: string(KindCloseReadingFailed) + ":" + f.envelope.ID + "@" + account, Kind: KindCloseReadingFailed, Severity: Urgent, AccountID: account, At: f.envelope.EventTime, Standing: true, Lifecycle: LifecycleOwn, OpenedAt: f.position,
		Title:      fmt.Sprintf("%s: reading after the close could not stand for the close", account),
		Body:       head + ": " + f.reason + "." + tail,
		PublicBody: head + "; the reason is in the private channel and the dashboard." + tail,
	}
}
