package main

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A damaged host record fails its check without holding back incident pages
// (ADR 0019, "Alerting"; alerts-and-dashboard.md, "The delivery rules").
func TestHostStateRefusesDamagedCounts(t *testing.T) {
	for _, c := range []struct {
		name  string
		count int
	}{
		{"negative", -1},
		{"maximum", math.MaxInt},
	} {
		repeats := fmt.Sprintf(`{"keys":[],"repeats":{"ntfy|one":1,"ntfy|two":%d}}`, c.count)
		for _, state := range []struct {
			name, file, raw string
		}{
			{"clock failures", "host-clock.json", cleanClock(t0, false, c.count)},
			{"clock repeats", "host-clock.json", repeats},
			{"gateway repeats", "host-gateway.json", repeats},
		} {
			t.Run(state.name+"/"+c.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, state.file)
				writeFileT(t, path, state.raw)
				r := &relay{sent: map[string][]string{}}
				var err error
				if state.file == "host-clock.json" {
					err = clockRun(t, r, dir, newStandInCheck(t).path(), t0.Add(time.Hour))
				} else {
					err = gatewayRun(t, r, dir, newStandInGateway(t).path(), "boost", tuesday(14, 0))
				}
				if err == nil || !strings.Contains(err.Error(), path+" is unreadable and is not reset") {
					t.Errorf("got %v, want an unreadable state error naming %s", err, path)
				}
				if string(readBytes(t, path)) != state.raw {
					t.Error("the damaged record was rewritten")
				}
				if len(r.to("incidents.test")) == 0 {
					t.Error("the damaged record held back incident alerts")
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
