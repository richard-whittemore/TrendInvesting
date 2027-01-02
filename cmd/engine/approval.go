package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// durableLogSuffix names a durable log in an engine's log directory. A run
// is recorded there as <name>.log, so any such file is an earlier run.
const durableLogSuffix = ".log"

// The restart model (owner decision 2026-10-16): this file finds, orders
// and reads the logs, and decides which refusal each case gets. The rules an
// approval is checked against, the latch and the incident in force, live in
// internal/restart (CheckApprovedLatch, CheckIncidentInForce) and are not
// restated here. A crash resumes from the durable log with -resume (ADR
// 0027), and -resume must name the latest log in the directory of -log;
// every other restart is a fresh run, which decides nothing until the
// owner's -approval, a file holding an operator.run.approved payload naming
// the latest earlier log and its final record hash, is recorded as its input.
//
// A run stopped cleanly leaves a mark at the end of its log (ADR 0027,
// amended 2026-12-15). It did not crash, so it is never resumed, whatever
// the mode or the approval, and no refusal here suggests resuming it
// (stoppedRefusal).
//
// A log holding nothing past its configuration decided nothing and records
// no state, so the state an approval of it is checked against is the latest
// earlier log holding more (stateBefore); the approval still names the
// latest log and its final record hash.
//
// A resume creates its new log, then copies the old log's committed groups
// into it one by one, the configuration first (ADR 0027 §6), so a resume
// refused for divergence, or a crash before or during the copy, leaves a
// newer log whose committed records are a prefix of the old one's under the
// same header: the configuration only, or more. Such a log is an abandoned
// attempt, not a run: it ends in a cut-down copy of the old run's state, so
// it is never the latest log and never the run before a start (runsByAge);
// it stays in the directory as evidence (ADR 0018). It is attributed to the
// newest log it is a prefix of, the one it copied. A fresh run never opens
// with the configuration input an earlier log opens with, so a fresh run cut
// short after its configuration is never mistaken for one
// (freshRunApproval).
//
// A run creates its log, header first, before it commits its first record,
// so a fresh run that crashes in that window, like a resume that crashes
// before its first copy, leaves a log holding no committed record. Nothing
// in it tells the two apart, and it holds nothing to resume, so it is an
// abandoned start: never a run, never the source of an abandoned attempt,
// and a resume of it is refused (checkResumesLatest); the fresh run is
// started again, or, if the latest run crashed, that run is resumed.
//
// A fresh run records its configuration, then its approval, one input at a
// time, so a crash between the two leaves a log holding nothing past its
// configuration. Resuming that log alone would start from no latch and no
// incident, losing the approved state in force, so it resumes only with
// -approval, checked against the run before it as a fresh run's is, and
// recorded as its second input. A crash of that resume in the same window
// leaves a copy of that log, an abandoned attempt (runsByAge), so the same
// log is resumed again with the same approval; the run before it is the
// latest run that is not an attempt at the same start (runBeforeStart), and
// a fresh run never repeats the start of an earlier log (ADR 0027, the
// restart model).
//
// Every *.log in the root of the directory of -log is read; a log whose
// content the engine cannot recover (ADR 0027 §5) refuses every start until
// the operator moves it, unchanged, into the directory's quarantine folder,
// which this search for the latest run never reads; a -resume reads the
// start of each entry there only to refuse (refuseSetAsideContinuation)
// (ADR 0018: evidence is never edited or deleted). A log the engine cannot open or read, for its permissions or a
// disk fault, refuses every start too. Three cases are told apart
// (readFault): a permission fault, where the fix is the file's owner or mode;
// a disk fault on a log that is or may be the latest run, where the fix is
// the disk and the log is never set aside while the disk may yet be fixed,
// for it may be the intact crashed run, and a disk written off is given up by
// the runbook's give-up steps; and a disk fault on a superseded log, which is set aside only after
// the runbook's journal check shows a later run superseded it.
//
// freshRunApproval applies these rules to one invocation and returns the
// approval to record, or nil when none is needed: a resume of a log
// whose start is complete; a dry run's first run in the directory given
// none; or a dry-run resume, given none, of a first run cut short before
// its approval was recorded, with no earlier run before it (a paper or live
// first run needs the first run's approval, and a dry run the IBKR adapter
// feeds halts without its starting book, docs/runbooks/first-dry-run-day.md,
// step 2). It runs
// before this process creates its log, so a refused start leaves nothing
// new behind.
func freshRunApproval(opts options, comp composition) (*event.OperatorRunApprovedPayload, error) {
	if opts.resumePath != "" {
		return resumeApproval(opts, comp)
	}
	dir, _ := journal.SplitAsSpelled(opts.logPath)
	latest, found, err := latestLog(opts)
	if err != nil {
		return nil, err
	}
	if latest == "" {
		return firstRunApproval(opts, comp, dir)
	}
	if opts.approvalPath == "" {
		after := "after a crash, -resume that log instead"
		if found.LatestStopped {
			after = "that run was stopped cleanly, so it is not resumed"
		}
		return nil, fmt.Errorf("engine: %s already holds an earlier run's durable log, %s, so this is a fresh run, and a fresh run decides nothing until the owner's approval is recorded: pass -approval with an operator.run.approved file naming %s and its final record hash (docs/runbooks/durable-log.md, \"Restarting an engine\"); %s",
			dir, latest, latest, after)
	}
	approval, err := checkApproval(opts, comp, dir, latest)
	if err != nil {
		return nil, err
	}
	prefix, _ := filepath.Split(opts.logPath)
	previous, err := recoverLogFile(prefix + latest)
	if err != nil {
		return nil, err
	}
	if restart.AttemptAtStart(previous, logHeader(comp), comp.configEnvelope) {
		return nil, fmt.Errorf("engine: %s holds nothing past its configuration, and this run's configuration input is the one it opens with, so a crash of this run before its approval was recorded would leave a log no resume could tell from another attempt at that same start: resume %s with -resume, or declare a new start with -as-of (ADR 0027, the restart model)",
			latest, latest)
	}
	if earlier, err := logOpeningWith(opts, comp); err != nil || earlier != "" {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("engine: %s opens with this run's configuration input, so a crash of this run before its approval was recorded would leave a log no resume could tell from a resume of %s abandoned after its configuration (ADR 0027 §6): declare a new start with -as-of (ADR 0027, the restart model)",
			earlier, earlier)
	}
	return approval, nil
}

