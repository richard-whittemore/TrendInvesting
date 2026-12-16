package targetweight_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// translated moves every arrival by the same amount, so every interval
// between consecutive arrivals survives.
func translated(int) time.Duration { return 37 * time.Minute }

// rescheduled moves each arrival by a growing, uneven amount. Every interval
// between consecutive arrivals changes and their order does not, so a handler
// that reads the time elapsed between events decides differently. translated
// cannot show that.
func rescheduled(index int) time.Duration {
	offset := 37 * time.Minute
	for k := 0; k <= index; k++ {
		offset += time.Duration(k%7+1) * time.Second
	}
	return offset
}

// arriving is inputs with each RecordedAt moved by shift and nothing else
// changed.
func arriving(inputs []event.Envelope, shift func(int) time.Duration) []event.Envelope {
	out := make([]event.Envelope, len(inputs))
	for i, in := range inputs {
		in.RecordedAt = in.RecordedAt.Add(shift(i))
		out[i] = in
	}
	return out
}

// withoutArrival is decisions with RecordedAt cleared: the one field a
// handler copies from the input that caused the decision.
func withoutArrival(decisions []event.Envelope) []event.Envelope {
	out := make([]event.Envelope, len(decisions))
	for i, d := range decisions {
		d.RecordedAt = time.Time{}
		out[i] = d
	}
	return out
}

func runInputs(t *testing.T, handler replay.Handler, inputs []event.Envelope) []event.Envelope {
	t.Helper()
	engine, err := replay.New(handler)
	if err != nil {
		t.Fatal(err)
	}
	decisions, err := engine.Run(context.Background(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if len(decisions) == 0 {
		t.Fatal("the stream produced no decisions, so comparing them shows nothing")
	}
	return decisions
}

// described prints an envelope replay.Equivalent may report as missing.
func described(e *event.Envelope) string {
	if e == nil {
		return "no decision"
	}
	return fmt.Sprintf("%+v payload %s", *e, e.Payload)
}

// TestDecisionsDoNotDependOnArrivalTimes: the same inputs, recorded as
// arriving at other times, give the same decisions in every field but
// RecordedAt, for both live rules. A decision depends only on the ordered
// event stream and the configuration (.greptile/rules.md), so a wall-clock
// reading that leaked into one shows here.
func TestDecisionsDoNotDependOnArrivalTimes(t *testing.T) {
	for name, c := range map[string]struct {
		inputs     []event.Envelope
		cfg        event.TargetWeightConfigurationPayload
		decideFrom time.Time
	}{
		"boost":    {simulate(t, options{}).inputs, testConfiguration(), sessionEnd(0)},
		"momentum": {simulateMomentum(t, momentumOptions{}).inputs, momentumConfiguration(), closeOf("2025-01-02")},
	} {
		t.Run(name, func(t *testing.T) {
			decide := func(inputs []event.Envelope) []event.Envelope {
				handler, err := targetweight.New(strategyVersion, c.cfg, targetweight.Options{DecideFrom: c.decideFrom})
				if err != nil {
					t.Fatal(err)
				}
				return runInputs(t, handler, inputs)
			}
			want := decide(c.inputs)
			if len(ofType(want, event.OrderReleasedEventType)) == 0 {
				t.Fatal("the stream released no order, so it does not exercise sizing or the limits")
			}
			moved := arriving(c.inputs, rescheduled)
			got := decide(moved)
			if d := replay.Equivalent(withoutArrival(want), withoutArrival(got)); d != nil {
				t.Fatalf("decision %d depends on when its inputs arrived:\nwant %s\ngot  %s", d.Index, described(d.Want), described(d.Got))
			}
			arrival := map[string]time.Time{}
			for _, in := range moved {
				arrival[in.ID] = in.RecordedAt
			}
			for _, d := range got {
				if at, ok := arrival[d.CausationID]; !ok || !d.RecordedAt.Equal(at) {
					t.Fatalf("decision %s is recorded at %s, want its causing input's arrival %s", d.ID, d.RecordedAt, at)
				}
			}
		})
	}
}

// intervalLeak is a deliberately wrong handler: what it emits holds the time
// elapsed since the input before it arrived.
type intervalLeak struct{ previous time.Time }

func (h *intervalLeak) Apply(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
	var elapsed time.Duration
	if !h.previous.IsZero() {
		elapsed = in.RecordedAt.Sub(h.previous)
	}
	h.previous = in.RecordedAt
	payload := json.RawMessage(fmt.Sprintf(`{"elapsed_ns":%d}`, elapsed))
	return []event.Envelope{{
		ID: "leak-" + in.ID, Type: "test.leaked",
		EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: 1,
		EventTime: in.EventTime, RecordedAt: in.RecordedAt, Source: "leaking-fixture",
		StrategyVersion: in.StrategyVersion, ConfigurationHash: in.ConfigurationHash,
		PayloadHash: event.HashPayload(payload), Payload: payload,
	}}, nil
}

// TestTheArrivalTimeComparisonCatchesAnIntervalLeak is the test for the test:
// the comparison above finds a handler that leaks the time between arrivals,
// and finds it only because the arrivals are rescheduled unevenly.
func TestTheArrivalTimeComparisonCatchesAnIntervalLeak(t *testing.T) {
	inputs := simulate(t, options{}).inputs
	diverges := func(shift func(int) time.Duration) bool {
		want := runInputs(t, &intervalLeak{}, inputs)
		got := runInputs(t, &intervalLeak{}, arriving(inputs, shift))
		return replay.Equivalent(withoutArrival(want), withoutArrival(got)) != nil
	}
	if !diverges(rescheduled) {
		t.Error("the rescheduled stream did not catch a handler that leaks the time between arrivals")
	}
	if diverges(translated) {
		t.Error("a uniform shift caught the leak, so the uneven schedule's reason no longer holds")
	}
}
