"""Whether an account reading taken after the next session's open still stands for the close.

The rule is ADR 0026's, amended 2026-12-15 ("a reading after the next open
can stand for the close"): five conditions, all of them, for every account.
ADR 0019 and ADR 0025, amended the same day, point to it. This module judges
facts already read and reads nothing itself. Nothing calls it yet: the loop
still withholds every reading taken at or after that open
(loop.AdapterLoop._morning_proof).
"""
from collections import namedtuple
from datetime import datetime, time as clock_time, timedelta

import flex
from delivery import SESSION_OPEN, nyse_calendar
from sender import PRE_CLOSE_MARGIN
from snapshot import OPEN_ORDERS, _stamp
from values import to_decimal

# How long before the next session's pre-close cut-off (sender.PRE_CLOSE_MARGIN
# before its close) a reading must have been taken: the owner's chosen
# allowance for the engine's decision, a clock-check hold and an IRA's sells
# before its buys (ADR 0026, amended 2026-12-15, condition 4 and decision 1).
CUT_OFF_ALLOWANCE = timedelta(minutes=30)

LastPrice = namedtuple("LastPrice", "price traded_at")
"""IBKR's last price for one instrument (a Decimal) and when IBKR says it traded (an aware datetime, None when
IBKR did not say)."""


def why_not_for_close(close, reading, broker, proof, other_reasons, asked, last_prices):
    """Why reading, taken after the next session's open, does not stand for the account as of close: [] when it does.

    ADR 0026, amended 2026-12-15: all five conditions must hold, and anything
    unread, missing or of unknown time fails its condition. Every condition
    that failed is named, unless the close, the next session or the reading's
    own time is unknown: nothing else can be judged without them.

    - close: the session's close (an aware datetime).
    - reading: the account read (snapshot.AccountReading), None when there is
      none; judged at its as_of, IBKR's time after everything was read.
    - broker: IBKR's last open-order and executions lists
      (orders.BrokerOrders), None or "unread" when not read in full.
    - proof: the Flex reader's executions proof (flex.Proof), None without one.
    - other_reasons: a list of why any other condition of today's reading
      failed (condition 3), [] when all were checked and held, None when they
      were not checked. Callers must check every one: no fill journalled, and
      no execution in IBKR's list, from loop.close_window(close) on (it
      starts before the close), holdings and cash against
      the previous close's, IBKR's net liquidation above zero, an official
      close for every holding, no engine snapshot as of this close or later,
      and IB Gateway's clock on New York time. The one condition left out is
      "read before the next session's open", which this rule replaces.
    - asked: every instrument the reading asks IBKR a price for, those that
      got no answer, or whose contract was not resolved, included.
    - last_prices: symbol to LastPrice for those IBKR answered.

    A reading taken before that open is judged by today's rule, never by this
    one, so it does not stand here.
    """
    reasons = []
    opens, why = _next_session(close)
    if why:
        return [why]
    if reading is None:
        return ["the account was not read"]
    if not _known(reading.as_of):
        return ["the reading's own time is unknown"]
    reasons.extend(_outside_next_session(reading.as_of, opens))
    reasons.extend(_flex_proof(proof, close, reading.as_of))
    reasons.extend(_broker_lists(broker, close))
    reasons.extend(_account_read(reading))
    reasons.extend(_other_conditions(other_reasons))
    reasons.extend(_last_prices(asked, last_prices, opens, reading.as_of))
    return reasons


def _known(at):
    """Whether at is an instant: a datetime with its zone."""
    return isinstance(at, datetime) and at.utcoffset() is not None


def _next_session(close):
    """(opens, why): when the session after the one closing at close opens, by the NYSE calendar, or why unknown."""
    if not _known(close):
        return None, "the close {!r} is not an NYSE session's close".format(close)
    day = close.astimezone(nyse_calendar.NEW_YORK).date()
    try:
        if not nyse_calendar.is_trading_day(day) or nyse_calendar.session_close(day) != close:
            return None, "{} is not an NYSE session's close".format(_stamp(close))
    except nyse_calendar.OutOfRange as err:
        return None, "{} is not an NYSE session's close this calendar knows: {}".format(_stamp(close), err)
    try:
        following = nyse_calendar.sessions_after(day, 1)[0]
    except nyse_calendar.OutOfRange as err:
        return None, "the session after the close at {} is outside the NYSE calendar: {}".format(_stamp(close), err)
    return datetime.combine(following, SESSION_OPEN, nyse_calendar.NEW_YORK), ""


def _outside_next_session(read_at, opens):
    """Condition 4: why read_at is not between opens and CUT_OFF_ALLOWANCE before that session's cut-off, both in."""
    if read_at < opens:
        return ["it was read at {}, before the next session's open at {}: this rule judges only a reading after "
                "that open".format(_stamp(read_at), _stamp(opens))]
    latest = nyse_calendar.session_close(opens.date()) - PRE_CLOSE_MARGIN - CUT_OFF_ALLOWANCE
    if read_at > latest:
        return ["it was read at {}, after {}, the latest a reading after the next session's open can stand for the "
                "close ({:.0f} minutes before that session's pre-close cut-off)".format(
                    _stamp(read_at), _stamp(latest), CUT_OFF_ALLOWANCE.total_seconds() / 60)]
    return []


