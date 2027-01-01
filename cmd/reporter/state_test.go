package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// An unreadable delivery record must stop the firing before a new baseline
// can hide earlier alerts (alerts-and-dashboard.md, "The delivery rules").
func TestUnreadableDeliveryStateStopsTheFiring(t *testing.T) {
	withBaseline(t)
	journal := writeJournal(t, t.TempDir())
	now := func() time.Time { return t0.Add(time.Hour) }
	for name, raw := range map[string]string{
		"null":                      `null`,
		"empty file":                ``,
		"whitespace only":           " \n",
		"unrelated":                 `{"foo":1}`,
		"array":                     `[]`,
		"truncated":                 `{"keys":["ntfy|old"]`,
		"empty object":              `{}`,
		"missing keys":              `{"sent":{}}`,
		"unknown field":             `{"keys":[],"foo":1}`,
		"host clock":                `{"keys":[],"consecutive_failures":0}`,
		"wrong case":                `{"Keys":[]}`,
		"duplicate keys":            `{"keys":["ntfy|old"],"keys":[]}`,
		"second document":           `{"keys":[]} null`,
		"null keys":                 `{"keys":null}`,
		"non-array keys":            `{"keys":{}}`,
		"null key":                  `{"keys":[null]}`,
		"missing separator":         `{"keys":["ntfy-old"]}`,
		"empty channel":             `{"keys":["|old"]}`,
		"empty alert":               `{"keys":["ntfy|"]}`,
		"invalid sent key":          `{"keys":[],"sent":{"observed|":"2024-01-02T21:00:00Z"}}`,
		"invalid count key":         `{"keys":[],"repeats":{"ntfy-old":1}}`,
		"send without delivery":     `{"keys":[],"sent":{"ntfy|refusal:refuse":"2024-01-02T21:00:00Z"},"baselines":{"ntfy":"2024-01-02T20:00:00Z"}}`,
		"receipt send time":         `{"keys":["receipt:pushover:fixture:1|old"],"sent":{"receipt:pushover:fixture:1|old":"2024-01-02T21:00:00Z"}}`,
		"cancellation send time":    `{"keys":["cancel:receipt:pushover:fixture:1|old"],"sent":{"cancel:receipt:pushover:fixture:1|old":"2024-01-02T21:00:00Z"}}`,
		"receipt repeat count":      `{"keys":["receipt:pushover:fixture:1|old"],"repeats":{"receipt:pushover:fixture:1|old":1}}`,
		"cancellation repeat count": `{"keys":["cancel:receipt:pushover:fixture:1|old"],"repeats":{"cancel:receipt:pushover:fixture:1|old":1}}`,
		"wrong channel":             `{"keys":["ntfy|old"],"sent":{"pagerduty|old":"2024-01-02T21:00:00Z"}}`,
		"null map":                  `{"keys":[],"sent":null}`,
		"null send time":            `{"keys":[],"sent":{"ntfy|old":null}}`,
		"null count":                `{"keys":[],"repeats":{"ntfy|old":null}}`,
		"non-integer count":         `{"keys":[],"repeats":{"ntfy|old":"1"}}`,
		"count overflows on load":   fmt.Sprintf(`{"keys":["ntfy|old"],"repeats":{"ntfy|old":%d}}`, uint(math.MaxInt)+1),
		"bad baseline":              `{"keys":[],"baselines":{"ntfy":"invalid"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "boost.reporter.json")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			r := &relay{sent: map[string][]string{}}
			args := []string{"-journal", journal, "-state", path, "-channel", "ntfy"}
			err := run(args, twoChannels(), now, io.Discard, &http.Client{Transport: r})
			if err == nil || !strings.Contains(err.Error(), "the state file is unreadable and is not reset") || !strings.Contains(err.Error(), path) {
				t.Errorf("want unreadable state error, got %v", err)
			}
			if n := len(r.to("ntfy.private.test")); n != 0 {
				t.Errorf("sent %d messages before refusing state", n)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != raw {
				t.Errorf("state changed to %s (read error %v)", after, err)
			}
		})
	}
}

// JSON errors can quote account keys and receipt credentials in the journal
// (alerts-and-dashboard.md, "The delivery rules").
func TestDeliveryDecodeErrorOmitsStateContents(t *testing.T) {
	for name, tc := range map[string]struct{ prefix, rest string }{
		"unknown member": {`{"keys":[],`, `"receipt:pushover:FakeReceipt:1|old":1}`},
		"bad timestamp":  {`{"keys":[],"sent":{"ntfy|reconciliation:DUFAKE123":`, `"FakeReceipt"}}`},
		"bad syntax":     {`{"keys":[],"sent":{"ntfy|reconciliation:DUFAKE123":`, `!}}`},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "boost.reporter.json")
			if err := os.WriteFile(path, []byte(tc.prefix+tc.rest), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, _, _, err := loadState(path)
			want := fmt.Sprintf("(%s): invalid delivery state JSON at byte offset %d", path, len(tc.prefix))
			if err == nil || !strings.HasSuffix(err.Error(), want) || strings.Contains(err.Error(), "DUFAKE123") || strings.Contains(err.Error(), "FakeReceipt") {
				t.Errorf("want only the path, category and offset after the state error, got %v", err)
			}
		})
	}
}

// The other readers of a delivery state (the unit-failure record, the
// Gateway's record) still refuse a count out of range as an unreadable state.
func TestLoadStateStillRefusesAnOutOfRangeCount(t *testing.T) {
	for _, count := range []int{-1, math.MaxInt} {
		path := filepath.Join(t.TempDir(), "unit-failures.json")
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"keys":["ntfy|old"],"repeats":{"ntfy|old":%d}}`, count)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, err := loadState(path); err == nil || !strings.Contains(err.Error(), "the state file is unreadable") || !strings.Contains(err.Error(), "repeat count out of range") {
			t.Errorf("count %d: want an unreadable state, got %v", count, err)
		}
	}
}

