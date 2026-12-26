package report_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The Momentum sell readers and a refusal mark the reader cannot place: such
// a mark makes the orders unreadable, with no verdict kept
// (docs/manual/alerts-and-dashboard.md, the paragraph on a mark the reader
// cannot place; ADR 0027, note of 2026-12-17; fail closed, AGENTS.md). So no
// sell sent to the venue is paged as ended, none is read as filled, and no
// page states a quantity.

var (
	unplacedFilled = february.AddDate(0, 0, 1)
	unplacedClosed = unplacedFilled.Add(6 * time.Hour)
)

// twoSellLog is twoSellRun's log, ready for more records.
func twoSellLog(t *testing.T) (*logRun, []event.OrderReleasedPayload) {
	t.Helper()
	r, sells := twoSellRun(t)
	return &logRun{t: t, out: slices.Clone(r.recorder.Entries())}, sells
}

func (r *logRun) asInput() { r.out[len(r.out)-1].Kind = journal.KindInput }

func (r *logRun) closeAt(at time.Time) {
	r.add(journal.KindInput, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session:"+at.Format(time.RFC3339), at,
		event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
}

func (r *logRun) cancelOf(id string, o event.OrderReleasedPayload, at time.Time) {
	r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, id, at, event.LimitOrderLifecyclePayload{AccountID: o.AccountID,
		ClientOrderID: o.ClientOrderID, OrderID: "9.1.2", InstrumentID: o.InstrumentID, Side: o.Side, Status: event.OrderLifecycleStatusCanceled,
		Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at})
}

func (r *logRun) fillOf(id string, o event.OrderReleasedPayload, at time.Time) {
	r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, id, at, event.TargetWeightFillPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID,
		FillID: "e." + id, InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, Price: o.LimitPrice, FilledAt: at})
}

// unplacedMark adds, after the log's last record, a refusal of that record
// filed as an input: a mark the reader cannot place.
func (r *logRun) unplacedMark() {
	last := r.out[len(r.out)-1].Envelope
	r.markRefused(last.ID, last.Type, last.EventTime)
	r.asInput()
}

// rawMark sets the payload of the log's last record, a mark of input id.
func (r *logRun) rawMark(raw string) {
	e := &r.out[len(r.out)-1].Envelope
	e.Payload, e.PayloadHash = json.RawMessage(raw), event.HashPayload(json.RawMessage(raw))
}

// checkWithheld asserts that alerts are exactly one withheld incomplete card
// for each instrument named: same kind and title format, no quantity, no
// clearance step and no promise of a sell-ended page.
func checkWithheld(t *testing.T, alerts []report.Alert, instruments ...string) {
	t.Helper()
	if len(alerts) != len(instruments) {
		t.Fatalf("got %d sell cards, want withheld cards for %v: %+v", len(alerts), instruments, alerts)
	}
	for i, a := range alerts {
		want := fmt.Sprintf("%s: sell of %s released for sending, state unverified (latest session read ending ", iraInstance, instruments[i])
		if a.Kind != report.KindSellIncomplete || !strings.HasPrefix(a.Title, want) || !strings.HasSuffix(a.Title, ")") || strings.Contains(a.Title, "incomplete") || strings.Contains(a.Title, "outstanding") {
			t.Errorf("card %d: %s %q, want a withheld %q card", i, a.Kind, a.Title, want)
		}
		for _, banned := range []string{"100 shares", "40 shares", " 100 ", " 40 ", "of its 100", "of its 40", "cross-check", "rebalance-cleared", "sell-ended page follows", "these pages stop", "more than one mark", "counted a report"} {
			if strings.Contains(a.Body, banned) || strings.Contains(a.Title, banned) {
				t.Errorf("card %d states %q: %s", i, banned, a.Body)
			}
		}
		for _, need := range []string{"may have filled in full, ended or still be working", "cannot place", "Selling by hand safely", "open orders", "executions"} {
			if !strings.Contains(a.Body, need) {
				t.Errorf("card %d does not say %q: %s", i, need, a.Body)
			}
		}
	}
}

