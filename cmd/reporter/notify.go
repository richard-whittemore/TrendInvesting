package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// sender delivers one alert over one channel.
type sender interface {
	name() string
	// send delivers a; repeat is 0 for the alert's first delivery on this
	// channel and counts its repeats after that.
	send(a report.Alert, repeat int) error
}

// echoOnly marks a sender that shows an alert to whoever is watching the
// terminal and reaches no one else, so it never counts as a delivery.
type echoOnly interface{ echo() }

// summaryTaker marks a sender that may be given the daily summary, which
// carries the account's balances. Only the owner's own ntfy server is one: a
// public relay can be read by anyone who learns the topic (owner decision
// 2026-10-17, docs/live-trading/plan.md section 7), and the summary is a
// routine message that never opens an incident (ADR 0019,
// "Alerting"; docs/manual/alerts-and-dashboard.md, "The delivery rules": a
// page always means an incident).
type summaryTaker interface{ takesSummary() bool }

// kindSummary is the daily summary's kind: a routine message, not an
// incident, and the one message that carries balances.
const kindSummary report.Kind = "daily-summary"

// kindSummaryNoChannel is the routine notice that the daily summary has no
// channel that takes it.
const kindSummaryNoChannel report.Kind = "daily-summary-no-channel"

// publicNtfy reports whether an ntfy server is the public ntfy.sh relay. A
// trailing dot on the host names the same server, so it is stripped before the
// comparison. A host with any non-ASCII byte is treated as public too: it may
// name ntfy.sh once net/http converts it (a Unicode full stop, fullwidth
// letters), and it cannot be proved otherwise. Any spelling that reaches the
// public relay is the public relay and never takes the summary
// (docs/manual/alerts-and-dashboard.md, "The delivery rules").
func publicNtfy(server string) (bool, error) {
	u, err := url.Parse(server)
	if err != nil || u.Host == "" {
		return false, errors.New("reporter: TI_NTFY_SERVER must be an absolute URL such as https://ntfy.example.org")
	}
	for i := 0; i < len(u.Host); i++ {
		if u.Host[i] >= 0x80 {
			return true, nil
		}
	}
	host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	return host == "ntfy.sh" || strings.HasSuffix(host, ".ntfy.sh"), nil
}

const defaultPushoverURL = "https://api.pushover.net/1/messages.json"

// withSecretsFile returns a lookup that answers from getenv, and, for a name
// the environment leaves empty, from the KEY=VALUE lines of the secrets file
// at path: under systemd the secrets arrive as a credential file
// (LoadCredential), never in the environment (deploy/etc/secrets.env.example).
// Blank lines and # comments are skipped and values are trimmed. A file that
// cannot be read, or a line that is not KEY=VALUE, is reported in the error,
// which names the line's number and never its text, which may be a secret;
// the lookup still answers from the environment and every line that reads,
// so a fault leaves unset only what it touches and each channel is judged on
// its own secrets (ADR 0019, "Alerting": one channel's fault must not silence
// another).
func withSecretsFile(getenv func(string) string, path string) (func(string) string, error) {
	values := map[string]string{}
	lookup := func(key string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return values[key]
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return lookup, errors.New("reporter: the secrets file cannot be read; check -secrets-file names the credential file")
	}
	var faults []error
	for n, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) == "" {
			faults = append(faults, fmt.Errorf("reporter: the secrets file's line %d is not KEY=VALUE", n+1))
			continue
		}
		values[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return lookup, errors.Join(faults...)
}

// channelFault is a fault that sets a channel aside: the channel's name and
// why, never a secret's value. It is in the channel's configuration, unless
// records marks the channel's records in the state file refused, which the
// secrets cannot cause. The channel is set aside, unless repeated marks a
// name given again in -channel, whose first entry stands.
type channelFault struct {
	channel  string
	err      error
	repeated bool
	records  bool
}

// alert is the fault as the owner is told of it (alerts and dashboard,
// "Where alerts go").
func (f channelFault) alert(account string, at time.Time) report.Alert {
	if f.repeated {
		return report.ChannelRepeatedAlert(account, f.channel, f.err, at)
	}
	if f.records {
		return report.ChannelRecordsRefusedAlert(account, f.channel, f.err, at)
	}
	return report.ChannelRefusedAlert(account, f.channel, f.err, at)
}

// unavailable are the faults of channels set aside: the ones a run keeps
// records for, waits on and lists as not delivering. A repeated name is none
// of those, since its first entry is judged on its own (alerts and dashboard,
// "Where alerts go").
func unavailable(faults []channelFault) []channelFault {
	return slices.DeleteFunc(slices.Clone(faults), func(f channelFault) bool { return f.repeated })
}

// channelKind is one delivery channel: its sender's type, as an empty value
// that answers for a channel set aside, which has no sender, and how the
// sender is built from its secrets.
type channelKind struct {
	sender sender
	build  func(getenv func(string) string, client *http.Client) (sender, error)
}

// channelKinds is every delivery channel there is, and the only list of
// them: buildSenders builds from it and canResolve asks it, so a channel
// cannot be added to one without the other.
var channelKinds = []channelKind{
	{ntfySender{}, ntfyFrom},
	{&pushoverSender{}, pushoverFrom},
	{&issuesSender{}, githubIssuesFrom},
}

// channelKindOf is the delivery channel named.
func channelKindOf(name string) (channelKind, bool) {
	for _, kind := range channelKinds {
		if kind.sender.name() == name {
			return kind, true
		}
	}
	return channelKind{}, false
}

// channelNames are the names -channel takes.
func channelNames() []string {
	names := []string{"stdout"}
	for _, kind := range channelKinds {
		names = append(names, kind.sender.name())
	}
	return names
}

