"""The run's market-data stream, delivered to the engine through the adapter's outbox, after the broker snapshot.

The data job (adapter/marketdata/tidata.py, its file contract) writes each
run's stream to STREAMS/<run>/<engine>-<last session>.jsonl, where <run> is
the engine's durable log's name without ".log", found by the run's identity
(stream_run): a crash resume, under a new log name with the crashed run's
identity (ADR 0027, the restart model), keeps the folder, and the name, of
the run that began it, so its batch left in the outbox is sent on to it and
any of it the copied log already commits is struck off unsent, as every
committed outbox entry is; a fresh run has its own: one envelope per line, in
delivery order, each file's ``sequence`` a file-local ordinal 1..N, and each
file covering the sessions since the one before it. Only the deliverer
knows the engine's sequence, so it sets each envelope's sequence as it sends
it (loop.AdapterLoop._envelope), stamps its recorded_at with the send time,
and sends every other field as written.

While the link is up and reconciled, the adapter (Deliverer.deliver) picks
up the files of its run it has not delivered, oldest session first, reads
each strictly (read_stream), takes one account reading for the batch's last
session (loop.AdapterLoop._post_close_reading, given that session's close
and each of its bars' official close, last_session) and records, in the
outbox a part at a time (relay.Outbox.extend, _entries; "In parts" below): the reconciliation
of the same reading, for the engine to classify against the book it holds
before the batch's snapshots replace it (ADR 0019: a holding no fill
explains is unexplained, never adopted), then the engine's account.snapshot
and the broker snapshot; in a run's first batch, when the engine holds no
book, the start-of-run reconciliation goes behind the snapshots instead
(ADR 0025 point 5), once the adapter has compared the reading with the
earlier run's last close or the owner's starting book (book_basis): one
that differs, or has nothing to compare with, keeps it ahead, where the
engine, with no book, classifies it unverifiable and halts (ADR 0019 and
ADR 0027, amended 2026-10-18); then every envelope of those files, with each mark
(market.mark.recorded, the bar's official close) just before the last
session's close. The engine therefore journals the account snapshot before
the bars, the mark before the close, and each session's bars before its
close: ADR 0019's snapshot rule (the latest snapshot at or before the
trigger, by journal sequence) and ADR 0021 (a session closes before its
entries are decided). The owner's decision of 2026-10-18 (ADR 0019, ADR
0025 point 5, ADR 0026 point 1, amended) stamps both snapshots as of that
close when the reading stands for it, else at the read time with the
reason (snapshot.py). The outbox then sends each once, in order
(loop.AdapterLoop._drain), every input stamped with its send time as its
recorded time. Each of the adapter's own entries names the run it was read
for, as every stream entry's envelope does, so an earlier run's batch is
never sent to a fresh run.

In parts: every change to the outbox rewrites the whole file under its
lock, each sent input's strike included, so a batch put there whole would
cost each input the length of the batch still unsent, quadratic over a long
warm-up. So the batch's entries are first written, in order, to a staged
file beside the delivery record (StagedBatch, STAGED_SUFFIX), and go into
the outbox CHUNK_ENTRIES at a time: the first part, holding every adapter
entry ahead of the stream, at once, and each next part only once the outbox
holds no entry of any batch, so the order in which the engine reads them is
the batch's own. The delivery record counts the entries put in the outbox
(staged); the work per input is bounded by the part, however long the batch.

Exactly once: before the outbox write, the delivery record (DELIVERED_SUFFIX
beside the pending file, read strictly) names the files, their SHA-256, the
snapshot's input ID and the staged file's SHA-256 and length, marked
queuing; after the first part's write, queued. A stop between
the two leaves it queuing, and the next start looks for the snapshot's ID in
the outbox and among the inputs the engine committed: found, the write was
made (it is one write) and the batch is marked queued, its entries counted
from none; not found, nothing
of it was recorded or sent, and it is queued again from a fresh snapshot
under the same ID. Each later part's count is recorded after its write, so
a stop between the two leaves the count behind and never ahead: that part is
put again once the outbox holds no entry of it, when every entry of it has
been answered or struck off as committed, and the loop strikes each copy off
unsent after checking it is what the engine committed. An entry is never
skipped, and none is sent twice. A file a queued batch names is never queued again, and
the outbox's own rules send nothing twice across a stop (an entry the
engine committed is struck off unsent; one awaiting its reply is asked for
again under its ID, ADR 0027). A new batch waits until every part of the one
before it is in the outbox and no stream entry is
left there, so a partly sent file resumes where it stopped. A batch an
earlier adapter put in the outbox whole (queued, with no staged file) is
taken up as it is; when the outbox holds more than one part of it, the rest
is moved into a staged file once (_stage_rest), and goes on in parts.

A batch not delivered to its run is marked dropped: one a stop left queuing
before its outbox write when a fresh run then started (nothing of it was
recorded or sent), one whose entries a fresh run struck off the outbox
unsent (loop.AdapterLoop._drain, through dropped), and one a fresh run finds
with parts still staged (deliver), whether or not a part of it is still in
the outbox, which the loop then strikes off unsent. Its files are not
delivered: if that run is resumed (a crash resumes the same run, ADR 0027,
under its identity, stream_run),
they are queued for it again behind a fresh snapshot, and any of their
inputs its engine already committed is struck off unsent, as every
committed outbox entry is.

Fail closed (AGENTS.md): every file of a batch is read and checked before
anything of the batch is written. A file that is not as the data job writes
it (JSON shape, envelope fields, a type, schema version or source the data
job does not write, kinds.py, a payload that does not match its hash, an
input ID twice, the file-local sequence not 1..N, or a last line that is not
the close of the session its name gives), one whose run identity
(configuration hash, strategy version, run name) is not the engine's run
now running, one whose first session is not after the last session already
delivered or of the file before it in the batch, and one naming an input
another file of the batch or the outbox names, is refused (StreamRefused),
except a session retraction a later file repeats with the same type,
schema version and payload, as the data job writes each one its calendar
covers into every file: that one is recorded once. Any of these refusals:
nothing of that batch is recorded or sent, and the adapter stops for a
person, naming the file and how to settle it. A run whose stream folder
does not exist yet stops the start: its warm-up has not been written; so do
two folders of one run (stream_run).
"""
import hashlib
import json
import logging
import os
import re
from collections import namedtuple
from datetime import date, datetime, time as clock_time, timedelta, timezone

from relay import (ENVELOPE_VERSION, LOG_INPUT, PAYLOAD_HASH, TIME, ResolveRefused, _committed_groups, _is_count, _is_text,
                   _is_time, head_identity, read_engine_log, run_identity)
from snapshot import ACCOUNT_SNAPSHOT_TYPE, BROKER_SNAPSHOT_TYPE, RECONCILIATION_TYPE, reconciliation_record
from wire import kinds, marketdata_module

log = logging.getLogger("ibkr")

# The delivery record, beside the pending file.
DELIVERED_SUFFIX = ".delivered"
# Beside the delivery record, the entries of the batch being put in the outbox
# a part at a time (StagedBatch), one per line.
STAGED_SUFFIX = ".staged"
# How many of a batch's entries the outbox holds at once: every outbox change
# rewrites the whole file, each sent input's strike included, so a part bounds
# the work per input however long the batch (see the module, "In parts"). A
# batch's first part also holds every adapter entry ahead of its stream.
CHUNK_ENTRIES = 200
# A stream file's name: <engine>-<last session>.jsonl (the data job writes
# boost-YYYY-MM-DD.jsonl); every other name in the folder (the data job's
# temporary *.part file, say) is left alone.
STREAM_FILE = re.compile(r"[a-z][a-z0-9-]*-([0-9]{4}-[0-9]{2}-[0-9]{2})\.jsonl")
# The fields of one envelope as the data job writes it (encode._Stream.add).
STREAM_FIELDS = ("configuration_hash", "correlation_id", "envelope_version", "event_time", "id", "payload",
                 "payload_hash", "recorded_at", "schema_version", "sequence", "source", "strategy_version", "type")
