// Command reporter reads one account's journal and delivers what a person
// needs to know: alerts for every refusal, Degraded or Halted state,
// reconciliation that did not match, withheld decision, missing input, order
// not acknowledged in time, venue report the engine did not read, lost
// heartbeat and journal it cannot read, each once per incident, and
// optionally the daily summary (docs/live-trading/plan.md section 3; ADR
// 0019, "Alerting"). A Degraded, Halted or reconciliation alert that needs
// action is sent again every -repeat-interval until the journal records the
// owner's acknowledgement of it; one for information is sent once and listed
// in the daily summary until it clears. Each delivery channel is validated on its own: one
// whose secret is empty or malformed is set aside, named in the run's error,
// in an urgent alert on the other channels and in the daily summary, and the
// others still deliver. It only reads the journal. It writes its own state
// file of delivered incident keys and when each channel last took each and,
// with -clock-check, the host's clock state and its lock, shared by every
// reporter on the host. Every rule lives in internal/report; this is
// composition.
//
// It runs once per invocation, from a timer. The heartbeat it checks is the
// journal file's modification time, with silence counted in NYSE sessions; a
// reporter on the engine's own host cannot be the external dead-man's switch
// ADR 0019 asks for, which is a separate service.
//
// Maintenance holds only operational unit failures and Gateway logouts; a
// held failure alone does not withhold the outside heartbeat, and a trading
// unit failure that is capital-safety is never held
// (docs/manual/alerts-and-dashboard.md, "Maintenance windows").
package main

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// The defaults of -repeat-interval and -ack-within, which the reporter's
// timer is set against (deploy/systemd/ti-reporter@.timer).
const (
	defaultRepeatInterval = 30 * time.Minute
	defaultAckWithin      = 10 * time.Minute
)

