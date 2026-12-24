package report_test

import (
	"encoding/json"
	"fmt"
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
		"named by a fill the engine refuses": func(s *stream, o event.OrderReleasedPayload) {
			s.add(event.FillEventType, 99, "refused", at, map[string]any{"client_order_id": o.ClientOrderID})
			s.retired(sessionOver(o, at.Add(time.Minute)))
		},
		"after a status report naming no order": func(s *stream, o event.OrderReleasedPayload) {
			s.add(event.OrderLifecycleEventType, 99, "refused", at, map[string]any{})
			s.retired(sessionOver(o, at.Add(time.Minute)))
		},
		"after a status report on an order never released": func(s *stream, o event.OrderReleasedPayload) {
			s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "stray", at,
				event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: "tw-", OrderID: "7", InstrumentID: o.InstrumentID,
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

// TestAnOrderIBKRReportedOnAfterItsRetirementIsNeverCalledUnsent: a venue's
// report on a retired order proves the retirement wrong (the engine refuses
// the report, and the reporter pages it as unread), so the line must not say
// the order was not sent. The day the retirement is recorded says both facts;
// a report of a later day is that day's, and never changes it.
func TestAnOrderIBKRReportedOnAfterItsRetirementIsNeverCalledUnsent(t *testing.T) {
	const unsent = "tw-a buy 9 SPY limit 101.00: retired without being sent (session over)\n"
	const contradicted = "tw-a buy 9 SPY limit 101.00: released (send requested) (retired as session over, but IBKR reported on it: check IBKR)\n"
	for name, reportOn := range map[string]func(*stream, event.OrderReleasedPayload, time.Time){
		"submitted": func(s *stream, o event.OrderReleasedPayload, at time.Time) {
			s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack", at,
				event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "7", InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusSubmitted, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at})
		},
		"fill": func(s *stream, o event.OrderReleasedPayload, at time.Time) { s.filled(o, o.Quantity, at) },
		"fill with a repeated ID": func(s *stream, _ event.OrderReleasedPayload, at time.Time) {
			s.add(event.FillEventType, event.FillTargetWeightVersion, "fill", at,
				json.RawMessage(`{"client_order_id":"tw-a","client_order_id":"other"}`))
		},
		"status with a repeated ID": func(s *stream, _ event.OrderReleasedPayload, at time.Time) {
			s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack", at,
				json.RawMessage(`{"client_order_id":"tw-a","CLIENT_ORDER_ID":"other"}`))
		},
		"status without a readable ID": func(s *stream, _ event.OrderReleasedPayload, at time.Time) {
			s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack", at,
				json.RawMessage(`{"status":"submitted"}`))
		},
		"fill with a mis-cased ID": func(s *stream, _ event.OrderReleasedPayload, at time.Time) {
			s.add(event.FillEventType, event.FillTargetWeightVersion, "fill", at,
				json.RawMessage(`{"CLIENT_ORDER_ID":"other"}`))
		},
		// The Boost fill rule refuses it, and it still names the order.
		"fill past the order's quantity": func(s *stream, o event.OrderReleasedPayload, at time.Time) { s.filled(o, o.Quantity+1, at) },
	} {
		for _, retiredOn := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s, retired on day %d", name, retiredOn), func(t *testing.T) {
				at := day(retiredOn).Add(time.Minute)
				date, next := at.Format(time.DateOnly), at.AddDate(0, 0, 1).Format(time.DateOnly)
				start := func() (*stream, event.OrderReleasedPayload) {
					s := newStream(t)
					s.decided(0, 0.98)
					o := s.toSend(0, "tw-a")
					s.retired(sessionOver(o, at))
					return s, o
				}
				s, o := start()
				reportOn(s, o, at.Add(time.Minute))
				if _, text := summaryText(t, s, date); !contains(text, contradicted) || contains(text, "without being sent") {
					t.Errorf("summary lacks %q:\n%s", contradicted, text)
				}
				if _, text := summaryText(t, s, next); contains(text, "tw-a") {
					t.Errorf("the next day lists the order:\n%s", text)
				}
				s, o = start()
				reportOn(s, o, at.AddDate(0, 0, 1))
				if _, text := summaryText(t, s, date); !contains(text, unsent) {
					t.Errorf("a report of a later day changed the day:\n%s", text)
				}
				if got, text := summaryText(t, s, next); len(got.Orders) != 0 || contains(text, "without being sent") {
					t.Errorf("the next day's summary:\n%s", text)
				}
			})
		}
	}
}

