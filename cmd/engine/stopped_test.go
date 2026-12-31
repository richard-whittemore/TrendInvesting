package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// stoppedMarkStart begins the mark a clean stop leaves at the end of a
// durable log (ADR 0027, amended 2026-12-15).
const stoppedMarkStart = `{"stopped":`

// asCrashed takes the clean stop's mark off the log at path, keeping its
// modification time, and returns path: the log the same run would have left
// had it been killed instead, since the mark is the last thing written.
func asCrashed(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	raw := readFile(t, path)
	cut := bytes.LastIndexByte(raw, '\n') + 1
	if !bytes.HasPrefix(raw[cut:], []byte(stoppedMarkStart)) {
		t.Fatalf("%s ends in %q, want a clean stop's mark to take off", path, raw[cut:])
	}
	if err := os.WriteFile(path, raw[:cut], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	return path
}

// nextRun is dir's run number n, which nothing has started yet.
func nextRun(t *testing.T, dir, n string) options {
	t.Helper()
	opts := boostOptions(t, dir)
	opts.logPath, opts.outPath = filepath.Join(dir, "run-"+n+".log"), filepath.Join(dir, "run-"+n+".journal")
	return opts
}

// refusal runs opts, bounded, and returns what it was refused with.
func refusal(t *testing.T, opts options) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := run(ctx, opts, io.Discard)
	if err == nil {
		t.Fatal("run() = nil, want a refusal")
	}
	return err.Error()
}

// TestACleanStopMarksItsLogAndACrashLeavesNone: the log of a run asked to
// stop ends in the mark naming its last commit, after the journal is
// written; what the disk held while the run was still going, which is what a
// kill leaves, has none. The journal holds the committed records alone.
func TestACleanStopMarksItsLogAndACrashLeavesNone(t *testing.T) {
	dir := t.TempDir()
	first := nextRun(t, dir, "1")
	stop := startEngine(t, first)
	feed := newBoostFeed(t, first.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 3)
	_ = feed.client.Close()
	killed := readFile(t, first.logPath)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	stopped := readFile(t, first.logPath)
	recovery := recoverFile(t, first.logPath)
	mark, err := json.Marshal(map[string]any{"stopped": struct {
		Sequence   int    `json:"sequence"`
		RecordHash string `json:"record_hash"`
	}{len(recovery.Entries), recovery.FinalRecordHash}})
	if err != nil {
		t.Fatal(err)
	}
	if want := string(killed) + string(mark); string(stopped) != want {
		t.Fatalf("the stopped log ends %q, want the log as it stood and then %s", stopped[bytes.LastIndexByte(stopped, '\n')+1:], mark)
	}
	if !recovery.Stopped || recovery.Torn != nil {
		t.Fatalf("Stopped = %t, Torn = %+v, want a clean stop and no torn tail", recovery.Stopped, recovery.Torn)
	}
	if crashed, err := journal.RecoverLog(bytes.NewReader(killed)); err != nil || crashed.Stopped {
		t.Fatalf("a killed run's log: Stopped = %t, err = %v, want no mark", crashed.Stopped, err)
	}
	if records := bytes.Count(readFile(t, first.outPath), []byte("\n")) - 1; records != len(recovery.Entries) {
		t.Fatalf("the journal holds %d records, want the log's %d", records, len(recovery.Entries))
	}
}

