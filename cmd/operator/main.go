// Command operator records the owner's instructions to a target-weight
// engine as inputs it reads, never as live reads of a file or command:
//
//	operator kill-switch -inbox <dir> -account <id> -state engaged|released -by <name> -detail <text> [-at <RFC3339>]
//	operator rebalance-cleared -inbox <dir> -account <id> -decision <decision id> -orders <id,id,...> -by <name> -detail <text> [-at <RFC3339>]
//	operator acknowledge -inbox <dir> -account <id> -alert <alert key> -by <name> [-detail <text>] [-at <RFC3339>]
//	operator approve -log <previous durable log> -account <id> -by <name> -out <approval.json> [-clear-incident <incident id>] [-positions <SYM=N,...> -cash <amount> -currency <code>] [-at <RFC3339>]
//	operator approve -first-run [-strategy boost|momentum] -account <id> -by <name> -positions <SYM=N,...> -cash <amount> -currency <code> -out <approval.json> [-at <RFC3339>]
//
// kill-switch, rebalance-cleared and acknowledge write one record into the
// engine's operator inbox (the engine's -operator), which the engine
// delivers as an operator.kill-switch, operator.rebalance.cleared or
// operator.alert.acknowledged input before the adapter's next input (ADR
// 0026, points 3 and 5; ADR 0019, amended 2026-09-24, "Alerting";
// internal/operator).
// approve writes the operator.run.approved file a fresh run is started with
// (the engine's -approval; ADR 0027, amended 2026-10-17), stating what the
// previous log ends in (internal/restart); with -first-run, the approval of
// an account's first run, which names no previous log and states the
// starting book the owner checked in IBKR (-positions, -cash, -currency),
// which a fresh run's approval may state too (ADR 0019 and ADR 0027,
// amended 2026-10-18). A momentum log's approval states the rebalance in
// progress the log ends with, or none, in place of Boost's latch (ADR 0026,
// point 5); a first run's names its strategy with -strategy. Every input is validated before
// anything is written, and nothing is ever overwritten (ADR 0018). It is
// composition only (AGENTS.md rule 7).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
)

const usage = "usage: operator <kill-switch|rebalance-cleared|acknowledge|approve> [flags]; see docs/manual/operator.md"

// accountCurrency is the one currency a starting book is stated in: the IBKR
// adapter reads IBKR's balances in it (adapter/ibkr snapshot.BASE_CURRENCY)
// and compares a reading's cash with the book's, so a book in another would
// subtract cash in two currencies (ADR 0019 and ADR 0027, amended
// 2026-10-18). Multi-currency accounts are out of scope.
const accountCurrency = "USD"

// main prints a refusal masked like the receipts, since an error can quote
// the account in full (docs/manual/operator.md, "Checking the switch").
func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, shadow.MaskService(err.Error()))
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "kill-switch":
		return killSwitch(args[1:], out)
	case "rebalance-cleared":
		return rebalanceCleared(args[1:], out)
	case "acknowledge":
		return acknowledge(args[1:], out)
	case "approve":
		return approve(args[1:], out)
	}
	return fmt.Errorf("operator: unknown command %q; %s", args[0], usage)
}

// common are the flags every inbox record takes.
type common struct {
	inbox, account, by, detail, at *string
}

func inboxFlags(name string, out io.Writer) (*flag.FlagSet, common) {
	flags := flag.NewFlagSet("operator "+name, flag.ContinueOnError)
	flags.SetOutput(out)
	return flags, common{
		inbox:   flags.String("inbox", "", "the engine's operator inbox, its -operator folder"),
		account: flags.String("account", "", "the account the engine decides"),
		by:      flags.String("by", "", "who records this"),
		detail:  flags.String("detail", "", "what was done and why"),
		at:      flags.String("at", "", "when, as an RFC 3339 time; now when omitted"),
	}
}

// parse masks the flag package's diagnostic and usage together because
// either can quote an account (docs/manual/operator.md, "Checking the switch").
func parse(flags *flag.FlagSet, args []string) error {
	out := flags.Output()
	var diagnostic strings.Builder
	flags.SetOutput(&diagnostic)
	if err := flags.Parse(args); err != nil {
		if _, writeErr := io.WriteString(out, shadow.MaskService(diagnostic.String())); writeErr != nil {
			return errors.Join(err, writeErr)
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("%s: unexpected arguments %v", flags.Name(), flags.Args())
	}
	return nil
}

// when is -at, or now to the second.
func when(at string) (time.Time, error) {
	if at == "" {
		return time.Now().UTC().Truncate(time.Second), nil
	}
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return time.Time{}, fmt.Errorf("operator: -at must be an RFC 3339 time: %w", err)
	}
	return t.UTC(), nil
}

func killSwitch(args []string, out io.Writer) error {
	flags, c := inboxFlags("kill-switch", out)
	state := flags.String("state", "", "engaged or released; required")
	if err := parse(flags, args); err != nil {
		return err
	}
	var engaged bool
	switch *state {
	case "engaged":
		engaged = true
	case "released":
	default:
		return fmt.Errorf("operator: -state must be engaged or released, not %q: the switch is stated, never assumed", *state)
	}
	at, err := when(*c.at)
	if err != nil {
		return err
	}
	r, err := operator.KillSwitch(event.KillSwitchPayload{AccountID: *c.account, AsOf: at, Engaged: engaged, Operator: *c.by, Detail: *c.detail})
	if err != nil {
		return err
	}
	return record(*c.inbox, r, *state, out)
}

