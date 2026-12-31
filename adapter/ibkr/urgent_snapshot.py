"""The one extra full broker snapshot taken when the engine withholds an urgent margin-alarm sale as stale.

ADR 0026, point 6, note of 2026-12-15: an urgent margin reading during the
session usually finds the latest full broker snapshot too old to size the
sale back to 98%, so the engine withholds it (risk.sale.withheld,
stale-broker-snapshot) with its attempt unspent. It is released only from a
full broker snapshot read at or after the alarm's reading (ADR 0019, amended
2026-12-15). The adapter takes one at once instead of leaving the sale to the
next scheduled one, normally after the close. The engine alone decides the
sale from it; nothing here changes a rule.

The episode is the engine's own record: it opens with the stale withhold of
the urgent risk.margin.alarm, whose snapshot_id names it, and ends when the
alarm changes level or the sale is planned, lapses or is withheld for another
reason (episode). Each gets one extra snapshot:

- The engine's log says whether a full snapshot read at or after the alarm is
  already committed, scheduled or extra: then none is taken.
- The claim file (CLAIM_SUFFIX beside the pending file) names the alarm whose
  extra snapshot was begun, written durably before the read. So a read that
  failed, or that a stop cut off, is never begun again for that alarm, across
  a restart too, and the log says why. The next scheduled full snapshot then
  decides the sale again, and the page the engine's withhold raised stands.

Invariant: the read begins only once the alarm's record and the withhold are
committed in the engine's log. A snapshot's read_at is taken after its values
have downloaded, so one begun earlier could look later than the alarm with
figures from before it.

It belongs to the alarm's own session: it is begun and stamped while the NYSE
is open, on the alarm's New York date. One stamped at or after the close would
be later than that close's own snapshot, which the engine would then refuse as
not following it. An earlier close delivered only after it, its file late, was
already read after the next open, so it is stamped at its read time and
withheld with or without it (AdapterLoop._morning_proof, _not_as_of_close).
It goes as a reconciliation and the broker snapshot of one
reading, with no account.snapshot, so the next reading after the close is
compared with the same previous close as without it: the daily basis
(book_basis). The unexplained-cash basis is the latest reconciliation whose
cash the engine compared and explained, so it moves to this one when that
holds of it, as to a reconnect's. The engine compares cash only when its book
states some; under a Boost book that states none it stays where it was.

The log judged is the run's own. A fresh run starts with the alarm clear and
restores no level, so an episode the run before left open is not this run's:
no margin reading goes to it before its first full snapshot (margin_reading),
and one still urgent then raises a new alarm there, whose sale is sized from
that same snapshot.

While anything is to go first (held) it waits, and is still owed. What it
records is sent in the turn that read it. A later turn or start drops unsent
inputs after the saved-input checks, as for a margin reading. Sent late it
would size a sale from old figures. Only its own two inputs are dropped, known
by type, ID and what _record writes in them together (urgent_input); anything
else whose ID ends as theirs does stops the adapter at the outbox guard, and a
retirement named after one goes to the engine as any retirement does. So a stop between its reconciliation and
itself leaves the reconciliation alone with the engine, as a reconnect's is,
and the sale waits for the next scheduled snapshot.

A read that fails is logged and nothing more. It writes no incomplete-read
record and ends none, so ADR 0025's stops and pages are judged by their own
reads alone. An engine that refuses either input stops the adapter, as any
refusal does (engine_client.EngineRejected): the input stays pending, and
every start asks for it again and stops again until a person settles it.
"""
import json
import logging
import os
from collections import namedtuple

from delivery import market_open, nyse_calendar
from flex import _write_whole
from margin_reading import MARGIN_READING_TYPE, _time
from relay import (LOG_INPUT, OUTBOX_FIELDS, RETIRED_ID, RETIRED_TYPE, OutboxInvalid, _committed_groups,
                   _is_queued_retirement, _is_text)
from snapshot import BROKER_SNAPSHOT_TYPE, RECONCILIATION_TYPE, broker_snapshot_record, reconciliation_record

log = logging.getLogger("ibkr")

