"""Massive REST client for the market-data step.

The API key is sent only as a bearer header. It is never put in a URL,
logged, cached, printed or included in an error message. Requests are spaced
to Massive's Basic plan limit of 5 a minute; a 429 waits a minute and
retries, and gives up (fail closed) after ``max_attempts``. A redirect is
followed only to Massive itself over HTTPS: urllib copies the Authorization
header onto a redirected request, so a redirect anywhere else would hand
the key to that host.
"""
import collections.abc
import contextlib
import datetime as dt
import hashlib
import http.client
import json
import logging
import math
import os
import re
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = "https://api.massive.com"
KEYCHAIN_SERVICE = "MASSIVE_API_KEY"
OK_STATUSES = ("OK", "DELAYED")
GROUPED = "/v2/aggs/grouped/locale/us/market/stocks/"
DAILY = "/v2/aggs/ticker/"
TICKERS = "/v3/reference/tickers"
DIVIDENDS = "/v3/reference/dividends"
SPLITS = "/v3/reference/splits"
log = logging.getLogger("marketdata")
MAX_DOWNLOAD_BYTES = 64 * 1024 * 1024
MAX_PAGES = 300
# Bound next_url length because the parse cache keeps recent URLs (manual, Market data, Recording).
MAX_NEXT_URL_CHARS = 8192
MAX_PAGED_BYTES = 256 * 1024 * 1024
DOWNLOAD_SECONDS = 300


class MarketDataError(Exception):
    """A request failed or returned something unusable. Never carries the key.
    ``status`` is the HTTP status when Massive answered with an error one, else None."""

    def __init__(self, message, status=None):
        super().__init__(message)
        self.status = status


def keychain_key(service=KEYCHAIN_SERVICE):
    """The key from the macOS Keychain, or "" when it is not there."""
    out = subprocess.run(["security", "find-generic-password", "-a", os.environ.get("USER", ""),
                          "-s", service, "-w"], capture_output=True, text=True)
    return out.stdout.strip() if out.returncode == 0 else ""


def load_key(env=None, secrets_file=None, keychain=keychain_key):
    """The API key: the MASSIVE_API_KEY environment variable, else
    ``secrets_file`` (a server's secrets file, mode 600, outside the
    repository; ``key_from_file``), else the Keychain (the Mac)."""
    env = os.environ if env is None else env
    key = (env.get("MASSIVE_API_KEY") or "").strip()
    if not key and secrets_file:
        key = key_from_file(secrets_file)
    if not key and keychain:
        key = keychain()
    if not key:
        raise MarketDataError("no Massive API key: set MASSIVE_API_KEY, a secrets file, or the Keychain item")
    return key


_PADDING = " \t"
_NAME = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")
# Every character str.splitlines breaks a line at, other than the "\n"
# that ends a line here (one "\r" before it is removed first).
_LINE_BREAKS = frozenset("\r\x0b\x0c\x1c\x1d\x1e\x85\u2028\u2029")


def _wrapped_tail(lines):
    """Whether the line right after the ``MASSIVE_API_KEY=`` line is an entry
    whose value is empty or only "=" padding: the shape of a base64 key's
    tail wrapped onto a second line (``abcd==`` reads as NAME ``abcd``,
    value ``=``), which would otherwise pass as another program's entry and
    leave the key cut short (manual, Market data, "Running it")."""
    at = next(i for i, line in enumerate(lines)
              if line.partition("=")[0].strip(_PADDING) == "MASSIVE_API_KEY")
    if at + 1 >= len(lines) or "=" not in lines[at + 1] or lines[at + 1].startswith("#"):
        return False
    return not lines[at + 1].partition("=")[2].strip(_PADDING + "=")