func rebalanceCleared(args []string, out io.Writer) error {
	flags, c := inboxFlags("rebalance-cleared", out)
	decision := flags.String("decision", "", "the strategy.targets.decided ID of the rebalance in progress")
	orders := flags.String("orders", "", "every order of it not terminal, client order IDs separated by commas")
	if err := parse(flags, args); err != nil {
		return err
	}
	at, err := when(*c.at)
	if err != nil {
		return err
	}
	var ids []string
	if *orders != "" {
		for _, id := range strings.Split(*orders, ",") {
			ids = append(ids, strings.TrimSpace(id))
		}
		sort.Strings(ids)
	}
	r, err := operator.RebalanceCleared(event.RebalanceClearedPayload{
		AccountID: *c.account, AsOf: at, DecisionID: *decision, ClientOrderIDs: ids, Operator: *c.by, Detail: *c.detail,
	})
	if err != nil {
		return err
	}
	return record(*c.inbox, r, "decision "+*decision, out)
}

// acknowledge records the owner's acknowledgement of the alert whose key the
// alert states; the reporter stops repeating that alert once the engine has
// journalled it (ADR 0019, amended 2026-09-24, "Alerting").
func acknowledge(args []string, out io.Writer) error {
	flags, c := inboxFlags("acknowledge", out)
	key := flags.String("alert", "", "the alert key the alert ends with")
	if err := parse(flags, args); err != nil {
		return err
	}
	// The key is copied from an alert; a trailing newline or a stray space
	// would name no alert, and the acknowledgement would silently do nothing.
	trimmed := strings.TrimSpace(*key)
	if strings.ContainsAny(trimmed, "\r\n") {
		return fmt.Errorf("operator: -alert must hold no newline: it is one line, the alert key exactly as the alert ends with it, not %q", *key)
	}
	key = &trimmed
	// A key that names an account ends with "@" and its IBKR account ID, and
	// the engine journals and refuses an acknowledgement for another account
	// than it decides, leaving the alert repeating (ADR 0019, "Alerting";
	// docs/manual/operator.md, "Acknowledging an alert"). A mismatch is refused here, before anything
	// is written. A key with no "@" names no account and is recorded as
	// before; an empty -account is left to the payload's own refusal.
	if i := strings.LastIndex(*key, "@"); i >= 0 && *c.account != "" && (*key)[i+1:] != *c.account {
		return fmt.Errorf("operator: -account %q is not the account the alert key ends with %q (the part after the last @): -account is the IBKR account ID, the installed account, not an instance or strategy name; nothing was written (docs/manual/operator.md, \"Acknowledging an alert\")", *c.account, (*key)[i+1:])
	}
	at, err := when(*c.at)
	if err != nil {
		return err
	}
	r, err := operator.AlertAcknowledged(event.AlertAcknowledgedPayload{
		AccountID: *c.account, AlertKey: *key, AcknowledgedBy: *c.by, AcknowledgedAt: at, Detail: *c.detail,
	})
	if err != nil {
		return err
	}
	return record(*c.inbox, r, "alert "+*key, out)
}

// record installs r in inbox under its file name, whole and never over
// another record: written to a temporary name the engine does not read,
// flushed, linked into place, and the inbox flushed, before it is reported.
// The inbox belongs to the user that writes the owner's instructions, which
// the engine does not run as (ti-operator on the server; ADR 0026,
// kill-switch amendment), and the engine reads it through its group, so a
// record is refused unless this tool runs as the inbox's owner: run as
// another user it would put an instruction in the wrong hands, or leave one
// the engine cannot read.
func record(inbox string, r operator.Record, what string, out io.Writer) error {
	if inbox == "" {
		return errors.New("operator: -inbox is required: the engine's operator inbox, its -operator folder")
	}
	info, err := os.Stat(inbox)
	if err != nil {
		return fmt.Errorf("operator: the inbox: %w", err)
	}
	if owner, known := inboxOwner(info); known && owner != effectiveUser() {
		return fmt.Errorf("operator: the inbox %s belongs to user %d, the user that writes the owner's instructions, but this tool runs as user %d: run it as the inbox's owner, `sudo -u ti-operator operator ...` on the server (docs/manual/operator.md)",
			inbox, owner, effectiveUser())
	}
	path := filepath.Join(inbox, r.FileName())
	if err := install(path, r.Encode(), r.At); err != nil {
		return err
	}
	receipt := fmt.Sprintf("recorded %s (%s) in %s; the engine delivers it before the adapter's next input and journals it in its durable log", r.ID, what, path)
	_, err = fmt.Fprintln(out, shadow.MaskService(receipt))
	return err
}

// syncDirectory flushes dir, so a name just linked or created in it
// survives a power loss along with the file it names (ADR 0027 §3). It is
// the seam a test observes the flush through.
var syncDirectory = func(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return file.Sync()
}

// flushFile flushes a written file to disk before its name is published. It
// is the seam a test injects a failed flush through.
var flushFile = func(file *os.File) error { return file.Sync() }

