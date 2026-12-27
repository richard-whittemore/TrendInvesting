package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ntfyRecorder is a fake ntfy server that keeps every title and body it is
// posted.
type ntfyRecorder struct {
	mu     sync.Mutex
	titles []string
	bodies []string
}

func (n *ntfyRecorder) handler(_ http.ResponseWriter, r *http.Request) {
	var b bytes.Buffer
	_, _ = b.ReadFrom(r.Body)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.titles = append(n.titles, r.Header.Get("Title"))
	n.bodies = append(n.bodies, b.String())
}

func (n *ntfyRecorder) posted() (titles, bodies []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.titles...), append([]string(nil), n.bodies...)
}

// incidentSummaries are the summaries and details the incidents server took.
func incidentSummaries(pd *incidentsServer) (summaries, details []string) {
	for _, m := range pd.received() {
		payload, _ := m["payload"].(map[string]any)
		summary, _ := payload["summary"].(string)
		custom, _ := payload["custom_details"].(map[string]any)
		detail, _ := custom["detail"].(string)
		summaries, details = append(summaries, summary), append(details, detail)
	}
	return summaries, details
}

func anyContains(list []string, want string) bool {
	for _, s := range list {
		if strings.Contains(s, want) {
			return true
		}
	}
	return false
}

// TestOneChannelsBadSecretNeverSilencesTheOther: each delivery channel is
// validated on its own (ADR 0019, "Alerting": an alert is a safety
// requirement), so an empty or malformed secret sets that one channel aside:
// the run fails naming it, the other channel still delivers every alert, an
// urgent alert on that channel names the one set aside, and the daily summary
// says which channel is not delivering.
func TestOneChannelsBadSecretNeverSilencesTheOther(t *testing.T) {
	now := func() time.Time { return t0.Add(time.Hour) }
	t.Run("empty ntfy topic, the incidents channel delivers", func(t *testing.T) {
		pd := &incidentsServer{status: http.StatusAccepted, body: `{"status":"success"}`}
		server := httptest.NewServer(http.HandlerFunc(pd.handler))
		defer server.Close()
		dir := t.TempDir()
		args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents", "-summary"}
		environment := env(map[string]string{"TI_NTFY_TOPIC": "", "TEST_INCIDENTS_KEY": "k", "TEST_INCIDENTS_URL": server.URL})
		var out bytes.Buffer
		err := run(args, environment, now, &out, server.Client())
		if err == nil || !strings.Contains(err.Error(), "ntfy") || !strings.Contains(err.Error(), "TI_NTFY_TOPIC") {
			t.Fatalf("err = %v, want one naming the ntfy channel and its secret", err)
		}
		summaries, _ := incidentSummaries(pd)
		if !anyContains(summaries, "engine halted") || !anyContains(summaries, "order refused") {
			t.Errorf("the incidents channel did not take the journal's alerts: %v", summaries)
		}
		if !anyContains(summaries, "the reporter cannot deliver to ntfy") {
			t.Errorf("no alert names the channel set aside: %v", summaries)
		}
		// With the one channel that takes the summary set aside, the summary
		// goes nowhere, and the incidents channel never takes it.
		if anyContains(summaries, "daily summary 2024") {
			t.Errorf("the daily summary opened an incident: %v", summaries)
		}
		if !strings.Contains(out.String(), "the daily summary is not sent") {
			t.Errorf("the reporter did not say the summary is not sent:\n%s", out.String())
		}
	})
	for name, environment := range map[string]map[string]string{
		"empty key":          {"TEST_INCIDENTS_KEY": ""},
		"malformed endpoint": {"TEST_INCIDENTS_KEY": "incidents-secret-9", "TEST_INCIDENTS_URL": "::not a url"},
	} {
		t.Run(name+", ntfy delivers", func(t *testing.T) {
			n := &ntfyRecorder{}
			server := httptest.NewServer(http.HandlerFunc(n.handler))
			defer server.Close()
			environment["TI_NTFY_TOPIC"], environment["TI_NTFY_SERVER"] = "t", server.URL
			dir := t.TempDir()
			args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "incidents,ntfy"}
			err := run(args, env(environment), now, &bytes.Buffer{}, server.Client())
			if err == nil || !strings.Contains(err.Error(), "incidents") || strings.Contains(err.Error(), "incidents-secret-9") {
				t.Fatalf("err = %v, want one naming the incidents channel and never its key", err)
			}
			titles, _ := n.posted()
			if !anyContains(titles, "engine halted") || !anyContains(titles, "the reporter cannot deliver to incidents") {
				t.Errorf("ntfy took %v", titles)
			}
		})
	}
	t.Run("malformed ntfy server, the incidents channel delivers", func(t *testing.T) {
		pd := &incidentsServer{status: http.StatusAccepted, body: `{"status":"success"}`}
		server := httptest.NewServer(http.HandlerFunc(pd.handler))
		defer server.Close()
		dir := t.TempDir()
		args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents"}
		environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "not a url", "TEST_INCIDENTS_KEY": "k", "TEST_INCIDENTS_URL": server.URL})
		if err := run(args, environment, now, &bytes.Buffer{}, server.Client()); err == nil || !strings.Contains(err.Error(), "TI_NTFY_SERVER") {
			t.Fatalf("err = %v", err)
		}
		if summaries, _ := incidentSummaries(pd); !anyContains(summaries, "engine halted") || !anyContains(summaries, "the reporter cannot deliver to ntfy") {
			t.Errorf("the incidents channel took %v", summaries)
		}
	})
	t.Run("unknown channel beside a good one", func(t *testing.T) {
		n := &ntfyRecorder{}
		server := httptest.NewServer(http.HandlerFunc(n.handler))
		defer server.Close()
		dir := t.TempDir()
		args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "pigeon,ntfy"}
		environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL})
		if err := run(args, environment, now, &bytes.Buffer{}, server.Client()); err == nil || !strings.Contains(err.Error(), "unknown channel") {
			t.Fatalf("err = %v", err)
		}
		if titles, _ := n.posted(); !anyContains(titles, "engine halted") || !anyContains(titles, "the reporter cannot deliver to pigeon") {
			t.Errorf("ntfy took %v", titles)
		}
	})
}

