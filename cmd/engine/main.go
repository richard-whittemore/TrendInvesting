package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/buildinfo"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
)

// main wires the run to an interrupt that cancels it rather than ending it:
// SIGINT/SIGTERM reach the run as a cancelled context, never as process
// death, so the journal this run has accumulated is written on the way out (see engine.go's run, "decision 3")
// instead of being lost.
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := parseAndRun(ctx, os.Args[1:], os.Stdout)
	// Released here rather than deferred: os.Exit below would skip a defer,
	// and the handler has to outlive the whole run, journal write included.
	stop()
	if err != nil {
		_ = servicePrintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

// servicePrintf masks the complete diagnostic, including IDs in wrapped errors,
// only on its way to the service journal. Masking leaves journalled inputs,
// existing refusal marks and private refusal notes unchanged (ADR 0027,
// docs/manual/operator.md, "Checking the switch").
func servicePrintf(out io.Writer, format string, args ...any) error {
	_, err := fmt.Fprint(out, shadow.MaskService(fmt.Sprintf(format, args...)))
	return err
}

// parseAndRun parses the invocation and performs it. It exists separately
// from main so the command is testable as a function rather than as a
// process.
func parseAndRun(ctx context.Context, args []string, out io.Writer) error {
	return parseAndRunWithBuild(ctx, args, out, buildinfo.Version)
}

// parseAndRunWithBuild is parseAndRun with the build identity given, so a
// test can run a parsed invocation as a stamped build would.
func parseAndRunWithBuild(ctx context.Context, args []string, out io.Writer, build string) error {
	if len(args) > 0 && args[0] == shadowReplayCommand {
		return shadowReplay(ctx, args[1:], out, build)
	}
	flags := flag.NewFlagSet("engine", flag.ContinueOnError)
	var usage strings.Builder
	flags.SetOutput(&usage)
	socketPath := flags.String("socket", "", "Unix-domain socket path to listen on (ADR 0014)")
	configPath := flags.String("config", "", "path to the JSON strategy configuration this run decides under")
	outPath := flags.String("out", "", "path to write the run's journal to when this process stops")
	logPath := flags.String("log", "", "required: path to stream this process's durable log to, each input flushed before its decisions are returned (ADR 0027); must not exist")
	resumePath := flags.String("resume", "", "path of a previous process's durable log to rebuild state from before listening, after a crash; requires -log; refused for a run that was stopped cleanly; given with -approval only to resume the latest run, crashed with its configuration its only committed record before its approval was recorded (see -approval)")
	approvalPath := flags.String("approval", "", "path of the owner's operator.run.approved file: required for a fresh run when the -log directory already holds an earlier run's durable log, naming that run, and for a paper or live first run, written by operator approve -first-run (a dry run the IBKR adapter feeds needs that file too, or halts on its first reading); refused with -resume, except to resume the latest run, crashed with its configuration its only committed record before its approval was recorded (a log holding no committed record, or a resume abandoned partway, is refused whatever is given), which resumes with the approval its start was given: required then if an earlier run precedes it or the run is paper or live; a dry run the IBKR adapter feeds needs it too, or halts on its first reading")
	cashLedger := flags.String("cash-ledger", "", "path of the instance's Flex ledger of deposits and withdrawals (/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl), whose records, the costs ledger's beside it (costs.jsonl) and the status the engine journals as inputs")
	operatorDir := flags.String("operator", "", "path of the operator inbox, where the operator tool records the owner's kill switch and rebalance clearances")
	asOf := flags.String("as-of", "", "required nonzero run start as an RFC 3339 time; warm-up bars may precede it (ADR 0012)")
	mode := flags.String("mode", "", "required: what the adapter does with decisions: dry-run, paper or live (live is refused until the limited-live gate)")
	decisionTimeout := flags.Duration("decision-timeout", 5*time.Second, "per-decision timeout; 0 disables")
	if err := flags.Parse(args); err != nil {
		if writeErr := servicePrintf(out, "%s", usage.String()); writeErr != nil {
			return errors.Join(err, writeErr)
		}
		return err
	}
	return run(ctx, options{
		socketPath:      *socketPath,
		configPath:      *configPath,
		outPath:         *outPath,
		logPath:         *logPath,
		resumePath:      *resumePath,
		approvalPath:    *approvalPath,
		operatorDir:     *operatorDir,
		cashLedger:      *cashLedger,
		asOf:            *asOf,
		mode:            *mode,
		build:           build,
		decisionTimeout: *decisionTimeout,
	}, out)
}
