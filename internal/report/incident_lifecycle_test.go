package report_test

import (
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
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

func checkSnapshotIncident(t *testing.T, pages []report.Alert, ended bool) {
	t.Helper()
	if len(pages) != 1 {
		t.Fatalf("got %d pages, want one", len(pages))
	}
	a := pages[0]
	acks := []report.Acknowledgement{{AccountID: a.AccountID, AlertKey: a.Key, At: a.OpenedAt + 1}}
	if a.Lifecycle != report.LifecycleOwn || a.IncidentEnded != ended || report.IncidentOpen(a, nil) == ended || report.IncidentOpen(a, acks) == ended {
		t.Errorf("%s: class %v, ended %v, open %v, want own end, ended %v even with acknowledgement", a.Key, a.Lifecycle, a.IncidentEnded, report.IncidentOpen(a, nil), ended)
	}
}

func TestAnUnreadSnapshotRecordClosesOnlyOnALaterUnrefusedSnapshotOfTheAccount(t *testing.T) {
	for _, tc := range []struct {
		name string
		next func(*stream)
		ends bool
	}{
		{"later", func(s *stream) { s.fullSnapshot("joint", 3) }, true},
		{"another account", func(s *stream) { s.fullSnapshot("ira", 3) }, false},
		{"not later", func(s *stream) { s.fullSnapshot("joint", 1) }, false},
		{"another unread", func(s *stream) { s.fullSnapshot("joint", 3, unknownComponent) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStream(t)
			s.fullSnapshot("joint", 1)
			s.fullSnapshot("joint", 2, unknownComponent)
			tc.next(s)
			checkSnapshotIncident(t, unreadRecordPages(t, s), tc.ends)
		})
	}
}

func TestASellEndedStaysOpenOnARecordThatDecidesNoLaterSession(t *testing.T) {
	for _, name := range []string{"withheld", "another account", "own decision again", "clearance", "decided input", "before end", "missing own decision", "own decision only an input"} {
		t.Run(name, func(t *testing.T) {
			r := &logRun{t: t}
			o := iraSell("tw-sell-a")
			if name != "missing own decision" {
				r.momentumDecision(o.Tag, 1, event.TargetsOutcomeDecided)
				if name == "own decision only an input" {
					r.out[0].Kind = journal.KindInput
				}
			}
			r.session(0)
			r.release(0, o)
			if name == "before end" {
				r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
			}
			r.sellCancel(day(1), o, event.OrderLifecycleStatusCanceled)
			switch name {
			case "withheld":
				r.momentumDecision("targets:next", 3, event.TargetsOutcomeWithheld)
			case "another account":
				p := iraDecision(3)
				p.AccountID = "other-account"
				r.add(journal.KindDecision, event.TargetsDecidedEventType, p.SchemaVersion(), "targets:next", monthEnd(3), p)
			case "own decision again":
				r.momentumDecision(o.Tag, 1, event.TargetsOutcomeDecided)
			case "clearance":
				working := iraSell("tw-sell-b")
				working.InstrumentID = "BBB"
				r.release(0, working)
				r.add(journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", day(2),
					event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: day(2), DecisionID: o.Tag, ClientOrderIDs: []string{working.ClientOrderID}, Operator: "owner", Detail: "sold by hand"})
			case "decided input":
				r.add(journal.KindInput, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:next", monthEnd(3), iraDecision(3))
			case "missing own decision", "own decision only an input":
				r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
			}
			got := sellEnded(t, r)
			if len(got) != 1 || !report.IncidentOpen(got[0], nil) {
				t.Fatalf("open = %v, want the sell still open", openFlags(got))
			}
			if name == "decided input" && !got[0].History {
				t.Error("lifecycle changed the dashboard history flag")
			}
		})
	}
}

func TestAFailedReadingNotYetPagedIsOpen(t *testing.T) {
	check := func(t *testing.T, s *stream, want bool) {
		t.Helper()
		alerts, _, unpaged, err := report.JournalAlertsWithLifecycle(s.out, entriesOf(s), iraInstance)
		if err != nil {
			t.Fatal(err)
		}
		if unpaged != want {
			t.Errorf("after %s: unpaged failure = %v, want %v", s.out[len(s.out)-1].ID, unpaged, want)
		}
		if pages := ofKind(alerts, report.KindCloseReadingFailed); len(pages) != 0 {
			t.Errorf("unexpected close-reading pages: %v", pages)
		}
	}
	s := newIRAStream(t)
	check(t, s, false)
	s.reading("broker:1", openOrder, day(1))
	check(t, s, true)
	s.mark(day(1))
	check(t, s, true)
	s.closed(day(1), event.WithheldStaleAccountSnapshot)
	check(t, s, true)
	s.reading("broker:2", "", day(2))
	s.markSnapshot("input-refused")
	check(t, s, true)
	s.reading("broker:3", "", day(3))
	check(t, s, false)

	s = newIRAStream(t)
	s.batch(1, openOrder, "")
	alerts, _, unpaged, err := report.JournalAlertsWithLifecycle(s.out, entriesOf(s), iraInstance)
	if err != nil || unpaged || len(report.OpenIncidents(ofKind(alerts, report.KindCloseReadingFailed), nil)) != 1 {
		t.Fatalf("settled batch: want one open page and no unpaged failure, got %v, %v, %v", alerts, unpaged, err)
	}
}

func oneIncident(t *testing.T, alerts []report.Alert, kind report.Kind, class report.LifecycleClass, open bool) report.Alert {
	t.Helper()
	got := ofKind(alerts, kind)
	if len(got) != 1 {
		t.Fatalf("%s: got %d alerts, want one", kind, len(got))
	}
	a := got[0]
	if a.Lifecycle != class || report.IncidentOpen(a, nil) != open {
		t.Errorf("%s: class %v open %v, want class %v open %v", a.Key, a.Lifecycle, report.IncidentOpen(a, nil), class, open)
	}
	return a
}

func TestASaleInProgressIsOpenUntilCompleteOrEnded(t *testing.T) {
	for _, name := range []string{"filled", "terminal", "refused", "complete after terminal", "dry run", "retired", "other sale", "disputed", "earlier refusal"} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.salePlanned(0, "sale-a")
			if name == "earlier refusal" {
				s.saleRefused(0, "sale-a", event.RefusedBrokerHolding)
			}
			s.saleReleased(0, "sale-a", name != "dry run")
			if name == "dry run" {
				oneIncident(t, alertsOf(t, s), report.KindSaleSent, report.LifecycleNotice, false)
				return
			}
			const sent = report.LifecycleOwnOrAcknowledge
			first := oneIncident(t, alertsOf(t, s), report.KindSaleSent, sent, true)
			switch name {
			case "filled", "disputed":
				s.twFill(1, "a", "sale-a", 8)
				partial := alertsOf(t, s)
				oneIncident(t, partial, report.KindSaleSent, sent, true)
				oneIncident(t, partial, report.KindSaleFilled, report.LifecycleNotice, false)
				s.twFill(2, "b", "sale-a", 12)
				if name == "disputed" {
					s.twFill(2, "b", "sale-a", 11)
				}
			case "terminal", "complete after terminal":
				s.lifecycle(1, "end", "sale-a", event.OrderLifecycleStatusCanceled)
				if name == "complete after terminal" {
					s.twFill(2, "a", "sale-a", 20)
				}
			case "refused":
				s.saleRefused(1, "sale-a", event.RefusedBrokerHolding)
			case "other sale":
				s.salePlanned(1, "sale-b")
				s.saleRefused(1, "sale-b", event.RefusedBrokerHolding)
			case "retired":
				s.retiredUnsent("sale-a", "joint")
			}
			alerts := alertsOf(t, s)
			open := name == "retired" || name == "other sale" || name == "disputed" || name == "earlier refusal"
			a := oneIncident(t, alerts, report.KindSaleSent, sent, open)
			if a.Key != first.Key || a.History || a.Ended || a.IncidentEnded == open {
				t.Errorf("release: key %s, history %v ended %v incident ended %v", a.Key, a.History, a.Ended, a.IncidentEnded)
			}
			switch name {
			case "terminal":
				oneIncident(t, alerts, report.KindSaleFailed, report.LifecycleAcknowledge, true)
			case "refused":
				oneIncident(t, alerts, report.KindSaleByHand, report.LifecycleAcknowledge, true)
			case "complete after terminal":
				oneIncident(t, alerts, report.KindSaleFailed, report.LifecycleNotice, false)
				oneIncident(t, alerts, report.KindSaleFilled, report.LifecycleNotice, false)
			case "retired":
				s.acknowledgeIncident("joint", a.Key)
				if report.IncidentOpen(a, logAcks(t, s)) {
					t.Error("a retired sale stayed open after acknowledgement")
				}
			}
		})
	}
}

