"""Check saved margin readings and account snapshots before redelivery (ADR 0019, ADR 0027).

Fail closed (AGENTS.md, docs/manual/ibkr-adapter.md, "The margin ratio").
Judge parsed adapter entries on their content alone. Only a stop needs the
engine's log and handover evidence, and neither can change the verdict.
"""
import json
import math
import os
from collections import defaultdict, namedtuple
from decimal import Decimal

import relay
from snapshot import BROKER_SNAPSHOT_TYPE, EXCESS, NET, OPEN_ORDERS, POSITIONS, margin_pair_problems
from values import is_unset_figure
from wire import kinds


class CannotJudge(ValueError):
    """A saved input cannot be classified or its figures cannot be judged."""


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


def _shown_value(value):
    """A saved value as a refusal shows it: account numbers masked, then JSON, then cut to 64.

    The mask is relay._shown_name's (ADR 0028), applied before the cut, so a
    damaged value can never carry an account number past the stop's masking.
    """
    if isinstance(value, str):
        return relay._shown_name(value)
    shown = relay._NAME_TOKEN.sub(relay._mask_name_token, json.dumps(value))
    return shown if len(shown) <= 64 else shown[:63] + "\u2026"


def _shown_error(err):
    """An error as a hand-over line shows it: account numbers masked (ADR 0028), controls escaped, one line."""
    masked = relay._NAME_TOKEN.sub(relay._mask_name_token, str(err))
    return "".join(c if c.isprintable() else json.dumps(c)[1:-1] for c in masked)


def _pending_classified(item):
    """Require a type and payload even for unrelated pending inputs (docs/manual/ibkr-adapter.md, "The margin ratio")."""
    if "type" not in item:
        raise CannotJudge("the pending input states no event type")
    if not relay._is_text(item["type"]):
        raise CannotJudge(f"the pending input's event type must be non-empty text, not {_shown_value(item['type'])}")
    if not isinstance(item.get("payload"), dict):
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


def _copies_differ(item):
    """Whether an entry's own fields and its envelope differ as JSON (relay._is_outbox_entry names the fields).

    Compared as the writers' JSON text (relay._canonical): Python equality
    calls false 0 and 1.0 1. A field missing from either copy, and content
    the writers could not write (a non-finite number), count as differing
    (fail closed, AGENTS.md).
    """
    envelope = item["envelope"]
    fields = (("id", "id"), ("type", "event_type"), ("schema_version", "schema_version"),
              ("event_time", "event_time"), ("payload", "payload"))
    if any(own not in item or stated not in envelope for stated, own in fields):
        return True
    try:
        return any(relay._canonical(item[own]) != relay._canonical(envelope[stated]) for stated, own in fields)
    except (TypeError, ValueError, RecursionError):
        return True


def _amount(payload, field):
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
    """Check component names, order and balance placeholders against BrokerSnapshotPayload.Validate (ADR 0019)."""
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
        raise CannotJudge(f"unknown schema_version {version!r} for {kind}")
    if not isinstance(payload, dict):
        raise CannotJudge("payload must be a JSON object")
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
        if where == "pending":
            _pending_classified(item)
        if where != "pending" and isinstance(item.get("envelope"), dict) and _copies_differ(item):
            # Fail closed (AGENTS.md; ADR 0019): only the envelope is judged
            # below, so an entry stating anything else beside it is refused.
            raise CannotJudge("the entry and its envelope state different content")
        pair = margin_pair(item, where, zero_rule)
    except CannotJudge as err:
        return f"cannot be judged: {err}"
    if pair is not None:
        excess, nl = pair
        net_field = _net_field(*_content(item, where))
        zeros = zero_problems(excess, nl, net_field) if zero_rule else []
        problems = margin_pair_problems(excess, nl)
        if zeros or problems:
            why = "zero rule: " + ", ".join(zeros) if zeros else "ratio rule: " + ", ".join(problems.values())
            return f"{why} (excess_liquidity={excess}, {net_field}={nl})"
    # Preserve a more specific refusal above, but require an ID before cleanup
    # can match any pending input to its saved copy (docs/manual/ibkr-adapter.md).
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


