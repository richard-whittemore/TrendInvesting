"""resolve-ended: a person's record of IBKR's end of an order whose end never reached the adapter.

`python3 -m adapter.ibkr resolve-ended CLIENT_ORDER_ID ...`
(docs/manual/ibkr-adapter.md, "An order that ended at IBKR with no report").
An order the adapter sent, IBKR acknowledged and IBKR no longer lists, with
no terminal report recorded, counts as an order due (ADR 0025, amended
2026-12-14, clarification 1; loop.AdapterLoop._sent_unaccounted). ADR 0019's
recovery records the missing event through a supported input, from the
broker's own records, never from this system's state. The event here is the
order's end: execution.order.lifecycle, status canceled, which covers a
cancelled and an expired order alike (ADR 0022), at the version IBKR's
acknowledgement was recorded at. It describes the order exactly as that
acknowledgement does, and its message says a person recorded it, who, why,
and IBKR's own reference for it.

Nothing new is decided by the adapter: the report goes to the outbox under
an ID named after the order, in one durable write, and the next start sends
it to the engine as it sends any report. The message is the evidence's only
record, so a stop leaves both or neither, and the engine's durable log keeps
it under its hash chain.

A fill is never recorded here. One IBKR made that the engine never received
needs its quantity, price, commission and execution ID, and the fill input
(internal/event TargetWeightFillPayload) has no field to say a person
supplied them, so it would pass for IBKR's own report. An order IBKR filled,
or filled further than the recorded fills, is refused and left to
reconciliation (ADR 0019).

Every check fails closed (AGENTS.md): what cannot be read, or is missing or
ambiguous, refuses the command with nothing recorded.
"""
import json
import os
import re
from decimal import Decimal, InvalidOperation

import relay
from connection import Connection
from loop import HELD_SUFFIX
from masking import mask_accounts
from orders import collect_settled_broker_orders
from quantities import shares
from relay import ResolveRefused
from reports import FILL_TYPE, LIFECYCLE_TYPE, TERMINAL

STATES = ("cancelled", "expired", "filled")
SOURCES = ("tws", "client-portal", "flex")
# The outbox entry is named after its order, so a second run records nothing (Outbox.append_once).
ENDED_ID = "order-ended:"
CLEARED_TYPE = "operator.rebalance.cleared"
# IBKR's own reference: one token holding a digit (a permanent, order or execution ID), so "unknown" is not one.
IBKR_REFERENCE = re.compile(r"(?=[^0-9]*[0-9])[0-9A-Za-z][0-9A-Za-z._:-]{0,63}")


