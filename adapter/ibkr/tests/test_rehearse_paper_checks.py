"""Faults the synthetic paper rehearsal must detect (docs/manual/paper-trading.md, "The rehearsal")."""
import datetime as dt
import io
import os
import sys
import unittest
from contextlib import redirect_stderr, redirect_stdout
from decimal import Decimal
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import rehearse_paper as paper


class FailureOutputTests(unittest.TestCase):
    def test_clipping_never_exposes_part_of_a_number(self):
        text = "x" * 2040 + " DF0000002 " + "x" * 5000 + " DF0000002 " + "x" * 2040
        excerpt = paper._excerpt(text, "DUtest")
        self.assertLessEqual(len(excerpt), 4096)
        self.assertNotIn("DF", excerpt)
        self.assertNotIn("0002", excerpt)

    def test_every_channel_masks_before_abbreviating(self):
        configured, other = "DUtest", "DF0000002"
        message = f"{configured} {other} " + "x" * 20000

        def fail(work, account):
            print("stdout", message)
            print("stderr", message, file=sys.stderr)
            (work / "adapter.log").write_text("adapter " + message)
            (work / f"{other}.out").write_text("engine " + message)
            raise error("exception " + message)

        for error, status in ((paper.RehearsalFailed, 1), (ValueError, 1), (KeyboardInterrupt, 130)):
            with self.subTest(error=error):
                out, err = io.StringIO(), io.StringIO()
                with mock.patch.dict(os.environ, TI_REHEARSAL_ACCOUNT=configured), \
                        mock.patch.object(paper, "rehearse", fail), redirect_stdout(out), redirect_stderr(err):
                    self.assertEqual(paper.main(), status)
                text = out.getvalue() + err.getvalue()
                self.assertFalse(configured in text or other in text, "account escaped on stdout or stderr")
                self.assertLessEqual(len(text), 5 * 4096 + 200)
                self.assertIn("stderr <account> <account>", err.getvalue())
                for channel in ("stdout", "adapter", "engine", "exception"):
                    self.assertIn(channel + " <account> <account>", out.getvalue())


class ExecutionTests(unittest.TestCase):
    def setUp(self):
        at = dt.datetime(2026, 12, 18, 21, 30, tzinfo=dt.timezone.utc)
        self.expected = [
            paper.Execution("a", 1, 100.005, "0.002", at),
            paper.Execution("b", 3, 100.015, "0.003", at + dt.timedelta(seconds=3)),
        ]
        self.release = {"event_time": "2026-12-17T21:00:00Z", "recorded_at": "2026-12-18T13:05:00Z",
                        "payload": {"client_order_id": "synthetic", "quantity": 4}}
        self.fills = [
            {"payload": {"fill_id": "a", "client_order_id": "synthetic", "quantity": 1, "price": 100.005,
                         "commission": 0.002, "filled_at": "2026-12-18T21:30:00Z"}},
            {"payload": {"fill_id": "b", "client_order_id": "synthetic", "quantity": 3, "price": 100.015,
                         "commission": 0.003, "filled_at": "2026-12-18T21:30:03Z"}},
        ]

    def test_swapped_values_preserve_totals_but_fail_per_execution(self):
        self.assertTrue(paper.fills_match(self.fills, self.expected, self.release))
        for field in ("quantity", "price", "commission", "fill_id"):
            with self.subTest(field=field):
                a, b = (dict(f["payload"]) for f in self.fills)
                a[field], b[field] = b[field], a[field]
                self.assertFalse(paper.fills_match([{"payload": a}, {"payload": b}], self.expected, self.release))

    def test_an_execution_before_release_fails_even_if_it_matches_the_callback(self):
        self.release["recorded_at"] = "2026-12-18T21:30:01Z"
        self.assertFalse(paper.fills_match(self.fills, self.expected, self.release))

    def test_buy_cost_rounds_fill_values_separately_and_commission_once(self):
        # ADR 0019 (2026-12-02): 100.005 and 300.045 book 100.01 and 300.05, the combined 0.005 books 0.01.
        self.assertEqual(paper.buy_cost(self.expected), Decimal("400.07"))


if __name__ == "__main__":
    unittest.main()
