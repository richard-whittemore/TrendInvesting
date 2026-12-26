"""What a reading after the close is compared with: the previous close's book, found back through the chain of runs.

ADR 0019 and ADR 0027, amended 2026-10-18. The adapter stamps a reading as
of a close only when its holdings are the previous account snapshot's
adjusted by the fills since, share for share, and its total cash that
snapshot's reading's adjusted by those fills, within a bound
(loop.AdapterLoop._not_as_of_close). The previous close is found here, and
never assumed absent because the run now running has none: a fresh run's
first batch is compared with the last account snapshot of the run its Run
approval names, or of the one before that, back through the chain
(relay.run_chain), and an account's first run with the starting book its
approval states (schema version 3, owner-confirmed); whichever is latest.
A fresh run's approval may state a starting book too, the book the owner
confirms after a change no fill explains, and then that is the latest.

Two bases are read in one walk, newest first:

- the daily basis (previous_close's first value): the latest account
  snapshot committed in the chain, its total cash the reconciliation the
  adapter recorded from the same reading (delivery._derived names it), or
  the latest starting book; with every fill committed after it;
- the unexplained-cash basis (its second): the latest reconciliation whose
  cash the engine compared and explained (a risk.reconciliation.result
  naming it, matched or explained with cash_compared: a pending cash read
  is neither until a later result settles it explained), or the latest
  starting book,
  with every fill committed after it. A Boost book (account.snapshot
  version 3) states no cash, so the engine compares none, and the basis is
  then the starting book: the cash IBKR shows beyond it and every fill
  since is the drift accepted day after day, added up. While an account
  snapshot that states no cash is newer than this basis, the daily basis is
  marked cashless (Basis), so a run that first states cash never takes the
  chain's cash as verified (loop.AdapterLoop._since_previous_close). A chain with
  neither takes the daily basis, so the figure is the day's drift.

Each basis needs readable total cash in the account's currency. A missing
pair, unreadable amount or reconciliation without an unambiguous USD
currency on the newest applicable input stops selection before an older
book can take its place (docs/manual/ibkr-adapter.md, "The book basis").

A starting book is stated in the account's currency, the one the adapter
reads IBKR's balances in (snapshot.BASE_CURRENCY); one stated in another is
never compared (its Basis is refused), so the reading fails the comparison
rather than subtract cash in two currencies.

The runs before the one now running never change: each is the log its
successor's Run approval names by its final record hash (ADR 0027). So the
bases their walk finds are kept, once per run, in the adapter's own file
beside its pending file (cache_path), under the approval's previous_log and
previous_log_final_hash. The current log is always walked first. A kept file
that does not read, or names another approval, is rebuilt from the earlier
logs when both historical bases are sought (previous_close); a file reads
only when every field is as the adapter writes it (each fill as the engine
reads one, a finite cash that is not IBKR's unset marker), and one that does
not is logged, naming it.

A basis's fills are those committed after it and stamped, to the second,
at or after its as-of time (an account snapshot's or reconciliation's as_of,
a starting book's approval time) and before the reading (fills_since,
internal/reconcile's window): a fill already in the book, such as an
execution IBKR replays after the owner checked the holdings, is never
counted twice. A fill is counted as internal/reconcile's OrderFillChange
counts one, as IBKR books it (ADR 0019, amended 2026-12-02): its value
rounded to the cent fill by fill, its commission once per order, on the
exact sum of the order's fills' commissions, so each fill books the order's
rounded running commission through it less that before it, the order's
fills made before it its base (filled_at to the second, the journal's order
within one; commission_cents). A window cut
between two fills of an order (a book taken between them, or a fill IBKR
replays stamped before the book) still takes the earlier ones as that base,
so each basis carries the fills booked before and with its own (Basis.booked):
the walk goes on past the bases, for the fills of each order named by a fill
it passed (or by one the caller names, one still in the outbox), back to the
decision that released the order, before which no fill of it is journalled,
or to the chain's first run. The runs before this one keep theirs in the
kept file too. Fail closed: a log that cannot be read raises
relay.ResolveRefused (run_chain), an earlier run's naming that log, and so
does a fill the walk reaches that names another account than the one the
adapter is configured for (_fill_of); a kept file holding one does not read.
"""
import itertools
import json
import logging
import os
from collections import namedtuple
from datetime import datetime
from decimal import ROUND_HALF_UP, Decimal

import report_versions
from outbox_guard import CannotJudge, _amount
from relay import LOG_DECISION, LOG_INPUT, RELEASED, RUN_APPROVED, ResolveRefused, _shown_name, is_fill, run_chain
from reports import FILL_TYPE
from wire import kinds
from quantities import shares, units, SCALE
from snapshot import ACCOUNT_SNAPSHOT_TYPE, BASE_CURRENCY, CASH, POSITIONS, RECONCILIATION_TYPE
from values import is_unset_figure