func (s *stream) acknowledgeIncident(account, key string) {
	s.ack("ack:"+account+":"+key, event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{AccountID: account, AlertKey: key, AcknowledgedBy: "owner", AcknowledgedAt: day(4)})
}

func logAcks(t *testing.T, s *stream) []report.Acknowledgement {
	t.Helper()
	acks, err := report.Acknowledgements(s.out)
	if err != nil {
		t.Fatal(err)
	}
	return acks
}

func TestRepeatedRecordsNeitherOpenNorCloseAnIncidentTwice(t *testing.T) {
	t.Run("sale", func(t *testing.T) {
		s := newStream(t)
		s.salePlanned(0, "sale-a")
		s.saleReleased(0, "sale-a", true)
		first := oneIncident(t, alertsOf(t, s), report.KindSaleSent, report.LifecycleOwnOrAcknowledge, true)
		s.saleReleased(0, "sale-a", true)
		s.twFill(1, "part", "sale-a", 10)
		s.twFill(1, "part", "sale-a", 10)
		got := alertsOf(t, s)
		oneIncident(t, got, report.KindSaleFilled, report.LifecycleNotice, false)
		if open := report.OpenIncidents(got, nil); len(open) != 1 || open[0].Key != first.Key {
			t.Errorf("after duplicate release and fill: %d open, want original sale only", len(open))
		}
		s.lifecycle(2, "end", "sale-a", event.OrderLifecycleStatusCanceled)
		s.lifecycle(2, "end", "sale-a", event.OrderLifecycleStatusCanceled)
		got = alertsOf(t, s)
		oneIncident(t, got, report.KindSaleSent, report.LifecycleOwnOrAcknowledge, false)
		failure := oneIncident(t, got, report.KindSaleFailed, report.LifecycleAcknowledge, true)
		if open := report.OpenIncidents(got, nil); len(open) != 1 || open[0].Key != failure.Key {
			t.Errorf("after duplicate end: %d open, want one failure", len(open))
		}
	})
	t.Run("sell", func(t *testing.T) {
		r := &logRun{t: t}
		o := iraSell("tw-sell-a")
		r.momentumDecision(o.Tag, 1, event.TargetsOutcomeDecided)
		r.release(0, o)
		r.release(0, o)
		r.sellCancel(day(1), o, event.OrderLifecycleStatusCanceled)
		first := oneIncident(t, sellEnded(t, r), report.KindSellEnded, report.LifecycleOwnOrAcknowledge, true)
		r.sellCancel(day(1), o, event.OrderLifecycleStatusCanceled)
		r.momentumDecision(o.Tag, 1, event.TargetsOutcomeDecided)
		if got := report.OpenIncidents(sellEnded(t, r), nil); len(got) != 1 || got[0].Key != first.Key || got[0].OpenedAt != first.OpenedAt {
			t.Error("duplicate end or decision changed the sell incident")
		}
	})
	t.Run("unread run", func(t *testing.T) {
		s := newStream(t)
		s.fullSnapshot("joint", 1, unknownComponent)
		first := oneIncident(t, alertsOf(t, s), report.KindSnapshotRecordUnread, report.LifecycleOwn, true)
		s.fullSnapshot("joint", 2, unknownComponent)
		if got := report.OpenIncidents(unreadRecordPages(t, s), nil); len(got) != 1 || got[0].Key != first.Key {
			t.Error("unread run changed incident")
		}
		s.fullSnapshot("joint", 3)
		s.fullSnapshot("joint", 4)
		if got := oneIncident(t, alertsOf(t, s), report.KindSnapshotRecordUnread, report.LifecycleOwn, false); got.Key != first.Key {
			t.Error("recovery changed incident key")
		}
	})
}

