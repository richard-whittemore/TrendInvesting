"""Turning IBKR's order status, open-order and execution callbacks into plain records."""
import sys
import unittest
from datetime import datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path
from types import SimpleNamespace

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

from fake_tws import ACCOUNT, OTHER_ACCOUNT, FakeTWS, contract, order, execution
from test_connection import Harness
from connection import REQUEST_ID_BASE, NotConnected
from orders import (AccountNotNamed, BrokerOrdersIncomplete, OrderTracker, OrderStatusReport, OpenOrderRecord, ExecutionReport,
                    CommissionReport, OpenOrdersUnsettled, UnrecognisedOrderReport, collect_broker_orders,
                    collect_settled_broker_orders, execution_report, match_on_reconnect, open_order_record,
                    parse_execution_time)

STATE = SimpleNamespace(status="Submitted")
# ibapi marks an unset price with sys.float_info.max (ibapi.const.UNSET_DOUBLE).
UNSET_DOUBLE = sys.float_info.max


def status(cb, order_id, ibkr_status, filled, remaining, avg=0.0, last=0.0, perm_id=9001,
           client_id=11):
    cb.order_status(order_id, ibkr_status, Decimal(filled), Decimal(remaining), avg, perm_id,
                    0, last, client_id, "", 0.0)


class Tracked:
    def __init__(self, sink=None):
        self.h = Harness()
        self.h.conn.connect()
        self.reports = []
        # A Gateway clock taken as checked: the execution times are the Gateway's (orders.execution_report).
        self.tracker = OrderTracker(ACCOUNT, 11, sink or self.reports.append, unverified_receipt=lambda: None)
        self.h.conn.subscribe(self.tracker.on_event)
        self.cb = self.h.fake.callbacks

    def drain(self):
        while self.h.conn.pump(0.001) is not None:
            pass

    def of(self, kind):
        return [r for r in self.reports if isinstance(r, kind)]


