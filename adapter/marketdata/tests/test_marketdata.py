"""Tests for the market-data step. Every response is synthetic; no network."""
import datetime as dt
import gc
import hashlib
import http.client
import io
import json
import logging
import os
import sys
import tempfile
import unittest
from unittest import mock
import urllib.error
import urllib.parse
import urllib.request
import warnings
import zoneinfo

from marketdata import history, massive, record, steps

NEW_YORK = zoneinfo.ZoneInfo("America/New_York")
KEY = "SECRET-KEY-do-not-leak-0123456789"
DAY = dt.date(2026, 3, 27)  # a Friday


class FakeResponse:
    def __init__(self, body):
        self.body = json.dumps(body).encode()

    def read1(self, n):
        chunk, self.body = self.body[:n], self.body[n:]
        return chunk

    def __enter__(self):
        return self

    def __exit__(self, *a):
        return False


class FakeOpener:
    """Serves queued responses (dict body, or an int HTTP error code) in order
    and keeps every Request it saw."""

    def __init__(self, *queue):
        self.queue, self.requests = list(queue), []

    def __call__(self, req, timeout=None):
        self.requests.append(req)
        item = self.queue.pop(0)
        if isinstance(item, int):
            raise urllib.error.HTTPError(req.full_url, item, "err", {}, io.BytesIO(b""))
        return FakeResponse(item)


class Clock:
    def __init__(self):
        self.now, self.sleeps = 1000.0, []

    def monotonic(self):
        return self.now

    def sleep(self, s):
        self.sleeps.append(s)
        self.now += s


def make_client(*queue, retries=2):
    clock, opener = Clock(), FakeOpener(*queue)
    client = massive.Client(KEY, opener=opener, sleep=clock.sleep, clock=clock.monotonic,
                            max_attempts=retries + 1)
    return client, opener, clock


def midnight_ms(day):
    return int(dt.datetime.combine(day, dt.time(), NEW_YORK).timestamp()) * 1000


def bar(t, c=10.0, v=100, day=DAY):
    return {"T": t, "c": c, "v": v, "o": c, "h": c, "l": c, "t": midnight_ms(day)}


def grouped(*rows):
    return {"status": "OK", "adjusted": False, "resultsCount": len(rows), "results": list(rows)}


def ticker(sym, type_="CS"):
    return {"ticker": sym, "type": type_, "market": "stocks", "locale": "us"}


def agg(day, c):
    # Massive stamps a daily bar with midnight New York time, in milliseconds.
    ms = midnight_ms(day)
    return {"o": c, "h": c, "l": c, "c": c, "v": 1, "t": ms}


def daily(day, close, adjusted):
    return {"status": "OK", "adjusted": adjusted, "resultsCount": 1, "results": [agg(day, close)]}


