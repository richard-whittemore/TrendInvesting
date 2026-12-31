"""Raw bar history and corporate actions, recorded once and read back.

History is Massive's grouped daily endpoint, one recorded request per
session for every US stock (unadjusted), so 260 sessions of closes for the
whole market cost 260 requests (about 54 minutes at 5 a minute). Splits and
dividends come from the bulk reference endpoints, filtered by date and
paginated, and are recorded per window; windows overlap, so an action read
from several is counted once, by Massive's id; a row without an id is
refused, because it cannot be told from a second copy of one action. Copies of one id conflict when they differ in a field that reaches
the stream (ticker, the date, the cash amount or the split ratio), or in a
dividend's currency or type, which say what that cash amount is. The windows
must cover the requested range. Recordings are never overwritten,
so a backfill and an interrupted action window are resumable. A session is
fetched only after its close plus the settle delay. Closed
days come from the NYSE calendar (nyse_calendar.py), never from an empty
response: an empty response on a trading day is MissingData, records nothing
and is retried on the next run. A trading day with no recording is a Gap and
fails the read.
"""
import contextlib
import datetime as dt
import glob
import os

from . import massive, nyse_calendar, record
from .steps import (SETTLE, SOURCE, MissingData, _now, _stamp, check_bar_header,
                    check_listing, fetch_context, grouped_bars, raw_bar_problem, require_settled)

KINDS = ("splits", "dividends")

# Copies conflict on fields that reach the stream (ticker, date, cash amount or
# split ratio), or dividend currency or type, which say what the cash amount is:
# docs/manual/market-data.md, "Two recordings give different figures for one dividend".
# Other revisions keep the first copy.
DIVIDEND_FIELDS = ("ticker", "ex_dividend_date", "cash_amount", "currency", "dividend_type")
SPLIT_FIELDS = ("ticker", "execution_date", "split_from", "split_to")


class Gap(Exception):
    """A trading day, or a day of an action range, has no recording; or a
    retracted day has a bar recording, which contradicts its retraction."""


class ConflictingActions(Exception):
    """Two recordings hold different copies of one corporate action, or a
    recorded corporate action lacks a usable field."""


def _path(directory, day):
    return os.path.join(directory, "grouped_{}.json".format(day.isoformat()))


def _weekdays_back(asof):
    day = asof
    while True:
        if nyse_calendar.is_trading_day(day):
            yield day
        day -= dt.timedelta(days=1)


def fetch_grouped(client, day, now, settle):
    """Fetch and check one settled session before recording it (manual, Market data, Recording)."""
    require_settled(day, now, settle)
    with fetch_context("grouped bars for {}".format(day)):
        body = client.grouped(day)
        bars = grouped_bars(body, day)
    return {"kind": "grouped", "source": SOURCE, "session": day.isoformat(),
            "fetched_at": _stamp(now), "adjusted": body["adjusted"], "bars": bars}


def backfill(client, directory, asof, sessions, max_weekdays=None, now=_now, settle=SETTLE, retracted=()):
    """Records the grouped bars of the last ``sessions`` sessions on or before
    ``asof``, skipping any day already on disk. A ``retracted`` day (one the
    exchange cancelled, encode.load_retractions) is no session: it is neither
    fetched nor counted, and one whose grouped or universe bars are recorded
    contradicts itself: Gap before any request, for a person to settle
    (docs/manual/market-data.md, "A session the exchange cancels").
    Returns counts."""
    for day in sorted(retracted):
        for kind in ("grouped", "universe"):
            if os.path.exists(os.path.join(directory, "{}_{}.json".format(kind, day))):
                raise Gap("{} is retracted, but its {} bars are recorded; this stops the backfill "
                          "for a person".format(day, kind))
    max_weekdays = max_weekdays if max_weekdays is not None else int(sessions * 1.5) + 10
    have = fetched = 0
    days = enumerate(_weekdays_back(asof))
    while have != sessions:
        n, day = next(days)
        if day in retracted:
            continue
        if n >= max_weekdays:
            raise MissingData("found {} of {} sessions in {} weekdays up to {}".format(have, sessions, max_weekdays, asof))
        path = _path(directory, day)
        if os.path.exists(path):
            verify_grouped(path, day)
            have += 1
            continue
        rec = fetch_grouped(client, day, now, settle)
        try:
            record.write(directory, rec)
        except record.AlreadyRecorded:
            # Another job (Boost's and the IRAs' data jobs may run at once)
            # recorded the session between the check above and this write: a
            # recording is written once, so that one stands (record.py), and
            # it is checked as one found on disk is.
            verify_grouped(path, day)
            have += 1
            continue
        fetched += 1
        have += 1
    return {"sessions": have, "fetched": fetched}