class OrderStatusTests(unittest.TestCase):
    def test_partial_fill_then_fill(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(order_ref="tag-1", total_quantity=Decimal("10")), STATE)
        status(t.cb, 7, "Submitted", "0", "10")
        status(t.cb, 7, "Submitted", "4", "6", avg=101.25, last=101.25)
        t.cb.exec_details(-1, contract(), execution(shares=Decimal("4"), cum_qty=Decimal("4")))
        status(t.cb, 7, "Filled", "10", "0", avg=101.3, last=101.333)
        t.drain()
        statuses = t.of(OrderStatusReport)
        self.assertEqual([(s.lifecycle, s.filled, s.remaining) for s in statuses],
                         [("submitted", Decimal("0"), Decimal("10")),
                          ("submitted", Decimal("4"), Decimal("6")),
                          (None, Decimal("10"), Decimal("0"))])
        self.assertTrue(statuses[1].partially_filled)
        self.assertFalse(statuses[2].partially_filled)
        self.assertEqual(statuses[2].ibkr_status, "Filled")
        self.assertTrue(all(s.client_order_id == "tag-1" for s in statuses))
        self.assertTrue(all(s.broker_order_id == 7 for s in statuses))
        self.assertEqual(statuses[2].avg_fill_price, Decimal("101.3"))
        fills = t.of(ExecutionReport)
        self.assertEqual(len(fills), 1)
        self.assertEqual((fills[0].client_order_id, fills[0].shares, fills[0].price, fills[0].side),
                         ("tag-1", Decimal("4"), Decimal("101.25"), "BOT"))
        self.assertEqual(fills[0].occurred_at, datetime(2026, 10, 16, 13, 30, 1, tzinfo=timezone.utc))
        self.assertEqual(fills[0].time, "20261016 09:30:01 US/Eastern")

    def test_an_unset_fill_price_in_a_status_is_absent_and_the_status_is_still_recorded(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(total_quantity=Decimal("10")), STATE)
        status(t.cb, 7, "Submitted", "0", "10", avg=UNSET_DOUBLE, last=UNSET_DOUBLE)
        status(t.cb, 7, "Submitted", "4", "6", avg=101.25, last=UNSET_DOUBLE)
        status(t.cb, 7, "Filled", "10", "0", avg=UNSET_DOUBLE, last=101.333)
        t.drain()
        self.assertEqual([(s.lifecycle, s.filled, s.avg_fill_price, s.last_fill_price)
                          for s in t.of(OrderStatusReport)],
                         [("submitted", Decimal("0"), None, None),
                          ("submitted", Decimal("4"), Decimal("101.25"), None),
                          (None, Decimal("10"), None, Decimal("101.333"))])

    def test_a_status_of_an_unfilled_order_at_zero_is_recorded_as_ibkr_states_it(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(total_quantity=Decimal("10")), STATE)
        status(t.cb, 7, "Submitted", "0", "10", avg=0.0, last=0.0)
        t.drain()
        self.assertEqual([(s.lifecycle, s.avg_fill_price, s.last_fill_price) for s in t.of(OrderStatusReport)],
                         [("submitted", Decimal("0"), Decimal("0"))])

    def test_an_unset_execution_price_is_absent_and_never_a_number(self):
        report = execution_report(contract(), execution(price=UNSET_DOUBLE, avg_price=UNSET_DOUBLE))
        self.assertEqual((report.price, report.avg_price), (None, None))
        self.assertEqual((report.shares, report.cum_qty), (Decimal("4"), Decimal("4")))
        normal = execution_report(contract(), execution(price=101.25, avg_price=101.3))
        self.assertEqual((normal.price, normal.avg_price), (Decimal("101.25"), Decimal("101.3")))

    def test_a_fill_price_that_is_infinite_or_none_is_refused_not_read_as_unset(self):
        for value in (float("inf"), float("-inf"), float("nan"), None):
            for field in ("avg", "last"):
                with self.subTest(value=value, status_field=field):
                    t = Tracked()
                    t.cb.open_order(7, contract(), order(total_quantity=Decimal("10")), STATE)
                    status(t.cb, 7, "Submitted", "4", "6", **{field: value})
                    with self.assertRaises(ValueError):
                        t.drain()
                    self.assertEqual(t.of(OrderStatusReport), [])
            for field in ("price", "avg_price"):
                with self.subTest(value=value, execution_field=field), self.assertRaises(ValueError):
                    execution_report(contract(), execution(**{field: value}))

    def test_an_orders_limit_and_aux_price_are_absent_when_unset_infinite_or_none(self):
        for value in (UNSET_DOUBLE, float("inf"), None):
            with self.subTest(value=value):
                record = open_order_record(7, contract(), order(lmt_price=value, aux_price=value), STATE)
                self.assertEqual((record.limit_price, record.aux_price), (None, None))

    def test_open_order_record_carries_ibkr_ids_and_the_tag(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(order_type="LMT", lmt_price=100.5,
                                             total_quantity=Decimal("3")), STATE)
        t.drain()
        rec = t.of(OpenOrderRecord)[0]
        self.assertEqual((rec.broker_order_id, rec.perm_id, rec.client_order_id, rec.con_id,
                          rec.action, rec.quantity, rec.order_type, rec.limit_price),
                         (7, 9001, "tag-1", 756733, "BUY", Decimal("3"), "LMT", Decimal("100.5")))

    def test_cancel_pending_then_cancelled(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(), STATE)
        status(t.cb, 7, "Submitted", "0", "10")
        status(t.cb, 7, "PendingCancel", "0", "10")
        status(t.cb, 7, "Cancelled", "0", "10")
        t.drain()
        self.assertEqual([s.lifecycle for s in t.of(OrderStatusReport)],
                         ["submitted", "cancel-pending", "canceled"])

    def test_rejection_is_invalid_with_ibkr_reason_and_inactive_is_not_repeated(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(), STATE)
        t.cb.error(7, 201, "Order rejected - reason:synthetic insufficient funds")
        status(t.cb, 7, "Inactive", "0", "10")
        t.drain()
        statuses = t.of(OrderStatusReport)
        self.assertEqual(len(statuses), 1)
        self.assertEqual(statuses[0].lifecycle, "invalid")
        self.assertEqual(statuses[0].ibkr_code, 201)
        self.assertIn("insufficient funds", statuses[0].reason)
        self.assertEqual(statuses[0].client_order_id, "tag-1")

    def test_an_order_level_refusal_of_an_order_this_client_placed_is_invalid_with_ibkr_reason(self):
        # IBKR answers an order it will not take (the Read-Only API, code 321)
        # with an error under the order's ID and no openOrder: the order never
        # worked, and the engine is told so.
        t = Tracked()
        t.tracker.placed(7)
        t.cb.error(7, 321, "Error validating request.-'bW' : cause - The API interface is currently in Read-Only mode.")
        status(t.cb, 7, "Inactive", "0", "10")
        t.drain()
        statuses = t.of(OrderStatusReport)
        self.assertEqual([(s.lifecycle, s.ibkr_code, s.broker_order_id) for s in statuses], [("invalid", 321, 7)])
        self.assertIn("Read-Only", statuses[0].reason)

    def test_a_fractional_size_refusal_of_a_placed_order_is_invalid_with_ibkr_reason(self):
        # IBKR refuses a fractional stock quantity over the API with code
        # 10243 (ADR 0026, amendment of 2026-11-29). The order ends as
        # refused through the ordinary rejection path: never left working,
        # and the Inactive status that follows does not stop the adapter.
        t = Tracked()
        t.tracker.placed(7)
        t.cb.error(7, 10243, "Fractional-sized order cannot be placed via API.")
        status(t.cb, 7, "Inactive", "0", "0.5")
        t.drain()
        statuses = t.of(OrderStatusReport)
        self.assertEqual([(s.lifecycle, s.ibkr_code, s.broker_order_id) for s in statuses], [("invalid", 10243, 7)])
        self.assertIn("Fractional-sized", statuses[0].reason)

    def test_a_fractional_size_refusal_after_ibkr_showed_the_order_is_invalid(self):
        # Whether IBKR shows the order (openOrder, PreSubmitted) before code
        # 10243 is not confirmed, so the refusal ends the order either way.
        t = Tracked()
        t.tracker.placed(7)
        t.cb.open_order(7, contract(), order(total_quantity=Decimal("0.5")), STATE)
        status(t.cb, 7, "PreSubmitted", "0", "0.5")
        t.cb.error(7, 10243, "Fractional-sized order cannot be placed via API.")
        status(t.cb, 7, "Inactive", "0", "0.5")
        t.drain()
        statuses = t.of(OrderStatusReport)
        self.assertEqual([(s.lifecycle, s.ibkr_code) for s in statuses], [("submitted", None), ("invalid", 10243)])
        self.assertEqual(statuses[1].client_order_id, "tag-1")

    def test_a_fractional_size_refusal_after_its_inactive_status_is_invalid(self):
        # IBKR's callback order for code 10243 on a placed order is not
        # observed: an Inactive status for an order IBKR never showed may come
        # before the refusal. It is held until the refusal names the order,
        # then ends it as refused rather than stopping the adapter.
        t = Tracked()
        t.tracker.placed(7)
        status(t.cb, 7, "Inactive", "0", "0.5")
        t.cb.error(7, 10243, "Fractional-sized order cannot be placed via API.")
        t.drain()
        statuses = t.of(OrderStatusReport)
        self.assertEqual([(s.lifecycle, s.ibkr_code, s.ibkr_status) for s in statuses],
                         [("invalid", 10243, "Inactive")])
        self.assertIn("Fractional-sized", statuses[0].reason)

    def test_a_cancelled_status_after_a_fractional_size_refusal_is_not_a_second_end(self):
        # Should IBKR follow 10243 with Cancelled or ApiCancelled rather than
        # Inactive, the order has still ended as refused, once; and either
        # status held before the refusal ends it as refused too
        # (orders.ENDED_BY_REJECTION).
        for cancelled in ("Cancelled", "ApiCancelled"):
            for order_of_callbacks in ("refusal first", "cancelled first"):
                with self.subTest(cancelled=cancelled, order_of_callbacks=order_of_callbacks):
                    t = Tracked()
                    t.tracker.placed(7)
                    if order_of_callbacks == "refusal first":
                        t.cb.error(7, 10243, "Fractional-sized order cannot be placed via API.")
                        status(t.cb, 7, cancelled, "0", "0.5")
                    else:
                        status(t.cb, 7, cancelled, "0", "0.5")
                        t.cb.error(7, 10243, "Fractional-sized order cannot be placed via API.")
                    t.drain()
                    self.assertEqual([(s.lifecycle, s.ibkr_code) for s in t.of(OrderStatusReport)],
                                     [("invalid", 10243)])

    def test_an_inactive_status_before_the_refusal_of_a_shown_order_stops_the_adapter(self):
        # Once IBKR has shown the order (openOrder), an Inactive status that
        # comes before the refusal is unclassified: the adapter stops, fail
        # closed, on that status, with no status recorded, and the owner
        # reconciles. The refusal IBKR sent after it is never read: it is
        # still waiting on the link when the adapter stops, and a stopped
        # adapter reads nothing more (loop.AdapterLoop.run). Holding an Inactive
        # status for a later refusal is only for an order IBKR has not shown.
        for order_of_callbacks in ("shown, then inactive", "inactive held, then shown"):
            with self.subTest(order_of_callbacks):
                t = Tracked()
                t.tracker.placed(7)
                if order_of_callbacks == "shown, then inactive":
                    t.cb.open_order(7, contract(), order(total_quantity=Decimal("0.5")), STATE)
                    status(t.cb, 7, "Inactive", "0", "0.5")
                else:
                    status(t.cb, 7, "Inactive", "0", "0.5")
                    t.cb.open_order(7, contract(), order(total_quantity=Decimal("0.5")), STATE)
                t.cb.error(7, 10243, "Fractional-sized order cannot be placed via API.")
                with self.assertRaises(UnrecognisedOrderReport):
                    t.drain()
                self.assertEqual(t.of(OrderStatusReport), [])
                unread = t.h.conn.inbox.get(0)
                self.assertEqual((unread.name, unread.args[:2]), ("error", (7, 10243)),
                                 "the stop came before IBKR's refusal was read")
                self.assertIsNone(t.h.conn.inbox.get(0))

    def test_inactive_held_for_an_order_with_no_refusal_is_never_recorded(self):
        # An Inactive status with no refusal naming the order stays
        # unclassified: a refusal of another order does not release it.
        t = Tracked()
        t.tracker.placed(7)
        t.tracker.placed(8)
        status(t.cb, 7, "Inactive", "0", "0.5")
        t.cb.error(8, 10243, "Fractional-sized order cannot be placed via API.")
        t.drain()
        self.assertEqual([(s.broker_order_id, s.lifecycle) for s in t.of(OrderStatusReport)], [(8, "invalid")])
        t.cb.open_order(7, contract(), order(), STATE)
        with self.assertRaises(UnrecognisedOrderReport):
            t.drain()

    def test_an_order_level_code_on_anything_but_an_order_placed_and_not_yet_shown_is_no_order_report(self):
        # Code 321 also answers other requests, whose IDs may equal an order's.
        t = Tracked()
        t.cb.error(7, 321, "Error validating request.-'bW' : cause - synthetic")
        t.tracker.placed(8)
        t.cb.open_order(8, contract(), order(order_ref="tag-8"), STATE)
        status(t.cb, 8, "Submitted", "0", "10")
        t.cb.error(8, 321, "Error validating request.-'bW' : cause - synthetic")
        t.drain()
        self.assertEqual([s.lifecycle for s in t.of(OrderStatusReport)], ["submitted"])

    def test_inactive_without_a_rejection_fails_closed(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(), STATE)
        status(t.cb, 7, "Inactive", "0", "10")
        with self.assertRaises(UnrecognisedOrderReport):
            t.drain()

    def test_unknown_status_fails_closed(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(), STATE)
        status(t.cb, 7, "Teleported", "0", "10")
        with self.assertRaises(UnrecognisedOrderReport):
            t.drain()

    def test_pending_submit_is_recorded_without_a_lifecycle(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(), STATE)
        status(t.cb, 7, "PendingSubmit", "0", "10")
        status(t.cb, 7, "PreSubmitted", "0", "10")
        t.drain()
        self.assertEqual([s.lifecycle for s in t.of(OrderStatusReport)], [None, "submitted"])

    def test_identical_repeats_are_collapsed(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(), STATE)
        status(t.cb, 7, "Submitted", "0", "10")
        status(t.cb, 7, "Submitted", "0", "10")
        t.drain()
        self.assertEqual(len(t.of(OrderStatusReport)), 1)

    def test_other_accounts_are_ignored(self):
        t = Tracked()
        t.cb.open_order(8, contract(), order(account=OTHER_ACCOUNT), STATE)
        t.cb.exec_details(-1, contract(), execution(account=OTHER_ACCOUNT, order_id=8))
        t.drain()
        self.assertEqual(t.reports, [])

    def test_commission_report(self):
        t = Tracked()
        t.cb.exec_details(-1, contract(), execution(exec_id="x.01"))
        t.cb.commission_report(SimpleNamespace(execId="x.01", commissionAndFees=1.0, currency="USD"))
        t.cb.commission_report(SimpleNamespace(execId="foreign.01", commissionAndFees=2.0,
                                               currency="USD"))
        t.drain()
        self.assertEqual(t.of(CommissionReport),
                         [CommissionReport("x.01", Decimal("1.0"), "USD")])

    def test_redelivered_commission_report_is_reported_once(self):
        # Reconnect matching re-requests executions, and IBKR then resends each
        # execution's commission report.
        t = Tracked()
        t.cb.exec_details(-1, contract(), execution(exec_id="x.01"))
        t.cb.commission_report(SimpleNamespace(execId="x.01", commissionAndFees=1.0, currency="USD"))
        t.cb.exec_details(4, contract(), execution(exec_id="x.01"))
        t.cb.commission_report(SimpleNamespace(execId="x.01", commissionAndFees=1.0, currency="USD"))
        t.drain()
        self.assertEqual(t.of(CommissionReport),
                         [CommissionReport("x.01", Decimal("1.0"), "USD")])

    def test_a_commission_report_whose_record_failed_is_recorded_on_redelivery(self):
        failures = [RuntimeError("journal write failed")]
        reports = []

        def sink(record):
            if isinstance(record, CommissionReport) and failures:
                raise failures.pop()
            reports.append(record)
        t = Tracked(sink)
        t.cb.exec_details(-1, contract(), execution(exec_id="x.01"))
        t.cb.commission_report(SimpleNamespace(execId="x.01", commissionAndFees=1.0, currency="USD"))
        with self.assertRaises(RuntimeError):
            t.drain()
        t.cb.commission_report(SimpleNamespace(execId="x.01", commissionAndFees=1.0, currency="USD"))
        t.drain()
        self.assertEqual([r for r in reports if isinstance(r, CommissionReport)],
                         [CommissionReport("x.01", Decimal("1.0"), "USD")])

    def test_redelivered_execution_is_reported_once(self):
        t = Tracked()
        t.cb.exec_details(-1, contract(), execution())
        t.cb.exec_details(4, contract(), execution())
        t.drain()
        self.assertEqual(len(t.of(ExecutionReport)), 1)

    def test_another_clients_order_with_the_same_id_does_not_hide_this_engines_order(self):
        # IBKR's orderId is unique only within one client ID; reqAllOpenOrders
        # also reports other clients' orders, which may reuse it.
        t = Tracked()
        t.cb.open_order(7, contract(), order(account=OTHER_ACCOUNT, client_id=12, perm_id=9100),
                        STATE)
        status(t.cb, 7, "Submitted", "0", "10", perm_id=9100, client_id=12)
        t.cb.open_order(7, contract(), order(order_ref="tag-1"), STATE)
        status(t.cb, 7, "Submitted", "0", "10")
        t.drain()
        statuses = t.of(OrderStatusReport)
        self.assertEqual([(s.client_id, s.perm_id, s.client_order_id) for s in statuses],
                         [(11, 9001, "tag-1")])

    def test_same_account_orders_from_two_clients_keep_their_own_tags(self):
        t = Tracked()
        t.cb.open_order(7, contract(), order(order_ref="tag-1"), STATE)
        t.cb.open_order(7, contract(), order(order_ref="tag-9", client_id=12, perm_id=9002), STATE)
        status(t.cb, 7, "Submitted", "0", "10")
        status(t.cb, 7, "Submitted", "0", "10", perm_id=9002, client_id=12)
        t.drain()
        statuses = t.of(OrderStatusReport)
        self.assertEqual([(s.client_id, s.client_order_id) for s in statuses],
                         [(11, "tag-1"), (12, "tag-9")])

    def test_a_rejection_belongs_to_this_engines_order_only(self):
        # error(reqId=orderId) reaches only the client that placed the order,
        # so a 201 never explains another client's Inactive order.
        t = Tracked()
        t.cb.open_order(7, contract(), order(), STATE)
        t.cb.error(7, 201, "Order rejected - reason:synthetic")
        t.cb.open_order(7, contract(), order(client_id=12, perm_id=9002), STATE)
        status(t.cb, 7, "Inactive", "0", "10", perm_id=9002, client_id=12)
        with self.assertRaises(UnrecognisedOrderReport):
            t.drain()

    def test_manual_orders_without_an_order_id_are_told_apart_by_perm_id(self):
        t = Tracked()
        t.cb.open_order(0, contract(), order(order_ref="", client_id=0, perm_id=9101), STATE)
        t.cb.open_order(0, contract(), order(order_ref="", client_id=0, perm_id=9102), STATE)
        status(t.cb, 0, "Submitted", "0", "10", perm_id=9101, client_id=0)
        status(t.cb, 0, "Submitted", "0", "10", perm_id=9102, client_id=0)
        t.drain()
        self.assertEqual([s.perm_id for s in t.of(OrderStatusReport)], [9101, 9102])

    def test_an_order_with_no_identity_fails_closed(self):
        t = Tracked()
        status(t.cb, 0, "Submitted", "0", "10", perm_id=0, client_id=0)
        with self.assertRaises(UnrecognisedOrderReport):
            t.drain()

    def test_a_status_waits_until_an_open_order_says_whose_account_it_is(self):
        # orderStatus carries no account. Another account's status that
        # arrives before its openOrder must not be recorded, and an
        # unclassifiable one must not stop this account's reader.
        t = Tracked()
        status(t.cb, 8, "Submitted", "0", "10", perm_id=9100, client_id=12)
        status(t.cb, 9, "Teleported", "0", "10", perm_id=9200, client_id=12)
        status(t.cb, 7, "Submitted", "0", "10")
        t.drain()
        self.assertEqual(t.reports, [])
        t.cb.open_order(8, contract(), order(account=OTHER_ACCOUNT, client_id=12, perm_id=9100),
                        STATE)
        t.cb.open_order(9, contract(), order(account=OTHER_ACCOUNT, client_id=12, perm_id=9200),
                        STATE)
        t.cb.open_order(7, contract(), order(order_ref="tag-1"), STATE)
        t.drain()
        self.assertEqual([type(r) for r in t.reports], [OpenOrderRecord, OrderStatusReport])
        report = t.reports[1]
        self.assertEqual((report.client_id, report.broker_order_id, report.client_order_id,
                          report.lifecycle), (11, 7, "tag-1", "submitted"))

    def test_a_rejection_shows_the_order_is_this_engines(self):
        # error(reqId=orderId) reaches only the client that placed the order.
        t = Tracked()
        t.cb.error(7, 201, "Order rejected - reason:synthetic")
        status(t.cb, 7, "Inactive", "0", "10")
        t.drain()
        self.assertEqual([s.lifecycle for s in t.of(OrderStatusReport)], ["invalid"])

    def test_a_status_the_sink_failed_to_record_is_recorded_on_redelivery(self):
        failures = [RuntimeError("synthetic journal write failure")]
        reports = []

        def sink(record):
            if isinstance(record, OrderStatusReport) and failures:
                raise failures.pop()
            reports.append(record)
        t = Tracked(sink)
        t.cb.open_order(7, contract(), order(), STATE)
        status(t.cb, 7, "Submitted", "0", "10")
        with self.assertRaises(RuntimeError):
            t.drain()
        status(t.cb, 7, "Submitted", "0", "10")
        t.drain()
        self.assertEqual(len([r for r in reports if isinstance(r, OrderStatusReport)]), 1)

    def test_a_held_status_the_sink_failed_to_record_stays_ahead_of_later_ones(self):
        # The owner is known once the openOrder arrives, but a held status
        # that failed to record is still older than anything after it.
        failures = [RuntimeError("synthetic journal write failure")]
        reports = []

        def sink(record):
            if isinstance(record, OrderStatusReport) and failures:
                raise failures.pop()
            reports.append(record)
        t = Tracked(sink)
        status(t.cb, 7, "Submitted", "0", "10")
        t.cb.open_order(7, contract(), order(), STATE)
        with self.assertRaises(RuntimeError):
            t.drain()
        status(t.cb, 7, "Submitted", "0", "10")
        status(t.cb, 7, "Cancelled", "0", "10")
        t.cb.open_order(7, contract(), order(), STATE)
        t.drain()
        self.assertEqual([r.lifecycle for r in reports if isinstance(r, OrderStatusReport)],
                         ["submitted", "canceled"])

    def test_an_execution_the_sink_failed_to_record_is_recorded_on_redelivery(self):
        failures = [RuntimeError("synthetic journal write failure")]
        reports = []

        def sink(record):
            if isinstance(record, ExecutionReport) and failures:
                raise failures.pop()
            reports.append(record)
        t = Tracked(sink)
        t.cb.exec_details(-1, contract(), execution())
        with self.assertRaises(RuntimeError):
            t.drain()
        t.cb.exec_details(4, contract(), execution())
        t.drain()
        self.assertEqual(len([r for r in reports if isinstance(r, ExecutionReport)]), 1)

    def test_an_execution_that_cannot_be_read_is_not_marked_seen(self):
        t = Tracked()
        t.cb.exec_details(-1, contract(), execution(exec_id="x.01", time="20261016 09:30:01"))
        with self.assertRaises(ValueError):
            t.drain()
        t.cb.commission_report(SimpleNamespace(execId="x.01", commissionAndFees=1.0, currency="USD"))
        t.drain()
        self.assertEqual(t.reports, [])

    def test_execution_time_formats(self):
        self.assertEqual(parse_execution_time("20261016 15:59:59 America/New_York"),
                         datetime(2026, 10, 16, 19, 59, 59, tzinfo=timezone.utc))
        for bad in ("20261016  09:30:01", "yesterday", "20261016 09:30:01 Mars/Olympus", None):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                parse_execution_time(bad)

    def test_another_named_zone_is_read_as_named_and_returned_in_utc(self):
        # Any zone other than New York's is read as named (the morning reading withholds on it), and the result is
        # a UTC datetime whatever zone the machine running the adapter is in: the session date is read from it.
        at = parse_execution_time("20261016 20:59:59 Europe/London")
        self.assertEqual(at, datetime(2026, 10, 16, 19, 59, 59, tzinfo=timezone.utc))
        self.assertIs(at.tzinfo, timezone.utc)


    def test_an_eastern_label_is_read_as_new_york_time_whatever_its_season(self):
        # IBKR's short label does not follow daylight saving time (IB Gateway 10.50 on TZ=America/New_York gave
        # "EST" at 09:49:19 EDT on 2026-10-28): EST, EDT and their long names are read on New York's clock, the
        # Gateway's being checked as New York's at every connect (ADR 0019, amended 2026-10-28).
        for text, utc in (("20261028 09:49:19 EST", datetime(2026, 10, 28, 13, 49, 19, tzinfo=timezone.utc)),
                          ("20261028 09:49:19 EDT", datetime(2026, 10, 28, 13, 49, 19, tzinfo=timezone.utc)),
                          ("20261028 09:49:19 Eastern Standard Time",
                           datetime(2026, 10, 28, 13, 49, 19, tzinfo=timezone.utc)),
                          ("20270114 10:00:01 EDT", datetime(2027, 1, 14, 15, 0, 1, tzinfo=timezone.utc)),
                          ("20270114 10:00:01 Eastern Daylight Time",
                           datetime(2027, 1, 14, 15, 0, 1, tzinfo=timezone.utc)),
                          ("20270114 10:00:01 EST", datetime(2027, 1, 14, 15, 0, 1, tzinfo=timezone.utc)),
                          ("20261028 09:49:19 US/Eastern", datetime(2026, 10, 28, 13, 49, 19, tzinfo=timezone.utc)),
                          ("20261028 09:49:19 EST5EDT", datetime(2026, 10, 28, 13, 49, 19, tzinfo=timezone.utc))):
            with self.subTest(text=text):
                self.assertEqual(parse_execution_time(text), utc)



