package nysecalendar_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

func date(s string) time.Time {
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return d
}

type fixture struct {
	SpecialClosures []string       `json:"special_closures"`
	Sessions        map[string]int `json:"sessions"`
}

// loadFixture reads the committed calendar fixture that
// adapter/marketdata/tests/test_nyse_calendar.py compares its calendar with
// too: every session 2022 to 2030 with its close hour, and the special
// closures.
func loadFixture(t *testing.T) fixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "adapter", "marketdata", "tests", "testdata", "nyse_sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestEveryDay2022To2030MatchesTheCommittedFixture(t *testing.T) {
	f := loadFixture(t)
	seen := 0
	for d := date("2022-01-01"); !d.After(date("2030-12-31")); d = d.AddDate(0, 0, 1) {
		iso := d.Format(time.DateOnly)
		hour, listed := f.Sessions[iso]
		trading, err := nysecalendar.IsTradingDay(d)
		if err != nil || trading != listed {
			t.Errorf("%s: trading %v, err %v; fixture lists it: %v", iso, trading, err, listed)
			continue
		}
		if !listed {
			continue
		}
		seen++
		c, err := nysecalendar.SessionClose(d)
		if err != nil {
			t.Errorf("%s: %v", iso, err)
			continue
		}
		if got := c.In(nysecalendar.NewYork); got.Hour() != hour || got.Minute() != 0 || got.Format(time.DateOnly) != iso {
			t.Errorf("%s: close %v, want hour %d New York time", iso, c, hour)
		}
	}
	// The fixture covers all the calendar does: a year added to the calendar
	// alone fails here.
	for _, outside := range []string{"2021-12-31", "2031-01-02"} {
		if _, err := nysecalendar.IsTradingDay(date(outside)); !errors.Is(err, nysecalendar.ErrOutOfRange) {
			t.Errorf("%s is outside the fixture: err %v, want ErrOutOfRange", outside, err)
		}
	}
	if seen != len(f.Sessions) {
		t.Errorf("walked %d sessions, fixture has %d", seen, len(f.Sessions))
	}
}

func TestTheFixtureHasEarlyClosesAndItsSpecialClosuresAreNotSessions(t *testing.T) {
	f := loadFixture(t)
	early := 0
	for _, hour := range f.Sessions {
		if hour == 13 {
			early++
		}
	}
	if early == 0 || len(f.SpecialClosures) == 0 {
		t.Fatalf("fixture has %d early closes and %d special closures", early, len(f.SpecialClosures))
	}
	for _, s := range f.SpecialClosures {
		if _, listed := f.Sessions[s]; listed {
			t.Errorf("%s is a special closure and listed as a session", s)
		}
		if trading, err := nysecalendar.IsTradingDay(date(s)); err != nil || trading {
			t.Errorf("%s: trading %v, err %v; want closed", s, trading, err)
		}
	}
}

func TestWeekendsDoNotTrade(t *testing.T) {
	for _, d := range []string{"2026-03-28", "2026-03-29"} {
		if trading, _ := nysecalendar.IsTradingDay(date(d)); trading {
			t.Errorf("%s is a weekend", d)
		}
	}
}

func TestOutsideTheTableFailsClosed(t *testing.T) {
	if _, err := nysecalendar.IsTradingDay(date("2035-01-03")); !errors.Is(err, nysecalendar.ErrOutOfRange) {
		t.Fatalf("err = %v", err)
	}
}

func TestAClosedDayHasNoCloseAndADayOutsideTheTableHasNoKnownClose(t *testing.T) {
	if _, err := nysecalendar.SessionClose(date("2026-04-03")); err == nil {
		t.Fatal("a closed day has no close")
	}
	if _, err := nysecalendar.SessionClose(date("2035-01-03")); !errors.Is(err, nysecalendar.ErrOutOfRange) {
		t.Fatalf("a day outside the table has no known close, err = %v", err)
	}
}

func ny(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, nysecalendar.NewYork)
	if err != nil {
		panic(err)
	}
	return t
}

func TestClosesCountsOnlySessionClosesAfterTheStartAndByTheEnd(t *testing.T) {
	for name, c := range map[string]struct {
		after, through string
		want           int
		latest         string
	}{
		"a weekend closes nothing":          {"2026-10-16 17:30", "2026-10-19 09:00", 0, ""},
		"Good Friday and a weekend":         {"2026-04-02 18:00", "2026-04-06 15:59", 0, ""},
		"the next session's close":          {"2026-10-12 18:00", "2026-10-13 16:00", 1, "2026-10-13 16:00"},
		"two sessions":                      {"2026-10-12 18:00", "2026-10-14 16:30", 2, "2026-10-14 16:00"},
		"a close at the start is not after": {"2026-10-13 16:00", "2026-10-13 23:00", 0, ""},
		"Thanksgiving, then an early close": {"2026-11-25 18:00", "2026-11-27 13:30", 1, "2026-11-27 13:00"},
		"the end before the start is empty": {"2026-10-14 18:00", "2024-01-02 12:00", 0, ""},
	} {
		n, latest, err := nysecalendar.Closes(ny(c.after), ny(c.through))
		if err != nil || n != c.want {
			t.Errorf("%s: %d closes, err %v; want %d", name, n, err, c.want)
			continue
		}
		if c.latest != "" && !latest.Equal(ny(c.latest)) {
			t.Errorf("%s: latest close %v, want %s", name, latest, c.latest)
		}
	}
	if _, _, err := nysecalendar.Closes(ny("2030-12-30 18:00"), ny("2031-01-03 18:00")); !errors.Is(err, nysecalendar.ErrOutOfRange) {
		t.Fatalf("a span past the table must fail closed, err = %v", err)
	}
}
