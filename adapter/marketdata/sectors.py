"""Sector labels for the universe snapshot, recorded once per session.

Source (docs/live-trading/plan.md section 4, "Sectors", chosen 2026-10-15
on docs/research/sector-labels-2026-10.md): the GICS sector in iShares'
daily IWV (Russell 3000) holdings file where it lists a stock, else the
sector in Nasdaq's stock screener; a stock neither labels has no label, and
the momentum rule ranks it uncapped, as the backtest ranked a stock with no
Morningstar sector (ADR 0026 point 8, the owner's decision of 2026-10-18).
A file whose sector column is missing, or a session in which no label maps,
is refused rather than written as empty labels; the momentum rule withholds
a month with too many unlabelled names as labels-missing.

Both sources' sectors are mapped by name onto Morningstar's eleven sectors,
the scheme the backtest's cap counted (QuantConnect's MorningstarSectorCode),
using the mappings the sector-label study measured with
(research/edge-search/sectors/compare.py, and the Nasdaq table in the study's
part 4). One vocabulary is needed because the cap counts picks per label: a
technology stock GICS calls "Information Technology" and one Nasdaq calls
"Technology" must count against the same cap. A label a mapping does not
name (Nasdaq's "Miscellaneous", an empty sector, iShares' cash rows) is no
label from that source. The mapping is a judgment, not an official
concordance; the recordings keep each source's own label.

Neither source needs a key. Both responses are recorded whole (the iShares
CSV text, the screener's rows), so the labels can be re-derived. Only the
sources not yet recorded for the session are fetched. No labels are
installed unless every one fetched answered usably. A parsed source
mapping none of its unambiguous rows leaves a write-once refusal instead
(ADR 0026, note of 2026-12-31).

Both sources serve only today's file, so a session's labels are fetched
while that session is the latest one: after its close plus the settle delay
(steps.SETTLE) and before the next session's close. A fetch for a past
session is refused (Backdated) before each source is asked and as soon as
a download completes, or fails, after the window, and ``latest`` refuses a recording
whose fetch time falls outside its session's close-to-next-close window,
so a backtest never reads labels taken after the fact.
"""
import contextlib
import csv
import datetime as dt
import hashlib
import io
import json
import os
import re
import stat
import urllib.error
import urllib.parse
import urllib.request

from . import massive, nyse_calendar, record
from .massive import HostOnlyRedirect, MarketDataError, https_on, read_bounded
from .steps import SETTLE, MissingData, _now, require_settled, utc_stamp

IWV_SOURCE = "ishares-iwv-gics"
NASDAQ_SOURCE = "nasdaq-screener"
# The fund page's own Download link (docs/manual/market-data.md, "Sector
# labels"): since 2026-11-11 the older .ajax download answers with the page.
IWV_URL = "https://www.ishares.com/us/products/239714/ishares-russell-3000-etf/latest-holdings.csv"
NASDAQ_URL = "https://api.nasdaq.com/api/screener/stocks?tableonly=true&download=true"
HOSTS = ("www.ishares.com", "api.nasdaq.com")
# A source body is read under a byte cap and an overall deadline, so a stalled
# or oversized response is refused by name.
MAX_DOWNLOAD_BYTES = 32 * 1024 * 1024
DOWNLOAD_SECONDS = 180
# Both sites refuse a request without a browser-like User-Agent.
USER_AGENT = "Mozilla/5.0 (compatible; TrendInvesting market-data step)"

MORNINGSTAR_SECTORS = ("Basic Materials", "Consumer Cyclical", "Financial Services", "Real Estate",
                       "Consumer Defensive", "Healthcare", "Utilities", "Communication Services",
                       "Energy", "Industrials", "Technology")
#: iShares' GICS sector names onto Morningstar's (compare.py's GICS_TO_MORNINGSTAR).
GICS_SECTORS = {"Materials": "Basic Materials", "Consumer Discretionary": "Consumer Cyclical",
                "Financials": "Financial Services", "Real Estate": "Real Estate",
                "Consumer Staples": "Consumer Defensive", "Health Care": "Healthcare",
                "Utilities": "Utilities", "Communication": "Communication Services",
                "Energy": "Energy", "Industrials": "Industrials", "Information Technology": "Technology"}
