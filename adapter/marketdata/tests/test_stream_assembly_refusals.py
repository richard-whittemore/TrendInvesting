"""Refusals before a stream is published (manual, Market data, "A session the exchange cancels"
and "A job for the IRAs"). Synthetic data only, no network."""
import contextlib
import datetime as dt
import errno
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from marketdata import encode, record, sectors, tidata
from marketdata.tests.test_compact import FakeRanker
from marketdata.tests.test_encode import FIRST, LAST, bars_for, build, stamp
from marketdata.tests.test_sector_refusal import (DAY, FIRING, REFUSAL, changed_pages, fire, morning_job,
                                                    published_sectors, refusal, unavailable, warm_up)
from marketdata.tests.test_tidata import after_settle
from marketdata.tests.test_tidata_momentum import FakeMassive, MomentumJob, sector_pages

NEXT = dt.date(2026, 12, 1)
BACKFILL = ("--backfill-from", FIRST.isoformat())


class ConcurrentRefusalTest(unittest.TestCase):
    """Other instances share the recordings but not the run lock (ADR 0026, note of 2026-12-31)."""

    def job(self, case):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        job = morning_job(tmp.name, unavailable)
        manifest = job.stream_dir() / tidata.MANIFEST
        if case == "wait":
            for p in job.data.glob("sectors-*_2026-11-25.json"):
                p.unlink()
        if case in ("recover", "rebuild", "recheck"):
            write = tidata._write_manifest

            def interrupt(directory, contents, first=False):
                if case == "recover" and not first:
                    raise OSError("stopped after link")
                return write(directory, contents, first)

            with mock.patch.object(tidata, "_write_manifest", interrupt):
                status, _, err = fire(job)
            self.assertEqual(status, int(case == "recover"), err)
            self.assertTrue(job.path(DAY).exists())
            if case == "rebuild":
                manifest.rename(job.root / "saved-manifest")
        return job, manifest

    def assert_stopped(self, result):
        status, out, err = result
        self.assertEqual((status, out), (1, ""), err)
        self.assertIn("ti-data refused: Refused:", err)
        self.assertIn(REFUSAL, err)

    def test_a_refusal_recorded_by_another_job_during_the_firing_stops_at_the_next_check(self):
        for case in ("recover", "rebuild", "recheck", "listing", "wait"):
            with self.subTest(case=case), contextlib.ExitStack() as stack:
                job, _ = self.job(case)
                directory = job.stream_dir()
                before = {p: p.read_bytes() for p in directory.glob("*")}

                def inject():
                    record.write(job.data, refusal())

                if case == "listing":
                    dates = tidata._sector_dates

                    def wrap(*args):
                        labels, check = dates(*args)

                        def listing(files):
                            check(files)
                            inject()

                        return labels, listing

                    stack.enter_context(mock.patch.object(tidata, "_sector_dates", wrap))
                elif case == "wait":
                    until = tidata.quiet_until

                    def waiting(day):
                        inject()
                        return until(day)

                    stack.enter_context(mock.patch.object(tidata, "quiet_until", waiting))
                else:
                    get = job.fx_get

                    def fx_get(url):
                        inject()
                        return get(url)

                    job.fx_get = fx_get
                args = ["--rebuild-manifest"] if case == "rebuild" else []
                with mock.patch.object(encode, "sync_stream", wraps=encode.sync_stream) as sync, \
                        mock.patch.object(tidata, "_write_manifest", wraps=tidata._write_manifest) as write:
                    result = job.main(FIRING.replace(hour=7), *BACKFILL, *args)
                self.assertTrue((job.data / REFUSAL).exists(), result)
                self.assert_stopped(result)
                sync.assert_not_called()
                write.assert_not_called()
                self.assertEqual({p: p.read_bytes() for p in directory.glob("*")}, before)
                if case in ("listing", "wait"):
                    self.assertFalse(directory.exists())

    def test_a_cleared_refusal_missing_from_a_later_listing_stops_publication(self):
        job, manifest = self.job("new")
        warm_up(job)
        before = manifest.read_bytes()
        record.write(job.data, refusal())
        sectors.record_sectors(job.data, DAY, get=changed_pages, now=lambda: FIRING)
        get = job.fx_get

        def lose_evidence(url):
            # The early check saw a cleared refusal. Only older labels remain at assembly.
            for name in (REFUSAL, "sectors-iwv_2026-11-27.json", "sectors-nasdaq_2026-11-27.json"):
                (job.data / name).rename(job.root / name)
            return get(url)

        job.fx_get = lose_evidence
        with mock.patch.object(tidata, "_write_manifest", wraps=tidata._write_manifest) as write:
            result = job.main(FIRING)
        self.assertTrue((job.root / REFUSAL).is_file(), result)
        self.assert_stopped(result)
        self.assertIn("stop every data timer", result[2].splitlines()[-1][:300])
        self.assertIn("bring it to the owner", result[2])
        write.assert_not_called()
        self.assertFalse(job.path(DAY).exists())
        self.assertEqual(manifest.read_bytes(), before)

    def test_a_refusal_during_envelope_consumption_stops_in_the_temporary_file_check(self):
        for first in (True, False):
            for cleared in (False, True):
                with self.subTest(first=first, cleared=cleared):
                    job, manifest = self.job("new")
                    if not first:
                        warm_up(job)
                    write = encode.write_stream
                    before = None
                    reads = 0

                    def assemble(path, envelopes, check, **kwargs):
                        def consume():
                            nonlocal before
                            iterator = iter(envelopes)
                            yield next(iterator)
                            before = manifest.read_bytes()
                            record.write(job.data, refusal())
                            if cleared:
                                sectors.record_sectors(job.data, DAY, get=changed_pages, now=lambda: FIRING)
                            yield from iterator

                        def checked(tmp):
                            nonlocal reads
                            self.assertTrue(os.path.getsize(tmp))
                            with mock.patch.object(sectors, "standing_refusals", wraps=sectors.standing_refusals) as reader:
                                try:
                                    check(tmp)
                                finally:
                                    reads = reader.call_count

                        return write(path, consume(), check=checked, **kwargs)

                    with mock.patch.object(encode, "write_stream", assemble), mock.patch("os.link", wraps=os.link) as link, \
                            mock.patch.object(encode, "sync_stream", wraps=encode.sync_stream) as sync:
                        result = fire(job, FIRING.replace(hour=7))
                    self.assertIsNotNone(before, result)
                    self.assertEqual(reads, 1, "temporary stream check skipped the refusal reader")
                    self.assert_stopped(result)
                    self.assertNotIn(job.path(DAY), [Path(c.args[1]) for c in link.call_args_list])
                    sync.assert_not_called()
                    self.assertFalse(job.path(DAY).exists())
                    self.assertFalse(list(job.stream_dir().glob("*.part")))
                    self.assertEqual(manifest.read_bytes(), before)
                    self.assertEqual(len(json.loads(before)["files"]), 0 if first else 1)
                    self.assertTrue((job.data / "universe_2026-11-27.json").is_file())
                    if cleared:
                        status, _, err = fire(job, FIRING.replace(hour=8))
                        self.assertEqual(status, 0, err)
                        self.assertEqual(published_sectors(job), {"AAA": "Energy", "CCC": "Technology"})

    def test_a_refusal_recorded_between_the_last_check_and_the_link_stops_the_next_firing(self):
        for case in ("link", "recover", "recheck"):
            with self.subTest(case=case):
                job, manifest = self.job(case)
                operation = "link" if case == "link" else "replace"
                commit = getattr(os, operation)
                target = job.path(DAY) if case == "link" else manifest

                def install(src, dst):
                    if Path(dst) == target and not (job.data / REFUSAL).exists():
                        record.write(job.data, refusal())
                    return commit(src, dst)

                with mock.patch.object(os, operation, install):
                    result = fire(job, FIRING.replace(hour=7))
                self.assertTrue((job.data / REFUSAL).is_file(), result)
                self.assertEqual([e["name"] for e in json.loads(manifest.read_bytes())["files"]], [job.path(DAY).name])
                before = job.path(DAY).read_bytes(), manifest.read_bytes()
                with mock.patch.object(encode, "sync_stream", wraps=encode.sync_stream) as sync, \
                        mock.patch.object(tidata, "_write_manifest", wraps=tidata._write_manifest) as write:
                    self.assert_stopped(fire(job, FIRING.replace(hour=8)))
                sync.assert_not_called()
                write.assert_not_called()
                self.assertEqual((job.path(DAY).read_bytes(), manifest.read_bytes()), before)
                if case == "recover":
                    # Recovery committed its rename. The separate requested-file recheck still has to stop.
                    self.assert_stopped(result)
                else:
                    self.assertEqual(result[0], 0, result)

    def test_a_busy_lock_defers_the_refusal_check_until_a_firing_gets_the_lock(self):
        job, _ = self.job("new")
        record.write(job.data, refusal())
        with tidata._instance_lock(job.streams, job.instance), \
                mock.patch.object(sectors, "standing_refusals", wraps=sectors.standing_refusals) as read:
            for hour, expected in ((7, 0), (8, 1)):
                status, out, err = fire(job, FIRING.replace(hour=hour))
                self.assertEqual((status, out), (expected, ""), err)
                self.assertIn("holds its lock", err)
                self.assertIn("has no OnFailure", err)
                self.assertFalse(job.stream_dir().exists())
            read.assert_not_called()
        self.assert_stopped(fire(job, FIRING.replace(hour=8)))
        self.assertFalse(job.stream_dir().exists())