RECONCILIATION_RESULT_TYPE = "risk.reconciliation.result"
# The classifications whose cash the engine accounted for exactly
# (internal/event ReconciliationMatched, ReconciliationExplained).
EXPLAINED = ("matched", "explained")
CENT = Decimal("0.01")
# The kept bases' file format (see the module). Version 7: a file of an
# earlier version may hold a basis whose reading is not in USD, kept before
# each basis needed USD cash, so it is walked again.
CACHE_VERSION = 7
# The account.snapshot versions that state no cash (internal/event
# AccountPositionsSnapshotVersions).
CASHLESS_SNAPSHOTS = (kinds.ACCOUNT_SNAPSHOT[1], kinds.ACCOUNT_SNAPSHOT_FRACTIONAL_POSITIONS[1])

log = logging.getLogger("ibkr")

Basis = namedtuple("Basis", "positions cash fills source own refused as_of booked cashless",
                   defaults=("", None, (), False))
"""A book a reading is compared with: positions (symbol to shares), cash (a Decimal, including zero),
the fill payloads committed after it and stamped at or after its as-of time (fills_since), what
it is (for a person), whether it is the run now running's own account snapshot (own: the engine then holds
it as its book), refused: why it cannot be compared with at all ("" when it can), such as a starting book
stated in another currency, as_of: the time it stands for (an aware datetime), its observation
cutoff, and booked: the fills booked before and with its own, in journal order, each order's back to its release
(see the module), the base its fills' commissions are booked on (cash_change), and cashless, for the daily
basis: whether the chain holds an account snapshot that states no cash newer than the last cash verified, a
starting book or a reconciliation whose cash the engine explained (ADR 0019, "Explained means", condition 1).
The newest snapshot's version alone does not say so: the log keeps, unmarked, one the engine refused for
changing whether the run's book states cash."""


def cents(amount):
    """amount rounded to the cent, half away from zero, as IBKR books it (internal/reconcile's roundCents)."""
    return amount.quantize(CENT, rounding=ROUND_HALF_UP)


def commission_cents(fills, booked=None):
    """The commission each fill of fills books, in whole cents, as internal/reconcile's OrderFillChange books it.

    IBKR rounds an order's commission once, on the exact sum of its fills'
    commissions (ADR 0019, amended 2026-12-02): a fill books the order's
    rounded running commission through it less the rounded running
    commission before it, the order (client order ID) its own. booked is
    the fills in journal order (None: fills, as given); a fill not in it,
    one still in the outbox, comes after it, in the order given. A fill ID
    there twice (one execution redelivered) adds its commission to the
    order's running sum once, its first occurrence's; the list returned
    still holds one entry per fill of fills, so an ID listed twice in fills
    gets its cents twice, and cash_change counts it twice: the caller
    passes each execution once. The running sums follow the order the fills were made,
    filled_at to the second, the journal's order within one second
    (internal/reconcile's OrderFillChanges): a fill reported after one made
    later moves that one's cents, never the order's total.
    """
    applied = {}
    for fill in list(booked if booked is not None else ()) + list(fills):
        applied.setdefault(fill["fill_id"], fill)
    by_id = {}
    running = {}
    # sorted is stable: within one second, the journal's order.
    for fill in sorted(applied.values(), key=lambda f: _time(f["filled_at"]).replace(microsecond=0)):
        before = running.get(fill["client_order_id"], Decimal(0))
        through = before + Decimal(str(fill["commission"]))
        running[fill["client_order_id"]] = through
        by_id[fill["fill_id"]] = cents(through) - cents(before)
    return [by_id[fill["fill_id"]] for fill in fills]


def cash_change(fills, booked=None):
    """The cash fills move: a buy's value and commission paid, a sell's value less commission received.

    Each value is rounded to the cent fill by fill, each commission as its
    order's share (commission_cents, booked the fills booked before and with
    them, in journal order).
    """
    change = Decimal(0)
    for fill, commission in zip(fills, commission_cents(fills, booked)):
        value = cents(Decimal(str(fill["price"])) * shares(fill["quantity"], fill.get("quantity_scale", 0)))
        change += value - commission if fill["side"] == "sell" else -(value + commission)
    return change


def holdings_after(positions, fills):
    """positions with fills applied, share for share, an instrument at zero left out."""
    expected = dict(positions)
    for fill in fills:
        quantity = shares(fill["quantity"], fill.get("quantity_scale", 0))
        expected[fill["instrument_id"]] = expected.get(fill["instrument_id"], 0) + (
            quantity if fill["side"] == "buy" else -quantity)
    return {s: q for s, q in expected.items() if q != 0}


