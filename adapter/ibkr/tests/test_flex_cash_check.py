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
