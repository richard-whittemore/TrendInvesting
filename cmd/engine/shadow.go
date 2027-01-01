package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
	"golang.org/x/sys/unix"
)

// shadowReplayCommand is the subcommand that re-decides copied durable logs
// with this build (docs/manual/shadow-replay.md):
//
//	engine shadow-replay [-expected <declarations.json>] [-repo <candidate tree>] <durable log or folder of them>...
const shadowReplayCommand = "shadow-replay"

// shadowCandidate is the handler the replay re-decides with: the one this
// build composes for the log's configuration. It is the one seam a test
// changes a decision through, since the build under test decides as it was
// built.
var shadowCandidate = func(c composition) replay.Handler { return c.handler }

// shadowReplay is `engine shadow-replay`: this build, the candidate,
// re-decides every recorded session of each copied durable log from the
// log's inputs alone, composed as `engine` composes a run, and compares each
// decision record with the one production recorded (internal/shadow). It
// passes only when every record matches, or differs as a declaration made
// in advance expects; a log that is missing, damaged or cut inside its
// header fails it (fail closed, AGENTS.md), and a log ending in a torn tail
// is replayed to its last commit, as a resume is (ADR 0027). Only logs
// recorded under the newest rules version a copied log of their strategy
// records decide the result; one recorded under older rules is replayed and
// reported (docs/manual/shadow-replay.md, "Logs recorded under older
// rules"), and a log holding only a valid header is reported as an abandoned
// start, with nothing to compare. It needs no broker, socket or market data, and
// writes nothing: the logs are only read. Everything it prints or returns is
// masked, since production logs name the broker accounts
// (docs/live-trading/lessons-2026-10.md, L12).
func shadowReplay(ctx context.Context, args []string, out io.Writer, build string) error {
	err := runShadowReplay(ctx, args, out, build)
	if err != nil {
		return errors.New(shadow.MaskService(err.Error()))
	}
	return nil
}

func runShadowReplay(ctx context.Context, args []string, out io.Writer, build string) error {
	flags := flag.NewFlagSet("engine "+shadowReplayCommand, flag.ContinueOnError)
	// The flag package's own messages quote what was typed, which may be an
	// account ID, so they are masked like every other line.
	var usage strings.Builder
	flags.SetOutput(&usage)
	expected := flags.String("expected", "", "path of the change's declarations of expected differences, each tied to an ADR or manual section (docs/manual/shadow-replay.md)")
	repo := flags.String("repo", ".", "root of the candidate tree, where each declaration's ADR or manual section must exist")
	parseErr := flags.Parse(args)
	if _, err := io.WriteString(out, shadow.MaskService(usage.String())); err != nil {
		return fmt.Errorf("engine shadow-replay: %w", err)
	}
	if parseErr != nil {
		return parseErr
	}
	if flags.NArg() == 0 {
		return errors.New("engine shadow-replay: name the copied durable logs, or folders holding them, to re-decide")
	}
	declarations, err := readShadowDeclarations(*expected, *repo)
	if err != nil {
		return err
	}
	// Each log is replayed as it is found, so it is opened and checked just
	// after the stat that found it (visitShadowLogs). The reports keep their
	// order: every log that cannot be listed first, then each log replayed.
	var replayed []shadow.LogReport
	reports := visitShadowLogs(flags.Args(), func(log shadowListedLog) {
		replayed = append(replayed, shadowLog(ctx, log, build))
	})
	reports = append(reports, replayed...)
	if err := refuseSharedBoundLogNames(declarations, reports); err != nil {
		return err
	}
	// Only logs recorded under the current rules decide the result, so only
	// their differences are declared (docs/manual/shadow-replay.md, "Logs
	// recorded under older rules"). A declaration naming a log is matched by
	// the log's base name (docs/manual/shadow-replay.md, "Declaring an
	// expected difference").
	shadow.ClassifyRules(reports)
	used := map[int]bool{}
	for i, r := range reports {
		if r.Failure == "" && !r.OlderRules && !r.Abandoned && !r.Undeclarable {
			shadow.Declare(r.Strategy, filepath.Base(r.Name), &reports[i].Run, declarations, used)
		}
	}
	var unused []shadow.Declaration
	for i, d := range declarations {
		if !used[i] {
			unused = append(unused, d)
		}
	}
	pass, err := shadow.WriteReport(shadowReportWriter{ctx, out}, build, reports, unused...)
	if err != nil {
		return fmt.Errorf("engine shadow-replay: %w", err)
	}
	if !pass {
		return errors.New("engine shadow-replay: FAIL: this build does not decide every recorded session as production did; see the report above (docs/manual/shadow-replay.md)")
	}
	return nil
}