// buildSenders builds every channel named, each validated on its own: a
// channel whose secret or setting is empty or malformed, or whose name is
// unknown, is set aside as a fault and the others are still built, so one
// bad secret never silences every channel (ADR 0019, "Alerting"). A name
// given more than once is built from its first entry only, so one endpoint
// has one sender and one set of set-aside counters (alerts and dashboard,
// "Where alerts go"). Each later entry is a fault marked repeated, which sets
// no channel aside: every caller passes only unavailable(faults) to what
// treats a channel as set aside, since a working channel counted as set aside
// would have a recovered alert's record held for it, silencing that alert's
// next incident (awaitingResolve). Empty entries name no channel, so each is
// an unknown name of its own. The error
// is set only when no channel that reaches a person was built: it joins every
// fault, since nothing can then deliver.
func buildSenders(channels string, getenv func(string) string, client *http.Client, out io.Writer) ([]sender, []channelFault, error) {
	var senders []sender
	var faults []channelFault
	reaches := false
	named := map[string]bool{}
	for _, c := range strings.Split(channels, ",") {
		name := strings.TrimSpace(c)
		if name != "" && named[name] {
			err := fmt.Errorf("reporter: channel %q named more than once in -channel; only its first entry is used", name)
			faults = append(faults, channelFault{channel: faultName(name), err: err, repeated: true})
			continue
		}
		named[name] = true
		if name == "stdout" {
			senders = append(senders, stdoutSender{out: out})
			continue
		}
		var s sender
		var err error
		if kind, ok := channelKindOf(name); ok {
			s, err = kind.build(getenv, client)
		} else {
			err = fmt.Errorf("reporter: unknown channel %q (%s)", c, strings.Join(channelNames(), ", "))
		}
		if p, ok := s.(*pushoverSender); ok {
			p.warn = out
		}
		if err != nil {
			faults = append(faults, channelFault{channel: faultName(name), err: err})
			continue
		}
		senders = append(senders, s)
		reaches = true
	}
	if !reaches {
		errs := make([]error, 0, len(faults)+1)
		for _, f := range faults {
			errs = append(errs, f.err)
		}
		errs = append(errs, errors.New("reporter: no delivery channel named; stdout only shows alerts on the terminal and reaches no one, so add ntfy or pushover"))
		return nil, faults, errors.Join(errs...)
	}
	return senders, faults, nil
}

// faultName is a channel's name as a fault carries it. The state file is
// JSON, which cannot hold a name that is not UTF-8: such a name is kept
// quoted, so its fault keys read back the same at the next firing and the
// working channels still deliver (ADR 0019, "Alerting").
func faultName(name string) string {
	if !utf8.ValidString(name) {
		return strconv.Quote(name)
	}
	return name
}

// ntfyFrom builds the ntfy channel from its secrets: the topic, which is the
// only secret, and the server, the public ntfy.sh relay when unset.
func ntfyFrom(getenv func(string) string, client *http.Client) (sender, error) {
	topic := getenv("TI_NTFY_TOPIC")
	if topic == "" {
		return nil, errors.New("reporter: the ntfy channel needs TI_NTFY_TOPIC (an unguessable topic name; it is the only secret)")
	}
	server := getenv("TI_NTFY_SERVER")
	if server == "" {
		server = "https://ntfy.sh"
	}
	public, err := publicNtfy(server)
	if err != nil {
		return nil, err
	}
	return ntfySender{server: strings.TrimRight(server, "/"), topic: topic, client: client, public: public, down: newChannelDown("ntfy")}, nil
}

// pushoverFrom builds the Pushover channel from its secrets: the application's
// API token and the owner's user key, and the messages endpoint, Pushover's own
// when unset. An endpoint that is not an absolute URL is refused here, where it
// names the channel, rather than failing every send.
func pushoverFrom(getenv func(string) string, client *http.Client) (sender, error) {
	token := getenv("TI_PUSHOVER_APP_TOKEN")
	if token == "" {
		return nil, errors.New("reporter: the pushover channel needs TI_PUSHOVER_APP_TOKEN (the application's API token; it is a secret)")
	}
	user := getenv("TI_PUSHOVER_USER_KEY")
	if user == "" {
		return nil, errors.New("reporter: the pushover channel needs TI_PUSHOVER_USER_KEY (the owner's user key; it is a secret)")
	}
	endpoint := getenv("TI_PUSHOVER_URL")
	if endpoint == "" {
		endpoint = defaultPushoverURL
	}
	if !secureEndpoint(endpoint) {
		return nil, errors.New("reporter: TI_PUSHOVER_URL must be an https URL such as https://api.pushover.net/1/messages.json (http is allowed only for a loopback host)")
	}
	return &pushoverSender{url: endpoint, token: token, user: user, client: client, down: newChannelDown("pushover")}, nil
}

// secureEndpoint reports whether the address a secret is posted to is https,
// or http on a loopback host (a stand-in on the same machine), with no user
// information. The address's text is never in an error.
func secureEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		ip := net.ParseIP(u.Hostname())
		return u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	}
	return false
}

// channelKey is the state-file key recording that one channel took one alert.
func channelKey(channel, alertKey string) string { return channel + "|" + alertKey }

// channelDown tracks one phone channel for one firing. No answer stops
// the channel immediately. Two slow or unsuccessful answers also stop it.
// Slow means more than half -send-timeout. A slow failure counts once.
// Fast successes neither count nor reset the count. Later
// sends and cancels fail at once as not tried. Each untaken alert stays due
// through its own delivery record (channelKey) for the next firing
// (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Where alerts go").
//
// At the server's 30-second timeout, the two counted answers cost at most
// about 60 seconds per phone channel. Both phones plus GitHub's separate
// 30-second limit (issuesSender) can use about 150 seconds of the unit's
// 4-minute TimeoutStartSec (deploy/systemd/ti-reporter@.service). Fast
// successes have no combined limit, and the unit, clock and Gateway checks
// have their own bounds. Systemd can still stop a run, so each delivery is
// saved as it is taken (alerts-and-dashboard.md, "Where alerts go").
//
// A nil channelDown never marks the channel down.
type channelDown struct {
	channel string
	mu      sync.Mutex
	counted int
	err     error
}

// newChannelDown is the channel's record for this firing, shared by every
// copy of the channel's sender.
func newChannelDown(channel string) *channelDown { return &channelDown{channel: channel} }

// check refuses a request when the channel failed earlier in the firing.
func (d *channelDown) check() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// note records the outcome for later requests without changing this one's
// result. The elapsed time includes reading the answer.
func (d *channelDown) note(err error, elapsed, timeout time.Duration) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return
	}
	if errors.Is(err, errNoAnswer) {
		d.err = fmt.Errorf("not tried: %s failed earlier in this firing (%w)", d.channel, err)
	} else if err != nil || (timeout > 0 && elapsed > timeout/2) {
		d.counted++
		if d.counted == 2 {
			d.err = fmt.Errorf("not tried: %s answered slowly or unsuccessfully twice earlier in this firing", d.channel)
		}
	}
}

// errNoAnswer marks a request that got no answer: it timed out or failed on
// the way.
var errNoAnswer = errors.New("no answer")

