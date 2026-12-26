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
records is sent in the turn that read it; one still in the outbox at a later
turn or start is dropped (drop_unsent), as a margin reading is: sent late it
would size a sale from old figures. So a stop between its reconciliation and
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
from relay import LOG_INPUT, RETIRED_ID, RETIRED_TYPE, _committed_groups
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
        """Strike an extra snapshot an earlier turn or start left in the outbox, but an input awaiting its reply.

        That one was sent, so it is asked for again byte for byte as any
        input is (ADR 0027 section 4). A retirement named after an extra
        snapshot's input ends as its ID does, but is never struck here: it is
        checked at IBKR before it is sent, as any other (Relay.check_queued_retirement;
        ADR 0026, amended 2026-10-22, "The adapter", and its note of
        2026-12-26), and struck unsent the engine would hold a never-sent
        order as working (fail closed, AGENTS.md).
        """
        left = [e["id"] for e in self._outbox.load()
                if e["id"].endswith(SENT_IDS) and e["event_type"] != RETIRED_TYPE and not e["id"].startswith(RETIRED_ID)]
        if not left:
            return
        waiting = self._pending.load()
        left = [i for i in left if waiting is None or waiting.get("id") != i]
        if left:
            self._outbox.strike_all(left)
            log.warning("ibkr extra full snapshot dropped unsent: %s was not sent when it was read; %s",
                        ", ".join(left), _NEXT)

    def step(self, held, read):
        """Take and record the extra snapshot owed, if one is; True once it is in the outbox, for the caller to send.

        held() says why it may not be read now, "" when it may. read
        (AdapterLoop._session_reading) gives ((reading, marks), "") for the
        instrument named, or (None, why).
        """
        if self._judge:
            if (self._pending.load() or {}).get("id", "").endswith(SENT_IDS):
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
