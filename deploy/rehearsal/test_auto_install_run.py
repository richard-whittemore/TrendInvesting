"""Automatic installs and the last question before the swap (docs/manual/server.md)."""
import contextlib
import fcntl
import hashlib
from http.client import BadStatusLine
import importlib.util
import io
import json
import os
from pathlib import Path
import runpy
import shlex
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock

if __package__:
    from .test_auto_install import AUTO_DONE, CALENDAR, OLD, PROGRAMS, RELEASE, SATURDAY, SCRIPT, WEDNESDAY
else:
    from test_auto_install import AUTO_DONE, CALENDAR, OLD, PROGRAMS, RELEASE, SATURDAY, SCRIPT, WEDNESDAY

RUNNER = SCRIPT.with_name("auto_install_run.py")
CONFIRM = SCRIPT.with_name("auto_install_confirm.py")
TAG = "v0.1.10"
DONE = OLD.replace("v0.1.9", TAG)
STABLE = dict(tag_name=TAG, draft=False, prerelease=False)
CLEAN = "current: v0.1.9\nprevious: v0.1.8\nlock: none\n.replaced: none\n"

# Re-read inputs in child processes, including when the release already
# holds its lock. Nothing on the host is installed or restarted.
STUB = r"""#!/bin/sh
set -eu
cd "$(dirname "$0")"
echo "$*" >> calls
echo "${HOME-unset}" >> homes
test -z "${TI_RELEASE_NO_ROOT-}${TI_RELEASE_NOW-}${TI_GH-}${TI_REHEARSAL-}" || exit 33
case "$1" in
  --status) cat status ;;
  --programs) cat programs ;;
  --installed) cat installed ;;
  --rollback)
    echo 'rollback detail https://private.invalid ghp_NEVER_PRINT' >&2
    test ! -e rollback-fails ;;
  *)
    names='ti-reporter ti-dashboard'
    if test "$1" = --auto-only; then shift; else names="$names ti-gateway-heal"; fi
    test "$1" = --confirm && test "$#" = 3 || exit 4
    if test -e bad; then
        echo 'gh: ghp_DO_NOT_PRINT' >&2
        echo 'ti-release: ti-dashboard failed its build attestation for v0.1.10' >&2
        exit 1
    fi
    if test -e noop; then echo "ti-release: $3 is already installed; nothing to do"; exit 0; fi
    if test -e before; then . ./before; fi
    rc=0
    "$2" "$3" $names || rc=$?
    echo "$rc" >> answers
    test "$rc" = 0 || exit "$rc"
    cp after installed
    cp post-status status
    touch swapped
    if test -e operator; then echo "ti-release:   operator: changed (old -> new)"; fi
    ;;
esac
"""

SYSTEMD = r"""#!/bin/sh
set -eu
cd "$(dirname "$0")"
case "$*" in *list-units*--state=failed*) ;; *) exit 3 ;; esac
test ! -e offline || exit 1
echo 'existing.service loaded failed failed Old'
if test -e swapped; then
    test ! -e lost || exit 1
    if test -e failed; then while read -r unit; do echo "$unit loaded failed failed New"; done < failed; fi
fi
"""


# The Go commands use ContinueOnError except gateway-heal (ExitOnError).
HELP = r"""#!/bin/sh
cd "$(dirname "$0")"
name=${0##*/}
echo "$name $*" >> starts
test -z "${SECRET-}${TI_AUTO_INSTALL-}" || exit 3
case "$name" in
    ti-gateway-heal) echo "Usage of $0:" >&2; exit 0 ;;
    journal-query) echo 'Usage of journal-query orders:' ;;
    operator) echo 'Usage of operator approve:' ;;
    *) echo "Usage of ${name#ti-}:" ;;
esac
echo 'flag: help requested' >&2
exit 1
"""


