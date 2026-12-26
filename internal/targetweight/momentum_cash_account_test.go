package targetweight_test

import (
	"bytes"
	"context"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// cashAccount configures the simulated IRA as a Cash-type account under the
// cash-account rule (ADR 0026, amendment of 2026-12-25). The account and
// prices are synthetic.
func cashAccount(c *event.TargetWeightConfigurationPayload) {
	c.Execution.AccountType, c.Execution.CashRule = event.AccountTypeCash, event.CashRuleCashAccount
}

func skippedBy(t *testing.T, es []event.Envelope, reason string) []event.OrderSkippedPayload {
	t.Helper()
	var out []event.OrderSkippedPayload
	for _, e := range ofType(es, event.OrderSkippedEventType) {
		var p event.OrderSkippedPayload
		decode(t, e, &p)
		if p.Reason == reason {
			out = append(out, p)
		}
	}
	return out
}

func TestCashAccountSellingMonthBuysNothing(t *testing.T) {
	for name, opts := range map[string]momentumOptions{
		"sells fill":           {mutate: cashAccount},
		"a sell partly fills":  {mutate: cashAccount, partial: map[string]int64{"AAA": 10}},
		"the sells all cancel": {mutate: cashAccount, partial: map[string]int64{"AAA": 0, "CCC": 0}},
	} {
		t.Run(name, func(t *testing.T) {
			r := simulateMomentum(t, opts)
			var phases []string
			for _, o := range released(t, r.decisions) {
				phases = append(phases, o.Side+" "+o.InstrumentID)
			}
			// January holds only cash and buys at once; February sells AAA
			// and CCC and plans no buy phase: BBB and IEF stay cash.
			if want := []string{"buy AAA", "buy CCC", "sell AAA", "sell CCC"}; !equalStrings(phases, want) {
				t.Fatalf("released %v, want %v", phases, want)
			}
			var skipped []string
			for _, p := range skippedBy(t, r.decisions, event.OrderSkippedCashAccountSold) {
				skipped = append(skipped, p.InstrumentID)
			}
			if want := []string{"BBB", "IEF"}; !equalStrings(skipped, want) {
				t.Errorf("skipped cash-account-sold %v, want %v", skipped, want)
			}
		})
	}
}

func TestCashAccountBuyOnlyMonthPlansAsSettledCash(t *testing.T) {
	// No sale has filled before January's decision: U is zero, and the
	// budget is the same cash the settled-cash rule reads.
	settled := released(t, simulateMomentum(t, momentumOptions{}).decisions)[:2]
	cash := released(t, simulateMomentum(t, momentumOptions{mutate: cashAccount}).decisions)[:2]
	for i := range cash {
		if cash[i].InstrumentID != settled[i].InstrumentID || cash[i].Quantity != settled[i].Quantity ||
			cash[i].Figures.CashAvailable != settled[i].Figures.CashAvailable {
			t.Errorf("buy %d: %+v; settled-cash released %+v", i, cash[i], settled[i])
		}
	}
}

func TestCashAccountNegativeCashPlansNoBuy(t *testing.T) {
	r := simulateMomentum(t, momentumOptions{mutate: cashAccount, withdraw: map[string]float64{"2025-02-27": 5000}})
	if got := skippedBy(t, r.decisions, event.OrderSkippedNegativeCash); len(got) == 0 {
		t.Fatal("a negative cash snapshot planned buys or recorded no negative-cash skip")
	}
	sells := 0
	for _, o := range released(t, r.decisions) {
		if o.Side == event.OrderSideBuy && o.Tag != released(t, r.decisions)[0].Tag {
			t.Errorf("buy %s released from a negative cash snapshot", o.InstrumentID)
		}
		if o.Side == event.OrderSideSell {
			sells++
		}
	}
	if sells != 2 {
		t.Errorf("%d sells released; the cash-account rule never holds a sell back", sells)
	}
}

func TestCashAccountRunReplays(t *testing.T) {
	// ADR 0026, point 5: the skips and the budget come only from journalled
	// inputs, so a replay of the run's inputs derives the same decisions.
	r := simulateMomentum(t, momentumOptions{mutate: cashAccount})
	header, err := r.recorder.Header(r.hash, strategyVersion)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := journal.Write(&buf, header, r.entries); err != nil {
		t.Fatal(err)
	}
	_, records, err := journal.Read(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	inputs, decisions, err := journal.Split(records)
	if err != nil {
		t.Fatal(err)
	}
	cfg := momentumConfiguration()
	cashAccount(&cfg)
	handler, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: closeOf("2025-01-02")})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := replay.New(handler)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := engine.Run(context.Background(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if d := replay.Equivalent(decisions, replayed); d != nil {
		t.Fatalf("replay diverged: %+v", d)
	}
}

// TestCashAccountBudgetExcludesUnsettledProceeds: after February's sells
// fill, a buy-only decision inside the settlement window is budgeted from
// total cash less the fills' gross rounded up to the cent, capped by settled
// cash when the snapshot reads it, and from total cash once the window has
// passed (ADR 0026, amendment of 2026-12-25, "Budget" and "Settlement
// window"). Figures are synthetic.
func TestCashAccountBudgetExcludesUnsettledProceeds(t *testing.T) {
	r := simulateMomentum(t, momentumOptions{mutate: cashAccount})
	var first, last time.Time
	u := new(big.Rat)
	for _, e := range ofType(r.venue, event.FillEventType) {
		var f event.TargetWeightFillPayload
		decode(t, e, &f)
		if f.Side != event.OrderSideSell {
			continue
		}
		gross := new(big.Rat).Mul(new(big.Rat).SetInt64(f.Quantity), new(big.Rat).SetFloat64(f.Price))
		cents := new(big.Rat).Mul(gross, big.NewRat(100, 1))
		c := new(big.Int).Quo(cents.Num(), cents.Denom())
		if new(big.Rat).SetInt(c).Cmp(cents) < 0 {
			c.Add(c, big.NewInt(1))
		}
		u.Add(u, new(big.Rat).SetFrac(c, big.NewInt(100)))
		if first.IsZero() || f.FilledAt.Before(first) {
			first = f.FilledAt
		}
		if f.FilledAt.After(last) {
			last = f.FilledAt
		}
	}
	unsettled, _ := u.Float64()
	if unsettled <= 0 {
		t.Fatal("the run journalled no sell fill")
	}
	const total = 100000.0
	within := first.Add(event.CashAccountSettlementWindow)
	if got := r.handler.MomentumBudgetCash(event.AccountCashSnapshotPayload{TotalCash: total, AsOf: within}); math.Abs(got-(total-unsettled)) > 1e-6 {
		t.Errorf("budget inside the window %.4f, want total less U %.4f", got, total-unsettled)
	}
	// Exact fit against one cent short: settled cash a cent below total
	// less U caps the budget; a cent above leaves total less U.
	for _, d := range []float64{-0.01, 0.01} {
		settled := total - unsettled + d
		want := min(total-unsettled, settled)
		got := r.handler.MomentumBudgetCash(event.AccountCashSnapshotPayload{TotalCash: total, SettledCash: &settled, AsOf: within})
		if math.Abs(got-want) > 1e-6 {
			t.Errorf("settled %.4f: budget %.4f, want %.4f", settled, got, want)
		}
	}
	after := last.Add(event.CashAccountSettlementWindow + time.Nanosecond)
	if got := r.handler.MomentumBudgetCash(event.AccountCashSnapshotPayload{TotalCash: total, AsOf: after}); got != total {
		t.Errorf("budget a nanosecond past the window %.4f, want total %.4f", got, total)
	}
}