// TestARunThatDidNotStopCleanlyLeavesNoMark: a run that stops itself with an
// error, one whose journal cannot be installed, and one that decided nothing
// past its configuration leave no mark (ADR 0027, amended 2026-12-15, "What
// counts as a clean stop").
func TestARunThatDidNotStopCleanlyLeavesNoMark(t *testing.T) {
	for name, tc := range map[string]struct {
		drive func(*testing.T, options, *boostFeed)
		want  string
	}{
		"an adapter it was not configured for": {func(t *testing.T, _ options, feed *boostFeed) {
			foreign := identityBar(t, feed, 1, foreignSource, feed.sequence)
			if _, err := feed.client.Decide(context.Background(), foreign); err == nil {
				t.Fatal("the foreign envelope was answered")
			}
		}, foreignSource},
		"a journal that cannot be installed": {func(t *testing.T, opts options, _ *boostFeed) {
			writeFile(t, opts.outPath, "occupied")
		}, "the journal was not written"},
	} {
		t.Run(name, func(t *testing.T) {
			opts := nextRun(t, t.TempDir(), "1")
			stop := startEngine(t, opts)
			feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
			feed.sessions(0, 1)
			tc.drive(t, opts, feed)
			_ = feed.client.Close()
			if err := stop(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the run ended with %v, want an error saying %q", err, tc.want)
			}
			if got := recoverFile(t, opts.logPath); got.Stopped || got.Torn != nil {
				t.Fatalf("Stopped = %t, Torn = %+v, want no mark", got.Stopped, got.Torn)
			}
		})
	}

	opts := nextRun(t, t.TempDir(), "1")
	if err := startEngine(t, opts)(); err != nil {
		t.Fatal(err)
	}
	if got := recoverFile(t, opts.logPath); len(got.Entries) != 1 || got.Stopped || got.Torn != nil {
		t.Fatalf("a run stopped after its configuration: %d record(s), Stopped = %t, Torn = %+v, want 1 and no mark", len(got.Entries), got.Stopped, got.Torn)
	}
}

// markFailingSink fails the write of a clean stop's mark alone.
type markFailingSink struct{ journal.SyncWriter }

func (s markFailingSink) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte(stoppedMarkStart)) {
		return 0, errDiskFault
	}
	return s.SyncWriter.Write(p)
}

// TestAMarkThatCannotBeWrittenFailsTheStop: the engine exits with an error
// that says the journal was written and the log may not be marked, and the
// log reads by what reached the disk.
func TestAMarkThatCannotBeWrittenFailsTheStop(t *testing.T) {
	original := durableLogSink
	durableLogSink = func(file *os.File) journal.SyncWriter { return markFailingSink{file} }
	t.Cleanup(func() { durableLogSink = original })
	opts := nextRun(t, t.TempDir(), "1")
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 1)
	_ = feed.client.Close()
	err := stop()
	if !errors.Is(err, errDiskFault) || !strings.Contains(err.Error(), "the journal was written") || !strings.Contains(err.Error(), "may not be marked") {
		t.Fatalf("the run ended with %v, want the mark's failure, the journal written", err)
	}
	if got := recoverFile(t, opts.logPath); got.Stopped {
		t.Fatal("the log reads as stopped with no mark written")
	}
	if len(readFile(t, opts.outPath)) == 0 {
		t.Fatal("the journal was not written")
	}
}

// TestAResumeOfACleanlyStoppedLogIsRefused: only a crash resumes, so a log
// ending in the mark is refused in every mode, naming the fresh run's step,
// before the checks of the approval, build, configuration and -as-of, whose
// advice would be to resume it some other way. Without its mark the same log
// resumes.
func TestAResumeOfACleanlyStoppedLogIsRefused(t *testing.T) {
	dir := t.TempDir()
	first, log := firstBoostRun(t, dir)
	latch, _ := lastLatch(t, log.Entries)
	resume := nextRun(t, dir, "2")
	resume.resumePath = first.logPath
	for name, change := range map[string]func(*options){
		"as the run was started": func(*options) {},
		"another build":          func(o *options) { o.build = "other-build" },
		"another start":          func(o *options) { o.asOf = laterAsOf },
		"with an approval": func(o *options) {
			o.approvalPath = writeApproval(t, dir, "run-1.log", log.FinalRecordHash, latch)
		},
	} {
		opts := resume
		change(&opts)
		for _, want := range []string{first.logPath, "stopped cleanly", "did not crash", "start a fresh run", "-as-of", "operator approve -log", "Start a fresh run after an earlier one"} {
			refuse(t, name, opts, want)
		}
	}

	asCrashed(t, first.logPath)
	if err := startEngine(t, resume)(); err != nil {
		t.Fatalf("the same log without its mark: %v", err)
	}
}