// reachesAccount reports whether a run of mode can reach a broker account
// whose holdings it must not adopt unchecked: paper and live. Its first run
// is approved with the starting book (firstRunApproval).
func reachesAccount(mode string) bool { return mode == modePaper || mode == modeLive }

// firstRunApprovalCommand names the command for the configured strategy.
// The operator defaults to Boost, so an IRA must name Momentum explicitly
// (docs/manual/operator.md, "An account's first run", and ADR 0027,
// "Note (2026-10-28): an IRA's approval states its rebalance in progress").
func firstRunApprovalCommand(strategyID string) string {
	command := "operator approve -first-run"
	if strategyID == event.TargetWeightStrategyMomentum {
		command += " -strategy momentum"
	}
	return command
}

// firstRunRunbook names the runbook that writes that approval: Boost's
// first paper order, or the IRA's first dry-run day, step I-2
// (docs/runbooks/first-dry-run-day.md, "I-2. Approve the IRA's first run
// with its starting book").
func firstRunRunbook(strategyID string) string {
	if strategyID == event.TargetWeightStrategyMomentum {
		return "docs/runbooks/first-dry-run-day.md, step I-2"
	}
	return "docs/runbooks/first-paper-order.md"
}

// firstRunApproval returns the approval a first run in dir records: a first
// run's approval stating the starting book, the owner-confirmed holdings and
// cash the IBKR adapter compares the run's first reading after a close with,
// so IBKR's book is never adopted unchecked (ADR 0019 and ADR 0027, amended
// 2026-10-18). A paper or live first run needs one; any other first run may
// state one; a fresh run's approval, which names an earlier run, is refused.
func firstRunApproval(opts options, comp composition, dir string) (*event.OperatorRunApprovedPayload, error) {
	if opts.approvalPath == "" {
		if reachesAccount(opts.mode) {
			return nil, fmt.Errorf("engine: %s holds no earlier run, so this is the account's first run, and a first %s run decides nothing until the owner's approval states the starting book, the holdings and cash checked in IBKR that the adapter compares its first reading with: pass -approval with the file `%s` writes (%s)",
				dir, opts.mode, firstRunApprovalCommand(comp.strategyID), firstRunRunbook(comp.strategyID))
		}
		return nil, nil
	}
	approval, err := readApproval(opts.approvalPath)
	if err != nil {
		return nil, err
	}
	if !approval.FirstRun() {
		return nil, fmt.Errorf("engine: the approval in %s names an earlier run, %q, but %s holds no earlier run's durable log (*%s): this is a first run, approved with the starting book and no previous log (`%s`)",
			opts.approvalPath, approval.PreviousLog, dir, durableLogSuffix, firstRunApprovalCommand(comp.strategyID))
	}
	if err := checkApprovalFor(opts.approvalPath, comp, approval, true); err != nil {
		return nil, err
	}
	return &approval, nil
}

// logOpeningWith returns the name of a log in the directory of -log,
// abandoned attempts included, recorded under this composition's header
// and opening with its configuration input, or "" when there is none.
func logOpeningWith(opts options, comp composition) (string, error) {
	names, recovered, err := readLogs(opts)
	if err != nil {
		return "", err
	}
	for i, name := range names {
		if restart.OpensWith(recovered[i], logHeader(comp), comp.configEnvelope) {
			return name, nil
		}
	}
	return "", nil
}

// runBeforeStart returns the run a resume of resumed, a log cut short in
// its start, must treat as the one before that start: the latest other log
// in dir that is not itself an attempt at the same start
// (restart.AttemptAtStart),
// or "" when there is none. A resume of a cut-short start records its
// configuration before its approval, so a crash in that window again leaves
// another such attempt, and the approval that start was given still names
// the run before the first attempt.
func runBeforeStart(opts options, comp composition, resumed string) (string, error) {
	found, err := runsByAge(opts)
	if err != nil {
		return "", err
	}
	prefix, _ := filepath.Split(opts.logPath)
	logs := found.Runs
	for i := len(logs) - 1; i >= 0; i-- {
		if logs[i] == resumed {
			continue
		}
		other, err := recoverLogFile(prefix + logs[i])
		if err != nil {
			return "", err
		}
		if !restart.AttemptAtStart(other, logHeader(comp), comp.configEnvelope) {
			return logs[i], nil
		}
	}
	return "", nil
}

