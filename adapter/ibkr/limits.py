"""The adapter's own check of the hard limits before an order is handed to IBKR (ADR 0026 point 3).

ADR 0026 point 3: the adapter checks the same values, from the same hashed
configuration, before calling IBKR. The engine checks every limit first, so
a refusal here only fires on a defect in the order path. It is answered by
stopping at that order and paging, never by sending it: LimitRefused is an
UnsendableOrder, so the relay records the refusal with the limit's name
before any write-ahead mark and stops until the owner retires the order
with the relay's retire command (ADR 0026 point 3, "how the adapter's check
is built"; docs/manual/momentum.md, "Hard limits").

Checked here: order size as a share of V, the price band, orders per
decision, exposure (IRA 100% with buy cost within cash under D5; the joint
account's 150% for an order that increases exposure) and the release's
risk-reducing flag against the adapter's own classification.

The order is valued the way the engine valued it: from the newest account
snapshot and IBKR marks journalled at or before the input whose reply
released it, their age measured with MaxSnapshotAge at that input's
event_time, the engine's decision time (the session's close for a
decision, the snapshot's as-of for a sale, as risklimit.Book.At values
it). Never at the input's recorded_at, which for a close delivered the
next morning is hours after the decision, and never at the wall clock. Freshness
at send time is the sender's pre-send clock check, not this module's
(docs/manual/momentum.md, "Hard limits"). Broker
holding, snapshot freshness for sells, the kill switch and the journalled
decision check need journal state the adapter does not hold; they stay
engine-only.

The module is pure: every input is passed in, nothing is read from IBKR.
"""
import re
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from decimal import Decimal
from typing import Mapping, Optional

from quantities import shares
from sender import UnsendableOrder

# The limit names a refusal carries, as "adapter-limit:<name>".
MAX_ORDER_FRACTION = "max-order-fraction"
PRICE_BAND = "price-band"
MAX_ORDERS_PER_DECISION = "max-orders-per-decision"
MAX_EXPOSURE = "max-exposure"
CASH = "cash"
RISK_REDUCING_FLAG = "risk-reducing-flag"
MARK_UNAVAILABLE = "mark-unavailable"
NET_LIQUIDATION_UNAVAILABLE = "net-liquidation-unavailable"
CONFIGURATION = "configuration"

# The engine-log inputs the account is read from (snapshot.py's types).
ACCOUNT_SNAPSHOT_TYPE = "account.snapshot"
MARK_TYPE = "market.mark.recorded"
# The configuration's D5 cash rules and the snapshot field each reads.
CASH_FIELDS = {"settled-cash": "settled_cash", "total-cash": "total_cash"}


class LimitRefused(UnsendableOrder):
    """An order outside a hard limit: never sent; the adapter stops at it (ADR 0026 point 3).

    limit is one of this module's limit names; the message begins
    "adapter-limit:<limit>".
    """

    def __init__(self, limit, detail):
        super().__init__("adapter-limit:{}: {}".format(limit, detail))
        self.limit = limit


@dataclass(frozen=True)
class Limits:
    """The limit values of the engine's hashed configuration (ADR 0026 point 3).

    max_exposure, max_orders_per_decision, max_order_fraction and price_band
    are the configuration's limits; max_snapshot_age and max_fees_per_order
    its execution values. cash_account is true for an IRA, whose buys are
    bounded by cash under D5; cash_rule is the configuration's D5 cash rule.
    """
    max_exposure: float
    max_orders_per_decision: int
    max_order_fraction: float
    price_band: float
    max_snapshot_age: timedelta
    cash_account: bool
    max_fees_per_order: float = 0.0
    cash_rule: str = ""


@dataclass(frozen=True)
class Account:
    """The latest account snapshot the adapter holds: V, cash, holdings and IBKR marks, as of one time.

    net_liquidation or cash is None when the snapshot does not carry it.
    """
    net_liquidation: Optional[float]
    cash: Optional[float]
    holdings: Mapping[str, Decimal] = field(default_factory=dict)
    marks: Mapping[str, float] = field(default_factory=dict)
    as_of: Optional[datetime] = None


@dataclass(frozen=True)
class Order:
    """One released order in shares: side is "buy" or "sell"; tag names its decision."""
    client_order_id: str
    tag: str
    instrument_id: str
    side: str
    quantity: Decimal
    limit_price: float
    reference_price: float
    risk_reducing: bool


def is_risk_reducing(order, account):
    """The adapter's own classification: a sell of no more than the latest snapshot's holding (ADR 0026 point 3)."""
    if order.side != "sell":
        return False
    return order.quantity <= Decimal(account.holdings.get(order.instrument_id, 0))


def orders_per_decision(orders, account):
    """Count the non-risk-reducing orders of each decision, grouped by tag (ADR 0026 point 3: risk-reducing orders are not counted toward N).

    An order is left uncounted only when its release says risk-reducing and
    the adapter agrees, or has no snapshot to classify from (check's rule).
    """
    counts = {}
    for order in orders:
        agreed = order.risk_reducing and (account.as_of is None or is_risk_reducing(order, account))
        if not agreed:
            counts[order.tag] = counts.get(order.tag, 0) + 1
    return counts


