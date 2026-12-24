"""One-day grouped recovery (manual, Market data, Re-fetching one grouped file)."""
import datetime as dt
import io
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from marketdata import __main__ as cli
from marketdata import encode, history, massive, record, steps, tidata
from marketdata.tests.test_marketdata import FakeOpener, grouped
from marketdata.tests.test_tidata import BASE, WARM, SYNTHETIC_VALUE, Job, after_settle
from marketdata.tests.test_tidata_momentum import warmed

DAY = dt.date(2026, 3, 10)


class RefetchTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.job = Job(tmp.name)
        self.data = self.job.data
        self.path = self.data / "grouped_2026-03-10.json"
        self.credential = Path(tmp.name, "secrets")
        self.credential.write_text("OTHER=ignored\nMASSIVE_API_KEY=" + SYNTHETIC_VALUE + "\n")
        self.body = self.job.client.grouped(DAY)
        self.now = after_settle(WARM)
        # The re-fetch requires the shared DATA/streams folder even when no run has published.
        self.job.streams.mkdir(parents=True)

    def refetch(self, day=DAY, *extra):
        argv = ["--data", str(self.data), "--refetch", str(day), *extra]
        self.opener = FakeOpener(self.body)
        out, err = io.StringIO(), io.StringIO()
        env = {"CREDENTIALS_DIRECTORY": str(self.job.root), "MASSIVE_API_KEY": "ignored"}
        with mock.patch.dict(os.environ, env), mock.patch("sys.stdout", out), mock.patch("sys.stderr", err):
            try:
                status = tidata.main(argv, now=lambda: self.now,
                                     client_factory=lambda key: massive.Client(key, opener=self.opener))
            except SystemExit as e:
                status = e.code
        self.assertNotIn(SYNTHETIC_VALUE, out.getvalue() + err.getvalue())
        return status, out.getvalue(), err.getvalue()

    def snapshot(self):
        return {p: p.read_bytes() if p.is_file() else None for p in self.job.root.rglob("*")}

    def test_day_a_refused_firing_never_published_is_recorded_and_the_firing_then_proceeds(self):
        status, _, err = self.job.main(self.now, "--backfill-from", str(BASE))
        self.assertEqual(status, 0, err)
        # The next morning's firing refuses its session's bad grouped file, so no run publishes that day.
        day = dt.date(2026, 3, 16)
        self.now = after_settle(day) + dt.timedelta(hours=8)
        path = self.data / "grouped_2026-03-16.json"
        good = history.fetch_grouped(self.job.client, day, lambda: self.now, steps.SETTLE)
        record.write(self.data, dict(good, adjusted=True))
        status, _, err = self.job.main(self.now)
        self.assertEqual(status, 1)
        self.assertIn("expected adjusted=false", err)
        self.assertFalse((self.job.stream_dir() / "boost-2026-03-16.jsonl").exists())
        quarantine = self.data / "quarantine"
        quarantine.mkdir()
        path.rename(quarantine / path.name)
        before = self.snapshot()

        self.body = self.job.client.grouped(day)
        status, out, err = self.refetch(day)
        self.assertEqual(status, 0, err)
        self.assertIn(str(path), out)
        self.assertEqual(len(self.opener.requests), 1)
        req = self.opener.requests[0]
        self.assertEqual(req.full_url, massive.BASE + massive.GROUPED + str(day) + "?adjusted=false")
        self.assertEqual(req.get_header("Authorization"), "Bearer " + SYNTHETIC_VALUE)
        self.assertEqual(record.read(path), good)
        before[path] = path.read_bytes()
        self.assertEqual(self.snapshot(), before)
        status, _, err = self.job.main(self.now)
        self.assertEqual(status, 0, err)
        self.assertTrue(self.job.envelopes(day))

    def refused(self, reason, day=DAY, *extra, requests=0):
        before = self.snapshot()
        status, out, err = self.refetch(day, *extra)
        self.assertEqual(status, 1, err)
        self.assertEqual(out, "")
        self.assertIn(reason, err)
        self.assertEqual(len(self.opener.requests), requests)
        self.assertEqual(self.snapshot(), before)
        return err

    def test_missing_key_never_falls_back_to_environment(self):
        self.credential.write_text("OTHER=anything\nMASSIVE_API_KEY=\n")
        self.refused("MASSIVE_API_KEY")

    def test_both_commands_refuse_bad_grouped_fields_without_echoing_them(self):
        url = "https://evil.example/x?apiKey=sk-SYNTHETIC"
        first, second = self.body["results"]
        for body, rejected, reason in (
                (dict(self.body, adjusted=url), url, "expected adjusted=false"),
                (grouped(first, dict(second, t=url)), url, "bar 1 has a timestamp t that is not an integer"),
                (grouped(first, dict(second, t=10**30)), str(10**30), "bar 1 has an out-of-range timestamp t"),
                (grouped(first, dict(second, T=url, t=0)), url, "bar 1 timestamp t"),
                (grouped(dict(first, T=url), dict(second, T=url)), url, "bar 1 has a missing or repeated ticker T"),
                (grouped(first, dict(second, T=[url])), url, "bar 1 requires a nonblank ticker T")):
            with self.subTest(command="marketdata", reason=reason):
                client = massive.Client(SYNTHETIC_VALUE, opener=FakeOpener(body))
                with (mock.patch.object(massive, "load_key", return_value=SYNTHETIC_VALUE),
                      mock.patch.object(massive, "Client", return_value=client),
                      mock.patch("logging.basicConfig"), mock.patch("sys.stderr", io.StringIO()) as err):
                    status = cli.main(["universe", "--asof", str(DAY), "--out", str(self.data)])
                self.assertEqual(status, 1)
                self.assertFalse(self.path.exists())
                self.assertNotIn(rejected, err.getvalue())
                self.assertIn(reason, err.getvalue())
            with self.subTest(command="ti-data", reason=reason):
                self.body = body
                status, out, err = self.refetch()
                self.assertEqual((status, out), (1, ""))
                self.assertFalse(self.path.exists())
                self.assertNotIn(rejected, err)
                self.assertIn(reason, err)

    def test_bad_answer_leaves_no_recording_or_directory(self):
        good = self.body
        other = good["results"][1]
        for body, reason in (
                (dict(good, adjusted=True), "expected adjusted=false"),
                (dict(good, results=[good["results"][0], dict(other, t=0)]), "expected 2026-03-10"),
                (dict(good, results=[good["results"][0], dict(other, t=SYNTHETIC_VALUE)]), "timestamp t that is not an integer"),
                (dict(good, results=[], resultsCount=0), "no bars"),
                (dict(good, resultsCount=1), "invalid resultsCount"),
                (403, "HTTP 403")):
            with self.subTest(reason=reason):
                self.body = body
                self.refused(reason, requests=1)

    def test_only_past_nyse_sessions_even_after_the_close(self):
        self.now = dt.datetime(2026, 3, 11, 2, tzinfo=dt.timezone.utc)  # Still March 10 in New York.
        for day, reason in ((DAY, "before today in New York"),
                            (WARM, "before today in New York"),
                            (dt.date(2026, 3, 8), "not an NYSE trading day"),
                            (dt.date(2026, 2, 16), "not an NYSE trading day")):
            with self.subTest(day=day):
                self.refused(reason, day)

    def test_retracted_day_is_not_a_session(self):
        encode.record_retraction(self.data, DAY, "synthetic closure", now=lambda: self.now)
        self.refused("retracted")

    def test_existing_file_requires_quarantine_before_any_request(self):
        self.path.write_bytes(b"preserve the bad recording")
        self.refused("quarantine")

    def test_universe_is_refused_even_with_no_recording(self):
        self.refused("universe", DAY, "--refetch-kind", "universe")

    def test_refetch_cannot_be_combined_with_a_firing(self):
        for extra in (["--session", str(WARM)], ["--backfill-from", str(BASE)],
                      ["--run-env", str(self.job.root / "run.env")],
                      ["--config", str(self.job.root / "c.json")], ["--engine-log", str(self.job.root / "r.log")],
                      ["--settle-minutes", "5"], ["--settle-minutes=5"],
                      ["--streams", str(self.job.streams)], ["--streams=" + str(self.job.root)], ["--streams="],
                      ["--streams", ""]):
            with self.subTest(extra=extra):
                before = self.snapshot()
                status, _, err = self.refetch(DAY, *extra)
                self.assertNotEqual(status, 0)
                self.assertIn("--refetch", err)
                self.assertEqual(self.opener.requests, [])
                self.assertEqual(self.snapshot(), before)

    def test_repeated_ticker_is_refused_before_install(self):
        self.body["results"][1]["T"] = "SPY"
        self.refused("repeated ticker", requests=1)

    def test_existing_universe_must_pass_and_agree_before_install(self):
        bars = self.body["results"]
        for adjusted, rows, reason in ((True, bars, "expected adjusted=false"),
                                       (False, bars[:1], "hold different bars")):
            with self.subTest(reason=reason):
                self.data = self.job.data / reason
                (self.data / "streams").mkdir(parents=True)
                record.write(self.data, dict(kind="universe", session=str(DAY), adjusted=adjusted,
                                             bars=rows, fetched_at="2026-03-11T12:00:00Z"))
                self.refused(reason, requests=1)

    def test_day_a_boost_run_published_is_refused_before_any_request(self):
        status, _, err = self.job.main(self.now, "--backfill-from", str(BASE))
        self.assertEqual(status, 0, err)
        self.path.rename(self.job.root / "quarantined")
        self.now += dt.timedelta(days=1)
        self.refused("already published", requests=0)
        status, _, err = self.refetch()
        self.assertIn(str(self.job.stream_dir() / "boost-2026-03-13.jsonl"), err)
        self.assertIn("fresh run", err)
        self.assertIn("Re-fetching one grouped file", err)
        self.assertFalse(self.path.exists())

    def test_day_a_momentum_run_published_is_refused_before_any_request(self):
        ira = warmed(self.job.root, streams=self.job.streams)
        day = dt.date(2026, 11, 24)
        self.now = after_settle(dt.date(2026, 12, 1))
        path = self.data / "grouped_2026-11-24.json"
        self.body = grouped(*record.read(path)["bars"])
        path.rename(self.job.root / "quarantined")
        self.refused("already published", day)
        status, _, err = self.refetch(day)
        self.assertIn(str(ira.path(dt.date(2026, 11, 25))), err)
        self.assertFalse(path.exists())

    def test_a_manifest_alone_counts_as_published(self):
        ira = warmed(self.job.root, streams=self.job.streams)
        day = dt.date(2026, 11, 24)
        self.now = after_settle(dt.date(2026, 12, 1))
        path = self.data / "grouped_2026-11-24.json"
        self.body = grouped(*record.read(path)["bars"])
        path.rename(self.job.root / "quarantined")
        for p in ira.stream_dir().glob("*.jsonl"):
            p.rename(self.job.root / p.name)
        self.refused("already published", day)

    def manifest_only(self):
        """A momentum run whose stream files are gone, its manifest left, and day 11-24's grouped file quarantined
        with every later recording, so only the manifest can show the day was published."""
        ira = warmed(self.job.root, streams=self.job.streams)
        day = dt.date(2026, 11, 24)
        self.now = after_settle(dt.date(2026, 12, 1))
        path = self.data / "grouped_2026-11-24.json"
        self.body = grouped(*record.read(path)["bars"])
        for p in self.data.glob("grouped_*.json"):
            if p.name >= path.name:
                p.rename(self.job.root / p.name)
        for p in ira.stream_dir().glob("*.jsonl"):
            p.rename(self.job.root / p.name)
        return ira, day

    def test_a_manifest_entry_its_name_contradicts_is_refused(self):
        # Only the first entry is kept, with its last session or span made to understate what it names
        # (trad-ira-2026-11-25.jsonl): read by its "last" alone, 11-24 would look unpublished.
        ira, day = self.manifest_only()
        manifest = ira.stream_dir() / "manifest.json"
        original = json.loads(manifest.read_text())
        for first, last in (("2026-11-23", "2026-11-23"), ("2026-11-25", "2026-11-23")):
            with self.subTest(first=first, last=last):
                entry = dict(original["files"][0], first=first, last=last)
                manifest.write_text(json.dumps(dict(original, files=[entry])))
                self.refused("not that file's name or a span", day)

    def test_contradictory_manifest_stops_for_a_person_without_suggesting_a_rebuild(self):
        ira, day = self.manifest_only()
        manifest = ira.stream_dir() / "manifest.json"
        contents = json.loads(manifest.read_text())
        for name in ("trad-ira-2026-11-23.jsonl", "trad-ira-2026-11-31.jsonl"):
            with self.subTest(name=name):
                contents["files"][0]["name"] = name
                manifest.write_text(json.dumps(contents))

                err = self.refused("not that file's name or a span", day)
                self.assertNotIn("--rebuild-manifest", err)
                self.assertIn("for a person", err)
                self.assertIn("bring it to the owner", err)

    def test_unreadable_manifest_stops_for_a_person_without_suggesting_a_rebuild(self):
        ira, day = self.manifest_only()
        (ira.stream_dir() / "manifest.json").write_text("{not json")

        err = self.refused("cannot be read", day)
        self.assertNotIn("--rebuild-manifest", err)
        self.assertIn("bring it to the owner", err)

    def test_missing_streams_folder_is_refused_for_a_person(self):
        self.job.streams.rmdir()
        self.refused("a person must check")
        status, _, err = self.refetch()
        self.assertIn(str(self.job.streams), err)
        self.assertIn("orchestrator or the owner", err)

    def test_a_later_recording_is_refused(self):
        # The case the re-fetch serves is a bad recording of the newest session, so none is later than it.
        later = history.fetch_grouped(self.job.client, dt.date(2026, 3, 11), lambda: self.now, steps.SETTLE)
        record.write(self.data, later)
        self.refused("grouped_2026-03-11.json")
        status, _, err = self.refetch()
        self.assertIn("later", err)

    def test_an_unreadable_recording_name_is_refused(self):
        for kind in ("grouped", "universe"):
            with self.subTest(kind=kind):
                self.data = self.job.data / kind
                (self.data / "streams").mkdir(parents=True)
                path = self.data / (kind + "_2026-3-11.json")
                path.write_text("{}")
                err = self.refused(path.name)
                self.assertIn("is not a grouped or universe recording of this job's naming", err)
                self.assertIn("every retraction_*.json", err)

    def test_retraction_under_another_file_name_is_refused(self):
        # The encoder reads every retraction_*.json by the session it records, not by its file name.
        path = encode.record_retraction(self.data, DAY, "synthetic closure", now=lambda: self.now)
        os.rename(path, self.data / "retraction_copy.json")
        self.refused("retracted")

    def test_misnamed_retraction_is_refused_when_the_encoder_glob_sees_nothing(self):
        # glob swallows listing errors and reads metacharacters in the folder's path: the strict listing
        # reads every retraction_*.json itself.
        path = encode.record_retraction(self.data, DAY, "synthetic closure", now=lambda: self.now)
        os.rename(path, self.data / "retraction_copy.json")
        with mock.patch.object(encode.glob, "glob", lambda pattern: []):
            self.refused("retracted")

    def test_a_later_universe_recording_is_refused(self):
        # The encoder reads a universe file as that session's bars, so it is a later recording too.
        (self.data / "universe_2026-03-11.json").write_text("{}")
        self.refused("later")

    def test_unreadable_published_state_is_refused(self):
        status, _, err = self.job.main(self.now, "--backfill-from", str(BASE))
        self.assertEqual(status, 0, err)
        self.path.rename(self.job.root / "quarantined")
        day = dt.date(2026, 3, 16)
        self.now = after_settle(day) + dt.timedelta(hours=8)
        self.body = self.job.client.grouped(day)
        streams = str(self.job.streams)
        real = os.scandir

        def scandir(path="."):
            if os.fspath(path).startswith(streams):
                raise PermissionError(13, "Permission denied", os.fspath(path))
            return real(path)
        before = self.snapshot()
        with mock.patch.object(os, "scandir", scandir):
            status, out, err = self.refetch(day)
        self.assertEqual((status, out), (1, ""), err)
        self.assertIn("cannot be read", err)
        self.assertEqual(self.opener.requests, [])
        self.assertEqual(self.snapshot(), before)
        ira = warmed(self.job.root, streams=self.job.streams)
        (ira.stream_dir() / "manifest.json").write_text("{not json")
        self.refused("manifest", day)

    def test_unreadable_retraction_path_is_refused(self):
        target = str(self.data / "retraction_2026-03-10.json")
        real = os.lstat

        def lstat(path, *a, **kw):
            if os.fspath(path) == target:
                raise PermissionError(13, "Permission denied", target)
            return real(path, *a, **kw)
        with mock.patch.object(os, "lstat", lstat):
            self.refused("cannot be read")

    def test_retraction_recorded_during_the_fetch_is_refused_and_nothing_is_installed(self):
        data, now = self.data, lambda: self.now

        class Retracting(massive.Client):
            def grouped(inner, day):
                body = super().grouped(day)
                encode.record_retraction(data, day, "synthetic closure", now=now)
                return body
        self.opener = FakeOpener(self.body)
        out, err = io.StringIO(), io.StringIO()
        env = {"CREDENTIALS_DIRECTORY": str(self.job.root)}
        with mock.patch.dict(os.environ, env), mock.patch("sys.stdout", out), mock.patch("sys.stderr", err):
            status = tidata.main(["--data", str(data), "--refetch", str(DAY)], now=now,
                                 client_factory=lambda key: Retracting(key, opener=self.opener))
        self.assertEqual(status, 1, err.getvalue())
        self.assertIn("retracted", err.getvalue())
        self.assertEqual(len(self.opener.requests), 1)
        self.assertFalse(self.path.exists())
        self.assertTrue((data / "retraction_2026-03-10.json").exists())

    def test_stream_published_during_the_fetch_is_refused_and_nothing_is_installed(self):
        published = self.job.streams / "boost" / "run-synthetic" / "boost-2026-03-10.jsonl"

        class Publishing(massive.Client):
            def grouped(inner, day):
                body = super().grouped(day)
                published.parent.mkdir(parents=True)
                published.write_text("")
                return body
        self.opener = FakeOpener(self.body)
        out, err = io.StringIO(), io.StringIO()
        with mock.patch.dict(os.environ, {"CREDENTIALS_DIRECTORY": str(self.job.root)}), \
                mock.patch("sys.stdout", out), mock.patch("sys.stderr", err):
            status = tidata.main(["--data", str(self.data), "--refetch", str(DAY)], now=lambda: self.now,
                                 client_factory=lambda key: Publishing(key, opener=self.opener))
        self.assertEqual(status, 1, err.getvalue())
        self.assertIn("already published", err.getvalue())
        self.assertEqual(len(self.opener.requests), 1)
        self.assertFalse(self.path.exists())

    def test_abbreviated_settle_option_is_refused_with_refetch(self):
        for extra in (["--settle", "5"], ["--settle=5"], ["--sett", "5"]):
            with self.subTest(extra=extra):
                status, _, err = self.refetch(DAY, *extra)
                self.assertNotEqual(status, 0)
                self.assertEqual(self.opener.requests, [])