// stoppedRefusal refuses a -resume of a log whose run was stopped cleanly:
// only a crash resumes, and every other restart is a fresh run the owner
// approves. Nothing overrides it (ADR 0027, amended 2026-12-15).
func stoppedRefusal(opts options) error {
	return fmt.Errorf("engine: -resume names %s, whose run was stopped cleanly and did not crash, so it is not resumed (ADR 0027, amended 2026-12-15): start a fresh run with a new -log, a new -as-of and -approval naming this log, written with `operator approve -log %s` (docs/runbooks/durable-log.md, \"Start a fresh run after an earlier one\")",
		opts.resumePath, opts.resumePath)
}

// resumeApproval checks a -resume and returns the approval it records: nil,
// unless the resumed log's start was cut short before its approval was
// recorded.
func resumeApproval(opts options, comp composition) (*event.OperatorRunApprovedPayload, error) {
	if err := checkResumesLatest(opts); err != nil {
		return nil, err
	}
	recovery, err := recoverLogFile(opts.resumePath)
	if err != nil {
		return nil, err
	}
	// These starts can return advice before checkResumable runs. Never
	// recommend another start on an invalid mark (docs/manual/restart.md).
	if recovery.Stopped || restart.CutShort(recovery) {
		if err := refusalStop(recovery.Entries); err != nil {
			return nil, fmt.Errorf("engine: -resume refuses this log: %w", err)
		}
	}
	// Before the checks of the approval and, in run, of the build, the
	// configuration and -as-of, which advise resuming with other settings.
	if recovery.Stopped {
		return nil, stoppedRefusal(opts)
	}
	dir, _ := journal.SplitAsSpelled(opts.logPath)
	before := ""
	if restart.CutShort(recovery) {
		_, resumed := filepath.Split(opts.resumePath)
		if before, err = runBeforeStart(opts, comp, resumed); err != nil {
			return nil, err
		}
	}
	pending := before != ""
	if restart.CutShort(recovery) && !pending && (opts.approvalPath != "" || reachesAccount(opts.mode)) {
		// A first run cut short before its approval was recorded resumes
		// with the approval it was started with, as a fresh run's does.
		return firstRunApproval(opts, comp, dir)
	}
	switch {
	case pending && opts.approvalPath == "":
		return nil, fmt.Errorf("engine: %s holds nothing past its configuration, and %s holds an earlier run, %s, so its start was a fresh run whose approval was never recorded: resume it with -approval naming %s and its final record hash, the approval that run was started with (ADR 0027, the restart model)",
			opts.resumePath, dir, before, before)
	case !pending && opts.approvalPath != "":
		return nil, errors.New("engine: -approval and -resume cannot both be given: a crash resumes from its durable log as it stood, and any other restart is a fresh run started with -approval and no -resume; only a log cut short before its approval was recorded resumes with one")
	case !pending:
		return nil, nil
	}
	return checkApproval(opts, comp, dir, before)
}

// checkApproval reads the approval file and checks it against latest, the
// earlier run it must name, in dir.
func checkApproval(opts options, comp composition, dir, latest string) (*event.OperatorRunApprovedPayload, error) {
	approval, err := readApproval(opts.approvalPath)
	if err != nil {
		return nil, err
	}
	if err := checkApprovalFor(opts.approvalPath, comp, approval, false); err != nil {
		return nil, err
	}
	if approval.FirstRun() {
		return nil, fmt.Errorf("engine: the approval in %s is a first run's, but %s holds an earlier run, %s: approve the latest run, naming it and its final record hash (`operator approve -log`)", opts.approvalPath, dir, latest)
	}
	if approval.PreviousLog != latest {
		return nil, fmt.Errorf("engine: the approval in %s names %s, but the latest earlier run in %s is %s; approve the latest run", opts.approvalPath, approval.PreviousLog, dir, latest)
	}
	// The directory as spelled, separator included (filepath.Split), so the
	// log read is the one listed, never one a cleaned path would name.
	prefix, _ := filepath.Split(opts.logPath)
	recovery, err := recoverLogFile(prefix + latest)
	if err != nil {
		return nil, err
	}
	if !restart.PreviousLogApproved(recovery, approval) {
		return nil, fmt.Errorf("engine: the approval in %s names %s with final record hash %s, but that log's final record hash is %s; the approval must be of the log as it stands",
			opts.approvalPath, latest, approval.PreviousLogFinalHash, recovery.FinalRecordHash)
	}
	// Check even a single record before treating it as a configuration
	// from a cut-short start (docs/manual/restart.md).
	if err := refusalStop(recovery.Entries); err != nil {
		return nil, fmt.Errorf("engine: -approval refuses %s: %w", latest, err)
	}
	state, stateLog := recovery, latest
	if restart.CutShort(recovery) {
		if state, stateLog, err = stateBefore(opts, latest, recovery); err != nil {
			return nil, err
		}
		// No earlier run holds more: latest is an account's first start cut
		// short before its approval was recorded. In a mode that reaches an
		// account, that start is resumed with its first run's approval, which
		// states the book the owner checked; an approval with no book would
		// start the account from a book nobody checked (ADR 0019 and ADR
		// 0027, amended 2026-10-18).
		if stateLog == latest && reachesAccount(opts.mode) && approval.StartingBook == nil {
			return nil, fmt.Errorf("engine: %s is this account's first start, cut short before its approval was recorded, and no earlier run holds more, so a -mode %s run after it would start from a book nobody checked: resume %s with -resume and the first run's approval (`%s`), or state the starting book in this approval (-positions, -cash, -currency) (ADR 0027, the restart model)",
				latest, opts.mode, latest, firstRunApprovalCommand(comp.strategyID))
		}
	}
	entries := state.Entries
	// The state in force a fresh run cannot recompute: Boost's latch, or an
	// IRA's rebalance in progress (ADR 0026, point 5).
	if comp.strategyID == event.TargetWeightStrategyMomentum {
		if err := restart.CheckRebalanceInProgress(entries, approval, stateLog); err != nil {
			return nil, err
		}
	} else {
		// The read-back refuses a Boost log listing an order it retired as
		// never sent, even unmarked (ADR 0026, note of 2026-12-26).
		if err := restart.CheckBoostListings(entries, stateLog); err != nil {
			return nil, err
		}
		if err := restart.CheckApprovedLatch(entries, approval, stateLog); err != nil {
			return nil, err
		}
	}
	if err := restart.CheckIncidentInForce(entries, approval, stateLog); err != nil {
		return nil, err
	}
	if err := restart.CheckSaleAttempt(entries, approval, stateLog); err != nil {
		return nil, err
	}
	if err := restart.CheckPendingCash(entries, approval, stateLog); err != nil {
		return nil, err
	}
	// A cut-short log can supply the starting book while an older log
	// supplies the state in force. Check both after the existing refusals
	// (docs/manual/restart.md, "A previous run of another account").
	if _, err := restart.PreviousRun(recovery, comp.accountID, latest); err != nil {
		return nil, fmt.Errorf("engine: -approval: %w", err)
	}
	if stateLog != latest {
		if _, err := restart.PreviousRun(state, comp.accountID, stateLog); err != nil {
			return nil, fmt.Errorf("engine: -approval: %w", err)
		}
	}
	return &approval, nil
}

