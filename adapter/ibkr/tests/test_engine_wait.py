"""The engine-reply wait: every drain bounded, overdue commissions checked between batches, fail closed (ADR 0019, ADR 0025)."""
import sys
import tempfile
import threading
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
sys.path.insert(0, str(Path(__file__).resolve().parent))

from connection import StopRequested
from engine_client import EngineRejected
from engine_double import LoggedEngine
from loop import UNCHECKED, AdapterLoop, CallbacksUnsettled, _AskedOnItsOwnThread
from relay import EngineUnavailable
from test_connection import Clock, Harness, config
from test_loop import COMMISSION_WAIT, RECEIVED, SESSION_CLOSED, SUMMARY, Ids
from fake_tws import FakeTWS
from thread_guard import fail_on_thread_exceptions

# A notice that changes nothing on the link: IBKR's "market data farm connection is OK".
FARM_OK = (-1, 2104, "Market data farm connection is OK:usfarm")
# How many notices a replenishing stream sends before it stops: a drain still taking
# them by then is unbounded.
GIVE_UP = 1000


class _Waiting:
    """The part of the adapter loop the engine wait uses: the link and the report journal."""
    _await_engine = AdapterLoop._await_engine
    _pump_all = AdapterLoop._pump_all

    def __init__(self, conn, check_overdue):
        self.conn = conn
        self.reports = SimpleNamespace(check_overdue=check_overdue)


class EngineWaitTests(unittest.TestCase):
    def setUp(self):
        fail_on_thread_exceptions(self)
        self.h = Harness()
        self.h.conn.connect()
        self.taken = 0
        self.checks = 0

    def continuous(self, cost=0.0):
        """Replenish a notice after every one pumped, each costing cost seconds to apply, up to GIVE_UP."""
        def again(event):
            self.taken += 1
            self.h.clock.now += cost
            if self.taken < GIVE_UP:
                self.h.fake.callbacks.error(*FARM_OK)
        self.h.conn.subscribe(again)
        self.h.fake.callbacks.error(*FARM_OK)

    def check_overdue(self):
        self.checks += 1

    def finished_worker(self):
        worker = threading.Thread(target=lambda: None)
        worker.start()
        worker.join()
        return worker

    def test_finished_worker_with_continuous_callbacks_returns_after_the_callbacks_queued_then(self):
        self.continuous()
        _Waiting(self.h.conn, self.check_overdue)._await_engine(self.finished_worker())
        self.assertLess(self.taken, 10, "the drain kept taking callbacks that arrived after the reply")
        self.assertGreaterEqual(self.checks, 1)

    def test_finished_worker_whose_queued_callbacks_outlast_the_bound_fails_closed_and_says_why(self):
        # Every callback queued when the reply came takes 0.4 s to apply: the
        # cut-off cannot be reached within the bound, so the reply is not acted on.
        self.continuous(cost=0.4)
        for _ in range(20):
            self.h.fake.callbacks.error(*FARM_OK)
        with self.assertLogs("ibkr", "WARNING") as said, self.assertRaises(CallbacksUnsettled) as raised:
            _Waiting(self.h.conn, self.check_overdue)._await_engine(self.finished_worker())
        self.assertIsInstance(raised.exception, EngineUnavailable)
        self.assertLess(self.taken, 10)
        self.assertTrue(any("not acted on" in line for line in said.output), said.output)
        self.assertGreaterEqual(self.checks, 1)

    def test_live_worker_with_continuous_callbacks_checks_overdue_commissions_between_batches(self):
        release = threading.Event()
        worker = threading.Thread(target=release.wait)
        worker.start()

        def check_overdue():
            self.checks += 1
            if self.checks == 3:
                release.set()
        self.continuous()
        try:
            _Waiting(self.h.conn, check_overdue)._await_engine(worker)
        finally:
            release.set()
            worker.join()
        self.assertGreaterEqual(self.checks, 3)
        self.assertLess(self.taken, 50, "a batch kept taking callbacks that arrived during it")

    def test_overdue_commission_raised_inside_a_continuous_stream(self):
        class Unreportable(Exception):
            pass

        def overdue():
            raise Unreportable()
        self.continuous()
        with self.assertRaises(Unreportable):
            _Waiting(self.h.conn, overdue)._await_engine(self.finished_worker())
        self.assertLess(self.taken, 10)


