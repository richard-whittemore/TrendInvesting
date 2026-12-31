// Command dashboard serves a read-only view of each account's journal: the
// daily summary and the alerts, in HTML and JSON (docs/live-trading/plan.md
// section 3). It has no write path: it answers GET and HEAD only, opens its
// journals for reading, and refuses to listen anywhere but loopback or this
// host's Tailscale address, so on the server it is reached only over
// Tailscale. Every rule lives in internal/report; this is composition.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
	"github.com/richard-whittemore/TrendInvesting/internal/maintenance"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// defaultAddr is the dashboard's listen address: loopback, on the port the
// server's unit passes and the Lightsail runbook publishes to the tailnet
// with `tailscale serve` (deploy/systemd/ti-dashboard.service).
const defaultAddr = "127.0.0.1:8088"

// defaultBenchmark is the benchmark instrument of the equity comparison.
const defaultBenchmark = "SPY"

// defaultEnginesRoot holds provisioned deployment instances for alert commands
// (ADR 0019, "Alerting"; docs/manual/server.md).
const defaultEnginesRoot = "/var/lib/trend-investing/engines"

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

func run(args []string, log io.Writer) error {
	flags := flag.NewFlagSet("dashboard", flag.ContinueOnError)
	flags.SetOutput(log)
	var journals stringList
	flags.Var(&journals, "journal", "path to an account's journal; repeat for each account")
	var engineDirs stringList
	flags.Var(&engineDirs, "engine-dir", "an engine's log directory: each request shows the current run in it, the newest link of its chain of runs, followed back to the first; repeat for each account")
	enginesRoot := flags.String("engines-root", defaultEnginesRoot, "root whose direct child engine folders identify deployment instances for alert commands")
	addr := flags.String("addr", defaultAddr, "listen address: loopback or a Tailscale address")
	benchmark := flags.String("benchmark", defaultBenchmark, "benchmark instrument for the equity comparison")
	var cashLedgers stringList
	flags.Var(&cashLedgers, "cash-ledger", "the Flex reader's ledger of an account's deposits and withdrawals (/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl), which the equity comparison's shadow account mirrors, and beside which the reader's costs.jsonl gives the costs card: the path alone when one -engine-dir is given, else SOURCE=PATH naming its -journal or -engine-dir, always for a -journal; accepted only from the account's own flex/<instance> folder; repeat for each account")
	var skippedDividends stringList
	flags.Var(&skippedDividends, "skipped-dividends", "the data job's skip file for an IRA (/var/lib/trend-investing/data/streams/<instance>/skipped-dividends.jsonl), which lists dividends skipped for want of an exchange rate; the card shows them only when it lists some: the path alone when one -engine-dir is given, else SOURCE=PATH naming its -journal or -engine-dir; repeat for each IRA")
	var incompleteReads stringList
	flags.Var(&incompleteReads, "incomplete-read", "an account adapter's incomplete-read episode record (/var/lib/trend-investing/adapters/<instance>/pending.json.incomplete-read), read only: the card says the adapter waits for a complete IBKR reading while the record is there, and that its state is unknown when the record or its folder cannot be read: the path alone when one -engine-dir is given, else SOURCE=PATH naming its -journal or -engine-dir; accepted only from the account's own adapters/<instance> folder; repeat for each account")
	var dataJobFlags stringList
	flags.Var(&dataJobFlags, "data-job", "the account's daily data job unit (ti-data.service for Boost, ti-data@<instance>.service for an IRA), whose last run, its time and result, the card shows from systemctl show alone (the sessions it recorded are not shown: the dashboard reads no journal), unknown when systemd cannot be read: the unit alone when one -engine-dir is given, else SOURCE=UNIT naming its -journal or -engine-dir; repeat for each account")
	systemctl := flags.String("systemctl", "systemctl", "the systemctl that answers -data-job")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if len(journals)+len(engineDirs) == 0 {
		return errors.New("dashboard: at least one -journal or -engine-dir is required")
	}
	ledgers, err := ledgersOf(cashLedgers, journals, engineDirs)
	if err != nil {
		return err
	}
	skips, err := skipsOf(skippedDividends, journals, engineDirs)
	if err != nil {
		return err
	}
	readings, err := readingsOf(incompleteReads, journals, engineDirs)
	if err != nil {
		return err
	}
	dataJobs, err := dataJobsOf(dataJobFlags, journals, engineDirs)
	if err != nil {
		return err
	}
	if err := checkListenAddr(*addr, hostInterfaces); err != nil {
		return err
	}
	server := &http.Server{
		Addr: *addr, Handler: newHandlerWith(source{journals: journals, dirs: engineDirs, ledgers: ledgers, skips: skips, readings: readings, dataJobs: dataJobs, units: unitReader{systemctl: *systemctl, run: runUnitCommand}, enginesRoot: *enginesRoot, maintenance: maintenanceFileFor(engineDirs)}, *benchmark, os.ReadFile),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute,
	}
	_, _ = fmt.Fprintf(log, "dashboard: read-only, listening on %s\n", *addr)
	return server.ListenAndServe()
}

