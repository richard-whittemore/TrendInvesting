"""The send-verdict record: one line per decision attempt on an order, append-only, read strictly.

Rule: ADR 0026, amendment of 2026-12-24, decision 8 ("Run both checks side by
side on paper. Either can stop a send."), which adopts
docs/live-trading/adapter-hard-limits-proposal.md, "Migration", step 2:
"Record both results, the configuration hash, the broker read time,
reservations and the reason for any disagreement. Preserve existing logs and
refusals." AGENTS.md rules 5 and 6: fail closed, and never rewrite or delete
recorded evidence. ADR 0028: no account number is written.

Built, not yet wired: nothing in the adapter calls this module, so no send
behaves differently (docs/manual/ibkr-adapter.md, "The send-verdict record").

The file, <pending>.verdicts (VERDICTS_SUFFIX), is JSONL in UTF-8, one
canonical object per line (json.dumps with sort_keys, compact separators, no
NaN) ending in "\\n". Schema VERDICT_VERSION 1; every key below is required and
no other key is allowed:
  version, record      1 and "send-verdict"
  line                 1 + the whole lines before it, contiguous from 1
  attempt              1 + the earlier lines with the same order key,
                       (input_id, client_order_id); attempt_kind says why:
                       "first" (attempt 1 only), "resend", "held-retry" or
                       "recheck" (later attempts only)
  at, mode             the decision's UTC time, YYYY-MM-DDTHH:MM:SSZ with an
                       optional fraction of 1 to 9 digits and no trailing
                       zero (the engine's RFC3339Nano, internal/event/
                       canonical_envelope.go), a real calendar time;
                       "paper" or "dry-run"
  run, input_id, input_sequence (null or 1..2**64-1, the engine's positive
                       uint64, internal/event/envelope.go), input_event_time
                       (null or a UTC time as at)
  client_order_id, instrument_id, side ("buy" or "sell", the adapter's
  values), quantity (a canonical positive decimal string: no leading
  zero, no trailing zero in the fractional part, at most four places; a
  whole number of shares within int64, a fractional one within int64
  ten-thousandths, as FormatQuantity in internal/event/quantity.go
  writes it), risk_reducing; mode,
  input_sequence, input_event_time, instrument_id, side, quantity and
  risk_reducing are the same on every attempt of one order (a retry
  carries its input unchanged)
  identifiers          run may be null. When given, it follows the same rule
                       as input_id, client_order_id, instrument_id and each
                       reservation: one or more printable ASCII characters
                       with no spaces (U+0021 through U+007E)
  configuration_hash   "sha256:" and 64 lower-case hex (ADR 0016), or null
                       on a refused or error mirror only
  read_time, read_time_fresh, read_time_source
                       a UTC time, true or false, "engine-journal-snapshot";
                       or null, false, "none" when there was no reading
  mirror               {"outcome": passed|refused|error, "limit", "detail"};
                       passed carries null and null, the others both set.
                       A pass the mirrored check (limits.py) must refuse is
                       refused here: a risk-reducing buy, or a pass that is
                       not a risk-reducing sell without a fresh reading
  reservations         {"mirror": [client_order_id...], "mirror_applied",
                       "independent": "not_built"}
  independent          exactly {"outcome": "not_built"}
  disagreement         exactly {"state": "not_compared", "reason": ...}

Invariants. create_verdict_file is the only way a file comes to exist, and it
refuses any existing destination, a symlink included, so an upgrade repeated
or run against the wrong instance never empties a record. VerdictLog.append
never creates, truncates, renames or removes: it opens the existing regular
file without following a link, re-reads it strictly through that same
descriptor, and writes one whole line with one write, then fsyncs. A line is
a decision attempt, never proof of a send; attribution() reports an order
with more than one passed attempt as Ambiguous rather than picking one.
Deleting a whole suffix of lines is not detectable from the file alone.

No account number is written (ADR 0028): the mirror's limit and detail are
masked; any other string holding the configured account or anything shaped
like an account number is refused, and the reader refuses a file with one in
any string; given account_id, the reader refuses the configured account
too, and append's rereads always pass it. Every string is one line with no
control character (C0, DEL, C1) and no bidirectional formatting character.

Caller precondition. append must be called only while the caller holds the
relay's exclusive close lock for the whole call (wired in a later slice):
append reads, numbers and writes without a lock of its own, so two concurrent
appends would both write the same line number, and the strict reader would
then refuse the file for good, failing closed.

Recovery after a crash. If the process dies, or the sync fails, after the
write, the whole line may be in the file though append never returned; a
close failure comes after the whole line was written and synced, so that
line is in the file. A retry of that decision as "first" is then refused
(the order already has attempt 1); the file is kept as it is and a person
reads it to decide. A retry under a later kind ("resend", "held-retry",
"recheck") is accepted and records one decision as two attempts, which the
record cannot tell apart, so a caller must not retry after VerdictUnrecorded
before a person has read the file. There is no automatic recovery.
"""
import json
import os
import re
import stat

