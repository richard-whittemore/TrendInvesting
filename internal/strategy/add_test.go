package strategy_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/sizing"
)

// This file holds the Add Ladder tests. Every fixture below builds on
// the Campaign-opening, stop-fill and Exit-Channel's breakoutBars/openingFill fixtures (campaign_test.go), which
// open a 133-share AAPL Campaign at day(56) with campaignN ==
// breakoutFixtureN(t, cfg) and campaignFillPrice == 201.25 — and on the Exit-Channel's
// addOpportunityBar-shaped bars (see below), whose Low stays comfortably
// above the warmed-up Exit Channel's 100 so an Add opportunity is never
// accidentally shadowed by an exit breach unless a test deliberately wants
// one (TestExitTakesPrecedenceOverAddOnSameBar).
//
// The Turtle Rules p.19: "add 1 Unit every 1/2N measured from the actual
// fill of the previous Unit ... up to the maximum; slippage on the first
// fill pushes later adds out accordingly; all four could be added in one
// day." Every rung below is computed via sizing.NextAddLevel/AddLadder
// rather than hand-typed, so a fixture can never silently drift from the
// production arithmetic it is meant to exercise (ADR 0006).

// addOpportunityBar builds a bar for AAPL (or any instrument) after its
// Campaign has opened, with an explicit High and a Low fixed comfortably
// above the fixture's warmed-up Exit Channel level (100, see
// exit_test.go's header) so an Add rung can be reached without also
// breaching the Exit Channel.
func addOpportunityBar(instrumentID string, periodEnd time.Time, high float64) event.CompletedBarPayload {
	return completedBar(instrumentID, periodEnd, high, 150, 150)
}

// addProposalID mirrors exitProposalID for the Add Ladder's Add proposal — but, unlike
// an entry or exit proposal, an Add proposal's decisionID also varies by
// UnitIndex, since more than one Add proposal can belong to the same bar
// (the same-bar chain, TestFourUnitsAddedWithinOneBarViaTheSameBarChain).
func addProposalID(instrumentID string, periodEnd time.Time, unitIndex int) string {
	return testDecisionID(fmt.Sprintf("add-proposal-unit-%d", unitIndex), instrumentID, periodEnd)
}

// addFill builds an add-kind fill for instrumentID, executing the Add
// proposal raised at periodEnd for unitIndex.
func addFill(instrumentID, campaignID string, unitIndex int, periodEnd time.Time, fillID string, price float64, quantity int64, filledAt time.Time) event.FillPayload {
	return event.FillPayload{
		InstrumentID: instrumentID,
		Kind:         event.FillKindAdd,
		CampaignID:   campaignID,
		ProposalID:   addProposalID(instrumentID, periodEnd, unitIndex),
		FillID:       fillID,
		Direction:    event.DirectionLong,
		Quantity:     quantity,
		Price:        price,
		FilledAt:     filledAt,
	}
}

func decodeAddProposal(t *testing.T, envelope event.Envelope) event.AddProposalPayload {
	t.Helper()
	if envelope.Type != event.AddProposalEventType {
		t.Fatalf("envelope.Type = %q, want %q", envelope.Type, event.AddProposalEventType)
	}
	var payload event.AddProposalPayload
	if err := json.Unmarshal(envelope.Payload, &payload); err != nil {
		t.Fatalf("json.Unmarshal(payload) error = %v", err)
	}
	return payload
}

func decodeCampaignUnitAdded(t *testing.T, envelope event.Envelope) event.CampaignUnitAddedPayload {
	t.Helper()
	if envelope.Type != event.CampaignUnitAddedEventType {
		t.Fatalf("envelope.Type = %q, want %q", envelope.Type, event.CampaignUnitAddedEventType)
	}
	var payload event.CampaignUnitAddedPayload
	if err := json.Unmarshal(envelope.Payload, &payload); err != nil {
		t.Fatalf("json.Unmarshal(payload) error = %v", err)
	}
	return payload
}

// --- One rung per bar, measured from the actual fill, up to four Units,
// --- then never a fifth -----------------------------------------------

