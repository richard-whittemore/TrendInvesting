"""The one extra full broker snapshot for an urgent margin-alarm sale the engine withheld as stale.

ADR 0019, amended 2026-12-15: that sale is released only from a full broker
snapshot read at or after the alarm's reading. The adapter takes one, once an
alarm, and never because of it stops, repeats itself or hides another stop.
Synthetic figures only; nothing here reaches IBKR.
"""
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

import test_margin_reading as margin
from connection import StopRequested
from engine_client import EngineRejected
from engine_double import LoggedEngine
from fake_tws import ACCOUNT, FakeTWS, contract, execution, order
from incomplete_read import EPISODE_SUFFIX
from margin_reading import MARGIN_READING_TYPE
from relay import EngineUnavailable
from account import EXCESS_LIQUIDITY, NET_LIQUIDATION, Money
from snapshot import (ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE, RECONCILIATION_TYPE, AccountReading,
                      broker_snapshot_record)
from delivery import nyse_calendar
from orders import AccountNotNamed
from test_delivery import RUN, SPY_CON_ID
from test_loop import SUMMARY, Ids
from test_orders import status
from scenario_harness import close_id
from test_scenarios import ScenarioTest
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

    def test_a_sell_first_seen_in_the_final_list_is_in_the_retried_snapshot(self):
        loop = self.started()
        self.withheld_only(loop)
        before = self.reads()
        self.fake.open_order_answers = [[], []]
        self.fake.open_orders = [(7, contract(), order(action="SELL"), SimpleNamespace(status="Submitted"))]
        loop.step()
        snap, = self.full()
        self.assertEqual(self.reads() - before, 4, "both account reads repeated")
        sell, = snap["payload"]["open_orders"]
        self.assertEqual((sell["client_order_id"], sell["side"], sell["remaining_quantity"]), ("tag-1", "sell", 10))

    def test_a_placement_echo_changing_the_sell_without_a_status_repeats_both_reads(self):
        loop = self.started()
        before = self.reads()
        working = SimpleNamespace(status="Submitted")
        sell = (7, contract(), order(action="SELL"), working)
        changed = (7, contract(), order(action="SELL", total_quantity="130"), working)
        loop.conn.placing(7)
        self.fake.open_orders = [sell]

        def echo(event):
            if event.name == "exec_details_end" and self.fake.open_orders == [sell]:
                self.fake.open_orders = [changed]
                self.fake.callbacks.open_order(*changed)

        loop.conn.subscribe(echo)
        (reading, _), why = loop._session_reading("SPY")
        self.assertEqual(why, "")
        self.assertEqual(reading.open_orders[0]["remaining_quantity"], 130)
        self.assertEqual(self.reads() - before, 4)

    def test_another_clients_status_in_the_final_wait_repeats_both_reads(self):
        loop = self.started()
        before = self.reads()
        working = SimpleNamespace(status="Submitted")
        sell = (7, contract(), order(action="SELL", client_id=42), working)
        self.fake.open_orders = [sell]

        def change_once(event):
            if event.name == "exec_details_end" and self.fake.open_orders == [sell]:
                self.fake.open_orders = [(7, contract(), order(action="SELL", client_id=42, total_quantity="130"),
                                          working)]
                status(self.fake.callbacks, 7, "Submitted", 0, 130, client_id=42)

        loop.conn.subscribe(change_once)
        (reading, _), why = loop._session_reading("SPY")
        self.assertEqual(why, "")
        self.assertEqual(reading.open_orders[0]["remaining_quantity"], 130)
        self.assertEqual(self.reads() - before, 4)

    def test_even_an_unlisted_orders_repeated_status_in_each_final_wait_withholds_the_snapshot(self):
        loop = self.started()
        before = self.reads()

        def repeat(event):
            if event.name == "exec_details_end":
                status(self.fake.callbacks, 8, "Submitted", 0, 10, client_id=42)

        loop.conn.subscribe(repeat)
        reading, why = loop._session_reading("SPY")
        self.assertIsNone(reading)
        self.assertIn("order status", why)
        self.assertEqual(self.reads() - before, 8)

    def test_conflicting_rows_in_the_final_list_repeat_the_urgent_read_on_the_same_link(self):
        loop = self.started()
        before = self.reads()
        sell = (7, contract(), order(action="SELL"), SimpleNamespace(status="Submitted"))
        self.fake.open_order_answers = [[], [], [sell, (*sell[:3], SimpleNamespace(status="Cancelled"))]]
        reading, why = loop._session_reading("SPY")
        self.assertEqual(why, "")
        self.assertIsNotNone(reading)
        self.assertEqual(self.reads() - before, 4)
        self.assertTrue(loop.ready())

    def test_a_final_list_that_never_agrees_gives_no_urgent_reading(self):
        loop = self.started()
        working = SimpleNamespace(status="Submitted")
        sell = order(action="SELL")
        listed = [(7, contract(), sell, working)]
        for field, final in (
                ("missing sell", []),
                ("broker order ID", [(8, contract(), sell, working)]),
                ("client order ID", [(7, contract(), order("tag-2", action="SELL"), working)]),
                ("instrument", [(7, contract(symbol="XYZ"), sell, working)]),
                ("side", [(7, contract(), order(action="BUY"), working)]),
                ("status", [(7, contract(), sell, SimpleNamespace(status="PendingCancel"))]),
                ("quantity", [(7, contract(), order(action="SELL", total_quantity="11"), working)])):
            with self.subTest(field=field):
                self.fake.open_order_answers = [listed, listed, final] * 4
                self.assertEqual(loop._session_reading("SPY"), (None, "IBKR's open orders changed between its reads"))
                self.assertEqual(self.fake.open_order_answers, [])

    def test_a_sell_queued_behind_a_notice_at_the_quiet_deadline_forces_a_reread(self):
        # ADR 0025 point 5: an early end makes the final list look empty.
        # The sell and the real end are already queued when the notice takes
        # the adapter past the quiet deadline.
        loop = self.started()
        self.withheld_only(loop)
        before, strays = self.reads(), loop.conn.open_order_strays
        sell = (7, contract(), order(action="SELL", total_quantity="130", client_id=42),
                SimpleNamespace(status="Submitted"))
        inbox = self.fake.callbacks

        def late_answer():
            self.clock.now += loop.config.request_timeout - 0.0001
            inbox.error(-1, 2104, "Market data farm connection is OK")
            self.fake.open_orders = [sell]
            inbox.open_order(*sell)
            inbox.open_order_end()

        def on_event(event):
            if event.name == "exec_details_end" and not self.fake.open_orders:
                self.fake._later.append(late_answer)
            if event.name == "error" and event.args[1] == 2104:
                self.clock.now += 0.0002

        loop.conn.subscribe(on_event)
        loop.step()
        snap, = self.full()
        self.assertEqual(self.reads() - before, 4, "both account reads repeated")
        self.assertEqual(loop.conn.open_order_strays - strays, 2, "the sell and the real end")
        working, = snap["payload"]["open_orders"]
        self.assertEqual((working["side"], working["remaining_quantity"]), ("sell", 130))

    def test_a_stray_end_during_the_broker_list_read_repeats_both_account_reads(self):
        # ADR 0025 point 5: the second end arrives before the executions
        # finish, so the final quiet wait finds nothing more.
        loop = self.started()
        before, strays = self.reads(), loop.conn.open_order_strays
        request = self.fake.req_executions

        def extra_end_once(*args):
            if loop.conn.open_order_strays == strays:
                self.fake.callbacks.open_order_end()
            request(*args)

        with mock.patch.object(self.fake, "req_executions", extra_end_once):
            reading, why = loop._session_reading("SPY")
        self.assertEqual(why, "")
        self.assertIsNotNone(reading)
        self.assertEqual(loop.conn.open_order_strays - strays, 1)
        self.assertEqual(self.reads() - before, 4, "both account reads repeated")

    def test_a_stray_open_order_message_after_the_final_list_reads_again(self):
        # ADR 0025 point 5: a list an end not its own cut short is no read, so a
        # stray row or end found by the quiet pump after it reads the whole
        # snapshot again (Connection.resync_open_orders).
        loop = self.started()
        real = loop.conn.resync_open_orders
        calls = []

        def stray_once():
            real()
            calls.append(1)
            if len(calls) == 1:
                loop.conn.open_order_strays += 1

        with mock.patch.object(loop.conn, "resync_open_orders", side_effect=stray_once):
            reading, why = loop._session_reading("SPY")
        self.assertEqual(why, "")
        self.assertIsNotNone(reading)
        self.assertEqual(len(calls), 2, "the first attempt's stray reads the snapshot again")

    def test_a_stray_on_every_attempt_gives_no_urgent_reading(self):
        loop = self.started()
        real = loop.conn.resync_open_orders

        def always_stray():
            real()
            loop.conn.open_order_strays += 1

        with mock.patch.object(loop.conn, "resync_open_orders", side_effect=always_stray):
            self.assertEqual(loop._session_reading("SPY"),
                             (None, "a stray open-order message arrived during its reads"))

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
                mock.patch.object(loop.pending, "load", return_value={"id": "synthetic"}),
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

    def test_a_queue_replenished_after_each_notice_abandons_the_read_within_ten_seconds(self):
        loop = self.started()
        before, start = self.reads(), self.clock.now
        inbox = self.fake.callbacks

        def replenish(event):
            if event.name != "error":
                return
            self.clock.now += 1
            if self.clock.now - start < 100:
                inbox.error(-1, 2104, "Market data farm connection is OK")

        loop.conn.subscribe(replenish)
        inbox.error(-1, 2104, "Market data farm connection is OK")
        with mock.patch.object(loop.reports, "check_overdue", wraps=loop.reports.check_overdue) as check:
            reading, why = loop._session_reading("SPY")
        self.assertLessEqual(self.clock.now - start, 10)
        self.assertIsNone(reading)
        self.assertIn("queue", why)
        self.assertEqual(self.reads(), before)
        check.assert_called_once()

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


