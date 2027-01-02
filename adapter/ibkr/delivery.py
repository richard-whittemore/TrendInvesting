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
recorded or sent), one whose entries a fresh run is about to strike off the outbox
unsent (loop.AdapterLoop._drain, through dropped), and one a fresh run finds
with parts still staged (deliver), whether or not a part of it is still in
the outbox, which the loop then strikes off unsent. Until the strike
finishes, that batch's own run stops for a person (docs/manual/market-data.md,
"What happens to the file"). After the strike, its files are queued again
behind a fresh snapshot only if the engine accepts a resume of that run
under its identity (stream_run). The engine resumes only the latest log
in its folder (ADR 0027). Any input it already committed is struck off
unsent, as every committed outbox entry is.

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
two folders of one run (stream_run). At start, every saved copy the run
could send (the pending input, every outbox entry, every staged line it
could resume) is held to the stream reader's field-name rule and, for a
session close, its close rule (ADR 0021), before anything is resumed or
sent (check_saved_keys).
"""
import hashlib
import json
import logging
import os
import re
from collections import namedtuple
from datetime import date, datetime, time as clock_time

from relay import (_ReadsAsZero, _StatedTwice, _envelope_fault, _stated_float, _stated_once,
                   LOG_INPUT, OutboxInvalid, ResolveRefused, _committed_groups, _engine_safe_id, _is_count,
                   _is_outbox_entry, _is_text,
                   _same_json, _shown_id, _shown_name, head_identity, read_engine_log, run_identity)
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
# The IRA whose units the manual's refused-file steps name (docs/manual/market-data.md, "What happens to the file").
MANUAL_IRA = "trad-ira"
_CHECK_IBKR = "Check IBKR for orders a pending input may have released."


# The data job's calendar, table of the inputs it writes and strict read of a
# stream file, loaded by path from the layout the adapter is installed in
# beside it (provision.sh adapter).
nyse_calendar = marketdata_module("nyse_calendar")
engine_log = marketdata_module("engine_log")
# A stream file's name; every other name in the folder (the data job's
# temporary *.part file, say) is left alone.
STREAM_FILE = engine_log.STREAM_FILE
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

    Boost's data job writes a file moved out again from its recordings. A
    run of it still going lists the run's files when it starts and writes
    the next from the session after the last it listed, and this adapter
    checks only that a file starts after the last session it delivered; so
    Boost's steps stop the job's timer and wait for a running job to end
    before the move, else the next file could skip the moved one's sessions
    and be delivered. An IRA's never writes one its manifest lists again,
    and stops while one is gone (ADR 0027: an input the engine may have read
    is never rewritten). A run of it still going may list the file only
    when it ends, so the message gives no step that moves it: the manual's
    steps stop the job's timer and wait for a running job before the
    manifest is read. Those steps name the Traditional IRA's units, so
    another IRA's message gives the name to put in them.
    """
    manual = " (docs/manual/market-data.md, \"What happens to the file\")"
    instance = os.path.basename(os.path.dirname(os.path.dirname(os.path.abspath(path))))
    if instance == BOOST:
        return ("with the adapter stopped, stop the data job's timer (sudo systemctl stop ti-data.timer) and wait "
                "until a running job has ended (repeat systemctl is-active ti-data.service until it says inactive or "
                "failed), then move the file out of the run's stream folder (keep it: it is evidence, never edit it), "
                "run the data job again (sudo systemctl start ti-data.service), start its timer again (sudo systemctl "
                "start ti-data.timer), and start the adapter again (sudo systemctl start ti-adapter-boost)" + manual)
    rename = "" if instance == MANUAL_IRA else ", with this account's name ({}) in place of {}".format(
        instance, MANUAL_IRA)
    return ("do not move the file, leave the adapter ti-adapter@{} stopped, and start nothing by hand until you have "
            "followed the IRA steps{}".format(instance, rename) + manual)


def _refused(path, why):
    return StreamRefused("the stream file {} is refused: {}. Nothing from it, or from any file after it, is sent; {}"
                         .format(path, why, _settle(path)))


