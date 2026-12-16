package report_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// skipped is a trade the order planner sized but could not order, for
// reason (strategy.order.skipped; ADR 0026, point 8).
func (s *stream) skipped(n int, clientID, side, reason string, shares float64) {
	p := event.OrderSkippedPayload{AccountID: "joint", Tag: fmt.Sprintf("targets:%d", n), ClientOrderID: clientID, InstrumentID: "SPY",
		Side: side, Phase: side, Reason: reason, Shares: shares, TargetWeight: 0.98, NetLiquidation: 4000, HeldQuantity: 39, ReferencePrice: 100}
	if reason == event.OrderSkippedScaledBelowOneShare {
		p.Scale = 0.5
	}
	s.add(event.OrderSkippedEventType, event.OrderSkippedSchemaVersion, "skip:"+clientID, day(n), p)
}

// TestTheSummaryListsTheDaysSkippedTrades: a skipped trade is recorded so
// no planned trade disappears silently (ADR 0026, point 8), so the daily
// summary lists each of the day's with its side, the shares the rule asked
// for and its reason. A skip of another day is not the day's.
func TestTheSummaryListsTheDaysSkippedTrades(t *testing.T) {
	s := newStream(t)
	s.skipped(0, "tw-0", event.OrderSideBuy, event.OrderSkippedBelowOneShare, 0.4)
	s.skipped(1, "tw-1", event.OrderSideBuy, event.OrderSkippedScaledBelowOneShare, 0.25)
	s.skipped(1, "tw-2", event.OrderSideSell, event.OrderSkippedHeldByWorkingSells, 3)
	got, err := report.Summarize(s.out, "2024-01-03", "SPY")
	if err != nil {
		t.Fatal(err)
	}
	want := []report.SkippedLine{
		{At: day(1), ClientOrderID: "tw-1", InstrumentID: "SPY", Side: event.OrderSideBuy, Reason: event.OrderSkippedScaledBelowOneShare, Shares: 0.25},
		{At: day(1), ClientOrderID: "tw-2", InstrumentID: "SPY", Side: event.OrderSideSell, Reason: event.OrderSkippedHeldByWorkingSells, Shares: 3},
	}
	if len(got.Skipped) != len(want) {
		t.Fatalf("skipped = %+v, want %+v", got.Skipped, want)
	}
	for i := range want {
		if got.Skipped[i] != want[i] {
			t.Errorf("skipped %d = %+v, want %+v", i, got.Skipped[i], want[i])
		}
	}
	text := report.RenderText(got)
	for _, line := range []string{"Trades skipped:", "tw-1 buy SPY 0.25 shares: scaled-below-one-share", "tw-2 sell SPY 3 shares: held-by-working-sells"} {
		if !contains(text, line) {
			t.Errorf("the summary text does not say %q:\n%s", line, text)
		}
	}
	none, err := report.Summarize(s.out, "2024-01-04", "SPY")
	if err != nil {
		t.Fatal(err)
	}
	if len(none.Skipped) != 0 || contains(report.RenderText(none), "Trades skipped:") {
		t.Errorf("a day with no skipped trade lists %+v", none.Skipped)
	}
}

// TestAnUnreadableSkippedTradeRefusesTheSummary: a skipped trade is a
// decision the engine recorded, so one this build cannot read refuses the
// summary, as any other decision does (ADR 0015).
func TestAnUnreadableSkippedTradeRefusesTheSummary(t *testing.T) {
	s := newStream(t)
	s.skipped(0, "tw-0", event.OrderSideBuy, event.OrderSkippedBelowOneShare, 0.4)
	s.out[len(s.out)-1].Payload = []byte(`{`)
	if _, err := report.Summarize(s.out, "2024-01-02", "SPY"); err == nil {
		t.Fatal("Summarize accepted a corrupt skipped trade")
	}
}

// TestTheSummaryBoundsSkippedSharesDecimals: the recorded shares are the
// planner's unrounded float (ADR 0026, point 8), so a sum such as 0.1+0.2 is
// printed to the schema's six decimals, not as binary noise.
func TestTheSummaryBoundsSkippedSharesDecimals(t *testing.T) {
	a, b := 0.1, 0.2
	text := report.RenderText(report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY",
		Skipped: []report.SkippedLine{{ClientOrderID: "tw-n", InstrumentID: "SPY", Side: event.OrderSideBuy, Reason: event.OrderSkippedBelowOneShare, Shares: a + b}}})
	if !contains(text, "tw-n buy SPY 0.3 shares: below-one-share") || contains(text, "0.30000000000000004") {
		t.Errorf("the summary prints noise:\n%s", text)
	}
}