def _time(text):
    """An RFC 3339 time as an aware datetime."""
    return datetime.fromisoformat(text.replace("Z", "+00:00"))


def fills_since(fills, after, before=None):
    """The fills of fills stamped, to the second, at or after after and before before (either None: unbounded).

    internal/reconcile's window, which the engine applies to a book: a fill
    stamped before a book's as-of time is already in that book, however
    late it was committed (an execution IBKR replays after the owner
    checked the holdings, say), so it is never counted again (ADR 0019: a
    book and the movements that explain it share one cutoff).
    """
    kept = []
    for fill in fills:
        at = _time(fill["filled_at"]).replace(microsecond=0)
        if (after is None or at >= after) and (before is None or at < before):
            kept.append(fill)
    return kept


def _currency_fault(reading, starting_book):
    """Require unambiguous USD cash (docs/manual/ibkr-adapter.md, "The book basis"). _book checks a starting book's value."""
    if any(k != "currency" and k.casefold() == "currency" for k in reading):
        return "ambiguous currency"
    if starting_book:
        return ""
    if "currency" not in reading:
        return "missing currency"
    currency = reading["currency"]
    if not isinstance(currency, str):
        return "currency not text"
    if not currency:
        return "empty currency"
    if currency != BASE_CURRENCY:
        return f"currency {currency!r}"
    return ""


# The reasons a fresh run may be approved for: the cash was not stated, so the
# owner checks IBKR and states it. Every other reason is malformed evidence or
# cash in another currency, kept for the developer (docs/manual/restart.md,
# "Starting a fresh run"); a reason not listed here is never approvable.
APPROVABLE = ("missing", "null", "listed unreadable", "unpaired")
APPROVE_ADVICE = "Check IBKR and approve a fresh run with -positions, -cash and -currency USD (docs/manual/restart.md)."
ESCALATE_ADVICE = ("This evidence is malformed or not in USD: keep every log and file exactly as it is, approve "
                   "nothing and ask the developer (docs/manual/restart.md, \"Starting a fresh run\").")


def _refuse(slot, name, ident, reason):
    """Refuse a basis whose cash does not read, advising by reason (APPROVABLE)."""
    advice = APPROVE_ADVICE if reason in APPROVABLE else ESCALATE_ADVICE
    raise ResolveRefused(f"{slot} book in {name}, input {ident} has no readable total_cash ({reason}). {advice}")


def _cash(reading, slot, name, ident, *, starting_book=False):
    """Require the selected input's cash, including a stated zero (docs/manual/ibkr-adapter.md, "The book basis").

    The malformed and currency checks come first, so cash that was not
    stated is approvable only in a reading that is otherwise well formed:
    cash listed unreadable only with no value and, but in a starting book,
    an empty currency. A reading that is not an object, JSON null included,
    is malformed; the caller refuses a snapshot with no reconciliation as
    unpaired.
    """
    if not isinstance(reading, dict):
        _refuse(slot, name, ident, "not an object")
    # Go matches keys without regard to case. Only a starting book may omit
    # the explicit list (internal/event ReconciliationPayload, ADR 0019, "An
    # unavailable balance is not zero").
    unreadable = reading.get("unreadable", [] if starting_book else None)
    if any(k != "total_cash" and k.casefold() == "total_cash" for k in reading):
        reason = "ambiguous total_cash"
    elif (any(k != "unreadable" and k.casefold() == "unreadable" for k in reading)
            or unreadable not in ([], [POSITIONS], [CASH], [POSITIONS, CASH])):
        reason = "invalid unreadable list"
    elif CASH in unreadable:
        # The adapter journals cash listed unreadable with no value and no
        # currency (snapshot.reconciliation_record), as the engine requires
        # (internal/event ReconciliationPayload: "an unreadable total cash
        # carries no value"); another currency is refused as such.
        stated = reading.get("currency") != ""
        value = reading.get("total_cash")
        reason = _currency_fault(reading, starting_book or not stated)
        if not reason and ((stated and not starting_book)
                           or not (value is None or type(value) in (int, float) and value == 0)):
            reason = "listed unreadable with a value"
        reason = reason or "listed unreadable"
    elif "total_cash" not in reading:
        reason = _currency_fault(reading, starting_book) or "missing"
    elif reading["total_cash"] is None:
        reason = _currency_fault(reading, starting_book) or "null"
    else:
        # The same amount check as a saved figure's: a stated JSON
        # number, finite, not IBKR's unset marker and sendable exactly;
        # numeric text is not a number (ADR 0019, "An unavailable
        # balance is not zero"; outbox_guard._amount; AGENTS.md: fail
        # closed). The Decimal is the decoded value's own.
        try:
            _amount(reading, "total_cash")
        except CannotJudge:
            reason = "not a number"
        else:
            reason = _currency_fault(reading, starting_book)
            if not reason:
                return Decimal(str(reading["total_cash"]))
    _refuse(slot, name, ident, reason)


