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
file recorded and says so (NotDurable): re-recording would be refused.
"""
import hashlib
import json
import os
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


def _canonical(record):
    return json.dumps(record, sort_keys=True, separators=(",", ":"))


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
    """Writes ``record`` atomically and returns the path. Raises
    AlreadyRecorded if the file exists; leaves nothing behind on failure."""
    canonical = _canonical(record)   # fails before any file exists
    doc = json.dumps({"sha256": hashlib.sha256(canonical.encode()).hexdigest(), "record": record},
                     sort_keys=True)
    created = _missing_dirs(directory)
    os.makedirs(directory, exist_ok=True)
    final = os.path.join(directory, filename(record))
    fd, tmp = tempfile.mkstemp(dir=directory, suffix=".part")
    try:
        with os.fdopen(fd, "w") as f:
            f.write(doc)
            f.flush()
            os.fsync(f.fileno())
        try:
            os.link(tmp, final)   # fails if the recording exists
        except FileExistsError:
            raise AlreadyRecorded(final) from None
    finally:
        os.remove(tmp)
    try:
        for d in [os.path.abspath(directory)] + [os.path.dirname(c) for c in created]:
            _sync_dir(d)
    except OSError as e:
        raise NotDurable(final, e) from None
    return final


def read(path):
    with open(path) as f:
        return read_open(f, path)


def read_open(f, path):
    """The record in the open file ``f`` (named ``path`` for errors), checked
    against its digest as read does."""
    doc = json.load(f)
    digest = hashlib.sha256(_canonical(doc["record"]).encode()).hexdigest()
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
    """The rows of the recording at ``path`` (its ``key`` list), yielded one
    at a time, and its other fields put in ``header`` once the last row has
    been yielded. Checked against its digest as read does: Corrupt is raised
    after the last row, so a caller keeps nothing from the rows of a file
    that raises. Memory holds one row and CHUNK characters of the file, never
    the whole recording (the market's split and dividend recordings hold
    every listing's actions: docs/live-trading/lessons-2026-10.md L1).

    The digest is taken as the rows go by: write lays the file out with
    sorted keys, so the canonical text is the fields in the file's order. A
    file laid out otherwise (or one whose digest differs) is read whole by
    read, which decides; a layout this reader does not follow costs memory,
    never a refusal of a good recording."""
    yielded = 0
    with open(path) as f:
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
                        digest.update(((',' if yielded else '') + _canonical(row)).encode())
                        yielded += 1
                        yield row
                    text.take("]")
                    digest.update(b"]")
                else:
                    fields[name] = text.value()
                    digest.update(_canonical(fields[name]).encode())
            text.take("}")
            digest.update(b"}")
            text.take(",")
            if text.value() != "sha256":
                raise _Layout()
            text.take(":")
            stated = text.value()
            text.take("}")
            if text.peek() != "" or names != sorted(names) or key not in names:
                raise _Layout()
        except _Layout:
            stated = None
    if stated is None or digest.hexdigest() != stated:
        whole = read(path)   # raises Corrupt; else the layout was the reader's limit, not the file's fault
        rows = whole.get(key)
        if not isinstance(rows, list):
            raise Corrupt(path)
        yield from rows[yielded:]
        fields = {k: v for k, v in whole.items() if k != key}
    header.update(fields)
