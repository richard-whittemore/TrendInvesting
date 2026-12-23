package event

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ConfigurationEventType identifies the configuration payload for the
// Envelope's Type field.
const ConfigurationEventType = "strategy.configuration"

// ConfigurationSchemaVersion is the current schema version of
// ConfigurationPayload, for the Envelope's SchemaVersion field.
//
// A schema change is explicit in this project (docs/development.md), never a
// silent field addition.
//
//   - Version 2 added TierBDistanceInN.
//   - Version 3 added DollarsPerPoint and RiskAtStopFraction, both of which
//     must be rejected rather than silently defaulted: an older record
//     decodes both as the float64 zero, and a zero DollarsPerPoint divides
//     by zero in sizing while a zero RiskAtStopFraction would make a
//     fixed-risk-at-stop run size every Unit from a risk budget of nothing.
//   - Version 4 added Commission (ADR 0013's Interactive-Brokers-style
//     per-share model, the second half of the cost model whose first half —
//     SlippageN — this payload has carried since version 1). An older
//     record decodes the whole block as zeros, and a
//     MaximumFractionOfTradeValue of zero is not a legitimate cap: it would
//     charge nothing on every order however large the per-share rate, the
//     commission-side twin of the zero-slippage run ADR 0013 declares
//     invalid by construction. So an older record is rejected outright
//     rather than silently run free of costs (ADR 0015's rule).
//   - Version 5 added MaxUnitsPerIndustry, MaxUnitsPerSector and
//     MaxUnitsTotalLong (ADR 0008 names four caps; MaxUnits alone, carried
//     since version 1, models only the per-instrument level). An
//     older record decodes all three as zero, which Validate rejects the
//     same way it already rejects a zero MaxUnits: a zero cap is not a
//     legitimate limit, it is the absence of one, and sizing against it
//     would either decline every proposal or (read as "no limit") trade
//     with no cap at all — so an older record is rejected outright rather
//     than silently adopting either reading.
//   - Version 6 added BuyOrderType and GapBufferN (ADR 0005 and ADR 0020, as
//     amended 2026-09-24): every entry and Add rests as a stop-limit capped
//     at level + GapBufferN x N, or, in the declared Variant "uncapped", as a
//     stop-market order. An older record decodes BuyOrderType as the empty
//     string, which is not a recognised order type, so it is rejected
//     outright rather than silently read as either.
//   - Version 7 added UniverseMinPrice, UniverseMinDollarVolume and
//     UniverseMinHistoryBars (ADR 0009): the Baseline universe's three
//     numeric thresholds. Unlike every addition above, an older record's
//     zero for all three is accepted, not rejected: ADR 0009's own amendment
//     of 2026-09-25 (the owner's decision) makes all-zero the OFF state of
//     the universe gate, deliberately including a record that predates this
//     field and so decodes it as zero — the Baseline configuration until a
//     provider-backed universe port exists, and what every existing fixture,
//     golden journal and decision-corpus scenario runs under. The three
//     fields switch together: all positive turns the gate on, and a partial
//     configuration (some zero, some positive) is rejected outright, never
//     silently read as "no floor" for the zero ones alone.
//   - Version 8 adds the explicit recompute-N-at-Add Variant (ADR 0006).
const ConfigurationSchemaVersion uint32 = 8

// OrderType is the order an entry or Add rests as (ADR 0005, as amended
// 2026-09-24). It is carried by the configuration (BuyOrderType), so a consumer
// placing the order never infers it. Turtle's trade and Add proposals, retired
// (ADR 0029, point 4), restated it.
type OrderType string

// The two declared buy order types. Stop-limit is the Baseline: a buy stop
// at the proposal's level whose limit is its price cap (CONTEXT.md: "Price
// cap"). Stop-market is the declared Variant "uncapped": Faith's own entry
// [T p.18], which fills a gap at any open.
const (
	OrderTypeStopLimit  OrderType = "stop-limit"
	OrderTypeStopMarket OrderType = "stop-market"
)

// SizingMode selects which quantity position size is keyed to (ADR 0003).
type SizingMode string

