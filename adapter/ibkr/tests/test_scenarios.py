"""Whole-day scenarios on one clock: the real data job, adapter and engine, with IBKR and Massive faked.

Each test is a paper day, or a few, as docs/manual/paper-trading.md's "A
paper day" table tells it, and its docstring is that table for the
scenario: when (New York time), what happens, and what the test checks.
One Clock (scenario_harness.Clock) is every component's time; no component
gets its own "today". docs/manual/scenario-tests.md says what each covers
and how to add one. Synthetic account, prices and contract IDs only.
"""
import sys
import unittest
from datetime import date, timedelta
from decimal import Decimal
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

from scenario_harness import (ACCOUNT, BROKER_SNAPSHOT, DECIDED, FILL, LIFECYCLE, RECONCILIATION, RESULT,  # noqa: E402
                              RETIRED, SPY_CON_ID, AdapterCrashed, Clock, Scenario, close_id, ny, stamp)
from test_ira_engine import CON_IDS  # noqa: E402
import relay  # noqa: E402
import reports  # noqa: E402
from delivery import nyse_calendar  # noqa: E402

# Synthetic dates on the NYSE calendar: a plain week, a weekend, and a
# Monday holiday (Martin Luther King Jr. Day, 2027-01-18).
FRIDAY = date(2027, 1, 8)
MONDAY = date(2027, 1, 11)
TUESDAY = date(2027, 1, 12)
WEDNESDAY = date(2027, 1, 13)
HOLIDAY_FRIDAY = date(2027, 1, 15)
HOLIDAY = date(2027, 1, 18)
AFTER_HOLIDAY = date(2027, 1, 19)


class ClockTests(unittest.TestCase):
    def test_clock_allows_forward_and_equal_times_but_refuses_to_go_back(self):
        clock = Clock(ny(TUESDAY, 5, 30))
        earlier = clock.now()
        clock.set(ny(TUESDAY, 10))
        clock.set(ny(TUESDAY, 10))
        self.assertEqual(clock.now(), ny(TUESDAY, 10))
        current = clock.now()
        with self.assertRaises(AssertionError) as caught:
            clock.set(earlier)
        self.assertIn(current.isoformat(), str(caught.exception))
        self.assertIn(earlier.isoformat(), str(caught.exception))
        self.assertEqual(clock.now(), current)

    def test_negative_advance_cannot_move_the_clock_back(self):
        clock = Clock(ny(TUESDAY, 10))
        with self.assertRaises(AssertionError):
            clock.advance(-1)
        self.assertEqual(clock.now(), ny(TUESDAY, 10))


class ScenarioTest(unittest.TestCase):
    def begin(self, first_decided):
        """The account's first paper run, begun at 8:00 on first_decided: the owner's approval and the engine, the
        Flex reader's proof, the data job's one-time warm-up at 8:15 and the adapter delivering it at 8:20, behind
        one reading as of the last warm-up session's close (docs/manual/paper-trading.md, "The first paper day").
        first_decided's own close is the first session the engine decides."""
        s = Scenario(ny(first_decided, 8, 0))
        self.addCleanup(s.close)
        self.s = s
        s.start_engine(first_decided)
        s.executions_proof()
        s.at(first_decided, 8, 15)
        s.data_job(warm_up=True)
        s.at(first_decided, 8, 20)
        last_warm = nyse_calendar.sessions(first_decided - timedelta(days=10), first_decided)[-2]
        status = s.adapter(lambda: s.committed(close_id(last_warm)) and s.outbox_empty())
        self.assertEqual(status, 0, s.log_tail())
        return s

    def morning(self, day, until, hour=6, minute=5, executions=(), crash_after_reading=None, drop_reply_to=None):
        """A morning of the table: the Flex reader's executions proof at 5:30, the data job's file at 6:05, then
        the adapter at hour:minute until until() holds; its exit status."""
        s = self.s
        s.at(day, 5, 30)
        s.executions_proof(executions)
        s.at(day, 6, 5)
        s.data_job()
        s.at(day, hour, minute)
        return s.adapter(until, crash_after_reading=crash_after_reading, drop_reply_to=drop_reply_to)

    def fill_when_reconciled(self, released, exec_id, at):
        """The adapter, started at the clock's now, until the fill is recorded: once its start has reconciled the
        account, IBKR fills the whole order at its limit price at at, with a 1.00 commission, and the account then
        holds the shares and has paid for them (synthetic); its exit status."""
        s = self.s
        reconciled = len(s.of(RECONCILIATION))
        done = []
        quantity = released["quantity"]

        def until():
            if not done and len(s.of(RECONCILIATION)) > reconciled:
                done.append(True)
                s.gateway.fill(s.gateway.placed[0][0], shares=str(quantity), price=released["limit_price"],
                               exec_id=exec_id, cum_qty=str(quantity), commission="1.00",
                               time=at.strftime("%Y%m%d %H:%M:%S") + " US/Eastern")
                s.held += quantity
                s.cash -= Decimal(str(released["limit_price"])) * quantity + Decimal("1.00")
                s.book()
            return bool(s.of(FILL))
        return s.adapter(until)

    def released(self, day):
        orders = self.s.released(close_id(day))
        self.assertEqual(len(orders), 1, self.s.decisions(close_id(day)))
        return orders[0]

    def assert_sent_on(self, released, day):
        self.assert_orders_sent_on([released], day, {"SPY": SPY_CON_ID})

    def assert_orders_sent_on(self, released, day, con_ids):
        """Match every placement and submitted report to the releases for this New York day.

        ADR 0026 point 2 and D7-F, docs/manual/paper-trading.md ("A paper day") and
        docs/manual/ibkr-adapter.md ("Contracts and marks for an IRA"). Pass the whole
        day's releases, including any earlier sell, and the scenario's contract IDs.
        """
        g = self.s.gateway
        ids = [r["client_order_id"] for r in released]
        self.assertCountEqual([order.orderRef for _, _, order in g.placed], ids, "placed orderRef")
        self.assertCountEqual([i["payload"]["client_order_id"] for i in self.accepted()], ids,
                              "submitted client_order_id")
        by_id = {r["client_order_id"]: r for r in released}
        self.assertEqual(len(by_id), len(released), "duplicate released client_order_id")
        for (_, contract, order), at, mapped in zip(g.placed, g.placed_at, g.mapped_orders, strict=True):
            ref = order.orderRef
            release = by_id[ref]
            symbol = release["instrument_id"]
            shares = Decimal(release["quantity"]) / (release.get("quantity_scale") or 1)
            self.assertEqual(at.date(), day, f"{ref} New York placement date")
            self.assertEqual(contract.conId, con_ids[symbol], f"{ref} conId")
            self.assertEqual(contract.symbol, symbol.replace(".", " "), f"{ref} symbol")
            self.assertEqual(contract.secType, "STK", f"{ref} secType")
            self.assertEqual(contract.exchange, "SMART", f"{ref} exchange")
            self.assertEqual(contract.currency, "USD", f"{ref} currency")
            self.assertEqual(order.action, release["side"].upper(), f"{ref} action")
            self.assertEqual(order.orderType, "LMT", f"{ref} orderType")
            self.assertEqual(order.lmtPrice, release["limit_price"], f"{ref} lmtPrice")
            self.assertEqual(order.totalQuantity, shares, f"{ref} totalQuantity")
            self.assertEqual(shares % 1, 0, f"{ref} whole shares")
            self.assertEqual(release["account_id"], ACCOUNT, f"{ref} released account")
            self.assertEqual(order.account, release["account_id"], f"{ref} account")
            self.assertIs(release["send"], True, f"{ref} send")
            self.assertIs(order.transmit, True, f"{ref} transmit")
            self.assertEqual(order.tif, "DAY", f"{ref} tif")
            # Only the mapped ibapi Order carries the session flags (tws.TWSApi, ADR 0026 point 2).
            self.assertIs(mapped.outsideRth, False, f"{ref} outsideRth")
            self.assertIs(mapped.includeOvernight, False, f"{ref} includeOvernight")

    def accepted(self):
        return [i for i in self.s.of(LIFECYCLE) if i["payload"]["status"] == "submitted"]

    def retired(self, client_order_id):
        return [i["payload"] for i in self.s.of(RETIRED) if i["payload"]["client_order_id"] == client_order_id]

    def sent_or_retired(self):
        return bool(self.accepted()) or bool(self.s.of(RETIRED))