from datetime import datetime

from masking import mask_accounts, mask_account_numbers
from quantities import INT64_MAX as _UNITS_MAX

VERDICTS_SUFFIX = ".verdicts"
VERDICT_VERSION = 1
RECORD_KIND = "send-verdict"
MESSAGE_LIMIT = 500

_MODES = ("paper", "dry-run")
_SIDES = ("buy", "sell")
_SEQUENCE_MAX = 2 ** 64 - 1
# The order's own fields and its input's provenance: a later attempt of the same order key must repeat them.
_ORDER_FIELDS = ("mode", "input_sequence", "input_event_time", "instrument_id", "side", "quantity", "risk_reducing")
_OUTCOMES = ("passed", "refused", "error")
_LATER_KINDS = ("resend", "held-retry", "recheck")
_READ_SOURCES = ("engine-journal-snapshot", "none")
_INDEPENDENT = {"outcome": "not_built"}
_DISAGREEMENT = {"state": "not_compared", "reason": "the adapter's own check is not built"}


# Bidirectional formatting characters: they reorder what an operator reads.
_BIDI = frozenset("\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069")


def _one_line(text):
    """text on one physical line: every line break (str.splitlines' set), control character (C0, DEL, C1) and
    bidirectional formatting character becomes a space."""
    flat = " ".join(str(text).splitlines())
    return "".join(" " if ord(c) < 32 or 127 <= ord(c) <= 159 or c in _BIDI else c for c in flat)


class VerdictUnrecorded(Exception):
    """A verdict line could not be recorded. Its message is masked, on one line, and capped.

    The typed marker for a recording failure: a caller that must keep another
    exception's type attaches it with mark_unrecorded, and find_unrecorded
    finds it again.
    """

    def __init__(self, message, account_id=None):
        text = _one_line(mask_accounts(str(message), account_id))
        if len(text) > MESSAGE_LIMIT:
            text = text[:MESSAGE_LIMIT] + "..."
        super().__init__("verdict unsaved: " + text)


class VerdictFileExists(Exception):
    """create_verdict_file found something at the destination and left it untouched. Its message is masked and flat."""

    def __init__(self, path):
        super().__init__(_one_line(mask_account_numbers("{} exists; it is left as it is".format(path))))


class VerdictRecordInvalid(Exception):
    """The record is not exactly what VerdictLog writes; the message names the path and the line."""

    def __init__(self, path, line, why, account_id=None):
        super().__init__(_one_line(mask_accounts("{} line {}: {}".format(path, line, why), account_id)))


def mark_unrecorded(exc, failure):
    """Attach failure (a VerdictUnrecorded) to exc without changing exc's type; returns exc. TypeError otherwise."""
    if not isinstance(failure, VerdictUnrecorded):
        raise TypeError("mark_unrecorded takes a VerdictUnrecorded")
    exc.verdict_unrecorded = failure
    return exc


def find_unrecorded(exc):
    """The VerdictUnrecorded in exc, its marker, __cause__ or __context__ chain or ExceptionGroup members, or None.

    Safe on a cyclic chain.
    """
    seen = set()
    stack = [exc]
    while stack:
        cur = stack.pop()
        if cur is None or id(cur) in seen:
            continue
        seen.add(id(cur))
        if isinstance(cur, VerdictUnrecorded):
            return cur
        marker = getattr(cur, "verdict_unrecorded", None)
        if isinstance(marker, VerdictUnrecorded):
            return marker
        stack.extend((cur.__context__, cur.__cause__))
        if isinstance(cur, BaseExceptionGroup):
            stack.extend(m for m in cur.exceptions if isinstance(m, BaseException))
    return None