class ClientTest(unittest.TestCase):
    def test_http_errors_close_before_retry_and_raise_without_sensitive_warnings(self):
        bodies = [io.BytesIO(), io.BytesIO()]
        responses = iter(zip((429, 403), bodies))
        at_sleep = []

        def opener(req, timeout):
            code, body = next(responses)
            raise urllib.error.HTTPError(req.full_url, code, "refused " + KEY, {}, body)

        client = massive.Client(KEY, opener=opener, min_interval=0,
                                sleep=lambda delay: at_sleep.append(bodies[0].closed))
        with warnings.catch_warnings(record=True) as seen:
            warnings.simplefilter("always", ResourceWarning)
            with self.assertLogs("marketdata"), self.assertRaises(massive.MarketDataError) as caught:
                client.get_url(massive.BASE + massive.DAILY + "private?cursor=" + KEY)
            self.assertEqual(caught.exception.status, 403)
            at_raise = bodies[1].closed
            del caught
            gc.collect()
        with self.subTest("before retry"):
            self.assertEqual(at_sleep, [True])
        with self.subTest("before raising"):
            self.assertTrue(at_raise)
        with self.subTest("cleanup warnings"):
            for warning in seen:
                self.assertNotIn(KEY, str(warning.message))

    def test_http_error_close_failure_keeps_the_sanitized_error(self):
        class BrokenClose(io.BytesIO):
            def close(self):
                if not self.closed:
                    super().close()
                    raise OSError(KEY)

        body = BrokenClose()
        error = urllib.error.HTTPError(massive.BASE, 403, KEY, {}, body)
        client = massive.Client(KEY, opener=mock.Mock(side_effect=error))
        with self.assertRaises(massive.MarketDataError) as caught:
            client.grouped(DAY)
        self.assertTrue(body.closed)
        self.assertEqual(caught.exception.status, 403)
        self.assertEqual(str(caught.exception), "HTTP 403 from grouped bars")

    def test_retry_and_http_error_log_only_the_endpoint(self):
        client, _, _ = make_client(429, 403)
        url = massive.BASE + massive.DAILY + "private-path?cursor=private-query&apiKey=" + KEY
        with self.assertLogs("marketdata", level="DEBUG") as logs, self.assertRaises(massive.MarketDataError) as caught:
            client.get_url(url)
        self.assertEqual(caught.exception.status, 403)
        messages = "\n".join(logs.output + [str(caught.exception)])
        for secret in ("private-path", "private-query", KEY, massive.DAILY):
            self.assertNotIn(secret, messages)
        self.assertIn("GET daily bars attempt 1", messages)
        self.assertIn("429 from daily bars", messages)
        self.assertIn("HTTP 403 from daily bars", messages)

    def test_bad_pages_and_pagination_never_name_the_request_path(self):
        path = massive.DAILY + "synthetic-secret-path"
        page = dict(daily(DAY, 1, False), next_url=massive.BASE + path + "?cursor=private-query")
        for pages, reason in (([{}], "unusable response"), ([dict(page, next_url="bad")], "invalid next_url"),
                              ([page, page], "repeated a cursor")):
            with self.subTest(reason=reason):
                client, _, _ = make_client(*pages)
                with self.assertRaisesRegex(massive.MarketDataError, reason) as caught:
                    client.pages(path, {})
                self.assertIn("daily bars", str(caught.exception))
                self.assertNotIn(path, str(caught.exception))
                self.assertNotIn("private-query", str(caught.exception))
        with self.assertRaises(massive.MarketDataError) as caught:
            massive.page_rows(path, [])
        self.assertEqual(str(caught.exception), "missing pages from daily bars")

    def test_rejected_urls_do_not_echo_the_authority(self):
        client, opener, _ = make_client()
        for url in ("https://" + KEY + "@invalid.example/", "https://[" + KEY + "]/"):
            with self.subTest(url=url):
                with self.assertRaises(massive.MarketDataError) as caught:
                    client.get_url(url)
                self.assertNotIn(KEY, str(caught.exception))
        self.assertEqual(opener.requests, [])

    def test_cli_does_not_print_a_transport_error_url_or_an_echoed_key(self):
        from marketdata import __main__ as cli
        url = massive.BASE + "/private-path?cursor=private-query&apiKey=" + KEY
        for response, expected in ((http.client.BadStatusLine(url), "grouped bars"),
                                   (FakeResponse(dict(grouped(bar("AAA")), adjusted=KEY)), "adjusted=false")):
            client = massive.Client(KEY, opener=mock.Mock(side_effect=[response]))
            with (self.subTest(expected=expected), tempfile.TemporaryDirectory() as d,
                  mock.patch.object(massive, "load_key", return_value=KEY),
                  mock.patch.object(massive, "Client", return_value=client),
                  mock.patch.object(logging, "basicConfig"),
                  mock.patch("sys.stderr", io.StringIO()) as err):
                self.assertEqual(cli.main(["bars", "--out", d, "--asof", str(DAY)]), 1)
                for secret in ("private-path", "private-query", KEY):
                    self.assertNotIn(secret, err.getvalue())
                self.assertIn(expected, err.getvalue())

    def test_key_goes_in_a_header_never_in_the_url(self):
        client, opener, _ = make_client(grouped(bar("AAA")))
        client.grouped(DAY)
        req = opener.requests[0]
        self.assertEqual(req.get_header("Authorization"), "Bearer " + KEY)
        self.assertNotIn(KEY, req.full_url)
        self.assertIn("/v2/aggs/grouped/locale/us/market/stocks/2026-03-27", req.full_url)
        self.assertIn("adjusted=false", req.full_url)

    def test_requests_are_spaced_to_five_a_minute(self):
        client, _, clock = make_client(grouped(bar("A")), grouped(bar("A")), grouped(bar("A")))
        for _ in range(3):
            client.grouped(DAY)
        self.assertEqual(len(clock.sleeps), 2)
        self.assertTrue(all(s >= 12.0 for s in clock.sleeps))

    def test_a_429_waits_a_minute_and_retries(self):
        client, opener, clock = make_client(429, grouped(bar("A")))
        self.assertEqual(client.grouped(DAY)["results"][0]["T"], "A")
        self.assertEqual(len(opener.requests), 2)
        self.assertIn(60.0, clock.sleeps)

    def test_repeated_429s_fail_closed(self):
        client, opener, _ = make_client(429, 429, 429)
        with self.assertRaises(massive.MarketDataError) as cm:
            client.grouped(DAY)
        self.assertEqual(len(opener.requests), 3)
        self.assertNotIn(KEY, str(cm.exception))

    def test_other_http_errors_are_not_retried_and_do_not_carry_the_key(self):
        client, opener, _ = make_client(403)
        with self.assertRaises(massive.MarketDataError) as cm:
            client.grouped(DAY)
        self.assertEqual(len(opener.requests), 1)
        self.assertNotIn(KEY, str(cm.exception))

    def test_a_http_error_carries_its_status_for_the_caller(self):
        for code in (403, 500):
            client, _, _ = make_client(code)
            with self.assertRaises(massive.MarketDataError) as cm:
                client.grouped(DAY)
            self.assertEqual(cm.exception.status, code)
        client, _, _ = make_client({"status": "ERROR", "error": "nope"})
        with self.assertRaises(massive.MarketDataError) as cm:
            client.grouped(DAY)
        self.assertIsNone(cm.exception.status)

    def test_an_error_status_body_fails(self):
        client, _, _ = make_client({"status": "ERROR", "error": "nope"})
        with self.assertRaises(massive.MarketDataError):
            client.grouped(DAY)

    def test_strip_key_removes_plain_and_encoded_names_without_rewriting_other_components(self):
        prefix = massive.BASE + massive.TICKERS + "?"
        url = prefix + "apiKey=one&cursor=a/b==&empty=&api%4Bey=two&flag&tag=%2f%20+&tag=apiKey"
        self.assertEqual(massive._strip_key(url), prefix + "cursor=a/b==&empty=&flag&tag=%2f%20+&tag=apiKey")

    def test_pagination_follows_next_url_and_strips_an_echoed_key(self):
        page1 = {"status": "OK", "results": [ticker("AAA")],
                 "next_url": "https://api.massive.com/v3/reference/tickers?cursor=abc&apiKey=" + KEY}
        page2 = {"status": "OK", "results": [ticker("BBB")]}
        client, opener, _ = make_client(page1, page2)
        pages = client.tickers(DAY, "CS")
        self.assertEqual([r["ticker"] for p in pages for r in p["results"]], ["AAA", "BBB"])
        self.assertIn("cursor=abc", opener.requests[1].full_url)
        self.assertNotIn(KEY, opener.requests[1].full_url)
        self.assertNotIn(KEY, json.dumps(pages))

    def test_pagination_follows_and_replays_a_next_url_at_the_limit(self):
        prefix = massive.BASE + massive.TICKERS + "?cursor="
        url = prefix.ljust(massive.MAX_NEXT_URL_CHARS - 2, "x") + "/="
        page1 = dict(status="OK", results=[ticker("AAA")], next_url=url)
        page2 = dict(status="OK", results=[ticker("BBB")])
        client, opener, _ = make_client(page1, page2)
        pages = client.pages(massive.TICKERS, {})
        self.assertEqual(pages, [page1, page2])
        self.assertEqual(opener.requests[1].full_url, url)
        self.assertEqual(list(massive.iter_page_rows(massive.TICKERS, pages)), [ticker("AAA"), ticker("BBB")])

    def test_pagination_refuses_an_overlong_next_url_before_parsing_it(self):
        prefix = massive.BASE + massive.TICKERS + "?cursor="
        url = prefix.ljust(massive.MAX_NEXT_URL_CHARS + 1, "x")
        page1 = dict(status="OK", results=[ticker("AAA")], next_url=url)
        page2 = dict(status="OK", results=[ticker("BBB")])
        client, opener, _ = make_client(page1, page2)
        with mock.patch.object(urllib.parse, "urlsplit", wraps=urllib.parse.urlsplit) as split:
            with self.assertRaisesRegex(massive.MarketDataError, "^invalid next_url from tickers$"):
                client.pages(massive.TICKERS, {})
        self.assertEqual(len(opener.requests), 1)
        for call in split.call_args_list:
            self.assertLessEqual(len(call.args[0]), massive.MAX_NEXT_URL_CHARS)

    def test_next_url_on_another_host_is_refused(self):
        page1 = {"status": "OK", "results": [ticker("AAA")], "next_url": "https://evil.example/x?cursor=1"}
        client, opener, _ = make_client(page1)
        with self.assertRaises(massive.MarketDataError):
            client.tickers(DAY, "CS")
        self.assertEqual(len(opener.requests), 1)

    def test_a_repeated_cursor_fails_instead_of_looping(self):
        loop = {"status": "OK", "results": [ticker("AAA")],
                "next_url": "https://api.massive.com/v3/reference/tickers?cursor=same"}
        client, opener, _ = make_client(loop, loop, loop)
        with self.assertRaises(massive.MarketDataError):
            client.tickers(DAY, "CS")
        self.assertEqual(len(opener.requests), 2)

    def test_distinct_cursors_cannot_keep_pagination_running(self):
        requests = 0

        def endless(req, timeout):
            nonlocal requests
            requests += 1
            self.assertLessEqual(requests, 300)
            return FakeResponse({"status": "OK", "results": [ticker("AAA")],
                                 "next_url": massive.BASE + massive.TICKERS + "?cursor=" + str(requests)})

        client = massive.Client(KEY, min_interval=0, opener=endless)
        with self.assertRaisesRegex(massive.MarketDataError, "pagination of tickers exceeded 300 pages"):
            client.tickers(DAY, "CS")
        self.assertEqual(requests, 300)

    @staticmethod
    def three_ticker_pages():
        pages = [{"status": "OK", "results": [ticker(t)],
                  "next_url": massive.BASE + massive.TICKERS + "?cursor=" + t}
                 for t in ("AAA", "BBB")]
        pages.append({"status": "OK", "results": [ticker("CCC")]})
        return pages, [len(FakeResponse(p).body) for p in pages]

    def test_pagination_refuses_a_repeated_cursor_with_fixed_size_history(self):
        pages, _ = self.three_ticker_pages()
        pages[1]["next_url"] += "x" * 4096
        pages.insert(2, dict(pages[0], next_url=massive.BASE + massive.TICKERS + "?cursor=%41AA"))
        client, opener, _ = make_client(*pages)
        for stream, reason in ((client.iter_pages(massive.TICKERS, {}), "pagination of tickers repeated a cursor"),
                               (massive.iter_page_rows(massive.TICKERS, pages), "invalid pagination from tickers")):
            seen = set()
            with self.subTest(reason=reason), mock.patch.object(massive, "set", return_value=seen, create=True):
                with self.assertRaisesRegex(massive.MarketDataError, "^" + reason + "$"):
                    list(stream)
                self.assertEqual(sorted(map(len, seen)), [32, 32])
        self.assertEqual(len(opener.requests), 3)

    def test_page_rows_validate_each_page_after_the_lookahead(self):
        # A page source that reuses one page object changes it on the
        # lookahead; the rows read must be the rows checked, so this is refused.
        pages, _ = self.three_ticker_pages()

        def reused():
            shared = dict(pages[0])
            yield shared
            shared.clear()
            shared.update(pages[2])
            yield shared

        with self.assertRaisesRegex(massive.MarketDataError, "^invalid pagination from tickers$"):
            list(massive.iter_page_rows(massive.TICKERS, reused()))

    def test_page_rows_enforces_the_page_limit_without_a_client(self):
        pages, _ = self.three_ticker_pages()
        with mock.patch.object(massive, "MAX_PAGES", 2):
            self.assertEqual(list(massive.iter_page_rows(massive.TICKERS, [pages[0], pages[2]])),
                             [ticker("AAA"), ticker("CCC")])
            for source in (pages, iter(pages)):
                with self.subTest(source=type(source).__name__):
                    rows = massive.iter_page_rows(massive.TICKERS, source)
                    self.assertEqual(next(rows), ticker("AAA"))
                    with self.assertRaisesRegex(massive.MarketDataError, "^pagination of tickers exceeded 2 pages$"):
                        next(rows)

    def test_pages_whose_summed_size_passes_the_total_cap_are_refused_before_the_next_request(self):
        pages, sizes = self.three_ticker_pages()
        client, opener, _ = make_client(*pages)
        with mock.patch.object(massive, "MAX_PAGED_BYTES", sizes[0] + sizes[1] - 1):
            with self.assertRaisesRegex(massive.MarketDataError,
                                        "pagination of tickers exceeded {} bytes".format(sizes[0] + sizes[1] - 1)):
                client.tickers(DAY, "CS")
        self.assertEqual(len(opener.requests), 2)

    def test_pages_whose_summed_size_is_exactly_the_total_cap_are_kept(self):
        pages, sizes = self.three_ticker_pages()
        client, opener, _ = make_client(*pages)
        with mock.patch.object(massive, "MAX_PAGED_BYTES", sum(sizes)):
            got = client.tickers(DAY, "CS")
        self.assertEqual([r["ticker"] for p in got for r in p["results"]], ["AAA", "BBB", "CCC"])
        self.assertEqual(len(opener.requests), 3)

    def test_a_last_page_that_takes_the_total_past_the_cap_is_refused(self):
        pages, sizes = self.three_ticker_pages()
        client, opener, _ = make_client(*pages)
        with mock.patch.object(massive, "MAX_PAGED_BYTES", sum(sizes) - 1):
            with self.assertRaisesRegex(massive.MarketDataError,
                                        "pagination of tickers exceeded {} bytes".format(sum(sizes) - 1)):
                client.tickers(DAY, "CS")
        self.assertEqual(len(opener.requests), 3)

    def test_the_total_paged_byte_cap_is_256_mib(self):
        self.assertEqual(massive.MAX_PAGED_BYTES, 256 * 1024 * 1024)

    @staticmethod
    def hop():
        return massive.HostOnlyRedirect(massive._is_massive, "redirect off Massive refused")

    def redirect(self, newurl):
        req = urllib.request.Request("https://api.massive.com/v3/x", headers={"Authorization": "Bearer " + KEY})
        return self.hop().redirect_request(req, io.BytesIO(b""), 302, "Found", {}, newurl)

    def test_a_redirect_off_massive_is_refused_so_the_key_is_not_forwarded(self):
        for url in ("https://evil.example/x", "http://api.massive.com/x", "https://api.massive.com.evil.example/x"):
            with self.assertRaises(urllib.error.HTTPError, msg=url):
                self.redirect(url)

    def test_a_redirect_within_massive_is_followed(self):
        self.assertEqual(self.redirect("https://api.massive.com/v3/y").full_url, "https://api.massive.com/v3/y")

    def test_an_allowed_redirect_is_paced_like_any_request(self):
        calls = []
        req = urllib.request.Request("https://api.massive.com/v3/x", headers={"Authorization": "Bearer " + KEY})
        req.massive_pace = lambda: calls.append(1)
        new = self.hop().redirect_request(req, io.BytesIO(b""), 302, "Found", {}, "https://api.massive.com/v3/y")
        self.assertEqual(calls, [1])
        self.assertIs(new.massive_pace, req.massive_pace)   # a second hop is paced too

    def test_a_request_carries_the_clients_pacing_for_its_redirects(self):
        client, opener, clock = make_client(grouped(bar("A")))
        client.grouped(DAY)
        opener.requests[0].massive_pace()   # as a redirect would, straight after the request
        self.assertEqual(len(clock.sleeps), 1)
        self.assertGreaterEqual(clock.sleeps[0], 12.0)

    def test_the_default_opener_uses_the_massive_only_redirect(self):
        handlers = massive.OPENER.handlers
        self.assertTrue(any(isinstance(h, massive.HostOnlyRedirect) for h in handlers))
        self.assertFalse(any(type(h) is urllib.request.HTTPRedirectHandler for h in handlers))
        self.assertEqual(massive.Client(KEY)._opener, massive.OPENER.open)

    def test_the_key_is_never_logged(self):
        client, _, _ = make_client(429, grouped(bar("A")))
        stream = io.StringIO()
        handler = logging.StreamHandler(stream)
        log = logging.getLogger("marketdata")
        log.addHandler(handler)
        log.setLevel(logging.DEBUG)
        try:
            client.grouped(DAY)
        finally:
            log.removeHandler(handler)
        self.assertTrue(stream.getvalue())
        self.assertNotIn(KEY, stream.getvalue())
        self.assertNotIn(KEY, repr(client))