def _book(payload, name, ident=RUN_APPROVED, slot="daily"):
    """(positions, cash, refused) of a Run approval's starting book, in the log called name."""
    book = payload["starting_book"]
    cash = _cash(book, slot, name, ident, starting_book=True)
    refused = ""
    if book.get("currency") != BASE_CURRENCY:
        refused = ("the starting book the owner stated in the Run approval of {} is in {!r}, not the account's "
                   "currency {}, in which the adapter reads IBKR's cash, so it is never compared: approve again with "
                   "IBKR's {} TotalCashValue (operator approve -currency {}; docs/runbooks/first-paper-order.md)"
                   .format(name, book.get("currency"), BASE_CURRENCY, BASE_CURRENCY, BASE_CURRENCY))
    return {p["instrument_id"]: p["quantity"] for p in book["positions"]}, cash, refused


def _explained_cash(groups):
    """The IDs of the reconciliation inputs of groups whose cash the engine's result explained.

    A result names the input it classifies (input_id): its own group's, or,
    for a cash difference found pending a reading of IBKR's statement and
    decided later, the earlier reconciliation's, journalled in a later
    group (ADR 0019, amended 2026-10-21). So a group's input counts only by
    a result naming it, and a pending difference settled explained counts
    for the reading that found it; one with no input_id is its own group's.
    """
    explained = set()
    for group in groups:
        own = group[0][2]["id"]
        for _, kind, envelope in group[1:]:
            payload = envelope["payload"]
            if (kind == LOG_DECISION and envelope["type"] == RECONCILIATION_RESULT_TYPE and isinstance(payload, dict)
                    and payload.get("classification") in EXPLAINED and payload.get("cash_compared") is True):
                explained.add(payload.get("input_id") or own)
    return explained


def _groups(runs, own, origins):
    """Each committed group of runs, each (log path, groups, approval), newest first, read only when reached.

    Each is (name, mine, group, by_id, explained): the log's name, whether
    it is the run now running's (own says whether runs' first is), the
    group, the log's inputs by ID and its explained reconciliations.
    origins, one previous_close call's own map, gains for each fill input
    reached id(payload) -> Origin, so the duplicate-execution check can name
    every copy (_refuse_duplicates); holding the payload keeps its id from
    being reused within the call.
    """
    for n, (path, groups, _) in enumerate(runs):
        name = os.path.basename(path)
        by_id = {group[0][2]["id"]: group[0][2] for group in groups if group[0][1] == LOG_INPUT}
        explained = _explained_cash(groups)
        for group in reversed(groups):
            at, kind, envelope = group[0]
            if kind == LOG_INPUT and envelope["type"] == FILL_TYPE:
                origins[id(envelope["payload"])] = Origin(envelope["payload"], envelope["id"], name, at,
                                                          envelope["type"], envelope.get("schema_version"))
            yield name, own and n == 0, group, by_id, explained


def _released(group):
    """The client order IDs the decisions of group released."""
    return {envelope["payload"]["client_order_id"] for _, kind, envelope in group[1:]
            if kind == LOG_DECISION and envelope["type"] == RELEASED and isinstance(envelope["payload"], dict)
            and isinstance(envelope["payload"].get("client_order_id"), str)}


def _fill_of(name, group, account_id):
    """The fill payload group, of the log called name, commits as its input, or None.

    A fill at a version the adapter never wrote, or one that is not a fill
    as the adapter records one (relay.is_fill), or one of another account
    than account_id, the account the adapter is configured for, raises
    ResolveRefused: its shares and cash are never counted towards a book
    (ADR 0015; fail closed, AGENTS.md).
    """
    at, kind, envelope = group[0]
    if kind != LOG_INPUT or envelope["type"] != FILL_TYPE:
        return None
    unread = report_versions.problem(envelope["id"], FILL_TYPE, envelope["schema_version"], envelope["payload"])
    if unread:
        raise ResolveRefused("the engine's durable log {} cannot be read at line {}: {}".format(name, at, unread))
    if not is_fill(envelope["payload"]):
        # The same check as a queued fill's (relay.is_fill): a known version
        # is not yet a fill whose shares and cash can be counted.
        raise ResolveRefused("the engine's durable log {} cannot be read at line {}: the fill {} is not a fill as "
                             "the adapter records one, so its shares and cash are never counted towards a book; "
                             "check it against IBKR before starting (docs/manual/redelivery.md)"
                             .format(name, at, envelope["id"]))
    if envelope["payload"]["account_id"] != account_id:
        # A fill of another account never explains this account's holdings
        # and cash, as the report journal is never seeded with one
        # (reports.OrderReportJournal). The account is not named: the message reaches
        # logs and pages.
        raise ResolveRefused("the engine's durable log {} cannot be read at line {}: the fill {} names another "
                             "account than the one this adapter is configured for, so its shares and cash are "
                             "never counted towards this account's book; check it against IBKR before starting "
                             "(docs/manual/redelivery.md)".format(name, at, envelope["id"]))
    return envelope["payload"]


