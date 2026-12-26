"""IBKR order status, open-order and execution callbacks as plain records.

ADR 0022: an order lifecycle report is recorded evidence with a closed status
set (submitted, updated, cancel-pending, canceled, invalid), and a status
outside it fails closed rather than being mapped onto the nearest one.
plan.md section 5 ("No order sent twice") and ADR 0025 point 5: IBKR's own
order ID comes only from IBKR's reports, the decision's tag (IBKR's orderRef,
the client order ID here) is kept separate from it, and on reconnect IBKR's
open orders and executions are matched to the journal by that tag. Matching
never resends.

IBKR's orderId is unique only within one API client ID, and reqAllOpenOrders
reports other clients' and manual orders too, so an order is identified by
(clientId, orderId), or by permId when it has no positive orderId (a manual
TWS order); see order_key.

The `updated` status is not produced here: an amendment's acknowledgement
arrives as a changed openOrder, and PaperSender (sender.py) only places new
DAY limit orders for a paper account, in the account's configured share units;
it has no amend or replace call (PaperSender.send), so no amendment of its own
is there to acknowledge.
"""
from collections import deque, namedtuple
from datetime import datetime, timezone

from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

from connection import LIST_ENDED, LIST_READING
from masking import mask_accounts
from quantities import units
from spelling import engine_symbol
from values import to_decimal

# IBKR's order statuses ("Order Status" in IBKR's TWS API documentation) and
# the ADR 0022 status each one is. None means IBKR has not yet acknowledged
# the order (PendingSubmit, ApiPending) or that it is finished by execution
# (Filled), which execution.fill reports, not a lifecycle record. Inactive is
# absent on purpose: IBKR uses it both for a rejection and for an order it
# holds back, so it is `invalid` only when IBKR's own rejection message for
# that order has arrived.
STATUS_LIFECYCLE = {
    "PendingSubmit": None,
    "ApiPending": None,
    "PreSubmitted": "submitted",
    "Submitted": "submitted",
    "PendingCancel": "cancel-pending",
    "Cancelled": "canceled",
    "ApiCancelled": "canceled",
    "Filled": None,
}
INACTIVE = "Inactive"
# IBKR's statuses that end an order IBKR has rejected (REJECTION_CODES or
# PLACEMENT_REJECTION_CODES): one read once the rejection has arrived is that
# same refusal, `invalid` with IBKR's code and message, and the order ends as
# refused once. One held from before a REJECTION_CODES refusal, while IBKR
# had not shown the order, is that refusal too. A PLACEMENT_REJECTION_CODES
# code after a held status is not read at all: a held status counts as IBKR
# showing the order (OrderTracker._shown). One before the rejection of an
# order IBKR has shown is classified as STATUS_LIFECYCLE says, or fails
# closed (REJECTION_CODES).
ENDED_BY_REJECTION = frozenset({INACTIVE, "Cancelled", "ApiCancelled"})
# IBKR's statuses of an order no longer working: an open-order list may
# still show it, but the account's records list no such order.
FINISHED = frozenset({"Cancelled", "ApiCancelled", "Filled"})
# IBKR message codes that reject an order whenever they name one: 201
# "Order rejected - reason: ...", and 10243 "Fractional-sized order cannot
# be placed via API", IBKR's refusal of a fractional stock quantity (ADR
# 0026, amendment of 2026-11-29). Either is read even after IBKR has shown
# the order. An Inactive or Cancelled status that follows the refusal ends
# the order as refused (ENDED_BY_REJECTION), once. One that comes before the
# refusal is held and then ends the order as refused only while IBKR has not
# shown the order with an openOrder; once it has, that status is not held,
# and the adapter stops, fail closed, with nothing recorded as refused: an
# Inactive status raises UnrecognisedOrderReport before the refusal is
# read, and a Cancelled one is
# recorded as cancelled, so the refusal after it is a second end that the
# account's records refuse (reports.UnreportableOrder). The owner then
# reconciles. IBKR's callback order for 10243 on a placed order is not yet
# observed: only a what-if order was checked.
REJECTION_CODES = frozenset({201, 10243})
# IBKR message codes that refuse a newly placed order before it works, but
# that IBKR also uses for other requests ("Message Codes" in IBKR's TWS API
# documentation): 103 duplicate order ID, 110 price not a multiple of the
# minimum tick, 200 no security definition, 203 security not allowed for
# this account, 321 error validating the request (the Read-Only API refuses
# every order this way). The adapter's request IDs start above any order ID
# (connection.REQUEST_ID_BASE), so a request's error does not name an
# order; and each code is a rejection only for an order this client placed
# in this session (OrderTracker.placed) that IBKR has not yet shown working.
PLACEMENT_REJECTION_CODES = frozenset({103, 110, 200, 203, 321})
# ibapi marks an unset price with sys.float_info.max (UNSET_DOUBLE).
_UNSET_PRICE = 1.7e308


