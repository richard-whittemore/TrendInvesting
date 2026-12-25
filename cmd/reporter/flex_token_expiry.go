package main

import (
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// flexExpiryDates reads only the non-secret reporter settings for the two
// paper logins with enabled readers (reconciliation.md, "Flex token expiry").
func flexExpiryDates(getenv func(string) string) map[string]string {
	dates := make(map[string]string)
	for _, instance := range []string{"boost", "trad-ira"} {
		dates[instance] = getenv(report.FlexExpirySetting(instance))
	}
	return dates
}

// flexTokenStep delivers the Flex reminder independently of the journal's
// standing (reconciliation.md, "Flex token expiry"). Only the urgent stage
// can page. A change of stage or date resolves the previous delivery, including
// any outstanding Pushover emergency (alerts-and-dashboard.md, "Paging invariant").
func (p *pagingPolicy) flexTokenStep(instance, ledger string, senders []sender, setAside []channelFault, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, at time.Time, record func() error) []error {
	date, enabled := p.flexExpiry[instance]
	// The server supplies -cash-ledger. A standalone journal report
	// without Flex settings has no date to monitor.
	if !enabled || (ledger == "" && date == "") {
		return nil
	}
	var failures []error
	a, due := report.FlexTokenExpiryAlert(instance, date, at)
	if due {
		channels, policy := senders, p
		if a.Severity == report.Routine {
			channels = slices.DeleteFunc(slices.Clone(senders), func(s sender) bool { return s.name() == "pushover" })
			policy = nil
		}
		if err := deliver(channels, a, seen, sent, repeats, at, 7*24*time.Hour, record, policy); err != nil {
			failures = append(failures, err)
		}
	}

	prefix := string(report.KindFlexExpiry) + ":" + instance + ":"
	old := map[string]bool{}
	for k := range seen {
		_, key, _ := strings.Cut(k, "|")
		if strings.HasPrefix(key, prefix) && key != a.Key {
			old[key] = true
		}
	}
	for key := range old {
		if err := resolveAndForget(key, senders, setAside, seen, sent, repeats, at); err != nil {
			failures = append(failures, err)
		}
	}
	return failures
}
