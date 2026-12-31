"""account.broker.snapshot, account.snapshot, market.mark.recorded and account.reconciliation payloads from one IBKR read.

ADR 0019 and its amendment of 2026-10-17 (reading 11): the broker snapshot is
IBKR's holdings with marks, net liquidation, Excess Liquidity and every open
order, taken together; the reconciliation is IBKR's positions and cash for
the engine to classify against its book. Both are recorded inputs, built
here as plain records that the transport maps to envelopes.

Every field is stated (the engine refuses a snapshot that omits positions,
open_orders or market_open, and fails closed): a list with nothing in it is
[], and a component that could not be read is named in "unreadable" and
carries no value. An unavailable balance is not zero (ADR 0019). Times are
whole seconds, as IBKR stamps them.

IBKR does not timestamp positions or balances, so as_of is IBKR's server time
asked for after every component was read; if the link failed before IBKR
could answer, it is the adapter's own receipt time, and every component is
then unreadable.

The owner's decision of 2026-10-18 (ADR 0019, ADR 0025 point 5 and ADR
0026 point 1, amended): one reading taken after a session's close and
before the next open, with no order working or pending at IBKR for the
account and no execution since the close, is the account as of that close.
From that one reading come the engine's account.snapshot (version 3, or cash versions 4/6/7,
account_snapshot_record) and the broker snapshot (version 2, or fractional version 3,
broker_snapshot_record), both stamped as of the close, the broker snapshot
stating the true read time beside it as evidence; when the reading cannot
stand for the close (the adapter checks the condition, loop.py), both are
stamped at the read time and the broker snapshot says why, so the engine
withholds the session as stale (ADR 0019's snapshot rule).

One price basis per snapshot, and per rule (ADR 0019, amended 2026-10-18).
A snapshot as of the close is valued at the close: each holding's mark is
the delivered bar's official close, the price the backtest marks at, and
its net liquidation, in both snapshots, is the total cash plus each holding
times that close (close_valuation), the basis of the sale back to 98% and
of Boost's sizing; IBKR's own net liquidation at the read is recorded
beside it (read_net_liquidation), the margin alarm's basis with Excess
Liquidity read with it. A snapshot at its read time is IBKR's own reading:
its net liquidation is IBKR's and each holding is marked at IBKR's last
price, mark_set false when IBKR gave none (ADR 0019: the sale back to 98%
is then withheld and the owner acts by hand). The market.mark.recorded
(version 2, mark_record) is the official close, with IBKR's last price
beside it, which the engine's price band compares a checked order with when
it is set (ADR 0026 point 3, amended 2026-10-18).

IBKR's last price (read_marks) is its LAST tick for the contract, from a
one-off market-data snapshot: a quote, a previous close or a delayed price
is never taken for it, and only a request that completed with no price that
is not valid gives one.
"""
import decimal
import logging
import math
from collections import namedtuple
from datetime import datetime, timezone
from types import SimpleNamespace

from account import EXCESS_LIQUIDITY, NET_LIQUIDATION, SETTLED_CASH, TOTAL_CASH, account_tags
from account import SnapshotIncomplete, SnapshotInvalid, _add_position, _server_time, ask_account_values
from account import end_account_values
from connection import LIST_ENDED, LIST_READING, NotConnected
from masking import mask_accounts
from orders import FINISHED, UnrecognisedOrderReport, names_this_account, open_order_record, order_key, order_label
from sender import CURRENCY, EXCHANGE, SEC_TYPE
from spelling import ibkr_symbol
from values import is_unset_figure, to_decimal
from quantities import SCALE, quantity_scale, units, shares
from wire import kinds

log = logging.getLogger("ibkr")

# The read time beside the stamp.
BROKER_SNAPSHOT_TYPE, BROKER_SNAPSHOT_VERSION = kinds.BROKER_SNAPSHOT
# What Boost reads.
ACCOUNT_SNAPSHOT_TYPE, ACCOUNT_SNAPSHOT_VERSION = kinds.ACCOUNT_SNAPSHOT
# Version 3 with IBKR's settled and total cash, what the momentum engine
# reads (ADR 0026 point 2).
ACCOUNT_SNAPSHOT_CASH_VERSION = kinds.ACCOUNT_SNAPSHOT_CASH[1]
# The cash version in D7-F's fixed-point units, and the same without settled
# cash, which account_snapshot_record writes when IBKR gave none (ADR 0015;
# ADR 0026, D7-F).
ACCOUNT_SNAPSHOT_FRACTIONAL_VERSION = kinds.ACCOUNT_SNAPSHOT_FRACTIONAL_CASH[1]
ACCOUNT_SNAPSHOT_NO_SETTLED_VERSION = kinds.ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH[1]
# IBKR's last price beside the mark.
MARK_TYPE, MARK_VERSION = kinds.MARK
# Version 2 with the IBKR contract the mark is for, as reqContractDetails
# resolved it (ADR 0026 point 3).
MARK_CONTRACT_VERSION = kinds.MARK_CONTRACT[1]
RECONCILIATION_TYPE, RECONCILIATION_VERSION = kinds.RECONCILIATION
MORNING = "morning"

# The payloads' unreadable markers (internal/event).
EXCESS = "excess-liquidity"
NET = "net-liquidation"
OPEN_ORDERS = "open-orders"
POSITIONS = "positions"
CASH = "total-cash"
# Version 4's settled cash: unread in a reading for a configuration that
# needs it (account.account_tags) when IBKR did not give it in full.
SETTLED = "settled-cash"

# How many market-data snapshots are asked for at once: IBKR's market-data
# lines (TWS API "Market Data Lines": at least 100 concurrent requests per
# account, more only with more commissions or booster packs). An IRA marks
# its 500 ranked members, so they are asked for in batches well inside it;
# Boost's few holdings are one batch, as before.
MARK_BATCH = 50
# The one kind of contract a mark is resolved to, the one the engine trades
# (sender.SEC_TYPE, CURRENCY, EXCHANGE): a US-dollar stock routed by SMART.
CONTRACT_SEC_TYPE, CONTRACT_CURRENCY, CONTRACT_EXCHANGE = SEC_TYPE, CURRENCY, EXCHANGE

