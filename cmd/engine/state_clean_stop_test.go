package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// TestStateCleanStop checks the last commit and restart boundary with the
// test writer (ADR 0030 §§1, 4 and ADR 0027, amended 2026-12-15).
// Registry and file sink overrides require serial runs.
func TestStateCleanStop(t *testing.T) {
	for _, variant := range []string{
		"journal_before_marker", "resume/same", "resume/equal_copy", "resume/older_stopped",
		"resume/approval", "resume/build", "resume/as_of", "resume/config",
	} {
		for _, strategy := range []string{"boost", "momentum"} {
			t.Run(variant+"/"+strategy, func(t *testing.T) {
				f := firstFixture(t, strategy, "empty")
				if variant == "journal_before_marker" {
					cleanStateRun(t, f, "second")
					return
				}
				checkCleanStateResume(t, f, variant)
			})
		}
	}
}

type cleanStateSource struct {
	opts                 options
	prefix, log, journal []byte
	recovered            journal.Recovery
}

// cleanStopTrace observes visibility at the calls on either side of the
// shutdown report. Directory sync itself is internal to writeJournal
// (ADR 0027, "The marker").
type cleanStopTrace struct {
	mu    sync.Mutex
	start startTrace
	opts  options
	file  journal.SyncWriter

	thirdLog             []byte
	thirdErr, missingErr error

	reportStarted, reportDone bool
	reportJournal             []byte
	reportErr                 error

	markerJournal, markerLog []byte
	journalErr, logErr       error
	doneAtMarker             bool
	outputAtMarker           string
}

func (r *cleanStopTrace) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.start.sink.writes) == 3 {
		r.markerJournal, r.journalErr = os.ReadFile(r.opts.outPath)
		r.markerLog, r.logErr = os.ReadFile(r.opts.logPath)
		r.outputAtMarker = r.start.output.String()
		r.doneAtMarker = r.reportDone
	}
	return r.file.Write(p)
}

func (r *cleanStopTrace) Sync() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.file.Sync(); err != nil {
		return err
	}
	if len(r.start.sink.flushed) == 3 {
		r.thirdLog, r.thirdErr = os.ReadFile(r.opts.logPath)
		_, r.missingErr = os.Lstat(r.opts.outPath)
	}
	return nil
}

type cleanStopOutput struct {
	trace *cleanStopTrace
	ready io.Writer
}

func (w cleanStopOutput) Write(p []byte) (int, error) {
	r := w.trace
	r.mu.Lock()
	calls := r.start.sink.calls
	// The next byte after readiness starts the report, even if the
	// engine splits the line across several writes (ADR 0027).
	report := len(calls) > 0 && calls[len(calls)-1] == "ready"
	if report && !r.reportStarted {
		r.reportStarted = true
		r.reportJournal, r.reportErr = os.ReadFile(r.opts.outPath)
	}
	n, err := r.start.Write(p)
	r.mu.Unlock()
	if err != nil || n != len(p) {
		return n, err
	}
	n, err = w.ready.Write(p)
	r.mu.Lock()
	defer r.mu.Unlock()
	if report && !r.reportDone && err == nil && n == len(p) && bytes.HasSuffix(p, []byte("\n")) {
		r.reportDone = true
		r.start.sink.calls = append(r.start.sink.calls, "report")
	}
	return n, err
}

func cleanStateRun(t *testing.T, f startFixture, name string) cleanStateSource {
	t.Helper()
	control := f.drive(t, false, false)
	o := f.isolated(t)
	o.logPath = filepath.Join(filepath.Dir(o.logPath), name+".log")
	o.outPath = filepath.Join(filepath.Dir(o.outPath), name+".journal")
	r := &cleanStopTrace{opts: o}
	restore := f.install(t, true, false, &r.start)
	factory := durableLogSink
	durableLogSink = func(file *os.File) journal.SyncWriter {
		r.file = factory(file)
		return r
	}
	stop := startEngineInvocation(t, func(ctx context.Context, ready io.Writer) error {
		return run(ctx, o, cleanStopOutput{r, ready})
	})
	conn, err := net.DialTimeout("unix", o.socketPath, testWaitBound(t))
	startCheck(t, err)
	defer func() { _ = conn.Close() }()
	startCheck(t, conn.SetDeadline(time.Now().Add(testWaitBound(t))))
	startCheck(t, conn.(*net.UnixConn).CloseWrite())
	raw, err := io.ReadAll(conn)
	startCheck(t, err)
	if len(raw) != 0 {
		t.Fatalf("idle socket received %d bytes", len(raw))
	}
	_, before := os.Lstat(o.outPath)
	exit := stop()
	restore()
	if !errors.Is(before, os.ErrNotExist) {
		t.Errorf("journal must be absent immediately before cancellation, lstat = %v", before)
	}
	startCheck(t, exit)
	return r.check(t, f, control)
}

