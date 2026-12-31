"""The one extra full broker snapshot for an urgent margin-alarm sale the engine withheld as stale.

ADR 0019, amended 2026-12-15: that sale is released only from a full broker
snapshot read at or after the alarm's reading. The adapter takes one, once an
alarm, and never because of it stops, repeats itself or hides another stop.
Synthetic figures only; nothing here reaches IBKR.
"""
import json
import sys
import tempfile
import threading
import unittest
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

import connection
import loop as loop_module
import outbox_guard
import test_delivery
import test_loop as loop_fixtures
import test_margin_reading as margin
import urgent_snapshot
from connection import StopRequested
from engine_client import EngineRejected
from engine_double import LoggedEngine
from fake_tws import ACCOUNT, FakeTWS, contract, execution, order
from incomplete_read import EPISODE_SUFFIX
from loop import AdapterLoop
from margin_reading import MARGIN_READING_TYPE
from relay import OUTBOX_SUFFIX, EngineUnavailable, Outbox, OutboxInvalid, PendingInput, retire_order
from account import EXCESS_LIQUIDITY, NET_LIQUIDATION, TOTAL_CASH, Money
from snapshot import (ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE, RECONCILIATION_TYPE, AccountReading,
                      broker_snapshot_record, reconciliation_record)
from delivery import nyse_calendar
from orders import AccountNotNamed
from test_delivery import RUN, SPY_CON_ID
from test_loop import SUMMARY, Ids
from scenario_harness import close_id
from urgent_snapshot import CLAIM_SUFFIX, PLANNED, episode

ny, WEDNESDAY = margin.ny, margin.WEDNESDAY
ALARM, WITHHELD = "risk.margin.alarm", "risk.sale.withheld"
URGENT, HEALTHY = "10000.00", "100000.00"
SALE = "tw-synthetic-sale"


def summary(excess):
    return [row if row[1] != "ExcessLiquidity" else row[:2] + (excess,) + row[3:] for row in SUMMARY]


def instant(text):
    return datetime.fromisoformat(text.replace("Z", "+00:00"))


class AlarmEngine(LoggedEngine):
    """The engine double with the alarm's rules in small: an urgent level fires one sale, withheld from a snapshot
    over 30 minutes old and planned from the next full one read at or after the alarm's reading."""

    level, alarm_at, waits, latest = "clear", None, False, None

    def decide(self, envelope):
        kind, p = envelope["type"], envelope["payload"]
        if kind in (MARGIN_READING_TYPE, BROKER_SNAPSHOT_TYPE) and envelope["id"] not in self.committed:
            at = instant(p.get("read_at") or p["as_of"])
            if kind == BROKER_SNAPSHOT_TYPE:
                self.latest = at
            level = "urgent" if p["excess_liquidity"] < 0.2 * p["net_liquidation"] else "clear"
            out, turned = [], level != self.level
            if turned:
                self.level, self.alarm_at = level, at
                out.append({"type": ALARM, "payload": {"snapshot_id": envelope["id"], "level": level}})
            sale = {"client_order_id": SALE, "instrument_id": "SPY", "trigger": "margin-urgent"}
            if turned and level == "urgent" and at - self.latest > timedelta(minutes=30):
                self.waits = True
                out.append({"type": WITHHELD, "payload": dict(sale, reason="stale-broker-snapshot")})
            elif self.waits and level != "urgent":
                self.waits = False
                out.append({"type": WITHHELD, "payload": dict(sale, reason="lapsed")})
            elif self.waits and kind == BROKER_SNAPSHOT_TYPE and at >= self.alarm_at:
                self.waits = False
                out.append({"type": PLANNED, "payload": {"client_order_id": SALE, "sale": {"trigger": "margin-urgent"}}})
            self.decisions[envelope["id"]] = out
        return super().decide(envelope)