// checkApprovalFor checks an approval file and tells the owner how to
// replace a Boost approval supplied for an IRA. firstStart says the folder
// holds no earlier run: only then is the remedy a first run's approval with
// the strategy named, since there is no log to read it from
// (docs/manual/operator.md, "An account's first run", and ADR 0027,
// note of 2026-10-28).
func checkApprovalFor(source string, comp composition, approval event.OperatorRunApprovedPayload, firstStart bool) error {
	err := approvalMismatch(comp, approval)
	if errors.Is(err, errBoostForMomentum) && firstStart {
		return fmt.Errorf("engine: the approval in %s %w; this is a first run, which follows no log, so write it with `%s` (ADR 0026, point 5)", source, err, firstRunApprovalCommand(comp.strategyID))
	}
	if errors.Is(err, errBoostForMomentum) {
		return fmt.Errorf("engine: the approval in %s %w; write it with `operator approve`, which reads the strategy from the previous log (ADR 0026, point 5)", source, err)
	}
	if err != nil {
		return fmt.Errorf("engine: the approval in %s %w", source, err)
	}
	return nil
}

var errBoostForMomentum = errors.New("is Boost-shaped: it states Boost's latch and no momentum state, so it says nothing of a rebalance in progress, and this configuration is a momentum run's")

// approvalMismatch checks the account and the strategy's state in force.
// A momentum run is approved with its rebalance in progress or none, and a
// Boost run with its latch (ADR 0026, point 5), so a Boost-shaped approval
// never starts an IRA as if no rebalance were in progress.
func approvalMismatch(comp composition, approval event.OperatorRunApprovedPayload) error {
	if approval.AccountID != comp.accountID {
		return fmt.Errorf("is for account %q; this configuration decides %q", approval.AccountID, comp.accountID)
	}
	switch got := approval.StrategyID(); {
	case comp.strategyID == event.TargetWeightStrategyMomentum && got != comp.strategyID:
		return errBoostForMomentum
	case comp.strategyID == event.TargetWeightStrategyBoost && got != comp.strategyID:
		return errors.New("states an IRA's momentum state and no latch, but this configuration is a Boost run's, approved with its latch (ADR 0026, point 5)")
	}
	return nil
}

