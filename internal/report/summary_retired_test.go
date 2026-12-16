package report_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// toSend records the release, on session n, of a paper order to be sent under
// that session's Boost decision.
func (s *stream) toSend(n int, clientID string) event.OrderReleasedPayload {
	o := releasedOrder(clientID, event.TradingModePaper)
	o.Tag = "targets:" + string(rune('0'+n))
	s.add(event.OrderReleasedEventType, o.SchemaVersion(), "release:"+clientID, day(n), o)
	return o
}

// sessionOver is the adapter's retirement of o, its session over, at.
func sessionOver(o event.OrderReleasedPayload, at time.Time) event.OrderRetiredPayload {
	return event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
		Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver,
		Detail: "its session is over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
}

func (s *stream) retired(p event.OrderRetiredPayload) {
	s.add(event.OrderRetiredEventType, p.SchemaVersion(), "retired:"+p.ClientOrderID, p.RetiredAt, p)
}

func summaryText(t *testing.T, s *stream, date string) (summary report.Summary, text string) {
	t.Helper()
	got, err := report.Summarize(s.out, date, "SPY")
	if err != nil {
		t.Fatal(err)
	}
	return got, report.RenderText(got)
}

// TestTheSummarySaysARetiredOrderWasNeverSent: an order retired as never
// sent (execution.order.retired) reached no venue, so the summary does not
// call it "send requested": it says it was retired, and the recorded reason
// (ADR 0026, point 2, "Boost", amended 2026-10-22). It is not a refusal.
func TestTheSummarySaysARetiredOrderWasNeverSent(t *testing.T) {
	for reason, by := range map[string]string{event.OrderRetiredSessionOver: event.OrderRetiredByAdapter, event.OrderRetiredByOwnerReason: "owner"} {
		t.Run(reason, func(t *testing.T) {
			s := newStream(t)
			s.decided(0, 0.98)
			p := sessionOver(s.toSend(0, "tw-a"), day(0).Add(time.Minute))
			p.Reason, p.RetiredBy = reason, by
			s.retired(p)
			got, text := summaryText(t, s, "2024-01-02")
			if want := "tw-a buy 9 SPY limit 101.00: retired without being sent (" + reason + ")\n"; !contains(text, want) {
				t.Errorf("summary lacks %q:\n%s", want, text)
			}
			if len(got.Orders) != 1 || got.Refusals != 0 || got.RejectedInputs != 0 {
				t.Errorf("orders %+v, refusals %d, rejected inputs %d, want one order and neither count", got.Orders, got.Refusals, got.RejectedInputs)
			}
		})
	}
}

