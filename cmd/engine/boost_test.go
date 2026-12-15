package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// boostConfigPath is a Boost configuration for a dry-run joint account
// (plan.md section 2: SPY, 98% invested, BOOST_SIZE 1.5, RSI(2) below 10,
// SMA 200, exit SMA 5). MaxOrderFraction is 1.5, as shipped, so the first
// decision from cash buys 98% of net liquidation in one order.
const boostConfigPath = "testdata/boost-dry-run.json"

// boostAsOf is the close of the first synthetic session, so every session
// is decided.
const boostAsOf = "2024-01-02T21:00:00Z"

func boostConfiguration(t *testing.T, path string) event.TargetWeightConfigurationPayload {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	cfg.DefaultCashBuffer()
	return cfg
}

// boostOptions is a dry-run Boost invocation writing into dir.
func boostOptions(t *testing.T, dir string) options {
	t.Helper()
	return options{
		mode: modeDryRun, socketPath: filepath.Join(shortSocketDir(t), "engine.sock"), configPath: boostConfigPath,
		asOf: boostAsOf, outPath: filepath.Join(dir, "run.journal"), logPath: filepath.Join(dir, "run.log"), build: "test-build",
	}
}

// boostFeed plays the adapter for a dry-run Boost engine: per session, the
// SPY bar, the account snapshot, the mark and the session close, continuing
// the engine's one input sequence. The account is simulated: an order the
// engine releases to send fills a minute before the next session's close,
// and the venue's report of it is sent; a dry-run releases none to send, so
// nothing fills and the account never changes (ADR 0026, point 3, "Mode").
type boostFeed struct {
	t        *testing.T
	client   *transport.Client
	version  string
	hash     string
	account  string
	sequence uint64
	cash     float64
	held     int64
	pending  []event.OrderReleasedPayload
	released []event.OrderReleasedPayload
	// beforeClose, when set, runs before session i's close is sent.
	beforeClose func(i int)
	// last and lastReply are the latest input sent and the reply it got, so
	// a test can ask for that input's committed reply again.
	last      event.Envelope
	lastReply event.Envelope
}

func newBoostFeed(t *testing.T, socketPath string, cfg event.TargetWeightConfigurationPayload, build string, next uint64) *boostFeed {
	t.Helper()
	client, err := transport.Dial(socketPath)
	if err != nil {
		t.Fatalf("dial the engine: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return &boostFeed{
		t: t, client: client, account: cfg.AccountID, sequence: next, cash: 4000,
		version: event.ComposeStrategyVersion(cfg.StrategyID, targetweight.RulesVersion, build),
		hash:    event.TargetWeightConfigurationHash(cfg),
	}
}

// boostClose is an invented series: each 20-session cycle rises 0.4% a
// session for 17 sessions, falls 2% twice, and recovers 3%.
func boostClose(i int) float64 {
	price := 400.0
	for j := 0; j < i; j++ {
		factor := 1.004
		switch j % 20 {
		case 17, 18:
			factor = 0.98
		case 19:
			factor = 1.03
		}
		price *= factor
	}
	return price
}

// boostSession returns the close of the i-th weekday session from
// 2024-01-02, 21:00 UTC.
func boostSession(i int) time.Time {
	day := time.Date(2024, time.January, 2, 21, 0, 0, 0, time.UTC)
	for n := 0; ; day = day.AddDate(0, 0, 1) {
		if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			continue
		}
		if n == i {
			return day
		}
		n++
	}
}

func (f *boostFeed) send(eventType string, version uint32, id string, at time.Time, payload any) {
	f.t.Helper()
	if err := f.trySend(eventType, version, id, at, payload); err != nil {
		f.t.Fatalf("decide %s: %v", id, err)
	}
}

