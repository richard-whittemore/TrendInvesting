package targetweight_test

import (
	"bytes"
	"context"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"testing"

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
