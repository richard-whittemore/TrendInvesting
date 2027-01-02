"""The engine's durable log, read as the engine writes it: the one reader the data job and the IBKR adapter share.

It also holds their one strict read of a stream file, read_stream ("The
stream file" below).

internal/journal durable_log.go; ADR 0027; docs/runbooks/durable-log.md.
The engine streams its log as it runs: a header line, then for each input
one group (the input's record, the records of the decisions it caused, then
a commit naming the group's last record). Only a committed group was made
durable; the lines after the last commit are a group the engine is still
writing, or a crash's torn tail, and hold no input.

read gives the committed groups, every committed record's hash and where
the record hash chain (LOG_CHAIN_ALGORITHM, recomputed over each record as
internal/journal does) first breaks; head reads no further than the first
two commits, where a run's identity is (identity); Follower reads a log
again and again as read reads it, parsing only what was appended since its
last read. Fail closed (AGENTS.md): a log not as the engine writes it raises
LogUnreadable, never read as holding no inputs.

The stream file: the adapter delivers a file the data job wrote only after
read_stream, LastCloses, check_follows and check_named_once accept it, and
the data job puts a new IRA file through the same four before it lists it
(docs/manual/market-data.md, "A file the adapter would refuse"), so a file
the job lists is one the adapter takes. A refusal of a file's content
belongs here, never in one side alone.

The data job (tidata.py) imports this module from its package; the IBKR
adapter (adapter/ibkr/relay.py) loads it by its path, installed beside it by
provision.sh adapter, as it loads kinds.py. Standard library only, and no
imports of the package: the adapter loads it on its own, so each caller
hands the stream file's checks the kinds table and the New York zone, and
read_stream the NYSE calendar module (nyse_calendar.py).
"""
import hashlib
import json
import os
import re
import unicodedata
from collections import namedtuple
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal

LOG_VERSION = 1
LOG_CHAIN_ALGORITHM = ("seed=sha256(canonical_log_header_bytes); "
                       "record=sha256(previous_record_hash||kind||canonical_envelope_bytes)")
LOG_HEADER_FIELDS = ("chain_algorithm", "configuration_hash", "log_version", "strategy_version")
LOG_RECORD_FIELDS = ("envelope", "kind", "record_hash", "sequence")
LOG_COMMIT_FIELDS = ("record_hash", "sequence")
LOG_INPUT = "input"
LOG_DECISION = "decision"
RECORD_HASH = re.compile(r"sha256:[0-9a-f]{64}")
# An event envelope (internal/event Envelope): its required fields, and the
# two it leaves out when empty.
ENVELOPE_VERSION = 1
ENVELOPE_FIELDS = frozenset(("id", "type", "envelope_version", "schema_version", "event_time", "recorded_at",
                             "sequence", "source", "strategy_version", "configuration_hash", "payload_hash",
                             "payload"))
ENVELOPE_OPTIONAL = frozenset(("correlation_id", "causation_id"))
PAYLOAD_HASH = re.compile(r"[0-9a-f]{64}")
TIME = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})")
TIME_PARTS = re.compile(r"([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]{1,9}))?"
                        r"(?:Z|([+-])([0-9]{2}):([0-9]{2}))")
# The owner's Run approval, which names a fresh run after an earlier one
# (internal/event OperatorRunApprovedEventType).
RUN_APPROVED = "operator.run.approved"

CommittedLog = namedtuple("CommittedLog", "header groups final_hash record_hashes chain_break")
"""A durable log's header, its committed groups (each a list of (line number, kind, envelope)), its last
commit's record hash (None with no commit), every committed record's stored hash in order, and the sequence
of the first committed record whose stored hash is not the one LOG_CHAIN_ALGORITHM gives over the records
before it, or None when every one's is."""


class Repeated(dict):
    """An envelope whose durable log line states a key twice in the line, its record or commit, or the envelope;
    why says which. json.loads keeps the last copy, which the chain verifies, so the reader keeps it as read and
    each start scan stops on it once its group commits (docs/manual/restart.md, ADR 0027)."""

    def __init__(self, envelope, why):
        super().__init__(envelope)
        self.why = why


class _Pairs(list):
    """A JSON object as its (key, value) pairs, every copy of a repeated key kept."""


def _duplicate_key(pairs, *, fold=False):
    """A repeated key in one JSON object, else None.

    Without fold it matches exact spellings only (the durable-log scan). With fold it refuses every pair
    Go's encoding/json matches case-insensitively. Python's casefold is a superset of Go's simple folding,
    so it may refuse a pair the engine keeps apart but never accepts one it folds together (ADR 0015, fail
    closed).
    """
    seen = set()
    for key, _ in pairs:
        name = key.casefold() if fold else key
        if len(name) != len(key):
            # Go's EqualFold compares one rune at a time. Keep character boundaries when Python expands
            # a fold, so e.g. a single sharp s cannot match two ASCII letters.
            name = tuple(c.casefold() for c in key)
        if name in seen:
            return key
        seen.add(name)
    return None


def _key_fault(pairs, shown=repr):
    """Why the engine could read one JSON object's field names differently from this reader, else None.

    A lone surrogate escape is refused: Go's decoder reads each one as U+FFFD, so names distinct here can be
    one name there. So is a character this Python's Unicode tables do not know: the engine's Go may carry a
    newer Unicode version that folds it onto another name. Unicode's case folding stability policy keeps
    assigned characters' folds fixed, so the rest is the case-insensitive match _duplicate_key makes (ADR
    0015, fail closed). shown(name) is how the reason quotes the offending name; a caller whose reason can
    reach a stop the owner reads passes one that masks and bounds it (ADR 0028).
    """
    for key, _ in pairs:
        try:
            key.encode("utf-8")
        except UnicodeEncodeError:
            return "has a field name {} that is not valid UTF-8 text".format(shown(key))
        if any(unicodedata.category(c) == "Cn" for c in key):
            return "has a field name {} holding a character this reader's Unicode tables do not know".format(
                shown(key))
    repeated = _duplicate_key(pairs, fold=True)
    if repeated is not None:
        return "states {} more than once under the engine's case-insensitive match".format(shown(repeated))
    return None


