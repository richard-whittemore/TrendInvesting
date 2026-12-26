package report

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

// Each way a trading morning can lack proof of a reading pages; a reading
// begun that day, whatever its end, does not (docs/manual/reconciliation.md,
// "When no reading ran").
func TestFlexReadingMissing(t *testing.T) {
	ny := func(y int, m time.Month, d, hh, mm int) time.Time {
		return time.Date(y, m, d, hh, mm, 0, 0, nysecalendar.NewYork)
	}
	status := func(at time.Time) []byte {
		return []byte(`{"state":"set-aside","checked_at":"` + at.UTC().Format(time.RFC3339) + `"}`)
	}
	friday := ny(2026, 10, 23, 5, 30)
	for _, tc := range []struct {
		name string
		now  time.Time
		raw  []byte
		err  error
		want string
	}{
		{"read today", ny(2026, 10, 23, 9, 0), status(friday), nil, ""},
		{"before the deadline", ny(2026, 10, 23, 8, 59), status(ny(2026, 10, 22, 5, 30)), nil, ""},
		{"weekend after Friday's reading", ny(2026, 10, 25, 12, 0), status(friday), nil, ""},
		{"none today", ny(2026, 10, 23, 9, 0), status(ny(2026, 10, 22, 5, 30)), nil, "began 2026-10-22 05:30 New York, none since"},
		{"none Monday", ny(2026, 10, 26, 0, 0).Add(10 * time.Hour), status(friday), nil, "none since"},
		{"no file", ny(2026, 10, 23, 9, 0), nil, fs.ErrNotExist, "does not exist"},
		{"unreadable", ny(2026, 10, 23, 9, 0), nil, errors.New("permission denied"), "cannot be read: permission denied"},
		{"damaged", ny(2026, 10, 23, 9, 0), []byte("{"), nil, "not as the reader writes it"},
		{"out of the calendar", ny(1900, 1, 3, 10, 0), status(friday), nil, "trading calendar cannot place"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(path string) ([]byte, error) {
				if path != "/flex/boost/cash-movements.jsonl.status.json" {
					t.Fatalf("read %q, want the status file beside the ledger", path)
				}
				return tc.raw, tc.err
			}
			a, missing := FlexReadingMissing("boost", "/flex/boost/cash-movements.jsonl", read, tc.now)
			if missing != (tc.want != "") || missing && (!strings.Contains(a.Body, tc.want) ||
				a.Key != FlexReadingMissingKey("boost") || a.Severity != Urgent ||
				a.Title != "boost: no Flex reading began this trading morning (ti-flex@boost.service)") {
				t.Errorf("got %v %+v, want %q", missing, a, tc.want)
			}
		})
	}
}
