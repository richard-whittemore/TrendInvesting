"""Tests for the sector-label recordings (GICS from iShares IWV, Nasdaq's
screener as the fallback). Every response is synthetic; no network."""
import datetime as dt
import hashlib
import io
import json
import os
import tempfile
import unittest
import urllib.error
import urllib.request
from unittest import mock

from marketdata import encode, record, sectors, steps
from marketdata.massive import MarketDataError

D = dt.date
NOW = lambda: dt.datetime(2026, 3, 27, 22, 0, tzinfo=dt.timezone.utc)   # noqa: E731


def iwv_csv(*rows, as_of="Mar 26, 2026"):
    """An iShares holdings file: preamble, header, (ticker, sector, asset class) rows, footer."""
    lines = ["﻿iShares Russell 3000 ETF", 'Fund Holdings as of,"{}"'.format(as_of), "",
             "Ticker,Name,Sector,Asset Class,Market Value"]
    lines += ['"{}","NAME","{}","{}","1.00"'.format(t, s, a) for t, s, a in rows]
    return "\n".join(lines + ["", "The content contained herein is owned or licensed by BlackRock"])


def screener(*rows):
    return json.dumps({"data": {"headers": {}, "rows": [{"symbol": t, "name": "N", "sector": s} for t, s in rows]},
                       "status": {"rCode": 200}})


class Response(io.BytesIO):
    """A response read from ``url`` (the request's own, unless redirected)."""

    def __init__(self, body, url):
        super().__init__(body.encode())
        self.url = url

    def geturl(self):
        return self.url


class FakeOpener:
    """Answers each request with the next queued item: an HTTP status to
    fail with, a body, or (body, URL the body was read from after redirects)."""

    def __init__(self, *queue):
        self.queue, self.requests = list(queue), []

    def __call__(self, req, timeout=None):
        self.requests.append(req)
        item = self.queue.pop(0)
        if isinstance(item, int):
            raise urllib.error.HTTPError(req.full_url, item, "err", {}, io.BytesIO(b""))
        body, url = item if isinstance(item, tuple) else (item, req.full_url)
        return Response(body, url)


def getter(*queue):
    opener = FakeOpener(*queue)
    return (lambda url: sectors.http_get(url, opener=opener)), opener


def advancing(clock, step, *queue):
    """A getter whose every download takes ``step`` on the clock ``clock[0]``."""
    get, _ = getter(*queue)

    def timed(url):
        answer = get(url)
        clock[0] += step
        return answer
    return timed


class ParseTest(unittest.TestCase):
    def test_the_iwv_file_gives_each_equitys_gics_sector_and_its_date(self):
        as_of, rows = sectors.parse_iwv(iwv_csv(("AAPL", "Information Technology", "Equity"),
                                                ("BRKB", "Financials", "Equity"),
                                                ("USD", "Cash and/or Derivatives", "Cash")))
        self.assertEqual(as_of, "Mar 26, 2026")
        self.assertEqual(rows, {"AAPL": "Information Technology", "BRKB": "Financials"})

    def test_an_iwv_equity_whose_ticker_has_no_letter_or_digit_is_skipped(self):
        # It labels no stock, so its sector cannot pass the vocabulary check for the stocks that do.
        _, rows = sectors.parse_iwv(iwv_csv(("-", "Financials", "Equity"),
                                            ("AAPL", "Renamed Technology", "Equity")))
        self.assertEqual(rows, {"AAPL": "Renamed Technology"})
        with self.assertRaises(sectors.Unusable):
            sectors._vocabulary("sectors-iwv", rows)

    def test_a_page_that_is_not_a_holdings_file_is_refused(self):
        for text in ("<!DOCTYPE html><html>blocked</html>", iwv_csv(("USD", "Cash", "Cash"))):
            with self.subTest(text[:20]), self.assertRaises(sectors.Unusable):
                sectors.parse_iwv(text)

    def test_an_iwv_file_with_its_sector_column_renamed_is_refused(self):
        text = iwv_csv(("AAPL", "Information Technology", "Equity")).replace(",Sector,", ",GICS Sector,")
        with self.assertRaises(sectors.Unusable):
            sectors.parse_iwv(text)

    def test_a_screener_response_with_its_sector_field_renamed_is_refused(self):
        body = {"data": {"rows": [{"symbol": "SHOP", "industry": "Technology"}, {"symbol": "AAPL", "industry": "x"}]}}
        with self.assertRaises(sectors.Unusable):
            sectors.parse_nasdaq(body)

    def test_the_screener_gives_each_symbols_sector(self):
        self.assertEqual(sectors.parse_nasdaq(json.loads(screener(("BRK/B", "Finance"), ("SHOP", "Technology")))),
                         {"BRKB": "Finance", "SHOP": "Technology"})

    def test_a_screener_response_without_rows_is_refused(self):
        for body in ({}, {"data": None}, {"data": {"rows": []}}, {"data": {"rows": [{"sector": "x"}]}}):
            with self.subTest(body), self.assertRaises(sectors.Unusable):
                sectors.parse_nasdaq(body)


