package main

import (
	"io"
	"maps"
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
		"null":              `null`,
		"empty file":        ``,
		"whitespace only":   " \n",
		"unrelated":         `{"foo":1}`,
		"array":             `[]`,
		"truncated":         `{"keys":["ntfy|old"]`,
		"empty object":      `{}`,
		"missing keys":      `{"sent":{}}`,
		"unknown field":     `{"keys":[],"foo":1}`,
		"host clock":        `{"keys":[],"consecutive_failures":0}`,
		"wrong case":        `{"Keys":[]}`,
		"duplicate keys":    `{"keys":["ntfy|old"],"keys":[]}`,
		"second document":   `{"keys":[]} null`,
		"null keys":         `{"keys":null}`,
		"non-array keys":    `{"keys":{}}`,
		"null key":          `{"keys":[null]}`,
		"null map":          `{"keys":[],"sent":null}`,
		"null send time":    `{"keys":[],"sent":{"ntfy|old":null}}`,
		"null count":        `{"keys":[],"repeats":{"ntfy|old":null}}`,
		"non-integer count": `{"keys":[],"repeats":{"ntfy|old":"1"}}`,
		"bad baseline":      `{"keys":[],"baselines":{"ntfy":"invalid"}}`,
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
		"retired channel": {
			`{"keys":["pagerduty|old"],"baselines":{"pagerduty":"2024-01-02T21:00:00Z"}}`,
			delivered{Keys: []string{"pagerduty|old"}, Baselines: map[string]time.Time{"pagerduty": t0}},
		},
		"before first repeat": {
			`{"keys":["ntfy|old"],"sent":{"ntfy|old":"2024-01-02T21:00:00Z"}}`,
			delivered{Keys: keys, Sent: sent},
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
