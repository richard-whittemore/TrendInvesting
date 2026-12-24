package report_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// marginAlarm records a change of the margin-cushion alarm's level, as the
// target-weight handler journals it (risk.margin.alarm).
func (s *stream) marginAlarm(n int, id, level string) {
	p := event.MarginAlarmPayload{AccountID: "joint", SnapshotID: "broker:" + id, AsOf: day(n), Level: level, Cause: event.MarginAlarmCauseRatio,
		ExcessLiquidity: 1200, NetLiquidation: 4000, Ratio: 0.3, ReadingSet: true, LastReadingAt: day(n), LastReadingSet: true,
		Warning: 0.4, Urgent: 0.2, StaleMinutes: 30, Detail: "excess liquidity 30% of net liquidation"}
	switch level {
	case event.MarginAlarmUrgent:
		p.ExcessLiquidity, p.Ratio = 400, 0.1
	case event.MarginAlarmClear:
		p.ExcessLiquidity, p.Ratio = 2000, 0.5
	}
	s.add(event.MarginAlarmEventType, event.MarginAlarmSchemaVersion, "alarm:"+id, day(n), p)
}

// salePlanned is a sale back to 98% of net liquidation: holding 60 SPY at
// 100 with 4000 net liquidation keeps ceil(0.98 x 4000 / 100) = 40 and
// sells 20 (event.SaleFigures).
func (s *stream) salePlanned(n int, clientID string) {
	s.add(event.OrderPlannedEventType, event.OrderPlannedSafetyVersion, "plan:"+clientID, day(n),
		event.OrderPlannedPayload{AccountID: "joint", Tag: "alarm:u", ClientOrderID: clientID, InstrumentID: "SPY",
			Side: event.OrderSideSell, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, Quantity: 20, LimitPrice: 95,
			TargetWeight: 0.98, NetLiquidation: 4000, HeldQuantity: 60, ReferencePrice: 100, PriceBand: 0.05,
			Sale: event.SaleFigures{Kind: event.SaleKindUrgent, Trigger: event.SaleTriggerMarginUrgent, SnapshotID: "broker:u",
				KeepShares: 40, ToTarget: 20, WithinHolding: 60, NeverBelow: 20}})
}

// saleReleased is the gate's release of a sale for sending in paper (send true)
// or journalled only in dry-run.
func (s *stream) saleReleased(n int, clientID string, send bool) {
	mode := event.TradingModePaper
	if !send {
		mode = event.TradingModeDryRun
	}
	s.add(event.OrderReleasedEventType, event.OrderReleasedSafetyVersion, "release:"+clientID, day(n),
		event.OrderReleasedPayload{AccountID: "joint", PlanID: "plan:" + clientID, Tag: "alarm:u", ClientOrderID: clientID,
			InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95, Mode: mode, Send: send,
			Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, ExposureBefore: 1.5, ExposureAfter: 0.98,
				OrderFraction: 0.5, OrdersInDecision: 1, RiskReducing: true, BrokerSet: true, BrokerHolding: 60}})
}

// twFill is one execution of a target-weight order (execution.fill v5).
func (s *stream) twFill(n int, id, clientID string, quantity int64) {
	s.add(event.FillEventType, event.FillTargetWeightVersion, id, day(n),
		event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: clientID, FillID: id, InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: quantity, Price: 96, Commission: 1, FilledAt: day(n)})
}

// lifecycle is the venue's report on a sale (execution.order.lifecycle v2).
func (s *stream) lifecycle(n int, id, clientID, status string) {
	s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, id, day(n),
		event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: clientID, OrderID: "ib-1", InstrumentID: "SPY",
			Side: event.OrderSideSell, Status: status, Quantity: 20, LimitPrice: 95, OccurredAt: day(n), Message: "venue says " + status})
}

// saleWithheld is a sale back to 98% the gate did not plan, for reason.
func (s *stream) saleWithheld(n int, clientID, reason string) {
	s.add(event.SaleWithheldEventType, event.SaleWithheldSchemaVersion, fmt.Sprintf("sale-withheld:%s:%s", clientID, reason), day(n),
		event.SaleWithheldPayload{AccountID: "joint", Tag: "alarm:u", ClientOrderID: clientID, InstrumentID: "SPY",
			Kind: event.SaleKindUrgent, Trigger: event.SaleTriggerMarginUrgent, Reason: reason, Detail: "why: " + reason, SnapshotID: "broker:u"})
}

func alertsOf(t *testing.T, s *stream) []report.Alert {
	t.Helper()
	instance := "boost"
	_, strategy, err := report.AccountOf(s.out)
	if err != nil {
		t.Fatal(err)
	}
	if strategy == event.TargetWeightStrategyMomentum {
		instance = iraInstance
	}
	got, err := report.Alerts(s.out, instance)
	if err != nil {
		t.Fatal(err)
	}
	fromLog, _, err := report.JournalAlerts(s.out, entriesOf(s), instance)
	if err != nil {
		t.Fatal(err)
	}
	compareSaleAlerts(t, got, fromLog)
	return got
}

// Compare only the sale notices. The journal also pages unread inputs.
func compareSaleAlerts(t *testing.T, envelopes, fromLog []report.Alert) {
	t.Helper()
	for _, kind := range []report.Kind{report.KindSaleSent, report.KindSaleFilled, report.KindSaleFailed, report.KindSaleByHand} {
		if a, b := ofKind(envelopes, kind), ofKind(fromLog, kind); !slices.Equal(a, b) {
			t.Errorf("%s from Alerts = %+v, from JournalAlerts = %+v", kind, a, b)
		}
	}
}

// A late Boost execution still counts after an accepted cancellation
// (docs/manual/order-lifecycle.md, "What it does").
func TestBoostSaleLateFillAfterCancellation(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(2, "late", "sale", 20)
	got := alertsOf(t, s)
	if len(got) != 3 || got[1].Kind != report.KindSaleFailed || got[2].Kind != report.KindSaleFilled || !strings.Contains(got[2].Body, "the sale is complete") {
		t.Errorf("want release, failure and late fill, got %+v", got)
	}
}

// The cancellation stays in the journal, but the page must include late
// executions the engine accepted (docs/manual/alerts-and-dashboard.md,
// "What triggers an alert").
func TestFailedSaleReflectsAcceptedLateFills(t *testing.T) {
	for _, tc := range []struct {
		name string
		late int64
		want string
	}{
		{"partial", 3, "8 of 20 filled"},
		{"complete", 15, "20 of 20 filled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 5)
			s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
			s.twFill(3, "late", "sale", tc.late)

			got := alertsOf(t, s)
			if len(got) != 4 || got[2].Kind != report.KindSaleFailed || got[2].Key != "sale-failed:sale@joint" ||
				!got[2].At.Equal(day(2)) || !strings.Contains(got[2].Body, "canceled") || got[3].Kind != report.KindSaleFilled {
				t.Fatalf("want cancellation followed by late execution, got %+v", got)
			}
			body := got[2].Body
			if !strings.Contains(body, "The engine counted "+tc.want) || strings.Contains(body, "15 unfilled") ||
				strings.Contains(body, "may have counted more") {
				t.Errorf("want %s on cancellation page, got %s", tc.want, body)
			}
			if tc.name == "partial" {
				if !strings.Contains(body, "12 unfilled in the log") || !strings.Contains(body, "recalculate from IBKR") {
					t.Error("missing updated cross-check or IBKR recalculation")
				}
			} else {
				phone := report.WhatToDoAbout(got[2])
				if !strings.Contains(body, "the sale is complete") || strings.Contains(body, "by hand") || strings.Contains(body, "unfilled") {
					t.Error("completed sale still has outstanding shares or hand-sale advice")
				}
				if !strings.Contains(got[2].Title, "complete") || !strings.Contains(phone, "Check IBKR") || strings.Contains(phone, "hand sale") {
					t.Errorf("phone still suggests a failed sale: %s, %s", got[2].Title, phone)
				}
			}
		})
	}
}

// A fill the engine refused that names the sale and fits its remainder is
// evidence those shares may have sold: it counts nothing, and the page
// withholds the remainder (docs/manual/alerts-and-dashboard.md, "What
// triggers an alert"). The envelope-only path cannot judge the mark, so it
// treats the marked fill as undecided and never reads the sale complete.
func TestFailedSaleDoubtsMarkedLateFill(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(2, "late", "sale", 5)
	s.twFill(3, "refused", "sale", 15)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:refused", day(3),
		event.InputRefusedPayload{InputID: "refused", InputType: event.FillEventType, Reason: markedReason})
	got := alertsOf(t, s)
	failed := ofKind(got, report.KindSaleFailed)
	if len(failed) != 1 || len(ofKind(got, report.KindSaleFilled)) != 1 {
		t.Fatalf("want one cancellation and only the 5 accepted shares counted, got %+v", got)
	}
	if strings.Contains(failed[0].Title, "complete") {
		t.Errorf("a refused late fill read the sale complete: %s", failed[0].Title)
	}
	checkUnreconciledSale(t, failed[0], "5 of 20 filled", "15 unfilled")
}

