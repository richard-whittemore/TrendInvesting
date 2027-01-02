package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// createLogFile creates the file this process streams its durable log to,
// exclusively, so an existing log is never appended to or overwritten (ADR
// 0018), and flushes its directory so the name survives a power loss along
// with the header CreateLog flushes into it (ADR 0027). The directory is
// taken as spelled, not cleaned: a ".." after a symbolic link climbs from the
// link's target, so cleaning would name, and flush, another directory.
func createLogFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, existingLogError(path)
		}
		return nil, fmt.Errorf("engine: create the durable log: %w", err)
	}
	dir, _ := journal.SplitAsSpelled(path)
	if err := syncDir(dir); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("engine: flush the durable log's directory %s: %w", dir, err)
	}
	return file, nil
}

// durableLogSink is what the durable log is streamed through: the file
// itself. It is the one seam a test fails a write of the log through, since
// a file cannot be made to fail a write partway through a run.
var durableLogSink = func(file *os.File) journal.SyncWriter { return file }

// durableRecordLimit is how many records a run with -log holds before its
// recorder refuses more (ADR 0017). It is the seam a test reaches the record
// bound through, since a run of the bound's size is too long for a test.
var durableRecordLimit = journal.DefaultMaxRecords

// recoverLogFile reads a previous process's durable log. It never opens the
// file for writing: the log stays the evidence it is, torn tail included.
// A log whose content cannot be recovered (ADR 0027 §5) is reported as an
// *unrecoverableLogError; a failure to open or read the file is not, since
// the file may be intact, and neither is a log that repeats a key, which
// stops for a person and is never set aside (docs/runbooks/durable-log.md,
// "A log that repeats a key"). Nor is a final fragment past the line bound
// after a committed refusal that stops both starts: that log is reported as
// a *refusedDamagedLogError, so the refusal's stop for a person, never
// advice to set the log aside, answers whichever start reads it, the run it
// resumes or approves or an older one (ADR 0027, note of 2026-12-25,
// second). That error comes with no records beside it, so no caller can
// replay the log or take it for a run with records.
func recoverLogFile(path string) (journal.Recovery, error) {
	file, err := openDurableLog(path)
	if err != nil {
		return journal.Recovery{}, fmt.Errorf("engine: open the durable log to resume from: %w", err)
	}
	defer func() { _ = file.Close() }()
	reader := &faultRecordingReader{r: file}
	recovery, err := journal.RecoverLog(reader)
	var readErr *journal.LogReadError
	var repeated *journal.RepeatedKeyError
	switch {
	case err == nil:
		return recovery, nil
	case reader.fault != nil || errors.As(err, &readErr):
		return journal.Recovery{}, fmt.Errorf("engine: resume from %s: %w", path, err)
	case errors.As(err, &repeated):
		// A log that repeats a key, or states one outside ASCII, is
		// evidence a person decides on, never an unrecoverable log to set
		// aside (ADR 0027, "How it is read").
		what := "repeats a key"
		if repeated.NonASCII {
			what = "states a key outside ASCII"
		}
		return journal.Recovery{}, fmt.Errorf("engine: %s %s: %w", path, what, err)
	}
	var damage *journal.LogDamageError
	if errors.As(err, &damage) && recovery.Torn != nil {
		// A final fragment past the line bound is damage, returned beside
		// what was committed before it. A committed refusal there already
		// stops both starts for a person, with the log kept where it is,
		// so the damage never turns that stop into advice to set it aside,
		// and no start reads the log as a torn tail it may go on from
		// (ADR 0027, note of 2026-12-25, second; docs/manual/restart.md;
		// fail closed, AGENTS.md).
		if stop := refusalStop(recovery.Entries); stop != nil {
			return journal.Recovery{}, &refusedDamagedLogError{path: path, stop: stop, damage: err}
		}
	}
	return journal.Recovery{}, &unrecoverableLogError{path: path, err: err}
}

