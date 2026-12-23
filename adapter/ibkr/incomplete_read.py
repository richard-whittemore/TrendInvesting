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
  reason             what the latest read left unread; it begins with
                     AFTER_CLOSE while a reading after the close is owed
                     (below)
  deliveries_waiting names of the deliveries waiting behind the read, each
                     non-empty; rewritten at once, between reads, when one
                     starts waiting (clarification 3); a cut-off names
                     none or not yet (both kinds below)
  order_due          why an order is due, "" when none is or when it is not
                     judged: a cut-off of the reading after the close does
                     not judge it, so there "" does not say that none is
Readers are strict (read_episode): any other shape is EpisodeInvalid, and a
reader fails closed on it. A restart resumes the record: its start and count
are kept, so the 60 minutes run on and no read is counted twice. The back-off
runs on too, except in an episode with a cut-off in it (both kinds below),
whose record cannot say which reads were cut off: there it starts again at 1
minute. The record is removed when a read completes and is reconciled, and
when the adapter stops for a person (its exit pages through the unit-failure
alert).

The same record bounds the reading after the close (ADR 0019's snapshot
rule; AdapterLoop._post_close_reading) when it is cut off. A lost link or
an unfinished untagged answer requires reconnection and reconciliation.
A completed final list showing an order both open and finished keeps the
link. In either case the reading is taken again with no back-off and no
limit, so without a record the session would stay undelivered with no one
told (fail closed and tell a person, AGENTS.md). Its reason begins with
AFTER_CLOSE, which is how a restart knows the episode too. Invariant: such
an episode ends only when IBKR finishes a whole reading after the close,
delivered or held by the adapter for a reason of its own, or the adapter
stops for a person; a complete reconcile, start-up or reconnect, never ends
it (reconciled), nor does a wait in which no reading is taken, which shows
nothing of IBKR's answers: the reason then names the wait (no_reading), so
the page says what the adapter waits for. In an adapter that takes no
reading after the close nothing else could end it, so there a complete
reconcile does. An incomplete reconnect read during it belongs to the same
episode, with its own back-off from 1 minute. A cut-off names no delivery
waiting, so it pages at 60 minutes and not at once: one on its own passes
with the next reading (build detail, not ratified text: ADR 0025,
clarification of 2026-12-15, "How it is built").

A reading for the reconciliation owed after a start or reconnect
(AdapterLoop._read_reconciliation) that is cut off the same way is an
incomplete reconnect read too, though every reconcile before it succeeds: it
is recorded (owed_cut_off), read again after the next reconcile with no
back-off, and ends when that reconciliation is recorded for the engine. It
names the deliveries waiting only from the second such cut-off in a row, so
one that recovers does not page at once; the 60 minutes still run from the
first (a departure from the 2026-12-14 amendment's "at once" and its
clarification 3: ADR 0025, clarification of 2026-12-15).
Only a recorded reconciliation or the episode's end breaks the row: a read
that left positions or cash unread has already named its deliveries, and a
cut-off after it keeps naming them. After a restart the record decides: one
that shows such a cut-off or read, or that cannot be read, counts as the
first of the row, so the next cut-off names them (fail closed, AGENTS.md;
what breaks the row and the restart are build detail, not ratified text: the
same clarification, "How it is built"). With an order due it is one of the
three tries of the 2026-12-14 amendment's clarification 1, after which the
adapter stops for a person (AdapterLoop._owed_cut_off).

A cut-off that cannot be recorded stops the adapter, whose exit pages: no
reading is lost, and without the record nobody would be told. A wait whose
name cannot be written is logged as an error, once, and the adapter goes on
and tries again at each step of the wait: a whole record stays on disk
(written whole, then put in place) and keeps the episode's start, so its
page still comes, with or without the wait's name. While an episode is open
the wall clock is judged at every step of the adapter, and through each long
wait to connect, with or without a link (judge_clock), and a step back marks
the start unknown. One whose mark cannot be written is remembered by this run
of the adapter until a record on disk says it; until then the page may be
late by that step. Only the running adapter measures time, so after a restart before the mark is on
disk the page may be late by the step too. A record that cannot be removed is
logged as an error and decides nothing else: a finished reading goes on, and
a stop keeps its own reason. The same run tries the removal again at each good
reconcile (while a reconciliation is owed, once that is recorded) and finished
reading, and its next incomplete read, of either kind, starts an episode of its
own. A restarted adapter cannot tell the record from an open episode's. It
never ends it on a guess, which would start an open episode's 60 minutes again,
but resumes it until what ends an open one of its kind comes, so a page already
sent for its start is not sent again (ADR 0025, "How it is built").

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
# How the reason of an episode that a reading after the close began starts,
# and what joins to it the reason of an incomplete reconnect read since.
AFTER_CLOSE = "the reading after the close "
_SINCE = "; since then, at a start or reconnect: "
# How the reason starts once a reading for the reconciliation owed was cut
# off in the episode; a later incomplete read joins it, so a restart knows
# that the record's count holds cut-offs, which no back-off counts.
OWED_CUT_OFF = "the reconciliation owed after the start or reconnect was cut off: "
# What joins to it the wait in which no reading is taken.
_NO_READING = "; no reading is taken now: "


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
    except UnicodeDecodeError:
        raise EpisodeInvalid("not UTF-8 text") from None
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