def _fsync_dir(path):
    fd = os.open(os.path.dirname(os.path.abspath(path)), os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def create_verdict_file(path):
    """Create an empty record at path, fsynced with its directory. Refuses anything already there (VerdictFileExists).

    This is the upgrade's only step: it never deletes, empties or replaces a
    file (AGENTS.md rule 6). O_EXCL refuses a symlink too, dangling or not.
    """
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | getattr(os, "O_CLOEXEC", 0)
    try:
        fd = os.open(path, flags, 0o640)
    except FileExistsError:
        raise VerdictFileExists(path) from None
    except OSError as err:
        raise VerdictUnrecorded("cannot create {}: {}".format(path, err)) from None
    try:
        os.fchmod(fd, 0o640)
        os.fsync(fd)
    except OSError as err:
        try:
            os.close(fd)
        except OSError:
            pass
        raise VerdictUnrecorded("cannot sync {}; the file is kept: {}".format(path, err)) from None
    try:
        os.close(fd)
    except OSError as err:
        raise VerdictUnrecorded("cannot close {}; the file is kept: {}".format(path, err)) from None
    try:
        _fsync_dir(path)
    except OSError as err:
        raise VerdictUnrecorded("cannot sync the directory of {}: {}".format(path, err)) from None


class _Twice(Exception):
    pass


def _stated_once(pairs):
    """json's object_pairs_hook: refuses a name stated twice. A twin of relay's, kept here so this module imports no relay."""
    obj = {}
    for name, value in pairs:
        if name in obj:
            raise _Twice(name)
        obj[name] = value
    return obj


def _no_constant(name):
    raise ValueError("{} is not allowed".format(name))


def _canonical(obj):
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), allow_nan=False, ensure_ascii=True)


def _is_int(v):
    return isinstance(v, int) and not isinstance(v, bool)


def _is_str(v):
    return isinstance(v, str) and v != ""


def _is_id(v):
    """Require a non-empty identifier of printable ASCII characters with no spaces.

    This keeps invisible characters and Unicode look-alikes from making two different order keys
    look the same (docs/manual/ibkr-adapter.md, "The send-verdict record").
    """
    return _is_str(v) and all("!" <= c <= "~" for c in v)


_UTC_FORMAT = "%Y-%m-%dT%H:%M:%S"
_UTC_SHAPE = re.compile(r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\.[0-9]{0,8}[1-9])?Z")


def _utc(v):
    """A UTC time as the engine writes it (RFC3339Nano in UTC: YYYY-MM-DDTHH:MM:SS, an optional fraction of 1 to 9
    digits with no trailing zero, then Z) that names a real calendar time."""
    shape = _UTC_SHAPE.fullmatch(v) if isinstance(v, str) else None
    if shape is None:
        return False
    try:
        return datetime.strptime(shape.group(1), _UTC_FORMAT).strftime(_UTC_FORMAT) == shape.group(1)
    except ValueError:
        return False


def _sequence(v):
    return _is_int(v) and 1 <= v <= _SEQUENCE_MAX


_HASH = re.compile(r"sha256:[0-9a-f]{64}")


def _hash(v):
    return isinstance(v, str) and _HASH.fullmatch(v) is not None


def _opt(check):
    return lambda v: v is None or check(v)


_DECIMAL = re.compile(r"(?:[1-9][0-9]*(?:\.[0-9]*[1-9])?|0\.[0-9]*[1-9])")


def _quantity(v):
    """A positive decimal string in one canonical spelling: no leading zero, no trailing fraction zero, never a
    float, a sign or an exponent; what FormatQuantity writes (internal/event/quantity.go): whole shares within
    int64, or at most four places within int64 ten-thousandths. Digits are counted before any int() conversion."""
    if not isinstance(v, str) or _DECIMAL.fullmatch(v) is None:
        return False
    whole, _, fraction = v.partition(".")
    units = whole + fraction.ljust(4, "0") if fraction else whole
    return len(fraction) <= 4 and len(units) <= len(str(_UNITS_MAX)) and int(units) <= _UNITS_MAX