// TestAddLadderOneRungPerBarUpToFourUnitsThenNoFifth is the Add Ladder's primary
// event-seam test: a rising fixture whose highs reach one rung per bar
// produces exactly one Add proposal per bar, each measured from the
// PREVIOUS Unit's ACTUAL fill (each fill deliberately slipped above its own
// rung, so a rung measured from the intended level rather than the fill
// would be visibly wrong), four Units total, and then no fifth even as
// price keeps rising far beyond every remaining rung.
func TestAddLadderOneRungPerBarUpToFourUnitsThenNoFifth(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)

	// Every rung computed from the PREVIOUS fill, each fill slipped a
	// little above its own rung (never exactly on it) so a wrongly
	// "intended-level" rung would read differently at the NEXT step.
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel(rung 2) error = %v", err)
	}
	fill2Price := rung2 + 0.06
	rung3, err := sizing.NextAddLevel(fill2Price, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel(rung 3) error = %v", err)
	}
	fill3Price := rung3 + 0.05
	rung4, err := sizing.NextAddLevel(fill3Price, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel(rung 4) error = %v", err)
	}
	fill4Price := rung4 + 0.04

	bar57 := addOpportunityBar("AAPL", day(57), rung2+5) // clears rung2, not rung3
	fill2 := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", fill2Price, 133, day(57))
	bar58 := addOpportunityBar("AAPL", day(58), rung3+5) // clears rung3, not rung4
	fill3 := addFill("AAPL", campaignID, 3, day(58), "sim-fill-add-3", fill3Price, 133, day(58))
	bar59 := addOpportunityBar("AAPL", day(59), rung4+5) // clears rung4
	fill4 := addFill("AAPL", campaignID, 4, day(59), "sim-fill-add-4", fill4Price, 133, day(59))
	// Price keeps rising a great deal further, well past any conceivable
	// fifth rung: the ticket's "no fifth Unit is ever proposed" criterion.
	bar60 := addOpportunityBar("AAPL", day(60), fill4Price+10_000)

	emitted := newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bar57).
		fill(fill2).
		bar(bar58).
		fill(fill3).
		bar(bar59).
		fill(fill4).
		bar(bar60).
		mustRun()

	proposals := envelopesOfType(emitted, event.AddProposalEventType)
	if len(proposals) != 3 {
		t.Fatalf("got %d add proposal(s), want exactly 3 (units 2, 3 and 4 — never a fifth)", len(proposals))
	}
	added := envelopesOfType(emitted, event.CampaignUnitAddedEventType)
	if len(added) != 3 {
		t.Fatalf("got %d unit-added event(s), want exactly 3", len(added))
	}
	// the Stop Ladder: one Protective-Stop-set for the opening fill (unit
	// 1's own initial), one INITIAL set per Add (units 2, 3, 4 = 3 more),
	// and one RAISE per earlier unit on each Add — 1 raise on the second
	// unit's add, 2 on the third's, 3 on the fourth's = 6 more. Total
	// 1 + 3 + 6 = 10.
	if got := len(envelopesOfType(emitted, event.ProtectiveStopSetEventType)); got != 10 {
		t.Errorf("got %d protective-stop-set event(s), want exactly 10 (1 initial + 3 initial adds + 6 stop-ladder raises)", got)
	}

	wantRungs := []float64{rung2, rung3, rung4}
	wantPreviousFills := []float64{campaignFillPrice, fill2Price, fill3Price}
	wantPeriodEnds := []time.Time{day(57), day(58), day(59)}
	wantFillPrices := []float64{fill2Price, fill3Price, fill4Price}

	for i := 0; i < 3; i++ {
		unitIndex := i + 2
		proposal := decodeAddProposal(t, proposals[i])
		if proposal.CampaignID != campaignID {
			t.Errorf("proposal[%d].CampaignID = %q, want %q", i, proposal.CampaignID, campaignID)
		}
		if proposal.UnitIndex != unitIndex {
			t.Errorf("proposal[%d].UnitIndex = %d, want %d", i, proposal.UnitIndex, unitIndex)
		}
		if !proposal.PeriodEnd.Equal(wantPeriodEnds[i]) {
			t.Errorf("proposal[%d].PeriodEnd = %v, want %v", i, proposal.PeriodEnd, wantPeriodEnds[i])
		}
		if proposal.PreviousUnitFill != wantPreviousFills[i] {
			t.Errorf("proposal[%d].PreviousUnitFill = %v, want %v (the ACTUAL previous fill, not the intended rung)", i, proposal.PreviousUnitFill, wantPreviousFills[i])
		}
		if proposal.Level != wantRungs[i] {
			t.Errorf("proposal[%d].Level = %v, want %v", i, proposal.Level, wantRungs[i])
		}
		if proposal.Quantity != 133 {
			t.Errorf("proposal[%d].Quantity = %d, want the campaign's frozen unit quantity 133", i, proposal.Quantity)
		}
		if proposal.Rule != event.RuleAddLadderHalfN {
			t.Errorf("proposal[%d].Rule = %q, want %q", i, proposal.Rule, event.RuleAddLadderHalfN)
		}
		if proposal.ADR != "0006" {
			t.Errorf("proposal[%d].ADR = %q, want %q (ADR 0006, the frozen ladder)", i, proposal.ADR, "0006")
		}
		if err := proposal.Validate(); err != nil {
			t.Errorf("proposal[%d] fails its own Validate(): %v", i, err)
		}
		wantProposalID := addProposalID("AAPL", wantPeriodEnds[i], unitIndex)
		if proposals[i].ID != wantProposalID {
			t.Errorf("proposal[%d] envelope ID = %q, want %q", i, proposals[i].ID, wantProposalID)
		}

		unit := decodeCampaignUnitAdded(t, added[i])
		if unit.UnitIndex != unitIndex {
			t.Errorf("added[%d].UnitIndex = %d, want %d", i, unit.UnitIndex, unitIndex)
		}
		if unit.FillPrice != wantFillPrices[i] {
			t.Errorf("added[%d].FillPrice = %v, want %v", i, unit.FillPrice, wantFillPrices[i])
		}
		if unit.Units != unitIndex {
			t.Errorf("added[%d].Units = %d, want %d (the count after this add)", i, unit.Units, unitIndex)
		}
		wantStop := wantFillPrices[i] - float64(cfg.StopMultiple*campaignN)
		if unit.ProtectiveStop != wantStop {
			t.Errorf("added[%d].ProtectiveStop = %v, want %v", i, unit.ProtectiveStop, wantStop)
		}
		if err := unit.Validate(); err != nil {
			t.Errorf("added[%d] fails its own Validate(): %v", i, err)
		}
	}

	// The headline negative embedded in the positive fixture: proposal[1]
	// (unit 3) must NOT equal what an "intended level" implementation would
	// have produced — rung2 + 0.5N, ignoring the 0.06 slip on unit 2's own
	// fill.
	wrongRung3 := rung2 + float64(0.5*campaignN)
	if proposal := decodeAddProposal(t, proposals[1]); proposal.Level == wrongRung3 {
		t.Errorf("proposal[1].Level = %v equals the INTENDED-level rung %v; it must be measured from the actual (slipped) fill instead", proposal.Level, wrongRung3)
	}

	// Bar 60: price clears every remaining rung by a huge margin, yet the
	// campaign already holds its configured maximum of 4 Units, so nothing
	// further is proposed.
	if got := len(envelopesOfType(emitted, event.AddProposalEventType)); got != 3 {
		t.Errorf("got %d add proposal(s) after bar 60, want still exactly 3: a fifth unit is never proposed", got)
	}
}

// --- The entry fill can start the same-bar Add chain ---------------------
//
// TestAddWithinTheBreakoutBarItself rejects skipping Unit 2 when the bar
// that opens the Campaign also covers its rung. An entry at the Entry
// Channel high need not fill at the breakout bar's own high: assuming it
// does would put the next rung (fill + 1/2N) above that bar and hide this
// opportunity. openCampaign must propose the Add from the entry fill;
// TestFourUnitsAddedWithinOneBarViaTheSameBarChain separately exercises
// continuing the chain from an Add fill (ADR 0005's resting-order model;
// The Turtle Rules p.19–20: "all four could be added in one day").

// breakoutBarsWithBar56High is breakoutBars, with the breakout bar's own high
// (day 56) replaced by high instead of breakoutFixtureHighs' fixed 200. Bars
// 1-55 (warm-up, and so the Entry Channel and N) are unchanged.
// breakoutBarsWithBar56High is breakoutBars with the breakout bar's own high
// replaced, for testing what that bar's own range covers on the Add Ladder —
// the history preamble is inserted the identical way breakoutBars' own doc
// comment explains, so the breakout Signal still has the 64 closes it needs
// to be ranked, and stays at day(56).
func breakoutBarsWithBar56High(instrumentID string, high float64) []event.CompletedBarPayload {
	highs := breakoutFixtureHighs()
	ramp := highs[:55]
	bars := make([]event.CompletedBarPayload, 0, len(ramp)+breakoutHistoryPreamble+1)
	for i, h := range ramp {
		bars = append(bars, syntheticBar(instrumentID, day(i+1), h-100))
	}
	n := stableRampWilderValue()
	for i := 1; i <= breakoutHistoryPreamble; i++ {
		bars = append(bars, syntheticBar(instrumentID, day(55).Add(time.Duration(i)*time.Hour), n))
	}
	return append(bars, syntheticBar(instrumentID, day(56), high-100))
}