#: Nasdaq's screener sector names onto Morningstar's (the study's part 4 table).
NASDAQ_SECTORS = {"Basic Materials": "Basic Materials", "Consumer Discretionary": "Consumer Cyclical",
                  "Finance": "Financial Services", "Real Estate": "Real Estate",
                  "Consumer Staples": "Consumer Defensive", "Health Care": "Healthcare",
                  "Utilities": "Utilities", "Telecommunications": "Communication Services",
                  "Energy": "Energy", "Industrials": "Industrials", "Technology": "Technology"}


class Unusable(MarketDataError):
    """A source answered with something that is not its usual file."""


class Backdated(MarketDataError):
    """Labels fetched for, or recorded under, a session that was no longer
    the latest one when they were fetched."""


def norm(ticker):
    """A ticker without punctuation, upper case: Massive writes "BRK.B",
    iShares "BRKB", Nasdaq "BRK/B"."""
    return re.sub(r"[^A-Z0-9]", "", ticker.upper())


_is_source = https_on(*HOSTS)

OPENER = urllib.request.build_opener(HostOnlyRedirect(_is_source, "redirect off the sector sources refused"))


def http_get(url, opener=OPENER.open):
    """(text, URL read) for ``url``, which, like every redirect followed from
    it, must be HTTPS on one of the two sources' hosts. The URL read is the
    last hop's, so a recording names where its body actually came from."""
    parts = urllib.parse.urlsplit(url)
    if not _is_source(url):
        raise MarketDataError("refusing a URL outside the sector sources: {}://{}".format(parts.scheme, parts.netloc))
    req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT, "Accept": "*/*"})
    try:
        with opener(req, timeout=60) as resp:
            read_from = resp.geturl()
            if not _is_source(read_from):
                raise MarketDataError("refusing a response read outside the sector sources")
            return read_bounded(resp, "sector source", MAX_DOWNLOAD_BYTES, DOWNLOAD_SECONDS).decode("utf-8-sig"), read_from
    except urllib.error.HTTPError as e:
        raise MarketDataError("HTTP {} from {}".format(e.code, parts.netloc)) from None
    except (urllib.error.URLError, OSError, UnicodeDecodeError) as e:
        raise MarketDataError("request to {} failed: {}".format(parts.netloc, type(e).__name__)) from None


def parse_iwv(text):
    """(as-of text, {ticker: GICS sector}) from an iShares holdings CSV's
    equity rows."""
    lines = [line.lstrip("﻿") for line in text.splitlines()]
    start = next((i for i, line in enumerate(lines) if line.startswith("Ticker,")), None)
    if start is None:
        raise Unusable("no 'Ticker,' header: not an iShares holdings file")
    as_of = next((line.split(",", 1)[1].strip().strip('"') for line in lines[:start]
                  if line.startswith("Fund Holdings as of,")), None)
    reader = csv.DictReader(io.StringIO("\n".join(lines[start:])))
    if "Sector" not in (reader.fieldnames or ()):
        # A renamed column would read as no label for every row, which the
        # momentum rule ranks with no sector cap: refused, not emitted empty.
        raise Unusable("the iShares file has no 'Sector' column")
    rows = {}
    for row in reader:
        # A ticker with no letter or digit (iShares writes "-" for some holdings) labels no stock, so it is
        # skipped rather than let its sector satisfy the vocabulary check (docs/manual/market-data.md,
        # "Encoding").
        if row.get("Asset Class") == "Equity" and row.get("Ticker") and norm(row["Ticker"]):
            _put(rows, norm(row["Ticker"]), (row.get("Sector") or "").strip())
    if not rows:
        raise Unusable("the iShares file lists no equity")
    return as_of, _unambiguous(rows)


def _nasdaq_rows(rows):
    """Check each screener row at fetch, verification and replay (docs/manual/market-data.md, "Encoding").
    Exhaust the rows to check that the source still supplies a sector field."""
    has_sector = False
    for row in rows:
        # A symbol with no letter or digit normalises to no ticker: its sector would label no stock yet could
        # satisfy the vocabulary check (docs/manual/market-data.md, "Encoding").
        if (not isinstance(row, dict) or not massive._text(row.get("symbol")) or not norm(row["symbol"])
                or (row.get("sector") is not None and not isinstance(row["sector"], str))):
            raise Unusable("invalid screener row")
        has_sector |= "sector" in row
        yield row
    if not has_sector:
        # As for the iShares column: a renamed field is refused, not read as
        # no label for every row.
        raise Unusable("the screener response has no 'sector' field")


def parse_nasdaq(body):
    """{symbol: sector} from the screener's JSON response."""
    data = body.get("data") if isinstance(body, dict) else None
    if not isinstance(data, dict) or not isinstance(data.get("rows"), list):
        raise Unusable("the screener response has no rows of symbols")
    return _nasdaq_sectors(data["rows"])