class UnrecognisedOrderReport(Exception):
    """IBKR reported an order state this adapter cannot classify; the run must stop (ADR 0022)."""


# How many times in a row two consecutive reads of IBKR's open orders may
# disagree at a start or reconnect before the read is given up as unsettled
# (collect_settled_broker_orders).
OPEN_ORDER_DISAGREEMENTS = 3


class OpenOrdersUnsettled(Exception):
    """IBKR's open orders disagree within a snapshot list or across successive reconciliation reads.

    Rule: ADR 0019 (one cutoff; a list not read in full is unread) and ADR
    0025 point 5 (matched in full before anything is sent). Callers must
    withhold the snapshot being read, or leave the link unreconciled.
    """


class BrokerOrdersIncomplete(Exception):
    """IBKR's open orders or executions did not arrive in full; missing names which.

    open_orders is the open-order list when it alone was read in full (only
    the executions missing), else None.
    """

    def __init__(self, missing, open_orders=None):
        super().__init__("broker orders incomplete: missing {}".format(", ".join(missing)))
        self.missing = tuple(missing)
        self.open_orders = open_orders


OpenOrderRecord = namedtuple("OpenOrderRecord", (
    "account_id client_id broker_order_id perm_id client_order_id con_id symbol action quantity "
    "order_type limit_price aux_price tif ibkr_status"))


class OrderStatusReport(namedtuple("OrderStatusReport", (
        "client_id broker_order_id perm_id client_order_id ibkr_status lifecycle filled remaining "
        "avg_fill_price last_fill_price ibkr_code reason"))):
    """One order status change; lifecycle is an ADR 0022 status or None (see STATUS_LIFECYCLE)."""

    __slots__ = ()

    @property
    def partially_filled(self):
        return (self.filled is not None and self.remaining is not None
                and self.filled > 0 and self.remaining > 0)


ExecutionReport = namedtuple("ExecutionReport", (
    "account_id exec_id client_id broker_order_id perm_id client_order_id con_id symbol side "
    "shares price "
    "cum_qty avg_price time occurred_at"))
"""One execution; time is IBKR's string verbatim and occurred_at its UTC reading."""

CommissionReport = namedtuple("CommissionReport", "exec_id commission currency")

BrokerOrders = namedtuple("BrokerOrders", "open_orders executions")

ReconnectMatch = namedtuple("ReconnectMatch", (
    "matched executed missing_at_broker unknown_at_broker unknown_executions clean"))
"""IBKR's view of the orders the journal expects, matched by client order ID and client ID.

matched: tag to the OpenOrderRecord still open at IBKR, which carries the
order's full identity (client ID, IBKR order ID, permId). executed: tag
to its executions this session. missing_at_broker: tags neither open nor
executed. unknown_at_broker / unknown_executions: IBKR's orders and
executions with no expected tag (a manual order, or a crash after IBKR
accepted an order the journal never recorded), including a second order,
open or executed, carrying an already-matched tag. Several executions of one
order (partial fills) all go to executed. clean is true only when the last three are
empty; anything else is for reconciliation to classify (ADR 0019), never a
reason to resend.
"""


def order_label(key):
    """An order_key as the account's records name the order (their broker_order_id)."""
    return "perm:{}".format(key[2]) if key[0] == "perm" else "order:{}:{}".format(key[1], key[2])


def order_key(client_id, order_id, perm_id):
    """One order's identity across every client of the login.

    IBKR assigns orderId per client ID, so (client_id, order_id) is unique for
    an API order; a manual TWS order has no positive orderId, and its permId
    (account-wide) identifies it. An order with neither cannot be told apart
    from another and fails closed.
    """
    if order_id is not None and order_id > 0:
        return ("order", client_id, order_id)
    if perm_id:
        return ("perm", 0, perm_id)
    raise UnrecognisedOrderReport(
        "order with client_id {} has neither an orderId nor a permId".format(client_id))