class KeyTest(unittest.TestCase):
    def test_key_from_secrets_file_strips_whitespace(self):
        with tempfile.TemporaryDirectory() as d:
            p = os.path.join(d, "key")
            with open(p, "w") as f:
                f.write(KEY + "\n")
            self.assertEqual(massive.load_key(env={}, secrets_file=p, keychain=None), KEY)

    def secrets(self, d, text):
        p = os.path.join(d, "secrets")
        with open(p, "w") as f:
            f.write(text)
        return p

    def secrets_bytes(self, d, text):
        p = os.path.join(d, "secrets")
        with open(p, "wb") as f:
            f.write(text.encode("utf-8"))
        return p

    def assert_refused_naming_only_the_file(self, p, text):
        with self.assertRaises(massive.MarketDataError) as caught:
            massive.load_key(env={}, secrets_file=p, keychain=lambda: "keychain-key")
        message = str(caught.exception)
        self.assertIn(p, message)
        # The random temporary path may itself hold a short fragment of the text.
        rest = message.replace(p, "")
        for part in set(text.replace("=", "\n").split()) - {"MASSIVE_API_KEY"}:
            self.assertNotIn(part, rest)

    def test_a_bare_key_file_of_more_than_one_line_is_refused_without_its_contents(self):
        with tempfile.TemporaryDirectory() as d:
            text = KEY + "\nSECOND-LINE-entry\n"
            self.assert_refused_naming_only_the_file(self.secrets(d, text), text)

    def test_the_key_is_the_massive_line_of_a_key_value_secrets_file(self):
        # The server's secrets.env layout (deploy/etc/secrets.env.example):
        # comments and other programs' entries are never returned.
        text = ("# Market data.\nMASSIVE_API_KEY=" + KEY + "\n\n# Alerts.\n"
                "TI_NTFY_TOPIC=synthetic-topic\nTI_PUSHOVER_APP_TOKEN=synthetic-token\n")
        with tempfile.TemporaryDirectory() as d:
            self.assertEqual(massive.load_key(env={}, secrets_file=self.secrets(d, text), keychain=None), KEY)

    def test_a_key_value_secrets_file_without_the_massive_value_is_refused(self):
        for text in ("MASSIVE_API_KEY=\nTI_NTFY_TOPIC=synthetic-topic\n",
                     "TI_NTFY_TOPIC=synthetic-topic\n",
                     "MASSIVE_API_KEY=" + KEY + "\nMASSIVE_API_KEY=other-synthetic\n"):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                self.assert_refused_naming_only_the_file(self.secrets(d, text), text)

    def test_an_undecodable_secrets_file_is_refused_naming_only_the_file(self):
        with tempfile.TemporaryDirectory() as d:
            p = os.path.join(d, "secrets")
            with open(p, "wb") as f:
                f.write(b"MASSIVE_API_KEY=\xff\xfe" + KEY.encode() + b"\n")
            with self.assertRaises(massive.MarketDataError) as caught:
                massive.load_key(env={}, secrets_file=p, keychain=lambda: "keychain-key")
            self.assertEqual(str(caught.exception), "secrets file {} is not readable text".format(p))

    def test_a_utf8_byte_order_mark_is_dropped(self):
        with tempfile.TemporaryDirectory() as d:
            p = os.path.join(d, "secrets")
            with open(p, "wb") as f:
                f.write(b"\xef\xbb\xbfMASSIVE_API_KEY=" + KEY.encode() + b"\n")
            self.assertEqual(massive.load_key(env={}, secrets_file=p, keychain=None), KEY)

    def test_a_key_value_file_with_a_line_that_is_not_name_value_is_refused(self):
        for text in ("MASSIVE_API_KEY=" + KEY + "\nstray-line\n",
                     "MASSIVE_API_KEY=SECRET-KEY-do-not\n-leak-0123456789\n"):   # a value wrapped onto two lines
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                self.assert_refused_naming_only_the_file(self.secrets(d, text), text)

    def test_a_key_wrapped_onto_a_line_shaped_like_name_value_is_refused_not_cut_short(self):
        # A base64 tail wrapped onto the next line reads as NAME= or NAME==;
        # the line right after the key line must not be an empty or
        # padding-only entry, so the key is never accepted cut short.
        for text in ("MASSIVE_API_KEY=SECRET-KEY-do-not\nleak0123456789==\n",
                     "MASSIVE_API_KEY=SECRET-KEY-do-not\nleak0123456789=\n",
                     "MASSIVE_API_KEY=SECRET-KEY-do-not\r\nLEAK0123456789= \r\nTI_NTFY_TOPIC=synthetic-topic\n"):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                self.assert_refused_naming_only_the_file(self.secrets_bytes(d, text), text)

    def test_an_empty_entry_after_a_blank_line_or_comment_still_passes(self):
        text = "MASSIVE_API_KEY=" + KEY + "\n\nTI_NTFY_TOPIC=\n# Alerts.\nTI_NTFY_SERVER=\n"
        with tempfile.TemporaryDirectory() as d:
            self.assertEqual(massive.load_key(env={}, secrets_file=self.secrets(d, text), keychain=None), KEY)

    def test_a_line_break_hidden_inside_any_line_is_refused_not_swallowed(self):
        # Only "\n" (with one "\r" before it) ends a line. A comment line holding
        # another line break would otherwise hide the key line after it, and the
        # file would count as no key and fall through to the Keychain.
        for sep in ("\r", "\x0b", "\x0c", "\x1c", "\x1d", "\x1e", "\x85", "\u2028", "\u2029"):
            for text in ("# Market data." + sep + "MASSIVE_API_KEY=" + KEY + sep,
                         "# Market data." + sep + KEY + "\n",
                         "# Synthetic-heading" + sep + "trailing-words\n"):
                with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                    self.assert_refused_naming_only_the_file(self.secrets_bytes(d, text), text)

    def test_a_key_that_is_not_one_printable_token_is_refused(self):
        for text in ("MASSIVE_API_KEY=two words\n", 'MASSIVE_API_KEY="quoted-key"\n',
                     "MASSIVE_API_KEY='quoted-key'\n", "MASSIVE_API_KEY=key#comment\n",
                     "MASSIVE_API_KEY=k\u00e9y-not-ascii\n", "MASSIVE_API_KEY=kq\tzx\n",
                     "MASSIVE_API_KEY\n", "MASSIVE_API_KEY=MASSIVE_API_KEY\n"):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                self.assert_refused_naming_only_the_file(self.secrets(d, text), text)

    def test_a_key_holding_a_unicode_line_break_or_space_is_refused_not_truncated(self):
        # str.splitlines and str.strip treat these as line ends or padding; a
        # key holding one must be refused, never cut short and accepted.
        for sep in ("\x0b", "\x0c", "\x1c", "\x1d", "\x1e", "\x85", "\u2028", "\u2029",
                    "\u00a0", "\u3000", "\r"):
            texts = ["MASSIVE_API_KEY=abc" + sep + "def=ghi\n", "abc" + sep + "#tail\n"]
            if sep != "\r":   # "\r\n" is a CRLF line end, which is accepted
                texts += ["abc" + sep + "\n", "MASSIVE_API_KEY=abc" + sep + "\n"]
            for text in texts:
                with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                    self.assert_refused_naming_only_the_file(self.secrets_bytes(d, text), text)

    def test_a_carriage_return_ending_the_last_line_with_no_newline_is_stripped_and_accepted(self):
        # The final line's "\r" is removed like any other line's: the key is
        # whole, so nothing fails open.
        for text in ("abc123\r", "MASSIVE_API_KEY=abc123\r"):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                self.assertEqual(massive.key_from_file(self.secrets_bytes(d, text)), "abc123")

    def test_a_line_whose_name_is_not_a_variable_name_is_refused(self):
        for text in ("MASSIVE_API_KEY=" + KEY + "\n=stray-value\n", "MASSIVE_API_KEY=" + KEY + "\ntwo words=1\n",
                     "MASSIVE_API_KEY=" + KEY + "\n1NAME=stray-value\n", "MASSIVE_API_KEY=" + KEY + "\nNA-ME=stray-value\n"):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                self.assert_refused_naming_only_the_file(self.secrets(d, text), text)

    def test_an_empty_or_comments_only_file_falls_through_to_the_keychain(self):
        for text in ("", "\n  \n", "# only a comment\n# NAME=VALUE in a comment\n"):
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                self.assertEqual(massive.load_key(env={}, secrets_file=self.secrets(d, text),
                                                  keychain=lambda: "keychain-key"), "keychain-key")

    def test_the_accepted_layouts(self):
        cases = (("# the Massive key\n" + KEY + "\n", KEY),
                 ("# NAME=VALUE is not used here\n" + KEY + "\n", KEY),
                 ("MASSIVE_API_KEY=abc=def==\n", "abc=def=="),
                 ("  MASSIVE_API_KEY = " + KEY + "  \r\nTI_NTFY_TOPIC=synthetic-topic\r\n", KEY),
                 ("  " + KEY + "  \r\n", KEY))
        for text, want in cases:
            with self.subTest(text=text), tempfile.TemporaryDirectory() as d:
                self.assertEqual(massive.load_key(env={}, secrets_file=self.secrets(d, text), keychain=None), want)

    def test_a_bare_key_containing_an_equals_sign_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            text = "abc=def==\n"
            self.assert_refused_naming_only_the_file(self.secrets(d, text), text)

    def test_environment_wins_then_file_then_keychain(self):
        self.assertEqual(massive.load_key(env={"MASSIVE_API_KEY": KEY}, secrets_file=None,
                                          keychain=lambda: "other"), KEY)
        self.assertEqual(massive.load_key(env={}, secrets_file=None, keychain=lambda: KEY), KEY)

    def test_no_key_anywhere_fails_without_naming_a_value(self):
        with self.assertRaises(massive.MarketDataError):
            massive.load_key(env={}, secrets_file=None, keychain=lambda: "")