// inboxOwner returns the user that owns the inbox, the user that writes the
// owner's instructions, when the file system says; effectiveUser is the user this tool runs as. They
// are the seams a test sets a different owner through.
var (
	inboxOwner = func(info os.FileInfo) (uid int, known bool) {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, false
		}
		return int(st.Uid), true
	}
	effectiveUser = os.Geteuid
)

// publishStep names the step of publish that failed.
type publishStep int

const (
	stepCreate    publishStep = iota // the temporary file could not be created
	stepPrepare                      // its ownership or mode could not be set
	stepWrite                        // its contents could not be written
	stepFlush                        // its contents could not be flushed
	stepLink                         // it could not be linked to its name
	stepSyncAfter                    // its folder could not be flushed: the file is already at its name
)

// publishError is a failure of publish and the step it failed at. Only
// stepSyncAfter leaves a file at the name.
type publishError struct {
	step publishStep
	err  error
}

func (e *publishError) Error() string { return e.err.Error() }
func (e *publishError) Unwrap() error { return e.err }

// publish installs raw at path whole and never over anything already there
// (ADR 0018): written to a temporary name in path's folder, given its
// ownership and mode by prepare, flushed, hard-linked to path (link(2)
// fails when path exists), the temporary name removed, and the folder
// flushed so the name survives a power loss (ADR 0027 §3). Every failure
// before the link leaves nothing at path; a failure to flush the folder
// comes after path holds the whole file.
func publish(path string, raw []byte, prepare func(file *os.File, dir string) error) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".operator-*.partial")
	if err != nil {
		return &publishError{stepCreate, err}
	}
	temporary := file.Name()
	defer func() {
		_ = file.Close()
		_ = os.Remove(temporary)
	}()
	if err := prepare(file, dir); err != nil {
		return &publishError{stepPrepare, err}
	}
	if _, err := file.Write(raw); err != nil {
		return &publishError{stepWrite, err}
	}
	if err := flushFile(file); err != nil {
		return &publishError{stepFlush, err}
	}
	if err := os.Link(temporary, path); err != nil {
		return &publishError{stepLink, err}
	}
	_ = os.Remove(temporary)
	if err := syncDirectory(dir); err != nil {
		return &publishError{stepSyncAfter, err}
	}
	return nil
}

// install writes raw at path, refusing to replace anything there. The
// record is mode 0440 in the inbox's group, the engine's: the engine reads
// it through that group, and nobody changes it by mistake (ADR 0026, note
// of 2026-12-26). The mode is only a courtesy: what stops a hand edit is
// the engine's check, at each scan of a run, of the records that run
// settled; the same check across a restart comes when each note records the
// hash (docs/manual/operator.md, "When a settled record fails its check").
// The bytes go through the descriptor already
// opened, so the read-only mode does not stop the write. at is the
// record's stated time, which with its kind names the file.
func install(path string, raw []byte, at time.Time) error {
	dir := filepath.Dir(path)
	err := publish(path, raw, readableByTheInboxsGroup)
	var failed *publishError
	if err == nil || !errors.As(err, &failed) {
		return err
	}
	switch failed.step {
	case stepCreate:
		return fmt.Errorf("operator: write into %s: %w", dir, err)
	case stepPrepare:
		return fmt.Errorf("operator: make %s readable by the engine's group: %w", path, err)
	case stepWrite:
		return fmt.Errorf("operator: write %s: %w", path, err)
	case stepFlush:
		return fmt.Errorf("operator: flush %s: %w", path, err)
	case stepLink:
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("operator: %s already holds a record, which is never overwritten (ADR 0018); its name is the record's stated time, to the second, and its kind. "+
				"It may be this same instruction, published by an earlier run whose flush failed: check it, the inbox and the run's durable log, and do not record it again if it is this same instruction. "+
				"Only for a different instruction, run it again with -at a later second than %s that no record of this kind in the inbox states, or without -at once that second has passed", path, at.Format(time.RFC3339))
		}
		return fmt.Errorf("operator: install %s: %w", path, err)
	default:
		return fmt.Errorf("operator: flush the inbox %s, so the record's name survives a power loss: %w; the record is at %s and may already be published to the engine: "+
			"check the inbox and the run's durable log (docs/manual/operator.md, \"After the tool has written it\") before recording it again", dir, err, path)
	}
}

// readableByTheInboxsGroup gives file the group of the folder dir and mode
// 0440. A new file takes its writer's group, not its folder's, so the
// group is set explicitly.
func readableByTheInboxsGroup(file *os.File, dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if err := file.Chown(-1, int(st.Gid)); err != nil {
			return err
		}
	}
	return file.Chmod(0o440)
}