# New York's zone, and the names IB Gateway gives its time in when its login is on New York time: a zone name, or
# an Eastern label (an abbreviation or its long name). IBKR's label does not follow daylight saving time (IB Gateway
# 10.50 on TZ=America/New_York gave "EST" at 09:49:19 EDT on 2026-10-28), so none is taken to say which season it is:
# each is read on New York's clock, and an execution's time is believed only once the Gateway's clock is shown to be
# New York's at its connect (loop.gateway_clock_problem; ADR 0019, amended 2026-10-28).
NEW_YORK = ZoneInfo("America/New_York")
NEW_YORK_ZONES = frozenset(("US/Eastern", "America/New_York", "EST5EDT"))
EASTERN_LABELS = frozenset(("EST", "EDT", "Eastern Standard Time", "Eastern Daylight Time"))


def new_york_instants(local):
    """The instants (UTC, earliest first) a naive local time stands for on New York's clock: two in the hour repeated
    when daylight saving time ends, one otherwise. ValueError for a time New York skipped when daylight saving time
    began (it does not come back from UTC as itself); OverflowError for one the calendar cannot place."""
    instants = tuple(sorted({local.replace(tzinfo=NEW_YORK, fold=fold).astimezone(timezone.utc) for fold in (0, 1)}))
    if instants[0].astimezone(NEW_YORK).replace(tzinfo=None) != local:
        raise ValueError("{} did not happen in New York (the clocks went forward over it)".format(local))
    return instants


def gateway_clock_trusted(conn):
    """Whether conn's link has IB Gateway's clock shown to be New York's (Connection.gateway_clock_offset, set at its
    clock check by loop._check_gateway_clock) and New York is still at the UTC offset it was at when that link connected:
    a clock checked before the clocks change or beyond the configured interval is unchecked
    (ADR 0019, amended 2026-10-28)."""
    offset = conn.gateway_clock_offset
    return (offset is not None and conn.gateway_clock_fresh()
            and conn.now_utc().astimezone(NEW_YORK).utcoffset() == offset)


def unverified_receipt(conn, received_at=None):
    """The callback receipt time while Gateway is unchecked; None while trusted (ADR 0019).

    Callers without arrival metadata fall back to Connection.now_utc.
    execution_report takes the later of this receipt and Gateway's stamp.
    """
    return None if gateway_clock_trusted(conn) else (received_at or conn.now_utc())


def parse_execution_time(text):
    """Read IBKR's execution time ("YYYYMMDD HH:MM:SS Zone") as a UTC datetime.

    A time without a zone is refused: it is in whatever zone the Gateway's
    login is set to, which the record alone cannot say. A New York zone name
    or an Eastern label (NEW_YORK_ZONES, EASTERN_LABELS) is read on New
    York's clock whatever the label's season, at the later reading of the
    hour repeated when daylight saving time ends; a time New York skipped
    when the clocks went forward is refused. Any other zone is read as
    named, and the morning reading withholds on it (loop.gateway_zone_problem).
    The reading is the Gateway's clock: execution_report believes it only on
    a link whose clock check holds.
    """
    parts = text.split(None, 2) if isinstance(text, str) else []
    if len(parts) != 3:
        raise ValueError("execution time {!r} is not 'YYYYMMDD HH:MM:SS Zone'".format(text))
    name = parts[2].strip()
    local = datetime.strptime(parts[0] + " " + parts[1], "%Y%m%d %H:%M:%S")
    if name not in NEW_YORK_ZONES and name not in EASTERN_LABELS:
        try:
            zone = ZoneInfo(name)
        except (ZoneInfoNotFoundError, ValueError):
            raise ValueError("execution time {!r} names an unknown zone".format(text)) from None
        return local.replace(tzinfo=zone).astimezone(timezone.utc)
    try:
        instants = new_york_instants(local)
    except ValueError:
        raise ValueError("execution time {!r} is a time that did not happen in New York (the clocks went forward "
                         "over it)".format(text)) from None
    except OverflowError:
        raise ValueError("execution time {!r} cannot be placed in New York's calendar".format(text)) from None
    return max(instants)


