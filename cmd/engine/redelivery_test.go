package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// paperBoostOptions is a paper Boost invocation writing into dir, whose
// released orders are marked to be sent: an account's first run, approved
// with its starting book, so the adapter's first input follows the approval
// at paperFirstInput.
func paperBoostOptions(t *testing.T, dir string) (options, event.TargetWeightConfigurationPayload) {
	t.Helper()
	opts := boostOptions(t, dir)
	opts.mode, opts.configPath = modePaper, writeBoostConfiguration(t, dir, modePaper, "DU1234567")
	opts.approvalPath = writeFirstRunApproval(t, "DU1234567")
	return opts, boostConfiguration(t, opts.configPath)
}

// paperFirstInput is the sequence of the adapter's first input to a first
// paper run: after its configuration and its approval.
const paperFirstInput = approvalSequence + 1

// feedUntilReleased feeds sessions until the engine releases an order, so
// the feed's last input is the session close that released it.
func feedUntilReleased(t *testing.T, feed *boostFeed) int {
	t.Helper()
	for i := 0; i < 60; i++ {
		feed.sessions(i, i+1)
		if len(feed.released) > 0 {
			return i
		}
	}
	t.Fatal("no order was released in 60 sessions")
	return 0
}

func wireBytes(t *testing.T, e event.Envelope) []byte {
	t.Helper()
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func logHoldsInput(recovery journal.Recovery, id string) bool {
	for _, e := range recovery.Entries {
		if e.Kind == journal.KindInput && e.Envelope.ID == id {
			return true
		}
	}
	return false
}

func countRecords(recovery journal.Recovery, kind, eventType string) int {
	n := 0
	for _, e := range recovery.Entries {
		if e.Kind == kind && e.Envelope.Type == eventType {
			n++
		}
	}
	return n
}

// TestAnInputSentAgainIsAnsweredWithItsCommittedReply: the adapter asks for
// the committed reply to an input by sending that input again, under its
// ID. It receives the reply already recorded, byte for byte, and the input
// is not applied a second time, so it never yields a second order (ADR
// 0027, section 4: durable means possibly sent).
func TestAnInputSentAgainIsAnsweredWithItsCommittedReply(t *testing.T) {
	dir := t.TempDir()
	opts, cfg := paperBoostOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
	feedUntilReleased(t, feed)

	again, err := feed.client.Decide(context.Background(), feed.last)
	if err != nil {
		t.Fatalf("ask again for the committed reply to %s: %v", feed.last.ID, err)
	}
	if want, got := wireBytes(t, feed.lastReply), wireBytes(t, again); !bytes.Equal(want, got) {
		t.Fatalf("the reply served again differs from the one recorded:\n first %s\n again %s", want, got)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}

	recovery := recoverFile(t, opts.logPath)
	if got := countRecords(recovery, journal.KindDecision, event.OrderReleasedEventType); got != len(feed.released) {
		t.Errorf("the log holds %d released orders, want the %d first served", got, len(feed.released))
	}
	if got := countRecords(recovery, journal.KindInput, event.SessionClosedEventType); got != int(feed.sequence-2)/4 {
		t.Errorf("the log holds %d session closes, want %d: the input sent again is never applied again", got, (feed.sequence-2)/4)
	}

}

// TestAnotherInputUnderACommittedIDIsRefused: an input ID names one input,
// so a different input sent under a committed input's ID is refused, is
// never answered with the committed reply, and leaves nothing in the log.
func TestAnotherInputUnderACommittedIDIsRefused(t *testing.T) {
	dir := t.TempDir()
	opts, cfg := paperBoostOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
	feedUntilReleased(t, feed)

	other := feed.last
	other.Sequence = feed.sequence
	if _, err := feed.client.Decide(context.Background(), other); err == nil || !strings.Contains(err.Error(), "committed with different content") {
		t.Fatalf("a different input under committed ID %s: %v, want a refusal", other.ID, err)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	recovery := recoverFile(t, opts.logPath)
	if last := recovery.Entries[len(recovery.Entries)-1].Envelope; last.Sequence == other.Sequence && last.ID == other.ID {
		t.Fatalf("the refused input was recorded")
	}
	if got := countRecords(recovery, journal.KindInput, event.SessionClosedEventType); got != int(feed.sequence-2)/4 {
		t.Errorf("the log holds %d session closes, want %d", got, (feed.sequence-2)/4)
	}
}

// TestAResumedEngineServesACommittedButUnsentOrderAgain: a crash after an
// input's group is flushed and before its reply reaches the adapter leaves
// a released order on disk that was never sent (ADR 0027, section 4). The
// engine resumed from that log answers the adapter's request for that
// input's reply with the reply recorded before the crash, byte for byte,
// order included, and records no second order.
func TestAResumedEngineServesACommittedButUnsentOrderAgain(t *testing.T) {
	dir := t.TempDir()
	first, cfg := paperBoostOptions(t, dir)
	first.logPath, first.outPath = filepath.Join(dir, "run-1.log"), filepath.Join(dir, "run-1.journal")
	stop := startEngine(t, first)
	feed := newBoostFeed(t, first.socketPath, cfg, "test-build", paperFirstInput)
	session := feedUntilReleased(t, feed)
	// The adapter never acts on this reply: the engine stops before it is
	// sent, as far as the adapter knows.
	unsent, unsentReply := feed.last, feed.lastReply
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the first run: %v", err)
	}
	asCrashed(t, first.logPath)

	resumed := first
	resumed.logPath, resumed.outPath, resumed.resumePath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal"), first.logPath
	resumed.approvalPath = "" // a crash resumes from its log, its approval included
	stop = startEngine(t, resumed)
	after := newBoostFeed(t, resumed.socketPath, cfg, "test-build", feed.sequence)
	again, err := after.client.Decide(context.Background(), unsent)
	if err != nil {
		t.Fatalf("ask the resumed engine for the committed reply to %s: %v", unsent.ID, err)
	}
	if want, got := wireBytes(t, unsentReply), wireBytes(t, again); !bytes.Equal(want, got) {
		t.Fatalf("the resumed engine served a different reply:\n before %s\n after  %s", want, got)
	}
	var bundle decisionsPayload
	if err := json.Unmarshal(again.Payload, &bundle); err != nil {
		t.Fatal(err)
	}
	sendable := 0
	for _, d := range bundle.Decisions {
		var p event.OrderReleasedPayload
		if d.Type == event.OrderReleasedEventType && json.Unmarshal(d.Payload, &p) == nil && p.Send {
			sendable++
		}
	}
	if sendable != 1 {
		t.Fatalf("the reply served again carries %d orders to send, want the one released before the crash", sendable)
	}
	// The adapter's next input continues the recovered sequence.
	after.sessions(session+1, session+2)
	_ = after.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the resumed run: %v", err)
	}
	before, now := recoverFile(t, first.logPath), recoverFile(t, resumed.logPath)
	if got, want := countRecords(now, journal.KindDecision, event.OrderReleasedEventType), countRecords(before, journal.KindDecision, event.OrderReleasedEventType); got != want {
		t.Errorf("the resumed log holds %d released orders, want the %d recorded before the crash", got, want)
	}
	if got := countRecords(now, journal.KindInput, event.SessionClosedEventType); got != session+2 {
		t.Errorf("the resumed log holds %d session closes, want %d: the reply served again records nothing", got, session+2)
	}
}