class NextMorningTests(ScenarioTest):
    def test_1_a_weekday_mornings_delivery_of_the_close_sends_the_order_that_morning(self):
        """Scenario 1, a weekday morning (docs/manual/paper-trading.md, "A paper day").

        | When | What happens | Checked |
        | Monday 4:00 p.m. | The market closes | |
        | Tuesday 5:30 a.m. | The Flex reader writes the executions proof | |
        | Tuesday 6:05 a.m. | The data job writes Monday's file | |
        | Within seconds | One account reading as of Monday's close; the snapshots, bar, mark and close | the snapshot is as of Monday's close, read Tuesday |
        | At the close's input | The engine decides Monday and releases one order; the adapter sends it as a DAY limit order for Tuesday, the day it recorded the input | sent once, on Tuesday, as released; not retired |
        | Next session | IBKR works the order; its acceptance reaches the engine | `submitted` recorded |
        """
        s = self.begin(MONDAY)
        self.assertEqual(self.morning(TUESDAY, self.sent_or_retired), 0, s.log_tail())
        broker = s.of(BROKER_SNAPSHOT)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["as_of_close"]), (stamp(nyse_calendar.session_close(MONDAY)), True))
        self.assertTrue(broker["read_at"].startswith(TUESDAY.isoformat()))
        released = self.released(MONDAY)
        self.assertEqual(self.retired(released["client_order_id"]), [], "retired as session over")
        self.assert_sent_on(released, TUESDAY)

    def test_2_mondays_delivery_of_fridays_close_sends_the_order_on_monday(self):
        """Scenario 2, Monday after a weekend (docs/manual/paper-trading.md, "A paper day": the next session after
        the close).

        | When | What happens | Checked |
        | Friday 4:00 p.m. | The market closes; nothing runs over the weekend | |
        | Monday 5:30 a.m. | The Flex reader's proof reaches Monday's midnight | |
        | Monday 6:05 a.m. | The data job writes Friday's file | |
        | Within seconds | One account reading as of Friday's close | the snapshot is as of Friday's close |
        | At the close's input | The engine decides Friday; the order's day is Monday, the next session after Friday | sent once, on Monday; not retired |
        """
        s = self.begin(FRIDAY)
        self.assertEqual(self.morning(MONDAY, self.sent_or_retired), 0, s.log_tail())
        broker = s.of(BROKER_SNAPSHOT)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["as_of_close"]), (stamp(nyse_calendar.session_close(FRIDAY)), True))
        released = self.released(FRIDAY)
        self.assertEqual(self.retired(released["client_order_id"]), [], "retired as session over")
        self.assert_sent_on(released, MONDAY)

    def test_3_a_monday_holiday_sends_fridays_order_on_monday_and_ibkr_works_it_tuesday(self):
        """Scenario 3, a Monday market holiday (docs/manual/paper-trading.md, "A paper day": on a
        Monday holiday Friday's order is sent on Monday and IBKR works it Tuesday).

        | When | What happens | Checked |
        | Friday 4:00 p.m. | The market closes before a Monday holiday | |
        | Monday (holiday) 6:05 a.m. | The data job writes Friday's file; one reading as of Friday's close | |
        | At the close's input | The engine decides Friday; the order goes to IBKR on Monday, when the input was recorded | sent once, on the holiday |
        | Tuesday 10:00 a.m. | IBKR works it: the fill and its commission reach the engine | the fill recorded once; nothing sent again |
        """
        self.assertFalse(nyse_calendar.is_trading_day(HOLIDAY), "the scenario's premise: the calendar closes the holiday")
        s = self.begin(HOLIDAY_FRIDAY)
        self.assertEqual(self.morning(HOLIDAY, self.sent_or_retired), 0, s.log_tail())
        released = self.released(HOLIDAY_FRIDAY)
        self.assert_sent_on(released, HOLIDAY)
        s.at(AFTER_HOLIDAY, 10, 0)
        status = self.fill_when_reconciled(released, "0001f4e8.scenario3.01.01", ny(AFTER_HOLIDAY, 10, 0))
        self.assertEqual(status, 0, s.log_tail())
        self.assertEqual([(f["payload"]["fill_id"], f["payload"]["quantity"]) for f in s.of(FILL)],
                         [("0001f4e8.scenario3.01.01", released["quantity"])])
        self.assert_sent_on(released, HOLIDAY)

    def holiday_without_the_adapter(self):
        """Friday's run begun, then the Monday holiday's reader and data job run with the adapter down."""
        self.assertFalse(nyse_calendar.is_trading_day(HOLIDAY), "the scenario's premise: the calendar closes the holiday")
        s = self.begin(HOLIDAY_FRIDAY)
        s.at(HOLIDAY, 5, 30)
        s.executions_proof()
        s.at(HOLIDAY, 6, 5)
        s.data_job()
        return s

    def test_3_the_adapter_down_on_the_holiday_sends_fridays_order_on_tuesday(self):
        """Scenario 3, the adapter down on the Monday holiday (docs/manual/paper-trading.md, "A paper day": a close
        first recorded no later than the next NYSE session is dated by its recording; ADR 0026, release-dating note
        of 2026-12-15).

        | When | What happens | Checked |
        | Monday (holiday) 6:05 a.m. | The data job writes Friday's file; the adapter is down | Friday's close not with the engine |
        | Tuesday 6:05 a.m. | The adapter starts: one reading as of Friday's close, then Friday's bar, mark and close | the snapshot is as of Friday's close, read Tuesday |
        | At the close's input | The engine decides Friday; the order's day is Tuesday, the next session after Friday | sent once, on Tuesday; not retired |
        """
        s = self.holiday_without_the_adapter()
        self.assertFalse(s.committed(close_id(HOLIDAY_FRIDAY)))
        self.assertEqual(self.morning(AFTER_HOLIDAY, self.sent_or_retired), 0, s.log_tail())
        broker = s.of(BROKER_SNAPSHOT)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["as_of_close"]),
                         (stamp(nyse_calendar.session_close(HOLIDAY_FRIDAY)), True))
        self.assertTrue(broker["read_at"].startswith(AFTER_HOLIDAY.isoformat()))
        released = self.released(HOLIDAY_FRIDAY)
        self.assertEqual(self.retired(released["client_order_id"]), [], "retired as session over")
        self.assert_sent_on(released, AFTER_HOLIDAY)

    def test_3_fridays_close_first_recorded_on_wednesday_after_the_holiday_is_retired(self):
        """Scenario 3, Friday's close first recorded on Wednesday, after the next session (docs/manual/paper-trading.md,
        "A paper day"): the adapter took Tuesday's reading of Friday, then died before the close was sent. (With no
        reading before Wednesday, the engine withholds Friday instead, as scenario 4 shows.)

        | When | What happens | Checked |
        | Tuesday 6:05 a.m. | One reading as of Friday's close; the adapter dies after Friday's bar | Friday's close not with the engine |
        | Wednesday 6:00 a.m. | The adapter starts and sends Friday's close, recorded Wednesday | |
        | At the close's input | The engine decides Friday and releases an order; its day is Friday's, long over | retired, `session over`, by the adapter; no order at IBKR |
        """
        s = self.holiday_without_the_adapter()
        status = self.morning(AFTER_HOLIDAY, lambda: False,
                              crash_after_reading="marketdata:bar:SPY:{}".format(HOLIDAY_FRIDAY))
        self.assertEqual(status, 1, s.log_tail())
        self.assertFalse(s.committed(close_id(HOLIDAY_FRIDAY)))
        s.at(AFTER_HOLIDAY + timedelta(days=1), 6, 0)
        self.assertEqual(s.adapter(self.sent_or_retired), 0, s.log_tail())
        released = self.released(HOLIDAY_FRIDAY)
        self.assertEqual([(r["reason"], r["retired_by"]) for r in self.retired(released["client_order_id"])],
                         [(relay.RETIRED_SESSION_OVER, relay.RETIRED_BY_ADAPTER)], s.log_tail())
        self.assertEqual(s.gateway.placed, [])