// refuseSharedBoundLogNames refuses a replay in which a declaration names a
// log and more than one report has that base name: copies in different
// folders, or the same log named twice. A declaration is bound to its log
// by base name alone, so it could not be held to one of them. A report of a
// folder that cannot be listed is counted by its base name too, which can
// only refuse more (fail closed, AGENTS.md; docs/manual/shadow-replay.md,
// "Declaring an expected difference").
func refuseSharedBoundLogNames(declarations []shadow.Declaration, reports []shadow.LogReport) error {
	named := map[string]int{}
	for _, r := range reports {
		named[filepath.Base(r.Name)]++
	}
	for _, d := range declarations {
		if d.Log != "" && named[d.Log] > 1 {
			return fmt.Errorf("engine shadow-replay: a declaration names the log %q, but %d of the logs given have the base name %q (the same log named twice, as a file and in its folder or in two arguments, or copies in different folders), so it cannot be bound to one of them; name each log once, and replay copies separately or rename one (docs/manual/shadow-replay.md, \"Declaring an expected difference\")", d.Log, named[d.Log], d.Log)
		}
	}
	return nil
}

// shadowReportWriter checks for interruption before the report body and
// again before the verdict. A blocked body write can outlast the replay's
// context (docs/manual/shadow-replay.md, "What can go wrong").
type shadowReportWriter struct {
	ctx context.Context
	out io.Writer
}

func (w shadowReportWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, fmt.Errorf("interrupted before the verdict, so nothing is proved: %w", err)
	}
	return w.out.Write(p)
}

// readShadowDeclarations reads the change's declarations, if any, and
// checks each cites an ADR or manual chapter the candidate tree holds.
func readShadowDeclarations(path, repo string) ([]shadow.Declaration, error) {
	if path == "" {
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("engine shadow-replay: open the declarations: %w", err)
	}
	defer func() { _ = file.Close() }()
	declarations, err := shadow.ReadDeclarations(file)
	if err != nil {
		return nil, fmt.Errorf("engine shadow-replay: %s: %w", path, err)
	}
	for i, d := range declarations {
		cited := filepath.Join(repo, filepath.FromSlash(d.File()))
		text, err := os.ReadFile(cited)
		if err != nil {
			return nil, fmt.Errorf("engine shadow-replay: declaration %d cites %s, which the candidate tree %s does not hold; run from the candidate tree's root, or name it with -repo", i+1, d.Reference, repo)
		}
		if !shadow.Sections(string(text))[d.Section()] {
			return nil, fmt.Errorf("engine shadow-replay: declaration %d cites section %q of %s, which has no heading with that anchor; cite a heading's anchor as GitHub links it", i+1, d.Section(), d.File())
		}
	}
	return declarations, nil
}

// visitShadowLogs expands each argument into the durable logs it names and
// hands each to visit as soon as it is found, in order: a file is one log,
// a folder every entry named *.log in it, hidden ones included, in name
// order. The folder is listed as a literal path, never a pattern, so
// characters such as [ or * in its name cannot omit or swap a log, and each
// log's path is the argument as given plus the entry's name, never lexically
// cleaned, so it opens the folder that was listed even when the argument
// passes a symbolic link before "..". An entry in a folder that is a
// symbolic link, to anything, is reported as a link before anything is
// stat'ed through it (errShadowLogLinked); any other entry that is not a
// regular file (a directory, a named pipe that would block the reader), and
// an argument that is neither a folder nor a regular file (a named pipe, a
// device), is reported as a log that cannot be replayed. This is the
// fail-closed rule (AGENTS.md rule 5; the shadow-replay manual, "Running
// it"): an argument that cannot be read, a folder that cannot be listed or
// holds no log, and such an entry are reported, never skipped, and
// returned. Each regular file is stat'ed just before visit is called with
// it, and visit opens it (openShadowLog, which takes the log's identity from
// the open file), reads it and closes it before the next log is stat'ed, so
// no log waits between the stat that found it and its open while another is
// replayed, and at most one log is open at a time, besides the one folder it
// was listed from, held open until its logs are read (listShadowFolder).
func visitShadowLogs(args []string, visit func(shadowListedLog)) []shadow.LogReport {
	var failures []shadow.LogReport
	for _, arg := range args {
		info, err := os.Stat(arg)
		if err != nil {
			failures = append(failures, shadow.LogReport{Name: arg, Missing: os.IsNotExist(err), Failure: fmt.Sprintf("the log cannot be read: %v", err)})
			continue
		}
		if !info.IsDir() {
			if !info.Mode().IsRegular() {
				failures = append(failures, shadow.LogReport{Name: arg, Failure: "the log is not a regular file"})
				continue
			}
			visit(shadowListedLog{path: arg, info: info})
			continue
		}
		failures = append(failures, visitShadowFolder(arg, info, visit)...)
	}
	return failures
}