class StreamAssemblyTest(unittest.TestCase):
    def job(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        job = MomentumJob(tmp.name, ranker=FakeRanker(), client=FakeMassive({LAST: bars_for(LAST)}))
        build(str(job.data), sector_session=None)
        return job

    def assert_refused(self, result, reason):
        status, out, err = result
        self.assertEqual((status, out), (1, ""), err)
        self.assertIn("ti-data refused: Refused:", err)
        self.assertIn(reason, err)
        self.assertIn("this stops the job for a person", err)
        self.assertIn("stop every data timer", err)
        self.assertIn("never restore a server snapshot", err)

    def test_lookup_failure_on_a_trailing_cancellation_refuses_before_stepping_back(self):
        for kind in ("grouped", "universe"):
            with self.subTest(kind=kind):
                job = self.job()
                job.client = FakeMassive(empty={LAST})
                path = job.data / (kind + "_2026-11-30.json")
                if kind == "grouped":
                    (job.data / "universe_2026-11-30.json").unlink()
                    record.write(str(job.data), {"kind": kind, "session": str(LAST), "source": "massive",
                                                 "fetched_at": stamp(LAST), "adjusted": False,
                                                 "bars": bars_for(LAST)})
                encode.record_retraction(str(job.data), LAST, "NYSE closed (synthetic)",
                                         recorded_at="2026-11-30T15:00:00Z")
                before = path.read_bytes()
                failed = False

                def transient(lookup):
                    def once(p, *args, **kwargs):
                        nonlocal failed
                        if not failed and p == str(path):
                            failed = True
                            raise OSError(errno.EIO, "Input/output error", p)
                        return lookup(p, *args, **kwargs)
                    return once

                with mock.patch("os.stat", transient(os.stat)), mock.patch("os.lstat", transient(os.lstat)):
                    result = job.main(after_settle(LAST), *BACKFILL)
                self.assertTrue(failed)
                self.assert_refused(result, "{} cannot be looked up".format(path))
                self.assertFalse(job.path(DAY).exists())
                self.assertEqual(job.client.calls, [])
                self.assertEqual(path.read_bytes(), before)

    def catch_up(self, during_ecb):
        job = self.job()
        (job.data / "universe_2026-11-30.json").unlink()
        job.client = FakeMassive({day: bars_for(day) for day in (LAST, NEXT)})
        get = job.fx_get

        def fx_get(url):
            during_ecb(job.data)
            return get(url)

        job.fx_get = fx_get
        return job

    def test_month_end_labels_arriving_during_ecb_supply_the_universe(self):
        def arrive(data):
            sectors.record_sectors(str(data), LAST, get=sector_pages, now=lambda: after_settle(LAST))

        job = self.catch_up(arrive)
        status, _, err = job.main(after_settle(NEXT), *BACKFILL)
        self.assertEqual(status, 0, err)
        snapshots = [e["payload"]["session"] for e in job.envelopes(NEXT)
                     if e["type"] == "market.universe.snapshot"]
        self.assertIn(str(LAST), snapshots)
        manifest = json.loads((job.stream_dir() / tidata.MANIFEST).read_text())
        self.assertNotIn(str(LAST), manifest["files"][0]["without_universe"])

    def test_lone_corrupt_sector_recording_arriving_during_ecb_refuses_publication(self):
        def arrive(data):
            (data / "sectors-iwv_2026-11-30.json").write_text('{"record":')

        job = self.catch_up(arrive)
        result = job.main(after_settle(NEXT), *BACKFILL)
        self.assert_refused(result, "the sector recording of 2026-11-30 is refused")
        self.assertFalse(job.path(NEXT).exists())
        self.assertEqual((job.data / "sectors-iwv_2026-11-30.json").read_text(), '{"record":')

    def test_corrupt_labels_seven_days_before_the_span_stop_before_universe_creation(self):
        job = self.job()
        earlier = FIRST - dt.timedelta(days=7)
        sectors.record_sectors(str(job.data), earlier, get=sector_pages, now=lambda: after_settle(earlier))
        bad = job.data / "sectors-iwv_2026-11-16.json"
        bad.write_text('{"record":')
        result = job.main(after_settle(LAST), *BACKFILL)
        self.assert_refused(result, str(bad))
        self.assertFalse((job.data / "universe_2026-11-23.json").exists())
        self.assertFalse(job.path(LAST).exists())

    def test_damage_older_than_the_label_window_does_not_block_a_new_span(self):
        job = self.job()
        (job.data / "sectors-nasdaq_2026-11-13.json").write_text('{"record":')
        status, _, err = job.main(after_settle(LAST), *BACKFILL)
        self.assertEqual(status, 0, err)

    def test_latest_labels_are_saved_before_an_earlier_recording_refuses_the_firing(self):
        job = self.job()
        sectors.record_sectors(str(job.data), LAST, get=sector_pages, now=lambda: after_settle(LAST))
        (job.data / "sectors-nasdaq_2026-11-30.json").write_text('{"record":')
        job.client = FakeMassive({NEXT: bars_for(NEXT)})
        status, out, err = job.main(after_settle(NEXT), *BACKFILL)
        self.assertEqual((status, out), (1, ""), err)
        self.assertIn("sectors-nasdaq_2026-11-30.json", err)
        self.assertFalse(job.path(NEXT).exists())
        for kind in ("sectors-iwv", "sectors-nasdaq"):
            rec = record.read(str(job.data / (kind + "_2026-12-01.json")))
            self.assertEqual(rec["session"], str(NEXT))

    def test_sector_date_aliases_are_refused_before_recording_a_universe(self):
        for alias in ("20261130", "2026-W49-1", ""):
            with self.subTest(alias=alias):
                job = self.job()
                universe = job.data / "universe_2026-11-30.json"
                universe.unlink()
                sectors.record_sectors(str(job.data), LAST, get=sector_pages, now=lambda: after_settle(LAST))
                name = "sectors-iwv_{}.json".format(alias)
                (job.data / name).write_bytes((job.data / "sectors-iwv_2026-11-30.json").read_bytes())
                result = job.main(after_settle(LAST), *BACKFILL)
                self.assert_refused(result, "invalid sector recording name " + name)
                self.assertFalse(universe.exists())
                self.assertFalse(job.path(LAST).exists())

    def test_an_unreadable_sector_listing_refuses_instead_of_omitting_the_universe(self):
        job = self.job()
        (job.data / "universe_2026-11-30.json").unlink()
        real = tidata._sector_dates

        def listing(*args, **kwargs):
            error = OSError(errno.EIO, "Input/output error", str(job.data))
            with mock.patch("os.scandir", side_effect=error), mock.patch("os.listdir", side_effect=error):
                return real(*args, **kwargs)

        with mock.patch.object(tidata, "_sector_dates", listing):
            result = job.main(tidata.quiet_until(LAST), *BACKFILL)
        self.assert_refused(result, "cannot list sector recordings")
        self.assertFalse(job.path(LAST).exists())

    def test_lookup_errors_cannot_force_a_month_end_omission_after_the_deadline(self):
        for step, kind in (("_has_bars", "grouped"), ("_run_momentum", "universe"),
                           ("_record_universe", "grouped"), ("_without_universe", "universe")):
            with self.subTest(step=step):
                job = self.job()
                universe = job.data / "universe_2026-11-30.json"
                if step == "_record_universe":
                    universe.unlink()
                else:
                    record.write(str(job.data), {"kind": "grouped", "session": str(LAST), "source": "massive",
                                                 "fetched_at": stamp(LAST), "adjusted": False,
                                                 "bars": bars_for(LAST)})
                path = str(job.data / (kind + "_2026-11-30.json"))
                original = getattr(tidata, step)
                failed = False

                def transient(lookup):
                    def once(p, *args, **kwargs):
                        nonlocal failed
                        if not failed and p == path:
                            failed = True
                            raise OSError(errno.EIO, "Input/output error", p) from OSError("disk")
                        return lookup(p, *args, **kwargs)
                    return once

                def inject(*args, **kwargs):
                    with mock.patch("os.stat", transient(os.stat)), mock.patch("os.lstat", transient(os.lstat)):
                        return original(*args, **kwargs)

                with mock.patch.object(tidata, step, inject):
                    result = job.main(tidata.quiet_until(LAST), *BACKFILL)
                self.assertTrue(failed)
                self.assert_refused(result, path + " cannot be looked up")
                self.assertFalse(job.path(LAST).exists())

    def test_labelled_session_cannot_be_omitted_when_its_universe_vanishes(self):
        job = self.job()
        record.write(str(job.data), {"kind": "grouped", "session": str(LAST), "source": "massive",
                                     "fetched_at": stamp(LAST), "adjusted": False, "bars": bars_for(LAST)})
        original = tidata._without_universe

        def disappear(*args, **kwargs):
            (job.data / "universe_2026-11-30.json").unlink()
            return original(*args, **kwargs)

        with mock.patch.object(tidata, "_without_universe", disappear):
            result = job.main(tidata.quiet_until(LAST), *BACKFILL)
        self.assert_refused(result, "universe_2026-11-30.json")
        self.assertFalse(job.path(LAST).exists())

    def test_partial_encoder_listing_cannot_fall_back_to_friday_labels(self):
        job = self.job()
        sectors.record_sectors(str(job.data), DAY, get=sector_pages, now=lambda: after_settle(DAY))
        listing, scan = encode.list_recordings, os.scandir

        def partial(directory):
            with scan(directory) as entries:
                for entry in entries:
                    if not (entry.name.startswith("sectors-") and entry.name.endswith("_2026-11-30.json")):
                        yield entry
            raise OSError(errno.EIO, "interrupted sector scan", directory)

        def interrupted(directory):
            with mock.patch("os.scandir", lambda d: contextlib.closing(partial(d))):
                return listing(directory)

        with mock.patch.object(encode, "list_recordings", interrupted):
            result = job.main(after_settle(LAST), *BACKFILL)
        self.assert_refused(result, "interrupted sector scan")
        self.assertFalse(job.path(LAST).exists())

    def assert_sector_disagreement(self, result):
        self.assert_refused(result, "sector listing")
        line = result[2].splitlines()[-1]
        self.assertTrue(line.startswith("ti-data refused: Refused: this stops the job for a person: "
                                        "write nothing, stop every data timer"), line)
        self.assertLess(line.index("bring it to the owner"), line.index("the encoder's sector listing"))

    def test_sector_listing_change_after_verification_refuses_before_ranking(self):
        for change in ("remove", "replace", "add"):
            with self.subTest(change=change):
                job = self.job()
                if change != "add":
                    sectors.record_sectors(str(job.data), DAY, get=sector_pages, now=lambda: after_settle(DAY))
                newest = job.data / "sectors-iwv_2026-11-30.json"
                listing = encode.list_recordings

                def changed(directory):
                    if change == "remove":
                        # Friday's labels are still valid for Monday: the week's look-back
                        # (docs/manual/market-data.md, "A job for the IRAs", step 5).
                        newest.unlink()
                    elif change == "replace":
                        newest.write_bytes(newest.read_bytes() + b"\n")
                    else:
                        sectors.record_sectors(directory, DAY, get=sector_pages, now=lambda: after_settle(DAY))
                    return listing(directory)

                with mock.patch.object(encode, "list_recordings", changed):
                    result = job.main(after_settle(LAST), *BACKFILL)
                self.assert_sector_disagreement(result)
                self.assertEqual(job.ranker.requests, [])
                self.assertFalse(job.path(LAST).exists())

    def test_sector_identity_belongs_to_the_file_opened_for_verification(self):
        job = self.job()
        newest = job.data / "sectors-iwv_2026-11-30.json"
        other = job.data / "other"

        def swapped(path, *args, **kwargs):
            if path == str(newest):
                other.write_bytes(newest.read_bytes())
                return open(other, *args, **kwargs)
            return open(path, *args, **kwargs)

        with mock.patch.object(sectors, "open", swapped, create=True):
            result = job.main(after_settle(LAST), *BACKFILL)
        self.assert_sector_disagreement(result)
        self.assertEqual(job.ranker.requests, [])
        self.assertFalse(job.path(LAST).exists())

    def test_nasdaq_sector_content_is_read_from_the_file_opened_for_verification(self):
        job = self.job()
        newest = job.data / "sectors-nasdaq_2026-11-30.json"
        other = job.data / "other"

        def swapped(path, *args, **kwargs):
            if path == str(newest):
                # The path keeps the good recording; only the opened file is damaged.
                doc = json.loads(newest.read_bytes())
                doc["sha256"] = "0" * 64
                other.write_text(json.dumps(doc, sort_keys=True, separators=(",", ":")))
                return open(other, *args, **kwargs)
            return open(path, *args, **kwargs)

        with mock.patch.object(sectors, "open", swapped, create=True):
            result = job.main(after_settle(LAST), *BACKFILL)
        self.assert_refused(result, "sha256 digest mismatch")
        self.assertEqual(job.ranker.requests, [])
        self.assertFalse(job.path(LAST).exists())

    def test_unlisted_stream_refuses_a_change_to_verified_sectors_even_for_an_omission(self):
        job = self.job()
        job.streams = job.root / "streams\ncopy"
        (job.data / "universe_2026-11-30.json").unlink()
        job.sectors_get = mock.Mock(side_effect=OSError("source down"))
        status, _, err = job.main(tidata.quiet_until(LAST), *BACKFILL)
        self.assertEqual(status, 0, err)
        manifest = job.stream_dir() / tidata.MANIFEST
        manifest.write_text(json.dumps(dict(json.loads(manifest.read_text()), files=[])))
        sectors.record_sectors(str(job.data), LAST, get=sector_pages, now=lambda: after_settle(LAST))
        listing = encode.list_recordings

        def disappear(directory):
            (job.data / "sectors-iwv_2026-11-30.json").unlink(missing_ok=True)
            return listing(directory)

        with mock.patch.object(encode, "list_recordings", disappear):
            result = job.main(tidata.quiet_until(LAST))
        self.assert_sector_disagreement(result)
        self.assertIn(repr(str(job.path(LAST))), result[2].splitlines()[-1])
        self.assertEqual(json.loads(manifest.read_text())["files"], [])

    def test_universe_arriving_during_actions_refuses_publication(self):
        job = self.job()
        universe = job.data / "universe_2026-11-30.json"
        recording = universe.read_bytes()
        universe.unlink()
        job.sectors_get = mock.Mock(side_effect=OSError("source down"))
        actions = tidata.history.record_actions

        def arrive(*args, **kwargs):
            universe.write_bytes(recording)
            return actions(*args, **kwargs)

        with mock.patch.object(tidata.history, "record_actions", arrive):
            result = job.main(tidata.quiet_until(LAST), *BACKFILL)
        self.assert_refused(result, "without_universe")
        self.assertIn(universe.name, result[2])
        self.assertEqual(universe.read_bytes(), recording)
        self.assertFalse(job.path(LAST).exists())
        self.assertFalse((job.stream_dir() / tidata.MANIFEST).exists())

    def test_disappearing_universe_refuses_before_linking_or_listing_the_stream(self):
        job = self.job()
        (job.data / "universe_2026-11-30.json").unlink()
        listing = encode.list_recordings

        def disappear(directory):
            # The grouped recording survives, so the encoder can still write the session's bars.
            (job.data / "universe_2026-11-30.json").unlink()
            return listing(directory)

        with mock.patch.object(encode, "list_recordings", disappear):
            result = job.main(after_settle(LAST), *BACKFILL)
        self.assert_refused(result, "without_universe")
        self.assertFalse(job.path(LAST).exists())
        self.assertFalse(list(job.stream_dir().glob("*.part")))
        self.assertFalse((job.stream_dir() / tidata.MANIFEST).exists())

    def test_unlisted_stream_still_refuses_a_corrupt_sector_recording_after_settlement_advances(self):
        job = self.job()
        (job.data / "universe_2026-11-30.json").unlink()
        job.sectors_get = mock.Mock(side_effect=OSError("source down"))
        write = tidata._write_manifest

        def stop_after_link(directory, manifest, first=False):
            if not first:
                raise OSError("interrupted manifest update")
            write(directory, manifest, first=True)

        with mock.patch.object(tidata, "_write_manifest", stop_after_link):
            status, _, err = job.main(tidata.quiet_until(LAST), *BACKFILL)
        self.assertEqual(status, 1, err)
        self.assertIn("interrupted manifest update", err)
        path = job.stream_dir() / tidata.MANIFEST
        manifest, stream = path.read_bytes(), job.path(LAST).read_bytes()
        self.assertEqual(json.loads(manifest)["files"], [])

        bad = job.data / "sectors-iwv_2026-11-30.json"
        bad.write_text('{"record":')
        job.sectors_get = sector_pages
        job.client = FakeMassive({NEXT: bars_for(NEXT)})
        for now in (tidata.quiet_until(LAST), after_settle(NEXT)):
            with self.subTest(now=now):
                self.assert_refused(job.main(now), str(bad))
                self.assertEqual(path.read_bytes(), manifest)
                self.assertEqual(job.path(LAST).read_bytes(), stream)
                self.assertFalse(job.path(NEXT).exists())
                self.assertEqual(bad.read_text(), '{"record":')

        # Replay omits this session's universe. A valid grouped recording in the lone sector
        # file must still prevent adoption (manual, Market data, "A job for the IRAs").
        misfiled = (job.data / "grouped_2026-11-30.json").read_bytes()
        bad.write_bytes(misfiled)
        self.assert_refused(job.main(after_settle(NEXT)), str(bad))
        self.assertEqual(path.read_bytes(), manifest)
        self.assertEqual(job.path(LAST).read_bytes(), stream)
        self.assertEqual(bad.read_bytes(), misfiled)
        self.assertFalse(job.path(NEXT).exists())
