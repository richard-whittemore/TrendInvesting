package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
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
	for _, quiet := range []int{-5, math.MaxInt - 1} {
		zero := 0
		h := hostGateway{Restarts: &zero, Baseline: &zero, Quiet: quiet, StartFailing: true}
		_, first, _ := h.advanceRestartRule(gatewayUnitSample{active: true})
		open, second, _ := h.advanceRestartRule(gatewayUnitSample{active: true})
		if open || (!first && !second) {
			t.Errorf("quiet %d: two quiet samples did not close the failing start", quiet)
		}
		if h.Quiet < 0 || h.Quiet == math.MaxInt {
			t.Errorf("quiet %d: advanced to %d", quiet, h.Quiet)
		}
	}
}