// A refused count under the issue tracker's records cannot be told from no
// record: a repeat would be posted as the first again, which the tracker
// takes as already delivered, a close-retry count would close or retry
// without bound, and an unclosed record would let the abandoned issue absorb
// the next incident. So the tracker is set aside for the firing: nothing is
// written to it or recorded as delivered on it, the other channels page that
// it cannot be delivered to (once, as one incident, with the records'
// advice, not the secrets'), and the refusal and the channel set aside are
// both named in the run's error at every firing while the count stays, also
// when the tracker is the only channel (ADR 0019, "Alerting": fail closed, a page is never
// withheld; alerts-and-dashboard.md, "The delivery rules").
func TestARefusedTrackerCountSetsTheTrackerAside(t *testing.T) {
	haltRepeat := func(seen map[string]bool) string {
		for key := range seen {
			if strings.HasPrefix(key, channelKey(issuesChannel, "engine-state:")) {
				return key
			}
		}
		return ""
	}
	for name, record := range map[string]func(seen map[string]bool) string{
		"alert repeat": haltRepeat,
		"close retry": func(seen map[string]bool) string {
			key := report.HistoryUnavailableKeyPrefix("joint") + "7"
			seen[channelKey(issuesChannel, key)] = true
			return closeTriesKey(key)
		},
		"unclosed issue": func(seen map[string]bool) string {
			_, alert, _ := strings.Cut(haltRepeat(seen), "|")
			return unclosedKey(alert, 1)
		},
	} {
		for _, tc := range []struct {
			count    int
			channels string
		}{{-1, "ntfy," + issuesChannel}, {math.MaxInt, "ntfy," + issuesChannel}, {-1, issuesChannel}} {
			count := tc.count
			t.Run(fmt.Sprintf("%s/%d/%s", name, count, tc.channels), func(t *testing.T) {
				b, dir := newAsideBench(t), t.TempDir()
				path := filepath.Join(dir, "boost.reporter.json")
				args := []string{"-journal", writeJournal(t, dir), "-state", path, "-channel", tc.channels}
				fire := func(at time.Time) error {
					return run(args, env(b.settings(false)), func() time.Time { return at }, io.Discard, &http.Client{Transport: b})
				}
				if err := fire(t0); err != nil {
					t.Fatal(err)
				}
				seen, sent, counts, starts, err := loadState(path)
				if err != nil {
					t.Fatal(err)
				}
				key := record(seen)
				counts[key] = count
				if err := saveState(path, seen, sent, counts, starts); err != nil {
					t.Fatal(err)
				}
				before := b.gh.snapshot()
				for n := 1; n <= 3; n++ {
					pages := len(b.relay.to("ntfy.private.test"))
					err := fire(t0.Add(time.Duration(n) * defaultRepeatInterval))
					if err == nil || !strings.Contains(err.Error(), "repeat count out of range") || strings.Contains(err.Error(), "joint") {
						t.Fatalf("firing %d: want the refused count reported without its key, got %v", n, err)
					}
					// The run's error names the channel set aside, even
					// when no channel is left to page it.
					if !strings.Contains(err.Error(), "the "+issuesChannel+" channel is set aside") {
						t.Fatalf("firing %d: the run's error does not name the tracker set aside: %v", n, err)
					}
					if got := b.gh.snapshot(); !reflect.DeepEqual(got, before) {
						t.Fatalf("firing %d: the tracker was written to under a refused count", n)
					}
					// The set-aside page is one incident, told once, and
					// its advice is this cause's, not the secrets'.
					var asidePages []string
					for _, m := range b.relay.to("ntfy.private.test")[pages:] {
						if strings.Contains(m, "cannot deliver to "+issuesChannel) {
							asidePages = append(asidePages, m)
						}
					}
					want := 0
					if n == 1 && strings.HasPrefix(tc.channels, "ntfy") {
						want = 1
					}
					if len(asidePages) != want {
						t.Fatalf("firing %d: %d set-aside pages on ntfy, want %d", n, len(asidePages), want)
					}
					for _, m := range asidePages {
						if strings.Contains(m, "secrets file") || !strings.Contains(m, "The secrets are not at fault") {
							t.Fatalf("firing %d: the set-aside page gives the secrets' advice: %s", n, m)
						}
					}
					raw, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					var d delivered
					if err := json.Unmarshal(raw, &d); err != nil {
						t.Fatal(err)
					}
					if d.Repeats[key] != count {
						t.Fatalf("firing %d: saved count %d, want the refused %d kept", n, d.Repeats[key], count)
					}
					for k, at := range d.Sent {
						if deliveryChannel(k) == issuesChannel && !at.Equal(sent[k]) {
							t.Fatalf("firing %d: %s recorded a tracker delivery at %v", n, k, at)
						}
					}
					if !slices.Contains(d.Keys, channelKey(issuesChannel, strings.SplitN(haltRepeat(seen), "|", 2)[1])) {
						t.Fatalf("firing %d: the tracker's delivery record was dropped", n)
					}
				}
			})
		}
	}
}

