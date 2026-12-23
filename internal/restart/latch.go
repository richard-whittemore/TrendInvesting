package restart

import (
	"encoding/json"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// CheckApprovedLatch requires the approved log to belong to the approval's
// account and name Boost (ADR 0027, ADR 0029). It checks the latch against
// the log's last strategy.targets.decided's latched_after (only a decision
// by this run, since recovery inputs have no acceptance record, ADR 0027),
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
	latched, from, found, err := latchAtEnd(entries, approval.AccountID, logName)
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
func latchAtEnd(entries []journal.Entry, accountID, logName string) (latched bool, from event.Envelope, found bool, err error) {
	strategy, err := approvalStrategy(entries, logName)
	if err != nil {
		return false, event.Envelope{}, false, err
	}
	if strategy != event.TargetWeightStrategyBoost {
		return false, event.Envelope{}, false, fmt.Errorf("engine: %s is not a Boost run's log: its configuration names strategy %q (ADR 0029)", logName, strategy)
	}
	start, err := soleApproval(entries, logName)
	if err != nil {
		return false, event.Envelope{}, false, err
	}
	if start.account != accountID {
		return false, event.Envelope{}, false, fmt.Errorf("engine: %s is the run of %q, not of %q (ADR 0027)", logName, start.account, accountID)
	}
	for i := len(entries) - 1; i >= 0; i-- {
		env := entries[i].Envelope
		switch {
		case env.Type == event.TargetsDecidedEventType:
			if entries[i].Kind != journal.KindDecision {
				return false, env, false, fmt.Errorf("engine: %s in %s is a recovery input whose acceptance cannot be established (ADR 0027)", env.ID, logName)
			}
			config, _ := configurationInput(entries) // approvalStrategy read this input.
			latched, err := decidedLatch(env, config.ConfigurationHash, accountID, logName)
			return latched, env, err == nil, err
		case i == start.approval:
			return start.latched, env, true, nil
		}
	}
	return false, event.Envelope{}, false, nil
}

// decidedLatch returns the latched_after of a strategy.targets.decided,
// read as readDecision reads a decision (ADR 0015). Every version states it,
// so a record that leaves it out or null refuses: the latch is restored,
// never assumed (ADR 0026, point 5).
func decidedLatch(env event.Envelope, configurationHash, accountID, logName string) (bool, error) {
	p, err := readDecision[event.TargetsDecidedPayload](env, event.TargetsDecidedVersions(), logName)
	if err != nil {
		return false, err
	}
	if p.AccountID != accountID || p.StrategyID != event.TargetWeightStrategyBoost || env.ConfigurationHash != configurationHash {
		return false, fmt.Errorf("engine: %s in %s does not match the opening Boost configuration for %q: decision account %q, strategy %q, configuration hash %q (ADR 0026, point 5)", env.ID, logName, accountID, p.AccountID, p.StrategyID, env.ConfigurationHash)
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
// or returns -1 for none. Momentum records its acceptance (ADR 0027, note
// of 2026-10-28). Boost leaves no mark on a refused approval, so an ambiguous
// log cannot establish the latch (ADR 0026, point 5), incident or sale
// attempt (ADR 0019, amended 2026-10-15). A log holding an approval whose
// configuration names neither strategy, or cannot be read, refuses: neither
// rule can be applied to it (fail closed, AGENTS.md).
func approvalIndex(entries []journal.Entry, logName string) (int, error) {
	if _, ok := firstApproval(entries); !ok {
		return -1, nil
	}
	strategy, err := approvalStrategy(entries, logName)
	if err != nil {
		return -1, err
	}
	if strategy == event.TargetWeightStrategyMomentum {
		return acceptedApprovalIndex(entries, logName)
	}
	start, err := soleApproval(entries, logName)
	return start.approval, err
}

// approvalStrategy identifies the applicable approval rule, naming the
// affected approval when the configuration cannot establish it (ADR 0027).
func approvalStrategy(entries []journal.Entry, logName string) (string, error) {
	strategy, err := logStrategy(entries, logName)
	if err == nil && (strategy == event.TargetWeightStrategyBoost || strategy == event.TargetWeightStrategyMomentum) {
		return strategy, nil
	}
	approval, ok := firstApproval(entries)
	if ok {
		if entries[0].Kind != journal.KindInput || entries[0].Envelope.Type != event.TargetWeightConfigurationEventType {
			return "", fmt.Errorf("engine: %s holds run approval %s at input sequence %d but does not open with a target-weight configuration input (ADR 0027)", logName, approval.ID, approval.Sequence)
		}
		logName = fmt.Sprintf("%s holding run approval %s", logName, approval.ID)
	}
	if err != nil {
		return "", fmt.Errorf("engine: the strategy of %s cannot be read (ADR 0027): %w", logName, err)
	}
	return "", fmt.Errorf("engine: %s names strategy %q, which is neither Boost nor Momentum, so no approval rule applies (ADR 0027, amended 2026-10-17)", logName, strategy)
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

// boostStart identifies the account and any latch inherited at startup (ADR 0026, point 5).
type boostStart struct {
	account  string
	approval int // index of the approval, or -1 when the run had none
	latched  bool
}

// soleApproval checks that Boost's only approval, if present, is the engine's
// second input and states the latch for the opening configuration's account
// and hash (ADR 0027, amended 2026-10-17 and note of 2026-10-28).
// The log keeps even a refused approval.
// An adapter cannot supply the engine's source (ADR 0025, point 3).
func soleApproval(entries []journal.Entry, logName string) (boostStart, error) {
	start := boostStart{approval: -1}
	inputs := 0
	for i, entry := range entries {
		env := entry.Envelope
		if entry.Kind == journal.KindInput {
			inputs++
		}
		if env.Type != event.OperatorRunApprovedEventType {
			continue
		}
		if start.approval >= 0 {
			return boostStart{approval: -1}, fmt.Errorf("engine: %s holds more than one run approval, %s and %s; a run holds at most one, and the log cannot show which took effect (ADR 0027, amended 2026-10-17)", logName, entries[start.approval].Envelope.ID, env.ID)
		}
		config := entries[0]
		if inputs != 2 || !engineInput(entry) || env.Sequence != 2 ||
			!engineInput(config) || config.Envelope.Type != event.TargetWeightConfigurationEventType || config.Envelope.Sequence != 1 {
			return boostStart{approval: -1}, fmt.Errorf("engine: %s holds run approval %s at input sequence %d; expected Boost's configuration and approval as the first two inputs from the engine, at sequences 1 and 2 (ADR 0027, amended 2026-10-17)", logName, env.ID, env.Sequence)
		}
		start.approval = i
	}
	account, err := logAccount(entries, logName)
	if err != nil {
		if start.approval >= 0 {
			return boostStart{approval: -1}, fmt.Errorf("engine: %s holds run approval %s but its configuration input %s names no readable account (ADR 0027, amended 2026-10-17): %w", logName, entries[start.approval].Envelope.ID, entries[0].Envelope.ID, err)
		}
		return start, fmt.Errorf("engine: the Boost configuration in %s names no readable account (ADR 0027): %w", logName, err)
	}
	start.account = account
	if start.approval >= 0 {
		env := entries[start.approval].Envelope
		config := entries[0].Envelope
		approval, err := targetweight.DecodeRecordedBoostApproval(env, config.ConfigurationHash, account)
		if err != nil {
			return boostStart{approval: -1}, fmt.Errorf("engine: run approval %s in %s at schema version %d (ADR 0027): %w", env.ID, logName, env.SchemaVersion, err)
		}
		if env.StrategyVersion != config.StrategyVersion || !boostReadsApproval(config.StrategyVersion, env.SchemaVersion) {
			return boostStart{approval: -1}, fmt.Errorf("engine: run approval %s in %s at schema version %d cannot be confirmed under the recorded Boost rules (configuration %q, approval %q; ADR 0027)", env.ID, logName, env.SchemaVersion, config.StrategyVersion, env.StrategyVersion)
		}
		start.latched = *approval.Boost.Latched
	}
	return start, nil
}

// boostReadsApproval reports whether the recorded handler read this schema
// (ADR 0015, ADR 0016, targetweight.RulesVersion). Rules 1.9.0 dropped
// schema 1. Builds at 1.23.0 span the addition of schema 5 (ADR 0027,
// amended 2026-10-22), so only schemas through 4 are certain there.
func boostReadsApproval(version string, schema uint32) bool {
	strategy, rules, _, err := event.DecomposeStrategyVersion(version)
	if err != nil || strategy != event.TargetWeightStrategyBoost {
		return false
	}
	var last uint32
	switch rules {
	case "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.8.0":
		return schema == event.OperatorRunApprovedNoCashScopeVersion
	case "1.9.0", "1.11.0", "1.12.0", "1.13.0", "1.15.0", "1.16.0", "1.17.0", "1.18.0":
		last = 2
	case "1.19.0", "1.20.0", "1.21.0", "1.22.0":
		last = 3
	case "1.23.0":
		last = 4
	case "1.24.0", "1.25.0":
		last = 5
	case "1.27.0", "1.28.0", "1.29.0", "1.30.0", "1.31.0", "1.32.0", "1.33.0", "1.34.0":
		last = 6
	case "1.35.0", "1.36.0", "1.37.0":
		last = 7
	case "1.38.0", "1.39.0", "1.40.0", "1.41.0", "1.42.0", "1.43.0", "1.44.0", "1.45.0":
		last = 8
	}
	return schema >= event.OperatorRunApprovedCashScopeVersion && schema <= last
}

// engineSource is the source the engine records its own inputs with, the
// configuration and the approval; no adapter input carries it (ADR 0025,
// point 3).
const engineSource = "engine"

// engineInput reports whether entry is an input the engine recorded itself.
func engineInput(entry journal.Entry) bool {
	return entry.Kind == journal.KindInput && entry.Envelope.Source == engineSource
}