def start_refusals(pending, outbox, delivery):
    """Keep refused content for comparison and all locations, including passing copies of the same ID."""
    refusals, locations = [], defaultdict(list)

    def judge(item, source, where):
        ident = item.get("id")
        if relay._is_text(ident):
            locations[ident].append(where)
        else:
            ident = None
        why = _problem(item, source)
        if why:
            refusals.append(Refusal(ident, where, why, _content(item, source)))

    # Read first, strictly: a settlement that cannot be read stops the start
    # before delivery.resume can finish a half-made move and strike its
    # entries (docs/manual/redelivery.md, "What can go wrong").
    pending.run_ended()
    try:
        waiting = pending.load()
    except UnicodeDecodeError as err:
        # Not UTF-8 stops as a refusal, so check_at_start adds the hand-over
        # risk and the do-not-edit list (docs/manual/ibkr-adapter.md).
        raise relay.OutboxInvalid(f"pending {pending.path} is not JSON: {err}") from None
    if not isinstance(waiting, dict) and (waiting is not None or _pending_there(pending)):
        # Fail closed (AGENTS.md): a file that holds JSON null is not a missing
        # file, and one lookup that cannot tell counts the file as there.
        where = f"pending {pending.path}"
        refusals.append(Refusal(None, where, f"cannot be judged: holds {json.dumps(waiting)[:40]}, not an input object",
                                None))
    elif waiting is not None:
        judge(waiting, "pending", f"pending {pending.path}")
    for index, entry in enumerate(outbox.load(), 1):
        judge(entry, "outbox", f"outbox {outbox.path} element {index}")
    if delivery is not None:
        delivery.scan_staged_at_start(
            lambda entry, path, line: judge(entry, "staged", f"staged {path} line {line}"))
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


# A pending file at the top of a turn is an exchange left unfinished, which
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
    """err's own type saying text; a decoder error keeps its position, an OS error its number.

    Any other type whose message would not read as text becomes relay.OutboxInvalid.
    """
    if isinstance(err, OSError):
        return type(err)(err.errno, text) if err.errno is not None else type(err)(text)
    err.args = (text,)
    return err if str(err) == text else relay.OutboxInvalid(text)


def check_while_running(pending, outbox, delivery=None):
    """Judge the pending input and outbox entries saved before the turn, before any cleanup.

    The rule is docs/manual/ibkr-adapter.md, "The margin ratio".

    It loads each file once, at the top of the turn, and judges what they
    hold then. An entry recorded after that load, by this turn from a fresh
    read under the fresh-read rules or by another program through the
    outbox's lock, is first judged at the top of the next turn; this turn
    may already have sent it. The start scan's rules apply, except the zero
    rule (docs/manual/ibkr-adapter.md, "The margin ratio"): a genuine fresh
    zero must still reach the engine, where Excess Liquidity below 20% of
    net liquidation, or net liquidation of zero or less, is urgent
    (docs/manual/states-and-kill-switch.md, "The margin-cushion alarm"). It
    never refuses what the next start would pass, and writes nothing. A
    refusal raises relay.OutboxInvalid, a stop for a person. A loader's own
    error, of any type, keeps its type, naming the file.

    Every stop ends with one line: a summary, the check-IBKR line when a
    pending file is there, then the do-not-edit line. A failed-unit page
    reads only that last line, and only its first 300 characters
    (internal/report.UnitFailedReason), so the summary and the check-IBKR
    line come before the long file list.
    """
    refusals = []
    # One conservative lookup decides both the check-IBKR line and whether a
    # null pending input is a file (fail closed, AGENTS.md).
    there = _pending_there(pending)
    check = f"{_CHECK_PENDING} " if there else ""
    files = _do_not_edit(pending, outbox, delivery)

    def stop(summary):
        return f"Saved margin readings {summary} while running: {check}{files}"

    unreadable = stop("could not be read")

    def judge(item, source, where):
        why = _problem(item, source, zero_rule=False)
        if why:
            ident = item.get("id")
            refusals.append(f"{where}: {_shown_id(ident)}: {why}")

    try:
        waiting = pending.load()
    except UnicodeDecodeError as err:
        # As at start (start_refusals): not UTF-8 is a refusal.
        raise relay.OutboxInvalid(f"pending {pending.path} is not JSON: {err}\n{unreadable}") from None
    except json.JSONDecodeError as err:
        raise _restated(err, f"pending {pending.path} is not JSON: {err}\n{unreadable}")
    except Exception as err:
        raise _restated(err, f"pending {pending.path} could not be read: {err}\n{unreadable}")
    if not isinstance(waiting, dict) and (waiting is not None or there):
        # Fail closed (AGENTS.md): a file that holds JSON null is not a missing file.
        refusals.append(f"pending {pending.path}: no usable ID: cannot be judged: "
                        f"holds {json.dumps(waiting)[:40]}, not an input object")
    elif waiting is not None:
        judge(waiting, "pending", f"pending {pending.path}")
    try:
        entries = outbox.load()
    except relay.OutboxInvalid as err:
        # The loader's message names the outbox.
        raise _restated(err, f"{err}\n{unreadable}")
    except Exception as err:
        raise _restated(err, f"outbox {outbox.path} could not be read: {err}\n{unreadable}")
    for index, entry in enumerate(entries, 1):
        judge(entry, "outbox", f"outbox {outbox.path} element {index}")
    if refusals:
        raise relay.OutboxInvalid("\n".join(
            ["Saved margin readings refused while running:", *refusals, stop("refused")]))