def records(iwv_rows, nasdaq_rows, session="2026-03-27", fetched_at=None):
    """Fetched by default at 22:00 UTC on the session's own evening (its close
    is 20:00 UTC in late March)."""
    fetched_at = fetched_at or session + "T22:00:00Z"
    return ({"kind": "sectors-iwv", "source": sectors.IWV_SOURCE, "session": session, "fetched_at": fetched_at,
             "url": sectors.IWV_URL, "as_of": "Mar 26, 2026", "body": iwv_csv(*iwv_rows)},
            {"kind": "sectors-nasdaq", "source": sectors.NASDAQ_SOURCE, "session": session, "fetched_at": fetched_at,
             "url": sectors.NASDAQ_URL, "rows": json.loads(screener(*nasdaq_rows))["data"]["rows"]})


class LabelsTest(unittest.TestCase):
    def test_gics_first_then_the_screener_in_one_vocabulary_else_no_label(self):
        iwv, nasdaq = records([("AAPL", "Information Technology", "Equity"), ("JPM", "Financials", "Equity"),
                               ("ODD", "Cash and/or Derivatives", "Equity")],
                              [("AAPL", "Finance"), ("SHOP", "Technology"), ("BRK/B", "Miscellaneous"),
                               ("ODD", "Energy"), ("NONE", "")])
        got = sectors.labels(iwv, nasdaq)
        self.assertEqual(got["AAPL"], ("Technology", sectors.IWV_SOURCE))
        self.assertEqual(got["JPM"], ("Financial Services", sectors.IWV_SOURCE))
        # GICS and the screener name technology alike, so the cap counts both.
        self.assertEqual(got["SHOP"], ("Technology", sectors.NASDAQ_SOURCE))
        # An unmapped label falls through to the next source, then to none.
        self.assertEqual(got["ODD"], ("Energy", sectors.NASDAQ_SOURCE))
        self.assertNotIn("BRKB", got)
        self.assertNotIn("NONE", got)

    def test_every_source_sector_maps_onto_a_morningstar_sector(self):
        self.assertEqual(sorted(set(sectors.GICS_SECTORS.values())), sorted(sectors.MORNINGSTAR_SECTORS))
        self.assertEqual(sorted(set(sectors.NASDAQ_SECTORS.values())), sorted(sectors.MORNINGSTAR_SECTORS))

    def test_a_ticker_two_rows_label_differently_is_left_to_the_next_source(self):
        iwv, nasdaq = records([("BF.B", "Consumer Staples", "Equity"), ("BFB", "Energy", "Equity")],
                              [("BF/B", "Consumer Staples")])
        self.assertEqual(sectors.labels(iwv, nasdaq)["BFB"], ("Consumer Defensive", sectors.NASDAQ_SOURCE))

    def test_a_session_whose_labels_all_fail_to_map_is_refused(self):
        # A renamed vocabulary at both sources leaves every row unmapped: the
        # encoder refuses the session rather than emit a snapshot with no
        # label, which the momentum rule would rank with no sector cap.
        iwv, nasdaq = records([("AAPL", "Info Tech", "Equity")], [("SHOP", "Tech")])
        with self.assertRaises(sectors.Unusable):
            sectors.labels(iwv, nasdaq)

    def test_one_source_whose_vocabulary_maps_nothing_refuses_the_session(self):
        # The other source covering nearly every stock would hide a renamed
        # vocabulary: the cap would silently count in another scheme.
        for iwv_rows, nasdaq_rows in ((([("AAPL", "Info Tech", "Equity")]), [("SHOP", "Technology")]),
                                      ([("AAPL", "Information Technology", "Equity")], [("SHOP", "Tech")])):
            iwv, nasdaq = records(iwv_rows, nasdaq_rows)
            with self.assertRaises(sectors.Unusable):
                sectors.labels(iwv, nasdaq)

    def test_a_source_with_only_ambiguous_rows_is_not_a_vocabulary_outage(self):
        # Every row ambiguous leaves the source nothing to map, but its
        # vocabulary is not at fault: the other source labels the session.
        iwv, nasdaq = records([("BF.B", "Consumer Staples", "Equity"), ("BFB", "Energy", "Equity")],
                              [("SHOP", "Technology")])
        self.assertEqual(sectors.labels(iwv, nasdaq), {"SHOP": ("Technology", sectors.NASDAQ_SOURCE)})

    def test_tickers_match_without_punctuation(self):
        self.assertEqual(sectors.norm("brk.b"), "BRKB")
        self.assertEqual(sectors.norm("BF/B"), "BFB")


