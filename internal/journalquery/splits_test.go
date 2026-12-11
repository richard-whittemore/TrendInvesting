package journalquery_test

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// split is a 3-for-2 split of instrument, recorded as the engine's input,
// that lost rawLost whole raw shares to cash in lieu. Figures are synthetic.
func split(instrument string, rawLost int64, when time.Time) rec {
	return rec{journal.KindInput, event.MarketCorporateActionEventType, event.MarketCorporateActionSchemaVersion, when, event.CorporateActionPayload{
		InstrumentID: instrument, Kind: event.CorporateActionKindSplit, EffectiveAt: when,
		NewShares: 3, OldShares: 2, EngineSharesPerRawShare: 1, RawSharesLost: rawLost, CashInLieu: 1.5, Currency: "USD",
	}}
}

// cashInLieu is the reducer's decision for a split that took one engine share
// off a one-Unit Campaign holding before shares (ADR 0023).
func cashInLieu(instrument, splitID string, before int64, when time.Time) rec {
	return dec(event.CampaignCashInLieuEventType, event.CampaignCashInLieuSchemaVersion, when, event.CampaignCashInLieuPayload{
		CampaignID: "c", InstrumentID: instrument, CorporateActionID: splitID, EffectiveAt: when,
		NewShares: 3, OldShares: 2, EngineSharesPerRawShare: 1, RawSharesLost: 1, EngineSharesLost: 1, CashInLieu: 1.5, Currency: "USD",
		Reductions:     []event.UnitReduction{{UnitIndex: 1, QuantityBefore: before, QuantityAfter: before - 1}},
		QuantityBefore: before, QuantityAfter: before - 1,
		Rule: event.RuleCashInLieuMostRecentUnitsFirst, ADR: event.ADRSplitCashInLieu,
	})
}

func allOK(t *testing.T, tab journalquery.Table, err error) {
	t.Helper()
	if err != nil || len(tab.Rows) == 0 {
		t.Fatalf("reconcile: %v %v", tab.Rows, err)
	}
	for _, r := range tab.Rows {
		if r[len(r)-1] != "ok" {
			t.Errorf("row %v", r)
		}
	}
}

// A Turtle holding of 100 loses one share to a split's cash in lieu and then
// exits the 99 left: the position is 0, and a broker snapshot of nothing
// agrees. The split itself moves no engine share (the engine's view is split
// adjusted, ADR 0004 as amended); the decision's shares lost move the
// holding once (ADR 0023).
func TestASplitsCashInLieuThenAFullExitLeavesNothing(t *testing.T) {
	data := build(t,
		snap(at(time.January, 1)),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
		split("AAA", 1, at(time.March, 3)),
		cashInLieu("AAA", "e3", 100, at(time.March, 3)),
		fillRec(event.FillKindExit, "AAA", 99, 0, at(time.March, 4)),
		snap(at(time.March, 5)),
	)
	js := []journalquery.Journal{load(t, "j", data)}
	pos, err := journalquery.Positions(js, journalquery.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i := range pos.Rows {
		got = append(got, cell(pos, i, "kind")+" "+cell(pos, i, "change")+" "+cell(pos, i, "position"))
	}
	if want := "entry 100 100|cash-in-lieu -1 99|exit -99 0"; strings.Join(got, "|") != want {
		t.Errorf("positions: got %q, want %q", strings.Join(got, "|"), want)
	}
	tab, err := journalquery.Reconcile(js, journalquery.Filter{})
	allOK(t, tab, err)
}

// A split that lost no share still moves no Turtle position.
func TestASplitAloneMovesNoTurtlePosition(t *testing.T) {
	data := build(t,
		snap(at(time.January, 1)),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
		split("AAA", 0, at(time.March, 3)),
		snap(at(time.March, 5), event.AccountPosition{InstrumentID: "AAA", Quantity: 100}),
	)
	tab, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
	allOK(t, tab, err)
}

// A target-weight account's holding is the broker's own shares, which a split
// converts at its ratio, truncated to whole shares: the fraction is the cash
// in lieu (ADR 0019, ADR 0023). 11 shares split 3 for 2 are 16.
func TestASplitConvertsATargetWeightHoldingAtItsRatio(t *testing.T) {
	data := build(t,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 11}),
		split("AAA", 0, at(time.March, 3)),
		limitFill("f-1", "sell", 16, 0, at(time.March, 4)),
		cashSnap(at(time.March, 5)),
	)
	js := []journalquery.Journal{load(t, "ira", data)}
	pos, err := journalquery.Positions(js, journalquery.Filter{})
	if err != nil || len(pos.Rows) != 2 || cell(pos, 0, "kind") != "split" || cell(pos, 0, "change") != "5" ||
		cell(pos, 0, "position") != "16" || cell(pos, 0, "account") != "I" || cell(pos, 1, "position") != "0" {
		t.Fatalf("positions: %v %v", pos.Rows, err)
	}
	tab, err := journalquery.Reconcile(js, journalquery.Filter{})
	allOK(t, tab, err)
}

