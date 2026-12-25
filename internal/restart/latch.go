package restart

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// CheckApprovedLatch refuses an approval whose latch is not the one the
// approved log ends with: its last strategy.targets.decided's latched_after,
// or, when that run decided nothing, the latch its own approval stated (ADR
// 0026, point 5: the latch is restored, never recomputed). A log with
// neither leaves the approval's latch as the fresh run's start. Both records
// are read at the schema version they were recorded at (ADR 0015), and one
// that cannot be read refuses, never reading as unlatched.
// logName names the approved log in a refusal.
func CheckApprovedLatch(entries []journal.Entry, approval event.OperatorRunApprovedPayload, logName string) error {
	if approval.Boost.Latched == nil {
		return fmt.Errorf("engine: %s is a Boost run's, but the approval states an IRA's momentum state and no latch; the latch in force is restored, never assumed (ADR 0026, point 5)", logName)
	}
	stated := *approval.Boost.Latched
	latched, from, found, err := latchAtEnd(entries, logName)
	switch {
	case err != nil || !found || latched == stated:
		return err
	case from.Type == event.TargetsDecidedEventType:
		return fmt.Errorf("engine: %s's last decision, %s, has latched_after %t, but the approval states latched %t; the latch in force is restored, never changed by a restart (ADR 0026, point 5)",
			logName, from.ID, latched, stated)
	}
	return fmt.Errorf("engine: %s decided nothing, and the approval it started from, %s, states latched %t; this approval states latched %t, but the latch in force is restored, never changed by a restart (ADR 0026, point 5)",
		logName, from.ID, latched, stated)
}

// latchAtEnd returns the latch the approved log ends with, as
// CheckApprovedLatch describes, and the record that states it; found is
// false for a log with neither a decision nor an approval.
func latchAtEnd(entries []journal.Entry, logName string) (latched bool, from event.Envelope, found bool, err error) {
	approval, previous, err := approvalIndex(entries, logName)
	if err != nil {
		return false, event.Envelope{}, false, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		env := entries[i].Envelope
		switch {
		case env.Type == event.TargetsDecidedEventType:
			latched, err := decidedLatch(env, logName)
			return latched, env, err == nil, err
		case i == approval:
			if previous.Boost.Latched == nil {
				// An IRA approval states no latch; it starts none.
				return false, env, false, nil
			}
			return *previous.Boost.Latched, env, true, nil
		}
	}
	return false, event.Envelope{}, false, nil
}

// decidedLatch returns the latched_after of a strategy.targets.decided,
// read as readDecision reads a decision (ADR 0015). Every version states it,
// so a record that leaves it out or null refuses: the latch is restored,
// never assumed (ADR 0026, point 5).
func decidedLatch(env event.Envelope, logName string) (bool, error) {
	if _, err := readDecision[event.TargetsDecidedPayload](env, event.TargetsDecidedVersions(), logName); err != nil {
		return false, err
	}
	var stated struct {
		Boost struct {
			LatchedAfter *bool `json:"latched_after"`
		} `json:"boost"`
	}
	if err := json.Unmarshal(env.Payload, &stated); err != nil {
		return false, fmt.Errorf("engine: decode %s in %s: %w", env.ID, logName, err)
	}
	if stated.Boost.LatchedAfter == nil {
		return false, fmt.Errorf("engine: %s in %s states no boost latched_after; the latch in force is restored, never assumed (ADR 0026, point 5)", env.ID, logName)
	}
	return *stated.Boost.LatchedAfter, nil
}