// trySend sends one input as send does, returning the engine's refusal
// rather than failing the test, and leaves the sequence where it was when
// the input is refused.
func (f *boostFeed) trySend(eventType string, version uint32, id string, at time.Time, payload any) error {
	f.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		f.t.Fatalf("encode %s: %v", id, err)
	}
	in := event.Envelope{
		ID: id, Type: eventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: version,
		EventTime: at, RecordedAt: at, Sequence: f.sequence, Source: event.AdapterIBKR,
		StrategyVersion: f.version, ConfigurationHash: f.hash, PayloadHash: event.HashPayload(raw), Payload: raw,
	}
	reply, err := f.client.Decide(context.Background(), in)
	if err != nil {
		return err
	}
	// The decisions carry the last sequence this exchange recorded, after
	// any operator input the engine recorded first; the next input
	// continues it (the wire contract, engine.go).
	f.sequence = reply.Sequence + 1
	f.last, f.lastReply = in, reply
	var bundle decisionsPayload
	if err := json.Unmarshal(reply.Payload, &bundle); err != nil {
		f.t.Fatalf("decode the decisions for %s: %v", id, err)
	}
	for _, d := range bundle.Decisions {
		if d.Type != event.OrderReleasedEventType {
			continue
		}
		var p event.OrderReleasedPayload
		if err := json.Unmarshal(d.Payload, &p); err != nil {
			f.t.Fatalf("decode %s: %v", d.ID, err)
		}
		// No venue receives an order released with send false, so none
		// fills it (ADR 0026, point 3, "Mode").
		if p.Send {
			f.pending = append(f.pending, p)
		}
		f.released = append(f.released, p)
	}
	return nil
}

// sessions feeds sessions [from, to).
func (f *boostFeed) sessions(from, to int) {
	f.t.Helper()
	for i := from; i < to; i++ {
		at, price := boostSession(i), boostClose(i)
		for _, o := range f.pending {
			q := o.Quantity
			if o.Side == event.OrderSideSell {
				q = -q
			}
			f.held += q
			f.cash -= float64(float64(q) * price)
			// The venue reports the execution, inside the session: the
			// close snapshot holding shares no reported fill explains is a
			// difference (ADR 0019, amended 2026-10-21).
			filledAt := at.Add(-time.Minute)
			f.send(event.FillEventType, event.FillTargetWeightVersion, "fill:"+o.ClientOrderID, filledAt, event.TargetWeightFillPayload{
				AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "fill:" + o.ClientOrderID, InstrumentID: o.InstrumentID,
				Side: o.Side, Quantity: o.Quantity, Price: price, FilledAt: filledAt,
			})
		}
		f.pending = nil
		view := func(label string) event.PriceView {
			return event.PriceView{View: label, Open: price, High: price, Low: price, Close: price, Volume: 1e6}
		}
		snapshot := event.AccountPositionsSnapshotPayload{AccountID: f.account, AsOf: at, Currency: "USD", NetLiquidation: f.cash + float64(float64(f.held)*price)}
		if f.held != 0 {
			snapshot.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: f.held}}
		}
		f.send(event.CompletedBarEventType, event.CompletedBarAdjustedVersion, fmt.Sprintf("bar:%d", i), at,
			event.CompletedBarAdjustedPayload{
				CompletedBarPayload: event.CompletedBarPayload{InstrumentID: "SPY", PeriodEnd: at, SplitAdjusted: view(event.ViewSplitAdjusted), Raw: view(event.ViewRaw)},
				Adjusted:            view(event.ViewAdjusted), AdjustedBase: "2024-01-02",
			})
		f.send(event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, fmt.Sprintf("snapshot:%d", i), at, snapshot)
		f.send(event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, fmt.Sprintf("mark:%d", i), at,
			event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: price, Source: event.AdapterIBKR})
		if f.beforeClose != nil {
			f.beforeClose(i)
		}
		f.send(event.SessionClosedEventType, event.SessionClosedSchemaVersion, fmt.Sprintf("session:%d", i), at,
			event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
	}
}