class ExtraSnapshotTests(unittest.TestCase):
    loop, snapshot, started = (getattr(margin.ReadingTests, n) for n in ("loop", "snapshot", "started"))
    at, move = margin.ReadingTests.at, margin.ReadingTests.move

    def setUp(self):
        held = tempfile.TemporaryDirectory()
        self.addCleanup(held.cleanup)
        root = Path(held.name)
        self.pending, self.engine_log = str(root / "pending.json"), str(root / (RUN + ".log"))
        self.streams = root / "streams"
        (self.streams / RUN).mkdir(parents=True)
        self.claim = Path(self.pending + CLAIM_SUFFIX)
        self.wall, self.new_id = ny(WEDNESDAY, 9, 31, 30), Ids()
        self.engine = AlarmEngine(self.engine_log, strategy_version="boost/1.40.0+test",
                                  configuration=margin.CONFIGURATION)
        self.fake = FakeTWS()
        self.fake.summary = summary(HEALTHY)
        self.fake.positions = [(ACCOUNT, contract(), Decimal(147), 312.5)]
        self.fake.marks = {SPY_CON_ID: 401.17}

    def full(self):
        """The full broker snapshots the engine holds after the one started() gave it."""
        return self.engine.inputs(BROKER_SNAPSHOT_TYPE)[1:]

    def planned(self):
        return [d for i in self.full() for d, _ in self.engine.decisions_for(i["id"]) if d == PLANNED]

    def reads(self):
        return len(self.fake.called("req_positions"))

    def urgent(self, loop, hour=10, minute=0, steps=1):
        self.fake.summary = summary(URGENT)
        self.at(loop, hour, minute, steps=steps)

    def restarted(self, loop):
        loop.close()
        again = self.loop()
        again.start()
        return again

    def scheduled(self, loop):
        """Record the next scheduled full snapshot, still urgent, as a delivery does."""
        reading = AccountReading(
            account_id=ACCOUNT, positions={"SPY": 147}, open_orders=[], unread=frozenset(), as_of=self.wall,
            balances={NET_LIQUIDATION: Money(Decimal(1000), "USD"), EXCESS_LIQUIDITY: Money(Decimal(100), "USD")})
        record = broker_snapshot_record(reading, False, marks={"SPY": 401.17}, why="synthetic")
        loop.submit(record.event_type, record.schema_version, record.payload, record.payload["as_of"])

    def withheld_only(self, loop, hour=10, minute=0):
        """The urgent reading is committed and its sale withheld; the adapter has not yet looked at that."""
        with mock.patch.object(loop.urgent, "step"):
            self.urgent(loop, hour, minute)
        self.assertEqual(len(self.engine.inputs(MARGIN_READING_TYPE)), 1)

    # -- the snapshot and the sale ------------------------------------------
    def test_a_stale_withhold_takes_one_full_snapshot_at_once_and_the_sale_is_planned(self):
        loop = self.started()
        self.urgent(loop)
        snap, = self.full()
        p = snap["payload"]
        alarm, = self.engine.inputs(MARGIN_READING_TYPE)
        self.assertGreaterEqual(p["read_at"], alarm["payload"]["as_of"])
        self.assertEqual((p["as_of"], p["as_of_close"], p["market_open"], p["unreadable"]), (p["read_at"], False, True, []))
        self.assertTrue(p["not_as_of_close"])
        self.assertEqual([(h["instrument_id"], h["quantity"], h["mark"]) for h in p["positions"]], [("SPY", 147, 401.17)])
        order = [e["type"] for e in self.engine.inputs()][-3:]
        self.assertEqual(order, [MARGIN_READING_TYPE, RECONCILIATION_TYPE, BROKER_SNAPSHOT_TYPE])
        self.assertEqual(self.engine.inputs(RECONCILIATION_TYPE)[-1]["payload"]["as_of"], p["read_at"])
        self.assertEqual(self.engine.inputs(ACCOUNT_SNAPSHOT_TYPE), [], "the close's basis is never moved by it")
        self.assertEqual(len(self.planned()), 1)
        reads = self.reads()
        for minute in (5, 10, 40):
            self.at(loop, 10, minute, steps=3)
        self.assertEqual((len(self.full()), self.reads()), (1, reads), "one an alarm")

    def test_the_read_begins_only_after_the_engine_committed_the_alarm(self):
        loop, seen = self.started(), []
        read = loop._session_reading

        def spied(*args):
            seen.append((len(self.engine.inputs(MARGIN_READING_TYPE)), loop.outbox.load(), loop.pending.load()))
            return read(*args)
        with mock.patch.object(loop, "_session_reading", spied):
            self.urgent(loop)
        self.assertEqual(seen, [(1, [], None)])

    def test_no_urgent_withhold_takes_no_snapshot(self):
        loop = self.started()
        reads = self.reads()
        self.at(loop, 10, 0, steps=3)
        self.assertEqual((self.full(), self.reads(), self.claim.exists()), ([], reads, False))

    def test_a_second_episode_gets_its_own_snapshot(self):
        for fails in (False, True):
            with self.subTest(first_fails=fails):
                self.setUp()
                loop = self.started()
                self.fake.marks = {} if fails else {SPY_CON_ID: 401.17}
                self.urgent(loop)
                self.assertEqual(len(self.full()), 0 if fails else 1)
                self.fake.marks = {SPY_CON_ID: 401.17}
                self.fake.summary = summary(HEALTHY)
                self.at(loop, 11, 0)
                self.urgent(loop, 12, 0)
                self.assertEqual(len(self.full()), 1 if fails else 2)
                self.assertEqual(len(self.planned()), 1 if fails else 2)

    def test_a_read_overtaken_by_a_report_or_an_account_change_is_read_again(self):
        loop = self.started()
        self.withheld_only(loop)
        real, before = loop._activity, self.reads()
        marks = iter([0, 1])
        with mock.patch.object(loop, "_activity", lambda: (real(), next(marks, 1))):
            loop.step()
        self.assertEqual((len(self.full()), self.reads() - before), (1, 4), "two reads each of two")
        self.setUp()
        loop = self.started()
        self.withheld_only(loop)
        ask = self.fake.req_mkt_data

        def sold_elsewhere(*args):
            self.fake.positions = [(ACCOUNT, contract(), Decimal(100), 312.5)]
            return ask(*args)
        with mock.patch.object(self.fake, "req_mkt_data", sold_elsewhere):
            loop.step()
        snap, = self.full()
        self.assertEqual(snap["payload"]["positions"][0]["quantity"], 100)

    def test_a_conflicting_last_list_is_read_again_within_the_waits(self):
        # ADR 0019: even after two agreeing account reads, the last list is inside the cutoff; a list caught
        # mid-change is read again like an activity change, never published.
        sell = order(client_id=12, action="SELL", order_ref="")
        rows = [(7, contract(), sell, SimpleNamespace(status=s)) for s in ("Submitted", "Cancelled")]
        for ended in (False, True):
            with self.subTest(executions_ended=ended):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                self.fake.open_order_answers = [[], [], rows]
                self.fake.end_executions = ended
                before = self.reads()
                with self.assertLogs("ibkr", "WARNING") as logged:
                    loop.step()
                self.assertEqual(self.fake.open_order_answers, [])
                self.assertIn("order:12:7", "\n".join(logged.output))
                if ended:
                    self.assertEqual(len(self.full()), 1)
                    self.assertEqual(self.reads() - before, 4, "the conflicting attempt and one more")
                else:
                    self.assertEqual((self.full(), self.planned()), ([], []))
                self.assertTrue(loop.ready())

    def test_a_conflict_on_every_attempt_withholds_the_urgent_snapshot(self):
        sell = order(client_id=12, action="SELL", order_ref="")
        rows = [(7, contract(), sell, SimpleNamespace(status=s)) for s in ("Submitted", "Cancelled")]
        loop = self.started()
        self.withheld_only(loop)
        self.fake.open_order_answers = [[], [], rows] * 4
        loop.step()
        self.assertEqual(self.fake.open_order_answers, [])
        self.assertEqual((self.full(), self.planned()), ([], []))
        self.assertEqual(loop.outbox.load(), [])
        self.assertTrue(loop.ready())

    def test_a_sell_only_in_the_last_list_is_never_omitted_from_an_urgent_snapshot(self):
        # ADR 0019: every working sell is accounted for; one the account reads did not show withholds the read.
        sell = (7, contract(), order(client_id=12, action="SELL", order_ref="", total_quantity=Decimal(100)),
                SimpleNamespace(status="Submitted"))
        loop = self.started()
        self.withheld_only(loop)
        self.fake.open_order_answers = [[], [], [sell]] * 4
        loop.step()
        self.assertEqual(self.fake.open_order_answers, [])
        self.assertEqual((self.full(), self.planned()), ([], []))
        self.assertTrue(loop.ready())

    def test_lists_ended_early_by_a_stray_end_never_omit_a_working_sell(self):
        # ADR 0019 (a list not read in full is unread): an end that is no list's own ends each list before its
        # rows, so every list of the attempt misses the sell alike; the stray count shows it, and nothing is sent.
        sell = (7, contract(), order(client_id=12, action="SELL", order_ref="", total_quantity=Decimal(100)),
                SimpleNamespace(status="Submitted"))
        loop = self.started()
        self.withheld_only(loop)
        self.fake.open_orders = [sell]
        ask = self.fake.req_all_open_orders

        def ended_early():
            self.fake.callbacks.open_order_end()
            ask()

        with mock.patch.object(self.fake, "req_all_open_orders", ended_early):
            loop.step()
        self.assertEqual((self.full(), self.planned()), ([], []))
        self.assertEqual(loop.outbox.load(), [])
        self.assertTrue(loop.ready())

    def test_lists_shifted_by_an_end_with_the_evidence_after_the_last_list_never_omit_a_working_sell(self):
        # ADR 0019 (a list not read in full is unread): one early end shifts every list of the attempt by one end,
        # so every list loses the sell; the rows and the last list's own end arrive only after the last list, so the
        # link is pumped quiet before the lists are judged, and a snapshot sent shows the sell.
        sell = (7, contract(), order(client_id=12, action="SELL", order_ref="", total_quantity=Decimal(100)),
                SimpleNamespace(status="Submitted"))
        loop = self.started()
        self.withheld_only(loop)
        self.fake.open_orders = [sell]
        self.fake.shift_by_one_end = True
        with self.assertLogs("ibkr", "WARNING") as logged:
            loop.step()
        self.assertFalse(self.fake.shift_by_one_end, "the attempt never read its last list")
        self.assertIn("with no list outstanding", "\n".join(logged.output))
        snap, = self.full()
        self.assertEqual([o["broker_order_id"] for o in snap["payload"]["open_orders"]], ["order:12:7"])
        self.assertTrue(loop.ready())

    def test_the_last_list_must_be_quiet_before_the_urgent_snapshot_is_sent(self):
        """An unrelated callback neither ends nor restarts the list's quiet wait (ADR 0019, one cutoff)."""
        loop = self.started()
        self.withheld_only(loop)
        conn = loop.conn
        resync, get = conn.resync_open_orders, conn.inbox.get
        quiet = min(connection.VOLUNTEER_QUIET, conn.config.request_timeout)

        def settle():
            deadline = self.clock() + quiet

            def wake(timeout):
                self.assertEqual(self.full(), [])
                self.assertLess(self.clock(), deadline)
                self.assertAlmostEqual(timeout, deadline - self.clock())
                self.clock.now = deadline - 0.001 if self.clock() < deadline - 0.001 else deadline + 0.001
                self.fake.callbacks.managed_accounts(ACCOUNT)
                return get(0)

            with mock.patch.object(conn.inbox, "get", wake):
                result = resync()
            self.assertGreater(self.clock(), deadline)
            return result

        with mock.patch.object(conn, "resync_open_orders", side_effect=settle) as settled:
            loop.step()
        settled.assert_called_once_with()
        self.assertEqual((len(self.full()), len(self.planned())), (1, 1))

    def test_a_link_lost_while_pumped_quiet_after_the_last_list_sends_no_urgent_snapshot(self):
        # ADR 0019 (one cutoff): the link going while the last list's late messages are awaited voids the reading.
        loop = self.started()
        self.withheld_only(loop)
        resync, dropped = loop.conn.resync_open_orders, []

        def lost_while_pumped():
            if not dropped:
                dropped.append(True)
                self.fake.drop()
            return resync()

        with mock.patch.object(loop.conn, "resync_open_orders", lost_while_pumped):
            loop.step()
        self.assertEqual(dropped, [True], "the snapshot never pumped the link quiet")
        self.assertEqual((self.full(), self.planned()), ([], []))
        self.assertEqual(loop.outbox.load(), [])

    def test_a_link_never_quiet_after_the_last_list_is_dropped_and_sends_no_urgent_snapshot(self):
        # ADR 0019 (a list not read in full is unread): the pump is bounded; a link never quiet is dropped.
        loop = self.started()
        self.withheld_only(loop)

        def tick():
            loop._monotonic.now += 1.5
        self.fake.never_quiet_after_executions = tick
        loop.step()
        self.assertIsNone(self.fake.never_quiet_after_executions, "the attempt never read its last list")
        self.assertEqual(loop.conn.last_drop_reason, "open-orders-never-quiet")
        self.assertEqual((self.full(), self.planned()), ([], []))
        self.assertEqual(loop.outbox.load(), [])

    def test_a_stray_end_during_the_first_read_alone_reads_again_within_the_waits(self):
        # ADR 0019 (a list not read in full is unread): the next ask pumps the link quiet, so the later lists are
        # clean and agree; only the stray count since the attempt's first read shows the first read was touched,
        # and the next attempt, untouched, is sent.
        sell = (7, contract(), order(client_id=12, action="SELL", order_ref="", total_quantity=Decimal(100)),
                SimpleNamespace(status="Submitted"))
        loop = self.started()
        self.withheld_only(loop)
        self.fake.open_orders = [sell]
        ask, asked = self.fake.req_all_open_orders, []

        def stray_once():
            ask()
            if not asked:
                asked.append(True)
                self.fake.callbacks.open_order_end()

        with mock.patch.object(self.fake, "req_all_open_orders", stray_once), \
                self.assertLogs("ibkr", "WARNING") as logged:
            loop.step()
        self.assertIn("with no list outstanding", "\n".join(logged.output))
        self.assertEqual(len(self.full()), 1)

    def test_a_row_naming_no_account_stops_the_adapter_and_sends_no_snapshot(self):
        # ADR 0025 point 5: unlike a read that fails, it is an order or trade nobody can place in an account.
        working = (7, contract(), order(account=""), SimpleNamespace(status="Submitted"))
        for kind, row in (("open_orders", working),
                          ("executions", (contract(), execution(exec_id="x.01", account="")))):
            with self.subTest(kind=kind):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                setattr(self.fake, kind, [row])
                with self.assertRaises(AccountNotNamed):
                    loop.step()
                self.assertEqual((self.full(), self.planned()), ([], []))

    # -- a read that fails ------------------------------------------------------
    def test_a_failed_read_sends_nothing_is_not_repeated_and_never_stops_the_adapter(self):
        def no_mark():
            self.fake.marks = {}

        def no_net():
            self.fake.summary = [r for r in summary(URGENT) if r[1] != "TotalCashValue"]

        def never_ends():
            self.fake.end_positions = False

        def names_no_account():
            self.fake.positions = held + [("", contract(con_id=8314, symbol="IEF"), Decimal("9"), 1.0)]
        for name, fail in (("no mark", no_mark), ("a balance unread", no_net), ("positions never end", never_ends),
                           ("a position naming no account", names_no_account)):
            with self.subTest(name):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                held = list(self.fake.positions)
                fail()
                before = self.reads()
                with self.assertLogs("ibkr", "WARNING") as said:
                    loop.step()
                line = next(o for o in said.output if "extra full snapshot" in o)
                self.assertIn("the next scheduled full snapshot decides the sale again", line)
                self.assertLessEqual(self.reads() - before, 8)
                self.assertGreater(self.reads(), before)
                self.assertFalse(Path(self.pending + ".incomplete-read").exists())
                self.fake.end_positions, self.fake.marks = True, {SPY_CON_ID: 401.17}
                self.fake.summary, self.fake.positions = summary(URGENT), held
                loop.step()
                loop.step()
                after = self.reads()
                for minute in (5, 10, 15):
                    self.at(loop, 10, minute, steps=3)
                self.assertTrue(loop.ready())
                self.assertEqual((self.full(), self.planned(), self.reads()), ([], [], after))
                # The next scheduled full snapshot decides the sale again.
                with mock.patch.object(loop.margin, "step", return_value=False):
                    self.scheduled(loop)
                    loop.step()
                self.assertEqual(len(self.planned()), 1)

    def test_a_read_stamped_at_or_after_the_close_is_never_sent(self):
        """Stamped after the close, the engine would refuse that close's own snapshot as not later than it."""
        loop = self.started()
        self.withheld_only(loop, 15, 55)
        self.move(ny(WEDNESDAY, 15, 59, 58))
        self.fake.server_clock = lambda: ny(WEDNESDAY, 16, 0, 1)
        with self.assertLogs("ibkr", "WARNING") as said:
            loop.step()
        self.assertEqual((self.full(), loop.outbox.load()), ([], []))
        self.assertIn("outside the session", "".join(said.output))

    def test_a_read_ibkr_stamps_in_a_later_session_is_never_sent(self):
        """It belongs to the alarm's own session: one IBKR stamps while the NYSE is open on a later New York date
        would be later than the alarm's close's own snapshot, which the engine would then refuse."""
        loop = self.started()
        self.withheld_only(loop)
        self.fake.server_clock = lambda: ny(WEDNESDAY + timedelta(days=1), 10, 0, 1)
        with self.assertLogs("ibkr", "WARNING") as said:
            loop.step()
        self.assertEqual((self.full(), loop.outbox.load()), ([], []))
        self.assertIn("IBKR dated it on a later New York date than the alarm's reading", "".join(said.output))

    def test_a_read_dated_before_the_alarms_reading_is_never_sent(self):
        loop = self.started()
        self.withheld_only(loop)
        self.fake.server_clock = lambda: ny(WEDNESDAY, 9, 59, 59)
        with self.assertLogs("ibkr", "WARNING") as said:
            loop.step()
        self.assertEqual(self.full(), [])
        self.assertIn("before the alarm's reading", "".join(said.output))

    def test_it_never_touches_the_incomplete_read_record(self):
        """ADR 0025's page and stop are judged by their own reads alone, whether this one succeeds or fails."""
        for fails in (False, True):
            with self.subTest(fails=fails):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                self.fake.marks = {} if fails else self.fake.marks
                before = self.reads()
                with mock.patch.object(loop, "_incomplete", wraps=loop._incomplete) as record:
                    with mock.patch.object(loop, "_drain"):
                        loop.step()
                self.assertEqual(self.reads() - before, 8 if fails else 2, "the extra read ran")
                self.assertEqual([e["event_type"] for e in loop.outbox.load()],
                                 [] if fails else [RECONCILIATION_TYPE, BROKER_SNAPSHOT_TYPE])
                self.assertEqual({c[0] for c in record.method_calls}, {"judge_clock"})

    def test_it_leaves_an_open_episode_as_it_was(self):
        """An episode a reading after the close began: its start, count, reason and page are that reading's."""
        for fails in (False, True):
            with self.subTest(fails=fails):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                loop._incomplete.cut_off("at a synthetic close was cut off")
                record = Path(self.pending + EPISODE_SUFFIX)
                held, before = record.read_bytes(), self.reads()
                self.fake.marks = {} if fails else self.fake.marks
                loop.step()
                self.assertEqual(self.reads() - before, 8 if fails else 2, "the extra read ran")
                self.assertEqual(len(self.full()), 0 if fails else 1)
                self.assertEqual(record.read_bytes(), held)
                self.assertTrue(loop._incomplete.judge_clock(), "the episode is still open")

    # -- not while held -----------------------------------------------------------
    def test_it_waits_while_held_says_why_once_and_is_then_taken(self):
        def owed(loop):
            loop._reconciliation_due = True
            return (mock.patch.object(loop, "_send_reconciliation", return_value=False),)
        holds = (
            ("a reconciliation", owed),
            ("commission", lambda loop: (mock.patch.object(loop.reports, "awaiting_commission", return_value=True),)),
            ("not up and reconciled", lambda loop: (mock.patch.object(loop, "ready", return_value=False),)),
            ("part sent", lambda loop: (mock.patch("loop.delivery_part_sent", return_value=True),
                                        mock.patch.object(loop.delivery, "deliver"))),
            ("awaits the engine's reply", lambda loop: (
                mock.patch.object(loop.pending, "load", return_value={"id": "synthetic", "type": "market.session.closed", "payload": {}}),
                mock.patch.object(loop, "_drain"))),
        )
        for why, hold in holds:
            with self.subTest(why):
                self.setUp()
                loop = self.started(streams=str(self.streams))
                self.withheld_only(loop)
                before, patches = self.reads(), hold(loop)
                with self.assertLogs("ibkr", "INFO") as said:
                    for p in patches:
                        p.start()
                    try:
                        self.at(loop, 10, 2, steps=4)
                    finally:
                        for p in patches:
                            p.stop()
                waits = [o for o in said.output if "extra full snapshot" in o and "waits" in o]
                self.assertEqual(len(waits), 1, said.output)
                self.assertIn(why, waits[0])
                self.assertEqual((self.full(), self.reads(), self.claim.exists()), ([], before, False))
                loop._reconciliation_due = False
                self.at(loop, 10, 3)
                self.assertEqual((len(self.full()), len(self.planned())), (1, 1))

    def test_held_to_the_close_it_is_not_taken_and_the_log_says_so(self):
        loop = self.started()
        self.withheld_only(loop, 15, 55)
        before = self.reads()
        with mock.patch.object(loop.reports, "awaiting_commission", return_value=True):
            self.at(loop, 15, 58)
        with self.assertLogs("ibkr", "WARNING") as said:
            self.at(loop, 16, 0, steps=4)
        lines = [o for o in said.output if "extra full snapshot" in o]
        self.assertEqual(len(lines), 1)
        self.assertIn("session is over", lines[0])
        self.at(loop, 16, 30)
        self.assertEqual((self.full(), self.reads()), ([], before))

    def test_an_alarm_that_clears_while_it_waits_takes_none_and_the_log_says_so(self):
        loop = self.started()
        self.withheld_only(loop)
        with mock.patch.object(loop.reports, "awaiting_commission", return_value=True):
            self.at(loop, 10, 2)
            self.fake.summary = summary(HEALTHY)
            with self.assertLogs("ibkr", "INFO") as said:
                self.at(loop, 10, 5)
        self.assertIn("no longer waits", "".join(o for o in said.output if "extra full snapshot" in o))
        before = self.reads()
        self.at(loop, 10, 7)
        self.assertEqual((self.full(), self.reads()), ([], before))

    # -- across a restart ------------------------------------------------------------
    def test_a_restart_before_the_read_takes_it(self):
        loop = self.started()
        self.withheld_only(loop)
        again = self.restarted(loop)
        self.at(again, 10, 2)
        self.assertEqual((len(self.full()), len(self.planned())), (1, 1))

    def test_a_restart_after_the_read_takes_no_second(self):
        loop = self.started()
        self.urgent(loop)
        again = self.restarted(loop)
        before = self.reads()
        self.at(again, 10, 2, steps=4)
        self.assertEqual((len(self.full()), self.reads()), (1, before))

    def test_a_restart_after_a_failed_or_cut_off_read_takes_no_second_and_says_why(self):
        for name in ("failed", "cut off by a crash"):
            with self.subTest(name):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                if name == "failed":
                    self.fake.marks = {}
                    loop.step()
                    self.fake.marks = {SPY_CON_ID: 401.17}
                else:
                    with mock.patch.object(loop, "_session_reading", side_effect=KeyboardInterrupt), \
                            self.assertRaises(KeyboardInterrupt):
                        loop.step()
                again = self.restarted(loop)
                before = self.reads()
                with self.assertLogs("ibkr", "WARNING") as said:
                    self.at(again, 10, 2, steps=4)
                lines = [o for o in said.output if "extra full snapshot" in o]
                self.assertEqual(len(lines), 1)
                self.assertIn("already begun", lines[0])
                self.assertEqual((self.full(), self.reads()), ([], before))

    def test_a_stop_before_the_engines_reply_asks_again_and_plans_one_sale(self):
        for commits in (True, False):
            with self.subTest(commits=commits):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                decide = self.engine.decide

                def cut(envelope):
                    if envelope["type"] != BROKER_SNAPSHOT_TYPE:
                        return decide(envelope)
                    if commits:
                        decide(envelope)
                    raise EngineUnavailable("synthetic")
                with mock.patch.object(self.engine, "decide", cut), self.assertRaises(EngineUnavailable):
                    loop.step()
                before = self.reads()
                again = self.restarted(loop)
                start = self.reads() - before
                self.at(again, 10, 2, steps=3)
                self.assertEqual((len(self.full()), len(self.planned())), (1, 1))
                self.assertLessEqual(self.reads() - before, start + 1, "the start's own reads, and no extra one")

    def test_a_stop_at_its_reconciliation_drops_the_snapshot_and_takes_no_second(self):
        """The snapshot was not sent when it was read, so it is never sent late; the sale waits for the scheduled one."""
        for commits, error in ((True, EngineUnavailable("synthetic")), (False, EngineUnavailable("synthetic")),
                               (False, EngineRejected("invalid", "synthetic refusal"))):
            with self.subTest(commits=commits, error=type(error).__name__):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                decide = self.engine.decide

                def cut(envelope):
                    if envelope["type"] != RECONCILIATION_TYPE:
                        return decide(envelope)
                    if commits:
                        decide(envelope)
                    raise error
                with mock.patch.object(self.engine, "decide", cut), self.assertRaises(type(error)):
                    loop.step()
                self.assertEqual((loop.pending.load()["type"], self.full()), (RECONCILIATION_TYPE, []))
                with self.assertLogs("ibkr", "WARNING") as said:
                    again = self.restarted(loop)
                    before = self.reads()
                    self.at(again, 10, 2, steps=4)
                self.assertIn("dropped unsent", "".join(said.output))
                self.assertIn("already begun", "".join(said.output))
                self.assertEqual(len(self.engine.inputs(RECONCILIATION_TYPE)), 1)
                self.assertEqual((self.full(), self.planned(), self.reads(), again.outbox.load()), ([], [], before, []))
                self.assertTrue(self.engine.waits)

    def test_a_stop_asked_for_between_its_two_sends_never_sends_the_snapshot_late(self):
        """SIGTERM while the reconciliation is answered: that exchange ends, and no other starts (ADR 0027 section 4)."""
        loop = self.started()
        self.withheld_only(loop)
        decide, stop = self.engine.decide, threading.Event()
        stop.set()

        def asked(envelope):
            if envelope["type"] == RECONCILIATION_TYPE:
                loop.conn.stop_event = stop
            return decide(envelope)
        with mock.patch.object(self.engine, "decide", asked), self.assertRaises(StopRequested):
            loop.step()
        self.assertIsNone(loop.pending.load())
        self.assertEqual([e["event_type"] for e in loop.outbox.load()], [BROKER_SNAPSHOT_TYPE])
        with self.assertLogs("ibkr", "WARNING") as said:
            again = self.restarted(loop)
            before = self.reads()
            self.at(again, 10, 2, steps=4)
        self.assertIn("dropped unsent", "".join(said.output))
        self.assertEqual(len(self.engine.inputs(RECONCILIATION_TYPE)), 1)
        self.assertEqual((self.full(), self.reads(), again.outbox.load()), ([], before, []))

    def test_an_engine_that_refuses_either_input_stops_the_adapter_and_every_start(self):
        for kind in (RECONCILIATION_TYPE, BROKER_SNAPSHOT_TYPE):
            with self.subTest(kind):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                decide, asked = self.engine.decide, []

                def refuse(envelope):
                    if envelope["type"] == kind:
                        asked.append(envelope)
                        raise EngineRejected("invalid", "synthetic refusal")
                    return decide(envelope)
                with mock.patch.object(self.engine, "decide", refuse):
                    with self.assertRaises(EngineRejected):
                        loop.step()
                    for _ in range(2):
                        loop.close()
                        loop = self.loop()
                        with self.assertRaises(EngineRejected):
                            loop.start()
                self.assertEqual(len(asked), 3)
                self.assertEqual([a["payload"] for a in asked], [asked[0]["payload"]] * 3)
                self.assertEqual({a["id"] for a in asked}, {loop.pending.load()["id"]})
                self.assertEqual((self.full(), self.planned()), ([], []))

    def test_one_still_awaiting_its_reply_is_never_said_not_to_have_reached_the_engine(self):
        loop = self.started()
        self.withheld_only(loop)
        decide = self.engine.decide

        def cut(envelope):
            if envelope["type"] == BROKER_SNAPSHOT_TYPE:
                raise EngineUnavailable("synthetic")
            return decide(envelope)
        with mock.patch.object(self.engine, "decide", cut), self.assertRaises(EngineUnavailable):
            loop.step()
        loop.close()
        again = self.loop()
        with self.assertLogs("ibkr", "INFO") as said:
            with mock.patch.object(again, "_settle_waiting"), mock.patch.object(again, "_drain"):
                again.start()
                again.step()
            self.assertEqual(self.full(), [])
            self.at(again, 10, 2, steps=3)
        self.assertEqual([o for o in said.output if "extra full snapshot" in o], [])
        self.assertEqual((len(self.full()), len(self.planned())), (1, 1))

    def test_one_left_queued_is_dropped_never_sent_late(self):
        for restart in (False, True):
            with self.subTest(restart=restart):
                self.setUp()
                loop = self.started()
                self.withheld_only(loop)
                with mock.patch.object(loop, "_drain"):
                    loop.step()
                self.assertEqual([e["event_type"] for e in loop.outbox.load()], [RECONCILIATION_TYPE, BROKER_SNAPSHOT_TYPE])
                with self.assertLogs("ibkr", "WARNING") as said:
                    if restart:
                        loop = self.restarted(loop)
                    self.at(loop, 10, 20)
                self.assertIn("dropped unsent", "".join(said.output))
                self.assertEqual((self.full(), loop.outbox.load()), ([], []))

    def test_a_claim_that_cannot_be_written_or_read_takes_no_repeated_read(self):
        loop = self.started()
        self.withheld_only(loop)
        before = self.reads()
        with mock.patch("urgent_snapshot._write_whole", side_effect=OSError("synthetic disk full")), \
                self.assertLogs("ibkr", "WARNING") as said:
            loop.step()
            loop.step()
        self.assertEqual(sum("could not be recorded" in o for o in said.output), 1)
        self.assertEqual((self.full(), self.reads()), ([], before))
        self.claim.write_text("{not json")
        again = self.restarted(loop)
        before = self.reads()
        with self.assertLogs("ibkr", "WARNING") as said:
            self.at(again, 10, 2, steps=3)
        self.assertEqual(sum("cannot be read" in o for o in said.output), 1)
        self.assertEqual((self.full(), self.reads()), ([], before), "it may have been taken: never a second")
        self.fake.summary = summary(HEALTHY)
        self.at(again, 11, 0)
        self.urgent(again, 12, 0)
        self.assertEqual(len(self.full()), 1, "the next alarm gets its own")

    def test_an_engine_log_that_cannot_be_judged_is_read_again_only_once_it_has_new_records(self):
        """Read whole at every turn, it would hold the loop's one thread for the rest of the session."""
        loop = self.started()
        self.withheld_only(loop)
        with mock.patch("urgent_snapshot.episode", side_effect=KeyError("synthetic_field")) as judged, \
                self.assertLogs("ibkr", "WARNING") as said:
            for _ in range(20):
                loop.step()
            self.assertEqual(judged.call_count, 1)
            self.at(loop, 10, 5, steps=20)  # the next margin reading is a new record
            self.assertEqual(judged.call_count, 2)
        lines = [o for o in said.output if "extra full snapshot" in o]
        self.assertEqual(len(lines), 1, "said once")
        self.assertIn("KeyError", lines[0])
        self.assertIn("synthetic_field", lines[0])
        self.at(loop, 10, 10)
        self.assertEqual(len(self.planned()), 1, "judged again with a new record, and the sale still gets its snapshot")

    def test_one_owed_is_not_taken_while_the_engines_log_cannot_be_judged(self):
        loop = self.started()
        self.withheld_only(loop)
        with mock.patch.object(loop.reports, "awaiting_commission", return_value=True):
            self.at(loop, 10, 2)  # judged: owed, and waiting
            before = self.reads()
            with mock.patch("urgent_snapshot.episode", side_effect=KeyError("synthetic")):
                self.scheduled(loop)  # a record that bears on it
                with mock.patch.object(self.engine, "alarm_at", self.wall + timedelta(hours=1)):  # and leaves it open
                    self.at(loop, 10, 3)
                with mock.patch.object(loop.reports, "awaiting_commission", return_value=False):
                    self.at(loop, 10, 4, steps=3)
        self.assertEqual((len(self.full()), self.reads(), self.claim.exists()), (1, before, False),
                         "the scheduled one alone")

    def test_the_waits_are_bounded_and_the_page_clock_is_judged_between_them(self):
        """ADR 0025, clarification 4: an open episode's clock is judged through each long wait."""
        loop = self.started()
        self.withheld_only(loop)
        self.fake.marks = {}
        calls, pause = [], loop.conn.pause

        def paused(seconds):
            calls.append(seconds)
            pause(seconds)
        with mock.patch.object(loop.conn, "pause", paused), \
                mock.patch.object(loop._incomplete, "judge_clock", lambda: calls.append("clock")):
            loop.step()
        self.assertEqual(calls[1:], ["clock", 5.0, "clock", 15.0, "clock", 30.0, "clock"])