// A processing failure can follow a counted fill (ADR 0027). The
// envelope-only reader cannot attribute its own subtotal to the engine.
func TestFailedSaleQualifiesAnUndecidedFillCount(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(2, "late", "sale", 20)
	s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-processing-failed:late", day(2),
		event.InputProcessingFailedPayload{InputID: "late", InputType: event.FillEventType, Outcome: event.OutcomeProcessingFailed, Reason: "processing failed"})
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	failed := ofKind(got, report.KindSaleFailed)
	if len(failed) != 1 {
		t.Fatalf("want one cancellation, got %d", len(failed))
	}
	checkUnreconciledSale(t, failed[0], "0 of 20 filled", "20 unfilled")
}

// A refusal mark that does not read may name any fill, so the
// envelope-only path counts none and puts the sale in doubt (fail closed,
// AGENTS.md).
func TestUnreadableRefusalMarkDoubtsEnvelopeFills(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 5)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:damaged", day(2), map[string]int{"input_id": 7})
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	failed := ofKind(got, report.KindSaleFailed)
	if len(failed) != 1 || len(ofKind(got, report.KindSaleFilled)) != 0 {
		t.Fatalf("want one cancellation and no counted fill, got %+v", got)
	}
	checkUnreconciledSale(t, failed[0], "0 of 20 filled", "20 unfilled")
}

// A fill ID is the account's, not one order's (risklimit.CheckFill), so a
// fill ID counted for one order and reported again under another puts both
// orders' sales in doubt and counts nothing more (ADR 0019, "Alerting").
func TestFillIDReusedAcrossSalesDoubtsBoth(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused=%t", refused), func(t *testing.T) {
			s := newStream(t)
			for _, id := range []string{"sale-a", "sale-b"} {
				s.salePlanned(0, id)
				s.saleReleased(0, id, true)
			}
			s.twFill(1, "f1", "sale-a", 5)
			s.add(event.FillEventType, event.FillTargetWeightVersion, "reused", day(2),
				event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "sale-b", FillID: "f1", InstrumentID: "SPY",
					Side: event.OrderSideSell, Quantity: 20, Price: 97, Commission: 1, FilledAt: day(2)})
			if refused {
				s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:reused", day(2),
					event.InputRefusedPayload{InputID: "reused", InputType: event.FillEventType, Reason: markedReason})
			}
			s.lifecycle(3, "end:sale-a", "sale-a", event.OrderLifecycleStatusCanceled)
			s.lifecycle(3, "end:sale-b", "sale-b", event.OrderLifecycleStatusCanceled)
			got := alertsOf(t, s)
			failed := ofKind(got, report.KindSaleFailed)
			if len(failed) != 2 || len(ofKind(got, report.KindSaleFilled)) != 1 {
				t.Fatalf("want two cancellations and only the first fill, got %+v", got)
			}
			checkUnreconciledSale(t, failed[0], "5 of 20 filled", "15 unfilled")
			checkUnreconciledSale(t, failed[1], "0 of 20 filled", "20 unfilled")
		})
	}
}

// A mark cannot prove the engine left the account's fill ID unused
// (risklimit.CheckFill, manual, "What triggers an alert").
func TestEnvelopeReaderDoubtsReuseOfMarkedFillID(t *testing.T) {
	for _, first := range []string{"sale-a", "carried", "unknown"} {
		t.Run(first, func(t *testing.T) {
			s := newStream(t)
			if first == "carried" {
				s.approveIncidentAt(0, 7, "operator-run-approved:x", event.EngineStateDegraded, nil, []string{first}, nil)
			}
			if first == "sale-a" {
				s.salePlanned(0, first)
				s.saleReleased(0, first, true)
			}
			s.twFill(1, "f1", first, 5)
			s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-failed:f1", day(1),
				event.InputProcessingFailedPayload{InputID: "f1", InputType: event.FillEventType, Outcome: event.OutcomeProcessingFailed, Reason: "failed"})
			s.salePlanned(2, "sale-b")
			s.saleReleased(2, "sale-b", true)
			s.add(event.FillEventType, event.FillTargetWeightVersion, "reused", day(2),
				event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "sale-b", FillID: "f1", InstrumentID: "SPY",
					Side: event.OrderSideSell, Quantity: 20, Price: 97, Commission: 1, FilledAt: day(2)})
			s.lifecycle(3, "end:sale-b", "sale-b", event.OrderLifecycleStatusCanceled)
			want := 1
			if first == "sale-a" {
				s.lifecycle(3, "end:sale-a", first, event.OrderLifecycleStatusCanceled)
				want++
			}
			got, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			if fills := ofKind(got, report.KindSaleFilled); len(fills) != 0 {
				t.Errorf("counted a disputed fill: %s", fills[0].Body)
			}
			failed := ofKind(got, report.KindSaleFailed)
			if len(failed) != want {
				t.Fatalf("got %d cancellations, want %d", len(failed), want)
			}
			for _, a := range failed {
				checkUnreconciledSale(t, a, "0 of 20 filled", "20 unfilled")
			}
		})
	}
}

// The sale-filled notice states a firm remainder only while the order may
// still fill and the count is reconciled (docs/manual/alerts-and-dashboard.md,
// "What triggers an alert").
func TestSaleFilledNoticeNeverFirmWhenEndedOrInDoubt(t *testing.T) {
	ended := newStream(t)
	ended.salePlanned(0, "sale")
	ended.saleReleased(0, "sale", true)
	ended.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	ended.twFill(2, "late", "sale", 5)
	doubt := newStream(t)
	doubt.salePlanned(0, "sale")
	doubt.saleReleased(0, "sale", true)
	doubt.twFill(1, "stray", "sa1e", 3)
	doubt.twFill(2, "late", "sale", 5)
	for name, s := range map[string]*stream{"ended": ended, "in doubt": doubt} {
		t.Run(name, func(t *testing.T) {
			filled := ofKind(alertsOf(t, s), report.KindSaleFilled)
			if len(filled) != 1 {
				t.Fatalf("want one fill notice, got %+v", filled)
			}
			if body := filled[0].Body; strings.Contains(body, "still to fill") || !strings.Contains(body, "Check IBKR") {
				t.Errorf("fill notice states a firm remainder: %s", body)
			}
		})
	}
}

// An approval does not establish a release in this log
// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func TestCarriedOrderFillPutsSalesInDoubt(t *testing.T) {
	s := newStream(t)
	s.approveIncidentAt(0, 7, "operator-run-approved:x", event.EngineStateDegraded, nil, []string{"carried"}, nil)
	s.salePlanned(1, "sale")
	s.saleReleased(1, "sale", true)
	s.twFill(1, "first", "sale", 6)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(3, "carried-fill", "carried", 4)
	failed := ofKind(alertsOf(t, s), report.KindSaleFailed)
	if len(failed) != 1 {
		t.Fatalf("want one cancellation, got %d", len(failed))
	}
	checkUnreconciledSale(t, failed[0], "6 of 20 filled", "14 unfilled")
}

// A refused second approval stays in the journal without a refusal mark
// (ADR 0027). Its scope cannot establish a match for a fill.
func TestRefusedSecondApprovalCannotExemptAnUnreleasedOrder(t *testing.T) {
	s := newStream(t)
	s.approveIncidentAt(0, 7, "operator-run-approved:first", event.EngineStateDegraded, nil, []string{"other"}, nil)
	s.approveIncidentAt(0, 7, "operator-run-approved:second", event.EngineStateDegraded, nil, []string{"unreleased"}, nil)
	for i, id := range []string{"sale-a", "sale-b"} {
		s.salePlanned(i+1, id)
		s.saleReleased(i+1, id, true)
		s.lifecycle(i+1, "end:"+id, id, event.OrderLifecycleStatusCanceled)
	}
	s.twFill(3, "stray", "unreleased", 4)
	failed := ofKind(alertsOf(t, s), report.KindSaleFailed)
	if len(failed) != 2 {
		t.Fatalf("want two cancellations, got %d", len(failed))
	}
	for _, a := range failed {
		checkUnreconciledSale(t, a, "0 of 20 filled", "20 unfilled")
	}
}