def _repeated_key(raw):
    """Why the line raw states a key twice at a level the start scans read, else None (Repeated)."""
    def first(pairs, what, within):
        repeated = _duplicate_key(pairs)
        if repeated is not None:
            return "{} states {!r} more than once".format(what, repeated)
        for key, value in pairs:
            if key in within and isinstance(value, _Pairs):
                why = first(value, key, within[key])
                if why is not None:
                    return why
        return None
    return first(json.loads(raw, object_pairs_hook=_Pairs), "the line", {"record": {"envelope": {}}, "commit": {}})


class LogUnreadable(ValueError):
    """The log at path cannot be read as the engine writes it: at line (None when the file cannot be read), why."""

    def __init__(self, path, line, why):
        super().__init__("the engine's durable log {} cannot be read{}: {}".format(
            path, "" if line is None else " at line {}".format(line), why))
        self.path, self.line, self.why = path, line, why


def read(path, keep=None):
    """The durable log at path as a CommittedLog, read strictly; LogUnreadable otherwise (see the module).

    The log is read a line at a time, so memory holds one line and what is
    kept of each committed group, never the file (docs/live-trading/
    lessons-2026-10.md L1: an IRA's log grows by a universe snapshot a day).
    ``keep``, if given, is called with each committed group as it is
    committed and returns what CommittedLog.groups holds for it (by default
    the group itself); a caller that needs only a few fields of each input
    passes one that drops the rest."""
    try:
        with open(path, "rb") as f:
            scan = _Scan(path, None)
            scan.read_header(f)
            groups, hashes = [], []
            scan.read_groups(f, keep, groups, hashes)
            return CommittedLog(scan.header, groups, scan.final_hash, tuple(hashes), scan.chain_break)
    except OSError as err:
        raise LogUnreadable(path, None, err.strerror or str(err)) from None


Appended = namedtuple("Appended", "header groups final_hash chain_break restarted")
"""What one Follower.read found: the header, the groups committed since the last read (kept as keep keeps them),
the last commit's record hash and where the chain first breaks over the whole log (as CommittedLog's), and why
the log was read whole, or None when only what was appended was read: "unread" (nothing read is kept: a first
read, or the first after a refused one), "file" (another file than the one read), "shorter" (shorter than the
part read) or "bytes" (its earlier bytes are not the ones read)."""

# How much of a log's already-read bytes Follower.read hashes at a time.
_PREFIX_CHUNK = 1 << 20


class Follower:
    """The durable log at path, read again and again as read reads it, parsing only the lines appended since.

    It keeps what read had reached at the last commit it read: the file's
    identity, how many bytes it had read, a SHA-256 of those bytes, the
    line number, sequence, last record hash and record hash chain there. A
    later read hashes those bytes again and parses only the lines after
    them; when the file is another (device and inode), is shorter, or its
    bytes there are not exactly the ones read, it reads the log whole
    again, as read does. Identical earlier bytes leave read in identical
    state at that point, so every reading is read's own, and every log read
    refuses is refused with the same LogUnreadable (fail closed,
    AGENTS.md); a refused read keeps nothing, so the next one is whole.
    Only the groups since the last read are returned, so memory holds what
    the caller keeps of them, never the log.
    """

    def __init__(self, path, keep=None):
        self.path, self._keep = path, keep
        self._scan = self._file = None

    def read(self):
        """An Appended for the log as it stands now; LogUnreadable when read would refuse it."""
        scan, self._scan = self._scan, None
        try:
            with open(self.path, "rb") as f:
                stat = os.fstat(f.fileno())
                file = (stat.st_dev, stat.st_ino)
                restarted = _why_whole(f, stat, file, scan, self._file)
                if restarted:
                    f.seek(0)
                    scan = _Scan(self.path, hashlib.sha256())
                    scan.read_header(f)
                groups = []
                scan.read_groups(f, self._keep, groups, None)
        except OSError as err:
            raise LogUnreadable(self.path, None, err.strerror or str(err)) from None
        self._scan, self._file = scan, file
        return Appended(scan.header, groups, scan.final_hash, scan.chain_break, restarted)


def _why_whole(f, stat, file, scan, read_file):
    """Why the log open as f must be read whole (Appended.restarted), else None, leaving f just after scan's bytes."""
    if scan is None:
        return "unread"
    if file != read_file:
        return "file"
    if stat.st_size < scan.offset:
        return "shorter"
    if not _same_prefix(f, scan):
        return "bytes"
    return None


def _same_prefix(f, scan):
    """Whether f's first scan.offset bytes are the ones scan read (their SHA-256), leaving f just after them."""
    digest, left = hashlib.sha256(), scan.offset
    while left:
        chunk = f.read(min(left, _PREFIX_CHUNK))
        if not chunk:
            return False
        digest.update(chunk)
        left -= len(chunk)
    return digest.digest() == scan.prefix.digest()


def _complete(f):
    """The file's complete lines, without their newline: the last one, when it has none, is a line the engine
    is still writing, and is not read."""
    for raw in f:
        if not raw.endswith(b"\n"):
            return
        yield raw[:-1]