func checkNoVerdict(t *testing.T, entries []journal.Entry, instruments ...string) {
	t.Helper()
	if got := report.SellEndedAlerts(iraInstance, entries, event.TargetWeightStrategyMomentum); len(got) != 0 {
		t.Errorf("sell-ended pages beside an unplaced mark: %+v", got)
	}
	checkWithheld(t, report.IncompleteSellAlerts(iraInstance, entries, event.TargetWeightStrategyMomentum), instruments...)
	checkReporterRefuses(t, entries)
}

// checkReporterRefuses asserts that the reporter's list refuses the log, and
// for the placement check's refusal, not another: the withheld card shares
// the counted page's key, so it must never reach a channel
// (docs/manual/alerts-and-dashboard.md, "the reporter cannot read the
// journal" row). TestAPlacedRefusalMarkKeepsTheSellVerdicts is its control:
// the same hand-built records with the mark placed read cleanly.
func checkReporterRefuses(t *testing.T, entries []journal.Entry) {
	t.Helper()
	unplaced := report.PlacementProblem(entries)
	if unplaced == nil {
		t.Fatal("setup: the placement check places every mark")
	}
	got, orders, err := report.JournalAlerts(envelopesOf(entries), entries, iraInstance)
	if err == nil || err.Error() != "report: "+unplaced.Error() || len(got) != 0 || len(orders) != 0 {
		t.Errorf("the reporter did not refuse the log for its unplaced mark (%v): err %v, %d alerts, %d orders", unplaced, err, len(got), len(orders))
	}
}

// checkDatedBy asserts that each card's key and title name day as the latest
// session read, never as a session the sell was incomplete after.
func checkDatedBy(t *testing.T, cards []report.Alert, day string) {
	t.Helper()
	for i, a := range cards {
		if !strings.HasSuffix(a.Title, "(latest session read ending "+day+")") || !strings.HasPrefix(a.Key, "sell-incomplete:") || !strings.Contains(a.Key, ":"+day+"@") {
			t.Errorf("card %d: key %q title %q, want both dated %s", i, a.Key, a.Title, day)
		}
	}
}

// lastCloseDay is the day of the log's latest session close.
func lastCloseDay(t *testing.T, entries []journal.Entry) string {
	t.Helper()
	var last time.Time
	for _, e := range entries {
		var p event.SessionClosedPayload
		if e.Envelope.Type == event.SessionClosedEventType && json.Unmarshal(e.Envelope.Payload, &p) == nil && p.PeriodEnd.After(last) {
			last = p.PeriodEnd
		}
	}
	if last.IsZero() {
		t.Fatal("the log has no session close")
	}
	return last.UTC().Format(time.DateOnly)
}

// The Momentum sells in release order.
var bothSells = []string{"DDD", "EEE"}

func TestAnUnplacedMarkWithholdsTheSellEndedPage(t *testing.T) {
	t.Run("a mark filed as an input", func(t *testing.T) {
		log, sells := twoSellLog(t)
		log.cancelOf("X", sells[1], unplacedFilled)
		log.unplacedMark()
		log.closeAt(unplacedClosed)
		checkNoVerdict(t, log.out, bothSells...)
		if !strings.Contains(report.IncompleteSellAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum)[0].Body, "is recorded as an input") {
			t.Error("the card does not quote the placement error")
		}
	})
	t.Run("a mark in another input's group naming the cancellation", func(t *testing.T) {
		log, sells := twoSellLog(t)
		log.cancelOf("X", sells[1], unplacedFilled)
		log.closeAt(unplacedClosed)
		log.markRefused("X", event.OrderLifecycleEventType, unplacedClosed)
		log.closeAt(unplacedClosed.AddDate(0, 0, 1))
		checkNoVerdict(t, log.out, bothSells...)
		// Dated by the latest session closed, not the release's.
		checkDatedBy(t, report.IncompleteSellAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum), lastCloseDay(t, log.out))
	})
}

func TestAnUnplacedMarkDisputingAFullFillPagesTheSellWithNoQuantity(t *testing.T) {
	log, sells := twoSellLog(t)
	log.fillOf("X", sells[1], unplacedFilled)
	log.unplacedMark()
	log.closeAt(unplacedClosed)
	checkNoVerdict(t, log.out, bothSells...)
}

