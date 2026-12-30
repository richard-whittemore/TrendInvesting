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
sources not yet recorded for the session are fetched, and nothing is
written unless every one fetched answered usably.

Both sources serve only today's file, so a session's labels are fetched
while that session is the latest one: after its close plus the settle delay
(steps.SETTLE) and before the next session's close. A fetch for a past
session is refused (Backdated) before any request and again if a download completes
after the window, and ``latest`` refuses a recording
whose fetch time falls outside its session's close-to-next-close window,
so a backtest never reads labels taken after the fact.
"""
import csv
import datetime as dt
import io
import json
import os
import re
import stat
import urllib.error
import urllib.parse
import urllib.request

from . import nyse_calendar, record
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


class SourceFailure(MarketDataError):
    """A download or parse failed before any local installation."""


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
    if not isinstance(text, str):
        raise Unusable("the iShares file has no CSV body")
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
        if row.get("Asset Class") == "Equity" and row.get("Ticker"):
            _put(rows, norm(row["Ticker"]), (row.get("Sector") or "").strip())
    if not rows:
        raise Unusable("the iShares file lists no equity")
    return as_of, _unambiguous(rows)


def parse_nasdaq(body):
    """{symbol: sector} from the screener's JSON response."""
    rows = (body.get("data") or {}).get("rows") if isinstance(body, dict) else None
    out = {}
    for symbol, sector in _nasdaq_labels(rows or ()):
        _put(out, symbol, sector)
    return _unambiguous(out)


def _nasdaq_labels(rows):
    """Yield the screener's labels from a download or a streamed recording (manual, "Sector labels")."""
    seen = has_sector = False
    for row in rows:
        if not isinstance(row, dict) or not row.get("symbol"):
            raise Unusable("the screener response has no rows of symbols")
        seen = True
        has_sector = has_sector or "sector" in row
        yield norm(row["symbol"]), (row.get("sector") or "").strip()
    if not seen:
        raise Unusable("the screener response has no rows of symbols")
    if not has_sector:
        # As for the iShares column: a renamed field is refused, not read as
        # no label for every row.
        raise Unusable("the screener response has no 'sector' field")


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


def labels(iwv, nasdaq):
    """{normalised ticker: (Morningstar sector, source)} from the two
    recordings: IWV's GICS label where it maps, else Nasdaq's, else none.
    Raises Unusable when a source that parsed unambiguous rows maps none of
    them: each normally maps thousands, so none is a renamed vocabulary or a
    broken file, which the other source would otherwise cover unseen (ADR 0026
    point 5). A source whose every row was ambiguous has no vocabulary to
    judge and is skipped."""
    out = {}
    nasdaq_rows = parse_nasdaq({"data": {"rows": nasdaq["rows"]}})
    iwv_rows = parse_iwv(iwv["body"])[1]
    for name, rows, table in (("screener", nasdaq_rows, NASDAQ_SECTORS), ("iShares", iwv_rows, GICS_SECTORS)):
        mapped = {t: s for t, s in rows.items() if s in table}
        if rows and not mapped:
            raise Unusable("none of the {} source's sectors map onto a Morningstar sector".format(name))
    for ticker, sector in nasdaq_rows.items():
        if sector in NASDAQ_SECTORS:
            out[ticker] = (NASDAQ_SECTORS[sector], NASDAQ_SOURCE)
    for ticker, sector in iwv_rows.items():
        if sector in GICS_SECTORS:
            out[ticker] = (GICS_SECTORS[sector], IWV_SOURCE)
    if not out:
        # Every row of both sources was ambiguous: no label to write, refused
        # rather than written as a snapshot with none (ADR 0026 point 5).
        raise Unusable("neither source labels any stock unambiguously")
    return out


def _from_source(call, *args):
    """Only a download or parse failure allows older labels (manual, "A job for the IRAs")."""
    try:
        return call(*args)
    except MemoryError:
        raise
    except Exception as e:
        raise SourceFailure("{}: {}".format(type(e).__name__, e)) from e


def _fetch_iwv(get, day, now):
    """(recording, moment its download completed)."""
    text, url = _from_source(get, IWV_URL)
    done = now()
    as_of, _ = _from_source(parse_iwv, text)
    return {"kind": "sectors-iwv", "source": IWV_SOURCE, "session": day, "fetched_at": utc_stamp(done),
            "url": url, "as_of": as_of, "body": text}, done


def _fetch_nasdaq(get, day, now):
    """(recording, moment its download completed)."""
    text, url = _from_source(get, NASDAQ_URL)
    done = now()
    rows = _from_source(_screener_rows, text)
    return {"kind": "sectors-nasdaq", "source": NASDAQ_SOURCE, "session": day, "fetched_at": utc_stamp(done),
            "url": url, "rows": rows}, done


def _screener_rows(text):
    try:
        body = json.loads(text)
    except ValueError:
        raise Unusable("the screener response is not JSON") from None
    parse_nasdaq(body)
    return body["data"]["rows"]


def _window(session):
    """(from, until): a session's labels are fetched at or after its close
    and before the next session's close."""
    return nyse_calendar.session_close(session), nyse_calendar.session_close(nyse_calendar.sessions_after(session, 1)[0])