# IBKR's tick type for the last traded price (TWS API "Tick Types": 4, LAST),
# the only tick read_marks takes as a mark.
LAST_PRICE_TICK = 4

# The currency the engine's balances are in; a balance in another is unreadable.
BASE_CURRENCY = "USD"
# Each balance's unread marker.
MARKERS = {NET_LIQUIDATION: NET, EXCESS_LIQUIDITY: EXCESS, TOTAL_CASH: CASH, SETTLED_CASH: SETTLED}

# The unended marker of an account-values download IBKR had not ended: its
# accountDownloadEnd carries no request ID, so a late one would end a later
# read's download early (AccountReading.unended).
ACCOUNT_VALUES = "account-values"

# IBKR's order statuses as an open order's status in the snapshot: one that
# can still execute is working, pending or cancel-pending (a cancel-pending
# order may still fill). Inactive is pending, since IBKR also uses it for an
# order it holds back, which may yet execute: counting it can only shrink a
# sale, never sell a share not held. Finished orders are not open.
OPEN_STATUS = {
    "PreSubmitted": "working",
    "Submitted": "working",
    "PendingSubmit": "pending",
    "ApiPending": "pending",
    "Inactive": "pending",
    "PendingCancel": "cancel-pending",
}

Record = namedtuple("Record", "event_type schema_version payload")
"""One recorded input: its event type, schema version and JSON-ready payload."""

AccountReading = namedtuple("AccountReading", (
    "account_id positions balances open_orders unread as_of unended summary quantity_scale"), defaults=(frozenset(), "", 0))
"""One read of the account. positions maps symbol to exact Decimal shares (legacy whole shares stay ints), balances
tag to Money, open_orders lists open-order payload rows; unread holds the
components that could not be read; as_of is a whole-second UTC datetime.
unended names the components whose answers carry no request ID (positions,
open orders, the account values) that were asked for and that IBKR had not
ended when the read gave up, however it gave up (a timeout, an error,
Gateway losing IBKR's servers, which it restores on the same socket, or the
link closing): their late answers may still arrive on that link, where
nothing tells them from a later read's, so no later read on that link can
be trusted to be complete.
summary says what became of the account values (account.AccountValues), as
logged: they ended (naming any balance missing, in another currency or
unreadable), IBKR answered an error while they downloaded (its code and
message, account numbers masked), they did not end in time, or the link
went first.

Rule: ADR 0019 (an unavailable balance is not zero; collection failures with
explicit missing components). Callers must treat every component in unread
as unavailable, never as zero, and must not combine a reading with one taken
before a link change."""


def margin_balance_problems(balances):
    """Return each balance tag the engine cannot use for its margin alarm, with why (ADR 0019, amended 2026-10-18).

    Check each USD balance independently for non-finite values. Positive
    net liquidation and nonzero Excess Liquidity must also survive conversion
    to float without rounding to zero. As in Gate.cushion, divide the transmitted
    floats only for positive net liquidation. A non-finite ratio or one
    that underflows to zero makes Excess Liquidity unreadable. Either way
    the reading has an unread component, so no caller uses it (ADR 0019: an
    unavailable balance is not zero).
    """
    problems, usable = {}, {}
    for tag in (NET_LIQUIDATION, EXCESS_LIQUIDITY):
        balance = balances.get(tag)
        if balance is None or balance.currency != BASE_CURRENCY:
            continue
        value = float(balance.amount)
        if not math.isfinite(value):
            problems[tag] = None
        elif tag == NET_LIQUIDATION and balance.amount > 0 and value == 0:
            problems[tag] = "positive but zero in the engine's numbers"
        elif tag == EXCESS_LIQUIDITY and balance.amount != 0 and value == 0:
            problems[tag] = "nonzero but zero in the engine's numbers"
        else:
            usable[tag] = value
    if len(usable) == 2:
        problems.update(margin_pair_problems(usable[EXCESS_LIQUIDITY], usable[NET_LIQUIDATION]))
    return problems


def margin_pair_problems(excess, nl):
    """Check the floats Gate.cushion uses, whether fresh or saved (ADR 0019, amended 2026-10-18)."""
    problems = {tag: None for tag, value in ((EXCESS_LIQUIDITY, excess), (NET_LIQUIDATION, nl))
                if not math.isfinite(value)}
    if problems or nl <= 0:
        return problems
    try:
        ratio = excess / nl
    except OverflowError:
        ratio = math.inf
    if not math.isfinite(ratio):
        problems[EXCESS_LIQUIDITY] = "its ratio to net liquidation is not finite"
    elif ratio == 0 and excess != 0:
        problems[EXCESS_LIQUIDITY] = "its ratio to net liquidation underflows to zero"
    return problems


def unreadable_margin_balances(balances):
    """The tags of margin_balance_problems: the balances the margin alarm cannot use (ADR 0019)."""
    return set(margin_balance_problems(balances))