class LateDeliveryTests(ScenarioTest):
    def test_4_adapter_down_from_friday_to_wednesday_orders_nothing_for_friday(self):
        """Scenario 4, the adapter down from Friday to Wednesday while the data job runs each morning
        (docs/manual/paper-trading.md, "A paper day": one reading for the batch's last session; the engine decides
        a session only from a snapshot as of its close).

        | When | What happens | Checked |
        | Friday 8:20 a.m. | The warm-up is delivered; the adapter then stops | |
        | Monday, Tuesday, Wednesday 6:05 a.m. | The data job writes Friday's, Monday's and Tuesday's files | |
        | Wednesday 6:10 a.m. | The adapter starts: one reading, as of Tuesday's close, behind all three files | |
        | At each close's input | Friday and Monday are withheld (`stale-account-snapshot`): the reading is after their closes | nothing released for Friday or Monday |
        | | Tuesday is decided; its order's day is Wednesday, the next session after Tuesday | sent once, on Wednesday |
        """
        s = self.begin(FRIDAY)
        for day in (MONDAY, TUESDAY):
            s.at(day, 5, 30)
            s.executions_proof()
            s.at(day, 6, 5)
            s.data_job()
        status = self.morning(WEDNESDAY, lambda: s.committed(close_id(TUESDAY)) and self.sent_or_retired()
                              and s.outbox_empty(), minute=10)
        self.assertEqual(status, 0, s.log_tail())
        for day in (FRIDAY, MONDAY):
            decided = [d["payload"] for d in s.decisions(close_id(day)) if d["type"] == DECIDED]
            self.assertEqual([(d["outcome"], d["withheld_reason"]) for d in decided],
                             [("withheld", "stale-account-snapshot")])
            self.assertEqual(s.released(close_id(day)), [])
        self.assert_sent_on(self.released(TUESDAY), WEDNESDAY)

    def test_4_fridays_close_first_recorded_on_wednesday_is_retired_session_over_and_never_sent(self):
        """Scenario 4, Friday's close first delivered to the engine on Wednesday: Monday's reading of Friday was
        recorded, and the adapter died before Friday's close was sent (docs/manual/paper-trading.md, "A paper day"
        and "The link stayed down past the end of the order's day": an input first recorded later than the next
        session after its close is dated by its close and retired as session over).

        | When | What happens | Checked |
        | Monday 6:05 a.m. | Friday's file and one reading as of Friday's close; the adapter dies after Friday's bar, before the mark and close are sent | Friday's close not with the engine |
        | Monday to Wednesday | The adapter is down | |
        | Wednesday 6:00 a.m. | The adapter starts and sends Friday's mark and close, recorded Wednesday | |
        | At the close's input | The engine decides Friday and releases an order; its day is Friday's, long over | retired, `session over`, by the adapter |
        | | Nothing is sent | no order at IBKR |
        """
        s = self.begin(FRIDAY)
        status = self.morning(MONDAY, lambda: False, crash_after_reading="marketdata:bar:SPY:{}".format(FRIDAY))
        self.assertEqual(status, 1, s.log_tail())
        self.assertFalse(s.committed(close_id(FRIDAY)))
        s.at(WEDNESDAY, 6, 0)
        self.assertEqual(s.adapter(lambda: bool(s.of(RETIRED)) or bool(s.gateway.placed)), 0, s.log_tail())
        closed = [i for i in s.inputs() if i["id"] == close_id(FRIDAY)]
        self.assertTrue(closed[0]["recorded_at"].startswith(WEDNESDAY.isoformat()))
        released = self.released(FRIDAY)
        self.assertEqual([(r["reason"], r["retired_by"]) for r in self.retired(released["client_order_id"])],
                         [(relay.RETIRED_SESSION_OVER, relay.RETIRED_BY_ADAPTER)], s.log_tail())
        self.assertEqual(s.gateway.placed, [])

    def test_5_a_restart_the_next_morning_with_yesterdays_input_waiting_retires_its_order(self):
        """Scenario 5, the adapter restarts the next morning with yesterday's input still waiting
        (docs/manual/paper-trading.md, "A paper day": asking for the input's reply again after a restart keeps its
        original recorded date).

        | When | What happens | Checked |
        | Tuesday 6:05 a.m. | Monday's file; the engine commits Monday's close; the adapter dies after reading the reply, before acting on it | nothing sent |
        | Wednesday 6:00 a.m. | The adapter starts and asks the engine again for the waiting input's reply | |
        | At the reply | The order's day is Tuesday, when the input was recorded: over | retired, `session over`, by the adapter |
        | | Nothing is sent | no order at IBKR |
        """
        s = self.begin(MONDAY)
        status = self.morning(TUESDAY, lambda: False, crash_after_reading=close_id(MONDAY))
        self.assertEqual(status, 1, s.log_tail())
        self.assertTrue(s.committed(close_id(MONDAY)))
        self.assertEqual(s.gateway.placed, [])
        s.at(WEDNESDAY, 6, 0)
        self.assertEqual(s.adapter(lambda: bool(s.of(RETIRED)) or bool(s.gateway.placed)), 0, s.log_tail())
        released = self.released(MONDAY)
        self.assertEqual([(r["reason"], r["retired_by"]) for r in self.retired(released["client_order_id"])],
                         [(relay.RETIRED_SESSION_OVER, relay.RETIRED_BY_ADAPTER)], s.log_tail())
        self.assertEqual(s.gateway.placed, [])