def urgent_pair(prefix="ibkr:account.broker.snapshot:1"):
    """The two outbox entries UrgentSnapshots._record writes for one extra snapshot, as it writes them."""
    reading = AccountReading(
        account_id=ACCOUNT, positions={"SPY": 147}, open_orders=[], unread=frozenset(),
        as_of=ny(WEDNESDAY, 10, 0), balances={NET_LIQUIDATION: Money(Decimal(1000), "USD"),
                                              EXCESS_LIQUIDITY: Money(Decimal(500), "USD"),
                                              TOTAL_CASH: Money(Decimal(10), "USD")})
    snapshot_id = prefix + urgent_snapshot.ID_SUFFIX
    reconciliation_id = snapshot_id + ":" + RECONCILIATION_TYPE
    records = ((reconciliation_id, reconciliation_record(reading, reconciliation_id)),
               (snapshot_id, broker_snapshot_record(reading, True, {"SPY": 401.17}, why=urgent_snapshot.WHY)))
    return [{"id": i, "event_type": r.event_type, "schema_version": r.schema_version, "event_time": r.payload["as_of"],
             "payload": r.payload} for i, r in records]


def queued_retirement(input_id):
    """The retirement relay.retire_order queues for a released order named after input_id, as it queues it."""
    with tempfile.TemporaryDirectory() as held:
        pending = PendingInput(str(Path(held) / "pending.json"))
        order = json.loads((loop_fixtures.TESTDATA / "paper_released.json").read_text())
        retire_order(pending, order, "session over", "its session is over", "adapter",
                     datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc), loop_fixtures.SESSION, input_id,
                     entry_id="order-retired:tw-paper-1:" + input_id)
        [entry] = Outbox(pending.path + OUTBOX_SUFFIX).load()
    return entry


