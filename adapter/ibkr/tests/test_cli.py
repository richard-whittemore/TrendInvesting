"""`python3 -m adapter.ibkr run`: the adapter's start command, read strictly before anything connects."""
import io
from datetime import datetime, timezone
import json
import os
import re
import signal
import socket
import subprocess
import sys
import tempfile
import unittest
from unittest import mock
from pathlib import Path

tests_dir = Path(__file__).resolve().parent
adapter_dir = tests_dir.parent
repo = adapter_dir.parents[1]
for p in (str(tests_dir), str(adapter_dir)):
    if p not in sys.path:
        sys.path.insert(0, p)

from cli import _parser, main
from connection import REQUEST_ID_BASE
from config import AdapterConfig
from engine_client import EngineClient
from engine_double import LoggedEngine, run_approval
from fake_tws import ACCOUNT, FakeTWS
import ibapi_pin
from test_ibapi_pin import PINS, SHA, record
from test_engine_config import BOOST as BOOST_ENGINE_CONFIG, BOOST_HASH as BOOST_ENGINE_HASH
from test_loop import SUMMARY
from thread_guard import fail_on_thread_exceptions

CONFIG = dict(host="127.0.0.1", port=4002, client_id=11, mode="paper", paper_sending_enabled=True,
              connect_timeout=0.05, request_timeout=0.05, heartbeat_interval=30.0, heartbeat_timeout=10.0,
              restore_timeout=60.0, backoff_initial=1.0, backoff_max=8.0, max_connect_attempts=2,
              commission_wait=30.0, mark_timeout=15.0, con_ids={"SPY": 756733})


# A mid-session instant, New York 12:00 on a Thursday, far outside the
# nightly Gateway restart window (23:40-01:00 New York): the command tests
# run on this clock so they never wait for the real one (ADR 0025).
MIDDAY = datetime(2027, 1, 14, 17, 0, tzinfo=timezone.utc)


class Steps:
    """should_stop for the loop: true after n steps."""

    def __init__(self, n):
        self.n = n

    def __call__(self):
        self.n -= 1
        return self.n < 0


