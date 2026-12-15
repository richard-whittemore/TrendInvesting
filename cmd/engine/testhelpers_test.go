package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// testConfigPath is the retired Turtle reducer fixture (ADR 0002), also
// used for comparisons with cmd/backtest. Its distinct strategy ID keeps
// the two commands' journals distinguishable.
const testConfigPath = "testdata/configuration.json"

// testConfiguration reads and validates testConfigPath, failing the test
// immediately if the fixture itself is broken.
func testConfiguration(t *testing.T) event.ConfigurationPayload {
	t.Helper()
	cfg, err := readConfiguration(testConfigPath)
	if err != nil {
		t.Fatalf("read the fixture configuration: %v", err)
	}
	return cfg
}

// flatBar returns a completed bar for instrument on
// 2026-01-02+dayOffset days, priced identically flat in both required views
// (split-adjusted and raw). The retired Turtle fixture uses these bars
// so that no bar's high ever exceeds another's (ADR 0002):
// internal/strategy.Reducer's breakout rule is a strict ">" over the
// preceding EntryChannelLength highs, and a series that never changes can
// never satisfy it. That keeps every test in this package independent of
// internal/fills entirely (never composed here — see decider.go's decision
// 1 comment) and of whether an account.snapshot was ever supplied
// (cashAtPreviousClose is read only when a Signal is sized, and a flat
// series never raises one). Boost adds its adjusted view in boostBarEnvelope.
func flatBar(instrument string, dayOffset int) event.CompletedBarPayload {
	periodEnd := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).AddDate(0, 0, dayOffset)
	view := event.PriceView{
		View: event.ViewSplitAdjusted, Open: 100, High: 100, Low: 100, Close: 100, Volume: 1_000_000,
	}
	raw := view
	raw.View = event.ViewRaw
	return event.CompletedBarPayload{InstrumentID: instrument, PeriodEnd: periodEnd, SplitAdjusted: view, Raw: raw}
}

// barEnvelope wraps bar as a completed-bar input envelope, in the shape a
// LEAN adapter (or, here, a test client) sends over the wire: EventTime and
// RecordedAt both equal the bar's own PeriodEnd, mirroring cmd/backtest's own
// fixture convention (backtest.go's inputEnvelope) so that a comparison
// against a journal cmd/backtest produced from the identical bar (see
// compare_test.go) is not confounded by two different RecordedAt policies —
// internal/strategy.Reducer stamps every decision's own RecordedAt from the
// input's (reducer.go's stamp), so this choice is what lets that field match
// too.
func barEnvelope(t *testing.T, bar event.CompletedBarPayload, sequence uint64, strategyVersion, configurationHash string) event.Envelope {
	t.Helper()
	encoded, err := json.Marshal(bar)
	if err != nil {
		t.Fatalf("encode bar payload: %v", err)
	}
	return event.Envelope{
		ID:                "bar:" + bar.InstrumentID + ":" + bar.PeriodEnd.UTC().Format(time.RFC3339Nano),
		Type:              event.CompletedBarEventType,
		SchemaVersion:     event.CompletedBarSchemaVersion,
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		EventTime:         bar.PeriodEnd,
		RecordedAt:        bar.PeriodEnd,
		Sequence:          sequence,
		Source:            event.AdapterIBKR,
		StrategyVersion:   strategyVersion,
		ConfigurationHash: configurationHash,
		PayloadHash:       event.HashPayload(encoded),
		Payload:           encoded,
	}
}

// sessionClosedEnvelope ends bar's Session (ADR 0021) in the shape the LEAN
// adapter sends after each slice's bars: EventTime and RecordedAt are the
// Session's period end, as cmd/backtest's own driver stamps its close, and
// the payload names the one instrument this package's tests drive per
// Session.
func sessionClosedEnvelope(t *testing.T, bar event.CompletedBarPayload, sequence uint64, strategyVersion, configurationHash string) event.Envelope {
	t.Helper()
	encoded, err := json.Marshal(event.SessionClosedPayload{PeriodEnd: bar.PeriodEnd, InstrumentIDs: []string{bar.InstrumentID}})
	if err != nil {
		t.Fatalf("encode session closed payload: %v", err)
	}
	return event.Envelope{
		ID:                "session-closed:" + bar.PeriodEnd.UTC().Format(time.RFC3339Nano),
		Type:              event.SessionClosedEventType,
		SchemaVersion:     event.SessionClosedSchemaVersion,
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		EventTime:         bar.PeriodEnd,
		RecordedAt:        bar.PeriodEnd,
		Sequence:          sequence,
		Source:            event.AdapterIBKR,
		StrategyVersion:   strategyVersion,
		ConfigurationHash: configurationHash,
		PayloadHash:       event.HashPayload(encoded),
		Payload:           encoded,
	}
}

