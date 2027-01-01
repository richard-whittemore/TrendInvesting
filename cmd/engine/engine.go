// Command engine is the Go decision engine ADR 0014 puts behind a
// Unix-domain socket: it composes the live strategy its configuration's
// strategy_id names in the registry (liveStrategies, compose.go; ADR 0029,
// point 2), journal.Recorder and transport.Listen. It is composition only and
// contains no rules (cmd-is-composition-only, .golangci.yml; AGENTS.md
// rule 7).
//
//	engine -socket <path> -config <configuration.json> -out <journal.jsonl> -as-of <RFC3339> -mode dry-run|paper|live -log <durable.log> [-resume <previous.log>] [-approval <approval.json>] [-operator <inbox>] [-cash-ledger <cash-movements.jsonl>]
//	engine shadow-replay [-expected <declarations.json>] [-repo <candidate tree>] <durable log or folder>...
//
// The second form re-decides copied durable logs with this build and
// compares every decision with the one recorded (shadow.go;
// docs/manual/shadow-replay.md).
//
// # Wire contract: the adapter's first input continues the engine's own
//
// This run's own configuration input is always delivered first, at Sequence
// configurationSequence (1), before the socket opens. A run started with
// the owner's approval (an account's first run, or a fresh run after an
// earlier one) then delivers that approval as its second input, at
// Sequence approvalSequence (2; approval.go), also before the socket opens.
// The adapter's bars, session closes and account snapshots continue that
// SAME sequence — it does not start a numbering of its own — so its very
// first input must carry Sequence configurationSequence+1 (2), or
// approvalSequence+1 (3) when an approval was recorded, which the engine
// reports when it records one. Each slice's bars are one Session,
// ended by market.session.closed (ADR 0021); its account.snapshot follows
// the close's decisions, continuing the single input sequence: bar 2,
// session close 3, snapshot 4, bar 5, including warm-up. This
// is not a convenience: the journal this run writes is read back as ONE
// input stream (configuration included), and a stream in which two records
// both claim Sequence 1 fails its own replay.
//
// With -cash-ledger, the Flex reader's journalled deposits and withdrawals
// and its status (flex.go) join the same sequence after the operator's
// instructions, delivered the same way and moving the adapter's input the
// same way.
//
// With -operator, the owner's recorded instructions (operator.go) join the
// same sequence: before the adapter's input, every instruction not yet
// recorded is applied at the sequence the adapter's input names and the
// ones after it, and the adapter's input follows them. The decisions
// returned carry, as their Sequence, the sequence the adapter's input was
// recorded at, so the adapter's next input always carries the returned
// Sequence + 1; without operator instructions that is the adapter's own
// Sequence + 1, as before. When operator instructions were recorded and the
// adapter's input is then refused, the refusal (transport.ProtocolError)
// states in its Sequence the last sequence recorded: the input's own, where
// its refusal was recorded, or, when the input was not recorded (an
// instruction could not be recorded, or the recorder refused the input of
// its own: its record bound or emission ceiling, ADR 0017), the last
// instruction's, and the run stops, so its durable log never misses a
// sequence and resumes. The adapter's next input carries that Sequence + 1.
// The recorder refusing an input no instruction moved stops the run too,
// its sequence spent, and the refusal states no Sequence: resumed, the
// adapter's next input carries the refused input's own Sequence. A refusal
// that stops the run is written to the adapter before serving ends
// (wireGuard.afterReply).
// A resume reports the sequence the adapter's next input carries, once
// (with an approval, on the approval's line).
//
// An adapter's input sent again under its ID is the request below: it may
// carry the sequence it was recorded at or exactly the one it was sent
// with, before operator instructions moved it, and no instruction is
// delivered before it. After a restart, the log holding no sent sequence,
// it may carry any sequence from the first of the instructions recorded
// immediately before it.
//
// # Wire contract: an input sent again is a request for its committed reply
//
// An input whose ID names a group already committed is answered with the
// reply built from that group, byte for byte, and is not applied again, so
// the same input never yields a second order; a resumed run answers alike
// for every group it recovered (ADR 0027, amendment "re-delivery on
// request"). A different input under a committed ID is refused.
//
// # Wire contract: only the configured adapter is served
//
// Every envelope names as its source the adapter the configuration names, or
// "marketdata", the data job whose envelopes that adapter forwards. Each
// source may send only its own event types (ADR 0025, point 3). The
// configuration hash and full strategy version, build included (ADR 0016),
// must match this run (docs/manual/engine.md, "What it is"). A foreign
// source, type or run stops the engine without recording the input.
//
// The reducer's decisions are received over that socket and written to a
// journal; that is the whole of this command's job. Four design decisions
// this composition had to make, and why, are recorded beside the code that
// makes them: decision 1 (a Decider returns one envelope, a reducer returns
// many) in decider.go's newDecider; decision 2 (where the configuration
// comes from) and decision 3 (when the journal is written, and what a
// mid-stream disconnect means) in run, below; decision 4 (only one active
// executor) also in decider.go's newDecider.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/buildinfo"
	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// rfc3339DateTime is RFC 3339's date-time production (section 5.6):
