"""The order-sending seam: dry-run never sends, paper sends to a paper account only, live is disabled.

AGENTS.md rule 5: no live-order behaviour before the paper-trading and
limited-live gates. plan.md section 5 ("Modes") and ADR 0026 point 3:
dry-run decides and journals with send false, and never sends. Paper sends
each released order to IBKR's paper account; sending is bound to the
configuration's mode and account, as the engine binds them, and refuses
anything else (fail closed): a paper sender exists only on a connection
whose configuration is mode paper on an account whose ID begins "DU", and
it sends only a request for that account. Live refuses to start until the
limited-live gate is passed and this module is changed under review.

Released contracts come from con_ids or the preceding recorded mark; conflicts
and invalid recorded contracts are refused (docs/manual/ibkr-adapter.md,
"Contracts and marks for an IRA").

The re-check of ADR 0026 point 3's limits before sending is not here yet: it
needs the hashed configuration, which the live engine configuration that
names adapter ibkr will carry (ADR 0025 point 3).
"""
import math
from collections import namedtuple
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal
from types import SimpleNamespace
from zoneinfo import ZoneInfo

from config import is_paper_account
from quantities import INT64_MAX, quantity_scale, shares, units, valid_scale
from connection import NotConnected
from spelling import ibkr_symbol
from values import to_decimal
from wire import marketdata_module

ACTIONS = ("BUY", "SELL")
PRICED_ORDER_TYPES = ("LMT",)
UNPRICED_ORDER_TYPES = ("MKT",)
# A released order is a limit order for the session (ADR 0026
# point 2, "Order type and price").
RELEASE_ORDER_TYPE = "LMT"
RELEASE_TIF = "DAY"
RELEASE_SIDES = {"buy": "BUY", "sell": "SELL"}
# The one kind of contract the engine trades: a US-dollar stock or ETF
# routed by IBKR's SMART router, identified by IBKR's contract ID.
SEC_TYPE = "STK"
CURRENCY = "USD"
EXCHANGE = "SMART"
# A session's date is its New York date, the calendar relay.py dates
# sessions by.
SESSION_ZONE = ZoneInfo("America/New_York")
# A release reaching the sender this close to its session's regular close,
# or after it, is retired as session over, never handed to IBKR, so the
# seconds between the check and the hand-over end before the close, not
# across it (ADR 0026, amended 2026-12-10: the owner's 5-minute pre-close
# send margin). Not in the adapter's configuration: the close it is taken
# from is the shared NYSE calendar's, not a configured value.
PRE_CLOSE_MARGIN = timedelta(minutes=5)
# A send needs a passing check of the server's clock against IBKR's server
# time (the heartbeat's reqCurrentTime answer, Connection.server_clock_reading)
# no older than this by monotonic and by wall-clock time (a wall clock set
# back since is unchecked), and within SEND_CLOCK_TOLERANCE;
# with none the release is held, never sent unchecked (ADR 0026, amended
# 2026-12-11: the owner's fail-closed decision). Two heartbeat intervals
# (30 seconds in the deployed configurations): one late probe does not hold
# a send, and the check-to-send gap stays far inside PRE_CLOSE_MARGIN.
SEND_CLOCK_CHECK_MAX_AGE = timedelta(seconds=60)
# Added to SEND_CLOCK_CHECK_MAX_AGE for the limit on the check's age at the
# hand-over: the sender times the check again in send, after the relay's
# mark, and a check older than the two together (2 minutes) hands nothing
# over. The two together stay under PRE_CLOSE_MARGIN (ADR 0026, amended
# 2026-12-11).
SEND_HANDOVER_ALLOWANCE = timedelta(seconds=60)
# The offset tolerated between the two clocks: the Gateway clock check's
# (loop.GATEWAY_CLOCK_TOLERANCE; ADR 0019, amended 2026-10-28).
SEND_CLOCK_TOLERANCE = timedelta(minutes=5)
# The highest order ID an order may go out under: IBKR's API carries an order
# ID as a signed 32-bit integer.
MAX_ORDER_ID = 2**31 - 1
# The longest margin a sender accepts, exclusive: an early close's whole
# regular hours (09:30 to 13:00 New York, adapter/marketdata/nyse_calendar.py),
# so no margin can retire every release of a session.
_MARGIN_LIMIT = timedelta(hours=3, minutes=30)