CLAIM_SUFFIX = ".urgent-snapshot"
CLAIM_VERSION = 1
# The decisions an episode is read from (internal/event).
ALARM = "risk.margin.alarm"
WITHHELD = "risk.sale.withheld"
PLANNED = "strategy.order.planned"
# The schema versions read here of each record an episode is judged from (internal/event; ADR 0015).
VERSIONS = {ALARM: {1}, WITHHELD: {1}, PLANNED: {1, 2, 3}, BROKER_SNAPSHOT_TYPE: {1, 2, 3}, MARGIN_READING_TYPE: {1}}
# The trigger, reason and level that open one (internal/event target_weight_safety.go).
TRIGGER, STALE, URGENT = "margin-urgent", "stale-broker-snapshot", "urgent"
# How the ID of an extra snapshot's input ends; its reconciliation's ID extends it, as a delivery's does.
ID_SUFFIX = ":urgent-snapshot"
SENT_IDS = (ID_SUFFIX, ID_SUFFIX + ":" + RECONCILIATION_TYPE)
# The snapshot's own statement of why it is stamped at its read time (ADR 0019's snapshot rule).
WHY = "read during the session for a margin-alarm sale withheld as stale (ADR 0019, amended 2026-12-15)"
_NEXT = ("it is not tried again for this alarm: the next scheduled full snapshot decides the sale again, and the "
         "page stands (docs/runbooks/margin-warning.md)")



class UrgentIdentityUnclear(ValueError):
    """A saved input whose type, ID and recorded identity disagree about whether it is an extra snapshot's input."""


def urgent_input(item, where):
    """Whether saved input item is one of the two inputs _record writes for an extra snapshot, as it writes them.

    where is "pending" (an envelope: id, type, schema_version, event_time,
    payload), "outbox" or "staged" (an entry: id, event_type, ...; a stream
    entry's type and payload are its envelope's). An extra snapshot's input
    is known by its type, its ID and _record's own evidence together, never
    by its ID alone: a retirement named after one (relay._is_queued_retirement)
    is not one, and goes to the engine as any retirement does (ADR 0026,
    amended 2026-10-22, "The adapter"). An item named or typed as a
    retirement (relay.RETIRED_ID, relay.RETIRED_TYPE) is judged as a
    retirement only, whatever else it states. It raises UrgentIdentityUnclear,
    and nothing else, for an item with no usable ID, one that states an
    extra snapshot's evidence under another ID, one named or typed
    as a retirement that is not one as retire_order queues it, and one that
    ends as an extra snapshot's input does but is not one as the adapter
    records it: which it is, is a person's to decide (fail closed, AGENTS.md;
    docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    ident = item.get("id")
    if not _is_text(ident):
        raise UrgentIdentityUnclear("it has no usable ID")
    if where == "pending":
        entry = {"id": ident, "event_type": item.get("type"), "schema_version": item.get("schema_version"),
                 "event_time": item.get("event_time"), "payload": item.get("payload")}
        whole = "run" not in item and "envelope" not in item
    else:
        entry = item
        whole = tuple(sorted(item)) == OUTBOX_FIELDS
    head = item.get("envelope") if where != "pending" and isinstance(item.get("envelope"), dict) else entry
    kind = head.get("type") if head is not entry else entry.get("event_type")
    payload = head.get("payload")
    payload = payload if isinstance(payload, dict) else {}
    if not ident.endswith(SENT_IDS):
        reference = payload.get("reconciliation_id")
        if (kind == BROKER_SNAPSHOT_TYPE and payload.get("not_as_of_close") == WHY
                or kind == RECONCILIATION_TYPE and _is_text(reference) and reference.endswith(SENT_IDS)):
            raise UrgentIdentityUnclear("it states an extra full snapshot's identity under an ID that is not one's")
        return False
    if ident.startswith(RETIRED_ID) or kind == RETIRED_TYPE:
        # Named or typed as a retirement, it is judged as one only, never as an extra snapshot's input
        # (relay._queued_retirements: one that is not one as retire_order queues it is a person's to decide).
        if _retirement(entry):
            return False
        raise UrgentIdentityUnclear("it is named or typed as a retirement but is not one as the relay queues it")
    suffix = SENT_IDS[1] if ident.endswith(SENT_IDS[1]) else SENT_IDS[0]
    if whole and len(ident) > len(suffix):
        if suffix == ID_SUFFIX and kind == BROKER_SNAPSHOT_TYPE and payload.get("as_of_close") is False and payload.get(
                "market_open") is True and payload.get("not_as_of_close") == WHY:
            return True
        if suffix != ID_SUFFIX and kind == RECONCILIATION_TYPE and payload.get("reconciliation_id") == ident:
            return True
    raise UrgentIdentityUnclear("it ends as an extra full snapshot's input does but is not one as the adapter records it")


def _retirement(entry):
    """Whether entry is a retirement as retire_order queues one (relay._is_queued_retirement); False if unreadable."""
    try:
        return _is_queued_retirement(entry)
    except (ArithmeticError, LookupError, TypeError, ValueError, AttributeError):
        return False  # an entry its check cannot read is no retirement as retire_order queues one


Episode = namedtuple("Episode", "alarm alarm_at instrument sale answered")
"""A margin-alarm sale withheld as stale and still waiting: the alarm's input ID, when that input was read, the
sale's instrument and client order ID, and whether a full snapshot read at or after the alarm is committed since."""


