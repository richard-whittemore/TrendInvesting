"""B4 of first-paper-order.md with synthetic committed logs, no Gateway or systemd."""
import ast
import hashlib
import importlib.util
import io
import json
import math
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest
from datetime import date, timezone
from pathlib import Path
from unittest.mock import Mock, patch

HERE = Path(__file__).resolve().parent
IBKR = HERE.parents[1] / "adapter/ibkr"
spec = importlib.util.spec_from_file_location("paper_start", HERE / "paper-start.py")
start = importlib.util.module_from_spec(spec)
with patch.object(sys, "path", [str(IBKR), str(IBKR / "tests"), *sys.path]):
    spec.loader.exec_module(start)
    from engine_double import (CONFIGURATION_HASH, CONFIGURATION_TYPE, STRATEGY_VERSION,
                               LoggedEngine, final_hash, run_approval)
    from marketdata import engine_log, nyse_calendar


def deliver(engine, kind, payload, ident=None, at="2026-10-26T20:00:00Z", source=None):
    raw = json.dumps(payload, separators=(",", ":"))
    event = dict(id=ident or kind, type=kind, source=source or ("marketdata" if ident else "ibkr"),
                 sequence=engine.next_sequence, correlation_id=engine.path.stem,
                 event_time=at, recorded_at=at, envelope_version=1, schema_version=1,
                 configuration_hash=engine.configuration_hash, strategy_version=engine.strategy_version,
                 payload=payload, payload_hash=hashlib.sha256(raw.encode()).hexdigest())
    engine.decide(event)
    return event


START = "start ti-adapter-boost"
INVOCATION = "show -p InvocationID --value ti-adapter-boost"
ID = "0123456789abcdef0123456789abcdef"
START_STOP = "STOP: cannot read this adapter start's invocation."
FINAL_STOP = "STOP: cannot confirm the same adapter start is still active."
SUCCESS = "risk.reconciliation.result classification=matched action=continue"
POLL = "is-active --quiet ti-adapter-boost"
FINAL = "is-active ti-adapter-boost"
BOTH = "show -p ActiveState -p InvocationID ti-adapter-boost"
CLEANUP = ["stop ti-adapter-boost", "reset-failed ti-adapter-boost", "show -p ActiveState --value ti-adapter-boost"]
HAND_CHECK = "../manual/server.md#checking-the-adapter-and-its-healer-by-hand"
HAND_CHECK_ON_SERVER = "the hand check in docs/manual/server.md, section 'Checking the adapter and its healer by hand',"
HAND_RULE = ("before anyone leaves, the healer must read loaded and inactive, a job query must show no job, "
             "and then the adapter must read loaded and inactive; on any other reading change nothing and ask a person.")
HEALER_LINE = (" The adapter may still be running or may be started again by its Gateway healer"
               " (ti-gateway-heal@ti-adapter-boost.service.service). Stop here, keep every file and ask a person."
               f" Follow {HAND_CHECK_ON_SERVER} and remember that {HAND_RULE}")


def trap_line(status, stop=0, reset=0, state="ActiveState=inactive", read=0):
    """The one line step 10's failure trap writes to stderr (first-paper-order.md step 10)."""
    return (f"STOP: the paper start failed (exit {status}). stop exit {stop}, reset-failed exit {reset}, "
            f"{state} (exit {read}).{HEALER_LINE}")


class PaperStartTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        root = Path(folder.name)
        self.dry, self.paper = root / "dry.log", root / "paper.log"
        self.approval, self.stream = root / "approval.json", root / "boost-2026-10-26.jsonl"
        dry = LoggedEngine(self.dry, configuration={"mode": "dry-run"})
        self.committed = self.dry.read_bytes()
        self.digest = final_hash(self.dry)
        self.mark = ('{"stopped":{"sequence":1,"record_hash":"%s"}}' % self.digest).encode()
        deliver(dry, "account.snapshot", {})
        self.pending = self.dry.read_bytes()[len(self.committed):].splitlines(keepends=True)[0]
        self.dry.write_bytes(self.committed + self.mark)

    def warmup(self, omit=None, alter=None, result=None):
        approved = run_approval("DUX1234567", self.dry.name, self.digest, ({}, 100000))
        self.approval.write_text(json.dumps(approved))
        result = {"type": "risk.reconciliation.result",
                  "payload": result or {"classification": "matched", "action": "continue"}}
        paper = LoggedEngine(self.paper, configuration={"mode": "paper"}, started_at="2026-10-28T20:00:00Z",
                             approval=approved, decisions={"account.reconciliation": [result]})
        deliver(paper, "account.snapshot", {})
        deliver(paper, "account.broker.snapshot", {"as_of_close": True, "as_of": "2026-10-26T20:00:00Z"})
        deliver(paper, "account.reconciliation", dict(approved["starting_book"], account_id=approved["account_id"],
                                                      unreadable=False))
        with self.stream.open("w") as stream:
            for day in nyse_calendar.sessions(date(2025, 1, 2), date(2026, 10, 26)):
                if day == omit:
                    continue
                end = nyse_calendar.session_close(day).astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
                bar = {"instrument_id": "SPY", "period_end": end, "raw": {"close": 580.0}}
                for kind, prefix, payload in (("market.bar.completed", "bar:SPY", bar),
                                              ("market.session.closed", "session-closed",
                                               {"period_end": end, "instrument_ids": ["SPY"]})):
                    if alter is not None:
                        kind, payload, end = alter(day, prefix, kind, payload, end)
                    event = deliver(paper, kind, payload, f"marketdata:{prefix}:{day}", end)
                    print(json.dumps(event), file=stream)

    def check(self):
        start.check(self.dry, self.approval, self.paper, self.stream)

    def test_only_exact_unterminated_mark_immediately_after_commit(self):
        self.warmup()
        self.check()
        reordered = ('{"stopped":{"record_hash":"%s","sequence":1}}' % self.digest).encode()
        for name, tail in (("prefix", b" " + self.mark), ("suffix", self.mark + b" "),
                           ("reordered", reordered), ("uncommitted", self.pending + self.mark)):
            with self.subTest(name=name):
                self.dry.write_bytes(self.committed + tail)
                with self.assertRaisesRegex(SystemExit, "did not stop cleanly"):
                    self.check()

    def test_interior_session_absent_from_stream_and_committed_inputs(self):
        self.warmup(omit=date(2026, 10, 23))
        with self.assertRaisesRegex(SystemExit, "warm-up"):
            self.check()

    def test_warmup_ids_with_the_wrong_event_are_refused(self):
        friday = date(2026, 10, 23)
        thursday = "2026-10-22T20:00:00Z"

        def on_friday(change):
            return lambda day, prefix, kind, payload, end: change(prefix, kind, dict(payload), end) \
                if day == friday else (kind, payload, end)

        cases = {
            "another instrument": lambda prefix, kind, payload, end: (
                kind, dict(payload, instrument_id="QQQ") if prefix == "bar:SPY" else payload, end),
            "another type": lambda prefix, kind, payload, end: (
                "market.session.closed" if prefix == "bar:SPY" else kind, payload, end),
            "another session": lambda prefix, kind, payload, end: (
                kind, dict(payload, period_end=thursday), thursday),
            "a close naming no SPY bar": lambda prefix, kind, payload, end: (
                kind, dict(payload, instrument_ids=[]) if prefix == "session-closed" else payload, end),
        }
        for name, change in cases.items():
            with self.subTest(name=name):
                self.paper.unlink(missing_ok=True)
                self.warmup(alter=on_friday(change))
                with self.assertRaisesRegex(SystemExit, "warm-up"):
                    self.check()

    def test_stream_payload_that_does_not_match_its_hash_is_refused(self):
        self.warmup()
        lines = self.stream.read_text().splitlines()
        event = json.loads(lines[-2])
        event["payload"]["raw"]["close"] = 581.0
        lines[-2] = json.dumps(event)
        self.stream.write_text("\n".join(lines) + "\n")
        with self.assertRaisesRegex(SystemExit, "warm-up"):
            self.check()

    def test_a_degraded_state_after_matched_reconciliations_is_refused(self):
        self.warmup()
        paper = LoggedEngine(self.paper)
        paper.decisions["again"] = [{"type": "risk.reconciliation.result",
                                     "payload": {"classification": "matched", "action": "continue"}}]
        deliver(paper, "account.reconciliation", {}, "again", source="ibkr")
        paper.decisions["state"] = [{"type": "strategy.engine.state", "payload": {"state": "degraded"}}]
        deliver(paper, "account.flex-status", {}, "state", source="ibkr")
        with self.assertRaisesRegex(SystemExit, "degraded or halted during warm-up"):
            self.check()


