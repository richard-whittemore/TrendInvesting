"""Tests for the sector step refusing a recording on disk whose whole vocabulary is unusable, as the labels
refuse it (ADR 0026 point 8, amendment of 2026-10-18: "a session in which either source that parsed maps none
of its labels"), and for its fetch window checked around every download (docs/manual/market-data.md, "Sector
labels"). Synthetic data only; no network."""
import datetime as dt
import os
import tempfile
import unittest

from marketdata import record, sectors
from marketdata.tests.test_sectors import advancing, iwv_csv, records, screener

D = dt.date
NOW = lambda: dt.datetime(2026, 3, 27, 22, 0, tzinfo=dt.timezone.utc)   # noqa: E731


class UnusableVocabularyTest(unittest.TestCase):
    def test_a_recording_whose_every_sector_is_unknown_is_refused_on_verification(self):
        # The other source's recording is usable, so only the per-source check can catch this one.
        for kind, iwv_rows, nasdaq_rows in (
                ("sectors-iwv", [("A", "Info Tech", "Equity")], [("A", "Energy")]),
                ("sectors-nasdaq", [("A", "Energy", "Equity")], [("A", "Tech"), ("B", "Miscellaneous")])):
            iwv, nasdaq = records(iwv_rows, nasdaq_rows)
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as d:
                paths = {rec["kind"]: record.write(d, rec) for rec in (iwv, nasdaq)}
                with self.assertRaisesRegex(sectors.Unusable, "map onto a Morningstar sector"):
                    sectors.labels(iwv, nasdaq)
                with self.assertRaisesRegex(sectors.RefusedRecording, "map onto a Morningstar sector"):
                    sectors.verify_recording(paths[kind], kind)
                other = "sectors-nasdaq" if kind == "sectors-iwv" else "sectors-iwv"
                sectors.verify_recording(paths[other], other)

    def test_a_recording_with_only_ambiguous_rows_still_verifies(self):
        # As labels() skips it: every row ambiguous leaves no vocabulary to judge.
        iwv, _ = records([("BF.B", "Consumer Staples", "Equity"), ("BFB", "Energy", "Equity")], [])
        with tempfile.TemporaryDirectory() as d:
            sectors.verify_recording(record.write(d, iwv), "sectors-iwv")

    def test_a_download_of_an_unusable_vocabulary_writes_only_the_refusal(self):
        get = advancing([NOW()], dt.timedelta(0), iwv_csv(("A", "Energy", "Equity")), screener(("A", "Tech")))
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaisesRegex(sectors.RefusedRecording, "screener source's sectors map onto"):
                sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
            self.assertEqual(os.listdir(d), ["sector-refusal_2026-03-27.json"])

    def test_an_ishares_download_whose_every_sector_is_unknown_writes_only_the_refusal(self):
        # The screener answers usably, so only the iShares download's own check can refuse this.
        get = advancing([NOW()], dt.timedelta(0), iwv_csv(("A", "Info Tech", "Equity")), screener(("A", "Energy")))
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaisesRegex(sectors.RefusedRecording, "iShares source's sectors map onto"):
                sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
            self.assertEqual(os.listdir(d), ["sector-refusal_2026-03-27.json"])


class PunctuationOnlySymbolTest(unittest.TestCase):
    """A screener symbol with no letter or digit normalises to no ticker, so its sector could satisfy the
    vocabulary check while labelling no stock (docs/manual/market-data.md, "Encoding")."""
    ROWS = [("---", "Energy"), ("B", "Miscellaneous")]

    def test_a_download_is_refused_and_nothing_is_written(self):
        get = advancing([NOW()], dt.timedelta(0), iwv_csv(("A", "Energy", "Equity")), screener(*self.ROWS))
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaisesRegex(sectors.Unusable, "invalid screener row"):
                sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
            self.assertEqual(os.listdir(d), [])

    def test_a_recording_on_disk_is_refused_on_verification_and_replay(self):
        iwv, nasdaq = records([("A", "Energy", "Equity")], self.ROWS)
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, nasdaq)
            with self.assertRaisesRegex(sectors.RefusedRecording, "invalid screener row"):
                sectors.verify_recording(path, "sectors-nasdaq")
            with self.assertRaisesRegex(sectors.Unusable, "invalid screener row"):
                sectors.labels(iwv, nasdaq)


class FetchWindowTest(unittest.TestCase):
    def test_a_first_download_finishing_after_the_window_is_backdated_before_the_next_request(self):
        # 2026-03-27's window ends at 20:00 UTC on 2026-03-30. The iShares file finishes at 20:00:30; the
        # screener would then fail, which must not turn the late file into a source-down warning.
        clock = [dt.datetime(2026, 3, 30, 19, 59, 30, tzinfo=dt.timezone.utc)]
        requests = []

        def get(url):
            requests.append(url)
            if url != sectors.IWV_URL:
                raise sectors.MarketDataError("HTTP 500 from api.nasdaq.com")
            clock[0] += dt.timedelta(minutes=1)
            return iwv_csv(("A", "Energy", "Equity")), url
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaisesRegex(sectors.Backdated, "at or after the next session's close"):
                sectors.record_sectors(d, D(2026, 3, 27), get=get, now=lambda: clock[0])
            self.assertEqual((requests, os.listdir(d)), ([sectors.IWV_URL], []))

    def test_a_download_finishing_after_the_window_is_backdated_even_when_unusable(self):
        # The deadline is checked right after the download, before its body is judged.
        clock = [dt.datetime(2026, 3, 30, 19, 59, 30, tzinfo=dt.timezone.utc)]
        get = advancing(clock, dt.timedelta(minutes=1), "not a holdings file", screener(("A", "Energy")))
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(sectors.Backdated):
                sectors.record_sectors(d, D(2026, 3, 27), get=get, now=lambda: clock[0])

    def test_a_download_that_fails_once_the_window_has_closed_is_backdated(self):
        # A body that cannot be decoded, or a redirect followed at the deadline that then fails, raises
        # inside the getter after the next session's close: still Backdated, never a source down.
        clock = [dt.datetime(2026, 3, 30, 19, 59, 30, tzinfo=dt.timezone.utc)]
        requests = []

        def get(url):
            requests.append(url)
            clock[0] += dt.timedelta(minutes=1)
            raise sectors.MarketDataError("request to www.ishares.com failed: UnicodeDecodeError")
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaisesRegex(sectors.Backdated, "at or after the next session's close"):
                sectors.record_sectors(d, D(2026, 3, 27), get=get, now=lambda: clock[0])
            self.assertEqual((requests, os.listdir(d)), ([sectors.IWV_URL], []))

    def test_a_download_that_fails_inside_the_window_is_still_a_source_down(self):
        def get(url):
            raise sectors.MarketDataError("HTTP 503 from www.ishares.com")
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaisesRegex(sectors.MarketDataError, "HTTP 503") as caught:
                sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
            self.assertNotIsInstance(caught.exception, sectors.Backdated)


if __name__ == "__main__":
    unittest.main()