// shortSocketDir returns a fresh, private directory suitable for a
// Unix-domain socket: short enough that a socket inside it never
// approaches transport.MaxSocketPathBytes (t.TempDir()'s own path is
// already close to that limit once a subtest's own name is appended to it,
// per-macOS's /var/folders/... TMPDIR — ADR 0014's own consequence 2), and
// created with mode 0700 directly (os.MkdirTemp's own default), which is
// what transport.Listen requires of a socket's parent directory (ADR 0014's
// access amendment) — unlike t.TempDir(), whose directories are 0755.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	// The triage gate names its run's own socket folder (docs/development.md, "Ending processes").
	root, ok := os.LookupEnv("TI_TEST_SOCKET_DIR")
	if !ok || root == "" { // set but empty is unset
		root = "/tmp"
	}
	dir, err := os.MkdirTemp(root, "eng-")
	if err != nil {
		t.Fatalf("create a short-path socket directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// startEngine starts run in a background goroutine with opts, waits for it
// to report readiness (failing the test if it exits or times out first),
// and registers a t.Cleanup that stops it: cancels its context and waits
// for run to actually return.
//
// Callers build opts — and so create the temp directories and socket path
// it names, via t.TempDir()/shortSocketDir(t) — BEFORE calling startEngine,
// so that those directories' own removal cleanups are registered first.
// t.Cleanup runs registered functions in LIFO order, so startEngine's own
// cleanup, registered after and so running first, always stops run and lets
// it finish whatever it was doing — most pointedly, writeJournal — before
// the directories it was reading or writing are removed out from under it.
//
// Without this, a test that fails an assertion partway through (t.Fatalf,
// which unwinds straight to registered cleanup) left run's own goroutine —
// and the socket file and journal directory it was still using — racing
// the temp-directory cleanup that would otherwise run first: an unrelated
// cleanup error masking the real failure, and a leaked goroutine besides.
//
// The returned stop function cancels run and waits for it to return,
// reporting run's own error; call it explicitly whenever a test wants to
// observe that error, which is most of them. It is idempotent — safe to
// call from the test body and then again from the registered t.Cleanup, in
// either order — and returns the same result every time.
func startEngine(t *testing.T, opts options) (stop func() error) {
	t.Helper()
	return startEngineInvocation(t, func(ctx context.Context, out io.Writer) error {
		return run(ctx, opts, out)
	})
}

// startEngineInvocation exercises startup and shutdown through either the
// parsed command or run, using ADR 0014's readiness signal before connecting.
func startEngineInvocation(t *testing.T, invoke func(context.Context, io.Writer) error) (stop func() error) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	out := newReadySignal()
	runErr := make(chan error, 1)
	go func() {
		runErr <- invoke(ctx, out)
	}()

	var once sync.Once
	var stopErr error
	stopFn := func() error {
		once.Do(func() {
			cancel()
			select {
			case stopErr = <-runErr:
			case <-time.After(testWaitBound(t)):
				stopErr = errors.New("timed out waiting for run to stop after being asked to")
			}
		})
		return stopErr
	}
	t.Cleanup(func() { _ = stopFn() })

	bound := testWaitBound(t)
	switch outcome, err := awaitStart(out.ready, runErr, time.After(bound)); outcome {
	case startReady:
	case startExited:
		// run already returned: hand stopFn that result directly rather
		// than letting it try to read runErr a second time (nothing more
		// will ever arrive on it), then fail as usual.
		once.Do(func() { stopErr = err })
		cancel()
		t.Fatalf("run returned before it ever reported readiness: %v", err)
	case startTimedOut:
		t.Fatalf("timed out after %v waiting for the engine to report it is listening", bound)
	}

	return stopFn
}

// assertJournalReplays reconstructs the target-weight handler from recorded
// identity, configuration and start time, and reproduces every decision
// (ADRs 0016, 0017 and 0026). Structural journal checks alone cannot catch
// the configuration and first adapter input both claiming sequence 1;
// replay must also accept the complete input stream contiguously.
func assertJournalReplays(t *testing.T, header journal.Header, inputs, decisions []event.Envelope) {
	t.Helper()

	var reducer replay.Handler
	for _, input := range inputs {
		if input.Type != event.TargetWeightConfigurationEventType {
			continue
		}
		var cfg event.TargetWeightConfigurationPayload
		if err := json.Unmarshal(input.Payload, &cfg); err != nil {
			t.Fatalf("decode the journal's configuration: %v", err)
		}
		var err error
		reducer, err = targetweight.New(header.StrategyVersion, cfg, targetweight.Options{DecideFrom: input.EventTime})
		if err != nil {
			t.Fatalf("construct the journal's handler: %v", err)
		}
		break
	}
	if reducer == nil {
		t.Fatal("the journal records no target-weight configuration event; a handler cannot be built to replay it")
	}

	engine, err := replay.New(reducer)
	if err != nil {
		t.Fatalf("replay.New: %v", err)
	}
	emitted, err := engine.Run(context.Background(), inputs)
	if err != nil {
		t.Fatalf("replay the journal's own inputs: %v", err)
	}
	if divergence := replay.Equivalent(decisions, emitted); divergence != nil {
		t.Fatalf("the journal does not replay: recorded decision %d diverges from what a fresh reducer produces from the journal's own inputs: %+v", divergence.Index, divergence)
	}
}

// writeBarsFixture marshals bars as the JSON array cmd/backtest's own -bars
// flag reads (backtest.go's readBars), so compare_test.go can hand the exact
// same bytes to both cmd/backtest and this command's test client.
func writeBarsFixture(t *testing.T, dir string, bars []event.CompletedBarPayload) string {
	t.Helper()
	encoded, err := json.Marshal(bars)
	if err != nil {
		t.Fatalf("encode bars fixture: %v", err)
	}
	path := filepath.Join(dir, "bars.json")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write bars fixture: %v", err)
	}
	return path
}

