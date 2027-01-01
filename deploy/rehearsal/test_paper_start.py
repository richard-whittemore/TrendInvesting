"""B4 of first-paper-order.md with synthetic committed logs, no Gateway or systemd."""
import hashlib
import importlib.util
import json
import subprocess
import sys
import tempfile
import textwrap
import unittest
from datetime import date, timezone
from pathlib import Path
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
IBKR = HERE.parents[1] / "adapter/ibkr"
spec = importlib.util.spec_from_file_location("paper_start", HERE / "paper-start.py")
start = importlib.util.module_from_spec(spec)
with patch.object(sys, "path", [str(IBKR), str(IBKR / "tests"), *sys.path]):
    spec.loader.exec_module(start)
    from engine_double import LoggedEngine, final_hash, run_approval
    from marketdata import nyse_calendar


def repeat_last_commit_key(log):
    """Restate the sequence key of log's last commit. The last copy keeps its hash, so only the reader's
    engine_log.Repeated marks it (docs/runbooks/durable-log.md)."""
    raw = log.read_bytes()
    at = raw.rindex(b'{"commit":{"sequence":')
    end = raw.index(b",", at)
    log.write_bytes(raw[:end] + b"," + raw[at + len(b'{"commit":{'):end] + raw[end:])


class Pairs(dict):
    """A payload that json.dumps writes as these pairs in order, repeats included, so its hash still matches."""

    def __init__(self, pairs):
        super().__init__(pairs)
        self.pairs = list(pairs)

    def items(self):
        return iter(getattr(self, "pairs", None) or list(super().items()))