// refusedDamagedLogError reports a durable log whose committed records hold
// a refusal that stops both starts for a person, followed by a final
// fragment past the line bound. The refusal answers: the log is kept where
// it is, never set aside (ADR 0027, note of 2026-12-25, second).
type refusedDamagedLogError struct {
	path   string
	stop   error
	damage error
}

func (e *refusedDamagedLogError) Error() string {
	return fmt.Sprintf("engine: %s refuses a start: %v (it then ends in damage, %v, which does not change that stop)", e.path, e.stop, e.damage)
}

func (e *refusedDamagedLogError) Unwrap() error { return e.stop }

// openDurableLog opens a durable log for reading. It is the one seam a
// test faults a read through, since a file's mode cannot fail a read after
// the open, and does not stop root.
var openDurableLog = func(path string) (io.ReadCloser, error) { return os.Open(path) }

// unrecoverableLogError reports a durable log read in full whose content is
// not a recoverable log (ADR 0027 §5): damaged, or cut short before its
// header was complete.
type unrecoverableLogError struct {
	path string
	err  error
}

func (e *unrecoverableLogError) Error() string {
	return fmt.Sprintf("engine: resume from %s: %v", e.path, e.err)
}

func (e *unrecoverableLogError) Unwrap() error { return e.err }

// faultRecordingReader records the first error, other than a bare io.EOF,
// its reader returns, so a fault in reading a log is told from damage to what
// it holds. Only a bare io.EOF is the end of the file, as the io.Reader
// contract states: a fault joined beside io.EOF is a read fault, and a log
// that may be the latest run is never set aside while the disk may yet be
// fixed (docs/runbooks/durable-log.md, "A log that cannot be read").
type faultRecordingReader struct {
	r     io.Reader
	fault error
}

func (f *faultRecordingReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err != nil && err != io.EOF && f.fault == nil {
		f.fault = err
	}
	return n, err
}

var errDifferentConfigurationInput = errors.New("engine: the durable log opens with a different configuration input from the one this invocation composed; resume with the -config and -as-of the logged run started with")

// checkResumable refuses a durable log this invocation cannot continue: one
// recorded by another configuration or build, or one opening with a
// different configuration input from the one this invocation composed (a
// different -config or -as-of). It runs before this process creates its own
// log, so a refused restart leaves nothing new behind. A counted input
// followed by failure, multiple marks on one input, or a refused broker
// snapshot or reconciliation (even with a damaged mark) also blocks resume
// (resumeRefusal, docs/manual/restart.md). So, after every stronger stop,
// does a valid refusal mark carrying the reserved panic diagnostic in its
// input ID or reason (docs/manual/restart.md, "The stop sentence").
func checkResumable(recovery journal.Recovery, logHeader journal.LogHeader, configEnvelope event.Envelope) error {
	if err := resumeRefusal(recovery.Entries); err != nil {
		return err
	}
	if recovery.Header != logHeader {
		// A changed start is the operator's to correct whatever else differs,
		// so it outranks the build-upgrade procedure.
		if len(recovery.Entries) > 0 {
			first := recovery.Entries[0].Envelope
			if !first.EventTime.Equal(configEnvelope.EventTime) || !first.RecordedAt.Equal(configEnvelope.RecordedAt) {
				return errDifferentConfigurationInput
			}
		}
		if err := buildUpgradeRefusal(recovery.Header, logHeader); err != nil {
			return err
		}
		return fmt.Errorf("engine: the durable log was recorded by run %s / %s, not this run %s / %s; a log resumes only under the configuration and build that recorded it",
			recovery.Header.ConfigurationHash, recovery.Header.StrategyVersion, logHeader.ConfigurationHash, logHeader.StrategyVersion)
	}
	if len(recovery.Entries) == 0 {
		return nil
	}
	if !bytes.Equal(event.CanonicalEnvelopeBytes(recovery.Entries[0].Envelope), event.CanonicalEnvelopeBytes(configEnvelope)) {
		return errDifferentConfigurationInput
	}
	return nil
}