def _price(value, what):
    """An order's limit or aux price as an exact Decimal (ADR 0019), or None (absent) for None, ibapi's unset marker
    or positive infinity. Whoever needs the price must refuse None."""
    if value is None or (isinstance(value, float) and value >= _UNSET_PRICE):
        return None
    return to_decimal(value, what)


def _fill_price(value, what):
    """A fill price IBKR reports as an exact Decimal (ADR 0019), or None (absent) for ibapi's unset marker alone,
    read as any finite float of _UNSET_PRICE or more.

    ValueError for anything else that is not a finite number, None included: ibapi gives these fields as floats, so
    neither None nor an infinity is IBKR saying it has no price (AGENTS.md: fail closed). Whoever needs the price must
    refuse None (reports.OrderReportJournal, for a fill).
    """
    if isinstance(value, float) and _UNSET_PRICE <= value < float("inf"):
        return None
    return to_decimal(value, what)


def open_order_record(order_id, contract, order, order_state):
    return OpenOrderRecord(
        account_id=order.account, client_id=order.clientId, broker_order_id=order_id,
        perm_id=order.permId,
        client_order_id=order.orderRef or None, con_id=contract.conId, symbol=engine_symbol(contract.symbol),
        action=order.action, quantity=to_decimal(order.totalQuantity, "totalQuantity"),
        order_type=order.orderType, limit_price=_price(order.lmtPrice, "lmtPrice"),
        aux_price=_price(order.auxPrice, "auxPrice"), tif=order.tif,
        ibkr_status=getattr(order_state, "status", None))


def execution_report(contract, execution, received_at=None):
    """IBKR's execution as an ExecutionReport. Its time is checked (parse_execution_time) and, given received_at, the
    adapter's own receipt time on a link whose Gateway clock is not shown to be New York's (gateway_clock_trusted), the
    later of the two stands for when it happened: no reading of a clock that failed its check bounds the instant (a
    Gateway an hour slow in winter stamps a 16:30 execution "15:30:00 EST"), but nothing executes after the adapter
    hears of it, so no check of the close can take one after it for one before (ADR 0019, amended 2026-10-28;
    AGENTS.md: fail closed)."""
    occurred_at = parse_execution_time(execution.time)
    return ExecutionReport(
        account_id=execution.acctNumber, exec_id=execution.execId, client_id=execution.clientId,
        broker_order_id=execution.orderId, perm_id=execution.permId,
        client_order_id=execution.orderRef or None, con_id=contract.conId,
        symbol=engine_symbol(contract.symbol), side=execution.side,
        shares=to_decimal(execution.shares, "shares"), price=_fill_price(execution.price, "price"),
        cum_qty=to_decimal(execution.cumQty, "cumQty"),
        avg_price=_fill_price(execution.avgPrice, "avgPrice"),
        time=execution.time, occurred_at=occurred_at if received_at is None else max(occurred_at, received_at))


class AccountNotNamed(ValueError):
    """IBKR reports an open order or an execution that names no account, so nobody can tell whose it is.

    Rule: ADR 0025 point 5 (orders and executions are matched in full before anything is sent) and AGENTS.md (fail
    closed). A ValueError, as a row whose numbers cannot be read is: neither is caught, so either stops the adapter.
    """


def names_an_account(row_account):
    """Whether IBKR names any account at all on a row: a string with a visible character.

    The one test of "names no account", for open orders and executions (names_this_account) and for positions
    (account._add_position). Rule: ADR 0025 point 5 and AGENTS.md (fail closed): callers must never skip a row that
    names none as if it named another account.
    """
    return isinstance(row_account, str) and any(c.isprintable() and not c.isspace() for c in row_account)


def names_this_account(account, row_account, order_id, row, exec_id=None):
    """Whether IBKR names account on row (an Order or an Execution), or another of the login's accounts (ADR 0026
    point 8); AccountNotNamed when it names none (names_an_account).

    The one check of whose an order or execution is. Every path that records an open order or an execution, or lists
    one in a read, must call it before the row's numbers are read: another account's that cannot be read must not stop
    this account's adapter, and one naming no account must never be skipped, for it may be this account's own order,
    which would then be placed a second time (ADR 0025 point 5; AGENTS.md: fail closed). The loop's clock cross-check
    and execution count do neither: they only pass over a row that does not name this account, and the tracker's call
    stops on an unnamed one. The message names no account number (ADR 0028).
    """
    if not names_an_account(row_account):
        raise AccountNotNamed(mask_accounts(
            "IBKR names no account on {}order {} of client {} (perm ID {}, order reference {!r}), so nobody can tell "
            "whose it is; look for it in IBKR: every start stops here while IBKR lists it".format(
                "an open order: " if exec_id is None else "execution {!r} of ".format(exec_id),
                order_id, row.clientId, row.permId, row.orderRef), account))
    return row_account == account


