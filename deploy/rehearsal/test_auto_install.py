"""The automatic-install decision (docs/manual/server.md, "Automatic installs"): real calendar, no server."""
import contextlib
import datetime as dt
import importlib.util
import io
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

REPO = Path(__file__).resolve().parents[2]
SCRIPT = REPO / "deploy/auto_install.py"
CALENDAR = REPO / "adapter/marketdata/nyse_calendar.py"
RELEASE = REPO / "deploy/release.sh"

PROGRAMS = "ti-engine engine\nti-reporter auto\noperator engine\nti-dashboard auto\nti-gateway-heal weekend\n"
OLD = "ti-reporter v0.1.9\nti-dashboard v0.1.9\nti-gateway-heal v0.1.9\n"
AUTO_DONE = "ti-reporter v0.1.10\nti-dashboard v0.1.10\nti-gateway-heal v0.1.9\n"
AUTO = ["ti-reporter", "ti-dashboard"]

WEDNESDAY = "2026-12-16T16:00:00Z"
SATURDAY = "2026-12-19T16:00:00Z"


def load():
    spec = importlib.util.spec_from_file_location("auto_install", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class Case(unittest.TestCase):
    def setUp(self):
        self.module = load()
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name)
        self.kill = self.folder / "stop"

    def ask(self, now=WEDNESDAY, newest="v0.1.10", installed=OLD, programs=PROGRAMS, calendar=CALENDAR, kill=None):
        """The program's exit code, the programs it prints and the reason it gives."""
        (self.folder / "programs").write_text(programs)
        (self.folder / "installed").write_text(installed)
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = self.module.main([
                "--now", now, "--newest", newest, "--installed", str(self.folder / "installed"),
                "--programs", str(self.folder / "programs"), "--calendar", str(calendar),
                "--kill-switch", str(self.kill if kill is None else kill)])
        names = out.getvalue().split()
        if code != self.module.MAY_INSTALL:
            self.assertEqual(names, [], "only permission may name programs")
        self.assertTrue(err.getvalue().strip(), "every answer gives its reason")
        return code, names, err.getvalue()

    def assert_refused(self, words="", **given):
        code, _, reason = self.ask(**given)
        self.assertEqual(code, self.module.REFUSED, (given, reason))
        self.assertIn(words, reason)

    def assert_held(self, words="", **given):
        code, _, reason = self.ask(**given)
        self.assertEqual(code, self.module.HELD, (given, reason))
        self.assertIn(words, reason)

    def assert_installs(self, names, **given):
        code, got, reason = self.ask(**given)
        self.assertEqual((code, got), (self.module.MAY_INSTALL, names), (given, reason))


class Classes(Case):
    def test_weekday_installs_auto_only_and_names_what_waits(self):
        self.assert_installs(AUTO)
        self.assertIn("ti-gateway-heal", self.ask()[2])

    def test_weekend_is_saturday_and_sunday_utc(self):
        everything = AUTO + ["ti-gateway-heal"]
        for now, names in (("2026-12-18T23:59:59Z", AUTO), ("2026-12-19T00:00:00Z", everything),
                           ("2026-12-20T23:59:59Z", everything), ("2026-12-21T00:00:00Z", AUTO),
                           ("2026-12-18T19:30:00-05:00", everything)):
            with self.subTest(now=now):
                self.assert_installs(names, now=now)

    def test_weekend_program_skipped_on_a_weekday_is_still_due_at_the_weekend(self):
        self.assert_held("ti-gateway-heal", installed=AUTO_DONE)
        self.assert_installs(["ti-gateway-heal"], installed=AUTO_DONE, now=SATURDAY)

    def test_engine_class_never_installs(self):
        done = AUTO_DONE.replace("heal v0.1.9", "heal v0.1.10")
        for engine in ("", "ti-engine v0.1.1\noperator initial\n"):
            for now in (WEDNESDAY, SATURDAY):
                with self.subTest(engine=engine, now=now):
                    code, _, _ = self.ask(installed=done + engine, now=now)
                    self.assertEqual(code, self.module.NOTHING_TO_DO)

    def test_the_class_comes_from_the_list(self):
        self.assert_installs(["ti-dashboard"], programs=PROGRAMS.replace("ti-reporter auto", "ti-reporter engine"))

    def test_the_list_ti_release_prints_is_read(self):
        listed = subprocess.run([str(RELEASE), "--programs"], check=True, capture_output=True, text=True).stdout
        rows = [line.split() for line in listed.splitlines()]
        installed = "".join(f"{name} v0.1.9\n" for name, kind in rows if kind != "engine")
        self.assert_installs([name for name, kind in rows if kind != "engine"],
                             programs=listed, installed=installed, now=SATURDAY)

    def test_bad_lists_refuse_everything(self):
        for programs in ("", "\n", PROGRAMS + "new-one nightly\n", PROGRAMS + "ti-reporter auto\n",
                         PROGRAMS + "ti-reporter engine\n", PROGRAMS + "lonely\n", PROGRAMS + "a b auto\n",
                         PROGRAMS + "\n", PROGRAMS + "../x auto\n", PROGRAMS.replace("auto", "AUTO")):
            with self.subTest(programs=programs):
                self.assert_refused(programs=programs)


