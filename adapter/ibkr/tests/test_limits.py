"""The adapter's own check of the hard limits before an order reaches IBKR (ADR 0026 point 3).

The engine checks every limit first; this second check fires only on a
defect in the order path. A refusal is a limits.LimitRefused, an
UnsendableOrder, so the relay stops at that order, records it with the
limit's name and never hands it over (ADR 0026 point 3, "how the adapter's
check is built"). Every figure here is synthetic.
"""
import hashlib
import json
import math
import sys
import unittest
from dataclasses import replace
from datetime import datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import limits
from limits import Account, ConfigurationUnusable, LimitRefused, Limits, Order, check
from relay import CommittedInput, EngineLog, ReleasedOutput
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
    values = dict(net_liquidation=10000.0, cash=10000.0, holdings={}, marks={"AAA": 100.0}, closes={},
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
            check(buy(5, price=110.0), margin_limits(), account(), orders_in_decision=1, at=NOW)
        self.assertIsInstance(refused.exception, UnsendableOrder)
        self.assertEqual(refused.exception.limit, "price-band")
        self.assertTrue(str(refused.exception).startswith("adapter-limit:price-band"))


class OrderSize(unittest.TestCase):
    def test_just_inside_passes_and_just_outside_is_refused(self):
        lim = ira_limits(max_order_fraction=0.10)
        check(buy(10), lim, account(), orders_in_decision=1, at=NOW)  # 1000 / 10000 = 0.10
        with self.assertRaises(LimitRefused) as refused:
            check(buy(11), lim, account(), orders_in_decision=1, at=NOW)
        self.assertEqual(refused.exception.limit, "max-order-fraction")

    def test_a_risk_reducing_sell_is_exempt_from_size(self):
        # ADR 0026 point 3: risk-reducing orders are exempt from the order
        # count, order size and price band, so a whole-holding exit far above
        # the size limit still goes.
        check(sell(100), ira_limits(max_order_fraction=0.10),
              account(holdings={"AAA": Decimal(100)}), orders_in_decision=1, at=NOW)


class PriceBand(unittest.TestCase):
    def test_reference_within_the_band_of_the_mark(self):
        check(buy(5, price=101.0), margin_limits(), account(), orders_in_decision=1, at=NOW)
        check(buy(5, price=99.0), margin_limits(), account(), orders_in_decision=1, at=NOW)
        for price in (101.02, 98.98):
            with self.subTest(price=price), self.assertRaises(LimitRefused) as refused:
                check(buy(5, price=price), margin_limits(), account(), orders_in_decision=1, at=NOW)
            self.assertEqual(refused.exception.limit, "price-band")

    def test_no_usable_mark_refuses_a_buy_but_exempts_a_risk_reducing_sell(self):
        held = {"AAA": Decimal(5)}
        stale = NOW - timedelta(minutes=31)
        for acct in (account(marks={}, holdings=held), account(as_of=stale, holdings=held)):
            with self.subTest(acct=acct):
                with self.assertRaises(LimitRefused) as refused:
                    check(buy(5), margin_limits(), acct, orders_in_decision=1, at=NOW)
                self.assertIn(refused.exception.limit, ("mark-unavailable", "net-liquidation-unavailable"))
        check(sell(5, price=150.0), margin_limits(), account(marks={}, holdings=held),
              orders_in_decision=1, at=NOW)


class NetLiquidation(unittest.TestCase):
    def test_no_or_stale_v_refuses_a_buy_but_not_a_risk_reducing_sell(self):
        held = {"AAA": Decimal(5)}
        for acct in (account(net_liquidation=None, holdings=held),
                     account(as_of=NOW - timedelta(minutes=31), holdings=held)):
            with self.subTest(acct=acct), self.assertRaises(LimitRefused) as refused:
                check(buy(5), margin_limits(), acct, orders_in_decision=1, at=NOW)
            self.assertEqual(refused.exception.limit, "net-liquidation-unavailable")
            check(sell(5), margin_limits(), acct, orders_in_decision=1, at=NOW)


class OrdersPerDecision(unittest.TestCase):
    def test_over_n_refuses_the_decisions_buys_only(self):
        lim = margin_limits(max_orders_per_decision=4)
        check(buy(5), lim, account(), orders_in_decision=4, at=NOW)
        with self.assertRaises(LimitRefused) as refused:
            check(buy(5), lim, account(), orders_in_decision=5, at=NOW)
        self.assertEqual(refused.exception.limit, "max-orders-per-decision")
        check(sell(5), lim, account(holdings={"AAA": Decimal(5)}), orders_in_decision=5, at=NOW)
        # A sell the release calls increasing is counted but never refused by
        # the count: the engine's count refuses the plan's buys only.
        check(sell(5, risk_reducing=False), lim, account(holdings={"AAA": Decimal(5)}), orders_in_decision=5, at=NOW)

    def test_counting_groups_by_tag_and_skips_risk_reducing_orders(self):
        held = {"AAA": Decimal(5)}
        orders = [buy(1, tag="d1", client_order_id="a"), buy(1, tag="d1", client_order_id="b"),
                  buy(1, tag="d2", client_order_id="c"), sell(5, tag="d1", client_order_id="d")]
        counts = limits.orders_per_decision(orders, account(holdings=held))
        self.assertEqual(counts, {"d1": 2, "d2": 1})

    def test_a_sell_the_release_calls_increasing_is_counted(self):
        # The engine counted it as not risk-reducing; the stricter count stands.
        held = {"AAA": Decimal(5)}
        orders = [buy(1, client_order_id="a"), sell(5, client_order_id="d", risk_reducing=False)]
        self.assertEqual(limits.orders_per_decision(orders, account(holdings=held)), {"d1": 2})


class RiskReducing(unittest.TestCase):
    def test_classification(self):
        acct = account(holdings={"AAA": Decimal(5)})
        self.assertTrue(limits.is_risk_reducing(sell(5), acct))
        self.assertFalse(limits.is_risk_reducing(sell(6, risk_reducing=False), acct))
        self.assertFalse(limits.is_risk_reducing(buy(1), acct))

    def test_a_release_that_says_risk_reducing_when_the_adapter_disagrees_is_refused(self):
        acct = account(holdings={"AAA": Decimal(5)})
        for order in (sell(6), buy(1, risk_reducing=True)):
            with self.subTest(order=order), self.assertRaises(LimitRefused) as refused:
                check(order, margin_limits(), acct, orders_in_decision=1, at=NOW)
            self.assertEqual(refused.exception.limit, "risk-reducing-flag")

    def test_a_release_that_says_increasing_gets_the_increasing_checks_not_a_refusal(self):
        # The engine judges risk-reducing against the broker holding net of
        # working sells, so it may call a sell increasing that the snapshot
        # alone would call reducing: the stricter checks apply, no refusal
        # for the mismatch itself.
        acct = account(holdings={"AAA": Decimal(5)})
        check(sell(5, risk_reducing=False), margin_limits(), acct, orders_in_decision=1, at=NOW)
        with self.assertRaises(LimitRefused) as refused:
            check(sell(5, price=150.0, risk_reducing=False), margin_limits(), acct, orders_in_decision=1, at=NOW)
        self.assertEqual(refused.exception.limit, "price-band")
        with self.assertRaises(LimitRefused) as refused:
            check(sell(5, risk_reducing=False), margin_limits(), account(holdings={"AAA": Decimal(5)}, marks={}),
                  orders_in_decision=1, at=NOW)
        self.assertEqual(refused.exception.limit, "mark-unavailable")


class Exposure(unittest.TestCase):
    def test_joint_150_percent_for_an_increasing_order(self):
        acct = account(holdings={"AAA": Decimal(100)})  # 10000 held on V 10000
        check(buy(50), margin_limits(max_order_fraction=1.5), acct, orders_in_decision=1, at=NOW)
        with self.assertRaises(LimitRefused) as refused:
            check(buy(51), margin_limits(max_order_fraction=1.5), acct, orders_in_decision=1, at=NOW)
        self.assertEqual(refused.exception.limit, "max-exposure")

    def test_a_boost_buy_the_engine_passed_at_147_percent_passes_on_the_same_snapshot(self):
        # The engine values the account from the snapshot it decided on: V
        # and the held shares at the reference price. 140 held + 7 bought at
        # 100 on V 10000 is 147% against the 150% cap.
        inputs = [snapshot_input(1, AT, net=10000.0, positions=[("AAA", 140)]), mark_input(2, "AAA", 100.0, AT)]
        checker = limit_check(margin_limits(), inputs)
        order = release("c1", quantity=7, reference=100.0)
        checker(order, [order], trigger(3, TRIGGER_AT))
        over = release("c2", quantity=11, reference=100.0)
        with self.assertRaises(LimitRefused) as refused:
            checker(over, [over], trigger(3, TRIGGER_AT))
        self.assertEqual(refused.exception.limit, "max-exposure")

    def test_a_holding_of_zero_needs_no_mark(self):
        # As the engine's valuation, a zero holding adds nothing and is not unvalued.
        check(buy(5), margin_limits(), account(holdings={"BBB": Decimal(0)}), orders_in_decision=1, at=NOW)

    def test_a_sell_is_never_refused_by_exposure(self):
        acct = account(holdings={"AAA": Decimal(160)})  # 160% held
        check(sell(5), margin_limits(), acct, orders_in_decision=1, at=NOW)

    def test_ira_100_percent(self):
        acct = account(holdings={"AAA": Decimal(95)}, cash=10000.0)
        check(buy(5), ira_limits(), acct, orders_in_decision=1, at=NOW)
        with self.assertRaises(LimitRefused) as refused:
            check(buy(6), ira_limits(), acct, orders_in_decision=1, at=NOW)
        self.assertEqual(refused.exception.limit, "max-exposure")

    def test_ira_buy_cost_within_cash(self):
        # cost 5 x 101 + fees 1 = 506
        check(buy(5), ira_limits(), account(cash=506.0), orders_in_decision=1, at=NOW)
        with self.assertRaises(LimitRefused) as refused:
            check(buy(5), ira_limits(), account(cash=505.99), orders_in_decision=1, at=NOW)
        self.assertEqual(refused.exception.limit, "cash")
        with self.assertRaises(LimitRefused) as refused:
            check(buy(5), ira_limits(), account(cash=None), orders_in_decision=1, at=NOW)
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
TRIGGER_AT = "2030-01-07T15:00:00Z"


def trigger(seq, event_time, recorded_at=None):
    """The input whose reply carried the releases, as the relay sent it: event_time is the engine's decision time."""
    return {"id": "in:%d" % seq, "type": "market.bar.closed", "sequence": seq,
            "recorded_at": recorded_at or event_time, "event_time": event_time, "payload": {}}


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

    def test_a_mark_older_than_the_snapshot_age_at_the_trigger_is_not_used(self):
        inputs = [snapshot_input(1, AT), mark_input(2, "AAA", 100.0, "2030-01-07T14:00:00Z")]
        acct = limits.account_from_inputs(inputs, "", when=NOW, max_age=timedelta(minutes=30))
        self.assertEqual(dict(acct.marks), {})

    def test_the_snapshot_and_marks_are_the_newest_at_or_before_the_triggering_input(self):
        # The engine decided on the inputs journalled up to its trigger; a
        # snapshot or mark journalled after it is not the one it valued from.
        inputs = [snapshot_input(1, AT, net=10000.0), mark_input(2, "AAA", 100.0, AT),
                  snapshot_input(4, AT, net=1.0), mark_input(5, "AAA", 1.0, AT)]
        acct = limits.account_from_inputs(inputs, "", through=3)
        self.assertEqual((acct.net_liquidation, dict(acct.marks)), (10000.0, {"AAA": 100.0}))

    def test_no_snapshot_gives_no_v(self):
        acct = limits.account_from_inputs([], "")
        self.assertIsNone(acct.net_liquidation)
        self.assertIsNone(acct.as_of)


class Freshness(unittest.TestCase):
    """The snapshot's age is measured at the triggering input's event_time, never its recorded_at or the wall clock."""

    def checker(self, inputs, lim=None):
        return limit_check(lim or margin_limits(), inputs)

    def test_an_order_sent_the_next_morning_is_valued_from_the_closes_snapshot(self):
        # The close's snapshot is hours old by the morning send; the engine
        # judged it fresh at its trigger, and so does the adapter.
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT)]
        order = release("c1")
        self.checker(inputs)(order, [order], trigger(3, TRIGGER_AT))

    def test_a_close_delivered_the_next_morning_is_valued_at_the_close_not_at_its_recorded_time(self):
        # The close is recorded the next morning, hours after its event_time;
        # the engine valued the order at the close (risklimit.Book.At), so
        # the snapshot fresh at the close is fresh here too.
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT)]
        order = release("c1")
        self.checker(inputs)(order, [order], trigger(3, TRIGGER_AT, recorded_at="2030-01-08T13:40:00Z"))

    def test_age_is_measured_from_event_time_even_when_recorded_at_is_close_to_the_snapshot(self):
        # A snapshot stale at the decision time is refused, whatever the
        # input's recorded_at says.
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT)]
        order = release("c1")
        with self.assertRaises(LimitRefused) as refused:
            self.checker(inputs)(order, [order], trigger(3, "2030-01-07T15:26:00Z", recorded_at=TRIGGER_AT))
        self.assertEqual(refused.exception.limit, "net-liquidation-unavailable")

    def test_a_snapshot_older_than_the_age_at_the_trigger_refuses_a_buy_but_not_a_reducing_sell(self):
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT)]
        late = trigger(3, "2030-01-07T15:26:00Z")
        order = release("c1")
        with self.assertRaises(LimitRefused) as refused:
            self.checker(inputs)(order, [order], late)
        self.assertEqual(refused.exception.limit, "net-liquidation-unavailable")
        exit_sell = release("c2", side="sell", quantity=5, reducing=True)
        self.checker(inputs)(exit_sell, [exit_sell], late)

    def test_no_snapshot_at_or_before_the_trigger_refuses_a_buy_and_exempts_a_reducing_sell(self):
        inputs = [snapshot_input(4, AT, positions=[("AAA", 5)]), mark_input(5, "AAA", 100.0, AT)]
        order = release("c1")
        with self.assertRaises(LimitRefused) as refused:
            self.checker(inputs)(order, [order], trigger(3, TRIGGER_AT))
        self.assertEqual(refused.exception.limit, "net-liquidation-unavailable")
        exit_sell = release("c2", side="sell", quantity=5, reducing=True)
        self.checker(inputs)(exit_sell, [exit_sell], trigger(3, TRIGGER_AT))

    def test_a_trigger_without_a_readable_time_or_sequence_has_no_qualifying_snapshot(self):
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT)]
        order = release("c1")
        for bad in ({"sequence": 3}, {"sequence": 3, "event_time": "later"}, {"event_time": TRIGGER_AT},
                    {"sequence": 3, "recorded_at": TRIGGER_AT}, None):
            with self.subTest(trigger=bad), self.assertRaises(LimitRefused) as refused:
                self.checker(inputs)(order, [order], bad)
            self.assertEqual(refused.exception.limit, "net-liquidation-unavailable")


