"""The market-data clients read a response body under a byte cap and an overall
deadline, and refuse a body cut short of its stated length (docs/manual/market-data.md,
"What can go wrong"), against a stand-in HTTP server on 127.0.0.1 that drips
bytes past the deadline, sends more than the cap, or closes before its stated
Content-Length. The real socket is used so the read itself, not a fake, is
what is bounded."""
import http.server
import threading
import time
import unittest
import urllib.error
import urllib.request
from unittest import mock

from marketdata import fx, massive, sectors

DRIP_STOPS_AFTER = 3.0   # seconds; the stand-in ends a drip itself, so a client that never stops still returns


class StandIn(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def log_message(self, *args):
        pass

    def do_GET(self):
        mode = self.server.mode
        self.send_response(200)
        if mode == "big":
            body = b"a" * self.server.size
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            try:
                self.wfile.write(body)
            except OSError:
                pass
        elif mode == "drip":
            self.end_headers()
            end = time.monotonic() + DRIP_STOPS_AFTER
            try:
                while time.monotonic() < end:
                    self.wfile.write(b"x")
                    self.wfile.flush()
                    time.sleep(0.05)
            except OSError:
                pass
        elif mode == "short":
            body = self.server.body
            self.send_header("Content-Length", str(len(body) + 50_000))
            self.end_headers()
            self.wfile.write(body)
        else:
            body = self.server.body
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)


class Served(unittest.TestCase):
    def serve(self, mode, size=0, body=b""):
        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), StandIn)
        server.mode, server.size, server.body = mode, size, body
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(thread.join, 5)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return "http://127.0.0.1:{}/x".format(server.server_address[1])

    @staticmethod
    def opener(local):
        """An opener that ignores the (allowed-host) request and reads the
        stand-in instead, so the client's own read of the body runs."""
        def open_(req, timeout=None):
            resp = urllib.request.urlopen(local, timeout=timeout)
            resp.geturl = lambda: req.full_url
            return resp
        return open_


class MassiveBounded(Served):
    def client(self, local):
        return massive.Client("k", min_interval=0, sleep=lambda s: None, opener=self.opener(local))

    def test_a_body_over_the_cap_is_refused(self):
        local = self.serve("big", size=200_000)
        with mock.patch.object(massive, "MAX_DOWNLOAD_BYTES", 1000, create=True):
            with self.assertRaisesRegex(massive.MarketDataError, "byte limit"):
                self.client(local).get_url("https://api.massive.com/v2/x")

    def test_a_body_dripped_past_the_deadline_is_refused(self):
        local = self.serve("drip")
        started = time.monotonic()
        with mock.patch.object(massive, "DOWNLOAD_SECONDS", 0.5, create=True):
            with self.assertRaisesRegex(massive.MarketDataError, "deadline"):
                self.client(local).get_url("https://api.massive.com/v2/x")
        self.assertLess(time.monotonic() - started, DRIP_STOPS_AFTER)

    def test_a_body_cut_short_of_its_stated_length_is_refused(self):
        local = self.serve("short", body=b'{"status": "OK", "results": []}')
        with self.assertRaisesRegex(massive.MarketDataError, "ended before its stated length"):
            self.client(local).get_url("https://api.massive.com/v2/x")

    def test_a_body_inside_both_limits_is_read(self):
        local = self.serve("ok", body=b'{"status": "OK", "results": []}')
        self.assertEqual(self.client(local).get_url("https://api.massive.com/v2/x")["results"], [])


class SectorsBounded(Served):
    def test_a_body_over_the_cap_is_refused(self):
        local = self.serve("big", size=200_000)
        with mock.patch.object(sectors, "MAX_DOWNLOAD_BYTES", 1000, create=True):
            with self.assertRaisesRegex(massive.MarketDataError, "byte limit"):
                sectors.http_get(sectors.IWV_URL, opener=self.opener(local))

    def test_a_body_dripped_past_the_deadline_is_refused(self):
        local = self.serve("drip")
        started = time.monotonic()
        with mock.patch.object(sectors, "DOWNLOAD_SECONDS", 0.5, create=True):
            with self.assertRaisesRegex(massive.MarketDataError, "deadline"):
                sectors.http_get(sectors.IWV_URL, opener=self.opener(local))
        self.assertLess(time.monotonic() - started, DRIP_STOPS_AFTER)

    def test_a_body_cut_short_of_its_stated_length_is_refused(self):
        # A cut holdings file parses (one equity row is enough), so only the
        # stated length shows it is not whole.
        local = self.serve("short", body=b"Ticker,Sector\nAAPL,Information Technology\n")
        with self.assertRaisesRegex(massive.MarketDataError, "ended before its stated length"):
            sectors.http_get(sectors.IWV_URL, opener=self.opener(local))

    def test_a_body_inside_both_limits_is_read(self):
        local = self.serve("ok", body=b"Ticker,Sector\n")
        text, read_from = sectors.http_get(sectors.IWV_URL, opener=self.opener(local))
        self.assertEqual((text, read_from), ("Ticker,Sector\n", sectors.IWV_URL))


