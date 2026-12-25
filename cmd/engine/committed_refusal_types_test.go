package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// A paper Boost run's execution.fill or execution.order.lifecycle for an
// order it released and still has open, or its account.broker.snapshot or
// account.reconciliation while that order is open, which read clean the run
// would accept, is refused whole when its payload repeats a key, even one stated
// twice with the same value: the engine commits the input's raw bytes with
// one version 1 strategy.input.refused mark, answers the next input at the
// next contiguous sequence with a refusal because the run stopped, and the
// reader that every start, a resume or a fresh run, reads the log with
// first refuses the log whole, so each of those starts stops for a person
// and keeps the log in place (ADR 0027, "How it is read"; docs/manual/
// engine.md, "An input that repeats a key"; docs/manual/restart.md, "The
// stop sentence"; fail closed, AGENTS.md).
func TestAnAmbiguousReportOfAReleasedOrderIsCommittedAndStopsTheRun(t *testing.T) {
	for name, tc := range map[string]struct {
		eventType string
		version   uint32
		body      func(event.OrderReleasedPayload, time.Time) any
		// repeat is the key the ambiguous body states a second time and the
		// value the body already gives it.
		repeat func(event.OrderReleasedPayload) (key, value string)
	}{
		"an otherwise acceptable fill": {event.FillEventType, event.FillTargetWeightVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return event.TargetWeightFillPayload{
				AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "fill:" + o.ClientOrderID, InstrumentID: o.InstrumentID,
				Side: o.Side, Quantity: o.Quantity, Price: o.LimitPrice, FilledAt: at,
			}
		}, repeatInstrument},
		"an otherwise acceptable lifecycle report": {event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return lifecycle(o, event.OrderLifecycleStatusSubmitted, at)
		}, repeatInstrument},
		"an otherwise acceptable broker snapshot": {event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return event.BrokerSnapshotPayload{AccountID: o.AccountID, AsOf: at, MarketOpen: true, Unreadable: []string{},
				NetLiquidation: 4000, ExcessLiquidity: 4000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
		}, repeatAccount},
		"an otherwise acceptable reconciliation": {event.ReconciliationEventType, event.ReconciliationSchemaVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return event.ReconciliationPayload{AccountID: o.AccountID, ReconciliationID: "reconciliation:" + at.Format(time.RFC3339),
				Trigger: event.ReconciliationTriggerMorning, AsOf: at, Unreadable: []string{}, Positions: []event.AccountPosition{},
				TotalCash: 4000, Currency: "USD"}
		}, repeatAccount},
	} {
		t.Run(name, func(t *testing.T) {
			// The control: on a fresh run, the same body without the repeat
			// is accepted, so only the repeat refuses it below.
			control, controlCfg := paperBoostOptions(t, t.TempDir())
			controlStop := startEngine(t, control)
			controlFeed := newBoostFeed(t, control.socketPath, controlCfg, "test-build", paperFirstInput)
			controlSession := feedUntilReleased(t, controlFeed)
			controlAt := boostSession(controlSession).Add(time.Minute)
			if err := controlFeed.trySend(tc.eventType, tc.version, "report:clean", controlAt, tc.body(controlFeed.released[0], controlAt)); err != nil {
				t.Fatalf("the clean report = %v, want it accepted", err)
			}
			_ = controlFeed.client.Close()
			if err := controlStop(); err != nil {
				t.Fatalf("the control run = %v, want a clean stop", err)
			}

			opts, cfg := paperBoostOptions(t, t.TempDir())
			stop := startEngine(t, opts)
			feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
			session := feedUntilReleased(t, feed)
			order := feed.released[0]
			at := boostSession(session).Add(time.Minute)
			clean, err := json.Marshal(tc.body(order, at))
			if err != nil {
				t.Fatal(err)
			}
			// The repeat states a key's own value a second time, so the
			// payload says nothing two ways; only the repeat refuses it. The
			// reason pinned is the check before every decoder's, which names
			// the key's path, not a decoder's own refusal of a top-level
			// repeat.
			key, value := tc.repeat(order)
			repeat := `"` + key + `":"` + value + `",`
			ambiguous := json.RawMessage(`{` + repeat + string(clean[1:]))
			err = feed.trySend(tc.eventType, tc.version, "report:ambiguous", at, ambiguous)
			if want := tc.eventType + ` payload: key "` + key + `" is stated more than once, at ` + key; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("the report = %v, want %s", err, want)
			}
			// The refused report spent its sequence, so the later input is
			// sent at the next one: a refusal of it as out of order would
			// prove nothing. The stopped run ends the connection after the
			// reply stating its stop, before it reads another request, so it
			// answers this one only as unavailable; whether the write or the
			// read of it fails first is the socket's, so the cause after
			// that prefix is not pinned.
			const stopped = "transport: decision engine unavailable: "
			feed.sequence++
			if err := feed.trySend(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "report:later", at.Add(time.Minute),
				lifecycle(order, event.OrderLifecycleStatusSubmitted, at.Add(time.Minute))); err == nil || !strings.HasPrefix(err.Error(), stopped) {
				t.Errorf("the input after the refused report = %v, want %q: the run stopped", err, stopped)
			}
			_ = feed.client.Close()
			var failed *event.ProcessingFailedError
			if err := stop(); !errors.As(err, &failed) || !failed.Refused {
				t.Fatalf("run = %v, want the refusal to stop it", err)
			}
			assertCommittedRefusal(t, opts.logPath, "report:ambiguous", `{`+repeat, "report:later")
			_, err = recoverLogFile(opts.logPath)
			var repeated *journal.RepeatedKeyError
			if !errors.As(err, &repeated) || repeated.Key != key {
				t.Fatalf("the log reads back as %v, want the repeated key refused for every start", err)
			}
			assertBothStartsRefuse(t, opts, boostOptions, boostAsOf, event.OperatorRunApprovedPayload{
				AccountID: cfg.AccountID, ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 18, 13, 0, 0, 0, time.UTC),
				Boost: event.BoostStateInForce{Latched: new(false)},
			})
		})
	}
}