class LimitCheck(unittest.TestCase):
    def test_counts_the_replys_releases_by_decision_and_refuses_over_n(self):
        # The engine withholds a decision with a held name that has no
        # close, so every holding of a released order has its bar.
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT),
                  mark_input(3, "BBB", 100.0, AT), bar_input(4, "AAA", 100.0, AT)]
        checker = limit_check(margin_limits(max_orders_per_decision=1), inputs)
        releases = [release("c1", instrument="BBB"), release("c2", instrument="BBB"),
                    release("c3", side="sell", quantity=5, reducing=True)]
        with self.assertRaises(LimitRefused) as refused:
            checker(releases[0], releases, trigger(5, TRIGGER_AT))
        self.assertEqual(refused.exception.limit, "max-orders-per-decision")
        checker(releases[2], releases, trigger(5, TRIGGER_AT))
        checker(releases[0], releases[:1], trigger(5, TRIGGER_AT))

    def test_a_configuration_that_could_not_be_used_refuses_every_order(self):
        # Not a refusal of the order: the file, not the order, is at fault,
        # so the stop says to fix the file and start again, never to retire.
        from engine_config import ConfigurationRefused

        def refused_load(journal_hash):
            raise ConfigurationRefused("the hash differs")

        for load in (refused_load, None):
            checker = limits.LimitCheck(load, lambda: log_of([]))
            with self.subTest(load=load), self.assertRaises(ConfigurationUnusable) as refused:
                checker(release("c1"), [release("c1")], trigger(1, TRIGGER_AT))
            self.assertNotIsInstance(refused.exception, UnsendableOrder)
            self.assertTrue(str(refused.exception).startswith("adapter-limit:configuration"))
            self.assertNotIn("relay.py retire", str(refused.exception))
            self.assertIn("start the adapter again", str(refused.exception))
        checker = limits.LimitCheck(refused_load, lambda: log_of([]))
        with self.assertRaisesRegex(ConfigurationUnusable, "the hash differs"):
            checker(release("c1"), [release("c1")], trigger(1, TRIGGER_AT))

    def test_validate_reads_the_configuration_at_start_up_and_refuses_one_that_cannot_be_used(self):
        from engine_config import ConfigurationRefused
        hashes = []

        def load(journal_hash):
            hashes.append(journal_hash)
            if journal_hash != "good":
                raise ConfigurationRefused("hash {} differs".format(journal_hash))
            return margin_limits()

        limits.LimitCheck(load, lambda: log_of([], configuration_hash="good")).validate()
        self.assertEqual(hashes, ["good"])
        for bad in (limits.LimitCheck(load, lambda: log_of([], configuration_hash="other")),
                    limits.LimitCheck(None, lambda: log_of([]))):
            with self.subTest(check=bad), self.assertRaises(ConfigurationUnusable):
                bad.validate()

    def test_the_configuration_is_loaded_once_per_journalled_hash_and_the_log_read_once_per_order(self):
        loads, reads = [], []
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT)]
        current = {"hash": "h1"}

        def load(journal_hash):
            loads.append(journal_hash)
            return margin_limits()

        def read():
            reads.append(1)
            return log_of(inputs, configuration_hash=current["hash"])

        checker = limits.LimitCheck(load, read)
        checker.validate()
        order = release("c1")
        checker(order, [order], trigger(3, TRIGGER_AT))
        checker(order, [order], trigger(3, TRIGGER_AT))
        self.assertEqual((loads, len(reads)), (["h1"], 3))
        current["hash"] = "h2"  # a fresh run journals another configuration: read and checked again
        checker(order, [order], trigger(3, TRIGGER_AT))
        self.assertEqual(loads, ["h1", "h2"])


