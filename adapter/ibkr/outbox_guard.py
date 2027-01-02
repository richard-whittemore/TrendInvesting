"""Check saved margin readings and account snapshots before redelivery (ADR 0019, ADR 0027).

Fail closed (AGENTS.md, docs/manual/ibkr-adapter.md, "The margin ratio").
Judge parsed adapter entries on their content alone. Only a stop needs the
engine's log and handover evidence, and neither can change the verdict.
"""
import io
import json
import math
import os
from collections import defaultdict, namedtuple
from decimal import Decimal

import relay
import urgent_snapshot
from delivery import DeliveryRecordInvalid, _pending_text
from snapshot import BROKER_SNAPSHOT_TYPE, EXCESS, NET, OPEN_ORDERS, POSITIONS, margin_pair_problems
from values import is_unset_figure
from wire import kinds


class CannotJudge(ValueError):
    """A saved input cannot be classified, or its figures cannot be judged."""


Refusal = namedtuple("Refusal", "ident where why content")
SNAPSHOT_VERSIONS = (kinds.BROKER_SNAPSHOT_V1[1], kinds.BROKER_SNAPSHOT[1], kinds.BROKER_SNAPSHOT_FRACTIONAL[1])
# The figures each account.snapshot version the adapter writes carries
# (snapshot.account_snapshot_record), which orders are valued against (ADR
# 0026 point 2). A version carries every figure it lists: version 3 states
# no cash, and version 7 no settled cash.
ACCOUNT_FIGURES = {
    kinds.ACCOUNT_SNAPSHOT[1]: ("net_liquidation",),
    kinds.ACCOUNT_SNAPSHOT_CASH[1]: ("net_liquidation", "settled_cash", "total_cash"),
    kinds.ACCOUNT_SNAPSHOT_FRACTIONAL_CASH[1]: ("net_liquidation", "settled_cash", "total_cash"),
    kinds.ACCOUNT_SNAPSHOT_UNAVAILABLE_SETTLED_CASH[1]: ("net_liquidation", "total_cash"),
}

# Every payload field the checks below read, by its exact name.
JUDGED_FIELDS = ("unreadable", "as_of_close", "excess_liquidity", "net_liquidation", "read_net_liquidation",
                 "settled_cash", "total_cash")