class _Scan:
    """read's state at the last commit it read (or the header): what the next line is read against.

    prefix, when kept (Follower), is a SHA-256 over every byte read up to
    that point, offset bytes."""

    def __init__(self, path, prefix):
        self.path, self.prefix = path, prefix
        self.header = self.final_hash = self.chain = self.chain_break = None
        self.n, self.offset, self.sequence = 0, 0, 0

    def read_header(self, f):
        path = self.path
        first = next(_complete(f), None)
        if first is None:
            raise LogUnreadable(path, 1, "it has no complete header line")
        header = _json(path, 1, first)
        if isinstance(header, dict) and "journal_version" in header:
            raise LogUnreadable(path, 1, "it is the journal the engine writes when it stops, not the durable log it "
                                         "streams as it runs (its -log file)")
        if (not isinstance(header, dict) or tuple(sorted(header)) != LOG_HEADER_FIELDS
                or not is_count(header["log_version"]) or header["log_version"] != LOG_VERSION
                or header["chain_algorithm"] != LOG_CHAIN_ALGORITHM or not is_text(header["configuration_hash"])
                or not is_text(header["strategy_version"])):
            raise LogUnreadable(path, 1, "it is not a durable log header of version {}".format(LOG_VERSION))
        self.header, self.n, self.offset, self.chain = header, 1, len(first) + 1, chain_seed(header)
        if self.prefix is not None:
            self.prefix.update(first + b"\n")

    def read_groups(self, f, keep, groups, hashes):
        """Read f's complete lines from just after the state's point, appending each committed group (as keep keeps
        it) to groups and its records' hashes to hashes (unless None), and moving the state to each commit."""
        path = self.path
        group, pending = [], []
        n, offset, sequence, last_hash = self.n, self.offset, self.sequence, self.final_hash
        chain, chain_break = self.chain, self.chain_break
        # At a commit, a break found in the group is the log's break.
        pending_break = chain_break
        digest = self.prefix.copy() if self.prefix is not None else None
        for raw in _complete(f):
            n += 1
            offset += len(raw) + 1
            if digest is not None:
                digest.update(raw)
                digest.update(b"\n")
            line = _json(path, n, raw)
            if not isinstance(line, dict) or len(line) != 1 or not set(line) <= {"record", "commit"}:
                raise LogUnreadable(path, n, "a line is exactly one of a record and a commit")
            if "record" in line:
                record = line["record"]
                if not isinstance(record, dict) or tuple(sorted(record)) != LOG_RECORD_FIELDS:
                    raise LogUnreadable(path, n, "it is not a record as the engine writes one")
                if not is_count(record["sequence"]) or record["sequence"] != sequence + 1:
                    raise LogUnreadable(path, n, "its sequence does not follow {}".format(sequence))
                if record["kind"] != (LOG_DECISION if group else LOG_INPUT):
                    raise LogUnreadable(path, n, "a group is one input followed by its decisions")
                if not isinstance(record["record_hash"], str) or not RECORD_HASH.fullmatch(record["record_hash"]):
                    raise LogUnreadable(path, n, "its record hash is not a SHA-256")
                payload = _payload(path, n, raw, record)
                if pending_break is None and chain_break is None:
                    chain = chain_next(chain, record["kind"], record["envelope"], payload)
                    if chain is None or "sha256:" + chain.hex() != record["record_hash"]:
                        pending_break = record["sequence"]
                sequence, last_hash = record["sequence"], record["record_hash"]
                why = _repeated_key(raw)
                group.append((n, record["kind"], record["envelope"] if why is None else Repeated(record["envelope"],
                                                                                                    why)))
                pending.append(last_hash)
                continue
            commit = line["commit"]
            if (not isinstance(commit, dict) or tuple(sorted(commit)) != LOG_COMMIT_FIELDS or not group
                    or not is_count(commit["sequence"]) or commit["sequence"] != sequence
                    or commit["record_hash"] != last_hash):
                raise LogUnreadable(path, n, "it is not the commit of the group before it")
            why = _repeated_key(raw)
            if why is not None and not isinstance(group[-1][2], Repeated):
                group[-1] = group[-1][:2] + (Repeated(group[-1][2], why),)
            groups.append(group if keep is None else keep(group))
            if hashes is not None:
                hashes.extend(pending)
            group, pending = [], []
            chain_break = chain_break if chain_break is not None else pending_break
            self.n, self.offset, self.sequence, self.final_hash = n, offset, sequence, last_hash
            self.chain, self.chain_break = chain, chain_break
            if digest is not None:
                self.prefix = digest.copy()


def head(path):
    """The first two committed groups of the durable log at path, read no further than its second commit.

    A run's identity is in its log's first two committed inputs (the
    configuration, and a fresh run's Run approval, which cmd/engine records
    second, before it listens; a resume copies both first), so identity
    over head is identity over read for every log the engine writes. Only
    the first lines' shape is checked, so a log the head names as a run's
    is then read strictly (read). LogUnreadable when the first lines cannot
    be read as the engine writes them: they name no run.
    """
    groups, group = [], []
    try:
        with open(path, "rb") as f:
            lines = iter(f)
            first = next(lines, b"")
            if not first.endswith(b"\n"):
                raise LogUnreadable(path, 1, "it has no complete header line")
            header = _json(path, 1, first)
            if not isinstance(header, dict) or header.get("log_version") != LOG_VERSION:
                raise LogUnreadable(path, 1, "it is not a durable log header of version {}".format(LOG_VERSION))
            for n, raw in enumerate(lines, 2):
                if len(groups) == 2 or not raw.endswith(b"\n"):
                    break
                line = _json(path, n, raw)
                record = line.get("record") if isinstance(line, dict) and len(line) == 1 else None
                envelope = record.get("envelope") if isinstance(record, dict) else None
                if (isinstance(envelope, dict) and record.get("kind") == (LOG_DECISION if group else LOG_INPUT)
                        and all(is_text(envelope.get(k)) for k in ("id", "type", "recorded_at"))):
                    group.append((n, record["kind"], record["envelope"]))
                elif isinstance(line, dict) and len(line) == 1 and "commit" in line and group:
                    groups.append(group)
                    group = []
                else:
                    raise LogUnreadable(path, n, "it is not a record or commit as the engine writes one")
    except OSError as err:
        raise LogUnreadable(path, None, err.strerror or str(err)) from None
    return groups