def resolve_ended(cfg, api_factory, pending_path, engine_log_path, client_order_id, state, filled, reference, source,
                  by, reason, now=None):
    """Record that client_order_id ended at IBKR unfilled, or filled no further than its recorded fills.

    state, filled (the shares IBKR's record says were filled), reference
    (IBKR's own ID for the order or its last execution), source (where the
    person read it), by and reason are the person's evidence. Holds the
    adapter's lock throughout, so no adapter runs, and reads IBKR's open
    orders and the day's executions under the adapter's own client ID
    (IBKR gives a client its own executions), asking for nothing else. ResolveRefused, with nothing recorded,
    for anything that does not show an order this run sent, IBKR
    acknowledged and IBKR no longer lists.
    """
    reason, by = " ".join((reason or "").split()), " ".join((by or "").split())
    if not reason:
        raise ResolveRefused("a reason is required: it is journalled with the order's end")
    if not by or by == relay.RETIRED_BY_ADAPTER:
        raise ResolveRefused("--by must name the person who read IBKR's record; {!r} is not a person".format(by))
    if not IBKR_REFERENCE.fullmatch(reference or "") or reference == client_order_id:
        raise ResolveRefused("--ibkr-id must be IBKR's own order or execution ID from its record of the order, not "
                             "{!r}".format(reference))
    filled = _filled(filled)
    if state == "filled":
        raise ResolveRefused(
            "IBKR filled order {}: a fill the engine never received is never recorded by hand, since its price and "
            "commission would pass for IBKR's report. If it filled today, start the adapter: IBKR gives it the "
            "day's trades and it records the fill itself. If not, reconcile the account "
            "(docs/runbooks/reconciliation.md)".format(client_order_id))
    if state not in STATES or source not in SOURCES:
        raise ResolveRefused("unknown state {!r} or source {!r}".format(state, source))
    pending = relay.PendingInput(pending_path)
    # The lock file is looked for, never made: an adapter that ran left one,
    # and a mistyped path must not settle an empty record.
    try:
        owner = os.stat(pending.lock_path).st_uid
    except OSError as err:
        raise ResolveRefused("no adapter has used the pending file {} ({}); check the path".format(
            pending.path, err.strerror or err)) from None
    relay._refuse_unless_owner(relay._effective_user(), owner, "records an order's end")
    held = relay._lock(pending.lock_path)
    if held is None:
        raise ResolveRefused("the adapter holds the pending file {}; stop it first".format(pending.path))
    try:
        outbox = relay.Outbox(pending.path + relay.OUTBOX_SUFFIX)
        _refuse_later_log(engine_log_path)
        acknowledged, fills = _sent_order(pending, outbox, engine_log_path, client_order_id, cfg.account_id)
        recorded = sum(fills.values(), Decimal(0))
        if filled != recorded:
            raise ResolveRefused(
                "IBKR's record says {} shares of order {} were filled, but the fills recorded for it come to {}: a "
                "missing fill is never recorded by hand. Start the adapter if it was made today (IBKR gives it the "
                "day's trades), else reconcile the account (docs/runbooks/reconciliation.md)".format(
                    filled, client_order_id, recorded))
        _refuse_if_shown(_read_ibkr(cfg, api_factory), acknowledged.payload, fills)
        stamp = relay._stamp((now or relay._utc_now)())
        message = ("recorded by {} from IBKR's own record ({}), not a report from IBKR's API: {}, filled {}, IBKR ID "
                   "{}; {}").format(by, source, state, format(filled.normalize(), "f"), reference, reason)
        added = outbox.append_once({
            "id": ENDED_ID + client_order_id, "event_type": LIFECYCLE_TYPE,
            "schema_version": acknowledged.schema_version, "event_time": stamp,
            "payload": dict(acknowledged.payload, status="canceled", occurred_at=stamp, message=message)})
        if not added:
            raise ResolveRefused("order {}'s end is already recorded".format(client_order_id))
    finally:
        os.close(held)


def _filled(text):
    try:
        value = Decimal(text)
    except (InvalidOperation, TypeError):
        value = None
    if value is None or not value.is_finite() or value < 0:
        raise ResolveRefused("--filled must be the number of shares IBKR's record says were filled, 0 for none, not "
                             "{!r}".format(text))
    return value


def _refuse_later_log(engine_log_path):
    """ResolveRefused when another log beside engine_log_path is a later run's, or a newer log of the same run.

    The report is sent to the engine the next start finds. A fresh run never
    released the order, and a crash resume's log, a copy under a new name
    (ADR 0027 section 6), may already hold its end, so either would refuse
    the report and stop. Only each log's first records are read; one that
    cannot be read cannot be ruled out, so it refuses too.
    """
    folder, name = os.path.split(os.path.abspath(engine_log_path))
    identity = relay.head_identity(engine_log_path)
    written = os.stat(engine_log_path).st_mtime_ns
    for other in sorted(os.listdir(folder)):
        path = os.path.join(folder, other)
        if other == name or not other.endswith(".log"):
            continue
        try:
            groups = relay.engine_log.head(path)
        except relay.engine_log.LogUnreadable as err:
            raise ResolveRefused("the log {} beside {} cannot be read ({}), so it cannot be told whether it is a "
                                 "later run's".format(other, name, err)) from None
        follows = [group[0][2].get("payload") for group in groups
                   if group[0][2]["type"] == relay.RUN_APPROVED]
        if any(isinstance(p, dict) and p.get("previous_log") == name for p in follows):
            raise ResolveRefused("the run of {} follows the run of {}, whose engine is no longer told of its orders: "
                                 "an ended run's order is not settled here (docs/manual/ibkr-adapter.md)".format(
                                     other, name))
        if relay.engine_log.identity(groups) == identity and os.stat(path).st_mtime_ns > written:
            raise ResolveRefused("{} is a newer log of the same run than {}: name the log of the engine now "
                                 "running".format(other, name))