// The two declared Sizing Modes. Volatility-normalised is the Baseline;
// fixed-risk-at-stop is the Sublime Variant. They are only equivalent at one
// particular Stop Multiple, so switching between them is a declared
// experiment, never an implicit side effect.
const (
	SizingModeVolatilityNormalised SizingMode = "volatility-normalised"
	SizingModeFixedRiskAtStop      SizingMode = "fixed-risk-at-stop"
)

// CommissionConfig carries ADR 0013's commission model: the
// Interactive-Brokers-style per-share schedule the Baseline charges on every
// fill.
//
// Three parameters, not one number, because that is the shape of the
// published schedule the Baseline adopts: a rate per share, a floor per
// order, and a ceiling expressed as a fraction of the order's own trade
// value. The floor is what makes a small order expensive in percentage terms
// (the reason Faith's own "small accounts lose diversification" warning has a
// cost-side twin), and the ceiling is what stops the floor from swallowing a
// tiny order whole.
//
// They are configuration, not constants, for the same reason every other
// number in this payload is: a Variant that runs a different broker's
// schedule is a declared experiment (ADR 0012), never an edit to the code.
// The Baseline's own values are declared by whoever owns the Baseline
// configuration. sizing.Commission is where the ordering of floor and
// ceiling is decided and tested; the retired Turtle reducer and fill
// simulator applied it (both kept at the turtle-final tag, ADR 0029).
type CommissionConfig struct {
	// PerShare is the rate charged per share or contract executed. May be
	// zero: a commission-free venue is a legitimate Variant, and unlike
	// slippage (ADR 0013: never zero) nothing in the methodology requires a
	// commission to exist.
	PerShare float64 `json:"per_share"`
	// MinimumPerOrder is the floor charged on any order that executes. May
	// be zero, for the same reason PerShare may.
	MinimumPerOrder float64 `json:"minimum_per_order"`
	// MaximumFractionOfTradeValue caps the charge at a fraction of the
	// order's own trade value (quantity x price x DollarsPerPoint). It must
	// be positive and at most 1: a cap of zero would charge nothing at all
	// however large the per-share rate — which is also exactly what a
	// record written before this block existed decodes to, so this is the
	// field that makes an older configuration fail closed (see
	// ConfigurationSchemaVersion).
	MaximumFractionOfTradeValue float64 `json:"maximum_fraction_of_trade_value"`
}

// NotionalAccountConfig carries the Notional Account settings (ADR 0007): a
// configured starting equity, re-based to actual equity every year on the
// configured month and day.
type NotionalAccountConfig struct {
	StartingEquity float64 `json:"starting_equity"`
	RebasingMonth  int     `json:"rebasing_month"`
	RebasingDay    int     `json:"rebasing_day"`
}

