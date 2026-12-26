package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// A paper run's input that repeats a key, delivered through the socket after
// the run's configuration and approval, is committed with its refusal and
// stops the run, on Boost and on Momentum alike, whatever the recorded input
// of event.RecordsRefusal it is: a fill, an order lifecycle report, a broker
// snapshot, a reconciliation or an order's retirement. The restart that reads
// its folder refuses for a person and keeps the log in place, unchanged, and
// so does each real start, a resume and an approved fresh run. Were its
// committed records read past the reader, the resume's own check would refuse
// a broker snapshot or a reconciliation, and only those
// (event.RefusalStopsRun), and resuming them under the same build would
// record the refused group again byte for byte and stop on the same refusal
// (ADR 0027, "How it is read"; docs/manual/restart.md, "The stop sentence";
// fail closed, AGENTS.md).
func TestACommittedAmbiguousInputStopsEveryStartAndOnlyAReadingStopsTheResumeCheck(t *testing.T) {
	for name, row := range committedAmbiguousRows(4000) {
		t.Run(name, func(t *testing.T) {
			opts, cfg := paperBoostOptions(t, t.TempDir())
			stop := startEngine(t, opts)
			feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
			session := feedUntilReleased(t, feed)
			assertCommittedAmbiguousInputStopsEveryStart(t, opts, row, feed.released[0], boostSession(session).Add(time.Minute),
				feed.trySend, feed.client.Close, stop, func(t *testing.T) {
					assertBothStartsRefuse(t, opts, boostOptions, boostAsOf, event.OperatorRunApprovedPayload{
						AccountID: cfg.AccountID, ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 18, 13, 0, 0, 0, time.UTC),
						Boost: event.BoostStateInForce{Latched: new(false)},
					})
				})
		})
	}
}

// The same on a paper IRA, the Traditional IRA's Momentum run: each recorded
// input that repeats a key, on a buy the synthetic month released to be
// sent, is committed with its refusal, stops the run and every start, and
// resumes directly to the same refusal and the same group (ADR 0026, point
// 2; ADR 0027, "How it is read"; docs/manual/restart.md, "The stop
// sentence").
func TestACommittedAmbiguousMomentumInputStopsEveryStartAndOnlyAReadingStopsTheResumeCheck(t *testing.T) {
	for name, row := range committedAmbiguousRows(10000) {
		t.Run(name, func(t *testing.T) {
			opts, cfg := paperMomentumOptions(t, t.TempDir())
			stop := startEngine(t, opts)
			feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
			for _, in := range readMonth(t, momentumMonthPath) {
				feed.send(in)
			}
			assertCommittedAmbiguousInputStopsEveryStart(t, opts, row, releasedMomentumBuy(t, feed.decisions),
				time.Date(2025, time.February, 3, 15, 0, 0, 0, time.UTC), feed.trySend, feed.client.Close, stop, func(t *testing.T) {
					assertBothStartsRefuse(t, opts, momentumOptions, "2025-02-03T21:00:00Z", event.OperatorRunApprovedPayload{
						AccountID: cfg.AccountID, ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC),
						Momentum: &event.MomentumStateInForce{},
					})
				})
		})
	}
}

// committedAmbiguousRow is one input type whose refusal is recorded
// (event.RecordsRefusal) and that the adapter sends through the socket.
type committedAmbiguousRow struct {
	eventType string
	// body is the input, clean, about the released order o at at.
	body func(o event.OrderReleasedPayload, at time.Time) interface{ SchemaVersion() uint32 }
	// repeat is the key the ambiguous body states a second time and the
	// value the body already gives it.
	repeat func(event.OrderReleasedPayload) (key, value string)
	// checkRefuses is whether the resume's check of the committed records
	// refuses them on the input's own type (event.RefusalStopsRun).
	checkRefuses bool
}