class NonFinite(unittest.TestCase):
    """A NaN, infinite or non-positive figure where a positive finite one is required refuses (fail closed)."""

    def test_a_non_finite_net_liquidation_refuses_a_buy(self):
        for value in (float("nan"), float("inf")):
            with self.subTest(value=value), self.assertRaises(LimitRefused) as refused:
                check(buy(5), margin_limits(), account(net_liquidation=value), orders_in_decision=1, at=NOW)
            self.assertEqual(refused.exception.limit, "net-liquidation-unavailable")
        inputs = [snapshot_input(1, AT, net=float("nan"), positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT)]
        order = release("c1")
        with self.assertRaises(LimitRefused) as refused:
            limit_check(margin_limits(), inputs)(order, [order], trigger(3, TRIGGER_AT))
        self.assertEqual(refused.exception.limit, "net-liquidation-unavailable")

    def test_a_non_finite_price_in_the_release_refuses_a_buy(self):
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT)]
        for field, value in (("reference_price", float("nan")), ("reference_price", float("inf")),
                             ("reference_price", 0.0), ("limit_price", float("nan")),
                             ("limit_price", float("inf")), ("limit_price", -1.0)):
            order = release("c1")
            if field == "reference_price":
                order["figures"][field] = value
            else:
                order[field] = value
            with self.subTest(field=field, value=value), self.assertRaises(LimitRefused) as refused:
                limit_check(margin_limits(), inputs)(order, [order], trigger(3, TRIGGER_AT))
            self.assertEqual(refused.exception.limit, "release-figures")

    def test_a_non_finite_mark_or_cash_is_not_used(self):
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)], total=float("nan")),
                  mark_input(2, "AAA", float("nan"), AT), mark_input(3, "BBB", 100.0, AT, broker_last=float("inf"))]
        acct = limits.account_from_inputs(inputs, "total-cash")
        self.assertEqual(dict(acct.marks), {})
        self.assertIsNone(acct.cash)

    def test_a_held_instrument_with_a_non_positive_close_cannot_be_valued(self):
        acct = account(holdings={"BBB": Decimal(1)}, closes={"BBB": 0.0}, marks={"AAA": 100.0, "BBB": 100.0})
        with self.assertRaises(LimitRefused) as refused:
            check(buy(5), margin_limits(), acct, orders_in_decision=1, at=NOW)
        self.assertEqual(refused.exception.limit, "unvalued-holding")


class ExemptSellsNeedNoBuyFigures(unittest.TestCase):
    def test_a_risk_reducing_sell_with_no_reference_price_goes(self):
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)])]
        exit_sell = release("c2", side="sell", quantity=5, reducing=True)
        del exit_sell["figures"]["reference_price"]
        del exit_sell["limit_price"]
        limit_check(margin_limits(), inputs)(exit_sell, [exit_sell], trigger(3, TRIGGER_AT))

    def test_an_unreadable_sibling_release_does_not_stop_an_exempt_sell_but_refuses_a_buy(self):
        inputs = [snapshot_input(1, AT, positions=[("AAA", 5)]), mark_input(2, "AAA", 100.0, AT)]
        exit_sell = release("c2", side="sell", quantity=5, reducing=True)
        bad = release("c3", instrument="BBB")
        bad["quantity"] = "many"
        limit_check(margin_limits(), inputs)(exit_sell, [exit_sell, bad], trigger(3, TRIGGER_AT))
        order = release("c1")
        with self.assertRaises(LimitRefused) as refused:
            limit_check(margin_limits(), inputs)(order, [order, bad], trigger(3, TRIGGER_AT))
        self.assertEqual(refused.exception.limit, "release-figures")


class HeldValuedAtTheClose(unittest.TestCase):
    """The engine values every other holding at the session's raw close (risklimit's Book.Prices), never IBKR's last price."""

    def test_an_ira_buy_to_98_percent_passes_when_ibkrs_last_price_is_above_the_close(self):
        # 96 BBB at a close of 100 on V 10000 is 96%; buying 2 AAA at 100
        # leaves 98%. IBKR's last price for BBB is 2.1% higher, which would
        # make it 100.02% if the held name were valued there.
        inputs = [snapshot_input(1, AT, net=10000.0, positions=[("BBB", 96)], total=10000.0),
                  bar_input(2, "BBB", 100.0, AT), bar_input(3, "AAA", 100.0, AT),
                  mark_input(4, "AAA", 100.0, AT), mark_input(5, "BBB", 100.0, AT, broker_last=102.1)]
        lim = ira_limits(max_order_fraction=0.5, cash_rule="total-cash")
        order = release("c1", quantity=2)
        limit_check(lim, inputs)(order, [order], trigger(6, TRIGGER_AT))

    def test_a_held_instrument_with_no_close_refuses_an_increasing_buy(self):
        inputs = [snapshot_input(1, AT, net=10000.0, positions=[("BBB", 10)], total=10000.0),
                  mark_input(2, "AAA", 100.0, AT), mark_input(3, "BBB", 100.0, AT)]
        order = release("c1", quantity=2)
        with self.assertRaises(LimitRefused) as refused:
            limit_check(ira_limits(cash_rule="total-cash"), inputs)(order, [order], trigger(4, TRIGGER_AT))
        self.assertEqual(refused.exception.limit, "unvalued-holding")


class Cumulative(unittest.TestCase):
    """Each release moves the book the next is checked against, as risklimit.Gate.Check's running book does."""

    def test_two_buys_that_each_fit_alone_but_not_together_refuse_the_second(self):
        # IRA all cash, V 10000: 6000 then 5000 of AAA and BBB, 110% together.
        inputs = [snapshot_input(1, AT, net=10000.0, total=20000.0), mark_input(2, "AAA", 100.0, AT),
                  mark_input(3, "BBB", 100.0, AT)]
        lim = ira_limits(max_order_fraction=0.6, cash_rule="total-cash")
        first, second = release("c1", quantity=60), release("c2", instrument="BBB", quantity=50)
        checker = limit_check(lim, inputs)
        checker(first, [first, second], trigger(4, TRIGGER_AT))
        checker(second, [second], trigger(4, TRIGGER_AT))  # alone it fits
        with self.assertRaises(LimitRefused) as refused:
            checker(second, [first, second], trigger(4, TRIGGER_AT))
        self.assertEqual(refused.exception.limit, "max-exposure")

    def test_the_cash_a_released_buy_may_cost_is_out_of_the_next_buys_cash(self):
        # cash 1100: the first costs 5 x 101 + 1 = 506, leaving 594 for a
        # second of the same cost, then 88 for a third.
        inputs = [snapshot_input(1, AT, net=10000.0, total=1100.0), mark_input(2, "AAA", 100.0, AT),
                  mark_input(3, "BBB", 100.0, AT), mark_input(4, "CCC", 100.0, AT)]
        lim = ira_limits(cash_rule="total-cash")
        orders = [release("c1"), release("c2", instrument="BBB"), release("c3", instrument="CCC")]
        checker = limit_check(lim, inputs)
        checker(orders[1], orders, trigger(5, TRIGGER_AT))
        with self.assertRaises(LimitRefused) as refused:
            checker(orders[2], orders, trigger(5, TRIGGER_AT))
        self.assertEqual(refused.exception.limit, "cash")

    def test_a_sell_released_earlier_in_the_reply_lowers_the_holding(self):
        # 150 held on V 10000 is 150%; selling 10 first leaves room for a buy of 10.
        inputs = [snapshot_input(1, AT, net=10000.0, positions=[("AAA", 150)]), mark_input(2, "AAA", 100.0, AT)]
        sell_first = release("c1", side="sell", quantity=10, reducing=True)
        buy_after = release("c2", quantity=10)
        checker = limit_check(margin_limits(), inputs)
        with self.assertRaises(LimitRefused):
            checker(buy_after, [buy_after], trigger(3, TRIGGER_AT))
        checker(buy_after, [sell_first, buy_after], trigger(3, TRIGGER_AT))


def client_order_id(tag, instrument, phase):
    """An order's client ID as the engine derives it (orderplan.ClientOrderID), computed here independently."""
    return "tw-" + hashlib.sha256((tag + "\x00" + instrument + "\x00" + phase).encode()).hexdigest()[:24]


# An IRA rebalance decided at Friday 2030-01-04's close: its sells go out on
# Monday 2030-01-07, the first session after it, and its buys are released
# by the last sell's terminal report.
DECIDED = "2030-01-04T21:00:00Z"
REBALANCE = "targets-decided:paper-acct:" + DECIDED
SOLD = client_order_id(REBALANCE, "AAA", "sell")