// visitShadowFolder lists the folder arg, which was found to be the folder
// info when its argument was stat'ed, and hands each of its logs to visit
// in name order, as visitShadowLogs describes, returning the failures. It
// holds the folder open while the logs are read and closes it on every way
// out, a test hook that never returns included, so no descriptor outlives
// the visit of its folder.
func visitShadowFolder(arg string, info os.FileInfo, visit func(shadowListedLog)) []shadow.LogReport {
	folder, entries, err := listShadowFolder(arg, info)
	if err != nil {
		return []shadow.LogReport{{Name: arg, Failure: fmt.Sprintf("the folder cannot be read: %v", err)}}
	}
	defer func() { _ = folder.Close() }()
	var failures []shadow.LogReport
	prefix := arg
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	var names []string
	linked := map[string]bool{}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".log") {
			names = append(names, entry.Name())
			linked[entry.Name()] = entry.Type()&os.ModeSymlink != 0
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		failures = append(failures, shadow.LogReport{Name: arg, Missing: true, Failure: "the folder holds no durable log (*.log)"})
	}
	for _, name := range names {
		path := prefix + name
		if linked[name] {
			failures = append(failures, shadow.LogReport{Name: path, Failure: errShadowLogLinked.Error()})
			continue
		}
		entryInfo, err := os.Stat(path)
		switch {
		case err != nil:
			failures = append(failures, shadow.LogReport{Name: path, Missing: os.IsNotExist(err), Failure: fmt.Sprintf("the log cannot be read: %v", err)})
		case !entryInfo.Mode().IsRegular():
			failures = append(failures, shadow.LogReport{Name: path, Failure: "the log is not a regular file"})
		default:
			visit(shadowListedLog{path: path, info: entryInfo, name: name, folder: folder})
		}
	}
	return failures
}

// listShadowFolder opens the folder at path, only as a folder and without
// blocking, so a named pipe put at path is refused rather than hanging the
// open, and returns that open folder and its entries. The folder opened must
// be named, the folder the argument was found to be when it was stat'ed
// (os.SameFile, which compares device and inode), so a folder, or a link
// naming it, replaced between that stat and this open is refused, unless
// the file system gives the new folder the old one's inode, when it is
// listed as the folder then at path; its logs are still each checked
// against this open folder, and read again once recovery has read one to
// its listed size, as every log is. The caller
// holds the folder open while its logs are read and closes it after: each
// log is checked against the entry of that name in this open folder
// (shadowLogInFolder), whatever path names the folder by then. The entries
// are read through a second open of path that must be the same folder
// (os.SameFile) and is closed before it returns, since reading entries can
// hold a further descriptor until the folder read is closed; the folder
// held is then one descriptor. On every way out but returning the folder, a
// test hook that never returns included, the folder opened is closed here.
func listShadowFolder(path string, named os.FileInfo) (*os.File, []os.DirEntry, error) {
	held, err := openShadowFolder(path)
	if err != nil {
		return nil, nil, err
	}
	returned := false
	defer func() {
		if !returned {
			_ = held.Close()
		}
	}()
	heldInfo, err := held.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(named, heldInfo) {
		return nil, nil, errors.New("the folder was replaced since it was named; copy the logs again into a folder nothing else changes, name that folder itself, and re-run")
	}
	if shadowFolderOpened != nil {
		shadowFolderOpened(path)
	}
	listing, err := openShadowFolder(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = listing.Close() }()
	listingInfo, err := listing.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(heldInfo, listingInfo) {
		return nil, nil, errors.New("the folder was replaced while it was listed")
	}
	entries, err := listing.ReadDir(-1)
	if err != nil {
		return nil, nil, err
	}
	returned = true
	return held, entries, nil
}