func main() {
	if err := run(os.Args[1:], os.Getenv, time.Now, os.Stdout, http.DefaultClient); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// delivered is the reporter's state file: the incident keys already sent,
// per channel, when each channel last took each, which times a repeat, how
// many repeats each channel has taken, which names each repeat, and when each
// channel was first seen with no record, before which the log's events are
// history to it (see channelBaseline).
type delivered struct {
	Keys      []string             `json:"keys"`
	Sent      map[string]time.Time `json:"sent,omitempty"`
	Repeats   map[string]int       `json:"repeats,omitempty"`
	Baselines map[string]time.Time `json:"baselines,omitempty"`
}

// channelBaseline is the time before which the log's events are history to
// a channel with no record, given the start of the run that first sees it. A
// new or lost state file, or a newly named channel, begins at the start of
// the run, so the log's earlier history is not replayed to it (ADR 0019,
// "Alerting": each incident once). What is still in force is not history:
// the channel is told the account's standing once (tellStateAtStart) and
// every open alert, repeating and not acknowledged, raised before it
// (sendersFor); events after it are sent as usual. A test replaces it.
var channelBaseline = func(start time.Time) time.Time { return start }

func run(args []string, getenv func(string) string, now func() time.Time, out io.Writer, client *http.Client) error {
	if len(args) > 0 && args[0] == "notify-unit-failed" {
		return notifyUnitFailed(args[1:], getenv, now, out, client)
	}
	flags := flag.NewFlagSet("reporter", flag.ContinueOnError)
	flags.SetOutput(out)
	journalPath := flags.String("journal", "", "path to the account's journal (read only)")
	statePath := flags.String("state", "", "path to the reporter's own state file of delivered alerts")
	channels := flags.String("channel", "stdout", "comma-separated channels: stdout (terminal echo, never a delivery), ntfy, pushover, github-issues (one issue per alert, closed when it resolves)")
	benchmark := flags.String("benchmark", "SPY", "benchmark instrument for the equity comparison")
	date := flags.String("date", "", "summary date, YYYY-MM-DD, sent once the log records that day's session closed (default: the latest closed session)")
	summary := flags.Bool("summary", false, "also deliver the daily summary")
	sessions := flags.Int("heartbeat-sessions", 2, "NYSE sessions that may close with nothing written to the journal before a heartbeat alert fires (at least 2); weekends and holidays close none")
	accountName := flags.String("account", "", "deployment instance (%i, e.g. trad-ira), required for IRA alert unit commands; also the alert label when the journal cannot name its account (default label: the journal file's name)")
	sendTimeout := flags.Duration("send-timeout", 30*time.Second, "longest one send to one channel may take before it counts as failed. A phone channel stops for the firing after one unanswered request or two slow or unsuccessful answers. Slow means more than half this long. GitHub's requests in one firing may take at most this long together")
	repeat := flags.Duration("repeat-interval", defaultRepeatInterval, "how often a Degraded, Halted or reconciliation alert that needs action is sent again until the journal records its acknowledgement (the owner's setting, ADR 0019); one for information is sent once")
	secretsFile := flags.String("secrets-file", "", "KEY=VALUE file of channel secrets, read for any not set in the environment (under systemd: %d/secrets, the credential file)")
	ackWithin := flags.Duration("ack-within", defaultAckWithin, "longest an order to be sent may go without the venue acknowledging it, from its commit, before an alert fires")
	clockCheck := flags.String("clock-check", "", "command that checks the server's clock (deploy/libexec/clock-check.sh): run after the incident alerts at every firing, a failure two checks in a row pages once for the host, a passing check resolves it, and the daily summary shows the last check")
	clockState := flags.String("clock-state", "", "the host's clock state, shared by every reporter instance on the host (default: host-clock.json beside -state)")
	gatewayInstanceEnv := flags.String("gateway-instance-env", "", "this reporter instance Gateway environment file; non-owner instances read their own restart times here and skip the check quietly if absent; the joint owner ignores this file")
	gatewayAdapters := flags.String("gateway-adapters", "", "comma-separated adapter units (ti-adapter-<instance>.service) whose journal shows a sustained loss of IBKR (codes 1100/2110) for the Gateway check")
	gatewayState := flags.String("gateway-state", "", "the host's Gateway state (default: host-gateway.json beside -state)")
	gatewayOwner := flags.String("gateway-owner", "", "the account whose reporter owns the Gateway check, which reads the ti-gateway and -gateway-adapters journals with -journalctl after the incident alerts: logged out for more than 10 minutes outside the Gateway's restart windows pages for the host under the paging policy (alerts-and-dashboard.md, \"Paging invariant\"), reminded no more than hourly, or per escalation period if longer while the policy allows, and a completed login resolves it; other instances check only their own provisioned Gateway via -gateway-instance-env")
	cashLedger := flags.String("cash-ledger", "", "the Flex reader's ledger of the account's deposits and withdrawals (/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl), which the daily summary's SPY shadow account mirrors, and beside which the reader's costs.jsonl gives the summary its costs line, accepted only from the flex/<instance> folder of the engine directory the journal is in; without it, or before the reader has written it, the summary says the comparison assumes none")
	units := flags.String("units", "", "comma-separated trading units to check with systemctl show at the start of every firing (ti-engine@<instance>.service,ti-adapter-<instance>.service): a failed unit is paged once per failure episode if the OnFailure hook has not, the state-at-start page names each failure eligible for immediate paging, including capital-safety failures during maintenance, and the page of a unit no longer failed is resolved")
	resolveUnits := flags.String("resolve-units", "", "comma-separated units (the data jobs, ti-data.service and ti-data@<account>.service, and the Flex readers, ti-flex@<account>.service) that systemctl show samples only to end their failure episode once a run has ended well: the reporter pages one once only when its OnFailure hook could not, never reminds or names it, and it never holds back the heartbeat; only a data job or a Flex reader is accepted, and not a unit also in -units")
	selfUnit := flags.String("self-unit", "", "this reporter's own unit (ti-reporter@<instance>.service): its failure page is resolved by the next firing that finishes without a fault")
	unitState := flags.String("unit-state", "", "the host's record of failed-unit pages, shared with the OnFailure hook (default: unit-failures.json beside -state)")
	systemctl := flags.String("systemctl", "systemctl", "the systemctl that answers -units")
	runEnv := flags.String("run-env", "", "the engine's run.env (/var/lib/trend-investing/engines/<instance>/run.env): while it is missing or empty and nothing shows a run (no *.log in its folder, no <account>.ran marker beside -state; -account is required with it) the firing logs that it is waiting for the account's first run and skips only the journal step; every other check still runs, and the firing pings the outside heartbeat only when nothing else is wrong. With any sign of a run it is an urgent alert and a failed firing")
	journalctl := flags.String("journalctl", "journalctl", "the journal reader that gives a failed unit's last line")
	incompleteRead := flags.String("incomplete-read", "", "the account adapter's incomplete-read episode record (/var/lib/trend-investing/adapters/<instance>/pending.json.incomplete-read), read only: one urgent page once a start-up or reconnect read has stayed incomplete for 60 minutes and one at once for each delivery waiting behind it, each once per episode; no record is no episode, and one that cannot be read is said once (ADR 0025, amended 2026-12-14)")
	maintenanceFile := flags.String("maintenance", "", "the host's maintenance window marker (default: /run/ti-maintenance/maintenance.json, written by ti-maintenance): while a window is open, operational unit failures and a logged-out Gateway are recorded and not paged, and the first firing after the window closes pages what is still wrong; a capital-safety failure is never held and, like any failed trading unit not held, stops the outside heartbeat")
	err := flags.Parse(args)
	if err != nil {
		return err
	}
	if *journalPath == "" || *statePath == "" {
		return errors.New("reporter: -journal and -state are required")
	}
	if *gatewayOwner != "" && *accountName == "" {
		return errors.New("reporter: -gateway-owner needs -account: one account's reporter owns the host's Gateway check")
	}
	if *runEnv != "" && *accountName == "" {
		return errors.New("reporter: -run-env needs -account: the first-run marker is the account's own, named by it, and a name taken from the state file could be shared by two accounts")
	}
	if *sessions < 2 {
		return errors.New("reporter: -heartbeat-sessions must be at least 2: a session's close is counted before the engine writes that session's records, so 1 would page on every trading day")
	}
	if *ackWithin <= 0 {
		return errors.New("reporter: -ack-within must be positive: an order is acknowledged some time after its commit, so a bound of zero would page on every order")
	}
	if *sendTimeout <= 0 {
		return errors.New("reporter: -send-timeout must be positive: a send with no bound can hold the run forever, and with it every later alert")
	}
	if *repeat <= 0 {
		return errors.New("reporter: -repeat-interval must be positive: an alert repeated on every run would page without pause")
	}
	tradingUnits := splitUnits(*units)
	if err := checkTradingUnits("-units", tradingUnits); err != nil {
		return err
	}
	resolveOnly := splitUnits(*resolveUnits)
	if err := checkResolveUnits(resolveOnly, tradingUnits); err != nil {
		return err
	}
	if *selfUnit != "" {
		if err := checkTradingUnits("-self-unit", []string{*selfUnit}); err != nil {
			return err
		}
	}
	// Every send is bounded, so a stalled channel fails as that channel's
	// failure, is retried next run, and never holds back the other alerts or
	// the state file.
	bounded := *client
	bounded.Timeout = *sendTimeout
	// A fault in the secrets file or in one channel's secrets sets aside only
	// what it touches: every other channel still delivers, and the run fails
	// naming each fault (ADR 0019, "Alerting").
	var failures []error
	// Only the per-instance switch disables the outside heartbeat; the URL
	// remains a credential secret (ADR 0019, "Alerting").
	heartbeatOff := getenv("TI_HEARTBEAT") == "off"
	if heartbeatOff {
		_, _ = fmt.Fprintln(out, "reporter: heartbeat: not this instance")
	}
	if *secretsFile != "" {
		var secretsErr error
		if getenv, secretsErr = withSecretsFile(getenv, *secretsFile); secretsErr != nil {
			failures = append(failures, secretsErr)
		}
	}
	policy, policyErr := loadPagingPolicy(getenv)
	if policyErr != nil {
		failures = append(failures, policyErr)
	}
	heartbeatEnv := getenv
	// run.env missing or empty means no settings, and so no log path: the
	// journal step alone is skipped for it. Whether that is a quiet wait or a
	// fault is decided once the state is loaded (runEvidence). Every other
	// step of the firing is unchanged (ADR 0019, "Alerting").
	// A firing that stops here or at buildSenders still corrects channel
	// start and send times ahead of the clock in an existing state file, and sends
	// nothing (correctBeforeExit; server.md, "After a clock step").
	runEnvEmpty := false
	if *runEnv != "" {
		empty, err := runEnvIsEmpty(*runEnv)
		if err != nil {
			return errors.Join(append(failures, err, correctBeforeExit(*statePath, now(), out))...)
		}
		runEnvEmpty = empty
	}
	senders, faults, err := buildSenders(*channels, getenv, &bounded, out)
	if err != nil {
		return errors.Join(append(failures, err, correctBeforeExit(*statePath, now(), out))...)
	}
	for _, f := range faults {
		failures = append(failures, f.err)
	}
	setAside := unavailable(faults)
	withRedaction(senders, secretValues(getenv, *secretsFile))
	// systemd is asked once for the trading units, at the start of the firing,
	// before anything is delivered (the data job is asked again, under the
	// unit-failure record's lock, by unitStep): a unit that fails while the firing runs is paged by its
	// hook, and its page is newer than this sample, so it is never resolved
	// on the sample's word (ADR 0019, "Alerting").
	sampledAt := now()
	unitSamples, unitsErr := sampleUnits(*systemctl, tradingUnits)
	if unitsErr != nil {
		failures = append(failures, unitsErr)
	}
	failedNow := map[string]bool{}
	for _, unit := range tradingUnits {
		failedNow[unit] = unitSamples[unit].failed
	}
	st, err := loadFiringState(*statePath)
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	seen, sent, repeats, baselines, refusedCounts := st.seen, st.sent, st.repeats, st.baselines, st.refused
	// A refused count fails the firing but holds back no page: it is kept in
	// every save and never used (ADR 0019, "Alerting": a page is never
	// withheld; alerts-and-dashboard.md, "The delivery rules").
	if len(refusedCounts) > 0 {
		failures = append(failures, fmt.Errorf("reporter: %d repeat counts in the state file are refused, kept and not used (%s): %w", len(refusedCounts), *statePath, st.countRefusal("")))
	}
	// The issue tracker's records (a repeat's comment, a close retry, an
	// abandoned issue) cannot be read as absent: a repeat counted as the first
	// is taken as already posted, a close retry would close or retry without
	// bound, and an unclosed record's absence lets the abandoned issue absorb
	// the next incident. So a refused count under the tracker sets it aside
	// for the firing, and the other channels page that it is (ADR 0019,
	// "Alerting": fail closed).
	trackerErr := st.countRefusal(issuesChannel)
	const recordsMessage = "its records in the state file are refused (%w), so nothing is written to it until they are corrected"
	// Keep the original incident key across both causes until every refused
	// tracker count is corrected (alerts-and-dashboard.md, "The delivery rules").
	recordsErr := fmt.Errorf(recordsMessage, errCountOutOfRange)
	if trackerErr != nil && slices.ContainsFunc(senders, func(s sender) bool { return s.name() == issuesChannel }) {
		senders = slices.DeleteFunc(senders, func(s sender) bool { return s.name() == issuesChannel })
		fault := channelFault{channel: issuesChannel, records: true, err: fmt.Errorf(recordsMessage, trackerErr)}
		faults = append(faults, fault)
		setAside = append(setAside, fault)
		// The run's error names the channel set aside, as every other
		// set-aside does: with no channel left, no page can say it.
		failures = append(failures, fmt.Errorf("reporter: the %s channel is set aside: %w", issuesChannel, fault.err))
	}
	// stateNote is the fixed note every account page of the firing carries
	// once a state write failed: the first failure sets it, and noted reads
	// it at each send (deliverNoted), so every page after a failed save says
	// so, whichever save it was, a routing save or one between two channels
	// of the same alert included (ADR 0019, "Alerting": a page is never
	// withheld, and a state that cannot be saved is said; server.md, "After
	// a clock step").
	stateNote := ""
	setNote := func(note string) {
		if stateNote == "" {
			stateNote = note
		}
	}
	// Until a write succeeds, a corrected reminder is due at once under
	// the paging policy. Otherwise each failed firing could restart its
	// wait (docs/manual/server.md, "After a clock step"; ADR 0019, "Alerting").
	var unsavedSends []string
	record := func() error {
		err := saveState(*statePath, seen, sent, keepRefused(repeats, refusedCounts), baselines)
		if err != nil {
			setNote(stateNotWritten)
		} else {
			unsavedSends = nil
		}
		return err
	}
	// A maintenance window is open for this firing only if it was open when
	// the firing started and is still open at the moment of each decision it
	// holds (windowNow, asked at that moment with the clock at that moment):
	// one that ends mid-firing holds nothing from then on.
	windowFile := maintenancePath(*maintenanceFile)
	windowUntil, windowProblem, windowPrint, windowMarker := windowRead(windowFile, sampledAt)
	windowOpen := !windowUntil.IsZero()
	windowNow := func() time.Time {
		if !windowOpen {
			return time.Time{}
		}
		return windowEnd(windowFile, now())
	}
	// A marker that is there and is not a window is said once, never paged.
	if windowProblem != "" && !seen[channelKey("marker-note", windowPrint)] {
		seen[channelKey("marker-note", windowPrint)] = true
		_, _ = fmt.Fprintln(out, "reporter: the maintenance marker "+windowProblem+"; it counts as no window, so nothing is held (said once for this content)")
	}
	// The firing waits only on proof that the account has never run: nothing
	// shows a run but the missing settings file. Any sign of one is a fault.
	var lostRunEnv error
	marker := ranMarkerPath(*statePath, *accountName)
	waiting := false
	if runEnvEmpty {
		if sign := runEvidence(filepath.Dir(*runEnv), marker); sign != "" {
			lostRunEnv = fmt.Errorf("reporter: the run's settings file is missing but a run exists: %s is missing or empty and %s", *runEnv, sign)
		} else {
			waiting = true
			_, _ = fmt.Fprintln(out, "reporter: waiting for the account's first run: "+*runEnv+" is missing or empty (start the engine once)")
		}
	}
	start := now()
	// Use the earlier wall clock so a step during unit checks cannot hide
	// a future time. Strip the monotonic reading before comparing the two
	// (docs/manual/server.md, "After a clock step").
	earlier := start.Round(0)
	if sampledAt.Before(earlier) {
		earlier = sampledAt.Round(0)
	}
	hadZero := hasZero(baselines)
	corrected, unsavedSends := st.correctFutureTimes(earlier, out)
	pruned := pruneReceipts(seen, sent, repeats, start)
	if pruned && !corrected {
		if err := record(); err != nil {
			failures = append(failures, err)
		}
	}
	// A new baseline is on disk before any delivery starts, so a run stopped
	// midway (systemd stops one at its TimeoutStartSec) cannot leave the next
	// run to take a later one and drop what the log recorded between the two.
	// Save corrections with any pruning and additions in the first write.
	// If that fails, nothing is withheld: delivery goes on from the corrected
	// start times in memory, so an alert logged before the old start time
	// reaches the owner at this firing; every account page says the state
	// could not be saved (record sets the note), and the firing fails, so
	// no heartbeat is pinged and the unit's failure hook pages. The old start
	// time stays on disk until a save succeeds (server.md, "After a clock
	// step"; ADR 0019, "Alerting": a page is never withheld). Unsaved
	// additions are dropped, so those channels are sent the whole log rather
	// than a cutoff the next firing would move later. A loaded present zero
	// is still the one on disk, so its folder is flushed again, as
	// correctBeforeExit does.
	added := baseline(baselines, seen, senders, setAside, channelBaseline(start))
	if corrected || len(added) > 0 {
		if err := record(); err != nil {
			failures = append(failures, err)
			for _, name := range added {
				delete(baselines, name)
			}
			if corrected && hadZero {
				if err := syncDir(*statePath); err != nil {
					failures = append(failures, err)
				}
			}
		}
	}
	// A present zero loaded from the state file may stand on a rename whose
	// folder flush failed, so its folder is flushed again before the first
	// delivery, so that a power cut does not bring back the start time it
	// replaced. A flush that succeeds is the best evidence the reporter has;
	// a disk that misreports a flush can still lose the rename (server.md,
	// "After a clock step"). A correction saved above flushed it already. If
	// the flush fails, every page is still delivered; the account's alerts
	// and the state-at-start page say so (withStateNotSaved), the firing's other
	// pages are not marked, and the firing fails (ADR 0019, "Alerting": a
	// page is never withheld; server.md, "After a clock step").
	if !corrected && hasZero(baselines) {
		if err := syncDir(*statePath); err != nil {
			failures = append(failures, err)
			setNote(stateNotFlushed)
		}
	}
	noted := func() string { return stateNote }
	label := *accountName
	if label == "" {
		label = filepath.Base(*journalPath)
	}
	var (
		info      os.FileInfo
		statErr   error
		history   report.History
		envelopes []event.Envelope
		account   string
		alerts    []report.Alert
		refused   error
	)
	switch {
	case waiting:
	case lostRunEnv != nil:
		refused = lostRunEnv
	default:
		info, statErr = os.Stat(*journalPath)
		history, envelopes, account, alerts, refused = journalReader(*journalPath, *accountName, now(), *ackWithin, seen)
		if account != "" {
			label = account
			withPhoneAccount(senders, account)
		}
		if refused == nil && *runEnv != "" {
			if err := writeRanMarker(marker); err != nil {
				failures = append(failures, err)
			}
		}
	}
	// Every records set-aside key in seen or sent, under every label: a
	// firing with no refused tracker count ends them, and each one's
	// requested Pushover cancel is retried after this firing's pages
	// (cancelAsideReceipts).
	asideKeys := recordsAsideKeys(seen, sent, recordsErr)
	if trackerErr == nil && len(asideKeys) > 0 {
		// A firing that loads no refused tracker count ends the records
		// set-aside incident, so the next refused count pages again (ADR 0019,
		// "Alerting": once per incident, a page is never withheld). The page
		// went out under whichever label its firing had (the journal's
		// account, the -account instance, or the journal file's name), so it
		// ends under every label. Every paging channel's delivery record is
		// dropped here, before any page of the firing, whether or not its
		// channel works; only the Pushover receipt and its cancel request
		// are kept (forgetAlert), so the emergency is cancelled after the
		// pages. The end is saved at once. If that save fails, the state file
		// still holds the delivery records and the next firing ends the
		// incident again from them; if the firing stops after the save, the
		// next firing finds the kept receipt and its cancel request.
		for _, key := range asideKeys {
			queueReceiptCancellations(seen, key, false)
			forgetAlert(key, map[string]bool{issuesChannel: true}, seen, sent, repeats)
		}
		if err := record(); err != nil {
			failures = append(failures, err)
		}
	}
	examined := false
	var forgotten []string
	// forgot is whether a forget below removed any record, and closesUnsaved
	// whether any save required for the account closes failed.
	forgot, closesUnsaved := false, false
	withIssueEvidence(senders, *journalPath)
	withIssueRecords(senders, repeats)
	if !waiting && refused == nil {
		var restored, current string
		var repeated string
		restored, current, examined, repeated = restoredLogNewer(*journalPath)
		if repeated != "" {
			alerts = append(alerts, logRepeatsKeyAlert(account, repeated, now()))
		}
		if restored != "" {
			alerts = append(alerts, report.RestoredLogNewerAlert(account, restored, current, now()))
		}
	}
	if !waiting && refused == nil && history.Broken == nil {
		// A whole chain clears every break delivered for the account, so a
		// break after a repair is a new incident (ADR 0019, "Alerting":
		// once per incident).
		forgot = forget(report.HistoryUnavailableKeyPrefix(account), seen, sent, repeats) || forgot
		forgotten = append(forgotten, report.HistoryUnavailableKeyPrefix(account))
	}
	// A break at a link withdraws every other kind's alert at exactly that
	// link, by exact key: an unreadable earlier log's key begins the key of
	// one that repeats a key (alerts-and-dashboard.md, "The history across
	// restarts"). It is worked out at every firing with a break, so a firing
	// stopped before its close is finished by the next. The forget is saved
	// before any page; a save that fails is said in the alert and fails the
	// firing, and the alert is still delivered (ADR 0019, "Alerting": a page
	// is never withheld).
	var superseded []string
	currentHistory := ""
	if i := slices.IndexFunc(alerts, func(a report.Alert) bool { return a.Kind == report.KindHistoryUnavailable }); !waiting && refused == nil && history.Broken != nil && i >= 0 {
		currentHistory = alerts[i].Key
		superseded = report.HistorySupersededKeys(account, history.Broken)
		// The close is pending before the forget is saved, so a stop between
		// the two cannot lose it, and it is saved before GitHub closes. Only
		// an unsaved forget can send the earlier alert again; an unsaved
		// close alone is said by stateNotWritten.
		kept := keepClosesPending(nil, superseded, seen, repeats)
		if removed := supersedeHistory(currentHistory, superseded, seen, sent, repeats); removed || kept {
			if err := record(); err != nil {
				failures = append(failures, err)
				closesUnsaved = true
				if removed {
					alerts[i].Body += " " + historyStateNotSaved
				}
			}
		}
	}
	wholeChain := !waiting && refused == nil && history.Broken == nil
	// A restored-log or incomplete-read issue whose alert this firing finds
	// again closes as current again, never as cleared (alerts-and-dashboard.md,
	// "How an issue closes").
	closingLine := func(key string) string {
		if retriedFamily(key) != string(report.KindHistoryUnavailable) && slices.ContainsFunc(alerts, func(a report.Alert) bool { return a.Key == key }) {
			return currentAgainLine
		}
		return historyClosingLine(key, currentHistory, superseded, wholeChain)
	}
	if !waiting && refused == nil && examined && !slices.ContainsFunc(alerts, func(a report.Alert) bool { return a.Kind == report.KindRestoredLogNewer }) {
		// A folder examined with no log newer than the current run clears
		// the restored-log alerts delivered for the account, so the same log restored wrongly again
		// is a new incident (ADR 0019, "Alerting": once per incident).
		forgot = forget(report.RestoredLogNewerKeyPrefix(account), seen, sent, repeats) || forgot
		forgotten = append(forgotten, report.RestoredLogNewerKeyPrefix(account))
	}
	// The heartbeat is checked first so a refused journal's alert can say
	// whether liveness is monitored.
	var heartbeat []report.Alert
	unchecked := ""
	switch {
	case waiting:
	case lostRunEnv != nil:
		unchecked = "the settings file that names the journal is missing"
	case statErr != nil:
		unchecked = "the journal file has no modification time to check"
	default:
		a, lost, err := report.HeartbeatAlert(label, info.ModTime(), now(), *sessions)
		if err != nil {
			// A check the calendar cannot answer is as silent as the lost
			// heartbeat it would have caught, so it reaches a person too.
			unchecked = "the calendar cannot answer: " + err.Error()
			failures = append(failures, err)
			heartbeat = append(heartbeat, report.HeartbeatUncheckedAlert(label, err, now()))
		} else if lost {
			heartbeat = append(heartbeat, a)
		}
	}
	if refused != nil {
		// A journal that cannot be read must not silence the one path that
		// reaches a person (ADR 0019, "Alerting"): the failure is itself an
		// alert, the heartbeat is checked where it can be, and the error is
		// returned.
		failures = append(failures, refused)
		if lostRunEnv != nil && errors.Is(refused, lostRunEnv) {
			alerts = []report.Alert{report.RunEnvMissingAlert(label, refused, unchecked, now())}
		} else {
			alerts = []report.Alert{report.JournalRefusedAlert(label, refused, unchecked, now())}
		}
	}
	alerts = append(alerts, heartbeat...)
	for _, f := range faults {
		a := f.alert(label, now())
		if f.records {
			a.Key = report.ChannelRecordsRefusedAlert(label, f.channel, recordsErr, a.At).Key
		}
		alerts = append(alerts, a)
	}
	// The adapter's episode record is read whatever became of the journal: a
	// refused journal must not also silence the adapter's wait (ADR 0019,
	// "Alerting").
	if *incompleteRead != "" {
		instance := *accountName
		if instance == "" {
			instance = label
		}
		paged, ended := incompleteReadAlerts(*incompleteRead, instance, now())
		alerts = append(alerts, paged...)
		for _, prefix := range ended {
			forgot = forget(prefix, seen, sent, repeats) || forgot
		}
		forgotten = append(forgotten, ended...)
	}
	// A fault can return before GitHub can close its issue: a refused count
	// or a missing token sets GitHub aside, or the firing stops after a
	// delivery saves the forget. Keep the old issue's close pending without
	// spending a try, so the recurrence gets its own issue
	// (alerts-and-dashboard.md, "One issue per alert" and "How an issue
	// closes"). It and every forget are saved at once, so a firing that
	// delivers nothing still has them on disk before GitHub closes the
	// issue, even when the close was already pending. A save that fails is
	// said on every later page and fails the firing, and no page is held
	// back; it also holds the closes of this firing (fail closed): the
	// issues stay open, and a later firing closes them.
	if kept := keepClosesPending(forgotten, superseded, seen, repeats); kept || forgot {
		if err := record(); err != nil {
			failures = append(failures, err)
			closesUnsaved = true
		}
	}
	// Each delivery is saved as soon as a channel takes it, so a run stopped
	// before it ends (systemd stops one at its TimeoutStartSec) makes the
	// next run send again at most the one alert on the one channel that had
	// taken it but was not yet saved: delivery is at-least-once, so ntfy and
	// Pushover post it twice, and a GitHub issue is opened once by its key
	// (ADR 0019, "Alerting"). The state is saved once more at the end, so the
	// file exists after a run that delivered nothing.
	at := now()
	unitStatePath := *unitState
	if unitStatePath == "" {
		unitStatePath = filepath.Join(filepath.Dir(*statePath), "unit-failures.json")
	}
	// Every alert reaches the channels that page before any reaches an issue
	// tracker, so a slow or failing tracker never holds back a page (ADR
	// 0019, "Alerting": one channel's fault must not silence another).
	paging, trackers := splitTrackers(senders)
	// A failed trading unit is part of the standing told to a new channel,
	// unless the paging policy or maintenance holds that failure.
	stateAtStartUnits := sortedUnits(tradingUnits, failedNow)
	// Operational unit incidents have their own durable escalation clock;
	// the capital-safety standing must not bypass it (alerts-and-dashboard.md,
	// "Paging invariant"). The firing is classified once, from its unit
	// sample, and is near when the sample or this later reading is: a firing
	// that samples a failed engine before 16:00 ET and delivers after it
	// neither holds the failure nor routes it to fewer channels, and the one
	// value serves every hold and the unit route (alerts-and-dashboard.md,
	// "Maintenance windows": fail closed).
	near := sessionNear(sampledAt) || sessionNear(at)
	if !near && (policy.session || policy.after > 0 || !policy.schedule.WindowEnd(at).IsZero()) {
		stateAtStartUnits = nil
	}
	stateAtStartUnits = slices.DeleteFunc(stateAtStartUnits, func(unit string) bool {
		return !holdFor(unitFailure(unit), near, windowNow).IsZero()
	})
	for _, group := range [][]sender{paging, trackers} {
		if len(group) == 0 {
			continue
		}
		if !waiting && refused == nil {
			if err := tellStateAtStart(group, envelopes, alerts, baselines, seen, sent, repeats, at, *repeat, stateAtStartUnits, record, noted); err != nil {
				failures = append(failures, err)
			}
		}
		for _, a := range report.Fresh(alerts, nil) {
			if a.Ended {
				continue // over, so no page to any channel (report.Alert.Ended)
			}
			if until := holdFor(a, near, windowNow); !until.IsZero() {
				holdAlert(sent, until, at, a.Key)
				continue
			}
			current, starting := sendersFor(group, a, baselines, seen)
			if err := deliverNoted(current, a, seen, sent, repeats, at, *repeat, record, policy, noted, unsavedSends...); err != nil {
				failures = append(failures, err)
			}
			if len(starting) > 0 {
				marked := a
				marked.Title = report.StateAtStartTitle + a.Title
				if err := deliverNoted(starting, marked, seen, sent, repeats, at, *repeat, record, policy, noted); err != nil {
					failures = append(failures, err)
				}
			}
		}
	}
	var closes issueCloses
	failures = append(failures, policy.flexTokenStep(*accountName, *cashLedger, senders, setAside, &closes, seen, sent, repeats, at, record, unsavedSends...)...)
	failures = append(failures, policy.flexReadingStep(*accountName, *cashLedger, senders, setAside, &closes, seen, sent, repeats, at, now, record)...)
	if err := record(); err != nil {
		failures = append(failures, err)
	}
	// A failed trading unit is paged by the OnFailure hook at the moment it
	// fails; this firing pages a failure episode the hook missed and resolves
	// the page of a unit not failed at the sample. A trading unit systemctl
	// gave no usable answer for (it could not be run or timed out, or its
	// ActiveState is empty or not one systemd defines) checked nothing, so the
	// whole step is skipped at this firing: no page is resolved on its word,
	// and no resolve-only unit is asked again under the record's lock, which
	// the hook also waits on; unitsErr has already failed the firing, so the
	// heartbeat is withheld (ADR 0019, "Alerting": fail closed).
	// Whether the unit-failure record was there at the unit step, by a look
	// just before it and one just after; any fault but not-exist counts as
	// there. A record there and missing at the ping withholds the ping
	// (alerts-and-dashboard.md, "The unit record at the ping").
	recordAtUnitStep := false
	recordThere := func() bool {
		_, err := os.Lstat(unitStatePath)
		return !errors.Is(err, fs.ErrNotExist)
	}
	if unitsErr == nil && len(tradingUnits)+len(resolveOnly) > 0 {
		recordAtUnitStep = recordThere()
		soft, hard := unitStep(unitStatePath, tradingUnits, resolveOnly, unitSamples, sampledAt, *journalctl, secretValues(getenv, *secretsFile), senders, setAside, now(), now, near, *repeat, windowNow, func(unit string) (unitSample, error) {
			samples, err := sampleUnitsFor(*systemctl, []string{unit}, "the trading units were checked; only this resolve-only unit's resolve and backup page are skipped at this firing")
			return samples[unit], err
		}, func(line string) { _, _ = fmt.Fprintln(out, "reporter: "+line) }, policy)
		recordAtUnitStep = recordAtUnitStep || recordThere()
		if soft != nil {
			_, _ = fmt.Fprintln(out, "reporter: a resolve-only unit's (a job's or the Gateway port guard's) page or resolve could not be completed and is retried at the next firing: "+soft.Error())
		}
		if hard != nil {
			failures = append(failures, hard)
		}
	}
	// The clock check comes after every incident alert is sent, so a slow or
	// hung check never holds one back (ADR 0019, "Alerting"; its bounds are in
	// clock.go). The clock is the host's: its state is shared by every
	// reporter instance on the host.
	var clock *report.ClockCheck
	if *clockCheck != "" {
		c, err := clockStep(hostClockPath(*clockState, *statePath), *clockCheck, hostName(), senders, setAside, now, *repeat)
		clock = c
		if err != nil {
			failures = append(failures, err)
		}
	}
	// One reporter owns each Gateway's check (docs/manual/server.md,
	// "The Traditional IRA's Gateway"; ADR 0019, "Alerting").
	gateway, gatewayErr := selectGateway(*accountName, *gatewayOwner, *gatewayInstanceEnv, *gatewayState, *statePath, *gatewayAdapters, getenv)
	if gatewayErr != nil {
		failures = append(failures, gatewayErr)
	} else if gateway.enabled {
		if err := gateway.target.step(gateway.path, gatewayJournalChecker(*journalctl, gateway.units, gateway.target), gatewayUnitSampler(*systemctl, gateway.target), hostName(), gateway.sched, windowNow, unitStatePath, func(line string) { _, _ = fmt.Fprintln(out, "reporter: "+line) }, senders, setAside, now, policy); err != nil {
			failures = append(failures, err)
		}
	}

	// A summary that cannot be built is reported, but never holds back the
	// incident alerts: they are what ADR 0019 requires to reach a person.
	// The notice that the summary has no channel is the account's, keyed by
	// the account the journal names, so it is said only when the journal
	// reads, as the summary itself is sent only then.
	if *summary && !waiting && refused == nil {
		if err := saySummaryRoute(senders, setAside, &closes, account, out, seen, sent, repeats, at, *repeat, record); err != nil {
			failures = append(failures, err)
		}
	}
	if *summary && !waiting && refused == nil {
		// The ledger is taken only from the account's own flex/<instance>
		// folder, the instance of the engine directory the journal is in
		// (report.LoadCashLedgerFor).
		ledger := report.LoadCashLedgerFor(*cashLedger, filepath.Base(filepath.Dir(*journalPath)), os.ReadFile)
		costs := report.LoadCostLedgerFor(*cashLedger, filepath.Base(filepath.Dir(*journalPath)), os.ReadFile)
		a, due, err := summaryAlert(history, ledger, costs, envelopes, *date, *benchmark, clock)
		switch {
		case err != nil:
			failures = append(failures, fmt.Errorf("reporter: the daily summary was not sent: %w", err))
		case due:
			for _, notice := range alerts {
				if notice.Kind == kindAccountChanged {
					a.Body += "Equity vs " + *benchmark + ": " + notice.Body + "\n"
				}
			}
			// The data job's last run is information only: reading it fails
			// nothing (docs/manual/market-data.md, "The daily data job").
			if unit := dataJobUnitFor(*accountName, resolveOnly); unit != "" {
				a.Body += dataJobSummaryLine(*systemctl, *journalctl, unit) + "\n"
			}
			a.Body += report.OpenInformation(alerts) + notDelivering(setAside)
			if err := deliver(senders, a, seen, sent, repeats, at, *repeat, record, policy); err != nil {
				failures = append(failures, err)
			}
		}
	}
	failures = append(failures, cancelAsideReceipts(senders, asideKeys, seen, now())...)
	// Save the account record once more when any account issue is due to
	// close, a close already pending from an earlier firing included, so
	// none closes unless this firing's state is saved. All delivery
	// attempts are over so no page waits on this save (ADR 0019,
	// "Alerting"; alerts-and-dashboard.md, "How an issue closes").
	saveBeforeClose := len(closes.keys) > 0 || closesDue(senders, forgotten, superseded, seen, repeats) || hasIssuesSender(senders) && slices.ContainsFunc(alerts, func(a report.Alert) bool {
		return acknowledgedCloseDue(a, seen)
	})
	if saveBeforeClose {
		if err := record(); err != nil {
			failures = append(failures, err)
			closesUnsaved = true
		}
	}
	// No account issue closes if a required save failed or the state
	// folder cannot be flushed: a save whose folder flush failed has
	// already replaced the file, so a close loaded from it may stand on no
	// flushed save. A power cut after such a close would leave the fault's
	// phone records on disk beside a closed issue, and its return would
	// reach no one. A flush that fails fails the firing and spends no close
	// try; a later firing closes them (alerts-and-dashboard.md, "How an
	// issue closes"; server.md, "What can still undo a correction").
	if closesUnsaved {
		_, _ = fmt.Fprintln(out, "reporter: the state could not be saved before the issues were closed, so no forgotten issue closed, nor any Flex, summary-notice or acknowledged issue, at this firing; a later firing closes them")
	} else if err := syncDir(*statePath); err != nil {
		failures = append(failures, err)
		if saveBeforeClose {
			_, _ = fmt.Fprintln(out, "reporter: the state folder could not be flushed to disk before the issues were closed, so no forgotten issue closed, nor any Flex, summary-notice or acknowledged issue, at this firing; a later firing closes them")
		} else {
			_, _ = fmt.Fprintln(out, "reporter: the state folder could not be flushed to disk at the end of the firing")
		}
	} else {
		// An issue keeps its first closing comment. Acknowledgements take
		// precedence over forgotten alerts ("How an issue closes").
		if err := closeAcknowledged(senders, alerts, seen); err != nil {
			failures = append(failures, err)
		}
		if err := closeForgotten(senders, forgotten, superseded, closingLine, seen, sent, repeats); err != nil {
			failures = append(failures, err)
		}
		failures = append(failures, closes.close(senders, seen, sent, repeats)...)
	}
	if err := record(); err != nil {
		failures = append(failures, err)
	}
	// A clean firing resolves earlier failures of this reporter, paging
	// any that the hook could not deliver (ADR 0019, "Alerting").
	if *selfUnit != "" && len(failures) == 0 {
		if err := clearUnit(unitStatePath, *selfUnit, getenv("INVOCATION_ID"), *journalctl,
			secretValues(getenv, *secretsFile), senders, setAside, at, now, *repeat, policy.classified(near)); err != nil {
			failures = append(failures, err)
		}
	}
	// The outside heartbeat is last, and only for a firing that finished
	// without a fault and found no trading unit failed unless maintenance
	// holds that failure: a ping means every step ran and the engine and the
	// reporter are healthy (ADR 0019, "Alerting": the outside heartbeat;
	// alerts-and-dashboard.md, "Maintenance windows"). The hold is judged
	// with the firing's classification and the clock at the ping, so a
	// failure the unit step paged after the session became near never counts
	// as held here. A ping that fails is logged by pingHeartbeat and never
	// fails the run.
	if err := errors.Join(failures...); err != nil {
		return err
	}
	// The ping also waits on the host clock evidence, judged first so the
	// hold below is taken with the clock after the wait
	// (alerts-and-dashboard.md, "The clock at the ping").
	if heartbeatOff || !heartbeatClockGate(heartbeatEnv, out, func() string {
		return clockAtPing(*clockCheck, hostClockPath(*clockState, *statePath), now)
	}) {
		return nil
	}
	pingNear := near || sessionNear(now())
	for unit, failed := range failedNow {
		if failed && holdFor(unitFailure(unit), pingNear, windowNow).IsZero() {
			return nil
		}
	}
	// Last, one look at the unit-failure record under its lock: an incident
	// the hook recorded during the firing on a unit sampled healthy withholds
	// the ping (alerts-and-dashboard.md, "The unit record at the ping").
	if len(tradingUnits) > 0 {
		if reason := unitsAtPing(unitStatePath, tradingUnits, failedNow, recordAtUnitStep, windowUntil); reason != "" {
			_, _ = fmt.Fprintf(out, "reporter: heartbeat withheld: %s (the next firing tries again)\n", reason)
			return nil
		}
	}
	// The hold of a failed unit is judged once more after the record's
	// tries: it stands only under the very marker read at the firing's start,
	// still open now, and with the session not near now
	// (alerts-and-dashboard.md, "Maintenance windows"). The marker is read
	// without any lock.
	pingWindow := func() time.Time {
		if !windowOpen {
			return time.Time{}
		}
		until, _, _, marker := windowRead(windowFile, now())
		if until.IsZero() || !bytes.Equal(marker, windowMarker) {
			return time.Time{}
		}
		return until
	}
	pingNearAfter := near || sessionNear(now())
	for unit, failed := range failedNow {
		if failed && holdFor(unitFailure(unit), pingNearAfter, pingWindow).IsZero() {
			_, _ = fmt.Fprintf(out, "reporter: heartbeat withheld: %s (the next firing tries again)\n", heldDidNotStand)
			return nil
		}
	}
	pingHeartbeat(heartbeatEnv, &bounded, out)
	return nil
}

// baseline gives every delivery channel with no record in the state file the
// baseline time: a channel that has no baseline yet and has taken nothing,
// whether the state file is new or the channel was just named. A channel set
// aside is baselined too, so what it missed while set aside reaches it once
// it works. A channel already in the state file keeps what it has. It
// returns the channels it baselined.
func baseline(baselines map[string]time.Time, seen map[string]bool, senders []sender, setAside []channelFault, at time.Time) (added []string) {
	names := make([]string, 0, len(senders)+len(setAside))
	for _, s := range senders {
		if _, echo := s.(echoOnly); !echo {
			names = append(names, s.name())
		}
	}
	for _, f := range setAside {
		names = append(names, f.channel)
	}
	for _, name := range names {
		if _, ok := baselines[name]; ok || hasKeys(seen, name) {
			continue
		}
		baselines[name] = at
		added = append(added, name)
	}
	return added
}

// hasKeys reports whether the channel has taken any alert.
func hasKeys(seen map[string]bool, channel string) bool {
	for k := range seen {
		if strings.HasPrefix(k, channel+"|") {
			return true
		}
	}
	return false
}

// sendersFor returns the senders alert a may go to now. To a channel whose
// baseline is after the event the alert reports, the alert is history and is
// not sent, unless it is still open (standing or repeating, not acknowledged): then it
// is in force, not history, and is in starting, to be sent marked as the
// state at reporter start until the channel has taken it, and in current
// after that, so it repeats as usual (ADR 0019, "Alerting"). An alert with no
// event time is current. A corrected (zero) baseline has no history
// cutoff (server.md, "After a clock step").
func sendersFor(senders []sender, a report.Alert, baselines map[string]time.Time, seen map[string]bool) (current, starting []sender) {
	for _, s := range senders {
		if _, echo := s.(echoOnly); !echo {
			if b, ok := baselines[s.name()]; ok && !b.IsZero() && !a.At.IsZero() && a.At.Before(b) {
				switch {
				case (!a.Repeat && !a.Standing) || a.Acknowledged:
				case seen[channelKey(s.name(), a.Key)]:
					current = append(current, s)
				default:
					starting = append(starting, s)
				}
				continue
			}
		}
		current = append(current, s)
	}
	return current, starting
}

// tellStateAtStart sends the account's standing (report.StateAtStartAlert)
// once to each channel whose baseline follows the log's first event or
// was corrected to zero (ADR 0019, "Alerting"; server.md, "After a clock
// step"). Record a quiet standing too, so a later incident reaches the
// channel only as itself. Once note answers, each page of the standing sent
// after that says the reporter's state could not be saved (deliverNoted).
func tellStateAtStart(senders []sender, envelopes []event.Envelope, alerts []report.Alert, baselines map[string]time.Time, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, at time.Time, every time.Duration, failedUnits []string, record func() error, note func() string) error {
	var first time.Time
	for _, e := range envelopes {
		if first.IsZero() || e.EventTime.Before(first) {
			first = e.EventTime
		}
	}
	a, inForce, err := report.StateAtStartAlert(envelopes, alerts)
	if err != nil {
		return err
	}
	// A trading unit that systemd shows failed is part of what is in force.
	a, inForce = report.WithFailedUnits(a, inForce, failedUnits)
	var due []sender
	for _, s := range senders {
		if _, echo := s.(echoOnly); echo {
			continue
		}
		b, ok := baselines[s.name()]
		if !ok || (!b.IsZero() && !first.Before(b)) || seen[channelKey(s.name(), a.Key)] {
			continue
		}
		due = append(due, s)
	}
	if len(due) == 0 {
		return nil
	}
	if !inForce {
		for _, s := range due {
			seen[channelKey(s.name(), a.Key)] = true
		}
		return record()
	}
	// No paging policy: the standing is capital-safety, which the policy sends
	// to every channel at once (alerts-and-dashboard.md, "Paging invariant").
	// The caller leaves out the failed units whose own page the policy delays.
	return deliverNoted(due, a, seen, sent, repeats, at, every, record, nil, note)
}

// withStateNotSaved is a page delivered after the reporter's state could not
// be saved (its state file could not be written, or its folder flushed): its
// title starts with report.StateNotSavedTitle, outermost, since Pushover
// sends no body (as the Gateway's own "State not saved." title does), and its
// body and public body end with note (stateNotWritten or stateNotFlushed).
// It is applied once per page. The page itself is unchanged (ADR 0019,
// "Alerting": a page is never withheld, and a state that cannot be saved is
// said).
func withStateNotSaved(a report.Alert, note string) report.Alert {
	a.Title = report.StateNotSavedTitle + a.Title
	add := func(text string) string {
		if text == "" {
			return note
		}
		return text + " " + note
	}
	a.Body = add(a.Body)
	if a.PublicBody != "" {
		a.PublicBody = add(a.PublicBody)
	}
	return a
}

// sortedUnits are the units of list that failed, in list order.
func sortedUnits(list []string, failed map[string]bool) []string {
	var out []string
	for _, u := range list {
		if failed[u] {
			out = append(out, u)
		}
	}
	return out
}

// summaryNoChannelPrefix begins the key of the notice that the daily summary
// has no channel.
const summaryNoChannelPrefix = "summary-no-channel:"

// saySummaryRoute tells the owner, once, on the incident channels, that the
// daily summary is not sent because no channel takes it: it carries
// balances, which go only to the owner's own ntfy server. The owner's only
// eyes are the channels, so the notice is a routine message on them, not a
// line in the unit's output alone (ADR 0019, "Alerting"); it carries no
// balance, and is shown in the unit's output (out, or the stdout echo when
// named) while no channel has it yet. A server of the owner's own that takes
// the summary clears the notice, so it returns if the server is later left
// out or set aside. The GitHub delivery stays on record until the close
// after the save and flush (alerts-and-dashboard.md, "How an issue closes").
func saySummaryRoute(senders []sender, setAside []channelFault, closes *issueCloses, account string, out io.Writer, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, at time.Time, every time.Duration, record func() error) error {
	for _, s := range senders {
		if t, ok := s.(summaryTaker); ok && t.takesSummary() {
			return clearSummaryNotice(senders, setAside, closes, seen, sent, repeats, at)
		}
	}
	a := report.Alert{
		Key: summaryNoChannelPrefix + account, Kind: kindSummaryNoChannel, Severity: report.Routine, AccountID: account,
		Title: account + ": the daily summary has no channel: name your own ntfy server",
		Body: "Incident alerts are unaffected, but the daily summary is not sent. It carries your balances, which go only to your own ntfy server (TI_NTFY_SERVER), " +
			"never to Pushover or the public ntfy.sh relay, and no such server is named, or the one named is set aside (the channel alert says why). " +
			"Set one up: docs/manual/server.md, \"Your own ntfy server\"; until then read the summary on the dashboard. This is said once.",
	}
	// A GitHub delivery held only for its close told no one of this notice.
	held := heldClose(a.Key, seen)
	told := maps.Clone(seen)
	delete(told, channelKey(heldCloseChannel, a.Key))
	if held {
		delete(told, channelKey(issuesChannel, a.Key))
	}
	channels, heldErr := skipHeldClose(senders, a.Key, held)
	// The echo shows an alert only beside a channel that reaches someone.
	echo := func(s sender) bool { _, ok := s.(echoOnly); return ok }
	echoed := slices.ContainsFunc(channels, echo) && slices.ContainsFunc(channels, func(s sender) bool { return !echo(s) })
	if !echoed && !deliveredAnywhere(told, a.Key) {
		_, _ = fmt.Fprintln(out, "reporter: "+a.Body)
	}
	// No paging policy: this is a routine notice said once, not an incident
	// with an escalation clock (alerts-and-dashboard.md, "The delivery rules").
	return errors.Join(deliver(channels, a, seen, sent, repeats, at, every, record, nil), heldErr)
}

// clearSummaryNotice resolves and forgets every notice that the daily
// summary had no channel, channel by channel (see saySummaryRoute).
func clearSummaryNotice(senders []sender, setAside []channelFault, closes *issueCloses, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, at time.Time) error {
	keys := map[string]bool{}
	for k := range seen {
		if _, key, ok := strings.Cut(k, "|"); ok && strings.HasPrefix(key, summaryNoChannelPrefix) {
			keys[key] = true
		}
	}
	var failures []error
	for key := range keys {
		if err := closes.forget(key, senders, setAside, seen, sent, repeats, at); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// journalReader reads the journal for a firing; a test wraps it.
var journalReader = readJournal

// openJournal opens the journal a firing reads; a test replaces it to fail a
// read part-way.
var openJournal = func(path string) (io.ReadCloser, error) { return os.Open(path) }

// readJournal reads and verifies the journal and returns the history of the
// runs before it, its envelopes, its account and its alerts, including every
// venue report the engine did not read and every order to be sent not
// acknowledged within ackWithin of its commit by now, or the reason it was
// refused. Only the summary's equity comparison reads the earlier runs, so a
// broken chain of them refuses nothing: it is one more alert, delivered once
// (ADR 0019, "Alerting"). instance comes from -account, never from the
// journal's broker account ID.
//
// The file is read as a stream and a durable log is recovered once, for its
// records and for the chain of runs alike, so a firing's memory follows the
// records kept and never holds the whole log beside them (manual, "The
// reporter's memory"): on a 2 GB server a long run's log held whole, and
// recovered twice, is what got the reporter killed.
func readJournal(path, instance string, now time.Time, ackWithin time.Duration, seen map[string]bool) (history report.History, envelopes []event.Envelope, account string, alerts []report.Alert, err error) {
	f, err := openJournal(path)
	if err != nil {
		return report.History{}, nil, "", nil, fmt.Errorf("reporter: read journal %s: %w", filepath.Base(path), withoutPath(err))
	}
	defer func() { _ = f.Close() }()
	read := &faultRecorder{r: pathlessReader{f}}
	_, entries, recovery, err := report.LoadEntriesWithRecoveryFrom(read)
	if read.fault != nil {
		return report.History{}, nil, "", nil, fmt.Errorf("reporter: read journal: %w", read.fault)
	}
	if err != nil {
		return report.History{}, nil, "", nil, err
	}
	envelopes = make([]event.Envelope, len(entries))
	for i, e := range entries {
		envelopes[i] = e.Envelope
	}
	account, strategy, err := report.AccountOf(envelopes)
	if err != nil {
		return report.History{}, nil, "", nil, err
	}
	alerts, orders, err := report.JournalAlerts(envelopes, entries, instance)
	if err != nil {
		return report.History{}, nil, account, nil, err
	}
	// The orders' notices need this firing's clock, -ack-within and what was
	// delivered, so they are the reporter's to add (report.JournalAlerts);
	// the run's strategy picks the retirement notice's wording
	// (docs/manual/order-lifecycle.md).
	alerts = append(alerts, report.UnacknowledgedAlertsFor(strategy, orders, now, ackWithin, func(key string) bool { return deliveredAnywhere(seen, key) })...)
	var notice *report.Alert
	history, notice = reporterHistory(path, recovery, account, now)
	if notice != nil {
		alerts = append(alerts, *notice)
	}
	return history, envelopes, account, alerts, nil
}

// restoredLogNewer returns a log of the journal's directory that an approval
// names as a previous log but that is newer by modification time than the
// chain's head, and that head (restart.ChainHead, the rule the dashboard
// finds the current run by), or "" when there is none. The engine finds the
// latest run by modification time, so it would take such a log, restored
// without its time, for the latest run at its next start. Only the logs'
// first records are read. A directory that cannot be listed or read here
// warns of nothing and is not examined: the journal itself was read, and its
// alerts stand. examined is true only when every log's start was read, so
// that no restored log was found is known and not merely unseen. A log of
// the folder that repeats a key in the part read here is the exception: its
// refusal's text is returned as repeated, since it stops the engine's next
// start for a person (docs/runbooks/durable-log.md, "A log that repeats a
// key"). Only that part is covered: each log's first two groups, and the
// whole of a log read to break a tie of starts. A repeat further into a log
// is not seen here; the engine's next start, which reads every log whole,
// refuses it (docs/manual/alerts-and-dashboard.md, the row for this alert).
func restoredLogNewer(path string) (restored, current string, examined bool, repeated string) {
	if filepath.Ext(path) != ".log" {
		return "", "", false, ""
	}
	dir := filepath.Dir(path)
	files, err := restart.ListLogs(dir, ".log")
	if err != nil {
		return "", "", false, ""
	}
	open := func(name string, groups int) (journal.Recovery, error) {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return journal.Recovery{}, err
		}
		defer func() { _ = f.Close() }()
		if groups < 0 {
			return journal.RecoverLog(f)
		}
		return journal.RecoverLogStart(f, groups)
	}
	head, newer, err := restart.ChainHead(files,
		func(name string) (journal.Recovery, error) { return open(name, 2) },
		func(name string) (journal.Recovery, error) { return open(name, -1) })
	if refusal := (*journal.RepeatedKeyError)(nil); errors.As(err, &refusal) {
		return "", "", false, err.Error()
	}
	if err != nil {
		return "", "", false, ""
	}
	return newer, head, true, ""
}

// kindLogRepeatsKey is a log of the engine's folder that repeats a key.
// Unknown to report.Alert.Class, it keeps the capital-safety route
// (docs/manual/alerts-and-dashboard.md, "Paging invariant").
const kindLogRepeatsKey report.Kind = "log-repeats-key"

// logRepeatsKeyAlert reports refusal, a log of the engine's folder refused for
// repeating a key while the folder was searched for the current run. The
// journal itself was read and its alerts stand, but the engine's next start
// reads every log of the folder and stops on this one for a person: the log
// is kept unchanged, never quarantined, resumed or restored over (ADR 0027,
// "How it is read"; docs/runbooks/durable-log.md, "A log that repeats a
// key"). Its key is the account and the refusal, so one log is one incident.
func logRepeatsKeyAlert(account, refusal string, at time.Time) report.Alert {
	return report.Alert{
		Key: "log-repeats-key:" + account + ":" + refusal, Kind: kindLogRepeatsKey, Severity: report.Urgent, AccountID: account, At: at,
		Title: account + ": a log in the engine's folder repeats a key",
		Body:  "The reporter read the journal, but another log in its folder is refused: " + refusal + ". The engine's next start reads every log in the folder and will refuse to start on it. Stops and orders at the broker are unaffected.",
	}
}

// recordsAsideKeys are the keys, in order, of the records set-aside pages
// for err recorded in seen or sent under any label: the key differs from
// one label to another only in the label (report.ChannelRecordsRefusedAlert).
func recordsAsideKeys(seen map[string]bool, sent map[string]time.Time, err error) []string {
	const mark = "\x00"
	head, tail, _ := strings.Cut(report.ChannelRecordsRefusedAlert(mark, issuesChannel, err, time.Time{}).Key, mark)
	keys := map[string]bool{}
	for k := range maps.Keys(seen) {
		keys[k] = true
	}
	for k := range maps.Keys(sent) {
		keys[k] = true
	}
	found := map[string]bool{}
	for k := range keys {
		if _, key, ok := strings.Cut(k, "|"); ok && len(key) >= len(head)+len(tail) && strings.HasPrefix(key, head) && strings.HasSuffix(key, tail) {
			found[key] = true
		}
	}
	return slices.Sorted(maps.Keys(found))
}

// cancelAsideReceipts cancels the Pushover emergencies of the ended records
// set-aside pages keyed keys, after every page of the firing so no cancel
// delays one (ADR 0019, "Alerting": a page is never withheld;
// alerts-and-dashboard.md, "repeat counts in the state file are refused").
// Only receipts whose cancel was requested at the end of their incident are
// tried, so a later incident's emergency under the same key is never
// cancelled. A cancel that fails, or a channel set aside, keeps its receipt
// and request for the next firing; each failure is returned to fail the run.
func cancelAsideReceipts(senders []sender, keys []string, seen map[string]bool, now time.Time) []error {
	var failures []error
	for _, key := range keys {
		if _, err := retryReceiptCancellations(senders, key, seen, now, true); err != nil {
			failures = append(failures, fmt.Errorf("reporter: the records set-aside page's emergency was not cancelled, kept to retry: %w", err))
		}
	}
	return failures
}

// forget removes from the delivery state every channel's record of the
// alerts whose keys begin with prefix, except an issue tracker's: its record
// is dropped once closeForgotten has closed the alert's issue. It reports
// whether it removed anything, so the caller saves the forget before the
// issue closes.
func forget(prefix string, seen map[string]bool, sent map[string]time.Time, repeats map[string]int) bool {
	removed := false
	for k := range sent {
		if ch, key, ok := strings.Cut(k, "|"); ok && (ch == "escalation" || ch == "observed") && strings.HasPrefix(key, prefix) {
			delete(sent, k)
			removed = true
		}
	}
	for k := range seen {
		if ch, key, ok := strings.Cut(k, "|"); ok && ch != issuesChannel && strings.HasPrefix(key, prefix) {
			delete(seen, k)
			delete(sent, k)
			delete(repeats, k)
			removed = true
		}
	}
	return removed
}

// recoverLogFile recovers the durable log at path, read as a stream so an
// earlier run's log is never held whole beside its records. The reason a
// file cannot be read reaches the alert channels, which are not told the
// host's paths, so a path error is reduced to its cause, whether opening or
// reading failed.
func recoverLogFile(path string) (journal.Recovery, error) {
	f, err := os.Open(path)
	if err != nil {
		return journal.Recovery{}, withoutPath(err)
	}
	defer func() { _ = f.Close() }()
	return journal.RecoverLog(pathlessReader{f})
}

// errNoStatedCause stands in for a path error that names no cause, so a
// failed read is never reduced to nil or to a claim that the file ended early
// (docs/manual/alerts-and-dashboard.md, "What they read").
var errNoStatedCause = errors.New("read failed with no stated cause")

// withoutPath strips host paths from an alert (docs/manual/alerts-and-dashboard.md,
// "What they read"). It keeps the causes of a joined failure but not the text
// of any error that wraps the path error or the join. A fault is never reduced
// to nil, and only a bare io.EOF may signal the end of a read (io.Reader).
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		return err
	}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		var causes []error
		for _, cause := range joined.Unwrap() {
			causes = append(causes, withoutPath(cause))
		}
		if joinedErr := errors.Join(causes...); joinedErr != nil {
			return joinedErr
		}
		return errNoStatedCause
	}
	if pathErr.Err == nil {
		return errNoStatedCause
	}
	if errors.Is(pathErr.Err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return withoutPath(pathErr.Err)
}

