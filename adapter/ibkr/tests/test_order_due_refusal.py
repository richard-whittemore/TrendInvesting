"""The running check's refusal is a stop for a person, never an order due (ADR 0025, amended 2026-12-14,
clarification 1; docs/manual/ibkr-adapter.md, "What can go wrong")."""
import json
import os
import sys
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

adapter_dir = str(Path(__file__).resolve().parents[1])
if adapter_dir not in sys.path:
    sys.path.insert(0, adapter_dir)

import test_delivery as fixtures
import test_loop as loop_fixtures
import loop as loop_module
import relay
from outbox_guard import WhileRunningRefused


class RefusalClassTests(unittest.TestCase):
    """Every OutboxInvalid the running check raises is its own refusal class, a subclass of OutboxInvalid."""

    def setUp(self):
        site = fixtures.DeliveryTests()
        self.addCleanup(site.doCleanups)
        site.setUp()
        self.pending = relay.PendingInput(site.pending)
        self.outbox = relay.Outbox(site.pending + relay.OUTBOX_SUFFIX)

    def refused(self, path, data):
        from outbox_guard import WhileRunningRefused, check_while_running
        Path(path).write_bytes(data)
        with self.assertRaises(relay.OutboxInvalid) as caught:
            check_while_running(self.pending, self.outbox)
        self.assertIs(type(caught.exception), WhileRunningRefused)
        self.assertTrue(issubclass(WhileRunningRefused, relay.OutboxInvalid))
        self.assertEqual(Path(path).read_bytes(), data, "nothing is written")
        Path(path).unlink()
        return str(caught.exception)

    def test_check_while_running_refuses_with_its_own_refusal_class(self):
        # A pending file holding JSON null is judged and refused (fail closed, AGENTS.md).
        self.assertIn("refused while running", self.refused(self.pending.path, b"null"))

    def test_every_outbox_invalid_the_running_check_raises_is_its_refusal_class(self):
        entry = {"id": "daily", "event_type": "broker.snapshot", "schema_version": 3, "event_time": "2027-01-14T22:05:00Z",
                 "payload": {"open_orders": [{"client_order_id": "tw-B"}]}}
        twice = json.dumps([entry]).replace('"client_order_id": "tw-B"',
                                            '"client_order_id": "tw-A", "client_order_id": "tw-B"')
        for case, path, data in (("pending not UTF-8", self.pending.path, b"\xff"),
                                 ("outbox not a list", self.outbox.path, b"{}"),
                                 ("outbox stating a name twice", self.outbox.path, twice.encode())):
            with self.subTest(case):
                self.assertIn("could not be read while running", self.refused(path, data))


class OrderDueRefusalTests(unittest.TestCase):
    """A refusal inside a read _order_due makes propagates; a loader's own error there is still an order due."""

    setUp = loop_fixtures.LoopTests.setUp
    gateway = loop_fixtures.LoopTests.gateway
    loop = loop_fixtures.LoopTests.loop
    incomplete_loop = loop_fixtures.LoopTests.incomplete_loop
    episode = loop_fixtures.LoopTests.episode

    def started(self):
        """A started, reconciled loop, a clean account read and no open orders at IBKR (nothing due)."""
        fake, loop = self.incomplete_loop(withheld=0)
        loop.start()
        clean = SimpleNamespace(unread=frozenset(), open_orders=[])
        none_open = SimpleNamespace(open_orders=[], executions=[])
        self.assertEqual(loop._order_due(clean, none_open), "")
        self.assertIsNone(self.episode())
        return loop, clean, none_open

    def saved(self, loop):
        """The bytes of the pending, outbox, hand-over and run-ended files (None for one not there)."""
        paths = (loop.pending.path, loop.outbox.path, loop.pending.handover_path, loop.pending.run_ended_path)
        return {path: Path(path).read_bytes() if os.path.exists(path) else None for path in paths}

    def assert_refusal_stops(self, target, name):
        loop, clean, none_open = self.started()
        before = self.saved(loop)
        with mock.patch.object(target(loop), name, side_effect=WhileRunningRefused("refused")), \
                self.assertRaises(WhileRunningRefused):
            loop._account_read_incomplete("positions unread", clean, none_open)
        self.assertEqual(self.saved(loop), before, "the files are kept byte for byte")
        self.assertIsNone(self.episode(), "no incomplete-read episode record is written")
        self.assertEqual((loop._incomplete_due_reads, loop._owed_due_reads), (0, 0), "nothing is counted")

    def test_a_guard_refusal_reading_the_input_awaiting_its_reply_stops_and_is_never_an_order_due(self):
        self.assert_refusal_stops(lambda loop: loop.pending, "load")

    def test_a_guard_refusal_reading_the_handover_record_stops_and_is_never_an_order_due(self):
        self.assert_refusal_stops(lambda loop: loop.pending, "handovers")

    def test_a_guard_refusal_reading_the_settled_orders_stops_and_is_never_an_order_due(self):
        self.assert_refusal_stops(lambda loop: loop.pending, "settled_orders")

    def test_a_guard_refusal_reading_the_run_chains_logs_stops_and_is_never_an_order_due(self):
        for name in ("run_logs", "read_engine_log"):
            with self.subTest(name):
                self.setUp()
                self.assert_refusal_stops(lambda loop: loop_module, name)

    def test_a_guard_refusal_reading_the_journal_stops_and_is_never_an_order_due(self):
        self.assert_refusal_stops(lambda loop: loop, "_journalled")

    def test_a_guard_refusal_in_a_cut_off_reconciliation_owed_stops_with_nothing_recorded_or_counted(self):
        loop, clean, none_open = self.started()
        loop._last_broker = none_open
        before = self.saved(loop)
        with mock.patch.object(loop.conn, "in_nightly_restart", return_value=False), \
                mock.patch.object(loop.pending, "load", side_effect=WhileRunningRefused("refused")), \
                self.assertRaises(WhileRunningRefused):
            loop._owed_cut_off("the link to IB Gateway went", clean)
        self.assertEqual(self.saved(loop), before, "the files are kept byte for byte")
        self.assertIsNone(self.episode(), "no owed cut-off is recorded")
        self.assertEqual((loop._incomplete_due_reads, loop._owed_due_reads), (0, 0), "nothing is counted")

    def test_a_loaders_own_outbox_invalid_is_still_an_order_due(self):
        # The line between a refusal and a file that cannot be read: the
        # latter counts as an order due (ADR 0025, amended 2026-12-14,
        # clarification 1).
        loop, clean, none_open = self.started()
        for target, name, said in ((loop.pending, "load", "awaiting its reply could not be read (OutboxInvalid)"),
                                   (loop.pending, "handovers", "hand-over record could not be read (OutboxInvalid)"),
                                   (loop, "_journalled", "sent orders and their reports could not be read (OutboxInvalid)")):
            with self.subTest(name):
                with mock.patch.object(target, name, side_effect=relay.OutboxInvalid("stated twice")):
                    self.assertIn(said, loop._order_due(clean, none_open))


if __name__ == "__main__":
    unittest.main()
