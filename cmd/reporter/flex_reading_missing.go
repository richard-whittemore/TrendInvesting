package main

import (
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// flexReadingStep pages once when an enabled Flex reader began no reading on
// the last trading morning, and resolves the page once a reading has begun
// (docs/manual/reconciliation.md, "When no reading ran"). A start systemd
// refused fails no unit, so this is its only page; a reader that failed
// before it wrote its status file also fails its unit, so this page may come
// with that failed-unit page. The readers enabled are the fixed flexReaders,
// checked even when reporter.env cannot be loaded (ADR 0019: a configuration
// fault cannot hide capital-safety alerts). at is the firing's clock, for
// the due morning and delivery; now is read again after the status file, as
// the clock its checked_at must not be ahead of.
func (p *pagingPolicy) flexReadingStep(instance, ledger string, senders []sender, setAside []channelFault, closes *issueCloses, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, at time.Time, now func() time.Time, record func() error) []error {
	if !slices.Contains(flexReaders, instance) || ledger == "" {
		return nil
	}
	if a, missing := report.FlexReadingMissing(instance, ledger, os.ReadFile, at, now); missing {
		markKeptFlexClose(a.Key, seen, sent)
		channels, held := skipHeldClose(senders, a.Key, heldClose(a.Key, seen))
		// Observed when first sent, so the clock marks it open until resolved.
		if observed := channelKey("observed", a.Key); sent[observed].IsZero() {
			sent[observed] = at
		}
		if err := errors.Join(deliver(channels, a, seen, sent, repeats, at, 7*24*time.Hour, record, p), held); err != nil {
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
	if err := closes.forget(key, senders, setAside, seen, sent, repeats, at); err != nil {
		return []error{err}
	}
	return nil
}