// committedAmbiguousRows are the socket's inputs whose refusal is recorded,
// with an account reading stating cash as the account's net liquidation and
// total cash. operator.rebalance.cleared is the other such type; it never
// arrives over the socket (TestAnAmbiguousClearanceOverTheSocketIsRefusedAsForeignAndNothingIsCommitted).
func committedAmbiguousRows(cash float64) map[string]committedAmbiguousRow {
	return map[string]committedAmbiguousRow{
		"a fill": {event.FillEventType, func(o event.OrderReleasedPayload, at time.Time) interface{ SchemaVersion() uint32 } {
			return event.TargetWeightFillPayload{
				QuantityScale: o.QuantityScale, AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "fill:" + o.ClientOrderID,
				InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, Price: o.LimitPrice, FilledAt: at,
			}
		}, repeatInstrument, false},
		"an order lifecycle report": {event.OrderLifecycleEventType, func(o event.OrderReleasedPayload, at time.Time) interface{ SchemaVersion() uint32 } {
			report := lifecycle(o, event.OrderLifecycleStatusSubmitted, at)
			report.QuantityScale = o.QuantityScale
			return report
		}, repeatInstrument, false},
		"an order retirement": {event.OrderRetiredEventType, func(o event.OrderReleasedPayload, at time.Time) interface{ SchemaVersion() uint32 } {
			return event.OrderRetiredPayload{
				QuantityScale: o.QuantityScale, AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID,
				Side: o.Side, Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver,
				Detail: "the session was over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at,
			}
		}, repeatInstrument, false},
		"a broker snapshot": {event.BrokerSnapshotEventType, func(o event.OrderReleasedPayload, at time.Time) interface{ SchemaVersion() uint32 } {
			return event.BrokerSnapshotPayload{AccountID: o.AccountID, AsOf: at, MarketOpen: true, Unreadable: []string{},
				NetLiquidation: cash, ExcessLiquidity: cash, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
		}, repeatAccount, true},
		"a reconciliation": {event.ReconciliationEventType, func(o event.OrderReleasedPayload, at time.Time) interface{ SchemaVersion() uint32 } {
			return event.ReconciliationPayload{AccountID: o.AccountID, ReconciliationID: "reconciliation:" + at.Format(time.RFC3339),
				Trigger: event.ReconciliationTriggerMorning, AsOf: at, Unreadable: []string{}, Positions: []event.AccountPosition{},
				TotalCash: cash, Currency: "USD"}
		}, repeatAccount, true},
	}
}

// assertCommittedAmbiguousInputStopsEveryStart sends row's input about order
// at at, with its key repeated, through send on the run opts describes,
// closes the connection, stops the run, and checks what every start makes
// of the log: the folder's reader refuses it for a person and keeps it in
// place, each real start (bothStarts) refuses, the resume's check of the
// committed records refuses only a reading, and a direct same-build resume
// returns the refusal alone and records the refused group byte for byte.
func assertCommittedAmbiguousInputStopsEveryStart(t *testing.T, opts options, row committedAmbiguousRow, order event.OrderReleasedPayload, at time.Time,
	send func(eventType string, version uint32, id string, at time.Time, payload any) error, closeFeed, stop func() error, bothStarts func(*testing.T)) {
	t.Helper()
	body := row.body(order, at)
	clean, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	key, value := row.repeat(order)
	ambiguous := json.RawMessage(`{"` + key + `":"` + value + `",` + string(clean[1:]))
	if err := send(row.eventType, body.SchemaVersion(), "report:ambiguous", at, ambiguous); err == nil ||
		!strings.Contains(err.Error(), row.eventType+` payload: key "`+key+`" is stated more than once`) {
		t.Fatalf("the input that repeats a key = %v, want it refused naming the repeated %q", err, key)
	}
	_ = closeFeed()
	var failed *event.ProcessingFailedError
	if err := stop(); !errors.As(err, &failed) || !failed.Refused {
		t.Fatalf("run = %v, want the refusal to stop it", err)
	}
	refused := readFile(t, opts.logPath)
	assertCommittedRefusal(t, opts.logPath, "report:ambiguous", `{"`+key+`":"`+value+`",`, "report:later")

	// The restart through the folder's logs: the refusal's own line is the
	// first failure, so it is the repeat, kept in place.
	_, _, err = readLogs(options{logPath: filepath.Join(filepath.Dir(opts.logPath), "next.log")})
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) || repeated.Key != key || !strings.Contains(err.Error(), "keep run.log unchanged where it is; do not quarantine") ||
		strings.Contains(err.Error(), quarantineFolder+" and start again") {
		t.Errorf("the restart = %v, want the repeated key %q, kept in place", err, key)
	}
	if now, err := os.ReadFile(opts.logPath); err != nil || !bytes.Equal(now, refused) {
		t.Fatalf("the restart left the refused log changed or moved (%v), want it byte-identical where it is", err)
	}
	bothStarts(t)

	// The committed records read past the reader.
	committed, _ := committedFromRawLines(t, opts.logPath)
	comp, err := compose(opts.configPath, opts.build, mustAsOf(t, opts.asOf))
	if err != nil {
		t.Fatal(err)
	}
	err = checkResumable(committed, logHeader(comp), comp.configEnvelope)
	switch want := "the run stopped for a person at " + row.eventType + " report:ambiguous"; {
	case row.checkRefuses && (err == nil || !strings.Contains(err.Error(), want)):
		t.Errorf("the resume check = %v, want %q", err, want)
	case !row.checkRefuses && err != nil:
		t.Errorf("the resume check = %v, want no refusal on the input's type", err)
	}

	resumed, err := resumeDirectly(t, opts, comp, committed)
	var divergence *journal.ResumeDivergenceError
	var durability *journal.DurabilityError
	if !errors.As(err, &failed) || !failed.Refused || failed.InputID != "report:ambiguous" || errors.As(err, &divergence) || errors.As(err, &durability) {
		t.Errorf("the direct resume = %v, want the refusal of report:ambiguous alone", err)
	}
	if got, want := lastGroup(t, resumed), lastGroup(t, refused); !bytes.Equal(got, want) {
		t.Errorf("the direct resume recorded the refused group as\n%s\nwant\n%s", got, want)
	}
}