def read_stream(path, run, configuration_hash, strategy_version):
    """The stream file at path as a Stream, read strictly against the run now running; StreamRefused otherwise.

    The read is engine_log.read_stream, which the data job makes of a new
    IRA file before it lists it (docs/manual/market-data.md, "A file the
    adapter would refuse").
    """
    envelopes = []
    try:
        read = engine_log.read_stream(path, os.path.basename(path), run, configuration_hash, strategy_version, kinds,
                                      nyse_calendar, envelopes.append)
    except engine_log.StreamFault as err:
        raise _refused(path, str(err)) from None
    return Stream(read.name, read.session, read.first, read.sha256, envelopes)


def last_batch_dropped(batches, run):
    """Whether run's last batch was dropped, even if another run followed it (ADR 0027)."""
    last = next((b for b in reversed(batches) if b["run"] == run), None)
    return last is not None and last["state"] == DROPPED


def _is_stream_run_name(name):
    """One UTF-8 folder name on the server (docs/manual/market-data.md, "What happens to the file")."""
    return (_engine_safe_id(name) and name not in (".", "..") and "/" not in name and "\x00" not in name
            and len(name.encode("utf-8")) <= 255)


def _unverifiable_delivery(why):
    return DeliveryRecordInvalid(
        f"{_CHECK_IBKR} Leave the adapter stopped, keep the files intact and ask the developer. "
        f"{why} (docs/manual/market-data.md, \"What happens to the file\").")


def _pending_tags(waiting, waiting_text):
    """Every correlation_id the pending input states, each with its spelling, as the engine reads them.

    The engine matches field names case-insensitively, so each spelling
    counts (docs/manual/market-data.md, "What happens to the file").
    waiting_text is the pending file's text: a plain JSON reader
    keeps only the last of two exact repeats (engine_log._Pairs keeps both).
    """
    return _pending_fields(waiting, waiting_text, "correlation_id")


def _pending_fields(waiting, waiting_text, name):
    """Every top-level field the pending input states whose name casefolds to name, repeats included.

    The engine matches field names case-insensitively, so every spelling and
    every repeat is returned for the caller to refuse (ADR 0015, fail closed;
    docs/manual/market-data.md, "What happens to the file"). waiting_text is
    the pending file's text; when it is absent or unreadable, the already
    decoded waiting is used, which has lost any exact repeat.
    """
    pairs = None
    if waiting_text is not None:
        try:
            pairs = json.loads(waiting_text, object_pairs_hook=engine_log._Pairs)
        except ValueError:
            pairs = None
    if not isinstance(pairs, engine_log._Pairs):
        pairs = list(waiting.items())
    return [(key, value) for key, value in pairs if key.casefold() == name]


