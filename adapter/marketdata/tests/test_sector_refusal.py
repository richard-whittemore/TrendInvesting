"""Tests for the data job's sector step refusing a sector recording already on disk: a recording the reader
refuses stops the firing for a person and nothing is published, while a source that is down while a missing
recording is fetched is only a warning (docs/manual/market-data.md, "A job for the IRAs"). Synthetic data only;
no network."""
import datetime as dt
import hashlib
import io
import json
import os
import tempfile
import errno
import unittest
import urllib.error
from unittest import mock
from pathlib import Path

from marketdata import __main__, massive, nyse_calendar, record, sectors, tidata
from marketdata.tests.test_compact import FakeRanker
from marketdata.tests.test_encode import bars_for, build
from marketdata.tests.test_sectors import iwv_csv, records, screener
from marketdata.tests.test_tidata import after_settle
from marketdata.tests.test_tidata_momentum import REPO, FakeMassive, MomentumJob, sector_pages

D = dt.date
DAY = D(2026, 11, 27)
FIRING = dt.datetime(2026, 11, 30, 6, 15, tzinfo=nyse_calendar.NEW_YORK)
CLOSE = dt.datetime(2026, 11, 30, 16, tzinfo=nyse_calendar.NEW_YORK)
EARLIER = D(2026, 11, 25)
TUESDAY = FIRING + dt.timedelta(days=1)
REFUSAL = "sector-refusal_2026-11-27.json"
DECISION = "sector-decision_2026-11-27.json"


def renamed_iwv(url):
    return iwv_csv(("AAA", "Énergie", "Equity")), sectors.IWV_URL + "?redirected"


def unavailable(url):
    raise massive.MarketDataError("HTTP 503")


def morning_job(root, get, data=None):
    job = MomentumJob(root, data=data, client=FakeMassive(), ranker=FakeRanker(), sectors_get=get)
    # Preloaded synthetic bars and actions include later sessions. Only the 11-25 labels are available.
    build(str(job.data), sector_session="2026-11-25")
    return job


def long_directory(root):
    """The installed and temporary paths together exceed the journal limit (manual, Market data, Recording)."""
    return Path(root) / ("a" * 220) / ("b" * 220) / "data\ncopy"


def fire(job, when=FIRING):
    return job.main(when, "--backfill-from", "2026-11-23")


def sector_command(job):
    original = sectors.record_sectors

    def download(*args, **kwargs):
        return original(*args, get=job.sectors_get, now=lambda: FIRING, **kwargs)

    with mock.patch.object(sectors, "record_sectors", download), mock.patch("sys.stderr", new_callable=io.StringIO) as err:
        status = __main__.main(["sectors", "--out", str(job.data), "--asof", DAY.isoformat()])
    return status, err.getvalue()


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
        self.assertIn("ti-data refused: Refused: this stops the job for a person: "
                      "write nothing, stop every data timer", err)
        self.assertIn("the sector recording of 2026-11-27 is refused:", err)
        self.assertIn(str(path), err)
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
        self.assertTrue((self.data / REFUSAL).is_file())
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


