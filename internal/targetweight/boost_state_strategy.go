package targetweight

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// boostStrategy stages the latch and target in force across deciding
// closes. The latch is recovered from the last strategy.targets.decided
// and never recomputed. A quiet close can also set or clear the pending
// gap (ADR 0026 point 5, amended 2026-10-18).
type boostStrategy struct {
	latched    bool
	inForce    float64
	inForceSet bool
	gap        bool
}

// seedStrategy starts with the verified approval's latch and no target
// or gap. A dry bar or refused approval carries no latch (ADR 0030 §2).
func (l *boostOrders) seedStrategy(f boostStateFrame) error {
	latched := f.approval.Boost.Latched
	l.strategy = boostStrategy{latched: latched != nil && *latched}
	if l.h.latched != l.strategy.latched {
		return errors.New("the Boost opening holds a latch no accepted approval states")
	}
	return nil
}

// checkStrategy requires the handler's latch, target in force and gap to
// match the staged history after every input (ADR 0030 §2).
func (l *boostOrders) checkStrategy() error {
	h, s := l.h, l.strategy
	if h.latched != s.latched || h.inForce != s.inForce || h.inForceSet != s.inForceSet {
		return errors.New("the Boost latch or target in force changed outside a proved deciding close")
	}
	if s.gap != (len(h.gap) != 0) {
		return errors.New("the Boost gap sessions disagree with stated closes")
	}
	return nil
}

// checkSessionCutoff requires a counted session's exact period_end to be
// a whole second. decisionID drops fractions and decoding can truncate
// them before the identity check (ADR 0030 §§1, 4). The caller has already
// decoded the session and rejected duplicate keys.
func checkSessionCutoff(payload json.RawMessage) error {
	var members map[string]json.RawMessage
	if json.Unmarshal(payload, &members) != nil || members["period_end"] == nil {
		return errors.New("cannot state a Boost session: period_end is not stated as a string")
	}
	if err := boostWholeSecondCutoff(members["period_end"]); err != nil {
		return errors.New("cannot state a Boost session with a sub-second cutoff (decision IDs are whole seconds)")
	}
	return nil
}

// checkCleanHistory refuses a deciding close after venue evidence or an
// owner clearance, even if the target omits it (ADR 0030 §2). A clearance
// also records an end, so check it first. A proved dry end has no venue.
func (l *boostOrders) checkCleanHistory() error {
	if len(l.cleared) != 0 || slices.ContainsFunc(l.entries, func(e boostOrder) bool {
		return e.state.OwnerClearanceID != nil
	}) {
		return errors.New("cannot state a Boost decision after an owner clearance")
	}
	for _, e := range l.entries {
		o := e.state
		synthetic := o.SyntheticEndID != nil && e.synthetic != nil
		if e.accepted || o.FirstAcknowledgement != nil || len(o.PossibleNamingInputIDs) != 0 ||
			o.VenueID != nil || o.End != nil && !synthetic {
			return errors.New("cannot state a Boost decision after a venue acknowledgement, naming or end")
		}
	}
	return nil
}

// checkPrior binds a deciding close's figures to the staged prior latch and
// target in force. Gap sessions are refused rather than stated: ADR 0026
// point 5 records a gap on the first decision that reads a bar after it,
// unless a quiet session with a bar comes between them (a warm-up gap is
// skipped the same way), and this builder does not yet prove the ordered
// list. The handler clears the gap on any bar close, so the staged flag
// and check keep the two in step.
func (l *boostOrders) checkPrior(b event.BoostFigures) error {
	s, h := l.strategy, l.h
	switch {
	case len(b.GapSessions) != 0:
		return errors.New("the Boost target lists gap sessions without missing-bar evidence")
	case b.LatchedBefore != s.latched:
		return errors.New("target disagrees with the prior latch")
	case b.TargetInForce != s.inForce || b.TargetInForceSet != s.inForceSet:
		return errors.New("target disagrees with the prior target in force")
	case h.replan || h.replanCause != (event.BoostReplan{}):
		return errors.New("the Boost handler holds a replan the stated history cannot explain")
	}
	return checkBoostTargetHistory(b)
}

// readStale states the one target Handler.applySession withholds when the
// accepted snapshot is missing or not as of the close
// (WithheldStaleAccountSnapshot; ADR 0026 points 1–2, ADR 0030 §§1–2). Only
// the latch moves. A stale close behind a paper order stays refused: the
// gate cannot yet show that it still holds that order (ADR 0030 §2).
func (l *boostOrders) readStale(r StateResult, at time.Time) error {
	h, in, d := l.h, r.Input, r.Decisions
	for _, e := range l.entries {
		switch {
		case e.release.Send && e.release.Side == event.OrderSideSell:
			return errors.New("cannot state a stale Boost decision behind a paper sell reservation")
		case e.release.Send:
			return errors.New("cannot state a stale Boost decision behind a paper buy")
		}
	}
	// A dry release always ends synthetically, so no open order remains.
	if l.snapshot != nil || h.snapshot != nil {
		if err := l.checkSnapshot(time.Time{}); err != nil {
			return err
		}
	}
	if len(d) != 1 {
		return errors.New("expected one withheld target for a stale account snapshot")
	}
	t, err := orderDecision[event.TargetsDecidedPayload](in, d[0], event.TargetsDecidedEventType, at)
	if err != nil {
		return err
	}
	id := h.cfg.Boost.InstrumentID
	if d[0].ID != decisionID(h.cfg.AccountID, at) || t.AccountID != h.cfg.AccountID || t.StrategyID != h.cfg.StrategyID ||
		!t.DecisionTime.Equal(at) || !t.SessionPeriodEnd.Equal(at) || t.Boost.InstrumentID != id {
		return errors.New("withheld target disagrees with the run or the close")
	}
	if t.Outcome != event.TargetsOutcomeWithheld || t.WithheldReason != event.WithheldStaleAccountSnapshot || len(t.Targets) != 0 {
		return errors.New("withheld target disagrees with the stale account snapshot")
	}
	if t.Detail != l.staleDetail(at) {
		return errors.New("withheld target detail disagrees with the stated snapshot")
	}
	if t.Boost.Close != l.bar.Adjusted.Close {
		return errors.New("target disagrees with the adjusted close")
	}
	if err := l.checkPrior(t.Boost); err != nil {
		return err
	}
	if t.Boost.LatchedAfter != h.latched {
		return errors.New("target disagrees with the close, latch or weight in force")
	}
	if !t.Boost.Watched.Equal(h.watchedFigures()) || !slices.Equal(t.Boost.UndecidedOrders, h.undecidedFigures()) || t.Boost.NoVenue != h.noVenue() {
		return errors.New("target disagrees with watched or undecided orders")
	}
	l.strategy.latched = h.latched
	return nil
}

// staleDetail is the exact text Handler.applySession gives the branch the
// stated snapshot selects. A test pins both branches to the handler's text,
// so drift fails closed (ADR 0030 §1).
func (l *boostOrders) staleDetail(at time.Time) string {
	account := l.h.cfg.AccountID
	if l.snapshot == nil || l.snapshot.p.AsOf.Before(at) {
		return fmt.Sprintf("no account snapshot for %s as of the session closing %s", account, at.Format(time.RFC3339))
	}
	return fmt.Sprintf("the account snapshot for %s is as of %s, after the session closing %s; orders are valued at that close",
		account, l.snapshot.p.AsOf.Format(time.RFC3339), at.Format(time.RFC3339))
}
