package targetweight_test

import (
	"bytes"
	"context"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"math"
	"math/big"
	"strconv"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// wholeFractional configures the simulated IRA under D7-F with an increment
// of one share (ADR 0026, D7-F): the venue reports in ten-thousandths of a
// share.
func wholeFractional(c *event.TargetWeightConfigurationPayload) {
	c.Execution.ShareQuantity, c.Execution.FractionalIncrement = event.ShareQuantityFractional, "1"
}

// cashAccount configures the simulated IRA as a Cash-type account under the
// cash-account rule (ADR 0026, amendment of 2026-12-25), under D7-F, the
// only share rule the configuration accepts with it. The account and prices
// are synthetic.
func cashAccount(c *event.TargetWeightConfigurationPayload) {
	c.Execution.AccountType, c.Execution.CashRule = event.AccountTypeCash, event.CashRuleCashAccount
	wholeFractional(c)
}

// cashAccountRules lists the share rules a cash-account test runs under:
// D7-F only, since validation refuses cash-account with D7-L (ADR 0026,
// note of 2026-12-26, "cash-account is D7-F only").
var cashAccountRules = []struct {
	name   string
	mutate func(*event.TargetWeightConfigurationPayload)
	scale  int64 // the quantity scale the run's orders and skips carry
}{{"D7-F", cashAccount, event.FractionalQuantityScale}}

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
	for _, rule := range cashAccountRules {
		for name, opts := range map[string]momentumOptions{
			"sells fill":           {mutate: rule.mutate},
			"a sell partly fills":  {mutate: rule.mutate, partial: map[string]int64{"AAA": 10}},
			"the sells all cancel": {mutate: rule.mutate, partial: map[string]int64{"AAA": 0, "CCC": 0}},
		} {
			t.Run(rule.name+"/"+name, func(t *testing.T) {
				r := simulateMomentum(t, opts)
				var phases []string
				for _, o := range released(t, r.decisions) {
					phases = append(phases, o.Side+" "+o.InstrumentID)
					if o.QuantityScale != rule.scale {
						t.Errorf("%s %s released at scale %d, want %d", o.Side, o.InstrumentID, o.QuantityScale, rule.scale)
					}
				}
				// January holds only cash and buys at once; February sells AAA
				// and CCC and plans no buy phase: BBB and IEF stay cash.
				if want := []string{"buy AAA", "buy CCC", "sell AAA", "sell CCC"}; !equalStrings(phases, want) {
					t.Fatalf("released %v, want %v", phases, want)
				}
				var skipped []string
				for _, p := range skippedBy(t, r.decisions, event.OrderSkippedCashAccountSold) {
					skipped = append(skipped, p.InstrumentID)
					if p.QuantityScale != rule.scale {
						t.Errorf("skip of %s at scale %d, want %d", p.InstrumentID, p.QuantityScale, rule.scale)
					}
				}
				if want := []string{"BBB", "IEF"}; !equalStrings(skipped, want) {
					t.Errorf("skipped cash-account-sold %v, want %v", skipped, want)
				}
			})
		}
	}
}

func TestCashAccountBuyOnlyMonthPlansAsSettledCash(t *testing.T) {
	// No sale has filled before January's decision: U is zero, and the
	// budget is the same cash the settled-cash rule reads.
	settled := released(t, simulateMomentum(t, momentumOptions{mutate: wholeFractional}).decisions)[:2]
	cash := released(t, simulateMomentum(t, momentumOptions{mutate: cashAccount}).decisions)[:2]
	for i := range cash {
		if cash[i].InstrumentID != settled[i].InstrumentID || cash[i].Quantity != settled[i].Quantity ||
			cash[i].Figures.CashAvailable != settled[i].Figures.CashAvailable {
			t.Errorf("buy %d: %+v; settled-cash released %+v", i, cash[i], settled[i])
		}
	}
}

func TestCashAccountNegativeCashPlansNoBuy(t *testing.T) {
	for _, rule := range cashAccountRules {
		t.Run(rule.name, func(t *testing.T) {
			r := simulateMomentum(t, momentumOptions{mutate: rule.mutate, withdraw: map[string]float64{"2025-02-27": 5000}})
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
		})
	}
}

func TestCashAccountRunReplays(t *testing.T) {
	// ADR 0026, point 5: the skips and the budget come only from journalled
	// inputs, so a replay of the run's inputs derives the same decisions.
	for _, rule := range cashAccountRules {
		t.Run(rule.name, func(t *testing.T) {
			r := simulateMomentum(t, momentumOptions{mutate: rule.mutate})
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
			rule.mutate(&cfg)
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
		})
	}
}

// TestCashAccountBudgetExcludesUnsettledProceeds: after the run's sells
// fill, a snapshot as of the earliest sell fill plus the engine's settlement
// window is budgeted from total cash less every sell fill's gross rounded up
// to the cent, capped by settled cash when the snapshot reads it (a cent
// either side of the cap), and a snapshot a nanosecond past the latest sell
// fill's window from total cash (ADR 0026, amendment of 2026-12-25, "Budget"
// and "Settlement window"). It reads the window from the engine, so it does
// not pin the ADR's 7 days or bracket a fill just inside and just outside
// them; TestCashAccountBudgetAcrossSellingMonths writes the 7 days itself.
// Figures are synthetic.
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
		if f.QuantityScale > 0 {
			gross.Quo(gross, new(big.Rat).SetInt64(f.QuantityScale))
		}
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

