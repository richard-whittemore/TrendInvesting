package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// countedFillRun is a paper run, Boost or Momentum, serving the socket with
// an order it released to be sent: the run's options, the order, the instant
// its fills occur, the feed's send, sequence and close, the run's stop, and
// both real starts from the run's log once it is refused.
type countedFillRun struct {
	opts       options
	order      event.OrderReleasedPayload
	at         time.Time
	send       func(eventType string, version uint32, id string, at time.Time, payload any) error
	sequence   *uint64
	closeFeed  func() error
	stop       func() error
	bothStarts func(*testing.T)
}

// countedFillRuns start a paper Boost run fed until it releases an order and
// a paper IRA Momentum run fed the synthetic month, which releases a buy.
func countedFillRuns() map[string]func(*testing.T) countedFillRun {
	return map[string]func(*testing.T) countedFillRun{
		"boost": func(t *testing.T) countedFillRun {
			opts, cfg := paperBoostOptions(t, t.TempDir())
			stop := startEngine(t, opts)
			feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
			session := feedUntilReleased(t, feed)
			return countedFillRun{opts, feed.released[0], boostSession(session).Add(time.Minute), feed.trySend, &feed.sequence, feed.client.Close, stop,
				func(t *testing.T) {
					assertBothStartsRefuse(t, opts, boostOptions, boostAsOf, event.OperatorRunApprovedPayload{
						AccountID: cfg.AccountID, ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 18, 13, 0, 0, 0, time.UTC),
						Boost: event.BoostStateInForce{Latched: new(false)},
					})
				}}
		},
		"momentum": func(t *testing.T) countedFillRun {
			opts, cfg := paperMomentumOptions(t, t.TempDir())
			stop := startEngine(t, opts)
			feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
			for _, in := range readMonth(t, momentumMonthPath) {
				feed.send(in)
			}
			return countedFillRun{opts, releasedMomentumBuy(t, feed.decisions), time.Date(2025, time.February, 3, 15, 0, 0, 0, time.UTC),
				feed.trySend, &feed.sequence, feed.client.Close, stop,
				func(t *testing.T) {
					assertBothStartsRefuse(t, opts, momentumOptions, "2025-02-03T21:00:00Z", event.OperatorRunApprovedPayload{
						AccountID: cfg.AccountID, ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC),
						Momentum: &event.MomentumStateInForce{},
					})
				}}
		},
	}
}

// fillOf is a fill of quantity of order o at at, under fillID, with
// commission.
func fillOf(o event.OrderReleasedPayload, fillID string, quantity int64, commission float64, at time.Time) event.TargetWeightFillPayload {
	return event.TargetWeightFillPayload{
		QuantityScale: o.QuantityScale, AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: fillID,
		InstrumentID: o.InstrumentID, Side: o.Side, Quantity: quantity, Price: o.LimitPrice, Commission: commission, FilledAt: at,
	}
}

// withCommissionFirst is p's bytes with a commission of first stated before
// p's own, so p's own is the last copy a last-wins reader would keep.
func withCommissionFirst(t *testing.T, p event.TargetWeightFillPayload, first float64) json.RawMessage {
	t.Helper()
	clean, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	head, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	return json.RawMessage(`{"commission":` + string(head) + `,` + string(clean[1:]))
}

// refusalMarks are the strategy.input.refused marks in the readable log at
// path, by the input each refuses, and the number of fill inputs the log
// holds.
func refusalMarks(t *testing.T, path string) (marks map[string]string, fills int) {
	t.Helper()
	recovery, err := recoverLogFile(path)
	if err != nil {
		t.Fatalf("the log reads back as %v, want it readable", err)
	}
	marks = map[string]string{}
	for _, e := range recovery.Entries {
		if e.Kind == journal.KindInput && e.Envelope.Type == event.FillEventType {
			fills++
		}
		if e.Kind != journal.KindDecision || e.Envelope.Type != event.InputRefusedEventType {
			continue
		}
		var p event.InputRefusedPayload
		if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
			t.Fatal(err)
		}
		marks[p.InputID] = p.Reason
	}
	return marks, fills
}