func TestFailedSaleWarnsOfUnreconciledLateFill(t *testing.T) {
	for _, name := range []string{"overfill", "unreadable"} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 5)
			s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
			s.twFill(3, "late", "sale", 16)
			if name == "unreadable" {
				s.rewrite(len(s.out)-1, map[string]string{"client_order_id": "sale", "quantity": "unknown"})
			}
			got := alertsOf(t, s)
			failed := ofKind(got, report.KindSaleFailed)
			if len(failed) != 1 || len(ofKind(got, report.KindSaleFilled)) != 1 {
				t.Fatalf("want cancellation and only the first fill, got %+v", got)
			}
			body := failed[0].Body
			if !strings.Contains(body, "cannot be reconciled") || !strings.Contains(body, "Check IBKR") ||
				strings.Contains(body, "15 unfilled") || strings.Contains(body, "the sale is complete") {
				t.Errorf("want an IBKR check without a remaining quantity, got %s", body)
			}
		})
	}
}

// A count disputed by a conflicting resend is not evidence that the sale
// is complete: the page keeps the failed title and the hand-sale steps
// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func TestDisputedCountNeverReadsComplete(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 5)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(3, "late", "sale", 15)
	s.twFill(4, "late", "sale", 5)
	s.out[len(s.out)-1].ID = "resent"
	failed := ofKind(alertsOf(t, s), report.KindSaleFailed)
	if len(failed) != 1 {
		t.Fatalf("want one failed sale, got %d", len(failed))
	}
	a := failed[0]
	if !strings.Contains(a.Title, "failed") || strings.Contains(a.Body, "Do not place another order") ||
		!strings.Contains(a.Body, "Selling by hand safely") {
		t.Errorf("a disputed count read as complete: %q / %q", a.Title, a.Body)
	}
	checkUnreconciledSale(t, a, "20 of 20 filled", "0 unfilled")
}

// A readable fill for a released order that is not a sale (an ordinary
// buy) says nothing about any sale, so a failed sale keeps its definite
// remainder (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func TestFailedSaleIgnoresFillOfAnotherReleasedOrder(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 6)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.planned(3, "buy", 5)
	// A paper release the engine sends, so its fill is accepted, not refused
	// as never sent.
	s.add(event.OrderReleasedEventType, event.OrderReleasedSafetyVersion, "release:buy", day(3),
		event.OrderReleasedPayload{AccountID: "joint", PlanID: "plan:buy", Tag: "targets:3", ClientOrderID: "buy",
			InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 5, LimitPrice: 101, Mode: event.TradingModePaper, Send: true, Figures: figures})
	s.add(event.FillEventType, event.FillTargetWeightVersion, "bought", day(3),
		event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "buy", FillID: "bought", InstrumentID: "SPY",
			Side: event.OrderSideBuy, Quantity: 5, Price: 100, Commission: 1, FilledAt: day(3)})
	fromLog, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
	if err != nil {
		t.Fatal(err)
	}
	if unread := ofKind(fromLog, report.KindVenueReportUnread); len(unread) != 0 {
		t.Fatalf("the paper buy's fill was not accepted: %+v", unread)
	}
	failed := ofKind(alertsOf(t, s), report.KindSaleFailed)
	if len(failed) != 1 || !strings.Contains(failed[0].Body, "6 of 20 filled") ||
		!strings.Contains(failed[0].Body, "14 unfilled in the log") || strings.Contains(failed[0].Body, "cannot be reconciled") {
		t.Fatalf("a buy fill put the failed sale in doubt: %+v", failed)
	}
}

// A readable fill naming no planned order may carry a damaged sale ID, so
// every released sale is in doubt.
func TestFailedSaleDoubtsFillOfUnknownOrder(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 6)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(3, "stray", "sa1e", 7)
	failed := ofKind(alertsOf(t, s), report.KindSaleFailed)
	if len(failed) != 1 {
		t.Fatalf("want one failed sale, got %d", len(failed))
	}
	checkUnreconciledSale(t, failed[0], "6 of 20 filled", "14 unfilled")
}

// A late fill sent twice counts once. Only the same execution can use
// that fill ID again (risklimit.CheckFill, event.TargetWeightFillPayload.SameExecution).
func TestFailedSaleLateFillResend(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 6)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	late := event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "sale", FillID: "late", InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: 7, Price: 96, Commission: 1, FilledAt: day(3)}
	s.add(event.FillEventType, event.FillTargetWeightVersion, "late", day(3), late)
	s.add(event.FillEventType, event.FillTargetWeightVersion, "resent", day(4), late)
	got := alertsOf(t, s)
	failed := ofKind(got, report.KindSaleFailed)
	if len(failed) != 1 || len(ofKind(got, report.KindSaleFilled)) != 2 ||
		!strings.Contains(failed[0].Title, "failed") || !strings.Contains(failed[0].Body, "13 of 20 filled") ||
		!strings.Contains(failed[0].Body, "7 unfilled in the log") {
		t.Fatal("an identical late resend must leave 13 of 20 filled and the sale failed")
	}
	for _, tc := range []struct {
		name            string
		version         uint32
		quantity, scale int64
	}{
		{"quantity", event.FillTargetWeightVersion, 5, 0},
		{"scale", event.FillTargetWeightFractionalVersion, 7, event.FractionalQuantityScale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conflict := late
			conflict.Quantity, conflict.QuantityScale = tc.quantity, tc.scale
			run := *s
			run.t, run.out = t, slices.Clone(s.out)
			run.add(event.FillEventType, tc.version, "conflict", day(5), conflict)
			got := alertsOf(t, &run)
			failed := ofKind(got, report.KindSaleFailed)
			if len(failed) != 1 || len(ofKind(got, report.KindSaleFilled)) != 2 {
				t.Fatal("conflicting resend changed the sale alerts")
			}
			checkUnreconciledSale(t, failed[0], "13 of 20 filled", "7 unfilled")
		})
	}
}

// A refused excess execution cannot reopen a sale completed by a late
// fill (manual, "What triggers an alert").
func TestCompleteLateSaleWarnsOfRefusedExcess(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(2, "late", "sale", 20)
	s.twFill(3, "extra", "sale", 1)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:extra", day(3),
		event.InputRefusedPayload{InputID: "extra", InputType: event.FillEventType, Reason: markedReason})
	got, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
	if err != nil {
		t.Fatal(err)
	}
	failed := ofKind(got, report.KindSaleFailed)
	if len(failed) != 1 || len(ofKind(got, report.KindSaleFilled)) != 1 || len(ofKind(got, report.KindVenueReportUnread)) != 1 {
		t.Fatal("want one cancellation, one counted fill and one unread report")
	}
	a := failed[0]
	checkUnreconciledSale(t, a, "20 of 20 filled", "unfilled")
	if !strings.Contains(a.Title, "complete") || !strings.Contains(a.Body, "Do not place another order") || strings.Contains(a.Body, "by hand") {
		t.Errorf("completed sale must rule out another sale: %s", a.Body)
	}
}

// An unreadable fill or one without an exact sale match leaves every
// sale already released in doubt (manual, "What triggers an alert").
func TestUnmatchedFillWarnsEveryReleasedSale(t *testing.T) {
	for _, tc := range []struct {
		name, client string
		unreadable   bool
	}{
		{"damaged ID", "sale-a ", true},
		{"exact ID but unreadable", "sale-a", true},
		{"truncated", "sale-", false},
		{"whitespace", " ", false},
		{"unknown", "another", false},
		{"planned only", "future", false},
		{"unreleased buy", "buy", false},
		{"unknown version without ID", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStream(t)
			for _, id := range []string{"sale-a", "sale-b"} {
				s.salePlanned(0, id)
				s.saleReleased(0, id, true)
				s.twFill(0, "first:"+id, id, 5)
				s.lifecycle(0, "end:"+id, id, event.OrderLifecycleStatusCanceled)
			}
			s.salePlanned(1, "future")
			switch {
			case tc.client == "buy":
				s.planned(1, "buy", 15)
				s.add(event.FillEventType, event.FillTargetWeightVersion, "late", day(1),
					event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "buy", FillID: "late", InstrumentID: "SPY",
						Side: event.OrderSideBuy, Quantity: 15, Price: 100, Commission: 1, FilledAt: day(1)})
			case tc.client == "":
				s.add(event.FillEventType, 99, "late", day(1), map[string]int{"quantity": 15})
			case tc.unreadable:
				s.add(event.FillEventType, event.FillTargetWeightVersion, "late", day(1),
					map[string]string{"client_order_id": tc.client, "quantity": "unknown"})
			default:
				s.twFill(1, "late", tc.client, 15)
			}
			s.saleReleased(2, "future", true)
			s.lifecycle(2, "end:future", "future", event.OrderLifecycleStatusCanceled)
			got := alertsOf(t, s)
			failed := ofKind(got, report.KindSaleFailed)
			if len(failed) != 3 || len(ofKind(got, report.KindSaleFilled)) != 2 {
				t.Fatal("want three cancellations and only the two original fills")
			}
			for _, a := range failed[:2] {
				checkUnreconciledSale(t, a, "5 of 20 filled", "15 unfilled")
				if !strings.Contains(a.Body, "every sale released") {
					t.Errorf("%s: missing warning about every sale released", a.Key)
				}
			}
			if !strings.Contains(failed[2].Body, "20 unfilled in the log") {
				t.Error("fill affected a sale released later")
			}
		})
	}
}