// TestAddWithinTheBreakoutBarItself is the positive case: the breakout bar's
// own high clears Unit 2's rung but not Unit 3's, so exactly one Add is
// proposed and filled from the SAME bar that opened the Campaign. It asserts
// the Unit count, each Unit's fill price measured from the previous fill,
// each Unit's own Protective Stop, and the emission order: Campaign opened
// and its own stop set (from the entry fill), THEN the Add proposal (also
// from the entry fill's own Apply call), then the Add fill's unit-added, its
// own stop, and the earlier Unit's raise.
func TestAddWithinTheBreakoutBarItself(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)

	ladder, err := sizing.AddLadder(campaignFillPrice, campaignN, cfg.MaxUnits, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("AddLadder() error = %v", err)
	}

	fill2 := addFill("AAPL", campaignID, 2, day(56), "sim-fill-add-2", ladder[1], 133, day(56))

	emitted := newStream(t, cfg).
		bars(breakoutBarsWithBar56High("AAPL", ladder[1]+1)). // clears rung 2, not rung 3
		fill(openingFill("AAPL")).
		fill(fill2).
		mustRun()

	proposals := envelopesOfType(emitted, event.AddProposalEventType)
	if len(proposals) != 1 {
		t.Fatalf("got %d add proposal(s), want exactly 1, attributed to the breakout bar %v itself", len(proposals), day(56))
	}
	proposal := decodeAddProposal(t, proposals[0])
	if !proposal.PeriodEnd.Equal(day(56)) {
		t.Errorf("proposal.PeriodEnd = %v, want %v: the breakout bar itself produced this opportunity", proposal.PeriodEnd, day(56))
	}
	if proposal.PreviousUnitFill != campaignFillPrice {
		t.Errorf("proposal.PreviousUnitFill = %v, want the entry fill %v", proposal.PreviousUnitFill, campaignFillPrice)
	}
	if proposal.Level != ladder[1] {
		t.Errorf("proposal.Level = %v, want %v", proposal.Level, ladder[1])
	}

	added := envelopesOfType(emitted, event.CampaignUnitAddedEventType)
	if len(added) != 1 {
		t.Fatalf("got %d unit-added event(s), want exactly 1", len(added))
	}
	unit2 := decodeCampaignUnitAdded(t, added[0])
	if unit2.Units != 2 {
		t.Errorf("added.Units = %d, want 2", unit2.Units)
	}
	if unit2.FillPrice != ladder[1] {
		t.Errorf("added.FillPrice = %v, want %v", unit2.FillPrice, ladder[1])
	}
	wantUnit2Stop := ladder[1] - float64(cfg.StopMultiple*campaignN)
	if unit2.ProtectiveStop != wantUnit2Stop {
		t.Errorf("added.ProtectiveStop = %v, want %v", unit2.ProtectiveStop, wantUnit2Stop)
	}

	stopSets := envelopesOfType(emitted, event.ProtectiveStopSetEventType)
	if len(stopSets) != 3 {
		t.Fatalf("got %d protective-stop-set event(s), want 3 (unit 1's initial, unit 2's initial, unit 1's raise)", len(stopSets))
	}
	initial1 := decodeProtectiveStopSet(t, stopSets[0])
	wantInitial1 := campaignFillPrice - float64(cfg.StopMultiple*campaignN)
	if initial1.Level != wantInitial1 || initial1.Reason != event.ProtectiveStopReasonInitial || initial1.UnitIndex != 1 {
		t.Errorf("stopSets[0] = %+v, want unit 1's initial stop at %v", initial1, wantInitial1)
	}
	initial2 := decodeProtectiveStopSet(t, stopSets[1])
	if initial2.Level != wantUnit2Stop || initial2.Reason != event.ProtectiveStopReasonInitial || initial2.UnitIndex != 2 {
		t.Errorf("stopSets[1] = %+v, want unit 2's initial stop at %v", initial2, wantUnit2Stop)
	}
	raised1 := decodeProtectiveStopSet(t, stopSets[2])
	wantRaised1 := wantInitial1 + float64(0.5*campaignN)
	if raised1.Level != wantRaised1 || raised1.Reason != event.ProtectiveStopReasonAddLadder || raised1.UnitIndex != 1 {
		t.Errorf("stopSets[2] = %+v, want unit 1 raised to %v", raised1, wantRaised1)
	}

	opened := onlyEnvelopeOfType(t, emitted, event.CampaignOpenedEventType)
	wantOrder := []event.Envelope{opened, stopSets[0], proposals[0], added[0], stopSets[1], stopSets[2]}
	for i := 1; i < len(wantOrder); i++ {
		if wantOrder[i-1].Sequence >= wantOrder[i].Sequence {
			t.Errorf("emission %d (Sequence %d) is not strictly before emission %d (Sequence %d): want Campaign opened, its stop set, the Add proposal, the Add fill's unit-added, its own stop, then the raise, in that order",
				i-1, wantOrder[i-1].Sequence, i, wantOrder[i].Sequence)
		}
	}
}

// TestAllFourUnitsAddedInOneDayFromTheBreakoutBarItself is Faith's own
// criterion, named for it [T p.19-20: "all four could be added in one
// day"]: a breakout bar whose high clears every remaining rung ends that
// SAME bar with four Units — the entry plus three Adds — and never proposes
// a fifth.
func TestAllFourUnitsAddedInOneDayFromTheBreakoutBarItself(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)

	ladder, err := sizing.AddLadder(campaignFillPrice, campaignN, cfg.MaxUnits, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("AddLadder() error = %v", err)
	}
	if len(ladder) != 4 {
		t.Fatalf("len(ladder) = %d, want 4", len(ladder))
	}

	fill2 := addFill("AAPL", campaignID, 2, day(56), "sim-fill-add-2", ladder[1], 133, day(56))
	fill3 := addFill("AAPL", campaignID, 3, day(56), "sim-fill-add-3", ladder[2], 133, day(56))
	fill4 := addFill("AAPL", campaignID, 4, day(56), "sim-fill-add-4", ladder[3], 133, day(56))

	emitted := newStream(t, cfg).
		bars(breakoutBarsWithBar56High("AAPL", ladder[3]+1)). // clears every rung at once
		fill(openingFill("AAPL")).
		fill(fill2).
		fill(fill3).
		fill(fill4).
		mustRun()

	proposals := envelopesOfType(emitted, event.AddProposalEventType)
	if len(proposals) != 3 {
		t.Fatalf("got %d add proposal(s), want exactly 3, ALL attributed to the breakout bar %v itself", len(proposals), day(56))
	}
	wantLevels := []float64{ladder[1], ladder[2], ladder[3]}
	for i, p := range proposals {
		proposal := decodeAddProposal(t, p)
		if !proposal.PeriodEnd.Equal(day(56)) {
			t.Errorf("proposal[%d].PeriodEnd = %v, want %v", i, proposal.PeriodEnd, day(56))
		}
		if proposal.Level != wantLevels[i] {
			t.Errorf("proposal[%d].Level = %v, want %v", i, proposal.Level, wantLevels[i])
		}
	}

	added := envelopesOfType(emitted, event.CampaignUnitAddedEventType)
	if len(added) != 3 {
		t.Fatalf("got %d unit-added event(s), want exactly 3: all four Units (1 opening + 3 adds) by the end of the breakout bar itself", len(added))
	}
	for i, a := range added {
		unit := decodeCampaignUnitAdded(t, a)
		if unit.Units != i+2 {
			t.Errorf("added[%d].Units = %d, want %d", i, unit.Units, i+2)
		}
	}

	// No fifth: the Campaign is fully loaded (ADR 0008's four-Unit maximum).
	if got := len(envelopesOfType(emitted, event.AddProposalEventType)); got != 3 {
		t.Errorf("got %d add proposal(s) total, want still exactly 3", got)
	}
}

