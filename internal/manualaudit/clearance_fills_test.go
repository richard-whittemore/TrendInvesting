package manualaudit

import (
	"os"
	"strings"
	"testing"
)

// An order's end is judged from its own accepted fills, never from every
// report on its stock and side: two orders can share both, and the engine
// can refuse a report (docs/manual/engine.md, "A venue report the engine
// refuses").
func TestClearanceRuleCountsOnlyTheOrdersOwnAcceptedFills(t *testing.T) {
	raw, err := os.ReadFile("../../docs/manual/ibkr-adapter.md")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(string(raw)), " ")
	_, rule, found := strings.Cut(text, "**Every other order of the rebalance must first have its end in the engine's log.**")
	if !found {
		t.Fatal("ibkr-adapter.md lacks the clearance rule")
	}
	rule, _, _ = strings.Cut(rule, "After `--never-sent`")
	if strings.Contains(rule, "rows for that stock and side") {
		t.Error("the clearance rule still adds up every fill on the stock and side")
	}
	for _, want := range []string{"`client_order_id`", "`fill_id`", "`accepted`", "`refused`", "`not recorded`"} {
		if !strings.Contains(rule, want) {
			t.Errorf("the clearance rule does not name %s", want)
		}
	}
}