func approve(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("operator approve", flag.ContinueOnError)
	flags.SetOutput(out)
	logPath := flags.String("log", "", "the previous run's durable log, the latest run in the engine's -log folder")
	account := flags.String("account", "", "the account the engine decides")
	by := flags.String("by", "", "who approves")
	outPath := flags.String("out", "", "where to write the approval, the engine's -approval file")
	clearIncident := flags.String("clear-incident", "", "the incident the previous run ended in, to clear it (ADR 0019's recovery procedure)")
	saleAttempted := flags.Bool("sale-attempted", false, "state the incident's one sale back to 98% as attempted, for the sale you made by hand for that incident and the log does not record, with the book after it: -positions, -cash and -currency (ADR 0019)")
	firstRun := flags.Bool("first-run", false, "approve the account's first run: no -log, and the starting book stated")
	strategy := flags.String("strategy", event.TargetWeightStrategyBoost, "with -first-run, the configuration's strategy_id: boost (the joint account) or momentum (an IRA); a fresh run's is read from -log")
	positions := flags.String("positions", "", "the starting book's holdings checked in IBKR, SYM=shares,...; empty when none")
	cash := flags.String("cash", "", "the starting book's total cash (IBKR's TotalCashValue)")
	currency := flags.String("currency", "", "the starting book's cash currency, such as USD")
	neverSent := flags.String("never-sent", "", "the adapter's settlements of the orders the previous run released and it never sent, its PENDING_FILE.never-sent file, written by `relay.py settle-ended-run` once that run ended: a sale back to 98% settled there is stated not attempted, so the fresh run tries it again (ADR 0019)")
	atFlag := flags.String("at", "", "when, as an RFC 3339 time; now when omitted")
	stateDir := flags.String("state-dir", "", "with -first-run for Boost, the engine's state directory, in full, such as /var/lib/trend-investing/engines/boost: no Boost start is approved while its quarantine/ holds any entry (docs/manual/restart.md, \"A log set aside in quarantine\")")
	if err := parse(flags, args); err != nil {
		return err
	}
	set := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	switch {
	case *firstRun && *logPath != "":
		return errors.New("operator: -first-run approves an account's first run, which has no previous log: leave out -log")
	case *firstRun && set["clear-incident"]:
		return errors.New("operator: -first-run approves an account's first run, which has no incident to clear: leave out -clear-incident")
	case *firstRun && *neverSent != "":
		return errors.New("operator: -first-run approves an account's first run, which no earlier run left an order for: leave out -never-sent")
	case *firstRun && *saleAttempted:
		return errors.New("operator: -first-run approves an account's first run, which has no incident whose sale to state: leave out -sale-attempted")
	case *saleAttempted && (!set["positions"] || !set["cash"] || !set["currency"]):
		return errors.New("operator: -sale-attempted states a sale made by hand, so state the book after it: -positions, -cash and -currency, read in IBKR once the sale has filled")
	case *firstRun && *strategy != event.TargetWeightStrategyBoost && *strategy != event.TargetWeightStrategyMomentum:
		return fmt.Errorf("operator: -strategy %q: the configuration's strategy_id is %s or %s", *strategy, event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum)
	case !*firstRun && set["strategy"]:
		return errors.New("operator: -strategy names a first run's strategy; a fresh run's is read from -log")
	case !*firstRun && set["state-dir"]:
		return errors.New("operator: -state-dir names a Boost first run's state directory; a fresh run's is the folder of -log: leave it out")
	case *firstRun && set["state-dir"] && *strategy == event.TargetWeightStrategyMomentum:
		return errors.New("operator: -state-dir is for a Boost first run; leave it out with -strategy momentum")
	case !*firstRun && *logPath == "":
		return errors.New("operator: -log is required: the previous run's durable log (or -first-run for an account's first run)")
	case *outPath == "":
		return errors.New("operator: -out is required: where to write the approval")
	}
	at, err := when(*atFlag)
	if err != nil {
		return err
	}
	book, err := startingBook(set, *positions, *cash, *currency, *firstRun)
	if err != nil {
		return err
	}
	// A starting book's approval time is its cutoff: the adapter counts
	// only the fills at or after it (ADR 0019, amended 2026-10-18: a book
	// and the movements that explain it share one cutoff). A time later
	// than now would leave out fills already in the account, so it is
	// refused; the owner approves right after reading the book.
	if book != nil && at.After(time.Now()) {
		return fmt.Errorf("operator: -at %s is later than now: a starting book's approval time is its cutoff, so approve right after reading the book in IBKR, leaving out -at (docs/runbooks/first-paper-order.md)", at.Format(time.RFC3339))
	}
	if *firstRun {
		approval := event.OperatorRunApprovedPayload{
			AccountID: *account, ApprovedBy: *by, ApprovedAt: at,
			Boost: event.BoostStateInForce{Latched: new(false)}, StartingBook: book,
		}
		if *strategy == event.TargetWeightStrategyMomentum {
			// An IRA's first run: no latch, and no rebalance in progress,
			// since no earlier run released an order.
			approval.Boost, approval.Momentum = event.BoostStateInForce{}, &event.MomentumStateInForce{}
		}
		if err := approval.Validate(); err != nil {
			return fmt.Errorf("operator: %w", err)
		}
		if *strategy != event.TargetWeightStrategyMomentum {
			if err := admitBoostFirstRun(*outPath, *stateDir); err != nil {
				return err
			}
		}
		// A validated approval marshals (validated-payload-json).
		raw, _ := json.MarshalIndent(approval, "", "  ")
		if err := create(*outPath, append(raw, '\n')); err != nil {
			if !approvalWritten(err) {
				return err
			}
			return errors.Join(describeFirstRun(out, approval, *outPath), err)
		}
		return describeFirstRun(out, approval, *outPath)
	}
	file, err := os.Open(*logPath)
	if err != nil {
		return fmt.Errorf("operator: open the previous log: %w", err)
	}
	recovery, err := journal.RecoverLog(file)
	_ = file.Close()
	var damage *journal.LogDamageError
	if err != nil && errors.As(err, &damage) && len(recovery.Entries) > 0 {
		// A final fragment past the line bound is damage returned beside
		// what was committed before it. A committed refusal there is the
		// engine's stop for a person, so it answers first and the damage
		// never turns it into advice to set the log aside (ADR 0027, note
		// of 2026-12-25, second; fail closed, AGENTS.md). A lone refusal
		// mark, no start cut short, answers first; then the log's identity,
		// so another account's refusal never answers in place of the
		// identity refusal; then the refusal; then the damage. Unlike the
		// clean path, a cut-short log with no refusal reaches the identity
		// check too, and only then the damage (docs/manual/restart.md, "A
		// previous run of another account").
		if restart.CutShort(recovery) {
			if refusal := refusedObservation(filepath.Base(*logPath), recovery.Entries); refusal != nil {
				return refusal
			}
		}
		if _, idErr := restart.PreviousRun(recovery, *account, filepath.Base(*logPath)); idErr != nil {
			return fmt.Errorf("operator: %w", idErr)
		}
		if refusal := refusedObservation(filepath.Base(*logPath), recovery.Entries); refusal != nil {
			return refusal
		}
	}
	if err != nil {
		return fmt.Errorf("operator: %s cannot be read as a durable log (docs/runbooks/durable-log.md): %w", *logPath, err)
	}
	name := filepath.Base(*logPath)
	// A log holding no committed record is an abandoned start the engine
	// never resumes and skips when finding the latest run; one holding its
	// configuration alone is a start cut short, resumed (ADR 0027, the
	// restart model).
	if len(recovery.Entries) == 0 {
		return fmt.Errorf("operator: %s holds no committed record: a fresh run that crashed before its first record, or a resume that crashed before its first copy, leaves such a log, an abandoned start with nothing to resume or approve, which the engine skips when finding the latest run; keep it as evidence and start the fresh run again with -approval naming the latest run in the folder; only if that latest run itself crashed, resume that log instead; if no earlier run holds a record, approve the account's first run with `operator approve -first-run` (with `-strategy momentum` for an IRA) (docs/runbooks/durable-log.md)", name)
	}
	// A lone refusal mark is no start cut short: the engine stops both
	// starts on it for a person, so it is refused before any resume advice.
	if restart.CutShort(recovery) {
		if err := refusedObservation(name, recovery.Entries); err != nil {
			return err
		}
		return fmt.Errorf("operator: %s holds nothing past its configuration: its start was cut short, so resume it with the engine's -resume, and the approval it was started with if it had one (docs/runbooks/durable-log.md)", name)
	}
	// Only this account's own run is approved: a log naming another
	// account, or whose identity is unreadable or contradicts its header,
	// is refused first, before its end state or any settlements file is
	// read, so none of that run's own refusals or remedies answers in its
	// place, and nothing is written (docs/manual/restart.md, "A previous run
	// of another account"; fail closed, AGENTS.md).
	if _, err := restart.PreviousRun(recovery, *account, name); err != nil {
		return fmt.Errorf("operator: %w", err)
	}
	if err := refusedObservation(name, recovery.Entries); err != nil {
		return err
	}
	var settlements []event.NeverSentSettlement
	if *neverSent != "" {
		raw, err := os.ReadFile(*neverSent)
		if err != nil {
			return fmt.Errorf("operator: read the adapter's settlements: %w", err)
		}
		if settlements, err = restart.ReadSettlements(raw, *neverSent); err != nil {
			return err
		}
	}
	end, err := restart.ReadEndState(recovery.Entries, *account, name, settlements...)
	if err != nil {
		return err
	}
	// A fresh run without a stated book starts from the last close, which
	// holds nothing of a refused report, and could sell the same shares again
	// (ADR 0026, point 6). Any other refusal is given with this one: a book
	// stated to answer either would pass the other unread.
	var refusedSales strings.Builder
	var blind error
	if writeRefusedSaleReports(&refusedSales, name, recovery.Entries, end, book != nil) && book == nil {
		blind = fmt.Errorf("operator: no approval is written without a stated book: %s may hold a sale its last close does not show\n%s", name, strings.TrimSuffix(refusedSales.String(), "\n"))
	}
	var uncashed error
	if end.LatestSnapshotMissingCash && book == nil {
		uncashed = fmt.Errorf("operator: the adapter would refuse the latest account snapshot in %s as the previous close at its first basis selection because its total cash is not recorded (no reconciliation of the same reading, or its cash unread). Check the account in IBKR and state the book with -positions SYM=shares,... (empty when none) -cash <TotalCashValue> -currency USD (docs/manual/reconciliation.md)", name)
	}
	approval, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: *account, PreviousLog: name, PreviousLogFinalHash: recovery.FinalRecordHash,
		ApprovedBy: *by, ApprovedAt: at, ClearIncident: *clearIncident, SaleAttempted: *saleAttempted, StartingBook: book != nil,
	})
	if err := errors.Join(blind, uncashed, err); err != nil {
		return err
	}
	if book != nil {
		approval.StartingBook = book
		if err := approval.Validate(); err != nil {
			return fmt.Errorf("operator: %w", err)
		}
	}
	if !end.Momentum {
		if err := admitBoostFreshRun(*outPath, *logPath); err != nil {
			return err
		}
	}
	// A validated approval marshals (validated-payload-json).
	raw, _ := json.MarshalIndent(approval, "", "  ")
	if err := create(*outPath, append(raw, '\n')); err != nil {
		if !approvalWritten(err) {
			return err
		}
		return errors.Join(describe(out, name, refusedSales.String(), end, approval, *outPath), err)
	}
	return describe(out, name, refusedSales.String(), end, approval, *outPath)
}