class DownloadRefusalTest(unittest.TestCase):
    """A parsed source that maps no labels stops the firing (ADR 0026 point 8, 2026-10-18)."""

    def test_sector_command_puts_both_instructions_before_the_escaped_refusal(self):
        for fault in ("none", "write", "cleanup"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, renamed_iwv, data=long_directory(root))
                write = OSError("disk\r\nfull") if fault == "write" else record.write
                remove = OSError(13, "cleanup\nfailed") if fault == "cleanup" else os.remove
                with mock.patch.object(record, "write", side_effect=write), \
                        mock.patch.object(os, "remove", side_effect=remove):
                    status, err = sector_command(job)
                self.assertEqual(status, 1, err)
                self.assertEqual(len(err.splitlines()), 1, err)
                kind = "VocabularyRefusal" if fault == "write" else "RecordedRefusal"
                self.assertTrue(err.startswith("marketdata failed: " + kind + ": stop every data timer; "
                                               "keep the recordings and show the owner the error"), err)
                if fault == "write":
                    self.assertIn(r"the refusal could not be recorded: disk\r\nfull", err)
                else:
                    self.assertIn(r"data\ncopy/" + REFUSAL, err)
                if fault == "cleanup":
                    temporary, = job.data.glob("*.part")
                    self.assertIn(r"data\ncopy/" + temporary.name + r" failed: cleanup\nfailed", err)

    def test_a_refused_vocabulary_is_recorded_before_the_firing_stops(self):
        def renamed_nasdaq(url):
            if url == sectors.IWV_URL:
                return sector_pages(url)
            return screener(("AAA", "Banks"), ("BBB", "Oil")), url

        for case in ("iShares", "screener", "one installed", "command"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as root:
                iwv = case != "screener"
                get = renamed_iwv if iwv else renamed_nasdaq
                job = morning_job(root, get)
                if case == "one installed":
                    rows = json.loads(screener(("CCC", "Energy")))["data"]["rows"]
                    record.write(job.data, {"kind": "sectors-nasdaq", "source": sectors.NASDAQ_SOURCE,
                                            "session": DAY.isoformat(), "url": sectors.NASDAQ_URL,
                                            "fetched_at": "2026-11-27T22:05:00Z", "rows": rows})
                before = {p: p.read_bytes() for p in job.data.iterdir()}
                if case == "command":
                    status, err = sector_command(job)
                else:
                    status, out, err = fire(job)
                    self.assertIn("ti-data refused: Refused:", err)
                    self.assertEqual(out, "")
                    self.assertFalse(job.stream_dir().exists())
                self.assertEqual(status, 1, err)
                self.assertIn(REFUSAL, err)
                self.assertNotIn("nothing was written", err)
                self.assertIn("stop every data timer", err.splitlines()[-1][:300])
                self.assertEqual(set(job.data.iterdir()), set(before) | {job.data / REFUSAL})
                for path, contents in before.items():
                    self.assertEqual(path.read_bytes(), contents)
                text, url = get(sectors.IWV_URL if iwv else sectors.NASDAQ_URL)
                name = "iShares" if iwv else "screener"
                self.assertEqual(record.read(job.data / REFUSAL), {
                    "kind": "sector-refusal", "session": DAY.isoformat(),
                    "source": sectors.IWV_SOURCE if iwv else sectors.NASDAQ_SOURCE,
                    "fetched_at": "2026-11-30T11:15:00Z", "url": url,
                    "body_sha256": hashlib.sha256(text.encode()).hexdigest(),
                    "reason": "none of the {} source's sectors map onto a Morningstar sector".format(name),
                    "sectors": ["Énergie"] if iwv else ["Banks", "Oil"], "sectors_total": 1 if iwv else 2})

    def test_refusal_counts_distinct_unambiguous_names_and_bounds_the_sample(self):
        names = ["B{:03d}".format(n) for n in reversed(range(101))]
        rows = [("T" + name, name, "Equity") for name in names]
        text = iwv_csv(*rows, ("Y", "A" * 101, "Equity"), ("Z", names[0], "Equity"),
                       ("X.X", "Energy", "Equity"), ("XX", "Ambiguous", "Equity"))
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(sectors.RefusedRecording):
                sectors.record_sectors(d, DAY, get=lambda url: (text, url), now=lambda: FIRING)
            evidence = record.read(Path(d) / REFUSAL)
            self.assertEqual(evidence["sectors_total"], 102)
            self.assertEqual(evidence["sectors"], ["A" * 100] + sorted(names)[:99])

    def test_a_refused_download_pages_the_remedy_before_paths_and_held_sessions(self):
        with tempfile.TemporaryDirectory() as root:
            job = morning_job(Path(root) / ("long-path" * 18) / ("long-path" * 18), renamed_iwv)
            status, out, err = fire(job)
            self.assertEqual((status, out), (1, ""), err)
            line = err.splitlines()[-1]
            for remedy in ("stop every data timer", "keep the recordings and show the owner the error",
                           "Retry the download", "ask the owner"):
                self.assertIn(remedy, line[:300])
                self.assertLess(line.index(remedy), line.index("the sectors-iwv download"))
                self.assertLess(line.index(remedy), line.index(REFUSAL))
            self.assertIn(str(job.data / REFUSAL), line)
            self.assertIn(REFUSAL, line[:300])
            self.assertIn("2026-11-30 16:00 New York", line[:300])
            self.assertFalse(job.stream_dir().exists())

    def test_a_newline_in_the_recordings_directory_keeps_the_remedy_and_first_hold_on_one_line(self):
        with tempfile.TemporaryDirectory() as root:
            data = Path(root) / "data\ncopy"
            data.mkdir()
            record.write(data, dict(refusal(), session="2026-11-24", fetched_at="2026-11-24T22:15:00Z"))
            download = tidata._record_sectors(str(data), DAY, renamed_iwv, lambda: FIRING,
                                              tidata.steps.SETTLE, self.fail)
            self.assertEqual(record.read(data / REFUSAL), refusal())
            with self.assertRaises(tidata.Refused) as caught:
                tidata._refuse_standing(str(data), lambda: FIRING, download=download)
            message = str(caught.exception)
            self.assertTrue(message.isprintable(), repr(message))
            self.assertTrue(message.startswith("the sector recording of 2026-11-27 is refused: stop every data timer"))
            first = "every IRA firing is held by sector-refusal_2026-11-24.json (2026-11-25 16:00 New York)"
            self.assertIn(first, message[:300])
            self.assertLess(message.index(first), message.index(r"data\ncopy/" + REFUSAL))

    def test_cleanup_failure_keeps_the_temporary_name_after_a_long_path(self):
        with tempfile.TemporaryDirectory() as root:
            data = long_directory(root)
            data.mkdir(parents=True)
            with mock.patch.object(os, "remove", side_effect=OSError("cleanup")):
                with self.assertRaises(tidata.Refused) as caught:
                    tidata._record_sectors(str(data), DAY, renamed_iwv, lambda: FIRING, tidata.steps.SETTLE, self.fail)
            message = str(caught.exception)
            self.assertTrue(message.isprintable(), repr(message))
            self.assertIn("NotCleanedUp", message)
            temporary, = data.glob("*.part")
            self.assertIn(r"data\ncopy/" + temporary.name, message)

    def test_a_write_error_cannot_split_the_download_refusal(self):
        with tempfile.TemporaryDirectory() as root, mock.patch.object(record, "write", side_effect=OSError("disk\r\nfull")):
            with self.assertRaises(tidata.Refused) as caught:
                tidata._record_sectors(root, DAY, renamed_iwv, lambda: FIRING, tidata.steps.SETTLE, self.fail)
            message = str(caught.exception)
            self.assertTrue(message.isprintable(), repr(message))
            self.assertTrue(message.startswith("the sector recording of 2026-11-27 is refused: stop every data timer"))
            self.assertIn(r"the refusal could not be recorded: disk\r\nfull", message)
            self.assertFalse((Path(root) / REFUSAL).exists())

    def test_a_refused_download_must_confirm_its_own_record_even_if_another_stands(self):
        for case in ("missing", "other standing", "verified pair", "listing error"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, renamed_iwv)
                read = sectors.standing_refusals

                def listing(data, now):
                    self.assertTrue((job.data / REFUSAL).exists())
                    if case == "verified pair":
                        sectors.record_sectors(data, DAY, get=changed_pages, now=now)
                    elif case == "listing error":
                        raise sectors.RefusedRecording("cannot list " + "long-path/" * 40)
                    else:
                        (job.data / REFUSAL).rename(job.root / REFUSAL)
                        if case == "other standing":
                            record.write(data, dict(refusal(), session="2026-11-24", fetched_at="2026-11-24T22:15:00Z"))
                    return read(data, now=now)

                with mock.patch.object(sectors, "standing_refusals", listing):
                    status, out, err = fire(job)
                self.assertEqual((status, out), (1, ""), err)
                self.assertIn("stop every data timer", err.splitlines()[-1][:300])
                self.assertIn("refusal recorded in", err)
                self.assertIn(REFUSAL, err)
                self.assertEqual("missing from a later listing" in err, case in ("missing", "other standing"))
                if case == "other standing":
                    self.assertIn("sector-refusal_2026-11-24.json", err)
                    self.assertIn("2026-11-25 16:00 New York", err)
                self.assertEqual("cannot list" in err, case == "listing error")
                self.assertFalse(job.stream_dir().exists())

    def test_refusal_install_failure_pages_before_publication(self):
        # ADR 0019, Alerting. The failure hook keeps the first 300 characters of the last journal line
        # (internal/report.UnitFailedReason), even for a long filesystem error.
        units = REPO / "deploy/systemd"
        service = (units / "ti-data@.service").read_text().splitlines()
        self.assertIn("OnFailure=ti-unit-failed@%n.service", service)
        self.assertFalse(any(line.startswith("SuccessExitStatus=") for line in service))
        self.assertIn("ti-reporter notify-unit-failed", (units / "ti-unit-failed@.service").read_text())
        with tempfile.TemporaryDirectory() as root:
            job = morning_job(root, renamed_iwv)
            failure = OSError(errno.ENOSPC, "No space left on device", "long-path/" * 30)
            with mock.patch("os.link", side_effect=failure) as link, \
                    mock.patch.object(tidata.encode, "write_stream") as publish, \
                    mock.patch.object(tidata, "_write_manifest") as manifest:
                status, out, err = fire(job)
            self.assertEqual((status, out), (1, ""), err)
            link.assert_called_once()
            self.assertEqual(Path(link.call_args.args[1]), job.data / REFUSAL)
            publish.assert_not_called()
            manifest.assert_not_called()
            self.assertFalse(job.stream_dir().exists())
            reason = err.splitlines()[-1][:300]
            self.assertIn("the refusal could not be recorded", reason)
            self.assertIn("stop every data timer", reason)

    def test_a_refusal_that_cannot_be_recorded_still_stops_the_firing(self):
        for target, method, error in ((record._CANONICAL, "iterencode", TypeError("serialization")),
                                      (tempfile, "mkstemp", OSError("temporary file")),
                                      (record, "_scan", record.Corrupt("validation")),
                                      (os, "fsync", OSError("file sync")), (os, "link", OSError("link"))):
            with self.subTest(method=method), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, renamed_iwv)
                status, _, err = fire(job, after_settle(D(2026, 11, 25)))
                self.assertEqual(status, 0, err)
                manifest = job.stream_dir() / tidata.MANIFEST
                published = manifest.read_bytes()

                # Install the fault only once the instance's own folders are synced.
                def fail_install(url):
                    fault.start()
                    return renamed_iwv(url)
                job.sectors_get = fail_install
                fault = mock.patch.object(target, method, side_effect=error)
                before = set(job.data.iterdir())
                try:
                    status, out, err = fire(job)
                finally:
                    fault.stop()
                self.assertEqual((status, out), (1, ""), err)
                self.assertIn("ti-data refused: Refused:", err)
                self.assertIn("is refused, and the refusal could not be recorded", err)
                self.assertIn(str(error), err)
                self.assertIn("stop every data timer", err)
                self.assertEqual(set(job.data.iterdir()), before)
                self.assertEqual(manifest.read_bytes(), published)
                self.assertFalse(job.path(DAY).exists())
                job.sectors_get = renamed_iwv
                with mock.patch.object(target, method, side_effect=error):
                    status, err = sector_command(job)
                self.assertEqual(status, 1, err)
                self.assertIn("the refusal could not be recorded", err)
                self.assertIn("stop every data timer", err)
                self.assertEqual(set(job.data.iterdir()), before)

    def test_a_fault_building_the_refusal_evidence_still_stops_the_firing(self):
        # A refused vocabulary is never a source down, even when its evidence cannot be built: earlier
        # labels must not publish the firing (ADR 0026 point 8).
        for error in (MemoryError("evidence"), KeyError("evidence")):
            with self.subTest(error=type(error).__name__), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, renamed_iwv)
                before = set(job.data.iterdir())
                with mock.patch.object(sectors._Unmapped, "evidence", side_effect=error), \
                        mock.patch.object(tidata.encode, "write_stream") as publish, \
                        mock.patch.object(tidata, "_write_manifest") as manifest:
                    status, out, err = fire(job)
                self.assertEqual((status, out), (1, ""), err)
                self.assertIn("ti-data refused: Refused:", err)
                self.assertIn("refusal not recorded", err)
                self.assertIn("stop every data timer", err)
                publish.assert_not_called()
                manifest.assert_not_called()
                self.assertFalse(job.stream_dir().exists())
                self.assertEqual(set(job.data.iterdir()), before)

    def test_a_failure_that_is_not_a_vocabulary_refusal_records_no_refusal(self):
        def corrupt(url):
            raise record.Corrupt("fetch failed")

        for error, get in ((sectors.Unusable, lambda url: ("html", url)), (sectors.Backdated, renamed_iwv),
                           (record.Corrupt, corrupt), (massive.MarketDataError, unavailable)):
            with self.subTest(error=error), tempfile.TemporaryDirectory() as d:
                clock = iter([FIRING, FIRING, CLOSE if error is sectors.Backdated else FIRING])
                with self.assertRaises(error) as caught:
                    sectors.record_sectors(d, DAY, get=get, now=lambda: next(clock))
                self.assertIs(type(caught.exception), error)
                self.assertEqual(os.listdir(d), [])
                self.assertEqual(sectors.standing_refusals(d), (set(), set()))

    def test_a_lost_refusal_is_found_again_only_from_the_same_bad_vocabulary(self):
        for loss in ("kill before link", "failed install", "lost unsynced name"):
            for get in (renamed_iwv, unavailable):
                with self.subTest(loss=loss, get=get), tempfile.TemporaryDirectory() as root:
                    job = morning_job(root, get)
                    if loss == "failed install":
                        job.sectors_get = renamed_iwv
                        with mock.patch("os.link", side_effect=OSError("link failed")):
                            status, _, err = fire(job)
                        self.assertEqual(status, 1, err)
                        self.assertIn("could not be recorded", err)
                        job.sectors_get = get
                    elif loss == "kill before link":
                        # Leave the temporary file as it was at the commit point (ADR 0018).
                        with mock.patch("os.link", side_effect=KeyboardInterrupt), mock.patch.object(record, "remove_temporary"):
                            with self.assertRaises(KeyboardInterrupt):
                                sectors.record_sectors(job.data, DAY, get=renamed_iwv, now=lambda: FIRING)
                        self.assertEqual(record.read(next(job.data.glob("*.part"))), refusal())
                    # Losing the unsynced name leaves just the original recordings on restart.
                    self.assertEqual(sectors.standing_refusals(job.data), (set(), set()))
                    status, _, err = fire(job, FIRING.replace(hour=7))
                    if get is renamed_iwv:
                        self.assertEqual(status, 1, err)
                        self.assertEqual(sectors.standing_refusals(job.data), ({REFUSAL}, {REFUSAL}))
                        self.assertFalse(job.stream_dir().exists())
                    else:
                        self.assertEqual(status, 0, err)
                        self.assertTrue(job.path(DAY).is_file())
                        self.assertTrue((job.data / "universe_2026-11-27.json").is_file())
                        self.assertEqual(sectors.standing_refusals(job.data), (set(), set()))

    def test_a_refusal_whose_directory_sync_or_cleanup_fails_stops_and_the_next_firing_finds_it(self):
        for failure in ("NotDurable", "NotCleanedUp", "surviving name"):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, renamed_iwv)
                sync = record._sync_dir

                def fail_sync(path):
                    if Path(path) == job.data:
                        raise OSError("sync failed")
                    return sync(path)

                with mock.patch.object(record, "_sync_dir", fail_sync if failure == "NotDurable" else sync), \
                        mock.patch.object(os, "remove", side_effect=OSError("cleanup") if failure == "NotCleanedUp"
                                          else os.remove):
                    status, _, err = fire(job)
                self.assertEqual(status, 1, err)
                page = err.splitlines()[-1]
                self.assertIn("stop every data timer", page[:300])
                self.assertIn(refusal()["reason"], page if failure == "surviving name" else page[:300])
                if failure != "surviving name":
                    self.assertIn(failure, err)
                self.assertIn(REFUSAL, err)
                if failure == "NotCleanedUp":
                    self.assertIn(str(next(job.data.glob("*.part"))), err)
                self.assertFalse(job.stream_dir().exists())
                before = (job.data / REFUSAL).read_bytes()
                with self.assertRaisesRegex(massive.MarketDataError, "503"):
                    sectors.record_sectors(job.data, DAY, get=unavailable, now=lambda: FIRING.replace(hour=7))
                self.assertEqual(sectors.standing_refusals(job.data), ({REFUSAL}, {REFUSAL}))
                self.assertEqual((job.data / REFUSAL).read_bytes(), before)


