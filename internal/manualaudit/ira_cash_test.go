package manualaudit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMomentumManualCashReadingMatchesIRAConfigs keeps the owner's buy-budget
// explanation tied to the shipped D5 choice (ADR 0026, point 2, "Budget").
// Both IRA configs select total cash under owner decision 2026-11-02
// (plan decision D5). The real Traditional IRA is a Cash account (drill
// checklist, correction of 2026-11-29); under plan decision D5 it becomes
// an IRA Margin account before live, and until then IBKR requires settled
// cash, so the step must say a buy funded by unsettled proceeds is refused.
func TestMomentumManualCashReadingMatchesIRAConfigs(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "manual", "momentum.md"))
	if err != nil {
		t.Fatal(err)
	}
	manual := strings.Join(strings.Fields(string(raw)), " ")
	_, budget, ok := strings.Cut(manual, "8. **The buy budget**")
	if !ok {
		t.Fatal("momentum manual lacks buy-budget step 8")
	}
	budget, _, ok = strings.Cut(budget, "9. **Each buy is costed")
	if !ok {
		t.Fatal("momentum manual lacks the end of buy-budget step 8")
	}
	for _, name := range []string{"trad-ira.config", "roth-ira.config.example"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(root, "deploy", "etc", "engines", name))
			if err != nil {
				t.Fatal(err)
			}
			var config struct {
				Execution struct {
					CashRule string `json:"cash_rule"`
				} `json:"execution"`
			}
			if err := json.Unmarshal(raw, &config); err != nil {
				t.Fatal(err)
			}
			if config.Execution.CashRule == "" {
				t.Fatal("IRA config lacks execution.cash_rule")
			}
			want := fmt.Sprintf("`execution.cash_rule` is %#q", config.Execution.CashRule)
			if !strings.Contains(budget, want) {
				t.Errorf("buy-budget step must match %s: missing %q", name, want)
			}
		})
	}
	// Compare words, not line breaks, so rewrapping the step does not fail it.
	flat := strings.Join(strings.Fields(budget), " ")
	for _, want := range []string{
		"`execution.cash_rule` is `total-cash`",
		"owner decision 2026-11-02, plan decision D5",
		"settled and unsettled cash plus the rebalance's realised sale proceeds net of commission",
		"after the sells finish",
		"stays invested as in the backtest",
		"1% cash buffer still applies",
		"The IRA never borrows",
		"if IBKR refuses a buy funded by unsettled proceeds, that is an order refused",
		"The real Traditional IRA is a Cash account today",
		"is to become an IRA Margin account before live, the owner's pending step",
		"a cash account needs settled cash for its stock purchases",
		"until the switch IBKR refuses a buy funded by unsettled proceeds",
		"A paper fill cannot show which type the real account is",
		"two in a row stop the month's buys",
		"never a borrowing",
		"`settled-cash` is the alternative",
		"ADR 0026, point 2",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("buy-budget step lacks %q", want)
		}
	}
}