NOW = dt.datetime(2026, 3, 27, 21, 5, tzinfo=dt.timezone.utc)
LATER = dt.datetime(2026, 4, 10, 12, 0, tzinfo=dt.timezone.utc)


class UniverseTest(unittest.TestCase):
    def test_records_raw_rows_for_the_session(self):
        client, opener, _ = make_client(
            grouped(bar("AAA", 10, 100), bar("ETF1", 50, 9)),
            {"status": "OK", "results": [ticker("AAA"), ticker("ETF1", "ETF"), ticker("CCC")],
             "next_url": "https://api.massive.com/v3/reference/tickers?cursor=2"},
            {"status": "OK", "results": [ticker("DDD")]})
        rec = steps.fetch_universe(client, DAY, now=lambda: NOW)
        self.assertEqual(rec["kind"], "universe")
        self.assertEqual(rec["source"], "massive")
        self.assertEqual(rec["session"], "2026-03-27")
        self.assertEqual(rec["fetched_at"], "2026-03-27T21:05:00Z")
        self.assertEqual([r["T"] for r in rec["bars"]], ["AAA", "ETF1"])   # raw rows kept, unranked
        self.assertEqual([r["ticker"] for r in rec["tickers"]], ["AAA", "ETF1", "CCC", "DDD"])
        self.assertEqual(len(opener.requests), 3)
        self.assertIn("type=CS", opener.requests[1].full_url)
        self.assertIn("date=2026-03-27", opener.requests[1].full_url)

    def test_a_missing_session_raises_and_fetches_nothing_more(self):
        client, opener, _ = make_client({"status": "OK", "resultsCount": 0, "results": []})
        with self.assertRaises(steps.MissingData):
            steps.fetch_universe(client, DAY, now=lambda: NOW)
        self.assertEqual(len(opener.requests), 1)

    def test_no_common_tickers_raises(self):
        client, _, _ = make_client(grouped(bar("AAA")), {"status": "OK", "results": []})
        with self.assertRaises(steps.MissingData):
            steps.fetch_universe(client, DAY, now=lambda: NOW)

    def test_last_session_skips_an_exchange_holiday_without_a_request(self):
        good_friday = dt.date(2026, 4, 3)
        client, opener, _ = make_client(grouped(bar("A", day=dt.date(2026, 4, 2))))
        day, body = steps.find_session(client, good_friday, now=lambda: LATER)
        self.assertEqual(day, dt.date(2026, 4, 2))
        self.assertEqual(body["results"][0]["T"], "A")
        self.assertIn("2026-04-02", opener.requests[0].full_url)
        self.assertEqual(len(opener.requests), 1)

    def test_last_session_over_a_weekend_starts_at_friday(self):
        client, opener, _ = make_client(grouped(bar("A")))
        self.assertEqual(steps.find_session(client, dt.date(2026, 3, 29), now=lambda: NOW)[0], DAY)
        self.assertIn("2026-03-27", opener.requests[0].full_url)

    def test_an_empty_response_on_a_trading_day_is_missing_data_not_a_skip(self):
        weekday = dt.date(2026, 4, 2)
        client, opener, _ = make_client({"status": "OK", "resultsCount": 0, "results": []}, grouped(bar("A")))
        with self.assertRaises(steps.MissingData):
            steps.find_session(client, weekday, now=lambda: LATER)
        self.assertEqual(len(opener.requests), 1)


def ny(day, hour, minute=0):
    return lambda: dt.datetime(day.year, day.month, day.day, hour, minute, tzinfo=NEW_YORK)


class SettleTest(unittest.TestCase):
    def test_a_run_during_the_session_requests_and_writes_nothing(self):
        with tempfile.TemporaryDirectory() as d:
            client, opener, _ = make_client(grouped(bar("A")), {"status": "OK", "results": [ticker("A")]})
            with self.assertRaises(steps.NotSettled):
                steps.find_session(client, DAY, now=ny(DAY, 10))
            with self.assertRaises(steps.NotSettled):
                steps.run_universe(client, DAY, d, now=ny(DAY, 10))
            with self.assertRaises(steps.NotSettled):
                steps.run_bars(client, ["SPY"], DAY, d, now=ny(DAY, 10))
            self.assertEqual(opener.requests, [])
            self.assertEqual(os.listdir(d), [])

    def test_not_settled_is_missing_data_so_the_cli_fails_closed(self):
        self.assertTrue(issubclass(steps.NotSettled, steps.MissingData))

    def test_the_settle_delay_runs_from_the_close(self):
        steps.require_settled(DAY, ny(DAY, 16, 30), settle=dt.timedelta(minutes=30))
        with self.assertRaises(steps.NotSettled):
            steps.require_settled(DAY, ny(DAY, 16, 29), settle=dt.timedelta(minutes=30))
        with self.assertRaises(steps.NotSettled):
            steps.require_settled(DAY, ny(DAY, 16, 59))   # default delay is an hour
        steps.require_settled(DAY, ny(DAY, 17, 0))

    def test_an_early_close_settles_from_one_oclock(self):
        early = dt.date(2026, 11, 27)
        steps.require_settled(early, ny(early, 14, 0))
        with self.assertRaises(steps.NotSettled):
            steps.require_settled(early, ny(early, 13, 59))

    def test_a_past_session_is_settled(self):
        steps.require_settled(DAY, ny(DAY + dt.timedelta(days=3), 9))

    def test_after_close_plus_delay_the_universe_is_recorded(self):
        with tempfile.TemporaryDirectory() as d:
            client, _, _ = make_client(grouped(bar("A")), {"status": "OK", "results": [ticker("A")]})
            path = steps.run_universe(client, DAY, d, now=ny(DAY, 17, 5))
            self.assertTrue(os.path.exists(path))

    def test_the_default_asof_is_the_new_york_date_not_the_utc_date(self):
        # 01:30 UTC on Saturday is 21:30 on Friday in New York.
        utc = dt.datetime(2026, 3, 28, 1, 30, tzinfo=dt.timezone.utc)
        self.assertEqual(steps.new_york_date(lambda: utc), DAY)
        # 23:30 New York on Friday is already Saturday in UTC; still Friday.
        self.assertEqual(steps.new_york_date(ny(DAY, 23, 30)), DAY)

    def test_the_cli_defaults_asof_to_the_new_york_date(self):
        from marketdata import __main__ as cli
        args = cli.parse(["universe", "--out", "x"], now=lambda: dt.datetime(2026, 3, 28, 1, 30, tzinfo=dt.timezone.utc))
        self.assertEqual(args.asof, DAY)
        self.assertEqual(cli.parse(["universe", "--out", "x", "--asof", "2026-03-20"]).asof, dt.date(2026, 3, 20))
        self.assertEqual(cli.parse(["universe", "--out", "x", "--settle-minutes", "90"]).settle_minutes, 90)

    def test_the_backfill_records_the_260_sessions_a_held_stock_is_scored_across(self):
        # The engine keeps 260 sessions of closes (momentum.BacktestHistorySessions,
        # defensive_v2.py:271): a held stock with a gap is scored from its last
        # 253 closes in them (ADR 0026 point 5, amended 2026-10-18).
        from marketdata import __main__ as cli
        self.assertEqual(cli.parse(["backfill", "--out", "x"]).sessions, 260)


class HistoryCommandTest(unittest.TestCase):
    def test_backfill_skips_a_recorded_cancellation_without_counting_it(self):
        from marketdata import __main__ as cli, encode
        previous = DAY - dt.timedelta(days=1)
        client, opener, _ = make_client(grouped(bar("A", day=previous)))
        with (tempfile.TemporaryDirectory() as d,
              mock.patch.object(massive, "load_key", return_value=KEY),
              mock.patch.object(massive, "Client", return_value=client),
              mock.patch.object(logging, "basicConfig"),
              mock.patch("sys.stdout", io.StringIO()), mock.patch("sys.stderr", io.StringIO()) as err):
            encode.record_retraction(d, DAY, "synthetic closure", now=lambda: NOW)
            result = cli.main(["backfill", "--out", d, "--asof", str(DAY), "--sessions", "1"])
            self.assertEqual(result, 0, err.getvalue())
            self.assertEqual(len(opener.requests), 1)
            self.assertIn(str(previous), opener.requests[0].full_url)
            self.assertEqual(sorted(os.listdir(d)), ["grouped_2026-03-26.json", "retraction_2026-03-27.json"])

    def test_invalid_history_arguments_are_refused_before_creating_a_client(self):
        from marketdata import __main__ as cli
        for command, flag, value in (("backfill", "--sessions", "-1"), ("backfill", "--sessions", "0"),
                                     ("actions", "--lookback-days", "-1"), ("bars", "--lookback-days", "-1")):
            with (self.subTest(command=command, flag=flag, value=value), tempfile.TemporaryDirectory() as d,
                  mock.patch.object(massive, "load_key", return_value=KEY) as key,
                  mock.patch.object(massive, "Client") as client,
                  mock.patch.object(logging, "basicConfig"),
                  mock.patch("sys.stdout", io.StringIO()), mock.patch("sys.stderr", io.StringIO()) as err):
                with self.assertRaises(SystemExit) as caught:
                    cli.main([command, "--out", d, "--asof", str(DAY), flag, value])
                self.assertEqual(caught.exception.code, 2)
                self.assertIn(flag, err.getvalue())
                key.assert_not_called()
                client.assert_not_called()
                self.assertEqual(os.listdir(d), [])

    def test_zero_lookback_keeps_the_end_day(self):
        from marketdata import __main__ as cli
        for command in ("actions", "bars"):
            self.assertEqual(cli.parse([command, "--out", "x", "--lookback-days", "0"]).lookback_days, 0)