class OrderTracker:
    """Turns one account's order callbacks into records passed to sink, in arrival order.

    Subscribe on_event to a Connection. Orders and executions of other
    accounts under the same login are skipped, and one naming no account
    raises AccountNotNamed (names_this_account). orderStatus carries no
    account, so a status is held, unclassified, until the order's owner is
    known: an openOrder in this account (or IBKR's rejection, which reaches
    only the client that placed the order) releases it, an openOrder in
    another account discards it. An identical repeat of the
    last status IBKR sent for an order is collapsed, since IBKR repeats them.
    Per-order state is keyed by order_key; client_id is this engine's own,
    which an order rejection (error with reqId = orderId) implicitly carries.
    A code in PLACEMENT_REJECTION_CODES is that order's rejection only once
    placed(order_id) has named the order and before IBKR shows it working
    (an openOrder or a status).

    Invariant: a report counts as seen only once sink has accepted it, so a
    sink that raises (a failed journal write) leaves IBKR's redelivery of the
    same report free to be recorded.
    """

    def __init__(self, account_id, client_id, sink, unverified_receipt=lambda: datetime.now(timezone.utc)):
        self.account_id = account_id
        self.client_id = client_id
        self._sink = sink
        # The adapter's receipt time while IB Gateway's clock is not shown to be New York's, None while it is
        # (execution_report), read as each execution arrives. Told nothing, the tracker believes no Gateway clock
        # (fail closed, AGENTS.md): the receipt time is the system clock's.
        self._unverified_receipt = unverified_receipt
        self._client_ids = {}
        self._foreign = set()
        self._held = {}
        self._last = {}
        self._rejections = {}
        self._executions = set()
        self._commissions = set()
        self._placed = set()

    def placed(self, order_id):
        """Record that this client placed order_id in this session, so IBKR's refusal of it is read as one."""
        self._placed.add(order_key(self.client_id, order_id, None))

    def _shown(self, key):
        """Whether IBKR has shown the order working: an openOrder, or a status recorded or held."""
        return key in self._client_ids or key in self._last or key in self._held

    def on_event(self, event):
        if event.name == "exec_details":
            self._on_exec_details(*event.args, received_at=event.received_at)
            return
        handler = getattr(self, "_on_" + event.name, None)
        if handler is not None:
            handler(*event.args)

    def _on_open_order(self, order_id, contract, order, order_state):
        if not names_this_account(self.account_id, order.account, order_id, order):
            if order_id > 0 or order.permId:
                key = order_key(order.clientId, order_id, order.permId)
                self._foreign.add(key)
                self._held.pop(key, None)
            return
        key = order_key(order.clientId, order_id, order.permId)
        record = open_order_record(order_id, contract, order, order_state)
        self._sink(record)
        self._client_ids[key] = record.client_order_id
        self._release(key)

    def _on_order_status(self, *args):
        order_id, perm_id, client_id = args[0], args[5], args[8]
        key = order_key(client_id, order_id, perm_id)
        if key in self._foreign:
            return
        owner_known = key in self._client_ids or key in self._rejections
        if key in self._held or not owner_known:
            # Statuses still held (one whose record failed, for instance) are
            # older than this one, so it queues behind them: a held Submitted
            # must never be recorded after a later Cancelled.
            self._held.setdefault(key, deque()).append(args)
            if owner_known:
                self._release(key)
            return
        self._status(key, *args)

    def _release(self, key):
        """Record the statuses held for an order now known to be this account's, in arrival order.

        Each leaves the hold only once recorded, so a sink failure keeps the
        rest for the next release.
        """
        held = self._held.get(key)
        while held:
            self._status(key, *held[0])
            held.popleft()
        self._held.pop(key, None)

    def _status(self, key, order_id, status, filled, remaining, avg_fill_price, perm_id,
                parent_id, last_fill_price, client_id, why_held, mkt_cap_price):
        code = reason = None
        if status in ENDED_BY_REJECTION and key in self._rejections:
            lifecycle = "invalid"
            code, reason = self._rejections[key]
        elif status in STATUS_LIFECYCLE:
            lifecycle = STATUS_LIFECYCLE[status]
        else:
            raise UnrecognisedOrderReport(
                "order {} of client {} reported status {!r}".format(order_id, client_id, status))
        report = OrderStatusReport(
            client_id=client_id, broker_order_id=order_id, perm_id=perm_id,
            client_order_id=self._client_ids.get(key), ibkr_status=status,
            lifecycle=lifecycle, filled=to_decimal(filled, "filled"),
            remaining=to_decimal(remaining, "remaining"),
            # Absent when unset, whatever is filled: a fill is recorded at its execution's price, never at these
            # (reports.OrderReportJournal), so an unfilled order's unset price stops nothing.
            avg_fill_price=_fill_price(avg_fill_price, "avgFillPrice"),
            last_fill_price=_fill_price(last_fill_price, "lastFillPrice"),
            ibkr_code=code, reason=reason)
        self._emit(key, report)

    def _on_error(self, req_id, code, message, *_):
        if req_id <= 0 or (code not in REJECTION_CODES and code not in PLACEMENT_REJECTION_CODES):
            return
        key = order_key(self.client_id, req_id, None)
        if key in self._foreign:
            return
        if code in PLACEMENT_REJECTION_CODES and (key not in self._placed or self._shown(key)):
            return
        # IBKR's rejection is remembered first, even if sink fails below: it
        # is what classifies an Inactive or Cancelled status of the order,
        # whether that status came after it or is held from before it.
        self._rejections[key] = (code, message)
        # Statuses held before the rejection arrived precede it.
        self._release(key)
        previous = self._last.get(key)
        self._emit(key, OrderStatusReport(
            client_id=self.client_id, broker_order_id=req_id,
            perm_id=previous.perm_id if previous else None,
            client_order_id=self._client_ids.get(key), ibkr_status=None, lifecycle="invalid",
            filled=previous.filled if previous else None,
            remaining=previous.remaining if previous else None,
            avg_fill_price=None, last_fill_price=None, ibkr_code=code, reason=message))

    def _emit(self, key, report):
        previous = self._last.get(key)
        if previous is not None:
            if report.lifecycle == "invalid" and previous.lifecycle == "invalid":
                return
            if report == previous:
                return
        self._sink(report)
        self._last[key] = report

    def _on_exec_details(self, req_id, contract, execution, received_at=None):
        if not names_this_account(self.account_id, execution.acctNumber, execution.orderId, execution,
                                  exec_id=execution.execId):
            return
        if execution.execId in self._executions:
            return
        unchecked = self._unverified_receipt()
        report = execution_report(contract, execution, (received_at or unchecked) if unchecked is not None else None)
        self._sink(report)
        self._executions.add(execution.execId)

    def _on_commission_report(self, report):
        # A commission report carries no account; it belongs to this account
        # only if its execution did. IBKR resends it whenever executions are
        # requested again (reconnect matching), so it is recorded once.
        if report.execId not in self._executions or report.execId in self._commissions:
            return
        # The pinned ibapi reports it as CommissionAndFeesReport, whose amount
        # is commissionAndFees (deploy/versions.env); read exactly that field.
        self._sink(CommissionReport(report.execId, to_decimal(report.commissionAndFees, "commission"),
                                    report.currency))
        self._commissions.add(report.execId)