def episode(groups):
    """The Episode open at the end of groups, the engine log's committed groups (relay._committed_groups), or None.

    ValueError names a record it is judged from whose schema version this
    adapter does not read: never guessed at (ADR 0015; fail closed, AGENTS.md).
    """
    level = alarm = alarm_at = found = None
    for group in groups:
        for _, _, e in group:
            if e["type"] in VERSIONS and e.get("schema_version") not in VERSIONS[e["type"]]:
                raise ValueError("the engine's log holds {} {} at schema version {}, which this adapter does not "
                                 "read".format(e["type"], e["id"], e.get("schema_version")))
        _, kind, envelope = group[0]
        payload = envelope["payload"]
        if found and kind == LOG_INPUT and envelope["type"] == BROKER_SNAPSHOT_TYPE and _read_at(payload) >= alarm_at:
            found = found._replace(answered=True)
        for _, _, decision in group[1:]:
            p = decision["payload"]
            if decision["type"] == ALARM:
                level, alarm, alarm_at, found = p["level"], p["snapshot_id"], _read_at(payload), None
            elif decision["type"] == WITHHELD and _is_sale(p, p.get("trigger"), found):
                if level == URGENT and p.get("trigger") == TRIGGER and p["reason"] == STALE:
                    found = Episode(alarm, alarm_at, p["instrument_id"], p["client_order_id"],
                                    found is not None and found.answered)
                else:
                    found = None
            elif decision["type"] == PLANNED and _is_sale(p, (p.get("sale") or {}).get("trigger"), found):
                found = None
    return found


def _shown(ident):
    """An ID as a stop shows it (relay._shown_name), or "no usable ID"."""
    from relay import _shown_name
    return _shown_name(ident) if _is_text(ident) else "no usable ID"


def _is_sale(payload, trigger, found):
    """Whether a decision is on the urgent alarm's sale: fired by it, or the one withheld under another trigger."""
    return trigger == TRIGGER or found is not None and payload["client_order_id"] == found.sale


def _read_at(payload):
    """When a broker snapshot or margin reading was read, as the engine judges it (its read_at, else its as_of)."""
    return _time(payload.get("read_at") or payload["as_of"])


def _new_york_day(at):
    return at.astimezone(nyse_calendar.NEW_YORK).date()