// resumeRefusal checks for invalid marks and refused observations before
// taking the earliest blocking report in recording order. A processing
// failure leaves unfinished books and multiple marks leave the count
// unknown (docs/manual/engine.md,
// "A report counted before the engine failed" and "A report marked more
// than once"). A refused observation can hide an order or a reason to halt,
// even if its mark is unreadable (docs/manual/restart.md, "When the engine
// refuses a broker snapshot or reconciliation"). Only after every stronger
// stop does it check the third case: a valid refusal mark carrying the
// reserved panic diagnostic in its input ID or reason refuses resume, and
// the error names the first such input in recording order
// (docs/manual/restart.md, "The stop sentence").
func resumeRefusal(entries []journal.Entry) error {
	if err := refusalStop(entries); err != nil {
		return fmt.Errorf("engine: -resume refuses this log: %w", err)
	}
	refusals := journal.Refusals(entries)
	positions := slices.Sorted(maps.Keys(refusals))
	for _, i := range positions {
		refusal := refusals[i]
		if errors.Is(refusal.Damaged, journal.ErrProcessingFailed) {
			return fmt.Errorf("engine: -resume refuses this log, whose engine stopped for a person to investigate (docs/manual/engine.md, \"A report counted before the engine failed\"): %w", refusal.Damaged)
		}
		if errors.Is(refusal.Damaged, journal.ErrMoreThanOneMark) {
			return fmt.Errorf("engine: -resume refuses this log, which marks one report more than once, so whether its engine counted the report is unknown (docs/manual/engine.md, \"A report marked more than once\"): %w", refusal.Damaged)
		}
	}
	// Check the durable refusal only after every stronger stop. Replay
	// includes the input ID in the error it inspects (ADR 0030 §4,
	// docs/manual/engine.md, "Apply error inspection").
	for _, i := range positions {
		input, refusal := entries[i].Envelope, refusals[i]
		if refusal.Damaged == nil && (journal.HasPanicDiagnostic(input.ID) || journal.HasPanicDiagnostic(refusal.Reason)) {
			// The recorded type and ID are untrusted, so print them
			// Go-quoted: a line break or control character is escaped.
			return fmt.Errorf(`engine: -resume refuses this log: input %q %q was refused with the reserved panic diagnostic in its ID or reason, so the log cannot be resumed (docs/manual/restart.md, "The stop sentence")`, input.Type, input.ID)
		}
	}
	return nil
}

// refusalStop blocks both starts on a refused observation, any mark
// that cannot be verified in its own group, or any record whose line
// repeats a key (docs/manual/restart.md).
func refusalStop(entries []journal.Entry) error {
	var input event.Envelope
	for _, entry := range entries {
		e := entry.Envelope
		if entry.Kind == journal.KindInput {
			input = e
		}
		if e.Ambiguity != "" {
			return fmt.Errorf("the run stopped for a person at %s %s: inspect ambiguous record %s, whose line in the log repeats a key (%s). Do not start on this log. Do not quarantine the log. See docs/manual/restart.md", input.Type, input.ID, e.ID, e.Ambiguity)
		}
		if e.Type != event.InputRefusedEventType {
			continue
		}
		reason, err := event.RefusalMarkReason(input, e)
		if entry.Kind != journal.KindDecision || err != nil {
			reason = "inspect invalid mark " + e.ID
		} else if !event.RefusalStopsRun(input.Type) {
			continue
		}
		return fmt.Errorf("the run stopped for a person at %s %s: %s. Do not start on this log. Do not quarantine the log. See docs/manual/restart.md", input.Type, input.ID, reason)
	}
	return nil
}