class ReplyLostTests(ScenarioTest):
    """The engine's reply lost on the socket after its durable commit, with the adapter and the engine both
    restarted from disk (docs/manual/redelivery.md, "What it does": the adapter asks again under the same ID and
    the engine, still running or resumed from its log, hands over the reply it recorded; ADR 0027, amendment of
    2026-10-17 "re-delivery on request", adding to its sections 4 and 6)."""

    def reply_lost_on_tuesday_and_both_restarted(self, crash_engine=True):
        """Tuesday 6:05: the adapter sends Monday's close, the engine commits it and the socket closes before the
        reply is read. With crash_engine, the engine then crashes at 6:10 and is resumed from its log; without it,
        the same engine process keeps running. Nothing has reached IBKR."""
        s = self.begin(MONDAY)
        status = self.morning(TUESDAY, lambda: False, drop_reply_to=close_id(MONDAY))
        self.assertEqual(status, 1, s.log_tail())
        self.assertIn("lost the reply to " + close_id(MONDAY), s.adapter_log.read_text())
        self.assertTrue(s.committed(close_id(MONDAY)))
        self.assertEqual(s.gateway.placed, [])
        self.assertIsNone(s.engine_process.poll(), "the engine kept running after its reply's socket closed")
        if crash_engine:
            crashed = s.decisions(close_id(MONDAY))
            s.at(TUESDAY, 6, 10)
            s.crash_and_resume_engine("run-scenario-resumed")
            self.assertEqual(s.decisions(close_id(MONDAY)), crashed, "the resumed log holds the crashed run's reply")
        return s, self.released(MONDAY)

    def assert_handed_over_once_on_tuesday(self, s, released):
        """The adapter started at 6:20 sends the order once and does not retire it; started again at 6:30, it sends
        nothing more, and the engine's log holds Monday's close once."""
        s.at(TUESDAY, 6, 20)
        self.assertEqual(s.adapter(lambda: self.sent_or_retired() and s.outbox_empty()), 0, s.log_tail())
        self.assertEqual(self.retired(released["client_order_id"]), [], s.log_tail())
        self.assert_sent_on(released, TUESDAY)
        s.at(TUESDAY, 6, 30)
        steps = {"n": 0}

        def a_while():
            steps["n"] += 1
            return steps["n"] > 50
        self.assertEqual(s.adapter(a_while), 0, s.log_tail())
        self.assert_sent_on(released, TUESDAY)
        self.assertEqual([i["id"] for i in s.inputs()].count(close_id(MONDAY)), 1)
        self.assertEqual(self.released(MONDAY), released)

    def test_5a_a_reply_lost_after_the_commit_is_handed_over_once_the_same_day(self):
        """Scenario 5a, the reply lost on the socket and both programs restarted the same morning
        (docs/manual/redelivery.md, "What it does"; docs/manual/paper-trading.md, "A paper day").

        | When | What happens | Checked |
        | Tuesday 6:05 a.m. | The engine commits Monday's close; the socket closes before the adapter reads the reply | nothing sent |
        | Tuesday 6:10 a.m. | The engine crashes and is resumed from its log | the resumed log holds the same reply |
        | Tuesday 6:20 a.m. | The adapter starts and asks again for the waiting input's reply | sent once, on Tuesday; not retired |
        | Tuesday 6:30 a.m. | The adapter starts again | nothing sent again; no second order in the log |
        """
        s, released = self.reply_lost_on_tuesday_and_both_restarted()
        self.assert_handed_over_once_on_tuesday(s, released)

    def test_5c_a_reply_lost_after_the_commit_is_handed_over_once_by_the_same_running_engine(self):
        """Scenario 5c, the reply lost on the socket and only the adapter restarted: the engine process that wrote
        the lost reply keeps running (docs/manual/redelivery.md, "What it does": the engine looks up what it
        recorded for that input and sends back exactly that reply).

        | When | What happens | Checked |
        | Tuesday 6:05 a.m. | The engine commits Monday's close; the socket closes before the adapter reads the reply | nothing sent; the engine still runs |
        | Tuesday 6:20 a.m. | The adapter starts and asks the same engine again for the waiting input's reply | sent once, on Tuesday; not retired |
        | Tuesday 6:30 a.m. | The adapter starts again | nothing sent again; no second order in the log |
        """
        s, released = self.reply_lost_on_tuesday_and_both_restarted(crash_engine=False)
        engine = s.engine_process
        self.assert_handed_over_once_on_tuesday(s, released)
        self.assertIs(s.engine_process, engine)
        self.assertIsNone(engine.poll(), "the engine that lost the reply served it again and still runs")

    def test_5b_a_reply_lost_after_the_commit_and_asked_for_the_next_morning_is_retired(self):
        """Scenario 5b, the reply lost on the socket, the engine resumed, and the adapter not started again until
        the next morning (docs/manual/paper-trading.md, "A paper day": asking for the input's reply again after a
        restart keeps its original recorded date).

        | When | What happens | Checked |
        | Tuesday 6:05 a.m. | The engine commits Monday's close; the socket closes before the adapter reads the reply | nothing sent |
        | Tuesday 6:10 a.m. | The engine crashes and is resumed from its log | the resumed log holds the same reply |
        | Wednesday 6:00 a.m. | The adapter starts and asks again for the waiting input's reply | |
        | At the reply | The order's day is Tuesday, when the input was recorded: over | retired, `session over`, by the adapter |
        | | Nothing is sent | no order at IBKR |
        """
        s, released = self.reply_lost_on_tuesday_and_both_restarted()
        s.at(WEDNESDAY, 6, 0)
        self.assertEqual(s.adapter(lambda: bool(s.of(RETIRED)) or bool(s.gateway.placed)), 0, s.log_tail())
        recorded = [i["recorded_at"] for i in s.inputs() if i["id"] == close_id(MONDAY)]
        self.assertEqual(len(recorded), 1)
        self.assertTrue(recorded[0].startswith(TUESDAY.isoformat()), recorded)
        self.assertEqual([(r["reason"], r["retired_by"]) for r in self.retired(released["client_order_id"])],
                         [(relay.RETIRED_SESSION_OVER, relay.RETIRED_BY_ADAPTER)], s.log_tail())
        self.assertEqual(s.gateway.placed, [])