// With nothing in the journal saying whose shares a holding is counted in, a
// split's effect would be a guess, so the report is refused and names the
// record (ADR 0015).
func TestASplitOfAHoldingOfUnknownViewIsRefusedByRecord(t *testing.T) {
	data := build(t,
		snap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 11}),
		split("AAA", 0, at(time.March, 3)),
		snap(at(time.March, 5), event.AccountPosition{InstrumentID: "AAA", Quantity: 16}),
	)
	js := []journalquery.Journal{load(t, "j", data)}
	for name, report := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
		"positions": journalquery.Positions, "reconcile": journalquery.Reconcile,
	} {
		_, err := report(js, journalquery.Filter{})
		if err == nil || !strings.Contains(err.Error(), "j: record 2") || !strings.Contains(err.Error(), "split") {
			t.Errorf("%s: want a refusal naming record 2's split, got %v", name, err)
		}
	}
}

// Cash in lieu is applied to the holding the decision says it found; a
// rebuilt holding that differs, as a second delivery of the same decision
// would, is refused by record rather than reduced again.
func TestCashInLieuAgainstAnotherHoldingIsRefusedByRecord(t *testing.T) {
	data := build(t,
		snap(at(time.January, 1)),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
		split("AAA", 1, at(time.March, 3)),
		cashInLieu("AAA", "e3", 100, at(time.March, 3)),
		cashInLieu("AAA", "e3", 100, at(time.March, 3)),
		snap(at(time.March, 5), event.AccountPosition{InstrumentID: "AAA", Quantity: 99}),
	)
	_, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
	if err == nil || !strings.Contains(err.Error(), "j: record 5") || !strings.Contains(err.Error(), "cash in lieu") {
		t.Fatalf("want a refusal naming record 5's cash in lieu, got %v", err)
	}
}

// An invalid split or cash-in-lieu record is refused before any figure.
func TestInvalidSplitRecordsAreRefused(t *testing.T) {
	bad := split("AAA", 1, at(time.March, 3))
	p := bad.payload.(event.CorporateActionPayload)
	p.CashInLieu = 0
	bad.payload = p
	badDecision := cashInLieu("AAA", "e3", 100, at(time.March, 3))
	q := badDecision.payload.(event.CampaignCashInLieuPayload)
	q.EngineSharesLost = 2
	badDecision.payload = q
	for name, r := range map[string]rec{"split": bad, "cash in lieu": badDecision} {
		data := build(t, snap(at(time.January, 1)), r, snap(at(time.March, 5)))
		if _, err := journalquery.Positions([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{}); err == nil {
			t.Errorf("%s: an invalid record was read", name)
		}
	}
}

// A dividend, a delisting or a symbol-change corporate action moves no
// position here, so a held position of any view reads on.
func TestCorporateActionsOtherThanASplitAreSkipped(t *testing.T) {
	d := at(time.March, 3)
	dividend := rec{journal.KindInput, event.MarketCorporateActionEventType, event.MarketCorporateActionSchemaVersion, d, event.CorporateActionPayload{
		InstrumentID: "AAA", Kind: event.CorporateActionKindDividend, EffectiveAt: d, CashAmount: 1, Currency: "USD",
	}}
	data := build(t,
		snap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 11}),
		dividend,
		snap(at(time.March, 5), event.AccountPosition{InstrumentID: "AAA", Quantity: 11}),
	)
	tab, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
	allOK(t, tab, err)
}