def refusal():
    text, url = renamed_iwv(sectors.IWV_URL)
    return {"kind": "sector-refusal", "session": DAY.isoformat(), "source": sectors.IWV_SOURCE,
            "fetched_at": "2026-11-30T11:15:00Z", "url": url,
            "body_sha256": hashlib.sha256(text.encode()).hexdigest(),
            "reason": "none of the iShares source's sectors map onto a Morningstar sector",
            "sectors": ["Énergie"], "sectors_total": 1}


def document(rec):
    return {"record": rec, "sha256": hashlib.sha256(record.canonical(rec).encode()).hexdigest()}


def decision():
    return {"kind": "sector-decision", "session": DAY.isoformat(), "decision": "earlier-labels",
            "decided_at": "2026-11-30T21:00:00Z", "reason": "checked the earlier labels",
            "refusal_sha256": document(refusal())["sha256"]}


def changed_pages(url):
    if url == sectors.IWV_URL:
        return iwv_csv(("AAA", "Energy", "Equity")), url
    return screener(("CCC", "Technology")), url


def published_sectors(job):
    snapshot = next(e["payload"] for e in job.envelopes(DAY)
                    if e["type"] == "market.universe.snapshot" and e["payload"]["session"] == str(DAY))
    return {row["instrument_id"]: row["sector"] for row in snapshot["rows"] if row["instrument_id"] in ("AAA", "CCC")}


def warm_up(job):
    status, _, err = fire(job, after_settle(EARLIER))
    if status or not job.path(EARLIER).exists():
        raise AssertionError(err)
    return job.stream_dir() / tidata.MANIFEST