def _nasdaq_sectors(rows):
    """{symbol: sector} from screener rows, each checked as it is read."""
    out = {}
    for r in _nasdaq_rows(rows):
        _put(out, norm(r["symbol"]), (r.get("sector") or "").strip())
    return _unambiguous(out)


_AMBIGUOUS = object()


def _put(rows, key, sector):
    """Two rows that normalise to one ticker with different sectors label it
    ambiguously, so neither is used."""
    if key in rows and rows[key] != sector:
        rows[key] = _AMBIGUOUS
    else:
        rows[key] = sector


def _unambiguous(rows):
    return {k: v for k, v in rows.items() if v is not _AMBIGUOUS}


def _vocabulary(kind, rows):
    """Raise Unusable when a source that parsed unambiguous rows maps none of them (ADR 0026 point 8,
    amendment of 2026-10-18: refused is "a session in which either source that parsed maps none of its
    labels"). Shared by the download, the check of a recording on disk and ``labels``, so a recording
    whose own vocabulary the labels would refuse is never written or passed as checked. A source whose
    every row was ambiguous has no vocabulary to judge and is skipped. If both sources are skipped,
    the pair cannot clear a refusal (ADR 0026, note of 2026-12-31)."""
    name, table = {"sectors-iwv": ("iShares", GICS_SECTORS), "sectors-nasdaq": ("screener", NASDAQ_SECTORS)}[kind]
    if rows and not any(s in table for s in rows.values()):
        raise Unusable("none of the {} source's sectors map onto a Morningstar sector".format(name))
    return rows


def labels(iwv, nasdaq):
    """{normalised ticker: (Morningstar sector, source)} from the two
    recordings: IWV's GICS label where it maps, else Nasdaq's, else none.
    Raises Unusable when a source that parsed unambiguous rows maps none of
    them: each normally maps thousands, so none is a renamed vocabulary or a
    broken file, which the other source would otherwise cover unseen (ADR 0026
    point 8, amendment of 2026-10-18). A source whose every row was
    ambiguous has no vocabulary to judge and is skipped."""
    out = {}
    nasdaq_rows = parse_nasdaq({"data": {"rows": nasdaq["rows"]}})
    iwv_rows = parse_iwv(iwv["body"])[1]
    _vocabulary("sectors-nasdaq", nasdaq_rows)
    _vocabulary("sectors-iwv", iwv_rows)
    for ticker, sector in nasdaq_rows.items():
        if sector in NASDAQ_SECTORS:
            out[ticker] = (NASDAQ_SECTORS[sector], NASDAQ_SOURCE)
    for ticker, sector in iwv_rows.items():
        if sector in GICS_SECTORS:
            out[ticker] = (GICS_SECTORS[sector], IWV_SOURCE)
    if not out:
        # Every row of both sources was ambiguous: no label to write, refused
        # rather than written as a snapshot with none (ADR 0026 point 8, amendment of 2026-10-18).
        raise Unusable("neither source labels any stock unambiguously")
    return out


def _downloaded(get, url, now, session, until):
    """(text, URL read, moment the download completed). Raises Backdated when it completed at or after
    ``until``, the next session's close, before the body is judged or another source asked: a late file may
    describe a later session (docs/manual/market-data.md, "Encoding")."""
    if now() >= until:
        raise Backdated("{} is no longer the latest session; the sources serve only today's files".format(session))
    try:
        text, read_from = get(url)
    except MarketDataError:
        # A download that fails once the window has closed (a body that cannot be decoded, a redirect followed
        # at the deadline) is late first and a failed source second.
        done = now()
        if done >= until:
            raise Backdated("{} is no longer the latest session; a source's download ended at {}, at or after "
                            "the next session's close".format(session, utc_stamp(done))) from None
        raise
    done = now()
    if done >= until:
        raise Backdated("{} is no longer the latest session; a source's file finished downloading at {}, "
                        "at or after the next session's close".format(session, utc_stamp(done)))
    return text, read_from, done


class RefusedRecording(record.Corrupt):
    """A failed sector evidence check or a refused vocabulary stops the firing even when older labels
    are available (ADR 0026 point 8, amendment of 2026-10-18)."""


class VocabularyRefusal(RefusedRecording):
    """A refused download stops the firing even if its record cannot be installed (ADR 0026, 2026-12-31)."""