OrderRequest = namedtuple("OrderRequest", (
    "client_order_id account_id con_id symbol action quantity order_type limit_price tif session quantity_scale"),
    defaults=(None, 0))
"""An order the adapter was asked to place.

client_order_id is the decision's tag, sent to IBKR as orderRef; IBKR's own
order ID is never part of a request (plan.md section 5). session is the New
York date when the adapter recorded the input that released the order,
or, for an order report's release, the session of the order it reports
on (relay._order_session;
docs/manual/paper-trading.md, "A paper day"); a released order is a limit
order for that session only (ADR 0026 point 2), so it is never sent in
another. quantity_scale retains the released
order's units even for an integral Decimal; reports must use those same
units (ADR 0026, D7-F).
"""

DryRunRecord = namedtuple("DryRunRecord", "request send")

SentRecord = namedtuple("SentRecord", "request send client_id broker_order_id")
"""An order handed to IB Gateway: the request, send=True, and the (client ID, IBKR order ID) it went under.

The IBKR order ID is the one this adapter placed the order under: IBKR's
nextValidId, or the connection's order_id_floor when that is higher; it identifies the order in IBKR's reports (orders.order_key).
"""


class LiveSendingDisabled(Exception):
    """Sending to a live account is disabled until the limited-live gate (AGENTS.md rule 5)."""


class SendRefused(LiveSendingDisabled):
    """A paper send was refused; nothing is sent.

    Either the connection is not bound to a paper configuration and account,
    or the order cannot go out now: it was released for another session, the
    login does not manage the account, IBKR has given no order ID, or the
    client cannot place orders. A subclass of LiveSendingDisabled, so a
    caller that catches that catches these refusals too.
    """


class SessionOver(SendRefused):
    """The order was released for a session that is over; nothing is sent.

    A released order is a DAY limit order for its own session only (ADR
    0026 point 2), so one asked for again on a later day is never sent. The
    owner's decision of 2026-10-22: the relay retires such an order itself,
    as a refusal for "session over", never a cancel of an order at IBKR, and
    goes on to its next input (relay.Relay).
    """


class UnsendableOrder(ValueError):
    """The order can never be sent as it stands: not a limit order, a fraction of a share, or no IBKR contract ID.

    The owner's decision of 2026-10-22: the adapter stops at such an order
    for a person, who finds the cause and then retires it with the relay's
    retire command (relay.retire). A subclass of ValueError, the sender's
    refusal of a request out of shape.
    """


def _valid_margin(margin):
    """margin if it is a positive whole number of seconds under _MARGIN_LIMIT, else ValueError.

    Fails closed at construction: a zero or negative margin would move the
    cut-off to or past the close (ADR 0026, amended 2026-12-05 and
    2026-12-10), and a value that is not a timedelta would fail only at the
    first check, as neither a refusal nor a session over.
    """
    if not isinstance(margin, timedelta) or not timedelta(0) < margin < _MARGIN_LIMIT or margin.microseconds:
        raise ValueError("the pre-close margin must be a positive whole number of seconds under {}, not {!r}".format(
            _MARGIN_LIMIT, margin))
    return margin


def _span(margin):
    """margin in words, as the session-over message states it: "5 minutes"."""
    seconds = int(margin.total_seconds())
    if seconds % 60:
        return "1 second" if seconds == 1 else "{} seconds".format(seconds)
    minutes = seconds // 60
    return "1 minute" if minutes == 1 else "{} minutes".format(minutes)


def _regular_close(session):
    """The New York instant session's regular hours end, or None on a day with no session (a weekend, a holiday).

    The close is 4 p.m. New York, 1 p.m. on an early close, from the NYSE
    calendar the data job and the adapter share (wire.marketdata_module).
    A day outside that calendar's years is refused for a person (fail
    closed), never guessed.
    """
    calendar = marketdata_module("nyse_calendar")
    try:
        trading = calendar.is_trading_day(session)
    except calendar.OutOfRange as err:
        raise SendRefused("the session of {} is outside the NYSE calendar ({}); nothing is sent until the "
                          "calendar is extended (adapter/marketdata/nyse_calendar.py)".format(session, err)) from None
    return calendar.session_close(session) if trading else None


class NotReconciled(Exception):
    """The link has not been reconciled since it connected or was restored; no order is sent (ADR 0025 point 5)."""