// approvalWritten reports whether create failed only after the whole
// approval was at its name (its folder's flush failed). The approval is then
// still printed, as what it states (a kill switch left engaged, a book, the
// steps of a restart) is what the operator acts on, and the failure is
// still returned.
func approvalWritten(err error) bool {
	var failed *publishError
	return errors.As(err, &failed) && failed.step == stepSyncAfter
}

// startingBook reads the starting book from -positions, -cash and
// -currency: nil when none of them is set and none is needed (a fresh run
// that takes the previous run's book), else all three, read strictly, and
// required for a first run. set names the flags given.
func startingBook(set map[string]bool, positions, cash, currency string, required bool) (*event.StartingBook, error) {
	if !required && !set["positions"] && !set["cash"] && !set["currency"] {
		return nil, nil
	}
	for _, name := range []string{"positions", "cash", "currency"} {
		if !set[name] {
			return nil, fmt.Errorf("operator: -%s is required: a starting book states the holdings (-positions, empty when none), the total cash (-cash) and its currency (-currency) checked in IBKR", name)
		}
	}
	if currency != accountCurrency {
		return nil, fmt.Errorf("operator: -currency %q: the adapter reads IBKR's cash in %s, so state IBKR's %s TotalCashValue with -currency %s", currency, accountCurrency, accountCurrency, accountCurrency)
	}
	book := &event.StartingBook{Positions: []event.AccountPosition{}, Currency: currency}
	seen := map[string]bool{}
	if positions != "" {
		for _, item := range strings.Split(positions, ",") {
			symbol, shares, ok := strings.Cut(item, "=")
			quantity, err := strconv.ParseInt(shares, 10, 64)
			if !ok || symbol == "" || err != nil {
				return nil, fmt.Errorf("operator: -positions %q: %q is not SYM=shares, a whole number of shares", positions, item)
			}
			if seen[symbol] {
				return nil, fmt.Errorf("operator: -positions %q names %s twice", positions, symbol)
			}
			seen[symbol] = true
			book.Positions = append(book.Positions, event.AccountPosition{InstrumentID: symbol, Quantity: quantity})
		}
	}
	sort.Slice(book.Positions, func(i, j int) bool { return book.Positions[i].InstrumentID < book.Positions[j].InstrumentID })
	amount, err := strconv.ParseFloat(cash, 64)
	if err != nil || math.IsNaN(amount) || math.IsInf(amount, 0) {
		return nil, fmt.Errorf("operator: -cash %q is not an amount of cash", cash)
	}
	book.TotalCash = amount
	if err := book.Validate(); err != nil {
		return nil, fmt.Errorf("operator: %w", err)
	}
	return book, nil
}

