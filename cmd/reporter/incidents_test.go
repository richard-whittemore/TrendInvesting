package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The tests' own channel, "incidents": one that can close what it opened
// (resolver) and is no issue tracker, so the delivery rules for such a
// channel are tested apart from GitHub's. It is in channelKinds for every
// test, and in no build of the reporter.
func init() {
	channelKinds = append(channelKinds, channelKind{incidentsSender{}, incidentsFrom})
}

// incidentsSender posts each trigger and each resolve as JSON to url. A
// repeat opens an incident under a key of its own; any 2xx answer is a
// delivery.
type incidentsSender struct {
	url    string
	client *http.Client
}

func incidentsFrom(getenv func(string) string, client *http.Client) (sender, error) {
	if getenv("TEST_INCIDENTS_KEY") == "" {
		return nil, errors.New("reporter: the incidents channel needs TEST_INCIDENTS_KEY")
	}
	endpoint := getenv("TEST_INCIDENTS_URL")
	if !secureEndpoint(endpoint) {
		return nil, errors.New("reporter: the incidents channel's TEST_INCIDENTS_URL must be an absolute URL")
	}
	return incidentsSender{url: endpoint, client: client}, nil
}

func (incidentsSender) name() string { return "incidents" }

func (s incidentsSender) send(a report.Alert, repeat int) error {
	key, severity := a.Key, "info"
	if repeat > 0 {
		key = fmt.Sprintf("%s#repeat-%d", a.Key, repeat)
	}
	if a.Severity == report.Urgent {
		severity = "critical"
	}
	return s.post(map[string]any{
		"event_action": "trigger", "dedup_key": key,
		"payload": map[string]any{"summary": a.Title, "severity": severity, "custom_details": map[string]string{"detail": a.Body, "alert_key": a.Key}},
	})
}

func (s incidentsSender) resolve(key string) error {
	return s.post(map[string]any{"event_action": "resolve", "dedup_key": key})
}

func (s incidentsSender) post(event map[string]any) error {
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	resp, err := s.client.Post(s.url, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("server answered %s", resp.Status)
	}
	return nil
}

// A configuration that still names the retired pagerduty channel is refused
// as any unknown channel is, even with that channel's old secrets filled in:
// the run fails and says which names there are, a channel beside it still
// delivers and names the one set aside, and with no other channel nothing is
// sent or recorded as delivered (ADR 0019, "Alerting"). The firing then writes
// no state; the hook still records the failure it was given, and only that
// bookkeeping, so a recovery before the next check pages it
// (alerts-and-dashboard.md, "Paging invariant").
func TestAConfigurationThatStillNamesPagerDutyFailsClosed(t *testing.T) {
	old := map[string]string{
		"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.private.test",
		"TI_PAGERDUTY_ROUTING_KEY": "synthetic-key", "TI_PAGERDUTY_URL": "https://events.pagerduty.test",
	}
	now := func() time.Time { return t0.Add(time.Hour) }
	const refused = `unknown channel "pagerduty" (stdout, ntfy, pushover, github-issues`
	systemd := newStandInSystemd(t)
	for name, args := range map[string]func(dir string) []string{
		"the firing": func(dir string) []string { return []string{"-journal", writeJournal(t, dir)} },
		"the hook": func(string) []string {
			return []string{"notify-unit-failed", "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl()}
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, channels := range []string{"ntfy,pagerduty", "pagerduty"} {
				r := &relay{sent: map[string][]string{}}
				dir := t.TempDir()
				state := filepath.Join(dir, "s.json")
				line := append(args(dir), "-state", state, "-channel", channels)
				if name == "the hook" {
					line = append(line, "ti-engine@boost.service")
				}
				err := run(line, env(old), now, &bytes.Buffer{}, &http.Client{Transport: r})
				if err == nil || !strings.Contains(err.Error(), refused) || strings.Contains(err.Error(), "synthetic-key") {
					t.Fatalf("%s: err = %v, want %q and never the key", channels, err, refused)
				}
				if got := r.to("events.pagerduty.test"); len(got) != 0 {
					t.Errorf("%s: the retired channel was sent %v", channels, got)
				}
				took := r.to("ntfy.private.test")
				if channels == "pagerduty" {
					if len(took) != 0 {
						t.Errorf("nothing could be delivered, yet %v was sent", took)
					}
					if name == "the firing" {
						if _, statErr := os.Stat(state); !errors.Is(statErr, os.ErrNotExist) {
							t.Errorf("nothing could be delivered, yet a state file was written (%v)", statErr)
						}
						continue
					}
					noDeliveryRecorded(t, state, "ti-engine@boost.service")
					continue
				}
				if name == "the hook" && pagesFor(r, "ntfy.private.test", "ti-engine@boost.service") != 1 {
					t.Errorf("ntfy was held back: %v", took)
				}
				if name == "the firing" && (!anyContains(took, "engine halted") || !anyContains(took, "cannot deliver to pagerduty")) {
					t.Errorf("ntfy must take the alerts and the one naming the channel set aside: %v", took)
				}
			}
		})
	}
}

