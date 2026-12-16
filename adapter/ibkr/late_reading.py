"""Whether an account reading taken after the next session's open still stands for the close.

The rule is ADR 0026's, amended 2026-12-15 ("a reading after the next open
can stand for the close"): five conditions, all of them, for every account.
ADR 0019 and ADR 0025, amended the same day, point to it. This module judges
facts already read and reads nothing itself. Nothing calls it yet: the loop
still withholds every reading taken at or after that open
(loop.AdapterLoop._morning_proof).
"""
from collections import namedtuple
from collections.abc import Collection, Mapping, Set
from datetime import date, datetime, time as clock_time, timedelta

import flex
from delivery import SESSION_OPEN, nyse_calendar
from orders import BrokerOrders
from sender import PRE_CLOSE_MARGIN
from snapshot import OPEN_ORDERS, AccountReading, _stamp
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
    unread, missing, of another type or of unknown time fails its condition. Every condition
    that failed is named, unless the close, the next session or the reading's
    own time is unknown: nothing else can be judged without them.

    - close: the session's close (an aware datetime).
    - reading: the account read (snapshot.AccountReading), None when there is
      none; judged at its as_of. The loop reads the account twice, before and
      after the marks: callers must pass the second read, whose as_of is
      IBKR's time after the marks, and only once the two agree.
    - broker: IBKR's open-order and executions lists (orders.BrokerOrders),
      read last, after that second read; None or "unread" when not read in
      full.
    - proof: the Flex reader's executions proof (flex.Proof), None without one.
    - other_reasons: a list of why any other condition of today's reading
      failed (condition 3), [] when all were checked and held, None when they
      were not checked. Callers must check every one: no fill journalled, and
      no execution in IBKR's list, from loop.close_window(close) on (it
      starts before the close), holdings and cash against
      the previous close's, IBKR's net liquidation above zero, an official
      close for every holding, no engine snapshot as of this close or later,
      IB Gateway's clock on New York time, and the time zone of every
      execution time IBKR gave (loop.AdapterLoop._morning_proof). The one condition left out is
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
    if not isinstance(reading, AccountReading):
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


def _listed(rows):
    """Whether rows is a list as the readers give one, not a value standing for none."""
    return isinstance(rows, (list, tuple))


def _since(executions, close):
    """The IDs of executions ((ID, time) pairs) at or after close, or whose time is unknown."""
    return [str(exec_id) for exec_id, at in executions if not _known(at) or at >= close]


def _flex_proof(proof, close, read_at):
    """Condition 1, its first part: why proof (a flex.Proof) does not show that nothing executed from close up to the
    New York midnight that starts read_at's day, where IBKR's own list begins (ADR 0019, amended 2026-10-27)."""
    if not isinstance(proof, flex.Proof):
        return ["no executions proof was read from the Flex reader"]
    if proof.state != flex.PROOF_READ:
        return ["the executions proof is {}: {}".format(proof.state, proof.reason)]
    reasons = []
    day = close.astimezone(nyse_calendar.NEW_YORK).date()
    midnight = datetime.combine(read_at.astimezone(nyse_calendar.NEW_YORK).date(), clock_time(0),
                                nyse_calendar.NEW_YORK)
    # A datetime is a date to isinstance, but the two do not compare.
    dated = isinstance(proof.from_day, date) and not isinstance(proof.from_day, datetime)
    if not dated or proof.from_day > day:
        reasons.append("the executions proof starts on {}, not by the session's day {}".format(
            proof.from_day if dated else "an unknown day", day))
    if not _known(proof.covered_until) or proof.covered_until < midnight:
        reasons.append("the executions proof lists every execution only up to {}, not up to {}, the midnight IBKR's "
                       "own list starts at".format(
                           _stamp(proof.covered_until) if _known(proof.covered_until) else "an unknown time",
                           _stamp(midnight)))
    if not _listed(proof.executions):
        reasons.append("the executions proof does not state its executions")
    else:
        after = _since([e if isinstance(e, tuple) and len(e) == 2 else (e, None) for e in proof.executions], close)
        if after:
            reasons.append("the executions proof lists {} execution(s) at or after the close, or at an unknown time: "
                           "{}".format(len(after), ", ".join(after)))
    return reasons


def _broker_lists(broker, close):
    """Conditions 1 and 2 in IBKR's own lists (orders.BrokerOrders, or "unread"), from any client: why they do not
    show that no order is open and nothing has executed since the midnight the executions start at. Executions count
    from the close: one between the two is a trade since the close as well."""
    if not isinstance(broker, BrokerOrders) or not _listed(broker.open_orders) or not _listed(broker.executions):
        return ["IBKR's open orders and executions were not read in full"]
    reasons = []
    if broker.open_orders:
        reasons.append(_open_orders("IBKR's last open-order list", [getattr(o, "broker_order_id", "unnamed")
                                                                        for o in broker.open_orders]))
    since = _since([(getattr(e, "exec_id", "unnamed"), getattr(e, "occurred_at", None)) for e in broker.executions],
                   close)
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
    if not isinstance(reading.unread, Set) or not isinstance(reading.unended, Set):
        return ["the account read does not say which of its components could not be read"]
    unread = set(reading.unread) | set(reading.unended)
    if not _listed(reading.open_orders):
        unread.add(OPEN_ORDERS)
    if unread:
        return ["the account could not be read in full: {}".format(", ".join(sorted(str(name) for name in unread)))]
    if reading.open_orders:
        return [_open_orders("the account read", [o.get("broker_order_id", "unnamed") if isinstance(o, Mapping)
                                                  else "unnamed" for o in reading.open_orders])]
    return []


def _other_conditions(other_reasons):
    """Condition 3: the reasons today's own checks gave, passed on as they are; not judged again here."""
    if not _listed(other_reasons):
        return ["the other conditions of a reading after the close were not judged"]
    return list(other_reasons)


def _last_prices(asked, last_prices, opens, read_at):
    """Condition 5: why IBKR's last prices do not cover every instrument asked for.

    Each needs a positive price that traded at or after opens, at a known
    time, and one without it fails the whole reading (ADR 0026, the
    supervisor's clarifications of 2026-12-15 to that amendment). A time
    after the reading cannot be right, so it counts as unknown.
    """
    if (not isinstance(asked, Collection) or isinstance(asked, str) or not asked
            or not all(isinstance(symbol, str) for symbol in asked)):
        return ["no instrument's last price was asked for"]
    if not isinstance(last_prices, Mapping):
        last_prices = {}
    failed = []
    for symbol in sorted(asked):
        why = _price_problem(last_prices.get(symbol), opens, read_at)
        if why:
            failed.append("{} ({})".format(symbol, why))
    if failed:
        return ["IBKR gave no last price traded since the open for {} of {} instrument(s): {}".format(
            len(failed), len(asked), ", ".join(failed))]
    return []


def _price_problem(last, opens, read_at):
    """Why last (a LastPrice, or None) is not a price traded from opens to read_at ("" when it is)."""
    if last is None:
        return "no last price"
    if not isinstance(last, LastPrice):
        return "its trade time is unknown"
    try:
        if not to_decimal(last.price, "last price") > 0:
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