def identity(groups):
    """The run identity of committed groups (all of a log's, or its head's): its Run approval's ID, else its first
    committed input's ID and recorded time; None for no group, which names no run.

    A crash resume's log holds a copy of the crashed run's records, its
    approval included (ADR 0027 section 6), so the resume keeps the
    identity, and a fresh run after an earlier one has its own approval.
    """
    for group in groups:
        _, kind, envelope = group[0]
        if kind == LOG_INPUT and envelope.get("type") == RUN_APPROVED:
            return envelope["id"]
    if not groups:
        return None
    first = groups[0][0][2]
    return "{}@{}".format(first["id"], first["recorded_at"])


def chain_seed(header):
    """The seed of a durable log's record hash chain: sha256 of its header's canonical bytes (LOG_CHAIN_ALGORITHM).

    internal/journal newLogChain: the header's four fields through the
    project's one canonical encoder (event.CanonicalBytes, ADR 0016).
    """
    return hashlib.sha256(canonical_bytes({k: header[k] for k in LOG_HEADER_FIELDS})).digest()


def chain_next(previous, kind, envelope, payload):
    """The record hash, as raw SHA-256 bytes, of a record of kind after previous (LOG_CHAIN_ALGORITHM), else None.

    internal/journal Chain.Next: sha256(previous || kind ||
    event.CanonicalEnvelopeBytes(envelope)), where the canonical bytes cover
    every envelope field, both times rendered in UTC as RFC 3339 with
    nanoseconds, an absent correlation or causation ID as "", and the
    payload as its bytes exactly as stored (payload, which its hash
    attests). None when the envelope cannot be rendered so (a time the
    engine would not write): such a record follows no chain.
    """
    try:
        fields = {k: envelope[k] for k in ENVELOPE_FIELDS if k != "payload"}
        fields.update((k, envelope.get(k, "")) for k in ENVELOPE_OPTIONAL)
        fields["event_time"], fields["recorded_at"] = utc(envelope["event_time"]), utc(envelope["recorded_at"])
        fields["payload"] = payload.decode("utf-8")
        canonical = canonical_bytes(fields)
    except (KeyError, TypeError, ValueError, OverflowError, AttributeError):
        return None
    return hashlib.sha256(previous + kind.encode("utf-8") + canonical).digest()


def canonical_bytes(fields):
    """fields (text and whole-number values) as internal/event canonicalJSON renders them: keys sorted, compact."""
    parts = []
    for key in sorted(fields):
        value = fields[key]
        if isinstance(value, bool) or not isinstance(value, (int, str)):
            raise TypeError("a canonical field is text or a whole number")
        parts.append(go_string(key) + ":" + (str(value) if isinstance(value, int) else go_string(value)))
    return ("{" + ",".join(parts) + "}").encode("utf-8")


def go_string(text):
    """text as Go's encoding/json writes a string: UTF-8 kept, and <, >, &, U+2028 and U+2029 escaped."""
    return (json.dumps(text, ensure_ascii=False).replace("<", "\\u003c").replace(">", "\\u003e")
            .replace("&", "\\u0026").replace("\u2028", "\\u2028").replace("\u2029", "\\u2029"))


def utc(text):
    """An RFC 3339 time as Go's Time.UTC().Format(time.RFC3339Nano) renders it: UTC, "Z", no trailing zeros."""
    year, month, day, hour, minute, second, fraction, sign, hours, minutes = TIME_PARTS.fullmatch(text).groups()
    at = datetime(int(year), int(month), int(day), int(hour), int(minute), int(second), tzinfo=timezone.utc)
    if sign:
        if int(hours) > 23 or int(minutes) > 59:
            raise ValueError("a zone offset is 00:00 to 23:59")
        offset = timedelta(hours=int(hours), minutes=int(minutes))
        at = at - offset if sign == "+" else at + offset
    fraction = (fraction or "").rstrip("0")
    return "{:04d}-{:02d}-{:02d}T{:02d}:{:02d}:{:02d}{}Z".format(at.year, at.month, at.day, at.hour, at.minute,
                                                              at.second, "." + fraction if fraction else "")


def is_count(value):
    """Whether value is a whole number above zero (not a bool)."""
    return isinstance(value, int) and not isinstance(value, bool) and value > 0


def is_text(value):
    """Whether value is a non-empty string."""
    return isinstance(value, str) and value != ""


def is_time(value, shape):
    """Whether value is an RFC 3339 time with its zone, of the given shape, naming a real instant."""
    if not isinstance(value, str) or not shape.fullmatch(value):
        return False
    try:
        datetime.strptime(value[:19], "%Y-%m-%dT%H:%M:%S")
    except ValueError:
        return False
    return value[-1] == "Z" or (int(value[-5:-3]) <= 23 and int(value[-2:]) <= 59)


class Inexact(ValueError):
    """A JSON number whose float is not the number its text states."""


def exact_loads(text):
    """Read log or outbox JSON, raising Inexact if a float would change the stated decimal value (ADR 0019)."""
    return json.loads(text, parse_float=_exact_float)


