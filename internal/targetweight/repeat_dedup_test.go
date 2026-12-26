package targetweight_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// fillRedeliveries are the fill counted delivered again under a fresh
// envelope ID at the next eligible sequence, its fill ID unchanged: the
// same execution, and a conflicting one (another commission). Each comes
// clean and with its commission stated twice. In the repeated forms the
// payload's own commission is the last copy, so a last-wins reader would take
// the repeated same execution as an idempotent redelivery and the repeated
// conflicting one as an ordinary reused-fill-ID refusal (ADR 0019, "Explained
// means"; ADR 0027, "How it is read").
func fillRedeliveries(t *testing.T, counted event.Envelope) (same, sameRepeated, conflict, conflictRepeated event.Envelope, cause string) {
	t.Helper()
	var p event.TargetWeightFillPayload
	decode(t, counted, &p)
	at := counted.EventTime.Add(time.Minute)
	next := func(p event.TargetWeightFillPayload) event.Envelope {
		s := &stream{hash: counted.ConfigurationHash, sequence: counted.Sequence}
		return s.envelope(t, counted.Type, counted.SchemaVersion, "redelivered:"+counted.ID, at, p)
	}
	commission := func(v float64) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return `"commission":` + string(raw)
	}
	other := p
	other.Commission += 0.25
	same, conflict = next(p), next(other)
	sameRepeated = withExtension(same, commission(other.Commission))
	conflictRepeated = withExtension(conflict, commission(p.Commission))
	return same, sameRepeated, conflict, conflictRepeated, counted.Type + ` payload: key "commission" is stated more than once, at commission`
}

// assertBooksUnchanged checks that h holds the books of twin, a handler fed
// the same inputs and nothing after them: every released order's fills,
// quantity filled and commissions, and a momentum run's budget (ADR 0026,
// point 2, "Budget").
func assertBooksUnchanged(t *testing.T, h, twin *targetweight.Handler, orders []event.OrderReleasedPayload, momentum bool) {
	t.Helper()
	if !targetweight.SameBooksBesideNames(h, twin) {
		t.Error("the books differ from the twin's fed nothing after the counted fill")
	}
	if !momentum {
		return
	}
	for _, o := range orders {
		was, _ := twin.MomentumOrder(o.ClientOrderID)
		now, _ := h.MomentumOrder(o.ClientOrderID)
		if now.Filled != was.Filled || !reflect.DeepEqual(now.Fills, was.Fills) {
			t.Errorf("order %s: filled %d, fills %+v; want %d, %+v as the twin's", o.ClientOrderID, now.Filled, now.Fills, was.Filled, was.Fills)
		}
	}
	if got, want := h.MomentumBudget(), twin.MomentumBudget(); want == nil || !reflect.DeepEqual(got, want) {
		t.Errorf("budget %+v, want %+v as the twin's", got, want)
	}
}

// countedFill is a run, Boost in paper mode or Momentum, whose last input is
// a fill it counted: the inputs, the instant it decides from, the orders it
// released and whether it is a momentum run.
type countedFill struct {
	inputs   []event.Envelope
	from     time.Time
	orders   []event.OrderReleasedPayload
	momentum bool
}

// countedFills are a Boost paper run that counted a late fill, with a
// commission, on an order no venue had named, and a Momentum run that
// counted the fill ending its rebalance's last working sell.
func countedFills(t *testing.T) map[string]countedFill {
	t.Helper()
	closes := flippingCloses()[:20]
	r := paperRun(t, options{closes: closes, hold: heldFrom(2), unsent: []int{16}})
	got := paperReleasedBy(t, r.decisions, 16)
	if len(got) != 1 {
		t.Fatalf("setup: session 16 releases %+v, want one order", got)
	}
	o, at := got[0], sessionEnd(len(closes)-1).Add(time.Hour)
	f := (&account{}).fill(o, "fill:late", o.Quantity, o.LimitPrice, at)
	f.Commission = 0.5
	s := &stream{hash: r.hash, sequence: uint64(len(r.inputs))}
	boost := append(append([]event.Envelope{}, r.inputs...), s.envelope(t, event.FillEventType, event.FillTargetWeightVersion, "fill:late", at, f))

	before, in, from := finalSell(t, event.FillEventType)
	momentum := append(append([]event.Envelope{}, before...), in)
	_, decisions := prefixHandler(t, momentum, from)
	return map[string]countedFill{
		"boost":    {boost, sessionEnd(0), released(t, r.decisions), false},
		"momentum": {momentum, from, released(t, decisions), true},
	}
}