class RealEngineTests(ScenarioTest):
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
        steps = [0]

        def until():
            steps[0] += 1
            if steps[0] == 30:
                s.clock.set(ny(monday, 10))
            return bool(s.gateway.placed) and s.outbox_empty() and steps[0] > 200
        snapshots = len(s.of(BROKER_SNAPSHOT_TYPE))
        self.assertEqual(s.adapter(until), 0, s.log_tail())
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
                s.gateway.marks = {SPY_CON_ID: 650.0}
                net = s.held * Decimal("650.00") / Decimal("1.47")
                if urgent:
                    s.gateway.summary = [(a, t, str(round({"NetLiquidation": net, "ExcessLiquidity": net / 10}.get(
                        t, Decimal(v)), 2)), c) for a, t, v, c in s.gateway.summary]
                s.at(tuesday, 9, 59)
                steps = [0]

                def until():
                    steps[0] += 1
                    if steps[0] == 30:
                        s.clock.set(ny(tuesday, 10))
                    return steps[0] > 200 and s.outbox_empty()
                self.assertEqual(s.adapter(until), 0, s.log_tail())
                self.assertEqual(len(s.gateway.placed), int(urgent))
                close = close_id(monday)
                self.assertEqual(self.morning(tuesday, lambda: s.committed(close) and s.outbox_empty(), hour=11), 0,
                                 s.log_tail())
                stamps = [i["payload"]["as_of"] for i in s.of(BROKER_SNAPSHOT_TYPE)]
                self.assertEqual((len(stamps), stamps), (3 if urgent else 2, sorted(set(stamps))))
                self.assertFalse(s.of(BROKER_SNAPSHOT_TYPE)[-1]["payload"]["as_of_close"])
                decided = [d["payload"] for d in s.decisions(close) if d["type"] == "strategy.targets.decided"]
                self.assertEqual([d.get("withheld_reason") for d in decided], ["stale-account-snapshot"])


if __name__ == "__main__":
    unittest.main()
