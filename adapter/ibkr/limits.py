"""The adapter's own check of the hard limits before an order is handed to IBKR (ADR 0026 point 3).

ADR 0026 point 3: the adapter checks the same values, from the same hashed
configuration, before calling IBKR. The engine checks every limit first, so
a refusal here only fires on a defect in the order path. It is answered by
stopping at that order and paging, never by sending it: LimitRefused is an
UnsendableOrder, so the relay records the refusal with the limit's name
before any write-ahead mark and stops until the owner retires the order
with the relay's retire command (ADR 0026 point 3, "how the adapter's check
is built"; docs/manual/momentum.md, "The hard limits in plain words").

Checked here: order size as a share of V, the price band, orders per
decision, exposure (IRA 100% with buy cost within cash under D5; the joint
account's 150% for an order that increases exposure) and the release's
risk-reducing flag against the adapter's own classification. As the
engine's gate does (risklimit.Gate.Check), each order released earlier in
the same reply moves the book the next is checked against: its shares, at
its reference price, and an IRA buy's worst-case cost committed against the
cash: the costs are added in release order and their sum compared with the
cash the reply started from, this module's own making of the engine's sum
(orderplan.Committed). The engine also holds back its rounding slack, cash
buffer and cash a newer snapshot shows gone; this check does not, so it is
the looser of the two. Every other holding is valued at its session's raw
close, the engine's reference price, never IBKR's last price, which only
the price band compares.

The order is valued the way the engine valued it: from the newest account
snapshot and IBKR marks journalled at or before the input whose reply
released it, their age measured with MaxSnapshotAge at that input's
event_time, the engine's decision time (the session's close for a
decision, the snapshot's as-of for a sale, as risklimit.Book.At values
it). Never at the input's recorded_at, which for a close delivered the
next morning is hours after the decision, and never at the wall clock. An
IRA buy phase released by the last sell's fill or terminal report is valued
at the decision time its tag names instead (decision_account), from the
snapshot as of that close, and only on the first session after it
(stale-decision otherwise). Freshness
at send time is the sender's pre-send clock check, not this module's
(docs/manual/momentum.md, "The hard limits in plain words"). Broker
holding, snapshot freshness for sells, the kill switch and the journalled
decision check need journal state the adapter does not hold; they stay
engine-only.

The module is pure: every input is passed in, nothing is read from IBKR.
"""
import hashlib
import math
import re
from dataclasses import dataclass, field, replace
from datetime import datetime, timedelta, timezone
from decimal import ROUND_DOWN, Decimal
from fractions import Fraction
from typing import Mapping, Optional

from quantities import SCALE, shares
from relay import FILL_TYPE, LIFECYCLE_TERMINAL, LIFECYCLE_TYPE, RETIRED_TYPE, SESSION_ZONE, _shown_id
from sender import UnsendableOrder
from wire import kinds, marketdata_module

# The limit names a refusal carries, as "adapter-limit:<name>".
MAX_ORDER_FRACTION = "max-order-fraction"
PRICE_BAND = "price-band"
MAX_ORDERS_PER_DECISION = "max-orders-per-decision"
MAX_EXPOSURE = "max-exposure"
CASH = "cash"
RISK_REDUCING_FLAG = "risk-reducing-flag"
MARK_UNAVAILABLE = "mark-unavailable"
NET_LIQUIDATION_UNAVAILABLE = "net-liquidation-unavailable"
UNVALUED_HOLDING = "unvalued-holding"
RELEASE_FIGURES = "release-figures"
CONFIGURATION = "configuration"
STALE_DECISION = "stale-decision"
SELL_FILLS = "sell-fills"

# The engine-log inputs the account is read from.
ACCOUNT_SNAPSHOT_TYPE = kinds.ACCOUNT_SNAPSHOT[0]
MARK_TYPE = kinds.MARK[0]
BAR_TYPE = kinds.BAR[0]
# The status of a cancelled order, or of a DAY order that expired
# (internal/event, OrderLifecycleStatusCanceled).
CANCELED = "canceled"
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