class Case(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location("auto_install_run", RUNNER)
        self.runner = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.runner)
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name).resolve()
        self.write("programs", PROGRAMS)
        self.write("installed", OLD + "ti-engine unknown\noperator unknown\n")
        self.write("after", AUTO_DONE)
        self.write("status", CLEAN)
        self.write("post-status", CLEAN.replace("v0.1.9", TAG))
        self.runner.BIN = self.root / "probes"
        self.runner.BIN.mkdir()
        for name in ("ti-reporter", "ti-dashboard", "ti-gateway-heal", "journal-query", "universe-rank", "operator"):
            self.write(f"probes/{name}", HELP).chmod(0o755)
        self.record = self.root / "lock.failed"
        self.limits = []
        bounded = self.runner.bounded

        def short(operation, seconds, reason):
            self.limits.append(seconds)
            return bounded(operation, 0.15 if "dashboard" in reason else seconds, reason)

        self.runner.bounded = short
        self.write("calls", "")
        for name, script in (("release", STUB), ("systemctl", SYSTEMD)):
            self.write(name, script).chmod(0o755)
        self.requests = []
        self.dashboard = 200
        self.pages = [json.dumps([dict(STABLE, tag_name="v0.1.9"), STABLE,
                                  dict(STABLE, tag_name="v4.0.0", prerelease=True),
                                  dict(STABLE, tag_name="v5.0.0", draft=True)]).encode()]

    def write(self, name, body=""):
        path = self.root / name
        path.write_text(body)
        return path

    def open_url(self, url, timeout):
        self.requests.append(url)
        self.assertGreater(timeout, 0)
        if url.startswith("https://api.github.com/repos/richard-whittemore/TrendInvesting/releases?"):
            page = len(self.requests)
            response = io.BytesIO(self.pages[page - 1])
            response.status = 200
            response.headers = {"Link": '<https://example.invalid/>; rel="next"'} if page < len(self.pages) else {}
        else:
            self.assertEqual(url, "http://127.0.0.1:8088/")
            response = io.BytesIO(b"ok")
            if isinstance(self.dashboard, list):
                status = self.dashboard.pop(0)
                if isinstance(status, Exception):
                    raise status
                response.status = status
            else:
                response.status = self.dashboard
            response.headers = {}
        return response

    def check(self, expected, *flags, now=WEDNESDAY):
        self.requests.clear()
        self.write("calls")
        args = ["--now", now, "--calendar", str(CALENDAR), "--kill-switch", str(self.root / "stop"),
                "--release", str(self.root / "release"), "--systemctl", str(self.root / "systemctl"),
                "--lock", str(self.root / "lock"), *flags]
        stream = io.StringIO()
        with contextlib.redirect_stdout(stream), contextlib.redirect_stderr(stream):
            code = self.runner.main(args, open_url=self.open_url)
        self.output = stream.getvalue().strip().splitlines()
        self.assertEqual(code, expected, self.output)
        line = self.output[-1]
        self.assertTrue(line.startswith("auto-install: "), self.output)
        self.assertNotIn("NEVER_PRINT", stream.getvalue())
        self.assertNotIn("DO_NOT_PRINT", stream.getvalue())
        self.calls = (self.root / "calls").read_text().splitlines()
        self.attempts = [cmd for cmd in self.calls if "--confirm" in cmd]
        for command in self.calls:
            self.assertFalse({"--engine", "--unverified", "ti-engine"} & set(command.split()), command)
        return line