class SocketClosedTests(ScenarioTest):
    def closed_before_place_on_tuesday(self):
        s = self.begin(MONDAY)
        s.gateway.close_before_place = True
        self.assertEqual(self.morning(TUESDAY, lambda: False), 1, s.log_tail())
        self.assertIn("before placeOrder", s.log_tail())
        self.assertEqual(s.gateway.placed, [])
        return s, self.released(MONDAY)

    def test_6_the_socket_closed_before_place_order_is_resent_the_same_day_once_allowed(self):
        """Scenario 6, the socket closes before placeOrder; the owner allows a resend the same day
        (docs/manual/paper-trading.md, "IB Gateway closed the connection as an order went out").

        | When | What happens | Checked |
        | Tuesday 6:05 a.m. | Monday's order is about to go; IB Gateway's socket closes before placeOrder | the adapter stops; nothing sent |
        | Tuesday 6:20 a.m. | Started again with no decision, it stops again | nothing sent |
        | Tuesday 6:30 a.m. | The owner runs `relay.py resolve ... --resend` on the order's day | accepted |
        | Tuesday 6:35 a.m. | The adapter starts: the order goes out | sent once, on Tuesday |
        """
        s, released = self.closed_before_place_on_tuesday()
        s.at(TUESDAY, 6, 20)
        self.assertEqual(s.adapter(lambda: False, steps=60), 1, s.log_tail())
        self.assertEqual(s.gateway.placed, [])
        s.at(TUESDAY, 6, 30)
        self.assertEqual(s.resolve(released["client_order_id"], "resend", "socket closed before placeOrder"), 0,
                         s.resolve_error)
        s.at(TUESDAY, 6, 35)
        self.assertEqual(s.adapter(lambda: bool(self.accepted())), 0, s.log_tail())
        self.assert_sent_on(released, TUESDAY)

    def test_6_the_socket_closed_before_place_order_is_never_resent_the_next_day(self):
        """Scenario 6, the socket closes before placeOrder; the owner is back only the next day
        (docs/manual/paper-trading.md, "IB Gateway closed the connection as an order went out": a resend is refused
        once the order's day has passed).

        | When | What happens | Checked |
        | Tuesday 6:05 a.m. | IB Gateway's socket closes before placeOrder | the adapter stops; nothing sent |
        | Wednesday 6:00 a.m. | The owner runs `relay.py resolve ... --resend` | refused: not today's session |
        | Wednesday 6:01 a.m. | The adapter starts | it stops; nothing sent |
        """
        s, released = self.closed_before_place_on_tuesday()
        s.at(WEDNESDAY, 6, 0)
        self.assertEqual(s.resolve(released["client_order_id"], "resend", "socket closed before placeOrder"), 1)
        self.assertIn("not committed in today's session", s.resolve_error)
        s.at(WEDNESDAY, 6, 1)
        self.assertEqual(s.adapter(lambda: False, steps=60), 1, s.log_tail())
        self.assertEqual(s.gateway.placed, [])