// TestBreakoutBarThatDoesNotReachTheFirstRungAddsNoUnit is the negative: the
// change must not fire spuriously. breakoutFixtureHighs' own bar 56 (high
// 200) stays below Unit 2's rung, so the Campaign opens with exactly one
// Unit and no Add proposal follows — the shape every Campaign-opening, stop-fill and Exit-Channel fixture
// already assumed, named here explicitly rather than left implicit.
func TestBreakoutBarThatDoesNotReachTheFirstRungAddsNoUnit(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}
	if !(200 < rung2) {
		t.Fatalf("fixture no longer exercises the negative: bar 56's high 200 must stay below rung 2 %v", rung2)
	}

	emitted := newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		mustRun()

	if got := len(envelopesOfType(emitted, event.AddProposalEventType)); got != 0 {
		t.Errorf("got %d add proposal(s), want none: the breakout bar's own high does not reach the first rung", got)
	}
	if got := len(envelopesOfType(emitted, event.CampaignUnitAddedEventType)); got != 0 {
		t.Errorf("got %d unit-added event(s), want none", got)
	}
	if got := len(envelopesOfType(emitted, event.CampaignOpenedEventType)); got != 1 {
		t.Fatalf("got %d campaign-opened event(s), want exactly 1", got)
	}
}

// TestEarlierUnitStopsAreRaisedThroughASameBarChainFromTheEntry pins the Stop Ladder's
// Stop Ladder through a same-bar chain that starts from the entry fill: two
// Adds within the breakout bar raise Unit 1 TWICE and Unit 2 ONCE, and the
// final ladder — read back from the LATEST protective-stop-set per Unit —
// reflects every one of those raises.
func TestEarlierUnitStopsAreRaisedThroughASameBarChainFromTheEntry(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)

	ladder, err := sizing.AddLadder(campaignFillPrice, campaignN, cfg.MaxUnits, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("AddLadder() error = %v", err)
	}

	fill2 := addFill("AAPL", campaignID, 2, day(56), "sim-fill-add-2", ladder[1], 133, day(56))
	fill3 := addFill("AAPL", campaignID, 3, day(56), "sim-fill-add-3", ladder[2], 133, day(56))

	emitted := newStream(t, cfg).
		bars(breakoutBarsWithBar56High("AAPL", ladder[2]+1)). // clears rungs 2 and 3, not 4
		fill(openingFill("AAPL")).
		fill(fill2).
		fill(fill3).
		mustRun()

	if got := len(envelopesOfType(emitted, event.AddProposalEventType)); got != 2 {
		t.Fatalf("got %d add proposal(s), want exactly 2 (units 2 and 3, never a 4th)", got)
	}

	raises := 0
	for _, e := range envelopesOfType(emitted, event.ProtectiveStopSetEventType) {
		if decodeProtectiveStopSet(t, e).Reason == event.ProtectiveStopReasonAddLadder {
			raises++
		}
	}
	// Unit 1 raised on Unit 2's add AND on Unit 3's; Unit 2 raised on Unit
	// 3's own add only: 2 + 1 = 3 raises.
	if raises != 3 {
		t.Errorf("got %d stop-ladder raise(s), want 3 (unit 1 raised twice, unit 2 raised once)", raises)
	}

	// Each raise is a SEQUENCE of exact steps (sizing.RaisedStop's own doc
	// comment: "never recomputed from scratch"), so the expected value is
	// built the same way production code builds it — via RaisedStop itself,
	// applied once per raise — rather than a hand-folded "N x 0.5N" that can
	// differ from it in the last bit (float64 addition is not associative).
	unit1Initial := campaignFillPrice - float64(cfg.StopMultiple*campaignN)
	unit1RaisedOnce, err := sizing.RaisedStop(unit1Initial, campaignN)
	if err != nil {
		t.Fatalf("RaisedStop(unit 1, 1st raise) error = %v", err)
	}
	unit1RaisedTwice, err := sizing.RaisedStop(unit1RaisedOnce, campaignN)
	if err != nil {
		t.Fatalf("RaisedStop(unit 1, 2nd raise) error = %v", err)
	}
	unit2Initial := ladder[1] - float64(cfg.StopMultiple*campaignN)
	unit2Raised, err := sizing.RaisedStop(unit2Initial, campaignN)
	if err != nil {
		t.Fatalf("RaisedStop(unit 2) error = %v", err)
	}
	wantStops := map[int]float64{
		1: unit1RaisedTwice,
		2: unit2Raised,
		3: ladder[2] - float64(cfg.StopMultiple*campaignN),
	}
	latest := map[int]event.ProtectiveStopSetPayload{}
	for _, e := range envelopesOfType(emitted, event.ProtectiveStopSetEventType) {
		p := decodeProtectiveStopSet(t, e)
		latest[p.UnitIndex] = p // the LAST emission for a Unit is its current stop
	}
	for unitIndex, want := range wantStops {
		got, ok := latest[unitIndex]
		if !ok {
			t.Fatalf("no protective-stop-set event for unit %d", unitIndex)
		}
		if got.Level != want {
			t.Errorf("unit %d's final stop = %v, want %v", unitIndex, got.Level, want)
		}
	}
}

// --- Four Units added within one bar, via the same-bar chain --------------