// openShadowFolder opens path only if it is a folder (O_DIRECTORY), and
// without blocking (O_NONBLOCK), so a named pipe is refused at once.
func openShadowFolder(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
}

// shadowLogInFolder reports whether the open log file is the entry name of
// the open folder it was listed from, stat'ed relative to that folder
// (fstatat), so a path through a link pointed at another folder and back
// cannot pass another folder's log as the listed folder's: the file is open
// and holds its inode, and the folder is the one listed.
func shadowLogInFolder(file, folder *os.File, name string) error {
	opened, err := file.Stat()
	if err != nil {
		return fmt.Errorf("the log cannot be read: %w", err)
	}
	openedStat, ok := opened.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("the log's identity cannot be read")
	}
	var inFolder unix.Stat_t
	conn, err := folder.SyscallConn()
	if err != nil {
		return fmt.Errorf("the folder cannot be read: %w", err)
	}
	var statErr error
	if err := conn.Control(func(fd uintptr) { statErr = unix.Fstatat(int(fd), name, &inFolder, unix.AT_SYMLINK_NOFOLLOW) }); err != nil {
		return fmt.Errorf("the folder cannot be read: %w", err)
	}
	switch {
	case statErr == nil && inFolder.Mode&unix.S_IFMT == unix.S_IFLNK:
		return errShadowLogLinked
	case statErr != nil:
		return fmt.Errorf("the log is no longer in the folder listed: %w; copy the logs again into a folder nothing else changes, name that folder itself, and re-run", statErr)
	case inFolder.Dev != openedStat.Dev || inFolder.Ino != openedStat.Ino:
		return errors.New("the log opened is not the folder's: the folder was replaced since it was listed; copy the logs again into a folder nothing else changes, name that folder itself, and re-run")
	}
	return nil
}

// errShadowLogLinked refuses a folder entry that is a symbolic link, at
// the listing and again through the held folder once the log is open: a
// link resolves through paths the replay does not hold, which can be pointed
// at another folder's file for the checks and back, so a linked entry is
// never read (fail closed, AGENTS.md rule 5; the shadow-replay manual,
// "Running it").
var errShadowLogLinked = errors.New("the log is a symbolic link in the folder; copy the log itself into the folder and re-run")

// shadowListedLog is a durable log as visitShadowLogs found it: its path
// and the stat of the regular file found there, which the file opened to
// read it must be (openShadowLog), and the size and modification time it
// must still have when it has been read (readShadowLog). A log listed from a
// folder also carries its entry name and the folder held open since it was
// listed, whose entry of that name the open log must be (shadowLogInFolder).
type shadowListedLog struct {
	path   string
	info   os.FileInfo
	name   string
	folder *os.File
}

// openShadowLog opens the log at path for reading and returns the open file
// only if it is a regular file and the very file at path while it is open:
// the descriptor is stat'ed first, then the path is stat'ed again and the
// two must be the same file (os.SameFile). The open file holds its inode, so
// no other file can be given that inode before the second stat, and a path
// replaced between the open and that stat is refused. The open file must
// also be the file listed there (os.SameFile with listed), which refuses a
// path replaced since it was listed unless the file swapped in reuses the
// listed inode; such a file is then the one at the path when opened, read
// as any log replaced before it is reached. A refused file is closed unread
// (fail closed, AGENTS.md rule 5; the shadow-replay manual, "Running it").
// It opens non-blocking, so a named pipe cannot hang the open before those
// checks; the flag changes nothing in reading a regular file. The log is
// then read only through the file returned, which the caller closes; on
// every other way out, a test hook that never returns included, the file is
// closed here.
func openShadowLog(path string, listed os.FileInfo) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("the log cannot be read: %w", err)
	}
	returned := false
	defer func() {
		if !returned {
			_ = file.Close()
		}
	}()
	info, err := file.Stat()
	switch {
	case err != nil:
		err = fmt.Errorf("the log cannot be read: %w", err)
	case !info.Mode().IsRegular():
		err = errors.New("the log is not a regular file")
	case !os.SameFile(info, listed):
		err = errors.New("the log was replaced since it was listed; copy the logs again and re-run with nothing changing them")
	}
	if err == nil && shadowLogDescriptorChecked != nil {
		shadowLogDescriptorChecked(path)
	}
	if err == nil {
		var atPath os.FileInfo
		atPath, err = os.Stat(path)
		switch {
		case err != nil:
			err = fmt.Errorf("the log cannot be read: %w", err)
		case !os.SameFile(info, atPath):
			err = errors.New("the log was replaced while it was opened; copy the logs again and re-run with nothing changing them")
		}
	}
	if err != nil {
		return nil, err
	}
	returned = true
	return file, nil
}