def key_from_file(path):
    """The key in ``path``, in one of two layouts (manual, Market data,
    "Running it"): the key alone on one line, or NAME=VALUE lines, as the
    server's secrets.env (deploy/etc/secrets.env.example), of which only the
    one ``MASSIVE_API_KEY=`` line is read. Lines end at "\n" with an optional
    "\r" before it; a "\r" ending the file's last line with no "\n" after it
    is removed too and accepted (the key is whole, nothing fails open). Only
    ASCII spaces and tabs are trimmed; Python's wider line breaks and
    whitespace (form feed, U+2028, no-break space and the like) are not, so a
    key holding one is refused, never cut short and accepted. Blank lines and
    ``#`` comment lines are ignored, a UTF-8 byte-order mark is dropped, and
    "" is returned for a file with nothing else in it. Anything else is
    refused, fail closed: any line, a comment included, holding another line
    break (a "\r" not before the "\n", or one of the others ``str.splitlines``
    breaks at); more than one bare line; a NAME=VALUE file with a line whose
    NAME is not a shell variable name, without exactly one nonblank
    ``MASSIVE_API_KEY=`` line, or whose next line is an entry with an empty or
    "="-only value (a wrapped key's tail, ``_wrapped_tail``); or a key that is
    not one printable ASCII token. A refusal names the file, never anything in
    it."""
    try:
        with open(path, encoding="utf-8-sig", newline="") as f:
            lines = [line.removesuffix("\r").strip(_PADDING) for line in f.read().split("\n")]
    except OSError as e:
        raise MarketDataError("cannot read secrets file {}: {}".format(path, e.strerror)) from None
    except UnicodeDecodeError:
        raise MarketDataError("secrets file {} is not readable text".format(path)) from None
    # Checked on every line, comments included: a comment holding another
    # line break would hide the key line after it, and the file would count
    # as no key and fall through to the Keychain instead of being refused.
    if any(c in _LINE_BREAKS for line in lines for c in line):
        raise MarketDataError("secrets file {} has a line break other than a newline".format(path))
    entries = [line for line in lines if line and not line.startswith("#")]
    if not entries:
        return ""
    if not any("=" in line for line in entries):
        if len(entries) > 1:
            raise MarketDataError("secrets file {} has more than one line and no MASSIVE_API_KEY= line".format(path))
        key = entries[0]
    else:
        pairs = [line.partition("=") for line in entries]
        if not all(sep and _NAME.fullmatch(name.strip(_PADDING)) for name, sep, _ in pairs):
            raise MarketDataError("secrets file {} has a line that is not NAME=VALUE".format(path))
        values = [value.strip(_PADDING) for name, _, value in pairs
                  if name.strip(_PADDING) == "MASSIVE_API_KEY"]
        if len(values) != 1 or not values[0]:
            raise MarketDataError("secrets file {} needs exactly one nonblank MASSIVE_API_KEY= line".format(path))
        key = values[0]
        if _wrapped_tail(lines):
            raise MarketDataError("secrets file {} has an empty entry right after the MASSIVE_API_KEY= line"
                                  .format(path))
    if (not all("!" <= c <= "~" for c in key) or any(c in key for c in "\"'#")
            or key == "MASSIVE_API_KEY"):
        raise MarketDataError("secrets file {} holds a key that is not one printable token".format(path))
    return key


def https_on(*hosts):
    """A check that a URL is HTTPS on exactly one of ``hosts`` (compared whole,
    so a look-alike suffix or another port does not pass), the one host check
    every client and every redirect hop uses."""
    def allowed(url):
        parts = urllib.parse.urlsplit(url)
        return parts.scheme == "https" and parts.netloc in hosts
    return allowed


_is_massive = https_on(urllib.parse.urlsplit(BASE).netloc)


class _Undrained:
    """A redirect hop's body as urllib's redirect handler sees it: a read with
    no size returns nothing instead of draining the body, so a hop is never
    read without the byte cap and deadline of ``read_bounded`` (manual,
    Market data, "What can go wrong"). Closing it closes the real body."""

    def __init__(self, fp):
        self._fp = fp

    def read(self, amt=None):
        if amt is None or amt < 0:
            return b""
        return self._fp.read(amt)

    def __getattr__(self, name):
        return getattr(self._fp, name)


