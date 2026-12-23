package main

import (
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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
		"wrong channel":             `{"keys":["ntfy|old"],"sent":{"pagerduty|old":"2024-01-02T21:00:00Z"}}`,
		"null map":                  `{"keys":[],"sent":null}`,
		"null send time":            `{"keys":[],"sent":{"ntfy|old":null}}`,
		"null count":                `{"keys":[],"repeats":{"ntfy|old":null}}`,
		"non-integer count":         `{"keys":[],"repeats":{"ntfy|old":"1"}}`,
		"negative count":            `{"keys":["ntfy|old"],"repeats":{"ntfy|old":-1}}`,
		"count overflows on repeat": fmt.Sprintf(`{"keys":["ntfy|old"],"repeats":{"ntfy|old":%d}}`, math.MaxInt),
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

// A channel start time ahead of the clock was written before the clock
// stepped back. Kept, it would hide later one-shot alerts as history; refusing
// the file would stop every alert until the clock caught up. It is dropped
// with a note, so the channel takes the log's undelivered alerts, noisy and
// never silent (docs/manual/server.md, "After a clock step"; ADR 0019,
// "Alerting").
func TestFutureChannelBaselineIsDroppedWithANote(t *testing.T) {
	withBaseline(t)
	journal := writeJournal(t, t.TempDir())
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "boost.reporter.json")
	raw := `{"keys":[],"baselines":{"ntfy":"2024-01-02T22:00:00.000000001Z"}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &relay{sent: map[string][]string{}}
	var out strings.Builder
	args := []string{"-journal", journal, "-state", path, "-channel", "ntfy"}
	if err := run(args, twoChannels(), func() time.Time { return now }, &out, &http.Client{Transport: r}); err != nil {
		t.Fatalf("want the firing to go on, got %v", err)
	}
	if !strings.Contains(out.String(), "ntfy's start time 2024-01-02T22:00:00Z is ahead of the clock") {
		t.Errorf("want a note naming the dropped start time, got %q", out.String())
	}
	refusals := func() int {
		n := 0
		for _, m := range r.to("ntfy.private.test") {
			if strings.Contains(strings.ToLower(m), "refus") {
				n++
			}
		}
		return n
	}
	if refusals() != 1 {
		t.Errorf("want the log's order refusal sent once, got %d", refusals())
	}
	_, _, _, starts, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if at, ok := starts["ntfy"]; !ok || !at.IsZero() {
		t.Errorf("want a start time that takes the whole log, got %v (present %t)", at, ok)
	}
	if err := run(args, twoChannels(), func() time.Time { return now.Add(time.Minute) }, io.Discard, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	if refusals() != 1 {
		t.Errorf("the refusal was sent again after the restart: %d", refusals())
	}
}

// A damaged channel name is never printed: it could hold a receipt
// (alerts-and-dashboard.md, "The delivery rules").
func TestFutureBaselineNoteHidesAnUnknownChannelName(t *testing.T) {
	withBaseline(t)
	journal := writeJournal(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "boost.reporter.json")
	raw := `{"keys":[],"baselines":{"receipt:pushover:FakeReceipt:1|old":"2024-01-02T22:00:01Z"}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	args := []string{"-journal", journal, "-state", path, "-channel", "ntfy"}
	if err := run(args, twoChannels(), func() time.Time { return t0.Add(time.Hour) }, &out, &http.Client{Transport: &relay{sent: map[string][]string{}}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "FakeReceipt") || !strings.Contains(out.String(), "a channel's start time") {
		t.Errorf("want the note without the damaged name, got %q", out.String())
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

// A negative count would turn a due repeat into a first delivery, leaving
// the open issue without its reminder (ADR 0019, "Alerting").
func TestInvalidCountStopsDueGitHubRepeat(t *testing.T) {
	b, dir := newAsideBench(t), t.TempDir()
	path := filepath.Join(dir, "boost.reporter.json")
	args := []string{"-journal", writeJournal(t, dir), "-state", path, "-channel", issuesChannel}
	fire := func(at time.Time) error {
		return run(args, env(b.settings(false)), func() time.Time { return at }, io.Discard, &http.Client{Transport: b})
	}
	if err := fire(t0); err != nil {
		t.Fatal(err)
	}
	b.want(t, "first delivery", "engine halted", true)
	seen, sent, counts, starts, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	for key := range seen {
		if strings.HasPrefix(key, channelKey(issuesChannel, "engine-state:")) {
			counts[key] = -1
		}
	}
	if err := saveState(path, seen, sent, counts, starts); err != nil {
		t.Fatal(err)
	}
	if err := fire(t0.Add(defaultRepeatInterval)); err == nil || !strings.Contains(err.Error(), "state file is unreadable") {
		t.Fatalf("want unreadable state at repeat time, got %v", err)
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