class ConfigurationUnusable(Exception):
    """The engine's configuration cannot be used, so nothing is sent: the file is at fault, never the order (ADR 0026 point 3).

    Not an UnsendableOrder: the order may be sound, so it is not the
    owner's to retire. The message says to fix --engine-config and start
    the adapter again (ADR 0026, note of 2026-12-12, item 2: a file it
    cannot read, or a hash that differs, refuses every order).
    """

    def __init__(self, detail):
        super().__init__("adapter-limit:{}: {}; nothing is sent. Point --engine-config at the file the engine runs "
                         "with as -config and start the adapter again; do not retire the order, which is not at "
                         "fault".format(CONFIGURATION, detail))
        self.limit = CONFIGURATION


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
    """The latest account snapshot the adapter holds: V, cash, holdings, IBKR marks and raw closes, as of one time.

    net_liquidation or cash is None when the snapshot does not carry a
    finite one. marks are what the price band compares; closes, each
    instrument's latest raw close, are what a holding is valued at.
    committed is the worst-case cost of the IRA buys the reply released
    before the order being checked, added in release order. cash is never
    reduced by it: counting the cash down rounds differently in the last
    bits from the engine's sum (orderplan.Committed), and would refuse the
    last buy of a basket that costs exactly its cash.
    """
    net_liquidation: Optional[float]
    cash: Optional[float]
    holdings: Mapping[str, Decimal] = field(default_factory=dict)
    marks: Mapping[str, float] = field(default_factory=dict)
    as_of: Optional[datetime] = None
    closes: Mapping[str, float] = field(default_factory=dict)
    committed: float = 0.0


@dataclass(frozen=True)
class Order:
    """One released order in shares: side is "buy" or "sell"; tag names its decision.

    limit_price or reference_price is None when the release carries no
    finite positive one: only an order that is not risk-reducing needs them.
    quantity_scale is the release's: 0 for whole shares, 10000 for D7-F.
    """
    client_order_id: str
    tag: str
    instrument_id: str
    side: str
    quantity: Decimal
    limit_price: Optional[float]
    reference_price: Optional[float]
    risk_reducing: bool
    quantity_scale: int = 0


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


def _positive(value):
    return value is not None and math.isfinite(value) and value > 0


def _cost(order, limits):
    """An IRA buy's worst-case cost: its quantity at its limit price, plus the most fees an order may cost.

    A fractional (D7-F) buy's exact decimal product is rounded up to the
    cent before the fees are added, never below what it can cost (ADR 0026,
    "Per-execution rounding reserve"); a whole-share buy's is the float
    product (D7-L). The engine's rounding slack is not added: only the
    engine applies it. A cost that is not finite is infinite, so no cash
    covers it (fail closed).
    """
    if order.quantity_scale != SCALE:
        return float(order.quantity) * order.limit_price + limits.max_fees_per_order
    if not math.isfinite(limits.max_fees_per_order):
        return math.inf
    # Fractions, so no digit is lost to a decimal context before the rounding.
    cents = math.ceil(Fraction(repr(order.limit_price)) * Fraction(order.quantity) * 100)
    try:
        return float(Fraction(cents, 100) + Fraction(repr(limits.max_fees_per_order)))
    except OverflowError:
        return math.inf


def _after(account, order, limits):
    """The account the next order of the reply is checked against, once order is released (risklimit.Gate.Check)."""
    holdings = dict(account.holdings)
    held = Decimal(holdings.get(order.instrument_id, 0))
    holdings[order.instrument_id] = held - order.quantity if order.side == "sell" else held + order.quantity
    closes, committed = dict(account.closes), account.committed
    if _positive(order.reference_price):
        closes[order.instrument_id] = order.reference_price
    if order.side == "buy" and limits.cash_account:
        # A buy with no limit price to cost it at leaves room for no other (fail closed).
        committed += _cost(order, limits) if _positive(order.limit_price) else math.inf
    return replace(account, holdings=holdings, closes=closes, committed=committed)


def _within_cash(account, cost):
    """Whether a buy of this worst-case cost, added to what is committed, is within the cash (ADR 0026 point 3: "buy cost <= cash available under D5").

    The comparison is exact, with no tolerance. Cash, a cost or a sum that
    is unknown, NaN or infinite is never within it (fail closed).
    """
    total = account.committed + cost
    return (account.cash is not None and math.isfinite(account.cash) and math.isfinite(total)
            and total <= account.cash)


