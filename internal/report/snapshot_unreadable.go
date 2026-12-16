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
// the last can page but never end a page. Two limits remain. A refused, later
// snapshot that read everything ends a page early. A snapshot that does not
// read (an unknown component name, or values that fail validation) is passed
// over before it gets here, and neither pages nor ends a page.
type unreadableSnapshots struct {
	account string
	boost   bool
	// last is the latest as-of time seen for the account.
	last time.Time
	// open is each unreadable component's page, by its index in the alerts.
	open map[string]int
	// ended is each component's last ended page and the as-of time of the
	// snapshot that read it.
	ended map[string]endedPage
}

type endedPage struct {
	page int
	asOf time.Time
}

// endedNote begins the sentence a page gains when it ends.
const endedNote = " This has ended: "

// observe applies broker snapshot p, recorded as e, to the alerts so far: it
// ends each page whose every component has been read since, and adds one for
// the components p is the first to miss. A page that has ended is History. A
// component missed no later than the reading that ended its page is the same
// episode, so that page stands again, under its key, and is not a second one.
func (u *unreadableSnapshots) observe(out []Alert, e event.Envelope, p event.BrokerSnapshotPayload) []Alert {
	if p.AccountID != u.account {
		return out
	}
	follows := p.AsOf.After(u.last)
	if follows {
		u.last = p.AsOf
	}
	var missed []string
	for _, c := range []string{event.BrokerComponentExcessLiquidity, event.BrokerComponentNetLiquidation, event.BrokerComponentOpenOrders} {
		page, open := u.open[c]
		switch {
		case p.Readable(c) && open && follows:
			delete(u.open, c)
			u.ended[c] = endedPage{page, p.AsOf}
			if !u.names(page) {
				out[page].History, out[page].Standing = true, false
				out[page].Body += endedNote + fmt.Sprintf("by broker snapshot %s every value named here had been read again.", e.ID)
			}
		case !p.Readable(c) && !open && (u.boost || c != event.BrokerComponentExcessLiquidity):
			if was, ok := u.ended[c]; ok && !p.AsOf.After(was.asOf) {
				u.open[c] = was.page
				out[was.page].History, out[was.page].Standing = false, true
				out[was.page].Body, _, _ = strings.Cut(out[was.page].Body, endedNote)
				continue
			}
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
		Key: "snapshot-unreadable:" + e.ID + "@" + u.account, Kind: KindSnapshotUnreadable, Severity: Urgent, AccountID: u.account, At: e.EventTime, Standing: true,
		Title: fmt.Sprintf("%s: broker snapshot could not read %s", u.account, list),
		Body: fmt.Sprintf("IBKR broker snapshot %s, as of %s, lists as unreadable: %s. An unreadable value is not zero, and the engine uses no figure for it.%s The adapter is built never to send such a snapshot, so this one is a fault in itself: look at the adapter's journal. This page changes nothing the engine does, and comes once until a later snapshot has read what it names.",
			e.ID, p.AsOf.UTC().Format(time.RFC3339), list, effect),
	}
}
