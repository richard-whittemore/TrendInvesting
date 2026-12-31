package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A refused count in a host record is set aside and kept, the check still
// runs and its page still goes, and the firing fails afterwards (ADR 0019,
// "Alerting": a page is never withheld; alerts-and-dashboard.md, "The
// delivery rules").
func TestHostStateRefusedCountStillPages(t *testing.T) {
	host := withTestHost(t)
	now := tuesday(14, 0)
	clockKey := channelKey("ntfy", report.ClockDriftKey(host))
	gatewayKey := channelKey("ntfy", report.GatewayKey(host))
	since := fmt.Sprintf(`"logged_out_since":%q`, now.Add(-gatewayPagesAfter).Format(time.RFC3339))
	for _, c := range []struct {
		name  string
		count int
	}{
		{"negative", -1},
		{"maximum", math.MaxInt},
	} {
		repeats := func(key string) string {
			return fmt.Sprintf(`"repeats":{"ntfy|other":1,%q:%d}`, key, c.count)
		}
		for _, state := range []struct {
			name, file, raw, key string
		}{
			{"clock failures", "host-clock.json", fmt.Sprintf(`{"consecutive_failures":%d}`, c.count), ""},
			{"clock repeats", "host-clock.json", `{"consecutive_failures":1,` + repeats(clockKey) + `}`, clockKey},
			{"gateway repeats", "host-gateway.json", `{` + since + `,` + repeats(gatewayKey) + `}`, gatewayKey},
		} {
			t.Run(state.name+"/"+c.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, state.file)
				writeFileT(t, path, state.raw)
				r := &relay{sent: map[string][]string{}}
				var err error
				var saved delivered
				count := 0
				if state.file == "host-clock.json" {
					check := newStandInCheck(t)
					check.fail(clockFailure)
					err = clockRun(t, r, dir, check.path(), now)
					if clockPages(r) != 1 || len(clockMessages(r)) != 2 {
						t.Errorf("want the clock drift page on both channels, got %d", len(clockMessages(r)))
					}
					var h hostClock
					if e := json.Unmarshal(readBytes(t, path), &h); e != nil {
						t.Fatal(e)
					}
					saved, count = h.delivered, h.Failures
				} else {
					g := newStandInGateway(t)
					g.logout()
					err = gatewayRun(t, r, dir, g.path(), "boost", now)
					if got := gatewayPages(r); got != 2 {
						t.Errorf("got %d Gateway pages, want one per channel", got)
					}
					var h hostGateway
					if e := json.Unmarshal(readBytes(t, path), &h); e != nil {
						t.Fatal(e)
					}
					saved = h.delivered
				}
				if err == nil || !strings.Contains(err.Error(), path+" is unreadable and is not reset") {
					t.Errorf("got %v, want an unreadable state error naming %s", err, path)
				}
				if state.key != "" {
					if !errors.Is(err, errCountOutOfRange) || saved.Repeats["ntfy|other"] != 1 {
						t.Errorf("want a refused repeat and the valid count kept, got %v, %v", err, saved.Repeats)
					}
					count = saved.Repeats[state.key]
				}
				if count != c.count {
					t.Errorf("saved %d, want the refused count %d kept", count, c.count)
				}
			})
		}
	}
}

func TestClockFailureAtTheLargestAcceptedCountStillPages(t *testing.T) {
	now := t0.Add(time.Hour)
	for _, c := range []struct {
		name string
		last time.Time
	}{
		{"failed check", now.Add(-5 * time.Minute)},
		{"clock stepped back", now.Add(5 * time.Minute)},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "host-clock.json")
			writeClock(t, path, cleanClock(c.last, false, math.MaxInt-1))
			check := newStandInCheck(t)
			check.fail(clockFailure)
			r := &relay{sent: map[string][]string{}}
			if err := clockRun(t, r, dir, check.path(), now); err != nil {
				t.Fatal(err)
			}
			if got := clockPages(r); got != 1 {
				t.Errorf("got %d clock drift pages, want 1", got)
			}
			h, err := loadHostClock(path)
			if err != nil {
				t.Fatal(err)
			}
			if h.Failures != math.MaxInt-1 {
				t.Errorf("saved %d failures, want %d", h.Failures, math.MaxInt-1)
			}
		})
	}
}