def refuse_interrupted_drop(batches, entries, run, waiting=None, waiting_text=None):
    """Stop for a person when a run's last batch is marked dropped but the outbox still holds entries of that run.

    The fresh run that marked it dropped stopped before its strike; only it
    may finish the strike (docs/manual/market-data.md, "What happens to the
    file"). run is the running run's stream folder name (stream_run), or
    None when no streams folder is configured: a crash resume runs under a
    new TI_RUN (ADR 0027), so whose entries they are cannot be established,
    and any run's interrupted drop stops the adapter (fail closed). Checked
    before the adapter writes to the outbox, the delivery record or the
    pending input, so a refusal leaves each as it was. A different run
    on a pending stream input's outbox copy could hide the dropped batch
    even when both names are valid, and so could a pending tag the engine
    reads and the adapter does not: every run tag stated must be spelled
    exactly, stated once and one folder name, or the adapter stops
    (ADR 0015, fail closed). waiting_text is the pending file's text, so a
    tag stated twice is seen.

    A pending input that states source must state it once, spelled exactly
    that way, or the adapter stops (ADR 0015, fail closed;
    docs/manual/market-data.md, "What happens to the file").
    """
    # Only an adapter entry can be untagged. Go matches field names
    # case-insensitively, but a stream line must use the exact spelling
    # (engine_log.read_stream, docs/manual/market-data.md, "What happens to the file").
    tags = _pending_tags(waiting, waiting_text) if waiting is not None else []
    if tags and (len(tags) != 1 or tags[0][0] != "correlation_id" or not _is_stream_run_name(tags[0][1])):
        raise _unverifiable_delivery(
            "The pending input must state correlation_id once, spelled exactly that way, as one UTF-8 "
            f"folder name for input {_shown_id(waiting.get('id'))}")
    # The adapter can also submit a session close (loop.AdapterLoop._envelope,
    # ADR 0025 point 3). Its source is ibkr and it has no correlation_id. An
    # input that states no source, or states any other, is a stream input
    # (fail closed).
    sources = [] if waiting is None else _pending_fields(waiting, waiting_text, "source")
    # The pending reader keeps one copy of a repeated field, so a source
    # stated twice or miscased cannot be classed and stops before any replay
    # (ADR 0015, fail closed).
    if sources and (len(sources) != 1 or sources[0][0] != "source"):
        raise _unverifiable_delivery(
            "The pending input must state source once, spelled exactly that way, for input "
            f"{_shown_id(waiting.get('id'))}")
    stream = waiting is not None and (bool(tags) or sources != [("source", "ibkr")])
    runs = set()
    for entry in entries:
        named = _entry_run(entry)
        if ("envelope" in entry or "run" in entry) and not _is_stream_run_name(named):
            raise _unverifiable_delivery(
                "The outbox run tag (a stream envelope's correlation_id, spelled exactly that way, or an "
                f"adapter entry's run) must be one UTF-8 folder name for input {_shown_id(entry.get('id'))}")
        # Adapter inputs have no correlation_id even when their outbox
        # entry names a batch. If either copy is a stream input, both
        # copies must name the same run.
        if (waiting is not None and entry["id"] == waiting.get("id")
                and ("envelope" in entry or stream)
                and (not tags or tags[0][1] != named)):
            raise _unverifiable_delivery(
                f"The pending correlation_id and outbox run tag disagree for input {_shown_id(entry['id'])}")
        if named is not None and (run is None or named == run):
            runs.add(named)
    for named in sorted(runs):
        if last_batch_dropped(batches, named):
            raise DeliveryRecordInvalid(
                f"{_CHECK_IBKR} Restart the fresh run once, with its streams folder, to finish the strike. "
                "Leave the outbox, delivery record, staged file and pending input intact. "
                f"Run {_shown_name(named)}'s last batch is marked dropped, but the outbox still holds entries "
                "tagged with that run (docs/manual/market-data.md, \"What happens to the file\").")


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
                # A name stated twice would let a later "state" hide a
                # dropped batch (relay._stated_once; fail closed).
                record = json.load(f, object_pairs_hook=_stated_once)
        except FileNotFoundError:
            return []
        except _StatedTwice as err:
            raise self._invalid("it states the field {} twice in one object".format(err.name)) from None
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
        """Mark run's last batch DROPPED if it is QUEUED, before the loop removes any remaining entries."""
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
        return _unverifiable_delivery(
            f"Nothing is delivered because the delivery record {self.path} cannot be read: {why}")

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

    def read(self, staged, run, start, count):
        """The entries start .. start+count-1 of the staged file staged names (fewer at its end), run its batch's."""
        return self._scan(staged, run, lambda n: start <= n < start + count, lambda entry: entry)

    def ids(self, staged, run):
        """The input ID of every entry of the staged file staged names, in order, holding only the IDs."""
        return self._scan(staged, run, lambda n: True, lambda entry: entry["id"])

    def _scan(self, staged, run, wanted, keep, texts=False):
        """keep(entry) for each entry whose line number (from 0) is wanted, in one pass that checks the whole file.

        With texts, keep(entry, text), text the line as decoded. A wanted
        line is kept only when it is exactly what the adapter stages (fail
        closed, AGENTS.md; docs/manual/market-data.md, "What happens to the
        file"): a whole outbox entry of the batch's run, one the outbox's
        strict writer can encode, naming no input an earlier wanted line
        names: repeats are checked among the lines the call reads only, so
        a full scan (every line, as at start) sees every repeat. Anything
        else raises before keep sees it, so nothing is struck
        against or queued from it."""
        digest, lines, out, seen = hashlib.sha256(), 0, [], set()
        try:
            with open(self.path, "rb") as f:
                for line in f:
                    digest.update(line)
                    if wanted(lines):
                        try:
                            text = line.decode("utf-8")
                            entry = json.loads(text, object_pairs_hook=_stated_once, parse_float=_stated_float)
                        except _StatedTwice as err:
                            raise self._invalid("line {} states the field {} twice in one object".format(
                                lines + 1, err.name)) from None
                        except _ReadsAsZero as err:
                            raise self._invalid("line {} states the number {}, which reads as zero".format(
                                lines + 1, err.token)) from None
                        except ValueError:
                            raise self._invalid("line {} is not JSON".format(lines + 1)) from None
                        if not _is_outbox_entry(entry) or _entry_run(entry) != run:
                            raise self._invalid("line {} is not an outbox entry".format(lines + 1))
                        fault = _envelope_fault(entry)
                        if fault is not None:
                            raise self._invalid("line {}'s envelope {}".format(lines + 1, fault))
                        try:
                            _text(entry)
                        except ValueError:
                            raise self._invalid("line {} holds a number the adapter never writes".format(
                                lines + 1)) from None
                        if entry["id"] in seen:
                            raise self._invalid("line {} names an input an earlier line names".format(lines + 1))
                        seen.add(entry["id"])
                        out.append(keep(entry, text) if texts else keep(entry))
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