// noAnswer is err, a request that got no answer, marked errNoAnswer; its text
// is unchanged.
func noAnswer(err error) error { return noAnswerError{err} }

type noAnswerError struct{ err error }

func (e noAnswerError) Error() string   { return e.err.Error() }
func (e noAnswerError) Unwrap() []error { return []error{e.err, errNoAnswer} }

// deliver sends an alert to every delivery channel it is due on
// (report.Due: not yet taken, or a repeating, unacknowledged alert last taken
// at least every ago) and records each success in seen and its time in sent.
// An alert counts as delivered only when every delivery channel has taken it:
// a failure on one channel is never covered by another's success, and only
// the channel that failed is tried again. The terminal echo shows an alert
// while any channel still lacks it and never counts. The daily summary goes
// only to a channel that takes it (summaryTaker), and is not sent when there
// is none: the caller says so (summaryRoute). Each repeat a channel takes is counted in repeats, so the
// channel can tell a repeat from the first delivery. After each success,
// record saves the state, so a run stopped midway has saved every delivery
// it made. The error joins every channel failure and every failed save.
// policy routes the alert (alerts-and-dashboard.md, "Paging invariant"); a nil
// policy sends it to every channel due at once, and the caller says why.
func deliver(senders []sender, a report.Alert, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, now time.Time, every time.Duration, record func() error, policy *pagingPolicy, unsavedCorrections ...string) error {
	return deliverClassified(senders, a, seen, sent, repeats, now, every, record, policy, policy.nearAt(now), nil, unsavedCorrections...)
}

// deliverNoted is deliver for the account's pages, which say when the
// reporter's state could not be saved: note is asked at each send, so a
// page sent after any failed save of the firing says so, including the
// routing save and one between two channels of this alert (ADR 0019,
// "Alerting": a page is never withheld, and a state that cannot be saved is
// said; alerts-and-dashboard.md, "The delivery rules").
func deliverNoted(senders []sender, a report.Alert, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, now time.Time, every time.Duration, record func() error, policy *pagingPolicy, note func() string, unsavedCorrections ...string) error {
	return deliverClassified(senders, a, seen, sent, repeats, now, every, record, policy, policy.nearAt(now), note, unsavedCorrections...)
}