// groupDecisions are the event types of the decisions in the committed group
// of input id in the readable log at path, in log order: every decision
// record between that input and the next input. It fails the test when the
// log holds no input id.
func groupDecisions(t *testing.T, path, id string) []string {
	t.Helper()
	recovery, err := recoverLogFile(path)
	if err != nil {
		t.Fatalf("the log reads back as %v, want it readable", err)
	}
	var decisions []string
	found, in := false, false
	for _, e := range recovery.Entries {
		if e.Kind == journal.KindInput {
			in = e.Envelope.ID == id
			found = found || in
			continue
		}
		if in && e.Kind == journal.KindDecision {
			decisions = append(decisions, e.Envelope.Type)
		}
	}
	if !found {
		t.Fatalf("the log holds no input %s", id)
	}
	return decisions
}

// A fill a paper run counted, Boost or Momentum, delivered again over the
// socket under a fresh envelope ID with its commission stated twice, is
// refused for the repeated key before the fill-ID check reads it, whether its
// last copy is the same execution (read clean, an idempotent redelivery) or
// a conflicting one (read clean, the ordinary reused-fill-ID refusal): the
// engine commits it with one version 1 strategy.input.refused mark and
// nothing else, so the redelivery decided nothing, the run stops and answers
// the next input only as unavailable, and every start, a resume or a fresh run,
// refuses the log for a person and keeps it in place (ADR 0019, "Explained
// means"; ADR 0027, "How it is read"; docs/manual/engine.md, "An input that
// repeats a key"; docs/manual/restart.md, "The stop sentence"; fail closed,
// AGENTS.md).
func TestARepeatedKeyOnAFreshRedeliveryOfACountedFillStopsTheRunAndBothStarts(t *testing.T) {
	for strategy, start := range countedFillRuns() {
		for name, conflicting := range map[string]bool{"same execution": false, "conflicting execution": true} {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				r := start(t)
				counted := fillOf(r.order, "fill:"+r.order.ClientOrderID, r.order.Quantity, 0.5, r.at)
				if err := r.send(event.FillEventType, counted.SchemaVersion(), "fill:counted", r.at, counted); err != nil {
					t.Fatalf("setup: the counted fill = %v, want it accepted", err)
				}
				last, first := counted, 0.75
				if conflicting {
					last.Commission, first = 0.75, 0.5
				}
				ambiguous := withCommissionFirst(t, last, first)
				err := r.send(event.FillEventType, last.SchemaVersion(), "fill:redelivered", r.at.Add(time.Minute), ambiguous)
				want := event.FillEventType + ` payload: key "commission" is stated more than once, at commission`
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("the redelivery = %v, want %s", err, want)
				}
				if strings.Contains(err.Error(), "different execution") {
					t.Errorf("the refusal %q names the conflict, want the repeated key's alone", err)
				}
				// The refused redelivery spent its sequence, so the later
				// input is sent at the next one; the stopped run answers it
				// only as unavailable.
				const stopped = "transport: decision engine unavailable: "
				*r.sequence++
				if err := r.send(event.FillEventType, counted.SchemaVersion(), "fill:later", r.at.Add(2*time.Minute), counted); err == nil ||
					!strings.HasPrefix(err.Error(), stopped) {
					t.Errorf("the input after the refused redelivery = %v, want %q: the run stopped", err, stopped)
				}
				_ = r.closeFeed()
				var failed *event.ProcessingFailedError
				if err := r.stop(); !errors.As(err, &failed) || !failed.Refused || failed.InputID != "fill:redelivered" {
					t.Fatalf("run = %v, want the refusal of fill:redelivered to stop it", err)
				}
				// The last group is the redelivery, holding its whole
				// payload, its one mark and its commit, and nothing else:
				// the redelivery decided nothing, and nothing after it is
				// read.
				assertCommittedRefusal(t, r.opts.logPath, "fill:redelivered", string(ambiguous), "fill:later")
				committed, _ := committedFromRawLines(t, r.opts.logPath)
				if n := countRecords(committed, journal.KindInput, event.FillEventType); n != 2 {
					t.Errorf("the log holds %d fills, want the counted one and the refused redelivery", n)
				}
				_, err = recoverLogFile(r.opts.logPath)
				var repeated *journal.RepeatedKeyError
				if !errors.As(err, &repeated) || repeated.Key != "commission" {
					t.Fatalf("the log reads back as %v, want the repeated key refused for every start", err)
				}
				r.bothStarts(t)
			})
		}
	}
}