class CommandTests(unittest.TestCase):
    def setUp(self):
        fail_on_thread_exceptions(self)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        self.config = self.dir / "boost.json"
        self.secrets = self.dir / "secrets.env"
        self.record = self.dir / "INSTALLED"
        self.versions = self.dir / "versions.env"
        self.pending = self.dir / "pending.json"
        self.engine_log = self.dir / "run-1.log"
        # The engine's own configuration, whose hash the engine journals.
        self.engine_config = self.dir / "boost.config"
        self.engine_config.write_text(json.dumps(BOOST_ENGINE_CONFIG))
        self.write_config(dict(CONFIG))
        self.secrets.write_text("IBKR_ACCOUNT_BOOST={}\n".format(ACCOUNT))
        self.versions.write_text("TWSAPI_VERSION=10.51.01\nTWSAPI_SHA256={}\n".format(SHA) + PINS)
        self.record.write_text(record())
        # The record names the installer, the artefact an x86_64 machine installs from.
        machine = mock.patch.object(ibapi_pin.platform, "machine", return_value="x86_64")
        machine.start()
        self.addCleanup(machine.stop)
        # The account's first run, approved with the book the fake shows.
        self.engine = LoggedEngine(str(self.engine_log), approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)),
                                   configuration_hash=BOOST_ENGINE_HASH)
        self.fake = FakeTWS()
        self.fake.summary = list(SUMMARY)
        self.made = []
        self.err = io.StringIO()

    def write_config(self, values):
        self.config.write_text(json.dumps(values))

    def argv(self, *extra, account=True):
        args = ["run", "--config", str(self.config), "--maintenance", str(self.dir / "no-maintenance.json"),
                "--pending", str(self.pending), "--engine-log",
                str(self.engine_log), "--engine-config", str(self.engine_config), "--socket", str(self.dir / "engine.sock"), "--ibapi-record", str(self.record),
                "--versions", str(self.versions)]
        if account:
            args += ["--secrets", str(self.secrets), "--account-key", "IBKR_ACCOUNT_BOOST"]
        return args + list(extra)

    def api(self, cfg):
        self.made.append(cfg)
        return self.fake

    def run_main(self, argv, steps=3, now=lambda: MIDDAY):
        return main(argv, now=now, api_factory=self.api, engine_connect=lambda path, timeout: self.engine,
                    should_stop=Steps(steps), err=self.err, poll=0.01, ibapi_version=lambda: (10, 51, 1),
                    protobuf_version=lambda: "5.29.5")

    def test_account_keys_real_client_checks_installed_pins_before_command(self):
        argv = ["account-keys", "--config", str(self.config), "--client-id", "19",
                "--ibapi-record", str(self.record), "--versions", str(self.versions)]
        for ibapi, protobuf, expected in (((10, 51, 1), "5.29.5", 0),
                                         ((10, 50, 2), "5.29.5", 1),
                                         ((10, 51, 1), "5.29.4", 1)):
            with self.subTest(ibapi=ibapi, protobuf=protobuf), \
                    mock.patch("account_keys.command", return_value=0) as command, \
                    mock.patch("cli._real_api") as real_api:
                self.err = io.StringIO()
                status = main(argv, err=self.err, ibapi_version=lambda: ibapi,
                              protobuf_version=lambda: protobuf)
                self.assertEqual(status, expected)
                real_api.assert_not_called()
                if expected == 0:
                    command.assert_called_once()
                    self.assertIs(command.call_args.args[1], real_api)
                else:
                    command.assert_not_called()
                    self.assertIn("refused:", self.err.getvalue())
                    self.assertIn("pin", self.err.getvalue())

    def test_account_keys_default_pin_paths_and_injected_client_bypass(self):
        argv = ["account-keys", "--config", str(self.config), "--client-id", "19"]
        with mock.patch("cli.check_installed", side_effect=ibapi_pin.IbapiNotPinned("missing pin")) as check, \
                mock.patch("account_keys.command", return_value=0) as command:
            self.assertEqual(main(argv, err=self.err), 1)
            check.assert_called_once_with("/opt/trend-investing/twsapi/INSTALLED",
                                          "/opt/trend-investing/adapter/versions.env")
            command.assert_not_called()
            check.reset_mock()
            self.assertEqual(main(argv, api_factory=self.api, err=self.err), 0)
            check.assert_not_called()
            command.assert_called_once()

    def test_malformed_maintenance_refuses_before_connecting(self):
        schedule = self.dir / "maintenance.json"
        schedule.write_text('{"windows": [{"days": ["Sat"], "start": "wrong"}]}')
        self.assertEqual(self.run_main(self.argv("--maintenance", str(schedule))), 1)
        self.assertIn("maintenance window 1", self.err.getvalue())
        self.assertEqual(self.made, [])

    def test_scheduled_restoration_reconciles_before_the_loop_is_ready(self):
        from datetime import datetime, timezone
        schedule = self.dir / "maintenance.json"
        schedule.write_text(json.dumps({"windows": [
            {"days": ["Sat"], "start": "00:00", "end": "12:00", "zone": "America/New_York"}]}))
        positions = self.fake.req_positions
        timers = []
        def interrupted():
            self.fake.req_positions = positions
            timers.append(self.fake.hold_connectivity(seconds=.1))
        self.fake.req_positions = interrupted
        try:
            result = main(self.argv("--maintenance", str(schedule)), api_factory=self.api,
                          engine_connect=lambda *a: self.engine, should_stop=Steps(1),
                          err=self.err, now=lambda: datetime(2026, 10, 31, 10, 0, tzinfo=timezone.utc), poll=.01,
                          ibapi_version=lambda: (10, 51, 1), protobuf_version=lambda: "5.29.5")
            self.assertEqual(result, 0, self.err.getvalue())
            self.assertIn("ibkr reconciled client_id=11", self.err.getvalue())
            self.assertIn("ibkr adapter stopped on request", self.err.getvalue())
        finally:
            for timer in timers:
                timer.cancel()
                timer.join()

    def run_to_scheduled_expiry(self):
        """main's exit status for a loss inside a scheduled window that is not restored by its end."""
        from datetime import datetime, timezone
        schedule = self.dir / "maintenance.json"
        schedule.write_text(json.dumps({"windows": [
            {"days": ["Sat"], "start": "00:00", "end": "12:00", "zone": "America/New_York"}]}))
        clock = [datetime(2026, 10, 31, 15, 59, tzinfo=timezone.utc)]
        def positions():
            self.fake.hold_connectivity()
        self.fake.req_positions = positions
        # Advance only after the loss is consumed and its bound is pinned.
        from loop import AdapterLoop
        reconcile = AdapterLoop.reconcile
        def interrupted(loop):
            reconcile(loop)
            clock[0] = datetime(2026, 10, 31, 16, 0, tzinfo=timezone.utc)
        with mock.patch.object(AdapterLoop, "reconcile", interrupted):
            return main(self.argv("--maintenance", str(schedule)), api_factory=self.api,
                        engine_connect=lambda *a: self.engine, should_stop=lambda: False,
                        err=self.err, now=lambda: clock[0], poll=.01,
                        ibapi_version=lambda: (10, 51, 1), protobuf_version=lambda: "5.29.5")

    def test_scheduled_expiry_has_distinct_status_and_gateway_remedy(self):
        result = self.run_to_scheduled_expiry()
        self.assertEqual(result, 3, self.err.getvalue())
        self.assertIn("Gateway restart is the remedy", self.err.getvalue())
        self.assertFalse(self.fake.connected)
        self.assertEqual(len(self.fake.called("connect")), 1)

    def unclean_close(self, error=None):
        """The relay's close fails, by default as it does with a step in flight: still open, and holding its lock."""
        import relay
        real = relay.Relay.close

        def fails(still_open, timeout=None):
            self.addCleanup(real, still_open)
            raise error or relay.RelayCloseTimeout("synthetic: close gave up on the step in flight")
        return mock.patch.object(relay.Relay, "close", fails)

    def assert_failed_close_logged(self, stop, why="RelayCloseTimeout: synthetic: close gave up on the step in flight"):
        self.assertIn("ibkr relay did not close at the stop ({}): {}".format(stop, why), self.err.getvalue())

    def assert_requested_stop_survives_an_unclean_close(self, **step):
        from loop import AdapterLoop
        with self.unclean_close(), mock.patch.object(AdapterLoop, "step", **step):
            self.assertEqual(self.run_main(self.argv()), 0, self.err.getvalue())
        self.assertIn("ibkr adapter stopped on request", self.err.getvalue())
        self.assertNotIn("adapter stopped:", self.err.getvalue())
        self.assert_failed_close_logged("requested")

    def test_a_stop_requested_between_steps_stays_one_when_the_relay_does_not_close(self):
        self.assert_requested_stop_survives_an_unclean_close()

    def test_a_stop_requested_inside_a_step_stays_one_when_the_relay_does_not_close(self):
        from connection import StopRequested
        self.assert_requested_stop_survives_an_unclean_close(side_effect=StopRequested())

    def test_a_stop_for_a_person_keeps_its_reason_when_the_relay_does_not_close(self):
        self.fake.summary = SUMMARY[:1]
        with self.order_due(), self.unclean_close():
            self.assertEqual(self.run_main(self.argv()), 1)
        self.assertRegex(self.err.getvalue(), r"adapter stopped: ReconcileIncomplete: .*total-cash")
        self.assertNotIn("adapter stopped: RelayCloseTimeout", self.err.getvalue())
        self.assert_failed_close_logged("ReconcileIncomplete")

    def test_a_close_that_fails_any_other_way_is_logged_without_the_account(self):
        self.fake.summary = SUMMARY[:1]
        with self.order_due(), self.unclean_close(OSError("synthetic fault for " + ACCOUNT)):
            self.assertEqual(self.run_main(self.argv()), 1)
        self.assertRegex(self.err.getvalue(), r"adapter stopped: ReconcileIncomplete: .*total-cash")
        self.assert_failed_close_logged("ReconcileIncomplete", "OSError: synthetic fault for <account>")
        self.assertNotIn(ACCOUNT, self.err.getvalue())

    def test_a_scheduled_expiry_whose_relay_does_not_close_is_left_for_a_person(self):
        # Not exit 3, so the Gateway healer never starts it again
        # (docs/manual/ibkr-adapter.md, "Scheduled interruptions"). The journal
        # still names the expiry. ADR 0025 gives a scheduled expiry exit 3 and
        # does not cover a close that fails. Today the close runs on the thread
        # that runs the steps, so it never waits for one in flight and this is
        # only a guard. A change that moves steps onto another thread makes the
        # case reachable, and must settle its exit status in the ADR.
        with self.unclean_close():
            self.assertEqual(self.run_to_scheduled_expiry(), 1, self.err.getvalue())
        self.assertIn("adapter stopped: RelayCloseTimeout: synthetic", self.err.getvalue())
        self.assertNotIn("adapter stopped: MaintenanceExpired", self.err.getvalue())
        self.assert_failed_close_logged("MaintenanceExpired")

    def test_a_kind_of_scheduled_expiry_whose_relay_does_not_close_is_left_for_a_person(self):
        # cli.main gives exit 3 to every kind of MaintenanceExpired, so every
        # kind raises its failed close.
        from connection import MaintenanceExpired
        from loop import AdapterLoop

        class NarrowerExpiry(MaintenanceExpired):
            pass

        with self.unclean_close(), mock.patch.object(AdapterLoop, "step", side_effect=NarrowerExpiry("synthetic")):
            self.assertEqual(self.run_main(self.argv()), 1, self.err.getvalue())
        self.assertIn("adapter stopped: RelayCloseTimeout: synthetic", self.err.getvalue())
        self.assert_failed_close_logged("NarrowerExpiry")

    def test_run_connects_reconciles_and_stops_cleanly(self):
        self.assertEqual(self.run_main(self.argv()), 0, self.err.getvalue())
        self.assertEqual(len(self.made), 1)
        cfg = self.made[0]
        self.assertEqual((cfg.mode, cfg.account_id, cfg.paper_sending_enabled), ("paper", ACCOUNT, True))
        self.assertEqual(self.fake.called("connect"), [("connect", "127.0.0.1", 4002, 11)])
        self.assertIn(("req_executions", REQUEST_ID_BASE + 1, ACCOUNT), self.fake.calls)
        self.assertNotIn(ACCOUNT, self.err.getvalue(), "the account number is never written to the log")

    def test_probe_without_mode_is_a_usage_error_on_a_paper_start(self):
        self.assertEqual(self.run_main(self.argv()), 0, self.err.getvalue())
        self.assertIn("ibkr adapter starting mode=paper", self.err.getvalue())
        journal = self.dir / "adapter.txt"
        journal.write_text(self.err.getvalue())
        result = subprocess.run([sys.executable, "-m", "adapter.ibkr", "probe", "--journal", str(journal),
                                 "--engine-log", str(self.engine_log), "--client-id", "11", "--snapshot-version", "3"],
                                cwd=str(repo), capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertRegex(result.stderr, r"required.*--mode")
        self.assertEqual(result.stdout, "")
        self.assertNotIn("probe: FAILED", result.stderr)

    def test_client_id_mismatch_precedes_snapshot_config_refusal(self):
        self.write_config(dict(CONFIG, account_snapshot_version=5))
        self.assertEqual(self.run_main(self.argv("--client-id", "12")), 1)
        self.assertEqual(self.err.getvalue(),
                         "refused: the configuration {} names client_id 11, but the instance's settings give 12 "
                         "(TI_ADAPTER_CLIENT_ID): each account's adapter has its own client ID\n".format(self.config))
        self.assertEqual(self.made, [])

        self.err = io.StringIO()
        self.assertEqual(self.run_main(self.argv("--client-id", "11")), 1)
        self.assertEqual(self.err.getvalue(),
                         "refused: the configuration {} is refused: account_snapshot_version must be one of "
                         "3, 4, 6\n".format(self.config))
        self.assertEqual(self.made, [])

    def test_the_help_names_every_file_and_the_switch_that_enables_sending(self):
        out = subprocess.run([sys.executable, "-m", "adapter.ibkr", "run", "--help"], cwd=str(repo),
                             capture_output=True, text=True, check=True).stdout
        for word in ("--config", "--pending", "--engine-log", "--socket", "--secrets", "--account-key",
                     "--ibapi-record", "--versions", "--streams", "--cash-ledger", "paper_sending_enabled"):
            self.assertIn(word, out)

    def test_entry_point_refuses_missing_new_york_before_importing_adapter_modules(self):
        zone_root = self.dir / "empty-zoneinfo"
        zone_root.mkdir()
        env = dict(os.environ, PYTHONTZPATH=str(zone_root), PYTHONNOUSERSITE="1")
        # -S also excludes system site-packages, so an installed tzdata cannot
        # hide the missing server zone database with a pip fallback.
        result = subprocess.run([sys.executable, "-S", "-m", "adapter.ibkr", *self.argv()],
                                cwd=str(repo), env=env, capture_output=True, text=True, timeout=10)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "")
        self.assertNotIn("Traceback", result.stderr)
        self.assertEqual(result.stderr,
                         "refused: the time zone America/New_York used to read IBKR's execution and connection "
                         "times is not installed; install the tzdata package with `sudo deploy/provision.sh base` "
                         "and start the adapter again\n")

    def test_an_ibapi_other_than_the_pinned_build_refuses_to_start_before_connecting(self):
        self.record.write_text(record(version="10.50.02"))
        self.assertEqual(self.run_main(self.argv()), 1)
        self.assertIn("provision.sh twsapi", self.err.getvalue())
        self.assertEqual(self.made, [])
        self.record.unlink()
        self.assertEqual(self.run_main(self.argv()), 1)
        self.assertEqual(self.made, [])

    def test_missing_new_york_refuses_even_when_legacy_eastern_resolves(self):
        from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

        asked = []

        def no_new_york(name):
            asked.append(name)
            if name == "America/New_York":
                raise ZoneInfoNotFoundError(name)
            return ZoneInfo("UTC")

        status = main(self.argv(), api_factory=self.api, engine_connect=lambda path, timeout: self.engine,
                      should_stop=Steps(3), err=self.err, poll=0.01, ibapi_version=lambda: (10, 51, 1),
                      protobuf_version=lambda: "5.29.5", zone_lookup=no_new_york)
        self.assertEqual(status, 1)
        self.assertEqual(asked, ["America/New_York"])
        message = self.err.getvalue()
        for word in ("America/New_York", "execution", "connection", "tzdata", "provision.sh base"):
            self.assertIn(word, message)
        self.assertNotIn("tzdata-legacy", message)
        self.assertEqual(self.made, [], "nothing connects when New York's zone is missing")

    def test_new_york_resolves_without_legacy_eastern_and_startup_succeeds(self):
        from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

        asked = []

        def no_legacy_eastern(name):
            asked.append(name)
            if name == "US/Eastern":
                raise ZoneInfoNotFoundError(name)
            return ZoneInfo(name)

        status = main(self.argv(), api_factory=self.api, engine_connect=lambda path, timeout: self.engine,
                      should_stop=Steps(3), err=self.err, poll=0.01, ibapi_version=lambda: (10, 51, 1),
                      protobuf_version=lambda: "5.29.5", zone_lookup=no_legacy_eastern)
        self.assertEqual(status, 0, self.err.getvalue())
        self.assertEqual(asked, ["America/New_York"])
        self.assertEqual(len(self.made), 1)

    def test_an_unreadable_ibkr_time_zone_file_is_reported_as_corrupt_not_as_not_installed(self):
        def corrupt_zone(name):
            raise ValueError("ZoneInfo keys must be normalized relative paths")

        status = main(self.argv(), api_factory=self.api, engine_connect=lambda path, timeout: self.engine,
                      should_stop=Steps(3), err=self.err, poll=0.01, ibapi_version=lambda: (10, 51, 1),
                      zone_lookup=corrupt_zone)
        self.assertEqual(status, 1)
        message = self.err.getvalue()
        self.assertIn("America/New_York", message)
        self.assertIn("corrupt", message)
        self.assertNotIn("not installed", message)
        self.assertNotIn("cannot be read", message)
        self.assertIn("cannot be parsed", message)
        self.assertIn("reinstall", message)
        self.assertIn("restore the zone database", message)
        self.assertEqual(self.made, [], "nothing connects when a zone IBKR names cannot be read")

    def test_an_unreadable_ibkr_time_zone_file_is_refused_not_a_traceback(self):
        for error in (PermissionError(13, "Permission denied"), OSError(5, "Input/output error")):
            with self.subTest(error=type(error).__name__):
                def unreadable_zone(name, error=error):
                    raise error

                self.err = io.StringIO()
                status = main(self.argv(), api_factory=self.api, engine_connect=lambda path, timeout: self.engine,
                              should_stop=Steps(3), err=self.err, poll=0.01, ibapi_version=lambda: (10, 51, 1),
                              zone_lookup=unreadable_zone)
                self.assertEqual(status, 1)
                message = self.err.getvalue()
                self.assertIn("America/New_York", message)
                self.assertIn(error.strerror, message)
                self.assertIn("cannot be read", message)
                self.assertEqual(self.made, [], "nothing connects when a zone IBKR names cannot be read")

    def test_a_directory_where_an_ibkr_zone_file_should_be_is_refused_as_not_installed(self):
        # zoneinfo skips anything that is not a regular file, so a directory at
        # the zone's path reads as a missing zone, not as an unreadable one.
        import zoneinfo as zoneinfo_module
        from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

        saved = zoneinfo_module.TZPATH
        self.addCleanup(zoneinfo_module.reset_tzpath, to=saved)
        zone_root = self.dir / "zoneinfo"
        (zone_root / "America" / "New_York").mkdir(parents=True)
        zoneinfo_module.reset_tzpath(to=[str(zone_root)])
        # With no tzdata pip package installed, a host has no fallback for the zone; a
        # machine that has one would resolve the name from it, so the fallback is switched off here.
        no_fallback = mock.patch("zoneinfo._common.load_tzdata",
                                 side_effect=ZoneInfoNotFoundError("America/New_York"))
        no_fallback.start()
        self.addCleanup(no_fallback.stop)

        status = main(self.argv(), api_factory=self.api, engine_connect=lambda path, timeout: self.engine,
                      should_stop=Steps(3), err=self.err, poll=0.01, ibapi_version=lambda: (10, 51, 1),
                      protobuf_version=lambda: "5.29.5", zone_lookup=ZoneInfo.no_cache)
        self.assertEqual(status, 1)
        message = self.err.getvalue()
        for word in ("America/New_York", "is not installed", "tzdata", "provision.sh base"):
            self.assertIn(word, message)
        self.assertNotIn("cannot be read", message)
        self.assertEqual(self.made, [], "nothing connects when a zone IBKR names is a directory")

    def test_the_account_comes_from_one_place_only_and_is_never_echoed(self):
        both = dict(CONFIG, account_id=ACCOUNT)
        self.write_config(both)
        self.assertEqual(self.run_main(self.argv()), 1)
        self.assertIn("one place", self.err.getvalue())
        self.err = io.StringIO()
        self.write_config(dict(CONFIG))
        self.assertEqual(self.run_main(self.argv(account=False)), 1)
        self.assertIn("account", self.err.getvalue())
        self.err = io.StringIO()
        self.secrets.write_text("IBKR_ACCOUNT_BOOST=\n")
        self.assertEqual(self.run_main(self.argv()), 1)
        self.assertIn("IBKR_ACCOUNT_BOOST", self.err.getvalue())
        self.err = io.StringIO()
        self.secrets.write_text("IBKR_ACCOUNT_BOOST=U9999999\n")
        self.assertEqual(self.run_main(self.argv()), 1)
        self.assertNotIn("U9999999", self.err.getvalue())
        self.assertEqual(self.made, [])

    def test_account_id_read_ignores_the_accounts_flex_lines(self):
        self.secrets.write_text(self.secrets.read_text() +
            "TI_IBKR_FLEX_TOKEN=synthetic-token\nTI_IBKR_FLEX_QUERY_ID=synthetic-cash\n"
            "TI_IBKR_FLEX_TRADES_QUERY_ID=synthetic-trades\n")
        self.assertEqual(self.run_main(self.argv()), 0, self.err.getvalue())
        self.assertEqual(self.made[-1].account_id, ACCOUNT)
        for value in ("synthetic-token", "synthetic-cash", "synthetic-trades"):
            self.assertNotIn(value, self.err.getvalue())

    def test_the_account_line_is_read_bare_and_one_with_quotes_or_inner_spaces_is_refused(self):
        # Surrounding whitespace (a trailing space, a CRLF line end) is not
        # part of the account; quotes or a space inside it are refused, by
        # the shape expected, before anything connects.
        self.secrets.write_text("IBKR_ACCOUNT_BOOST= {} \r\n".format(ACCOUNT))
        self.assertEqual(self.run_main(self.argv()), 0, self.err.getvalue())
        self.assertEqual(self.made[-1].account_id, ACCOUNT)
        for line in ('"{}"'.format(ACCOUNT), "'{}'".format(ACCOUNT), "DU00 00001", "{}\t#boost".format(ACCOUNT)):
            with self.subTest(line=line):
                self.made = []
                self.err = io.StringIO()
                self.secrets.write_text("IBKR_ACCOUNT_BOOST={}\n".format(line))
                self.assertEqual(self.run_main(self.argv()), 1)
                self.assertIn("KEY=VALUE", self.err.getvalue())
                self.assertNotIn(ACCOUNT, self.err.getvalue())
                self.assertNotIn("DU00 00001", self.err.getvalue())
                self.assertEqual(self.made, [])

    def test_an_account_in_the_configuration_file_needs_no_secrets_file(self):
        self.write_config(dict(CONFIG, account_id=ACCOUNT))
        self.assertEqual(self.run_main(self.argv(account=False)), 0, self.err.getvalue())

    def test_a_configuration_that_is_not_a_json_object_or_not_valid_is_refused(self):
        for text in ("not json", "[]", json.dumps(dict(CONFIG, paper_sending_enabled="yes")),
                     json.dumps(dict(CONFIG, mode="live"))):
            with self.subTest(text=text):
                self.config.write_text(text)
                self.err = io.StringIO()
                self.assertEqual(self.run_main(self.argv()), 1)
                self.assertIn("refused", self.err.getvalue())
        self.assertEqual(self.made, [])

    def order_due(self):
        # Cash unread stops for a person only with an order due (ADR 0025,
        # amended 2026-12-14); with none the adapter waits.
        import loop
        return mock.patch.object(loop.AdapterLoop, "_order_due", return_value="an input awaits the engine's reply")

    def test_a_stop_for_a_person_exits_one_and_says_why(self):
        self.fake.summary = SUMMARY[:1]
        with self.order_due():
            self.assertEqual(self.run_main(self.argv()), 1)
        self.assertIn("stopped", self.err.getvalue())
        self.assertIn("total-cash", self.err.getvalue())

    def test_an_input_too_large_to_send_exits_one_and_names_the_limit(self):
        # The words the owner's manual lists (docs/manual/ibkr-adapter.md),
        # from the engine's real client, given an input past the limit.
        from datetime import date
        from test_delivery import session_envelopes, write_stream
        from engine_double import STRATEGY_VERSION
        streams, day = self.dir / "streams", date(2027, 1, 14)
        write_stream(streams / "run-1", day, session_envelopes(
            [day], run="run-1", configuration_hash=BOOST_ENGINE_HASH, strategy_version=STRATEGY_VERSION))
        listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.addCleanup(listener.close)
        path = str(self.dir / "engine.sock")
        listener.bind(path)
        listener.listen(1)
        client = EngineClient(path, timeout=2)
        self.addCleanup(client.close)
        oversized = mock.Mock(decide=lambda envelope: client.decide(dict(envelope, pad="x" * (1 << 20))))
        self.engine = lambda: oversized  # what the relay's connect returns
        self.assertEqual(self.run_main(self.argv("--streams", str(streams)), steps=10), 1)
        self.assertIn("InputTooLarge", self.err.getvalue())
        self.assertIn("above the 1048576-byte frame limit", self.err.getvalue())

    def test_a_stop_inside_the_nightly_window_waits_and_one_outside_it_does_not(self):
        # The wait is recorded, not slept. The command tests run on MIDDAY
        # so the real clock never decides whether they wait.
        inside = (datetime(2027, 1, 15, 4, 50, tzinfo=timezone.utc), datetime(2027, 1, 15, 5, 30, tzinfo=timezone.utc))
        for clock, waits in ((inside[0], True), (inside[1], True), (MIDDAY, False)):
            with self.subTest(clock=clock):
                self.fake.summary = SUMMARY[:1]
                self.err = io.StringIO()
                with mock.patch("connection.Connection._wait", side_effect=RuntimeError("would wait")) as wait:
                    self.run_main(self.argv(), now=lambda: clock)
                self.assertEqual(wait.called, waits)

    def test_a_stop_for_a_person_does_not_wait_even_when_the_real_clock_is_inside_the_nightly_window(self):
        import loop

        class InWindow(datetime):
            @classmethod
            def now(cls, tz=None):
                return datetime(2027, 1, 15, 4, 50, tzinfo=timezone.utc)  # 23:50 New York

        self.fake.summary = SUMMARY[:1]
        def poll_only(seconds):
            if seconds > 1.0:
                raise RuntimeError("would wait")

        with mock.patch.object(loop, "datetime", InWindow), self.order_due(), \
                mock.patch("connection.Connection._wait", side_effect=poll_only) as wait:
            self.assertEqual(self.run_main(self.argv()), 1)
        # Only the loop's one-second poll between the order-due reads; never
        # the nightly window's wait.
        self.assertEqual([c for c in wait.call_args_list if c.args[0] > 1.0], [], wait.call_args_list)
        self.assertIn("order is due", self.err.getvalue(), "the stop for a person, not the stand-in's refusal")

    def test_a_stop_message_never_shows_the_account_number(self):
        self.fake.managed_accounts = ("DU0000002",)
        self.assertEqual(self.run_main(self.argv()), 1)
        self.assertIn("<account>", self.err.getvalue())
        self.assertNotIn(ACCOUNT, self.err.getvalue())
        self.assertNotIn("DU0000002", self.err.getvalue(), "nor the login's other accounts")

    def test_basis_stop_reason(self):
        from test_delivery import FRIDAY, commit, session_envelopes, write_stream
        streams = self.dir / "streams"
        write_stream(streams / "run-1", FRIDAY, session_envelopes(
            [FRIDAY], run="run-1", configuration_hash=BOOST_ENGINE_HASH))
        commit(self.engine, ACCOUNT + ":account.snapshot", kind="account.snapshot", version=3,
               payload={"as_of": "2027-01-13T21:00:00Z", "positions": []})
        status = self.run_main(self.argv("--streams", str(streams)), steps=10)
        self.assertEqual(status, 1, self.err.getvalue())
        self.assertIn("adapter stopped: ResolveRefused: daily book in run-1.log, input <account>:account.snapshot "
                      "has no readable total_cash (unpaired). Check IBKR and approve a fresh run with "
                      "-positions, -cash and -currency USD (docs/manual/restart.md).", self.err.getvalue())
        self.assertNotIn(ACCOUNT, self.err.getvalue())

    def test_the_runs_stream_folder_is_delivered_from(self):
        from test_delivery import DAY, FIRST, session_envelopes, write_stream
        from engine_double import STRATEGY_VERSION
        streams = self.dir / "streams"
        envelopes = session_envelopes([__import__("datetime").date(2027, 1, 14)], run="run-1",
                                      configuration_hash=BOOST_ENGINE_HASH, strategy_version=STRATEGY_VERSION)
        write_stream(streams / "run-1", __import__("datetime").date(2027, 1, 14), envelopes)
        self.assertEqual(self.run_main(self.argv("--streams", str(streams)), steps=10), 0, self.err.getvalue())
        self.assertEqual([e["type"] for e in self.engine.inputs()], FIRST + DAY)

    def test_startup_names_loaded_or_missing_schedule(self):
        from test_maintenance import DEFAULT
        path = self.dir / "maintenance.json"
        for installed in (False, True):
            with self.subTest(installed=installed):
                if installed:
                    path.write_text(json.dumps(DEFAULT))
                self.err = io.StringIO()
                self.assertEqual(self.run_main(self.argv("--maintenance", str(path))), 0, self.err.getvalue())
                journal = self.err.getvalue()
                self.assertIn(str(path), journal)
                if installed:
                    self.assertIn("2 windows", journal)
                    self.assertIn("23:40", journal)
                    self.assertIn("12:00", journal)
                    self.assertIn("America/New_York", journal)
                else:
                    self.assertIn("no schedule file exists", journal)
                    self.assertIn("no windows apply", journal)

    def test_startup_prints_a_midnight_end_as_24_00(self):
        # A window that runs to the end of its day reads as such, never as 00:00–00:00.
        path = self.dir / "maintenance.json"
        path.write_text(json.dumps({"windows": [
            {"days": ["Sat"], "start": "00:00", "end": "24:00", "zone": "America/New_York"}]}))
        self.err = io.StringIO()
        self.assertEqual(self.run_main(self.argv("--maintenance", str(path))), 0, self.err.getvalue())
        self.assertIn("Sat 00:00–24:00 America/New_York", self.err.getvalue())

    def test_recovery_delivers_fresh_runs_warmup_after_approval(self):
        self.recover_after_stop(missing_schedule=False)

    def test_recovery_delivers_fresh_runs_warmup_with_missing_schedule(self):
        self.recover_after_stop(missing_schedule=True)

    def recover_after_stop(self, missing_schedule):
        from datetime import date, datetime, timezone
        from engine_double import STRATEGY_VERSION, final_hash
        from test_delivery import session_envelopes, write_stream
        from test_maintenance import DEFAULT

        now = datetime(2026, 10, 31, 16, 45, tzinfo=timezone.utc) if missing_schedule else datetime(
            2026, 10, 31, 9, 44, tzinfo=timezone.utc)
        # The Friday before the Saturday window: a file whose next session
        # has already closed is held for that session's file
        # (loop.AdapterLoop._held_for_later_close).
        day = date(2026, 10, 30)
        streams = self.dir / "streams"
        schedule = self.dir / "maintenance.json"
        if not missing_schedule:
            schedule.write_text(json.dumps(DEFAULT))
        from maintenance import MaintenanceSchedule
        self.assertEqual(MaintenanceSchedule.load(schedule).window_end(now) is not None,
                         not missing_schedule, "installed recovery drill must exercise a window")
        for name in ("run-1", "run-2"):
            write_stream(streams / name, day, session_envelopes(
                [day], run=name, configuration_hash=BOOST_ENGINE_HASH, strategy_version=STRATEGY_VERSION))
        self.fake.server_time = int(now.timestamp())

        def run():
            return main(self.argv("--streams", str(streams), "--maintenance", str(schedule)),
                        api_factory=self.api, engine_connect=lambda *a: self.engine,
                        should_stop=Steps(3), err=self.err, poll=.01, now=lambda: now,
                        ibapi_version=lambda: (10, 51, 1), protobuf_version=lambda: "5.29.5")

        # The recovery drill stops the adapter as soon as the engine has
        # halted. Let SIGTERM coincide with a committed engine reply.
        handlers = {}
        decide = self.engine.decide

        def answered(envelope):
            reply = decide(envelope)
            handlers[signal.SIGTERM](None, None)
            return reply

        self.engine.decide = answered
        with mock.patch("cli.signal.signal", side_effect=lambda sig, handler: handlers.update({sig: handler})):
            self.assertEqual(main(self.argv("--streams", str(streams)), api_factory=self.api,
                                  engine_connect=lambda *a: self.engine, err=self.err, poll=.01, now=lambda: now,
                                  ibapi_version=lambda: (10, 51, 1), protobuf_version=lambda: "5.29.5"),
                             0, self.err.getvalue())
        self.assertEqual(len(self.engine.received), 1, "shutdown must not start the next input")
        self.assertFalse(self.pending.exists(), "the completed reply must be settled before shutdown")
        previous = self.engine_log
        self.engine_log = self.dir / "run-2.log"
        # The stop left the snapshot unpaired. A fresh run needs the
        # owner's checked book (docs/manual/restart.md, "Starting a fresh run").
        approval = run_approval(ACCOUNT, previous.name, final_hash(previous), starting_book=({}, 100000.0))
        approval["approved_at"] = now.isoformat()
        self.engine = LoggedEngine(str(self.engine_log), approval=approval, configuration_hash=BOOST_ENGINE_HASH)
        self.assertEqual(self.engine.next_sequence, 3)
        # An interrupted account download must close its old socket before
        # reconciling again. Gateway retains client 11 for three seconds
        # after that close; refused attempts must not renew the grace.
        positions = self.fake.req_positions

        def interrupted():
            self.fake.req_positions = positions
            self.fake.hold_connectivity()
            self.fake.restore_connectivity()

        self.fake.req_positions = interrupted
        self.fake.stale_client_seconds = 3
        self.err = io.StringIO()
        self.assertEqual(run(), 0, self.err.getvalue())
        self.assertIn("client id 11 still held after our own close", self.err.getvalue())
        self.assertEqual("scheduled window ending" in self.err.getvalue(), not missing_schedule)
        self.assertIn("session-closed:2026-10-30", self.err.getvalue())
        self.assertEqual(self.engine.received[0]["sequence"], 3)
        self.assertEqual({call[3] for call in self.fake.called("connect")}, {11})
        self.assertEqual(self.fake.placed, [])

    def test_a_run_with_no_stream_folder_stops_and_names_the_warm_up(self):
        streams = self.dir / "streams"
        streams.mkdir()
        self.assertEqual(self.run_main(self.argv("--streams", str(streams))), 1)
        self.assertIn(str(streams / "run-1"), self.err.getvalue())
        self.assertIn("StreamRefused", self.err.getvalue())

    def test_another_instances_flex_ledger_is_refused_before_connecting(self):
        # The ledger's records carry no account: each instance's is in its
        # own folder, named as the engine's state folder is.
        other = self.dir / "roth-ira"
        other.mkdir()
        self.assertEqual(self.run_main(self.argv("--cash-ledger", str(other / "cash-movements.jsonl"))), 1)
        self.assertIn("roth-ira", self.err.getvalue())
        self.assertEqual(self.fake.called("connect"), [])

    def test_the_instances_own_flex_ledger_is_read(self):
        own = self.dir / "flex" / self.engine_log.parent.name
        own.mkdir(parents=True)
        self.assertEqual(self.run_main(self.argv("--cash-ledger", str(own / "cash-movements.jsonl"))), 0,
                         self.err.getvalue())

    def test_the_engine_configuration_reaches_the_loop_for_the_limit_check(self):
        # ADR 0026 point 3: the adapter checks the limits of the file the
        # engine runs with, and --engine-config stays required (ADR 0026,
        # note of 2026-12-12, item 5): left out, the command refuses to
        # start, before any loop is made.
        import cli
        with mock.patch.object(cli, "AdapterLoop") as made:
            self.run_main(self.argv())
            self.assertEqual(made.call_args.kwargs["engine_config"], str(self.engine_config))
        bare = [a for a in self.argv()]
        at = bare.index("--engine-config")
        del bare[at:at + 2]
        with mock.patch.object(cli, "AdapterLoop") as made, mock.patch("sys.stderr", io.StringIO()):
            with self.assertRaises(SystemExit) as refused:
                self.run_main(bare)
            self.assertEqual(refused.exception.code, 2)
            made.assert_not_called()

    def test_an_engine_configuration_whose_hash_differs_stops_the_start(self):
        # Checked at start-up against the run's journalled hash (ADR 0026,
        # note of 2026-12-12, item 2), so the stop says to fix the file.
        changed = dict(BOOST_ENGINE_CONFIG, mode="paper")
        self.engine_config.write_text(json.dumps(changed))
        self.assertEqual(self.run_main(self.argv()), 1)
        self.assertIn("adapter-limit:configuration", self.err.getvalue())
        self.assertIn("start the adapter again", self.err.getvalue())

    def test_an_engine_log_that_cannot_be_read_stops_before_connecting(self):
        self.engine_log.unlink()
        self.assertEqual(self.run_main(self.argv()), 1)
        self.assertIn("durable log", self.err.getvalue())
        self.assertEqual(self.fake.called("connect"), [])