func TestACasedOrRepeatedMarkIDWithholdsSellQuantities(t *testing.T) {
	for name, raw := range map[string]string{
		"a cased ID":                        `{"INPUT_ID":"X","input_type":"%T","reason":"r"}`,
		"a repeated ID":                     `{"input_id":"first","input_id":"X","input_type":"%T","reason":"r"}`,
		"a cased alias":                     `{"INPUT_ID":"first","input_id":"X","input_type":"%T","reason":"r"}`,
		"an absent input beside a cased ID": `{"input_id":"ghost","INPUT_ID":"X","input_type":"%T","reason":"r"}`,
	} {
		for _, fill := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, fill %v", name, fill), func(t *testing.T) {
				log, sells := twoSellLog(t)
				typ := event.OrderLifecycleEventType
				if fill {
					typ = event.FillEventType
					log.fillOf("X", sells[1], unplacedFilled)
				} else {
					log.cancelOf("X", sells[1], unplacedFilled)
				}
				log.markRefused("X", typ, unplacedFilled)
				log.rawMark(strings.ReplaceAll(raw, "%T", typ))
				log.closeAt(unplacedClosed)
				checkNoVerdict(t, log.out, bothSells...)
			})
		}
	}
}

// Every shape the placement check refuses withholds the verdicts, as Boost's
// order read is refused for each (TestEveryPlacementProblemRefusesTheOrderRead).
func TestEveryPlacementProblemWithholdsTheMomentumSellVerdicts(t *testing.T) {
	typ := event.OrderLifecycleEventType
	marked := func(raw string) func(*logRun) {
		return func(r *logRun) {
			r.markRefused("X", typ, unplacedFilled)
			r.rawMark(raw)
			r.out[len(r.out)-1].Envelope.CausationID = "X"
		}
	}
	caused := func(version uint32, cause string, payload any) func(*logRun) {
		return func(r *logRun) {
			r.add(journal.KindDecision, event.InputRefusedEventType, version, "input-refused:X", unplacedFilled, payload)
			r.out[len(r.out)-1].Envelope.CausationID = cause
		}
	}
	refusal := event.InputRefusedPayload{InputID: "X", InputType: typ, Reason: markedReason}
	closeID := "session:" + unplacedFilled.Format(time.RFC3339)
	besideAClose := func(version uint32, payload any) func(*logRun) {
		return func(r *logRun) {
			r.closeAt(unplacedFilled)
			r.add(journal.KindDecision, event.InputRefusedEventType, version, "input-refused:"+closeID, unplacedFilled, payload)
			r.out[len(r.out)-1].Envelope.CausationID = closeID
		}
	}
	cases := map[string]func(*logRun){
		"a version 1 mark beside a session close": besideAClose(event.InputRefusedSchemaVersion,
			event.InputRefusedPayload{InputID: closeID, InputType: event.SessionClosedEventType, Reason: markedReason}),
		"a version 2 mark beside a session close": besideAClose(event.InputProcessingFailedVersion,
			event.InputProcessingFailedPayload{InputID: closeID, InputType: event.SessionClosedEventType, Outcome: event.OutcomeProcessingFailed, Reason: "r"}),
		"an unknown version beside a session close": besideAClose(99,
			event.InputRefusedPayload{InputID: closeID, InputType: event.SessionClosedEventType, Reason: markedReason}),
		"an absent input beside a cased ID":               marked(`{"input_id":"ghost","INPUT_ID":"X","input_type":"` + typ + `","reason":"r"}`),
		"a cased ID":                                      marked(`{"INPUT_ID":"X","input_type":"` + typ + `","reason":"r"}`),
		"a cased alias before the ID":                     marked(`{"INPUT_ID":"first","input_id":"X","input_type":"` + typ + `","reason":"r"}`),
		"a repeated ID":                                   marked(`{"input_id":"first","input_id":"X","input_type":"` + typ + `","reason":"r"}`),
		"a repeated type":                                 marked(`{"input_id":"X","input_type":"` + event.FillEventType + `","input_type":"` + typ + `","reason":"r"}`),
		"a repeated empty name first":                     marked(`{"":0,"":1,"input_id":"first","input_id":"X","input_type":"` + typ + `","reason":"r"}`),
		"a folded alias of a name":                        marked(`{"input_id":"X","input_type":"` + typ + `","reason":"r","rea\u017fon":"s"}`),
		"a version 1 mark declaring a processing failure": marked(`{"input_id":"X","input_type":"` + typ + `","outcome":"` + event.OutcomeProcessingFailed + `","reason":"r"}`),
		"a mark naming an input no record carries":        marked(`{"input_id":"ghost","input_type":"` + typ + `","reason":"r"}`),
		"a mark whose ID cannot be read":                  marked(`{"input_id":7,"input_type":"` + typ + `","reason":"r"}`),
		"a version 1 mark naming no cause":                caused(event.InputRefusedSchemaVersion, "", refusal),
		"a version 2 mark naming no cause": caused(event.InputProcessingFailedVersion, "",
			event.InputProcessingFailedPayload{InputID: "X", InputType: typ, Outcome: event.OutcomeProcessingFailed, Reason: "r"}),
		"an unknown version naming no cause":                   caused(99, "", refusal),
		"an unknown version naming another input as its cause": caused(99, "first", refusal),
		"a cause naming another input":                         caused(event.InputRefusedSchemaVersion, "first", refusal),
		"a mark filed as an input": func(r *logRun) {
			r.markRefused("X", typ, unplacedFilled)
			r.asInput()
		},
	}
	for name, mark := range cases {
		t.Run(name, func(t *testing.T) {
			log, sells := twoSellLog(t)
			log.cancelOf("X", sells[1], unplacedFilled)
			mark(log)
			log.closeAt(unplacedClosed)
			checkNoVerdict(t, log.out, bothSells...)
		})
	}
}