BATCH_FIELDS = ("files", "run", "snapshot", "state")
# A batch this adapter records carries journal_checked: its broker snapshot's reading ran the journal check of the
# close window (loop._journal_fills), so one that stood for a close bounds that check's walk for later readings (ADR
# 0019, amended 2026-10-28). A batch an earlier adapter recorded carries none, and bounds nothing.
JOURNAL_CHECKED = "close-window"
MARKED_BATCH_FIELDS = ("files", "journal_checked", "run", "snapshot", "state")
# A batch put in the outbox in parts carries staged (StagedBatch): how many entries it has, how many of them
# have been put in the outbox at least, and the staged file's SHA-256. A batch an earlier adapter recorded carries
# none: it was put in the outbox whole.
STAGED_FIELDS = ("entries", "queued", "sha256")
BATCH_SHAPES = tuple(tuple(sorted(fields + extra)) for fields in (BATCH_FIELDS, MARKED_BATCH_FIELDS)
                     for extra in ((), ("staged",)))
FILE_FIELDS = ("lines", "name", "sha256")
QUEUING, QUEUED, DROPPED = "queuing", "queued", "dropped"
SHA256 = re.compile(r"[0-9a-f]{64}")
# The regular session opens at 9:30 New York on every NYSE trading day; it
# closes at the calendar's close (4 p.m., 1 p.m. on an early close).
SESSION_OPEN = clock_time(9, 30)
# Boost's stream folder in the data job's streams (STREAMS/boost/<run>/); every
# other is an IRA's, named for its instance (adapter/marketdata/tidata.py).
BOOST = "boost"


# The data job's calendar and table of the inputs it writes, loaded by path
# from the layout the adapter is installed in beside it (provision.sh adapter).
nyse_calendar = marketdata_module("nyse_calendar")
DELIVERED_KINDS = kinds.DELIVERED_KINDS


class StreamRefused(Exception):
    """A stream file, or the run's stream folder, is not one the adapter delivers; it stops for a person."""


class SnapshotRefused(StreamRefused):
    """The account could not be read in full for the broker snapshot within its attempts; nothing is delivered."""


class DeliveryRecordInvalid(ValueError):
    """The delivery record is not as the adapter writes it; the adapter stops before delivering anything."""


PostCloseReading = namedtuple("PostCloseReading", "account broker marks reading unverified", defaults=(False,))
"""One account read for a batch (the adapter's loop.AdapterLoop._post_close_reading): the engine's
account.snapshot, the broker snapshot, and marks: each resolved instrument's mark in instrument order,
then each unresolved instrument's market.mark.unavailable evidence in instrument order (ADR 0026,
amended 2026-10-29), each a snapshot.Record, and the snapshot.AccountReading they were made from.
unverified is set when the engine holds no book and the reading differs from the book it was compared with
(an earlier run's last close or the owner's starting book, book_basis), or has none to compare with: its
reconciliation then goes alone, its snapshots withheld, so the engine classifies it with no book,
unverifiable, and halts, never adopting it (ADR 0019 and ADR 0027, amended 2026-10-18)."""

Stream = namedtuple("Stream", "name session first sha256 envelopes")
"""One stream file read strictly: its file name, its last session (which its name gives and its last line
closes), the first session it closes, the SHA-256 of its bytes and its envelopes."""


def market_open(at):
    """Whether the NYSE regular session was open at the instant at (an aware datetime): the broker snapshot's statement."""
    ny = at.astimezone(nyse_calendar.NEW_YORK)
    day = ny.date()
    if not nyse_calendar.is_trading_day(day):
        return False
    opens = datetime.combine(day, SESSION_OPEN, nyse_calendar.NEW_YORK)
    return opens <= ny < nyse_calendar.session_close(day)


def _settle(path):
    """How a person settles the refused file at path (docs/manual/market-data.md, "What happens to the file").

    Boost's data job writes a file moved out again from its recordings. An
    IRA's never writes one its manifest lists again, and stops while one is
    gone (ADR 0027: an input the engine may have read is never rewritten), so
    only a file the manifest does not list may be moved out; without a
    manifest nothing shows which files the job published. The job's timer may
    list the file between the reading and the move, so one found listed
    afterwards is put back.
    """
    move = "move the file out of the run's stream folder (keep it: it is evidence, never edit it), "
    manual = " (docs/manual/market-data.md, \"What happens to the file\")"
    instance = os.path.basename(os.path.dirname(os.path.dirname(os.path.abspath(path))))
    if instance == BOOST:
        return ("with the adapter stopped, " + move + "run the data job again (sudo systemctl start ti-data.service), "
                "and start the adapter again (sudo systemctl start ti-adapter-boost)" + manual)
    return ("with the adapter stopped, read manifest.json in the file's folder, the data job's list of the files it "
            "published. If manifest.json lists the file, or is missing, do not move it: the data job never writes a "
            "published file again and stops while one is gone, so no step here repairs it; leave the adapter stopped "
            "and get help. Only if manifest.json is there and does not list it, "
            + move + "and read manifest.json again before running anything; if it still does not list the file, run the "
            "data job again (sudo systemctl start ti-data@{0}.service). If it now lists the file, or the job says the "
            "file is missing, put the file back unchanged, leave the adapter stopped and get help; otherwise start the "
            "adapter again (sudo systemctl start ti-adapter@{0})".format(instance) + manual)


def _refused(path, why):
    return StreamRefused("the stream file {} is refused: {}. Nothing from it, or from any file after it, is sent; {}"
                         .format(path, why, _settle(path)))


def read_stream(path, run, configuration_hash, strategy_version):
    """The stream file at path as a Stream, read strictly against the run now running; StreamRefused otherwise."""
    name = os.path.basename(path)
    matched = STREAM_FILE.fullmatch(name)
    try:
        session = date.fromisoformat(matched.group(1)) if matched else None
    except ValueError:
        session = None
    if session is None:
        raise _refused(path, "its name is not <engine>-<session>.jsonl")
    try:
        with open(path, "rb") as f:
            data = f.read()
    except OSError as err:
        raise _refused(path, "it cannot be read ({})".format(err.strerror or err)) from None
    if not data:
        raise _refused(path, "it holds no envelopes")
    if not data.endswith(b"\n"):
        raise _refused(path, "its last line is not complete")
    envelopes, seen = [], set()
    for n, raw in enumerate(data.split(b"\n")[:-1], 1):
        try:
            envelope = json.loads(raw.decode("utf-8"))
        except ValueError:
            raise _refused(path, "line {} is not JSON".format(n)) from None
        why = _envelope_fault(envelope, n)
        if why:
            raise _refused(path, "line {} {}".format(n, why))
        if envelope["id"] in seen:
            raise _refused(path, "line {} names input {} a second time".format(n, envelope["id"]))
        seen.add(envelope["id"])
        for field, want in (("correlation_id", run), ("configuration_hash", configuration_hash),
                            ("strategy_version", strategy_version)):
            if envelope[field] != want:
                raise _refused(path, "it is not this run's: line {} carries {} {!r}, and the engine now runs {!r} "
                                     "(a file the data job wrote for another run or another configuration)".format(
                                         n, field, envelope[field], want))
        envelopes.append(envelope)
    closed = []
    for n, envelope in enumerate(envelopes, 1):
        if (envelope["type"], envelope["schema_version"]) == kinds.SESSION_CLOSED:
            day = _closed_session(envelope["payload"])
            if day is None:
                raise _refused(path, "line {} closes a session with no period_end that can be read".format(n))
            closed.append(day)
    if (envelopes[-1]["type"], envelopes[-1]["schema_version"]) != kinds.SESSION_CLOSED:
        raise _refused(path, "its last line is not a session's close; the data job ends every file with the "
                             "close of its last session")
    if closed[-1] != session:
        raise _refused(path, "its name gives session {}, but its last line closes session {}".format(
            session, closed[-1]))
    return Stream(name, session, closed[0], hashlib.sha256(data).hexdigest(), envelopes)