// noDeliveryRecorded fails t unless the state at path records unit's failure
// as observed and records no delivery: nothing seen, and no send on any
// delivery channel (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging
// invariant").
func noDeliveryRecorded(t *testing.T, path, unit string) {
	t.Helper()
	seen, sent, _, _, err := loadState(path)
	if err != nil {
		t.Fatalf("the hook's record cannot be read: %v", err)
	}
	if len(seen) != 0 {
		t.Errorf("nothing was delivered, yet the record marks %v seen", seen)
	}
	observed := false
	for key := range sent {
		channel, _, _ := strings.Cut(key, "|")
		switch channel {
		case "ntfy", "pushover", "github-issues", "pagerduty", "stdout":
			t.Errorf("nothing was delivered, yet the record has the send %q", key)
		}
		if strings.HasPrefix(key, channelKey("observed", report.UnitFailedKeyPrefix(unit))) {
			observed = true
		}
	}
	if !observed {
		t.Errorf("the hook did not record the failure of %s, so a recovery before the next check would not page it: %v", unit, sent)
	}
}

// State files written while the pagerduty channel existed still load, with or
// without its records: nothing taken is sent again, and at recovery the
// retired channel's record goes while the GitHub issue is closed as ever.
func TestAStateFileFromWhenPagerDutyWasAChannelStillLoads(t *testing.T) {
	for name, retired := range map[string]bool{"with its records": true, "without": false} {
		t.Run(name, func(t *testing.T) {
			b, check, systemd, dir := newAsideBench(t), newStandInCheck(t), newStandInSystemd(t), t.TempDir()
			const unit = "ti-engine@boost.service"
			const unitIssue = unit + " failed"
			at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
			clock := func(minutes int) {
				t.Helper()
				ranAs(t, false, b.clock(t, dir, check, false, at(minutes)))
			}
			check.fail(clockFailure)
			clock(0)
			clock(5)
			settings := b.settings(false)
			settings["MONITOR_UNIT"], settings["MONITOR_INVOCATION_ID"] = unit, firstRun
			hook := func(minutes int) {
				t.Helper()
				ranAs(t, false, notifyAt(t, b, dir, systemd, env(settings), at(minutes), unit, "-channel", "ntfy,github-issues"))
			}
			hook(5)
			states := []string{filepath.Join(dir, "s.json"), filepath.Join(dir, "host-clock.json"), filepath.Join(dir, "unit-failures.json")}
			if retired {
				for _, path := range states {
					addRetiredRecords(t, path, at(5))
				}
			}
			sent := len(b.relay.to("ntfy.private.test"))
			clock(10)
			hook(10)
			if got := b.relay.to("ntfy.private.test"); len(got) != sent {
				t.Errorf("alerts already taken were sent again: %v", got[sent:])
			}
			b.want(t, "while the clock is wrong", clockIssue, true)
			b.want(t, "while the unit is failed", unitIssue, true)

			check.pass()
			clock(15)
			b.want(t, "once the clock is right", clockIssue, false)
			senders, setAside, err := buildSenders("ntfy,github-issues", env(b.settings(false)), &http.Client{Transport: b}, &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			samples := map[string]unitSample{unit: {state: "active", invocation: "x"}}
			if _, err := unitStep(states[2], []string{unit}, nil, samples, at(15), systemd.journalctl(), nil, senders, setAside, at(15), nil, sessionNear(at(15)), time.Hour, nil, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			b.want(t, "once the unit is well", unitIssue, false)
			for path, key := range map[string]string{states[1]: "clock-drift:", states[2]: report.UnitFailedKeyPrefix(unit)} {
				d, _ := deliveryFixture(t, path)
				for _, k := range d.Keys {
					if strings.Contains(k, key) {
						t.Errorf("%s: %s outlived its incident", filepath.Base(path), k)
					}
				}
			}
		})
	}
}

// deliveryFixture returns the delivery records and the whole document that
// owns them. Editing a clock fixture must preserve the last check and failure
// count (alerts-and-dashboard.md, "The delivery rules").
func deliveryFixture(t *testing.T, path string) (records *delivered, document any) {
	t.Helper()
	if filepath.Base(path) == "host-clock.json" {
		h, err := loadHostClock(path)
		if err != nil {
			t.Fatal(err)
		}
		return &h.delivered, &h
	}
	seen, sent, repeats, baselines, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	d := deliveredOf(seen, sent, repeats, baselines)
	return &d, &d
}

// addRetiredRecords gives the state file at path, as the pagerduty channel
// left it, that channel's copy of every record ntfy has, in all four maps.
func addRetiredRecords(t *testing.T, path string, at time.Time) {
	t.Helper()
	d, document := deliveryFixture(t, path)
	if d.Sent == nil {
		d.Sent = map[string]time.Time{}
	}
	if d.Repeats == nil {
		d.Repeats = map[string]int{}
	}
	before := len(d.Keys)
	for _, k := range d.Keys {
		if key, ok := strings.CutPrefix(k, "ntfy|"); ok {
			d.Keys = append(d.Keys, "pagerduty|"+key)
			d.Sent["pagerduty|"+key], d.Repeats["pagerduty|"+key] = at, 1
		}
	}
	if len(d.Keys) == before {
		t.Fatalf("%s holds no record of ntfy's to copy", filepath.Base(path))
	}
	if d.Baselines == nil {
		d.Baselines = map[string]time.Time{}
	}
	d.Baselines["pagerduty"] = at
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(path, raw); err != nil {
		t.Fatal(err)
	}
}