func dashboardOf(t *testing.T, entries []journal.Entry) []report.Alert {
	t.Helper()
	got, err := report.JournalAlertsForDashboard(envelopesOf(entries), entries, iraInstance)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestDashboardUnplacedMarkShowsNoSellVerdictBesideTheWarning(t *testing.T) {
	for _, fill := range []bool{false, true} {
		t.Run(fmt.Sprintf("fill %v", fill), func(t *testing.T) {
			log, sells := twoSellLog(t)
			if fill {
				log.fillOf("X", sells[1], unplacedFilled)
			} else {
				log.cancelOf("X", sells[1], unplacedFilled)
			}
			log.unplacedMark()
			log.closeAt(unplacedClosed)
			got := dashboardOf(t, log.out)
			if len(ofKind(got, report.KindJournalRefused)) != 1 || len(ofKind(got, report.KindSellEnded)) != 0 {
				t.Errorf("want one unreadable-orders warning and no sell-ended card, got %+v", got)
			}
			checkWithheld(t, ofKind(got, report.KindSellIncomplete), bothSells...)
		})
	}
	// Before a later session closes each sell sent still gets its withheld
	// card, its title naming the latest session read, which closed before the
	// release, never claiming the sell was incomplete after it, so none is
	// left without a card naming it (fail closed, AGENTS.md).
	t.Run("no later close", func(t *testing.T) {
		log, sells := twoSellLog(t)
		log.cancelOf("X", sells[1], unplacedFilled)
		log.unplacedMark()
		got := dashboardOf(t, log.out)
		if len(ofKind(got, report.KindJournalRefused)) != 1 || len(ofKind(got, report.KindSellEnded)) != 0 {
			t.Errorf("want one unreadable-orders warning and no sell-ended card, got %+v", got)
		}
		cards := ofKind(got, report.KindSellIncomplete)
		checkWithheld(t, cards, bothSells...)
		checkDatedBy(t, cards, lastCloseDay(t, log.out))
		checkReporterRefuses(t, log.out)
	})
}

// A placed refusal mark keeps the verdicts and the counts.
func TestAPlacedRefusalMarkKeepsTheSellVerdicts(t *testing.T) {
	log, sells := twoSellLog(t)
	log.cancelOf("X", sells[1], unplacedFilled)
	log.fillOf("Y", sells[0], unplacedFilled)
	log.markRefused("Y", event.FillEventType, unplacedFilled)
	log.closeAt(unplacedClosed)
	ended := report.SellEndedAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum)
	if len(ended) != 1 || !strings.Contains(ended[0].Title, "sell of DDD ended cancelled, 100 shares still held") {
		t.Errorf("sell-ended %+v, want DDD's", ended)
	}
	inc := report.IncompleteSellAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum)
	if len(inc) != 1 || !strings.HasSuffix(inc[0].Title, "(40 shares outstanding)") {
		t.Errorf("incomplete %+v, want EEE's with its count", inc)
	}
	// The reporter reads the same hand-built records cleanly and pages both
	// counted sells, so its refusal beside an unplaced mark comes from the
	// placement check (checkReporterRefuses).
	if err := report.PlacementProblem(log.out); err != nil {
		t.Fatalf("setup: the mark is not placed: %v", err)
	}
	got, _, err := report.JournalAlerts(envelopesOf(log.out), log.out, iraInstance)
	if err != nil {
		t.Fatalf("the reporter refused a log whose marks are all placed: %v", err)
	}
	if len(ofKind(got, report.KindSellEnded)) != 1 || len(ofKind(got, report.KindSellIncomplete)) != 1 ||
		!strings.HasSuffix(ofKind(got, report.KindSellIncomplete)[0].Title, "(40 shares outstanding)") {
		t.Errorf("the reporter's list %+v, want DDD's sell-ended page and EEE's counted page", got)
	}
}