// TestTheChannelSetAsideIsAlertedOnceAndTheRestDeliveredOnce: the alert
// naming a channel set aside is keyed by the channel and its problem, so a
// later run with the same problem sends it no more, and the alerts the
// working channel took are not sent again either.
func TestTheChannelSetAsideIsAlertedOnceAndTheRestDeliveredOnce(t *testing.T) {
	n := &ntfyRecorder{}
	server := httptest.NewServer(http.HandlerFunc(n.handler))
	defer server.Close()
	dir := t.TempDir()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents"}
	environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL})
	now := func() time.Time { return t0.Add(time.Hour) }
	if err := run(args, environment, now, &bytes.Buffer{}, server.Client()); err == nil {
		t.Fatal("a channel set aside must fail the run")
	}
	first, _ := n.posted()
	if err := run(args, environment, now, &bytes.Buffer{}, server.Client()); err == nil {
		t.Fatal("a channel still set aside must fail the run again")
	}
	if again, _ := n.posted(); len(again) != len(first) {
		t.Errorf("the second run sent %v again", again[len(first):])
	}
	// The secret is fixed: the channel that was set aside takes everything it
	// missed, and the working channel takes nothing again.
	pd := &incidentsServer{status: http.StatusAccepted, body: `{"status":"success"}`}
	pdServer := httptest.NewServer(http.HandlerFunc(pd.handler))
	defer pdServer.Close()
	fixed := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TEST_INCIDENTS_KEY": "k", "TEST_INCIDENTS_URL": pdServer.URL})
	if err := run(args, fixed, now, &bytes.Buffer{}, server.Client()); err != nil {
		t.Fatalf("the repaired run failed: %v", err)
	}
	summaries, _ := incidentSummaries(pd)
	if !anyContains(summaries, "engine halted") || !anyContains(summaries, "refused") {
		t.Errorf("the repaired channel took %v, want the alerts it missed", summaries)
	}
	if after, _ := n.posted(); len(after) != len(first) {
		t.Errorf("the working channel took %v again", after[len(first):])
	}
}

// TestAnUnreadableStateFileStillNamesTheChannelsSetAside: the run's error
// carries every fault found before the state was read, not only the state's
// (ADR 0019, "Alerting").
func TestAnUnreadableStateFileStillNamesTheChannelsSetAside(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "s.json")
	if err := os.WriteFile(state, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-journal", writeJournal(t, dir), "-state", state, "-channel", "ntfy,incidents"}
	err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t"}), time.Now, &bytes.Buffer{}, http.DefaultClient)
	if err == nil || !strings.Contains(err.Error(), "TEST_INCIDENTS_KEY") || !strings.Contains(err.Error(), "state") {
		t.Fatalf("err = %v, want the state fault and the channel set aside", err)
	}
}

