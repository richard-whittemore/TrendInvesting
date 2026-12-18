"""IBKR's reports on this engine's orders as the engine's inputs: lifecycle reports and fills.

ADR 0022 and ADR 0026 point 2: a venue's report on a released limit order is
execution.order.lifecycle version 2 (LimitOrderLifecyclePayload) and an
execution of it is execution.fill version 5 (TargetWeightFillPayload).
D7-F uses versions 4 and 6 respectively, with integer ten-thousandths and
quantity_scale 10000 (ADR 0026 D7-F; ADR 0015). The
engine reads both by one rule (internal/event OrderReports): a report must
describe the order as it was released, a fill must not take it past its
quantity, and a fill ID names one execution. So each report describes the
order as IBKR holds it (its last openOrder), never as the adapter meant it,
and the engine, not the adapter, judges whether that is the order released;
only an order IBKR refused before showing it is described by the request
the adapter sent.

An order is this engine's when it was placed under this engine's own client
ID (ADR 0026 point 8) in this account and carries a client order ID; any
other order or execution is left to reconciliation (ADR 0019). IBKR's order
ID comes only from its reports, as "order:<clientId>:<orderId>", the form
the broker snapshot names it by (ADR 0026 point 2, "Order identity").
IBKR's orderStatus carries no time, so a lifecycle report's occurred_at is
the adapter's receipt time; a fill's is IBKR's execution time. Both are whole
seconds. A report that cannot be stated in the engine's terms (no
identity, a quantity outside the account's share policy, a price that is
not a finite positive number,
a commission in another currency, not finite, negative, or not below the
order's notional) raises UnreportableOrder: it is never journalled
approximately (fail closed).

IBKR corrects an execution by reporting it again under an execId with the
same base (every segment but the last) and a later last segment, without
withdrawing the original. The engine reads a new fill ID as a new execution,
so a correction is never journalled as a fill: it raises UnreportableOrder
and the run stops for a person to reconcile the order (ADR 0019). IBKR
replays the day's executions on every start, so the correction would stop
every restart too; the owner's acknowledgement of it (relay.py
acknowledge-correction) names the correction and the execution it corrects,
and a journal given that acknowledgement passes over the correction. It is
still never journalled: the engine keeps the original fill, and the
difference is the owner's to reconcile.

A report that would end the order (canceled, invalid) is held while an
execution of that order still waits for its commission, and journalled
straight after the fills of every execution of that order seen before it
is journalled: the engine reads no fill on an order already ended. The
hold is kept on disk (held_path, beside the journal) before the report is
accepted, and rewritten before a further execution of the held order is
accepted, since IBKR replays an execution and its commission on every
start but never the status of an order no longer open: a stop before the
commission would otherwise lose the cancellation and leave the order
working in the engine, or journal it before a fill IBKR had already
reported. An execution of an order whose terminal report is already
journalled, and any other status for an order after its terminal report
(held or journalled), raises UnreportableOrder: a fill or a change after a
cancellation is a contradiction for a person to reconcile (ADR 0019). IBKR
replays the day's executions on every start, so such a fill would stop
every restart that day; the owner's acknowledgement of it (relay.py
acknowledge-late-fill) names the execution and the order it followed, and a
journal given that acknowledgement passes over it. It is never journalled:
the engine's OrderReports refuses a fill on an order already terminal, so
the trade is left to reconciliation: the next start's reconciliation (ADR
0025 point 5) shows its shares as a position difference and the engine
goes Degraded then (ADR 0019). The held reports file
is this adapter's alone: it is read and written only while the adapter
holds its exclusive lock (owns_lock; relay.Relay.holds), so a second
adapter started beside the first journals nothing. A restarted journal
reads the file strictly and journals each held report once the executions
it waits for are journalled (at start, if they already are); one whose
executions IBKR does not replay within commission_wait of the link being
up and reconciled (ready) raises UnreportableOrder from check_overdue. A
held report leaves the file only after its own journal write: a failed
write stops the run with its cause and keeps the hold, and a repeated
record or a restart writes it once. A correction of an execution never
journalled as a fill is never acknowledged (relay.py
acknowledge-correction): the engine has no original to keep, and the
shares are reconciled by hand. An order IBKR shows with another side,
quantity or limit than the one already reported raises UnreportableOrder:
IBKR changed a working order, and the engine judges each report against
the order it released. IBKR's API order IDs restart low, so an order ID an
earlier run journalled can come back on a later day's order: a different
client order ID under an order ID whose order ended (its last journalled
status terminal, or its journalled fills its whole quantity) is a new
order, and what was kept for the old one is dropped; under one whose order
has not ended it raises UnreportableOrder. The sender never places under
an order ID of this client that a journalled lifecycle report, a held
report or a report here names (highest_order_id; each rise is passed to
raise_floor, the sender's Connection.order_id_floor). The execution file
beside the held reports keeps the broker IDs absent from the fills, even
across a stop while waiting for commission (ADR 0019).
"""
import json
import math
import os
import re
from collections import namedtuple
from datetime import datetime, timezone
from decimal import Decimal

from orders import CommissionReport, ExecutionReport, OpenOrderRecord, OrderStatusReport
from sender import MAX_ORDER_ID, NotReconciled
from snapshot import BROKER_SNAPSHOT_TYPE, Record
from quantities import INT64_MAX, shares, units, valid_scale
import report_versions
from wire import kinds

LIFECYCLE_TYPE, LIFECYCLE_VERSION = kinds.ORDER_LIFECYCLE_LIMIT
LIFECYCLE_FRACTIONAL_VERSION = kinds.ORDER_LIFECYCLE_FRACTIONAL[1]
FILL_TYPE, FILL_VERSION = kinds.TARGET_WEIGHT_FILL
FILL_FRACTIONAL_VERSION = kinds.TARGET_WEIGHT_FILL_FRACTIONAL[1]
# The engine's balances and fills are in US dollars.
BASE_CURRENCY = "USD"
SIDES = {"BUY": "buy", "SELL": "sell"}
EXECUTION_SIDES = {"BOT": "buy", "SLD": "sell"}
# ibapi marks an unset price with sys.float_info.max (UNSET_DOUBLE); any
# figure this large is that marker, never a price or a commission.
UNSET_FIGURE = Decimal("1.7E308")
# The ADR 0022 statuses that end an order.
TERMINAL = kinds.LIFECYCLE_TERMINAL
# The fields of one held report in the held reports file.
HELD_FIELDS = ("awaits", "client_id", "order_id", "record", "status")
RECORD_FIELDS = ("event_type", "payload", "schema_version")
# The fields of a lifecycle report's payload, as _on_status writes them.
LIFECYCLE_FIELDS = ("account_id", "client_order_id", "instrument_id", "limit_price", "message", "occurred_at",
                    "order_id", "quantity", "side", "status")