class FillThenCloseTests(ScenarioTest):
    def test_7_a_fill_then_the_next_mornings_close_reconciles_with_no_unexplained_difference(self):
        """Scenario 7, a fill, then the next morning's close (docs/manual/paper-trading.md, "A paper day": the
        reading after the close stands for the close; docs/manual/reconciliation.md).

        | When | What happens | Checked |
        | Tuesday 6:05 a.m. | Monday's order goes out | sent once |
        | Tuesday 10:00 a.m. | IBKR fills it whole; its commission is reported | the fill recorded once |
        | Tuesday 4:00 p.m. | The market closes | |
        | Wednesday 5:30 a.m. | The Flex reader's proof lists Tuesday's 10:00 execution and none after the close | |
        | Wednesday 6:05 a.m. | Tuesday's file; one reading as of Tuesday's close | as of the close; no cash drift, none unexplained |
        | Within seconds | The engine reconciles IBKR's holdings and cash with its book and the fill | matched or explained by the fill; continue |
        | At the close's input | The engine decides Tuesday | decided |
        """
        s = self.begin(MONDAY)
        self.assertEqual(self.morning(TUESDAY, lambda: bool(self.accepted())), 0, s.log_tail())
        released = self.released(MONDAY)
        self.assert_sent_on(released, TUESDAY)
        fill_at = ny(TUESDAY, 10, 0)
        s.at(TUESDAY, 10, 0)
        self.assertEqual(self.fill_when_reconciled(released, "0001f4e8.scenario7.01.01", fill_at), 0, s.log_tail())
        # IBKR's own list of executions reaches back only to midnight (docs/manual/paper-trading.md, "A paper day").
        s.gateway.executions = []
        reconciled = len(s.of(RECONCILIATION))
        status = self.morning(WEDNESDAY, lambda: s.committed(close_id(TUESDAY)) and s.outbox_empty(),
                              executions=[("0001f4e8.scenario7.01.01", fill_at)])
        self.assertEqual(status, 0, s.log_tail())
        broker = s.of(BROKER_SNAPSHOT)[-1]["payload"]
        self.assertEqual((broker["as_of"], broker["as_of_close"], broker["not_as_of_close"]),
                         (stamp(nyse_calendar.session_close(TUESDAY)), True, ""))
        self.assertEqual((broker["cash_drift"], broker["unexplained_cash"]), (0, 0))
        results = [d["payload"] for i in s.of(RECONCILIATION)[reconciled:] for d in s.decisions(i["id"])
                   if d["type"] == RESULT]
        # The fill explains the change in holdings and cash: nothing unexplained, nothing pending, Normal.
        self.assertTrue(results)
        self.assertLessEqual({r["classification"] for r in results}, {"matched", "explained"}, results)
        self.assertEqual({r["action"] for r in results}, {"continue"})
        decided = [d["payload"] for d in s.decisions(close_id(TUESDAY)) if d["type"] == DECIDED]
        self.assertEqual([d["outcome"] for d in decided], ["decided"])
        self.assert_sent_on(released, TUESDAY)


