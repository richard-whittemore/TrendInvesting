package event

import (
	"errors"
	"fmt"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/sizing"
)

// RuleAddLadderHalfN names the rule for CampaignUnitAddedPayload.Rule: the
// next Unit is added half a campaign N above the PREVIOUS Unit's actual fill
// (The Turtle Rules p.19-20; ADR 0006 freezes the campaign N this rung is
// measured from).
const RuleAddLadderHalfN = "add.ladder.half-n"

// CampaignUnitAddedEventType identifies the Unit-added decision payload for
// the Envelope's Type field: an Add fill executed, and a further Unit joined
// the Campaign (CONTEXT.md: "Add").
//
// Like Campaign-opened, this is a *decision* event even though a fill caused
// it: the fill is the external fact, and this is the strategy stating what
// that fact means for its own position state.
const CampaignUnitAddedEventType = "strategy.campaign.unit-added"

// CampaignUnitAddedSchemaVersion is the current schema version of
// CampaignUnitAddedPayload, for the Envelope's SchemaVersion field.
// Version 2 adds AddN for the new Unit stop (ADR 0006).
const CampaignUnitAddedSchemaVersion uint32 = 2

// CampaignUnitAddedPayload records a further Unit joining an open Campaign,
// and the fresh Protective Stop set for that Unit ALONE.
//
// ProtectiveStop is this Unit's OWN stop — FillPrice - StopMultiple x
// CampaignN, measured from THIS Unit's actual fill, exactly as
// CampaignOpenedPayload.ProtectiveStop is measured from Unit 1's. It is
// deliberately not a move of any earlier Unit's stop: the Stop Ladder is what
// raises earlier Units' stops as later ones are added; this event only ever
// sets a brand new stop for the Unit that was just added (see the
// accompanying strategy.protective-stop.set event, emitted for this Unit
// alone, in the same Apply return).
//
// Units is the Campaign's total Unit count AFTER this Add — always equal to
// UnitIndex, since Units are added strictly in order; Validate checks the
// two agree, so a producer that ever let them drift fails rather than
// journaling a silently inconsistent count.
type CampaignUnitAddedPayload struct {
	// AddN is ADR 0006's recomputed N for this Add or its stop change.
	// Zero selects the Baseline's CampaignN; positive values are captured
	// before the decision bar and retained through the Add's fill.
	AddN float64 `json:"add_n,omitempty"`

	CampaignID   string `json:"campaign_id"`
	InstrumentID string `json:"instrument_id"`
	// UnitIndex is which Unit this is: 2 through the Campaign's configured
	// maximum.
	UnitIndex int `json:"unit_index"`
	// FillID is the Add fill's producer-assigned id, recorded so this Unit
	// can be reconciled against the execution record and a re-delivered fill
	// recognised as a duplicate rather than a further Unit.
	FillID    string  `json:"fill_id"`
	FillPrice float64 `json:"fill_price"`
	// Quantity is what actually executed for this Unit — at most the Add
	// proposal's quantity, which is the Campaign's frozen UnitQuantity in
	// the Baseline and is sized from the Add's own N under the declared
	// Variant that recomputes N at each Add (ADR 0006); a partial Add is
	// accepted for the filled quantity, mirroring the Campaign's own
	// opening fill.
	Quantity int64 `json:"quantity"`
	// CampaignN and StopMultiple are restated from the Campaign so
	// ProtectiveStop is independently re-derivable from this payload alone,
	// the same reasoning ProtectiveStopSetPayload's own restated fields
	// follow.
	CampaignN      float64 `json:"campaign_n"`
	StopMultiple   float64 `json:"stop_multiple"`
	ProtectiveStop float64 `json:"protective_stop"`
	// Units is the Campaign's total Unit count after this Add (see the
	// type's doc comment).
	Units   int       `json:"units"`
	AddedAt time.Time `json:"added_at"`
	// Rule and ADR name the rule that produced this decision
	// (docs/development.md principle 3).
	Rule string `json:"rule"`
	ADR  string `json:"adr"`
}

