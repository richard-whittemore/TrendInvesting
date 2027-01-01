"""Tests for ti-data, the daily data job: synthetic Massive answers and a
synthetic engine durable log in, the Boost engine's stream file out.
Synthetic data only; no network."""
import datetime as dt
import hashlib
import io
import json
import os
import shutil
import re
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest import mock

from marketdata import encode, history, massive, nyse_calendar, record, tidata
from marketdata.tests.test_marketdata import make_client, midnight_ms, write_depth_boundary_dividends

D = dt.date
UTC = dt.timezone.utc
REPO = Path(__file__).resolve().parents[3]
# A made-up value standing in for the Massive key: synthetic test data, not a
# credential (the repository is public and holds none).
SYNTHETIC_VALUE = "synthetic-value-0123456789"
BASE = D(2026, 3, 2)                 # a Monday: the configured warm-up start
WARM = D(2026, 3, 13)                # the warm-up's last session (10 sessions)
RUN = "run-2026-03-13"
CHAIN = ("seed=sha256(canonical_log_header_bytes); "
         "record=sha256(previous_record_hash||kind||canonical_envelope_bytes)")


def after_settle(day, minutes=65):
    return nyse_calendar.session_close(day).astimezone(UTC) + dt.timedelta(minutes=minutes)


def spy(day):
    c = 400.0 + (day - BASE).days
    return {"T": "SPY", "o": c, "h": c + 1, "l": c - 1, "c": c, "v": 1000, "t": midnight_ms(day)}


class FakeMassive:
    """Massive's three endpoints the job uses, answered from synthetic rows."""

    def __init__(self, empty=()):
        self.calls, self.empty, self.dividends, self.splits_rows = [], set(empty), [], []

    def grouped(self, day):
        self.calls.append(("grouped", day))
        if day in self.empty:
            return {"status": "OK", "resultsCount": 0}
        other = {"T": "OTHER", "o": 9, "h": 9, "l": 9, "c": 9, "v": 1, "t": midnight_ms(day)}
        return {"status": "OK", "adjusted": False, "resultsCount": 2, "results": [spy(day), other]}

    def splits(self, first, last):
        self.calls.append(("splits", first, last))
        return [{"status": "OK", "results": list(self.splits_rows)}]

    def all_dividends(self, first, last):
        self.calls.append(("dividends", first, last))
        return [{"status": "OK", "results": list(self.dividends)}]


def shipped_config():
    return json.loads((REPO / "deploy/etc/engines/boost.config").read_text())


def _digest(text):
    return "sha256:" + hashlib.sha256(text.encode()).hexdigest()


def write_log(path, configuration_hash="hash-boost", strategy_version="boost/r1/test", inputs=1, config=None,
              approval=None, first_fields=None, later_type="x"):
    """A durable log in the engine's shape (testdata/boost-fixture.log is one
    the engine wrote): a header, then one committed group per input, the
    first the configuration input carrying ``config`` (default the shipped
    Boost configuration), the others inputs only, no decisions. With
    ``approval`` (an input ID), the second input is the run's Run approval
    under that ID, which names a fresh run after an earlier one. Each
    record's hash is chained as LOG_CHAIN_ALGORITHM states, including
    any changes to the first envelope's ID or type in ``first_fields``."""
    header = {"chain_algorithm": CHAIN, "configuration_hash": configuration_hash, "log_version": 1,
              "strategy_version": strategy_version}
    lines = [json.dumps(header, sort_keys=True, separators=(",", ":"))]
    chain = tidata.engine_log.chain_seed(header)
    for n in range(1, inputs + 1):
        if n == 1:
            ident, kind, payload = "configuration:" + configuration_hash, tidata.CONFIGURATION_TYPE, config or shipped_config()
        elif n == 2 and approval:
            ident, kind, payload = approval, "operator.run.approved", {"approved_by": "owner"}
        else:
            ident, kind, payload = "input-{}".format(n), later_type, {"n": n}
        raw = json.dumps(payload, separators=(",", ":"))
        envelope = {"id": ident, "type": kind, "envelope_version": 1, "schema_version": 1,
                    "event_time": "2026-03-13T21:00:00Z", "recorded_at": "2026-03-13T21:00:00Z", "sequence": n,
                    "source": "engine", "strategy_version": strategy_version,
                    "configuration_hash": configuration_hash,
                    "payload_hash": hashlib.sha256(raw.encode()).hexdigest(), "payload": payload}
        if n == 1 and first_fields:
            envelope.update(first_fields)
        chain = tidata.engine_log.chain_next(chain, "input", envelope, raw.encode("utf-8"))
        digest = "sha256:" + chain.hex()
        lines.append(json.dumps({"record": {"sequence": n, "kind": "input", "envelope": envelope,
                                            "record_hash": digest}}, separators=(",", ":")))
        lines.append(json.dumps({"commit": {"sequence": n, "record_hash": digest}}, separators=(",", ":")))
    Path(path).write_text("\n".join(lines) + "\n")


class Job:
    """A temporary server layout: data folder, config, engine log, secrets."""

    def __init__(self, root, trend_days=5, warm_up_start=BASE, env_text="MASSIVE_API_KEY=" + SYNTHETIC_VALUE + "\n"):
        self.root = Path(root)
        self.data = self.root / "data"
        self.streams = self.data / "streams"
        self.config = self.root / "boost.config"
        self.cfg = shipped_config()
        self.cfg["boost"].update(trend_days=trend_days, warm_up_start=warm_up_start.isoformat())
        self.config.write_text(json.dumps(self.cfg))
        self.log = self.root / (RUN + ".log")
        self.write_log()
        self.env_file = self.root / "env"
        if env_text is not None:
            self.env_file.write_text(env_text)
        self.client = FakeMassive()
        self.made = 0

    def write_log(self, **kw):
        write_log(self.log, config=self.cfg, **kw)

    def factory(self, value):
        if value != SYNTHETIC_VALUE:
            raise AssertionError("the job built a client with the wrong key")
        self.made += 1
        return self.client

    def argv(self, *extra):
        return ["--data", str(self.data), "--streams", str(self.streams), "--config", str(self.config),
                "--engine-log", str(self.log), "--secrets-file", str(self.env_file)] + list(extra)

    def main(self, now, *extra, factory=None):
        out, err = io.StringIO(), io.StringIO()
        with mock.patch("sys.stdout", out), mock.patch("sys.stderr", err):
            status = tidata.main(self.argv(*extra), now=lambda: now, client_factory=factory or self.factory)
        return status, out.getvalue(), err.getvalue()

    def stream_dir(self):
        return self.streams / "boost" / RUN

    def files(self):
        return sorted(str(p.relative_to(self.root)) for p in self.root.rglob("*") if p.is_file())

    def envelopes(self, day):
        return [json.loads(line) for line in (self.stream_dir() / "boost-{}.jsonl".format(day)).read_text().splitlines()]


def go_check(path):
    with open(path) as f:
        return subprocess.run(["go", "run", "./adapter/marketdata/tests/testdata/envelope_contract.go"],
                              cwd=REPO, stdin=f, text=True, capture_output=True)


class WaitingForTheFirstRunTest(unittest.TestCase):
    """Before the account's first engine run there is no run.env: the firing
    waits quietly and succeeds, so the unit is not failed and nothing pages
    (docs/manual/server.md, "The reporter before the first run"). Once
    run.env exists the job is unchanged."""

    def test_a_missing_or_empty_run_env_exits_zero_with_one_waiting_line_and_writes_nothing(self):
        for text in (None, "", " \n"):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                job = Job(d)
                run_env = Path(d, "run.env")
                job.log.unlink()   # no run has started, so the engine folder holds no run log
                if text is not None:
                    run_env.write_text(text)
                before = job.files()
                status, out, err = job.main(after_settle(WARM), "--run-env", str(run_env))
                self.assertEqual(status, 0)
                self.assertEqual(out, "")
                self.assertIn("waiting for the account's first run", err)
                self.assertNotIn("refused", err)
                self.assertEqual(job.made, 0)
                self.assertEqual(job.files(), before)
                self.assertEqual(len([l for l in err.splitlines() if "waiting" in l]), 1)

    def test_with_a_run_env_present_a_missing_log_is_still_refused(self):
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            run_env = Path(d, "run.env")
            run_env.write_text("TI_RUN=" + RUN + "\n")
            job.log.unlink()
            status, _, err = job.main(after_settle(WARM), "--run-env", str(run_env))
            self.assertEqual(status, 1)
            self.assertIn("ti-data refused:", err)
            self.assertNotIn("waiting", err)


    def test_a_missing_or_empty_run_env_with_a_run_log_is_refused_not_waited_on(self):
        for text in (None, "", " \n"):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                job = Job(d)   # its engine log is in the same folder
                run_env = Path(d, "run.env")
                if text is not None:
                    run_env.write_text(text)
                status, out, err = job.main(after_settle(WARM), "--run-env", str(run_env))
                self.assertEqual(status, 1)
                self.assertIn("ti-data refused:", err)
                self.assertIn("settings file is missing but a run exists", err)
                self.assertNotIn("waiting", err)
                self.assertEqual(job.made, 0)

    def test_a_run_env_that_cannot_be_read_is_a_refusal_not_a_traceback(self):
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            run_env = Path(d, "run.env")
            run_env.mkdir()   # present, but not a regular file
            status, _, err = job.main(after_settle(WARM), "--run-env", str(run_env))
            self.assertEqual(status, 1)
            self.assertIn("ti-data refused:", err)
            self.assertEqual(job.made, 0)

    def test_a_dangling_run_env_symlink_is_refused_not_a_wait(self):
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            Path(d, "engine").mkdir()   # no run log beside it: only the link is wrong
            run_env = Path(d, "engine", "run.env")
            os.symlink(Path(d, "nowhere"), run_env)   # present, target missing
            status, _, err = job.main(after_settle(WARM), "--run-env", str(run_env))
            self.assertEqual(status, 1)
            self.assertIn("ti-data refused:", err)
            self.assertNotIn("waiting", err)
            self.assertIn("run.env", err)
            self.assertEqual(job.made, 0)

    def test_an_oversized_run_env_is_refused_unread(self):
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            run_env = Path(d, "run.env")
            run_env.write_text("A=1\n" * 40000)
            status, _, err = job.main(after_settle(WARM), "--run-env", str(run_env))
            self.assertEqual(status, 1)
            self.assertIn("ti-data refused:", err)
            self.assertEqual(job.made, 0)

    def test_a_fifo_for_run_env_is_refused_without_blocking(self):
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            run_env = Path(d, "run.env")
            os.mkfifo(run_env)
            result = []
            t = threading.Thread(target=lambda: result.append(job.main(after_settle(WARM), "--run-env", str(run_env))), daemon=True)
            t.start()
            t.join(10)
            self.assertFalse(t.is_alive(), "the job blocked on a run.env that is a FIFO")
            self.assertEqual(result[0][0], 1)
            self.assertIn("ti-data refused:", result[0][2])

    def test_a_missing_run_env_with_a_run_stream_folder_and_no_logs_is_refused(self):
        for text in (None, ""):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                job = Job(d)
                run_env = Path(d, "run.env")
                if text is not None:
                    run_env.write_text(text)
                job.log.unlink()
                job.stream_dir().mkdir(parents=True)
                status, _, err = job.main(after_settle(WARM), "--run-env", str(run_env))
                self.assertEqual(status, 1)
                self.assertIn("ti-data refused:", err)
                self.assertIn("settings file is missing but a run exists", err)
                self.assertNotIn("waiting", err)

    def test_run_stream_entries_that_cannot_be_inspected_are_a_refusal_not_absence(self):
        if os.geteuid() == 0:
            self.skipTest("root inspects anything")
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            job.log.unlink()
            job.stream_dir().mkdir(parents=True)
            engine_streams = job.streams / "boost"
            engine_streams.chmod(0o444)   # listable, but its entries cannot be stat-ed
            try:
                status, out, err = job.main(after_settle(WARM), "--run-env", str(Path(d, "run.env")))
            finally:
                engine_streams.chmod(0o755)
            self.assertEqual(status, 1)
            self.assertIn("ti-data refused:", err)
            self.assertNotIn("waiting", err)

    def test_a_fifo_swapped_in_after_a_path_check_cannot_hold_the_open(self):
        # The file is opened without blocking and its descriptor is checked, so
        # a path check that saw a regular file cannot let a FIFO block the job.
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            run_env = Path(d, "run.env")
            os.mkfifo(run_env)
            real_stat = os.stat

            def stat_says_regular(path, *a, **k):
                if str(path) == str(run_env):
                    return os.stat_result((0o100600, 0, 0, 1, 0, 0, 0, 0, 0, 0))
                return real_stat(path, *a, **k)

            result = []
            with mock.patch("os.stat", stat_says_regular):
                t = threading.Thread(target=lambda: result.append(job.main(after_settle(WARM), "--run-env", str(run_env))), daemon=True)
                t.start()
                t.join(10)
            self.assertFalse(t.is_alive(), "the job blocked opening a FIFO")
            self.assertEqual(result[0][0], 1)


