package journalquery_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
	"github.com/richard-whittemore/TrendInvesting/internal/sizing"
)

// delisting is the market's input that instrument stopped trading (ADR
// 0009). Figures are synthetic.
func delisting(instrument string, when time.Time) rec {
	return rec{journal.KindInput, event.MarketCorporateActionEventType, event.MarketCorporateActionSchemaVersion, when, event.CorporateActionPayload{
		InstrumentID: instrument, Kind: event.CorporateActionKindDelisting, EffectiveAt: when,
	}}
}

// delistingExit is the reducer's Delisting Exit of campaign, a one-Unit
// Campaign of quantity shares entered at 2 and closed at the last close, 3,
// with no fill (ADR 0009). Its derived figures are computed as the payload's
// own Validate re-derives them.
func delistingExit(t *testing.T, campaign, instrument string, quantity int64, when time.Time) rec {
	t.Helper()
	const entry, exit, n, dpp = 2.0, 3.0, 1.0, 1.0
	result := float64(quantity) * (exit - entry) * dpp
	move, err := sizing.AverageMoveInN(exit, entry, n)
	if err != nil {
		t.Fatal(err)
	}
	inUnitN, err := sizing.RealisedResultInUnitN(result, quantity, n, dpp)
	if err != nil {
		t.Fatal(err)
	}
	return dec(event.CampaignExitedEventType, event.CampaignExitedSchemaVersion, when, event.CampaignExitedPayload{
		CampaignID: campaign, InstrumentID: instrument, FillID: "corporate-action", ExitedAt: when, Reason: event.ExitReasonDelisting,
		EntryPrice: entry, ExitPrice: exit, Quantity: quantity, CampaignN: n, DollarsPerPoint: dpp, UnitQuantity: quantity,
		ProtectiveStopLevel: 1.5, RealisedResult: result, AverageMoveInN: move, RealisedResultInUnitN: inUnitN, Units: 1,
		Rule: event.RuleCampaignExitedByDelisting, ADR: event.ADRDelistingForcesExit,
	})
}

// A Turtle entry of 100 followed by a delisting: the reducer closes the
// Campaign with no fill, and the engine's simulated account holds nothing
// more of it (ADR 0009). The position is 0, and a broker snapshot of
// nothing agrees.
func TestADelistingClosesATurtleHoldingWithNoFill(t *testing.T) {
	data := build(t,
		snap(at(time.January, 1)),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
		delisting("AAA", at(time.March, 3)),
		delistingExit(t, "c", "AAA", 100, at(time.March, 3)),
		snap(at(time.March, 5)),
	)
	js := []journalquery.Journal{load(t, "j", data)}
	pos, err := journalquery.Positions(js, journalquery.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i := range pos.Rows {
		got = append(got, cell(pos, i, "seq")+" "+cell(pos, i, "kind")+" "+cell(pos, i, "change")+" "+cell(pos, i, "position"))
	}
	if want := "2 entry 100 100|4 delisting -100 0"; strings.Join(got, "|") != want {
		t.Errorf("positions: got %q, want %q", strings.Join(got, "|"), want)
	}
	tab, err := journalquery.Reconcile(js, journalquery.Filter{})
	allOK(t, tab, err)
}

// Exits other than a delisting follow a fill, which already moved the
// holding, so they move nothing more.
func TestAnExitOtherThanADelistingMovesNothing(t *testing.T) {
	exit := delistingExit(t, "c", "AAA", 100, at(time.March, 3))
	p := exit.payload.(event.CampaignExitedPayload)
	p.Reason, p.Rule, p.ADR = event.ExitReasonExitChannel, event.RuleCampaignExitedByExitChannel, event.ADRCampaignExitRecordsTheFill
	exit.payload = p
	data := build(t,
		snap(at(time.January, 1)),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
		fillRec(event.FillKindExit, "AAA", 100, 0, at(time.March, 3)),
		exit,
		snap(at(time.March, 5)),
	)
	tab, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
	allOK(t, tab, err)
}

// A Campaign exits once: a second delivery of its Delisting Exit closes
// nothing more, so a later Campaign's holding in the same instrument stands,
// and the same Campaign stated closing differently is refused by record.
func TestADelistingExitDeliveredTwiceIsAppliedOnce(t *testing.T) {
	recs := []rec{
		snap(at(time.January, 1)),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
		delistingExit(t, "c", "AAA", 100, at(time.March, 3)),
		fillRec(event.FillKindEntry, "AAA", 50, 0, at(time.March, 4)),
		delistingExit(t, "c", "AAA", 100, at(time.March, 3)),
		snap(at(time.March, 5), event.AccountPosition{InstrumentID: "AAA", Quantity: 50}),
	}
	tab, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", build(t, recs...))}, journalquery.Filter{})
	allOK(t, tab, err)

	recs[4] = delistingExit(t, "c", "AAA", 100, at(time.March, 4))
	_, err = journalquery.Positions([]journalquery.Journal{load(t, "j", build(t, recs...))}, journalquery.Filter{})
	if err == nil || !strings.Contains(err.Error(), "j: record 5") || !strings.Contains(err.Error(), "record 3") {
		t.Fatalf("want a refusal naming records 5 and 3, got %v", err)
	}
}

// A Delisting Exit names no account, so in a journal naming several it is
// refused rather than given to one of them.
func TestADelistingExitInAJournalOfSeveralAccountsIsRefused(t *testing.T) {
	data := build(t,
		snap(at(time.January, 1)),
		cashSnap(at(time.January, 1)),
		delistingExit(t, "c", "AAA", 100, at(time.March, 3)),
	)
	_, err := journalquery.Positions([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
	if err == nil || !strings.Contains(err.Error(), "j: record 3: the delisting exit cannot be attributed") {
		t.Fatalf("got %v", err)
	}
}

// A delisting effective before the snapshot the book was last set from is
// already in that snapshot, so one journalled late is not applied again.
func TestADelistingTheLatestSnapshotAlreadyHoldsIsNotAppliedAgain(t *testing.T) {
	data := build(t,
		snap(at(time.March, 5), event.AccountPosition{InstrumentID: "BBB", Quantity: 10}),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 6)),
		snap(at(time.March, 7), event.AccountPosition{InstrumentID: "AAA", Quantity: 100}, event.AccountPosition{InstrumentID: "BBB", Quantity: 10}),
		delistingExit(t, "c", "AAA", 100, at(time.March, 6)),
		snap(at(time.March, 8), event.AccountPosition{InstrumentID: "AAA", Quantity: 100}, event.AccountPosition{InstrumentID: "BBB", Quantity: 10}),
	)
	tab, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
	allOK(t, tab, err)
}

// A delisting after an account's last snapshot changed the position with
// nothing to check it, as a trailing fill does.
func TestADelistingAfterTheLastSnapshotIsTrailing(t *testing.T) {
	data := build(t,
		snap(at(time.January, 1)),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
		snap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 100}),
		delistingExit(t, "c", "AAA", 100, at(time.March, 4)),
	)
	_, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
	var trailing *journalquery.TrailingFillsError
	if !errors.As(err, &trailing) || trailing.Count != 1 {
		t.Fatalf("want one trailing change, got %v", err)
	}
}

