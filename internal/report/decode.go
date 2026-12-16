package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// AccountOf returns the account a journal belongs to: one engine and journal
// per account (docs/live-trading/plan.md section 3), named by its
// configuration event. A journal with none cannot be reported. The
// configuration is read like every other record: only at a schema version
// this build reads, and only if it validates (ADR 0015), since an unread
// layout would name no account and mis-key every alert.
func AccountOf(envelopes []event.Envelope) (accountID, strategyID string, err error) {
	for _, e := range envelopes {
		if e.Type != event.TargetWeightConfigurationEventType {
			continue
		}
		var p event.TargetWeightConfigurationPayload
		if err := read(e, configurationVersions, &p); err != nil {
			return "", "", err
		}
		return p.AccountID, p.StrategyID, nil
	}
	return "", "", errors.New("report: the journal records no target-weight configuration, so its account is unknown")
}

// dryRun reports whether the run's configuration, the one AccountOf reads,
// is a dry-run's.
func dryRun(envelopes []event.Envelope) bool {
	for _, e := range envelopes {
		if e.Type == event.TargetWeightConfigurationEventType {
			var p event.TargetWeightConfigurationPayload
			return read(e, configurationVersions, &p) == nil && p.Mode == event.TradingModeDryRun
		}
	}
	return false
}

// read decodes a record at one of the schema versions this build reads and
// validates it, as journalquery does: chain verification does not check
// payload values, so a record is validated before it can move a figure or
// raise an alert. A version outside versions is refused, never guessed at
// (ADR 0015).
func read(e event.Envelope, versions []uint32, into interface{ Validate() error }) error {
	known := false
	for _, v := range versions {
		known = known || e.SchemaVersion == v
	}
	if !known {
		return fmt.Errorf("report: %s %q is at schema version %d, which this build does not read (it reads %v)", e.Type, e.ID, e.SchemaVersion, versions)
	}
	if err := json.Unmarshal(e.Payload, into); err != nil {
		return fmt.Errorf("report: decode %s %q: %w", e.Type, e.ID, err)
	}
	// A payload whose fields depend on its version is checked against the
	// version it was recorded at, so a record carrying a later version's
	// field is refused (ADR 0015).
	validate := into.Validate
	if v, ok := into.(interface{ ValidateSchema(uint32) error }); ok {
		validate = func() error { return v.ValidateSchema(e.SchemaVersion) }
	}
	if err := validate(); err != nil {
		return fmt.Errorf("report: %s %q: %w", e.Type, e.ID, err)
	}
	return nil
}

// Schema versions this build reads, per record type.
var (
	configurationVersions = event.TargetWeightConfigurationVersions()
	sessionVersions       = []uint32{event.SessionClosedSchemaVersion}
	// A bar is read at version 1, which the Turtle engine writes, and at
	// version 2, which the target-weight engines write (ADR 0026).
	barVersions         = []uint32{event.CompletedBarSchemaVersion, event.CompletedBarAdjustedVersion}
	snapshotVersions    = []uint32{event.AccountSnapshotPositionsVersion, event.AccountSnapshotCashVersion, event.AccountSnapshotFractionalPositionsVersion, event.AccountSnapshotFractionalCashVersion, event.AccountSnapshotFractionalUnavailableSettledCashVersion}
	fillVersions        = []uint32{event.FillSchemaVersion}
	engineStateVersions = event.EngineStateVersions()
	// A decision is read at version 7, which earlier builds wrote, and at
	// the current version (event.TargetsDecidedVersions).
	decidedVersions = event.TargetsDecidedVersions()
	// The order records are read at every version the event package holds,
	// by the list every reader of the log shares.
	plannedVersions  = event.OrderPlannedVersions()
	releasedVersions = event.OrderReleasedVersions()
	refusedVersions  = event.OrderRefusedVersions()
	// A withheld sale back to 98%, for the stale episode it opens (ADR 0019,
	// amendment of 2026-10-17, reading 10).
	saleWithheldVersions = []uint32{event.SaleWithheldSchemaVersion}
	// A trade the order planner sized but could not order (ADR 0026,
	// point 8).
	skippedVersions = event.OrderSkippedVersions()
	// The margin-cushion alarm's level changes (plan.md section 5).
	marginAlarmVersions = []uint32{event.MarginAlarmSchemaVersion}
	// The IBKR adapter's broker snapshot, read for the reason a reading
	// after the close could not stand for it (version 2).
	brokerSnapshotVersions = event.BrokerSnapshotVersions()
	// A target-weight account's orders are limit orders, reported at
	// lifecycle version 2 and fill version 5 (ADR 0026, Consequences).
	lifecycleVersions = event.LimitOrderLifecycleInputVersions()
	// syntheticVersions: a dry-run engine's own report, a decision, never
	// the venue's input (event.LimitOrderLifecycleVersions).
	syntheticVersions        = []uint32{event.OrderLifecycleSyntheticVersion, event.OrderLifecycleFractionalSyntheticVersion}
	targetWeightFillVersions = event.TargetWeightFillVersions()
	// The owner's clearance of a momentum run's rebalance in progress (ADR
	// 0026, point 5).
	clearedVersions = []uint32{event.RebalanceClearedSchemaVersion}
	// The adapter's or the owner's retirement of an order never sent.
	retiredVersions = event.OrderRetiredVersions()
	// The reconciliation's result and the owner's acknowledgement (ADR 0019).
	reconciliationVersions = event.ReconciliationResultVersions()
	// A reconciliation input, for the day a pending cash read names.
	reconciliationInputVersions = event.ReconciliationVersions()
	acknowledgedVersions        = []uint32{event.AlertAcknowledgedSchemaVersion}
)