class SettleTest(unittest.TestCase):
    """The latest settled session: its close plus the settle minutes have passed."""

    def test_a_session_settles_at_its_close_plus_the_settle_minutes(self):
        day, settle = D(2026, 3, 13), dt.timedelta(minutes=60)
        self.assertEqual(tidata.settled_session(after_settle(day, 59), settle), D(2026, 3, 12))
        self.assertEqual(tidata.settled_session(after_settle(day, 60), settle), day)

    def test_the_settle_minutes_are_configurable(self):
        day = D(2026, 3, 13)
        self.assertEqual(tidata.settled_session(after_settle(day, 89), dt.timedelta(minutes=90)), D(2026, 3, 12))
        self.assertEqual(tidata.settled_session(after_settle(day, 90), dt.timedelta(minutes=90)), day)

    def test_a_weekend_or_a_holiday_reads_the_session_before_it(self):
        settle = dt.timedelta(minutes=60)
        sunday = dt.datetime(2026, 3, 15, 18, 0, tzinfo=UTC)
        self.assertEqual(tidata.settled_session(sunday, settle), D(2026, 3, 13))
        thanksgiving = dt.datetime(2026, 11, 26, 23, 0, tzinfo=UTC)
        self.assertEqual(tidata.settled_session(thanksgiving, settle), D(2026, 11, 25))

    def test_an_early_close_settles_an_hour_after_one_pm(self):
        day = D(2026, 11, 27)   # the day after Thanksgiving closes at 1 p.m.
        self.assertEqual(tidata.settled_session(dt.datetime(2026, 11, 27, 18, 59, tzinfo=UTC),
                                                dt.timedelta(minutes=60)), D(2026, 11, 25))
        self.assertEqual(tidata.settled_session(dt.datetime(2026, 11, 27, 19, 0, tzinfo=UTC),
                                                dt.timedelta(minutes=60)), day)


class TimerAgreementTest(unittest.TestCase):
    """The timer fires on weekday mornings, each reading the previous session, by the unit's own --settle-minutes."""

    def firings(self):
        timer = (REPO / "deploy/systemd/ti-data.timer").read_text()
        when = re.search(r"^OnCalendar=Mon\.\.Fri ([0-9,]+):(\d\d) America/New_York$", timer, re.M)
        self.assertIsNotNone(when, "the timer must fire Mon..Fri at New York times")
        self.assertRegex(timer, r"(?m)^Persistent=true$")
        return timer, [(int(h), int(when.group(2))) for h in when.group(1).split(",")]

    def test_each_morning_firing_reads_the_previous_session(self):
        service = (REPO / "deploy/systemd/ti-data.service").read_text()
        _, times = self.firings()
        minutes = re.search(r"--settle-minutes (\d+)", service)
        self.assertIsNotNone(minutes, "ExecStart must pass --settle-minutes")
        settle = dt.timedelta(minutes=int(minutes.group(1)))
        for hour, minute in times:
            day = D(2026, 1, 1)
            while day <= D(2027, 12, 31):
                if day.weekday() < 5:   # Monday morning reads Friday, a day after a holiday reads the day before it
                    fire = dt.datetime(day.year, day.month, day.day, hour, minute, tzinfo=nyse_calendar.NEW_YORK)
                    previous = day - dt.timedelta(days=1)
                    while not nyse_calendar.is_trading_day(previous):
                        previous -= dt.timedelta(days=1)
                    self.assertEqual(tidata.settled_session(fire, settle), previous, (day, hour, minute))
                day += dt.timedelta(days=1)

    def test_the_timer_fires_three_mornings_before_the_open_and_not_in_the_evening(self):
        # The free plan serves a session's prices the next morning; the later
        # firings retry after a 403 or an outage, and the last one is the one
        # that pages (ADR 0019, "Alerting").
        timer, times = self.firings()
        self.assertRegex(timer, r"(?m)^OnCalendar=Mon\.\.Fri 6,7,8:05 America/New_York$")
        for hour, minute in times:
            self.assertLess((hour, minute), (9, 30), "the decision must come before the open")

    def test_only_the_last_morning_firing_is_after_the_quiet_hour(self):
        _, times = self.firings()
        quiet = (tidata.QUIET_BEFORE.hour, tidata.QUIET_BEFORE.minute)
        self.assertEqual([t < quiet for t in times], [True] * (len(times) - 1) + [False])


class UnitTest(unittest.TestCase):
    """ti-data.service fails loudly, never skips silently, and never hangs."""

    def setUp(self):
        self.service = (REPO / "deploy/systemd/ti-data.service").read_text()

    def test_a_hung_run_times_out_as_a_failed_unit(self):
        self.assertRegex(self.service, r"(?m)^TimeoutStartSec=1h$")

    def test_nothing_skips_the_unit(self):
        self.assertNotRegex(self.service, r"(?m)^Condition")

    def test_locked_secrets_refuse_the_start_naming_the_file(self):
        # The key is loaded from the copy ti-unlock decrypts into a root-only
        # tmpfs after each boot; until then systemd refuses the start and
        # names the file, and the next firing after the unlock runs (ADR
        # 0028).
        self.assertRegex(self.service, r"(?m)^AssertPathExists=/run/trend-investing/secrets/units/data\.env$")
        self.assertRegex(self.service, r"(?m)^LoadCredential=secrets:/run/trend-investing/secrets/units/data\.env$")

    def test_a_missing_run_env_is_a_quiet_wait_not_a_start_check_that_fails(self):
        # The program waits (--run-env), so the unit has no ExecStartPre that
        # exits 1 and would page the owner on a freshly provisioned server.
        self.assertRegex(self.service, r"(?m)^EnvironmentFile=-/var/lib/trend-investing/engines/boost/run\.env$")
        self.assertNotRegex(self.service, r"(?m)^ExecStartPre=")
        self.assertRegex(self.service, r"(?m)^ExecStart=\S*ti-data --run-env /var/lib/trend-investing/engines/boost/run\.env ")

    def test_a_failed_run_pages_through_the_unit_failed_hook(self):
        self.assertRegex(self.service, r"(?m)^OnFailure=ti-unit-failed@%n\.service$")

    def test_the_unit_holds_no_ib_gateway_client_id(self):
        self.assertNotIn("TI_ADAPTER_CLIENT_ID", self.service)


class SecretsTest(unittest.TestCase):
    def test_the_key_is_read_from_the_secrets_file(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, "s")
            p.write_text("# comment\nIBKR_ACCOUNT_BOOST=\nMASSIVE_API_KEY= {} \nNTFY_URL=\n".format(SYNTHETIC_VALUE))
            self.assertEqual(tidata.read_key(str(p)), SYNTHETIC_VALUE)

    def test_a_missing_or_empty_key_is_refused_without_naming_a_value(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, "s")
            for text in ("NTFY_URL=\n", "MASSIVE_API_KEY=\n", "MASSIVE_API_KEY=   \n"):
                p.write_text(text)
                with self.assertRaises(tidata.Refused):
                    tidata.read_key(str(p))
            with self.assertRaises(tidata.Refused):
                tidata.read_key(str(Path(d, "absent")))
            with self.assertRaises(tidata.Refused):
                tidata.read_key(None)