// pathlessReader reads a file, reducing a read's path error to its cause
// (withoutPath), a path error joined beside io.EOF included: only a bare
// io.EOF is the end of the file, as the io.Reader contract states.
type pathlessReader struct{ r io.Reader }

func (p pathlessReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if err == nil || err == io.EOF {
		return n, err
	}
	return n, withoutPath(err)
}

// faultRecorder reads r and keeps its first read fault, any error other than
// a bare io.EOF, so a log that could not be read is refused as a read and
// never as a log that does not verify; the refusal stands either way (fail
// closed).
type faultRecorder struct {
	r     io.Reader
	fault error
}

func (f *faultRecorder) Read(b []byte) (int, error) {
	n, err := f.r.Read(b)
	if err != nil && err != io.EOF && f.fault == nil {
		f.fault = err
	}
	return n, err
}

// deliveredAnywhere reports whether any channel took the alert keyed key, so
// an owner who was told of an incident is told it cleared.
func deliveredAnywhere(seen map[string]bool, key string) bool {
	for k := range seen {
		if strings.HasSuffix(k, channelKey("", key)) {
			return true
		}
	}
	return false
}

// summaryAlert wraps a day's summary as a routine message keyed by account
// and date, so a rerun the same day does not resend it. A day is summarised
// only once the log records its session closed, since the day's decision and
// orders are written with that close: a summary sent earlier would be
// incomplete and, being keyed by the day, never replaced. With no date it is
// the latest closed session's day, and it is not yet due when none has
// closed; a session closing before the run's declared start only warms the
// indicators and is never summarised (report.TradingSessionDate). A stated
// date whose session has not closed is an error. A clock check run in this
// firing adds its time and result as the summary's last line.
// ledger is the Flex reader's record of the owner's transfers, which the
// equity comparison's shadow account mirrors; costs its record of
// commissions, fees and interest, which the costs line totals.
func summaryAlert(history report.History, ledger report.CashLedger, costs report.CostLedger, envelopes []event.Envelope, date, benchmark string, clock *report.ClockCheck) (report.Alert, bool, error) {
	if date == "" {
		last, ok := report.TradingSessionDate(envelopes)
		if !ok {
			return report.Alert{}, false, nil
		}
		date = last
	}
	s, err := report.SummarizeWithCosts(history, ledger, costs, envelopes, date, benchmark)
	if err != nil {
		return report.Alert{}, false, err
	}
	if !report.SessionClosedOn(envelopes, date) {
		return report.Alert{}, false, fmt.Errorf("the log records no session closed on %s, so that day is not complete; it is sent once it is", date)
	}
	body := report.RenderText(s)
	if clock != nil {
		body += report.ClockSummaryLine(*clock) + "\n"
	}
	return report.Alert{
		Key: "summary:" + s.AccountID + ":" + s.Date, Kind: kindSummary, Severity: report.Routine, AccountID: s.AccountID,
		Title: fmt.Sprintf("%s: daily summary %s", s.AccountID, s.Date), Body: body,
	}, true, nil
}

