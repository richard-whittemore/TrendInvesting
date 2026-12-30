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
import json
import os
import re
import stat
import tempfile

from . import kinds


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
        with os.fdopen(fd, "w") as f:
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


def open_recording(path):
    """Open a recording for reading and, for sectors-* paths only, refuse symlinks and nonregular files without blocking.

    A sector file can be replaced between lookup and any read, including
    the nesting scan (docs/manual/market-data.md, "Sector labels")."""
    if not os.path.basename(path).startswith("sectors-"):
        return open(path)

    def regular(name, flags):
        fd = os.open(name, flags | os.O_NONBLOCK | os.O_NOFOLLOW)
        try:
            if not stat.S_ISREG(os.fstat(fd).st_mode):
                raise Corrupt("{} is not a regular file".format(name))
            return fd
        except BaseException:
            os.close(fd)
            raise

    return open(path, opener=regular)


def read(path):
    with open_recording(path) as f:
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


# Characters read from a recording at a time by iter_rows.
CHUNK = 1 << 16
_DECODER = json.JSONDecoder()
_SPACE = " \t\n\r"


class _Layout(Exception):
    """The file is not laid out as write lays it out (or is not JSON)."""


class _Text:
    """A recording's text, read CHUNK characters at a time, each JSON value
    decoded whole once it has been read to its end."""

    def __init__(self, f):
        self.f, self.buf, self.pos, self.eof = f, "", 0, False

    def _more(self):
        chunk = self.f.read(CHUNK)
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

    def value(self):
        self.peek()
        while True:
            try:
                value, end = _DECODER.raw_decode(self.buf, self.pos)
                # A number at the end of what is read so far may go on in the next chunk.
                if end < len(self.buf) or self.eof:
                    self.pos = end
                    return value
            except ValueError:
                if self.eof:
                    raise _Layout() from None
            self._more()


def iter_rows(path, header, key="rows"):
    """Yield the recording's ``key`` rows and put its other fields in ``header`` after the last row.

    Normally hold one row and CHUNK characters (docs/live-trading/lessons-2026-10.md L1). Before yielding
    any row, defer to read if the text nests beyond STREAM_DEPTH anywhere, even in a value a repeated key
    replaces (docs/manual/market-data.md, "Memory the data job needs").

    The streamed digest is checked after the last row, so callers must discard all rows on failure.
    A layout unlike write's falls back to read only before the first row. After that it is Corrupt,
    since a repeated key could leave rows uncovered by the digest."""
    try:
        whole = nested_deeper_than_stream_depth(path)
    except UnicodeDecodeError:
        whole = True   # read reports Corrupt with the path and the byte offset in the whole file
    if whole:
        yield from _whole_rows(path, header, key)
    else:
        yield from _stream_rows(path, header, key)


def stream_checked(path, header, key="rows"):
    """Returns None when the text at ``path`` nests beyond STREAM_DEPTH anywhere, so the caller decides by
    a whole read; otherwise the iterator _stream_rows gives. The nesting scan runs here, once, so no caller
    can stream a text it has not checked (docs/manual/market-data.md, "Memory the data job needs").
    The scan raises UnicodeDecodeError, a ValueError, on text that is not UTF-8."""
    if nested_deeper_than_stream_depth(path):
        return None
    return _stream_rows(path, header, key)


def _stream_rows(path, header, key):
    """Yields each row of the ``key`` list, filling ``header`` with the other fields, normally holding one
    row and CHUNK characters. The streamed digest is checked after the last row and a mismatch is Corrupt,
    so callers discard every row on failure. A layout unlike write's falls back to read only before the
    first row; after that it is Corrupt, since a repeated key could leave rows uncovered by the digest.
    Only for text already checked against STREAM_DEPTH, as iter_rows and stream_checked do
    (docs/manual/market-data.md, "Memory the data job needs")."""
    yielded = 0
    with open_recording(path) as f:
        text, digest, fields, stated = _Text(f), hashlib.sha256(), {}, None
        try:
            text.take("{")
            if text.value() != "record":
                raise _Layout()
            text.take(":")
            text.take("{")
            digest.update(b"{")
            names = []
            while text.peek() != "}":
                if names:
                    text.take(",")
                name = text.value()
                if not isinstance(name, str):
                    raise _Layout()
                text.take(":")
                digest.update(((',' if names else '') + json.dumps(name) + ":").encode())
                names.append(name)
                if name == key:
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
                    fields[name] = text.value()
                    digest.update(canonical(fields[name]).encode())
            text.take("}")
            digest.update(b"}")
            text.take(",")
            if text.value() != "sha256":
                raise _Layout()
            text.take(":")
            stated = text.value()
            text.take("}")
            if text.peek() != "" or names != sorted(set(names)) or key not in names:
                raise _Layout()
        except _Layout:
            if yielded:
                raise Corrupt(path) from None
            stated = None
    if stated is not None:
        if digest.hexdigest() != stated:
            raise Corrupt(path)
        header.update(fields)
    else:
        yield from _whole_rows(path, header, key)


def _whole_rows(path, header, key):
    whole = read(path)
    rows = whole.get(key)
    if not isinstance(rows, list):
        raise Corrupt("{} has no {} list".format(path, key))
    yield from rows
    header.update({k: v for k, v in whole.items() if k != key})


# Nesting of objects and arrays, counted in a recording's text from the document itself, beyond which
# a check reads the recording whole (docs/manual/market-data.md, "Memory the data job needs").
STREAM_DEPTH = 64
_BRACKET = re.compile(r'[\[\]{}"]')
_STRING_STOP = re.compile(r'["\\]')   # a plain class, so skipping a string saves no state per character


def nested_deeper_than_stream_depth(path):
    """Whether the text at ``path`` nests objects and arrays more than STREAM_DEPTH levels, anywhere: in a
    row, in another field, or in a value a repeated key later replaces. Counted on the text, CHUNK
    characters at a time, before anything is decoded, so no decoded value can hide a level. Text that is
    not JSON is counted as far as it goes; the reader that follows refuses it."""
    depth, in_string, text = 0, False, ""
    with open_recording(path) as f:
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


def verify(path, key="rows", *, header=None):
    """Checks the recording at ``path`` against its digest, normally holding one row of its ``key`` list
    and CHUNK characters. It accepts and refuses exactly what read does, with the same
    exception and message. Used where a recording is checked and not used, as when a rerun or another job's
    write finds it already recorded (docs/manual/market-data.md, "Memory the data job needs").
    If requested, fill header with the verified object's fields other than key.

    read decides any refusal of stream_checked, including layouts read accepts and text it reports as Corrupt.
    A text nested more than STREAM_DEPTH levels anywhere is not streamed at all: read decides it, since
    decoding a value alone omits its enclosing containers from the decoder's recursion depth, and a
    repeated key can drop a deep value before anything decoded shows it.

    If stream_checked has already read a different layout whole, a second read here is needed only if that
    read failed or the record is not an object with a rows list. Dropping the exception before reading
    again keeps the peak near one whole read. A record in write's layout with no rows list can peak higher
    as stream_checked holds the other fields while reading the file whole."""
    fields = {}
    try:
        rows = stream_checked(path, fields, key)
        refused = rows is None
        if not refused:
            for _ in rows:
                pass
    except (Corrupt, ValueError, RecursionError, AttributeError):
        refused = True   # read after the except block, so the exception, and what its frames hold, is freed
    if refused:
        whole = read(path)
        if header is not None and isinstance(whole, dict):
            header.update((k, v) for k, v in whole.items() if k != key)
    elif header is not None:
        header.update(fields)