def read_account(conn, *, for_snapshot=False):
    """Read positions, the account values and every open order in one pass.

    The balances are a fresh download of IBKR's account values
    (account.AccountValues: subscribed, taken to its end, unsubscribed), so
    no read depends on IBKR honouring an earlier read's cancel.

    Nothing that fails to be read here raises: each component that did not
    arrive, came in a form the engine cannot represent, or was lost with the
    link is marked unread, so the record still states what could be read. An
    open order naming no account does raise (orders.AccountNotNamed): it is
    a stop for a person, not a list to read again (ADR 0025 point 5). A
    position row naming no account leaves the positions unread, the summary
    saying why (account._add_position; ADR 0025, amended 2026-12-14). If
    IBKR lists the same contract twice for this account in one read, the
    positions stay unread even if either quantity is zero (account._add_position,
    ADR 0019). A link that changed state at all during the read (Connection.link_changes:
    lost, even if Gateway restored it, or dropped) leaves every component
    unread: nothing read before an outage is combined with anything read
    after it (ADR 0019: one cutoff; ADR 0025 point 5).

    Callers must treat each component the record marks unread as unavailable,
    not zero, and reconcile from a fresh read before using any of them (ADR
    0019: an unavailable balance is not zero).
    """
    account = conn.config.account_id
    # The balances this reading needs, each with its unread marker: Boost's
    # three, and an IRA's settled cash (account.account_tags).
    needed = tuple((tag, MARKERS[tag]) for tag in account_tags(conn.config))
    balance_markers = {component for _, component in needed}
    unread = set()
    reasons = []
    scale = quantity_scale(conn.config)
    position_rows = {}
    positions, balances, orders = {}, {}, {}
    # For a broker snapshot an order status IBKR sends during the read's
    # own list is evidence against its row (_take); other reads keep each
    # order's last row (ADR 0019, one cutoff).
    statuses = {} if for_snapshot else None
    seen = set()
    received = conn.now_utc()
    done = {"positions": False, "summary": False, "orders": False}
    summary = None
    changes = conn.link_changes
    asked = conn.connected
    if asked:
        # The account values first, before anything is asked: what is pumped
        # settling them is consumed (Connection.settle_account_values).
        try:
            conn.settle_account_values()
        except NotConnected:
            asked = False
    if asked:
        # The open orders are this read's own list, ended only by its own
        # end, and asked first: an earlier list still outstanding is waited
        # for before anything else is asked (Connection.ask_all_open_orders).
        try:
            ticket = conn.ask_all_open_orders()
        except NotConnected:
            asked = False
    if asked:
        conn.api.req_positions()
        try:
            summary = ask_account_values(conn, account)
            for event in conn.events(conn.config.request_timeout):
                if not conn.connected:
                    break
                _take(event, account, summary, position_rows, positions, orders, unread, done,
                      conn.open_order_list(ticket), scale, reasons, statuses, seen)
                done["orders"] = conn.open_order_list(ticket) == LIST_ENDED
                if all(done.values()):
                    break
        except NotConnected:
            pass  # the link went before the values were asked for: every component is unread below
        finally:
            if conn.connected:
                conn.api.cancel_positions()
            end_account_values(conn, account, summary)
        if summary is not None:
            balances, invalid = summary.balances()
            invalid.update(unreadable_margin_balances(balances))
            _log_summary(conn, summary, balances, invalid)
    as_of = None
    if conn.connected:
        try:
            as_of = datetime.fromtimestamp(_server_time(conn, conn.config.request_timeout), timezone.utc)
        except SnapshotIncomplete:
            pass
    # A working status for an order no row of the list named, of any
    # account, is an order the list left out: open orders are unread, as
    # in the final list (orders.collect_broker_orders; ADR 0019, one cutoff).
    unnamed = sorted(k for k, said in (statuses or {}).items() if False in said and k not in seen)
    if unnamed:
        unread.add(OPEN_ORDERS)
        reasons.append("IBKR reported {} working during the open-order list, which never named it".format(
            order_label(unnamed[0])))
    link_changed = conn.link_changes != changes
    if not conn.connected or as_of is None or link_changed:
        # A read with no server time after it is not bounded by IBKR's clock.
        unread.update({POSITIONS, OPEN_ORDERS} | balance_markers)
        as_of = received
    if not done["positions"]:
        unread.add(POSITIONS)
    if not done["orders"]:
        unread.add(OPEN_ORDERS)
    if summary is None or not summary.ended or summary.error is not None:
        unread.update(balance_markers)
    else:
        unread.update(MARKERS[tag] for tag in invalid)
    for tag, component in needed:
        if tag not in balances:
            # ADR 0019: only an ended download with no row means unavailable.
            # Invalid rows retain their unread marker; version 4 still requires it.
            if (tag == SETTLED_CASH and conn.config.account_snapshot_version == ACCOUNT_SNAPSHOT_FRACTIONAL_VERSION
                    and summary is not None and summary.ended and summary.error is None
                    and tag not in invalid):
                continue
            unread.add(component)
        elif balances[tag].currency != BASE_CURRENCY:
            unread.add(component)
    unended = set()
    if asked:
        if not done["positions"]:
            unended.add(POSITIONS)
        if not done["orders"]:
            unended.add(OPEN_ORDERS)
        if summary is not None and not summary.ended:
            unended.add(ACCOUNT_VALUES)
    return AccountReading(
        quantity_scale=scale,
        unended=frozenset(unended),
        account_id=account,
        positions={} if POSITIONS in unread else positions,
        balances={} if link_changed else balances,
        open_orders=[] if OPEN_ORDERS in unread else sorted((o for o in orders.values() if o is not None),
                                                           key=lambda o: o["broker_order_id"]),
        unread=frozenset(unread),
        as_of=as_of.replace(microsecond=0),
        summary=("the link to IB Gateway was lost or dropped during the read, so none of it stands"
                 if link_changed else _summary_outcome(conn, summary, balances, invalid) if summary is not None else
                 "not asked: the link to IB Gateway was down") + ("; " + "; ".join(reasons) if reasons else ""))


def _summary_outcome(conn, summary, balances, invalid):
    """What became of the account values (account.AccountValues), for the log and the reading, account numbers masked.

    Rule: ADR 0019 (collection failures with explicit missing components):
    values not read in full say why: IBKR's error, no end in time, the link
    gone, or, when they ended, each balance missing, in another currency or
    unreadable.
    """
    if summary.error is not None:
        code, message = summary.error
        text = "errored: IBKR code {}: {}".format(code, message)
    elif not summary.ended:
        text = ("did not end within {}s".format(conn.config.request_timeout) if conn.connected
                else "the link to IB Gateway went before it ended")
    else:
        problems = []
        margin = margin_balance_problems(balances)
        for tag in summary.tags:
            foreign = summary.foreign_by_balance.get(tag) if tag in summary.taken_by_ledger else None
            if tag in invalid and foreign:
                problems.append("{} unreadable: cash in {}".format(MARKERS[tag], ", ".join(foreign)))
            elif tag in invalid and margin.get(tag):
                problems.append("{} unreadable: {}".format(MARKERS[tag], margin[tag]))
            elif tag in invalid:
                problems.append("{} unreadable".format(MARKERS[tag]))
            elif tag not in balances:
                problems.append("{} unavailable".format(tag) if tag == SETTLED_CASH and conn.config.account_snapshot_version == ACCOUNT_SNAPSHOT_FRACTIONAL_VERSION
                                else "{} missing".format(tag))
            elif balances[tag].currency != BASE_CURRENCY:
                problems.append("{} in {}".format(tag, balances[tag].currency))
        text = "ended" + ("; " + ", ".join(problems) if problems else "")
    return mask_accounts(text, conn.config.account_id)