class HostOnlyRedirect(urllib.request.HTTPRedirectHandler):
    """Refuses (as the redirect's HTTP error) any redirect for which
    ``allowed(url)`` is false, so every hop is checked, not only the first;
    ``refusal`` is the error's message. An allowed redirect is one more
    request, so it waits on the request's ``massive_pace`` (the client's rate
    limit), where the request carries one, and hands it to the next hop.
    A hop's body is closed unread (``_Undrained``); only the final
    response's body is read, by ``read_bounded``."""

    def __init__(self, allowed, refusal):
        self._allowed, self._refusal = allowed, refusal

    def http_error_302(self, req, fp, code, msg, headers):
        return super().http_error_302(req, _Undrained(fp) if fp is not None else fp, code, msg, headers)

    http_error_301 = http_error_303 = http_error_307 = http_error_308 = http_error_302

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if not self._allowed(urllib.parse.urljoin(req.full_url, newurl)):
            raise urllib.error.HTTPError(req.full_url, code, self._refusal, headers, fp)
        new = super().redirect_request(req, fp, code, msg, headers, newurl)
        pace = getattr(req, "massive_pace", None)
        if new is not None and pace is not None:
            pace()
            new.massive_pace = pace
        return new


def read_bounded(resp, label, max_bytes, seconds):
    """The whole body of ``resp``, read in chunks under a byte cap and an
    overall deadline. A socket timeout alone restarts on every byte, so a
    response dripped slowly, or one far larger than expected, would be read
    without limit; this refuses it by name (``label`` names the source).

    A body that ends before its stated Content-Length is refused too:
    ``read1`` returns ``b""`` on an early close (and on a TLS ragged EOF)
    where ``read`` raised ``IncompleteRead``, and a cut file can still parse
    (a holdings CSV needs only one row), so the length left to read is the
    only sign it is not whole."""
    deadline = time.monotonic() + seconds
    chunks, size = [], 0
    while True:
        if time.monotonic() >= deadline:
            raise MarketDataError("{} download exceeded overall deadline".format(label))
        chunk = resp.read1(65536)
        if time.monotonic() >= deadline:
            raise MarketDataError("{} download exceeded overall deadline".format(label))
        size += len(chunk)
        if size > max_bytes:
            raise MarketDataError("{} download exceeded byte limit".format(label))
        if not chunk:
            break
        chunks.append(chunk)
    if getattr(resp, "length", None):
        raise MarketDataError("{} download ended before its stated length".format(label))
    return b"".join(chunks)


OPENER = urllib.request.build_opener(HostOnlyRedirect(_is_massive, "redirect off Massive refused"))


def _strip_key(url):
    """Remove apiKey without re-encoding other query components, so a
    validated next_url cannot grow (manual, Market data, Recording)."""
    parts = urllib.parse.urlsplit(url)
    query = "&".join(component for component in parts.query.split("&")
                     if urllib.parse.unquote_plus(component.partition("=")[0]) != "apiKey")
    return urllib.parse.urlunsplit(parts._replace(query=query))


def daily_path(ticker, first, last):
    return DAILY + "{}/range/1/day/{}/{}".format(ticker, first, last)


def _request_url(path, params):
    return BASE + path + "?" + urllib.parse.urlencode(sorted(params.items()))


def _endpoint(path):
    """Use fixed names in diagnostics so request data stays out of logs (manual, Market data, Recording)."""
    if path.startswith(GROUPED):
        return "grouped bars"
    if path.startswith(DAILY):
        return "daily bars"
    return {TICKERS: "tickers", DIVIDENDS: "dividends", SPLITS: "splits"}.get(path, "Massive")