// ConfigurationPayload carries every Baseline parameter named in ADRs 0002,
// 0003, 0005, 0007, 0008, and 0013: the strategy identifier, Sizing Mode, Unit
// Volatility Fraction, Stop Multiple, Entry and Exit Channel lengths, the four
// Unit caps, slippage in N, the Notional Account settings, and the order an
// entry or Add rests as with its gap buffer.
//
// The numeric policy for these fields (float64 precision, rounding,
// eventual fixed-point representation) is deliberately unresolved here; that
// is ADR territory, out of scope for this contract. ConfigurationHash (ADR
// 0016) derives from exactly this payload plus its schema version — see
// ConfigurationHash.
type ConfigurationPayload struct {
	// RecomputeNAtAdd selects ADR 0006's declared Variant. False preserves
	// frozen Baseline N and Unit size. Only N changes in the sizing formula;
	// the opening proposal's Notional Account remains the sizing numerator.
	RecomputeNAtAdd bool `json:"recompute_n_at_add"`

	// StrategyID is the declared identifier for this configuration. It must
	// match [A-Za-z0-9._-]{1,64} to be safely usable as a run registry
	// directory name (ADR 0012).
	StrategyID             string     `json:"strategy_id"`
	SizingMode             SizingMode `json:"sizing_mode"`
	UnitVolatilityFraction float64    `json:"unit_volatility_fraction"`
	StopMultiple           float64    `json:"stop_multiple"`
	EntryChannelLength     int        `json:"entry_channel_length"`
	ExitChannelLength      int        `json:"exit_channel_length"`
	// MaxUnits is ADR 0008's per-instrument Unit cap (4 in the Baseline):
	// at most this many Units may be held in one instrument at once. It is
	// the one level of ADR 0008's four this payload has carried since
	// version 1; MaxUnitsPerIndustry, MaxUnitsPerSector and
	// MaxUnitsTotalLong below carry the other three.
	MaxUnits int `json:"max_units"`
	// MaxUnitsPerIndustry and MaxUnitsPerSector are ADR 0008's
	// closely-correlated and loosely-correlated group caps (6 and 10 in the
	// Baseline): at most this many Units may be held across every open
	// Campaign sharing one industry, or one sector, at once. Every
	// instrument without a point-in-time industry/sector label shares
	// CONTEXT.md's single "Unclassified Group" instead of either grouping,
	// and ADR 0008 caps that shared group at the loosely-correlated level —
	// so MaxUnitsPerSector's own value, not a separate configured number,
	// is what bounds it (internal/strategy's classificationOf is the seam
	// that resolves a point-in-time label; until a classification input
	// exists to populate it, every instrument is Unclassified).
	MaxUnitsPerIndustry int `json:"max_units_per_industry"`
	MaxUnitsPerSector   int `json:"max_units_per_sector"`
	// MaxUnitsTotalLong is ADR 0008's total-long cap (12 in the Baseline):
	// at most this many Units may be held long across the whole account at
	// once, summed over every open Campaign regardless of instrument,
	// industry or sector.
	MaxUnitsTotalLong int     `json:"max_units_total_long"`
	SlippageN         float64 `json:"slippage_n"`
	// TierBDistanceInN is how close (in N) a Setup's high may sit below the
	// Entry Channel and still be reported as Tier B (CONTEXT.md: "Tier").
	// Unlike the channel lengths above, this is not a Faith number: System
	// 2's own printed rules have no concept of an "approaching" state. It is
	// a Baseline-declared adaptation (ADR 0012's provenance taxonomy) that
	// whoever owns the Baseline configuration must choose deliberately, not
	// a value transcribed from a source.
	TierBDistanceInN float64 `json:"tier_b_distance_in_n"`
	// DollarsPerPoint is the instrument's contract multiplier: what one
	// point of price movement is worth per share or contract. For US
	// equities it is exactly 1 — one point of price is one dollar per share
	// — and for Faith's Heating Oil example it is 42,000 (The Turtle Rules
	// p.15). It is a parameter rather than a constant so that example
	// reproduces exactly rather than being approximated.
	//
	// It lives on the strategy configuration for slice 1, which trades a
	// single equity symbol where the multiplier is 1 for every instrument.
	// That is a deliberate simplification, not a claim about the domain:
	// the contract multiplier is genuinely a property of the instrument, not
	// of the strategy, and a universe that ever contains a futures contract
	// (or an instrument quoted in a different unit) will need it to arrive
	// as per-instrument reference data instead.
	DollarsPerPoint float64 `json:"dollars_per_point"`
	// RiskAtStopFraction is the fraction of the Notional Account one Unit
	// loses at its Protective Stop — and it is a configurable input in
	// exactly one Sizing Mode.
	//
	// Under SizingModeFixedRiskAtStop it is the sizing input [M p.56] and
	// must be present and positive. Under SizingModeVolatilityNormalised it
	// must be **zero**: ADR 0003's central decision is that Risk at Stop
	// there is derived (Unit Volatility Fraction x Stop Multiple), never
	// configured, and Validate rejects a configuration that states it rather
	// than quietly ignoring the stated value. Quietly ignoring it is how a
	// run comes to believe it risks a figure that nothing in the arithmetic
	// honours — the exact confusion ADR 0003 was written to prevent.
	RiskAtStopFraction float64               `json:"risk_at_stop_fraction"`
	NotionalAccount    NotionalAccountConfig `json:"notional_account"`
	// Commission is ADR 0013's commission model, the cost-model companion to
	// SlippageN above.
	Commission CommissionConfig `json:"commission"`
	// BuyOrderType is the order every entry and Add rests as (ADR 0005, as
	// amended 2026-09-24): OrderTypeStopLimit in the Baseline, capped at
	// level + GapBufferN x N, or OrderTypeStopMarket in the declared Variant
	// "uncapped", with no cap.
	BuyOrderType OrderType `json:"buy_order_type"`
	// GapBufferN is k, the price cap's distance above the level in N (ADR
	// 0005, as amended 2026-09-24): 1 in the Baseline, a Baseline-declared
	// adaptation (ADR 0012), and testable at other values as a Variant.
	// Under OrderTypeStopLimit it must be finite and at least zero; zero
	// caps the order at its own level. Under OrderTypeStopMarket it must be
	// zero, since there is no cap for it to set: stating one would be a
	// figure nothing in the arithmetic honours, the confusion
	// RiskAtStopFraction's own rule exists to prevent.
	GapBufferN float64 `json:"gap_buffer_n"`
	// UniverseMinPrice, UniverseMinDollarVolume and UniverseMinHistoryBars
	// are ADR 0009's Baseline universe thresholds, which Turtle's universe
	// test, retired (ADR 0029, point 4), read alongside its classification
	// criterion: at least $5 raw close (ADR 0004, as amended), at least
	// $5,000,000 20-day median dollar volume (the raw view, the same
	// definition ADR 0010's ranking tie-break reads), and at least 250
	// completed bars of history, in the Baseline.
	//
	// The three switch together (ADR 0009's amendment of 2026-09-25, the
	// owner's decision): all positive turns the universe gate ON — every
	// instrument must then be classified and evaluated eligible before a new
	// Campaign can open in it — and all zero turns it OFF, gating nothing.
	// Validate rejects a partial configuration (some zero, some positive)
	// outright, so the gate can never bind on one criterion while silently
	// carrying no floor at all on another.
	UniverseMinPrice        float64 `json:"universe_min_price"`
	UniverseMinDollarVolume float64 `json:"universe_min_dollar_volume"`
	UniverseMinHistoryBars  int     `json:"universe_min_history_bars"`
}

