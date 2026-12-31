package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// foreignSource names no adapter a configuration can name (ADR 0025, point
// 3: the live engine's adapter is ibkr).
const foreignSource = "test-adapter"

// identityBar is session i's SPY bar as source sends it at sequence.
func identityBar(t *testing.T, feed *boostFeed, i int, source string, sequence uint64) event.Envelope {
	t.Helper()
	at, price := boostSession(i), boostClose(i)
	view := func(label string) event.PriceView {
		return event.PriceView{View: label, Open: price, High: price, Low: price, Close: price, Volume: 1e6}
	}
	raw, err := json.Marshal(event.CompletedBarAdjustedPayload{
		CompletedBarPayload: event.CompletedBarPayload{InstrumentID: "SPY", PeriodEnd: at, SplitAdjusted: view(event.ViewSplitAdjusted), Raw: view(event.ViewRaw)},
		Adjusted:            view(event.ViewAdjusted), AdjustedBase: "2024-01-02",
	})
	if err != nil {
		t.Fatal(err)
	}
	return event.Envelope{
		ID: "identity-bar:" + source, Type: event.CompletedBarEventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: event.CompletedBarAdjustedVersion,
		EventTime: at, RecordedAt: at, Sequence: sequence, Source: source,
		StrategyVersion: feed.version, ConfigurationHash: feed.hash, PayloadHash: event.HashPayload(raw), Payload: raw,
	}
}

// identityOptions is a Boost invocation in mode, with the sequence its
// adapter's first input carries.
func identityOptions(t *testing.T, mode, dir string) (options, event.TargetWeightConfigurationPayload, uint64) {
	t.Helper()
	if mode == modePaper {
		opts, cfg := paperBoostOptions(t, dir)
		return opts, cfg, paperFirstInput
	}
	opts := boostOptions(t, dir)
	return opts, boostConfiguration(t, opts.configPath), 2
}

// awaitRunEnd waits for a run started by startRun to end by itself.
func awaitRunEnd(t *testing.T, ended <-chan error) error {
	t.Helper()
	select {
	case err := <-ended:
		return err
	case <-time.After(testWaitBound(t)):
		t.Fatal("the run did not stop by itself")
		return nil
	}
}

// startRun starts the engine and reports, on the channel, how it ended, so
// a test can tell a run that stops itself from one it stops.
func startRun(t *testing.T, opts options) <-chan error {
	t.Helper()
	ended := make(chan error, 1)
	startEngineInvocation(t, func(ctx context.Context, out io.Writer) error {
		err := run(ctx, opts, out)
		ended <- err
		return err
	})
	return ended
}

// refuseForeign sends foreign and checks the refusal (ADR 0025, point 3): the
// sender is told, and the run stops, with an error naming the envelope's
// source, ID and type; the run ending in an error is what fails its unit and
// pages. The durable log is byte for byte what it was before.
func refuseForeign(t *testing.T, opts options, feed *boostFeed, ended <-chan error, foreign event.Envelope) {
	t.Helper()
	before := readFile(t, opts.logPath)
	_, refusal := feed.client.Decide(context.Background(), foreign)
	if refusal == nil || !strings.Contains(refusal.Error(), "names source") {
		t.Fatalf("socket reply for %q from %q = %v, want identity refusal", foreign.Type, foreign.Source, refusal)
	}
	stopped := awaitRunEnd(t, ended)
	for what, err := range map[string]error{"the reply": refusal, "the run's end": stopped} {
		if err == nil {
			t.Fatalf("%s is no error, want the identity refusal", what)
		}
		for _, named := range []string{foreign.Source, foreign.ID, foreign.Type, event.AdapterIBKR} {
			if !strings.Contains(err.Error(), strconv.Quote(named)) {
				t.Errorf("%s is %q, want it to name %q", what, err, named)
			}
		}
	}
	if after := readFile(t, opts.logPath); !bytes.Equal(before, after) {
		t.Fatalf("the refused envelope changed the durable log: %d bytes before, %d after, added %q", len(before), len(after), bytes.TrimPrefix(after, before))
	}
}

// TestAForeignEnvelopeIsRefusedUnrecordedAndStopsTheRun: a live engine
// refuses any adapter but the one its configuration names (ADR 0025, point
// 3), on any envelope and not only the first. The log holds what the engine
// applied, so nothing refused here is in it. That covers the sources the
// engine gives its own inputs, which never arrive over the socket.
func TestAForeignEnvelopeIsRefusedUnrecordedAndStopsTheRun(t *testing.T) {
	for _, mode := range []string{modeDryRun, modePaper} {
		for _, source := range []string{foreignSource, sourceEngine, operator.Source, event.FlexSource} {
			t.Run(mode+"/"+source, func(t *testing.T) {
				opts, cfg, first := identityOptions(t, mode, t.TempDir())
				ended := startRun(t, opts)
				feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", first)
				feed.sessions(0, 1)
				refuseForeign(t, opts, feed, ended, identityBar(t, feed, 1, source, feed.sequence))
			})
		}
	}
}