func checkUnreconciledSale(t *testing.T, a report.Alert, counted, remainder string) {
	t.Helper()
	if strings.Contains(a.Body, "The engine counted") || !strings.Contains(a.Body, "This reader could verify "+counted) ||
		!strings.Contains(a.Body, "The engine may have counted more") {
		t.Errorf("%s: want the reader's verified subtotal (%s) and a warning that the engine may have counted more", a.Key, counted)
	}
	if !strings.Contains(a.Body, "cannot be reconciled") ||
		!strings.Contains(a.Body, "Check IBKR") || strings.Contains(a.Body, remainder) {
		t.Errorf("%s: want %s and an IBKR warning, got unreconciled=%t, %q shown=%t", a.Key, counted,
			strings.Contains(a.Body, "cannot be reconciled"), remainder, strings.Contains(a.Body, remainder))
	}
}

func ofKind(alerts []report.Alert, kind report.Kind) []report.Alert {
	var out []report.Alert
	for _, a := range alerts {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

// TestEachMarginAlarmLevelChangeIsAlerted: each change of the alarm's level
// is recorded as risk.margin.alarm and alerted (plan.md section 5, "A
// margin-cushion alarm"; docs/runbooks/margin-warning.md): a warning is
// checked the same day, an urgent level now, and a clear says it cleared.
func TestEachMarginAlarmLevelChangeIsAlerted(t *testing.T) {
	s := newStream(t)
	s.marginAlarm(0, "w", event.MarginAlarmWarning)
	s.marginAlarm(1, "u", event.MarginAlarmUrgent)
	s.marginAlarm(2, "c", event.MarginAlarmClear)
	got := ofKind(alertsOf(t, s), report.KindMarginAlarm)
	if len(got) != 3 {
		t.Fatalf("margin alerts = %+v, want one per level change", got)
	}
	want := []struct {
		level    string
		severity report.Severity
	}{{event.MarginAlarmWarning, report.Routine}, {event.MarginAlarmUrgent, report.Urgent}, {event.MarginAlarmClear, report.Routine}}
	keys := map[string]bool{}
	for i, w := range want {
		a := got[i]
		if a.Severity != w.severity || !contains(a.Title, w.level) || a.AccountID != "joint" || a.Repeat {
			t.Errorf("alert %d = %+v, want %s at %s, sent once", i, a, w.level, w.severity)
		}
		keys[a.Key] = true
	}
	if len(keys) != 3 {
		t.Errorf("the three level changes share keys: %v", keys)
	}
	if !contains(got[1].Body, "10.00%") || !contains(got[1].Body, "sells back to 98%") {
		t.Errorf("the urgent alert does not state the ratio and what the program does: %q", got[1].Body)
	}
}

// TestAnUnreadableMarginAlarmRefusesTheAlerts: the alarm is a decision, so
// one this build cannot read is a build mismatch, never skipped.
func TestAnUnreadableMarginAlarmRefusesTheAlerts(t *testing.T) {
	s := newStream(t)
	s.marginAlarm(0, "w", event.MarginAlarmWarning)
	s.out[len(s.out)-1].Payload = []byte(`{`)
	if _, err := report.Alerts(s.out, "boost"); err == nil {
		t.Fatal("Alerts accepted a corrupt margin alarm")
	}
}

// TestTheSaleBackTo98IsAlertedAtReleaseAndWhenItFills: plan D6 tells the
// owner each step of the sale back to 98%: at release for sending, and when it
// fills (ADR 0019, amended 2026-10-15). A partial fill says how much is
// left; the last fill says it is done. A redelivered fill is not counted
// twice.
func TestTheSaleBackTo98IsAlertedAtReleaseAndWhenItFills(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale-1")
	s.saleReleased(0, "sale-1", true)
	s.twFill(1, "fill:a", "sale-1", 5)
	s.twFill(1, "fill:a", "sale-1", 5)
	s.twFill(1, "fill:b", "sale-1", 15)
	got := alertsOf(t, s)
	released := ofKind(got, report.KindSaleSent)
	if len(released) != 1 || released[0].Title != "joint: sale back to 98% released for sending (SPY)" ||
		released[0].Key != "sale-sent:sale-1@joint" || !contains(released[0].Body, "sell 20 SPY") || !contains(released[0].Body, "sale-1") {
		t.Fatalf("release alerts = %+v", released)
	}
	fills := ofKind(got, report.KindSaleFilled)
	if len(fills) != 2 {
		t.Fatalf("fill alerts = %+v, want one per distinct fill", fills)
	}
	if !contains(fills[0].Body, "5 of 20") || contains(fills[0].Body, "15 still to fill") || !contains(fills[0].Body, "later fills in the log complete the sale") {
		t.Errorf("the partial fill's alert = %q", fills[0].Body)
	}
	if !contains(fills[1].Body, "20 of 20") || !contains(fills[1].Body, "complete") {
		t.Errorf("the last fill's alert = %q", fills[1].Body)
	}
	if fills[0].Key == fills[1].Key {
		t.Error("two fills share a key")
	}
}

// TestADryRunSaleIsAlertedAsReleasedNotSent: a dry-run engine releases the
// sale with send false and never sends it (ADR 0026, point 3, "Mode"), so the
// alert says it was not sent, at routine urgency.
func TestADryRunSaleIsAlertedAsReleasedNotSent(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale-1")
	s.saleReleased(0, "sale-1", false)
	sent := ofKind(alertsOf(t, s), report.KindSaleSent)
	if len(sent) != 1 || !contains(sent[0].Title, "not sent") || sent[0].Severity != report.Routine {
		t.Fatalf("dry-run sale alerts = %+v", sent)
	}
}

// TestASaleTheVenueEndsUnfilledIsAlertedAsFailed: a sale IBKR cancels or
// refuses is not retried (docs/manual/states-and-kill-switch.md), so the
// owner is told it failed and how much the log shows as filled.
// A report that does not describe the order as released is not the
// engine's to read and says nothing.
func TestASaleTheVenueEndsUnfilledIsAlertedAsFailed(t *testing.T) {
	for _, status := range []string{event.OrderLifecycleStatusCanceled, event.OrderLifecycleStatusInvalid} {
		s := newStream(t)
		s.salePlanned(0, "sale-1")
		s.saleReleased(0, "sale-1", true)
		s.lifecycle(0, "life:sub", "sale-1", event.OrderLifecycleStatusSubmitted)
		s.twFill(1, "fill:a", "sale-1", 5)
		s.lifecycle(1, "life:end", "sale-1", status)
		failed := ofKind(alertsOf(t, s), report.KindSaleFailed)
		if len(failed) != 1 || failed[0].Severity != report.Urgent || !contains(failed[0].Body, status) ||
			!contains(failed[0].Body, "5 of 20") || !contains(failed[0].Body, "by hand") {
			t.Errorf("%s: failed alerts = %+v", status, failed)
		}
	}
	s := newStream(t)
	s.salePlanned(0, "sale-1")
	s.saleReleased(0, "sale-1", true)
	s.add(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "life:other", day(1),
		event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: "sale-1", OrderID: "ib-1", InstrumentID: "SPY",
			Side: event.OrderSideSell, Status: event.OrderLifecycleStatusCanceled, Quantity: 99, LimitPrice: 95, OccurredAt: day(1)})
	if failed := ofKind(alertsOf(t, s), report.KindSaleFailed); len(failed) != 0 {
		t.Errorf("a report that does not describe the sale raised %+v", failed)
	}
}

// TestOrdinaryOrdersRaiseNoSaleAlerts: only a planned order carrying sale
// figures is a sale back to 98%; an ordinary order's release and fills send
// none of these alerts, and neither does an unreadable fill.
func TestOrdinaryOrdersRaiseNoSaleAlerts(t *testing.T) {
	s := newStream(t)
	s.planned(0, "tw-a", 3)
	s.released(0, "tw-a", 3)
	s.twFill(1, "fill:a", "tw-a", 3)
	s.twFill(1, "fill:x", "sale-1", 3)
	s.out[len(s.out)-1].Payload = []byte(`{`)
	for _, a := range alertsOf(t, s) {
		if a.Kind == report.KindSaleSent || a.Kind == report.KindSaleFilled || a.Kind == report.KindSaleFailed {
			t.Errorf("an ordinary order raised %+v", a)
		}
	}
}

// TestAWithheldSaleTheOwnerMustMakeByHandIsAlertedUrgently: a sale withheld
// as broker-values-unreadable or unknown-working-sell counts as attempted
// and is never tried again automatically, so the alert asks the owner to act
// by hand (ADR 0019, amended 2026-10-15, "No order when it cannot be
// checked"; docs/manual/states-and-kill-switch.md). Nothing to sell and a
// lapse send no such alert; a lapse goes in the daily summary. A
// non-positive withhold pages too (TestANonPositiveWithheldSalePagesSellByHand).
func TestAWithheldSaleTheOwnerMustMakeByHandIsAlertedUrgently(t *testing.T) {
	for _, reason := range []string{event.SaleWithheldUnreadable, event.SaleWithheldUnknownWorkingSell} {
		s := newStream(t)
		s.saleWithheld(0, "sale-1", reason)
		got := ofKind(alertsOf(t, s), report.KindSaleByHand)
		if len(got) != 1 || got[0].Severity != report.Urgent || !contains(got[0].Title, reason) ||
			!contains(got[0].Body, "by hand") || !contains(got[0].Body, "will not try again") {
			t.Errorf("%s: alerts = %+v", reason, got)
		}
	}
	if !strings.Contains(byHandBody(t, event.SaleWithheldUnknownWorkingSell), "CONTAINMENT REQUIRED") {
		t.Error("an unknown working sell's alert does not say CONTAINMENT REQUIRED")
	}
	for _, reason := range []string{event.SaleWithheldNothingToSell, event.SaleWithheldLapsed} {
		s := newStream(t)
		s.saleWithheld(0, "sale-1", reason)
		if got := alertsOf(t, s); len(got) != 0 {
			t.Errorf("%s raised %+v", reason, got)
		}
	}
}

func byHandBody(t *testing.T, reason string) string {
	s := newStream(t)
	s.saleWithheld(0, "sale-1", reason)
	got := ofKind(alertsOf(t, s), report.KindSaleByHand)
	if len(got) != 1 {
		t.Fatalf("alerts = %+v", got)
	}
	return got[0].Body
}

// TestSaleAlertsAreStableAcrossReadings: every key names its record, so a
// later reading of a grown log raises the same keys and the reporter sends
// each once.
func TestSaleAlertsAreStableAcrossReadings(t *testing.T) {
	s := newStream(t)
	s.marginAlarm(0, "u", event.MarginAlarmUrgent)
	s.salePlanned(0, "sale-1")
	s.saleReleased(0, "sale-1", true)
	first := alertsOf(t, s)
	s.twFill(1, "fill:a", "sale-1", 20)
	second := alertsOf(t, s)
	for i, a := range first {
		if second[i].Key != a.Key {
			t.Errorf("alert %d's key moved from %q to %q", i, a.Key, second[i].Key)
		}
	}
}

// TestAnUnreadablePlanRefusesTheAlerts: a plan is a decision, and the one
// that names a sale back to 98%; one this build cannot read would silence
// that sale's release, fill and failure alerts, so the alerts refuse the log
// over it, naming the record, and the reporter pages that it cannot read the
// journal (ADR 0019, "Alerting": an alert is a safety requirement).
func TestAnUnreadablePlanRefusesTheAlerts(t *testing.T) {
	for name, spoil := range map[string]func(e *event.Envelope){
		"unknown version": func(e *event.Envelope) { e.SchemaVersion = 99 },
		"corrupt payload": func(e *event.Envelope) { e.Payload = []byte(`{`) },
	} {
		s := newStream(t)
		s.salePlanned(0, "sale-1")
		spoil(&s.out[len(s.out)-1])
		s.saleReleased(0, "sale-1", true)
		s.refused(0, "tw-b", event.RefusedOrderSize)
		_, err := report.Alerts(s.out, "boost")
		if err == nil || !strings.Contains(err.Error(), "plan:sale-1") {
			t.Errorf("%s: Alerts err = %v, want a refusal naming plan:sale-1", name, err)
		}
	}
}

// TestAMarginAlarmWithNoRatioSaysWhy: the alarm's other two causes carry no
// ratio (plan.md section 5): a full snapshot taken with the market open that
// cannot read the cushion, at least the stale period after the latest
// reading, and a net liquidation of zero or less. The alert says which, and
// when the last reading was.
func TestAMarginAlarmWithNoRatioSaysWhy(t *testing.T) {
	s := newStream(t)
	noReading := event.MarginAlarmPayload{AccountID: "joint", SnapshotID: "broker:n", AsOf: day(0), Level: event.MarginAlarmUrgent,
		Cause: event.MarginAlarmCauseNoReading, Warning: 0.4, Urgent: 0.2, StaleMinutes: 30,
		Detail: "no excess liquidity reading in the 30 minutes since the run's first broker snapshot, while the market is open"}
	s.add(event.MarginAlarmEventType, event.MarginAlarmSchemaVersion, "alarm:n1", day(0), noReading)
	noReading.LastReadingAt, noReading.LastReadingSet = day(0).Add(-time.Hour), true
	noReading.Detail = "no excess liquidity reading for 30 minutes while the market is open"
	s.add(event.MarginAlarmEventType, event.MarginAlarmSchemaVersion, "alarm:n2", day(1), noReading)
	s.add(event.MarginAlarmEventType, event.MarginAlarmSchemaVersion, "alarm:p", day(2), event.MarginAlarmPayload{AccountID: "joint",
		SnapshotID: "broker:p", AsOf: day(2), Level: event.MarginAlarmUrgent, Cause: event.MarginAlarmCauseNonPositive, ExcessLiquidity: -5,
		NetLiquidation: -1, ReadingSet: true, Warning: 0.4, Urgent: 0.2, StaleMinutes: 30, Detail: "negative"})
	got := ofKind(alertsOf(t, s), report.KindMarginAlarm)
	if len(got) != 3 {
		t.Fatalf("alerts = %+v", got)
	}
	for i, want := range []string{"could not read Excess Liquidity or net liquidation, stamped at least 30 minutes after", "last reading: 2024-01-02T20:00:00Z", "net liquidation of -1.00, zero or less"} {
		if !contains(got[i].Body, want) || got[i].Severity != report.Urgent {
			t.Errorf("alert %d = %q, want %q at urgent", i, got[i].Body, want)
		}
	}
	// The trigger is a full snapshot taken with the market open, at least
	// the stale period after the latest reading; the time between counts
	// closed-market hours, so the alert never claims the gap was exactly
	// the stale period of open market (plan.md section 5).
	for i := 0; i < 2; i++ {
		if contains(got[i].Body, "30 minutes while the market is open") || contains(got[i].Body, "30 minutes since the run's first broker snapshot") ||
			!contains(got[i].Body, "counts closed-market hours") {
			t.Errorf("alert %d overstates the gap: %q", i, got[i].Body)
		}
	}
	if !contains(got[0].Body, "30 minutes after the run's first full snapshot") || !contains(got[1].Body, "30 minutes after the latest reading's stamp") {
		t.Errorf("the alerts do not name the gap's start:\n%s\n%s", got[0].Body, got[1].Body)
	}
	if contains(got[0].Body, "  ") {
		t.Errorf("a page without the engine's detail keeps a double space: %q", got[0].Body)
	}
	if !contains(got[0].Body, "none in this run") {
		t.Errorf("a run with no reading yet says %q", got[0].Body)
	}
}

// TestAnUnreadableReleaseRefusesTheAlerts: a release is a decision, which
// the order lifecycle already refuses the log over, so the alerts refuse it
// too rather than guess whether it was a sale.
func TestAnUnreadableReleaseRefusesTheAlerts(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale-1")
	s.saleReleased(0, "sale-1", true)
	s.out[len(s.out)-1].Payload = []byte(`{`)
	if _, err := report.Alerts(s.out, "boost"); err == nil {
		t.Fatal("Alerts accepted a corrupt release")
	}
}

// TestAVenueReportThatDoesNotReadRaisesNoSaleAlert: a lifecycle report at
// another version, or one that does not read, is not the engine's to read
// and says nothing about the sale; the unread-report alert covers it.
func TestAVenueReportThatDoesNotReadRaisesNoSaleAlert(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale-1")
	s.saleReleased(0, "sale-1", true)
	s.lifecycle(1, "life:bad", "sale-1", event.OrderLifecycleStatusCanceled)
	s.out[len(s.out)-1].Payload = []byte(`{`)
	s.lifecycle(1, "life:v1", "sale-1", event.OrderLifecycleStatusCanceled)
	s.out[len(s.out)-1].SchemaVersion = 1
	if failed := ofKind(alertsOf(t, s), report.KindSaleFailed); len(failed) != 0 {
		t.Errorf("an unread report raised %+v", failed)
	}
}

// TestAnUrgentAlarmWhoseSaleWaitsSaysSo: an urgent alarm whose sale back to
// 98% was withheld as stale, as an intraday margin reading's normally is, is
// not told as a sale on its way: the page says the automatic sale was withheld
// to wait for a fresh account reading, and gives any sale by hand with the
// hand-sale steps, since the attempt is unspent (ADR 0026, point 6, note of
// 2026-12-15). It names the margin reading as one.
func TestAnUrgentAlarmWhoseSaleWaitsSaysSo(t *testing.T) {
	const waits = "the automatic sale was withheld to wait for a fresh account reading"
	s := newStream(t)
	s.add(event.MarginReadingEventType, event.MarginReadingSchemaVersion, "broker:u", day(0),
		event.MarginReadingPayload{AccountID: "joint", AsOf: day(0), Currency: "USD", NetLiquidation: 4000, ExcessLiquidity: 400})
	s.marginAlarm(0, "u", event.MarginAlarmUrgent)
	s.caused("broker:u")
	s.saleWithheld(0, "sale-1", event.SaleWithheldStaleBrokerSnapshot)
	s.caused("broker:u")
	got := ofKind(alertsOf(t, s), report.KindMarginAlarm)
	if len(got) != 1 || got[0].Severity != report.Urgent {
		t.Fatalf("alerts = %+v, want one urgent page", got)
	}
	for _, want := range []string{waits, "margin reading broker:u", "without spending its one attempt", "ti-adapter-boost"} {
		if !contains(got[0].Body, want) {
			t.Errorf("the page does not say %q: %q", want, got[0].Body)
		}
	}
	if contains(got[0].Body, "The program sells back to 98%") || contains(got[0].Body, "broker snapshot broker:u") {
		t.Errorf("the page promises a sale or calls the reading a snapshot: %q", got[0].Body)
	}

	// Another input's stale sale, another trigger's or another reason's is
	// not this alarm's, so the page keeps its ordinary words.
	for name, add := range map[string]func(*stream){
		"another input's": func(s *stream) {
			s.saleWithheld(0, "sale-1", event.SaleWithheldStaleBrokerSnapshot)
			s.caused("broker:v")
		},
		"another reason's": func(s *stream) {
			s.saleWithheld(0, "sale-1", event.SaleWithheldNothingToSell)
			s.caused("broker:u")
		},
		"another trigger's": func(s *stream) {
			s.staleSaleWithheld(0, "sale-1", true)
			s.caused("broker:u")
		},
		"one with no cause": func(s *stream) { s.saleWithheld(0, "sale-1", event.SaleWithheldStaleBrokerSnapshot) },
	} {
		s := newStream(t)
		s.marginAlarm(0, "u", event.MarginAlarmUrgent)
		s.caused("broker:u")
		add(s)
		got := ofKind(alertsOf(t, s), report.KindMarginAlarm)
		if len(got) != 1 || contains(got[0].Body, waits) || !contains(got[0].Body, "broker snapshot broker:u") {
			t.Errorf("%s: %+v", name, got)
		}
	}

	// A withheld sale this build cannot read is a build mismatch still.
	s = newStream(t)
	s.saleWithheld(0, "sale-1", event.SaleWithheldStaleBrokerSnapshot)
	s.caused("broker:u")
	s.out[len(s.out)-1].Payload = []byte(`{`)
	if _, err := report.Alerts(s.out, "boost"); err == nil {
		t.Error("Alerts accepted a corrupt withheld sale")
	}
}

// disputedSale is a sale cancelled after 5 of 20, a late 15 and a
// conflicting resend under the late fill's ID: its count is disputed.
func disputedSale(t *testing.T) *stream {
	t.Helper()
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 5)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(3, "late", "sale", 15)
	s.twFill(4, "late", "sale", 5)
	s.out[len(s.out)-1].ID = "resent"
	return s
}