// shadowLogOpened, when set, is called with a log's path once its file is
// open and checked, before any of it is read, from readShadowLog after the
// file's Close is deferred, so a test failing in it leaves nothing open.
// Only tests set it, to change the logs on disk at that point.
var shadowLogOpened func(path string)

// shadowLogDescriptorChecked, when set, is called with a log's path once its
// open file has been checked, before the path is stat'ed again. Only tests
// set it, to replace the log at its path at that point.
var shadowLogDescriptorChecked func(path string)

// shadowLogPathChecked, when set, is called with a log's path once
// openShadowLog has returned its file, before anything else is checked or
// read. Only tests set it, to change the paths on disk at that point.
var shadowLogPathChecked func(path string)

// shadowFolderOpened, when set, is called with a folder's path once
// listShadowFolder has opened the folder it holds, before the folder is
// opened again to read its entries. Only tests set it, to replace the folder
// at its path at that point.
var shadowFolderOpened func(path string)

// shadowLogRecovered, when set, is called with a log's path once recovery
// has read it, before it is read again and its end is checked. Only tests
// set it, to change the log on disk at that point.
var shadowLogRecovered func(path string)

// shadowLog re-decides one durable log.
func shadowLog(ctx context.Context, log shadowListedLog, build string) shadow.LogReport {
	path := log.path
	report := shadow.LogReport{Name: path}
	var configuration []shadow.Difference
	fail := func(format string, args ...any) shadow.LogReport {
		report.Failure = fmt.Sprintf(format, args...)
		for _, d := range configuration {
			report.Failure += fmt.Sprintf("; configuration input (%s): %s", d.Kind, d.Detail)
		}
		return report
	}
	recovery, err := readShadowLog(log)
	if err != nil {
		// A log gone when it is opened is missing evidence, as when the
		// path itself is absent.
		report.Missing = errors.Is(err, os.ErrNotExist)
		return fail("%v", err)
	}
	// A torn tail is what a crash, or a copy taken while the engine runs,
	// leaves after the last commit: never committed, none of its decisions
	// released. The committed records before it are what a resume trusts
	// (ADR 0027), so they are replayed and the tail is reported.
	report.Torn = recovery.Torn
	// The header names the rules the run was recorded under (ADR 0016), the
	// rules a log is classified by (shadow.ClassifyRules).
	report.RecordedVersion = recovery.Header.StrategyVersion
	// Whether the log holds a run is known before its header is judged: a
	// header-only log that fails below is still no log holding a run.
	report.Abandoned = len(recovery.Entries) == 0
	strategy, rules, _, err := event.DecomposeStrategyVersion(recovery.Header.StrategyVersion)
	if err != nil {
		return fail("its header's strategy version cannot be read: %v", err)
	}
	report.RecordedStrategy, report.RecordedRules = strategy, rules
	// A log holding its header alone is what a start that crashed or was
	// refused before its first record leaves, kept as evidence (ADR 0027,
	// the restart model; approval.go): it decided nothing, so there is
	// nothing to compare, and it is reported as such. A log that is empty,
	// or cut inside its header, was refused above. Only a header naming a
	// strategy in the registry is such a start: one naming any other is
	// refused, as the same log holding records is (ADR 0029, point 2; fail
	// closed, AGENTS.md).
	if report.Abandoned {
		if !isLiveStrategyID(strategy) {
			return fail("its header's strategy %q is %v: this build re-decides only %s (ADR 0029, point 2)",
				strategy, errNotLiveStrategy, strings.Join(liveStrategyIDs(), " or "))
		}
		return report
	}
	first := recovery.Entries[0].Envelope
	if recovery.Entries[0].Kind != journal.KindInput || !isLiveConfigurationType(first.Type) {
		return fail("it does not open with a live strategy's configuration input (%s), so it is not a run of %s this build can re-decide (ADR 0029, point 2)",
			strings.Join(liveConfigurationTypes(), " or "), strings.Join(liveStrategyIDs(), " or "))
	}
	// The account is read before anything that can refuse the configuration,
	// so a log this build cannot replay still counts its account in the
	// per-account check (shadow.WriteReport).
	report.Strategy, report.Account = strategy, recordedAccount(first)
	// A log is classified by its header's strategy and re-decided as its
	// configuration's, so the two must agree (fail closed, AGENTS.md). One
	// that cannot show they do is classified under neither: with no rules
	// recorded in the report it is never an older-rules log
	// (shadow.ClassifyRules), so its refusal always decides the result.
	id, err := recordedStrategyID(first)
	if err == nil && id != strategy {
		err = fmt.Errorf("its header records strategy %q, but its configuration names strategy_id %q, so it is not a run the engine recorded", strategy, id)
	}
	// Every committed record the replay compares or takes a version from
	// must carry the header's identity (ADR 0016), checked before the
	// configuration's recorded version is copied onto the composed one
	// below. One that does not is classified under no rules, like a
	// mismatched header, so it fails the replay beside any other log.
	if err == nil {
		err = shadow.CheckRecordedIdentity(recovery)
	}
	if err != nil {
		report.RecordedStrategy, report.RecordedRules = "", ""
		return fail("%v", err)
	}
	// The strategy is the registry entry the recorded strategy_id names, as
	// at start (compose; ADR 0029, point 2): an id the registry does not
	// hold is refused, with no fallback strategy.
	recorded, err := recordedLiveStrategy(id, first.Type)
	if err != nil {
		return fail("%v", err)
	}
	// The configuration is read back as recorded, with no load-time default
	// applied: replay never applies the new-load default (ADR 0026,
	// amendment of 2026-10-31).
	comp, err := recorded.composeRecorded(path, first.Payload, build, first.EventTime.UTC())
	if err != nil {
		return fail("%v", err)
	}
	// The configuration supplies the strategy ID (ADR 0016), even when
	// this build composes newer rules than the log records.
	// The composed version is checked before any early stop below, so a
	// configuration hashed differently cannot skip it (ADR 0016).
	candidateID, candidateRules, err := shadow.CheckComposedVersion(comp.strategyVersion)
	if err != nil {
		report.IdentityRefused = true
		return fail("%v", err)
	}
	if candidateID != id || comp.strategyID != id {
		report.IdentityRefused = true
		return fail("the candidate composed strategy_id %q and version %q for a configuration naming strategy_id %q", comp.strategyID, comp.strategyVersion, id)
	}
	report.Strategy, report.Account, report.Mode = comp.strategyID, comp.accountID, comp.mode
	report.CandidateVersion = comp.strategyVersion

	// The configuration input the candidate composes is compared like a
	// decision: a build that reads the configuration differently starts a
	// different run (ADR 0016).
	addConfiguration := func(kind, detail string) {
		configuration = append(configuration, shadow.Difference{
			Kind: kind, Session: shadow.SessionOf(first.EventTime), Record: 1, Input: first.ID, InputType: first.Type,
			Type: first.Type, ID: first.ID, Detail: detail,
		})
	}
	composed := comp.configEnvelope
	if detail := shadow.IdentityDifference(candidateID, candidateRules, composed.StrategyVersion); detail != "" {
		// Approval setup or replay can fail before differences are reported.
		// The identity still fails even an older log (ADR 0016).
		report.IdentityRefused = true
		addConfiguration(shadow.KindIdentity, detail)
	}
	composed.StrategyVersion = first.StrategyVersion
	if detail := shadow.FirstDifference(first, composed); detail != "" {
		addConfiguration(shadow.KindConfiguration, detail)
	}
	// A run is identified by its configuration hash (ADR 0016), so a build
	// that hashes the recorded configuration differently cannot re-decide
	// it at all. That is never declarable: the configuration kind covers
	// only a configuration input read differently under the same hash
	// (docs/manual/shadow-replay.md, "What can go wrong").
	if comp.configurationHash != recovery.Header.ConfigurationHash {
		report.Undeclarable = true
		report.Run = shadow.Run{Records: len(recovery.Entries), Differences: configuration,
			Stopped: fmt.Sprintf("this build hashes the recorded configuration as %s, and the run was recorded under %s, so it cannot re-decide the run", comp.configurationHash, recovery.Header.ConfigurationHash)}
		return report
	}
	// A run started with the owner's approval decided nothing before it; the
	// candidate is told to wait for it as the engine was (armApproval).
	if len(recovery.Entries) > 1 && recovery.Entries[1].Kind == journal.KindInput && recovery.Entries[1].Envelope.Type == event.OperatorRunApprovedEventType {
		if err := armApproval(comp.handler, &event.OperatorRunApprovedPayload{}); err != nil {
			return fail("%v", err)
		}
	}
	run, err := shadow.Replay(ctx, recovery, shadowCandidate(comp), comp.strategyVersion)
	if err != nil {
		report.IdentityRefused = report.IdentityRefused || errors.Is(err, shadow.ErrComposedIdentity)
		return fail("%v", err)
	}
	run.Differences = append(configuration, run.Differences...)
	report.Run = run
	return report
}