// describeFirstRun says what a first run's approval states and what the
// operator does next.
func describeFirstRun(out io.Writer, approval event.OperatorRunApprovedPayload, path string) error {
	var b strings.Builder
	b.WriteString("the account's first run starts from the book you checked in IBKR: ")
	writeBook(&b, *approval.StartingBook)
	fmt.Fprintf(&b, "wrote %s: start the first run with -approval %s (docs/runbooks/first-paper-order.md)\n", path, path)
	_, err := io.WriteString(out, b.String())
	return err
}

// writeBook writes the holdings and cash of book, as the owner typed them,
// and what the adapter does with it, so a typo is seen before the run starts.
func writeBook(b *strings.Builder, book event.StartingBook) {
	b.WriteString("holdings")
	if len(book.Positions) == 0 {
		b.WriteString(" none")
	}
	for _, p := range book.Positions {
		fmt.Fprintf(b, " %s %d", p.InstrumentID, p.Quantity)
	}
	fmt.Fprintf(b, ", total cash %s %s; the adapter compares its first reading after a close with it\n", strconv.FormatFloat(book.TotalCash, 'f', -1, 64), book.Currency)
}

// existingApprovalError is the refusal for an -out that already exists: an
// approval is evidence, never overwritten (ADR 0018).
func existingApprovalError(path string) error {
	return fmt.Errorf("operator: %s already exists; an approval is evidence and is never overwritten (ADR 0018)", path)
}

// admitBoostFreshRun is the last admission check of a Boost fresh run's
// approval, after every other: an -out already there keeps its own refusal,
// then the state directory, the folder of -log, must be named without doubt
// (stateDirOf) and its quarantine/ must hold no entry
// (restart.QuarantineBlockers; docs/manual/restart.md "A log set aside in
// quarantine"; fail closed, AGENTS.md). It reads, never writes.
func admitBoostFreshRun(outPath, logPath string) error {
	if _, err := os.Lstat(outPath); err == nil {
		return existingApprovalError(outPath)
	}
	if err := stateDirOf("-log", logPath); err != nil {
		return err
	}
	return restart.QuarantineRefusal("operator", filepath.Dir(logPath))
}

