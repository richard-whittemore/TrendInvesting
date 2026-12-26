package report

import (
	"fmt"
	"slices"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// readApproval decodes a fresh run's approval by the rule the engine reads it
// by (event.DecodeRecordedOperatorRunApproved), at any version an engine has
// recorded, version 1 included: a key left out, or one the approval does not
// hold, is refused, never read as a state the owner did not state (ADR 0026,
// point 5; ADR 0015). A caller returns the error, so the journal is reported
// unreadable (docs/manual/alerts-and-dashboard.md).
func readApproval(e event.Envelope) (event.OperatorRunApprovedPayload, error) {
	p, err := event.DecodeRecordedOperatorRunApproved(e.Payload, e.SchemaVersion)
	if err != nil {
		return p, fmt.Errorf("report: %s %q: %w", e.Type, e.ID, err)
	}
	return p, nil
}

// appliedApproval reports whether the approval at index i of log is the one
// the engine applies: the engine records a fresh run's approval only as the
// log's second record, straight after its target-weight configuration, and
// refuses any other (ADR 0027, amended 2026-10-17). Every reader takes an
// approval's state, its incident in force and its fresh start, only from that
// one, so a misplaced approval carrying no incident never shows a Halted
// account Normal, and a misplaced one carrying an incident is not taken
// either. A log whose first record is not the configuration, or whose
// configuration does not read, is not one the engine began, so its
// second-record approval clears nothing (fail closed, AGENTS.md). The chain
// of runs holds the same placement rule (restart.FollowChain), since this
// package reads the chain and the chain cannot read this package, so it
// follows no other approval to an earlier run.
//
// The engine refuses a second-record approval for another account or one
// carrying the other strategy's state (strategies share no state, AGENTS.md
// rule 4), so such an approval is an error, and the caller reports the
// journal unreadable (docs/manual/alerts-and-dashboard.md). So is any
// strategy.run.approval-accepted in a log whose configuration is not
// Momentum's: only a Momentum run records one, and the engine refuses a log
// holding one otherwise (restart's acceptanceOutsideMomentum).
//
// A momentum run (an IRA) also commits an approval it refused, with no mark
// of the refusal, so its strategy.run.approval-accepted decision naming the
// approval, its sequence and the configuration's account is the only
// evidence it accepted one (ADR 0027, note of 2026-10-28). Without a
// decision that fits it exactly, whether an approval that may carry Halted
// is in force is unknown, so it is an error too, never "not applied": the
// account is never shown Normal on it. So is a decision that does not read,
// one naming the approval with another sequence or account, one whose
// rebalance in progress differs from the approval's, one caused by an input
// other than the approval it names (the recorder stamps a decision with its
// input's ID), one accepting an approval whose envelope configuration hash
// is not the configuration's (compared as recorded, never recomputed), and
// a second acceptance of any approval, which the engine cannot read back
// either (docs/manual/restart.md, "The IRA records which approval it
// accepted"; ADR 0027, note of 2026-10-28, "cannot be read back"; restart's
// readAcceptance; fail closed, AGENTS.md). log carries no journal kinds, so
// whether the acceptance is a decision in the approval's own input group
// is checked by acceptancePlaced, which JournalAlerts applies first.
func appliedApproval(log []event.Envelope, i int) (bool, error) {
	if i != 1 || log[i].Type != event.OperatorRunApprovedEventType || log[0].Type != event.TargetWeightConfigurationEventType {
		return false, nil
	}
	var cfg event.TargetWeightConfigurationPayload
	// A configuration that does not read is not the engine's (above).
	if configured := read(log[0], configurationVersions, &cfg) == nil; !configured {
		return false, nil
	}
	approval := log[i]
	a, err := readApproval(approval)
	if err != nil {
		return false, err
	}
	momentum := isMomentum(cfg.StrategyID)
	if a.AccountID != cfg.AccountID || (a.Momentum != nil) != momentum {
		return false, fmt.Errorf("report: %s %q is for account %q, momentum state %t, in %q's %s log",
			approval.Type, approval.ID, a.AccountID, a.Momentum != nil, cfg.AccountID, cfg.StrategyID)
	}
	if !momentum {
		for _, e := range log[i+1:] {
			if e.Type == event.RunApprovalAcceptedEventType {
				return false, fmt.Errorf("report: %s %q is in %q's %s log, whose configuration is not Momentum's, so the log cannot be read back",
					e.Type, e.ID, cfg.AccountID, cfg.StrategyID)
			}
		}
		return true, nil
	}
	accepted, seen := false, ""
	for _, e := range log[i+1:] {
		if e.Type != event.RunApprovalAcceptedEventType {
			continue
		}
		if seen != "" {
			return false, secondAcceptance(e, seen)
		}
		seen = e.ID
		p, err := event.DecodeRunApprovalAccepted(e.Payload, e.SchemaVersion)
		if err != nil {
			return false, fmt.Errorf("report: %s %q: %w", e.Type, e.ID, err)
		}
		if p.ApprovalID != approval.ID {
			continue
		}
		if p.ApprovalSequence != approval.Sequence || p.AccountID != cfg.AccountID {
			return false, fmt.Errorf("report: %s %q accepts approval %q at sequence %d for account %q; the approval is at sequence %d in %q's log",
				e.Type, e.ID, approval.ID, p.ApprovalSequence, p.AccountID, approval.Sequence, cfg.AccountID)
		}
		if !sameRebalance(a.Momentum.RebalanceInProgress, p.RebalanceInProgress) {
			return false, fmt.Errorf("report: %s %q and approval %q disagree on the rebalance in progress, so %q's log cannot be read back",
				e.Type, e.ID, approval.ID, cfg.AccountID)
		}
		if e.CausationID != approval.ID {
			return false, fmt.Errorf("report: %s %q was caused by input %q, not approval %q it accepts, so %q's log cannot be read back",
				e.Type, e.ID, e.CausationID, approval.ID, cfg.AccountID)
		}
		if approval.ConfigurationHash != log[0].ConfigurationHash {
			return false, fmt.Errorf("report: %s %q accepts approval %q whose configuration hash %q is not configuration %q's %q, so %q's log cannot be read back",
				e.Type, e.ID, approval.ID, approval.ConfigurationHash, log[0].ID, log[0].ConfigurationHash, cfg.AccountID)
		}
		accepted = true
	}
	if !accepted {
		return false, fmt.Errorf("report: %s %q has no %s that fits it in %q's log, so whether its state is in force is unknown",
			approval.Type, approval.ID, event.RunApprovalAcceptedEventType, cfg.AccountID)
	}
	return true, nil
}

// acceptancePlaced refuses entries holding a strategy.run.approval-accepted
// record anywhere but where the engine's restart reader counts one: a
// decision in the input group of the log's second record, its approval, and
// only once (restart's acceptedApprovalIndex and readAcceptance; ADR 0027,
// note of 2026-10-28, "cannot be read back"). An input of that type, an
// acceptance in a later group or a second acceptance is an error, so the
// caller refuses the journal rather than take a refused approval as applied
// (fail closed, AGENTS.md). What the acceptance names is appliedApproval's
// check, which needs no kinds.
func acceptancePlaced(entries []journal.Entry) error {
	input, seen := -1, ""
	for i, entry := range entries {
		e := entry.Envelope
		if e.Type == event.RunApprovalAcceptedEventType {
			switch {
			case seen != "":
				return secondAcceptance(e, seen)
			case entry.Kind != journal.KindDecision:
				return fmt.Errorf("report: %s %q is recorded as an input, so the log cannot be read back", e.Type, e.ID)
			case input != 1 || entries[1].Envelope.Type != event.OperatorRunApprovedEventType:
				return fmt.Errorf("report: %s %q is outside the input group of the approval straight after the configuration, so the log cannot be read back", e.Type, e.ID)
			}
			seen = e.ID
		}
		if entry.Kind == journal.KindInput {
			input = i
		}
	}
	return nil
}

// secondAcceptance is the error for e, an approval acceptance after the one
// whose ID is first: the engine refuses a log holding two (restart's
// readAcceptance).
func secondAcceptance(e event.Envelope, first string) error {
	return fmt.Errorf("report: %s %q is a second approval acceptance after %q, so the log cannot be read back", e.Type, e.ID, first)
}

// sameRebalance reports whether a and b name the same rebalance in
// progress: its decision, decision time, phase and orders not terminal, as
// restart's sameRebalance compares them (ADR 0027, note of 2026-10-28).
func sameRebalance(a, b *event.RebalanceInProgress) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.DecisionID == b.DecisionID && a.DecisionTime.Equal(b.DecisionTime) &&
		a.Phase == b.Phase && slices.Equal(a.ClientOrderIDs, b.ClientOrderIDs)
}