def send_clock_problem(conn, max_age=SEND_CLOCK_CHECK_MAX_AGE):
    """Why conn's link has no recent passing clock check for a send ("" when it has one).

    The check is IBKR's latest server time on the link: none on this link,
    one older than max_age (by default SEND_CLOCK_CHECK_MAX_AGE) by
    monotonic or by wall-clock time, or one whose offset is more than
    SEND_CLOCK_TOLERANCE is a problem (ADR 0026, amended 2026-12-11).
    Invariant: both ages are bounded, and the offset is taken against the
    wall clock now (IBKR's time advanced by the monotonic age), so a wall
    clock stepped after the check cannot pass on an offset measured against
    the old one; a wall clock set back since is unchecked.
    """
    if conn.server_clock_reading is None:
        return "IBKR has answered no clock check (reqCurrentTime) on this link"
    server, received_at, _ = conn.server_clock_reading
    age = conn.server_clock_age()
    if not 0 <= age <= max_age.total_seconds():
        return "the last clock check is {:g} seconds old, more than the {:g} allowed".format(
            age, max_age.total_seconds())
    wall_age = (conn.now_utc() - received_at).total_seconds()
    if not 0 <= wall_age <= max_age.total_seconds():
        return ("the last clock check is {:g} seconds old by the server's wall clock against {:g} by its monotonic "
                "clock, outside 0 to {:g} allowed").format(wall_age, age, max_age.total_seconds())
    off = datetime.fromtimestamp(server, timezone.utc) + timedelta(seconds=age) - conn.now_utc()
    if abs(off) > SEND_CLOCK_TOLERANCE:
        return ("IBKR's server time, carried forward from the last clock check, is {:g} seconds {} the server's clock, outside the {} "
                "tolerated").format(abs(off.total_seconds()), "ahead of" if off > timedelta(0) else "behind",
                                   _span(SEND_CLOCK_TOLERANCE))
    return ""


class ClockUnchecked(NotReconciled):
    """The server's clock has no recent passing check against IBKR's server time; nothing is sent.

    ADR 0026, amended 2026-12-11 (owner decision, fail closed): a send needs
    a check of the server's clock against IBKR's no older than
    SEND_CLOCK_CHECK_MAX_AGE and within SEND_CLOCK_TOLERANCE. A subclass of
    NotReconciled, so the loop holds the input and asks for it again
    (loop._hold) until a fresh check passes or the pre-close cut-off retires
    it as session over; it is never sent unchecked.
    """


def validate(request):
    """Refuse a malformed request before anything records or sends it."""
    if not isinstance(request.client_order_id, str) or not request.client_order_id:
        raise ValueError("client_order_id is required")
    if not isinstance(request.account_id, str) or not request.account_id:
        raise ValueError("account_id is required")
    if request.action not in ACTIONS:
        raise ValueError("action must be BUY or SELL")
    if not isinstance(request.quantity, Decimal) or not request.quantity.is_finite() \
            or request.quantity <= 0:
        raise ValueError("quantity must be a positive Decimal")
    if not valid_scale(request.quantity_scale):
        raise ValueError("invalid request quantity scale")
    if request.order_type in PRICED_ORDER_TYPES:
        if not isinstance(request.limit_price, Decimal) or not request.limit_price.is_finite() \
                or request.limit_price <= 0:
            raise ValueError("{} needs a positive Decimal limit_price".format(request.order_type))
    elif request.order_type in UNPRICED_ORDER_TYPES:
        if request.limit_price is not None:
            raise ValueError("{} takes no limit_price".format(request.order_type))
    else:
        raise ValueError("unsupported order_type {!r}".format(request.order_type))


class DryRunSender:
    """Validates and journals each request with send=False; holds no IBKR client at all."""

    def __init__(self, journal):
        self._journal = journal

    def check(self, request):
        """Return request if it is well formed, else raise as send would; journals nothing."""
        validate(request)
        return request

    def send(self, request):
        validate(request)
        record = DryRunRecord(request=request, send=False)
        self._journal(record)
        return record


def _require_paper(config):
    if config.mode != "paper":
        raise SendRefused("the connection's configuration is mode {!r}; only paper sends".format(config.mode))
    if not is_paper_account(config.account_id):
        raise SendRefused("account {!r} is not an IBKR paper account (its ID would begin \"DU\"); nothing is "
                          "sent".format(config.account_id))