// checkRecordedApproval checks the crashed log before creating a log or
// opening the socket and returns its approval, or nil if it records none.
// A run reaching an account needs an approval before it decides (ADR 0027,
// amended 2026-10-18). The approval comes once, straight after configuration,
// at a readable schema version, for this configuration, strategy and account
// (ADR 0027, amended 2026-10-17; ADR 0026, point 5).
//
// Replay can reproduce a refusal exactly. The handler checks neither
// source nor strategy version, so it would wrongly accept an otherwise valid
// approval with either field wrong. Resume preflight refuses it after
// checkResumable matches the header to this build. The caller must still
// arm the handler so it decides nothing if replay cannot restore an incident
// or sale attempt (docs/manual/restart.md, "Resuming after a crash").
func checkRecordedApproval(opts options, comp composition, recovery journal.Recovery) (*event.OperatorRunApprovedPayload, error) {
	var recorded *event.OperatorRunApprovedPayload
	for i, entry := range recovery.Entries {
		in := entry.Envelope
		if entry.Kind != journal.KindInput || in.Type != event.OperatorRunApprovedEventType {
			continue
		}
		if recorded != nil {
			// An IRA's log may hold an accepted approval and the rebalance
			// it carried in, which an older log omits, so it is never set
			// aside on this refusal (ADR 0027, note of 2026-10-28).
			remedy := "set the log aside as docs/manual/restart.md, \"Investigating a Boost approval\", says"
			if comp.strategyID == event.TargetWeightStrategyMomentum {
				remedy = "keep the engine stopped and the log unchanged, and investigate it as docs/manual/restart.md, \"Resuming after a crash\", says for an IRA"
			}
			return nil, fmt.Errorf("engine: -resume refuses %s, which holds a second run approval, %s, after the one it records; a run holds at most one, and this resume does not guess which took effect: %s (ADR 0027, amended 2026-10-17)", opts.resumePath, in.ID, remedy)
		}
		if i != 1 {
			return nil, fmt.Errorf("engine: -resume refuses %s, whose approval %s is not its second record, straight after its configuration, so this run would refuse it and start with nothing approved (ADR 0027, amended 2026-10-17)", opts.resumePath, in.ID)
		}
		if in.Source != sourceEngine {
			return nil, fmt.Errorf("engine: -resume refuses %s, whose approval %s names source %q, not the engine's, %q: only the engine records an approval, so this resume would restore state in force from an approval the engine did not record (docs/manual/restart.md, \"Resuming after a crash\")", opts.resumePath, in.ID, in.Source, sourceEngine)
		}
		if in.ConfigurationHash != comp.configurationHash {
			return nil, fmt.Errorf("engine: -resume refuses %s, whose approval %s belongs to another configuration, %s, not this run's %s, so this run would refuse it and start with nothing approved (ADR 0027, amended 2026-10-17)", opts.resumePath, in.ID, in.ConfigurationHash, comp.configurationHash)
		}
		if in.StrategyVersion != comp.strategyVersion {
			return nil, fmt.Errorf("engine: -resume refuses %s, whose approval %s was recorded at strategy version %q, which differs from %q in the log's own header and this build. The log is inconsistent. For Boost, set it aside as described in docs/manual/restart.md, \"Investigating a Boost approval\". For an IRA, follow \"Resuming after a crash\"", opts.resumePath, in.ID, in.StrategyVersion, comp.strategyVersion)
		}
		if versions := event.OperatorRunApprovedVersions(); !slices.Contains(versions, in.SchemaVersion) {
			return nil, fmt.Errorf("engine: -resume refuses %s, whose approval %s is at schema version %d, not one of the versions %v this build reads (ADR 0015)", opts.resumePath, in.ID, in.SchemaVersion, versions)
		}
		approval, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
		if err != nil {
			return nil, fmt.Errorf("engine: -resume refuses %s, whose approval %s is invalid: %w", opts.resumePath, in.ID, err)
		}
		if err := approvalMismatch(comp, approval); err != nil {
			return nil, fmt.Errorf("engine: -resume refuses %s, whose approval %s %w. Keep the log unchanged and investigate it as described in docs/manual/restart.md, \"Resuming after a crash\"", opts.resumePath, in.ID, err)
		}
		recorded = &approval
	}
	if recorded == nil && reachesAccount(opts.mode) && !restart.CutShort(recovery) {
		return nil, fmt.Errorf("engine: -resume refuses %s, which holds inputs past its configuration but records no approval, and a -mode %s run decides only once its approval is recorded, so this resume would decide with nothing approved (ADR 0027, amended 2026-10-18)", opts.resumePath, opts.mode)
	}
	return recorded, nil
}

// stateBefore returns the recovery and name of the last run before named
// that holds more than its configuration (ADR 0027, the restart model).
// Its state is still in force because a cut-short start decided nothing.
// If there is no such run, return the recovery checked against the
// approval's hash. Its configuration records no latch, incident or
// rebalance, but is needed to read a Momentum log's state
// (restart.RebalanceAtEnd). If the directory no longer lists named, refuse.
func stateBefore(opts options, named string, latest journal.Recovery) (journal.Recovery, string, error) {
	found, err := runsByAge(opts)
	if err != nil {
		return journal.Recovery{}, "", err
	}
	prefix, _ := filepath.Split(opts.logPath)
	logs, older := found.Runs, false
	for i := len(logs) - 1; i >= 0; i-- {
		if logs[i] == named {
			older = true
			continue
		}
		if !older {
			continue
		}
		recovery, err := recoverLogFile(prefix + logs[i])
		if err != nil {
			return journal.Recovery{}, "", err
		}
		if err := refusalStop(recovery.Entries); err != nil {
			return journal.Recovery{}, "", fmt.Errorf("engine: -approval refuses %s: %w", logs[i], err)
		}
		if !restart.CutShort(recovery) {
			return recovery, logs[i], nil
		}
	}
	if !older {
		// The directory no longer lists the approved log, so which runs
		// are older cannot be told: refuse (fail closed, ADR 0027).
		dir, _ := journal.SplitAsSpelled(opts.logPath)
		return journal.Recovery{}, "", fmt.Errorf("engine: -approval: %s is no longer among the runs in %s; check the log folder before approving again", named, dir)
	}
	return latest, named, nil
}