class RecordedRefusal(VocabularyRefusal):
    """The refused download has a record. A later good pair can clear it (ADR 0026, note of 2026-12-31)."""


class _Unmapped(RefusedRecording):
    """Carry the completed download to the refusal writer before installing any labels (ADR 0026 point 8)."""

    def __init__(self, kind, day, reason, rows, text, url, done):
        super().__init__("the {} download of {} is refused".format(kind, day))
        self.kind, self.day, self.reason = kind, day, reason
        self.rows, self.text, self.url, self.done = rows, text, url, done

    def evidence(self):
        names = set(self.rows.values())
        return {"kind": "sector-refusal", "session": self.day,
                "source": IWV_SOURCE if self.kind == "sectors-iwv" else NASDAQ_SOURCE,
                "fetched_at": utc_stamp(self.done), "url": self.url, "reason": self.reason,
                "body_sha256": hashlib.sha256(self.text.encode("utf-8")).hexdigest(),
                "sectors": sorted(name[:100] for name in names)[:100], "sectors_total": len(names)}


def _download_vocabulary(kind, rows, day, text, url, done):
    """Only a vocabulary refusal after the completion-time check is recorded (ADR 0026 point 8)."""
    try:
        _vocabulary(kind, rows)
    except Unusable as e:
        raise _Unmapped(kind, day, str(e), rows, text, url, done) from None


def _record_refusal(directory, failure, now):
    """Keep the first refusal for the session. Even a lost link race must stop this firing
    (ADR 0018 and ADR 0026, note of 2026-12-31)."""
    try:
        # Never install evidence the reader would reject, such as a completion time before the close
        # after the clock stepped back (ADR 0026, note of 2026-12-31). Any fault building or checking it
        # is still the same refusal, never a source down (ADR 0026 point 8).
        evidence = failure.evidence()
        _check_refusal("the new refusal", dt.date.fromisoformat(failure.day), evidence)
    except Exception as e:
        raise VocabularyRefusal("{}: {}; refusal not recorded: {}".format(failure, failure.reason, e)) from None
    try:
        path = record.write(directory, evidence)
    except record.AlreadyRecorded:
        name = "sector-refusal_{}.json".format(failure.day)
        decision = "sector-decision_{}.json".format(failure.day)
        try:
            names, standing = standing_refusals(directory, now=now)
            if name not in names:
                raise RefusedRecording("missing after the name was taken")
            detail = "already stands" if name in standing else "is already recorded"
            if _regular_if_present(os.path.join(directory, decision)):
                detail += ", see " + decision
        except Exception as e:
            raise VocabularyRefusal("{}: {}; cannot confirm {}: {}".format(
                failure, failure.reason, name, e)) from None
        raise RecordedRefusal("{}: {}; refusal {} {}".format(failure, failure.reason, name, detail)) from None
    except (record.NotDurable, record.NotCleanedUp) as e:
        # Installed, so never reported as not recorded; still a vocabulary refusal, so its page carries the
        # stop-every-data-timer remedy before the install fault (ADR 0019, Alerting).
        raise RecordedRefusal("{}: {}; refusal installed, {}: {}".format(
            failure, failure.reason, type(e).__name__, e)) from e
    except Exception as e:
        raise VocabularyRefusal("{}, and the refusal could not be recorded: {} ({})".format(
            failure, e, failure.reason)) from None
    raise RecordedRefusal("{}: {}; refusal recorded in {}".format(failure, failure.reason, path)) from None


def _fetch_iwv(get, day, now, until):
    """(recording, moment its download completed)."""
    text, url, done = _downloaded(get, IWV_URL, now, day, until)
    as_of, rows = parse_iwv(text)
    _download_vocabulary("sectors-iwv", rows, day, text, url, done)
    return {"kind": "sectors-iwv", "source": IWV_SOURCE, "session": day, "fetched_at": utc_stamp(done),
            "url": url, "as_of": as_of, "body": text}, done


def _fetch_nasdaq(get, day, now, until):
    """(recording, moment its download completed)."""
    text, url, done = _downloaded(get, NASDAQ_URL, now, day, until)
    try:
        # A repeated field is refused, not resolved to its last value, so the
        # rows checked are the rows the screener sent
        # (docs/manual/market-data.md, "Encoding").
        body = json.loads(text, object_pairs_hook=massive._unique_fields)
    except ValueError:
        raise Unusable("the screener response is not JSON") from None
    _download_vocabulary("sectors-nasdaq", parse_nasdaq(body), day, text, url, done)
    return {"kind": "sectors-nasdaq", "source": NASDAQ_SOURCE, "session": day, "fetched_at": utc_stamp(done),
            "url": url, "rows": body["data"]["rows"]}, done


