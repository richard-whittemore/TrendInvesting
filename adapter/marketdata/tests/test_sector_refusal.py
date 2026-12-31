"""Tests for the data job's sector step refusing a sector recording already on disk: a recording the reader
refuses stops the firing for a person and nothing is published, while a source that is down while a missing
recording is fetched is only a warning (docs/manual/market-data.md, "A job for the IRAs"). Synthetic data only;
no network."""
import datetime as dt
import json
import os
import tempfile
import errno
import unittest
from unittest import mock
from pathlib import Path

from marketdata import massive, record, sectors
from marketdata.tests.test_compact import FakeRanker
from marketdata.tests.test_encode import bars_for, build
from marketdata.tests.test_sectors import screener
from marketdata.tests.test_tidata import after_settle
from marketdata.tests.test_tidata_momentum import FakeMassive, MomentumJob, sector_pages

D = dt.date
DAY = D(2026, 11, 27)


class SectorRefusalTest(unittest.TestCase):
    """The firing for the latest session, 2026-11-27, with that session's sector recordings on disk or not."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.data = Path(self.tmp.name) / "data"
        self.data.mkdir()
        build(str(self.data))
        os.remove(self.data / "grouped_2026-11-27.json")

    def tearDown(self):
        self.tmp.cleanup()

    def job(self, sectors_get=sector_pages):
        return MomentumJob(self.tmp.name, data=self.data, client=FakeMassive({DAY: bars_for(DAY)}),
                           ranker=FakeRanker(), sectors_get=sectors_get)

    def nasdaq_recording(self):
        """A good screener recording of the session, as the job writes it."""
        rows = json.loads(screener(("CCC", "Energy"), ("AAA", "Finance")))["data"]["rows"]
        return record.write(str(self.data), {"kind": "sectors-nasdaq", "source": sectors.NASDAQ_SOURCE,
                                             "session": DAY.isoformat(),
                                             "fetched_at": "2026-11-27T22:05:00Z", "url": sectors.NASDAQ_URL,
                                             "rows": rows})

    def assert_refused(self, path, now=None):
        before = path.read_bytes()
        err = self.assert_firing_refused(path, now)
        self.assertEqual(path.read_bytes(), before)   # the refused file is kept as it is
        return err

    def assert_firing_refused(self, path, now=None):
        get = mock.Mock(wraps=sector_pages)
        job = self.job(sectors_get=get)
        status, out, err = job.main(now or after_settle(DAY), "--backfill-from", "2026-11-23")
        self.assertEqual((status, out), (1, ""), err)
        self.assertIn("ti-data refused: Refused: the sector recording of 2026-11-27 is refused:", err)
        self.assertIn(str(path), err)
        self.assertIn("this stops the job for a person", err)
        self.assertIn("stop every data timer", err)
        self.assertIn("never restore a server snapshot", err)
        self.assertNotIn("were not recorded", err)
        get.assert_not_called()
        self.assertEqual(job.client.calls, [])
        self.assertFalse(job.stream_dir().exists() and any(job.stream_dir().glob("*.jsonl")))
        return err

    def test_a_garbled_existing_recording_refuses_the_firing(self):
        path = self.data / "sectors-iwv_2026-11-27.json"
        path.write_text('{"record": {"kind": "sectors-iwv", "body": "trunc')
        self.assert_refused(path)

    def test_corrupt_recording_refuses_after_the_next_close_before_settlement(self):
        path = self.data / "sectors-nasdaq_2026-11-27.json"
        path.write_text('{"record": {"kind": "sectors-nasdaq", "rows": [')
        self.assertFalse((self.data / "sectors-iwv_2026-11-27.json").exists())
        self.assert_refused(path, now=after_settle(D(2026, 11, 30), minutes=10))

    def test_verified_recordings_publish_after_the_next_close_before_settlement(self):
        sectors.record_sectors(str(self.data), DAY, get=sector_pages, now=lambda: after_settle(DAY))
        get = mock.Mock(wraps=sector_pages)
        job = self.job(sectors_get=get)
        status, _, err = job.main(after_settle(D(2026, 11, 30), minutes=10), "--backfill-from", "2026-11-23")
        self.assertEqual(status, 0, err)
        self.assertTrue(job.path(DAY).exists())
        get.assert_not_called()
        self.assertNotIn("were not recorded", err)

    def test_an_existing_recording_with_a_malformed_token_refuses_the_firing(self):
        path = self.data / "sectors-iwv_2026-11-27.json"
        path.write_text('{"record": NaNa, "sha256": "00"}')
        self.assert_refused(path)

    def test_recursion_during_the_digest_check_refuses_the_firing(self):
        body, url = sector_pages(sectors.IWV_URL)
        path = Path(record.write(str(self.data), {"kind": "sectors-iwv", "source": sectors.IWV_SOURCE,
                                                  "session": DAY.isoformat(), "fetched_at": "2026-11-27T22:05:00Z",
                                                  "url": url, "body": body}))
        canonical = record.canonical

        def too_deep(value):
            if isinstance(value, dict) and value.get("kind") == "sectors-iwv":
                raise RecursionError("maximum recursion depth exceeded")
            return canonical(value)

        with mock.patch.object(record, "canonical", too_deep):
            err = self.assert_refused(path)
        self.assertIn("maximum recursion depth exceeded", err)

    def test_an_existing_screener_recording_with_a_wrong_digest_refuses_the_firing(self):
        path = Path(self.nasdaq_recording())
        doc = json.loads(path.read_text())
        doc["sha256"] = "0" * 64
        path.write_text(json.dumps(doc))
        err = self.assert_refused(path)
        self.assertIn("digest", err)   # the reason, not only the file

    def test_an_existing_recording_whose_lookup_fails_refuses_the_firing(self):
        path = Path(self.nasdaq_recording())
        real = os.lstat

        def failing(p, *a, **k):
            if os.fspath(p) == str(path):
                raise OSError(errno.EIO, "Input/output error", str(p))
            return real(p, *a, **k)
        with mock.patch("os.lstat", failing):
            err = self.assert_refused(path)
        self.assertIn("the sector recording of 2026-11-27 is refused: {} cannot be looked up".format(path), err)

    def test_a_fetcher_raising_corrupt_is_a_source_down_and_only_warns(self):
        def broken(url):
            raise record.Corrupt("a sector source answered with a damaged document")
        job = self.job(sectors_get=broken)
        status, _, err = job.main(after_settle(DAY), "--backfill-from", "2026-11-23")
        self.assertEqual(status, 0, err)
        self.assertIn("the sector labels of 2026-11-27 were not recorded (Corrupt: a sector source answered", err)
        self.assertNotIn("refused", err)

    def test_a_fifo_at_a_recording_path_refuses_the_firing_before_open(self):
        def guarded_open(name, *args, **kwargs):
            if Path(name).is_fifo():
                self.fail("opening the FIFO would block waiting for a writer")
            return open(name, *args, **kwargs)

        for kind in ("sectors-iwv", "sectors-nasdaq"):
            with self.subTest(kind=kind):
                path = self.data / (kind + "_2026-11-27.json")
                os.mkfifo(path)
                try:
                    with mock.patch.object(record, "open", guarded_open, create=True):
                        err = self.assert_firing_refused(path)
                    self.assertIn("{} is not a regular file".format(path), err)
                finally:
                    path.unlink()

    def test_an_existing_recording_that_cannot_be_read_refuses_the_firing(self):
        path = self.data / "sectors-iwv_2026-11-27.json"
        path.mkdir()
        err = self.assert_firing_refused(path)
        self.assertIn("{} is not a regular file".format(path), err)

    def test_a_dangling_symlink_at_a_recording_path_refuses_the_firing(self):
        path = self.data / "sectors-iwv_2026-11-27.json"
        path.symlink_to("missing.json")
        err = self.assert_firing_refused(path)
        self.assertIn("{} cannot be read".format(path), err)
        self.assertEqual(os.readlink(path), "missing.json")

    def test_a_good_existing_recording_publishes_as_before(self):
        self.nasdaq_recording()
        job = self.job()
        status, _, err = job.main(after_settle(DAY), "--backfill-from", "2026-11-23")
        self.assertEqual(status, 0, err)
        self.assertTrue(job.path(DAY).exists())
        self.assertNotIn("were not recorded", err)

    def test_a_download_whose_sectors_all_fail_to_map_refuses_the_firing_despite_older_labels(self):
        # ADR 0026 point 8, amendment of 2026-10-18: a session in which either source that parsed maps none of
        # its labels is refused, even when an earlier session's labels within the look-back could be used.
        earlier = D(2026, 11, 25)
        sectors.record_sectors(str(self.data), earlier, get=sector_pages, now=lambda: after_settle(earlier))

        def renamed(url):
            if url == sectors.IWV_URL:
                return sector_pages(url)
            return screener(("CCC", "Oil"), ("AAA", "Banks")), url
        job = self.job(sectors_get=renamed)
        status, out, err = job.main(after_settle(DAY), "--backfill-from", "2026-11-23")
        self.assertEqual((status, out), (1, ""), err)
        self.assertIn("ti-data refused: Refused: the sector recording of 2026-11-27 is refused:", err)
        self.assertIn("none of the screener source's sectors map onto a Morningstar sector", err)
        self.assertNotIn("were not recorded", err)
        self.assertEqual(sorted(p.name for p in self.data.glob("sectors-*_2026-11-27.json")), [])
        self.assertFalse(job.stream_dir().exists() and any(job.stream_dir().glob("*.jsonl")))

    def test_a_source_down_while_fetching_still_only_warns(self):
        def down(url):
            raise massive.MarketDataError("HTTP 503 from a sector source")
        job = self.job(sectors_get=down)
        status, _, err = job.main(after_settle(DAY), "--backfill-from", "2026-11-23")
        self.assertEqual(status, 0, err)
        self.assertIn("the sector labels of 2026-11-27 were not recorded (MarketDataError: HTTP 503", err)
        self.assertNotIn("refused", err)
        # As before: with no labels within the week, the firing before the last morning one waits for them.
        self.assertIn("the sector labels of 2026-11-27 are not recorded yet", err)


if __name__ == "__main__":
    unittest.main()