def _fresh(account, limits, at):
    """The snapshot is no older at `at` than max_snapshot_age, and not taken after it (ADR 0019: stale is never fresh)."""
    if account.as_of is None or at is None:
        return False
    age = at - account.as_of
    return timedelta(0) <= age <= limits.max_snapshot_age


def check(order, limits, account, orders_in_decision, at):
    """Raise LimitRefused if order is outside a hard limit, else return None (ADR 0026 point 3).

    orders_in_decision is orders_per_decision's count for order.tag; at is
    the triggering input's event_time (the engine's decision time), None
    when it cannot be read. A
    risk-reducing order is exempt from orders per decision, order size, the
    price band and exposure, and needs no mark or V (ADR 0026 point 3,
    "Risk-reducing orders ... are exempt from the order count, order size
    and price band"). A snapshot older at `at` than max_snapshot_age, or
    taken after it, gives no V and no mark.

    Only a release that says risk-reducing when the adapter classifies the
    order otherwise is refused for the flag. A release that says increasing
    gets the increasing checks: the engine judges against the broker holding
    net of working sells, so it may call increasing a sell the snapshot
    alone would call reducing, and the stricter answer stands. With no
    snapshot to classify from, a sell the release calls risk-reducing is
    exempt, so the sale back to 98% is never stopped here.
    """
    if order.risk_reducing:
        if order.side != "sell":
            raise LimitRefused(RISK_REDUCING_FLAG, "the release says risk_reducing but {} {} {} is a buy".format(
                order.side, order.quantity, order.instrument_id))
        if account.as_of is not None and not is_risk_reducing(order, account):
            raise LimitRefused(RISK_REDUCING_FLAG, "the release says risk_reducing but the adapter classifies {} {} {} "
                               "as increasing".format(order.side, order.quantity, order.instrument_id))
        return
    fresh = _fresh(account, limits, at)
    value = account.net_liquidation if fresh else None
    if value is None or value <= 0:
        raise LimitRefused(NET_LIQUIDATION_UNAVAILABLE, "no net liquidation from a snapshot within {} of the "
                           "triggering input".format(limits.max_snapshot_age))
    size = abs(float(order.quantity) * order.reference_price) / value
    if size > limits.max_order_fraction:
        raise LimitRefused(MAX_ORDER_FRACTION, "order is {:.6f} of V, above {}".format(size, limits.max_order_fraction))
    mark = account.marks.get(order.instrument_id) if fresh else None
    if mark is None or mark <= 0:
        raise LimitRefused(MARK_UNAVAILABLE, "no IBKR mark for {} within {}".format(
            order.instrument_id, limits.max_snapshot_age))
    if abs(order.reference_price - mark) > limits.price_band * mark:
        raise LimitRefused(PRICE_BAND, "reference price {} is outside {} of the mark {}".format(
            order.reference_price, limits.price_band, mark))
    if order.side == "buy" and orders_in_decision > limits.max_orders_per_decision:
        raise LimitRefused(MAX_ORDERS_PER_DECISION, "decision {} has {} orders, above {}".format(
            order.tag, orders_in_decision, limits.max_orders_per_decision))
    if order.side == "buy":
        held = 0.0
        for instrument, quantity in account.holdings.items():
            if quantity == 0:
                continue  # adds nothing to exposure, as in the engine's valuation
            price = order.reference_price if instrument == order.instrument_id else account.marks.get(instrument)
            if price is None:
                raise LimitRefused(MARK_UNAVAILABLE, "no IBKR mark for held {}".format(instrument))
            held += abs(float(quantity)) * price
        after = (held + float(order.quantity) * order.reference_price) / value
        if after > limits.max_exposure:
            raise LimitRefused(MAX_EXPOSURE, "exposure after the order is {:.6f}, above {}".format(after, limits.max_exposure))
        if limits.cash_account:
            cost = float(order.quantity) * order.limit_price + limits.max_fees_per_order
            if account.cash is None or cost > account.cash:
                raise LimitRefused(CASH, "buy cost {} is above the cash available {}".format(cost, account.cash))


_STAMP = re.compile(r"^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d+))?(Z|[+-]\d\d:\d\d)$")


def _time(stamp):
    """An RFC 3339 time as the engine writes it (nanoseconds allowed), or None if it is not one."""
    match = _STAMP.match(stamp) if isinstance(stamp, str) else None
    if match is None:
        return None
    base, fraction, zone = match.groups()
    text = base + ("." + (fraction + "000000")[:6] if fraction else "") + ("+00:00" if zone == "Z" else zone)
    try:
        return datetime.fromisoformat(text).astimezone(timezone.utc)
    except ValueError:
        return None