func (r *cleanStopTrace) check(t *testing.T, f startFixture, control startEvidence) cleanStateSource {
	t.Helper()
	o, p, sink := r.opts, r.start.probe, &r.start.sink
	if p == nil || !p.armed || !p.armedAtOpening || p.cause != nil || control.refusal != "" {
		t.Fatal("expected an armed, accepted approval and a successful control")
	}
	if !errors.Is(r.missingErr, os.ErrNotExist) {
		t.Errorf("journal must be absent at approval Sync, lstat = %v", r.missingErr)
	}
	if r.reportErr != nil || r.journalErr != nil {
		t.Errorf("journal unavailable at report entry (%v) or marker entry (%v)", r.reportErr, r.journalErr)
	}
	if !r.doneAtMarker {
		t.Error("marker Write began before the shutdown report completed")
	}
	wantCalls := []string{"write", "sync", "write", "sync", "write", "sync", "approval", "ready", "report", "write", "sync"}
	if !slices.Equal(sink.calls, wantCalls) {
		t.Fatalf("shutdown order %v, want %v", sink.calls, wantCalls)
	}
	startCheck(t, r.thirdErr)
	startCheck(t, r.logErr)
	if !bytes.Equal(r.thirdLog, sink.flushed[2]) || !bytes.Equal(r.markerLog, r.thirdLog) {
		t.Fatal("log at marker entry differs from the flushed approval group")
	}
	prefix := readStart(t, r.thirdLog, false, false)
	log := readFile(t, o.logPath)
	full := readStart(t, log, true, false)
	if prefix.Header != full.Header || prefix.FinalRecordHash != full.FinalRecordHash || !bytes.Equal(log, sink.flushed[3]) {
		t.Fatal("stop changed run identity, final commit or flushed bytes")
	}
	compareStartEntries(t, full.Entries, prefix.Entries)
	checkStartWrites(t, sink, full)
	f.checkStart(t, prefix, p, true, false)
	compareStartEntries(t, prefix.Entries[:len(prefix.Entries)-1], control.entries)
	checkCleanStateMarker(t, r.thirdLog, log, prefix)
	raw := readFile(t, o.outPath)
	if !bytes.Equal(raw, r.reportJournal) || !bytes.Equal(raw, r.markerJournal) {
		t.Fatal("installed journal differs at report entry, marker entry or return")
	}
	checkStartJournal(t, r.reportJournal, prefix)
	h, err := prefix.JournalHeader()
	startCheck(t, err)
	want := fmt.Sprintf("recorded the owner's approval of a fresh run after %s at sequence 2; the adapter's first input carries sequence 3\n"+
		"listening on %s\nwrote %s: %d record(s) over %s to %s\n", f.approval.PreviousLog, o.socketPath, o.outPath,
		len(prefix.Entries), h.SpanStart.UTC().Format(time.RFC3339), h.SpanEnd.UTC().Format(time.RFC3339))
	if r.outputAtMarker != want || r.start.output.String() != want {
		t.Fatalf("output at marker %q, final %q, want %q", r.outputAtMarker, r.start.output.String(), want)
	}
	return cleanStateSource{opts: o, prefix: r.thirdLog, log: log, journal: raw, recovered: full}
}

// The fragment names the interleaved log record, independent of both
// envelope sequences and the journal chain (ADR 0027, amendment of
// 2026-12-15: "The marker" and "Why it is not a record").
func checkCleanStateMarker(t *testing.T, prefix, log []byte, recovered journal.Recovery) {
	t.Helper()
	lines := bytes.Split(prefix, []byte("\n"))
	var state, end startLine
	startCheck(t, event.DecodeStrict(lines[len(lines)-3], &state))
	startCheck(t, event.DecodeStrict(lines[len(lines)-2], &end))
	s, c := state.Record, end.Commit
	if s == nil || c == nil || s.Kind != journal.KindDecision || s.Envelope.ID != "account-state:2" ||
		c.Sequence != uint64(len(recovered.Entries)) || c.Sequence != s.Sequence ||
		c.RecordHash != s.RecordHash || c.RecordHash != recovered.FinalRecordHash {
		t.Fatal("final commit does not name the account state record")
	}
	want := fmt.Sprintf(`{"stopped":{"sequence":%d,"record_hash":%q}}`, c.Sequence, c.RecordHash)
	if !bytes.Equal(log, append(bytes.Clone(prefix), want...)) {
		t.Fatalf("expected the exact committed prefix followed only by %s", want)
	}
}