def read_grouped(path, day, f=None, *, gap=Gap):
    """Verify a grouped file before reuse (manual, Market data, Recording)."""
    rec, count, problem = scan_grouped(path, day, f)
    check_grouped(rec, path, day, count, problem, gap)
    return rec


def verify_grouped(path, day):
    """Check a session found during backfill (docs/manual/market-data.md, "Memory the data job needs")."""
    rec, count, problem = scan_grouped(path, day, keep_bars=False)
    check_grouped(rec, path, day, count, problem, Gap)


def scan_grouped(path, day, f=None, *, keep_bars=True):
    """Check bars as they arrive (manual, Market data, "Memory the data job needs").
    After a bad bar, drain only for the digest. Call check_grouped before using the recording."""
    header, count, problem = {}, 0, None
    bars = []
    for count, row in enumerate(record.stream_checked(path, header, "bars", file=f), 1):
        if problem is not None:
            continue
        problem = raw_bar_problem(row, count - 1, day, path)
        if problem is not None:
            bars.clear()
        elif keep_bars:
            bars.append(row)
    if keep_bars and problem is None:
        header["bars"] = bars
    return header, count, problem


def check_grouped(header, path, day, count, problem, gap):
    """Report header failures before the first bad bar, as check_bar_recording does (manual, Market data, Recording)."""
    check_bar_header(header, path, "grouped", day, gap, count > 0)
    check_listing(header.get("adjusted"), True, path)
    if problem is not None:
        raise MissingData(problem)


def record_actions(client, first, last, directory, now=_now, settle=SETTLE):
    """Records splits and dividends dated first..last as two files; returns
    their paths. A kind already recorded for the window is verified and kept,
    so an interrupted window resumes; both recorded is AlreadyRecorded.
    Nothing is written if a fetch fails, and nothing is fetched before the
    last session in the window has closed plus ``settle``."""
    session = last
    while not nyse_calendar.is_trading_day(session):
        session -= dt.timedelta(days=1)
    require_settled(session, now, settle)
    paths = [os.path.join(directory, record.filename({"kind": k, "session": last.isoformat(),
                                                      "from": first.isoformat()})) for k in KINDS]
    present = [os.path.exists(p) for p in paths]
    for kind, path, there in zip(KINDS, paths, present):
        if there:
            _verify_window(path, kind, first, last)
    if all(present):
        raise record.AlreadyRecorded(paths[0])
    fetch = {"splits": (massive.SPLITS, client.splits), "dividends": (massive.DIVIDENDS, client.all_dividends)}
    written = {}
    # Each page's rows go to a spool as the page arrives, so the whole
    # market's answer is never held in memory; a refusal at any page leaves
    # both spools unused, and they are closed on the way out, so nothing is
    # installed and nothing is left (docs/manual/market-data.md, "Memory the
    # data job needs").
    with contextlib.ExitStack() as spools:
        fetched = {}
        for kind, there in zip(KINDS, present):
            if not there:
                path, request = fetch[kind]
                spool = fetched[kind] = spools.enter_context(record.RowSpool(directory))
                for row in massive.iter_page_rows(path, request(first, last)):
                    spool.add(row)
        stamp = _stamp(now)
        for kind, spool in fetched.items():
            try:
                written[kind] = record.write_spooled(directory, {"kind": kind, "source": SOURCE,
                                                                 "session": last.isoformat(),
                                                                 "from": first.isoformat(), "fetched_at": stamp},
                                                     "rows", spool)
            except record.AlreadyRecorded as e:
                # Another job recorded this kind's window first (Boost's and the
                # IRAs' data jobs may run at once): that recording stands, is
                # checked as one found on disk is and must be this kind's
                # recording of this window, and the other kind is still
                # written.
                _verify_window(str(e), kind, first, last)
                written[kind] = str(e)
    return [written.get(k, p) for k, p in zip(KINDS, paths)]


def _verify_window(path, kind, first, last):
    """Check the recording at ``path`` as record.verify does, then refuse it
    (Corrupt, for a person) unless its header names ``kind`` and the window
    first..last its file name stands for: a digest-valid recording of another
    kind or window would otherwise stand in for this one
    (docs/manual/market-data.md, "The daily data job")."""
    header = {}
    for _ in record.stream_checked(path, header):
        pass
    for field, expected in (("kind", kind), ("from", first.isoformat()), ("session", last.isoformat())):
        if header.get(field) != expected:
            raise record.Corrupt("{} is not the {} recording of {} to {}: its {} is {!r}; this stops the job "
                                 "for a person".format(path, kind, first, last, field, header.get(field)))