def _walk(stream, account_id, daily=None, unexplained=None):
    """(daily, unexplained, later, complete) of the module's walk over stream (_groups), newest first.

    Each basis found carries the fills committed after it within stream;
    later is every fill the walk passed, newest first, and complete the
    orders whose release it passed (every fill of theirs is in later). A
    basis not found is None; the walk stops once both are, leaving the rest
    of stream unread. daily is cashless when the walk passed a snapshot that
    states no cash before it found unexplained (Basis). A basis already
    supplied by the newer run must never be selected again in older logs.
    """
    cashless = daily is not None and daily.cashless
    later = []  # the fill payloads committed after the point the walk has reached
    complete = set()
    for name, mine, group, by_id, explained in stream:
        at, kind, envelope = group[0]
        complete |= _released(group)
        if kind != LOG_INPUT:
            continue
        kind_of = envelope["type"]
        payload = envelope["payload"]
        if kind_of == ACCOUNT_SNAPSHOT_TYPE and unexplained is None and envelope["schema_version"] in CASHLESS_SNAPSHOTS:
            cashless = True
        if kind_of == FILL_TYPE:
            later.append(_fill_of(name, group, account_id))
        elif kind_of == ACCOUNT_SNAPSHOT_TYPE and daily is None:
            paired = (envelope["id"][:-len(ACCOUNT_SNAPSHOT_TYPE)] + RECONCILIATION_TYPE
                      if envelope["id"].endswith(":" + ACCOUNT_SNAPSHOT_TYPE) else None)
            mate = by_id.get(paired)
            if paired is None or (mate is not None and mate["type"] != RECONCILIATION_TYPE):
                # Evidence the adapter never writes: it derives a snapshot's
                # ID from its reconciliation's, of that type.
                _refuse("daily", name, envelope["id"], "malformed pairing")
            if mate is None:
                _refuse("daily", name, envelope["id"], "unpaired")
            cash = _cash(mate["payload"], "daily", name, paired)
            as_of = _time(payload["as_of"])
            daily = Basis({p["instrument_id"]: shares(p["quantity"], payload.get("quantity_scale", 0))
                           for p in payload["positions"]}, cash,
                          fills_since(later, as_of),
                          "the previous close's account snapshot (as of {}) in {}".format(payload["as_of"], name),
                          mine, "", as_of)
        elif kind_of == RECONCILIATION_TYPE and unexplained is None and envelope["id"] in explained:
            cash = _cash(payload, "cumulative", name, envelope["id"])
            as_of = _time(payload["as_of"])
            unexplained = Basis({}, cash, fills_since(later, as_of),
                                "the reconciliation {} in {}, whose cash the engine explained".format(
                                    envelope["id"], name), mine, "", as_of)
        elif kind_of == RUN_APPROVED and isinstance(payload.get("starting_book"), dict):
            positions, cash, refused = _book(payload, name, envelope["id"], "daily" if daily is None else "cumulative")
            # The owner checks IBKR, then approves: the approval's time
            # is the book's cutoff.
            as_of = _time(payload["approved_at"])
            source = "the starting book the owner stated in the Run approval of {}".format(name)
            if daily is None:
                daily = Basis(positions, cash, fills_since(later, as_of), source, False, refused, as_of)
            if unexplained is None:
                unexplained = Basis({}, cash, fills_since(later, as_of), source, False, refused, as_of)
        if daily is not None and unexplained is not None:
            break
    return None if daily is None else daily._replace(cashless=cashless), unexplained, later, complete


def _complete(stream, later, complete, wanted, account_id):
    """Walk stream on until every order of wanted is complete, adding its fills to later and it to complete.

    The engine journals no fill of an order before the decision that
    released it, so an order is complete once the walk passes its release,
    or the chain's first run (stream's end). A fill already in later is not
    added again.
    """
    missing = set(wanted) - complete
    seen = {fill["fill_id"] for fill in later}
    if missing:
        for name, _, group, _, _ in stream:
            fill = _fill_of(name, group, account_id)
            if fill is not None and fill["client_order_id"] in missing and fill["fill_id"] not in seen:
                later.append(fill)
                seen.add(fill["fill_id"])
            missing -= _released(group)
            if not missing:
                break
    complete |= set(wanted)


def _orders(fills):
    """The client order IDs fills name."""
    return {fill["client_order_id"] for fill in fills}