// repeatInstrument repeats an order report's instrument, the order's own.
func repeatInstrument(o event.OrderReleasedPayload) (key, value string) {
	return "instrument_id", o.InstrumentID
}

// repeatAccount repeats an account reading's account, the order's own.
func repeatAccount(o event.OrderReleasedPayload) (key, value string) {
	return "account_id", o.AccountID
}

// A paper IRA's account.reconciliation that repeats a key below its top
// level is refused whole, as its broker snapshot is: the engine commits the
// input's raw bytes with one version 1 strategy.input.refused mark, answers
// the next input at the next contiguous sequence with a refusal because the
// run stopped, and the next start, a resume or a fresh run, refuses the log
// for a person and keeps it in place (ADR 0027, "How it is read"; docs/
// manual/engine.md, "An input that repeats a key"; docs/manual/restart.md,
// "The stop sentence").
func TestAnAmbiguousMomentumReconciliationStopsTheRunAndBothStarts(t *testing.T) {
	at := time.Date(2025, time.February, 3, 15, 0, 0, 0, time.UTC)
	body := func(account, id, positions string) json.RawMessage {
		return json.RawMessage(`{"account_id":"` + account + `","reconciliation_id":"` + id + `","trigger":"morning","as_of":"2025-02-03T15:01:00Z",` +
			`"unreadable":[],"positions":[` + positions + `],"total_cash":10000,"currency":"USD"}`)
	}

	// The control: on a fresh run, the same body without the repeat is
	// accepted, so only the repeat refuses it below.
	control, controlCfg := paperMomentumOptions(t, t.TempDir())
	controlStop := startEngine(t, control)
	controlFeed := newMomentumFeed(t, control.socketPath, controlCfg, "test-build", approvalSequence+1)
	for _, in := range readMonth(t, momentumMonthPath) {
		controlFeed.send(in)
	}
	if err := controlFeed.trySend(event.ReconciliationEventType, event.ReconciliationSchemaVersion, "reconciliation:clean", at.Add(time.Minute),
		body(controlCfg.AccountID, "reconciliation:clean", `{"instrument_id":"SPY","quantity":1}`)); err != nil {
		t.Fatalf("the clean reconciliation = %v, want it accepted", err)
	}
	_ = controlFeed.client.Close()
	if err := controlStop(); err != nil {
		t.Fatalf("the control run = %v, want a clean stop", err)
	}

	dir := t.TempDir()
	opts, cfg := paperMomentumOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	for _, in := range readMonth(t, momentumMonthPath) {
		feed.send(in)
	}
	err := feed.trySend(event.ReconciliationEventType, event.ReconciliationSchemaVersion, "reconciliation:ambiguous", at.Add(time.Minute),
		body(cfg.AccountID, "reconciliation:ambiguous", `{"instrument_id":"SPY","quantity":1,"quantity":2}`))
	if want := `account.reconciliation payload: key "quantity" is stated more than once, at positions[0].quantity`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("the reconciliation = %v, want %s", err, want)
	}
	// The refused reconciliation spent its sequence, so the later input is
	// sent at the next one: a refusal of it as out of order would prove
	// nothing. The stopped run answers it only as unavailable.
	const stopped = "transport: decision engine unavailable: "
	feed.sequence++
	if err := feed.trySend(event.ReconciliationEventType, event.ReconciliationSchemaVersion, "reconciliation:later", at.Add(2*time.Minute),
		body(cfg.AccountID, "reconciliation:later", "")); err == nil || !strings.HasPrefix(err.Error(), stopped) {
		t.Errorf("the input after the refused reconciliation = %v, want %q: the run stopped", err, stopped)
	}
	_ = feed.client.Close()
	var failed *event.ProcessingFailedError
	if err := stop(); !errors.As(err, &failed) || !failed.Refused {
		t.Fatalf("run = %v, want the refusal to stop it", err)
	}
	assertCommittedRefusal(t, opts.logPath, "reconciliation:ambiguous", `"quantity":1,"quantity":2`, "reconciliation:later")

	// The committed input repeats its key, so the reader refuses the log
	// whole, before any mark is read: stop for a person, keep it in place.
	_, err = recoverLogFile(opts.logPath)
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) || repeated.Key != "quantity" {
		t.Fatalf("the log reads back as %v, want the repeated key refused", err)
	}
	assertBothStartsRefuse(t, opts, momentumOptions, "2025-02-03T21:00:00Z", event.OperatorRunApprovedPayload{
		AccountID: cfg.AccountID, ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC),
		Momentum: &event.MomentumStateInForce{},
	})
}