// TestADryRunEngineRunsBoostAndSendsNothing: the one engine, given a Boost
// configuration, decides Boost through the risk gate into the durable log,
// and every released order is recorded with send false (ADR 0026, point 3,
// "Mode"). The log opens with the configuration, which carries the mode.
func TestADryRunEngineRunsBoostAndSendsNothing(t *testing.T) {
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 30)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}

	recovery := recoverFile(t, opts.logPath)
	first := recovery.Entries[0].Envelope
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(first.Payload, &cfg); err != nil || first.Type != event.TargetWeightConfigurationEventType || cfg.Mode != "dry-run" {
		t.Fatalf("the durable log opens with %s mode %q (%v), want the target-weight configuration in dry-run", first.Type, cfg.Mode, err)
	}
	var released []event.OrderReleasedPayload
	for _, e := range recovery.Entries {
		if e.Kind != journal.KindDecision || e.Envelope.Type != event.OrderReleasedEventType {
			continue
		}
		var p event.OrderReleasedPayload
		if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
			t.Fatalf("decode %s: %v", e.Envelope.ID, err)
		}
		if p.Send || p.Mode != "dry-run" {
			t.Errorf("%s is recorded with send %v in mode %q, want send false in dry-run", e.Envelope.ID, p.Send, p.Mode)
		}
		released = append(released, p)
	}
	// 98% of $4,000 at $400 is 9.8 shares; whole shares round toward zero.
	if len(released) == 0 || released[0].Side != event.OrderSideBuy || released[0].Quantity != 9 {
		t.Fatalf("released %+v, want the first to buy 9 SPY", released)
	}
	if len(released) != len(feed.released) {
		t.Errorf("the log holds %d released orders, the adapter received %d", len(released), len(feed.released))
	}
}

// TestTheDeclaredModeMustBeTheConfiguredMode: the mode is hashed with the
// configuration (ADR 0026, point 6), so -mode must name it; a Turtle
// configuration declares none and runs only as a backtest.
func TestTheDeclaredModeMustBeTheConfiguredMode(t *testing.T) {
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		mode, config, want string
	}{
		"a dry-run configuration started as paper": {modePaper, boostConfigPath, `does not match the configuration's mode "dry-run"`},
		"a dry-run configuration started as live":  {modeLive, boostConfigPath, `does not match the configuration's mode "dry-run"`},
		"a dry-run configuration as a backtest":    {modeBacktest, boostConfigPath, `does not match the configuration's mode "dry-run"`},
		// Covers the retired Turtle reducer (ADR 0002): it runs only as a backtest.
		"a Turtle configuration in dry-run": {modeDryRun, testConfigPath, "runs only in -mode backtest"},
	} {
		opts := boostOptions(t, filepath.Join(dir, name))
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		opts.mode, opts.configPath = tc.mode, tc.config
		// Bounded, so a run that wrongly starts serving fails the test
		// rather than hanging it.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := run(ctx, opts, io.Discard)
		cancel()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: run() = %v, want a refusal saying %q", name, err, tc.want)
		}
		if _, statErr := os.Stat(opts.logPath); !os.IsNotExist(statErr) {
			t.Errorf("%s: the refused run left a durable log behind", name)
		}
	}
}

// writeBoostConfiguration writes the dry-run fixture with mode and account
// changed, and returns its path.
func writeBoostConfiguration(t *testing.T, dir, mode, account string) string {
	t.Helper()
	cfg := boostConfiguration(t, boostConfigPath)
	cfg.Mode, cfg.AccountID = mode, account
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, mode+"-"+account+".json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestTheAccountMustMatchTheMode: an IBKR paper account's ID begins "DU"
// and a live account's does not, so a paper configuration naming a live
// account, or a live one naming a paper account, is refused before
// anything is created.
func TestTheAccountMustMatchTheMode(t *testing.T) {
	for _, tc := range []struct{ mode, account, want string }{
		{modePaper, "U1234567", `paper account ID begins "DU"`},
		{modeLive, "DU1234567", `"DU" is a paper account`},
	} {
		dir := t.TempDir()
		opts := boostOptions(t, dir)
		opts.mode, opts.configPath = tc.mode, writeBoostConfiguration(t, dir, tc.mode, tc.account)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := run(ctx, opts, io.Discard)
		cancel()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("-mode %s with account %s: run() = %v, want a refusal saying %q", tc.mode, tc.account, err, tc.want)
		}
		if _, statErr := os.Stat(opts.logPath); !os.IsNotExist(statErr) {
			t.Errorf("-mode %s with account %s: the refused run left a durable log behind", tc.mode, tc.account)
		}
	}

	// A paper configuration naming a paper account starts.
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	opts.mode, opts.configPath = modePaper, writeBoostConfiguration(t, dir, modePaper, "DU1234567")
	opts.approvalPath = writeFirstRunApproval(t, "DU1234567")
	if err := startEngine(t, opts)(); err != nil {
		t.Fatalf("a paper account in -mode paper: %v", err)
	}
}