class PaperSender:
    """Sends each request to IBKR's paper account on conn and journals what it handed over.

    Bound to conn's configuration: it refuses to exist unless that is mode
    paper on a paper account, re-checks the binding before every order, and
    sends only a request for that account. An order goes out only while the
    link is up and reconciled (ADR 0025 point 5), for an account the
    session's login manages (IBKR's managedAccounts), through a client that
    can place orders, as a DAY limit order released in today's session
    (ADR 0026 point 2). Its released quantity scale must match the
    configured quantity scale: whole shares or four-place fractional
    shares (ADR 0026 D7-F). It places under the higher of IBKR's next valid
    ID and the connection's order_id_floor, and that ID is used
    once whatever place_order does: a call that raised may still have
    reached IBKR. journal receives the SentRecord only after place_order
    returns; the write-ahead record of the hand-over is the relay's
    (relay.py), which never hands one client order ID over twice. reserve,
    required, is called with the IBKR order ID and the client order ID just
    before place_order and returns only once that ID is saved on disk as
    used (order_id_mark.OrderIDMark.reserve); whatever it raises, nothing is
    placed, and the ID is not used again. Its one
    clock is conn's (Connection.now_utc), the clock the clock check
    validates against IBKR's (ADR 0026, amended 2026-12-11); today returns
    the current session's New York date (by default, that clock's).
    pre_close_margin is how long before its session's
    close a release is already retired as session over (by default
    PRE_CLOSE_MARGIN, 5 minutes).
    """

    def __init__(self, conn, journal, today=None, pre_close_margin=PRE_CLOSE_MARGIN, *, reserve):
        _require_paper(conn.config)
        self._conn = conn
        self._journal = journal
        self._reserve = reserve
        self._pre_close_margin = _valid_margin(pre_close_margin)
        self._today = today or (lambda: conn.now_utc().astimezone(SESSION_ZONE).date())

    def check(self, request):
        """Return request if send would take it now, else raise as send would; sends nothing.

        The relay calls this itself before it marks the order about to be
        sent, whatever its mapper does, so an order refused here never left
        the process and leaves no mark to stop a restart (relay.py). It is
        the one link check before the hand-over. Nothing between this check
        and the send pumps the connection, so the state the main thread
        keeps (the link's flag, its reconciliation, the next order ID)
        cannot change in between; ibapi's socket can, from its reader
        thread, so send does not test the link again: the client's own
        socket test inside place_order is the one after the mark, and
        reports a socket closed in between as a hand-over not confirmed
        (real_client.HandoverNotConfirmed).
        """
        config = self._check_shape(request)
        # A late order needs a person: its limit and the engine's checks
        # behind it were made for its own session.
        today = self._today()
        if _is_date(request.session) and request.session < today:
            raise SessionOver("order {} was released for the session of {}, not today's ({}); its session is "
                              "over, so it is never sent (docs/manual/paper-trading.md)".format(
                                  request.client_order_id, request.session, today))
        if not _is_date(request.session) or request.session != today:
            raise SendRefused("order {} was released for the session of {}, not today's ({}); it is never sent, "
                              "and the adapter stops here until a person settles it with relay.py resolve "
                              "--never-sent (docs/manual/paper-trading.md)".format(
                                  request.client_order_id, request.session, today))
        # Today's session is over for sending from the pre-close margin
        # before its regular close: a DAY order handed over after the close
        # would work the next session on this session's limit, so it is
        # retired (ADR 0026, amended 2026-12-05: orders go out only within
        # their session's regular hours; amended 2026-12-10: the owner's
        # 5-minute pre-close margin, so the seconds between this check and
        # the hand-over end before the close). This reads the connection's
        # clock, the one the clock check below validates: it holds a send
        # unless that clock was recently within SEND_CLOCK_TOLERANCE of
        # IBKR's, and send times the
        # check again at the hand-over (ADR 0026, amended 2026-12-11;
        # docs/manual/order-lifecycle.md, "What the margin does not
        # cover"). A day with no session (a weekend, a holiday) has no
        # hours to end, so a morning release for it goes out as before.
        close = _regular_close(request.session)
        now = self._conn.now_utc()
        if close is not None and now >= close - self._pre_close_margin:
            when = ("at or after its session's {} close" if now >= close else
                    "within " + _span(self._pre_close_margin) + " of its session's {} close").format(
                        close.strftime("%H:%M"))
            raise SessionOver("order {} was released for the session of {} and reached the sender at {} New York, "
                              "{}; its session is over, so it is never sent (docs/manual/order-lifecycle.md)".format(
                                  request.client_order_id, request.session,
                                  now.astimezone(SESSION_ZONE).strftime("%H:%M:%S"), when))
        # The link first: a link down or not yet reconciled holds the input
        # until it is back (NotConnected, NotReconciled), where the switch's
        # refusal below stops the adapter for a person.
        self._conn.require_connected()
        if not self._conn.api.is_connected():
            raise NotConnected("IB Gateway's socket is closed; nothing is sent")
        if self._conn.needs_reconciliation:
            raise NotReconciled("the link to IB Gateway has not been reconciled since it connected; nothing is "
                                "sent until IBKR's open orders and executions are matched to the journal and its "
                                "account read in full")
        if not self._conn.api.can_place_orders():
            raise SendRefused("the IBKR client on this connection does not place orders; nothing is sent")
        if config.account_id not in self._conn.managed_accounts:
            raise SendRefused("account {!r} is not among the accounts this IBKR login manages; nothing is "
                              "sent".format(config.account_id))
        if self._conn.next_order_id is None:
            raise SendRefused("IBKR has not given this session an order ID (nextValidId); nothing is sent")
        if not 1 <= self._next_id() <= MAX_ORDER_ID:
            raise SendRefused("the next order ID, {}, is outside 1 to {}, the IDs an order can carry; nothing is "
                              "sent (docs/manual/ibkr-adapter.md, \"The saved order number\")".format(
                                  self._next_id(), MAX_ORDER_ID))
        # Last, so a link down is reported as such: the connection's clock,
        # which the pre-close cut-off above reads, must have a recent
        # passing check against IBKR's, or the release is held, never sent
        # unchecked (ADR 0026, amended 2026-12-11).
        problem = send_clock_problem(self._conn)
        if problem:
            raise ClockUnchecked("order {} is held, not sent: {}; it goes out once a fresh clock check passes, or "
                                 "is retired as session over at the pre-close cut-off "
                                 "(docs/manual/order-lifecycle.md)".format(request.client_order_id, problem))
        return request

    def _next_id(self):
        """The order ID the next order goes out under: the higher of IBKR's next valid ID and the connection's floor.

        Both are the lowest ID still usable (inclusive): IBKR's next valid ID is unused, and the floor is one above
        the highest ID this client ID has used (the report journal's, the saved order_id_mark.py's, or one sent
        since), so the higher of the two is above every ID already used.
        """
        return max(self._conn.next_order_id, self._conn.order_id_floor)

    def _check_shape(self, request):
        """Refuse a request out of the released-order shape or for another account; returns the configuration."""
        config = self._conn.config
        _require_paper(config)
        validate(request)
        if request.account_id != config.account_id:
            # Neither account number is named: the refusal is printed and logged (ADR 0028).
            raise ValueError("a request for another account than this connection's paper account")
        if request.quantity_scale != quantity_scale(config):
            raise ValueError("released order quantity scale does not match adapter account policy; "
                             "check account_snapshot_version against the engine's quantity policy, "
                             "complete the configuration migration and restart (ADR 0026 D7-F; "
                             "docs/runbooks/first-dry-run-day.md)")
        if not isinstance(request.symbol, str) or not request.symbol:
            raise ValueError("the contract names no symbol")
        check_order_shape(request_shape(request)[1], quantity_scale(config))
        if not isinstance(request.con_id, int) or isinstance(request.con_id, bool) or request.con_id <= 0:
            raise UnsendableOrder("con_id must be IBKR's positive contract ID")
        return config

    def _require_prompt(self, request):
        """Raise relay.HandoverStalled if the clock check is too old for a hand-over now (ADR 0026, amended 2026-12-11)."""
        problem = send_clock_problem(self._conn, SEND_CLOCK_CHECK_MAX_AGE + SEND_HANDOVER_ALLOWANCE)
        if problem:
            from relay import HandoverStalled  # relay imports this module
            raise HandoverStalled(request.client_order_id, "at the hand-over " + problem)

    def send(self, request):
        """Place a request check has passed: its shape and its clock check's age are checked again, never the link.

        The clock check is timed again, a pure read that pumps nothing, so a
        hand-over stalled after check (the relay's mark, or the order ID's,
        written in between) sends nothing once the check is older than SEND_CLOCK_CHECK_MAX_AGE
        and SEND_HANDOVER_ALLOWANCE together (ADR 0026, amended 2026-12-11):
        relay.HandoverStalled, which stops the adapter for a person.
        """
        config = self._check_shape(request)
        self._require_prompt(request)
        # The higher of IBKR's next valid ID and the connection's floor (each
        # already one above an ID in use, so the choice is above every used
        # ID), so an order ID an earlier run journalled in a lifecycle report, or one
        # saved as used (order_id_mark.py), is never sent again
        # (docs/manual/paper-trading.md, "What can go wrong"). Saved on disk
        # before the order is placed: a stop in between wastes the ID.
        order_id = self._next_id()
        self._conn.next_order_id = order_id + 1
        self._conn.order_id_floor = order_id + 1
        self._reserve(order_id, request.client_order_id)
        # The save waited on the disk, so the clock check is timed again.
        self._require_prompt(request)
        self._conn.placing(order_id)
        self._conn.api.place_order(order_id, *request_shape(request))
        record = SentRecord(request=request, send=True, client_id=config.client_id, broker_order_id=order_id)
        self._journal(record)
        return record


