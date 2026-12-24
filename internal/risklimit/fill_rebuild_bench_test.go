package risklimit_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// BenchmarkObserveFillManyPartialFills applies n partial fills of one
// released buy, each reported before the one made just before it, so every
// fill moves the cents of the fills already booked (ADR 0019, amended
// 2026-12-02).
func BenchmarkObserveFillManyPartialFills(b *testing.B) {
	for _, n := range []int{50, 200, 500} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				g, err := risklimit.NewGate("joint", limits(), event.TradingModeDryRun, 30*time.Minute)
				if err != nil {
					b.Fatal(err)
				}
				g.RecordDecision(tag)
				buy := order(event.OrderSideBuy, int64(n), 0)
				book := bookOf(buy)
				book.At = at
				out, err := g.Check(book, []risklimit.Order{buy})
				if err != nil || len(out) != 1 || out[0].Released == nil {
					b.Fatalf("the buy is not released: %+v, %v", out, err)
				}
				b.StartTimer()
				for i := range n {
					if err := g.ObserveFill(event.TargetWeightFillPayload{
						AccountID: "joint", ClientOrderID: "tw-buy", FillID: fmt.Sprintf("exec-%d", i), InstrumentID: "SPY",
						Side: event.OrderSideBuy, Quantity: 1, Price: 1, Commission: 0.0049, FilledAt: at.Add(time.Duration(n-i) * time.Second),
					}); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