var (
	tailscaleV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// netInterface is one network interface of the host and its addresses.
type netInterface struct {
	Name  string
	Addrs []netip.Addr
}

// hostInterfaces reads this host's interfaces and their addresses.
func hostInterfaces() ([]netInterface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]netInterface, 0, len(ifaces))
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}
		n := netInterface{Name: iface.Name}
		for _, a := range addrs {
			if prefix, err := netip.ParsePrefix(a.String()); err == nil {
				n.Addrs = append(n.Addrs, prefix.Addr().Unmap())
			}
		}
		out = append(out, n)
	}
	return out, nil
}

// tailscaleInterface reports whether an interface name is one Tailscale
// creates: tailscale0 on Linux, a utun device on macOS.
func tailscaleInterface(name string) bool {
	return strings.HasPrefix(name, "tailscale") || strings.HasPrefix(name, "utun")
}

// checkListenAddr accepts only a literal loopback address, or a Tailscale
// address that one of this host's Tailscale interfaces owns, with a port. A
// hostname, a wildcard or any other interface would expose the dashboard
// beyond Tailscale; 100.64.0.0/10 is also the shared carrier-grade NAT range,
// so being in it is not enough.
func checkListenAddr(addr string, interfaces func() ([]netInterface, error)) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("dashboard: -addr %q must be host:port: %w", addr, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("dashboard: -addr host %q must be a literal loopback or Tailscale IP", host)
	}
	ip = ip.Unmap()
	if ip.IsLoopback() {
		return nil
	}
	if !tailscaleV4.Contains(ip) && !tailscaleV6.Contains(ip) {
		return fmt.Errorf("dashboard: %s is neither loopback nor a Tailscale address (100.64.0.0/10, fd7a:115c:a1e0::/48)", ip)
	}
	ifaces, err := interfaces()
	if err != nil {
		return fmt.Errorf("dashboard: cannot read this host's interfaces to check %s is its Tailscale address: %w", ip, err)
	}
	for _, iface := range ifaces {
		for _, a := range iface.Addrs {
			if a == ip && tailscaleInterface(iface.Name) {
				return nil
			}
		}
	}
	return fmt.Errorf("dashboard: %s is not an address of this host's Tailscale interface", ip)
}

// account is one journal's view. Warning, for an engine directory, names a
// log restored without its modification time (report.RestoredLogNewer).
type account struct {
	Summary report.Summary
	Alerts  []alertView
	Warning string `json:",omitempty"`
	// SkippedDividends, from the data job's skip file, lists each dividend
	// left out for want of an exchange rate; SkipNote says the file could not
	// be read. Both are empty for a run with no skips, and then not shown.
	SkippedDividends []report.SkippedDividend `json:",omitempty"`
	SkipNote         string                   `json:",omitempty"`
	// AdapterReading is the adapter's wait for a complete IBKR reading, or
	// that its state is unknown (adapterReading); empty when no episode is
	// open, and then not shown. A message card carries it too.
	AdapterReading string `json:",omitempty"`
	// DataJob is the account's data job last run (dataJobLine); empty when
	// no -data-job names it, and then not shown. A message card carries it
	// too.
	DataJob string `json:",omitempty"`
	// Name and Message, set for an engine directory that cannot be shown, are
	// the whole card: the directory's name, and "<name>: <why>", in place of
	// the account's figures. Every other account still renders in full.
	Name    string `json:",omitempty"`
	Message string `json:",omitempty"`
	// Anchor is a message card's page anchor, "dir-<n>", where n is the card's
	// position in the whole account list, counting the fixed journals first
	// (not its position among the engine directories): no account's id can be
	// taken for it, nor another directory of the same name.
	Anchor string `json:"-"`
}