def _unique_fields(pairs):
    """Reject a duplicate JSON field before it can hide earlier results (manual, Market data, Recording)."""
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise ValueError("duplicate field")
    return obj


def _cursor(path, url):
    """A continuation stays on this endpoint and names one cursor (manual, Market data, Recording)."""
    invalid = MarketDataError("invalid next_url from {}".format(_endpoint(path)))
    if (not isinstance(url, str) or len(url) > MAX_NEXT_URL_CHARS or not url.isascii() or not url.isprintable()
            or " " in url or "#" in url or re.search(r"%(?![0-9a-fA-F]{2})", url)):
        raise invalid
    try:
        parts = urllib.parse.urlsplit(url)
        query = urllib.parse.parse_qs(parts.query, keep_blank_values=True, strict_parsing=True, errors="strict")
    except ValueError:
        raise invalid from None
    cursors = query.get("cursor", [])
    if (not _is_massive(url) or parts.path != path or len(cursors) != 1
            or not cursors[0].strip() or not cursors[0].isprintable()):
        raise invalid
    return cursors[0]


def _repeated_cursor(seen, cursor):
    """Keep only a 32-byte digest per decoded cursor (manual, Market data, Recording)."""
    if cursor is None:
        return False
    digest = hashlib.sha256(cursor.encode()).digest()
    if digest in seen:
        return True
    seen.add(digest)
    return False


def check_page(path, body):
    """Validate one Massive page before following or recording it (manual, Market data, Recording)."""
    endpoint = _endpoint(path)
    if not isinstance(body, dict) or body.get("status") not in OK_STATUSES:
        raise MarketDataError("unusable response from {}".format(endpoint))
    aggregate = path.startswith((GROUPED, DAILY))
    rows = body.get("results", [] if aggregate else None)
    if not isinstance(rows, list) or (not rows and body["status"] != "OK"):
        raise MarketDataError("invalid results from {}".format(endpoint))
    if aggregate and "resultsCount" not in body:
        raise MarketDataError("missing resultsCount from {}".format(endpoint))
    for field in ("count", "resultsCount"):
        if field in body and (type(body[field]) is not int or body[field] != len(rows)):
            raise MarketDataError("invalid {} from {}".format(field, endpoint))
    if "queryCount" in body:
        count = body["queryCount"]
        if type(count) is not int or count < len(rows) or (not rows and count):
            raise MarketDataError("invalid queryCount from {}".format(endpoint))

    for index, row in enumerate(rows):
        if not isinstance(row, dict) or not _row_shape(path, row):
            if path.startswith(GROUPED) and isinstance(row, dict):
                raise MarketDataError("grouped bars: bar {} requires a nonblank ticker T".format(index))
            raise MarketDataError("invalid result {} from {}".format(index, endpoint))
    if "next_url" in body:
        if path.startswith(GROUPED) or not rows:
            raise MarketDataError("unexpected next_url from {}".format(endpoint))
        return _cursor(path, body["next_url"])
    return None


def _text(value):
    return isinstance(value, str) and bool(value.strip())


def _number(value):
    return type(value) is int or (type(value) is float and math.isfinite(value))


def _row_shape(path, row):
    """Require the fields that identify a result of this endpoint (manual, Market data, Recording)."""
    if path.startswith(GROUPED):
        return _text(row.get("T"))
    if path.startswith(DAILY):
        return type(row.get("t")) is int
    if path == TICKERS:
        return _text(row.get("ticker")) and _text(row.get("type"))
    return path in (SPLITS, DIVIDENDS)


def invalid_action_field(kind, row):
    """Name the first invalid field of an action in the caller's scope (manual, Market data, Recording)."""
    for field in ("id", "ticker"):
        if not _text(row.get(field)):
            return field
    field = "execution_date" if kind == "splits" else "ex_dividend_date"
    date = row.get(field)
    try:
        if dt.date.fromisoformat(date).isoformat() != date:
            return field
    except (TypeError, ValueError):
        return field
    amounts = ("split_from", "split_to") if kind == "splits" else ("cash_amount",)
    return next((name for name in amounts if not _number(row.get(name))), None)