# The caller's fields and their checks; the writer adds version, record, line, attempt, independent, disagreement
# and reservations.independent.
_ENTRY_CHECKS = {
    "at": _utc,
    "mode": lambda v: v in _MODES,
    "run": _opt(_is_id),
    "input_id": _is_id,
    "input_sequence": _opt(_sequence),
    "input_event_time": _opt(_utc),
    "client_order_id": _is_id,
    "instrument_id": _is_id,
    "side": lambda v: v in _SIDES,
    "quantity": _quantity,
    "risk_reducing": lambda v: isinstance(v, bool),
    "configuration_hash": _opt(_hash),
    "read_time": _opt(_utc),
    "read_time_fresh": lambda v: isinstance(v, bool),
    "read_time_source": lambda v: v in _READ_SOURCES,
    "attempt_kind": lambda v: v == "first" or v in _LATER_KINDS,
}
_WRITER_KEYS = ("version", "record", "line", "attempt", "independent", "disagreement")
_LINE_KEYS = frozenset(_ENTRY_CHECKS) | {"mirror", "reservations"} | frozenset(_WRITER_KEYS)


def _check_mirror(m):
    if not isinstance(m, dict) or set(m) != {"outcome", "limit", "detail"}:
        return "mirror must hold exactly outcome, limit and detail"
    if m["outcome"] not in _OUTCOMES:
        return "mirror outcome must be one of {}".format(", ".join(_OUTCOMES))
    if m["outcome"] == "passed":
        if m["limit"] is not None or m["detail"] is not None:
            return "a passed mirror carries no limit or detail"
    elif not (_is_str(m["limit"]) and _is_str(m["detail"])):
        return "a refused or error mirror carries a limit and a detail"
    return None


def _check_reservations(r, keys):
    if not isinstance(r, dict) or set(r) != keys:
        return "reservations must hold exactly {}".format(", ".join(sorted(keys)))
    if not isinstance(r["mirror"], list) or not all(_is_id(x) for x in r["mirror"]):
        return "reservations mirror must be a list of client order IDs"
    if not isinstance(r["mirror_applied"], bool):
        return "reservations mirror_applied must be true or false"
    return None


def _check_fields(obj):
    """Why obj's caller fields are not a valid verdict, or None."""
    for name, check in _ENTRY_CHECKS.items():
        if not check(obj[name]):
            return "field {} is not valid".format(name)
    if obj["read_time_source"] == "none":
        if obj["read_time"] is not None or obj["read_time_fresh"] is not False:
            return "with no reading, read_time is null and read_time_fresh false"
    elif obj["read_time"] is None:
        return "a reading carries its read_time"
    why = _check_mirror(obj["mirror"])
    if why is None and obj["mirror"]["outcome"] == "passed":
        why = _check_pass(obj)
    return why


def _check_pass(obj):
    """Why the mirrored check (limits.py check) could not have passed obj, or None.

    It refuses a risk-reducing buy, and anything but a risk-reducing sell without a fresh snapshot's net
    liquidation; a risk-reducing sell with no snapshot is exempt. limits.py LimitCheck gives no net liquidation
    without a triggering input's sequence and event time, so a pass names both. Freshness itself is judged by
    limits.py _fresh on the snapshot's as_of, which this record does not carry: read_time is the broker's read,
    which may follow the input for a post-close snapshot (ADR 0019), so it is not compared here.
    """
    if obj["configuration_hash"] is None:
        return "a passed mirror carries the configuration hash"
    if obj["risk_reducing"]:
        return "a passed mirror is never a risk-reducing buy" if obj["side"] != "sell" else None
    if obj["read_time_source"] == "none" or obj["read_time_fresh"] is not True:
        return "a passed mirror that is not a risk-reducing sell carries a fresh reading"
    if obj["input_sequence"] is None or obj["input_event_time"] is None:
        return "a passed mirror that is not a risk-reducing sell names its input's sequence and event time"
    return None