// MarshalJSON gives a message card its name, its message and any adapter
// reading line alone, so a consumer cannot take it for an account with a zero
// balance.
func (a account) MarshalJSON() ([]byte, error) {
	if a.Message != "" {
		return json.Marshal(struct {
			Name, Message  string
			AdapterReading string `json:",omitempty"`
			DataJob        string `json:",omitempty"`
		}{a.Name, a.Message, a.AdapterReading, a.DataJob})
	}
	type plain account
	return json.Marshal(plain(a))
}

type alertView struct {
	Kind     report.Kind
	Severity report.Severity
	At       time.Time
	Title    string
	Body     string
}

// newHandlerFor serves the journals and, for each engine directory, the
// current run in it, the head of its chain of runs, resolved afresh on every
// request, so a restart that starts a new run is shown without restarting
// the dashboard. Each is shown with the runs before it, followed back to the
// first (report.EarlierRunsOfRecovery). Every request re-reads and
// re-verifies the current log, so the page is never staler than the file.
// Tests use it with no Flex ledgers and SPY as the benchmark; main wires the
// ledgers and the benchmark flag through newHandlerWith.
func newHandlerFor(journals, engineDirs []string) http.Handler {
	return newHandlerWith(source{journals: journals, dirs: engineDirs, maintenance: maintenanceFileFor(engineDirs)}, defaultBenchmark, os.ReadFile)
}

// newHandlerWith is newHandlerFor reading with readFile each file it reads
// whole; the current log is streamed from disk.
func newHandlerWith(sources source, benchmark string, readFile func(string) ([]byte, error)) http.Handler {
	return newHandlerCached(sources, benchmark, newLogCache(readFile, func(path string) (io.ReadCloser, error) { return os.Open(path) }))
}

// newHandlerCached is newHandlerFor keeping the earlier logs in logs.
func newHandlerCached(sources source, benchmark string, logs *logCache) http.Handler {
	logs.benchmark = benchmark
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("/api/summary.json", func(w http.ResponseWriter, _ *http.Request) {
		accounts, err := load(sources, benchmark, logs)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(accounts)
	})
	mux.HandleFunc("/api/journal-slice", serveSlice(sources, logs))
	mux.HandleFunc("/{$}", func(w http.ResponseWriter, r *http.Request) {
		accounts, err := load(sources, benchmark, logs)
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = page.Execute(w, pageData{Accounts: accounts, Theme: themeOf(r), Maintenance: maintenanceNote(sources.maintenance, time.Now())})
	})
	return readOnly(mux)
}

// pageData is what the page renders: the accounts and the theme the reader
// chose, "dark" or "light", or empty to follow the device's own setting.
type pageData struct {
	Accounts []account
	Theme    string
	// Maintenance is when the host's maintenance window ends, or empty when
	// none is open.
	Maintenance string
}

// maintenanceFileFor is the host's maintenance marker, where ti-maintenance
// writes it (internal/maintenance): a folder only root can write, which the
// dashboard only reads. Empty without an engine directory.
func maintenanceFileFor(engineDirs []string) string {
	if len(engineDirs) == 0 {
		return ""
	}
	return "/run/ti-maintenance/maintenance.json"
}

// maintenanceNote is the end of the window open at now, in UTC, or "".
func maintenanceNote(path string, now time.Time) string {
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if m, open := maintenance.Read(raw, now); open {
		return m.Until.UTC().Format("2006-01-02 15:04Z")
	}
	return ""
}

// themeOf reads the ?theme= choice. Only "dark" and "light" are honoured; any
// other value leaves the device's setting in charge. The choice is a link the
// server answers, so the page needs no script and nothing is stored.
func themeOf(r *http.Request) string {
	switch t := r.URL.Query().Get("theme"); t {
	case "dark", "light":
		return t
	}
	return ""
}