def deliver(engine, kind, payload, ident=None, at="2026-10-26T20:00:00Z", source=None):
    raw = json.dumps(payload, separators=(",", ":"))
    event = dict(id=ident or kind, type=kind, source=source or ("marketdata" if ident else "ibkr"),
                 sequence=engine.next_sequence, correlation_id=engine.path.stem,
                 event_time=at, recorded_at=at, envelope_version=1, schema_version=1,
                 configuration_hash=engine.configuration_hash, strategy_version=engine.strategy_version,
                 payload=payload, payload_hash=hashlib.sha256(raw.encode()).hexdigest())
    engine.decide(event)
    return event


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

    def test_a_committed_line_that_states_a_key_twice_is_refused(self):
        for name in ("dry", "paper"):
            with self.subTest(name=name):
                self.paper.unlink(missing_ok=True)
                self.dry.write_bytes(self.committed + self.mark)
                self.warmup()
                self.check()
                if name == "dry":
                    self.dry.write_bytes(self.committed)
                    repeat_last_commit_key(self.dry)
                    self.dry.write_bytes(self.dry.read_bytes() + self.mark)
                else:
                    repeat_last_commit_key(self.paper)
                with self.assertRaisesRegex(SystemExit, f"of the {name} run states a key twice"):
                    self.check()

    def test_a_key_twice_inside_a_committed_payload_is_refused(self):
        """Hash-valid logs that engine_log.Repeated does not mark: the repeat is inside a payload, or in
        another letter case, which Go's decoding reads as the same field."""
        twice = Pairs([("classification", "unmatched"), ("action", "degrade"),
                       ("classification", "matched"), ("action", "continue")])
        cased = Pairs([("Classification", "unmatched"), ("classification", "matched"), ("action", "continue")])
        cases = {"mode twice in the dry run's configuration": ("dry", Pairs([("mode", "paper"), ("mode", "dry-run")])),
                 "Mode and mode in the dry run's configuration": ("dry", Pairs([("Mode", "paper"),
                                                                              ("mode", "dry-run")])),
                 "classification twice in a reconciliation result": ("paper", twice),
                 "Classification and classification in a reconciliation result": ("paper", cased)}
        for name, (run, payload) in cases.items():
            with self.subTest(name=name):
                self.paper.unlink(missing_ok=True)
                self.dry.unlink()
                LoggedEngine(self.dry, configuration=payload if run == "dry" else {"mode": "dry-run"})
                self.digest = final_hash(self.dry)
                self.dry.write_bytes(self.dry.read_bytes() + (
                    '{"stopped":{"sequence":1,"record_hash":"%s"}}' % self.digest).encode())
                self.warmup(result=payload if run == "paper" else None)
                for path in (self.dry, self.paper):
                    self.assertIsNone(start.engine_log.read(path).chain_break)
                with self.assertRaisesRegex(SystemExit, f"a line of the {run} run states a key twice"):
                    self.check()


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

    def paste(self, *blocks):
        # systemctl records each call and whether the adapter is active or
        # failed. Stopping a failed adapter leaves it failed; only reset-failed
        # clears it, which is what vetoes the Gateway healer
        # (docs/manual/server.md).
        # journalctl prints journal.txt as the adapter's journal.
        stubs = f"""
        root={self.root}
        systemctl() {{
          echo "$*" >>"$root/systemctl.calls"
          case "$*" in
            "start ti-adapter-boost")
              if test -e "$root/start-exits"; then touch "$root/adapter.failed"; return 5; fi
              if test -e "$root/start-fails"; then touch "$root/adapter.failed"; else touch "$root/adapter.active"; fi ;;
            "stop ti-adapter-boost") rm -f "$root/adapter.active" ;;
            "reset-failed ti-adapter-boost")
              if test -e "$root/reset-fails"; then return 1; fi
              rm -f "$root/adapter.failed" ;;
            "show -p ActiveState --value ti-adapter-boost")
              if test -e "$root/show-fails"; then return 1
              elif test -e "$root/adapter.active"; then echo active
              elif test -e "$root/adapter.failed"; then echo failed
              else echo inactive; fi ;;
            "show -p InvocationID --value ti-adapter-boost") echo invocation ;;
            "is-active"*ti-adapter-boost)
              if test -e "$root/adapter.active"; then echo active; else echo inactive; return 3; fi ;;
          esac
        }}
        journalctl() {{ cat "$root/journal.txt" 2>/dev/null || true; }}
        sleep() {{ :; }}
        sudo() {{
          case "$1" in
            systemctl) "$@" ;;
            -u)
              if test "$3" = python3; then shift 2; "$@"; else printf 'called %s\\n' "$*"; fi ;;
            ls|find|sed|test|journalctl) "$@" ;;
            *) return 1 ;;
          esac
        }}
        engine_account() {{ echo DUX1234567; }}
        """
        return subprocess.run(["bash", "-c", "\n".join((stubs, *blocks))], text=True,
                              capture_output=True, timeout=60)

    def dry_run(self, mark=True, mode="dry-run", repeated=False, configuration=None):
        """A dry run's log named by run.env, as a clean stop leaves it (ADR 0027, "The marker") or not."""
        log = self.root / "dry.log"
        engine = LoggedEngine(log, configuration=configuration or {"mode": mode})
        deliver(engine, "account.snapshot", {})
        if repeated:
            repeat_last_commit_key(log)
        if mark:
            sequence = engine.next_sequence - 1
            log.write_bytes(log.read_bytes() + ('{"stopped":{"sequence":%d,"record_hash":"%s"}}'
                                                % (sequence, final_hash(log))).encode())
        (self.root / "run.env").write_text("TI_RUN=dry\n")
        return log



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
        result = self.paste(self.block("stop") + "\nprintf 'latest=%s\\n' \"$latest\"")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("latest=dry", result.stdout)
        self.assertIn("dry.log stopped cleanly", result.stderr)
        unmarked = marked[:marked.rindex(b"\n") + 1]
        for name, tail in (("no mark", b""), ("newline after the mark", marked[len(unmarked):] + b"\n"),
                           ("torn mark", marked[len(unmarked):-2])):
            with self.subTest(name=name):
                log.write_bytes(unmarked + tail)
                result = self.paste(self.block("stop") + "\nprintf 'latest=%s\\n' \"$latest\"")
                self.assertRegex(result.stderr, r"STOP: (dry\.log does not end in a clean stop|.*cannot be read)")
                self.assertIn("latest=\n", result.stdout)

    def test_stop_refuses_a_predecessor_that_is_not_an_unambiguous_dry_run(self):
        for name, kwargs, message in (("paper mode", dict(mode="paper"), "dry.log is not a dry run's log"),
                                      ("repeated commit key", dict(repeated=True),
                                       "dry.log has a line that states a key twice"),
                                      ("mode twice in the configuration",
                                       dict(configuration=Pairs([("mode", "paper"), ("mode", "dry-run")])),
                                       "dry.log has a line that states a key twice"),
                                      ("Mode and mode in the configuration",
                                       dict(configuration=Pairs([("Mode", "paper"), ("mode", "dry-run")])),
                                       "dry.log has a line that states a key twice")):
            with self.subTest(name=name):
                (self.root / "dry.log").unlink(missing_ok=True)
                self.dry_run(**kwargs)
                result = self.paste(self.block("stop") + "\nprintf 'latest=%s\\n' \"$latest\"")
                self.assertIn("STOP: " + message, result.stderr)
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