// approvalIndex returns the input index and validated approval that supplied
// the run's inherited state, or -1 and nil for none (ADR 0015, ADR 0027).
// Only Momentum records an acceptance. Without a known strategy, neither
// an approval nor an acceptance can establish the latch (ADR 0026, point 5),
// incident or sale attempt (ADR 0019, amended 2026-10-15). Fail closed
// even when the acceptance stands alone (AGENTS.md). Every reading of a
// log's sale attempt, latch, incident and pending cash starts here, so here
// a refusal mark recorded as an input refuses them: only in a log whose
// configuration reads cleanly as Boost's, one beside a retirement, fill or
// order status (checkBoostMarkAsInput); in any other log, Momentum's or one
// whose strategy is missing, unreadable or unknown, any such mark
// (checkAnyMarkAsInput), so an unread strategy never loosens the check
// (ADR 0026, point 5; fail closed, AGENTS.md).
func approvalIndex(entries []journal.Entry, logName string) (int, *event.OperatorRunApprovedPayload, error) {
	strategy, strategyErr := logStrategy(entries, logName)
	check := checkAnyMarkAsInput
	if strategyErr == nil && strategy == event.TargetWeightStrategyBoost {
		check = checkBoostMarkAsInput
	}
	if err := check(entries, logName); err != nil {
		return -1, nil, err
	}
	if strategyErr == nil && strategy == event.TargetWeightStrategyMomentum {
		return acceptedApprovalIndex(entries, logName)
	}

	// Boost leaves no mark on a refused approval. Only the engine's
	// second input can establish the state, before any later decision
	// can short-circuit a reader (ADR 0027, amended 2026-10-17).
	// An adapter cannot supply the engine's source (ADR 0025, point 3).
	var approval *event.OperatorRunApprovedPayload
	first := -1
	for i, entry := range entries {
		env := entry.Envelope
		if entry.Kind == journal.KindDecision && env.Type == event.RunApprovalAcceptedEventType {
			return -1, nil, acceptanceOutsideMomentum(logName, env.ID)
		}
		if env.Type != event.OperatorRunApprovedEventType {
			continue
		}
		switch {
		case strategyErr != nil:
			return -1, nil, fmt.Errorf("engine: %s holds run approval %s but its strategy cannot be read, so neither Boost's nor Momentum's approval rule applies (ADR 0027, amended 2026-10-17): %w", logName, env.ID, strategyErr)
		case strategy != event.TargetWeightStrategyBoost:
			return -1, nil, fmt.Errorf("engine: %s holds run approval %s in a log of strategy %q, which is neither Boost nor Momentum, so no approval rule applies (ADR 0027, amended 2026-10-17)", logName, env.ID, strategy)
		case first >= 0:
			return -1, nil, fmt.Errorf("engine: %s holds more than one run approval, %s and %s; a run holds at most one, and the log cannot show which took effect (ADR 0027, amended 2026-10-17)", logName, entries[first].Envelope.ID, env.ID)
		}
		if err := checkApprovalPlace(entries, i, logName); err != nil {
			return -1, nil, err
		}
		p, err := checkBoostApproval(entries, env, logName)
		if err != nil {
			return -1, nil, fmt.Errorf("engine: %s in %s: %w", env.ID, logName, err)
		}
		first, approval = i, p
	}
	return first, approval, nil
}

// recoverableBoostRules is the list of earlier Boost rules versions the
// readers may read as current (ADR 0016, note of 2026-12-25). It is assigned
// only here; tests swap it through export_test.go.
var recoverableBoostRules = targetweight.BoostRecoverableRules

// checkBoostApproval applies the current Boost handler's schema, payload
// and account checks only when the approval and opening configuration
// share the exact strategy version, including the build, under current
// Boost rules or an earlier version listed as recoverable (ADR 0015, ADR
// 0016 and its note of 2026-12-25, docs/manual/restart.md, "What the
// approval says"). Any other version gets the same refusal message as an
// unlisted one, so with the list empty every reader refuses as before.
func checkBoostApproval(entries []journal.Entry, env event.Envelope, logName string) (*event.OperatorRunApprovedPayload, error) {
	strategy, rules, _, err := event.DecomposeStrategyVersion(env.StrategyVersion)
	if err != nil || strategy != event.TargetWeightStrategyBoost ||
		(rules != targetweight.RulesVersion && !slices.Contains(recoverableBoostRules(), rules)) {
		return nil, fmt.Errorf("recorded strategy version %q does not establish the current Boost rules %s (ADR 0016)", env.StrategyVersion, targetweight.RulesVersion)
	}
	return checkApprovalContents(entries, env, event.TargetWeightStrategyBoost, logName)
}

