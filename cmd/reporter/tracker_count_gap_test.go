package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A refused repeat count under the tracker is corrected to the highest number
// among the delivery markers on the alert's issue, not to the number of
// comments: with a gap in the numbers (a deleted comment) the number of
// comments names a repeat already marked there, which is recorded as sent and
// never posted (ADR 0019, "Alerting": an unacknowledged alert repeats;
// docs/manual/alerts-and-dashboard.md, "What can go wrong").
func TestARefusedTrackerCountAfterAGapIsSetToTheHighestMarker(t *testing.T) {
	for name, tc := range map[string]struct {
		// count is the value the checked copy writes, from the highest
		// marker number and the number of comments left.
		count func(highest, comments int) int
		// posted is how many comments the next firing adds.
		posted int
	}{
		"the highest marker number posts the next repeat": {func(highest, _ int) int { return highest }, 1},
		"the number of comments posts nothing":            {func(_, comments int) int { return comments }, 0},
	} {
		t.Run(name, func(t *testing.T) {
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
			issue := func() fakeIssue {
				issues := b.issues("engine halted")
				if len(issues) != 1 {
					t.Fatalf("want the Halted alert's one issue, got %d", len(issues))
				}
				return issues[0]
			}
			if n := len(issue().comments); n != 3 {
				t.Fatalf("%d repeat comments, want 3", n)
			}
			// A middle repeat comment is deleted from the issue.
			b.gh.mu.Lock()
			for _, i := range b.gh.issues {
				if strings.Contains(i.title, "engine halted") {
					i.comments = slices.Delete(i.comments, 1, 2)
				}
			}
			b.gh.mu.Unlock()

			// The numbers are read as the manual says: the delivery markers
			// with the key hash of the issue's own marker.
			hash := regexp.MustCompile(`ti-alert-key:([0-9a-f]+) `).FindStringSubmatch(issue().body)
			if hash == nil {
				t.Fatal("the issue carries no key marker")
			}
			delivery := regexp.MustCompile(`ti-alert-delivery:` + hash[1] + `#([0-9]+) `)
			highest := 0
			for _, c := range issue().comments {
				m := delivery.FindStringSubmatch(c)
				if m == nil {
					t.Fatalf("a repeat comment carries no delivery marker: %q", c)
				}
				n, err := strconv.Atoi(m[1])
				if err != nil {
					t.Fatal(err)
				}
				highest = max(highest, n)
			}
			left := len(issue().comments)
			if highest != 3 || left != 2 {
				t.Fatalf("highest marker %d with %d comments, want 3 with 2", highest, left)
			}

			// setCount edits the file as a checked copy would: only the one
			// count changes, every other record is kept.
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
			setCount(tc.count(highest, left))
			if err := fire(5); err != nil {
				t.Fatalf("firing after the count was corrected: %v", err)
			}
			if got := len(issue().comments) - left; got != tc.posted {
				t.Fatalf("the firing after the correction posted %d comments, want %d", got, tc.posted)
			}
		})
	}
}
