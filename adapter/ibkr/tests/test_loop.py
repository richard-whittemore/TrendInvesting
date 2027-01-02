"""The adapter's main loop against the fake gateway and a logging engine stand-in.

The loop connects, reconciles (snapshot.read_account and IBKR's open orders
and executions) before anything is sent, pumps IB Gateway's callbacks,
checks for overdue commission reports after every pump, and sends the
engine each input it records through the relay, so a released order goes
out once and IBKR's reports on it come back as inputs. Synthetic figures
only; nothing here reaches IBKR.
"""
import contextlib
import errno
import fcntl
import hashlib
import io
import json
import os
import signal
import socket
import sys
import tempfile
import threading
import unittest
from unittest import mock
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

from engine_double import CONFIGURATION_HASH, STRATEGY_VERSION, LoggedEngine
from types import SimpleNamespace

from fake_tws import ACCOUNT, OTHER_ACCOUNT, FakeTWS, contract, execution, order
from test_connection import Clock, config
from test_relay import fill_payload, lifecycle_payload, saved_evidence
from thread_guard import fail_on_thread_exceptions
from connection import AccountNotManaged, ConnectFailed, MaintenanceExpired, StopRequested
import engine_client
from engine_client import EngineClient, EngineRejected, InputNotEncodable, InputTooLarge
from relay import EngineUnavailable
from incomplete_read import read_episode
from maintenance import MaintenanceSchedule
from loop import (UNCHECKED, OUTBOX_SUFFIX, RECONCILE_CUTOFFS, AdapterLoop, Outbox, OutboxInvalid, ReconcileIncomplete, ReconcileMismatch,
                  ReportRecordInvalid, SOURCE)
from relay import (RELEASED, EarlierRunInput, HandoverRecordInvalid, PendingInput, PendingInUse, ResolveRefused,
                   main as relay_main, read_engine_log, resolve, retire_order, run_identity, settle_ended_run)
import loop as loop_module
import relay as relay_module
import outbox_guard
from outbox_guard import WhileRunningRefused
from relay import OUTBOX_FIELDS, RUN_ENDED
from delivery import DELIVERED_SUFFIX, run_name
from masking import mask_account_numbers, mask_accounts
from reports import FILL_TYPE, FILL_VERSION, LIFECYCLE_TYPE, RefusedRecord, UnreportableOrder
from urgent_snapshot import ID_SUFFIX
from orders import NEW_YORK, AccountNotNamed, ExecutionReport, OrderStatusReport, UnrecognisedOrderReport

TESTDATA = tests_dir / "testdata"
SESSION = date(2026, 10, 16)
SESSION_CLOSED = "2026-10-16T20:00:00Z"
# A valid session close of that session, as the data job writes it: a saved one is held to the stream
# reader's close rule at start (docs/manual/market-data.md, "What happens to the file").
CLOSE_PAYLOAD = {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]}
WAITING_CLOSE = {"id": "ibkr:session:9", "type": "market.session.closed", "schema_version": 1,
                 "event_time": SESSION_CLOSED, "payload": CLOSE_PAYLOAD}
RECEIVED = datetime(2026, 10, 17, 13, 30, 0, 750000, tzinfo=timezone.utc)
COMMISSION_WAIT = 30.0
SUMMARY = [(ACCOUNT, "NetLiquidation", "100000.00", "USD"), (ACCOUNT, "TotalCashValue", "100000.00", "USD"),
           (ACCOUNT, "ExcessLiquidity", "100000.00", "USD")]


def released_order():
    return {"type": RELEASED, "payload": json.loads((TESTDATA / "paper_released.json").read_text())}


class Ids:
    def __init__(self):
        self.n = 0

    def __call__(self, event_type):
        self.n += 1
        return "ibkr:{}:{}".format(event_type, self.n)


class SwitchFollowsLink(FakeTWS):
    """A client whose sending switch reads false while its socket is closed, as one folding the link into it would."""

    def can_place_orders(self):
        return self.can_place and self.connected


class DropsOnTheRelaysOrderRead(FakeTWS):
    """IB Gateway closes the connection as the relay reads IBKR's orders for an order about to be sent.

    The start's reconciliation reads them three times (the two agreeing
    reads of the order match, then the account read); the fourth read is
    the relay's.
    """

    def __init__(self):
        super().__init__()
        self.reads = 0

    def req_all_open_orders(self):
        self.reads += 1
        if self.reads == 4:
            self.calls.append(("req_all_open_orders",))
            self.drop()
            return
        super().req_all_open_orders()


class LosesIbkrOnTheRelaysOrderRead(DropsOnTheRelaysOrderRead):
    """Gateway loses IBKR's servers as the relay reads IBKR's orders, and restores them on the same socket."""

    def req_all_open_orders(self):
        self.reads += 1
        if self.reads == 4:
            self.calls.append(("req_all_open_orders",))
            self.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
            self.callbacks.error(-1, 1102, "Connectivity between IB and Trader Workstation has been restored - "
                                           "data maintained.")
            return
        FakeTWS.req_all_open_orders(self)


class LosesAndRestoresIbkrWithinTheRelaysOrderRead(DropsOnTheRelaysOrderRead):
    """Gateway loses IBKR's servers and restores them on the same socket as the relay reads IBKR's orders, and the list then ends."""

    def req_all_open_orders(self):
        self.reads += 1
        if self.reads == 4:
            self.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
            self.callbacks.error(-1, 1102, "Connectivity between IB and Trader Workstation has been restored - "
                                           "data maintained.")
        FakeTWS.req_all_open_orders(self)


class LosesIbkrAndRestoresLater(DropsOnTheRelaysOrderRead):
    """Gateway loses IBKR's servers as the relay reads IBKR's orders; the restoration comes only when the test sends it."""

    def req_all_open_orders(self):
        self.reads += 1
        if self.reads == 4:
            self.calls.append(("req_all_open_orders",))
            self.callbacks.error(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
            return
        FakeTWS.req_all_open_orders(self)


class NeverQuietAfterARead(FakeTWS):
    """Stray open-order ends keep arriving after the reqAllOpenOrders numbered in never_quiet_after, so the link is never quiet.

    Each arrives the next time the adapter waits, after the loop's clock has
    moved on by gap seconds (tick), until the session is dropped.
    """

    def __init__(self):
        super().__init__()
        self.never_quiet_after = set()
        self.tick = None
        # While set, the stream goes on across reconnects: every new
        # session's messages never pause either (an account another client
        # is working, behind a Gateway that keeps the socket up).
        self.never_pauses = False

    def req_all_open_orders(self):
        super().req_all_open_orders()
        if len(self.called("req_all_open_orders")) in self.never_quiet_after:
            self.later_hook = self.tick
            self._later.extend([self.callbacks.open_order_end] * 20)

    def connect(self, *args):
        self.later_hook = None
        super().connect(*args)
        if self.never_pauses and self.connected:
            self.later_hook = self.tick
            self._later.extend([self.callbacks.open_order_end] * 20)


class WithholdsExecutionsEndAfterAReconnect(FakeTWS):
    """IB Gateway, just reset, holds back execDetailsEnd on the first withheld executions reads after a reconnect.

    The rows go out as usual; only the end of the list is withheld, as
    after the nightly Gateway reset, when a read of a week's executions did
    not end within request_timeout. Reads on the first session always end.
    ended_on_session says whether an executions read on the current session
    has ended, so an order placed before a complete read is caught.
    """

    def __init__(self, withheld):
        super().__init__()
        self.withheld = withheld
        self.ended_on_session = False

    def connect(self, *args):
        self.ended_on_session = False
        super().connect(*args)

    def req_executions(self, req_id, account_id):
        reconnected = len(self.called("connect")) > 1
        self.end_executions = not (reconnected and self.withheld > 0)
        if not self.end_executions:
            self.withheld -= 1
        super().req_executions(req_id, account_id)
        self.ended_on_session = self.ended_on_session or self.end_executions


class WithholdsEndsOnTheOrderDueRead(FakeTWS):
    """IB Gateway, slow, holds back the end of IBKR's executions (or open orders) on the next withheld reads.

    The rows go out as usual; only the end of the list is withheld, as after
    the nightly Gateway reset. Nothing is withheld until the test arms it
    (after the start's reconcile), so the first withheld read is the
    relay's read for an order due; when only_on is given, a read is withheld
    only while only_on() is true (the link reconciled: the relay's read).
    last_read_ended says whether the latest read of the withheld list
    ended, so an order placed on an incomplete read is caught.
    """

    def __init__(self, what="executions", only_on=None):
        super().__init__()
        self.what = what
        self.only_on = only_on
        self.withheld = 0
        self.last_read_ended = True

    def _withhold(self):
        withhold = self.withheld > 0 and (self.only_on is None or self.only_on())
        if withhold:
            self.withheld -= 1
        self.last_read_ended = not withhold
        return withhold

    def req_executions(self, req_id, account_id):
        if self.what == "executions":
            self.end_executions = not self._withhold()
        super().req_executions(req_id, account_id)

    def req_all_open_orders(self):
        if self.what == "open-orders":
            self.end_open_orders = not self._withhold()
        super().req_all_open_orders()


class Interposed:
    """The engine, with act() run once, inside the next exchange, before the reply returns."""

    def __init__(self, engine, act):
        self.engine = engine
        self.act = act

    def __call__(self):
        self.engine()
        return self

    def decide(self, envelope):
        if self.act is not None:
            act, self.act = self.act, None
            act()
        return self.engine.decide(envelope)


class Unanswered:
    """The engine stops before the adapter has its reply: after committing the input when commits is true, else before."""

    def __init__(self, engine, commits):
        self.engine = engine
        self.commits = commits

    def __call__(self):
        return self

    def decide(self, envelope):
        if self.commits:
            self.engine.decide(envelope)
        raise EngineUnavailable("the engine stopped before it replied")


class PositionsWithheld(FakeTWS):
    """IB Gateway gives the account values but ends no positions list for the first withheld reads, then in full."""

    def __init__(self, withheld):
        super().__init__()
        self.withheld = withheld

    def req_positions(self):
        if self.withheld is not None and self.withheld > 0:
            self.withheld -= 1
            self.end_positions = False
        else:
            self.end_positions = True
        super().req_positions()


class ShowsOnTheRelaysRead(FakeTWS):
    """IBKR shows an order only from the relay's own read on: the start's reconcile reads (three open-order reads) show nothing.

    show is "open" (an open row under the tag), "cancelled_row" (the row
    with a Cancelled status) or "execution_only" (only today's execution).
    """

    def __init__(self, tag, show="open"):
        super().__init__()
        self.tag, self.show, self.reads = tag, show, 0

    def req_all_open_orders(self):
        self.reads += 1
        if self.reads == 4:
            if self.show == "execution_only":
                self.executions = [(contract(), execution(order_ref=self.tag, order_id=7, client_id=11))]
            else:
                status = "Cancelled" if self.show == "cancelled_row" else "Submitted"
                self.open_orders = [(7, contract(), order(order_ref=self.tag, action="BUY", total_quantity="9",
                                                          order_type="LMT", lmt_price=401.5),
                                     SimpleNamespace(status=status))]
        super().req_all_open_orders()


class LoopTests(unittest.TestCase):
    def setUp(self):
        fail_on_thread_exceptions(self)
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.pending = str(Path(self.dir.name) / "pending.json")
        self.engine_log = str(Path(self.dir.name) / "engine.log")
        self.received = RECEIVED
        self.engine = LoggedEngine(self.engine_log, {"session:1": [released_order()]})
        self.fake = self.gateway()

    def gateway(self):
        fake = FakeTWS()
        fake.summary = list(SUMMARY)
        return fake

    def loop(self, fake=None, engine=None, engine_log=None, today=None, streams=None, **overrides):
        values = dict(mode="paper", paper_sending_enabled=True, commission_wait=COMMISSION_WAIT)
        values.update(overrides)
        clock = self.clock = Clock()

        def sleep(seconds):
            clock.now += seconds
        loop = AdapterLoop(config(**values), fake or self.fake, engine or self.engine, self.pending,
                           engine_log or self.engine_log,
                           now=lambda: self.received, today=today or (lambda: RECEIVED.date()), sleep=sleep,
                           monotonic=clock, poll=0, new_id=Ids(), streams=streams, engine_config=UNCHECKED)
        # IBKR answers the clock check on the adapter's own wall clock,
        # following any move of it (sender.send_clock_problem).
        (fake or self.fake).server_clock = lambda: loop.conn.now_utc()
        self.addCleanup(loop.close)
        return loop

    def restart_after_bad_close(self, book):
        from engine_double import final_hash, run_approval
        from test_delivery import FRIDAY, commit, session_envelopes, write_stream
        commit(self.engine, "bad:account.snapshot", kind="account.snapshot", version=3,
               payload={"as_of": "2027-01-13T21:00:00Z", "positions": []})
        root = Path(self.dir.name)
        approval = run_approval(ACCOUNT, "engine.log", final_hash(self.engine_log), book)
        approval["approved_at"] = "2027-01-14T14:00:00Z"
        fresh = LoggedEngine(str(root / "fresh.log"), approval=approval)
        self.received = datetime(2027, 1, 14, 22, 5, tzinfo=timezone.utc)
        self.fake.summary[1] = (ACCOUNT, "TotalCashValue", "0.00", "USD")
        write_stream(root / "streams" / "fresh", FRIDAY, session_envelopes([FRIDAY], run="fresh"))
        return fresh

    def start_fresh(self, engine):
        loop = self.loop(engine=engine, engine_log=str(engine.path), streams=str(engine.path.parent / "streams"))
        loop.start()
        return loop

    def test_empty_approval_still_blocked(self):
        # The unpaired snapshot stops the adapter's start, before any
        # resume or reading (docs/manual/ibkr-adapter.md, "The book basis").
        engine = self.restart_after_bad_close(None)
        for _ in range(2):
            loop = self.loop(engine=engine, engine_log=str(engine.path), streams=str(engine.path.parent / "streams"))
            with self.assertRaisesRegex(ResolveRefused, "daily book in engine[.]log, input bad:account[.]snapshot "
                                                        "has no readable total_cash [(]unpaired[)]"):
                loop.start()
            self.assertEqual(engine.inputs(), [])
            loop.close()

    def test_a_starting_book_in_another_currency_stops_the_start(self):
        # A deep ancestor's approval states the starting book in CAD: the
        # start's own walk reaches it and stops before any resume (ADR 0019,
        # the book is in USD; docs/manual/ibkr-adapter.md, "The book basis").
        from engine_double import run_approval
        approval = run_approval(ACCOUNT, starting_book=({}, 100000.0))
        approval["starting_book"]["currency"] = "CAD"
        LoggedEngine(str(Path(self.dir.name) / "ancient.log"), approval=approval)
        self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
        self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
        given, calls = self.engine.inputs(), len(self.fake.calls)
        with self.assertRaisesRegex(ResolveRefused, "CAD"):
            self.loop().start()
        self.assertEqual(self.engine.inputs(), given, "nothing is resumed")
        self.assertEqual([c for c in self.fake.calls[calls:] if c != ("disconnect",)], [], "the Gateway is not used")

    def test_conflicting_marks_on_a_deep_ancestors_fill_stop_the_start(self):
        # Two individually valid refusal marks on one fill in an ancestor
        # beyond the session-bounded walk: whether the engine counted it is
        # unknown, so the start stops naming the log, the second mark's line
        # and "more than one", before any resume (docs/manual/engine.md, "A
        # report marked more than once"; ADR 0027). One mark is the control.
        from engine_double import run_approval
        from test_book_basis import FILL
        from test_delivery import commit
        for marks in (1, 2):
            with self.subTest(marks=marks):
                self.setUp()
                ancient = LoggedEngine(str(Path(self.dir.name) / "ancient.log"),
                                       approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
                ancient.decisions["fill"] = [{"type": "strategy.input.refused", "schema_version": 1, "payload": {
                    "input_id": "fill", "input_type": "execution.fill", "reason": "no buys " + str(n)}}
                    for n in range(marks)]
                commit(ancient, "fill", kind="execution.fill", version=5, payload=FILL)
                self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
                self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
                second_mark = len(Path(ancient.path).read_text(encoding="utf-8").splitlines()) - 1
                loop = self.loop()
                if marks == 1:
                    loop.start()
                    continue
                given, calls = self.engine.inputs(), len(self.fake.calls)
                with self.assertRaises(ResolveRefused) as caught:
                    loop.start()
                said = str(caught.exception)
                for part in ("ancient.log", "line {}".format(second_mark), "more than one"):
                    self.assertIn(part, said)
                self.assertEqual(self.engine.inputs(), given, "nothing is resumed")
                self.assertEqual([c for c in self.fake.calls[calls:] if c != ("disconnect",)], [],
                                 "the Gateway is not used")
                self.assertFalse(os.path.exists(self.pending + ".basis"), "no cache is published")

    def test_conflicting_marks_stop_every_reader_of_the_chain(self):
        # Every reader that walks the chain of runs (relay.run_chain) stops on
        # a fill marked twice, not only the start's walk of the book basis:
        # the session-bounded walk (relay.run_logs), the Flex reader's walk
        # (flex.read_chain) and the fills-since-close walk, which names it as
        # its reason (docs/manual/engine.md, "A report marked more than once";
        # AGENTS.md: fail closed).
        import flex
        from engine_double import run_approval
        from relay import run_logs
        from test_book_basis import FILL
        from test_delivery import commit
        ancient = LoggedEngine(str(Path(self.dir.name) / "ancient.log"),
                               approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
        ancient.decisions["fill"] = [{"type": "strategy.input.refused", "schema_version": 1, "payload": {
            "input_id": "fill", "input_type": "execution.fill", "reason": "no buys " + str(n)}} for n in range(2)]
        commit(ancient, "fill", kind="execution.fill", version=5, payload=FILL)
        self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
        self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
        # The session-bounded walk reads its first log whatever its session,
        # so it is given the marked log itself.
        for name, read in (("run_logs", lambda: run_logs(str(ancient.path))),
                           ("flex.read_chain", lambda: flex.read_chain(self.engine_log))):
            with self.subTest(name):
                with self.assertRaisesRegex(ResolveRefused, "ancient[.]log.*more than one"):
                    read()
        with self.subTest("fills since the close"):
            loop = self.loop()
            _, refused = loop._journal_fills(datetime(2027, 1, 13, 21, 0, tzinfo=timezone.utc))
            self.assertIn("cannot be read", refused)
            self.assertRegex(refused, "ancient[.]log.*more than one")

    def test_a_misplaced_approval_in_an_earlier_log_withholds_the_reading_and_hides_no_fill(self):
        # engine.log -> old.log -> misplaced.log -> first.log: misplaced.log
        # holds its approval after another input, so the engine never applied
        # it and it names no earlier run (ADR 0027, amended 2026-10-17). The
        # fills-since-close walk reports that as its reason, never as "no
        # fills", and never reads first.log's fill (AGENTS.md: fail closed).
        from engine_double import run_approval
        from test_book_basis import FILL
        from test_delivery import commit
        root = Path(self.dir.name)
        first = LoggedEngine(str(root / "first.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
        commit(first, "fill", kind="execution.fill", version=5, payload=FILL)
        misplaced = LoggedEngine(str(root / "misplaced.log"), started_at="2026-10-08T14:00:00Z")
        commit(misplaced, "bar", kind="market.session.closed", payload={"session": "2026-10-08"})
        # Written directly, not by approve_run, which checks the approval is placed.
        commit(misplaced, "operator-run-approved:misplaced", kind="operator.run.approved", payload=run_approval(
            ACCOUNT, "first.log", self.final_hash("first.log")))
        self.fresh_run("misplaced.log", "old.log", at="2026-10-09T14:00:00Z")
        self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
        close = datetime(2027, 1, 13, 21, 0, tzinfo=timezone.utc)
        loop = self.loop()
        fills, refused = loop._journal_fills(close)
        for part in ("cannot be read", "misplaced.log", "second record"):
            self.assertIn(part, refused)
        self.assertFalse(any("f1" in fill for fill in fills), "no fill of a log past the refusal is read")
        self.assertIn(refused, loop._journal_reason(close))

    def test_a_deep_ancestors_fault_stops_the_start_before_resume(self):
        # ancient.log (the first run, its starting book) -> old.log (an
        # earlier day, nothing open) -> engine.log: only the start's walk of
        # the book basis reaches ancient.log, beyond the session-bounded
        # walk, and each fault there stops the start before anything is
        # handed to the engine (ADR 0027, amended 2026-10-18; docs/manual/
        # ibkr-adapter.md, "The book basis"; docs/manual/restart.md).
        from engine_double import run_approval
        from test_book_basis import FILL, snapshot
        from test_delivery import commit
        refused, failed = ({"input_id": "b:account.reconciliation", "input_type": "account.reconciliation",
                            "reason": "bad"},
                           {"input_id": "b:account.reconciliation", "input_type": "account.reconciliation",
                            "outcome": "processing_failed", "reason": "bad"})

        def marked(engine, version, payload, kind="account.reconciliation", ident="b:account.reconciliation"):
            engine.decisions[ident] = [{"type": "strategy.input.refused", "schema_version": version,
                                        "payload": payload}]
            if kind == "account.reconciliation":
                snapshot(engine, "b", {}, 100000.0)
            else:
                commit(engine, ident, kind=kind, version=5, payload=FILL)

        def unreadable(path):
            path.chmod(0)
            self.addCleanup(path.chmod, 0o644)

        cases = (
            # row, what is done to ancient.log while building, after, words
            ("missing", None, lambda e: Path(e.path).unlink(), ("ancient.log", "cannot be read", "put it back")),
            ("unreadable", None, lambda e: unreadable(Path(e.path)), ("ancient.log", "cannot be read")),
            ("chain broken", None, lambda e: self.break_record_chain(Path(e.path)), ("ancient.log", "breaks its record hash chain")),
            ("hash differs", None, lambda e: commit(e, "late"),
             ("ancient.log", "not the log the owner approved")),
            ("refusal mark", lambda e: marked(e, 1, refused), None,
             ("ancient.log", "the engine refused account.reconciliation", "Do not quarantine")),
            ("processing failure", lambda e: marked(e, 2, failed), None,
             ("ancient.log", 'counted account.reconciliation "b:account.reconciliation" and then failed',
              "Do not quarantine")),
            ("invalid mark", lambda e: marked(e, 1, dict(refused, input_id="fill", input_type="execution.fill",
                                                            reason=" "), kind="execution.fill", ident="fill"), None,
             ("ancient.log", "invalid strategy.input.refused mark", "Do not quarantine")),
        )
        for row, build, after, words in cases:
            with self.subTest(row):
                self.setUp()
                ancient = LoggedEngine(str(Path(self.dir.name) / "ancient.log"),
                                       approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
                if build:
                    build(ancient)
                self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
                self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
                if after:
                    after(ancient)
                given, calls = self.engine.inputs(), len(self.fake.calls)
                loop = self.loop()
                with self.assertRaises(ResolveRefused) as caught:
                    loop.start()
                for part in words:
                    self.assertIn(part, str(caught.exception))
                self.assertEqual(self.engine.inputs(), given, "nothing is resumed")
                self.assertEqual([c for c in self.fake.calls[calls:] if c != ("disconnect",)], [],
                                 "the Gateway is not used")
                self.assertFalse(os.path.exists(self.pending + ".basis"), "no cache is published")

    def test_a_chain_the_start_cannot_follow_stops_it_before_resume(self):
        # The approvals' chain itself: a cycle, a run with two approvals, a
        # named predecessor with no commit; each stops the start's walk of
        # the book basis (ADR 0027; docs/manual/restart.md).
        from engine_double import run_approval
        from test_delivery import commit
        for row in ("cycle", "duplicate approvals", "no commit"):
            with self.subTest(row):
                self.setUp()
                root = Path(self.dir.name)
                if row == "cycle":
                    # old.log names engine.log, which names old.log.
                    self.fresh_run("engine.log", "old.log", at="2026-10-09T14:00:00Z")
                    words = ("name engine.log twice",)
                elif row == "duplicate approvals":
                    ancient = LoggedEngine(str(root / "ancient.log"),
                                           approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
                    commit(ancient, "operator-run-approved:again", kind="operator.run.approved",
                           payload=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
                    self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
                    words = ("ancient.log", "holds 2 Run approvals")
                else:
                    # The named log's header is all that is left of it.
                    LoggedEngine(str(root / "ancient.log"),
                                 approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
                    self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
                    header = (root / "ancient.log").read_text(encoding="utf-8").splitlines()[0]
                    (root / "ancient.log").write_text(header + "\n", encoding="utf-8")
                    words = ("ancient.log", "it holds no commit")
                self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
                given, calls = self.engine.inputs(), len(self.fake.calls)
                loop = self.loop()
                with self.assertRaises(ResolveRefused) as caught:
                    loop.start()
                for part in words:
                    self.assertIn(part, str(caught.exception))
                self.assertEqual(self.engine.inputs(), given, "nothing is resumed")
                self.assertEqual([c for c in self.fake.calls[calls:] if c != ("disconnect",)], [],
                                 "the Gateway is not used")

    def test_a_selected_pairs_unreadable_cash_stops_the_start(self):
        # The daily pair the start's walk selects in a deep ancestor holds no
        # cash the comparison can read: the start stops naming the log and
        # the input, never using the snapshot's cash or zero (ADR 0019,
        # "Explained means"; docs/manual/ibkr-adapter.md, "The book basis").
        from engine_double import run_approval
        from test_delivery import commit
        # Each case names its own reason, so one branch never passes for
        # another (book_basis._cash).
        cases = (("null cash", {"total_cash": None, "currency": "USD", "unreadable": []}, "null"),
                 ("cash listed unreadable", {"total_cash": 0, "currency": "", "unreadable": ["total-cash"]},
                  "listed unreadable"),
                 ("no readability list", {"total_cash": 5.0}, "invalid unreadable list"),
                 ("malformed list", {"total_cash": 5.0, "unreadable": "total_cash"}, "invalid unreadable list"),
                 ("numeric text", {"total_cash": "5.00", "unreadable": []}, "not a number"),
                 ("a second cash key in another case", {"total_cash": 5.0, "Total_Cash": 5.0, "unreadable": []},
                  "ambiguous total_cash"),
                 ("a second list key in another case", {"total_cash": 5.0, "unreadable": [], "Unreadable": []},
                  "invalid unreadable list"),
                 ("IBKR's unset marker", {"total_cash": 1.7976931348623157e308, "unreadable": []}, "not a number"),
                 ("IBKR's unset marker, negative", {"total_cash": -1.7976931348623157e308, "unreadable": []},
                  "not a number"),
                 ("a sub-normal figure", {"total_cash": 5e-324, "unreadable": []}, "not a number"))
        for row, reading, reason in cases:
            with self.subTest(row):
                self.setUp()
                ancient = LoggedEngine(str(Path(self.dir.name) / "ancient.log"),
                                       approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
                commit(ancient, "b:account.reconciliation", kind="account.reconciliation",
                       payload=dict(reading, as_of="2027-01-13T21:00:00Z"))
                commit(ancient, "b:account.snapshot", kind="account.snapshot", version=3,
                       payload={"as_of": "2027-01-13T21:00:00Z", "positions": []})
                self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
                self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
                given, calls = self.engine.inputs(), len(self.fake.calls)
                loop = self.loop()
                with self.assertRaises(ResolveRefused) as caught:
                    loop.start()
                for part in ("ancient.log", "b:account.", "({})".format(reason)):
                    self.assertIn(part, str(caught.exception))
                self.assertEqual(self.engine.inputs(), given, "nothing is resumed")
                self.assertEqual([c for c in self.fake.calls[calls:] if c != ("disconnect",)], [],
                                 "the Gateway is not used")

    def test_a_starting_books_unreadable_cash_stops_the_start(self):
        # The basis the start's walk selects is a deep ancestor's starting
        # book, whose cash is null or missing: the start stops naming the
        # log, never taking zero (ADR 0019, "An unavailable balance is not
        # zero"; docs/manual/ibkr-adapter.md, "The book basis").
        from engine_double import run_approval
        for row, reason in (("null cash", "null"), ("no cash", "missing")):
            with self.subTest(row):
                self.setUp()
                approval = run_approval(ACCOUNT, starting_book=({}, None))
                if reason == "missing":
                    del approval["starting_book"]["total_cash"]
                LoggedEngine(str(Path(self.dir.name) / "ancient.log"), approval=approval)
                self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
                self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
                given, calls = self.engine.inputs(), len(self.fake.calls)
                with self.assertRaises(ResolveRefused) as caught:
                    self.loop().start()
                for part in ("ancient.log", "({})".format(reason)):
                    self.assertIn(part, str(caught.exception))
                self.assertEqual(self.engine.inputs(), given, "nothing is resumed")
                self.assertEqual([c for c in self.fake.calls[calls:] if c != ("disconnect",)], [],
                                 "the Gateway is not used")

    def test_a_committed_fill_that_is_not_one_stops_the_start(self):
        # A fill at a version the adapter wrote whose payload is not a fill
        # as the adapter records one: its shares and cash are never counted
        # towards a book (ADR 0015; docs/manual/redelivery.md; AGENTS.md:
        # fail closed).
        from engine_double import run_approval
        from test_book_basis import FILL
        from test_delivery import commit
        for row, payload in (("no commission", {k: v for k, v in FILL.items() if k != "commission"}),
                             ("side", dict(FILL, side="sideways"))):
            with self.subTest(row):
                self.setUp()
                ancient = LoggedEngine(str(Path(self.dir.name) / "ancient.log"),
                                       approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
                commit(ancient, "fill", kind="execution.fill", version=5, payload=payload)
                self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
                self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
                given, calls = self.engine.inputs(), len(self.fake.calls)
                loop = self.loop()
                with self.assertRaises(ResolveRefused) as caught:
                    loop.start()
                self.assertIn("ancient.log", str(caught.exception))
                self.assertEqual(self.engine.inputs(), given, "nothing is resumed")
                self.assertEqual([c for c in self.fake.calls[calls:] if c != ("disconnect",)], [],
                                 "the Gateway is not used")

    def break_record_chain(self, path):
        """Change the last record hash of the log at path, so its records break their hash chain."""
        data = path.read_text(encoding="utf-8")
        hashes = [json.loads(line)["record"]["record_hash"] for line in data.splitlines() if '"record"' in line[:10]]
        path.write_text(data.replace(hashes[-1], "sha256:" + "a" * 64), encoding="utf-8")

    def test_an_outbox_fill_the_walk_cannot_read_stops_the_start_naming_the_outbox(self):
        from reports import FILL_VERSION
        fill = {"account_id": ACCOUNT, "client_order_id": "tw-q", "fill_id": "0001f4e8.queued.01.01", "instrument_id": "SPY",
                "side": "buy", "quantity": 1, "price": 10.0, "commission": 1.0,
                "filled_at": "2027-01-14T15:00:00Z"}
        for case, version, payload, said in (
                ("unlisted version", 1, fill, "version 1"),
                ("no commission", FILL_VERSION, {k: v for k, v in fill.items() if k != "commission"}, "not a fill"),
                ("side", FILL_VERSION, dict(fill, side="sideways"), "not a fill")):
            with self.subTest(case):
                self.setUp()
                engine = self.restart_after_bad_close(({}, 0))
                outbox = self.pending + OUTBOX_SUFFIX
                Outbox(outbox).append({"id": "ibkr:execution.fill:q", "event_type": "execution.fill",
                                       "schema_version": version, "event_time": fill["filled_at"],
                                       "payload": payload})
                before = Path(outbox).read_bytes()
                loop = self.loop(engine=engine, engine_log=str(engine.path),
                                 streams=str(engine.path.parent / "streams"))
                # A report at a version never written keeps its own error and
                # guidance (ReportRecordInvalid); a fill that is not one stops
                # as the walk's other faults do.
                with self.assertRaises(ReportRecordInvalid if case == "unlisted version" else ResolveRefused) as caught:
                    loop.start()
                loop.close()
                for part in (outbox, "ibkr:execution.fill:q", said):
                    self.assertIn(part, str(caught.exception))
                self.assertEqual(engine.inputs(), [])
                self.assertEqual(Path(outbox).read_bytes(), before)

    def fill_loop(self, streams=True):
        if not streams:
            return self.loop()
        folder = Path(self.dir.name) / "streams"
        (folder / "engine").mkdir(parents=True)
        return self.loop(streams=str(folder))

    def save_pending_entry(self, loop, entry):
        """An input awaiting its reply in this run, with the hash and sequence the adapter sends (ADR 0014)."""
        waiting = loop._envelope(entry, read_engine_log(self.engine_log))
        if entry["schema_version"] is None:
            del waiting["schema_version"]
        loop.pending.record_run(entry["id"], run_identity(self.engine_log), "engine.log")
        loop.pending.save(waiting)
        return waiting

    def save_pending_fill(self, loop, payload, input_id, version=FILL_VERSION):
        entry = {"id": input_id, "event_type": FILL_TYPE, "schema_version": version,
                 "event_time": "2026-10-17T13:30:01Z", "payload": payload}
        self.save_pending_entry(loop, entry)
        return entry

    def repeat_pending_side(self):
        # The last side alone still matches the payload hash (ADR 0014).
        path = Path(self.pending)
        raw = path.read_bytes()
        self.assertEqual(raw.count(b'"side":"buy"'), 1)
        path.write_bytes(raw.replace(b'"side":"buy"', b'"side":"short","side":"buy"'))

    def assert_start_refused_before_resume(self, loop, error):
        before = saved_evidence(loop.pending, loop.outbox, loop.delivery)
        with mock.patch.object(loop_module.Deliverer, "resume", wraps=loop.delivery and loop.delivery.resume) as resume:
            with self.assertRaises(error) as caught:
                loop.start()
            resume.assert_not_called()
        self.assertIsNone(loop.reports)
        self.assertEqual(self.engine.received, [])
        self.assertEqual(saved_evidence(loop.pending, loop.outbox, loop.delivery), before)
        return str(caught.exception)

    def assert_pending_fill_refused(self, payload, reason="not a fill", *, input_id="U1234567\nx",
                                    version=FILL_VERSION, error=ResolveRefused, stream_modes=(True, False)):
        # The pending copy must stand on its own, before delivery or journal
        # seeding (docs/manual/ibkr-adapter.md, "The book basis").
        for streams in stream_modes:
            with self.subTest(streams=streams):
                self.setUp()
                loop = self.fill_loop(streams)
                self.save_pending_fill(loop, payload, input_id, version)
                text = self.assert_start_refused_before_resume(loop, error)
                shown = relay_module._shown_id(input_id)
                for part in (self.pending, shown, reason):
                    self.assertIn(part, text)
                for secret in (ACCOUNT, OTHER_ACCOUNT, "1234567", "x" * 65):
                    self.assertNotIn(secret, text)
                self.assertEqual(text.splitlines(), [text])
                if error is ReportRecordInvalid:
                    self.assertIn("input {} is".format(shown), text)
                    if version != FILL_VERSION:
                        self.assertIn("on order {},".format(relay_module._shown_id(payload["client_order_id"])), text)
                        value = str(version) if type(version) is int else relay_module._shown_name(json.dumps(version))
                        bounded = value if len(value) <= 64 else value[:63] + "…"
                        self.assertEqual(text.count("version {},".format(bounded)), 2)
                        self.assertIn("install the adapter and data job build", text)
                else:
                    self.assertIn("the fill {} in {}".format(shown, self.pending), text)
                    self.assertIn("check it against IBKR", text)

    def test_a_pending_fill_stating_a_field_twice_stops_the_start_and_keeps_the_file(self):
        for streams in (True, False):
            with self.subTest(streams=streams):
                self.setUp()
                loop = self.fill_loop(streams)
                input_id = "ibkr:DU0000000:fill"
                self.save_pending_fill(loop, fill_payload("e.1.01", ACCOUNT), input_id)
                self.repeat_pending_side()
                text = self.assert_start_refused_before_resume(loop, OutboxInvalid)
                self.assertEqual(text, '{} states the field "side" twice in one object (input {}); check it against IBKR before starting '
                                 '(docs/manual/redelivery.md)'.format(
                    self.pending, relay_module._shown_id(input_id)))
                self.assertNotIn("0000000", text)

    def lifecycle_entry(self):
        payload = lifecycle_payload("tw-paper-1", "submitted", ACCOUNT)
        return {"id": "ibkr:execution.order.lifecycle:9", "event_type": LIFECYCLE_TYPE, "schema_version": 2,
                "event_time": payload["occurred_at"], "payload": payload}

    def assert_pending_replayed(self, loop, waiting):
        with mock.patch.object(loop.delivery, "resume", wraps=loop.delivery.resume) as resume:
            loop.start()
            resume.assert_called_once_with()
        self.assertEqual(self.engine.received, [waiting])
        self.assertFalse(Path(self.pending).exists())

    def test_a_pending_non_fill_input_is_not_held_to_the_fill_check(self):
        from test_outbox_guard import snapshot
        close = {"id": WAITING_CLOSE["id"], "event_type": WAITING_CLOSE["type"], "schema_version": 1,
                 "event_time": SESSION_CLOSED, "payload": CLOSE_PAYLOAD}
        for entry in (close, snapshot(), self.lifecycle_entry()):
            with self.subTest(event_type=entry["event_type"]):
                self.setUp()
                loop = self.fill_loop()
                waiting = self.save_pending_entry(loop, entry)
                self.assert_pending_replayed(loop, waiting)

    def test_a_pending_lifecycle_report_with_a_repeated_nested_field_behaves_as_before(self):
        loop = self.fill_loop()
        waiting = self.save_pending_entry(loop, self.lifecycle_entry())
        self.repeat_pending_side()
        self.assert_pending_replayed(loop, waiting)

    def test_a_pending_fill_with_a_bad_side_stops_the_start_before_resume(self):
        self.assert_pending_fill_refused(dict(fill_payload("e.1.01", ACCOUNT), side="short"), stream_modes=(True,))

    def test_a_pending_fill_with_a_bad_side_stops_the_start_with_no_streams(self):
        self.assert_pending_fill_refused(dict(fill_payload("e.1.01", ACCOUNT), side="short"), stream_modes=(False,))

    def test_a_pending_fill_missing_its_commission_stops_the_start_before_resume(self):
        payload = fill_payload("e.1.01", ACCOUNT)
        del payload["commission"]
        self.assert_pending_fill_refused(payload)

    def test_a_pending_fill_missing_its_fill_id_stops_the_start_before_resume(self):
        payload = fill_payload("e.1.01", ACCOUNT)
        del payload["fill_id"]
        self.assert_pending_fill_refused(payload)

    def test_a_pending_fill_with_a_wrong_typed_field_or_time_stops_the_start_before_resume(self):
        for field, value in (("quantity", "10"), ("price", "1.5"), ("filled_at", "2026-10-17T13:30:00.000Z"),
                             ("filled_at", "2026-10-17T13:30:00")):
            with self.subTest(field=field, value=value):
                self.assert_pending_fill_refused(dict(fill_payload("e.1.01", ACCOUNT), **{field: value}))

    def test_a_pending_fill_at_an_unread_version_stops_the_start_before_resume(self):
        self.assert_pending_fill_refused(fill_payload("e.1.01", ACCOUNT), "Treat the order as sent",
                                         version=99, error=ReportRecordInvalid)

    def test_a_pending_fill_without_a_version_stops_the_start_before_resume(self):
        self.assert_pending_fill_refused(fill_payload("e.1.01", ACCOUNT), "Treat the order as sent",
                                         version=None, error=ReportRecordInvalid)

    def test_a_pending_fill_whose_version_and_scale_disagree_stops_the_start_before_resume(self):
        payload = dict(fill_payload("e.1.01", ACCOUNT), quantity_scale=10000)
        self.assert_pending_fill_refused(payload, "version and quantity_scale disagree", error=ReportRecordInvalid)

    def test_a_pending_fill_version_refusal_shows_each_field_safely(self):
        for field in ("id", "client_order_id", "schema_version"):
            for value in ("idU1234567z", "line\nbreak", "x" * 200):
                with self.subTest(field=field, value=value):
                    payload = fill_payload("e.1.01", ACCOUNT)
                    if field == "client_order_id":
                        payload[field] = value
                    self.assert_pending_fill_refused(payload, "Treat the order as sent",
                                                     input_id=value if field == "id" else "U1234567\nx",
                                                     version=value if field == "schema_version" else 99,
                                                     error=ReportRecordInvalid)
        self.assert_pending_fill_refused(fill_payload("e.1.01", ACCOUNT), "Treat the order as sent",
                                         version=int("9" * 200), error=ReportRecordInvalid)

    def test_a_pending_fill_of_another_account_stops_the_start_naming_the_pending_file(self):
        self.assert_pending_fill_refused(fill_payload("e.1.01", OTHER_ACCOUNT), "names another account")

    def test_a_pending_fill_without_an_execution_base_or_last_segment_stops_the_start_before_resume(self):
        for fill_id in ("idU1234567z", ".01", "e.1."):
            with self.subTest(fill_id=fill_id):
                self.assert_pending_fill_refused(fill_payload(fill_id, ACCOUNT), "execution ID")

    def test_a_pending_fill_at_the_zero_instant_stops_the_start_before_resume(self):
        # The engine refuses Go's zero time (internal/event), so the start stops first.
        for value in ("0001-01-01T00:00:00Z", "0001-01-01T00:00:00+00:00", "0001-01-01T01:00:00+01:00",
                      "0001-01-01T00:30:00+01:00"):
            with self.subTest(value=value):
                self.assert_pending_fill_refused(dict(fill_payload("e.1.01", ACCOUNT), filled_at=value))

    def test_a_fill_typed_pending_entry_without_a_text_id_stops_the_start_before_resume(self):
        for streams in (True, False):
            for ident in (None, 7, ""):
                with self.subTest(streams=streams, ident=ident):
                    self.setUp()
                    loop = self.fill_loop(streams)
                    self.save_pending_fill(loop, fill_payload("e.1.01", ACCOUNT), "ibkr:waiting")
                    waiting = json.loads(Path(self.pending).read_text())
                    if ident is None:
                        del waiting["id"]
                    else:
                        waiting["id"] = ident
                    Path(self.pending).write_text(json.dumps(waiting, separators=(",", ":")))
                    # The start's saved-input check refuses it first (outbox_guard.check_at_start),
                    # so _check_pending_fill never meets one.
                    text = self.assert_start_refused_before_resume(loop, OutboxInvalid)
                    self.assertIn(self.pending, text)
                    self.assertIn("no usable ID", text)

    def test_an_invalid_pending_fill_beside_a_valid_outbox_copy_of_its_id_stops_the_start(self):
        # The queued copy cannot vouch for the pending one (independent copies).
        for streams in (True, False):
            with self.subTest(streams=streams):
                self.setUp()
                loop = self.fill_loop(streams)
                entry = self.save_pending_fill(loop, dict(fill_payload("e.1.01", ACCOUNT), side="short"),
                                               "ibkr:execution.fill:9")
                loop.outbox.append(dict(entry, payload=fill_payload("e.1.01", ACCOUNT)))
                text = self.assert_start_refused_before_resume(loop, ResolveRefused)
                self.assertIn("the fill {} in {}".format(relay_module._shown_id("ibkr:execution.fill:9"),
                                                         self.pending), text)
                self.assertIn("not a fill", text)

    def test_a_queued_fill_without_an_execution_base_or_last_segment_stops_the_start_before_resume(self):
        for fill_id in ("idU1234567z", ".01", "e.1."):
            for streams in (True, False):
                with self.subTest(fill_id=fill_id, streams=streams):
                    self.setUp()
                    loop = self.fill_loop(streams)
                    loop.outbox.append({"id": "ibkr:execution.fill:9", "event_type": FILL_TYPE,
                                        "schema_version": FILL_VERSION, "event_time": "2026-10-17T13:30:01Z",
                                        "payload": fill_payload(fill_id, ACCOUNT)})
                    text = self.assert_start_refused_before_resume(loop, ResolveRefused)
                    for part in (loop.outbox.path, "execution ID", "check it against IBKR"):
                        self.assertIn(part, text)
                    for secret in (ACCOUNT, "1234567"):
                        self.assertNotIn(secret, text)
                    self.assertEqual(text.splitlines(), [text])

    def test_a_queued_fill_at_the_zero_instant_stops_the_start_before_resume(self):
        # A queued fill is held to the same time rule as a pending one
        # (docs/manual/ibkr-adapter.md, "A fill awaiting a reply").
        for value in ("0001-01-01T00:00:00Z", "0001-01-01T00:30:00+01:00"):
            for streams in (True, False):
                with self.subTest(value=value, streams=streams):
                    self.setUp()
                    loop = self.fill_loop(streams)
                    loop.outbox.append({"id": "ibkr:execution.fill:9", "event_type": FILL_TYPE,
                                        "schema_version": FILL_VERSION, "event_time": "2026-10-17T13:30:01Z",
                                        "payload": dict(fill_payload("e.1.01", ACCOUNT), filled_at=value)})
                    text = self.assert_start_refused_before_resume(loop, ResolveRefused)
                    for part in (loop.outbox.path, "not a fill", "check it against IBKR"):
                        self.assertIn(part, text)
                    self.assertNotIn(ACCOUNT, text)
                    self.assertEqual(text.splitlines(), [text])

    def test_a_pending_fill_at_ibkrs_unset_price_stops_the_start_before_resume(self):
        # ibapi marks an unset price with sys.float_info.max, read as unset at
        # 1.7e308 or more (docs/manual/ibkr-adapter.md, "A fill awaiting a reply").
        for value in (sys.float_info.max, 1.7e308):
            with self.subTest(value=value):
                self.assert_pending_fill_refused(dict(fill_payload("e.1.01", ACCOUNT), price=value))

    def test_a_queued_fill_at_ibkrs_unset_price_stops_the_start_before_resume(self):
        for value in (sys.float_info.max, 1.7e308):
            for streams in (True, False):
                with self.subTest(value=value, streams=streams):
                    self.setUp()
                    loop = self.fill_loop(streams)
                    loop.outbox.append({"id": "ibkr:execution.fill:9", "event_type": FILL_TYPE,
                                        "schema_version": FILL_VERSION, "event_time": "2026-10-17T13:30:01Z",
                                        "payload": dict(fill_payload("e.1.01", ACCOUNT), price=value)})
                    text = self.assert_start_refused_before_resume(loop, ResolveRefused)
                    for part in (loop.outbox.path, "not a fill", "check it against IBKR"):
                        self.assertIn(part, text)
                    self.assertEqual(text.splitlines(), [text])

    def test_a_fill_at_ibkrs_unset_price_as_an_integer_stops_the_start_before_resume(self):
        # Go reads a JSON integer price as float64, so an integer at the unset
        # marker is the marker; one past float's range is refused too
        # (docs/manual/ibkr-adapter.md, "A fill awaiting a reply").
        for value in (int(sys.float_info.max), 17 * 10 ** 307, 10 ** 400):
            with self.subTest(value=value, saved="pending"):
                self.assert_pending_fill_refused(dict(fill_payload("e.1.01", ACCOUNT), price=value))
            for streams in (True, False):
                with self.subTest(value=value, saved="queued", streams=streams):
                    self.setUp()
                    loop = self.fill_loop(streams)
                    loop.outbox.append({"id": "ibkr:execution.fill:9", "event_type": FILL_TYPE,
                                        "schema_version": FILL_VERSION, "event_time": "2026-10-17T13:30:01Z",
                                        "payload": dict(fill_payload("e.1.01", ACCOUNT), price=value)})
                    text = self.assert_start_refused_before_resume(loop, ResolveRefused)
                    for part in (loop.outbox.path, "not a fill", "check it against IBKR"):
                        self.assertIn(part, text)
                    self.assertEqual(text.splitlines(), [text])

    def test_a_queued_fill_version_refusal_shows_each_field_masked_and_bounded(self):
        # No raw value on a page (ADR 0028): the queued path shows the ID,
        # the order and the version as the pending path does.
        ident = "idU1234567\n" + "x" * 200
        for version, quantity_scale, reason in ((99, None, "Treat the order as sent"),
                                                (FILL_VERSION, 10000, "version and quantity_scale disagree")):
            for streams in (True, False):
                with self.subTest(reason=reason, streams=streams):
                    self.setUp()
                    loop = self.fill_loop(streams)
                    payload = dict(fill_payload("e.1.01", ACCOUNT), client_order_id=ident)
                    if quantity_scale is not None:
                        payload["quantity_scale"] = quantity_scale
                    loop.outbox.append({"id": ident, "event_type": FILL_TYPE, "schema_version": version,
                                        "event_time": "2026-10-17T13:30:01Z", "payload": payload})
                    text = self.assert_start_refused_before_resume(loop, ReportRecordInvalid)
                    for part in (loop.outbox.path, "input {} is".format(relay_module._shown_id(ident)), reason):
                        self.assertIn(part, text)
                    for secret in (ACCOUNT, "1234567", "x" * 65):
                        self.assertNotIn(secret, text)
                    self.assertEqual(text.splitlines(), [text])
                    self.assertLess(len(text), 1500)

    def test_a_queued_fill_refusal_shows_its_input_id_masked_and_bounded(self):
        # No raw value on a page (ADR 0028): the queued path shows the ID as the pending path does.
        ident = "idU1234567\n" + "x" * 200
        for payload, reason in ((dict(fill_payload("e.1.01", ACCOUNT), side="short"), "not a fill"),
                                (fill_payload("e.1.01", OTHER_ACCOUNT), "names another account"),
                                (fill_payload(".01", ACCOUNT), "execution ID")):
            for streams in (True, False):
                with self.subTest(reason=reason, streams=streams):
                    self.setUp()
                    loop = self.fill_loop(streams)
                    loop.outbox.append({"id": ident, "event_type": FILL_TYPE, "schema_version": FILL_VERSION,
                                        "event_time": "2026-10-17T13:30:01Z", "payload": payload})
                    text = self.assert_start_refused_before_resume(loop, ResolveRefused)
                    for part in (loop.outbox.path, relay_module._shown_id(ident), reason):
                        self.assertIn(part, text)
                    for secret in (ACCOUNT, OTHER_ACCOUNT, "1234567", "x" * 65):
                        self.assertNotIn(secret, text)
                    self.assertEqual(text.splitlines(), [text])

    def test_a_valid_pending_fill_with_its_outbox_copy_resumes_and_replays_unchanged(self):
        loop = self.fill_loop()
        entry = self.save_pending_fill(loop, fill_payload("e.1.01", ACCOUNT), "ibkr:execution.fill:9")
        loop.outbox.append(entry)
        saved = Path(self.pending).read_bytes()
        with mock.patch.object(loop.delivery, "resume", wraps=loop.delivery.resume) as resume:
            loop.start()
            resume.assert_called_once_with()
        self.assertEqual(len(self.engine.received), 1)
        self.assertEqual(json.dumps(self.engine.received[0], separators=(",", ":"), allow_nan=False).encode(), saved)
        self.assertEqual(loop.outbox.load(), [])
        self.assertFalse(Path(self.pending).exists())

    def assert_queued_fill_refused_first(self, payload):
        loop = self.fill_loop()
        entry = self.save_pending_fill(loop, payload, "ibkr:waiting")
        loop.outbox.append(dict(entry, id="ibkr:queued", schema_version=99, payload=fill_payload("e.2.01", ACCOUNT)))
        text = self.assert_start_refused_before_resume(loop, ReportRecordInvalid)
        for part in (loop.outbox.path, "input {}".format(relay_module._shown_id("ibkr:queued")), "version 99",
                     "Treat the order as sent"):
            self.assertIn(part, text)
        self.assertNotIn("ibkr:waiting", text)
        self.assertNotIn(self.pending + " cannot be read", text)

    def test_an_invalid_queued_fill_beside_a_valid_pending_fill_keeps_its_outbox_refusal(self):
        self.assert_queued_fill_refused_first(fill_payload("e.1.01", ACCOUNT))

    def test_an_invalid_queued_fill_is_refused_before_an_invalid_pending_fill(self):
        self.assert_queued_fill_refused_first(dict(fill_payload("e.1.01", ACCOUNT), side="short"))

    def test_reapprove_zero(self):
        from book_basis import previous_close
        engine = self.restart_after_bad_close(({}, 0))
        loop = self.start_fresh(engine)
        for basis in previous_close(str(engine.path), account_id=ACCOUNT):
            self.assertEqual((basis.cash, basis.as_of), (Decimal(0), datetime(2027, 1, 14, 14, tzinfo=timezone.utc)))
        for _ in range(20):
            loop.step()
        self.assertIn("account.snapshot", [item["type"] for item in engine.inputs()])

    # -- an incomplete start-up or reconnect read waits when no order is due --
    # (ADR 0019 and ADR 0025, amended 2026-12-14.)
    def incomplete_loop(self, withheld, **overrides):
        fake = PositionsWithheld(withheld)
        fake.summary = list(SUMMARY)
        loop = self.loop(fake, **overrides)
        return fake, loop

    def episode(self):
        return read_episode(self.pending + ".incomplete-read")

    def until_ready(self, loop):
        for _ in range(20000):
            if loop.ready():
                return
            loop.step()

    def test_positions_withheld_three_times_then_given_keep_the_adapter_up_and_reconcile(self):
        fake, loop = self.incomplete_loop(withheld=3)
        loop.start()
        self.until_ready(loop)
        self.assertTrue(loop.ready(), "the fourth read is complete and reconciled")
        self.assertEqual(len(fake.called("req_positions")), 4)
        self.assertEqual(fake.placed, [])
        self.assertFalse(os.path.exists(self.pending + ".incomplete-read"), "the episode ends at a complete read")

    def test_positions_withheld_wait_one_five_and_fifteen_minutes_between_reads(self):
        fake, loop = self.incomplete_loop(withheld=3)
        reads = []
        original = fake.req_positions

        def counted():
            reads.append(self.clock.now)
            original()
        fake.req_positions = counted
        loop.start()
        self.until_ready(loop)
        gaps = [b - a for a, b in zip(reads, reads[1:])]
        self.assertEqual(len(gaps), 3)
        for gap, want in zip(gaps, (60, 300, 900)):
            self.assertGreaterEqual(gap, want)
            self.assertLess(gap, want + 2 * loop.config.request_timeout + 5)

    def test_a_reading_that_stays_incomplete_keeps_its_record_never_exits_and_sends_nothing(self):
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        loop.start()
        for _ in range(20000):
            loop.step()
            if self.clock.now > 1000 + 4 * 3600:
                break
        self.assertGreater(self.clock.now, 1000 + 4 * 3600, "the adapter kept running for four hours")
        self.assertFalse(loop.ready())
        record = self.episode()
        # This fixture's wall clock stands still while the measured time runs
        # four hours: the measured 60 minutes mark the start unknown, so the
        # reporter pages (ADR 0025, amended 2026-12-14, clarification 4).
        self.assertFalse(record["start_known"])
        self.assertGreaterEqual(record["attempts"], 9, "1, 5, 15 then every 30 minutes over four hours")
        self.assertEqual(record["order_due"], "")
        self.assertEqual(fake.placed, [])
        self.assertEqual(self.engine.inputs(), [])
        self.assertTrue(fake.connected, "the link is kept")

    def test_an_input_awaiting_its_reply_is_an_order_due_so_three_tries_then_stop(self):
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        PendingInput(self.pending).save(dict(WAITING_CLOSE))
        with self.assertRaises(ReconcileIncomplete) as caught:
            loop.start()
        self.assertIn("order is due", str(caught.exception))
        self.assertEqual(len(fake.called("req_positions")), 3)
        self.assertEqual(fake.placed, [])
        self.assertFalse(os.path.exists(self.pending + ".incomplete-read"), "a stop clears the episode")

    def test_an_order_being_handed_over_is_an_order_due(self):
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        PendingInput(self.pending).mark("tw-synthetic-1", relay_module.HANDING_OVER)
        with self.assertRaises(ReconcileIncomplete) as caught:
            loop.start()
        self.assertIn("order is due", str(caught.exception))

    def test_an_order_allowed_to_be_sent_again_is_an_order_due(self):
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        PendingInput(self.pending).mark("tw-synthetic-1", "resend:2026-10-17")
        with self.assertRaises(ReconcileIncomplete):
            loop.start()

    def test_a_working_order_at_ibkr_is_an_order_due(self):
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        fake.open_orders = [(7, contract(), order(order_ref="", action="BUY", total_quantity=3, perm_id=4343,
                                                  client_id=0), SimpleNamespace(status="PreSubmitted"))]
        with self.assertRaises((ReconcileIncomplete, ReconcileMismatch)) as caught:
            loop.start()
        self.assertIn("order is due", str(caught.exception))

    def sent_then_reconnected_incomplete(self, on_place):
        """The released order is sent and its input settled (no hand-over mark is left); then the link drops and
        every later read leaves positions unread. on_place names IBKR's answer to the order, or None for none yet."""
        fake, loop = self.incomplete_loop(withheld=None)
        fake.on_place = getattr(fake, on_place) if on_place else None
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.assertEqual(len(fake.placed), 1)
        self.assertIsNone(PendingInput(self.pending).load(), "the input is settled")
        self.assertEqual(PendingInput(self.pending).handovers(), {}, "its hand-over record is cleared with it")
        fake.withheld = 10 ** 6
        fake.drop()
        return fake, loop

    def test_an_order_sent_that_ibkr_has_neither_acknowledged_nor_ended_is_an_order_due(self):
        # Clarification 1: "the adapter sent an order that is not yet
        # acknowledged or terminal" is an order due, so three tries then a
        # stop for a person, never the wait.
        fake, loop = self.sent_then_reconnected_incomplete(on_place=None)
        with self.assertRaises(ReconcileIncomplete) as caught:
            self.settle(loop, steps=200)
        self.assertIn("order is due", str(caught.exception))
        self.assertIn("tw-paper-1", str(caught.exception))
        self.assertEqual(len(fake.placed), 1, "never sent again")
        self.assertIsNone(self.episode(), "a stop clears the episode")

    def test_an_order_sent_whose_terminal_report_is_recorded_is_not_an_order_due(self):
        fake, loop = self.sent_then_reconnected_incomplete(on_place="reject")
        self.assertIn(LIFECYCLE_TYPE, [e["type"] for e in self.engine.inputs()], "IBKR's refusal is recorded")
        self.settle(loop, steps=200)
        self.assertFalse(loop.ready())
        self.assertEqual(self.episode()["order_due"], "", "the read waits")
        self.assertEqual(len(fake.placed), 1)

    def test_an_order_sent_and_acknowledged_by_ibkr_is_due_while_working_and_after_it_is_no_longer_shown(self):
        # An acknowledgement alone never accounts for a sent order: while
        # IBKR shows it working it is due under the clarification's first
        # condition, and once IBKR no longer shows it, with no terminal report
        # recorded, its end cannot be told, so it is still due.
        fake, loop = self.sent_then_reconnected_incomplete(on_place="accept")
        with self.assertRaises(ReconcileIncomplete) as caught:
            self.settle(loop, steps=200)
        self.assertIn("working or pending", str(caught.exception))
        recorded = [e["payload"]["status"] for e in self.engine.inputs(LIFECYCLE_TYPE)]
        self.assertEqual(recorded, ["submitted"], "IBKR's acknowledgement is recorded")
        clean = SimpleNamespace(unread=frozenset(), open_orders=[])
        none_open = SimpleNamespace(open_orders=[], executions=[])
        self.assertIn("tw-paper-1", loop._order_due(clean, none_open),
                      "acknowledged, IBKR shows it nowhere and no terminal report is recorded: due")

    def repeat_in_outbox(self, loop):
        """Write a saved outbox whose one entry states client_order_id twice in an open-order row; its bytes."""
        entry = {"id": "daily", "event_type": "broker.snapshot", "schema_version": 3, "event_time": SESSION_CLOSED,
                 "payload": {"open_orders": [{"client_order_id": "tw-B"}]}}
        text = json.dumps([entry]).replace('"client_order_id": "tw-B"',
                                           '"client_order_id": "tw-A", "client_order_id": "tw-B"')
        Path(loop.outbox.path).write_text(text, encoding="utf-8")
        return Path(loop.outbox.path).read_bytes()

    def test_saved_evidence_stating_a_name_twice_counts_as_an_order_due(self):
        # Anything the adapter cannot tell counts as due (ADR 0025
        # clarification 1): a repeat in the outbox or a settlement is
        # unreadable, never read as its last value.
        fake, loop = self.sent_then_reconnected_incomplete(on_place="reject")
        clean = SimpleNamespace(unread=frozenset(), open_orders=[])
        none_open = SimpleNamespace(open_orders=[], executions=[])
        self.assertEqual(loop._order_due(clean, none_open), "")
        before = self.repeat_in_outbox(loop)
        self.assertIn("could not be read (OutboxInvalid)", loop._order_due(clean, none_open))
        self.assertEqual(Path(loop.outbox.path).read_bytes(), before)
        os.remove(loop.outbox.path)
        settled = {"input": {"id": "session:9"}, "refused": "run ended", "reason": "a fresh run", "run": "run-0",
                   "unsent": [], "outbox": [], "at": SESSION_CLOSED, "session_date": "2026-10-16"}
        line = json.dumps(settled).replace('"id": "session:9"', '"id": "session:8", "id": "session:9"')
        Path(loop.pending.run_ended_path).write_text(line + "\n", encoding="utf-8")
        self.assertIn("could not be read (HandoverRecordInvalid)", loop._order_due(clean, none_open))

    def test_the_waiting_page_names_an_outbox_stating_a_name_twice_as_unreadable(self):
        loop = self.loop()
        before = self.repeat_in_outbox(loop)
        self.assertEqual(loop._waiting_deliveries()[-1:], ["the outbox (unreadable)"])
        self.assertEqual(Path(loop.outbox.path).read_bytes(), before)

    def test_recording_an_input_behind_an_outbox_stating_a_name_twice_stops_and_keeps_it(self):
        # The outbox is read under the lock before it is written, so the
        # evidence is never rewritten from collapsed values (fail closed).
        loop = self.loop()
        before = self.repeat_in_outbox(loop)
        with self.assertRaises(OutboxInvalid) as caught:
            self.session_closed(loop)
        self.assertIn('states the field "client_order_id" twice in one object', str(caught.exception))
        self.assertEqual(Path(loop.outbox.path).read_bytes(), before)

    def test_a_repeat_written_mid_run_ends_the_run_at_the_next_send_and_sends_nothing(self):
        loop = self.loop()
        loop.start()
        before = self.repeat_in_outbox(loop)
        received = list(self.engine.inputs())
        with self.assertRaises(OutboxInvalid):
            self.settle(loop)
        self.assertEqual(self.engine.inputs(), received)
        self.assertEqual(Path(loop.outbox.path).read_bytes(), before)

    def repeat_saved_id(self, path):
        file = Path(path)
        original = file.read_bytes()
        self.assertIn(b'"id":', original)
        edited = original.replace(b'"id":', b'"id":"other","id":', 1)
        file.write_bytes(edited)
        return edited

    def assert_repeat_blocks_replay(self, loop, edited):
        self.assertEqual(Path(loop.outbox.path).read_bytes(), edited)
        self.assertEqual(loop.pending.load(), self.engine.received[-1])
        self.assertEqual(loop.pending.load()["id"], "session:1")
        loop.close()
        before = saved_evidence(loop.pending, loop.outbox)
        received, placed = list(self.engine.received), list(self.fake.placed)
        restarted = self.loop()
        with self.assertRaisesRegex(OutboxInvalid, "developer intervention required") as stopped:
            restarted.start()
        self.assertIn("tw-paper-1", str(stopped.exception))
        self.assertEqual(self.engine.received, received)
        self.assertEqual(self.fake.placed, placed)
        self.assertEqual(saved_evidence(loop.pending, loop.outbox), before)

    def test_a_repeat_at_hand_over_keeps_sent_and_pending_when_the_strike_fails(self):
        loop = self.loop()
        loop.start()
        self.session_closed(loop)
        edited = []
        self.fake.on_place = lambda *_: edited.append(self.repeat_saved_id(loop.outbox.path))
        with self.assertRaisesRegex(OutboxInvalid, 'states the field "id" twice'):
            loop.step()
        self.assertEqual(len(self.fake.placed), 1)
        self.assertEqual(loop.pending.handovers(), {"tw-paper-1": relay_module.SENT})
        self.assertEqual(loop.pending.decisions(), [])
        self.assert_repeat_blocks_replay(loop, edited[0])

    def repeat_before_retirement_read(self, found):
        loop = self.loop()
        loop.start()
        self.session_closed(loop)
        if found:
            loop.pending.mark("tw-paper-1", relay_module.NEVER_SENT)
        edited = []

        def broker_orders():
            edited.append(self.repeat_saved_id(loop.outbox.path))
            orders = [SimpleNamespace(client_order_id="tw-paper-1")] if found else []
            return SimpleNamespace(open_orders=orders, executions=[])

        with mock.patch.object(loop.relay, "_broker_orders", broker_orders):
            with self.assertRaisesRegex(OutboxInvalid, 'states the field "id" twice'):
                loop.step()
        self.assertEqual(self.fake.placed, [])
        self.assert_repeat_blocks_replay(loop, edited[0])
        return loop.pending

    def test_a_repeat_while_finishing_retirement_stops_before_a_mark_or_send(self):
        pending = self.repeat_before_retirement_read(found=False)
        self.assertEqual(pending.handovers(), {})
        self.assertEqual(pending.decisions(), [])

    def test_a_repeat_before_striking_retirements_keeps_the_broker_evidence(self):
        pending = self.repeat_before_retirement_read(found=True)
        self.assertEqual(pending.handovers(), {"tw-paper-1": relay_module.AT_BROKER})
        self.assertEqual([(d["client_order_id"], d["decision"], d["input_id"]) for d in pending.decisions()],
                         [("tw-paper-1", relay_module.DECIDE_AT_BROKER, "session:1")])

    def test_an_order_ibkr_acknowledged_that_it_no_longer_shows_with_no_terminal_report_is_an_order_due(self):
        # An acknowledged order gone from IBKR's open-order list and account
        # read, with no terminal report recorded, is one whose end the
        # adapter cannot tell: anything it cannot tell counts as due.
        fake, loop = self.sent_then_reconnected_incomplete(on_place="accept")
        recorded = [e["payload"]["status"] for e in self.engine.inputs(LIFECYCLE_TYPE)]
        self.assertEqual(recorded, ["submitted"], "IBKR's acknowledgement is recorded")
        fake.open_orders = []
        with self.assertRaises(ReconcileIncomplete) as caught:
            self.settle(loop, steps=200)
        self.assertIn("order is due", str(caught.exception))
        self.assertIn("tw-paper-1", str(caught.exception))
        self.assertNotIn("working or pending", str(caught.exception))
        self.assertEqual(len(fake.placed), 1, "never sent again")
        self.assertIsNone(self.episode(), "a stop clears the episode")

    def accept_and_fill(self, fake, short):
        """An on_place that accepts the order, then fills all of its quantity but short shares."""
        def on_place(order_id, contract_, order_):
            fake.accept(order_id, contract_, order_)
            done = Decimal(str(order_.totalQuantity)) - short
            self.assertGreater(done, 0)
            fake.fill(order_id, shares=str(done), price=401.25, exec_id="0001f4e8.paper.01.01", cum_qty=str(done))
        return on_place

    def test_an_order_sent_whose_fills_of_its_whole_quantity_are_recorded_is_not_an_order_due(self):
        fake, loop = self.incomplete_loop(withheld=None)
        fake.on_place = self.accept_and_fill(fake, 0)
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.assertIn(FILL_TYPE, [e["type"] for e in self.engine.inputs()], "the fill is recorded")
        fake.withheld = 10 ** 6
        fake.drop()
        self.settle(loop, steps=200)
        self.assertFalse(loop.ready())
        self.assertEqual(self.episode()["order_due"], "", "the read waits")

    def test_an_order_sent_partly_filled_that_ibkr_no_longer_shows_is_an_order_due(self):
        fake, loop = self.incomplete_loop(withheld=None)
        fake.on_place = self.accept_and_fill(fake, 1)
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.assertIn(FILL_TYPE, [e["type"] for e in self.engine.inputs()], "the part fill is recorded")
        fake.open_orders = []
        fake.withheld = 10 ** 6
        fake.drop()
        with self.assertRaises(ReconcileIncomplete) as caught:
            self.settle(loop, steps=200)
        self.assertIn("tw-paper-1", str(caught.exception))

    def filled_with_no_lifecycle_record(self):
        """IBKR reports the order Filled at once (no lifecycle record: orders.STATUS_LIFECYCLE) and fills all of
        it; the link then drops and every later read leaves positions unread."""
        fake, loop = self.incomplete_loop(withheld=None)

        def on_place(order_id, contract_, order_):
            fake.accept(order_id, contract_, order_, status="Filled")
            whole = str(order_.totalQuantity)
            fake.fill(order_id, shares=whole, price=401.25, exec_id="0001f4e8.paper.01.01", cum_qty=whole)
        fake.on_place = on_place
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        recorded = [e["type"] for e in self.engine.inputs()]
        self.assertIn(FILL_TYPE, recorded, "the whole fill is recorded")
        self.assertNotIn(LIFECYCLE_TYPE, recorded, "no lifecycle report is recorded")
        fake.withheld = 10 ** 6
        fake.drop()
        return fake, loop

    def test_an_order_sent_whose_whole_fill_is_recorded_with_no_lifecycle_report_is_not_an_order_due(self):
        # ADR 0025, amended 2026-12-14, clarification 1: an order whose fills
        # of its whole quantity are recorded has ended. Its quantity is the
        # one its committed release names (relay.released_quantity).
        fake, loop = self.filled_with_no_lifecycle_record()
        self.settle(loop, steps=200)
        self.assertFalse(loop.ready())
        self.assertEqual(self.episode()["order_due"], "", "the read waits")
        self.assertEqual(len(fake.placed), 1)

    def test_an_order_whose_release_quantity_cannot_be_read_is_never_taken_as_filled(self):
        fake, loop = self.filled_with_no_lifecycle_record()
        clean = SimpleNamespace(unread=frozenset(), open_orders=[])
        none_open = SimpleNamespace(open_orders=[], executions=[])
        self.assertEqual(loop._order_due(clean, none_open), "", "read as committed: filled, not due")
        real = loop_module.read_engine_log

        def unreadable_quantity(path):
            log = real(path)
            released = tuple(r._replace(payload=dict(r.payload, quantity="three")) for r in log.released)
            return log._replace(released=released)
        with mock.patch.object(loop_module, "read_engine_log", unreadable_quantity):
            self.assertIn("tw-paper-1", loop._order_due(clean, none_open), "unreadable: never filled (fail closed)")

    def test_two_releases_of_one_order_that_disagree_on_its_quantity_are_never_taken_as_filled(self):
        # ADR 0025, amended 2026-12-14, clarification 1: anything the adapter
        # cannot tell counts as due. Two committed releases of one order that
        # name different quantities leave its whole quantity unknown, so the
        # whole fill of either never accounts for it, whichever comes last.
        fake, loop = self.filled_with_no_lifecycle_record()
        clean = SimpleNamespace(unread=frozenset(), open_orders=[])
        none_open = SimpleNamespace(open_orders=[], executions=[])
        self.assertEqual(loop._order_due(clean, none_open), "", "one release, its whole fill recorded: not due")
        real = loop_module.read_engine_log

        def disagreeing(other_first):
            def read(path):
                log = real(path)
                other = tuple(r._replace(payload=dict(r.payload, quantity=r.payload["quantity"] * 2))
                              for r in log.released)
                return log._replace(released=other + log.released if other_first else log.released + other)
            return read
        for other_first in (True, False):
            with self.subTest(other_first=other_first), \
                    mock.patch.object(loop_module, "read_engine_log", disagreeing(other_first)):
                self.assertIn("tw-paper-1", loop._order_due(clean, none_open),
                              "disagreeing releases: never filled, the order stays due (fail closed)")

    def ibkr_execution(self, loop, cum_qty):
        """An execution of the sent order under this client in IBKR's settled lists, cumulative quantity cum_qty."""
        return ExecutionReport(
            account_id=ACCOUNT, exec_id="0001f4e8.paper.01.01", client_id=loop.config.client_id, broker_order_id=1,
            perm_id=4343, client_order_id="tw-paper-1", con_id=756733, symbol="SPY", side="BOT", shares=cum_qty,
            price=Decimal("401.25"), cum_qty=cum_qty, avg_price=Decimal("401.25"), time="20261016 15:59:00 US/Eastern",
            occurred_at=datetime(2026, 10, 16, 19, 59, tzinfo=timezone.utc))

    def test_an_order_whose_whole_quantity_ibkr_reports_executed_is_not_due_and_a_part_execution_is(self):
        # ADR 0025, amended 2026-12-14, clarification 1: an execution under
        # this client in IBKR's settled lists accounts for a sent order only
        # when its cumulative quantity is the whole quantity its release names.
        fake, loop = self.sent_then_reconnected_incomplete(on_place="accept")
        recorded = [e["type"] for e in self.engine.inputs()]
        self.assertNotIn(FILL_TYPE, recorded, "no fill is recorded: only IBKR's executions can show it ended")
        whole = Decimal(str(fake.placed[0][2].totalQuantity))
        clean = SimpleNamespace(unread=frozenset(), open_orders=[])
        due = loop._order_due(clean, SimpleNamespace(open_orders=[], executions=[]))
        self.assertIn("tw-paper-1", due, "no execution, no terminal report: due")
        executed = SimpleNamespace(open_orders=[], executions=[self.ibkr_execution(loop, whole)])
        self.assertEqual(loop._order_due(clean, executed), "", "IBKR executed its whole quantity: not due")
        part = SimpleNamespace(open_orders=[], executions=[self.ibkr_execution(loop, whole - 1)])
        self.assertIn("tw-paper-1", loop._order_due(clean, part), "IBKR executed part of it: due")
        other = SimpleNamespace(open_orders=[], executions=[
            self.ibkr_execution(loop, whole)._replace(client_id=loop.config.client_id + 1)])
        self.assertIn("tw-paper-1", loop._order_due(clean, other), "another client's execution: due")

    def test_a_sent_or_at_broker_mark_with_no_terminal_record_is_an_order_due(self):
        # The hand-over record's SENT and AT_BROKER marks name sent orders the
        # chain's logs may not (ADR 0025, amended 2026-12-14, clarification 1).
        fake, loop = self.incomplete_loop(withheld=0)
        loop.start()
        clean = SimpleNamespace(unread=frozenset(), open_orders=[])
        none_open = SimpleNamespace(open_orders=[], executions=[])
        self.assertEqual(loop._order_due(clean, none_open), "")
        for cid, mark in (("tw-synthetic-7", relay_module.SENT), ("tw-synthetic-8", relay_module.AT_BROKER)):
            PendingInput(self.pending).mark(cid, mark)
            self.assertIn(cid, loop._order_due(clean, none_open))

    def test_a_sent_mark_left_from_an_earlier_session_with_its_terminal_recorded_is_not_an_order_due(self):
        # A stop between clearing an input and its hand-over record leaves
        # the SENT mark (PendingInput.clear). On a later session's restart,
        # the order's recorded terminal report accounts for it: the read
        # waits, and the report is never recorded again.
        fake, loop = self.sent_then_reconnected_incomplete(on_place="reject")
        loop.close()
        PendingInput(self.pending).mark("tw-paper-1", relay_module.SENT)
        before = self.engine.inputs()
        self.received += timedelta(days=1)
        fake2, loop2 = self.incomplete_loop(withheld=10 ** 6, today=lambda: self.received.date())
        loop2.start()
        self.settle(loop2, steps=200)
        self.assertFalse(loop2.ready())
        self.assertEqual(self.episode()["order_due"], "")
        self.assertEqual(self.engine.inputs(), before, "the terminal report is not recorded twice")
        self.assertEqual(fake2.placed, [])

    def test_anything_unreadable_or_unknown_is_an_order_due(self):
        fake, loop = self.incomplete_loop(withheld=0)
        loop.start()
        clean = SimpleNamespace(unread=frozenset(), open_orders=[])
        none_open = SimpleNamespace(open_orders=[], executions=[])
        self.assertEqual(loop._order_due(clean, none_open), "", "nothing due: positions missing alone are not due")
        with mock.patch.object(loop.pending, "settled_orders", side_effect=HandoverRecordInvalid("damaged")):
            self.assertIn("sent orders and their reports could not be read", loop._order_due(clean, none_open))
        with mock.patch.object(loop.pending, "handovers", side_effect=HandoverRecordInvalid("damaged")):
            self.assertIn("hand-over record could not be read", loop._order_due(clean, none_open))
        with mock.patch.object(loop.pending, "load", side_effect=ValueError("partial")):
            self.assertIn("awaiting its reply could not be read", loop._order_due(clean, none_open))
        self.assertIn("were not read", loop._order_due(SimpleNamespace(unread=frozenset({"open-orders"}),
                                                                       open_orders=[]), none_open))
        self.assertIn("no open-order list", loop._order_due(clean, None))
        self.assertIn("last open-order list", loop._order_due(clean, SimpleNamespace(open_orders=[object()])))

    def test_a_waiting_delivery_is_not_an_order_due_and_is_named_in_the_record(self):
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        loop.submit("market.session.closed", 1, CLOSE_PAYLOAD, SESSION_CLOSED, input_id="ibkr:wait:1")
        loop.start()
        loop.step()
        self.assertFalse(loop.ready())
        self.assertEqual(self.episode()["deliveries_waiting"], ["ibkr:wait:1"])
        self.assertEqual(fake.placed, [])
        self.assertEqual(self.engine.inputs(), [])

    def test_any_stop_for_a_person_during_an_episode_clears_its_record(self):
        # Clarification 4: a later start never resumes an episode that has paged.
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        loop.start()
        self.assertIsNotNone(self.episode())
        with mock.patch.object(loop, "_wait_behind_incomplete_read", return_value=False), \
                mock.patch.object(loop, "_reconcile_link", side_effect=ReconcileMismatch("unexplained order")), \
                self.assertRaises(ReconcileMismatch):
            loop.reconcile()
        self.assertIsNone(self.episode())

    def test_an_open_order_list_that_never_settles_during_an_episode_clears_its_record(self):
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        loop.start()
        with mock.patch.object(loop, "_wait_behind_incomplete_read", return_value=False), \
                mock.patch.object(loop, "_reconcile_link", side_effect=ReconcileIncomplete("unsettled")), \
                mock.patch.object(loop.conn, "wait_for_nightly_restart", return_value=False), \
                self.assertRaises(ReconcileIncomplete):
            loop.reconcile()
        self.assertIsNone(self.episode())

    def test_the_episode_survives_a_restart_with_its_start_and_count(self):
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        loop.start()
        first = self.episode()
        self.assertEqual(first["attempts"], 1)
        loop.close()
        self.clock.now += 600
        fake2, loop2 = self.incomplete_loop(withheld=10 ** 6)
        loop2.start()
        record = self.episode()
        self.assertEqual(record["started"], first["started"], "a restart does not reset the 60-minute clock")
        self.assertEqual(record["attempts"], 2, "the restart's read is counted once")

    def test_an_unreadable_episode_record_starts_one_whose_start_is_unknown(self):
        Path(self.pending + ".incomplete-read").write_text("{part")
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        loop.start()
        self.assertFalse(self.episode()["start_known"])

    def test_the_adapter_has_no_page_path_of_its_own(self):
        # The reporter delivers every alert (ADR 0019, "Alerting"); the record is the hand-off.
        with self.assertLogs("ibkr", level="INFO") as logs:
            fake, loop = self.incomplete_loop(withheld=10 ** 6)
            loop.submit("market.session.closed", 1, CLOSE_PAYLOAD, SESSION_CLOSED,
                        input_id="ibkr:wait:1")
            loop.start()
        self.assertFalse([line for line in logs.output if "ibkr page" in line], logs.output)
        self.assertFalse(hasattr(loop, "_page"))

    def test_the_server_clock_fixture_follows_the_tests_own_moves_of_ibkr_time(self):
        # The fixture answers on the adapter's own wall clock, so a test that
        # moves that clock moves IBKR's with it, and one that sets IBKR's
        # time itself keeps it: the fixture never undoes a test's move.
        answers = []
        loop = self.loop()
        loop.start()
        self.fake.callbacks = type("Answers", (), {"current_time": lambda _, t: answers.append(t)})()
        later = self.received = RECEIVED + timedelta(days=1)
        self.fake.req_current_time()
        self.fake.server_time = int((later + timedelta(days=1)).timestamp())
        self.fake.req_current_time()
        self.assertEqual(answers, [int(later.timestamp()), int((later + timedelta(days=1)).timestamp())])

    def test_session_date_follows_the_injected_clock_when_today_is_not_given(self):
        # One clock drives the loop, its sender and its relay: given only now, the session is now's New York date.
        self.received = datetime(2026, 3, 2, 3, 30, tzinfo=timezone.utc)  # 22:30 on 1 March in New York
        clock = self.clock = Clock()
        loop = AdapterLoop(config(mode="paper", paper_sending_enabled=True, commission_wait=COMMISSION_WAIT),
                           self.fake, self.engine, self.pending, self.engine_log, now=lambda: self.received,
                           sleep=lambda seconds: None, monotonic=clock, poll=0, new_id=Ids(), engine_config=UNCHECKED)
        self.addCleanup(loop.close)
        loop.start()
        self.assertEqual(loop._session(), date(2026, 3, 1))
        self.assertEqual(loop.relay._today(), date(2026, 3, 1))
        self.assertEqual(loop.relay._sender._today(), date(2026, 3, 1))
        self.received = datetime(2026, 3, 2, 5, 30, tzinfo=timezone.utc)  # past midnight in New York
        self.assertEqual(loop._session(), date(2026, 3, 2))
        self.assertEqual(loop.relay._today(), date(2026, 3, 2))
        self.assertEqual(loop.relay._sender._today(), date(2026, 3, 2))

    def test_the_relay_dates_a_reports_releases_by_the_engines_log(self):
        # ADR 0026, amended 2026-12-05 (release-dating note of 2026-12-11): the orders an
        # order report releases are dated by the session of the order it
        # ends, which the relay reads from this run's durable log.
        self.received = datetime(2026, 3, 2, 15, 0, tzinfo=timezone.utc)
        loop = AdapterLoop(config(mode="paper", paper_sending_enabled=True, commission_wait=COMMISSION_WAIT),
                           self.fake, self.engine, self.pending, self.engine_log, now=lambda: self.received,
                           sleep=lambda seconds: None, monotonic=Clock(), poll=0, new_id=Ids(), engine_config=UNCHECKED)
        self.addCleanup(loop.close)
        loop.start()
        released_session = loop.relay._released_session
        self.assertIsInstance(released_session, relay_module.ReleasedSessions)
        self.assertEqual(released_session._path, self.engine_log)

    def test_an_engine_configuration_is_required(self):
        # No default sends unchecked (AGENTS.md rule 5): the loop is told the
        # file, None (refuse every order) or UNCHECKED by name.
        with self.assertRaises(TypeError):
            AdapterLoop(config(mode="paper", paper_sending_enabled=True, commission_wait=COMMISSION_WAIT),
                        self.fake, self.engine, self.pending, self.engine_log, now=lambda: self.received,
                        sleep=lambda seconds: None, monotonic=Clock(), poll=0, new_id=Ids())

    def test_an_engine_configuration_that_cannot_be_used_stops_the_start(self):
        # ADR 0026, note of 2026-12-12, items 2 and 5: checked at start-up
        # against the run's journalled hash, once the engine listens, so a
        # missing or wrong file stops the adapter before any order is due,
        # not at the first order hours later.
        from limits import ConfigurationUnusable
        missing = os.path.join(os.path.dirname(self.pending), "no-such.config")
        for engine_config in (None, missing):
            with self.subTest(engine_config=engine_config):
                loop = AdapterLoop(config(mode="paper", paper_sending_enabled=True, commission_wait=COMMISSION_WAIT),
                                   self.fake, self.engine, self.pending, self.engine_log, now=lambda: self.received,
                                   sleep=lambda seconds: None, monotonic=Clock(), poll=0, new_id=Ids(),
                                   engine_config=engine_config)
                self.addCleanup(loop.close)
                with self.assertRaises(ConfigurationUnusable):
                    loop.start()
                loop.close()

    def test_incomplete_broker_orders_in_nightly_window_wait_and_reread(self):
        self.received = datetime(2026, 11, 18, 4, 55, tzinfo=timezone.utc)
        self.fake.end_open_orders = False
        loop = self.loop()
        start = self.clock.now
        loop._now = lambda: self.received + timedelta(seconds=self.clock.now - start)
        waits = []

        def sleep(seconds):
            waits.append(seconds)
            self.assertFalse(loop.ready())
            self.assertFalse(self.fake.connected)
            self.assertEqual(self.fake.placed, [])
            self.assertEqual(self.engine.inputs(), [])
            self.clock.now += seconds
            self.fake.end_open_orders = True
        loop._sleep = sleep
        loop.start()
        self.assertTrue(loop.ready())
        self.assertEqual(len(waits), 1)
        self.assertGreater(waits[0], 3800)
        self.assertEqual(len(self.fake.called("connect")), 2)
        self.assertEqual(loop._reconcile_cutoffs, 0)
        self.assertEqual(loop._reconciliation_unread, 0)

    def test_incomplete_open_orders_outside_nightly_window_reconnect_and_stop_after_three_reads_in_a_row(self):
        self.received = datetime(2026, 11, 18, 6, 0, tzinfo=timezone.utc)
        self.fake.end_open_orders = False
        loop = self.loop()
        with self.assertRaises(ReconcileIncomplete) as raised:
            loop.start()
        self.assertIn("missing open-orders", str(raised.exception))
        self.assertFalse(loop.ready())
        self.assertEqual(len(self.fake.called("connect")), RECONCILE_CUTOFFS,
                         "an unended open-order list carries no request number, so each re-read is on a new link")
        self.assertEqual(self.fake.placed, [])

    def test_incomplete_executions_in_nightly_window_wait_and_reread(self):
        self.received = datetime(2026, 11, 18, 4, 55, tzinfo=timezone.utc)
        self.fake.end_executions = False
        self.assertTrue(self.fake.end_open_orders)
        loop = self.loop()
        start = self.clock.now
        loop._now = lambda: self.received + timedelta(seconds=self.clock.now - start)
        waits = []

        def sleep(seconds):
            waits.append(seconds)
            self.assertFalse(loop.ready())
            self.assertFalse(self.fake.connected)
            self.assertEqual(self.fake.placed, [])
            self.assertEqual(self.engine.inputs(), [])
            self.assertEqual(len(self.fake.called("req_executions")), 1)
            self.clock.now += seconds
            self.assertEqual(loop.conn.now_utc(), datetime(2026, 11, 18, 6, 0, tzinfo=timezone.utc))
            self.fake.end_executions = True
        loop._sleep = sleep
        loop.start()
        self.assertTrue(loop.ready())
        self.assertEqual(len(waits), 1)
        self.assertGreater(waits[0], 3800)
        self.assertEqual(len(self.fake.called("connect")), 2)
        self.assertGreater(len(self.fake.called("req_executions")), 1)
        self.assertEqual(self.fake.placed, [])

    def test_incomplete_executions_outside_nightly_window_stop_after_three_reads_in_a_row(self):
        self.received = datetime(2026, 11, 18, 6, 0, tzinfo=timezone.utc)
        self.fake.end_executions = False
        self.assertTrue(self.fake.end_open_orders)
        loop = self.loop()
        with self.assertRaises(ReconcileIncomplete) as raised:
            loop.start()
        self.assertIn("missing executions", str(raised.exception))
        self.assertIn("{} reconciles in a row".format(RECONCILE_CUTOFFS), str(raised.exception))
        self.assertTrue(self.fake.connected, "a request-numbered executions read is read again on the same link")
        self.assertFalse(loop.ready())
        self.assertEqual(len(self.fake.called("connect")), 1)
        self.assertEqual(len(self.fake.called("req_executions")), RECONCILE_CUTOFFS)
        self.assertEqual(self.fake.placed, [])
        self.assertEqual(self.engine.inputs(), [])

    def test_executions_end_withheld_once_after_a_reconnect_is_read_again_and_the_adapter_keeps_running(self):
        fake = WithholdsExecutionsEndAfterAReconnect(withheld=1)
        fake.summary = list(SUMMARY)
        fake.on_place = fake.accept
        loop = self.loop(fake)
        loop.start()
        self.assertTrue(loop.ready())

        def place(order_id, contract_, order_):
            self.assertTrue(fake.ended_on_session, "an order went out before a complete read of IBKR's executions")
            fake.accept(order_id, contract_, order_)
        fake.on_place = place
        self.session_closed(loop)
        fake.drop()
        self.settle(loop)
        self.assertTrue(loop.ready(), "the reconnect's re-read completed and the link is reconciled")
        self.assertEqual(fake.withheld, 0)
        self.assertEqual(len(fake.called("connect")), 2)
        self.assertEqual(loop._reconcile_cutoffs, 0)
        self.assertEqual(len(fake.placed), 1, "the order due goes out once, after the complete read")

    def test_executions_end_withheld_three_times_after_a_reconnect_stops_the_adapter_with_nothing_sent(self):
        fake = WithholdsExecutionsEndAfterAReconnect(withheld=RECONCILE_CUTOFFS)
        fake.summary = list(SUMMARY)
        loop = self.loop(fake)
        loop.start()
        self.assertTrue(loop.ready())
        self.session_closed(loop)
        fake.drop()
        with self.assertRaises(ReconcileIncomplete) as raised:
            self.settle(loop)
        self.assertIn("missing executions", str(raised.exception))
        self.assertEqual(fake.withheld, 0)
        self.assertFalse(loop.ready())
        self.assertEqual(fake.placed, [])
        self.assertNotIn("market.session.closed", [e["type"] for e in self.engine.inputs()])

    def test_broker_order_mismatch_in_nightly_window_stops(self):
        self.received = datetime(2026, 11, 18, 4, 55, tzinfo=timezone.utc)
        self.fake.open_orders = [self.manual_order()]
        loop = self.loop()
        with self.assertRaises(ReconcileMismatch):
            loop.start()
        self.assertFalse(loop.ready())
        self.assertEqual(len(self.fake.called("connect")), 1)
        self.assertEqual(self.fake.placed, [])

    def test_incomplete_start_reconcile_waits_for_nightly_end_without_adopting_missing_cash(self):
        self.received = datetime(2026, 11, 18, 4, 55, tzinfo=timezone.utc)
        self.fake.summary = []
        loop = self.loop()
        start = self.clock.now
        loop._now = lambda: self.received + timedelta(seconds=self.clock.now - start)
        waits = []

        def sleep(seconds):
            waits.append(seconds)
            self.assertFalse(loop.ready())
            self.assertFalse(loop.outbox.load())
            self.clock.now += seconds
            self.fake.summary = list(SUMMARY)
        loop._sleep = sleep
        loop.start()
        self.assertTrue(loop.ready())
        self.assertEqual(waits, [3900.0])
        self.assertEqual(len(self.fake.called("connect")), 2)

    def test_reconcile_cutoffs_in_nightly_window_wait_and_reset_the_cutoff_budget(self):
        fake = NeverQuietAfterARead()
        fake.summary = list(SUMMARY)
        loop = self.loop(fake)
        self.never_quiet(fake, 1)
        fake.never_pauses = True
        self.received = datetime(2026, 11, 18, 4, 55, tzinfo=timezone.utc)
        start = self.clock.now
        loop._now = lambda: self.received + timedelta(seconds=self.clock.now - start)
        waits = []

        def sleep(seconds):
            waits.append(seconds)
            self.assertFalse(loop.ready())
            self.clock.now += seconds
            fake.never_pauses = False
        loop._sleep = sleep
        loop.start()
        self.assertTrue(loop.ready())
        self.assertEqual(len(waits), 1)
        self.assertGreater(waits[0], 3800)
        self.assertEqual(loop._reconcile_cutoffs, 0)
        self.assertEqual(len(fake.called("connect")), RECONCILE_CUTOFFS + 1)

    def test_incomplete_owed_reconciliation_in_nightly_window_waits_and_reconnects(self):
        loop = self.loop()
        loop.start()
        self.received = datetime(2026, 11, 18, 4, 55, tzinfo=timezone.utc)
        start = self.clock.now
        loop.conn._wall_clock = lambda: self.received + timedelta(seconds=self.clock.now - start)
        loop._reconciliation_due = True
        self.fake.summary = []
        loop._reconciliation_unread = 2
        self.session_closed(loop)
        waits = []

        def sleep(seconds):
            if seconds < 60:
                self.clock.now += seconds
                return
            waits.append(seconds)
            self.assertFalse(loop.ready())
            self.assertEqual(len(loop.outbox.load()), 1)
            self.clock.now += seconds
            self.fake.summary = list(SUMMARY)
        loop.conn._sleep = sleep
        loop.step()
        self.assertEqual(len(waits), 1)
        self.assertGreater(waits[0], 3890)
        self.assertFalse(loop.ready())
        self.assertEqual(loop._reconciliation_unread, 0)
        self.assertEqual(len(loop.outbox.load()), 1)
        self.assertEqual(self.engine.inputs(), [])
        loop.outbox.strike(loop.outbox.load()[0]["id"])
        loop.step()
        self.assertTrue(loop.ready())
        self.assertFalse(loop._reconciliation_due)
        self.assertEqual(self.fake.placed, [])

    def settle(self, loop, steps=60):
        for _ in range(steps):
            loop.step()

    def session_closed(self, loop):
        loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]},
                    SESSION_CLOSED, input_id="session:1")

    def fills(self, fake):
        fake.fill(7, shares="4", price=401.25, exec_id="0001f4e8.paper.01.01", cum_qty="4", commission="1.00",
                  time="20261017 09:30:01 US/Eastern")
        fake.fill(7, shares="5", price=401.3, exec_id="0001f4e8.paper.02.01", cum_qty="9", commission="0.35",
                  time="20261017 09:30:04 US/Eastern")

    def test_mark_only_pick_contract_reaches_paper_gateway(self):
        from decimal import Decimal
        picked = released_order()
        picked["payload"].update(instrument_id="XYZ", quantity=12345, quantity_scale=10000)
        picked["schema_version"] = 4  # internal/event OrderReleasedFractionalVersion
        self.engine.decisions["session:1"] = [picked]
        loop = self.loop(account_snapshot_version=6)
        self.fake.quantity_scale = 10000
        loop.start()
        loop.submit("market.mark.recorded", 3,
                    dict(instrument_id="XYZ", price=12, as_of=SESSION_CLOSED, source="test",
                         contract=dict(con_id=101, exchange="SMART", primary_exchange="NASDAQ", currency="USD")),
                    SESSION_CLOSED, input_id="pick-mark")
        self.settle(loop)
        self.session_closed(loop)
        self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1)
        _, contract, order = self.fake.placed[0]
        self.assertEqual(contract.conId, 101)
        self.assertEqual(order.totalQuantity, Decimal("1.2345"))

    def test_one_released_order_is_sent_once_and_its_status_and_fills_reach_the_engine(self):
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.fills(self.fake)
        self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1)
        order_id, contract, order = self.fake.placed[0]
        self.assertEqual((order_id, contract.conId, order.orderRef, order.orderType, order.tif, order.account),
                         (7, 756733, "tw-paper-1", "LMT", "DAY", ACCOUNT))
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         ["market.session.closed", LIFECYCLE_TYPE, FILL_TYPE, FILL_TYPE])
        self.assertEqual([e["payload"]["fill_id"] for e in self.engine.inputs(FILL_TYPE)],
                         ["0001f4e8.paper.01.01", "0001f4e8.paper.02.01"])
        # The records are the ones the engine's own test reads (internal/event).
        expected = json.loads((TESTDATA / "paper_reports.json").read_text())
        self.assertEqual([{"event_type": e["type"], "schema_version": e["schema_version"], "payload": e["payload"]}
                          for e in self.engine.inputs()[1:]], expected)
        self.assertIsNone(PendingInput(self.pending).load())
        self.assertEqual(loop.outbox.load(), [])

    def test_every_input_carries_the_runs_identity_the_next_sequence_and_the_adapters_name(self):
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        envelopes = self.engine.inputs()
        # The engine's configuration is its log's first input (sequence 1).
        self.assertEqual([e["sequence"] for e in envelopes], [2, 3])
        for e in envelopes:
            self.assertEqual((e["configuration_hash"], e["strategy_version"], e["source"], e["envelope_version"]),
                             (CONFIGURATION_HASH, STRATEGY_VERSION, SOURCE, 1))
        lifecycle = envelopes[1]
        self.assertEqual(lifecycle["event_time"], lifecycle["payload"]["occurred_at"])
        self.assertEqual(lifecycle["recorded_at"], "2026-10-17T13:30:00Z")
        self.assertEqual(read_engine_log(self.engine_log).next_sequence, 4)

    def test_nothing_is_sent_before_ibkr_is_read_and_matched(self):
        loop = self.loop()
        loop.start()
        calls = [c[0] for c in self.fake.calls]
        self.assertLess(calls.index("req_account_updates"), len(calls))
        self.assertIn("req_executions", calls)
        self.assertFalse(loop.conn.needs_reconciliation)

    def test_a_read_of_the_account_with_cash_unread_and_no_order_due_waits_before_any_order(self):
        # ADR 0025, amended 2026-12-14: no order due, so the read waits.
        self.fake.summary = SUMMARY[:1]
        loop = self.loop()
        loop.start()
        self.assertTrue(loop.conn.needs_reconciliation)
        self.assertIn("total-cash", read_episode(self.pending + ".incomplete-read")["reason"])
        self.assertEqual(self.fake.placed, [])

    def test_a_read_of_the_account_with_cash_unread_and_an_order_due_stops_before_any_order(self):
        self.fake.summary = SUMMARY[:1]
        PendingInput(self.pending).save(dict(WAITING_CLOSE))
        loop = self.loop()
        with self.assertRaises(ReconcileIncomplete) as caught:
            loop.start()
        self.assertIn("total-cash", str(caught.exception))
        self.assertTrue(loop.conn.needs_reconciliation)
        self.assertEqual(self.fake.placed, [])

    def test_a_login_that_does_not_manage_the_account_stops_at_start(self):
        self.fake.managed_accounts = ("DU0000002",)
        loop = self.loop()
        with self.assertRaises(AccountNotManaged):
            loop.start()

    def test_a_missing_commission_report_stops_the_loop_on_time_with_no_further_message(self):
        # The invariant OrderReportJournal states: the loop checks for
        # overdue commission reports after every pump, so the stop does not
        # wait for IBKR's next message.
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.fake.fill(7, shares="4", price=401.25, exec_id="0001f4e8.paper.01.01", cum_qty="4", commission=None,
                       time="20261017 09:30:01 US/Eastern")
        self.settle(loop)
        self.received += timedelta(seconds=COMMISSION_WAIT)
        with self.assertRaises(UnreportableOrder):
            loop.step()

    def test_a_reconnect_reconciles_again_and_never_resends(self):
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        matched = len(self.fake.called("req_executions"))
        self.fake.drop()
        self.settle(loop)
        self.assertTrue(loop.conn.connected)
        self.assertFalse(loop.conn.needs_reconciliation)
        self.assertEqual(len(self.fake.called("connect")), 2)
        self.assertEqual(len(self.fake.called("req_executions")), matched + 2,
                         "matched again after the reconnect, by two reads that agree")
        self.fills(self.fake)
        self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1)
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         ["market.session.closed", LIFECYCLE_TYPE, FILL_TYPE, FILL_TYPE])

    def test_another_accounts_execution_with_no_usable_price_stops_neither_a_start_nor_a_reconnect(self):
        self.fake.executions = [(contract(), execution(exec_id="x.01", account=OTHER_ACCOUNT, price=float("nan"),
                                                       time="20261017 09:30:01 US/Eastern"))]
        loop = self.loop()
        loop.start()
        self.assertTrue(loop.ready())
        self.fake.drop()
        self.settle(loop)
        self.assertTrue(loop.ready())
        self.assertEqual(len(self.fake.called("connect")), 2)

    def test_this_accounts_execution_with_no_usable_price_stops_the_start(self):
        self.fake.executions = [(contract(), execution(exec_id="x.01", price=float("nan"),
                                                       time="20261017 09:30:01 US/Eastern"))]
        with self.assertRaises(ValueError):
            self.loop().start()

    # -- an order or trade naming no account stops the adapter (ADR 0025 point 5; AGENTS.md: fail closed) --
    def ours_unnamed(self, account):
        """The engine's own released order, working at IBKR, its row naming no account."""
        return (7, contract(), order(order_ref=released_order()["payload"]["client_order_id"], account=account),
                SimpleNamespace(status="Submitted"))

    def test_our_order_at_ibkr_naming_no_account_stops_the_adapter_and_is_never_placed_again(self):
        for account in ("", None, " ", 7):
            with self.subTest(account=account):
                self.setUp()
                loop = self.loop()
                loop.start()
                self.fake.open_orders = [self.ours_unnamed(account)]
                self.session_closed(loop)
                with self.assertRaises(AccountNotNamed) as caught:
                    self.settle(loop)
                self.assertIn(released_order()["payload"]["client_order_id"], str(caught.exception))
                self.assertEqual(self.fake.placed, [])
                self.assertEqual(PendingInput(self.pending).handovers(), {}, "never marked as being handed over")

    def test_a_row_naming_no_account_stops_the_start_and_every_start_while_ibkr_lists_it(self):
        rows = (("open_orders", lambda account: self.ours_unnamed(account)),
                ("executions", lambda account: (contract(), execution(exec_id="x.01", account=account))))
        for kind, row in rows:
            for account in ("", None, " ", 7):
                with self.subTest(kind=kind, account=account):
                    self.setUp()
                    setattr(self.fake, kind, [row(account)])
                    for _ in range(2):
                        loop = self.loop()
                        with self.assertRaises(AccountNotNamed):
                            loop.start()
                        self.assertFalse(loop.ready())
                        loop.close()
                    self.assertEqual(self.fake.placed, [])

    def test_a_reconnect_stops_on_a_row_naming_no_account(self):
        for kind, row in (("open_orders", self.ours_unnamed("")),
                          ("executions", (contract(), execution(exec_id="x.01", account="")))):
            with self.subTest(kind=kind):
                self.setUp()
                loop = self.loop()
                loop.start()
                setattr(self.fake, kind, [row])
                self.fake.drop()
                with self.assertRaises(AccountNotNamed):
                    self.settle(loop)
                self.assertFalse(loop.ready())

    def test_a_live_fill_naming_no_account_stops_the_running_adapter_and_its_restart(self):
        self.fake.on_place = self.fake.accept
        loop = self.loop()
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1)
        order_id, _, sent = self.fake.placed[0]
        fill = execution(exec_id="x.01", order_id=order_id, perm_id=9000 + order_id, order_ref=sent.orderRef,
                         account="", time="20261017 09:30:01 US/Eastern")
        self.fake.executions.append((contract(), fill))
        self.fake.callbacks.exec_details(-1, contract(), fill)
        with self.assertRaises(AccountNotNamed) as caught:
            loop.step()
        self.assertIn("'x.01'", str(caught.exception))
        loop.close()
        self.assertNotIn(FILL_TYPE, [e["type"] for e in self.engine.inputs()])
        with self.assertRaises(AccountNotNamed):
            self.loop().start()
        self.assertEqual(len(self.fake.placed), 1)

    def test_a_stop_for_a_row_naming_no_account_ends_an_open_incomplete_read_episode(self):
        # Every stop for a person ends the episode, so the reporter never pages for one that is over (ADR 0025,
        # amended 2026-12-14, clarification 4): the row met by the next read, or arriving during the back-off.
        for when in ("in the next read", "during the back-off"):
            with self.subTest(when=when):
                self.setUp()
                fake, loop = self.incomplete_loop(withheld=1)
                asked = fake.req_positions

                def then_list_the_row():
                    asked()
                    if when == "in the next read":
                        fake.open_orders = [self.ours_unnamed("")]
                fake.req_positions = then_list_the_row
                opened = []

                def should_stop():
                    if not opened:
                        opened.append(self.episode())
                        if when == "during the back-off":
                            fake.callbacks.open_order(*self.ours_unnamed(""))
                    return self.clock.now > 1000 + 3600
                with self.assertRaises(AccountNotNamed):
                    loop.run(should_stop)
                self.assertEqual([r["attempts"] for r in opened], [1], "an episode was open")
                self.assertFalse(os.path.exists(self.pending + ".incomplete-read"), "the stop ended it")

    # -- every stop for a person ends an open episode; a stop nobody has to answer keeps it --
    # (ADR 0025, amended 2026-12-14, clarifications 4 and 5.)
    def refused_rows(self):
        """Each report on this account's own order that stops the adapter: its name, the stop, and how IBKR sends it."""
        ref = released_order()["payload"]["client_order_id"]
        at = "20261017 09:30:01 US/Eastern"

        def open_order(fake, **values):
            fake.callbacks.open_order(7, contract(), order(**dict(dict(
                order_ref=ref, order_type="LMT", lmt_price=400.0), **values)), SimpleNamespace(status="Submitted"))

        def status(fake, text, filled):
            open_order(fake)
            fake.callbacks.order_status(7, text, filled, "10", 0.0, 9001, 0, 0.0, 11, "", 0.0)

        def executed(fake, commission=None, **values):
            row = execution(**dict(dict(exec_id="0001f4e8.stop.01.01", order_ref=ref, time=at), **values))
            fake.callbacks.exec_details(-1, contract(), row)
            if commission is not None:
                fake.callbacks.commission_report(SimpleNamespace(
                    execId=row.execId, commissionAndFees=commission, currency="USD"))
        return (
            ("a bad number on an order", ValueError, lambda fake: open_order(fake, total_quantity="ten")),
            ("a bad number on an execution", ValueError, lambda fake: executed(fake, shares="four")),
            ("a bad number on a status", ValueError, lambda fake: status(fake, "Submitted", "none")),
            ("a bad number on a commission", ValueError, lambda fake: executed(fake, commission="one")),
            ("an execution time that cannot be read", ValueError, lambda fake: executed(fake, time="yesterday")),
            ("an unknown order status", UnrecognisedOrderReport, lambda fake: status(fake, "Pondering", "0")),
            ("a fill with no price", UnreportableOrder, lambda fake: executed(fake, price=0.0)),
            ("a commission below zero", UnreportableOrder, lambda fake: executed(fake, commission="-1")),
            ("an overdue commission", UnreportableOrder, executed),
        )

    def run_into(self, deliver, when):
        """Run an adapter whose reads stay incomplete, deliver once its episode is open, and return what stopped it."""
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        asked, opened, delivered = fake.req_positions, [], []

        def once():
            if not delivered:
                delivered.append(True)
                deliver(fake)

        def next_read():
            asked()
            if opened and when == "in the next read":
                once()
        fake.req_positions = next_read

        def should_stop():
            if not opened:
                opened.append(self.episode())
            elif when == "during the back-off":
                once()
            self.clock.now += 1
            self.received += timedelta(seconds=1)
            return self.clock.now > 1000 + 3600
        with self.assertRaises(Exception) as caught:
            loop.run(should_stop)
        self.assertEqual([r["attempts"] for r in opened], [1], "an episode was open")
        self.assertTrue(delivered)
        return caught.exception

    def test_a_stop_for_a_report_on_our_own_order_ends_an_open_incomplete_read_episode(self):
        for name, stop, deliver in self.refused_rows():
            for when in ("in the next read", "during the back-off"):
                with self.subTest(row=name, when=when):
                    self.setUp()
                    self.assertIs(type(self.run_into(deliver, when)), stop)
                    self.assertFalse(os.path.exists(self.pending + ".incomplete-read"), "the stop ended it")

    def test_a_record_that_cannot_be_removed_never_replaces_the_reason_of_the_stop(self):
        for name, stop, deliver in self.refused_rows():
            with self.subTest(row=name):
                self.setUp()
                with mock.patch("incomplete_read.os.remove", side_effect=PermissionError(13, "denied")) as remove, \
                        self.assertLogs("ibkr", "ERROR") as logs:
                    self.assertIs(type(self.run_into(deliver, "during the back-off")), stop)
                self.assertEqual(remove.call_count, 1, "a removal that fails at the stop is not tried again")
                self.assertEqual(len([r for r in logs.output if "could not be removed" in r]), 1)

    def test_a_stop_that_already_ended_the_episode_does_not_try_a_failed_removal_again(self):
        # ADR 0025, clarification of 2026-12-15, "How it is built": a removal that fails at a stop is not tried again.
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        PendingInput(self.pending).save(dict(WAITING_CLOSE))
        with mock.patch("incomplete_read.os.remove", side_effect=PermissionError(13, "denied")) as remove, \
                self.assertLogs("ibkr", "ERROR") as logs, self.assertRaises(ReconcileIncomplete):
            loop.run(lambda: False)
        self.assertEqual([c for c in remove.call_args_list if "incomplete-read" in str(c)],
                         [mock.call(self.pending + ".incomplete-read")])
        self.assertEqual(len([r for r in logs.output if "could not be removed" in r]), 1)

    def test_a_restart_by_the_gateway_healer_resumes_the_episode(self):
        # Clarification 5: the exit at the restore deadline is one the healer restarts, so the outage's clock goes on.
        fake, loop = self.incomplete_loop(withheld=10 ** 6)
        loop._maintenance = MaintenanceSchedule.from_mapping(
            {"windows": [{"days": ["daily"], "start": "13:00", "end": "13:40", "zone": "UTC"}]})
        opened = []

        def should_stop():
            if not opened:
                opened.append(self.episode())
                fake.hold_connectivity()
            self.clock.now += 60
            return self.clock.now > 1000 + 7200
        with self.assertRaises(MaintenanceExpired):
            loop.run(should_stop)
        self.assertEqual(self.episode()["started"], opened[0]["started"])
        self.received += timedelta(minutes=20)
        _, again = self.incomplete_loop(withheld=10 ** 6)
        again.start()
        self.assertEqual(self.episode()["started"], opened[0]["started"], "the 60 minutes are not started again")
        self.assertEqual(self.episode()["attempts"], opened[0]["attempts"] + 1)

    def test_a_requested_stop_keeps_the_open_episode(self):
        for how in ("asked between steps", "asked inside a step"):
            with self.subTest(how=how):
                self.setUp()
                _, loop = self.incomplete_loop(withheld=10 ** 6)
                if how == "asked between steps":
                    loop.run(lambda: self.episode() is not None)
                else:
                    with mock.patch.object(loop, "step", side_effect=StopRequested()):
                        loop.run(lambda: False)
                self.assertEqual(self.episode()["attempts"], 1)

    def test_connect_attempts_used_up_end_the_open_episode(self):
        # A person's call (ADR 0025 point 3): the exit is 1, which nothing starts again.
        fake, loop = self.incomplete_loop(withheld=10 ** 6, max_connect_attempts=3)
        opened = []

        def should_stop():
            if not opened:
                opened.append(self.episode())
                fake.connect_behaviours = ["refused"] * 3
                fake.drop()
            return self.clock.now > 1000 + 3600
        with self.assertRaisesRegex(ConnectFailed, "gave up after 3 attempts"):
            loop.run(should_stop)
        self.assertEqual([r["attempts"] for r in opened], [1], "an episode was open")
        self.assertFalse(os.path.exists(self.pending + ".incomplete-read"), "the stop ended it")

    def test_an_interrupt_keeps_the_open_episode(self):
        # No stop of the adapter's own for a person, so it fails toward a page: the record stays.
        _, loop = self.incomplete_loop(withheld=10 ** 6)
        with mock.patch.object(loop, "step", side_effect=KeyboardInterrupt()), self.assertRaises(KeyboardInterrupt):
            loop.run(lambda: False)
        self.assertIsNotNone(self.episode(), "the record stays")

    def test_a_second_adapter_refused_the_lock_leaves_the_running_ones_episode(self):
        _, running = self.incomplete_loop(withheld=10 ** 6)
        running.start()
        record = self.episode()
        self.assertIsNotNone(record)
        _, second = self.incomplete_loop(withheld=10 ** 6)
        with self.assertRaises(PendingInUse):
            second.run(lambda: False)
        self.assertEqual(self.episode(), record)

    def test_a_live_open_order_naming_no_account_stops_the_running_adapter(self):
        loop = self.loop()
        loop.start()
        self.fake.callbacks.open_order(*self.ours_unnamed(""))
        with self.assertRaises(AccountNotNamed):
            loop.step()

    # -- a position row naming no account leaves the positions unread (ADR 0019; ADR 0025, amended 2026-12-14) --
    def unnamed_position(self, account):
        return (account, contract(), Decimal("9"), 1.0)

    def test_a_position_naming_no_account_holds_the_start_until_ibkr_names_it(self):
        for account in ("", None):
            with self.subTest(account=account):
                self.setUp()
                self.fake.positions = [self.unnamed_position(account)]
                loop = self.loop()
                loop.start()
                for _ in range(200):
                    loop.step()
                self.assertFalse(loop.ready())
                self.assertTrue(self.fake.connected, "the link is kept")
                record = self.episode()
                self.assertIn("names no account", record["reason"])
                self.assertEqual(record["order_due"], "")
                self.assertEqual((self.engine.inputs(), self.fake.placed), ([], []))
                # Reads are the back-off's, never one a step.
                self.assertEqual(len(self.fake.called("req_positions")), record["attempts"])
                self.assertLess(record["attempts"], 10)
                self.fake.positions = []
                self.until_ready(loop)
                self.assertTrue(loop.ready())
                self.assertFalse(os.path.exists(self.pending + ".incomplete-read"))

    def test_a_position_naming_no_account_with_an_order_due_stops_the_start_after_three_reads(self):
        for account in ("", None):
            with self.subTest(account=account):
                self.setUp()
                self.fake.positions = [self.unnamed_position(account)]
                PendingInput(self.pending).save(dict(WAITING_CLOSE))
                with self.assertRaises(ReconcileIncomplete) as caught:
                    self.loop().start()
                self.assertIn("order is due", str(caught.exception))
                self.assertIn("names no account", str(caught.exception))
                self.assertEqual(len(self.fake.called("req_positions")), 3)
                self.assertEqual(self.fake.placed, [])

    def test_a_position_naming_no_account_holds_a_reconnect(self):
        for account in ("", None):
            with self.subTest(account=account):
                self.setUp()
                loop = self.loop()
                loop.start()
                self.assertTrue(loop.ready())
                self.fake.positions = [self.unnamed_position(account)]
                self.fake.drop()
                self.settle(loop)
                self.assertFalse(loop.ready())
                self.assertIn("names no account", self.episode()["reason"])
                self.assertEqual((self.engine.inputs(), self.fake.placed), ([], []))

    def test_a_position_naming_no_account_is_never_the_reconciliation_owed(self):
        for account in ("", None):
            with self.subTest(account=account):
                self.setUp()
                loop = self.loop()
                loop.start()
                loop._reconciliation_due = True
                self.fake.positions = [self.unnamed_position(account)]
                self.settle(loop)
                self.assertEqual(loop.outbox.load(), [])
                self.assertEqual(self.engine.inputs(), [])
                self.assertTrue(loop._reconciliation_due, "still owed")
                self.assertIn("names no account", self.episode()["reason"])

    def test_a_reconnect_with_an_order_working_reads_ibkrs_whole_list_and_stays_reconciled(self):
        # Gateway volunteers this client's orders and an end marker as the
        # new session starts, and sends the list asked for later, in parts.
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1)
        manual = (0, contract(), order(order_ref="", client_id=0, perm_id=4242, order_type="LMT", lmt_price=1.0),
                  SimpleNamespace(status="Submitted"))
        self.fake.volunteer_open_orders = True
        self.fake.open_order_batch = 1
        self.fake.drop()
        with self.assertLogs("ibkr", "INFO") as logged:
            self.settle(loop)
        self.assertTrue(loop.ready(), "matched again: the working order is IBKR's and the engine's")
        self.assertEqual(len(self.fake.called("connect")), 2)
        self.assertEqual(len(self.fake.placed), 1, "never sent again")
        self.assertTrue(any("ibkr reconciled" in line and "open_orders=1 " in line for line in logged.output),
                        logged.output)
        # IBKR's whole list is read: an order there that no run released stops the next reconnect.
        self.fake.open_orders.append(manual)
        self.fake.drop()
        with self.assertRaises(ReconcileMismatch):
            self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1)

    def test_an_order_only_ibkrs_whole_list_shows_stops_the_start_behind_a_volunteered_end(self):
        fake = self.gateway()
        fake.open_orders = [(0, contract(), order(order_ref="", client_id=0, perm_id=4242, order_type="LMT",
                                                  lmt_price=1.0), SimpleNamespace(status="Submitted"))]
        fake.volunteer_open_orders = True
        fake.open_order_batch = 1
        loop = self.loop(fake)
        with self.assertRaises(ReconcileMismatch):
            loop.start()
        self.assertTrue(loop.conn.needs_reconciliation)
        self.assertEqual(fake.placed, [])

    def manual_order(self):
        return (0, contract(), order(order_ref="", client_id=0, perm_id=4242, order_type="LMT", lmt_price=1.0),
                SimpleNamespace(status="Submitted"))

    def test_an_order_only_ibkrs_whole_list_shows_stops_the_start_when_the_volunteered_end_follows_the_request(self):
        fake = self.gateway()
        fake.open_orders = [self.manual_order()]
        fake.volunteer_open_orders = True
        fake.volunteer_after_request = True
        fake.open_order_batch = 1
        loop = self.loop(fake)
        with self.assertRaises(ReconcileMismatch):
            loop.start()
        self.assertTrue(loop.conn.needs_reconciliation)
        self.assertEqual(fake.placed, [])

    def test_the_start_reads_the_open_orders_again_until_two_reads_agree(self):
        # Two reads that disagree, then one that agrees with the read before
        # it, then the account read, which agrees with them: the agreed list
        # is matched.
        fake = self.gateway()
        fake.open_order_answers = [[], [self.manual_order()], [self.manual_order()]]
        fake.open_orders = [self.manual_order()]
        loop = self.loop(fake)
        with self.assertRaises(ReconcileMismatch):
            loop.start()
        self.assertEqual(len(fake.called("req_all_open_orders")), 4)
        self.assertTrue(loop.conn.needs_reconciliation)

    def test_an_account_read_that_never_agrees_with_the_settled_reads_leaves_the_link_not_reconciled(self):
        # Each time two reads agree, the account read after them differs:
        # four account reads, then the link is not reconciled.
        fake = self.gateway()
        fake.open_order_answers = [[self.manual_order()], [self.manual_order()], []] * 4
        loop = self.loop(fake)
        with self.assertRaises(ReconcileIncomplete) as caught:
            loop.start()
        self.assertIn("account read", str(caught.exception))
        self.assertEqual(len(fake.called("req_all_open_orders")), 12)
        self.assertTrue(loop.conn.needs_reconciliation)
        self.assertEqual(fake.placed, [])

    def test_an_order_that_finishes_between_reads_on_a_healthy_link_still_settles(self):
        # A hand-placed order is working, then fills while the reads go on;
        # the account read taken after the two agreeing reads agrees with
        # them, and the link is reconciled.
        fake = self.gateway()
        filled = self.manual_order()[:3] + (SimpleNamespace(status="Filled"),)
        fake.open_order_answers = [[self.manual_order()], [filled], [], []]
        loop = self.loop(fake)
        loop.start()
        self.assertTrue(loop.ready(), "a book that changed and then settled is reconciled")
        self.assertEqual(fake.placed, [])

    def never_quiet(self, fake, *reads):
        fake.never_quiet_after = set(reads)

        def tick():
            self.clock.now += 1.5
        fake.tick = tick

    def test_open_orders_never_quiet_during_the_starts_reconcile_reconnect_and_reconcile_the_new_link(self):
        fake = NeverQuietAfterARead()
        fake.summary = list(SUMMARY)
        loop = self.loop(fake)
        self.never_quiet(fake, 1)
        loop.start()
        self.assertTrue(loop.ready())
        self.assertEqual(len(fake.called("connect")), 2, "the dropped link was made again")
        self.assertEqual(fake.placed, [])

    def test_open_orders_never_quiet_during_a_reconnects_reconcile_reconnect_and_never_end_the_adapter(self):
        fake = NeverQuietAfterARead()
        fake.summary = list(SUMMARY)
        loop = self.loop(fake)
        loop.start()
        self.assertTrue(loop.ready())
        self.never_quiet(fake, len(fake.called("req_all_open_orders")) + 1)
        fake.drop()
        self.settle(loop)
        self.assertTrue(loop.ready())
        self.assertEqual(len(fake.called("connect")), 3, "the dropped link was made again")

    def test_open_orders_that_never_pause_across_reconnects_stop_the_start_for_a_person(self):
        fake = NeverQuietAfterARead()
        fake.summary = list(SUMMARY)
        loop = self.loop(fake)
        self.never_quiet(fake, 1)
        fake.never_pauses = True
        with self.assertRaises(ReconcileIncomplete) as caught:
            loop.start()
        self.assertIn("open-orders-never-quiet", str(caught.exception))
        self.assertEqual(len(fake.called("connect")), RECONCILE_CUTOFFS, "the cut-offs are bounded")
        self.assertTrue(loop.conn.needs_reconciliation)
        self.assertEqual(fake.placed, [])

    def test_open_orders_that_never_pause_after_a_drop_stop_the_adapter_for_a_person(self):
        fake = NeverQuietAfterARead()
        fake.summary = list(SUMMARY)
        loop = self.loop(fake)
        loop.start()
        self.assertTrue(loop.ready())
        self.never_quiet(fake, len(fake.called("req_all_open_orders")) + 1)
        fake.never_pauses = True
        fake.drop()
        with self.assertRaises(ReconcileIncomplete) as caught:
            self.settle(loop)
        self.assertIn("open-orders-never-quiet", str(caught.exception))
        self.assertEqual(len(fake.called("connect")), 1 + RECONCILE_CUTOFFS, "the cut-offs are bounded")
        self.assertEqual(fake.placed, [])

    def test_a_completed_reconcile_resets_the_count_of_cut_off_reconciles(self):
        # Two cut-offs, a completed reconcile, then two more: never three in
        # a row, so the adapter is never stopped (ADR 0025 point 5).
        fake = NeverQuietAfterARead()
        fake.summary = list(SUMMARY)
        loop = self.loop(fake)
        loop.start()
        self.assertTrue(loop.ready())
        for episode in range(2):
            reads = len(fake.called("req_all_open_orders"))
            self.never_quiet(fake, reads + 1, reads + 2)
            fake.drop()
            self.settle(loop)
            self.assertTrue(loop.ready(), "episode {}: the link was not reconciled again".format(episode + 1))
            self.assertEqual(loop._reconcile_cutoffs, 0, "a completed reconcile left the cut-offs counted")
        self.assertEqual(len(fake.called("connect")), 1 + 2 * 3, "each episode: the drop and two cut-offs")
        self.assertEqual(fake.placed, [])

    def test_the_engines_own_fill_during_the_starts_reads_is_read_again_and_the_start_proceeds(self):
        # An order an earlier run released is working at IBKR and fills
        # during the restart's first account read: the reads are taken
        # again, the fill is among the executions re-read, the engine's
        # release explains it, and the start goes on with nothing sent.
        first = self.loop()
        self.fake.on_place = self.fake.accept
        first.start()
        self.session_closed(first)
        self.settle(first)
        first.close()
        self.fake.drop()
        self.fake.on_place = None
        positions = self.fake.req_positions
        filled = []

        def fill_during_the_first_account_read():
            if not filled:
                filled.append(True)
                self.fake.fill(7, shares="9", price=401.25, exec_id="0001f4e8.paper.01.01", cum_qty="9",
                               commission="1.00", time="20261017 09:30:01 US/Eastern")
            positions()
        self.fake.req_positions = fill_during_the_first_account_read
        executions_asked = len(self.fake.called("req_executions"))
        second = self.loop()
        second.start()
        self.assertTrue(filled, "the fill never came during the account read")
        self.assertTrue(second.ready(), "the engine's own fill stopped the start")
        self.assertGreaterEqual(len(self.fake.called("req_executions")) - executions_asked, 4,
                                "the settled pair was not read again after the fill")
        self.settle(second)
        self.assertEqual(len(self.fake.placed), 1, "nothing is sent again")
        self.assertEqual([e["type"] for e in self.engine.inputs()].count(FILL_TYPE), 1, "the fill is recorded once")

    def test_a_hand_placed_fill_during_the_account_read_is_read_again_and_stops_the_start(self):
        # An order placed by hand fills after the settled pair's executions
        # were read and before the account read ends: it is in neither
        # open-order list, so only the execution shows it. The reads are
        # taken again and the unexplained execution stops the start.
        fake = self.gateway()
        manual = execution(exec_id="0001f4e8.manual.01.01", order_id=0, perm_id=4242, order_ref="", client_id=0)
        positions = fake.req_positions

        def fill_during_the_account_read():
            if not fake.executions:
                fake.executions.append((contract(), manual))
                fake.callbacks.exec_details(-1, contract(), manual)
            positions()
        fake.req_positions = fill_during_the_account_read
        loop = self.loop(fake)
        with self.assertRaises(ReconcileMismatch) as caught:
            loop.start()
        self.assertIn("0001f4e8.manual.01.01", str(caught.exception))
        self.assertTrue(loop.conn.needs_reconciliation)
        self.assertEqual(fake.placed, [])

    def test_open_order_reads_that_disagree_three_times_leave_the_link_not_reconciled(self):
        fake = self.gateway()
        fake.open_order_answers = [[], [self.manual_order()], [], [self.manual_order()]]
        loop = self.loop(fake)
        with self.assertRaises(ReconcileIncomplete) as caught:
            loop.start()
        self.assertIn("did not agree", str(caught.exception))
        self.assertEqual(len(fake.called("req_all_open_orders")), 4)
        self.assertTrue(loop.conn.needs_reconciliation)
        self.assertEqual(fake.placed, [])

    def test_a_restart_sends_nothing_twice_and_records_nothing_twice(self):
        first = self.loop()
        self.fake.on_place = self.fake.accept
        first.start()
        self.session_closed(first)
        self.settle(first)
        self.fake.fill(7, shares="4", price=401.25, exec_id="0001f4e8.paper.01.01", cum_qty="4", commission="1.00",
                       time="20261017 09:30:01 US/Eastern")
        self.settle(first)
        first.close()
        self.fake.drop()
        second = self.loop()
        second.start()
        self.settle(second)
        self.fake.fill(7, shares="5", price=401.3, exec_id="0001f4e8.paper.02.01", cum_qty="9", commission="0.35",
                       time="20261017 09:30:04 US/Eastern")
        self.settle(second)
        self.assertEqual(len(self.fake.placed), 1)
        self.assertEqual([e["type"] for e in self.engine.inputs()],
                         ["market.session.closed", LIFECYCLE_TYPE, FILL_TYPE, FILL_TYPE])

    def test_an_input_left_awaiting_its_reply_is_asked_for_again_first_byte_for_byte(self):
        # A crash: the engine stopped before it committed the input, and is
        # resumed as the same run.
        loop = self.loop(engine=Unanswered(self.engine, commits=False))
        loop.start()
        self.session_closed(loop)
        with self.assertRaises(EngineUnavailable):
            loop.step()
        waiting = PendingInput(self.pending).load()
        self.assertEqual(waiting["id"], "session:1")
        loop.close()
        restarted = self.loop()
        self.fake.on_place = self.fake.accept
        restarted.start()
        self.assertEqual(self.engine.received[0], waiting)
        self.settle(restarted)
        self.assertEqual(len(self.fake.placed), 1)
        self.assertEqual([e["id"] for e in self.engine.inputs()][:1], ["session:1"])
        self.assertEqual(restarted.outbox.load(), [])

    def test_an_input_the_engine_already_committed_is_never_sent_again(self):
        # A stop after the engine answered and before the adapter struck the
        # input off its outbox: the engine's log shows it committed.
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        entry = loop.outbox.load()[0]
        self.settle(loop)
        loop.close()
        loop.outbox.append(entry)
        restarted = self.loop()
        restarted.start()
        self.settle(restarted)
        self.assertEqual([e["id"] for e in self.engine.received].count("session:1"), 1)
        self.assertEqual(restarted.outbox.load(), [])

    def test_a_link_lost_while_the_engine_decides_holds_the_order_and_sends_it_once_the_link_is_back(self):
        # The socket closes underneath during the exchange, before any
        # callback says so: the order waits, the adapter does not stop.
        fake = SwitchFollowsLink()
        fake.summary = list(SUMMARY)
        fake.on_place = fake.accept
        loop = self.loop(fake, engine=Interposed(self.engine, lambda: setattr(fake, "connected", False)))
        loop.start()
        self.session_closed(loop)
        loop.step()
        self.assertEqual(fake.placed, [])
        self.assertIsNotNone(PendingInput(self.pending).load(), "the input is held on disk")
        fake.connected = True
        self.settle(loop)
        self.assertEqual(len(fake.placed), 1)
        self.assertIsNone(PendingInput(self.pending).load())

    def test_a_release_with_no_passing_clock_check_is_held_asked_for_again_and_sent_once_a_fresh_check_passes(self):
        # ADR 0026, amended 2026-12-11: IBKR's server time 6 minutes behind
        # the adapter's clock fails the clock check before the send, so the
        # release is held (ClockUnchecked, a NotReconciled refusal) and asked
        # for again; once IBKR's next answer passes it goes out exactly once.
        from sender import ClockUnchecked
        self.fake.on_place = self.fake.accept
        loop = self.loop()
        loop.start()
        self.fake.server_time = int((self.received - timedelta(minutes=6)).timestamp())
        loop.conn.request_server_time()
        self.settle(loop, 3)
        held = []
        relay_exchange = loop.relay.exchange

        def exchange(envelope):
            try:
                return relay_exchange(envelope)
            except ClockUnchecked as err:
                held.append(err)
                raise
        loop.relay.exchange = exchange
        self.session_closed(loop)
        self.settle(loop)
        self.assertEqual(self.fake.placed, [])
        self.assertGreater(len(held), 1, "held, then asked for again while the check still fails")
        self.assertIsNotNone(PendingInput(self.pending).load(), "the input is held on disk")
        self.fake.server_clock = lambda: loop.conn.now_utc()
        # The next heartbeat comes due; IBKR's answer to it passes.
        self.clock.now += loop.conn.config.heartbeat_interval
        self.settle(loop)
        self.assertEqual(len(self.fake.placed), 1, "sent exactly once, after a fresh check passed")
        self.assertIsNone(PendingInput(self.pending).load())

    def test_an_order_read_cut_off_by_gateway_losing_ibkrs_servers_is_never_followed_on_the_same_link(self):
        # IBKR's open-order list carries no request ID, so its late end
        # would complete the next read on the link Gateway restored.
        fake = LosesIbkrOnTheRelaysOrderRead()
        fake.summary = list(SUMMARY)
        fake.on_place = fake.accept
        loop = self.loop(fake)
        loop.start()
        self.session_closed(loop)
        loop.step()
        self.assertEqual(fake.placed, [])
        self.assertIsNotNone(PendingInput(self.pending).load(), "the input is held on disk")
        self.settle(loop)
        self.assertEqual(len(fake.called("connect")), 2, "the link was made again, not taken back as restored")
        self.assertEqual(len(fake.placed), 1)

    def test_an_order_read_cut_off_by_an_outage_waits_for_the_restoration_before_the_link_is_made_again(self):
        fake = LosesIbkrAndRestoresLater()
        fake.summary = list(SUMMARY)
        fake.on_place = fake.accept
        loop = self.loop(fake, max_connect_attempts=1)
        loop.start()
        self.session_closed(loop)
        loop.step()
        for _ in range(5):
            loop.step()
        self.assertEqual(len(fake.called("connect")), 1, "Gateway is given restore_timeout to restore IBKR")
        self.assertEqual(fake.placed, [])
        fake.callbacks.error(-1, 1102, "Connectivity between IB and Trader Workstation has been restored - "
                                       "data maintained.")
        self.settle(loop)
        self.assertEqual(len(fake.called("connect")), 2, "the restored socket is never read on")
        self.assertEqual(len(fake.placed), 1)

    def test_a_link_lost_while_ibkr_is_read_for_a_due_order_holds_it_and_sends_it_once_reconnected(self):
        fake = DropsOnTheRelaysOrderRead()
        fake.summary = list(SUMMARY)
        fake.on_place = fake.accept
        loop = self.loop(fake)
        loop.start()
        self.session_closed(loop)
        loop.step()
        self.assertEqual(fake.placed, [])
        self.assertIsNotNone(PendingInput(self.pending).load(), "the input is held on disk")
        self.settle(loop)
        self.assertEqual(len(fake.called("connect")), 2)
        self.assertEqual(len(fake.placed), 1)
        self.assertIsNone(PendingInput(self.pending).load())

    def order_due_read(self, what="executions", withheld=1, only_on_reconciled=False, today=None):
        """A started loop whose next withheld reads of IBKR's what (the relay's, for the order due) do not end."""
        holder = {}
        fake = WithholdsEndsOnTheOrderDueRead(what, (lambda: holder["loop"].ready()) if only_on_reconciled else None)
        fake.summary = list(SUMMARY)
        loop = holder["loop"] = self.loop(fake, today=today)
        loop.start()
        self.assertTrue(loop.ready())

        def place(order_id, contract_, order_):
            self.assertTrue(fake.last_read_ended, "an order went out on an incomplete read of IBKR's " + what)
            self.assertTrue(loop.ready(), "an order went out on a link not reconciled")
            fake.accept(order_id, contract_, order_)
        fake.on_place = place
        fake.withheld = withheld
        return fake, loop

    def test_an_order_due_executions_read_that_does_not_end_once_is_reconciled_and_the_order_sent_once(self):
        fake, loop = self.order_due_read()
        self.session_closed(loop)
        loop.step()
        self.assertEqual(fake.placed, [])
        self.assertEqual(fake.withheld, 0)
        self.assertIsNotNone(PendingInput(self.pending).load(), "the input is held on disk")
        self.assertTrue(loop.conn.needs_reconciliation, "the cut-off read leaves the link to be reconciled")
        self.settle(loop)
        self.assertTrue(loop.ready())
        self.assertEqual(len(fake.called("connect")), 1, "a request-numbered executions read is read again on the "
                                                         "same link")
        self.assertEqual(len(fake.placed), 1, "the order due goes out once, after a complete read")
        self.assertIsNone(PendingInput(self.pending).load())
        self.assertEqual(PendingInput(self.pending).never_sent(), [], "the still-due order is not retired")
        self.assertEqual(loop._reconcile_cutoffs, 0)

    def test_an_order_due_open_order_read_that_does_not_end_once_reconnects_and_the_order_is_sent_once(self):
        fake, loop = self.order_due_read("open-orders")
        self.session_closed(loop)
        self.settle(loop)
        self.assertTrue(loop.ready())
        self.assertEqual(fake.withheld, 0)
        self.assertEqual(len(fake.called("connect")), 2, "an unended open-order list has no request number, so "
                                                         "the link is made again")
        self.assertEqual(len(fake.placed), 1, "the order due goes out once, after a complete read")
        self.assertIsNone(PendingInput(self.pending).load())

    def test_an_order_due_executions_read_and_two_reconciles_that_do_not_end_stop_the_adapter_with_nothing_sent(self):
        fake, loop = self.order_due_read(withheld=RECONCILE_CUTOFFS)
        self.session_closed(loop)
        with self.assertRaises(ReconcileIncomplete) as raised:
            self.settle(loop)
        self.assertIn("missing executions", str(raised.exception))
        self.assertIn("{} reconciles in a row".format(RECONCILE_CUTOFFS), str(raised.exception))
        self.assertEqual(fake.withheld, 0)
        self.assertFalse(loop.ready())
        self.assertEqual(fake.placed, [])
        self.assertIsNotNone(PendingInput(self.pending).load(), "the input stays on disk for the next start")

    def test_an_order_due_read_that_does_not_end_in_the_nightly_window_waits_through_it_then_sends_once(self):
        # 00:30 New York on Wednesday 18 November, inside the nightly window,
        # which ends at 01:00 the same day: the order is for the session of the 18th.
        self.received = datetime(2026, 11, 18, 5, 30, tzinfo=timezone.utc)
        holder = {}
        fake, loop = self.order_due_read(
            today=lambda: (holder["loop"]._now() if holder else self.received).astimezone(NEW_YORK).date())
        holder["loop"] = loop
        start = self.clock.now
        loop._now = lambda: self.received + timedelta(seconds=self.clock.now - start)
        waits = []

        def sleep(seconds):
            waits.append(seconds)
            self.assertFalse(fake.connected)
            self.assertEqual(fake.placed, [])
            self.clock.now += seconds
        loop._sleep = sleep
        loop.conn._sleep = sleep
        loop.submit("market.session.closed", 1, {"period_end": "2026-11-17T21:00:00Z", "instrument_ids": ["SPY"]},
                    "2026-11-17T21:00:00Z", input_id="session:1")
        self.settle(loop)
        self.assertEqual(len(waits), 1, "it waits once, through the window")
        self.assertGreater(waits[0], 1700)
        self.assertTrue(loop.ready())
        self.assertEqual(len(fake.called("connect")), 2)
        self.assertEqual(len(fake.placed), 1, "the order due goes out once, after a complete read")
        self.assertEqual(PendingInput(self.pending).never_sent(), [], "the still-due order is not retired")
        self.assertEqual(loop._reconcile_cutoffs, 0)

    def left_awaiting_after_a_stop(self):
        """An order input left awaiting its reply on disk: an order-due read that never ended stopped the adapter."""
        fake, loop = self.order_due_read(withheld=RECONCILE_CUTOFFS)
        self.session_closed(loop)
        with self.assertRaises(ReconcileIncomplete):
            self.settle(loop)
        loop.close()
        self.assertEqual(fake.placed, [])
        self.assertIsNotNone(PendingInput(self.pending).load())

    def restarted_with_a_withheld_order_due_read(self, withheld):
        """A new start whose reconcile reads end, but whose next withheld reads for the order due (on a reconciled link) do not."""
        holder = {}
        fake = WithholdsEndsOnTheOrderDueRead(only_on=lambda: holder["loop"].ready())
        fake.summary = list(SUMMARY)
        loop = holder["loop"] = self.loop(fake)

        def place(order_id, contract_, order_):
            self.assertTrue(fake.last_read_ended, "an order went out on an incomplete read of IBKR's executions")
            self.assertTrue(loop.ready(), "an order went out on a link not reconciled")
            fake.accept(order_id, contract_, order_)
        fake.on_place = place
        fake.withheld = withheld
        return fake, loop

    def test_a_start_whose_read_for_the_order_left_awaiting_does_not_end_reconciles_and_sends_it_once(self):
        self.left_awaiting_after_a_stop()
        fake, loop = self.restarted_with_a_withheld_order_due_read(1)
        loop.start()
        self.assertEqual(fake.withheld, 0, "the start read IBKR for the order left awaiting")
        self.assertEqual(fake.placed, [])
        self.assertFalse(loop.ready(), "the cut-off read leaves the link to be reconciled")
        self.assertIsNotNone(PendingInput(self.pending).load(), "the input is held on disk")
        self.settle(loop)
        self.assertTrue(loop.ready())
        self.assertEqual(len(fake.placed), 1, "the order goes out once, after a complete read")
        self.assertIsNone(PendingInput(self.pending).load())
        self.assertEqual(PendingInput(self.pending).never_sent(), [], "the still-due order is not retired")
        self.assertEqual(loop._reconcile_cutoffs, 0)

    def test_a_start_whose_reads_for_the_order_left_awaiting_never_end_stops_after_three_in_a_row(self):
        self.left_awaiting_after_a_stop()
        fake, loop = self.restarted_with_a_withheld_order_due_read(RECONCILE_CUTOFFS)
        loop.start()
        with self.assertRaises(ReconcileIncomplete) as raised:
            self.settle(loop)
        self.assertIn("missing executions", str(raised.exception))
        self.assertEqual(fake.withheld, 0)
        self.assertEqual(fake.placed, [])
        self.assertIsNotNone(PendingInput(self.pending).load(), "the input stays on disk for the next start")

    def test_order_due_reads_that_never_end_between_complete_reconciles_stop_after_three_in_a_row(self):
        # Each reconcile between them completes, but the order due is never
        # read in full: the cut-offs still count in a row, or the adapter
        # would reconcile and ask the engine again without end, sending
        # nothing and telling no one (AGENTS.md: fail closed and tell a person).
        fake, loop = self.order_due_read(withheld=RECONCILE_CUTOFFS, only_on_reconciled=True)
        self.session_closed(loop)
        with self.assertRaises(ReconcileIncomplete) as raised:
            self.settle(loop)
        self.assertIn("missing executions", str(raised.exception))
        self.assertEqual(fake.withheld, 0)
        self.assertEqual(fake.placed, [])
        self.assertEqual(len(fake.called("connect")), 1)

    def test_the_engines_refusal_during_an_exchange_stops_the_adapter_and_keeps_the_input(self):
        class Refusing:
            def __call__(self):
                return self

            def decide(self, envelope):
                raise EngineRejected("invalid", "synthetic refusal")
        loop = self.loop(engine=Refusing())
        loop.start()
        self.session_closed(loop)
        with self.assertRaises(EngineRejected):
            loop.step()
        self.assertEqual(PendingInput(self.pending).load()["id"], "session:1")

    def test_an_input_too_large_to_send_stops_the_adapter_without_a_retry_and_keeps_the_input(self):
        # Nothing reached the engine, so nothing is decided: the input stays
        # awaiting its reply and in the outbox, and every start stops at it
        # again (ADR 0027 section 4; fail closed, AGENTS.md).
        listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.addCleanup(listener.close)
        path = os.path.join(os.path.dirname(self.pending), "e.sock")
        listener.bind(path)
        listener.listen(4)
        connected = []

        def connect():
            connected.append(EngineClient(path, timeout=2))
            return connected[-1]
        for attempt in ("first", "restart"):
            with self.subTest(attempt=attempt), mock.patch.object(engine_client, "MAX_FRAME_BYTES", 64):
                connected.clear()
                fake = self.gateway()
                loop = self.loop(fake, engine=connect)

                def drive(loop=loop, attempt=attempt):
                    loop.start()
                    if attempt == "first":
                        self.session_closed(loop)
                    loop.step()
                with self.assertRaises(InputTooLarge):
                    drive()
                self.assertEqual(len(connected), 1, "the same frame is never built again on a new connection")
                loop.close()
                self.assertEqual(PendingInput(self.pending).load()["id"], "session:1")
                self.assertIn("session:1", [e["id"] for e in Outbox(self.pending + OUTBOX_SUFFIX).load()])
                self.assertEqual(fake.placed, [])
                with listener.accept()[0] as engine_side:
                    self.assertEqual(engine_side.recv(1), b"", "nothing was sent to the engine")

    def test_an_input_the_client_cannot_encode_stops_the_adapter_without_a_retry_and_keeps_the_input(self):
        # The pending file's writer refuses NaN before the client is asked,
        # so the NaN is put in between the two: the client's own check must
        # stop the adapter too, never read as a lost engine (ADR 0027
        # section 4; fail closed, AGENTS.md).
        listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.addCleanup(listener.close)
        path = os.path.join(os.path.dirname(self.pending), "e.sock")
        listener.bind(path)
        listener.listen(4)
        connected = []

        def connect():
            client = EngineClient(path, timeout=2)
            connected.append(client)
            return SimpleNamespace(decide=lambda e: client.decide(dict(e, pad=float("nan"))), close=client.close)
        for attempt in ("first", "restart"):
            with self.subTest(attempt=attempt):
                connected.clear()
                fake = self.gateway()
                loop = self.loop(fake, engine=connect)

                def drive(loop=loop, attempt=attempt):
                    loop.start()
                    if attempt == "first":
                        self.session_closed(loop)
                    loop.step()
                with self.assertRaises(InputNotEncodable):
                    drive()
                self.assertEqual(len(connected), 1, "the same input is never asked again on a new connection")
                loop.close()
                self.assertEqual(PendingInput(self.pending).load()["id"], "session:1")
                self.assertIn("session:1", [e["id"] for e in Outbox(self.pending + OUTBOX_SUFFIX).load()])
                self.assertEqual(fake.placed, [])
                with listener.accept()[0] as engine_side:
                    self.assertEqual(engine_side.recv(1), b"", "nothing was sent to the engine")

    def test_a_reply_whose_hashed_bytes_are_not_its_selected_payload_hands_over_nothing_and_keeps_the_input(self):
        # A stand-in engine hashes an empty first payload and puts a release
        # in a second one, the one json.loads keeps. The client must refuse
        # the reply as a lost engine (event.Envelope.Validate's rule; fail
        # closed, AGENTS.md): no order is handed over or placed, and the input
        # stays awaiting its reply (ADR 0027 section 4).
        listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        path = os.path.join(os.path.dirname(self.pending), "e.sock")
        listener.bind(path)
        listener.listen(4)
        release = json.dumps({"decisions": [released_order()]}, separators=(",", ":")).encode()
        benign = b'{"decisions":[]}'

        def answer(req):
            head = {"id": "decisions:" + req["id"], "type": "engine.decisions", "envelope_version": 1,
                    "schema_version": 1, "causation_id": req["id"], "sequence": req["sequence"],
                    "strategy_version": req["strategy_version"], "configuration_hash": req["configuration_hash"],
                    "payload_hash": hashlib.sha256(benign).hexdigest()}
            text = json.dumps(head, separators=(",", ":")).encode()[:-1]
            return b'{"envelope":' + text + b',"payload":' + benign + b',"payload":' + release + b"}}\n"

        listener.settimeout(0.05)
        done = threading.Event()

        def serve():
            while not done.is_set():
                try:
                    conn, _ = listener.accept()
                except TimeoutError:
                    continue
                conn.settimeout(2)
                with conn, conn.makefile("rb") as lines:
                    for line in lines:
                        conn.sendall(answer(json.loads(line)))
        thread = threading.Thread(target=serve, daemon=True)
        thread.start()
        self.addCleanup(listener.close)
        self.addCleanup(thread.join, 2)
        self.addCleanup(done.set)
        fake = self.gateway()
        fake.on_place = fake.accept
        loop = self.loop(fake, engine=lambda: EngineClient(path, timeout=2))
        loop.start()
        self.session_closed(loop)
        with self.assertRaises(EngineUnavailable):
            loop.step()
        loop.close()
        self.assertEqual(fake.placed, [], "no order reached IBKR")
        pending = PendingInput(self.pending)
        self.assertEqual(pending.handovers(), {}, "no order was handed over")
        self.assertEqual(pending.load()["id"], "session:1")

    def test_an_open_order_or_trade_at_ibkr_the_journal_does_not_know_stops_before_anything_is_sent(self):
        manual = (0, contract(), order(order_ref="", client_id=0, perm_id=4242, order_type="LMT", lmt_price=1.0),
                  SimpleNamespace(status="Submitted"))
        other_tag = (contract(), execution(order_ref="not-the-engines", order_id=99, perm_id=4343, client_id=5))
        for name, orders, executions in (("open order", [manual], []), ("execution", [], [other_tag])):
            with self.subTest(name):
                fake = self.gateway()
                fake.open_orders = orders
                fake.executions = executions
                loop = self.loop(fake)
                try:
                    with self.assertRaises(ReconcileMismatch) as caught:
                        loop.start()
                finally:
                    loop.close()
                self.assertTrue(loop.conn.needs_reconciliation, "the link is not marked reconciled")
                self.assertIn("unexplained", str(caught.exception))
                self.assertNotIn(ACCOUNT, str(caught.exception))
                self.assertEqual(fake.placed, [])

    def fresh_run(self, previous_log, name, at=None):
        """A fresh run's engine in the same directory, its Run approval naming previous_log committed first.

        at, when given, is when the run started and was approved.
        """
        engine = LoggedEngine(str(Path(self.dir.name) / name), **({"started_at": at} if at else {}))
        self.approve_run(engine, previous_log, at or "2026-10-17T14:00:00Z")
        return engine

    def approve_run(self, engine, previous_log, at):
        """Commit to engine, at at, a Run approval naming previous_log, the run before it in the same directory.

        It is the run's second record, straight after its configuration, the
        only approval the engine applies (ADR 0027, amended 2026-10-17).
        """
        assert engine.next_sequence == 2, "setup: the approval is the run's second record"
        payload = {"account_id": ACCOUNT, "previous_log": previous_log,
                   "previous_log_final_hash": self.final_hash(previous_log),
                   "incident_id": "", "approved_by": "owner", "approved_at": at,
                   "boost": {"latched": False}, "incident_in_force": None}
        raw = json.dumps(payload, separators=(",", ":"))
        engine.decide({"id": "operator-run-approved:" + payload["previous_log_final_hash"],
                       "type": "operator.run.approved", "envelope_version": 1, "schema_version": 2,
                       "event_time": at, "recorded_at": at,
                       "sequence": engine.next_sequence,
                       "source": "engine", "configuration_hash": CONFIGURATION_HASH,
                       "strategy_version": STRATEGY_VERSION, "payload": payload,
                       "payload_hash": hashlib.sha256(raw.encode()).hexdigest()})

    def final_hash(self, name):
        """The record hash of the last commit in the log called name beside the others, as the engine approves it."""
        path = Path(self.dir.name) / name
        if not name or not path.is_file():
            return "sha256:" + "2" * 64
        commits = [json.loads(line)["commit"] for line in path.read_text(encoding="utf-8").splitlines()
                   if line.startswith('{"commit"')]
        return commits[-1]["record_hash"]

    def filled_under_the_first_run(self):
        """Run engine.log until its order is sent and filled, then stop the adapter, as before a reboot."""
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.fills(self.fake)
        self.settle(loop)
        loop.close()
        self.assertEqual(len(self.engine.inputs(FILL_TYPE)), 2)

    def test_a_fresh_run_after_a_same_day_fill_starts_and_records_nothing_twice(self):
        # IBKR replays the day's executions under this client ID and the
        # first run's orderRef. The fresh run's Run approval names the run
        # before it, whose log released that order and holds its reports.
        self.filled_under_the_first_run()
        second = self.fresh_run("engine.log", "run-2.log")
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.assertFalse(loop.conn.needs_reconciliation)
        self.settle(loop)
        self.assertEqual([e["type"] for e in second.inputs()], ["operator.run.approved"])
        # And a run after that one: the approvals chain back to the order.
        loop.close()
        third = self.fresh_run("run-2.log", "run-3.log")
        loop = self.loop(engine=third, engine_log=third.path)
        loop.start()
        self.settle(loop)
        self.assertFalse(loop.conn.needs_reconciliation)
        self.assertEqual([e["type"] for e in third.inputs()], ["operator.run.approved"])
        self.assertEqual(len(self.fake.placed), 1)

    def test_a_fill_the_engine_refused_is_not_sent_to_a_fresh_run_again(self):
        # IBKR made the trade whether or not the engine counted it, so the
        # report journal is seeded with it and IBKR's replay of the day's
        # executions records nothing (docs/manual/redelivery.md).
        class RefusesFills(dict):
            def get(self, input_id, default=None):
                if ":{}:".format(FILL_TYPE) not in input_id:
                    return super().get(input_id, default)
                return [{"type": "strategy.input.refused", "payload": {
                    "input_id": input_id, "input_type": FILL_TYPE, "reason": "refused by the test"}}]

        self.engine.decisions = RefusesFills(self.engine.decisions)
        self.filled_under_the_first_run()
        refused = [json.loads(line)["record"]["envelope"] for line in Path(self.engine_log).read_text().splitlines()
                   if '"type":"strategy.input.refused"' in line]
        self.assertEqual(len(refused), 2, "setup: both fills are recorded as refused")
        second = self.fresh_run("engine.log", "run-2.log")
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.settle(loop)
        loop.close()
        self.assertEqual([e["type"] for e in second.inputs()], ["operator.run.approved"])

    def test_a_fresh_run_never_sends_under_an_order_id_an_earlier_run_journalled(self):
        # IBKR's API order IDs restart low: after a restart IBKR may offer
        # the earlier run's order ID again as its next valid ID. The fresh
        # run's floor is above every order ID journalled for its client in
        # the runs read at start (docs/manual/paper-trading.md).
        self.filled_under_the_first_run()
        first_id = self.fake.placed[0][0]
        self.fake.next_order_id = 1
        second = self.fresh_run("engine.log", "run-2.log")
        own = released_order()
        own["payload"]["client_order_id"] = "tw-paper-2"
        second.decisions["session:2"] = [own]
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.assertEqual(loop.conn.next_order_id, 1)
        self.assertEqual(loop.conn.order_id_floor, first_id + 1)
        loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]},
                    SESSION_CLOSED, input_id="session:2")
        self.settle(loop)
        self.assertEqual([p[0] for p in self.fake.placed], [first_id, first_id + 1])
        # An order ID IBKR reports for this client after the connect, of an
        # order no run read at start journalled, raises the floor at once.
        loop.reports.on_record(OrderStatusReport(
            client_id=loop.config.client_id, broker_order_id=40, perm_id=None, client_order_id="tw-elsewhere", ibkr_status=None,
            lifecycle=None, filled=Decimal("0"), remaining=Decimal("3"), avg_fill_price=None,
            last_fill_price=None, ibkr_code=None, reason=None))
        self.assertEqual(loop.conn.order_id_floor, 41)
        loop.close()

    def test_the_adapter_reads_nothing_and_records_nothing_until_the_engine_is_listening(self):
        # The engine records a fresh run's Run approval before it opens its
        # socket. An adapter that read the log first would see a chain of one
        # run, and IBKR's replay of the earlier run's fills would be journalled
        # into the outbox as new inputs before the approval named that run.
        self.filled_under_the_first_run()
        starting = LoggedEngine(str(Path(self.dir.name) / "run-2.log"))

        def not_listening():
            raise EngineUnavailable("cannot connect to the engine's socket: not listening yet")
        loop = self.loop(engine=not_listening, engine_log=str(starting.path))
        with self.assertRaises(EngineUnavailable):
            loop.start()
        self.assertEqual(loop.outbox.load(), [])
        self.assertEqual(self.fake.placed[1:], [])
        self.assertTrue(loop.conn is None or loop.conn.needs_reconciliation)

    def test_an_approval_whose_final_hash_is_not_the_named_logs_stops_the_adapter(self):
        self.filled_under_the_first_run()
        second = self.fresh_run("engine.log", "run-2.log")
        # The earlier run's log holds another commit than the one approved.
        payload = {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]}
        raw = json.dumps(payload, separators=(",", ":"))
        self.engine.decide({"id": "session:late", "type": "market.session.closed", "envelope_version": 1,
                            "schema_version": 1, "event_time": SESSION_CLOSED, "recorded_at": SESSION_CLOSED,
                            "sequence": self.engine.next_sequence, "source": SOURCE,
                            "configuration_hash": CONFIGURATION_HASH, "strategy_version": STRATEGY_VERSION,
                            "payload": payload, "payload_hash": hashlib.sha256(raw.encode()).hexdigest()})
        loop = self.loop(engine=second, engine_log=second.path)
        with self.assertRaises(ResolveRefused) as caught:
            loop.start()
        self.assertIn("final record hash", str(caught.exception))
        self.assertEqual(loop.outbox.load(), [])

    def test_a_fresh_run_still_stops_on_an_execution_no_run_released(self):
        self.filled_under_the_first_run()
        self.fake.executions.append((contract(), execution(exec_id="0001f4e8.other.01.01", order_ref="tw-elsewhere",
                                                           order_id=40, perm_id=4444)))
        second = self.fresh_run("engine.log", "run-2.log")
        loop = self.loop(engine=second, engine_log=second.path)
        with self.assertRaises(ReconcileMismatch) as caught:
            loop.start()
        self.assertIn("tw-elsewhere", str(caught.exception))
        self.assertTrue(loop.conn.needs_reconciliation)

    def test_a_run_approval_naming_a_log_that_cannot_be_read_stops_the_adapter(self):
        self.filled_under_the_first_run()
        for name in ("missing.log", "../engine.log", "/tmp/engine.log", "sub/engine.log", ""):
            with self.subTest(previous_log=name):
                second = self.fresh_run(name, "run-{}.log".format(abs(hash(name))))
                loop = self.loop(engine=second, engine_log=second.path)
                try:
                    with self.assertRaises(ResolveRefused):
                        loop.start()
                finally:
                    loop.close()
                self.assertTrue(loop.conn is None or loop.conn.needs_reconciliation)

    def crash_awaiting_reply(self, input_id, commits):
        """The first run (engine.log) stops before the adapter has its reply to input_id."""
        loop = self.loop(engine=Unanswered(self.engine, commits=commits))
        self.fake.on_place = self.fake.accept
        loop.start()
        loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]},
                    SESSION_CLOSED, input_id=input_id)
        with self.assertRaises(EngineUnavailable):
            loop.step()
        loop.close()
        self.assertEqual(PendingInput(self.pending).load()["id"], input_id)

    def left_waiting_by_the_first_run(self, input_id, commits):
        """A fresh run is approved while the first run's input still awaits its reply."""
        self.crash_awaiting_reply(input_id, commits)
        return self.fresh_run("engine.log", "run-2.log")

    def test_a_pending_input_a_settlement_names_is_never_replayed_to_the_run_now_running(self):
        # Inject contradictory evidence, not a supported restart: a resume
        # can only continue the latest run (ADR 0027, the restart model).
        for case in ("run-record", "committed", "different-payload", "listed-entry", "drain-after-hold",
                     "damaged-refused"):
            with self.subTest(case=case):
                self.setUp()
                if case == "drain-after-hold":
                    self.left_awaiting_after_a_stop()
                    fake, loop = self.restarted_with_a_withheld_order_due_read(1)
                    engine = self.engine
                    received = len(engine.received)
                    loop.start()
                    self.assertEqual(len(engine.received), received + 1)
                    self.assertFalse(loop.ready())
                    self.assertEqual(fake.placed, [])
                else:
                    self.crash_awaiting_reply("session:" + ACCOUNT + ":" + "x" * 64, commits=case == "committed")
                    engine = LoggedEngine.resumed(self.engine_log, Path(self.dir.name) / "resumed.log")
                    fake = self.fake
                    loop = self.loop(engine=engine, engine_log=str(engine.path))

                pending = loop.pending
                waiting = pending.load()
                ident = waiting["id"]
                [queued] = [e for e in loop.outbox.load() if e["id"] == ident]
                if case == "listed-entry":
                    self.settle_as_resolve_does(self.envelope_of(loop, self.unjudged_copy()), [queued])
                elif case == "different-payload":
                    changed = dict(queued, payload=dict(queued["payload"], instrument_ids=["QQQ"]))
                    self.settle_as_resolve_does(self.envelope_of(loop, changed))
                else:
                    self.settle_as_resolve_does(waiting)
                if case == "damaged-refused":
                    Path(pending.refused_path).write_bytes(b"not JSON")

                # The held start already asked once. Only the replay after
                # the settlement appeared must be stopped (docs/manual/redelivery.md).
                before = saved_evidence(pending, loop.outbox, loop.delivery)
                received, placed = len(engine.received), len(fake.placed)
                with self.removals_watched() as spies, self.assertRaises(HandoverRecordInvalid) as caught:
                    if case == "drain-after-hold":
                        self.settle(loop)
                    else:
                        loop.start()
                message = str(caught.exception)
                shown = relay_module._shown_id(ident)
                if case == "run-record":
                    self.assertEqual(len(shown), 64)
                summary = "input {} is in .run-ended: replay stopped.".format(shown)
                warning = summary + " " + outbox_guard._CHECK_PENDING
                stop = outbox_guard._do_not_edit(pending, loop.outbox, loop.delivery)
                self.assertEqual(message, warning + " " + stop + ", " + pending.run_path)
                self.assertNotIn("\n", message)
                self.assertNotIn(ACCOUNT, message)
                self.assertNotIn("resolve --run-ended", message)
                self.assertNotIn(".refused", message)
                line = "adapter stopped: {}: {}".format(type(caught.exception).__name__, mask_accounts(message, ACCOUNT))
                self.assertIn(warning, line[:300])
                spies["exchange"].assert_not_called()
                self.assertEqual(saved_evidence(pending, loop.outbox, loop.delivery), before)
                self.assertIn(queued, loop.outbox.load())
                self.assertEqual(len(engine.received), received)
                self.assertEqual(len(fake.placed), placed)
                loop.close()

    def assert_replay_stopped(self, loop, reason):
        pending = loop.pending
        before = saved_evidence(pending, loop.outbox, loop.delivery)
        with self.removals_watched() as spies, self.assertRaises(HandoverRecordInvalid) as caught:
            loop.start()
        spies["exchange"].assert_not_called()
        self.assertEqual(self.engine.received, [])
        self.assertEqual(self.fake.placed, [])
        self.assertEqual(saved_evidence(pending, loop.outbox, loop.delivery), before)
        stop = outbox_guard._do_not_edit(pending, loop.outbox, loop.delivery)
        self.assertEqual(str(caught.exception), "{}: replay stopped. {} {}, {}".format(
            reason, outbox_guard._CHECK_PENDING, stop, pending.run_path))

    def test_a_pending_id_with_a_lone_surrogate_is_never_replayed(self):
        # Go reads the lone surrogate as the replacement character in the
        # settled ID (docs/manual/redelivery.md, "What can go wrong").
        for settled in ("event-\ufffd", None):
            with self.subTest(settled=settled):
                self.setUp()
                loop = self.loop()
                entry = self.unjudged_copy("event-\ud800")
                self.save_pending_entry(loop, entry)
                loop.outbox.append(entry)
                if settled is not None:
                    self.settle_as_resolve_does(self.envelope_of(loop, self.unjudged_copy(settled)))
                self.assert_replay_stopped(loop, "pending input ID must be nonempty UTF-8 text")

    def test_a_lone_surrogate_in_any_settled_input_or_listed_id_stops_replay(self):
        for case in ("input", "listed", "after-match"):
            with self.subTest(case=case):
                self.setUp()
                loop = self.loop()
                entry = self.unjudged_copy("event-\ufffd")
                self.save_pending_entry(loop, entry)
                loop.outbox.append(entry)
                first = entry if case == "after-match" else self.unjudged_copy("other")
                self.settle_as_resolve_does(self.envelope_of(loop, first))
                damaged = self.unjudged_copy("event-\udfff")
                if case == "listed":
                    self.settle_as_resolve_does(self.envelope_of(loop, self.unjudged_copy()),
                                                [self.unjudged_copy("listed"), damaged])
                else:
                    self.settle_as_resolve_does(self.envelope_of(loop, damaged))
                self.assert_replay_stopped(loop, "ID in .run-ended is not valid UTF-8 text")

    def assert_drain_stopped_for_invalid_id(self, loop, entry):
        self.assertIsNone(loop.pending.load())
        before = saved_evidence(loop.pending, loop.outbox, loop.delivery)
        with self.removals_watched() as spies, self.assertRaises(OutboxInvalid) as caught:
            spies["exchange"].side_effect = AssertionError("the drain tried to exchange an unchecked ID")
            loop.step()
        for spy in spies.values():
            spy.assert_not_called()
        self.assertEqual(self.engine.received, [])
        self.assertEqual(self.fake.placed, [])
        self.assertEqual(saved_evidence(loop.pending, loop.outbox, loop.delivery), before)
        self.assertIn(entry, loop.outbox.load())
        stop = outbox_guard._do_not_edit(loop.pending, loop.outbox, loop.delivery)
        self.assertEqual(str(caught.exception),
                         "outbox ID or an ID in .run-ended is not valid UTF-8 text, kept unsent: " + stop)

    def test_a_lone_surrogate_in_the_outbox_id_stops_the_drain_without_a_pending_input(self):
        loop = self.loop()
        entry = self.unjudged_copy("event-\ud800")
        settled = self.envelope_of(loop, self.unjudged_copy("event-\ufffd"))
        self.started_behind(loop, [settled], entry)
        self.assert_drain_stopped_for_invalid_id(loop, entry)

    def test_a_lone_surrogate_in_any_settled_input_or_listed_id_stops_the_drain(self):
        for case in ("input", "listed"):
            with self.subTest(case=case):
                self.setUp()
                loop = self.loop()
                entry = self.unjudged_copy("event-\ufffd")
                damaged = self.unjudged_copy("event-\udfff")
                if case == "input":
                    self.started_behind(loop, [self.envelope_of(loop, damaged)], entry)
                else:
                    # Even an exact match must stay queued until all IDs are safe
                    # (docs/manual/redelivery.md, "What can go wrong").
                    self.started_behind(loop, [self.envelope_of(loop, entry)], entry, listed=[damaged])
                self.assert_drain_stopped_for_invalid_id(loop, entry)

    def test_replay_refuses_an_empty_or_non_string_pending_id_before_looking_it_up(self):
        loop = self.loop()
        loop.start()
        waiting = self.save_pending_entry(loop, self.unjudged_copy())
        for ident in ("", 7, []):
            with self.subTest(ident=ident):
                loop.pending.save(dict(waiting, id=ident))
                with self.assertRaisesRegex(HandoverRecordInvalid, "pending input ID must be nonempty UTF-8 text"):
                    loop._settle_waiting()

    def test_an_interrupted_settlement_under_a_fresh_run_still_stops_as_an_earlier_runs_input(self):
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        received, placed = len(second.received), len(self.fake.placed)

        def settle():
            relay_module.resolve_run_ended(pending, "session:1", "a fresh run", str(second.path), today=SESSION)

        with mock.patch.object(Outbox, "strike_all", side_effect=OSError("disk full")):
            with self.assertRaisesRegex(OSError, "disk full"):
                settle()
        self.assertEqual([s["input"]["id"] for s in pending.run_ended()], ["session:1"])
        self.assertEqual(pending.load()["id"], "session:1")
        loop = self.loop(engine=second, engine_log=second.path)
        with self.assertRaisesRegex(EarlierRunInput, "awaits its reply from an earlier engine run") as stop:
            loop.start()
        self.assertTrue(loop.ready())
        self.assertIn("resolve --run-ended", str(stop.exception))
        loop.close()
        settle()
        self.assertIsNone(pending.load())
        self.assertEqual(len(pending.run_ended()), 1)
        self.assertEqual(len(second.received), received)
        self.assertEqual(len(self.fake.placed), placed)

    def test_an_earlier_runs_uncommitted_input_stops_a_fresh_run_for_a_person_and_is_never_sent_to_it(self):
        self.filled_under_the_first_run()
        placed = len(self.fake.placed)
        second = self.left_waiting_by_the_first_run("session:2", commits=False)
        loop = self.loop(engine=second, engine_log=second.path)
        with self.assertRaises(EarlierRunInput) as caught:
            loop.start()
        message = str(caught.exception)
        for part in ("session:2", "engine.log", "did not commit", "relay.py resolve --run-ended", self.pending,
                     str(second.path)):
            self.assertIn(part, message)
        loop.close()
        self.assertEqual([e["type"] for e in second.received], ["operator.run.approved"])
        self.assertEqual(len(self.fake.placed), placed)

    def test_an_earlier_runs_committed_reply_with_an_unsent_order_stops_naming_it_and_settles_without_sending(self):
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        loop = self.loop(engine=second, engine_log=second.path)
        with self.assertRaises(EarlierRunInput) as caught:
            loop.start()
        message = str(caught.exception)
        for part in ("session:1", "engine.log", "committed", "tw-paper-1", "never sent"):
            self.assertIn(part, message)
        loop.close()
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        self.assertIsNone(PendingInput(self.pending).load())
        settled = self.loop(engine=second, engine_log=second.path)
        settled.start()
        self.settle(settled)
        self.assertEqual(self.fake.placed, [], "an earlier run's released order is never sent by a fresh run")
        self.assertEqual([e["type"] for e in second.received], ["operator.run.approved"])
        self.assertEqual(settled.outbox.load(), [])
        recorded = PendingInput(self.pending).run_ended()
        self.assertEqual([(r["input"]["id"], r["refused"], r["unsent"]) for r in recorded],
                         [("session:1", "run ended", ["tw-paper-1"])])

    def settle_ended_run(self, *extra):
        return relay_main(["settle-ended-run", self.pending, "--journal", self.engine_log, "--by", "owner",
                           "--reason", "the run ended before the adapter sent it"] + list(extra))

    def test_settle_ended_run_records_each_order_the_ended_run_released_and_the_adapter_never_sent(self):
        # The owner's decision of 2026-10-22: an order the ended run released
        # and the adapter never sent is settled for the fresh run's approval,
        # with the adapter's evidence, and marked never sent so no relay ever
        # sends it; settling again writes nothing more (ADR 0019, amended
        # 2026-10-17, reading 4).
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        settle_ended_run(pending, self.engine_log, "owner", "the run ended before the adapter sent it",
                         now=lambda: datetime(2026, 10, 16, 21, 0, tzinfo=timezone.utc))
        # The line internal/restart ReadSettlements reads (cmd/operator's
        # test reads the same file).
        self.assertEqual(Path(pending.never_sent_path).read_text(encoding="utf-8"),
                         (TESTDATA / "never_sent.jsonl").read_text(encoding="utf-8"))
        self.assertEqual(self.settle_ended_run(), 0, "settling again is not refused")
        lines = pending.never_sent()
        self.assertEqual(len(lines), 1, "settled once, however often the command runs")
        line = lines[0]
        self.assertEqual((line["log"], line["run"], line["input_id"], line["evidence"]),
                         ("engine.log", run_identity(self.engine_log), "session:1", "unmarked"))
        self.assertEqual(line["retirement"], {
            "account_id": "DU0000001", "client_order_id": "tw-paper-1", "instrument_id": "SPY", "side": "buy",
            "quantity": 9, "limit_price": 401.5, "reason": "owner retired",
            "detail": "the run ended before the adapter sent it", "retired_by": "owner",
            "retired_at": line["retirement"]["retired_at"]})
        self.assertRegex(line["retirement"]["retired_at"], r"^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$")
        self.assertEqual(pending.handovers(), {"tw-paper-1": "never-sent"})
        # The fresh run's start still settles the input as run ended, and
        # nothing of it is ever sent.
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        settled = self.loop(engine=second, engine_log=second.path)
        settled.start()
        self.settle(settled)
        self.assertEqual(self.fake.placed, [])
        self.assertEqual(len(PendingInput(self.pending).never_sent()), 1, "the settlement is kept as evidence")
        # With nothing awaiting its reply, the run's records still settle the
        # order, once: the line is kept as it was.
        settled.close()
        self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(Path(pending.never_sent_path).read_text(encoding="utf-8"),
                         (TESTDATA / "never_sent.jsonl").read_text(encoding="utf-8"))

    def test_settle_ended_run_never_settles_an_order_the_adapter_may_have_sent(self):
        # Only an order the record leaves unmarked, or marks never sent, is
        # settled: one marked handed over, sent, or allowed to be sent again
        # may have reached IBKR (fail closed, AGENTS.md).
        # An order the relay recorded IBKR showing (at-broker) was sent, and
        # a never-sent mark no recorded decision of the owner's or the
        # adapter's backs is ambiguous: neither is ever settled.
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        for mark in ("sent", "handing-over", "resend:2026-10-16", "at-broker", "never-sent"):
            with self.subTest(mark=mark):
                pending.mark("tw-paper-1", mark)
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(self.settle_ended_run(), 0)
                self.assertEqual(pending.never_sent(), [])
                self.assertEqual(pending.handovers(), {"tw-paper-1": mark})
                if mark != "sent":
                    self.assertIn("tw-paper-1 not settled", printed.getvalue())
        pending.record_decision({"client_order_id": "tw-paper-1", "decision": "never-sent", "input_id": "session:1",
                                 "reason": "IBKR shows nothing", "at": "2026-10-16T20:30:00Z",
                                 "session_date": "2026-10-16"})
        self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual([(l["evidence"], l["retirement"]["client_order_id"]) for l in pending.never_sent()],
                         [("never-sent", "tw-paper-1")])

    def test_settle_ended_run_never_settles_an_order_the_relay_found_at_ibkr(self):
        # The relay's stop on a never-sent order IBKR shows (NeverSentAtBroker)
        # records the broker's word durably before it stops; a settlement of
        # the ended run then refuses the order, so the fresh run never sells
        # it a second time (fail closed, AGENTS.md).
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        pending.record_refusal("session:1", "tw-paper-1", "no contract ID")
        resolve(pending, "tw-paper-1", "never-sent", "IBKR shows nothing", today=SESSION)
        relay = relay_module.Relay(connect=lambda: self.engine, sender=SimpleNamespace(check=print, send=print),
                                   pending=pending, to_request=lambda order, session: order, today=lambda: SESSION,
                                   broker_orders=lambda: SimpleNamespace(open_orders=[SimpleNamespace(
                                       client_order_id="tw-paper-1")], executions=[]),
                                   limit_check=relay_module.UNCHECKED)
        with self.assertRaises(relay_module.NeverSentAtBroker):
            relay.exchange(pending.load())
        relay.close()
        self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(pending.never_sent(), [])

    def found_at_ibkr_stopped_after(self, write):
        """Retire session:1's order, then stop the relay as IBKR is found showing it, just after one write of the record.

        write names the write the stop follows: "decision" (the at-broker
        decision), "mark" (the at-broker mark) or "strike" (the queued
        retirements struck off). Returns the fresh run's engine.
        """
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        order = json.loads((TESTDATA / "paper_released.json").read_text())
        retire_order(pending, order, "session over", "its session is over", "adapter",
                     datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "session:1")
        self.assertEqual(len(self.queued_retirements()), 1)

        def after(real, applies):
            def wrapped(target, *args):
                real(target, *args)
                if applies(*args):
                    raise OSError("stopped after the {} was written".format(write))
            return wrapped
        cls, name, applies = {
            "decision": (PendingInput, "record_decision", lambda d: d.get("decision") == "at-broker"),
            "mark": (PendingInput, "mark", lambda cid, state: state == "at-broker"),
            "strike": (Outbox, "strike_all", lambda ids: bool(list(ids))),
        }[write]
        relay = relay_module.Relay(connect=lambda: self.engine, sender=SimpleNamespace(check=print, send=print),
                                   pending=pending, to_request=lambda order, session: order, today=lambda: SESSION,
                                   broker_orders=lambda: SimpleNamespace(open_orders=[SimpleNamespace(
                                       client_order_id="tw-paper-1")], executions=[]),
                                   limit_check=relay_module.UNCHECKED)
        with mock.patch.object(cls, name, after(getattr(cls, name), applies)):
            with self.assertRaises(OSError):
                relay.exchange(pending.load())
        relay.close()
        return second

    def queued_retirements(self):
        return [e for e in Outbox(self.pending + OUTBOX_SUFFIX).load() if e["event_type"] == "execution.order.retired"]

    # A retirement queued in the outbox whose releasing input is no longer
    # awaiting its reply is checked at IBKR again just before it is sent
    # (ADR 0026, amended 2026-10-22, "The adapter", and its note of
    # 2026-12-26; ADR 0025 point 5).
    def queue_cleared_retirement(self, input_id="session:0", form="plain", mark=None):
        """Queue a retirement of tw-paper-1 as retire_order does, with no input awaiting its reply; the outbox's bytes.

        The state the adapter is in once the releasing input is settled:
        PendingInput.clear has removed the hand-over record with the input, so
        the order has no mark, unless mark is given.
        """
        pending = PendingInput(self.pending)
        order = json.loads((TESTDATA / "paper_released.json").read_text())
        at = datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc)
        named = "order-retired:tw-paper-1:" + str(input_id)
        retire_order(pending, order, "session over", "its session is over", "adapter", at, SESSION, input_id,
                     entry_id=named if form == "input_named" else None)
        if form == "both_forms":
            outbox = Outbox(self.pending + OUTBOX_SUFFIX)
            [queued] = outbox.load()
            outbox.append(dict(queued, id=named))
        self.assertIsNone(pending.load())
        if mark is None:
            os.remove(pending.handover_path)
            self.assertEqual(pending.handovers(), {})
        else:
            self.assertEqual(pending.handovers(), {"tw-paper-1": mark})
        return Path(self.pending + OUTBOX_SUFFIX).read_bytes()

    def delivered_retirements(self, engine=None):
        return [e["id"] for e in (engine or self.engine).received if e["type"] == "execution.order.retired"]

    def at_broker_decisions(self):
        return [d for d in PendingInput(self.pending).decisions()
                if d.get("client_order_id") == "tw-paper-1" and d.get("decision") == "at-broker"]

    def assert_stops_at_it(self, fake, outbox, input_id, seen):
        """seen: "read" when the check's own read found the tag, "record" when the record alone stops it, unread."""
        loop = self.loop(fake=fake)
        try:
            with self.assertRaises(relay_module.NeverSentAtBroker) as stopped:
                loop.start()
                self.settle(loop, steps=5)
        finally:
            loop.close()
        wordings = {"read": "but IBKR shows", "record": "the adapter's record says"}
        self.assertIn(wordings[seen], str(stopped.exception))
        self.assertNotIn(wordings["record" if seen == "read" else "read"], str(stopped.exception))
        self.assertEqual(self.delivered_retirements(), [])
        self.assertEqual(fake.placed, [])
        self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox, "the retirement is kept, unsent")
        self.assertEqual(PendingInput(self.pending).handovers(), {"tw-paper-1": "at-broker"})
        self.assertEqual([d.get("input_id") for d in self.at_broker_decisions()], [input_id])
        return loop

    def test_a_queued_retirement_is_checked_at_ibkr_before_it_is_sent(self):
        # Every case shows the order only from the check's own read on
        # (ShowsOnTheRelaysRead): the start's reconcile read showed nothing,
        # so a check that judged the reconcile's read would send it.
        cases = {"open": ("open", "plain", "session:0"), "cancelled_row": ("cancelled_row", "plain", "session:0"),
                 "execution_only": ("execution_only", "plain", "session:0"),
                 "input_named": ("open", "input_named", "session:0"), "both_forms": ("open", "both_forms", "session:0"),
                 "input_less": ("open", "plain", None)}
        for name, (show, form, input_id) in cases.items():
            with self.subTest(case=name):
                self.setUp()
                outbox = self.queue_cleared_retirement(input_id, form)
                fake = ShowsOnTheRelaysRead("tw-paper-1", show)
                fake.summary = list(SUMMARY)
                loop = self.assert_stops_at_it(fake, outbox, input_id, "read")
                self.assertNotIn("tw-paper-1", {r.client_order_id for r in loop._last_broker.open_orders}
                                 | {r.client_order_id for r in loop._last_broker.executions},
                                 "the reconcile's read showed nothing: the stop came from the check's own read")
                if form == "both_forms":
                    # The owner's --sent strikes every retirement of the
                    # order, in either form (ADR 0026, note of 2026-12-26).
                    self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                                 "IBKR shows it working"]), 0)
                    self.assertEqual(self.queued_retirements(), [])
                    loop = self.loop()
                    loop.start()
                    self.settle(loop, steps=5)
                    loop.close()
                    self.assertEqual(self.delivered_retirements(), [])
        with self.subTest(case="nothing_shown"):
            self.setUp()
            self.queue_cleared_retirement()
            loop = self.loop()
            loop.start()
            self.settle(loop, steps=5)
            loop.close()
            self.assertEqual(self.delivered_retirements(), ["order-retired:tw-paper-1"])
            self.assertEqual(self.fake.calls.count(("req_all_open_orders",)), 4,
                             "one read at the check beyond the start's reconcile")
            self.assertEqual(self.queued_retirements(), [])

    def test_a_queued_retirement_waits_until_ibkr_can_be_read_on_a_reconciled_link(self):
        for name, cls in (("disconnected", DropsOnTheRelaysOrderRead),
                          ("lost_and_restored_during_the_read", LosesIbkrOnTheRelaysOrderRead)):
            with self.subTest(case=name):
                self.setUp()
                self.queue_cleared_retirement()
                fake = cls()
                fake.summary = list(SUMMARY)
                loop = self.loop(fake=fake)
                loop.start()
                loop.step()
                self.assertEqual(self.delivered_retirements(), [], "held: nothing is judged on that read")
                self.assertEqual(len(self.queued_retirements()), 1)
                self.assertEqual(PendingInput(self.pending).handovers(), {}, "a hold writes no mark")
                self.settle(loop, steps=10)
                loop.close()
                self.assertEqual(self.delivered_retirements(), ["order-retired:tw-paper-1"],
                                 "checked again on a fresh read once reconciled, then sent once")
        with self.subTest(case="lost_and_restored_list_ended"):
            # The read completes, but the link changed under it: discarded.
            self.setUp()
            outbox = self.queue_cleared_retirement()
            fake = LosesAndRestoresIbkrWithinTheRelaysOrderRead()
            fake.summary = list(SUMMARY)
            loop = self.loop(fake=fake)
            loop.start()
            loop.step()
            self.assertEqual(self.delivered_retirements(), [], "a read the link changed under is not judged")
            self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox)
            self.assertEqual(self.at_broker_decisions(), [])
            self.settle(loop, steps=10)
            loop.close()
            self.assertEqual(self.delivered_retirements(), ["order-retired:tw-paper-1"])
        with self.subTest(case="not_reconciled"):
            self.setUp()
            outbox = self.queue_cleared_retirement()
            loop = self.loop()
            loop.start()
            real = loop.relay.check_queued_retirement
            calls = []

            def unreconciled_first(entry):
                calls.append(entry["id"])
                if len(calls) == 1:
                    loop.conn.require_reconciliation()
                return real(entry)
            loop.relay.check_queued_retirement = unreconciled_first
            reads = len(self.fake.called("req_all_open_orders"))
            loop.step()
            self.assertEqual(self.delivered_retirements(), [], "held: no read on a link not reconciled")
            self.assertEqual(len(self.fake.called("req_all_open_orders")), reads, "nothing is read at IBKR")
            self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox)
            self.settle(loop, steps=10)
            loop.close()
            self.assertEqual(self.delivered_retirements(), ["order-retired:tw-paper-1"])
        with self.subTest(case="settle_read_on_a_restored_link"):
            # An input awaiting its reply is judged through the same read:
            # one the link changed under holds it, asked for again once
            # the link is reconciled.
            self.setUp()
            fake = LosesAndRestoresIbkrWithinTheRelaysOrderRead()
            fake.summary = list(SUMMARY)
            fake.on_place = fake.accept
            loop = self.loop(fake)
            loop.start()
            self.session_closed(loop)
            loop.step()
            self.assertEqual(fake.placed, [])
            self.assertIsNotNone(PendingInput(self.pending).load(), "the input is held on disk, not judged")
            self.settle(loop)
            loop.close()
            self.assertEqual(len(fake.placed), 1)
            self.assertIsNone(PendingInput(self.pending).load())

    def test_a_queued_retirement_whose_ibkr_read_is_cut_off_is_held_and_counted(self):
        for what in ("executions", "open-orders"):
            with self.subTest(case=what.replace("-", "_") + "_unended"):
                self.setUp()
                outbox = self.queue_cleared_retirement()
                fake, loop = self.order_due_read(what)
                loop.step()
                self.assertEqual(fake.withheld, 0)
                self.assertEqual(self.delivered_retirements(), [], "held on a read not ended")
                self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox)
                self.assertTrue(loop.conn.needs_reconciliation)
                self.settle(loop, steps=20)
                loop.close()
                self.assertEqual(self.delivered_retirements(), ["order-retired:tw-paper-1"],
                                 "sent once, after a complete read")
        with self.subTest(case="three_cut_offs_stop"):
            self.setUp()
            outbox = self.queue_cleared_retirement()
            fake, loop = self.order_due_read(withheld=RECONCILE_CUTOFFS)
            with self.assertRaises(ReconcileIncomplete):
                self.settle(loop, steps=20)
            loop.close()
            self.assertEqual(self.delivered_retirements(), [])
            self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox)
        with self.subTest(case="cutoff_count_kept"):
            # A cut-off stays counted through a check held on a link not
            # reconciled; only a read kept ends the run of cut-offs.
            self.setUp()
            self.queue_cleared_retirement()
            fake, loop = self.order_due_read()
            loop.step()
            self.assertEqual(loop._order_due_cutoffs, 1)
            real = loop.relay.check_queued_retirement
            calls = []

            def unreconciled_first(entry):
                calls.append(entry["id"])
                if len(calls) == 1:
                    loop.conn.require_reconciliation()
                return real(entry)
            loop.relay.check_queued_retirement = unreconciled_first
            while not calls:
                loop.step()
            self.assertEqual(self.delivered_retirements(), [])
            self.assertEqual(loop._order_due_cutoffs, 1, "a check held before its read leaves the cut-off counted")
            self.settle(loop, steps=10)
            loop.close()
            self.assertEqual(self.delivered_retirements(), ["order-retired:tw-paper-1"])
            self.assertEqual(loop._order_due_cutoffs, 0, "reset by the read kept")
        with self.subTest(case="cutoff_count_kept_through_a_read_the_link_changed_under"):
            # A read that completes on a link that changed under it is
            # discarded after it is made, and it too leaves the cut-offs
            # counted (RECONCILE_CUTOFFS; ADR 0025 point 5).
            self.setUp()
            self.queue_cleared_retirement()
            fake, loop = self.order_due_read()
            loop.step()
            self.assertEqual((loop._order_due_cutoffs, loop._reconcile_cutoffs), (1, 1))
            real_check = loop.relay.check_queued_retirement
            real_read = loop_module.collect_broker_orders
            calls = []

            def changed_under(conn):
                broker = real_read(conn)
                conn.link_changes += 1
                return broker

            def link_changed_first(entry):
                calls.append(entry["id"])
                if len(calls) > 1:
                    return real_check(entry)
                with mock.patch.object(loop_module, "collect_broker_orders", changed_under):
                    return real_check(entry)
            loop.relay.check_queued_retirement = link_changed_first
            while not calls:
                loop.step()
            self.assertEqual(self.delivered_retirements(), [])
            self.assertTrue(loop.conn.needs_reconciliation, "the read is discarded")
            self.assertEqual((loop._order_due_cutoffs, loop._reconcile_cutoffs), (1, 1),
                             "a read discarded after it is made leaves the cut-offs counted")
            self.settle(loop, steps=10)
            loop.close()
            self.assertEqual(self.delivered_retirements(), ["order-retired:tw-paper-1"])
            self.assertEqual((loop._order_due_cutoffs, loop._reconcile_cutoffs), (0, 0), "reset by the read kept")
        with self.subTest(case="nightly_window"):
            self.setUp()
            self.received = datetime(2026, 11, 18, 5, 30, tzinfo=timezone.utc)
            outbox = self.queue_cleared_retirement()
            holder = {}
            fake, loop = self.order_due_read(
                today=lambda: (holder["loop"]._now() if holder else self.received).astimezone(NEW_YORK).date())
            holder["loop"] = loop
            start = self.clock.now
            loop._now = lambda: self.received + timedelta(seconds=self.clock.now - start)
            waits = []

            def sleep(seconds):
                waits.append(seconds)
                self.assertEqual(self.delivered_retirements(), [])
                self.clock.now += seconds
            loop._sleep = sleep
            loop.conn._sleep = sleep
            loop.step()
            self.assertEqual(len(waits), 1, "it waits once, through the window")
            self.assertGreater(waits[0], 1700)
            self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox)
            self.settle(loop, steps=20)
            loop.close()
            self.assertEqual(self.delivered_retirements(), ["order-retired:tw-paper-1"])
            self.assertEqual(loop._reconcile_cutoffs, 0)

    def test_a_queued_retirement_whose_ibkr_read_fails_stops_with_it_kept(self):
        from orders import OpenOrdersUnsettled
        for err in (ValueError("a row whose numbers cannot be read"), AccountNotNamed("no account"),
                    OpenOrdersUnsettled("the lists disagree")):
            with self.subTest(error=type(err).__name__):
                self.setUp()
                outbox = self.queue_cleared_retirement()
                loop = self.loop()
                try:
                    loop.start()
                    with mock.patch.object(loop_module, "collect_broker_orders", side_effect=err):
                        with self.assertRaises(type(err)):
                            self.settle(loop, steps=5)
                finally:
                    loop.close()
                self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox)
                self.assertEqual(self.at_broker_decisions(), [])
                self.assertEqual(self.delivered_retirements(), [])

    def test_a_queued_retirement_stopped_part_way_through_its_check_is_never_sent(self):
        for write in ("after_read", "after_decision", "after_mark"):
            with self.subTest(stopped=write):
                self.setUp()
                outbox = self.queue_cleared_retirement()
                fake = ShowsOnTheRelaysRead("tw-paper-1")
                fake.summary = list(SUMMARY)
                loop = self.loop(fake=fake)
                if write == "after_read":
                    target = mock.patch.object(relay_module, "_record_found_at_broker",
                                               side_effect=OSError("stopped after the read"))
                else:
                    cls, name, applies = {
                        "after_decision": (PendingInput, "record_decision", lambda d: d.get("decision") == "at-broker"),
                        "after_mark": (PendingInput, "mark", lambda cid, state: state == "at-broker"),
                    }[write]
                    real = getattr(cls, name)

                    def wrapped(target, *args, real=real, applies=applies):
                        real(target, *args)
                        if applies(*args):
                            raise OSError("stopped " + write)
                    target = mock.patch.object(cls, name, wrapped)
                try:
                    with target, self.assertRaises(OSError):
                        loop.start()
                        self.settle(loop, steps=5)
                finally:
                    loop.close()
                self.assertEqual(self.delivered_retirements(), [])
                # Restarted with IBKR showing nothing.
                if write == "after_read":
                    loop = self.loop()
                    loop.start()
                    self.settle(loop, steps=5)
                    loop.close()
                    self.assertEqual(self.delivered_retirements(), ["order-retired:tw-paper-1"])
                else:
                    # Stopped after the decision, the order has no mark (the
                    # hand-over record went with its input): the record still
                    # wins, and the check writes the mark --sent then reads.
                    self.assertEqual(PendingInput(self.pending).handovers(),
                                     {} if write == "after_decision" else {"tw-paper-1": "at-broker"})
                    self.assert_stops_at_it(self.gateway(), outbox, "session:0", "record")
                    self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                                 "IBKR shows it working"]), 0)
                    self.assertEqual(PendingInput(self.pending).handovers(), {"tw-paper-1": "sent"})
                    self.assertEqual(self.queued_retirements(), [])

    def test_a_queued_retirement_found_at_ibkr_stops_at_every_start_until_sent(self):
        outbox = self.queue_cleared_retirement()
        fake = ShowsOnTheRelaysRead("tw-paper-1")
        fake.summary = list(SUMMARY)
        self.assert_stops_at_it(fake, outbox, "session:0", "read")
        # Restarted by anyone, with IBKR showing it or not: the record wins,
        # with no read and no new write.
        for shows in (True, False):
            fake = self.gateway()
            if shows:
                fake.open_orders = [(7, contract(), order(order_ref="tw-paper-1", action="BUY", total_quantity="9",
                                                          order_type="LMT", lmt_price=401.5),
                                     SimpleNamespace(status="Submitted"))]
            self.assert_stops_at_it(fake, outbox, "session:0", "record")
        # A report on the order recorded behind the kept retirement waits
        # behind it too: the start reaches the retirement first and stops,
        # with neither delivered (docs/manual/ibkr-adapter.md).
        Outbox(self.pending + OUTBOX_SUFFIX).append({
            "id": "ibkr:execution.order.lifecycle:behind", "event_type": LIFECYCLE_TYPE, "schema_version": 2,
            "event_time": "2026-10-16T20:31:00Z",
            "payload": {"client_order_id": "tw-paper-1", "status": "canceled", "occurred_at": "2026-10-16T20:31:00Z"}})
        behind = Path(self.pending + OUTBOX_SUFFIX).read_bytes()
        self.assert_stops_at_it(self.gateway(), behind, "session:0", "record")
        self.assertEqual([e["type"] for e in self.engine.received if e["type"] == LIFECYCLE_TYPE], [],
                         "the report behind the kept retirement is not delivered")

    def test_a_queued_retirement_found_at_ibkr_is_settled_by_sent_with_no_input_waiting(self):
        outbox = self.queue_cleared_retirement()
        fake = ShowsOnTheRelaysRead("tw-paper-1")
        fake.summary = list(SUMMARY)
        self.assert_stops_at_it(fake, outbox, "session:0", "read")
        self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                     "IBKR shows it working"]), 0)
        self.assertEqual(PendingInput(self.pending).handovers(), {"tw-paper-1": "sent"})
        self.assertEqual(self.queued_retirements(), [])
        loop = self.loop()
        loop.start()
        self.settle(loop, steps=5)
        loop.close()
        self.assertEqual(self.delivered_retirements(), [])

    def test_a_queued_retirement_found_at_ibkr_stops_again_after_sent_stopped_part_way(self):
        # The owner's --sent recorded its decision and stopped before its
        # strike: the relay writes nothing over it and stops; --sent run
        # again finishes it (ADR 0026, note of 2026-12-26).
        outbox = self.queue_cleared_retirement()
        fake = ShowsOnTheRelaysRead("tw-paper-1")
        fake.summary = list(SUMMARY)
        self.assert_stops_at_it(fake, outbox, "session:0", "read")
        with mock.patch.object(Outbox, "strike_all", side_effect=OSError("stopped before the strike")):
            with self.assertRaises(OSError):
                relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason", "IBKR shows it working"])
        self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox)
        decisions = [d["decision"] for d in PendingInput(self.pending).decisions()
                     if d.get("client_order_id") == "tw-paper-1"]
        self.assertEqual(decisions[-2:], ["at-broker", "sent"])
        self.assert_stops_at_it(self.gateway(), outbox, "session:0", "record")
        self.assertEqual([d["decision"] for d in PendingInput(self.pending).decisions()
                          if d.get("client_order_id") == "tw-paper-1"], decisions, "nothing written over it")
        self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                     "IBKR shows it working"]), 0)
        self.assertEqual([d["decision"] for d in PendingInput(self.pending).decisions()
                          if d.get("client_order_id") == "tw-paper-1"].count("sent"), 1)
        self.assertEqual(PendingInput(self.pending).handovers(), {"tw-paper-1": "sent"})
        self.assertEqual(self.queued_retirements(), [])

    def test_an_urgent_named_retirement_queued_in_the_drain_of_its_extra_snapshot_is_checked_at_ibkr(self):
        # The form named after an extra snapshot's input (urgent_snapshot
        # ID_SUFFIX) is queued and drained in the same turn, before any
        # later turn's _drop_unsent: it is checked as any other.
        fake = ShowsOnTheRelaysRead("tw-paper-1")
        fake.summary = list(SUMMARY)
        loop = self.loop(fake=fake)
        input_id = "alarm:1" + ID_SUFFIX
        queued = []

        def urgent_step(held, read):
            if queued:
                return False
            pending = PendingInput(self.pending)
            order = json.loads((TESTDATA / "paper_released.json").read_text())
            retire_order(pending, order, "session over", "its session is over", "adapter",
                         datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, input_id,
                         entry_id="order-retired:tw-paper-1:" + input_id)
            queued.append(Path(self.pending + OUTBOX_SUFFIX).read_bytes())
            return True
        try:
            loop.start()
            loop.urgent.step = urgent_step
            with self.assertRaises(relay_module.NeverSentAtBroker):
                self.settle(loop, steps=3)
        finally:
            loop.close()
        self.assertEqual(self.delivered_retirements(), [])
        self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), queued[0], "kept, unsent")
        self.assertEqual(PendingInput(self.pending).handovers(), {"tw-paper-1": "at-broker"})
        self.assertEqual([d.get("input_id") for d in self.at_broker_decisions()], [input_id])

    def test_an_urgent_named_retirement_left_queued_outlives_the_extra_snapshots_clean_up(self):
        # The extra snapshot's clean-up (AdapterLoop._drop_unsent) strikes
        # its own inputs left queued, but never a retirement named after one:
        # struck, the engine would hold a never-sent order as working. It is
        # checked at IBKR as any other: held, it waits; shown, every start
        # stops at it (ADR 0026, amended 2026-10-22, "The adapter", and its
        # note of 2026-12-26; fail closed, AGENTS.md).
        input_id = "alarm:1" + ID_SUFFIX
        named = "order-retired:tw-paper-1:" + input_id
        with self.subTest(case="nothing_shown"):
            self.setUp()
            self.queue_cleared_retirement(input_id, "input_named")
            loop = self.loop()
            loop.start()
            self.settle(loop, steps=5)
            loop.close()
            self.assertEqual(self.delivered_retirements(), [named])
            self.assertEqual(self.queued_retirements(), [])
        with self.subTest(case="held"):
            self.setUp()
            outbox = self.queue_cleared_retirement(input_id, "input_named")
            fake = DropsOnTheRelaysOrderRead()
            fake.summary = list(SUMMARY)
            loop = self.loop(fake=fake)
            loop.start()
            loop.step()
            self.assertEqual(self.delivered_retirements(), [])
            self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox, "held, not struck")
            self.settle(loop, steps=10)
            loop.close()
            self.assertEqual(self.delivered_retirements(), [named], "checked again once reconciled, then sent once")
        with self.subTest(case="shown"):
            self.setUp()
            outbox = self.queue_cleared_retirement(input_id, "input_named")
            for seen in ("read", "record"):
                fake = ShowsOnTheRelaysRead("tw-paper-1")
                fake.summary = list(SUMMARY)
                self.assert_stops_at_it(fake, outbox, input_id, seen)
            self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                         "IBKR shows it working"]), 0)
            self.assertEqual(self.queued_retirements(), [])

    def test_a_report_on_an_order_whose_retirement_was_delivered_reaches_the_engine_and_stops_the_adapter(self):
        # The adapter's side of the backstop when the check passed and the
        # order appears after: its execution is forwarded to the engine,
        # whose refusal of a report on a retired order stops the adapter
        # (EngineRejected; ADR 0026, note of 2026-12-26).
        self.queue_cleared_retirement()
        engine = self.engine
        forwarded = []

        class RefusesReportsOnTheRetiredOrder:
            def __call__(self):
                return self

            def decide(self, envelope):
                if envelope["type"] == FILL_TYPE:
                    forwarded.append(envelope)
                    raise EngineRejected("invalid", "execution report for retired order tw-paper-1")
                return engine.decide(envelope)
        fake = self.gateway()
        loop = self.loop(fake=fake, engine=RefusesReportsOnTheRetiredOrder())
        try:
            loop.start()
            self.settle(loop, steps=5)
            self.assertEqual(self.delivered_retirements(engine), ["order-retired:tw-paper-1"])
            fake.open_orders = [(7, contract(), order(order_ref="tw-paper-1", action="BUY", total_quantity="9",
                                                      order_type="LMT", lmt_price=401.5),
                                 SimpleNamespace(status="Submitted"))]
            with self.assertRaises(EngineRejected):
                fake.fill(7, shares="9", price=401.25, exec_id="0001f4e8.paper.01.01", cum_qty="9",
                          time="20261017 09:30:01 US/Eastern")
                self.settle(loop, steps=10)
        finally:
            loop.close()
        self.assertEqual([e["payload"].get("client_order_id") for e in forwarded], ["tw-paper-1"])

    def test_a_pending_retirement_is_asked_for_again_byte_for_byte(self):
        # A stated limit (ADR 0027 section 4): a retirement already sent and
        # awaiting its reply is asked for again as saved, with no IBKR read
        # beyond the reconcile's; the engine's refusal of a later venue
        # report is the backstop.
        self.queue_cleared_retirement()
        loop = self.loop(engine=Unanswered(self.engine, commits=False))
        try:
            loop.start()
            with contextlib.suppress(EngineUnavailable):
                self.settle(loop, steps=3)
        finally:
            loop.close()
        saved = PendingInput(self.pending).load()
        self.assertEqual(saved["id"], "order-retired:tw-paper-1")
        fake = ShowsOnTheRelaysRead("tw-paper-1")
        fake.summary = list(SUMMARY)
        loop = self.loop(fake=fake)
        loop.start()
        self.settle(loop, steps=5)
        loop.close()
        self.assertEqual(fake.reads, 3, "no IBKR read after the reconcile's")
        [asked] = [e for e in self.engine.received if e["type"] == "execution.order.retired"]
        self.assertEqual(asked, saved)

    def test_a_queued_retirement_the_relay_cannot_name_stops_before_it_is_sent(self):
        def malformed(pending):
            outbox = Outbox(self.pending + OUTBOX_SUFFIX)
            [e] = outbox.load()
            Path(outbox.path).unlink()
            e["payload"]["quantity"] = 0
            outbox.append(e)

        def no_decision(pending):
            Path(pending.decisions_path).unlink()

        def other_input(pending):
            outbox = Outbox(self.pending + OUTBOX_SUFFIX)
            [e] = outbox.load()
            Path(outbox.path).unlink()
            outbox.append(dict(e, id="order-retired:tw-paper-1:other:1"))

        def last_decision_resend(pending):
            pending.record_decision({"client_order_id": "tw-paper-1", "decision": "resend", "input_id": None,
                                     "reason": "by hand", "at": "2026-10-16T20:40:00Z", "session_date": "2026-10-16"})

        def mark_handing_over(pending):
            pending.mark("tw-paper-1", "handing-over")
        # The shape is checked first (OutboxInvalid); a well-formed entry the
        # record does not match is refused by the closed table
        # (HandoverRecordInvalid). Each stops at the check itself, after the
        # start's reconcile (three open-order reads) and before any read of
        # its own.
        not_a_retirement = (OutboxInvalid, "is named or typed as a retirement but is not one")
        not_matched = (HandoverRecordInvalid, "does not match it to one order and its retiring input")
        for change, (error, text) in ((malformed, not_a_retirement), (no_decision, not_matched),
                                      (other_input, not_matched), (last_decision_resend, not_matched),
                                      (mark_handing_over, not_matched)):
            with self.subTest(case=change.__name__):
                self.setUp()
                self.queue_cleared_retirement()
                change(PendingInput(self.pending))
                outbox = Path(self.pending + OUTBOX_SUFFIX).read_bytes()
                loop = self.loop()
                try:
                    with self.assertRaises(error) as caught:
                        loop.start()
                        self.settle(loop, steps=5)
                finally:
                    loop.close()
                self.assertIn(text, str(caught.exception))
                self.assertIn("leave the adapter stopped, change no file", str(caught.exception))
                self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox)
                self.assertEqual(self.delivered_retirements(), [])
                self.assertEqual(self.fake.calls.count(("req_all_open_orders",)), 3,
                                 "nothing is read at IBKR at the check")
        with self.subTest(case="damaged_decisions"):
            # A decisions file that cannot be read stops the start before
            # anything is drained (already so before this check).
            self.setUp()
            self.queue_cleared_retirement()
            with open(PendingInput(self.pending).decisions_path, "a") as f:
                f.write("{not json\n")
            outbox = Path(self.pending + OUTBOX_SUFFIX).read_bytes()
            loop = self.loop()
            try:
                with self.assertRaises(HandoverRecordInvalid):
                    loop.start()
                    self.settle(loop, steps=5)
            finally:
                loop.close()
            self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), outbox)
            self.assertEqual(self.delivered_retirements(), [])

    def test_a_stop_after_any_write_of_the_at_broker_record_leaves_the_order_refused_by_settle_ended_run(self):
        # The broker's word is written durably first (the decision, then the
        # mark) and the queued retirements are struck off last, so a stop or
        # a failed write after any one write leaves the order readable as at
        # the broker: settle-ended-run refuses it, an earlier run's input
        # counts it sent, and the next start, even with IBKR no longer
        # showing it, finishes the record and stops at it with no retirement
        # of it left to reach an engine (fail closed, AGENTS.md; ADR 0026,
        # amended 2026-10-22, "The adapter").
        for write in ("decision", "mark", "strike"):
            with self.subTest(stopped_after=write):
                self.setUp()
                second = self.found_at_ibkr_stopped_after(write)
                pending = PendingInput(self.pending)
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(self.settle_ended_run(), 0)
                self.assertEqual(pending.never_sent(), [])
                self.assertIn("order tw-paper-1 not settled", printed.getvalue())
                ended = relay_module.earlier_run(pending, str(second.path))
                self.assertEqual(ended.unsent, (), "an order the relay found at IBKR was sent")
                restarted = relay_module.Relay(
                    connect=lambda: self.engine, sender=SimpleNamespace(check=print, send=print), pending=pending,
                    to_request=lambda order, session: order, today=lambda: SESSION,
                    broker_orders=lambda: SimpleNamespace(open_orders=[], executions=[]),
                    limit_check=relay_module.UNCHECKED)
                with self.assertRaises(relay_module.NeverSentAtBroker):
                    restarted.exchange(pending.load())
                restarted.close()
                self.assertEqual(pending.handovers(), {"tw-paper-1": "at-broker"})
                self.assertEqual(self.queued_retirements(), [], "no retirement of an order IBKR showed is queued")

    def test_marking_sent_an_order_stopped_at_the_broker_strikes_any_retirement_of_it_still_queued(self):
        # A stop after the at-broker mark and before the strike leaves a
        # retirement queued; the owner's --sent strikes it first, so it never
        # reaches the engine once the order is marked sent (ADR 0026, amended
        # 2026-10-22, "The adapter"; fail closed, AGENTS.md).
        self.found_at_ibkr_stopped_after("mark")
        self.assertEqual(len(self.queued_retirements()), 1)
        self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                     "IBKR shows it working"]), 0)
        self.assertEqual(PendingInput(self.pending).handovers(), {"tw-paper-1": "sent"})
        self.assertEqual(self.queued_retirements(), [])

    def test_marking_sent_a_never_sent_order_records_the_decision_before_it_strikes_any_queued_retirement(self):
        # --sent on an order marked never sent records the owner's finding
        # first and strikes its queued retirements after, mirroring the
        # at-broker record: a failure between the two leaves the order no
        # settlement reads as never sent, and running --sent again finishes
        # (ADR 0026, amended 2026-10-22, "The adapter"; fail closed, AGENTS.md).
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        order = json.loads((TESTDATA / "paper_released.json").read_text())
        retire_order(pending, order, "session over", "its session is over", "adapter",
                     datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "session:1")
        self.assertEqual(len(self.queued_retirements()), 1)
        real = Outbox.strike_all

        def failing(outbox, ids):
            if list(ids):
                raise OSError("the disk failed before the strike")
            real(outbox, ids)
        with mock.patch.object(Outbox, "strike_all", failing):
            with self.assertRaises(OSError):
                resolve(pending, "tw-paper-1", "sent", "IBKR shows it working", today=SESSION)
        self.assertEqual(pending.decisions()[-1]["decision"], "sent")
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(pending.never_sent(), [])
        self.assertIn("order tw-paper-1 not settled", printed.getvalue())
        self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                     "IBKR shows it working"]), 0)
        self.assertEqual(pending.handovers(), {"tw-paper-1": "sent"})
        self.assertEqual(self.queued_retirements(), [])

    def test_a_sent_decision_for_an_earlier_input_does_not_stop_sent_recording_one_for_the_input_awaiting(self):
        # --sent skips its own decision only when the last decision for the
        # order is one recorded for the input awaiting its reply (_last_decided):
        # a sent decision of input A does not stand for input B's, so B's
        # decision is recorded whatever the mark it was settled under, and
        # settle-ended-run reads each input's own decisions (ADR 0026, amended
        # 2026-10-22, "The adapter"; fail closed, AGENTS.md).
        for mark in ("never-sent", "at-broker"):
            with self.subTest(mark=mark):
                self.setUp()
                self.left_waiting_by_the_first_run("session:B", commits=True)
                pending = PendingInput(self.pending)
                order = json.loads((TESTDATA / "paper_released.json").read_text())
                retire_order(pending, order, "session over", "its session is over", "adapter",
                             datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "session:B")
                pending.record_decision({"client_order_id": order["client_order_id"], "decision": "sent",
                                         "reason": "IBKR shows it working", "at": "2026-10-16T20:31:00+00:00",
                                         "session_date": SESSION.isoformat(), "input_id": "session:A"})
                pending.mark(order["client_order_id"], mark)
                resolve(pending, order["client_order_id"], "sent", "IBKR shows it working", today=SESSION)
                decided = [(d["decision"], d.get("input_id")) for d in pending.decisions()
                           if d["client_order_id"] == order["client_order_id"]]
                self.assertEqual(decided[-1], ("sent", "session:B"), "the sent decision for the awaiting input is recorded")
                self.assertEqual(pending.handovers(), {order["client_order_id"]: "sent"})

    def test_marking_sent_a_never_sent_order_stopped_after_any_step_delivers_no_retirement_on_restart(self):
        # --sent on an order marked never sent marks it at the broker first,
        # then records the owner's finding, strikes its queued retirements and
        # marks it sent last, so a stop after any step leaves the order the
        # restarted relay stops at, whatever IBKR shows by then, with no
        # retirement of it left to reach the engine (ADR 0026, amended
        # 2026-10-22, "The adapter": an order IBKR shows is never retired;
        # fail closed, AGENTS.md).
        steps = {
            "at-broker mark": (PendingInput, "mark", lambda cid, state: state == "at-broker"),
            "decision": (PendingInput, "record_decision", lambda d: d.get("decision") == "sent"),
            "strike": (Outbox, "strike_all", lambda ids: bool(list(ids))),
        }
        for step, (cls, name, applies) in steps.items():
            with self.subTest(stopped_after=step):
                self.setUp()
                self.left_waiting_by_the_first_run("session:1", commits=True)
                pending = PendingInput(self.pending)
                order = json.loads((TESTDATA / "paper_released.json").read_text())
                retire_order(pending, order, "session over", "its session is over", "adapter",
                             datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "session:1")
                self.assertEqual(len(self.queued_retirements()), 1)
                real = getattr(cls, name)

                def stopped(target, *args, real=real, applies=applies, step=step, **kwargs):
                    real(target, *args, **kwargs)
                    if applies(*args):
                        raise OSError("stopped after the {}".format(step))
                with mock.patch.object(cls, name, stopped):
                    with self.assertRaises(OSError):
                        resolve(pending, "tw-paper-1", "sent", "IBKR shows it working", today=SESSION)
                restarted = relay_module.Relay(
                    connect=lambda: self.engine, sender=SimpleNamespace(check=print, send=print), pending=pending,
                    to_request=lambda order, session: order, today=lambda: SESSION,
                    broker_orders=lambda: SimpleNamespace(open_orders=[], executions=[]),
                    limit_check=relay_module.UNCHECKED)
                with self.assertRaises(relay_module.NeverSentAtBroker):
                    restarted.exchange(pending.load())
                restarted.close()
                self.assertEqual(self.queued_retirements(), [], "no retirement of an order IBKR showed is delivered")
                self.assertEqual(pending.load()["id"], "session:1", "the input stays awaiting its reply")
                self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                             "IBKR shows it working"]), 0)
                self.assertEqual(pending.handovers(), {"tw-paper-1": "sent"})
                self.assertEqual(self.queued_retirements(), [])
                # Running --sent again finishes the stop without recording the
                # owner's finding twice, and the restart between records no
                # finding of its own over the owner's (fail closed, AGENTS.md).
                self.assertEqual([d["decision"] for d in pending.decisions()], {
                    "at-broker mark": ["retired", "at-broker", "sent"],
                    "decision": ["retired", "sent"],
                    "strike": ["retired", "sent"]}[step])

    def test_an_order_marked_at_the_broker_is_never_read_as_settled_never_sent_whatever_its_last_decision_says(self):
        # --sent marks the order at the broker before it records the owner's
        # finding, so a stop between the two leaves the last decision still
        # reading never sent or retired; the mark wins for every reader of
        # the adapter's records: the order is not one the records settle
        # (settled_orders, which bounds the walk back through the runs), an
        # earlier run's input counts it sent, and settle-ended-run refuses
        # it (fail closed, AGENTS.md; ADR 0026, amended 2026-10-22, "The
        # adapter": an order IBKR shows is never retired).
        for settled_as in ("retired", "never-sent"):
            with self.subTest(settled_as=settled_as):
                self.setUp()
                second = self.left_waiting_by_the_first_run("session:1", commits=True)
                pending = PendingInput(self.pending)
                if settled_as == "retired":
                    order = json.loads((TESTDATA / "paper_released.json").read_text())
                    retire_order(pending, order, "session over", "its session is over", "adapter",
                                 datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "session:1")
                else:
                    pending.record_refusal("session:1", "tw-paper-1", "no contract ID")
                    resolve(pending, "tw-paper-1", "never-sent", "IBKR shows nothing", today=SESSION)
                self.assertIn("tw-paper-1", pending.settled_orders().ended)
                real = PendingInput.mark

                def stopped(target, cid, state):
                    real(target, cid, state)
                    if state == "at-broker":
                        raise OSError("stopped after the at-broker mark")
                with mock.patch.object(PendingInput, "mark", stopped):
                    with self.assertRaises(OSError):
                        resolve(pending, "tw-paper-1", "sent", "IBKR shows it working", today=SESSION)
                self.assertEqual(pending.handovers(), {"tw-paper-1": "at-broker"})
                self.assertEqual(pending.decisions()[-1]["decision"], settled_as)
                self.assertNotIn("tw-paper-1", pending.settled_orders().ended)
                self.assertEqual(relay_module.earlier_run(pending, str(second.path)).unsent, ())
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(self.settle_ended_run(), 0)
                self.assertEqual(pending.never_sent(), [])
                self.assertIn("order tw-paper-1 not settled", printed.getvalue())

    def test_run_ended_reads_no_log_older_than_the_bounded_walk_and_refuses_a_missing_log_the_walk_reads(self):
        # A queued retirement is struck by what the outbox itself holds: a
        # retirement of an order the fresh run never released is an earlier
        # run's, however old, so only the fresh run's log is read for it, and
        # an archived log older than the session-bounded walk (run_logs)
        # never blocks the settlement. A log the bounded walk reads that is
        # missing refuses it, with nothing changed (fail closed, AGENTS.md;
        # ADR 0026, amended 2026-10-22, "The adapter").
        for missing in ("ancient.log", "old.log"):
            with self.subTest(missing=missing):
                self.setUp()
                # ancient.log (the account's first run, its starting book the
                # adapter's start walks back to) -> old.log (an earlier day,
                # nothing open) -> engine.log (the run that ended) -> run-2.log
                # (the fresh run).
                from engine_double import run_approval
                LoggedEngine(str(Path(self.dir.name) / "ancient.log"),
                             approval=run_approval(ACCOUNT, starting_book=({}, 100000.0)))
                self.fresh_run("ancient.log", "old.log", at="2026-10-09T14:00:00Z")
                self.approve_run(self.engine, "old.log", "2026-10-16T13:45:00Z")
                second = self.left_waiting_by_the_first_run("session:1", commits=True)
                pending = PendingInput(self.pending)
                order = json.loads((TESTDATA / "paper_released.json").read_text())
                retire_order(pending, order, "session over", "its session is over", "adapter",
                             datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "session:1")
                # Only the subtest's log goes, just before the settlement.
                (Path(self.dir.name) / missing).unlink()
                before = [Outbox(self.pending + OUTBOX_SUFFIX).load(), pending.load(), pending.run_ended()]
                code = relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                   str(second.path), "--reason", "a fresh run after a reboot"])
                if missing == "ancient.log":
                    self.assertEqual(code, 0)
                    self.assertEqual(self.queued_retirements(), [])
                    [settled] = pending.run_ended()
                    self.assertEqual([e["id"] for e in settled["outbox"]], ["order-retired:tw-paper-1"])
                else:
                    self.assertEqual(code, 1)
                    self.assertEqual([Outbox(self.pending + OUTBOX_SUFFIX).load(), pending.load(),
                                      pending.run_ended()], before, "nothing is changed")

    def test_run_ended_keeps_a_queued_retirement_of_an_order_the_fresh_run_released_and_it_is_delivered(self):
        # A retirement of an order the fresh run's own log released is the
        # fresh run's, so it stays in the outbox and reaches the fresh run's
        # engine; only an earlier run's are settled with the input (fail
        # closed, AGENTS.md rule 5; ADR 0026, amended 2026-10-22, "The
        # adapter").
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        own = json.loads((TESTDATA / "paper_released.json").read_text())
        own["client_order_id"] = "tw-paper-2"
        second.decisions["fresh:1"] = [{"type": RELEASED, "payload": own}]
        raw = json.dumps({"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]}, separators=(",", ":"))
        second.decide({"id": "fresh:1", "type": "market.session.closed", "envelope_version": 1,
                       "schema_version": 1, "event_time": SESSION_CLOSED, "recorded_at": "2026-10-17T14:05:00Z",
                       "sequence": second.next_sequence, "source": SOURCE, "configuration_hash": CONFIGURATION_HASH,
                       "strategy_version": STRATEGY_VERSION,
                       "payload": json.loads(raw), "payload_hash": hashlib.sha256(raw.encode()).hexdigest()})
        pending = PendingInput(self.pending)
        order = json.loads((TESTDATA / "paper_released.json").read_text())
        at = datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc)
        retire_order(pending, order, "session over", "its session is over", "adapter", at, SESSION, "session:1")
        retire_order(pending, own, "session over", "its session is over", "adapter", at, SESSION, "fresh:1")
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        self.assertEqual([e["id"] for e in self.queued_retirements()], ["order-retired:tw-paper-2"])
        [settled] = pending.run_ended()
        self.assertEqual([e["id"] for e in settled["outbox"]], ["order-retired:tw-paper-1"])
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.settle(loop)
        loop.close()
        self.assertEqual([(e["type"], e["payload"].get("client_order_id")) for e in second.received
                          if e["type"] == "execution.order.retired"], [("execution.order.retired", "tw-paper-2")])

    def test_run_ended_strikes_a_queued_retirement_of_an_order_the_relay_found_at_ibkr(self):
        # A stop after the at-broker decision or mark, before the strike,
        # leaves a retirement queued; settling the input as run ended
        # records it with the settlement and strikes it off, so it never
        # reaches the fresh run's engine, which never released the order
        # (ADR 0026, amended 2026-10-22, "The adapter"; fail closed, AGENTS.md).
        for write in ("decision", "mark"):
            with self.subTest(stopped_after=write):
                self.setUp()
                second = self.found_at_ibkr_stopped_after(write)
                self.assertEqual(len(self.queued_retirements()), 1)
                self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                             str(second.path), "--reason", "a fresh run after a reboot"]), 0)
                self.assertEqual(self.queued_retirements(), [])
                [settled] = PendingInput(self.pending).run_ended()
                self.assertEqual([e["id"] for e in settled["outbox"]], ["order-retired:tw-paper-1"])

    def test_run_ended_strikes_a_queued_retirement_of_any_order_an_earlier_run_of_the_chain_released(self):
        # A retirement queued for an order an earlier run released, which
        # that run's engine never read, is one the fresh run's engine refuses
        # (it did not release the order), so it is settled with the input and
        # struck off, never drained into the fresh run, even when the
        # session-bounded walk (run_logs) leaves out the run that released it
        # because the retirement settles the order (ADR 0026, amended
        # 2026-10-22, "The adapter"; fail closed, AGENTS.md).
        for walk in ("bounded walk reaches the run", "bounded walk leaves the run out"):
            with self.subTest(walk):
                self.setUp()
                second = self.left_waiting_by_the_first_run("session:1", commits=True)
                pending = PendingInput(self.pending)
                order = json.loads((TESTDATA / "paper_released.json").read_text())
                retire_order(pending, order, "session over", "its session is over", "adapter",
                             datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "session:1")
                self.assertEqual(len(self.queued_retirements()), 1)
                omitted = mock.patch.object(relay_module, "_earlier_logs", return_value=[]) \
                    if walk.endswith("out") else contextlib.nullcontext()
                with omitted:
                    self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                                 str(second.path), "--reason", "a fresh run after a reboot"]), 0)
                self.assertEqual(self.queued_retirements(), [])
                [settled] = PendingInput(self.pending).run_ended()
                self.assertEqual([e["id"] for e in settled["outbox"]], ["order-retired:tw-paper-1"])
                loop = self.loop(engine=second, engine_log=second.path)
                loop.start()
                self.settle(loop)
                loop.close()
                self.assertEqual([e["type"] for e in second.received], ["operator.run.approved"])

    def test_run_ended_refuses_a_malformed_or_unsupported_queued_retirement_and_changes_nothing(self):
        # A queued retirement is struck only once it reads as one the relay
        # writes (retire_order): its version, an integer, its fields and no
        # others, each value of its type (the order's identity, side,
        # quantity and limit as the engine's retirement input requires),
        # one of the two reasons with who retired it fitting the reason and
        # its detail, a client order ID of the engine's shape, real
        # whole-second times with the entry's not before the retirement's
        # session, and an entry ID named after that order or after the order
        # and an input. Anything else is not a record the relay wrote, so the
        # whole settlement is refused naming the entry, with nothing struck
        # and nothing recorded, never struck as an earlier run's unread
        # (fail closed, AGENTS.md; ADR 0026, amended 2026-10-22, "The
        # adapter"; internal/event OrderRetiredPayload.Validate).
        def owner_by_adapter(e):
            e["payload"].update(reason="owner retired", retired_by="adapter")

        def unnamed_owner(e):
            e["payload"].update(reason="owner retired", retired_by=" ")

        def session_over_by_owner(e):
            e["payload"]["retired_by"] = "richard"

        def unknown_reason(e):
            e["payload"]["reason"] = "cancelled"

        def no_detail(e):
            e["payload"]["detail"] = ""

        def no_client_order_id(e):
            e["payload"]["client_order_id"] = None

        def unsupported_version(e):
            e["schema_version"] = 2

        def another_orders_id(e):
            e["id"] = "order-retired:tw-paper-9"

        def empty_input_id(e):
            e["id"] = "order-retired:tw-paper-1:"

        def unrecognised_id(e):
            e["id"] = "retired-tw-paper-1"

        def retirement_id_of_another_type(e):
            e["event_type"] = "execution.order.cancelled"

        def payload(**values):
            def damage(e):
                e["payload"].update(values)
            damage.__name__ = "payload " + ", ".join("{}={!r}".format(k, v) for k, v in values.items())
            return damage

        def entry_field(**values):
            def damage(e):
                e.update(values)
            damage.__name__ = "entry " + ", ".join("{}={!r}".format(k, v) for k, v in values.items())
            return damage

        def no_side(e):
            del e["payload"]["side"]

        def client_order_id_of_another_shape(e):
            e["payload"]["client_order_id"] = "ibkr-1"
            e["id"] = "order-retired:ibkr-1"

        def client_order_id_with_a_colon(e):
            e["payload"]["client_order_id"] = "tw-paper-1:session"
            e["id"] = "order-retired:tw-paper-1:session"

        def input_id_with_a_space(e):
            e["id"] = "order-retired:tw-paper-1:session 1"

        def oversized_limit_price(e):
            e["payload"]["limit_price"] = 10 ** 400

        damages = (oversized_limit_price, owner_by_adapter, unnamed_owner, session_over_by_owner, unknown_reason, no_detail,
                   no_client_order_id, unsupported_version, another_orders_id, empty_input_id, unrecognised_id,
                   retirement_id_of_another_type, no_side, client_order_id_of_another_shape,
                   client_order_id_with_a_colon, input_id_with_a_space,
                   payload(account_id=None), payload(account_id=""), payload(instrument_id={}),
                   payload(side="unknown"), payload(quantity=-9), payload(quantity=0), payload(quantity=9.0),
                   payload(quantity=True), payload(quantity="9"), payload(limit_price=None), payload(limit_price=0),
                   payload(limit_price=-401.5), payload(limit_price=True), payload(limit_price="401.5"),
                   payload(detail=7), payload(retired_by=None), payload(reason=None),
                   payload(retired_at="2026-99-99T99:99:99Z"), payload(retired_at="2026-02-30T20:30:00Z"),
                   payload(retired_at="2026-10-16T20:30:00.5Z"), payload(retired_at="2026-10-16T20:30:00+25:00"),
                   payload(retired_at=None), payload(tag="targets-decided:DU0000001:2026-10-16"),
                   entry_field(event_time=None), entry_field(event_time="2026-10-16T99:30:00Z"),
                   entry_field(event_time="2026-10-16T20:30:00.5Z"), entry_field(event_time="2026-10-15T20:30:00Z"),
                   entry_field(schema_version=True), entry_field(schema_version=1.0), entry_field(schema_version="1"),
                   entry_field(run="run-1"))
        for damage in damages:
            with self.subTest(damage.__name__):
                self.setUp()
                second = self.left_waiting_by_the_first_run("session:1", commits=True)
                pending = PendingInput(self.pending)
                order = json.loads((TESTDATA / "paper_released.json").read_text())
                retire_order(pending, order, "session over", "its session is over", "adapter",
                             datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "session:1")
                outbox = Outbox(self.pending + OUTBOX_SUFFIX)
                entries = outbox.load()
                [entry] = [e for e in entries if e["id"] == "order-retired:tw-paper-1"]
                damage(entry)
                outbox._write_text(json.dumps(entries, separators=(",", ":")), outbox.path)
                before = [outbox.load(), pending.load(), pending.run_ended(), pending.decisions()]
                with self.assertRaises(HandoverRecordInvalid) as refused:
                    relay_module.resolve_run_ended(pending, "session:1", "a fresh run after a reboot",
                                                   str(second.path), today=SESSION)
                self.assertIn(entry["id"], str(refused.exception), "the refusal names the outbox entry")
                printed = io.StringIO()
                with contextlib.redirect_stderr(printed):
                    self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                                 str(second.path), "--reason", "a fresh run after a reboot"]), 1)
                self.assertIn(entry["id"], printed.getvalue())
                self.assertEqual([outbox.load(), pending.load(), pending.run_ended(), pending.decisions()], before,
                                 "nothing is struck and nothing is recorded")

    def test_run_ended_settles_well_formed_queued_retirements_in_either_id_form_and_keeps_the_fresh_runs_own(self):
        # A retirement as retire_order queues one, named after its order or
        # after the order and an input, by the adapter or by the owner, is
        # read as a retirement: an earlier run's order's is settled with the
        # input and struck off, and the fresh run's own order's stays for
        # its engine (ADR 0026, amended 2026-10-22, "The adapter"; fail
        # closed, AGENTS.md rule 5).
        second, own = self.fresh_run_released("tw-paper-2")
        pending = PendingInput(self.pending)
        earlier = json.loads((TESTDATA / "paper_released.json").read_text())
        older = dict(earlier, client_order_id="tw-paper-3")
        at = datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc)
        retire_order(pending, earlier, "session over", "its session is over", "adapter", at, SESSION, "session:1")
        retire_order(pending, older, "owner retired", "IBKR has no contract for it", "richard", at, SESSION,
                     "session:0", entry_id="order-retired:tw-paper-3:session:0")
        retire_order(pending, own, "session over", "its session is over", "adapter", at, SESSION, "fresh:1")
        retire_order(pending, own, "owner retired", "IBKR has no contract for it", "richard", at, SESSION,
                     "fresh:1", entry_id="order-retired:tw-paper-2:fresh:1")
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        self.assertEqual([e["id"] for e in self.queued_retirements()],
                         ["order-retired:tw-paper-2", "order-retired:tw-paper-2:fresh:1"])
        [settled] = pending.run_ended()
        self.assertEqual([e["id"] for e in settled["outbox"]],
                         ["order-retired:tw-paper-1", "order-retired:tw-paper-3:session:0"])
        self.assertNotIn("set_aside", settled)
        self.assertFalse(Path(self.pending + OUTBOX_SUFFIX + ".set-aside").exists())

    def damaged_retirement_left_by_the_first_run(self, damage):
        """The first run's input left waiting, with its order's queued retirement damaged by damage; the fresh run."""
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        order = json.loads((TESTDATA / "paper_released.json").read_text())
        retire_order(pending, order, "session over", "its session is over", "adapter",
                     datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "session:1")
        outbox = Outbox(self.pending + OUTBOX_SUFFIX)
        entries = outbox.load()
        [entry] = [e for e in entries if e["id"] == "order-retired:tw-paper-1"]
        damage(entry)
        outbox._write_text(json.dumps(entries, separators=(",", ":")), outbox.path)
        return second, entry

    def test_run_ended_with_set_aside_malformed_moves_each_malformed_retirement_aside_and_settles(self):
        # The owner's remedy for a queued retirement the relay could not have
        # written: resolve --run-ended --set-aside-malformed moves it, whole
        # and never deleted, into the outbox's .set-aside file, prints it
        # with the by-hand sale it may leave, records it with the
        # settlement, and settles the input; without the option the refusal
        # stands. The fresh run's engine refuses an earlier run's retirement
        # anyway, so none is lost to it, and the order's sale stays
        # attempted (fail closed, AGENTS.md; ADR 0026, amended 2026-10-22,
        # "The adapter"; ADR 0019, amended 2026-10-17, reading 4).
        def bool_version(e):
            e["schema_version"] = True

        def float_version(e):
            e["schema_version"] = 1.0

        def impossible_retired_at(e):
            e["payload"]["retired_at"] = "2026-99-99T99:99:99Z"

        def extra_payload_field(e):
            e["payload"]["tag"] = "targets-decided:DU0000001:2026-10-16"

        def extra_entry_field(e):
            e["run"] = "run-1"

        def oversized_limit_price(e):
            e["payload"]["limit_price"] = 10 ** 400

        for damage in (bool_version, float_version, impossible_retired_at, extra_payload_field, extra_entry_field,
                       oversized_limit_price):
            with self.subTest(damage.__name__):
                self.setUp()
                second, damaged = self.damaged_retirement_left_by_the_first_run(damage)
                args = ["resolve", "--run-ended", self.pending, "session:1", "--journal", str(second.path),
                        "--reason", "a fresh run after a reboot"]
                with contextlib.redirect_stderr(io.StringIO()):
                    self.assertEqual(relay_main(args), 1, "without the option the refusal stands")
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(relay_main(args + ["--set-aside-malformed"]), 0)
                aside = self.pending + OUTBOX_SUFFIX + ".set-aside"
                with open(aside, encoding="utf-8") as f:
                    self.assertEqual(json.load(f), [damaged], "set aside whole, never deleted")
                raw = json.dumps(damaged, separators=(",", ":"))
                for part in ("order-retired:tw-paper-1", aside, "tw-paper-1", "by hand", mask_account_numbers(raw)):
                    self.assertIn(part, printed.getvalue())
                self.assertNotIn("DU0000001", printed.getvalue(), "printed masked (ADR 0028)")
                self.assertEqual(self.queued_retirements(), [])
                self.assertIsNone(PendingInput(self.pending).load())
                [settled] = PendingInput(self.pending).run_ended()
                self.assertEqual(settled["set_aside"], [raw], "named as the outbox held it")
                self.assertEqual(settled["outbox"], [])
                loop = self.loop(engine=second, engine_log=second.path)
                loop.start()
                self.settle(loop)
                loop.close()
                self.assertEqual([e["type"] for e in second.received], ["operator.run.approved"])

    def test_set_aside_malformed_after_a_stop_part_way_sets_each_aside_once(self):
        # A stop after the set-aside copy and before the settlement is
        # recorded leaves the entry in the outbox too; the rerun sets it
        # aside again without a second copy and settles the input (fail
        # closed, AGENTS.md).
        def bool_version(e):
            e["schema_version"] = True

        second, damaged = self.damaged_retirement_left_by_the_first_run(bool_version)
        pending = PendingInput(self.pending)
        with mock.patch.object(PendingInput, "record_run_ended", side_effect=OSError("disk full")):
            with self.assertRaises(OSError):
                relay_module.resolve_run_ended(pending, "session:1", "a fresh run after a reboot", str(second.path),
                                               today=SESSION, set_aside_malformed=True)
        self.assertEqual(len(self.queued_retirements()), 1)
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                         str(second.path), "--reason", "a fresh run after a reboot",
                                         "--set-aside-malformed"]), 0)
        with open(self.pending + OUTBOX_SUFFIX + ".set-aside", encoding="utf-8") as f:
            self.assertEqual(json.load(f), [damaged])
        self.assertEqual([e["set_aside"] for e in pending.run_ended()], [[json.dumps(damaged, separators=(",", ":"))]])

    def set_aside_args(self, second):
        """The owner's resolve --run-ended --set-aside-malformed of the first run's input, against the fresh run."""
        return ["resolve", "--run-ended", self.pending, "session:1", "--journal", str(second.path), "--reason",
                "a fresh run after a reboot", "--set-aside-malformed"]

    def assert_command_refuses_repeat(self, args, path, cause='states the field "id" twice'):
        pending, outbox = PendingInput(self.pending), Outbox(self.pending + OUTBOX_SUFFIX)
        before = saved_evidence(pending, outbox)
        with contextlib.redirect_stderr(io.StringIO()) as error:
            self.assertEqual(relay_main(args), 1)
        self.assertIn("refused: " + path, error.getvalue())
        self.assertIn(cause, error.getvalue())
        self.assertEqual(saved_evidence(pending, outbox), before)

    def test_ended_run_commands_refuse_a_repeat_in_the_active_outbox_before_any_write(self):
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        path = self.pending + OUTBOX_SUFFIX
        self.repeat_saved_id(path)
        self.assert_command_refuses_repeat(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                            str(second.path), "--reason", "a fresh run"], path)
        self.assert_command_refuses_repeat(["settle-ended-run", self.pending, "--journal", self.engine_log,
                                            "--by", "owner", "--reason", "run ended"], path)

    def test_resolve_run_ended_refuses_a_repeat_in_the_existing_set_aside_file(self):
        second, damaged = self.damaged_retirement_left_by_the_first_run(lambda e: e.update(schema_version=True))
        path = self.pending + OUTBOX_SUFFIX + ".set-aside"
        Path(path).write_text(json.dumps([damaged]), encoding="utf-8")
        self.repeat_saved_id(path)
        self.assert_command_refuses_repeat(self.set_aside_args(second), path)

    def test_resolve_run_ended_refuses_a_repeat_in_set_aside_text_after_clearance(self):
        second, _ = self.damaged_retirement_left_by_the_first_run(lambda e: e.update(schema_version=True))
        args = self.set_aside_args(second)
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(relay_main(args), 0)
        pending = PendingInput(self.pending)
        self.assertIsNone(pending.load())
        [line] = pending.run_ended()
        [text] = line["set_aside"]
        line["set_aside"] = [text.replace('"id":', '"id":"other","id":', 1)]
        Path(pending.run_ended_path).write_text(json.dumps(line) + "\n", encoding="utf-8")
        self.assert_command_refuses_repeat(args, pending.run_ended_path, "line 1 is not a settled input")

    def test_resolve_run_ended_keeps_the_settlement_if_a_repeat_prevents_the_final_strike(self):
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        pending, outbox = PendingInput(self.pending), Outbox(self.pending + OUTBOX_SUFFIX)
        strike = Outbox.strike_all
        before = {}

        def damage_then_strike(queue, ids):
            self.repeat_saved_id(queue.path)
            before.update(saved_evidence(pending, outbox))
            return strike(queue, ids)

        error = io.StringIO()
        with mock.patch.object(Outbox, "strike_all", damage_then_strike), contextlib.redirect_stderr(error):
            self.assertEqual(relay_main(self.set_aside_args(second)), 1)
        self.assertIn(f'refused: {outbox.path} states the field "id" twice', error.getvalue())
        self.assertEqual([s["input"]["id"] for s in pending.run_ended()], ["session:1"])
        self.assertEqual(pending.load()["id"], "session:1")
        self.assertEqual(saved_evidence(pending, outbox), before)

    def test_set_aside_malformed_keeps_each_entry_byte_for_byte_even_with_numbers_no_writer_writes(self):
        # The set-aside file and the settlement keep each malformed entry as
        # the outbox holds it, byte for byte, never written again from what
        # was read: one whose numbers the outbox's reader accepts but the
        # adapter never writes (an exponent past a float's range, NaN,
        # Infinity), or whose spacing is not the adapter's, is still set
        # aside whole, printed as it is with each account number masked
        # (ADR 0028), and struck off (fail closed, AGENTS.md).
        cases = (('"limit_price":401.5', '"limit_price":1e309'),
                 ('"limit_price":401.5', '"limit_price":NaN'),
                 ('"limit_price":401.5', '"limit_price":-Infinity'),
                 ('"schema_version":1,', '"schema_version" :  true,'))
        for old, new in cases:
            with self.subTest(new):
                self.setUp()
                second, entry = self.damaged_retirement_left_by_the_first_run(lambda e: None)
                path = self.pending + OUTBOX_SUFFIX
                text = Path(path).read_text(encoding="utf-8")
                compact = json.dumps(entry, separators=(",", ":"))
                self.assertIn(compact, text)
                self.assertIn(old, compact)
                damaged = compact.replace(old, new)
                Path(path).write_text(text.replace(compact, damaged), encoding="utf-8")
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(relay_main(self.set_aside_args(second)), 0)
                self.assertIn(damaged, Path(path + ".set-aside").read_text(encoding="utf-8"))
                self.assertIn(mask_account_numbers(damaged), printed.getvalue())
                self.assertNotIn("DU0000001", printed.getvalue(), "printed masked (ADR 0028)")
                [settled] = PendingInput(self.pending).run_ended()
                self.assertEqual(settled["set_aside"], [damaged])
                self.assertEqual(self.queued_retirements(), [])
                self.assertIsNone(PendingInput(self.pending).load())

    def test_set_aside_malformed_after_a_stop_between_the_record_and_the_strike_records_and_copies_once(self):
        # A stop after the settlement is recorded and before the strike
        # leaves the entry in the outbox and named by the settlement; the
        # rerun records no second settlement, copies the entry aside once,
        # prints it, and strikes it off (fail closed, AGENTS.md).
        def bool_version(e):
            e["schema_version"] = True

        second, damaged = self.damaged_retirement_left_by_the_first_run(bool_version)
        pending = PendingInput(self.pending)
        with mock.patch.object(Outbox, "strike", side_effect=OSError("disk full")), \
                mock.patch.object(Outbox, "strike_all", side_effect=OSError("disk full")):
            with self.assertRaises(OSError):
                relay_module.resolve_run_ended(pending, "session:1", "a fresh run after a reboot", str(second.path),
                                               today=SESSION, set_aside_malformed=True)
        self.assertEqual(len(self.queued_retirements()), 1)
        self.assertEqual(len(pending.run_ended()), 1)
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(relay_main(self.set_aside_args(second)), 0)
        raw = json.dumps(damaged, separators=(",", ":"))
        with open(self.pending + OUTBOX_SUFFIX + ".set-aside", encoding="utf-8") as f:
            self.assertEqual(json.load(f), [damaged])
        self.assertEqual([e["set_aside"] for e in pending.run_ended()], [[raw]])
        for part in (mask_account_numbers(raw), "tw-paper-1", "by hand"):
            self.assertIn(part, printed.getvalue())
        self.assertNotIn("DU0000001", printed.getvalue(), "printed masked (ADR 0028)")
        self.assertEqual(self.queued_retirements(), [])
        self.assertIsNone(pending.load())

    def test_set_aside_malformed_prints_the_by_hand_sale_again_after_a_stop_before_the_input_is_cleared(self):
        # Each entry set aside, and the by-hand sale it may leave, is
        # printed from the settlement's own record of it (its set_aside) on
        # every rerun until the input is settled, so a stop after the strike
        # and before the pending file is cleared, which leaves no such entry
        # in the outbox, still prints it (fail closed, AGENTS.md; ADR 0019,
        # amended 2026-10-17, reading 4).
        def bool_version(e):
            e["schema_version"] = True

        for option in (["--set-aside-malformed"], []):
            with self.subTest(option=option):
                self.setUp()
                second, damaged = self.damaged_retirement_left_by_the_first_run(bool_version)
                pending = PendingInput(self.pending)
                with mock.patch.object(PendingInput, "clear", side_effect=OSError("disk full")):
                    with self.assertRaises(OSError):
                        relay_module.resolve_run_ended(pending, "session:1", "a fresh run after a reboot",
                                                       str(second.path), today=SESSION, set_aside_malformed=True)
                self.assertEqual(self.queued_retirements(), [])
                self.assertIsNotNone(pending.load())
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(relay_main(self.set_aside_args(second)[:-1] + option), 0)
                raw = json.dumps(damaged, separators=(",", ":"))
                for part in (mask_account_numbers(raw), "tw-paper-1", "by hand",
                             self.pending + OUTBOX_SUFFIX + ".set-aside"):
                    self.assertIn(part, printed.getvalue())
                self.assertNotIn("DU0000001", printed.getvalue(), "printed masked (ADR 0028)")
                self.assertEqual([e["set_aside"] for e in pending.run_ended()], [[raw]])
                self.assertIsNone(pending.load())

    def test_set_aside_malformed_prints_the_by_hand_sale_on_every_rerun_after_a_stop_past_the_clear(self):
        # A stop after the pending file is cleared and before the notice is
        # printed leaves no input awaiting its reply; each rerun still finds
        # the entries set aside in the input's own settlement (its
        # set_aside) and prints each, with its order, every time, so the
        # by-hand sale is never left untold (fail closed, AGENTS.md; ADR
        # 0019, amended 2026-10-17, reading 4).
        def bool_version(e):
            e["schema_version"] = True

        second, damaged = self.damaged_retirement_left_by_the_first_run(bool_version)
        pending = PendingInput(self.pending)
        clear = PendingInput.clear

        def stop_after_the_clear(self_):
            clear(self_)
            raise OSError("stopped")

        with mock.patch.object(PendingInput, "clear", stop_after_the_clear):
            with self.assertRaises(OSError):
                relay_module.resolve_run_ended(pending, "session:1", "a fresh run after a reboot", str(second.path),
                                               today=SESSION, set_aside_malformed=True)
        self.assertIsNone(pending.load())
        raw = json.dumps(damaged, separators=(",", ":"))
        for option in (["--set-aside-malformed"], [], ["--set-aside-malformed"]):
            with self.subTest(option=option):
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(relay_main(self.set_aside_args(second)[:-1] + option), 0)
                self.assertEqual(printed.getvalue().count("by hand"), 1)
                for part in (mask_account_numbers(raw), "'tw-paper-1'", self.pending + OUTBOX_SUFFIX + ".set-aside"):
                    self.assertIn(part, printed.getvalue())
                self.assertNotIn("DU0000001", printed.getvalue(), "printed masked (ADR 0028)")
        self.assertEqual([e["set_aside"] for e in pending.run_ended()], [[raw]])

    def test_set_aside_malformed_keeps_line_ends_byte_for_byte(self):
        # The outbox and the set-aside file are read as bytes, never with a
        # newline translated: an entry holding CRLF or a bare CR is set aside,
        # recorded and printed with each "\r" kept, and an entry already set
        # aside keeps its own line ends when another is added (fail closed,
        # AGENTS.md).
        for new in ('"schema_version":\r\ntrue,', '"schema_version":\rtrue,'):
            with self.subTest(new=new):
                self.setUp()
                second, entry = self.damaged_retirement_left_by_the_first_run(lambda e: None)
                path = self.pending + OUTBOX_SUFFIX
                data = Path(path).read_bytes()
                compact = json.dumps(entry, separators=(",", ":"))
                damaged = compact.replace('"schema_version":1,', new)
                self.assertNotEqual(damaged, compact)
                Path(path).write_bytes(data.replace(compact.encode(), damaged.encode()))
                earlier = '{"id":"set-aside-before",\r\n"payload":{}}'
                Path(path + ".set-aside").write_bytes(("[" + earlier + "]").encode())
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(relay_main(self.set_aside_args(second)), 0)
                aside = Path(path + ".set-aside").read_bytes()
                self.assertIn(damaged.encode(), aside)
                self.assertIn(earlier.encode(), aside)
                self.assertIn(mask_account_numbers(damaged), printed.getvalue())
                self.assertNotIn("DU0000001", printed.getvalue(), "printed masked (ADR 0028)")
                [settled] = PendingInput(self.pending).run_ended()
                self.assertEqual(settled["set_aside"], [damaged])

    def test_strike_all_copies_each_kept_entry_as_the_outbox_holds_it(self):
        # A strike rewrites the outbox by copying each kept entry's own text,
        # never by writing it again from what was read, so a kept entry
        # holding a number the adapter never writes (NaN, Infinity, an
        # exponent past a float's range) never makes the strike raise, and
        # is kept byte for byte (fail closed, AGENTS.md).
        for number in ("NaN", "-Infinity", "1e309"):
            with self.subTest(number=number):
                path = os.path.join(self.dir.name, "strike-" + number + OUTBOX_SUFFIX)
                gone = '{"event_time":"2026-10-16T20:30:00Z","event_type":"x","id":"gone","payload":{},"schema_version":1}'
                kept = ('{"event_time":"2026-10-16T20:30:00Z",\r\n "event_type":"x","id":"kept",'
                        '"payload":{"price":' + number + '},"schema_version":1}')
                Path(path).write_bytes(("[" + gone + "," + kept + "]").encode())
                outbox = Outbox(path)
                outbox.strike_all(["gone"])
                self.assertEqual(Path(path).read_bytes(), ("[" + kept + "]").encode())
                self.assertEqual([e["id"] for e in outbox.load()], ["kept"])

    def test_strike_of_one_entry_copies_each_kept_entry_as_the_outbox_holds_it(self):
        # The single-entry strike copies each kept entry's own text, as
        # strike_all does, so an outbox also holding a number the adapter
        # never writes (NaN, Infinity, an exponent past a float's range)
        # never makes it raise, and the kept entries stay byte for byte
        # (fail closed, AGENTS.md).
        for number in ("NaN", "-Infinity", "1e309"):
            with self.subTest(number=number):
                path = os.path.join(self.dir.name, "strike-one-" + number + OUTBOX_SUFFIX)
                gone = '{"event_time":"2026-10-16T20:30:00Z","event_type":"x","id":"gone","payload":{},"schema_version":1}'
                kept = ('{"event_time":"2026-10-16T20:30:00Z",\r\n "event_type":"x","id":"kept",'
                        '"payload":{"price":' + number + '},"schema_version":1}')
                Path(path).write_bytes(("[" + gone + "," + kept + "]").encode())
                outbox = Outbox(path)
                outbox.strike("gone")
                self.assertEqual(Path(path).read_bytes(), ("[" + kept + "]").encode())
                outbox.strike("absent")
                self.assertEqual(Path(path).read_bytes(), ("[" + kept + "]").encode())

    def test_run_ended_refuses_a_queued_retirement_quantity_past_the_engines_int64(self):
        # The engine reads a retirement's quantity as an int64 (internal/event
        # OrderRetiredPayload), so a quantity above 2**63-1 is not one the
        # relay queues: the settlement is refused naming the entry, and with
        # --set-aside-malformed it is set aside (fail closed, AGENTS.md).
        def quantity(value):
            def damage(e):
                e["payload"]["quantity"] = value
            return damage

        for value in (2 ** 63, 2 ** 64 + 1):
            with self.subTest(quantity=value):
                self.setUp()
                second, damaged = self.damaged_retirement_left_by_the_first_run(quantity(value))
                printed = io.StringIO()
                with contextlib.redirect_stderr(printed):
                    self.assertEqual(relay_main(self.set_aside_args(second)[:-1]), 1)
                self.assertIn("order-retired:tw-paper-1", printed.getvalue())
                with contextlib.redirect_stdout(io.StringIO()):
                    self.assertEqual(relay_main(self.set_aside_args(second)), 0)
                [settled] = PendingInput(self.pending).run_ended()
                self.assertEqual([json.loads(t) for t in settled["set_aside"]], [damaged])
        with self.subTest(quantity=2 ** 63 - 1):
            self.setUp()
            second, _ = self.damaged_retirement_left_by_the_first_run(quantity(2 ** 63 - 1))
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(relay_main(self.set_aside_args(second)[:-1]), 0)
            [settled] = PendingInput(self.pending).run_ended()
            self.assertEqual([e["id"] for e in settled["outbox"]], ["order-retired:tw-paper-1"])

    def fresh_run_released(self, client_order_id):
        """The first run's input left waiting, and a fresh run whose own log released order client_order_id."""
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        own = json.loads((TESTDATA / "paper_released.json").read_text())
        own["client_order_id"] = client_order_id
        second.decisions["fresh:1"] = [{"type": RELEASED, "payload": own}]
        raw = json.dumps({"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]}, separators=(",", ":"))
        second.decide({"id": "fresh:1", "type": "market.session.closed", "envelope_version": 1,
                       "schema_version": 1, "event_time": SESSION_CLOSED, "recorded_at": "2026-10-17T14:05:00Z",
                       "sequence": second.next_sequence, "source": SOURCE, "configuration_hash": CONFIGURATION_HASH,
                       "strategy_version": STRATEGY_VERSION,
                       "payload": json.loads(raw), "payload_hash": hashlib.sha256(raw.encode()).hexdigest()})
        return second, own

    def test_set_aside_malformed_refuses_a_malformed_retirement_of_an_order_the_fresh_run_released(self):
        # A malformed queued retirement of an order the fresh run's own log
        # released, named so by its payload or by its entry ID, may be the
        # fresh run's own, which its engine reads, so it is never set aside:
        # the command refuses naming it, with nothing struck, copied or
        # recorded (fail closed, AGENTS.md rule 5; ADR 0026, amended
        # 2026-10-22, "The adapter").
        def bool_version(e):
            e["schema_version"] = True

        def no_client_order_id(e):
            e["payload"]["client_order_id"] = None

        for damage in (bool_version, no_client_order_id):
            with self.subTest(damage.__name__):
                self.setUp()
                second, own = self.fresh_run_released("tw-paper-2")
                pending = PendingInput(self.pending)
                retire_order(pending, own, "session over", "its session is over", "adapter",
                             datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), SESSION, "fresh:1")
                outbox = Outbox(self.pending + OUTBOX_SUFFIX)
                entries = outbox.load()
                [entry] = [e for e in entries if e["id"] == "order-retired:tw-paper-2"]
                damage(entry)
                outbox._write_text(json.dumps(entries, separators=(",", ":")), outbox.path)
                before = [outbox.load(), pending.load(), pending.run_ended(), pending.decisions()]
                printed = io.StringIO()
                with contextlib.redirect_stderr(printed):
                    self.assertEqual(relay_main(self.set_aside_args(second)), 1)
                for part in ("order-retired:tw-paper-2", "tw-paper-2", "released"):
                    self.assertIn(part, printed.getvalue())
                self.assertEqual([outbox.load(), pending.load(), pending.run_ended(), pending.decisions()], before,
                                 "nothing is struck and nothing is recorded")
                self.assertFalse(Path(self.pending + OUTBOX_SUFFIX + ".set-aside").exists())

    def test_run_ended_reads_a_settlements_set_aside_strictly(self):
        # A settlement's set_aside is read as resolve --run-ended writes it:
        # a non-empty list, each item the outbox's own text of one outbox
        # entry. Anything else stops the start naming the line; a settlement
        # that set nothing aside reads without it (fail closed, AGENTS.md).
        def bool_version(e):
            e["schema_version"] = True

        second, damaged = self.damaged_retirement_left_by_the_first_run(bool_version)
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(relay_main(self.set_aside_args(second)), 0)
        path = Path(PendingInput(self.pending).run_ended_path)
        [line] = path.read_text(encoding="utf-8").splitlines()
        written = json.loads(line)
        raw = written["set_aside"][0]
        for bad in ([], "x", None, {}, [{}], [damaged], ["x"], ["{}"], ["[]"], [raw, 7]):
            with self.subTest(set_aside=bad):
                path.write_text(json.dumps(dict(written, set_aside=bad)) + "\n", encoding="utf-8")
                with self.assertRaises(HandoverRecordInvalid) as refused:
                    PendingInput(self.pending).run_ended()
                self.assertIn("line 1", str(refused.exception))
        with self.subTest("an extra field"):
            path.write_text(json.dumps(dict(written, aside=[raw])) + "\n", encoding="utf-8")
            with self.assertRaises(HandoverRecordInvalid):
                PendingInput(self.pending).run_ended()
        without = {k: v for k, v in written.items() if k != "set_aside"}
        path.write_text(json.dumps(without) + "\n", encoding="utf-8")
        self.assertEqual(PendingInput(self.pending).run_ended(), [without])

    def test_set_aside_malformed_is_only_for_run_ended(self):
        printed = io.StringIO()
        with contextlib.redirect_stderr(printed):
            self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason", "IBKR shows it",
                                         "--set-aside-malformed"]), 1)
        self.assertIn("--set-aside-malformed is only for --run-ended", printed.getvalue())

    def committed_report(self, event_type, version, payload, input_id=None):
        """A report input engine.log commits after the waiting input, as the ended run's engine read it."""
        raw = json.dumps(payload, separators=(",", ":"))
        self.engine.decide({"id": input_id or "later:" + event_type, "type": event_type, "envelope_version": 1,
                            "schema_version": version, "event_time": SESSION_CLOSED,
                            "recorded_at": SESSION_CLOSED, "sequence": self.engine.next_sequence,
                            "source": SOURCE, "configuration_hash": CONFIGURATION_HASH,
                            "strategy_version": STRATEGY_VERSION, "payload": payload,
                            "payload_hash": hashlib.sha256(raw.encode()).hexdigest()})

    def test_settle_ended_run_prints_only_the_orders_the_owner_must_act_on_and_counts_the_sent_ones(self):
        # An ordinary sent order the ended log reports on needs nothing of the
        # owner: it is counted in one line, never listed as not settled, so
        # the refusals the owner must act on (at-broker here) stand out, and
        # the command closes by saying their sale stays attempted.
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        pending.mark("tw-paper-1", "sent")
        self.committed_report(LIFECYCLE_TYPE, 2, {
            "account_id": "DU0000001", "client_order_id": "tw-paper-1", "order_id": "order:11:7",
            "instrument_id": "SPY", "side": "buy", "status": "submitted", "quantity": 9, "limit_price": 401.5,
            "occurred_at": "2026-10-16T20:30:00Z", "message": ""})
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(printed.getvalue().splitlines(), [
            "1 order(s) the ended run sent or its log already retires: nothing to settle",
            "0 order(s) settled as never sent in {} (0 already settled); approve the fresh run without "
            "-never-sent".format(pending.never_sent_path)])
        pending.mark("tw-paper-1", "at-broker")
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(self.settle_ended_run(), 0)
        lines = printed.getvalue().splitlines()
        self.assertEqual(len(lines), 3, lines)
        self.assertTrue(lines[0].startswith("order tw-paper-1 not settled: the relay found IBKR showing it"), lines)
        self.assertEqual(lines[1:], [
            "1 order(s) not settled above: each one's sale stays attempted in the fresh run until you act on it as "
            "its line says",
            "0 order(s) settled as never sent in {} (0 already settled); approve the fresh run without "
            "-never-sent".format(pending.never_sent_path)])

    def test_settle_ended_run_never_settles_a_client_order_id_released_twice_or_decided_in_another_run(self):
        # A client order ID the ended log released more than once may have
        # been sent under one release, and a last decision another run
        # recorded is not this run's evidence: neither is ever settled, so a
        # re-released ID is never retired though sent (fail closed, AGENTS.md).
        self.engine.decisions["session:0"] = [released_order()]
        pending = PendingInput(self.pending)
        self.committed_by_the_first_run("session:0")
        pending.mark("tw-paper-1", "sent")
        pending.clear()
        self.committed_by_the_first_run("session:1")
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(pending.never_sent(), [])
        self.assertIn("order tw-paper-1 not settled: the ended log released it more than once", printed.getvalue())

        self.setUp()
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        pending.mark("tw-paper-1", "never-sent")
        pending.record_decision({"client_order_id": "tw-paper-1", "decision": "never-sent", "input_id": "session:1",
                                 "run": "operator-run-approved:another-run", "reason": "IBKR shows nothing",
                                 "at": "2026-10-16T20:30:00Z", "session_date": "2026-10-16"})
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(pending.never_sent(), [])
        self.assertIn("order tw-paper-1 not settled: its last decision was recorded in run "
                      "operator-run-approved:another-run", printed.getvalue())

    def test_settle_ended_run_with_no_input_waiting_is_refused_for_a_log_that_is_not_the_run_that_ended(self):
        # With nothing awaiting its reply, the run the adapter's decisions
        # last record must be the log's run, so --journal can only name the
        # run that ended (fail closed, AGENTS.md).
        pending = PendingInput(self.pending)
        self.committed_by_the_first_run("session:1")
        pending.record_refusal("session:1", "tw-paper-1", "no contract ID")
        resolve(pending, "tw-paper-1", "never-sent", "IBKR shows nothing under tw-paper-1", today=SESSION)
        pending.clear()
        second = self.fresh_run("engine.log", "run-2.log")
        printed = io.StringIO()
        with contextlib.redirect_stderr(printed):
            self.assertEqual(relay_main(["settle-ended-run", self.pending, "--journal", str(second.path), "--by",
                                         "owner", "--reason", "the wrong log"]), 1)
        self.assertIn("not the run that ended", printed.getvalue())
        self.assertEqual(pending.never_sent(), [])
        self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual([l["retirement"]["client_order_id"] for l in pending.never_sent()], ["tw-paper-1"])
        # Decisions that record no run cannot say which run ended: refused,
        # saying what is missing and what the owner does, never that the run
        # left nothing to settle (fail closed, AGENTS.md).
        self.setUp()
        pending = PendingInput(self.pending)
        self.committed_by_the_first_run("session:1")
        pending.clear()
        pending.record_decision({"client_order_id": "tw-paper-1", "decision": "never-sent", "input_id": "session:1",
                                 "reason": "IBKR shows nothing", "at": "2026-10-16T20:30:00Z",
                                 "session_date": "2026-10-16"})
        printed = io.StringIO()
        with contextlib.redirect_stderr(printed):
            self.assertEqual(self.settle_ended_run(), 1)
        message = printed.getvalue()
        for part in ("none of the adapter's decisions", "records the run", "sale stays attempted", "by hand",
                     "without -never-sent"):
            self.assertIn(part, message)
        self.assertNotIn("left no order to settle", message)
        self.assertEqual(pending.never_sent(), [])

    def test_settle_ended_run_with_no_input_waiting_refuses_damaged_decisions_naming_the_line(self):
        # With nothing awaiting its reply the decisions are read strictly
        # before the run that ended is found from them: a damaged line is a
        # refusal naming it (HandoverRecordInvalid), never a traceback or a
        # line read past (fail closed, AGENTS.md).
        for damaged in ("[]", "5", '{"client_order_id": "tw-paper-1", "decis'):
            with self.subTest(line=damaged):
                self.setUp()
                pending = PendingInput(self.pending)
                self.committed_by_the_first_run("session:1")
                pending.clear()
                Path(pending.decisions_path).write_text(damaged + "\n", encoding="utf-8")
                printed = io.StringIO()
                with contextlib.redirect_stderr(printed):
                    self.assertEqual(self.settle_ended_run(), 1)
                self.assertIn("refused: {} line 1".format(pending.decisions_path), printed.getvalue())
                self.assertEqual(pending.never_sent(), [])

    def committed_by_the_first_run(self, input_id):
        """An input engine.log commits, as the relay sent it, its reply's orders as the engine scripts them."""
        payload = {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]}
        raw = json.dumps(payload, separators=(",", ":"))
        envelope = {"id": input_id, "type": "market.session.closed", "envelope_version": 1, "schema_version": 1,
                    "event_time": SESSION_CLOSED, "recorded_at": SESSION_CLOSED, "sequence": self.engine.next_sequence,
                    "source": SOURCE, "configuration_hash": CONFIGURATION_HASH, "strategy_version": STRATEGY_VERSION,
                    "payload": payload, "payload_hash": hashlib.sha256(raw.encode()).hexdigest()}
        pending = PendingInput(self.pending)
        self.engine.decide(envelope)
        pending.record_run(input_id, run_identity(self.engine_log), "engine.log")
        pending.save(envelope)
        return envelope

    def test_settle_ended_run_settles_a_never_sent_sale_an_earlier_input_of_the_run_released(self):
        # The owner settled the sale never sent at an earlier input, which the
        # relay then cleared; the run ended later, at another input or none.
        # The run's own records still show the sale never sent, so it is
        # settled under the input that released it (the owner's decision of
        # 2026-10-22; ADR 0019, amended 2026-10-17, reading 4).
        for waiting in (True, False):
            with self.subTest(waiting=waiting):
                self.setUp()
                pending = PendingInput(self.pending)
                self.committed_by_the_first_run("session:1")
                pending.record_refusal("session:1", "tw-paper-1", "no contract ID")
                resolve(pending, "tw-paper-1", "never-sent", "IBKR shows nothing under tw-paper-1", today=SESSION)
                pending.clear()
                self.committed_by_the_first_run("session:2")
                if not waiting:
                    pending.clear()
                self.assertEqual(self.settle_ended_run(), 0)
                [line] = pending.never_sent()
                self.assertEqual((line["input_id"], line["evidence"], line["retirement"]["client_order_id"]),
                                 ("session:1", "never-sent", "tw-paper-1"))

    def test_settle_ended_run_strikes_every_retirement_queued_for_the_ended_run(self):
        # A retirement the relay queued for the ended run's engine and never
        # delivered would reach the fresh run, which must refuse it for an
        # order it never released: every one, in either ID form, is struck
        # off with the settlement and recorded with it (ADR 0026, amended
        # 2026-10-22, "The adapter"; ADR 0027, amended 2026-10-17).
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        order = json.loads((TESTDATA / "paper_released.json").read_text())
        retire_order(pending, order, "session over", "its session is over", "adapter",
                     datetime(2026, 10, 17, 13, 30, tzinfo=timezone.utc), date(2026, 10, 17), "session:1")
        outbox = Outbox(self.pending + OUTBOX_SUFFIX)
        queued = [e for e in outbox.load() if e["event_type"] == "execution.order.retired"]
        self.assertEqual([e["id"] for e in queued], ["order-retired:tw-paper-1"])
        outbox.append(dict(queued[0], id="order-retired:tw-paper-1:session:1"))
        self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual([l["retirement"]["client_order_id"] for l in pending.never_sent()], ["tw-paper-1"])
        self.assertEqual([e for e in outbox.load() if e["event_type"] == "execution.order.retired"], [])
        recorded = [d for d in pending.decisions() if d.get("outbox")]
        self.assertEqual([[e["id"] for e in d["outbox"]] for d in recorded],
                         [["order-retired:tw-paper-1", "order-retired:tw-paper-1:session:1"]])

    def test_a_newline_terminated_damaged_settlement_line_is_refused_never_dropped_as_torn(self):
        # Only the file's unterminated last bytes can be a write cut short; a
        # whole damaged line followed by blank space is evidence, so the
        # command refuses and changes nothing (fail closed, AGENTS.md rule 6).
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        Path(pending.never_sent_path).write_text("not json\n   ", encoding="utf-8")
        self.assertEqual(self.settle_ended_run(), 1)
        self.assertEqual(Path(pending.never_sent_path).read_text(encoding="utf-8"), "not json\n   ")
        self.assertEqual(pending.handovers(), {})

    def test_a_decision_cut_short_mid_write_leaves_the_decisions_readable_and_settle_ended_run_runs_again(self):
        # A decision is written whole or not at all (a temporary file renamed
        # over the decisions file), so a stop mid-write never leaves a torn
        # line that would stop every later settlement and resolve (fail
        # closed, AGENTS.md).
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        real_open = open

        class CutShort:
            def __init__(self, f):
                self.f = f

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                self.f.close()

            def write(self, text):
                self.f.write(text[:len(text) // 2])
                self.f.flush()
                raise OSError("the power went mid-write")

            def __getattr__(self, name):
                return getattr(self.f, name)

        def cut_short(path, mode="r", *args, **kwargs):
            f = real_open(path, mode, *args, **kwargs)
            if str(path).startswith(pending.decisions_path) and mode in ("a", "w", "ab", "wb"):
                return CutShort(f)
            return f
        with mock.patch.object(relay_module, "open", cut_short, create=True):
            with self.assertRaises(OSError):
                settle_ended_run(pending, self.engine_log, "owner", "the run ended")
        pending.settled_orders()
        self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual([l["retirement"]["client_order_id"] for l in pending.never_sent()], ["tw-paper-1"])

    def test_settle_ended_run_never_settles_on_a_decision_recorded_with_no_input_or_no_run(self):
        # A decision recorded with no input or no run (by a relay before the
        # fields, or edited by hand) cannot say whose release, or which run,
        # it settled, so it is never settlement evidence: the order is listed
        # as not settled with that reason, and its sale stays attempted for
        # the owner to sell by hand (fail closed, AGENTS.md).
        decision = {"client_order_id": "tw-paper-1", "decision": "never-sent", "reason": "IBKR shows nothing",
                    "at": "2026-10-16T20:30:00Z", "session_date": "2026-10-16"}
        for label, recorded, missing in (
                ("no input", decision, "no input"),
                ("no run", dict(decision, input_id="session:1"), "no run")):
            with self.subTest(label):
                self.setUp()
                pending = PendingInput(self.pending)
                self.committed_by_the_first_run("session:1")
                pending.clear()
                Path(pending.decisions_path).write_text(json.dumps(recorded) + "\n", encoding="utf-8")
                self.committed_by_the_first_run("session:2")
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(self.settle_ended_run(), 0)
                self.assertEqual(pending.never_sent(), [])
                self.assertIn("order tw-paper-1 not settled: its last decision (never-sent) records " + missing,
                              printed.getvalue())
                self.assertIn("sale stays attempted", printed.getvalue())
        # The waiting input's never-sent mark backed only by such a decision
        # is refused the same way.
        self.setUp()
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        pending.mark("tw-paper-1", "never-sent")
        Path(pending.decisions_path).write_text(json.dumps(decision) + "\n", encoding="utf-8")
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(pending.never_sent(), [])
        self.assertIn("order tw-paper-1 not settled: its last decision (never-sent) records no input",
                      printed.getvalue())

    def test_settle_ended_run_refuses_an_order_whose_last_decision_records_a_malformed_run(self):
        # A run field that is present but not a run's identifier is damage,
        # never a decision from before the field: the order is refused,
        # never read past the check that the decision is this run's (fail
        # closed, AGENTS.md).
        for run in (42, None, "", " ", ["operator-run-approved:x"]):
            with self.subTest(run=run):
                self.setUp()
                self.left_waiting_by_the_first_run("session:1", commits=True)
                pending = PendingInput(self.pending)
                pending.mark("tw-paper-1", "never-sent")
                Path(pending.decisions_path).write_text(json.dumps({
                    "client_order_id": "tw-paper-1", "decision": "never-sent", "input_id": "session:1", "run": run,
                    "reason": "IBKR shows nothing", "at": "2026-10-16T20:30:00Z",
                    "session_date": "2026-10-16"}) + "\n", encoding="utf-8")
                printed = io.StringIO()
                with contextlib.redirect_stdout(printed):
                    self.assertEqual(self.settle_ended_run(), 0)
                self.assertEqual(pending.never_sent(), [])
                self.assertIn("order tw-paper-1 not settled: its last decision records run {!r}".format(run),
                              printed.getvalue())

    def engine_lock_fixture(self):
        self.setUp()
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        other = json.loads((TESTDATA / "never_sent.jsonl").read_text())
        other["log"] = "other.log"
        pending.write_never_sent([other])
        self.engine_lock = Path(self.dir.name) / "engine.lock"
        self.real_open, self.real_flock, self.real_fstat = os.open, fcntl.flock, os.fstat
        return pending

    def change_engine_lock(self, change):
        lock = self.engine_lock
        displaced = lock.with_suffix(".lock.displaced")
        if change == "unlink":
            lock.unlink()
        elif change == "hardlink":
            os.link(lock, displaced)
        else:
            lock.rename(displaced)
            if change == "symlink":
                lock.symlink_to(displaced)
                return
            # A resumed engine holds a different inode. Both still have
            # one link, so only the identity check can tell (ADR 0019).
            fd = self.real_open(lock, os.O_RDWR | os.O_CREAT | os.O_EXCL, 0o600)
            self.addCleanup(os.close, fd)
            self.real_flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            old, new = displaced.stat(), lock.stat()
            self.assertEqual((old.st_nlink, new.st_nlink), (1, 1))
            self.assertFalse(os.path.samestat(old, new))

    @contextlib.contextmanager
    def watch_engine_lock(self, pending, *, refused, after_lock=None, fail_at=None, expect_flock=True):
        """Check lock release and the settlement evidence even when the CLI handles the refusal (ADR 0019)."""
        def evidence():
            files = (pending.never_sent_path, pending.handover_path, pending.decisions_path,
                     pending.run_path, pending.path + OUTBOX_SUFFIX, pending.path)
            return {p: (p.lstat().st_ino, p.read_bytes()) for p in map(Path, files) if os.path.lexists(p)}

        attempts, fds, flocks = [], [], []
        inspections = 0
        io_error = OSError(errno.EIO, "inspection failed")

        def inspecting(fd):
            nonlocal inspections
            if fd in fds:
                inspections += 1
                if inspections == fail_at:
                    raise io_error
            return self.real_fstat(fd)

        def opening(path, flags, *args, **kwargs):
            if path != str(self.engine_lock):
                return self.real_open(path, flags, *args, **kwargs)
            try:
                fd = self.real_open(path, flags, *args, **kwargs)
            except OSError:
                attempts.append((flags, True))
                raise
            attempts.append((flags, False))
            fds.append(fd)
            return fd

        def locking(fd, operation):
            if fd not in fds:
                return self.real_flock(fd, operation)
            flocks.append(operation)
            if fail_at == "flock":
                raise OSError(errno.ENOLCK, "lock failed")
            self.real_flock(fd, operation)
            if after_lock and operation & fcntl.LOCK_SH:
                self.change_engine_lock(after_lock)

        before = evidence()
        with (mock.patch.object(relay_module.os, "open", opening),
              mock.patch.object(relay_module.os, "fstat", inspecting),
              mock.patch.object(relay_module.fcntl, "flock", locking),
              mock.patch.object(Outbox, "_strike_locked", autospec=True, side_effect=Outbox._strike_locked) as strike):
            yield attempts, io_error

        for fd in fds:
            with self.assertRaises(OSError) as closed:
                os.fstat(fd)
            self.assertEqual(closed.exception.errno, errno.EBADF)
        held = relay_module._lock(pending.lock_path)
        self.assertIsNotNone(held)
        os.close(held)
        self.assertEqual(len(attempts), 1)
        _, raised = attempts[0]
        self.assertEqual(len(fds), 0 if raised else 1)
        if refused:
            strike.assert_not_called()
            self.assertEqual(evidence(), before)
        else:
            strike.assert_called_once()
            self.assertEqual(inspections, 4)
        if isinstance(fail_at, int):
            self.assertEqual(inspections, fail_at)
        self.assertEqual(flocks, [fcntl.LOCK_SH | fcntl.LOCK_NB] if expect_flock else [])

    def check_engine_lock(self, pending, diagnostic, *, after_lock=None, withdrawal=False, fail_at=None,
                          expect_flock=True):
        prior = pending.never_sent()[0]
        with self.watch_engine_lock(pending, refused=bool(diagnostic), after_lock=after_lock,
                                    fail_at=fail_at, expect_flock=expect_flock) as (attempts, io_error):
            if diagnostic:
                with self.assertRaises(ResolveRefused) as refused:
                    settle_ended_run(pending, self.engine_log, "owner", "the run ended")
                self.assertIn(str(self.engine_lock), str(refused.exception))
                self.assertIn(diagnostic, str(refused.exception))
                self.assertIn("nothing is settled", str(refused.exception))
                self.assertNotIn("the adapter's", str(refused.exception))
                if isinstance(fail_at, int):
                    self.assertIs(refused.exception.__cause__, io_error)
            else:
                settle_ended_run(pending, self.engine_log, "owner", "the run ended")
        if not diagnostic and withdrawal:
            self.assertEqual(pending.never_sent(), [prior])
        elif not diagnostic:
            other, settled = pending.never_sent()
            self.assertEqual(other, prior)
            self.assertEqual((settled["log"], settled["retirement"]["client_order_id"]), ("engine.log", "tw-paper-1"))
            [decision] = pending.decisions()
            self.assertEqual((decision["client_order_id"], decision["decision"]),
                             ("tw-paper-1", relay_module.DECIDE_NEVER_SENT))
        return attempts[0]

    def test_settle_ended_run_refuses_an_engine_lock_replaced_while_it_is_locked(self):
        for change in ("replace", "symlink", "unlink", "hardlink", None):
            with self.subTest(change=change):
                pending = self.engine_lock_fixture()
                diagnostic = "not a regular file" if change == "symlink" else "changed"
                with mock.patch.object(relay_module, "_settle_ended_run", wraps=relay_module._settle_ended_run) as read:
                    self.check_engine_lock(pending, diagnostic if change else None, after_lock=change)
                self.assertEqual(read.call_count, 0 if change else 1)

    def test_settle_ended_run_refuses_a_non_regular_engine_lock_without_blocking(self):
        def timed_out(signum, frame):
            self.fail("blocked on FIFO {}".format(self.engine_lock))

        for kind in ("fifo", "symlink", "dangling-symlink", "directory", None):
            with self.subTest(kind=kind), contextlib.ExitStack() as cleanup:
                pending = self.engine_lock_fixture()
                lock = self.engine_lock
                if kind:
                    lock.unlink()
                if kind == "fifo":
                    os.mkfifo(lock)
                    previous = signal.signal(signal.SIGALRM, timed_out)
                    cleanup.callback(signal.signal, signal.SIGALRM, previous)
                    signal.alarm(5)
                    cleanup.callback(signal.alarm, 0)
                elif kind == "directory":
                    lock.mkdir()
                elif kind:
                    target = lock.with_suffix(".target")
                    if kind == "symlink":
                        target.touch()
                    lock.symlink_to(target)
                flags, raised = self.check_engine_lock(pending, "not a regular file" if kind else None,
                                                       expect_flock=kind is None)
                self.assertEqual(raised, kind in ("symlink", "dangling-symlink"))
                self.assertTrue(flags & os.O_NOFOLLOW)
                self.assertTrue(flags & os.O_NONBLOCK)

    def test_settle_ended_run_refuses_an_engine_lock_replaced_before_it_writes(self):
        for withdrawal, change in ((False, "replace"), (False, "unlink"), (False, None),
                                   (True, "replace"), (True, None)):
            with self.subTest(withdrawal=withdrawal, change=change):
                pending = self.engine_lock_fixture()
                if withdrawal:
                    # An owner correction leaves no decisions to record. The
                    # first write withdraws the settlement (ADR 0019).
                    settle_ended_run(pending, self.engine_log, "owner", "the run ended")
                    self.assertEqual(len(pending.never_sent()), 2)
                    self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                                 "IBKR shows it filled"]), 0)
                hook = "_never_sent_evidence" if withdrawal else "_retirements_of"
                original = getattr(relay_module, hook)

                def classified(*args, **kwargs):
                    result = original(*args, **kwargs)
                    if change:
                        self.change_engine_lock(change)
                    return result

                with mock.patch.object(relay_module, hook, side_effect=classified) as classify:
                    self.check_engine_lock(pending, "changed" if change else None, withdrawal=withdrawal)
                classify.assert_called_once()

    def test_settle_ended_run_refuses_and_closes_the_engine_lock_on_every_error(self):
        # Inspection 3 is the outbox's alias check. Inspection 4 is
        # the engine's check just before writing (ADR 0019).
        for fail_at in (1, 2, 4, "flock", None):
            with self.subTest(fail_at=fail_at):
                pending = self.engine_lock_fixture()
                diagnostic = "cannot be locked" if fail_at == "flock" else "cannot be inspected"
                self.check_engine_lock(pending, diagnostic if fail_at else None, fail_at=fail_at,
                                       expect_flock=fail_at != 1)

    def test_settle_ended_run_is_refused_while_the_ended_runs_engine_still_holds_its_instance_lock(self):
        # The engine holds an exclusive lock on one file in its state folder
        # for as long as it runs, whatever log it writes (cmd/engine
        # lockInstance): here it has resumed the run into another log, so
        # the ended log itself is not held, and the run has still not ended.
        # Nothing is settled for it (fail closed, AGENTS.md).
        pending = self.engine_lock_fixture()
        lock = str(self.engine_lock)
        held = os.open(lock, os.O_RDWR)
        fcntl.flock(held, fcntl.LOCK_EX)
        try:
            printed = io.StringIO()
            with self.watch_engine_lock(pending, refused=True), contextlib.redirect_stderr(printed):
                self.assertEqual(self.settle_ended_run(), 1)
            self.assertIn("still runs", printed.getvalue())
            self.assertIn(lock, printed.getvalue())
        finally:
            os.close(held)
        # Without the instance lock the run's end cannot be proved (ADR 0019).
        os.remove(lock)
        printed = io.StringIO()
        with self.watch_engine_lock(pending, refused=True, expect_flock=False), contextlib.redirect_stderr(printed):
            self.assertEqual(self.settle_ended_run(), 1)
        self.assertIn(lock + " does not exist", printed.getvalue())
        self.assertIn("This command neither creates nor withdraws a settlement", printed.getvalue())
        self.assertIn("any prior evidence that applies still stands", printed.getvalue())
        self.assertNotIn("stays attempted", printed.getvalue())
        Path(lock).touch()
        with self.watch_engine_lock(pending, refused=False):
            self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(len(pending.never_sent()), 2)

    def test_settle_ended_run_repairs_a_torn_last_line(self):
        # A write cut short (a power loss under an appending writer) leaves a
        # last line that is not whole; the command drops it, says so, and
        # writes the file whole again, atomically, so the approval can read
        # it (fail closed, AGENTS.md: only a torn tail, never another line).
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        Path(pending.never_sent_path).write_text('{"evidence":"unmarked","input_id":"sess', encoding="utf-8")
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(self.settle_ended_run(), 0)
        self.assertIn("torn", printed.getvalue())
        self.assertEqual([l["retirement"]["client_order_id"] for l in pending.never_sent()], ["tw-paper-1"])
        self.assertFalse(Path(pending.never_sent_path + ".tmp").exists())
        # A damaged line that is not the torn tail is refused, nothing changed.
        Path(pending.never_sent_path).write_text("not json\n" + Path(pending.never_sent_path).read_text())
        self.assertEqual(self.settle_ended_run(), 1)

    def test_a_settled_order_found_at_ibkr_is_marked_sent_and_its_settlement_withdrawn(self):
        # The owner who finds a settled order at IBKR marks it sent; settling
        # again then withdraws its line, so no approval retires an order that
        # was sent (fail closed, AGENTS.md).
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(len(pending.never_sent()), 1)
        self.assertEqual(relay_main(["resolve", self.pending, "tw-paper-1", "--sent", "--reason",
                                     "IBKR shows it filled"]), 0)
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(pending.never_sent(), [])
        self.assertIn("withdrawn", printed.getvalue())

    def test_settle_ended_run_is_refused_as_root_or_any_user_but_the_owner_of_the_adapters_files(self):
        self.left_waiting_by_the_first_run("session:1", commits=True)
        owner = os.stat(self.pending).st_uid
        for user in (owner + 1, 0):
            with self.subTest(user=user), mock.patch.object(relay_module, "_effective_user", return_value=user):
                with self.assertRaises(ResolveRefused) as refused:
                    settle_ended_run(PendingInput(self.pending), self.engine_log, "owner", "the run ended")
                self.assertIn("owner", str(refused.exception))
        self.assertEqual(PendingInput(self.pending).never_sent(), [])
        self.assertEqual(PendingInput(self.pending).handovers(), {})

    def test_settle_ended_run_names_the_order_the_adapter_recorded_it_refused(self):
        self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        pending.record_refusal("session:1", "tw-paper-1", "no contract ID")
        self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual([l["evidence"] for l in pending.never_sent()], ["refused"])

    def test_settle_ended_run_never_settles_an_order_the_ended_log_shows_retired_or_reported(self):
        # The ended run's engine already read the order's retirement, or a
        # venue's report on it (so it was sent): neither is settled again.
        for event_type, version, payload in (
                ("execution.order.retired", 1, {"account_id": "DU0000001", "client_order_id": "tw-paper-1",
                                                "instrument_id": "SPY", "side": "buy", "quantity": 9,
                                                "limit_price": 401.5, "reason": "session over",
                                                "detail": "session over", "retired_by": "adapter",
                                                "retired_at": "2026-10-16T20:30:00Z"}),
                (LIFECYCLE_TYPE, 2, {"account_id": "DU0000001", "client_order_id": "tw-paper-1",
                                     "order_id": "order:11:7", "instrument_id": "SPY", "side": "buy",
                                     "status": "submitted", "quantity": 9, "limit_price": 401.5,
                                     "occurred_at": "2026-10-16T20:30:00Z", "message": ""})):
            with self.subTest(event_type=event_type):
                self.setUp()
                self.left_waiting_by_the_first_run("session:1", commits=True)
                raw = json.dumps(payload, separators=(",", ":"))
                self.engine.decide({"id": "later:" + event_type, "type": event_type, "envelope_version": 1,
                                    "schema_version": version, "event_time": SESSION_CLOSED,
                                    "recorded_at": SESSION_CLOSED, "sequence": self.engine.next_sequence,
                                    "source": SOURCE, "configuration_hash": CONFIGURATION_HASH,
                                    "strategy_version": STRATEGY_VERSION, "payload": payload,
                                    "payload_hash": hashlib.sha256(raw.encode()).hexdigest()})
                self.assertEqual(self.settle_ended_run(), 0)
                self.assertEqual(PendingInput(self.pending).never_sent(), [])

    def test_settle_ended_run_is_refused_for_a_log_that_is_not_the_run_the_input_was_sent_to(self):
        second = self.left_waiting_by_the_first_run("session:2", commits=False)
        # engine.log never committed session:2, so it released nothing for it:
        # nothing is settled, and nothing refused, for the run it was sent to.
        self.assertEqual(self.settle_ended_run(), 0)
        self.assertEqual(relay_main(["settle-ended-run", self.pending, "--journal", str(second.path), "--by", "owner",
                                     "--reason", "the wrong log"]), 1)
        self.assertEqual(PendingInput(self.pending).never_sent(), [])
        self.assertEqual(PendingInput(self.pending).load()["id"], "session:2")

    def test_settle_ended_run_is_refused_without_a_person_and_a_reason_and_while_the_adapter_runs(self):
        self.left_waiting_by_the_first_run("session:1", commits=True)
        for by, reason in (("", "a reason"), ("adapter", "a reason"), ("owner", " ")):
            with self.subTest(by=by, reason=reason):
                self.assertEqual(relay_main(["settle-ended-run", self.pending, "--journal", self.engine_log,
                                             "--by", by, "--reason", reason]), 1)
        # An adapter holds the pending file's lock while it runs.
        held = os.open(PendingInput(self.pending).lock_path, os.O_RDWR | os.O_CREAT, 0o600)
        fcntl.flock(held, fcntl.LOCK_EX)
        try:
            self.assertEqual(self.settle_ended_run(), 1)
        finally:
            os.close(held)
        self.assertEqual(PendingInput(self.pending).never_sent(), [])
        self.assertEqual(PendingInput(self.pending).handovers(), {})

    def test_run_ended_is_refused_for_an_input_of_the_current_run(self):
        loop = self.loop(engine=Unanswered(self.engine, commits=False))
        loop.start()
        self.session_closed(loop)
        with self.assertRaises(EngineUnavailable):
            loop.step()
        loop.close()
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                     self.engine_log, "--reason", "not a fresh run"]), 1)
        self.assertEqual(PendingInput(self.pending).load()["id"], "session:1")
        self.assertEqual(loop.outbox.load()[0]["id"], "session:1")
        self.assertEqual(PendingInput(self.pending).run_ended(), [])

    def test_run_ended_is_refused_for_an_input_other_than_the_one_awaiting_its_reply(self):
        self.filled_under_the_first_run()
        second = self.left_waiting_by_the_first_run("session:2", commits=False)
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:9", "--journal",
                                     str(second.path), "--reason", "a typo"]), 1)
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:2", "--reason",
                                     "no log named"]), 1)
        self.assertEqual(PendingInput(self.pending).load()["id"], "session:2")

    def test_run_ended_reads_the_refusal_record_strictly_and_never_removes_one_it_cannot_read(self):
        # ADR 0026, note of 2026-12-12, item 4 (fail closed, AGENTS.md): a
        # refusal record the adapter cannot read is never removed when the
        # input is settled, so the settlement refuses with nothing recorded
        # or struck, and the record is kept byte for byte.
        second = self.left_waiting_by_the_first_run("session:1", commits=True)
        pending = PendingInput(self.pending)
        outbox = Outbox(self.pending + OUTBOX_SUFFIX)
        for malformed in ('{"client_order_id": "tw-paper-1"}', "not json"):
            with self.subTest(malformed=malformed):
                Path(pending.refused_path).write_text(malformed, encoding="utf-8")
                before = [outbox.load(), pending.load(), pending.run_ended(), pending.decisions(),
                          pending.handovers()]
                with self.assertRaises(HandoverRecordInvalid) as refused:
                    relay_module.resolve_run_ended(pending, "session:1", "a fresh run after a reboot",
                                                   str(second.path), today=SESSION)
                self.assertIn(pending.refused_path, str(refused.exception))
                self.assertEqual(Path(pending.refused_path).read_text(encoding="utf-8"), malformed)
                self.assertEqual([outbox.load(), pending.load(), pending.run_ended(), pending.decisions(),
                                  pending.handovers()], before, "nothing is struck and nothing is recorded")

    def test_after_an_earlier_runs_input_is_settled_the_fresh_runs_own_first_input_goes_through(self):
        self.filled_under_the_first_run()
        second = self.left_waiting_by_the_first_run("session:2", commits=False)
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:2", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]},
                    SESSION_CLOSED, input_id="session:3")
        self.settle(loop)
        self.assertEqual([e["id"] for e in second.inputs()][1:], ["session:3"])
        self.assertNotIn("session:2", [e["id"] for e in second.received])
        self.assertEqual(loop.outbox.load(), [])

    def test_run_ended_settles_each_report_on_an_earlier_runs_order_so_none_drains_into_the_fresh_run(self):
        # While the earlier run's engine decided, IBKR's report on an order
        # it released was recorded behind the input awaiting its reply.
        self.filled_under_the_first_run()
        second = self.left_waiting_by_the_first_run("session:2", commits=False)
        behind = {"id": "ibkr:execution.order.lifecycle:late", "event_type": LIFECYCLE_TYPE, "schema_version": 2,
                  "event_time": "2026-10-16T20:00:01Z",
                  "payload": {"client_order_id": "tw-paper-1", "status": "canceled",
                              "occurred_at": "2026-10-16T20:00:01Z"}}
        Outbox(self.pending + OUTBOX_SUFFIX).append(behind)
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:2", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        self.assertEqual(Outbox(self.pending + OUTBOX_SUFFIX).load(), [], "struck off at the settlement")
        recorded = PendingInput(self.pending).run_ended()
        self.assertEqual([[e["id"] for e in r["outbox"]] for r in recorded], [[behind["id"]]])
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.settle(loop)
        self.assertEqual([e["type"] for e in second.received], ["operator.run.approved"])
        self.assertEqual(loop.outbox.load(), [])
        with self.subTest("the same report reappears after settlement"):
            loop.outbox.append(behind)
            with self.removals_watched() as spies:
                loop.step()
            spies["strike"].assert_called_once_with(loop.outbox, behind["id"])
            spies["_settled"].assert_called_once_with(loop, behind["id"], answered=False)
            spies["exchange"].assert_not_called()
            self.assertEqual(loop.outbox.load(), [])

    def test_run_ended_keeps_an_input_recorded_for_the_fresh_run_and_it_is_delivered(self):
        # The session's close, a producer of its own, records its input for
        # the fresh run while the adapter sits stopped on the earlier run's
        # input. Only what provably belongs to the earlier run is struck: a
        # report on an order that run released.
        self.filled_under_the_first_run()
        second = self.left_waiting_by_the_first_run("session:2", commits=False)
        outbox = Outbox(self.pending + OUTBOX_SUFFIX)
        report = {"id": "ibkr:execution.order.lifecycle:late", "event_type": LIFECYCLE_TYPE, "schema_version": 2,
                  "event_time": "2026-10-16T20:00:01Z",
                  "payload": {"client_order_id": "tw-paper-1", "status": "canceled",
                              "occurred_at": "2026-10-16T20:00:01Z"}}
        fresh = {"id": "session:3", "event_type": "market.session.closed", "schema_version": 1,
                 "event_time": SESSION_CLOSED, "payload": {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]}}
        outbox.append(report)
        outbox.append(fresh)
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:2", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        self.assertEqual([e["id"] for e in outbox.load()], ["session:3"])
        self.assertEqual([[e["id"] for e in r["outbox"]] for r in PendingInput(self.pending).run_ended()],
                         [[report["id"]]])
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.settle(loop)
        self.assertEqual([e["id"] for e in second.inputs()][1:], ["session:3"])
        self.assertEqual(loop.outbox.load(), [])

    def test_a_stop_as_an_answered_input_is_struck_off_leaves_it_awaiting_so_a_fresh_run_never_takes_it(self):
        # The entry is struck off before the input awaiting its reply is
        # cleared: a stop between the two leaves the input awaiting, which a
        # fresh run refuses (EarlierRunInput), never an outbox entry it would
        # take for its own.
        class Stopped(Exception):
            pass
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        strike = loop.outbox.strike

        def stop_once(input_id):
            loop.outbox.strike = strike
            raise Stopped("the adapter stopped as it struck the input off")
        loop.outbox.strike = stop_once
        with self.assertRaises(Stopped):
            self.settle(loop)
        loop.close()
        placed = len(self.fake.placed)
        second = self.fresh_run("engine.log", "run-2.log")
        restarted = self.loop(engine=second, engine_log=second.path)
        with self.assertRaises(EarlierRunInput):
            restarted.start()
        restarted.close()
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        settled = self.loop(engine=second, engine_log=second.path)
        settled.start()
        self.settle(settled)
        self.assertEqual([e["type"] for e in second.received], ["operator.run.approved"])
        self.assertEqual(settled.outbox.load(), [])
        self.assertEqual(len(self.fake.placed), placed)

    def test_a_restart_seeds_each_orders_status_from_the_oldest_run_to_the_newest(self):
        # Run one journals tw-paper-1 working; run two journals IBKR's
        # cancellation of it. A third run reads both: the later status is the
        # one the journal holds, so IBKR's replay of the cancellation is
        # never recorded again.
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        loop.close()
        second = self.fresh_run("engine.log", "run-2.log")
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.fake.status(7, "Cancelled", filled="0", remaining="9")
        self.settle(loop)
        loop.close()
        self.assertEqual([e["payload"]["status"] for e in second.inputs(LIFECYCLE_TYPE)], ["canceled"])
        third = self.fresh_run("run-2.log", "run-3.log")
        loop = self.loop(engine=third, engine_log=third.path)
        loop.start()
        self.settle(loop)
        self.assertEqual([e["type"] for e in third.received], ["operator.run.approved"])
        self.assertEqual(loop.outbox.load(), [])

    def struck_status_then_cancelled(self, struck_at):
        """Run one's working status of tw-paper-1, recorded at struck_at, struck at a settlement; run two commits IBKR's cancellation.

        A third run seeds the journal in the records' durable order (each
        run of the chain, then the settlements of the runs it ended), so the
        cancellation, not the older struck status, is the order's latest
        whatever the struck status's time, and IBKR's replay of it is never
        recorded again.
        """
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        loop.close()
        working = self.engine.inputs(LIFECYCLE_TYPE)[-1]
        second = self.left_waiting_by_the_first_run("session:2", commits=False)
        Outbox(self.pending + OUTBOX_SUFFIX).append({
            "id": "ibkr:execution.order.lifecycle:replayed", "event_type": LIFECYCLE_TYPE,
            "schema_version": working["schema_version"], "event_time": struck_at,
            "payload": dict(working["payload"], occurred_at=struck_at)})
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:2", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        self.assertEqual([[o["id"] for o in r["outbox"]] for r in PendingInput(self.pending).run_ended()],
                         [["ibkr:execution.order.lifecycle:replayed"]])
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.fake.status(7, "Cancelled", filled="0", remaining="9")
        self.settle(loop)
        loop.close()
        cancelled = second.inputs(LIFECYCLE_TYPE)
        self.assertEqual([e["payload"]["status"] for e in cancelled], ["canceled"])
        self.assertEqual(cancelled[0]["payload"]["occurred_at"], "2026-10-17T13:30:00Z")
        third = self.fresh_run("run-2.log", "run-3.log")
        loop = self.loop(engine=third, engine_log=third.path)
        loop.start()
        self.fake.status(7, "Cancelled", filled="0", remaining="9")
        self.settle(loop)
        self.assertEqual([e["type"] for e in third.received], ["operator.run.approved"])
        self.assertEqual(loop.outbox.load(), [])

    def test_a_struck_working_status_never_outlives_a_later_runs_cancellation_of_the_same_order(self):
        self.struck_status_then_cancelled("2026-10-17T13:29:00Z")

    def test_a_struck_status_of_the_same_second_as_a_later_runs_cancellation_never_outlives_it(self):
        self.struck_status_then_cancelled("2026-10-17T13:30:00Z")

    def test_a_struck_status_stamped_after_a_later_runs_cancellation_by_a_clock_set_back_never_outlives_it(self):
        # The adapter stamps a status with its own clock as it receives it
        # (IBKR's orderStatus carries no time), so a clock set back between
        # the two can stamp the older status the later time.
        self.struck_status_then_cancelled("2026-10-17T13:31:00Z")

    def test_the_input_awaiting_its_reply_is_seeded_in_its_place_at_the_outboxs_head(self):
        # A stop mid-exchange leaves the input awaiting its reply and still
        # at the outbox's head, with IBKR's later reports behind it. Of the
        # same second, the later report is the order's latest status.
        loop = self.loop()
        status = {"account_id": ACCOUNT, "order_id": "order:1:7", "client_order_id": "tw-paper-1",
                  "occurred_at": "2026-10-17T13:30:00Z"}
        submitted = {"id": "ibkr:execution.order.lifecycle:1", "event_type": LIFECYCLE_TYPE, "schema_version": 2,
                     "event_time": "2026-10-17T13:30:00Z", "payload": dict(status, status="submitted")}
        loop.outbox.append(submitted)
        loop.outbox.append(dict(submitted, id="ibkr:execution.order.lifecycle:2",
                                payload=dict(status, status="canceled")))
        PendingInput(self.pending).save({"id": submitted["id"], "type": LIFECYCLE_TYPE, "schema_version": 2,
                                         "recorded_at": "2026-10-17T13:30:00Z", "payload": submitted["payload"]})
        records = loop._journalled([("run-1", SimpleNamespace(inputs=[]))])
        self.assertEqual([r.payload["status"] for r in records], ["submitted", "canceled"])

    def test_a_report_a_runs_log_marks_as_refused_is_seeded_as_refused_wherever_a_copy_lies(self):
        # The run-ended settlement and the input awaiting its reply hold the
        # report without its mark: only the log of the run that read it has it.
        loop = self.loop()
        pending = PendingInput(self.pending)

        def report(name, n, **mark):
            payload = {"account_id": ACCOUNT, "order_id": "order:1:{}".format(n), "client_order_id": name,
                       "status": "canceled", "occurred_at": "2026-10-17T13:30:00Z"}
            return SimpleNamespace(id="in:" + name, event_type=LIFECYCLE_TYPE, schema_version=2, payload=payload,
                                   **dict({"refused": None, "damaged": None}, **mark))

        marked, plain, waiting = report("tw-a", 1, refused="x"), report("tw-b", 2), report("tw-c", 3, refused="x")
        for item, run in ((marked, "run-0"), (marked, "run-1"), (plain, "run-1")):
            pending.record_run_ended({
                "input": {"id": item.id, "type": LIFECYCLE_TYPE, "schema_version": 2, "payload": item.payload},
                "refused": "run ended", "reason": "a fresh run", "run": run, "unsent": [], "outbox": [],
                "at": "2026-10-17T13:30:00+00:00", "session_date": "2026-10-17"})
        pending.save({"id": waiting.id, "type": LIFECYCLE_TYPE, "schema_version": 2,
                      "recorded_at": "2026-10-17T13:30:00Z", "payload": waiting.payload})

        def seeded(current):
            chain = [("run-2", SimpleNamespace(inputs=current)), ("run-1", SimpleNamespace(inputs=[marked, plain]))]
            return [(r.payload["client_order_id"], isinstance(r, RefusedRecord)) for r in loop._journalled(chain)]
        # Settled in a run the chain does not read, a copy has no mark to go by.
        self.assertEqual(seeded([waiting]), [("tw-a", False), ("tw-a", True), ("tw-b", False), ("tw-a", True),
                                             ("tw-b", False), ("tw-c", True), ("tw-c", True)])
        # Not read yet by the run now running, it reads as before.
        self.assertEqual(seeded([])[-1], ("tw-c", False))
        # Counted as well as refused, its copy reads as counted.
        self.assertEqual(seeded([waiting, report("tw-c", 3)])[-1], ("tw-c", False))

    def test_a_damaged_mark_stops_the_adapter_at_start(self):
        item = SimpleNamespace(id="in:1", event_type="market.session.closed", schema_version=1, payload={},
                               refused=None, damaged="the log cannot be read at line 4")
        with self.assertRaises(ReportRecordInvalid) as raised:
            self.loop()._journalled([("run-1", SimpleNamespace(inputs=[item]))])
        self.assertIn("line 4", str(raised.exception))

    def test_a_settlement_is_seeded_after_the_run_it_ended_and_before_the_runs_after_it(self):
        # One of a run older than the chain was made before every run of it.
        loop = self.loop()
        pending = PendingInput(self.pending)

        def status(name, n):
            return {"account_id": ACCOUNT, "order_id": "order:1:{}".format(n), "client_order_id": name,
                    "status": name, "occurred_at": "2026-10-17T13:30:00Z"}

        def settle(run, name, n):
            pending.record_run_ended({
                "input": {"id": "session:" + name, "type": LIFECYCLE_TYPE, "schema_version": 2,
                          "payload": status(name, n)},
                "refused": "run ended", "reason": "a fresh run", "run": run, "unsent": [], "outbox": [],
                "at": "2026-10-17T13:30:00+00:00", "session_date": "2026-10-17"})

        def log(*names):
            return SimpleNamespace(inputs=[SimpleNamespace(id="logged:" + name, event_type=LIFECYCLE_TYPE,
                                                           schema_version=2, payload=status(name, n), refused=None,
                                                           damaged=None)
                                           for name, n in names])
        settle("run-0", "older-than-the-chain", 1)
        settle("run-1", "ended-run-1", 2)
        chain = [("run-3", log(("run-3", 4))), ("run-2", log(("run-2", 5))), ("run-1", log(("run-1", 6)))]
        self.assertEqual([r.payload["status"] for r in loop._journalled(chain)],
                         ["older-than-the-chain", "run-1", "ended-run-1", "run-2", "run-3"])

    def test_a_settlement_with_no_recorded_run_stops_the_adapter_at_start(self):
        # Its place among the runs cannot be known, so its statuses are never
        # seeded at a guessed one: a person checks the file.
        PendingInput(self.pending).record_run_ended({
            "input": {"id": "session:9", "type": LIFECYCLE_TYPE, "schema_version": 2,
                      "payload": {"account_id": ACCOUNT, "order_id": "order:1:7", "client_order_id": "tw-paper-1",
                                  "status": "submitted", "occurred_at": "2026-10-17T13:30:00Z"}},
            "refused": "run ended", "reason": "a fresh run", "run": None, "unsent": [], "outbox": [],
            "at": "2026-10-17T13:30:00+00:00", "session_date": "2026-10-17"})
        loop = self.loop()
        try:
            with self.assertRaises(HandoverRecordInvalid) as raised:
                loop.start()
        finally:
            loop.close()
        self.assertIn(self.pending + ".run-ended", str(raised.exception))
        self.assertEqual(self.fake.placed, [])

    def test_a_queued_report_at_a_version_never_written_stops_the_adapter_at_start_naming_the_way_out(self):
        for event_type in (LIFECYCLE_TYPE, FILL_TYPE):
            with self.subTest(event_type):
                Path(self.pending + OUTBOX_SUFFIX).unlink(missing_ok=True)
                Outbox(self.pending + OUTBOX_SUFFIX).append({
                    "id": "ibkr:report:odd", "event_type": event_type, "schema_version": 99,
                    "event_time": "2026-10-17T13:31:00Z", "payload": {"client_order_id": "tw-paper-1"}})
                loop = self.loop()
                try:
                    with self.assertRaises(ReportRecordInvalid) as raised:
                        loop.start()
                finally:
                    loop.close()
                for part in ("ibkr:report:odd", "version 99", "tw-paper-1", "Treat the order as sent", "fresh run"):
                    self.assertIn(part, str(raised.exception))
                self.assertEqual(self.fake.placed, [])

    def test_a_report_whose_event_time_cannot_be_read_stops_the_adapter_at_start(self):
        # Read strictly, like every other record the adapter keeps: a report
        # the adapter did not write as it writes one is never seeded.
        status = {"account_id": ACCOUNT, "order_id": "order:1:7", "client_order_id": "tw-paper-1",
                  "status": "submitted"}
        for occurred_at in (None, 7, "", "not a time", "2026-10-17T13:31:00"):
            with self.subTest(occurred_at=occurred_at):
                Path(self.pending + OUTBOX_SUFFIX).unlink(missing_ok=True)
                Outbox(self.pending + OUTBOX_SUFFIX).append({
                    "id": "ibkr:execution.order.lifecycle:odd", "event_type": LIFECYCLE_TYPE, "schema_version": 2,
                    "event_time": "2026-10-17T13:31:00Z", "payload": dict(status, occurred_at=occurred_at)})
                loop = self.loop()
                try:
                    with self.assertRaises(ReportRecordInvalid) as raised:
                        loop.start()
                finally:
                    loop.close()
                for part in ("ibkr:execution.order.lifecycle:odd", self.pending + OUTBOX_SUFFIX, "occurred_at"):
                    self.assertIn(part, str(raised.exception))
                self.assertEqual(self.fake.placed, [])

    def test_an_outbox_entry_recorded_at_a_settlement_is_never_sent_even_if_the_strike_was_cut_short(self):
        # A stop between the settlement's record and its strike: the record
        # alone keeps the entry from the fresh run.
        self.filled_under_the_first_run()
        second = self.left_waiting_by_the_first_run("session:2", commits=False)
        outbox = Outbox(self.pending + OUTBOX_SUFFIX)
        behind = {"id": "ibkr:execution.order.lifecycle:late", "event_type": LIFECYCLE_TYPE, "schema_version": 2,
                  "event_time": "2026-10-16T20:00:01Z",
                  "payload": {"client_order_id": "tw-paper-1", "occurred_at": "2026-10-16T20:00:01Z"}}
        outbox.append(behind)
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:2", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        if behind["id"] not in {e["id"] for e in outbox.load()}:
            outbox.append(behind)
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.settle(loop)
        self.assertEqual([e["type"] for e in second.received], ["operator.run.approved"])
        self.assertEqual(loop.outbox.load(), [])

    def test_a_settlement_record_whose_outbox_entries_are_not_as_the_adapter_writes_them_is_refused(self):
        self.filled_under_the_first_run()
        second = self.left_waiting_by_the_first_run("session:2", commits=False)
        self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:2", "--journal",
                                     str(second.path), "--reason", "a fresh run after a reboot"]), 0)
        path = Path(self.pending + ".run-ended")
        good = json.loads(path.read_text(encoding="utf-8"))
        for bad in ("not a list", [{"id": "x"}], [7]):
            with self.subTest(outbox=bad):
                path.write_text(json.dumps(dict(good, outbox=bad)) + "\n", encoding="utf-8")
                with self.assertRaises(HandoverRecordInvalid):
                    PendingInput(self.pending).run_ended()

    def test_two_unapproved_starts_are_two_runs_and_the_first_ones_input_stops_the_second(self):
        # Neither run holds a Run approval; each is named by its log's first
        # committed input, the configuration, which a resume copies.
        loop = self.loop(engine=Unanswered(self.engine, commits=False))
        loop.start()
        self.session_closed(loop)
        with self.assertRaises(EngineUnavailable):
            loop.step()
        loop.close()
        other = LoggedEngine(str(Path(self.dir.name) / "other.log"), started_at="2026-10-17T13:30:00Z")
        restarted = self.loop(engine=other, engine_log=str(other.path))
        with self.assertRaises(EarlierRunInput) as caught:
            restarted.start()
        self.assertIn("session:1", str(caught.exception))
        self.assertEqual(other.received, [])

    def test_two_unapproved_starts_with_the_same_configuration_and_as_of_share_one_identity(self):
        # The known residual: with no Run approval, a run is named by its
        # configuration and as-of time, which a second start from the same
        # run.env repeats, so the second start is taken for a resume of the
        # first and is asked for the first one's waiting input. The manual
        # forbids starting a first run again the same day without an
        # approval (a crashed first run is resumed instead).
        loop = self.loop(engine=Unanswered(self.engine, commits=False))
        loop.start()
        self.session_closed(loop)
        with self.assertRaises(EngineUnavailable):
            loop.step()
        loop.close()
        again = LoggedEngine(str(Path(self.dir.name) / "again.log"))
        self.assertEqual(run_identity(str(again.path)), run_identity(self.engine_log))
        restarted = self.loop(engine=again, engine_log=str(again.path))
        restarted.start()
        self.assertEqual([e["id"] for e in again.received], ["session:1"])

    def test_an_approved_fresh_run_resumed_after_a_crash_takes_its_own_input_awaiting_its_reply(self):
        self.filled_under_the_first_run()
        second = self.fresh_run("engine.log", "run-2.log")
        loop = self.loop(engine=Unanswered(second, commits=False), engine_log=second.path)
        loop.start()
        loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]},
                    SESSION_CLOSED, input_id="session:3")
        with self.assertRaises(EngineUnavailable):
            loop.step()
        loop.close()
        # The resume copies the crashed run's records, its Run approval
        # included, into a log of its own.
        resumed_path = Path(self.dir.name) / "run-2-resumed.log"
        resumed_path.write_text(Path(second.path).read_text(encoding="utf-8"), encoding="utf-8")
        resumed = LoggedEngine(str(resumed_path))
        restarted = self.loop(engine=resumed, engine_log=str(resumed_path))
        restarted.start()
        self.settle(restarted)
        self.assertEqual([e["id"] for e in resumed.received], ["session:3"])
        self.assertIsNone(PendingInput(self.pending).load())
        self.assertEqual(restarted.outbox.load(), [])

    def test_ibkr_refusing_the_order_in_read_only_mode_reaches_the_engine_as_invalid_with_its_reason(self):
        def read_only(order_id, contract_, order_):
            self.fake.callbacks.error(order_id, 321, "Error validating request.-'bW' : cause - The API interface is "
                                                     "currently in Read-Only mode.")
        self.fake.on_place = read_only
        loop = self.loop()
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        lifecycle = self.engine.inputs(LIFECYCLE_TYPE)
        self.assertEqual(len(lifecycle), 1)
        self.assertEqual((lifecycle[0]["payload"]["status"], lifecycle[0]["payload"]["client_order_id"]),
                         ("invalid", "tw-paper-1"))
        self.assertIn("Read-Only", lifecycle[0]["payload"]["message"])

    def test_an_outbox_entry_under_a_committed_id_with_other_content_stops_the_adapter(self):
        loop = self.loop()
        self.fake.on_place = self.fake.accept
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        loop.close()
        changed = {"id": "session:1", "event_type": "market.session.closed", "schema_version": 1,
                   "event_time": SESSION_CLOSED, "payload": {"period_end": SESSION_CLOSED, "instrument_ids": ["QQQ"]}}
        loop.outbox.append(changed)
        restarted = self.loop()
        restarted.start()
        with self.assertRaises(OutboxInvalid) as caught:
            restarted.step()
        self.assertIn("session:1", str(caught.exception))
        self.assertEqual(restarted.outbox.load(), [changed], "the entry is kept for a person")

    # A type no start rule judges: no margin, close, report-version,
    # retirement or extra-snapshot rule reads an account.cost, so a copy of
    # one reaches the drain (each case's start() proves it).
    UNJUDGED = "account.cost"

    def unjudged_copy(self, ident="cost:1", **fields):
        """An ordinary outbox entry of a type no start rule judges, its synthetic payload holding false, 1 and null."""
        entry = {"id": ident, "event_type": self.UNJUDGED, "schema_version": 1, "event_time": "2026-10-16T20:00:00Z",
                 "payload": {"amount": 1, "waived": False, "note": None}}
        entry.update(fields)
        return entry

    def envelope_of(self, loop, entry, *dropped, **stated):
        """The input the loop builds for entry (_envelope), as a pending file saves it and a settlement keeps it,
        less the fields dropped and with those stated."""
        envelope = loop._envelope({k: entry[k] for k in OUTBOX_FIELDS}, read_engine_log(self.engine_log))
        for name in dropped:
            del envelope[name]
        envelope.update(stated)
        return envelope

    def settle_as_resolve_does(self, settled_input, listed=(), run="run-0"):
        """One .run-ended line in the shape resolve --run-ended writes, settling settled_input with listed behind it."""
        PendingInput(self.pending).record_run_ended({
            "input": settled_input, "refused": RUN_ENDED, "reason": "a fresh run", "run": run,
            "unsent": [], "outbox": list(listed), "at": "2026-10-17T13:30:00+00:00", "session_date": "2026-10-17"})

    def started_behind(self, loop, settled_inputs, queued, ahead=(), listed=()):
        """Fixture B: a line per settled input, each under its own run (and, with listed, one more listing those
        copies behind an input of another ID), ahead then queued in the outbox; then loop is started."""
        # Its own run each: a same-run repeat adding nothing is refused when
        # read (docs/manual/redelivery.md, "Who runs the commands").
        for i, settled in enumerate(settled_inputs):
            self.settle_as_resolve_does(settled, run="run-{}".format(i))
        if listed:
            self.settle_as_resolve_does(self.envelope_of(loop, self.unjudged_copy("cost:ahead")), listed)
        for entry in (*ahead, queued):
            loop.outbox.append(entry)
        loop.start()
        return loop

    @contextlib.contextmanager
    def removals_watched(self):
        """Wrapping spies on every way the drain removes, records, settles or sends an entry; each still acts."""
        from delivery import Deliverer
        from relay import Relay
        spies = {}
        with contextlib.ExitStack() as stack:
            for owner, name in ((Outbox, "strike"), (Outbox, "strike_all"), (PendingInput, "record_run"),
                                (Relay, "exchange"), (AdapterLoop, "_settled"), (Deliverer, "dropped")):
                spies[name] = stack.enter_context(mock.patch.object(owner, name, autospec=True,
                                                                    side_effect=getattr(owner, name)))
            yield spies

    def assert_kept_unsent(self, loop, ident, engine=None, watched=(), *, listed=False):
        """step() stops for a person at the copy under ident: one line naming it masked and the files, nothing written,
        struck, settled, recorded or sent."""
        engine = engine or self.engine
        files = [self.pending + OUTBOX_SUFFIX, self.pending + ".run-ended", self.pending, loop.pending.run_path,
                 *watched]
        before = {p: Path(p).read_bytes() if os.path.exists(p) else None for p in files}
        received, placed = list(engine.received), len(self.fake.placed)
        with self.removals_watched() as spies, self.assertRaises(OutboxInvalid) as caught:
            loop.step()
        for name, spy in spies.items():
            self.assertEqual(spy.call_args_list, [], name)
        self.assertEqual({p: Path(p).read_bytes() if os.path.exists(p) else None for p in files}, before)
        self.assertEqual(engine.received, received)
        self.assertEqual(len(self.fake.placed), placed)
        message = str(caught.exception)
        self.assertNotIsInstance(caught.exception, WhileRunningRefused)
        self.assertNotIn("\n", message)
        stop = outbox_guard._do_not_edit(loop.pending, loop.outbox, loop.delivery)
        self.assertTrue(message.endswith(stop), message)
        self.assertIn(".run-ended", stop)
        summary = message[:-len(stop)]
        if outbox_guard._CHECK_PENDING in summary:
            summary = summary[:summary.index(outbox_guard._CHECK_PENDING)]
        self.assertEqual(summary, "outbox {} differs from .run-ended{}, kept unsent: ".format(
            relay_module._shown_id(ident), " (listed)" if listed else ""))
        self.assertLessEqual(len(summary), 120, summary)
        self.assertNotIn("resolve --run-ended", message)
        return message

    def queue_stream_batch(self, envelopes, *, recorded_run=None, staged_tail=(), queuing=False):
        from delivery import DeliveryRecord, StagedBatch, STAGED_SUFFIX
        from test_drain_payload_identity import entry
        from test_outbox_guard import snapshot
        record = DeliveryRecord(self.pending + DELIVERED_SUFFIX)
        run = recorded_run or envelopes[0]["correlation_id"]
        batch = {"run": run, "snapshot": "snapshot",
                 "files": [{"name": "boost-2027-01-14.jsonl", "sha256": "0" * 64,
                            "lines": len(envelopes) + len(staged_tail)}]}
        queued = [entry(e) for e in envelopes]
        if queuing:
            queued.insert(0, dict(snapshot("snapshot"), run=run))
        if staged_tail:
            staged = StagedBatch(record.path + STAGED_SUFFIX)
            batch["staged"] = staged.write(json.dumps(e) for e in queued + [entry(e) for e in staged_tail])
        record.begin(batch)
        Outbox(self.pending + OUTBOX_SUFFIX).extend(queued)
        if not queuing:
            record.mark_queued(len(queued) if staged_tail else None)

    def assert_settled_batch_kept(self, loop, ident, reason):
        before = saved_evidence(loop.pending, loop.outbox)
        record = Path(self.pending + DELIVERED_SUFFIX).read_bytes()
        with self.removals_watched() as spies, self.assertRaises(OutboxInvalid) as caught:
            loop.step()
        for spy in spies.values():
            spy.assert_not_called()
        self.assertEqual(saved_evidence(loop.pending, loop.outbox), before)
        self.assertEqual(Path(self.pending + DELIVERED_SUFFIX).read_bytes(), record)
        self.assertEqual(self.engine.received, [])
        message = str(caught.exception)
        self.assertTrue(message.startswith(f"outbox {relay_module._shown_id(ident)} {reason}, kept unsent: "), message)
        self.assertTrue(message.endswith(outbox_guard._do_not_edit(loop.pending, loop.outbox, loop.delivery)))
        return message

    def test_a_settled_market_data_input_absent_from_the_run_log_stops_kept_unsent(self):
        from test_delivery import FRIDAY, RUN, session_envelopes
        from test_outbox_guard import PAGE_REASON
        bar, close = session_envelopes([FRIDAY])
        long_bar = dict(bar, id="bar:" + "x" * 80)
        for batch in ([bar], [close], [bar, close], [long_bar]):
            with self.subTest(ids=[e["id"] for e in batch]):
                self.setUp()
                streams = Path(self.dir.name) / "streams"
                (streams / RUN).mkdir(parents=True)
                for i, envelope in enumerate(batch):
                    self.settle_as_resolve_does(envelope, run=f"prior-{i}")
                self.queue_stream_batch(batch)
                for _ in range(2):
                    loop = self.loop(streams=str(streams))
                    loop.start()
                    self.assertEqual(loop.delivery._tracking["ids"], {e["id"] for e in batch})
                    with mock.patch.object(loop_module, "_pending_there", return_value=batch == [long_bar]):
                        message = self.assert_settled_batch_kept(loop, batch[0]["id"], "settled data absent from run log")
                    self.assertEqual(loop.delivery._tracking["struck"], 0)
                    self.assertEqual(loop.delivery._tracking["answered"], 0)
                    if batch == [long_bar]:
                        self.assertEqual(len(relay_module._shown_id(long_bar["id"])), 64)
                        page = "adapter stopped: OutboxInvalid: " + message
                        self.assertIn(outbox_guard._CHECK_PENDING, page[:PAGE_REASON])
                    loop.close()

    def test_a_settled_input_the_run_log_holds_is_struck_only_after_its_committed_content_matches(self):
        from test_delivery import FRIDAY, session_envelopes
        from test_drain_payload_identity import entry
        bar = session_envelopes([FRIDAY])[0]
        for changed in (False, True):
            with self.subTest(changed=changed):
                self.setUp()
                committed = dict(bar, sequence=self.engine.next_sequence)
                if changed:
                    committed["payload"] = dict(bar["payload"], raw={"close": 401.0})
                    raw = json.dumps(committed["payload"], separators=(",", ":")).encode()
                    committed["payload_hash"] = hashlib.sha256(raw).hexdigest()
                self.engine.decide(committed)
                loop = self.started_behind(self.loop(), [bar], entry(bar))
                with self.removals_watched() as spies:
                    if changed:
                        with self.assertRaisesRegex(OutboxInvalid, "carries other content than the input the engine committed"):
                            loop.step()
                        self.assertEqual(loop.outbox.load(), [entry(bar)])
                        for spy in spies.values():
                            spy.assert_not_called()
                    else:
                        loop.step()
                        spies["strike"].assert_called_once_with(loop.outbox, bar["id"])
                        spies["_settled"].assert_called_once_with(loop, bar["id"], answered=False)
                        spies["exchange"].assert_not_called()
                        self.assertEqual(loop.outbox.load(), [])

    def test_a_broken_record_chain_cannot_prove_delivery_of_a_settled_input(self):
        from test_delivery import FRIDAY, session_envelopes
        from test_drain_payload_identity import entry
        bar = session_envelopes([FRIDAY])[0]
        for broken_read in ("followed", "whole"):
            with self.subTest(broken_read=broken_read):
                self.setUp()
                self.engine.decide(dict(bar, sequence=self.engine.next_sequence))
                loop = self.started_behind(self.loop(), [bar], entry(bar))
                before = saved_evidence(loop.pending, loop.outbox)
                path = Path(self.engine_log)
                # Change a hashed ID after startup, leaving the bar and its payload intact.
                original = path.read_bytes()
                damaged = original.replace(b'"id":"configuration:', b'"id":"changed:', 1)
                follow = loop._read_followed_log

                def switch_log_after_read():
                    reading = follow()
                    path.write_bytes(damaged if broken_read == "whole" else original)
                    return reading

                if broken_read == "followed":
                    path.write_bytes(damaged)
                with mock.patch.object(loop, "_read_followed_log", switch_log_after_read), self.removals_watched() as spies:
                    with self.assertRaisesRegex(ResolveRefused, "breaks its record hash chain"):
                        loop.step()
                for spy in spies.values():
                    spy.assert_not_called()
                self.assertEqual(saved_evidence(loop.pending, loop.outbox), before)

    def test_duplicate_commits_cannot_prove_delivery_even_when_the_last_matches(self):
        from test_delivery import FRIDAY, session_envelopes
        from test_drain_payload_identity import entry
        bar = session_envelopes([FRIDAY])[0]
        for first_close in (401.0, 400.5):
            with self.subTest(first_close=first_close):
                self.setUp()
                payload = dict(bar["payload"], raw={"close": first_close})
                digest = hashlib.sha256(json.dumps(payload, separators=(",", ":")).encode()).hexdigest()
                self.engine.decide(dict(bar, sequence=self.engine.next_sequence, payload=payload, payload_hash=digest))
                # Bypass only the double's replay lookup. Both committed groups
                # keep their real record hashes (ADR 0027, re-delivery).
                del self.engine.committed[bar["id"]]
                self.engine.decide(dict(bar, sequence=self.engine.next_sequence))
                log = read_engine_log(self.engine_log, verify_chain=True)
                self.assertEqual([i.payload["raw"]["close"] for i in log.inputs if i.id == bar["id"]],
                                 [first_close, 400.5])
                loop = self.started_behind(self.loop(), [bar], entry(bar))
                before = saved_evidence(loop.pending, loop.outbox)
                with self.removals_watched() as spies, self.assertRaisesRegex(OutboxInvalid, "multiple commits"):
                    loop.step()
                for spy in spies.values():
                    spy.assert_not_called()
                self.assertEqual(saved_evidence(loop.pending, loop.outbox), before)

    def test_a_crash_resume_with_streams_checks_a_settled_input_against_its_own_runs_log(self):
        # The server's configuration: the resumed run keeps the first run's
        # stream folder under a new log name (ADR 0027), so its queued batch
        # is its own, never dropped as an earlier run's
        # (docs/manual/market-data.md, "When a warm-up repeats a settled input").
        from test_delivery import FRIDAY, RUN, commit, session_envelopes
        bar = session_envelopes([FRIDAY])[0]
        for held in (False, True):
            with self.subTest(held=held):
                self.setUp()
                root = Path(self.dir.name)
                streams = root / "streams"
                (streams / RUN).mkdir(parents=True)
                # History beyond the configuration, so the resume is matched
                # to the first run's folder by its identity.
                commit(self.engine, "earlier:test.input")
                if held:
                    self.engine.decide(dict(bar, sequence=self.engine.next_sequence))
                engine = LoggedEngine.resumed(self.engine_log, str(root / "run-c.log"))
                self.engine = engine
                self.settle_as_resolve_does(bar, run="prior-0")
                self.queue_stream_batch([bar])
                loop = self.loop(engine=engine, engine_log=str(engine.path), streams=str(streams))
                loop.start()
                self.assertEqual(loop.delivery.run, RUN)
                if not held:
                    self.assert_settled_batch_kept(loop, bar["id"], "settled data absent from run log")
                    self.assertEqual(loop.delivery._tracking["struck"], 0)
                    continue
                with self.removals_watched() as spies, self.assertLogs("ibkr", "INFO") as logged:
                    loop.step()
                spies["strike"].assert_called_once_with(loop.outbox, bar["id"])
                spies["_settled"].assert_called_once_with(loop, bar["id"], answered=False)
                self.assertTrue(any("inputs=1 answered=0 struck=1" in line and "outcome=delivered" in line
                                    for line in logged.output), logged.output)
                # Outbox.strike writes through strike_all: that one call, no batch strike.
                spies["strike_all"].assert_called_once_with(loop.outbox, [bar["id"]])
                spies["dropped"].assert_not_called()
                spies["exchange"].assert_not_called()
                self.assertEqual(loop.outbox.load(), [])
                self.assertEqual(engine.received, [])

    def assert_batch_refused_across_restart(self, batch, reason, *, reconciliation_due=False, dropped=False, **queue):
        from test_delivery import RUN
        streams = Path(self.dir.name) / "streams"
        (streams / RUN).mkdir(parents=True)
        for attempt in range(2):
            with contextlib.closing(self.loop(streams=str(streams))) as loop:
                if attempt == 0:
                    loop.start()
                    self.queue_stream_batch(batch, **queue)
                    if dropped:
                        self.assertTrue(loop.delivery.record.drop_queued("earlier"))
                    before = saved_evidence(loop.pending, loop.outbox, loop.delivery)
                with self.removals_watched() as spies, self.assertRaises(OutboxInvalid) as caught:
                    if attempt:
                        loop.start()
                    loop._reconciliation_due = reconciliation_due
                    with mock.patch.object(loop, "_send_reconciliation", return_value=False):
                        loop.step()
                for spy in spies.values():
                    spy.assert_not_called()
                self.assertIn(reason, str(caught.exception))
                self.assertTrue(str(caught.exception).endswith(
                    outbox_guard._do_not_edit(loop.pending, loop.outbox, loop.delivery)))
                self.assertEqual(saved_evidence(loop.pending, loop.outbox, loop.delivery), before)
                self.assertEqual(self.engine.received, [])

    def test_mixed_run_tags_with_a_settled_stream_input_refuse_in_either_order(self):
        from test_delivery import FRIDAY, RUN, session_envelopes
        bar, close = session_envelopes([FRIDAY], run="earlier")
        close = dict(close, correlation_id=RUN)
        for batch in ([bar, close], [close, bar]):
            for settled in ([bar], [close], [bar, close]):
                with self.subTest(first=batch[0]["id"], settled=[e["id"] for e in settled]):
                    self.setUp()
                    for i, envelope in enumerate(settled):
                        self.settle_as_resolve_does(envelope, run=f"prior-{i}")
                    self.assert_batch_refused_across_restart(batch, "mixed run tags", recorded_run="earlier")

    def test_a_partly_staged_earlier_batch_stops_before_the_drop_on_a_bad_settled_copy(self):
        from test_delivery import FRIDAY, session_envelopes
        bar, close = session_envelopes([FRIDAY], run="earlier")
        self.settle_as_resolve_does(bar)
        self.settle_as_resolve_does(close, run="run-1")
        tail = session_envelopes([FRIDAY + timedelta(days=1)], run="earlier")
        self.assert_batch_refused_across_restart([bar, dict(close, payload_hash="0" * 64)],
                                                 "fails its payload hash", staged_tail=tail)

    def test_a_queuing_earlier_batch_with_a_settled_input_stops_before_delivery_or_drain(self):
        from test_delivery import FRIDAY, session_envelopes
        batch = session_envelopes([FRIDAY], run="earlier")
        for due in (False, True):
            with self.subTest(reconciliation_due=due):
                self.setUp()
                self.settle_as_resolve_does(batch[0])
                self.assert_batch_refused_across_restart(batch, "settled data in earlier batch",
                                                         queuing=True, reconciliation_due=due)

    def test_an_unsafe_sibling_id_cannot_bypass_a_settlement_and_be_dropped(self):
        from test_delivery import FRIDAY, session_envelopes
        bar, close = session_envelopes([FRIDAY], run="earlier")
        self.settle_as_resolve_does(dict(close, id="close-\ufffd"))
        self.assert_batch_refused_across_restart([bar, dict(close, id="close-\ud800")], "not valid UTF-8 text")

    def test_a_wrong_run_tag_cannot_drop_a_queued_batch_holding_a_settled_input(self):
        from test_delivery import FRIDAY, RUN, session_envelopes
        bar, close = session_envelopes([FRIDAY])
        self.settle_as_resolve_does(close)
        batch = [dict(e, correlation_id="earlier") for e in (bar, close)]
        self.assert_batch_refused_across_restart(batch, "settled data in earlier batch", recorded_run=RUN)

    def test_a_listed_copy_cannot_be_struck_ahead_of_a_settled_input_in_an_earlier_batch(self):
        from test_delivery import FRIDAY, session_envelopes
        from test_drain_payload_identity import entry
        bar, close = session_envelopes([FRIDAY], run="earlier")
        self.settle_as_resolve_does(close, listed=[entry(bar)])
        self.assert_batch_refused_across_restart([bar, close], "settled data in earlier batch")

    def test_a_fresh_run_refuses_an_interrupted_drop_holding_a_settled_input(self):
        from test_delivery import FRIDAY, session_envelopes
        batch = session_envelopes([FRIDAY], run="earlier")
        self.settle_as_resolve_does(batch[0])
        self.assert_batch_refused_across_restart(batch, "settled data in earlier batch", dropped=True)

    def test_a_bad_second_settled_copy_keeps_the_whole_earlier_batch(self):
        from test_delivery import FRIDAY, session_envelopes
        from test_drain_payload_identity import entry
        bar, close = session_envelopes([FRIDAY], run="earlier")
        for listed in (None, bar, close):
            with self.subTest(listed=listed and listed["id"]):
                self.setUp()
                if listed is close:
                    self.settle_as_resolve_does(bar, listed=[entry(close)])
                    reason = "differs from .run-ended (listed)"
                else:
                    if listed is bar:
                        self.settle_as_resolve_does(close, listed=[entry(bar)])
                    else:
                        self.settle_as_resolve_does(bar)
                        self.settle_as_resolve_does(close, run="run-1")
                    reason = "fails its payload hash"
                self.assert_batch_refused_across_restart([bar, dict(close, payload_hash="0" * 64)],
                                                         f"outbox {relay_module._shown_id(close['id'])} {reason}")

    def test_an_earlier_runs_batch_holding_a_settled_input_stops_whole_in_either_order(self):
        from test_delivery import FRIDAY, session_envelopes
        bar, close = session_envelopes([FRIDAY], run="earlier")
        for batch in ([bar, close], [close, bar]):
            with self.subTest(first=batch[0]["id"]):
                self.setUp()
                self.settle_as_resolve_does(bar)
                self.assert_batch_refused_across_restart(batch, "settled data in earlier batch")

    def test_a_resume_without_streams_keeps_a_batch_holding_a_settled_input_in_either_order(self):
        from test_delivery import FRIDAY, session_envelopes
        batch = session_envelopes([FRIDAY])
        for settled in batch:
            with self.subTest(settled=settled["id"]):
                self.setUp()
                self.settle_as_resolve_does(settled)
                self.queue_stream_batch(batch)
                resumed = Path(self.dir.name) / "resumed.log"
                resumed.write_bytes(Path(self.engine_log).read_bytes())
                self.engine = LoggedEngine(str(resumed))
                loop = self.loop(engine_log=str(resumed))
                before = saved_evidence(loop.pending, loop.outbox)
                with self.assertRaisesRegex(OutboxInvalid, "settled data in earlier batch"):
                    loop.start()
                self.assertEqual(saved_evidence(loop.pending, loop.outbox), before)

    def test_a_changed_copy_of_an_entry_a_settlement_lists_stops_the_adapter(self):
        # Compare the entire listed entry, including the fields replaced at
        # send time for a stream (docs/manual/redelivery.md, "What can go wrong").
        from test_delivery import FRIDAY, session_envelopes
        from test_outbox_guard import PAGE_REASON, snapshot
        base = self.unjudged_copy()
        changed = dict(base, payload=dict(base["payload"], amount=2))
        other = self.unjudged_copy("cost:other")
        envelope = session_envelopes([FRIDAY])[0]
        ordinary = dict(id=envelope["id"], event_type=envelope["type"], schema_version=envelope["schema_version"],
                        event_time=envelope["event_time"], payload=envelope["payload"])
        stream = dict(ordinary, envelope=envelope)
        variants = [
            ("excess", snapshot(excess=40), snapshot(excess=50)),
            ("added run", base, dict(base, run="run-1")),
            ("changed run", dict(base, run="run-1"), dict(base, run="run-2")),
            ("false and zero", base, dict(base, payload=dict(base["payload"], waived=0))),
            ("missing and null", base, dict(base, payload={"amount": 1, "waived": False})),
            ("stream against ordinary", ordinary, stream),
        ]
        for field, value in (("correlation_id", "another-run"), ("sequence", 2),
                             ("recorded_at", "2027-01-14T22:05:01Z")):
            variants.append((field, stream, dict(stream, envelope=dict(envelope, **{field: value}))))
        for name, listed, queued in variants:
            with self.subTest(variant=name):
                self.setUp()
                loop = self.started_behind(self.loop(), [], queued, listed=[listed])
                self.assert_kept_unsent(loop, queued["id"], listed=True)

        for position, lines, queued, exact in (
                ("later line", [[other], [base]], changed, False),
                ("later line", [[other], [base]], base, True),
                ("second in line", [[other, base]], changed, False),
                ("second in line", [[other, base]], base, True),
                ("stream", [[stream]], stream, True)):
            with self.subTest(position=position, exact=exact):
                self.setUp()
                loop = self.loop()
                for i, entries in enumerate(lines):
                    self.settle_as_resolve_does(self.envelope_of(loop, self.unjudged_copy(f"ahead:{i}")),
                                                entries, run=f"run-{i}")
                loop.outbox.append(queued)
                loop.start()
                if not exact:
                    self.assert_kept_unsent(loop, queued["id"], listed=True)
                    continue
                with self.removals_watched() as spies:
                    loop.step()
                spies["strike"].assert_called_once_with(loop.outbox, queued["id"])
                spies["_settled"].assert_called_once_with(loop, queued["id"], answered=False)
                spies["record_run"].assert_not_called()
                spies["exchange"].assert_not_called()
                self.assertEqual(loop.outbox.load(), [])
                self.assertEqual(self.engine.received, [])

        with self.subTest("an unrelated unsafe ID after an exact listed match"):
            self.setUp()
            loop = self.loop()
            self.settle_as_resolve_does(self.envelope_of(loop, other), [base])
            self.started_behind(loop, [], base, listed=[self.unjudged_copy("unsafe-\udfff")])
            self.assert_drain_stopped_for_invalid_id(loop, base)

        with self.subTest("an earlier strike in the same drain stands"):
            self.setUp()
            loop = self.started_behind(self.loop(), [], changed, ahead=[other], listed=[other, base])
            expected = saved_evidence(loop.pending, loop.outbox)
            expected[loop.outbox.path] = ("[" + loop.outbox.load_texts()[1][1] + "]").encode("utf-8")
            with self.removals_watched() as spies, self.assertRaises(OutboxInvalid) as caught:
                loop.step()
            self.assertIn('outbox "cost:1" differs from .run-ended (listed), kept unsent', str(caught.exception))
            spies["strike"].assert_called_once_with(loop.outbox, other["id"])
            spies["_settled"].assert_called_once_with(loop, other["id"], answered=False)
            spies["record_run"].assert_not_called()
            spies["exchange"].assert_not_called()
            self.assertEqual(loop.outbox.load(), [changed])
            self.assertEqual(saved_evidence(loop.pending, loop.outbox), expected)
            self.assertEqual(self.engine.received, [])

        with self.subTest("the complete pending warning fits the failed-unit page"):
            self.setUp()
            ident = "cost:" + ACCOUNT + "\n" + "x" * 80
            loop = self.started_behind(self.loop(), [], dict(changed, id=ident), listed=[dict(base, id=ident)])
            with mock.patch.object(loop_module, "_pending_there", return_value=True):
                message = self.assert_kept_unsent(loop, ident, listed=True)
            self.assertNotIn(ACCOUNT, message)
            self.assertEqual(len(relay_module._shown_id(ident)), 64)
            warning = outbox_guard._CHECK_PENDING
            self.assertEqual(message.index(warning), 119)
            line = "adapter stopped: OutboxInvalid: " + message
            self.assertEqual(line.index(warning) + len(warning), 297)
            self.assertIn(warning, line[:PAGE_REASON])
            self.assertEqual(line[:PAGE_REASON][296], ".")

    def test_a_changed_copy_under_a_settled_input_id_stops_the_adapter_and_is_neither_struck_nor_sent(self):
        # An ordinary or batch copy is struck unsent under a settled input's
        # ID only when it is that input as the adapter sent it; any other
        # content stops for a person, nothing written (ADR 0025 point 3; ADR
        # 0027, the restart model; docs/manual/redelivery.md, "What can go
        # wrong").
        base = self.unjudged_copy()
        changed = dict(base, payload={"amount": 2, "waived": False, "note": None})

        # Fixture A: a real settlement by resolve --run-ended, then a changed
        # session close under its ID that still passes the close rule.
        for name, copy in (("instrument", {"payload": {"period_end": SESSION_CLOSED, "instrument_ids": ["TLT"]}}),
                           ("type", {"event_type": self.UNJUDGED})):
            with self.subTest(fixture="A", variant=name):
                self.setUp()
                second = self.left_waiting_by_the_first_run("session:1", commits=True)
                self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                             str(second.path), "--reason", "a fresh run after a reboot"]), 0)
                Outbox(self.pending + OUTBOX_SUFFIX).append(dict(
                    {"id": "session:1", "event_type": "market.session.closed", "schema_version": 1,
                     "event_time": SESSION_CLOSED, "payload": {"period_end": SESSION_CLOSED,
                                                               "instrument_ids": ["SPY"]}}, **copy))
                loop = self.loop(engine=second, engine_log=second.path)
                self.fake.on_place = self.fake.accept
                loop.start()
                self.assertEqual(PendingInput(self.pending).run_ended()[0]["input"]["id"], "session:1")
                self.assert_kept_unsent(loop, "session:1", engine=second)
                self.assertEqual([e["type"] for e in second.received], ["operator.run.approved"])

        # Fixture B: a line as resolve writes one, its input built by the
        # loop's own _envelope, then mutated. Each is (name, the copy the
        # input is built from, fields dropped, fields stated, the queued copy).
        def payload(**fields):
            return dict(base["payload"], **fields)
        no_note = {k: v for k, v in base["payload"].items() if k != "note"}
        variants = [
            ("payload value", base, (), {}, changed),
            ("false is not 0", base, (), {}, dict(base, payload=payload(waived=0))),
            ("1 is not 1.0", base, (), {}, dict(base, payload=payload(amount=1.0))),
            ("a missing key is not null", dict(base, payload=no_note), (), {}, base),
            ("event_time", base, (), {}, dict(base, event_time="2026-10-16T20:00:01Z")),
            ("schema_version", base, (), {}, dict(base, schema_version=2)),
            ("type", base, (), {"type": "account.cash-movement"}, base),
            ("source missing", base, ("source",), {}, base),
            ("source another program's", base, (), {"source": "marketdata"}, base),
            ("source null", base, (), {"source": None}, base),
            ("type missing", base, ("type",), {}, base),
            ("payload missing", dict(base, payload={}), ("payload",), {}, dict(base, payload={})),
            ("event_time null against absent", dict(base, event_time=None), ("event_time",), {},
             dict(base, event_time=None)),
            ("schema_version null against absent", dict(base, schema_version=None), ("schema_version",), {},
             dict(base, schema_version=None)),
        ]
        for name, built_from, dropped, stated, queued in variants:
            with self.subTest(fixture="B", variant=name):
                self.setUp()
                loop = self.loop()
                self.started_behind(loop, [self.envelope_of(loop, built_from, *dropped, **stated)], queued)
                self.assert_kept_unsent(loop, queued["id"])
                self.assertEqual(self.engine.received, [])
        for name, settled in (("bare ID", {"id": base["id"]}),
                              ("ID and type", {"id": base["id"], "type": self.UNJUDGED})):
            with self.subTest(fixture="B", variant=name):
                self.setUp()
                loop = self.started_behind(self.loop(), [settled], base)
                self.assert_kept_unsent(loop, base["id"])

        with self.subTest("the ID is masked, escaped and cut, and the summary is short"):
            self.setUp()
            ident = "cost:" + ACCOUNT + "\nsecond line " + "x" * 80
            loop = self.loop()
            queued = dict(changed, id=ident)
            self.started_behind(loop, [self.envelope_of(loop, dict(base, id=ident))], queued)
            message = self.assert_kept_unsent(loop, ident)
            self.assertNotIn(ACCOUNT, message)

        with self.subTest("a pending file there adds the check-IBKR line first"):
            self.setUp()
            loop = self.loop()
            self.started_behind(loop, [self.envelope_of(loop, base)], changed)
            # Only the drain's own lookup is told a pending file is there.
            with mock.patch.object(loop_module, "_pending_there", return_value=True, create=True):
                message = self.assert_kept_unsent(loop, base["id"])
            self.assertIn(" differs from .run-ended, kept unsent: " + outbox_guard._CHECK_PENDING + " ", message)

        with self.subTest("the selected entry is judged: a stream entry goes first, the changed copy second"):
            self.setUp()
            from test_delivery import FRIDAY, session_envelopes
            stale = session_envelopes([FRIDAY], run="run-earlier")[0]
            stream = {"id": stale["id"], "event_type": stale["type"], "schema_version": stale["schema_version"],
                      "event_time": stale["event_time"], "payload": stale["payload"], "envelope": stale}
            loop = self.loop()
            self.started_behind(loop, [self.envelope_of(loop, base)], changed, ahead=[stream])
            self.assertEqual([e["id"] for e in loop.outbox.load()], [stream["id"], base["id"]])
            self.assert_kept_unsent(loop, base["id"])

        with self.subTest("a settled input outranks an equal commit in the running log"):
            self.setUp()
            from test_delivery import commit
            commit(self.engine, base["id"], kind=self.UNJUDGED, payload=changed["payload"])
            loop = self.loop()
            self.started_behind(loop, [self.envelope_of(loop, base)], changed)
            self.assert_kept_unsent(loop, base["id"])

        # A batch copy (its run's adapter entry), struck singly today ahead of
        # the earlier-run batch drop: refused ahead of it, its run not compared.
        for batch in ("running", "earlier"):
            with self.subTest(batch=batch):
                self.setUp()
                loop = self.loop()
                run = run_name(self.engine_log) if batch == "running" else "run-earlier"
                self.started_behind(loop, [self.envelope_of(loop, base)], dict(changed, run=run))
                self.assert_kept_unsent(loop, base["id"])
        with self.subTest(batch="tracked by the delivery"):
            self.setUp()
            from delivery import DeliveryRecord
            record = DeliveryRecord(self.pending + DELIVERED_SUFFIX)
            record.begin({"run": run_name(self.engine_log), "snapshot": "cost:snapshot",
                          "files": [{"name": "boost-2026-10-16.jsonl", "sha256": "0" * 64, "lines": 1}]})
            record.mark_queued()
            streams = Path(self.dir.name) / "streams"
            (streams / run_name(self.engine_log)).mkdir(parents=True)
            loop = self.loop(streams=str(streams))
            self.started_behind(loop, [self.envelope_of(loop, base)], dict(changed, run=run_name(self.engine_log)))
            tracking = dict(loop.delivery._tracking, ids=set(loop.delivery._tracking["ids"]))
            self.assertIn(base["id"], tracking["ids"])
            self.assert_kept_unsent(loop, base["id"], watched=[record.path])
            self.assertEqual(loop.delivery._tracking, tracking)

        # Lines that settle the ID as different inputs, or list it behind
        # another input as well, stop the start before any drain: the reader
        # refuses the file (docs/manual/redelivery.md, "Who runs the commands").
        for name, lines, listed in (("differing first", [base, changed], ()), ("differing last", [changed, base], ()),
                                    ("also listed, the listed copy the same", [base], [changed]),
                                    ("also listed, the input line the same", [changed], [base])):
            with self.subTest(refused_when_read=name):
                self.setUp()
                loop = self.loop()
                with self.removals_watched() as spies, self.assertRaises(HandoverRecordInvalid) as caught:
                    self.started_behind(loop, [self.envelope_of(loop, e) for e in lines], changed, listed=listed)
                self.assertIn(".run-ended line", str(caught.exception))
                self.assertIn(relay_module._shown_id(base["id"]), str(caught.exception))
                self.assertEqual([s for s in spies.values() if s.call_args_list], [])
                self.assertEqual(loop.outbox.load(), [changed])
                self.assertEqual(self.engine.received, [])
                self.assertEqual(self.fake.placed, [])

        # A restart keeps it: the next selection of the unchanged copy is
        # refused again, nothing struck between.
        with self.subTest("restart"):
            self.setUp()
            loop = self.loop()
            self.started_behind(loop, [self.envelope_of(loop, base)], changed)
            self.assert_kept_unsent(loop, base["id"])
            kept = Path(self.pending + OUTBOX_SUFFIX).read_bytes()
            loop.close()
            again = self.loop()
            again.start()
            self.assert_kept_unsent(again, base["id"])
            self.assertEqual(Path(self.pending + OUTBOX_SUFFIX).read_bytes(), kept)

        with self.subTest("a close copy at another version queued while running, refused by the close rule at restart"):
            self.setUp()
            second = self.left_waiting_by_the_first_run("session:1", commits=True)
            self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                         str(second.path), "--reason", "a fresh run after a reboot"]), 0)
            loop = self.loop(engine=second, engine_log=second.path)
            loop.start()
            Outbox(self.pending + OUTBOX_SUFFIX).append({
                "id": "session:1", "event_type": "market.session.closed", "schema_version": 2,
                "event_time": SESSION_CLOSED, "payload": {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]}})
            self.assert_kept_unsent(loop, "session:1", engine=second)
            loop.close()
            again = self.loop(engine=second, engine_log=second.path)
            with self.assertRaises(OutboxInvalid) as caught:
                again.start()
            self.assertIn("Saved inputs refused at start", str(caught.exception))
            self.assertNotIn("differs from .run-ended", str(caught.exception))

    def test_an_exact_copy_under_a_settled_input_id_is_struck_unsent(self):
        # The copy the settled input was built from, an exact repeat, is
        # struck unsent as before: settled as an earlier run's, never sent to
        # this one (ADR 0027, the restart model; docs/manual/redelivery.md).
        for batch in (False, True):
            with self.subTest(fixture="A", batch=batch):
                self.setUp()
                second = self.left_waiting_by_the_first_run("session:1", commits=True)
                self.assertEqual(relay_main(["resolve", "--run-ended", self.pending, "session:1", "--journal",
                                             str(second.path), "--reason", "a fresh run after a reboot"]), 0)
                self.assertIsNone(PendingInput(self.pending).load())
                settled = PendingInput(self.pending).run_ended()[0]["input"]
                copy = {"id": settled["id"], "event_type": settled["type"], "schema_version": settled["schema_version"],
                        "event_time": settled["event_time"], "payload": settled["payload"]}
                if batch:
                    copy["run"] = run_name(str(second.path))
                Outbox(self.pending + OUTBOX_SUFFIX).append(copy)
                loop = self.loop(engine=second, engine_log=second.path)
                loop.start()
                with self.removals_watched() as spies:
                    self.settle(loop)
                self.assertIn(mock.call(loop, "session:1", answered=False), spies["_settled"].call_args_list)
                self.assertEqual(loop.outbox.load(), [])
                self.assertEqual([e["type"] for e in second.received], ["operator.run.approved"])
                self.assertEqual(self.fake.placed, [])
        base = self.unjudged_copy()
        # A matching input with a differing listed copy is refused when read,
        # as the changed-copy test's refused_when_read cases show.
        with self.subTest(fixture="B", case="two matching input lines"):
            self.setUp()
            loop = self.loop()
            self.started_behind(loop, [self.envelope_of(loop, base)] * 2, base)
            with self.removals_watched() as spies:
                loop.step()
            self.assertEqual([c.args[1:] for c in spies["strike"].call_args_list], [(base["id"],)])
            self.assertEqual(loop.outbox.load(), [])
            self.assertEqual(spies["exchange"].call_args_list, [])

    def test_a_zero_margin_reading_under_a_settled_input_id_is_refused_at_start_before_any_drain(self):
        # The start's margin rules come first (docs/manual/ibkr-adapter.md,
        # "The margin ratio"): the drain never sees a reading they refuse,
        # settled or not.
        from test_outbox_guard import snapshot
        reading = {k: v for k, v in snapshot(ident="settled:m1", excess=0).items() if k != "run"}
        loop = self.loop()
        self.settle_as_resolve_does(self.envelope_of(loop, dict(reading, payload=dict(reading["payload"],
                                                                                         excess_liquidity=40))))
        loop.outbox.append(reading)
        with self.removals_watched() as spies, self.assertRaises(OutboxInvalid) as caught:
            loop.start()
        message = str(caught.exception)
        self.assertIn("Saved margin readings refused at start:", message)
        self.assertIn('"settled:m1": zero rule: excess_liquidity (excess_liquidity=0.0', message)
        self.assertNotIn("differs from .run-ended", message)
        self.assertEqual([s for s in spies.values() if s.call_args_list], [])
        self.assertEqual(loop.outbox.load(), [reading])

    def test_the_outbox_is_changed_only_under_its_exclusive_lock(self):
        # A producer in another process takes the same lock (Outbox.append).
        outbox = Outbox(self.pending + OUTBOX_SUFFIX)
        entry = {"id": "session:9", "event_type": "market.session.closed", "schema_version": 1,
                 "event_time": SESSION_CLOSED, "payload": {}}
        lock_path = self.pending + OUTBOX_SUFFIX + ".lock"
        fd = os.open(lock_path, os.O_RDWR | os.O_CREAT, 0o600)
        fcntl.flock(fd, fcntl.LOCK_EX)
        lock_inode = os.fstat(fd).st_ino
        real_flock = fcntl.flock
        attempting = threading.Event()

        def flock(target, operation):
            # Signals just before the writer blocks on the outbox lock file.
            if (threading.current_thread() is writer and operation == fcntl.LOCK_EX
                    and os.fstat(target).st_ino == lock_inode):
                attempting.set()
            return real_flock(target, operation)

        writer = threading.Thread(target=outbox.append, args=(entry,), daemon=True)
        probe = None
        try:
            with mock.patch.object(relay_module.fcntl, "flock", side_effect=flock):
                writer.start()
                self.assertTrue(attempting.wait(5), "append attempted the lock")
                # The lock is held and contended, not merely slow to be asked for.
                probe = os.open(lock_path, os.O_RDWR)
                with self.assertRaises(BlockingIOError):
                    real_flock(probe, fcntl.LOCK_EX | fcntl.LOCK_NB)
                self.assertTrue(writer.is_alive(), "append waits for the lock")
                self.assertEqual(outbox.load(), [])
        finally:
            if probe is not None:
                os.close(probe)
            real_flock(fd, fcntl.LOCK_UN)
            os.close(fd)
        writer.join(5)
        self.assertFalse(writer.is_alive())
        self.assertEqual(outbox.load(), [entry])

    def test_a_slow_engine_reply_does_not_drop_a_healthy_link(self):
        # A 15 s reply with a 10 s heartbeat timeout: IBKR's answer to the
        # probe arrives during the wait and is read then, not left unread.
        self.engine = LoggedEngine(self.engine_log, {"session:1": []})

        def slow():
            self.fake.callbacks.current_time(self.fake.server_time)
            self.clock.now += 15.0
        loop = self.loop(engine=Interposed(self.engine, slow), heartbeat_interval=30.0, heartbeat_timeout=10.0)
        loop.start()
        self.fake.answer_current_time = False
        loop.step()
        self.session_closed(loop)
        loop.step()
        loop.step()
        self.assertEqual(self.fake.called("disconnect"), [])
        self.assertTrue(loop.conn.connected)
        self.assertEqual([e["id"] for e in self.engine.inputs()], ["session:1"])

    def test_the_send_loop_parses_only_the_log_lines_appended_since_its_last_input(self):
        # A long batch (an IRA warm-up is ~14,000 inputs) grows the engine's
        # log by one input per send; reading it whole for each one is
        # quadratic. Counted in lines parsed, never in wall-clock time.
        batch = 300
        self.engine = LoggedEngine(self.engine_log, {})
        loop = self.loop()
        loop.start()
        for n in range(batch):
            loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "n": n}, SESSION_CLOSED,
                        input_id="session:{}".format(n))
        parse = relay_module.engine_log._json
        parsed = []

        def counted(path, n, raw):
            parsed.append(n)
            return parse(path, n, raw)
        record_run = loop.pending.record_run
        runs = []

        def recorded(input_id, run, log):
            runs.append(run)
            return record_run(input_id, run, log)
        with mock.patch.object(relay_module.engine_log, "_json", counted), \
                mock.patch.object(loop.pending, "record_run", recorded):
            loop.step()
        self.assertEqual([e["id"] for e in self.engine.inputs()], ["session:{}".format(n) for n in range(batch)])
        self.assertEqual(loop.outbox.load(), [])
        # Each input appends one record and its commit; one whole read at the
        # start of the drain, then a handful of lines per input.
        self.assertLess(len(parsed), 4 * batch + 50, "lines parsed for {} inputs".format(batch))
        self.assertEqual(runs, [run_identity(self.engine_log)] * batch, "each input recorded as sent to this run")

    def test_a_log_replaced_between_two_inputs_is_read_whole_again_and_the_journal_says_so(self):
        self.engine = LoggedEngine(self.engine_log, {})
        loop = self.loop()
        loop.start()
        loop.submit("market.session.closed", 1, {"n": 1}, SESSION_CLOSED, input_id="session:1")
        loop.step()
        copy = self.engine_log + ".copy"
        Path(copy).write_bytes(Path(self.engine_log).read_bytes())
        os.replace(copy, self.engine_log)
        loop.submit("market.session.closed", 1, {"n": 2}, SESSION_CLOSED, input_id="session:2")
        with self.assertLogs("ibkr", "INFO") as logged:
            loop.step()
        self.assertTrue(any("read whole again: it is another file" in line for line in logged.output), logged.output)
        self.assertEqual([e["id"] for e in self.engine.inputs()], ["session:1", "session:2"])

    def test_an_input_the_followed_reading_holds_but_the_whole_read_does_not_is_read_again_before_it_is_sent(self):
        # The log changed between the two reads: neither is taken alone, the
        # loop reads again and sends only on a reading of the log as it is.
        self.engine = LoggedEngine(self.engine_log, {})
        loop = self.loop()
        loop.start()
        loop.submit("market.session.closed", 1, {"n": 1}, SESSION_CLOSED, input_id="session:1")
        followed = loop._followed_log
        held = iter([True])
        holds = followed.holds
        reads = []
        read = followed.read

        def counted():
            reads.append(1)
            return read()
        with mock.patch.object(followed, "holds", lambda input_id: next(held, None) or holds(input_id)), \
                mock.patch.object(followed, "read", counted):
            loop.step()
        self.assertEqual(len(reads), 2, "read again after the whole read did not hold it")
        self.assertEqual([e["id"] for e in self.engine.inputs()], ["session:1"])
        self.assertEqual(loop.outbox.load(), [])

    def test_a_dry_run_sends_nothing(self):
        self.engine = LoggedEngine(self.engine_log, {"session:1": []})
        loop = self.loop(mode="dry-run", paper_sending_enabled=False)
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.assertEqual(self.fake.placed, [])
        self.assertEqual([e["id"] for e in self.engine.inputs()], ["session:1"])


if __name__ == "__main__":
    unittest.main()