def _log_summary(conn, summary, balances, invalid):
    """Log what became of one account-values download (_summary_outcome); one not read in full is a warning.

    Rule: ADR 0019 (collection failures with explicit missing components):
    values not read in full are logged as a warning, never as success.
    """
    outcome = _summary_outcome(conn, summary, balances, invalid)
    level = logging.INFO if outcome == "ended" else logging.WARNING
    log.log(level, "ibkr account values %s", outcome)


def _take(event, account, summary, position_rows, positions, orders, unread, done, open_order_list, scale=0, reasons=None,
          statuses=None, seen=None):
    """Apply one callback to the read; an open order counts only while the read's own list is answered.

    So does an order status, as evidence against its order's row: one on
    the other side of FINISHED from it leaves open orders unread (ADR 0019,
    one cutoff). A status carries no account, so it counts only for a key
    this account's row names; one before its row waits in statuses. For a
    snapshot, seen gathers the key of every row of the list, of any account.
    """
    name, args = event.name, event.args
    if name == "position":
        _take_position(position_rows, positions, account, unread, *args, scale=scale, reasons=reasons)
    elif name == "position_end":
        done["positions"] = True
    elif summary.take(event):
        done["summary"] = summary.answered
    elif name == "open_order" and open_order_list == LIST_READING:
        if seen is not None and statuses is not None:
            try:
                seen.add(order_key(getattr(args[2], "clientId", None), args[0], getattr(args[2], "permId", None)))
            except UnrecognisedOrderReport:
                pass
        _take_order(orders, account, unread, *args, scale=scale, reasons=reasons, statuses=statuses)
    elif name == "order_status" and open_order_list == LIST_READING and statuses is not None:
        try:
            key = order_key(args[8], args[0], args[5])
        except UnrecognisedOrderReport:
            return
        if key in orders:
            if (orders[key] is None) != (args[1] in FINISHED):
                unread.add(OPEN_ORDERS)
        else:
            statuses.setdefault(key, set()).add(args[1] in FINISHED)


def _take_position(position_rows, positions, account, unread, row_account, contract, quantity, avg_cost,
                   scale=0, reasons=None):
    """Read one stock position under the configured D7 policy (ADR 0026), never rounding the quantity.

    Skip another account's row. A row naming no account or a contract listed twice for this account in one
    read leaves the positions unread, even if either quantity is zero (account._add_position, ADR 0019).
    position_rows holds readable rows by contract ID. Pass the same dict for every row of one read and
    a fresh dict for each new read.
    """
    try:
        row = _add_position(position_rows, account, row_account, contract, quantity, avg_cost)
    except SnapshotInvalid as err:
        _quantity_refused(unread, POSITIONS, str(err), reasons)
        return
    if row is None:
        return  # another account's
    try:
        count = units(row.quantity, scale, "position " + row.symbol)
    except ValueError as err:
        _quantity_refused(unread, POSITIONS, str(err), reasons)
        return
    if count == 0:
        return  # an empty holding is stated by absence
    if (row.sec_type != "STK" or row.currency != BASE_CURRENCY or row.symbol in positions):
        unread.add(POSITIONS)
        return
    positions[row.symbol] = shares(count, scale) if scale else count


def _take_order(orders, account, unread, order_id, contract, order, order_state, scale=0, reasons=None, statuses=None):
    """One open order as the payload lists it, keyed by its identity across the login; AccountNotNamed if IBKR names
    no account on it (orders.names_this_account).

    A finished order is absent from the payload, but its key is kept in
    orders as None: one list showing the same order both working and
    finished leaves open orders unread (ADR 0019, one cutoff), whichever
    row came first.
    """
    if not names_this_account(account, order.account, order_id, order):
        return
    status = getattr(order_state, "status", None)
    if status in FINISHED:
        try:
            key = order_key(getattr(order, "clientId", None), order_id, getattr(order, "permId", None))
        except UnrecognisedOrderReport:
            return
        if orders.get(key) is not None or False in (statuses or {}).pop(key, ()):
            unread.add(OPEN_ORDERS)
        orders[key] = None
        return
    try:
        record = open_order_record(order_id, contract, order, order_state)
        key = order_key(record.client_id, record.broker_order_id, record.perm_id)
    except (UnrecognisedOrderReport, ValueError):
        unread.add(OPEN_ORDERS)
        return
    if (key in orders and orders[key] is None) or True in (statuses or {}).pop(key, ()):
        unread.add(OPEN_ORDERS)
        return
    side = {"BUY": "buy", "SELL": "sell"}.get(record.action)
    try:
        count = units(record.quantity, scale, "open order " + record.symbol)
    except ValueError as err:
        _quantity_refused(unread, OPEN_ORDERS, str(err), reasons)
        return
    if status not in OPEN_STATUS or side is None or count <= 0:
        unread.add(OPEN_ORDERS)
        return
    orders[key] = {
        "broker_order_id": order_label(key),
        "client_order_id": record.client_order_id or "",
        "instrument_id": record.symbol,
        "side": side,
        "status": OPEN_STATUS[status],
        # IBKR's openOrder carries the order's total, not what is left; the
        # total is never less than the remainder, so a sale sized net of it
        # can only be smaller, never sell a share not held.
        "remaining_quantity": count,
    }


