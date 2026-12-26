package report_test

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const lifecycleAccount = "DU0000001"

func ack(key string, at int) report.Acknowledgement {
	return report.Acknowledgement{AccountID: lifecycleAccount, AlertKey: key, At: at}
}

func incident(key string, class report.LifecycleClass, openedAt int) report.Alert {
	return report.Alert{Key: key, AccountID: lifecycleAccount, Lifecycle: class, OpenedAt: openedAt}
}

func TestAnUnlistedKindIsOpen(t *testing.T) {
	a := report.Alert{Key: "a-kind-nobody-listed@" + lifecycleAccount, AccountID: lifecycleAccount}
	if !report.IncidentOpen(a, nil) {
		t.Fatal("an alert with no lifecycle class is not open; want open (fail closed)")
	}
	a.Acknowledged = true
	if !report.IncidentOpen(a, []report.Acknowledgement{ack(a.Key, 5)}) {
		t.Fatal("an acknowledged alert with no lifecycle class is not open; want open")
	}
	a.History, a.Ended = true, true
	if !report.IncidentOpen(a, nil) {
		t.Fatal("an ended alert with no lifecycle class is not open; want open")
	}
}

func TestAnIncidentWithNoEndingRecordIsOpenUntilAcknowledged(t *testing.T) {
	a := incident("refusal:risk-order-refused:c1", report.LifecycleAcknowledge, 3)
	if !report.IncidentOpen(a, nil) {
		t.Fatal("unacknowledged incident is not open")
	}
	other := report.Acknowledgement{AccountID: "DU0000002", AlertKey: a.Key, At: 4}
	if !report.IncidentOpen(a, []report.Acknowledgement{other}) {
		t.Fatal("another account's acknowledgement closed the incident")
	}
	if !report.IncidentOpen(a, []report.Acknowledgement{ack("refusal:risk-order-refused:c2", 4)}) {
		t.Fatal("an acknowledgement of another key closed the incident")
	}
	if report.IncidentOpen(a, []report.Acknowledgement{ack(a.Key, 4)}) {
		t.Fatal("this account's acknowledgement of the key did not close the incident")
	}
	// The flag alone is not the end: only an acknowledgement the fold reads.
	a.Acknowledged = true
	if !report.IncidentOpen(a, nil) {
		t.Fatal("the Acknowledged flag closed an incident with no acknowledgement record")
	}
	// An alert with no account cannot be matched to an acknowledgement.
	b := incident(a.Key, report.LifecycleAcknowledge, 3)
	b.AccountID = ""
	if !report.IncidentOpen(b, []report.Acknowledgement{{AlertKey: a.Key, At: 4}}) {
		t.Fatal("an alert with no account closed on an acknowledgement with no account")
	}
}

func TestAnAcknowledgementBeforeTheIncidentDoesNotCloseIt(t *testing.T) {
	for _, class := range []report.LifecycleClass{report.LifecycleAcknowledge, report.LifecycleRepeat, report.LifecycleOwnOrAcknowledge} {
		a := incident("sale-failed:s1", class, 7)
		for _, at := range []int{2, 7} {
			if !report.IncidentOpen(a, []report.Acknowledgement{ack(a.Key, at)}) {
				t.Fatalf("class %v: an acknowledgement at %d, not after the opening record at 7, closed it", class, at)
			}
		}
		if report.IncidentOpen(a, []report.Acknowledgement{ack(a.Key, 2), ack(a.Key, 8)}) {
			t.Fatalf("class %v: an acknowledgement after the opening record did not close it", class)
		}
	}
}

func TestAnAcknowledgementDoesNotCloseAFamilyWithItsOwnEnd(t *testing.T) {
	for _, class := range []report.LifecycleClass{report.LifecycleOwn, report.LifecycleStanding} {
		a := incident("snapshot-record-unread:r1@"+lifecycleAccount, class, 1)
		a.Acknowledged = true
		if !report.IncidentOpen(a, []report.Acknowledgement{ack(a.Key, 9)}) {
			t.Fatalf("class %v: an acknowledgement closed a family with its own end", class)
		}
		// History alone is the delivery meaning, not the incident's end.
		a.History, a.Ended = true, true
		if !report.IncidentOpen(a, nil) {
			t.Fatalf("class %v: History/Ended closed the incident without IncidentEnded", class)
		}
		a.IncidentEnded = true
		if report.IncidentOpen(a, nil) {
			t.Fatalf("class %v: the family's own end did not close it", class)
		}
	}
}

