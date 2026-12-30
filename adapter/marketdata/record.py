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

    Only a failure before the link leaves the final name unchanged; an
    existing recording raises AlreadyRecorded. After the link the complete
    recording is in place and exactly one of two failures can follow: a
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
    created = make_dirs(directory)
    final = os.path.join(directory, filename(record))
    fd, tmp = tempfile.mkstemp(dir=directory, suffix=".part")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(doc, f, sort_keys=True)   # written as encoded: the same text json.dumps gives
            f.flush()
            os.fsync(f.fileno())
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


def read(path, *, max_bytes=None):
    """Read and check the recording, limiting the open file's size on a verification fallback
    (docs/manual/market-data.md, "Memory the data job needs")."""
    if max_bytes is None:
        with open(path, encoding="utf-8") as f:
            return read_open(f, path)
    with open(path, "rb", buffering=0) as f:
        if os.fstat(f.fileno()).st_size > max_bytes:
            raise Corrupt("{} exceeds the whole-file verification limit of {} bytes".format(path, max_bytes))
        return read_open(f, path, max_bytes=max_bytes)


def _limited_text(f, path, max_bytes):
    # A restore can grow the file after fstat. Read one byte beyond the
    # limit at most, without allocating the full limit for small files.
    data = io.BytesIO()
    while chunk := f.read(min(CHUNK, max_bytes + 1 - data.tell())):
        data.write(chunk)
        if data.tell() > max_bytes:
            raise Corrupt("{} exceeds the whole-file verification limit of {} bytes".format(path, max_bytes))
    data.seek(0)
    with io.TextIOWrapper(data, encoding="utf-8") as text:
        return text.read()


def read_open(f, path, *, max_bytes=None):
    """The record in the open file ``f`` (named ``path`` for errors), checked
    against its digest as read does. Pass a UTF-8 text file for an ordinary read
    and an unbuffered binary file for a capped read.

    Fails closed: text that is not one complete JSON document (empty,
    truncated, not UTF-8, or nested too deeply to decode), or a document
    that is not an object holding "record", raises Corrupt naming the path,
    as a digest mismatch does."""
    try:
        doc = json.loads(f.read() if max_bytes is None else _limited_text(f, path, max_bytes))
    except (ValueError, RecursionError) as e:   # empty, truncated or too deeply nested text, or not JSON
        raise Corrupt("{} is not a recording: its text is not a complete JSON document ({})".format(path, e)) from e
    if not isinstance(doc, dict) or "record" not in doc:
        raise Corrupt("{} is not a recording: its document is not an object holding a \"record\"".format(path))
    digest = hashlib.sha256(canonical(doc["record"]).encode()).hexdigest()
    if digest != doc.get("sha256"):
        raise Corrupt(path)
    return doc["record"]


# Characters per streaming read, or bytes per verification fallback read.
CHUNK = 1 << 16
_DECODER = json.JSONDecoder()
_SPACE = " \t\n\r"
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


class _Layout(Exception):
    """The file is not laid out as write lays it out (or is not JSON)."""


class _Text:
    """A recording's text, read CHUNK characters at a time, each JSON value
    decoded whole once it has been read to its end."""

    def __init__(self, f, max_chars=None):
        self.f, self.buf, self.pos, self.eof = f, "", 0, False
        self.max_chars = max_chars
        self.header_chars = 0

    def _more(self):
        size = CHUNK
        if self.max_chars is not None:
            size = min(size, self.max_chars - (len(self.buf) - self.pos))
            if size <= 0:
                raise _Layout()
        chunk = self.f.read(size)
        if not chunk:
            self.eof = True
            return False
        self.buf, self.pos = self.buf[self.pos:] + chunk, 0
        return True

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
            raise _Layout()
        self.pos += 1

    def value(self, *, header=False):
        self.peek()
        while True:
            try:
                value, end = _DECODER.raw_decode(self.buf, self.pos)
                # raw_decode accepts the integer in "1." or "1e+" before the next digit arrives.
                if self.eof or type(value) not in (int, float) or (
                        end < len(self.buf) and not _NUMBER_TAIL.fullmatch(self.buf, end)):
                    if header and self.max_chars is not None:
                        self.header_chars += end - self.pos
                        if self.header_chars >= self.max_chars:
                            raise _Layout()
                    self.pos = end
                    return value
            except json.JSONDecodeError as error:
                if self.eof or not _incomplete(error):
                    raise _Layout() from None
            self._more()


def iter_rows(path, header, key="rows"):
    """Yield the recording's ``key`` rows and put its other fields in ``header`` after the last row.

    Normally hold one row and CHUNK characters (docs/live-trading/lessons-2026-10.md L1). Before yielding
    any row, defer to read if the text nests beyond STREAM_DEPTH anywhere, even in a value a repeated key
    replaces (docs/manual/market-data.md, "Memory the data job needs").

    The streamed digest is checked after the last row, so callers must discard all rows on failure.
    The stream refuses over-limit integers and out-of-order record fields immediately. Other layout
    failures can fall back to read only before the first row, since a repeated key could leave rows
    uncovered by the digest."""
    try:
        whole = nested_deeper_than_stream_depth(path)
    except UnicodeDecodeError:
        whole = True   # read reports Corrupt with the path and the byte offset in the whole file
    if whole:
        yield from _whole_rows(path, header, key)
    else:
        yield from _stream_rows(path, header, key, allow_whole=True)