// The quiet count is a count like the others: a damaged negative one cannot
// delay closing a failing start, and one at the largest accepted value never
// overflows (alerts-and-dashboard.md, "The delivery rules").
func TestGatewayQuietCountIsBounded(t *testing.T) {
	for _, quiet := range []int{-5, 0, 1, gatewayQuietToClose, math.MaxInt - 1, math.MaxInt} {
		zero := 0
		h := hostGateway{Restarts: &zero, Baseline: &zero, Quiet: quiet, StartFailing: true}
		open, first, _ := h.advanceRestartRule(gatewayUnitSample{active: true})
		if quiet <= 0 || quiet >= gatewayQuietToClose {
			// No streak that is not a count, or that cannot go with an
			// open failing start, counts towards closing it.
			if !open || first {
				t.Errorf("quiet %d: the first trustworthy quiet sample closed the failing start", quiet)
			}
			open, second, _ := h.advanceRestartRule(gatewayUnitSample{active: true})
			if open || !second {
				t.Errorf("quiet %d: the second quiet sample did not close the failing start", quiet)
			}
		} else if open || !first {
			t.Errorf("quiet %d: the quiet sample after one did not close the failing start", quiet)
		}
		if h.Quiet < 0 || h.Quiet == math.MaxInt {
			t.Errorf("quiet %d: advanced to %d", quiet, h.Quiet)
		}
	}
}

// refusingSender records each alert and answers every send with err.
type refusingSender struct {
	policyRecorder
	err error
}

func (s *refusingSender) send(a report.Alert, repeat int) error {
	_ = s.policyRecorder.send(a, repeat)
	return s.err
}

// A refused repeat count under the issue tracker in a Gateway record sets the
// tracker aside, as the account state does: a repeat counted from the start
// would find its comment already posted and record a reminder never sent.
// The other channels still page, and once the count is corrected the next
// reminder is a new comment (ADR 0019, "Alerting": fail closed;
// alerts-and-dashboard.md, "The delivery rules").
func TestGatewayRefusedTrackerCountSetsTheTrackerAside(t *testing.T) {
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(8, 0), ibcCompleted), stamp(tuesday(9, 0), ibcRefused))
	path := filepath.Join(t.TempDir(), "host-gateway.json")
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	tr := &fakeTracker{}
	tracker := newIssues(tr)
	pager := &policyRecorder{channel: "ntfy"}
	firing := func(at time.Time) error {
		return gatewayStep(path, gatewayJournalChecker(g.path(), nil), func() (gatewayUnitSample, error) { return gatewayUnitSample{active: true}, nil },
			"synthetic-host", sched, func() time.Time { return time.Time{} }, "", nil, []sender{pager, tracker}, nil, func() time.Time { return at }, nil)
	}
	key := channelKey(issuesChannel, report.GatewayKey("synthetic-host"))
	setCount := func(n int) {
		var raw map[string]any
		if err := json.Unmarshal(readBytes(t, path), &raw); err != nil {
			t.Fatal(err)
		}
		raw["repeats"].(map[string]any)[key] = n
		b, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		writeFileT(t, path, string(b))
	}
	comments := func() int {
		if len(tr.issues) != 1 {
			t.Fatalf("got %d issues, want 1", len(tr.issues))
		}
		return len(tr.issues[0].comments)
	}
	for _, at := range []time.Time{tuesday(12, 0), tuesday(12, 15), tuesday(13, 16)} {
		if err := firing(at); err != nil {
			t.Fatal(err)
		}
	}
	if comments() != 1 {
		t.Fatalf("got %d comments, want the first repeat's", comments())
	}
	setCount(-1)
	before := loggedOutPages(pager)
	err = firing(tuesday(14, 17))
	if err == nil || !strings.Contains(err.Error(), "the "+issuesChannel+" channel is set aside") || !errors.Is(err, errCountOutOfRange) {
		t.Errorf("got %v, want the tracker named as set aside for a refused count", err)
	}
	if loggedOutPages(pager) != before+1 {
		t.Errorf("the other channel was not paged")
	}
	h, _ := loadHostGateway(path)
	if !h.Sent[key].Equal(tuesday(13, 16)) || h.Repeats[key] != -1 || !slices.Contains(h.Keys, key) {
		t.Errorf("the tracker's record changed: sent %v, count %d, keys %v", h.Sent[key], h.Repeats[key], h.Keys)
	}
	if comments() != 1 {
		t.Errorf("the tracker was sent the alert while set aside")
	}
	setCount(1)
	if err := firing(tuesday(15, 18)); err != nil {
		t.Fatal(err)
	}
	if comments() != 2 || !strings.Contains(tr.issues[0].comments[1], deliveryMarker(report.GatewayKey("synthetic-host"), 2)) {
		t.Errorf("after the correction got comments %q, want the second repeat's", tr.issues[0].comments)
	}
}