def check_order_shape(order, scale):
    """Check the DAY limit shape shared by pre-handover checks and ibapi mapping.

    ADR 0026 point 2 and D7-F: quantities are positive Decimal shares at
    the configured account's scale, with no rounding; the wire price must
    remain positive and finite after conversion to float.
    """
    if not isinstance(order.orderRef, str) or not order.orderRef or not isinstance(order.account, str) or not order.account:
        raise ValueError("an order carries its client order ID (orderRef) and its account")
    if order.action not in ACTIONS:
        raise ValueError("action {!r} is not BUY or SELL".format(order.action))
    quantity = order.totalQuantity
    if not isinstance(quantity, Decimal) or not quantity.is_finite() or quantity <= 0:
        raise ValueError("totalQuantity must be positive finite Decimal shares")
    try:
        units(quantity, scale, "order quantity")
    except ValueError as err:
        raise UnsendableOrder(str(err)) from None
    if order.orderType != RELEASE_ORDER_TYPE:
        raise UnsendableOrder("a released order is a limit order, not {!r}".format(order.orderType))
    if not isinstance(order.lmtPrice, float) or not math.isfinite(order.lmtPrice) or order.lmtPrice <= 0:
        raise ValueError("lmtPrice must be a positive finite float")
    if order.tif != RELEASE_TIF:
        raise ValueError("a released order is a {} order, not {!r}".format(RELEASE_TIF, order.tif))
    if order.transmit is not True:
        raise ValueError("an order the adapter sends is transmitted")