// buildUpgradeRefusal reports the refusal for a log that differs from this
// run only in its build, naming the procedure ADR 0027 sets: a run
// does not resume across builds. It returns nil for
// any other difference, which keeps the generic refusal.
func buildUpgradeRefusal(logged, current journal.LogHeader) error {
	if logged.ConfigurationHash != current.ConfigurationHash {
		return nil
	}
	loggedID, loggedRules, loggedBuild, loggedErr := event.DecomposeStrategyVersion(logged.StrategyVersion)
	currentID, currentRules, currentBuild, currentErr := event.DecomposeStrategyVersion(current.StrategyVersion)
	if loggedErr != nil || currentErr != nil || loggedID != currentID || loggedRules != currentRules || loggedBuild == currentBuild {
		return nil //nolint:nilerr // an unparseable or non-build difference keeps the generic refusal
	}
	return fmt.Errorf("engine: the durable log was recorded by build %q, not this build %q, and a run does not resume across builds (ADR 0027, owner decision 2026-10-16); "+
		"stop the run at the end of a session, keep the old log as evidence, and start a fresh run on the new build from a reconciled baseline (ADR 0019 recovery): see docs/runbooks/durable-log.md",
		loggedBuild, currentBuild)
}

// resumeRun rebuilds this process's state from a previous process's durable
// log before the socket opens (ADR 0026 §5; ADR 0027): every recovered input
// goes through wireEngine, so the contiguity cursor and the reducer both end
// where the previous process's committed record ends, and the adapter's next
// input continues that sequence.
//
// Nothing rebuilt here is sent anywhere: what the log holds may already have
// been acted on, and matching it against the broker is reconciliation's job
// (ADR 0019).
func resumeRun(ctx context.Context, wireEngine *replay.Engine, recorder *journal.Recorder, recovery journal.Recovery) error {
	if err := journal.Resume(ctx, replay.HandlerFunc(wireEngine.Apply), recorder, recovery); err != nil {
		return fmt.Errorf("engine: %w", err)
	}
	return nil
}

// reportResume states what a restart recovered, and any torn tail it left
// out, so an operator knows which input the adapter must send again. When
// an approval is recorded after the resume (a start cut short), the
// approval's report states the adapter's next sequence instead, so one
// line states it.
func reportResume(out io.Writer, path string, recovery journal.Recovery, approvalFollows bool) error {
	if err := servicePrintf(out, "resumed %d record(s) from %s\n", len(recovery.Entries), path); err != nil {
		return fmt.Errorf("engine: report the resume: %w", err)
	}
	last := recovery.Entries[0].Envelope.Sequence
	for _, entry := range recovery.Entries {
		if entry.Kind == journal.KindInput {
			last = entry.Envelope.Sequence
		}
	}
	if !approvalFollows {
		if err := servicePrintf(out, "the adapter's next input carries sequence %d\n", last+1); err != nil {
			return fmt.Errorf("engine: report the resume: %w", err)
		}
	}
	if recovery.Torn == nil {
		return nil
	}
	if err := servicePrintf(out, "left out a torn tail of %d byte(s) at byte %d of %s: an input whose write a crash interrupted; none of its decisions was released, so the adapter sends it again\n",
		recovery.Torn.Length, recovery.Torn.Offset, path); err != nil {
		return fmt.Errorf("engine: report the resume: %w", err)
	}
	return nil
}

// instanceLockName names the instance lock: one file in the engine's state
// folder, the folder of -log, which every log of the instance's runs is
// written in (a resume names the latest log there: checkResumesLatest).
const instanceLockName = "engine.lock"

// instanceFlock takes the instance lock. It is the one seam a test fails the
// lock through, since a test's filesystem supports flock.
var instanceFlock = syscall.Flock

// instanceLockPath is the instance lock's path for logPath, as spelled: its
// fixed name in the folder of -log.
func instanceLockPath(logPath string) string {
	prefix, _ := filepath.Split(logPath)
	return prefix + instanceLockName
}