// TestFourUnitsAddedWithinOneBarViaTheSameBarChain is the ticket's "all four
// could be added in one day" criterion: a single bar whose high clears every
// remaining rung, followed by a chain of add fills — each one triggering the
// reducer to immediately re-evaluate and propose the NEXT rung, still
// attributed to that same bar — ends the bar with four Units, each rung
// faithfully measured from the fill immediately before it (fills land
// EXACTLY on their own rung here, via sizing.AddLadder's intended ladder,
// which is the simplest fixture that clears every rung from one bar's high).
func TestFourUnitsAddedWithinOneBarViaTheSameBarChain(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)

	ladder, err := sizing.AddLadder(campaignFillPrice, campaignN, cfg.MaxUnits, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("AddLadder() error = %v", err)
	}
	if len(ladder) != 4 {
		t.Fatalf("len(ladder) = %d, want 4", len(ladder))
	}

	bigBar := addOpportunityBar("AAPL", day(57), ladder[3]+1) // clears every rung at once
	fill2 := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", ladder[1], 133, day(57))
	fill3 := addFill("AAPL", campaignID, 3, day(57), "sim-fill-add-3", ladder[2], 133, day(57))
	fill4 := addFill("AAPL", campaignID, 4, day(57), "sim-fill-add-4", ladder[3], 133, day(57))

	emitted := newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bigBar).
		fill(fill2).
		fill(fill3).
		fill(fill4).
		mustRun()

	proposals := envelopesOfType(emitted, event.AddProposalEventType)
	if len(proposals) != 3 {
		t.Fatalf("got %d add proposal(s), want exactly 3, ALL attributed to bar %v", len(proposals), day(57))
	}
	for i, p := range proposals {
		proposal := decodeAddProposal(t, p)
		if !proposal.PeriodEnd.Equal(day(57)) {
			t.Errorf("proposal[%d].PeriodEnd = %v, want %v: every proposal in the chain is attributed to the SAME bar that produced the opportunity", i, proposal.PeriodEnd, day(57))
		}
		if !p.EventTime.Equal(day(57)) {
			t.Errorf("proposal[%d] envelope EventTime = %v, want %v", i, p.EventTime, day(57))
		}
	}
	// The rung values themselves, each measured from the prior fill —
	// here, since every fill lands exactly on its own rung, identical to
	// AddLadder's intended ladder.
	wantLevels := []float64{ladder[1], ladder[2], ladder[3]}
	for i, p := range proposals {
		proposal := decodeAddProposal(t, p)
		if proposal.Level != wantLevels[i] {
			t.Errorf("proposal[%d].Level = %v, want %v", i, proposal.Level, wantLevels[i])
		}
	}

	added := envelopesOfType(emitted, event.CampaignUnitAddedEventType)
	if len(added) != 3 {
		t.Fatalf("got %d unit-added event(s), want exactly 3: all four units (1 opening + 3 adds) by the end of this one bar", len(added))
	}
	for i, a := range added {
		unit := decodeCampaignUnitAdded(t, a)
		if unit.Units != i+2 {
			t.Errorf("added[%d].Units = %d, want %d", i, unit.Units, i+2)
		}
	}

	// Emission ORDER proves the chain: each add proposal precedes the fill
	// that executes it, which precedes the NEXT proposal in the chain, all
	// within the input stream's single bar. Sequence is the engine's own
	// contiguous output counter (docs/architecture.md), so strictly
	// increasing sequence numbers across
	// [proposal(2), added(2), proposal(3), added(3), proposal(4), added(4)]
	// is exactly the chain shape the ticket describes.
	wantOrder := []event.Envelope{proposals[0], added[0], proposals[1], added[1], proposals[2], added[2]}
	for i := 1; i < len(wantOrder); i++ {
		if wantOrder[i-1].Sequence >= wantOrder[i].Sequence {
			t.Errorf("emission %d (Sequence %d) is not strictly before emission %d (Sequence %d): the same-bar chain must interleave proposal->fill->proposal->fill->...",
				i-1, wantOrder[i-1].Sequence, i, wantOrder[i].Sequence)
		}
	}

	// No fifth proposal: the campaign is now fully loaded (4 units).
	if got := len(envelopesOfType(emitted, event.AddProposalEventType)); got != 3 {
		t.Errorf("got %d add proposal(s) total, want still exactly 3 after the fourth unit was added", got)
	}
}

// --- Exit precedence over Add on the same bar (ties off the Exit-Channel's deferred
// --- criterion) -------------------------------------------------------

// TestExitTakesPrecedenceOverAddOnSameBar is the ticket's ADR 0010 ordering
// criterion, and the one the Exit-Channel left explicitly unticked pending this
// ticket: a bar whose LOW breaches the Exit Channel AND whose HIGH reaches
// the next Add rung must produce the exit proposal ONLY.
func TestExitTakesPrecedenceOverAddOnSameBar(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)

	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}

	// Low 99 breaches the warmed-up Exit Channel (100, exit_test.go's
	// header); High comfortably clears rung2 — both conditions true on the
	// SAME bar.
	bothBar := completedBar("AAPL", day(57), rung2+5, 99, 99)

	emitted := newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bothBar).
		mustRun()

	evaluated := decodeCampaignEvaluated(t, onlyEnvelopeOfType(t, emitted, event.CampaignEvaluatedEventType))
	if !evaluated.ExitConditionMet {
		t.Fatalf("ExitConditionMet = false, want true: the fixture's whole point is a bar that breaches AND reaches the next add rung")
	}

	exitProposal := onlyEnvelopeOfType(t, emitted, event.ExitProposalEventType)
	exited := decodeExitProposal(t, exitProposal)
	if exited.CampaignID != campaignID {
		t.Errorf("exit proposal CampaignID = %q, want %q", exited.CampaignID, campaignID)
	}
	if exited.Quantity != 133 {
		t.Errorf("exit proposal Quantity = %d, want 133 (the campaign's whole, still single-Unit, holding)", exited.Quantity)
	}

	if got := len(envelopesOfType(emitted, event.AddProposalEventType)); got != 0 {
		t.Errorf("got %d add proposal(s), want 0: the exit takes precedence over the add on the same bar (ADR 0010)", got)
	}
}

// --- A multi-Unit Campaign exiting via the Exit Channel: aggregated
// --- quantity and result -----------------------------------------------