class RehearsalGatewayTest(unittest.TestCase):
    """The fake Gateway used for the paper switch (paper-trading.md, The rehearsal)."""

    RUN = ["python3", "-m", "adapter.ibkr", "run"]
    MARKER = "rehearsal gateway: placement logging on\n"

    def setUp(self):
        paths = [str(IBKR), str(IBKR / "tests"), str(IBKR.parent), *sys.path]
        self.enterContext(patch.object(sys, "path", paths))
        self.stderr = self.enterContext(patch.object(sys, "stderr", io.StringIO()))
        self.stderr.flush = Mock()
        spec = importlib.util.spec_from_file_location("gateway_adapter", HERE / "gateway-adapter.py")
        self.wrapper = importlib.util.module_from_spec(spec)
        with patch.object(sys, "argv", ["python3"]):
            spec.loader.exec_module(self.wrapper)
        self.main = self.enterContext(patch.object(self.wrapper, "adapter_main", return_value=0))
        self.pin = self.enterContext(patch.object(self.wrapper.ibapi_pin, "read_pin",
                                                 return_value=("1.2.3", None, "4.5.6")))

    def patch_placement(self, refusal=None):
        expected = "rehearsal gateway: placement attempt order_id=7\n"
        self.stderr.flush.side_effect = lambda: self.assertEqual(self.stderr.getvalue(), expected)

        def place_order(order_id, contract_, order_):
            self.assertEqual(self.stderr.getvalue(), expected)
            self.stderr.flush.assert_called_once_with()
            if refusal is not None:
                raise refusal

        return self.enterContext(patch.object(self.wrapper.FakeTWS, "place_order", side_effect=place_order))

    def test_attempt_is_flushed_before_a_successful_placement(self):
        parent = self.patch_placement()
        self.assertIsNone(self.wrapper.AnyNameGateway().place_order(7, None, {}))
        parent.assert_called_once_with(7, None, {})

    def test_attempt_is_flushed_before_a_refused_placement(self):
        from real_client import OrderShapeRefused
        parent = self.patch_placement(OrderShapeRefused("synthetic refusal"))
        with self.assertRaises(OrderShapeRefused):
            self.wrapper.AnyNameGateway().place_order(7, None, {})
        parent.assert_called_once_with(7, None, {})

    def test_a_placement_attempt_is_logged_before_the_order_is_mapped(self):
        from real_client import OrderShapeRefused
        gateway = self.wrapper.AnyNameGateway()
        with self.assertRaises(OrderShapeRefused):
            gateway.place_order(7, None, {})
        self.assertEqual(self.stderr.getvalue(), "rehearsal gateway: placement attempt order_id=7\n")
        self.stderr.flush.assert_called_once_with()
        self.assertNotIn("place_order", [call[0] for call in gateway.calls])

    def test_the_marker_is_printed_before_the_adapter_runs(self):
        def adapter(argv, **kwargs):
            self.assertEqual(argv, ["run"])
            self.assertEqual(self.stderr.getvalue(), self.MARKER)
            self.stderr.flush.assert_called_once_with()
            return 3

        self.main.side_effect = adapter
        self.assertEqual(self.wrapper.run(self.RUN), 3)
        self.main.assert_called_once()
        self.pin.assert_called_once_with("/opt/trend-investing/adapter/versions.env")

    def test_the_probe_prints_no_marker(self):
        self.main.return_value = 2
        self.assertEqual(self.wrapper.run([*self.RUN[:3], "probe", "--mode", "dry-run"]), 2)
        self.main.assert_called_once_with(["probe", "--mode", "dry-run"])
        self.pin.assert_not_called()
        self.assertEqual(self.stderr.getvalue(), "")

    def check_account(self, contents, expected):
        with tempfile.TemporaryDirectory() as folder:
            secrets = Path(folder) / "accounts"
            secrets.write_text(contents)
            argv = [*self.RUN, "--secrets", str(secrets), "--account-key", "IRA"]
            self.assertEqual(self.wrapper.run(argv), 0)
        self.assertEqual(self.main.call_args.args, (argv[3:],))
        gateway = self.main.call_args.kwargs["api_factory"](None)
        self.assertEqual(gateway.managed_accounts, (expected,))
        self.assertEqual({row[0] for row in gateway.summary}, {expected})
        self.assertEqual(self.wrapper.ACCOUNT, "DUX1234567")

    def test_the_account_comes_from_the_credential_file(self):
        self.check_account("BOOST=DUX1234567\nIRA=DUX1234568\n", "DUX1234568")

    def test_the_default_account_without_a_credential_line(self):
        self.check_account("OTHER=DUX1234568\n", "DUX1234567")

    def test_another_command_is_refused(self):
        self.assertEqual(self.wrapper.run([*self.RUN[:3], "other"]),
                         "gateway-adapter: not the adapter's command: -m adapter.ibkr other")
        self.main.assert_not_called()
        self.pin.assert_not_called()
        self.assertEqual(self.stderr.getvalue(), "")