def check(order, limits, account, orders_in_decision, at, prior=()):
    """Raise LimitRefused if order is outside a hard limit, else return None (ADR 0026 point 3).

    orders_in_decision is orders_per_decision's count for order.tag; at is
    the triggering input's event_time (the engine's decision time), None
    when it cannot be read; prior are the orders released before this one
    in the same reply, in order, each of which moves the book this one is
    checked against, as the engine's running book does (risklimit.Gate.Check:
    "A released order moves the book the next order is checked against").
    A risk-reducing order is exempt from orders per decision, order size,
    the price band and exposure, and needs no mark, V or price (ADR 0026
    point 3, "Risk-reducing orders ... are exempt from the order count,
    order size and price band"). A snapshot older at `at` than
    max_snapshot_age, or taken after it, gives no V and no mark.

    Only a release that says risk-reducing when the adapter classifies the
    order otherwise is refused for the flag. A release that says increasing
    gets the increasing checks: the engine judges against the broker holding
    net of working sells, so it may call increasing a sell the snapshot
    alone would call reducing, and the stricter answer stands. With no
    snapshot to classify from, a sell the release calls risk-reducing is
    exempt, so the sale back to 98% is never stopped here.

    Every other holding is valued at its raw close (account.closes), the
    engine's reference price, or at the reference price of the latest order
    of the reply on it; one with none is refused as unvalued, as the
    engine's gate refuses it. NaN, infinite and non-positive figures where a
    positive finite one is required are refused (fail closed).
    """
    if account.as_of is not None:
        for earlier in prior:
            account = _after(account, earlier, limits)
    if order.risk_reducing:
        if order.side != "sell":
            raise LimitRefused(RISK_REDUCING_FLAG, "the release says risk_reducing but {} {} {} is a buy".format(
                order.side, order.quantity, order.instrument_id))
        if account.as_of is not None and not is_risk_reducing(order, account):
            raise LimitRefused(RISK_REDUCING_FLAG, "the release says risk_reducing but the adapter classifies {} {} {} "
                               "as increasing".format(order.side, order.quantity, order.instrument_id))
        return
    if not _positive(order.reference_price) or not _positive(order.limit_price):
        raise LimitRefused(RELEASE_FIGURES, "the release of {} carries no finite positive reference price ({}) and "
                           "limit price ({})".format(order.client_order_id, order.reference_price, order.limit_price))
    fresh = _fresh(account, limits, at)
    value = account.net_liquidation if fresh else None
    if not _positive(value):
        raise LimitRefused(NET_LIQUIDATION_UNAVAILABLE, "no net liquidation from a snapshot within {} of the "
                           "triggering input".format(limits.max_snapshot_age))
    size = abs(float(order.quantity) * order.reference_price) / value
    if size > limits.max_order_fraction:
        raise LimitRefused(MAX_ORDER_FRACTION, "order is {:.6f} of V, above {}".format(size, limits.max_order_fraction))
    mark = account.marks.get(order.instrument_id) if fresh else None
    if not _positive(mark):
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
            price = order.reference_price if instrument == order.instrument_id else account.closes.get(instrument)
            if not _positive(price):
                raise LimitRefused(UNVALUED_HOLDING, "held {} has no close to value it at".format(instrument))
            held += abs(float(quantity)) * price
        after = (held + float(order.quantity) * order.reference_price) / value
        if after > limits.max_exposure:
            raise LimitRefused(MAX_EXPOSURE, "exposure after the order is {:.6f}, above {}".format(after, limits.max_exposure))
        if limits.cash_account:
            cost = _cost(order, limits)
            if not _within_cash(account, cost):
                earlier = (" with the {} of the buys released before it".format(account.committed)
                           if account.committed else "")
                raise LimitRefused(CASH, "buy cost {}{} is above the cash available {}".format(
                    cost, earlier, account.cash))


# A rebalance's tag, "targets-decided:<account>:<decision time>"
# (targetweight.decisionID); a withheld session's "missed" tag names none.
_DECISION_TAG = re.compile(r"^targets-decided:([^:]+):(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d))$")


def client_order_id(tag, instrument_id, phase):
    """An order's client ID as the engine derives it (orderplan.ClientOrderID; ADR 0026 point 2, "Order identity")."""
    digest = hashlib.sha256((tag + "\x00" + instrument_id + "\x00" + phase).encode()).hexdigest()
    return "tw-" + digest[:24]


def decision_time(tag):
    """The decision time a rebalance's tag names, or None when it names none."""
    match = _DECISION_TAG.match(tag) if isinstance(tag, str) else None
    return _time(match.group(2)) if match else None


def _reported(trigger):
    """The payload of a fill or terminal lifecycle report, as the relay sent it, else None (relay._reported_order)."""
    payload = trigger.get("payload")
    payload = payload if isinstance(payload, dict) else {}
    if trigger.get("type") == FILL_TYPE or (trigger.get("type") == LIFECYCLE_TYPE
                                            and payload.get("status") in LIFECYCLE_TERMINAL):
        return payload
    return None


def _first_session_after(decided):
    """The New York date of the first NYSE session after the decision's, or None when the calendar cannot say."""
    calendar = marketdata_module("nyse_calendar")
    try:
        return calendar.sessions_after(decided.astimezone(SESSION_ZONE).date(), 1)[0]
    except (calendar.OutOfRange, OverflowError):
        return None