// deliverClassified is deliver with the session classification its receipts
// are kept under (keepReceipt), for a caller that has already routed the
// alert under a firing's classification and passes a nil policy (pageRun).
// A non-nil note is asked just before each send; a non-empty answer marks
// that page (withStateNotSaved; deliverNoted).
func deliverClassified(senders []sender, a report.Alert, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, now time.Time, every time.Duration, record func() error, policy *pagingPolicy, near bool, note func() string, unsavedCorrections ...string) error {
	// Account changes are routine notices, never pages, even when the
	// paging delay is bypassed (manual, "The history across restarts").
	if a.Kind == kindAccountChanged {
		var routine []sender
		for _, s := range senders {
			if s.name() != "pushover" {
				routine = append(routine, s)
			}
		}
		senders = routine
	}
	// A routing or delivery save persists every corrected clock. Recheck
	// only those channels before sending. Other senders can share a
	// channel name and keep their original due decision (server.md,
	// "After a clock step").
	correctionsSaved := false
	save := func() error {
		err := record()
		if err == nil {
			correctionsSaved = true
		}
		return err
	}
	var policyErr error
	if policy != nil {
		key := channelKey("escalation", a.Key)
		before := sent[key]
		observed := sent[channelKey("observed", a.Key)]
		receiptsBefore := len(seen)
		senders, a, every, policyErr = policy.routeAndCancel(senders, a, seen, sent, now, every)
		if !before.Equal(sent[key]) || !observed.Equal(sent[channelKey("observed", a.Key)]) || receiptsBefore != len(seen) {
			policyErr = errors.Join(policyErr, save())
		}
	}

	var pending []sender
	for _, s := range senders {
		_, echo := s.(echoOnly)
		if t, ok := s.(summaryTaker); !echo && a.Kind == kindSummary && (!ok || !t.takesSummary()) {
			continue
		}
		key := channelKey(s.name(), a.Key)
		// Keep the corrected timestamp in sent for any later save.
		last := sent[key]
		if !correctionsSaved && slices.Contains(unsavedCorrections, key) {
			last = time.Time{}
		}
		if echo || report.Due(a, seen[key], last, now, every) {
			pending = append(pending, s)
		}
	}
	reaching := 0
	for _, s := range pending {
		if _, echo := s.(echoOnly); !echo {
			reaching++
		}
	}
	if reaching == 0 {
		return policyErr
	}
	// An issue tracker is sent the alert after every other channel, so a
	// slow one never holds back a page (ADR 0019, "Alerting").
	pending = trackersLast(pending)
	var failures []error
	failures = append(failures, policyErr)
	for _, s := range pending {
		key := channelKey(s.name(), a.Key)
		if correctionsSaved && slices.Contains(unsavedCorrections, key) && !report.Due(a, seen[key], sent[key], now, every) {
			continue
		}
		repeat := 0
		if seen[key] {
			repeat = nextCount(repeats[key])
		}
		page := a
		if note != nil {
			if n := note(); n != "" {
				page = withStateNotSaved(a, n)
			}
		}
		err := s.send(page, repeat)
		if _, echo := s.(echoOnly); echo {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", s.name(), err))
			continue
		}
		keepReceipt(s, a, seen, now, near)
		seen[key] = true
		if a.Repeat || policy != nil {
			sent[key] = now
		}
		if repeat > 0 {
			repeats[key] = repeat
		}
		if err := save(); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// issueTracking marks a channel that writes to an issue tracker
// (issuesSender): it is sent every alert after the channels that page.
type issueTracking interface{ tracksIssues() }

// trackersLast is senders in their order, with the issue trackers moved to
// the end.
func trackersLast(senders []sender) []sender {
	first, last := splitTrackers(senders)
	return append(first, last...)
}

// splitTrackers parts senders into the channels that page and the issue
// trackers, each in its order.
func splitTrackers(senders []sender) (paging, trackers []sender) {
	for _, s := range senders {
		if _, ok := s.(issueTracking); ok {
			trackers = append(trackers, s)
			continue
		}
		paging = append(paging, s)
	}
	return paging, trackers
}

type stdoutSender struct{ out io.Writer }

func (stdoutSender) name() string { return "stdout" }

func (stdoutSender) echo() {}

func (s stdoutSender) send(a report.Alert, _ int) error {
	_, err := fmt.Fprintf(s.out, "[%s] %s\n%s\n\n", a.Severity, a.Title, a.Body)
	return err
}

// withPhoneAccount gives both phone channels the journal configuration's
// account even for alerts labelled by host or instance
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func withPhoneAccount(senders []sender, account string) {
	for i, s := range senders {
		switch phone := s.(type) {
		case ntfySender:
			phone.account = account
			senders[i] = phone
		case *pushoverSender:
			phone.account = account
		}
	}
}

// escapedToken includes the backslash so a Go escape can be separated
// from the account number immediately after it
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
var escapedToken = regexp.MustCompile(`\\[A-Za-z0-9]+`)

// inWordAccount finds paper (DU, DF) and live (U) account candidates inside
// words such as delivery IDs, with or without a journal
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
// A paper match takes the whole run of capitals and digits from DU or DF
// and must hold a digit, so no account inside the run is left unchecked.
// A live match is a U and seven or more digits and takes the whole digit run,
// so no digit of a longer run reaches the phone (ADR 0028). Each match is
// checked with accountid.Is, so words like DUPLICATE stay readable.
var inWordAccount = regexp.MustCompile(`D[UF][0-9A-Z]*\d[0-9A-Z]*|U\d{7,}`)

// matchAccountLiteral reports every occurrence of a nonempty account ID or
// key, including overlaps (docs/manual/alerts-and-dashboard.md, "Account
// numbers on the phone"). KMP retains the longest matching prefix after each
// match so even a repetitive delivery ID takes linear time.
func matchAccountLiteral(text, id string, match func(start, end int)) {
	prefix := make([]int, len(id))
	advance := func(matched int, b byte) int {
		for matched > 0 && id[matched] != b {
			matched = prefix[matched-1]
		}
		if id[matched] == b {
			matched++
		}
		return matched
	}
	for i := 1; i < len(id); i++ {
		prefix[i] = advance(prefix[i-1], id[i])
	}
	matched := 0
	for i := 0; i < len(text); i++ {
		matched = advance(matched, text[i])
		if matched == len(id) {
			match(i+1-len(id), i+1)
			matched = prefix[matched-1]
		}
	}
}

// spanFiller stands in for a masked span while later passes read the text,
// keeping every offset: it is not a letter or digit, so like the redaction
// marker it ends a token and starts no account match.
const spanFiller byte = 0

// accountSpans indexes, by start offset, every span of text the phone copy
// masks, in the order the manual gives (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone"; internal/accountid): whole-token account
// numbers, then the account-shaped tail of each Go escape, then paper and
// live numbers inside words (accountPasses). The passes read the original
// text, so an account that sticks out past an extra literal, such as a
// redacted key, is still seen whole. When there are extra literals they read
// the text a second time with every literal occurrence blanked, so each
// occurrence also ends a word, as the redaction marker would, and an account
// written right against it is masked. Every occurrence of each extra literal
// is found in the original text, and every occurrence of each configured
// account in the text read with ASCII letters upper-cased (same offsets), so
// a configured account is masked in either case; a configured ID that is not
// account-shaped is masked only as a whole word, where masked spans and
// literal occurrences also end words. Each
// literal occurrence's start, end and every offset inside it are also word
// edges independently of the other occurrences: an account between any two
// edges, a parsed escape's end or ordinary word boundaries is masked
// (accountid.Bounded), so one that starts anywhere inside one occurrence and
// ends at the next is read whole. Strictly overlapping
// spans merge into one redaction, so none cuts another short; key
// occurrences that only touch stay separate redactions.
// Last, a run with an account-shaped tail beside a span is masked
// (recordAccountsBesideSpans). It returns nil when nothing matches. Blanking,
// the bounded pass, that last sweep and merging are linear in the length of text.
func accountSpans(text string, accounts []string, extra ...string) []int {
	// Index by byte offset to merge in linear time even when a literal
	// matches at every position. Only the longest match at each start matters.
	var ends []int
	record := func(start, end int) {
		if ends == nil {
			ends = make([]int, len(text))
		}
		ends[start] = max(ends[start], end)
	}
	accountPasses([]byte(text), record)
	// Literal occurrences can overlap, so they are blanked by one sweep of
	// a running count of the occurrences covering each byte. Starts and ends
	// are counted apart so an occurrence that only touches another closes its
	// group before the next opens ("Account numbers on the phone").
	if len(extra) > 0 {
		opens := make([]int, len(text)+1)
		closes := make([]int, len(text)+1)
		edge := wordEdges(text)
		for _, literal := range extra {
			if literal != "" && len(literal) <= len(text) {
				matchAccountLiteral(text, literal, func(start, end int) {
					record(start, end)
					opens[start]++
					closes[end]++
					edge[start], edge[end] = true, true
				})
			}
		}
		bounded := []byte(text)
		covered := make([]bool, len(text))
		start, overlap := 0, false
		for i, open := 0, 0; i <= len(text); i++ {
			if open -= closes[i]; open == 0 && overlap {
				// Strictly overlapping keys hide internal word boundaries.
				// Include both adjoining runs in the union, stopping at any
				// other key, even one that only touches it, so each gap is
				// scanned at most twice ("Account numbers on the phone").
				for start > 0 && !covered[start-1] && isWordByte(text[start-1]) {
					start--
				}
				end := i
				for end < len(text) && opens[end] == 0 && isWordByte(text[end]) {
					end++
				}
				record(start, end)
				overlap = false
			}
			if open == 0 {
				start = i
			}
			if open += opens[i]; open > 0 {
				bounded[i] = spanFiller
				covered[i] = true
				overlap = overlap || open > 1
			}
		}
		// Every byte inside an occurrence is masked anyway, so an account may
		// start or end at any of them, word edge or not, and still not cut
		// the redaction short ("Account numbers on the phone").
		for i, inside := range covered {
			edge[i] = edge[i] || inside
		}
		accountid.Bounded(text, edge, record)
		accountPasses(bounded, record)
	}
	// The text is searched upper-cased byte by byte, so a known account
	// quoted in either case is masked (fail closed). ASCII upper-casing keeps
	// every byte offset; strings.ToUpper can change the length of non-ASCII
	// text and so must not be used here.
	var upperText string
	var aliases []string
	for _, id := range accounts {
		// A configured ID with the shape of a broker account number is
		// masked wherever it appears, inside words too. Any other configured
		// ID holding a digit (a dry-run alias) is masked only as a whole
		// word, below, so figures and names that merely contain its digits
		// stay readable (docs/manual/alerts-and-dashboard.md, "Account
		// numbers on the phone"). The shape is read upper-cased, so an
		// account configured in lower case is still masked (fail closed).
		if len(id) > len(text) || !strings.ContainsAny(id, "0123456789") {
			continue
		}
		if upperText == "" {
			upperText = asciiUpper(text)
		}
		upperID := asciiUpper(id)
		if !accountid.Is(upperID) {
			aliases = append(aliases, upperID)
			continue
		}
		matchAccountLiteral(upperText, upperID, record)
	}
	if len(aliases) > 0 {
		// An alias's word edges are the ones every pass uses (wordEdges,
		// including the end of a parsed Go escape), plus the start, end and
		// every offset inside each extra literal occurrence and each span
		// already masked, since each ends a word as the redaction marker
		// would ("Account numbers on the phone"). A running count of
		// covering spans keeps this linear even when a literal matches at
		// every position.
		edge := wordEdges(text)
		delta := make([]int, len(text)+2)
		cover := func(start, end int) {
			delta[start]++
			delta[end+1]--
		}
		for _, literal := range extra {
			if literal != "" && len(literal) <= len(text) {
				matchAccountLiteral(text, literal, cover)
			}
		}
		for start, end := range ends {
			if end > start {
				cover(start, end)
			}
		}
		for i, open := 0, 0; i <= len(text); i++ {
			if open += delta[i]; open > 0 {
				edge[i] = true
			}
		}
		for _, upperID := range aliases {
			matchAccountLiteral(upperText, upperID, func(start, end int) {
				if edge[start] && edge[end] {
					record(start, end)
				}
			})
		}
	}
	if ends != nil {
		recordAccountsBesideSpans(text, ends, record)
	}
	return ends
}

// asciiUpper upper-cases ASCII letters only, so the result has the same
// length and byte offsets as s (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone").
func asciiUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'a' <= c && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

// recordAccountsBesideSpans masks a run of letters, digits and backslashes
// touching a redaction if any part between backslashes ends in an account
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone",
// internal/accountid). Taking the whole run covers even malformed escapes
// and leaves no new word beside the marker, so one linear sweep is enough.
func recordAccountsBesideSpans(text string, ends []int, record func(start, end int)) {
	covered := make([]bool, len(text))
	for i, reach := 0, 0; i < len(text); i++ {
		reach = max(reach, ends[i])
		covered[i] = i < reach
	}
	inRun := func(i int) bool { return !covered[i] && (isWordByte(text[i]) || text[i] == '\\') }
	for i := 0; i < len(text); {
		if !inRun(i) {
			i++
			continue
		}
		start := i
		for i < len(text) && inRun(i) {
			i++
		}
		touches := start > 0 && covered[start-1] || i < len(text) && covered[i]
		if !touches {
			continue
		}
		for part := range strings.SplitSeq(text[start:i], "\\") {
			if accountid.FirstSuffix(part, 0) >= 0 {
				record(start, i)
				break
			}
		}
	}
}

// wordEdges marks, for each offset 0 to len(text), whether a word starts or
// ends there: the ends of text, a letter or digit beside any other byte, and
// the end of each parsed Go escape (internal/accountid;
// docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func wordEdges(text string) []bool {
	edge := make([]bool, len(text)+1)
	for i := range edge {
		edge[i] = i == 0 || i == len(text) || !isWordByte(text[i-1]) || !isWordByte(text[i])
	}
	for _, loc := range escapedToken.FindAllStringIndex(text, -1) {
		if end := parsedEscapeEnd(text[loc[0]:loc[1]]); end > 0 {
			edge[loc[0]+end] = true
		}
	}
	return edge
}

// parsedEscapeEnd returns the length of the Go escape strconv parses at the
// start of token, a backslash and the run of letters and digits after it, or
// -1 when it cannot be parsed.
func parsedEscapeEnd(token string) int {
	if _, _, tail, err := strconv.UnquoteChar(token, 0); err == nil {
		return len(token) - len(tail)
	}
	return -1
}

// isWordByte reports whether c is an ASCII letter or digit, the bytes that
// make one token (internal/accountid).
func isWordByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// accountPasses records the whole-token, escape-tail and in-word account
// spans of seen, blanking it in place as it goes: each pass reads seen with
// the earlier passes' spans blanked, so no in-word match starts inside an
// escape tail already masked. A parsed escape's own bytes are not part of an
// in-word account: a match starting inside one is masked from the escape's
// end, unless the bytes cut off hold a digit, which then stay masked, failing
// closed (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone";
// internal/accountid). Whole tokens are disjoint, and so are escapes, so the
// blanking is linear.
func accountPasses(seen []byte, record func(start, end int)) {
	blank := func(start, end int) {
		record(start, end)
		for i := start; i < end; i++ {
			seen[i] = spanFiller
		}
	}
	for _, loc := range accountid.Index(string(seen)) {
		blank(loc[0], loc[1])
	}
	// escapeEnd[i], when above i, is the end of the parsed escape holding byte i.
	var escapeEnd []int
	for _, loc := range escapedToken.FindAllIndex(seen, -1) {
		token := string(seen[loc[0]:loc[1]])
		if end := parsedEscapeEnd(token); end > 0 {
			if escapeEnd == nil {
				escapeEnd = make([]int, len(seen))
			}
			for i := loc[0]; i < loc[0]+end; i++ {
				escapeEnd[i] = loc[0] + end
			}
		}
		if cut := escapedAccountTail(token); cut >= 0 {
			blank(loc[0]+cut, loc[1])
		}
	}
	for _, loc := range inWordAccount.FindAllIndex(seen, -1) {
		if !accountid.Is(string(seen[loc[0]:loc[1]])) {
			continue
		}
		start := loc[0]
		if start < len(escapeEnd) && escapeEnd[start] > start && escapeEnd[start] < loc[1] &&
			!bytes.ContainsAny(seen[start:escapeEnd[start]], "0123456789") {
			start = escapeEnd[start]
		}
		record(start, loc[1])
	}
}

// escapedAccountTail returns the offset in token, a backslash and the run of
// letters and digits after it, where its account-shaped tail starts, or -1
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone",
// internal/accountid). A parsed Go escape ends before the tail. An escape
// strconv cannot parse (a JSON surrogate or C-style escape) fails closed. For
// any account-shaped tail, the whole run after the backslash is masked, so no
// shorter account is left beside the redaction. The tail is found in one
// pass, so a long malformed token cannot spend the service deadline.
func escapedAccountTail(token string) int {
	if end := parsedEscapeEnd(token); end > 0 {
		if accountid.Is(token[end:]) {
			return end
		}
		return -1
	}
	if accountid.FirstSuffix(token, 2) < 0 {
		return -1
	}
	return 1
}

// redactSpans replaces each merged span with one redaction, so no digit of
// an overlapping account is left (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone"; internal/accountid). ends must come from
// accountSpans on this same, unchanged text: an index from any other text
// masks the wrong bytes.
func redactSpans(text string, ends []int) string {
	if ends == nil {
		return text
	}
	var masked strings.Builder
	end := 0
	for start, stop := range ends {
		if stop == 0 {
			continue
		}
		if start >= end {
			masked.WriteString(text[end:start])
			masked.WriteString(report.Redacted)
		}
		end = max(end, stop)
	}
	masked.WriteString(text[end:])
	return masked.String()
}

// phoneCopy masks account numbers in the title, body, public body and account
// sent to ntfy and Pushover, including whole tokens after Go escapes
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
// A key carrying a detected number is replaced whole, even in the text, since
// part of a key names nothing. The caller keeps the original key for deliveries,
// repeats, receipts and acknowledgement on the server.
func phoneCopy(a report.Alert, configured ...string) report.Alert {
	// AccountID can also name a host or an instance, even one with digits.
	// Only add it to the known numbers if internal/accountid recognises it.
	// The shape is read upper-cased, so an account written in lower case is
	// still masked (fail closed).
	accounts := configured
	if accountid.Is(asciiUpper(a.AccountID)) {
		accounts = append([]string{a.AccountID}, configured...)
	}
	mask := func(text string, extra ...string) string {
		return redactSpans(text, accountSpans(text, accounts, extra...))
	}
	field := func(text string) string { return mask(text) }
	if a.Key != "" && mask(a.Key) != a.Key {
		key := a.Key
		// Merge key occurrences with account matches in the original
		// text so a key cannot cut an account short
		// (docs/manual/alerts-and-dashboard.md, "Account numbers on the
		// phone").
		field = func(text string) string { return mask(text, key) }
		a.Key = report.Redacted
	}
	a.Title = field(a.Title)
	a.Body = field(a.Body)
	a.PublicBody = field(a.PublicBody)
	a.AccountID = field(a.AccountID)
	return a
}

// ntfySender posts to an ntfy server (https://docs.ntfy.sh/publish/). The
// topic is the credential: it never appears in an error or in output.
type ntfySender struct {
	server, topic string
	account       string
	client        *http.Client
	public        bool
	// down tracks this channel's requests across the firing.
	down *channelDown
}

func (ntfySender) name() string { return "ntfy" }

// takesSummary is true only for the owner's own server: the summary's
// balances never go to a public relay.
func (n ntfySender) takesSummary() bool { return !n.public }

// ntfyMessageLimit is the most bytes one ntfy message may carry, the
// server's default message-size-limit (https://docs.ntfy.sh/config/): a
// longer one is refused or turned into an attachment the phone does not
// show.
const ntfyMessageLimit = 4096

// send posts the alert's text; through a public relay it posts the alert's
// public text when it has one, which carries no balance (owner decision
// 2026-10-17). A text longer than ntfy's message limit is posted as numbered
// parts, each whole UTF-8 and within the limit, the title ending "(i/n)",
// rather than failing the channel and never reaching the owner (ADR 0019,
// "Alerting"). A part that fails fails the send, and the whole alert is
// posted again at the next firing. The client's timeout (-send-timeout, the
// longest one send to one channel may take) is one deadline for every part
// together, so a message that cannot be posted within it fails this channel
// alone and the other channels are reached without waiting (ADR 0019,
// "Alerting": one channel's fault must not silence another). Each part
// counts as one answer for channelDown; a part with no answer fails the send
// at once.
func (n ntfySender) send(a report.Alert, _ int) error {
	a = phoneCopy(a, n.account)
	body := a.Body
	if n.public && a.PublicBody != "" {
		body = a.PublicBody
	}
	ctx := context.Background()
	if n.client.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, n.client.Timeout)
		defer cancel()
	}
	// The channel is checked once per alert, never between its parts: a
	// message that has started is finished within its own deadline, so a
	// part already posted is never posted again for a slow-answer stop
	// (alerts-and-dashboard.md, "Where alerts go").
	if err := n.down.check(); err != nil {
		return err
	}
	parts := splitMessage(report.WithPhoneAcknowledgement(body), ntfyMessageLimit)
	for i, part := range parts {
		title := a.Title
		if len(parts) > 1 {
			title = fmt.Sprintf("%s (%d/%d)", a.Title, i+1, len(parts))
		}
		if err := n.post(ctx, title, part, a.Severity); err != nil {
			return err
		}
	}
	return nil
}