class RefusalPublicationTest(unittest.TestCase):
    """A standing refusal holds both IRA jobs, including older sessions (ADR 0026, note of 2026-12-31)."""

    def assert_blocked(self, job, when, *args, own_refusal=False):
        directory = job.stream_dir()
        before = {p: p.read_bytes() for p in directory.glob("*")}
        evidence = (job.data / REFUSAL).read_bytes()
        with mock.patch.object(tidata.steps, "run_fx", wraps=tidata.steps.run_fx) as fx, \
                mock.patch.object(tidata.encode, "sync_stream", wraps=tidata.encode.sync_stream) as sync, \
                mock.patch.object(tidata, "_write_manifest", wraps=tidata._write_manifest) as write:
            status, out, err = job.main(when, "--backfill-from", "2026-11-23", *args)
        self.assertEqual((status, out), (1, ""), err)
        self.assertIn("ti-data refused: Refused:", err)
        for text in ("every IRA firing", "both", "owner"):
            self.assertIn(text, err)
        page = err.splitlines()[-1][:300]
        self.assertIn(REFUSAL, page)
        self.assertIn("2026-11-30 16:00 New York", page)
        if own_refusal:
            self.assertIn("stop every data timer", page)
        else:
            self.assertNotIn("stop every data timer", err)
        fx.assert_not_called()
        sync.assert_not_called()
        write.assert_not_called()
        self.assertEqual({p: p.read_bytes() for p in directory.glob("*")}, before)
        if not before:
            self.assertFalse(directory.exists())
        self.assertEqual((job.data / REFUSAL).read_bytes(), evidence)
        return err

    def test_a_refused_session_then_a_failed_download_stays_refused(self):
        def offline(url):
            raise urllib.error.URLError("offline")

        def oversized(url):
            return massive.read_bounded(io.BytesIO(b"xx"), "sector source", 1, 60), url

        for failure, get in (("503", unavailable), ("URLError", offline), ("exceeded byte limit", oversized),
                             ("Unusable", lambda url: ("html", url)), ("already stands", renamed_iwv)):
            for labels in ("2026-11-25", "2026-11-20", "2026-11-19", "one", None):
                for hour in (7, 8):
                    with self.subTest(failure=failure, labels=labels, hour=hour), tempfile.TemporaryDirectory() as root:
                        job = MomentumJob(root, ranker=FakeRanker(), sectors_get=renamed_iwv)
                        build(str(job.data), sector_session=None if labels == "one" else labels)
                        if labels == "one":
                            record.write(job.data, records([("AAA", "Energy", "Equity")], [], str(EARLIER))[0])
                        self.assertEqual(fire(job)[0], 1)
                        before = set(job.data.iterdir())
                        job.sectors_get = get
                        err = self.assert_blocked(job, FIRING.replace(hour=hour), own_refusal=get is renamed_iwv)
                        self.assertIn(failure, err)
                        self.assertEqual(set(job.data.iterdir()), before)

    def test_many_standing_refusals_keep_the_earliest_deadline_and_recovery_on_the_page(self):
        for first, deadline in ((D(2026, 11, 23), "2026-11-24 16:00 New York"),
                                (D(2026, 8, 3), "2026-08-04 16:00 New York")):
            days = nyse_calendar.sessions(first, DAY)
            with self.subTest(holds=len(days)), tempfile.TemporaryDirectory() as root:
                job = MomentumJob(root, ranker=FakeRanker(), sectors_get=unavailable)
                build(str(job.data), sector_session=None)
                for day in reversed(days):
                    stamp = sectors.utc_stamp(after_settle(day))
                    record.write(job.data, dict(refusal(), session=str(day), fetched_at=stamp))
                status, out, err = fire(job)
                self.assertEqual((status, out), (1, ""), err)
                line = err.splitlines()[-1]
                page = line[:300]
                self.assertIn("sector-refusal_{}.json".format(first), page)
                self.assertIn(deadline, page)
                self.assertIn("Retry the download before the close shown or ask the owner", page)
                self.assertNotIn("stop every data timer", line)
                self.assertEqual(line.count("sector-refusal_"), len(days))
                self.assertIn(REFUSAL + " (2026-11-30 16:00 New York)", line)
                self.assertFalse(job.stream_dir().exists())

    def test_a_refused_session_then_a_good_download_publishes_from_the_good_one(self):
        for partial in (False, True):
            with self.subTest(partial=partial), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, renamed_iwv)
                if partial:
                    record.write(job.data, records([], [("CCC", "Technology")], str(DAY))[1])
                self.assertEqual(fire(job)[0], 1)
                before = {p: p.read_bytes() for p in job.data.iterdir()}
                job.sectors_get = changed_pages
                with mock.patch.object(sectors, "standing_refusals", wraps=sectors.standing_refusals) as read:
                    status, _, err = fire(job, FIRING.replace(hour=7))
                self.assertEqual(status, 0, err)
                self.assertEqual(published_sectors(job), {"AAA": "Energy", "CCC": "Technology"})
                for p, raw in before.items():
                    self.assertEqual(p.read_bytes(), raw)
                read.assert_called()

    def test_a_refused_first_warm_up_needs_the_original_backfill_command(self):
        for empty_manifest in (False, True):
            with self.subTest(empty_manifest=empty_manifest), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, unavailable if empty_manifest else renamed_iwv)
                manifest = job.stream_dir() / tidata.MANIFEST
                write = tidata._write_manifest

                def after_first(directory, contents, first=False):
                    write(directory, contents, first)
                    if first:
                        record.write(job.data, refusal())

                with mock.patch.object(tidata, "_write_manifest", after_first):
                    status, _, err = fire(job)
                self.assertEqual(status, 1, err)
                self.assertIn(REFUSAL, err)
                self.assertEqual(manifest.exists(), empty_manifest)
                if empty_manifest:
                    self.assertEqual(json.loads(manifest.read_bytes())["files"], [])
                evidence = (job.data / REFUSAL).read_bytes()

                # The service has no --backfill-from, even if the first manifest survived.
                job.sectors_get = mock.Mock(wraps=changed_pages)
                status, out, err = job.main(FIRING.replace(hour=7))
                self.assertEqual((status, out), (1, ""), err)
                self.assertIn("has no stream yet", err)
                self.assertIn("--backfill-from", err)
                job.sectors_get.assert_not_called()
                self.assertFalse(job.path(DAY).exists())

                status, _, err = fire(job, FIRING.replace(hour=8))
                self.assertEqual(status, 0, err)
                self.assertEqual(json.loads(manifest.read_bytes())["base"], "2026-11-23")
                self.assertEqual(published_sectors(job), {"AAA": "Energy", "CCC": "Technology"})
                self.assertEqual((job.data / REFUSAL).read_bytes(), evidence)

        manual = (REPO / "docs/manual/market-data.md").read_text()
        retry = manual.split("**Before the close shown**", 1)[1].split("**At or after that close**", 1)[0]
        self.assertIn("warm-up", retry)
        self.assertIn("--backfill-from", retry)

    def test_sector_recovery_restarts_only_the_stopped_timers_after_clearance(self):
        manual = (REPO / "docs/manual/market-data.md").read_text()
        recovery = manual.split("**“every IRA firing is held”**", 1)[1].split("**“sector refusal missing", 1)[0]
        recovery = " ".join(recovery.split())
        retry, _, after = recovery.partition("**At or after that close**")
        with self.subTest(step="alert"):
            for text in ("Pushover", "full private alert", "earliest deadline", "service journal"):
                self.assertIn(text, retry)
        with self.subTest(step="shutdown"):
            for text in ("sudo systemctl disable --now NAME", "after any reboot", "provision.sh",
                         "running jobs", "newly published files"):
                self.assertIn(text, retry)
        with self.subTest(step="retry"):
            self.assertIn("sudo systemctl start ti-data@trad-ira", retry)
            self.assertNotIn("let the next firing retry if the timer is running", retry)
        with self.subTest(step="restart"):
            before, start, checks = after.partition("sudo systemctl start NAME")
            self.assertTrue(start, "no command to restart the stopped data timers")
            self.assertIn("every hold is clear", before)
            self.assertIn("sudo systemctl enable NAME", before)
            self.assertIn("previously enabled", before)
            self.assertIn("previously active", before)
            self.assertIn("systemctl list-timers NAME", checks)

    def test_a_catch_up_after_the_next_session_settles_stops_while_the_refusal_stands(self):
        with tempfile.TemporaryDirectory() as root:
            job = MomentumJob(root, ranker=FakeRanker(), client=FakeMassive({d: bars_for(d) for d in (DAY, CLOSE.date())}))
            build(str(job.data), sector_session=None, splits_windows=())
            # Start with only the bars available on Wednesday evening.
            for name in ("grouped_2026-11-27.json", "universe_2026-11-30.json", "dividends_2026-11-01_2026-11-30.json"):
                (job.data / name).unlink()
            self.assertEqual(sorted(os.listdir(job.data)), ["grouped_2026-11-23.json", "grouped_2026-11-24.json",
                                                            "grouped_2026-11-25.json"])
            manifest = warm_up(job)
            baseline = manifest.read_bytes()
            self.assertEqual(json.loads(baseline)["files"][0]["first"], "2026-11-23")
            job.sectors_get = renamed_iwv
            self.assertEqual(job.main(FIRING)[0], 1)
            job.sectors_get = changed_pages
            self.assert_blocked(job, TUESDAY)
            for kind in ("sectors-iwv", "sectors-nasdaq"):
                sectors.verify_recording(job.data / (kind + "_2026-11-30.json"), kind)
            self.assertEqual(manifest.read_bytes(), baseline)
            self.assertEqual(list(job.stream_dir().glob("*.jsonl")), [job.path(EARLIER)])

    def test_published_replay_escapes_the_stream_and_bad_sector_name_after_the_remedy(self):
        with tempfile.TemporaryDirectory() as root:
            job = morning_job(root, sector_pages)
            job.streams = Path(root) / "streams\ncopy"
            manifest = warm_up(job)
            stream = job.path(EARLIER)
            before = stream.read_bytes(), manifest.read_bytes()
            (job.data / "sectors-iwv_2026-11-25\ncopy.json").write_text("{}")

            status, out, err = job.main(FIRING, "--session", str(EARLIER))
            self.assertEqual((status, out), (1, ""), err)
            line = err.splitlines()[-1]
            self.assertTrue(line.startswith("ti-data refused: Refused: this stops the job for a person: "
                                            "write nothing, stop every data timer"), err)
            self.assertTrue(line.isprintable(), repr(line))
            self.assertLess(line.index("bring it to the owner"), line.index(repr(str(stream))))
            self.assertIn(r"invalid sector recording name sectors-iwv_2026-11-25\ncopy.json", line)
            self.assertEqual((stream.read_bytes(), manifest.read_bytes()), before)

    def test_published_replay_keeps_missing_iwv_or_body_on_one_line(self):
        for fault in ("missing recording", "missing body"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, sector_pages)
                job.streams = Path(root) / "streams\ncopy"
                manifest = warm_up(job)
                stream = job.path(EARLIER)
                before = stream.read_bytes(), manifest.read_bytes()
                path = job.data / "sectors-iwv_2026-11-25.json"
                if fault == "missing recording":
                    path.unlink()
                else:
                    rec = json.loads(path.read_bytes())["record"]
                    del rec["body"]
                    path.write_text(json.dumps(document(rec)))

                status, out, err = job.main(FIRING, "--session", str(EARLIER))
                self.assertEqual((status, out), (1, ""), err)
                line = err.splitlines()[-1]
                self.assertTrue(line.isprintable(), repr(line))
                self.assertIn("the run's file " + repr(str(stream)), line)
                self.assertIn("cannot be encoded again from its recordings", line)
                self.assertIn("this stops the job for a person", line)
                self.assertEqual((stream.read_bytes(), manifest.read_bytes()), before)

    def test_published_replay_stops_for_the_owner_on_bad_screener_or_holdings(self):
        for fault, reason in (("digest", "sha256 digest mismatch"), ("time", "has fetch time"),
                              ("layout", "not an iShares holdings file")):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, sector_pages, data=Path(root) / "data\ncopy")
                job.streams = Path(root) / "streams\ncopy"
                warm_up(job)
                kind = "sectors-nasdaq" if fault == "digest" else "sectors-iwv"
                path = job.data / "{}_2026-11-25.json".format(kind)
                doc = json.loads(path.read_bytes())
                if fault == "digest":
                    doc["sha256"] = "0" * 64
                else:
                    doc["record"].update({"fetched_at": "bad\ntime"} if fault == "time" else {"body": "bad\nlayout"})
                    doc["sha256"] = hashlib.sha256(record.canonical(doc["record"]).encode()).hexdigest()
                path.write_text(json.dumps(doc))
                status, out, err = job.main(FIRING, "--session", str(EARLIER))
                self.assertEqual((status, out), (1, ""), err)
                line = err.splitlines()[-1]
                self.assertTrue(line.startswith("ti-data refused: Refused: this stops the job for a person: "
                                                "write nothing, stop every data timer"), err)
                self.assertLess(line.index("bring it to the owner"), line.index(repr(str(job.path(EARLIER)))))
                self.assertIn(reason, line)

    def test_every_replay_and_recovery_path_stops_while_a_refusal_stands(self):
        for case in ("multi", "older only", "unlisted", "rebuild", "split", "reencode", "recheck", "partial", "new"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, unavailable)
                if case not in ("multi", "new"):
                    manifest = warm_up(job)
                if case not in ("older only", "new"):
                    write = OSError("stopped") if case == "unlisted" else tidata._write_manifest
                    with mock.patch.object(tidata, "_write_manifest", side_effect=write):
                        status, _, err = fire(job)
                    self.assertEqual(status, int(case == "unlisted"), err)
                    self.assertTrue(job.path(DAY).exists())
                args = []
                if case in ("multi", "older only", "split", "reencode", "partial"):
                    args.extend(["--session", str(EARLIER)])
                if case == "rebuild":
                    manifest.rename(job.root / "saved-manifest")
                    args.append("--rebuild-manifest")
                if case in ("split", "reencode", "partial"):
                    split = {"id": "S2", "ticker": "AAA", "execution_date": str(DAY), "split_from": 1, "split_to": 2}
                    record.write(job.data, {"kind": "splits", "source": "massive", "from": str(DAY), "session": str(DAY),
                                            "fetched_at": "2026-11-30T11:30:00Z", "rows": [split]})
                    listed = json.loads(manifest.read_bytes())
                    self.assertEqual(listed["files"][-1]["name"], job.path(DAY).name)
                    self.assertNotEqual(tidata._action_set(job.data), listed["actions"])
                if case == "reencode":
                    args.append("--reencode-all")
                record.write(job.data, refusal())
                glob = tidata.glob.glob

                def listing(pattern):
                    if case == "partial" and pattern.endswith(".jsonl"):
                        return [str(job.path(EARLIER))]
                    return glob(pattern)

                with mock.patch.object(tidata.glob, "glob", listing):
                    self.assert_blocked(job, FIRING.replace(hour=7), *args)

    def test_a_refusal_found_after_publication_clears_only_into_the_existing_replay_check(self):
        for case in ("503", "same", "different", "omitted", "decision"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, unavailable)
                when = FIRING
                if case == "omitted":
                    when = FIRING.replace(hour=8)
                    for p in job.data.glob("sectors-*_2026-11-25.json"):
                        p.unlink()
                status, _, err = fire(job, when)
                self.assertEqual(status, 0, err)
                path = job.path(DAY)
                before = path.read_bytes()
                manifest = job.stream_dir() / tidata.MANIFEST
                original = manifest.read_bytes()
                if case == "omitted":
                    self.assertIn(str(DAY), json.loads(original)["files"][0]["without_universe"])
                    other = MomentumJob(job.root, data=job.data, instance="roth-ira", ranker=FakeRanker(),
                                        sectors_get=renamed_iwv)
                    status, _, err = fire(other, when.replace(minute=30))
                else:
                    self.assertEqual(published_sectors(job), {"AAA": "Technology", "CCC": "Energy"})
                    job.sectors_get = renamed_iwv
                    status, _, err = job.main(FIRING.replace(hour=7))
                self.assertEqual(status, 1, err)
                self.assertIn(REFUSAL, err)
                self.assertEqual(manifest.read_bytes(), original)
                job.sectors_get = unavailable
                if case == "503":
                    self.assert_blocked(job, FIRING.replace(hour=8))
                    continue
                if case == "decision":
                    digest = json.loads((job.data / REFUSAL).read_bytes())["sha256"]
                    record.write(job.data, dict(decision(), refusal_sha256=digest))
                    when = after_settle(CLOSE.date())
                else:
                    job.sectors_get = sector_pages if case == "same" else changed_pages
                    when = FIRING.replace(hour=9)
                with mock.patch.object(sectors, "standing_refusals", wraps=sectors.standing_refusals) as read, \
                        mock.patch.object(tidata, "_verify_momentum", wraps=tidata._verify_momentum) as replay:
                    status, _, err = job.main(when, "--session", str(DAY))
                self.assertEqual(status, int(case == "different"), err)
                if case == "different":
                    self.assertIn("differs", err)
                    self.assertEqual(manifest.read_bytes(), original)
                if case == "decision":
                    job.sectors_get = sector_pages
                    status, _, err = job.main(TUESDAY)
                    self.assertEqual(status, 0, err)
                    self.assertTrue(job.path(CLOSE.date()).exists())
                self.assertEqual(path.read_bytes(), before)
                replay.assert_called()
                read.assert_called()

    def test_a_newline_in_an_evidence_name_cannot_displace_the_timer_stop(self):
        for get in (unavailable, renamed_iwv):
            with self.subTest(download=get.__name__), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, get)
                malformed = job.data / (DECISION + "\ncopy.json")
                malformed.write_text("{}")
                status, out, err = fire(job)
                self.assertEqual((status, out), (1, ""), err)
                line = err.splitlines()[-1]
                self.assertIn("stop every data timer", line[:300])
                self.assertLess(line.index("stop every data timer"), line.index("invalid sector recording name"))
                self.assertIn(DECISION + r"\ncopy.json", line)
                self.assertEqual(malformed.read_text(), "{}")
                self.assertEqual((job.data / REFUSAL).exists(), get is renamed_iwv)
                self.assertFalse(job.stream_dir().exists())

    def test_decision_errors_cannot_displace_the_timer_stop(self):
        for case, get in (("standing", unavailable), ("new refusal", renamed_iwv), ("repeat", renamed_iwv)):
            for suffix in ("\ncopy", "\r\ncopy" + "x" * 4096):
                with self.subTest(case=case, length=len(suffix)), tempfile.TemporaryDirectory() as root:
                    job = morning_job(root, get)
                    if case != "new refusal":
                        record.write(job.data, refusal())
                    bad = decision()
                    bad["decided_at"] += suffix
                    record.write(job.data, bad)
                    status, out, err = fire(job)
                    self.assertEqual((status, out), (1, ""), err)
                    line = err.splitlines()[-1]
                    self.assertIn("stop every data timer", line[:300])
                    self.assertLess(line.index("stop every data timer"), line.index(DECISION))
                    self.assertIn(r"\ncopy", line)
                    self.assertNotIn("x" * 1024, line)
                    self.assertEqual(record.read(job.data / DECISION), bad)
                    self.assertFalse(job.stream_dir().exists())

    def test_bad_evidence_stops_before_ecb_even_on_an_older_session(self):
        for name in (REFUSAL, DECISION):
            with self.subTest(name=name), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, unavailable)
                (job.data / name).write_text("{")
                with mock.patch.object(tidata.steps, "run_fx") as fx:
                    status, out, err = job.main(FIRING, "--backfill-from", "2026-11-23", "--session", str(EARLIER))
                self.assertEqual((status, out), (1, ""), err)
                self.assertIn("ti-data refused: Refused:", err)
                self.assertIn(name, err)
                fx.assert_not_called()