def _number(value):
    if isinstance(value, bool) or not isinstance(value, (int, float, Decimal)):
        return None
    return float(value)


def order_from_release(payload):
    """The Order a released order's payload (risk.order.released) describes, its quantity in shares."""
    figures = payload.get("figures") or {}
    return Order(client_order_id=payload.get("client_order_id"), tag=payload.get("tag"),
                 instrument_id=payload.get("instrument_id"), side=payload.get("side"),
                 quantity=shares(payload.get("quantity"), payload.get("quantity_scale", 0)),
                 limit_price=float(payload.get("limit_price")), reference_price=float(figures.get("reference_price")),
                 risk_reducing=figures.get("risk_reducing") is True)


def account_from_inputs(inputs, cash_rule, when=None, max_age=None, through=None):
    """The Account the engine log's committed inputs give: its latest account snapshot and IBKR marks.

    With through given, only inputs of that sequence or earlier are read:
    the snapshot and marks journalled at or before the triggering input,
    the ones the engine decided on. A mark is IBKR's last price when it
    carries one, else its price, as the engine's band compares (ADR 0026
    point 3, amended 2026-10-18); with when and max_age given, a mark older at
    `when` than max_age is left out. cash is the
    snapshot's cash under the configuration's D5 cash rule, None for any
    other rule or when the snapshot does not carry it.
    """
    snapshot, marks = None, {}
    for item in sorted(inputs, key=lambda i: i.sequence):
        if through is not None and item.sequence > through:
            break
        payload = item.payload if isinstance(item.payload, dict) else {}
        if item.event_type == ACCOUNT_SNAPSHOT_TYPE:
            snapshot = payload
        elif item.event_type == MARK_TYPE:
            at = _time(payload.get("as_of"))
            price = payload.get("broker_last") if payload.get("broker_last_set") is True else payload.get("price")
            price = _number(price)
            if at is None or price is None:
                continue
            if when is not None and max_age is not None and when - at > max_age:
                marks.pop(payload.get("instrument_id"), None)
                continue
            marks[payload.get("instrument_id")] = price
    if snapshot is None:
        return Account(net_liquidation=None, cash=None, holdings={}, marks=marks, as_of=None)
    scale = snapshot.get("quantity_scale", 0)
    holdings = {}
    for position in snapshot.get("positions") or ():
        holdings[position.get("instrument_id")] = shares(position.get("quantity"), scale)
    cash_field = CASH_FIELDS.get(cash_rule)
    return Account(net_liquidation=_number(snapshot.get("net_liquidation")),
                   cash=_number(snapshot.get(cash_field)) if cash_field else None,
                   holdings=holdings, marks=marks, as_of=_time(snapshot.get("as_of")))


class LimitCheck:
    """The relay's limit check (relay.Relay's limit_check): each release checked against the limits before it is built.

    load returns the Limits of the engine's hashed configuration, read and
    hash-checked afresh at each check (engine_config.load_limits), or raises
    engine_config.ConfigurationRefused; with no load (no --engine-config),
    or a load that refuses, every order is refused: the adapter sends
    nothing (fail closed). read_inputs returns the engine log's committed
    inputs. Each call is given the input whose reply carried the release,
    as the relay sent it: its sequence bounds the inputs read and its
    event_time, the engine's decision time, is the time freshness is
    measured at (ADR 0026 point 3: the order is valued as the engine valued
    it). Its recorded_at is never used: a close delivered the next morning
    is recorded hours after its decision, and measuring there refused every
    such order. A trigger without a readable sequence and event_time has no
    qualifying snapshot, so a buy is refused and a risk-reducing sell
    exempt. No wall clock is read.
    """

    def __init__(self, load, read_inputs):
        self._load = load
        self._read_inputs = read_inputs

    def __call__(self, payload, releases, trigger):
        from engine_config import ConfigurationRefused
        if self._load is None:
            raise LimitRefused(CONFIGURATION, "no engine configuration was given (--engine-config), so nothing is sent")
        try:
            limits = self._load()
        except ConfigurationRefused as err:
            raise LimitRefused(CONFIGURATION, "the engine's configuration cannot be used, so nothing is sent: {}".format(
                err)) from None
        trigger = trigger if isinstance(trigger, dict) else {}
        sequence = trigger.get("sequence")
        at = _time(trigger.get("event_time"))
        if isinstance(sequence, bool) or not isinstance(sequence, int) or at is None:
            account = Account(net_liquidation=None, cash=None)
        else:
            account = account_from_inputs(self._read_inputs(), limits.cash_rule, when=at,
                                          max_age=limits.max_snapshot_age, through=sequence)
        try:
            order = order_from_release(payload)
            counts = orders_per_decision([order_from_release(r) for r in releases], account)
        except (TypeError, ValueError) as err:
            raise LimitRefused(CONFIGURATION, "the release cannot be read for the limit check: {}".format(err)) from None
        check(order, limits, account, counts.get(order.tag, 0), at)