def _session_date(at):
    """The New York date of at, or None when it is past the range a date can hold."""
    try:
        return at.astimezone(SESSION_ZONE).date()
    except OverflowError:
        return None


def _decided(order, trigger, report):
    """The decision time a buy phase released by a report is valued at, or LimitRefused(STALE_DECISION).

    ADR 0026 point 3, "how the adapter's check is built", item 3: the
    report must be on a sell of the same rebalance (its client ID derived
    from the release's tag) and fall on the New York date of the first
    session after the decision, when the engine sends the buys. Anything
    else, or anything that cannot be read or dated, is refused.
    """
    decided = decision_time(order.tag)
    if decided is None:
        raise LimitRefused(STALE_DECISION, "the release of {} was made by a report, and its tag {!r} names no "
                           "decision time".format(order.client_order_id, order.tag))
    cid, instrument = report.get("client_order_id"), report.get("instrument_id")
    if (report.get("side") != "sell" or not isinstance(instrument, str)
            or client_order_id(order.tag, instrument, "sell") != cid):
        raise LimitRefused(STALE_DECISION, "the report releasing {} is not on a sell of the rebalance {}".format(
            order.client_order_id, order.tag))
    at, first = _time(trigger.get("event_time")), _first_session_after(decided)
    if first is None:
        raise LimitRefused(STALE_DECISION, "the first session after the decision {} cannot be determined from the "
                           "NYSE calendar".format(order.tag))
    if at is None or _session_date(at) != first:
        raise LimitRefused(STALE_DECISION, "the report releasing {} is at {}, not on {}, the first session after "
                           "the decision {}".format(order.client_order_id, trigger.get("event_time"), first, order.tag))
    return decided