def _window(session):
    """(from, until): a session's labels are fetched at or after its close
    and before the next session's close."""
    return nyse_calendar.session_close(session), nyse_calendar.session_close(nyse_calendar.sessions_after(session, 1)[0])


def recording_day(name, kind):
    """Require the writer's exact name so aliases cannot tie on replay
    (docs/manual/market-data.md, "A job for the IRAs")."""
    try:
        day = dt.date.fromisoformat(name[len(kind) + 1:-len(".json")])
    except (TypeError, ValueError):
        pass
    else:
        if name == record.filename({"kind": kind, "session": day.isoformat()}):
            return day
    raise RefusedRecording("invalid sector recording name {}".format(name))


def _check_header(path, kind, day, rec):
    """Bind the checked content to the requested source, session and fetch window (manual, Market data,
    "Encoding"). The digest alone cannot detect a different recording copied under this name."""
    source = {"sectors-iwv": IWV_SOURCE, "sectors-nasdaq": NASDAQ_SOURCE}.get(kind)
    if (source is None or not isinstance(rec, dict) or rec.get("kind") != kind or rec.get("source") != source
            or rec.get("session") != day.isoformat()):
        raise RefusedRecording("{} has the wrong recording kind, source or session".format(path))
    _check_fetch(path, day, rec)


def _timestamp(value):
    moment = dt.datetime.strptime(value, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=dt.timezone.utc)
    if utc_stamp(moment) != value:
        raise ValueError("expected a whole-second UTC timestamp")
    return moment


def _check_fetch(path, day, rec):
    try:
        valid_url = isinstance(rec.get("url"), str) and _is_source(rec["url"])
    except ValueError:
        valid_url = False
    if not valid_url:
        raise RefusedRecording("{} has an invalid source URL".format(path))
    try:
        fetched = _timestamp(rec.get("fetched_at"))
    except (TypeError, ValueError):
        raise Backdated("{} has fetch time {!r}".format(path, rec.get("fetched_at"))) from None
    start, until = _window(day)
    if not start <= fetched < until:
        raise Backdated("{} was fetched at {}, outside {}'s window {} to {}".format(
            path, rec["fetched_at"], day, start.isoformat(), until.isoformat()))


@contextlib.contextmanager
def _open_regular(path):
    """Check the descriptor used for verification even if the entry changed since lookup (ADR 0026, 2026-12-31)."""
    def opener(name, flags):
        return os.open(name, flags | os.O_NOFOLLOW | os.O_NONBLOCK)

    with open(path, "rb", buffering=0, opener=opener) as f:
        st = os.fstat(f.fileno())
        if not stat.S_ISREG(st.st_mode):
            raise RefusedRecording("{} is not a regular file".format(path))
        yield f, st


def verify_recording(path, kind):
    """Check an existing sector file and return its identity for comparison with encode.list_recordings
    (manual, Market data, "A job for the IRAs")."""
    identity, _ = _verify_recording(path, kind)
    return identity


def _verify_recording(path, kind):
    """Return the checked identity and whether this source supplies a mapped label (ADR 0026 point 8)."""
    try:
        mode = os.stat(path).st_mode
    except OSError as e:
        raise RefusedRecording("{} cannot be read: {}".format(path, e.strerror or e)) from None
    if not stat.S_ISREG(mode):
        raise RefusedRecording("{} is not a regular file".format(path))
    # Raises RefusedRecording rather than trusting a damaged file, or one that cannot be read, so the data
    # job tells it from a source that is down and stops for a person (docs/manual/market-data.md, "A job
    # for the IRAs"). The screener recording is checked a row at a time; the iShares one is a single
    # text, held whole either way (docs/manual/market-data.md, "Memory the data job needs").
    try:
        day = recording_day(os.path.basename(path), kind)
        with _open_regular(path) as (f, st):
            if kind == "sectors-nasdaq":
                rec = {}
                rows = _nasdaq_sectors(record.stream_checked(path, rec, key="rows", file=f))
            else:
                rec = read_iwv(path, f)
        _check_header(path, kind, day, rec)
        if kind == "sectors-iwv":
            if not isinstance(rec.get("body"), str) or (rec.get("as_of") is not None and not isinstance(rec["as_of"], str)):
                raise RefusedRecording("{} has an invalid holdings layout".format(path))
            rows = parse_iwv(rec["body"])[1]
        mapped = bool(_vocabulary(kind, rows))
        return (st.st_ino, st.st_size, st.st_mtime_ns), mapped
    except (Unusable, Backdated, csv.Error, ValueError) as e:
        raise RefusedRecording("{} cannot be checked: {}".format(path, e)) from None
    except record.Corrupt as e:
        reason = str(e)
        if reason == path:   # the reader names only the file when its digest or layout check fails
            reason = "{} fails its digest or layout check".format(path)
        raise RefusedRecording(reason) from None
    except RecursionError as e:
        raise RefusedRecording("{} cannot be checked: {}".format(path, e)) from None
    except OSError as e:
        raise RefusedRecording("{} cannot be read: {}".format(path, e.strerror or e)) from None