def _exact_float(text):
    """The float of a JSON number's text, or Inexact when the reader cannot hold the value the text states.

    A number whose float is not the decimal its text states, such as a cash
    amount below the float's range that reads as zero, one whose whole cents
    change in the float, or one whose exponent no decimal can hold, cannot be
    verified through the float a later check sees, so it is refused rather
    than read as the nearest value: fail closed (ADR 0019, "Quantities and
    unexplained cash residuals both have zero tolerance"; docs/manual/
    ibkr-adapter.md, "A number the engine would not write"). Go's
    encoding/json writes a float64 as its shortest round-trip text, which
    reads back exactly.
    """
    value = float(text)
    try:
        exact = Decimal(text) == Decimal(repr(value))
    except ArithmeticError:
        exact = False
    if not exact:
        raise Inexact(text, value)
    return value


def _json(path, n, raw):
    try:
        return exact_loads(raw.decode("utf-8"))
    except Inexact as err:
        text, value = err.args
        raise LogUnreadable(path, n, "{}it states the number {} that the adapter cannot hold exactly: as a float it "
                                     "reads as {!r}, so the amount it states cannot be verified".format(
                                         _input_named(raw), text, value)) from None
    except ValueError as err:
        raise LogUnreadable(path, n, "it is not JSON ({})".format(err)) from None


def _input_named(raw):
    """"the record of <id>: " for a record line naming its envelope's ID, with " (caused by input <id>)" for a
    decision naming its causation_id, else "", so a refusal names the input."""
    try:
        envelope = json.loads(raw.decode("utf-8"))["record"]["envelope"]
        ident = envelope["id"]
        cause = envelope.get("causation_id")
    except (ValueError, KeyError, TypeError, AttributeError):
        return ""
    if isinstance(cause, str) and cause:
        return "the record of {!r} (caused by input {!r}): ".format(ident, cause)
    return "the record of {!r}: ".format(ident)


def _payload(path, n, raw, record):
    """The payload's bytes as stored; LogUnreadable for an envelope not as internal/event writes one, or whose
    payload's bytes do not match its hash."""
    envelope = record["envelope"]
    if (not isinstance(envelope, dict) or not ENVELOPE_FIELDS <= set(envelope)
            or not set(envelope) <= ENVELOPE_FIELDS | ENVELOPE_OPTIONAL
            or not all(is_text(envelope[k]) for k in ("id", "type", "source", "strategy_version",
                                                      "configuration_hash"))
            or envelope["envelope_version"] != ENVELOPE_VERSION or not is_count(envelope["envelope_version"])
            or not is_count(envelope["schema_version"]) or not is_count(envelope["sequence"])
            or not all(is_time(envelope[k], TIME) for k in ("event_time", "recorded_at"))
            or not all(isinstance(envelope.get(k, ""), str) for k in ENVELOPE_OPTIONAL)
            or not isinstance(envelope["payload_hash"], str) or not PAYLOAD_HASH.fullmatch(envelope["payload_hash"])):
        raise LogUnreadable(path, n, "its envelope is not an event envelope as the engine writes one")
    # The payload's bytes exactly as stored, which its hash attests: the
    # writer puts payload last in the envelope, straight after its hash,
    # and the record hash last in the record.
    marker = '"payload_hash":"{}","payload":'.format(envelope["payload_hash"]).encode()
    suffix = '}},"record_hash":"{}"}}}}'.format(record["record_hash"]).encode()
    start = raw.find(marker)
    payload = raw[start + len(marker):len(raw) - len(suffix)]
    if start < 0 or not raw.endswith(suffix) or hashlib.sha256(payload).hexdigest() != envelope["payload_hash"]:
        raise LogUnreadable(path, n, "its payload does not match its payload hash")
    if envelope["type"] == "strategy.input.refused" and isinstance(envelope["payload"], dict):
        # A dict hides a repeated payload field. Keep the payload as pairs
        # so the adapter refuses the mark at commit, never in a torn tail;
        # the line's other levels are Repeated's (docs/manual/restart.md, ADR 0027).
        pairs = json.loads(payload, object_pairs_hook=list)
        if len(pairs) != len(envelope["payload"]):
            envelope["payload"] = pairs
    return payload


# A stream file's name: <engine>-<last session>.jsonl (tidata.py's file contract).
STREAM_FILE = re.compile(r"[a-z][a-z0-9-]*-([0-9]{4}-[0-9]{2}-[0-9]{2})\.jsonl")
# The fields of one envelope as the data job writes it (encode._Stream.add).
STREAM_FIELDS = ("configuration_hash", "correlation_id", "envelope_version", "event_time", "id", "payload",
                 "payload_hash", "recorded_at", "schema_version", "sequence", "source", "strategy_version", "type")

# The fields of a session close's payload as the data job writes it (encode.py; the engine's SessionClosedPayload).
CLOSE_FIELDS = ("instrument_ids", "period_end")

StreamRead = namedtuple("StreamRead", "name session first sha256")
"""One stream file read_stream accepts: its name, its last session (which its name gives and its last line closes),
the first session it closes and the SHA-256 of its bytes."""


class StreamFault(ValueError):
    """Why a stream file is not one the adapter delivers; each caller names the file and how to settle it."""


def stream_session(name):
    """The last session a stream file's name gives; StreamFault when it is not a stream file's name."""
    matched = STREAM_FILE.fullmatch(name)
    try:
        session = date.fromisoformat(matched.group(1)) if matched else None
    except ValueError:
        session = None
    if session is None:
        raise StreamFault("its name is not <engine>-<session>.jsonl")
    return session


