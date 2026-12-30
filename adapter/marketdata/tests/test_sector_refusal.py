"""Existing sector recordings and source outages (docs/manual/market-data.md, "A job for the IRAs")."""
import errno
import io
import json
import os
import tempfile
import unittest
from functools import partial
from pathlib import Path
from unittest import mock

from marketdata import __main__ as cli
from marketdata import nyse_calendar, record, sectors, tidata
from marketdata.tests.test_compact import FakeRanker
from marketdata.tests.test_encode import FIRST, LAST, bars_for, build
from marketdata.tests.test_tidata import after_settle
from marketdata.tests.test_tidata_momentum import MomentumJob, assert_stops_for_the_owner

# At 08:15 New York the job may publish without a universe (manual, "A job for the IRAs").
AFTER_CUTOFF = after_settle(LAST, minutes=16 * 60 + 15)
BEFORE_NEXT_SETTLEMENT = after_settle(nyse_calendar.sessions_after(LAST, 1)[0], minutes=15)


class SectorRefusalTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.job = MomentumJob(tmp.name, ranker=FakeRanker(), sectors_get=mock.Mock(side_effect=OSError("source down")))
        self.job.client.bars = {day: bars_for(day) for day in nyse_calendar.sessions(FIRST, LAST)}
        self.iwv = self.job.data / "sectors-iwv_{}.json".format(LAST)
        self.nasdaq = self.job.data / "sectors-nasdaq_{}.json".format(LAST)
        self.manifest = self.job.stream_dir() / "manifest.json"

    def fire(self, now=None):
        return self.job.main(now or after_settle(LAST), "--backfill-from", str(FIRST))

    def assert_stopped(self, reason, now=None):
        self.job.fx_get = mock.Mock(wraps=self.job.fx_get)
        status, out, err = self.fire(now)
        self.assertEqual(status, 1, err)
        self.assertIn("ti-data refused: Refused:", err)
        self.assertIn(reason, err)
        self.assertIn("stops the job for a person", err)
        assert_stops_for_the_owner(self, err)
        self.assertNotIn("were not recorded", err)
        self.assertEqual(out, "")
        self.job.sectors_get.assert_not_called()
        self.job.fx_get.assert_not_called()
        self.assertEqual(self.job.client.calls, [])
        return err

    def assert_unpublished(self, reason, now=None):
        err = self.assert_stopped(reason, now)
        self.assertFalse(self.job.path(LAST).exists())
        self.assertFalse(self.manifest.exists())
        return err

    def assert_refused(self, path, reason, now=None):
        before = path.read_bytes()
        self.assertIn(str(path), self.assert_unpublished(reason, now))
        self.assertEqual(path.read_bytes(), before)

    def test_iwv_recursion_error_stops_publication(self):
        self.iwv.write_text("{}")
        with mock.patch.object(record, "read", side_effect=RecursionError("too deeply nested")):
            self.assert_refused(self.iwv, "too deeply nested", AFTER_CUTOFF)

    def test_screener_type_error_stops_publication(self):
        self.nasdaq.write_text("{}")
        with mock.patch.object(record, "verify", side_effect=TypeError("invalid row type")):
            self.assert_refused(self.nasdaq, "invalid row type", AFTER_CUTOFF)

    def test_lookup_error_is_not_absence(self):
        build(self.job.data)
        lstat = os.lstat

        def lookup(path, *args, **kwargs):
            if path == str(self.iwv):
                raise OSError(errno.EIO, "sector lookup failed")
            return lstat(path, *args, **kwargs)

        with mock.patch.object(os, "lstat", lookup):
            self.assert_refused(self.iwv, "sector lookup failed")

    def test_dangling_link_is_not_absence(self):
        self.iwv.symlink_to("missing")
        err = self.assert_unpublished(os.strerror(errno.ENOENT), AFTER_CUTOFF)
        self.assertIn(str(self.iwv), err)
        self.assertTrue(self.iwv.is_symlink())

    def test_exhausted_already_recorded_retries_stop_publication(self):
        with mock.patch.object(sectors, "record_sectors", side_effect=record.AlreadyRecorded(self.iwv)) as attempt:
            self.assert_unpublished(str(LAST), AFTER_CUTOFF)
        self.assertEqual(attempt.call_count, 3)

    def test_malformed_iwv_between_next_close_and_settlement(self):
        self.iwv.write_text("bad JSON")
        self.assert_refused(self.iwv, "not a complete JSON document", BEFORE_NEXT_SETTLEMENT)

    def test_malformed_screener_recording(self):
        build(self.job.data)
        self.nasdaq.write_text('{"record":{"rows":[?]}}')
        self.assert_refused(self.nasdaq, "not a complete JSON document")

    def test_wrong_digest(self):
        build(self.job.data)
        self.iwv.write_text(self.iwv.read_text().replace("Financials", "Energy"))
        self.assert_refused(self.iwv, "digest")

    def test_whole_reader_refuses_oversized_recording(self):
        """Simulate a reader's byte limit on the small IWV fixture."""
        build(self.job.data)
        read = record.read

        def capped_read(path):
            if Path(path) == self.iwv and self.iwv.stat().st_size > 128:
                raise record.Corrupt("{} exceeds the whole-read limit of 128 bytes".format(path))
            return read(path)

        with mock.patch.object(record, "read", capped_read):
            self.assert_refused(self.iwv, "exceeds the whole-read limit of 128 bytes")

    def test_read_error_on_an_existing_screener_recording(self):
        build(self.job.data)
        with mock.patch.object(record, "verify", side_effect=OSError("disk read failed")):
            self.assert_refused(self.nasdaq, "disk read failed")

    def assert_published(self):
        status, out, err = self.fire()
        self.assertEqual(status, 0, err)
        self.assertEqual(out.strip(), str(self.job.path(LAST)))
        self.assertEqual(json.loads(self.manifest.read_text())["files"][0]["name"], self.job.path(LAST).name)
        self.assertIn("market.universe.snapshot", {e["type"] for e in self.job.envelopes(LAST)})
        return err

    def test_source_down_warns_and_uses_recent_labels(self):
        build(self.job.data, sector_session="2026-11-27")
        err = self.assert_published()
        self.assertIn("the sector labels of {} were not recorded (OSError: source down)".format(LAST), err)

    def test_good_recordings_publish_without_fetching(self):
        build(self.job.data)
        self.assertNotIn("were not recorded", self.assert_published())
        self.job.sectors_get.assert_not_called()

    def test_corrupt_recording_stops_rerun_before_manifest_recovery(self):
        build(self.job.data)
        self.assert_published()
        self.job.client.calls.clear()
        stream = self.job.path(LAST)
        before = stream.read_bytes(), self.manifest.read_bytes()
        self.iwv.write_text("bad JSON")
        with mock.patch.object(tidata, "_published", wraps=tidata._published) as published:
            err = self.assert_stopped("not a complete JSON document", BEFORE_NEXT_SETTLEMENT)
        self.assertIn(str(self.iwv), err)
        published.assert_not_called()
        self.assertEqual((stream.read_bytes(), self.manifest.read_bytes()), before)

    def test_sectors_command_refuses_the_recording(self):
        build(self.job.data)
        self.iwv.write_text("bad JSON")
        record_today = partial(sectors.record_sectors, now=lambda: after_settle(LAST), get=self.job.sectors_get)
        with mock.patch.object(sectors, "record_sectors", record_today), mock.patch("sys.stderr", io.StringIO()) as err:
            status = cli.main(["sectors", "--out", str(self.job.data), "--asof", str(LAST)])
        self.assertEqual(status, 1, err.getvalue())
        self.assertIn("marketdata failed: Corrupt:", err.getvalue())
        self.assertIn(str(self.iwv), err.getvalue())
        self.assertIn("not a complete JSON document", err.getvalue())
        self.assertNotIn("digest", err.getvalue())
        self.job.sectors_get.assert_not_called()