def _closed_session(payload):
    """The New York date of a session close's period_end, or None if it is not a time with its zone."""
    text = payload.get("period_end")
    if not _is_time(text, TIME):
        return None
    zone = TIME.fullmatch(text).group(2)
    offset = timedelta(0) if zone == "Z" else (1 if zone[0] == "+" else -1) * timedelta(
        hours=int(zone[1:3]), minutes=int(zone[4:6]))
    at = datetime.strptime(text[:19], "%Y-%m-%dT%H:%M:%S").replace(tzinfo=timezone.utc) - offset
    return at.astimezone(nyse_calendar.NEW_YORK).date()


def _envelope_fault(envelope, n):
    """Why line n's envelope is not one the data job writes, or "" when it is."""
    if not isinstance(envelope, dict):
        return "is not a JSON object"
    if tuple(sorted(envelope)) != STREAM_FIELDS:
        return "does not carry exactly the fields {}".format(", ".join(STREAM_FIELDS))
    if not all(_is_text(envelope[k]) for k in ("id", "type", "source", "correlation_id", "strategy_version",
                                                "configuration_hash")):
        return "has an empty or non-text identifying field"
    if envelope["envelope_version"] != ENVELOPE_VERSION or not _is_count(envelope["envelope_version"]):
        return "is not envelope version {}".format(ENVELOPE_VERSION)
    if not _is_count(envelope["schema_version"]):
        return "has no schema version"
    if (envelope["type"], envelope["schema_version"]) not in kinds.KINDS:
        return "is {} version {}, which the data job does not write".format(envelope["type"],
                                                                            envelope["schema_version"])
    if envelope["source"] != kinds.SOURCE:
        return "names source {!r}; the data job writes {!r}".format(envelope["source"], kinds.SOURCE)
    if not all(_is_time(envelope[k], TIME) for k in ("event_time", "recorded_at")):
        return "has an event or recorded time that is not an RFC 3339 time with its zone"
    if envelope["sequence"] != n or not _is_count(envelope["sequence"]):
        return "has sequence {!r}; a file's envelopes are numbered 1, 2, ... in order".format(envelope["sequence"])
    if not isinstance(envelope["payload"], dict):
        return "has a payload that is not a JSON object"
    try:
        raw = json.dumps(envelope["payload"], separators=(",", ":"), allow_nan=False).encode("utf-8")
    except ValueError:
        return "has a payload holding a number JSON cannot carry (NaN or infinity)"
    if (not isinstance(envelope["payload_hash"], str) or not PAYLOAD_HASH.fullmatch(envelope["payload_hash"])
            or hashlib.sha256(raw).hexdigest() != envelope["payload_hash"]):
        return "has a payload that does not match its payload_hash"
    return ""


class DeliveryRecord:
    """The batches of stream files the adapter has recorded in its outbox, oldest first, in a JSON file.

    {"batches": [{"run", "snapshot", "files": [{"name", "sha256", "lines"}],
    "state", "journal_checked", "staged"}]}: the run the files were written for, the input ID of the
    broker snapshot recorded before them, the files in delivery order, and
    QUEUING until the outbox write of its first part is made, then QUEUED; DROPPED for a batch
    not delivered to its run (see the module): its files may be named again
    by a later batch of that run. journal_checked is JOURNAL_CHECKED, absent
    from a batch an earlier adapter recorded. staged is {"entries", "queued",
    "sha256"}: the batch's entries in the staged file (StagedBatch), how many
    of them, from the first, have been put in the outbox at least (a stop
    can leave a part put and not yet counted; see the module, "In parts"),
    and that file's SHA-256; absent from a batch an earlier adapter put in
    the outbox whole. Read strictly: anything else raises
    DeliveryRecordInvalid. Written whole, atomically and synced, only by the
    adapter holding the pending file's lock.
    """

    def __init__(self, path):
        self.path = path

    def load(self):
        try:
            with open(self.path, encoding="utf-8") as f:
                record = json.load(f)
        except FileNotFoundError:
            return []
        except ValueError as err:
            raise self._invalid("it is not JSON ({})".format(err)) from None
        if not isinstance(record, dict) or tuple(sorted(record)) != ("batches",) or not isinstance(
                record["batches"], list):
            raise self._invalid("it is not an object holding only its batches")
        named = set()
        for n, batch in enumerate(record["batches"], 1):
            if (not isinstance(batch, dict) or tuple(sorted(batch)) not in BATCH_SHAPES
                    or batch.get("journal_checked", JOURNAL_CHECKED) != JOURNAL_CHECKED or not _is_text(batch["run"])
                    or not _is_text(batch["snapshot"]) or batch["state"] not in (QUEUING, QUEUED, DROPPED)
                    or not isinstance(batch["files"], list) or not batch["files"]
                    or ("staged" in batch and not _is_staged(batch["staged"]))):
                raise self._invalid("batch {} is not a batch as the adapter records one".format(n))
            if batch["state"] == QUEUING and n != len(record["batches"]):
                raise self._invalid("batch {} is still queuing, but a later batch follows it".format(n))
            # A new batch waits until every part of the one before it is in the outbox (see the module, "In
            # parts"); a dropped batch's parts are never put there.
            if batch["state"] == QUEUED and _remaining(batch) and n != len(record["batches"]):
                raise self._invalid("batch {} still has parts staged, but a later batch follows it".format(n))
            for entry in batch["files"]:
                if (not isinstance(entry, dict) or tuple(sorted(entry)) != FILE_FIELDS
                        or not isinstance(entry["name"], str) or not STREAM_FILE.fullmatch(entry["name"])
                        or not isinstance(entry["sha256"], str) or not SHA256.fullmatch(entry["sha256"])
                        or not _is_count(entry["lines"])):
                    raise self._invalid("batch {} names a file not as the adapter records one".format(n))
                key = (batch["run"], entry["name"])
                if batch["state"] == DROPPED:
                    continue
                if key in named:
                    raise self._invalid("it names {} of run {} twice".format(entry["name"], batch["run"]))
                named.add(key)
        return record["batches"]

    def begin(self, batch):
        """Record batch, about to be written to the outbox, as QUEUING."""
        self._write(self.load() + [dict(batch, state=QUEUING)])

    def mark_queued(self, queued=None):
        """Mark the last batch QUEUED: its (first part's) outbox write was made; queued, when given, counts the
        entries of its staged file put in the outbox."""
        batches = self.load()
        batches[-1] = dict(batches[-1], state=QUEUED)
        if queued is not None:
            batches[-1]["staged"] = dict(batches[-1]["staged"], queued=queued)
        self._write(batches)

    def advance(self, queued):
        """Count queued entries of the last batch's staged file as put in the outbox: its next part was written."""
        batches = self.load()
        batches[-1] = dict(batches[-1], staged=dict(batches[-1]["staged"], queued=queued))
        self._write(batches)

    def restage(self, staged):
        """Name staged, a new staged file's {"entries", "queued", "sha256"}, as the last batch's remaining entries."""
        batches = self.load()
        batches[-1] = dict(batches[-1], staged=staged)
        self._write(batches)

    def mark_dropped(self):
        """Mark the last batch DROPPED: an earlier run's, never written to the outbox."""
        self._mark(DROPPED)

    def drop_queued(self, run):
        """Mark run's last batch DROPPED if it is QUEUED: a fresh run struck its entries off the outbox unsent."""
        batches = self.load()
        last = max((n for n, b in enumerate(batches) if b["run"] == run), default=None)
        if last is None or batches[last]["state"] != QUEUED:
            return False
        batches[last] = dict(batches[last], state=DROPPED)
        self._write(batches)
        return True

    def _mark(self, state):
        batches = self.load()
        batches[-1] = dict(batches[-1], state=state)
        self._write(batches)

    def _invalid(self, why):
        return DeliveryRecordInvalid(
            "the delivery record {} cannot be read: {}. Nothing is delivered: never edit it; restore it from the "
            "backup as it was (docs/manual/market-data.md, \"What happens to the file\")".format(self.path, why))

    def _write(self, batches):
        tmp = self.path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump({"batches": batches}, f, separators=(",", ":"), allow_nan=False)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, self.path)
        fd = os.open(os.path.dirname(os.path.abspath(self.path)), os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)