def read_stream(path, name, run, configuration_hash, strategy_version, kinds, calendar, keep):
    """The stream file at path, named name, read strictly against the run it is for: a StreamRead, or StreamFault.

    calendar is the nyse_calendar module. Each session close must sit at its
    New York session's NYSE close instant (early closes included), with that
    instant as its event_time (ADR 0021: a close's event_time is its
    period_end). The engine reads a close's session from its period_end's
    UTC date. Holding each close to its scheduled NYSE close guarantees its
    New York and UTC dates are the same day; an arbitrary instant can fall
    on the far side of UTC midnight, so it could name a session the engine
    reads as another, or two sessions it reads as one
    (docs/manual/market-data.md, "What happens to the file"). No object in
    the line may repeat a field under the engine's case-insensitive match.
    The engine keeps the last copy, so it could read a different close
    from the one the adapter marks. A session close's payload carries
    exactly its period_end and instrument_ids, spelled exactly. Its
    instrument_ids are a non-empty list of non-empty IDs, strictly
    ascending, as the engine requires (internal/event/session.go). A bar's
    period_end must be one a session can be read from, in every file.

    keep is called with each envelope, in order, once its own line is
    checked; the file is accepted only when this returns. One line is held
    at a time, and each input's ID, so a warm-up file of a long history is
    read within the data job's memory budget (docs/live-trading/
    lessons-2026-10.md L1).
    """
    session = stream_session(name)
    digest, seen, n, first, closes, closed = hashlib.sha256(), set(), 0, None, False, None
    try:
        with open(path, "rb") as f:
            for n, raw in enumerate(f, 1):
                digest.update(raw)
                if not raw.endswith(b"\n"):
                    raise StreamFault("its last line is not complete")
                envelope = _stream_envelope(raw, n, kinds)
                if envelope["id"] in seen:
                    raise StreamFault("line {} names input {} a second time".format(n, envelope["id"]))
                seen.add(envelope["id"])
                for field, want in (("correlation_id", run), ("configuration_hash", configuration_hash),
                                    ("strategy_version", strategy_version)):
                    if envelope[field] != want:
                        raise StreamFault(
                            "it is not this run's: line {} carries {} {!r}, and the engine now runs {!r} (a file the "
                            "data job wrote for another run or another configuration)".format(
                                n, field, envelope[field], want))
                closes = (envelope["type"], envelope["schema_version"]) == kinds.SESSION_CLOSED
                if closes:
                    fault = _close_instant_fault(envelope, calendar)
                    if fault is not None:
                        raise StreamFault("line {} {}".format(n, fault))
                    previous, closed = closed, closed_session(envelope["payload"], calendar.NEW_YORK)
                    # A file's sessions close strictly in order; a gap between closes is not refused here
                    # (docs/manual/market-data.md, "What happens to the file").
                    if previous is not None and closed <= previous:
                        raise StreamFault("line {} closes session {}, which is not after the session {} an earlier "
                                          "line closes".format(n, closed, previous))
                    first = first or closed
                elif (envelope["type"], envelope["schema_version"]) == kinds.BAR:
                    # Every file's bars, not only the last file's that LastCloses marks from: a bar whose session
                    # cannot be read is refused wherever it sits in a batch (ADR 0015, fail closed).
                    if closed_session(envelope["payload"], calendar.NEW_YORK) is None:
                        raise StreamFault("its bar {} has a period_end that cannot be read".format(envelope["id"]))
                keep(envelope)
    except OSError as err:
        raise StreamFault("it cannot be read ({})".format(err.strerror or err)) from None
    if n == 0:
        raise StreamFault("it holds no envelopes")
    if not closes:
        raise StreamFault("its last line is not a session's close; the data job ends every file with the close of its "
                          "last session")
    if closed != session:
        raise StreamFault("its name gives session {}, but its last line closes session {}".format(session, closed))
    return StreamRead(name, session, first, digest.hexdigest())


def closed_session(payload, new_york):
    """The New York date of a session close's period_end, or None if it is not a time with its zone or its instant
    (in UTC or New York) falls outside the years datetime holds."""
    text = payload.get("period_end")
    if not is_time(text, TIME):
        return None
    try:
        at = _instant(text)
        return None if at is None else at.astimezone(new_york).date()
    except OverflowError:
        return None


def _instant(text):
    """An RFC 3339 time with its zone (TIME) as an aware UTC datetime of its whole second, or None when its offset
    takes it outside the years datetime holds (1 to 9999)."""
    zone = TIME.fullmatch(text).group(2)
    offset = timedelta(0) if zone == "Z" else (1 if zone[0] == "+" else -1) * timedelta(
        hours=int(zone[1:3]), minutes=int(zone[4:6]))
    try:
        return datetime.strptime(text[:19], "%Y-%m-%dT%H:%M:%S").replace(tzinfo=timezone.utc) - offset
    except OverflowError:
        return None


def _exact(text):
    """An RFC 3339 time with its zone (TIME) as (its whole second, its nanoseconds), so instants compare exactly."""
    fraction = TIME.fullmatch(text).group(1)
    return _instant(text), int((fraction[1:] + "0" * 9)[:9]) if fraction else 0


def close_fault(envelope, kinds, calendar, shown=repr):
    """Why envelope, a session close saved outside a stream file, is not one read_stream accepts, else None.

    envelope is any decoded JSON value; the close is judged on its type,
    schema_version, event_time and payload. A reason is always given, never
    another error, so a saved copy an earlier build or a hand edit wrote is
    refused by name (ADR 0015, fail closed). The version must be the integer
    1 the data job writes: a bool or a float that equals it is refused. The
    reasons are read_stream's, without its line number; the order across
    closes and the file name's session stay read_stream's own checks
    (docs/manual/market-data.md, "What happens to the file"). calendar is
    the nyse_calendar module. shown(name) quotes each instrument ID a reason
    names; a caller whose reason can reach a stop the owner reads passes one
    that masks and bounds it (ADR 0028).
    """
    if not isinstance(envelope, dict):
        return "is not a JSON object"
    version = envelope.get("schema_version")
    if not is_count(version):
        return "has no schema version"
    if (envelope.get("type"), version) != kinds.SESSION_CLOSED:
        # The version is cut to 64 characters, as each name is, so a stop the
        # owner reads stays bounded (ADR 0028; docs/manual/market-data.md).
        return "is {} version {!s:.64}, which the data job does not write".format(envelope.get("type"), version)
    if not is_time(envelope.get("event_time"), TIME):
        return "has an event time that is not an RFC 3339 time with its zone"
    if not isinstance(envelope.get("payload"), dict):
        return "has a payload that is not a JSON object"
    return _close_fields_fault(envelope["payload"]) or _close_instant_fault(envelope, calendar, shown)