// lockInstance takes the instance lock for the folder of logPath, as
// spelled (createLogFile), exclusively, and returns it open: held until this
// process ends, whatever log it writes, a resume's new log included. It is
// the proof the IBKR adapter's settle-ended-run reads that the instance's
// run has ended before it settles any order the run released (ADR 0019,
// amended 2026-10-22), so a second engine of the instance never starts
// beside the first, and an engine that cannot take it (the lock is held, or
// the filesystem has no flock: ENOLCK, ENOTSUP) does not start (fail closed,
// AGENTS.md). It is taken before the approval or any of the instance's run
// history is read (run) and before the durable log is created, so a
// refused start leaves no log behind. The file holds nothing and is never removed: a
// lock lives on the file's inode, so removing it under a holder would let a
// second engine lock a new file.
func lockInstance(logPath string) (*os.File, error) {
	path := instanceLockPath(logPath)
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- the folder the operator names with -log.
	if err != nil {
		return nil, fmt.Errorf("engine: open the instance lock %s: %w", path, err)
	}
	if err := instanceFlock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("engine: another engine of this instance runs: it holds %s, the instance lock an engine holds for as long as it runs; stop it before starting this one (ADR 0019, amended 2026-10-22)", path)
		}
		return nil, fmt.Errorf("engine: take the instance lock %s: %w: the engine does not start without it, since it is the proof the IBKR adapter's settle-ended-run reads that a run has ended (ADR 0019, amended 2026-10-22); keep the state folder on a local filesystem that supports flock", path, err)
	}
	return file, nil
}

// existingLogError is the refusal for a -log that already exists: a durable
// log is evidence, never appended to or overwritten (ADR 0018). It names the
// stopped-run remedy or the resume remedy, except for a log that repeats a
// key, which is never offered to -resume: its refusal stops for a person and
// keeps the log in place (ADR 0027, "How it is read";
// docs/runbooks/durable-log.md, "A log that repeats a key").
func existingLogError(path string) error {
	existing, readErr := recoverLogFile(path)
	if repeated := (*journal.RepeatedKeyError)(nil); errors.As(readErr, &repeated) {
		return fmt.Errorf("engine: %s already exists: a durable log is recorded evidence and is never appended to or overwritten (ADR 0018); %w", path, readErr)
	}
	if readErr == nil && existing.Stopped {
		return fmt.Errorf("engine: %s already exists: a durable log is recorded evidence and is never appended to or overwritten (ADR 0018); its run was stopped cleanly, so it is not resumed: start a fresh run with a new -log, a new -as-of and -approval naming the latest run", path)
	}
	return fmt.Errorf("engine: %s already exists: a durable log is recorded evidence and is never appended to or overwritten (ADR 0018); to continue its run, pass it to -resume and name a new -log", path)
}

// admitBoostStart is the last admission check of a Boost start, after every
// other (on a -resume, refuseSetAsideContinuation runs just before it and
// makes the same check of an existing -log first): a -log that already
// exists keeps its own refusal, then a start
// refuses while the folder the log is created in has a quarantine/ that is
// not an empty plain folder (restart.QuarantineBlockers; docs/manual/restart.md "A log set aside in
// quarantine"; fail closed, AGENTS.md). It reads, never writes; the
// exclusive create stays the final guard against overwriting evidence.
func admitBoostStart(logPath string) error {
	if _, err := os.Lstat(logPath); err == nil {
		return existingLogError(logPath)
	}
	dir, _ := journal.SplitAsSpelled(logPath)
	return restart.QuarantineRefusal("engine", dir)
}

// setAsideClass is what a quarantine entry is to a -resume of X.
type setAsideClass int

const (
	setAsideWithin    setAsideClass = iota // a committed prefix of X ending in neither a stop's mark nor a torn tail: holds nothing beyond it
	setAsideContinues                      // of X's start, continues X or cannot be shown to stay within it
	setAsideRepeats                        // repeats a key: kept where it is for a person
	setAsideUnproven                       // not shown to be within X: another start, unreadable, not a regular file
)