// checkResumesLatest refuses a -resume that names a log other than the
// latest in the directory of -log. The abandoned-start and abandoned-attempt
// refusals match -resume exactly (sameExactPath), as the latest-run check
// does: on a file system that keeps case apart, an abandoned log whose name
// differs from the crashed latest run's only in case never refuses the
// exact latest, whose resume that refusal's own step advises. A spelling
// that matches an abandoned log only with case folded falls through to the
// latest-run check, which refuses every spelling but the exact latest (fail
// closed, ADR 0027, the restart model).
func checkResumesLatest(opts options) error {
	dir, _ := journal.SplitAsSpelled(opts.logPath)
	latest, found, err := latestLog(opts)
	if err != nil {
		return err
	}
	prefix, _ := filepath.Split(opts.logPath)
	for _, start := range found.EmptyStarts {
		if !sameExactPath(opts.resumePath, prefix+start) {
			continue
		}
		step := fmt.Sprintf("start the fresh run again, with its -as-of and -approval naming the latest run, %q; only if %q itself crashed, resume that log instead", latest, latest)
		if found.LatestStopped {
			step = fmt.Sprintf("start the fresh run again, with its -as-of and -approval naming the latest run, %q, which was stopped cleanly and is not resumed", latest)
		}
		if latest == "" {
			step = firstRunStep(opts, dir)
		}
		return fmt.Errorf("engine: -resume names %s, which holds no committed record: a fresh run that crashed before its first record, or a resume that crashed before its first copy, leaves such a log, an abandoned start with nothing to resume (ADR 0027, the restart model); keep %s as evidence and %s",
			opts.resumePath, start, step)
	}
	for attempt, source := range found.Abandoned {
		if sameExactPath(opts.resumePath, prefix+attempt) {
			step := fmt.Sprintf("resume the latest run, %q,", latest)
			if found.LatestStopped {
				step = fmt.Sprintf("start a fresh run with -approval naming the latest run, %q, which was stopped cleanly and is not resumed,", latest)
			}
			return fmt.Errorf("engine: -resume names %s, a resume of %s abandoned partway: its committed records are a prefix of that log's, so it is not a run (ADR 0027 §6, the restart model); %s and keep %s as evidence",
				opts.resumePath, source, step, attempt)
		}
	}
	if latest == "" {
		// The directory of -log holds no run. A -resume in that directory,
		// such as a spelling that matches an abandoned start only with case
		// folded, gets the abandoned start's first-run step, never a latest
		// run named "". A -resume in another directory, or one whose
		// directory cannot be compared, names a log this check never read: it
		// may be the account's crashed latest run, a stopped run or a log
		// set aside, so it is refused with a stop for a person, never a
		// retry or first-run step (fail closed, ADR 0027, the restart
		// model).
		resumeDir, _ := journal.SplitAsSpelled(opts.resumePath)
		if !sameDirectory(resumeDir, dir) {
			return fmt.Errorf("engine: -resume names %s, a log outside the directory of -log, and %s, the directory of -log, holds no run: this check cannot tell whether that log is the account's crashed latest run, a stopped run, or a log set aside in quarantine or an evidence folder, none of which a start in this directory may resume (ADR 0027, the restart model); stop for a person: find the account's state directory and its latest run before starting again (docs/manual/restart.md)",
				opts.resumePath, dir)
		}
		return fmt.Errorf("engine: -resume names %s, but %s, the directory of -log, holds no run to resume: only a crash is resumed, and the crashed run is the latest one (ADR 0027, the restart model); %s",
			opts.resumePath, dir, firstRunStep(opts, dir))
	}
	if !sameExactPath(opts.resumePath, prefix+latest) {
		step := "resume that log, or start a fresh run with -approval"
		if found.LatestStopped {
			step = "that run was stopped cleanly and is not resumed, so start a fresh run with -approval naming it"
		}
		return fmt.Errorf("engine: -resume names %s, but the latest run in %s, the directory of -log, is %q: only a crash is resumed, and the crashed run is the latest one (ADR 0027, the restart model); %s",
			opts.resumePath, dir, latest, step)
	}
	return nil
}

// firstRunStep is the step a -resume refusal gives when the directory of
// -log, dir, holds no run: start the account's first run again, with the
// approval its mode needs. A paper or live first run decides nothing until
// the owner's approval states its starting book (ADR 0019 and ADR 0027,
// amended 2026-10-18), as firstRunApproval enforces.
func firstRunStep(opts options, dir string) string {
	if reachesAccount(opts.mode) {
		return fmt.Sprintf("start the fresh run again as the account's first run; %s holds no earlier run, and a first -mode %s run decides nothing until the owner's approval states the starting book: pass -approval with the file `operator approve -first-run` writes (with -strategy momentum for an IRA) (docs/runbooks/first-paper-order.md)", dir, opts.mode)
	}
	return fmt.Sprintf("start the fresh run again as the account's first run; %s holds no earlier run. The engine starts a first dry run without -approval, but a dry run the IBKR adapter feeds halts on its first reading without the starting book: pass -approval with the file `operator approve -first-run` writes (with -strategy momentum for an IRA) (docs/runbooks/first-dry-run-day.md, step 2, or for an IRA step I-2)", dir)
}