def utc(*args):
    return datetime(*args, tzinfo=timezone.utc)


class EasternLabelTests(unittest.TestCase):
    """An execution's time read on a Gateway whose clock is, or is not, shown to be New York's (ADR 0019, amended
    2026-10-28)."""

    def test_an_eastern_label_is_read_on_new_yorks_clock(self):
        for text, at in (("20261028 15:30:00 EST", utc(2026, 10, 28, 19, 30)),
                         ("20261028 15:30:00 Eastern Standard Time", utc(2026, 10, 28, 19, 30)),
                         ("20270114 10:00:01 EDT", utc(2027, 1, 14, 15, 0, 1)),
                         ("20270114 10:00:01 Eastern Daylight Time", utc(2027, 1, 14, 15, 0, 1)),
                         ("20261028 15:30:00 US/Eastern", utc(2026, 10, 28, 19, 30))):
            with self.subTest(text=text):
                self.assertEqual(parse_execution_time(text), at)

    def test_a_time_new_york_skipped_is_refused_under_every_label(self):
        for zone in ("EST", "EDT", "Eastern Standard Time", "Eastern Daylight Time", "US/Eastern", "America/New_York",
                     "EST5EDT"):
            with self.subTest(zone=zone):
                with self.assertRaises(ValueError) as caught:
                    parse_execution_time("20260308 02:30:00 " + zone)
                self.assertIn("did not happen", str(caught.exception))

    def test_the_repeated_autumn_hour_takes_its_later_reading(self):
        # 01:30 on 2026-11-01 is 05:30Z (EDT) and 06:30Z (EST): the later is the one no check of the close can miss.
        for zone in ("EST", "EDT", "US/Eastern", "America/New_York"):
            with self.subTest(zone=zone):
                self.assertEqual(parse_execution_time("20261101 01:30:00 " + zone), utc(2026, 11, 1, 6, 30))

    def test_on_an_unchecked_clock_the_receipt_time_stands_for_the_execution(self):
        # A Gateway an hour slow in winter stamps a 16:30 New York execution "15:30:00 EST" (20:30Z by any reading
        # of its label); the adapter received it at 21:30Z, and it cannot have happened later than that.
        received = utc(2027, 1, 14, 21, 30, 2)
        report = execution_report(contract(), execution(time="20270114 15:30:00 EST"), received_at=received)
        self.assertEqual((report.time, report.occurred_at), ("20270114 15:30:00 EST", received))
        self.assertEqual(execution_report(contract(), execution(time="20270114 15:30:00 EST")).occurred_at,
                         utc(2027, 1, 14, 20, 30))
        with self.assertRaises(ValueError):
            execution_report(contract(), execution(time="20260308 02:30:00 EST"), received_at=received)

    def test_a_tracker_told_nothing_of_the_clock_stamps_no_earlier_than_its_receipt(self):
        # Fail closed (AGENTS.md): built without unverified_receipt, a tracker does not believe the Gateway's clock.
        reports = []
        t = Tracked(lambda report: None)  # the harness's own tracker; the one under test follows
        t.tracker = OrderTracker(ACCOUNT, 11, reports.append)
        t.h.conn.subscribe(t.tracker.on_event)
        before = t.h.conn.now_utc()
        t.cb.exec_details(-1, contract(), execution(exec_id="x.03", time="20261016 09:30:01 US/Eastern"))
        t.drain()
        fill = [r for r in reports if isinstance(r, ExecutionReport)][0]
        self.assertGreaterEqual(fill.occurred_at, before)

    def test_the_tracker_stamps_executions_as_its_clock_check_allows(self):
        received = {"at": utc(2027, 1, 14, 21, 30, 2)}
        reports = []
        t = Tracked(lambda report: None)  # the harness's own tracker; the one under test follows
        t.h.conn._wall_clock = lambda: received["at"]
        t.tracker = OrderTracker(ACCOUNT, 11, reports.append, unverified_receipt=lambda: received["at"])
        t.h.conn.subscribe(t.tracker.on_event)
        t.cb.exec_details(-1, contract(), execution(exec_id="x.01", time="20270114 15:30:00 EST"))
        t.drain()
        received["at"] = None
        t.cb.exec_details(-1, contract(), execution(exec_id="x.02", time="20270114 15:30:00 EST"))
        t.drain()
        fills = {r.exec_id: r.occurred_at for r in reports if isinstance(r, ExecutionReport)}
        self.assertEqual(fills, {"x.01": utc(2027, 1, 14, 21, 30, 2), "x.02": utc(2027, 1, 14, 20, 30)})

    def test_the_account_read_stamps_executions_as_the_connections_clock_check_allows(self):
        h = Harness()
        h.conn._wall_clock = lambda: utc(2027, 1, 14, 22, 0)
        h.conn.connect()
        h.fake.executions = [(contract(), execution(time="20270114 15:30:00 EST"))]
        self.assertEqual(collect_broker_orders(h.conn).executions[0].occurred_at, utc(2027, 1, 14, 22, 0))
        h.conn.gateway_clock_offset = timedelta(hours=-5)
        self.assertEqual(collect_broker_orders(h.conn).executions[0].occurred_at, utc(2027, 1, 14, 20, 30))
        # New York's offset since changed (the clocks went forward): the check no longer holds.
        h.conn._wall_clock = lambda: utc(2027, 3, 15, 14, 0)
        self.assertEqual(collect_broker_orders(h.conn).executions[0].occurred_at, utc(2027, 3, 15, 14, 0))