class IraRebalanceTests(ScenarioTest):
    def test_8_the_iras_rebalance_day_sends_whole_share_orders_the_next_weekday_morning(self):
        """Scenario 8, the IRA (momentum) on a rebalance day, by the same clock rules (docs/manual/paper-trading.md,
        "A paper day"; docs/manual/momentum.md, the D7-F section: the Traditional IRA trades whole shares, ADR
        0026, amendment of 2026-11-29).

        | When | What happens | Checked |
        | Friday 8:20 a.m. | The IRA's warm-up to Thursday's close is delivered behind one reading | |
        | Friday 4:00 p.m. | The month's last session closes: the rebalance day | |
        | Monday 6:05 a.m. | The day's compact file: the bars, the universe snapshot, the picks' close histories, the close | |
        | Within seconds | One reading as of Friday's close; a mark for each pick, its contract resolved at IBKR | |
        | At the close's input | The engine decides the month and releases its buys, each a whole number of shares | decided; every quantity whole |
        | | Each goes to IBKR on Monday, the next session after Friday, as a DAY limit order | each sent once, on Monday, whole shares |
        """
        from scenario_harness import IraScenario
        last, morning = date(2025, 1, 31), date(2025, 2, 3)
        s = IraScenario(ny(last, 8, 0))
        self.addCleanup(s.close)
        self.s = s
        s.start_engine(last)
        s.executions_proof()
        s.at(last, 8, 15)
        warm_end = "marketdata:session-closed:2025-01-30"
        s.write_stream(None, warm_end, date(2025, 1, 30))
        s.at(last, 8, 20)
        self.assertEqual(s.adapter(lambda: s.committed(warm_end) and s.outbox_empty()), 0, s.log_tail())
        s.at(morning, 5, 30)
        s.executions_proof()
        s.at(morning, 6, 5)
        s.write_stream(warm_end, close_id(last), last)
        released = []

        def done():
            released[:] = s.released(close_id(last)) if s.committed(close_id(last)) else []
            return bool(released) and (len(self.accepted()) >= len(released) or bool(s.of(RETIRED)))
        self.assertEqual(s.adapter(done), 0, s.log_tail())
        decided = [d["payload"] for d in s.decisions(close_id(last)) if d["type"] == DECIDED]
        self.assertEqual([d["outcome"] for d in decided], ["decided"])
        self.assertTrue(released)
        self.assertEqual(s.of(RETIRED), [])
        self.assert_orders_sent_on(released, morning, CON_IDS)