// TestNoChannelThatCanDeliverStopsTheRunAndRecordsNothing: when every
// delivery channel named is set aside, nothing can reach a person, so the run
// fails naming each, and records nothing as delivered.
func TestNoChannelThatCanDeliverStopsTheRunAndRecordsNothing(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "s.json")
	args := []string{"-journal", writeJournal(t, dir), "-state", state, "-channel", "ntfy,incidents"}
	err := run(args, env(nil), time.Now, &bytes.Buffer{}, http.DefaultClient)
	if err == nil || !strings.Contains(err.Error(), "TI_NTFY_TOPIC") || !strings.Contains(err.Error(), "TEST_INCIDENTS_KEY") || !strings.Contains(err.Error(), "no delivery channel") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(state); statErr == nil {
		t.Fatal("nothing was delivered, so nothing may be recorded as delivered")
	}
}

// TestAMalformedSecretsLineSetsAsideOnlyWhatItLeavesUnset: a line of the
// secrets file that is not KEY=VALUE is reported by its number, never its
// text, which may be a secret; the file's other lines are still read, so a
// channel whose secrets are intact still delivers.
func TestAMalformedSecretsLineSetsAsideOnlyWhatItLeavesUnset(t *testing.T) {
	n := &ntfyRecorder{}
	server := httptest.NewServer(http.HandlerFunc(n.handler))
	defer server.Close()
	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets")
	if err := os.WriteFile(secrets, []byte("TI_NTFY_TOPIC=t\nTI_NTFY_SERVER="+server.URL+"\ns3cr3t-without-equals\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents", "-secrets-file", secrets}
	err := run(args, env(nil), func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, server.Client())
	if err == nil || !strings.Contains(err.Error(), "line 3") || strings.Contains(err.Error(), "s3cr3t") || !strings.Contains(err.Error(), "TEST_INCIDENTS_KEY") {
		t.Fatalf("err = %v", err)
	}
	titles, bodies := n.posted()
	if !anyContains(titles, "engine halted") {
		t.Errorf("ntfy took %v", titles)
	}
	if anyContains(bodies, "s3cr3t") || anyContains(titles, "s3cr3t") {
		t.Error("an alert carries the malformed line's text")
	}
}

// TestAnUnknownChannelNameThatIsNotUTF8KeepsTheStateReadable: the state
// file is JSON, which cannot hold a name that is not UTF-8, so the fault
// and its alert keys must carry the name in a form that reads back the same;
// otherwise a later firing refuses the file the reporter wrote and silences
// the working channel too (ADR 0019, "Alerting"). The first firing delivers
// the journal's alerts and the fault, named quoted, to the working channel;
// the next two deliver nothing again; the saved state loads, with the fault
// recorded under one key that carries the quoted name.
func TestAnUnknownChannelNameThatIsNotUTF8KeepsTheStateReadable(t *testing.T) {
	n := &ntfyRecorder{}
	server := httptest.NewServer(http.HandlerFunc(n.handler))
	defer server.Close()
	dir := t.TempDir()
	statePath := filepath.Join(dir, "s.json")
	args := []string{"-journal", writeJournal(t, dir), "-state", statePath, "-channel", "ntfy,pig\xff\xfeeon"}
	environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL})
	now := func() time.Time { return t0.Add(time.Hour) }
	quoted := strconv.Quote("pig\xff\xfeeon")
	fault := "the reporter cannot deliver to " + quoted
	var afterFirst []string
	for firing := 1; firing <= 3; firing++ {
		err := run(args, environment, now, &bytes.Buffer{}, server.Client())
		if err == nil || !strings.Contains(err.Error(), "unknown channel") {
			t.Fatalf("firing %d: err = %v, want the unknown channel named", firing, err)
		}
		if strings.Contains(err.Error(), "state file is unreadable") {
			t.Fatalf("firing %d refused the state file the reporter wrote: %v", firing, err)
		}
		titles, _ := n.posted()
		if firing == 1 {
			// The working channel takes the journal's alerts and the fault,
			// named in its quoted form.
			if !anyContains(titles, "engine halted") || !anyContains(titles, fault) {
				t.Fatalf("firing 1: ntfy took %q, want the journal's alerts and %q", titles, fault)
			}
			afterFirst = titles
			continue
		}
		// Each page is delivered once: a later firing repeats none of them.
		if !slices.Equal(titles, afterFirst) {
			t.Fatalf("firing %d: ntfy took %q, want only the first firing's %q", firing, titles, afterFirst)
		}
	}
	seen, sent, _, baselines, err := loadState(statePath)
	if err != nil {
		t.Fatalf("the saved state does not load: %v", err)
	}
	// The fault's key carries the quoted name, and the delivery to ntfy is
	// recorded under that same key.
	var faultKeys []string
	for k := range seen {
		if strings.HasPrefix(k, "ntfy|channel-refused:") && strings.Contains(k, quoted) {
			faultKeys = append(faultKeys, k)
		}
	}
	if len(faultKeys) != 1 {
		t.Fatalf("the saved state holds %d ntfy keys for the fault carrying %s, want exactly one: seen = %v", len(faultKeys), quoted, seen)
	}
	faultKey := faultKeys[0]
	if _, ok := sent[faultKey]; !ok {
		t.Errorf("the fault's delivery to ntfy is not recorded under %q: sent = %v", faultKey, sent)
	}
	if _, ok := baselines["ntfy"]; !ok {
		t.Errorf("the working channel has no baseline: %v", baselines)
	}
}