class EngineLogTest(unittest.TestCase):
    def test_identity_and_configuration_come_from_the_durable_log(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, RUN + ".log")
            write_log(p, inputs=2)
            got = tidata.read_engine_log(str(p))
            boost = tidata.read_config(str(REPO / "deploy/etc/engines/boost.config"))
            chain = tuple(json.loads(line)["record"]["record_hash"] for line in p.read_text().splitlines()
                          if line.startswith('{"record"'))
            self.assertEqual(got, tidata.EngineLog("hash-boost", "boost/r1/test", RUN, boost,
                                                   "configuration:hash-boost@2026-03-13T21:00:00Z",
                                                   ("configuration:hash-boost", "input-2"), chain, None, 0))
            self.assertEqual(len(chain), 2)
            write_log(p, inputs=3, approval="operator.run.approved:1")
            self.assertEqual(tidata.read_engine_log(str(p)).identity, "operator.run.approved:1")

    def test_a_log_the_engine_wrote_gives_its_identity(self):
        # testdata/boost-fixture.log was written by cmd/engine's own LogWriter
        # from the shipped Boost configuration (data_job_log_fixture_test.go).
        path = REPO / "adapter/marketdata/tests/testdata/boost-fixture.log"
        lines = path.read_text().splitlines()
        header, envelope = json.loads(lines[0]), json.loads(lines[1])["record"]["envelope"]
        # Later groups too: an input followed by its decision, then an input,
        # numbered in one series and committed as the engine commits them.
        records = [json.loads(line)["record"] for line in lines[1:] if line.startswith('{"record"')]
        self.assertEqual([r["kind"] for r in records], ["input", "input", "decision", "input"])
        got = tidata.read_engine_log(str(path))
        self.assertEqual(got.configuration_hash, header["configuration_hash"])
        self.assertEqual(got.configuration_hash, envelope["configuration_hash"])
        self.assertEqual(got.strategy_version, header["strategy_version"])
        self.assertTrue(got.strategy_version.startswith("boost/"), got.strategy_version)
        self.assertEqual(got.run_id, "boost-fixture")
        self.assertEqual(got.boost, tidata.read_config(str(REPO / "deploy/etc/engines/boost.config")))

    def test_a_cleanly_stopped_log_reads_as_the_log_without_its_mark(self):
        # A clean stop ends the log with a mark that has no newline, so this
        # reader never reads it (ADR 0027, amended 2026-12-15).
        path = REPO / "adapter/marketdata/tests/testdata/boost-fixture.log"
        commit = json.loads(path.read_text().splitlines()[-1])["commit"]
        with tempfile.TemporaryDirectory() as d:
            marked = Path(d, path.name)
            marked.write_bytes(path.read_bytes() + json.dumps({"stopped": commit}, separators=(",", ":")).encode())
            self.assertEqual(tidata.read_engine_log(str(marked)), tidata.read_engine_log(str(path)))
            self.assertEqual(tidata.engine_log.head(str(marked)), tidata.engine_log.head(str(path)))

    def test_a_log_whose_configuration_input_is_not_committed_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, RUN + ".log")
            write_log(p)
            lines = p.read_text().splitlines()
            p.write_text("\n".join(lines[:-1]) + "\n")   # the configuration's commit is missing
            with self.assertRaises(tidata.Refused):
                tidata.read_engine_log(str(p))

    def test_a_first_input_that_is_not_the_runs_configuration_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, RUN + ".log")
            for fields in ({"type": "x"}, {"id": "configuration:hash-other"}):
                write_log(p, first_fields=fields)
                with self.assertRaisesRegex(tidata.Refused, "first input is not its configuration", msg=fields):
                    tidata.read_engine_log(str(p))
            write_log(p, config=dict(shipped_config(), strategy_id="momentum"))
            with self.assertRaisesRegex(tidata.Refused, "not a Boost configuration"):
                tidata.read_engine_log(str(p))

    def test_a_damaged_commit_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, RUN + ".log")
            for damage in (lambda c: c.pop("record_hash"), lambda c: c.update(record_hash=_digest("other")),
                           lambda c: c.update(extra=1)):
                write_log(p)
                lines = p.read_text().splitlines()
                commit = json.loads(lines[2])
                damage(commit["commit"])
                lines[2] = json.dumps(commit, separators=(",", ":"))
                p.write_text("\n".join(lines) + "\n")
                with self.assertRaises(tidata.Refused):
                    tidata.read_engine_log(str(p))

    def test_a_record_not_as_the_engine_writes_one_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, RUN + ".log")
            for damage in (lambda r: r.pop("record_hash"), lambda r: r.update(record_hash="sha256:short"),
                           lambda r: r.update(extra=1)):
                write_log(p)
                lines = p.read_text().splitlines()
                rec = json.loads(lines[1])
                damage(rec["record"])
                lines[1] = json.dumps(rec, separators=(",", ":"))
                p.write_text("\n".join(lines) + "\n")
                with self.assertRaises(tidata.Refused):
                    tidata.read_engine_log(str(p))

    def test_a_log_with_no_run_name_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, ".log")
            write_log(p)
            with self.assertRaises(tidata.Refused):
                tidata.read_engine_log(str(p))

    def test_an_unreadable_log_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, RUN + ".log")
            for text in ("", '{"journal_version":1}\n', "not json\n"):
                p.write_text(text)
                with self.assertRaises(tidata.Refused):
                    tidata.read_engine_log(str(p))
            write_log(p)
            lines = p.read_text().splitlines()
            p.write_text("\n".join([lines[0], lines[2]]) + "\n")   # a commit with no record
            with self.assertRaises(tidata.Refused):
                tidata.read_engine_log(str(p))
            with self.assertRaises(tidata.Refused):
                tidata.read_engine_log(str(Path(d, "absent.log")))
            q = Path(d, "run.journal")
            write_log(q)
            with self.assertRaises(tidata.Refused):   # the run is named by a .log file
                tidata.read_engine_log(str(q))
            write_log(p)
            p.write_text(p.read_text().replace('"log_version":1', '"log_version":2'))
            with self.assertRaises(tidata.Refused):
                tidata.read_engine_log(str(p))


