package main

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// flexReaders are the two paper logins with enabled Flex readers
// (reconciliation.md, "Flex token expiry"): a fixed list, not read from
// reporter.env, so a fault in that file cannot switch off the no-reading
// check (flexReadingStep); the token-expiry check still needs the file's
// dates (flexTokenStep).
var flexReaders = []string{"boost", "trad-ira"}

// flexExpiryDates reads only the non-secret reporter settings for the
// flexReaders (reconciliation.md, "Flex token expiry").
func flexExpiryDates(getenv func(string) string) map[string]string {
	dates := make(map[string]string)
	for _, instance := range flexReaders {
		dates[instance] = getenv(report.FlexExpirySetting(instance))
	}
	return dates
}

// flexTokenStep delivers the Flex reminder independently of the journal's
// standing (reconciliation.md, "Flex token expiry"). Only the urgent stage
// can page. Escalation retires the same date's weekly warning even if the
// setting is missing or invalid. Only a new valid date resolves the urgent
// alert; its outstanding emergency still follows the operational paging
// policy, such as a quiet IBKR window (alerts-and-dashboard.md, "Paging invariant").
func (p *pagingPolicy) flexTokenStep(instance, ledger string, senders []sender, setAside []channelFault, closes *issueCloses, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, at time.Time, record func() error, unsavedCorrections ...string) []error {
	date, enabled := p.flexExpiry[instance]
	if !enabled {
		return nil
	}
	// A write for one saved date also saves the corrected reminder clocks
	// of every date checked after it (docs/manual/server.md, "After a clock step").
	save := func() error {
		err := record()
		if err == nil {
			unsavedCorrections = nil
		}
		return err
	}
	var failures []error
	send := func(a report.Alert) {
		channels := senders
		if a.Severity == report.Routine {
			channels = slices.DeleteFunc(slices.Clone(senders), func(s sender) bool { return s.name() == "pushover" })
		}
		markKeptFlexClose(a.Key, seen, sent)
		channels, held := skipHeldClose(channels, a.Key, heldClose(a.Key, seen))
		if held != nil {
			failures = append(failures, held)
		}
		// An alert is observed when first sent, even with the paging policy
		// bypassed, so the clock marks it open until it is resolved.
		if observed := channelKey("observed", a.Key); sent[observed].IsZero() {
			sent[observed] = at
		}
		if err := deliver(channels, a, seen, sent, repeats, at, 7*24*time.Hour, save, p, unsavedCorrections...); err != nil {
			failures = append(failures, err)
		}
	}
	resolve := func(key string) {
		if err := closes.forget(key, senders, setAside, seen, sent, repeats, at); err != nil {
			failures = append(failures, err)
		}
	}

	prefix := string(report.KindFlexExpiry) + ":" + instance + ":"
	// keys holds every recorded alert, active only those still open. A
	// resolution forgets every record but a pending close, a page's
	// receipt and its cancellation, and the mark that the close is held
	// (issueCloses.forget). Those prove no open alert, so they never
	// restore a stage or a page.
	keys, active := map[string]bool{}, map[string]bool{}
	collect := func(k string) {
		channel, key, _ := strings.Cut(k, "|")
		if strings.HasPrefix(key, prefix) {
			keys[key] = true
			if !canResolve(channel) && channel != heldCloseChannel && !strings.HasPrefix(channel, "receipt:") && !strings.HasPrefix(channel, "cancel:") {
				active[key] = true
			}
		}
	}
	for k := range seen {
		collect(k)
	}
	// A deferred page can have observation and escalation clocks before
	// any channel has accepted it (alerts-and-dashboard.md, "Paging invariant").
	for k := range sent {
		collect(k)
	}
	a, due, valid := report.FlexTokenExpiryAlert(instance, date, at, active)
	if !valid {
		// A configuration fault cannot withhold a deferred page or prove
		// recovery: each open alert's saved date keeps its stage moving as
		// if it were configured, and every channel that has not taken it is
		// still sent it (reconciliation.md, "Flex token expiry").
		dates := map[string]bool{}
		for key := range active {
			if _, saved, dated := strings.Cut(strings.TrimPrefix(key, prefix), ":"); dated {
				dates[saved] = true
			}
		}
		for _, saved := range slices.Sorted(maps.Keys(dates)) {
			if pending, due, ok := report.FlexTokenExpiryAlert(instance, saved, at, active); ok && due {
				send(pending)
				routine := prefix + string(report.Routine) + ":" + saved
				if pending.Severity == report.Urgent && keys[routine] {
					resolve(routine)
				}
			}
		}
		// A standalone journal report without a ledger or date needs no setup notice.
		if ledger != "" || date != "" {
			send(a)
		}
		return failures
	}
	if due {
		send(a)
	}
	delete(keys, a.Key)
	for key := range keys {
		resolve(key)
	}
	return failures
}

// flexTokenClosingLine distinguishes escalation from a clear at close time
// (docs/manual/alerts-and-dashboard.md, "How an issue closes"). flexTokenStep
// marks the urgent alert observed before delivery, even if GitHub refuses
// it, and forgets that clock on renewal. The same test holds on a retry.
func flexTokenClosingLine(key string, sent map[string]time.Time) string {
	prefix, date, routine := strings.Cut(key, ":"+string(report.Routine)+":")
	if routine && strings.HasPrefix(prefix, string(report.KindFlexExpiry)+":") {
		urgent := prefix + ":" + string(report.Urgent) + ":" + date
		if !sent[channelKey("observed", urgent)].IsZero() {
			return flexEscalatedLine
		}
	}
	return clearedLine
}