func TestAHeldPingFamilyEndsOnItsOwnEndOrAnAcknowledgement(t *testing.T) {
	a := incident("sell-ended:o1@"+lifecycleAccount, report.LifecycleOwnOrAcknowledge, 2)
	if !report.IncidentOpen(a, nil) {
		t.Fatal("not open with neither end")
	}
	if report.IncidentOpen(a, []report.Acknowledgement{ack(a.Key, 3)}) {
		t.Fatal("this account's acknowledgement did not end it")
	}
	a.IncidentEnded = true
	if report.IncidentOpen(a, nil) {
		t.Fatal("its own end did not end it")
	}
}

func TestARepeatingAlertIsOpenUntilAcknowledged(t *testing.T) {
	a := incident("reconciliation@"+lifecycleAccount, report.LifecycleRepeat, 1)
	if !report.IncidentOpen(a, nil) {
		t.Fatal("unacknowledged repeating alert is not open")
	}
	if report.IncidentOpen(a, []report.Acknowledgement{ack(a.Key, 2)}) {
		t.Fatal("acknowledged repeating alert is still open")
	}
}

func TestNoticesAndOperationalAlertsAreNeverOpen(t *testing.T) {
	for _, class := range []report.LifecycleClass{report.LifecycleNotice, report.LifecycleOperational} {
		if report.IncidentOpen(incident("order-acknowledged:o1", class, 1), nil) {
			t.Fatalf("class %v is open", class)
		}
	}
}

func TestAnUnknownLifecycleClassValueIsOpen(t *testing.T) {
	if !report.IncidentOpen(incident("x", report.LifecycleClass(250), 1), []report.Acknowledgement{ack("x", 2)}) {
		t.Fatal("a class value the fold does not name is not open")
	}
}

func TestOpenIncidentsKeepsOnlyTheOpenOnesInOrder(t *testing.T) {
	in := []report.Alert{
		incident("n", report.LifecycleNotice, 1),
		incident("a", report.LifecycleAcknowledge, 1),
		incident("u", report.LifecycleUnlisted, 1),
		incident("r", report.LifecycleRepeat, 1),
	}
	got := report.OpenIncidents(in, []report.Acknowledgement{ack("r", 2)})
	if len(got) != 2 || got[0].Key != "a" || got[1].Key != "u" {
		t.Fatalf("open incidents = %+v, want a then u", got)
	}
}

func TestAcknowledgementsAreReadWithTheirAccountKeyAndPosition(t *testing.T) {
	s := newStream(t)
	s.ack("ack:1", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: "k1", AcknowledgedBy: "owner", AcknowledgedAt: day(1)})
	s.ack("ack:2", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "ira", AlertKey: "k2", AcknowledgedBy: "owner", AcknowledgedAt: day(1)})
	got, err := report.Acknowledgements(s.out)
	if err != nil {
		t.Fatal(err)
	}
	want := []report.Acknowledgement{{AccountID: "joint", AlertKey: "k1", At: 1}, {AccountID: "ira", AlertKey: "k2", At: 2}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("acknowledgements = %+v, want %+v", got, want)
	}
}

func TestAnUnreadableAcknowledgementRefusesTheLifecycle(t *testing.T) {
	s := newStream(t)
	s.ack("ack:bad", event.AlertAcknowledgedSchemaVersion+99, event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: "k1", AcknowledgedBy: "owner", AcknowledgedAt: day(1)})
	if _, err := report.Acknowledgements(s.out); err == nil {
		t.Fatal("an unreadable acknowledgement was skipped; want an error (fail closed)")
	}
	s = newStream(t)
	s.ack("ack:empty", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "joint"})
	if _, err := report.Acknowledgements(s.out); err == nil {
		t.Fatal("an invalid acknowledgement was skipped; want an error (fail closed)")
	}
}

