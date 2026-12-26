"""The running check's refusal is a stop for a person, never an order due (docs/manual/ibkr-adapter.md,
"The margin ratio" and "What can go wrong")."""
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

import test_cli as cli_fixtures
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

    def raised(self, target, error):
        """What check_while_running raises when target's load raises error."""
        from outbox_guard import check_while_running
        with mock.patch.object(target, "load", side_effect=error), self.assertRaises(Exception) as caught:
            check_while_running(self.pending, self.outbox)
        return caught.exception

    def test_every_loader_error_the_running_check_restates_as_an_outbox_invalid_is_its_refusal_class(self):
        class NotJSONInvalid(json.JSONDecodeError, relay.OutboxInvalid):
            """A decoder error that is also an OutboxInvalid: the not-JSON branch restates it as itself."""

        for case, target, error, said in (
                ("pending: a decoder error that is an OutboxInvalid", "pending", NotJSONInvalid("bad", "x", 0),
                 "is not JSON"),
                ("pending: the loader's own OutboxInvalid", "pending", relay.OutboxInvalid("stated twice"),
                 "could not be read"),
                ("pending: an odd loader error", "pending", KeyError("odd"), "could not be read"),
                ("outbox: an odd loader error", "outbox", KeyError("odd"), "could not be read")):
            with self.subTest(case):
                err = self.raised(getattr(self, target), error)
                self.assertIs(type(err), WhileRunningRefused)
                self.assertIn(said, str(err))
                self.assertIn("could not be read while running", str(err))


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

    def test_a_guard_refusal_listing_the_run_chains_logs_stops_and_is_never_an_order_due(self):
        self.assert_refusal_stops(lambda loop: loop_module, "run_logs")

    def test_a_guard_refusal_reading_an_engine_log_stops_and_is_never_an_order_due(self):
        self.assert_refusal_stops(lambda loop: loop_module, "read_engine_log")

    def test_a_guard_refusal_met_by_a_step_with_an_episode_open_stops_run_with_the_files_kept(self):
        # The real path: step() reconciles, the read is incomplete again, and
        # the refusal comes out of _order_due, through every caller and run().
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        refuse = WhileRunningRefused("Saved margin readings refused while running: synthetic")
        armed = {}
        real = loop._sent_unaccounted

        def unaccounted(marks, broker):
            if armed:
                raise refuse
            return real(marks, broker)

        def should_stop():
            if not armed:
                # After start: an episode is open with no order due.
                record = self.episode()
                self.assertIsNotNone(record, "start opened an episode")
                self.assertEqual(record["order_due"], "")
                armed["files"] = self.saved(loop)
                armed["counts"] = (loop._incomplete_due_reads, loop._owed_due_reads)
                for name in ("record", "incomplete", "owed_cut_off"):
                    patcher = mock.patch.object(loop._incomplete, name, wraps=getattr(loop._incomplete, name))
                    armed[name] = patcher.start()
                    self.addCleanup(patcher.stop)
                armed["steps"] = 0
            armed["steps"] += 1
            return armed["steps"] > 200  # the back-off ends within about 60 steps
        with mock.patch.object(loop, "_sent_unaccounted", side_effect=unaccounted), \
                self.assertRaises(WhileRunningRefused) as caught:
            loop.run(should_stop)
        self.assertIs(caught.exception, refuse)
        self.assertEqual(self.saved(loop), armed["files"], "the files are kept byte for byte")
        for name in ("record", "incomplete", "owed_cut_off"):
            armed[name].assert_not_called()
        self.assertEqual((loop._incomplete_due_reads, loop._owed_due_reads), armed["counts"], "no try is counted")
        self.assertIsNone(self.episode(), "the stop for a person ends the open episode")
        self.assertEqual(fake.placed, [])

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

    def test_a_guard_refusal_met_by_the_reconciliation_owed_stops_run_with_the_files_kept(self):
        # The owed path: step() sends the reconciliation owed, its read leaves
        # cash unread, and _account_read_incomplete(owed=True) judges whether
        # an order is due. The first read finds none and opens an episode;
        # after the back-off the next read meets the refusal, which comes out
        # of _order_due, through every caller and run().
        fake, loop = self.incomplete_loop(withheld=0)
        refuse = WhileRunningRefused("Saved margin readings refused while running: synthetic")
        steps = {"n": 0}
        real = loop._sent_unaccounted

        def unaccounted(marks, broker):
            if not steps["n"]:
                return real(marks, broker)  # start's own reads
            steps.setdefault("calls", 0)
            steps["calls"] += 1
            if steps["calls"] == 1:
                return real(marks, broker)
            if steps["calls"] == 2:
                steps["files"] = self.saved(loop)
                steps["counts"] = (loop._incomplete_due_reads, loop._owed_due_reads)
                steps["episode_open"] = self.episode() is not None
                raise refuse
            raise StopIteration  # a swallowed refusal: counted as an order due, so the test ends

        def should_stop():
            if not steps["n"]:
                # After start: reconciled, no episode; a reconciliation is owed and its read leaves cash unread.
                self.assertTrue(loop.ready())
                self.assertIsNone(self.episode())
                loop._reconciliation_due = True
                fake.summary = []
            steps["n"] += 1
            return steps["n"] > 200  # the back-off ends within about 60 steps
        with mock.patch.object(loop, "_sent_unaccounted", side_effect=unaccounted), \
                self.assertRaises(WhileRunningRefused) as caught:
            loop.run(should_stop)
        self.assertIs(caught.exception, refuse)
        self.assertTrue(steps.get("episode_open"), "the first owed read opened an episode")
        self.assertEqual(self.saved(loop), steps["files"], "the files are kept byte for byte")
        self.assertEqual((loop._incomplete_due_reads, loop._owed_due_reads), steps["counts"], "no try is counted")
        self.assertIsNone(self.episode(), "the stop for a person ends the open episode")
        self.assertEqual(fake.placed, [])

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


class StopLineTests(unittest.TestCase):
    """The command prints the refusal's stop line the manual promises ("What can go wrong")."""

    setUp = cli_fixtures.CommandTests.setUp
    write_config = cli_fixtures.CommandTests.write_config
    argv = cli_fixtures.CommandTests.argv
    api = cli_fixtures.CommandTests.api
    run_main = cli_fixtures.CommandTests.run_main

    def test_a_guard_refusal_inside_the_order_due_judgement_stops_the_command_with_its_own_stop_line(self):
        # Cash left out of the account read: the read is incomplete, so the
        # start judges whether an order is due, and meets the refusal there.
        # The refusal is raised once only: a later read raises StopIteration,
        # which counts as an order due, so a refusal swallowed on the way
        # ends in ReconcileIncomplete and this test fails, never hangs.
        self.fake.summary = cli_fixtures.SUMMARY[:1]
        with mock.patch.object(loop_module.AdapterLoop, "_sent_unaccounted",
                               side_effect=[WhileRunningRefused("Saved margin readings refused while running: synthetic")]):
            self.assertEqual(self.run_main(self.argv()), 1)
        self.assertIn("adapter stopped: WhileRunningRefused: Saved margin readings refused while running: synthetic",
                      self.err.getvalue())


if __name__ == "__main__":
    unittest.main()