// grossCeilCents is a sell fill's gross rounded up to the cent, its price
// read as the decimal it prints as, as UnsettledSaleCredit reads it.
func grossCeilCents(f event.TargetWeightFillPayload) float64 {
	price, _ := new(big.Rat).SetString(strconv.FormatFloat(f.Price, 'f', -1, 64))
	gross := new(big.Rat).Mul(new(big.Rat).SetInt64(f.Quantity), price)
	if f.QuantityScale > 0 {
		gross.Quo(gross, new(big.Rat).SetInt64(f.QuantityScale))
	}
	cents := new(big.Rat).Mul(gross, big.NewRat(100, 1))
	c := new(big.Int).Quo(cents.Num(), cents.Denom())
	if new(big.Rat).SetInt(c).Cmp(cents) < 0 {
		c.Add(c, big.NewInt(1))
	}
	v, _ := new(big.Rat).SetFrac(c, big.NewInt(100)).Float64()
	return v
}

// TestCashAccountBudgetAcrossSellingMonths: January's decision sells FFF and
// February's sells AAA, each skipping its buy phase; a buy-only decision on
// 2025-03-04, the month's last session on this calendar, is budgeted from
// total cash less only February's sale proceeds, which filled the day before
// and sit inside the settlement window. January's, which filled on 2025-02-03,
// are older than the window and count as cash (ADR 0026, amendment of
// 2026-12-25, "Budget" and "Settlement window"). The window is the ADR's 7
// calendar days, written here rather than read from the engine, so a wrong
// window length fails the test. It runs under each share rule. Holdings and
// prices are synthetic.
func TestCashAccountBudgetAcrossSellingMonths(t *testing.T) {
	for _, rule := range cashAccountRules {
		t.Run(rule.name, func(t *testing.T) { budgetAcrossSellingMonths(t, rule.mutate, rule.scale) })
	}
}

func budgetAcrossSellingMonths(t *testing.T, mutate func(*event.TargetWeightConfigurationPayload), scale int64) {
	const march = "2025-03-04"
	// The settlement window of ADR 0026, amendment of 2026-12-25,
	// "Settlement window": 7 calendar days.
	const window = 7 * 24 * time.Hour
	r := simulateMomentum(t, momentumOptions{
		mutate: mutate, held: map[string]int64{"AAA": 60, "FFF": 50},
		// April's first session follows 2025-03-04, so March closes there.
		extraSessions: []string{"2025-04-01"},
	})
	asOf := closeOf(march)
	var inside, outside float64
	var sold []string
	for _, e := range ofType(r.venue, event.FillEventType) {
		var f event.TargetWeightFillPayload
		decode(t, e, &f)
		if f.Side != event.OrderSideSell {
			continue
		}
		if f.QuantityScale != scale {
			t.Fatalf("%s sell fill at scale %d, want %d", f.InstrumentID, f.QuantityScale, scale)
		}
		sold = append(sold, f.FilledAt.Format(time.DateOnly)+" "+f.InstrumentID)
		// January's fill is older than the window at the decision,
		// February's inside it.
		switch age := asOf.Sub(f.FilledAt); f.FilledAt.Format(time.DateOnly) {
		case "2025-02-03":
			if age <= window {
				t.Fatalf("January's fill is %v before the decision, want more than %v", age, window)
			}
			outside += grossCeilCents(f)
		case "2025-03-03":
			if age >= window {
				t.Fatalf("February's fill is %v before the decision, want less than %v", age, window)
			}
			inside += grossCeilCents(f)
		}
	}
	if want := []string{"2025-02-03 FFF", "2025-03-03 AAA"}; !equalStrings(sold, want) {
		t.Fatalf("sell fills %v, want %v", sold, want)
	}
	if inside <= 0 || outside <= 0 {
		t.Fatalf("proceeds inside the window %.4f, outside %.4f; want both positive", inside, outside)
	}
	var total float64
	for _, e := range r.inputs {
		if e.ID == "snapshot:"+march {
			var s event.AccountCashSnapshotPayload
			decode(t, e, &s)
			total = s.TotalCash
		}
	}
	if total <= 0 {
		t.Fatalf("no positive snapshot on %s", march)
	}
	var buys []event.OrderReleasedPayload
	for _, o := range released(t, r.decisions) {
		if o.Tag == "targets-decided:"+iraAccount+":"+asOf.Format(time.RFC3339) {
			if o.Side != event.OrderSideBuy {
				t.Fatalf("the %s decision released a %s of %s; want buys only", march, o.Side, o.InstrumentID)
			}
			buys = append(buys, o)
		}
	}
	if len(buys) == 0 {
		t.Fatalf("the %s decision released no buy", march)
	}
	if got, want := buys[0].Figures.CashAvailable, total-inside; math.Abs(got-want) > 1e-6 {
		t.Errorf("first %s buy cash available %.4f, want total %.4f less February's proceeds %.4f = %.4f (January's %.4f counted)",
			march, got, total, inside, want, outside)
	}
}