def _sent_order(pending, outbox, engine_log_path, cid, account_id):
    """cid's acknowledgement as recorded, and its recorded fills by fill ID in shares; ResolveRefused unless this run sent it and nothing ends it.

    Read from every place the report journal is seeded from for this run
    (loop.AdapterLoop._journalled): the run's log, whose record hash chain
    is checked, the input awaiting its reply and the outbox, with the
    adapter's own settlements (PendingInput.settled_orders).
    """
    _, groups, _ = next(relay.run_chain(engine_log_path))
    released, reports = [], []
    for group in groups:
        for _, kind, envelope in group:
            payload = envelope["payload"]
            if not isinstance(payload, dict):
                continue
            if kind == relay.LOG_INPUT:
                if envelope["type"] == CLEARED_TYPE and cid in (payload.get("client_order_ids") or ()):
                    raise ResolveRefused("the owner's clearance {} already names order {}, and the engine refuses a "
                                         "report on a cleared order".format(envelope["id"], cid))
                reports.append(relay.CommittedInput(envelope["id"], envelope["type"], envelope["schema_version"], None,
                                                    payload))
            elif envelope["type"] == relay.RELEASED and payload.get("client_order_id") == cid \
                    and payload.get("send") is True:
                released.append(payload)
    if not released:
        raise ResolveRefused("the run of {} did not release order {} to be sent: check the client order ID and the "
                             "log, which must be the one of the engine now running (an order never sent is settled "
                             "with relay.py resolve or retire)".format(engine_log_path, cid))
    mark = pending.handovers().get(cid)
    if mark not in (None, relay.SENT):
        raise ResolveRefused("order {} is marked {!r} in the hand-over record: settle it with relay.py resolve "
                             "first".format(cid, mark))
    waiting = pending.load()
    if waiting is not None:
        reports.append(relay.CommittedInput(waiting.get("id"), waiting.get("type"), waiting.get("schema_version"), None,
                                            waiting.get("payload") or {}))
    reports += [relay.CommittedInput(e["id"], e["event_type"], e["schema_version"], None, e["payload"])
                for e in outbox.load()]
    if cid in pending.settled_orders().ended:
        raise ResolveRefused("order {} is already settled as ended in the adapter's own records".format(cid))
    _refuse_held(pending.path + HELD_SUFFIX, cid)
    acknowledged, fills, names = None, {}, {}
    for report in reports:
        payload = report.payload
        if report.event_type == LIFECYCLE_TYPE:
            names[payload.get("order_id")] = payload.get("client_order_id")
        if payload.get("client_order_id") != cid:
            continue
        if report.event_type == relay.RETIRED_TYPE or (report.event_type == LIFECYCLE_TYPE
                                                       and payload.get("status") in TERMINAL):
            raise ResolveRefused("order {} is already recorded as ended ({})".format(cid, report.id))
        if report.event_type == FILL_TYPE:
            fills[payload.get("fill_id")] = _shares(payload, "fill " + str(report.id))
        elif report.event_type == LIFECYCLE_TYPE:
            if acknowledged is not None and _described(acknowledged) != _described(report):
                raise ResolveRefused("the reports recorded on order {} disagree on it ({} and {})".format(
                    cid, acknowledged.id, report.id))
            acknowledged = report
    whole = {_shares(payload, "the release of " + cid) for payload in released}
    if len(whole) != 1:
        raise ResolveRefused("the releases of order {} disagree on its quantity".format(cid))
    if sum(fills.values(), Decimal(0)) >= whole.pop():
        raise ResolveRefused("order {} is already ended: its recorded fills come to its whole quantity".format(cid))
    if acknowledged is None:
        raise ResolveRefused("IBKR never acknowledged order {} in any recorded report, so its IBKR order is not "
                             "known: it is not settled here (docs/manual/ibkr-adapter.md)".format(cid))
    order = acknowledged.payload
    if names[order.get("order_id")] != cid:
        raise ResolveRefused("IBKR gave order ID {} to order {} after order {}: a report under it would be read as "
                             "the later order's".format(order.get("order_id"), names[order.get("order_id")], cid))
    if order.get("account_id") != account_id or released[0].get("account_id") != account_id:
        raise ResolveRefused("order {} is not the configured account's".format(cid))
    return acknowledged, fills


