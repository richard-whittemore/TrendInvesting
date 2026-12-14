"""The wait behind a start-up or reconnect read whose positions or cash IBKR did not give, when no order is due.

Rule: ADR 0019 and ADR 0025, amendments of 2026-12-14 (an incomplete
start-up or reconnect read waits and retries when no order is due). The
adapter keeps its link, sends nothing, and reads again after READ_AGAIN_AFTER
(1, 5 and 15 minutes, then every 30 minutes). It pages once through the
alert path when the read has stayed incomplete for PAGE_AFTER, and at once
for each delivery that starts waiting behind the read. Whether an order is
due is judged by the loop at every read (AdapterLoop._order_due); when one
is, the 2026-10-18 rule applies instead: three tries, then a stop for a
person.

The episode (clarifications 3 and 4 of the amendments) is kept on disk,
written whole and then put in place, so its start and what it has paged
survive reconnects and restarts. A missing, partly written or unreadable
record is a new episode starting now that has not paged, so it pages. A page
is marked sent only after the alert path accepted it. The record is cleared
when a read completes and is reconciled, and when the adapter stops for a
person. A wall-clock step back never extends the 60 minutes: the page is due
when either the wall clock or the time this process measured says so.

Invariant: nothing here sends anything to the engine or IBKR; a wait only
postpones a read (ADR 0019: an unavailable balance is not zero).
"""
import json
import logging
import os
from datetime import datetime, timedelta

log = logging.getLogger("ibkr")

# The seconds after each incomplete read before the next: 1, 5 and 15
# minutes, then the last, 30 minutes, for every later read (ADR 0025,
# amended 2026-12-14).
READ_AGAIN_AFTER = (60.0, 300.0, 900.0, 1800.0)
# How long a read may stay incomplete before the one page of the episode
# (ADR 0025, amended 2026-12-14: 60 minutes).
PAGE_AFTER = timedelta(minutes=60)
# The longest single sleep while waiting, so the link is kept and IBKR's
# callbacks are taken between sleeps.
WAIT_SLICE = 1.0
# The episode record's file beside the pending file.
EPISODE_SUFFIX = ".incomplete-read"


def _stamp(at):
    return at.isoformat().replace("+00:00", "Z")


class IncompleteReadWait:
    """One adapter's wait behind incomplete reads: when to read again, and what to page.

    path is the episode record; now the adapter's wall clock (aware);
    monotonic its measured clock; page(title, body) the alert path, which
    returns true only once it has accepted the page.
    """

    def __init__(self, path, now, monotonic, page):
        self._path = path
        self._now = now
        self._monotonic = monotonic
        self._page = page
        self._record = None
        # (monotonic, seconds since the episode's start) when this process first saw the episode.
        self._seen = None
        self._next_read = None
        self._reads = 0

    def waiting(self):
        """Whether a read is postponed now: an incomplete read was taken and its back-off has not passed."""
        return self._next_read is not None and self._monotonic() < self._next_read

    def remaining(self):
        """Seconds until the next read may be taken (0 when it may be now)."""
        if self._next_read is None:
            return 0.0
        return max(0.0, self._next_read - self._monotonic())

    def incomplete(self, reason, deliveries=()):
        """Record one incomplete read with no order due: schedule the next read and send any page now due.

        deliveries names each delivery waiting behind the read; each is
        paged once, at once (clarification 3).
        """
        record = self._load()
        if self._seen is None:
            started = datetime.fromisoformat(record["started"].replace("Z", "+00:00"))
            self._seen = (self._monotonic(), max(0.0, (self._now() - started).total_seconds()))
            log.warning("ibkr waiting for a complete IBKR reading since %s: %s; nothing is sent until a read is "
                        "complete and reconciled (ADR 0019, ADR 0025, amended 2026-12-14)", record["started"], reason)
        wait = READ_AGAIN_AFTER[min(self._reads, len(READ_AGAIN_AFTER) - 1)]
        self._reads += 1
        self._next_read = self._monotonic() + wait
        log.info("ibkr incomplete read %d of an episode since %s: %s; read again in %gs", self._reads,
                 record["started"], reason, wait)
        if not record["paged"] and self._elapsed(record) >= PAGE_AFTER.total_seconds():
            if self._page("IBKR reading incomplete for 60 minutes",
                          "The adapter has waited since {} for a complete reading of IBKR's account ({}). It keeps "
                          "its link and sends nothing until a read is complete (docs/manual/ibkr-adapter.md, "
                          "\"What can go wrong\").".format(record["started"], reason)):
                record["paged"] = True
                self._save(record)
        for delivery in deliveries:
            if delivery in record["deliveries_paged"]:
                continue
            if self._page("A delivery waits behind an incomplete IBKR reading",
                          "Delivery {} waits for a complete reading of IBKR's account, incomplete since {} ({}). "
                          "Nothing is sent until a read is complete (docs/manual/ibkr-adapter.md, \"What can go "
                          "wrong\").".format(delivery, record["started"], reason)):
                record["deliveries_paged"].append(delivery)
                self._save(record)

    def complete(self):
        """End the episode: a read completed and was reconciled."""
        if self._next_read is not None or os.path.exists(self._path):
            log.info("ibkr complete IBKR reading after waiting; the episode is closed")
        self._clear()

    def stopped(self):
        """End the episode as the adapter stops for a person, so a later start never resumes one already paged."""
        self._clear()

    def _clear(self):
        self._record, self._seen, self._next_read, self._reads = None, None, None, 0
        try:
            os.remove(self._path)
        except FileNotFoundError:
            pass

    def _elapsed(self, record):
        started = datetime.fromisoformat(record["started"].replace("Z", "+00:00"))
        wall = (self._now() - started).total_seconds()
        measured = self._seen[1] + (self._monotonic() - self._seen[0])
        return max(wall, measured)

    def _load(self):
        if self._record is not None:
            return self._record
        try:
            with open(self._path, encoding="utf-8") as f:
                record = json.load(f)
            datetime.fromisoformat(record["started"].replace("Z", "+00:00"))
            if (not isinstance(record.get("paged"), bool) or not isinstance(record.get("deliveries_paged"), list)
                    or not all(isinstance(d, str) for d in record["deliveries_paged"])):
                raise ValueError("fields")
        except FileNotFoundError:
            record = None
        except (ValueError, KeyError, TypeError, AttributeError, OSError) as err:
            log.warning("ibkr incomplete-read record %s is unreadable (%s); a new episode starts now and pages",
                        self._path, type(err).__name__)
            record = None
        if record is None:
            record = {"started": _stamp(self._now()), "paged": False, "deliveries_paged": []}
            self._save(record)
        self._record = record
        return record

    def _save(self, record):
        temporary = self._path + ".tmp"
        with open(temporary, "w", encoding="utf-8") as f:
            json.dump(record, f, sort_keys=True)
            f.flush()
            os.fsync(f.fileno())
        os.replace(temporary, self._path)