class BetweenInputsTests(unittest.TestCase):
    """A callback queued while a reply is acted on is applied before the next input is built (ADR 0019)."""

    def setUp(self):
        fail_on_thread_exceptions(self)
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.pending = str(Path(folder.name) / "pending.json")
        self.engine_log = str(Path(folder.name) / "engine.log")
        self.fake = FakeTWS()
        self.fake.summary = list(SUMMARY)

    def loop(self):
        clock = self.clock = Clock()

        def sleep(seconds):
            clock.now += seconds
        loop = AdapterLoop(config(mode="paper", paper_sending_enabled=True, commission_wait=COMMISSION_WAIT),
                           self.fake, LoggedEngine(self.engine_log, {}), self.pending, self.engine_log,
                           now=lambda: RECEIVED, today=lambda: RECEIVED.date(), sleep=sleep, monotonic=clock,
                           poll=0, new_id=Ids(), engine_config=UNCHECKED)
        self.fake.server_clock = lambda: loop.conn.now_utc()
        self.addCleanup(loop.close)
        return loop

    def test_a_notice_queued_after_a_reply_is_applied_before_the_next_input_is_sent(self):
        loop = self.loop()
        loop.start()
        happened = []
        exchange = loop._exchange

        def exchanged(envelope):
            happened.append("exchange " + envelope["id"])
            reply = exchange(envelope)
            if envelope["id"] == "session:a":
                self.fake.callbacks.error(*FARM_OK)
            return reply
        loop._exchange = exchanged
        loop.conn.subscribe(lambda event: happened.append("notice") if event.name == "error" else None)
        for name in ("session:a", "session:b"):
            loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]},
                        SESSION_CLOSED, input_id=name)
        for _ in range(5):
            loop.step()
        self.assertIn("exchange session:b", happened)
        self.assertLess(happened.index("notice"), happened.index("exchange session:b"), happened)


    def test_callbacks_that_outlast_the_bound_after_a_reply_hold_the_next_input_and_say_why(self):
        loop = self.loop()
        loop.start()
        sent = []
        exchange = loop._exchange

        def exchanged(envelope):
            sent.append(envelope["id"])
            reply = exchange(envelope)
            if envelope["id"] == "session:a":
                for _ in range(20):
                    self.fake.callbacks.error(*FARM_OK)
            return reply

        def slow(event):
            if event.name == "error":
                self.clock.now += 0.4
        loop._exchange = exchanged
        loop.conn.subscribe(slow)
        for name in ("session:a", "session:b"):
            loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]},
                        SESSION_CLOSED, input_id=name)
        with self.assertLogs("ibkr", "WARNING") as said:
            loop._drain()
        self.assertEqual(sent, ["session:a"])
        self.assertTrue(any("next input waits" in line for line in said.output), said.output)
        # The hold outlasts the call: the next drain (a margin or urgent
        # re-drain in the same step) and the next step take a bounded batch
        # first, and send nothing while the backlog is still unapplied.
        with self.assertLogs("ibkr", "WARNING"):
            loop._drain()
        self.assertEqual(sent, ["session:a"])
        with self.assertLogs("ibkr", "WARNING"):
            loop.step()
        self.assertEqual(sent, ["session:a"])

    def _two_inputs(self, loop, after_a):
        sent = []
        exchange = loop._exchange

        def exchanged(envelope):
            sent.append(envelope["id"])
            reply = exchange(envelope)
            if envelope["id"] == "session:a":
                after_a()
            return reply
        loop._exchange = exchanged
        for name in ("session:a", "session:b"):
            loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]},
                        SESSION_CLOSED, input_id=name)
        return sent

    def test_a_stop_asked_during_the_settling_batch_sends_no_next_input(self):
        loop = self.loop()
        loop.start()

        loop.conn.stop_event = threading.Event()

        def stop_on_notice(event):
            if event.name == "error":
                loop.conn.stop_event.set()
        sent = self._two_inputs(loop, lambda: (loop.conn.subscribe(stop_on_notice),
                                               self.fake.callbacks.error(*FARM_OK)))
        with self.assertRaises(StopRequested):
            loop._drain()
        self.assertEqual(sent, ["session:a"])


class ExchangeFailsClosedTests(unittest.TestCase):
    def setUp(self):
        fail_on_thread_exceptions(self)

    def test_unsettled_callbacks_close_the_engine_connection_and_never_return_the_reply(self):
        closed = []
        engine = SimpleNamespace(decide=lambda envelope: {"payload": {"decisions": []}},
                                 close=lambda: closed.append(True))

        def unsettled(worker):
            worker.join(1)
            raise CallbacksUnsettled("callbacks queued when the reply came could not all be applied")

        with self.assertRaises(CallbacksUnsettled):
            _AskedOnItsOwnThread(engine, unsettled).decide({})
        self.assertEqual(closed, [True])

    def test_an_engine_refusal_wins_over_unsettled_callbacks(self):
        closed = []

        def refuses(envelope):
            raise EngineRejected("refused", "the engine refused the input")
        engine = SimpleNamespace(decide=refuses, close=lambda: closed.append(True))

        def unsettled(worker):
            worker.join(1)
            raise CallbacksUnsettled("callbacks queued when the reply came could not all be applied")

        with self.assertRaises(EngineRejected):
            _AskedOnItsOwnThread(engine, unsettled).decide({})
        self.assertEqual(closed, [])

    def test_engine_without_close_still_fails_closed(self):
        engine = SimpleNamespace(decide=lambda envelope: {"payload": {"decisions": []}})

        def unsettled(worker):
            worker.join(1)
            raise CallbacksUnsettled("x")

        with mock.patch("loop.log"), self.assertRaises(CallbacksUnsettled):
            _AskedOnItsOwnThread(engine, unsettled).decide({})


if __name__ == "__main__":
    unittest.main()