// TestAMarginAlarmIsOpenWhileItIsTheAccountsLatestLevel: a margin-cushion
// alarm ends when the account's next alarm record comes; a clear is a
// notice; another account's record ends nothing and is itself open.
func TestAMarginAlarmIsOpenWhileItIsTheAccountsLatestLevel(t *testing.T) {
	s := newStream(t)
	s.marginAlarm(0, "u", event.MarginAlarmUrgent)
	s.marginAlarm(1, "w", event.MarginAlarmWarning)
	got := ofKind(alertsOf(t, s), report.KindMarginAlarm)
	if len(got) != 2 || report.IncidentOpen(got[0], nil) || !report.IncidentOpen(got[1], nil) {
		t.Fatalf("urgent then warning: open = %v, want the warning only", openFlags(got))
	}
	s.marginAlarm(2, "c", event.MarginAlarmClear)
	got = ofKind(alertsOf(t, s), report.KindMarginAlarm)
	if len(got) != 3 || report.IncidentOpen(got[1], nil) || report.IncidentOpen(got[2], nil) || got[2].Lifecycle != report.LifecycleNotice {
		t.Fatalf("then clear: open = %v, want none and the clear a notice", openFlags(got))
	}

	o := newStream(t)
	o.marginAlarm(0, "u", event.MarginAlarmUrgent)
	other := event.MarginAlarmPayload{AccountID: "ira", SnapshotID: "broker:x", AsOf: day(1), Level: event.MarginAlarmClear, Cause: event.MarginAlarmCauseRatio,
		ExcessLiquidity: 2000, NetLiquidation: 4000, Ratio: 0.5, ReadingSet: true, LastReadingAt: day(1), LastReadingSet: true,
		Warning: 0.4, Urgent: 0.2, StaleMinutes: 30, Detail: "excess liquidity 50% of net liquidation"}
	o.add(event.MarginAlarmEventType, event.MarginAlarmSchemaVersion, "alarm:other", day(1), other)
	got = ofKind(alertsOf(t, o), report.KindMarginAlarm)
	if len(got) != 2 || !report.IncidentOpen(got[0], nil) || !report.IncidentOpen(got[1], nil) {
		t.Fatalf("another account's clear: open = %v, want both open", openFlags(got))
	}
}

func openFlags(alerts []report.Alert) []bool {
	out := make([]bool, len(alerts))
	for i, a := range alerts {
		out[i] = report.IncidentOpen(a, nil)
	}
	return out
}

func withheldRuns(t *testing.T, s *stream) []report.Alert {
	t.Helper()
	var out []report.Alert
	for _, a := range alertsOf(t, s) {
		if a.Kind == report.KindWithheld || a.Kind == report.KindMissingData {
			out = append(out, a)
		}
	}
	return out
}

// TestAWithheldRunIsOpenUnlessItsReasonIsExcluded: only the routine
// insufficient-trend-history run is not open; any other reason is (an
// unrecognised reason refuses the log, so it cannot be built here).
func TestAWithheldRunIsOpenUnlessItsReasonIsExcluded(t *testing.T) {
	s := newStream(t)
	s.withheld(0, event.WithheldMissingBars)
	s.withheld(1, event.WithheldMissingBars)
	s.withheld(2, event.WithheldInsufficientTrendHistory)
	s.withheld(3, event.WithheldLabelsMissing)
	got := withheldRuns(t, s)
	if len(got) != 3 {
		t.Fatalf("withheld runs = %+v, want three", got)
	}
	if want := []bool{true, false, true}; openFlags(got)[0] != want[0] || openFlags(got)[1] != want[1] || openFlags(got)[2] != want[2] {
		t.Fatalf("open = %v, want %v", openFlags(got), want)
	}
}

// TestADecidedOutcomeEndsEveryEarlierWithheldRun: a later Boost decision for
// the account ends each earlier run, and this account's acknowledgement of
// the key ends one too.
func TestADecidedOutcomeEndsEveryEarlierWithheldRun(t *testing.T) {
	s := newStream(t)
	s.withheld(0, event.WithheldMissingBars)
	s.withheld(1, event.WithheldAllUnaffordable)
	runs := withheldRuns(t, s)
	if len(runs) != 2 || !report.IncidentOpen(runs[0], nil) || !report.IncidentOpen(runs[1], nil) {
		t.Fatalf("before the decision: open = %v, want both", openFlags(runs))
	}
	acks := []report.Acknowledgement{{AccountID: "joint", AlertKey: runs[0].Key, At: len(s.out)}}
	if report.IncidentOpen(runs[0], acks) || !report.IncidentOpen(runs[1], acks) {
		t.Fatal("this account's acknowledgement of the first run's key does not end only that run")
	}
	s.decided(2, 0.98)
	runs = withheldRuns(t, s)
	if report.IncidentOpen(runs[0], nil) || report.IncidentOpen(runs[1], nil) {
		t.Fatalf("after a later decided session: open = %v, want none", openFlags(runs))
	}
}