def collect_broker_orders(conn, *, for_snapshot=False):
    """Read every open order and this session's executions for the configured account.

    Uses reqAllOpenOrders, not reqOpenOrders, so orders placed by hand or by
    another client are seen too (ADR 0019 compares both sets). Executions
    reach back only to midnight through Gateway (ADR 0025 point 5).

    The open orders are the answer to this read's own request, the one list
    outstanding on the link, and end on the first end taken after it was
    asked (Connection.ask_all_open_orders): an end Gateway volunteers as a
    session starts is taken before the first request, and an earlier
    list's late rows and end before this one is asked. A start or reconnect
    reads through collect_settled_broker_orders, which takes a list as
    whole only once two reads agree.

    For a snapshot, one completed list showing the same order both open
    and finished raises OpenOrdersUnsettled even if executions never end
    (ADR 0019, one cutoff), whether its openOrder rows disagree or an
    orderStatus received while the list was read disagrees with them. A
    status carries no account, so only a key this account's openOrder
    names in the list is judged by one. An unended list still needs its
    link dropped. Other reads keep each order's last row.

    A row's account is checked before its numbers and times are read
    (names_this_account): one of another account's that cannot be read must
    not stop this account's adapter, one of this account's raises ValueError,
    and a row naming no account raises AccountNotNamed whatever its numbers.
    """
    conn.require_connected()
    account = conn.config.account_id
    exec_req = conn.new_req_id()
    ticket = conn.ask_all_open_orders()
    conn.api.req_executions(exec_req, account)
    open_orders = {}
    executions = {}
    conflict = None
    # For a snapshot, each order's evidence inside this list, from its
    # openOrder rows and its orderStatus callbacks: whether each said
    # finished. A status carries no account, so it counts only for a key
    # this account's openOrder names in this list; one arriving first waits
    # in statuses for that row (ADR 0019, one cutoff).
    finished_said = {}
    statuses = {}
    seen = set()
    orders_done = execs_done = False
    for event in conn.events(conn.config.request_timeout):
        if not conn.connected:
            break
        name, args = event.name, event.args
        if name == "open_order" and conn.open_order_list(ticket) == LIST_READING:
            try:
                seen.add(order_key(getattr(args[2], "clientId", None), args[0], getattr(args[2], "permId", None)))
            except UnrecognisedOrderReport:
                pass
            if names_this_account(account, args[2].account, args[0], args[2]):
                record = open_order_record(*args)
                key = order_key(record.client_id, record.broker_order_id, record.perm_id)
                said = finished_said.setdefault(key, set())
                said.add(record.ibkr_status in FINISHED)
                said.update(statuses.pop(key, ()))
                if for_snapshot and len(said) > 1 and conflict is None:
                    conflict = key
                open_orders[key] = record
        elif name == "order_status" and for_snapshot and conn.open_order_list(ticket) == LIST_READING:
            try:
                key = order_key(args[8], args[0], args[5])
            except UnrecognisedOrderReport:
                key = None
            if key is not None:
                said = finished_said.get(key)
                if said is None:
                    statuses.setdefault(key, set()).add(args[1] in FINISHED)
                else:
                    said.add(args[1] in FINISHED)
                    if len(said) > 1 and conflict is None:
                        conflict = key
        elif name == "exec_details" and args[0] == exec_req:
            if names_this_account(account, args[2].acctNumber, args[2].orderId, args[2], exec_id=args[2].execId):
                report = execution_report(args[1], args[2], unverified_receipt(conn, event.received_at))
                executions[report.exec_id] = report
        elif name == "exec_details_end" and args[0] == exec_req:
            execs_done = True
        orders_done = conn.open_order_list(ticket) == LIST_ENDED
        if orders_done and execs_done:
            break
    if conn.connected and orders_done and conflict is not None:
        raise OpenOrdersUnsettled(
            "IBKR's last open-order list shows {} both open and finished".format(order_label(conflict)))
    # A working status for an order no row of the list named, of any
    # account, belongs to no account anyone can tell: the list is no
    # reading of the account's working orders.
    unnamed = sorted(k for k, said in statuses.items() if False in said and k not in seen)
    if conn.connected and orders_done and unnamed:
        raise OpenOrdersUnsettled(
            "IBKR reported {} working during its last open-order list, which never named it".format(
                order_label(unnamed[0])))
    missing = []
    if not conn.connected:
        missing.append("connection")
    if not orders_done:
        missing.append("open-orders")
    if not execs_done:
        missing.append("executions")
    listed = tuple(open_orders[k] for k in sorted(open_orders))
    if missing:
        raise BrokerOrdersIncomplete(missing, listed if missing == ["executions"] else None)
    return BrokerOrders(
        open_orders=listed,
        executions=tuple(executions[k] for k in sorted(executions)))