// A refused consecutive failure count pages a failed check at once, and the
// page never states a total it did not observe, neither on the first try nor
// on a sibling's retry of the same check (alerts-and-dashboard.md, "The
// delivery rules").
func TestClockRefusedFailureCountPagesWithoutClaimingATotal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host-clock.json")
	writeFileT(t, path, `{"keys":[],"consecutive_failures":-1}`)
	check := newStandInCheck(t)
	check.fail(clockFailure)
	now := t0.Add(time.Hour)
	failing := &refusingSender{policyRecorder: policyRecorder{channel: "ntfy"}, err: errors.New("synthetic outage")}
	if _, err := clockStep(path, check.path(), "synthetic-host", []sender{failing}, nil, func() time.Time { return now }, time.Hour); err == nil {
		t.Fatal("want the failed delivery and the refused count reported")
	}
	retry := &policyRecorder{channel: "ntfy"}
	if _, err := clockStep(path, check.path(), "synthetic-host", []sender{retry}, nil, func() time.Time { return now.Add(time.Minute) }, time.Hour); !errors.Is(err, errClockFailures) {
		t.Fatalf("got %v, want the refused count reported", err)
	}
	pages := slices.Concat(failing.alerts, retry.alerts)
	if len(pages) != 2 {
		t.Fatalf("got %d pages, want the failed one and its retry", len(pages))
	}
	for _, a := range pages {
		if regexp.MustCompile(`\d+ checks in a row have failed`).MatchString(a.Body) || !strings.Contains(a.Body, "how many checks in a row have failed is not known") {
			t.Errorf("the page states a total: %s", a.Body)
		}
	}
	h, _ := loadHostClock(path)
	if h.Failures != -1 {
		t.Errorf("saved %d failures, want the refused count kept", h.Failures)
	}
}

// A count member that is null or named twice cannot be read as a count: the
// record is unreadable, never decoded to a count it does not hold, while a
// record without the member still reads (alerts-and-dashboard.md, "The
// delivery rules").
func TestHostRecordsRefuseNullAndDuplicateCounts(t *testing.T) {
	for _, c := range []struct {
		name, raw string
		bad       bool
	}{
		{"clock null failures", `{"keys":[],"consecutive_failures":null}`, true},
		{"clock duplicate failures", `{"keys":[],"consecutive_failures":-1,"consecutive_failures":0}`, true},
		{"clock mixed case duplicate failures", `{"keys":[],"consecutive_failures":-1,"CONSECUTIVE_FAILURES":0}`, true},
		{"clock mixed case null repeats", `{"keys":[],"Repeats":null}`, true},
		{"clock mixed case duplicate repeats", `{"keys":["ntfy|clock-drift:h"],"repeats":{"ntfy|clock-drift:h":1},"Repeats":{"ntfy|clock-drift:h":2}}`, true},
		{"clock null repeat", `{"keys":[],"repeats":{"ntfy|clock-drift:h":null},"consecutive_failures":0}`, true},
		{"clock duplicate repeat", `{"keys":[],"repeats":{"ntfy|clock-drift:h":-1,"ntfy|clock-drift:h":1},"consecutive_failures":0}`, true},
		{"clock distinct repeat keys", `{"keys":[],"repeats":{"ntfy|clock-drift:h":1,"ntfy|clock-drift:H":2}}`, false},
		{"clock no counts", `{"keys":[]}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "host-clock.json")
			writeFileT(t, path, c.raw)
			_, err := loadHostClock(path)
			if c.bad && (err == nil || countsRefused(err)) {
				t.Errorf("got %v, want an unreadable record", err)
			}
			if !c.bad && err != nil {
				t.Errorf("got %v, want the record read", err)
			}
		})
	}
	for _, c := range []struct {
		name, raw string
		bad       bool
	}{
		{"gateway null repeat", `{"keys":[],"repeats":{"ntfy|gateway:h":null}}`, true},
		{"gateway duplicate repeat", `{"keys":[],"repeats":{"ntfy|gateway:h":-1,"ntfy|gateway:h":1}}`, true},
		{"gateway null quiet", `{"keys":[],"quiet":null}`, true},
		{"gateway duplicate quiet", `{"keys":[],"quiet":1,"quiet":0}`, true},
		{"gateway mixed case duplicate quiet", `{"keys":[],"quiet":1,"Quiet":0}`, true},
		{"gateway Unicode duplicate restarts", `{"keys":[],"restarts":1,"re\u017ftarts":0}`, true},
		{"gateway duplicate repeats", `{"keys":[],"repeats":{"ntfy|gateway:h":-1},"repeats":{}}`, true},
		{"gateway without keys", `{"logged_out_since":"2026-01-06T12:00:00Z"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "host-gateway.json")
			writeFileT(t, path, c.raw)
			_, err := loadHostGateway(path)
			if c.bad && (err == nil || countsRefused(err)) {
				t.Errorf("got %v, want an unreadable record", err)
			}
			if !c.bad && err != nil {
				t.Errorf("got %v, want the record read", err)
			}
		})
	}
}