// readOnly admits GET and HEAD and nothing else, whatever the route.
func readOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
		h.Set("X-Content-Type-Options", "nosniff")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET, HEAD")
			http.Error(w, "read-only dashboard", http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// errNoRun is the engine directory holding no run yet: a first start, which
// the page says so about rather than calling the journal unavailable.
var errNoRun = errors.New("the engine directory holds no run yet")

// errAbandoned is the engine directory whose logs hold nothing past their
// header (no log holds a record, so the chain has no head): a run that started
// and crashed, not a first start.
var errAbandoned = errors.New("the engine directory holds only abandoned starts")

// reason says why a journal is not shown, without naming the server's paths.
// A broken chain of runs never reaches it: the page shows it on the equity
// card (load). Only the reader's refusal of a file that does not verify is
// named so (journalquery.ErrDoesNotVerify), never an error whose text says it.
func reason(err error) string {
	switch {
	case errors.Is(err, errNoRun):
		return "no run yet: the engine has not started a run"
	case errors.Is(err, errAbandoned):
		return "the engine started a run but recorded nothing past its header"
	case errors.Is(err, journalquery.ErrDoesNotVerify):
		return "journal does not verify"
	}
	return "journal unavailable"
}

// fail answers a fixed journal that cannot be shown.
func fail(w http.ResponseWriter, err error) {
	http.Error(w, reason(err), http.StatusInternalServerError)
}

// source is where the accounts' logs are: fixed journals, and engine
// directories whose current run is found on each request. ledgers names,
// by journal path or engine directory, the Flex reader's ledger of that
// account's deposits and withdrawals; an account without one is compared
// assuming none, and its card says so.
type source struct {
	journals, dirs []string
	ledgers        map[string]string
	// skips maps an account's source to its data job's skip file, if given.
	skips map[string]string
	// readings maps an account's source to its adapter's incomplete-read
	// episode record, if given.
	readings map[string]string
	// dataJobs maps an account's source to its data job's unit, if given,
	// which units asks systemd about (dataJobLine).
	dataJobs    map[string]string
	units       unitReader
	enginesRoot string
	// maintenance is the host's maintenance marker (maintenanceFileFor).
	maintenance string
}

// ledgersOf places each -cash-ledger value with its account: a bare path
// belongs to the one -engine-dir given, and SOURCE=PATH to the -journal or
// -engine-dir SOURCE names; a journal's ledger is always named, since a
// journal's file says less of its account than an engine directory. A
// ledger that cannot be placed, or a second for one account, is refused: a
// deposit mirrored on the wrong account would misstate both. Whether the
// ledger is the account's own is checked when it is read (report.LoadCashLedgerFor).
func ledgersOf(values, journals, dirs []string) (map[string]string, error) {
	return placeBySource("-cash-ledger", "ledger", values, journals, dirs)
}

// skipsOf places each -skipped-dividends value as ledgersOf places a ledger:
// a skip file shown on the wrong account would mislead about both.
func skipsOf(values, journals, dirs []string) (map[string]string, error) {
	return placeBySource("-skipped-dividends", "skip file", values, journals, dirs)
}

// readingsOf places each -incomplete-read value as ledgersOf places a ledger:
// one adapter's wait shown on another account would mislead about both.
func readingsOf(values, journals, dirs []string) (map[string]string, error) {
	return placeBySource("-incomplete-read", "incomplete-read record", values, journals, dirs)
}

// placeBySource is the placing rule of ledgersOf, for the flag named, whose
// file is called noun in its errors.
func placeBySource(flagName, noun string, values, journals, dirs []string) (map[string]string, error) {
	sources := append(append([]string{}, journals...), dirs...)
	out := map[string]string{}
	for _, v := range values {
		src, path, named := strings.Cut(v, "=")
		switch {
		case !named && len(journals) > 0:
			return nil, fmt.Errorf("dashboard: %s %q must be SOURCE=PATH, naming the -journal it belongs to", flagName, v)
		case !named && len(sources) != 1:
			return nil, fmt.Errorf("dashboard: %s %q must be SOURCE=PATH, naming one of the %d -journal or -engine-dir values", flagName, v, len(sources))
		case !named:
			src, path = sources[0], v
		case !slices.Contains(sources, src):
			return nil, fmt.Errorf("dashboard: %s names %q, which is no -journal or -engine-dir", flagName, src)
		}
		if path == "" {
			return nil, fmt.Errorf("dashboard: %s %q names no %s", flagName, v, noun)
		}
		if _, twice := out[src]; twice {
			return nil, fmt.Errorf("dashboard: %s is given twice for %q", flagName, src)
		}
		out[src] = path
	}
	return out, nil
}

// load reads and recovers each account's current log once, afresh, and its
// earlier runs and the engine directories' other logs through logs. Only the
// equity comparison reads the earlier runs, so a broken chain of them is
// shown on the equity card, naming both logs, and never refuses the page:
// the current run's holdings, state, alerts and day's figures do not depend
// on it.
func load(src source, benchmark string, logs *logCache) ([]account, error) {
	// Ledger folders, and adapters' record folders (adapterReading), retain
	// their account check by ledgerInstance (report.LoadCashLedgerFor);
	// alert commands require a provisioned deployment (ADR 0019, "Alerting").
	type current struct{ path, warning, name, message, ledger, ledgerInstance, instance, skips, reading, dataJob string }
	var paths []current
	for _, path := range src.journals {
		paths = append(paths, current{path: path, ledger: src.ledgers[path], ledgerInstance: filepath.Base(filepath.Dir(path)), instance: deploymentInstance(filepath.Dir(path), src.enginesRoot), skips: src.skips[path], reading: src.readings[path], dataJob: src.dataJobs[path]})
	}
	for _, dir := range src.dirs {
		path, warning, err := currentLogIn(dir, logs)
		if err != nil {
			// One directory's trouble is that account's card only.
			paths = append(paths, current{name: filepath.Base(dir), message: filepath.Base(dir) + ": " + reason(err), ledgerInstance: filepath.Base(filepath.Clean(dir)), reading: src.readings[dir], dataJob: src.dataJobs[dir]})
			continue
		}
		paths = append(paths, current{path: path, warning: warning, name: filepath.Base(dir), ledger: src.ledgers[dir], ledgerInstance: filepath.Base(filepath.Clean(dir)), instance: deploymentInstance(dir, src.enginesRoot), skips: src.skips[dir], reading: src.readings[dir], dataJob: src.dataJobs[dir]})
	}
	var out []account
	for i, c := range paths {
		a, err := loadOne(c.path, c.warning, c.ledger, c.ledgerInstance, c.instance, benchmark, logs)
		if c.message == "" && err != nil && c.name != "" {
			// An engine directory's head log that cannot be shown is that
			// account's card; only a fixed journal fails the page.
			c.message = c.name + ": " + reason(err)
		}
		if c.message != "" {
			out = append(out, account{Name: c.name, Message: c.message, Anchor: "dir-" + strconv.Itoa(i), AdapterReading: adapterReading(c.reading, c.ledgerInstance, logs), DataJob: dataJobLine(c.dataJob, c.ledgerInstance, src.units)})
			continue
		}
		if err != nil {
			return nil, err
		}
		a.SkippedDividends, a.SkipNote = report.LoadSkippedDividends(c.skips, logs.readFile)
		a.AdapterReading = adapterReading(c.reading, c.ledgerInstance, logs)
		a.DataJob = dataJobLine(c.dataJob, c.ledgerInstance, src.units)
		out = append(out, a)
	}
	return out, nil
}

// deploymentInstance identifies only a direct child of the provisioned engines
// root or its configured equivalent (docs/manual/server.md; ADR 0019, "Alerting").
// Relative paths are normalized before deriving a name; all others stay unknown.
func deploymentInstance(dir, enginesRoot string) string {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for _, root := range []string{defaultEnginesRoot, enginesRoot} {
		if root == "" {
			continue
		}
		root, err := filepath.Abs(root)
		if err == nil && filepath.Dir(absolute) == root {
			return filepath.Base(absolute)
		}
	}
	return ""
}

// faultRecorder reads r and remembers a read fault, any error other than a
// bare io.EOF (the io.Reader contract), so a log that could not be read is
// refused as unavailable and never as one that does not verify; it is refused
// either way (fail closed).
type faultRecorder struct {
	r       io.Reader
	faulted bool
}

func (f *faultRecorder) Read(b []byte) (int, error) {
	n, err := f.r.Read(b)
	if err != nil && err != io.EOF {
		f.faulted = true
	}
	return n, err
}

// loadOne reads, verifies and views the log at path, with the cash ledger at
// ledger ("" for none), and the costs ledger beside it, when they are
// ledgerInstance's (report.LoadCashLedgerFor), read afresh as the log is.
// instance names the deployment for alerts, or is empty when unknown. A
// durable log is recovered as it streams and never held whole beside its
// records (docs/manual/alerts-and-dashboard.md, "Running the dashboard").
func loadOne(path, warning, ledger, ledgerInstance, instance, benchmark string, logs *logCache) (account, error) {
	if path == "" {
		return account{}, nil
	}
	f, err := logs.open(path)
	if err != nil {
		return account{}, errors.New("read journal")
	}
	defer func() { _ = f.Close() }()
	read := &faultRecorder{r: f}
	_, entries, recovery, err := report.LoadEntriesWithRecoveryFrom(read)
	var readErr *journal.LogReadError
	if read.faulted || errors.As(err, &readErr) {
		return account{}, errors.New("read journal")
	}
	if err != nil {
		return account{}, err
	}
	envelopes := make([]event.Envelope, len(entries))
	for i, entry := range entries {
		envelopes[i] = entry.Envelope
	}
	var history report.History
	if recovery != nil {
		history = report.EarlierRunsOfRecovery(path, *recovery, logs.earlier)
	}
	a, err := view(history, report.LoadCashLedgerFor(ledger, ledgerInstance, logs.readFile), report.LoadCostLedgerFor(ledger, ledgerInstance, logs.readFile), envelopes, entries, instance, benchmark)
	if err != nil {
		return account{}, err
	}
	a.Warning = warning
	return a, nil
}

// currentLogIn returns the path of the current run in an engine's log
// directory: the head of its chain of runs, the log no other log's approval
// names as its previous log, ties broken by the engine's own latest-run rule
// (restart.ChainHead over the engine's listing, restart.ListLogs). Each
// log's first records are all the head is found by. warning names a log the
// chain names that is newer by modification time than the head, a log
// restored without its time, which the engine would take for the latest run
// at its next start; it is "" when there is none.
func currentLogIn(dir string, logs *logCache) (path, warning string, err error) {
	files, err := restart.ListLogs(dir, ".log")
	if err != nil {
		return "", "", errors.New("read the engine directory")
	}
	logs.sweep(dir, files)
	read := map[string]bool{}
	head, newer, err := restart.ChainHead(files,
		func(name string) (journal.Recovery, error) { return logs.start(filepath.Join(dir, name)) },
		func(name string) (journal.Recovery, error) {
			read[filepath.Join(dir, name)] = true
			return logs.tiedWhole(filepath.Join(dir, name))
		})
	if head != "" {
		delete(read, filepath.Join(dir, head))
	}
	// Only the logs this request's tie read stay whole; a log the tie no
	// longer reaches, and the head, are dropped.
	logs.keepTied(dir, read)
	if err != nil {
		return "", "", err
	}
	if head == "" {
		if len(files) > 0 {
			return "", "", errAbandoned
		}
		if _, err := logs.stat(filepath.Join(dir, "run.env")); !errors.Is(err, fs.ErrNotExist) {
			return "", "", errors.New("run settings without a journal")
		}
		return "", "", errNoRun
	}
	if newer != "" {
		warning = report.RestoredLogNewer(newer, head)
	}
	return filepath.Join(dir, head), warning, nil
}

// logCache keeps, by path, size and modification time, what the page reads
// of logs other than the current one: of an earlier run's log only what the
// chain and the equity history read (report.ForHistory), and of any other
// log only its first records, which the chain's head is found by. A durable
// log is only ever appended to, so a log whose size and time are unchanged
// holds what it held: an earlier run's log is read again only when its size
// or modification time changes, and the current log, never kept whole, is
// read and verified afresh on every request. A log that ties with the
// current run for the chain's head (the log a resumed run copied) is read
// whole by the engine's latest-run rule; it is kept whole by its size and
// modification time, so it too is read again only when it changes, and the
// head is never kept whole. An entry whose file is gone is dropped.
type logCache struct {
	stat      func(string) (fs.FileInfo, error)
	readFile  func(string) ([]byte, error)
	open      func(string) (io.ReadCloser, error)
	benchmark string
	mu        sync.Mutex
	starts    map[string]cachedLog
	histories map[string]cachedLog
	tied      map[string]cachedLog
	// alerts is the reporter's rules over a log's records (report.Alerts;
	// tests: a counter); raised keeps each log's alert keys' hashes.
	alerts func([]event.Envelope, string) ([]report.Alert, error)
	raised map[string]cachedAlerts
}

// newLogCache is an empty cache reading whole logs with readFile, and the
// first records of a log and the current log, as a stream, through open.
func newLogCache(readFile func(string) ([]byte, error), open func(string) (io.ReadCloser, error)) *logCache {
	return &logCache{stat: os.Stat, readFile: readFile, open: open, starts: map[string]cachedLog{}, histories: map[string]cachedLog{}, tied: map[string]cachedLog{},
		alerts: report.Alerts, raised: map[string]cachedAlerts{}}
}

// cachedLog is what is kept of one log, or the reason it does not recover,
// as of its size and modification time. refused is why the page refuses an
// earlier run's log that recovers (logCache.earlier): its first records
// still find the chain's head, but it is never history.
type cachedLog struct {
	size     int64
	modified time.Time
	recovery journal.Recovery
	err      error
	refused  error
}

func (c cachedLog) current(info fs.FileInfo) bool {
	return c.size == info.Size() && c.modified.Equal(info.ModTime())
}

// startGroups is how many committed groups a log's start holds: its
// configuration's and its approval's (ADR 0027).
const startGroups = 2

// start returns the first records of the log at path. A file that cannot
// be read is not kept, so a fault fixed at the file is seen on the next
// request.
func (c *logCache) start(path string) (journal.Recovery, error) {
	info, err := c.stat(path)
	if err != nil {
		c.drop(path)
		return journal.Recovery{}, errors.New("cannot be read")
	}
	c.mu.Lock()
	hit, ok := c.histories[path]
	if !ok || !hit.current(info) {
		hit, ok = c.starts[path]
	}
	c.mu.Unlock()
	if ok && hit.current(info) {
		return hit.recovery, hit.err
	}
	f, err := c.open(path)
	if err != nil {
		return journal.Recovery{}, errors.New("cannot be read")
	}
	defer func() { _ = f.Close() }()
	recovery, err := journal.RecoverLogStart(f, startGroups)
	var readErr *journal.LogReadError
	if errors.As(err, &readErr) {
		return journal.Recovery{}, errUnreadable
	}
	err = unverified(err)
	c.mu.Lock()
	c.starts[path] = cachedLog{size: info.Size(), modified: info.ModTime(), recovery: recovery, err: err}
	c.mu.Unlock()
	return recovery, err
}

// earlier returns what the chain and the history read of the earlier run's
// log at path (report.ForHistory). A file that cannot be read is not kept. A
// log the page refuses for a reconciliation result recorded as an input
// (report.RefuseEntryReconciliation, ADR 0019) is kept with that refusal and
// never given as history, so the chain shows it as a broken link on every
// read (docs/manual/alerts-and-dashboard.md, "The history across restarts").
func (c *logCache) earlier(path string) (journal.Recovery, error) {
	info, err := c.stat(path)
	if err != nil {
		c.drop(path)
		return journal.Recovery{}, errors.New("cannot be read")
	}
	c.mu.Lock()
	hit, ok := c.histories[path]
	c.mu.Unlock()
	if ok && hit.current(info) {
		return hit.history()
	}
	recovery, err := c.whole(path)
	if errors.Is(err, errUnreadable) {
		return journal.Recovery{}, err
	}
	kept := cachedLog{size: info.Size(), modified: info.ModTime(), recovery: report.ForHistory(recovery, c.benchmark), err: err}
	// Damage after the committed groups (an oversized final fragment) comes
	// back beside them, so their refusal is checked too and wraps first:
	// the chain gives the evidence-preservation stop, with the damage named
	// beside it (AGENTS.md rule 6).
	if refused := report.RefuseEntryReconciliation(recovery.Entries); refused != nil && err != nil {
		kept.refused = fmt.Errorf("%w; %w", refused, err)
	} else {
		kept.refused = refused
	}
	c.mu.Lock()
	c.histories[path] = kept
	delete(c.starts, path)
	c.mu.Unlock()
	return kept.history()
}

// history is what an earlier run's kept log gives the chain: its refusal
// when the page refuses it, so the chain shows it as a broken link.
func (c cachedLog) history() (journal.Recovery, error) {
	if c.refused != nil {
		return journal.Recovery{}, c.refused
	}
	return c.recovery, c.err
}

// errUnreadable is a log file that cannot be read; the reason is not shown,
// since a reader of the page is not told the server's paths.
var errUnreadable = errors.New("cannot be read")

// whole reads and recovers the log at path, keeping nothing; earlier and
// tiedWhole keep what they need of it.
func (c *logCache) whole(path string) (journal.Recovery, error) {
	raw, err := c.readFile(path)
	if err != nil {
		return journal.Recovery{}, errUnreadable
	}
	recovery, err := journal.RecoverLog(bytes.NewReader(raw))
	return recovery, unverified(err)
}

// unverified names err, a refusal of a log the page could read, as a log
// that does not verify (journalquery.ErrDoesNotVerify), as the reader names
// damage further into the head log, so damage met while finding the current
// run is named so too. A read fault is errUnreadable before it gets here, and
// a log that repeats a key is left as it is: its own refusal, never named
// damage (docs/runbooks/durable-log.md, "A log that repeats a key").
func unverified(err error) error {
	var repeated *journal.RepeatedKeyError
	if err == nil || errors.As(err, &repeated) {
		return err
	}
	return unverifiedLog{err}
}

// unverifiedLog is unverified's refusal: it prints and unwraps to the
// recovery's own error and matches journalquery.ErrDoesNotVerify.
type unverifiedLog struct{ err error }

func (u unverifiedLog) Error() string { return u.err.Error() }

func (u unverifiedLog) Unwrap() error { return u.err }

func (unverifiedLog) Is(target error) bool { return target == journalquery.ErrDoesNotVerify }

// tiedWhole is whole for a log that ties for the chain's head, kept by its
// size and modification time. A file that cannot be read is not kept.
func (c *logCache) tiedWhole(path string) (journal.Recovery, error) {
	info, err := c.stat(path)
	if err != nil {
		c.drop(path)
		return journal.Recovery{}, errUnreadable
	}
	c.mu.Lock()
	hit, ok := c.tied[path]
	c.mu.Unlock()
	if ok && hit.current(info) {
		return hit.recovery, hit.err
	}
	recovery, err := c.whole(path)
	if errors.Is(err, errUnreadable) {
		return journal.Recovery{}, err
	}
	c.mu.Lock()
	c.tied[path] = cachedLog{size: info.Size(), modified: info.ModTime(), recovery: recovery, err: err}
	c.mu.Unlock()
	return recovery, err
}

// keepTied drops every whole log kept from dir except those in keep, the logs
// the latest request's tie read: a log the tie no longer reaches, or that
// became the chain's head, is not kept whole.
func (c *logCache) keepTied(dir string, keep map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for path := range c.tied {
		if filepath.Dir(path) == filepath.Clean(dir) && !keep[path] {
			delete(c.tied, path)
		}
	}
}

// drop forgets the log at path.
func (c *logCache) drop(path string) {
	c.mu.Lock()
	delete(c.starts, path)
	delete(c.histories, path)
	delete(c.tied, path)
	c.mu.Unlock()
}

// sweep forgets every log kept from dir that its listing no longer holds.
func (c *logCache) sweep(dir string, files []restart.LoggedFile) {
	listed := map[string]bool{}
	for _, f := range files {
		listed[filepath.Join(dir, f.Name)] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range []map[string]cachedLog{c.starts, c.histories, c.tied} {
		for path := range m {
			if filepath.Dir(path) == filepath.Clean(dir) && !listed[path] {
				delete(m, path)
			}
		}
	}
}

// retained is how many records the cache keeps of the log at path.
func (c *logCache) retained(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.starts[path].recovery.Entries) + len(c.histories[path].recovery.Entries) + len(c.tied[path].recovery.Entries)
}

// held reports whether the cache keeps anything of the log at path.
func (c *logCache) held(path string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, start := c.starts[path]
	_, earlier := c.histories[path]
	_, tied := c.tied[path]
	return start || earlier || tied
}

func view(history report.History, ledger report.CashLedger, costs report.CostLedger, envelopes []event.Envelope, entries []journal.Entry, instance, benchmark string) (account, error) {
	date, err := report.LastDate(envelopes)
	if err != nil {
		return account{}, err
	}
	summary, err := report.SummarizeWithCosts(history, ledger, costs, envelopes, date, benchmark)
	if err != nil {
		return account{}, err
	}
	// The log's latest event is often dated after its latest session, a
	// failed reading's among them, so the cash check is that session's.
	summary.LatestCashCheck(envelopes)
	alerts, err := report.JournalAlertsForDashboard(envelopes, entries, instance)
	if err != nil {
		return account{}, err
	}
	a := account{Summary: summary}
	for _, al := range alerts {
		// A superseded alert is no longer current, so it is not listed
		// (docs/manual/alerts-and-dashboard.md, the sell-ended row).
		if al.History {
			continue
		}
		a.Alerts = append(a.Alerts, alertView{Kind: al.Kind, Severity: al.Severity, At: al.At, Title: al.Title, Body: al.Body})
	}
	return a, nil
}