def _described(report):
    """What a lifecycle report says of its order, its state, time and message aside."""
    return report.schema_version, {k: v for k, v in report.payload.items()
                                   if k not in ("status", "occurred_at", "message")}


def _shares(payload, what):
    try:
        return shares(payload.get("quantity"), payload.get("quantity_scale", 0))
    except ValueError as err:
        raise ResolveRefused("{} states no quantity that can be read: {}".format(what, err)) from None


def _refuse_held(path, cid):
    """ResolveRefused when the held reports file holds IBKR's own end of cid, or cannot be read (reports.OrderReportJournal)."""
    try:
        with open(path, encoding="utf-8") as f:
            held = {entry["record"]["payload"]["client_order_id"] for entry in json.load(f)}
    except FileNotFoundError:
        return
    except (OSError, ValueError, TypeError, KeyError) as err:
        raise ResolveRefused("the held reports in {} cannot be read ({})".format(path, type(err).__name__)) from None
    if cid in held:
        raise ResolveRefused("IBKR's own end of order {} is held in {} until a trade's commission arrives: the "
                             "adapter records it itself".format(cid, path))


def _read_ibkr(cfg, api_factory):
    """IBKR's open orders and the day's executions, read whole on one unbroken link; ResolveRefused otherwise.

    Two clean reads of the open orders must agree
    (orders.collect_settled_broker_orders), the login must manage the
    account (another login's lists would be empty), and an error IBKR
    answers a request with refuses, since IBKR ends the list after it.
    """
    cfg = cfg._replace(paper_sending_enabled=False)
    api, errors = None, []

    def on_event(event):
        # A request's error carries its ID; IBKR's notices carry -1.
        if event.name == "error" and event.args[0] != -1:
            errors.append(event.args[1])
    try:
        api = api_factory(cfg)
        conn = Connection(api, cfg, status_sink=lambda status: None)
        conn.subscribe(on_event)
        conn.connect()
        if cfg.account_id not in conn.managed_accounts:
            raise ResolveRefused("the IBKR login does not manage the configured account")
        changes = conn.link_changes
        broker = collect_settled_broker_orders(conn)
        if not conn.connected or conn.link_changes != changes:
            raise ResolveRefused("IBKR's link changed during the read")
        if errors:
            raise ResolveRefused("IBKR refused part of the read (code {})".format(errors[0]))
        return broker
    except Exception as err:  # any failed read refuses: an order is never ended on a read not whole (ADR 0019)
        raise ResolveRefused("IBKR's open orders and executions could not be read in full, so whether the order still "
                             "works is not known ({}: {}); check IB Gateway and run it again".format(
                                 type(err).__name__, err)) from None
    finally:
        if api is not None:
            try:
                api.disconnect()
            except Exception:  # the read is judged already; the process ends next
                pass


def _refuse_if_shown(broker, order, fills):
    """ResolveRefused when IBKR lists the order in any state, or an execution of it that is not a recorded fill."""
    cid = order["client_order_id"]

    def is_order(record):
        return (record.client_order_id == cid
                or "order:{}:{}".format(record.client_id, record.broker_order_id) == order["order_id"])
    for record in broker.open_orders:
        if is_order(record):
            raise ResolveRefused("IBKR still shows order {} ({}), so its end is not recorded by hand: start the "
                                 "adapter, which reads it from IBKR".format(cid, record.ibkr_status))
    for report in broker.executions:
        if is_order(report) and report.exec_id not in fills:
            raise ResolveRefused("IBKR shows execution {} of order {}, which is not recorded as a fill: start the "
                                 "adapter, which records it".format(report.exec_id, cid))


def command(args, cfg, api_factory, out, err, now=None):
    """Run resolve-ended for cli.main; the exit status, 0 recorded and 1 refused."""
    try:
        resolve_ended(cfg, api_factory, args.pending, args.engine_log, args.client_order_id, args.state, args.filled,
                      args.ibkr_id, args.source, args.by, args.reason, now)
    except (ResolveRefused, relay.HandoverRecordInvalid, relay.OutboxInvalid, OSError, ValueError) as refusal:
        print(mask_accounts("refused: {}".format(refusal), cfg.account_id), file=err)
        return 1
    print("order {} recorded as ended at IBKR ({}); start the adapter and it tells the engine".format(
        args.client_order_id, args.state), file=out)
    return 0
