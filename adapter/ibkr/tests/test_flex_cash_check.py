"""An inexact interest posting cannot explain a fresh run's cash (ADR 0019, zero tolerance)."""
import sys
import unittest
from decimal import Decimal
from pathlib import Path

tests_dir = Path(__file__).resolve().parent
for path in (str(tests_dir), str(tests_dir.parent)):
    if path not in sys.path:
        sys.path.insert(0, path)

import test_post_close as post_close
import flex

INEXACT_COSTS = tests_dir.parents[2] / "internal/event/testdata/flex-inexact-costs.jsonl"


class FlexCashCheckTests(unittest.TestCase):
    setUp = post_close.PostCloseTests.setUp
    loop = post_close.PostCloseTests.loop
    comparison = post_close.PostCloseTests.comparison
    restart_engine = post_close.PostCloseTests.restart_engine
    paired_close = post_close.PostCloseTests.paired_close

    def test_costs_reader_refuses_the_same_inexact_interest_as_the_engine(self):
        with self.assertRaisesRegex(flex.StatementRefused, "costs ledger .* line 1"):
            flex.read_costs(INEXACT_COSTS)

    def test_inexact_interest_leaves_a_fresh_runs_cash_unverified(self):
        self.ledger = str(Path(self.dir.name) / "cash-movements.jsonl")
        costs = Path(flex.costs_path(self.ledger))
        costs.write_bytes(INEXACT_COSTS.read_bytes())
        # The approved starting book holds $100,000. Rounding the interest to
        # ten cents would explain the entire difference before the first snapshot.
        drift, unexplained, unverified, reasons = self.comparison(self.loop(), 147, "100000.10")
        self.assertTrue(unverified, (drift, unexplained, reasons))
        self.assertEqual((drift, unexplained), (Decimal("0.10"), Decimal("0.10")))
        self.assertIn("costs ledger", reasons[0])

    def test_a_ledger_refused_on_the_cumulative_read_leaves_the_cash_unverified(self):
        # A fresh run inheriting the ended run's snapshot, which states no
        # cash, holds no book of its own, so its cash is compared with the
        # ended run's starting book through the cumulative read; a ledger
        # refused there alone must leave the cash unverified as on the daily
        # read (docs/manual/reconciliation.md; AGENTS.md: fail closed).
        self.ledger = str(Path(self.dir.name) / "cash-movements.jsonl")
        costs = Path(flex.costs_path(self.ledger))
        self.restart_engine(post_close.run_approval(post_close.ACCOUNT, starting_book=post_close.STARTING_BOOK))
        self.paired_close("3", 3, 100000, [])
        first = self.engine_log
        self.engine_log = str(Path(self.dir.name) / (post_close.RUN + "-2.log"))
        self.engine = post_close.LoggedEngine(self.engine_log, approval=post_close.run_approval(
            post_close.ACCOUNT, previous_log=Path(first).name, previous_log_final_hash=post_close.final_hash(first)))
        loop = self.loop(account_snapshot_version=4)
        transfers = loop._transfers
        self.assertEqual(self.comparison(loop, 147, "100000"), (0, 0, False, []), "setup: both reads explain the cash")

        def inexact_after_the_daily_read(*args):
            total = transfers(*args)
            costs.write_bytes(INEXACT_COSTS.read_bytes())
            return total
        loop._transfers = inexact_after_the_daily_read
        drift, unexplained, unverified, reasons = self.comparison(loop, 147, "100000")
        self.assertTrue(unverified, (drift, unexplained, reasons))
        self.assertEqual(len(reasons), 1, (drift, unexplained, unverified, reasons))
        self.assertIn("costs ledger", reasons[0])
        # The same failure a refusal on the daily read gives, stated once.
        loop._transfers = transfers
        self.assertEqual(self.comparison(loop, 147, "100000")[2:], (True, reasons))