func TestAnAcknowledgementClosesAnUnreadReportButNoAppendedFamilyWithItsOwnEnd(t *testing.T) {
	t.Run("venue report and corrected retirement", func(t *testing.T) {
		s := newStream(t)
		s.salePlanned(0, "sale-a")
		s.saleReleased(0, "sale-a", true)
		s.retiredUnsent("sale-a", "joint")
		const retired = "order-retired-reported:sale-a@joint"
		s.acknowledgeIncident("joint", retired)
		opening := len(s.out)
		s.lifecycle(2, "late", "sale-a", event.OrderLifecycleStatusSubmitted)
		s.acknowledgeIncident("ira", retired)
		alerts, orders, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
		if err != nil {
			t.Fatal(err)
		}
		notices := report.UnacknowledgedAlertsFor(event.TargetWeightStrategyBoost, orders, day(4), 1, func(string) bool { return false })
		corrected := oneIncident(t, notices, report.KindRetired, report.LifecycleAcknowledge, true)
		unread := oneIncident(t, alerts, report.KindVenueReportUnread, report.LifecycleAcknowledge, true)
		if corrected.Key != retired || corrected.OpenedAt != opening || unread.OpenedAt != opening || !report.IncidentOpen(corrected, logAcks(t, s)) {
			t.Errorf("corrected retirement %s opened at %d, report at %d, want both open at %d", corrected.Key, corrected.OpenedAt, unread.OpenedAt, opening)
		}
		s.acknowledgeIncident("joint", unread.Key)
		if acks := logAcks(t, s); report.IncidentOpen(unread, acks) || !report.IncidentOpen(corrected, acks) {
			t.Error("acknowledging the report must close only the report")
		}
		s.acknowledgeIncident("joint", retired)
		if report.IncidentOpen(corrected, logAcks(t, s)) {
			t.Error("acknowledged corrected retirement still open")
		}
	})
	t.Run("retirement notice opens on the second piece of evidence", func(t *testing.T) {
		for _, reported := range []bool{false, true} {
			r := &logRun{t: t}
			r.session(0)
			o := releasedOrder("tw-1", event.TradingModePaper)
			r.release(0, o)
			if reported {
				r.add(journal.KindInput, event.OrderLifecycleEventType, 99, "bad", day(1), event.LimitOrderLifecyclePayload{ClientOrderID: o.ClientOrderID})
			}
			opening := len(r.out)
			r.sellRetire(day(2), o)
			class := report.LifecycleNotice
			if reported {
				class = report.LifecycleAcknowledge
				r.acknowledge(o, day(3))
			}
			// Without a known strategy the reader can accept retirement
			// even after a report it cannot read (OrderLifecycles).
			orders, _, err := report.OrderLifecycles(r.out, "")
			if err != nil {
				t.Fatal(err)
			}
			notices := report.UnacknowledgedAlerts(orders, day(4), 1, func(string) bool { return false })
			a := oneIncident(t, notices, report.KindRetired, class, reported)
			if a.OpenedAt != opening {
				t.Errorf("%s opened at %d, want retirement at %d", a.Key, a.OpenedAt, opening)
			}
		}
	})
	t.Run("clearance", func(t *testing.T) {
		s := newStream(t)
		s.add(event.RebalanceClearedEventType, 99, "clear", day(1), event.RebalanceClearedPayload{AccountID: "joint"})
		s.acknowledgeIncident("joint", "venue-report-unread:clear@joint")
		alerts, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
		if err != nil {
			t.Fatal(err)
		}
		a := oneIncident(t, alerts, report.KindVenueReportUnread, report.LifecycleAcknowledge, true)
		if a.Acknowledged || report.IncidentOpen(a, logAcks(t, s)) {
			t.Error("clearance acknowledgement must end only the incident, leaving delivery unchanged")
		}
	})
	t.Run("sells and overdue order", func(t *testing.T) {
		r := &logRun{t: t, out: newIRAStreamEntries(t)}
		r.seq = uint64(len(r.out))
		r.session(0)
		o := iraSell("tw-sell-a")
		r.release(0, o)
		r.sellCancel(day(1), o, event.OrderLifecycleStatusCanceled)
		r.release(0, iraSell("tw-sell-b"))
		r.session(2)
		build := func() []report.Alert {
			alerts, orders, err := report.JournalAlerts(envelopesOf(r.out), r.out, iraInstance)
			if err != nil {
				t.Fatal(err)
			}
			return append(alerts, report.UnacknowledgedAlertsFor(event.TargetWeightStrategyMomentum, orders, day(4), 1, func(string) bool { return false })...)
		}
		alerts := build()
		for _, a := range alerts {
			r.add(journal.KindInput, event.AlertAcknowledgedEventType, event.AlertAcknowledgedSchemaVersion, "ack:"+a.Key, day(3),
				event.AlertAcknowledgedPayload{AccountID: a.AccountID, AlertKey: a.Key, AcknowledgedBy: "owner", AcknowledgedAt: day(3)})
		}
		acks, err := report.Acknowledgements(envelopesOf(r.out))
		if err != nil || len(acks) != 3 {
			t.Fatalf("acknowledgements = %v, %v", acks, err)
		}
		open := report.OpenIncidents(build(), acks)
		oneIncident(t, open, report.KindSellEnded, report.LifecycleOwnOrAcknowledge, true)
		oneIncident(t, open, report.KindSellIncomplete, report.LifecycleStanding, true)
		oneIncident(t, open, report.KindUnacknowledged, report.LifecycleOwn, true)
	})
}