def _since(executions, close):
    """The IDs of executions ((ID, time) pairs) at or after close, or whose time is unknown."""
    return [str(exec_id) for exec_id, at in executions if not _known(at) or at >= close]


def _flex_proof(proof, close, read_at):
    """Condition 1, its first part: why proof (a flex.Proof) does not show that nothing executed from close up to the
    New York midnight that starts read_at's day, where IBKR's own list begins (ADR 0019, amended 2026-10-27)."""
    if proof is None:
        return ["no executions proof was read from the Flex reader"]
    if proof.state != flex.PROOF_READ:
        return ["the executions proof is {}: {}".format(proof.state, proof.reason)]
    reasons = []
    day = close.astimezone(nyse_calendar.NEW_YORK).date()
    midnight = datetime.combine(read_at.astimezone(nyse_calendar.NEW_YORK).date(), clock_time(0),
                                nyse_calendar.NEW_YORK)
    if proof.from_day is None or proof.from_day > day:
        reasons.append("the executions proof starts on {}, not by the session's day {}".format(
            proof.from_day or "an unknown day", day))
    if not _known(proof.covered_until) or proof.covered_until < midnight:
        reasons.append("the executions proof lists every execution only up to {}, not up to {}, the midnight IBKR's "
                       "own list starts at".format(
                           _stamp(proof.covered_until) if _known(proof.covered_until) else "an unknown time",
                           _stamp(midnight)))
    if proof.executions is None:
        reasons.append("the executions proof does not state its executions")
    else:
        after = _since(proof.executions, close)
        if after:
            reasons.append("the executions proof lists {} execution(s) at or after the close, or at an unknown time: "
                           "{}".format(len(after), ", ".join(after)))
    return reasons


def _broker_lists(broker, close):
    """Conditions 1 and 2 in IBKR's own lists (orders.BrokerOrders, or "unread"), from any client: why they do not
    show that no order is open and nothing has executed since the midnight the executions start at. Executions count
    from the close: one between the two is a trade since the close as well."""
    if broker is None or broker == "unread" or broker.open_orders is None or broker.executions is None:
        return ["IBKR's open orders and executions were not read in full"]
    reasons = []
    if broker.open_orders:
        reasons.append(_open_orders("IBKR's last open-order list", [o.broker_order_id for o in broker.open_orders]))
    since = _since([(e.exec_id, e.occurred_at) for e in broker.executions], close)
    if since:
        reasons.append("IBKR's own list shows {} execution(s) in the account since the close, or at an unknown time: "
                       "{}".format(len(since), ", ".join(since)))
    return reasons


def _open_orders(where, broker_order_ids):
    return "{} shows {} open order(s) for the account (working, pending or cancel-pending): {}".format(
        where, len(broker_order_ids), ", ".join(str(i) for i in broker_order_ids))


def _account_read(reading):
    """Condition 2 in the account read (snapshot.AccountReading), whose every component must have been read: one that
    was not proves nothing (ADR 0019: an unavailable balance is not zero)."""
    unread = set(reading.unread) | set(reading.unended)
    if reading.open_orders is None:
        unread.add(OPEN_ORDERS)
    if unread:
        return ["the account could not be read in full: {}".format(", ".join(sorted(unread)))]
    if reading.open_orders:
        return [_open_orders("the account read", [o["broker_order_id"] for o in reading.open_orders])]
    return []


def _other_conditions(other_reasons):
    """Condition 3: the reasons today's own checks gave, passed on as they are; not judged again here."""
    if not isinstance(other_reasons, (list, tuple)):
        return ["the other conditions of a reading after the close were not judged"]
    return list(other_reasons)


def _last_prices(asked, last_prices, opens, read_at):
    """Condition 5: why IBKR's last prices do not cover every instrument asked for.

    Each needs a positive price that traded at or after opens: an older one
    says nothing of a move since the close. A time after the reading cannot
    be right, so it counts as unknown.
    """
    if not asked:
        return ["no instrument's last price was asked for"]
    failed = []
    for symbol in sorted(asked):
        why = _price_problem((last_prices or {}).get(symbol), opens, read_at)
        if why:
            failed.append("{} ({})".format(symbol, why))
    if failed:
        return ["IBKR gave no last price traded since the open for {} of {} instrument(s): {}".format(
            len(failed), len(asked), ", ".join(failed))]
    return []


def _price_problem(last, opens, read_at):
    """Why last (a LastPrice, or None) is not a price traded from opens to read_at ("" when it is)."""
    try:
        if last is None or not to_decimal(last.price, "last price") > 0:
            return "no last price"
    except ValueError:
        return "no last price"
    if not _known(last.traded_at):
        return "its trade time is unknown"
    if last.traded_at < opens:
        return "traded at {}, before the open".format(_stamp(last.traded_at))
    if last.traded_at > read_at:
        return "traded at {}, after the reading".format(_stamp(last.traded_at))
    return ""