class Versions(Case):
    def test_tags_compare_as_numbers(self):
        self.assert_installs(AUTO, installed=OLD, newest="v0.1.10")
        self.assert_installs(AUTO, installed=OLD, newest="v0.2.0")

    def test_equal_or_older_newest_is_nothing_to_do(self):
        for newest in ("v0.1.9", "v0.1.8", "v0.0.99"):
            with self.subTest(newest=newest):
                self.assertEqual(self.ask(newest=newest, now=SATURDAY)[0], self.module.NOTHING_TO_DO)

    def test_malformed_newest_tag_refuses(self):
        for tag in ("", "0.1.10", "v0.1", "v0.1.10-rc1", "v0.1.10\n", " v0.1.10", "v0.1.1٠", "v0.01.10", "latest"):
            with self.subTest(tag=tag):
                self.assert_refused(newest=tag)

    def test_bad_installed_list_refuses(self):
        for installed in ("", OLD.replace("ti-reporter v0.1.9\n", ""), OLD.replace("v0.1.9", "initial"),
                          OLD + "ti-reporter v0.1.9\n", OLD + "unlisted v0.1.9\n", OLD + "ti-engine\n"):
            with self.subTest(installed=installed):
                self.assert_refused(installed=installed)


class Times(Case):
    def check(self, day, held, allowed):
        for clock in held:
            with self.subTest(day=day, held=clock):
                self.assert_held(now=f"{day}T{clock}Z")
        for clock in allowed:
            with self.subTest(day=day, allowed=clock):
                self.assert_installs(AUTO + ["ti-gateway-heal"] * (dt.date.fromisoformat(day).weekday() > 4),
                                     now=f"{day}T{clock}Z")

    def test_daily_windows_hold_every_day_ends_included(self):
        for day in ("2026-12-16", "2026-12-19", "2026-12-25"):
            self.check(day, ("04:40:00", "05:20:00", "06:00:00", "06:00:59", "10:30:00", "12:00:00", "14:30:59"),
                       ("04:39:59", "06:01:00", "10:29:59", "14:31:00"))

    def test_winter_close(self):
        self.check("2026-12-16", ("20:35:00", "20:55:00", "21:15:00", "21:20:59"), ("20:34:59", "21:21:00"))

    def test_summer_close_and_the_fixed_time(self):
        self.check("2026-07-15", ("19:35:00", "19:55:00", "20:20:59", "20:35:00", "21:15:59"),
                   ("19:34:59", "20:21:00", "20:34:59", "21:16:00"))

    def test_early_close_and_the_fixed_time(self):
        self.check("2026-11-27", ("17:35:00", "17:55:00", "18:20:59", "20:35:00", "21:15:59"),
                   ("17:34:59", "18:21:00", "21:16:00"))

    def test_no_close_on_a_holiday_or_a_weekend(self):
        self.check("2026-12-25", (), ("20:55:00",))
        self.check("2026-12-19", (), ("20:55:00",))

    def test_naive_or_unreadable_time_refuses(self):
        for now in ("2026-12-16T16:00:00", "2026-12-16", "", "now"):
            with self.subTest(now=now):
                self.assert_refused(now=now)

    def test_decide_refuses_a_naive_datetime(self):
        with self.assertRaises(self.module.Refused):
            self.module.decide(dt.datetime(2026, 12, 16, 16), "v0.1.10", OLD, PROGRAMS, CALENDAR, self.kill)