// A Delisting Exit is read only at the version this build knows and only
// when valid, and an exit whose reason cannot be read is not passed over;
// anything else is refused by record before any figure (ADR
// 0015).
func TestADelistingExitThisBuildCannotReadIsRefused(t *testing.T) {
	unknown := delistingExit(t, "c", "AAA", 100, at(time.March, 3))
	unknown.schema = event.CampaignExitedSchemaVersion + 1
	invalid := delistingExit(t, "c", "AAA", 100, at(time.March, 3))
	p := invalid.payload.(event.CampaignExitedPayload)
	p.RealisedResult++
	invalid.payload = p
	notAnObject := dec(event.CampaignExitedEventType, event.CampaignExitedSchemaVersion, at(time.March, 3), []int{1})
	for name, r := range map[string]rec{"unknown version": unknown, "invalid": invalid, "not an object": notAnObject} {
		data := build(t, snap(at(time.January, 1)), fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)), r, snap(at(time.March, 5)))
		_, err := journalquery.Positions([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
		if err == nil || !strings.Contains(err.Error(), "j: record 3") {
			t.Errorf("%s: want a refusal naming record 3, got %v", name, err)
		}
	}
}

// A Delisting Exit names the Campaign's whole-life quantity, not what is
// held at the time; the engine's simulated account closes whatever is held,
// so the holding left after an earlier partial stop closes too.
func TestADelistingClosesWhatSurvivedAPartialStop(t *testing.T) {
	data := build(t,
		snap(at(time.January, 1)),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
		fillRec(event.FillKindStop, "AAA", 40, 0, at(time.March, 3)),
		delistingExit(t, "c", "AAA", 100, at(time.March, 4)),
		snap(at(time.March, 5)),
	)
	js := []journalquery.Journal{load(t, "j", data)}
	pos, err := journalquery.Positions(js, journalquery.Filter{})
	if err != nil || len(pos.Rows) != 3 || cell(pos, 2, "change") != "-60" || cell(pos, 2, "position") != "0" {
		t.Fatalf("positions: %v %v", pos.Rows, err)
	}
	tab, err := journalquery.Reconcile(js, journalquery.Filter{})
	allOK(t, tab, err)
}