func (s *stream) filled(o event.OrderReleasedPayload, quantity int64, at time.Time) {
	s.add(event.FillEventType, event.FillTargetWeightVersion, "fill", at, event.TargetWeightFillPayload{FillID: "f1", AccountID: o.AccountID,
		ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side, Quantity: quantity, Price: 100, FilledAt: at})
}

// TestARecordOutOfPlaceNeverRefusesARetirementsSummary: the log keeps inputs
// the engine refused, so a report at a dry-run engine's synthetic version that
// came as an input, or a past release that does not read, must not silence
// the day's summary. The order is then not said to be unsent (fail closed).
func TestARecordOutOfPlaceNeverRefusesARetirementsSummary(t *testing.T) {
	for name, spoil := range map[string]func(*stream, event.OrderReleasedPayload){
		"synthetic report as an input": func(s *stream, o event.OrderReleasedPayload) {
			s.add(event.OrderLifecycleEventType, event.OrderLifecycleSyntheticVersion, "synthetic", day(1), map[string]any{"client_order_id": o.ClientOrderID})
		},
		"unreadable past release": func(s *stream, _ event.OrderReleasedPayload) { s.out[len(s.out)-1].SchemaVersion = 99 },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.decided(0, 0.98)
			o := s.toSend(0, "tw-a")
			spoil(s, o)
			s.retired(sessionOver(o, day(1).Add(time.Minute)))
			for _, date := range []string{"2024-01-03", "2024-01-04"} {
				if _, text := summaryText(t, s, date); contains(text, "without being sent") {
					t.Errorf("%s says the order was not sent:\n%s", date, text)
				}
			}
		})
	}
}

// TestARetirementRecordedAgainIsListedOnce: the engine reads an order's first
// retirement and refuses a second, so a copy recorded on a later day under
// another input ID does not list the order again.
func TestARetirementRecordedAgainIsListedOnce(t *testing.T) {
	s := newStream(t)
	s.decided(0, 0.98)
	p := sessionOver(s.toSend(0, "tw-a"), day(0).Add(time.Minute))
	s.retired(p)
	s.add(event.OrderRetiredEventType, p.SchemaVersion(), "retired again", day(1), p)
	if _, text := summaryText(t, s, "2024-01-02"); !contains(text, "retired without being sent (session over)") {
		t.Errorf("the day it was retired:\n%s", text)
	}
	if got, _ := summaryText(t, s, "2024-01-03"); len(got.Orders) != 0 {
		t.Errorf("the later copy lists %+v", got.Orders)
	}
}

// TestADryRunOrderIsNeverRetired: a dry-run sends nothing, so the engine
// refuses a retirement of its order (ADR 0026, point 3, "Mode"), and the
// line keeps saying it was released and not sent.
func TestADryRunOrderIsNeverRetired(t *testing.T) {
	s := newStream(t)
	s.decided(0, 0.98)
	o := releasedOrder("tw-a", event.TradingModeDryRun)
	o.Tag = "targets:0"
	s.add(event.OrderReleasedEventType, o.SchemaVersion(), "release", day(0), o)
	s.retired(sessionOver(o, day(0).Add(time.Minute)))
	if _, text := summaryText(t, s, "2024-01-02"); !contains(text, "tw-a buy 9 SPY limit 101.00: released (not sent)\n") {
		t.Errorf("summary:\n%s", text)
	}
}