// TestAForeignEnvelopeStopsTheRunWhateverElseItCarries: the refusal does not
// depend on the envelope being otherwise acceptable, and a committed input's
// ID does not get a foreign sender that input's reply.
func TestAForeignEnvelopeStopsTheRunWhateverElseItCarries(t *testing.T) {
	for name, change := range map[string]func(*event.Envelope){
		"out of sequence":        func(e *event.Envelope) { e.Sequence += 5 },
		"a committed input's ID": func(e *event.Envelope) { e.ID = "session:0" },
	} {
		t.Run(name, func(t *testing.T) {
			opts, cfg, first := identityOptions(t, modeDryRun, t.TempDir())
			ended := startRun(t, opts)
			feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", first)
			feed.sessions(0, 1)
			if !logHoldsInput(recoverFile(t, opts.logPath), "session:0") {
				t.Fatal("the run did not commit session:0")
			}
			foreign := identityBar(t, feed, 1, foreignSource, feed.sequence)
			change(&foreign)
			refuseForeign(t, opts, feed, ended, foreign)
		})
	}
}

// TestAForeignEnvelopeDeliversNoPendingOperatorRecord: the operator's
// pending records are delivered with an input the configured adapter sends,
// never with a refused one (ADR 0025, point 3), so the instruction is still
// pending for the resumed run.
func TestAForeignEnvelopeDeliversNoPendingOperatorRecord(t *testing.T) {
	opts := inboxOptions(t, t.TempDir())
	ended := startRun(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, opts.configPath), "test-build", 2)
	feed.sessions(0, 1)
	pending := writeKillSwitch(t, opts.operatorDir, "joint", boostSession(1).Add(-time.Hour), true)
	refuseForeign(t, opts, feed, ended, identityBar(t, feed, 1, foreignSource, feed.sequence))
	if _, err := os.Stat(noteFor(opts.operatorDir, pending.FileName(), deliveredSuffix)); !os.IsNotExist(err) {
		t.Fatalf("the pending operator record is marked delivered (%v)", err)
	}
}