def decision_account(inputs, cash_rule, decided, tag, max_age, through, released, released_at):
    """The Account a buy phase released by a report is checked against (ADR 0026 point 3).

    The snapshot is the newest journalled through the trigger whose as-of is
    the decision time exactly (the engine's staleSnapshot rule), its marks
    as account_from_inputs reads them with the decision time as when, and
    each other holding valued at its raw close of a bar ending at or before
    the decision, the decision's own prices (momentumRun's reb.prices), never
    a later bar journalled before the report. Its holdings are net of the
    rebalance's sell fills journalled after it up to the trigger, the
    trigger's own fill included. Under the total-cash rule only, its cash is
    plus their proceeds, quantity times price rounded down to cents for a
    fractional quantity, less commission (event.SaleProceeds); settled cash
    counts no proceeds, as the engine's budget does (momentumRun.applyFill;
    ADR 0026 point 2, D5). The proceeds are summed in the order journalled
    and their sum added to the snapshot's cash, as orderplan.Budget does:
    adding each to the cash rounds differently in the last bits, and would
    refuse a buy that costs exactly the cash.

    Each execution counts once, as event.OrderReports.Fill counts it: a fill
    ID read before, for the same execution, is a redelivery and adds
    nothing. The engine's log commits an input it refused, and marks it only
    from rules 1.43.0, so a fill it would refuse is judged here too: one
    reusing a fill ID for another execution, taking the
    snapshot's holding below zero, naming an order already ended by a
    terminal report or a retirement (execution.order.retired), another
    account or quantity scale, or one that cannot
    be read raises LimitRefused(SELL_FILLS) rather than be guessed at (fail
    closed).

    A cancellation the log marks as refused (relay.CommittedInput's refused)
    ends no order here, as it ended none for the engine (ADR 0026, note of
    2026-12-17 on this limit; docs/manual/engine.md, "When two sells carry one
    IBKR order ID"). The mark loosens nothing else: a rejection or a
    retirement so marked still ends its order, and what any such report says
    of the order's quantity, or its naming no order, still counts against a
    fill (below). A marked fill of the rebalance's sell raises
    LimitRefused(SELL_FILLS): IBKR may have made the trade, and the engine
    counted it in no book. So does a mark journalled through the trigger that
    cannot be read (damaged), whatever it stands beside.

    A sell's fills after the snapshot are bounded by its own release:
    released maps each client order ID the engine released to be sent
    (risk.order.released) by an input journalled through the trigger to its
    quantity in shares (released_quantities). A fill on a sell with no
    release there, or one taking the order past its released quantity,
    raises LimitRefused(SELL_FILLS), as the engine refuses a fill on an
    order it never released (event.OrderReports' open) or past its order's
    shares (event.OrderReports.Fill). A sell filled straight from PendingSubmit,
    which journals no lifecycle report (orders.STATUS_LIFECYCLE maps Filled
    to no status), is bounded so too. Its fills are also bounded by the
    order's quantity as its lifecycle reports journalled through the trigger
    give it (ADR 0022), the smallest where they differ and zero once any one
    cannot be read (fail closed).

    A lifecycle report journalled after the sell's first release, through
    the trigger, or a retirement journalled between the snapshot and a fill,
    whose client order ID names no order (_names_order) may be that sell's
    own smaller quantity or its end. Skipping it would net a fill the engine
    may have refused, counting less held and more cash, so the fill raises
    LimitRefused(SELL_FILLS). ADR 0026 point 3 ("how the adapter's check is
    built", item 3) does not list this case; it is read here as its "once
    any one cannot be read", for a report that may be any sell's. With no
    fill to count it changes nothing: the snapshot's holdings stand whole
    and no proceeds are added.

    released_at maps each order in released to the sequence of the input
    that first released it (first_releases). No report on a sell can be at
    or before it: the engine commits an input's group before it replies, the
    adapter sends an order only from that reply, and it journals IBKR's
    reports on the order as later inputs. So an earlier report that names no
    order is another order's, and never stops a later rebalance.
    """
    def decision_input(item):
        payload = item.payload if isinstance(item.payload, dict) else {}
        if item.event_type == ACCOUNT_SNAPSHOT_TYPE:
            return _time(payload.get("as_of")) == decided
        if item.event_type == BAR_TYPE:
            end = _time(payload.get("period_end"))
            return end is not None and end <= decided
        return True

    chosen = [item for item in inputs if decision_input(item)]
    account = account_from_inputs(chosen, cash_rule, when=decided, max_age=max_age, through=through)
    if account.as_of is None:
        return account
    snapshot = max((item for item in chosen if item.event_type == ACCOUNT_SNAPSHOT_TYPE and item.sequence <= through),
                   key=lambda item: item.sequence)
    after, scale = snapshot.sequence, snapshot.payload.get("quantity_scale", 0)
    match = _DECISION_TAG.match(tag)
    owner = match.group(1) if match else None
    holdings, proceeds = dict(account.holdings), 0.0
    seen, ended, filled = {}, set(), {}
    ordered, unnamed_report = _lifecycle_quantities(inputs, through)
    unnamed_retirement = False
    for item in sorted(inputs, key=lambda i: i.sequence):
        if item.sequence > through:
            break
        if item.damaged is not None:
            # The ID is shown masked and bounded (relay._shown_id, ADR 0028).
            raise LimitRefused(SELL_FILLS, "whether the engine counted input {} is not known: {}".format(
                _shown_id(item.id), item.damaged))
        payload = item.payload if isinstance(item.payload, dict) else {}
        cid = payload.get("client_order_id")
        # A terminal report or a retirement ends the order: the engine
        # refuses a later fill on it (event.OrderReports' open;
        # momentumRun.applyRetired ends a retired order with nothing filled).
        # Only a cancellation the engine refused leaves it open here.
        if item.sequence > after and (item.event_type == RETIRED_TYPE or (
                item.event_type == LIFECYCLE_TYPE and payload.get("status") in LIFECYCLE_TERMINAL)):
            if _names_order(cid):
                if (item.refused is None or item.event_type != LIFECYCLE_TYPE
                        or payload.get("status") != CANCELED):
                    ended.add(cid)
            elif item.event_type == RETIRED_TYPE:
                unnamed_retirement = True
            continue
        if item.event_type != FILL_TYPE:
            continue
        fill_id, execution = payload.get("fill_id"), _execution(payload)
        earlier = seen.setdefault(fill_id, execution) if isinstance(fill_id, str) and fill_id else None
        instrument = payload.get("instrument_id")
        if (item.sequence <= after or payload.get("side") != "sell" or not isinstance(instrument, str)
                or client_order_id(tag, instrument, "sell") != cid):
            continue
        if earlier is None:
            raise LimitRefused(SELL_FILLS, "a fill of {} carries no fill ID, so whether the engine counted it is not "
                               "known".format(cid))
        if earlier is not execution:
            if earlier == execution:
                continue  # a redelivery of an execution read before
            raise LimitRefused(SELL_FILLS, "fill {} of {} reuses its ID for another execution".format(fill_id, cid))
        if item.refused is not None:
            raise LimitRefused(SELL_FILLS, "the engine's log marks fill {} of {} as refused: IBKR may have made the "
                               "trade, and it is in no book".format(fill_id, cid))
        price, commission = _number(payload.get("price")), _number(payload.get("commission"))
        try:
            quantity = shares(payload.get("quantity"), payload.get("quantity_scale", 0))
        except (TypeError, ValueError):
            quantity = None
        if (quantity is None or quantity <= 0 or not _positive(price) or commission is None
                or commission < 0 or _time(payload.get("filled_at")) is None):
            raise LimitRefused(SELL_FILLS, "fill {} of {} cannot be read, so whether the engine counted it is not "
                               "known".format(fill_id, cid))
        if payload.get("account_id") != owner or payload.get("quantity_scale", 0) != scale or cid in ended:
            raise LimitRefused(SELL_FILLS, "fill {} of {} is for another account or quantity scale, or an order "
                               "already ended: the engine refuses it".format(fill_id, cid))
        left = Decimal(holdings.get(instrument, 0)) - quantity
        if left < 0:
            raise LimitRefused(SELL_FILLS, "fill {} of {} sells {} past the snapshot's holding".format(
                fill_id, cid, instrument))
        filled[cid] = filled.get(cid, 0) + quantity
        if cid not in released:
            raise LimitRefused(SELL_FILLS, "fill {} of {} is on a sell with no release in the engine's log: the "
                               "engine refuses it".format(fill_id, cid))
        if unnamed_retirement or unnamed_report > released_at[cid]:
            raise LimitRefused(SELL_FILLS, "a lifecycle report or retirement in the engine's log names no order (its "
                               "client order ID is missing, empty or not text), so whether the engine counted fill {} "
                               "of {} is not known".format(fill_id, cid))
        if filled[cid] > released[cid]:
            raise LimitRefused(SELL_FILLS, "fill {} of {} takes it past its released quantity: the engine refuses "
                               "it".format(fill_id, cid))
        if cid in ordered and filled[cid] > ordered[cid]:
            raise LimitRefused(SELL_FILLS, "fill {} of {} takes it past its lifecycle report's quantity: the engine "
                               "refuses it".format(fill_id, cid))
        holdings[instrument] = left
        if cash_rule == "total-cash":
            proceeds += _proceeds(quantity, scale, price, commission)
    return replace(account, holdings=holdings, cash=None if account.cash is None else account.cash + proceeds)


