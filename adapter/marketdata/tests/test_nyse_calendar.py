import datetime as dt
import json
import os
import unittest

from marketdata import nyse_calendar as calendar

D = dt.date
FIXTURE = os.path.join(os.path.dirname(__file__), "testdata", "nyse_sessions.json")


def load_fixture():
    with open(FIXTURE, encoding="utf-8") as f:
        return json.load(f)


class CalendarTest(unittest.TestCase):
    def test_every_day_2022_to_2030_matches_the_committed_fixture(self):
        # The same fixture internal/nysecalendar's tests read: a day is a
        # session exactly when the fixture lists it, and closes at its hour.
        fixture = load_fixture()
        sessions = fixture["sessions"]
        day, last, seen = D(calendar.FIRST_YEAR, 1, 1), D(calendar.LAST_YEAR, 12, 31), 0
        while day <= last:
            iso = day.isoformat()
            self.assertEqual(calendar.is_trading_day(day), iso in sessions, iso)
            if iso in sessions:
                close = calendar.session_close(day)
                self.assertEqual((close.hour, close.minute, str(close.tzinfo)),
                                 (sessions[iso], 0, "America/New_York"), iso)
                seen += 1
            day += dt.timedelta(days=1)
        self.assertEqual(seen, len(sessions))

    def test_the_fixture_spans_the_calendar_and_has_early_closes_and_special_closures(self):
        fixture = load_fixture()
        years = {int(k[:4]) for k in fixture["sessions"]}
        self.assertEqual((min(years), max(years)), (calendar.FIRST_YEAR, calendar.LAST_YEAR))
        self.assertIn(13, set(fixture["sessions"].values()))
        for special in fixture["special_closures"]:
            self.assertNotIn(special, fixture["sessions"])
            self.assertFalse(calendar.is_trading_day(D.fromisoformat(special)), special)

    def test_weekends_do_not_trade(self):
        self.assertFalse(calendar.is_trading_day(D(2026, 3, 28)))
        self.assertFalse(calendar.is_trading_day(D(2026, 3, 29)))

    def test_new_years_day_on_a_saturday_is_not_observed_on_friday(self):
        self.assertTrue(calendar.is_trading_day(D(2027, 12, 31)))

    def test_outside_the_table_fails_closed(self):
        with self.assertRaises(calendar.OutOfRange):
            calendar.is_trading_day(D(2035, 1, 3))

    def test_a_closed_day_has_no_close(self):
        with self.assertRaises(ValueError):
            calendar.session_close(D(2026, 4, 3))

    def test_sessions_lists_trading_days_and_the_ones_after(self):
        self.assertEqual(calendar.sessions(D(2026, 4, 1), D(2026, 4, 7)),
                         [D(2026, 4, 1), D(2026, 4, 2), D(2026, 4, 6), D(2026, 4, 7)])
        self.assertEqual(calendar.sessions_after(D(2026, 4, 2), 2), [D(2026, 4, 6), D(2026, 4, 7)])


class EasterTest(unittest.TestCase):
    @staticmethod
    def computus(year):
        """The Anonymous Gregorian algorithm in Meeus's arrangement, an independent form of the calendar's."""
        a = year % 19
        b, c = divmod(year, 100)
        d, e = divmod(b, 4)
        f = (b + 8) // 25
        g = (b - f + 1) // 3
        h = (19 * a + b - d - g + 15) % 30
        i, k = divmod(c, 4)
        l = (32 + 2 * e + 2 * i - h - k) % 7
        m = (a + 11 * h + 22 * l) // 451
        month, day = divmod(h + l - 7 * m + 114, 31)
        return D(year, month, day + 1)

    def test_easter_agrees_with_the_independent_arrangement_for_1900_to_2199(self):
        for year in range(1900, 2200):
            self.assertEqual(calendar.easter(year), self.computus(year), year)

    def test_published_easter_dates(self):
        for year, day in [(2025, "2025-04-20"), (2026, "2026-04-05"), (2027, "2027-03-28")]:
            self.assertEqual(calendar.easter(year), D.fromisoformat(day))

    def test_on_or_before_steps_back_over_a_weekend_and_a_holiday(self):
        self.assertEqual(calendar.on_or_before(D(2026, 4, 3)), D(2026, 4, 2))   # Good Friday
        self.assertEqual(calendar.on_or_before(D(2026, 4, 5)), D(2026, 4, 2))   # Easter Sunday
        self.assertEqual(calendar.on_or_before(D(2026, 4, 2)), D(2026, 4, 2))