// TestAMarketDataEnvelopeFirstAfterAReconnectIsAccepted: the configured
// adapter forwards the data job's envelopes unchanged, so one can be the
// first a new connection carries.
func TestAMarketDataEnvelopeFirstAfterAReconnectIsAccepted(t *testing.T) {
	opts, cfg, first := identityOptions(t, modePaper, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", first)
	feed.sessions(0, 1)
	if err := feed.client.Close(); err != nil {
		t.Fatal(err)
	}
	again := newBoostFeed(t, opts.socketPath, cfg, "test-build", feed.sequence)
	bar := identityBar(t, again, 1, "marketdata", feed.sequence)
	// The engine serves one connection at a time and may still be letting
	// the closed one go.
	for deadline := time.Now().Add(testWaitBound(t)); ; {
		_, err := again.client.Decide(context.Background(), bar)
		if err == nil {
			break
		}
		if time.Now().After(deadline) || strings.Contains(err.Error(), "marketdata") {
			t.Fatalf("the data job's envelope after a reconnect: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
		again = newBoostFeed(t, opts.socketPath, cfg, "test-build", feed.sequence)
	}
	_ = again.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	if !logHoldsInput(recoverFile(t, opts.logPath), bar.ID) {
		t.Fatal("the durable log does not hold the data job's envelope")
	}
}

// The Python producers share event constants with Go through
// adapter/ibkr/tests/test_wire_versions.py. Only KINDS in
// adapter/marketdata/kinds.py comes from the data job. The adapter's outbox
// also carries reports, retirements, reconciliations and margin readings
// outside ADAPTER_KINDS. Flex writes its own files (ADR 0019).
var socketInputs = map[string][]string{
	event.AdapterIBKR: {
		event.AccountSnapshotEventType, event.BrokerSnapshotEventType, event.MarkRecordedEventType,
		event.MarkUnavailableEventType, event.ReconciliationEventType, event.MarginReadingEventType,
		event.FillEventType, event.OrderLifecycleEventType, event.OrderRetiredEventType,
	},
	sourceMarketData: {
		event.SessionCalendarEventType, event.UniverseSnapshotEventType, event.CompletedBarEventType,
		event.SessionClosedEventType, event.CloseHistoryEventType, event.SessionRetractedEventType,
	},
}

// feedSource labels synthetic inputs as the two Python producers do.
func feedSource(t *testing.T, kind string) string {
	t.Helper()
	for source, kinds := range socketInputs {
		if slices.Contains(kinds, kind) {
			return source
		}
	}
	t.Fatalf("no socket producer for %q", kind)
	return ""
}

// TestTheIdentityCheckIsComposedInEveryServingMode checks the source and
// type together, including live, which cannot start yet (checkSendingGate).
func TestTheIdentityCheckIsComposedInEveryServingMode(t *testing.T) {
	internal := []string{
		event.KillSwitchEventType, event.RebalanceClearedEventType, event.AlertAcknowledgedEventType,
		event.OperatorRunApprovedEventType, event.TargetWeightConfigurationEventType,
		event.EngineStateEventType, event.TargetsDecidedEventType, event.CashMovementEventType,
		event.CostEventType, event.DividendEventType, event.FlexStatusEventType, event.MarketCorporateActionEventType,
		event.RunCompletedEventType, event.AdapterRunStoppedEventType, event.InputRefusedEventType,
		event.OrderReleasedEventType, event.OrderRefusedEventType, event.OrderPlannedEventType,
		event.OrderSkippedEventType, event.MarginAlarmEventType, event.SaleWithheldEventType,
		event.RunApprovalAcceptedEventType, event.ReconciliationResultEventType,
		event.ConfigurationEventType, event.CampaignExitedEventType, event.CampaignCashInLieuEventType,
		event.InstrumentSymbolChangedEventType, "unknown\nkind", "",
	}
	for _, mode := range []string{modeDryRun, modePaper, modeLive} {
		identity := servingIdentity(composition{mode: mode, adapter: event.AdapterIBKR})
		if identity == nil {
			t.Fatalf("%s composes no identity check", mode)
		}
		for _, source := range []string{event.AdapterIBKR, sourceMarketData, foreignSource, sourceEngine, operator.Source, event.FlexSource, "IBKR", ""} {
			check := func(kind string, accepted bool) {
				err := identity.check(event.Envelope{ID: "in", Source: source, Type: kind})
				if (err == nil) != accepted {
					t.Errorf("%s: %q from %q gave %v, want accepted %v", mode, kind, source, err, accepted)
				}
			}
			for producer, kinds := range socketInputs {
				for _, kind := range kinds {
					check(kind, source == producer)
				}
			}
			for _, kind := range internal {
				check(kind, false)
			}
		}
	}
}

// TestSocketCannotChangeTheGate checks the state a restart would inherit
// (ADR 0027). Only the inbox's kill switch has taken effect, even when a
// socket message claims to release it under the configured adapter's name.
func TestSocketCannotChangeTheGate(t *testing.T) {
	at := boostSession(1)
	for _, tc := range []struct {
		kind, source string
		version      uint32
		payload      any
	}{
		{event.KillSwitchEventType, event.AdapterIBKR, event.KillSwitchSchemaVersion,
			event.KillSwitchPayload{AccountID: "joint", AsOf: at, Engaged: false, Operator: "owner", Detail: "release"}},
		{event.RebalanceClearedEventType, event.AdapterIBKR, event.RebalanceClearedSchemaVersion,
			event.RebalanceClearedPayload{AccountID: "joint", AsOf: at, DecisionID: "targets:test", ClientOrderIDs: []string{"order-1"}, Operator: "owner", Detail: "clear"}},
		{event.AlertAcknowledgedEventType, event.AdapterIBKR, event.AlertAcknowledgedSchemaVersion,
			event.AlertAcknowledgedPayload{AccountID: "joint", AcknowledgedAt: at, AlertKey: "alert", AcknowledgedBy: "owner", Detail: "seen"}},
		{event.OperatorRunApprovedEventType, event.AdapterIBKR, event.OperatorRunApprovedSchemaVersion,
			json.RawMessage(readFile(t, writeFirstRunApproval(t, "joint")))},
		{event.EngineStateEventType, event.AdapterIBKR, event.EngineStateScopedVersion,
			event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "halt"}},
		{event.TargetsDecidedEventType, event.AdapterIBKR, event.TargetsDecidedSchemaVersion, nil},
		{event.AccountSnapshotEventType, sourceMarketData, event.AccountSnapshotPositionsVersion,
			event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: at, Currency: "USD", NetLiquidation: 4000}},
		{event.CompletedBarEventType, event.AdapterIBKR, event.CompletedBarAdjustedVersion, nil},
		{"unknown\nkind", event.AdapterIBKR, 1, struct{}{}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			opts := inboxOptions(t, t.TempDir())
			ended := startRun(t, opts)
			writeKillSwitch(t, opts.operatorDir, "joint", boostSession(0).Add(-time.Hour), true)
			feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, opts.configPath), "test-build", 2)
			feed.sessions(0, 1)
			in := identityBar(t, feed, 1, tc.source, feed.sequence)
			in.ID = "socket\ninput"
			in.Type, in.SchemaVersion = tc.kind, tc.version
			switch tc.kind {
			case event.CompletedBarEventType:
				// Keep the bar's payload.
			case event.TargetsDecidedEventType:
				in.Payload = nil
				for _, entry := range recoverFile(t, opts.logPath).Entries {
					if entry.Envelope.Type == tc.kind {
						in.Payload = entry.Envelope.Payload
					}
				}
				if in.Payload == nil {
					t.Fatal("no decision to send back")
				}
			default:
				raw, err := json.Marshal(tc.payload)
				if err != nil {
					t.Fatal(err)
				}
				in.Payload = raw
			}
			in.PayloadHash = event.HashPayload(in.Payload)
			refuseForeign(t, opts, feed, ended, in)
			end, err := restart.ReadEndState(recoverFile(t, opts.logPath).Entries, feed.account, "run.log")
			if err != nil {
				t.Fatal(err)
			}
			if !end.KillSwitchEngaged || end.State != "" || end.Rebalance != nil {
				t.Fatalf("want the switch still engaged, normal and no rebalance, got %+v", end)
			}
		})
	}
}