// Each first approval needs an empty directory. Assemble the two-run
// layouts only after shutdown, without changing the latest log (ADR 0027,
// "Resume, abandoned attempts and approvals").
func checkCleanStateResume(t *testing.T, f startFixture, variant string) {
	t.Helper()
	var older cleanStateSource
	if variant == "resume/older_stopped" {
		older = cleanStateRun(t, f, "older")
		f.opts.asOf = mustAsOf(t, f.opts.asOf).Add(time.Hour).Format(time.RFC3339)
	}
	latest := cleanStateRun(t, f, "second")
	dir := filepath.Dir(latest.opts.logPath)
	files := map[string][]byte{latest.opts.logPath: latest.log, latest.opts.outPath: latest.journal}
	want := []string{"second.log"}
	requests := []string{"second.log"}
	switch variant {
	case "resume/equal_copy":
		older.log = latest.prefix
		requests = append(requests, "older.log")
	case "resume/older_stopped":
		files[older.opts.logPath], files[older.opts.outPath] = older.log, older.journal
		requests = []string{"older.log"}
	}
	if older.log != nil {
		path := filepath.Join(dir, "older.log")
		installOlderStateLog(t, path, older.log, latest, variant == "resume/older_stopped")
		files[path] = older.log
		want = []string{"older.log", "second.log"}
	}
	listed, err := logsByAge(dir)
	startCheck(t, err)
	if len(listed) != len(want) {
		t.Fatalf("logs %v, want %v", listed, want)
	}
	for i, name := range want {
		if listed[i].Name != name {
			t.Fatalf("logs %v, want %v", listed, want)
		}
	}
	for _, name := range requests {
		o := latest.opts
		if variant == "resume/older_stopped" {
			o = older.opts
		}
		o.resumePath = filepath.Join(dir, name)
		o.logPath = filepath.Join(dir, "resume-"+name)
		o.outPath = filepath.Join(t.TempDir(), "resume.journal")
		o.socketPath = filepath.Join(shortSocketDir(t), "new", "s")
		o.approvalPath = ""
		switch variant {
		case "resume/approval":
			o.approvalPath = latest.opts.approvalPath
		case "resume/build":
			o.build = "other-build"
			if o.build == latest.opts.build {
				t.Fatal("expected a different build")
			}
		case "resume/as_of":
			o.asOf = mustAsOf(t, o.asOf).Add(time.Hour).Format(time.RFC3339)
		case "resume/config":
			o.configPath = cleanStateOtherConfig(t, latest)
		}
		found, err := runsByAge(o)
		last, ok := found.Latest()
		if err != nil || !slices.Equal(found.Runs, want) || !ok || last != "second.log" || !found.LatestStopped ||
			len(found.EmptyStarts) != 0 || len(found.Abandoned) != 0 {
			t.Errorf("directory before requesting %s = %+v (%v), want runs %v with second.log latest and stopped", name, found, err, want)
		}
		expectCleanStateRefusal(t, f, o, name == "second.log")
		after, err := logsByAge(dir)
		startCheck(t, err)
		if !slices.Equal(after, listed) {
			t.Errorf("log listing changed after requesting %s: %v, want %v", name, after, listed)
		}
		for path, original := range files {
			if !bytes.Equal(readFile(t, path), original) {
				t.Errorf("request for %s changed %s", name, path)
			}
		}
	}
}

func installOlderStateLog(t *testing.T, path string, raw []byte, latest cleanStateSource, stopped bool) {
	t.Helper()
	b := latest.opts.logPath
	info, err := os.Stat(b)
	startCheck(t, err)
	at := info.ModTime().Add(-time.Hour)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	startCheck(t, err)
	_, err = file.Write(raw)
	startCheck(t, errors.Join(err, file.Close()))
	startCheck(t, os.Chtimes(path, at, at))
	first, err := os.Lstat(path)
	startCheck(t, err)
	second, err := os.Lstat(b)
	startCheck(t, err)
	if !first.Mode().IsRegular() || !second.Mode().IsRegular() || os.SameFile(first, second) ||
		!first.ModTime().Before(second.ModTime()) || !info.ModTime().Equal(second.ModTime()) {
		t.Fatal("expected separate, strictly ordered logs with the latest untouched")
	}
	old, newer := readFile(t, path), readFile(t, b)
	if !bytes.Equal(old, raw) || !bytes.Equal(newer, latest.log) {
		t.Fatal("directory does not hold both original recordings")
	}
	prior, last := readStart(t, old, stopped, false), readStart(t, newer, true, false)
	if stopped {
		if prior.Entries[0].Envelope.RecordedAt.Equal(last.Entries[0].Envelope.RecordedAt) || prior.FinalRecordHash == last.FinalRecordHash {
			t.Fatal("two stopped runs must have distinct starts and final commits")
		}
		return
	}
	if prior.Header != last.Header || prior.FinalRecordHash != last.FinalRecordHash || !bytes.Equal(old, latest.prefix) {
		t.Fatal("the stopped copy must differ only by its terminal fragment")
	}
	compareStartEntries(t, prior.Entries, last.Entries)
	checkCleanStateMarker(t, old, newer, prior)
}