// Validate checks that the payload identifies the Campaign and the Add fill
// that caused it, that UnitIndex is at least 2 and equals Units, that every
// frozen number is usable, and that ProtectiveStop matches its derivation
// EXACTLY, is positive, and sits strictly below FillPrice — the same
// long-only shape CampaignOpenedPayload.ProtectiveStop enforces for Unit 1.
func (p CampaignUnitAddedPayload) Validate() error {
	var errs []error
	if !isFinite(p.AddN) || p.AddN < 0 {
		errs = append(errs, errors.New("add n must be finite and non-negative"))
	}
	if p.CampaignID == "" {
		errs = append(errs, errors.New("campaign id is required"))
	}
	if p.InstrumentID == "" {
		errs = append(errs, errors.New("instrument id is required"))
	}
	if p.UnitIndex < 2 {
		errs = append(errs, fmt.Errorf("unit index must be at least 2, got %d: unit 1 is the campaign's own opening fill, never an add", p.UnitIndex))
	}
	if p.FillID == "" {
		errs = append(errs, errors.New("fill id is required: an add must name the fill that added it"))
	}

	fillPriceFinite := isFinite(p.FillPrice)
	switch {
	case !fillPriceFinite:
		errs = append(errs, errors.New("fill price must be finite"))
	case p.FillPrice <= 0:
		errs = append(errs, errors.New("fill price must be positive"))
	}

	if p.Quantity <= 0 {
		errs = append(errs, fmt.Errorf("quantity must be a positive whole number, got %d", p.Quantity))
	}

	campaignNFinite := isFinite(p.CampaignN)
	switch {
	case !campaignNFinite:
		errs = append(errs, errors.New("campaign n must be finite"))
	case p.CampaignN <= 0:
		errs = append(errs, errors.New("campaign n must be positive"))
	}

	stopMultipleFinite := isFinite(p.StopMultiple)
	switch {
	case !stopMultipleFinite:
		errs = append(errs, errors.New("stop multiple must be finite"))
	case p.StopMultiple <= 0:
		errs = append(errs, errors.New("stop multiple must be positive"))
	}

	stopFinite := isFinite(p.ProtectiveStop)
	switch {
	case !stopFinite:
		errs = append(errs, errors.New("protective stop must be finite"))
	case p.ProtectiveStop <= 0:
		errs = append(errs, errors.New("protective stop must be positive: a long position cannot be stopped out at or below zero"))
	case fillPriceFinite && p.ProtectiveStop >= p.FillPrice:
		errs = append(errs, fmt.Errorf("protective stop %v must be below the fill price %v for a long position", p.ProtectiveStop, p.FillPrice))
	}

	if fillPriceFinite && stopMultipleFinite && campaignNFinite && stopFinite {
		if derived := p.FillPrice - sizing.Product(p.StopMultiple, p.EffectiveN()); p.ProtectiveStop != derived {
			errs = append(errs, fmt.Errorf(
				"stated protective stop %v does not match the derivation %v (fill price %v - stop multiple %v x campaign n %v)",
				p.ProtectiveStop, derived, p.FillPrice, p.StopMultiple, p.CampaignN))
		}
	}

	if p.Units != p.UnitIndex {
		errs = append(errs, fmt.Errorf("units %d does not match unit index %d: units are added strictly in order, so the count after this add must equal the index of the unit just added", p.Units, p.UnitIndex))
	}
	switch {
	case p.AddedAt.IsZero():
		errs = append(errs, errors.New("added at is required"))
	case !writableTime(p.AddedAt):
		errs = append(errs, errors.New("added at cannot be written as RFC 3339"))
	}
	if p.Rule == "" {
		errs = append(errs, errors.New("rule is required"))
	}
	if p.ADR == "" {
		errs = append(errs, errors.New("adr is required"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid campaign unit added payload: %w", err)
	}
	return nil
}

// EffectiveN returns the N driving this decision (ADR 0006). CampaignN
// stays the opening reference; AddN explicitly selects the Variant operand.
func (p CampaignUnitAddedPayload) EffectiveN() float64 {
	if p.AddN != 0 {
		return p.AddN
	}
	return p.CampaignN
}