def _key(path, approval):
    """What the kept bases of the runs before path's are kept under: its name and its approval's previous log, or None."""
    if not isinstance(approval, dict) or not approval.get("previous_log"):
        return None
    return {"run": os.path.basename(path), "previous_log": approval["previous_log"],
            "previous_log_final_hash": approval.get("previous_log_final_hash")}


def _to_json(basis):
    if basis is None:
        return None
    return {"positions": {s: str(q) for s, q in basis.positions.items()},
            "cash": str(basis.cash),
            "fills": basis.fills, "source": basis.source, "refused": basis.refused,
            "as_of": basis.as_of.isoformat(), "cashless": basis.cashless}


BASIS_FIELDS = ("as_of", "cash", "cashless", "fills", "positions", "refused", "source")


def _from_json(raw):
    """The Basis _to_json wrote as raw, every field checked, else ValueError (see the module: walked again)."""
    if raw is None:
        return None
    if not isinstance(raw, dict) or tuple(sorted(raw)) != BASIS_FIELDS:
        raise ValueError("not a kept basis")
    positions = raw["positions"]
    if not isinstance(positions, dict) or not all(
            isinstance(s, str) and s != "" and isinstance(q, str) for s, q in positions.items()):
        raise ValueError("positions")
    positions = {s: Decimal(q) for s, q in positions.items()}
    for q in positions.values():
        # Legacy books can hold short positions; preserve their sign while
        # validating exact four-place magnitude (ADR 0019; ADR 0026 D7-F).
        units(abs(q), SCALE)
    # Each fill as the engine reads one (relay.is_fill), so fills_since and
    # cash_change never meet a field they cannot count.
    if not isinstance(raw["fills"], list) or not all(is_fill(fill) for fill in raw["fills"]):
        raise ValueError("fills")
    if not isinstance(raw["source"], str) or not isinstance(raw["refused"], str):
        raise ValueError("source or refused")
    cash = raw["cash"]
    if not isinstance(cash, str):
        raise ValueError("cash")
    cash = Decimal(cash)
    # Decimal reads "NaN" and "Infinity"; a book's cash is neither, nor a
    # figure the walk's _cash refuses as IBKR's unset marker or one that
    # cannot be sent exactly (values.is_unset_figure; ADR 0019, "An
    # unavailable balance is not zero").
    if not cash.is_finite() or is_unset_figure(cash):
        raise ValueError("cash")
    if not isinstance(raw["as_of"], str):
        raise ValueError("as_of")
    as_of = datetime.fromisoformat(raw["as_of"])
    if as_of.tzinfo is None:
        raise ValueError("as_of")
    if not isinstance(raw["cashless"], bool):
        raise ValueError("cashless")
    return Basis(positions, cash, raw["fills"], raw["source"], False, raw["refused"], as_of, cashless=raw["cashless"])


def _kept(cache_path, key, account_id):
    """The (daily, unexplained, later, complete) kept at cache_path under key, or None when there are none that read.

    A file that is missing, or kept for another approval, is simply walked
    again; one that is there but malformed is logged, naming it, before it
    is walked again (see the module), so a person reading the adapter's log
    learns the file was discarded. It is rewritten only when the current log
    holds neither basis (previous_close); otherwise it is left as it is.
    """
    try:
        with open(cache_path, "rb") as f:
            data = f.read()
    except OSError:
        return None
    try:
        raw = json.loads(data.decode("utf-8"))
        if not isinstance(raw, dict):
            raise ValueError("not an object")
        if raw.get("version") != CACHE_VERSION or raw.get("key") != key:
            return None
        later, complete = raw["later"], raw["complete"]
        # Each fill as the engine reads one, as a basis's are (_from_json).
        if not isinstance(later, list) or not all(is_fill(fill) for fill in later):
            raise ValueError("later")
        if not isinstance(complete, list) or not all(isinstance(c, str) for c in complete):
            raise ValueError("complete")
        daily, unexplained = _from_json(raw["daily"]), _from_json(raw["unexplained"])
        # Each fill of the account the adapter is configured for, as the
        # walk's are (_fill_of): a kept fill of another is never counted.
        for basis in (daily, unexplained):
            if basis is not None and any(fill["account_id"] != account_id for fill in basis.fills):
                raise ValueError("a fill of another account")
        if any(fill["account_id"] != account_id for fill in later):
            raise ValueError("a booked fill of another account")
        return daily, unexplained, later, set(complete)
    except (ValueError, TypeError, KeyError, AttributeError, ArithmeticError) as err:
        log.warning("the kept bases file %s does not read (%s): walking the runs before this one again; it is "
                    "rewritten only when this run's log holds neither basis", cache_path, err)
        return None