# A whole-second UTC time, as _stamp writes it.
STAMP = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z")


_Request = namedtuple("_Request", "client_order_id symbol action quantity limit_price quantity_scale")


class RefusedRecord(Record):
    """A journalled report the engine's log marks as refused: the engine counted nothing from it
    (docs/manual/engine.md, "A venue report the engine refuses")."""

    __slots__ = ()


class UnreportableOrder(Exception):
    """IBKR reported on this engine's order in a form the engine cannot read; the run must stop."""


def _unique_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError("duplicate field in execution evidence")
    return fields


def read_identities(path, account_id, client_id):
    """Restore execution bindings before callbacks, including a stop before the fill write (ADR 0019)."""
    try:
        with open(path, encoding="utf-8") as f:
            data = json.load(f, object_pairs_hook=_unique_fields)
    except FileNotFoundError:
        return {}
    except ValueError as err:
        raise UnreportableOrder("{}: {}".format(path, err)) from None
    if (not isinstance(data, dict) or set(data) != {"account", "client", "executions"}
            or data["account"] != account_id or not _is_id(data["client"])
            or data["client"] != client_id or not isinstance(data["executions"], dict)):
        raise UnreportableOrder("invalid execution identities in {}".format(path))
    for eid, binding in data["executions"].items():
        _exec_base(eid)
        if (not isinstance(binding, list) or len(binding) != 3 or type(binding[2]) is not bool
                or not _is_text(binding[0]) or not _api_order_id(binding[1])):
            raise UnreportableOrder("invalid execution {} in {}".format(eid, path))
    return data["executions"]


def _utc(at, what):
    """at in UTC, refusing a time with no zone: astimezone would read it in the server's own zone."""
    if not isinstance(at, datetime) or at.tzinfo is None or at.utcoffset() is None:
        raise UnreportableOrder("{} {!r} has no time zone; the engine reads UTC times only".format(what, at))
    return at.astimezone(timezone.utc)


def _stamp(at, what="time"):
    return _utc(at, what).strftime("%Y-%m-%dT%H:%M:%SZ")


def _exec_base(exec_id):
    """An execId's base, every segment but the last, which a correction of the execution keeps."""
    base, dot, last = str(exec_id).rpartition(".")
    if not dot or not base or not last:
        raise UnreportableOrder("execution {!r} has no base and last segment to tell a correction by".format(
            exec_id))
    return base


def check_acknowledged(acknowledged):
    """Refuse (ValueError) an acknowledgement that does not name a correction of the execution it corrects.

    acknowledged maps a correction's execId to the execId it corrects; the
    two share their base and differ in their last segment.
    """
    for corrected, original in dict(acknowledged).items():
        try:
            same = corrected != original and _exec_base(corrected) == _exec_base(original)
        except UnreportableOrder as err:
            raise ValueError(str(err)) from None
        if not same:
            raise ValueError("execution {!r} is not a correction of execution {!r}: a correction keeps the base "
                             "and changes the last segment".format(corrected, original))


def check_late_fills(late_fills):
    """Refuse (ValueError) an acknowledgement that does not name an execution and the order it followed.

    late_fills maps an execId (with a base and last segment, as IBKR's are)
    to the client order ID of the order it was reported after.
    """
    for exec_id, after in dict(late_fills).items():
        try:
            _exec_base(exec_id)
        except UnreportableOrder as err:
            raise ValueError(str(err)) from None
        if not _is_text(after):
            raise ValueError("execution {!r} is acknowledged as after order {!r}, which is no client order ID".format(
                exec_id, after))


def _order_key(order_id):
    """(client ID, IBKR order ID) from a lifecycle record's "order:<clientId>:<orderId>", or None."""
    parts = str(order_id).split(":")
    if len(parts) != 3 or parts[0] != "order" or not parts[1].isdigit() or not parts[2].isdigit():
        return None
    return int(parts[1]), int(parts[2])