// A report not read on a sale whose count is disputed never calls the sale
// complete (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func TestUnreadReportOnADisputedSaleNeverReadsComplete(t *testing.T) {
	s := disputedSale(t)
	got, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
	if err != nil {
		t.Fatal(err)
	}
	pages := ofKind(got, report.KindVenueReportUnread)
	if len(pages) == 0 {
		t.Fatalf("want an unread report page, got %+v", got)
	}
	for _, p := range pages {
		if strings.Contains(p.Body, "the log shows the sale complete") || !strings.Contains(p.Body, "Check IBKR") {
			t.Errorf("a disputed sale read as complete: %s", p.Body)
		}
	}
}

// A fill notice states no firm remainder, and no completion, when a later
// record in the same log ends the order or disputes its count
// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func TestFillNoticeSettlesOnTheWholeLog(t *testing.T) {
	cases := map[string]func(*testing.T) *stream{
		"disputed": disputedSale,
		"ended": func(t *testing.T) *stream {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 5)
			s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
			return s
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			notices := ofKind(alertsOf(t, build(t)), report.KindSaleFilled)
			if len(notices) == 0 {
				t.Fatal("want fill notices")
			}
			for _, n := range notices {
				if strings.Contains(n.Body, "still to fill") || strings.Contains(n.Body, "the sale is complete") || !strings.Contains(n.Body, "IBKR") {
					t.Errorf("%s: a firm figure survives a later record: %s", n.Key, n.Body)
				}
			}
		})
	}
}