// TestMultiUnitCampaignExitsViaExitChannelWithAggregatedQuantityAndResult
// covers a three-Unit Campaign (one opening fill, two Adds) closing through
// the Exit Channel: one Campaign-exited event whose Quantity is the SUM of
// every held Unit and whose EntryPrice is their quantity-weighted average —
// both hand-derived here, replicating the EXACT operation order
// campaignState.entryPrice() uses (see that method's own doc comment) so
// the comparison is exact float64 equality, not merely "close enough".
func TestMultiUnitCampaignExitsViaExitChannelWithAggregatedQuantityAndResult(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)

	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}
	fill2Price := rung2
	rung3, err := sizing.NextAddLevel(fill2Price, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}
	fill3Price := rung3

	bar57 := addOpportunityBar("AAPL", day(57), rung2+5)
	fill2 := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", fill2Price, 133, day(57))
	bar58 := addOpportunityBar("AAPL", day(58), rung3+5)
	fill3 := addFill("AAPL", campaignID, 3, day(58), "sim-fill-add-3", fill3Price, 133, day(58))

	breachAt := day(59)
	breachBar := postEntryBar("AAPL", breachAt, 99)
	exitFill := closingExitFill("AAPL", campaignID, 100, breachAt, day(60))
	exitFill.Quantity = 399 // 3 units x 133

	emitted := newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bar57).
		fill(fill2).
		bar(bar58).
		fill(fill3).
		bar(breachBar).
		fill(exitFill).
		mustRun()

	if got := len(envelopesOfType(emitted, event.CampaignUnitAddedEventType)); got != 2 {
		t.Fatalf("got %d unit-added event(s), want exactly 2 (this fixture must actually hold 3 units before it exits)", got)
	}

	exited := decodeCampaignExited(t, onlyEnvelopeOfType(t, emitted, event.CampaignExitedEventType))

	if exited.Units != 3 {
		t.Errorf("Units = %d, want 3", exited.Units)
	}
	if exited.Quantity != 399 {
		t.Errorf("Quantity = %d, want 399 (133 x 3 units)", exited.Quantity)
	}
	if exited.UnitQuantity != 133 {
		t.Errorf("UnitQuantity = %d, want the campaign's frozen 133 (never a particular unit's own filled quantity)", exited.UnitQuantity)
	}

	// The quantity-weighted average, computed in the EXACT operation order
	// campaignState.entryPrice() uses: multiply each fill by its own
	// quantity (as float64 variables, never folded constants — the Unit sizing's
	// constant-folding-vs-runtime-float64 discipline), sum left to right,
	// divide once at the end.
	q := float64(133)
	weighted := float64(q*campaignFillPrice) + float64(q*fill2Price) + float64(q*fill3Price)
	wantEntryPrice := weighted / float64(399)
	if exited.EntryPrice != wantEntryPrice {
		t.Errorf("EntryPrice = %v, want exactly %v (the quantity-weighted average fill price)", exited.EntryPrice, wantEntryPrice)
	}

	wantRealisedResult := float64(399) * (exitFill.Price - wantEntryPrice) * cfg.DollarsPerPoint
	if exited.RealisedResult != wantRealisedResult {
		t.Errorf("RealisedResult = %v, want exactly %v", exited.RealisedResult, wantRealisedResult)
	}
	// Reject substituting the per-share AverageMoveInN for the aggregate
	// RealisedResultInUnitN: the former understates this multi-Unit
	// Campaign's result if misread as the latter. Both are asserted against
	// sizing's own functions — the same ones the producer calls — for
	// bit-exactness.
	wantAverageMoveInN, err := sizing.AverageMoveInN(exitFill.Price, wantEntryPrice, campaignN)
	if err != nil {
		t.Fatalf("sizing.AverageMoveInN() error = %v", err)
	}
	if exited.AverageMoveInN != wantAverageMoveInN {
		t.Errorf("AverageMoveInN = %v, want exactly %v", exited.AverageMoveInN, wantAverageMoveInN)
	}
	wantResultInUnitN, err := sizing.RealisedResultInUnitN(wantRealisedResult, 133, campaignN, cfg.DollarsPerPoint)
	if err != nil {
		t.Fatalf("sizing.RealisedResultInUnitN() error = %v", err)
	}
	if exited.RealisedResultInUnitN != wantResultInUnitN {
		t.Errorf("RealisedResultInUnitN = %v, want exactly %v", exited.RealisedResultInUnitN, wantResultInUnitN)
	}
	// Distinct fields, distinct readings: the two must NOT coincide for a
	// genuinely multi-Unit Campaign (unlike the single-Unit case), so a
	// producer assigning the average to both fields cannot pass.
	if wantAverageMoveInN == wantResultInUnitN {
		t.Fatalf("average move in n (%v) coincidentally equals realised result in unit n (%v); this fixture must keep the two genuinely different", wantAverageMoveInN, wantResultInUnitN)
	}

	// The Protective Stop reported is the MINIMUM across all three units —
	// which, under the Stop Ladder, converges on the LAST (third) unit's
	// own stop: every fill here landed exactly on its own rung (fill2Price
	// == rung2, fill3Price == rung3), so the earlier units' stops were
	// raised by exactly 1/2N per Add and end up equal to unit 3's own
	// initial stop (The Turtle Rules p.22's normal, non-gap case).
	// Not asserted to exact float64 equality: unit 1's stop reached this
	// level via two RaisedStop calls, unit 2's via one, and unit 3's via a
	// fresh sizing.ProtectiveStopLevel call — three different float64
	// operation sequences that are mathematically equal but need not be
	// bit-identical (the same reason stop_test.go's own Crude fixture
	// compares against the printed decimal with a small tolerance, not
	// exact equality).
	wantStopLevel, err := sizing.ProtectiveStopLevel(fill3Price, campaignN, cfg.StopMultiple, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("ProtectiveStopLevel() error = %v", err)
	}
	if math.Abs(exited.ProtectiveStopLevel-wantStopLevel) > 1e-9 {
		t.Errorf("ProtectiveStopLevel = %v, want ~%v (unit 3's own stop, the minimum across all held units once the ladder has raised units 1 and 2 to match)", exited.ProtectiveStopLevel, wantStopLevel)
	}

	if err := exited.Validate(); err != nil {
		t.Errorf("emitted campaign exited payload fails its own Validate(): %v", err)
	}
}

// --- Partial add fill accepted for the filled quantity ---------------------

// TestPartialAddFillAcceptedForFilledQuantity mirrors the Campaign-opening test's own partial-fill
// rule on the Add side: a partial fill for an Add proposal is accepted for
// the quantity that actually executed, mirroring the Campaign-opening rule for the
// opening fill (a second partial for the SAME add proposal is deferred to
// the identical limitation applyFill already enforces on the entry
// side).
func TestPartialAddFillAcceptedForFilledQuantity(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}

	bar57 := addOpportunityBar("AAPL", day(57), rung2+5)
	partial := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", rung2, 80, day(57))

	emitted := newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bar57).
		fill(partial).
		mustRun()

	unit := decodeCampaignUnitAdded(t, onlyEnvelopeOfType(t, emitted, event.CampaignUnitAddedEventType))
	if unit.Quantity != 80 {
		t.Errorf("Quantity = %d, want the filled 80, not the proposed 133", unit.Quantity)
	}
	if unit.Units != 2 {
		t.Errorf("Units = %d, want 2", unit.Units)
	}
}

// --- Duplicate add fill is an idempotent no-op ------------------------------

func TestDuplicateAddFillIsAnIdempotentNoOp(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}

	bar57 := addOpportunityBar("AAPL", day(57), rung2+5)
	fill2 := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", rung2, 133, day(57))

	emitted := newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bar57).
		fill(fill2).
		fill(fill2).
		mustRun()

	if got := len(envelopesOfType(emitted, event.CampaignUnitAddedEventType)); got != 1 {
		t.Fatalf("got %d unit-added event(s), want exactly 1 despite the duplicate delivery", got)
	}
}

// TestAddFillReusingAFillIDWithDifferentContentsIsRejected mirrors the
// entry/exit/stop-fill precedent: a fill id reused with different contents
// is a reconciliation failure, not a duplicate.
func TestAddFillReusingAFillIDWithDifferentContentsIsRejected(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}

	bar57 := addOpportunityBar("AAPL", day(57), rung2+5)
	fill2 := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", rung2, 133, day(57))
	repriced := fill2
	repriced.Price = fill2.Price + 1

	newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bar57).
		fill(fill2).
		fill(repriced).
		wantRunError(fill2.FillID, "differ")
}

// --- Never a fifth Unit: an add fill arriving anyway fails closed ---------

