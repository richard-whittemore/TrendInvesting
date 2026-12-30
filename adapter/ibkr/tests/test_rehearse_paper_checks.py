"""Faults the synthetic paper rehearsal must detect (docs/manual/paper-trading.md, "The rehearsal")."""
import datetime as dt
import io
import os
import sys
import unittest
from contextlib import redirect_stderr, redirect_stdout
from decimal import ROUND_HALF_EVEN, Decimal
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

    def test_masked_lines_reach_both_streams_before_rehearse_returns(self):
        out, err = io.BytesIO(), io.BytesIO()
        seen = []

        def progress(work, account):
            paper.check(True, account)
            sys.stderr.write("DF000")
            sys.stderr.flush()
            seen.append((out.getvalue(), err.getvalue()))
            sys.stderr.write("0002\ntrailing DU")
            seen.append((out.getvalue(), err.getvalue()))
            sys.stderr.write("test")

        with io.TextIOWrapper(out, encoding="utf-8") as stdout, io.TextIOWrapper(err, encoding="utf-8") as stderr, \
                mock.patch.dict(os.environ, TI_REHEARSAL_ACCOUNT="DUtest"), \
                mock.patch.object(paper, "rehearse", progress), redirect_stdout(stdout), redirect_stderr(stderr):
            self.assertEqual(paper.main(), 0)
            self.assertEqual(seen, [(b"PASS: <account>\n", b""), (b"PASS: <account>\n", b"<account>\n")])
            self.assertEqual(err.getvalue(), b"<account>\ntrailing <account>")

    def test_every_channel_masks_and_only_failure_diagnostics_are_clipped(self):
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
                masked = "<account> <account> " + "x" * 20000 + "\n"
                self.assertEqual(err.getvalue(), "stderr " + masked)
                progress, report = out.getvalue().split("FAIL: ", 1)
                self.assertEqual(progress, "stdout " + masked)
                self.assertLessEqual(len(report), 3 * 4096 + 200)
                for channel in ("adapter", "engine", "exception"):
                    self.assertIn(channel + " <account> <account>", report)


class ExecutionTests(unittest.TestCase):
    def setUp(self):
        at = dt.datetime(2026, 12, 18, 21, 30, tzinfo=dt.timezone.utc)
        self.expected = [
            paper.Execution("a", 1, 100.005, "0.002", at),
            paper.Execution("b", 3, 100.015, "0.003", at + dt.timedelta(seconds=3)),
        ]
        self.release = {"event_time": "2026-12-17T21:00:00Z", "recorded_at": "2026-12-18T13:05:00Z",
                        "payload": {"client_order_id": "synthetic", "quantity": 4, "account_id": "synthetic-account",
                                    "instrument_id": "SPY", "side": "buy"}}
        self.fills = [
            {"payload": {"fill_id": "a", "client_order_id": "synthetic", "account_id": "synthetic-account",
                         "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 100.005,
                         "commission": 0.002, "filled_at": "2026-12-18T21:30:00Z"}},
            {"payload": {"fill_id": "b", "client_order_id": "synthetic", "account_id": "synthetic-account",
                         "instrument_id": "SPY", "side": "buy", "quantity": 3, "price": 100.015,
                         "commission": 0.003, "filled_at": "2026-12-18T21:30:03Z"}},
        ]

    def test_swapped_values_preserve_totals_but_fail_per_execution(self):
        self.assertTrue(paper.fills_match(self.fills, self.expected, self.release))
        for field in ("quantity", "price", "commission", "fill_id"):
            with self.subTest(field=field):
                a, b = (dict(f["payload"]) for f in self.fills)
                a[field], b[field] = b[field], a[field]
                self.assertFalse(paper.fills_match([{"payload": a}, {"payload": b}], self.expected, self.release))

    def test_a_fill_on_another_account_instrument_or_side_fails(self):
        # Each fill must be the released order's own (ADR 0019): same account, instrument and side.
        for field, other in (("account_id", "another-account"), ("instrument_id", "QQQ"), ("side", "sell")):
            for drop in (False, True):
                with self.subTest(field=field, drop=drop):
                    a = dict(self.fills[0]["payload"])
                    if drop:
                        del a[field]
                    else:
                        a[field] = other
                    self.assertFalse(paper.fills_match([{"payload": a}, self.fills[1]], self.expected, self.release))

    def test_a_release_missing_a_matched_field_or_another_client_order_id_fails(self):
        for field in ("client_order_id", "account_id", "instrument_id", "side"):
            with self.subTest(missing=field):
                release = dict(self.release, payload=dict(self.release["payload"]))
                del release["payload"][field]
                self.assertFalse(paper.fills_match(self.fills, self.expected, release))
            with self.subTest(missing_everywhere=field):
                # Absent from the release and every fill: two missing values are no match (ADR 0019).
                release = dict(self.release, payload=dict(self.release["payload"]))
                del release["payload"][field]
                fills = [{"payload": {k: v for k, v in f["payload"].items() if k != field}} for f in self.fills]
                self.assertFalse(paper.fills_match(fills, self.expected, release))
            with self.subTest(null_everywhere=field):
                # Null in the release and every fill is no match either (ADR 0019).
                release = dict(self.release, payload=dict(self.release["payload"], **{field: None}))
                fills = [{"payload": dict(f["payload"], **{field: None})} for f in self.fills]
                self.assertFalse(paper.fills_match(fills, self.expected, release))
        a = dict(self.fills[0]["payload"], client_order_id="another")
        self.assertFalse(paper.fills_match([{"payload": a}, self.fills[1]], self.expected, self.release))

    def test_an_execution_before_release_fails_even_if_it_matches_the_callback(self):
        self.release["recorded_at"] = "2026-12-18T21:30:01Z"
        self.assertFalse(paper.fills_match(self.fills, self.expected, self.release))

    def test_buy_cost_rounds_fill_values_separately_and_commission_once(self):
        # ADR 0019 (2026-12-02): 100.005 and 300.045 book 100.01 and 300.05, the combined 0.005 books 0.01.
        self.assertEqual(paper.buy_cost(self.expected), Decimal("400.07"))

    def test_rehearsal_fill_and_order_commission_both_round_up_at_even_half_cents(self):
        for day in range(7):
            close = paper.official_close(dt.date(2026, 12, 17) + dt.timedelta(days=day))
            for quantity in (2425, 2430, 2431):
                with self.subTest(close=close, quantity=quantity):
                    executions = paper.synthetic_executions(quantity, close, self.expected[0].at)
                    values = [e.quantity * Decimal(str(e.price)) for e in executions]
                    commission = sum(Decimal(e.commission) for e in executions)
                    self.assertEqual(values[1] % 1, Decimal("0.985"))
                    self.assertEqual(commission, Decimal("1.345"))
                    even = sum(v.quantize(Decimal("0.01"), rounding=ROUND_HALF_EVEN)
                               for v in [*values, commission])
                    cost = paper.buy_cost(executions)
                    self.assertEqual(cost, Decimal(quantity * close) - Decimal("0.01") + Decimal("1.35"))
                    self.assertEqual(cost - even, Decimal("0.02"))


if __name__ == "__main__":
    unittest.main()