def as_pending(entry):
    """An outbox entry as the envelope that waits in the pending file, built as the loop builds it."""
    loop = SimpleNamespace(_now=lambda: datetime(2026, 10, 16, 20, 30, tzinfo=timezone.utc))
    engine_log = SimpleNamespace(next_sequence=9, strategy_version="boost/1.40.0+test", configuration_hash="0" * 64)
    return AdapterLoop._envelope(loop, entry, engine_log)


class UrgentInputTests(unittest.TestCase):
    """urgent_snapshot.urgent_input: an extra snapshot's input by its type, ID and recorded identity together.

    Fail closed (AGENTS.md; docs/manual/ibkr-adapter.md, "The margin ratio"
    and "The extra full snapshot for an urgent sale"): only the two inputs
    the adapter writes for one are struck unsent; a retirement named after
    one is not; anything else that ends as one does is refused.
    """

    def verdict(self, entry, where="outbox"):
        try:
            return urgent_snapshot.urgent_input(entry, where)
        except urgent_snapshot.UrgentIdentityUnclear:
            return "refused"

    def test_the_exact_pair_is_urgent_wherever_it_waits(self):
        for entry in urgent_pair():
            with self.subTest(kind=entry["event_type"]):
                self.assertIs(urgent_snapshot.urgent_input(entry, "outbox"), True)
                self.assertIs(urgent_snapshot.urgent_input(as_pending(entry), "pending"), True)

    def test_an_entry_ending_in_neither_suffix_is_not_urgent(self):
        # A new unit pin (the helper is new): an ordinary ID, with no urgent
        # evidence, is judged as it always was.
        reconciliation, snap = urgent_pair()
        daily = dict(snap, id="ibkr:account.broker.snapshot:2",
                     payload=dict(snap["payload"], not_as_of_close="a later fill"))
        standalone = dict(reconciliation, id="morning:1", payload=dict(reconciliation["payload"],
                                                                       reconciliation_id="morning:1"))
        contains = dict(daily, id="x" + urgent_snapshot.ID_SUFFIX + ":later")
        odd_reference = dict(standalone, payload=dict(standalone["payload"], reconciliation_id=5))
        for name, entry in (("daily", daily), ("standalone", standalone), ("contains", contains),
                            ("non_text_reconciliation_id", odd_reference)):
            for where in ("outbox", "staged", "pending"):
                with self.subTest(case=name, where=where):
                    item = as_pending(entry) if where == "pending" else dict(entry, run=RUN) if where == "staged" else entry
                    self.assertIs(urgent_snapshot.urgent_input(item, where), False)

    def test_urgent_evidence_under_an_ordinary_id_is_refused(self):
        reconciliation, snap = urgent_pair()
        for name, entry in (("snapshot", dict(snap, id="daily")),
                            ("reconciliation", dict(reconciliation, id="morning:1"))):
            for where in ("outbox", "pending"):
                with self.subTest(case=name, where=where):
                    item = as_pending(entry) if where == "pending" else entry
                    self.assertEqual(self.verdict(item, where), "refused")

    def test_an_urgent_id_contradicting_its_record_is_refused(self):
        reconciliation, snap = urgent_pair()
        cases = {
            "other_reconciliation_id": dict(reconciliation, payload=dict(reconciliation["payload"],
                                                                         reconciliation_id="morning:1")),
            "as_of_close": dict(snap, payload=dict(snap["payload"], as_of_close=True)),
            "market_closed": dict(snap, payload=dict(snap["payload"], market_open=False)),
            "other_why": dict(snap, payload=dict(snap["payload"], not_as_of_close="a later fill")),
            "run": dict(snap, run=RUN),
            "envelope": dict(snap, envelope=as_pending(snap)),
            "bare_suffix": dict(snap, id=urgent_snapshot.ID_SUFFIX),
            "swapped_suffix": dict(snap, id=reconciliation["id"]),
            "other_type": dict(snap, event_type="execution.report"),
            "account_snapshot": dict(snap, event_type=ACCOUNT_SNAPSHOT_TYPE),
            "margin_reading": dict(snap, event_type=MARGIN_READING_TYPE),
        }
        for name, entry in cases.items():
            with self.subTest(case=name):
                self.assertEqual(self.verdict(entry), "refused")
        for where in ("staged",):
            for entry in urgent_pair():
                with self.subTest(where=where, kind=entry["event_type"]):
                    # A staged line carries its batch's run, never _record's fields alone.
                    self.assertEqual(self.verdict(dict(entry, run=RUN), where), "refused")

    def test_a_retirement_named_after_an_extra_snapshot_is_not_urgent(self):
        for input_id in urgent_pair()[1]["id"], urgent_pair()[0]["id"]:
            with self.subTest(input_id=input_id):
                entry = queued_retirement(input_id)
                self.assertIs(urgent_snapshot.urgent_input(entry, "outbox"), False)
                self.assertIs(urgent_snapshot.urgent_input(as_pending(entry), "pending"), False)

    def test_a_malformed_retirement_named_after_an_extra_snapshot_is_refused(self):
        entry = queued_retirement(urgent_pair()[1]["id"])
        cases = {
            "year_one": dict(entry, event_time="0001-01-01T00:00:00Z"),
            "no_reason": dict(entry, payload=dict(entry["payload"], reason="")),
            "other_cid": dict(entry, payload=dict(entry["payload"], client_order_id="tw-paper-2")),
            "extra_field": dict(entry, run=RUN),
        }
        for name, item in cases.items():
            with self.subTest(case=name):
                self.assertEqual(self.verdict(item), "refused")
        for field in ("event_time", "schema_version"):
            with self.subTest(pending_missing=field):
                waiting = as_pending(entry)
                del waiting[field]
                self.assertEqual(self.verdict(waiting, "pending"), "refused")

    def test_an_extra_snapshot_typed_entry_named_as_a_retirement_is_refused(self):
        # An entry named as a retirement (relay.RETIRED_ID) is judged as a
        # retirement only, whatever its type and payload say: one that is not
        # one as retire_order queues it is a person's to decide (fail closed,
        # AGENTS.md; docs/manual/ibkr-adapter.md, "The margin ratio").
        reconciliation, snap = urgent_pair()
        named = "order-retired:tw-paper-1:" + snap["id"]
        recon_named = named + ":" + RECONCILIATION_TYPE
        cases = {"snapshot": dict(snap, id=named),
                 "reconciliation": dict(reconciliation, id=recon_named,
                                        payload=dict(reconciliation["payload"], reconciliation_id=recon_named))}
        for name, entry in cases.items():
            for where in ("outbox", "pending"):
                with self.subTest(case=name, where=where):
                    item = as_pending(entry) if where == "pending" else entry
                    self.assertEqual(self.verdict(item, where), "refused")
            with self.subTest(case=name, where="drop_unsent"):
                box, adapter = self.snapshots(urgent_pair() + [entry], None)
                with self.assertRaises(OutboxInvalid) as stop:
                    adapter._drop_unsent()
                self.assertIn("cannot be judged", str(stop.exception))
                self.assertEqual(box.load(), urgent_pair() + [entry], "nothing struck")

    def test_an_entry_with_no_type_is_refused_not_a_key_error(self):
        snap = urgent_pair()[1]
        untyped = {k: v for k, v in snap.items() if k != "event_type"}
        self.assertEqual(self.verdict(untyped), "refused")

    def test_a_non_text_id_is_never_suffix_tested(self):
        snap = urgent_pair()[1]
        for ident in (None, "", 5, True, [], {}):
            with self.subTest(ident=ident):
                with self.assertRaises(urgent_snapshot.UrgentIdentityUnclear):
                    urgent_snapshot.urgent_input(dict(snap, id=ident), "outbox")
                waiting = as_pending(snap)
                waiting["id"] = ident
                with self.assertRaises(urgent_snapshot.UrgentIdentityUnclear):
                    urgent_snapshot.urgent_input(waiting, "pending")
        with self.assertRaises(urgent_snapshot.UrgentIdentityUnclear):
            urgent_snapshot.urgent_input({k: v for k, v in as_pending(snap).items() if k != "id"}, "pending")

    def snapshots(self, outbox, waiting):
        """Exercise the shared cleanup and urgent step on the same saved inputs."""
        site = test_delivery.DeliveryTests()
        self.addCleanup(site.doCleanups)
        site.setUp()
        adapter = site.loop(streams=False, now=ny(WEDNESDAY, 10, 0))
        adapter.outbox.extend(outbox)
        if waiting is not None:
            adapter.pending.save(waiting)
        return adapter.outbox, adapter

    def test_a_non_text_pending_id_raises_a_stop_in_drop_unsent_and_step(self):
        snap = urgent_pair()[1]
        for ident in (None, 5, True, [], {}, ""):
            with self.subTest(ident=ident):
                waiting = as_pending(snap)
                waiting["id"] = ident
                box, adapter = self.snapshots(urgent_pair(), waiting)
                before = box.load()
                with self.assertRaises(OutboxInvalid):
                    adapter._drop_unsent()
                self.assertEqual(box.load(), before, "nothing struck")
                with self.assertRaises(OutboxInvalid):
                    adapter.urgent.step(lambda: "", lambda instrument: (None, "unused"))
        for name, waiting in (("not_an_object", ["x"]), ("no_id", {k: v for k, v in as_pending(snap).items()
                                                                    if k != "id"})):
            with self.subTest(pending=name):
                box, adapter = self.snapshots([], waiting)
                with self.assertRaises(OutboxInvalid):
                    adapter.urgent.step(lambda: "", lambda instrument: (None, "unused"))

    def test_step_holds_while_a_suffixed_pending_input_awaits_its_reply(self):
        retirement = queued_retirement(urgent_pair()[1]["id"])
        ambiguous = dict(urgent_pair()[1], event_type="execution.report")
        for name, entry in (("snapshot", urgent_pair()[1]), ("retirement", retirement), ("ambiguous", ambiguous)):
            with self.subTest(case=name):
                box, adapter = self.snapshots([], as_pending(entry))
                with mock.patch.object(adapter.urgent, "_look", side_effect=AssertionError("judged")):
                    self.assertIs(adapter.urgent.step(lambda: "", lambda instrument: (None, "unused")), False)
        with self.subTest(case="ordinary"):
            box, adapter = self.snapshots([], as_pending(dict(urgent_pair()[1], id="daily")))
            with mock.patch.object(adapter.urgent, "_look") as looked:
                adapter.urgent.step(lambda: "", lambda instrument: (None, "unused"))
            looked.assert_called_once_with()

    def test_dropped_names_each_kind_of_a_production_length_pair(self):
        snap = loop_module._new_id(BROKER_SNAPSHOT_TYPE) + urgent_snapshot.ID_SUFFIX
        recon = snap + ":" + RECONCILIATION_TYPE
        self.assertEqual(urgent_snapshot._shown(snap), urgent_snapshot._shown(recon), "the cut hides the suffix")
        for committed in ((), (recon, snap)):
            with self.subTest(committed=committed), self.assertLogs("ibkr", "INFO") as said:
                urgent_snapshot.UrgentSnapshots.dropped([recon, snap], committed)
                message = said.records[0].getMessage()
                self.assertIn("reconciliation " + urgent_snapshot._shown(recon), message)
                self.assertIn("snapshot " + urgent_snapshot._shown(snap), message)
                self.assertTrue(urgent_snapshot._shown(snap).endswith("\u2026"), "still cut")

    def test_shown_kind_labels_each_input(self):
        snap = "x" + urgent_snapshot.ID_SUFFIX
        for ident, shown in ((snap, "snapshot " + urgent_snapshot._shown(snap)),
                             (snap + ":" + RECONCILIATION_TYPE,
                              "reconciliation " + urgent_snapshot._shown(snap + ":" + RECONCILIATION_TYPE)),
                             ("", "reconciliation no usable ID"), (None, "reconciliation no usable ID")):
            with self.subTest(ident=ident):
                self.assertEqual(urgent_snapshot.shown_kind(ident), shown)

    def test_drop_unsent_strikes_only_the_exact_pair_and_refuses_the_ambiguous(self):
        pair, retirement = urgent_pair(), queued_retirement(urgent_pair()[1]["id"])
        with self.subTest(case="pair_and_retirement"):
            box, adapter = self.snapshots(pair + [retirement], None)
            with self.assertLogs("ibkr", "WARNING"):
                adapter._drop_unsent()
            self.assertEqual(box.load(), [retirement])
        with self.subTest(case="pending_kept"):
            box, adapter = self.snapshots(pair, as_pending(pair[1]))
            with self.assertLogs("ibkr", "WARNING"):
                adapter._drop_unsent()
            self.assertEqual(box.load(), [pair[1]])
        with self.subTest(case="ambiguous"):
            ambiguous = dict(pair[1], id="x" + urgent_snapshot.ID_SUFFIX, event_type="execution.report")
            box, adapter = self.snapshots(pair + [ambiguous], None)
            with self.assertRaises(OutboxInvalid):
                adapter._drop_unsent()
            self.assertEqual(box.load(), pair + [ambiguous], "nothing struck")

    def test_the_guard_and_the_drop_use_one_verdict(self):
        # Scoped to text-ID entries that pass the margin checks: those come
        # first in the guard, so a margin refusal is kept as the more specific.
        reconciliation, snap = urgent_pair()
        retirement = queued_retirement(snap["id"])
        table = [(e, True) for e in (reconciliation, snap)] + [(retirement, False)] + [
            (dict(snap, id="daily", payload=dict(snap["payload"], not_as_of_close="a later fill")), False),
            (dict(snap, event_type="execution.report"), "refused"),
            (dict(snap, payload=dict(snap["payload"], market_open=False)), "refused"),
            (dict(snap, id="daily"), "refused"),
            (dict(retirement, event_time="0001-01-01T00:00:00Z"), "refused")]
        real = urgent_snapshot.urgent_input
        for entry, expected in table:
            with self.subTest(id=entry["id"], kind=entry["event_type"]):
                self.assertEqual(self.verdict(entry), expected)
                with mock.patch.object(urgent_snapshot, "urgent_input", wraps=real) as spy:
                    why = outbox_guard._problem(entry, "outbox")
                spy.assert_called_with(entry, "outbox")
                self.assertEqual(why is not None, expected == "refused", why)
                box, adapter = self.snapshots([entry], None)
                with mock.patch.object(urgent_snapshot, "urgent_input", wraps=real) as spy:
                    if expected == "refused":
                        with self.assertRaises(OutboxInvalid):
                            adapter._drop_unsent()
                    else:
                        with self.assertLogs("ibkr", "DEBUG"):
                            adapter._drop_unsent()
                            urgent_snapshot.log.debug("drop done")
                spy.assert_called_with(entry, "outbox")
                self.assertEqual(box.load(), [] if expected is True else [entry])