// releasedMomentumBuy is the first buy among decisions released to be sent.
func releasedMomentumBuy(t *testing.T, decisions []event.Envelope) event.OrderReleasedPayload {
	t.Helper()
	for _, d := range decisions {
		if d.Type != event.OrderReleasedEventType {
			continue
		}
		var p event.OrderReleasedPayload
		if err := json.Unmarshal(d.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if p.Side == event.OrderSideBuy && p.Send {
			return p
		}
	}
	t.Fatal("setup: the month released no buy to send")
	return event.OrderReleasedPayload{}
}

// An operator.rebalance.cleared is an operator input: it reaches the run
// only through the operator inbox, which refuses one that repeats a field
// before it is recorded (TestAnAmbiguousClearanceInTheInboxStopsTheDeliveryWithNothingCommitted).
// One that repeats a key, sent through the socket under the configured
// adapter's name after a paper Boost run released an order, is refused by
// the identity check before any decoder or the repeat's own refusal reads
// it: the run stops naming its source, ID and type, nothing is committed,
// and the log reads back clean, with no repeated key for a start to refuse
// (ADR 0025, point 3; ADR 0027, "How it is read"; docs/manual/operator.md,
// "The operator inbox").
func TestAnAmbiguousClearanceOverTheSocketIsRefusedAsForeignAndNothingIsCommitted(t *testing.T) {
	opts, cfg := paperBoostOptions(t, t.TempDir())
	ended := startRun(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
	session := feedUntilReleased(t, feed)
	order := feed.released[0]
	at := boostSession(session).Add(time.Minute)
	clean, err := json.Marshal(event.RebalanceClearedPayload{
		AccountID: order.AccountID, AsOf: at, DecisionID: order.Tag, ClientOrderIDs: []string{order.ClientOrderID},
		Operator: "owner", Detail: "never sent",
	})
	if err != nil {
		t.Fatal(err)
	}
	ambiguous := json.RawMessage(`{"account_id":"` + order.AccountID + `",` + string(clean[1:]))
	cleared := event.Envelope{
		ID: "cleared:ambiguous", Type: event.RebalanceClearedEventType, EnvelopeVersion: event.CurrentEnvelopeVersion,
		SchemaVersion: event.RebalanceClearedSchemaVersion, EventTime: at, RecordedAt: at, Sequence: feed.sequence, Source: event.AdapterIBKR,
		StrategyVersion: feed.version, ConfigurationHash: feed.hash, PayloadHash: event.HashPayload(ambiguous), Payload: ambiguous,
	}
	refuseForeign(t, opts, feed, ended, cleared)

	recovery, err := recoverLogFile(opts.logPath)
	if err != nil {
		t.Fatalf("the log reads back as %v, want it clean: nothing ambiguous was committed", err)
	}
	for _, entry := range recovery.Entries {
		if entry.Envelope.ID == cleared.ID || entry.Envelope.Type == event.InputRefusedEventType {
			t.Fatalf("the log holds %s %s, want neither the clearance nor a refusal mark", entry.Envelope.Type, entry.Envelope.ID)
		}
	}
	if _, _, err := readLogs(options{logPath: filepath.Join(filepath.Dir(opts.logPath), "next.log")}); err != nil {
		t.Errorf("the restart's read of the folder = %v, want no refusal: the log holds no repeated key", err)
	}
}

// The control: a paper Boost run's fill of a released order that reads
// clean and that the order refuses is an ordinary refusal. The run goes on
// and stops cleanly, and the same build resumes its crashed log, recording
// the refused fill's group again byte for byte (ADR 0027; docs/manual/
// restart.md, "Resuming after a crash").
func TestACleanRefusalOfAReleasedOrdersFillResumesAndRecordsItsGroupAgain(t *testing.T) {
	opts, cfg := paperBoostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
	session := feedUntilReleased(t, feed)
	order := feed.released[0]
	at := boostSession(session).Add(time.Minute)
	if err := feed.trySend(event.FillEventType, event.FillTargetWeightVersion, "report:refused", at, event.TargetWeightFillPayload{
		AccountID: order.AccountID, ClientOrderID: order.ClientOrderID, FillID: "fill:" + order.ClientOrderID, InstrumentID: order.InstrumentID,
		Side: order.Side, Quantity: order.Quantity * 2, Price: order.LimitPrice, FilledAt: at,
	}); err == nil || !strings.Contains(err.Error(), order.ClientOrderID) {
		t.Fatalf("a fill of twice the order = %v, want it refused naming %s", err, order.ClientOrderID)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("run = %v, want a clean stop: an ordinary refusal ends nothing", err)
	}
	if got := refusalsIn(t, opts.logPath); len(got) != 1 || got[0].Envelope.CausationID != "report:refused" {
		t.Fatalf("the log holds %+v, want one record refusing the fill", got)
	}
	first := readFile(t, asCrashed(t, opts.logPath))

	second := opts
	second.approvalPath, second.resumePath = "", opts.logPath
	second.logPath, second.outPath = filepath.Join(filepath.Dir(opts.logPath), "second.log"), filepath.Join(t.TempDir(), "second.journal")
	run := resumeEngine(t, second)
	if err := run.stop(); err != nil {
		t.Fatalf("resume: %v\n%s", err, run.out.String())
	}
	if !bytes.HasPrefix(readFile(t, second.logPath), first) {
		t.Error("the resumed log does not begin with the log it resumed from, so the refused group was not recorded again")
	}
}

// resumeDirectly resumes committed into a new log in its own temporary
// folder under comp, opts' own build and configuration, armed with the
// approval the records hold as a resume is (checkRecordedApproval), and
// returns the new log's bytes and what the resume returned. It is the
// same-build resume of retained records, apart from the reader and the
// resume check (checkResumable), which refuse the log first.
func resumeDirectly(t *testing.T, opts options, comp composition, committed journal.Recovery) ([]byte, error) {
	t.Helper()
	resuming := opts
	resuming.resumePath = opts.logPath
	recorded, err := checkRecordedApproval(resuming, comp, committed)
	if err != nil {
		t.Fatal(err)
	}
	if err := armApproval(comp.handler, recorded); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "direct.log")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	log, err := journal.CreateLog(file, logHeader(comp))
	if err != nil {
		t.Fatal(err)
	}
	recorder := journal.NewDurableRecorder(comp.handler, log, durableRecordLimit)
	engine, err := replay.New(recorder)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWaitBound(t))
	defer cancel()
	resumeErr := resumeRun(ctx, engine, recorder, committed)
	return readFile(t, path), resumeErr
}

// lastGroup is a durable log's last three lines: a refused input's record,
// its mark and the commit that closes them.
func lastGroup(t *testing.T, raw []byte) []byte {
	t.Helper()
	lines := bytes.SplitAfter(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) < 4 {
		t.Fatalf("the log has %d lines, want a header and a group", len(lines))
	}
	return bytes.Join(lines[len(lines)-3:], nil)
}

// mustAsOf is the run's declared start as run reads it.
func mustAsOf(t *testing.T, asOf string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, asOf)
	if err != nil {
		t.Fatal(err)
	}
	return at.UTC()
}