def fill_input(seq, cid, instrument, quantity, price, commission, at, side="sell", fill_id=None, scale=0,
               account_id="paper-acct", override=None):
    """A fill input; override sets (or, given as ABSENT, removes) payload fields as written, unchecked."""
    payload = {"account_id": account_id, "client_order_id": cid, "fill_id": fill_id or "x%d" % seq,
               "instrument_id": instrument, "side": side, "quantity": quantity, "price": price,
               "commission": commission, "filled_at": at}
    if scale:
        payload["quantity_scale"] = scale
    for key, value in (override or {}).items():
        if value is ABSENT:
            payload.pop(key, None)
        else:
            payload[key] = value
    return CommittedInput("in:%d" % seq, "execution.fill", 5, seq, payload)


ABSENT = object()


def retired_input(seq, cid, instrument, at):
    """An execution.order.retired input on a sell, as relay.retire_order journals it: the order ended unsent."""
    payload = {"account_id": "paper-acct", "client_order_id": cid, "instrument_id": instrument, "side": "sell",
               "quantity": 50, "limit_price": 99.0, "reason": "session over", "detail": "its session ended",
               "retired_by": "adapter", "retired_at": at}
    return CommittedInput("in:%d" % seq, "execution.order.retired", 1, seq, payload)


def fill_trigger(item):
    """A fill input as the relay sends it, the trigger of its reply: dated by its execution time."""
    return {"id": item.id, "type": "execution.fill", "sequence": item.sequence,
            "recorded_at": item.payload["filled_at"], "event_time": item.payload["filled_at"],
            "payload": dict(item.payload)}


def lifecycle_input(seq, cid, instrument, status, at, quantity=50):
    payload = {"account_id": "paper-acct", "client_order_id": cid, "instrument_id": instrument, "side": "sell",
               "quantity": quantity, "limit_price": 99.0, "status": status, "occurred_at": at}
    return CommittedInput("in:%d" % seq, "execution.order.lifecycle", 3, seq, payload)


def report_trigger(seq, cid, event_time, instrument="AAA", status="canceled"):
    """A terminal lifecycle report on a sell, as the relay sends it: the input whose reply released the buys."""
    payload = {"account_id": "paper-acct", "client_order_id": cid, "instrument_id": instrument, "side": "sell",
               "quantity": 50, "limit_price": 99.0, "status": status, "occurred_at": event_time}
    return {"id": "in:%d" % seq, "type": "execution.order.lifecycle", "sequence": seq,
            "recorded_at": event_time, "event_time": event_time, "payload": payload}


class BuyPhaseInTheNextSession(unittest.TestCase):
    """An IRA buy phase released by the last sell's report is valued as of its decision's close (ADR 0026 point 3).

    The reference time is the decision time the release's tag names, the
    snapshot the one as of that close, holdings net of the rebalance's sell
    fills and cash plus their proceeds net of commission. The report must be
    the rebalance's own and fall on the first session after the decision.
    """

    def inputs(self):
        # Sell 50 AAA of 50 held; 30 fill at 100 (commission 1), the rest is
        # cancelled on Monday. A Monday snapshot is journalled too: it is not
        # the decision's, so it is not used.
        return [snapshot_input(1, DECIDED, net=10000.0, positions=[("AAA", 50)], total=5000.0),
                mark_input(2, "AAA", 100.0, DECIDED), mark_input(3, "BBB", 100.0, DECIDED),
                bar_input(4, "AAA", 100.0, DECIDED), bar_input(5, "BBB", 100.0, DECIDED),
                snapshot_input(6, "2030-01-07T14:00:00Z", net=1.0, positions=[("AAA", 50)], total=1.0),
                fill_input(7, SOLD, "AAA", 30, 100.0, 1.0, "2030-01-07T15:00:00Z")]

    def checker(self):
        return limit_check(ira_limits(max_order_fraction=1.0, cash_rule="total-cash"), self.inputs())

    def test_buys_released_on_the_last_sells_terminal_report_in_the_next_session_pass(self):
        # Cash 5000 + 30 x 100 - 1 = 7999; the buy costs 70 x 101 + 1 = 7071.
        # Exposure (20 + 70) x 100 / 10000 = 0.90; unnetted it would be 1.20.
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=70)
        self.checker()(order, [order], report_trigger(8, SOLD, "2030-01-07T15:30:00Z"))
        # A report received after the close on that session's own day too.
        self.checker()(order, [order], report_trigger(8, SOLD, "2030-01-08T03:00:00Z"))

    def test_the_same_buys_released_in_a_later_session_are_refused_stale_decision(self):
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=70)
        for when in ("2030-01-08T15:30:00Z", "2030-01-04T20:00:00Z"):
            with self.subTest(event_time=when), self.assertRaises(LimitRefused) as refused:
                self.checker()(order, [order], report_trigger(8, SOLD, when))
            self.assertEqual(refused.exception.limit, "stale-decision")

    def test_a_report_on_another_rebalances_order_or_a_tag_with_no_decision_time_is_refused(self):
        other = client_order_id("targets-decided:paper-acct:2029-12-31T21:00:00Z", "AAA", "sell")
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=70)
        with self.assertRaises(LimitRefused) as refused:
            self.checker()(order, [order], report_trigger(8, other, "2030-01-07T15:30:00Z"))
        self.assertEqual(refused.exception.limit, "stale-decision")
        untimed = release("c1", tag="d1", instrument="BBB", quantity=70)
        with self.assertRaises(LimitRefused) as refused:
            self.checker()(untimed, [untimed], report_trigger(8, SOLD, "2030-01-07T15:30:00Z"))
        self.assertEqual(refused.exception.limit, "stale-decision")

    def test_a_decision_outside_the_session_calendar_is_refused(self):
        # No NYSE calendar for 2031, so its first session cannot be known (fail closed).
        tag = "targets-decided:paper-acct:2031-01-03T21:00:00Z"
        order = release("c1", tag=tag, instrument="BBB", quantity=70)
        with self.assertRaises(LimitRefused) as refused:
            self.checker()(order, [order], report_trigger(8, client_order_id(tag, "AAA", "sell"),
                                                         "2031-01-06T15:30:00Z"))
        self.assertEqual(refused.exception.limit, "stale-decision")

    def test_a_buy_exceeding_cash_plus_proceeds_is_refused(self):
        # 80 x 101 + 1 = 8081 > 7999; exposure (20 + 80) x 100 / 10000 = 1.0 is within.
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=80)
        with self.assertRaises(LimitRefused) as refused:
            self.checker()(order, [order], report_trigger(8, SOLD, "2030-01-07T15:30:00Z"))
        self.assertEqual(refused.exception.limit, "cash")

    def test_earlier_buys_of_the_reply_come_out_of_the_proceeds(self):
        # 40 x 101 + 1 = 4041 each: the second leaves 7999 - 8082 < 0.
        first = release("c1", tag=REBALANCE, instrument="BBB", quantity=40)
        second = release("c2", tag=REBALANCE, instrument="CCC", quantity=40)
        inputs = self.inputs() + [mark_input(9, "CCC", 100.0, DECIDED)]
        checker = limit_check(ira_limits(max_order_fraction=1.0, cash_rule="total-cash"), inputs)
        checker(first, [first, second], report_trigger(10, SOLD, "2030-01-07T15:30:00Z"))
        with self.assertRaises(LimitRefused) as refused:
            checker(second, [first, second], report_trigger(10, SOLD, "2030-01-07T15:30:00Z"))
        self.assertEqual(refused.exception.limit, "cash")


