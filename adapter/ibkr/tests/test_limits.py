"""The adapter's own check of the hard limits before an order reaches IBKR (ADR 0026 point 3).

The engine checks every limit first; this second check fires only on a
defect in the order path. A refusal is a limits.LimitRefused, an
UnsendableOrder, so the relay stops at that order, records it with the
limit's name and never hands it over (ADR 0026 point 3, "how the adapter's
check is built"). Every figure here is synthetic.
"""
import sys
import unittest
from datetime import datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import limits
from limits import Account, LimitRefused, Limits, Order, check
from relay import CommittedInput
from sender import UnsendableOrder

NOW = datetime(2030, 1, 7, 15, 0, tzinfo=timezone.utc)


def margin_limits(**kw):
    values = dict(max_exposure=1.5, max_orders_per_decision=4, max_order_fraction=1.5,
                  price_band=0.01, max_snapshot_age=timedelta(minutes=30), cash_account=False,
                  max_fees_per_order=0.0)
    values.update(kw)
    return Limits(**values)


def ira_limits(**kw):
    values = dict(max_exposure=1.0, max_orders_per_decision=4, max_order_fraction=0.10,
                  price_band=0.01, max_snapshot_age=timedelta(minutes=30), cash_account=True,
                  max_fees_per_order=1.0)
    values.update(kw)
    return Limits(**values)


def account(**kw):
    values = dict(net_liquidation=10000.0, cash=10000.0, holdings={}, marks={"AAA": 100.0},
                  as_of=NOW - timedelta(minutes=5))
    values.update(kw)
    return Account(**values)


def buy(quantity, price=100.0, **kw):
    values = dict(client_order_id="d1-AAA-buy", tag="d1", instrument_id="AAA", side="buy",
                  quantity=Decimal(quantity), limit_price=price * 1.01, reference_price=price,
                  risk_reducing=False)
    values.update(kw)
    return Order(**values)


def sell(quantity, price=100.0, **kw):
    values = dict(client_order_id="d1-AAA-sell", tag="d1", instrument_id="AAA", side="sell",
                  quantity=Decimal(quantity), limit_price=price * 0.99, reference_price=price,
                  risk_reducing=True)
    values.update(kw)
    return Order(**values)


class RefusalShape(unittest.TestCase):
    def test_a_refusal_is_unsendable_and_names_its_limit(self):
        with self.assertRaises(LimitRefused) as refused:
            check(buy(5, price=110.0), margin_limits(), account(), orders_in_decision=1, now=NOW)
        self.assertIsInstance(refused.exception, UnsendableOrder)
        self.assertEqual(refused.exception.limit, "price-band")
        self.assertTrue(str(refused.exception).startswith("adapter-limit:price-band"))


class OrderSize(unittest.TestCase):
    def test_just_inside_passes_and_just_outside_is_refused(self):
        lim = ira_limits(max_order_fraction=0.10)
        check(buy(10), lim, account(), orders_in_decision=1, now=NOW)  # 1000 / 10000 = 0.10
        with self.assertRaises(LimitRefused) as refused:
            check(buy(11), lim, account(), orders_in_decision=1, now=NOW)
        self.assertEqual(refused.exception.limit, "max-order-fraction")

    def test_a_risk_reducing_sell_is_still_bounded_by_size(self):
        with self.assertRaises(LimitRefused) as refused:
            check(sell(11), ira_limits(max_order_fraction=0.10),
                  account(holdings={"AAA": Decimal(20)}), orders_in_decision=1, now=NOW)
        self.assertEqual(refused.exception.limit, "max-order-fraction")


class PriceBand(unittest.TestCase):
    def test_reference_within_the_band_of_the_mark(self):
        check(buy(5, price=101.0), margin_limits(), account(), orders_in_decision=1, now=NOW)
        check(buy(5, price=99.0), margin_limits(), account(), orders_in_decision=1, now=NOW)
        for price in (101.02, 98.98):
            with self.subTest(price=price), self.assertRaises(LimitRefused) as refused:
                check(buy(5, price=price), margin_limits(), account(), orders_in_decision=1, now=NOW)
            self.assertEqual(refused.exception.limit, "price-band")

    def test_no_usable_mark_refuses_a_buy_but_exempts_a_risk_reducing_sell(self):
        held = {"AAA": Decimal(5)}
        stale = NOW - timedelta(minutes=31)
        for acct in (account(marks={}, holdings=held), account(as_of=stale, holdings=held)):
            with self.subTest(acct=acct):
                with self.assertRaises(LimitRefused) as refused:
                    check(buy(5), margin_limits(), acct, orders_in_decision=1, now=NOW)
                self.assertIn(refused.exception.limit, ("mark-unavailable", "net-liquidation-unavailable"))
        check(sell(5, price=150.0), margin_limits(), account(marks={}, holdings=held),
              orders_in_decision=1, now=NOW)


