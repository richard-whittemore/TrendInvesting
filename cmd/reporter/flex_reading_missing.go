package main

import (
	"os"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// flexReadingStep pages once when an enabled Flex reader began no reading on
// a trading morning, the case its failed unit cannot page (a start systemd
// refused), and resolves the page once a reading has begun
// (docs/manual/reconciliation.md, "When no reading ran"). The readers enabled
// are those whose token expiry the reporter tracks (flexExpiryDates).
func (p *pagingPolicy) flexReadingStep(instance, ledger string, senders []sender, setAside []channelFault, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, at time.Time, record func() error) []error {
	if _, enabled := p.flexExpiry[instance]; !enabled || ledger == "" {
		return nil
	}
	if a, missing := report.FlexReadingMissing(instance, ledger, os.ReadFile, at); missing {
		// Observed when first sent, so the clock marks it open until resolved.
		if observed := channelKey("observed", a.Key); sent[observed].IsZero() {
			sent[observed] = at
		}
		if err := deliver(senders, a, seen, sent, repeats, at, 7*24*time.Hour, record, p); err != nil {
			return []error{err}
		}
		return nil
	}
	key := report.FlexReadingMissingKey(instance)
	recorded := false
	for k := range seen {
		recorded = recorded || strings.HasSuffix(k, "|"+key)
	}
	for k := range sent {
		recorded = recorded || strings.HasSuffix(k, "|"+key)
	}
	if !recorded {
		return nil
	}
	if err := resolveAndForget(key, senders, setAside, seen, sent, repeats, at); err != nil {
		return []error{err}
	}
	return nil
}