class BarsTest(unittest.TestCase):
    def test_bars_cli_refuses_the_whole_list_before_any_request_or_write(self):
        from marketdata import __main__ as cli
        for text, index in (("", 0), (",AAA", 0), ("AAA,,BBB", 1), ("AAA,", 1), ("AAA,BBB,A/B", 2)):
            client, opener, _ = make_client(grouped(bar("AAA")))
            with (self.subTest(text=text), tempfile.TemporaryDirectory() as d,
                  mock.patch.object(massive, "load_key", return_value=KEY),
                  mock.patch.object(massive, "Client", return_value=client),
                  mock.patch.object(logging, "basicConfig"),
                  mock.patch("sys.stderr", io.StringIO()) as err):
                self.assertEqual(cli.main(["bars", "--out", d, "--asof", str(DAY), "--instruments", text]), 1)
                self.assertEqual(opener.requests, [])
                self.assertEqual(os.listdir(d), [])
                self.assertIn("configured instrument {} must be a plain ticker".format(index), err.getvalue())

    def test_empty_instrument_iterator_is_refused(self):
        client, opener, _ = make_client()
        with self.assertRaisesRegex(steps.MissingData, "no instruments configured"):
            steps.fetch_bars(client, iter(()), DAY)
        self.assertEqual(opener.requests, [])

    def test_invalid_instruments_are_refused_before_building_any_request_path(self):
        for sym in ("https://evil.example/x?apiKey=sk-SYNTHETIC", "A/B", "XYZ\n", "AB C", "abc", "1A",
                    "ABCDEFGHIJK", "", None):
            with self.subTest(sym=sym), mock.patch.object(massive, "daily_path") as path:
                client = mock.Mock()
                client.daily_bars.side_effect = steps.MissingData("unexpected request")
                with self.assertRaises(steps.MissingData) as caught:
                    steps.fetch_bars(client, ["AAA", sym], DAY)
                self.assertEqual(str(caught.exception), "configured instrument 1 must be a plain ticker")
                path.assert_not_called()
                client.daily_bars.assert_not_called()

    def test_request_and_page_errors_name_the_instrument_and_view(self):
        raw, split = [daily(DAY, 1, False)], [daily(DAY, 1, True)]
        for index, view in enumerate(("raw daily bars", "split-adjusted daily bars", "dividends")):
            for failure, status, detail in ((massive.MarketDataError("refused", status=403), 403, "refused"),
                                            ([], None, "missing pages")):
                with self.subTest(view=view, detail=detail):
                    client = mock.Mock()
                    client.daily_bars.side_effect = [raw, split][:index] + [failure]
                    client.dividends.side_effect = [failure]
                    with self.assertRaises(massive.MarketDataError) as caught:
                        steps.fetch_bars(client, ["AAA"], DAY)
                    self.assertTrue(str(caught.exception).startswith("AAA {}: {}".format(view, detail)), caught.exception)
                    self.assertEqual(caught.exception.status, status)
                    self.assertTrue(caught.exception.__suppress_context__)

    def test_records_raw_split_adjusted_and_dividends_per_instrument(self):
        client, opener, _ = make_client(
            daily(DAY, 100.0, adjusted=False),                 # SPY raw
            daily(DAY, 50.0, adjusted=True),                  # SPY split-adjusted
            {"status": "OK", "results": [{"id": "D", "ticker": "SPY", "ex_dividend_date": "2026-03-20",
                                          "currency": "USD", "cash_amount": 1.5}]},
            daily(DAY, 90.0, adjusted=False),                  # IEF raw
            daily(DAY, 90.0, adjusted=True),
            {"status": "OK", "results": []})                                # no dividends is fine
        rec = steps.fetch_bars(client, ["SPY", "IEF"], DAY, lookback_days=30, now=lambda: NOW)
        self.assertEqual(rec["kind"], "bars")
        self.assertEqual(rec["instruments"]["SPY"]["raw"][0]["c"], 100.0)
        self.assertEqual(rec["instruments"]["SPY"]["split_adjusted"][0]["c"], 50.0)
        self.assertEqual(rec["instruments"]["SPY"]["dividends"][0]["cash_amount"], 1.5)
        self.assertEqual(rec["instruments"]["IEF"]["dividends"], [])
        self.assertEqual(len(opener.requests), 6)   # 3 per instrument
        self.assertIn("adjusted=false", opener.requests[0].full_url)
        self.assertIn("adjusted=true", opener.requests[1].full_url)

    def test_an_instrument_without_the_sessions_bar_fails_the_whole_step(self):
        old = DAY - dt.timedelta(days=1)
        client, _, _ = make_client(daily(old, 1.0, adjusted=False),
                                   daily(old, 1.0, adjusted=True),
                                   {"status": "OK", "results": []})
        with self.assertRaises(steps.MissingData):
            steps.fetch_bars(client, ["SPY"], DAY, lookback_days=30, now=lambda: NOW)

    def test_no_instruments_is_an_error(self):
        client, _, _ = make_client()
        with self.assertRaises(steps.MissingData):
            steps.fetch_bars(client, [], DAY, lookback_days=30, now=lambda: NOW)


class CanonicalTest(unittest.TestCase):
    def test_canonical_is_sorted_compact_json_that_keeps_non_ascii_and_negative_zero_distinct(self):
        self.assertEqual(record.canonical({"b": [1, {"z": -0.0}], "a": "\u00e9"}),
                         '{"a":"\\u00e9","b":[1,{"z":-0.0}]}')
        self.assertEqual(record.canonical({"x": float("nan"), "y": float("inf")}), '{"x":NaN,"y":Infinity}')


class UtcStampTest(unittest.TestCase):
    def test_a_moment_in_any_zone_is_whole_second_utc_text(self):
        self.assertEqual(steps.utc_stamp(ny(dt.date(2026, 3, 4), 16)()), "2026-03-04T21:00:00Z")
        self.assertEqual(steps.utc_stamp(dt.datetime(2026, 3, 4, 23, 0, 5, 999999, tzinfo=dt.timezone.utc)),
                         "2026-03-04T23:00:05Z")