// checkApprovalPlace refuses the approval at index i of entries unless it
// is where the engine applies one: the log's second record, straight after
// its opening target-weight configuration, the two the engine's own inputs
// at input sequences 1 and 2 (ADR 0027, amended 2026-10-17; an adapter
// cannot supply the engine's source, ADR 0025, point 3), the approval
// carrying the configuration's hash. The engine's resume refuses an
// approval at any other index of the log's records, so the placement is
// read by record, not by counting inputs: a decision before the approval
// moves it out of its place.
func checkApprovalPlace(entries []journal.Entry, i int, logName string) error {
	entry, config := entries[i], entries[0]
	env := entry.Envelope
	if i != 1 {
		return fmt.Errorf("engine: %s holds run approval %s at input sequence %d as its record %d, not its second record, straight after its configuration, the only place the engine applies an approval (ADR 0027, amended 2026-10-17)", logName, env.ID, env.Sequence, i+1)
	}
	if !engineInput(entry) || env.Sequence != 2 ||
		!engineInput(config) || config.Envelope.Type != event.TargetWeightConfigurationEventType || config.Envelope.Sequence != 1 {
		return fmt.Errorf("engine: %s holds run approval %s at input sequence %d; expected the configuration and approval as the first two inputs from the engine, at sequences 1 and 2 (ADR 0027, amended 2026-10-17)", logName, env.ID, env.Sequence)
	}
	if env.ConfigurationHash != config.Envelope.ConfigurationHash {
		return fmt.Errorf("engine: %s holds run approval %s with a different configuration hash from its configuration input %s (ADR 0027, amended 2026-10-17)", logName, env.ID, config.Envelope.ID)
	}
	return nil
}

// checkApprovalContents applies the checks of strategy's handler that do
// not depend on its rules version: the approval and the opening
// configuration share the exact strategy version, the approval is at a
// schema version the handler reads and decodes there, it is for the
// configuration's account, and it states only strategy's state in force,
// Boost's latch or an IRA's momentum state (ADR 0015, ADR 0016; ADR 0026,
// point 5). For Boost these are complete: an approval that passes them
// also passes the gate the handler restores from it, which the approval's
// own validation already holds.
func checkApprovalContents(entries []journal.Entry, env event.Envelope, strategy, logName string) (*event.OperatorRunApprovedPayload, error) {
	if configVersion := entries[0].Envelope.StrategyVersion; configVersion != env.StrategyVersion {
		return nil, fmt.Errorf("approval strategy version %q differs from the opening configuration's %q (ADR 0016)", env.StrategyVersion, configVersion)
	}
	if !slices.Contains(event.OperatorRunApprovedVersions(), env.SchemaVersion) {
		return nil, fmt.Errorf("approval schema version %d is not one the %s handler reads (ADR 0015)", env.SchemaVersion, handlerName(strategy))
	}
	p, err := event.DecodeRecordedOperatorRunApproved(env.Payload, env.SchemaVersion)
	if err != nil {
		return nil, err
	}
	account, err := logAccount(entries, logName)
	if err != nil {
		return nil, fmt.Errorf("configuration input %s names no readable account", entries[0].Envelope.ID)
	}
	if p.AccountID != account {
		return nil, fmt.Errorf("approval is for another account, %q, but the configuration names %q", p.AccountID, account)
	}
	switch {
	case strategy == event.TargetWeightStrategyBoost && p.Momentum != nil:
		return nil, fmt.Errorf("approval states an IRA's momentum state instead of Boost's latch (ADR 0026, point 5)")
	case strategy == event.TargetWeightStrategyMomentum && p.Momentum == nil:
		return nil, fmt.Errorf("approval states Boost's latch instead of an IRA's momentum state (ADR 0026, point 5)")
	}
	return &p, nil
}

// handlerName is the name a refusal gives strategy's handler.
func handlerName(strategy string) string {
	if strategy == event.TargetWeightStrategyMomentum {
		return "Momentum"
	}
	return "Boost"
}

// engineSource is the source the engine records its own inputs with, the
// configuration and the approval; no adapter input carries it (ADR 0025,
// point 3).
const engineSource = "engine"

// engineInput reports whether entry is an input the engine recorded itself.
func engineInput(entry journal.Entry) bool {
	return entry.Kind == journal.KindInput && entry.Envelope.Source == engineSource
}