// notDelivering is the daily summary's line naming each channel set aside
// this run, and why; empty when every channel named delivers.
func notDelivering(setAside []channelFault) string {
	if len(setAside) == 0 {
		return ""
	}
	names := make([]string, len(setAside))
	for i, f := range setAside {
		names[i] = fmt.Sprintf("%s (%s)", f.channel, f.err)
	}
	return "Channels not delivering: " + strings.Join(names, "; ") + "\n"
}

// deliveryChannel returns the channel or bookkeeping prefix of a channelKey,
// or "" if either part is missing. The alert itself may contain pipes
// (alerts-and-dashboard.md, "The delivery rules").
func deliveryChannel(key string) string {
	channel, alert, _ := strings.Cut(key, "|")
	if alert == "" {
		return ""
	}
	return channel
}

// sendBookkeeping reports whether a key's channel part names a bookkeeping
// time (an observed or escalation clock, a handled, held, run or reminder
// record) rather than a channel's delivery time. These can precede a
// delivery or survive it, so the delivery check skips them and
// correctFutureTimes leaves them where they are after a clock step. The
// GitHub close records and unit run and recovery counts live in repeats
// instead (docs/manual/alerts-and-dashboard.md, "The delivery rules";
// docs/manual/server.md, "After a clock step").
func sendBookkeeping(channel string) bool {
	return channel == "observed" || channel == "escalation" || channel == "handled" ||
		strings.HasPrefix(channel, heldPrefix) || strings.HasPrefix(channel, "run:") || strings.HasPrefix(channel, "reminded:")
}