def read_marks(conn, con_ids):
    """IBKR's mark for each symbol of con_ids (symbol to IBKR's contract ID): {symbol: Decimal}.

    One market-data snapshot per contract, asked MARK_BATCH at a time (in
    symbol order), each batch together and waited for up
    to the configuration's mark_timeout, which outlasts the 11-second window
    at whose end IBKR ends a snapshot (config.MARK_TIMEOUT). A symbol has a mark only when
    its request completed (IBKR ended its snapshot) and every LAST price it
    carried was set, finite and positive, the mark being the last of them.
    An unset or invalid LAST fails the whole request, even if a valid tick
    follows. A refusal (such as no market-data permission), no LAST or a
    timeout (cancelled) also gives no mark (ADR 0019).
    Nothing here raises: with the link down there are no marks, not even a
    batch's read before it went.
    """
    symbols = sorted(con_ids)
    prices = {}
    for start in range(0, len(symbols), MARK_BATCH):
        batch = {s: con_ids[s] for s in symbols[start:start + MARK_BATCH]}
        prices.update(_read_mark_batch(conn, batch))
        if not conn.connected:
            return {}
    return prices


def _finite_positive(price):
    """True when a LAST price is a real, finite, positive number (ADR 0019).

    A bool is no price, and an integer too large for a float is not finite
    here: this never raises, so read_marks keeps its contract.
    """
    if not isinstance(price, (int, float)) or isinstance(price, bool):
        return False
    try:
        return math.isfinite(price) and price > 0
    except OverflowError:
        return False


def _read_mark_batch(conn, con_ids):
    """read_marks for one batch of at most MARK_BATCH contracts."""
    if not conn.connected or not con_ids:
        return {}
    asked = {}
    for symbol in sorted(con_ids):
        req_id = conn.new_req_id()
        asked[req_id] = symbol
        conn.paced(conn.api.req_mkt_data, req_id, SimpleNamespace(
            conId=con_ids[symbol], symbol=ibkr_symbol(symbol), secType=SEC_TYPE, currency=CURRENCY, exchange=EXCHANGE))
    prices, failed, ended = {}, set(), set()
    try:
        for event in conn.events(conn.config.mark_timeout):
            if not conn.connected:
                break
            # Another callback (an order report, say) may carry no request ID.
            req_id = event.args[0] if event.args else None
            if not isinstance(req_id, int) or req_id not in asked or req_id in ended:
                continue
            if event.name == "tick_price" and event.args[1] == LAST_PRICE_TICK:
                price = event.args[2]
                if not _finite_positive(price):
                    failed.add(req_id)
                    continue
                mark = to_decimal(price, "mark")
                if is_unset_figure(mark):
                    failed.add(req_id)
                else:
                    prices[req_id] = mark
            elif event.name in ("tick_snapshot_end", "error"):
                if event.name == "error":
                    failed.add(req_id)
                ended.add(req_id)
            if len(ended) == len(asked):
                break
    finally:
        if conn.connected:
            for req_id in sorted(set(asked) - ended):
                conn.paced(conn.api.cancel_mkt_data, req_id)
    if not conn.connected:
        return {}
    return {asked[r]: prices[r] for r in sorted(ended - failed) if r in prices}


Contract = namedtuple("Contract", "symbol con_id exchange primary_exchange currency")
"""One IBKR contract a name resolved to (resolve_contracts): IBKR's conId, the SMART routing it was asked on, its
primary exchange and currency."""

# How many contract-details requests are outstanding at once. Their rate is
# the connection's shared pacer's (Connection.paced: under IBKR's 50
# messages a second, cancels included), so a batch answered at once and the
# next one never make a burst together.
CONTRACT_BATCH = 40
# How many times a name whose answer did not end is asked: once, then once
# more after the rest of the batch. An answer IBKR has not finished is not a
# refusal (IBKR's error, such as 200, which is final and never asked again),
# so a slow Gateway does not leave a pick without a mark; one that does not
# end the second time gets none (ADR 0025, amended 2026-10-29).
CONTRACT_ASKS = 2


def resolve_contracts(conn, symbols, configured):
    """(contracts, refused) for symbols, each resolved by name with IBKR's reqContractDetails; None if the link went.

    ADR 0026 point 3 and ADR 0025 (amended 2026-10-29): an IRA's mark states
    the IBKR contract it is for, and a stock newly picked is in no
    configuration, so its contract is looked up by name, in IBKR's spelling
    (spelling.ibkr_symbol), as a US-dollar stock on SMART. contracts maps a symbol to
    its Contract when IBKR answered with exactly one contract, and that
    contract is the name's own: IBKR's symbol and local symbol are the
    spelling asked, a stock (STK), in US dollars, on SMART, with a positive
    conId and a primary exchange, and the conId configured for it
    (configured, config.con_ids) when there is one. refused maps every other
    symbol to why: IBKR's error under the request (200, no security
    definition; final for this reading attempt), an answer that did not end within
    the request_timeout when asked CONTRACT_ASKS times, more than one
    contract (ambiguous: never a guess), one that is not the name's own, or
    one that contradicts the configured conId. A refused name is given no
    mark, so the engine refuses any order for it (missing-mark), never sizes
    it on another contract. Every request goes through the connection's
    pacer. A link that changed during the requests gives None: nothing read
    on it stands (ADR 0019, one cutoff), and the caller waits for it to be
    reconciled.
    """
    contracts, refused = {}, {}
    changes = conn.link_changes
    pending = sorted(set(symbols))
    for ask in range(1, CONTRACT_ASKS + 1):
        unended = []
        for start in range(0, len(pending), CONTRACT_BATCH):
            answered = _ask_contracts(conn, pending[start:start + CONTRACT_BATCH], changes)
            if answered is None:
                return None
            for symbol, (state, value) in answered.items():
                if state == "unended":
                    unended.append(symbol)
                elif state == "error":
                    code, message = value
                    refused[symbol] = "IBKR answered its contract request with error {}: {}".format(
                        code, mask_accounts(str(message), conn.config.account_id))
                else:
                    contract, why = _one_contract(symbol, value, configured.get(symbol))
                    if contract is None:
                        refused[symbol] = why
                    else:
                        contracts[symbol] = contract
        pending = unended
        if not pending:
            break
    for symbol in pending:
        refused[symbol] = "IBKR's answer to its contract request did not end within {}s, asked {}".format(
            conn.config.request_timeout, {2: "twice"}.get(CONTRACT_ASKS, "{} times".format(CONTRACT_ASKS)))
    return contracts, refused