def _after_close(record):
    """Whether record's episode waits for a reading after the close, which no reconcile completes."""
    return record["reason"].startswith(AFTER_CLOSE)


def _cut_off_reason(record):
    """The reason of a record that a cut-off began, without what has joined it since: how the reading was cut off."""
    return record["reason"].split(_SINCE)[0].split(_NO_READING)[0]


class IncompleteReadWait:
    """One adapter's wait behind incomplete reads: when to read again, and the episode record for the reporter.

    path is the episode record; now the adapter's wall clock (aware);
    monotonic its measured clock, which paces the back-off. reads_after_close
    says whether this adapter takes readings after the close (a streams
    folder), the only ones that end an episode such a reading began.
    """

    def __init__(self, path, now, monotonic, reads_after_close=True):
        self._reads_after_close = reads_after_close
        self._path = path
        self._now = now
        self._monotonic = monotonic
        self._record = None
        self._next_read = None
        # The monotonic time this process takes as the episode's start: its
        # own first read, or for a resumed record the wall time already
        # waited (clarification 4: the wall clock or the measured time).
        self._measured_start = None
        # The reads of the episode the back-off does not count: those up to
        # the last cut-off or reconcile of one a reading after the close began,
        # and each reconciliation owed that was cut off.
        self._uncounted = 0
        # Whether the last start-up or reconnect read was left unfinished,
        # with the reconciliation owed not recorded since (a good reconcile
        # that still owes one does not count); None until this process
        # knows: till then the record says (_follows_unfinished_read).
        self._unfinished = None
        # Whether the wall clock was found to have stepped back in this
        # episode: kept apart from the record, which may not say it yet when
        # a wait's write was refused (no_reading).
        self._stepped_back = False
        # The refused writes of waits already logged, since a write worked.
        self._refusals_said = set()
        # Whether the record on disk is one this run ended and could not remove: no open episode's.
        self._left_over = False
        # Whether a stop for a person ended the episode, with no record written since.
        self._stopped = False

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
        wait = READ_AGAIN_AFTER[min(record["attempts"] - self._uncounted, len(READ_AGAIN_AFTER)) - 1]
        self._next_read = self._monotonic() + wait
        log.info("ibkr incomplete read %d of an episode since %s: %s; read again in %gs", record["attempts"],
                 record["started"], reason, wait)

    def cut_off(self, what):
        """Record why a reading after the close could not establish one cutoff (ADR 0019).

        It starts an episode or goes on with the one open, and postpones
        nothing. A dropped link must be reconciled before the next read. An
        OSError means it is not recorded: the caller must stop, so the exit
        pages.
        """
        self._put(self._resume(), AFTER_CLOSE + what, (), "")
        self._uncounted = self._record["attempts"]

    def owed_cut_off(self, how, deliveries=(), order_due=""):
        """Record one reading for the reconciliation owed after a start or reconnect that was cut off, how.

        It is an incomplete reconnect read (clarification 3), so in an
        episode a reading after the close began it joins that one.
        deliveries, those waiting behind it, are named only from the second
        in a row (ADR 0025, clarification of 2026-12-15). It
        postpones nothing and leaves the back-off of incomplete as it was:
        the next reading follows the next reconcile. order_due says why an
        order is due, "" when none is; the caller counts the three tries. An
        OSError is the caller's to stop on, as for cut_off.
        """
        self.record(OWED_CUT_OFF + how, deliveries if self._follows_unfinished_read() else (), order_due)
        self._uncounted += 1

    def _follows_unfinished_read(self):
        """Whether the last start-up or reconnect read was left unfinished too, the reconciliation owed
        not recorded since; a good reconcile that still owes one does not count.

        After a restart the record says. One a reading after the close began
        shows such a read only by what joined it (_SINCE), which a
        reconciliation recorded before the restart leaves there; that, and a
        record that cannot be read, count as yes (fail toward a page).
        """
        if self._unfinished is None:
            try:
                record = read_episode(self._path)
            except EpisodeInvalid:
                return True
            return record is not None and (not _after_close(record) or _SINCE in record["reason"])
        return self._unfinished

    def no_reading(self, why):
        """Name in the reason of an open after-close episode the wait, why, in which no reading is taken.

        No read is counted and the start is kept, so the page comes when it
        would have; the next cut-off or reconnect read replaces the wait. It
        is written once per wait, and again only to mark the start unknown
        when the wall clock stepped back (clarification 4). Without such an
        episode, or with a record that cannot be read, nothing is written. A
        failed write is logged once and never raised, unlike cut_off's: a
        whole record stays on disk with the episode's start, so the page
        still comes. The record in memory goes back to the one before the
        write, so it never runs ahead of the disk and the next step of the
        wait tries again.
        """
        if self._left_over:
            return
        try:
            record = self._record if self._record is not None else read_episode(self._path)
        except EpisodeInvalid:
            return  # the reporter says it cannot be read
        if record is None or not _after_close(record):
            return
        reason = _cut_off_reason(record) + _NO_READING + why
        # Judged at every step, so a step back of the wall clock during a long
        # wait, or one a refused write left unmarked, never delays the page.
        if not self._clock_stepped_back(record) and reason == record["reason"]:
            return
        try:
            self._write(dict(record, reason=reason))
        except OSError as err:
            self._record = record
            mark = (" and mark its start unknown, so until a write works the page may be late by the wall clock's step "
                    "back"
                    if self._stepped_back and record["start_known"] else "")
            refusal = (why, type(err).__name__, mark)
            if refusal not in self._refusals_said:
                self._refusals_said.add(refusal)
                log.error("ibkr incomplete-read record %s could not be written (%s) to name the wait (%s)%s; the "
                          "adapter goes on and tries again at each step: a whole record stays, with the episode's "
                          "start, so its page still comes, with or without the wait's name", self._path,
                          type(err).__name__, why, mark)

    def judge_clock(self):
        """Mark the start of the open episode, of either kind, unknown if the wall clock stepped back (clarification 4).
        Returns whether an episode is open, its record readable.

        The adapter calls it at every step and through its long waits,
        whatever the link does, so a step back never waits for a read to be
        seen. It writes only a mark the record does not say yet; it counts no
        read and changes no back-off. A failed write is logged once, never
        raised, and tried again at the next call. With no record, one that
        cannot be read, or one whose episode this run ended and could not
        remove, it does nothing.
        """
        if self._left_over:
            return False
        held = self._record
        try:
            record = held if held is not None else read_episode(self._path)
        except EpisodeInvalid:
            return False  # the reporter says it cannot be read
        if record is None:
            return False
        if not self._clock_stepped_back(record):
            return True
        try:
            self._write(record)
        except OSError as err:
            self._record = held
            refusal = ("the clock", type(err).__name__)
            if refusal not in self._refusals_said:
                self._refusals_said.add(refusal)
                log.error("ibkr incomplete-read record %s could not be written (%s) to mark its start unknown; the "
                          "adapter goes on and tries again at each step: until a write works the page may be late by "
                          "the wall clock's step back", self._path, type(err).__name__)
        if held is None:
            self._record = None  # still an earlier run's record: record() starts its back-off afresh
        return True

    def record(self, reason, deliveries, order_due):
        """Write the episode record for one incomplete start-up or reconnect read, durably, and return it.

        In an episode a reading after the close began, the reason keeps
        naming that reading, so this read's completing does not end it. In
        one with a reconciliation owed cut off, it keeps naming the latest
        such cut-off (OWED_CUT_OFF).
        """
        earlier = self._resume()
        if earlier is not None and (_after_close(earlier) or earlier["reason"].startswith(OWED_CUT_OFF)):
            if self._record is None:
                self._uncounted = earlier["attempts"]  # resumed: the back-off starts again at 1 minute
            if _after_close(earlier) or not reason.startswith(OWED_CUT_OFF):
                reason = _cut_off_reason(earlier) + _SINCE + reason
        self._unfinished = True
        return self._put(earlier, reason, deliveries, order_due)

    def _put(self, record, reason, deliveries, order_due):
        """Count one incomplete read in the episode record (None before the first) and write it.

        The first read of an episode starts it; a record left by an earlier
        run is resumed, keeping its start and count; one that cannot be read
        starts a new episode whose start is unknown (start_known false).
        """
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
        if self._measured_start is None:  # the episode's first read, or a resumed record's first step or read
            self._measured_start = self._monotonic() - max(0.0, (now - started).total_seconds())
        if self._stepped_back:
            return True
        latest = (self._record or record)["last_read"]  # the read before this one, when there was one
        if now < started or now < _instant(latest, "last_read"):
            return True
        measured = self._monotonic() - self._measured_start
        return measured >= PAGE_AFTER and (now - started).total_seconds() < PAGE_AFTER

    def _write(self, record):
        """Write record whole and durably, first marking its start unknown if the wall clock stepped back; and
        keep last_read from going back, so it is never before the start or an earlier read."""
        if self._clock_stepped_back(record):
            if not self._stepped_back:
                log.warning("ibkr the wall clock is behind the incomplete-read record started %s; its start is marked "
                            "unknown, so the reporter pages at once (ADR 0025, amended 2026-12-14)",
                            record["started"])
            self._stepped_back = True
            record = dict(record, start_known=False)
        for floor in ([self._record["last_read"]] if self._record is not None else []) + [record["started"]]:
            if _instant(record["last_read"], "last_read") < _instant(floor, "last_read"):
                record = dict(record, last_read=floor)
        self._record = record  # first, so a failed write loses neither the start nor the count
        self._left_over = self._stopped = False
        _write_whole(self._path, json.dumps(record, sort_keys=True, allow_nan=False))
        self._refusals_said.clear()
        return record

    def reconciled(self):
        """A start-up or reconnect read completed and was reconciled: end the episode, unless it waits for a reading
        after the close. A record that cannot be read may be such a one, so it stays too (fail closed, AGENTS.md):
        the reporter says it cannot be read, and the next incomplete read or complete reading replaces or ends it.
        With no reading after the close ever taken, every episode ends here. A record this run ended and could not
        remove is tried again. A removal that fails, the first or a later one, is logged and stops nothing (ADR 0025,
        "How it is built"). While a reconciliation is still owed the loop does not call this."""
        self._unfinished = False
        if self._left_over:
            self._logged(self._clear)
            return
        if not self._reads_after_close:
            self._logged(self.complete)
            return
        try:
            record = self._record if self._record is not None else read_episode(self._path)
        except EpisodeInvalid as err:
            log.error("ibkr incomplete-read record %s is unreadable (%s); it is kept until a reading after the close "
                      "is complete", self._path, err)
            return
        if record is None or not _after_close(record):
            self._logged(self.complete)
            return
        self._uncounted, self._next_read = record["attempts"], None

    def complete(self):
        """End the episode: the read it waits for is complete (and, at a start or reconnect, reconciled)."""
        if self._next_read is not None or os.path.exists(self._path):
            log.info("ibkr complete IBKR reading after waiting; the episode is closed")
        self._clear()

    def finished(self):
        """End the episode: IBKR finished a reading after the close. A failure never costs the reading."""
        self._logged(self.complete)

    def stopped(self):
        """End the episode as the adapter stops for a person, so a later start never resumes it. A failure never
        replaces the stop's own reason. Called again for the same stop, it does nothing: a removal that failed is
        logged once and not tried again (ADR 0025, "How it is built")."""
        if self._stopped:
            return
        self._stopped = True
        self._logged(self._clear)

    def _logged(self, end):
        try:
            end()
        except OSError as err:
            log.error("ibkr incomplete-read record %s could not be removed (%s), so the reporter may page for an "
                      "episode that is over", self._path, type(err).__name__)

    def _resume(self):
        if self._record is not None:
            return self._record
        if self._left_over:
            return None  # a new episode: the reporter pages once per start, and may have paged for that one
        try:
            return read_episode(self._path)
        except EpisodeInvalid as err:
            log.error("ibkr incomplete-read record %s is unreadable (%s); a new episode starts whose start is "
                      "unknown, so the reporter pages at once", self._path, err)
            return {"version": EPISODE_VERSION, "started": _stamp(self._now()), "start_known": False,
                    "attempts": 0, "reason": ""}

    def _clear(self):
        self._record, self._next_read, self._measured_start, self._uncounted = None, None, None, 0
        self._stepped_back, self._unfinished = False, False
        self._refusals_said.clear()
        self._left_over = True
        try:
            os.remove(self._path)
        except FileNotFoundError:
            self._left_over = False
            return
        self._left_over = False
        _sync_directory(os.path.dirname(os.path.abspath(self._path)))