def window_rows(path, kind, header):
    """The rows of the ``kind`` recording at ``path``, filling ``header``; once
    the digest has passed, refuses (Corrupt, for a person) a recording whose
    kind or window does not match its file name, or one with a row that is not
    an object. Callers drain the iterator before reporting row errors so
    corruption takes precedence (docs/manual/market-data.md, "The daily data job")."""
    rows = record.iter_rows(path, header)
    for row in rows:
        if not isinstance(row, dict):
            for _ in rows:   # to the end, for the digest's check
                pass
            raise record.Corrupt("{}: the {} recording holds a row that is not an object; "
                                 "this stops the job for a person".format(path, kind))
        yield row
    if (header.get("kind") != kind or not header.get("from") or not header.get("session")
            or os.path.basename(path) != record.filename(header)):
        raise record.Corrupt("{}: the {} recording's kind or window does not match its file name; "
                             "this stops the job for a person".format(path, kind))


def load_actions(directory, kind, first, last, tickers=None, *, members=frozenset()):
    """Every recorded row of ``kind`` (splits or dividends), oldest window
    first, each action once. Raises Gap unless the recorded windows cover
    every day of first..last, and ConflictingActions if two recordings hold
    copies of one id that differ in a field that reaches the stream: ticker,
    ex_dividend_date or cash_amount for dividends; ticker, execution_date,
    split_from or split_to for splits. A dividend's currency or dividend_type
    also conflicts, because they say what that cash_amount is. Other revisions keep
    the full first copy. An id must be a string with a non-whitespace character.
    A row without a usable id raises ConflictingActions naming
    the kind, ticker and recorded window it came from, because it cannot be told
    from a second copy of one action, which would be counted twice.

    With ``tickers`` (a set), only those tickers' rows are returned and a
    conflict is raised only when either copy is one of theirs, so a revised
    figure for an instrument the caller never reads does not refuse it; a
    copy that moves an action onto or off one of them still does. A row without
    a usable id is ignored only if its ticker is a non-blank string outside the set.
    Additional universe members need the same identity and conflict checks.
    For members outside the named tickers, the encoder handles unusable dates
    and amounts by excluding sessions (manual, Market data, Encoding, ADR 0026 point 5)."""
    named = tickers
    if members and tickers is not None:
        tickers = tickers | members
    windows, rows, seen = [], [], {}
    fields = DIVIDEND_FIELDS if kind == "dividends" else SPLIT_FIELDS
    paths = sorted(glob.glob(os.path.join(directory, kind + "_*_*.json")))
    # The recordings are the whole market's (record_actions), so they are
    # read a row at a time (record.iter_rows) and, with ``tickers``, a first
    # pass keeps only the ids of which some copy is one of theirs: no other
    # id can conflict or be returned, so its copies are never held. Memory
    # then grows with the caller's own actions, not with the market's
    # (docs/live-trading/lessons-2026-10.md L1; docs/manual/market-data.md,
    # "Memory the data job needs").
    relevant = None
    if tickers is not None:
        relevant = set()
        for path in paths:
            for r in window_rows(path, kind, {}):
                row_id, ticker = r.get("id"), r.get("ticker")
                if isinstance(ticker, str) and ticker in tickers and isinstance(row_id, str) and row_id.strip():
                    relevant.add(row_id)
    for path in paths:
        rec = {}
        read = window_rows(path, kind, rec)
        for r in read:
            row_id, ticker = r.get("id"), r.get("ticker")
            if tickers is not None and isinstance(ticker, str) and ticker.strip() and ticker not in tickers:
                if not isinstance(row_id, str) or row_id not in relevant:
                    continue
            invalid = massive.invalid_action_field(kind, r)
            if invalid and (invalid in ("id", "ticker") or named is None or ticker in named):
                for _ in read:   # to the end, for the window that names it (and the digest's check)
                    pass
                problem = "without an id" if invalid == "id" else "with invalid " + invalid
                raise ConflictingActions("{} row {} in the window {} to {} (ticker {})".format(
                    kind, problem, rec["from"], rec["session"], ticker))
            key = ("id", row_id)
            material = record.canonical({field: r[field] for field in fields if field in r})
            if key in seen:
                kept, previous_ticker = seen[key]
                if kept != material and (tickers is None or previous_ticker in tickers or ticker in tickers):
                    for _ in read:
                        pass
                    raise ConflictingActions("{} {} differs between recordings".format(kind, key[1]))
                continue
            seen[key] = (material, ticker)
            if tickers is None or ticker in tickers:
                rows.append(r)
        windows.append((dt.date.fromisoformat(rec["from"]), dt.date.fromisoformat(rec["session"])))
    reach = first - dt.timedelta(days=1)
    for a, b in sorted(windows):
        if a > reach + dt.timedelta(days=1):
            break
        reach = max(reach, b)
    if reach < last:
        raise Gap("no {} recording covers {}".format(kind, (reach + dt.timedelta(days=1)).isoformat()))
    return rows