// TestARunStoppedByAForeignEnvelopeResumes: the log a refusal leaves resumes
// as after a crash (ADR 0026, point 5; ADR 0027). The same foreign envelope is
// refused again, and once its sender is gone the configured adapter continues
// at the sequence it would have used: the refusal spends none.
func TestARunStoppedByAForeignEnvelopeResumes(t *testing.T) {
	dir := t.TempDir()
	opts, cfg, first := identityOptions(t, modeDryRun, dir)
	ended := startRun(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", first)
	feed.sessions(0, 1)
	foreign := identityBar(t, feed, 1, foreignSource, feed.sequence)
	refuseForeign(t, opts, feed, ended, foreign)

	// A resume that recorded nothing more is a copy of the run, not the latest
	// run (ADR 0027, section 6), so every restart resumes the first log.
	resume := func(name string) options {
		next := opts
		next.socketPath = filepath.Join(shortSocketDir(t), "engine.sock")
		next.logPath, next.outPath, next.resumePath = filepath.Join(dir, name+".log"), filepath.Join(dir, name+".journal"), opts.logPath
		return next
	}
	again := resume("run-2")
	ended = startRun(t, again)
	refuseForeign(t, again, newBoostFeed(t, again.socketPath, cfg, "test-build", foreign.Sequence), ended, foreign)

	last := resume("run-3")
	stop := startEngine(t, last)
	after := newBoostFeed(t, last.socketPath, cfg, "test-build", foreign.Sequence)
	after.sessions(1, 3)
	_ = after.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the resumed run: %v", err)
	}
	recovery := recoverFile(t, last.logPath)
	if !logHoldsInput(recovery, "session:0") || !logHoldsInput(recovery, "session:2") || logHoldsInput(recovery, foreign.ID) {
		t.Fatal("the resumed log must hold the sessions before and after the refusal, and not the refused envelope")
	}
}

// The socket already requires both fields. The identity check compares
// each claim independently, including the build (ADR 0016, docs/manual/engine.md).
func TestAdapterIdentityChecksEachSuppliedStamp(t *testing.T) {
	version := "boost/1.0.0+" + strings.Repeat("b", 160)
	identity := servingIdentity(composition{adapter: event.AdapterIBKR, configurationHash: flexHash, strategyVersion: version})
	for _, tc := range []struct{ name, hash, version, want string }{
		{"matching", flexHash, version, ""},
		{"missing hash", "", version, ""},
		{"missing version", flexHash, "", ""},
		{"neither", "", "", ""},
		{"foreign hash alone", "other", "", "configuration_hash"},
		{"foreign version alone", "", version + " ", "strategy_version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := event.Envelope{Type: event.AccountSnapshotEventType, Source: event.AdapterIBKR,
				ConfigurationHash: tc.hash, StrategyVersion: tc.version}
			err := identity.check(in)
			if tc.want == "" && err != nil {
				t.Fatal(err)
			}
			if tc.want != "" {
				requireText(t, err, tc.want)
			}
		})
	}
}

// A foreign stamp stops the run before queued work or a committed reply
// (ADRs 0016, 0025 and 0027, docs/manual/engine.md).
func TestForeignRunStampsStopBeforeRecording(t *testing.T) {
	for _, name := range []string{"configuration_hash", "strategy_version", "committed ID", "long stamps"} {
		t.Run(name, func(t *testing.T) {
			opts := inboxOptions(t, t.TempDir())
			ended := startRun(t, opts)
			feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, opts.configPath), opts.build, 2)
			in := identityBar(t, feed, 0, sourceMarketData, feed.sequence)
			if name == "committed ID" {
				if _, err := feed.client.Decide(t.Context(), in); err != nil {
					t.Fatal(err)
				}
			}
			pending := writeKillSwitch(t, opts.operatorDir, feed.account, boostSession(0).Add(-time.Hour), true)
			before := readFile(t, opts.logPath)
			records := len(recoverFile(t, opts.logPath).Entries)
			var want []string
			switch name {
			case "configuration_hash", "committed ID":
				in.ConfigurationHash = "foreign\nhash"
				want = []string{"configuration_hash", strconv.Quote(in.ConfigurationHash), feed.hash}
			case "strategy_version":
				in.StrategyVersion = feed.version + "-other"
				want = []string{"strategy_version", in.StrategyVersion, feed.version}
			case "long stamps":
				in.ConfigurationHash = strings.Repeat("x", transport.DefaultMaxFrameBytes-2048)
				in.StrategyVersion = "other"
				want = []string{"configuration_hash", "strategy_version", "other"}
			}
			_, err := feed.client.Decide(t.Context(), in)
			var reply *transport.ProtocolError
			if !errors.As(err, &reply) || reply.Code != transport.CodeDeciderFailed || reply.Sequence != 0 || !strings.Contains(reply.Message, want[0]) {
				t.Fatalf("want %s refusal without an applied sequence, got %v (durable log grew by %d bytes)", want[0], err, len(readFile(t, opts.logPath))-len(before))
			}
			requireText(t, err, append(want, in.ID, in.Type, in.Source, "not recorded", "run stops")...)
			if len(reply.Message) > 2048 || strings.ContainsAny(reply.Message, "\r\n") || strings.Contains(reply.Message, "SPY") {
				t.Fatal("refusal should be bounded, single-line and omit the payload")
			}
			requireText(t, awaitRunEnd(t, ended), reply.Message)
			if !bytes.Equal(before, readFile(t, opts.logPath)) {
				t.Fatal("refusal changed the durable log")
			}
			if _, entries, err := journal.Read(bytes.NewReader(readFile(t, opts.outPath))); err != nil || len(entries) != records {
				t.Fatalf("end journal has %d records, want %d: %v", len(entries), records, err)
			}
			if _, err := os.Stat(noteFor(opts.operatorDir, pending.FileName(), deliveredSuffix)); !os.IsNotExist(err) {
				t.Fatalf("operator record marked delivered: %v", err)
			}
		})
	}
}