func cleanStatePathsAbsent(t *testing.T, o options, when string) {
	t.Helper()
	for _, path := range []string{o.logPath, o.outPath, o.socketPath, filepath.Dir(o.socketPath)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s refusal of %s: expected absent %s, lstat = %v", when, o.resumePath, path, err)
		}
	}
}

func expectCleanStateRefusal(t *testing.T, f startFixture, o options, latest bool) {
	t.Helper()
	cleanStatePathsAbsent(t, o, "before")
	var trace startTrace
	restore := f.install(t, true, false, &trace)
	factory := durableLogSink
	var factories, syncs int
	durableLogSink = func(file *os.File) journal.SyncWriter {
		factories++
		return factory(file)
	}
	trace.sink.beforeSync = func() { syncs++ }
	ctx, cancel := context.WithTimeout(t.Context(), testWaitBound(t))
	err := run(ctx, o, &trace)
	timeout := ctx.Err()
	cancel()
	restore()
	cleanStatePathsAbsent(t, o, "after")
	p := trace.probe
	if p == nil || p.armed || len(p.applied) != 0 || len(p.builds) != 0 {
		t.Errorf("resume %s must reach writer composition without arming, Apply or state construction", o.resumePath)
	}
	if factories != 0 || len(trace.sink.writes) != 0 || syncs != 0 || trace.output.Len() != 0 {
		t.Errorf("resume %s: sink factories=%d writes=%d syncs=%d output=%q, want no destination or output", o.resumePath, factories, len(trace.sink.writes), syncs, trace.output.String())
	}
	want := fmt.Sprintf("engine: -resume names %s, whose run was stopped cleanly and did not crash, so it is not resumed (ADR 0027, amended 2026-12-15): "+
		"start a fresh run with a new -log, a new -as-of and -approval naming this log, written with `operator approve -log %s` "+
		"(docs/runbooks/durable-log.md, \"Start a fresh run after an earlier one\")", o.resumePath, o.resumePath)
	if !latest {
		dir, _ := filepath.Split(o.logPath)
		want = fmt.Sprintf("engine: -resume names %s, but the latest run in %s, the directory of -log, is \"second.log\": "+
			"only a crash is resumed, and the crashed run is the latest one (ADR 0027, the restart model); "+
			"that run was stopped cleanly and is not resumed, so start a fresh run with -approval naming it", o.resumePath, dir)
	}
	if timeout != nil || err == nil || err.Error() != want {
		t.Errorf("run returned %v (context %v), want %s", err, timeout, want)
	}
}

// Change only the snapshot age and verify the effective identities before
// measuring the refusal (ADR 0026 point 6 and ADR 0027 §6).
func cleanStateOtherConfig(t *testing.T, src cleanStateSource) string {
	t.Helper()
	o := src.opts
	raw := readFile(t, o.configPath)
	cfg, err := targetweight.LoadConfiguration(o.configPath, raw)
	startCheck(t, err)
	original := event.TargetWeightConfigurationHash(cfg)
	h, opening := src.recovered.Header, src.recovered.Entries[0].Envelope
	if h.ConfigurationHash != original || opening.ConfigurationHash != original {
		t.Fatal("original effective configuration does not match the recorded run")
	}
	next, err := targetweight.DecodeConfiguration(raw)
	startCheck(t, err)
	age := 1
	if cfg.Execution.MaxSnapshotAge == 1 {
		age = 2
	}
	next.Execution.MaxSnapshotAge = age
	path := writeJSON(t, "snapshot-age.json", next)
	loaded, err := targetweight.LoadConfiguration(path, readFile(t, path))
	startCheck(t, err)
	cfg.Execution.MaxSnapshotAge = age
	changed := event.TargetWeightConfigurationHash(loaded)
	if !reflect.DeepEqual(cfg, loaded) || changed == original {
		t.Fatal("expected only the snapshot age to change, with a distinct effective hash")
	}
	comp, err := compose(path, o.build, mustAsOf(t, o.asOf))
	startCheck(t, err)
	h.ConfigurationHash = changed
	e := comp.configEnvelope
	if logHeader(comp) != h || e.ConfigurationHash != changed || e.StrategyVersion != opening.StrategyVersion ||
		!e.EventTime.Equal(opening.EventTime) || !e.RecordedAt.Equal(opening.RecordedAt) ||
		comp.strategyID != cfg.StrategyID || comp.accountID != cfg.AccountID || comp.mode != o.mode || comp.adapter != cfg.Adapter {
		t.Fatal("changed configuration did not preserve the strategy, build, account, mode, adapter and start")
	}
	return path
}