def _strings(value):
    """Every string in a parsed or entry value; nesting is bounded by the schema checks that run first."""
    if isinstance(value, str):
        yield value
    elif isinstance(value, dict):
        for k, v in value.items():
            yield k
            yield from _strings(v)
    elif isinstance(value, list):
        for v in value:
            yield from _strings(v)


def _clean_text(text, account_id=None):
    """Whether text holds no account number (configured or shaped like one), no line break or control character and no
    lone surrogate (which would not read back as written)."""
    return (mask_accounts(text, account_id) == text and _one_line(text) == text
            and not any(0xD800 <= ord(c) <= 0xDFFF for c in text))


def _order_conflict(obj, earlier):
    """Why obj differs from an earlier attempt of its order in the order's own fields, or None.

    earlier also holds the first configuration_hash any attempt named: a retry naming another is refused, since
    the mirrored check passed it under other limits. run is not compared: a resend after a restart is a new run.
    """
    if earlier is None:
        return None
    for name in _ORDER_FIELDS:
        if obj[name] != earlier[name]:
            return "field {} differs from an earlier attempt of the same order".format(name)
    if None not in (obj["configuration_hash"], earlier["configuration_hash"]):
        if obj["configuration_hash"] != earlier["configuration_hash"]:
            return "field configuration_hash differs from an earlier attempt of the same order"
    return None


def _check_line(obj, number, attempts, orders, account_id=None):
    """Why obj is not line number of a v1 record whose earlier order keys counted attempts, or None.

    orders maps an order key to its first line, for the order's own fields; account_id, when given, is refused in
    any string as the pattern's account numbers are (ADR 0028)."""
    if not isinstance(obj, dict) or set(obj) != _LINE_KEYS:
        return "the key set is not exactly the v1 schema's"
    if not _is_int(obj["version"]) or obj["version"] != VERDICT_VERSION:
        return "unknown schema version"
    if obj["record"] != RECORD_KIND:
        return "not a send-verdict record"
    if not _is_int(obj["line"]) or obj["line"] != number:
        return "line number is not {} (lines must run contiguously from 1)".format(number)
    why = _check_fields(obj) or _check_reservations(obj["reservations"], {"mirror", "mirror_applied", "independent"})
    if why:
        return why
    if obj["reservations"]["independent"] != "not_built" or obj["independent"] != _INDEPENDENT:
        return "the independent check must read not_built in v1"
    if obj["disagreement"] != _DISAGREEMENT:
        return "disagreement must read not_compared in v1"
    want = attempts.get((obj["input_id"], obj["client_order_id"]), 0) + 1
    if not _is_int(obj["attempt"]) or obj["attempt"] != want:
        return "attempt is not {} for its order".format(want)
    if (obj["attempt_kind"] == "first") != (want == 1):
        return "attempt_kind first belongs to attempt 1 only"
    if not all(_clean_text(text, account_id) for text in _strings(obj)):
        return "a string holds an account number, a line break or a control character"
    return _order_conflict(obj, orders.get((obj["input_id"], obj["client_order_id"])))


class Attributed:
    """Exactly one passed attempt for the order: line. A pass is not proof the order was sent."""

    def __init__(self, line):
        self.line = line


class Ambiguous:
    """More than one passed attempt for the order: candidates, in order. The record can't say which was sent."""

    def __init__(self, candidates):
        self.candidates = candidates


class NoPassingVerdict:
    """No passed attempt for the order: attempts, every line it has (possibly none)."""

    def __init__(self, attempts):
        self.attempts = attempts


class VerdictRecord:
    """A record read strictly: lines, in order."""

    def __init__(self, lines):
        self.lines = lines

    def _by_order(self):
        orders = {}
        for line in self.lines:
            orders.setdefault((line["input_id"], line["client_order_id"]), []).append(line)
        return orders

    def order_count(self):
        """Distinct orders, by (input_id, client_order_id)."""
        return len(self._by_order())

    def attempt_count(self):
        """Decision attempts: every line."""
        return len(self.lines)

    def attribution(self, input_id, client_order_id):
        """Attributed, Ambiguous or NoPassingVerdict for one order; never a guess from the last line."""
        attempts = self._by_order().get((input_id, client_order_id), [])
        passed = [x for x in attempts if x["mirror"]["outcome"] == "passed"]
        if len(passed) == 1:
            return Attributed(passed[0])
        if passed:
            return Ambiguous(passed)
        return NoPassingVerdict(attempts)