// splitMessage cuts text into parts of at most limit bytes, each ending at a
// line's end where one falls in its second half, and never inside a UTF-8
// character; joined, the parts are text.
func splitMessage(text string, limit int) []string {
	var parts []string
	for len(text) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		if nl := strings.LastIndexByte(text[:cut], '\n'); nl >= limit/2 {
			cut = nl + 1
		}
		parts = append(parts, text[:cut])
		text = text[cut:]
	}
	return append(parts, text)
}

// post sends one message to the topic, within the send's deadline ctx.
func (n ntfySender) post(ctx context.Context, title, body string, severity report.Severity) (err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.server+"/"+url.PathEscape(n.topic), bytes.NewBufferString(body))
	if err != nil {
		return errors.New("build request")
	}
	req.Header.Set("Title", title)
	req.Header.Set("Priority", "3")
	if severity == report.Urgent {
		req.Header.Set("Priority", "5")
	}
	start := time.Now()
	defer func() { n.down.note(err, time.Since(start), n.client.Timeout) }()
	resp, err := n.client.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return noAnswer(fmt.Errorf("post failed: %w", urlErr.Err))
		}
		return noAnswer(errors.New("post failed"))
	}
	defer func() { _ = resp.Body.Close() }()
	// A body that times out or fails on the way is no answer, as for
	// Pushover: the send counts as failed, the alert stays due and the
	// channel is down for the rest of the firing (channelDown). ntfy may
	// already have published it, so the next firing can page it twice: a
	// duplicate page rather than a lost alert (ADR 0019, "Alerting").
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return noAnswer(errors.New("the answer could not be read in full"))
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("server answered %s", resp.Status)
	}
	return nil
}

