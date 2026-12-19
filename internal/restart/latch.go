package restart

import (
	"encoding/json"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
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
	if err := soleApproval(entries, logName); err != nil {
		return false, event.Envelope{}, false, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		env := entries[i].Envelope
		switch env.Type {
		case event.TargetsDecidedEventType:
			latched, err := decidedLatch(env, logName)
			return latched, env, err == nil, err
		case event.OperatorRunApprovedEventType:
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

// soleApproval refuses a log holding more than one run approval, or one
// anywhere but in the run's startup position: its second input, straight
// after the configuration (ADR 0027, amended 2026-10-17), with nothing but
// the configuration before it. A Boost run records nothing when it refuses
// an approval, so the log cannot show which one took effect: a later one,
// or one handed to a run that started without one, which the run refused,
// could otherwise replace the latch (ADR 0026, point 5) or the incident's
// sale attempt (ADR 0019, amended 2026-10-15) the run restored or decided.
// The chain of runs refuses two approvals too (approvalOf); every reading of
// the state a fresh run inherits does the same (fail closed, AGENTS.md).
// logName names the approved log in a refusal.
func soleApproval(entries []journal.Entry, logName string) error {
	first := ""
	for i, entry := range entries {
		env := entry.Envelope
		if entry.Kind != journal.KindInput || env.Type != event.OperatorRunApprovedEventType {
			continue
		}
		if first != "" {
			return fmt.Errorf("engine: %s holds more than one run approval, %s and %s; a run holds at most one, and the log cannot show which took effect (ADR 0027, amended 2026-10-17)", logName, first, env.ID)
		}
		if i > 1 || (i == 1 && entries[0].Kind != journal.KindInput) {
			return fmt.Errorf("engine: %s holds run approval %s at sequence %d; a run's approval is its second input, straight after the configuration, so one recorded later is one the run refused, and the log cannot show the state it left in force (ADR 0027, amended 2026-10-17)", logName, env.ID, i+1)
		}
		first = env.ID
	}
	return nil
}