def _keep(cache_path, key, bases):
    """Write bases, (daily, unexplained, later, complete), at cache_path under key, whole or not at all."""
    tmp = cache_path + ".tmp"
    try:
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump({"version": CACHE_VERSION, "key": key, "daily": _to_json(bases[0]),
                       "unexplained": _to_json(bases[1]), "later": bases[2], "complete": sorted(bases[3])}, f,
                      separators=(",", ":"), allow_nan=False)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, cache_path)
    except OSError as err:
        # Named, so a person knows which file failed, and the partial
        # temporary file removed when it can be; the one before it is left
        # in place. A failed removal never replaces the named error. The
        # adapter never reads it (previous_close, fresh), so a failed
        # refresh loses no evidence (AGENTS.md: fail closed).
        try:
            os.unlink(tmp)
        except OSError:
            pass
        message = "the kept bases file {} could not be written ({})".format(cache_path, err)
        raise (OSError(message) if err.errno is None else OSError(err.errno, message)) from err


def _after(basis, later):
    """basis, kept from the runs before, with later (this run's fills) committed after it too."""
    return None if basis is None else basis._replace(fills=fills_since(later, basis.as_of) + list(basis.fills))


# Where a fill counted since the previous close came from: its payload (held
# so its id is not reused), its input ID, its log's name and its line there
# (_groups), and its event type and schema version.
Origin = namedtuple("Origin", "payload input_id log line event_type schema_version")


def execution_base(execution):
    """One IBKR execution's identity: its base, every segment but the last, which a correction keeps and is never
    another fill (reports._exec_base); an ID with no base, which the reporter never records, is compared whole."""
    return execution.rpartition(".")[0] or execution


def _very_input(origin, entry):
    """Whether the outbox entry is the very input origin commits: its ID, event type, schema version and content."""
    return (entry["id"], entry["event_type"], entry["schema_version"]) == (
        origin.input_id, origin.event_type, origin.schema_version) and entry["payload"] == origin.payload and not (
        _differing([origin.payload, entry["payload"]]))


def _instant(text):
    """filled_at as an instant, so one time written in two offsets is one time; the text itself when unreadable."""
    try:
        return datetime.fromisoformat(text.replace("Z", "+00:00")) if isinstance(text, str) else text
    except ValueError:
        return text


def _differing(payloads):
    """The fields, sorted, in which any of payloads differs from the first (a missing field differs); filled_at is
    compared as an instant, and account_id is named "account", never by its value (the message reaches logs and
    pages)."""
    first, missing = payloads[0], object()
    fields = set()
    for other in payloads[1:]:
        for field in set(first) | set(other):
            mine, theirs = first.get(field, missing), other.get(field, missing)
            if field == "filled_at":
                mine, theirs = _instant(mine), _instant(theirs)
            if mine is missing or theirs is missing or mine != theirs or type(mine) is not type(theirs):
                fields.add(field)
    return sorted("account" if field == "account_id" else field for field in fields)


def _refuse_duplicates(lists, pending, origins, cache_path):
    """Raise ResolveRefused when one IBKR execution (execution_base) is in any of lists, each with pending, more
    than once.

    lists are the fills counted since the previous close: the daily window,
    the cumulative window and the booked list, each checked on its own, as
    booked holds the windows by construction. pending is the outbox's queued
    fills, its entries. A copy is never picked, nor is any counted: the
    adapter stops for a person (docs/manual/reconciliation.md, "What can go
    wrong"; AGENTS.md: fail closed). The one overlap that is not a duplicate
    is a queued entry that is the very input (_very_input) a log of the
    chain commits, its only logged copy among every fill input the walk
    read, those it read only to complete an order included: in this run's
    log, the engine committed it after the loop read the log, so the loop
    could not set it aside; in an earlier run's, it is the input that run
    left (relay.EarlierRunInput; docs/manual/ibkr-adapter.md, "The book
    basis"). Such an entry is counted once, as its logged copy: the caller
    leaves out of its queued fills any whose execution the booked list
    holds.
    """
    read = {}
    for origin in origins.values():
        fill_id = origin.payload.get("fill_id") if isinstance(origin.payload, dict) else None
        if isinstance(fill_id, str):
            read.setdefault(execution_base(fill_id), []).append(origin)
    for fills in lists:
        copies = {}
        for payload in fills:
            copies.setdefault(execution_base(payload["fill_id"]), []).append((origins.get(id(payload)), None,
                                                                               payload))
        for entry in pending:
            copies.setdefault(execution_base(entry["payload"]["fill_id"]), []).append((None, entry, entry["payload"]))
        for execution, held in copies.items():
            logged = read.get(execution, [])
            if len(logged) == 1 and all(origin is logged[0] for origin, entry, _ in held if entry is None):
                held = [copy for copy in held if copy[1] is None or not _very_input(logged[0], copy[1])]
            if len(held) < 2:
                continue
            named = []
            for origin, entry, _ in held:
                if entry is not None:
                    named.append("outbox entry {}".format(_shown_name(entry["id"])))
                elif origin is not None:
                    named.append("input {} at line {} in {}".format(_shown_name(origin.input_id), origin.line,
                                                                     origin.log))
                else:
                    named.append("a copy kept from the runs before this one in {}".format(cache_path))
            fields = _differing([payload for _, _, payload in held])
            raise ResolveRefused(
                "IBKR execution {} is in the fills counted since the previous close more than once: {}, {}; none "
                "is counted. Check the execution in IBKR's trades and tell the developer; do not edit the log or the "
                "outbox (docs/manual/reconciliation.md)".format(
                    _shown_name(held[0][2]["fill_id"]), ", ".join(named),
                    "differing in " + ", ".join(fields) if fields else "with the same content"))