// repeatBookkeeping identifies GitHub close records and unit episode
// counts that have no delivery key of their own (alerts-and-dashboard.md,
// "The delivery rules").
func repeatBookkeeping(key string) bool {
	channel, alert, _ := strings.Cut(key, "|")
	if channel == issuesChannel {
		return strings.HasPrefix(alert, "close-tries:") || strings.HasPrefix(alert, "unclosed:") ||
			strings.HasPrefix(alert, "closed-cursor:")
	}
	return channel == "runs" || channel == "recovered" || strings.HasPrefix(channel, "reminded:")
}

// decodeDeliveryState checks the delivery layout and indexes its keys in
// an empty seen map (alerts-and-dashboard.md, "The delivery rules"). Discard
// the index on error. Every writer includes
// keys, even when empty. Only a unit page's delivery time may decode
// to zero on malformed input, leaving the channel owed. Other nulls
// are refused to prevent silent zero values. splitState splits out
// only out-of-range repeat counts; loadFiringState additionally refuses an
// account's channel count without its delivery key. Both keep a refused
// count apart so a refusal withholds no page.
func decodeDeliveryState(raw []byte, seen map[string]bool) (delivered, error) {
	checkValue := jsonv2.UnmarshalFromFunc(func(dec *jsontext.Decoder, dst any) error {
		// A bad delivery time must not hide an observed failure from
		// a resolve-only check (ADR 0019, "Alerting"). Observation,
		// reminder and escalation times still decode strictly.
		if stamp, ok := dst.(*time.Time); ok {
			path := dec.StackPointer()
			channel, key, _ := strings.Cut(path.LastToken(), "|")
			if _, registered := channelKindOf(channel); registered && path.Parent() == "/sent" && strings.HasPrefix(key, string(report.KindUnitFailed)+":") {
				value, err := dec.ReadValue()
				if err != nil {
					return err
				}
				if err := jsonv2.Unmarshal(value, stamp); err != nil {
					// JSON v2 resets a null timestamp to the zero time.
					return jsonv2.Unmarshal([]byte("null"), stamp)
				}
				return nil
			}
		}
		if dec.PeekKind() == jsontext.KindNull {
			return errors.New("unexpected null in delivery state")
		}
		return errors.ErrUnsupported
	})
	var d delivered
	if err := jsonv2.Unmarshal(raw, &d, jsonv2.RejectUnknownMembers(true), jsonv2.WithUnmarshalers(checkValue)); err != nil {
		// The decoder's text can quote account numbers and emergency
		// receipts (alerts-and-dashboard.md, "The delivery rules").
		var offset int64
		if syntax, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
			offset = syntax.ByteOffset
		} else if semantic, ok := errors.AsType[*jsonv2.SemanticError](err); ok {
			offset = semantic.ByteOffset
		}
		return delivered{}, fmt.Errorf("invalid delivery state JSON at byte offset %d", offset)
	}
	if d.Keys == nil {
		return delivered{}, errors.New("missing keys array")
	}
	for _, key := range d.Keys {
		if deliveryChannel(key) == "" {
			return delivered{}, errors.New("invalid delivery key")
		}
		seen[key] = true
	}
	for key := range d.Sent {
		channel := deliveryChannel(key)
		if channel == "" {
			return delivered{}, errors.New("invalid send time key")
		}
		// Receipts and their pending cancellations are kept as keys only;
		// pruning a receipt forgets its key, so a send time under one would
		// outlive it and be refused at the next firing
		// (alerts-and-dashboard.md, "The delivery rules").
		if keysOnlyChannel(channel) {
			return delivered{}, errors.New("send time for a receipt or cancellation")
		}
		// Paging, maintenance and failed-unit bookkeeping can precede a
		// delivery or survive it. A channel send always records both.
		if sendBookkeeping(channel) {
			continue
		}
		if !seen[key] {
			return delivered{}, errors.New("send time without a matching delivery key")
		}
	}
	for key := range d.Repeats {
		channel := deliveryChannel(key)
		if channel == "" {
			return delivered{}, errors.New("invalid repeat count key")
		}
		// A repeat count under a receipt would outlive the pruned receipt
		// and keep its credential (alerts-and-dashboard.md, "The delivery
		// rules").
		if keysOnlyChannel(channel) {
			return delivered{}, errors.New("repeat count for a receipt or cancellation")
		}
	}
	return d, nil
}