// The phone's short advice for a fill notice never says do nothing nor
// promises a later failure alert: a late fill after the order ended gets no
// further page (docs/manual/alerts-and-dashboard.md, "What triggers an
// alert").
func TestFillNoticePhoneAdviceSaysCheckIBKR(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(2, "late", "sale", 5)
	notices := ofKind(alertsOf(t, s), report.KindSaleFilled)
	if len(notices) != 1 {
		t.Fatalf("want one late fill notice, got %+v", notices)
	}
	phone := report.WhatToDoAbout(notices[0])
	if strings.HasPrefix(phone, "Nothing") || strings.Contains(phone, "alert follows") || !strings.Contains(phone, "Check IBKR") {
		t.Errorf("phone advice for a late partial fill: %s", phone)
	}
}

// The envelope-only reader applies nothing of a fill the log marks refused
// to its simulated gate, so a later accepted fill still counts, and the sale
// stays in doubt (docs/manual/alerts-and-dashboard.md, "What triggers an
// alert").
func TestEnvelopeReaderAppliesNoRefusedFill(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "refused", "sale", 20)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:refused", day(1),
		event.InputRefusedPayload{InputID: "refused", InputType: event.FillEventType, Reason: "the engine refused it"})
	s.twFill(2, "accepted", "sale", 5)
	s.lifecycle(2, "ended", "sale", event.OrderLifecycleStatusCanceled)
	failed := ofKind(alertsOf(t, s), report.KindSaleFailed)
	if len(failed) != 1 {
		t.Fatalf("want one failed sale, got %+v", failed)
	}
	checkUnreconciledSale(t, failed[0], "5 of 20 filled", "15 unfilled")
}

// A mark the envelope-only reader cannot trust, at a version it does not
// read or naming an input other than its own, names every input, so no
// fill counts firmly (ADR 0015; fail closed, AGENTS.md).
func TestAnUntrustedRefusalMarkNamesEveryInput(t *testing.T) {
	cases := map[string]func(*stream){
		"unknown version": func(s *stream) {
			s.add(event.InputRefusedEventType, 99, "input-refused:x", day(1),
				event.InputRefusedPayload{InputID: "other", InputType: event.FillEventType, Reason: "r"})
		},
		"another input": func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:x", day(1),
				event.InputRefusedPayload{InputID: "other", InputType: event.FillEventType, Reason: "r"})
			s.out[len(s.out)-1].CausationID = "first"
		},
	}
	for name, mark := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 5)
			mark(s)
			// Only the envelope-only reader: the journal's refuses such a mark.
			got, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range ofKind(got, report.KindSaleFilled) {
				if strings.Contains(n.Body, "still to fill") {
					t.Errorf("an untrusted mark left a firm remainder: %s", n.Body)
				}
			}
		})
	}
}

// A terminal report on a released sale that the engine refused, or that
// does not read, may mean IBKR ended the order, so a later fill notice
// states no firm remainder (docs/manual/alerts-and-dashboard.md, "What
// triggers an alert").
func TestARefusedOrUnreadableEndLeavesNoFirmRemainder(t *testing.T) {
	for _, name := range []string{"refused", "unreadable"} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
			if name == "refused" {
				s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:end", day(1),
					event.InputRefusedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Reason: "the engine refused it"})
			} else {
				s.rewrite(len(s.out)-1, map[string]any{"client_order_id": "sale", "status": 7})
			}
			s.twFill(2, "first", "sale", 5)
			got, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
			if err != nil {
				t.Fatal(err)
			}
			notices := ofKind(got, report.KindSaleFilled)
			if len(notices) != 1 {
				t.Fatalf("want one fill notice, got %+v", got)
			}
			if strings.Contains(notices[0].Body, "still to fill") || !strings.Contains(notices[0].Body, "IBKR") {
				t.Errorf("a firm remainder after a refused or unreadable end: %s", notices[0].Body)
			}
		})
	}
}