class NetLiquidation(unittest.TestCase):
    def test_no_or_stale_v_refuses_a_buy_but_not_a_risk_reducing_sell(self):
        held = {"AAA": Decimal(5)}
        for acct in (account(net_liquidation=None, holdings=held),
                     account(as_of=NOW - timedelta(minutes=31), holdings=held)):
            with self.subTest(acct=acct), self.assertRaises(LimitRefused) as refused:
                check(buy(5), margin_limits(), acct, orders_in_decision=1, now=NOW)
            self.assertEqual(refused.exception.limit, "net-liquidation-unavailable")
            check(sell(5), margin_limits(), acct, orders_in_decision=1, now=NOW)


class OrdersPerDecision(unittest.TestCase):
    def test_over_n_refuses_the_decisions_buys_only(self):
        lim = margin_limits(max_orders_per_decision=4)
        check(buy(5), lim, account(), orders_in_decision=4, now=NOW)
        with self.assertRaises(LimitRefused) as refused:
            check(buy(5), lim, account(), orders_in_decision=5, now=NOW)
        self.assertEqual(refused.exception.limit, "max-orders-per-decision")
        check(sell(5), lim, account(holdings={"AAA": Decimal(5)}), orders_in_decision=5, now=NOW)

    def test_counting_groups_by_tag_and_skips_risk_reducing_orders(self):
        held = {"AAA": Decimal(5)}
        orders = [buy(1, tag="d1", client_order_id="a"), buy(1, tag="d1", client_order_id="b"),
                  buy(1, tag="d2", client_order_id="c"), sell(5, tag="d1", client_order_id="d")]
        counts = limits.orders_per_decision(orders, account(holdings=held))
        self.assertEqual(counts, {"d1": 2, "d2": 1})


class RiskReducing(unittest.TestCase):
    def test_classification(self):
        acct = account(holdings={"AAA": Decimal(5)})
        self.assertTrue(limits.is_risk_reducing(sell(5), acct))
        self.assertFalse(limits.is_risk_reducing(sell(6, risk_reducing=False), acct))
        self.assertFalse(limits.is_risk_reducing(buy(1), acct))

    def test_a_flag_that_disagrees_with_the_adapters_classification_is_refused(self):
        acct = account(holdings={"AAA": Decimal(5)})
        for order in (sell(6), buy(1, risk_reducing=True), sell(5, risk_reducing=False)):
            with self.subTest(order=order), self.assertRaises(LimitRefused) as refused:
                check(order, margin_limits(), acct, orders_in_decision=1, now=NOW)
            self.assertEqual(refused.exception.limit, "risk-reducing-flag")


class Exposure(unittest.TestCase):
    def test_joint_150_percent_for_an_increasing_order(self):
        acct = account(holdings={"AAA": Decimal(100)})  # 10000 held on V 10000
        check(buy(50), margin_limits(max_order_fraction=1.5), acct, orders_in_decision=1, now=NOW)
        with self.assertRaises(LimitRefused) as refused:
            check(buy(51), margin_limits(max_order_fraction=1.5), acct, orders_in_decision=1, now=NOW)
        self.assertEqual(refused.exception.limit, "max-exposure")

    def test_a_sell_is_never_refused_by_exposure(self):
        acct = account(holdings={"AAA": Decimal(160)})  # 160% held
        check(sell(5), margin_limits(), acct, orders_in_decision=1, now=NOW)

    def test_ira_100_percent(self):
        acct = account(holdings={"AAA": Decimal(95)}, cash=10000.0)
        check(buy(5), ira_limits(), acct, orders_in_decision=1, now=NOW)
        with self.assertRaises(LimitRefused) as refused:
            check(buy(6), ira_limits(), acct, orders_in_decision=1, now=NOW)
        self.assertEqual(refused.exception.limit, "max-exposure")

    def test_ira_buy_cost_within_cash(self):
        # cost 5 x 101 + fees 1 = 506
        check(buy(5), ira_limits(), account(cash=506.0), orders_in_decision=1, now=NOW)
        with self.assertRaises(LimitRefused) as refused:
            check(buy(5), ira_limits(), account(cash=505.99), orders_in_decision=1, now=NOW)
        self.assertEqual(refused.exception.limit, "cash")
        with self.assertRaises(LimitRefused) as refused:
            check(buy(5), ira_limits(), account(cash=None), orders_in_decision=1, now=NOW)
        self.assertEqual(refused.exception.limit, "cash")