func TestMissingStampKeepsEnvelopeValidationAndMatchingPairCommits(t *testing.T) {
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, opts.configPath), opts.build, 2)
	bar := identityBar(t, feed, 0, sourceMarketData, feed.sequence)
	before := readFile(t, opts.logPath)
	in := bar
	in.StrategyVersion = ""
	_, err := feed.client.Decide(t.Context(), in)
	var reply *transport.ProtocolError
	if !errors.As(err, &reply) || reply.Code != transport.CodeInvalidEnvelope || !bytes.Equal(before, readFile(t, opts.logPath)) {
		t.Fatalf("want existing envelope refusal with no write, got %v", err)
	}
	if _, err := feed.client.Decide(t.Context(), bar); err != nil {
		t.Fatal(err)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if !logHoldsInput(recoverFile(t, opts.logPath), bar.ID) {
		t.Fatal("matching bar was not committed")
	}
}

// A crash after an operator commit leaves the saved adapter sequence stale.
// No adapter group committed to adjust that sequence (ADR 0027, section 4).
func TestRunIdentityAfterQueueCommit(t *testing.T) {
	first := startDeliveryRun(t, deliveryOptions(t))
	on, _ := switchPair(t)
	if _, err := first.engine.Apply(t.Context(), on.Envelope(2, "test", flexHash)); err != nil {
		t.Fatal(err)
	}
	d := first.resume(t)
	d.guard.identity = servingIdentity(composition{adapter: event.AdapterIBKR, configurationHash: flexHash, strategyVersion: "test"})
	in := identityBar(t, &boostFeed{hash: flexHash, version: "test"}, 0, sourceMarketData, 2)
	before := readFile(t, d.opts.logPath)
	_, err := d.decide(t.Context(), in)
	requireText(t, err, "non-contiguous sequence")
	if err := d.guard.failure(); err != nil {
		t.Fatalf("matching stale request stopped the run: %v", err)
	}
	in.StrategyVersion = "other"
	_, err = d.decide(t.Context(), in)
	requireText(t, err, "strategy_version")
	requireText(t, d.guard.failure(), "strategy_version")
	if !bytes.Equal(before, readFile(t, d.opts.logPath)) {
		t.Fatal("retry changed the resumed log")
	}
}

// rawEngine sends unmodified JSON over one engine connection (ADR 0014).
type rawEngine struct {
	opts   options
	conn   net.Conn
	reader *bufio.Reader
}

func (s *rawEngine) close() {
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
}

func (s *rawEngine) send(t *testing.T, frame string) transport.Response {
	t.Helper()
	deadline := time.Now().Add(testWaitBound(t))
	for {
		dial := s.conn == nil
		if dial {
			c, err := net.DialTimeout("unix", s.opts.socketPath, time.Until(deadline))
			if err != nil {
				t.Fatal(err)
			}
			s.conn, s.reader = c, bufio.NewReader(c)
			t.Cleanup(s.close)
		}
		if err := s.conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		_, err := io.WriteString(s.conn, frame+"\n")
		var line []byte
		if err == nil {
			line, err = s.reader.ReadBytes('\n')
		}
		if err != nil {
			// On reconnect the previous handler may still hold the single
			// slot (ADR 0025, point 3). Never retry on an established connection.
			if !dial || len(line) != 0 || time.Now().After(deadline) {
				t.Fatal(err)
			}
			s.close()
			time.Sleep(10 * time.Millisecond)
			continue
		}
		var r transport.Response
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		if r.Error != nil && r.Error.Message == "duplicate top-level JSON key" {
			const want = `{"error":{"code":"invalid_frame","message":"duplicate top-level JSON key"}}`
			if string(bytes.TrimSpace(line)) != want {
				t.Fatalf("unexpected error fields: %s", line)
			}
		}
		return r
	}
}