def _parse(path, data, account_id=None):
    """VerdictRecord from the file's bytes, or VerdictRecordInvalid. Never skips or repairs a line."""
    if data and not data.endswith(b"\n"):
        raise VerdictRecordInvalid(path, data.count(b"\n") + 1, "the last line is torn (no line end)", account_id)
    lines = []
    attempts = {}
    orders = {}
    for number, raw in enumerate(data.split(b"\n")[:-1], start=1):
        try:
            text = raw.decode("utf-8")
            obj = json.loads(text, object_pairs_hook=_stated_once, parse_constant=_no_constant)
        except _Twice:
            # The name is not quoted: it could hold an account number the pattern does not catch (ADR 0028).
            raise VerdictRecordInvalid(path, number, "a name is stated twice", account_id) from None
        except (ValueError, RecursionError):
            raise VerdictRecordInvalid(path, number, "not one JSON object in UTF-8", account_id) from None
        why = _check_line(obj, number, attempts, orders, account_id)
        if why is None and _canonical(obj) != text:
            why = "not written in the canonical form"
        if why:
            raise VerdictRecordInvalid(path, number, why, account_id)
        key = (obj["input_id"], obj["client_order_id"])
        attempts[key] = obj["attempt"]
        first = orders.setdefault(key, dict(obj))
        if first["configuration_hash"] is None:
            first["configuration_hash"] = obj["configuration_hash"]
        lines.append(obj)
    return VerdictRecord(lines)


def read_verdicts(path, account_id=None):
    """The record at path, read strictly (VerdictRecordInvalid on any departure from what VerdictLog writes).

    Opened without blocking and without following a link; anything but a regular file, or a file that cannot be
    opened, read or closed, is VerdictRecordInvalid (line 0); a close failure never replaces an earlier failure.
    Given account_id, a string holding the configured account is refused too (ADR 0028).
    """
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | getattr(os, "O_CLOEXEC", 0)
    try:
        fd = os.open(path, flags)
    except OSError as err:
        raise VerdictRecordInvalid(path, 0, "cannot open: {}".format(err.strerror), account_id) from None
    try:
        try:
            if not stat.S_ISREG(os.fstat(fd).st_mode):
                raise VerdictRecordInvalid(path, 0, "not a regular file", account_id)
            data = _read_all(fd)
        except OSError as err:
            raise VerdictRecordInvalid(path, 0, "cannot read: {}".format(err.strerror), account_id) from None
        record = _parse(path, data, account_id)
    except BaseException:
        try:
            os.close(fd)
        except OSError:
            pass
        raise
    try:
        os.close(fd)
    except OSError as err:
        raise VerdictRecordInvalid(path, 0, "cannot close: {}".format(err.strerror), account_id) from None
    return record


def _read_all(fd):
    chunks = []
    while True:
        chunk = os.read(fd, 1 << 16)
        if not chunk:
            return b"".join(chunks)
        chunks.append(chunk)