// The manual's remedy for a refused repeat count under the tracker is to set
// it to the highest number among the delivery markers on the alert's issue,
// never to remove it: a removed count is read as none, and the tracker's next
// repeats are then taken as already posted. With the count corrected, the next repeat
// posts a new comment (ADR 0019, "Alerting": an unacknowledged alert
// repeats; alerts-and-dashboard.md, "What can go wrong"). With no gap in the
// repeats, as here, the highest marker equals the number of repeat comments
// (the gap case is pinned in tracker_count_gap_test.go).
func TestACorrectedTrackerCountPostsTheNextRepeat(t *testing.T) {
	b, dir := newAsideBench(t), t.TempDir()
	path := filepath.Join(dir, "boost.reporter.json")
	args := []string{"-journal", writeJournal(t, dir), "-state", path, "-channel", "ntfy," + issuesChannel}
	fire := func(n int) error {
		at := t0.Add(time.Duration(n) * defaultRepeatInterval)
		return run(args, env(b.settings(false)), func() time.Time { return at }, io.Discard, &http.Client{Transport: b})
	}
	for n := 0; n <= 3; n++ {
		if err := fire(n); err != nil {
			t.Fatalf("firing %d: %v", n, err)
		}
	}
	comments := func() int {
		issues := b.issues("engine halted")
		if len(issues) != 1 {
			t.Fatalf("want the Halted alert's one issue, got %d", len(issues))
		}
		return len(issues[0].comments)
	}
	posted := comments()
	if posted == 0 {
		t.Fatal("the Halted alert's repeats posted no comment")
	}
	// setCount edits the file as a checked copy would: only the one count
	// changes, every other record is kept.
	setCount := func(count int) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var d delivered
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(d.Keys, func(k string) bool { return strings.HasPrefix(k, channelKey(issuesChannel, "engine-state:")) })
		if i < 0 {
			t.Fatal("the Halted alert's tracker record is missing")
		}
		d.Repeats[d.Keys[i]] = count
		if raw, err = json.Marshal(d); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setCount(-1)
	if err := fire(4); err == nil || !strings.Contains(err.Error(), "the "+issuesChannel+" channel is set aside") {
		t.Fatalf("want the tracker set aside under the refused count, got %v", err)
	}
	setCount(posted)
	if err := fire(5); err != nil {
		t.Fatalf("firing after the count was corrected: %v", err)
	}
	if got := comments(); got != posted+1 {
		t.Fatalf("after the count was corrected the issue has %d comments, want %d: the next repeat was not posted", got, posted+1)
	}
}