// A channel named twice in -channel gets one sender, so one set of set-aside
// counters and one post per alert; each later entry is a fault naming it
// (alerts and dashboard, "Where alerts go"; ADR 0019, "Alerting").
func TestAChannelNamedTwiceIsUsedOnceAndReportedAsAFault(t *testing.T) {
	settings := env(map[string]string{
		"TI_NTFY_TOPIC": "t", "TI_PUSHOVER_APP_TOKEN": "a", "TI_PUSHOVER_USER_KEY": "u",
		"TI_GITHUB_ISSUES_TOKEN": issuesToken, "TI_GITHUB_ISSUES_REPO": "owner/repo",
	})
	for channels, want := range map[string]struct {
		senders  []string
		repeated string
	}{
		"pushover,pushover":           {[]string{"pushover"}, "pushover"},
		"ntfy,github-issues, ntfy":    {[]string{"ntfy", "github-issues"}, "ntfy"},
		"github-issues,github-issues": {[]string{"github-issues"}, "github-issues"},
		"stdout,ntfy,stdout":          {[]string{"stdout", "ntfy"}, "stdout"},
	} {
		t.Run(channels, func(t *testing.T) {
			senders, faults, err := buildSenders(channels, settings, http.DefaultClient, &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, s := range senders {
				names = append(names, s.name())
			}
			if !slices.Equal(names, want.senders) {
				t.Errorf("senders = %v, want %v", names, want.senders)
			}
			said := `reporter: channel "` + want.repeated + `" named more than once in -channel; only its first entry is used`
			if len(faults) != 1 || faults[0].channel != want.repeated || !faults[0].repeated || faults[0].err.Error() != said {
				t.Fatalf("faults = %v", faults)
			}
			// The first entry works, so no channel is set aside.
			if aside := unavailable(faults); len(aside) != 0 {
				t.Errorf("a repeated name sets aside %v", aside)
			}
		})
	}
	t.Run("no channel that reaches anyone", func(t *testing.T) {
		if _, _, err := buildSenders("stdout,stdout", settings, http.DefaultClient, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "more than once") || !strings.Contains(err.Error(), "no delivery channel") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("the firing posts each alert once and reports the fault", func(t *testing.T) {
		n := &ntfyRecorder{}
		server := httptest.NewServer(http.HandlerFunc(n.handler))
		defer server.Close()
		dir := t.TempDir()
		now := func() time.Time { return t0.Add(time.Hour) }
		args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,ntfy"}
		environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL})
		if err := run(args, environment, now, &bytes.Buffer{}, server.Client()); err == nil || !strings.Contains(err.Error(), "named more than once") {
			t.Fatalf("err = %v", err)
		}
		titles, _ := n.posted()
		halted, told := 0, 0
		for _, title := range titles {
			if strings.Contains(title, "engine halted") {
				halted++
			}
			if strings.Contains(title, "the reporter's -channel names ntfy more than once") {
				told++
			}
		}
		if halted != 1 || told != 1 {
			t.Errorf("ntfy took %v", titles)
		}
	})
}

// A name given twice is a fault in the configuration, not a channel that
// cannot deliver: a Gateway session notice is delivered, resolved once and
// forgotten as usual, and nothing is left waiting for a channel named later
// (alerts and dashboard, "Where alerts go"; server.md, "When another login
// takes the Gateway's session").
func TestAChannelNamedTwiceHoldsNoGatewaySessionNotice(t *testing.T) {
	pushover := map[string]string{"TI_PUSHOVER_APP_TOKEN": "a", "TI_PUSHOVER_USER_KEY": "u"}
	for name, c := range map[string]struct {
		channels string
		resolved int
	}{
		"ntfy,ntfy":           {"ntfy,ntfy", 0},
		"ntfy,incidents,ntfy": {"ntfy,incidents,ntfy", 1},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.ibc(stamp(tuesday(9, 0), ibcCompleted), stamp(tuesday(9, 59), sessionDialog))
			dir := t.TempDir()
			r := &relay{sent: map[string][]string{}}
			for _, at := range []time.Time{tuesday(10, 0), tuesday(10, 5)} {
				err := gatewayRun(t, r, dir, g.path(), "boost", at, "-channel", c.channels)
				if err == nil || !strings.Contains(err.Error(), "named more than once") {
					t.Fatalf("err = %v", err)
				}
			}
			if got := count(r.to("incidents.test"), `"event_action":"resolve"`); got != c.resolved {
				t.Errorf("resolves = %d, want %d", got, c.resolved)
			}
			if err := gatewayRunEnv(t, r, dir, g.path(), "boost", tuesday(10, 10), pushover, "-channel", "ntfy,pushover"); err != nil {
				t.Fatal(err)
			}
			if got := count(r.to("ntfy.private.test"), "session used by another login"); got != 1 {
				t.Errorf("ntfy took the notice %d times, want 1", got)
			}
			if got := count(r.to("api.pushover.net"), "another+login"); got != 0 {
				t.Errorf("the resolved notice was sent to pushover %d times", got)
			}
		})
	}
}