class SectorJournalTest(unittest.TestCase):
    def test_long_directory_cannot_hide_the_recording_name_or_digest_failure(self):
        for stage in ("download", "assembly", "replay", "standing"):
            with self.subTest(stage=stage), tempfile.TemporaryDirectory() as root:
                # Exceed the journal limit after escaping, within the filesystem's path limit (ADR 0019, Alerting).
                data = Path(root).joinpath(*(["\n" * 180] * 3))
                job = morning_job(root, sector_pages, data=data)
                args = ["--backfill-from", "2026-11-23"]
                day = DAY if stage in ("download", "standing") else EARLIER
                if stage == "replay":
                    warm_up(job)
                    args = ["--session", str(EARLIER)]
                if stage == "standing":
                    record.write(job.data, refusal())
                path = job.data / "sectors-iwv_{}.json".format(day)
                path.write_text('{"record": {}, "sha256": "wrong"}')
                status, out, err = job.main(FIRING, *args)
                self.assertEqual((status, out), (1, ""), err)
                line = err.splitlines()[-1]
                self.assertTrue(line.startswith("ti-data refused: Refused:"), err)
                self.assertIn(path.name + " fails its digest or layout check", line)
                self.assertLess(line.index("bring it to the owner"), line.index(path.name))
                self.assertIn(r"\n\n", line)
                self.assertIn("...", line)
                self.assertNotIn(repr(str(job.data))[1:-1], line)

    def test_installed_labels_keep_the_recovery_and_complete_paths_on_the_last_line(self):
        for failure in ("NotDurable", "NotCleanedUp"):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, sector_pages, data=long_directory(root))
                installed = job.data / "sectors-iwv_2026-11-27.json"
                sync = record._sync_dir

                def sync_directory(path):
                    if failure == "NotDurable" and installed.exists():
                        raise OSError("sync\r\nfailed")
                    sync(path)

                remove = OSError(13, "cleanup\nfailed") if failure == "NotCleanedUp" else os.remove
                with mock.patch.object(record, "_sync_dir", sync_directory), \
                        mock.patch.object(os, "remove", side_effect=remove):
                    status, out, err = fire(job)
                self.assertEqual((status, out), (1, ""), err)
                self.assertEqual(record.read(installed)["session"], str(DAY))
                self.assertFalse(job.path(DAY).exists())
                line = err.splitlines()[-1]
                prefix = "ti-data refused: " + failure + ": "
                self.assertTrue(line.startswith(prefix), err)
                self.assertTrue(line.isprintable(), repr(line))
                path = r"data\ncopy/" + installed.name
                if failure == "NotDurable":
                    self.assertTrue(line.startswith(prefix + "confirm it reads, do not record it again"))
                    self.assertIn(path + r" is recorded, but syncing its directory failed: sync\r\nfailed", line)
                else:
                    self.assertTrue(line.startswith(prefix + "keep the recording, do not record or re-fetch it again"))
                    self.assertLess(line.index("remove the temporary file by hand"), line.index(path))
                    self.assertIn(path + " is recorded and its directory synced", line)
                    temporary, = job.data.glob("*.part")
                    self.assertIn(r"data\ncopy/" + temporary.name + r" failed: cleanup\nfailed", line)

    def assert_remedy_first(self, message, keep):
        self.assertTrue(message.isprintable(), repr(message))
        self.assertTrue(message.startswith("this stops the job for a person: " + tidata._owner_stop(keep)), message)

    def test_listing_failure_escapes_the_directory_and_error(self):
        with mock.patch.object(os, "listdir", side_effect=OSError("disk\nerror " + "x" * 1024)):
            with self.assertRaises(tidata.Refused) as caught:
                tidata._sector_dates("data\ncopy", DAY, DAY)
        message = str(caught.exception)
        self.assert_remedy_first(message, "keep the recordings as they are")
        self.assertIn(r"cannot list sector recordings in 'data\ncopy' ('disk\nerror ", message)
        self.assertNotIn("x" * 1024, message)

    def test_malformed_sector_name_with_a_newline(self):
        with tempfile.TemporaryDirectory() as root:
            (Path(root) / "sectors-iwv_2026-11-27\ncopy.json").write_text("{}")
            with self.assertRaises(tidata.Refused) as caught:
                tidata._sector_dates(root, DAY, DAY)
            message = str(caught.exception)
            self.assert_remedy_first(message, "keep the recordings as they are")
            self.assertIn(r"invalid sector recording name sectors-iwv_2026-11-27\ncopy.json", message)

    def test_corrupt_recording_in_a_directory_with_a_newline(self):
        with tempfile.TemporaryDirectory() as root:
            data = Path(root) / "data\ncopy"
            data.mkdir()
            (data / "sectors-iwv_2026-11-27.json").write_text('{"record":')
            download = (DAY, sector_pages, lambda: FIRING, tidata.steps.SETTLE, self.fail)
            for check, args in ((tidata._record_sectors, download), (tidata._sector_dates, (DAY, DAY))):
                with self.subTest(check=check.__name__):
                    with self.assertRaises(tidata.Refused) as caught:
                        check(str(data), *args)
                    message = str(caught.exception)
                    self.assert_remedy_first(message, "keep the sector recording as it is")
                    self.assertIn(r"data\ncopy/sectors-iwv_2026-11-27.json", message)