class AdapterBlockTest(PastedBlocks):
    """Step 10's block: the Flex check, the adapter's readiness and the committed reconciliation."""

    READY = ("ibkr adapter starting mode=paper client_id=11 sending=on\n"
             "ibkr stream queued run=paper files=boost-2026-10-26.jsonl inputs=3\n"
             "type=account.reconciliation answered with 1 decisions risk.reconciliation.result\n"
             "input=marketdata:session-closed:2026-10-26 type=market.session.closed answered with 0 decisions\n")

    UNCONFIRMED = "the Gateway healer may still start it"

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

    def paper(self, *later, degraded=False, repeated=False, first=None):
        """The paper run's log: its first reading matched (or the result payload first), then each later
        (classification, action) reading, then a Degraded state if degraded, with its last commit's key
        restated if repeated."""
        matched = {"type": "risk.reconciliation.result",
                   "payload": first or {"classification": "matched", "action": "continue"}}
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
        if repeated:
            repeat_last_commit_key(self.root / "paper.log")

    def start(self):
        return self.paste("settled=2026-10-26; next=paper", self.block("adapter"))

    def calls(self):
        path = self.root / "systemctl.calls"
        return path.read_text() if path.exists() else ""

    def test_ready_adapter_keeps_running(self):
        self.paper()
        (self.root / "journal.txt").write_text(self.READY)
        result = self.start()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("classification=matched action=continue", result.stdout)
        self.assertTrue((self.root / "adapter.active").exists())

    def test_proof_that_does_not_cover_the_session_through_midnight_leaves_the_adapter_stopped(self):
        for name, proof in (("ends before today's midnight", dict(to_date="20261026", fetched="2026-10-26T09:30:00Z")),
                            ("starts after the settled session", dict(from_date="20261027"))):
            with self.subTest(name=name):
                (self.root / "systemctl.calls").unlink(missing_ok=True)
                self.proof(**proof)
                result = self.start()
                self.assertNotEqual(result.returncode, 0, result.stderr)
                self.assertIn("STOP: check ti-flex@boost and the Flex Trade Confirmation query for", result.stderr)
                self.assertNotIn("start ti-adapter-boost", self.calls())

    def test_failed_readiness_stops_the_adapter(self):
        self.paper()
        cases = {"no close in the journal": "ibkr adapter starting mode=paper\n",
                 "no queued stream": self.READY.replace("ibkr stream queued run=paper", "ibkr stream")}
        for name, journal in cases.items():
            with self.subTest(name=name):
                (self.root / "journal.txt").write_text(journal)
                result = self.start()
                self.assertNotEqual(result.returncode, 0, result.stderr)
                self.assertIn("stop ti-adapter-boost", self.calls())
                self.assertFalse((self.root / "adapter.active").exists())
                self.assertIn("stop ti-adapter-boost\nreset-failed ti-adapter-boost\n", self.calls())
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn(self.UNCONFIRMED, result.stderr)
                self.assertNotIn("the adapter is stopped", result.stderr)
                (self.root / "systemctl.calls").unlink(missing_ok=True)

    def test_failed_readiness_vetoes_the_healer_and_checks_the_adapter_is_inactive(self):
        self.paper()
        (self.root / "journal.txt").write_text("ibkr adapter starting mode=paper\n")
        (self.root / "start-fails").touch()
        cases = {"failed, awaiting the healer": ((), None),
                 "reset-failed refused": (("reset-fails",), "ActiveState=failed"),
                 "state unreadable": (("show-fails",), "ActiveState=unreadable")}
        for name, (flags, message) in cases.items():
            with self.subTest(name=name):
                for flag in flags:
                    (self.root / flag).touch()
                result = self.start()
                self.assertNotEqual(result.returncode, 0, result.stderr)
                self.assertIn("stop ti-adapter-boost\nreset-failed ti-adapter-boost\n", self.calls())
                # The trap never confirms the stop: a healer past its last
                # adapter check can still start it (docs/manual/server.md).
                self.assertIn(self.UNCONFIRMED, result.stderr)
                if message is None:
                    self.assertFalse((self.root / "adapter.failed").exists(), "the healer could still restart it")
                    self.assertIn("ActiveState=inactive", result.stderr)
                else:
                    self.assertIn(message, result.stderr)
                for path in (*flags, "adapter.failed", "systemctl.calls"):
                    (self.root / path).unlink(missing_ok=True)

    def test_start_that_fails_at_once_is_stopped_and_keeps_its_status(self):
        self.paper()
        (self.root / "journal.txt").write_text(self.READY)
        (self.root / "start-exits").touch()
        result = self.start()
        self.assertEqual(result.returncode, 5, result.stderr)
        self.assertIn("start ti-adapter-boost\nstop ti-adapter-boost\nreset-failed ti-adapter-boost\n", self.calls())
        self.assertFalse((self.root / "adapter.failed").exists())
        self.assertIn(self.UNCONFIRMED, result.stderr)

    def test_cleanup_runs_when_stderr_is_closed(self):
        self.paper()
        (self.root / "journal.txt").write_text("ibkr adapter starting mode=paper\n")
        (self.root / "start-fails").touch()
        result = self.paste("settled=2026-10-26; next=paper; exec 2>&-", self.block("adapter"))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("stop ti-adapter-boost\nreset-failed ti-adapter-boost\nshow -p ActiveState --value "
                      "ti-adapter-boost\n", self.calls())
        self.assertFalse((self.root / "adapter.failed").exists())

    def test_a_key_twice_inside_a_reconciliation_result_stops_the_adapter(self):
        for name, payload in (("classification twice", Pairs([("classification", "unmatched"),
                                                              ("classification", "matched"), ("action", "continue")])),
                              ("Action and action", Pairs([("classification", "matched"), ("Action", "degrade"),
                                                          ("action", "continue")]))):
            with self.subTest(name=name):
                (self.root / "paper.log").unlink(missing_ok=True)
                self.paper(first=payload)
                self.assertIsNone(start.engine_log.read(self.root / "paper.log").chain_break)
                (self.root / "journal.txt").write_text(self.READY)
                result = self.start()
                self.assertNotEqual(result.returncode, 0, result.stderr)
                self.assertIn("STOP: a line of the log states a key twice", result.stderr)
                self.assertFalse((self.root / "adapter.active").exists())

    def test_a_later_reconciliation_that_did_not_match_stops_the_adapter(self):
        self.paper(("unmatched", "degrade"))
        (self.root / "journal.txt").write_text(self.READY)
        result = self.start()
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn("STOP:", result.stderr)
        self.assertNotIn("classification=matched action=continue", result.stdout)
        self.assertFalse((self.root / "adapter.active").exists())

    def test_a_degraded_state_after_matched_reconciliations_stops_the_adapter(self):
        self.paper(("matched", "continue"), degraded=True)
        (self.root / "journal.txt").write_text(self.READY)
        result = self.start()
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn("STOP: the engine recorded Degraded or Halted", result.stderr)
        self.assertFalse((self.root / "adapter.active").exists())

    def test_a_committed_line_that_states_a_key_twice_stops_the_adapter(self):
        self.paper(repeated=True)
        (self.root / "journal.txt").write_text(self.READY)
        result = self.start()
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn("STOP: a line of the log states a key twice", result.stderr)
        self.assertFalse((self.root / "adapter.active").exists())