class OrderReportJournal:
    """Turns OrderTracker records on this engine's orders into lifecycle and fill inputs passed to sink.

    Subscribe on_record as the OrderTracker's sink and give the paper sender
    reserve to bind the release before placement (ADR 0026 point 2).
    A lifecycle report is journalled when an order's ADR 0022 status
    changes, not for every orderStatus IBKR repeats. A fill is journalled
    when its commission arrives, which IBKR sends after the execution; an
    execution still without one commission_wait seconds after it arrived
    raises UnreportableOrder from check_overdue, so a fill IBKR made is never
    silently left unrecorded. Invariant for the caller: the loop that pumps
    the connection must call check_overdue after each pump; until it does,
    the check runs only when the next record arrives (on_record runs it after
    a commission report and before any other record, so the report that
    completes a waiting execution is never refused). now returns the
    adapter's receipt time, with its zone.

    journalled holds the records already written for the engine (the
    durable journal, read back on a restart), so IBKR's replay of each
    working order's status and each execution with its commission, which it
    sends on every read after a reconnect, writes nothing twice.
    One given as a RefusedRecord was refused by the engine, which holds its
    order as it was: it is not written again, but ends and fills no order, so
    IBKR's later report on the order is journalled. An end the engine
    counted is never undone by a refused report after it.
    acknowledged maps each correction the owner acknowledged to the execId
    it corrects (check_acknowledged; ValueError otherwise). late_fills maps
    each execution the owner acknowledged as reported after its order ended
    to that order's client order ID (check_late_fills; ValueError
    otherwise). held_path is the
    file, beside the journal, that keeps each report held for a waiting
    execution across a stop. owns_lock returns whether this adapter holds
    its exclusive lock (relay.Relay.holds), so construct the journal after
    the relay: the held file is read and written only while it does
    (UnreportableOrder otherwise, before anything is read or journalled).
    The file is read strictly at construction (UnreportableOrder for
    anything but what this journal writes, under its own account and client
    ID), and a held report whose executions are already journalled is
    journalled then. ready returns whether the link is up and reconciled
    (connected, and Connection.mark_reconciled since the last connect): the
    wait for IBKR's replay of a held report's executions starts at the first
    check_overdue that finds it so, and again after every reconnect.
    """

    def __init__(self, account_id, client_id, sink, now, commission_wait, held_path, owns_lock, ready,
                 journalled=(), acknowledged=None, late_fills=None, quantity_scale=0, raise_floor=None):
        if (isinstance(commission_wait, bool) or not isinstance(commission_wait, (int, float))
                or not math.isfinite(commission_wait) or commission_wait <= 0):
            raise ValueError("commission_wait must be a positive number of seconds, not {!r}".format(
                commission_wait))
        if not callable(owns_lock) or not callable(ready):
            raise TypeError("owns_lock and ready must be callables returning whether the adapter holds its lock "
                            "and whether its link is up and reconciled")
        check_acknowledged(acknowledged or {})
        self._acknowledged = dict(acknowledged or {})
        check_late_fills(late_fills or {})
        self._late_fills = dict(late_fills or {})
        if not valid_scale(quantity_scale):
            raise ValueError("invalid quantity scale {!r}".format(quantity_scale))
        self.quantity_scale = quantity_scale
        self.account_id = account_id
        self.client_id = client_id
        self._sink = sink
        self._now = now
        self._commission_wait = commission_wait
        self._requests = {}
        self._observed = set()
        self._broker_keys = {}
        self._owners = {}
        self._fill_refs = {}
        self._unbound = set()
        self._orders = {}
        self._status = {}
        # The order keys whose status in _status the engine refused, so it
        # does not end the order (_ended).
        self._refused = set()
        # Executions awaiting their commission: exec_id to (report, receipt time).
        self._executions = {}
        # Each execution seen, journalled or awaiting its commission, by its
        # execId base: the full execId it was first reported under.
        self._seen = {}
        # Each order as last reported to the engine: (client order ID,
        # instrument, side, quantity, limit).
        self._described = {}
        # A report ending an order, held until the order's waiting
        # executions are journalled: order key to (record, status, the
        # execIds it waits for), kept in held_path.
        self._held = {}
        # Every fill ID journalled, and those of them not marked as refused.
        self._fills = set()
        self._counted = set()
        # Shares journalled as filled and not refused, by client order ID.
        self._filled = {}
        self._held_path = held_path
        self._owns_lock = owns_lock
        self._ready = ready
        # When the link was last found up and reconciled with a report held:
        # a held report waits for IBKR's replay of its executions no longer
        # than commission_wait from then.
        self._started = None
        # The highest IBKR order ID journalled in a lifecycle report, held,
        # reported or sent under this client ID; raise_floor, when given, is
        # called with one above it on each rise (the sender's floor,
        # Connection.order_id_floor).
        self._highest = 0
        self._raise_floor = raise_floor
        self._require_lock()
        self._identity_path = str(held_path) + ".executions"
        self._identities = read_identities(self._identity_path, self.account_id, self.client_id)
        for record in journalled:
            self._seed(record)
        self.request_path = str(held_path) + ".requests"
        self._load_requests()
        self._awaiting_replay = {}
        self._resolved_corrections = set()
        self._load_held()
        self._restore_pending()
        self._release_held()

    def _restore_pending(self):
        """Finish interrupted writes and reserve any outstanding executions before callbacks (ADR 0019)."""
        held_ids = set()
        for (_, order), (record, _, awaits) in self._held.items():
            ref = record.payload["client_order_id"]
            for eid in sorted(awaits):
                _exec_base(eid)
                saved = self._identities.get(eid)
                if (eid in held_ids or self._fill_refs.get(eid, ref) != ref
                        or (saved is not None and saved[:2] != [ref, order])):
                    raise UnreportableOrder("held order {} conflicts with execution {}".format(ref, eid))
                held_ids.add(eid)
                # A further trade of a held order reaches the hold before the binding (ADR 0019).
                if saved is None:
                    self._save_binding(eid, [ref, order, eid not in self._fills])
                    self._unbound.discard(eid)
        for eid, (ref, order, pending) in self._identities.items():
            if not pending and eid not in held_ids:
                continue
            if eid in self._fills:
                if pending:
                    self._save_binding(eid, [ref, order, False])
                continue
            key = (self.client_id, order)
            self._note_order_id(*key)
            self._remember_key(key, ref)
            self._check_key(key, ref)
            first = self._seen.get(_exec_base(eid))
            if first is not None or eid in self._acknowledged:
                if (first is None or first != self._acknowledged.get(eid) or first not in self._fills
                        or self._fill_refs[first] != ref):
                    raise UnreportableOrder("pending execution {} conflicts with original {}; "
                                            "check the correction in IBKR (docs/manual/paper-trading.md)".format(
                                                eid, first))
                if first in self._unbound:
                    self._save_binding(first, [ref, order, False])
                    self._unbound.remove(first)
                self._resolved_corrections.add(eid)
                if pending:
                    self._save_binding(eid, [ref, order, False])
                continue
            if eid in self._late_fills:
                if self._late_fills[eid] != ref or self._status.get(key) not in TERMINAL:
                    raise UnreportableOrder("execution {} has no matching acknowledged order end".format(eid))
                self._save_binding(eid, [ref, order, False])
                self._seen[_exec_base(eid)] = eid
                continue
            self._awaiting_replay[eid] = key

    def _quantity(self, value, what):
        """Encode exact broker shares under the account policy (ADR 0026, D7-F); never round."""
        try:
            quantity = units(value, self.quantity_scale, what)
            if quantity <= 0:
                raise ValueError("{} must be positive".format(what))
            return quantity
        except ValueError as err:
            raise UnreportableOrder(str(err)) from None

    def _record(self, event_type, legacy_version, payload):
        if self.quantity_scale:
            payload["quantity_scale"] = self.quantity_scale
            return Record(event_type, FILL_FRACTIONAL_VERSION if event_type == FILL_TYPE
                          else LIFECYCLE_FRACTIONAL_VERSION, payload)
        return Record(event_type, legacy_version, payload)

    def _require_lock(self):
        if not self._owns_lock():
            raise UnreportableOrder(
                "this adapter does not hold its exclusive lock (another adapter or relay.py resolve has it, or it "
                "was closed), so the held reports in {} are neither read nor written; stop and check which "
                "adapter is running (docs/manual/paper-trading.md)".format(self._held_path))

    def _ended(self, key):
        """Whether the order key names was journalled as ended in a report the engine is not known to have refused."""
        return self._status.get(key) in TERMINAL and key not in self._refused

    def _journalled_status(self, key, status):
        """Keep the status just journalled for an order; the engine has not refused it."""
        self._status[key] = status
        self._refused.discard(key)

    def _seed(self, record):
        payload = record.payload
        refused = isinstance(record, RefusedRecord)
        if payload.get("account_id") != self.account_id:
            return
        if record.event_type in (LIFECYCLE_TYPE, FILL_TYPE):
            if not report_versions.reads(record.event_type, record.schema_version, payload):
                raise UnreportableOrder(
                    "a journalled {} at version {!r} and quantity_scale {!r} is not at a version this build reads for "
                    "that scale".format(record.event_type, record.schema_version, payload.get("quantity_scale", 0)))
        if record.event_type == BROKER_SNAPSHOT_TYPE:
            for listing in payload["open_orders"]:
                ref = listing.get("client_order_id")
                key = _order_key(listing["broker_order_id"])
                if key is not None and self._ours(key[0], ref):
                    self._remember_key(key, ref)
        elif record.event_type == LIFECYCLE_TYPE:
            key = _order_key(payload.get("order_id"))
            if key is not None:
                self._remember_key(key, payload.get("client_order_id"))
                self._note_order_id(*key)
                try:
                    quantity = shares(payload.get("quantity"), payload.get("quantity_scale", 0))
                except ValueError as err:
                    raise UnreportableOrder(str(err)) from None
                if quantity <= 0:
                    raise UnreportableOrder("journalled order quantity must be positive")
                if refused and self._ended(key) and self._described[key][0] == payload.get("client_order_id"):
                    return
                self._journalled_status(key, payload.get("status"))
                if refused:
                    self._refused.add(key)
                self._described[key] = (payload.get("client_order_id"), payload.get("instrument_id"),
                                        payload.get("side"), quantity,
                                        payload.get("limit_price"))
        elif record.event_type == FILL_TYPE:
            try:
                quantity = shares(payload.get("quantity"), payload.get("quantity_scale", 0))
            except ValueError as err:
                raise UnreportableOrder(str(err)) from None
            if quantity <= 0:
                raise UnreportableOrder("journalled fill quantity must be positive")
            if not refused and payload["fill_id"] not in self._counted:
                # A fill journalled twice (in the engine's log and a reply
                # not yet settled) counts its shares once.
                coid = payload.get("client_order_id")
                self._filled[coid] = self._filled.get(coid, 0) + quantity
                self._counted.add(payload["fill_id"])
            eid, ref = payload["fill_id"], payload["client_order_id"]
            self._fill_refs[eid] = ref
            if eid in self._identities:
                saved, order, _ = self._identities[eid]
                self._note_order_id(self.client_id, order)
                if saved != ref:
                    raise UnreportableOrder("execution {} belongs to {}, not {}".format(eid, saved, ref))
                self._remember_key((self.client_id, order), ref)
            else:
                self._unbound.add(eid)
            self._seen[_exec_base(payload["fill_id"])] = payload["fill_id"]
            self._fills.add(payload["fill_id"])

    def _bind_execution(self, report, pending):
        """Save the binding before accepting a trade and mark it complete after the fill write (ADR 0019)."""
        eid = report.exec_id
        binding = [report.client_order_id, report.broker_order_id, pending]
        previous = self._identities.get(eid)
        if previous is not None and previous[:2] != binding[:2]:
            raise UnreportableOrder("execution {} changed broker identity".format(eid))
        if previous != binding:
            self._save_binding(eid, binding)

    def _save_binding(self, eid, binding):
        """Persist completion even when the fill write survived a stop before this update (ADR 0019)."""
        updated = dict(self._identities)
        updated[eid] = binding
        try:
            self._save_json(self._identity_path, {"account": self.account_id, "client": self.client_id,
                                                  "executions": updated})
        except OSError as err:
            raise UnreportableOrder("cannot save execution {} of {}: {}".format(eid, binding[0], err)) from None
        self._identities = updated

    def _load_held(self):
        """Read the held reports file strictly; a report already journalled (its status seeded) is dropped."""
        try:
            with open(self._held_path, encoding="utf-8") as f:
                entries = json.load(f)
        except FileNotFoundError:
            return
        except ValueError as err:
            raise UnreportableOrder("{} is not JSON: {}; check it against IBKR before starting "
                                    "(docs/manual/paper-trading.md)".format(self._held_path, err)) from None
        if not isinstance(entries, list):
            raise UnreportableOrder("{} is not a list of held reports".format(self._held_path))
        keys = set()
        for n, entry in enumerate(entries, 1):
            key = self._held_entry(entry)
            if key is None or key in keys:
                raise UnreportableOrder("{} entry {} is not a held report as this journal writes one{}; check it "
                                        "against IBKR before starting (docs/manual/paper-trading.md)".format(
                                            self._held_path, n, "" if key is None else " (a second for its order)"))
            keys.add(key)
            # A held terminal report may be its order's only durable record.
            self._note_order_id(*key)
            record = Record(LIFECYCLE_TYPE, entry["record"]["schema_version"], entry["record"]["payload"])
            self._remember_key(key, record.payload["client_order_id"])
            if self._status.get(key) != entry["status"]:
                self._held[key] = (record, entry["status"], frozenset(entry["awaits"]))

    def _held_entry(self, entry):
        """The order key of one held report exactly as this journal writes one, under its account and client ID, else None."""
        if not isinstance(entry, dict) or tuple(sorted(entry)) != HELD_FIELDS:
            return None
        record, awaits = entry["record"], entry["awaits"]
        if (not _is_id(entry["client_id"]) or not _api_order_id(entry["order_id"]) or entry["status"] not in TERMINAL
                or not isinstance(awaits, list) or not awaits
                or not all(isinstance(a, str) and a for a in awaits)
                or not isinstance(record, dict) or tuple(sorted(record)) != RECORD_FIELDS
                or record["event_type"] != LIFECYCLE_TYPE
                or not report_versions.reads(LIFECYCLE_TYPE, record["schema_version"], record["payload"])):
            return None
        key = (entry["client_id"], entry["order_id"])
        payload = record["payload"]
        fields = tuple(sorted(LIFECYCLE_FIELDS + (("quantity_scale",) if self.quantity_scale else ())))
        if (entry["client_id"] != self.client_id or tuple(sorted(payload)) != fields
                or not valid_scale(payload.get("quantity_scale", 0))
                or payload.get("quantity_scale", 0) != self.quantity_scale
                or payload["account_id"] != self.account_id or payload["status"] != entry["status"]
                or _order_key(payload["order_id"]) != key or not _is_text(payload["client_order_id"])
                or not _is_text(payload["instrument_id"]) or payload["side"] not in SIDES.values()
                or not _is_id(payload["quantity"]) or not 0 < payload["quantity"] <= INT64_MAX
                or not _is_price(payload["limit_price"]) or not _is_stamp(payload["occurred_at"])
                or not isinstance(payload["message"], str)):
            return None
        return key

    def _save_held(self, held):
        """Write held as the held reports durably (fsync, atomic replace) before the caller adopts it.

        Only while this adapter holds its lock (UnreportableOrder otherwise,
        nothing written).
        """
        self._require_lock()
        entries = [{"client_id": key[0], "order_id": key[1], "status": status, "awaits": sorted(awaits),
                    "record": {"event_type": record.event_type, "schema_version": record.schema_version,
                               "payload": record.payload}}
                   for key, (record, status, awaits) in sorted(held.items())]
        self._save_json(self._held_path, entries)

    def _save_json(self, path, entries):
        self._require_lock()
        tmp = path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(entries, f, sort_keys=True, separators=(",", ":"), allow_nan=False)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
        fd = os.open(os.path.dirname(os.path.abspath(path)), os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)

    def _release_held(self):
        """Journal each held report whose executions are all journalled, then drop it from the file.

        The journal write comes first: if it fails, the report stays held,
        on disk and here, and the failure stops the run.
        """
        for key in sorted(self._held):
            record, status, awaits = self._held[key]
            if (self._waiting(key) or awaits - self._fills - self._resolved_corrections
                    or self._unbound_for(record.payload["client_order_id"])):
                continue
            self._require_lock()
            self._check_key(key, record.payload["client_order_id"])
            self._sink(record)
            self._journalled_status(key, status)
            del self._held[key]
            self._save_held(self._held)

    def check_overdue(self):
        """Raise UnreportableOrder for an execution whose commission is commission_wait seconds late or more.

        Also for a held report whose executions IBKR has not replayed with
        their commissions within commission_wait of the link being found up
        and reconciled (ready); the wait starts again after a reconnect,
        since IBKR replays its executions on every one.
        """
        if not self.awaiting_commission() and not self._held:
            self._started = None
            return
        now = _utc(self._now(), "receipt time")
        if not (self._held or self._awaiting_replay) or not self._ready():
            self._started = None
        elif self._started is None:
            self._started = now
        recovery = ('its pending binding in {} never cleared: leave the adapter stopped and follow '
                    'docs/runbooks/reconciliation.md, "Recover" (docs/manual/paper-trading.md)'.format(
                        self._identity_path))
        for exec_id, (_, arrived) in self._executions.items():
            if (now - arrived).total_seconds() >= self._commission_wait:
                raise UnreportableOrder(
                    "execution {} has waited {} s or more for IBKR's commission report, without which its fill "
                    "cannot be recorded; check the trade in IBKR; {}".format(exec_id, self._commission_wait, recovery))
        if self._started is not None and (now - self._started).total_seconds() >= self._commission_wait:
            for key, (record, status, awaits) in sorted(self._held.items()):
                missing = sorted((awaits - self._fills - self._resolved_corrections - set(self._executions))
                                 | self._unbound_for(record.payload["client_order_id"]))
                if missing:
                    raise UnreportableOrder(
                        "order {} was reported {} while execution {} waited for its commission, and IBKR has not "
                        "replayed that execution within {} s of the link being up and reconciled: neither can be "
                        "recorded; check the "
                        "order and its trades in IBKR; {}".format(
                            record.payload.get("client_order_id"), status, ", ".join(missing),
                            self._commission_wait, recovery))

            if self._awaiting_replay:
                # A pending binding that never clears fails closed: the adapter stops on
                # every start until it is reconciled; no command clears it (ADR 0019).
                raise UnreportableOrder(
                    "IBKR has not replayed execution {} within {} s of reconciliation, and {}".format(
                        min(self._awaiting_replay), self._commission_wait, recovery))

    def sent(self, record):
        """Remember the request an order was sent as, for a refusal IBKR reports before any openOrder."""
        if not _is_id(record.client_id) or record.client_id != self.client_id:
            raise UnreportableOrder("sent order belongs to another API client")
        self.reserve(record.broker_order_id, record.request)

    def _load_requests(self):
        """Restore the sender's reservations before callbacks, independent of hand-over outcome (ADR 0026 point 2)."""
        try:
            with open(self.request_path, encoding="utf-8") as f:
                data = json.load(f, object_pairs_hook=_unique_fields)
            if (not isinstance(data, dict) or set(data) != {"account", "client", "requests"}
                    or data["account"] != self.account_id or not _is_id(data["client"])
                    or data["client"] != self.client_id or not isinstance(data["requests"], list)):
                raise ValueError("invalid request file")
            latest = {}
            for row in data["requests"]:
                if not isinstance(row, list) or len(row) != 7:
                    raise ValueError("invalid request")
                order, ref, symbol, action, quantity, scale, limit = row
                if (not _api_order_id(order) or (self.client_id, order) in self._requests
                        or not _is_text(ref) or not _is_text(symbol) or not _is_text(action) or action not in SIDES
                        or shares(quantity, scale) <= 0 or not _is_price(limit)):
                    raise ValueError("invalid reserved order")
                request = _Request(ref, symbol, action, shares(quantity, scale), Decimal(str(limit)), scale)
                self._remember_request(order, request)
                latest[ref] = max(order, latest.get(ref, 0))
            # Resends use increasing API numbers. Keep ownership of the earlier
            # numbers, but only the latest can stand in for a missing openOrder.
            for ref, order in latest.items():
                self._broker_keys.setdefault(ref, set()).add((self.client_id, order))
        except FileNotFoundError:
            return
        except (ValueError, OverflowError) as err:
            raise UnreportableOrder("{}: {}".format(self.request_path, err)) from None

    def _remember_request(self, order, request):
        key = (self.client_id, order)
        ref = request.client_order_id
        self._take_order_id(key, ref)
        self._owners[key] = ref
        self._requests[key] = request
        self._note_order_id(*key)

    def reserve(self, order, request):
        """Bind the API number to the release before placement, even if no callback follows (ADR 0019)."""
        ref = request.client_order_id
        if not _api_order_id(order) or request.account_id != self.account_id:
            raise UnreportableOrder("invalid order reservation for {}".format(ref))
        self._remember_request(order, request)
        # A permitted resend supersedes only a reservation with no broker evidence.
        if ref not in self._observed:
            self._broker_keys.pop(ref, None)
        self._broker_keys.setdefault(ref, set()).add((self.client_id, order))
        rows = [[oid, r.client_order_id, r.symbol, r.action, units(r.quantity, r.quantity_scale),
                 r.quantity_scale, float(r.limit_price)] for (_, oid), r in sorted(self._requests.items())]
        self._save_json(self.request_path, {"account": self.account_id, "client": self.client_id, "requests": rows})

    def check_send(self, ref, resend=False):
        """Hold the relay before its hand-over mark while execution identity is outstanding (ADR 0019)."""
        if any(self._identities[eid][0] == ref for eid in self._awaiting_replay.keys() | self._executions.keys()):
            raise NotReconciled("order {} awaits execution or commission replay".format(ref))
        self._require_bound(ref)
        if not resend and ref in self._broker_keys:
            raise UnreportableOrder("order {} already has a broker number; reconcile before sending".format(ref))
        if ref in self._observed or ref in self._fill_refs.values():
            raise UnreportableOrder("order {} already has broker evidence; reconcile before sending".format(ref))

    def _note_order_id(self, client_id, order_id):
        """Count an order ID of this client ID toward the sender's floor, passing each rise to raise_floor."""
        if client_id == self.client_id and order_id > self._highest:
            self._highest = order_id
            if self._raise_floor is not None:
                self._raise_floor(order_id + 1)

    def highest_order_id(self):
        """The highest IBKR order ID of this client ID named by a journalled lifecycle report, a held report, a report from IBKR or a send (0 for none).

        A fill counts when its execution file supplies the broker ID.

        IBKR's API order IDs restart low, so the sender places above this
        (Connection.order_id_floor) and an order ID an earlier run journalled
        in a lifecycle report never reaches IBKR again
        (docs/manual/paper-trading.md, "What can go wrong").
        """
        return self._highest

    def awaiting_commission(self):
        """Whether an execution of this adapter's orders awaits its commission, so its fill is not yet recorded."""
        return bool(self._executions or self._awaiting_replay)

    def executions_seen(self):
        """How many executions of this adapter's orders have been seen (IBKR's replays not counted again)."""
        return len(self._seen)

    def on_record(self, record):
        if isinstance(record, CommissionReport):
            self._on_commission(record)
            self._release_held()
            self.check_overdue()
            return
        if (isinstance(record, ExecutionReport) and record.account_id == self.account_id
                and self._ours(record.client_id, record.client_order_id) and not _api_order_id(record.broker_order_id)):
            raise UnreportableOrder("execution {} has no valid API order ID".format(record.exec_id))
        if isinstance(record, (OpenOrderRecord, OrderStatusReport, ExecutionReport)):
            # IBKR's replay after a connect can name an order of this client
            # that no run read at start journalled: its ID is in the floor
            # before anything else is judged (docs/manual/paper-trading.md).
            self._note_order_id(record.client_id, record.broker_order_id)
        self._release_held()
        self.check_overdue()
        if isinstance(record, OpenOrderRecord):
            self._on_open_order(record)
        elif isinstance(record, OrderStatusReport):
            self._on_status(record)
        elif isinstance(record, ExecutionReport):
            self._on_execution(record)

    def _ours(self, client_id, client_order_id):
        return client_id == self.client_id and bool(client_order_id)

    def _on_open_order(self, record):
        if record.account_id == self.account_id and self._ours(record.client_id, record.client_order_id):
            key = (record.client_id, record.broker_order_id)
            self._take_order_id(key, record.client_order_id)
            described = self._described.get(key)
            if described is not None and described != _figures(record):
                raise UnreportableOrder(
                    "IBKR shows order {} as {}, not as already reported to the engine ({}): a changed order is "
                    "not reported; check the order in IBKR (docs/manual/paper-trading.md)".format(
                        record.client_order_id, _figures(record), described))
            self._remember_key(key, record.client_order_id)
            self._orders[key] = record

    def _take_order_id(self, key, client_order_id):
        """Drop what was kept under an order ID IBKR gave again to another order, once the old order ended.

        Each report is judged against the order the engine released, named
        by its client order ID (ADR 0022; ADR 0026 point 2, "Order
        identity"), not by IBKR's order ID, which IBKR reuses. An order ID
        whose old order has not ended, or holds a report, stops the run.
        """
        described = self._described.get(key)
        old = self._owners.get(key)
        if old is None or old == client_order_id:
            return
        ended = self._ended(key) or (described is not None and self._filled.get(old, 0) >= described[3])
        if key in self._held or not ended:
            raise UnreportableOrder(
                "IBKR gave order ID {} of client {} to order {} while order {}, journalled under it, has not "
                "ended: check both orders in IBKR (docs/manual/paper-trading.md)".format(
                    key[1], key[0], client_order_id, old))
        del self._owners[key]
        for kept in (self._described, self._status, self._orders):
            kept.pop(key, None)
        self._refused.discard(key)
        request = self._requests.get(key)
        if request is not None and request.client_order_id != client_order_id:
            del self._requests[key]

    def _on_status(self, report):
        key = (report.client_id, report.broker_order_id)
        if report.client_id != self.client_id or report.lifecycle is None:
            return
        if report.client_order_id:
            self._take_order_id(key, report.client_order_id)
        # A held terminal report is the order's last status, whatever was
        # journalled before it: only its repeat is passed over.
        if key in self._held and self._held[key][1] == report.lifecycle:
            return
        if key not in self._held and self._status.get(key) == report.lifecycle:
            return
        ended = self._held[key][1] if key in self._held else self._status.get(key)
        if key in self._held or self._ended(key):
            raise UnreportableOrder(
                "IBKR reported order {} of client {} as {} after reporting it {}: an order that ended does not "
                "change; check the order in IBKR and reconcile it (docs/manual/paper-trading.md)".format(
                    report.broker_order_id, report.client_id, report.lifecycle, ended))
        held = self._orders.get(key)
        request = self._requests.get(key)
        if held is not None:
            client_order_id, symbol, action = held.client_order_id, held.symbol, held.action
            quantity, limit = held.quantity, held.limit_price
        elif request is not None:
            client_order_id, symbol, action = request.client_order_id, request.symbol, request.action
            quantity, limit = request.quantity, request.limit_price
        else:
            raise UnreportableOrder("IBKR reported order {} of client {} as {} before showing it, and this "
                                    "adapter did not send it".format(report.broker_order_id, report.client_id,
                                                                     report.lifecycle))
        if report.lifecycle in TERMINAL:
            self._require_bound(client_order_id)
        self._check_key(key, client_order_id)
        if limit is None or limit <= 0 or action not in SIDES:
            raise UnreportableOrder("order {} is not a buy or sell limit order".format(client_order_id))
        record = self._record(LIFECYCLE_TYPE, LIFECYCLE_VERSION, {
            "account_id": self.account_id,
            "client_order_id": client_order_id,
            "order_id": "order:{}:{}".format(report.client_id, report.broker_order_id),
            "instrument_id": symbol,
            "side": SIDES[action],
            "status": report.lifecycle,
            "quantity": self._quantity(quantity, "order quantity"),
            "limit_price": float(limit),
            "occurred_at": _stamp(self._now(), "receipt time"),
            "message": report.reason or "",
        })
        self._described[key] = (client_order_id, symbol, SIDES[action], quantity,
                                float(limit))
        if report.lifecycle in TERMINAL and (awaits := self._waiting(key)):
            held = dict(self._held)
            held[key] = (record, report.lifecycle, awaits)
            try:
                self._save_held(held)
            except OSError as err:
                raise UnreportableOrder(
                    "IBKR reported order {} {} while its execution waited for a commission, and the report could "
                    "not be kept in {} ({}): it would be lost on a stop; check the order in IBKR "
                    "(docs/manual/paper-trading.md)".format(client_order_id, report.lifecycle, self._held_path,
                                                            err)) from None
            self._held = held
            return
        self._sink(record)
        self._journalled_status(key, report.lifecycle)

    def _waiting(self, key):
        """Executions still owed on this order, including those awaiting replay (ADR 0019)."""
        live = frozenset(r.exec_id for r, _ in self._executions.values()
                         if (r.client_id, r.broker_order_id) == key)
        return live.union(eid for eid, saved in self._awaiting_replay.items() if saved == key)

    def _remember_key(self, key, ref):
        """Keep every broker identity for a reference, including conflicting listings (ADR 0019)."""
        if ref:
            self._observed.add(ref)
            self._take_order_id(key, ref)
            self._owners[key] = ref
            self._broker_keys.setdefault(ref, set()).add(key)

    def _check_key(self, key, ref):
        """Require one broker identity in both directions before reporting (ADR 0019)."""
        known = self._broker_keys.get(ref)
        if known and known != {key}:
            raise UnreportableOrder(
                "order {} under {} conflicts with broker orders {}: reconcile in IBKR before "
                "continuing (docs/manual/paper-trading.md)".format(ref, key, sorted(known)))
        self._take_order_id(key, ref)

    def _unbound_for(self, ref):
        return {eid for eid in self._unbound if self._fill_refs[eid] == ref}

    def _require_bound(self, ref):
        """A listing cannot identify a previous execution under the same reference (ADR 0019)."""
        if self._unbound_for(ref):
            raise UnreportableOrder("order {} has an earlier fill with no broker ID; reconcile before "
                                    "continuing".format(ref))

    def _on_execution(self, report):
        if report.account_id != self.account_id or not self._ours(report.client_id, report.client_order_id):
            return
        if report.side not in EXECUTION_SIDES:
            raise UnreportableOrder("execution {} has side {!r}".format(report.exec_id, report.side))
        self._quantity(report.shares, "execution {}".format(report.exec_id))
        base = _exec_base(report.exec_id)
        for eid in self._awaiting_replay:
            if eid != report.exec_id and _exec_base(eid) == base:
                raise UnreportableOrder("execution {} is a correction of pending execution {}, which was "
                                        "never recorded as a fill; reconcile before continuing".format(report.exec_id, eid))
        first = self._seen.get(base)
        if first == report.exec_id:
            if self._fill_refs.get(first, report.client_order_id) != report.client_order_id:
                raise UnreportableOrder("execution {} changed order reference".format(first))
            if first in self._identities:
                self._bind_execution(report, pending=first in self._executions)
            else:
                key = (report.client_id, report.broker_order_id)
                self._check_key(key, report.client_order_id)
                self._remember_key(key, report.client_order_id)
                if first in self._fills:
                    self._bind_execution(report, pending=False)
                    self._unbound.discard(first)
            return
        acknowledged = self._acknowledged.get(report.exec_id)
        if acknowledged is not None:
            if first != acknowledged:
                raise UnreportableOrder(
                    "IBKR reported execution {}, acknowledged as a correction of execution {}, but {}: check the "
                    "order's trades in IBKR and reconcile them (docs/manual/paper-trading.md)".format(
                        report.exec_id, acknowledged,
                        "execution {} was never recorded as a fill".format(acknowledged) if first is None
                        else "the execution first reported under its base is {}".format(first)))
            # The owner acknowledged this correction; the engine keeps the
            # original fill.
            return
        if first is not None:
            raise UnreportableOrder(
                "IBKR reported execution {} as a correction of execution {}; it is not recorded as another fill: "
                "check the order's trades in IBKR and reconcile it (docs/manual/paper-trading.md)".format(
                    report.exec_id, first))
        key = (report.client_id, report.broker_order_id)
        self._require_bound(report.client_order_id)
        self._check_key(key, report.client_order_id)
        # A trade the owner acknowledged stays passed over, even where the
        # engine refused the report that ended its order.
        after = self._late_fills.get(report.exec_id)
        ended = self._ended(key) or (after is not None and self._status.get(key) in TERMINAL)
        if after is not None:
            if not ended or after != report.client_order_id:
                raise UnreportableOrder(
                    "IBKR reported execution {} of order {}, acknowledged as a trade after order {} ended, but {}: "
                    "check the order's trades in IBKR and reconcile them (docs/manual/paper-trading.md)".format(
                        report.exec_id, report.client_order_id, after,
                        "the order is not recorded as ended" if not ended
                        else "it is order {}'s".format(report.client_order_id)))
            # The owner acknowledged this trade; the engine reads no fill on
            # an ended order, so it is left to reconciliation. Seen, so a
            # correction of it still stops.
            self._seen[base] = report.exec_id
            return
        if ended:
            raise UnreportableOrder(
                "IBKR reported execution {} of order {} after the order was recorded as {}: the engine reads no "
                "fill on an order already ended. IBKR replays the day's trades, so the adapter stops again at "
                "every start today until you acknowledge it. Check the order's trades in IBKR, then, with the "
                "adapter stopped, run python3 adapter/ibkr/relay.py acknowledge-late-fill PENDING_FILE --journal "
                "ENGINE_LOG {} --after {} --reason TEXT; the trade is never recorded as a fill, so reconcile the "
                "account (docs/manual/paper-trading.md)".format(
                    report.exec_id, report.client_order_id, self._status[key], report.exec_id,
                    report.client_order_id))
        price = report.price
        if not isinstance(price, Decimal) or not price.is_finite() or price <= 0 or price >= UNSET_FIGURE:
            raise UnreportableOrder("execution {} has price {}; the engine reads a finite price above "
                                    "zero".format(report.exec_id, price))
        if key in self._held and report.exec_id not in self._held[key][2]:
            # The held report now waits for this execution too, on disk
            # before the execution is accepted.
            record, status, awaits = self._held[key]
            held = dict(self._held)
            held[key] = (record, status, awaits | {report.exec_id})
            try:
                self._save_held(held)
            except OSError as err:
                raise UnreportableOrder(
                    "IBKR reported execution {} of order {}, whose {} report is held for its executions, and the "
                    "hold could not be rewritten in {} ({}): the report could be journalled before this fill; "
                    "check the order in IBKR (docs/manual/paper-trading.md)".format(
                        report.exec_id, report.client_order_id, status, self._held_path, err)) from None
            self._held = held
        self._bind_execution(report, pending=True)
        self._remember_key(key, report.client_order_id)
        self._executions[report.exec_id] = (report, _utc(self._now(), "receipt time"))
        self._awaiting_replay.pop(report.exec_id, None)
        self._seen[base] = report.exec_id

    def _notional(self, report):
        """The order's notional (quantity at its limit) if this adapter knows the order, else the execution's."""
        key = (report.client_id, report.broker_order_id)
        known = self._orders.get(key) or self._requests.get(key)
        if known is not None and known.limit_price is not None and known.limit_price > 0:
            return known.quantity * known.limit_price
        return report.shares * report.price

    def _on_commission(self, commission):
        pending = self._executions.get(commission.exec_id)
        if pending is None:
            return
        report = pending[0]
        self._check_key((report.client_id, report.broker_order_id), report.client_order_id)
        amount = commission.commission
        if (commission.currency != BASE_CURRENCY or not isinstance(amount, Decimal) or not amount.is_finite()
                or amount < 0 or amount >= self._notional(report)):
            raise UnreportableOrder("execution {} has commission {} {}; the engine reads a commission of at "
                                    "least zero and below the order's value, in {}".format(
                                        commission.exec_id, amount, commission.currency, BASE_CURRENCY))
        self._sink(self._record(FILL_TYPE, FILL_VERSION, {
            "account_id": self.account_id,
            "client_order_id": report.client_order_id,
            "fill_id": report.exec_id,
            "instrument_id": report.symbol,
            "side": EXECUTION_SIDES[report.side],
            "quantity": self._quantity(report.shares, "execution {}".format(report.exec_id)),
            "price": float(report.price),
            "commission": float(commission.commission),
            "filled_at": _stamp(report.occurred_at, "execution time"),
        }))
        self._bind_execution(report, pending=False)
        self._fills.add(report.exec_id)
        self._filled[report.client_order_id] = self._filled.get(report.client_order_id, 0) + report.shares
        del self._executions[commission.exec_id]


def _api_order_id(value):
    return _is_id(value) and 1 <= value <= MAX_ORDER_ID


def _is_id(value):
    return isinstance(value, int) and not isinstance(value, bool) and value >= 0


def _is_text(value):
    return isinstance(value, str) and bool(value)


def _is_price(value):
    return (isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)
            and value > 0)


def _is_stamp(value):
    """Whether value is a whole-second UTC time as _stamp writes one."""
    if not isinstance(value, str) or not STAMP.fullmatch(value):
        return False
    try:
        datetime.strptime(value, "%Y-%m-%dT%H:%M:%SZ")
    except ValueError:
        return False
    return True


def _figures(record):
    """An OpenOrderRecord's (client order ID, instrument, side, quantity, limit), as a lifecycle report states them."""
    quantity, limit = record.quantity, record.limit_price
    whole = int(quantity) if quantity == quantity.to_integral_value() else quantity
    return (record.client_order_id, record.symbol, SIDES.get(record.action), whole,
            float(limit) if limit is not None else None)