class PastedBlocks(unittest.TestCase):
    """Paste B4's blocks in one shell against stand-ins for sudo, systemd and the journal."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.doc = (HERE.parents[1] / "docs/runbooks/first-paper-order.md").read_text()

    def block(self, name):
        section = self.doc.split(f"<!-- rehearsed: paper-{name} -->")[1]
        code = textwrap.dedent(section.split("```sh\n")[1].split("```")[0])
        for server, here in (("/var/lib/trend-investing/engines/boost", self.root),
                             ("/var/lib/trend-investing/flex/boost", self.root),
                             ("/etc/trend-investing/engines", self.root),
                             ("/opt/trend-investing/adapter", HERE.parents[1])):
            code = code.replace(server, str(here))
        return code.replace("today=$(TZ=America/New_York date +%F)", "today=2026-10-27")

    def script(self, *blocks):
        # systemctl records each call and keeps the adapter's ActiveState in adapter.state. A file
        # flag.<name> changes one answer: start-exits (start returns 5), start-fails (the unit is
        # failed at once), invocation-empty, stop-fails, stop-blocks (stop waits for a release
        # file), reset-fails, stays-active, stays-failed, and show-* for the ActiveState read.
        # B4 step 10 must never echo an unknown state such as SECRET-STATE.
        # journalctl prints journal.txt as the adapter's journal.
        # The call logs and the state use an external printf and a read without a fork: after a failed
        # write to a broken stderr, Bash 3.2 keeps the unwritten text and flushes it with its next write,
        # in a forked subshell too.
        # sleep does nothing unless sleep.seconds holds a wait: then one foreground child records
        # the block subshell's PID (its parent) and its own PID, and sleeps. flag.sleep-unset makes
        # sleep expand an unset variable inside the armed block.
        stubs = f"""
        root={self.root}
        stub_flag() {{ test -e "$root/flag.$1"; }}
        stub_set() {{ env printf '%s\\n' "$1" >"$root/adapter.state"; }}
        systemctl() {{
          local now id={ID}
          if test -e "$root/invocation.id"; then read -r id <"$root/invocation.id"; fi
          env printf '%s\\n' "$*" >>"$root/systemctl.calls"
          now=inactive
          if test -e "$root/adapter.state"; then read -r now <"$root/adapter.state"; fi
          case "$*" in
            "start ti-adapter-boost")
              if stub_flag start-exits; then return 5; fi
              if stub_flag start-fails; then stub_set failed
              else stub_set active; fi ;;
            "stop ti-adapter-boost")
              if stub_flag stop-blocks; then
                : >"$root/stop.waiting"
                while ! test -e "$root/release"; do command sleep 0.05; done
              fi
              if stub_flag stop-fails; then return 1; fi
              if stub_flag stays-failed; then stub_set failed
              elif ! stub_flag stays-active; then
                case "$now" in active|reloading|activating) stub_set inactive ;; esac
              fi ;;
            "reset-failed ti-adapter-boost")
              if stub_flag reset-fails; then return 1; fi
              if test "$now" = failed && ! stub_flag stays-failed; then stub_set inactive; fi ;;
            "show -p InvocationID --value ti-adapter-boost")
              if stub_flag invocation-empty; then return 0; fi
              if stub_flag invocation-nul; then printf '%s\\0\\n' '{ID}'; return 0; fi
              if stub_flag invocation-question-mark; then echo '{ID[:-1]}?'; return 0; fi
              if stub_flag invocation-two-lines; then echo '{ID}'; echo '{ID}'; return 0; fi
              if stub_flag invocation-extra-blank; then printf '%s\\n\\n' '{ID}'; return 0; fi
              if stub_flag invocation-no-newline; then printf '%s' '{ID}'; return 0; fi
              if stub_flag invocation-upper; then echo '{ID.upper()}'; return 0; fi
              if stub_flag invocation-non-ascii; then echo '{ID[:-1]}é'; return 0; fi
              echo "$id"
              if stub_flag invocation-exit-5; then return 5; fi ;;
            "{BOTH}")
              if stub_flag both-reversed-order; then
                printf 'InvocationID=%s\\nActiveState=%s\\n' "$id" "$now"
                return
              fi
              if stub_flag both-upper; then id={ID.upper()}; fi
              if stub_flag both-nul; then printf 'ActiveState=ac\\0tive\\n'
              else echo "ActiveState=$now"; fi
              if stub_flag both-no-newline; then printf 'InvocationID=%s' "$id"; return; fi
              echo "InvocationID=$id"
              if stub_flag both-extra-blank; then echo; fi
              if stub_flag both-duplicate; then echo "InvocationID=$id"; fi
              if stub_flag both-exit-4; then return 4; fi ;;
            "show -p ActiveState --value ti-adapter-boost")
              if stub_flag show-fails; then echo SECRET-STATE; return 1; fi
              if stub_flag show-empty; then return 0; fi
              if stub_flag show-unknown; then echo SECRET-STATE; return 0; fi
              if stub_flag show-upper; then echo INACTIVE; return 0; fi
              if stub_flag show-two-lines; then printf 'inactive\\nSECRET-STATE\\n'; return 0; fi
              if stub_flag show-active-exit-1; then echo active; return 1; fi
              if stub_flag show-exit-23; then echo inactive; return 23; fi
              if stub_flag show-nul; then printf 'inac\\0tive\\n'; return 0; fi
              if stub_flag show-trailing-nul; then printf 'inactive\\0\\n'; return 0; fi
              if stub_flag show-extra-blank; then printf 'inactive\\n\\n'; return 0; fi
              if stub_flag show-no-newline; then printf 'inactive'; return 0; fi
              if stub_flag show-sentinel; then env printf 'inactive\\nx'; return 0; fi
              if stub_flag show-nul-exit-1; then printf 'inac\\0tive\\n'; return 1; fi
              if stub_flag show-maintenance; then echo maintenance; return 0; fi
              if stub_flag show-refreshing; then echo refreshing; return 0; fi
              echo "$now" ;;
            "is-active --quiet ti-adapter-boost")
              test "$now" = active || return 3 ;;
            "is-active"*ti-adapter-boost)
              echo "$now"; test "$now" = active || return 3 ;;
          esac
        }}
        stub_restart() {{ echo fedcba9876543210fedcba9876543210 >"$root/invocation.id"; }}
        journalctl() {{
          if stub_flag restart-during-journal; then stub_restart; fi
          env printf '%s\\n' "$*" >>"$root/journalctl.calls"
          if stub_flag journal-second && ! test -e "$root/journal.count"; then
            echo 1 >"$root/journal.count"
            sed '$d' "$root/journal.txt"
            return
          fi
          cat "$root/journal.txt" 2>/dev/null || true
          if stub_flag journal-exit-3; then return 3; fi
          if stub_flag fail-during-journal; then stub_set failed; fi
        }}
        sleep() {{
          if stub_flag sleep-unset; then : "$ti_unset_probe"; fi
          if test -e "$root/sleep.seconds"; then
            sh -c 'echo "$PPID" >"$1/block.pid.tmp"; echo "$$" >"$1/child.pid.tmp"
              mv "$1/child.pid.tmp" "$1/child.pid"; mv "$1/block.pid.tmp" "$1/block.pid"; exec sleep "$2"' \\
              sh "$root" "$(cat "$root/sleep.seconds")"
          fi
        }}
        sudo() {{
          case "$1" in
            systemctl) "$@" ;;
            -u)
              if test "$3" != python3; then
                printf 'called %s\\n' "$*"
              elif test "$6" = "$root/paper.log" && (stub_flag append-after-reader || stub_flag replace-after-reader); then
                python3 -I "$root/preload.py" "$6"
              else
                shift 2; "$@" || return $?
                if test "$4" = "$root/paper.log"; then
                  if stub_flag restart-after-reader; then stub_restart; fi
                  if stub_flag fail-after-reader; then stub_set failed; fi
                  if stub_flag reload-after-reader; then stub_set reloading; fi
                fi
              fi ;;
            ls|find|sed|test|journalctl) "$@" ;;
            *) return 1 ;;
          esac
        }}
        engine_account() {{ echo DUX1234567; }}
        """
        return "\n".join((stubs, *blocks))

    def paste(self, *blocks, prefix=""):
        return subprocess.run(["bash", "-c", prefix + self.script(*blocks)], text=True,
                              capture_output=True, timeout=60)

    def dry_run(self, mark=True, mode="dry-run"):
        """A dry run's log named by run.env, as a clean stop leaves it (ADR 0027, "The marker") or not."""
        log = self.root / "dry.log"
        engine = LoggedEngine(log, configuration={"mode": mode})
        deliver(engine, "account.snapshot", {})
        if mark:
            sequence = engine.next_sequence - 1
            log.write_bytes(log.read_bytes() + ('{"stopped":{"sequence":%d,"record_hash":"%s"}}'
                                                % (sequence, final_hash(log))).encode())
        (self.root / "run.env").write_text("TI_RUN=dry\n")
        return log

    def stop(self):
        return self.paste(self.block("stop"), 'status=$?; printf \'latest=%s\\n\' "$latest"; exit "$status"')


class OwnerBlocksTest(PastedBlocks):
    """Step 4's stop and step 5's approval. Record the approval arguments without writing an approval."""

    def test_run_evidence_without_a_log_stops_for_a_person(self):
        for name in ("run.env", "dry.journal", "first-run-approval.json", "approval-dry.json"):
            with self.subTest(name=name):
                for old in self.root.iterdir():
                    old.unlink()
                (self.root / name).write_text("evidence")
                result = self.paste(self.block("stop"))
                self.assertNotEqual(result.returncode, 0, result.stderr)
                self.assertIn("STOP: the folder has run evidence but no log", result.stderr)
                self.assertNotIn("No earlier log", result.stderr)

    def test_stop_requires_the_clean_stop_mark_after_the_last_commit(self):
        log = self.dry_run()
        marked = log.read_bytes()
        result = self.stop()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("latest=dry", result.stdout)
        self.assertIn("dry.log stopped cleanly", result.stderr)
        unmarked = marked[:marked.rindex(b"\n") + 1]
        for name, tail in (("no mark", b""), ("newline after the mark", marked[len(unmarked):] + b"\n"),
                           ("torn mark", marked[len(unmarked):-2])):
            with self.subTest(name=name):
                log.write_bytes(unmarked + tail)
                result = self.stop()
                self.assertEqual(result.returncode, 1)
                self.assertRegex(result.stderr, r"STOP: (dry\.log does not end in a clean stop|.*cannot be read)")
                self.assertIn("latest=\n", result.stdout)

    def test_stop_refuses_a_complete_record_before_the_clean_stop_mark(self):
        log = self.dry_run()
        committed, mark = log.read_bytes().rsplit(b"\n", 1)
        log.write_bytes(committed + b"\n")
        deliver(LoggedEngine(log), "account.reconciliation", {})
        # ADR 0027, "The marker": keep the next input but omit its commit.
        pending, commit, end = log.read_bytes().rsplit(b"\n", 2)
        self.assertIn("commit", json.loads(commit))
        self.assertEqual(end, b"")
        log.write_bytes(pending + b"\n" + mark)
        result = self.stop()
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertEqual(result.stdout, "latest=\n")
        self.assertIn("STOP: dry.log does not end in a clean stop's mark after its last commit.", result.stderr)
        self.assertNotIn("stopped cleanly", result.stderr)

    def test_stop_refuses_a_predecessor_that_is_not_a_dry_run(self):
        self.dry_run(mode="paper")
        result = self.stop()
        self.assertEqual(result.returncode, 1)
        self.assertIn("STOP: dry.log is not a dry run's log", result.stderr)
        self.assertNotIn("stopped cleanly", result.stderr)
        self.assertIn("latest=\n", result.stdout)

    def test_missing_run_file_only_allows_the_never_run_case(self):
        stop = self.block("stop")
        (self.root / "operator").mkdir()
        first = self.paste(stop)
        self.assertEqual(first.returncode, 0, first.stderr)
        self.assertIn("No earlier log", first.stderr)
        (self.root / "dry.log").write_text("earlier log")
        self.assertNotEqual(self.paste(stop).returncode, 0)

    def test_pasting_without_both_checked_values_cannot_call_operator(self):
        for values in ("", "cash=100", "positions=none", "cash=100; positions=''"):
            with self.subTest(values=values):
                result = self.paste("latest=dry; cash=100; positions=none", self.block("vars"),
                                    values, self.block("approve"))
                self.assertNotEqual(result.returncode, 0)
                self.assertNotIn("operator approve", result.stdout)

    def test_refused_first_run_leaves_the_verified_predecessor_for_a_fresh_approval(self):
        self.dry_run()
        result = self.paste(self.block("stop"), f'echo TI_RUN=refused >"{self.root}/run.env"',
                            self.block("vars"), "next=retry; cash=123.45; positions=SPY=7", self.block("approve"))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"-log {self.root}/dry.log", result.stdout)
        self.assertIn("-positions SPY=7 -cash 123.45 -currency USD", result.stdout)
        self.assertIn(f"-out {self.root}/approval-retry.json", result.stdout)


def compact(value):
    return json.dumps(value, separators=(",", ":")).encode()