// TestAWithheldRunIgnoresADecisionOfAnotherAccountOrEarlierSessionAndNoPageIsLost
func TestAWithheldRunIgnoresADecisionOfAnotherAccountOrEarlierSessionAndNoPageIsLost(t *testing.T) {
	s := newStream(t)
	s.withheld(2, event.WithheldMissingBars)
	s.decidedFor("ira", 3, 0.98)
	s.add(event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:early", day(3),
		event.TargetsDecidedPayload{AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: day(3), SessionPeriodEnd: day(1),
			Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 0.98}},
			Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100}})
	s.add(event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:same", day(3),
		event.TargetsDecidedPayload{AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: day(3), SessionPeriodEnd: day(2),
			Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 0.98}},
			Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100}})
	runs := withheldRuns(t, s)
	if len(runs) != 1 || !report.IncidentOpen(runs[0], nil) {
		t.Fatalf("open = %v, want the run open", openFlags(runs))
	}
	// The paging fold is unchanged: the next withhold still pages.
	s.withheld(4, event.WithheldMissingBars)
	if runs = withheldRuns(t, s); len(runs) != 2 || !report.IncidentOpen(runs[1], nil) {
		t.Fatalf("the next withhold: runs = %+v", runs)
	}
}

// TestAnInformationalCashReadClosesOnlyOnItsOwnInputsDecision: the read ends
// when a result for its own input decides it, or on this account's
// acknowledgement; another input's result ends nothing.
func TestAnInformationalCashReadClosesOnlyOnItsOwnInputsDecision(t *testing.T) {
	explained := func(s *stream, n int, input string) {
		s.add(event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "reconciliation-result:joint:explained:"+input, day(n), event.ReconciliationResultPayload{
			AccountID: "joint", ReconciliationID: "close:" + input, InputID: input, AnchorID: "snapshot:0",
			Classification: event.ReconciliationExplained, Action: event.ReconciliationActionContinue, CashCompared: true, Currency: "USD",
			Components: []event.ReconciliationComponent{
				{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 150000, Observed: 150000, Explanations: []string{"cash-movement:1"}, Explained: true},
			},
			Detail: "explained: the cash difference the reader has since recorded",
		})
	}
	s := newStream(t)
	s.pendingRead(1, "reconciliation:1", 50000, "")
	got := ofKind(alertsOf(t, s), report.KindReconciliation)
	if len(got) != 1 || got[0].Attention() != report.ForInformation || !report.IncidentOpen(got[0], nil) {
		t.Fatalf("pending read: %+v, want one open read for information", got)
	}
	if report.IncidentOpen(got[0], []report.Acknowledgement{{AccountID: "joint", AlertKey: got[0].Key, At: len(s.out)}}) {
		t.Fatal("this account's acknowledgement did not end the read")
	}
	explained(s, 2, "reconciliation:9")
	if got = ofKind(alertsOf(t, s), report.KindReconciliation); !report.IncidentOpen(got[0], nil) {
		t.Fatal("another input's result ended the read")
	}
	explained(s, 3, "reconciliation:1")
	if got = ofKind(alertsOf(t, s), report.KindReconciliation); report.IncidentOpen(got[0], nil) {
		t.Fatal("its own input's decision did not end the read")
	}
}

// TestAnIncidentWithNoOpeningPositionIsNotClosedByAnAcknowledgement: with no
// position for the opening record the fold cannot order an acknowledgement
// after it, so none counts (fail closed).
func TestAnIncidentWithNoOpeningPositionIsNotClosedByAnAcknowledgement(t *testing.T) {
	a := incident("refusal:r1", report.LifecycleAcknowledge, 0)
	if !report.IncidentOpen(a, []report.Acknowledgement{ack(a.Key, 9)}) {
		t.Fatal("an acknowledgement closed an incident with no opening position")
	}
}

// TestAnAcknowledgeIncidentFromTheLogEndsOnlyOnALaterAcknowledgement: a
// refusal built from the log is of the acknowledge class with its record's
// position, so only this account's acknowledgement recorded after it ends it.
func TestAnAcknowledgeIncidentFromTheLogEndsOnlyOnALaterAcknowledgement(t *testing.T) {
	s := newStream(t)
	s.ack("ack:early", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: "refusal:refuse:c1", AcknowledgedBy: "owner", AcknowledgedAt: day(1)})
	s.refused(1, "c1", event.RefusedPriceBand)
	got := ofKind(alertsOf(t, s), report.KindRefusal)
	if len(got) != 1 || got[0].Key != "refusal:refuse:c1" || got[0].Lifecycle != report.LifecycleAcknowledge {
		t.Fatalf("refusal alerts = %+v", got)
	}
	acks, err := report.Acknowledgements(s.out)
	if err != nil || !report.IncidentOpen(got[0], acks) {
		t.Fatalf("an acknowledgement before the refusal ended it (err %v)", err)
	}
	s.ack("ack:late", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "ira", AlertKey: got[0].Key, AcknowledgedBy: "owner", AcknowledgedAt: day(2)})
	if acks, _ = report.Acknowledgements(s.out); !report.IncidentOpen(got[0], acks) {
		t.Fatal("another account's acknowledgement ended it")
	}
	s.ack("ack:late2", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: got[0].Key, AcknowledgedBy: "owner", AcknowledgedAt: day(2)})
	if acks, _ = report.Acknowledgements(s.out); report.IncidentOpen(got[0], acks) {
		t.Fatal("this account's later acknowledgement did not end it")
	}
}