class BuyPhaseCountsEachExecutionOnce(unittest.TestCase):
    """The buy phase's sell fills are counted as the engine counts them: each execution once, refused ones never.

    The engine reads a repeated fill ID as a redelivery and refuses a fill
    that reuses an ID for another execution, takes an order past its shares,
    names a terminal order or another account (event.OrderReports.Fill). Its
    log commits a refused input too, and marks it only from rules 1.43.0, so a fill the
    adapter cannot show the engine counted refuses the buys (sell-fills).
    """

    REPORT = "2030-01-07T15:30:00Z"
    inputs = BuyPhaseInTheNextSession.inputs
    checker = BuyPhaseInTheNextSession.checker

    def check_with(self, extra, quantity, trigger_seq=None, lim=None, inputs=None):
        inputs = (self.inputs() if inputs is None else inputs) + list(extra)
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=quantity)
        seq = trigger_seq or max(i.sequence for i in inputs) + 1
        checker = limit_check(lim or ira_limits(max_order_fraction=1.0, cash_rule="total-cash"), inputs)
        checker(order, [order], report_trigger(seq, SOLD, self.REPORT))

    def assert_refused(self, limit, *args, **kw):
        with self.assertRaises(LimitRefused) as refused:
            self.check_with(*args, **kw)
        self.assertEqual(refused.exception.limit, limit)

    def test_the_last_sells_own_fill_releasing_the_buys_is_netted(self):
        # The order of 50 fills 30 then 20; the second fill is the trigger.
        # Cash 5000 + 2999 + 1999 = 9998; 90 x 101 + 1 = 9091 fits, exposure
        # 90 x 100 / 10000 = 0.90. Without the trigger's own fill: AAA 20
        # held (1.10) and cash 7999.
        last = fill_input(8, SOLD, "AAA", 20, 100.0, 1.0, "2030-01-07T15:20:00Z")
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=90)
        checker = limit_check(ira_limits(max_order_fraction=1.0, cash_rule="total-cash"), self.inputs() + [last])
        checker(order, [order], fill_trigger(last))

    def test_a_repeated_fill_is_counted_once(self):
        again = fill_input(8, SOLD, "AAA", 30, 100.0, 1.0, "2030-01-07T15:00:00Z", fill_id="x7")
        self.check_with([again], quantity=70)
        # 80 x 101 + 1 = 8081 > 7999: the repeat adds no second 2999.
        self.assert_refused("cash", [again], quantity=80)

    def test_a_fill_id_reused_for_another_execution_is_refused(self):
        other = fill_input(8, SOLD, "AAA", 10, 100.0, 1.0, "2030-01-07T15:10:00Z", fill_id="x7")
        self.assert_refused("sell-fills", [other], quantity=10)

    def test_fills_past_the_snapshots_holding_are_refused(self):
        # 30 + 30 sold of 50 held: the engine refuses the fill past the order.
        more = fill_input(8, SOLD, "AAA", 30, 100.0, 1.0, "2030-01-07T15:10:00Z")
        self.assert_refused("sell-fills", [more], quantity=10)

    def test_fills_past_the_sells_lifecycle_quantity_are_refused(self):
        # Hold 50, sell 20: the lifecycle report gives the order's 20 shares,
        # so a second fill of 20 (a new fill ID) takes it past them and the
        # engine refuses it (event.OrderReports.Fill), though 10 would be held.
        base = self.inputs()[:6]
        for at_seq, fill_seqs in ((7, (8, 9)), (9, (7, 8))):
            submitted = lifecycle_input(at_seq, SOLD, "AAA", "submitted", "2030-01-07T14:31:00Z", quantity=20)
            fills = [fill_input(seq, SOLD, "AAA", 20, 100.0, 1.0, "2030-01-07T15:0%d:00Z" % seq) for seq in fill_seqs]
            with self.subTest(report_sequence=at_seq):
                self.assert_refused("sell-fills", [submitted] + fills, quantity=10, inputs=base)

    def test_fills_reaching_the_sells_lifecycle_quantity_pass(self):
        base = self.inputs()[:6]
        submitted = lifecycle_input(7, SOLD, "AAA", "submitted", "2030-01-07T14:31:00Z", quantity=20)
        fills = [fill_input(8, SOLD, "AAA", 12, 100.0, 1.0, "2030-01-07T15:00:00Z"),
                 fill_input(9, SOLD, "AAA", 8, 100.0, 1.0, "2030-01-07T15:01:00Z")]
        self.check_with([submitted] + fills, quantity=10, inputs=base)

    def test_lifecycle_reports_that_differ_bound_the_sell_by_the_smaller(self):
        # Hold 50, sell: one report gives 30 shares, another 20. The bound is
        # 20 whichever is journalled first (fail closed): fills of 12 + 8
        # pass, a further 5 (25 in all, still under 30 and the holding) is
        # refused.
        base = self.inputs()[:6]
        for first, second in ((30, 20), (20, 30)):
            reports = [lifecycle_input(7, SOLD, "AAA", "submitted", "2030-01-07T14:31:00Z", quantity=first),
                       lifecycle_input(8, SOLD, "AAA", "submitted", "2030-01-07T14:32:00Z", quantity=second)]
            fills = [fill_input(9, SOLD, "AAA", 12, 100.0, 1.0, "2030-01-07T15:00:00Z"),
                     fill_input(10, SOLD, "AAA", 8, 100.0, 1.0, "2030-01-07T15:01:00Z")]
            more = fill_input(11, SOLD, "AAA", 5, 100.0, 1.0, "2030-01-07T15:02:00Z")
            with self.subTest(first=first, second=second):
                self.check_with(reports + fills, quantity=10, inputs=base)
                with self.assertRaises(LimitRefused) as refused:
                    self.check_with(reports + fills + [more], quantity=10, inputs=base)
                self.assertEqual(refused.exception.limit, "sell-fills")
                self.assertIn("past its lifecycle report's quantity", str(refused.exception))

    def test_an_unreadable_lifecycle_report_bounds_the_sell_at_zero(self):
        # One report gives 20 shares, another's quantity cannot be read: the
        # order's quantity is not known, so its bound is zero (fail closed)
        # and even a fill of 1 share is refused, whichever report comes first.
        base = self.inputs()[:6]
        fill = fill_input(9, SOLD, "AAA", 1, 100.0, 1.0, "2030-01-07T15:00:00Z")
        for first, second in ((20, "twenty"), ("twenty", 20)):
            reports = [lifecycle_input(7, SOLD, "AAA", "submitted", "2030-01-07T14:31:00Z", quantity=first),
                       lifecycle_input(8, SOLD, "AAA", "submitted", "2030-01-07T14:32:00Z", quantity=second)]
            with self.subTest(first=first):
                with self.assertRaises(LimitRefused) as refused:
                    self.check_with(reports + [fill], quantity=10, inputs=base)
                self.assertEqual(refused.exception.limit, "sell-fills")
                self.assertIn("past its lifecycle report's quantity", str(refused.exception))

    def test_a_fractional_sells_lifecycle_quantity_is_read_at_its_scale(self):
        # 20.5 shares at scale 10000 bound fills of 20.5 shares at the same scale.
        base = [snapshot_input(1, DECIDED, net=10000.0, positions=[("AAA", 500000)], total=5000.0, scale=10000)]
        base += self.inputs()[1:5]
        submitted = lifecycle_input(7, SOLD, "AAA", "submitted", "2030-01-07T14:31:00Z", quantity=205000)
        submitted.payload["quantity_scale"] = 10000
        fill = fill_input(8, SOLD, "AAA", 205000, 100.0, 1.0, "2030-01-07T15:00:00Z", scale=10000)
        self.check_with([submitted, fill], quantity=10, inputs=base)
        more = fill_input(9, SOLD, "AAA", 1, 100.0, 1.0, "2030-01-07T15:01:00Z", scale=10000)
        self.assert_refused("sell-fills", [submitted, fill, more], quantity=10, inputs=base)

    def check_released(self, extra, quantity, released, inputs=None):
        inputs = (self.inputs()[:6] if inputs is None else inputs) + list(extra)
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=quantity)
        checker = limit_check(ira_limits(max_order_fraction=1.0, cash_rule="total-cash"), inputs, released=released)
        checker(order, [order], report_trigger(max(i.sequence for i in inputs) + 1, SOLD, self.REPORT))

    def assert_released_refused(self, *args, **kw):
        with self.assertRaises(LimitRefused) as refused:
            self.check_released(*args, **kw)
        self.assertEqual(refused.exception.limit, "sell-fills")
        return str(refused.exception)

    def test_fills_past_the_sells_released_quantity_are_refused(self):
        # Hold 50, sell 20: with no lifecycle report, the release's 20 shares
        # bound the order, so a second fill of 20 (a new fill ID) is refused
        # though 10 would still be held (event.OrderReports.Fill).
        fills = [fill_input(seq, SOLD, "AAA", 20, 100.0, 1.0, "2030-01-07T15:0%d:00Z" % seq) for seq in (7, 8)]
        self.check_released(fills[:1], quantity=10, released=[sell_release(20)])
        why = self.assert_released_refused(fills, quantity=10, released=[sell_release(20)])
        self.assertIn("past its released quantity", why)

    def test_a_fill_on_a_sell_with_no_release_in_the_log_is_refused(self):
        fill = fill_input(7, SOLD, "AAA", 20, 100.0, 1.0, "2030-01-07T15:00:00Z")
        for released in ([], [sell_release(20, cid="another-order")], [sell_release(20, send=False)],
                         [sell_release(20, sequence=9)]):
            with self.subTest(released=released):
                why = self.assert_released_refused([fill], quantity=10, released=released)
                self.assertIn("no release", why)

    def test_a_release_whose_client_order_id_is_not_text_names_no_order(self):
        # An ID that is not text names no order the venue can fill, so the
        # sell's fill has no release and is refused (fail closed), never
        # raised as an error the check does not expect.
        fill = fill_input(7, SOLD, "AAA", 20, 100.0, 1.0, "2030-01-07T15:00:00Z")
        for cid in ([SOLD], {"id": SOLD}, 7):
            with self.subTest(cid=cid):
                why = self.assert_released_refused([fill], quantity=10, released=[sell_release(20, cid=cid)])
                self.assertIn("no release", why)

    def test_releases_that_differ_or_cannot_be_read_bound_the_sell_by_the_smaller_or_zero(self):
        fills = [fill_input(7, SOLD, "AAA", 20, 100.0, 1.0, "2030-01-07T15:00:00Z")]
        self.assert_released_refused(fills, quantity=10, released=[sell_release(30), sell_release(10)])
        self.assert_released_refused(fills, quantity=10, released=[sell_release(30), sell_release("twenty")])

    def test_a_fractional_sells_released_quantity_is_read_at_its_scale(self):
        # Hold 50, sell 20.5 shares at scale 10000 with no lifecycle report:
        # the release's 205000 units bound fills at 20.5 shares, so a fill of
        # 20.5 passes and one unit more is refused (event.OrderReports.Fill).
        base = [snapshot_input(1, DECIDED, net=10000.0, positions=[("AAA", 500000)], total=5000.0, scale=10000)]
        base += self.inputs()[1:6]
        released = [sell_release(205000, scale=10000)]
        fill = fill_input(7, SOLD, "AAA", 205000, 100.0, 1.0, "2030-01-07T15:00:00Z", scale=10000)
        more = fill_input(8, SOLD, "AAA", 1, 100.0, 1.0, "2030-01-07T15:01:00Z", scale=10000)
        self.check_released([fill], quantity=10, released=released, inputs=base)
        why = self.assert_released_refused([fill, more], quantity=10, released=released, inputs=base)
        self.assertIn("past its released quantity", why)

    def test_a_sell_filled_straight_from_pending_submit_lets_a_sound_buy_phase_pass(self):
        # No lifecycle report (orders.STATUS_LIFECYCLE maps Filled to none):
        # the release's 50 shares bound fills of 30 then 20, the last the
        # trigger. Cash 5000 + 2999 + 1999 = 9998 covers 90 x 101 + 1 = 9091.
        first = fill_input(7, SOLD, "AAA", 30, 100.0, 1.0, "2030-01-07T15:00:00Z")
        last = fill_input(8, SOLD, "AAA", 20, 100.0, 1.0, "2030-01-07T15:20:00Z")
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=90)
        checker = limit_check(ira_limits(max_order_fraction=1.0, cash_rule="total-cash"),
                              self.inputs()[:6] + [first, last], released=[sell_release(50)])
        checker(order, [order], fill_trigger(last))

    def test_a_fill_after_its_orders_terminal_report_is_refused(self):
        ended = lifecycle_input(8, SOLD, "AAA", "canceled", "2030-01-07T15:05:00Z")
        late = fill_input(9, SOLD, "AAA", 10, 100.0, 1.0, "2030-01-07T15:10:00Z")
        self.assert_refused("sell-fills", [ended, late], quantity=10)

    def test_a_fill_after_its_orders_retirement_is_refused(self):
        # A retirement ends the order with nothing filled (momentumRun.applyRetired),
        # so the engine refuses a fill journalled after it.
        retired = retired_input(8, SOLD, "AAA", "2030-01-07T15:05:00Z")
        late = fill_input(9, SOLD, "AAA", 10, 100.0, 1.0, "2030-01-07T15:10:00Z")
        self.assert_refused("sell-fills", [retired, late], quantity=10)

    # IDs that name no order: not text, or absent or empty. Text inside the
    # list or dict is the sell's own ID, so it is never read out of one.
    NAMES_NO_ORDER = ([SOLD], {"id": SOLD}, None, 7, True, "", ABSENT)

    def with_id(self, item, cid):
        """item with its client order ID set (or, given as ABSENT, removed) as written, unchecked."""
        if cid is ABSENT:
            item.payload.pop("client_order_id")
        else:
            item.payload["client_order_id"] = cid
        return item

    def test_a_lifecycle_report_that_names_no_order_refuses_the_sells_fills(self):
        # It may be the sell's own report of 5 shares, or its cancellation, so
        # leaving it out would count fills the engine refuses as room.
        fill = fill_input(8, SOLD, "AAA", 10, 100.0, 1.0, "2030-01-07T15:10:00Z")
        for cid in self.NAMES_NO_ORDER:
            for status in ("submitted", "canceled"):
                report = lifecycle_input(7, SOLD, "AAA", status, "2030-01-07T15:05:00Z", quantity=5)
                with self.subTest(cid=cid, status=status):
                    why = self.assert_released_refused([self.with_id(report, cid), fill], quantity=10,
                                                       released=[sell_release()])
                    self.assertIn("names no order", why)

    def test_a_retirement_that_names_no_order_refuses_the_fills_after_it(self):
        # It may have ended the sell, after which the engine refuses its fills.
        fill = fill_input(8, SOLD, "AAA", 10, 100.0, 1.0, "2030-01-07T15:10:00Z")
        for cid in self.NAMES_NO_ORDER:
            retired = self.with_id(retired_input(7, SOLD, "AAA", "2030-01-07T15:05:00Z"), cid)
            with self.subTest(cid=cid):
                why = self.assert_released_refused([retired, fill], quantity=10, released=[sell_release()])
                self.assertIn("names no order", why)

    def test_a_lifecycle_report_that_names_no_order_counts_only_after_the_sells_first_release(self):
        # The adapter reports on an order only once its release is committed,
        # so a report up to the releasing input (7) is another order's, such
        # as an earlier rebalance's; where releases repeat, the first counts.
        fill = fill_input(9, SOLD, "AAA", 10, 100.0, 1.0, "2030-01-07T15:10:00Z")
        for cid in self.NAMES_NO_ORDER:
            report = self.with_id(lifecycle_input(7, SOLD, "AAA", "canceled", "2030-01-07T14:20:00Z"), cid)
            for sequence in (7, 8):
                with self.subTest(cid=cid, released=sequence):
                    self.check_released([report, fill], quantity=10, released=[sell_release(sequence=sequence)])
            for released in ([sell_release(sequence=6)], [sell_release(sequence=8), sell_release(sequence=6)]):
                with self.subTest(cid=cid, released=released):
                    why = self.assert_released_refused([report, fill], quantity=10, released=released)
                    self.assertIn("names no order", why)

    def test_a_lifecycle_report_whose_payload_is_no_object_names_no_order(self):
        fill = fill_input(8, SOLD, "AAA", 10, 100.0, 1.0, "2030-01-07T15:10:00Z")
        for payload in (None, [SOLD], SOLD, 7):
            report = CommittedInput("in:7", "execution.order.lifecycle", 3, 7, payload)
            with self.subTest(payload=payload):
                why = self.assert_released_refused([report, fill], quantity=10, released=[sell_release()])
                self.assertIn("names no order", why)
                self.check_released([report], quantity=49, released=[sell_release()])

    def test_a_retirement_that_names_no_order_leaves_fills_before_it_and_after_a_later_snapshot_counted(self):
        # 60 more fits only with the fill of 20 netted: 0.90 of V, not 1.10.
        for cid in self.NAMES_NO_ORDER:
            after = [fill_input(7, SOLD, "AAA", 20, 100.0, 1.0, "2030-01-07T15:00:00Z"),
                     self.with_id(retired_input(8, SOLD, "AAA", "2030-01-07T15:05:00Z"), cid)]
            before = [self.with_id(retired_input(7, SOLD, "AAA", "2030-01-04T21:01:00Z"), cid),
                      snapshot_input(8, DECIDED, net=10000.0, positions=[("AAA", 50)], total=5000.0),
                      fill_input(9, SOLD, "AAA", 20, 100.0, 1.0, "2030-01-07T15:00:00Z")]
            for name, extra in (("after the fill", after), ("before the snapshot", before)):
                with self.subTest(cid=cid, retired=name):
                    self.check_released(extra, quantity=60, released=[sell_release()])

    def test_a_report_that_names_no_order_frees_no_room_when_no_fill_is_counted(self):
        # With no fill counted, AAA stays 50 held and no proceeds are added:
        # 49 more is 0.99 of V and passes, 51 is 1.01 and is refused, the same
        # as with no such report at all.
        for cid in self.NAMES_NO_ORDER:
            for make in (lambda: lifecycle_input(7, SOLD, "AAA", "canceled", "2030-01-07T15:05:00Z"),
                         lambda: retired_input(7, SOLD, "AAA", "2030-01-07T15:05:00Z")):
                item = self.with_id(make(), cid)
                with self.subTest(cid=cid, type=item.event_type):
                    self.check_released([item], quantity=49, released=[sell_release()])
                    with self.assertRaises(LimitRefused) as refused:
                        self.check_released([item], quantity=51, released=[sell_release()])
                    self.assertEqual(refused.exception.limit, "max-exposure")

    def test_a_fill_of_another_account_or_quantity_scale_is_refused(self):
        for fill in (fill_input(8, SOLD, "AAA", 10, 100.0, 1.0, "2030-01-07T15:10:00Z", account_id="other"),
                     fill_input(8, SOLD, "AAA", 100000, 100.0, 1.0, "2030-01-07T15:10:00Z", scale=10000)):
            with self.subTest(fill=fill.payload):
                self.assert_refused("sell-fills", [fill], quantity=10)

    def test_a_fill_that_cannot_be_read_is_refused(self):
        for field, value in (("commission", -1.0), ("commission", None), ("fill_id", ABSENT), ("fill_id", ""),
                             ("quantity", 0), ("quantity", -10), ("quantity", "ten"), ("price", 0.0),
                             ("price", -100.0), ("price", None), ("filled_at", "Monday"), ("filled_at", None)):
            bad = fill_input(8, SOLD, "AAA", 10, 100.0, 1.0, "2030-01-07T15:10:00Z", override={field: value})
            with self.subTest(field=field, value=value), self.assertRaises(LimitRefused) as refused:
                self.check_with([bad], quantity=10)
            self.assertEqual(refused.exception.limit, "sell-fills")
            if field == "fill_id":
                self.assertIn("carries no fill ID", str(refused.exception))

    def test_another_rebalances_fill_and_a_fill_before_the_snapshot_are_not_netted(self):
        other = client_order_id("targets-decided:paper-acct:2029-12-31T21:00:00Z", "AAA", "sell")
        base = self.inputs()[:6]
        stranger = base + [fill_input(7, other, "AAA", 30, 100.0, 1.0, "2030-01-07T15:00:00Z")]
        # AAA stays 50 held: 55 more is 1.05 of V (0.75 had it been netted); 45 fits.
        self.assert_refused("max-exposure", [], quantity=55, inputs=stranger)
        self.check_with([], quantity=45, inputs=stranger)
        # A second snapshot as of the decision, journalled after the fill:
        # the newest is the one read, and the earlier fill is in it.
        resnapped = self.inputs() + [snapshot_input(8, DECIDED, net=10000.0, positions=[("AAA", 50)],
                                                    total=5000.0)]
        self.assert_refused("max-exposure", [], quantity=55, inputs=resnapped)

    def test_settled_cash_counts_no_proceeds(self):
        # The engine adds proceeds only under total-cash: settled cash 5000
        # stays 5000, so 70 x 101 + 1 = 7071 is refused, 49 fits.
        inputs = [snapshot_input(1, DECIDED, net=10000.0, positions=[("AAA", 50)], settled=5000.0, total=5000.0)]
        inputs += self.inputs()[1:]
        lim = ira_limits(max_order_fraction=1.0, cash_rule="settled-cash")
        self.assert_refused("cash", [], quantity=70, inputs=inputs, lim=lim)
        self.check_with([], quantity=49, inputs=inputs, lim=lim)

    def test_fractional_proceeds_are_rounded_down_to_cents(self):
        # 30.0001 x 100.005 = 3000.1600005, credited as 3000.16 (event.SaleProceeds).
        inputs = [snapshot_input(1, DECIDED, net=10000.0, positions=[("AAA", 500000)], total=5000.0, scale=10000),
                  fill_input(2, SOLD, "AAA", 300001, 100.005, 1.0, "2030-01-07T15:00:00Z", scale=10000)]
        decided = datetime(2030, 1, 4, 21, 0, tzinfo=timezone.utc)
        released = {SOLD: Decimal("30.0001")}
        account = limits.decision_account(inputs, "total-cash", decided, REBALANCE, timedelta(minutes=30), 2,
                                          released, {SOLD: 1})
        self.assertEqual(account.cash, 7999.16)
        self.assertEqual(account.holdings["AAA"], Decimal("19.9999"))

    def test_other_holdings_are_valued_at_the_decisions_close(self):
        # A bar of the working session journalled before an evening report
        # does not revalue AAA: 20 x 100 + 70 x 100 stays 0.90, not 1.30.
        later = bar_input(8, "AAA", 300.0, "2030-01-07T21:00:00Z")
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=70)
        checker = limit_check(ira_limits(max_order_fraction=1.0, cash_rule="total-cash"), self.inputs() + [later])
        checker(order, [order], report_trigger(9, SOLD, "2030-01-08T03:00:00Z"))

    def test_a_risk_reducing_sell_released_on_a_report_stays_exempt(self):
        sale = release("c1", tag=REBALANCE, side="sell", quantity=20, reducing=True)
        self.checker()(sale, [sale], report_trigger(8, SOLD, "2030-01-15T15:30:00Z"))

    def test_times_beyond_the_calendars_range_are_refused_stale_decision(self):
        for tag_time, report_time in (("0001-01-01T00:00:00+23:59", self.REPORT),
                                      ("9999-12-31T23:59:59-23:59", self.REPORT),
                                      (DECIDED, "0001-01-01T00:00:00Z"),
                                      ("0001-01-01T05:00:00Z", self.REPORT)):
            tag = "targets-decided:paper-acct:" + tag_time
            order = release("c1", tag=tag, instrument="BBB", quantity=10)
            with self.subTest(tag=tag_time, report=report_time), self.assertRaises(LimitRefused) as refused:
                self.checker()(order, [order], report_trigger(8, client_order_id(tag, "AAA", "sell"), report_time))
            self.assertEqual(refused.exception.limit, "stale-decision")