class Runner(Case):
    def test_rollback_requires_our_tag_and_idle_finished_status(self):
        current = (self.root / "post-status").read_text()
        for status in (CLEAN, current.replace(TAG, "v0.1.11"), current.replace("lock: none", "lock: held"),
                       current + "engine install: UNFINISHED", current + "programs install: UNFINISHED", ""):
            with self.subTest(status=status):
                self.write("lock")
                self.record.unlink(missing_ok=True)
                self.write("status", CLEAN)
                self.write("post-status", status)
                self.write("installed", OLD)
                self.write("after", OLD)
                self.assertIn("release changed meanwhile", self.check(1))
                self.assertEqual(self.calls[-1], "--status")
                self.assertNotIn("--rollback", self.calls)
                self.assertEqual((self.root / "lock").read_text(), TAG)

    def test_failed_tag_flushed_once_then_only_higher(self):
        self.write("after", OLD)
        with mock.patch.object(os, "replace", wraps=os.replace) as replace, \
             mock.patch.object(os, "fsync", wraps=os.fsync) as sync:
            self.assertIn("rollback succeeded", self.check(1))
            self.assertEqual(replace.call_count, 1)
            self.assertGreaterEqual(sync.call_count, 5)  # marker, directory, record, directory, clear
        self.assertEqual(self.record.read_text().strip(), TAG)
        self.assertEqual(self.calls[-2:], ["--status", "--rollback"])
        for tag in (TAG, "v0.1.9", "v0.1.8"):
            self.pages = [json.dumps([dict(STABLE, tag_name=tag)]).encode()]
            self.assertIn(TAG, self.check(0))
            self.assertEqual(len(self.output), 1)
            self.assertFalse(self.attempts)
        self.pages = [json.dumps([dict(STABLE, tag_name="v0.1.11")]).encode()]
        self.write("after", AUTO_DONE.replace(TAG, "v0.1.11"))
        self.assertIn("installed v0.1.11", self.check(0))

    def test_put_back_blocks_retry_but_pre_swap_error_does_not(self):
        self.write("bad")
        self.check(1)
        self.assertFalse(self.record.exists())
        (self.root / "bad").unlink()
        self.write("before", """echo 'ti-release: v0.1.10 did not install, or the dashboard did not stay up on it; putting v0.1.9 back'
echo 'ti-release: release v0.1.10 not installed; the previous build (v0.1.9) was put back'
exit 1""")
        self.check(1)
        self.assertTrue(self.attempts)
        self.assertIn("failed", self.check(0))
        self.assertFalse(self.attempts)

    def test_record_write_failure_keeps_marker_even_after_rollback(self):
        self.write("after", OLD)
        with mock.patch.object(os, "replace", side_effect=OSError):
            line = self.check(1)
        self.assertIn("could not be saved", line)
        self.assertIn("rollback succeeded", line)
        self.assertIn("unfinished", self.check(1))

    def test_put_back_after_save_failure(self):
        self.write("before", """echo 'ti-release: release v0.1.10 not recorded; the previous build (v0.1.9) was put back'
exit 1""")
        self.check(1)
        self.assertIn("failed", self.check(0))
        self.assertFalse(self.attempts)

    def test_bad_record_blocks_install(self):
        for data in ("", "bad", TAG + "\n" + TAG):
            self.write("lock.failed", data)
            self.assertIn("failed tag", self.check(1))
            self.assertFalse(self.attempts)
        self.record.unlink()
        self.record.symlink_to(self.write("other", TAG + "\n"))
        self.assertIn("failed tag", self.check(1))
        self.record.unlink()
        self.record.mkdir()
        self.assertIn("failed tag", self.check(1))

    def test_release_gets_root_home(self):
        with mock.patch.dict(os.environ, HOME="/tmp"):
            self.check(0)
        self.assertEqual(set((self.root / "homes").read_text().splitlines()), {"/root"})

    def test_listing_page_100_and_total_budget(self):
        self.pages = [json.dumps([dict(STABLE, tag_name="v0.1.9")]).encode()] * 99 + self.pages
        self.assertIn(TAG, self.check(0))
        self.assertEqual(self.limits[0], 120)

    def test_read_only_start_checks_for_whole_swap(self):
        self.write("programs", PROGRAMS + "journal-query auto\nuniverse-rank auto\nti-gateway-start weekend\n")
        extra = "journal-query v0.1.9\nuniverse-rank v0.1.9\nti-gateway-start v0.1.9\n"
        self.write("installed", AUTO_DONE + extra)
        self.write("after", DONE + extra.replace("v0.1.9", TAG))
        self.write("before", 'names="$names operator journal-query universe-rank ti-gateway-start"\ntouch operator')
        with mock.patch.dict(os.environ, SECRET="private"), mock.patch.object(subprocess, "run", wraps=subprocess.run) as run:
            self.check(0, now=SATURDAY)
        self.assertTrue((self.runner.BIN / "starts").is_file())
        starts = (self.runner.BIN / "starts").read_text().splitlines()
        self.assertEqual(starts[0], "ti-reporter -h")
        self.assertCountEqual(starts, ["ti-reporter -h", "ti-dashboard -h", "ti-gateway-heal -h",
                                       "journal-query orders -h", "universe-rank -h", "operator approve -h"])
        for call in run.call_args_list:
            if "-h" in call.args[0]:
                self.assertLessEqual(call.kwargs["timeout"], 5)

    def test_broken_reporter_rolls_back_even_on_exit_one(self):
        self.write("probes/ti-reporter", "#!/bin/sh\necho crashed >&2\nexit 1\n")
        line = self.check(1)
        self.assertIn("ti-reporter", line)
        self.assertIn("rollback succeeded", line)

    def test_unrelated_units_are_named_without_rollback(self):
        units = ["ti-flex@boost.service", "ti-data.service", "ti-gateway.service", "ti-reporter@boost.timer"]
        self.write("failed", "\n".join(units) + "\n")
        line = self.check(0)
        for unit in units:
            self.assertIn(unit, line)
        self.assertNotIn("--rollback", self.calls)

    def test_failure_pager_runs_replaced_reporter(self):
        self.write("failed", "ti-unit-failed@ti-data.service.service\nti-flex@boost.service\n")
        line = self.check(1)
        self.assertIn("rollback succeeded", line)
        self.assertIn("ti-unit-failed@ti-data.service.service", line)
        self.assertIn("ti-flex@boost.service", line)

    def test_dashboard_retries_with_one_budget(self):
        self.dashboard = [ConnectionRefusedError(), BadStatusLine("bad"), 503, 200]
        with mock.patch.object(time, "sleep"):
            self.check(0)
        self.assertEqual(self.limits, [120, 30])
        self.assertFalse(self.dashboard)

    def test_first_non_window_alert_and_redacted_journal_before_summary(self):
        self.write("before", """echo 'tool detail token=NEVER_PRINT'
echo 'ti-release: ALERT: the maintenance window could not be closed'
echo 'ti-release: ALERT: putting v0.1.9 back failed partway'
echo 'ti-release: ALERT: later'
echo 'ti-release: ALERT: the maintenance window could not be closed'
exit 1""")
        line = self.check(1)
        self.assertIn("failed partway", line)
        self.assertIn("tool detail", self.output[0])
        self.assertIn("maintenance window", self.output[-2])

    def test_failed_weekend_rolls_back_whole_move_and_logs_both_commands(self):
        self.write("installed", AUTO_DONE)
        self.write("before", "echo 'install detail password=NEVER_PRINT'")
        self.write("after", DONE)
        self.write("lost")
        self.assertIn("all programs moved since the previous build", self.check(1, now=SATURDAY))
        self.assertIn("install detail", self.output[0])
        self.assertIn("rollback detail", self.output[-2])
        self.assertNotIn("private.invalid", str(self.output))

    def test_hanging_open_and_repeated_alarm_not_swallowed_as_socket_error(self):
        def hang(*args, **kwargs):
            try:
                time.sleep(0.25)
            except OSError:
                return "socket swallowed alarm"
            except Exception:
                time.sleep(0.25)  # a second alarm must interrupt this too
            return "late"
        self.open_url = hang
        bounded = self.runner.bounded
        self.runner.bounded = lambda op, seconds, reason: bounded(op, 0.02, reason)
        self.assertIn("GitHub", self.check(1))
        self.assertFalse(self.attempts)
        with self.assertRaises(self.runner.Failure):
            bounded(hang, 0.02, "deadline")

    def test_fixed_time_refused_before_real_release_lookup(self):
        with mock.patch.object(self.runner, "query", side_effect=AssertionError) as query:
            line = self.check(1, "--release", "/usr/local/sbin/ti-release")
            self.assertIn("--now", line)
            query.assert_not_called()

    def test_signalled_release_keeps_marker_and_blocks_next_run(self):
        self.write("before", 'kill -TERM "$$"')
        self.assertIn("exited -", self.check(1))
        self.assertEqual((self.root / "lock").read_text(), TAG)
        self.assertIn("unfinished", self.check(1))
        self.assertFalse(self.calls)

    def test_group_writable_parent(self):
        parent = self.root / "shared"
        parent.mkdir()
        parent.chmod(0o770)
        calendar = self.write("shared/calendar.py", CALENDAR.read_text())
        self.assertIn("writable", self.check(1, "--calendar", str(calendar)))

    def test_short_content_length(self):
        original = self.open_url

        def short(url, timeout):
            response = original(url, timeout)
            response.headers["Content-Length"] = str(len(self.pages[0]) + 1)
            return response
        self.open_url = short
        self.assertIn("incomplete", self.check(1))
        self.assertFalse(self.attempts)

    def test_proxies_disabled(self):
        with mock.patch.object(self.runner, "build_opener") as build, contextlib.redirect_stdout(io.StringIO()):
            self.runner.main(["--kill-switch", str(self.write("stop"))])
            proxy = next(h for h in build.call_args.args if isinstance(h, self.runner.ProxyHandler))
            self.assertEqual(proxy.proxies, {})

    def test_engine_programs_must_keep_engine_class(self):
        for name in ("operator", "ti-engine"):
            self.write("programs", PROGRAMS.replace(name + " engine", name + " auto"))
            self.assertIn("unexpected class", self.check(1))
            self.assertFalse(self.attempts)

    def test_real_release_installs_only_auto_in_a_temporary_prefix(self):
        # As in test-release.sh, tiny inert ELF headers stand in for the
        # programs. Only local copies, no GitHub, credentials, root or systemd.
        listing = subprocess.check_output([RELEASE, "--programs"], text=True)
        programs = dict(line.split() for line in listing.splitlines())
        machine = 183 if os.uname().machine in ("arm64", "aarch64") else 62
        (self.root / "bin").mkdir()
        for tag in ("v0.1.9", TAG):
            build = self.root / "releases" / tag
            build.mkdir(parents=True)
            sums = []
            for name in programs:
                data = b"\x7fELF" + bytes(14) + bytes([machine, 0]) + f"{name} {tag}".encode()
                (build / name).write_bytes(data)
                sums.append(f"{hashlib.sha256(data).hexdigest()}  {name}\n")
                if tag != TAG:
                    (self.root / "bin" / name).write_bytes(data)
            (build / "checksums.txt").write_text("".join(sums))
            (build / ".programs").write_text("eight\n")
            (build / "attestation.sigstore.json").touch()
        self.write("releases/current", "v0.1.9\n")
        self.write("bin/BUILD", "v0.1.9\n")
        self.write("maintenance", '#!/bin/sh\nif test "$1" = left; then echo 300; fi\n').chmod(0o755)
        self.write("sync", "#!/bin/sh\nexit 0\n").chmod(0o755)
        self.write("curl", r"""#!/bin/bash
while test "$1" != -o; do shift; done
case "$3" in
  */git/ref/*) echo '{"object":{"type":"commit","sha":"0123456789012345678901234567890123456789"}}' > "$2" ;;
  */compare/*) echo '{"status":"identical"}' > "$2" ;;
  *) cp "$3" "$2" ;;
esac
""").chmod(0o755)
        self.write("release", r"""#!/bin/sh
set -eu
cd "$(dirname "$0")"
echo "$*" >> calls
export PATH="$PWD:$PATH" TMPDIR="$PWD" TI_PREFIX="$PWD" TI_LINK_DIR="$PWD/links" TI_UNIT_DIR="$PWD"
export TI_RELEASE_URL="$PWD/releases" TI_RELEASE_API="$PWD" TI_RELEASE_NO_ROOT=1 TI_RELEASE_ANY_ARCH=1
export TI_SYSTEMCTL=true TI_GH=true TI_RELEASE_SETTLE=0 TI_MAINTENANCE="$PWD/maintenance" TI_RELEASE_NOW=120
exec """ + shlex.quote(str(RELEASE)) + ' "$@"\n')
        self.assertIn(TAG, self.check(0))
        self.assertEqual(self.attempts, [f"--auto-only --confirm {CONFIRM} {TAG}"])
        for name, kind in programs.items():
            expected = TAG if kind == "auto" else "v0.1.9"
            self.assertEqual((self.root / "bin" / name).read_bytes(),
                             (self.root / "releases" / expected / name).read_bytes())

    def test_no_partial_weekend_downgrade_or_rollback(self):
        self.write("programs", PROGRAMS + "ti-gateway-start weekend\n")
        self.write("installed", OLD + "ti-gateway-start v0.1.11\n")
        self.check(1, now=SATURDAY)
        self.assertFalse(self.attempts)
        self.assertNotIn("--rollback", self.calls)

    def test_bad_tags_and_calendar_give_actionable_reasons(self):
        self.write("installed", OLD.replace("v0.1.9", "unknown"))
        self.assertIn("ti-reporter", self.check(1))
        self.write("installed", OLD)
        self.assertIn("calendar", self.check(1, now="2031-01-04T16:00:00Z"))

    def test_rejected_release_does_not_page_credentials(self):
        self.write("before", """echo 'ti-release: bad attestation token=NEVER_PRINT' >&2
exit 1
""")
        line = self.check(1)
        self.assertIn("bad attestation", line)
        self.assertNotIn("NEVER_PRINT", line)

    def test_weekday_numeric_newest_no_inherited_test_controls_and_operator_report(self):
        self.write("before", 'names="$names operator"\ntouch operator')
        with mock.patch.dict(os.environ, TI_RELEASE_NO_ROOT="1", TI_GH="bad", TI_REHEARSAL="1",
                             TI_RELEASE_NOW="0", TI_AUTO_INSTALL="bad"):
            line = self.check(0)
        self.assertEqual(self.attempts, [f"--auto-only --confirm {CONFIRM} {TAG}"])
        for word in (TAG, "ti-dashboard", "ti-reporter", "operator", "engine"):
            self.assertIn(word, line)
        self.assertNotIn("ti-gateway", line)
        self.assertEqual(len(self.requests), 2)

    def test_weekend_finishes_same_tag_with_auto_already_there(self):
        self.pages.insert(0, json.dumps([dict(STABLE, tag_name="v0.1.9")]).encode())
        self.write("installed", AUTO_DONE)
        self.write("after", DONE)
        line = self.check(0, now=SATURDAY)
        self.assertEqual(self.attempts, [f"--confirm {CONFIRM} {TAG}"])
        self.assertIn("ti-gateway-heal", line)
        self.assertNotIn("ti-dashboard", line)

    def test_switch_before_network(self):
        (self.root / "stop").symlink_to("missing")
        self.assertIn("kill switch", self.check(0))
        self.assertEqual((self.calls, self.requests), ([], []))

    def test_all_forbidden_windows(self):
        for at in ("12-19T04:40", "12-16T14:30", "07-15T20:35", "07-15T19:35", "11-27T17:35", "12-16T21:20"):
            with self.subTest(at=at):
                self.assertIn("held", self.check(0, now=f"2026-{at}:00Z"))
                self.assertFalse(self.attempts)

    def test_no_engine_upgrade_and_weekend_waits(self):
        for installed in (DONE, AUTO_DONE):
            self.write("installed", installed + "ti-engine v0.1.1\noperator v0.1.1\n")
            self.check(0)
            self.assertFalse(self.attempts)

    def test_no_guessing_at_tags(self):
        for bad in ("unknown", "initial", "v1.2.03"):
            self.write("installed", OLD.replace("v0.1.9", bad))
            self.check(1)
            self.assertFalse(self.attempts)

    def test_api_errors_never_choose_an_older_release(self):
        for body in (b"bad", b"{}", b"[]", b" " * (9 << 20) + json.dumps([STABLE]).encode(),
                     b'[{"draft":true,"draft":false,"prerelease":false,"tag_name":"v0.1.10"}]',
                     json.dumps([dict(STABLE, draft=True)]).encode(),
                     *[json.dumps([STABLE, bad]).encode() for bad in
                       ({}, dict(STABLE, draft=0), dict(STABLE, tag_name="v0.01.11"),
                        dict(STABLE, published_at=None), dict(STABLE, prerelease="false"))]):
            with self.subTest(length=len(body)):
                self.pages = [body]
                self.assertIn("GitHub", self.check(1))
                self.assertFalse(self.attempts)

    def test_incomplete_listing_never_selects_from_first_page(self):
        self.pages.append(b"bad")
        self.assertIn("GitHub", self.check(1))
        self.assertFalse(self.attempts)
        self.pages = self.pages[:1] * 101
        self.assertIn("GitHub", self.check(1))
        self.assertEqual(len(self.requests), 100)
        self.assertFalse(self.attempts)

    def test_busy_runner_covers_health_and_failed_rollback_blocks_another_run(self):
        locked = []

        def probe(url, timeout):
            if url == self.runner.DASHBOARD:
                with (self.root / "lock").open("rb") as lock:
                    self.assertEqual(lock.read(), TAG.encode())
                    with self.assertRaises(BlockingIOError):
                        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    locked.append(True)
                raise TimeoutError("private detail")
            return original(url, timeout)

        original = self.open_url
        self.open_url = probe
        self.write("rollback-fails")
        line = self.check(1)
        self.assertTrue(locked)
        self.assertIn("dashboard", line)
        self.assertNotIn("private detail", line)
        self.assertEqual(self.calls.count("--rollback"), 1)
        self.assertIn("unfinished", self.check(1))
        self.assertEqual(self.calls, [])

    def test_bad_attestation_once_no_rollback(self):
        self.write("bad")
        line = self.check(1)
        self.assertIn("failed its build attestation", line)
        self.assertNotIn("DO_NOT_PRINT", line)
        self.assertEqual(len(self.attempts), 1)
        self.assertNotIn("--rollback", self.calls)

    def test_no_install_if_systemd_unavailable_before(self):
        self.write("offline")
        self.assertIn("systemd", self.check(1))
        self.assertFalse(self.attempts)

    def test_noop_never_undoes_someone_elses_install(self):
        self.write("noop")
        self.dashboard = 503
        self.check(0)
        self.assertNotIn("--rollback", self.calls)

    def test_health_failure_rolls_back_once_even_when_rollback_fails(self):
        for fault, reason in (("after", "ti-reporter"), ("failed", "ti-reporter@boost.service"),
                              ("lost", "systemd"), ("dashboard", "dashboard")):
            with self.subTest(fault=fault):
                self.write("installed", OLD)
                self.write("after", OLD if fault == "after" else AUTO_DONE)
                if fault in ("failed", "lost"):
                    self.write(fault, "ti-reporter@boost.service\n")
                if fault == "dashboard":
                    self.dashboard = 503
                    self.write("rollback-fails")
                line = self.check(1)
                self.assertIn(reason, line)
                self.assertIn("rollback failed" if fault == "dashboard" else "rollback succeeded", line)
                self.assertEqual(self.calls.count("--rollback"), 1)
                (self.root / "swapped").unlink()
                self.record.unlink(missing_ok=True)
                if fault in ("failed", "lost"):
                    (self.root / fault).unlink()

    def test_busy_or_interrupted_runner_and_release(self):
        with self.write("lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            self.check(0)
            self.assertFalse(self.attempts)
        self.write("lock", TAG)
        self.check(1)
        self.assertFalse(self.attempts)
        self.write("lock")
        for status in ("", CLEAN.replace("v0.1.8", "v0.1.9"), CLEAN + "programs install: UNFINISHED",
                       CLEAN + "engine install: UNFINISHED",
                       CLEAN.replace("lock: none", "lock: held"), CLEAN.replace(".replaced: none", ".replaced: kept")):
            self.write("status", status)
            self.check(1)
            self.assertFalse(self.attempts)

    def test_real_entry_point_ignores_inherited_settings_and_does_not_echo_bad_flags(self):
        switch = self.write("stop")
        command = [RUNNER, "--kill-switch", switch]
        held = subprocess.run(command, capture_output=True, text=True, env={"TI_AUTO_INSTALL": "ignored"})
        self.assertEqual(held.returncode, 0, held.stderr)
        self.assertIn("kill switch", held.stdout)
        bad = subprocess.run([*command, "--bogus=SECRET"], capture_output=True, text=True)
        self.assertEqual(bad.returncode, 1)
        self.assertNotIn("SECRET", bad.stderr)

    def test_writable_code_refused(self):
        for flag, source in (("--decision", SCRIPT), ("--calendar", CALENDAR), ("--confirm", CONFIRM)):
            path = self.write(source.name, source.read_text())
            path.chmod(0o775)
            self.check(1, flag, str(path))
            self.assertFalse(self.attempts)

    def test_other_owner_refused(self):
        path = self.write("calendar.py", CALENDAR.read_text())
        info = path.stat()
        other = mock.Mock(st_uid=os.geteuid() + 10, st_mode=info.st_mode)
        original = Path.stat
        with mock.patch.object(Path, "stat", lambda p, **kw: other if p == path else original(p, **kw)):
            self.assertIn("owner", self.check(1, "--calendar", str(path)))
            self.assertFalse(self.attempts)


class Confirm(Case):
    def direct_confirm(self, release, lookup):
        settings = dict(tag=TAG, engine=False, release=release, now=SATURDAY, decision=str(SCRIPT),
                        calendar=str(CALENDAR), kill_switch=str(self.root / "stop"))
        bounded = self.runner.bounded

        def short(operation, seconds, reason):
            self.limits.append(seconds)
            return bounded(operation, 0.08, reason)
        with mock.patch.dict(os.environ, TI_AUTO_INSTALL=json.dumps(settings)), \
             mock.patch.dict(sys.modules, auto_install_run=self.runner), \
             mock.patch.object(sys, "path", sys.path.copy()), mock.patch.object(sys, "argv", [str(CONFIRM), TAG, "ti-reporter"]), \
             mock.patch.object(self.runner, "bounded", short), mock.patch.object(self.runner, "query", side_effect=lookup) as query:
            with self.assertRaises(SystemExit) as result:
                runpy.run_path(str(CONFIRM), run_name="__main__")
            self.assertEqual(result.exception.code, 1)
            self.assertEqual(self.limits, [16, 0.08])
            return query

    def test_real_release_refuses_fixed_time_in_confirm(self):
        self.direct_confirm("/usr/local/sbin/ti-release", [PROGRAMS, OLD]).assert_not_called()

    def test_confirm_hanging_lookup(self):
        def lookup(command, flag):
            time.sleep(0.25)
            return PROGRAMS if flag == "--programs" else OLD
        self.direct_confirm(str(self.root / "release"), lookup).assert_called_once()

    def answer(self, expected, before="", now=WEDNESDAY, *flags):
        self.write("answers")
        self.write("before", before)
        self.check(int(expected == 1), *flags, now=now)
        self.assertEqual((self.root / "answers").read_text().splitlines(), [str(expected)], before)
        self.assertNotIn("--rollback", self.calls)
        if expected:
            self.assertFalse((self.root / "swapped").exists())

    def test_new_switch_and_margin_hold(self):
        self.answer(11, now="2026-12-16T10:28:00Z")
        self.answer(11, "touch stop")

    def test_sunday_crossing_monday_loses_weekend_permission(self):
        self.answer(1, now="2026-12-20T23:59:00Z")

    def test_wrong_tag_empty_duplicate_unknown_weekday_weekend_engine_operator_or_downgrade(self):
        for before in ('set -- "$1" "$2" v1.0.0', 'names=""', 'names="$names ti-dashboard"',
                       'names="$names missing"', 'names="$names ti-gateway-heal"', 'names="operator"',
                       'names="$names ti-engine operator"', 'names="$names ti-engine"',
                       'echo "ti-dashboard v2.0.0" > installed; echo "ti-reporter v0.1.9" >> installed; '
                       'echo "ti-gateway-heal v0.1.9" >> installed'):
            with self.subTest(before=before):
                self.answer(1, before)

    def test_fresh_class_installed_and_zero_decision(self):
        self.write("after", DONE)
        for before in ("sed 's/ti-dashboard auto/ti-dashboard engine/' programs > next; mv next programs",
                       "cp after installed", "echo bad > installed", "echo bad > programs"):
            self.write("programs", PROGRAMS)
            self.write("installed", OLD)
            self.answer(1, before)

    def test_crash_and_untrusted_code_after_first_answer(self):
        for change in ("echo 'raise SystemExit(0)' > decision.py", "chmod 666 decision.py"):
            decision = self.write("decision.py", SCRIPT.read_text())
            self.answer(1, change, WEDNESDAY, "--decision", str(decision))

    def test_confirm_without_runner_context(self):
        result = subprocess.run([CONFIRM, TAG, "ti-dashboard"], env={}, capture_output=True)
        self.assertEqual(result.returncode, 1)

    def test_operator_refused_in_engine_context_or_if_its_class_changes(self):
        self.answer(1, """names="$names operator"
TI_AUTO_INSTALL=$(echo "$TI_AUTO_INSTALL" | sed 's/"engine": false/"engine": true/')""")
        self.answer(1, """names="$names operator"
sed 's/operator engine/operator auto/' programs > next; mv next programs""")

    def test_lost_calendar_and_release_calls(self):
        calendar = self.write("calendar.py", CALENDAR.read_text())
        self.answer(1, "chmod 666 calendar.py", WEDNESDAY, "--calendar", str(calendar))
        self.answer(1, "chmod 644 release")


if __name__ == "__main__":
    unittest.main()
