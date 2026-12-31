"""The total paged-byte cap on every paged answer (manual, Market data, Recording)."""
import datetime as dt
import os
import tempfile
import unittest
from unittest import mock

from marketdata import history, massive, steps
from marketdata.tests.test_marketdata import DAY, NOW, FakeResponse, agg, make_client

EMPTY = {"status": "OK", "count": 0, "results": []}


def size(page):
    return len(FakeResponse(page).body)


def chain(path, rows, **fields):
    """One page per row, each pointing at the next; the last ends the answer."""
    pages = [dict(fields, status="OK", results=[row]) for row in rows]
    for i, page in enumerate(pages[:-1]):
        page["next_url"] = massive.BASE + path + "?cursor=" + str(i + 1)
    return pages


def pad_to(pages, total):
    """Pad the last page with an ignored field so the whole answer is exactly ``total`` bytes."""
    last = pages[-1]
    last["note"] = ""
    last["note"] = "x" * (total - sum(map(size, pages)))
    assert sum(map(size, pages)) == total
    return pages


def daily_chain(adjusted, sym="AAA"):
    days = [DAY - dt.timedelta(days=n) for n in (2, 1, 0)]
    pages = chain(massive.daily_path(sym, DAY - dt.timedelta(days=400), DAY),
                  [agg(d, 1) for d in days], adjusted=adjusted)
    for page in pages:
        page["resultsCount"] = 1
    return pages


def dividend(n):
    return dict(id="D" + str(n), ticker="AAA", cash_amount=1, ex_dividend_date=str(DAY))


def split(n):
    return dict(id="S" + str(n), ticker="AAA", execution_date=str(DAY), split_from=1, split_to=2)


def past_second_page(pages):
    return sum(size(p) for p in pages[:2]) - 1


class PagedByteCapTest(unittest.TestCase):
    def run_bars(self, d, *answers, instruments=("AAA",)):
        client, opener, _ = make_client(*answers)
        try:
            steps.run_bars(client, list(instruments), DAY, d, now=lambda: NOW)
        finally:
            self.opener = opener

    def test_daily_bars_past_the_cap_write_nothing_and_stop_at_the_crossing_page(self):
        raw = daily_chain(False)
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", past_second_page(raw)):
            with self.assertRaisesRegex(massive.MarketDataError, "pagination of daily bars exceeded"):
                self.run_bars(d, *raw, *daily_chain(True), EMPTY)
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(self.opener.requests), 2)

    def test_a_later_instrument_past_the_cap_leaves_the_earlier_one_unrecorded(self):
        crossing = daily_chain(False, "BBB")
        first = [daily_chain(False)[2], daily_chain(True)[2], EMPTY]
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", past_second_page(crossing)):
            with self.assertRaisesRegex(massive.MarketDataError, "pagination of daily bars exceeded"):
                self.run_bars(d, *first, *crossing, instruments=("AAA", "BBB"))
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(self.opener.requests), 5)

    def test_split_adjusted_bars_past_the_cap_write_nothing_and_stop_at_the_crossing_page(self):
        split_adjusted = daily_chain(True)
        raw = [dict(daily_chain(False)[2])]
        with tempfile.TemporaryDirectory() as d, \
                mock.patch.object(massive, "MAX_PAGED_BYTES", past_second_page(split_adjusted)):
            with self.assertRaisesRegex(massive.MarketDataError, "pagination of daily bars exceeded"):
                self.run_bars(d, dict(raw[0]), *split_adjusted, EMPTY)
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(self.opener.requests), 3)

    def test_raw_and_split_adjusted_bars_each_exactly_at_the_cap_are_accepted(self):
        raw, split_adjusted = daily_chain(False), daily_chain(True)
        cap = max(sum(map(size, raw)), sum(map(size, split_adjusted))) + 100
        pad_to(raw, cap)
        pad_to(split_adjusted, cap)
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", cap):
            self.run_bars(d, *raw, *split_adjusted, EMPTY)
            self.assertEqual(len(os.listdir(d)), 1)
            self.assertEqual(len(self.opener.requests), 7)

    def test_instrument_dividends_past_the_cap_write_nothing_and_stop_at_the_crossing_page(self):
        pages = chain(massive.DIVIDENDS, [dividend(n) for n in range(3)])
        single = daily_chain(False)[2]
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", past_second_page(pages)):
            with self.assertRaisesRegex(massive.MarketDataError, "pagination of dividends exceeded"):
                self.run_bars(d, single, dict(daily_chain(True)[2]), *pages)
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(self.opener.requests), 4)

    def test_a_later_instrument_dividends_past_the_cap_leave_the_earlier_one_unrecorded(self):
        pages = chain(massive.DIVIDENDS, [dividend(n) for n in range(3)])
        first = [daily_chain(False)[2], daily_chain(True)[2], EMPTY]
        later = [daily_chain(False, "BBB")[2], daily_chain(True, "BBB")[2]]
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", past_second_page(pages)):
            with self.assertRaisesRegex(massive.MarketDataError, "pagination of dividends exceeded"):
                self.run_bars(d, *first, *later, *pages, instruments=("AAA", "BBB"))
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(self.opener.requests), 7)

    def test_instrument_dividends_exactly_at_the_cap_are_accepted(self):
        pages = chain(massive.DIVIDENDS, [dividend(n) for n in range(3)])
        # Leave room under the same cap for the combined daily recording (manual, Market data, Recording).
        pad_to(pages, 1024)
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", sum(map(size, pages))):
            self.run_bars(d, daily_chain(False)[2], daily_chain(True)[2], *pages)
            self.assertEqual(len(os.listdir(d)), 1)
            self.assertEqual(len(self.opener.requests), 5)


class ActionWindowCapTest(unittest.TestCase):
    def record(self, d, *answers):
        client, opener, _ = make_client(*answers)
        try:
            history.record_actions(client, DAY, DAY, d, now=lambda: NOW)
        finally:
            self.opener = opener

    def test_splits_past_the_cap_record_nothing_and_never_fetch_dividends(self):
        pages = chain(massive.SPLITS, [split(n) for n in range(3)])
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", past_second_page(pages)):
            with self.assertRaisesRegex(massive.MarketDataError, "pagination of splits exceeded"):
                self.record(d, *pages, EMPTY)
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(self.opener.requests), 2)

    def test_dividends_past_the_cap_record_neither_kind(self):
        pages = chain(massive.DIVIDENDS, [dividend(n) for n in range(3)])
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", past_second_page(pages)):
            with self.assertRaisesRegex(massive.MarketDataError, "pagination of dividends exceeded"):
                self.record(d, EMPTY, *pages)
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(self.opener.requests), 3)

    def test_splits_and_dividends_each_exactly_at_the_cap_are_recorded(self):
        splits = chain(massive.SPLITS, [split(n) for n in range(3)])
        dividends = chain(massive.DIVIDENDS, [dividend(n) for n in range(3)])
        cap = max(sum(map(size, splits)), sum(map(size, dividends))) + 100
        pad_to(splits, cap)
        pad_to(dividends, cap)
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", cap):
            self.record(d, *splits, *dividends)
            self.assertEqual(len(os.listdir(d)), 2)
            self.assertEqual(len(self.opener.requests), 6)


if __name__ == "__main__":
    unittest.main()