// Pushover's documented limits (https://pushover.net/api): a message of at
// most 1024 characters, a title of at most 250, and for an emergency a retry
// of at least 30 seconds and an expire of at most 10800.
const (
	pushoverMessageLimit = 1024
	pushoverTitleLimit   = 250
	pushoverRetry        = 60 * time.Second
	pushoverExpire       = 30 * time.Minute
	// pushoverAnswerLimit is the most of an answer that is read: a longer one
	// is not Pushover's.
	pushoverAnswerLimit = 1 << 16
	// pushoverKeyLimit and pushoverAccountLimit are the most characters of
	// the alert key and of the account the page carries, so that what to do
	// and the full-text line always keep room; one longer is cut with an
	// ellipsis.
	pushoverKeyLimit     = 512
	pushoverAccountLimit = 128
	// pushoverTitleRoom is the least room kept for the title: the title is
	// cut first, down to this many characters, and only then the key and
	// account.
	pushoverTitleRoom = 120
)

// journalKinds are the kinds whose page names the dashboard for the full
// text (docs/manual/alerts-and-dashboard.md, "Pushover details"). An alert
// the reporter raises from the host is not among them. Nor is one about an
// order not acknowledged, acknowledged or retired, or a venue report or
// clearance not read or refused: the dashboard lists the unacknowledged
// orders and the unread reports too (report.JournalAlertsForDashboard), but
// those pages name only the reporter's other channels, which carry the text
// of the page itself.
var journalKinds = map[report.Kind]bool{
	report.KindRefusal: true, report.KindDegraded: true, report.KindHalted: true,
	report.KindWithheld: true, report.KindRebalanceWithheld: true, report.KindPickWithheld: true,
	report.KindMissingData: true, report.KindReconciliation: true, report.KindMarginAlarm: true,
	report.KindSaleSent: true, report.KindSaleFilled: true, report.KindSaleFailed: true,
	report.KindSaleByHand: true, report.KindSellIncomplete: true, report.KindSellEnded: true,
	report.KindSellHeldBack: true, report.KindSnapshotUnreadable: true, report.KindCloseReadingFailed: true,
	report.KindSnapshotRecordUnread: true, report.KindHistoryBlocked: true,
}