// errCountOutOfRange is a repeat count refusedCount refuses. It names no key:
// a damaged state can fill a key with an account number or a receipt
// (alerts-and-dashboard.md, "Account numbers on the phone").
var errCountOutOfRange = errors.New("repeat count out of range")

// refusedCount rejects a negative count, which could delay a clock page or
// turn a due repeat into a first delivery, and the maximum int, which would
// overflow on increment (alerts-and-dashboard.md, "The delivery rules").
func refusedCount(n int) bool { return n < 0 || n == math.MaxInt }

// splitRepeats sets each refused count apart from those delivery uses, for
// keepRefused to put back in every save (alerts-and-dashboard.md, "The
// delivery rules").
func splitRepeats(counts map[string]int) (repeats, refused map[string]int) {
	repeats, refused = map[string]int{}, map[string]int{}
	for k, n := range counts {
		if refusedCount(n) {
			refused[k] = n
		} else {
			repeats[k] = n
		}
	}
	return repeats, refused
}

// trackerAside sets the issue tracker aside for a host record holding a
// refused count under it, as the account's state does: a repeat counted from
// the start finds its comment already posted and would record as delivered a
// reminder never sent. Its records are kept, the other channels still page,
// and the error names the channel (ADR 0019, "Alerting": fail closed;
// alerts-and-dashboard.md, "The delivery rules").
func trackerAside(refused map[string]int, senders []sender, setAside []channelFault) ([]sender, []channelFault, error) {
	if !slices.ContainsFunc(slices.Collect(maps.Keys(refused)), func(k string) bool { return deliveryChannel(k) == issuesChannel }) ||
		!slices.ContainsFunc(senders, func(s sender) bool { return s.name() == issuesChannel }) {
		return senders, setAside, nil
	}
	fault := channelFault{channel: issuesChannel, records: true, err: fmt.Errorf("its repeat count in the host record is refused (%w), so it is sent nothing until the count is corrected", errCountOutOfRange)}
	senders = slices.DeleteFunc(slices.Clone(senders), func(s sender) bool { return s.name() == issuesChannel })
	return senders, append(slices.Clip(setAside), fault), fmt.Errorf("reporter: the %s channel is set aside: %w", issuesChannel, fault.err)
}