class WarmUpTest(unittest.TestCase):
    def test_warm_up_syncs_the_chain_left_by_a_failed_write_on_install_and_reuse(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            directory = job.stream_dir()
            stream = directory / "boost-{}.jsonl".format(WARM)
            args = after_settle(WARM), "--backfill-from", BASE.isoformat()
            with mock.patch.object(encode, "write_stream", side_effect=OSError("write failed")):
                status, _, err = job.main(*args)
            self.assertEqual(status, 1, err)
            self.assertIn("write failed", err)
            self.assertTrue(directory.is_dir())
            self.assertFalse(stream.exists())

            for firing in ("install", "reuse"):
                with self.subTest(firing=firing), mock.patch.object(record, "_sync_dir") as sync:
                    status, out, err = job.main(*args)
                    self.assertEqual(status, 0, err)
                    self.assertEqual(out.strip(), str(stream))
                    self.assertEqual([Path(c.args[0]) for c in sync.call_args_list],
                                     [directory, directory.parent, job.streams, job.data])

    def test_a_failed_parent_sync_on_reuse_exits_1_and_keeps_the_stream(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            directory = job.stream_dir()
            stream = directory / "boost-{}.jsonl".format(WARM)
            args = after_settle(WARM), "--backfill-from", BASE.isoformat()
            status, _, err = job.main(*args)
            self.assertEqual(status, 0, err)
            before = stream.read_bytes()

            def sync(path):
                if Path(path) == directory.parent:
                    raise OSError(5, "EIO")

            with mock.patch.object(record, "_sync_dir", side_effect=sync):
                status, out, err = job.main(*args)
            self.assertEqual(status, 1, err)
            self.assertEqual(out, "")
            self.assertEqual(stream.read_bytes(), before)

    def test_a_streams_folder_whose_parent_is_missing_is_refused_before_any_folder_is_made(self):
        # Only the streams folder itself may be created: its parent is the last folder synced (ADR 0018).
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            missing = job.root / "missing"
            job.streams = missing / "streams"
            status, out, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())
            self.assertEqual(status, 1, err)
            self.assertEqual(out, "")
            self.assertIn("{} does not exist".format(missing), err)
            self.assertFalse(missing.exists())

    def test_first_warm_up_syncs_new_stream_directories_innermost_first_after_the_link(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            directory = job.stream_dir()
            stream = directory / "boost-{}.jsonl".format(WARM)
            synced = []

            def sync(path):
                if stream.exists():
                    synced.append(Path(path))

            with mock.patch.object(record, "_sync_dir", side_effect=sync):
                status, _, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())
            self.assertEqual(status, 0, err)
            self.assertEqual(synced, [directory, directory.parent, job.streams, job.data])

    def test_first_warm_up_parent_sync_failure_takes_precedence_over_cleanup_failure(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            directory = job.stream_dir()
            directory.parent.mkdir(parents=True)
            stream = directory / "boost-{}.jsonl".format(WARM)
            removal = OSError(13, "EACCES")

            def remove(path, original=os.remove):
                if Path(path).parent == directory:
                    raise removal
                original(path)

            def sync(path):
                if Path(path) == directory.parent:
                    raise OSError(5, "EIO")

            with mock.patch.object(os, "remove", side_effect=remove), \
                    mock.patch.object(record, "_sync_dir", side_effect=sync):
                with self.assertRaises(record.NotDurable) as caught:
                    tidata.run(str(job.data), str(job.streams), str(job.config), str(job.log), SYNTHETIC_VALUE,
                               lambda: after_settle(WARM), tidata.steps.SETTLE, backfill_from=BASE,
                               client_factory=job.factory)
            self.assertEqual(Path(caught.exception.path), stream)
            self.assertIs(caught.exception.__cause__, removal)
            self.assertTrue(job.envelopes(WARM))

    def test_bad_action_page_leaves_no_coverage_or_stream_and_the_retry_fetches_again(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            args = (after_settle(WARM), "--backfill-from", BASE.isoformat())
            with mock.patch.object(job.client, "all_dividends", return_value=[{"status": "OK", "count": 1}]):
                status, _, err = job.main(*args)
            self.assertEqual(status, 1, err)
            self.assertIn("ti-data refused:", err)
            self.assertFalse(list(job.data.glob("splits_*.json")))
            self.assertFalse(list(job.data.glob("dividends_*.json")))
            self.assertFalse(list(job.stream_dir().glob("*.jsonl")))
            job.client.calls.clear()
            status, _, err = job.main(*args)
            self.assertEqual(status, 0, err)
            self.assertEqual([call[0] for call in job.client.calls], ["splits", "dividends"])
            self.assertTrue(job.envelopes(WARM))

    def test_the_warm_up_records_the_history_and_writes_the_first_stream(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            status, out, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())
            self.assertEqual(status, 0, err)
            path = job.stream_dir() / "boost-{}.jsonl".format(WARM)
            self.assertEqual(out.strip(), str(path))
            sessions = nyse_calendar.sessions(BASE, WARM)
            self.assertEqual([c for c in job.client.calls if c[0] == "grouped"],
                             [("grouped", d) for d in reversed(sessions)])
            self.assertIn(("splits", BASE + dt.timedelta(days=1), WARM), job.client.calls)
            stream = job.envelopes(WARM)
            bars = [e for e in stream if e["type"] == "market.bar.completed"]
            closes = [e for e in stream if e["type"] == "market.session.closed"]
            self.assertEqual([e["payload"]["instrument_id"] for e in bars], ["SPY"] * len(sessions))
            self.assertEqual(len(closes), len(sessions))
            self.assertEqual({e["type"] for e in stream}, {"market.bar.completed", "market.session.closed"})
            # A stream file numbers its envelopes from 1: the position in the file, not the engine's
            # sequence, which the deliverer assigns at send time.
            self.assertEqual([e["sequence"] for e in stream], list(range(1, 1 + len(stream))))
            self.assertEqual({(e["configuration_hash"], e["strategy_version"], e["correlation_id"])
                              for e in stream}, {("hash-boost", "boost/r1/test", RUN)})
            self.assertEqual({e["payload"]["adjusted_base"] for e in bars}, {BASE.isoformat()})
            self.assertNotIn(SYNTHETIC_VALUE, out + err)
            for p in job.root.rglob("*"):
                if p.is_file() and p != job.env_file:
                    self.assertNotIn(SYNTHETIC_VALUE, p.read_text())

    def test_the_stream_satisfies_the_go_validators(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            self.assertEqual(job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())[0], 0)
            job.main(after_settle(D(2026, 3, 16)))
            for day in (WARM, D(2026, 3, 16)):
                result = go_check(job.stream_dir() / "boost-{}.jsonl".format(day))
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn("envelopes valid", result.stdout)

    def test_the_warm_up_must_start_at_the_configured_warm_up_start(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            status, _, err = job.main(after_settle(WARM), "--backfill-from", "2026-03-03")
            self.assertEqual(status, 1)
            self.assertIn("warm_up_start", err)
            self.assertEqual(job.made, 0)
            self.assertFalse(job.data.exists())

    def test_a_history_too_short_for_the_indicators_is_refused(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root, trend_days=200)
            status, _, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())
            self.assertEqual(status, 1)
            self.assertIn("200", err)
            self.assertFalse(job.stream_dir().exists())

    def test_a_trading_day_massive_returns_empty_writes_no_stream(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            job.client.empty = {D(2026, 3, 5)}
            status, _, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())
            self.assertEqual(status, 1)
            self.assertIn("2026-03-05", err)
            self.assertFalse(job.stream_dir().exists())

    def test_the_daily_job_refuses_until_the_warm_up_has_run(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            status, _, err = job.main(after_settle(WARM))
            self.assertEqual(status, 1)
            self.assertIn("--backfill-from {}".format(BASE), err)
            self.assertEqual(job.made, 0)
            self.assertFalse(job.data.exists())


class DailyTest(unittest.TestCase):
    def warmed(self, root):
        job = Job(root)
        status, _, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())
        self.assertEqual(status, 0, err)
        job.client.calls.clear()
        return job

    def assert_broken_chain_refused(self, job, sequence, day, *extra):
        lines = job.log.read_text().splitlines(keepends=True)
        index = 2 * sequence - 1  # write_log writes one record and one commit per input.
        lines[index] = lines[index].replace('"source":"engine"', '"source":"edited"')
        job.log.write_text("".join(lines))
        self.assertEqual(tidata.engine_log.read(str(job.log)).chain_break, sequence)
        files, made = job.files(), job.made
        with mock.patch.object(tidata, "read_config", wraps=tidata.read_config) as config, \
                mock.patch.object(tidata, "stream_run", wraps=tidata.stream_run) as folder:
            status, out, err = job.main(after_settle(day), *extra)
        self.assertEqual(status, 1, out or err)
        self.assertIn(str(job.log), err)
        self.assertIn("record hash chain at record {}".format(sequence), err)
        config.assert_not_called()
        folder.assert_not_called()
        self.assertEqual(job.made, made)
        self.assertEqual(job.files(), files)

    def test_broken_chain_in_own_folder_refuses_daily_stream(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            self.assert_broken_chain_refused(job, 1, D(2026, 3, 16))

    def test_broken_chain_refuses_warm_up(self):
        with tempfile.TemporaryDirectory() as root:
            self.assert_broken_chain_refused(Job(root), 1, WARM, "--backfill-from", BASE.isoformat())

    def test_broken_chain_after_valid_resume_prefix_refuses_daily_stream(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            job.write_log(inputs=2)
            prefix = job.log.read_bytes()
            job.log = Path(root, "run-resumed.log")
            job.write_log(inputs=3)
            self.assertTrue(job.log.read_bytes().startswith(prefix))
            self.assert_broken_chain_refused(job, 3, D(2026, 3, 16))

    def test_the_next_session_is_its_own_stream_numbered_from_one(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            status, out, err = job.main(after_settle(D(2026, 3, 16)))
            self.assertEqual(status, 0, err)
            self.assertEqual(out.strip(), str(job.stream_dir() / "boost-2026-03-16.jsonl"))
            self.assertEqual([c for c in job.client.calls if c[0] == "grouped"], [("grouped", D(2026, 3, 16))])
            stream = job.envelopes(D(2026, 3, 16))
            self.assertEqual([e["type"] for e in stream], ["market.bar.completed", "market.session.closed"])
            self.assertEqual([e["sequence"] for e in stream], [1, 2])
            self.assertEqual(stream[0]["payload"]["raw"]["close"], spy(D(2026, 3, 16))["c"])

    def test_inputs_the_engine_commits_between_two_files_do_not_change_the_next(self):
        # The engine's sequence is global across sources (the Run approval,
        # fills, snapshots): a file never claims one, so another source's
        # input committed between two files cannot collide with it.
        with tempfile.TemporaryDirectory() as root, tempfile.TemporaryDirectory() as other:
            job = self.warmed(root)
            alone = self.warmed(other)
            job.write_log(inputs=7)
            self.assertEqual(job.main(after_settle(D(2026, 3, 16)))[0], 0)
            self.assertEqual(alone.main(after_settle(D(2026, 3, 16)))[0], 0)
            self.assertEqual((job.stream_dir() / "boost-2026-03-16.jsonl").read_bytes(),
                             (alone.stream_dir() / "boost-2026-03-16.jsonl").read_bytes())

    def test_missed_sessions_are_caught_up_in_one_stream(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            status, _, err = job.main(after_settle(D(2026, 3, 18)))
            self.assertEqual(status, 0, err)
            stream = job.envelopes(D(2026, 3, 18))
            self.assertEqual([e["id"] for e in stream if e["type"] == "market.session.closed"],
                             ["marketdata:session-closed:2026-03-{}".format(d) for d in (16, 17, 18)])

    def test_a_second_run_writes_the_same_bytes_and_records_nothing(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            now = after_settle(D(2026, 3, 16))
            self.assertEqual(job.main(now)[0], 0)
            path = job.stream_dir() / "boost-2026-03-16.jsonl"
            before, files = path.read_bytes(), job.files()
            refuse = mock.Mock(side_effect=AssertionError("a second run fetched"))
            status, out, err = job.main(now, factory=refuse)
            self.assertEqual(status, 0, err)
            self.assertEqual(out.strip(), str(path))
            self.assertEqual(path.read_bytes(), before)
            self.assertEqual(job.files(), files)
            # A holiday or weekend run finds the last session already written.
            status, _, err = job.main(dt.datetime(2026, 3, 21, 21, 0, tzinfo=UTC),
                                      "--session", "2026-03-16", factory=refuse)
            self.assertEqual(status, 0, err)

    def test_the_warm_up_run_twice_is_also_idempotent(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            path = job.stream_dir() / "boost-{}.jsonl".format(WARM)
            before = path.read_bytes()
            job.write_log(inputs=3)   # the engine has taken inputs since; the file is unchanged
            refuse = mock.Mock(side_effect=AssertionError("fetched"))
            status, _, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat(), factory=refuse)
            self.assertEqual(status, 0, err)
            self.assertEqual(path.read_bytes(), before)

    def test_a_stream_that_differs_from_its_recordings_is_refused(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            now = after_settle(D(2026, 3, 16))
            job.main(now)
            path = job.stream_dir() / "boost-2026-03-16.jsonl"
            path.write_text(path.read_text().replace('"source":"marketdata"', '"source":"other"', 1))
            status, _, err = job.main(now)
            self.assertEqual(status, 1)
            self.assertIn(str(path), err)

    def test_a_new_engine_identity_against_an_old_stream_is_refused(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            job.write_log(configuration_hash="hash-other")
            status, _, err = job.main(after_settle(WARM))
            self.assertEqual(status, 1)
            self.assertIn("differs", err)

    def test_a_crash_resume_writes_on_in_the_first_runs_folder_under_its_name(self):
        # engine -resume under a new TI_RUN: the new log holds the crashed
        # log's records, so the run's identity carries over, and the run
        # keeps the folder its warm-up made (ADR 0027, the restart model).
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            job.write_log(inputs=3)   # the first run took its warm-up, then crashed
            resumed = Path(root, "run-2026-03-16-resumed.log")
            resumed.write_bytes(job.log.read_bytes())
            job.log = resumed
            status, out, err = job.main(after_settle(D(2026, 3, 16)))
            self.assertEqual(status, 0, err)
            self.assertEqual(out.strip(), str(job.stream_dir() / "boost-2026-03-16.jsonl"))
            self.assertEqual({e["correlation_id"] for e in job.envelopes(D(2026, 3, 16))}, {RUN})
            self.assertEqual(sorted(p.name for p in (job.streams / "boost").iterdir()), [RUN])
            # A resume of the resume keeps it too.
            again = Path(root, "run-2026-03-17-resumed.log")
            again.write_bytes(resumed.read_bytes())
            job.log = again
            status, out, err = job.main(after_settle(D(2026, 3, 17)))
            self.assertEqual(status, 0, err)
            self.assertEqual(out.strip(), str(job.stream_dir() / "boost-2026-03-17.jsonl"))

    def test_a_fresh_run_after_an_earlier_one_needs_its_own_warm_up(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            job.log = Path(root, "run-b.log")
            write_log(job.log, config=job.cfg, inputs=2, approval="operator.run.approved:fresh")
            status, _, err = job.main(after_settle(D(2026, 3, 16)))
            self.assertEqual(status, 1)
            self.assertIn("run run-b has no stream yet", err)
            status, out, err = job.main(after_settle(D(2026, 3, 16)), "--backfill-from", BASE.isoformat())
            self.assertEqual(status, 0, err)
            self.assertEqual(out.strip(), str(job.streams / "boost" / "run-b" / "boost-2026-03-16.jsonl"))

    def test_two_stream_folders_of_one_run_are_refused(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            twin = Path(root, "run-twin.log")
            twin.write_bytes(job.log.read_bytes())
            (job.streams / "boost" / "run-twin").mkdir()
            job.log = Path(root, "run-c.log")
            job.log.write_bytes(twin.read_bytes())
            made = job.made
            status, _, err = job.main(after_settle(D(2026, 3, 16)))
            self.assertEqual(status, 1)
            self.assertIn(str(job.stream_dir()), err)
            self.assertIn(str(job.streams / "boost" / "run-twin"), err)
            self.assertEqual(job.made, made, "nothing is fetched")

    def assert_stops_for_the_owner(self, err):
        """A log of the engine that cannot be trusted stops the job for the owner, never a backup restore: the only
        backup is a whole-server snapshot, which rolls back both accounts (manual, Server, "Backups")."""
        self.assertIn("write nothing", err)
        self.assertIn("stop every data timer", err)
        self.assertIn("bring it to the owner", err)
        self.assertIn("never restore a server snapshot for it", err)
        self.assertNotIn("backup", err.replace("whole-server", ""))
        self.assertIn('(docs/manual/market-data.md, "A crash resume")', err)

    def test_a_log_holding_history_with_no_first_run_log_stops_for_the_owner(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            job.write_log(inputs=3, later_type="market.session.closed")
            status, _, err = job.main(after_settle(D(2026, 3, 16)))
            self.assertEqual(status, 1)
            self.assertIn("already holds", err)
            self.assert_stops_for_the_owner(err)

    def test_logs_that_cannot_be_matched_to_a_run_stop_for_the_owner(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            Path(root, "run-x.log").write_text("not json\n")
            (job.streams / "boost" / "run-x").mkdir()
            status, _, err = job.main(after_settle(D(2026, 3, 16)))
            self.assertEqual(status, 1)
            self.assertIn("cannot be matched to any run", err)
            self.assert_stops_for_the_owner(err)
            # The owner stop holds whatever the logs turn out to be, not only for a crash resume (manual, Market
            # data, "A crash resume").
            self.assertIn("no warm-up is to be run for this run's name; write nothing, stop every data timer", err)
            # Moving an old run's folder and log aside is the owner's decision, made after the stop.
            self.assertIn("bring it to the owner, who decides what is done with them: if this run is a crash "
                          "resume, the owner finds its first run's log as the engine wrote it; only if a log is an "
                          "old run's and its run has ended does the owner move the folder out of", err)

    def test_the_warning_for_a_folder_skipped_carries_the_owner_stop_of_the_refusal(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            Path(root, "run-x.log").write_text("not json\n")
            (job.streams / "boost" / "run-x").mkdir()
            warnings = []
            with self.assertRaises(tidata.Refused):
                tidata.stream_run(str(job.streams / "boost"), str(job.log), tidata.read_engine_log(str(job.log)),
                                  warn=warnings.append)
            self.assertEqual(len(warnings), 1)
            self.assertTrue(warnings[0].startswith("stream folder {} skipped: its log's first records cannot be "
                                                   "read, so it cannot be matched to any run (".format(
                                                       job.streams / "boost" / "run-x")), warnings[0])
            self.assertIn("): write nothing, stop every data timer, keep the logs and folders as they are and bring "
                          "it to the owner, who decides what is done with them", warnings[0])
            self.assertIn("only if a log is an old run's and its run has ended does the owner move the folder out "
                          "of", warnings[0])
            self.assertNotIn("Once its run has ended", warnings[0])

    def test_a_named_log_that_cannot_be_read_stops_for_the_owner(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            lines = job.log.read_text().splitlines(keepends=True)
            lines[-2] = lines[-2].replace('"source":"engine"', '"source":"edited"')
            Path(root, "run-y.log").write_text("".join(lines))
            (job.streams / "boost" / "run-y").mkdir()
            Path(root, "run-c.log").write_bytes(job.log.read_bytes())
            job.log = Path(root, "run-c.log")
            status, _, err = job.main(after_settle(D(2026, 3, 16)))
            self.assertEqual(status, 1)
            self.assertIn("names this run in its first records but cannot be read", err)
            self.assertIn("run-y.log", err)
            self.assertIn(str(job.streams / "boost" / "run-y"), err)
            self.assert_stops_for_the_owner(err)
            self.assertEqual(err.count("bring it to the owner"), 1, err)

    def test_a_named_log_unreadable_after_its_head_stops_for_the_owner_once(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            write_log(Path(root, "run-y.log"), config=job.cfg, inputs=3)
            lines = Path(root, "run-y.log").read_text().splitlines(keepends=True)
            lines[-2] = "not json\n"  # the third input's record, after the head's two commits
            Path(root, "run-y.log").write_text("".join(lines))
            (job.streams / "boost" / "run-y").mkdir()
            Path(root, "run-c.log").write_bytes(job.log.read_bytes())
            job.log = Path(root, "run-c.log")
            status, _, err = job.main(after_settle(D(2026, 3, 16)))
            self.assertEqual(status, 1)
            self.assertIn("names this run in its first records but cannot be read", err)
            self.assertIn("Never edit it", err)
            self.assert_stops_for_the_owner(err)
            self.assertEqual(err.count("bring it to the owner"), 1, err)

    def test_an_unsettled_session_is_refused_and_nothing_is_written(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            files = job.files()
            status, _, err = job.main(after_settle(D(2026, 3, 16), 59), "--session", "2026-03-16")
            self.assertEqual(status, 1)
            self.assertIn("not recordable before", err)
            self.assertEqual(job.made, 1)   # the warm-up's
            self.assertEqual(job.files(), files)

    def test_a_missing_key_is_refused_and_nothing_is_written(self):
        for env_text in (None, "", "MASSIVE_API_KEY=\n", "NTFY_URL=x\n"):
            with tempfile.TemporaryDirectory() as root:
                job = Job(root, env_text=env_text)
                status, out, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())
                self.assertEqual(status, 1)
                self.assertIn("MASSIVE_API_KEY", err)
                self.assertEqual(job.made, 0)
                self.assertFalse(job.data.exists())

    def test_a_missing_recording_in_the_history_writes_no_stream(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            os.remove(job.data / "grouped_2026-03-05.json")
            status, _, err = job.main(after_settle(D(2026, 3, 16)))
            self.assertEqual(status, 1)
            self.assertIn("2026-03-05", err)
            self.assertFalse((job.stream_dir() / "boost-2026-03-16.jsonl").exists())
            self.assertEqual(sorted(os.listdir(job.stream_dir())), ["boost-{}.jsonl".format(WARM)])

    def test_a_missing_engine_log_is_refused(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            os.remove(job.log)
            status, _, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())
            self.assertEqual(status, 1)
            self.assertIn(str(job.log), err)
            self.assertFalse(job.data.exists())

    def test_the_action_windows_keep_covering_the_span(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            self.assertEqual(job.main(after_settle(D(2026, 3, 16)))[0], 0)
            splits = [c for c in job.client.calls if c[0] == "splits"]
            self.assertEqual(len(splits), 1)
            first, last = splits[0][1], splits[0][2]
            self.assertEqual(last, D(2026, 3, 16))
            self.assertLessEqual(first, WARM + dt.timedelta(days=1))
            self.assertGreater(first, BASE)


# The Boost stream's bytes for the Job fixture's warm-up and its first daily
# file, as the Boost-only job wrote them before the job also wrote the
# momentum engines' streams: Boost's path must not change by a byte.
BOOST_WARM_UP_SHA256 = "a716c71c823a66828ba33fd3ff16ec252bb45566dd8d1da9e99ca1205657bd31"
BOOST_DAILY_SHA256 = "01e90bc303fb846001f54929a2ed2752b6b759487499348e5390b99cf977f28f"


class BoostBytesTest(unittest.TestCase):
    def test_the_boost_warm_up_and_daily_files_are_the_recorded_bytes(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            self.assertEqual(job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())[0], 0)
            self.assertEqual(job.main(after_settle(D(2026, 3, 16)))[0], 0)
            digest = lambda day: hashlib.sha256((job.stream_dir() / "boost-{}.jsonl".format(day)).read_bytes()).hexdigest()
            self.assertEqual((digest(WARM), digest(D(2026, 3, 16))), (BOOST_WARM_UP_SHA256, BOOST_DAILY_SHA256))


class BoostRetractionTest(unittest.TestCase):
    """The job on a session the exchange cancelled (docs/manual/market-data.md, "A session the exchange cancels"):
    with the retraction recorded and Massive's clean empty answer for the day, the next file steps over it; without
    either the job writes no file past it, and a retraction of a day already written stops the job for a person."""

    CANCELLED = D(2026, 3, 17)   # a Tuesday; the fake vendor serves no bars for it, as for a day with no trading

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.job = Job(self.tmp.name)
        self.job.client.empty = {self.CANCELLED}

    def tearDown(self):
        self.tmp.cleanup()

    def retract(self, day, at="2026-03-17T12:00:00Z"):
        encode.record_retraction(str(self.job.data), day, "NYSE closed (synthetic)", recorded_at=at)

    def fire(self, day, *extra):
        status, out, self.err = self.job.main(after_settle(day), *extra)
        self.assertEqual(status, 0, self.err)
        return out.strip()

    def stepped(self):
        """The stderr lines of the last firing that name a cancelled day stepped over."""
        return [line for line in self.err.splitlines() if "stepped over" in line]

    def refused(self, day, *extra):
        before = self.written()
        status, out, err = self.job.main(after_settle(day), *extra)
        self.assertEqual(status, 1, out)
        self.assertEqual(self.written(), before, "a refusal neither writes nor rewrites a file")
        return err

    def warm(self):
        self.fire(WARM, "--backfill-from", BASE.isoformat())

    def written(self):
        folder = self.job.stream_dir()
        return {p.name: p.read_bytes() for p in folder.iterdir()} if folder.exists() else {}

    def path(self, day):
        return str(self.job.stream_dir() / "boost-{}.jsonl".format(day))

    def closes(self, day):
        return [e["id"].rsplit(":", 1)[1] for e in self.job.envelopes(day) if e["type"] == "market.session.closed"]

    def asked(self):
        return [c[1] for c in self.job.client.calls if c[0] == "grouped"]

    def test_the_cancelled_latest_session_writes_nothing_and_the_next_file_steps_over_it(self):
        self.warm()
        self.assertEqual(self.fire(D(2026, 3, 16)), self.path("2026-03-16"))
        before = self.written()
        self.retract(self.CANCELLED)
        for extra in ((), ("--session", "2026-03-17")):
            self.assertEqual(self.fire(self.CANCELLED, *extra), self.path("2026-03-16"))
            self.assertEqual(self.written(), before)
            self.assertEqual(len(self.stepped()), 1, self.err)
            self.assertIn("2026-03-17", self.stepped()[0])
        self.assertEqual(self.fire(D(2026, 3, 18)), self.path("2026-03-18"))
        self.assertEqual(self.closes("2026-03-18"), ["2026-03-18"])
        self.assertEqual(len(self.stepped()), 1, self.err)
        self.assertEqual(self.asked().count(self.CANCELLED), 3, "asked once by each firing that steps over it")
        self.assertFalse((self.job.data / "grouped_2026-03-17.json").exists(), "nothing is recorded for the day")
        after = self.written()
        self.assertEqual({k: after[k] for k in before}, before)
        # Every later firing checks the files again over the skipped day.
        self.assertEqual(self.fire(D(2026, 3, 18)), self.path("2026-03-18"))
        self.assertEqual(self.fire(D(2026, 3, 19)), self.path("2026-03-19"))
        self.assertEqual(self.written()["boost-2026-03-18.jsonl"], after["boost-2026-03-18.jsonl"])
        self.assertEqual(self.asked().count(self.CANCELLED), 3, "not asked again once a file is written past it")
        self.assertEqual(self.stepped(), [])

    def test_a_catch_up_over_the_cancelled_day_skips_it(self):
        self.warm()
        self.retract(self.CANCELLED)
        self.fire(D(2026, 3, 18))
        self.assertEqual(self.closes("2026-03-18"), ["2026-03-16", "2026-03-18"])
        self.assertEqual([e["sequence"] for e in self.job.envelopes("2026-03-18")], [1, 2, 3, 4])
        self.assertEqual(self.asked().count(self.CANCELLED), 1)
        self.assertEqual(self.job.made, 2, "one client a firing, so its pacing covers the question too")

    def test_the_file_before_the_cancelled_day_is_written_late_under_its_own_name(self):
        self.warm()
        self.retract(self.CANCELLED)
        self.assertEqual(self.fire(self.CANCELLED), self.path("2026-03-16"))
        self.assertEqual(self.closes("2026-03-16"), ["2026-03-16"])

    def test_without_a_retraction_the_missing_day_is_refused(self):
        self.warm()
        self.assertIn("2026-03-17", self.refused(self.CANCELLED))
        self.assertIn("2026-03-17", self.refused(D(2026, 3, 18)))
        self.retract(D(2026, 3, 19))
        self.assertIn("2026-03-17", self.refused(D(2026, 3, 18)), "another day's retraction excuses nothing")

    def test_a_warm_up_over_a_cancelled_day_skips_it_and_counts_only_real_sessions(self):
        cancelled = D(2026, 3, 5)
        self.job.client.empty = {cancelled}
        self.job.data.mkdir()
        self.retract(cancelled)
        self.warm()
        self.assertEqual(len(self.closes(WARM)), 9)
        self.assertNotIn(str(cancelled), self.closes(WARM))
        self.assertEqual(self.asked().count(cancelled), 1)
        self.assertNotIn(D(2026, 2, 27), self.asked(), "the cancelled day is not made up from before the warm-up")
        with tempfile.TemporaryDirectory() as root:
            self.job = Job(root, trend_days=10)   # ten sessions by the rules, nine real ones
            self.job.data.mkdir()
            self.retract(cancelled)
            self.assertIn("holds 9 sessions; the indicators need 10",
                          self.refused(WARM, "--backfill-from", BASE.isoformat()))

    def test_a_cancelled_warm_up_start_is_refused_before_anything_is_fetched(self):
        self.job.data.mkdir()
        self.retract(BASE)
        self.assertIn("warm_up_start 2026-03-02 is retracted", self.refused(WARM, "--backfill-from", BASE.isoformat()))
        self.assertEqual(self.job.client.calls, [])

    def test_a_retraction_after_the_days_bar_was_written_stops_the_job(self):
        # The engine may have read the file, so it is never rewritten: refused on the day's own firing and on
        # every later one, whether the bars are still recorded (two records disagree) or were taken away.
        self.warm()
        self.fire(D(2026, 3, 16))
        self.retract(D(2026, 3, 16))
        for day in (D(2026, 3, 16), self.CANCELLED + dt.timedelta(days=1)):
            self.job.client.empty = set()
            err = self.refused(day)
            self.assertIn("2026-03-16 is retracted, but its grouped bars are recorded", err)
            self.assertIn("a person", err)
        os.remove(self.job.data / "grouped_2026-03-16.json")
        for day in (D(2026, 3, 16), D(2026, 3, 18)):
            err = self.refused(day)
            self.assertIn(self.path("2026-03-16"), err)
            self.assertIn("a person", err)

    def test_a_retracted_day_inside_a_written_file_stops_the_job(self):
        self.warm()
        self.retract(D(2026, 3, 10))
        err = self.refused(D(2026, 3, 16))
        self.assertIn("2026-03-10 is retracted, but its grouped bars are recorded", err)
        self.assertIn("a person", err)

    def test_a_retraction_of_a_day_that_traded_is_refused_and_no_file_is_written(self):
        # A mistyped date: Massive has the day's bars, so the retraction is wrong. Skipping a real session would
        # lose its close for the life of the run.
        self.warm()
        self.fire(D(2026, 3, 16))
        self.job.client.empty = set()
        self.retract(self.CANCELLED, at="2026-03-16T12:00:00Z")
        for day in (self.CANCELLED, D(2026, 3, 18)):
            err = self.refused(day)
            self.assertIn("2026-03-17 is retracted, but Massive has bars for it", err)
            self.assertIn("a person", err)
            self.assertNotIn("stepped over", err)
        self.assertFalse((self.job.data / "grouped_2026-03-17.json").exists())

    def test_a_warm_up_over_a_retracted_day_that_traded_is_refused(self):
        self.job.data.mkdir()
        self.retract(D(2026, 3, 5))
        self.assertIn("2026-03-05 is retracted, but Massive has bars for it",
                      self.refused(WARM, "--backfill-from", BASE.isoformat()))

    def test_a_closure_the_plan_no_longer_serves_stops_a_warm_up_but_no_daily_firing(self):
        # A closure older than the free plan's two-year window, the 403 a stand-in for Massive's refusal: every
        # session and action is recorded already, yet the warm-up of a new run still asks about the closure.
        closure = D(2026, 3, 5)
        self.job.client.empty = {closure}
        self.job.data.mkdir()
        self.retract(closure)
        self.warm()
        self.job.client = Forbidden([closure])
        self.assertEqual(self.fire(D(2026, 3, 16)), self.path("2026-03-16"))
        self.assertEqual(self.asked().count(closure), 0, "a daily firing asks only about days after its last file")
        shutil.rmtree(self.job.stream_dir())
        self.job.client = Forbidden([closure])
        err = self.refused(D(2026, 3, 16), "--backfill-from", BASE.isoformat())
        self.assertIn("HTTP 403", err)
        self.assertIn("2026-03-05", err)
        self.assertEqual(self.asked(), [closure], "refused at the closure, with nothing else fetched")

    def test_only_a_clean_empty_answer_confirms_the_cancelled_day(self):
        self.warm()
        self.fire(D(2026, 3, 16))
        self.retract(self.CANCELLED)
        for answer in ({}, None, [], {"status": "OK"}, {"status": "DELAYED", "resultsCount": 0}, {"resultsCount": 0},
                       {"status": "OK", "resultsCount": 3}, {"status": "OK", "resultsCount": False},
                       {"status": "OK", "resultsCount": 0, "results": "none"},
                       {"status": "OK", "resultsCount": 0, "results": {}},
                       {"status": "OK", "resultsCount": 0, "results": [], "next_url": False},
                       {"status": "OK", "resultsCount": 0, "results": None}):
            for day in (self.CANCELLED, D(2026, 3, 18)):
                with self.subTest(answer=answer, day=day):
                    self.job.client, _, _ = make_client(answer)
                    err = self.refused(day)
                    self.assertIn("Refused: Massive's answer for 2026-03-17, which is retracted, "
                                  "does not confirm that the day had no trading", err)
        empty = {"status": "OK", "results": []}
        following = D(2026, 3, 18)
        self.job.client, _, _ = make_client(dict(empty, resultsCount=0), FakeMassive().grouped(following), empty, empty)
        self.assertEqual(self.fire(following), self.path("2026-03-18"))

    def test_an_error_for_the_cancelled_day_is_no_confirmation(self):
        self.warm()
        self.fire(D(2026, 3, 16))
        self.retract(self.CANCELLED)
        for status in (None, 429, 500):   # None: no HTTP answer at all, a network error
            self.job.client = Forbidden([self.CANCELLED], status=status)
            for day in (self.CANCELLED, D(2026, 3, 18)):
                with self.subTest(status=status, day=day):
                    self.assertIn("2026-03-17", self.refused(day))
        # The free plan's 403: a later session's firing is refused, the day's own waits for the last morning firing.
        self.job.client = Forbidden([self.CANCELLED])
        self.assertIn("HTTP 403", self.refused(D(2026, 3, 18)))
        before = self.written()
        status, out, err = self.job.main(morning(D(2026, 3, 18), 6))
        self.assertEqual((status, out), (0, ""), err)
        self.assertIn("session 2026-03-17 is not available yet", err)
        self.assertNotIn("stepped over", err)
        self.assertEqual(self.written(), before)
        status, out, err = self.job.main(morning(D(2026, 3, 18), 8))
        self.assertEqual((status, out), (1, ""), err)
        self.assertIn("Massive still refuses session 2026-03-17", err)
        self.assertEqual(self.written(), before)

    def test_a_403_for_the_last_real_session_before_a_cancelled_day_is_that_sessions_wait_then_refusal(self):
        # 03-17 is cancelled and 03-16's file is still missing. On the morning of 03-17 the plan may not serve
        # 03-16 yet: a wait. By the morning after the cancelled day it should: the refusal says the plan does not
        # serve the latest real session, as for any latest session, not a bare HTTP error.
        self.warm()
        self.retract(self.CANCELLED, at="2026-03-16T12:00:00Z")
        self.job.client = Forbidden([D(2026, 3, 16)])
        self.job.client.empty = {self.CANCELLED}
        before = self.written()
        status, out, err = self.job.main(morning(self.CANCELLED, 6))
        self.assertEqual((status, out), (0, ""), err)
        self.assertIn("session 2026-03-16 is not available yet", err)
        status, out, err = self.job.main(morning(D(2026, 3, 18), 6))
        self.assertEqual((status, out), (1, ""), err)
        self.assertIn("Massive still refuses session 2026-03-16", err)
        self.assertEqual(self.written(), before)

    def test_bars_recorded_on_the_cancelled_latest_day_refuse_the_firing(self):
        self.warm()
        self.fire(D(2026, 3, 16))
        record.write(str(self.job.data), {"kind": "grouped", "source": "massive", "session": "2026-03-17",
                                          "fetched_at": "2026-03-17T22:00:00Z", "adjusted": False,
                                          "bars": [spy(self.CANCELLED)]})
        self.retract(self.CANCELLED)
        self.assertIn("2026-03-17 is retracted, but its grouped bars are recorded", self.refused(self.CANCELLED))


class ReverifyTest(unittest.TestCase):
    """Before a new file is written, every file already written for the run
    must still re-encode byte for byte; otherwise nothing is written."""

    def daily(self, root):
        job = Job(root)
        self.assertEqual(job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())[0], 0)
        self.assertEqual(job.main(after_settle(D(2026, 3, 16)))[0], 0)
        job.client.calls.clear()
        return job

    def assert_refused_naming(self, job, now, path):
        files = sorted(os.listdir(job.stream_dir()))
        status, out, err = job.main(now)
        self.assertEqual(status, 1, out)
        self.assertIn(str(path), err)
        self.assertIn("a person", err)
        self.assertEqual(sorted(os.listdir(job.stream_dir())), files)

    def test_a_dividend_recorded_late_inside_a_written_file_stops_the_job(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            job.client.dividends = [{"id": "DIV1", "ticker": "SPY", "ex_dividend_date": "2026-03-10",
                                     "currency": "USD", "cash_amount": 1.0}]
            self.assert_refused_naming(job, after_settle(D(2026, 3, 17)), job.stream_dir() / "boost-{}.jsonl".format(WARM))
            self.assertIn(("dividends", D(2026, 3, 3), D(2026, 3, 17)), job.client.calls)

    def test_an_ordinary_dividend_after_a_delivered_file_leaves_every_earlier_file_unchanged(self):
        # Forward adjustment: an action changes only the sessions on and
        # after its ex-date, so the next quarterly ex-date never stops the job.
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            before = {p.name: p.read_bytes() for p in job.stream_dir().iterdir()}
            job.client.dividends = [{"id": "DIV1", "ticker": "SPY", "ex_dividend_date": "2026-03-17",
                                     "currency": "USD", "cash_amount": 1.0}]
            status, _, err = job.main(after_settle(D(2026, 3, 17)))
            self.assertEqual(status, 0, err)
            self.assertEqual({n: (job.stream_dir() / n).read_bytes() for n in before}, before)
            bar = job.envelopes(D(2026, 3, 17))[0]["payload"]
            prior = spy(D(2026, 3, 16))["c"]
            self.assertAlmostEqual(bar["adjusted"]["close"], bar["raw"]["close"] * prior / (prior - 1.0))
            self.assertEqual(bar["split_adjusted"]["close"], bar["raw"]["close"])
            status, _, err = job.main(after_settle(D(2026, 3, 18)))   # and the run after it
            self.assertEqual(status, 0, err)

    def test_an_ordinary_split_after_a_delivered_file_leaves_every_earlier_file_unchanged(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            before = {p.name: p.read_bytes() for p in job.stream_dir().iterdir()}
            job.client.splits_rows = [{"id": "SPL1", "ticker": "SPY", "execution_date": "2026-03-17",
                                       "split_from": 1, "split_to": 2}]
            status, _, err = job.main(after_settle(D(2026, 3, 17)))
            self.assertEqual(status, 0, err)
            self.assertEqual({n: (job.stream_dir() / n).read_bytes() for n in before}, before)
            bar = job.envelopes(D(2026, 3, 17))[0]["payload"]
            self.assertEqual(bar["split_adjusted"]["close"], bar["raw"]["close"] * 2)

    def test_a_revised_dividend_of_another_ticker_does_not_stop_the_boost_job(self):
        # The bulk action windows hold every ticker and overlap day to day,
        # so a vendor revision of a figure the Boost stream never reads is
        # in the data folder twice; only the encoded instrument's actions
        # are checked for conflicts.
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            row = {"id": "DIVO", "ticker": "OTHER", "ex_dividend_date": "2026-03-10", "currency": "USD", "cash_amount": 1.0}
            job.client.dividends = [row]
            self.assertEqual(job.main(after_settle(D(2026, 3, 17)))[0], 0)
            job.client.dividends = [dict(row, cash_amount=1.5)]
            status, _, err = job.main(after_settle(D(2026, 3, 18)))
            self.assertEqual(status, 0, err)
            self.assertTrue((job.stream_dir() / "boost-2026-03-18.jsonl").exists())

    def test_a_revised_dividend_of_the_encoded_instrument_still_stops_the_job(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            row = {"id": "DIVS", "ticker": "SPY", "ex_dividend_date": "2026-03-17", "currency": "USD", "cash_amount": 1.0}
            job.client.dividends = [row]
            self.assertEqual(job.main(after_settle(D(2026, 3, 17)))[0], 0)
            job.client.dividends = [dict(row, cash_amount=1.5)]
            status, _, err = job.main(after_settle(D(2026, 3, 18)))
            self.assertEqual(status, 1)
            self.assertIn("dividends DIVS differs between recordings", err)
            self.assertIn("a person", err)
            self.assertFalse((job.stream_dir() / "boost-2026-03-18.jsonl").exists())

    def test_the_written_files_are_encoded_again_once_per_run(self):
        # One encoding of the base through the newest file's last session,
        # each file compared with its slice, so a run's work grows with the
        # sessions, not with files times sessions.
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            for day in (17, 18, 19):
                self.assertEqual(job.main(after_settle(D(2026, 3, day)))[0], 0)
            with mock.patch.object(tidata.encode, "encode", wraps=tidata.encode.encode) as enc:
                self.assertEqual(job.main(after_settle(D(2026, 3, 20)))[0], 0)
                self.assertEqual([(c.args[1], c.args[2]) for c in enc.call_args_list],
                                 [(BASE, D(2026, 3, 19)), (D(2026, 3, 20), D(2026, 3, 20))])
                enc.reset_mock()
                self.assertEqual(job.main(after_settle(D(2026, 3, 20)))[0], 0)   # the idempotent path
                self.assertEqual(enc.call_count, 1)

    def test_the_written_files_are_sliced_in_one_pass(self):
        # Slicing the one encoding into its files reads each envelope's
        # session once, plus one look past each file's last session, not
        # once per file.
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            for day in (17, 18, 19, 20):
                self.assertEqual(job.main(after_settle(D(2026, 3, day)))[0], 0)
            files = sorted(job.stream_dir().glob("boost-*.jsonl"))
            envelopes = sum(len(p.read_text().splitlines()) for p in files)
            self.assertGreaterEqual(len(files), 4)
            with mock.patch.object(tidata, "_verify", wraps=tidata._verify) as verify, \
                    mock.patch.object(tidata, "_session_of", wraps=tidata._session_of) as session_of:
                self.assertEqual(job.main(after_settle(D(2026, 3, 20)))[0], 0)   # the idempotent path
            self.assertGreaterEqual(verify.call_count, 1)
            self.assertLessEqual(session_of.call_count, verify.call_count * (envelopes + len(files)))

    def test_an_earlier_file_changed_on_disk_stops_the_job(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            path = job.stream_dir() / "boost-{}.jsonl".format(WARM)
            path.write_text(path.read_text().replace('"source":"marketdata"', '"source":"other"', 1))
            self.assert_refused_naming(job, after_settle(D(2026, 3, 17)), path)

    def test_a_removed_file_between_two_others_stops_the_job(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            self.assertEqual(job.main(after_settle(D(2026, 3, 17)))[0], 0)
            os.remove(job.stream_dir() / "boost-2026-03-16.jsonl")
            self.assert_refused_naming(job, after_settle(D(2026, 3, 18)), job.stream_dir() / "boost-2026-03-17.jsonl")

    def test_an_engine_log_header_changed_after_delivery_stops_the_job(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.daily(root)
            job.write_log(strategy_version="boost/r2/test")
            self.assert_refused_naming(job, after_settle(D(2026, 3, 17)), job.stream_dir() / "boost-{}.jsonl".format(WARM))

    def test_a_configuration_the_engine_did_not_log_is_refused(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            edited = json.loads(job.config.read_text())
            edited["boost"]["warm_up_start"] = "2026-03-03"
            job.config.write_text(json.dumps(edited))
            status, _, err = job.main(after_settle(WARM), "--backfill-from", "2026-03-03")
            self.assertEqual(status, 1)
            self.assertIn("the engine's durable log", err)
            self.assertEqual(job.made, 0)
            self.assertFalse(job.data.exists())


def morning(day, hour, minute=5):
    return dt.datetime(day.year, day.month, day.day, hour, minute, tzinfo=nyse_calendar.NEW_YORK)


class Forbidden(FakeMassive):
    """Massive's free plan: a grouped answer for ``days`` is HTTP ``status`` (403 until the next morning)."""

    def __init__(self, days, status=403):
        super().__init__()
        self.days, self.status = set(days), status

    def grouped(self, day):
        if day in self.days:
            self.calls.append(("grouped", day))
            raise massive.MarketDataError("HTTP {} from /v2/aggs/grouped/locale/us/market/stocks/{}".format(
                self.status, day), status=self.status)
        return super().grouped(day)


class NotAvailableYetTest(unittest.TestCase):
    """The free plan's 403 for the latest session is a quiet wait until the last morning firing, then a failure."""

    def warmed(self, root):
        return DailyTest().warmed(root)

    def run_with(self, job, client, now):
        job.client = client
        return job.main(now)

    def test_a_403_for_the_latest_session_before_the_quiet_hour_exits_zero_with_one_line_and_writes_nothing(self):
        for hour in (6, 7):
            with self.subTest(hour=hour), tempfile.TemporaryDirectory() as root:
                job = self.warmed(root)
                files = job.files()
                status, out, err = self.run_with(job, Forbidden([D(2026, 3, 16)]), morning(D(2026, 3, 17), hour))
                self.assertEqual(status, 0, err)
                self.assertEqual(out, "")
                self.assertIn("not available yet on this plan", err)
                self.assertIn("2026-03-16", err)
                self.assertEqual(len([l for l in err.splitlines() if "not available" in l]), 1)
                self.assertNotIn("refused", err)
                self.assertEqual(job.files(), files)

    def test_the_next_firing_after_the_403_records_the_session(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            self.assertEqual(self.run_with(job, Forbidden([D(2026, 3, 16)]), morning(D(2026, 3, 17), 6))[0], 0)
            job.client = FakeMassive()
            status, out, err = job.main(morning(D(2026, 3, 17), 7))
            self.assertEqual(status, 0, err)
            self.assertTrue((job.stream_dir() / "boost-2026-03-16.jsonl").exists())

    def test_a_403_that_persists_at_the_last_morning_firing_is_a_failure(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            files = job.files()
            status, out, err = self.run_with(job, Forbidden([D(2026, 3, 16)]), morning(D(2026, 3, 17), 8))
            self.assertEqual(status, 1)
            self.assertIn("ti-data refused", err)
            self.assertIn("2026-03-16", err)
            self.assertIn("403", err)
            self.assertEqual(job.files(), files)

    def test_a_403_on_the_sessions_own_evening_is_a_quiet_wait(self):
        for when in (after_settle(D(2026, 3, 16)), morning(D(2026, 3, 16), 23, 30)):
            with self.subTest(when=when), tempfile.TemporaryDirectory() as root:
                job = self.warmed(root)
                files = job.files()
                status, out, err = self.run_with(job, Forbidden([D(2026, 3, 16)]), when)
                self.assertEqual(status, 0, err)
                self.assertIn("not available yet on this plan", err)
                self.assertNotIn("refused", err)
                self.assertEqual(job.files(), files)

    def test_a_403_over_a_weekend_waits_until_the_next_trading_days_quiet_hour(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            self.assertEqual(job.main(after_settle(D(2026, 3, 12)), "--backfill-from", BASE.isoformat())[0], 0)
            for when, code in ((morning(D(2026, 3, 14), 12), 0), (morning(D(2026, 3, 16), 7), 0),
                               (morning(D(2026, 3, 16), 8), 1)):
                with self.subTest(when=when):
                    self.assertEqual(self.run_with(job, Forbidden([WARM]), when)[0], code)

    def test_a_403_for_an_explicit_historical_session_is_a_failure_even_before_the_quiet_hour(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            files = job.files()
            job.client = Forbidden([D(2026, 3, 16)])
            status, _, err = job.main(morning(D(2026, 3, 18), 7), "--session", "2026-03-16")
            self.assertEqual(status, 1)
            self.assertIn("ti-data refused", err)
            self.assertEqual(job.files(), files)

    def test_a_start_on_the_evening_after_a_failure_leaves_the_failed_session_to_the_next_morning_firing(self):
        # Session 03-16 was missed and the owner starts the job on the evening of 03-17: the
        # latest session 03-17 is a quiet 403, so no stream is written; the next
        # morning's firing writes one file that holds both sessions.
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            status, out, err = self.run_with(job, Forbidden([D(2026, 3, 17)]), after_settle(D(2026, 3, 17)))
            self.assertEqual(status, 0, err)
            self.assertFalse((job.stream_dir() / "boost-2026-03-16.jsonl").exists())
            self.assertFalse((job.stream_dir() / "boost-2026-03-17.jsonl").exists())
            job.client = FakeMassive()
            status, out, err = job.main(morning(D(2026, 3, 18), 6))
            self.assertEqual(status, 0, err)
            written = (job.stream_dir() / "boost-2026-03-17.jsonl").read_text()
            self.assertIn("2026-03-16", written)
            self.assertIn("2026-03-17", written)

    def test_a_friday_evening_start_is_recorded_by_mondays_morning_firing(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            self.assertEqual(job.main(after_settle(D(2026, 3, 12)), "--backfill-from", BASE.isoformat())[0], 0)
            self.assertEqual(self.run_with(job, Forbidden([D(2026, 3, 13)]), after_settle(D(2026, 3, 13)))[0], 0)
            self.assertFalse((job.stream_dir() / "boost-2026-03-13.jsonl").exists())
            job.client = FakeMassive()
            status, _, err = job.main(morning(D(2026, 3, 16), 6))
            self.assertEqual(status, 0, err)
            self.assertTrue((job.stream_dir() / "boost-2026-03-13.jsonl").exists())

    def test_an_explicit_session_equal_to_the_latest_keeps_the_quiet_wait(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            job.client = Forbidden([D(2026, 3, 17)])
            status, _, err = job.main(morning(D(2026, 3, 18), 7), "--session", "2026-03-17")
            self.assertEqual(status, 0, err)
            self.assertIn("not available yet on this plan", err)

    def test_a_403_for_an_earlier_session_of_a_catch_up_is_a_failure(self):
        with tempfile.TemporaryDirectory() as root:
            job = self.warmed(root)
            status, _, err = self.run_with(job, Forbidden([D(2026, 3, 16)]), morning(D(2026, 3, 18), 7))
            self.assertEqual(status, 1)
            self.assertIn("ti-data refused", err)
            self.assertFalse((job.stream_dir() / "boost-2026-03-17.jsonl").exists())

    def test_other_statuses_before_the_quiet_hour_are_still_failures(self):
        for code in (401, 429, 500):
            with self.subTest(code=code), tempfile.TemporaryDirectory() as root:
                job = self.warmed(root)
                status, _, err = self.run_with(job, Forbidden([D(2026, 3, 16)], code), morning(D(2026, 3, 17), 7))
                self.assertEqual(status, 1)
                self.assertIn("ti-data refused", err)

    def test_monday_morning_waits_quietly_for_fridays_session(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            self.assertEqual(job.main(after_settle(D(2026, 3, 12)), "--backfill-from", BASE.isoformat())[0], 0)
            status, out, err = self.run_with(job, Forbidden([WARM]), morning(D(2026, 3, 16), 6))
            self.assertEqual(status, 0, err)
            self.assertIn("2026-03-13", err)
            self.assertIn("not available yet on this plan", err)


class KeyScrubTest(unittest.TestCase):
    def test_an_error_that_carries_the_key_never_prints_it(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)

            class Leaky(FakeMassive):
                def grouped(self, day):
                    raise RuntimeError("401 for token " + SYNTHETIC_VALUE + " at " + SYNTHETIC_VALUE[:4])

            def factory(value):
                job.made += 1
                return Leaky()

            status, out, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat(), factory=factory)
            self.assertEqual(status, 1)
            self.assertNotIn(SYNTHETIC_VALUE, out + err)
            self.assertIn("401 for token [MASSIVE_API_KEY] at", err)

    def test_a_factory_that_fails_with_the_key_never_prints_it(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)

            def factory(value):
                raise ValueError("bad key {!r}".format(value))

            status, out, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat(), factory=factory)
            self.assertEqual(status, 1)
            self.assertNotIn(SYNTHETIC_VALUE, out + err)
            self.assertIn("[MASSIVE_API_KEY]", err)


class RetryAndInputTest(unittest.TestCase):
    def test_a_retry_after_a_refusal_reuses_the_recordings(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            self.assertEqual(job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())[0], 0)
            gone = job.data / "grouped_2026-03-05.json"
            kept = gone.read_bytes()
            gone.unlink()
            now = after_settle(D(2026, 3, 16))
            self.assertEqual(job.main(now)[0], 1)
            gone.write_bytes(kept)
            job.client.calls.clear()
            status, _, err = job.main(now)
            self.assertEqual(status, 0, err)
            self.assertEqual(job.client.calls, [])   # the day and its action window were recorded by the first try

    def test_action_readers_refuse_invalid_utf8_beyond_the_first_chunk_before_yielding(self):
        row = dict(id="D", ticker="A", ex_dividend_date=str(BASE), cash_amount=1)
        rec = {"kind": "dividends", "from": str(BASE), "session": str(BASE), "rows": [row]}
        digest = hashlib.sha256(record.canonical(rec).encode()).hexdigest()
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, record.filename(rec))
            with open(path, "wb") as f:
                f.write(json.dumps({"sha256": digest, "record": rec}).encode())
                f.write(b" " * record.CHUNK + b"\xff")
            with self.assertRaises(record.Corrupt) as whole:
                record.read(path)
            self.assertIn(path, str(whole.exception))
            self.assertIsInstance(whole.exception.__cause__, UnicodeDecodeError)
            rows = []
            for name, read in (
                ("iter_rows", lambda: rows.extend(record.iter_rows(path, {}))),
                ("load_actions", lambda: history.load_actions(d, "dividends", BASE, BASE, tickers={"A"})),
                ("_actions_reach", lambda: tidata._actions_reach(d, BASE)),
            ):
                with self.subTest(reader=name):
                    with self.assertRaises(record.Corrupt) as refused:
                        read()
                    self.assertIn(path, str(refused.exception))
                    self.assertIsInstance(refused.exception.__cause__, UnicodeDecodeError)
                    self.assertEqual(rows, [])

    def test_actions_reach_refuses_a_repeated_field_at_the_decoder_depth_limit(self):
        with tempfile.TemporaryDirectory() as d:
            write_depth_boundary_dividends(d, BASE)
            with self.assertRaises(record.Corrupt) as refused:
                tidata._actions_reach(d, BASE)
            self.assertIn("64", str(refused.exception))

    def test_actions_reach_refuses_a_recording_misnamed_for_its_kind_or_window(self):
        # A digest-valid recording under another kind's or window's name never
        # counts toward coverage (docs/manual/market-data.md, "The daily data job").
        for name, kind, first, last in (("kind", "splits", "2026-03-03", "2026-03-06"),
                                        ("window", "dividends", "2026-03-02", "2026-03-06")):
            with self.subTest(mismatch=name), tempfile.TemporaryDirectory() as d, \
                    tempfile.TemporaryDirectory() as elsewhere:
                other = record.write(elsewhere, {"kind": kind, "source": "massive", "session": last, "from": first,
                                                 "fetched_at": "2026-03-13T22:00:00Z", "rows": []})
                path = os.path.join(d, "dividends_2026-03-03_2026-03-06.json")
                os.link(other, path)
                with self.assertRaises(record.Corrupt) as refused:
                    tidata._actions_reach(d, D(2026, 3, 3))
                self.assertIn(path, str(refused.exception))

    def test_action_windows_with_a_hole_reach_only_to_the_hole(self):
        with tempfile.TemporaryDirectory() as d:
            for kind in ("splits", "dividends"):
                for a, b in (("2026-03-03", "2026-03-06"), ("2026-03-10", "2026-03-13")):
                    record.write(d, {"kind": kind, "source": "massive", "session": b, "from": a,
                                     "fetched_at": "2026-03-13T22:00:00Z", "rows": []})
            self.assertEqual(tidata._actions_reach(d, D(2026, 3, 3)), D(2026, 3, 6))

    def test_a_configuration_that_is_not_boost_or_unreadable_is_refused(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            cfg = json.loads(job.config.read_text())
            for change in (lambda c: c.update(strategy_id="momentum"), lambda c: c["boost"].pop("trend_days"),
                           lambda c: c["boost"].update(warm_up_start="2026-03-01")):   # a Sunday
                spoilt = json.loads(json.dumps(cfg))
                change(spoilt)
                job.config.write_text(json.dumps(spoilt))
                status, _, err = job.main(after_settle(WARM), "--backfill-from", BASE.isoformat())
                self.assertEqual(status, 1)
                self.assertIn(str(job.config), err)
            self.assertFalse(job.data.exists())

    def test_a_configuration_file_missing_or_not_json_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(tidata.Refused):
                tidata.read_config(str(Path(d, "absent.config")))
            Path(d, "bad.config").write_text("{not json")
            with self.assertRaises(tidata.Refused):
                tidata.read_config(str(Path(d, "bad.config")))

    def test_a_session_before_the_warm_up_start_is_refused(self):
        with tempfile.TemporaryDirectory() as root:
            job = Job(root)
            status, _, err = job.main(after_settle(WARM), "--session", "2026-02-27")
            self.assertEqual(status, 1)
            self.assertIn("precedes the warm-up start", err)

    def test_log_lines_out_of_shape_are_refused(self):
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, RUN + ".log")
            write_log(p, inputs=2)
            header, rec1, com1, rec2, com2 = p.read_text().splitlines()
            for lines in ([header, rec1, com1, rec1, com1],                      # a sequence repeated
                          [header, rec1, rec1.replace('"sequence":1,"kind":"input"', '"sequence":2,"kind":"input"')],
                          [header, '{"other":{}}'], [header, '{"record":{},"commit":{}}']):
                p.write_text("\n".join(lines) + "\n")
                with self.assertRaises(tidata.Refused):
                    tidata.read_engine_log(str(p))

    def test_the_streams_default_under_the_data_folder_and_bad_flags_are_refused(self):
        args = tidata.parse(["--data", "/d", "--config", "c", "--engine-log", "l.log"])
        self.assertEqual(args.streams, os.path.join("/d", "streams"))
        with mock.patch.dict(os.environ, {"TI_DATA_DIR": "", "CREDENTIALS_DIRECTORY": "/run/creds"}):
            with mock.patch("sys.stderr", io.StringIO()):
                for argv in (["--config", "c", "--engine-log", "l.log"],
                             ["--data", "/d", "--config", "c", "--engine-log", "l.log", "--settle-minutes", "-1"]):
                    with self.assertRaises(SystemExit):
                        tidata.parse(argv)
            self.assertEqual(tidata.parse(["--data", "/d", "--config", "c", "--engine-log", "l.log"]).secrets_file,
                             "/run/creds/secrets")


def git(cwd, *args):
    return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
                           *args], cwd=cwd, check=True, capture_output=True, text=True).stdout.strip()


class PackageTest(unittest.TestCase):
    """deploy/build-data.sh packs the job as one executable file, from a clean
    tree only, byte for byte the same for one commit, stamped with it."""

    def checkout(self, d):
        """A clean git checkout of what build-data.sh reads, so the test does
        not depend on the state of the working tree it runs in."""
        root = Path(d, "repo")
        for rel in ["deploy/build-data.sh", "scripts/build-stamp.sh"] + [
                str(p.relative_to(REPO)) for p in (REPO / "adapter/marketdata").glob("*.py")]:
            (root / rel).parent.mkdir(parents=True, exist_ok=True)
            (root / rel).write_bytes((REPO / rel).read_bytes())
            (root / rel).chmod((REPO / rel).stat().st_mode)
        git(root, "init", "-q")
        git(root, "add", "-A")
        git(root, "commit", "-q", "-m", "fixture")
        return root

    def build(self, root, out, **env):
        return subprocess.run([str(root / "deploy/build-data.sh"), str(out)], cwd=root, capture_output=True, text=True,
                              env={**os.environ, "TI_ALLOW_DIRTY": "", **env})

    def test_the_built_file_runs_the_job(self):
        with tempfile.TemporaryDirectory() as d:
            root = self.checkout(d)
            out = Path(d, "ti-data")
            result = self.build(root, out)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertTrue(os.access(out, os.X_OK))
            result = subprocess.run([sys.executable, str(out), "--help"], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("--backfill-from", result.stdout)
            result = subprocess.run([sys.executable, str(out), "--data", d, "--streams", d, "--config", "x",
                                     "--engine-log", "x.log", "--secrets-file", str(Path(d, "none"))],
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 1)
            self.assertIn("ti-data refused", result.stderr)

    def test_the_built_file_carries_the_commit_it_was_built_from(self):
        with tempfile.TemporaryDirectory() as d:
            root = self.checkout(d)
            out = Path(d, "ti-data")
            self.assertEqual(self.build(root, out).returncode, 0)
            stamp = git(root, "describe", "--always", "--dirty")
            result = subprocess.run([sys.executable, str(out), "--version"], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "ti-data " + stamp)
            result = subprocess.run([sys.executable, str(out), "--data", d, "--config", "x", "--engine-log", "x.log",
                                     "--secrets-file", str(Path(d, "none"))], capture_output=True, text=True)
            self.assertIn("ti-data " + stamp, result.stderr)

    def test_two_builds_of_one_commit_are_byte_for_byte_the_same(self):
        with tempfile.TemporaryDirectory() as d:
            root = self.checkout(d)
            first, second = Path(d, "a"), Path(d, "b")
            self.assertEqual(self.build(root, first).returncode, 0)
            os.utime(root / "adapter/marketdata/tidata.py", (1, 1))   # a later checkout's mtimes
            time.sleep(2.1)   # past the zip format's two-second time resolution
            self.assertEqual(self.build(root, second).returncode, 0)
            self.assertEqual(first.read_bytes(), second.read_bytes())

    def test_a_dirty_tree_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            root = self.checkout(d)
            out = Path(d, "ti-data")
            with open(root / "adapter/marketdata/tidata.py", "a") as f:
                f.write("# an uncommitted edit\n")
            result = self.build(root, out)
            self.assertEqual(result.returncode, 1)
            self.assertIn("dirty", result.stderr)
            self.assertFalse(out.exists())
            git(root, "checkout", "--", ".")
            Path(root, "adapter/marketdata/untracked.py").write_text("")
            self.assertEqual(self.build(root, out).returncode, 1)
            self.assertFalse(out.exists())

    def test_a_clean_tag_that_only_contains_dirty_is_built(self):
        # Only a tag that ends in "-dirty" reads as a dirty tree's stamp (docs/manual/server.md, "Installing a build").
        with tempfile.TemporaryDirectory() as d:
            root = self.checkout(d)
            git(root, "-c", "tag.gpgsign=false", "tag", "-a", "-m", "clean", "v1-dirtyfix")
            result = self.build(root, Path(d, "ti-data"))
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("stamped v1-dirtyfix", result.stdout)

    def test_allow_dirty_builds_a_dirty_tree_with_its_dirty_stamp(self):
        with tempfile.TemporaryDirectory() as d:
            root = self.checkout(d)
            commit = git(root, "describe", "--always")
            Path(root, "adapter/marketdata/untracked.py").write_text("")
            out = Path(d, "ti-data")
            result = self.build(root, out)
            self.assertEqual(result.returncode, 1)
            self.assertIn("the working tree is dirty ({}-dirty-".format(commit), result.stderr)
            result = self.build(root, out, TI_ALLOW_DIRTY="1")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("stamped {}-dirty-".format(commit), result.stdout)

    def test_a_tree_git_cannot_describe_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            root = self.checkout(d)
            out = Path(d, "ti-data")
            for allow in ("", "1"):
                with self.subTest(allow=allow):
                    result = self.build(root, out, TI_ALLOW_DIRTY=allow, GIT_DIR=str(Path(d, "none")))
                    self.assertEqual(result.returncode, 1, result.stdout)
                    self.assertIn("git cannot describe", result.stderr)
                    self.assertFalse(out.exists())


if __name__ == "__main__":
    unittest.main()
