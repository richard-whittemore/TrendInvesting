import datetime as dt
import unittest

from marketdata import nyse_calendar as calendar

D = dt.date


class CalendarTest(unittest.TestCase):
    def test_nyse_full_day_holidays_2024_to_2027(self):
        holidays = [
            "2024-01-01", "2024-01-15", "2024-02-19", "2024-03-29", "2024-05-27", "2024-06-19",
            "2024-07-04", "2024-09-02", "2024-11-28", "2024-12-25",
            "2025-01-01", "2025-01-09", "2025-01-20", "2025-02-17", "2025-04-18", "2025-05-26",
            "2025-06-19", "2025-07-04", "2025-09-01", "2025-11-27", "2025-12-25",
            "2026-01-01", "2026-01-19", "2026-02-16", "2026-04-03", "2026-05-25", "2026-06-19",
            "2026-07-03", "2026-09-07", "2026-11-26", "2026-12-25",
            "2027-01-01", "2027-01-18", "2027-02-15", "2027-03-26", "2027-05-31", "2027-06-18",
            "2027-07-05", "2027-09-06", "2027-11-25", "2027-12-24"]
        for h in holidays:
            self.assertFalse(calendar.is_trading_day(D.fromisoformat(h)), h)

    def test_ordinary_weekdays_and_early_closes_trade(self):
        for t in ("2026-03-27", "2026-07-02", "2025-07-03", "2025-11-28", "2025-12-24", "2026-12-24"):
            self.assertTrue(calendar.is_trading_day(D.fromisoformat(t)), t)

    def test_weekends_do_not_trade(self):
        self.assertFalse(calendar.is_trading_day(D(2026, 3, 28)))
        self.assertFalse(calendar.is_trading_day(D(2026, 3, 29)))

    def test_new_years_day_on_a_saturday_is_not_observed_on_friday(self):
        self.assertTrue(calendar.is_trading_day(D(2027, 12, 31)))

    def test_outside_the_table_fails_closed(self):
        with self.assertRaises(calendar.OutOfRange):
            calendar.is_trading_day(D(2035, 1, 3))

    def test_early_closes_are_at_one_and_other_sessions_at_four_new_york_time(self):
        for e in ("2025-07-03", "2025-11-28", "2025-12-24", "2026-11-27", "2026-12-24", "2024-07-03"):
            close = calendar.session_close(D.fromisoformat(e))
            self.assertEqual((close.hour, close.minute, str(close.tzinfo)), (13, 0, "America/New_York"), e)
        # July 3 2026 is the observed holiday, so July 2 is a full day; Dec 24 2027 is a holiday.
        for f in ("2026-03-27", "2026-07-02", "2027-12-23", "2022-07-01"):
            self.assertEqual(calendar.session_close(D.fromisoformat(f)).hour, 16, f)

    def test_a_closed_day_has_no_close(self):
        with self.assertRaises(ValueError):
            calendar.session_close(D(2026, 4, 3))

    def test_published_early_closes_close_at_one_new_york_time(self):
        # NYSE's published early closes; the 2026-2028 ones were checked
        # against nyse.com/markets/hours-calendars on 2026-10-16.
        for e in ("2022-11-25", "2023-07-03", "2023-11-24", "2024-11-29", "2024-12-24",
                  "2027-11-26", "2028-07-03", "2028-11-24"):
            self.assertEqual(calendar.session_close(D.fromisoformat(e)).hour, 13, e)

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