# Boost's own units and the template each is a written-out copy of, with what the template writes where Boost's unit
# has its own words.
BOOST_UNITS = {"ti-adapter-boost.service": ("ti-adapter@.service", {"%i": "boost"}),
               "ti-data.service": ("ti-data@.service", {"%i": "boost"}),
               "ti-gateway.service": ("ti-gateway@.service", {"-%i": ""})}
# [Service] keys that say what a unit runs and with which settings. Every other key is compared, so a hardening line
# of a kind no unit has yet is too.
OWN_KEYS = {"Environment", "EnvironmentFile", "ExecStart", "ExecStartPre"}
# Lines only the template has. An IRA's Gateway runs the joint installation, and may write only the folder of
# Gateway's own restarter.log in it; the joint Gateway's home holds that folder already (ti-gateway@.service).
TEMPLATE_ONLY = {"ti-gateway.service": ["ReadWritePaths=-/var/lib/ti-gateway/Jts/ibgateway"]}


def service_lines(name):
    """A unit's [Service] lines, comments and OWN_KEYS left out."""
    lines = (repo / "deploy" / "systemd" / name).read_text().splitlines()
    section, found = None, []
    for line in lines:
        if not line.strip() or line.startswith(("#", ";")):
            continue
        if line.endswith("\\"):
            raise ValueError("{}: a continued line is not read here: {}".format(name, line))
        if line.startswith("["):
            section = line
        elif section == "[Service]" and line.split("=", 1)[0].strip() not in OWN_KEYS:
            found.append(line)
    return found