def released_quantities(released, through):
    """Each order the engine released to be sent by an input journalled through the trigger, to its quantity in shares.

    released is the engine log's committed risk.order.released decisions
    (relay.EngineLog's released), each with the sequence of the input that
    released it. A release not to be sent (send not true), or whose client
    order ID is not text, names no order the venue can fill, so a fill on
    the order has no release (fail closed). Where two releases of one client order ID differ, its
    bound is the smallest, and once any one cannot be read it is zero (fail
    closed), as _lifecycle_quantities bounds an order.
    """
    quantities = {}
    for sequence, payload in released:
        if sequence > through or not isinstance(payload, dict) or payload.get("send") is not True:
            continue
        cid = payload.get("client_order_id")
        if not isinstance(cid, str):
            continue
        try:
            quantity = shares(payload.get("quantity"), payload.get("quantity_scale", 0))
        except (TypeError, ValueError):
            quantity = Decimal(0)
        quantities[cid] = min(quantity, quantities.get(cid, quantity))
    return quantities


def first_releases(released, through):
    """Each order of released_quantities, to the sequence of the input that first released it to be sent (ADR 0026 point 3)."""
    first = {}
    for sequence, payload in released:
        for cid in released_quantities([(sequence, payload)], through):
            first[cid] = min(sequence, first.get(cid, sequence))
    return first


def _names_order(cid):
    """Whether a report's client order ID names an order: text, and not empty (ADR 0026 point 2, "Order identity")."""
    return isinstance(cid, str) and cid != ""


def _lifecycle_quantities(inputs, through):
    """Each order's quantity in shares as its lifecycle reports journalled through the trigger give it, and the last report naming no order.

    The adapter journals an order's quantity on every lifecycle report
    (ADR 0022); where two reports differ, the order's bound is the smallest,
    and once any one of them cannot be read it is zero, however many others
    can (fail closed): the order's quantity is then not known. A report
    naming no order (_names_order) bounds none, yet may be any order's
    smaller bound, so unlike a release (released_quantities), whose absence
    refuses the fill, it is never only skipped: the second value is the
    sequence of the last such report, 0 for none, for decision_account to
    refuse the fills of a sell released before it.
    """
    quantities, unnamed = {}, 0
    for item in inputs:
        if item.sequence > through or item.event_type != LIFECYCLE_TYPE:
            continue
        payload = item.payload if isinstance(item.payload, dict) else {}
        cid = payload.get("client_order_id")
        if not _names_order(cid):
            unnamed = max(unnamed, item.sequence)
            continue
        try:
            quantity = shares(payload.get("quantity"), payload.get("quantity_scale", 0))
        except (TypeError, ValueError):
            quantity = Decimal(0)
        quantities[cid] = min(quantity, quantities.get(cid, quantity))
    return quantities, unnamed


