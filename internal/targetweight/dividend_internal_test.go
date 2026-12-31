package targetweight

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A dormant posting cannot need the gate, even for a correction (ADR 0019).
func TestDividendRefusalNeverConsultsTheGate(t *testing.T) {
	b, _ := boostOpening(t, false)
	m, _ := momentumOpening(t, momentumOpeningConfig(), false)
	for _, h := range []*Handler{b, m} {
		h.gate = nil
		p := event.DividendPayload{Posting: "dividend", Symbol: "AAA", Amount: 123.45, Currency: "USD", AsOf: refusalAt, TransactionID: "T-1001"}
		for _, suffix := range []string{"", ":restated:1"} {
			in := reportOf(t, h, "ibkr-flex:T-1001"+suffix, event.DividendEventType, 1, p)
			in.Source = event.FlexSource
			if out, err := h.Apply(t.Context(), in); len(out) != 0 || err == nil || !strings.Contains(err.Error(), "strictly decoded") {
				t.Fatalf("%v: %v", out, err)
			}
			p.Amount = 0
		}
	}
}
