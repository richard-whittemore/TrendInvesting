package report

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// KindSnapshotUnreadable is a full broker snapshot that lists open orders,
// net liquidation or, for the margin account, Excess Liquidity as unreadable.
const KindSnapshotUnreadable Kind = "snapshot-unreadable"

// KindSnapshotRecordUnread is a broker snapshot record in the log that this
// build cannot read at all: its schema version is not one it reads, or its
// payload does not decode or validate (ADR 0015).
const KindSnapshotRecordUnread Kind = "snapshot-record-unread"

// brokerComponentNames are a broker snapshot's components as the owner's
// manual names them.
var brokerComponentNames = map[string]string{
	event.BrokerComponentExcessLiquidity: "Excess Liquidity",
	event.BrokerComponentNetLiquidation:  "net liquidation",
	event.BrokerComponentOpenOrders:      "open orders",
}

// unreadableSnapshots follows the components the account's broker snapshots
// could not read. A snapshot pages once for the components it is the first to
// miss, and not again until a snapshot has read them. Positions are left to
// the reconciliation taken with the snapshot, which halts the account and
// pages. Excess Liquidity counts for the margin account alone (boost): an IRA
// has no margin alarm (ADR 0026, point 6).
//
// The log keeps a snapshot the engine refused, and the engine's reasons (the
// account, the time order, the run's approval, the quantity scale, a shared
// venue order ID, a sale whose incident is not stated) are not all checked
// here. So this fails toward paging: a snapshot for the account no later than
// the last, or one the log marks (refused, failed in processing or damaged,
// event.RecordsRefusal), can page but never end a page. One that misses a
// value whose page has ended is a new page with its own key, since a channel
// that took the first is not sent that key again; one failure can then page
// twice. One limit remains, in a log written before target-weight rules
// 1.46.0 alone, which marks no refused snapshot: there a refused, later
// snapshot that read everything ends a page early
// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
//
// A record that does not read pages too, once for each run of them (unread):
// what it says is unknown, so it ends no page.
type unreadableSnapshots struct {
	account string
	boost   bool
	// last is the latest as-of time seen for the account.
	last time.Time
	// open is each unreadable component's page, by its index in the alerts.
	open map[string]int
	// inUnread holds while the latest broker snapshot record did not read,
	// and unreadPages are the standing pages of such records, by their
	// indexes in the alerts.
	inUnread    bool
	unreadPages []int
}

// unread applies a broker snapshot record e that does not read, for reason
// err, to the alerts so far: the first of a run is one page, and the rest of
// the run adds nothing. The engine cannot read such a record either, and
// whether it marked its refusal is not read here: the record itself is the
// evidence, and it pages whatever the log says of it. The account it names,
// if any, is not trusted: it pages whichever that is (ADR 0019, "Alerting":
// fail toward telling a person).
func (u *unreadableSnapshots) unread(out []Alert, e event.Envelope, err error) []Alert {
	if u.inUnread {
		return out
	}
	u.inUnread = true
	u.unreadPages = append(u.unreadPages, len(out))
	return append(out, u.unreadAlert(e, err))
}

// unreadAlert states the record and what may rest on it. Its public text
// leaves out why the record does not read, which can state a figure
// (docs/live-trading/plan.md section 7). The key carries the record's place in
// the log, so a record delivered again in a later run of them is a new page.
func (u *unreadableSnapshots) unreadAlert(e event.Envelope, err error) Alert {
	effect := ""
	if u.boost {
		effect = " The margin alarm then got no reading from it and a sale back to 98% that comes due has only an earlier snapshot to go by, so watch Excess Liquidity in IBKR's own app."
	}
	text := fmt.Sprintf("The log holds broker snapshot record %s, recorded at %s, which the reporter cannot read, so it cannot tell you what the snapshot says, or whether it lists a value IBKR did not give. The engine makes the same checks, so it should have refused the record too, but the log does not say whether it did. If it did, the adapter has stopped with the record in its pending file, sends nothing more for the account, and every start stops again until a person has settled it: docs/manual/ibkr-adapter.md, \"Every stop, and the command that settles it\", the row \"the engine refused the input\", and, once the owner has approved a fresh run of the engine, the row \"awaits its reply from an earlier engine run\", which has the command. Starting the adapter again does not settle it.%s The adapter is built never to send such a record, so this is a fault in itself: check that the engine, the adapter and the reporter are from the same release, and look at the adapter's journal. This page changes nothing the engine does, and comes once until a broker snapshot reads.",
		e.ID, e.RecordedAt.UTC().Format(time.RFC3339), effect)
	return Alert{
		Key: fmt.Sprintf("%s:%s:%d@%s", KindSnapshotRecordUnread, e.ID, e.Sequence, u.account), Kind: KindSnapshotRecordUnread, Severity: Urgent, AccountID: u.account, At: e.EventTime, Standing: true, Lifecycle: LifecycleOwn,
		Title:      fmt.Sprintf("%s: broker snapshot record could not be read", u.account),
		Body:       text + " Why it does not read: " + strings.ReplaceAll(err.Error(), "\n", "; ") + ".",
		PublicBody: text + " The reason is in the private channel and the dashboard.",
	}
}