def record_sectors(directory, session, get=http_get, now=_now, settle=SETTLE):
    """Records each source not yet recorded for ``session``, fetching only
    those; returns the paths written. Only a fetch requires ``session`` to be
    the latest settled NYSE session (see above). Each recording's fetch time is
    the moment its download completed, not when it was asked for: a download
    that finishes at or after the next session's close may hold a later
    session's file, so the window is checked before each source is asked and right
    after each download, and Backdated is raised with nothing written. A refused vocabulary
    installs only its refusal record (ADR 0026, note of 2026-12-31)."""
    if not nyse_calendar.is_trading_day(session):
        raise MarketDataError("{} is not an NYSE trading day".format(session))
    require_settled(session, now, settle)
    day = session.isoformat()
    missing = []
    labelled = False
    for kind, fetch in (("sectors-iwv", _fetch_iwv), ("sectors-nasdaq", _fetch_nasdaq)):
        path = os.path.join(directory, record.filename({"kind": kind, "session": day}))
        # Only an absent directory entry is missing. A dangling link is an unreadable recording, and a
        # failed lookup also stops the job (docs/manual/market-data.md, "A job for the IRAs").
        try:
            os.lstat(path)
        except FileNotFoundError:
            missing.append(fetch)
            continue
        except OSError as e:
            raise RefusedRecording("{} cannot be looked up: {}".format(path, e.strerror or e)) from None
        labelled |= _verify_recording(path, kind)[1]
    # Until the next session settles, the job still checks this session's recordings even after its
    # download window closes (docs/manual/market-data.md, "A job for the IRAs").
    if not missing:
        return []
    until = _window(session)[1]
    try:
        fetched = [fetch(get, day, now, until)[0] for fetch in missing]
    except _Unmapped as failure:
        _record_refusal(directory, failure, now)
    # Write-once recordings that label nothing could never clear a refusal or be replaced. Install none
    # (ADR 0026 point 8 and its note of 2026-12-31).
    for rec in fetched:
        if rec["kind"] == "sectors-iwv":
            labelled |= bool(parse_iwv(rec["body"])[1])
        else:
            labelled |= bool(parse_nasdaq({"data": {"rows": rec["rows"]}}))
    if not labelled:
        raise RefusedRecording("{}: neither source labels any stock unambiguously; nothing installed".format(day))
    return [record.write(directory, rec) for rec in fetched]


def read_iwv(path, f=None):
    """Reject repeated fields before checking the IWV digest (docs/manual/market-data.md, "Encoding").
    Use the encoder's open file when it has checked the listing."""
    with (open(path, "rb") if f is None else contextlib.nullcontext(f)) as source:
        # Bound the read by the recording size limit. Check size and modification time on the same
        # open descriptor before and after the read (manual, Market data, "Memory the data job needs").
        before = os.fstat(source.fileno())
        limit = massive.MAX_PAGED_BYTES
        if before.st_size > limit:
            raise RefusedRecording("{} exceeds the verification limit of {} bytes".format(path, limit))
        data = source.read(before.st_size + 1)
        after = os.fstat(source.fileno())
        if len(data) != before.st_size or (before.st_size, before.st_mtime_ns) != (after.st_size, after.st_mtime_ns):
            raise RefusedRecording("{} changed during verification".format(path))
        return _decode_document(path, data)["record"]