func engineEvidence(t *testing.T, opts options) map[string]string {
	t.Helper()
	files := map[string]string{opts.logPath: string(readFile(t, opts.logPath))}
	if opts.operatorDir != "" {
		dir := operatorNotesDir(opts.operatorDir)
		notes, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, note := range notes {
			path := filepath.Join(dir, note.Name())
			files[path] = string(readFile(t, path))
		}
	}
	return files
}

// main prints the run error once to the service journal (ADR 0025, point 3).
// A repeated key leaves no trusted sender fields to include in that line.
// That the stop is immediate, not left to the grace timer, is asserted at
// the guard's AfterReply boundary
// (TestDuplicateKeyStopsAnIdleRunWithThePlainRefusal) and through a real
// refusal exchange (TestDuplicateKeyExchangeStopsServingBeforeTheGrace);
// here only the run's end is awaited.
func (s *rawEngine) rejectAndStop(t *testing.T, ended <-chan error, frame string) {
	t.Helper()
	before := engineEvidence(t, s.opts)
	records := len(recoverFile(t, s.opts.logPath).Entries)
	r := s.send(t, frame)
	if r.Envelope != nil || r.Error == nil || r.Error.Code != transport.CodeInvalidFrame || r.Error.Message != "duplicate top-level JSON key" {
		t.Fatalf("want duplicate refusal before decision, got decision=%t, error=%v", r.Envelope != nil, r.Error)
	}
	if err := awaitRunEnd(t, ended); err == nil || err.Error() != "duplicate top-level JSON key" {
		t.Fatalf("want only the duplicate key reason in the service journal, got %v", err)
	}
	if !maps.Equal(before, engineEvidence(t, s.opts)) {
		t.Fatal("ambiguous request changed log or operator notes")
	}
	if _, entries, err := journal.Read(bytes.NewReader(readFile(t, s.opts.outPath))); err != nil || len(entries) != records {
		t.Fatalf("end journal has %d records, want %d: %v", len(entries), records, err)
	}
}

func TestDuplicateKeyStopsTheRun(t *testing.T) {
	version, hash := testIdentity(t)
	bar := identityBar(t, &boostFeed{version: version, hash: hash}, 0, sourceMarketData, 2)
	clean := string(wireBytes(t, bar))
	for name, frame := range map[string]string{
		"ForeignFirst": `{"source":"foreign",` + clean[1:],
		"ForeignLast":  clean[:len(clean)-1] + `,"source":"foreign"}`,
		"Unknown":      `{"extra\nfield":1,"extra\nfield":1,` + clean[1:],
	} {
		t.Run(name, func(t *testing.T) {
			opts := boostOptions(t, t.TempDir())
			ended := startRun(t, opts)
			s := &rawEngine{opts: opts}
			s.rejectAndStop(t, ended, frame)
		})
	}
}