class FxBounded(Served):
    """fx already had the bound: the stand-in confirms it still holds after the move."""

    def test_a_body_over_the_cap_is_refused(self):
        local = self.serve("big", size=200_000)
        with mock.patch.object(fx, "MAX_DOWNLOAD_BYTES", 1000):
            with self.assertRaisesRegex(massive.MarketDataError, "byte limit"):
                fx.http_get(fx.URL, opener=self.opener(local))

    def test_a_body_dripped_past_the_deadline_is_refused(self):
        local = self.serve("drip")
        with mock.patch.object(fx, "DOWNLOAD_SECONDS", 0.5):
            with self.assertRaisesRegex(massive.MarketDataError, "deadline"):
                fx.http_get(fx.URL, opener=self.opener(local))

    def test_a_body_cut_short_of_its_stated_length_is_refused(self):
        local = self.serve("short", body=b"PK")
        with self.assertRaisesRegex(massive.MarketDataError, "ended before its stated length"):
            fx.http_get(fx.URL, opener=self.opener(local))


class OneRedirectPolicy(unittest.TestCase):
    """One parameterised redirect class and host check serve all three clients."""

    def test_the_three_clients_share_one_redirect_class(self):
        kinds = {type(h) for o in (massive.OPENER, sectors.OPENER, fx.OPENER) for h in o.handlers
                 if isinstance(h, urllib.request.HTTPRedirectHandler) and type(h) is not urllib.request.HTTPRedirectHandler}
        self.assertEqual(kinds, {massive.HostOnlyRedirect})


class UnboundedBody:
    """A redirect response's body whose unbounded ``read()`` is the defect:
    it records any read with no size, and whether the body was closed."""

    def __init__(self):
        self.unbounded_reads, self.closed, self.unbounded_before_close = 0, False, None
        self.sized_reads = []

    def read(self, amt=None):
        if amt is None or amt < 0:
            self.unbounded_reads += 1
            return b""
        self.sized_reads.append(amt)
        return b"x" * amt

    def close(self):
        self.unbounded_before_close = self.unbounded_reads
        self.closed = True


class Parent:
    """The opener a followed redirect goes back to; records the next hop."""

    def __init__(self):
        self.opened = []

    def open(self, req, timeout=None):
        self.opened.append(req.full_url)
        return "next hop"


class RedirectBodiesAreNotDrained(unittest.TestCase):
    """A redirect hop's body is closed unread, never drained with an
    unrestricted read: only the final response is read, by read_bounded under
    its byte cap and deadline (docs/manual/market-data.md, "What can go wrong")."""

    CLIENTS = ((massive._is_massive, "https://api.massive.com/v3/x", "https://api.massive.com/v3/y"),
               (sectors._is_source, "https://www.ishares.com/x.csv", "https://www.ishares.com/y.csv"),
               (fx._source, fx.URL, "https://www.ecb.europa.eu/y.zip"))

    def hop(self, allowed, url, location, code, body=None):
        handler = massive.HostOnlyRedirect(allowed, "refused")
        handler.parent = Parent()
        req = urllib.request.Request(url)
        req.timeout = 60
        body = UnboundedBody() if body is None else body
        result = getattr(handler, "http_error_{}".format(code))(req, body, code, "Moved", {"location": location})
        return handler.parent, body, result

    def test_an_allowed_redirect_is_followed_without_reading_its_body(self):
        for allowed, url, location in self.CLIENTS:
            for code in (301, 302, 303, 307, 308):
                with self.subTest(url=url, code=code):
                    parent, body, result = self.hop(allowed, url, location, code)
                    self.assertEqual(result, "next hop")
                    self.assertEqual(parent.opened, [location])
                    self.assertEqual(body.unbounded_reads, 0)
                    self.assertTrue(body.closed)

    def test_a_redirect_off_the_source_is_still_refused_without_reading_its_body(self):
        for allowed, url, _ in self.CLIENTS:
            for code in (301, 302, 303, 307, 308):
                with self.subTest(url=url, code=code):
                    body = UnboundedBody()
                    with self.assertRaises(urllib.error.HTTPError) as caught:
                        self.hop(allowed, url, "https://evil.example/x", code, body)
                    self.assertFalse(body.closed)
                    caught.exception.close()
                    self.assertEqual(body.unbounded_before_close, 0)
                    self.assertTrue(body.closed)
                    self.assertEqual(caught.exception.code, code)
                    self.assertEqual(caught.exception.reason, "refused")

    def test_a_sized_read_of_a_hop_reaches_the_real_body(self):
        body = UnboundedBody()
        self.assertEqual(massive._Undrained(body).read(3), b"xxx")
        self.assertEqual(body.sized_reads, [3])


if __name__ == "__main__":
    unittest.main()