def _decode_document(path, data):
    """Check the digest and reject duplicate fields before using any evidence (manual, Market data, "Encoding")."""
    try:
        doc = json.loads(data.decode("utf-8"), object_pairs_hook=massive._unique_fields)
        if not isinstance(doc, dict) or "record" not in doc:
            raise ValueError('expected an object holding a "record"')
        digest = hashlib.sha256(record.canonical(doc["record"]).encode()).hexdigest()
    except (ValueError, RecursionError) as e:
        raise RefusedRecording("{} is not a recording: {}".format(path, e)) from None
    if digest != doc.get("sha256"):
        raise RefusedRecording("{} fails its digest or layout check".format(path))
    return doc


def read_nasdaq(path, f=None):
    """Read the screener with the same checks as restart (manual, Market data, "Memory the data job needs")."""
    rec = {}
    try:
        rec["rows"] = list(_nasdaq_rows(record.stream_checked(path, rec, key="rows", file=f)))
    except record.Corrupt as e:
        raise RefusedRecording(str(e)) from None
    except Unusable as e:
        raise RefusedRecording("{} cannot be checked: {}".format(path, e)) from None
    return rec


def latest(directory, kind, session, max_age_days=7, paths=None, read=None):
    """The newest ``kind`` recording dated on or before ``session`` and no
    more than ``max_age_days`` before it. Raises MissingData otherwise.
    ``paths``, if given, are the ``kind`` recordings to choose from instead
    of the folder's own listing, and ``read`` reads the one chosen (a listing
    taken once for a whole encode, and its checked read)."""
    best = None
    seen = set()
    if paths is None:
        with os.scandir(directory) as entries:
            paths = [e.path for e in entries if e.name.startswith(kind + "_") and e.name.endswith(".json")]
    for path in paths:
        day = recording_day(os.path.basename(path), kind)
        if day in seen:
            raise RefusedRecording("duplicate {} recording for {}".format(kind, day))
        seen.add(day)
        if day <= session and (best is None or day > best[0]):
            best = (day, path)
    if best is None:
        raise MissingData("no {} recording on or before {}".format(kind, session))
    if (session - best[0]).days > max_age_days:
        raise MissingData("the latest {} recording, {}, is more than {} days before {}".format(
            kind, best[0], max_age_days, session))
    if read is None:
        read = read_nasdaq if kind == "sectors-nasdaq" else read_iwv
    rec = read(best[1])
    _check_header(best[1], kind, best[0], rec)
    return rec


def _regular_if_present(path):
    """Only an absent entry is missing. A link cannot clear a refusal (ADR 0026, note of 2026-12-31)."""
    try:
        mode = os.lstat(path).st_mode
    except FileNotFoundError:
        return False
    except OSError as e:
        raise RefusedRecording("{} cannot be looked up: {}".format(path, e)) from None
    if not stat.S_ISREG(mode):
        raise RefusedRecording("{} is not a regular file".format(path))
    return True


def _check_refusal(path, day, rec):
    """Check the refused source, completion window and bounded sample (ADR 0026, note of 2026-12-31)."""
    if set(rec) != {"kind", "session", "reason", "source", "fetched_at", "url", "body_sha256",
                    "sectors", "sectors_total"}:
        raise ValueError("invalid refusal fields")
    if rec["source"] not in (IWV_SOURCE, NASDAQ_SOURCE):
        raise ValueError("invalid refusal source")
    _check_fetch(path, day, rec)
    if not isinstance(rec["body_sha256"], str) or not re.fullmatch("[0-9a-f]{64}", rec["body_sha256"]):
        raise ValueError("invalid body digest")
    names, total = rec["sectors"], rec["sectors_total"]
    if (type(total) is not int or total < 1 or not isinstance(names, list) or len(names) != min(total, 100)
            or any(not isinstance(name, str) or len(name) > 100 for name in names) or names != sorted(names)
            # Only truncation of distinct names can yield equal entries.
            or any(a == b and len(a) < 100 for a, b in zip(names, names[1:]))):
        raise ValueError("invalid sector sample")


