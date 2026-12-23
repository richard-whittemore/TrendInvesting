"""The broker snapshot records the adapter builds when a margin balance cannot reach the engine as a number it can use.

snapshot.broker_snapshot_record builds each record; these tests assert the
checked-in fixtures equal what it builds. The adapter never delivers such a
record: the day's snapshot is read again and then refused (docs/manual/
ibkr-adapter.md, "The margin ratio"). internal/event decodes and validates
the same files, and internal/risklimit's gate would take no margin reading
from either (ADR 0019, amended 2026-10-18: an unavailable balance is not
zero). One is a pair whose Excess Liquidity over net liquidation overflows
to infinity, which leaves Excess Liquidity unreadable; the other a positive
net liquidation that underflows to 0.0, which leaves net liquidation
unreadable (snapshot.margin_balance_problems).
"""
import json
import sys
import unittest
from pathlib import Path

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

from fake_tws import ACCOUNT
from test_account import connected
from snapshot import broker_snapshot_record, read_account

TESTDATA = tests_dir / "testdata"
WHY = "the reading is not on the session's own New York date"


def fixture(name):
    return json.loads((TESTDATA / name).read_text())


def as_json(payload):
    # Compared as JSON text, not as dicts: Python takes False == 0, but the
    # engine refuses a boolean where it reads a number.
    return json.dumps(payload, sort_keys=True, allow_nan=False)


class MarginBalanceFixtureTests(unittest.TestCase):
    def payload(self, net, excess):
        h = connected()
        h.fake.summary = [(ACCOUNT, "NetLiquidation", net, "USD"), (ACCOUNT, "TotalCashValue", "1000", "USD"),
                          (ACCOUNT, "ExcessLiquidity", excess, "USD")]
        with self.assertLogs("ibkr", level="WARNING"):
            reading = read_account(h.conn)
        return broker_snapshot_record(reading, market_open=True, why=WHY).payload

    def test_an_overflowing_ratio_is_the_fixture_the_engine_reads(self):
        # internal/event's TestTheAdaptersUnusableMarginBalancesDecodeAndValidate
        # and internal/risklimit's TestAnOverflowingRatioIsRefusedOnlyWhenExcessIsMarkedUnreadable read this file.
        written = self.payload("1E-307", "-100")
        self.assertEqual(as_json(written), as_json(fixture("broker_snapshot_ratio_overflow.json")))
        self.assertEqual((written["unreadable"], written["excess_liquidity"]), (["excess-liquidity"], 0))

    def test_a_positive_net_that_underflows_is_the_fixture_the_engine_reads(self):
        # The same Go tests read this file.
        written = self.payload("1E-400", "1")
        self.assertEqual(as_json(written), as_json(fixture("broker_snapshot_net_underflow.json")))
        self.assertEqual((written["unreadable"], written["net_liquidation"], written["read_net_liquidation"]),
                         (["net-liquidation"], 0, 0))


if __name__ == "__main__":
    unittest.main()