// TestAddFillForAFullCampaignFailsClosed builds a genuinely full,
// four-Unit Campaign (via the same-bar chain) and then delivers one more
// add-kind fill: with no outstanding add proposal (the campaign is already
// at its configured maximum, so evaluateAdd proposed nothing), the fill is
// rejected.
func TestAddFillForAFullCampaignFailsClosed(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	ladder, err := sizing.AddLadder(campaignFillPrice, campaignN, cfg.MaxUnits, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("AddLadder() error = %v", err)
	}

	bigBar := addOpportunityBar("AAPL", day(57), ladder[3]+1)
	fill2 := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", ladder[1], 133, day(57))
	fill3 := addFill("AAPL", campaignID, 3, day(57), "sim-fill-add-3", ladder[2], 133, day(57))
	fill4 := addFill("AAPL", campaignID, 4, day(57), "sim-fill-add-4", ladder[3], 133, day(57))

	// A stray fifth fill, naming a proposal id that (correctly) was never
	// raised: the campaign is already at maxUnits, so evaluateAdd proposed
	// nothing for it to reference.
	stray := addFill("AAPL", campaignID, 5, day(57), "sim-fill-add-5", ladder[3]+100, 133, day(57))

	newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bigBar).
		fill(fill2).
		fill(fill3).
		fill(fill4).
		fill(stray).
		wantRunError("AAPL", "configured maximum")
}

// TestAddFillForAClosedCampaignFailsClosed: once a Campaign has exited, an
// add-kind fill referencing it is a reconciliation failure — the identical
// fail-closed answer applyStopFill and applyExitFill already give.
func TestAddFillForAClosedCampaignFailsClosed(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	stop := closingStopFill("AAPL", campaignID, breakoutFixtureN(t, cfg), day(57))

	stray := event.FillPayload{
		InstrumentID: "AAPL",
		Kind:         event.FillKindAdd,
		CampaignID:   campaignID,
		ProposalID:   addProposalID("AAPL", day(58), 2),
		FillID:       "sim-fill-add-stray",
		Direction:    event.DirectionLong,
		Quantity:     133,
		Price:        300,
		FilledAt:     day(58),
	}

	newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		fill(stop).
		fill(stray).
		wantRunError("AAPL", "no open campaign")
}

// TestAddFillNamingAnUnknownProposalIsRejected covers a fill naming a
// proposal id that was never actually raised, while a DIFFERENT add
// proposal genuinely is outstanding.
func TestAddFillNamingAnUnknownProposalIsRejected(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}

	bar57 := addOpportunityBar("AAPL", day(57), rung2+5)
	wrong := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", rung2, 133, day(57))
	wrong.ProposalID = "add-proposal-unit-2:AAPL:1999-01-01T00:00:00.000000000Z"

	newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bar57).
		fill(wrong).
		wantRunError("AAPL", "1999-01-01")
}

// TestAddFillOverExecutionIsRejected: a fill quantity above the proposed
// unit quantity is never absorbed (ADR 0003).
func TestAddFillOverExecutionIsRejected(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}

	bar57 := addOpportunityBar("AAPL", day(57), rung2+5)
	overExecuted := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", rung2, 200, day(57))

	newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bar57).
		fill(overExecuted).
		wantRunError("AAPL", "200", "133")
}

// TestAddFillWithMismatchedDirectionIsRejected mirrors the entry/stop/exit
// precedent.
func TestAddFillWithMismatchedDirectionIsRejected(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}

	bar57 := addOpportunityBar("AAPL", day(57), rung2+5)
	mismatched := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", rung2, 133, day(57))
	mismatched.Direction = "short"

	newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bar57).
		fill(mismatched).
		wantRunError("direction")
}

// --- The add proposal's own lifecycle (ADR 0011, reused) -------------------

// TestAddProposalExpiresWhenNextBarArrivesWithoutAFill mirrors the Exit-Channel's own
// exit-side test: an add proposal with no fill, superseded by the next
// completed bar, expires (Kind add), emitted before that bar's own
// decisions — and the campaign stays at its prior Unit count throughout.
func TestAddProposalExpiresWhenNextBarArrivesWithoutAFill(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}

	proposedAt := day(57)
	nextAt := day(58)
	bar57 := addOpportunityBar("AAPL", proposedAt, rung2+5)
	// High (200) stays below rung2 (~220) and Low (150) stays above the
	// warmed-up Exit Channel (100): no add opportunity and no exit breach,
	// so this bar's only decision is the expiry itself.
	bar58 := completedBar("AAPL", nextAt, 200, 150, 150)

	emitted := newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bar57).
		bar(bar58).
		mustRun()

	expiredEnvelope := onlyEnvelopeOfType(t, emitted, event.ProposalExpiredEventType)
	expired := decodeProposalExpired(t, expiredEnvelope)
	if expired.Kind != event.ProposalKindAdd {
		t.Errorf("Kind = %q, want %q", expired.Kind, event.ProposalKindAdd)
	}
	if expired.SignalID != "" {
		t.Errorf("SignalID = %q, want empty: an add proposal is not sized from a signal", expired.SignalID)
	}
	wantProposalID := addProposalID("AAPL", proposedAt, 2)
	if expired.ProposalID != wantProposalID {
		t.Errorf("ProposalID = %q, want %q", expired.ProposalID, wantProposalID)
	}
	if !expired.PeriodEnd.Equal(proposedAt) {
		t.Errorf("PeriodEnd = %v, want %v", expired.PeriodEnd, proposedAt)
	}
	if !expired.ExpiredAt.Equal(nextAt) {
		t.Errorf("ExpiredAt = %v, want %v", expired.ExpiredAt, nextAt)
	}
	if expired.Level != rung2 {
		t.Errorf("Level = %v, want %v", expired.Level, rung2)
	}
	if expired.Quantity != 133 {
		t.Errorf("Quantity = %d, want 133", expired.Quantity)
	}

	// Emitted BEFORE the superseding bar's own Campaign-evaluated decision
	// (ADR 0010's ordering).
	evaluatedEnvelopes := envelopesOfType(emitted, event.CampaignEvaluatedEventType)
	if len(evaluatedEnvelopes) != 2 {
		t.Fatalf("got %d campaign-evaluated event(s), want 2", len(evaluatedEnvelopes))
	}
	last := evaluatedEnvelopes[len(evaluatedEnvelopes)-1]
	if expiredEnvelope.Sequence >= last.Sequence {
		t.Errorf("expiry Sequence %d is not before the superseding bar's own Campaign-evaluated Sequence %d", expiredEnvelope.Sequence, last.Sequence)
	}

	// Never added: no fill ever arrived.
	if got := len(envelopesOfType(emitted, event.CampaignUnitAddedEventType)); got != 0 {
		t.Errorf("got %d unit-added event(s), want 0: no add fill ever arrived", got)
	}
}

// TestLateAddFillAfterExpiryIsRejected mirrors the Exit-Channel's own exit-side test:
// once the next bar has superseded the add proposal, a fill for it is
// rejected.
func TestLateAddFillAfterExpiryIsRejected(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}

	proposedAt := day(57)
	late := addFill("AAPL", campaignID, 2, proposedAt, "sim-fill-add-2", rung2, 133, day(59))

	newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(addOpportunityBar("AAPL", proposedAt, rung2+5)).
		bar(completedBar("AAPL", day(58), 200, 150, 150)). // supersedes the add proposal
		fill(late).
		wantRunError("AAPL", "no outstanding add proposal")
}