// full-date "T" full-time ("T" and "Z" may be lower case, section 5.6), with optional "." fractional seconds and a "Z" or
// numeric offset whose hours are 00-23 and minutes 00-59.
var rfc3339DateTime = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(\.\d+)?([Zz]|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

// sourceEngine is stamped on the configuration input this command
// manufactures for itself at startup, on the owner's approval input it
// records after it (approvalEnvelope), and on the outer envelope newDecider
// returns over the wire (event.Envelope.Source's own doc comment: "Source
// names the component that emitted the event"). It never appears on a
// decision: every decision this command journals or returns is the
// strategy's own emission, and carries the strategy's own Source unchanged.
const sourceEngine = "engine"

// options is one invocation of the engine.
//
// build is a parameter rather than a read of internal/buildinfo, because
// it is the only part of a run's identity that comes from outside the
// configuration, and a test asserting a journal byte for byte needs to fix
// it.
type options struct {
	socketPath string
	configPath string
	outPath    string
	logPath    string
	resumePath string
	// approvalPath names the owner's operator.run.approved file for an
	// account's first run or a fresh run after an earlier one (approval.go).
	approvalPath string
	// operatorDir names the operator inbox (operator.go), where the
	// operator tool records the owner's kill switch and rebalance
	// clearances for a run that can reach a broker.
	operatorDir string
	// cashLedger names the Flex reader's ledger of the instance's deposits
	// and withdrawals (flex.go), whose records and status the engine
	// delivers as inputs.
	cashLedger string
	asOf       string
	// mode is required and is what the adapter on the socket does with the
	// decisions. Every mode requires logPath (ADR 0027).
	mode            string
	build           string
	decisionTimeout time.Duration
}

// The run modes. Each serves an adapter whose orders can reach a broker, or
// rehearses doing so, and so must hold journal-before-send: none runs
// without a durable log (ADR 0019 amended 2026-09-24; ADR 0026 §3; ADR
// 0027). There is no default: an empty mode is refused.
const (
	modeDryRun = "dry-run"
	modePaper  = "paper"
	modeLive   = "live"
)

// serverConfig serves the socket and its framing (ADR 0014), admits one
// adapter connection at a time (ADR 0025, point 3, and its status note of
// 2026-12-15) and lets the guard stop serving after a refusal (ADR 0025,
// point 3).
func (g *wireGuard) serverConfig(timeout time.Duration) transport.ServerConfig {
	return transport.ServerConfig{
		MaxFrameBytes:   transport.DefaultMaxFrameBytes,
		DecisionTimeout: timeout,
		// Decision 4: at most one connection may be open at a time (see
		// decider.go's newDecider for why this belongs here).
		MaxConnections: 1,
		BeforeRefusal:  g.beforeRefusal,
		AfterReply:     g.afterReply,
		// A stopped run reads no further request on the connection that
		// carried the reply stating its stop, however late the server's
		// shutdown follows; a reconnect before the close is still read but
		// refused with the stop cause (docs/manual/engine.md, "An input that
		// repeats a key": it applies no later input).
		Stopped: g.isStopped,
	}
}

// run performs one invocation: read and validate the configuration, compose
// the reducer and its journal, deliver the configuration as the run's
// required first input, listen on the socket until ctx is cancelled, and
// write the journal. It is separate from main so the command is testable as
// a function rather than as a process.
func run(ctx context.Context, opts options, out io.Writer) error {
	var missing []error
	if opts.socketPath == "" {
		missing = append(missing, errors.New("-socket is required: the Unix-domain socket to listen on (ADR 0014)"))
	}
	if opts.configPath == "" {
		missing = append(missing, errors.New("-config is required: the configuration this run decides under"))
	}
	if opts.outPath == "" {
		missing = append(missing, errors.New("-out is required: where to write the run's journal when this process stops"))
	}
	if opts.asOf == "" {
		missing = append(missing, errors.New("-as-of is required: the run's declared start as an RFC 3339 time (ADR 0012)"))
	}
	if opts.build == "" {
		missing = append(missing, errors.New("the running build must be identified; it is part of every envelope's strategy version (ADR 0016)"))
	}
	switch opts.mode {
	case "":
		missing = append(missing, fmt.Errorf("-mode is required: %s, %s or %s; there is no default (owner decision 2026-10-16)", modeDryRun, modePaper, modeLive))
	case modeDryRun, modePaper, modeLive:
		if opts.build == buildinfo.Unstamped {
			missing = append(missing, fmt.Errorf("-mode %s refuses an unstamped build (%q): a run's build is part of every envelope's strategy version (ADR 0016) and a run never resumes across builds (ADR 0027), so it must be identified; build the engine with `make engine`, which stamps it from `git describe --always --dirty`", opts.mode, opts.build))
		}
		if opts.logPath == "" {
			missing = append(missing, fmt.Errorf("-log is required in -mode %s: orders that can reach a broker are sent only after they are flushed to a durable log (ADR 0027; owner decision 2026-10-16)", opts.mode))
		}
	default:
		missing = append(missing, fmt.Errorf("-mode must be one of %s, %s or %s, not %q", modeDryRun, modePaper, modeLive, opts.mode))
	}
	if opts.resumePath != "" && opts.logPath == "" {
		missing = append(missing, errors.New("-resume requires -log: a resumed run streams its own durable log, which begins with the records it resumes (ADR 0027)"))
	}
	// A later start finds the latest run only among the files restart.ListLogs
	// lists in the folder of -log, those whose name ends in durableLogSuffix,
	// case-sensitively; a log under any other name would hold evidence no
	// restart check reads, so it is refused by the same rule before anything
	// is created (ADR 0027; docs/manual/restart.md; fail closed, AGENTS.md).
	for _, named := range []struct{ flag, path string }{{"-log", opts.logPath}, {"-resume", opts.resumePath}} {
		if named.path != "" && !strings.HasSuffix(filepath.Base(named.path), durableLogSuffix) {
			remedy := "name the log <run>" + durableLogSuffix
			if named.flag == "-resume" {
				remedy = "pass the latest crashed run's log under the name the folder lists it by, never renaming a recorded log (ADR 0018)"
			}
			missing = append(missing, fmt.Errorf("%s %s does not end in %s: a later start finds the latest run only among the files ending in %s in the folder of -log, so a log under another name would hold evidence no restart check reads (ADR 0027; docs/manual/restart.md); %s", named.flag, named.path, durableLogSuffix, durableLogSuffix, remedy))
		}
	}
	// The converse: the journal is never named with the durable log's
	// suffix, in any case, so it can never sit where a later start lists
	// durable logs and be read as one, and it can never share a name with
	// -log on a file system that folds case (ADR 0027; fail closed,
	// AGENTS.md).
	if opts.outPath != "" && strings.HasSuffix(strings.ToLower(filepath.Base(opts.outPath)), durableLogSuffix) {
		missing = append(missing, fmt.Errorf("-out %s ends in %s, the durable log's suffix: a later start reads every file ending in %s in the folder of -log as a durable log, so the journal is named otherwise (ADR 0027; docs/manual/restart.md); name it <run>.journal", opts.outPath, durableLogSuffix, durableLogSuffix))
	}
	if opts.resumePath != "" && strings.HasSuffix(opts.build, "-dirty") {
		missing = append(missing, fmt.Errorf("-resume refuses build %q: a dirty build that does not identify its tree names every uncommitted change at its commit alike, and a run never resumes across builds (ADR 0027, owner decision 2026-10-16); `make engine` stamps a dirty tree with its own tree hash", opts.build))
	}
	if err := errors.Join(missing...); err != nil {
		return fmt.Errorf("engine: %w", err)
	}
	// time.Parse's RFC 3339 layout is lenient (it accepts a comma before
	// fractional seconds), so the strict RFC 3339 date-time syntax is checked
	// first: a value the journal's own RFC 3339 writer would not produce is
	// refused at startup (ADR 0017).
	if !rfc3339DateTime.MatchString(opts.asOf) {
		return fmt.Errorf("engine: -as-of must be an RFC 3339 time: %q is not RFC 3339 date-time syntax", opts.asOf)
	}
	// time.Parse accepts only upper-case separators; RFC 3339 allows both.
	asOf, err := time.Parse(time.RFC3339, strings.ToUpper(opts.asOf))
	if err != nil {
		return fmt.Errorf("engine: -as-of must be an RFC 3339 time: %w", err)
	}
	if asOf.IsZero() {
		return errors.New("engine: -as-of must be nonzero: the journal requires a nonzero span (ADR 0017)")
	}

	// Checked before the configuration is even read, so an operator is told
	// the path is taken in a moment rather than after the socket has already
	// bound. This is a courtesy, not the guarantee: writeJournal installs
	// exclusively regardless, at the end of this run (ADR 0018).
	if err := checkJournalPathFree(opts.outPath); err != nil {
		return err
	}
	// A log created at the journal's own path would hold that path for the
	// whole run, and the journal could then not be installed at shutdown.
	// Defence in depth: a -log must end in .log and a -out must not, in any
	// case, so the suffix rule above refuses such a pair first, and a pair
	// spelled with a trailing separator, which passes the suffix rule, can
	// only share a path that is a folder, which checkJournalPathFree refuses
	// first (ADR 0027); this guard holds if either rule is ever changed.
	if samePath(opts.logPath, opts.outPath) {
		return fmt.Errorf("engine: -log and -out both name %s: the durable log is streamed during the run and the journal is installed when it stops, so they must be two files", opts.outPath)
	}
	// The instance lock is a fixed name in the folder of -log, held for the
	// whole run: neither the log nor the journal may be that file, or the
	// run would start only to fail to install its journal when it stops
	// (ADR 0018; ADR 0019, amended 2026-10-22). The check guards -out; its
	// -log half is defence in depth, since the lock's name does not end in
	// .log and the suffix rule above refuses such a -log first (ADR 0027).
	lock := instanceLockPath(opts.logPath)
	for _, named := range []struct{ flag, path string }{{"-log", opts.logPath}, {"-out", opts.outPath}} {
		if samePath(named.path, lock) {
			return fmt.Errorf("engine: %s names %s, the instance lock an engine holds in the folder of -log for as long as it runs (ADR 0019, amended 2026-10-22): choose another file name", named.flag, named.path)
		}
	}
	// Taken before the approval is read or validated and before any of
	// the instance's run history is read (freshRunApproval, the resume),
	// so the history the approval is checked against is the one that
	// holds while this run runs: no other engine of the instance can
	// start, run and end between the check and the start (ADR 0019,
	// amended 2026-10-22; ADR 0027; fail closed, AGENTS.md).
	instance, err := lockInstance(opts.logPath)
	if err != nil {
		return err
	}
	defer func() { _ = instance.Close() }()

	// The configuration names its strategy, selected from the registry of
	// live strategies (compose.go; ADR 0029, point 2).
	comp, err := compose(opts.configPath, opts.build, asOf.UTC())
	if err != nil {
		return err
	}
	newRecorder, err := comp.recorder.constructor(comp.handler)
	if err != nil {
		return err
	}
	if err := checkModeBinding(opts.mode, comp); err != nil {
		return err
	}
	if err := checkSendingGate(opts.mode); err != nil {
		return err
	}
	approval, err := freshRunApproval(opts, comp)
	if err != nil {
		return err
	}
	if err := armApproval(comp.handler, approval); err != nil {
		return err
	}
	var inbox *operatorInbox
	if opts.operatorDir != "" {
		if inbox, err = openOperatorInbox(opts, comp, out); err != nil {
			return err
		}
	}
	configurationHash, strategyVersion, configEnvelope := comp.configurationHash, comp.strategyVersion, comp.configEnvelope

	// # Durability: journal-before-send
	//
	// Every input's records are streamed to a durable log and
	// flushed before any of its decisions is returned towards the adapter
	// (ADR 0019, amended 2026-09-24; ADR 0026 §3; ADR 0027), so a crash
	// loses at most the one input whose write it interrupted, none of whose
	// decisions was released. With -resume, this process first rebuilds its
	// state from a previous process's log (ADR 0026 §5). The end-of-run
	// journal below is written exactly as before either way.
	runHeader := logHeader(comp)
	var recovery journal.Recovery
	if opts.resumePath != "" {
		if recovery, err = recoverLogFile(opts.resumePath); err != nil {
			return err
		}
		if err := checkResumable(recovery, runHeader, configEnvelope); err != nil {
			return err
		}
		if err := checkRecoveredInputs(opts.resumePath, recovery.Entries); err != nil {
			return err
		}
		// The approval the log records is checked as a fresh run's is, and
		// the handler is told to wait for it, so a resume whose replay leaves
		// it unapproved decides nothing (checkRecordedApproval; ADR 0027,
		// amended 2026-10-17; fail closed, AGENTS.md).
		recorded, err := checkRecordedApproval(opts, comp, recovery)
		if err != nil {
			return err
		}
		if err := armApproval(comp.handler, recorded); err != nil {
			return err
		}
	}
	var ledger *flexLedger
	if opts.cashLedger != "" {
		if ledger, err = openFlexLedger(opts, comp, &recovery, out); err != nil {
			return err
		}
	}
	// A resume refuses while quarantine/ holds a log a later run recorded,
	// before Boost's presence check, so the person learns the resumed log is
	// never resumed before the procedure moves the evidence out (ADR 0027,
	// "An unrecoverable log is set aside", note of 2026-12-26).
	if opts.resumePath != "" {
		if err := refuseSetAsideContinuation(opts.logPath, opts.resumePath, recovery, comp.strategyID == event.TargetWeightStrategyMomentum); err != nil {
			return err
		}
	}
	if comp.strategyID != event.TargetWeightStrategyMomentum {
		if err := admitBoostStart(opts.logPath); err != nil {
			return err
		}
	}
	logFile, err := createLogFile(opts.logPath)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()
	log, err := journal.CreateLog(durableLogSink(logFile), runHeader)
	if err != nil {
		return fmt.Errorf("engine: %w", err)
	}
	recorder := newRecorder(log)
	if inbox != nil {
		inbox.recorder = recorder
	}
	if ledger != nil {
		ledger.recorder = recorder
	}

	// wireEngine is the ONE replay.Engine this run ever constructs, wrapping
	// recorder, and it is what EVERY input this run ever applies — its own
	// configuration input below, and every bar arriving over the socket
	// after it (see newDecider) — is applied through, rather than recorder
	// directly: a *replay.Engine keeps its own contiguity cursor and
	// output-sequence counter on the instance itself, persisted across
	// every call it is asked to make, so constructing it once, here, and
	// reusing it for the whole run is what gives this run's WHOLE input
	// stream — not just the wire-driven part of it — the identical
	// missing/duplicated/reordered-input protection replay.Engine.Run
	// already gave a whole batch, across as many separate connections as
	// this run's socket ever serves. The journal this run writes is read
	// back as exactly that one stream (a replay feeds
	// every recorded input, configuration included, to a fresh
	// replay.Engine.Run), so nothing in it may be exempted from this
	// Engine's own numbering — see the configuration input's own delivery,
	// below, for the defect that exempting it caused. See decider.go's
	// newDecider for the wire-driven half of the reasoning.
	wireEngine, err := replay.New(recorder)
	if err != nil {
		// Unreachable: New only refuses a nil handler, and recorder is
		// always non-nil here. Guarded anyway, matching this project's
		// fail-closed style.
		return fmt.Errorf("engine: %w", err)
	}

	// # Decision 2: where the configuration comes from
	//
	// The strategy needs a configuration before it can accept anything, and
	// before it can even be constructed (compose.go). A live engine has no
	// stream until this command decides what will be on it, so the configuration
	// has to be read before the socket exists at all. -config names that file.
	//
	// The SAME payload is then delivered to the reducer as its required
	// first input — never merely held as Go state — so that the
	// configuration this run actually decided under is itself the journal's
	// first record (ADR 0016's requirement that a configuration
	// hash and strategy version are always derived from a configuration
	// event that was actually applied, not asserted from outside it).
	//
	// This is also the other side of failing closed on an unconfigured
	// engine: rather than sizing against nothing, it refuses to accept
	// inputs at all until it has one. By the time transport.Listen is called
	// below, the reducer is already configured, so no bar arriving over the
	// socket can ever reach it unconfigured — and a -config that cannot be
	// read or does not validate stops this command here, before any socket
	// binds, rather than accepting connections it cannot safely answer.
	//
	// Delivered through wireEngine, not recorder directly. An earlier
	// version of this command delivered it through recorder alone,
	// reasoning that a self-composed envelope has nothing for a contiguity
	// check to protect against — but the JOURNAL this run writes is read
	// back, by a replay, as ONE input stream, configuration
	// included, and replay.Engine.Run (which the tests replay a journal
	// through) enforces contiguity across the whole stream.
	// Bypassing wireEngine here left the configuration and the adapter's own
	// first bar both claiming Sequence 1, and a journal recorded that way
	// fails its own replay with "non-contiguous sequence: got 1 after 1" —
	// the exact defect wireEngine exists to prevent, reintroduced by
	// exempting this one input from it. Routing it through wireEngine instead
	// seeds the persistent cursor at configurationSequence, so the adapter's
	// own first bar must carry configurationSequence+1 to be accepted — see
	// configurationSequence's own doc comment, and cmd/engine's package doc
	// comment, for where that is stated to an adapter author.
	if len(recovery.Entries) > 0 {
		// The recovered log opens with this same configuration input
		// (checkResumable), so resuming delivers it through wireEngine
		// exactly as the else branch does.
		if err := resumeRun(ctx, wireEngine, recorder, recovery); err != nil {
			return err
		}
		if err := reportResume(out, opts.resumePath, recovery, approval != nil); err != nil {
			return err
		}
	} else if _, err := wireEngine.Apply(ctx, configEnvelope); err != nil {
		// The configuration already passed Validate, and the handler
		// computed configurationHash from the same configuration
		// configEnvelope carries (compose.go), so the handler has nothing
		// to refuse; wireEngine's contiguity check accepts any starting
		// Sequence. A failed write of the durable log still ends here.
		return fmt.Errorf("engine: apply the configuration input: %w", err)
	}
	if approval != nil {
		// The owner's approval is the second input, before the socket
		// opens, including on the account's first run (ADR 0027).
		envelope, err := approvalEnvelope(*approval, comp, asOf.UTC())
		if err != nil {
			return err
		}
		if _, err := wireEngine.Apply(ctx, envelope); err != nil {
			return fmt.Errorf("engine: apply the approval input: %w", err)
		}
		approvedRun := "the account's first run"
		if approval.PreviousLog != "" {
			approvedRun = "a fresh run after " + approval.PreviousLog
		}
		if err := servicePrintf(out, "recorded the owner's approval of %s at sequence %d; the adapter's first input carries sequence %d\n",
			approvedRun, approvalSequence, approvalSequence+1); err != nil {
			return fmt.Errorf("engine: report the approval: %w", err)
		}
	}

	serveCtx, stopServing := context.WithCancelCause(ctx)
	defer stopServing(nil)
	guard := &wireGuard{stop: stopServing, ledger: ledger, identity: servingIdentity(comp)}
	decide := newDecider(guard, wireEngine, recorder, strategyVersion, configurationHash, inbox)
	server, err := transport.Listen(opts.socketPath, decide, guard.serverConfig(opts.decisionTimeout))
	if err != nil {
		return fmt.Errorf("engine: %w", err)
	}
	if err := servicePrintf(out, "listening on %s\n", server.Path()); err != nil {
		// Until ServeContext owns shutdown, a return here must close the
		// server itself, or its listener stays bound for the rest of this
		// process, and a later Listen on that path in the same process is
		// refused as "a server is already listening" (ADR 0014, decision 5).
		// Nothing has been accepted yet, so no decision is lost.
		return errors.Join(fmt.Errorf("engine: report readiness: %w", err), server.Close())
	}

	// # Decision 3: when the journal is written, and what a disconnect means
	//
	// ADR 0017: a journal is composed in memory and written once, because
	// its header states the span of input event times the run covered, and
	// that is not known until the last input has arrived. A batch run
	// over recorded bars knows that moment exactly — its own last bar. A server has no such moment:
	// ServeContext blocks for as long as this process is asked to keep
	// deciding, and nothing in ADR 0014 ends a TRADING DAY merely because
	// one CONNECTION did. Quite the opposite: ADR 0014's own decision
	// section requires the adapter to abandon and never reuse a connection
	// the moment one exchange fails to complete ("A timed-out connection is
	// abandoned, not reused... The client... marks the connection dead
	// whenever an exchange does not complete"), and its measured failure
	// table reports "the session survives" as the adapter-facing outcome
	// for two of its eight enumerated failure cases — an abandoned
	// connection is an ordinary, planned-for event in this design, not a
	// sign that trading itself has to stop.
	//
	// So treating every dropped CONNECTION as the run's end — starting a
	// fresh journal, and with it a fresh reducer with no open Campaign for
	// any instrument and no Notional Account history (ADR 0006, ADR 0007)
	// — is not something ADR 0014 asks for, and nothing else decides that a
	// new socket connection means a new trading day either. This choice is
	// made here, deliberately, because the alternative is worse on the
	// evidence this journal exists to be: fragmenting one trading day's
	// decisions across several partial journals, none of which states the
	// whole span a reviewer needs.
	//
	// So the run this journal records is this PROCESS's own lifetime: the
	// journal accumulates across however many connections arrive — at most
	// one at a time, decision 4 — and is written once, when this process is
	// asked to stop (SIGINT/SIGTERM, wired in main.go; a cancelled ctx in a
	// test). ServeContext waits for every accepted CONNECTION's own
	// goroutine (transport.Server.Close waits on its internal WaitGroup
	// before returning) — but NOT for a decision transport itself already
	// gave up on: Server.decideWithTimeout races a Decider call against its
	// own deadline in a goroutine Server.wg never tracks, so that goroutine
	// can still be running, inside the reducer, after ServeContext returns
	// control here. guard.close(), immediately below, is this run's own
	// wait for that goroutine — see decider.go's wireGuard doc comment for
	// why this is necessary and what it costs — so recorder.Header()/
	// WriteJournal() cannot race a decision still writing to the recorder.
	//
	// A connection that stops mid-stream — the adapter's socket read fails,
	// or it closes cleanly — costs this run nothing on its own:
	// transport.Server.handle simply returns, the connection is untracked,
	// and this process keeps running, ready for the next connection (or the
	// operator's shutdown) exactly as before. Nothing about the journal
	// changes until this process itself is asked to stop.
	//
	// A SIGKILL, a panic, or a power loss between the last accepted input and
	// this process's own shutdown loses this journal, because ADR 0017's
	// in-memory buffer is not durable until Write runs. The durable log (ADR
	// 0027) bounds the loss of decisions to the one input whose write the crash
	// interrupted, none of whose decisions was released, and -resume rebuilds
	// the run from it.
	serveErr := server.ServeContext(serveCtx)

	// ServeContext waits for every accepted CONNECTION's own goroutine, but
	// not for a decision transport itself gave up waiting on
	// (decider.go's wireGuard doc comment: Server.decideWithTimeout spawns
	// that goroutine without ever tracking it). close is this run's own
	// wait for that goroutine, whichever call currently holds guard's lock
	// — so recorder.Header()/WriteJournal() below can never read the recorder
	// while a decision it does not know has finished is still writing to
	// it. A decision that had not reached the guard by then is refused, so
	// what is journalled and marked below is everything the run records.
	guard.close()
	if failure := guard.runFailure(); failure != nil {
		serveErr = errors.Join(serveErr, failure)
	}

	header, headerErr := recorder.Header(configurationHash, strategyVersion)
	if headerErr != nil {
		// Unreachable in practice: configEnvelope was applied above, so
		// recorder always holds at least one input record by the time
		// ServeContext returns, and Header only fails when it holds none.
		// Guarded anyway, matching this project's fail-closed style.
		return errors.Join(serveErr, fmt.Errorf("engine: %w", headerErr))
	}
	writeRecorded := func(w io.Writer) error { return recorder.WriteJournal(w, header) }
	// Fail closed on a missing journal or an unflushed directory, keeping
	// any earlier stop reason first (docs/development.md, principle 4).
	// The recorder can hold a group whose append failed. The durable log
	// holds the decisions committed before the failure, and recovery
	// establishes where it ends (ADR 0027, sections 4 and 5).
	if installed, writeErr := writeJournal(opts.outPath, writeRecorded); writeErr != nil {
		return errors.Join(serveErr, journalWriteFailure(installed, opts.logPath, writeErr))
	}
	if err := servicePrintf(out, "wrote %s: %d record(s) over %s to %s\n",
		opts.outPath, recorder.Len(),
		header.SpanStart.UTC().Format(time.RFC3339), header.SpanEnd.UTC().Format(time.RFC3339)); err != nil {
		return errors.Join(serveErr, fmt.Errorf("engine: report the run: %w", err))
	}
	// The last thing a clean stop does is mark its log, so the log is never
	// resumed (ADR 0027, amended 2026-12-15). Only a run asked to stop, and
	// ending with no error, is marked; one holding nothing past its
	// configuration decided nothing and is restarted as a start cut short.
	if serveErr != nil || ctx.Err() == nil || recorder.Len() <= 1 {
		return serveErr
	}
	if err := log.MarkStopped(); err != nil {
		return fmt.Errorf("engine: the journal was written, but the durable log %s may not be marked as stopped cleanly, so it may read as a crashed run's; it is complete either way, and the next start is still a fresh run with -approval (ADR 0027, amended 2026-12-15): %w", opts.logPath, err)
	}
	return nil
}

// configurationSequence is the Sequence this command always stamps its own
// configuration input with, and so the first Sequence value wireEngine's
// persistent cursor (see run) ever accepts for this run. It is a named
// constant, not a literal 1 inlined where it is used, because it is also
// half of this engine's wire contract: the adapter's OWN first bar must
// carry Sequence configurationSequence+1 (approvalSequence+1 after a
// recorded approval), continuing this run's one input
// stream rather than starting a second one alongside it at the same value
// — see run's own doc comment on why, and cmd/engine's package doc comment,
// which is where an adapter author is expected to read this.
const configurationSequence uint64 = 1

// checkJournalPathFree reports whether anything already occupies path.
func checkJournalPathFree(path string) error {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return journalExistsError(path)
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("engine: check the journal path: %w", err)
	}
	return nil
}