// With no session close the reader can read, the withheld card is still
// given for each sell sent, never dated by the zero time: its day reads
// "(none read)" and it takes its time from the log's latest record (fail
// closed, AGENTS.md).
func TestAnUnplacedMarkWithNoReadableCloseCardsEachSellUndated(t *testing.T) {
	log, sells := twoSellLog(t)
	for i := range log.out {
		if log.out[i].Envelope.Type == event.SessionClosedEventType {
			log.out[i].Envelope.SchemaVersion = 99
		}
	}
	log.cancelOf("X", sells[1], unplacedFilled)
	log.unplacedMark()
	cards := report.IncompleteSellAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum)
	if len(cards) != len(bothSells) {
		t.Fatalf("got %d sell cards, want withheld cards for %v: %+v", len(cards), bothSells, cards)
	}
	latest := log.out[len(log.out)-1].Envelope.EventTime
	for i, a := range cards {
		want := fmt.Sprintf("sell of %s released for sending, state unverified (latest session read ending (none read))", bothSells[i])
		if !strings.HasSuffix(a.Title, want) || strings.Contains(a.Title+a.Key, "0001-01-01") || !strings.Contains(a.Key, ":none-read@") {
			t.Errorf("card %d: key %q title %q, want %q", i, a.Key, a.Title, want)
		}
		if !a.At.Equal(latest) {
			t.Errorf("card %d: at %v, want the latest record's %v", i, a.At, latest)
		}
		if !strings.Contains(a.Body, "may have filled in full, ended or still be working") || strings.Contains(a.Body, "rebalance-cleared") {
			t.Errorf("card %d is not withheld: %s", i, a.Body)
		}
	}
	checkReporterRefuses(t, log.out)
}

// A dry-run release never pages (ADR 0026, point 3), beside an unplaced mark
// too.
func TestAnUnplacedMarkPagesNoDryRunSell(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-sell-dry")
	sell.Mode, sell.Send = event.TradingModeDryRun, false
	run.session(0)
	run.release(0, sell)
	at := day(1).Add(time.Hour)
	run.add(journal.KindDecision, event.OrderLifecycleEventType, event.OrderLifecycleSyntheticVersion, "end", at,
		event.LimitOrderLifecyclePayload{AccountID: sell.AccountID, ClientOrderID: sell.ClientOrderID, InstrumentID: sell.InstrumentID,
			Side: sell.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: sell.Quantity, LimitPrice: sell.LimitPrice, OccurredAt: at,
			Message: "dry run: never sent", Synthetic: true})
	run.session(1)
	run.markRefused("session:x", event.SessionClosedEventType, at)
	run.asInput()
	run.session(2)
	if report.PlacementProblem(run.out) == nil {
		t.Fatal("setup: the placement check places every mark")
	}
	if got := append(report.SellEndedAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum),
		report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum)...); len(got) != 0 {
		t.Errorf("a dry-run sell paged: %+v", got)
	}
}