def _close_fields_fault(payload):
    """Why a session close's payload, an object, does not carry exactly CLOSE_FIELDS, spelled exactly, else None."""
    if tuple(sorted(payload)) != CLOSE_FIELDS:
        return "closes a session with a payload that does not carry exactly the fields {}".format(
            ", ".join(CLOSE_FIELDS))
    return None


def _close_instant_fault(envelope, calendar, shown=repr):
    """Why a session close is not at its New York session's NYSE close with that instant as its event_time, or does
    not name its instruments as the engine requires, else None (read_stream states the rule). envelope's event_time
    is an RFC 3339 time with its zone and its payload carries exactly CLOSE_FIELDS."""
    fault = _close_instruments_fault(envelope["payload"]["instrument_ids"], shown)
    if fault is not None:
        return fault
    session = closed_session(envelope["payload"], calendar.NEW_YORK)
    if session is None:
        return "closes a session with no period_end that can be read"
    try:
        close = calendar.session_close(session)
    except calendar.OutOfRange:
        return "closes session {}, in a year the NYSE calendar does not cover".format(session)
    except ValueError:
        return "closes session {}, which is not an NYSE trading day".format(session)
    end = envelope["payload"]["period_end"]
    if _exact(end) != (close, 0):
        return "closes session {} at {}, which is not that session's NYSE close {}".format(
            session, end, close.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"))
    at = envelope["event_time"]
    if _instant(at) is None:
        return "closes session {} with event time {}, which cannot be read as an instant".format(session, at)
    if _exact(at) != _exact(end):
        return "closes session {} with event time {}, which is not its period_end {} (ADR 0021)".format(
            session, at, end)
    return None


def _close_instruments_fault(ids, shown=repr):
    """Why a close does not name a non-empty list of non-empty instrument IDs in strictly ascending order, the
    engine's own rule for a session close (internal/event/session.go, SessionClosedPayload.Validate; ADR 0015, fail
    closed), else None. Each ID must be valid UTF-8 text: Go's decoder reads a lone surrogate escape as U+FFFD, so
    two IDs distinct here could be one ID, or out of order, to the engine. Python orders valid text by code point,
    as Go orders its UTF-8 bytes. shown(name) quotes the IDs out of order (close_fault)."""
    if not isinstance(ids, list) or not ids:
        return "closes a session whose instrument_ids is not a non-empty list"
    for k, instrument in enumerate(ids):
        if not isinstance(instrument, str) or not instrument:
            return "closes a session whose instrument id {} is not a non-empty string".format(k + 1)
        try:
            instrument.encode("utf-8")
        except UnicodeEncodeError:
            return "closes a session whose instrument id {} is not valid UTF-8 text".format(k + 1)
        if k and instrument <= ids[k - 1]:
            return "closes a session whose instrument ids are not strictly ascending: {} follows {}".format(
                shown(instrument), shown(ids[k - 1]))
    return None


def _stream_envelope(raw, n, kinds):
    """Line n's envelope; StreamFault when it is not one the data job writes."""
    fault = None

    def checked_object(pairs):
        nonlocal fault
        if fault is None:
            fault = _key_fault(pairs)
        return dict(pairs)

    try:
        envelope = json.loads(raw.decode("utf-8"), object_pairs_hook=checked_object)
    except ValueError:
        raise StreamFault("line {} is not JSON".format(n)) from None
    if not isinstance(envelope, dict):
        raise StreamFault("line {} is not a JSON object".format(n))
    if tuple(sorted(envelope)) != STREAM_FIELDS:
        raise StreamFault("line {} does not carry exactly the fields {}".format(n, ", ".join(STREAM_FIELDS)))
    if not all(is_text(envelope[k]) for k in ("id", "type", "source", "correlation_id", "strategy_version",
                                              "configuration_hash")):
        raise StreamFault("line {} has an empty or non-text identifying field".format(n))
    for suffix in kinds.URGENT_SNAPSHOT_ID_SUFFIXES:
        if envelope["id"].endswith(suffix):
            raise StreamFault("line {} has an ID ending in {}, reserved for the adapter's extra full snapshot".format(
                n, suffix))
    # A bar's or close history's instrument names the adapter's mark ID, its snapshot's ID, the mark type, then
    # ":" and the instrument (adapter/ibkr/delivery.py, _derived), so an instrument that ends the mark ID in a
    # reserved ending is refused here, whatever the part size (docs/manual/market-data.md, "A file the adapter would
    # refuse").
    instrument = envelope["payload"].get("instrument_id") if isinstance(envelope["payload"], dict) else None
    if (envelope["type"], envelope["schema_version"]) in (kinds.BAR, kinds.HISTORY) and isinstance(instrument, str):
        for suffix in kinds.URGENT_SNAPSHOT_ID_SUFFIXES:
            if (":" + instrument).endswith(suffix):
                raise StreamFault("line {} names instrument {!r}, whose mark ID would end in {}, reserved for the "
                                  "adapter's extra full snapshot".format(n, instrument, suffix))
    if envelope["envelope_version"] != ENVELOPE_VERSION or not is_count(envelope["envelope_version"]):
        raise StreamFault("line {} is not envelope version {}".format(n, ENVELOPE_VERSION))
    if not is_count(envelope["schema_version"]):
        raise StreamFault("line {} has no schema version".format(n))
    kind = (envelope["type"], envelope["schema_version"])
    if kind not in kinds.KINDS:
        raise StreamFault("line {} is {} version {}, which the data job does not write".format(
            n, envelope["type"], envelope["schema_version"]))
    if envelope["source"] != kinds.SOURCE:
        raise StreamFault("line {} names source {!r}; the data job writes {!r}".format(
            n, envelope["source"], kinds.SOURCE))
    if not all(is_time(envelope[k], TIME) for k in ("event_time", "recorded_at")):
        raise StreamFault("line {} has an event or recorded time that is not an RFC 3339 time with its zone".format(n))
    if envelope["sequence"] != n or not is_count(envelope["sequence"]):
        raise StreamFault("line {} has sequence {!r}; a file's envelopes are numbered 1, 2, ... in order".format(
            n, envelope["sequence"]))
    if not isinstance(envelope["payload"], dict):
        raise StreamFault("line {} has a payload that is not a JSON object".format(n))
    if kind == kinds.SESSION_CLOSED and _close_fields_fault(envelope["payload"]) is not None:
        raise StreamFault("line {} {}".format(n, _close_fields_fault(envelope["payload"])))
    if fault is not None:
        raise StreamFault("line {} {}".format(n, fault))
    try:
        matches = stream_payload_hash_matches(envelope)
    except ValueError:
        raise StreamFault("line {} has a payload holding a number JSON cannot carry (NaN or infinity)".format(
            n)) from None
    if not matches:
        raise StreamFault("line {} has a payload that does not match its payload_hash".format(n))
    return envelope


def stream_payload_hash_matches(envelope):
    """Check the compact payload in its original key order (ADR 0017). Non-finite numbers raise ValueError."""
    payload = json.dumps(envelope["payload"], separators=(",", ":"), allow_nan=False).encode("utf-8")
    digest = envelope["payload_hash"]
    return (isinstance(digest, str) and PAYLOAD_HASH.fullmatch(digest) is not None
            and hashlib.sha256(payload).hexdigest() == digest)


class LastCloses:
    """The close each instrument of a file's last session is marked at (adapter/ibkr/delivery.py, last_session, states
    the rule; ADR 0026 point 1, amended 2026-10-18), worked out an envelope at a time: add each, then closes()."""

    def __init__(self, session, kinds, new_york):
        self._session, self._kinds, self._new_york = session, kinds, new_york
        self._closes, self._histories, self._universe = {}, [], {}

    def add(self, envelope):
        payload, kinds = envelope["payload"], self._kinds
        kind = (envelope["type"], envelope["schema_version"])
        if kind == kinds.HISTORY and payload.get("session") == self._session.isoformat():
            if not is_text(payload.get("instrument_id")):
                raise StreamFault("its close history {} names no instrument".format(envelope["id"]))
            self._histories.append(payload["instrument_id"])
        elif kind == kinds.UNIVERSE and payload.get("session") == self._session.isoformat():
            rows = payload.get("rows")
            self._universe = {r["instrument_id"]: r.get("close") for r in (rows if isinstance(rows, list) else [])
                              if isinstance(r, dict) and is_text(r.get("instrument_id"))}
        elif kind == kinds.BAR:
            # A bar whose period_end cannot be read is refused rather than skipped: its session is unknown, so
            # skipping it could drop a last-session mark (ADR 0015, fail closed). read_stream refuses it first.
            session = closed_session(payload, self._new_york)
            if session is None:
                raise StreamFault("its bar {} has a period_end that cannot be read".format(envelope["id"]))
            if session != self._session:
                return
            raw = payload.get("raw")
            price = raw.get("close") if isinstance(raw, dict) else None
            if not _is_price(price) or not is_text(payload.get("instrument_id")):
                raise StreamFault("its bar {} carries no instrument and raw close the mark can be taken from".format(
                    envelope["id"]))
            self._closes[payload["instrument_id"]] = price

    def closes(self):
        """{instrument: close}; StreamFault for a ranked member its session's universe gives no close."""
        out = dict(self._closes)
        for instrument in self._histories:
            if instrument in out:
                continue
            price = self._universe.get(instrument)
            if not _is_price(price):
                raise StreamFault("its close history for {} ends at {}, but that session's universe snapshot gives it "
                                  "no positive close the mark can be taken from".format(instrument, self._session))
            out[instrument] = price
        return out


def _is_price(value):
    return isinstance(value, (int, float)) and not isinstance(value, bool) and value > 0


def check_follows(first, previous):
    """StreamFault unless a file's first session is after previous, the last session before it (None: none is)."""
    if previous is not None and first <= previous:
        raise StreamFault("its first session {} is not after {}, the last session before it".format(first, previous))


def check_named_once(earlier, envelope, name, kinds):
    """StreamFault unless envelope, whose ID the envelope earlier of the file name has too, is a retraction as it was.

    A compact stream's calendar reaches back to the run's base, and every
    file writes each recorded retraction that calendar covers under its
    stable ID (encode.encode), so successive files repeat it. Its type,
    schema version and payload must be the earlier one's (its times are
    each file's own); any other input named twice is refused.
    """
    if ((envelope["type"], envelope["schema_version"]) != kinds.RETRACTED
            or (earlier["type"], earlier["schema_version"], earlier["payload"]) != (
                envelope["type"], envelope["schema_version"], envelope["payload"])):
        raise StreamFault("it names input {}, which {} names too".format(envelope["id"], name))