def request_shape(request):
    """The (contract, order) a request is handed to TWSApi.place_order as: plain objects with ibapi's attribute names.

    Exactly the attributes tws.TWSApi.place_order promises, which the real
    client maps onto ibapi's Contract and Order (real_client.ibapi_contract,
    real_client.ibapi_order).
    """
    contract = SimpleNamespace(conId=request.con_id, symbol=ibkr_symbol(request.symbol), secType=SEC_TYPE,
                               currency=CURRENCY, exchange=EXCHANGE)
    order = SimpleNamespace(orderRef=request.client_order_id, account=request.account_id,
                            action=request.action, totalQuantity=request.quantity,
                            orderType=request.order_type,
                            lmtPrice=float(request.limit_price) if request.limit_price is not None else None,
                            tif=request.tif, transmit=True)
    return contract, order


def release_to_request(order, mode, con_ids, session=None, recorded_contracts=None):
    """The OrderRequest for a released order's payload, or ValueError if this adapter must not send it.

    Only a release marked send whose mode is the adapter's own is sent
    (ADR 0026 point 3, "Mode"). con_ids maps the engine's instrument ID to
    IBKR's contract ID, falling back to recorded_contracts(order), the one
    contract every version-3 mark preceding this release in the durable log names
    (docs/manual/ibkr-adapter.md, "Contracts and marks for an IRA"). Invalid
    recorded contracts, conflicting IDs and missing contracts are refused,
    never looked up by name at send time. These and a noninteger wire
    quantity raise UnsendableOrder: the order can never be sent as it stands. session is
    the New York date the relay dated the release by (relay._order_session): for an input that is
    not a fill or terminal report, the date the adapter recorded it if that is no later than the next
    NYSE session after the event's date, else the event's date so a stale order is retired; for a
    release by a fill or terminal report, the NYSE session the order it ends works (its release
    day, or the next trading day after a weekend's or holiday's release; relay._working_session)
    (ADR 0026, release-dating notes of 2026-12-11 and 2026-12-15;
    docs/manual/paper-trading.md, "A paper day"); without one the order is refused.
    """
    if order.get("send") is not True:
        raise ValueError("order {} is not marked to be sent".format(order.get("client_order_id")))
    if order.get("mode") != mode:
        raise ValueError("order {} was released in mode {!r}; this adapter sends in {!r}".format(
            order.get("client_order_id"), order.get("mode"), mode))
    action = RELEASE_SIDES.get(order.get("side"))
    if action is None:
        raise ValueError("side {!r} is not buy or sell".format(order.get("side")))
    symbol = order.get("instrument_id")
    recorded = recorded_contracts(order) if recorded_contracts is not None else None
    con_id = con_ids.get(symbol)
    if recorded is not None:
        if (not isinstance(recorded, dict) or type(recorded.get("con_id")) is not int
                or not 0 < recorded["con_id"] <= INT64_MAX
                or recorded.get("exchange") != EXCHANGE or recorded.get("currency") != CURRENCY
                or not isinstance(recorded.get("primary_exchange"), str) or not recorded["primary_exchange"]):
            raise UnsendableOrder("invalid recorded contract for {!r}: {!r}".format(symbol, recorded))
        if con_id is not None and con_id != recorded["con_id"]:
            raise UnsendableOrder("IBKR resolved it to conId {}, but the configuration names {} for {!r}".format(
                recorded["con_id"], con_id, symbol))
        if con_id is None:
            con_id = recorded["con_id"]
    if con_id is None:
        raise UnsendableOrder("neither the configuration nor a recorded mark names an IBKR contract for {!r}".format(symbol))
    quantity = order.get("quantity")
    if _is_fraction(quantity):
        raise UnsendableOrder("quantity {!r} is not integer units at its declared quantity_scale".format(quantity))
    if not isinstance(quantity, int) or isinstance(quantity, bool) or quantity <= 0:
        raise ValueError("quantity {!r} is not a positive integer quantity".format(quantity))
    quantity = shares(quantity, order.get("quantity_scale", 0))
    limit = to_decimal(order.get("limit_price"), "limit_price")
    if limit <= 0:
        raise ValueError("limit_price must be positive")
    if not _is_date(session):
        raise ValueError("order {} has no session it was released in".format(order.get("client_order_id")))
    return OrderRequest(client_order_id=order["client_order_id"], account_id=order["account_id"],
                        con_id=con_id, symbol=symbol, action=action, quantity=quantity,
                        order_type=RELEASE_ORDER_TYPE, limit_price=limit, tif=RELEASE_TIF,
                        session=session, quantity_scale=order.get("quantity_scale", 0))


def _is_fraction(value):
    """Whether value is a positive, finite number of shares that is not whole."""
    if isinstance(value, bool) or not isinstance(value, (int, float, Decimal)):
        return False
    try:
        number = Decimal(value)
    except (ValueError, ArithmeticError):
        return False
    return number.is_finite() and number > 0 and number != number.to_integral_value()


def _is_date(value):
    return isinstance(value, date) and not isinstance(value, datetime)


def make_sender(config, journal, conn=None, today=None, reserve=None):
    """Return the sender for a configuration: dry-run journals only, paper sends on conn, live is refused.

    Paper needs reserve, which saves each order ID before it is used
    (PaperSender); without one it is refused.
    """
    if config.mode == "dry-run":
        return DryRunSender(journal)
    if config.mode == "paper":
        if conn is None or conn.config != config:
            raise SendRefused("paper sends only on the connection built from this configuration")
        if reserve is None:
            raise SendRefused("paper sends only with the saved order-ID mark (order_id_mark.py); none was given")
        return PaperSender(conn, journal, today, reserve=reserve)
    if config.mode == "live":
        raise LiveSendingDisabled("mode 'live' is disabled until the limited-live gate (AGENTS.md rule 5)")
    raise ValueError("unknown mode {!r}".format(config.mode))