def _check_header(header, path, kind, session):
    """Only attribute a label to its recorded source and session (ADR 0026 point 8)."""
    source = {"sectors-iwv": IWV_SOURCE, "sectors-nasdaq": NASDAQ_SOURCE}[kind]
    for field, expected in (("kind", kind), ("session", session.isoformat()), ("source", source)):
        if not isinstance(header, dict) or header.get(field) != expected:
            raise record.Corrupt("{}: expected {} {!r}".format(path, field, expected))
    try:
        fetched = dt.datetime.strptime(header.get("fetched_at"), "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=dt.timezone.utc)
    except (TypeError, ValueError):
        raise Backdated("{} has fetch time {!r}".format(path, header.get("fetched_at"))) from None
    start, until = _window(session)
    if not start <= fetched < until:
        raise Backdated("{} was fetched at {}, outside {}'s window {} to {}".format(
            path, header["fetched_at"], session, start.isoformat(), until.isoformat()))


def record_sectors(directory, session, get=http_get, now=_now, settle=SETTLE, *, verify_only=False):
    """Records each source not yet recorded for ``session``, fetching only
    those; returns the paths written. Already recorded pairs are checked
    even after the fetch window closes (manual, "Sector labels"). A fetch
    requires the latest settled NYSE session. With verify_only, check any
    existing files without requesting today's labels for an earlier close.
    Each recording's fetch time is
    the moment its download completed, not when it was asked for: a download
    that finishes at or after the next session's close may hold a later
    session's file, so the window is checked again once every download is
    in, and Backdated is raised with nothing written. Writes nothing unless
    every source fetched answered usably, within the window."""
    if not nyse_calendar.is_trading_day(session):
        raise MarketDataError("{} is not an NYSE trading day".format(session))
    require_settled(session, now, settle)
    day = session.isoformat()
    missing = []
    for kind, fetch in (("sectors-iwv", _fetch_iwv), ("sectors-nasdaq", _fetch_nasdaq)):
        path = os.path.join(directory, record.filename({"kind": kind, "session": day}))
        # Only an absent entry permits a fetch. A dangling link or a failed check
        # stops publication (docs/manual/market-data.md, "Sector labels").
        try:
            try:
                entry = os.lstat(path)
            except FileNotFoundError:
                missing.append(fetch)
                continue
            if not stat.S_ISREG(entry.st_mode):
                raise record.Corrupt("{} is not a regular file".format(path))
            # Check the screener a row at a time and the iShares text whole ("Memory the data job needs").
            if kind == "sectors-nasdaq":
                header = {}
                for _ in _nasdaq_labels(record.iter_rows(path, header)):
                    pass
            else:
                header = record.read(path)
            _check_header(header, path, kind, session)
            if kind == "sectors-iwv":
                parse_iwv(header.get("body"))
        except Exception as e:
            reason = str(e) or type(e).__name__
            if isinstance(e, record.Corrupt) and reason == path:   # read gives only the path for a bad digest
                reason = "SHA-256 digest mismatch"
            if path not in reason:
                reason = "{}: {}".format(path, reason)
            raise record.Corrupt(reason) from e
    if not missing or verify_only:
        return []
    until = _window(session)[1]
    if now() >= until:
        raise Backdated("{} is no longer the latest session; the sources serve only today's files".format(session))
    fetched = [fetch(get, day, now) for fetch in missing]
    late = [rec["fetched_at"] for rec, done in fetched if done >= until]
    if late:
        raise Backdated("{} is no longer the latest session; a source's file finished downloading at {}, "
                        "at or after the next session's close".format(session, late[0]))
    return [record.write(directory, rec) for rec, _ in fetched]


def recording_day(path, kind):
    """Read the session only from its unique recording filename (manual, "Sector labels")."""
    name = os.path.basename(path)
    try:
        day = dt.date.fromisoformat(name[len(kind) + 1:-len(".json")])
    except ValueError:
        raise record.Corrupt("{}: invalid date in sector filename".format(path)) from None
    expected = record.filename({"kind": kind, "session": day.isoformat()})
    if name != expected:
        raise record.Corrupt("{}: expected sector filename {}".format(path, expected))
    return day


def recording_paths(directory, kind):
    """List the recording paths for this kind, checking filenames and propagating listing errors.

    A failed listing must never count as absent labels (manual, "Sector labels")."""
    paths = []
    with os.scandir(directory) as entries:
        for entry in entries:
            if entry.name.startswith(kind + "_") and entry.name.endswith(".json"):
                recording_day(entry.path, kind)
                paths.append(entry.path)
    return paths


def latest(directory, kind, session, max_age_days=7, paths=None, read=None):
    """The newest ``kind`` recording dated on or before ``session`` and no
    more than ``max_age_days`` before it. Raises MissingData otherwise.
    ``paths``, if given, are the ``kind`` recordings to choose from instead
    of the folder's own listing, and ``read`` reads the one chosen (a listing
    taken once for a whole encode, and its checked read)."""
    best = None
    seen = set()
    for path in recording_paths(directory, kind) if paths is None else paths:
        day = recording_day(path, kind)
        if day in seen:
            raise record.Corrupt("{}: duplicate {} recording for {}".format(path, kind, day))
        seen.add(day)
        if day <= session and (best is None or day > best[0]):
            best = (day, path)
    if best is None:
        raise MissingData("no {} recording on or before {}".format(kind, session))
    if (session - best[0]).days > max_age_days:
        raise MissingData("the latest {} recording, {}, is more than {} days before {}".format(
            kind, best[0], max_age_days, session))
    rec = (read or record.read)(best[1])
    _check_header(rec, best[1], kind, best[0])
    return rec