// sameDirectory reports whether directories a and b are one directory on
// disk (os.SameFile), the comparison samePath makes. A directory that cannot be stat'd is
// never the same, the cautious side (fail closed, ADR 0027, the restart
// model).
func sameDirectory(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// latestLog returns the name of the latest run in the directory of -log, or
// "" when there is none, and the logs runsByAge found there.
func latestLog(opts options) (latest string, found restart.Directory, err error) {
	if found, err = runsByAge(opts); err != nil {
		return "", found, err
	}
	latest, _ = found.Latest()
	return latest, found, nil
}

// runsByAge reads every log in the directory of -log, least recently
// modified first as logsByAge orders them, and sorts them into runs,
// abandoned resume attempts and abandoned starts (restart.Classify).
func runsByAge(opts options) (restart.Directory, error) {
	names, recovered, err := readLogs(opts)
	if err != nil {
		return restart.Directory{}, err
	}
	return restart.Classify(names, recovered), nil
}

// quarantineFolder names the folder in a log directory into which the
// operator moves a log the engine cannot recover, unchanged (ADR 0018). The
// engine reads only the directory's root to find the latest run; a -resume
// reads the folder's entries only to refuse (refuseSetAsideContinuation).
const quarantineFolder = "quarantine"

// readLogs returns the names of the logs in the directory of -log, least
// recently modified first as logsByAge orders them, and what each holds,
// naming the operator's step when one cannot be recovered. Every log is read
// to find the latest run, and none is skipped: one whose content cannot be
// recovered (ADR 0027 §5) stops every start until it is set aside, one that
// repeats a key stops every start for a person and is never set aside, and one
// that cannot be opened or read stops every start until the fault is fixed,
// until it is set aside when it is not the latest run, or until the disk is
// written off and the runbook's give-up steps are followed (readFault).
func readLogs(opts options) ([]string, []journal.Recovery, error) {
	dir, _ := journal.SplitAsSpelled(opts.logPath)
	logs, err := logsByAge(dir)
	if err != nil {
		return nil, nil, err
	}
	prefix, _ := filepath.Split(opts.logPath)
	names := make([]string, len(logs))
	recovered := make([]journal.Recovery, len(logs))
	failed := make([]error, len(logs))
	for i, log := range logs {
		names[i] = log.Name
		recovered[i], failed[i] = recoverLogFile(prefix + log.Name)
	}
	// A committed refusal behind an overlong final fragment, in any log,
	// answers before any other log's step, so a read fault or damage in
	// another log never turns that stop for a person into advice to set a
	// log aside. A log read cleanly whose records hold a refusal is not
	// answered here: it reaches the steps below as a recovered log (ADR
	// 0027, note of 2026-12-25, second; fail closed, AGENTS.md).
	for _, err := range failed {
		var refused *refusedDamagedLogError
		if errors.As(err, &refused) {
			return nil, nil, fmt.Errorf("%w; every log in the directory is read to find the latest run, so no start goes on", err)
		}
	}
	for i, err := range failed {
		var unrecoverable *unrecoverableLogError
		var repeated *journal.RepeatedKeyError
		switch {
		case err == nil:
		case errors.As(err, &repeated):
			// Checked first, so neither set-aside step below is reached
			// (ADR 0027, "How it is read").
			return nil, nil, fmt.Errorf("%w; every log in the directory is read to find the latest run, so no start goes on: stop for a person; keep %s unchanged where it is; do not quarantine, edit, delete or restore over it (docs/runbooks/durable-log.md, \"A log that repeats a key\")",
				err, names[i])
		case errors.As(err, &unrecoverable):
			return nil, nil, fmt.Errorf("%w; every log in the directory is read to find the latest run, so move %s, unchanged, into %s and start again, never editing or deleting it (ADR 0018; docs/runbooks/durable-log.md, \"An unrecoverable log\"); %s; a Boost start then refuses while it sits there, and so does a later -resume, Boost or IRA, so move it on to an evidence folder outside the state directory before the start (docs/manual/restart.md, \"A log set aside in quarantine\")",
				err, names[i], prefix+quarantineFolder, neverResumedAfter(prefix, names, recovered, i))
		default:
			return nil, nil, readFault(err, prefix, logs, recovered, failed, i)
		}
	}
	return names, recovered, nil
}

// readFault is the refusal for logs[i], which could not be opened or read,
// naming the operator's step for the case restart.ClassifyReadFault finds:
// a permission fault, fixed at the file; a log that is or may be the latest
// run, never set aside while the disk may yet be fixed, and given up only by
// the runbook's give-up steps; or a superseded log, set aside only after the
// check the runbook gives.
func readFault(err error, prefix string, logs []restart.LoggedFile, recovered []journal.Recovery, failed []error, i int) error {
	read := make([]restart.ReadLog, len(logs))
	for j, log := range logs {
		read[j] = restart.ReadLog{Name: log.Name, Modified: log.Modified, Recovery: recovered[j], Err: failed[j]}
	}
	name := logs[i].Name
	switch kind, newer := restart.ClassifyReadFault(read, i); kind {
	case restart.PermissionFault:
		return fmt.Errorf("%w; %s could not be read, as the engine is not permitted to read it, not for damage to what it holds: fix its owner or mode and start again, leaving the log where it is (docs/runbooks/durable-log.md, \"A log that cannot be read\")",
			err, name)
	case restart.MayBeLatestFault:
		return fmt.Errorf("%w; %s could not be read, a fault in reading it, such as the disk, not damage to what it holds, and no log holding a record was modified after it, so it is or may be the latest run, an intact crashed run: fix the fault and start again, leaving the log where it is: never set aside while the disk may yet be fixed; if the disk is written off, follow the runbook's give-up steps (docs/runbooks/durable-log.md, \"A log that cannot be read\")",
			err, name)
	default:
		return fmt.Errorf("%w; %s could not be read, a fault in reading it, such as the disk, not damage to what it holds: fix the fault and start again; if it persists, %s, a log holding a record, was modified after it, so it is not the latest run unless %s is a resume of it abandoned partway: once the service journal shows a start after it was last written that finished its resume or recorded an approval, move %s, unchanged, into %s and start again, never editing or deleting it (ADR 0018; docs/runbooks/durable-log.md, \"A log that cannot be read\"); a Boost start then refuses while it sits there, and so does a later -resume, Boost or IRA, so move it on to an evidence folder outside the state directory before the start (docs/manual/restart.md, \"A log set aside in quarantine\")",
			err, name, newer, newer, name, prefix+quarantineFolder)
	}
}

// neverResumedAfter is the sentence the instruction to set names[i] aside
// adds: a log that a set-aside run continued or followed is never resumed
// (ADR 0027, "An unrecoverable log is set aside", note of 2026-12-26). When
// the start of names[i] reads and another log in the folder shares it
// (restart.OfStart: a resume of that log), that log is named; otherwise the
// sentence says it in general words, since names[i] may be a fresh run that
// followed one. The start is read only for this sentence: nothing read
// reaches the reducer, an approval or the journal.
func neverResumedAfter(prefix string, names []string, recovered []journal.Recovery, i int) string {
	general := fmt.Sprintf(`if %s continued or followed an older log in this folder (a resume of it, or a fresh run approved from it), or you cannot tell, that log is never resumed after this: start a fresh run from a reconciled baseline (docs/runbooks/durable-log.md, "An unrecoverable log", step 3)`, names[i])
	file, err := openDurableLog(prefix + names[i])
	if err != nil {
		return general
	}
	start, err := journal.RecoverLogStart(file, 1)
	_ = file.Close()
	if err != nil || len(start.Entries) == 0 {
		return general
	}
	var continued []string
	for j, rec := range recovered {
		if j != i && len(rec.Entries) > 0 && restart.OfStart(rec, start) {
			continued = append(continued, names[j])
		}
	}
	if len(continued) == 0 {
		return general
	}
	return fmt.Sprintf(`%s shares the start of %s, so it may have continued it: %s is never resumed after this: start a fresh run from a reconciled baseline (docs/runbooks/durable-log.md, "An unrecoverable log", step 3)`, names[i], strings.Join(continued, ", "), strings.Join(continued, ", "))
}

// logHeader is the durable log header this composition records under.
func logHeader(comp composition) journal.LogHeader {
	return journal.NewLogHeader(comp.configurationHash, comp.strategyVersion)
}

// logsByAge returns the durable logs in dir, least recently modified first
// (restart.ListLogs, the listing the dashboard finds the latest run by).
func logsByAge(dir string) ([]restart.LoggedFile, error) {
	logs, err := restart.ListLogs(dir, durableLogSuffix)
	if err != nil {
		return nil, fmt.Errorf("engine: %w", err)
	}
	return logs, nil
}

// readApproval reads and validates an approval file, refusing a key it
// leaves out or one this build does not know rather than guessing.
func readApproval(path string) (event.OperatorRunApprovedPayload, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return event.OperatorRunApprovedPayload{}, fmt.Errorf("engine: read the approval: %w", err)
	}
	approval, err := event.DecodeOperatorRunApproved(raw)
	if err != nil {
		return event.OperatorRunApprovedPayload{}, fmt.Errorf("engine: the approval in %s is refused: %w", path, err)
	}
	return approval, nil
}