// One corporate action id is one fact: delivered twice it converts the
// holding once, and the id stating another split is refused by record.
func TestASplitDeliveredTwiceUnderOneIDIsAppliedOnce(t *testing.T) {
	data := build(t,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		split("AAA", 0, at(time.March, 3)),
		split("AAA", 0, at(time.March, 3)),
		limitFill("f-1", "sell", 15, 0, at(time.March, 4)),
		cashSnap(at(time.March, 5)),
	)
	j := load(t, "ira", data)
	j.Records[2].Envelope.ID = j.Records[1].Envelope.ID
	tab, err := journalquery.Reconcile([]journalquery.Journal{j}, journalquery.Filter{})
	allOK(t, tab, err)

	var other event.CorporateActionPayload
	if err := json.Unmarshal(j.Records[2].Envelope.Payload, &other); err != nil {
		t.Fatal(err)
	}
	other.NewShares = 2
	other.OldShares = 1
	raw, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	j.Records[2].Envelope.Payload = raw
	if _, err := journalquery.Positions([]journalquery.Journal{j}, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "ira: record 3: corporate action") {
		t.Fatalf("want a refusal naming record 3, got %v", err)
	}
}

// A Turtle account that later declares fractional units has its cash in
// lieu upcast with its fills, so the position agrees at ticks (ADR 0026
// D7-F).
func TestCashInLieuIsUpcastWithTheAccountsFills(t *testing.T) {
	scale := event.FractionalQuantityScale
	data := build(t,
		snap(at(time.January, 1)),
		fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
		split("AAA", 1, at(time.March, 3)),
		cashInLieu("AAA", "e3", 100, at(time.March, 3)),
		scaledSnapshot("A", 99*scale, scale, at(time.March, 5)),
	)
	tab, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
	allOK(t, tab, err)
}

// A split whose result a book cannot hold exactly is refused by record: a
// fractional tick that would be discarded, or a count past int64.
func TestASplitThatCannotBeHeldExactlyIsRefused(t *testing.T) {
	scale := event.FractionalQuantityScale
	for name, recs := range map[string][]rec{
		"sub-tick": {
			scaledSnapshot("I", 1, scale, at(time.January, 1)),
			split("AAA", 0, at(time.March, 3)),
			scaledFill("I", "f-1", "sell", 1, scale, at(time.March, 4)),
		},
		"overflow": {
			cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: math.MaxInt64 / 4 * 3}),
			split("AAA", 0, at(time.March, 3)),
			limitFill("f-1", "sell", 1, 0, at(time.March, 4)),
		},
	} {
		_, err := journalquery.Positions([]journalquery.Journal{load(t, "ira", build(t, recs...))}, journalquery.Filter{})
		if err == nil || !strings.Contains(err.Error(), "ira: record 2: the split of AAA") {
			t.Errorf("%s: want a refusal naming record 2, got %v", name, err)
		}
	}
}

// A cash-in-lieu decision names no account, so in a journal naming several
// it is refused rather than given to one of them.
func TestCashInLieuInAJournalOfSeveralAccountsIsRefused(t *testing.T) {
	data := build(t,
		snap(at(time.January, 1)),
		cashSnap(at(time.January, 1)),
		cashInLieu("AAA", "e9", 100, at(time.March, 3)),
	)
	_, err := journalquery.Positions([]journalquery.Journal{load(t, "j", data)}, journalquery.Filter{})
	if err == nil || !strings.Contains(err.Error(), "j: record 3: the cash in lieu cannot be attributed") {
		t.Fatalf("got %v", err)
	}
}