// TestAResumedRunStoppedBeforeAnyNewInputIsTheLatestRun: A crashed, B
// resumed it and was stopped cleanly before any new input, so B's records
// are exactly A's. B's mark proves it ran, so B is the latest run: neither
// is resumed, and the fresh run's approval names B (ADR 0027, amended
// 2026-12-15).
func TestAResumedRunStoppedBeforeAnyNewInputIsTheLatestRun(t *testing.T) {
	dir := t.TempDir()
	a, log := firstBoostRun(t, dir)
	asCrashed(t, a.logPath)
	b := nextRun(t, dir, "2")
	b.resumePath = a.logPath
	if err := startEngine(t, b)(); err != nil {
		t.Fatal(err)
	}
	if got := recoverFile(t, b.logPath); !got.Stopped || len(got.Entries) != len(log.Entries) {
		t.Fatalf("the resumed run's log: Stopped = %t with %d records, want the mark after %d", got.Stopped, len(got.Entries), len(log.Entries))
	}

	again := nextRun(t, dir, "3")
	again.resumePath = a.logPath
	if got := refusal(t, again); !strings.Contains(got, `"run-2.log"`) || strings.Contains(got, "resume that log") || !strings.Contains(got, "-approval") {
		t.Errorf("a resume of the crashed run: %s; want run-2.log named, with a fresh run and no resume", got)
	}
	again.resumePath = b.logPath
	refuse(t, "a resume of the stopped run", again, "stopped cleanly")

	latch, _ := lastLatch(t, log.Entries)
	fresh := nextRun(t, dir, "3")
	fresh.asOf = laterAsOf
	fresh.approvalPath = writeApproval(t, dir, "run-1.log", log.FinalRecordHash, latch)
	refuse(t, "an approval of the crashed run", fresh, "run-2.log")
	fresh.approvalPath = writeApproval(t, dir, "run-2.log", log.FinalRecordHash, latch)
	if err := startEngine(t, fresh)(); err != nil {
		t.Fatalf("the approved fresh run: %v", err)
	}
	if got := recoverFile(t, fresh.logPath); !got.Stopped || len(got.Entries) != 2 {
		t.Errorf("a fresh run stopped after its approval: Stopped = %t with %d records, want the mark after 2", got.Stopped, len(got.Entries))
	}
}

// TestNoRefusalSuggestsResumingACleanlyStoppedRun: each refusal that says to
// resume the latest run says to start a fresh run when that run was stopped
// cleanly, and still says to resume it when it was not.
func TestNoRefusalSuggestsResumingACleanlyStoppedRun(t *testing.T) {
	for _, stopped := range []bool{true, false} {
		dir := t.TempDir()
		first, log := firstBoostRun(t, dir)
		latch, _ := lastLatch(t, log.Entries)
		if !stopped {
			asCrashed(t, first.logPath)
		}
		old := committedPrefix(t, first.logPath, t.TempDir(), "elsewhere.log", 2, time.Now())
		empty := committedPrefix(t, first.logPath, dir, "empty.log", 0, time.Now().Add(time.Hour))
		attempt := committedPrefix(t, first.logPath, dir, "attempt.log", 2, time.Now().Add(2*time.Hour))
		resume := func(path string) options {
			opts := nextRun(t, dir, "2")
			opts.resumePath = path
			return opts
		}
		existing := nextRun(t, dir, "1")
		existing.outPath = filepath.Join(dir, "run-2.journal")
		existing.asOf, existing.approvalPath = laterAsOf, writeApproval(t, dir, "run-1.log", log.FinalRecordHash, latch)
		for name, tc := range map[string]struct {
			opts    options
			crashed string // the advice to resume, given only for a crashed run
		}{
			"a fresh run with no approval": {nextRun(t, dir, "2"), "-resume that log instead"},
			"a log that is not the latest": {resume(old), "resume that log"},
			"an abandoned start":           {resume(empty), "resume that log instead"},
			"an abandoned attempt":         {resume(attempt), "resume the latest run"},
			"a -log that exists":           {existing, "pass it to -resume"},
		} {
			got := refusal(t, tc.opts)
			if strings.Contains(got, tc.crashed) == stopped {
				t.Errorf("stopped = %t, %s: %s; want the advice %q only for a crashed run", stopped, name, got, tc.crashed)
			}
			if stopped && (!strings.Contains(got, "stopped cleanly") || !strings.Contains(got, "fresh run") || !strings.Contains(got, "-approval")) {
				t.Errorf("%s: %s; want a fresh run with -approval, since the run was stopped cleanly", name, got)
			}
		}
	}
}