// readSnapshot reads the account's own snapshot shape (ADR 0015; ADR 0026
// point 2): Boost has positions and net liquidation, and cash at version 4
// (ADR 0019); an IRA always has cash.
// Validating the cash shape in full prevents an invalid cash figure from
// replacing the holdings (Boost lessons L9).
func readSnapshot(e event.Envelope, strategy string) (event.AccountCashSnapshotPayload, bool, error) {
	if isMomentum(strategy) || e.SchemaVersion == event.AccountSnapshotCashVersion {
		var p event.AccountCashSnapshotPayload
		if e.SchemaVersion != event.AccountSnapshotCashVersion && e.SchemaVersion != event.AccountSnapshotFractionalCashVersion && e.SchemaVersion != event.AccountSnapshotFractionalUnavailableSettledCashVersion {
			return p, false, fmt.Errorf("report: momentum snapshot must be version %d, %d or %d", event.AccountSnapshotCashVersion, event.AccountSnapshotFractionalCashVersion, event.AccountSnapshotFractionalUnavailableSettledCashVersion)
		}
		err := read(e, snapshotVersions, &p)
		return p, true, err
	}
	var p event.AccountPositionsSnapshotPayload
	err := read(e, event.AccountPositionsSnapshotVersions(), &p)
	return event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: p}, false, err
}

func dateOf(t time.Time) string { return t.UTC().Format(time.DateOnly) }

// LastDate returns the UTC date of the journal's latest event: the day the
// dashboard shows. The reporter's daily summary waits for a closed session
// instead (TradingSessionDate), since it is sent once per day.
func LastDate(envelopes []event.Envelope) (string, error) {
	var latest time.Time
	for _, e := range envelopes {
		if e.EventTime.After(latest) {
			latest = e.EventTime
		}
	}
	if latest.IsZero() {
		return "", errors.New("report: the journal records no events")
	}
	return dateOf(latest), nil
}

// ClosedSessionDate returns the UTC date of the latest session the log
// records as closed. A day's decision, orders and gate records are written in
// the group its market.session.closed input opens (ADR 0021; ADR 0027,
// section 2), so a day with that record is complete and one without it is
// not yet. A session record this build does not read closes no day.
func ClosedSessionDate(envelopes []event.Envelope) (string, bool) {
	var latest time.Time
	for _, e := range envelopes {
		if closesSession(e) && e.EventTime.After(latest) {
			latest = e.EventTime
		}
	}
	if latest.IsZero() {
		return "", false
	}
	return dateOf(latest), true
}

// RunStart returns the run's declared start (the engine's -as-of): the time of
// the earliest strategy configuration input in the log, which the engine
// stamps with it (ADR 0012), so a replay reads it back from the log alone.
// It is false when the log records no configuration.
func RunStart(envelopes []event.Envelope) (time.Time, bool) {
	var start time.Time
	for _, e := range envelopes {
		if e.Type != event.ConfigurationEventType && e.Type != event.TargetWeightConfigurationEventType {
			continue
		}
		if start.IsZero() || e.EventTime.Before(start) {
			start = e.EventTime
		}
	}
	return start, !start.IsZero()
}

// TradingSessionDate is ClosedSessionDate for the daily summary: the UTC date
// of the latest closed session at or after the run's declared start. A
// session closing before it only warms the indicators and is no trading day
// of this run, so it is never summarised. A log naming no start keeps every
// closed session.
func TradingSessionDate(envelopes []event.Envelope) (string, bool) {
	start, _ := RunStart(envelopes)
	var latest time.Time
	for _, e := range envelopes {
		if closesSession(e) && !e.EventTime.Before(start) && e.EventTime.After(latest) {
			latest = e.EventTime
		}
	}
	if latest.IsZero() {
		return "", false
	}
	return dateOf(latest), true
}

// SessionClosedOn reports whether the log records a session closed on the
// UTC date.
func SessionClosedOn(envelopes []event.Envelope, date string) bool {
	for _, e := range envelopes {
		if closesSession(e) && dateOf(e.EventTime) == date {
			return true
		}
	}
	return false
}

func closesSession(e event.Envelope) bool {
	if e.Type != event.SessionClosedEventType {
		return false
	}
	var p event.SessionClosedPayload
	return read(e, sessionVersions, &p) == nil
}

// isBoost and isMomentum are the one classification of a run's strategy:
// anything not Boost is not Boost (the Boost-only count fails closed), and
// anything not momentum is not momentum.
func isBoost(strategyID string) bool { return strategyID == event.TargetWeightStrategyBoost }

func isMomentum(strategyID string) bool { return strategyID == event.TargetWeightStrategyMomentum }