// approvalSequence is the approval input's sequence: straight after the
// configuration, so the adapter's first input carries approvalSequence+1.
const approvalSequence = configurationSequence + 1

// approvalEnvelope wraps the approval as the input this process delivers
// before it opens its socket. Its times are the run's declared start, as the
// configuration's are, so a journal's chain is repeatable (ADR 0017); when
// the owner approved is in the payload.
func approvalEnvelope(approval event.OperatorRunApprovedPayload, comp composition, asOf time.Time) (event.Envelope, error) {
	encoded, err := json.Marshal(approval)
	if err != nil {
		return event.Envelope{}, fmt.Errorf("engine: encode the approval payload: %w", err)
	}
	// A fresh run's approval is named by the run it follows; a first run's,
	// which follows none, by its declared start and its own payload, so two
	// first runs of other starts are two runs (the run's identity, ADR 0027).
	id := "operator-run-approved:" + approval.PreviousLogFinalHash
	if approval.FirstRun() {
		id = "operator-run-approved:first-run:" + asOf.UTC().Format(time.RFC3339) + ":" + event.HashPayload(encoded)
	}
	return event.Envelope{
		ID:                id,
		Type:              event.OperatorRunApprovedEventType,
		SchemaVersion:     event.OperatorRunApprovedSchemaVersion,
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		EventTime:         asOf,
		RecordedAt:        asOf,
		Sequence:          approvalSequence,
		Source:            sourceEngine,
		StrategyVersion:   comp.strategyVersion,
		ConfigurationHash: comp.configurationHash,
		PayloadHash:       event.HashPayload(encoded),
		Payload:           encoded,
	}, nil
}