class AReportTheEngineRefusedEndsNoSell(unittest.TestCase):
    """A cancellation the engine's log marks as refused ends no sell here, as it ended none for the engine; a marked
    rejection or retirement still does (ADR 0026, note of 2026-12-17 on the adapter's limit on sell fills)."""

    FILL_AT = "2030-01-07T15:10:00Z"

    def account(self, *later):
        inputs = [snapshot_input(1, DECIDED, net=10000.0, positions=[("AAA", 50)], total=5000.0), *later]
        decided = datetime(2030, 1, 4, 21, 0, tzinfo=timezone.utc)
        return limits.decision_account(inputs, "total-cash", decided, REBALANCE, timedelta(minutes=30), 9,
                                       {SOLD: Decimal(50)}, {SOLD: 1})

    def refuses(self, *later):
        with self.assertRaises(LimitRefused) as refused:
            self.account(*later)
        self.assertEqual(refused.exception.limit, "sell-fills")
        return str(refused.exception)

    def test_a_fill_after_a_marked_cancellation_is_counted(self):
        fill = fill_input(3, SOLD, "AAA", 50, 100.0, 1.0, self.FILL_AT)
        end = lifecycle_input(2, SOLD, "AAA", "canceled", "2030-01-07T15:05:00Z")
        account = self.account(end._replace(refused="its venue order ID is another order's"), fill)
        self.assertEqual((account.holdings["AAA"], account.cash), (0, 9999.0))
        # Unmarked, as in every log of rules before 1.43.0, it ends the sell.
        self.refuses(end, fill)
        # So does one counted as well as one refused.
        self.refuses(end._replace(refused="x"), end._replace(sequence=3), fill._replace(sequence=4))

    def test_a_fill_after_any_other_marked_end_still_refuses_the_buys(self):
        fill = fill_input(3, SOLD, "AAA", 50, 100.0, 1.0, self.FILL_AT)
        at = "2030-01-07T15:05:00Z"
        others = [status for status in limits.LIFECYCLE_TERMINAL if status != "canceled"]
        self.assertTrue(others)
        for end in [lifecycle_input(2, SOLD, "AAA", status, at) for status in others] + [
                retired_input(2, SOLD, "AAA", at)]:
            with self.subTest(end=end.event_type, status=end.payload.get("status")):
                self.assertIn("already ended", self.refuses(end._replace(refused="x"), fill))

    def test_a_marked_report_is_still_held_against_a_fill_where_it_may_only_refuse_it(self):
        fill = fill_input(3, SOLD, "AAA", 50, 100.0, 1.0, self.FILL_AT)
        at = "2030-01-07T15:05:00Z"
        self.refuses(lifecycle_input(2, SOLD, "AAA", "canceled", at, quantity=30)._replace(refused="x"), fill)
        self.refuses(lifecycle_input(2, "", "AAA", "canceled", at)._replace(refused="x"), fill)
        self.refuses(retired_input(2, "", "AAA", at)._replace(refused="x"), fill)

    def test_a_marked_fill_of_the_rebalances_sell_refuses_the_buys(self):
        # IBKR may have made the trade, and the engine counts it in no book.
        fill = fill_input(2, SOLD, "AAA", 30, 100.0, 1.0, self.FILL_AT)
        self.assertEqual(self.account(fill).cash, 7999.0)
        self.assertIn("marks", self.refuses(fill._replace(refused="x")))
        # A fill counted first is counted once, whatever a later copy's mark says.
        self.assertEqual(self.account(fill, fill._replace(sequence=3, refused="x")).cash, 7999.0)
        self.refuses(fill._replace(refused="x"), fill._replace(sequence=3))

    def test_a_damaged_mark_refuses_the_buys(self):
        end = lifecycle_input(2, SOLD, "AAA", "submitted", "2030-01-07T15:05:00Z")
        self.assertEqual(self.account(end).cash, 5000.0)
        self.assertIn("line 4", self.refuses(end._replace(damaged="the log cannot be read at line 4")))
        # One journalled after the trigger is not read.
        self.assertEqual(self.account(end._replace(sequence=10, damaged="x")).cash, 5000.0)

    def test_the_buys_a_sells_true_fill_releases_after_a_marked_cancellation_pass(self):
        inputs = BuyPhaseInTheNextSession().inputs()
        cancel = lifecycle_input(7, SOLD, "AAA", "canceled", "2030-01-07T14:30:00Z")
        fill = inputs[-1]._replace(sequence=8)
        order = release("c1", tag=REBALANCE, instrument="BBB", quantity=70)
        lim = ira_limits(max_order_fraction=1.0, cash_rule="total-cash")
        limit_check(lim, inputs[:-1] + [cancel._replace(refused="x"), fill])(order, [order], fill_trigger(fill))
        with self.assertRaises(LimitRefused):
            limit_check(lim, inputs[:-1] + [cancel, fill])(order, [order], fill_trigger(fill))