class UrgentSnapshots:
    """Takes the extra snapshots of one adapter run (see the module). Only the loop's own thread calls it.

    now is the adapter's wall clock and new_id gives an input ID for an event
    type.
    """

    def __init__(self, engine_log_path, claim_path, outbox, pending, now, new_id):
        self._engine_log_path = engine_log_path
        self._claim_path = claim_path
        self._outbox = outbox
        self._pending = pending
        self._now = now
        self._new_id = new_id
        self._judge = True  # whether the engine's log may hold something not judged yet
        self._unjudged = None  # the log's size and time when it last could not be judged
        self._owed = None  # the Episode whose extra snapshot is still to be taken
        self._done = None  # the alarm whose one extra snapshot is settled, taken or not
        self._said = ""  # the last reason said for waiting, or for a log not judged

    def answered(self, envelope, kinds):
        """The engine answered input envelope with decisions of kinds: look at its log again if they bear on this."""
        if {ALARM, WITHHELD} & set(kinds) or self._owed and (
                envelope["type"] == BROKER_SNAPSHOT_TYPE or PLANNED in kinds):
            self._judge = True

    def drop_unsent(self):
        """At start, strike the leftover extra snapshot inputs before the first read."""
        left = [e["id"] for e in self.unsent(self._outbox.load())]
        if left:
            self._outbox.strike_all(left)
            self.dropped(left)

    def unsent(self, entries):
        """Every leftover extra snapshot input but the one awaiting its reply.

        That one was sent, so it is asked for again byte for byte as any
        input is (ADR 0027 section 4). Only an entry urgent_input finds to be
        one is struck: a retirement named after an extra snapshot's input is
        never struck here, since it is checked at IBKR before it is sent, as
        any other (Relay.check_queued_retirement; ADR 0026, amended
        2026-10-22, "The adapter", and its note of 2026-12-26), and struck
        unsent the engine would hold a never-sent order as working. An entry
        it cannot judge, or a pending input with no usable ID beside one it
        would strike, raises relay.OutboxInvalid with nothing struck (fail
        closed, AGENTS.md). The outbox guard refuses both first, so this is
        reached only for an entry appended between the two.
        """
        left = []
        for e in entries:
            try:
                if urgent_input(e, "outbox"):
                    left.append(e)
            except UrgentIdentityUnclear as err:
                raise OutboxInvalid("outbox {} entry {} cannot be judged: {}".format(
                    self._outbox.path, _shown(e.get("id")), err)) from None
        if not left:
            return []
        waiting = self._pending.load()
        if waiting is not None and not (isinstance(waiting, dict) and _is_text(waiting.get("id"))):
            raise OutboxInvalid("the pending input has no usable ID, so no extra full snapshot is struck beside it")
        return [e for e in left if waiting is None or waiting["id"] != e["id"]]

    @staticmethod
    def dropped(ids, committed=()):
        # A long ID can lose its distinguishing suffix when shown. Only the
        # snapshot can release the sale (ADR 0019, amended 2026-12-15).
        repeats = ["{} {}".format("snapshot" if i.endswith(ID_SUFFIX) else "reconciliation", _shown(i))
                   for i in ids if i in committed]
        unsent = [_shown(i) for i in ids if i not in committed]
        if repeats:
            log.info("ibkr extra full snapshot dropped copies already committed: %s", ", ".join(repeats))
        if unsent:
            log.warning("ibkr extra full snapshot dropped unsent: %s was not sent when it was read; %s",
                        ", ".join(unsent), _NEXT)

    def step(self, held, read):
        """Take and record the extra snapshot owed, if one is; True once it is in the outbox, for the caller to send.

        held() says why it may not be read now, "" when it may. read
        (AdapterLoop._session_reading) gives ((reading, marks), "") for the
        instrument named, or (None, why).
        """
        if self._judge:
            if self._awaits_reply():
                return False  # an extra snapshot's input awaits its reply: judged once that is in the log
            self._look()
        owed = self._owed
        if owed is None:
            return False
        now = self._now()
        try:
            over = _new_york_day(now) != _new_york_day(owed.alarm_at) or now >= nyse_calendar.session_close(
                _new_york_day(now))
            why = "" if over or market_open(now) else "the market is not open"
        except nyse_calendar.OutOfRange:
            over, why = True, ""
        if over:
            self._settle("the alarm's session is over")
            return False
        why = why or held()
        if why:
            if why != self._said:
                self._said = why
                log.info("ibkr extra full snapshot for the urgent sale of %s waits: %s", owed.instrument, why)
            return False
        try:
            self._write_claim(owed.alarm)
        except OSError as err:
            self._settle("its start could not be recorded ({}), and unrecorded it could be repeated".format(
                type(err).__name__))
            return False
        log.info("ibkr extra full snapshot begun: the engine withheld the urgent sale of %s as stale (alarm %s)",
                 owed.instrument, owed.alarm)
        found, why = read(owed.instrument)
        why = why or self._record(owed, *found)
        self._settle(why)
        return not why

    def _awaits_reply(self):
        """Whether the pending input's ID ends as an extra snapshot's does, whatever urgent_input says of it.

        A pending input that is not an object, or has no usable ID, raises
        relay.OutboxInvalid: its ID is never suffix-tested (fail closed,
        AGENTS.md). One that ends so but is not an extra snapshot's input, a
        retirement named after one or an entry the guard refuses, holds too:
        nothing is judged until the engine has answered it.
        """
        waiting = self._pending.load()
        if waiting is None:
            return False
        if not isinstance(waiting, dict) or not _is_text(waiting.get("id")):
            raise OutboxInvalid("the pending input has no usable ID")
        return waiting["id"].endswith(SENT_IDS)

    def _look(self):
        """Judge the engine's log: the episode open now, and whether its extra snapshot is still owed.

        A log that cannot be judged is judged again only once it has changed
        (the engine only appends to it), so it is not read whole at every turn.
        """
        try:
            stat = os.stat(self._engine_log_path)
            stamp = (stat.st_ino, stat.st_size, stat.st_mtime_ns)
        except OSError:
            stamp = ("no log",)  # which the read below says
        if stamp == self._unjudged:
            return
        try:
            found = episode(_committed_groups(self._engine_log_path).groups)
        except Exception as err:  # noqa: BLE001 - reads a file only; the loop's own reads of the log stop the adapter
            self._unjudged = stamp
            self._owed = None  # judged from an older log: none is taken on it, and the next judgement says whether one is owed
            why = "the engine's log could not be judged ({}: {})".format(type(err).__name__, err)
            if why != self._said:
                self._said = why
                log.warning("ibkr extra full snapshot: %s; no extra full snapshot is taken until it can be, and it is judged "
                            "again when the log has a new record", why)
            return
        self._judge, self._unjudged, self._said = False, None, ""
        if self._owed is not None and (found is None or found.alarm != self._owed.alarm):
            log.info("ibkr extra full snapshot not taken: the urgent sale of %s no longer waits for one (its alarm "
                     "changed or the sale was decided)", self._owed.instrument)
        self._owed = None
        if found is None or found.alarm == self._done:
            return
        self._owed = found
        if found.answered:
            self._settle("a full snapshot read after the alarm is already with the engine and the sale still waits")
            return
        claimed, why = self._claimed()
        if why:
            # It may name this alarm, so this one counts as begun; written afresh, it leaves the next its own.
            try:
                self._write_claim(found.alarm)
            except OSError:
                pass
            self._settle("the record of the last one begun cannot be read ({}), so this one may have been "
                         "taken".format(why))
        elif claimed == found.alarm:
            self._settle("it was already begun before this start, and no snapshot of it reached the engine")

    def _settle(self, why):
        """The owed episode's one extra snapshot is taken, or for why never will be."""
        owed, self._owed, self._said = self._owed, None, ""
        self._done = owed.alarm
        if why:
            log.warning("ibkr extra full snapshot for the urgent sale of %s not sent: %s; %s", owed.instrument, why,
                        _NEXT)

    def _record(self, owed, reading, marks):
        """Put reading's reconciliation and broker snapshot in the outbox in one write; why not, "" once they are."""
        if reading.as_of < owed.alarm_at:
            return "IBKR dated it before the alarm's reading"
        # IBKR's stamp, taken after the read, is judged again: the step's own clock check came before it.
        if _new_york_day(reading.as_of) != _new_york_day(owed.alarm_at):
            return "IBKR dated it on a later New York date than the alarm's reading"
        if not market_open(reading.as_of):
            return "it was read outside the session"
        snapshot_id = self._new_id(BROKER_SNAPSHOT_TYPE) + ID_SUFFIX
        reconciliation_id = snapshot_id + ":" + RECONCILIATION_TYPE
        # The engine classifies the reading against its book before it sizes a sale from it, as a delivery's order is.
        records = ((reconciliation_id, reconciliation_record(reading, reconciliation_id)),
                   (snapshot_id, broker_snapshot_record(reading, True, marks, why=WHY)))
        try:
            self._outbox.extend([{"id": i, "event_type": r.event_type, "schema_version": r.schema_version,
                                  "event_time": r.payload["as_of"], "payload": r.payload} for i, r in records])
        except OSError as err:
            return "it could not be recorded ({})".format(type(err).__name__)
        log.info("ibkr extra full snapshot read_at=%s recorded for the engine id=%s", records[1][1].payload["read_at"],
                 snapshot_id)
        return ""

    def _claimed(self):
        """(the alarm whose extra snapshot was last begun, None for none, why the claim file cannot be read)."""
        try:
            with open(self._claim_path, encoding="utf-8") as f:
                claim = json.load(f)
            if not isinstance(claim, dict) or claim.get("version") != CLAIM_VERSION or not isinstance(
                    claim.get("alarm"), str):
                return None, "not as the adapter writes it"
            return claim["alarm"], ""
        except FileNotFoundError:
            return None, ""
        except (OSError, ValueError) as err:
            return None, type(err).__name__

    def _write_claim(self, alarm):
        _write_whole(self._claim_path, json.dumps({"version": CLAIM_VERSION, "alarm": alarm}) + "\n")
