"""One-day grouped recovery (manual, Market data, Re-fetching one grouped file)."""
import datetime as dt
import io
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from marketdata import encode, massive, record, tidata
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

    def test_quarantined_grouped_file_restores_the_gap_in_a_published_warm_up(self):
        status, _, err = self.job.main(self.now, "--backfill-from", str(BASE))
        self.assertEqual(status, 0, err)
        # A damaged copy on the server fails even with a valid digest (manual, Recording).
        bad = dict(record.read(self.path), adjusted=True)
        self.path.rename(self.job.root / "original")
        record.write(self.data, bad)
        self.assertIn("expected adjusted=false", self.job.main(self.now)[2])
        quarantine = self.data / "quarantine"
        quarantine.mkdir()
        self.path.rename(quarantine / self.path.name)
        self.assertIn("Gap: no recording", self.job.main(self.now)[2])
        before = self.snapshot()

        # Same clock and bars reproduce the original stream byte for byte.
        status, out, err = self.refetch()
        self.assertEqual(status, 0, err)
        self.assertIn(str(self.path), out)
        self.assertEqual(len(self.opener.requests), 1)
        req = self.opener.requests[0]
        self.assertEqual(req.full_url, massive.BASE + massive.GROUPED + str(DAY) + "?adjusted=false")
        self.assertEqual(req.get_header("Authorization"), "Bearer " + SYNTHETIC_VALUE)
        before[self.path] = (self.job.root / "original").read_bytes()
        self.assertEqual(self.snapshot(), before)
        status, _, err = self.job.main(after_settle(dt.date(2026, 3, 16)))
        self.assertEqual(status, 0, err)
        self.assertTrue(self.job.envelopes(dt.date(2026, 3, 16)))

    def refused(self, reason, day=DAY, *extra, requests=0):
        before = self.snapshot()
        status, out, err = self.refetch(day, *extra)
        self.assertEqual(status, 1, err)
        self.assertEqual(out, "")
        self.assertIn(reason, err)
        self.assertEqual(len(self.opener.requests), requests)
        self.assertEqual(self.snapshot(), before)

    def test_missing_key_never_falls_back_to_environment(self):
        self.credential.write_text("OTHER=anything\nMASSIVE_API_KEY=\n")
        self.refused("MASSIVE_API_KEY")

    def test_bad_answer_leaves_no_recording_or_directory(self):
        good = self.body
        other = good["results"][1]
        for body, reason in (
                (dict(good, adjusted=True), "expected adjusted=false"),
                (dict(good, results=[good["results"][0], dict(other, t=0)]), "expected 2026-03-10"),
                (dict(good, results=[good["results"][0], dict(other, t=SYNTHETIC_VALUE)]), "invalid timestamp"),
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
        self.data.mkdir()
        self.path.write_bytes(b"preserve the bad recording")
        self.refused("quarantine")

    def test_universe_is_refused_even_with_no_recording(self):
        self.refused("universe", DAY, "--refetch-kind", "universe")

    def test_refetch_cannot_be_combined_with_a_firing(self):
        for extra in (["--session", str(WARM)], ["--backfill-from", str(BASE)],
                      ["--run-env", str(self.job.root / "run.env")],
                      ["--config", str(self.job.root / "c.json")], ["--engine-log", str(self.job.root / "r.log")],
                      ["--streams", str(self.job.root / "streams")], ["--settle-minutes", "5"]):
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
                record.write(self.data, dict(kind="universe", session=str(DAY), adjusted=adjusted,
                                             bars=rows, fetched_at="2026-03-11T12:00:00Z"))
                self.refused(reason, requests=1)

    def test_later_fetch_time_requires_a_fresh_run_even_for_identical_bars(self):
        status, _, err = self.job.main(self.now, "--backfill-from", str(BASE))
        self.assertEqual(status, 0, err)
        self.path.rename(self.job.root / "quarantined")
        before = self.snapshot()
        self.now += dt.timedelta(days=1)
        status, out, err = self.refetch()
        self.assertEqual(status, 0, err)
        self.assertIn("fresh run", out + err)
        self.assertIn("A file already written differs", out + err)
        status, _, err = self.job.main(self.now)
        self.assertEqual(status, 1)
        self.assertIn("differs from the stream", err)
        self.assertIn("fresh run", err)
        self.assertIn("A file already written differs", err)
        before[self.path] = self.path.read_bytes()
        self.assertEqual(self.snapshot(), before)

    def test_ira_rechecks_the_file_covering_the_refetched_session(self):
        ira = warmed(self.job.root)
        day = dt.date(2026, 11, 24)
        self.now = after_settle(dt.date(2026, 12, 1))
        path = self.data / "grouped_2026-11-24.json"
        self.body = grouped(*record.read(path)["bars"])
        path.rename(self.job.root / "quarantined")
        stream = ira.path(dt.date(2026, 11, 25))
        published = stream.read_bytes()
        status, _, err = self.refetch(day)
        self.assertEqual(status, 0, err)
        status, _, err = ira.main(self.now, "--session", str(day))
        self.assertEqual(status, 1, err)
        self.assertIn(str(stream) + " differs", err)
        self.assertIn("re-fetched", err)
        self.assertIn("fresh run", err)
        self.assertIn("A file already written differs", err)
        self.assertEqual(stream.read_bytes(), published)