class VerdictLog:
    """Appends verdict lines to an existing record at path; account_id is masked out of every free text."""

    def __init__(self, path, account_id):
        self.path = path
        self.account_id = account_id

    def _fail(self, why):
        """Raise VerdictUnrecorded with the masked why. Never chained: a cause's text could hold the unmasked path or
        the configured account (ADR 0028)."""
        raise VerdictUnrecorded("{}: {}".format(self.path, why), account_id=self.account_id) from None

    def append(self, entry):
        """Validate entry, re-read the record strictly, and append its line, fsynced. Returns the line as written.

        entry holds every _ENTRY_CHECKS field plus mirror and reservations
        ({"mirror", "mirror_applied"}). Any failure is VerdictUnrecorded and,
        except a failed write, sync or close, leaves the file byte-identical.

        Precondition: the caller holds the relay's exclusive close lock for
        the whole call (see the module docstring); without it concurrent
        appends make the file unreadable, failing closed. After a failed
        write or sync, or a crash, the line may be in the file; after a
        failed close it is, whole and synced. A retry as "first" is then
        refused, but a retry as "resend", "held-retry" or "recheck" is
        accepted and counts one decision twice: after VerdictUnrecorded a
        person reads the file before any retry.
        """
        if not isinstance(entry, dict) or set(entry) != frozenset(_ENTRY_CHECKS) | {"mirror", "reservations"}:
            self._fail("the entry does not hold exactly the verdict fields")
        mirror = dict(entry["mirror"]) if isinstance(entry["mirror"], dict) else entry["mirror"]
        if isinstance(mirror, dict):
            for name in ("limit", "detail"):
                if isinstance(mirror.get(name), str):
                    mirror[name] = _one_line(mask_accounts(mirror[name], self.account_id))
        obj = dict(entry, mirror=mirror)
        why = _check_fields(obj) or _check_reservations(obj["reservations"], {"mirror", "mirror_applied"})
        if why:
            self._fail(why)
        if not all(_clean_text(text, self.account_id) for text in _strings(obj)):
            self._fail("a field holds an account number, a line break, a control character or a lone surrogate")
        flags = os.O_RDWR | os.O_APPEND | os.O_NOFOLLOW | os.O_NONBLOCK | getattr(os, "O_CLOEXEC", 0)
        try:
            fd = os.open(self.path, flags)
        except OSError as err:
            self._fail("cannot open the record (it is never created here): {}".format(err))
        try:
            self._append_fd(fd, obj)
        except BaseException:
            # A close failure here never replaces the failure already raised.
            try:
                os.close(fd)
            except OSError:
                pass
            raise
        try:
            os.close(fd)
        except OSError as err:
            self._fail("cannot close: {}".format(err))
        return obj

    def _append_fd(self, fd, obj):
        try:
            if not stat.S_ISREG(os.fstat(fd).st_mode):
                self._fail("not a regular file")
            os.lseek(fd, 0, os.SEEK_SET)
            data = _read_all(fd)
        except OSError as err:
            self._fail("cannot read: {}".format(err))
        try:
            record = _parse(self.path, data, self.account_id)
        except VerdictRecordInvalid as err:
            self._fail("the record fails the strict reader; nothing appended: {}".format(err))
        key = (obj["input_id"], obj["client_order_id"])
        attempt = 1 + sum(1 for x in record.lines if (x["input_id"], x["client_order_id"]) == key)
        if (obj["attempt_kind"] == "first") != (attempt == 1):
            self._fail("attempt_kind {} does not fit attempt {}".format(obj["attempt_kind"], attempt))
        obj.update(
            version=VERDICT_VERSION,
            record=RECORD_KIND,
            line=len(record.lines) + 1,
            attempt=attempt,
            independent=dict(_INDEPENDENT),
            disagreement=dict(_DISAGREEMENT),
            reservations=dict(obj["reservations"], independent="not_built"),
        )
        try:
            line = (_canonical(obj) + "\n").encode("utf-8")
        except (TypeError, ValueError) as err:
            self._fail("cannot serialise: {}".format(err))
        earlier = next((dict(x) for x in record.lines if (x["input_id"], x["client_order_id"]) == key), None)
        if earlier is not None:
            earlier["configuration_hash"] = next((x["configuration_hash"] for x in record.lines if (
                x["input_id"], x["client_order_id"]) == key and x["configuration_hash"] is not None), None)
        why = _check_line(obj, len(record.lines) + 1, {key: attempt - 1}, {key: earlier} if earlier else {},
                          self.account_id)
        if why:
            self._fail(why)
        try:
            _parse(self.path, data + line, self.account_id)
        except VerdictRecordInvalid as err:
            self._fail("the line would make the record fail the strict reader; nothing appended: {}".format(err))
        try:
            written = os.write(fd, line)
            if written != len(line):
                self._fail("short write ({} of {} bytes)".format(written, len(line)))
            os.fsync(fd)
        except OSError as err:
            self._fail("cannot write or sync: {}".format(err))