// TestASellEndedUnsoldIsOpenUntilALaterSessionIsDecided: the sell's incident
// ends on the reader's supersession (a later decided session), and not on a
// withheld decision or the sell's own withheld-picks copy.
func TestASellEndedUnsoldIsOpenUntilALaterSessionIsDecided(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-sell-a")
	run.momentumDecision(sell.Tag, 1, event.TargetsOutcomeDecided)
	run.session(0)
	run.release(0, sell)
	run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
	got := sellEnded(t, run)
	if len(got) != 1 || got[0].Lifecycle != report.LifecycleOwnOrAcknowledge || !report.IncidentOpen(got[0], nil) {
		t.Fatalf("ended sell = %+v, want open", got)
	}
	run.momentumDecision(sell.Tag+":withheld-picks", 1, event.TargetsOutcomeDecided)
	run.momentumDecision("targets:withheld", 2, event.TargetsOutcomeWithheld)
	if got = sellEnded(t, run); !report.IncidentOpen(got[0], nil) {
		t.Fatal("its own withheld-picks copy or a withheld decision ended the sell")
	}
	run.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
	if got = sellEnded(t, run); report.IncidentOpen(got[0], nil) {
		t.Fatal("a later decided session did not end the sell")
	}
}

// TestAFailedSaleFromTheLogEndsOnlyOnThisAccountsLaterAcknowledgement: a
// failed sale keeps the position of the record that opened it, so only this
// account's acknowledgement naming its key, recorded after it, ends it
// (docs/manual/alerts-and-dashboard.md, "When an incident ends").
func TestAFailedSaleFromTheLogEndsOnlyOnThisAccountsLaterAcknowledgement(t *testing.T) {
	s := newStream(t)
	s.ack("ack:early", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: "sale-failed:sale-a@joint", AcknowledgedBy: "owner", AcknowledgedAt: day(1)})
	s.failedSale(2)
	got := ofKind(alertsOf(t, s), report.KindSaleFailed)
	if len(got) != 1 || got[0].Key != "sale-failed:sale-a@joint" || got[0].Lifecycle != report.LifecycleAcknowledge {
		t.Fatalf("failed-sale alerts = %+v", got)
	}
	acks, err := report.Acknowledgements(s.out)
	if err != nil || !report.IncidentOpen(got[0], acks) {
		t.Fatalf("an acknowledgement before the failed sale ended it (err %v)", err)
	}
	s.ack("ack:other", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "ira", AlertKey: got[0].Key, AcknowledgedBy: "owner", AcknowledgedAt: day(3)})
	if acks, _ = report.Acknowledgements(s.out); !report.IncidentOpen(got[0], acks) {
		t.Fatal("another account's acknowledgement ended it")
	}
	s.ack("ack:late", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: got[0].Key, AcknowledgedBy: "owner", AcknowledgedAt: day(3)})
	if acks, _ = report.Acknowledgements(s.out); report.IncidentOpen(got[0], acks) {
		t.Fatal("this account's later acknowledgement did not end it")
	}
}

// TestAnotherAccountsMarginAlarmIsNotEndedByThisAccountsLaterAlarm: this
// account's alarm ends only alarms its own records opened.
func TestAnotherAccountsMarginAlarmIsNotEndedByThisAccountsLaterAlarm(t *testing.T) {
	s := newStream(t)
	other := event.MarginAlarmPayload{AccountID: "ira", SnapshotID: "broker:x", AsOf: day(0), Level: event.MarginAlarmUrgent, Cause: event.MarginAlarmCauseRatio,
		ExcessLiquidity: 2000, NetLiquidation: 4000, Ratio: 0.5, ReadingSet: true, LastReadingAt: day(0), LastReadingSet: true,
		Warning: 0.4, Urgent: 0.2, StaleMinutes: 30, Detail: "excess liquidity 50% of net liquidation"}
	s.add(event.MarginAlarmEventType, event.MarginAlarmSchemaVersion, "alarm:other", day(0), other)
	s.marginAlarm(1, "u", event.MarginAlarmUrgent)
	got := ofKind(alertsOf(t, s), report.KindMarginAlarm)
	if len(got) != 2 || !report.IncidentOpen(got[0], nil) || !report.IncidentOpen(got[1], nil) {
		t.Fatalf("another account's alarm then this account's: open = %v, want both open", openFlags(got))
	}
}
