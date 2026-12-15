"""The wait behind a start-up or reconnect read whose positions or cash IBKR did not give, and its episode record.

Rule: ADR 0019 and ADR 0025, amendments of 2026-12-14 (an incomplete
start-up or reconnect read waits and retries when no order is due). The
adapter keeps its link, sends nothing, and reads again after READ_AGAIN_AFTER
(1, 5 and 15 minutes, then every 30 minutes). When an order is due, judged
by the loop at every read (AdapterLoop._order_due), the 2026-10-18 rule
applies instead: three tries, then a stop for a person.

The adapter has no alert path of its own: the reporter delivers every alert
(ADR 0019, "Alerting"). The adapter's part of the 60-minute page and of the
page for a waiting delivery is the episode record, written whole, synced and
then put in place at <pending>.incomplete-read; once written the record is
the page accepted (clarification 4 of the amendments). The reporter pages
from it under its own once-per-key de-dup and keeps its own paged marks.

The record (EPISODE_VERSION 1) is one JSON object with exactly these keys:
  version            1
  started            the episode's first incomplete read, UTC, "...Z"
  start_known        false when an earlier record could not be read, or the
                     wall clock stepped back (it is before the latest read,
                     or the time measured since the start says 60 minutes
                     the wall clock does not), so the 60 minutes may already
                     have passed (page at once)
  attempts           incomplete reads in the episode, 1 or more
  last_read          the latest incomplete read, UTC, "...Z"; never before
                     started or an earlier last_read
  reason             what the latest read left unread
  deliveries_waiting names of the deliveries waiting behind the read, each
                     non-empty; rewritten at once, between reads, when one
                     starts waiting (clarification 3)
  order_due          why an order is due, "" when none is
Readers are strict (read_episode): any other shape is EpisodeInvalid, and a
reader fails closed on it. A restart resumes the record: its start and count
are kept, so the 60 minutes run on and no read is counted twice. The record
is removed when a read completes and is reconciled, and when the adapter
stops for a person (its exit pages through the unit-failure alert).

Invariant: nothing here sends anything to the engine or IBKR; a wait only
postpones a read (ADR 0019: an unavailable balance is not zero).
"""
import json
import logging
import os
from datetime import datetime, timezone

from flex import _sync_directory, _write_whole

log = logging.getLogger("ibkr")

# The seconds after each incomplete read before the next: 1, 5 and 15
# minutes, then the last, 30 minutes, for every later read (ADR 0025,
# amended 2026-12-14).
READ_AGAIN_AFTER = (60.0, 300.0, 900.0, 1800.0)
# The longest single sleep while waiting, so the link is kept and IBKR's
# callbacks are taken between sleeps.
WAIT_SLICE = 1.0
# The seconds a read may stay incomplete before its page (ADR 0025, amended
# 2026-12-14: "60 minutes"); the reporter pages from the record.
PAGE_AFTER = 3600.0
# The episode record's file beside the pending file.
EPISODE_SUFFIX = ".incomplete-read"


# The record's format version (above); a reader refuses any other.
EPISODE_VERSION = 1
_KEYS = frozenset({"version", "started", "start_known", "attempts", "last_read", "reason", "deliveries_waiting",
                   "order_due"})


class EpisodeInvalid(Exception):
    """The episode record exists but is not a whole record of EPISODE_VERSION: fail closed."""


def _stamp(at):
    return at.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")


def _instant(value, key):
    if not isinstance(value, str) or not value.endswith("Z") or value[10:11] != "T":
        raise EpisodeInvalid("{} is not a UTC time ending in Z".format(key))
    try:
        return datetime.fromisoformat(value[:-1] + "+00:00")
    except ValueError:
        raise EpisodeInvalid("{} is not a UTC time".format(key)) from None


def read_episode(path):
    """The episode record at path as a dict, None when there is none; EpisodeInvalid for any other shape."""
    try:
        with open(path, encoding="utf-8") as f:
            text = f.read()
    except FileNotFoundError:
        return None
    except OSError as err:
        raise EpisodeInvalid("unreadable ({})".format(type(err).__name__)) from None
    try:
        record = json.loads(text)
    except ValueError:
        raise EpisodeInvalid("not whole JSON") from None
    if not isinstance(record, dict) or set(record) != _KEYS:
        raise EpisodeInvalid("not an object with exactly the record's keys")
    if type(record["version"]) is not int or record["version"] != EPISODE_VERSION:
        raise EpisodeInvalid("version is not {}".format(EPISODE_VERSION))
    if _instant(record["last_read"], "last_read") < _instant(record["started"], "started"):
        raise EpisodeInvalid("last_read is before started")
    if not isinstance(record["start_known"], bool):
        raise EpisodeInvalid("start_known is not true or false")
    if type(record["attempts"]) is not int or record["attempts"] < 1:
        raise EpisodeInvalid("attempts is not a count of 1 or more")
    if not isinstance(record["reason"], str) or not isinstance(record["order_due"], str):
        raise EpisodeInvalid("reason or order_due is not text")
    if (not isinstance(record["deliveries_waiting"], list)
            or not all(isinstance(d, str) and d for d in record["deliveries_waiting"])):
        raise EpisodeInvalid("deliveries_waiting is not a list of IDs")
    return record