class RecordTest(unittest.TestCase):
    def test_refused_write_identifies_the_new_record_and_leaves_the_installed_one(self):
        for rec in (self.action_rec(1), self.rec()):
            with self.subTest(kind=rec["kind"]), tempfile.TemporaryDirectory() as d:
                path = record.write(d, rec)
                limit = os.path.getsize(path)
                with mock.patch.object(massive, "MAX_PAGED_BYTES", limit), self.assertRaises(record.Corrupt) as caught:
                    record.write(d, dict(rec, extra="too large"))
                self.assertIn("new record for {} not installed".format(path), str(caught.exception))
                self.assertIn("{} bytes".format(limit), str(caught.exception))
                self.assertEqual(record.read(path), rec)

    def test_write_checks_serialized_bytes_before_linking(self):
        for rec in (self.action_rec(1), self.rec()):
            digest = hashlib.sha256(record.canonical(rec).encode()).hexdigest()
            size = len(json.dumps({"sha256": digest, "record": rec}, sort_keys=True).encode())
            with self.subTest(kind=rec["kind"]), tempfile.TemporaryDirectory() as d:
                with mock.patch.object(massive, "MAX_PAGED_BYTES", size - 1), \
                        mock.patch.object(os, "link", wraps=os.link) as link:
                    with self.assertRaisesRegex(record.Corrupt, "{} bytes".format(size - 1)):
                        record.write(d, rec)
                    link.assert_not_called()
                    self.assertEqual(os.listdir(d), [])
                with mock.patch.object(massive, "MAX_PAGED_BYTES", size):
                    path = record.write(d, rec)
                    self.assertEqual(os.path.getsize(path), size)
                    record.verify(path, "rows" if "rows" in rec else "bars")

    def test_write_refuses_unreadable_values_and_headers_before_linking(self):
        for rec, reason in (
                (dict(self.action_rec(0), rows=["x" * (1 << 20)]), "value"),
                (dict(self.action_rec(0), a="x" * 32768, z="y" * 32768), "header"),
                (dict(self.rec(), kind="grouped", bars=None), "bars"),
                (dict(self.action_rec(0), rows=None), "rows"),
                (dict(self.rec(), bars=[json.loads("[" * 63 + "0" + "]" * 63)]), "64")):
            with self.subTest(reason=reason), tempfile.TemporaryDirectory() as d, \
                    mock.patch.object(os, "link", wraps=os.link) as link:
                with self.assertRaisesRegex(record.Corrupt, reason):
                    record.write(d, rec)
                link.assert_not_called()
                self.assertEqual(os.listdir(d), [])

    def rec(self):
        return {"kind": "universe", "source": "massive", "session": "2026-03-27",
                "fetched_at": "2026-03-27T21:05:00Z", "bars": [bar("A")], "tickers": []}

    def test_writes_a_named_file_that_reads_back_with_its_digest(self):
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, self.rec())
            self.assertEqual(os.path.basename(path), "universe_2026-03-27.json")
            self.assertEqual(record.read(path), self.rec())

    def test_a_recording_is_never_overwritten(self):
        with tempfile.TemporaryDirectory() as d:
            record.write(d, self.rec())
            with self.assertRaises(record.AlreadyRecorded):
                record.write(d, self.rec())

    def test_a_tampered_recording_is_refused_on_read(self):
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, self.rec())
            with open(path) as f:
                doc = json.load(f)
            doc["record"]["bars"][0]["c"] = 99.0
            with open(path, "w") as f:
                json.dump(doc, f)
            with self.assertRaises(record.Corrupt):
                record.read(path)

    def test_a_recording_that_is_not_a_record_document_is_refused_by_name(self):
        whole = json.dumps({"sha256": "0" * 64, "record": self.rec()})
        cases = {
            "not an object": "[1, 2]",
            "no record key": json.dumps({"sha256": "0" * 64}),
            "empty": "",
            "truncated": whole[:len(whole) // 2],
            "nested too deeply": "[" * 1000000 + "]" * 1000000,
        }
        for what, text in cases.items():
            with self.subTest(what):
                with tempfile.TemporaryDirectory() as d:
                    path = os.path.join(d, "bars_2026-03-27.json")
                    with open(path, "w") as f:
                        f.write(text)
                    def read_open(p):
                        with open(p) as f:
                            return record.read_open(f, p)
                    for reader in (record.read, read_open):
                        with self.assertRaises(record.Corrupt) as caught:
                            reader(path)
                        self.assertIn(path, str(caught.exception))

    def action_rec(self, n=50):
        return {"kind": "dividends", "source": "massive", "session": "2026-03-27", "from": "2026-03-02",
                "fetched_at": "2026-03-27T21:05:00Z",
                "rows": [{"id": "D{}".format(i), "ticker": "Té{}".format(i), "cash_amount": 0.1 * i,
                          "frequency": 4, "nested": {"z": [1, 2.5, None, True], "a": "x\"y"}} for i in range(n)]}

    def test_rows_are_read_one_at_a_time_as_read_gives_them(self):
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, self.action_rec())
            for chunk in (7, 64, 1 << 20):   # rows split across reads of the file
                header = {}
                with mock.patch.object(record, "CHUNK", chunk):
                    rows = list(record.iter_rows(path, header))
                whole = record.read(path)
                self.assertEqual(rows, whole["rows"], chunk)
                self.assertEqual(header, {k: v for k, v in whole.items() if k != "rows"}, chunk)

    def test_rows_of_an_empty_list_read_back(self):
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, self.action_rec(0))
            header = {}
            self.assertEqual(list(record.iter_rows(path, header)), [])
            self.assertEqual(header["session"], "2026-03-27")

    def test_a_tampered_recording_is_refused_when_read_row_by_row(self):
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, self.action_rec())
            with open(path) as f:
                doc = json.load(f)
            doc["record"]["rows"][3]["cash_amount"] = 99.0
            with open(path, "w") as f:
                json.dump(doc, f, sort_keys=True)
            with self.assertRaises(record.Corrupt):
                list(record.iter_rows(path, {}))
            with open(path, "w") as f:
                f.write(json.dumps(doc, sort_keys=True)[:-40])   # cut short after its rows began
            with self.assertRaises(record.Corrupt):
                list(record.iter_rows(path, {}))

    def test_a_tampered_recording_laid_out_as_written_is_refused_without_a_whole_read(self):
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, self.action_rec())
            with open(path) as f:
                doc = json.load(f)
            doc["record"]["rows"][3]["cash_amount"] = 99.0
            with open(path, "w") as f:
                json.dump(doc, f, sort_keys=True)   # the layout write gives, with a digest that differs
            with mock.patch.object(record, "read", side_effect=AssertionError("read whole")):
                with self.assertRaises(record.Corrupt):
                    list(record.iter_rows(path, {}))

    def test_rows_no_digest_covers_are_refused(self):
        # A second "rows" key: JSON keeps the last list, which the digest covers,
        # so the rows of the first list are covered by nothing.
        rec = self.action_rec(2)
        first, last = rec["rows"]
        covered = dict(rec, rows=[last])
        digest = hashlib.sha256(record.canonical(covered).encode()).hexdigest()
        head = ", ".join('"{}": {}'.format(k, json.dumps(rec[k])) for k in ("fetched_at", "from", "kind"))
        tail = ", ".join('"{}": {}'.format(k, json.dumps(rec[k])) for k in ("session", "source"))
        text = '{{"record": {{{}, "rows": [{}], "rows": [{}], {}}}, "sha256": "{}"}}'.format(
            head, json.dumps(first, sort_keys=True), json.dumps(last, sort_keys=True), tail, digest)
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "dividends_2026-03-02_2026-03-27.json")
            with open(path, "w") as f:
                f.write(text)
            self.assertEqual(record.read(path)["rows"], [last])
            with self.assertRaises(record.Corrupt):
                list(record.iter_rows(path, {}))

    def test_a_shuffled_recording_is_refused_even_with_a_valid_digest(self):
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, self.action_rec())
            with open(path) as f:
                doc = json.load(f)
            shuffled = {"sha256": doc["sha256"], "record": dict(reversed(list(doc["record"].items())))}
            with open(path, "w") as f:
                json.dump(shuffled, f, indent=1)
            self.assertEqual(record.read(path), self.action_rec())
            with self.assertRaises(record.Corrupt):
                list(record.iter_rows(path, {}))

    def test_the_directory_and_parents_of_created_directories_are_synced_after_the_link(self):
        with tempfile.TemporaryDirectory() as d:
            target = os.path.join(d, "a", "b")
            synced = []
            with mock.patch.object(record, "_sync_dir", side_effect=lambda p: synced.append(
                    (p, os.path.exists(os.path.join(target, "universe_2026-03-27.json"))))):
                record.write(target, self.rec())
            self.assertEqual(synced, [(target, True), (os.path.join(d, "a"), True), (d, True)])

    def test_an_existing_directory_alone_is_synced(self):
        with tempfile.TemporaryDirectory() as d:
            with mock.patch.object(record, "_sync_dir") as sync:
                record.write(d, self.rec())
            self.assertEqual([c.args[0] for c in sync.call_args_list], [d])

    def test_a_failed_sync_after_the_link_says_the_file_is_recorded(self):
        with tempfile.TemporaryDirectory() as d:
            with mock.patch.object(record, "_sync_dir", side_effect=OSError(5, "EIO")):
                with self.assertRaises(record.NotDurable) as cm:
                    record.write(d, self.rec())
            path = os.path.join(d, "universe_2026-03-27.json")
            self.assertEqual(cm.exception.path, path)
            self.assertIn("is recorded", str(cm.exception))
            self.assertEqual(record.read(path), self.rec())
            self.assertEqual(os.listdir(d), ["universe_2026-03-27.json"])

    def test_a_failed_temporary_removal_after_the_link_still_syncs_and_names_the_installed_recording(self):
        # ADR 0018: the name is durable only once its directory is synced, so
        # the sync is not skipped when removing the temporary file fails. The
        # failure then names the installed recording, never only the stray
        # temporary file, so it is not read as a write that failed.
        with tempfile.TemporaryDirectory() as d:
            removal = OSError(13, "EACCES")
            with mock.patch.object(record.os, "remove", side_effect=removal), \
                    mock.patch.object(record, "_sync_dir") as sync:
                with self.assertRaises(record.NotCleanedUp) as cm:
                    record.write(d, self.rec())
            final = os.path.join(d, "universe_2026-03-27.json")
            self.assertEqual(cm.exception.path, final)
            self.assertTrue(cm.exception.temporary.startswith(d) and cm.exception.temporary.endswith(".part"))
            self.assertIs(cm.exception.__cause__, removal)
            self.assertEqual(str(cm.exception), (
                "{} is recorded and its directory synced, but removing its temporary file {} failed: EACCES; keep "
                "the recording, do not record or re-fetch it again (a second write to that name is refused), and "
                "remove the temporary file by hand once the fault is fixed".format(final, cm.exception.temporary)))
            self.assertEqual([c.args[0] for c in sync.call_args_list], [d])
            self.assertEqual(record.read(final), self.rec())

    def test_a_failed_temporary_removal_and_a_failed_sync_say_the_file_is_recorded(self):
        with tempfile.TemporaryDirectory() as d:
            removal = OSError(13, "EACCES")
            with mock.patch.object(record.os, "remove", side_effect=removal), \
                    mock.patch.object(record, "_sync_dir", side_effect=OSError(5, "EIO")):
                with self.assertRaises(record.NotDurable) as cm:
                    record.write(d, self.rec())
            self.assertEqual(cm.exception.path, os.path.join(d, "universe_2026-03-27.json"))
            self.assertIs(cm.exception.__cause__, removal)

    def test_a_failed_temporary_removal_never_hides_why_the_link_failed(self):
        # An existing recording is still reported as one (AlreadyRecorded),
        # not as the stray temporary file's removal error.
        with tempfile.TemporaryDirectory() as d:
            record.write(d, self.rec())
            removal = OSError(13, "EACCES")
            with mock.patch.object(record.os, "remove", side_effect=removal):
                with self.assertRaises(record.AlreadyRecorded) as cm:
                    record.write(d, self.rec())
            self.assertEqual(cm.exception.__notes__, ["the temporary file could not be removed: EACCES"])

    def test_no_partial_file_is_left_when_serialising_fails(self):
        bad = self.rec()
        bad["bars"] = [object()]
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(TypeError):
                record.write(d, bad)
            self.assertEqual(os.listdir(d), [])

    def test_an_unencodable_record_creates_no_directory_on_the_way(self):
        bad = self.rec()
        bad["bars"] = [bar("A"), object()]
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(TypeError):
                record.write(os.path.join(d, "a", "b"), bad)
            self.assertEqual(os.listdir(d), [])

    def test_a_record_nested_past_the_recursion_limit_creates_nothing(self):
        bad = self.rec()
        deep = []
        for _ in range(sys.getrecursionlimit() + 100):
            deep = [deep]
        bad["bars"] = [bar("A"), deep]
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(RecursionError):
                record.write(os.path.join(d, "a", "b"), bad)
            self.assertEqual(os.listdir(d), [])

    def test_the_file_is_the_sorted_document_of_the_record_and_the_digest_of_its_canonical_text(self):
        rec = self.rec()
        rec["bars"] = [bar("A"), {"T": "\u00e9\u4e2d\U0001f600", "c": -0.0, "x": float("nan"), "y": [1, {"b": 2, "a": None}]}]
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, rec)
            with open(path, "rb") as f:
                written = f.read()
        digest = hashlib.sha256(record.canonical(rec).encode()).hexdigest()
        self.assertEqual(written, json.dumps({"sha256": digest, "record": rec}, sort_keys=True).encode())


