"""The fetch steps. Each returns a record (raw rows, source, fetch time) or
raises MissingData; nothing is ranked here (ranking is a Go rule), and
nothing is written unless the whole fetch succeeded.

Daily-bar source: Massive, not IBKR. Per instrument, three requests: raw
(unadjusted) bars, split-adjusted bars, and dividend events (the
dividend-adjusted view is derived downstream from raw bars and dividends).
At 5 requests a minute that is about 40 seconds an instrument, so SPY, IEF,
SHY and a few dozen held stocks fit one overnight run; fetching all 500
ranked names (about 1500 requests, over 5 hours) does not, and needs IBKR
history or a paid plan.
"""
import contextlib
import datetime as dt
import fcntl
import os
import re
import time
import zoneinfo

from . import massive, nyse_calendar, record as recording
from .massive import MarketDataError

NEW_YORK = zoneinfo.ZoneInfo("America/New_York")
SOURCE = "massive"
PLAIN_TICKER = re.compile(r"[A-Z][A-Z0-9.\-]{0,9}")
# A session is recorded only this long after its close, so intraday or
# not-yet-final bars are never recorded as the day's close (a recording is
# immutable). Massive's end-of-day aggregates are final well within it.
SETTLE = dt.timedelta(hours=1)


class MissingData(MarketDataError):
    """Required data was absent; the step failed closed and wrote nothing."""


class NotSettled(MissingData):
    """The session has not closed plus the settle delay; nothing is fetched."""