// A late fill of the incident's sale makes the earlier run's count stale and puts
// this log's released sales in doubt (docs/manual/alerts-and-dashboard.md,
// "What triggers an alert").
func TestCarriedSaleFillPutsSalesInDoubt(t *testing.T) {
	s := newStream(t)
	s.approveIncidentAt(0, 7, "operator-run-approved:x", event.EngineStateDegraded, nil, []string{"carried"}, nil)
	var p event.OperatorRunApprovedPayload
	if err := json.Unmarshal(s.out[len(s.out)-1].Payload, &p); err != nil {
		t.Fatal(err)
	}
	p.IncidentInForce.SaleClientOrderID = "carried"
	s.rewrite(len(s.out)-1, p)
	s.salePlanned(1, "sale")
	s.saleReleased(1, "sale", true)
	s.twFill(1, "first", "sale", 6)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(3, "carried-fill", "carried", 4)
	failed := ofKind(alertsOf(t, s), report.KindSaleFailed)
	if len(failed) != 1 || strings.Contains(failed[0].Body, "14 unfilled in the log") || !strings.Contains(failed[0].Body, "Check IBKR") {
		t.Fatalf("a carried sale's fill left the sale firm: %+v", failed)
	}
}

// A full count a conflicting resend disputes is no completion, so an
// accepted cancellation after it still pages the sale as failed, with no
// firm figure (fail closed, AGENTS.md).
func TestADisputedFullCountStillPagesTheCancellation(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "f", "sale", 20)
	s.twFill(2, "f", "sale", 5)
	s.out[len(s.out)-1].ID = "resent"
	s.lifecycle(3, "end", "sale", event.OrderLifecycleStatusCanceled)
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	failed := ofKind(got, report.KindSaleFailed)
	if len(failed) != 1 || strings.Contains(failed[0].Title, "complete") {
		t.Fatalf("want one failure page, not complete, got %+v", got)
	}
	checkUnreconciledSale(t, failed[0], "20 of 20", "0 unfilled")
}

// A resend under a counted fill's ID that states another account is a
// conflicting resend, so the count is disputed and the sale never reads
// complete (risklimit.CheckFill; fail closed, AGENTS.md).
func TestAResendUnderAnotherAccountDisputesTheCount(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.twFill(2, "late", "sale", 20)
	s.add(event.FillEventType, event.FillTargetWeightVersion, "resent", day(3),
		event.TargetWeightFillPayload{AccountID: "other", ClientOrderID: "sale", FillID: "late", InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: 5, Price: 96, Commission: 1, FilledAt: day(3)})
	for _, a := range alertsOf(t, s) {
		if strings.Contains(a.Title, "complete") || strings.Contains(a.Body, "the sale is complete") || strings.Contains(a.Body, "complete in the log") {
			t.Errorf("%s: a disputed sale read complete: %s %s", a.Key, a.Title, a.Body)
		}
	}
}

// A terminal report whose order ID matches no order of the log may be a
// released sale's under a damaged ID, so every released sale is in doubt
// (event.VenueReportNames; ADR 0026, point 2, "Boost", clarified
// 2026-12-16).
func TestAnEndUnderADamagedIDDoubtsEverySale(t *testing.T) {
	for _, id := range []string{"sal", "sale "} {
		t.Run(fmt.Sprintf("%q", id), func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 5)
			s.lifecycle(2, "end", id, event.OrderLifecycleStatusCanceled)
			notices := ofKind(alertsOf(t, s), report.KindSaleFilled)
			if len(notices) != 1 {
				t.Fatalf("want one fill notice, got %+v", notices)
			}
			if strings.Contains(notices[0].Body, "still to fill") || !strings.Contains(notices[0].Body, "IBKR") {
				t.Errorf("a firm remainder after an end under a damaged ID: %s", notices[0].Body)
			}
		})
	}
}

// A cancellation under a processing-failed mark was counted, and one under
// a mark the reader cannot trust may have been: either still pages the
// failure, with no firm unfilled figure (fail closed, AGENTS.md).
func TestADoubtfulMarkOnAnEndStillPagesWithNoFirmFigure(t *testing.T) {
	cases := map[string]func(*stream){
		"processing failed": func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-failed:end", day(2),
				event.InputProcessingFailedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Outcome: event.OutcomeProcessingFailed, Reason: "failed"})
		},
		"untrusted": func(s *stream) {
			s.add(event.InputRefusedEventType, 99, "input-refused:x", day(2),
				event.InputRefusedPayload{InputID: "other", InputType: event.FillEventType, Reason: "r"})
		},
	}
	for name, mark := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
			mark(s)
			got, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			failed := ofKind(got, report.KindSaleFailed)
			if len(failed) != 1 {
				t.Fatalf("want one failure page, got %+v", got)
			}
			if strings.Contains(failed[0].Body, "unfilled in the log as a cross-check") || !strings.Contains(failed[0].Body, "Check IBKR") {
				t.Errorf("a firm figure under a doubtful mark: %s", failed[0].Body)
			}
		})
	}
}

// A terminal report naming a released sale on terms that contradict its
// release ends nothing, but may be the sale's own damaged report, so it
// leaves the sale in doubt and pages no failure (fail closed, AGENTS.md).
func TestAnEndContradictingTheReleaseDoubtsTheSale(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 5)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	var p event.LimitOrderLifecyclePayload
	if err := json.Unmarshal(s.out[len(s.out)-1].Payload, &p); err != nil {
		t.Fatal(err)
	}
	p.Quantity = 99
	s.rewrite(len(s.out)-1, p)
	got := alertsOf(t, s)
	if failed := ofKind(got, report.KindSaleFailed); len(failed) != 0 {
		t.Errorf("a contradicting end paged %+v", failed)
	}
	for _, n := range ofKind(got, report.KindSaleFilled) {
		if strings.Contains(n.Body, "still to fill") {
			t.Errorf("a firm remainder after a contradicting end: %s", n.Body)
		}
	}
}

// A mark naming no input of the log, or one that does not validate, cannot
// be tied to its input, so the envelope-only reader takes it as naming
// every input (ADR 0015; fail closed, AGENTS.md).
func TestAMarkTiedToNoInputNamesEveryInput(t *testing.T) {
	cases := map[string]func(*stream){
		"no such input": func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:x", day(1),
				event.InputRefusedPayload{InputID: "ghost", InputType: event.FillEventType, Reason: "r"})
		},
		"wrong type": func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:x", day(1),
				event.InputRefusedPayload{InputID: "release:sale", InputType: event.FillEventType, Reason: "r"})
		},
		"invalid outcome": func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-failed:x", day(1),
				event.InputProcessingFailedPayload{InputID: "first", InputType: event.FillEventType, Outcome: "fine", Reason: "r"})
			s.out[len(s.out)-1].ID = "input-failed:x"
		},
	}
	for name, mark := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 5)
			mark(s)
			got, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range ofKind(got, report.KindSaleFilled) {
				if strings.Contains(n.Body, "still to fill") {
					t.Errorf("a mark tied to no input left a firm remainder: %s", n.Body)
				}
			}
		})
	}
}

// An earlier fill notice, written once the whole log is read, states no
// remainder later fills have overtaken (docs/manual/alerts-and-dashboard.md,
// "What triggers an alert").
func TestAnEarlierFillNoticeStatesNoStaleRemainder(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 5)
	s.twFill(2, "rest", "sale", 15)
	notices := ofKind(alertsOf(t, s), report.KindSaleFilled)
	if len(notices) != 2 {
		t.Fatalf("want two fill notices, got %+v", notices)
	}
	if strings.Contains(notices[0].Body, "15 still to fill") || !strings.Contains(notices[0].Body, "complete") {
		t.Errorf("the first notice states a stale remainder: %s", notices[0].Body)
	}
}

// While the sale is still short after later fills, an earlier notice states
// the remainder from the count those fills bring it to.
func TestAnEarlierFillNoticeStatesTheLatestRemainder(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 5)
	s.twFill(2, "second", "sale", 5)
	notices := ofKind(alertsOf(t, s), report.KindSaleFilled)
	if len(notices) != 2 || !strings.Contains(notices[0].Body, "later fills in the log bring it to 10, so 10 still to fill") {
		t.Errorf("fill notices %+v, want the first stating the latest remainder", notices)
	}
}

