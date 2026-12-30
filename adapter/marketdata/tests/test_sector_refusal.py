"""Existing sector recordings and source outages (docs/manual/market-data.md, "A job for the IRAs")."""
import datetime as dt
import errno
import http.client
import io
import json
import os
import signal
import tempfile
import unittest
from functools import partial
from pathlib import Path
from unittest import mock

from marketdata import __main__ as cli
from marketdata import encode, nyse_calendar, record, sectors, tidata
from marketdata.tests.test_compact import FakeRanker
from marketdata.tests.test_encode import FIRST, LAST, bars_for, build
from marketdata.tests.test_sectors import records
from marketdata.tests.test_tidata import after_settle
from marketdata.tests.test_tidata_momentum import MomentumJob, assert_stops_for_the_owner, sector_pages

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
        with mock.patch.object(record, "iter_rows", side_effect=TypeError("invalid row type")):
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
        err = self.assert_unpublished("not a regular file", AFTER_CUTOFF)
        self.assertIn(str(self.iwv), err)
        self.assertTrue(self.iwv.is_symlink())

    def test_fifo_refused_even_if_substituted_after_lookup(self):
        def timeout(*args):
            self.fail("blocked opening a sector recording")

        previous = signal.signal(signal.SIGALRM, timeout)
        self.addCleanup(signal.signal, signal.SIGALRM, previous)
        for path in (self.iwv, self.nasdaq):
            for replaced in (False, True):
                with self.subTest(path=path, replaced=replaced):
                    path.touch()
                    regular = path.lstat()
                    path.unlink()
                    os.mkfifo(path)
                    lookup = os.lstat

                    def observed(name, *args, **kwargs):
                        if replaced and name == str(path):
                            return regular
                        return lookup(name, *args, **kwargs)

                    signal.alarm(1)
                    try:
                        with mock.patch.object(os, "lstat", observed):
                            self.assertIn(str(path), self.assert_unpublished("not a regular file"))
                    finally:
                        signal.alarm(0)
                        path.unlink()

    def test_exhausted_already_recorded_retries_stop_publication(self):
        def conflict(data, session, **kwargs):
            if session == LAST:
                raise record.AlreadyRecorded(self.iwv)

        with mock.patch.object(sectors, "record_sectors", side_effect=conflict) as attempt:
            self.assert_unpublished(str(LAST), AFTER_CUTOFF)
        self.assertEqual(sum(call.args[1] == LAST for call in attempt.call_args_list), 3)

    def test_malformed_iwv_between_next_close_and_settlement(self):
        self.iwv.write_text("bad JSON")
        self.assert_refused(self.iwv, "not a complete JSON document", BEFORE_NEXT_SETTLEMENT)

    def test_catch_up_cannot_publish_a_previously_refused_session(self):
        self.iwv.write_text("bad JSON")
        self.assert_refused(self.iwv, "not a complete JSON document", AFTER_CUTOFF)
        following = nyse_calendar.sessions_after(LAST, 1)[0]
        self.job.client.bars[following] = bars_for(following)
        self.job.sectors_get.side_effect = sector_pages
        self.assert_refused(self.iwv, "not a complete JSON document", after_settle(following))
        self.assertFalse(self.job.path(following).exists())

    def test_explicit_historical_session_checks_existing_labels(self):
        self.iwv.write_text("bad JSON")
        following = nyse_calendar.sessions_after(LAST, 1)[0]
        status, _, err = self.job.main(after_settle(following), "--backfill-from", str(FIRST), "--session", str(LAST))
        self.assertEqual(status, 1, err)
        self.assertIn(str(self.iwv), err)
        assert_stops_for_the_owner(self, err)
        self.job.sectors_get.assert_not_called()
        self.assertFalse(self.job.path(LAST).exists())
        self.assertFalse(self.manifest.exists())

    def test_digest_valid_but_unusable_payload_stops_before_fetching_the_other_source(self):
        iwv, nasdaq = records([("AAA", "Energy", "Equity")], [("CCC", "Energy")], session=str(LAST))
        for rec, field, value, reason in ((iwv, "body", None, "no CSV body"), (iwv, "body", "bad CSV", "Ticker"),
                                          (nasdaq, "rows", None, "rows"), (nasdaq, "rows", [], "rows"),
                                          (nasdaq, "rows", [{"symbol": "AAA"}], "sector"),
                                          (nasdaq, "rows", nasdaq["rows"] + [{}], "symbols")):
            with self.subTest(field=field, value=value):
                bad = dict(rec)
                if value is None:
                    del bad[field]
                else:
                    bad[field] = value
                path = Path(record.write(self.job.data, bad))
                try:
                    self.assert_refused(path, reason, AFTER_CUTOFF)
                finally:
                    path.unlink()

    def test_existing_recording_requires_a_fetch_time_inside_its_window(self):
        for rec in records([("AAA", "Energy", "Equity")], [("CCC", "Energy")], session=str(LAST)):
            for stamp, reason in ((None, "fetch time"), ("bad", "fetch time"), ("2026-12-01T21:00:00Z", "outside")):
                with self.subTest(kind=rec["kind"], stamp=stamp):
                    bad = dict(rec, fetched_at=stamp)
                    if stamp is None:
                        del bad["fetched_at"]
                    path = Path(record.write(self.job.data, bad))
                    try:
                        self.assert_refused(path, reason, AFTER_CUTOFF)
                    finally:
                        path.unlink()

    def assert_settlement_refused(self, clock):
        with self.assertRaisesRegex(tidata.Refused, "settled session changed"):
            tidata.run_momentum(str(self.job.data), str(self.job.streams), str(self.job.config), str(self.job.log),
                                "synthetic", clock, tidata.steps.SETTLE, self.job.instance,
                                ranker=self.job.ranker, backfill_from=FIRST, client_factory=lambda key: self.job.client,
                                sectors_get=self.job.sectors_get, fx_get=self.job.fx_get)
        self.job.sectors_get.assert_not_called()
        self.assertFalse(self.job.path(LAST).exists())

    def test_settlement_advances_with_corrupt_recording(self):
        self.iwv.write_text("bad JSON")
        boundary = after_settle(nyse_calendar.sessions_after(LAST, 1)[0], minutes=60)
        before = [boundary - dt.timedelta(seconds=1)]

        def clock():
            return before.pop() if before else boundary + dt.timedelta(seconds=1)

        with mock.patch.object(tidata, "_published", wraps=tidata._published) as published:
            self.assert_settlement_refused(clock)
        published.assert_not_called()
        self.assertFalse(self.manifest.exists())

    def test_settlement_advances_during_stream_check(self):
        build(self.job.data)
        clock = mock.Mock(return_value=BEFORE_NEXT_SETTLEMENT)
        check = tidata._refuse_as_adapter

        def advance(*args):
            check(*args)
            clock.return_value = after_settle(nyse_calendar.sessions_after(LAST, 1)[0])

        with mock.patch.object(tidata, "_refuse_as_adapter", advance):
            self.assert_settlement_refused(clock)

    def test_scan_failure_after_verification_stops_publication(self):
        build(self.job.data)
        (self.job.data / "universe_{}.json".format(LAST)).unlink()
        dates = tidata._sector_dates

        def failed_scan(data):
            with mock.patch.object(os, "scandir", side_effect=OSError(errno.EIO, "sector scan failed")):
                return dates(data)

        with mock.patch.object(sectors, "record_sectors", wraps=sectors.record_sectors) as verify, \
                mock.patch.object(tidata, "_sector_dates", failed_scan):
            status, _, err = self.fire(AFTER_CUTOFF)
        self.assertEqual([call.args[1] for call in verify.call_args_list], nyse_calendar.sessions(FIRST, LAST))
        self.assertEqual([call.kwargs["verify_only"] for call in verify.call_args_list], [True] * 4 + [False])
        self.job.sectors_get.assert_not_called()
        self.assertEqual(status, 1, err)
        self.assertIn("sector scan failed", err)
        self.assertFalse(self.job.path(LAST).exists())
        self.assertFalse(self.manifest.exists())

    def test_encoder_propagates_sector_scan_error(self):
        build(self.job.data)
        with mock.patch.object(os, "scandir", side_effect=OSError(errno.EIO, "sector scan failed")):
            for read in (encode.list_recordings, partial(sectors.latest, kind="sectors-iwv", session=LAST)):
                with self.subTest(read=read), self.assertRaisesRegex(OSError, "sector scan failed"):
                    read(self.job.data)

    def test_lookup_error_cannot_omit_a_universe_after_sector_verification(self):
        build(self.job.data)
        universe = self.job.data / "universe_{}.json".format(LAST)
        without = tidata._without_universe
        lookup = os.lstat

        def denied(path, *args, **kwargs):
            if path == str(universe):
                raise PermissionError("universe lookup failed")
            return lookup(path, *args, **kwargs)

        def check(*args):
            with mock.patch.object(os, "lstat", denied):
                return without(*args)

        with mock.patch.object(tidata, "_without_universe", check):
            status, _, err = self.fire(AFTER_CUTOFF)
        self.assertEqual(status, 1, err)
        self.assertIn(str(universe), err)
        self.assertIn("universe lookup failed", err)
        assert_stops_for_the_owner(self, err)
        self.assertFalse(self.job.path(LAST).exists())
        self.assertFalse(self.manifest.exists())

    def test_grouped_lookup_error_cannot_skip_recording_a_universe(self):
        with mock.patch.object(os, "lstat", side_effect=PermissionError("grouped lookup failed")):
            with self.assertRaises(tidata.Refused) as caught:
                tidata._record_universe(self.job.client, self.job.data, LAST, None, None, None)
        self.assertIn(str(self.job.data / "grouped_{}.json".format(LAST)), str(caught.exception))
        self.assertIn("grouped lookup failed", str(caught.exception))

    def test_noncanonical_sector_sibling_refused_in_every_listing(self):
        build(self.job.data)
        kind = "sectors-iwv"
        for date in ("20261130", "2026-11-30.extra"):
            sibling = self.job.data / "{}_{}.json".format(kind, date)
            sibling.write_bytes(self.iwv.read_bytes())
            for read in (partial(sectors.recording_paths, kind=kind), tidata._sector_dates, encode.list_recordings,
                         partial(sectors.latest, kind=kind, session=LAST),
                         partial(sectors.latest, kind=kind, session=LAST, paths=[self.iwv, sibling]),
                         partial(sectors.latest, kind=kind, session=LAST, paths=[sibling, self.iwv])):
                with self.subTest(date=date, read=read):
                    with self.assertRaises(record.Corrupt) as caught:
                        read(self.job.data)
                    self.assertIn(str(sibling), str(caught.exception))
            sibling.unlink()

    def test_noncanonical_sector_name_stops_the_job_for_the_owner(self):
        build(self.job.data)
        sibling = self.job.data / "sectors-iwv_20261130.json"
        sibling.write_bytes(self.iwv.read_bytes())
        self.assert_refused(sibling, "filename")

    def test_supplied_listing_cannot_choose_between_two_paths_for_one_session(self):
        build(self.job.data)
        other = self.job.root / self.iwv.name
        with self.assertRaisesRegex(record.Corrupt, "duplicate") as caught:
            sectors.latest(self.job.data, "sectors-iwv", LAST, paths=[self.iwv, other])
        self.assertIn(str(other), str(caught.exception))

    def test_malformed_screener_recording(self):
        build(self.job.data)
        self.nasdaq.write_text('{"record":{"rows":[?]}}')
        self.assert_refused(self.nasdaq, "not a complete JSON document")

    def test_wrong_digest(self):
        build(self.job.data)
        self.iwv.write_text(self.iwv.read_text().replace("Financials", "Energy"))
        self.assert_refused(self.iwv, "digest")

    def test_wrong_header_stops_fetch_recovery_and_replay(self):
        pair = records([("AAA", "Energy", "Equity")], [("CCC", "Energy")], session=str(LAST))
        for rec, path in zip(pair, (self.iwv, self.nasdaq)):
            for field, bad in (("kind", "grouped"), ("session", str(FIRST)), ("source", "unknown")):
                with self.subTest(kind=rec["kind"], field=field):
                    Path(record.write(self.job.root, dict(rec, **{field: bad}))).rename(path)
                    with self.subTest("replay"):
                        with self.assertRaisesRegex(record.Corrupt, field) as caught:
                            sectors.latest(self.job.data, rec["kind"], LAST)
                        self.assertIn(str(path), str(caught.exception))
                    with self.subTest("firing"), mock.patch.object(tidata, "_published",
                                                                   wraps=tidata._published) as published:
                        self.assert_refused(path, field)
                        published.assert_not_called()
                    path.unlink()

    def test_missing_recording_after_next_close_is_not_a_source_outage(self):
        status, _, err = self.fire(BEFORE_NEXT_SETTLEMENT)
        self.assertEqual(status, 1, err)
        self.assertIn("Backdated", err)
        self.assertNotIn("were not recorded", err)
        self.job.sectors_get.assert_not_called()
        self.assertFalse(self.manifest.exists())

        # A cancelled session steps back to the last real close, whose delayed
        # file must still be written (manual, "Cancelled sessions, one rule").
        cancelled = nyse_calendar.sessions_after(LAST, 1)[0]
        self.job.client.empty.add(cancelled)
        encode.record_retraction(str(self.job.data), cancelled, "synthetic closure",
                                 recorded_at="2026-12-01T15:00:00Z")
        self.iwv.write_text("bad JSON")
        self.assert_refused(self.iwv, "not a complete JSON document", after_settle(cancelled))
        self.iwv.unlink()
        status, out, err = self.fire(after_settle(cancelled))
        self.assertEqual(status, 0, err)
        self.assertEqual(out.strip(), str(self.job.path(LAST)))
        self.assertNotIn("were not recorded", err)
        self.job.sectors_get.assert_not_called()

    def test_local_install_failure_stops_on_either_source(self):
        build(self.job.data, sector_session="2026-11-27")
        self.job.sectors_get.side_effect = sector_pages
        link = os.link
        for target in (self.iwv, self.nasdaq):
            def install(src, dst):
                if Path(dst) == target:
                    raise OSError(errno.EIO, "sector install failed", dst)
                link(src, dst)

            with self.subTest(target=target), mock.patch.object(os, "link", install):
                status, _, err = self.fire(AFTER_CUTOFF)
                self.assertEqual(status, 1, err)
                self.assertIn("sector install failed", err)
                self.assertNotIn("were not recorded", err)
                self.assertEqual(self.iwv.exists(), target == self.nasdaq)
                self.assertFalse(self.nasdaq.exists())
                self.assertFalse(self.job.path(LAST).exists())
                self.assertFalse(self.manifest.exists())
                self.assertEqual(self.job.client.calls, [])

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
        with mock.patch.object(record, "iter_rows", side_effect=OSError("disk read failed")):
            self.assert_refused(self.nasdaq, "disk read failed")

    def assert_published(self, now=None):
        status, out, err = self.fire(now)
        self.assertEqual(status, 0, err)
        self.assertEqual(out.strip(), str(self.job.path(LAST)))
        entry = json.loads(self.manifest.read_text())["files"][0]
        self.assertEqual(entry["name"], self.job.path(LAST).name)
        self.assertNotIn(str(LAST), entry["without_universe"])
        snapshots = [e["payload"] for e in self.job.envelopes(LAST)
                     if e["type"] == "market.universe.snapshot" and e["payload"]["session"] == str(LAST)]
        self.assertEqual(len(snapshots), 1)
        labels = {r["instrument_id"]: (r["sector"], r["sector_source"]) for r in snapshots[0]["rows"]}
        self.assertEqual(labels["AAA"], ("Technology", sectors.IWV_SOURCE))
        self.assertEqual(labels["CCC"], ("Energy", sectors.NASDAQ_SOURCE))
        return err

    def test_source_down_warns_and_uses_recent_labels(self):
        build(self.job.data, sector_session="2026-11-27")
        err = self.assert_published()
        self.assertIn("the sector labels of {} were not recorded (OSError: source down)".format(LAST), err)

    def test_interrupted_second_download_warns_without_installing_either_source(self):
        build(self.job.data, sector_session="2026-11-27")
        self.job.sectors_get.side_effect = [sector_pages(sectors.IWV_URL), http.client.IncompleteRead(b"")]
        err = self.assert_published()
        self.assertIn("were not recorded (IncompleteRead:", err)
        self.assertFalse(self.iwv.exists())
        self.assertFalse(self.nasdaq.exists())

    def test_good_recordings_publish_without_fetching(self):
        build(self.job.data)
        self.assertNotIn("were not recorded", self.assert_published())
        self.job.sectors_get.assert_not_called()

    def test_verified_pair_after_next_close_needs_no_fetch_window(self):
        build(self.job.data)
        self.assertNotIn("were not recorded", self.assert_published(BEFORE_NEXT_SETTLEMENT))
        self.job.sectors_get.assert_not_called()
        self.assertEqual(sectors.record_sectors(self.job.data, LAST, now=lambda: BEFORE_NEXT_SETTLEMENT,
                                                get=self.job.sectors_get), [])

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