// mustTestAsOf returns the generic tests' declared start (ADR 0012).
func mustTestAsOf(t *testing.T) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, testAsOf)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// boostBarEnvelope adds Boost's dividend-adjusted view to a flat SPY bar
// (ADR 0026, point 1). Dates and raw prices stay identical across views.
func boostBarEnvelope(t *testing.T, day int, sequence uint64, version, hash string) event.Envelope {
	t.Helper()
	bar := flatBar("SPY", day)
	in := barEnvelope(t, bar, sequence, version, hash)
	adjusted := bar.SplitAdjusted
	adjusted.View = event.ViewAdjusted
	raw, err := json.Marshal(event.CompletedBarAdjustedPayload{CompletedBarPayload: bar, Adjusted: adjusted, AdjustedBase: "2024-01-02"})
	if err != nil {
		t.Fatal(err)
	}
	in.SchemaVersion = event.CompletedBarAdjustedVersion
	in.Payload, in.PayloadHash = raw, event.HashPayload(raw)
	return in
}

// assertWithheldBoostTarget checks the explicit no-snapshot decision and
// its session timestamp (ADR 0026, point 3; ADR 0019 fail-closed rule).
func assertWithheldBoostTarget(t *testing.T, in event.Envelope, at time.Time) {
	t.Helper()
	if in.Type != event.TargetsDecidedEventType {
		t.Fatalf("decision type = %q, want %q", in.Type, event.TargetsDecidedEventType)
	}
	var p event.TargetsDecidedPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if !in.EventTime.Equal(at) || p.Outcome != event.TargetsOutcomeWithheld || p.WithheldReason != event.WithheldStaleAccountSnapshot {
		t.Fatalf("decision = %+v at %s, want withheld for missing snapshot at %s", p, in.EventTime, at)
	}
}

// Bounds for waitBound: the most it ever waits, and the least.
const (
	maxWaitBound = 2 * time.Minute
	minWaitBound = time.Second
)

// waitBound returns how long a test helper may wait for something a correct
// run is certain to do: the time left before the test's deadline, less a
// tenth of it so the helper's own failure is reported before the test binary
// is killed, and never more than maxWaitBound. A test with no deadline waits
// maxWaitBound.
//
// A short fixed bound once failed correct runs that were merely slow under
// CPU contention (go test -race with several suites at once); the bound
// exists only to turn a genuine hang into a prompt failure, so it is
// generous but capped: the deadline is the whole test binary's, and waiting
// out most of it would starve every later test. Below minWaitBound the
// bound deliberately overruns the deadline, and the binary's own timeout
// then reports the hang.
func waitBound(deadline time.Time, hasDeadline bool, now time.Time) time.Duration {
	if !hasDeadline {
		return maxWaitBound
	}
	remaining := deadline.Sub(now)
	bound := min(remaining-remaining/10, maxWaitBound)
	return max(bound, minWaitBound)
}

// testWaitBound is waitBound for t's own deadline, measured from now.
func testWaitBound(t *testing.T) time.Duration {
	deadline, ok := t.Deadline()
	return waitBound(deadline, ok, time.Now())
}

// startOutcome is how awaitStart's wait ended.
type startOutcome int

const (
	startReady startOutcome = iota
	startExited
	startTimedOut
)

// awaitStart waits for ready, for exited to deliver run's error, or for
// expired to fire, whichever comes first.
func awaitStart(ready <-chan struct{}, exited <-chan error, expired <-chan time.Time) (startOutcome, error) {
	select {
	case <-ready:
		return startReady, nil
	case err := <-exited:
		return startExited, err
	case <-expired:
		return startTimedOut, nil
	}
}