// TestSendingIsEnabledOnlyInPaperUntilTheLimitedLiveGate: a live
// configuration naming a live account is valid, but an engine in -mode live
// would release orders marked to be sent to it, so it refuses to start
// until the limited-live gate (AGENTS.md rule 5; plan.md section 9, Phase
// 5). Only -mode paper, bound to a paper account, releases orders to send.
func TestSendingIsEnabledOnlyInPaperUntilTheLimitedLiveGate(t *testing.T) {
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	opts.mode, opts.configPath = modeLive, writeBoostConfiguration(t, dir, modeLive, "U1234567")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := run(ctx, opts, io.Discard)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "limited-live gate") {
		t.Fatalf("-mode live with a live account: run() = %v, want a refusal naming the limited-live gate", err)
	}
	if _, statErr := os.Stat(opts.logPath); !os.IsNotExist(statErr) {
		t.Error("the refused live run left a durable log behind")
	}
}

// ADR 0026, owner decision 2026-10-31: default only at configuration load;
// recorded omissions retain their historical meaning during replay.
func TestCashBufferConfigurationLoad(t *testing.T) {
	// The omitted field's hash, computed here so no subtest depends on another.
	base := boostConfiguration(t, momentumConfigPath)
	base.Execution.CashBufferFraction = nil
	baseRaw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	baseComposed, err := composeTargetWeight("synthetic", baseRaw, "test", time.Date(2025, 1, 2, 21, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	defaultHash := baseComposed.configurationHash
	for _, tc := range []struct {
		name, field string
		want        float64
		invalid     bool
	}{
		{"default", "", 0.01, false}, {"zero", `,"cash_buffer_fraction":0`, 0, false},
		{"one_percent", `,"cash_buffer_fraction":0.01`, 0.01, false},
		{"maximum", `,"cash_buffer_fraction":0.05`, 0.05, false},
		{"negative", `,"cash_buffer_fraction":-0.0001`, 0, true},
		{"too_large", `,"cash_buffer_fraction":0.050001`, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := boostConfiguration(t, momentumConfigPath)
			cfg.Execution.CashBufferFraction = nil
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if tc.field != "" {
				raw = []byte(strings.Replace(string(raw), `"execution":{`, `"execution":{`+strings.TrimPrefix(tc.field, ",")+",", 1))
			}
			c, err := composeTargetWeight("synthetic", raw, "test", time.Date(2025, 1, 2, 21, 0, 0, 0, time.UTC))
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "cash_buffer_fraction must be finite and in [0, 0.05]") {
					t.Fatalf("want clear bounds refusal, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "one_percent" && c.configurationHash != defaultHash {
				t.Fatal("omitted and explicit default hash differently")
			}
			// Read only the new field: execution also carries strings.
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(c.configEnvelope.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			var execution map[string]json.RawMessage
			if err := json.Unmarshal(payload["execution"], &execution); err != nil {
				t.Fatal(err)
			}
			if string(execution["cash_buffer_fraction"]) != fmt.Sprint(tc.want) {
				t.Fatalf("recorded cash_buffer_fraction = %s; want %v", execution["cash_buffer_fraction"], tc.want)
			}
		})
	}
}

func TestCashBufferBoostUnchanged(t *testing.T) {
	cfg := boostConfiguration(t, boostConfigPath)
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c, err := composeTargetWeight("synthetic", raw, "test", time.Date(2025, 1, 2, 21, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(c.configEnvelope.Payload), "cash_buffer") || c.configurationHash != event.TargetWeightConfigurationHash(cfg) {
		t.Fatal("IRA default changed Boost configuration or hash")
	}
}