// TestFractionalSkippedTradeShowsItsMoneyNotZeroShares: a fractional skip
// records requested_value and the increment and leaves shares at nothing
// (ADR 0026, D7-F), so the summary line states the money and the increment.
func TestFractionalSkippedTradeShowsItsMoneyNotZeroShares(t *testing.T) {
	s := report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY",
		Skipped: []report.SkippedLine{{ClientOrderID: "tw-f", InstrumentID: "SPY", Side: event.OrderSideBuy, Reason: event.OrderSkippedBelowIncrement,
			QuantityScale: event.FractionalQuantityScale, RequestedValue: "0.4", FractionalIncrement: "0.01"}}}
	text := report.RenderText(s)
	if want := "tw-f buy SPY value 0.40 (increment 0.01 shares): below-increment"; !contains(text, want) {
		t.Errorf("summary lacks %q:\n%s", want, text)
	}
	if contains(text, "0 shares") {
		t.Errorf("summary shows zero shares:\n%s", text)
	}
}

// TestSummarizeCarriesTheFractionalSkipsMoneyAndIncrement: the summary reads
// the fractional skip's requested value and increment from the record, and
// the whole-share line stays as it was (ADR 0026, D7-F).
func TestSummarizeCarriesTheFractionalSkipsMoneyAndIncrement(t *testing.T) {
	s, _ := iraDay(t)
	for i := range s.out {
		e := &s.out[i]
		switch e.Type {
		case event.TargetWeightConfigurationEventType:
			var p event.TargetWeightConfigurationPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			p.Execution.ShareQuantity, p.Execution.FractionalIncrement = event.ShareQuantityFractional, "0.01"
			e.SchemaVersion = p.SchemaVersion()
			e.Payload, _ = json.Marshal(p)
		case event.AccountSnapshotEventType:
			var p event.AccountCashSnapshotPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			p.QuantityScale = event.FractionalQuantityScale
			p.Positions = []event.AccountPosition{{InstrumentID: "AAA", Quantity: 123456}}
			e.SchemaVersion = p.SchemaVersion()
			e.Payload, _ = json.Marshal(p)
		case event.FillEventType:
			var p event.TargetWeightFillPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			p.QuantityScale, p.Quantity = event.FractionalQuantityScale, 35000
			e.SchemaVersion = p.SchemaVersion()
			e.Payload, _ = json.Marshal(p)
		}
	}
	p := event.OrderSkippedPayload{AccountID: "trad-ira", Tag: "targets:0", ClientOrderID: "tw-f", InstrumentID: "AAA",
		Side: event.OrderSideBuy, Phase: event.OrderSideBuy, Reason: event.OrderSkippedBelowIncrement, TargetWeight: 0.05, NetLiquidation: 100000,
		ReferencePrice: 100, QuantityScale: event.FractionalQuantityScale, RequestedValue: "0.4", FractionalIncrement: "0.01"}
	s.add(event.OrderSkippedEventType, p.SchemaVersion(), "skip:tw-f", day(0).Add(2*time.Hour), p)
	got, err := report.Summarize(s.out, "2024-01-02", "SPY")
	if err != nil || len(got.Skipped) != 1 {
		t.Fatalf("summarize: %v %+v", err, got.Skipped)
	}
	if line := got.Skipped[0]; line.WantedText() != "value 0.40 (increment 0.01 shares)" {
		t.Errorf("wanted text = %q", line.WantedText())
	}
}

// TestScaledFractionalSkipSaysItsMoneyIsBeforeScaling: a scaled-below-increment
// record states the request before the budget scaled it (ADR 0026, D7-F and
// "Scaling"), so the summary line says so.
func TestScaledFractionalSkipSaysItsMoneyIsBeforeScaling(t *testing.T) {
	s := report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY",
		Skipped: []report.SkippedLine{{ClientOrderID: "tw-s", InstrumentID: "SPY", Side: event.OrderSideBuy, Reason: event.OrderSkippedScaledBelowIncrement,
			QuantityScale: event.FractionalQuantityScale, RequestedValue: "1500", FractionalIncrement: "1"}}}
	if want := "tw-s buy SPY value 1500.00 before scaling to the budget (increment 1 share): scaled-below-increment"; !contains(report.RenderText(s), want) {
		t.Errorf("summary lacks %q:\n%s", want, report.RenderText(s))
	}
}