// admitBoostFirstRun is admitBoostFreshRun for a Boost first run, whose
// state directory is -state-dir, required: the operator refuses when it
// cannot name the state directory, or when -out, absolute and clean, is not
// a name directly in it, so a mistyped or other instance's -state-dir cannot
// vouch for the quarantine/ of the folder the approval is written to.
func admitBoostFirstRun(outPath, stateDir string) error {
	if _, err := os.Lstat(outPath); err == nil {
		return existingApprovalError(outPath)
	}
	if stateDir == "" {
		return errors.New("operator: -state-dir is required for a Boost first run: the engine's state directory in full, such as /var/lib/trend-investing/engines/boost (docs/manual/operator.md, \"An account's first run\")")
	}
	if err := stateDirOf("-state-dir", stateDir); err != nil {
		return err
	}
	if !filepath.IsAbs(outPath) || filepath.Clean(outPath) != outPath || filepath.Dir(outPath) != stateDir {
		return fmt.Errorf("operator: -out %s is not written in -state-dir %s: a Boost first run's approval goes straight into the state directory whose quarantine/ is checked, as the manual's command writes it (docs/manual/operator.md, \"An account's first run\")", outPath, stateDir)
	}
	return restart.QuarantineRefusal("operator", stateDir)
}

// stateDirOf refuses a -log (name "-log", the file, its folder the state
// directory) or -state-dir path from which the engine's state directory
// cannot be named without doubt: not absolute and already clean, any
// component named quarantine in any case, any component that is a symbolic
// link or cannot be inspected. Nothing is normalised or followed: with no
// link in the path, the spelled path is the path (fail closed, AGENTS.md).
func stateDirOf(name, p string) error {
	refuse := func(reason string) error {
		return fmt.Errorf("operator: cannot name the engine's state directory: %s; give the full path as the manual's commands do", reason)
	}
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return refuse(fmt.Sprintf("%s %s is not an absolute, clean path", name, p))
	}
	parts := strings.Split(p, string(os.PathSeparator))
	for _, part := range parts {
		if strings.EqualFold(part, "quarantine") {
			return refuse(fmt.Sprintf("%s is inside a quarantine folder", p))
		}
	}
	prefix := ""
	var last os.FileInfo
	for _, part := range parts[1:] {
		prefix += string(os.PathSeparator) + part
		info, err := os.Lstat(prefix)
		if err != nil {
			return refuse(fmt.Sprintf("%s cannot be inspected: %v", prefix, err))
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return refuse(fmt.Sprintf("%s is a symbolic link: stop for a person", prefix))
		}
		last = info
	}
	if name == "-log" {
		if last == nil || !last.Mode().IsRegular() {
			return refuse(fmt.Sprintf("%s is not a regular file", p))
		}
		return nil
	}
	if last == nil || !last.IsDir() {
		return refuse(fmt.Sprintf("%s is not an existing directory", p))
	}
	return nil
}

// create writes the approval raw at path, refusing to replace anything
// there: an approval is evidence (ADR 0018). It is mode 0600, readable only
// by the engine's user that writes it.
func create(path string, raw []byte) error {
	err := publish(path, raw, func(file *os.File, _ string) error { return file.Chmod(0o600) })
	var failed *publishError
	if err == nil || !errors.As(err, &failed) {
		return err
	}
	switch failed.step {
	case stepCreate, stepPrepare:
		return fmt.Errorf("operator: create the approval: %w", err)
	case stepWrite:
		return fmt.Errorf("operator: write the approval: %w", err)
	case stepFlush:
		return fmt.Errorf("operator: flush the approval: %w", err)
	case stepLink:
		if errors.Is(err, os.ErrExist) {
			return existingApprovalError(path)
		}
		return fmt.Errorf("operator: create the approval: %w", err)
	default:
		return fmt.Errorf("operator: flush %s, so the approval's name survives a power loss: %w; the approval is already written at %s: check the disk before starting a run with it", filepath.Dir(path), err, path)
	}
}

// writeRestartSteps writes the order of a restart mid-rebalance for an engine
// already stopped, as the runbook's "A restart mid-rebalance" gives it
// (docs/runbooks/missed-rebalance.md): the fresh run refuses IBKR's report on
// an order it never released, and the adapter stops.
func writeRestartSteps(b *strings.Builder, decisionID string, orders []string) {
	b.WriteString("The fresh run refuses IBKR's report on these orders and the adapter stops, so every order must have ended at IBKR before the adapter starts on the fresh run. " +
		"The steps below are for an engine that is already stopped. If the engine is still running, do not follow them: see \"If the engine is running the rebalance it released itself\" " +
		"or \"If the engine is running a fresh run whose approval carried the rebalance in\" in docs/runbooks/missed-rebalance.md, \"A restart mid-rebalance\". " +
		"If the engine is already stopped, in this order: " +
		"(1) keep the adapter and the engine stopped, stopping the adapter first; " +
		"(2) end every order of the program's at IBKR, until none is open or cancel-pending, then wait for the end of the session; " +
		"(3) check each IBKR execution against `journal-query fills` on the run that released the orders: match the order reference to `client_order_id` and the execution ID to `fill_id`, " +
		"compare shares for each match, count each execution once and only if `engine` says `accepted`, and check again that IBKR shows no open order; " +
		"if either ID is uncertain, a row says `refused` or `not recorded`, or either side has an unmatched trade, do not clear or restart: keep the adapter stopped and ask the developer; " +
		"(4) write the approval, as this command does; every book it states must have been read in IBKR after step 2; " +
		"if this approval was written before steps 1 to 3 were done, or its stated book was read before step 2 finished, do them, then write a new approval to a new output file, before step 5; " +
		"(5) start the fresh run's engine with the approval, leaving the adapter stopped (docs/runbooks/durable-log.md, \"Start a fresh run after an earlier one\"); ")
	fmt.Fprintf(b, "(6) record `operator rebalance-cleared -decision %s -orders %s`, with the inbox and account as in \"A stuck rebalance\"; ", decisionID, strings.Join(orders, ","))
	b.WriteString("(7) start the adapter\n")
}