def _ask_contracts(conn, names, changes):
    """{symbol: (state, value)} for one batch of contract lookups: ("answered", details), ("error", (code, message))
    or ("unended", None); None if the link went or changed (see resolve_contracts)."""
    if not conn.connected or conn.link_changes != changes:
        return None
    asked, answers, ended, errors = {}, {}, set(), {}
    try:
        for symbol in names:
            req_id = conn.new_req_id()
            asked[req_id] = symbol
            answers[req_id] = []
            conn.paced(conn.api.req_contract_details, req_id, SimpleNamespace(
                symbol=ibkr_symbol(symbol), secType=CONTRACT_SEC_TYPE, currency=CONTRACT_CURRENCY,
                exchange=CONTRACT_EXCHANGE))
            if not conn.connected:
                return None
        for event in conn.events(conn.config.request_timeout):
            if not conn.connected:
                break
            req_id = event.args[0] if event.args else None
            if not isinstance(req_id, int) or isinstance(req_id, bool) or req_id not in asked or req_id in ended:
                continue
            if event.name == "contract_details" and len(event.args) >= 2:
                answers[req_id].append(event.args[1])
            elif event.name == "contract_details_end":
                ended.add(req_id)
            elif event.name == "error":
                errors[req_id] = (tuple(event.args[1:3]) + ("", ""))[:2]
                ended.add(req_id)
            if len(ended) == len(asked):
                break
    except NotConnected:
        return None
    if not conn.connected or conn.link_changes != changes:
        return None
    out = {}
    for req_id, symbol in sorted(asked.items()):
        if req_id in errors:
            out[symbol] = ("error", errors[req_id])
        elif req_id not in ended:
            out[symbol] = ("unended", None)
        else:
            out[symbol] = ("answered", answers[req_id])
    return out


def _one_contract(symbol, answers, configured):
    """(Contract, "") for the one answer that is symbol's own US-dollar stock on SMART, else (None, why).

    The answer's symbol and local symbol must both be the name in IBKR's
    spelling (ibkr_symbol): a class share asked as "BRK B" is taken only from
    an answer IBKR spells "BRK B" itself, and is recorded under the data
    job's name, BRK.B.
    """
    if len(answers) != 1:
        return None, "IBKR gave {} contracts for it, not one{}".format(
            len(answers), " (ambiguous: none is taken)" if answers else "")
    details = answers[0]
    c = getattr(details, "contract", None)
    con_id = getattr(c, "conId", None)
    fields = {name: getattr(c, name, None) for name in ("symbol", "localSymbol", "secType", "currency", "exchange",
                                                         "primaryExchange")}
    spelled = ibkr_symbol(symbol)
    if fields["symbol"] != spelled:
        return None, "IBKR's contract is for {!r}, not {!r}".format(fields["symbol"], spelled)
    if fields["localSymbol"] != spelled:
        return None, "IBKR's contract's local symbol is {!r}, not {!r}".format(fields["localSymbol"], spelled)
    if (fields["secType"], fields["currency"], fields["exchange"]) != (
            CONTRACT_SEC_TYPE, CONTRACT_CURRENCY, CONTRACT_EXCHANGE):
        return None, "IBKR's contract is a {} {} contract on {}, not a {} {} contract on {}".format(
            fields["currency"], fields["secType"], fields["exchange"], CONTRACT_CURRENCY, CONTRACT_SEC_TYPE,
            CONTRACT_EXCHANGE)
    if not isinstance(con_id, int) or isinstance(con_id, bool) or con_id <= 0:
        return None, "IBKR's contract has no positive conId ({!r})".format(con_id)
    if not isinstance(fields["primaryExchange"], str) or not fields["primaryExchange"]:
        return None, "IBKR's contract names no primary exchange"
    if configured is not None and configured != con_id:
        return None, "IBKR resolved it to conId {}, but the configuration names {} (con_ids)".format(con_id, configured)
    return Contract(symbol, con_id, fields["exchange"], fields["primaryExchange"], fields["currency"]), ""


def _stamp(at):
    return at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _amount(reading, tag, component):
    return 0 if component in reading.unread else float(reading.balances[tag].amount)


def _as_of(reading, close, why):
    """The stamp of a reading: (as_of, as_of_close), as of close or at its read time (see the module)."""
    if (close is None) == (not why):
        raise ValueError("a snapshot is stamped either as of a close or at its read time with why it is not, "
                         "not both or neither")
    if close is None:
        return reading.as_of, False
    if close.tzinfo is None:
        raise ValueError("the close is a time with its zone")
    if close.replace(microsecond=0) != close or not close < reading.as_of:
        raise ValueError("a reading stands for a close only when taken after it, and a close is a whole second")
    return close, True


def close_valuation(reading, closes):
    """The account's net liquidation as of the close: its total cash plus each holding times its official close.

    closes maps a symbol to the delivered bar's official close. ADR 0019,
    amended 2026-10-18 (one price basis per rule): a reading that stands
    for the close is valued at the close, the price its marks are, never at
    IBKR's own valuation at the read, which moves with after-hours trading.
    A holding with no official close, or a total cash that could not be
    read, gives no valuation (ValueError), and so does a valuation that
    values.is_unset_figure refuses, such as one whose whole cents change on
    the way to the engine, or one the snapshot's float would not state
    exactly: it would not be the valuation the engine sizes from (ADR 0019).
    """
    if CASH in reading.unread or POSITIONS in reading.unread:
        raise ValueError("the account cannot be valued at the close: its {} could not be read".format(
            ", ".join(sorted(reading.unread & {CASH, POSITIONS}))))
    missing = sorted(s for s in reading.positions if s not in closes)
    if missing:
        raise ValueError("the account cannot be valued at the close: {} has no official close".format(
            ", ".join(missing)))
    # Exact or none: a sum Decimal's default precision would round is not the
    # account's valuation (ADR 0019).
    exact = decimal.Context(prec=decimal.MAX_PREC, traps=[decimal.Inexact, decimal.InvalidOperation])
    total = reading.balances[TOTAL_CASH].amount
    if not total:
        # A zero is plain zero: its written exponent carries no cents and,
        # summed exactly, would only add digits (ADR 0019).
        total = decimal.Decimal(0)
    try:
        for symbol in sorted(reading.positions):
            total = exact.add(total, exact.multiply(reading.positions[symbol], to_decimal(closes[symbol], "close")))
    except (decimal.Inexact, decimal.InvalidOperation):
        raise ValueError("the account cannot be valued at the close: its valuation is not exact") from None
    _sendable_valuation(total)
    return total