class RecordTest(unittest.TestCase):
    def assert_recording_refused(self, directory, path, kind, replay_error=sectors.RefusedRecording):
        day = D(2026, 3, 27)
        with self.subTest(step="verify"), self.assertRaisesRegex(sectors.RefusedRecording, os.path.basename(path)):
            sectors.verify_recording(path, kind)
        with self.subTest(step="direct replay"), self.assertRaisesRegex(replay_error, os.path.basename(path)):
            sectors.latest(directory, kind, day)
        universe = {"tickers": [{"ticker": "B", "type": "CS"}], "bars": [{"T": "B", "c": 10, "v": 100}]}
        with self.subTest(step="listed replay"), self.assertRaisesRegex(replay_error, os.path.basename(path)):
            encode._universe_rows(directory, day, universe, 7, set(), listing=encode.list_recordings(directory))

    def test_bad_screener_rows_refuse_both_downloads_and_any_replay(self):
        for bad in ((" \t", "Energy"), ("B", False), ("B", 0), ("B", []), ("B", {})):
            rows = [("A", "Energy"), bad]
            iwv, nasdaq = records([("A", "Energy", "Equity")], rows)
            with self.subTest(row=bad), tempfile.TemporaryDirectory() as d:
                get, _ = getter(iwv["body"], screener(*rows))
                with self.subTest(step="fetch"), self.assertRaises(sectors.Unusable):
                    sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
                with self.subTest(step="install"):
                    self.assertEqual(os.listdir(d), [])
                with self.subTest(step="labels"), self.assertRaises(sectors.Unusable):
                    sectors.labels(iwv, nasdaq)
            with self.subTest(row=bad), tempfile.TemporaryDirectory() as d:
                record.write(d, iwv)
                self.assert_recording_refused(d, record.write(d, nasdaq), nasdaq["kind"])

    def test_a_screener_download_with_a_duplicate_field_is_refused_and_nothing_is_written(self):
        # The earlier value is the bad one, so a decoder keeping the last
        # value would pass the rows' checks (docs/manual/market-data.md,
        # "Encoding").
        good = screener(("A", "Energy"))
        cases = {"symbol": good.replace('"symbol": "A"', '"symbol": " ", "symbol": "A"', 1),
                 "rows": good.replace('"rows": [', '"rows": [{"symbol": " "}], "rows": [', 1)}
        for field, body in cases.items():
            with self.subTest(field=field), tempfile.TemporaryDirectory() as d:
                get, _ = getter(iwv_csv(("A", "Energy", "Equity")), body)
                with self.assertRaises(sectors.Unusable):
                    sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
                self.assertEqual(os.listdir(d), [])

    def test_duplicate_iwv_fields_refuse_verification_and_replay_even_with_a_matching_digest(self):
        iwv, nasdaq = records([("A", "Energy", "Equity")], [("B", "Energy")])
        for field in ("record", "sha256", "body", "session"):
            with self.subTest(field=field), tempfile.TemporaryDirectory() as d:
                record.write(d, nasdaq)
                path = record.write(d, iwv)
                # Leave the original value last so a decoder keeping it would see the original digest.
                key = json.dumps(field) + ":"
                with open(path) as f:
                    text = f.read()
                with open(path, "w") as f:
                    f.write(text.replace(key, key + " null, " + key, 1))
                self.assert_recording_refused(d, path, iwv["kind"])

    def test_sector_headers_require_a_source_url_and_the_writers_utc_spelling(self):
        pair = records([("A", "Energy", "Equity")], [("B", "Energy")])
        for rec, other in (pair, pair[::-1]):
            for field, value in (("url", "https://other.example/test"), ("url", rec["url"].replace("https:", "http:")),
                                 ("url", "https://[broken"), ("fetched_at", "2026-3-27T22:0:0Z")):
                with self.subTest(kind=rec["kind"], value=value), tempfile.TemporaryDirectory() as d:
                    record.write(d, other)
                    path = record.write(d, dict(rec, **{field: value}))
                    error = sectors.Backdated if field == "fetched_at" else sectors.RefusedRecording
                    self.assert_recording_refused(d, path, rec["kind"], error)

    def test_both_sources_are_recorded_for_the_session(self):
        get, opener = getter(iwv_csv(("AAPL", "Information Technology", "Equity")), screener(("SHOP", "Technology")))
        with tempfile.TemporaryDirectory() as d:
            paths = sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
            self.assertEqual(sorted(os.path.basename(p) for p in paths),
                             ["sectors-iwv_2026-03-27.json", "sectors-nasdaq_2026-03-27.json"])
            iwv = record.read(os.path.join(d, "sectors-iwv_2026-03-27.json"))
            self.assertEqual((iwv["source"], iwv["as_of"], iwv["fetched_at"]),
                             (sectors.IWV_SOURCE, "Mar 26, 2026", "2026-03-27T22:00:00Z"))
        self.assertEqual([r.full_url for r in opener.requests], [sectors.IWV_URL, sectors.NASDAQ_URL])
        self.assertIn("Mozilla", opener.requests[0].get_header("User-agent"))

    def test_the_iwv_file_is_asked_for_at_the_link_its_fund_page_offers(self):
        # The fund page's own Download link; the older .ajax address now
        # answers with the page itself (docs/manual/market-data.md, "Sector
        # labels").
        self.assertEqual(sectors.IWV_URL, "https://www.ishares.com/us/products/239714/"
                                          "ishares-russell-3000-etf/latest-holdings.csv")

    def test_nothing_is_written_when_either_source_fails(self):
        for queue in ((403, screener(("A", "Energy"))), (iwv_csv(("A", "Energy", "Equity")), "<html>no</html>")):
            get, _ = getter(*queue)
            with tempfile.TemporaryDirectory() as d, self.subTest(queue[0] if isinstance(queue[0], int) else "html"):
                with self.assertRaises(MarketDataError):
                    sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
                self.assertEqual(os.listdir(d), [])

    def test_a_rerun_fetches_only_the_missing_source(self):
        # IWV was recorded before the run stopped; its site is now down (403
        # if asked), and the missing Nasdaq file is still recorded.
        with tempfile.TemporaryDirectory() as d:
            iwv, _ = records([("A", "Energy", "Equity")], [])
            record.write(d, iwv)
            get, opener = getter(screener(("A", "Energy")), 403)
            paths = sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
            self.assertEqual([os.path.basename(p) for p in paths], ["sectors-nasdaq_2026-03-27.json"])
            self.assertEqual([r.full_url for r in opener.requests], [sectors.NASDAQ_URL])
            self.assertEqual(record.read(os.path.join(d, "sectors-iwv_2026-03-27.json")), iwv)

    def test_a_rerun_with_both_recorded_fetches_nothing(self):
        with tempfile.TemporaryDirectory() as d:
            for rec in records([("A", "Energy", "Equity")], [("A", "Energy")]):
                record.write(d, rec)
            get, opener = getter()
            self.assertEqual(sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW), [])
            self.assertEqual(opener.requests, [])

    def test_sector_verification_requires_identity_and_source_layout_even_with_valid_digest(self):
        iwv, nasdaq = records([("A", "Energy", "Equity")], [("A", "Energy")])
        for rec in (iwv, nasdaq):
            wrong = [None, {}, dict(rec, kind="grouped"), dict(rec, source="massive"),
                     dict(rec, session="2026-03-26"), dict(rec, url=None), dict(rec, fetched_at=""),
                     dict(rec, fetched_at="2026-03-27T12:00:00Z")]
            if rec is iwv:
                wrong.extend([dict(rec, body=None), dict(rec, body=""), dict(rec, body="not a CSV"),
                              dict(rec, as_of=[])])
            else:
                wrong.extend(dict(rec, rows=rows) for rows in (
                    [], [None], [{"symbol": "A"}], [{"symbol": "", "sector": "Energy"}],
                    [{"symbol": "A", "sector": 1}]))
            for bad in wrong:
                with tempfile.TemporaryDirectory() as d, self.subTest(kind=rec["kind"], bad=bad):
                    name = record.filename(rec)
                    path = os.path.join(d, name)
                    digest = hashlib.sha256(record.canonical(bad).encode()).hexdigest()
                    with open(path, "w") as f:
                        f.write(record.canonical({"record": bad, "sha256": digest}))
                    with self.assertRaisesRegex(sectors.RefusedRecording, name):
                        sectors.verify_recording(path, rec["kind"])

    def test_replay_refuses_misfiled_sector_headers(self):
        for rec in records([("A", "Energy", "Equity")], [("A", "Energy")]):
            name = record.filename(rec)
            for bad in (None, {}, dict(rec, source="massive"), dict(rec, session="2026-03-26")):
                with self.subTest(name=name, bad=bad), self.assertRaisesRegex(sectors.RefusedRecording, name):
                    sectors.latest("", rec["kind"], D(2026, 3, 27), paths=[name], read=lambda _: bad)

    def test_a_rerun_checks_the_screener_recording_a_row_at_a_time(self):
        # The screener recording is a list of rows: its rerun check never reads it whole. The iShares recording is
        # one text, which a check must hold whole anyway.
        with tempfile.TemporaryDirectory() as d:
            for rec in records([("A", "Energy", "Equity")], [("A", "Energy")]):
                record.write(d, rec)
            screener_path = os.path.join(d, "sectors-nasdaq_2026-03-27.json")
            get, _ = getter()
            with mock.patch.object(record, "read", wraps=record.read) as read, \
                    mock.patch.object(record, "stream_checked", wraps=record.stream_checked) as stream:
                sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
            self.assertNotIn(mock.call(screener_path), read.call_args_list)
            stream.assert_called_once_with(screener_path, mock.ANY, key="rows", file=mock.ANY)
            self.assertEqual(stream.call_args.args[1]["source"], sectors.NASDAQ_SOURCE)

    def test_a_corrupt_recording_found_on_a_rerun_is_refused_with_nothing_fetched_or_written(self):
        for kind in ("sectors-iwv", "sectors-nasdaq"):
            with tempfile.TemporaryDirectory() as d, self.subTest(kind):
                for rec in records([("A", "Energy", "Equity")], [("A", "Energy")]):
                    record.write(d, rec)
                path = os.path.join(d, kind + "_2026-03-27.json")
                with open(path) as f:
                    text = f.read()
                with open(path, "w") as f:
                    f.write(text.replace("Energy", "Utilities", 1))
                before = sorted(os.listdir(d))
                get, opener = getter()
                with self.assertRaises(record.Corrupt):
                    sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
                self.assertEqual(opener.requests, [])
                self.assertEqual(sorted(os.listdir(d)), before)

    def test_a_past_session_is_refused_before_any_fetch(self):
        # Live files describe today, so they are never saved under an earlier session.
        get, opener = getter(iwv_csv(("A", "Energy", "Equity")), screener(("A", "Energy")))
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(sectors.Backdated):
                sectors.record_sectors(d, D(2026, 3, 26), get=get, now=NOW)
            self.assertEqual((os.listdir(d), opener.requests), ([], []))

    def test_each_recording_is_stamped_when_its_retrieval_completed(self):
        # Inside 2026-03-27's window (its close to 2026-03-30's close), each
        # fetch time is the moment its own download finished.
        clock = [dt.datetime(2026, 3, 27, 22, 0, tzinfo=dt.timezone.utc)]
        get = advancing(clock, dt.timedelta(minutes=3), iwv_csv(("A", "Energy", "Equity")), screener(("A", "Energy")))
        with tempfile.TemporaryDirectory() as d:
            sectors.record_sectors(d, D(2026, 3, 27), get=get, now=lambda: clock[0])
            self.assertEqual([record.read(os.path.join(d, name))["fetched_at"] for name in
                              ("sectors-iwv_2026-03-27.json", "sectors-nasdaq_2026-03-27.json")],
                             ["2026-03-27T22:03:00Z", "2026-03-27T22:06:00Z"])

    def test_a_download_finishing_at_or_after_the_next_close_writes_nothing(self):
        # Started inside 2026-03-27's window, which ends at the next
        # session's close (20:00 UTC on 2026-03-30); a file that finished
        # at or after it may describe a later session, so neither recording
        # is kept. Both fetched: the iShares file finishes at 19:59, in the
        # window, the screener at 20:00, at its end. Only the screener missing: it
        # finishes at 20:00:30.
        for start, recorded, queue in (
                ((19, 58, 0), False, (iwv_csv(("A", "Energy", "Equity")), screener(("A", "Energy")))),
                ((19, 59, 30), True, (screener(("A", "Energy")),))):
            clock = [dt.datetime(2026, 3, 30, *start, tzinfo=dt.timezone.utc)]
            get = advancing(clock, dt.timedelta(minutes=1), *queue)
            with tempfile.TemporaryDirectory() as d, self.subTest(iwv_recorded=recorded):
                if recorded:
                    record.write(d, records([("A", "Energy", "Equity")], [])[0])
                before = sorted(os.listdir(d))
                with self.assertRaisesRegex(sectors.Backdated,
                                            "no longer the latest session.*at or after the next session's close"):
                    sectors.record_sectors(d, D(2026, 3, 27), get=get, now=lambda: clock[0])
                self.assertEqual(sorted(os.listdir(d)), before)

    def test_a_session_not_yet_settled_or_not_a_trading_day_is_refused(self):
        get, opener = getter()
        at_close = lambda: dt.datetime(2026, 3, 27, 20, 30, tzinfo=dt.timezone.utc)   # noqa: E731
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(steps.NotSettled):
                sectors.record_sectors(d, D(2026, 3, 27), get=get, now=at_close)
            with self.assertRaises(MarketDataError):
                sectors.record_sectors(d, D(2026, 3, 28), get=get, now=NOW)   # a Saturday
        self.assertEqual(opener.requests, [])

    def test_only_the_two_sources_hosts_are_fetched(self):
        with self.assertRaises(MarketDataError):
            sectors.http_get("https://example.com/x", opener=FakeOpener("x"))
        with self.assertRaises(MarketDataError):
            sectors.http_get("http://www.ishares.com/x", opener=FakeOpener("x"))

    def redirect(self, newurl):
        req = urllib.request.Request(sectors.IWV_URL)
        hop = sectors.HostOnlyRedirect(sectors._is_source, "redirect off the sector sources refused")
        return hop.redirect_request(req, io.BytesIO(b""), 302, "Found", {}, newurl)

    def test_a_redirect_off_the_two_sources_or_off_https_is_refused(self):
        for url in ("https://evil.example/x", "http://www.ishares.com/x", "https://www.ishares.com.evil.example/x",
                    "http://api.nasdaq.com/x"):
            with self.assertRaises(urllib.error.HTTPError, msg=url):
                self.redirect(url)

    def test_a_redirect_within_the_sources_is_followed(self):
        self.assertEqual(self.redirect("https://www.ishares.com/y.csv").full_url, "https://www.ishares.com/y.csv")

    def test_the_default_opener_checks_every_redirect_hop(self):
        self.assertTrue(any(isinstance(h, sectors.HostOnlyRedirect) for h in sectors.OPENER.handlers))
        self.assertFalse(any(type(h) is urllib.request.HTTPRedirectHandler for h in sectors.OPENER.handlers))
        self.assertEqual(sectors.http_get.__defaults__, (sectors.OPENER.open,))

    def test_a_refused_redirect_fails_the_fetch_and_writes_nothing(self):
        def refusing(req, timeout=None):
            raise urllib.error.HTTPError(req.full_url, 302, "redirect off the sector sources refused", {},
                                         io.BytesIO(b""))
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(MarketDataError):
                sectors.record_sectors(d, D(2026, 3, 27), get=lambda u: sectors.http_get(u, opener=refusing), now=NOW)
            self.assertEqual(os.listdir(d), [])

    def test_each_recording_names_the_url_actually_read(self):
        moved_iwv, moved_nasdaq = "https://www.ishares.com/moved.csv", "https://api.nasdaq.com/api/moved"
        get, _ = getter((iwv_csv(("A", "Energy", "Equity")), moved_iwv), (screener(("B", "Energy")), moved_nasdaq))
        with tempfile.TemporaryDirectory() as d:
            sectors.record_sectors(d, D(2026, 3, 27), get=get, now=NOW)
            self.assertEqual(record.read(os.path.join(d, "sectors-iwv_2026-03-27.json"))["url"], moved_iwv)
            self.assertEqual(record.read(os.path.join(d, "sectors-nasdaq_2026-03-27.json"))["url"], moved_nasdaq)

    def test_a_response_read_from_outside_the_sources_is_refused(self):
        with self.assertRaises(MarketDataError):
            sectors.http_get(sectors.IWV_URL, opener=FakeOpener(("x", "http://www.ishares.com/x")))


