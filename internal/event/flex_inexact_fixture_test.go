package event_test

import (
	"os"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// The adapter's fresh-run cash check must refuse the same synthetic interest
// posting as the engine (ADR 0019, zero tolerance for unexplained cash).
func TestFlexCostsRefusesInexactInterest(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("testdata/flex-inexact-costs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	records, err := event.DecodeFlexCosts(raw)
	if records != nil || err == nil || !strings.Contains(err.Error(), "amount differs in value from the decoded float64's shortest round-trip decimal") {
		t.Fatalf("DecodeFlexCosts = %+v, %v; want no records and an inexact amount error", records, err)
	}
}