// lifecycle builds the venue's report of a released order's new status.
func lifecycle(o event.OrderReleasedPayload, status string, at time.Time) event.LimitOrderLifecyclePayload {
	return event.LimitOrderLifecyclePayload{
		AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-" + o.ClientOrderID, InstrumentID: o.InstrumentID,
		Side: o.Side, Status: status, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at,
	}
}

// TestABoostEngineRecordsTheAcknowledgementOfAnOrderItReleased: the venue's
// acknowledgement of a released order is recorded evidence (ADR 0022),
// carried as execution.order.lifecycle version 2 for a limit order, and a
// Boost engine records it and decides nothing from it. A report for an
// order this run never released is refused (docs/development.md principle
// 4): it is reconciliation's to explain (ADR 0019).
func TestABoostEngineRecordsTheAcknowledgementOfAnOrderItReleased(t *testing.T) {
	dir := t.TempDir()
	opts, cfg := paperBoostOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
	session := feedUntilReleased(t, feed)
	order := feed.released[0]
	at := boostSession(session).Add(time.Minute)

	feed.send(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack:"+order.ClientOrderID, at, lifecycle(order, event.OrderLifecycleStatusSubmitted, at))
	var bundle decisionsPayload
	if err := json.Unmarshal(feed.lastReply.Payload, &bundle); err != nil || len(bundle.Decisions) != 0 {
		t.Fatalf("the acknowledgement decided %d (%v), want nothing", len(bundle.Decisions), err)
	}

	unknown := order
	unknown.ClientOrderID = "not-released-here"
	raw, _ := json.Marshal(lifecycle(unknown, event.OrderLifecycleStatusSubmitted, at))
	in := event.Envelope{
		ID: "ack:unknown", Type: event.OrderLifecycleEventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: event.OrderLifecycleLimitVersion,
		EventTime: at, RecordedAt: at, Sequence: feed.sequence, Source: event.AdapterIBKR,
		StrategyVersion: feed.version, ConfigurationHash: feed.hash, PayloadHash: event.HashPayload(raw), Payload: raw,
	}
	if _, err := feed.client.Decide(context.Background(), in); err == nil || !strings.Contains(err.Error(), "not-released-here") {
		t.Fatalf("a report for an order this run never released: %v, want a refusal naming it", err)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	if !logHoldsInput(recoverFile(t, opts.logPath), "ack:"+order.ClientOrderID) {
		t.Fatal("the durable log does not hold the acknowledgement")
	}
}

// lifecycleIn reads the released order's lifecycle state from the durable
// log at path.
func lifecycleIn(t *testing.T, path, clientID string) report.OrderState {
	t.Helper()
	return orderIn(t, path, clientID).State
}

// orderIn reads the released order's lifecycle from the durable log at path.
func orderIn(t *testing.T, path, clientID string) report.Order {
	t.Helper()
	_, entries, err := report.LoadEntries(readFile(t, path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	orders, _, err := report.OrderLifecycles(entries, event.TargetWeightStrategyBoost)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.ClientOrderID == clientID {
			return o
		}
	}
	t.Fatalf("%s holds no order %s", path, clientID)
	return report.Order{}
}

// TestTheLogRecordsAnOrderCommittedThenReleasedThenAcknowledged: the order
// a paper engine releases is committed in the log once its group is
// flushed, released once the adapter's next input shows it holds the reply,
// and acknowledged once the venue's report is recorded (ADR 0027, section
// 4; ADR 0022). Here the venue's lifecycle report is the adapter's next
// input, before the stand-in venue's fill, so the report alone acknowledges
// the order, and the fill after it changes nothing.
func TestTheLogRecordsAnOrderCommittedThenReleasedThenAcknowledged(t *testing.T) {
	dir := t.TempDir()
	opts, cfg := paperBoostOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
	session := feedUntilReleased(t, feed)
	order := feed.released[0]

	if got := lifecycleIn(t, opts.logPath, order.ClientOrderID); got != report.LifecycleCommitted {
		t.Fatalf("after its release: %s, want %s", got, report.LifecycleCommitted)
	}
	at := boostSession(session).Add(time.Minute)
	feed.send(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack:"+order.ClientOrderID, at, lifecycle(order, event.OrderLifecycleStatusSubmitted, at))
	if got := orderIn(t, opts.logPath, order.ClientOrderID); got.State != report.LifecycleAcknowledged || got.Acknowledgement != event.OrderLifecycleStatusSubmitted {
		t.Fatalf("after the venue's lifecycle report: %s by %q, want %s by its status %q", got.State, got.Acknowledgement, report.LifecycleAcknowledged, event.OrderLifecycleStatusSubmitted)
	}
	feed.sessions(session+1, session+2)
	if got := orderIn(t, opts.logPath, order.ClientOrderID); got.State != report.LifecycleAcknowledged || got.Acknowledgement != event.OrderLifecycleStatusSubmitted {
		t.Fatalf("after the venue's fill: %s by %q, want it still acknowledged by the report", got.State, got.Acknowledgement)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
}

// releasingRun is a strategy's first paper run as the test of a refused
// record needs it: its options, its identity, and release, which feeds the
// started engine until it releases an order and returns the connection, the
// next sequence, that order and an instant after its release.
type releasingRun struct {
	opts          options
	version, hash string
	release       func(socketPath string) (*transport.Client, uint64, event.OrderReleasedPayload, time.Time)
}

func newReleasingRun(t *testing.T, strategy, dir string) releasingRun {
	t.Helper()
	if strategy == event.TargetWeightStrategyBoost {
		opts, cfg := paperBoostOptions(t, dir)
		return releasingRun{opts, event.ComposeStrategyVersion(cfg.StrategyID, targetweight.BoostRulesVersion, "test-build"), event.TargetWeightConfigurationHash(cfg),
			func(socketPath string) (*transport.Client, uint64, event.OrderReleasedPayload, time.Time) {
				feed := newBoostFeed(t, socketPath, cfg, "test-build", paperFirstInput)
				session := feedUntilReleased(t, feed)
				return feed.client, feed.sequence, feed.released[0], boostSession(session).Add(time.Minute)
			}}
	}
	opts, cfg := paperMomentumOptions(t, dir)
	return releasingRun{opts, event.ComposeStrategyVersion(cfg.StrategyID, targetweight.MomentumRulesVersion, "test-build"), event.TargetWeightConfigurationHash(cfg),
		func(socketPath string) (*transport.Client, uint64, event.OrderReleasedPayload, time.Time) {
			feed := newMomentumFeed(t, socketPath, cfg, "test-build", approvalSequence+1)
			month := readMonth(t, momentumMonthPath)
			for _, in := range month {
				feed.send(in)
			}
			for _, d := range feed.decisions {
				if d.Type == event.OrderReleasedEventType {
					var order event.OrderReleasedPayload
					if err := json.Unmarshal(d.Payload, &order); err != nil {
						t.Fatal(err)
					}
					return feed.client, feed.sequence, order, month[len(month)-1].EventTime.Add(time.Minute)
				}
			}
			t.Fatal("setup: the month released no order")
			return nil, 0, event.OrderReleasedPayload{}, time.Time{}
		}}
}

// dialEngine connects to the engine at socketPath.
func dialEngine(t *testing.T, socketPath string) *transport.Client {
	t.Helper()
	client, err := transport.Dial(socketPath)
	if err != nil {
		t.Fatalf("dial the engine: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// TestAResumedEngineRefusesTheRetirementARefusedRecordForbids: the log
// commits a refused venue record like any other input (ADR 0027, section 6:
// replay goes on past a refused input), so an engine resumed from its log
// refuses the retirement of the order the record names with the same words
// as the engine that never stopped, for a Boost run and a Momentum one alike
// (ADR 0026, point 2, "Boost", amended 2026-10-22; fail closed, AGENTS.md).
func TestAResumedEngineRefusesTheRetirementARefusedRecordForbids(t *testing.T) {
	for name, record := range map[string]struct {
		typ     string
		reason  string // what the record's own refusal must say; empty: not checked here
		payload func(o event.OrderReleasedPayload, at time.Time) (any, uint32)
	}{
		"a fill past the order's shares": {event.FillEventType, "past its", func(o event.OrderReleasedPayload, at time.Time) (any, uint32) {
			fill := event.TargetWeightFillPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "past", InstrumentID: o.InstrumentID,
				Side: o.Side, QuantityScale: o.QuantityScale, Quantity: o.Quantity + 1, Price: o.LimitPrice, FilledAt: at}
			return fill, fill.SchemaVersion()
		}},
		"a fill at an unknown version": {event.FillEventType, "", func(o event.OrderReleasedPayload, _ time.Time) (any, uint32) {
			return map[string]any{"client_order_id": o.ClientOrderID}, 99
		}},
		"a status report at an unknown version": {event.OrderLifecycleEventType, "", func(o event.OrderReleasedPayload, _ time.Time) (any, uint32) {
			return map[string]any{"client_order_id": o.ClientOrderID}, 99
		}},
	} {
		// Each strategy's refusal of a retirement of an order a venue named.
		for strategy, want := range map[string]string{event.TargetWeightStrategyBoost: "a venue has named", event.TargetWeightStrategyMomentum: "a venue record names"} {
			t.Run(strategy+", "+name, func(t *testing.T) {
				// answers runs an engine that refuses the record and is then asked
				// for the retirement, crashes times over: once the record is in
				// its log, and again once the retirement's refusal is. It returns
				// every answer to the retirement.
				// With them it returns the last log as a crash would leave it.
				answers := func(crashes int) ([]string, []byte) {
					dir := t.TempDir()
					run := newReleasingRun(t, strategy, dir)
					opts := run.opts
					opts.logPath, opts.outPath = filepath.Join(dir, "run-1.log"), filepath.Join(dir, "run-1.journal")
					stop := startEngine(t, opts)
					client, next, order, at := run.release(opts.socketPath)
					refused := func(typ string, version uint32, id string, sequence uint64, payload any) string {
						t.Helper()
						raw, err := json.Marshal(payload)
						if err != nil {
							t.Fatal(err)
						}
						_, err = client.Decide(context.Background(), event.Envelope{
							ID: id, Type: typ, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: version,
							EventTime: at, RecordedAt: at, Sequence: sequence, Source: event.AdapterIBKR,
							StrategyVersion: run.version, ConfigurationHash: run.hash, PayloadHash: event.HashPayload(raw), Payload: raw,
						})
						if err == nil {
							t.Fatalf("%s was read, want it refused", id)
						}
						return err.Error()
					}
					halt := func() {
						t.Helper()
						_ = client.Close()
						if err := stop(); err != nil {
							t.Fatalf("stop the engine: %v", err)
						}
					}
					payload, version := record.payload(order, at)
					// The record must be refused for its own fault (an overfill for
					// the overfill case), not for a schema or scale the payload got
					// wrong, or the retirement below proves nothing.
					if why := refused(record.typ, version, "bad-record", next, payload); !strings.Contains(why, record.reason) {
						t.Fatalf("the record was refused with %q, want a refusal that says %q", why, record.reason)
					}
					retirement := event.OrderRetiredPayload{
						AccountID: order.AccountID, ClientOrderID: order.ClientOrderID, InstrumentID: order.InstrumentID, Side: order.Side,
						QuantityScale: order.QuantityScale, Quantity: order.Quantity, LimitPrice: order.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "session over",
						RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
					var out []string
					for n := 0; ; n++ {
						if n > 0 || crashes == 0 {
							out = append(out, refused(event.OrderRetiredEventType, retirement.SchemaVersion(), "retired:late", next+1, retirement))
						}
						halt()
						if n == crashes {
							return out, readFile(t, asCrashed(t, opts.logPath))
						}
						asCrashed(t, opts.logPath)
						opts.resumePath, opts.approvalPath = opts.logPath, "" // a crash resumes from its log, its approval included
						opts.logPath, opts.outPath = filepath.Join(dir, fmt.Sprintf("run-%d.log", n+2)), filepath.Join(dir, fmt.Sprintf("run-%d.journal", n+2))
						stop = startEngine(t, opts)
						client = dialEngine(t, opts.socketPath)
					}
				}
				never, neverLog := answers(0)
				resumed, resumedLog := answers(2)
				if len(never) != 1 || !strings.Contains(never[0], want) {
					t.Fatalf("the engine that never stopped answers the retirement %q, want it refused as an order a venue named", never)
				}
				if len(resumed) != 2 || resumed[0] != never[0] || resumed[1] != never[0] {
					t.Errorf("the resumed engines answer the retirement %q, want the never-stopped engine's %q each time", resumed, never[0])
				}
				// Each refusal is recorded once, the retirement's too, however often
				// the engine resumed and was asked (docs/manual/engine.md, "A venue
				// report the engine refuses"; ADR 0027).
				if !bytes.Equal(resumedLog, neverLog) {
					t.Error("the log after two crashes is not byte for byte the log of the engine that never stopped")
				}
				for _, id := range []string{"bad-record", "retired:late"} {
					if n := bytes.Count(neverLog, []byte(`"id":"input-refused:`+id+`"`)); n != 1 {
						t.Errorf("the log holds %d records of the refusal of %s, want 1", n, id)
					}
				}
			})
		}
	}
}