class IraPartialSaleTests(ScenarioTest):
    """The IRA's rebalance sell partly filled, both programs restarted between the execution and its commission,
    the execution delivered again by IBKR and the rest of the sell cancelled (docs/manual/momentum.md, "Sells
    first" and "The buy budget": each fill counted once however often it is delivered; docs/manual/restart.md)."""

    def test_9_a_partly_filled_ira_sell_restarted_before_its_commission_counts_one_fill_and_one_fee(self):
        """Scenario 9, a partly filled IRA sell across a restart of the adapter and the engine
        (docs/manual/momentum.md, the D7-F section, "Sells first" and "The buy budget"; docs/manual/restart.md).

        | When | What happens | Checked |
        | Friday 8:20 a.m. | The IRA's warm-up, the account holding a stock the month does not pick | |
        | Monday 6:05 a.m. | The engine decides the month: the held stock is sold whole, the buys wait | one sell, whole shares |
        | Monday 10:00 a.m. | IBKR fills part of the sell; the adapter dies before its commission report arrives | no fill with the engine |
        | Monday 10:01 a.m. | The engine crashes and is resumed from its log | |
        | Monday 10:05 a.m. | The adapter starts; IBKR delivers the same execution again, now with its commission | one fill, one fee; no buy released by any reply |
        | Monday 10:10 a.m. | The engine crashes again and is resumed from its log, which holds the fill | one fill, one fee |
        | Monday 10:30 a.m. | The adapter starts; IBKR delivers the execution again and cancels the rest of the sell | only then the buys are released, whole shares; their cash is the cash plus the one sale's proceeds less its one fee and the 1% buffer |
        """
        from scenario_harness import HeldIraScenario
        last, morning = date(2025, 1, 31), date(2025, 2, 3)
        s = HeldIraScenario(ny(last, 8, 0))
        self.addCleanup(s.close)
        self.s = s

        def released_buys():
            return [(i, b) for i, b in s.releases() if b["side"] == "buy"]
        s.start_engine(last)
        s.executions_proof()
        s.at(last, 8, 15)
        warm_end = "marketdata:session-closed:2025-01-30"
        s.write_stream(None, warm_end, date(2025, 1, 30))
        s.at(last, 8, 20)
        self.assertEqual(s.adapter(lambda: s.committed(warm_end) and s.outbox_empty()), 0, s.log_tail())
        s.at(morning, 5, 30)
        s.executions_proof()
        s.at(morning, 6, 5)
        s.write_stream(warm_end, close_id(last), last)
        self.assertEqual(s.adapter(lambda: s.committed(close_id(last)) and len(self.accepted()) >= 1), 0,
                         s.log_tail())
        sells = s.released(close_id(last))
        self.assertEqual([(o["instrument_id"], o["side"]) for o in sells], [(s.HELD_SYMBOL, "sell")], sells)
        sell = sells[0]
        scale = sell.get("quantity_scale") or 1
        self.assertEqual(Decimal(str(sell["quantity"])) / scale, s.START_HELD)
        self.assert_orders_sent_on(sells, morning, CON_IDS)
        order_id = s.gateway.placed[0][0]

        # 10:00: IBKR fills part of the sell; its commission report has not come when the adapter dies. It dies once
        # its report journal holds the execution awaiting that commission, not after a count of steps.
        partial, fee, exec_id = 40, Decimal("1.00"), "0001f4e8.scenario9.01.01"
        price = Decimal(str(sell["limit_price"]))
        s.at(morning, 10, 0)
        reconciled = len(s.of(RECONCILIATION))
        delivered, held, journals = [], [], {}
        on_record = reports.OrderReportJournal.on_record

        def journalled(journal, record):
            journals[id(journal)] = journal
            return on_record(journal, record)

        def crash_before_commission():
            if not delivered and len(s.of(RECONCILIATION)) > reconciled:
                s.gateway.fill(order_id, shares=str(partial), price=float(price), exec_id=exec_id,
                               cum_qty=str(partial), commission=None,
                               time=ny(morning, 10, 0).strftime("%Y%m%d %H:%M:%S") + " US/Eastern")
                s.held -= partial
                s.cash += price * partial - fee
                s.book()
                delivered.append(exec_id)
            elif delivered and any(j.awaiting_commission() for j in journals.values()):
                # What the journal itself holds awaiting a commission, not the test's own ID.
                held.extend(sorted(e for j in journals.values() for e in j._executions))
                raise AdapterCrashed("synthetic: the adapter died between an execution and its commission")
            return False
        with mock.patch.object(reports.OrderReportJournal, "on_record", journalled):
            self.assertEqual(s.adapter(crash_before_commission), 1, s.log_tail())
        self.assertEqual(held, [exec_id], "the adapter died holding the execution, awaiting its commission")
        self.assertIn("between an execution and its commission", s.adapter_log.read_text())
        self.assertEqual(s.of(FILL), [], "no fill reaches the engine before its commission")
        s.at(morning, 10, 1)
        s.crash_and_resume_engine("run-scenario-resumed")

        # 10:05: IBKR's list of executions delivers the same execution again, followed by its commission report.
        s.gateway.commissions[exec_id] = SimpleNamespace(execId=exec_id, commissionAndFees=str(fee), currency="USD")
        s.at(morning, 10, 5)
        self.assertEqual(s.adapter(lambda: bool(s.of(FILL)) and s.outbox_empty()), 0, s.log_tail())
        # Sells first (docs/manual/momentum.md): with the sell still working, no reply to any input, the fill's
        # included, releases a buy.
        self.assertEqual(released_buys(), [])
        self.assert_orders_sent_on(sells, morning, CON_IDS)

        # 10:10: the engine crashes again, its log now holding the fill and its fee, and is resumed from that log; the
        # buy budget below is answered by an engine that rebuilt the fill from it.
        s.at(morning, 10, 10)
        s.crash_and_resume_engine("run-scenario-resumed-again")
        self.assertEqual([(f["payload"]["fill_id"], Decimal(str(f["payload"]["commission"]))) for f in s.of(FILL)],
                         [(exec_id, fee)], "the resumed log holds the one fill and its one fee")
        self.assertEqual(released_buys(), [])

        # 10:30: IBKR cancels the rest of the sell; the engine releases the buys.
        s.at(morning, 10, 30)
        reconciled = len(s.of(RECONCILIATION))
        cancelled = []
        buys = []

        def cancel_then_buys():
            if not cancelled and len(s.of(RECONCILIATION)) > reconciled:
                # What IBKR had been sent when the rest of the sell is cancelled: the sell alone.
                cancelled.append([order.orderRef for _, _, order in s.gateway.placed])
                s.gateway.open_orders = [o for o in s.gateway.open_orders if o[0] != order_id]
                s.gateway.status(order_id, "Cancelled", filled=str(partial), remaining=str(s.START_HELD - partial),
                                 avg_fill_price=float(price), last_fill_price=float(price))
            buys[:] = released_buys()
            return bool(cancelled) and bool(buys) and (
                len(self.accepted()) >= len(sells) + len(buys) or bool(s.of(RETIRED)))
        self.assertEqual(s.adapter(cancel_then_buys), 0, s.log_tail())
        self.assertEqual(cancelled, [[sell["client_order_id"]]], "only the sell placed before cancellation")
        # Every buy is released in the engine's reply to the sell's cancellation, the report that ends the sell, and
        # in the reply to no other input.
        self.assertEqual({(i["type"], i["payload"].get("client_order_id"), i["payload"].get("status")) for i, _ in buys},
                         {(LIFECYCLE, sell["client_order_id"], "canceled")}, [(i["type"], i["payload"]) for i, _ in buys])
        buys = [b for _, b in buys]
        self.assert_orders_sent_on(sells + buys, morning, CON_IDS)

        fills = [f["payload"] for f in s.of(FILL)]
        self.assertEqual([f["fill_id"] for f in fills], [exec_id], "exactly one fill")
        self.assertEqual(Decimal(str(fills[0]["quantity"])) / (fills[0].get("quantity_scale") or 1), partial)
        self.assertEqual([Decimal(str(f["commission"])) for f in fills], [fee], "exactly one fee")
        self.assertEqual(s.of(RETIRED), [])
        # The buys' cash is exactly the decision's cash plus the one partial sale's proceeds less its one fee, less
        # the 1% cash buffer of net liquidation (total-cash; docs/manual/momentum.md, "The buy budget"; ADR 0026,
        # point 2): proceeds ignored, or the fee taken twice, changes it.
        net_liquidation = s.START_CASH + s.START_HELD * s.held_price()
        available = s.START_CASH + price * partial - fee - Decimal("0.01") * net_liquidation
        figures = [b["figures"] for b in buys]
        self.assertEqual(round(Decimal(str(figures[0]["cash_available"])), 2), available, figures)
        self.assertEqual(Decimal(str(figures[0]["net_liquidation"])), net_liquidation, figures)
        # Together, fees and slack included, the buys fit within that cash.
        cost = sum(Decimal(str(buy["figures"]["buy_cost"])) for buy in buys)
        self.assertLessEqual(cost, available)
        # More than the cash alone allows: the sale's proceeds were spent.
        self.assertGreater(cost, s.START_CASH - Decimal("0.01") * net_liquidation)


if __name__ == "__main__":
    unittest.main()