def _sendable_valuation(net_liquidation):
    """Raise ValueError unless the snapshot can state the exact close valuation (ADR 0019)."""
    if is_unset_figure(net_liquidation):
        raise ValueError("the account cannot be valued at the close: its valuation {} cannot be sent to the engine "
                         "to the cent".format(net_liquidation))
    # The snapshot states the float's shortest decimal, and readers take that
    # figure as the valuation: it must equal the exact valuation, even below
    # the cent (ADR 0019, "Quantities and unexplained cash residuals both
    # have zero tolerance").
    written = decimal.Decimal(repr(float(net_liquidation)))
    if written != net_liquidation:
        raise ValueError("the account cannot be valued at the close: its valuation {} would be written as {}"
                         .format(net_liquidation, written))


def broker_snapshot_record(reading, market_open, marks=None, close=None, why="", net_liquidation=None,
                           cash_drift=None, unexplained_cash=None):
    """The account.broker.snapshot (version 2) of reading, as of close or at its read time (see the module).

    With close, an aware datetime before the read, the snapshot is as of
    that close, its read time beside it, valued at the close: net_liquidation
    (close_valuation, required and checked by _sendable_valuation)
    is its net liquidation, IBKR's
    own at the read stated beside it as read_net_liquidation, cash_drift
    the cash drift the adapter accepted and unexplained_cash that drift
    added up (book_basis; each zero when not given). Otherwise why, which
    must be stated, says why the reading cannot stand for the close; it is
    stamped at its read time and is IBKR's own reading, so none of
    net_liquidation, cash_drift and unexplained_cash may be given. A
    snapshot as of the close with net liquidation read states IBKR's own,
    a positive figure (the margin alarm's basis; the engine refuses one
    without it, ADR 0019: an unavailable balance is not zero). market_open is the
    adapter's own statement that the market was open at the stamp, and must
    be a bool. marks maps a symbol to its mark, on the snapshot's own basis;
    a holding with no mark has mark_set false.
    """
    if not isinstance(market_open, bool):
        raise TypeError("market_open must be stated as True or False")
    as_of, as_of_close = _as_of(reading, close, why)
    if as_of_close and net_liquidation is None:
        raise ValueError("a snapshot as of the close is valued at the close: its net liquidation is stated")
    if as_of_close:
        _sendable_valuation(net_liquidation)
    if not as_of_close and (net_liquidation is not None or cash_drift is not None or unexplained_cash is not None):
        raise ValueError("a snapshot at its read time is IBKR's own reading: no valuation at the close, cash "
                         "drift or unexplained cash is stated")
    read_net = _amount(reading, NET_LIQUIDATION, NET)
    if as_of_close and NET not in reading.unread and not read_net > 0:
        raise ValueError("a snapshot as of the close states IBKR's own net liquidation at the read, a positive "
                         "figure; IBKR gave {}".format(read_net))
    marks = marks or {}
    positions = []
    for symbol in sorted(reading.positions):
        mark = marks.get(symbol)
        positions.append({
            "instrument_id": symbol, "quantity": units(reading.positions[symbol], reading.quantity_scale),
            "mark": 0 if mark is None else float(to_decimal(mark, "mark")), "mark_set": mark is not None,
        })
    return _scaled_record(BROKER_SNAPSHOT_TYPE, BROKER_SNAPSHOT_VERSION, kinds.BROKER_SNAPSHOT_FRACTIONAL[1], reading, {
        "account_id": reading.account_id,
        "as_of": _stamp(as_of),
        "market_open": market_open,
        "unreadable": sorted(reading.unread & {EXCESS, NET, OPEN_ORDERS, POSITIONS}),
        "net_liquidation": float(net_liquidation) if as_of_close else read_net,
        "excess_liquidity": _amount(reading, EXCESS_LIQUIDITY, EXCESS),
        "positions": positions,
        "open_orders": list(reading.open_orders),
        "read_at": _stamp(reading.as_of),
        "as_of_close": as_of_close,
        "not_as_of_close": "" if as_of_close else why,
        "read_net_liquidation": read_net,
        "cash_drift": float(cash_drift) if cash_drift is not None else 0,
        "unexplained_cash": float(unexplained_cash) if unexplained_cash is not None else 0,
    })


