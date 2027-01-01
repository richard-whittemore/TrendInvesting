"""B4 of first-paper-order.md with synthetic committed logs, no Gateway or systemd."""
import hashlib
import importlib.util
import json
import subprocess
import sys
import tempfile
import textwrap
import unittest
from datetime import date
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


def deliver(engine, kind, payload, ident=None):
    raw = json.dumps(payload, separators=(",", ":"))
    at = "2026-10-26T20:00:00Z"
    event = dict(id=ident or kind, type=kind, source="marketdata" if ident else "ibkr",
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

    def warmup(self, omit=None):
        approved = run_approval("DUX1234567", self.dry.name, self.digest, ({}, 100000))
        self.approval.write_text(json.dumps(approved))
        result = {"type": "risk.reconciliation.result", "payload": {"classification": "matched", "action": "continue"}}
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
                for kind, prefix in (("market.bar.completed", "bar:SPY"), ("market.session.closed", "session-closed")):
                    event = deliver(paper, kind, {}, f"marketdata:{prefix}:{day}")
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


class OwnerBlocksTest(unittest.TestCase):
    """Paste B4's blocks in one shell. Record the approval arguments without writing an approval."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.doc = (HERE.parents[1] / "docs/runbooks/first-paper-order.md").read_text()

    def block(self, name):
        section = self.doc.split(f"<!-- rehearsed: paper-{name} -->")[1]
        code = textwrap.dedent(section.split("```sh\n")[1].split("```")[0])
        return code.replace("/var/lib/trend-investing/engines/boost", str(self.root))

    def paste(self, *blocks):
        stubs = """
        sudo() {
          case "$1" in
            systemctl) return 0 ;;
            -u) printf 'called %s\\n' "$*" ;;
            ls|find|sed|test) "$@" ;;
            *) return 1 ;;
          esac
        }
        engine_account() { echo DUX1234567; }
        """
        return subprocess.run(["bash", "-c", "\n".join((stubs, *blocks))], text=True,
                              capture_output=True, timeout=10)

    def test_missing_run_file_only_allows_the_never_run_case(self):
        stop = self.block("stop")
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
        (self.root / "dry.log").write_text("earlier log")
        (self.root / "run.env").write_text("TI_RUN=dry\n")
        result = self.paste(self.block("stop"), f'echo TI_RUN=refused >"{self.root}/run.env"',
                            self.block("vars"), "next=retry; cash=123.45; positions=SPY=7", self.block("approve"))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"-log {self.root}/dry.log", result.stdout)
        self.assertIn("-positions SPY=7 -cash 123.45 -currency USD", result.stdout)
        self.assertIn(f"-out {self.root}/approval-retry.json", result.stdout)