class JournalDetailTest(unittest.TestCase):
    def test_printable_text_is_unchanged(self):
        for text in ("", "Énergie", "x" * 1024):
            self.assertEqual(sectors.journal_detail(text), text)

    def test_line_breaks_are_escaped(self):
        for text in ("a\nb", "a\rb"):
            self.assertEqual(sectors.journal_detail(text), repr(text))

    def test_the_limit_applies_after_escaping_too(self):
        self.assertEqual(sectors.journal_detail("x" * 1025), "x" * 1021 + "...")
        self.assertEqual(sectors.journal_detail("\n" * 600), "'" + r"\n" * 510 + "...")

    def test_no_limit_keeps_the_whole_detail_before_and_after_escaping(self):
        printable = "É" * 1025
        self.assertEqual(sectors.journal_detail(printable, limit=None), printable)
        for text in ("\n" * 600, printable + "\nfile.part"):
            with self.subTest(length=len(text)):
                self.assertEqual(sectors.journal_detail(text, limit=None), repr(text))

    def test_a_custom_limit_includes_the_ellipsis(self):
        self.assertEqual(sectors.journal_detail("abcdef", limit=5), "ab...")
        self.assertEqual(sectors.journal_detail("abcdef", limit=2), "..")


class StandingRefusalTest(unittest.TestCase):
    """The shared reader keeps every name, even after clearance (ADR 0026, note of 2026-12-31)."""

    def test_decision_time_is_between_next_close_and_observation_inclusive(self):
        second = dt.timedelta(seconds=1)
        for case, stamp, observed, valid in (
                ("premature", "2026-11-30T20:59:59Z", CLOSE + second, False),
                ("before close", "2026-11-30T21:00:00Z", CLOSE - second, False),
                ("future", "2026-11-30T21:00:02Z", CLOSE + second, False),
                ("exact close", "2026-11-30T21:00:00Z", CLOSE, True),
                ("after close", "2026-11-30T21:00:01Z", CLOSE + 2 * second, True)):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as root:
                record.write(root, refusal())
                record.write(root, dict(decision(), decided_at=stamp))
                if valid:
                    self.assertEqual(sectors.standing_refusals(root, now=lambda: observed), ({REFUSAL}, set()))
                else:
                    with self.assertRaisesRegex(sectors.RefusedRecording, DECISION):
                        sectors.standing_refusals(root, now=lambda: observed)

    def test_a_verified_pair_needs_one_usable_label_to_clear_a_refusal(self):
        conflict = [("A.A", "Energy"), ("AA", "Industrials")]
        for usable in ("neither", "iShares", "screener"):
            with self.subTest(usable=usable), tempfile.TemporaryDirectory() as root:
                iwv = conflict[:1] if usable == "iShares" else conflict
                nasdaq = conflict[:1] if usable == "screener" else conflict
                pair = records([(ticker, sector, "Equity") for ticker, sector in iwv], nasdaq, DAY.isoformat())
                record.write(root, refusal())
                for rec in pair:
                    record.write(root, rec)
                if usable == "neither":
                    with self.assertRaisesRegex(sectors.Unusable, "neither source labels"):
                        sectors.labels(*pair)
                    expected = {REFUSAL}
                else:
                    self.assertIn("AA", sectors.labels(*pair))
                    expected = set()
                self.assertEqual(sectors.standing_refusals(root), ({REFUSAL}, expected))

    def test_only_a_verified_pair_or_a_bound_decision_clears_the_record(self):
        for case in ("neither", "one", "pair", "decision", "both"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as root:
                d = Path(root)
                record.write(d, refusal())
                if case in ("decision", "both"):
                    record.write(d, decision())
                if case in ("pair", "both"):
                    sectors.record_sectors(d, DAY, get=sector_pages, now=lambda: FIRING)
                if case == "one":
                    body, url = sector_pages(sectors.IWV_URL)
                    record.write(d, {"kind": "sectors-iwv", "session": DAY.isoformat(), "source": sectors.IWV_SOURCE,
                                     "fetched_at": "2026-11-30T11:15:00Z", "url": url, "body": body})
                other = "sector-refusal_2026-11-30.json"
                record.write(d, dict(refusal(), session="2026-11-30", fetched_at="2026-11-30T22:15:00Z"))
                before = {p: p.read_bytes() for p in d.iterdir()}
                standing = {other, REFUSAL} if case in ("neither", "one") else {other}
                self.assertEqual(sectors.standing_refusals(d, now=lambda: CLOSE), ({REFUSAL, other}, standing))
                self.assertEqual({p: p.read_bytes() for p in d.iterdir()}, before)

    def test_evidence_size_and_nesting_are_bounded_before_json_decode(self):
        for name, rec in ((REFUSAL, refusal()), (DECISION, decision())):
            for fault in ("oversize", "growth", "nesting"):
                with self.subTest(name=name, fault=fault), tempfile.TemporaryDirectory() as root:
                    path = Path(root) / name
                    path.write_text(json.dumps(document(rec)))
                    size = path.stat().st_size
                    if fault == "oversize":
                        with path.open("ab") as f:
                            f.truncate(record.MAX_VALUE_BYTES + 1)
                    elif fault == "nesting":
                        path.write_text("[" * (record.STREAM_DEPTH + 1) + "]" * (record.STREAM_DEPTH + 1))

                    def guarded_open(*args, **kwargs):
                        source = open(*args, **kwargs)
                        read = source.read

                        def bounded_read(n=-1):
                            self.assertNotEqual(fault, "oversize", "oversized evidence was read")
                            self.assertGreaterEqual(n, 0, "unbounded read")
                            if fault == "growth":
                                self.assertLessEqual(n, size + 1)
                                with path.open("ab") as writer:
                                    writer.write(b" ")
                            return read(n)

                        source.read = bounded_read
                        return source

                    with mock.patch.object(sectors, "open", guarded_open, create=True), \
                            mock.patch.object(json, "loads", side_effect=AssertionError("decoded unchecked evidence")):
                        with self.assertRaisesRegex(sectors.RefusedRecording, str(path)) as caught:
                            sectors.standing_refusals(root, now=lambda: CLOSE)
                    reason = {"oversize": "limit", "growth": "changed", "nesting": "nesting"}[fault]
                    self.assertIn(reason, str(caught.exception))

    def test_evidence_too_large_to_read_is_never_installed(self):
        for name, rec in ((REFUSAL, refusal()), (DECISION, decision())):
            with self.subTest(name=name), tempfile.TemporaryDirectory() as root:
                with mock.patch.object(record, "MAX_VALUE_BYTES", 100), self.assertRaisesRegex(record.Corrupt, name):
                    record.write(root, rec)
                self.assertEqual(os.listdir(root), [])

    def test_evidence_replaced_at_open_cannot_clear_a_refusal_or_block_the_reader(self):
        for name in (REFUSAL, DECISION, "sectors-iwv_2026-11-27.json", "sectors-nasdaq_2026-11-27.json"):
            for replacement in ("symlink", "fifo"):
                with self.subTest(name=name, replacement=replacement), tempfile.TemporaryDirectory() as root:
                    d = Path(root)
                    record.write(d, refusal())
                    if name in (REFUSAL, DECISION):
                        record.write(d, decision())
                    else:
                        sectors.record_sectors(d, DAY, get=sector_pages, now=lambda: FIRING)
                    path = d / name
                    original = d / "original"
                    real_open = os.open

                    def swap(file, *args, **kwargs):
                        if Path(file) == path:
                            path.rename(original)
                            if replacement == "symlink":
                                path.symlink_to(original)
                            else:
                                os.mkfifo(path)
                                self.assertIn("opener", kwargs, "a blocking FIFO open would hang")
                        return open(file, *args, **kwargs)

                    def guarded_open(file, flags, *args, **kwargs):
                        if Path(file) == path and replacement == "fifo":
                            self.assertTrue(flags & os.O_NONBLOCK, "a blocking FIFO open would hang")
                        return real_open(file, flags, *args, **kwargs)

                    with mock.patch.object(sectors, "open", swap, create=True), mock.patch("os.open", guarded_open):
                        with self.assertRaisesRegex(sectors.RefusedRecording, name) as caught:
                            sectors.standing_refusals(d, now=lambda: CLOSE)
                    self.assertTrue(original.is_file())
                    if replacement == "fifo":
                        self.assertIn("not a regular file", str(caught.exception))

    def test_a_damaged_or_unreadable_refusal_or_decision_stops_the_job(self):
        for name, rec in ((REFUSAL, refusal()), (DECISION, decision())):
            for fault in ("listing", "alias", "directory", "fifo", "symlink", "read", "digest", "duplicate",
                          "wrong kind", "wrong session", "missing field", "blank reason", "extra field"):
                with self.subTest(name=name, fault=fault), tempfile.TemporaryDirectory() as root:
                    d = Path(root)
                    path = d / name
                    if name == DECISION:
                        record.write(d, refusal())
                    else:
                        record.write(d, decision())  # A bound decision cannot excuse a damaged refusal.
                    doc = document(rec)
                    if fault == "alias":
                        path = d / (name + ".bak")
                        path.write_text(json.dumps(doc))
                    elif fault == "directory":
                        path.mkdir()
                    elif fault == "fifo":
                        os.mkfifo(path)
                    elif fault == "symlink":
                        (d / "target").write_text(json.dumps(doc))
                        path.symlink_to("target")
                    elif fault == "duplicate":
                        path.write_text('{"sha256":"' + doc["sha256"] + '",' + json.dumps(doc)[1:])
                    else:
                        bad = dict(rec)
                        if fault == "wrong kind":
                            bad["kind"] = "other"
                        if fault == "wrong session":
                            bad["session"] = "2026-11-25"
                        if fault == "missing field":
                            del bad["reason"]
                        if fault == "blank reason":
                            bad["reason"] = "  "
                        if fault == "extra field":
                            bad["other"] = True
                        doc = document(bad)
                        if fault == "digest":
                            doc["sha256"] = "0" * 64
                        path.write_text(json.dumps(doc))

                    def guarded_open(file, *a, **kw):
                        if Path(file) == path:
                            if fault == "read":
                                raise PermissionError("cannot read")
                            if fault == "fifo":
                                self.fail("a FIFO must be refused before open")
                        return open(file, *a, **kw)

                    with mock.patch.object(sectors, "open", guarded_open, create=True), \
                            mock.patch("os.listdir", side_effect=OSError("listing") if fault == "listing" else os.listdir):
                        with self.assertRaises(sectors.RefusedRecording) as caught:
                            sectors.standing_refusals(d, now=lambda: CLOSE)
                    self.assertIn(str(d if fault == "listing" else path), str(caught.exception))

    def test_bad_evidence_and_bad_decisions_are_refused_even_with_a_good_digest(self):
        for fields in ({"source": "other"}, {"url": "http://invalid"}, {"body_sha256": "bad"},
                       {"fetched_at": "2026-11-27T17:59:59Z"}, {"fetched_at": "2026-11-30T21:00:00Z"},
                       {"sectors_total": True}, {"sectors": []}, {"sectors": ["X" * 101]},
                       {"sectors": ["Z", "A"], "sectors_total": 2}, {"sectors": ["X", "X"], "sectors_total": 2},
                       {"sectors_total": 3}):
            with self.subTest(fields=fields), tempfile.TemporaryDirectory() as root:
                record.write(root, dict(refusal(), **fields))
                with self.assertRaisesRegex(sectors.RefusedRecording, REFUSAL):
                    sectors.standing_refusals(root, now=lambda: CLOSE)
        for fields in ({"decision": "other"}, {"decided_at": "2026-11-30T21:0:00Z"},
                       {"decided_at": "2026-11-30T20:59:59Z"}, {"refusal_sha256": "0" * 64}, {}):
            with self.subTest(fields=fields), tempfile.TemporaryDirectory() as root:
                if fields:
                    record.write(root, refusal())
                record.write(root, dict(decision(), **fields))
                with self.assertRaisesRegex(sectors.RefusedRecording, DECISION):
                    sectors.standing_refusals(root, now=lambda: CLOSE)

    def test_a_failed_label_lookup_or_verification_cannot_clear_a_refusal(self):
        for kind in ("sectors-iwv", "sectors-nasdaq"):
            for fault in ("lookup", "digest"):
                with self.subTest(kind=kind, fault=fault), tempfile.TemporaryDirectory() as root:
                    record.write(root, refusal())
                    sectors.record_sectors(root, DAY, get=sector_pages, now=lambda: FIRING)
                    path = Path(root) / (kind + "_2026-11-27.json")
                    if fault == "digest":
                        path.write_text("{}")
                    lstat = os.lstat

                    def lookup(p):
                        if Path(p) == path and fault == "lookup":
                            raise PermissionError("lookup")
                        return lstat(p)
                    with mock.patch("os.lstat", lookup), self.assertRaisesRegex(sectors.RefusedRecording, path.name):
                        sectors.standing_refusals(root)

    def test_repeated_refusal_keeps_the_first_record_and_names_a_late_decision(self):
        def get(url):
            if url == sectors.IWV_URL:
                return sector_pages(url)
            return screener(("CCC", "Oil")), url

        for case in ("standing", "late decision", "future decision", "failed check"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as root:
                job = morning_job(root, get)
                first = Path(record.write(job.data, refusal()))
                original = first.read_bytes()
                validate = sectors._download_vocabulary
                done = CLOSE - dt.timedelta(seconds=1)
                observed = done
                late = dict(decision(), decided_at="2026-11-30T21:00:01Z")

                def check(kind, rows, day, text, url, completed):
                    nonlocal observed
                    if case in ("late decision", "future decision") and kind == "sectors-nasdaq":
                        self.assertEqual(completed, done)
                        record.write(job.data, late)
                        observed = CLOSE + dt.timedelta(seconds=2) if case == "late decision" else CLOSE
                        self.assertTrue((job.data / DECISION).is_file())
                    return validate(kind, rows, day, text, url, completed)

                read = OSError("listing failed") if case == "failed check" else sectors.standing_refusals
                with mock.patch.object(sectors, "_download_vocabulary", check), \
                        mock.patch.object(sectors, "standing_refusals", side_effect=read):
                    status, out, err = fire(job, lambda: observed)
                self.assertEqual((status, out), (1, ""), err)
                self.assertIn("ti-data refused: Refused:", err)
                self.assertIn(REFUSAL, err)
                self.assertIn("screener", err)
                self.assertIn("stop every data timer", err.splitlines()[-1][:300])
                if case == "failed check":
                    self.assertIn("listing failed", err)
                if case == "late decision":
                    self.assertIn("is already recorded", err)
                    self.assertIn(DECISION, err)
                    self.assertEqual(record.read(job.data / DECISION), late)
                if case == "future decision":
                    self.assertIn("cannot confirm", err)
                    self.assertIn(DECISION, err)
                if case == "standing":
                    self.assertIn("already stands", err)
                self.assertEqual(first.read_bytes(), original)
                self.assertFalse(list(job.data.glob("sectors-*_2026-11-27.json")))
                self.assertFalse(job.stream_dir().exists())


class FailClosedRecoveryTest(unittest.TestCase):
    """The writer refuses evidence or pairs its own readers would reject (ADR 0026, note of 2026-12-31)."""

    def test_a_refusal_completed_before_the_close_after_a_clock_rollback_is_never_installed(self):
        state = {"called": False}

        def get(url):
            state["called"] = True
            return renamed_iwv(url)

        def now():
            # Before the 2026-11-27 early close at 18:00 UTC once the download has run.
            return dt.datetime(2026, 11, 27, 17, 59, 58, tzinfo=dt.timezone.utc) if state["called"] else FIRING

        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(sectors.VocabularyRefusal) as caught:
                sectors.record_sectors(d, DAY, get=get, now=now)
            self.assertNotIsInstance(caught.exception, sectors.RecordedRefusal)
            self.assertEqual(os.listdir(d), [])

    def test_a_pair_of_only_ambiguous_sources_is_never_installed(self):
        conflict = [("A.A", "Energy"), ("AA", "Industrials")]

        def get(url):
            if url == sectors.IWV_URL:
                return iwv_csv(*[(t, s, "Equity") for t, s in conflict]), url
            return screener(*conflict), url

        for case in ("both missing", "one installed"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as d:
                if case == "one installed":
                    record.write(d, records([], conflict, DAY.isoformat(), "2026-11-30T11:00:00Z")[1])
                before = set(os.listdir(d))
                with self.assertRaisesRegex(sectors.RefusedRecording, "neither source labels"):
                    sectors.record_sectors(d, DAY, get=get, now=lambda: FIRING)
                self.assertEqual(set(os.listdir(d)), before)

    def test_an_oversized_iwv_recording_is_refused_before_it_is_read_whole(self):
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, records([("AAA", "Energy", "Equity")], [], DAY.isoformat(),
                                           "2026-11-30T11:00:00Z")[0])
            size = os.path.getsize(path)
            with mock.patch.object(massive, "MAX_PAGED_BYTES", size - 1):
                with self.assertRaisesRegex(sectors.RefusedRecording, "limit"):
                    sectors.read_iwv(path)
                with self.assertRaises(sectors.RefusedRecording):
                    sectors.verify_recording(path, "sectors-iwv")
            self.assertEqual(sectors.read_iwv(path)["kind"], "sectors-iwv")


if __name__ == "__main__":
    unittest.main()