// TestARepeatedKeyOnAFreshRedeliveryOfACountedFillStopsTheRun: a fill the
// run counted, delivered again under a fresh envelope ID at the next
// eligible sequence with its commission stated twice, is refused for the
// repeated key before the fill-ID check reads it, whether its last copy is
// the same execution (read clean, an idempotent redelivery) or a conflicting
// one (read clean, the ordinary reused-fill-ID refusal): one stopping mark,
// the repeated key's, and the books of a twin fed nothing after the counted
// fill. Clean controls: the same execution without the repeat is an
// idempotent redelivery, nothing marked or counted twice; the conflicting one
// without it is the ordinary reused-fill-ID refusal, one mark, the run not
// stopped (ADR 0019, "Explained means"; ADR 0027, "How it is read"; ADR
// 0026, point 2, "Budget"; fail closed, AGENTS.md). Naming the orders a
// refused report may be about is pinned elsewhere, not here.
func TestARepeatedKeyOnAFreshRedeliveryOfACountedFillStopsTheRun(t *testing.T) {
	for strategy, c := range countedFills(t) {
		counted := c.inputs[len(c.inputs)-1]
		var p event.TargetWeightFillPayload
		decode(t, counted, &p)
		uncounted, _ := prefixHandler(t, c.inputs[:len(c.inputs)-1], c.from)
		twin, _ := prefixHandler(t, c.inputs, c.from)
		if targetweight.SameBooksBesideNames(uncounted, twin) {
			t.Fatalf("setup: %s did not count fill %s", strategy, p.FillID)
		}
		same, sameRepeated, conflict, conflictRepeated, cause := fillRedeliveries(t, counted)

		t.Run(strategy+"/same execution, repeated", func(t *testing.T) {
			h, _ := prefixHandler(t, c.inputs, c.from)
			out, err := h.Apply(t.Context(), sameRepeated)
			assertStoppingRefusal(t, sameRepeated, out, err, cause)
			assertBooksUnchanged(t, h, twin, c.orders, c.momentum)
		})
		t.Run(strategy+"/conflicting execution, repeated", func(t *testing.T) {
			h, _ := prefixHandler(t, c.inputs, c.from)
			out, err := h.Apply(t.Context(), conflictRepeated)
			assertStoppingRefusal(t, conflictRepeated, out, err, cause)
			if strings.Contains(err.Error(), "different execution") {
				t.Errorf("refusal %q names the conflict, want the repeated key's alone", err)
			}
			assertBooksUnchanged(t, h, twin, c.orders, c.momentum)
		})
		t.Run(strategy+"/same execution, clean control", func(t *testing.T) {
			h, _ := prefixHandler(t, c.inputs, c.from)
			out, err := h.Apply(t.Context(), same)
			if err != nil {
				t.Fatalf("clean redelivery: %v, want an idempotent redelivery", err)
			}
			for _, e := range out {
				if e.Type == event.InputRefusedEventType {
					t.Errorf("clean redelivery recorded %s, want no refusal", e.ID)
				}
			}
			assertBooksUnchanged(t, h, twin, c.orders, c.momentum)
		})
		t.Run(strategy+"/conflicting execution, clean control", func(t *testing.T) {
			h, _ := prefixHandler(t, c.inputs, c.from)
			out, err := h.Apply(t.Context(), conflict)
			want := "fill id " + p.FillID + " is reused for a different execution"
			if c.momentum {
				want = "reuses fill id " + p.FillID + " for a different execution"
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("clean conflict: %v, want the reused-fill-ID refusal %q", err, want)
			}
			var failed *event.ProcessingFailedError
			if errors.As(err, &failed) && failed.Refused {
				t.Errorf("clean conflict: %v stops the run, want the ordinary refusal with the run active", err)
			}
			if got := refusalOf(t, out); got.InputID != conflict.ID || got.Reason != err.Error() {
				t.Errorf("mark %+v, want the conflicting fill and the refusal's text", got)
			}
			assertBooksUnchanged(t, h, twin, c.orders, c.momentum)
		})
	}
}