# A fill price IBKR may not give: each is refused, never read as a number or as unset (orders._fill_price).
UNUSABLE_PRICES = (None, float("inf"), float("-inf"), float("nan"))


class AnotherAccountsRowsTests(unittest.TestCase):
    """One login serves several accounts (ADR 0026 point 8): the start and reconnect read checks whose a row is
    before it reads the row's numbers, so only this account's unusable number stops it (AGENTS.md: fail closed)."""

    READS = (collect_broker_orders, collect_settled_broker_orders)

    def harness(self, executions=(), open_orders=()):
        h = Harness()
        h.conn.connect()
        h.fake.executions = [(contract(), row) for row in executions]
        h.fake.open_orders = [(order_id, contract(), row, STATE) for order_id, row in open_orders]
        return h

    def test_another_accounts_execution_with_an_unusable_price_is_ignored(self):
        for read in self.READS:
            for field in ("price", "avg_price"):
                for value in UNUSABLE_PRICES:
                    with self.subTest(read=read.__name__, field=field, value=value):
                        h = self.harness(executions=[
                            execution(exec_id="x.01", account=OTHER_ACCOUNT, **{field: value}),
                            execution(exec_id="x.02")])
                        self.assertEqual([e.exec_id for e in read(h.conn).executions], ["x.02"])

    def test_another_accounts_execution_with_an_unreadable_time_is_ignored_and_this_accounts_stops(self):
        for read in self.READS:
            with self.subTest(read=read.__name__):
                h = self.harness(executions=[
                    execution(exec_id="x.01", account=OTHER_ACCOUNT, time="no time"), execution(exec_id="x.02")])
                self.assertEqual([e.exec_id for e in read(h.conn).executions], ["x.02"])
                h = self.harness(executions=[execution(time="no time")])
                with self.assertRaises(ValueError):
                    read(h.conn)

    def test_this_accounts_execution_with_an_unusable_price_still_stops(self):
        for read in self.READS:
            for field in ("price", "avg_price"):
                for value in UNUSABLE_PRICES:
                    with self.subTest(read=read.__name__, field=field, value=value):
                        h = self.harness(executions=[execution(**{field: value})])
                        with self.assertRaises(ValueError):
                            read(h.conn)

    def test_an_execution_naming_no_account_with_an_unusable_price_still_stops(self):
        for account in ("", None):
            for value in UNUSABLE_PRICES:
                with self.subTest(account=account, value=value):
                    h = self.harness(executions=[execution(account=account, price=value)])
                    with self.assertRaises(ValueError):
                        collect_broker_orders(h.conn)

    def test_an_execution_without_the_account_field_still_stops(self):
        row = execution()
        del row.acctNumber
        h = self.harness(executions=[row])
        with self.assertRaises(AttributeError):
            collect_broker_orders(h.conn)

    def test_another_accounts_open_order_with_an_unusable_number_is_ignored(self):
        for read in self.READS:
            for field, value in (("lmt_price", float("nan")), ("aux_price", float("-inf")),
                                 ("total_quantity", None)):
                with self.subTest(read=read.__name__, field=field):
                    h = self.harness(open_orders=[
                        (8, order(account=OTHER_ACCOUNT, perm_id=9002, **{field: value})), (7, order())])
                    self.assertEqual([o.broker_order_id for o in read(h.conn).open_orders], [7])

    def test_an_open_order_of_this_account_or_of_none_with_an_unusable_number_still_stops(self):
        for account in (ACCOUNT, "", None):
            for field, value in (("lmt_price", float("nan")), ("aux_price", float("-inf")),
                                 ("total_quantity", None)):
                with self.subTest(account=account, field=field):
                    h = self.harness(open_orders=[(7, order(account=account, **{field: value}))])
                    with self.assertRaises(ValueError):
                        collect_broker_orders(h.conn)


