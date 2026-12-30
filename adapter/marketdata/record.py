"""Recording layer: a fetched input becomes one immutable file the engines
read, so a replay never touches the network.

The file holds the record and a SHA-256 of its canonical JSON. A recording is
never overwritten (a replay must read what the live run read). The
`market.universe.snapshot` envelope encoding is a separate layer that reads
these files; it is not built here.

Installation follows ADR 0018: the hard link is the commit point, and the
name is durable only once its directory is synced, so after the link the
destination directory and the parent of every directory created to reach it
are synced, innermost first. A sync that fails after the link leaves the
file recorded and says so (NotDurable): re-recording would be refused. The
sync is made even when removing the temporary file fails after the link;
once the sync succeeds that failure is raised as NotCleanedUp, which names
the installed file (a failed sync is NotDurable, whatever the removal did).
"""
import codecs
import contextlib
import hashlib
import io
import json
import os
import re
import tempfile

from . import kinds, massive


class AlreadyRecorded(Exception):
    pass


class Corrupt(Exception):
    pass


class NotDurable(Exception):
    """The recording is installed at ``path``, but a directory sync failed."""

    def __init__(self, path, err):
        super().__init__("{} is recorded, but syncing its directory failed: {}; confirm it reads, "
                         "do not record it again".format(path, err))
        self.path = path


class NotCleanedUp(Exception):
    """The recording is installed at ``path`` and its directory synced, but removing ``temporary`` failed."""

    def __init__(self, path, temporary, err):
        super().__init__("{} is recorded and its directory synced, but removing its temporary file {} failed: {}; "
                         "keep the recording, do not record or re-fetch it again (a second write to that name is "
                         "refused), and remove the temporary file by hand once the fault is fixed".format(
                             path, temporary, err.strerror or err))
        self.path = path
        self.temporary = temporary