class Calendar(Case):
    def test_year_outside_the_calendar_refuses(self):
        self.assert_refused("calendar", now="2031-01-04T16:00:00Z")

    def test_unusable_calendar_refuses_even_with_nothing_due(self):
        self.assert_refused("calendar", calendar=self.folder / "missing.py", newest="v0.1.9")
        for text in ("", "def broken(:\n", "raise SystemExit(10)\n",
                     "is_trading_day = lambda day: None\n",
                     "is_trading_day = lambda day: True\nsession_close = lambda day: None\n",
                     "import datetime as d\nis_trading_day = lambda day: True\n"
                     "session_close = lambda day: d.datetime(day.year, day.month, day.day, 21)\n",
                     "import datetime as d\nis_trading_day = lambda day: True\n"
                     "session_close = lambda day: d.datetime(2020, 1, 2, 21, tzinfo=d.timezone.utc)\n"):
            with self.subTest(text=text):
                path = self.folder / "calendar.py"
                path.write_text(text)
                self.assert_refused("calendar", calendar=path)


class KillSwitch(Case):
    def test_present_in_any_form_holds_everything(self):
        self.kill.touch()
        self.assert_held("kill switch", now=SATURDAY)
        self.kill.unlink()
        self.kill.symlink_to(self.folder / "nowhere")
        self.assert_held("kill switch")
        self.kill.unlink()
        self.kill.mkdir()
        self.assert_held("kill switch")

    def test_unknown_state_refuses(self):
        (self.folder / "file").touch()
        for kill in ("", "stop", self.folder / "no-folder/stop", self.folder / "file/stop"):
            with self.subTest(kill=kill):
                self.assert_refused("kill switch", kill=kill)
        with mock.patch.object(self.module.os, "lstat", side_effect=PermissionError("denied")):
            self.assert_refused("kill switch")


class ExitCodes(Case):
    def test_permission_is_a_code_no_crash_gives(self):
        codes = [self.module.NOTHING_TO_DO, self.module.REFUSED, self.module.MAY_INSTALL, self.module.HELD]
        self.assertEqual(codes, [0, 1, 10, 11])

    def test_unexpected_error_is_refused(self):
        with mock.patch.object(self.module, "decide", side_effect=RuntimeError("boom")):
            self.assert_refused("boom")

    def test_unreadable_input_file_is_refused(self):
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(self.module.main([
                "--now", WEDNESDAY, "--newest", "v0.1.10", "--installed", str(self.folder / "absent"),
                "--programs", str(self.folder / "absent"), "--calendar", str(CALENDAR),
                "--kill-switch", str(self.kill)]), self.module.REFUSED)

    def test_as_a_process(self):
        (self.folder / "programs").write_text(PROGRAMS)
        (self.folder / "installed").write_text(OLD)
        command = [sys.executable, str(SCRIPT), "--now", WEDNESDAY, "--newest", "v0.1.10",
                   "--installed", str(self.folder / "installed"), "--programs", str(self.folder / "programs"),
                   "--calendar", str(CALENDAR), "--kill-switch", str(self.kill)]
        done = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual((done.returncode, done.stdout.split()), (10, AUTO), done.stderr)
        self.assertNotIn(subprocess.run(command[:4], capture_output=True).returncode, (0, 10, 11))
        read, write = os.pipe()
        os.close(read)
        try:
            lost = subprocess.run(command, stdout=write, stderr=subprocess.DEVNULL)
        finally:
            os.close(write)
        self.assertNotIn(lost.returncode, (0, 10, 11), "an answer that could not be written is not permission")
        for closed in ("2>&-", ">&-"):
            with self.subTest(closed=closed):
                unheard = subprocess.run(["sh", "-c", f'exec "$@" {closed}', "sh", *command], capture_output=True, text=True)
                self.assertEqual((unheard.returncode, unheard.stdout), (1, ""), "a closed stream is not permission")


if __name__ == "__main__":
    unittest.main()
