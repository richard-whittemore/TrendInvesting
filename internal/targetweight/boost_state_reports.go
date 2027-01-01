package targetweight

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
)

// readReport stages a report and flags every application for a per-call
// evidence check, even when order history is unchanged (ADR 0030 §§1–3).
// The caller must first clone the entries and discard the stage on failure.
func (l *boostOrders) readReport(r StateResult) (*event.StateReport, bool, error) {
	in := r.Input
	if r.Err != nil {
		report, err := l.h.boostRefusal(r)
		if err == nil && in.Type == event.OrderLifecycleEventType {
			err = l.nameRefused(in, report)
		}
		return report, false, err
	}
	if len(r.Decisions) != 0 {
		return nil, false, fmt.Errorf("unexpected decisions for applied Boost input %s", in.ID)
	}
	clearance := in.Type == event.RebalanceClearedEventType
	switch {
	case clearance && in.Source != operator.Source:
		return nil, false, errors.New("the Boost clearance source must be operator")
	case !clearance && in.Source != l.h.cfg.Adapter:
		return nil, false, errors.New("the Boost order status source must be the configured adapter")
	case !l.h.counted:
		return nil, false, fmt.Errorf("applied Boost input %s was not counted", in.ID)
	}
	if err := checkReportText(in); err != nil {
		return nil, false, err
	}
	if clearance {
		return l.stateClearance(in)
	}
	return l.stateLifecycle(in)
}

// stateClearance ends only an undecided send=true order with no venue
// acknowledgement or learned ID, at the owner's as_of (ADR 0026 point 2,
// ADR 0030 §2). The gate reservation and earlier possible naming survive.
func (l *boostOrders) stateClearance(in event.Envelope) (*event.StateReport, bool, error) {
	p, err := decodeInput[event.RebalanceClearedPayload](in, event.RebalanceClearedSchemaVersion)
	if err != nil {
		return nil, false, err
	}
	if !in.EventTime.Equal(p.AsOf) {
		return nil, false, errors.New("the Boost clearance event time disagrees with as_of")
	}
	for _, id := range p.ClientOrderIDs {
		i := l.index(id)
		if i < 0 || l.entries[i].state.OwnerClearanceID != nil {
			return nil, false, fmt.Errorf("the Boost clearance requires a stated uncleared order %s", id)
		}
		e := &l.entries[i]
		o := &e.state
		if !e.release.Send || e.release.Mode == event.TradingModeDryRun || e.accepted ||
			o.End != nil || o.SyntheticEndID != nil || o.FirstAcknowledgement != nil || o.VenueID != nil {
			return nil, false, fmt.Errorf("order %s is ineligible for Boost clearance (ADR 0026 point 2, ADR 0030 §2)", id)
		}
		o.End = &event.StateOrderEnd{CauseID: in.ID, Status: "cleared", EndedAt: p.AsOf.UTC()}
		o.OwnerClearanceID = new(in.ID)
	}
	l.cleared = append(slices.Clip(l.cleared), p.ClientOrderIDs...)
	return appliedBoostReport(p.ClientOrderIDs), true, nil
}

func appliedBoostReport(ids []string) *event.StateReport {
	return &event.StateReport{Outcome: "applied", ClientOrderIDs: ids, PossibleVenueOrderIDs: []string{}}
}

// stateLifecycle keeps the first acknowledgement separate from the first
// deciding word and the first venue end (ADR 0026 point 2, ADR 0030 §2).
func (l *boostOrders) stateLifecycle(in event.Envelope) (*event.StateReport, bool, error) {
	p, err := decodeInput[event.LimitOrderLifecyclePayload](in, event.OrderLifecycleLimitVersion)
	if err != nil {
		return nil, false, err
	}
	i := l.index(p.ClientOrderID)
	if i < 0 || !p.Describes(l.entries[i].release) {
		return nil, false, fmt.Errorf("the Boost order status does not describe a stated release %s", p.ClientOrderID)
	}
	if l.entries[i].release.Side == event.OrderSideSell {
		return nil, false, errors.New("cannot state a venue report on a Boost sell until its reservation is stated (ADR 0030 §2)")
	}
	e := &l.entries[i]
	first := e.state.FirstAcknowledgement == nil
	// A submission acknowledges without deciding. Only the first venue
	// ID and the first terminal word survive later reports, even ones
	// dated earlier (Handler.applyLifecycle, ADR 0026 point 2, ADR 0030 §2).
	if first {
		e.state.FirstAcknowledgement = &event.StateAcknowledgement{InputID: in.ID, At: p.OccurredAt.UTC()}
		e.state.VenueID = new(p.OrderID)
	}
	if e.state.End == nil {
		if rejected, decides := BoostLifecycleWord(p.Status); decides && !rejected {
			e.accepted = true
		}
		if p.Terminal() {
			e.state.End = &event.StateOrderEnd{CauseID: in.ID, Status: p.Status, EndedAt: p.OccurredAt.UTC()}
		}
	}
	return appliedBoostReport([]string{p.ClientOrderID}), true, nil
}

// Match the v1 state timestamp before decoding can truncate evidence
// or accept a nonstandard offset (event.stateTimestamp, ADR 0030 §4).
var boostReportTimestamp = regexp.MustCompile(`^"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])"$`)

func checkReportText(in event.Envelope) error {
	if err := event.RefuseRewrittenText(in.Payload); err != nil {
		return err
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(in.Payload, &members); err != nil {
		return err
	}
	key := "as_of"
	if in.Type == event.OrderLifecycleEventType {
		if members["order_id"] == nil {
			return errors.New("the Boost order status lacks order_id")
		}
		key = "occurred_at"
	}
	if !boostReportTimestamp.Match(members[key]) {
		return fmt.Errorf("the Boost input %s requires an exact RFC 3339 %s through nanoseconds", in.ID, key)
	}
	return nil
}

func (l *boostOrders) index(id string) int {
	return slices.IndexFunc(l.entries, func(e boostOrder) bool { return e.release.ClientOrderID == id })
}

// nameRefused asks only about earlier releases. VenueReportNames returns
// a specific predicate exactly when its membership lookup succeeds, even
// if one release makes both predicates match the same set (ADR 0026
// point 2, clarified 2026-12-16, ADR 0030 §2).
func (l *boostOrders) nameRefused(in event.Envelope, report *event.StateReport) error {
	looked := false
	names, venue := event.VenueReportNames(in, func(id string) bool {
		if l.index(id) < 0 {
			return false
		}
		looked = true
		return true
	})
	if !venue {
		return errors.New("expected a refused Boost venue report")
	}
	report.AllEarlierReleases = !looked
	for i := range l.entries {
		o := &l.entries[i].state
		if names(o.ClientOrderID) {
			report.PossibleVenueOrderIDs = append(report.PossibleVenueOrderIDs, o.ClientOrderID)
			o.PossibleNamingInputIDs = append(slices.Clip(o.PossibleNamingInputIDs), in.ID)
			slices.Sort(o.PossibleNamingInputIDs)
		}
	}
	n := len(report.PossibleVenueOrderIDs)
	if looked && n != 1 || !looked && n != len(l.entries) {
		return errors.New("refused Boost report names disagree with stated history")
	}
	slices.Sort(report.PossibleVenueOrderIDs)
	return nil
}