def page_rows(path, pages, adjusted=None):
    """Require a complete chain before using a client's rows (manual, Market data, Recording)."""
    if not isinstance(pages, list):
        raise MarketDataError("missing pages from {}".format(_endpoint(path)))
    return list(iter_page_rows(path, pages, adjusted))


def iter_page_rows(path, pages, adjusted=None):
    """page_rows's rows a page at a time, from a list of pages or an iterator
    over them (Client.iter_pages), so a long answer is never held whole
    (manual, Market data, "Memory the data job needs"). The checks and their
    order are page_rows's: each page's rows are yielded once that page is
    checked and the page after it (or the end of the chain) is fetched, so a
    refusal can still follow rows already yielded, and the caller uses none of
    them until the iteration ends without one."""
    endpoint = _endpoint(path)
    if isinstance(pages, list):
        pages = iter(pages)
    elif not isinstance(pages, collections.abc.Iterator):
        raise MarketDataError("missing pages from {}".format(endpoint))
    end = object()
    page, count, seen = next(pages, end), 1, set()
    if page is end:
        raise MarketDataError("missing pages from {}".format(endpoint))
    while page is not end:
        # Look ahead first, then check the page whose rows are read, so a
        # source that changes a page on the lookahead is refused (manual,
        # Market data, "Recording").
        following = next(pages, end)
        cursor = check_page(path, page)
        if cursor is not None and count >= MAX_PAGES:
            raise MarketDataError("pagination of {} exceeded {} pages".format(endpoint, MAX_PAGES))
        if (cursor is None) != (following is end) or _repeated_cursor(seen, cursor):
            raise MarketDataError("invalid pagination from {}".format(endpoint))
        if adjusted is not None and page.get("adjusted") is not adjusted:
            raise MarketDataError("unexpected adjustment from {}".format(endpoint))
        yield from page.get("results", [])
        page = following
        count += 1


