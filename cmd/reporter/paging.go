package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// pagingPolicy implements alerts-and-dashboard.md's Paging invariant. State
// lives in the caller's locked durable record, shared by hooks and timer runs.
type pagingPolicy struct {
	bypass     bool
	session    bool
	after      time.Duration
	schedule   report.IBKRSchedule
	flexExpiry map[string]string
	// near is a firing's own classification of the session (classified):
	// when set, every route and receipt of that firing counts as near,
	// whatever the clock reads at delivery. It is never stored.
	near bool
}

// classified is p for one firing classified near (or not): a copy whose
// routes and receipts count as near when near is set, so a decision made
// at the firing's sample is not undone by a later clock reading. A route is
// near when either the firing or the delivery time is, never fewer channels
// (alerts-and-dashboard.md, "Paging invariant" and "Maintenance windows").
func (p *pagingPolicy) classified(near bool) *pagingPolicy {
	if p == nil || !near {
		return p
	}
	c := *p
	c.near = true
	return &c
}

// nearAt is whether a route or receipt at now counts as near: the firing's
// classification, else the clock (sessionNear, which treats a calendar error
// as near).
func (p *pagingPolicy) nearAt(now time.Time) bool {
	return (p != nil && p.near) || sessionNear(now)
}

// loadPagingPolicy reads non-secret owner settings for both entry points.
// Invalid configuration fails the firing but leaves delivery immediate, so
// a configuration fault cannot hide capital-safety alerts (ADR 0019).
func loadPagingPolicy(getenv func(string) string) (*pagingPolicy, error) {
	fallback := &pagingPolicy{bypass: true}
	path := getenv("TI_REPORTER_CONFIG")
	if path == "" {
		path = "/etc/trend-investing/reporter.env"
	}
	if _, err := os.Stat(path); err == nil {
		var e error
		getenv, e = withSecretsFile(getenv, path)
		if e != nil {
			return fallback, fmt.Errorf("reporter: %s: %w", path, e)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fallback, fmt.Errorf("reporter: %s: %w", path, err)
	}
	fallback.flexExpiry = flexExpiryDates(getenv)
	after := getenv("TI_ESCALATE_AFTER")
	if after == "" {
		after = "session"
	}
	var delay time.Duration
	if after != "session" {
		var err error
		delay, err = time.ParseDuration(after)
		if err != nil || delay < 0 {
			return fallback, errors.New("reporter: TI_ESCALATE_AFTER must be session (default) or a non-negative duration (0 is immediate)")
		}
	}
	path = getenv("TI_IBKR_MAINTENANCE_FILE")
	if path == "" {
		path = "/etc/trend-investing/ibkr-maintenance.json"
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &pagingPolicy{after: delay, session: after == "session", flexExpiry: fallback.flexExpiry}, nil
	}
	if err != nil {
		return fallback, fmt.Errorf("reporter: IBKR schedule: %w", err)
	}
	schedule, err := report.ParseIBKRSchedule(raw)
	if err != nil {
		return fallback, fmt.Errorf("reporter: IBKR schedule: %w", err)
	}
	return &pagingPolicy{after: delay, session: after == "session", schedule: schedule, flexExpiry: fallback.flexExpiry}, nil
}

// route returns the eligible channels, reminder period and quiet-window state. The delay begins
// at observation, or at the end of the last quiet window, never at delivery.
// Only caller-observed open incidents reach here; recovery forgets their clock.
func (p *pagingPolicy) route(senders []sender, a report.Alert, sent map[string]time.Time, now time.Time, every time.Duration) ([]sender, report.Alert, time.Duration, bool, error) {
	if p == nil || p.bypass || a.Kind == kindSummary || a.Kind == kindAccountChanged {
		return senders, a, every, false, nil
	}
	near, err := report.SessionNear(now)
	if err != nil || p.near {
		near = true
	}
	if a.Kind == report.KindUnitFailed && sent[channelKey("observed", a.Key)].IsZero() {
		sent[channelKey("observed", a.Key)] = now
	}
	if a.Class(near) == report.CapitalSafety {
		return senders, a, every, false, err
	}
	if p.after > every && a.Kind != report.KindFlexExpiry {
		every = p.after
	}
	observed := channelKey("observed", a.Key)
	if sent[observed].IsZero() {
		sent[observed] = now
	}
	key := channelKey("escalation", a.Key)
	if sent[key].IsZero() {
		sent[key] = sent[observed]
	}
	if end := p.schedule.ClosedSince(sent[key], now); end.After(sent[key]) {
		sent[key] = end
	}
	until := p.schedule.WindowEnd(now)
	if a.Kind == report.KindGatewayResetWait {
		loc, e := loadNewYork()
		if e != nil {
			return senders, a, every, false, e
		}
		if end := resetNightEnd(now.In(loc)); end.After(until) {
			until = end
		}
	}
	// A reset wait superseded by another start state (or a removed schedule)
	// ends its hold now; an old future deadline cannot extend it.
	if until.IsZero() && sent[key].After(now) {
		sent[key] = now
	}
	quiet := !near && !until.IsZero()
	if quiet {
		sent[key] = until
		// A token expires independently of IBKR maintenance. The quiet
		// window still defers repeats and pages (reconciliation.md, "Flex token expiry").
		if a.Kind != report.KindFlexExpiry {
			a.Body = "scheduled IBKR interruption. " + a.Body
			if a.PublicBody != "" {
				a.PublicBody = "scheduled IBKR interruption. " + a.PublicBody
			}
		}
	}
	escalated := near || !p.session && !quiet && now.Sub(sent[key]) >= p.after
	var allowed []sender
	for _, s := range senders {
		if s.name() == "pushover" && !escalated {
			continue
		}
		allowed = append(allowed, s)
	}
	// The window's single notice is not reminded until it closes.
	if quiet {
		a.Repeat = false
	}
	return allowed, a, every, quiet, err
}

// routeAndCancel stops emergencies sent as operational when routing enters a quiet
// window (alerts-and-dashboard.md, "Paging invariant"). Callers persist seen
// even when cancellation fails. Available senders retry only the requested
// receipts whenever this route runs, even after eligibility returns (ADR 0019).
// The Gateway explicit maintenance hold returns before routing.
func (p *pagingPolicy) routeAndCancel(senders []sender, a report.Alert, seen map[string]bool, sent map[string]time.Time, now time.Time, every time.Duration) ([]sender, report.Alert, time.Duration, error) {
	allowed, routed, interval, quiet, err := p.route(senders, a, sent, now, every)
	if quiet {
		queueReceiptCancellations(seen, a.Key, "", true)
	}
	_, cancelErr := retryReceiptCancellations(senders, a.Key, seen, now, false)
	err = errors.Join(err, cancelErr)
	return allowed, routed, interval, err
}
