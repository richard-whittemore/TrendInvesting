package report

import (
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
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
// journal unreadable (docs/manual/alerts-and-dashboard.md).
//
// A momentum run (an IRA) also commits an approval it refused, with no mark
// of the refusal, so its strategy.run.approval-accepted decision naming the
// approval, its sequence and the configuration's account is the only
// evidence it accepted one (ADR 0027, note of 2026-10-28). Without a
// decision that fits it exactly, whether an approval that may carry Halted
// is in force is unknown, so it is an error too, never "not applied": the
// account is never shown Normal on it. So is a decision that does not read,
// or one naming the approval with another sequence or account, which the
// engine cannot read back either (ADR 0027, note of 2026-10-28, "cannot be
// read back"; fail closed, AGENTS.md).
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
		return true, nil
	}
	accepted := false
	for _, e := range log[i+1:] {
		if e.Type != event.RunApprovalAcceptedEventType {
			continue
		}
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
		accepted = true
	}
	if !accepted {
		return false, fmt.Errorf("report: %s %q has no %s that fits it in %q's log, so whether its state is in force is unknown",
			approval.Type, approval.ID, event.RunApprovalAcceptedEventType, cfg.AccountID)
	}
	return true, nil
}
