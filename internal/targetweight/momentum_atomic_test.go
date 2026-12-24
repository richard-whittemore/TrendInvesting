package targetweight_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// A replay of just the accepted prefix gives an independent copy of every
// book, including the pending decision and nested adjusted closes (ADR 0017).
func checkMomentumRefusal(t *testing.T, cfg event.TargetWeightConfigurationPayload, inputs []event.Envelope, want string, runs int) {
	t.Helper()
	fresh := func() (*targetweight.Handler, *replay.Engine) {
		t.Helper()
		h, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: closeOf("2025-01-02")})
		if err != nil {
			t.Fatal(err)
		}
		e, err := replay.New(h)
		if err != nil {
			t.Fatal(err)
		}
		return h, e
	}
	before, prefix := fresh()
	if _, err := prefix.Run(t.Context(), inputs[:len(inputs)-1]); err != nil {
		t.Fatal(err)
	}
	live, engine := fresh()
	for _, in := range inputs[:len(inputs)-1] {
		if _, err := engine.Apply(t.Context(), in); err != nil {
			t.Fatal(err)
		}
	}
	out, err := engine.Apply(t.Context(), inputs[len(inputs)-1])
	if len(out) != 0 || err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %d decisions and %v, want only refusal containing %q", len(out), err, want)
	}
	if !reflect.DeepEqual(live, before) {
		t.Error("refusal changed the handler from the accepted prefix")
	}
	for i := range runs {
		h, e := fresh()
		decisions, replayErr := e.Run(t.Context(), inputs)
		if len(decisions) != 0 || replayErr == nil || replayErr.Error() != err.Error() {
			t.Fatalf("replay %d: got %d decisions and %v, want only %v", i, len(decisions), replayErr, err)
		}
		if !reflect.DeepEqual(h, before) {
			t.Fatalf("replay %d changed the handler from the accepted prefix", i)
		}
	}
}

func TestMomentumAtomicRefusal(t *testing.T) {
	const base, jan30, jan31, feb3, feb4 = "2024-12-31", "2025-01-30", "2025-01-31", "2025-02-03", "2025-02-04"
	cfg := momentumConfiguration()
	cfg.Momentum.UniverseInput = event.UniverseInputCompact
	fixture := func(t *testing.T, cfg event.TargetWeightConfigurationPayload) (historyFixture, []event.Envelope) {
		f := historyFixture{t: t, s: &stream{hash: event.TargetWeightConfigurationHash(cfg)}}
		return f, []event.Envelope{
			f.s.envelope(t, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", closeOf("2025-01-02"), cfg),
			calendarInput(t, f.s, "calendar", jan30, jan31, feb3, feb4),
		}
	}
	t.Run("multiple mismatches while a decision awaits histories", func(t *testing.T) {
		f, inputs := fixture(t, cfg)
		inputs = append(inputs, f.universe(jan30), f.bar("SPY", jan30, 50), f.close(jan30, "SPY"), f.retract(jan31),
			f.history("AAA", jan30, base, event.SessionClose{Session: jan30, Close: 20}),
			f.bar("CCC", feb4, 30), f.bar("AAA", feb3, 20), f.bar("BBB", feb4, 10), f.close(feb3, "AAA", "BBB", "CCC"))
		checkMomentumRefusal(t, cfg, inputs, fmt.Sprintf("bar %s for BBB is not the session %s being closed", closeOf(feb4), closeOf(feb3)), 100)
	})
	t.Run("last ranked history conflicts with the closing bar", func(t *testing.T) {
		f, inputs := fixture(t, cfg)
		inputs = append(inputs, f.bar("SPY", jan30, 50), f.close(jan30, "SPY"),
			f.universe(jan31), f.bar("BBB", jan31, 10),
			f.history("AAA", jan31, base, close31(20)),
			f.history("BBB", jan31, base, event.SessionClose{Session: jan30, Close: 9}, close31(11)), f.close(jan31, "BBB"))
		checkMomentumRefusal(t, cfg, inputs, "the close history for BBB gives 11 on 2025-01-31, but the run holds 10", 1)
	})
	t.Run("last pending history conflicts after retraction", func(t *testing.T) {
		f, inputs := fixture(t, cfg)
		inputs = append(inputs, f.universe(jan30), f.bar("BBB", jan30, 10), f.close(jan30, "BBB"), f.retract(jan31),
			f.history("AAA", jan30, base, event.SessionClose{Session: jan30, Close: 20}),
			f.history("BBB", jan30, base, event.SessionClose{Session: jan30, Close: 11}))
		checkMomentumRefusal(t, cfg, inputs, "the close history for BBB gives 11 on 2025-01-30, but the run holds 10", 1)
	})
	t.Run("decision refuses after valid bars and histories", func(t *testing.T) {
		old := cfg
		old.Glide.Birth = "1915-01"
		f, inputs := fixture(t, old)
		inputs = append(inputs, f.bar("AAA", jan30, 19), f.close(jan30, "AAA"),
			f.universe(jan31), f.bar("SPY", jan31, 50),
			f.history("AAA", jan31, base, close31(20)), f.history("BBB", jan31, base, close31(10)), f.close(jan31, "SPY"))
		checkMomentumRefusal(t, old, inputs, "implies an age of 1321 months", 1)
	})
}

// A failed buy phase must discard even the sell releases and synthetic
// reports made earlier in the same decision (ADR 0017, ADR 0026 point 3).
func TestMomentumRefusalAfterSellRelease(t *testing.T) {
	for _, tc := range []struct {
		name, close, retract, trigger string
		compact                       bool
	}{
		{"decision session", "2025-01-31", "", event.SessionClosedEventType, true},
		{"last pending history", "2025-01-30", "2025-01-31", event.CloseHistoryEventType, true},
		{"late retraction", "2025-01-30", "2025-01-31", event.SessionRetractedEventType, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := dryRun(event.TradingModeDryRun)
			opts.compact, opts.stopAfter, opts.lateRetract = tc.compact, tc.close, tc.retract
			run := simulateMomentum(t, opts)
			last := run.inputs[len(run.inputs)-1]
			orders := released(t, run.decisions)
			if last.Type != tc.trigger || len(orders) == 0 || orders[0].Side != event.OrderSideSell {
				t.Fatalf("setup: expected %s to release a sell, got %s and %+v", tc.trigger, last.Type, orders)
			}
			var cfg event.TargetWeightConfigurationPayload
			decode(t, run.inputs[0], &cfg)
			prefix := func() *targetweight.Handler {
				t.Helper()
				h, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: closeOf(momentumCalendar()[0])})
				if err != nil {
					t.Fatal(err)
				}
				for _, in := range run.inputs[:len(run.inputs)-1] {
					mustApply(t, h, in)
				}
				return h
			}
			before, live := prefix(), prefix()
			targetweight.CheckMomentumBuyFailure(t, live, before, last)
			if !reflect.DeepEqual(live, before) {
				t.Error("refusal changed the handler from the accepted prefix")
			}
			requireSameDecisions(t, run.decisions, mustApply(t, live, last))
			if !reflect.DeepEqual(live, run.handler) {
				t.Error("retry left different books from a clean run")
			}
		})
	}
}