// A refused tracker count that is corrected ends the set-aside incident, so
// a later refused count is a new one and pages again: a page is never
// withheld because of a saved record (ADR 0019, "Alerting": once per
// incident; alerts-and-dashboard.md, "What can go wrong").
func TestASecondRefusedTrackerCountPagesAgain(t *testing.T) {
	b, dir := newAsideBench(t), t.TempDir()
	path := filepath.Join(dir, "boost.reporter.json")
	args := []string{"-journal", writeJournal(t, dir), "-state", path, "-channel", "ntfy," + issuesChannel}
	fire := func(n int) error {
		at := t0.Add(time.Duration(n) * defaultRepeatInterval)
		return run(args, env(b.settings(false)), func() time.Time { return at }, io.Discard, &http.Client{Transport: b})
	}
	for n := 0; n <= 2; n++ {
		if err := fire(n); err != nil {
			t.Fatalf("firing %d: %v", n, err)
		}
	}
	posted := len(b.issues("engine halted")[0].comments)
	setCount := func(count int) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var d delivered
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(d.Keys, func(k string) bool { return strings.HasPrefix(k, channelKey(issuesChannel, "engine-state:")) })
		if i < 0 {
			t.Fatal("the Halted alert's tracker record is missing")
		}
		d.Repeats[d.Keys[i]] = count
		if raw, err = json.Marshal(d); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pages := func() int {
		n := 0
		for _, m := range b.relay.to("ntfy.private.test") {
			if strings.Contains(m, "the reporter cannot deliver to "+issuesChannel) {
				n++
			}
		}
		return n
	}
	setCount(-1)
	if err := fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	if got := pages(); got != 1 {
		t.Fatalf("first refused count: %d set-aside pages, want 1", got)
	}
	setCount(posted)
	if err := fire(4); err != nil {
		t.Fatalf("firing after the count was corrected: %v", err)
	}
	setCount(-1)
	if err := fire(5); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got := pages(); got != 2 {
		t.Fatalf("second refused count: %d set-aside pages, want 2: the corrected first incident withheld the page", got)
	}
}

// A repeat count out of range (negative, or one that would overflow on the
// next repeat) is refused, but never withholds a page (ADR 0019,
// "Alerting"): the Halted page is still delivered, the refused record is
// kept in the saved state, and the refusal, which never prints the key, is
// returned after delivery (alerts-and-dashboard.md, "The delivery rules").
func TestAnOutOfRangeCountWithholdsNoPage(t *testing.T) {
	withBaseline(t)
	journal := writeJournal(t, t.TempDir())
	now := func() time.Time { return t0.Add(time.Hour) }
	const key = "ntfy|reconciliation:DUFAKE123"
	for name, count := range map[string]int{"negative": -1, "maximum": math.MaxInt} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "boost.reporter.json")
			raw := fmt.Sprintf(`{"keys":[%q],"repeats":{%q:%d}}`, key, key, count)
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			r := &relay{sent: map[string][]string{}}
			args := []string{"-journal", journal, "-state", path, "-channel", "ntfy"}
			err := run(args, twoChannels(), now, io.Discard, &http.Client{Transport: r})
			if err == nil || !strings.Contains(err.Error(), "repeat count out of range") || strings.Contains(err.Error(), "DUFAKE123") {
				t.Fatalf("want the out-of-range count refused without its key, got %v", err)
			}
			if n := len(r.to("ntfy.private.test")); n == 0 {
				t.Fatal("the Halted page was withheld")
			}
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var d delivered
			if err := json.Unmarshal(saved, &d); err != nil {
				t.Fatal(err)
			}
			if got, ok := d.Repeats[key]; !ok || got != count {
				t.Fatalf("saved count %d (kept %v), want the refused %d kept", got, ok, count)
			}
			if !slices.ContainsFunc(d.Keys, func(k string) bool { return strings.HasPrefix(k, "ntfy|engine-state:") }) {
				t.Fatalf("keys %v: the Halted page's delivery was not recorded", d.Keys)
			}
		})
	}
}