// errNotAnObject is a host record that is not one well-formed JSON object.
// The decoder's own text is not quoted, as it can quote the record's keys.
var errNotAnObject = errors.New("not a well-formed JSON object")

// countMembersValid refuses a host record with a null or duplicate count
// member, since the decoder could read a count the record does not hold.
// It matches names as the decoder does, case-insensitively for top-level
// fields and exactly for map keys under "repeats". Older records may omit
// count members (alerts-and-dashboard.md, "The delivery rules").
func countMembersValid(raw []byte, names ...string) error {
	dec := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true))
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return errNotAnObject
	}
	fields := append([]string{"repeats"}, names...)
	members := map[string]bool{}
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return errNotAnObject
		}
		rawName := tok.String()
		i := slices.IndexFunc(fields, func(field string) bool { return strings.EqualFold(field, rawName) })
		if i < 0 {
			if err := dec.SkipValue(); err != nil {
				return errNotAnObject
			}
			continue
		}
		name := fields[i]
		if members[name] {
			return fmt.Errorf("count member %q named twice", name)
		}
		members[name] = true
		if dec.PeekKind() == 'n' {
			return fmt.Errorf("count member %q is null", name)
		}
		if name != "repeats" || dec.PeekKind() != '{' {
			if err := dec.SkipValue(); err != nil {
				return errNotAnObject
			}
			continue
		}
		if _, err := dec.ReadToken(); err != nil {
			return errNotAnObject
		}
		counts := map[string]bool{}
		for dec.PeekKind() != '}' {
			tok, err := dec.ReadToken()
			if err != nil {
				return errNotAnObject
			}
			if counts[tok.String()] {
				return errors.New("a repeat count named twice")
			}
			counts[tok.String()] = true
			if dec.PeekKind() == 'n' {
				return errors.New("a repeat count is null")
			}
			if err := dec.SkipValue(); err != nil {
				return errNotAnObject
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return errNotAnObject
		}
	}
	return nil
}

// nextCount advances a repeat, run, reminder or clock failure count. It
// keeps every written count below math.MaxInt, the value refusedCount
// refuses: a count at math.MaxInt-1, the largest accepted, stays there
// rather than becoming one the next firing refuses, so the state stays
// readable and a due page is still sent (ADR 0019, "Alerting": a page is
// never withheld; alerts-and-dashboard.md, "The delivery rules"). Below the
// cap it is n+1, a negative n included.
func nextCount(n int) int {
	if n >= math.MaxInt-1 {
		return math.MaxInt - 1
	}
	return n + 1
}

// keepRefused is repeats with the refused counts put back as they were read,
// the form a firing saves: a refused record is kept, so the next firing
// refuses it again, and is never used (alerts-and-dashboard.md, "The delivery
// rules"). A refused count stands over any count the firing wrote under its
// key.
func keepRefused(repeats, refused map[string]int) map[string]int {
	if len(refused) == 0 {
		return repeats
	}
	out := maps.Clone(repeats)
	maps.Copy(out, refused)
	return out
}

// keysOnlyChannel reports a Pushover emergency receipt or its pending
// cancellation, which the state keeps in keys only
// (alerts-and-dashboard.md, "The delivery rules").
func keysOnlyChannel(channel string) bool {
	return strings.HasPrefix(channel, "receipt:") || strings.HasPrefix(channel, "cancel:")
}

func unreadableState(path string, cause error) error {
	return fmt.Errorf("reporter: the state file is unreadable and is not reset, since a new file forgets which alerts are open (%s): %w", path, cause)
}

// loadState reads the delivered channel keys, when each was last sent and
// how many repeats each has taken. A key with no send time (a state file
// written before repeats) is due for its repeat at once, if it repeats; a key
// with no count has taken no repeat.
func loadState(path string) (seen map[string]bool, sent map[string]time.Time, repeats map[string]int, baselines map[string]time.Time, err error) {
	raw, err := readState(path)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return stateFromRaw(path, raw)
}

// loadFiringState reads the delivery state as loadState does, except that a
// refused repeat count is not an unreadable state: it is
// returned apart, in refused, and is absent from repeats, so the firing still
// delivers every page and never uses it (ADR 0019, "Alerting": a page is
// never withheld). An ordinary channel count without its delivery key is
// refused here too; the shared unit-failure record does not apply that rule,
// since its readers page units no account firing samples. The caller saves
// through keepRefused, which keeps every refused count as read, and reports
// the refusal after delivery.
func loadFiringState(path string) (firingState, error) {
	raw, err := readState(path)
	if err != nil {
		return firingState{}, err
	}
	st, err := splitState(path, raw)
	if err != nil {
		return firingState{}, err
	}
	for key, n := range st.repeats {
		if !st.seen[key] && !repeatBookkeeping(key) {
			st.refused[key] = n
			delete(st.repeats, key)
		}
	}
	return st, nil
}

// firingState is a decoded delivery state with its refused repeat counts
// apart (splitState).
type firingState struct {
	seen      map[string]bool
	sent      map[string]time.Time
	repeats   map[string]int
	baselines map[string]time.Time
	refused   map[string]int
}

// errCountWithoutKey is an ordinary channel repeat count with no matching
// delivery key in the account's state file, which would turn a due repeat
// into a first delivery. It names no key, as errCountOutOfRange does
// (alerts-and-dashboard.md, "The delivery rules").
var errCountWithoutKey = errors.New("repeat count without a matching delivery key")

// countRefusal reports the reasons for refusing counts on channel, or on
// all channels when empty, without printing their keys (alerts-and-dashboard.md,
// "The delivery rules").
func (st firingState) countRefusal(channel string) error {
	var outOfRange, missing bool
	for key, n := range st.refused {
		if channel != "" && deliveryChannel(key) != channel {
			continue
		}
		outOfRange = outOfRange || refusedCount(n)
		missing = missing || (!st.seen[key] && !repeatBookkeeping(key))
	}
	switch {
	case outOfRange && missing:
		return fmt.Errorf("%w, %w", errCountOutOfRange, errCountWithoutKey)
	case outOfRange:
		return errCountOutOfRange
	case missing:
		return errCountWithoutKey
	}
	return nil
}

// readState is the state file's bytes, or nil when there is no file.
func readState(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reporter: read state: %w", err)
	}
	return raw, nil
}

// stateFromRaw decodes a state file's bytes as loadState does. A nil raw (no
// file) is an empty state; an empty file's bytes are not nil, and are refused
// as unreadable. The unit record's check at the ping shares it.
func stateFromRaw(path string, raw []byte) (seen map[string]bool, sent map[string]time.Time, repeats map[string]int, baselines map[string]time.Time, err error) {
	st, err := splitState(path, raw)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if len(st.refused) > 0 {
		return nil, nil, nil, nil, unreadableState(path, errCountOutOfRange)
	}
	return st.seen, st.sent, st.repeats, st.baselines, nil
}

// splitState decodes a state file's bytes as stateFromRaw does, but returns
// each repeat count refusedCount refuses in refused instead of in repeats.
func splitState(path string, raw []byte) (firingState, error) {
	st := firingState{seen: map[string]bool{}, sent: map[string]time.Time{}, repeats: map[string]int{}, baselines: map[string]time.Time{}, refused: map[string]int{}}
	if raw == nil {
		return st, nil
	}
	d, err := decodeDeliveryState(raw, st.seen)
	if err != nil {
		return firingState{}, unreadableState(path, err)
	}
	maps.Copy(st.sent, d.Sent)
	st.repeats, st.refused = splitRepeats(d.Repeats)
	maps.Copy(st.baselines, d.Baselines)
	return st, nil
}