def collect_settled_broker_orders(conn, disagreements=OPEN_ORDER_DISAGREEMENTS):
    """collect_broker_orders until two clean reads in a row agree; the later.

    Two reads agree when they show the same open orders (ids and IBKR
    states). After each read the link is pumped quiet
    (Connection.resync_open_orders); a read during which, or after which,
    a row or end arrived with no list outstanding (Connection.open_order_strays)
    may have been ended by an end not its own, so it is no read at all: it
    pairs with neither neighbour, and the quiet pump has brought the link
    level for the next. Two reads cut short in the same way therefore never
    agree (ADR 0025 point 5: matched in full before anything is sent).
    After disagreements disagreements in a row (a read that is no read
    counts as one), OpenOrdersUnsettled: the link is not reconciled (ADR
    0019: a list not read in full is unread). The account read is compared
    with the settled pair after it (agrees_with_account), so a book that
    changes between the reads is read again, not taken as unsettled.
    BrokerOrdersIncomplete and NotConnected as collect_broker_orders raises
    them.
    """
    previous = None
    for _ in range(disagreements + 1):
        strays = conn.open_order_strays
        current = collect_broker_orders(conn)
        conn.resync_open_orders()
        if conn.open_order_strays != strays:
            previous = None
            continue
        states = _order_states(current)
        if previous == states:
            return current
        previous = states
    raise OpenOrdersUnsettled(
        "IBKR's open orders did not agree in two clean reads in a row in {} reads".format(disagreements + 1))