// TestEveryAlertKindHasALifecycleClass checks the builders against the
// incident families in docs/manual/alerts-and-dashboard.md, "When an incident
// ends". The reporter's own kinds do not come from the journal.
func TestEveryAlertKindHasALifecycleClass(t *testing.T) {
	const (
		own         = report.LifecycleOwn
		either      = report.LifecycleOwnOrAcknowledge
		acknowledge = report.LifecycleAcknowledge
		repeat      = report.LifecycleRepeat
		standing    = report.LifecycleStanding
		notice      = report.LifecycleNotice
		operational = report.LifecycleOperational
	)
	classes := map[report.Kind][]report.LifecycleClass{
		report.KindRefusal: {acknowledge}, report.KindDegraded: {standing}, report.KindHalted: {standing},
		report.KindWithheld: {either, notice}, report.KindMissingData: {either, acknowledge},
		report.KindRebalanceWithheld: {repeat}, report.KindPickWithheld: {repeat}, report.KindSellHeldBack: {repeat},
		report.KindReconciliation: {either, repeat}, report.KindUnacknowledged: {own}, report.KindAcknowledged: {notice},
		report.KindRetired: {notice, acknowledge}, report.KindVenueReportUnread: {acknowledge},
		report.KindMarginAlarm: {own, notice}, report.KindSaleSent: {either, notice}, report.KindSaleFilled: {notice},
		report.KindSaleFailed: {acknowledge, notice}, report.KindSaleByHand: {acknowledge}, report.KindSellIncomplete: {standing},
		report.KindSellEnded: {either}, report.KindSnapshotUnreadable: {own}, report.KindSnapshotRecordUnread: {own},
		report.KindCloseReadingFailed: {own}, report.KindHistoryBlocked: {repeat},
		report.KindHistoryUnavailable: {operational}, report.KindRestoredLogNewer: {operational}, report.KindAccountChanged: {operational},
	}
	for _, k := range declaredKinds(t) {
		switch k {
		case report.KindHeartbeat, report.KindJournalRefused, report.KindRunEnvMissing, report.KindHeartbeatUnchecked,
			report.KindChannelRefused, report.KindUnitFailed, report.KindClockDrift, report.KindStateAtStart,
			report.KindGatewayLoggedOut, report.KindGatewayResetWait, report.KindIncompleteRead, report.KindIncompleteReadDelivery,
			report.KindIncompleteReadUnreadable, report.KindFlexExpiry, report.KindFlexReadingMissing:
			continue
		}
		if len(classes[k]) == 0 {
			t.Errorf("%s has no lifecycle classification", k)
		}
	}

	check := func(alerts []report.Alert, kind report.Kind, want report.LifecycleClass) {
		t.Helper()
		a := oneIncident(t, alerts, kind, want, want != notice && want != operational)
		if !slices.Contains(classes[kind], a.Lifecycle) {
			t.Errorf("%s: class %d not listed for kind", a.Key, a.Lifecycle)
		}
		if want == repeat && (a.OpenedAt <= 0 || report.IncidentOpen(a, []report.Acknowledgement{{AccountID: a.AccountID, AlertKey: a.Key, At: a.OpenedAt + 1}})) {
			t.Errorf("%s: repeat did not end on acknowledgement", a.Key)
		}
	}
	s := newStream(t)
	s.mismatch(1, "reconciliation:1")
	check(alertsOf(t, s), report.KindReconciliation, repeat)
	s = newStream(t)
	s.pendingRead(1, "reconciliation:2", -50000, "")
	check(alertsOf(t, s), report.KindReconciliation, repeat)
	s = newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.engineState(1, event.EngineStateHalted, event.EngineStateReasonReconciliationUnverifiable)
	check(alertsOf(t, s), report.KindDegraded, standing)
	check(alertsOf(t, s), report.KindHalted, standing)
	s, _ = blockedBy(t, "open orders declared unreadable")
	check(alertsOf(t, s), report.KindHistoryBlocked, repeat)
	s = newIRAStream(t)
	s.closed(day(1), event.WithheldLabelsMissing)
	withholdPick(t, s, 2, "pick", "AAA", "transient", "contract unavailable")
	iraSkip(s, 2, event.OrderSkippedHeldByWorkingSells)
	for _, k := range []report.Kind{report.KindRebalanceWithheld, report.KindPickWithheld, report.KindSellHeldBack} {
		check(alertsOf(t, s), k, repeat)
	}
	l := newBoostLog(t)
	l.decide(1, "tw-1")
	l.report(2, "tw-1", event.OrderLifecycleStatusSubmitted)
	_, orders, err := report.JournalAlerts(l.out, entriesOf(l.stream), "boost")
	if err != nil {
		t.Fatal(err)
	}
	check(report.UnacknowledgedAlerts(orders, day(4), 1, func(string) bool { return true }), report.KindAcknowledged, notice)
	r, _, _ := retiredLog(t, event.TargetWeightStrategyBoost)
	orders, _, err = report.OrderLifecycles(r.out, event.TargetWeightStrategyBoost)
	if err != nil {
		t.Fatal(err)
	}
	check(report.UnacknowledgedAlerts(orders, day(4), 1, func(string) bool { return false }), report.KindRetired, notice)
	h := report.History{Broken: &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable}}
	check([]report.Alert{report.HistoryUnavailableAlert("joint", h, day(1))}, report.KindHistoryUnavailable, operational)
	check([]report.Alert{report.RestoredLogNewerAlert("joint", "old", "new", day(1))}, report.KindRestoredLogNewer, operational)
}