// TestADecisionThatStartsAfterTheStopRecordsNothing: the transport gives up
// on a decision at shutdown without waiting for it, so one can reach the
// guard after the journal is composed and the log marked. It is refused, and
// nothing follows the mark (ADR 0027, amended 2026-12-15: nothing of an input
// the engine had not begun applying is recorded).
func TestADecisionThatStartsAfterTheStopRecordsNothing(t *testing.T) {
	applied := 0
	recorder := journal.NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		applied++
		return nil, nil
	}))
	engine, err := replay.New(recorder)
	if err != nil {
		t.Fatal(err)
	}
	_, hash := testIdentity(t)
	guard := &wireGuard{}
	guard.close()
	decide := newDecider(guard, engine, recorder, "test", hash, nil)
	if reply, err := decide(context.Background(), adapterInput(t, "late", 1, hash)); reply.ID != "" || err == nil {
		t.Fatalf("a late decision was answered: reply = %q, err = %v", reply.ID, err)
	}
	if applied != 0 || len(recorder.Entries()) != 0 {
		t.Fatalf("a late decision was applied %d time(s) and recorded %d entries, want none", applied, len(recorder.Entries()))
	}
	if cause := guard.failure(); cause != nil {
		t.Fatalf("closing the guard reports the run failed: %v", cause)
	}
}

// holdingSink holds the first write after hold is set until release closes,
// saying on entered that it is held: a decision caught mid-flush.
type holdingSink struct {
	journal.SyncWriter
	hold             *atomic.Bool
	entered, release chan struct{}
	// fail, when set and true, fails every write from the held one on, as
	// a failing disk does.
	fail *atomic.Bool
}

func (s holdingSink) Write(p []byte) (int, error) {
	if s.hold.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	if s.fail != nil && s.fail.Load() {
		return 0, errors.New("disk failed")
	}
	return s.SyncWriter.Write(p)
}