// setAsideFreshRun is the way on a refusal of a continuation names: a fresh
// run from a reconciled baseline, never a resume (ADR 0019; ADR 0027, "An
// unrecoverable log is set aside", note of 2026-12-26).
const setAsideFreshRun = `start a fresh run from a reconciled baseline (ADR 0019's recovery procedure) with -approval naming %s, written by operator approve -log %s with the book read at IBKR (docs/runbooks/durable-log.md, "An unrecoverable log", step 3)`

// refuseSetAsideContinuation refuses -resume of resumePath, whose log is
// resumed, while that directory's quarantine folder holds a log a later run
// recorded (ADR 0027, "An unrecoverable log is set aside", note of
// 2026-12-26; fail closed, AGENTS.md). After the refusal of a -log that
// already exists, it reads the start of each entry in every spelling of the
// folder, opening only a regular file without following a link, and only to
// refuse: nothing read there reaches the reducer, an approval or the
// journal. For both strategies an entry of X's start that is not a
// committed prefix of X ending in neither a clean stop's mark nor a torn
// tail continued X, forked from its history or cannot be shown not to,
// and an entry that repeats a key is kept where it is for a person. For an
// IRA resume, any entry not shown to be such a prefix refuses too, whatever
// its start, name or type; for Boost such an entry is left to
// admitBoostStart, which refuses on presence. It writes nothing.
func refuseSetAsideContinuation(logPath, resumePath string, resumed journal.Recovery, momentum bool) error {
	if _, err := os.Lstat(logPath); err == nil {
		return existingLogError(logPath)
	}
	dir, _ := journal.SplitAsSpelled(logPath)
	if !os.IsPathSeparator(dir[len(dir)-1]) {
		dir += string(os.PathSeparator)
	}
	blockers, err := restart.QuarantineBlockers(dir)
	if err != nil {
		if !momentum {
			return nil
		}
		var layout *restart.QuarantineLayoutError
		if errors.As(err, &layout) {
			return fmt.Errorf("engine: %s is a %s, not a plain folder, so no IRA resume goes on: %s", layout.Path, layout.Kind, quarantineUnreadableWayOn(resumePath))
		}
		return fmt.Errorf("engine: %w; no IRA resume goes on: %s", err, quarantineUnreadableWayOn(resumePath))
	}
	var continues, repeats, unproven []string
	for _, blocker := range blockers {
		spelled := blocker
		if !strings.Contains(blocker, "/") {
			spelled = "quarantine/" + blocker
		}
		path := dir + spelled
		class, cause := classifySetAside(path, resumed)
		switch class {
		case setAsideContinues:
			if cause != "" {
				// The cause the bounded read stopped on is named, so a read
				// fault is seen for what it is.
				path += " (" + cause + ")"
			}
			continues = append(continues, path)
		case setAsideRepeats:
			repeats = append(repeats, fmt.Sprintf("%s repeats a key (%s)", path, cause))
		case setAsideUnproven:
			unproven = append(unproven, fmt.Sprintf("%s (%s)", path, cause))
		}
	}
	var parts []string
	if len(continues) > 0 {
		text := fmt.Sprintf("-resume names %s, but %s is a log of the same start that continues it, or cannot be shown to hold nothing beyond it (ADR 0027 §6): a log that a set-aside run continued is never resumed, because the resume would lose the orders, refusals and state that run recorded. Nothing is created. Stop for a person. ", resumePath, strings.Join(continues, ", "))
		if len(repeats) > 0 {
			// An entry that repeats a key stays where it is and the engine
			// stays stopped until the owner decides (docs/runbooks/
			// durable-log.md, "A log that repeats a key", step 3), so beside
			// one this text orders neither a move nor a fresh run: a Boost
			// start would refuse on its presence, and an IRA start would go
			// on beside it undecided.
			text += fmt.Sprintf(`Keep %s unchanged and never resume it, whatever is later done with the quarantine folder. While an entry that repeats a key sits in quarantine, the move-out and the fresh run wait for the owner's decision on that entry: leave the engine stopped (docs/runbooks/durable-log.md, "A log that repeats a key", step 3).`, resumePath)
		} else {
			// The bounded read cannot rule out a key repeated past the start
			// of an entry, so the owner's wait on one comes before the
			// move-out and the fresh run (ADR 0027, "An unrecoverable log is
			// set aside", note of 2026-12-26).
			text += fmt.Sprintf("Keep %s unchanged and never resume it; this stays true after the set-aside log is moved out of quarantine. %s If none does, %s.", resumePath, setAsideRepeatedKeyWait, fmt.Sprintf(setAsideFreshRun, resumePath, resumePath))
			if momentum {
				text += ` For an IRA the fresh run is the investigating person's recorded decision: reconciliation at IBKR alone cannot show whether a rebalance the set-aside run carried still needs clearance, and an IRA fresh start is not checked against the quarantine folder (docs/manual/restart.md, "Resuming after a crash"). Move every entry in quarantine, unchanged, to an evidence folder outside the state directory before that run, or its own crash resume is refused too. Moving it out does not make ` + resumePath + ` resumable.`
			} else {
				text += ` Before that fresh run, move every entry in quarantine, unchanged, to an evidence folder outside the state directory (docs/manual/restart.md, "A log set aside in quarantine"): a Boost start refuses while any sits there. Moving it out does not make ` + resumePath + ` resumable.`
			}
		}
		parts = append(parts, text)
	}
	if len(repeats) > 0 {
		parts = append(parts, strings.Join(repeats, "; ")+`: it should not have been set aside; stop for a person; keep it unchanged where it is; do not move, edit, delete or restore over it, whatever another refusal of this folder says (docs/runbooks/durable-log.md, "A log that repeats a key"). Nothing is created.`)
	}
	if momentum && len(unproven) > 0 {
		// Beside a continuation or a repeated key, the instruction above is
		// the last word: the route that ends in a resume is left out, so the
		// message never closes by permitting what it has just refused.
		wayOn := setAsideUnprovenWayOn(resumePath)
		if len(parts) > 0 {
			wayOn = "The instruction above holds for it too."
		}
		parts = append(parts, fmt.Sprintf("-resume names %s, but %s is not shown to hold nothing beyond %s: a set-aside run may have continued or followed %s, and a log a later run continued or followed is never resumed, so no IRA resume goes on while it sits there. Nothing is created. %s", resumePath, strings.Join(unproven, ", "), resumePath, resumePath, wayOn))
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New("engine: " + strings.Join(parts, " "))
}

// setAsideRepeatedKeyWait is the owner's wait on a repeated key that a way
// on from a set-aside refusal states before any move-out or fresh run it
// gives: beside an entry that repeats a key, every move-out, fresh run and
// resume waits for the owner's decision and the engine stays stopped (ADR
// 0027, "An unrecoverable log is set aside", note of 2026-12-26), and the
// bounded read cannot rule one out past the start of an entry.
const setAsideRepeatedKeyWait = `First establish, from its records, whether any entry repeats a key: the engine reads only the start of each entry, so it cannot rule one out further on. If one does, or you cannot tell, every move-out, fresh run and resume waits for the owner's decision and the engine stays stopped (docs/runbooks/durable-log.md, "A log that repeats a key", step 3).`

// setAsideUnprovenWayOn is the way on from an IRA resume refused on an
// entry not shown to be within the resumed log (ADR 0027, "An unrecoverable
// log is set aside", note of 2026-12-26). The move is conditioned on no
// entry repeating a key, because the bounded read cannot rule one out past
// its prefix, and the resume on both of the note's conditions: no entry of
// the resumed start continues it or forks from its history, and no later
// run released an order or recorded a decision.
func setAsideUnprovenWayOn(resumePath string) string {
	return fmt.Sprintf(`Stop for a person and keep every log unchanged. `+setAsideRepeatedKeyWait+` If none does, and an entry may be a run that continued or followed %s (a fresh run approved from it, or a resume of it), or you cannot tell, never resume %s: move every entry in quarantine, unchanged, to an evidence folder outside the state directory (docs/manual/restart.md, "A log set aside in quarantine"), then start a fresh run from a reconciled baseline (docs/runbooks/durable-log.md, "An unrecoverable log", step 3); an entry left there gets that run's own crash resume refused too. Only once a person has established, from its records, that every entry of the same start as %s has been shown neither to continue it nor to fork from its history, and that no run after %s released an order or recorded a decision, move every entry to an evidence folder outside the state directory (docs/manual/restart.md, "A log set aside in quarantine") and resume.`, resumePath, resumePath, resumePath, resumePath)
}

// quarantineUnreadableWayOn is the way on from an IRA resume refused because
// the quarantine folder is not a plain folder that can be listed: nothing is
// moved (docs/manual/restart.md, "A log set aside in quarantine", step 1).
func quarantineUnreadableWayOn(resumePath string) string {
	return fmt.Sprintf(`Stop for a person and keep every log unchanged; move nothing until the quarantine folder is a plain folder that can be listed (docs/manual/restart.md, "A log set aside in quarantine", step 1). Never resume %s before then.`, resumePath)
}

// beforeSetAsideOpen runs between classifySetAside's Lstat of a quarantine
// entry and its open, and afterSetAsideOpen between the open and the check
// of the handle. They are the seams a test swaps the entry through: for a
// FIFO or a link after the Lstat has passed it, so the open's own guards (no
// link followed, no blocking) are seen to hold, and back to a regular file
// after the open, so the check is seen to be made on the handle, not again
// by name. Production leaves both no-ops.
var (
	beforeSetAsideOpen = func(path string) {}
	afterSetAsideOpen  = func(path string) {}
)

// classifySetAside reads the start of the quarantine entry at path against
// resumed. It opens only a regular file: Lstat first, so a link, folder or
// special file is never opened, then an open that follows no link and never
// blocks, checked on the handle, so the entry checked is the entry read.
// The read is bounded to resumed's committed entry count plus one, in
// groups: a deliberate over-bound, never less than resumed's group count
// plus one, so an entry no longer than resumed is read whole and its clean
// stop's mark, a torn tail and any damage after its committed part are seen.
func classifySetAside(path string, resumed journal.Recovery) (class setAsideClass, cause string) {
	if info, err := os.Lstat(path); err != nil {
		return setAsideUnproven, err.Error()
	} else if !info.Mode().IsRegular() {
		return setAsideUnproven, "not a regular file, not opened"
	}
	beforeSetAsideOpen(path)
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- an entry of the quarantine folder of the directory the operator names with -log.
	if err != nil {
		return setAsideUnproven, err.Error()
	}
	defer func() { _ = file.Close() }()
	afterSetAsideOpen(path)
	if info, err := file.Stat(); err != nil {
		return setAsideUnproven, err.Error()
	} else if !info.Mode().IsRegular() {
		return setAsideUnproven, "not a regular file, not read"
	}
	var repeated *journal.RepeatedKeyError
	rec, err := journal.RecoverLogStart(file, len(resumed.Entries)+1)
	if err != nil {
		if errors.As(err, &repeated) {
			return setAsideRepeats, err.Error()
		}
		if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
			return setAsideUnproven, seekErr.Error()
		}
		start, startErr := journal.RecoverLogStart(file, 1)
		switch {
		case errors.As(startErr, &repeated):
			return setAsideRepeats, startErr.Error()
		case startErr == nil && restart.OfStart(resumed, start):
			return setAsideContinues, err.Error()
		}
		return setAsideUnproven, err.Error()
	}
	switch {
	case !restart.OfStart(resumed, rec):
		return setAsideUnproven, "a log of another start"
	case restart.ContinuesStart(resumed, rec):
		return setAsideContinues, ""
	}
	return setAsideWithin, ""
}