class UnnamedAccountTests(unittest.TestCase):
    """An open order or execution naming no account stops every path that reads one, before its numbers are read:
    nobody can tell whose it is (ADR 0025 point 5; AGENTS.md: fail closed)."""

    READS = (collect_broker_orders, collect_settled_broker_orders)
    UNNAMED = ("", None, " ", "\t", "\u200b", 0, 7)  # nothing a person could read as an account

    def assert_names_the_row(self, err, *parts):
        self.assertIsInstance(err, ValueError)
        for part in parts:
            self.assertIn(part, str(err))
        for number in (ACCOUNT, OTHER_ACCOUNT):
            self.assertNotIn(number, str(err))

    def harness(self, executions=(), open_orders=()):
        h = Harness()
        h.conn.connect()
        h.fake.executions = [(contract(), row) for row in executions]
        h.fake.open_orders = [(7, contract(), row, STATE) for row in open_orders]
        return h

    def test_the_account_read_of_orders_stops_on_an_unnamed_execution(self):
        for read in self.READS:
            for account in self.UNNAMED:
                for fields in ({}, {"price": float("nan")}, {"time": "no time"}):
                    with self.subTest(read=read.__name__, account=account, fields=fields):
                        h = self.harness(executions=[execution(exec_id="x.01", account=account, **fields)])
                        with self.assertRaises(AccountNotNamed) as caught:
                            read(h.conn)
                        self.assert_names_the_row(caught.exception, "order 7", "client 11", "'tag-1'", "'x.01'")

    def test_the_account_read_of_orders_stops_on_an_unnamed_open_order(self):
        for read in self.READS:
            for account in self.UNNAMED:
                for fields in ({}, {"total_quantity": None}):
                    with self.subTest(read=read.__name__, account=account, fields=fields):
                        h = self.harness(open_orders=[order(account=account, **fields)])
                        with self.assertRaises(AccountNotNamed) as caught:
                            read(h.conn)
                        self.assert_names_the_row(caught.exception, "order 7", "client 11", "'tag-1'")

    def test_a_live_unnamed_execution_stops_and_records_nothing(self):
        for account in self.UNNAMED:
            for price in (101.25, *UNUSABLE_PRICES):
                with self.subTest(account=account, price=price):
                    t = Tracked()
                    t.cb.exec_details(-1, contract(), execution(exec_id="x.01", account=account, price=price))
                    with self.assertRaises(AccountNotNamed) as caught:
                        t.drain()
                    self.assert_names_the_row(caught.exception, "order 7", "client 11", "'tag-1'", "'x.01'")
                    self.assertEqual(t.reports, [])

    def test_a_live_unnamed_execution_stops_even_when_its_execution_is_already_recorded(self):
        t = Tracked()
        t.cb.exec_details(-1, contract(), execution(exec_id="x.01"))
        t.drain()
        t.cb.exec_details(-1, contract(), execution(exec_id="x.01", account=""))
        with self.assertRaises(AccountNotNamed):
            t.drain()

    def test_a_live_unnamed_open_order_stops_and_is_not_taken_as_another_accounts(self):
        for account in self.UNNAMED:
            for quantity in ("10", None):
                with self.subTest(account=account, quantity=quantity):
                    t = Tracked()
                    status(t.cb, 7, "Submitted", "0", "10")
                    t.cb.open_order(7, contract(), order(account=account, total_quantity=quantity), STATE)
                    with self.assertRaises(AccountNotNamed) as caught:
                        t.drain()
                    self.assert_names_the_row(caught.exception, "order 7", "client 11", "'tag-1'")
                    self.assertEqual(t.reports, [])
                    t.cb.open_order(7, contract(), order(), STATE)
                    t.drain()
                    self.assertEqual([r.ibkr_status for r in t.of(OrderStatusReport)], ["Submitted"],
                                     "the status held before it is this account's, kept")

    def test_an_account_number_inside_an_order_reference_is_masked(self):
        for account in (ACCOUNT, OTHER_ACCOUNT):
            with self.subTest(account=account):
                h = self.harness(open_orders=[order(account="", order_ref="by hand " + account)])
                with self.assertRaises(AccountNotNamed) as caught:
                    collect_broker_orders(h.conn)
                self.assert_names_the_row(caught.exception, "by hand <account>")

    def test_live_rows_naming_another_account_are_skipped_bad_numbers_included(self):
        t = Tracked()
        t.cb.open_order(8, contract(), order(account=OTHER_ACCOUNT, perm_id=9002, total_quantity=None), STATE)
        t.cb.exec_details(-1, contract(), execution(exec_id="x.01", account=OTHER_ACCOUNT, price=float("nan")))
        t.drain()
        self.assertEqual(t.reports, [])