// An accepted cancellation of a released sale always pages, even after the
// log counts the sale in full: the count cannot rule out a doubt the log
// shows later, so a full count adds only the late-fill notice and never
// silences the page (docs/manual/alerts-and-dashboard.md, "What triggers an
// alert"; fail closed, AGENTS.md).
func TestACancellationAfterAFullCountStillPages(t *testing.T) {
	cases := map[string]func(*stream){
		"nothing after": func(*stream) {},
		"a later dispute": func(s *stream) {
			s.twFill(3, "f", "sale", 5)
			s.out[len(s.out)-1].ID = "resent"
		},
		"a later unreadable end": func(s *stream) {
			s.lifecycle(3, "end2", "sale", event.OrderLifecycleStatusCanceled)
			s.rewrite(len(s.out)-1, map[string]any{"client_order_id": "sale", "status": 7})
		},
	}
	for name, after := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "f", "sale", 20)
			s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
			after(s)
			got, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			failed := ofKind(got, report.KindSaleFailed)
			if len(failed) != 1 {
				t.Fatalf("want the cancellation paged, got %+v", got)
			}
			if name == "a later dispute" && (strings.Contains(failed[0].Title, "complete") || strings.Contains(failed[0].Body, "complete in the log")) {
				t.Errorf("a doubted full count read complete: %s %s", failed[0].Title, failed[0].Body)
			}
		})
	}
}

// A terminal report naming an order the log planned but never released is
// no report of any released order, so it may be a released sale's under a
// damaged ID: every released sale is in doubt (event.VenueReportNames; ADR
// 0026, point 2, "Boost", clarified 2026-12-16).
func TestAnEndNamingAnUnreleasedPlanDoubtsEverySale(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.salePlanned(0, "unreleased")
	s.twFill(1, "first", "sale", 5)
	s.lifecycle(2, "end", "unreleased", event.OrderLifecycleStatusCanceled)
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range ofKind(got, report.KindSaleFilled) {
		if strings.Contains(n.Body, "still to fill") {
			t.Errorf("a firm remainder after an end naming an unreleased plan: %s", n.Body)
		}
	}
}

// The envelope-only reader trusts no refusal mark on a terminal report: a
// marked cancellation, however marked, still pages the sale, with no firm
// figure (fail closed, AGENTS.md).
func TestEnvelopeReaderPagesAMarkedCancellationWithNoFirmFigure(t *testing.T) {
	cases := map[string]func(*stream){
		"refused": func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:end", day(2),
				event.InputRefusedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Reason: markedReason})
		},
		"refused and processing failed": func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:end", day(2),
				event.InputRefusedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Reason: markedReason})
			s.add(event.InputRefusedEventType, event.InputProcessingFailedVersion, "input-failed:end", day(2),
				event.InputProcessingFailedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Outcome: event.OutcomeProcessingFailed, Reason: "failed"})
		},
	}
	for name, mark := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 5)
			s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
			mark(s)
			got, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			failed := ofKind(got, report.KindSaleFailed)
			if len(failed) != 1 {
				t.Fatalf("want the marked cancellation paged, got %+v", got)
			}
			checkUnreconciledSale(t, failed[0], "5 of 20", "15 unfilled")
		})
	}
}

// A later terminal report that contradicts the release, after an earlier
// one ended the sale, leaves the sale in doubt (fail closed, AGENTS.md).
func TestALaterContradictingEndDoubtsAFailedSale(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.twFill(1, "first", "sale", 5)
	s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.lifecycle(3, "end2", "sale", event.OrderLifecycleStatusCanceled)
	var p event.LimitOrderLifecyclePayload
	if err := json.Unmarshal(s.out[len(s.out)-1].Payload, &p); err != nil {
		t.Fatal(err)
	}
	p.Quantity = 99
	s.rewrite(len(s.out)-1, p)
	failed := ofKind(alertsOf(t, s), report.KindSaleFailed)
	if len(failed) != 1 {
		t.Fatalf("want one failure page, got %+v", failed)
	}
	checkUnreconciledSale(t, failed[0], "5 of 20", "15 unfilled")
}

// A second matching terminal report on a sale already paged as failed sends
// no second page: the sale is paged once (docs/manual/alerts-and-dashboard.md,
// "What triggers an alert").
func TestASecondMatchingEndPagesOnce(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.lifecycle(2, "end2", "sale", event.OrderLifecycleStatusCanceled)
	if failed := ofKind(alertsOf(t, s), report.KindSaleFailed); len(failed) != 1 || !failed[0].At.Equal(day(1)) {
		t.Errorf("want one failure page, from the first report, got %+v", failed)
	}
}

// An order the run's approval carries in its incident's scope may never
// have been released, so a terminal report naming it is no report of a
// released order of this log: it puts every released sale in doubt (fail
// closed, AGENTS.md; event.VenueReportNames).
func TestAnEndNamingACarriedOrderDoubtsEverySale(t *testing.T) {
	s := newStream(t)
	s.approveIncidentAt(0, 7, "operator-run-approved:x", event.EngineStateDegraded, nil, []string{"carried"}, nil)
	s.salePlanned(1, "sale")
	s.saleReleased(1, "sale", true)
	s.twFill(1, "first", "sale", 5)
	s.lifecycle(2, "end", "carried", event.OrderLifecycleStatusCanceled)
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range ofKind(got, report.KindSaleFilled) {
		if strings.Contains(n.Body, "still to fill") {
			t.Errorf("a firm remainder after an end naming a carried order: %s", n.Body)
		}
	}
}

// A mark is written in its input's own group (ADR 0027), so one the
// envelope-only reader cannot place there names every input: a mark naming
// an earlier report across another venue input cannot leave the
// cancellation's figure firm (fail closed, AGENTS.md).
func TestAMisplacedMarkLeavesTheCancellationInDoubt(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "submitted", "sale", event.OrderLifecycleStatusSubmitted)
	s.twFill(2, "first", "sale", 5)
	s.lifecycle(3, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:submitted", day(3),
		event.InputRefusedPayload{InputID: "submitted", InputType: event.OrderLifecycleEventType, Reason: markedReason})
	s.out[len(s.out)-1].CausationID = "submitted"
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	failed := ofKind(got, report.KindSaleFailed)
	if len(failed) != 1 {
		t.Fatalf("want one cancellation page, got %+v", got)
	}
	// The misplaced mark names every input, so the fill counts nothing.
	checkUnreconciledSale(t, failed[0], "0 of 20", "unfilled in the log as a cross-check")
}

// A cancellation the log marks may be one the engine refused, and a sale
// whose report the engine refused may still be working or may be made again
// under a new order reference (risklimit.Gate.RetireSale frees the attempt
// of a sale retired as never sent), so its page never promises that the
// program will not try again (fail closed, AGENTS.md).
func TestAMarkedCancellationPromisesNoEndToTheSale(t *testing.T) {
	s := newStream(t)
	s.salePlanned(0, "sale")
	s.saleReleased(0, "sale", true)
	s.lifecycle(1, "end", "sale", event.OrderLifecycleStatusCanceled)
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:end", day(1),
		event.InputRefusedPayload{InputID: "end", InputType: event.OrderLifecycleEventType, Reason: markedReason})
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	failed := ofKind(got, report.KindSaleFailed)
	if len(failed) != 1 {
		t.Fatalf("want one cancellation page, got %+v", got)
	}
	if strings.Contains(failed[0].Body, "will not try the sale again") || !strings.Contains(failed[0].Body, "open orders") {
		t.Errorf("a marked cancellation promised no further sale: %s", failed[0].Body)
	}
}

// Every input starts a group, even one whose refusal is never marked
// (ADR 0027). A mark outside its group leaves every input in doubt.
func TestAMarkOutsideItsInputsGroupNamesEveryInput(t *testing.T) {
	across := func(boundary func(*stream)) func(*stream) {
		return func(s *stream) {
			s.lifecycle(3, "submitted", "sale", event.OrderLifecycleStatusSubmitted)
			boundary(s)
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:submitted", day(3),
				event.InputRefusedPayload{InputID: "submitted", InputType: event.OrderLifecycleEventType, Reason: markedReason})
		}
	}
	cases := map[string]func(*stream){
		"a later input": func(s *stream) {
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:later", day(3),
				event.InputRefusedPayload{InputID: "later", InputType: event.OrderLifecycleEventType, Reason: markedReason})
			s.lifecycle(4, "later", "sale", event.OrderLifecycleStatusSubmitted)
		},
		"across a retirement": across(func(s *stream) {
			s.add(event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired", day(3),
				event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "other", InstrumentID: "SPY"})
		}),
		"across a broker snapshot": across(func(s *stream) { s.broker(3, "", false) }),
		"across a session close":   across(func(s *stream) { s.sessionClosed(3) }),
	}
	for name, mark := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale")
			s.saleReleased(0, "sale", true)
			s.twFill(1, "first", "sale", 5)
			s.lifecycle(2, "end", "sale", event.OrderLifecycleStatusCanceled)
			mark(s)
			got, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			failed := ofKind(got, report.KindSaleFailed)
			if len(failed) != 1 || strings.Contains(failed[0].Body, "unfilled in the log as a cross-check") {
				t.Errorf("a mark outside its input's group left a firm figure: %+v", failed)
			}
		})
	}
}