def _log_view(refusal, committed):
    if committed is None or refusal.ident is None:
        return "could not be judged against the engine log"
    saved = committed.get(refusal.ident)
    if saved is None:
        return "absent from the engine log on the first read"
    # Compare as JSON: Python equality would call a saved false the committed 0
    # (ADR 0027 section 4). Content that cannot be written as JSON is not judged.
    try:
        same = (relay._canonical([saved.event_type, saved.schema_version, saved.payload])
                == relay._canonical(list(refusal.content)))
    except (ValueError, TypeError, RecursionError):
        return "could not be judged against the engine log"
    if same:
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


def _handover(pending, path, current, unread=None):
    """Describe all orders for the waiting input, including any a failed record leaves in doubt."""
    try:
        waiting = pending.load()
    except (ValueError, OSError, RecursionError) as err:
        return f"pending input could not be read to check released orders: {err}; {_CHECK_ANY}"

    warning = ""
    try:
        marks = pending.handovers()
        pending.decisions()
    except (relay.HandoverRecordInvalid, OSError, UnicodeError) as err:
        warning = f"handover marks could not be read: {err}. "
    if waiting is None and not _pending_there(pending):
        return warning.rstrip()
    if not isinstance(waiting, dict):
        # A file holding null counts as there (start_refusals); either way no
        # input names its orders (docs/manual/ibkr-adapter.md, "The margin ratio").
        return warning + (f"pending {pending.path} is not an input object: released orders could not be checked; "
                          f"{_CHECK_ANY}")
    ident = waiting.get("id")
    if not relay._is_text(ident):
        return warning + f"pending {pending.path} has no usable ID to check for released orders; {_CHECK_ANY}"
    prefix = f"pending input {_shown_id(ident)}"
    if current is None:
        why = f": {unread}" if unread is not None else ""
        return warning + f"{prefix}: released orders could not be judged against the engine log{why}; {_CHECK_ANY}"

    unsent = ()
    sequence = next((i.sequence for i in current.inputs if i.id == ident), None)
    if sequence is None:
        try:
            earlier = relay.earlier_run(pending, path)
        except _MALFORMED_LOG + (OSError,) as err:
            return warning + f"{prefix}: the earlier run could not be identified: {_shown_error(err)}; {_CHECK_ANY}"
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
        sequence = next((i.sequence for i in current.inputs if i.id == ident), None)
        if earlier.input_id != ident or sequence is None:
            return warning + f"{prefix}: its log no longer confirms the committed input; {_CHECK_ANY}"
        unsent = earlier.unsent

    orders = [r.payload["client_order_id"] for r in current.released
              if r.sequence == sequence and isinstance(r.payload, dict) and r.payload.get("send") is True
              and relay._is_text(r.payload.get("client_order_id"))]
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
    """Stop before any cleanup or retry. A loader's own error always comes first."""
    failed_load = None
    try:
        refusals, locations = start_refusals(pending, outbox, delivery)
    except (ValueError, OSError, RecursionError) as err:
        # Every reader failure, the adapter's own refusals included, gets the
        # hand-over risk and the do-not-edit line (docs/manual/ibkr-adapter.md,
        # "Every stop, and the command that settles it").
        failed_load = err
    else:
        if not refusals:
            return

    unread = None
    try:
        current = _trusted_log(engine_log_path)
    except (relay.ResolveRefused, OSError) as err:
        current, unread = None, err

    if failed_load is not None:
        lines = [str(failed_load)]
    else:
        committed = {i.id: i for i in current.inputs} if current is not None else None
        lines = ["Saved margin readings refused at start:"]
        for refusal in refusals:
            ident = _shown_id(refusal.ident)
            other = [where for where in locations[refusal.ident] if where != refusal.where]
            copies = "; also in " + ", ".join(other) if other else ""
            lines.append(f"{refusal.where}: {ident}: {refusal.why}; {_log_view(refusal, committed)}{copies}")
    risk = _handover(pending, engine_log_path, current, unread)
    if risk:
        lines.append(risk)
    lines.append(_do_not_edit(pending, outbox, delivery))
    message = "\n".join(lines)
    if failed_load is not None:
        # Keep the loader's exception type (an OS error's number, the pending
        # JSON decoder's position in a torn file) and chain the original, with
        # its filename and traceback; a new object states the message.
        restated = _restated(failed_load, message)
        if restated is failed_load:
            raise restated
        raise restated from failed_load
    raise relay.OutboxInvalid(message)