// The clean controls over the socket, on each strategy: a fill counted for
// part of its order, delivered again under a fresh envelope ID without a
// repeated key, is an idempotent redelivery when it is the same execution,
// nothing marked and its quantity not counted twice, and the ordinary reused-fill-ID
// refusal when it is a conflicting one, one mark and the run not stopped. In
// both the rest of the order then fills under a new fill ID, which only a
// fill counted once leaves room for, and the run stops cleanly (ADR 0019,
// "Explained means"; ADR 0026, point 2, "Budget"; fail closed, AGENTS.md).
func TestACleanRedeliveryOfACountedFillCountsOnceAndKeepsTheRunGoing(t *testing.T) {
	for strategy, start := range countedFillRuns() {
		for name, conflicting := range map[string]bool{"same execution": false, "conflicting execution": true} {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				r := start(t)
				if r.order.Quantity < 2 {
					t.Fatalf("setup: order %s is for %d units, want at least two to fill in parts", r.order.ClientOrderID, r.order.Quantity)
				}
				part := r.order.Quantity / 2
				counted := fillOf(r.order, "fill:"+r.order.ClientOrderID, part, 0.5, r.at)
				if err := r.send(event.FillEventType, counted.SchemaVersion(), "fill:counted", r.at, counted); err != nil {
					t.Fatalf("setup: the counted fill = %v, want it accepted", err)
				}
				again := counted
				if conflicting {
					again.Commission = 0.75
				}
				err := r.send(event.FillEventType, again.SchemaVersion(), "fill:redelivered", r.at.Add(time.Minute), again)
				switch {
				case !conflicting && err != nil:
					t.Fatalf("the idempotent redelivery = %v, want it accepted", err)
				case conflicting && (err == nil || !strings.Contains(err.Error(), "fill id "+counted.FillID) || !strings.Contains(err.Error(), "for a different execution")):
					t.Fatalf("the conflicting redelivery = %v, want the reused-fill-ID refusal", err)
				case conflicting:
					// The refused redelivery is committed with its mark, so
					// it spent its sequence.
					*r.sequence++
				}
				rest := fillOf(r.order, "fill:rest:"+r.order.ClientOrderID, r.order.Quantity-part, 0.5, r.at.Add(2*time.Minute))
				if err := r.send(event.FillEventType, rest.SchemaVersion(), "fill:rest", r.at.Add(2*time.Minute), rest); err != nil {
					t.Fatalf("the rest of the order = %v, want it accepted: the run still going", err)
				}
				_ = r.closeFeed()
				if err := r.stop(); err != nil {
					t.Fatalf("run = %v, want a clean stop: the redelivery stops nothing", err)
				}
				marks, fills := refusalMarks(t, r.opts.logPath)
				if fills != 3 {
					t.Errorf("the log holds %d fills, want the counted one, the redelivery and the rest", fills)
				}
				if _, ok := marks["fill:rest"]; ok {
					t.Errorf("the rest of the order is refused (%s), want the first fill counted once", marks["fill:rest"])
				}
				reason, marked := marks["fill:redelivered"]
				switch {
				case !conflicting && len(marks) != 0:
					t.Errorf("the idempotent redelivery left marks %v, want none", marks)
				case conflicting && len(marks) != 1:
					t.Errorf("marks %v, want the conflicting redelivery's alone", marks)
				case conflicting && (!marked || !strings.Contains(reason, "fill id "+counted.FillID) || !strings.Contains(reason, "for a different execution")):
					t.Errorf("the conflicting redelivery's mark = %q, want the reused-fill-ID refusal", reason)
				}
				// The redelivery's committed group records nothing beyond
				// its refusal: no decision in the same execution and only
				// the one mark in the conflicting one. A counted fill also
				// records no decision, so this pins the group's shape only;
				// that the quantity is counted once is shown by the rest of
				// the order filling above. Commission and cash booked once
				// are not checked here (ADR 0019, "Explained means", point 4).
				want := []string{}
				if conflicting {
					want = []string{event.InputRefusedEventType}
				}
				if got := groupDecisions(t, r.opts.logPath, "fill:redelivered"); !slices.Equal(got, want) {
					t.Errorf("the redelivery's group decided %v, want %v", got, want)
				}
			})
		}
	}
}