// The repeat's page says what is wrong and what to do: the extra entry comes
// out of -channel. It does not speak of an outage or of the secrets file, and
// its key is the same at every firing (alerts and dashboard, "Where alerts
// go").
func TestARepeatedChannelNameIsSaidAsAConfigurationFault(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	environment := env(map[string]string{
		"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.private.test",
		"TI_PUSHOVER_APP_TOKEN": "a", "TI_PUSHOVER_USER_KEY": "u",
	})
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,pushover,ntfy"}
	for i := range 2 {
		now := func() time.Time { return t0.Add(time.Duration(i+1) * time.Hour) }
		if err := run(args, environment, now, &bytes.Buffer{}, &http.Client{Transport: r}); err == nil {
			t.Fatal("the repeat did not fail the run")
		}
	}
	const title = "the reporter's -channel names ntfy more than once"
	told := r.to("ntfy.private.test")
	if count(told, title) != 1 || count(told, "Remove the extra ntfy entry from -channel") != 1 {
		t.Errorf("ntfy took %q", told)
	}
	for _, m := range told {
		if strings.Contains(m, title) && (strings.Contains(m, "cannot deliver") || strings.Contains(m, "secrets")) {
			t.Errorf("the repeat is said as an outage: %q", m)
		}
	}
	var phone []string
	for _, m := range r.to("api.pushover.net") {
		_, body, _ := strings.Cut(m, "\n")
		values, err := url.ParseQuery(body)
		if err != nil {
			t.Fatal(err)
		}
		if message := values.Get("message"); strings.Contains(message, title) {
			phone = append(phone, message)
		}
	}
	if len(phone) != 1 || !strings.Contains(phone[0], "Remove the extra entry from the unit's -channel") || strings.Contains(phone[0], "secrets") {
		t.Errorf("pushover took %q", phone)
	}
}

// An empty entry names no channel, so two of them are two unknown names and
// not a repeat (alerts and dashboard, "Where alerts go").
func TestEmptyChannelEntriesAreNotReportedAsARepeat(t *testing.T) {
	_, faults, err := buildSenders("ntfy,,", env(map[string]string{"TI_NTFY_TOPIC": "t"}), http.DefaultClient, &bytes.Buffer{})
	if err != nil || len(faults) != 2 {
		t.Fatalf("faults = %v, err = %v", faults, err)
	}
	for _, f := range faults {
		if f.channel != "" || !strings.HasPrefix(f.err.Error(), `reporter: unknown channel ""`) {
			t.Errorf("fault of %q: %v", f.channel, f.err)
		}
	}
}