# The event types the data job writes (kinds.py): a saved input of one is held to its stream line's field-name rule.
_STREAM_TYPES = frozenset(kind for kind, _ in kinds.KINDS)


def _named(pairs, name):
    """The value of the field of pairs (an engine_log._Pairs) the engine's case-insensitive match reads as name."""
    return next((value for key, value in pairs if key.casefold() == name), None)


def _saved_key_fault(item):
    """Why the engine could read a saved input's field names differently from the adapter, else None.

    item is a pending envelope or an outbox or staged entry, decoded with
    every pair it states kept (engine_log._Pairs): a plain JSON reader keeps
    only the last of two exact repeats, so the check would never see them.
    The rule is the stream reader's (engine_log._key_fault,
    docs/manual/market-data.md, "What happens to the file"), applied to every
    object item holds: the engine keeps the last of two fields it matches
    case-insensitively, so it could read a different close from the one the
    adapter marks. item and its envelope are judged before their type is
    read, and the type is read as the engine reads it, case-insensitively,
    so no spelling of the type field can class a bar as another input. Any
    other input's own objects are not judged here. Each name is quoted as the
    margin stops quote an ID (relay._shown_name; ADR 0028).
    """
    envelope = _named(item, "envelope")
    heads = [item] + ([envelope] if isinstance(envelope, engine_log._Pairs) else [])
    for head in heads:
        fault = engine_log._key_fault(head, _shown_name)
        if fault is not None:
            return fault
    named = [_named(item, "type"), _named(item, "event_type")] + [_named(h, "type") for h in heads[1:]]
    if not any(isinstance(kind, str) and kind in _STREAM_TYPES for kind in named):
        return None
    objects = [item]
    while objects:
        value = objects.pop()
        if isinstance(value, engine_log._Pairs):
            fault = engine_log._key_fault(value, _shown_name)
            if fault is not None:
                return fault
            objects.extend(v for _, v in value)
        elif isinstance(value, list):
            objects.extend(value)
    return None