def _read_evidence(path, kind, day, observed):
    """Read a listed refusal or decision, including its checked digest (ADR 0026, note of 2026-12-31)."""
    if not _regular_if_present(path):
        raise RefusedRecording("{} disappeared after listing".format(path))
    try:
        with _open_regular(path) as (f, before):
            # One buffered value, including the digest. Scan exactly the bytes we decode
            # (manual, Market data, "Memory the data job needs").
            limit = min(record.MAX_VALUE_BYTES, massive.MAX_PAGED_BYTES)
            if before.st_size > limit:
                raise ValueError("exceeds the sector evidence limit of {} bytes".format(limit))
            data = f.read(before.st_size + 1)
            if len(data) != before.st_size:
                raise ValueError("recording changed during verification")
            if record.nested_deeper_than_stream_depth(io.BytesIO(data)):
                raise ValueError("nesting exceeds {} levels".format(record.STREAM_DEPTH))
            doc = _decode_document(path, data)
            after = os.fstat(f.fileno())
            if (before.st_size, before.st_mtime_ns) != (after.st_size, after.st_mtime_ns):
                raise ValueError("recording changed during verification")
        rec = doc["record"]
        if (set(doc) != {"record", "sha256"} or not isinstance(rec, dict) or rec.get("kind") != kind
                or rec.get("session") != day.isoformat() or not isinstance(rec.get("reason"), str)
                or not rec["reason"].strip()):
            raise ValueError("invalid kind, session or reason")
        if kind == "sector-refusal":
            _check_refusal(path, day, rec)
        elif (set(rec) != {"kind", "session", "reason", "decision", "decided_at", "refusal_sha256"}
              or rec["decision"] != "earlier-labels"
              or not _window(day)[1] <= _timestamp(rec["decided_at"]) <= observed):
            raise ValueError("invalid decision or decision time")
        return doc
    except (OSError, TypeError, ValueError, Backdated, nyse_calendar.OutOfRange) as e:
        raise RefusedRecording("{} cannot be checked: {}".format(path, e)) from None


def journal_detail(text, limit=1024, *, directory=None):
    """Keep the timer remedy on the last journal line (ADR 0019, Alerting).

    Bound the diagnostic before and after escaping, unless limit is None.
    If an error starting with a path would be cut short, show the filename and reason
    first and bound the directory separately (manual, Market data, "A job for the IRAs").
    """
    original = text
    if limit is not None:
        text = text[:limit + 1]
    if not text.isprintable():
        text = repr(text)
    if limit is not None and len(text) > limit:
        if directory:
            prefix = os.path.join(directory, "")
            if original.startswith(prefix):
                reason = original[len(prefix):len(prefix) + limit + 1]
                return "{} (directory: {})".format(journal_detail(reason, limit), journal_detail(str(directory), limit))
        if limit < 3:
            return "." * limit
        return text[:limit - 3] + "..."
    return text


def installation_message(error):
    """Keep the full cleanup path after the remedy (manual, Market data, "When a file is installed")."""
    return error.remedy + "; " + journal_detail(error.detail, limit=None)


def standing_refusals(directory, now=_now):
    """Return (all refusal filenames, those still standing) from one listing of the shared recordings.

    A verified pair or a bound decision clears only that session. Check even cleared evidence, keeping
    its name for comparison across publication checks (ADR 0026, note of 2026-12-31).
    """
    try:
        return _standing_refusals(directory, now)
    except RefusedRecording as e:
        raise RefusedRecording(journal_detail(str(e), directory=directory)) from None


def _standing_refusals(directory, now):
    try:
        entries = os.listdir(directory)
    except OSError as e:
        raise RefusedRecording("cannot list sector refusals in {}: {}".format(directory, e)) from None
    # Validation can finish after the next close. Judge decisions at this listing even if the download
    # completed before the close (ADR 0026, note of 2026-12-31).
    observed = now()
    refusals, decisions = {}, {}
    for name in sorted(entries):
        if name.startswith("sector-refusal"):
            kind = "sector-refusal"
        elif name.startswith("sector-decision"):
            kind = "sector-decision"
        else:
            continue
        path = os.path.join(directory, name)
        try:
            day = recording_day(name, kind)
        except RefusedRecording:
            raise RefusedRecording("invalid sector recording name {}".format(path)) from None
        doc = _read_evidence(path, kind, day, observed)
        if kind == "sector-refusal":
            refusals[day] = name, doc["sha256"]
        else:
            decisions[day] = path, doc["record"]["refusal_sha256"]

    for day, (path, digest) in decisions.items():
        if day not in refusals or digest != refusals[day][1]:
            raise RefusedRecording("{} has no matching refusal".format(path))

    standing = set()
    for day, (name, _) in refusals.items():
        complete = True
        labelled = False
        for kind in ("sectors-iwv", "sectors-nasdaq"):
            path = os.path.join(directory, record.filename({"kind": kind, "session": day.isoformat()}))
            if _regular_if_present(path):
                _, mapped = _verify_recording(path, kind)
                labelled |= mapped
            else:
                complete = False
        if not (complete and labelled) and day not in decisions:
            standing.add(name)
    return {name for name, _ in refusals.values()}, standing