class LatestTest(unittest.TestCase):
    def test_latest_propagates_a_directory_read_error(self):
        with mock.patch("os.scandir", side_effect=OSError("sector scan failed")), self.assertRaisesRegex(
                OSError, "sector scan failed"):
            sectors.latest("data", "sectors-iwv", D(2026, 3, 27))

    def test_replay_refuses_duplicate_sector_dates_in_either_order(self):
        iwv, _ = records([("A", "Energy", "Equity")], [])
        name = record.filename(iwv)
        alias = "sectors-iwv_20260327.json"
        for paths in ([name, alias], [alias, name], [name, name]):
            with self.subTest(paths=paths), self.assertRaises(sectors.RefusedRecording):
                sectors.latest("", "sectors-iwv", D(2026, 3, 27), paths=paths, read=lambda _: iwv)

    def test_sector_recording_day_requires_the_complete_name(self):
        for name in (None, "", "sectors-iwv_.json", "sectors-iwv_2026-02-30.json",
                     "sectors-iwv_2026-03-27.part", "sectors-xxx_2026-03-27.json"):
            with self.subTest(name=name), self.assertRaisesRegex(sectors.RefusedRecording, "invalid sector recording name"):
                sectors.recording_day(name, "sectors-iwv")

    def test_the_latest_recording_on_or_before_the_session_within_the_age_limit(self):
        with tempfile.TemporaryDirectory() as d:
            for session in ("2026-03-20", "2026-03-25", "2026-03-30"):
                iwv, _ = records([("A", "Energy", "Equity")], [], session=session)
                record.write(d, iwv)
            self.assertEqual(sectors.latest(d, "sectors-iwv", D(2026, 3, 27))["session"], "2026-03-25")
            with self.assertRaises(steps.MissingData):
                sectors.latest(d, "sectors-iwv", D(2026, 3, 27), max_age_days=1)
            with self.assertRaises(steps.MissingData):
                sectors.latest(d, "sectors-iwv", D(2026, 3, 19))
            with self.assertRaises(steps.MissingData):
                sectors.latest(d, "sectors-nasdaq", D(2026, 3, 27))

    def test_a_recording_fetched_outside_its_sessions_window_is_refused(self):
        # A session's labels are valid only if fetched after its close
        # (20:00 UTC on 2026-03-25) and before the next session's close
        # (20:00 UTC on 2026-03-26).
        for fetched, ok in (("2026-03-25T20:00:00Z", True), ("2026-03-26T19:59:59Z", True),
                            ("2026-03-26T20:00:00Z", False), ("2026-03-27T22:00:00Z", False),
                            ("2026-03-25T19:59:59Z", False), ("x", False)):
            with tempfile.TemporaryDirectory() as d, self.subTest(fetched):
                iwv, _ = records([("A", "Energy", "Equity")], [], session="2026-03-25", fetched_at=fetched)
                record.write(d, iwv)
                if ok:
                    self.assertEqual(sectors.latest(d, "sectors-iwv", D(2026, 3, 27)), iwv)
                else:
                    with self.assertRaises(sectors.Backdated):
                        sectors.latest(d, "sectors-iwv", D(2026, 3, 27))


if __name__ == "__main__":
    unittest.main()
