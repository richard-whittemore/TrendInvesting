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
	approval, err := approvalIndex(entries, logName)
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
			previous, err := event.DecodeRecordedOperatorRunApproved(env.Payload, env.SchemaVersion)
			if err != nil {
				return false, env, false, fmt.Errorf("engine: %s in %s: %w", env.ID, logName, err)
			}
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

// approvalIndex identifies the input that supplied the run's inherited state,
// or returns -1 for none. A Momentum acceptance must identify an approval
// input in its group (ADR 0027, note of 2026-10-28). Boost leaves no mark
// on a refused approval, so an ambiguous log cannot establish the latch
// (ADR 0026, point 5), incident or sale
// attempt (ADR 0019, amended 2026-10-15). A log holding an approval whose
// configuration names neither strategy, or cannot be read, refuses: neither
// rule can be applied to it (fail closed, AGENTS.md).
func approvalIndex(entries []journal.Entry, logName string) (int, error) {
	strategy, err := logStrategy(entries, logName)
	if err == nil && strategy == event.TargetWeightStrategyMomentum {
		return acceptedApprovalIndex(entries, logName)
	}
	approval, ok := firstApproval(entries)
	if !ok {
		return -1, nil
	}
	switch {
	case err != nil:
		return -1, fmt.Errorf("engine: %s holds run approval %s but its strategy cannot be read, so neither Boost's nor Momentum's approval rule applies (ADR 0027, amended 2026-10-17): %w", logName, approval.ID, err)
	case strategy == event.TargetWeightStrategyBoost:
		return soleApproval(entries, logName)
	default:
		return -1, fmt.Errorf("engine: %s holds run approval %s in a log of strategy %q, which is neither Boost nor Momentum, so no approval rule applies (ADR 0027, amended 2026-10-17)", logName, approval.ID, strategy)
	}
}

// firstApproval returns the log's first run approval, if it holds one.
func firstApproval(entries []journal.Entry) (event.Envelope, bool) {
	for _, entry := range entries {
		if entry.Envelope.Type == event.OperatorRunApprovedEventType {
			return entry.Envelope, true
		}
	}
	return event.Envelope{}, false
}

// soleApproval checks that Boost's only approval, if present, is the engine's
// second input and matches the opening configuration's hash and account
// (ADR 0027, amended 2026-10-17). Check it before a later decision or
// the absence of an incident can short-circuit a reader.
// An adapter cannot supply the engine's source (ADR 0025, point 3).
func soleApproval(entries []journal.Entry, logName string) (int, error) {
	first, inputs := -1, 0
	for i, entry := range entries {
		env := entry.Envelope
		if entry.Kind == journal.KindInput {
			inputs++
		}
		if env.Type != event.OperatorRunApprovedEventType {
			continue
		}
		if first >= 0 {
			return -1, fmt.Errorf("engine: %s holds more than one run approval, %s and %s; a run holds at most one, and the log cannot show which took effect (ADR 0027, amended 2026-10-17)", logName, entries[first].Envelope.ID, env.ID)
		}
		config := entries[0]
		if inputs != 2 || !engineInput(entry) || env.Sequence != 2 ||
			!engineInput(config) || config.Envelope.Type != event.TargetWeightConfigurationEventType || config.Envelope.Sequence != 1 {
			return -1, fmt.Errorf("engine: %s holds run approval %s at input sequence %d; expected Boost's configuration and approval as the first two inputs from the engine, at sequences 1 and 2 (ADR 0027, amended 2026-10-17)", logName, env.ID, env.Sequence)
		}
		if env.ConfigurationHash != config.Envelope.ConfigurationHash {
			return -1, fmt.Errorf("engine: %s holds run approval %s with a different configuration hash from its configuration input %s (ADR 0027, amended 2026-10-17)", logName, env.ID, config.Envelope.ID)
		}
		if err := checkBoostApproval(entries, env, logName); err != nil {
			return -1, fmt.Errorf("engine: %s in %s: %w", env.ID, logName, err)
		}
		first = i
	}
	return first, nil
}

// checkBoostApproval applies the current Boost handler's schema, payload
// and account checks only when the approval and opening configuration
// share the exact strategy version, including the build, under current
// Boost rules (ADR 0015, ADR 0016, docs/manual/restart.md, "What the approval says").
func checkBoostApproval(entries []journal.Entry, env event.Envelope, logName string) error {
	strategy, rules, _, err := event.DecomposeStrategyVersion(env.StrategyVersion)
	if err != nil || strategy != event.TargetWeightStrategyBoost || rules != targetweight.RulesVersion {
		return fmt.Errorf("recorded strategy version %q does not establish the current Boost rules %s (ADR 0016)", env.StrategyVersion, targetweight.RulesVersion)
	}
	if configVersion := entries[0].Envelope.StrategyVersion; configVersion != env.StrategyVersion {
		return fmt.Errorf("approval strategy version %q differs from the opening configuration's %q (ADR 0016)", env.StrategyVersion, configVersion)
	}
	if !slices.Contains(event.OperatorRunApprovedVersions(), env.SchemaVersion) {
		return fmt.Errorf("approval schema version %d is not one the Boost handler reads (ADR 0015)", env.SchemaVersion)
	}
	p, err := event.DecodeRecordedOperatorRunApproved(env.Payload, env.SchemaVersion)
	if err != nil {
		return err
	}
	account, err := logAccount(entries, logName)
	if err != nil {
		return fmt.Errorf("configuration input %s names no readable account", entries[0].Envelope.ID)
	}
	if p.AccountID != account {
		return fmt.Errorf("approval is for another account, %q, but the configuration names %q", p.AccountID, account)
	}
	if p.Momentum != nil {
		return fmt.Errorf("approval states an IRA's momentum state instead of Boost's latch (ADR 0026, point 5)")
	}
	return nil
}

// engineSource is the source the engine records its own inputs with, the
// configuration and the approval; no adapter input carries it (ADR 0025,
// point 3).
const engineSource = "engine"

// engineInput reports whether entry is an input the engine recorded itself.
func engineInput(entry journal.Entry) bool {
	return entry.Kind == journal.KindInput && entry.Envelope.Source == engineSource
}