def release(cid, tag="d1", instrument="AAA", side="buy", quantity=5, reference=100.0, reducing=False, scale=0):
    figures = {"reference_price": reference, "net_liquidation": 10000.0}
    if reducing:
        figures["risk_reducing"] = True
    payload = {"account_id": "paper-acct", "tag": tag, "client_order_id": cid, "instrument_id": instrument,
               "side": side, "quantity": quantity, "limit_price": reference * 1.01, "mode": "paper", "send": True,
               "figures": figures}
    if scale:
        payload["quantity_scale"] = scale
    return payload


def snapshot_input(seq, as_of, net=10000.0, positions=(), settled=None, total=None, scale=0):
    payload = {"account_id": "paper-acct", "as_of": as_of, "net_liquidation": net, "currency": "USD",
               "positions": [{"instrument_id": i, "quantity": q} for i, q in positions]}
    if scale:
        payload["quantity_scale"] = scale
    if settled is not None:
        payload["settled_cash"] = settled
    if total is not None:
        payload["total_cash"] = total
    return CommittedInput("in:%d" % seq, "account.snapshot", 4, seq, payload)


def mark_input(seq, instrument, price, as_of, broker_last=None):
    payload = {"instrument_id": instrument, "as_of": as_of, "price": price, "source": "ibkr"}
    if broker_last is not None:
        payload["broker_last"], payload["broker_last_set"] = broker_last, True
    return CommittedInput("in:%d" % seq, "market.mark.recorded", 2, seq, payload)


AT = "2030-01-07T14:55:00Z"


class FromTheEngineLog(unittest.TestCase):
    def test_a_release_becomes_an_order_in_shares(self):
        order = limits.order_from_release(release("c1", quantity=12345, scale=10000, reference=50.0))
        self.assertEqual((order.quantity, order.reference_price, order.risk_reducing, order.tag),
                         (Decimal("1.2345"), 50.0, False, "d1"))

    def test_the_latest_snapshot_and_marks_make_the_account(self):
        inputs = [snapshot_input(1, "2030-01-06T21:00:00Z", net=1.0),
                  snapshot_input(2, AT, net=10000.0, positions=[("AAA", 3)], settled=900.0, total=950.0),
                  mark_input(3, "AAA", 99.0, AT), mark_input(4, "AAA", 100.0, AT, broker_last=100.5)]
        settled = limits.account_from_inputs(inputs, "settled-cash")
        self.assertEqual((settled.net_liquidation, settled.cash, dict(settled.holdings), dict(settled.marks)),
                         (10000.0, 900.0, {"AAA": Decimal(3)}, {"AAA": 100.5}))
        self.assertEqual(settled.as_of, datetime(2030, 1, 7, 14, 55, tzinfo=timezone.utc))
        self.assertEqual(limits.account_from_inputs(inputs, "total-cash").cash, 950.0)
        self.assertIsNone(limits.account_from_inputs(inputs, "").cash)

    def test_a_mark_older_than_the_snapshot_age_is_not_used(self):
        inputs = [snapshot_input(1, AT), mark_input(2, "AAA", 100.0, "2030-01-07T14:00:00Z")]
        acct = limits.account_from_inputs(inputs, "", now=NOW, max_age=timedelta(minutes=30))
        self.assertEqual(dict(acct.marks), {})

    def test_no_snapshot_gives_no_v(self):
        acct = limits.account_from_inputs([], "")
        self.assertIsNone(acct.net_liquidation)
        self.assertIsNone(acct.as_of)


class LimitCheck(unittest.TestCase):
    def test_counts_the_replys_releases_by_decision_and_refuses_over_n(self):
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT),
                  mark_input(3, "BBB", 100.0, AT)]
        checker = limits.LimitCheck(lambda: margin_limits(max_orders_per_decision=1), lambda: inputs, lambda: NOW)
        releases = [release("c1", instrument="BBB"), release("c2", instrument="BBB"),
                    release("c3", side="sell", quantity=5, reducing=True)]
        with self.assertRaises(LimitRefused) as refused:
            checker(releases[0], releases)
        self.assertEqual(refused.exception.limit, "max-orders-per-decision")
        checker(releases[2], releases)
        checker(releases[0], releases[:1])

    def test_a_configuration_that_could_not_be_used_refuses_every_order(self):
        from engine_config import ConfigurationRefused

        def refused_load():
            raise ConfigurationRefused("the hash differs")

        for load in (refused_load, None):
            checker = limits.LimitCheck(load, lambda: [], lambda: NOW)
            with self.subTest(load=load), self.assertRaises(LimitRefused) as refused:
                checker(release("c1"), [release("c1")])
            self.assertEqual(refused.exception.limit, "configuration")
        checker = limits.LimitCheck(refused_load, lambda: [], lambda: NOW)
        with self.assertRaisesRegex(LimitRefused, "the hash differs"):
            checker(release("c1"), [release("c1")])


if __name__ == "__main__":
    unittest.main()