def group(n, kind, payload, *decisions):
    return [(n, "input", {"id": "in-{}".format(n), "type": kind, "payload": payload, "schema_version": 1})] + [
        (n, "decision", {"id": "d", "type": t, "payload": p, "schema_version": 1}) for t, p in decisions]


class EpisodeTests(unittest.TestCase):
    READING = {"as_of": "2026-12-16T15:00:00Z"}

    def opened(self, reason="stale-broker-snapshot", trigger="margin-urgent", level="urgent"):
        return [group(1, MARGIN_READING_TYPE, self.READING, (ALARM, {"snapshot_id": "in-1", "level": level}),
                      (WITHHELD, {"client_order_id": SALE, "instrument_id": "SPY", "trigger": trigger, "reason": reason}))]

    def test_an_urgent_stale_withhold_opens_one_named_by_the_alarm(self):
        found = episode(self.opened())
        self.assertEqual((found.alarm, found.instrument, found.answered), ("in-1", "SPY", False))
        self.assertEqual(found.alarm_at, datetime(2026, 12, 16, 15, tzinfo=timezone.utc))

    def test_any_other_withhold_opens_none(self):
        for change in ({"reason": "nothing-to-sell"}, {"reason": "non-positive-broker-values"},
                       {"reason": "broker-values-unreadable"}, {"trigger": "exit"}):
            self.assertIsNone(episode(self.opened(**change)), change)

    def test_what_ends_it(self):
        for kind, payload in ((ALARM, {"snapshot_id": "in-2", "level": "warning"}),
                              (WITHHELD, {"client_order_id": SALE, "trigger": "margin-urgent", "reason": "lapsed"}),
                              (WITHHELD, {"client_order_id": SALE, "trigger": "exit", "reason": "broker-values-unreadable"}),
                              (PLANNED, {"client_order_id": "tw-other-tag", "sale": {"trigger": "margin-urgent"}}),
                              (PLANNED, {"client_order_id": SALE, "sale": {"trigger": "exit"}})):
            self.assertIsNone(episode(self.opened() + [group(2, "x", self.READING, (kind, payload))]), (kind, payload))
        other = group(2, "x", {}, (PLANNED, {"client_order_id": "tw-boost-exit"}))
        self.assertIsNotNone(episode(self.opened() + [other]), "another order ends nothing")

    def test_a_record_of_a_schema_version_this_adapter_does_not_read_is_refused_by_name(self):
        for kind in (ALARM, WITHHELD):
            groups = self.opened()
            next(e for _, _, e in groups[0] if e["type"] == kind)["schema_version"] = 99
            with self.assertRaisesRegex(ValueError, kind + ".*schema version 99"):
                episode(groups)

    def test_only_a_full_snapshot_read_at_or_after_the_alarm_answers_it(self):
        for read_at, answered in (("2026-12-16T14:59:59Z", False), ("2026-12-16T15:00:00Z", True)):
            snap = group(2, BROKER_SNAPSHOT_TYPE, {"as_of": "2026-12-16T14:00:00Z", "read_at": read_at})
            self.assertEqual(episode(self.opened() + [snap]).answered, answered)