// pushoverFullTextLine says where the alert's full text is: the reporter's
// other channels, and the dashboard only for an alert it lists: a history
// alert, superseded before its first delivery, it lists no more
// (report.Alert.History).
func pushoverFullTextLine(a report.Alert) string {
	if journalKinds[a.Kind] && !a.History {
		return "Full text: the reporter's other channels and the dashboard"
	}
	return "Full text: the reporter's other channels"
}

// pushoverSender sends an alert through the Pushover messages API
// (https://pushover.net/api). A page (an urgent alert that needs
// action, report.Alert.Attention) is an emergency, priority 2: the phone repeats it every pushoverRetry until it is
// acknowledged on the phone or pushoverExpire passes. Every other alert is
// priority 1. It carries the short page (pushoverMessage: the title, what to
// do now, where the full text is, the alert key and account) and nothing
// more: no account number and no secret. An alert is one message within
// Pushover's limits, never several, so a long page never opens a second
// emergency. A retried delivery follows
// the reporter's rules (ADR 0019, ADR 0026): a message Pushover did not
// accept is sent again on the next firing, and a repeat of an unacknowledged
// alert is a new emergency only when the repeat interval says so, until the
// journal records the acknowledgement. The answer is read back, within a size
// limit and in full: only a 2xx whose whole body is one JSON object with
// "status":1 is a delivery. An emergency's receipt is handed to the reporter
// (receipter) so the page can be cancelled when its incident resolves. The
// token and user key are credentials and never appear in an error or in
// output: an error is a fixed message with the HTTP status code or the kind
// of transport fault.
type pushoverSender struct {
	url, token, user string
	account          string
	client           *http.Client
	// warn receives the reporter's fixed warnings; nil discards them.
	warn io.Writer
	// down tracks this channel's requests across the firing.
	down *channelDown

	mu      sync.Mutex
	receipt string
}

func (*pushoverSender) name() string { return "pushover" }

// cutRunes shortens text to at most limit characters, ending in an ellipsis
// when it was cut, and never inside a UTF-8 character. The limit must be
// positive: a limit below 1 gives the empty string.
func cutRunes(text string, limit int) string {
	if limit < 1 {
		return ""
	}
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit-1]) + "\u2026"
}

// pushoverMessage is Pushover's short page for an alert
// (docs/manual/alerts-and-dashboard.md, "Pushover details"), in order: the
// title (the account and its state), what to do now (report.WhatToDo, the
// alert's manual row's instruction, and on a page sent without the
// unit-failure record, pushoverUnrecorded's warning), where the full text is
// (pushoverFullTextLine), and the alert key with its account. The body is
// not sent: cut at Pushover's 1024 characters, a long page lost the
// sentences that say what to do, and the reporter's other channels carry it. What to do
// and the full-text line are never cut; the title gives way first, down to
// pushoverTitleRoom characters, then the key and account.
func pushoverMessage(a report.Alert) string {
	return pushoverPage(a, report.WhatToDoAbout(a)+pushoverUnrecorded(a))
}

// pushoverPage formats the short page with the supplied instruction
// (docs/manual/alerts-and-dashboard.md, "Pushover details").
// For phone delivery, callers must supply the masked alert and the masked
// instruction selected from the original alert.
func pushoverPage(a report.Alert, do string) string {
	const sep = "\n\n"
	middle := sep + do + sep + pushoverFullTextLine(a) + sep
	key := "Alert: " + cutRunes(a.Key, pushoverKeyLimit)
	if a.AccountID != "" {
		key += " (" + cutRunes(a.AccountID, pushoverAccountLimit) + ")"
	}
	room := pushoverMessageLimit - utf8.RuneCountInString(middle)
	key = cutRunes(key, room-min(pushoverTitleRoom, utf8.RuneCountInString(a.Title)))
	return cutRunes(a.Title, room-utf8.RuneCountInString(key)) + middle + key
}