// describe says what the approval states and what the operator does next,
// after refusedSales, what writeRefusedSaleReports wrote of the log.
func describe(out io.Writer, name, refusedSales string, end restart.EndState, approval event.OperatorRunApprovedPayload, path string) error {
	var b strings.Builder
	b.WriteString(refusedSales)
	switch r := end.Rebalance; {
	case !end.Momentum:
		fmt.Fprintf(&b, "%s ends with Boost latched %t", name, end.Latched)
	case r == nil:
		fmt.Fprintf(&b, "%s ends with no rebalance in progress", name)
	default:
		fmt.Fprintf(&b, "%s ends mid-rebalance: %s, decided at %s, %s, orders %s not terminal; the fresh run sends nothing for it, and decides no later month, until it is cleared",
			name, r.DecisionID, r.DecisionTime.UTC().Format(time.RFC3339), r.Phase, strings.Join(r.ClientOrderIDs, ", "))
	}
	switch {
	case approval.IncidentID != "":
		fmt.Fprintf(&b, "; the approval clears incident %s (%s)", approval.IncidentID, end.State)
	case end.IncidentID != "":
		fmt.Fprintf(&b, "; the approval carries incident %s in force, %s", end.IncidentID, end.State)
		if scope := slices.Concat(end.Scope, end.ScopeCash); len(scope) > 0 {
			fmt.Fprintf(&b, " on %s", strings.Join(scope, ", "))
		}
		// An order freezes its instrument, or every one when that is not
		// known (risklimit.Gate.frozen; ADR 0019, amended 2026-09-24).
		if orders := event.DescribeOrderScope(end.ScopeOrders, end.ScopeOrderInstruments, end.OrdersUnknown, ", "); orders != "" {
			fmt.Fprintf(&b, ", %s", orders)
		}
		// The one sale back to 98% is the joint account's margin rule, which
		// an IRA never makes (docs/manual/states-and-kill-switch.md, "The one
		// sale back to 98%"); an IRA's approval stating it attempted is
		// refused (event.OperatorRunApprovedPayload.Validate).
		if !end.Momentum {
			fmt.Fprintf(&b, ", its one sale back to 98%% attempted %t", *approval.IncidentInForce.SaleAttempted)
		}
		if !end.SaleAttempted && *approval.IncidentInForce.SaleAttempted {
			b.WriteString(" (stated by -sale-attempted: the log records no attempt)")
		}
		// A sale stated attempted (-sale-attempted: the owner sold by hand), or
		// kept attempted by the log's own records of an earlier one,
		// stays attempted whatever is settled, so the fresh run makes no sale
		// (ADR 0019, amended 2026-10-17, reading 4).
		for _, s := range approval.IncidentInForce.SaleSettlements {
			fmt.Fprintf(&b, "; sale %s settled by the adapter as never sent (%s), so it is retired", s.Retirement.ClientOrderID, s.Evidence)
			switch {
			case end.SaleAttempted:
				fmt.Fprintf(&b, ", and the sale stays attempted, since the log does not show sale %s was never sent: the fresh run makes no sale", end.SaleClientOrderID)
			case *approval.IncidentInForce.SaleAttempted:
				b.WriteString(", and the sale stays attempted as -sale-attempted states: the fresh run makes no sale")
			default:
				b.WriteString(" and the fresh run tries the sale again under a new client order ID")
			}
		}
	default:
		b.WriteString("; it ended normal")
	}
	b.WriteString("\n")
	if end.Momentum && end.Rebalance != nil {
		writeRestartSteps(&b, end.Rebalance.DecisionID, end.Rebalance.ClientOrderIDs)
	}
	if approval.StartingBook != nil {
		b.WriteString("the fresh run starts from the book you checked in IBKR, not the previous run's last close: ")
		writeBook(&b, *approval.StartingBook)
	}
	if end.Momentum && end.Rebalance != nil {
		// This approval may have to be replaced (step 4), so its use is not
		// directed here.
		fmt.Fprintf(&b, "wrote %s; step 5 uses the approval written after steps 1 to 3, with any stated book read in IBKR after step 2\n", path)
	} else {
		fmt.Fprintf(&b, "wrote %s: start the fresh run with -approval %s (docs/runbooks/durable-log.md, \"Restarting an engine\")\n", path, path)
	}
	if end.KillSwitchEngaged {
		b.WriteString("the kill switch was engaged when it ended; a fresh run starts with it released, so record it again with `operator kill-switch -state engaged` before starting the engine\n")
	}
	_, err := io.WriteString(out, b.String())
	return err
}