def _execution(payload):
    """A fill's figures as the engine compares two executions (TargetWeightFillPayload.SameExecution)."""
    figures = {key: value for key, value in payload.items() if key not in ("filled_at", "quantity_scale")}
    return figures, payload.get("quantity_scale", 0), _time(payload.get("filled_at"))


def _proceeds(quantity, scale, price, commission):
    """A sale's proceeds net of commission as event.SaleProceeds credits them: rounded down to cents when fractional."""
    if not scale:
        return float(quantity) * price - commission
    value = (Decimal(repr(price)) * quantity).quantize(Decimal("0.01"), rounding=ROUND_DOWN)
    return float(value - Decimal(repr(commission)))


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
    except (ValueError, OverflowError):
        return None


def _number(value):
    """A finite JSON number as a float, or None for anything else (NaN and infinities included)."""
    if isinstance(value, bool) or not isinstance(value, (int, float, Decimal)):
        return None
    value = float(value)
    return value if math.isfinite(value) else None


def order_from_release(payload):
    """The Order a released order's payload (risk.order.released) describes, its quantity in shares.

    A price that is absent, not finite or not positive is None, for check to
    refuse where it is needed; an unreadable quantity raises ValueError.
    """
    figures = payload.get("figures")
    figures = figures if isinstance(figures, dict) else {}
    limit, reference = _number(payload.get("limit_price")), _number(figures.get("reference_price"))
    return Order(client_order_id=payload.get("client_order_id"), tag=payload.get("tag"),
                 instrument_id=payload.get("instrument_id"), side=payload.get("side"),
                 quantity=shares(payload.get("quantity"), payload.get("quantity_scale", 0)),
                 limit_price=limit if _positive(limit) else None,
                 reference_price=reference if _positive(reference) else None,
                 risk_reducing=figures.get("risk_reducing") is True, quantity_scale=payload.get("quantity_scale", 0))


def account_from_inputs(inputs, cash_rule, when=None, max_age=None, through=None):
    """The Account the engine log's committed inputs give: its latest account snapshot and IBKR marks.

    With through given, only inputs of that sequence or earlier are read:
    the snapshot and marks journalled at or before the triggering input,
    the ones the engine decided on. A mark is IBKR's last price when it
    carries one, else its price, as the engine's band compares (ADR 0026
    point 3, amended 2026-10-18); with when and max_age given, a mark older at
    `when` than max_age is left out, and so is one that is not finite and
    positive. A mark stamped after `when` is kept: the engine bands against
    a mark at or after the session's close. closes are each instrument's
    latest raw close (market.bar.completed), the reference price the engine
    values a holding at (risklimit.Book's Prices). cash is the
    snapshot's cash under the configuration's D5 cash rule, None for any
    other rule or when the snapshot does not carry a finite one.
    """
    snapshot, marks, closes = None, {}, {}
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
            if at is None or not _positive(price):
                marks.pop(payload.get("instrument_id"), None)
                continue
            if when is not None and max_age is not None and when - at > max_age:
                marks.pop(payload.get("instrument_id"), None)
                continue
            marks[payload.get("instrument_id")] = price
        elif item.event_type == BAR_TYPE:
            raw = payload.get("raw")
            close = _number(raw.get("close")) if isinstance(raw, dict) else None
            if _positive(close):
                closes[payload.get("instrument_id")] = close
            else:
                closes.pop(payload.get("instrument_id"), None)
    if snapshot is None:
        return Account(net_liquidation=None, cash=None, holdings={}, marks=marks, as_of=None, closes=closes)
    scale = snapshot.get("quantity_scale", 0)
    holdings = {}
    for position in snapshot.get("positions") or ():
        holdings[position.get("instrument_id")] = shares(position.get("quantity"), scale)
    cash_field = CASH_FIELDS.get(cash_rule)
    return Account(net_liquidation=_number(snapshot.get("net_liquidation")),
                   cash=_number(snapshot.get(cash_field)) if cash_field else None,
                   holdings=holdings, marks=marks, as_of=_time(snapshot.get("as_of")), closes=closes)


