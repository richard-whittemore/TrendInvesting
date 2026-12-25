package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// A paper Boost run's execution.fill or execution.order.lifecycle for an
// order it released and still has open, which read clean the run would
// accept, is refused whole when its payload repeats a key, even one stated
// twice with the same value: the engine commits the input's raw bytes with
// one version 1 strategy.input.refused mark, answers the next input at the
// next contiguous sequence with a refusal because the run stopped, and the
// reader that every start, a resume or a fresh run, reads the log with
// first refuses the log whole (ADR 0027, "How it is read"; docs/manual/
// engine.md, "An input that repeats a key"; fail closed, AGENTS.md).
func TestAnAmbiguousReportOfAReleasedOrderIsCommittedAndStopsTheRun(t *testing.T) {
	for name, tc := range map[string]struct {
		eventType string
		version   uint32
		body      func(event.OrderReleasedPayload, time.Time) any
	}{
		"an otherwise acceptable fill": {event.FillEventType, event.FillTargetWeightVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return event.TargetWeightFillPayload{
				AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "fill:" + o.ClientOrderID, InstrumentID: o.InstrumentID,
				Side: o.Side, Quantity: o.Quantity, Price: o.LimitPrice, FilledAt: at,
			}
		}},
		"an otherwise acceptable lifecycle report": {event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return lifecycle(o, event.OrderLifecycleStatusSubmitted, at)
		}},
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
			// The repeat states the order's own instrument a second time, so
			// the payload says nothing two ways; only the repeat refuses it.
			repeat := `"instrument_id":"` + order.InstrumentID + `",`
			ambiguous := json.RawMessage(`{` + repeat + string(clean[1:]))
			err = feed.trySend(tc.eventType, tc.version, "report:ambiguous", at, ambiguous)
			if want := `key "instrument_id" is stated more than once`; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("the report = %v, want %s", err, want)
			}
			// The refused report spent its sequence, so the later input is
			// sent at the next one: a refusal of it as out of order would
			// prove nothing. The stopped run answers it only as unavailable;
			// whether the connection closes before or after the request is
			// read is a race, so the cause after that prefix (a read EOF or
			// an abandoned decision) is not pinned.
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
			if !errors.As(err, &repeated) || repeated.Key != "instrument_id" {
				t.Fatalf("the log reads back as %v, want the repeated key refused for every start", err)
			}
		})
	}
}