class ResponseTest(unittest.TestCase):
    """Only complete Massive answers can establish coverage (manual, Market data, Recording)."""

    empty = {"status": "OK", "count": 0, "results": []}
    next_page = massive.BASE + "/v3/reference/tickers?cursor="

    def test_grouped_errors_name_the_session_and_keep_status_and_type(self):
        for response, error, status, detail in ((403, massive.MarketDataError, 403, "HTTP 403 from grouped bars"),
                                                (grouped(), steps.MissingData, None, "Massive grouped response")):
            with self.subTest(detail=detail):
                client, _, _ = make_client(response)
                with self.assertRaises(error) as caught:
                    history.fetch_grouped(client, DAY, lambda: NOW, steps.SETTLE)
                self.assertTrue(str(caught.exception).startswith("grouped bars for {}: {}".format(DAY, detail)),
                                caught.exception)
                self.assertEqual(caught.exception.status, status)
                self.assertTrue(caught.exception.__suppress_context__)

    def test_ticker_listing_errors_name_the_session_and_keep_status_and_type(self):
        for failure, status, detail in ((massive.MarketDataError("refused", status=403), 403, "refused"),
                                        ([], None, "missing pages")):
            with self.subTest(detail=detail):
                client = mock.Mock()
                client.tickers.side_effect = [failure]
                with self.assertRaises(massive.MarketDataError) as caught:
                    steps.universe_with_bars(client, DAY, [], False, lambda: NOW)
                self.assertTrue(str(caught.exception).startswith("tickers for {}: {}".format(DAY, detail)),
                                caught.exception)
                self.assertEqual(caught.exception.status, status)

    def test_duplicate_fields_cannot_replace_results_or_a_failure_status(self):
        for body in (b'{"status":"OK","results":[{}],"results":[]}',
                     b'{"status":"ERROR","status":"OK","results":[]}'):
            with self.subTest(body=body), tempfile.TemporaryDirectory() as d:
                response = FakeResponse(None)
                response.body = body
                client = massive.Client(KEY, min_interval=0, opener=mock.Mock(side_effect=[
                    FakeResponse(self.empty), response]))
                with self.assertRaises(massive.MarketDataError):
                    history.record_actions(client, DAY, DAY, d, now=lambda: NOW)
                self.assertEqual(os.listdir(d), [])

    def test_malformed_dividends_leave_both_windows_uncovered(self):
        for bad in ({}, [], {"results": []}, {"status": "OK"}, {"status": "OK", "count": 1},
                    {"status": "OK", "resultsCount": 0}, dict(self.empty, status="ERROR"),
                    *(dict(self.empty, results=value) for value in (None, False, "", {})),
                    dict(self.empty, count=1, results=[None]),
                    *(dict(self.empty, count=value) for value in (1, -1, False, None, 0.0, "0")),
                    dict(self.empty, resultsCount=1), {"status": "OK", "resultsCount": 1},
                    dict(self.empty, next_url=None),
                    dict(self.empty, status="DELAYED"), dict(self.empty, queryCount=1)):
            with self.subTest(bad=bad), tempfile.TemporaryDirectory() as d:
                client, _, _ = make_client(self.empty, bad)
                with self.assertRaises(massive.MarketDataError):
                    history.record_actions(client, DAY, DAY, d, now=lambda: NOW)
                self.assertEqual(os.listdir(d), [])
                for kind in history.KINDS:
                    with self.assertRaises(history.Gap):
                        history.load_actions(d, kind, DAY, DAY)

    def test_a_bad_split_or_incomplete_dividend_chain_records_neither_kind(self):
        dividend = dict(id="D", ticker="AAA", cash_amount=1, ex_dividend_date=str(DAY))
        first = dict(status="OK", results=[dividend], next_url=massive.BASE + "/v3/reference/dividends?cursor=2")
        for pages in (({}, self.empty), (dict(status="OK", results=[None]), self.empty),
                      (self.empty, first, {}), (self.empty, first, {"status": "OK", "count": 1})):
            with self.subTest(pages=pages), tempfile.TemporaryDirectory() as d:
                client, _, _ = make_client(*pages)
                with self.assertRaises(massive.MarketDataError):
                    history.record_actions(client, DAY, DAY, d, now=lambda: NOW)
                self.assertEqual(os.listdir(d), [])

    def test_each_action_fetch_must_return_complete_pages_before_either_write(self):
        row = dict(id="D", ticker="AAA", cash_amount=1, ex_dividend_date=str(DAY))
        unfinished = dict(status="OK", results=[row], next_url=massive.BASE + "/v3/reference/dividends?cursor=2")
        for pages in ([], [{}], [unfinished], [unfinished, unfinished, self.empty],
                      [self.empty, self.empty], [dict(self.empty, count=1, results=[None])]):
            with self.subTest(pages=pages), tempfile.TemporaryDirectory() as d:
                client = mock.Mock()
                client.splits.return_value = [self.empty]
                client.all_dividends.return_value = pages
                with self.assertRaises(massive.MarketDataError):
                    history.record_actions(client, DAY, DAY, d, now=lambda: NOW)
                self.assertEqual(os.listdir(d), [])

    def test_explicit_empty_actions_establish_coverage(self):
        with tempfile.TemporaryDirectory() as d:
            client, _, _ = make_client(self.empty, {"status": "OK", "results": []})
            history.record_actions(client, DAY, DAY, d, now=lambda: NOW)
            for kind in history.KINDS:
                self.assertEqual(history.load_actions(d, kind, DAY, DAY), [])

    def test_bad_first_middle_or_final_page_refuses_the_universe(self):
        for index in range(3):
            for change in ({}, {"status": None}, {"results": None}, {"results": [None]}, {"results": [{}]},
                           {"count": 0}, {"count": True}, {"resultsCount": 2}):
                pages = [dict(status="OK", count=1, results=[ticker(t)]) for t in ("AAA", "BBB", "CCC")]
                for i in (0, 1):
                    pages[i]["next_url"] = self.next_page + str(i + 1)
                pages[index] = dict(pages[index], **change) if change else {}
                with self.subTest(index=index, change=change), tempfile.TemporaryDirectory() as d:
                    client, opener, _ = make_client(grouped(bar("AAA")), *pages)
                    with self.assertRaises(massive.MarketDataError):
                        steps.run_universe(client, DAY, d, now=lambda: NOW)
                    self.assertEqual(os.listdir(d), [])
                    self.assertEqual(len(opener.requests), index + 2)

    def test_bad_continuation_cannot_end_or_redirect_a_listing(self):
        first = dict(status="OK", results=[ticker("A")], next_url=self.next_page + "1")
        last = dict(status="OK", results=[ticker("C")])
        for link in (False, 0, "", [], {}, None, " ", self.next_page, self.next_page + "2&cursor=3",
                     self.next_page + "%zz", self.next_page + "%00", self.next_page + "2#anchor",
                     self.next_page + "1&other=2", massive.BASE + "/v3/reference/splits?cursor=2",
                     massive.BASE + "/v3/reference/tickers?limit=2", "https://[bad?apiKey=" + KEY):
            with self.subTest(link=link), tempfile.TemporaryDirectory() as d:
                middle = dict(status="OK", results=[ticker("B")], next_url=link)
                client, opener, _ = make_client(grouped(bar("A")), first, middle, last)
                with self.assertRaises(massive.MarketDataError) as caught:
                    steps.run_universe(client, DAY, d, now=lambda: NOW)
                self.assertNotIn(KEY, str(caught.exception))
                self.assertEqual(len(opener.requests), 3)
                self.assertEqual(os.listdir(d), [])

    def test_overlong_next_url_is_refused_before_parsing(self):
        page = dict(status="OK", results=[ticker("A")], next_url=self.next_page.ljust(8193, "x"))
        with mock.patch.object(urllib.parse, "urlsplit", wraps=urllib.parse.urlsplit) as split:
            with self.assertRaisesRegex(massive.MarketDataError, "^invalid next_url from tickers$"):
                massive.check_page(massive.TICKERS, page)
            split.assert_not_called()

    def test_next_url_at_the_limit_is_accepted(self):
        cursor = "x" * (8192 - len(self.next_page))
        page = dict(status="OK", results=[ticker("A")], next_url=self.next_page + cursor)
        self.assertEqual(massive.check_page(massive.TICKERS, page), cursor)

    def test_distinct_long_cursors_never_reach_the_parse_cache(self):
        page = dict(status="OK", results=[ticker("A")])
        with mock.patch.object(urllib.parse, "urlsplit", wraps=urllib.parse.urlsplit) as split:
            for i in range(200):
                page["next_url"] = self.next_page + str(i) + "x" * 65536
                with self.assertRaises(massive.MarketDataError):
                    massive.check_page(massive.TICKERS, page)
            split.assert_not_called()

    def test_a_listing_past_the_total_paged_byte_cap_writes_nothing(self):
        pages = [dict(status="OK", results=[ticker(t)], next_url=self.next_page + str(i + 1))
                 for i, t in enumerate(("AAA", "BBB"))]
        pages.append(dict(status="OK", results=[ticker("CCC")]))
        sizes = [len(FakeResponse(p).body) for p in pages]
        with tempfile.TemporaryDirectory() as d, \
                mock.patch.object(massive, "MAX_PAGED_BYTES", sizes[0] + sizes[1] - 1):
            client, opener, _ = make_client(grouped(bar("AAA")), *pages)
            with self.assertRaisesRegex(massive.MarketDataError, "pagination of tickers exceeded"):
                steps.run_universe(client, DAY, d, now=lambda: NOW)
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(opener.requests), 3)

    def test_only_zero_count_ok_aggregates_can_omit_results(self):
        empty = {"status": "OK", "resultsCount": 0}
        client, _, _ = make_client(empty, empty)
        with self.assertRaises(steps.MissingData):
            steps.grouped_bars(client.grouped(DAY), DAY)
        pages = client.daily_bars("AAA", DAY, DAY, adjusted=False)
        self.assertEqual(massive.page_rows(massive.daily_path("AAA", DAY, DAY), pages), [])
        for bad in (dict(empty, resultsCount=1), dict(empty, resultsCount=False),
                    dict(empty, status="DELAYED"), dict(empty, results=None), {"status": "OK"}):
            with self.subTest(bad=bad), self.assertRaises(massive.MarketDataError):
                make_client(bad)[0].grouped(DAY)

    def test_grouped_requires_a_complete_single_page(self):
        good = grouped(bar("A"))
        for bad in (dict(good, resultsCount=True), dict(good, resultsCount=0),
                    dict(good, queryCount=-1), dict(good, results=[{}]), dict(good, next_url=self.next_page + "2"),
                    {k: v for k, v in good.items() if k != "status"},
                    {k: v for k, v in good.items() if k != "resultsCount"}):
            with self.subTest(bad=bad), tempfile.TemporaryDirectory() as d:
                client, _, _ = make_client(bad)
                with self.assertRaises(massive.MarketDataError):
                    history.backfill(client, d, DAY, 1, now=lambda: NOW)
                self.assertEqual(os.listdir(d), [])

    def test_bad_daily_bars_or_dividends_refuse_the_instrument_file(self):
        raw = daily(DAY, 1, adjusted=False)
        split = dict(raw, adjusted=True)
        for pages in ((dict(raw, resultsCount=2), split, self.empty),
                      (dict(raw, results=[dict(agg(DAY, 1), t=10**30)]), split, self.empty),
                      (raw, dict(split, adjusted=False), self.empty),
                      (raw, dict(split, resultsCount=2, results=split["results"] + [{}]), self.empty),
                      (raw, split, {"status": "OK", "results": [{"ticker": "AAA"}]}),
                      (raw, split, {"status": "OK", "count": 1})):
            with self.subTest(pages=pages), tempfile.TemporaryDirectory() as d:
                client, _, _ = make_client(*pages)
                with self.assertRaises(massive.MarketDataError):
                    steps.run_bars(client, ["AAA"], DAY, d, now=lambda: NOW)
                self.assertEqual(os.listdir(d), [])