class LimitCheck:
    """The relay's limit check (relay.Relay's limit_check): each release checked against the limits before it is built.

    load(journal_hash) returns the Limits of the engine's configuration file
    if its hash equals journal_hash (engine_config.load_limits), or raises
    engine_config.ConfigurationRefused; with no load (no --engine-config),
    or a load that refuses, every order is refused: the adapter sends
    nothing (fail closed), with ConfigurationUnusable. read_log returns the
    engine log (relay.EngineLog): its header's configuration hash, its
    committed inputs and its committed released decisions
    (risk.order.released), read once for each order; a buy phase's sell
    fills are bounded by those releases (released_quantities, ADR 0026
    point 3, "how the adapter's check is built", item 3). validate, called at
    start-up once the engine listens, loads the configuration the run's
    header names and raises ConfigurationUnusable if it cannot be used
    (ADR 0026, note of 2026-12-12, item 2); the limits are kept for that
    hash and loaded again only when the header names another.

    Each call is given the input whose reply carried the release, as the
    relay sent it: its sequence bounds the inputs read and its event_time,
    the engine's decision time, is the time freshness is measured at (ADR
    0026 point 3: the order is valued as the engine valued it). Its
    recorded_at is never used: a close delivered the next morning is
    recorded hours after its decision, and measuring there refused every
    such order. A non-risk-reducing order released by a fill or terminal
    report (an IRA's buy phase) is valued at the decision time its tag names
    instead, from the snapshot as of that close net of the rebalance's sell
    fills (decision_account), and refused as stale-decision unless the
    report is on a sell of that rebalance on the first session after it (ADR
    0026 point 3, "how the adapter's check is built", item 3).
    A trigger without a readable sequence and event_time has no
    qualifying snapshot, so a buy is refused and a risk-reducing sell
    exempt. No wall clock is read.
    """

    def __init__(self, load, read_log):
        self._load = load
        self._read_log = read_log
        self._limits = None  # (journal hash, Limits) once loaded

    def _limits_for(self, journal_hash):
        from engine_config import ConfigurationRefused
        if self._load is None:
            raise ConfigurationUnusable("no engine configuration was given (--engine-config)")
        if self._limits is not None and self._limits[0] == journal_hash:
            return self._limits[1]
        try:
            limits = self._load(journal_hash)
        except ConfigurationRefused as err:
            raise ConfigurationUnusable("the engine's configuration cannot be used: {}".format(err)) from None
        self._limits = (journal_hash, limits)
        return limits

    def validate(self):
        """Load the configuration the run's journal names, or raise ConfigurationUnusable (at start-up)."""
        self._limits_for(self._read_log().configuration_hash)

    def __call__(self, payload, releases, trigger):
        log = self._read_log()
        limits = self._limits_for(log.configuration_hash)
        trigger = trigger if isinstance(trigger, dict) else {}
        try:
            order = order_from_release(payload)
        except (TypeError, ValueError) as err:
            raise LimitRefused(RELEASE_FIGURES, "the release cannot be read for the limit check: {}".format(err)) from None
        sequence = trigger.get("sequence")
        at = _time(trigger.get("event_time"))
        report = _reported(trigger)
        if isinstance(sequence, bool) or not isinstance(sequence, int) or at is None:
            account = Account(net_liquidation=None, cash=None)
        elif report is not None and not order.risk_reducing:
            at = _decided(order, trigger, report)
            account = decision_account(log.inputs, limits.cash_rule, at, order.tag,
                                       max_age=limits.max_snapshot_age, through=sequence,
                                       released=released_quantities(log.released, sequence),
                                       released_at=first_releases(log.released, sequence))
        else:
            account = account_from_inputs(log.inputs, limits.cash_rule, when=at,
                                          max_age=limits.max_snapshot_age, through=sequence)
        others, unreadable = [], None
        for release in releases:
            try:
                others.append(order_from_release(release))
            except (TypeError, ValueError) as err:
                unreadable = err
        if unreadable is not None and not order.risk_reducing:
            # The count and the running book cannot be known; an exempt sell
            # needs neither, so only it goes.
            raise LimitRefused(RELEASE_FIGURES, "another release of the reply cannot be read for the limit check: "
                               "{}".format(unreadable))
        prior = []
        for other in others:
            if other.client_order_id == order.client_order_id:
                break
            prior.append(other)
        else:
            prior = []  # not among the reply's releases: checked against the book alone
        counts = orders_per_decision(others, account)
        check(order, limits, account, counts.get(order.tag, 0), at, prior=prior)