def log_bytes(block, *, configuration=None, payload=b"{}", ident="reading",
              result=b'{"classification":"matched","action":"continue"}'):
    """Hash the exact payload bytes, even spellings a JSON round trip loses (ADR 0027, sections 1–3)."""
    header = dict(log_version=1, chain_algorithm=engine_log.LOG_CHAIN_ALGORITHM,
                  configuration_hash=CONFIGURATION_HASH, strategy_version=STRATEGY_VERSION)
    chain = engine_log.chain_seed(header)
    lines = [compact(header)]
    if configuration is None:
        configuration = compact({"mode": "dry-run" if block == "stop" else "paper"})
    records = [("input", CONFIGURATION_TYPE, "configuration", configuration),
               ("input", "account.reconciliation", ident, payload),
               ("decision", "risk.reconciliation.result", "result", result)]
    for sequence, (kind, event, name, raw) in enumerate(records, 1):
        envelope = dict(id=name, type=event, envelope_version=1, schema_version=1, sequence=sequence,
                        source="ibkr" if sequence == 2 else "engine", strategy_version=STRATEGY_VERSION,
                        configuration_hash=CONFIGURATION_HASH, event_time="2026-10-26T20:00:00Z",
                        recorded_at="2026-10-26T20:00:00Z", payload_hash=hashlib.sha256(raw).hexdigest())
        chain = engine_log.chain_next(chain, kind, envelope, raw)
        last = dict(sequence=sequence, record_hash="sha256:" + chain.hex())
        record = dict(sequence=sequence, kind=kind, envelope=envelope, record_hash=last["record_hash"])
        line = compact({"record": record})
        lines.append(line.replace(b'},"record_hash":', b',"payload":' + raw + b'},"record_hash":'))
        if sequence in (1, 3):
            lines.append(compact({"commit": last}))
    lines.append(compact({"stopped": last}) if block == "stop" else b"")
    return b"\n".join(lines)