class EndToEndTest(unittest.TestCase):
    def test_a_failed_fetch_writes_nothing_and_a_good_one_leaves_no_key(self):
        key_bearing = {"status": "OK", "results": [ticker("AAA")],
                       "next_url": "https://api.massive.com/v3/reference/tickers?cursor=2&apiKey=" + KEY}
        with tempfile.TemporaryDirectory() as d:
            client, _, _ = make_client({"status": "OK", "resultsCount": 0, "results": []})
            with self.assertRaises(steps.MissingData):
                steps.run_universe(client, DAY, d, now=lambda: NOW)
            self.assertEqual(os.listdir(d), [])
            client, _, _ = make_client(grouped(bar("AAA")), key_bearing, {"status": "OK", "results": []})
            path = steps.run_universe(client, DAY, d, now=lambda: NOW)
            with open(path) as f:
                self.assertNotIn(KEY, f.read())


def decoder_depth_limit():
    """The first nesting depth the JSON decoder refuses."""
    low, high = 0, 1000000   # the excessive nesting used in RecordTest
    while high - low > 1:
        depth = (low + high) // 2
        try:
            json.loads("[" * depth + "]" * depth)
        except RecursionError:
            high = depth
        else:
            low = depth
    return high


def nested_document(rec, key, levels, where="row"):
    """A digest-valid recording whose text nests ``levels`` deep in all, through a field "extra" of its first
    row (where="row"), of its record (where="field"), or of its first row and then repeated in that row as
    0, so the decoded row is shallow (where="repeated"). The arrays are inserted as text because the encoder
    can reach its own recursion limit before the decoder does."""
    holder = rec if where == "field" else rec[key][0]
    holder["extra"] = 0
    enclosing = 2 if where == "field" else 4   # document, record (, row list, row)
    arrays = "[" * (levels - enclosing) + "0" + "]" * (levels - enclosing)
    body = record.canonical(rec)
    if where == "repeated":   # the digest covers the decoded row, which keeps the last "extra"
        digest = hashlib.sha256(body.encode()).hexdigest()
        body = body.replace('"extra":0', '"extra":' + arrays + ',"extra":0', 1)
    else:
        body = body.replace('"extra":0', '"extra":' + arrays, 1)
        digest = hashlib.sha256(body.encode()).hexdigest()
    return '{"record":' + body + ',"sha256":"' + digest + '"}'


def depth_boundary_document(rec, key, where="row"):
    """A recording the whole reader refuses as nested too deeply, though the value nested deepest decodes
    alone, outside the document, record and row list (see nested_document for ``where``)."""
    return nested_document(rec, key, decoder_depth_limit(), where)


def write_depth_boundary_dividends(directory, day):
    row = dict(id="D", ticker="A", ex_dividend_date=str(day), cash_amount=1)
    rec = {"kind": "dividends", "from": str(day), "session": str(day), "rows": [row]}
    with open(os.path.join(directory, record.filename(rec)), "w") as f:
        f.write(depth_boundary_document(rec, "rows", "repeated"))


class RecordRowDepthTest(unittest.TestCase):
    def test_stream_checked_refuses_excessive_nesting_with_the_file_at_eof(self):
        doc = nested_document({"rows": [{"id": "D"}]}, "rows", record.STREAM_DEPTH + 1)
        with tempfile.TemporaryFile() as f:
            f.write(doc.encode())
            f.seek(0, os.SEEK_END)
            with self.assertRaisesRegex(record.Corrupt, "nesting exceeds 64 levels"):
                list(record.stream_checked("dividends.json", {}, file=f))

    def test_iter_rows_refuses_the_decoder_depth_limit_before_yielding(self):
        for where in ("row", "field", "repeated"):
            with self.subTest(where=where), tempfile.TemporaryDirectory() as d:
                # "bars" sorts before "extra", so the deep record field comes after a readable bar.
                key = "bars" if where == "field" else "rows"
                path = os.path.join(d, "recording.json")
                with open(path, "w") as f:
                    f.write(depth_boundary_document({key: [{"id": "D"}]}, key, where))
                with self.assertRaises(record.Corrupt) as whole:
                    record.read(path)
                self.assertIsInstance(whole.exception.__cause__, RecursionError)
                rows = []
                with self.assertRaises(record.Corrupt) as refused:
                    rows.extend(record.iter_rows(path, {}, key))
                self.assertEqual(rows, [])
                self.assertIn("64", str(refused.exception))

    def test_verify_and_replay_enforce_depth_and_field_order_without_a_whole_read(self):
        for where in ("row", "field", "repeated"):
            for levels in (64, 65, decoder_depth_limit()):
                with self.subTest(where=where, levels=levels), tempfile.TemporaryDirectory() as d:
                    path = os.path.join(d, "dividends.json")
                    with open(path, "w") as f:
                        f.write(nested_document({"kind": "dividends", "rows": [{"id": "D"}]}, "rows", levels, where))
                    header = {}
                    with mock.patch.object(record, "read_open", side_effect=AssertionError("read whole")), \
                            mock.patch.object(record, "nested_deeper_than_stream_depth",
                                              wraps=record.nested_deeper_than_stream_depth) as scan:
                        if levels == 64 and where != "repeated":
                            self.assertIsNone(record.verify(path))
                            rows = list(record.iter_rows(path, header))
                        else:
                            with self.assertRaises(record.Corrupt):
                                record.verify(path)
                            with self.assertRaises(record.Corrupt):
                                list(record.iter_rows(path, header))
                            self.assertEqual(header, {})
                        self.assertEqual(scan.call_count, 2)
                    if levels == 64 and where != "repeated":
                        whole = record.read(path)
                        self.assertEqual(rows, whole.pop("rows"))
                        self.assertEqual(header, whole)


class RecordVerifyTest(unittest.TestCase):
    def outcome(self, call, path):
        try:
            call(path)
        except record.Corrupt as e:
            self.assertIn(path, str(e))
            return str(e)
        return None

    def test_brackets_and_escapes_in_strings_do_not_count_as_nesting(self):
        # The text before the row's string is about 45 characters, so the pads put each place in the
        # escapes, backslash or the character it escapes, at a chunk boundary.
        for pad in range(record.CHUNK - 64, record.CHUNK - 32):
            text = 'x' * pad + '\\"[{' * 100 + "\\\\"
            rec = {"kind": "dividends", "session": "2026-03-27", "rows": [{"id": text}]}
            with self.subTest(pad=pad), tempfile.TemporaryDirectory() as d:
                path = record.write(d, rec)
                with open(path, "rb", buffering=0) as f:
                    self.assertFalse(record.nested_deeper_than_stream_depth(f))
                with mock.patch.object(record, "read", wraps=record.read) as read:
                    self.assertIsNone(record.verify(path))
                    self.assertEqual(read.call_count, 0)

    def test_verify_accepts_and_refuses_exactly_what_replay_does(self):
        rec = {"kind": "dividends", "source": "massive", "session": "2026-03-27", "from": "2026-03-02",
               "fetched_at": "x", "rows": [{"id": "D{}".format(n), "cash_amount": 0.5 + n} for n in range(3000)]}
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, rec)
            with open(path) as f:
                text = f.read()
            doc = json.loads(text)
            tampered = json.loads(text)
            tampered["record"]["rows"][-1]["cash_amount"] = 9.0
            repeated = text.replace('"kind": "dividends"', '"kind": "splits", "kind": "dividends"', 1)
            deep = "[" * 1000000 + "]" * 1000000   # past the decoder's stack limit: RecursionError
            cases = {
                "intact": text,
                "a row changed": json.dumps(tampered, sort_keys=True),
                "a stated digest changed": text.replace(doc["sha256"], "0" * 64),
                "truncated after rows": text[:len(text) * 2 // 3],
                "truncated at the end": text[:-1],
                "empty": "",
                "not JSON": "not json",
                "no record": json.dumps({"sha256": doc["sha256"]}),
                "a repeated field": repeated,
                "fields out of order": json.dumps({"sha256": doc["sha256"],
                                                   "record": dict(reversed(list(doc["record"].items())))}),
                "too deeply nested": "[" * 100000 + "]" * 100000,
                "nested too deeply in a row": text.replace('"rows": [', '"rows": [' + deep + ", ", 1),
                "nested too deeply in a field": text.replace('"kind": "dividends"', '"kind": ' + deep, 1),
            }
            for name, value in (("a list", [1, 2]), ("a string", "dividends"), ("null", None)):
                cases["a record that is " + name] = json.dumps(
                    {"record": value, "sha256": hashlib.sha256(record.canonical(value).encode()).hexdigest()},
                    sort_keys=True)

            def replay(p):
                list(record.iter_rows(p, {}))

            for name, body in cases.items():
                with self.subTest(case=name):
                    with open(path, "w") as f:
                        f.write(body)
                    result = self.outcome(record.verify, path)
                    self.assertEqual(result, self.outcome(replay, path))
                    self.assertEqual(result is None, name == "intact")
            with open(path, "w") as f:
                f.write(text)
            self.assertIsNone(record.verify(path))
            with open(path, "wb") as f:
                f.write(b"\xff\xfe" + text.encode())
            self.assertIsNotNone(self.outcome(record.verify, path))
            self.assertEqual(self.outcome(record.verify, path), self.outcome(replay, path))


if __name__ == "__main__":
    unittest.main()