// Every writer includes keys, even before the first delivery. Send times,
// counts and baselines were added later (alerts-and-dashboard.md, "The delivery rules").
func TestLoadStateKeepsDeliveryHistoryAcrossLayouts(t *testing.T) {
	keys := []string{"ntfy|old"}
	sent := map[string]time.Time{"ntfy|old": t0}
	repeats := map[string]int{"ntfy|old": 2}
	baselines := map[string]time.Time{"ntfy": t0}
	for name, tc := range map[string]struct {
		raw  string
		want delivered
	}{
		"empty":      {`{"keys":[]}`, delivered{}},
		"empty maps": {`{"keys":[],"sent":{},"repeats":{},"baselines":{}}`, delivered{}},
		"keys only":  {`{"keys":["ntfy|old"]}`, delivered{Keys: keys}},
		"incrementable counts": {
			fmt.Sprintf(`{"keys":["ntfy|old"],"repeats":{"github-issues|close-tries:old":0,"ntfy|old":%d}}`, math.MaxInt-1),
			delivered{Keys: keys, Repeats: map[string]int{"github-issues|close-tries:old": 0, "ntfy|old": math.MaxInt - 1}},
		},
		"bookkeeping and embedded pipe": {
			`{"keys":["cancel:pushover|old","marker-note|abc","receipt:pushover:fixture:1|old","ntfy|a|b"]}`,
			delivered{Keys: []string{"cancel:pushover|old", "marker-note|abc", "ntfy|a|b", "receipt:pushover:fixture:1|old"}},
		},
		"retired channel": {
			`{"keys":["pagerduty|old"],"baselines":{"pagerduty":"2024-01-02T21:00:00Z"}}`,
			delivered{Keys: []string{"pagerduty|old"}, Baselines: map[string]time.Time{"pagerduty": t0}},
		},
		"before first repeat": {
			`{"keys":["ntfy|old"],"sent":{"ntfy|old":"2024-01-02T21:00:00Z"}}`,
			delivered{Keys: keys, Sent: sent},
		},
		"standalone bookkeeping": {
			`{"keys":[],"sent":{
				"observed|old":"2024-01-02T21:00:00Z","escalation|old":"2099-01-01T00:00:00Z",
				"held:2024-01-02T21:30:00Z|old":"2024-01-02T21:00:00Z","handled|unit/run":"2024-01-02T21:00:00Z",
				"run:abc|old":"2024-01-02T21:00:00Z","reminded:ntfy|old":"2024-01-02T21:00:00Z"}}`,
			delivered{Sent: map[string]time.Time{
				"observed|old": t0, "escalation|old": time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
				"held:2024-01-02T21:30:00Z|old": t0, "handled|unit/run": t0,
				"run:abc|old": t0, "reminded:ntfy|old": t0,
			}},
		},
		"before baselines": {
			`{"keys":["ntfy|old"],"sent":{"ntfy|old":"2024-01-02T21:00:00Z"},"repeats":{"ntfy|old":2}}`,
			delivered{Keys: keys, Sent: sent, Repeats: repeats},
		},
		"baseline before delivery": {
			`{"keys":[],"baselines":{"ntfy":"2024-01-02T21:00:00Z"}}`,
			delivered{Baselines: baselines},
		},
		"baseline ahead of the clock": {
			`{"keys":[],"baselines":{"ntfy":"2099-01-01T00:00:00Z"}}`,
			delivered{Baselines: map[string]time.Time{"ntfy": time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)}},
		},
		"current": {
			`{"keys":["ntfy|old"],"sent":{"ntfy|old":"2024-01-02T21:00:00Z"},"repeats":{"ntfy|old":2},"baselines":{"ntfy":"2024-01-02T21:00:00Z"}}`,
			delivered{Keys: keys, Sent: sent, Repeats: repeats, Baselines: baselines},
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "boost.reporter.json")
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			seen, times, counts, starts, err := loadState(path)
			if err != nil {
				t.Fatal(err)
			}
			got := deliveredOf(seen, times, counts, starts)
			if !slices.Equal(got.Keys, tc.want.Keys) || !maps.Equal(got.Sent, tc.want.Sent) ||
				!maps.Equal(got.Repeats, tc.want.Repeats) || !maps.Equal(got.Baselines, tc.want.Baselines) {
				t.Errorf("loaded %+v, want %+v", got, tc.want)
			}
		})
	}
}