// A redelivered split is the same fact however its instant's offset is
// written, as the engine's gate judges it (ADR 0019, "Explained means").
func TestASplitRedeliveredInAnotherOffsetIsAppliedOnce(t *testing.T) {
	data := build(t,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		split("AAA", 0, at(time.March, 3)),
		split("AAA", 0, at(time.March, 3).In(time.FixedZone("EST", -5*3600))),
		limitFill("f-1", "sell", 15, 0, at(time.March, 4)),
		cashSnap(at(time.March, 5)),
	)
	j := load(t, "ira", data)
	j.Records[2].Envelope.ID = j.Records[1].Envelope.ID
	tab, err := journalquery.Reconcile([]journalquery.Journal{j}, journalquery.Filter{})
	allOK(t, tab, err)
}

// Every record that names an account and belongs to one strategy only says
// how that account counts shares: a target-weight account whose only orders
// were refused, or a Turtle account with only a stop order's lifecycle.
func TestAQuietJournalStillShowsHowItsAccountCounts(t *testing.T) {
	d := at(time.March, 2)
	refused := dec(event.OrderRefusedEventType, event.OrderRefusedSchemaVersion, d, event.OrderRefusedPayload{
		AccountID: "I", ClientOrderID: "c2", PlanID: "p", InstrumentID: "AAA", Side: "buy", Quantity: 50, LimitPrice: 2.5,
		Reason: event.RefusedInsufficientCash, Detail: "d", Figures: cashFigures,
	})
	stop := rec{journal.KindInput, event.OrderLifecycleEventType, 1, d, event.OrderLifecyclePayload{
		InstrumentID: "AAA", OrderID: "o", Tag: "stop", Status: "submitted", Quantity: -7, StopPrice: 1.5, OccurredAt: d,
	}}
	for name, c := range map[string]struct {
		recs []rec
	}{
		"target-weight": {[]rec{cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 11}), refused,
			split("AAA", 0, at(time.March, 3)), cashSnap(at(time.March, 5), event.AccountPosition{InstrumentID: "AAA", Quantity: 16})}},
		"turtle": {[]rec{snap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 11}), stop,
			split("AAA", 0, at(time.March, 3)), snap(at(time.March, 5), event.AccountPosition{InstrumentID: "AAA", Quantity: 11})}},
	} {
		tab, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", build(t, c.recs...))}, journalquery.Filter{})
		if err != nil {
			t.Errorf("%s: %v %v", name, tab.Rows, err)
		}
	}
}

// A split effective before the snapshot the book was last set from is
// already in that snapshot, as the engine's reconciliation judges it, so a
// split journalled late is not applied again.
func TestASplitTheLatestSnapshotAlreadyHoldsIsNotAppliedAgain(t *testing.T) {
	data := build(t,
		cashSnap(at(time.March, 5), event.AccountPosition{InstrumentID: "AAA", Quantity: 15}),
		split("AAA", 0, at(time.March, 3)),
		limitFill("f-1", "buy", 1, 0, at(time.March, 6)),
		cashSnap(at(time.March, 7), event.AccountPosition{InstrumentID: "AAA", Quantity: 16}),
	)
	tab, err := journalquery.Reconcile([]journalquery.Journal{load(t, "ira", data)}, journalquery.Filter{})
	allOK(t, tab, err)
}

// A split or cash in lieu after an account's last snapshot changed the
// position with nothing to check it, as a trailing fill does.
func TestASplitOrCashInLieuAfterTheLastSnapshotIsTrailing(t *testing.T) {
	for name, recs := range map[string][]rec{
		"split": {
			cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
			limitFill("f-1", "buy", 1, 0, at(time.March, 2)),
			cashSnap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 11}),
			split("AAA", 0, at(time.March, 4)),
		},
		"cash in lieu": {
			snap(at(time.January, 1)),
			fillRec(event.FillKindEntry, "AAA", 100, 0, at(time.March, 2)),
			snap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 100}),
			split("AAA", 1, at(time.March, 4)),
			cashInLieu("AAA", "e4", 100, at(time.March, 4)),
		},
	} {
		_, err := journalquery.Reconcile([]journalquery.Journal{load(t, "j", build(t, recs...))}, journalquery.Filter{})
		var trailing *journalquery.TrailingFillsError
		if !errors.As(err, &trailing) || trailing.Count != 1 {
			t.Errorf("%s: want one trailing change, got %v", name, err)
		}
	}
}