// assertBothStartsRefuse runs both real starts from the refused log at
// prior.logPath, a resume and a fresh run under the owner's approval of that
// log, each under prior's mode and configuration with base's other options
// for the strategy, and checks that each refuses for a person, writes no new
// log, and leaves the refused log byte-identical (ADR 0027, "How it is
// read"; docs/manual/restart.md, "The stop sentence"). A fresh run reads
// every log in the folder before it reads the approval, so the refused log
// stops it first; the approval's previous-log hash is well formed but matches
// no record, so a start that read past the log would still fail, with a
// different sentence.
func assertBothStartsRefuse(t *testing.T, prior options, base func(*testing.T, string) options, asOf string, approval event.OperatorRunApprovedPayload) {
	t.Helper()
	dir := filepath.Dir(prior.logPath)
	refused, err := os.ReadFile(prior.logPath)
	if err != nil {
		t.Fatal(err)
	}
	approval.PreviousLog, approval.PreviousLogFinalHash = filepath.Base(prior.logPath), "sha256:"+strings.Repeat("0", 64)
	for _, name := range []string{"resume", "fresh run"} {
		start := base(t, dir)
		start.mode, start.configPath = prior.mode, prior.configPath
		start.outPath, start.logPath = filepath.Join(dir, "next.journal"), filepath.Join(dir, "next.log")
		if name == "resume" {
			start.resumePath = prior.logPath
		} else {
			start.asOf = asOf
			start.approvalPath = writeJSON(t, "fresh-approval.json", approval)
		}
		refuse(t, name, start, "stop for a person, keep the log unchanged")
		if now, err := os.ReadFile(prior.logPath); err != nil || !bytes.Equal(now, refused) {
			t.Errorf("%s: the refused start changed the refused log (%v), want it byte-identical", name, err)
		}
	}
}
