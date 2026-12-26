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

// TestTheSummaryListsABoostRetirementWithTheIBKRCheck: a Boost order the log
// retires (execution.order.retired) is not called "send requested": it is
// listed as retired, with the recorded reason and the orderRef check, and
// never as not sent, as a broker listing the summary does not read may have
// named it (ADR 0026, point 2, "Boost", amended 2026-10-22; fail closed,
// AGENTS.md). It is not a refusal.
func TestTheSummaryListsABoostRetirementWithTheIBKRCheck(t *testing.T) {
	for reason, by := range map[string]string{event.OrderRetiredSessionOver: event.OrderRetiredByAdapter, event.OrderRetiredByOwnerReason: "owner"} {
		t.Run(reason, func(t *testing.T) {
			s := newStream(t)
			s.decided(0, 0.98)
			p := sessionOver(s.toSend(0, "tw-a"), day(0).Add(time.Minute))
			p.Reason, p.RetiredBy = reason, by
			s.retired(p)
			got, text := summaryText(t, s, "2024-01-02")
			if want := "tw-a buy 9 SPY limit 101.00: " + boostRetired + " (" + reason + ")\n"; !contains(text, want) {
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
	if _, text := summaryText(t, s, "2024-01-03"); !contains(text, "tw-a buy 9 SPY limit 101.00: "+boostRetired+" (session over)") {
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
	const unsent = "tw-a buy 9 SPY limit 101.00: " + boostRetired + " (session over)\n"
	const contradicted = "tw-a buy 9 SPY limit 101.00: released (send requested) (retired as session over, but IBKR reported on it: check IBKR)\n"
	for name, reportOn := range map[string]func(*stream, event.OrderReleasedPayload, time.Time){
		"submitted": func(s *stream, o event.OrderReleasedPayload, at time.Time) {
			s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack", at,
				event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "7", InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusSubmitted, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at})
		},
		"fill": func(s *stream, o event.OrderReleasedPayload, at time.Time) { s.filled(o, o.Quantity, at) },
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
				if _, text := summaryText(t, s, date); !contains(text, contradicted) || saysRetired(text) {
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
				if got, text := summaryText(t, s, next); len(got.Orders) != 0 || saysRetired(text) {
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
				if _, text := summaryText(t, s, date); saysRetired(text) {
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
	if _, text := summaryText(t, s, "2024-01-02"); !contains(text, boostRetired+" (session over)") {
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

// boostRetired is the summary's and the dashboard's status for a retired
// order of a run that is not Momentum's: the retirement is recorded, but a
// broker listing the summary does not read may have named the order, so the
// line never says it was not sent and asks for the IBKR check by orderRef
// first, as the retirement notice does (fail closed, AGENTS.md;
// docs/manual/alerts-and-dashboard.md, "Reading the figures").
const boostRetired = "retired, may have reached IBKR: check IBKR open orders and executions by orderRef before acting"

// saysRetired reports whether a rendered summary lists any order as retired,
// in either strategy's wording.
func saysRetired(text string) bool { return contains(text, ": retired") }

// TestOnlyMomentumsRetiredOrderIsCalledNeverSent: the status is read with the
// summary's strategy. Momentum's says the order was retired without being
// sent; Boost's, or one whose strategy is not given or not known, says it may
// have reached IBKR and asks for the orderRef check, and never says it was
// not sent (fail closed, AGENTS.md; docs/manual/order-lifecycle.md).
func TestOnlyMomentumsRetiredOrderIsCalledNeverSent(t *testing.T) {
	line := report.OrderLine{ClientOrderID: "tw-a", Side: event.OrderSideBuy, Quantity: 9, InstrumentID: "SPY", LimitPrice: 101,
		Status: report.OrderRetired, Reason: event.OrderRetiredSessionOver}
	for strategy, want := range map[string]string{
		event.TargetWeightStrategyMomentum: "retired without being sent",
		event.TargetWeightStrategyBoost:    boostRetired,
		"":                                 boostRetired,
		"another":                          boostRetired,
	} {
		t.Run(strategy, func(t *testing.T) {
			if got := line.StatusText(strategy); got != want {
				t.Errorf("status %q, want %q", got, want)
			}
			text := report.RenderText(report.Summary{AccountID: "joint", StrategyID: strategy, Date: "2024-01-02", Benchmark: "SPY", Orders: []report.OrderLine{line}})
			if want := "tw-a buy 9 SPY limit 101.00: " + want + " (session over)\n"; !contains(text, want) {
				t.Errorf("summary lacks %q:\n%s", want, text)
			}
			if strategy != event.TargetWeightStrategyMomentum && (contains(text, "without being sent") || contains(text, "never sent")) {
				t.Errorf("a %q summary says the order was not sent:\n%s", strategy, text)
			}
		})
	}
}

// TestARetiredSaleDatedBeforeAnAmbiguousListingKeepsTheCheck: the incident's
// sale X is released, its retirement T applied a day later, and a broker
// listing U that could name it without identifying it comes the day after
// (the operator tool then refuses approval from the log; docs/manual/
// restart.md, "A listing that could name the sale"). T's explicitly dated
// summary lists the sale retired with the orderRef check, never as not sent;
// U's day lists no line for it.
func TestARetiredSaleDatedBeforeAnAmbiguousListingKeepsTheCheck(t *testing.T) {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.retiredUnsent("sale-1", "joint")
	s.unreadableListing(2)
	_, text := summaryText(t, s, "2024-01-03")
	if want := "sale-1 sell 20 SPY limit 95.00: " + boostRetired + " (session over)\n"; !contains(text, want) {
		t.Errorf("T's day lacks %q:\n%s", want, text)
	}
	if contains(text, "without being sent") {
		t.Errorf("T's day says the sale was not sent:\n%s", text)
	}
	if got, text := summaryText(t, s, "2024-01-04"); len(got.Orders) != 0 || saysRetired(text) {
		t.Errorf("U's day lists the sale:\n%s", text)
	}
}

// momentumStream is newStream with a Momentum configuration for the joint
// account, so Summarize reads the log's own strategy as Momentum's.
func momentumStream(t *testing.T) *stream {
	t.Helper()
	s := newStream(t)
	cfg := momentumConfiguration()
	cfg.AccountID = s.accountID()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.out[0].SchemaVersion, s.out[0].Payload = cfg.SchemaVersion(), raw
	return s
}

// TestAMomentumRetirementIsCalledUnsentOnlyWithNoVenueReport: through
// Summarize on a Momentum log, a retirement the engine applied says the order
// was retired without being sent. A venue report the same day that names the
// order, or one that names no order readably and so may be about it, or a
// report the venue made before the retirement, never leaves that wording: the
// lifecycle reading the same log says the order may have reached the venue
// (fail closed, AGENTS.md; docs/manual/order-lifecycle.md).
func TestAMomentumRetirementIsCalledUnsentOnlyWithNoVenueReport(t *testing.T) {
	at := day(0).Add(time.Minute)
	acknowledge := func(s *stream, o event.OrderReleasedPayload, at time.Time) {
		s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack", at,
			event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "7", InstrumentID: o.InstrumentID,
				Side: o.Side, Status: event.OrderLifecycleStatusSubmitted, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at})
	}
	for name, after := range map[string]func(*stream, event.OrderReleasedPayload){
		"a named report after it": func(s *stream, o event.OrderReleasedPayload) { acknowledge(s, o, at.Add(time.Minute)) },
		"an unnamed report after it": func(s *stream, _ event.OrderReleasedPayload) {
			s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "unnamed", at.Add(time.Minute), json.RawMessage(`{"account_id":"joint","client_order_id":7}`))
		},
		"an undecodable fill after it": func(s *stream, _ event.OrderReleasedPayload) {
			s.add(event.FillEventType, event.FillTargetWeightVersion, "unnamed", at.Add(time.Minute), json.RawMessage(`"not an object"`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := momentumStream(t)
			o := s.toSend(0, "tw-a")
			s.retired(sessionOver(o, at))
			after(s, o)
			got, text := summaryText(t, s, "2024-01-02")
			if got.StrategyID != event.TargetWeightStrategyMomentum {
				t.Fatalf("strategy %q, want Momentum's", got.StrategyID)
			}
			if contains(text, "without being sent") || contains(text, "never sent") || !contains(text, "check IBKR") {
				t.Errorf("a Momentum order a venue may have reported on is called unsent:\n%s", text)
			}
		})
	}
	t.Run("acknowledged before its retirement", func(t *testing.T) {
		s := momentumStream(t)
		o := s.toSend(0, "tw-a")
		acknowledge(s, o, at.Add(-30*time.Second))
		s.retired(sessionOver(o, at))
		if _, text := summaryText(t, s, "2024-01-02"); contains(text, "without being sent") || contains(text, "never sent") {
			t.Errorf("an order IBKR acknowledged is called unsent:\n%s", text)
		}
	})
	// An unnamed report counts only from its order's release on: one the
	// log holds from before the release cannot be about it, and one between
	// the release and the retirement may be, so the order is never called
	// unsent (docs/manual/alerts-and-dashboard.md).
	unnamed := func(s *stream, id string, at time.Time) {
		s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, id, at, json.RawMessage(`{"account_id":"joint","client_order_id":7}`))
	}
	t.Run("an unnamed report a day before its release", func(t *testing.T) {
		s := momentumStream(t)
		unnamed(s, "unnamed-before", day(0))
		o := s.toSend(1, "tw-a")
		s.retired(sessionOver(o, day(1).Add(time.Minute)))
		if _, text := summaryText(t, s, "2024-01-03"); !contains(text, "tw-a buy 9 SPY limit 101.00: retired without being sent (session over)\n") {
			t.Errorf("an unnamed report recorded before the release changes the line:\n%s", text)
		}
	})
	t.Run("an unnamed report between its release and its retirement", func(t *testing.T) {
		s := momentumStream(t)
		unnamed(s, "unnamed-before", day(0))
		o := s.toSend(1, "tw-a")
		unnamed(s, "unnamed-after", day(1).Add(30*time.Second))
		s.retired(sessionOver(o, day(1).Add(time.Minute)))
		// This report does not read, so it is unread and the Momentum run
		// refuses the retirement it precedes: the line stays released.
		if _, text := summaryText(t, s, "2024-01-03"); !contains(text, "tw-a buy 9 SPY limit 101.00: released (send requested)\n") || contains(text, "retired") {
			t.Errorf("an unnamed report after the release leaves the order called unsent:\n%s", text)
		}
	})
	// A readable report naming an order never released pages nothing and
	// refuses no retirement, so only the per-order reading of unnamed
	// reports keeps the retired line from certifying non-delivery.
	readable := func(s *stream, id string, at time.Time) {
		s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, id, at,
			event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: "tw-9", OrderID: "9", InstrumentID: "SPY", Side: event.OrderSideBuy,
				Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 101, OccurredAt: at})
	}
	const reportedLine = "tw-a buy 9 SPY limit 101.00: released (send requested) (retired as session over, but IBKR reported on it: check IBKR)\n"
	const unsentLine = "tw-a buy 9 SPY limit 101.00: retired without being sent (session over)\n"
	for name, c := range map[string]struct {
		at   func(release, retire time.Time) time.Time
		want string
	}{
		"a readable unnamed report before its release": {func(release, _ time.Time) time.Time { return release.Add(-time.Minute) }, unsentLine},
		// The Momentum run refuses a retirement after a report that may be
		// about the order (event.OrderReports.Retire), so the line stays
		// released.
		"a readable unnamed report between":              {func(release, _ time.Time) time.Time { return release.Add(30 * time.Second) }, "tw-a buy 9 SPY limit 101.00: released (send requested)\n"},
		"a readable unnamed report after its retirement": {func(_, retire time.Time) time.Time { return retire.Add(time.Minute) }, reportedLine},
	} {
		t.Run(name, func(t *testing.T) {
			s := momentumStream(t)
			release, retire := day(1), day(1).Add(time.Minute)
			at := c.at(release, retire)
			if at.Before(release) {
				readable(s, "unnamed", at)
			}
			o := s.toSend(1, "tw-a")
			if at.After(release) && at.Before(retire) {
				readable(s, "unnamed", at)
			}
			s.retired(sessionOver(o, retire))
			if at.After(retire) {
				readable(s, "unnamed", at)
			}
			if _, text := summaryText(t, s, "2024-01-03"); !contains(text, c.want) {
				t.Errorf("summary lacks %q:\n%s", c.want, text)
			}
		})
	}
	t.Run("an unreadable unnamed report after its retirement", func(t *testing.T) {
		s := momentumStream(t)
		o := s.toSend(1, "tw-a")
		s.retired(sessionOver(o, day(1).Add(time.Minute)))
		unnamed(s, "unnamed-after", day(1).Add(2*time.Minute))
		if _, text := summaryText(t, s, "2024-01-03"); !contains(text, reportedLine) {
			t.Errorf("summary lacks %q:\n%s", reportedLine, text)
		}
	})
	t.Run("no venue report", func(t *testing.T) {
		s := momentumStream(t)
		s.retired(sessionOver(s.toSend(0, "tw-a"), at))
		got, text := summaryText(t, s, "2024-01-02")
		if got.StrategyID != event.TargetWeightStrategyMomentum {
			t.Fatalf("strategy %q, want Momentum's", got.StrategyID)
		}
		if want := "tw-a buy 9 SPY limit 101.00: retired without being sent (session over)\n"; !contains(text, want) {
			t.Errorf("summary lacks %q:\n%s", want, text)
		}
	})
}