class RequestIdTests(unittest.TestCase):
    def test_an_error_on_a_request_is_never_read_as_an_orders_rejection(self):
        # IBKR answers a request's error under its request ID and an order's
        # rejection under its order ID, with codes shared by both (321).
        # Request IDs start far above any order ID, so an error on
        # reqExecutions cannot name an order this client placed.
        h = Harness()
        # A fresh paper account's first valid order ID is 1.
        h.fake.next_order_id = 1
        h.conn.connect()
        reports = []
        tracker = OrderTracker(ACCOUNT, 11, reports.append)
        h.conn.subscribe(tracker.on_event)
        tracker.placed(h.conn.next_order_id)
        h.fake.executions_error = (321, "Error validating request")
        collect_broker_orders(h.conn)
        self.assertEqual([r for r in reports if isinstance(r, OrderStatusReport)], [])
        self.assertGreaterEqual(h.fake.called("req_executions")[0][1], REQUEST_ID_BASE)

    def test_request_ids_start_above_the_order_id_space_and_never_repeat(self):
        h = Harness()
        h.conn.connect()
        ids = [h.conn.new_req_id() for _ in range(3)]
        self.assertEqual(ids, [REQUEST_ID_BASE, REQUEST_ID_BASE + 1, REQUEST_ID_BASE + 2])
        self.assertEqual(REQUEST_ID_BASE, 1 << 30)