def _sync_dir(path):
    if os.name == "nt":   # directories cannot be synced on Windows
        return
    fd = os.open(path, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def _missing_dirs(directory):
    """The directories, innermost first, that do not exist yet on the way to ``directory``."""
    out, d = [], os.path.abspath(directory)
    while not os.path.isdir(d):
        out.append(d)
        parent = os.path.dirname(d)
        if parent == d:
            break
        d = parent
    return out


def make_dirs(directory):
    """Creates ``directory`` and any missing folders on the way to it; returns those it created, innermost
    first, for sync_parents (ADR 0018: a created directory is a name in its parent)."""
    created = _missing_dirs(directory)
    os.makedirs(directory, exist_ok=True)
    return created


def sync_parents(created):
    """Syncs the parent of each directory in ``created`` (make_dirs's list), innermost first, so every
    directory a write created survives a power cut as a name (ADR 0018, "The link is the commit point")."""
    for c in created:
        _sync_dir(os.path.dirname(c))


def canonical(record):
    """The canonical JSON of a record or row: sorted keys, no spaces. The recording's digest is taken over it."""
    return json.dumps(record, sort_keys=True, separators=(",", ":"))


# The encoder of canonical's text, used by write to encode it a chunk at a
# time: json.dumps's defaults (ASCII escapes, NaN and Infinity allowed) with
# canonical's sorted keys and separators.
_CANONICAL = json.JSONEncoder(sort_keys=True, separators=(",", ":"))


def filename(record):
    """kind_session.json; a record covering a window (``from``) is named
    kind_from_session.json. FX fetches append their UTC timestamp, per the
    manual's Dividend currencies recording rule."""
    if record["kind"] == kinds.FX and record.get("session") != 'bootstrap':
        stamp = record['fetched_at'].replace('-', '').replace(':', '')
        return "{}_{}_{}.json".format(record['kind'], record['session'], stamp)
    if record.get("from"):
        return "{}_{}_{}.json".format(record["kind"], record["from"], record["session"])
    return "{}_{}.json".format(record["kind"], record["session"])


def write(directory, record):
    """Install ``record`` by hard link and return its path (ADR 0018).

    Only a failure before the link leaves the final name unchanged. A
    refused temporary file raises Corrupt for the new record. An existing
    recording at link time raises AlreadyRecorded. After the link the
    complete recording is in place and exactly one of two failures can follow: a
    directory sync failure raises NotDurable (even when the temporary file
    could not be removed either), and a failure to remove the temporary
    file, with every sync done, raises NotCleanedUp.
    """
    # The digest is taken over the canonical text chunk by chunk, so that
    # text is never held whole, as a string or as bytes. Encoding the whole
    # record here fails before any file or directory exists, and so does a
    # record nested deeper than the interpreter's recursion limit (about
    # 1,000 levels; recordings are a few levels deep), which raises
    # RecursionError.
    digest = hashlib.sha256()
    for chunk in _CANONICAL.iterencode(record):
        digest.update(chunk.encode())
    doc = {"sha256": digest.hexdigest(), "record": record}
    final = os.path.join(directory, filename(record))
    # Keep the temporary file on the hard link's filesystem (ADR 0018)
    # without creating destination directories before validation.
    missing = _missing_dirs(directory)
    tmp_dir = os.path.dirname(missing[-1]) if missing else directory
    fd, tmp = tempfile.mkstemp(dir=tmp_dir, suffix=".part")
    try:
        with os.fdopen(fd, "w+") as f:
            json.dump(doc, f, sort_keys=True)   # written as encoded: the same text json.dumps gives
            # Check the serialized document before the ADR 0018 commit point.
            # Escapes, separators and the enclosing objects count toward the limits.
            f.seek(0)
            label = "new record for {} not installed: temporary file".format(final)
            if record["kind"] in ("grouped", "splits", "dividends", "sectors-nasdaq"):
                key = "bars" if record["kind"] == "grouped" else "rows"
                for _ in stream_checked(label, {}, key, file=f.buffer):
                    pass
            else:
                _scan(f.buffer, label)
            os.fsync(f.fileno())
        created = make_dirs(directory)
        try:
            os.link(tmp, final)   # fails if the recording exists
        except FileExistsError:
            raise AlreadyRecorded(final) from None
    except BaseException as failure:
        remove_temporary(tmp, failure)
        raise
    removal = remove_temporary(tmp)
    try:
        _sync_dir(os.path.abspath(directory))
        sync_parents(created)
    except OSError as e:
        raise NotDurable(final, e) from removal
    if removal is not None:
        raise NotCleanedUp(final, tmp, removal) from removal
    return final


def remove_temporary(tmp, failure=None):
    """Removes the temporary file tmp and returns the error if it cannot, or None.

    After the link the caller still makes the directory sync that makes the
    name durable (ADR 0018), then raises the returned error as NotCleanedUp. With failure,
    the exception that stopped the install, a removal error is only noted on
    failure, which the caller re-raises: why nothing was installed is what is
    reported, never the stray file's removal.
    """
    try:
        os.remove(tmp)
    except OSError as e:
        if failure is not None:
            failure.add_note("the temporary file could not be removed: {}".format(e.strerror or e))
        return e
    return None


def read(path):
    with open(path) as f:
        return read_open(f, path)


def read_open(f, path):
    """The record in the open file ``f`` (named ``path`` for errors), checked
    against its digest as read does.

    Fails closed: text that is not one complete JSON document (empty,
    truncated, not UTF-8, or nested too deeply to decode), or a document
    that is not an object holding "record", raises Corrupt naming the path,
    as a digest mismatch does."""
    try:
        doc = json.load(f)
    except (ValueError, RecursionError) as e:   # empty, truncated or too deeply nested text, or not JSON
        raise Corrupt("{} is not a recording: its text is not a complete JSON document ({})".format(path, e)) from e
    if not isinstance(doc, dict) or "record" not in doc:
        raise Corrupt("{} is not a recording: its document is not an object holding a \"record\"".format(path))
    digest = hashlib.sha256(canonical(doc["record"]).encode()).hexdigest()
    if digest != doc.get("sha256"):
        raise Corrupt(path)
    return doc["record"]


# Bytes per read. Both passes use the same open file and the same byte limit
# (docs/manual/market-data.md, "Memory the data job needs").
CHUNK = 1 << 16
MAX_VALUE_BYTES = 1 << 20
MAX_HEADER_BYTES = 1 << 16
_SPACE = " \t\n\r"


def _chunks(f):
    """Decode UTF-8 incrementally, allowing one probe byte if the file grows after fstat."""
    decoder = codecs.getincrementaldecoder("utf-8")()
    remaining = massive.MAX_PAGED_BYTES
    while True:
        data = f.read(min(CHUNK, remaining + 1))
        remaining -= len(data)
        if remaining < 0:
            raise ValueError("exceeds the verification limit of {} bytes".format(massive.MAX_PAGED_BYTES))
        text = decoder.decode(data, final=not data)
        if text:
            yield text
        if not data:
            break


def _check_order(previous, name):
    if previous is not None and name <= previous:
        raise ValueError("repeated or out-of-order field name")


def _ordered_object(pairs):
    # Check nested objects before JSON can silently replace a repeated field.
    previous = None
    for name, _ in pairs:
        _check_order(previous, name)
        previous = name
    return dict(pairs)


_DECODER = json.JSONDecoder(object_pairs_hook=_ordered_object)
_SCALAR_END = re.compile(r"[\s,}\]]")
_NUMBER_TAIL = re.compile(r"\.|[eE][+-]?")


def _incomplete(error):
    """Whether more text could complete the token at the JSON decoder's error position."""
    text, pos = error.doc, error.pos
    if pos == len(text) or error.msg.startswith("Unterminated string"):
        return True
    if error.msg == "Expecting value":
        # A chunk can end between a number's minus sign and its first digit (RFC 8259 §6).
        if pos == len(text) - 1 and text[pos] == "-":
            return True
        literals = ("true", "false", "null", "NaN", "Infinity", "-Infinity")
        return any(len(text) - pos < len(word) and word.startswith(text[pos:]) for word in literals)
    if error.msg.startswith(r"Invalid \u"):
        return re.fullmatch(r"u[0-9a-fA-F]{0,4}", text[pos:]) is not None
    return error.msg == "Expecting ',' delimiter" and _NUMBER_TAIL.fullmatch(text, pos) is not None


class _Text:
    """Decode one JSON value at a time, retaining only the unconsumed text across reads."""

    def __init__(self, f):
        self.chunks, self.buf, self.pos = _chunks(f), "", 0
        self.value_bytes = 0

    def _more(self):
        self.buf, self.pos = next(self.chunks, ""), 0
        return bool(self.buf)

    def peek(self):
        while True:
            while self.pos < len(self.buf) and self.buf[self.pos] in _SPACE:
                self.pos += 1
            if self.pos < len(self.buf):
                return self.buf[self.pos]
            if not self._more():
                return ""

    def take(self, char):
        if self.peek() != char:
            raise ValueError("expected {!r}".format(char))
        self.pos += 1

    def value(self):
        first = self.peek()
        if not first:
            raise ValueError("missing JSON value")
        # The usual row fits in the current chunk. Never retry raw_decode
        # on a growing prefix (manual, Market data, "Memory the data job needs").
        if first not in "-0123456789":
            try:
                value, end = _DECODER.raw_decode(self.buf, self.pos)
            except json.JSONDecodeError as error:
                if not _incomplete(error):
                    raise ValueError("invalid JSON: {}".format(error.msg)) from error
            else:
                self.value_bytes = len(self.buf[self.pos:end].encode())
                if self.value_bytes > MAX_VALUE_BYTES:
                    raise ValueError("value exceeds {} bytes".format(MAX_VALUE_BYTES))
                self.pos = end
                return value
        return self._buffered_value(first)

    def _buffered_value(self, first):
        """Locate the end of a split value or number across chunks (RFC 8259 §§3–7).
        Retain quote and escape state, leaving the delimiter for the caller."""
        parts = io.StringIO()
        self.value_bytes = depth = 0
        quoted = escaped = False
        scalar = first not in '"[{'
        while True:
            start = self.pos
            if scalar:
                stop = _SCALAR_END.search(self.buf, start)
                self.pos = stop.start() if stop else len(self.buf)
                complete = stop is not None
            else:
                complete = False
                while self.pos < len(self.buf):
                    if escaped:
                        self.pos += 1
                        escaped = False
                        continue
                    match = (_STRING_STOP if quoted else _BRACKET).search(self.buf, self.pos)
                    if not match:
                        self.pos = len(self.buf)
                        break
                    self.pos, char = match.end(), match.group()
                    if char == '"':
                        quoted = not quoted
                    elif quoted:
                        escaped = True
                    elif char in "[{":
                        depth += 1
                    else:
                        depth -= 1
                    if not quoted and depth == 0:
                        complete = True
                        break
            piece = self.buf[start:self.pos]
            self.value_bytes += len(piece.encode())
            if self.value_bytes > MAX_VALUE_BYTES:
                raise ValueError("value exceeds {} bytes".format(MAX_VALUE_BYTES))
            parts.write(piece)
            if complete or not self._more():
                break
        try:
            return _DECODER.decode(parts.getvalue())
        except json.JSONDecodeError as error:
            raise ValueError("invalid JSON: {}".format(error.msg)) from error


def iter_rows(path, header, key="rows"):
    """Replay the rows and supply the other fields in header after the last row.

    Discard all rows on failure. The digest follows the rows and replay never retries
    (docs/manual/market-data.md, "Memory the data job needs")."""
    yield from stream_checked(path, header, key)


def _scan(f, path):
    """Check the serialized size and depth (manual, Market data, "Memory the data job needs").
    Start at byte zero and keep the descriptor open for any subsequent decoding."""
    before = os.fstat(f.fileno())
    if before.st_size > massive.MAX_PAGED_BYTES:
        raise Corrupt("{} exceeds the verification limit of {} bytes".format(path, massive.MAX_PAGED_BYTES))
    f.seek(0)
    if nested_deeper_than_stream_depth(f):
        raise Corrupt("{} nesting exceeds {} levels".format(path, STREAM_DEPTH))
    return before


def stream_checked(path, header, key="rows", *, file=None):
    """Scan nesting and stream rows from the same open file, without a whole-file retry
    (docs/manual/market-data.md, "Memory the data job needs"). Discard all rows on failure."""
    with (open(path, "rb", buffering=0) if file is None else contextlib.nullcontext(file)) as f:
        try:
            before = _scan(f, path)

            def check_unchanged():
                current = os.fstat(f.fileno())
                if (before.st_size, before.st_mtime_ns) != (current.st_size, current.st_mtime_ns):
                    raise ValueError("recording changed during verification")

            f.seek(0)
            check_unchanged()
            fields = yield from _stream_rows(_Text(f), key)
            check_unchanged()
            header.update(fields)
        except UnicodeDecodeError as e:
            raise Corrupt("{} is not valid UTF-8".format(path)) from e
        except (ValueError, RecursionError) as e:
            raise Corrupt("{} is not a recording: {}".format(path, e)) from e


def _stream_rows(text, key):
    """Check write's field order and digest, normally holding one row and the other fields
    (docs/live-trading/lessons-2026-10.md L1). Return the fields only after the digest passes."""
    text.take("{")
    if text.value() != "record":
        raise ValueError("expected record first")
    text.take(":")
    if text.peek() != "{":
        raise ValueError("record must be an object")
    text.take("{")
    digest = hashlib.sha256(b"{")
    fields, previous, seen_rows = {}, None, False
    header_bytes = 0
    while text.peek() != "}":
        if previous is not None:
            text.take(",")
        name = text.value()
        if not isinstance(name, str):
            raise ValueError("expected a field name")
        _check_order(previous, name)
        text.take(":")
        digest.update(((',' if previous is not None else '') + json.dumps(name) + ":").encode())
        previous = name
        if name == key:
            seen_rows = True
            if text.peek() != "[":
                raise ValueError("expected a list of {}".format(key))
            text.take("[")
            digest.update(b"[")
            first = True
            while text.peek() != "]":
                if not first:
                    text.take(",")
                    digest.update(b",")
                row = text.value()
                digest.update(canonical(row).encode())
                first = False
                yield row
            text.take("]")
            digest.update(b"]")
        else:
            header_bytes += text.value_bytes
            value = text.value()
            header_bytes += text.value_bytes
            if header_bytes > MAX_HEADER_BYTES:
                raise ValueError("header exceeds {} bytes".format(MAX_HEADER_BYTES))
            fields[name] = value
            digest.update(canonical(value).encode())
    text.take("}")
    if not seen_rows:
        raise ValueError("missing {} list".format(key))
    digest.update(b"}")
    text.take(",")
    if text.value() != "sha256":
        raise ValueError("expected sha256 after record")
    text.take(":")
    if text.peek() != '"':
        raise ValueError("sha256 must be a string")
    stated = text.value()
    text.take("}")
    if text.peek():
        raise ValueError("trailing text after recording")
    if digest.hexdigest() != stated:
        raise ValueError("sha256 digest mismatch")
    return fields


# Count objects and arrays from the document itself, before decoding any row.
STREAM_DEPTH = 64
_BRACKET = re.compile(r'[\[\]{}"]')
_STRING_STOP = re.compile(r'["\\]')   # a plain class, so skipping a string saves no state per character


def nested_deeper_than_stream_depth(f):
    """Check the open file's text before yielding any row (manual, Market data, "Memory the data job needs").
    Count enclosing containers and values a repeated key could hide from the decoder."""
    depth, in_string, text = 0, False, ""
    for chunk in _chunks(f):
        text += chunk
        pos = 0
        while True:
            while in_string:
                match = _STRING_STOP.search(text, pos)
                if match is None or match.group() == "\\" and match.end() == len(text):
                    break
                pos = match.end() + (match.group() == "\\")   # a backslash and the character it escapes
                in_string = match.group() != '"'
            if in_string:   # the string, or an escape in it, goes on in the next chunk
                pos = len(text) if match is None else match.start()
                break
            match = _BRACKET.search(text, pos)
            if match is None:
                pos = len(text)
                break
            pos, char = match.end(), match.group()
            if char == '"':
                in_string = True
            elif char in "[{":
                depth += 1
                if depth > STREAM_DEPTH:
                    return True
            else:
                depth -= 1
        text = text[pos:]
    return False


def verify(path, key="rows"):
    """Check an existing recording by consuming the same stream as replay
    (docs/manual/market-data.md, "Memory the data job needs")."""
    for _ in stream_checked(path, {}, key):
        pass
