package report

import (
	"errors"
	"fmt"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

// KindMarginReadingStale is the reporter's page that a margin account's
// journal holds no Excess Liquidity reading for the stale period while the
// market is open.
const KindMarginReadingStale Kind = "margin-reading-stale"

// sessionOpenMinutes is an NYSE session's open, 9:30 New York time, in
// minutes after midnight.
const sessionOpenMinutes = 9*60 + 30

// MarginReadingStaleAlert reports whether, at now (the caller's clock), the
// journal's last Excess Liquidity reading is ExcessLiquidityStaleMinutes old
// while the NYSE market is open: the margin-cushion alarm's "no reading for
// 30 minutes while the market is open" (ADR 0026, point 6), checked from the
// outside so it pages when readings stop altogether. The engine's own alarm
// decides only from a record that arrives, so it cannot fire with none
// arriving; this page is no alarm record and fires no sale.
//
// A reading is what the engine's alarm counts as one: the adapter's margin
// reading, every 5 minutes while the market is open (ADR 0026, note of
// 2026-12-15), or a broker snapshot with Excess Liquidity and net
// liquidation both readable, normally one after each close, so on its own it
// never covers a session. Each counts from its AsOf. A record this build
// does not read is passed over, as Alerts passes it over, and so is one
// stamped after now: a clock that is wrong somewhere must not silence the
// page.
//
// The stale period counts from the later of the last reading and the
// session's open, so an overnight gap counts only market time; with no
// reading at all it counts from the open, so a run that never gave one
// pages (fail closed). The key names that start, so one episode is one
// incident under the caller's once-per-key de-dup, kept across restarts in
// its state file, and a fresh reading ends it: the next episode has another
// start. An account whose limits set no margin cushion (an IRA, ADR 0026,
// point 6) has no alarm. A journal with no configuration, and a time the
// calendar does not cover, are errors, never silence.
func MarginReadingStaleAlert(envelopes []event.Envelope, account string, now time.Time) (Alert, bool, error) {
	var limits *event.MarginLimits
	var last time.Time
	count := func(asOf time.Time) {
		if asOf.After(last) && !asOf.After(now) {
			last = asOf
		}
	}
	for _, e := range envelopes {
		switch e.Type {
		case event.TargetWeightConfigurationEventType:
			if limits != nil {
				continue
			}
			var p event.TargetWeightConfigurationPayload
			if err := read(e, configurationVersions, &p); err != nil {
				return Alert{}, false, err
			}
			limits = &p.Limits
		case event.BrokerSnapshotEventType:
			var p event.BrokerSnapshotPayload
			if read(e, brokerSnapshotVersions, &p) != nil {
				continue
			}
			if p.Readable(event.BrokerComponentExcessLiquidity) && p.Readable(event.BrokerComponentNetLiquidation) {
				count(p.AsOf)
			}
		case event.MarginReadingEventType:
			var p event.MarginReadingPayload
			if read(e, marginReadingVersions, &p) == nil {
				count(p.AsOf)
			}
		}
	}
	if limits == nil {
		return Alert{}, false, errors.New("report: the journal records no target-weight configuration, so the margin alarm's stale period is unknown")
	}
	if !limits.HasCushion() {
		return Alert{}, false, nil
	}
	opened, isOpen, err := marketOpenAt(now)
	if err != nil {
		return Alert{}, false, fmt.Errorf("report: margin reading check for %s: %w", account, err)
	}
	if !isOpen {
		return Alert{}, false, nil
	}
	since := last
	if since.Before(opened) {
		since = opened
	}
	stale := time.Duration(limits.ExcessLiquidityStaleMinutes) * time.Minute
	if now.Sub(since) < stale {
		return Alert{}, false, nil
	}
	lastText := "this run's journal holds no Excess Liquidity reading up to now"
	if !last.IsZero() {
		lastText = "the last Excess Liquidity reading is as of " + last.UTC().Format(time.RFC3339)
	}
	return Alert{
		Key: "margin-reading-stale:" + account + ":" + since.UTC().Format(time.RFC3339), Kind: KindMarginReadingStale, Severity: Urgent,
		AccountID: account, At: now,
		Title: fmt.Sprintf("%s: no Excess Liquidity reading for %d minutes while the market is open", account, limits.ExcessLiquidityStaleMinutes),
		Body: fmt.Sprintf("While the market is open, %s; the stale period is %d minutes, counted from %s. The engine decides the margin alarm only when a margin reading or a full broker snapshot arrives, so with none arriving it cannot raise the urgent alarm or its sale back to 98%%. Check the adapter and IB Gateway, and the account's margin cushion in IBKR by hand.",
			lastText, limits.ExcessLiquidityStaleMinutes, since.UTC().Format(time.RFC3339)),
	}, true, nil
}

// marketOpenAt returns the open of the NYSE session at t and whether t falls
// within it: a trading day, from 9:30 New York time to its close (4 p.m., or
// 1 p.m. on an early close, nysecalendar.SessionClose). SessionClose refuses
// both a day with no session and a year the calendar does not cover; only a
// day the calendar says is no trading day is a closed market, and any other
// refusal is returned (fail closed).
func marketOpenAt(t time.Time) (opened time.Time, open bool, err error) {
	ny := t.In(nysecalendar.NewYork)
	closed, err := nysecalendar.SessionClose(ny)
	if err != nil {
		if trading, dayErr := nysecalendar.IsTradingDay(ny); dayErr == nil && !trading {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	opened = time.Date(ny.Year(), ny.Month(), ny.Day(), 0, sessionOpenMinutes, 0, 0, nysecalendar.NewYork)
	return opened, !t.Before(opened) && t.Before(closed), nil
}

// MarginReadingUncheckedAlert is the page that the stale-reading check could
// not run, for reason: a check that cannot answer is as silent as the stopped
// feed it would have caught, so it reaches a person too (ADR 0019,
// "Alerting"). The key is the account and the reason, so one fault is one
// incident.
func MarginReadingUncheckedAlert(account string, reason error, now time.Time) Alert {
	return Alert{
		Key: "margin-reading-unchecked:" + account + ":" + reason.Error(), Kind: KindMarginReadingStale, Severity: Urgent,
		AccountID: account, At: now,
		Title: fmt.Sprintf("%s: the reporter cannot check for a stale Excess Liquidity reading", account),
		Body:  fmt.Sprintf("The check for no Excess Liquidity reading while the market is open could not run: %s. Readings that stop would not be paged. Check the adapter and the account's margin cushion in IBKR by hand.", reason),
	}
}