// TestTheRunEndsNamingALaterRecordingFailureOfTheAbandonedDecision: a
// decision passes its deadline while its group is being written, the next
// frame on that connection repeats a top-level key, and the disk then fails
// that group. The run ends with an error that names the refusal first and
// the recording failure after it, in the manual's words (ADR 0014; ADR 0027,
// sections 4 and 5; docs/manual/engine.md, "What can go wrong, and what the
// program does then").
func TestTheRunEndsNamingALaterRecordingFailureOfTheAbandonedDecision(t *testing.T) {
	sink := holdingSink{hold: &atomic.Bool{}, entered: make(chan struct{}), release: make(chan struct{}), fail: &atomic.Bool{}}
	original := durableLogSink
	durableLogSink = func(file *os.File) journal.SyncWriter { sink.SyncWriter = file; return sink }
	t.Cleanup(func() { durableLogSink = original })
	var once sync.Once
	release := func() { once.Do(func() { close(sink.release) }) }
	t.Cleanup(release)

	opts := nextRun(t, t.TempDir(), "1")
	opts.decisionTimeout = 2 * time.Second
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 1)
	held, err := json.Marshal(identityBar(t, feed, 1, sourceMarketData, feed.sequence))
	if err != nil {
		t.Fatal(err)
	}
	_ = feed.client.Close()
	conn, replies := dialAfterClose(t, opts.socketPath)
	defer func() { _ = conn.Close() }()
	reply := func(what string) transport.Response {
		t.Helper()
		line, err := replies.ReadBytes('\n')
		var r transport.Response
		if err != nil || json.Unmarshal(line, &r) != nil || r.Error == nil {
			t.Fatalf("the reply to %s is %.300s (%v), want an error", what, line, err)
		}
		return r
	}
	sink.fail.Store(true)
	sink.hold.Store(true)
	if _, err := conn.Write(append(held, '\n')); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sink.entered:
	case <-time.After(testWaitBound(t)):
		t.Fatal("the held bar never reached the durable log")
	}
	if r := reply("the held bar"); r.Error.Code != transport.CodeTimeout {
		t.Fatalf("the held bar was answered %+v, want its timeout", r.Error)
	}
	if _, err := conn.Write([]byte(`{"id":"a","id":"b"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if r := reply("the duplicate frame"); r.Error.Code != transport.CodeInvalidFrame {
		t.Fatalf("the duplicate frame was answered %+v, want the duplicate-key refusal", r.Error)
	}
	release()
	err = stop()
	if err == nil || !errors.Is(err, errRefusedDuringDecision) || !errors.As(err, new(*journal.DurabilityError)) {
		t.Fatalf("run = %v, want the refusal and the abandoned decision's durability failure", err)
	}
	if text := err.Error(); !strings.Contains(text, "the decision still running then failed to record: engine: recording failed, so the run stops; recover the log to see where it ends") {
		t.Fatalf("run = %v, want the recording failure in the manual's words", err)
	}
}

// TestAStopDuringAnInputMarksTheLogAfterItsGroup: an input the engine had
// begun applying is flushed before the mark, whether the stop arrived while
// it was applied or the decision had passed its deadline, after which the
// engine decides nothing more; neither ends the run with an error (ADR 0027,
// amended 2026-12-15, "What counts as a clean stop").
func TestAStopDuringAnInputMarksTheLogAfterItsGroup(t *testing.T) {
	for name, deadline := range map[string]time.Duration{"stopped while applying": 0, "past its deadline": 2 * time.Second} {
		t.Run(name, func(t *testing.T) {
			sink := holdingSink{hold: &atomic.Bool{}, entered: make(chan struct{}), release: make(chan struct{})}
			original := durableLogSink
			durableLogSink = func(file *os.File) journal.SyncWriter { sink.SyncWriter = file; return sink }
			t.Cleanup(func() { durableLogSink = original })

			opts := nextRun(t, t.TempDir(), "1")
			opts.decisionTimeout = deadline
			stop := startEngine(t, opts)
			feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
			feed.sessions(0, 1)
			held := identityBar(t, feed, 1, sourceMarketData, feed.sequence)
			sink.hold.Store(true)
			replied := make(chan error, 1)
			go func() {
				_, err := feed.client.Decide(context.Background(), held)
				replied <- err
			}()
			<-sink.entered
			stopped := make(chan error, 1)
			if deadline == 0 {
				go func() { stopped <- stop() }()
			}
			// The wire gives the decision up, at the stop or at its deadline,
			// while its group is still being written.
			if err := <-replied; err == nil {
				t.Error("the held decision was answered")
			}
			close(sink.release)
			if deadline != 0 {
				stopped <- stop()
			}
			if err := <-stopped; err != nil {
				t.Fatalf("the stop: %v", err)
			}
			got := recoverFile(t, opts.logPath)
			if last := got.Entries[len(got.Entries)-1].Envelope; !got.Stopped || last.ID != held.ID {
				t.Fatalf("Stopped = %t after %s, want the mark after %s", got.Stopped, last.ID, held.ID)
			}
		})
	}
}

// TestAStopBeforeTheStartIsCompleteLeavesNoMark: the engine exits with an
// error, having recorded nothing.
func TestAStopBeforeTheStartIsCompleteLeavesNoMark(t *testing.T) {
	opts := nextRun(t, t.TempDir(), "1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run(ctx, opts, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("run() = %v, want the cancelled start", err)
	}
	if got := recoverFile(t, opts.logPath); len(got.Entries) != 0 || got.Stopped || got.Torn != nil {
		t.Fatalf("%d record(s), Stopped = %t, Torn = %+v, want an empty log", len(got.Entries), got.Stopped, got.Torn)
	}
}

// TestACleanlyStoppedLogIsShadowReplayedWhole: the mark is no torn tail, so
// a stopped run's log is re-decided with nothing reported left out.
func TestACleanlyStoppedLogIsShadowReplayedWhole(t *testing.T) {
	first, log := firstBoostRun(t, t.TempDir())
	if !log.Stopped {
		t.Fatal("the stopped run's log is not marked")
	}
	report := shadowLog(context.Background(), listedLog(t, first.logPath), "another-build")
	if report.Failure != "" || report.Torn != nil || report.Abandoned {
		t.Fatalf("Failure = %q, Torn = %+v, Abandoned = %t, want the whole log replayed", report.Failure, report.Torn, report.Abandoned)
	}
}

// TestAnExistingStoppedLogIsRefusedWithTheFreshRunsStep: a -log whose run was
// stopped cleanly is never resumed, so an approved fresh run naming it again
// is told to name a new one, and never to resume.
func TestAnExistingStoppedLogIsRefusedWithTheFreshRunsStep(t *testing.T) {
	dir := t.TempDir()
	first, log := firstBoostRun(t, dir)
	latch, _ := lastLatch(t, log.Entries)
	again := nextRun(t, dir, "1")
	again.outPath, again.asOf = filepath.Join(dir, "run-2.journal"), laterAsOf
	again.approvalPath = writeApproval(t, dir, "run-1.log", log.FinalRecordHash, latch)
	got := refusal(t, again)
	for _, want := range []string{first.logPath, "already exists", "stopped cleanly", "a new -log", "a new -as-of", "-approval naming the latest run"} {
		if !strings.Contains(got, want) {
			t.Errorf("the fresh run is refused with %q, want it to say %q", got, want)
		}
	}
	if strings.Contains(got, "-resume") {
		t.Errorf("the fresh run is refused with %q, want no -resume", got)
	}
}

// TestAStopDuringAnInputTheRecorderRefusesIsNoCleanStop: an input the
// recorder refuses of its own (its record bound or its emission ceiling, ADR
// 0017) stops the run with that error, and it does so too when the stop, or
// the decision's deadline, cancels the decision while it is applied, so the
// run ends with the error and no mark (ADR 0027, amended 2026-12-15, "What
// counts as a clean stop"). One the recorder took, or the engine had not
// begun applying, leaves the stop a clean one.
func TestAStopDuringAnInputTheRecorderRefusesIsNoCleanStop(t *testing.T) {
	const hash = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	var bound *journal.RecordLimitError
	var ceiling *journal.EmissionLimitError
	for name, tc := range map[string]struct {
		handler     replay.Handler
		maxRecords  int
		cancelFirst bool
		refused     any
	}{
		"the record bound":       {burstHandler("none"), 1, false, &bound},
		"the emission ceiling":   {burstHandler("adapter:2"), journal.DefaultMaxRecords, false, &ceiling},
		"an input it took":       {burstHandler("none"), journal.DefaultMaxRecords, false, nil},
		"an input not yet begun": {burstHandler("none"), journal.DefaultMaxRecords, true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			log, err := journal.CreateLog(&memoryLog{}, journal.NewLogHeader(hash, "test"))
			if err != nil {
				t.Fatal(err)
			}
			recorder := journal.NewDurableRecorder(tc.handler, log, tc.maxRecords)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// The stop lands once the engine has begun applying adapter:2.
			engine, err := replay.New(replay.HandlerFunc(func(c context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.ID == "adapter:2" {
					cancel()
				}
				return recorder.Apply(c, in)
			}))
			if err != nil {
				t.Fatal(err)
			}
			guard := &wireGuard{}
			decide := newDecider(guard, engine, recorder, "test", hash, nil)
			if _, err := decide(ctx, adapterInput(t, "adapter:1", 1, hash)); err != nil {
				t.Fatal(err)
			}
			if tc.cancelFirst {
				cancel()
			}
			if _, err := decide(ctx, adapterInput(t, "adapter:2", 2, hash)); err == nil {
				t.Error("the cancelled decision was answered")
			}
			guard.close()
			switch cause := guard.failure(); {
			case tc.refused == nil && cause != nil:
				t.Errorf("the run ends with %v, want a clean stop", cause)
			case tc.refused != nil && (cause == nil || !errors.As(cause, tc.refused)):
				t.Errorf("the run ends with %v, want the recorder's refusal", cause)
			}
		})
	}
}