// isLiveStrategyID reports whether id is the id of a strategy in the
// registry (ADR 0029, point 2). An id it does not hold has no fallback
// strategy: the caller refuses it.
func isLiveStrategyID(id string) bool {
	for _, s := range liveStrategies {
		if s.id == id {
			return true
		}
	}
	return false
}

// isLiveConfigurationType reports whether eventType is the configuration
// input type of a strategy in the registry.
func isLiveConfigurationType(eventType string) bool {
	for _, s := range liveStrategies {
		if s.configurationType == eventType {
			return true
		}
	}
	return false
}

// liveConfigurationTypes lists the registry's configuration input types,
// each once, in registry order: the types a durable log may open with.
func liveConfigurationTypes() []string {
	var types []string
	seen := map[string]bool{}
	for _, s := range liveStrategies {
		if !seen[s.configurationType] {
			seen[s.configurationType] = true
			types = append(types, s.configurationType)
		}
	}
	return types
}

// recordedAccount is the account_id a recorded configuration input names,
// read without decoding the rest, which this build may no longer read. It is
// empty when the input names none that can be read; under older rules that
// fails the replay (shadow.WriteReport), never drops the account.
func recordedAccount(configuration event.Envelope) string {
	var named struct {
		AccountID string `json:"account_id"`
	}
	if err := json.Unmarshal(configuration.Payload, &named); err != nil {
		return ""
	}
	return named.AccountID
}