def sell_release(quantity=50, cid=None, sequence=1, send=True, scale=0):
    """The engine's release of the rebalance's AAA sell (risk.order.released), as read_engine_log keeps it."""
    payload = release(cid or SOLD, tag=REBALANCE, side="sell", quantity=quantity, reducing=True, scale=scale)
    payload["send"] = send
    return ReleasedOutput(sequence, payload)


def log_of(inputs, configuration_hash="hash", released=None):
    released = (sell_release(),) if released is None else tuple(released)
    return EngineLog(configuration_hash, "strategy-version", tuple(inputs), len(inputs) + 1, released)


def limit_check(lim, inputs, released=None):
    return limits.LimitCheck(lambda journal_hash: lim, lambda: log_of(inputs, released=released))


def bar_input(seq, instrument, close, period_end):
    view = {"open": close, "high": close, "low": close, "close": close, "volume": 1000.0}
    payload = {"instrument_id": instrument, "period_end": period_end, "raw": dict(view, view="raw"),
               "split_adjusted": dict(view, view="split_adjusted")}
    return CommittedInput("in:%d" % seq, "market.bar.completed", 1, seq, payload)


# The baskets the engine's sum is held to as well (internal/orderplan's
# TestCommittedAgreesWithTheSharedCashFixture).
COMMITTED_CASH = Path(__file__).resolve().parents[3] / "internal" / "orderplan" / "testdata" / "committed_cash.json"


