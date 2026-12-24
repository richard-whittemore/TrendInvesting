"""The paper rehearsal's placement guard (rehearse_paper.PlacementGuard) fails an order with no record behind it."""
import os
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import rehearse_paper
from relay import HANDING_OVER, RELEASED, SENT, PendingInput
from test_relay import log_group, log_header

ORDER = SimpleNamespace(orderRef="tw-synthetic", action="BUY", totalQuantity=10, lmtPrice=101.5, account="DU0000001")
RELEASE = {"send": True, "client_order_id": "tw-synthetic", "side": "buy", "quantity": 10, "limit_price": 101.5,
           "account_id": "DU0000001"}


class PlacementGuardTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.pending = os.path.join(folder.name, "pending.json")

    def place(self, releases=(RELEASE,), mark=HANDING_OVER, read_error=None):
        """A guard after the gateway took ORDER, the engine's log holding releases and the adapter's record mark."""
        if mark is not None:
            PendingInput(self.pending).mark(ORDER.orderRef, mark)
        taken = []
        guard = rehearse_paper.PlacementGuard(self.pending, lambda *order: taken.append(order))
        guard.log_path = "engine.log"
        groups = [({}, [{"type": RELEASED, "payload": payload} for payload in releases])]
        with mock.patch.object(rehearse_paper, "log_groups", return_value=groups, side_effect=read_error):
            guard.on_place(7, None, ORDER)
        self.assertEqual(taken, [(7, None, ORDER)], "the gateway still takes the order")
        return guard

    def assert_fails(self, guard, why):
        with self.assertRaises(rehearse_paper.RehearsalFailed) as failed:
            guard.judge()
        self.assertIn("an order reached IB Gateway before its record: order 7 (tw-synthetic): ", str(failed.exception))
        self.assertIn(why, str(failed.exception))

    def test_an_order_with_its_release_and_mark_passes(self):
        self.place().judge()

    def test_an_order_with_no_committed_release_fails(self):
        self.assert_fails(self.place(releases=()), "no committed release in engine.log matches it")

    def test_an_order_unlike_its_release_fails(self):
        for field, value in (("send", False), ("client_order_id", "tw-other"), ("side", "sell"), ("quantity", 11),
                             ("limit_price", 101.6), ("account_id", "DU0000002")):
            with self.subTest(field=field):
                self.assert_fails(self.place(releases=(dict(RELEASE, **{field: value}),)), "no committed release")

    def test_an_order_not_marked_as_being_handed_over_fails(self):
        for mark in (None, SENT):
            with self.subTest(mark=mark):
                self.assert_fails(self.place(mark=mark), "not 'handing-over'")

    def test_only_a_release_in_a_committed_group_counts(self):
        # The real reader over a written log, no stand-in for log_groups.
        PendingInput(self.pending).mark(ORDER.orderRef, HANDING_OVER)
        log = Path(self.pending).with_name("engine.log")
        entries = [("input", "market.session.closed", 1, {}), ("decision", RELEASED, 1, RELEASE)]
        for committed, why in ((False, "no committed release in engine.log matches it"), (True, "")):
            with self.subTest(committed=committed):
                log.write_text(log_header() + "".join(log_group(1, entries, committed=committed)))
                self.assertEqual(rehearse_paper.unbacked(log, self.pending, ORDER), why)

    def test_a_record_that_cannot_be_read_fails(self):
        self.assert_fails(self.place(read_error=ValueError("torn")), "its record could not be read: ValueError('torn')")


if __name__ == "__main__":
    unittest.main()
