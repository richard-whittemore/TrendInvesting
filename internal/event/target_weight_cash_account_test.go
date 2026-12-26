package event_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// cashAccountConfiguration is the permitted Cash combination (ADR 0026,
// amendment of 2026-12-25): account type cash with the cash-account rule,
// under D7-F, the only share rule it is accepted with.
func cashAccountConfiguration() event.TargetWeightConfigurationPayload {
	p := validMomentumConfiguration()
	p.Execution.AccountType = event.AccountTypeCash
	p.Execution.CashRule = event.CashRuleCashAccount
	p.Execution.ShareQuantity = event.ShareQuantityFractional
	return p
}

func TestCashAccountConfigAccepted(t *testing.T) {
	p := cashAccountConfiguration()
	if err := p.Validate(); err != nil {
		t.Fatalf("cash + cash-account is the permitted Cash combination: %v", err)
	}
	// Pinned golden: the adapter's engine_config derives the same hash.
	const want = "sha256:d0b22cc5220d16fc067eae73ea4560fba00cffec51ade5c4e27e48af2daad62f"
	if got := event.TargetWeightConfigurationHash(p); got != want {
		t.Errorf("cash-account hash = %s; want %s", got, want)
	}
	raw, err := json.Marshal(p.Execution)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"account_type":"cash"`) {
		t.Errorf("execution encodes no account type: %s", raw)
	}
}

func TestAccountTypeCombinationsRefused(t *testing.T) {
	type P = event.TargetWeightConfigurationPayload
	v := validMomentumConfiguration()
	expectInvalid(t, "unknown account type", v, func(p *P) { p.Execution.AccountType = "portfolio-margin" }, `account type "portfolio-margin"`)
	expectInvalid(t, "cash-account without account type", v, func(p *P) { p.Execution.CashRule = event.CashRuleCashAccount }, `cash rule "cash-account" with account type ""`)
	expectInvalid(t, "cash with total-cash", v, func(p *P) {
		p.Execution.AccountType, p.Execution.CashRule = event.AccountTypeCash, event.CashRuleTotal
	}, `cash rule "total-cash" with account type "cash"`)
	expectInvalid(t, "cash with settled-cash", v, func(p *P) {
		p.Execution.AccountType, p.Execution.CashRule = event.AccountTypeCash, event.CashRuleSettled
	}, `cash rule "settled-cash" with account type "cash"`)
	expectInvalid(t, "margin with cash-account", v, func(p *P) {
		p.Execution.AccountType, p.Execution.CashRule = event.AccountTypeMargin, event.CashRuleCashAccount
	}, `cash rule "cash-account" with account type "margin"`)
	expectInvalid(t, "cash-account with minimum-lot", v, func(p *P) {
		p.Execution.AccountType, p.Execution.CashRule = event.AccountTypeCash, event.CashRuleCashAccount
		p.Execution.ShareQuantity = event.ShareQuantityMinimumLot
	}, `cash rule "cash-account" with share quantity "minimum-lot" is refused: a cash-account configuration is D7-F ("fractional") only`)
	expectInvalid(t, "account type on boost", validTargetWeightConfiguration(), func(p *P) { p.Execution.AccountType = event.AccountTypeMargin }, "no momentum or execution")

	for _, rule := range []string{event.CashRuleTotal, event.CashRuleSettled} {
		for _, accountType := range []string{"", event.AccountTypeMargin} {
			p := validMomentumConfiguration()
			p.Execution.AccountType, p.Execution.CashRule = accountType, rule
			if err := p.Validate(); err != nil {
				t.Errorf("account type %q with %s is permitted: %v", accountType, rule, err)
			}
		}
	}
}

func TestLiveMomentumAccountTypeRefusals(t *testing.T) {
	type P = event.TargetWeightConfigurationPayload
	live := validMomentumConfiguration()
	live.Mode = event.TradingModeLive
	expectInvalid(t, "live without account type", live, func(p *P) {}, "a live momentum configuration names its account type")
	expectInvalid(t, "live cash-account", live, func(p *P) {
		p.Execution.AccountType, p.Execution.CashRule = event.AccountTypeCash, event.CashRuleCashAccount
	}, "until sales the run cannot see are covered")
	margin := live
	margin.Execution.AccountType = event.AccountTypeMargin
	if err := margin.Validate(); err != nil {
		t.Errorf("a live margin IRA with a settled-cash rule is permitted: %v", err)
	}
	paper := cashAccountConfiguration()
	paper.Mode, paper.AccountID = event.TradingModePaper, event.PaperAccountPrefix+"0000000"
	if err := paper.Validate(); err != nil {
		t.Errorf("a paper cash-account configuration is permitted: %v", err)
	}
}

func TestLegacyIRAConfigHashUnchanged(t *testing.T) {
	// ADR 0016: account type enters the hash only when set, so a legacy
	// configuration's identity is byte-identical.
	const want = "sha256:b0a3a1bf3e326d830695020d2727adb223f51e2532586c8f69d785cb0f9b30ba"
	if got := event.TargetWeightConfigurationHash(validMomentumConfiguration()); got != want {
		t.Fatalf("legacy hash = %s; want %s", got, want)
	}
	margin := validMomentumConfiguration()
	margin.Execution.AccountType = event.AccountTypeMargin
	if event.TargetWeightConfigurationHash(margin) == want {
		t.Error("a set account type is omitted from the identity")
	}
	raw, err := json.Marshal(validMomentumConfiguration().Execution)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "account_type") {
		t.Errorf("an absent account type is encoded: %s", raw)
	}
}

func TestUnsettledSaleCreditRoundsUp(t *testing.T) {
	// 3 shares at 10.333 are 30.999 gross: rounded up to 31.00, no
	// commission netted, never below SaleProceeds.
	if got := event.UnsettledSaleCredit(3, 0, 10.333); got != 31 {
		t.Errorf("credit = %v; want 31", got)
	}
	if got, proceeds := event.UnsettledSaleCredit(3, 0, 10.333), event.SaleProceeds(3, 0, 10.333, 1); got < proceeds {
		t.Errorf("credit %v is below the sale's proceeds %v", got, proceeds)
	}
	if got := event.UnsettledSaleCredit(4, 0, 2.5); got != 10 {
		t.Errorf("exact gross credit = %v; want 10", got)
	}
}

func sellFill(at time.Time, quantity int64, price float64) event.TargetWeightFillPayload {
	return event.TargetWeightFillPayload{Side: event.OrderSideSell, Quantity: quantity, Price: price, Commission: 1, FilledAt: at}
}

func TestCashAccountWindowCountsUnsettledProceeds(t *testing.T) {
	asOf := time.Date(2025, time.March, 10, 21, 0, 0, 0, time.UTC)
	edge := asOf.Add(-event.CashAccountSettlementWindow)
	buy := sellFill(asOf.Add(-time.Hour), 100, 100)
	buy.Side = event.OrderSideBuy
	for name, c := range map[string]struct {
		fill event.TargetWeightFillPayload
		want float64
	}{
		"inside":          {sellFill(asOf.Add(-time.Hour), 2, 10), 20},
		"at the as-of":    {sellFill(asOf, 2, 10), 20},
		"window boundary": {sellFill(edge, 2, 10), 20},
		"before window":   {sellFill(edge.Add(-time.Nanosecond), 2, 10), 0},
		"a buy":           {buy, 0},
	} {
		if got := event.UnsettledSaleProceeds([]event.TargetWeightFillPayload{c.fill}, asOf); got != c.want {
			t.Errorf("%s: U = %v; want %v", name, got, c.want)
		}
	}
	if event.CashAccountSettlementWindow != 7*24*time.Hour {
		t.Errorf("window = %s; want 7 calendar days", event.CashAccountSettlementWindow)
	}
}

func TestCashAccountUndatableFillCountsUnsettled(t *testing.T) {
	asOf := time.Date(2025, time.March, 10, 21, 0, 0, 0, time.UTC)
	fills := []event.TargetWeightFillPayload{sellFill(time.Time{}, 1, 10), sellFill(asOf.Add(time.Hour), 1, 5)}
	if got := event.UnsettledSaleProceeds(fills, asOf); got != 15 {
		t.Errorf("U = %v; want 15: an undated or after-as-of sale counts as unsettled", got)
	}
}

func TestCashAccountSkipReasonsValidate(t *testing.T) {
	for _, reason := range []string{event.OrderSkippedCashAccountSold, event.OrderSkippedNegativeCash} {
		p := event.OrderSkippedPayload{
			AccountID: "ira-traditional", Tag: "t", ClientOrderID: "t-buy", InstrumentID: "AAA",
			Side: event.OrderSideBuy, Phase: event.OrderSideBuy, Reason: reason, Shares: 12,
			TargetWeight: 0.1, NetLiquidation: 1000, ReferencePrice: 10,
		}
		if err := p.Validate(); err != nil {
			t.Errorf("%s: a whole planned buy skipped is valid: %v", reason, err)
		}
		p.Side, p.Phase = event.OrderSideSell, event.OrderSideSell
		if p.Validate() == nil {
			t.Errorf("%s: a sell is never held back by the cash-account rule", reason)
		}
	}
}