def _saved_close_fault(item, pending):
    """Why a saved input that is a session close breaks the close rule read_stream holds its lines to, else None.

    item is a pending envelope (pending true) or an outbox or staged entry,
    decoded, with no field-name fault (_saved_key_fault), so each field the
    engine matches case-insensitively is stated once. Each is judged by where
    it was saved, as outbox_guard._classified judges it: a pending input on
    its own type and payload, whatever else it carries, since PendingInput
    checks no field set; an entry on its envelope when it has one, without
    one on its own fields, its kind named by event_type, as the loop sends
    it (ADR 0015, fail closed). It is a close when its type, read as
    the engine reads it, is market.session.closed, whatever its version, so a
    version other than the integer 1 is refused too (engine_log.close_fault;
    ADR 0021; docs/manual/market-data.md, "What happens to the file").
    """
    def folded(value):
        return {k.casefold(): v for k, v in value.items()} if isinstance(value, dict) else None

    item = folded(item)
    if item is None:
        return None
    head = item if pending else folded(item.get("envelope"))
    if head is None:
        head = item if "type" in item else dict(item, type=item.get("event_type"))
    if head.get("type") != kinds.SESSION_CLOSED[0]:
        return None
    return engine_log.close_fault(head, kinds, nyse_calendar, _shown_name)


def _pending_text(pending):
    """The pending file's text, or None when there is none; check_at_start has already refused one not UTF-8."""
    try:
        with open(pending.path, "rb") as f:
            return f.read().decode("utf-8")
    except FileNotFoundError:
        return None


def check_saved_keys(pending, outbox, delivery):
    """At start, before anything is resumed or sent: OutboxInvalid when a saved input breaks the field-name
    rule the stream reader holds its lines to (_saved_key_fault), or is a session close that breaks its close
    rule (_saved_close_fault). Each refusal line names the rule it breaks.

    Reads the pending input, every outbox entry and, through the start scan
    (Deliverer.scan_staged_at_start), every staged line the run could
    resume, after check_at_start has read each strictly, each from its own
    text. A line the data job wrote always passes; one an earlier build or a
    hand edit saved may not. Nothing is written: a refusal stops for a
    person, the files kept as evidence (ADR 0015, fail closed; AGENTS.md
    rule 6). Its last line, the one a failed-unit page shows, says first
    that a pending input may already have released orders whenever a pending
    file is there, then names every file the next start reads, as the
    margin stops do (docs/manual/ibkr-adapter.md, "The margin ratio").
    """
    # Imported here: outbox_guard imports this module.
    import outbox_guard

    refusals = []

    def judge(text, where):
        try:
            item = json.loads(text, object_pairs_hook=engine_log._Pairs)
        except ValueError:
            refusals.append("{}: cannot be read as JSON".format(where))
            return
        if isinstance(item, engine_log._Pairs):
            fault = _saved_key_fault(item)
            if fault is not None:
                refusals.append("{}: {} {}, so the engine could read a field other than the adapter marks".format(
                    where, _shown_id(dict(item).get("id")), fault))
                return
            fault = _saved_close_fault(json.loads(text), where.startswith("pending "))
            if fault is not None:
                refusals.append("{}: {} {}".format(where, _shown_id(dict(item).get("id")), fault))

    text = _pending_text(pending)
    if text is not None:
        judge(text, "pending {}".format(pending.path))
    for n, (_, text) in enumerate(outbox.load_texts(), 1):
        judge(text, "outbox {} element {}".format(outbox.path, n))
    if delivery is not None:
        delivery.scan_staged_at_start(
            lambda entry, path, line, text: judge(text, "staged {} line {}".format(path, line)), texts=True)
    if refusals:
        check = outbox_guard._CHECK_PENDING + " " if outbox_guard._pending_there(pending) else ""
        raise OutboxInvalid("\n".join(
            ["Saved inputs refused at start: each breaks a rule the stream reader holds its lines to "
             "(docs/manual/market-data.md, \"What happens to the file\"):", *refusals,
             "Nothing is resumed or sent: " + check + outbox_guard._do_not_edit(pending, outbox, delivery)]))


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
                        "matched to any run (%s): %s", os.path.join(streams, name), err,
                        unmatched_remedy(streams, logs))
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
            "and no warm-up is to be run for this run's name; {}".format(
                engine_log_path, ", ".join(os.path.join(streams, n) for n in skipped),
                unmatched_remedy(streams, logs)))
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