class AdapterBlockTest(PastedBlocks):
    """Step 10's block: the Flex check, the adapter's readiness and the committed reconciliation."""

    READY = ("ibkr adapter starting mode=paper client_id=11 sending=on\n"
             "ibkr stream queued run=paper files=boost-2026-10-26.jsonl inputs=3\n"
             "type=account.reconciliation answered with 1 decisions risk.reconciliation.result\n"
             "input=marketdata:session-closed:2026-10-26 type=market.session.closed answered with 0 decisions\n")

    def setUp(self):
        super().setUp()
        (self.root / "boost.config").write_text(json.dumps({"account_id": "DUX1234567"}))
        self.proof()

    def proof(self, from_date="20261021", to_date="20261027", fetched="2026-10-27T09:30:00Z"):
        covered = {"20261026": "2026-10-26T04:00:00Z", "20261027": "2026-10-27T04:00:00Z"}[to_date]
        (self.root / "executions.json").write_text(json.dumps({
            "account_id": "DUX1234567", "checked_at": fetched, "covered_until": covered, "executions": [],
            "fetched_at": fetched, "from_date": from_date, "query": "trades", "section": "TradeConfirms",
            "state": "read", "to_date": to_date}))

    def paper(self, *later, degraded=False):
        """The paper run's log: its first reading matched, then each later (classification, action)
        reading, then a Degraded state if degraded."""
        matched = {"type": "risk.reconciliation.result",
                   "payload": {"classification": "matched", "action": "continue"}}
        engine = LoggedEngine(self.root / "paper.log", configuration={"mode": "paper"},
                              decisions={"account.reconciliation": [matched]})
        deliver(engine, "account.reconciliation", {})
        for n, (classification, action) in enumerate(later):
            engine.decisions[f"again-{n}"] = [{"type": "risk.reconciliation.result",
                                              "payload": {"classification": classification, "action": action}}]
            deliver(engine, "account.reconciliation", {}, f"again-{n}", source="ibkr")
        if degraded:
            engine.decisions["state"] = [{"type": "strategy.engine.state", "payload": {"state": "degraded"}}]
            deliver(engine, "account.flex-status", {}, "state", source="ibkr")

    def start(self, prefix=""):
        return self.paste("settled=2026-10-26; next=paper", self.block("adapter"), prefix=prefix)

    def calls(self):
        path = self.root / "systemctl.calls"
        return path.read_text() if path.exists() else ""

    def test_ready_adapter_keeps_running(self):
        self.paper()
        for flags in ((), ("both-reversed-order",)):
            with self.subTest(flags=flags):
                self.fresh(*flags, journal=self.READY)
                result = self.start()
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.splitlines()[-1], SUCCESS)
                self.assertEqual(self.state(), "active")
                self.assertEqual(self.calls().splitlines(), [START, INVOCATION, POLL, FINAL, BOTH])
                self.assertEqual((self.root / "journalctl.calls").read_text().splitlines(),
                                 [f"_SYSTEMD_INVOCATION_ID={ID} --no-pager -o cat"])
                self.assertNotIn("STOP", result.stderr)

    def test_the_final_check_needs_the_same_active_start(self):
        self.paper()
        for flag in ("restart-during-journal", "restart-after-reader", "fail-after-reader", "reload-after-reader",
                     "both-nul", "both-extra-blank", "both-no-newline", "both-duplicate", "both-upper",
                     "both-exit-4", "tr-fails"):
            with self.subTest(flag=flag):
                self.fresh(flag, journal=self.READY)
                prefix = "shopt -s nocasematch\n" if flag == "both-upper" else ""
                if flag == "tr-fails":
                    prefix = self.fake_tr(7, f"ActiveState=active\nInvocationID={ID}\n")
                status = {"both-exit-4": 4, "tr-fails": 7}.get(flag, 1)
                result = self.start(prefix)
                self.assert_trapped(result, status, [START, INVOCATION, POLL, FINAL, BOTH, *CLEANUP])
                self.assertEqual(result.stderr.splitlines(), [FINAL_STOP, trap_line(status)])

    def test_disabled_exit_cannot_accept_a_failed_final_read(self):
        self.paper()
        self.fresh("both-exit-4", journal=self.READY)
        result = self.start("enable -n exit\n")
        self.assert_disabled_exit_trapped(result, [START, INVOCATION, POLL, FINAL, BOTH, *CLEANUP], FINAL_STOP)

    def test_proof_that_does_not_cover_the_session_through_midnight_leaves_the_adapter_stopped(self):
        for name, proof in (("ends before today's midnight", dict(to_date="20261026", fetched="2026-10-26T09:30:00Z")),
                            ("starts after the settled session", dict(from_date="20261027"))):
            with self.subTest(name=name):
                (self.root / "systemctl.calls").unlink(missing_ok=True)
                self.proof(**proof)
                result = self.start()
                self.assertNotEqual(result.returncode, 0, result.stderr)
                self.assertIn("STOP: check ti-flex@boost and the Flex Trade Confirmation query for", result.stderr)
                self.assertEqual(self.calls(), "")

    def state(self):
        path = self.root / "adapter.state"
        return path.read_text().strip() if path.exists() else "inactive"

    def fresh(self, *flags, journal=None):
        """Forget the last subtest's stub state, then set these flags and this journal."""
        for name in ("systemctl.calls", "journalctl.calls", "adapter.state", "journal.txt", "sleep.seconds",
                     "block.pid", "child.pid", "stop.waiting", "release", "grep.calls", "journal.count", "invocation.id"):
            (self.root / name).unlink(missing_ok=True)
        if (self.root / "fake-bin").exists():
            shutil.rmtree(self.root / "fake-bin")
        for old in self.root.glob("flag.*"):
            old.unlink()
        for flag in flags:
            (self.root / f"flag.{flag}").touch()
        if journal is not None:
            (self.root / "journal.txt").write_text(journal)

    def assert_trapped(self, result, status, calls, state="inactive", line=None):
        self.assertEqual(result.returncode, status, result.stderr)
        self.assertEqual(self.calls().splitlines(), calls)
        self.assertEqual(self.state(), state)
        self.assertEqual(result.stderr.splitlines()[-1], line or trap_line(status))
        self.assertEqual(result.stderr.count("STOP: the paper start failed"), 1)
        self.assertNotIn("classification=matched action=continue", result.stdout)

    def line_helper(self, block):
        code = self.block(block).rsplit("<<'PY'", 1)[1].split("\n", 1)[1].split("\nPY\n", 1)[0]
        for node in ast.parse(code).body:
            if isinstance(node, ast.FunctionDef) and node.name == "line_fault":
                return ast.get_source_segment(code, node)
        self.fail(f"{block} has no line_fault")

    def line_fault(self, block="stop"):
        namespace = {"json": json, "math": math}
        exec(self.line_helper(block), namespace)
        return namespace["line_fault"]

    def test_the_line_helper_is_the_same_in_steps_4_and_10(self):
        self.assertEqual(self.line_helper("stop"), self.line_helper("adapter"))

    def test_the_line_helper_counts_depth_itself(self):
        fault = self.line_fault()
        # internal/journal/repeated_key.go counts the line's containers, excluding string contents.
        for atom in (br'"[{\\"', br'"\"[{"', b'0'):
            limit = b'[' * 9999 + atom + b',{}' + b']' * 9999
            with patch.object(json, "loads", return_value=object()) as loads:
                self.assertIsNone(fault(limit))
                loads.assert_called_once()
            with patch.object(json, "loads", side_effect=AssertionError("decoder called past the limit")):
                self.assertEqual(fault(b'[' + limit + b']'), "nests deeper than 10000 levels.")
        with patch.object(json, "loads", side_effect=RecursionError):
            self.assertEqual(fault(b"[]"), "is not strict JSON.")
        self.assertEqual(fault(b'"\xff"'), "is not strict JSON.")

    def check_log(self, block, raw, *faults, flags=()):
        """Paste the block and check its complete log diagnostic and the effect of refusal."""
        self.fresh(*flags, journal=self.READY)
        dry = block == "stop"
        path = self.root / ("dry.log" if dry else "paper.log")
        path.write_bytes(raw)
        if dry:
            (self.root / "run.env").write_text("TI_RUN=dry\n")
            result = self.stop()
            self.assertEqual(result.stdout, "latest=\n" if faults else "latest=dry\n", result.stderr)
        else:
            result = self.start()
        self.assertNotIn("Traceback", result.stderr)
        if not faults:
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("stopped cleanly" if dry else "classification=matched action=continue",
                          result.stderr if dry else result.stdout)
            return
        suffix = " Keep every file and bring it to a person." if dry else ""
        messages = [f"STOP: {path.name} {fault}{suffix}" for fault in faults]
        self.assertIn(next((s for s in result.stderr.splitlines() if s.startswith("STOP:")), None),
                      messages, result.stderr)
        if dry:
            self.assertEqual(result.returncode, 1)
            self.assertNotIn("stopped cleanly", result.stderr)
        else:
            self.assert_trapped(result, 1, [START, INVOCATION, POLL, FINAL, *CLEANUP])
        return result

    def test_a_line_that_is_not_strict_json_is_refused(self):
        for block in ("stop", "adapter"):
            for constant in (b"NaN", b"Infinity", b"-Infinity", b"9" * 309):
                with self.subTest(block=block, constant=constant):
                    raw = log_bytes(block, payload=b'{"n":' + constant + b'}')
                    self.check_log(block, raw, "line 4 is not strict JSON.")
            for exponent in (b"1e999", b"-1e999"):
                with self.subTest(block=block, exponent=exponent):
                    raw = log_bytes(block, payload=b'{"n":' + exponent + b'}')
                    self.check_log(block, raw, "cannot be read at line 4.")
                    self.assertEqual(self.line_fault(block)(raw.split(b"\n")[3]), "is not strict JSON.")
            for payload in (br'{"s":"a\ud800b"}', br'{"s":[["\udfff"]]}'):
                with self.subTest(block=block, payload=payload):
                    self.check_log(block, log_bytes(block, payload=payload), "line 4 is not strict JSON.")
            with self.subTest(block=block, case="paired surrogates"):
                self.check_log(block, log_bytes(block, payload=br'{"s":"\ud800\udfff"}'))
            with self.subTest(block=block, case="invalid UTF-8"):
                raw = log_bytes(block).replace(b'"reading"', b'"\xff"')
                self.assertIn(b"\xff", raw)
                self.check_log(block, raw, "cannot be read at line 4.")
            with self.subTest(block=block, case="10001 levels including line, record and envelope"):
                raw = log_bytes(block, payload=b"[" * 9998 + b"]" * 9998)
                self.check_log(block, raw, "line 4 nests deeper than 10000 levels.", "cannot be read.")

    def test_the_durable_log_line_limit_excludes_the_newline(self):
        # internal/journal/journal.go, maxLineBytes, and durable_log.go, readLogLine.
        limit = 8 << 20
        for block in ("stop", "adapter"):
            header, rest = log_bytes(block).split(b"\n", 1)
            for size in (limit, limit + 1):
                with self.subTest(block=block, size=size):
                    raw = header.ljust(size) + b"\n" + rest
                    faults = () if size == limit else (f"line 1 exceeds {limit} bytes.",)
                    self.check_log(block, raw, *faults)

    def test_the_durable_log_line_limit_counts_bytes_in_a_utf8_record(self):
        # internal/journal/durable_log.go, readLogLine counts bytes before the LF.
        limit = 8 << 20
        for block in ("stop", "adapter"):
            with self.subTest(block=block):
                payload = '{"s":"é"}'.encode("utf-8")
                line = log_bytes(block, payload=payload).split(b"\n")[3]
                padding = b"x" * (limit + 1 - len(line))
                raw = log_bytes(block, payload=payload.replace(b'"}', padding + b'"}'))
                record = raw.split(b"\n")[3]
                self.assertEqual(len(record), limit + 1)
                self.assertEqual(len(record.decode("utf-8")), limit)
                self.check_log(block, raw, f"line 4 exceeds {limit} bytes.")

    def test_a_payload_of_the_wrong_shape_is_refused(self):
        for block in ("stop", "adapter"):
            with self.subTest(block=block, configuration="array"):
                self.check_log(block, log_bytes(block, configuration=b"[]"), "line 2 is not in the expected shape.")
            for result in (b"{}", b"[]", b"null", b'{"classification":1,"action":"continue"}',
                           b'{"classification":"matched","action":false}'):
                with self.subTest(block=block, result=result):
                    self.check_log(block, log_bytes(block, result=result), "line 5 is not in the expected shape.")

    def test_refusals_quote_no_recorded_value(self):
        for block in ("stop", "adapter"):
            with self.subTest(block=block, case="inexact"):
                raw = log_bytes(block, ident="SECRET-ID-7", payload=b'{"n":123456789.123456789}')
                result = self.check_log(block, raw, "cannot be read at line 4.")
                for value in ("SECRET-ID-7", "123456789"):
                    self.assertNotIn(value, result.stdout + result.stderr)
            with self.subTest(block=block, case="surrogate in header"):
                raw = log_bytes(block).replace(STRATEGY_VERSION.encode(), br"\ud800", 1)
                self.assertIn(br"\ud800", raw.split(b"\n")[0])
                self.check_log(block, raw, "cannot be read.")

    END_FAULT = "changed while it was read or does not end at its last commit."

    def test_a_broken_chain_is_reported_before_a_partial_tail(self):
        path = self.root / "paper.log"
        damaged = log_bytes("adapter").replace(b'"reading"', b'"changed"')
        path.write_bytes(damaged + b'{"record":')
        self.assertEqual(engine_log.read(path).chain_break, 2)
        self.fresh(journal=self.READY)
        result = self.start()
        self.assert_trapped(result, 1, [START, INVOCATION, POLL, FINAL, *CLEANUP])
        self.assertIn("STOP: damaged log", result.stderr)
        self.assertNotIn(self.END_FAULT, result.stderr)

    def test_a_missing_reconciliation_is_reported_separately(self):
        LoggedEngine(self.root / "paper.log", configuration={"mode": "paper"})
        self.fresh(journal=self.READY)
        result = self.start()
        self.assert_trapped(result, 1, [START, INVOCATION, POLL, FINAL, *CLEANUP])
        self.assertIn("STOP: missing committed reconciliation", result.stderr)
        self.assertNotIn("damaged log", result.stderr)

    def test_the_paper_log_must_end_at_its_last_commit(self):
        self.paper(("unmatched", "degrade"))
        lines = (self.root / "paper.log").read_bytes().split(b"\n")
        clean = b"\n".join(lines[:6]) + b"\n"
        self.check_log("adapter", clean)
        for tail in (lines[6] + b"\n", lines[6][:20]):
            with self.subTest(torn=not tail.endswith(b"\n")):
                self.check_log("adapter", clean + tail, self.END_FAULT)

    def install_after_reader_change(self):
        # Keep the pasted code intact. The sudo stand-in changes the file just after the real read.
        (self.root / "preload.py").write_text(textwrap.dedent(f"""
            import sys
            from pathlib import Path
            sys.path.insert(0, {str(HERE.parents[1] / "adapter/marketdata")!r})
            import engine_log
            read = engine_log.read
            def change_after_read(path):
                log = read(path)
                change = Path(path).with_name("change")
                mode = "ab" if change.with_name("flag.append-after-reader").exists() else "wb"
                with open(path, mode) as out:
                    out.write(change.read_bytes())
                return log
            engine_log.read = change_after_read
            exec(sys.stdin.read())
        """))

    def test_a_broken_chain_is_reported_before_a_change_during_the_read(self):
        self.install_after_reader_change()
        path = self.root / "paper.log"
        clean = log_bytes("adapter")
        path.write_bytes(clean.replace(b'"reading"', b'"changed"'))
        self.assertEqual(engine_log.read(path).chain_break, 2)
        (self.root / "change").write_bytes(clean)
        self.fresh("replace-after-reader", journal=self.READY)
        result = self.start()
        self.assertEqual(path.read_bytes(), clean)
        self.assert_trapped(result, 1, [START, INVOCATION, POLL, FINAL, *CLEANUP])
        self.assertIn("STOP: damaged log", result.stderr)
        self.assertNotIn(self.END_FAULT, result.stderr)

    def test_a_change_during_the_read_is_refused(self):
        self.install_after_reader_change()
        path = self.root / "paper.log"
        self.paper()
        prefix = path.read_bytes()
        path.unlink()
        self.paper(("unmatched", "degrade"))
        appended = path.read_bytes()
        self.assertTrue(appended.startswith(prefix))
        clean = log_bytes("adapter")
        replaced = log_bytes("adapter", ident="second", result=b'{"classification":"unmatched","action":"degrade"}')
        self.assertEqual(len(replaced), len(clean))
        self.assertEqual(replaced.count(b"\n"), clean.count(b"\n"))
        self.assertNotEqual(replaced, clean)
        for raw in (clean, replaced):
            path.write_bytes(raw)
            self.assertIsNone(engine_log.read(path).chain_break)
        for flag, original, changed in (("append-after-reader", prefix, appended),
                                        ("replace-after-reader", clean, replaced)):
            with self.subTest(flag=flag):
                (self.root / "change").write_bytes(changed[len(original):] if flag.startswith("append") else changed)
                self.check_log("adapter", original, self.END_FAULT, flags=(flag,))
                self.assertEqual(path.read_bytes(), changed)
                log = engine_log.read(path)
                self.assertIsNone(log.chain_break)
                self.assertEqual(log.groups[-1][-1][2]["payload"]["classification"], "unmatched")

    def check_keys(self, block, raw, number, spelling, fault, *, readable=True):
        """Establish what engine_log.read sees before asking B4 to judge the original line."""
        line = raw.split(b"\n")[number - 1]
        self.assertIn(spelling, line)
        path = self.root / "fixture"
        path.write_bytes(raw)
        if readable:
            log = engine_log.read(path)
            self.assertIsNone(log.chain_break)
            self.assertEqual(len(log.groups), 2)
            expected = (f"line {number} {fault}",) if fault else ()
            self.check_log(block, raw, *expected)
        else:
            with self.assertRaises(engine_log.LogUnreadable) as refused:
                engine_log.read(path)
            self.assertEqual(refused.exception.line, number)
            with self.subTest(check="helper"):
                self.assertEqual(self.line_fault()(line), fault)
            self.check_log(block, raw, f"cannot be read at line {number}.")

    def test_a_key_twice_or_outside_ascii_is_refused(self):
        # durable-log.md, "A log that repeats a key": every object, including objects in arrays.
        twice = "states a key twice."
        outside = "states a key outside ASCII."
        for block in ("stop", "adapter"):
            clean = log_bytes(block)
            # Insert a member immediately before the original, preserving the surviving value.
            for level, number, key in (("header", 1, b"log_version"), ("record", 2, b"sequence"),
                                       ("commit", 3, b"sequence"), ("final commit", 6, b"sequence"),
                                       ("envelope", 2, b"id"), ("line", 2, b"record")):
                for extra, fault in ((key, twice), (key.upper(), twice), (br"\u00e9", outside)):
                    if level == "line" and extra == key:
                        continue  # Exercise two complete records below.
                    with self.subTest(block=block, level=level, extra=extra):
                        lines = clean.split(b"\n")
                        field = b'"' + key + b'":'
                        pair = b'"' + extra + b'":0,' + field
                        lines[number - 1] = lines[number - 1].replace(field, pair, 1)
                        self.check_keys(block, b"\n".join(lines), number, pair, fault, readable=extra == key)

            # The reader locates the surviving payload by its first matching hash marker.
            # Identical records make that slice span both copies. Different hashes isolate the last.
            for identical in (True, False):
                with self.subTest(block=block, identical=identical):
                    lines = clean.split(b"\n")
                    last = lines[1]
                    first = last if identical else log_bytes(block, configuration=b'{"other":1}').split(b"\n")[1]
                    marker = json.loads(last)["record"]["envelope"]["payload_hash"].encode()
                    lines[1] = first[:-1] + b"," + last[1:]
                    self.assertEqual(lines[1].count(marker), 2 if identical else 1)
                    self.assertEqual(lines[1].count(b'"record":'), 2)
                    self.check_keys(block, b"\n".join(lines), 2, b'},"record":{', twice, readable=not identical)

            for pair in (b'"a":1,"a":2', b'"a":1,"A":2', br'"a":1,"\u0061":2', b'"a":1,\r"a":2'):
                for layout in (b'{%s}', b'{"nested":{%s}}', b'[{%s}]'):
                    with self.subTest(block=block, pair=pair, layout=layout):
                        raw = log_bytes(block, payload=layout % pair)
                        self.check_keys(block, raw, 4, pair, twice)
            for key in ("é".encode(), br"\ud800", "\u212a".encode()):
                with self.subTest(block=block, key=key):
                    payload = b'{"k":1,"' + key + b'":2}'
                    self.check_keys(block, log_bytes(block, payload=payload), 4, payload, outside)
            with self.subTest(block=block, case="ASCII check first"):
                mixed = br'{"a":1,"a":2,"\u00e9":3}'
                self.check_keys(block, log_bytes(block, payload=mixed), 4, mixed, outside)
            with self.subTest(block=block, case="sibling objects"):
                siblings = b'[{"a":1},{"a":1}]'
                self.check_keys(block, log_bytes(block, payload=siblings), 4, siblings, None)

    def test_the_start_read_needs_one_invocation(self):
        self.paper()
        cases = [("exit-5", False, 5), ("empty", False, 1), ("valid", True, 7), ("exit-5", True, 5)]
        cases.extend((fault, False, 1) for fault in ("nul", "question-mark", "two-lines", "extra-blank",
                                                     "no-newline", "upper", "non-ascii"))
        for fault, tr_fails, status in cases:
            for prefix in ("", "shopt -s nocasematch\n") if fault == "upper" else ("",):
                with self.subTest(fault=fault, tr_fails=tr_fails, prefix=prefix):
                    self.fresh("invocation-" + fault, journal=self.READY)
                    if tr_fails:
                        prefix += self.fake_tr(7, ID + "\n")
                    result = self.start(prefix)
                    self.assert_trapped(result, status, [START, INVOCATION, *CLEANUP])
                    self.assertFalse((self.root / "journalctl.calls").exists())
                    self.assertEqual(result.stderr.splitlines(), [START_STOP, trap_line(status)])

    def assert_disabled_exit_trapped(self, result, calls, message):
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.calls().splitlines(), calls)
        self.assertEqual(self.state(), "inactive")
        self.assertNotIn("classification=matched action=continue", result.stdout)
        stops = [line for line in result.stderr.splitlines() if line.startswith("STOP:")]
        self.assertEqual(stops, [message, trap_line(1)])

    def test_disabled_exit_cannot_accept_a_failed_invocation_read(self):
        self.paper()
        for flag in ("invocation-exit-5", "tr-fails"):
            with self.subTest(flag=flag):
                self.fresh(flag, journal=self.READY)
                prefix = self.fake_tr(7, ID + "\n") if flag == "tr-fails" else ""
                result = self.start(prefix + "enable -n exit\n")
                self.assert_disabled_exit_trapped(result, [START, INVOCATION, *CLEANUP], START_STOP)
                self.assertFalse((self.root / "journalctl.calls").exists())

    def test_a_declared_readiness_name_refuses_before_start(self):
        self.paper()
        for name, declaration in (("invocation", "declare -l invocation"), ("both", "declare -n both=x"),
                                  ("seen", "declare -r seen"), ("close", "declare -u close"),
                                  ("b4_i", "declare -i b4_i")):
            with self.subTest(name=name):
                self.fresh(journal=self.READY)
                prefix = f"if (( BASH_VERSINFO[0] >= 4 )); then {declaration}; else {name}=value; fi\n"
                result = self.start(prefix)
                self.assertEqual(self.calls(), "")
                self.assertEqual(result.returncode, 1)
                self.assertIn(f"STOP: a shell variable named {name} is already declared.", result.stderr)

    def test_a_journal_grep_error_keeps_its_status(self):
        self.paper()
        for nth, calls in ((1, [POLL]), (2, [POLL, FINAL])):
            with self.subTest(nth=nth):
                self.fresh(journal=self.READY)
                result = self.start(f"""
                    grep() {{
                      if [[ $1 == -F* ]]; then
                        echo "$1" >>"$root/grep.calls"
                        if [[ $(wc -l <"$root/grep.calls") -eq {nth} ]]; then return 2; fi
                      fi
                      command grep "$@"
                    }}
                """)
                self.assert_trapped(result, 2, [START, INVOCATION, *calls, *CLEANUP])
                self.assertEqual((self.root / "grep.calls").read_text().splitlines(), ["-F"] * nth)
                self.assertNotIn("STOP: no 2026-10-26 close.", result.stderr)

    def test_a_close_on_the_second_poll_is_accepted(self):
        self.paper()
        self.fresh("journal-second", journal=self.READY)
        result = self.start()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.calls().splitlines(), [START, INVOCATION, POLL, POLL, FINAL, BOTH])

    def test_a_failed_journal_read_keeps_its_status(self):
        self.paper()
        self.fresh("journal-exit-3", journal=self.READY)
        self.assert_trapped(self.start(), 3, [START, INVOCATION, POLL, *CLEANUP])

    def test_a_failure_during_the_journal_read_stops_at_the_active_check(self):
        self.paper()
        self.fresh("fail-during-journal", journal=self.READY)
        self.assert_trapped(self.start(), 3, [START, INVOCATION, POLL, FINAL, *CLEANUP])

    def test_failed_readiness_stops_the_adapter(self):
        self.paper()
        stream = self.READY.replace("ibkr stream queued run=paper", "ibkr stream")
        broke = [START, INVOCATION, POLL, FINAL, *CLEANUP]
        cases = {"no close within the wait": ("ibkr adapter starting mode=paper\n", (),
                                               [START, INVOCATION, *[POLL] * 60, FINAL, *CLEANUP]),
                 "no queued stream": (stream, (), broke),
                 "unset variable in the wait": ("ibkr adapter starting mode=paper\n", ("sleep-unset",),
                                                [START, INVOCATION, POLL, *CLEANUP])}
        for name, (journal, flags, calls) in cases.items():
            with self.subTest(name=name):
                self.fresh(*flags, journal=journal)
                result = self.start()
                self.assert_trapped(result, 1, calls)
                if name == "no close within the wait":
                    self.assertIn("STOP: no 2026-10-26 close.", result.stderr)
        with self.subTest(name="final check prints STOP"):
            self.paper(("unmatched", "degrade"))
            self.fresh(journal=self.READY)
            result = self.start()
            self.assert_trapped(result, 1, broke)
            self.assertIn("STOP: a committed reconciliation did not match", result.stderr)

    def test_start_that_fails_keeps_its_status(self):
        for flag, status, calls in (("start-exits", 5, [START, *CLEANUP]),
                                    ("start-fails", 3, [START, INVOCATION, POLL, *CLEANUP])):
            with self.subTest(flag=flag):
                self.fresh(flag, journal=self.READY)
                self.assert_trapped(self.start(), status, calls)

    def test_step_10_states_the_full_hand_check_rule(self):
        prose = self.doc.split("\n10. **Check the executions proof", 1)[1].split("<!-- rehearsed: paper-adapter -->", 1)[0]
        self.fresh("start-exits")
        result = self.start()
        trap = result.stderr.splitlines()[-1]
        for where, text, pointer in (("step 10", " ".join(prose.split()), HAND_CHECK),
                                     ("trap", trap, HAND_CHECK_ON_SERVER)):
            with self.subTest(where=where):
                self.assertIn(HAND_RULE, text)
                self.assertIn(pointer, text)
        # A path relative to the runbook means nothing in the server's shell.
        self.assertNotIn("../manual", trap)
        self.assert_trapped(result, 5, [START, *CLEANUP])

    def test_cleanup_reports_only_facts(self):
        calls = [START, INVOCATION, POLL, FINAL, *CLEANUP]
        unreadable = "ActiveState unreadable"
        cases = {"stop-fails": ("active", dict(stop=1, state="ActiveState=active")),
                 "reset-fails": ("inactive", dict(reset=1)),
                 "stop-fails reset-fails": ("active", dict(stop=1, reset=1, state="ActiveState=active")),
                 "show-fails": ("inactive", dict(state=unreadable, read=1)),
                 "show-empty": ("inactive", dict(state=unreadable)),
                 "show-unknown": ("inactive", dict(state=unreadable)),
                 "show-two-lines": ("inactive", dict(state=unreadable)),
                 "show-active-exit-1": ("inactive", dict(state=unreadable, read=1)),
                 "show-nul": ("inactive", dict(state=unreadable)),
                 "show-trailing-nul": ("inactive", dict(state=unreadable)),
                 "show-extra-blank": ("inactive", dict(state=unreadable)),
                 "show-no-newline": ("inactive", dict(state=unreadable)),
                 "show-nul-exit-1": ("inactive", dict(state=unreadable, read=1)),
                 "show-maintenance": ("inactive", dict(state="ActiveState=maintenance")),
                 "show-refreshing": ("inactive", dict(state=unreadable)),
                 "stays-active": ("active", dict(state="ActiveState=active")),
                 "stays-failed": ("failed", dict(state="ActiveState=failed"))}
        stream = self.READY.replace("ibkr stream queued run=paper", "ibkr stream")
        for flags, (state, facts) in cases.items():
            with self.subTest(flags=flags):
                self.fresh(*flags.split(), journal=stream)
                result = self.start()
                self.assert_trapped(result, 1, calls, state, trap_line(1, **facts))
                for stream_text in (result.stdout, result.stderr):
                    self.assertNotIn("SECRET-STATE", stream_text)
                for word in ("stopped", "cleared"):
                    self.assertNotIn(word, result.stderr.splitlines()[-1])

    def fake_tr(self, status, pattern):
        """Copy every byte before failing just the selected systemctl reply."""
        folder = self.root / "fake-bin"
        folder.mkdir(exist_ok=True)
        tr = folder / "tr"
        tr.write_text(textwrap.dedent(f"""\
            #!{sys.executable}
            import sys
            data = sys.stdin.buffer.read()
            sys.stdout.buffer.write(data)
            sys.exit({status} if data == {pattern.encode()!r} else 0)
        """))
        tr.chmod(0o755)
        return f"PATH={folder}:$PATH\n"

    def test_a_failed_read_reports_systemctl_status_not_tr_status(self):
        # First-paper-order.md step 10: the trap reports the read's own exit code.
        self.paper()
        calls = [START, INVOCATION, POLL, FINAL, *CLEANUP]
        stream = self.READY.replace("ibkr stream queued run=paper", "ibkr stream")
        unreadable = "ActiveState unreadable"
        for flags, facts in (("show-exit-23", dict(state=unreadable, read=23)),
                             ("", dict(state=unreadable, read=7))):
            with self.subTest(flags=flags):
                self.fresh(*flags.split(), journal=stream)
                result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"),
                                    prefix=self.fake_tr(7, "inactive\n"))
                self.assert_trapped(result, 1, calls, "inactive", trap_line(1, **facts))

    def test_a_function_named_tr_cannot_hide_a_nul(self):
        self.paper()
        stream = self.READY.replace("ibkr stream queued run=paper", "ibkr stream")
        self.fresh("show-nul", journal=stream)
        result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"),
                            prefix="tr() { command tr -d '\\000'; }\n")
        self.assert_trapped(result, 1, [START, INVOCATION, POLL, FINAL, *CLEANUP], "inactive",
                            trap_line(1, state="ActiveState unreadable"))

    def test_a_function_named_exit_cannot_name_a_failed_read(self):
        self.paper()
        stream = self.READY.replace("ibkr stream queued run=paper", "ibkr stream")
        for flags, read in (("show-exit-23", 23), ("", 7)):
            with self.subTest(read=read):
                self.fresh(*flags.split(), journal=stream)
                prefix = self.fake_tr(7, "inactive\n") if read == 7 else ""
                result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"),
                                    prefix=prefix + "exit() { :; }\n")
                self.assert_trapped(result, 1, [START, INVOCATION, POLL, FINAL, *CLEANUP], "inactive",
                                    trap_line(1, state="ActiveState unreadable", read=read))

    def test_disabled_exit_cannot_name_a_failed_read(self):
        self.paper()
        stream = self.READY.replace("ibkr stream queued run=paper", "ibkr stream")
        for flags, read in (("show-exit-23", 23), ("", 7)):
            with self.subTest(read=read):
                self.fresh(*flags.split(), journal=stream)
                prefix = self.fake_tr(7, "inactive\n") if read == 7 else ""
                result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"),
                                    prefix=prefix + "enable -n exit\n")
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertEqual(self.calls().splitlines(), [START, INVOCATION, POLL, FINAL, *CLEANUP])
                # Bash can report the disabled exit after step 10's STOP line.
                stops = [line for line in result.stderr.splitlines() if line.startswith("STOP:")]
                self.assertEqual(stops, [trap_line(1, state="ActiveState unreadable", read=read)])

    def test_a_function_named_test_cannot_name_a_failed_read(self):
        self.paper()
        stream = self.READY.replace("ibkr stream queued run=paper", "ibkr stream")
        self.fresh("show-exit-23", journal=stream)
        result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"),
                            prefix='test() { if [ "$1" = 23 ]; then shift; set -- 0 "$@"; fi; command test "$@"; }\n')
        self.assert_trapped(result, 1, [START, INVOCATION, POLL, FINAL, *CLEANUP], "inactive",
                            trap_line(1, state="ActiveState unreadable", read=23))

    def test_a_function_named_printf_cannot_hide_a_trailing_x(self):
        self.paper()
        stream = self.READY.replace("ibkr stream queued run=paper", "ibkr stream")
        self.fresh("show-sentinel", journal=stream)
        result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"), prefix="printf() { :; }\n")
        self.assert_trapped(result, 1, [START, INVOCATION, POLL, FINAL, *CLEANUP], "inactive",
                            trap_line(1, state="ActiveState unreadable"))

    def test_cleanup_runs_when_stderr_has_no_reader(self):
        self.paper()
        waited = [START, INVOCATION, *[POLL] * 60, FINAL, *CLEANUP]
        cases = {"no close": ((), 1, waited, "inactive"),
                 "start-fails": (("start-fails",), 3, [START, INVOCATION, POLL, *CLEANUP], "inactive"),
                 "stop-fails": (("stop-fails",), 1, waited, "active"),
                 "start-exits": (("start-exits",), 5, [START, *CLEANUP], "inactive")}
        for stderr in ("pipe without a reader", "closed descriptor"):
            for name, (flags, status, calls, state) in cases.items():
                with self.subTest(stderr=stderr, name=name):
                    self.fresh(*flags, journal="ibkr adapter starting mode=paper\n")
                    script = self.script("settled=2026-10-26; next=paper", self.block("adapter"))
                    if stderr == "closed descriptor":
                        result = subprocess.run(["bash", "-c", "exec 2>&-\n" + script], text=True,
                                                stdout=subprocess.PIPE, timeout=60)
                    else:
                        read, write = os.pipe()
                        os.close(read)
                        try:
                            result = subprocess.run(["bash", "-c", script], text=True, stdout=subprocess.PIPE,
                                                    stderr=write, timeout=60)
                        finally:
                            os.close(write)
                    self.assertEqual(result.returncode, status)
                    self.assertEqual(self.calls().splitlines(), calls)
                    self.assertEqual(self.state(), state)

    def wait_for(self, proc, name):
        path = self.root / name
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            if path.exists():
                return path
            self.assertIsNone(proc.poll(), f"bash ended before {name} appeared")
            time.sleep(0.02)
        self.fail(f"{name} never appeared")

    def interrupt(self, pid, proc):
        """SIGINT to one recorded process. Never -1, 0, a group, this test or the bash it launched."""
        self.assertGreater(pid, 1)
        self.assertNotEqual(pid, os.getpid())
        self.assertNotEqual(pid, proc.pid)
        os.kill(pid, signal.SIGINT)

    def test_interrupt_during_wait_stops_the_adapter(self):
        self.paper()
        script = self.script("settled=2026-10-26; next=paper", self.block("adapter"))
        for target in ("block subshell", "stub child", "second interrupt during stop"):
            with self.subTest(target=target):
                self.fresh(*(("stop-blocks",) if target.startswith("second") else ()),
                           journal="ibkr adapter starting mode=paper\n")
                (self.root / "sleep.seconds").write_text("30" if target == "stub child" else "3")
                out = open(self.root / "out.txt", "w+")
                self.addCleanup(out.close)
                err = open(self.root / "err.txt", "w+")
                self.addCleanup(err.close)
                # SIGINT set back to its default in the child: bash cannot trap a signal ignored on entry.
                proc = subprocess.Popen(["bash", "-c", script], stdout=out, stderr=err, text=True,
                                        preexec_fn=lambda: signal.signal(signal.SIGINT, signal.SIG_DFL))
                try:
                    self.wait_for(proc, "block.pid")
                    block = int((self.root / "block.pid").read_text())
                    if target == "stub child":
                        child = int((self.root / "child.pid").read_text())
                        self.assertNotEqual(child, block)
                        self.interrupt(child, proc)
                    else:
                        self.interrupt(block, proc)
                    if target.startswith("second"):
                        self.wait_for(proc, "stop.waiting")
                        self.interrupt(block, proc)
                        time.sleep(0.3)
                        self.assertIsNone(proc.poll(), "a second SIGINT abandoned the cleanup")
                        (self.root / "release").touch()
                    status = proc.wait(timeout=30)
                finally:
                    # A stop stub still waiting would outlive bash: release it on every path.
                    (self.root / "release").touch()
                    try:
                        proc.wait(timeout=30)
                    except subprocess.TimeoutExpired:
                        proc.terminate()
                        proc.wait(timeout=10)
                    out.close()
                    err.close()
                self.assertEqual(status, 130)
                self.assertEqual(self.calls().splitlines(), [START, INVOCATION, POLL, *CLEANUP])
                self.assertEqual(self.state(), "inactive")
                self.assertEqual((self.root / "err.txt").read_text().splitlines()[-1], trap_line(130))

    def test_disabled_declare_refuses_before_start(self):
        self.paper()
        self.fresh(journal=self.READY)
        result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"),
                            prefix="declare -i b4_state; enable -n declare\n")
        self.assertEqual(self.calls(), "")
        self.assertEqual(result.returncode, 1)
        self.assertIn("STOP: cannot check shell variables", result.stderr)
        self.assertIn("ask a person", result.stderr)
        self.assertIn("open a fresh Bash login", result.stderr)

    def test_a_function_named_declare_cannot_hide_a_handler_variable(self):
        self.paper()
        self.fresh(journal=self.READY)
        result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"),
                            prefix="declare -i b4_state; declare() { return 1; }\n")
        self.assertEqual(self.calls(), "")
        self.assertEqual(self.state(), "inactive")
        self.assertEqual(result.returncode, 1)
        self.assertIn("STOP: a shell variable named b4_state is already declared", result.stderr)

    def test_any_inherited_handler_name_refuses_before_start(self):
        # B4 step 10 must check the loop variable before assigning it. Its attributes can
        # rewrite the handler names before declare -p sees them.
        self.paper()
        handlers = ("b4_status", "b4_stop_exit", "b4_reset_exit", "b4_state", "b4_read_exit")
        declarations = ["declare -i b4_status=0",
                        "declare -i b4_name; " + " ".join(f"{name}=7" for name in handlers),
                        "if (( BASH_VERSINFO[0] >= 4 )); then declare -u b4_name; fi; declare -i b4_status"]
        for name in (*handlers, "b4_name"):
            declarations.extend((f"declare -i {name}", f"{name}=7", f"readonly {name}=333"))
        for declaration in declarations:
            with self.subTest(declaration=declaration):
                self.fresh(journal=self.READY)
                result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"),
                                    prefix=declaration + "\n")
                self.assertEqual(self.calls(), "")
                self.assertEqual(self.state(), "inactive")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("STOP: a shell variable named b4_", result.stderr)
                self.assertIn("ask a person", result.stderr)
                self.assertIn("restore next from TI_RUN", result.stderr)
                self.assertIn("settled from the session checked in step 9", result.stderr)
                self.assertIn("rerunning only step 10", result.stderr)

    def test_inherited_nocasematch_does_not_accept_a_state_in_another_case(self):
        self.paper()
        stream = self.READY.replace("ibkr stream queued run=paper", "ibkr stream")
        self.fresh("show-upper", journal=stream)
        result = self.paste("settled=2026-10-26; next=paper", self.block("adapter"),
                            prefix="shopt -s nocasematch\n")
        self.assert_trapped(result, 1, [START, INVOCATION, POLL, FINAL, *CLEANUP], "inactive",
                            trap_line(1, state="ActiveState unreadable"))

    def test_unset_variables_make_no_systemctl_call(self):
        self.paper()
        for values in ("", "settled=2026-10-26", "next=paper"):
            with self.subTest(values=values):
                self.fresh(journal=self.READY)
                result = self.paste(values, self.block("adapter"))
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(self.calls(), "")
                self.assertEqual(self.state(), "inactive")

    def test_failed_readiness_is_a_stop(self):
        self.paper()
        cases = {"no close in the journal": ("ibkr adapter starting mode=paper\n", "STOP: no 2026-10-26 close"),
                 "no queued stream": (self.READY.replace("ibkr stream queued run=paper", "ibkr stream"), None)}
        for name, (journal, message) in cases.items():
            with self.subTest(name=name):
                (self.root / "journal.txt").write_text(journal)
                result = self.start()
                self.assertNotEqual(result.returncode, 0, result.stderr)
                if message:
                    self.assertIn(message, result.stderr)
                self.assertNotIn("classification=matched action=continue", result.stdout)

    def test_a_later_reconciliation_that_did_not_match_is_a_stop(self):
        self.paper(("unmatched", "degrade"))
        (self.root / "journal.txt").write_text(self.READY)
        result = self.start()
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn("STOP: a committed reconciliation did not match", result.stderr)
        self.assertNotIn("classification=matched action=continue", result.stdout)

    def test_a_degraded_state_after_matched_reconciliations_is_a_stop(self):
        self.paper(("matched", "continue"), degraded=True)
        (self.root / "journal.txt").write_text(self.READY)
        result = self.start()
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn("STOP: the engine recorded Degraded or Halted", result.stderr)