def _is_staged(staged):
    """Whether staged is a batch's staged field as the adapter records one (DeliveryRecord)."""
    return (isinstance(staged, dict) and tuple(sorted(staged)) == STAGED_FIELDS
            and type(staged["entries"]) is int and staged["entries"] > 0
            and type(staged["queued"]) is int and 0 <= staged["queued"] <= staged["entries"]
            and isinstance(staged["sha256"], str) and SHA256.fullmatch(staged["sha256"]) is not None)


def _remaining(batch):
    """How many entries of batch's staged file are still to be put in the outbox; 0 for a batch put whole."""
    staged = batch.get("staged")
    return staged["entries"] - staged["queued"] if staged else 0


class StagedBatch:
    """The entries of the batch being put in the outbox a part at a time, one JSON text per line, in outbox order.

    Written whole, atomically and synced, before the delivery record names
    it, and never changed after: the record names its SHA-256 and the number
    of its lines, and a part is read only from a file that has both (fail
    closed, AGENTS.md: anything else raises DeliveryRecordInvalid). Each
    read streams the file, so only the part asked for is held in memory.
    One file serves the last batch alone: a new batch waits until every part
    of the one before it is in the outbox and sent.
    """

    def __init__(self, path):
        self.path = path

    def write(self, texts):
        """Write texts (each one entry's JSON, with no line end in it) as the staged file; its record's staged."""
        digest, count = hashlib.sha256(), 0
        tmp = self.path + ".tmp"
        with open(tmp, "wb") as f:
            for text in texts:
                if "\n" in text or "\r" in text:
                    raise ValueError("an entry's text holds a line end; it cannot be staged")
                line = text.encode("utf-8") + b"\n"
                digest.update(line)
                f.write(line)
                count += 1
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, self.path)
        fd = os.open(os.path.dirname(os.path.abspath(self.path)), os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
        return {"entries": count, "queued": 0, "sha256": digest.hexdigest()}

    def read(self, staged, start, count):
        """The entries start .. start+count-1 of the staged file staged names (fewer at its end)."""
        return self._scan(staged, lambda n: start <= n < start + count, lambda entry: entry)

    def ids(self, staged):
        """The input ID of every entry of the staged file staged names, in order, holding only the IDs."""
        return self._scan(staged, lambda n: True, lambda entry: entry["id"])

    def _scan(self, staged, wanted, keep):
        """keep(entry) for each entry whose line number (from 0) is wanted, in one pass that checks the whole file."""
        digest, lines, out = hashlib.sha256(), 0, []
        try:
            with open(self.path, "rb") as f:
                for line in f:
                    digest.update(line)
                    if wanted(lines):
                        try:
                            entry = json.loads(line.decode("utf-8"))
                        except ValueError:
                            raise self._invalid("line {} is not JSON".format(lines + 1)) from None
                        if not isinstance(entry, dict) or not _is_text(entry.get("id")):
                            raise self._invalid("line {} is not an outbox entry".format(lines + 1))
                        out.append(keep(entry))
                    lines += 1
        except FileNotFoundError:
            raise self._invalid("it does not exist") from None
        if digest.hexdigest() != staged["sha256"] or lines != staged["entries"]:
            raise self._invalid("it is not the file of {} entries the delivery record names".format(staged["entries"]))
        return out

    def _invalid(self, why):
        return DeliveryRecordInvalid(
            "the staged batch {} cannot be read: {}. Nothing more of the batch is delivered: never edit it; restore "
            "it and the delivery record from the backup as they were (docs/manual/market-data.md, \"What happens to "
            "the file\")".format(self.path, why))


def _text(entry):
    """An outbox entry's JSON text, as the outbox writes it."""
    return json.dumps(entry, separators=(",", ":"), allow_nan=False)


def run_name(engine_log_path):
    """The log's run name: its durable log's file name without ".log" (TI_RUN)."""
    name = os.path.basename(engine_log_path)
    return name[:-len(".log")] if name.endswith(".log") else name


def stream_run(streams, engine_log_path):
    """The name of the stream folder in streams of the run whose durable log is engine_log_path, found by its identity.

    The data job applies the same rule (adapter/marketdata/tidata.py,
    stream_run). A folder is a run's when the log beside engine_log_path
    named after it (<folder>.log; the run's own log for the folder of its
    own name) has the run's identity (relay.run_identity: its Run approval's
    ID, else its configuration and as-of time). A fresh run's folder bears
    its own name, made by its warm-up. A crash resume runs under a new name
    (a new TI_RUN) and keeps the folder of the run that began it: its log
    begins with a copy of the crashed run's records, its approval included
    (ADR 0027 section 6), so the folder, and every stream envelope's
    correlation id, is the first run's name of a chain of resumes; an
    abandoned resume has no folder and is never taken for it.

    Only the logs of folders are read, and each first by its head
    (relay.head_identity: its first two committed inputs, where a run's
    identity is): a log whose head names another run is read no further,
    and one whose head cannot be read cannot be matched to any run: a
    warning names its folder (an older build's log, or one damaged after its
    run ended) and the start is refused, as below. A log whose head names this run is read whole and strictly. Fail closed
    (StreamRefused, AGENTS.md):

    - this run's log, or a log whose head names this run, cannot be read;
    - a log was skipped, a folder of the run's own name or none: it may be
      this resumed run's own first log, its head damaged, and the run is
      never sent to a warm-up under its new name, nor handed that folder;
    - two folders of the run, its own name's among them: one run's stream
      is never split across two folders;
    - one folder of another name whose log is not the head of this log's
      record hash chain (ADR 0027: engine -resume writes the crashed run's
      records into the new log record for record under the same header, so
      a resume's log begins with that log's committed records, each with
      the same record_hash, in the same order; any other record is not that
      run's), or holds its configuration alone (a second start of a first
      run from the same run.env, with no approval, repeats its
      configuration record hash for hash, so the chain cannot tell them
      apart, and nothing of such a run is kept; ADR 0027: a run that is not
      a crash's resume is a fresh run, with its approval). The record
      hashes compared are recomputed first (relay.log_chain_next,
      LOG_CHAIN_ALGORITHM), in both logs: a stored hash vouches for its
      record only when it is the one the chain gives over it, so a log
      edited after the engine wrote it is refused. The log is read once the
      engine listens, so a resume's copy is then whole.

    With no folder of the run, a log holding no history beyond its
    configuration, approval and operator inputs is a fresh run's before its
    warm-up, and its own name is returned (check then refuses: its warm-up is
    not written); a log already holding committed delivered inputs holds copied
    history, so it is a crash resume whose first run's log is missing, and it
    is refused with that case named, never sent to a warm-up
    (_own_or_resume).
    """
    own = run_name(engine_log_path)
    logs = os.path.dirname(os.path.abspath(engine_log_path))
    candidates = [n for n in (sorted(os.listdir(streams)) if os.path.isdir(streams) else [])
                  if os.path.isdir(os.path.join(streams, n)) and os.path.isfile(os.path.join(logs, n + ".log"))]
    if not candidates:
        return _own_or_resume(streams, logs, engine_log_path, own)
    try:
        mine = _committed_groups(engine_log_path)
        identity = run_identity(engine_log_path)
    except ResolveRefused as err:
        raise StreamRefused("the run's stream folder is found by the run's identity, from its durable log, and "
                            "that log cannot be read: {}".format(err)) from None
    found, chains, skipped = [], {}, []
    for name in candidates:
        if name == own:
            found.append(name)
            continue
        path = os.path.join(logs, name + ".log")
        try:
            head = head_identity(path)
        except ResolveRefused as err:
            skipped.append(name)
            log.warning("ibkr stream folder %s skipped: its log's first records cannot be read, so it cannot be "
                        "matched to any run (%s). Once its run has ended, %s", os.path.join(streams, name), err,
                        move_aside(streams, logs))
            continue
        if head != identity:
            continue
        try:
            chains[name] = _committed_groups(path)
            whole = run_identity(path)
        except ResolveRefused as err:
            raise StreamRefused(
                "the log {} of the stream folder {} names this run in its first records but cannot be read: {}. "
                "Nothing is delivered: restore that log as the engine wrote it (docs/manual/market-data.md, "
                "\"A crash resume\")".format(path, os.path.join(streams, name), err)) from None
        if whole == identity:
            found.append(name)
    if len(found) > 1:
        raise StreamRefused(
            "the run of {} has more than one stream folder: {}. One run's stream is in one folder, made by "
            "its warm-up; nothing is delivered until a person decides which is the run's "
            "(docs/manual/market-data.md, \"A crash resume\")".format(
                engine_log_path, ", ".join(os.path.join(streams, n) for n in found)))
    if skipped:
        raise StreamRefused(
            "nothing is delivered for the run of {}: the logs of {} cannot be matched to any run (their first records cannot "
            "be read): one may be this run's own first log, damaged, so no stream folder is trusted "
            "and no warm-up is to be run for this run's name. If this run is a crash resume, restore its first "
            "run's log from the backup as the engine wrote it; if a log is an old run's, once its run has ended, {}".format(
                engine_log_path, ", ".join(os.path.join(streams, n) for n in skipped), move_aside(streams, logs)))
    if found == [own]:
        return own
    if not found:
        return _own_or_resume(streams, logs, engine_log_path, own)
    earlier = chains[found[0]]
    broken = [(path, chain.chain_break) for path, chain in ((os.path.join(logs, found[0] + ".log"), earlier),
                                                            (engine_log_path, mine))
              if chain.chain_break is not None and chain.chain_break <= len(earlier.record_hashes)]
    if broken:
        raise StreamRefused(
            "the log {} does not follow its record hash chain at record {}: the hash it states is not the one its "
            "records give (LOG_CHAIN_ALGORITHM), so it was changed after the engine wrote it, nothing shows the run "
            "of {} is the crash resume of the run of the stream folder {}, and nothing is delivered. Restore it "
            "from the backup as the engine wrote it; never edit it (docs/manual/market-data.md, \"A crash "
            "resume\")".format(broken[0][0], broken[0][1], engine_log_path, os.path.join(streams, found[0])))
    if len(earlier.groups) < 2:
        why = "that run committed nothing but its configuration"
    elif mine.record_hashes[:len(earlier.record_hashes)] != earlier.record_hashes:
        why = "this log does not begin with that run's {} committed records, record hash for record hash".format(
            len(earlier.record_hashes))
    else:
        return found[0]
    raise StreamRefused(no_whole_copy(engine_log_path, os.path.join(logs, found[0] + ".log"),
                                      os.path.join(streams, found[0]), why))


def move_aside(streams, logs):
    """The remedy for a log that cannot be matched to any run: the data job's warning says the same (tidata.py)."""
    return ("move the folder out of {} and its log out of the engine's log folder {}, "
            "keeping both as evidence in a folder outside both (docs/manual/market-data.md, \"A crash "
            "resume\")".format(streams, logs))


def _own_or_resume(streams, logs, engine_log_path, own):
    """own for a log of a fresh run; StreamRefused for a log that holds history, no folder being found.

    A fresh run's log holds its configuration, its Run approval, if any, and
    any operator input; only committed delivered inputs (the data job's kinds
    and the adapter's broker snapshot, DELIVERED_KINDS) are history, which a
    fresh run's log cannot hold (ADR 0027), so a log holding one is a crash resume whose first run's
    log is not in the engine's log folder, and a warm-up under its new name
    would make the second folder the manual forbids.
    """
    try:
        groups = _committed_groups(engine_log_path).groups
    except ResolveRefused as err:
        raise StreamRefused("the run's stream folder is found by the run's identity, from its durable log, and "
                            "that log cannot be read: {}".format(err)) from None
    history = sum(1 for g in groups
                  if g[0][1] == LOG_INPUT and (g[0][2]["type"], g[0][2]["schema_version"]) in DELIVERED_KINDS)
    if history <= 0:
        return own
    unmatched = sorted(n for n in (os.listdir(streams) if os.path.isdir(streams) else [])
                       if n != own and os.path.isdir(os.path.join(streams, n))
                       and not os.path.isfile(os.path.join(logs, n + ".log")))
    hint = ""
    if unmatched:
        hint = " The stream folder {} has no log beside it: it is likely the first run's.".format(
            ", ".join(os.path.join(streams, n) for n in unmatched))
    raise StreamRefused(
        "the log {} already holds {} committed delivered inputs beyond its configuration; if it is a crash resume of an "
        "earlier run, restore that run's log beside it and start again; do not run a warm-up under this name "
        "(a second stream folder splits one run's stream).{} (docs/manual/market-data.md, \"A crash "
        "resume\")".format(engine_log_path, history, hint))


def no_whole_copy(engine_log, earlier, folder, why):
    """The refusal of a run that shares an earlier run's identity but is not shown to be its crash resume.

    The data job's refusal says the same (adapter/marketdata/tidata.py,
    stream_run): one text names every case that leads to it, each with its
    remedy (docs/manual/market-data.md, "A crash resume").
    """
    return ("the run of {} has the identity of the run of {}, but {}, so nothing shows it is that run's crash resume "
            "and it is never handed that run's stream folder {}. It is one of three cases: a second start of a "
            "first run without a Run approval, from the same configuration and as-of time (stop it and start a "
            "fresh run with its approval and its own warm-up); a resume of a first run that committed only its "
            "configuration (nothing of that run is kept: start a fresh run with its approval and its own "
            "warm-up); or a log that is not a copy of that run's records (not its resume: resume the crashed "
            "run's own log with engine -resume; while the engine is still copying, run this again once it "
            "listens) (docs/manual/market-data.md, \"A crash resume\")".format(engine_log, earlier, why, folder))


class Deliverer:
    """Delivers the stream folder <streams>/<run> of the run whose durable log is engine_log_path (see the module).

    <run> is stream_run's, found at check: the run's own name, or for a
    crash resume the name of the run that began it.

    outbox is the adapter's relay.Outbox; record_path the delivery record's
    file; snapshot() returns the broker snapshot's snapshot.Record, or None
    when it cannot be taken now (the link went during the read, say; nothing
    is then delivered, and the next step tries again), and raises
    SnapshotRefused when it cannot be taken at all; new_id an input ID for
    an event type.
    """

    def __init__(self, streams, record_path, outbox, engine_log_path, snapshot, new_id, wait_reason=lambda: ""):
        self._streams = streams
        # The log's own run name until check finds the run's folder.
        self.run = run_name(engine_log_path)
        self.folder = os.path.join(streams, self.run)
        self.record = DeliveryRecord(record_path)
        self.staged = StagedBatch(record_path + STAGED_SUFFIX)
        self._outbox = outbox
        self._engine_log_path = engine_log_path
        self._snapshot = snapshot
        self._new_id = new_id
        # The last file the "caught up" line named (deliver).
        self._caught_up_said = None
        # wait_reason() says why the last reading for a batch could not be
        # taken (the line the reading logged); the batch being sent and the
        # last waiting outcome stated (_track, settled, _waiting).
        self._wait_reason = wait_reason
        self._tracking = None
        self._waiting_said = None

    def check(self):
        """At start, once the engine listens (its log is whole): the run's stream folder exists and the delivery
        record reads; StreamRefused or DeliveryRecordInvalid."""
        self.run = stream_run(self._streams, self._engine_log_path)
        self.folder = os.path.join(self._streams, self.run)
        if not os.path.isdir(self.folder):
            raise StreamRefused(
                "the run's stream folder {} does not exist: the data job has not written run {}'s warm-up yet. "
                "Run it once (ti-data ... --backfill-from <the configuration's warm_up_start>; "
                "docs/manual/market-data.md, \"The one-time warm-up\"), then start the adapter".format(
                    self.folder, self.run))
        self.record.load()

    def deliver(self):
        """Record the next batch of undelivered files, after a fresh broker snapshot, in the outbox (see the module)."""
        batches = self.record.load()
        if batches and batches[-1]["state"] == QUEUING:
            if not self._finish(batches[-1]):
                return
            batches = self.record.load()
        if batches and batches[-1]["state"] == QUEUED and _remaining(batches[-1]):
            if batches[-1]["run"] == self.run:
                self._next_part(batches[-1])
                return  # the batch's next part goes before any new batch
            # An earlier run's batch with parts never put in the outbox: the
            # run now running is a fresh run with its own stream.
            log.info("ibkr stream batch of run %s left %d inputs unqueued; the engine now runs %s",
                     batches[-1]["run"], _remaining(batches[-1]), self.run)
            self.dropped(batches[-1]["run"])
            batches = self.record.load()
        # Only whether a stream entry is there is kept: the outbox an earlier
        # adapter left whole is parsed again below, so this copy goes first.
        sending = any("envelope" in e for e in self._outbox.load())
        if sending:
            if batches and batches[-1]["state"] == QUEUED and "staged" not in batches[-1]:
                self._stage_rest(batches[-1])
            self.resume()
            return  # a batch is still being sent: the next waits behind it
        delivered = [f["name"] for b in batches if b["run"] == self.run and b["state"] != DROPPED
                     for f in b["files"]]
        latest = max((_session_of(n) for n in delivered), default=None)
        new = sorted((_session_of(n), n) for n in os.listdir(self.folder)
                     if STREAM_FILE.fullmatch(n) and n not in delivered)
        if not new:
            # Said once per file, so the same-day probe can tell a start that
            # is caught up from one still waiting (probe.py): only when every
            # file of the run's folder is delivered and none is in the outbox;
            # a run with nothing delivered yet is never caught up.
            last = max(delivered, key=_session_of) if delivered else None
            if last is not None and self._caught_up_said != last:
                self._caught_up_said = last
                log.info("ibkr stream no new file since %s; caught up", last)
            return
        for session, name in new:
            if latest is not None and session <= latest:
                raise _refused(os.path.join(self.folder, name),
                               "its session {} is not after {}, the last session already delivered".format(
                                   session, latest))
        streams = self._read_batch([name for _, name in new], latest)
        snapshot = self._snapshot(*last_session(streams, self.folder))
        if snapshot is None:
            self._waiting([s.name for s in streams])
            return
        batch = {"run": self.run, "snapshot": self._new_id(BROKER_SNAPSHOT_TYPE),
                 "files": [{"name": s.name, "sha256": s.sha256, "lines": len(s.envelopes)} for s in streams],
                 "journal_checked": JOURNAL_CHECKED}
        entries = _entries(self.run, batch["snapshot"], snapshot, streams, self._holds_book())
        batch["staged"] = self.staged.write(_text(e) for e in entries)
        self.record.begin(batch)
        self._queue_first(batch, entries)

    def waiting(self):
        """Names of the stream's deliveries waiting for the engine, read only: nothing is queued, read from IBKR
        or logged (ADR 0025, amended 2026-12-14, clarification 2: market data waiting for the engine).

        The run's last batch while it is being sent (QUEUING, parts left to
        queue, or entries in the outbox), then each file of the run's folder
        not yet in a batch, oldest session first. DeliveryRecordInvalid or
        OSError when they cannot be read.
        """
        batches = self.record.load()
        names = []
        last = batches[-1] if batches else None
        sending = any("envelope" in e for e in self._outbox.load())
        if last is not None and last["state"] != DROPPED and (last["state"] == QUEUING or sending
                                                              or _remaining(last)):
            names.append("stream batch {} ({})".format(last["snapshot"], ",".join(f["name"] for f in last["files"])))
        elif sending:
            names.append("stream entries in the outbox")
        delivered = {f["name"] for b in batches if b["run"] == self.run and b["state"] != DROPPED for f in b["files"]}
        names += ["stream file " + n for _, n in sorted((_session_of(n), n) for n in os.listdir(self.folder)
                                                        if STREAM_FILE.fullmatch(n) and n not in delivered)]
        return names

    def _queue_first(self, batch, entries):
        """Put a batch's first part in the outbox and mark it QUEUED; its rest waits in the staged file."""
        first = entries[:max(CHUNK_ENTRIES, _head(entries))]
        self._outbox.extend(first)
        self.record.mark_queued(len(first))
        self._track([f["name"] for f in batch["files"]], [e["id"] for e in first], inputs=len(entries),
                    more=len(first) < len(entries))

    def _next_part(self, batch):
        """Put the next part of this run's batch in the outbox once none of its entries is left there.

        The part starts at the entries counted as queued. A stop after a
        part's outbox write and before its count leaves the count behind:
        that part is then put again once the outbox has none of it, every
        entry of it being committed by then (each was sent and answered, or
        struck off as committed), so the loop strikes each off unsent after
        checking it is what the engine holds (loop.AdapterLoop._drain). An
        entry is never left out: the count only moves past a part once its
        write is made.
        """
        self.resume()
        self._finish_move(batch)
        if any(_entry_run(e) is not None for e in self._outbox.load()):
            return  # a part is still being sent
        staged = batch["staged"]
        part = self.staged.read(staged, staged["queued"], CHUNK_ENTRIES)
        self._outbox.extend(part)
        queued = staged["queued"] + len(part)
        self.record.advance(queued)
        log.info("ibkr stream part queued run=%s files=%s entries=%d-%d of %d", self.run,
                 ",".join(f["name"] for f in batch["files"]), staged["queued"] + 1, queued, staged["entries"])
        t = self._tracking
        if t is not None:
            t["ids"].update(e["id"] for e in part)
            t["more"] = queued < staged["entries"]

    def _finish_move(self, batch):
        """Strike off the outbox the entries a stop left both there and in a staged rest (_stage_rest).

        A staged rest is one with none of it queued whose first entry is not
        the batch's own head (its account snapshot, broker snapshot or
        reconciliation, which a batch staged whole begins with). strike_all
        removes every moved entry or none, so its first entry still in the
        outbox means the strike was not made: every staged ID the outbox
        holds is struck off then, in one write under the outbox's lock, and
        goes from the staged file in its parts.
        """
        staged = batch["staged"]
        if staged["queued"] != 0:
            return
        first = self.staged.read(staged, 0, 1)[0]
        head = {batch["snapshot"], _derived(batch["snapshot"], ACCOUNT_SNAPSHOT_TYPE),
                _derived(batch["snapshot"], RECONCILIATION_TYPE)}
        if first["id"] in head:
            return
        held = {e["id"] for e in self._outbox.load()}
        if first["id"] not in held:
            return
        moved = [i for i in self.staged.ids(staged) if i in held]
        self._outbox.strike_all(moved)
        log.info("ibkr stream batch files=%s: %d of its inputs a stop left in the outbox and its staged file struck "
                 "off the outbox, to go a part at a time", ",".join(f["name"] for f in batch["files"]), len(moved))

    def _stage_rest(self, batch):
        """Move the rest beyond one part of a batch an earlier adapter put in the outbox whole into a staged file.

        Only for this run's last batch, QUEUED with no staged file, when the
        outbox holds more than CHUNK_ENTRIES of its entries. The oldest
        CHUNK_ENTRIES stay, the input being sent among them (the loop sends
        a batch's entries oldest first); the rest is copied, each entry's
        text as the outbox holds it (Outbox.load_texts), into the staged
        file, which the record then names, and only then struck off the
        outbox in one write. A stop before the record names it leaves the
        batch as it was, and the move is made again; a stop after, and
        before the strike, leaves the rest both in the outbox and staged,
        and the next step strikes it off before anything more is sent
        (_finish_move). Only each moved entry's ID and text are kept.
        """
        if batch["run"] != self.run:
            return
        texts = self._outbox.load_texts()
        mine = [(e["id"], t) for e, t in texts if _entry_run(e) == batch["run"]]
        del texts
        rest = mine[CHUNK_ENTRIES:]
        del mine
        if not rest or any("\n" in t or "\r" in t for _, t in rest):
            return
        self.record.restage(self.staged.write(t for _, t in rest))
        self._outbox.strike_all([i for i, _ in rest])
        log.info("ibkr stream batch files=%s: %d of its inputs moved from the outbox to its staged file, to go a "
                 "part at a time", ",".join(f["name"] for f in batch["files"]), len(rest))

    def resume(self):
        """Take up a batch a stop left queued with entries unsent, before anything of it is sent again.

        Called at start (loop.AdapterLoop.start), before the input a stop
        left awaiting its reply is asked for again, so that input is counted
        too, even when it is the batch's last; and from deliver(). A move to
        parts a stop left half made is finished first (_finish_move). The batch's
        lines then say resumed=1 and count the inputs still to settle: its
        entries still in the outbox and those still staged. A part a stop left
        written and uncounted is in both, so it is counted twice, and its
        second copies are struck off as committed: answered plus struck is
        still the count stated. The total it was queued with is not
        recorded, and the start that queued it judged the inputs before the
        stop.
        """
        if self._tracking is not None:
            return
        batches = self.record.load()
        last = batches[-1] if batches else None
        if last is None or last["state"] != QUEUED or last["run"] != self.run:
            return
        if _remaining(last):
            # A move a stop left half made holds its entries both in the
            # outbox and staged: finished first, each is counted once.
            self._finish_move(last)
        ids = [e["id"] for e in self._outbox.load() if _entry_run(e) == self.run]
        if ids or _remaining(last):
            self._track([f["name"] for f in last["files"]], ids, resumed=True, inputs=len(ids) + _remaining(last),
                        more=_remaining(last) > 0)

    def _track(self, files, ids, resumed=False, inputs=None, more=False):
        """Say the batch of files is queued as inputs entries (ids, by default), the outbox holding ids now and
        more still to be put there when more is true, and account for each as the loop settles it."""
        self._tracking = {"files": ",".join(files), "ids": set(ids), "inputs": len(ids) if inputs is None else inputs,
                          "answered": 0, "struck": 0, "more": more, "resumed": " resumed=1" if resumed else ""}
        self._waiting_said = None
        log.info("ibkr stream queued run=%s files=%s inputs=%d%s", self.run, self._tracking["files"],
                 self._tracking["inputs"], self._tracking["resumed"])

    def settled(self, entry_id, answered):
        """The loop sent entry_id and the engine answered it (answered true), or struck it off unsent as already
        committed (false). Once every entry of the batch being sent is settled, the batch's one outcome line says
        so, from this accounting alone: the inputs the engine answered and those struck off as committed, which
        together are every input queued. Another input answered meanwhile (a reconciliation, a broker report)
        is no entry of the batch and counts for nothing (the same-day probe judges by this line, probe.py)."""
        t = self._tracking
        if t is None or entry_id not in t["ids"]:
            return
        t["ids"].discard(entry_id)
        t["answered" if answered else "struck"] += 1
        if not t["ids"] and not t["more"]:
            self._tracking = None
            log.info("ibkr stream batch files=%s inputs=%d answered=%d struck=%d%s outcome=delivered reason=every "
                     "input answered or already committed", t["files"], t["inputs"], t["answered"], t["struck"],
                     t["resumed"])

    def _waiting(self, files):
        """Say once, for these files and this reason, that their batch waits for a reading (its outcome so far)."""
        said = (tuple(files), self._wait_reason() or "the account reading could not be taken now")
        if said != self._waiting_said:
            self._waiting_said = said
            log.info("ibkr stream batch files=%s inputs=0 answered=0 struck=0 outcome=waiting reason=%s",
                     ",".join(files), said[1])

    def dropped(self, run):
        """A fresh run struck run's entries off the outbox unsent: its last batch is not delivered (see the module)."""
        t = self._tracking
        if t is not None:
            self._tracking = None
            log.info("ibkr stream batch files=%s inputs=%d answered=%d struck=%d%s outcome=dropped reason=the "
                     "engine now runs another run, so run %s gets it again if resumed", t["files"], t["inputs"],
                     t["answered"], t["struck"], t["resumed"], run)
        if self.record.drop_queued(run):
            log.info("ibkr stream batch of run %s struck off unsent; dropped, so a resumed run %s gets its files "
                     "again", run, run)

    def _read_batch(self, names, latest):
        """The files names of this run, in order, each read strictly and checked against the others (see the module)."""
        engine_log = read_engine_log(self._engine_log_path)
        recorded = {e["id"] for e in self._outbox.load()}
        streams, named, previous = [], {}, latest
        for name in names:
            path = os.path.join(self.folder, name)
            stream = read_stream(path, self.run, engine_log.configuration_hash, engine_log.strategy_version)
            if previous is not None and stream.first <= previous:
                raise _refused(path, "its first session {} is not after {}, the last session before it".format(
                    stream.first, previous))
            for envelope in stream.envelopes:
                if envelope["id"] in named:
                    earlier, first = named[envelope["id"]]
                    if not _repeats(first, envelope):
                        raise _refused(path, "it names input {}, which {} names too".format(envelope["id"], earlier))
                    continue
                if envelope["id"] in recorded:
                    raise _refused(path, "it names input {}, which the outbox already holds".format(envelope["id"]))
                named[envelope["id"]] = (name, envelope)
            streams.append(stream)
            previous = stream.session
        return streams

    def journal_checked_snapshots(self):
        """The input IDs of the broker snapshots whose readings ran the journal check of the close window
        (JOURNAL_CHECKED); none when the record cannot be read, so nothing is taken as checked (fail closed)."""
        try:
            batches = self.record.load()
        except DeliveryRecordInvalid:
            return frozenset()
        return frozenset(b["snapshot"] for b in batches if b.get("journal_checked") == JOURNAL_CHECKED)

    def _holds_book(self):
        """Whether the engine has committed an account snapshot: its book, which a reconciliation is classified against."""
        return any(i.event_type == ACCOUNT_SNAPSHOT_TYPE for i in read_engine_log(self._engine_log_path).inputs)

    def _finish(self, batch):
        """Settle a batch a stop left QUEUING; True once it is QUEUED (or DROPPED, an earlier run's)."""
        recorded = {e["id"] for e in self._outbox.load()}
        # The reconciliation is in every batch, its snapshots withheld when
        # the reading is unverified (_entries), so it marks a batch queued.
        queued_by = (batch["snapshot"], _derived(batch["snapshot"], RECONCILIATION_TYPE))
        committed = {i.id for i in read_engine_log(self._engine_log_path).inputs}
        if not any(i in recorded or i in committed for i in queued_by):
            if batch["run"] != self.run:
                # Never recorded or sent, and its run is not running: the run
                # now running has its own stream from its warm-up.
                log.info("ibkr stream batch of run %s was never queued; dropped, since the engine now runs %s",
                         batch["run"], self.run)
                self.record.mark_dropped()
                return True
            batches = self.record.load()
            delivered = [f["name"] for b in batches[:-1] if b["run"] == self.run and b["state"] != DROPPED
                         for f in b["files"]]
            latest = max((_session_of(n) for n in delivered), default=None)
            streams = self._read_batch([entry["name"] for entry in batch["files"]], latest)
            for entry, stream in zip(batch["files"], streams):
                if stream.sha256 != entry["sha256"]:
                    raise _refused(os.path.join(self.folder, entry["name"]),
                                   "it changed since the adapter recorded it for delivery")
            snapshot = self._snapshot(*last_session(streams, self.folder))
            if snapshot is None:
                self._waiting([s.name for s in streams])
                return False
            entries = _entries(self.run, batch["snapshot"], snapshot, streams, self._holds_book())
            self.record.restage(self.staged.write(_text(e) for e in entries))
            self._queue_first(batch, entries)
            return True
        # Written before the stop: the batch's entries are those of its run
        # still in the outbox (any already committed are struck off as the
        # loop finds them, and counted so). Its first part was put whole, but
        # is counted from none: it is put again only once the outbox has none
        # of it, every entry committed and struck off unsent (_next_part).
        ids = [e["id"] for e in self._outbox.load() if _entry_run(e) == batch["run"]]
        staged = batch.get("staged")
        self.record.mark_queued(0 if staged else None)
        if batch["run"] == self.run:
            rest = staged["entries"] if staged else 0
            self._track([f["name"] for f in batch["files"]], ids, inputs=len(ids) + rest, more=rest > 0)
        return True


def _entry_run(entry):
    """The run an outbox entry of a batch was recorded for: its envelope's, or the adapter entry's own."""
    envelope = entry.get("envelope")
    return envelope.get("correlation_id") if isinstance(envelope, dict) else entry.get("run")


def _head(entries):
    """How many adapter entries lead a batch's entries, ahead of its stream: its first part holds them all."""
    return next((n for n, e in enumerate(entries) if "envelope" in e), len(entries))


def _repeats(first, envelope):
    """Whether envelope is a later file's copy of first that the data job writes again: a retraction, as it was.

    A compact stream's calendar reaches back to the run's base, and every
    file writes each recorded retraction that calendar covers under its
    stable ID (encode.encode), so successive files repeat it. Its type,
    schema version and payload must be first's (its times are each file's
    own); any other input named twice is refused.
    """
    return ((envelope["type"], envelope["schema_version"]) == kinds.RETRACTED
            and (first["type"], first["schema_version"], first["payload"]) == (
                envelope["type"], envelope["schema_version"], envelope["payload"]))


def _session_of(name):
    return date.fromisoformat(STREAM_FILE.fullmatch(name).group(1))


def last_session(streams, folder=""):
    """(close, closes) of a batch's last session: its close (an aware datetime) and each marked instrument's close.

    closes maps each instrument the last file delivers a bar for, in that
    session, to the bar's raw close: the price the backtest marks at, which
    the adapter states as the mark (the owner's decision of 2026-10-18; ADR
    0026 point 1, amended). A bar with no raw close that is a positive number
    is refused, as a file not as the data job writes it (StreamRefused).

    A compact IRA stream (docs/manual/market-data.md, "A job for the IRAs")
    carries bars only for SPY, IEF, SHY and the holdings; on a decision
    session it carries each ranked member's close history instead, and the
    momentum engine values a pick at that member's universe row close, the
    same unadjusted close its bar would carry (internal/targetweight,
    rankedMembers). Every order it plans needs a mark as of the close, or the
    risk gate refuses it (missing-mark; ADR 0026 point 3), and a stock newly
    picked has no bar. So each member with a close history ending at the last
    session is marked too, at its row in that session's universe snapshot; a
    member with its own bar keeps the bar's close (the engine checks the two
    agree). A history whose member has no row in the session's universe is
    refused (StreamRefused): the data job writes histories only for members
    ranked from that universe. Boost's stream carries no history, so its
    closes are its bars' alone, as before.
    """
    last = streams[-1]
    path = os.path.join(folder, last.name)
    closes, histories, universe = {}, [], None
    for envelope in last.envelopes:
        payload = envelope["payload"]
        kind = (envelope["type"], envelope["schema_version"])
        if kind == kinds.HISTORY and payload.get("session") == last.session.isoformat():
            if not _is_text(payload.get("instrument_id")):
                raise _refused(path, "its close history {} names no instrument".format(envelope["id"]))
            histories.append(payload["instrument_id"])
            continue
        if kind == kinds.UNIVERSE and payload.get("session") == last.session.isoformat():
            rows = payload.get("rows")
            universe = {r.get("instrument_id"): r.get("close") for r in rows if isinstance(r, dict)} \
                if isinstance(rows, list) else {}
            continue
        if kind != kinds.BAR or _closed_session(payload) != last.session:
            continue
        raw = payload.get("raw")
        price = raw.get("close") if isinstance(raw, dict) else None
        if not _is_price(price) or not _is_text(payload.get("instrument_id")):
            raise _refused(path, "its bar {} carries no instrument and raw close the mark can be taken from".format(
                envelope["id"]))
        closes[payload["instrument_id"]] = price
    for instrument in histories:
        if instrument in closes:
            continue
        price = (universe or {}).get(instrument)
        if not _is_price(price):
            raise _refused(path, "its close history for {} ends at {}, but that session's universe snapshot gives it "
                                 "no positive close the mark can be taken from".format(instrument, last.session))
        closes[instrument] = price
    return nyse_calendar.session_close(last.session), closes


def _is_price(value):
    return isinstance(value, (int, float)) and not isinstance(value, bool) and value > 0


def _derived(snapshot_id, event_type, instrument=""):
    """The input ID of a batch's account snapshot, reconciliation or mark: its broker snapshot's, extended."""
    return "{}:{}{}".format(snapshot_id, event_type, ":" + instrument if instrument else "")


def _entries(run, snapshot_id, reading, streams, book):
    """The outbox entries of one batch, each naming the run it was read for (see the module).

    The reconciliation of the same read, then the engine's account.snapshot
    and the broker snapshot, when the engine holds a book (book true): the
    engine classifies the reading against the book it holds and this run's
    fills since before the new snapshot replaces it, so holdings no fill
    explains are unexplained (ADR 0019's Degraded or Halted path), never
    adopted. With no book yet, the account.snapshot, the broker snapshot,
    then the start-of-run reconciliation (ADR 0025 point 5), once the
    adapter found the reading to be the earlier run's last close or the
    owner's starting book adjusted by the fills since. A reading that is
    not (reading.unverified) sends its reconciliation alone, its snapshots
    withheld: the engine, with no book, classifies it unverifiable and
    halts on it, and no account.snapshot of a reading never checked is
    committed, so the halted run's latest snapshot, which a fresh run's
    first reading is compared with (book_basis), is never IBKR's unchecked
    book (ADR 0019, amended 2026-10-18: IBKR's book is never adopted
    unchecked). Then every
    envelope of each file in order, with each mark just before the last
    session's close, so the engine reads the account snapshot, the bar, the
    mark, then the close that decides.
    """
    def adapter_entry(record, input_id):
        return {"id": input_id, "event_type": record.event_type, "schema_version": record.schema_version,
                "event_time": record.payload["as_of"], "payload": record.payload, "run": run}
    reconciliation_id = _derived(snapshot_id, RECONCILIATION_TYPE)
    reconciliation = adapter_entry(reconciliation_record(reading.reading, reconciliation_id), reconciliation_id)
    entries = [adapter_entry(reading.account, _derived(snapshot_id, ACCOUNT_SNAPSHOT_TYPE)),
               adapter_entry(reading.broker, snapshot_id)]
    if reading.unverified:
        entries = [reconciliation]
    else:
        entries = [reconciliation] + entries if book else entries + [reconciliation]
    last_close = streams[-1].envelopes[-1]["id"]
    # A retraction a later file repeats (_repeats) is recorded once, as the
    # first file wrote it.
    seen = set()
    for stream in streams:
        for e in stream.envelopes:
            if e["id"] in seen:
                continue
            seen.add(e["id"])
            if e["id"] == last_close:
                entries.extend(adapter_entry(m, _derived(snapshot_id, m.event_type, m.payload["instrument_id"]))
                               for m in reading.marks)
            entries.append({"id": e["id"], "event_type": e["type"], "schema_version": e["schema_version"],
                            "event_time": e["event_time"], "payload": e["payload"], "envelope": e})
    return entries