def unmatched_remedy(streams, logs):
    """The remedy for a stream folder whose log cannot be matched to any run, in the warning that names it and in the
    refusal that follows: the adapter stops for the owner, who alone moves an old run's folder aside. The data job
    gives the same remedy (tidata._unmatched_remedy). The only backup is a whole-server snapshot, which rolls back
    both accounts (docs/manual/server.md, "Backups"), so it is never the remedy."""
    return ("send nothing, stop every data timer, keep the logs and folders as they are and bring it to the owner, "
            "who decides what is done with them: if this run is a crash resume, the owner finds its first run's log "
            "as the engine wrote it; only if a log is an old run's and its run has ended does the owner {}; never "
            "restore a server snapshot for it (docs/manual/market-data.md, \"A crash resume\")".format(
                move_aside(streams, logs)))


def move_aside(streams, logs):
    """The last step of the owner's remedy for a log that cannot be matched to any run (unmatched_remedy); the data
    job words it the same way (tidata._move_aside)."""
    return ("move the folder out of {} and its log out of the engine's log folder {}, "
            "keeping both as evidence in a folder outside both".format(streams, logs))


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

    outbox is the adapter's relay.Outbox and pending its relay.PendingInput
    for the run check before a write. record_path is the delivery record's
    file. snapshot() returns the broker snapshot's snapshot.Record, or None
    when it cannot be taken now (the link went during the read, say; nothing
    is then delivered, and the next step tries again), and raises
    SnapshotRefused when it cannot be taken at all; new_id an input ID for
    an event type. judge_moving(part, offset) must raise on a refused part
    read from the staged file, before the outbox write. offset counts the
    lines already queued (docs/manual/ibkr-adapter.md, "The margin ratio").
    """

    def __init__(self, streams, record_path, outbox, engine_log_path, snapshot, new_id, wait_reason=lambda: "",
                 pending=None, *, judge_moving):
        self._streams = streams
        # The log's own run name until check finds the run's folder.
        self.run = run_name(engine_log_path)
        self.folder = os.path.join(streams, self.run)
        self.record = DeliveryRecord(record_path)
        self.staged = StagedBatch(record_path + STAGED_SUFFIX)
        self._outbox = outbox
        self._pending = pending
        self._judge_moving = judge_moving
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

    def scan_staged_at_start(self, visit, texts=False):
        """Visit every line this run could resume, before a move can strike copies (ADR 0027).

        visit(entry, path, line), or with texts visit(entry, path, line, text),
        text the line as decoded, for a check that reads every pair it states.

        _finish can queue a QUEUING file again from zero. For a QUEUED
        file with more to deliver, check its prefix as well as its rest.
        _scan verifies the recorded digest and length even on a refusal.
        """
        batches = self.record.load()
        if not batches:
            return
        batch = batches[-1]
        if batch["run"] != self.run or "staged" not in batch:
            return
        if batch["state"] != QUEUING and not (batch["state"] == QUEUED and _remaining(batch)):
            return

        line = 0

        def keep(entry, *text):
            nonlocal line
            line += 1
            visit(entry, self.staged.path, line, *text)

        try:
            self.staged._scan(batch["staged"], batch["run"], lambda n: True, keep, texts)
        except OSError as err:
            raise self.staged._invalid(str(err)) from None

    def deliver(self):
        """Record the next batch of undelivered files, after a fresh broker snapshot, in the outbox (see the module)."""
        batches = self.record.load()
        # Before any write, so a refused resume drops no batch of the fresh
        # run queued behind the interrupted drop.
        waiting = self._pending.load() if self._pending is not None else None
        text = _pending_text(self._pending) if waiting is not None else None
        refuse_interrupted_drop(batches, self._outbox.load(), self.run, waiting, text)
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
        part = self.staged.read(staged, batch["run"], staged["queued"], CHUNK_ENTRIES)
        # Fail closed even with missing wiring. A refusal leaves the entire
        # part and its count as they were at this check (AGENTS.md;
        # docs/manual/ibkr-adapter.md, "The margin ratio").
        if self._judge_moving is None:
            from outbox_guard import WhileRunningRefused
            raise WhileRunningRefused("no running judge is wired for the staged move")
        self._judge_moving(part, staged["queued"])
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
        first = self.staged.read(staged, batch["run"], 0, 1)[0]
        head = {batch["snapshot"], _derived(batch["snapshot"], ACCOUNT_SNAPSHOT_TYPE),
                _derived(batch["snapshot"], RECONCILIATION_TYPE)}
        if first["id"] in head:
            return
        held = {e["id"]: e for e in self._outbox.load()}
        if first["id"] not in held:
            return
        line = 0

        def moved_id(entry):
            # A copy is struck as moved only when it is the staged one, as
            # JSON: otherwise which copy is right is a person's to decide.
            nonlocal line
            line += 1
            ident = entry["id"]
            if ident in held and not _same_json(entry, held[ident]):
                raise self.staged._invalid("line {} disagrees with the outbox copy of {} in {}; check both".format(
                    line, _shown_name(ident), self._outbox.path))
            return ident

        moved = [i for i in self.staged._scan(staged, batch["run"], lambda n: True, moved_id) if i in held]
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
        self._tracking = {"run": self.run, "files": ",".join(files), "ids": set(ids),
                          "inputs": len(ids) if inputs is None else inputs,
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
        """Mark run's last queued batch dropped in .delivered.

        Close the tracked batch with outcome=dropped only if it belongs to run.

        The loop calls this before it strikes the run's entries off the outbox,
        so a stop between the two leaves the batch dropped and still queued
        (docs/manual/ibkr-adapter.md, "The same-day probe").
        """
        shown = _shown_name(run, preserve_order_id=False)
        t = self._tracking
        if t is not None and t["run"] == run:
            self._tracking = None
            log.info("ibkr stream batch files=%s inputs=%d answered=%d struck=%d%s outcome=dropped reason=the "
                     "engine now runs another run, so run %s gets it again if resumed", t["files"], t["inputs"],
                     t["answered"], t["struck"], t["resumed"], shown)
        if self.record.drop_queued(run):
            log.info("ibkr stream batch of run %s marked dropped, so a resumed run %s gets its files again",
                     shown, shown)

    def _read_batch(self, names, latest):
        """The files names of this run, in order, each read strictly and checked against the others (see the module)."""
        running = read_engine_log(self._engine_log_path)
        recorded = {e["id"] for e in self._outbox.load()}
        streams, named, previous = [], {}, latest
        for name in names:
            path = os.path.join(self.folder, name)
            stream = read_stream(path, self.run, running.configuration_hash, running.strategy_version)
            try:
                engine_log.check_follows(stream.first, previous)
                for envelope in stream.envelopes:
                    if envelope["id"] in named:
                        earlier, first = named[envelope["id"]]
                        engine_log.check_named_once(first, envelope, earlier, kinds)
                        continue
                    if envelope["id"] in recorded:
                        raise _refused(path, "it names input {}, which the outbox already holds".format(
                            envelope["id"]))
                    named[envelope["id"]] = (name, envelope)
            except engine_log.StreamFault as err:
                raise _refused(path, str(err)) from None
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
    marked = engine_log.LastCloses(last.session, kinds, nyse_calendar.NEW_YORK)
    try:
        for envelope in last.envelopes:
            marked.add(envelope)
        closes = marked.closes()
    except engine_log.StreamFault as err:
        raise _refused(os.path.join(folder, last.name), str(err)) from None
    return nyse_calendar.session_close(last.session), closes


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
    # A retraction a later file repeats (engine_log.check_named_once) is recorded once, as the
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