class CommittedCash(unittest.TestCase):
    """An IRA's buys are held to its cash by the engine's sum, made here independently (ADR 0026 point 3).

    Each buy's worst-case cost is added in release order and the sum
    compared with the cash the buy phase started from, as
    orderplan.Committed does; the cash is never counted down.
    """

    def basket(self, buys, cash, max_fees=2.0, sells=(), cash_rule="total-cash", later=(), scale=0):
        """The check, the releases in order and the report that released them, for an IRA holding cash and sells."""
        inputs, sold = [], []
        names = ["S%02d" % i for i in range(max(len(sells), 1))]
        inputs.append(snapshot_input(1, DECIDED, net=1e7, positions=[(n, 1000) for n in names], total=cash,
                                     scale=scale))
        for name in names:
            inputs.append(bar_input(len(inputs) + 1, name, 1.0, DECIDED))
        releases = []
        for i, (quantity, limit) in enumerate(buys):
            instrument = "B%02d" % i
            payload = release("c%d" % i, tag=REBALANCE, instrument=instrument, quantity=quantity,
                              reference=limit / 1.05, scale=scale)
            payload["limit_price"] = limit
            releases.append(payload)
            inputs.append(mark_input(len(inputs) + 1, instrument, limit / 1.05, DECIDED))
        for name, (quantity, price, commission) in zip(names, sells):
            cid = client_order_id(REBALANCE, name, "sell")
            sold.append(sell_release(quantity=quantity, cid=cid, scale=scale))
            inputs.append(fill_input(len(inputs) + 1, cid, name, quantity, price, commission, "2030-01-07T15:00:00Z",
                                     scale=scale))
        last = len(inputs) + 1
        report = report_trigger(last, client_order_id(REBALANCE, names[0], "sell"), "2030-01-07T15:30:00Z",
                                instrument=names[0])
        inputs += [make(last + 1 + i) for i, make in enumerate(later)]
        lim = ira_limits(max_order_fraction=1.0, cash_rule=cash_rule, max_fees_per_order=max_fees)
        return limit_check(lim, inputs, released=sold), releases, report

    def fits(self, checker, releases, report, order):
        try:
            checker(order, releases, report)
        except LimitRefused as err:
            self.assertEqual(err.limit, "cash", err)
            return False
        return True

    def test_the_check_answers_each_shared_basket_as_the_engines_sum_does(self):
        cases = json.loads(COMMITTED_CASH.read_text(encoding="utf-8"))
        self.assertTrue(cases)
        for case in cases:
            with self.subTest(case["name"]):
                self.assertEqual(len(case["fits"]), len(case["buys"]))
                checker, releases, report = self.basket(
                    [(b["quantity"], b["limit_price"]) for b in case["buys"]], case["cash"], case["max_fees"],
                    [(s["quantity"], s["price"], s["commission"]) for s in case["sells"]],
                    scale=case.get("quantity_scale", 0))
                released = []  # the engine releases only the buys that fit
                for order, want in zip(releases, case["fits"]):
                    self.assertEqual(self.fits(checker, released + [order], report, order), want, order)
                    if want:
                        released.append(order)

    def test_one_cent_over_is_refused_and_the_refusal_states_what_was_compared(self):
        checker, releases, report = self.basket([(23, 121.43), (18, 187.20)], 6166.48)
        checker(releases[0], releases, report)
        with self.assertRaises(LimitRefused) as refused:
            checker(releases[1], releases, report)
        self.assertEqual(str(refused.exception), "adapter-limit:cash: buy cost 3371.6 with the 2794.8900000000003 of the "
                         "buys released before it is above the cash available 6166.48")

    def test_a_fill_commission_or_snapshot_after_the_release_changes_nothing(self):
        # The first buy's fill and a snapshot without its cost, journalled
        # after the report: its cost is counted once, as its release's.
        later = [lambda seq: fill_input(seq, "c0", "B00", 23, 121.43, 2.0, "2030-01-07T15:31:00Z", side="buy"),
                 lambda seq: snapshot_input(seq, DECIDED, net=1e7, total=3371.60)]
        for cash, want in ((6166.49, True), (6166.48, False)):
            with self.subTest(cash=cash):
                checker, releases, report = self.basket([(23, 121.43), (18, 187.20)], cash, later=later)
                self.assertIs(self.fits(checker, releases, report, releases[1]), want)

    def test_a_fractional_buys_cost_is_its_exact_product_rounded_up_to_the_cent_plus_fees(self):
        # ADR 0026, "Per-execution rounding reserve": the whole quantity at
        # the limit, rounded up to cents, plus the order's fees.
        for units, limit, fees, want in ((1000, 30.3, 0.0, 3.03), (1000, 30.3, 1.0, 4.03),
                                         (12501, 10.0, 0.0, 12.51), (1, 0.01, 0.0, 0.01), (10000, 10.0, 0.35, 10.35)):
            with self.subTest(units=units, limit=limit, fees=fees):
                order = limits.order_from_release(dict(release("c1", quantity=units, scale=10000), limit_price=limit))
                cost = limits._cost(order, ira_limits(max_fees_per_order=fees))
                self.assertEqual(cost, want)

    def test_a_fractional_cost_that_is_not_finite_or_cannot_be_read_never_passes(self):
        lim = ira_limits(max_order_fraction=1.0)
        order = limits.order_from_release(release("c1", quantity=1000, scale=10000))
        check(order, lim, account(), orders_in_decision=1, at=NOW)
        for fees in (math.nan, math.inf, -math.inf):
            with self.subTest(fees=fees), self.assertRaisesRegex(LimitRefused, "adapter-limit:cash"):
                check(order, replace(lim, max_fees_per_order=fees), account(), orders_in_decision=1, at=NOW)
        huge = limits.order_from_release(dict(release("c1", quantity=1000000, scale=10000), limit_price=1.7e308))
        with self.assertRaisesRegex(LimitRefused, "adapter-limit:cash"):
            check(huge, lim, account(net_liquidation=1e7), orders_in_decision=1, at=NOW)
        for limit in (math.nan, math.inf, "30.3", None):
            unread = limits.order_from_release(dict(release("c1", quantity=1000, scale=10000), limit_price=limit))
            with self.subTest(limit=limit):
                with self.assertRaisesRegex(LimitRefused, "adapter-limit:release-figures"):
                    check(unread, lim, account(), orders_in_decision=1, at=NOW)
                with self.assertRaisesRegex(LimitRefused, "adapter-limit:cash"):
                    check(order, lim, account(), orders_in_decision=1, at=NOW, prior=[unread])

    def test_cash_or_a_cost_that_is_not_finite_never_passes(self):
        first, second = buy(1, instrument_id="BBB"), buy(1, client_order_id="c2")
        lim = ira_limits(max_order_fraction=1.0)
        cases = [("cash", cash, lim, account(cash=cash), ()) for cash in (math.nan, math.inf, -math.inf, None)]
        cases += [("fees", fees, ira_limits(max_order_fraction=1.0, max_fees_per_order=fees), account(), ())
                  for fees in (math.nan, math.inf, -math.inf)]
        cases += [("an earlier buy's limit", limit, lim, account(), (replace(first, limit_price=limit),))
                  for limit in (None, math.nan, math.inf)]
        for name, value, values, acct, prior in cases:
            with self.subTest(name, value=value):
                with self.assertRaises(LimitRefused) as refused:
                    check(second, values, acct, orders_in_decision=1, at=NOW, prior=prior)
                self.assertEqual(refused.exception.limit, "cash")


if __name__ == "__main__":
    unittest.main()