// syncFile flushes a file to disk; a test replaces it to see a failure.
var syncFile = func(f *os.File) error { return f.Sync() }

// saveState replaces the state file atomically and durably: the new content
// is on disk before the rename, and the rename before it returns. Without
// that, a power cut can leave an empty state file, which loadState refuses,
// and every later run then fails.
func saveState(path string, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, baselines map[string]time.Time) error {
	raw, err := json.Marshal(deliveredOf(seen, sent, repeats, baselines))
	if err != nil {
		return err
	}
	return writeAtomic(path, raw)
}

// deliveredOf is the state file's form of the delivered keys, their send
// times, repeat counts and channel baselines.
func deliveredOf(seen map[string]bool, sent map[string]time.Time, repeats map[string]int, baselines map[string]time.Time) delivered {
	d := delivered{Keys: make([]string, 0, len(seen)), Sent: sent, Repeats: repeats, Baselines: baselines}
	for k := range seen {
		d.Keys = append(d.Keys, k)
	}
	sort.Strings(d.Keys)
	return d
}

// writeAtomic replaces the file at path with raw, atomically and durably.
func writeAtomic(path string, raw []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".reporter-state-*")
	if err != nil {
		return fmt.Errorf("reporter: write state: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("reporter: write state: %w", err)
	}
	if err := syncFile(tmp); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("reporter: write state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("reporter: write state: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("reporter: write state: %w", err)
	}
	return syncDir(path)
}

// syncDir flushes the folder of the file at path to disk, so a rename into
// it survives a power cut.
func syncDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("reporter: write state: %w", err)
	}
	defer func() { _ = dir.Close() }()
	if err := syncFile(dir); err != nil {
		return fmt.Errorf("reporter: write state: %w", err)
	}
	return nil
}

// baselinesResetNote is said when a channel start time ahead of the clock is
// reset. It names no channel: a stored name may be anything.
const baselinesResetNote = "reporter: resetting channel baselines ahead of the clock to allow missed alerts through"

const sendsResetNote = "reporter: moving channel send times ahead of the clock back to now so reminders are not delayed"

// correctFutureTimes keeps even absent channels on record. A future start
// becomes a present zero. A future delivery moves back to now, which can
// only bring a reminder forward. Return the moved delivery keys so their
// waits depend on a successful save (docs/manual/server.md, "After a clock step").
func (st firingState) correctFutureTimes(now time.Time, out io.Writer) (corrected bool, moved []string) {
	for name, at := range st.baselines {
		if at.After(now) {
			st.baselines[name] = time.Time{}
			corrected = true
		}
	}
	if corrected {
		_, _ = fmt.Fprintln(out, baselinesResetNote)
	}
	for key, at := range st.sent {
		if at.After(now) && !sendBookkeeping(deliveryChannel(key)) {
			st.sent[key] = now
			moved = append(moved, key)
		}
	}
	if len(moved) > 0 {
		_, _ = fmt.Fprintln(out, sendsResetNote)
	}
	return corrected || len(moved) > 0, moved
}

// hasZero reports whether any channel start time is a present zero.
func hasZero(baselines map[string]time.Time) bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(baselines)), time.Time.IsZero)
}

// correctBeforeExit is what a firing that stops before delivery (no channel
// can deliver, or run.env cannot be read) does to an existing state file:
// future send times move to now and future start times are reset to zero, so
// once the clock passes the old time no alert before it stays hidden as
// history; a present zero already on disk has its folder flushed again, since
// the rename that wrote it may not have reached the disk (server.md, "After a
// clock step"). It never creates a state file, records no delivery, prunes
// nothing and keeps every refused count as read (keepRefused). Its error is
// the read, save or flush error, for the caller to join to its own.
func correctBeforeExit(path string, now time.Time, out io.Writer) error {
	raw, err := readState(path)
	if err != nil || raw == nil {
		return err
	}
	st, err := splitState(path, raw)
	if err != nil {
		return err
	}
	hadZero := hasZero(st.baselines)
	if corrected, _ := st.correctFutureTimes(now, out); corrected {
		err := saveState(path, st.seen, st.sent, keepRefused(st.repeats, st.refused), st.baselines)
		if err != nil && hadZero {
			// The zero loaded is still the one on disk; flush its folder
			// while the save keeps failing.
			return errors.Join(err, syncDir(path))
		}
		return err
	}
	if hadZero {
		return syncDir(path)
	}
	return nil
}

// maxRunEnv bounds what is read of run.env, a short file of settings.
const maxRunEnv = 64 << 10

// runEnvIsEmpty reports whether the engine's run.env is missing or holds
// nothing, by the rule that the wait is only for an account that has never
// run (docs/manual/server.md, "The reporter before the first run"). A file
// that exists but is not a regular file, is larger than maxRunEnv or cannot be
// read is a fault, not a wait. It is opened without blocking and its
// descriptor checked, so a FIFO swapped in after a path check cannot hold the
// firing.
func runEnvIsEmpty(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		// Absent means Lstat finds nothing at the path: a link to nothing is
		// present, and cannot be read.
		_, lerr := os.Lstat(path)
		switch {
		case errors.Is(lerr, fs.ErrNotExist):
			return true, nil
		case lerr != nil:
			return false, fmt.Errorf("reporter: %s cannot be read: %w", path, lerr)
		}
		return false, fmt.Errorf("reporter: %s is present but cannot be opened: %w", path, err)
	}
	if err != nil {
		return false, fmt.Errorf("reporter: %s cannot be read: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	switch {
	case err != nil:
		return false, fmt.Errorf("reporter: %s cannot be read: %w", path, err)
	case !info.Mode().IsRegular():
		return false, fmt.Errorf("reporter: %s is not a regular file", path)
	case info.Size() > maxRunEnv:
		return false, fmt.Errorf("reporter: %s is larger than %d bytes and is not read", path, maxRunEnv)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxRunEnv+1))
	if err != nil {
		return false, fmt.Errorf("reporter: %s cannot be read: %w", path, err)
	}
	if len(raw) > maxRunEnv {
		return false, fmt.Errorf("reporter: %s is larger than %d bytes and is not read", path, maxRunEnv)
	}
	return len(bytes.TrimSpace(raw)) == 0, nil
}

// ranMarkerPath is the account's durable record that a journal named by
// run.env has been read: <account>.ran beside the state file, with the same
// owner and mode. The account is -account, which -run-env requires, so two
// accounts never share a marker. The record is the account's own, it persists
// until an owner removes it, and it is read only to refuse a wait that would
// hide a run (ADR 0019, "Alerting"; docs/manual/server.md, "The reporter
// before the first run").
func ranMarkerPath(statePath, account string) string {
	return filepath.Join(filepath.Dir(statePath), account+".ran")
}

// writeRanMarker records the first successful read of a journal named by
// run.env. It is never removed by the program, and a stray file cannot stand
// in for it: it is written only after a real read (docs/manual/server.md,
// "The reporter before the first run").
func writeRanMarker(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := writeAtomic(path, []byte("a journal named by run.env has been read\n")); err != nil {
		return fmt.Errorf("reporter: write the first-run marker: %w", err)
	}
	return nil
}

// runEvidence names the first sign that a run has happened, or "" when there
// is none: the marker written by an earlier read of a journal, or a run log
// (*.log) in the engine's folder. A marker or a folder that cannot be examined
// is a sign, since it cannot be shown to hold none; an engine folder that does
// not exist at all is a fresh server, and shows none. The rule is that the
// wait is only for an account that has never run (docs/manual/server.md, "The
// reporter before the first run").
func runEvidence(engineDir, marker string) string {
	if _, err := os.Stat(marker); err == nil {
		return "the reporter has already read a journal for this account (" + filepath.Base(marker) + ")"
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "its first-run marker cannot be examined: " + err.Error()
	}
	entries, err := os.ReadDir(engineDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "its folder cannot be listed: " + err.Error()
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".log") {
			return "the engine folder holds the run log " + e.Name()
		}
	}
	return ""
}

// stateNotFlushed is added to the account's alerts and the state-at-start page a
// firing delivers after the folder of a present-zero start time could not be
// flushed, when no state write failed before it (withStateNotSaved;
// server.md, "After a clock step"); the firing's other pages are not marked.
// Its first sentence is general.
const stateNotFlushed = "The reporter's state could not be saved. Its folder could not be flushed to disk, so after a power cut a channel's earlier start time can return and hide later alerts. Check the reporter's output and the state folder's free space and permissions."

// stateNotWritten is added to the account's alerts and the state-at-start
// page a firing delivers after a write of its state file failed before them
// (withStateNotSaved; server.md, "After a clock step"); the firing's other
// pages are not marked. Its first sentence is stateNotFlushed's.
const stateNotWritten = "The reporter's state could not be saved. A write to its state file failed, so an alert may be sent again; if a channel's start time was reset after a clock step, the earlier time can return and hide later alerts. Check the reporter's output and the state folder's free space and permissions."

// historyStateNotSaved is added to a history-unavailable alert whose forget
// of the earlier kinds at its link could not be saved (ADR 0019, "Alerting":
// a page is never withheld, and a state that cannot be saved is said).
const historyStateNotSaved = "The reporter's state could not be saved, so the earlier alert for this link may be sent again and a return to it may not be told; an issue closed or opened at this firing may not be tracked: check the open issues by hand."

// supersedeHistory forgets, on every channel but the issue tracker's, each
// of the superseded history-unavailable keys at the current break's link,
// and reports whether it removed anything. Before it forgets one, the
// current key takes the earliest observed and escalation time of the
// link's keys, so a break that changes kind is escalated to Pushover no
// later than it would have been had it kept its kind
// (alerts-and-dashboard.md, "Paging invariant").
func supersedeHistory(current string, superseded []string, seen map[string]bool, sent map[string]time.Time, repeats map[string]int) bool {
	removed := false
	for _, key := range superseded {
		for _, clock := range []string{"observed", "escalation"} {
			if old, ok := sent[channelKey(clock, key)]; ok && !old.IsZero() {
				if now, ok := sent[channelKey(clock, current)]; !ok || now.IsZero() || old.Before(now) {
					sent[channelKey(clock, current)] = old
				}
			}
		}
		before := len(seen) + len(sent) + len(repeats)
		forgetAlert(key, map[string]bool{issuesChannel: true}, seen, sent, repeats)
		removed = removed || len(seen)+len(sent)+len(repeats) != before
	}
	return removed
}

// historyClosingLine is the closing comment of the issue keyed key, chosen
// when the close is made from what this firing found, so a retry says what
// is true at its firing: one of this firing's superseded keys was withdrawn
// by a break of another kind at its link; the current break's own key, its
// earlier close pending, is current again; a chain read whole has cleared;
// any other history key's pending close says only that it was pending.
// Keys of other families close as cleared, unless the firing's closing
// line finds their alert current again (alerts-and-dashboard.md, "How an
// issue closes").
func historyClosingLine(key, current string, superseded []string, whole bool) string {
	switch {
	case retriedFamily(key) != string(report.KindHistoryUnavailable):
		return clearedLine
	case slices.Contains(superseded, key):
		return supersededLine
	case key == current:
		return currentAgainLine
	case whole:
		return clearedLine
	default:
		return pendingCloseLine
	}
}
