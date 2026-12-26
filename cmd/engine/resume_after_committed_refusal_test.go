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

// A paper Boost run's input that repeats a key, delivered through the socket
// after the run's configuration and approval, is committed with its refusal
// and stops the run. The restart that reads its folder refuses for a person
// and keeps the log in place, unchanged. Were its committed records read past
// the reader, the resume's own check would refuse a broker snapshot or a
// reconciliation, and only those (event.RefusalStopsRun), and resuming them
// under the same build would record the refused group again byte for byte
// and stop on the same refusal (ADR 0027, "How it is read"; docs/manual/
// restart.md, "The stop sentence"; fail closed, AGENTS.md).
func TestACommittedAmbiguousInputStopsEveryStartAndOnlyAReadingStopsTheResumeCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		eventType string
		version   uint32
		body      func(event.OrderReleasedPayload, time.Time) any
		repeat    func(event.OrderReleasedPayload) (key, value string)
		// checkRefuses is whether the resume's check of the committed
		// records refuses them on the input's own type.
		checkRefuses bool
	}{
		"a fill": {event.FillEventType, event.FillTargetWeightVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return event.TargetWeightFillPayload{
				AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "fill:" + o.ClientOrderID, InstrumentID: o.InstrumentID,
				Side: o.Side, Quantity: o.Quantity, Price: o.LimitPrice, FilledAt: at,
			}
		}, repeatInstrument, false},
		"an order lifecycle report": {event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return lifecycle(o, event.OrderLifecycleStatusSubmitted, at)
		}, repeatInstrument, false},
		"a broker snapshot": {event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return event.BrokerSnapshotPayload{AccountID: o.AccountID, AsOf: at, MarketOpen: true, Unreadable: []string{},
				NetLiquidation: 4000, ExcessLiquidity: 4000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
		}, repeatAccount, true},
		"a reconciliation": {event.ReconciliationEventType, event.ReconciliationSchemaVersion, func(o event.OrderReleasedPayload, at time.Time) any {
			return event.ReconciliationPayload{AccountID: o.AccountID, ReconciliationID: "reconciliation:" + at.Format(time.RFC3339),
				Trigger: event.ReconciliationTriggerMorning, AsOf: at, Unreadable: []string{}, Positions: []event.AccountPosition{},
				TotalCash: 4000, Currency: "USD"}
		}, repeatAccount, true},
	} {
		t.Run(name, func(t *testing.T) {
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
			key, value := tc.repeat(order)
			ambiguous := json.RawMessage(`{"` + key + `":"` + value + `",` + string(clean[1:]))
			if err := feed.trySend(tc.eventType, tc.version, "report:ambiguous", at, ambiguous); err == nil {
				t.Fatal("the engine accepted an input that repeats a key")
			}
			_ = feed.client.Close()
			var failed *event.ProcessingFailedError
			if err := stop(); !errors.As(err, &failed) || !failed.Refused {
				t.Fatalf("run = %v, want the refusal to stop it", err)
			}
			refused := readFile(t, opts.logPath)

			// The restart through the folder's logs: the refusal's own line
			// is the first failure, so it is the repeat, kept in place.
			_, _, err = readLogs(options{logPath: filepath.Join(filepath.Dir(opts.logPath), "next.log")})
			var repeated *journal.RepeatedKeyError
			if !errors.As(err, &repeated) || repeated.Key != key || !strings.Contains(err.Error(), "keep run.log unchanged where it is; do not quarantine") ||
				strings.Contains(err.Error(), quarantineFolder+" and start again") {
				t.Errorf("the restart = %v, want the repeated key %q, kept in place", err, key)
			}
			if now, err := os.ReadFile(opts.logPath); err != nil || !bytes.Equal(now, refused) {
				t.Fatalf("the restart left the refused log changed or moved (%v), want it byte-identical where it is", err)
			}

			// The committed records read past the reader.
			committed, _ := committedFromRawLines(t, opts.logPath)
			comp, err := compose(opts.configPath, opts.build, mustAsOf(t, opts.asOf))
			if err != nil {
				t.Fatal(err)
			}
			err = checkResumable(committed, logHeader(comp), comp.configEnvelope)
			switch want := "the run stopped for a person at " + tc.eventType + " report:ambiguous"; {
			case tc.checkRefuses && (err == nil || !strings.Contains(err.Error(), want)):
				t.Errorf("the resume check = %v, want %q", err, want)
			case !tc.checkRefuses && err != nil:
				t.Errorf("the resume check = %v, want no refusal on a venue report's type", err)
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
		})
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