def agrees_with_account(broker, account_orders):
    """Whether broker's working orders are the ones an account read lists (the rows snapshot.read_account gives)."""
    return _working(broker) == frozenset(row["broker_order_id"] for row in account_orders)


def snapshot_agrees(open_orders, account_orders, scale=0):
    """Whether the working orders of open_orders (OpenOrderRecords) are the account read's rows, side, instrument
    and quantity included (ADR 0019, one cutoff): a sale is sized net of them, so a sell the account read missed
    or understated must withhold the snapshot. A quantity that cannot be read disagrees."""
    try:
        working = {order_label(order_key(r.client_id, r.broker_order_id, r.perm_id)):
                   ({"BUY": "buy", "SELL": "sell"}.get(r.action), r.symbol, units(r.quantity, scale))
                   for r in open_orders if r.ibkr_status not in FINISHED}
    except (ValueError, UnrecognisedOrderReport):
        return False
    rows = {row["broker_order_id"]: (row["side"], row["instrument_id"], row["remaining_quantity"])
            for row in account_orders}
    return working == rows


def _order_states(broker):
    """The open orders broker shows, by identity and IBKR status."""
    return frozenset((order_key(r.client_id, r.broker_order_id, r.perm_id), r.ibkr_status) for r in broker.open_orders)


def _working(broker):
    """The orders broker shows still working, named as the account's records name them."""
    return frozenset(order_label(order_key(r.client_id, r.broker_order_id, r.perm_id))
                     for r in broker.open_orders if r.ibkr_status not in FINISHED)


def match_on_reconnect(expected_client_order_ids, broker, client_id):
    """Match IBKR's orders and executions to the journal's expected tags; see ReconnectMatch.

    Only an order or execution placed under this engine's own client_id can
    be the journal's: collect_broker_orders also returns other clients'
    orders in the account, and one carrying an expected tag is unknown, not
    a match, so it can never satisfy reconciliation.
    """
    expected = set(expected_client_order_ids)
    # Each expected tag belongs to one IBKR order: the first open order (or,
    # if none is open, the first execution) carrying it. Further executions
    # of that order are its partial fills; another order with the same tag is
    # unknown.
    owner = {}
    matched = {}
    unknown = []
    for record in broker.open_orders:
        cid = record.client_order_id
        if record.client_id == client_id and cid in expected and cid not in matched:
            matched[cid] = record
            owner[cid] = order_key(record.client_id, record.broker_order_id, record.perm_id)
        else:
            unknown.append(record)
    executed = {}
    unknown_execs = []
    for report in broker.executions:
        cid = report.client_order_id
        if report.client_id == client_id and cid in expected:
            key = order_key(report.client_id, report.broker_order_id, report.perm_id)
            if owner.setdefault(cid, key) == key:
                executed.setdefault(cid, []).append(report)
                continue
        unknown_execs.append(report)
    executed = {k: tuple(v) for k, v in executed.items()}
    missing = tuple(sorted(expected - set(matched) - set(executed)))
    return ReconnectMatch(
        matched=matched, executed=executed, missing_at_broker=missing,
        unknown_at_broker=tuple(unknown), unknown_executions=tuple(unknown_execs),
        clean=not missing and not unknown and not unknown_execs)