class RealEngineTests(margin.MarginScenarioTest):
    """The adapter's start command and the real engine, built here, on one clock (docs/manual/scenario-tests.md)."""

    def test_an_urgent_reading_sells_within_the_session_and_the_next_close_is_still_decided(self):
        """Monday 10:00 an urgent reading on a holding above 98%: one full snapshot, the sale sent once, and Tuesday
        morning's delivery of Monday's close decided as any other."""
        monday, tuesday = date(2027, 1, 11), date(2027, 1, 12)
        s = self.begin(monday)
        s.at(monday, 9, 59)
        # IBKR's net liquidation makes the holding 147% of it, with Excess Liquidity at a tenth: urgent, and above 98%.
        net = s.held * Decimal("650.00") / Decimal("1.47")
        healthy = list(s.gateway.summary)
        s.gateway.marks = {SPY_CON_ID: 650.0}
        s.gateway.summary = [(a, t, str(round({"NetLiquidation": net, "ExcessLiquidity": net / 10}.get(t, Decimal(v)), 2)), c)
                             for a, t, v, c in healthy]
        snapshots = len(s.of(BROKER_SNAPSHOT_TYPE))
        self.read_ticks([(ny(monday, 10), s.gateway.summary)], sale=True)
        urgent = s.of(MARGIN_READING_TYPE)[0]
        self.assertEqual([(d["type"], d["payload"].get("level") or d["payload"].get("reason"))
                          for d in s.decisions(urgent["id"])],
                         [(ALARM, "urgent"), (WITHHELD, "stale-broker-snapshot")])
        extra, = s.of(BROKER_SNAPSHOT_TYPE)[snapshots:]
        released, = s.released(extra["id"])
        self.assertEqual((released["side"], released["instrument_id"]), ("sell", "SPY"))
        self.assertLess(released["quantity"], s.held)
        self.assertEqual(len(s.gateway.placed), 1)
        self.assertEqual(s.gateway.placed_at[0].date(), monday)
        # The next close.
        order_id, _, order = s.gateway.placed[0]
        s.gateway.fill(order_id, shares=str(order.totalQuantity), price=order.lmtPrice, exec_id="0001f4e8.urgent.01.01",
                       cum_qty=str(order.totalQuantity), commission="1.00", time="20270111 10:01:00 US/Eastern")
        s.held -= int(order.totalQuantity)
        s.cash += Decimal(str(order.lmtPrice)) * order.totalQuantity - Decimal("1.00")
        s.book()
        close = close_id(monday)
        status = self.morning(tuesday, lambda: s.committed(close) and s.outbox_empty(),
                              executions=[("0001f4e8.urgent.01.01", ny(monday, 10, 1))])
        self.assertEqual(status, 0, s.log_tail())
        latest = s.of(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
        self.assertEqual((latest["as_of"], latest["as_of_close"]),
                         (margin.stamp(nyse_calendar.session_close(monday)), True), latest["not_as_of_close"])
        decided = [d["payload"] for d in s.decisions(close) if d["type"] == "strategy.targets.decided"]
        self.assertEqual([d.get("withheld_reason", "") for d in decided], [""])

    def test_an_earlier_close_delivered_after_the_extra_snapshot_is_withheld_and_stops_nothing(self):
        """Monday's file comes only on Tuesday at 11:00, after Tuesday's extra snapshot: read after Tuesday's open, it
        cannot stand for Monday's close (ADR 0019, amended 2026-10-27), and is stamped at its read time, so the engine
        takes every snapshot in order and withholds Monday, as with no extra snapshot."""
        monday, tuesday = date(2027, 1, 11), date(2027, 1, 12)
        for urgent in (False, True):
            with self.subTest(urgent=urgent):
                s = self.begin(monday)
                s.at(tuesday, 5, 30)
                s.executions_proof()
                s.gateway.marks = {SPY_CON_ID: 650.0}
                net = s.held * Decimal("650.00") / Decimal("1.47")
                if urgent:
                    s.gateway.summary = [(a, t, str(round({"NetLiquidation": net, "ExcessLiquidity": net / 10}.get(
                        t, Decimal(v)), 2)), c) for a, t, v, c in s.gateway.summary]
                s.at(tuesday, 9, 59)
                self.read_ticks([(ny(tuesday, 10), s.gateway.summary)], sale=urgent)
                self.assertEqual(len(s.gateway.placed), int(urgent))
                placed = list(s.gateway.placed)
                s.at(tuesday, 11)
                s.data_job()
                close = close_id(monday)
                self.assertEqual(s.adapter(lambda: s.committed(close) and s.outbox_empty()), 0, s.log_tail())
                # One sale per urgent alarm (ADR 0019, amended 2026-10-17): the 11:00 start sends nothing again.
                self.assertEqual(s.gateway.placed, placed)
                stamps = [i["payload"]["as_of"] for i in s.of(BROKER_SNAPSHOT_TYPE)]
                self.assertEqual((len(stamps), stamps), (3 if urgent else 2, sorted(set(stamps))))
                latest = s.of(BROKER_SNAPSHOT_TYPE)[-1]["payload"]
                self.assertFalse(latest["as_of_close"])
                # Withheld because it was read after Tuesday's open, not for a missing executions proof.
                self.assertIn("not before the next session's open", latest["not_as_of_close"])
                self.assertNotIn("executions proof", latest["not_as_of_close"])
                decided = [d["payload"] for d in s.decisions(close) if d["type"] == "strategy.targets.decided"]
                self.assertEqual([d.get("withheld_reason") for d in decided], ["stale-account-snapshot"])


if __name__ == "__main__":
    unittest.main()