func TestMalformedFrameDoesNotStopTheRun(t *testing.T) {
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	s := &rawEngine{opts: opts}
	before := engineEvidence(t, opts)
	for _, frame := range []string{`{"source":`, `{"source":bad}`} {
		r := s.send(t, frame)
		if r.Error == nil || r.Error.Code != transport.CodeInvalidFrame || !maps.Equal(before, engineEvidence(t, opts)) {
			t.Fatalf("want unrecorded invalid frame, got %+v", r)
		}
	}
	version, hash := testIdentity(t)
	bar := identityBar(t, &boostFeed{version: version, hash: hash}, 0, sourceMarketData, 2)
	if r := s.send(t, string(wireBytes(t, bar))); r.Envelope == nil || r.Envelope.Sequence != bar.Sequence {
		t.Fatalf("clean bar: %+v", r)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func ambiguousBar(t *testing.T, in event.Envelope) string {
	t.Helper()
	return `{"configuration_hash":"foreign",` + string(wireBytes(t, in)[1:])
}

// Each refused retry stops its run. A resume that recorded nothing new
// is only a copy, so keep resuming the original (ADR 0027, sections 4 and 6).
func checkResumedRequests(t *testing.T, opts options, ended <-chan error, frames []string, check func(*rawEngine)) {
	t.Helper()
	original := opts.logPath
	if opts.resumePath != "" {
		original = opts.resumePath
	}
	dir := filepath.Dir(opts.logPath)
	for i, frame := range frames {
		if i > 0 {
			ended = startRun(t, opts)
		}
		s := &rawEngine{opts: opts}
		s.rejectAndStop(t, ended, frame)
		s.close()
		opts.resumePath, opts.approvalPath = original, ""
		name := "run-" + strconv.Itoa(i+2)
		opts.logPath, opts.outPath = filepath.Join(dir, name+".log"), filepath.Join(dir, name+".journal")
	}
	stop := startEngine(t, opts)
	s := &rawEngine{opts: opts}
	check(s)
	s.close()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestEngineRefusesAmbiguousRequestsBeforeDelivery(t *testing.T) {
	version, hash := testIdentity(t)
	bar := identityBar(t, &boostFeed{version: version, hash: hash}, 0, sourceMarketData, 2)
	clean := string(wireBytes(t, bar))
	for _, tc := range []struct{ name, key, alias string }{
		{"ExactHash", "configuration_hash", "configuration_hash"},
		{"ExactVersion", "strategy_version", "strategy_version"},
		{"FoldedHash", "configuration_hash", "Configuration_Hash"},
		{"FoldedVersion", "strategy_version", "STRATEGY_VERSION"},
		{"Unicode", "strategy_version", "ſtrategy_version"},
		{"Escaped", "configuration_hash", `\u0063onfiguration_hash`},
		{"Source", "source", "source"},
		{"Type", "type", "type"},
	} {
		t.Run(tc.name+"ForeignLast", func(t *testing.T) {
			refuse := func(frame string) {
				opts := boostOptions(t, t.TempDir())
				s := &rawEngine{opts: opts}
				s.rejectAndStop(t, startRun(t, opts), frame)
			}
			refuse(clean[:len(clean)-1] + `,"` + tc.alias + `":"foreign"}`)
			if tc.alias != tc.key {
				reversed := strings.Replace(clean, tc.key, tc.alias, 1)
				refuse(reversed[:len(reversed)-1] + `,"` + tc.key + `":"foreign"}`)
			}
		})
		if tc.key == "source" || tc.key == "type" {
			continue
		}
		t.Run("SingleForeign/"+tc.name, func(t *testing.T) {
			opts := boostOptions(t, t.TempDir())
			ended := startRun(t, opts)
			s := &rawEngine{opts: opts}
			bad := bar
			if tc.key == "configuration_hash" {
				bad.ConfigurationHash = "other"
			} else {
				bad.StrategyVersion = "other"
			}
			before := engineEvidence(t, opts)
			r := s.send(t, strings.Replace(string(wireBytes(t, bad)), tc.key, tc.alias, 1))
			if r.Error == nil || r.Error.Code != transport.CodeDeciderFailed || !strings.Contains(r.Error.Message, tc.key) {
				t.Fatalf("want identity refusal: %+v", r)
			}
			requireText(t, awaitRunEnd(t, ended), tc.key, "run stops")
			if !maps.Equal(before, engineEvidence(t, opts)) {
				t.Fatal("foreign stamp recorded")
			}
		})
	}

	t.Run("PendingDelivery", func(t *testing.T) {
		log, ledger := instanceDirs(t, "joint")
		opts := inboxOptions(t, filepath.Dir(log))
		opts.logPath, opts.cashLedger = log, ledger
		ended := startRun(t, opts)
		feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, opts.configPath), opts.build, 2)
		feed.sessions(0, 1)
		_ = feed.client.Close()
		next := identityBar(t, feed, 1, sourceMarketData, feed.sequence)
		pending := writeKillSwitch(t, opts.operatorDir, "joint", boostSession(1).Add(-time.Hour), true)
		writeFile(t, ledger, ledgerRecord("T1"))
		frame := ambiguousBar(t, next)
		checkResumedRequests(t, opts, ended, []string{frame, frame}, func(s *rawEngine) {
			for range 2 {
				r := s.send(t, string(wireBytes(t, next)))
				if r.Envelope == nil || r.Envelope.Sequence != next.Sequence+2 {
					t.Fatalf("want the clean input after both queues, got %+v", r)
				}
			}
			var delivered []string
			for _, e := range recoverFile(t, s.opts.logPath).Entries {
				if e.Kind == journal.KindInput && e.Envelope.Sequence >= next.Sequence {
					delivered = append(delivered, e.Envelope.ID)
				}
			}
			if want := []string{pending.ID, "ibkr-flex:T1", next.ID}; !slices.Equal(delivered, want) {
				t.Fatalf("committed inputs from sequence %d = %v, want %v", next.Sequence, delivered, want)
			}
			if _, err := os.Stat(noteFor(opts.operatorDir, pending.FileName(), deliveredSuffix)); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("AfterQueueCommit", func(t *testing.T) {
		log, ledger := instanceDirs(t, "joint")
		opts := inboxOptions(t, filepath.Dir(log))
		opts.resumePath, opts.cashLedger = log, ledger
		on, _ := switchPair(t)
		recordedLog(t, log, opts, func(c composition, _ time.Time) event.Envelope {
			return on.Envelope(2, c.strategyVersion, c.configurationHash)
		})
		ended := startRun(t, opts)
		writeFile(t, ledger, ledgerRecord("T1"))
		writeKillSwitch(t, opts.operatorDir, "joint", boostSession(0).Add(-time.Hour), false)
		checkResumedRequests(t, opts, ended, []string{ambiguousBar(t, bar)}, func(s *rawEngine) {
			before := engineEvidence(t, s.opts)
			r := s.send(t, clean)
			if r.Error == nil || r.Error.Code != transport.CodeDeciderFailed || r.Error.Sequence != 0 ||
				!strings.Contains(r.Error.Message, "non-contiguous sequence") || !maps.Equal(before, engineEvidence(t, s.opts)) {
				t.Fatalf("want stale sequence refusal without delivery, got %+v", r)
			}
		})
	})

	t.Run("CommittedSuccess", func(t *testing.T) {
		opts, cfg := paperBoostOptions(t, t.TempDir())
		ended := startRun(t, opts)
		feed := newBoostFeed(t, opts.socketPath, cfg, opts.build, paperFirstInput)
		session := feedUntilReleased(t, feed)
		_ = feed.client.Close()
		changed, stale := feed.last, feed.last
		changed.CorrelationID += "changed"
		stale.Sequence++
		frame := ambiguousBar(t, feed.last)
		frames := []string{frame, frame, ambiguousBar(t, changed), ambiguousBar(t, stale)}
		checkResumedRequests(t, opts, ended, frames, func(s *rawEngine) {
			before := engineEvidence(t, s.opts)
			for name, other := range map[string]event.Envelope{"ChangedContent": changed, "IneligibleSequence": stale} {
				t.Run(name, func(t *testing.T) {
					r := s.send(t, string(wireBytes(t, other)))
					if r.Error == nil || r.Error.Code != transport.CodeDeciderFailed || !strings.Contains(r.Error.Message, "committed with different content") {
						t.Fatalf("want conflict, got %+v", r)
					}
				})
			}
			r := s.send(t, string(wireBytes(t, feed.last)))
			if r.Envelope == nil || !bytes.Equal(wireBytes(t, *r.Envelope), wireBytes(t, feed.lastReply)) {
				t.Fatal("released order bundle changed")
			}
			log := recoverFile(t, s.opts.logPath)
			if !maps.Equal(before, engineEvidence(t, s.opts)) ||
				countRecords(log, journal.KindInput, event.SessionClosedEventType) != session+1 ||
				countRecords(log, journal.KindDecision, event.OrderReleasedEventType) != len(feed.released) {
				t.Fatal("retry changed committed inputs or released orders")
			}
		})
	})

	for _, name := range []string{"CommittedRefusal", "DisplacedRefusal"} {
		t.Run(name, func(t *testing.T) {
			opts := inboxOptions(t, t.TempDir())
			ended := startRun(t, opts)
			writeKillSwitch(t, opts.operatorDir, "joint", boostSession(0).Add(-time.Hour), true)
			in := bar
			in.ID, in.Type, in.SchemaVersion, in.Source = "other-account", event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, event.AdapterIBKR
			payload, err := json.Marshal(event.AccountPositionsSnapshotPayload{AccountID: "ira", AsOf: in.EventTime, Currency: "USD", NetLiquidation: 4000})
			if err != nil {
				t.Fatal(err)
			}
			in.Payload, in.PayloadHash = payload, event.HashPayload(payload)
			first := &rawEngine{opts: opts}
			r := first.send(t, string(wireBytes(t, in)))
			first.close()
			if r.Error == nil || r.Error.Code != transport.CodeDeciderFailed || r.Error.Sequence != 3 {
				t.Fatalf("expected committed refusal at 3: %+v", r)
			}
			want := *r.Error
			bare, _, ok := strings.Cut(want.Message, " (operator inputs were recorded first")
			if !ok || bare == "" {
				t.Fatalf("missing displacement: %v", r.Error)
			}
			if name == "CommittedRefusal" {
				in.Sequence, want.Sequence, want.Message = 3, 0, bare
			}
			frame := ambiguousBar(t, in)
			checkResumedRequests(t, opts, ended, []string{frame, frame}, func(s *rawEngine) {
				before := engineEvidence(t, s.opts)
				got := s.send(t, string(wireBytes(t, in)))
				if got.Error == nil || *got.Error != want || !maps.Equal(before, engineEvidence(t, s.opts)) {
					t.Fatalf("clean refusal = %v, want %v and unchanged evidence", got.Error, &want)
				}
			})
		})
	}
}

func TestTheSocketStopsOnADividendWithoutRecordingIt(t *testing.T) {
	d := startDeliveryRun(t, deliveryOptions(t))
	d.guard.identity = servingIdentity(composition{adapter: event.AdapterIBKR, configurationHash: flexHash, strategyVersion: "test"})
	at := boostSession(1)
	id, p := event.DividendInputFromFlex(event.FlexDividendRecord{ID: "ibkr-flex:T-1001", Row: event.FlexDividendRow{Kind: "dividend", Posting: "dividend", Symbol: "AAA", EffectiveAt: at, CashAmount: 123.45, Currency: "USD", TransactionID: "T-1001"}})
	in := d.guard.ledger.envelope(id, event.DividendEventType, event.DividendSchemaVersion, at, p)
	in.Sequence = 2
	before := readFile(t, d.opts.logPath)
	_, err := d.decide(t.Context(), in)
	requireText(t, err, "not allowed")
	requireText(t, d.guard.failure(), "not allowed")
	if next, ok := d.engine.Next(); !ok || next != 2 || !slices.Equal(inputIDs(d.recorder), []string{"configuration"}) || !bytes.Equal(before, readFile(t, d.opts.logPath)) {
		t.Fatalf("next %d (%t), inputs %v", next, ok, inputIDs(d.recorder))
	}
}