// Validate checks that every Baseline parameter is present and in range. A
// zero slippage value is rejected (ADR 0013: "A backtest run with zero
// slippage is invalid by construction"), the Sizing Mode must be one of the
// two declared values, channel lengths and all four Unit caps must be positive
// integers, and every float64 parameter must be finite (isFinite, defined
// alongside PriceView in bar.go): NaN and +/-Inf are rejected explicitly,
// before the range check that follows, rather than silently passing an
// ordered comparison that is always false against NaN.
//
// RiskAtStopFraction is the one field whose validity depends on another: it
// must be absent (zero) under volatility-normalised sizing and present and
// positive under fixed-risk-at-stop. See the field's own comment for why the
// first half is a rejection rather than an ignore.
func (c ConfigurationPayload) Validate() error {
	var errs []error
	switch {
	case c.StrategyID == "":
		errs = append(errs, errors.New("strategy id is required"))
	case strings.ContainsAny(c.StrategyID, StrategyVersionDelimiters):
		// ADR 0016 composes "<strategy-id>/<rules-version>+<build>". An id
		// carrying either delimiter produces a strategy version that
		// decomposes to a different id and rules version than it was built
		// from, so replay would refuse the journal for a rules-version
		// mismatch that never happened — blaming the journal for a change in
		// the engine. Rejecting the id here is what keeps that unreachable.
		errs = append(errs, fmt.Errorf("strategy id %q must not contain any of %q, which separate the parts of a strategy version", c.StrategyID, StrategyVersionDelimiters))
	case isPathAlias(c.StrategyID):
		// "." and ".." match validIdentifierPattern but are the two directory
		// names filepath.Join resolves specially: ".." escapes the root, "."
		// aliases it. Stated as an equality test rather than by contorting the
		// regex: the rule is "not exactly these two", not "no leading dot".
		errs = append(errs, fmt.Errorf("strategy id %q is a path-traversal alias and cannot be used safely in a directory path", c.StrategyID))
	case !validIdentifierPattern.MatchString(c.StrategyID):
		errs = append(errs, fmt.Errorf("strategy id %q is not a valid identifier (must match %s)", c.StrategyID, validIdentifierPattern))
	}
	switch c.SizingMode {
	case SizingModeVolatilityNormalised, SizingModeFixedRiskAtStop:
		// recognised
	default:
		errs = append(errs, fmt.Errorf("sizing mode %q is not a recognised sizing mode", c.SizingMode))
	}
	switch {
	case !isFinite(c.UnitVolatilityFraction):
		errs = append(errs, errors.New("unit volatility fraction must be finite"))
	case c.UnitVolatilityFraction <= 0 || c.UnitVolatilityFraction > 1:
		errs = append(errs, errors.New("unit volatility fraction must be greater than zero and at most one"))
	}
	switch {
	case !isFinite(c.StopMultiple):
		errs = append(errs, errors.New("stop multiple must be finite"))
	case c.StopMultiple <= 0:
		errs = append(errs, errors.New("stop multiple must be positive"))
	}
	if c.EntryChannelLength <= 0 {
		errs = append(errs, errors.New("entry channel length must be a positive integer"))
	}
	if c.ExitChannelLength <= 0 {
		errs = append(errs, errors.New("exit channel length must be a positive integer"))
	}
	if c.MaxUnits <= 0 {
		errs = append(errs, errors.New("maximum units must be a positive integer"))
	}
	if c.MaxUnitsPerIndustry <= 0 {
		errs = append(errs, errors.New("maximum units per industry must be a positive integer"))
	}
	if c.MaxUnitsPerSector <= 0 {
		errs = append(errs, errors.New("maximum units per sector must be a positive integer"))
	}
	if c.MaxUnitsTotalLong <= 0 {
		errs = append(errs, errors.New("maximum units total long must be a positive integer"))
	}
	switch {
	case !isFinite(c.SlippageN):
		errs = append(errs, errors.New("slippage must be finite"))
	case c.SlippageN <= 0:
		errs = append(errs, errors.New("slippage must be positive; zero slippage is invalid by construction (ADR 0013)"))
	}
	switch {
	case !isFinite(c.TierBDistanceInN):
		errs = append(errs, errors.New("tier b distance in n must be finite"))
	case c.TierBDistanceInN < 0:
		errs = append(errs, errors.New("tier b distance in n must not be negative"))
	}
	switch {
	case !isFinite(c.DollarsPerPoint):
		errs = append(errs, errors.New("dollars per point must be finite"))
	case c.DollarsPerPoint <= 0:
		errs = append(errs, errors.New("dollars per point must be positive; it is 1 for shares and the contract multiplier for a futures contract"))
	}
	// Risk at Stop is configurable in exactly one Sizing Mode. The
	// volatility-normalised branch is the named negative case, and it
	// rejects any non-zero value including the one the derivation would
	// itself produce: the rule is that the field is absent in this mode, not
	// that it must agree. Comparing against zero rather than range-checking
	// also catches NaN, which is a configured value, not an absent one.
	switch c.SizingMode {
	case SizingModeVolatilityNormalised:
		if c.RiskAtStopFraction != 0 {
			errs = append(errs, fmt.Errorf(
				"risk at stop must not be configured under volatility-normalised sizing (ADR 0003: it is derived as unit volatility fraction x stop multiple), got %v", c.RiskAtStopFraction))
		}
	case SizingModeFixedRiskAtStop:
		switch {
		case !isFinite(c.RiskAtStopFraction):
			errs = append(errs, errors.New("risk at stop fraction must be finite"))
		case c.RiskAtStopFraction <= 0 || c.RiskAtStopFraction > 1:
			errs = append(errs, errors.New("risk at stop fraction must be greater than zero and at most one under fixed-risk-at-stop sizing, where it is the sizing input"))
		}
	}
	switch {
	case !isFinite(c.NotionalAccount.StartingEquity):
		errs = append(errs, errors.New("notional account starting equity must be finite"))
	case c.NotionalAccount.StartingEquity <= 0:
		errs = append(errs, errors.New("notional account starting equity must be positive"))
	}
	if !validRebasingDate(c.NotionalAccount.RebasingMonth, c.NotionalAccount.RebasingDay) {
		errs = append(errs, errors.New("notional account rebasing date must be a valid month and day"))
	}
	// The commission model. The rate and the floor may legitimately be
	// zero (a commission-free venue is a declared Variant); the cap may not,
	// both because a zero cap charges nothing at all and because it is what
	// an older record decodes to — see CommissionConfig's own field comments.
	switch {
	case !isFinite(c.Commission.PerShare):
		errs = append(errs, errors.New("commission per share must be finite"))
	case c.Commission.PerShare < 0:
		errs = append(errs, errors.New("commission per share must not be negative"))
	}
	switch {
	case !isFinite(c.Commission.MinimumPerOrder):
		errs = append(errs, errors.New("commission minimum per order must be finite"))
	case c.Commission.MinimumPerOrder < 0:
		errs = append(errs, errors.New("commission minimum per order must not be negative"))
	}
	switch {
	case !isFinite(c.Commission.MaximumFractionOfTradeValue):
		errs = append(errs, errors.New("commission maximum fraction of trade value must be finite"))
	case c.Commission.MaximumFractionOfTradeValue <= 0 || c.Commission.MaximumFractionOfTradeValue > 1:
		errs = append(errs, errors.New("commission maximum fraction of trade value must be greater than zero and at most one; a zero cap would charge nothing on every order, and is what a configuration recorded before the commission model existed decodes to"))
	}
	errs = append(errs, validateGapBuffer(c.BuyOrderType, c.GapBufferN)...)
	// ADR 0009's three universe thresholds, as amended 2026-09-25: each is
	// finite and not negative, and the three switch together — all zero (the
	// gate off) or all positive (the gate on), never a partial mix that
	// would bind on one criterion while silently carrying no floor on
	// another. The pairing check below only runs once every field has
	// individually passed the range checks, so a NaN or a negative value is
	// reported as exactly that, never masked by the pairing message.
	priceFinite := isFinite(c.UniverseMinPrice)
	switch {
	case !priceFinite:
		errs = append(errs, errors.New("universe min price must be finite"))
	case c.UniverseMinPrice < 0:
		errs = append(errs, errors.New("universe min price must not be negative"))
	}
	dollarVolumeFinite := isFinite(c.UniverseMinDollarVolume)
	switch {
	case !dollarVolumeFinite:
		errs = append(errs, errors.New("universe min dollar volume must be finite"))
	case c.UniverseMinDollarVolume < 0:
		errs = append(errs, errors.New("universe min dollar volume must not be negative"))
	}
	if c.UniverseMinHistoryBars < 0 {
		errs = append(errs, errors.New("universe min history bars must not be negative"))
	}
	if priceFinite && c.UniverseMinPrice >= 0 && dollarVolumeFinite && c.UniverseMinDollarVolume >= 0 && c.UniverseMinHistoryBars >= 0 {
		on := c.UniverseMinPrice > 0 && c.UniverseMinDollarVolume > 0 && c.UniverseMinHistoryBars > 0
		off := c.UniverseMinPrice == 0 && c.UniverseMinDollarVolume == 0 && c.UniverseMinHistoryBars == 0
		if !on && !off {
			errs = append(errs, fmt.Errorf(
				"universe thresholds must be either all zero (the universe gate is off) or all positive (the gate is on), got price %v, dollar volume %v, history bars %d: a partial configuration would silently carry no floor on whichever criterion is left at zero",
				c.UniverseMinPrice, c.UniverseMinDollarVolume, c.UniverseMinHistoryBars))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid configuration payload: %w", err)
	}
	return nil
}

// validateGapBuffer checks an order type and its gap buffer together, for a
// configuration: a stop-limit's buffer is finite and at least zero, and a
// stop-market order carries none (ADR 0005, as amended 2026-09-24).
func validateGapBuffer(orderType OrderType, gapBufferN float64) []error {
	switch orderType {
	case OrderTypeStopLimit:
		switch {
		case !isFinite(gapBufferN):
			return []error{errors.New("gap buffer in n must be finite")}
		case gapBufferN < 0:
			return []error{errors.New("gap buffer in n must not be negative: a price cap below the level could never fill")}
		}
	case OrderTypeStopMarket:
		if gapBufferN != 0 {
			return []error{fmt.Errorf("gap buffer in n must be zero for a %s order, which has no price cap (ADR 0005), got %v", OrderTypeStopMarket, gapBufferN)}
		}
	default:
		return []error{fmt.Errorf("buy order type %q is not a recognised order type", orderType)}
	}
	return nil
}

// validRebasingDate reports whether month/day form a date that recurs
// identically every year. 2027 is used as the reference year specifically
// because it is not a leap year: a 29 February re-basing date would not
// recur every year, so it must be rejected rather than silently rolled over
// to 1 March by time.Date.
func validRebasingDate(month, day int) bool {
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return false
	}
	t := time.Date(2027, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	return int(t.Month()) == month && t.Day() == day
}