def account_snapshot_record(reading, as_of, net_liquidation=None, version=ACCOUNT_SNAPSHOT_VERSION):
    """The engine's account.snapshot of reading, as of as_of: version 3 positions, version 4 cash, or D7-F version 6.

    Positions and net liquidation must have been read in full: an unavailable balance is not zero
    (ADR 0019), so a reading without them gives no snapshot (ValueError).
    net_liquidation, for a reading as of the close, is its valuation at the
    close (close_valuation; ADR 0019, amended 2026-10-18); without it the
    snapshot states IBKR's own at the read. A supplied close valuation
    that cannot be written exactly gives no snapshot (ValueError). Version 4 (an IRA's momentum
    engine, ADR 0026 point 2) adds IBKR's settled cash and total cash from
    the same reading, and needs both: a reading missing either gives no
    snapshot at all, never one with a zero or with only one of them. Version 6
    uses integer ten-thousandths and quantity_scale 10000 (ADR 0015; ADR 0026
    D7-F). When the ended download has no SettledCash row, configuration 6
    writes version 7 with settled cash absent. An invalid row still refuses
    the reading (ADR 0019); total cash remains required.
    """
    if version not in (ACCOUNT_SNAPSHOT_VERSION, ACCOUNT_SNAPSHOT_CASH_VERSION, ACCOUNT_SNAPSHOT_FRACTIONAL_VERSION):
        raise ValueError("account.snapshot version {} is not one the adapter writes".format(version))
    if (version == ACCOUNT_SNAPSHOT_FRACTIONAL_VERSION) != (reading.quantity_scale == SCALE):
        raise ValueError("account snapshot version and reading quantity scale policy disagree")
    with_cash = version in (ACCOUNT_SNAPSHOT_CASH_VERSION, ACCOUNT_SNAPSHOT_FRACTIONAL_VERSION)
    needed = {POSITIONS, NET} | ({CASH, SETTLED} if with_cash else set())
    if reading.unread & needed:
        raise ValueError("an account snapshot at version {} needs {}, and {} could not be read".format(
            version, ", ".join(sorted(needed)), ", ".join(sorted(reading.unread & needed))))
    if version == ACCOUNT_SNAPSHOT_FRACTIONAL_VERSION and SETTLED_CASH not in reading.balances:
        version = ACCOUNT_SNAPSHOT_NO_SETTLED_VERSION
    cash_balances = {TOTAL_CASH} | ({SETTLED_CASH} if version != ACCOUNT_SNAPSHOT_NO_SETTLED_VERSION else set())
    if with_cash and not cash_balances <= set(reading.balances):
        raise ValueError("an account snapshot at version {} needs IBKR's {}, and the reading holds {}".format(
            version, ", ".join(sorted(cash_balances)), ", ".join(sorted(reading.balances)) or "no balance"))
    if net_liquidation is not None:
        _sendable_valuation(net_liquidation)
    balance = reading.balances[NET_LIQUIDATION]
    payload = {
        "account_id": reading.account_id,
        "as_of": _stamp(as_of),
        "net_liquidation": float(balance.amount if net_liquidation is None else net_liquidation),
        "currency": balance.currency,
        "positions": [{"instrument_id": s, "quantity": units(reading.positions[s], reading.quantity_scale)}
                      for s in sorted(reading.positions)],
    }
    if with_cash and version != ACCOUNT_SNAPSHOT_NO_SETTLED_VERSION:
        payload["settled_cash"] = float(reading.balances[SETTLED_CASH].amount)
    if with_cash:
        payload["total_cash"] = float(reading.balances[TOTAL_CASH].amount)
    if reading.quantity_scale:
        payload["quantity_scale"] = reading.quantity_scale
    return Record(ACCOUNT_SNAPSHOT_TYPE, version, payload)


def mark_record(symbol, as_of, price, source, broker_last=None, contract=None):
    """The market.mark.recorded of symbol at as_of: price, the delivered official close; version 2, or 3 with contract.

    source names who reported the price (the data job); broker_last is
    IBKR's last price beside it, None when IBKR gave none. Nothing is sized
    from it, but the engine's price band compares a checked order's
    reference price with it when it is set, and with price otherwise (ADR
    0026 point 3, amended 2026-10-18). contract, a Contract that
    resolve_contracts gave for symbol, makes it version 3: the IBKR contract
    the mark is for (its conId, the SMART routing it was resolved on, its
    primary exchange and currency), recorded in the journal with it.
    """
    price = to_decimal(price, "mark")
    if not price > 0:
        raise ValueError("a mark is a positive price")
    payload = {
        "instrument_id": symbol,
        "as_of": _stamp(as_of),
        "price": float(price),
        "source": source,
        "broker_last": 0 if broker_last is None else float(to_decimal(broker_last, "broker last")),
        "broker_last_set": broker_last is not None,
    }
    if contract is None:
        return Record(MARK_TYPE, MARK_VERSION, payload)
    if contract.symbol != symbol:
        raise ValueError("the contract resolved for {} is not {}'s".format(contract.symbol, symbol))
    payload["contract"] = {"con_id": contract.con_id, "exchange": contract.exchange,
                           "primary_exchange": contract.primary_exchange, "currency": contract.currency}
    return Record(MARK_TYPE, MARK_CONTRACT_VERSION, payload)


def mark_unavailable_record(symbol, as_of, detail):
    """Record why a name has no mark, retaining the adapter's exact resolution evidence.

    ADR 0026, amendment of 2026-10-29: a missing mark withholds one pick
    and pages with whether resolution timed out or definitively failed.
    Only resolve_contracts' own timeout detail means transient; an IBKR
    error message mentioning a timeout is still a final IBKR refusal.
    """
    transient = detail.startswith("IBKR's answer to its contract request did not end within ")
    return Record(*kinds.MARK_UNAVAILABLE, {
        "instrument_id": symbol, "as_of": _stamp(as_of), "source": "ibkr",
        "detail": detail, "failure": "transient" if transient else "final",
    })


def reconciliation_record(reading, reconciliation_id, trigger=MORNING):
    """The account.reconciliation of reading: its positions and total cash, for the engine to classify."""
    if trigger != MORNING:
        raise ValueError("trigger {!r} is not {!r}".format(trigger, MORNING))
    if not reconciliation_id:
        raise ValueError("a reconciliation names its id")
    cash_read = CASH not in reading.unread
    return _scaled_record(RECONCILIATION_TYPE, RECONCILIATION_VERSION, kinds.RECONCILIATION_FRACTIONAL[1], reading, {
        "account_id": reading.account_id,
        "reconciliation_id": reconciliation_id,
        "trigger": trigger,
        "as_of": _stamp(reading.as_of),
        "unreadable": sorted(reading.unread & {POSITIONS, CASH}),
        "positions": [{"instrument_id": s, "quantity": units(reading.positions[s], reading.quantity_scale)}
                      for s in sorted(reading.positions)],
        "total_cash": float(reading.balances[TOTAL_CASH].amount) if cash_read else 0,
        "currency": reading.balances[TOTAL_CASH].currency if cash_read else "",
    })


def _quantity_refused(unread, component, reason, reasons):
    """Retain why broker quantities cannot be represented (ADR 0019; ADR 0026 D7)."""
    unread.add(component)
    log.warning("ibkr %s unreadable: %s", component, reason)
    if reasons is not None:
        reasons.append(component + ": " + reason)


def _scaled_record(kind, legacy, fractional, reading, payload):
    """Select the engine's explicit quantity schema (ADR 0015; ADR 0026 D7-F)."""
    if reading.quantity_scale:
        payload["quantity_scale"] = reading.quantity_scale
    return Record(kind, fractional if reading.quantity_scale else legacy, payload)