// samePath reports whether a and b name one file, however each is spelled:
// the same name in the same directory. The directories are compared by
// their identity on disk, each examined exactly as spelled, so the file
// system resolves every symbolic link and every ".." in order; cleaning the
// path first would resolve a ".." after a link lexically, from where the
// link sits rather than from its target. Names are compared ignoring case,
// since a case-insensitive file system (macOS's default) maps two spellings
// to one file; on a case-sensitive one this refuses a pair that would have
// worked, the cautious side. Neither file need exist yet. A directory that
// cannot be examined cannot hold the file either path names, so the paths
// are then treated as distinct and creating the file reports the error.
// Matching -resume against the logs the listing names uses sameExactPath.
func samePath(a, b string) bool {
	dirA, nameA := journal.SplitAsSpelled(a)
	dirB, nameB := journal.SplitAsSpelled(b)
	if !strings.EqualFold(nameA, nameB) {
		return false
	}
	infoA, errA := os.Stat(dirA)
	infoB, errB := os.Stat(dirB)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// sameExactPath reports whether a and b name one file with names spelled
// exactly alike, letter case included, in directories that are one on disk
// (samePath). It is for matching -resume against the logs the
// case-sensitive listing names: the latest run, and the abandoned starts
// and attempts refused before it, since a spelling that matches only with
// case folded names another log on a case-sensitive file system, and the
// latest-run check still refuses every spelling but the exact latest (ADR
// 0027, the restart model). samePath, which folds case, stays for the
// checks that two paths the engine writes are not one file, the cautious
// side on either kind of disk.
func sameExactPath(a, b string) bool {
	_, nameA := journal.SplitAsSpelled(a)
	_, nameB := journal.SplitAsSpelled(b)
	return nameA == nameB && samePath(a, b)
}

func journalExistsError(path string) error {
	return fmt.Errorf("engine: %s already exists: a journal is recorded evidence and is never overwritten (ADR 0018); move it aside or choose another path", path)
}

// journalWriteFailure is how run reports a failed journal write. A journal
// that was installed before the directory flush failed occupies its path
// even if verification fails, so a rerun to that path is refused (ADR 0018).
// An earlier error still takes precedence (docs/manual/restart.md, "The
// stop sentence"). Both a failed install and an installed journal whose directory
// did not flush return before MarkStopped, so the durable log carries no
// stopped mark (ADR 0027, amended 2026-12-15) and an unmarked log alone
// cannot justify a resume (ADR 0027, amended 2026-10-17). run reaches this
// only after serving ends — asked to stop, or stopped on an earlier error
// that errors.Join puts first — so a crash never prints it, and the message
// offers no resume.
func journalWriteFailure(installed bool, logPath string, err error) error {
	if installed {
		return fmt.Errorf("engine: the journal was written, but its name is not yet durable. "+
			"Follow the stop sentence (docs/manual/restart.md) first. "+
			"If any earlier error was reported, stop for a person and do not approve a fresh run until it is resolved. "+
			"Recover the durable log %s to see where it ends. Never resume this run: "+
			"once all stop conditions are resolved, the next start is a fresh run with the owner's approval "+
			"(ADR 0027, amended 2026-10-17 and 2026-12-15): %w", logPath, err)
	}
	return fmt.Errorf("engine: the journal was not written; the durable log %s holds the decisions committed before the failure. "+
		"Follow the stop sentence (docs/manual/restart.md) first. Whatever error came before, never resume this run. "+
		"The engine reports this only after it stops serving, never after a crash. "+
		"Fix the cause (often a full disk) and recover the log to see where it ends. "+
		"Once all stop conditions are resolved, the next start is a fresh run with the owner's approval (ADR 0027, amended 2026-10-17 and 2026-12-15): %w", logPath, err)
}

// writeJournal installs the run's journal
// (ADR 0017's chain, ADR 0018's exclusive install): a
// temporary file in the destination's own directory, flushed to disk, then
// hard-linked into place, so an interrupted write can never leave a partial
// file that reads like a complete journal and a concurrent writer can never
// replace one that already arrived. There is deliberately no overwrite path.
// write composes the journal into the temporary file; a run passes its
// recorder's WriteJournal, which writes from the records held rather than a
// copy of them.
//
// Both the temporary file's directory and the flushed one are the path's
// directory as spelled (journal.SplitAsSpelled), never filepath.Dir's
// cleaned one: through a symbolic link followed by "..", cleaning names a
// different directory from the one that holds the journal (POSIX pathname resolution).
//
// installed reports whether the journal is at path: the link is the commit
// point, and the directory flush is a step after it, so a flush failure
// returns installed true with its error.
func writeJournal(path string, write func(io.Writer) error) (installed bool, err error) {
	directory, _ := journal.SplitAsSpelled(path)
	file, err := os.CreateTemp(directory, ".journal-*.partial")
	if err != nil {
		return false, fmt.Errorf("engine: create the journal: %w", err)
	}
	temporary := file.Name()
	// Cleanup removes the temporary name on success and failure; only the
	// hard link below can install a completed journal at path (ADR 0017).
	defer func() {
		_ = file.Close()
		_ = os.Remove(temporary)
	}()

	if err := write(file); err != nil {
		return false, err
	}
	if err := file.Sync(); err != nil {
		return false, fmt.Errorf("engine: flush the journal to disk: %w", err)
	}
	if err := file.Close(); err != nil {
		return false, fmt.Errorf("engine: close the journal: %w", err)
	}
	if err := os.Link(temporary, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, journalExistsError(path)
		}
		return false, fmt.Errorf("engine: install the journal at %s: %w", path, err)
	}
	if err := syncDir(directory); err != nil {
		return true, fmt.Errorf("engine: the journal is installed at %s, but flushing the directory %s to disk failed, so its name may not survive a power loss. "+
			"Keep a copy in private server storage, never committed, even if journal-query verification fails "+
			"(an IRA journal holds private data, docs/manual/glide-path.md): %w", path, directory, err)
	}
	return true, nil
}

// syncDir flushes a directory's own entries to disk: a name created in a directory is durable only
// once the directory holding it is flushed too, not merely the file itself.
// Windows cannot flush a directory handle at all, so the failure is
// tolerated there rather than failing a command whose work is already done.
func syncDir(dir string) error {
	file, err := os.Open(dir)
	if err == nil {
		err = file.Sync()
		_ = file.Close()
	}
	if err != nil && runtime.GOOS == "windows" {
		return nil
	}
	return err
}

// armApproval tells a fresh run's handler to decide nothing until the
// owner's approval is recorded (ADR 0027, amended 2026-10-17): the handler
// refuses any other input before it, whatever order it arrives in. A handler
// that cannot be told to wait is refused, because running it would leave
// the guard silently off.
func armApproval(handler replay.Handler, approval *event.OperatorRunApprovedPayload) error {
	if approval == nil {
		return nil
	}
	awaiting, ok := handler.(interface{ AwaitApproval() })
	if !ok {
		return fmt.Errorf("engine: an approval is required but the %T handler cannot hold its inputs until it is recorded, so the run does not start", handler)
	}
	awaiting.AwaitApproval()
	return nil
}