// --- Replay equivalence -----------------------------------------------

// TestReplayingTheFourUnitAddFixtureTwiceYieldsByteIdenticalEmissions
// covers the ticket's replay-equivalence requirement for a full
// open-then-four-Units life.
func TestReplayingTheFourUnitAddFixtureTwiceYieldsByteIdenticalEmissions(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)

	build := func() []event.Envelope {
		ladder, err := sizing.AddLadder(campaignFillPrice, campaignN, cfg.MaxUnits, sizing.DirectionLong)
		if err != nil {
			t.Fatalf("AddLadder() error = %v", err)
		}
		bigBar := addOpportunityBar("AAPL", day(57), ladder[3]+1)
		fill2 := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", ladder[1], 133, day(57))
		fill3 := addFill("AAPL", campaignID, 3, day(57), "sim-fill-add-3", ladder[2], 133, day(57))
		fill4 := addFill("AAPL", campaignID, 4, day(57), "sim-fill-add-4", ladder[3], 133, day(57))

		return newStream(t, cfg).
			bars(breakoutBars("AAPL")).
			fill(openingFill("AAPL")).
			bar(bigBar).
			fill(fill2).
			fill(fill3).
			fill(fill4).
			mustRun()
	}

	first, second := build(), build()
	if len(first) != len(second) {
		t.Fatalf("emission counts differ: %d and %d", len(first), len(second))
	}
	if got := len(envelopesOfType(first, event.CampaignUnitAddedEventType)); got != 3 {
		t.Fatalf("got %d unit-added event(s) in the first run, want 3: the fixture must actually add three units", got)
	}
	for i := range first {
		a, err := json.Marshal(first[i])
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		b, err := json.Marshal(second[i])
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		if !bytes.Equal(a, b) {
			t.Fatalf("emission %d differs between replays:\n  first:  %s\n  second: %s", i, a, b)
		}
	}
}

// --- The add fill's own execution window (both sides, mirroring the
// --- entry/exit fill precedent) --------------------------------------

// TestAddFillPredatingTheBarTheAddOrderCouldHaveExecutedInIsRejected mirrors
// TestExitFillPredatingTheBarTheExitOrderCouldHaveExecutedInIsRejected: a
// fill timestamped at or before the bar BEFORE the one that raised the add
// proposal predates any order that proposal could have produced, and is
// rejected — the lower bound of the add fill's own window.
func TestAddFillPredatingTheBarTheAddOrderCouldHaveExecutedInIsRejected(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}
	proposedAt := day(57)

	tests := []struct {
		name     string
		filledAt time.Time
	}{
		{
			// Exactly the previous bar's period end: the bar that raised
			// the proposal had not opened yet, so the boundary is
			// exclusive.
			name:     "at the previous bar's period end",
			filledAt: day(56),
		},
		{
			name:     "long before the proposal existed",
			filledAt: day(1),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			early := addFill("AAPL", campaignID, 2, proposedAt, "sim-fill-add-2", rung2, 133, tt.filledAt)

			newStream(t, cfg).
				bars(breakoutBars("AAPL")).
				fill(openingFill("AAPL")).
				bar(addOpportunityBar("AAPL", proposedAt, rung2+5)).
				fill(early).
				wantRunError("AAPL", "predates")
		})
	}
}

// TestBarPredatingAnAddFillFailsClosed mirrors
// TestBarPredatingTheCampaignsClosingFillFailsClosed: an add fill's
// timestamp cannot be validated against "the next bar" the moment the fill
// itself is applied (the next bar does not exist yet), so a fill claiming a
// moment the stream has not reached is accepted then — and the
// contradiction is caught by the very next bar for the instrument, which
// fails the run (checkBarConfirmsCampaignOpening's Add Ladder generalisation to
// campaign.lastUnit().filledAt).
func TestBarPredatingAnAddFillFailsClosed(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)
	rung2, err := sizing.NextAddLevel(campaignFillPrice, campaignN, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("NextAddLevel() error = %v", err)
	}
	proposedAt := day(57)
	future := day(60)

	fill2 := addFill("AAPL", campaignID, 2, proposedAt, "sim-fill-add-2", rung2, 133, future)

	s := newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(addOpportunityBar("AAPL", proposedAt, rung2+5)).
		fill(fill2)

	// The fill alone is accepted: nothing about it is knowable as wrong at
	// the moment it arrives.
	accepted := s.mustRun()
	if got := len(envelopesOfType(accepted, event.CampaignUnitAddedEventType)); got != 1 {
		t.Fatalf("got %d unit-added event(s) from the fill alone, want exactly 1", got)
	}

	// The next bar's own period end (58) is BEFORE the add fill's timestamp
	// (60): an execution cannot have happened after a bar that had not yet
	// completed, so the bar stream is now inconsistent with the fill it
	// already accepted.
	s.bar(completedBar("AAPL", day(58), 200, 150, 150)).wantRunError("AAPL", "predates")
}

// --- Chained fills cannot reverse Unit order ----------------------------

// TestChainedAddFillWithEarlierTimestampThanPreviousUnitIsRejected rejects
// time reversal in the same-bar chain: an Add proposal (see applyAddFill)
// is raised only AFTER
// the preceding Unit's fill was accepted, so a later Unit's fill claiming a
// timestamp EARLIER than the Unit immediately before it records causally
// impossible ordering, and must be rejected — naming both times.
//
// The equal-timestamps case ("all four could be added in one day", The
// Turtle Rules p.19) is deliberately NOT re-tested here:
// TestFourUnitsAddedWithinOneBarViaTheSameBarChain
// already delivers all three chained fills at the identical instant and
// asserts all three succeed, which is exactly the boundary this rejection
// must not cross.
func TestChainedAddFillWithEarlierTimestampThanPreviousUnitIsRejected(t *testing.T) {
	t.Parallel()

	cfg := validConfigurationPayload()
	campaignID := testDecisionID("campaign", "AAPL", day(56))
	campaignN := breakoutFixtureN(t, cfg)

	ladder, err := sizing.AddLadder(campaignFillPrice, campaignN, cfg.MaxUnits, sizing.DirectionLong)
	if err != nil {
		t.Fatalf("AddLadder() error = %v", err)
	}

	bigBar := addOpportunityBar("AAPL", day(57), ladder[3]+1)
	unit2At := day(57).Add(-6 * time.Hour) // "15:00" on the breach day
	unit3At := unit2At.Add(-1 * time.Hour) // strictly BEFORE unit 2's own fill

	fill2 := addFill("AAPL", campaignID, 2, day(57), "sim-fill-add-2", ladder[1], 133, unit2At)
	fill3 := addFill("AAPL", campaignID, 3, day(57), "sim-fill-add-3", ladder[2], 133, unit3At)

	newStream(t, cfg).
		bars(breakoutBars("AAPL")).
		fill(openingFill("AAPL")).
		bar(bigBar).
		fill(fill2).
		fill(fill3).
		wantRunError("AAPL", unit2At.Format(time.RFC3339), unit3At.Format(time.RFC3339))
}