class BoostUnitTests(unittest.TestCase):
    """Boost's own units have their templates' [Service] lines. OWN_KEYS, an Exec line's `+` prefix included, and the
    other sections are not compared."""

    def test_each_boost_unit_has_its_templates_hardening_lines(self):
        for name, (template, words) in BOOST_UNITS.items():
            with self.subTest(unit=name):
                expected = service_lines(template)
                for line in TEMPLATE_ONLY.get(name, []):
                    expected.remove(line)
                for old, new in words.items():
                    expected = [line.replace(old, new) for line in expected]
                self.assertIn("ProtectSystem=strict", expected)
                self.assertEqual(service_lines(name), expected)

    def test_every_service_with_both_a_template_and_a_unit_of_its_own_is_compared(self):
        names = {path.name for path in (repo / "deploy" / "systemd").glob("*.service")}
        pairs = {(own, name) for name in names if name.endswith("@.service")
                 for own in (name.replace("@", ""), name.replace("@", "-boost")) if own in names}
        self.assertEqual(pairs, {(own, template) for own, (template, _) in BOOST_UNITS.items()})


class DeployTests(unittest.TestCase):
    """The server's unit and the shipped configuration are ones the command takes."""

    def test_the_units_start_command_is_this_command_with_every_file_named(self):
        unit = (repo / "deploy" / "systemd" / "ti-adapter-boost.service").read_text()
        exec_start = [line for line in unit.splitlines() if line.startswith("ExecStart=")]
        self.assertEqual(len(exec_start), 1)
        words = exec_start[0][len("ExecStart="):].split()
        self.assertEqual(words[:3], ["/opt/trend-investing/adapter-venv/bin/python3", "-m", "adapter.ibkr"])
        args = _parser().parse_args([w.replace("%d", "/run/credentials/ti-adapter-boost.service")
                                     .replace("${TI_RUN}", "run-1") for w in words[3:]])
        self.assertEqual(args.command, "run")
        self.assertEqual(args.account_key, "IBKR_ACCOUNT_BOOST")
        self.assertEqual(args.engine_log, "/var/lib/trend-investing/engines/boost/run-1.log")
        self.assertEqual(args.socket, "/run/ti-engine-boost/engine.sock")
        self.assertEqual(args.pending, "/var/lib/trend-investing/adapters/boost/pending.json")
        self.assertEqual(args.streams, "/var/lib/trend-investing/data/streams/boost")
        self.assertEqual(args.cash_ledger, "/var/lib/trend-investing/flex/boost/cash-movements.jsonl")
        self.assertIn("-/var/lib/trend-investing/flex/boost", unit)
        self.assertIn("LoadCredential=account:/run/trend-investing/secrets/accounts/boost.env", unit)
        self.assertEqual(args.secrets, "/run/credentials/ti-adapter-boost.service/account")
        self.assertIn("Restart=no", unit)
        self.assertNotRegex(unit, r"\bD?U[0-9]{5,}", "no account number in the unit")

    def test_the_data_job_writes_the_stream_folder_the_adapter_reads(self):
        # The data job writes STREAMS/boost/<TI_RUN>/ (adapter/marketdata/
        # tidata.py); the adapter reads <--streams>/<run>, the run named by
        # its --engine-log, from the same run.env.
        data = (repo / "deploy" / "systemd" / "ti-data.service").read_text()
        adapter = (repo / "deploy" / "systemd" / "ti-adapter-boost.service").read_text()
        data_dir = re.search(r"^Environment=TI_DATA_DIR=(\S+)$", data, re.M).group(1)
        written = re.search(r"--streams (\S+)", data).group(1).replace("${TI_DATA_DIR}", data_dir)
        read = re.search(r"--streams (\S+)", adapter).group(1)
        self.assertEqual(read, written + "/boost")
        for unit in (data, adapter):
            self.assertIn("EnvironmentFile=", unit)
            self.assertIn("/var/lib/trend-investing/engines/boost/run.env", unit)
            self.assertIn("--engine-log /var/lib/trend-investing/engines/boost/${TI_RUN}.log", unit)
        self.assertIn("ReadOnlyPaths=/var/lib/trend-investing/engines/boost -" + read, adapter)

    def test_the_adapter_is_installed_with_the_calendar_the_input_table_and_the_log_reader_it_reads(self):
        provision = (repo / "deploy" / "provision.sh").read_text()
        body = provision[provision.index("step_adapter() {"):]
        body = body[:body.index("\n}\n")]
        for name in ("nyse_calendar.py", "kinds.py", "engine_log.py"):
            self.assertIn('"$here/../adapter/marketdata/{}" "$adapter_root.new/adapter/marketdata/"'.format(name), body)

    def test_the_adapter_is_handed_its_own_account_file_and_nothing_else(self):
        # One engine per account (ADR 0026 point 8): the Boost adapter never
        # sees another account's number or the alert URLs.
        unit = (repo / "deploy" / "systemd" / "ti-adapter-boost.service").read_text()
        loads = [line for line in unit.splitlines() if line.startswith("LoadCredential=")]
        # Loaded from the copy ti-unlock decrypts into a root-only tmpfs after
        # each boot; until then systemd refuses to start the adapter, naming
        # the file (ADR 0028: the account file rests on disk
        # only encrypted).
        self.assertEqual(loads, ["LoadCredential=account:/run/trend-investing/secrets/accounts/boost.env"])
        self.assertRegex(unit, r"(?m)^AssertPathExists=/run/trend-investing/secrets/accounts/boost\.env$")
        self.assertNotIn("secrets.env", "\n".join(l for l in unit.splitlines() if not l.startswith("#")))
        example = (repo / "deploy" / "etc" / "accounts" / "boost.env.example").read_text()
        keys = [l.split("=", 1)[0] for l in example.splitlines() if l and not l.startswith("#")]
        self.assertEqual(keys, ["IBKR_ACCOUNT_BOOST"])
        self.assertNotRegex(example, r"\bD?U[0-9]{5,}")
        secrets = (repo / "deploy" / "etc" / "secrets.env.example").read_text()
        self.assertNotIn("IBKR_ACCOUNT_BOOST=", secrets)
        provision = (repo / "deploy" / "provision.sh").read_text()
        self.assertIn('write_stub "$etc/accounts/boost.env" "$here/etc/accounts/boost.env.example"', provision)

    def test_the_tws_api_installer_runs_unprivileged_and_only_its_python_client_is_installed_as_root(self):
        provision = (repo / "deploy" / "provision.sh").read_text()
        body = provision[provision.index("step_twsapi() {"):]
        body = body[:body.index("\n}\n")]
        installer_run = r'\bsh "[^"]*installer[^"]*" -q'
        # A comment or a blank line inside a continued command ends it, so the next line is a command of its own, which
        # the joining below would hide.
        lines = body.splitlines()
        self.assertEqual([(l, c) for l, c in zip(lines, lines[1:]) if l.endswith("\\")
                          and ("#" in l or not c.strip() or c.lstrip().startswith("#"))], [],
                         "no comment or blank line inside a continued command")
        # The shell never continues a comment, so comments go before continued lines are joined.
        code = "\n".join(l for l in body.splitlines() if not l.strip().startswith("#"))
        runs = [l.strip() for l in re.sub(r"\\\n\s*", "", code).splitlines() if re.search(installer_run, l)]
        self.assertEqual(len(re.findall(installer_run, "\n".join(runs))), 1, runs)
        self.assertTrue(runs[0].startswith("(cd / && runuser -u "), "the vendor installer never runs as root: " + runs[0])
        self.assertRegex(body, r"\binstall -d .*-o root")

    def test_the_shipped_adapter_configuration_is_valid_and_sends_nothing(self):
        values = json.loads((repo / "deploy" / "etc" / "adapters" / "boost.json.example").read_text())
        self.assertNotIn("account_id", values, "the account comes from secrets.env")
        cfg = AdapterConfig.from_mapping(dict(values, account_id=ACCOUNT))
        self.assertEqual((cfg.mode, cfg.paper_sending_enabled), ("dry-run", False))
        self.assertEqual(cfg.client_id, 11, "Boost's client ID (deploy/etc/engines/boost.env)")


if __name__ == "__main__":
    unittest.main()