def _shown_value(value):
    """A saved value as a refusal shows it: a number as its JSON, other values masked, then cut to 40.

    A number, a bool and null are shown as their JSON unmasked, so a refusal
    states the figure it refuses. Text, and every list or object, is masked
    with relay._shown_name's mask (ADR 0028) before the cut, so a damaged
    value can never carry an account number past the stop's masking. Showing
    never raises: a value json cannot encode is named by its type alone, so
    the stop keeps its check-IBKR and do-not-edit lines
    (docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    try:
        if isinstance(value, str):
            shown = relay._shown_name(value)
        elif value is None or isinstance(value, (bool, int, float)):
            shown = json.dumps(value)
        else:
            shown = relay._NAME_TOKEN.sub(relay._mask_name_token, json.dumps(value))
    except (TypeError, ValueError, RecursionError):
        return f"a {type(value).__name__} that cannot be shown"
    return shown if len(shown) <= 40 else shown[:39] + "\u2026"


def _classified(item, where):
    """Require a text type and an object payload of every saved input, unrelated ones included.

    Fail closed (AGENTS.md): the engine reads an envelope's type field
    case-insensitively, so an input or entry that states no kind under its
    exact field name cannot be passed as unrelated
    (docs/manual/ibkr-adapter.md, "The margin ratio"). The type checked is
    the one sent: a stream entry's envelope's, else an outbox or staged
    entry's own.
    """
    if where == "pending":
        head, field, named = item, "type", "the pending input"
    elif "envelope" in item:
        head, field, named = item["envelope"], "type", "the entry's envelope"
        if not isinstance(head, dict):
            return  # margin_pair refuses an envelope that is not an object
    else:
        head, field, named = item, "event_type", "the entry"
    if field not in head:
        raise CannotJudge(f"{named} states no event type")
    if not relay._is_text(head[field]):
        raise CannotJudge(f"{named}'s event type must be non-empty text, not {_shown_value(head[field])}")
    if not isinstance(head.get("payload"), dict):
        raise CannotJudge("payload must be a JSON object")


def _content(item, where):
    if where == "pending":
        return item.get("type"), item.get("schema_version"), item.get("payload")
    if "envelope" in item:
        envelope = item["envelope"]
        if not isinstance(envelope, dict):
            return None, None, envelope
        return envelope.get("type"), envelope.get("schema_version"), envelope.get("payload")
    return item.get("event_type"), item.get("schema_version"), item.get("payload")


def _amount(payload, field):
    """payload[field] as the float the alarm would use, or CannotJudge saying why it cannot be judged.

    Invariant: a zero it returns is a zero the file states. The saved-input
    loaders refuse a nonzero number that reads as zero before any check runs
    (relay._stated_float; docs/manual/ibkr-adapter.md, "The margin ratio").
    It sees only the float: any other number is judged as the float it reads as.
    """
    value = payload.get(field)
    if type(value) not in (int, float):
        raise CannotJudge(f"{field} must be a stated JSON number")
    try:
        amount = float(value)
    except OverflowError:
        raise CannotJudge(f"{field} overflows a float") from None
    if not math.isfinite(amount):
        raise CannotJudge(f"{field} is not finite")
    # A saved figure gets the unset-figure rule of a fresh read (ADR 0019,
    # docs/manual/ibkr-adapter.md), judged as stated: a record written before
    # that rule may hold IBKR's unset marker beside a finite ratio, or a
    # non-zero figure below the float's normal range.
    if is_unset_figure(Decimal(value) if type(value) is int else Decimal(repr(amount))):
        raise CannotJudge(f"{field} is IBKR's unset marker or cannot be sent exactly")
    return amount


def zero_problems(excess, nl, net_field="net_liquidation"):
    """A saved zero of either sign cannot prove the original decimal was zero."""
    return [field for field, value in (("excess_liquidity", excess), (net_field, nl)) if value == 0]


def _net_field(kind, version, payload):
    if kind == BROKER_SNAPSHOT_TYPE and version != kinds.BROKER_SNAPSHOT_V1[1] and payload.get("as_of_close"):
        return "read_net_liquidation"
    return "net_liquidation"


def _declared_unreadable(payload):
    """The unreadable list, checked as BrokerSnapshotPayload.Validate checks it (ADR 0019, "An unavailable balance is not zero").

    Only the four components, strictly ascending (so never twice), and a
    listed balance carries no value: absent, null or a JSON number equal to
    zero. A bool is never a number, and anything else is refused, a
    non-finite token included.

    Invariant: a placeholder zero it passes is a zero the file states, never
    a nonzero number that reads as zero: the saved-input loaders refuse that
    first (relay._stated_float; docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    names = payload.get("unreadable", [])
    if not isinstance(names, list) or not all(isinstance(name, str) for name in names):
        raise CannotJudge("unreadable must be a list of strings")
    for index, name in enumerate(names):
        if name not in (EXCESS, NET, OPEN_ORDERS, POSITIONS):
            raise CannotJudge(f"unreadable component {relay._shown_name(name)} is not recognised")
        if index and name <= names[index - 1]:
            raise CannotJudge(f'unreadable components must be strictly ascending; "{name}" follows "{names[index - 1]}"')

    for component, field in ((EXCESS, "excess_liquidity"), (NET, "net_liquidation"), (NET, "read_net_liquidation")):
        if component not in names:
            continue
        value = payload.get(field)
        if value is None or (type(value) in (int, float) and value == 0):
            continue
        balance = component.replace("-", " ")
        raise CannotJudge(f"an unreadable {balance} carries no value ({field} is {_shown_value(value)})")
    return names


def margin_pair(item, where, zero_rule=True):
    """The floats the alarm would divide, or None for another kind or an incomplete reading.

    Use the read-time balance on a close valuation (BrokerSnapshotPayload.AlarmNetLiquidation,
    ADR 0019). Only an explicitly unreadable component can carry a placeholder zero.
    With zero_rule False (the running check) a readable zero beside an
    unreadable component passes; every other check is the same.
    """
    if "envelope" in item and where != "pending" and not isinstance(item["envelope"], dict):
        # Fail closed (AGENTS.md): an envelope that is not an object states no kind to pass.
        raise CannotJudge("envelope must be a JSON object")
    kind, version, payload = _content(item, where)
    if kind == BROKER_SNAPSHOT_TYPE:
        versions = SNAPSHOT_VERSIONS
    elif kind == kinds.MARGIN_READING[0]:
        versions = (kinds.MARGIN_READING[1],)
    elif kind == kinds.ACCOUNT_SNAPSHOT[0]:
        versions = tuple(ACCOUNT_FIGURES)
    else:
        return None
    if type(version) is not int or version not in versions:
        raise CannotJudge(f"unknown schema_version {_shown_value(version)} for {kind}")
    if not isinstance(payload, dict):
        raise CannotJudge("payload must be a JSON object")
    # Fail closed (AGENTS.md): the engine matches a payload's field names in
    # any case (Go's encoding/json), so a judged field stated in another case
    # is one it reads but this check would not (docs/manual/ibkr-adapter.md,
    # "The margin ratio").
    for key in payload:
        field = next((name for name in JUDGED_FIELDS if key != name and key.casefold() == name), None)
        if field:
            raise CannotJudge(f"{field} is stated in another case, as {relay._shown_name(key)}")
    if kind == kinds.ACCOUNT_SNAPSHOT[0]:
        # The engine has no unset-figure check of its own, so a saved account
        # snapshot's figures get the rule of a fresh read (ADR 0019,
        # docs/manual/ibkr-adapter.md, "The margin ratio"). No ratio is taken
        # from them, so no zero rule applies: a true zero is a balance.
        for field in ACCOUNT_FIGURES[version]:
            _amount(payload, field)
        return None

    unreadable = []
    net_field = _net_field(kind, version, payload)
    if kind == BROKER_SNAPSHOT_TYPE:
        unreadable = _declared_unreadable(payload)
        close = payload.get("as_of_close", False)
        if type(close) is not bool:
            raise CannotJudge("as_of_close must be a boolean")
        if net_field == "read_net_liquidation" and payload.get(net_field) is None:
            raise CannotJudge("a close snapshot must state read_net_liquidation")
        if net_field == "read_net_liquidation" and NET not in unreadable:
            # The close valuation is what the engine sizes from (ADR 0019), so
            # it is judged by the same rule though the ratio uses the read amount.
            _amount(payload, "net_liquidation")

    excess = None if EXCESS in unreadable else _amount(payload, "excess_liquidity")
    nl = None if NET in unreadable else _amount(payload, net_field)
    if excess is None or nl is None:
        if zero_rule and zero_problems(excess, nl):
            field = net_field if excess is None else "excess_liquidity"
            raise CannotJudge(f"zero rule: readable {field} is {payload[field]}")
        return None
    return excess, nl


def _problem(item, where, zero_rule=True):
    try:
        _classified(item, where)
        pair = margin_pair(item, where, zero_rule)
    except CannotJudge as err:
        return f"cannot be judged: {err}"
    if pair is not None:
        excess, nl = pair
        net_field = _net_field(*_content(item, where))
        zeros = zero_problems(excess, nl, net_field) if zero_rule else []
        problems = margin_pair_problems(excess, nl)
        if zeros:
            return f"zero rule: {', '.join(zeros)} (excess_liquidity={excess}, {net_field}={nl})"
        if problems:
            return f"ratio rule: {', '.join(problems.values())} (excess_liquidity={excess}, {net_field}={nl})"
    # The adapter queues a margin reading only as an ordinary outbox entry,
    # so refuse a staged copy, a run tag or an envelope at startup,
    # before cleanup or before writing a part from the staged file
    # (fail closed, AGENTS.md; docs/manual/ibkr-adapter.md, "Never late").
    if where != "pending" and kinds.MARGIN_READING[0] in (_content(item, where)[0], item.get("event_type")) and (
            where == "staged" or tuple(sorted(item)) != relay.OUTBOX_FIELDS):
        return "cannot be judged: a margin reading is never part of a stream batch"
    # After the margin checks, so a more specific refusal is kept: an extra
    # snapshot's input is known by its type, ID and recorded identity
    # together, by the one rule its clean-up strikes by (urgent_input), and
    # an entry they disagree on is never struck or sent unjudged
    # (docs/manual/ibkr-adapter.md, "The margin ratio").
    if relay._is_text(item.get("id")):
        try:
            urgent_snapshot.urgent_input(item, where)
        except urgent_snapshot.UrgentIdentityUnclear as err:
            return f"cannot be judged: {err}"
    # Checked last, so a more specific refusal above is kept. During a
    # turn cleanup reserves the pending ID for replay
    # (docs/manual/ibkr-adapter.md, "The margin ratio").
    if where == "pending" and not relay._is_text(item.get("id")):
        return "cannot be judged: the pending input has no usable ID"
    return None


def _shown_id(ident):
    """A saved input's ID as both margin stop messages show it, or "no usable ID" when it is not nonempty text.

    Shown as relay._shown_name shows a name: account numbers masked (ADR
    0028), then quoted and escaped, then cut to 64 characters. A saved ID is
    damage-prone text, so it can never break a refusal into extra lines, bury
    its reason in an unbounded line or carry an account number past the
    stop's masking (docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    return relay._shown_name(ident) if relay._is_text(ident) else "no usable ID"


def _saved_text(pending):
    """Only a missing pending file counts as absent (docs/manual/ibkr-adapter.md, "The margin ratio")."""
    try:
        return _pending_text(pending)
    except UnicodeDecodeError as err:
        raise relay.OutboxInvalid(f"pending {pending.path} is not JSON: {err}") from None
    except OSError as err:
        raise relay.OutboxInvalid(f"pending {pending.path} could not be read: {err}") from err


def _states_exactly(item, text):
    """Whether text, the saved copy item was read from, states each number exactly as item's float holds it.

    A saved number whose text states more than its float holds (0.0049999999999999999999
    reads as 0.005) reads the same as the commit, so a refused copy is shown as
    committed with the same content only when its own text is read exactly, as
    cleanup reads it; any other text, or one that no longer reads as item,
    leaves the commit unjudged (fail closed, AGENTS.md; ADR 0019;
    docs/manual/ibkr-adapter.md, "Never late").
    The loaders have already checked repeated fields (relay._stated_once).
    """
    if text is None:
        return False
    try:
        return relay._same_json(relay.engine_log.exact_loads(text), item)
    except (ValueError, RecursionError, TypeError, OverflowError):
        return False


def _pending_at_start(pending):
    """Use the same text for judgment and handover (docs/manual/ibkr-adapter.md, "The margin ratio")."""
    text = _saved_text(pending)
    waiting = pending._read_input(io.StringIO(text)) if text is not None else None
    if _saved_text(pending) != text:
        raise relay.OutboxInvalid(f"pending {pending.path} changed while it was read")
    if isinstance(waiting, dict):
        # The engine matches ID and id as one name (ADR 0015). Check before
        # choosing a commit, even when the last ID's figures would pass.
        pairs = json.loads(text, object_pairs_hook=relay.engine_log._Pairs)
        fault = relay.engine_log._key_fault(pairs, relay._shown_name)
        if fault:
            raise relay.OutboxInvalid(f"pending {pending.path} {fault}")
    return waiting, text


# The pending inputs whose figures a later save or comparison relies on
# (docs/manual/ibkr-adapter.md, "The margin ratio"; ADR 0019).
_FINANCIAL = (kinds.MARGIN_READING[0], BROKER_SNAPSHOT_TYPE, kinds.ACCOUNT_SNAPSHOT[0], kinds.RECONCILIATION[0])


def _key_fault_anywhere(value):
    """The first engine field-name fault (engine_log._key_fault) in any object at any depth of value, else None.

    The engine matches field names case-insensitively in every object it
    decodes, a position or open-order row as much as the envelope (ADR 0015).
    """
    if isinstance(value, relay.engine_log._Pairs):
        fault = relay.engine_log._key_fault(value, relay._shown_name)
        return fault or next((f for f in (_key_fault_anywhere(v) for _, v in value) if f), None)
    if isinstance(value, list):
        return next((f for f in map(_key_fault_anywhere, value) if f), None)
    return None


def _exact_financial_text(path, text):
    """Refuse (relay.OutboxInvalid) a pending financial input's text unless every name and number is read as stated.

    Each object at any depth names each field once under the engine's
    case-insensitive match, and each finite number's float is the decimal its text
    states: a later save writes the float, so an inexact figure would be
    recorded rounded (fail closed, AGENTS.md; ADR 0015; ADR 0019;
    docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    try:
        fault = _key_fault_anywhere(json.loads(text, object_pairs_hook=relay.engine_log._Pairs))
    except RecursionError:
        fault = "is nested too deeply to check its field names"
    if fault:
        raise relay.OutboxInvalid(f"pending {path} {fault}")
    try:
        json.loads(text, parse_float=_finite_exact, parse_int=_whole_exact)
    except relay.engine_log.Inexact as err:
        token, value = err.args
        token = token if len(token) <= 40 else f"{token[:40]}\u2026 ({len(token)} characters)"
        raise relay.OutboxInvalid(f"pending {path} states the number {token} that the adapter cannot hold exactly: "
                                  f"as a float it reads as {value!r}, so the amount it states cannot be "
                                  "verified") from None


def _finite_exact(token):
    """engine_log's exact float, except that a number past a float's range reads as its infinity.

    This check does not refuse that number. In a judged field its own
    figure check names the refusal; in a field the guard does not judge it
    passes here and is stopped later, when its queued copy cannot be
    written (relay.FileNotEncodable), so it is never saved rounded (ADR
    0019; docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    try:
        return relay.engine_log._exact_float(token)
    except relay.engine_log.Inexact as err:
        if math.isfinite(err.args[1]):
            raise
        return err.args[1]


def _whole_exact(token):
    """A whole JSON number, or Inexact when its float, which the engine reads, is not that number.

    The engine reads every JSON number as a float64, so a whole number such
    as 2**53 + 1 would be read, and later saved, as its neighbour. Unlike a
    decimal past a float's range, a whole number past it is read here as an
    exact integer, so no later write refuses it as an infinity: it is
    refused here, as reading as one (fail closed, AGENTS.md; ADR 0015; ADR
    0019; docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    value = int(token)
    try:
        as_float = float(value)
    except OverflowError:
        raise relay.engine_log.Inexact(token, math.inf) from None
    if as_float != value:
        raise relay.engine_log.Inexact(token, as_float)
    return value


def start_refusals(pending, outbox, delivery, *, saved=None):
    """Keep refused content for comparison and all locations, including passing copies of the same ID."""
    refusals, locations = [], defaultdict(list)
    # Each ID's saved contents as JSON, across pending, outbox and staged: an
    # ID whose copies differ is never shown as the commit's content. A staged
    # line's content is kept only when a pending or outbox copy names its ID:
    # the staged file never repeats an ID, so no other line can differ from
    # it, and the file is read a line at a time so it is never held whole
    # (docs/manual/market-data.md, "What happens to the file").
    contents, held = defaultdict(set), {}

    def judge(item, source, where, text):
        ident = item.get("id")
        exact = _states_exactly(item, text)
        if relay._is_text(ident):
            locations[ident].append(where)
            if source != "staged" or ident in contents:
                contents[ident].add(relay._canonical_json(list(_content(item, source))) if exact else None)
        else:
            ident = None
        why = _problem(item, source)
        if why:
            refusals.append(Refusal(ident, where, why, _content(item, source) if exact else None))
        return exact

    # Read strictly: a settlement that cannot be read stops the start
    # before delivery.resume can finish a half-made move and strike its
    # entries (docs/manual/redelivery.md, "What can go wrong").
    pending.run_ended()
    waiting, text = _pending_at_start(pending) if saved is None else saved
    if not isinstance(waiting, dict) and (text is not None or _pending_there(pending)):
        # Fail closed (AGENTS.md): a file that holds JSON null is not a missing
        # file, and one lookup that cannot tell counts the file as there.
        where = f"pending {pending.path}"
        refusals.append(Refusal(None, where, f"cannot be judged: holds {_shown_value(waiting)}, not an input object",
                                None))
    elif waiting is not None:
        # A repeated balance can hide a zero behind a passing value. Refuse
        # the whole financial input before judging any of its figures
        # (docs/manual/ibkr-adapter.md, "The margin ratio", ADR 0019).
        financial = waiting.get("type") in _FINANCIAL
        try:
            relay._strict_loads(text)
        except relay._StatedTwice as err:
            if financial:
                raise relay.OutboxInvalid(relay._stated_twice(pending.path, err)) from None
            text = None  # Other inputs keep their own checks, but cannot prove a match.
        judge(waiting, "pending", f"pending {pending.path}", text)
        if financial and not refusals:
            # A pending financial input the figures' checks pass is still
            # refused whole unless its text reads as stated; one they refuse
            # keeps its more specific refusal.
            _exact_financial_text(pending.path, text)
    for index, (entry, text) in enumerate(outbox.load_texts(), 1):
        held[entry["id"]] = (entry, judge(entry, "outbox", f"outbox {outbox.path} element {index}", text))

    def staged(entry, path, line, text):
        where = f"staged {path} line {line}"
        exact = judge(entry, "staged", where, text)
        # A staged copy and the outbox copy under one ID are one input only
        # when they are equal as whole entries, each read from its own text
        # exactly (a float can round a decimal difference away); otherwise
        # which is right is a person's to decide (docs/manual/redelivery.md,
        # "What can go wrong"; fail closed, AGENTS.md).
        other, other_exact = held.get(entry["id"], (None, False))
        if other is not None and not (exact and other_exact and relay._same_json(entry, other)):
            refusals.append(Refusal(entry["id"], where, "cannot be judged: its copies disagree", None))
            contents[entry["id"]].add(None)

    if delivery is not None:
        delivery.scan_staged_at_start(staged, texts=True)
    refusals[:] = [r._replace(content=None) if r.ident is not None and (
        len(contents[r.ident]) > 1 or None in contents[r.ident]) else r for r in refusals]
    # Validate before delivery.resume can strike entries (docs/manual/redelivery.md).
    # On a margin refusal _handover reports damaged records alongside the refusal.
    if not refusals:
        pending.handovers()
        pending.decisions()
    return refusals, locations


def _do_not_edit(pending, outbox, delivery):
    """The stop line, naming every file the next start's verdict reads (docs/manual/ibkr-adapter.md)."""
    files = [pending.path, outbox.path, pending.handover_path, pending.decisions_path, pending.run_ended_path]
    if delivery is not None:
        files.extend((delivery.record.path, delivery.staged.path))
    return "developer intervention required; do not edit the files: " + ", ".join(files)


# A pending file at either running check is an exchange left unfinished, which
# may already have released orders; the running check cannot judge them, so
# the person checks IBKR first (docs/manual/ibkr-adapter.md, "The margin ratio").
_CHECK_PENDING = ("a pending input was waiting and may already have released orders: check IBKR's open orders, "
                  "executions and order history before anything restarts.")


def _pending_there(pending):
    """Whether a pending file is there; one that cannot be looked at counts as there (fail closed, AGENTS.md)."""
    try:
        os.lstat(pending.path)
    except FileNotFoundError:
        return False
    except (OSError, ValueError):
        return True
    return True


def _restated(err, text):
    """Keep the running stop readable (docs/manual/ibkr-adapter.md, "The margin ratio").

    Rebuild OS errors with their number when present. For other errors,
    replace the arguments, keeping a JSON decoder's position. If the result
    does not print as text (KeyError adds quotes), use relay.OutboxInvalid.
    """
    if isinstance(err, OSError):
        return type(err)(err.errno, text) if err.errno is not None else type(err)(text)
    err.args = (text,)
    return err if str(err) == text else relay.OutboxInvalid(text)


class WhileRunningRefused(relay.OutboxInvalid):
    """The running check's refusal, and every relay.OutboxInvalid check_while_running raises
    (docs/manual/ibkr-adapter.md, "The margin ratio").

    A pending UnicodeDecodeError, every relay.OutboxInvalid and any error
    _restated cannot express in its own type stop as this class. A pending
    JSONDecodeError and OS errors keep their types.

    Invariant: it is never read as an order due or as none, nor named as
    a delivery waiting; the rule is stated at AdapterLoop._order_due and
    AdapterLoop._waiting_deliveries. It is an exception class only: no
    record is written for it and nothing recovers from it.
    """


def _running_stop(err):
    """err, or, when it is a relay.OutboxInvalid of another class, the same message as a WhileRunningRefused."""
    if isinstance(err, relay.OutboxInvalid) and not isinstance(err, WhileRunningRefused):
        return WhileRunningRefused(*err.args)
    return err


class _RunningCheck:
    """Collect every refusal at one check (docs/manual/ibkr-adapter.md, "The margin ratio")."""

    def __init__(self, pending, outbox, delivery):
        # One conservative lookup decides both the check-IBKR line and
        # whether a null pending input is a file (fail closed, AGENTS.md).
        self.there = _pending_there(pending)
        self.files = _do_not_edit(pending, outbox, delivery)
        self.refusals = []

    def stop(self, summary):
        check = f"{_CHECK_PENDING} " if self.there else ""
        return f"Saved margin readings {summary} while running: {check}{self.files}"

    def judge(self, item, source, where):
        why = _problem(item, source, zero_rule=False)
        if why:
            self.refusals.append(f"{where}: {_shown_id(item.get('id'))}: {why}")

    def raise_if_refused(self):
        if self.refusals:
            raise WhileRunningRefused("\n".join(
                ["Saved margin readings refused while running:", *self.refusals, self.stop("refused")]))


def judge_moving_part(part, offset, pending, outbox, delivery):
    """Check just the part about to enter the outbox, numbering from the start of the staged file.

    The top-of-turn check skips the staged file and the drain can send
    this part this turn (docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    check = _RunningCheck(pending, outbox, delivery)
    for line, entry in enumerate(part, offset + 1):
        check.judge(entry, "staged", f"staged {delivery.staged.path} line {line}")
    check.raise_if_refused()


def check_while_running(pending, outbox, delivery=None):
    """Judge the pending input and outbox entries saved before the turn, before any cleanup.

    The rule is docs/manual/ibkr-adapter.md, "The margin ratio".

    It loads each file once, at the top of the turn, and judges what they
    hold then. An entry this turn records after that load, from a fresh
    read under the fresh-read rules, is judged at the top of the next turn
    only if it is still pending or queued then. This turn may already have
    sent and struck it.

    Invariant: while the adapter runs, only its own loop thread writes the
    pending file and the outbox, so the cleanup straight after this check
    reads what it judged. The relay holds the pending file's lock from
    start to close. Every owner command takes that lock
    before changing any adapter evidence. A command that reaches the
    held lock refuses without changing anything. Some refuse earlier,
    also changing nothing. A second adapter using the same pending file
    refuses to start
    (docs/manual/redelivery.md, "Who runs the commands";
    docs/manual/ibkr-adapter.md, "The margin ratio"). The outbox's own
    lock only orders changes. A file edited, replaced or removed by hand
    is outside these safeguards (docs/manual/ibkr-adapter.md, "Every stop,
    and the command that settles it").

    The start scan's shared per-entry margin checks (_problem) apply, except
    the zero rule (docs/manual/ibkr-adapter.md, "The margin ratio"): a
    genuine fresh zero must still reach the engine, where Excess Liquidity
    below 20% of net liquidation, or net liquidation of zero or less, is
    urgent (docs/manual/states-and-kill-switch.md, "The margin-cushion
    alarm"). The start scan's own pending checks are not run here: a change
    between reads; the engine's field-name check (engine_log._key_fault:
    names that match under its case-insensitive match, or that it could
    read differently) on the input's top-level names, and in a financial
    input at every depth; and, in a financial input, a repeated field or a
    number that cannot be held exactly. A judged payload field stated in
    another case is still refused here (margin_pair). It
    never refuses what the next start would pass, and writes nothing. A
    refusal raises WhileRunningRefused, a relay.OutboxInvalid and a stop for
    a person; so does every relay.OutboxInvalid raised here, a pending file
    that is not UTF-8 and either loader's own among them. A pending JSON
    syntax error or an OS error keeps its type, naming the file. Any other
    loader error whose message cannot be restated in its own type stops
    as WhileRunningRefused.

    Every stop ends with one line: a summary, the check-IBKR line when a
    pending file is there, then the do-not-edit list. The private failed-unit
    page keeps at most 300 characters of the cleaned last journal line
    (internal/report.UnitFailedReason), so the summary and the check-IBKR
    warning come first. The public page omits the journal line.
    """
    check = _RunningCheck(pending, outbox, delivery)
    unreadable = check.stop("could not be read")
    try:
        waiting = pending.load()
    except UnicodeDecodeError as err:
        # As at start (start_refusals): not UTF-8 is a refusal.
        raise WhileRunningRefused(f"pending {pending.path} is not JSON: {err}\n{unreadable}") from None
    except json.JSONDecodeError as err:
        raise _running_stop(_restated(err, f"pending {pending.path} is not JSON: {err}\n{unreadable}"))
    except Exception as err:
        raise _running_stop(_restated(err, f"pending {pending.path} could not be read: {err}\n{unreadable}"))
    if not isinstance(waiting, dict) and (waiting is not None or check.there):
        # Fail closed (AGENTS.md): a file that holds JSON null is not a missing file.
        check.refusals.append(f"pending {pending.path}: no usable ID: cannot be judged: "
                              f"holds {_shown_value(waiting)}, not an input object")
    elif waiting is not None:
        check.judge(waiting, "pending", f"pending {pending.path}")
    try:
        entries = outbox.load()
    except relay.OutboxInvalid as err:
        # The loader's message names the outbox.
        raise _running_stop(_restated(err, f"{err}\n{unreadable}"))
    except Exception as err:
        raise _running_stop(_restated(err, f"outbox {outbox.path} could not be read: {err}\n{unreadable}"))
    for index, entry in enumerate(entries, 1):
        check.judge(entry, "outbox", f"outbox {outbox.path} element {index}")
    check.raise_if_refused()


def _log_view(refusal, committed):
    if committed is None or refusal.ident is None:
        return "could not be judged against the engine log"
    saved = committed.get(refusal.ident, [])
    # The log can establish multiplicity even when the saved copy cannot
    # establish content (ADR 0027 section 4).
    if len(saved) > 1:
        return "committed more than once, could not be judged against the engine log"
    if refusal.content is None:
        return "could not be judged against the engine log"
    if not saved:
        return "absent from the engine log on the first read"
    saved = saved[0]
    if relay._same_json([saved.event_type, saved.schema_version, saved.payload], list(refusal.content)):
        return "committed, same content"
    return "committed, other content"


def _order_state(pending, cid, ident, marks):
    # The decision precedes its mark. A crash between them must not hide
    # the broker evidence (relay._record_at_broker).
    if relay._found_at_broker(pending, cid, ident):
        return "IBKR showed it (recorded decision)"
    mark = marks.get(cid)
    date = relay.resend_date(mark)
    if date is not None:
        return f"cleared for resending on {date}; may already be at IBKR"
    return {relay.HANDING_OVER: "may have reached IBKR: it was being handed over",
            relay.SENT: "sent to IBKR", relay.AT_BROKER: "IBKR showed it",
            relay.NEVER_SENT: "recorded as never sent", None: "unmarked"}[mark]


# Where no committed log can name the input's orders, the operator still checks
# IBKR before anything restarts (docs/manual/ibkr-adapter.md, "Every stop, and
# the command that settles it").
_CHECK_ANY = "check IBKR for any order this input released."

# ValueError includes UnicodeError and the relay's own refusals. Preserve
# those refusals when checking the durable log (ADR 0027 section 4).
_MALFORMED_LOG = (ValueError, RecursionError, LookupError, TypeError, AttributeError, OverflowError)


def _same_committed_log(path, log, found):
    """Compare everything relay.read_engine_log retains from the committed groups (ADR 0027 section 4).

    Compare one record at a time as JSON. Python equality alone would let
    a numeric 1 stand for true in a release's send field.
    """
    if (len(log.inputs) != len(found.groups)
            or log.configuration_hash != found.header["configuration_hash"]
            or log.strategy_version != found.header["strategy_version"]):
        return False
    releases = iter(log.released)
    last = 0
    for saved, group in zip(log.inputs, found.groups):
        envelope = group[0][2]
        sequence = envelope["sequence"]
        last = max(last, sequence)
        committed = relay.CommittedInput(envelope["id"], envelope["type"], envelope["schema_version"],
                                         sequence, envelope["payload"], *relay._mark(path, group))
        if relay._canonical(saved) != relay._canonical(committed):
            return False
        for _, kind, decision in group:
            if kind == relay.LOG_DECISION and decision["type"] == relay.RELEASED:
                released = relay.ReleasedOutput(sequence, decision["payload"])
                if relay._canonical(next(releases, None)) != relay._canonical(released):
                    return False
    return next(releases, None) is None and log.next_sequence == last + 1


def _trusted_log(path):
    """Return relay.read_engine_log(path) only if it matches the verified committed chain.

    Every field EngineLog retains must agree. A broken chain or any difference,
    including a new commit, raises relay.ResolveRefused (ADR 0027 section 4).
    """
    try:
        log = relay.read_engine_log(path)
        found = relay._committed_groups(path)
        if found.chain_break is not None and found.chain_break <= len(found.record_hashes):
            raise relay.ResolveRefused(
                "the engine's durable log {} breaks its record hash chain at sequence {}: its releases are not "
                "read (docs/runbooks/durable-log.md)".format(path, found.chain_break))
        same = _same_committed_log(path, log, found)
    except relay.ResolveRefused:
        raise
    except _MALFORMED_LOG as err:
        raise relay.ResolveRefused(
            f"the engine's durable log {path} could not be read or compared: {err}; "
            "its releases are not read (docs/runbooks/durable-log.md)") from err
    if not same:
        raise relay.ResolveRefused(
            "the engine's durable log {} changed while it was read: its releases are not read "
            "(docs/runbooks/durable-log.md)".format(path))
    return log


_MORE_THAN_ONE = object()


def _only_sequence(log, ident):
    """The sequence of ident's one commit in log, None when absent, _MORE_THAN_ONE when committed more than once.

    The releases of one commit cannot speak for another under the same ID,
    so more than one sends the person to IBKR (fail closed, AGENTS.md; ADR
    0027 section 4).
    """
    found = [i.sequence for i in log.inputs if i.id == ident]
    if len(found) > 1:
        return _MORE_THAN_ONE
    return found[0] if found else None


def _handover(pending, path, current, text, unread=None):
    """Describe all orders for the waiting input, including any a failed record leaves in doubt."""
    # Never select a commit by a replacement ID or the last of two IDs
    # (ADR 0027 section 4; docs/manual/ibkr-adapter.md, "The margin ratio").
    try:
        if _saved_text(pending) != text:
            return f"pending {pending.path} changed before released orders could be checked; {_CHECK_ANY}"
        waiting = pending._read_input_strict(io.StringIO(text)) if text is not None else None
    except (ValueError, OSError) as err:
        return f"pending input could not be read to check released orders: {err}; {_CHECK_ANY}"

    warning = ""
    try:
        marks = pending.handovers()
        pending.decisions()
    except (relay.HandoverRecordInvalid, OSError, UnicodeError) as err:
        warning = f"handover marks could not be read: {err}. "
    if text is None and not _pending_there(pending):
        return warning.rstrip()
    if not isinstance(waiting, dict):
        return warning + f"pending {pending.path} is not an input object; {_CHECK_ANY}"
    ident = waiting.get("id")
    if not relay._is_text(ident):
        return warning + f"pending {pending.path} has no usable ID to check for released orders; {_CHECK_ANY}"
    prefix = f"pending input {_shown_id(ident)}"
    if current is None:
        why = f": {unread}" if unread is not None else ""
        return warning + f"{prefix}: released orders could not be judged against the engine log{why}; {_CHECK_ANY}"

    unsent = ()
    sequence = _only_sequence(current, ident)
    if sequence is _MORE_THAN_ONE:
        return warning + f"{prefix}: committed more than once in the engine log; {_CHECK_ANY}"
    if sequence is None:
        try:
            earlier = relay.earlier_run(pending, path)
        except _MALFORMED_LOG + (OSError,) as err:
            return warning + f"{prefix}: the earlier run could not be identified: {err}; {_CHECK_ANY}"
        source = "" if earlier is None else f" from earlier run {earlier.log or earlier.run or 'unknown'}"
        if earlier is None or not earlier.committed:
            # This run can commit during or after earlier_run's lookup (ADR 0027 section 4).
            try:
                latest = _trusted_log(path)
            except (relay.ResolveRefused, OSError) as err:
                return warning + f"{prefix}: commitment could not be rechecked: {err}; {_CHECK_ANY}"
            if any(i.id == ident for i in latest.inputs):
                return warning + f"{prefix}: commitment changed during the check; {_CHECK_ANY}"
            return warning + f"{prefix}{source} was not found committed; {_CHECK_ANY}"
        prefix += source
        try:
            current = _trusted_log(os.path.join(os.path.dirname(path), earlier.log))
        except (relay.ResolveRefused, OSError) as err:
            return warning + f"{prefix}: its log could not be read for released orders: {err}; {_CHECK_ANY}"
        sequence = _only_sequence(current, ident)
        if earlier.input_id != ident or sequence is None or sequence is _MORE_THAN_ONE:
            return warning + f"{prefix}: its log no longer confirms the committed input; {_CHECK_ANY}"
        unsent = earlier.unsent

    released = [r.payload for r in current.released if r.sequence == sequence]
    # A release this check cannot read (no object payload, no boolean send,
    # or a send without a text client order ID, as relay._release_fault
    # judges a reply's) could be an order sent, so none of the input's
    # releases is read as the whole list (ADR 0027 section 4, fail closed).
    if not all(isinstance(p, dict) and type(p.get("send")) is bool
               and (not p["send"] or relay._is_text(p.get("client_order_id"))) for p in released):
        return warning + f"{prefix}: its log holds a release the adapter cannot read; {_CHECK_ANY}"
    orders = [p["client_order_id"] for p in released if p["send"]]
    # Discovery omits sent and broker-confirmed orders. The reread must still
    # account for everything it did find (ADR 0027 section 4, fail closed).
    if any(cid not in orders for cid, _ in unsent):
        return warning + f"{prefix}: its log no longer confirms every unsent order it released; {_CHECK_ANY}"
    if not orders:
        return warning + prefix + " released no orders for sending"
    if not warning:
        try:
            orders = [f"{cid} ({_order_state(pending, cid, ident, marks)})" for cid in orders]
        except (relay.HandoverRecordInvalid, OSError, UnicodeError) as err:
            warning = f"handover marks could not be read: {err}. "
    return warning + prefix + " released " + ", ".join(orders) + "; check IBKR for these orders first."


def check_at_start(pending, outbox, delivery, engine_log_path):
    """Stop before any cleanup or retry. A loader's own error always comes first.

    A pass judges the pending text this check read and keeps none of it:
    the retry reads the file again, and a file replaced between the two
    reads is not judged here (docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    failed_load = None
    saved = None
    try:
        saved = _pending_at_start(pending)
        refusals, locations = start_refusals(pending, outbox, delivery, saved=saved)
    except (relay.OutboxInvalid, relay.HandoverRecordInvalid, DeliveryRecordInvalid, json.JSONDecodeError) as err:
        failed_load = err
    else:
        if not refusals:
            return

    current = unread = None
    if saved is not None:
        try:
            current = _trusted_log(engine_log_path)
        except (relay.ResolveRefused, OSError) as err:
            unread = err

    if failed_load is not None:
        lines = [str(failed_load)]
    else:
        committed = None
        if current is not None:
            committed = defaultdict(list)
            for i in current.inputs:
                committed[i.id].append(i)
        lines = ["Saved margin readings refused at start:"]
        for refusal in refusals:
            ident = _shown_id(refusal.ident)
            other = [where for where in locations[refusal.ident] if where != refusal.where]
            copies = "; also in " + ", ".join(other) if other else ""
            lines.append(f"{refusal.where}: {ident}: {refusal.why}; {_log_view(refusal, committed)}{copies}")
    if saved is None:
        risk = f"pending input could not be read to check released orders: {failed_load}; {_CHECK_ANY}"
    else:
        risk = _handover(pending, engine_log_path, current, saved[1], unread)
    if risk:
        lines.append(risk)
    lines.append(_do_not_edit(pending, outbox, delivery))
    message = "\n".join(lines)
    if failed_load is not None:
        # Preserve the loader's exception type and metadata, including the
        # pending JSON decoder's position in a torn file.
        failed_load.args = (message,)
        raise failed_load
    raise relay.OutboxInvalid(message)