func (p *pushoverSender) send(a report.Alert, repeat int) error {
	// What to do and the priority come from the alert as raised; only the
	// text the phone shows is masked (docs/manual/alerts-and-dashboard.md,
	// "Account numbers on the phone").
	do := phoneCopy(report.Alert{Title: report.WhatToDoAbout(a), AccountID: a.AccountID}, p.account).Title + pushoverUnrecorded(a)
	emergency := a.Severity == report.Urgent && a.Attention() != report.ForInformation
	a = phoneCopy(a, p.account)
	form := url.Values{
		"token":    {p.token},
		"user":     {p.user},
		"title":    {cutRunes(a.Title, pushoverTitleLimit)},
		"message":  {pushoverPage(a, do)},
		"priority": {"1"},
	}
	// An emergency rings until it is acknowledged in the app, so an alert for
	// information is one high-priority message (alerts-and-dashboard.md,
	// "Action needed or for information").
	if emergency {
		form.Set("priority", "2")
		form.Set("retry", fmt.Sprint(int(pushoverRetry.Seconds())))
		form.Set("expire", fmt.Sprint(int(pushoverExpire.Seconds())))
	}
	receipt, err := p.call(p.url, form)
	if err != nil {
		return err
	}
	switch {
	case !emergency:
		receipt = ""
	case receipt == "":
		// The phone rings, so this is a delivery, but there is no receipt to
		// cancel it with: the state records that, and the owner is told.
		receipt = noReceipt
		if p.warn != nil {
			_, _ = fmt.Fprintln(p.warn, "reporter: pushover accepted an emergency without a usable receipt; it cannot be cancelled and runs until it is acknowledged or expires")
		}
	}
	p.mu.Lock()
	p.receipt = receipt
	p.mu.Unlock()
	return nil
}

// expiry is how long an emergency lasts: after it Pushover has stopped it.
func (*pushoverSender) expiry() time.Duration { return pushoverExpire }

// takeReceipt returns the receipt of the emergency the last send opened, and
// forgets it; empty when that send was not an emergency.
func (p *pushoverSender) takeReceipt() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.receipt
	p.receipt = ""
	return r
}

// cancel cancels the emergency with the receipt, so the phone stops
// repeating it (https://pushover.net/api#receipt). A receipt Pushover no
// longer knows (HTTP 400 whose answer says the receipt was not found: expired
// or already over) has nothing left to cancel and is not a failure. Any other
// 400, such as an invalid application token, is a failure: the receipt is
// kept and the cancel retried until the emergency expires.
func (p *pushoverSender) cancel(receipt string) error {
	endpoint, err := url.Parse(p.url)
	if err != nil {
		return errors.New("build request")
	}
	endpoint.Path = "/1/receipts/" + receipt + "/cancel.json"
	endpoint.RawQuery = ""
	_, err = p.post(endpoint.String(), url.Values{"token": {p.token}}, true)
	return err
}

// receiptUnknown reports whether a 400 answer says Pushover does not know the
// receipt (its "errors" name "receipt not found"), and does not say the
// application token is invalid. The answer's text is never repeated.
func receiptUnknown(body []byte) bool {
	var answer struct {
		Token  string   `json:"token"`
		Errors []string `json:"errors"`
	}
	if json.Unmarshal(body, &answer) != nil || answer.Token == "invalid" {
		return false
	}
	for _, e := range answer.Errors {
		if strings.Contains(strings.ToLower(e), "receipt not found") {
			return true
		}
	}
	return false
}

// httpStatus is a server's answer other than 2xx, by code alone: the status
// text is the server's and is never repeated.
type httpStatus int

func (s httpStatus) Error() string { return fmt.Sprintf("server answered HTTP %d", int(s)) }

// call posts form to endpoint and reads the answer back, returning the
// receipt it carries (empty unless the message was an emergency).
func (p *pushoverSender) call(endpoint string, form url.Values) (string, error) {
	body, err := p.post(endpoint, form, false)
	if err != nil {
		return "", err
	}
	var ack struct {
		Receipt string `json:"receipt"`
	}
	_ = json.Unmarshal(body, &ack)
	if !receiptShape.MatchString(ack.Receipt) {
		return "", nil
	}
	return ack.Receipt, nil
}

// jsonSpace is the four bytes JSON allows between its tokens.
const jsonSpace = " \t\n\r"

// checkAck requires the answer to be one JSON object, and nothing after it
// but white space, with "status":1.
func checkAck(answer []byte) error {
	var ack struct {
		Status int `json:"status"`
	}
	dec := json.NewDecoder(bytes.NewReader(answer))
	if err := dec.Decode(&ack); err != nil || len(bytes.Trim(answer[dec.InputOffset():], jsonSpace)) != 0 || ack.Status != 1 {
		return errors.New("the answer did not acknowledge the message")
	}
	return nil
}

// post posts form to endpoint and returns the whole answer to a 2xx
// status, within the size limit. A redirect is never followed. The status and acknowledgement are
// checked before the answer is counted, so a failed send or cancel counts
// toward the channel's stop (channelDown; alerts-and-dashboard.md, "Where
// alerts go"). Only a cancel succeeds when the receipt is already gone.
func (p *pushoverSender) post(endpoint string, form url.Values, cancel bool) (answer []byte, err error) {
	if err := p.down.check(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errors.New("build request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// A redirect is never followed: it could carry the form, and the token in
	// it, to another address. The 3xx answer is then a failure.
	client := *p.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	start := time.Now()
	defer func() { p.down.note(err, time.Since(start), client.Timeout) }()
	resp, err := client.Do(req)
	if err != nil {
		return nil, noAnswer(transportFault(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusBadRequest {
		return nil, httpStatus(resp.StatusCode)
	}
	answer, err = io.ReadAll(io.LimitReader(resp.Body, pushoverAnswerLimit+1))
	if err != nil {
		return nil, noAnswer(errors.New("the answer could not be read in full"))
	}
	if len(answer) > pushoverAnswerLimit {
		return nil, errors.New("the answer was longer than any Pushover answer")
	}
	if resp.StatusCode == http.StatusBadRequest {
		if cancel && receiptUnknown(answer) {
			return nil, nil
		}
		return nil, httpStatus(resp.StatusCode)
	}
	return answer, checkAck(answer)
}

// receiptShape is what a Pushover receipt looks like: letters and digits.
var receiptShape = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

// transportFault is a fixed message for a request that got no answer: the
// kind of fault, never the error's own text, which names the request's URL
// and may carry what it was posted.
func transportFault(err error) error {
	kind := "other"
	var netErr net.Error
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		kind = "timeout"
	case errors.As(err, &dnsErr):
		kind = "dns"
	case errors.Is(err, syscall.ECONNREFUSED):
		kind = "connection refused"
	case errors.As(err, &certErr):
		kind = "tls"
	}
	return fmt.Errorf("transport error (%s)", kind)
}