// Beside an unplaced mark only a release recorded as a dry-run's is spared
// its withheld card: one recorded in paper or live mode is carded even when
// its send flag reads false, as the validator accepts that record and a
// false flag on a paper or live release is no proof it was never sent
// (fail closed, AGENTS.md; ADR 0026, point 3).
func TestAnUnplacedMarkCardsAPaperSellWhoseSendFlagReadsFalse(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-sell-flag")
	sell.Send = false
	if err := sell.ValidateSchema(sell.SchemaVersion()); err != nil {
		t.Fatalf("setup: the release is not one the reader accepts: %v", err)
	}
	run.session(0)
	run.release(0, sell)
	run.session(1)
	run.markRefused("session:x", event.SessionClosedEventType, day(1).Add(time.Hour))
	run.asInput()
	run.session(2)
	if report.PlacementProblem(run.out) == nil {
		t.Fatal("setup: the placement check places every mark")
	}
	checkWithheld(t, report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum), sell.InstrumentID)
}

func TestAnUnplacedMarkWithholdsVerdictsOnFinishedSells(t *testing.T) {
	for _, variant := range []string{"both filled", "both cleared", "both cancelled then superseded"} {
		t.Run(variant, func(t *testing.T) {
			log, sells := twoSellLog(t)
			switch variant {
			case "both filled":
				log.fillOf("F0", sells[0], unplacedFilled)
				log.fillOf("F1", sells[1], unplacedFilled)
			case "both cleared":
				log.add(journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", unplacedFilled,
					event.RebalanceClearedPayload{AccountID: sells[0].AccountID, AsOf: unplacedFilled, DecisionID: sells[0].Tag,
						ClientOrderIDs: []string{sells[0].ClientOrderID, sells[1].ClientOrderID}, Operator: "owner", Detail: "sold by hand"})
			default:
				log.cancelOf("C0", sells[0], unplacedFilled)
				log.cancelOf("C1", sells[1], unplacedFilled)
				p := iraDecision(2)
				p.AccountID = sells[0].AccountID
				log.add(journal.KindDecision, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:later", monthEnd(2), p)
				if got := report.SellEndedAlerts(iraInstance, log.out, event.TargetWeightStrategyMomentum); len(got) != 2 || !got[0].History {
					t.Fatalf("setup: want two superseded sell-ended pages, got %+v", got)
				}
			}
			log.unplacedMark()
			log.closeAt(unplacedClosed)
			checkNoVerdict(t, log.out, bothSells...)
		})
	}
}

// An unplaced mark wins over a processing failure or a report marked twice:
// the log's counted report gives no verdict or count either.
func TestAnUnplacedMarkWinsOverAFailedOrTwiceMarkedReport(t *testing.T) {
	for _, variant := range []string{"processing failure", "marked twice"} {
		t.Run(variant, func(t *testing.T) {
			log, sells := twoSellLog(t)
			if variant == "processing failure" {
				log.failedOn("F", event.FillEventType, event.FillTargetWeightVersion, unplacedFilled, event.TargetWeightFillPayload{AccountID: sells[1].AccountID,
					ClientOrderID: sells[1].ClientOrderID, FillID: "e.F", InstrumentID: sells[1].InstrumentID, Side: sells[1].Side, Quantity: sells[1].Quantity,
					Price: sells[1].LimitPrice, FilledAt: unplacedFilled})
			} else {
				log.fillOf("F", sells[1], unplacedFilled)
				log.markRefused("F", event.FillEventType, unplacedFilled)
				log.markRefused("F", event.FillEventType, unplacedFilled)
			}
			log.cancelOf("C", sells[0], unplacedFilled)
			log.unplacedMark()
			log.closeAt(unplacedClosed)
			checkNoVerdict(t, log.out, bothSells...)
		})
	}
}

// Neither reader applies to Boost, unplaced mark or not.
func TestAnUnplacedMarkInABoostLogPagesNoMomentumSell(t *testing.T) {
	log, sells := twoSellLog(t)
	log.cancelOf("X", sells[1], unplacedFilled)
	log.unplacedMark()
	log.closeAt(unplacedClosed)
	if got := append(report.SellEndedAlerts(iraInstance, log.out, event.TargetWeightStrategyBoost),
		report.IncompleteSellAlerts(iraInstance, log.out, event.TargetWeightStrategyBoost)...); len(got) != 0 {
		t.Errorf("Boost paged a momentum sell: %+v", got)
	}
}
