package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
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
// is replayed to its last commit, as a resume is (ADR 0027). It needs no broker, socket or market data, and
// writes nothing: the logs are only read. Everything it prints or returns is
// masked, since production logs name the broker accounts
// (docs/live-trading/lessons-2026-10.md, L12).
func shadowReplay(ctx context.Context, args []string, out io.Writer, build string) error {
	err := runShadowReplay(ctx, args, out, build)
	if err != nil {
		return errors.New(shadow.Mask(err.Error()))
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
	if _, err := io.WriteString(out, shadow.Mask(usage.String())); err != nil {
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
	paths, reports := shadowLogPaths(flags.Args())
	used := map[int]bool{}
	for _, path := range paths {
		reports = append(reports, shadowLog(ctx, path, build, declarations, used))
	}
	var unused []shadow.Declaration
	for i, d := range declarations {
		if !used[i] {
			unused = append(unused, d)
		}
	}
	pass, err := shadow.WriteReport(out, build, reports, unused...)
	if err != nil {
		return fmt.Errorf("engine shadow-replay: %w", err)
	}
	if !pass {
		return errors.New("engine shadow-replay: FAIL: this build does not decide every recorded session as production did; see the report above (docs/manual/shadow-replay.md)")
	}
	return nil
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

// shadowLogPaths expands each argument into the durable logs it names: a
// file is one log, a folder every *.log file in it, in name order. An
// argument that cannot be read, or a folder holding no log, is reported as
// a log that cannot be replayed, never skipped.
func shadowLogPaths(args []string) ([]string, []shadow.LogReport) {
	var paths []string
	var failures []shadow.LogReport
	for _, arg := range args {
		info, err := os.Stat(arg)
		if err != nil {
			failures = append(failures, shadow.LogReport{Name: arg, Failure: fmt.Sprintf("the log cannot be read: %v", err)})
			continue
		}
		if !info.IsDir() {
			paths = append(paths, arg)
			continue
		}
		matches, err := filepath.Glob(filepath.Join(arg, "*.log"))
		if err != nil {
			failures = append(failures, shadow.LogReport{Name: arg, Failure: fmt.Sprintf("the folder cannot be read: %v", err)})
			continue
		}
		sort.Strings(matches)
		if len(matches) == 0 {
			failures = append(failures, shadow.LogReport{Name: arg, Failure: "the folder holds no durable log (*.log)"})
		}
		paths = append(paths, matches...)
	}
	return paths, failures
}

// shadowLog re-decides one durable log.
func shadowLog(ctx context.Context, path, build string, declarations []shadow.Declaration, used map[int]bool) shadow.LogReport {
	report := shadow.LogReport{Name: path}
	fail := func(format string, args ...any) shadow.LogReport {
		report.Failure = fmt.Sprintf(format, args...)
		return report
	}
	recovery, err := readShadowLog(path)
	if err != nil {
		return fail("%v", err)
	}
	// A torn tail is what a crash, or a copy taken while the engine runs,
	// leaves after the last commit: never committed, none of its decisions
	// released. The committed records before it are what a resume trusts
	// (ADR 0027), so they are replayed and the tail is reported.
	report.Torn = recovery.Torn
	if len(recovery.Entries) == 0 {
		return fail("the durable log commits no record, so it holds no run; a log is never read as one with no sessions")
	}
	first := recovery.Entries[0].Envelope
	if recovery.Entries[0].Kind != journal.KindInput || first.Type != event.TargetWeightConfigurationEventType {
		return fail("it does not open with a target-weight configuration input, so it is not a Boost or Momentum run this build can re-decide (ADR 0026; ADR 0029)")
	}
	// The configuration is read back as recorded, with no load-time default
	// applied: replay never applies the new-load default (ADR 0026,
	// amendment of 2026-10-31).
	cfg, err := decodeTargetWeight(path, first.Payload)
	if err != nil {
		return fail("%v", err)
	}
	comp, err := composeTargetWeightConfiguration(path, cfg, build, first.EventTime.UTC())
	if err != nil {
		return fail("%v", err)
	}
	report.Strategy, report.Account, report.Mode = comp.strategyID, comp.accountID, comp.mode
	report.RecordedVersion, report.CandidateVersion = recovery.Header.StrategyVersion, comp.strategyVersion

	// The configuration input the candidate composes is compared like a
	// decision: a build that reads the configuration differently starts a
	// different run (ADR 0016).
	var configuration []shadow.Difference
	composed := comp.configEnvelope
	composed.StrategyVersion = first.StrategyVersion
	if detail := shadow.FirstDifference(first, composed); detail != "" {
		configuration = append(configuration, shadow.Difference{
			Kind: shadow.KindConfiguration, Session: shadow.SessionOf(first.EventTime), Record: 1, Input: first.ID, InputType: first.Type,
			Type: first.Type, ID: first.ID, Detail: detail,
		})
	}
	if comp.configurationHash != recovery.Header.ConfigurationHash {
		run := shadow.Run{Records: len(recovery.Entries), Differences: configuration,
			Stopped: fmt.Sprintf("this build hashes the recorded configuration as %s, and the run was recorded under %s, so it cannot re-decide the run", comp.configurationHash, recovery.Header.ConfigurationHash)}
		shadow.Declare(comp.strategyID, &run, declarations, used)
		report.Run = run
		return report
	}
	// A run started with the owner's approval decided nothing before it; the
	// candidate is told to wait for it as the engine was (armApproval).
	if len(recovery.Entries) > 1 && recovery.Entries[1].Kind == journal.KindInput && recovery.Entries[1].Envelope.Type == event.OperatorRunApprovedEventType {
		if err := armApproval(comp.handler, &event.OperatorRunApprovedPayload{}); err != nil {
			return fail("%v", err)
		}
	}
	run, err := shadow.Replay(ctx, recovery, shadowCandidate(comp))
	if err != nil {
		return fail("%v", err)
	}
	run.Differences = append(configuration, run.Differences...)
	shadow.Declare(comp.strategyID, &run, declarations, used)
	report.Run = run
	return report
}

// readShadowLog reads a copied durable log under ADR 0027's recovery rule,
// never opening it for writing. A damaged log is refused whole (ADR 0027
// §5); a torn tail is reported to the caller.
func readShadowLog(path string) (journal.Recovery, error) {
	file, err := os.Open(path)
	if err != nil {
		return journal.Recovery{}, fmt.Errorf("the log cannot be read: %w", err)
	}
	defer func() { _ = file.Close() }()
	reader := &faultRecordingReader{r: file}
	recovery, err := journal.RecoverLog(reader)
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