// recordedStrategyID is the strategy_id a recorded configuration input
// names.
func recordedStrategyID(configuration event.Envelope) (string, error) {
	var kind configurationKind
	if err := json.Unmarshal(configuration.Payload, &kind); err != nil {
		return "", fmt.Errorf("its configuration's strategy_id cannot be read: %w", err)
	}
	return kind.StrategyID, nil
}

// recordedLiveStrategy is the registry entry id names, the strategy_id of a
// recorded configuration input of configurationType (ADR 0029, point 2). An
// id the registry does not hold, or a configuration input of another
// strategy's type, is refused (fail closed, AGENTS.md).
func recordedLiveStrategy(id, configurationType string) (liveStrategy, error) {
	for _, s := range liveStrategies {
		if s.id != id {
			continue
		}
		if s.configurationType != configurationType {
			return liveStrategy{}, fmt.Errorf("its configuration names strategy_id %q, whose configuration input is %s, but it opens with %s", id, s.configurationType, configurationType)
		}
		return s, nil
	}
	return liveStrategy{}, fmt.Errorf("its configuration's strategy_id %q is %w: this build re-decides only %s (ADR 0029, point 2)",
		id, errNotLiveStrategy, strings.Join(liveStrategyIDs(), " or "))
}

// countingReader counts the bytes its reader returns, which readShadowLog
// checks against the size a log was listed with.
type countingReader struct {
	r    io.Reader
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

// readShadowLog reads a copied durable log under ADR 0027's recovery rule,
// never opening it for writing, through the one file openShadowLog checked,
// and closes it before returning, so a replay holds one log open at a time.
// A damaged log is refused whole (ADR 0027 §5); a torn tail is reported to
// the caller. A log listed from a folder is refused unread unless, once it
// is open, it is the entry of its name in the folder held open since the
// listing (shadowLogInFolder), never a link, so a link pointed at another
// folder after the listing, whether left there or pointed back, cannot
// substitute that folder's logs. A log whose size or modification time,
// read from the open file once it has been read, differs from those it was
// listed with, or of which recovery read fewer or more bytes than that
// size, is refused whatever recovery made of it: a log cut in place to an
// earlier commit reads as a whole shorter run, and would otherwise pass with
// committed sessions lost (fail closed, AGENTS.md rule 5; the shadow-replay
// manual, "Running it"). A log recovery read whole is read a second time from
// the same open file (sameBytesAgain) and refused unless that read holds the
// same bytes, so a log cut, grown back with zeros that read as a torn tail
// and restored before the second read is refused too. A change that neither
// read saw passes if the size and modification time are put back by the
// final check: the shadow-replay manual, "Running it", states this limit.
func readShadowLog(log shadowListedLog) (journal.Recovery, error) {
	file, err := openShadowLog(log.path, log.info)
	if err != nil {
		return journal.Recovery{}, err
	}
	defer func() { _ = file.Close() }()
	if shadowLogPathChecked != nil {
		shadowLogPathChecked(log.path)
	}
	if log.folder != nil {
		if err := shadowLogInFolder(file, log.folder, log.name); err != nil {
			return journal.Recovery{}, err
		}
	}
	if shadowLogOpened != nil {
		shadowLogOpened(log.path)
	}
	read := sha256.New()
	counted := &countingReader{r: io.TeeReader(file, read)}
	reader := &faultRecordingReader{r: counted}
	recovery, err := journal.RecoverLog(reader)
	if shadowLogRecovered != nil {
		shadowLogRecovered(log.path)
	}
	// Only a log recovery read whole, to its listed size, is read again; a
	// recovery that failed is never read again, so it is refused as it
	// failed unless its size or modification time also changed.
	var again error
	if err == nil && counted.read == log.info.Size() {
		again = sameBytesAgain(file, log.info.Size(), read.Sum(nil))
	}
	ended, statErr := file.Stat()
	switch {
	case statErr != nil:
		return journal.Recovery{}, fmt.Errorf("the log cannot be read: %w", statErr)
	case ended.Size() != log.info.Size() || !ended.ModTime().Equal(log.info.ModTime()):
		return journal.Recovery{}, fmt.Errorf("the log changed while it was read (listed at %d byte(s), %d byte(s) when read); copy the logs again and re-run with nothing changing them", log.info.Size(), ended.Size())
	case err == nil && counted.read != log.info.Size():
		// A log cut while it is read and restored, size and modification
		// time included, before its end is checked reads as a whole shorter
		// run; recovery reads a sound log to its end, so the bytes read
		// must be the size listed.
		return journal.Recovery{}, fmt.Errorf("the log changed while it was read (listed at %d byte(s), %d byte(s) read); copy the logs again and re-run with nothing changing them", log.info.Size(), counted.read)
	case again != nil:
		return journal.Recovery{}, again
	}
	var damage *journal.LogDamageError
	switch {
	case err == nil:
		return recovery, nil
	case reader.fault != nil:
		return journal.Recovery{}, fmt.Errorf("the log cannot be read: %w", reader.fault)
	case errors.As(err, &damage):
		return journal.Recovery{}, fmt.Errorf("it is damaged, not as a crash leaves a log: %w; copy it again from the server as the engine wrote it, never edited", err)
	}
	return journal.Recovery{}, fmt.Errorf("it is not a readable durable log: %w", err)
}

// sameBytesAgain reads the first size bytes of r a second time, from offset
// 0 and never past size, and refuses them unless their SHA-256 digest is
// want, the digest of the bytes recovery read. On a log's open file this is
// a positioned read of the same descriptor, with no reopen or seek, so a log
// changed while recovery read it and put back before this read, or changed
// after recovery and kept for it, is refused (fail closed, AGENTS.md rule 5;
// the shadow-replay manual, "Running it"). Growth past size is left to the
// final check of the log's size.
func sameBytesAgain(r io.ReaderAt, size int64, want []byte) error {
	digest := sha256.New()
	n, err := io.Copy(digest, io.NewSectionReader(r, 0, size))
	switch {
	case err != nil:
		return fmt.Errorf("the log cannot be read: %w", err)
	case n < size:
		return fmt.Errorf("the log changed while it was read (listed at %d byte(s), %d byte(s) read again); copy the logs again and re-run with nothing changing them", size, n)
	case !bytes.Equal(digest.Sum(nil), want):
		return errors.New("the log changed while it was read (its bytes differ when read again); copy the logs again and re-run with nothing changing them")
	}
	return nil
}