// observe applies broker snapshot p, recorded as e, to the alerts so far: it
// ends each page whose every component has been read since, and adds one for
// the components p is the first to miss. A page that has ended is History
// and never stands again. Any snapshot that reads ends a run of records that
// do not, so the next of those is a new page; the run's own page ends only
// with one for the account later than the last. A snapshot the log marks,
// or one whose mark cannot be ruled out because a mark in the log does not
// read (refused), ends no page (fail toward paging).
func (u *unreadableSnapshots) observe(out []Alert, e event.Envelope, p event.BrokerSnapshotPayload, refused bool) []Alert {
	u.inUnread = false
	if p.AccountID != u.account {
		return out
	}
	follows := p.AsOf.After(u.last)
	if follows {
		u.last = p.AsOf
	}
	follows = follows && !refused
	if follows {
		for _, page := range u.unreadPages {
			ended := fmt.Sprintf(" This has ended: broker snapshot %s was read.", e.ID)
			out[page].History, out[page].Standing, out[page].IncidentEnded = true, false, true
			out[page].Body += ended
			out[page].PublicBody += ended
		}
		u.unreadPages = nil
	}
	var missed []string
	for _, c := range []string{event.BrokerComponentExcessLiquidity, event.BrokerComponentNetLiquidation, event.BrokerComponentOpenOrders} {
		page, open := u.open[c]
		switch {
		case p.Readable(c) && open && follows:
			delete(u.open, c)
			if !u.names(page) {
				out[page].History, out[page].Standing, out[page].IncidentEnded = true, false, true
				out[page].Body += fmt.Sprintf(" This has ended: by broker snapshot %s every value named here had been read again.", e.ID)
			}
		case !p.Readable(c) && !open && (u.boost || c != event.BrokerComponentExcessLiquidity):
			u.open[c] = len(out)
			missed = append(missed, c)
		}
	}
	if len(missed) == 0 {
		return out
	}
	return append(out, u.alert(e, p, missed))
}

// names reports whether page still names an unreadable component.
func (u *unreadableSnapshots) names(page int) bool {
	for _, p := range u.open {
		if p == page {
			return true
		}
	}
	return false
}

// alert states the components snapshot p missed and what rests on them: for
// the margin account, the sale back to 98%, withheld with its attempt spent
// (ADR 0019, amendment of 2026-10-17, reading 1, "Unreadable"), and the
// margin alarm. It carries no figure. It is standing, so a channel that
// begins later is told while it lasts.
func (u *unreadableSnapshots) alert(e event.Envelope, p event.BrokerSnapshotPayload, missed []string) Alert {
	names := make([]string, len(missed))
	for i, c := range missed {
		names[i] = brokerComponentNames[c]
	}
	list := strings.Join(names, ", ")
	missing := func(c string) bool { return slices.Contains(missed, c) }
	effect := ""
	if u.boost {
		if missing(event.BrokerComponentNetLiquidation) || missing(event.BrokerComponentOpenOrders) {
			effect += " Until a later full snapshot reads them, a sale back to 98% that comes due is withheld as broker-values-unreadable, which spends its one attempt and pages you separately, and the adapter sends no margin readings during the day."
		}
		if missing(event.BrokerComponentNetLiquidation) || missing(event.BrokerComponentExcessLiquidity) {
			effect += " The margin alarm gets no reading from this snapshot, so watch Excess Liquidity in IBKR's own app."
		}
	}
	return Alert{
		Key: "snapshot-unreadable:" + e.ID + "@" + u.account, Kind: KindSnapshotUnreadable, Severity: Urgent, AccountID: u.account, At: e.EventTime, Standing: true, Lifecycle: LifecycleOwn,
		Title: fmt.Sprintf("%s: broker snapshot could not read %s", u.account, list),
		Body: fmt.Sprintf("IBKR broker snapshot %s, as of %s, lists as unreadable: %s. An unreadable value is not zero, and the engine uses no figure for it.%s The adapter is built never to send such a snapshot, so this one is a fault in itself: look at the adapter's journal. This page changes nothing the engine does, and comes once until a later snapshot has read what it names.",
			e.ID, p.AsOf.UTC().Format(time.RFC3339), list, effect),
	}
}