class IncompleteReadWait:
    """One adapter's wait behind incomplete reads: when to read again, and the episode record for the reporter.

    path is the episode record; now the adapter's wall clock (aware);
    monotonic its measured clock, which paces the back-off.
    """

    def __init__(self, path, now, monotonic):
        self._path = path
        self._now = now
        self._monotonic = monotonic
        self._record = None
        self._next_read = None
        # The monotonic time this process takes as the episode's start: its
        # own first read, or for a resumed record the wall time already
        # waited (clarification 4: the wall clock or the measured time).
        self._measured_start = None

    def waiting(self):
        """Whether a read is postponed now: an incomplete read was taken and its back-off has not passed."""
        return self._next_read is not None and self._monotonic() < self._next_read

    def remaining(self):
        """Seconds until the next read may be taken (0 when it may be now)."""
        if self._next_read is None:
            return 0.0
        return max(0.0, self._next_read - self._monotonic())

    def incomplete(self, reason, deliveries=()):
        """Record one incomplete read with no order due and schedule the next read after its back-off.

        deliveries names each delivery waiting behind the read; the
        reporter pages each at once (clarification 3).
        """
        record = self.record(reason, deliveries, "")
        wait = READ_AGAIN_AFTER[min(record["attempts"] - 1, len(READ_AGAIN_AFTER) - 1)]
        self._next_read = self._monotonic() + wait
        log.info("ibkr incomplete read %d of an episode since %s: %s; read again in %gs", record["attempts"],
                 record["started"], reason, wait)

    def record(self, reason, deliveries, order_due):
        """Write the episode record for one incomplete read, durably, and return it.

        The first read of an episode starts it; a record left by an earlier
        run is resumed, keeping its start and count; one that cannot be read
        starts a new episode whose start is unknown (start_known false).
        """
        record = self._resume()
        now = _stamp(self._now())
        if record is None:
            record = {"version": EPISODE_VERSION, "started": now, "start_known": True, "attempts": 0}
            log.warning("ibkr waiting for a complete IBKR reading since %s: %s; nothing is sent until a read is "
                        "complete and reconciled (ADR 0019, ADR 0025, amended 2026-12-14)", now, reason)
        record = dict(record, attempts=record["attempts"] + 1, last_read=now, reason=reason,
                      deliveries_waiting=list(deliveries), order_due=order_due)
        return self._write(record)

    def tick(self, deliveries):
        """Between reads: rewrite the record, counting no read, when a delivery starts waiting or the measured
        time since the start says 60 minutes the wall clock does not (clarifications 3 and 4)."""
        record = self._record
        if record is None:
            return
        grew = not set(deliveries) <= set(record["deliveries_waiting"])
        if grew or self._clock_stepped_back(record):
            self._write(dict(record, deliveries_waiting=list(deliveries)))

    def _clock_stepped_back(self, record):
        """Whether the wall clock is behind the record (start_known still true): before its start or latest read,
        or short of 60 minutes since the start when the measured time is not (clarification 4)."""
        if not record["start_known"]:
            return False
        now = self._now()
        started = _instant(record["started"], "started")
        latest = (self._record or record)["last_read"]  # the read before this one, when there was one
        if now < started or now < _instant(latest, "last_read"):
            return True
        measured = self._monotonic() - self._measured_start
        return measured >= PAGE_AFTER and (now - started).total_seconds() < PAGE_AFTER

    def _write(self, record):
        """Write record whole and durably, first marking its start unknown if the wall clock stepped back; and
        keep last_read from going back, so it is never before the start or an earlier read."""
        if self._measured_start is None:
            waited = (self._now() - _instant(record["started"], "started")).total_seconds()
            self._measured_start = self._monotonic() - max(0.0, waited)
        if self._clock_stepped_back(record):
            log.warning("ibkr the wall clock is behind the incomplete-read record started %s; its start is marked "
                        "unknown, so the reporter pages at once (ADR 0025, amended 2026-12-14)", record["started"])
            record = dict(record, start_known=False)
        for floor in ([self._record["last_read"]] if self._record is not None else []) + [record["started"]]:
            if _instant(record["last_read"], "last_read") < _instant(floor, "last_read"):
                record = dict(record, last_read=floor)
        _write_whole(self._path, json.dumps(record, sort_keys=True, allow_nan=False))
        self._record = record
        return record

    def complete(self):
        """End the episode: a read completed and was reconciled."""
        if self._next_read is not None or os.path.exists(self._path):
            log.info("ibkr complete IBKR reading after waiting; the episode is closed")
        self._clear()

    def stopped(self):
        """End the episode as the adapter stops for a person, so a later start never resumes it."""
        self._clear()

    def _resume(self):
        if self._record is not None:
            return self._record
        try:
            return read_episode(self._path)
        except EpisodeInvalid as err:
            log.error("ibkr incomplete-read record %s is unreadable (%s); a new episode starts whose start is "
                      "unknown, so the reporter pages at once", self._path, err)
            return {"version": EPISODE_VERSION, "started": _stamp(self._now()), "start_known": False,
                    "attempts": 0}

    def _clear(self):
        self._record, self._next_read, self._measured_start = None, None, None
        try:
            os.remove(self._path)
        except FileNotFoundError:
            return
        _sync_directory(os.path.dirname(os.path.abspath(self._path)))