class Client:
    def __init__(self, key, min_interval=12.5, max_attempts=3, retry_wait=60.0,
                 opener=OPENER.open, sleep=time.sleep, clock=time.monotonic):
        self._key = key
        self.min_interval, self.max_attempts, self.retry_wait = min_interval, max_attempts, retry_wait
        self._opener, self._sleep, self._clock = opener, sleep, clock
        self._last = None

    def __repr__(self):
        return "Client(min_interval={})".format(self.min_interval)

    def _pace(self):
        """Waits until ``min_interval`` has passed since the last request."""
        if self._last is not None:
            wait = self.min_interval - (self._clock() - self._last)
            if wait > 0:
                self._sleep(wait)
        self._last = self._clock()

    def get_url(self, url):
        return self._fetch(url)[0]

    def _fetch(self, url):
        """One Massive request: its parsed body and the raw byte size of that
        body, which ``pages`` sums against MAX_PAGED_BYTES (manual, Market
        data, Recording)."""
        try:
            url = _strip_key(url)
            parts = urllib.parse.urlsplit(url)
        except ValueError:
            raise MarketDataError("invalid Massive URL") from None
        if not _is_massive(url):
            raise MarketDataError("refusing a URL outside Massive")
        endpoint = _endpoint(parts.path)
        for attempt in range(1, self.max_attempts + 1):
            self._pace()
            log.debug("GET %s attempt %d", endpoint, attempt)
            try:
                req = urllib.request.Request(url, headers={"Authorization": "Bearer " + self._key})
                req.massive_pace = self._pace
                with self._opener(req, timeout=60) as resp:
                    raw = read_bounded(resp, endpoint, MAX_DOWNLOAD_BYTES, DOWNLOAD_SECONDS)
                    body = json.loads(raw.decode(), object_pairs_hook=_unique_fields)
                break
            except urllib.error.HTTPError as e:
                status = e.code
                # Implicit cleanup can expose the reason in a warning (manual, Market data, Recording).
                with contextlib.suppress(Exception):
                    e.close()
                if status == 429 and attempt < self.max_attempts:
                    log.warning("429 from %s; waiting %ss", endpoint, self.retry_wait)
                    self._sleep(self.retry_wait)
                    continue
                raise MarketDataError("HTTP {} from {}".format(status, endpoint), status=status) from None
            except (http.client.HTTPException, urllib.error.URLError, OSError, ValueError) as e:
                raise MarketDataError("request to {} failed: {}".format(endpoint, type(e).__name__)) from None
        if check_page(parts.path, body) is not None:
            body["next_url"] = _strip_key(body["next_url"])   # never keep a key the API echoes
        return body, len(raw)

    def get(self, path, params):
        return self.get_url(_request_url(path, params))

    def pages(self, path, params):
        """Every page of one paged answer, as a list (iter_pages)."""
        return list(self.iter_pages(path, params))

    def iter_pages(self, path, params):
        """The pages of one paged answer, each requested once the one before
        it is consumed. Refuses the whole answer once its pages' summed raw
        size passes MAX_PAGED_BYTES, before yielding the page that crosses
        it. A page that reaches MAX_PAGES and still points onward, or points
        to a cursor already seen, is yielded, and the refusal comes when the
        next page is asked for, before it is requested; so the caller uses no
        page until the iteration ends without a refusal. The cap counts
        downloaded bytes; a caller that keeps the parsed pages holds a few
        times more (manual, Market data, Recording)."""
        endpoint = _endpoint(path)
        page, total = self._fetch(_request_url(path, params))
        count, seen = 1, set()
        while True:
            if total > MAX_PAGED_BYTES:
                raise MarketDataError("pagination of {} exceeded {} bytes".format(endpoint, MAX_PAGED_BYTES))
            yield page
            if "next_url" not in page:
                return
            if count >= MAX_PAGES:
                raise MarketDataError("pagination of {} exceeded {} pages".format(endpoint, MAX_PAGES))
            url = page["next_url"]
            if _repeated_cursor(seen, _cursor(path, url)):
                raise MarketDataError("pagination of {} repeated a cursor".format(endpoint))
            page, size = self._fetch(url)
            count += 1
            total += size

    def grouped(self, day):
        """Every US stock's unadjusted daily bar for ``day``; one request."""
        return self.get(GROUPED + day.isoformat(), {"adjusted": "false"})

    def tickers(self, day, type_):
        return self.pages(TICKERS, {"date": day.isoformat(), "type": type_, "market": "stocks", "limit": 1000})

    def daily_bars(self, ticker, first, last, adjusted):
        """Daily bars first..last; ``adjusted`` is Massive's split adjustment."""
        return self.pages(daily_path(ticker, first, last),
                          {"adjusted": "true" if adjusted else "false", "sort": "asc", "limit": 50000})

    def dividends(self, ticker, first, last):
        return self.pages(DIVIDENDS, {"ticker": ticker, "limit": 1000,
                                      "ex_dividend_date.gte": first.isoformat(),
                                      "ex_dividend_date.lte": last.isoformat()})

    def splits(self, first, last):
        """Every split with an execution date in first..last (all tickers),
        page by page (iter_pages): the whole market's answer is spooled, not
        held (history.record_actions)."""
        return self.iter_pages(SPLITS, {"limit": 1000, "execution_date.gte": first.isoformat(),
                                   "execution_date.lte": last.isoformat()})

    def all_dividends(self, first, last):
        """Every cash dividend with an ex-dividend date in first..last (all
        tickers), page by page, as splits."""
        return self.iter_pages(DIVIDENDS, {"limit": 1000, "ex_dividend_date.gte": first.isoformat(),
                                      "ex_dividend_date.lte": last.isoformat()})