def stream_checked(path, header, key="rows"):
    """Returns None when the text at ``path`` nests beyond STREAM_DEPTH anywhere, so the caller decides by
    a whole read. Otherwise return the _stream_rows iterator without a whole-file fallback, so verification
    can release the stream before a size-limited read (docs/manual/market-data.md, "Memory the data job needs").
    The scan raises UnicodeDecodeError, a ValueError, on text that is not UTF-8."""
    if nested_deeper_than_stream_depth(path):
        return None
    return _stream_rows(path, header, key, allow_whole=False)


def _stream_rows(path, header, key, *, allow_whole):
    """Yields each row of the ``key`` list, filling ``header`` with the other fields, normally holding one
    row and CHUNK characters. The streamed digest is checked after the last row and a mismatch is Corrupt,
    so callers discard every row on failure. Only iter_rows allows a layout unlike write's to fall back
    to read here, and only before the first row. A repeated key could leave earlier rows outside the digest.
    Only for text already checked against STREAM_DEPTH, as iter_rows and stream_checked do
    (docs/manual/market-data.md, "Memory the data job needs")."""
    yielded = 0
    with open(path, encoding="utf-8") as f:
        # Every UTF-8 character takes at least one byte. If one value needs more
        # characters, the verification fallback must refuse the file anyway.
        text = _Text(f, None if allow_whole else massive.MAX_PAGED_BYTES)
        digest, fields, stated = hashlib.sha256(), {}, None
        try:
            text.take("{")
            if text.value() != "record":
                raise _Layout()
            text.take(":")
            text.take("{")
            digest.update(b"{")
            previous, seen_rows = None, False
            while text.peek() != "}":
                if previous is not None:
                    text.take(",")
                name = text.value(header=True)
                if not isinstance(name, str) or (previous is not None and name <= previous):
                    if allow_whole:
                        raise Corrupt(path)
                    raise _Layout()
                text.take(":")
                digest.update(((',' if previous is not None else '') + json.dumps(name) + ":").encode())
                previous = name
                if name == key:
                    seen_rows = True
                    text.take("[")
                    digest.update(b"[")
                    while text.peek() != "]":
                        if yielded:
                            text.take(",")
                        row = text.value()
                        digest.update(((',' if yielded else '') + canonical(row)).encode())
                        yielded += 1
                        yield row
                    text.take("]")
                    digest.update(b"]")
                else:
                    fields[name] = text.value(header=True)
                    digest.update(canonical(fields[name]).encode())
            text.take("}")
            digest.update(b"}")
            text.take(",")
            if text.value() != "sha256":
                raise _Layout()
            text.take(":")
            stated = text.value()
            text.take("}")
            if text.peek() != "" or not seen_rows:
                raise _Layout()
        except ValueError:
            # Python's integer digit limit stops decoding immediately, even before the first row.
            # Only verification can retry with a capped read (manual, Market data, "Memory the data job needs").
            raise Corrupt(path) from None
        except _Layout:
            if yielded:
                raise Corrupt(path) from None
            stated = None
    if stated is not None:
        if digest.hexdigest() != stated:
            raise Corrupt(path)
        header.update(fields)
    elif allow_whole:
        yield from _whole_rows(path, header, key)
    else:
        raise Corrupt(path)


def _whole_rows(path, header, key):
    whole = read(path)
    rows = whole.get(key)
    if not isinstance(rows, list):
        raise Corrupt(path)
    yield from rows
    header.update({k: v for k, v in whole.items() if k != key})


# Nesting of objects and arrays, counted in a recording's text from the document itself, beyond which
# a check reads the recording whole (docs/manual/market-data.md, "Memory the data job needs").
STREAM_DEPTH = 64
_BRACKET = re.compile(r'[\[\]{}"]')
_STRING_STOP = re.compile(r'["\\]')   # a plain class, so skipping a string saves no state per character


def nested_deeper_than_stream_depth(path):
    """Check the text at ``path`` for nesting beyond STREAM_DEPTH, CHUNK characters at a time
    (docs/manual/market-data.md, "Memory the data job needs"). Decoding a row or field alone
    omits its enclosing containers from the decoder's recursion depth, and a repeated key can
    hide a deeply nested value. Count before decoding so neither can mask a whole-file refusal.
    Malformed text is counted as far as it goes and the reader that follows refuses it."""
    depth, in_string, text = 0, False, ""
    with open(path, encoding="utf-8") as f:
        while True:
            chunk = f.read(CHUNK)
            if not chunk:
                return False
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


def verify(path, key="rows"):
    """Check an existing recording against its digest (docs/manual/market-data.md, "Memory the data job needs").

    stream_checked scans the nesting and returns None beyond STREAM_DEPTH. Otherwise it returns the
    _stream_rows iterator, which holds the other fields and checks the digest after the last row.
    If streaming is skipped or fails, _verify_stream releases the rows and fields before read decides
    the result. Up to MAX_PAGED_BYTES this gives read's exact decision and error message. A larger
    file needing a whole read is Corrupt."""
    if not _verify_stream(path, key):
        read(path, max_bytes=massive.MAX_PAGED_BYTES)


def _verify_stream(path, key):
    try:
        rows = stream_checked(path, {}, key)
        if rows is None:
            return False
        for _ in rows:
            pass
    except (Corrupt, ValueError, RecursionError, AttributeError):
        return False
    return True