def utc_stamp(moment):
    """``moment`` (a timezone-aware datetime) as whole-second UTC text, as recordings' fetch times
    and the stream's session-close times are written."""
    return moment.astimezone(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _stamp(now):
    return utc_stamp(now())


def _now():
    return dt.datetime.now(dt.timezone.utc)


def new_york_date(now=_now):
    """Today's date in New York, where sessions are dated; not the host's."""
    return now().astimezone(NEW_YORK).date()


def require_settled(session, now=_now, settle=SETTLE):
    """Raises NotSettled unless ``now`` is at least ``settle`` after the
    session's close (4 p.m. New York, 1 p.m. on an early close)."""
    ready = nyse_calendar.session_close(session) + settle
    if now() < ready:
        raise NotSettled("session {} is not recordable before {}".format(session, ready.isoformat()))


def _check_raw_bars(bars, adjusted, session, label):
    """Check every whole-market bar before filtering (manual, Market data, Recording)."""
    check_listing(adjusted, isinstance(bars, list), label)
    for index, row in enumerate(bars):
        problem = raw_bar_problem(row, index, session, label)
        if problem is not None:
            raise MissingData(problem)


def check_listing(adjusted, is_list, label):
    """Raise MissingData unless a whole-market listing is unadjusted and its bars are a list, the checks
    made before any bar's (manual, Market data, Recording)."""
    if adjusted is not False:
        raise MissingData("{}: expected adjusted=false".format(label))
    if not is_list:
        raise MissingData("{}: expected a list of bars".format(label))


def raw_bar_problem(row, index, session, label):
    """Why bar ``index`` of a whole-market listing for ``session`` is refused, or None: its timestamp t
    must be integer Unix milliseconds on that session in New York (manual, Market data, Recording). The
    one per-bar rule for fetched bars and for a recording checked whole or a bar at a time."""
    stamp = row.get("t") if isinstance(row, dict) else None
    if type(stamp) is not int:
        return "{}: bar {} has a timestamp t that is not an integer".format(label, index)
    try:
        day = _bar_day(row)
    except (OverflowError, OSError, ValueError):
        return "{}: bar {} has an out-of-range timestamp t (expected Unix milliseconds)".format(label, index)
    if day != session:
        return "{}: bar {} timestamp t is {} in New York, expected {}".format(label, index, day, session)
    return None


def ticker_label(ticker):
    """Limit diagnostic labels without filtering the whole-market listing (manual, Market data, Recording)."""
    return ticker if isinstance(ticker, str) and PLAIN_TICKER.fullmatch(ticker) else "[nonstandard ticker]"


def check_bar_ticker(label, ticker, seen, error):
    """Raise ``error`` for a bar row's ticker that is missing, blank (empty or
    only white space, as the Massive page check refuses it) or already in
    ``seen``: the one ticker rule for fetched and recorded bars (manual,
    Market data, Recording). Each preceding bar added one unique ticker,
    so the size of seen is the zero-based row index."""
    if not massive._text(ticker) or ticker in seen:
        raise error("{}: bar {} has a missing or repeated ticker T (expected unique nonblank text)".format(
            label, len(seen)))
    seen.add(ticker)


def grouped_bars(body, session):
    """Require a raw Massive response for this session (manual, Market data, Recording)."""
    label = "Massive grouped response for {}".format(session)
    massive.check_page(massive.GROUPED + session.isoformat(), body)
    bars = body.get("results", [])
    if not bars:
        raise MissingData("{}: no bars for trading day {}".format(label, session))
    _check_raw_bars(bars, body.get("adjusted"), session, label)
    # A recording is immutable, so a ticker the encoder refuses is refused
    # here, before backfill, the universe or a re-fetch writes any file.
    seen = set()
    for row in bars:
        check_bar_ticker(label, row.get("T"), seen, MissingData)
    return bars


def check_bar_recording(rec, path, kind, session, gap):
    """Bind the digest-checked record to its requested kind and date (manual, Market data, Recording)."""
    check_bar_header(rec, path, kind, session, gap, isinstance(rec, dict) and bool(rec.get("bars")))
    _check_raw_bars(rec["bars"], rec.get("adjusted"), session, path)


def check_bar_header(rec, path, kind, session, gap, has_bars):
    """The checks check_bar_recording makes before the listing's, in its order: ``rec`` is a record of
    ``kind`` for ``session``, and ``has_bars`` (its bars are present and not empty) or it is a ``gap``.
    A recording checked a bar at a time passes its other fields as ``rec`` (manual, Market data, Recording)."""
    if not isinstance(rec, dict):
        raise MissingData("{}: expected a {} recording".format(path, kind))
    for field, expected in (("kind", kind), ("session", session.isoformat())):
        if rec.get(field) != expected:
            raise MissingData("{}: expected {} {!r}, got {!r}".format(path, field, expected, rec.get(field)))
    if not has_bars:
        raise gap("{}: recording for {} has no bars".format(path, session))


def find_session(client, asof, now=_now, settle=SETTLE):
    """(day, grouped body) of the latest NYSE trading day on or before
    ``asof``. Holidays come from the calendar; an empty response on a trading
    day (data not yet published, or a transient fault) is MissingData, and a
    day before its close plus ``settle`` is NotSettled, with no request."""
    day = nyse_calendar.on_or_before(asof)
    require_settled(day, now, settle)
    body = client.grouped(day)
    grouped_bars(body, day)
    return day, body


def fetch_universe(client, session, now=_now, grouped_body=None):
    """The raw inputs of the universe ranking for ``session``: every stock's
    unadjusted bar and the type-CS reference tickers dated that session.
    Decision D8 (docs/live-trading/plan.md section 4): one session's
    unadjusted close and volume for every US common stock, the listing as of
    that session; ranking itself is a Go rule (ADR 0026 point 1, "Universe").
    No bars or no tickers fails closed (ADR 0026 point 5)."""
    body = grouped_body if grouped_body is not None else client.grouped(session)
    bars = grouped_bars(body, session)
    return universe_with_bars(client, session, bars, body["adjusted"], now)


def universe_with_bars(client, session, bars, adjusted, now):
    """Pair a fresh listing with verified grouped bars, fetched or recorded (manual, Market data, Recording)."""
    with fetch_context("tickers for {}".format(session)):
        tickers = massive.page_rows(massive.TICKERS, client.tickers(session, "CS"))
    if not tickers:
        raise MissingData("no common-stock reference tickers for session {}".format(session))
    return {"kind": "universe", "source": SOURCE, "session": session.isoformat(),
            "fetched_at": _stamp(now), "adjusted": adjusted, "ticker_type": "CS",
            "bars": bars, "tickers": tickers}


def _bar_day(row):
    return dt.datetime.fromtimestamp(row["t"] / 1000, NEW_YORK).date()


@contextlib.contextmanager
def fetch_context(label):
    """Name the configured instrument or session without logging request data (manual, Market data, Recording)."""
    try:
        yield
    except MarketDataError as e:
        raise type(e)("{}: {}".format(label, e), status=e.status) from None


def bar_instruments(instruments):
    """Check the entire list before any request, including session lookup (manual, Market data, Recording)."""
    instruments = tuple(instruments)
    if not instruments:
        raise MissingData("no instruments configured")
    for index, sym in enumerate(instruments):
        if not isinstance(sym, str) or not PLAIN_TICKER.fullmatch(sym):
            raise MissingData("configured instrument {} must be a plain ticker".format(index))
    return instruments


def fetch_bars(client, instruments, session, lookback_days=400, now=_now):
    """Daily bars for ``instruments`` ending at ``session``: raw, split-adjusted
    and dividend events. Every instrument must have the session's bar in both
    views, or the whole step fails."""
    instruments = bar_instruments(instruments)
    first = session - dt.timedelta(days=lookback_days)
    out = {}
    for sym in instruments:
        path = massive.daily_path(sym, first, session)
        with fetch_context("{} raw daily bars".format(sym)):
            raw = massive.page_rows(path, client.daily_bars(sym, first, session, adjusted=False), adjusted=False)
        with fetch_context("{} split-adjusted daily bars".format(sym)):
            split = massive.page_rows(path, client.daily_bars(sym, first, session, adjusted=True), adjusted=True)
        with fetch_context("{} dividends".format(sym)):
            divs = massive.page_rows(massive.DIVIDENDS, client.dividends(sym, first, session))
        for row in divs:
            invalid = massive.invalid_action_field("dividends", row)
            if invalid:
                raise massive.MarketDataError("{} dividend has invalid {}".format(sym, invalid))
        for view, rows in (("raw", raw), ("split-adjusted", split)):
            try:
                days = {_bar_day(r) for r in rows}
            except (OverflowError, OSError, ValueError):
                raise MissingData("{} has an invalid {} bar timestamp".format(sym, view)) from None
            if session not in days:
                raise MissingData("{} has no {} bar for session {}".format(sym, view, session))
        out[sym] = {"raw": raw, "split_adjusted": split, "dividends": divs}
    return {"kind": "bars", "source": SOURCE, "session": session.isoformat(), "fetched_at": _stamp(now),
            "lookback_days": lookback_days, "instruments": out}


def run_universe(client, session, directory, now=_now, grouped_body=None, settle=SETTLE):
    require_settled(session, now, settle)
    return recording.write(directory, fetch_universe(client, session, now=now, grouped_body=grouped_body))


def run_bars(client, instruments, session, directory, lookback_days=400, now=_now, settle=SETTLE):
    require_settled(session, now, settle)
    return recording.write(directory, fetch_bars(client, instruments, session, lookback_days, now=now))


@contextlib.contextmanager
def _fx_lock(directory):
    """Serialize the shared FX chain through validation (manual, Dividend currencies)."""
    if not os.path.isdir(directory):
        raise MissingData('no data directory')
    with open(os.path.join(directory, '.fx.lock'), 'a') as lock:
        deadline = time.monotonic() + 300
        while True:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    raise MissingData('another job is recording ECB rates') from None
                time.sleep(0.1)
        try:
            yield
        finally:
            fcntl.flock(lock, fcntl.LOCK_UN)


def run_fx(session, directory, get=None, now=_now, settle=SETTLE):
    """Record new immutable ECB fixings (manual, Dividend currencies)."""
    from . import fx
    require_settled(session, now, settle)
    with _fx_lock(directory):
        try:
            existing = fx.load(directory)
        except fx.NoRecording:
            existing = {}
        raw, url = (get or fx.http_get)(fx.URL)
        stamp = _stamp(now)
        if getattr(existing, 'fetched_at', None) is not None and stamp <= existing.fetched_at:
            raise fx.MarketDataError('system clock is behind the latest ECB recording')
        fetch_day = dt.datetime.strptime(stamp, '%Y-%m-%dT%H:%M:%SZ').date()
        rec = dict(kind=fx.KIND, source=fx.SOURCE, session=str(fetch_day),
                   fetched_at=stamp, url=url, body=fx.csv_body(raw))
        try:
            fetched = fx.checked(rec, fetch_day)
        except MissingData as e:
            raise fx.MarketDataError('invalid ECB archive: {}'.format(e)) from None
        # Disagreement with the recorded history outranks a stale download
        # (manual, Dividend currencies).
        fx.check_history(existing, fetched)
        fx.require_fresh(fetched, fetch_day)
        if max(fetched, default=dt.date.min) < max(existing, default=dt.date.min):
            raise fx.MarketDataError('stale ECB archive: it ends before the newest recorded fixing')
        boundary = getattr(existing, 'covered_through', dt.date.min)
        fx.require_continuous(fetched, boundary)
        rec['covered_before'] = boundary.isoformat() if boundary != dt.date.min else None
        rec['body'] = fx.body({day: row for day, row in fetched.items() if day > boundary})
        path = os.path.join(directory, recording.filename(rec))
        try:
            recording.write(directory, rec)
        except recording.AlreadyRecorded:
            union = fx.load(directory)
            fx.check_history(union, fetched)
            if any(day not in union for day in fetched):
                raise MissingData('ECB fetch timestamp collision; retry at a later UTC second') from None
            return path
        union = fx.load(directory)
        fx.check_history(union, fetched)
        return path