class ReconnectMatchTests(unittest.TestCase):
    def test_matches_by_client_order_id_and_never_resends(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_orders = [
            (7, contract(), order(order_ref="tag-1"), STATE),
            (9, contract(), order(order_ref="", perm_id=9003), STATE),
            (12, contract(), order(order_ref="tag-x", account=OTHER_ACCOUNT), STATE),
        ]
        h.fake.executions = [(contract(), execution(order_id=8, perm_id=9002, order_ref="tag-2"))]
        broker = collect_broker_orders(h.conn)
        self.assertEqual([o.broker_order_id for o in broker.open_orders], [7, 9])
        match = match_on_reconnect({"tag-1", "tag-2", "tag-3"}, broker, 11)
        self.assertEqual({k: (r.client_id, r.broker_order_id, r.perm_id)
                          for k, r in match.matched.items()}, {"tag-1": (11, 7, 9001)})
        self.assertEqual(sorted(match.executed), ["tag-2"])
        self.assertEqual(match.missing_at_broker, ("tag-3",))
        self.assertEqual([o.broker_order_id for o in match.unknown_at_broker], [9])
        self.assertFalse(match.clean)
        self.assertEqual(h.fake.called("place_order"), [])
        self.assertEqual(h.fake.called("req_executions")[0][2], ACCOUNT)

    def test_same_id_orders_from_two_clients_are_both_collected(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_orders = [
            (7, contract(), order(order_ref="tag-1"), STATE),
            (7, contract(), order(order_ref="", client_id=12, perm_id=9002), STATE),
            (0, contract(), order(order_ref="", client_id=0, perm_id=9101), STATE),
            (0, contract(), order(order_ref="", client_id=0, perm_id=9102), STATE),
        ]
        broker = collect_broker_orders(h.conn)
        self.assertEqual(sorted(o.perm_id for o in broker.open_orders),
                         [9001, 9002, 9101, 9102])
        match = match_on_reconnect({"tag-1"}, broker, 11)
        self.assertEqual(match.matched["tag-1"].client_id, 11)
        self.assertEqual(len(match.unknown_at_broker), 3)

    def test_another_clients_order_or_execution_with_an_expected_tag_is_not_this_engines(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_orders = [
            (7, contract(), order(order_ref="tag-1", client_id=12, perm_id=9002), STATE)]
        h.fake.executions = [(contract(), execution(order_id=8, perm_id=9003, order_ref="tag-2",
                                                    client_id=12))]
        match = match_on_reconnect({"tag-1", "tag-2"}, collect_broker_orders(h.conn), 11)
        self.assertEqual(match.matched, {})
        self.assertEqual(match.executed, {})
        self.assertEqual(match.missing_at_broker, ("tag-1", "tag-2"))
        self.assertEqual(len(match.unknown_at_broker), 1)
        self.assertEqual(len(match.unknown_executions), 1)
        self.assertFalse(match.clean)

    def test_a_second_order_carrying_an_expected_tag_is_unknown_even_when_executed(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_orders = [(7, contract(), order(order_ref="tag-1"), STATE)]
        h.fake.executions = [
            # Two partial fills of one order: both are that tag's executions.
            (contract(), execution(exec_id="x.01", order_id=8, perm_id=9002, order_ref="tag-2")),
            (contract(), execution(exec_id="x.02", order_id=8, perm_id=9002, order_ref="tag-2")),
            # A second order under this client ID with the same tag.
            (contract(), execution(exec_id="x.03", order_id=10, perm_id=9004, order_ref="tag-2")),
            # An execution of another order carrying the open order's tag.
            (contract(), execution(exec_id="x.04", order_id=11, perm_id=9005, order_ref="tag-1")),
        ]
        match = match_on_reconnect({"tag-1", "tag-2"}, collect_broker_orders(h.conn), 11)
        self.assertEqual(match.matched["tag-1"].broker_order_id, 7)
        self.assertEqual([e.exec_id for e in match.executed["tag-2"]], ["x.01", "x.02"])
        self.assertEqual([e.exec_id for e in match.unknown_executions], ["x.03", "x.04"])
        self.assertEqual(match.missing_at_broker, ())
        self.assertFalse(match.clean)

    def test_clean_when_everything_is_accounted_for(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_orders = [(7, contract(), order(order_ref="tag-1"), STATE)]
        match = match_on_reconnect({"tag-1"}, collect_broker_orders(h.conn), 11)
        self.assertTrue(match.clean)


class EndsEachListOnAnotherEnd(FakeTWS):
    """Each list asked for ends at once on an end that is not its own, and its rows follow that end.

    The first list's is an end nothing asked for; each later list's is the
    end of the list before it, delayed across this request. A list's own
    end comes only behind the next request, so every read is cut short in
    the same way.
    """

    def req_all_open_orders(self):
        self.calls.append(("req_all_open_orders",))
        self.callbacks.open_order_end()
        self._send_open_orders(self.callbacks, self.open_orders)


class OpenOrderLists:
    """The orders IBKR's open-order list shows in these tests, and what a whole read of it holds."""

    def working(self):
        # One order of this engine's, one placed by hand (no order ID), one of another client's.
        return [
            (7, contract(), order(order_ref="tag-1"), STATE),
            (0, contract(), order(order_ref="", client_id=0, perm_id=9101), STATE),
            (5, contract(), order(order_ref="", client_id=12, perm_id=9102), STATE),
        ]

    def assert_whole(self, broker):
        self.assertEqual(sorted(o.perm_id for o in broker.open_orders), [9001, 9101, 9102])
        match = match_on_reconnect({"tag-1"}, broker, 11)
        self.assertEqual(match.missing_at_broker, ())
        self.assertEqual(sorted(match.matched), ["tag-1"])


class WholeOpenOrderListTests(OpenOrderLists, unittest.TestCase):
    """IBKR's open-order list and its end carry no request ID; a read ends only on its own request's end."""

    def test_the_end_gateway_volunteers_as_the_session_starts_does_not_end_the_read(self):
        h = Harness()
        h.fake.open_orders = self.working()
        h.fake.volunteer_open_orders = True
        h.fake.open_order_batch = 1
        h.conn.connect()
        self.assert_whole(collect_broker_orders(h.conn))

    def test_a_list_in_several_batches_is_read_to_its_end_behind_a_stray_end(self):
        h = Harness()
        h.conn.connect()
        h.fake.callbacks.open_order_end()
        h.fake.open_orders = self.working()
        h.fake.open_order_batch = 2
        self.assert_whole(collect_broker_orders(h.conn))

    def test_an_end_nothing_asked_for_between_reads_ends_no_later_read(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_orders = self.working()
        self.assert_whole(collect_broker_orders(h.conn))
        h.fake.callbacks.open_order_end()
        h.fake.open_order_batch = 1
        self.assert_whole(collect_broker_orders(h.conn))

    def test_the_late_end_of_a_read_that_gave_up_ends_that_read_not_the_next(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_orders = self.working()
        h.fake.end_open_orders = False
        with self.assertRaises(BrokerOrdersIncomplete) as caught:
            collect_broker_orders(h.conn)
        self.assertEqual(caught.exception.missing, ("open-orders",))
        # The abandoned list's end arrives late, on the same link.
        h.fake.callbacks.open_order_end()
        h.fake.end_open_orders = True
        h.fake.open_order_batch = 1
        self.assert_whole(collect_broker_orders(h.conn))

    def test_an_order_reported_before_the_list_was_asked_for_is_not_read_as_part_of_it(self):
        h = Harness()
        h.conn.connect()
        # Shown working earlier, and ended since: IBKR's list no longer has it.
        h.fake.callbacks.open_order(8, contract(), order(order_ref="tag-0", perm_id=9008), STATE)
        h.fake.open_orders = self.working()
        self.assert_whole(collect_broker_orders(h.conn))

    def test_a_list_whose_end_never_comes_is_incomplete(self):
        h = Harness()
        h.conn.connect()
        h.fake.callbacks.open_order_end()
        h.fake.open_orders = self.working()
        h.fake.end_open_orders = False
        h.fake.open_order_batch = 1
        with self.assertRaises(BrokerOrdersIncomplete) as caught:
            collect_broker_orders(h.conn)
        self.assertEqual(caught.exception.missing, ("open-orders",))


    def test_connect_takes_the_volunteered_rows_until_gateway_stops_sending_them(self):
        # No end comes after the volunteered rows: connect waits only until
        # Gateway has sent none for a while, and the first list is asked
        # behind every row it volunteered.
        h = Harness()
        h.fake.open_orders = self.working()
        h.fake.volunteer_open_orders = True
        h.fake.volunteer_end = False
        h.conn.connect()
        self.assertTrue(h.conn.connected)
        self.assertEqual(len(h.fake._later), 0, "every volunteered row was taken before connect returned")
        h.fake.open_order_batch = 1
        self.assert_whole(collect_broker_orders(h.conn))

    def test_connect_stops_waiting_for_the_volunteered_end_after_ten_seconds(self):
        h = Harness()
        h.fake.open_orders = [(n, contract(), order(order_ref="tag-{}".format(n), perm_id=9000 + n), STATE)
                              for n in range(1, 11)]
        h.fake.volunteer_open_orders = True

        def three_seconds():
            h.clock.now += 3.0
        h.fake.later_hook = three_seconds
        started = h.clock.now
        h.conn.connect()
        self.assertTrue(h.conn.connected)
        self.assertGreaterEqual(h.clock.now - started, 10.0)
        self.assertLess(h.clock.now - started, 13.0)
        self.assertTrue(h.fake._later, "connect stopped waiting with volunteered rows still to come")

    def test_delayed_rows_of_an_abandoned_list_are_not_read_as_the_next_lists(self):
        # The first list's answer arrives only after its read gave up: an
        # order it shows (cancelled since) is no part of the second list.
        h = Harness()
        h.conn.connect()
        h.fake.open_orders = [(8, contract(), order(order_ref="tag-0", perm_id=9008), STATE)]
        h.fake.hold_open_orders = True
        with self.assertRaises(BrokerOrdersIncomplete):
            collect_broker_orders(h.conn)
        h.fake.hold_open_orders = False
        h.fake.release_held()
        h.fake.open_orders = []
        self.assertEqual(collect_broker_orders(h.conn).open_orders, ())
        self.assertEqual(len(h.fake.called("req_all_open_orders")), 2)

    def test_open_orders_still_arriving_at_ten_seconds_drop_the_link_however_short_the_last_gap(self):
        # A stray end every 1.5 seconds for 9 seconds: at 10 seconds the
        # link has been silent for 1 second, not the 2 a quiet link needs.
        h = Harness(request_timeout=5.0)
        h.fake.volunteer_open_orders = True
        h.conn.connect()
        start = h.clock.now
        strays = [start + 1.5 * n for n in range(1, 7)]
        inbox = h.conn.inbox
        waiting = inbox.get

        def get(timeout):
            if not inbox._queue.empty():
                return waiting(0)
            if strays and strays[0] <= h.clock.now + timeout:
                h.clock.now = max(h.clock.now, strays.pop(0))
                inbox.open_order_end()
                return waiting(0)
            h.clock.now += timeout
            return None
        inbox.get = get
        with self.assertRaises(NotConnected):
            h.conn.resync_open_orders()
        self.assertFalse(h.conn.connected)
        self.assertEqual(h.statuses[-1].reason, "open-orders-never-quiet")
        self.assertLessEqual(h.clock.now - start, 10.0 + 1e-9)

    def test_the_relays_read_after_an_empty_list_that_ended_cleanly_does_not_wait_for_quiet(self):
        # No open order at IBKR: every list ends before any row. With no
        # stray since, the link is level and the next read is asked at once.
        h = Harness()
        h.fake.volunteer_open_orders = True
        h.conn.connect()
        self.assertEqual(collect_broker_orders(h.conn).open_orders, ())
        quiet_pumps = []
        resync = h.conn.resync_open_orders
        h.conn.resync_open_orders = lambda: (quiet_pumps.append(True), resync())[1]
        self.assertEqual(collect_broker_orders(h.conn).open_orders, ())
        self.assertEqual(quiet_pumps, [], "the read waited for a quiet link it already had")
        # A stray since the last list still makes the next read wait.
        h.fake.callbacks.open_order_end()
        h.conn.pump(0)
        collect_broker_orders(h.conn)
        self.assertEqual(quiet_pumps, [True])

    def test_a_stray_row_with_no_list_outstanding_makes_the_relays_next_read_wait_for_quiet(self):
        # A row taken with no list outstanding is a stray as an end is: the
        # next single read pumps the link quiet before it asks.
        h = Harness()
        h.fake.volunteer_open_orders = True
        h.conn.connect()
        collect_broker_orders(h.conn)
        quiet_pumps = []
        resync = h.conn.resync_open_orders
        h.conn.resync_open_orders = lambda: (quiet_pumps.append(True), resync())[1]
        row = self.working()[0]
        h.fake.callbacks.open_order(*row)
        h.conn.pump(0)
        collect_broker_orders(h.conn)
        self.assertEqual(quiet_pumps, [True], "the read after a stray row was asked without the quiet pump")

    def test_a_list_whose_end_never_comes_drops_the_link_before_another_is_asked(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_orders = self.working()
        h.fake.hold_open_orders = True
        with self.assertRaises(BrokerOrdersIncomplete):
            collect_broker_orders(h.conn)
        with self.assertRaises(NotConnected):
            collect_broker_orders(h.conn)
        self.assertEqual(len(h.fake.called("req_all_open_orders")), 1, "never two lists outstanding")
        self.assertFalse(h.conn.connected)
        self.assertEqual(h.statuses[-1].reason, "open-order-list-unended")


class SettledOpenOrderListTests(OpenOrderLists, unittest.TestCase):
    """A start's or reconnect's read of IBKR's open orders stands only once two reads in a row agree."""

    def test_a_volunteered_end_after_the_first_request_never_passes_a_short_list_as_whole(self):
        h = Harness()
        h.fake.open_orders = self.working()
        h.fake.volunteer_open_orders = True
        h.fake.volunteer_after_request = True
        h.conn.connect()
        self.assert_whole(collect_settled_broker_orders(h.conn))

    def test_two_reads_that_disagree_are_read_again_until_two_agree(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_order_answers = [[], self.working(), self.working()]
        self.assert_whole(collect_settled_broker_orders(h.conn))
        self.assertEqual(len(h.fake.called("req_all_open_orders")), 3)

    def test_an_order_whose_state_changed_between_reads_is_read_again(self):
        h = Harness()
        h.conn.connect()
        pending = [(7, contract(), order(order_ref="tag-1"), SimpleNamespace(status="PreSubmitted"))]
        h.fake.open_order_answers = [pending, self.working()[:1], self.working()[:1]]
        broker = collect_settled_broker_orders(h.conn)
        self.assertEqual([o.ibkr_status for o in broker.open_orders], ["Submitted"])
        self.assertEqual(len(h.fake.called("req_all_open_orders")), 3)

    def test_two_reads_cut_short_the_same_way_never_settle(self):
        h = Harness()
        h.fake = EndsEachListOnAnotherEnd()
        h.conn.api = h.fake
        h.fake.open_orders = self.working()
        h.conn.connect()
        with self.assertRaises(OpenOrdersUnsettled):
            collect_settled_broker_orders(h.conn)
        self.assertEqual(len(h.fake.called("req_all_open_orders")), 4)

    def test_a_link_one_list_behind_is_resynced_and_the_next_read_is_current(self):
        # Gateway's unasked end lands inside the first list asked for; that
        # list's own rows and end then arrive behind the next request. Each
        # request's answer differs, so a read one list behind shows the
        # previous request's answer, not its own.
        h = Harness()
        h.fake.open_orders = self.working()
        h.fake.volunteer_open_orders = True
        h.fake.volunteer_after_request = True
        h.fake.open_order_batch = 1
        h.fake.open_order_answers = [self.working()[:1], self.working(), self.working()]
        h.conn.connect()
        self.assert_whole(collect_settled_broker_orders(h.conn))
        self.assertEqual(len(h.fake.called("req_all_open_orders")), 3)

    def test_three_disagreements_in_a_row_leave_the_list_unsettled(self):
        h = Harness()
        h.conn.connect()
        h.fake.open_order_answers = [[], self.working(), [], self.working(), []]
        with self.assertRaises(OpenOrdersUnsettled):
            collect_settled_broker_orders(h.conn)
        self.assertEqual(len(h.fake.called("req_all_open_orders")), 4)


if __name__ == "__main__":
    unittest.main()


class SnapshotListTests(unittest.TestCase):
    """collect_broker_orders(for_snapshot=True): one list showing an order both working and finished, by its
    openOrder rows or its orderStatus callbacks, is no reading (ADR 0019, one cutoff); other reads keep the last."""

    def harness(self, rows, statuses=(), status_first=False, end_executions=True):
        class Fake(FakeTWS):
            def _send_open_orders(self, callbacks, batch):
                for order_id, con, ord_, state in batch:
                    if status_first and order_id in self.order_statuses:
                        callbacks.order_status(*self.order_statuses[order_id])
                    callbacks.open_order(order_id, con, ord_, state)
                    if not status_first and order_id in self.order_statuses:
                        callbacks.order_status(*self.order_statuses[order_id])

        h = Harness()
        h.fake.__class__ = Fake
        h.conn.connect()
        h.fake.open_orders = [(order_id, contract(), row, SimpleNamespace(status=s)) for order_id, row, s in rows]
        for order_id, s, perm_id, client_id in statuses:
            h.fake.order_statuses[order_id] = (order_id, s, Decimal(0), Decimal(10), 0.0, perm_id, 0, 0.0,
                                               client_id, "", 0.0)
        h.fake.end_executions = end_executions
        return h

    def test_open_order_rows_on_both_sides_of_finished_raise(self):
        api = order(client_id=12, order_ref="")
        manual = order(client_id=0, order_ref="", perm_id=5005)
        cases = {
            "Cancelled then Submitted": [(7, api, "Cancelled"), (7, api, "Submitted")],
            "Submitted then Filled": [(7, api, "Submitted"), (7, api, "Filled")],
            "Submitted then ApiCancelled": [(7, api, "Submitted"), (7, api, "ApiCancelled")],
            "Submitted, Cancelled, Submitted": [(7, api, "Submitted"), (7, api, "Cancelled"), (7, api, "Submitted")],
            "a perm-keyed manual order": [(0, manual, "Submitted"), (0, manual, "Cancelled")],
        }
        for name, rows in cases.items():
            for ended in (True, False):
                with self.subTest(case=name, executions_ended=ended):
                    h = self.harness(rows, end_executions=ended)
                    with self.assertRaises(OpenOrdersUnsettled):
                        collect_broker_orders(h.conn, for_snapshot=True)

    def test_an_order_status_on_the_other_side_of_finished_raises(self):
        sell = order(client_id=12, action="SELL", order_ref="")
        for first in (False, True):
            for row_status, said in (("Cancelled", "Submitted"), ("Submitted", "Cancelled"), ("PreSubmitted", "Filled")):
                for ended in (True, False):
                    with self.subTest(status_first=first, row=row_status, status=said, executions_ended=ended):
                        h = self.harness([(7, sell, row_status)], [(7, said, 9001, 12)], status_first=first,
                                         end_executions=ended)
                        with self.assertRaises(OpenOrdersUnsettled) as caught:
                            collect_broker_orders(h.conn, for_snapshot=True)
                        self.assertIn("order:12:7", str(caught.exception))

    def test_an_agreeing_status_or_one_no_row_of_this_account_names_is_no_conflict(self):
        sell = order(client_id=12, action="SELL", order_ref="")
        h = self.harness([(7, sell, "Submitted")], [(7, "Submitted", 9001, 12)])
        self.assertEqual([r.broker_order_id for r in collect_broker_orders(h.conn, for_snapshot=True).open_orders], [7])
        other = order(client_id=12, action="SELL", order_ref="", account=OTHER_ACCOUNT, perm_id=9002)
        h = self.harness([(8, other, "Cancelled")], [(8, "Submitted", 9002, 12)])
        self.assertEqual(collect_broker_orders(h.conn, for_snapshot=True).open_orders, ())

    def test_other_reads_keep_the_last_row_and_never_raise(self):
        api = order(client_id=12, order_ref="")
        h = self.harness([(7, api, "Submitted"), (7, api, "Cancelled")], [(7, "Submitted", 9001, 12)])
        record, = collect_broker_orders(h.conn).open_orders
        self.assertEqual(record.ibkr_status, "Cancelled")

    def test_a_working_status_for_an_order_no_row_named_raises(self):
        other = order(client_id=12, order_ref="", account=OTHER_ACCOUNT, perm_id=9002)
        h = self.harness([(8, other, "Submitted")])
        h.fake.order_statuses[8] = (9, "Submitted", Decimal(0), Decimal(10), 0.0, 9009, 0, 0.0, 12, "", 0.0)
        with self.assertRaises(OpenOrdersUnsettled) as caught:
            collect_broker_orders(h.conn, for_snapshot=True)
        self.assertIn("order:12:9", str(caught.exception))
        h = self.harness([(8, other, "Submitted")])
        h.fake.order_statuses[8] = (9, "Filled", Decimal(10), Decimal(0), 0.0, 9009, 0, 0.0, 12, "", 0.0)
        self.assertEqual(collect_broker_orders(h.conn, for_snapshot=True).open_orders, ())