def previous_close(engine_log_path, cache_path=None, orders=(), fresh=False, *, account_id, pending=()):
    """(daily, unexplained): the two bases of the module, each a Basis, or (None, None) when the chain has neither.

    cache_path, when given, is where the bases of the runs before this one
    are kept (see the module). Each basis's booked holds every fill of the
    orders its fills name, and of orders (client order IDs, those of fills
    still in the outbox), back to each order's release (see the module).
    fresh walks every required log itself, never taking the kept file as
    evidence, and only refreshes it: the adapter's start and every reading
    walk so, so a log lost or changed since is found (ADR 0027; ADR 0019,
    fail closed). Without fresh (the default) a kept pair that reads and
    matches the run's approval is taken in place of the earlier runs'
    logs, so a log lost or changed since it was kept is not found, nor a
    Run approval in them that is not its log's second record (relay.run_chain
    refuses one only on a log it walks; ADR 0027, amended 2026-10-17); a
    caller that must find one passes fresh.

    pending is the outbox's queued fills, its entries (ID, event type,
    schema version and payload) in outbox order. One IBKR execution twice in the fills counted since the
    previous close, pending included, raises ResolveRefused before any
    basis is returned or kept (_refuse_duplicates).
    """
    origins = {}
    to_keep = None
    runs = run_chain(engine_log_path)
    path, groups, approval = next(runs)
    current = _groups([(path, groups, approval)], own=True, origins=origins)
    daily, unexplained, later, complete = _walk(current, account_id)
    if daily is None or unexplained is None:
        # A kept pair belongs only to the earlier runs (ADR 0027).
        key = _key(path, approval) if cache_path else None
        before = _kept(cache_path, key, account_id) if key and not fresh else None
        rest = _groups(runs, own=False, origins=origins)
        if before is None:
            found = _walk(rest, account_id, daily, unexplained)
            # One walk on for every order wanted, this run's too: rest is
            # consumed, so a second walk would start where this one stops
            # and miss an order's fills it passed. An order this run
            # released is complete already, its every fill in this run's
            # log, so it asks no older log and is not kept as the earlier
            # runs' (ADR 0027).
            _complete(rest, found[2], found[3], (_orders(found[2]) | _orders(later) | set(orders)) - complete,
                      account_id)
            before = found
            # Only a walk for both historical bases can populate the cache.
            # A skipped slot is neither absent nor this run's to keep (ADR 0027).
            # Kept only once the duplicate-execution check below passes, so a
            # refusal keeps nothing (docs/manual/reconciliation.md).
            if key and daily is None and unexplained is None:
                to_keep = before
        if daily is None:
            daily = _after(before[0], later)
            if daily is not None and unexplained is not None:
                # This run verified cash after every snapshot in the
                # cached history (ADR 0019, "Explained means", condition 1).
                daily = daily._replace(cashless=False)
        elif unexplained is None and before[0] is not None and before[0].cashless:
            # Nothing in this run verified the cash, nor did the runs before
            # it since a snapshot that states none.
            daily = daily._replace(cashless=True)
        unexplained = unexplained if unexplained is not None else _after(before[1], later)
        later, complete = later + list(before[2]), complete | before[3]
    else:
        rest = itertools.chain(current, _groups(runs, own=False, origins=origins))
    _complete(rest, later, complete, _orders(later) | set(orders), account_id)
    if daily is not None and unexplained is None:
        unexplained = daily._replace(positions={})
    booked = later[::-1]
    _refuse_duplicates([[] if daily is None else daily.fills, [] if unexplained is None else unexplained.fills, booked],
                       list(pending), origins, cache_path)
    if to_keep is not None:
        _keep(cache_path, key, to_keep)
    return (None if daily is None else daily._replace(booked=booked),
            None if unexplained is None else unexplained._replace(booked=booked))