// TestAnIRAsFractionalRetiredOrderIsReadAtItsOwnVersion: a retirement in
// fractional shares (version 2; ADR 0026, D7-F) is read as a whole-share one.
func TestAnIRAsFractionalRetiredOrderIsReadAtItsOwnVersion(t *testing.T) {
	s := newIRAStream(t)
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(s.out[0].Payload, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Execution.ShareQuantity, cfg.Execution.FractionalIncrement = event.ShareQuantityFractional, "0.0001"
	s.out[0].SchemaVersion = cfg.SchemaVersion()
	s.out[0].Payload, _ = json.Marshal(cfg)
	o := releasedOrder("tw-a", event.TradingModePaper)
	o.AccountID, o.Quantity, o.QuantityScale = cfg.AccountID, 72500, event.FractionalQuantityScale
	at := monthEnd(1)
	s.add(event.OrderReleasedEventType, o.SchemaVersion(), "release", at, o)
	s.retired(sessionOver(o, at.Add(time.Minute)))
	if _, text := summaryText(t, s, at.Format(time.DateOnly)); !contains(text, "tw-a buy 7.25 SPY limit 101.00: retired without being sent (session over)") {
		t.Errorf("summary:\n%s", text)
	}
}

// TestARetirementOnALaterDayIsListedOnTheDayItIsRecorded: orders and fills
// are those of the date they are recorded on, and events after a date never
// change its summary. So the release day keeps saying "send requested", and
// the day the retirement is recorded lists the order as retired.
func TestARetirementOnALaterDayIsListedOnTheDayItIsRecorded(t *testing.T) {
	s := newStream(t)
	s.decided(0, 0.98)
	o := s.toSend(0, "tw-a")
	before, err := report.Summarize(s.out, "2024-01-02", "SPY")
	if err != nil {
		t.Fatal(err)
	}
	s.retired(sessionOver(o, day(1)))
	if _, text := summaryText(t, s, "2024-01-02"); text != report.RenderText(before) || !contains(text, "released (send requested)") {
		t.Errorf("a later retirement changed the release day's summary:\n%s", text)
	}
	if _, text := summaryText(t, s, "2024-01-03"); !contains(text, "tw-a buy 9 SPY limit 101.00: retired without being sent (session over)") {
		t.Errorf("the day it is recorded does not list it:\n%s", text)
	}
	if got, _ := summaryText(t, s, "2024-01-04"); len(got.Orders) != 0 {
		t.Errorf("the day after lists %+v", got.Orders)
	}
}

// TestARetirementTheSummaryCannotReadIsCountedAndRetiresNothing: the
// retirement is an input, so one at an unknown version or that fails
// validation is counted as not read, as an unreadable fill is, and the order
// keeps its released status (ADR 0015).
func TestARetirementTheSummaryCannotReadIsCountedAndRetiresNothing(t *testing.T) {
	for name, spoil := range map[string]func(*event.Envelope){
		"unknown version": func(e *event.Envelope) { e.SchemaVersion = event.OrderRetiredFractionalVersion + 1 },
		"invalid": func(e *event.Envelope) {
			e.Payload = []byte(strings.Replace(string(e.Payload), "session over", "lost", 1))
		},
		"not an object": func(e *event.Envelope) { e.Payload = []byte(`1`) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.decided(0, 0.98)
			s.retired(sessionOver(s.toSend(0, "tw-a"), day(0).Add(time.Minute)))
			spoil(&s.out[len(s.out)-1])
			got, text := summaryText(t, s, "2024-01-02")
			if got.RejectedInputs != 1 || !contains(text, "tw-a buy 9 SPY limit 101.00: released (send requested)\n") {
				t.Errorf("rejected inputs %d, want 1 and the order still released:\n%s", got.RejectedInputs, text)
			}
			if next, _ := summaryText(t, s, "2024-01-03"); next.RejectedInputs != 0 {
				t.Errorf("another day counts it: %d", next.RejectedInputs)
			}
		})
	}
}

// TestARetirementTheEngineRefusesNeverSaysAnOrderWasNotSent: the log keeps a
// retirement the engine refused. One of an order IBKR had already reported
// on, or that does not describe the order released, proves nothing: the order
// may be working, so the summary keeps "send requested" (OrderLifecycles).
func TestARetirementTheEngineRefusesNeverSaysAnOrderWasNotSent(t *testing.T) {
	at := day(0).Add(time.Minute)
	for name, add := range map[string]func(*stream, event.OrderReleasedPayload){
		"already at IBKR": func(s *stream, o event.OrderReleasedPayload) {
			s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack", at,
				event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "7", InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusSubmitted, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at})
			s.retired(sessionOver(o, at.Add(time.Minute)))
		},
		"another quantity": func(s *stream, o event.OrderReleasedPayload) {
			o.Quantity++
			s.retired(sessionOver(o, at))
		},
		"an order never released": func(s *stream, o event.OrderReleasedPayload) {
			o.ClientOrderID = "tw-z"
			s.retired(sessionOver(o, at))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.decided(0, 0.98)
			add(s, s.toSend(0, "tw-a"))
			got, text := summaryText(t, s, "2024-01-02")
			if len(got.Orders) != 1 || !contains(text, "tw-a buy 9 SPY limit 101.00: released (send requested)\n") {
				t.Errorf("orders %+v, want tw-a alone, still released:\n%s", got.Orders, text)
			}
		})
	}
}
