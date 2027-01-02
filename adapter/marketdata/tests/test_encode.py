"""Tests for the envelope encoder: recordings in, engine inputs out.
Synthetic data only; no network."""
import datetime as dt
import hashlib
import io
import json
import os
import socket
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from marketdata import __main__ as cli
from marketdata import encode, history, nyse_calendar, record
from marketdata.tests.test_marketdata import midnight_ms
from marketdata.tests.test_sectors import iwv_csv, screener
from marketdata import sectors

D = dt.date
REPO = Path(__file__).resolve().parents[3]
FIRST, LAST = D(2026, 11, 23), D(2026, 11, 30)   # Thanksgiving week: 11-26 closed, 11-27 closes early
GROUPED_DAYS = [D(2026, 11, 23), D(2026, 11, 24), D(2026, 11, 25), D(2026, 11, 27)]
IDENTITY = encode.Identity(configuration_hash="hash-1", strategy_version="momentum/test", run_id="run-1")
REQUIRED, OPTIONAL = ["SPY", "IEF"], ["AAA", "BBB", "CCC", "DDD"]


def row(t, c, v=1000, spread=1.0):
    return {"T": t, "o": c, "h": c + spread, "l": c - spread / 2, "c": c, "v": v}


def bars_for(day):
    """BBB splits 2-for-1 on 11-25; CCC goes ex a 1.00 dividend on 11-27;
    DDD does not trade on 11-24; ETFX is not common stock."""
    bbb = 100.0 if day < D(2026, 11, 25) else 50.0
    ccc = 49.0 if day >= D(2026, 11, 27) else 50.0
    rows = [row("SPY", 600.0), row("IEF", 95.0, v=5000), row("AAA", 20.0 + day.day / 100), row("BBB", bbb, v=400),
            row("CCC", ccc), row("ETFX", 30.0)]
    if day != D(2026, 11, 24):
        rows.append(row("DDD", 7.5))
    return dated(day, rows)


def dated(day, bars):
    ms = midnight_ms(day)
    return [dict(bar, t=ms) for bar in bars]


def stamp(day):
    return "{}T23:30:00Z".format(day.isoformat())


def build(d, *, splits_windows=(("2026-11-01", "2026-11-27"), ("2026-11-20", "2026-11-30")),
          sector_session="2026-11-30"):
    for day in GROUPED_DAYS:
        record.write(d, {"kind": "grouped", "source": "massive", "session": day.isoformat(), "fetched_at": stamp(day),
                         "adjusted": False, "bars": bars_for(day)})
    tickers = [{"ticker": t, "type": "CS", "market": "stocks"} for t in ("AAA", "BBB", "CCC", "DDD", "ZZZ")]
    record.write(d, {"kind": "universe", "source": "massive", "session": LAST.isoformat(), "fetched_at": stamp(LAST),
                     "adjusted": False, "ticker_type": "CS", "bars": bars_for(LAST), "tickers": tickers})
    split = {"id": "S1", "ticker": "BBB", "execution_date": "2026-11-25", "split_from": 1, "split_to": 2}
    for a, b in splits_windows:
        record.write(d, {"kind": "splits", "source": "massive", "session": b, "from": a, "fetched_at": stamp(LAST),
                         "rows": [split]})
    record.write(d, {"kind": "dividends", "source": "massive", "session": "2026-11-30", "from": "2026-11-01",
                     "fetched_at": stamp(LAST),
                     "rows": [{"id": "V1", "ticker": "CCC", "ex_dividend_date": "2026-11-27", "currency": "USD", "cash_amount": 1.0}]})
    if sector_session:
        fetched = stamp(D.fromisoformat(sector_session))   # the evening of the labels' own session
        record.write(d, {"kind": "sectors-iwv", "source": sectors.IWV_SOURCE, "session": sector_session,
                         "fetched_at": fetched, "url": sectors.IWV_URL, "as_of": "Nov 27, 2026",
                         "body": iwv_csv(("AAA", "Information Technology", "Equity"), ("BBB", "Financials", "Equity"))})
        record.write(d, {"kind": "sectors-nasdaq", "source": sectors.NASDAQ_SOURCE, "session": sector_session,
                         "fetched_at": fetched, "url": sectors.NASDAQ_URL,
                         "rows": json.loads(screener(("CCC", "Energy"), ("AAA", "Finance")))["data"]["rows"]})


def run(d, **kw):
    args = dict(first=FIRST, last=LAST, identity=IDENTITY, required=REQUIRED, optional=OPTIONAL)
    args.update(kw)
    return encode.encode(d, **args)


def of(stream, type_, session=None):
    out = [e for e in stream if e["type"] == type_]
    if session:
        out = [e for e in out if e["event_time"].startswith(session)]
    return out


def bar_of(stream, ticker, session):
    return next(e["payload"] for e in of(stream, "market.bar.completed", session)
                if e["payload"]["instrument_id"] == ticker)


class StreamShapeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        build(self.tmp.name)
        self.stream = run(self.tmp.name)

    def tearDown(self):
        self.tmp.cleanup()

    def test_calendar_first_then_each_sessions_bars_universe_and_close(self):
        kinds = [(e["type"], e["event_time"][:10]) for e in self.stream]
        self.assertEqual(kinds[0][0], "market.session.calendar")
        sessions = ["2026-11-23", "2026-11-24", "2026-11-25", "2026-11-27", "2026-11-30"]
        closes = [e for e in self.stream if e["type"] == "market.session.closed"]
        self.assertEqual([e["event_time"][:10] for e in closes], sessions)
        for session in sessions:
            block = [t for t, s in kinds[1:] if s == session]
            self.assertEqual(block[-1], "market.session.closed")
            self.assertEqual(set(block[:-1]) - {"market.bar.completed", "market.universe.snapshot"}, set())
        self.assertEqual([e["payload"]["session"] for e in of(self.stream, "market.universe.snapshot")], ["2026-11-30"])

    def test_the_calendar_lists_every_session_and_one_past_the_last(self):
        cal = of(self.stream, "market.session.calendar")[0]["payload"]
        self.assertEqual(cal, {"source": "nyse-calendar", "sessions": [
            "2026-11-23", "2026-11-24", "2026-11-25", "2026-11-27", "2026-11-30", "2026-12-01"]})

    def test_each_session_closes_the_bars_it_carried(self):
        for close in of(self.stream, "market.session.closed"):
            day = close["event_time"][:10]
            ids = [e["payload"]["instrument_id"] for e in of(self.stream, "market.bar.completed", day)]
            self.assertEqual(close["payload"]["instrument_ids"], ids)
            self.assertEqual(ids, sorted(ids))
        self.assertEqual(of(self.stream, "market.session.closed", "2026-11-24")[0]["payload"]["instrument_ids"],
                         ["AAA", "BBB", "CCC", "IEF", "SPY"])   # DDD did not trade; ETFX not asked for

    def test_envelopes_carry_the_run_identity_contiguous_sequences_and_their_payload_hash(self):
        self.assertEqual([e["sequence"] for e in self.stream], list(range(2, 2 + len(self.stream))))
        self.assertEqual(len({e["id"] for e in self.stream}), len(self.stream))
        for e in self.stream:
            self.assertEqual((e["envelope_version"], e["source"], e["configuration_hash"], e["strategy_version"],
                              e["correlation_id"]), (1, "marketdata", "hash-1", "momentum/test", "run-1"))
            raw = json.dumps(e["payload"], separators=(",", ":"), allow_nan=False)
            self.assertEqual(e["payload_hash"], hashlib.sha256(raw.encode()).hexdigest())

    def test_bars_close_at_the_sessions_close_and_record_when_they_were_fetched(self):
        thu = of(self.stream, "market.bar.completed", "2026-11-23")[0]
        self.assertEqual((thu["event_time"], thu["payload"]["period_end"], thu["recorded_at"]),
                         ("2026-11-23T21:00:00Z", "2026-11-23T21:00:00Z", "2026-11-23T23:30:00Z"))
        early = bar_of(self.stream, "SPY", "2026-11-27")
        self.assertEqual(early["period_end"], "2026-11-27T18:00:00Z")   # 1 p.m. New York


class ViewsTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        build(self.tmp.name)
        self.stream = run(self.tmp.name)

    def tearDown(self):
        self.tmp.cleanup()

    def test_raw_is_the_recorded_bar(self):
        b = bar_of(self.stream, "BBB", "2026-11-25")
        self.assertEqual(b["raw"], {"view": "raw", "open": 50.0, "high": 51.0, "low": 49.5, "close": 50.0, "volume": 400.0})

    def test_a_split_is_neutralised_in_both_adjusted_views_from_the_base(self):
        before, after = bar_of(self.stream, "BBB", "2026-11-24"), bar_of(self.stream, "BBB", "2026-11-25")
        for view in ("split_adjusted", "adjusted"):
            self.assertEqual(before[view]["close"], 100.0)
            self.assertEqual(after[view]["close"], 100.0)
            self.assertEqual(after[view]["volume"], 200.0)   # in the base session's shares
        self.assertEqual((after["split_adjusted"]["view"], after["adjusted"]["view"]),
                         ("split-adjusted", "split-and-dividend-adjusted"))
        self.assertEqual(after["adjusted_base"], "2026-11-23")

    def test_a_dividend_moves_only_the_adjusted_view(self):
        before, after = bar_of(self.stream, "CCC", "2026-11-25"), bar_of(self.stream, "CCC", "2026-11-27")
        self.assertEqual(after["split_adjusted"]["close"], 49.0)
        self.assertAlmostEqual(after["adjusted"]["close"], 50.0, places=12)   # 49 x 50/49: no false return
        self.assertEqual(before["adjusted"]["close"], 50.0)
        self.assertEqual(after["adjusted"]["volume"], 1000.0)

    def test_an_overlapping_action_window_applies_a_split_once(self):
        self.assertEqual(bar_of(self.stream, "BBB", "2026-11-30")["adjusted"]["close"], 100.0)   # not 200

    def test_a_later_run_never_restates_an_earlier_bar(self):
        early = run(self.tmp.name, last=D(2026, 11, 24))
        for e in of(early, "market.bar.completed"):
            later = next(x for x in of(self.stream, "market.bar.completed") if x["id"] == e["id"])
            self.assertEqual(e["payload"], later["payload"])


class UniverseTest(unittest.TestCase):
    def rows_with_reference_types(self, *types):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            rec = record.read(os.path.join(d, "universe_2026-11-30.json"))
            rec["tickers"] = [{"ticker": "AAA", "type": kind} for kind in types]
            rows, _ = encode._universe_rows(d, LAST, rec, max_age_days=7, named=set())
            return rows

    def test_conflicting_reference_types_refuse_the_universe_in_either_order(self):
        for types in (("CS", "ETF"), ("ETF", "CS")):
            with self.subTest(types=types):
                with self.assertRaisesRegex(encode.Malformed, "AAA") as error:
                    self.rows_with_reference_types(*types)
                self.assertEqual(str(error.exception), "universe 2026-11-30 has conflicting reference types for AAA "
                                 "at reference rows 0 and 1 (expected one type per ticker)")

    def test_reference_diagnostics_identify_rows_without_vendor_values(self):
        url = "https://evil.example/x?apiKey=sk-SYNTHETIC"
        first = {"ticker": url, "type": "synthetic-first"}
        for rows, detail in (
                (url, ": expected a list of reference rows in tickers"),
                ([first, url], ": reference row 1 must be an object"),
                ([first, {"ticker": [url], "type": "CS"}], ": reference row 1 requires nonblank text for ticker"),
                ([first, {"ticker": " ", "type": url}], ": reference row 1 requires nonblank text for ticker"),
                ([first, {"ticker": url, "type": [url]}], ": reference row 1 requires nonblank text for type"),
                ([first, {"ticker": url, "type": " "}], ": reference row 1 requires nonblank text for type"),
                ([first, first, {"ticker": url, "type": "synthetic-second"}],
                 " has conflicting reference types for [nonstandard ticker] at reference rows 0 and 2 "
                 "(expected one type per ticker)")):
            with tempfile.TemporaryDirectory() as d:
                build(d)
                path = Path(d) / "universe_2026-11-30.json"
                rec = record.read(path)
                path.unlink()
                record.write(d, dict(rec, tickers=rows))
                expected = "universe 2026-11-30" + detail
                with self.subTest(check="verify", detail=detail):
                    self.assertEqual(encode.verify_recordings(d, LAST, LAST),
                                     (1, [str(path) + ": Malformed: " + expected]))
                for ranker in (None, mock.Mock()):
                    with self.subTest(compact=bool(ranker), detail=detail):
                        with self.assertRaises(encode.Malformed) as caught:
                            run(d, ranker=ranker)
                        self.assertEqual(str(caught.exception), expected)

    def test_repeated_universe_bar_uses_a_safe_ticker_label(self):
        url = "https://evil.example/x?apiKey=sk-SYNTHETIC"
        with tempfile.TemporaryDirectory() as d:
            build(d)
            rec = {"tickers": [{"ticker": url, "type": "CS"}], "bars": [row(url, 10), row(url, 11)]}
            with self.assertRaises(encode.Malformed) as caught:
                encode._universe_rows(d, LAST, rec, 7, set())
            self.assertEqual(str(caught.exception), "universe 2026-11-30 repeats [nonstandard ticker]")

    def test_conflicting_reference_types_refuse_the_whole_stream(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            path = os.path.join(d, "universe_2026-11-30.json")
            rec = record.read(path)
            os.remove(path)
            first = next(t for t in rec["tickers"] if t["ticker"] == "AAA")
            rec["tickers"].append(dict(first, type="ETF" if first["type"] != "ETF" else "CS"))
            record.write(d, rec)
            with self.assertRaisesRegex(encode.Malformed, "conflicting reference types for AAA"):
                run(d)

    def test_identical_reference_rows_count_once(self):
        rows = self.rows_with_reference_types("CS", "CS")
        self.assertEqual([(r["instrument_id"], r["type"]) for r in rows], [("AAA", "CS")])

    def test_rows_are_the_common_stocks_with_a_bar_unadjusted_with_their_sector_and_source(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            snap = of(run(d), "market.universe.snapshot")[0]
        self.assertEqual((snap["payload"]["session"], snap["payload"]["source"], snap["recorded_at"]),
                         ("2026-11-30", "massive", "2026-11-30T23:30:00Z"))
        self.assertEqual(snap["payload"]["rows"], [
            {"instrument_id": "AAA", "type": "CS", "close": 20.3, "volume": 1000.0, "sector": "Technology",
             "sector_source": sectors.IWV_SOURCE},
            {"instrument_id": "BBB", "type": "CS", "close": 50.0, "volume": 400.0, "sector": "Financial Services",
             "sector_source": sectors.IWV_SOURCE},
            {"instrument_id": "CCC", "type": "CS", "close": 49.0, "volume": 1000.0, "sector": "Energy",
             "sector_source": sectors.NASDAQ_SOURCE},
            {"instrument_id": "DDD", "type": "CS", "close": 7.5, "volume": 1000.0, "sector": "", "sector_source": ""},
        ])

    def test_universe_members_adds_every_listed_stock_with_a_bar_to_the_bars_written(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            path = os.path.join(d, "universe_2026-11-30.json")
            rec = record.read(path)
            os.remove(path)
            next(t for t in rec["tickers"] if t["ticker"] == "CCC")["type"] = "ETF"   # members are of any type
            record.write(d, rec)
            stream = run(d, optional=[], universe_members=True)
        ids = of(stream, "market.session.closed", "2026-11-30")[0]["payload"]["instrument_ids"]
        self.assertEqual(ids, ["AAA", "BBB", "CCC", "DDD", "IEF", "SPY"])


def unadjustable_ddd(d):
    """A DDD dividend ex 11-25, the session after the one DDD did not trade:
    no prior close, so DDD cannot be adjusted exactly from 11-25 on."""
    record.write(d, {"kind": "dividends", "source": "massive", "session": "2026-11-25", "from": "2026-11-20",
                     "fetched_at": stamp(LAST),
                     "rows": [{"id": "V2", "ticker": "DDD", "ex_dividend_date": "2026-11-25", "currency": "USD", "cash_amount": 0.1}]})


def rewrite(d, kind, day, ticker, **fields):
    """Rewrites ``ticker``'s bar in the ``kind`` recording of ``day``."""
    path = os.path.join(d, "{}_{}.json".format(kind, day))
    rec = record.read(path)
    os.remove(path)
    next(b for b in rec["bars"] if b["T"] == ticker).update(fields)
    record.write(d, rec)


def break_bar(d, day, ticker):
    """Rewrites ``ticker``'s bar on ``day`` with its high below its close."""
    rewrite(d, "grouped", day, ticker, h=1.0)


def sessions_with(stream, ticker):
    return [e["event_time"][:10] for e in of(stream, "market.session.closed")
            if ticker in e["payload"]["instrument_ids"]]


ALL_SESSIONS = ["2026-11-23", "2026-11-24", "2026-11-25", "2026-11-27", "2026-11-30"]


class UniverseMemberExclusionTest(unittest.TestCase):
    """A universe member with bad data is left out of one session (a bad
    bar: that session; an unadjustable action: the first session on or after
    its ex-date): no bar is written for it, its other bars are, and the
    session is named in ``excluded``; the other inputs are still written."""

    def encoded(self, spoil, **kw):
        excluded = {}
        with tempfile.TemporaryDirectory() as d:
            build(d)
            spoil(d)
            stream = run(d, **dict(dict(optional=[], universe_members=True, excluded=excluded), **kw))
        return stream, excluded

    def assertLeftOutOf(self, stream, ticker, day):
        bars = [e["payload"]["period_end"][:10] for e in of(stream, "market.bar.completed")
                if e["payload"]["instrument_id"] == ticker]
        self.assertEqual(bars, [s for s in ALL_SESSIONS if s != day and (ticker, s) != ("DDD", "2026-11-24")])
        self.assertEqual(sessions_with(stream, ticker), bars)
        self.assertNotIn(ticker, of(stream, "market.session.closed", day)[0]["payload"]["instrument_ids"])

    def test_a_member_that_cannot_be_adjusted_is_left_out_of_the_ex_date_only_and_named(self):
        stream, excluded = self.encoded(unadjustable_ddd)
        self.assertLeftOutOf(stream, "DDD", "2026-11-25")
        self.assertEqual(list(excluded), ["DDD"])
        [gone] = excluded["DDD"]
        self.assertEqual((gone.first, gone.last, gone.sessions), (D(2026, 11, 25), D(2026, 11, 25), 1))
        self.assertIn("no close on the session before ex-date 2026-11-25", gone.reason)

    def test_a_member_with_a_malformed_bar_is_left_out_of_that_session_only_and_named(self):
        stream, excluded = self.encoded(lambda d: break_bar(d, "2026-11-25", "AAA"))
        written = [s for s in ALL_SESSIONS if s != "2026-11-25"]
        self.assertEqual([e["payload"]["period_end"][:10] for e in of(stream, "market.bar.completed")
                          if e["payload"]["instrument_id"] == "AAA"], written)
        self.assertEqual(sessions_with(stream, "AAA"), written)
        [gone] = excluded["AAA"]
        self.assertEqual((gone.first, gone.last), (D(2026, 11, 25), D(2026, 11, 25)))
        self.assertEqual(gone.reason, "AAA bar on 2026-11-25: high below max(open, low, close)")

    def test_exclusion_names_each_failed_field_without_raw_bar_values(self):
        for changes, reason in (
                (dict(o=None, h=False, l=0, c="synthetic-secret", v=-1),
                 "open is not a positive finite number; high is not a positive finite number; "
                 "low is not a positive finite number; close is not a positive finite number; "
                 "volume is not a nonnegative finite number"),
                (dict(l=21), "low above min(open, close)")):
            with self.subTest(changes=changes):
                _, excluded = self.encoded(lambda d: rewrite(d, "grouped", "2026-11-25", "AAA", **changes))
                self.assertEqual(excluded["AAA"][0].reason, "AAA bar on 2026-11-25: " + reason)

    def test_later_bad_data_never_changes_an_earlier_sessions_bars(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            clean = run(d, optional=[], universe_members=True)
            break_bar(d, "2026-11-25", "AAA")
            spoiled = run(d, optional=[], universe_members=True)
        for day in ("2026-11-23", "2026-11-24"):
            self.assertEqual(bar_of(spoiled, "AAA", day), bar_of(clean, "AAA", day))

    def test_a_member_action_with_no_readable_date_leaves_it_out_of_every_session(self):
        def undated(d):
            record.write(d, {"kind": "dividends", "source": "massive", "session": "2026-11-25", "from": "2026-11-20",
                             "fetched_at": stamp(LAST),
                             "rows": [{"id": "V3", "ticker": "DDD", "ex_dividend_date": "soon", "currency": "USD", "cash_amount": 0.1}]})
        stream, excluded = self.encoded(undated)
        self.assertEqual(sessions_with(stream, "DDD"), [])
        self.assertEqual([(g.first, g.last, g.sessions) for g in excluded["DDD"]], [(FIRST, LAST, 5)])
        self.assertEqual(excluded["DDD"][0].reason, "DDD ex_dividend_date is not an ISO date")

    def test_a_member_with_a_missing_or_negative_close_or_volume_in_the_universe_is_left_out_of_that_session(self):
        for field, value in (("c", None), ("c", -1.0), ("v", None), ("v", -5)):
            with self.subTest(field=field, value=value):
                stream, excluded = self.encoded(
                    lambda d: rewrite(d, "universe", LAST.isoformat(), "AAA", **{field: value}))
                self.assertLeftOutOf(stream, "AAA", "2026-11-30")
                rows = of(stream, "market.universe.snapshot")[0]["payload"]["rows"]
                self.assertEqual([r["instrument_id"] for r in rows], ["BBB", "CCC", "DDD"])
                [gone] = excluded["AAA"]
                self.assertEqual((gone.first, gone.last), (LAST, LAST))

    def test_a_universe_row_with_a_bad_close_is_left_out_without_universe_members(self):
        stream, excluded = self.encoded(lambda d: rewrite(d, "universe", LAST.isoformat(), "AAA", c=None),
                                        universe_members=False)
        rows = of(stream, "market.universe.snapshot")[0]["payload"]["rows"]
        self.assertEqual([r["instrument_id"] for r in rows], ["BBB", "CCC", "DDD"])
        self.assertEqual([(g.first, g.last) for g in excluded["AAA"]], [(LAST, LAST)])
        self.assertEqual(excluded["AAA"][0].reason, "AAA bar on 2026-11-30: close is not a positive finite number")

    def test_snapshot_skip_names_only_the_invalid_fields(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            rec = record.read(os.path.join(d, "universe_2026-11-30.json"))
            next(b for b in rec["bars"] if b["T"] == "AAA").update(c="synthetic-secret", v=False)
            _, skipped = encode._universe_rows(d, LAST, rec, 7, set())
            self.assertEqual(skipped["AAA"], "universe 2026-11-30 row AAA: close is not a nonnegative finite number; "
                             "volume is not a nonnegative finite number")

    def test_a_member_left_out_of_a_session_is_left_out_of_its_snapshot_whatever_bars_are_written(self):
        """A good row of a member left out of the session for bad data (here a
        high below the close) is left out of that session's snapshot too, in
        a stream with or without the members' bars: the snapshot records that
        the member was left out, so a momentum run configured for bars can
        require a bar for every member it ranks (ADR 0026 point 5)."""
        for universe_members in (True, False):
            with self.subTest(universe_members=universe_members):
                stream, excluded = self.encoded(lambda d: rewrite(d, "universe", LAST.isoformat(), "AAA", h=1.0),
                                                universe_members=universe_members)
                if universe_members:
                    self.assertLeftOutOf(stream, "AAA", "2026-11-30")
                self.assertEqual([(g.first, g.last) for g in excluded["AAA"]], [(LAST, LAST)])
                rows = of(stream, "market.universe.snapshot")[0]["payload"]["rows"]
                self.assertEqual([r["instrument_id"] for r in rows], ["BBB", "CCC", "DDD"])

    def test_a_required_or_named_optional_instrument_is_still_refused(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            break_bar(d, "2026-11-25", "SPY")
            with self.assertRaisesRegex(encode.Malformed, "SPY"):
                run(d, optional=[], universe_members=True)
        with tempfile.TemporaryDirectory() as d:
            build(d)
            unadjustable_ddd(d)
            with self.assertRaisesRegex(encode.Malformed, "DDD"):
                run(d, optional=["DDD"], universe_members=True)
        for field, value in (("c", None), ("v", -5)):
            with self.subTest(field=field), tempfile.TemporaryDirectory() as d:
                build(d)
                rewrite(d, "universe", LAST.isoformat(), "AAA", **{field: value})
                with self.assertRaisesRegex(encode.Malformed, "AAA"):
                    run(d, optional=["AAA"], universe_members=True)
                with self.assertRaisesRegex(encode.Malformed, "AAA"):
                    run(d, optional=["AAA"], universe_members=False)

    def test_the_cli_names_each_excluded_member_and_its_sessions(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            unadjustable_ddd(d)
            out = os.path.join(d, "stream.jsonl")
            with mock.patch("sys.stderr", new_callable=io.StringIO) as err:
                status = cli.main(["encode", "--out", d, "--first", "2026-11-23", "--asof", "2026-11-30",
                                   "--instruments", "SPY,IEF", "--universe-members",
                                   "--configuration-hash", "hash-1", "--strategy-version", "momentum/test",
                                   "--run-id", "run-1", "--stream", out])
            self.assertEqual(status, 0)
            self.assertIn("excluded DDD from 2026-11-25 to 2026-11-25 (1 sessions): ", err.getvalue())
            self.assertEqual([json.loads(line) for line in Path(out).read_text().splitlines()],
                             run(d, optional=[], universe_members=True))

    def test_the_stream_with_an_excluded_member_satisfies_the_go_validators(self):
        for spoil in (unadjustable_ddd, lambda d: break_bar(d, "2026-11-25", "AAA"),
                      lambda d: rewrite(d, "universe", LAST.isoformat(), "AAA", c=None)):
            stream, _ = self.encoded(spoil)
            with tempfile.TemporaryDirectory() as d:
                path = os.path.join(d, "stream.jsonl")
                encode.write_stream(path, stream)
                with open(path) as f:
                    check = subprocess.run(["go", "run", "./adapter/marketdata/tests/testdata/envelope_contract.go"],
                                           cwd=REPO, stdin=f, text=True, capture_output=True)
            self.assertEqual(check.returncode, 0, check.stderr)


def record_span(d, days, aaa, splits=(), dividends=()):
    """Records ``days`` with SPY, IEF and AAA closing at ``aaa(i)`` (a bar,
    or a close) on session i, the actions given, and the universe and
    sector recordings of the last session."""
    last = days[-1]
    for i, day in enumerate(days):
        a = aaa(i)
        bars = [row("SPY", 600.0), row("IEF", 95.0), a if isinstance(a, dict) else row("AAA", a, spread=0.01)]
        rec = {"source": "massive", "session": day.isoformat(), "fetched_at": stamp(day),
               "adjusted": False, "bars": dated(day, bars)}
        if day == last:
            rec.update(kind="universe", ticker_type="CS",
                       tickers=[{"ticker": "AAA", "type": "CS", "market": "stocks"}])
        else:
            rec.update(kind="grouped")
        record.write(d, rec)
    for kind, rows in (("splits", list(splits)), ("dividends", list(dividends))):
        record.write(d, {"kind": kind, "source": "massive", "session": last.isoformat(),
                         "from": days[0].isoformat(), "fetched_at": stamp(last), "rows": rows})
    for kind, source, url, body in (
            ("sectors-iwv", sectors.IWV_SOURCE, sectors.IWV_URL,
             {"as_of": "x", "body": iwv_csv(("AAA", "Information Technology", "Equity"))}),
            ("sectors-nasdaq", sectors.NASDAQ_SOURCE, sectors.NASDAQ_URL,
             {"rows": json.loads(screener(("AAA", "Technology")))["data"]["rows"]})):
        record.write(d, dict({"kind": kind, "source": source, "session": last.isoformat(),
                              "fetched_at": stamp(last), "url": url}, **body))


def span_sessions(n):
    return nyse_calendar.sessions(D(2025, 1, 2), D(2026, 12, 31))[:n]


class ExclusionWindowTest(unittest.TestCase):
    """Over spans longer than the 253-close window. A member with one bad bar
    is left out of that session only; the momentum rule's own window then
    keeps it out of every ranking that reaches the session (ADR 0026 point
    5). A member with a split or dividend that cannot be adjusted exactly
    has a price series that jumps at the ex-date, so it is left out of the
    first session on or after the ex-date only: that session is missing from
    every 253-close window that spans the jump, so no such window is
    complete."""

    def encoded(self, n, aaa, **actions):
        days = span_sessions(n)
        excluded = {}
        with tempfile.TemporaryDirectory() as d:
            record_span(d, days, aaa, **actions)
            stream = run(d, first=days[0], last=days[-1], optional=[], universe_members=True, excluded=excluded)
        return days, stream, excluded

    def test_adjustment_exclusions_do_not_echo_rejected_action_fields(self):
        day = span_sessions(3)[1].isoformat()
        bad = "https://evil.example/x?apiKey=sk-SYNTHETIC"
        for kind, fields, field in (
                ("dividends", dict(ex_dividend_date=day, currency="USD", cash_amount=bad), "cash_amount"),
                ("dividends", dict(ex_dividend_date=day, currency=bad, cash_amount=1), "currency"),
                ("splits", dict(execution_date=day, split_from=bad, split_to=2), "split_from"),
                ("splits", dict(execution_date=day, split_from=1, split_to=bad), "split_to")):
            with self.subTest(field=field):
                action = dict(fields, id="event", ticker="AAA")
                _, _, excluded = self.encoded(3, lambda i: 20.0, **{kind: [action]})
                [gone] = excluded["AAA"]
                self.assertNotIn(bad, gone.reason)
                for detail in ("AAA", day, field):
                    self.assertIn(detail, gone.reason)

    def test_a_member_with_one_bad_bar_is_left_out_of_that_session_only(self):
        def aaa(i):
            bar = row("AAA", 20.0)
            if i == 1:
                bar["h"] = 1.0   # high below close
            return bar
        days, stream, excluded = self.encoded(256, aaa)
        self.assertEqual([(g.first, g.last) for g in excluded["AAA"]], [(days[1], days[1])])
        iso = [day.isoformat() for day in days]
        self.assertEqual(sessions_with(stream, "AAA"), iso[:1] + iso[2:])

    def test_a_refused_dividend_keeps_that_sessions_close_for_the_next_sessions_dividend(self):
        days = span_sessions(256)
        dividends = [{"id": "V1", "ticker": "AAA", "ex_dividend_date": days[1].isoformat(), "currency": "USD", "cash_amount": 100.0},
                     {"id": "V2", "ticker": "AAA", "ex_dividend_date": days[2].isoformat(), "currency": "USD", "cash_amount": 0.5}]
        days, stream, excluded = self.encoded(256, lambda i: 20.0, dividends=dividends)
        [gone] = excluded["AAA"]
        self.assertEqual((gone.first, gone.last, gone.sessions), (days[1], days[1], 1))
        self.assertEqual(gone.reason, "AAA dividend on {} is not below the prior close".format(days[1]))
        iso = [day.isoformat() for day in days]
        self.assertEqual(sessions_with(stream, "AAA"), iso[:1] + iso[2:])

    def test_a_dropped_split_leaves_out_the_ex_date_only_with_exact_returns_on_each_side(self):
        n, x = 300, 3
        days = span_sessions(n)
        raw = [(20.0 + i / 100) / (2 if i >= x else 1) for i in range(n)]
        split = {"ticker": "AAA", "execution_date": days[x].isoformat(), "split_from": 1, "split_to": 2}
        days, stream, excluded = self.encoded(n, lambda i: raw[i],
                                              splits=[dict(split, id="S1"), dict(split, id="S2")])
        [gone] = excluded["AAA"]
        self.assertEqual((gone.first, gone.last, gone.sessions), (days[x], days[x], 1))
        self.assertIn("two splits", gone.reason)
        iso = [day.isoformat() for day in days]
        before, after = list(range(x)), list(range(x + 1, n))
        self.assertTrue(before and after)
        self.assertEqual(sessions_with(stream, "AAA"), [iso[i] for i in before + after])
        self.assertEqual([e for e in of(stream, "market.bar.completed", iso[x])
                          if e["payload"]["instrument_id"] == "AAA"], [])   # in every window spanning the jump
        closes = {i: bar_of(stream, "AAA", iso[i])["adjusted"]["close"] for i in before + after}
        for side in (before, after):
            for i in side[1:]:
                self.assertAlmostEqual(closes[i] / closes[side[0]], raw[i] / raw[side[0]], places=12)

    def test_a_bad_bar_before_an_ordinary_dividend_leaves_out_those_two_sessions_only(self):
        days = span_sessions(30)

        def aaa(i):
            bar = row("AAA", 20.0)
            if i == 9:
                bar["h"] = 1.0   # high below close: no prior close for the dividend
            return bar
        dividend = {"id": "V1", "ticker": "AAA", "ex_dividend_date": days[10].isoformat(), "currency": "USD", "cash_amount": 0.1}
        days, stream, excluded = self.encoded(30, aaa, dividends=[dividend])
        self.assertEqual([(g.first, g.last, g.sessions) for g in excluded["AAA"]],
                         [(days[9], days[9], 1), (days[10], days[10], 1)])
        iso = [day.isoformat() for day in days]
        self.assertEqual(sessions_with(stream, "AAA"), iso[:9] + iso[11:])

    def test_a_dropped_action_on_a_bad_bars_session_records_both_reasons_for_that_one_session(self):
        n, x = 30, 10
        days = span_sessions(n)

        def aaa(i):
            bar = row("AAA", 20.0 if i < x else 10.0)
            if i == x:
                bar["h"] = 1.0   # high below close
            return bar
        split = {"ticker": "AAA", "execution_date": days[x].isoformat(), "split_from": 1, "split_to": 2}
        days, stream, excluded = self.encoded(n, aaa, splits=[dict(split, id="S1"), dict(split, id="S2")])
        [gone] = excluded["AAA"]
        self.assertEqual((gone.first, gone.last, gone.sessions), (days[x], days[x], 1))
        self.assertIn("high below max(open, low, close)", gone.reason)
        self.assertIn("two splits", gone.reason)
        iso = [day.isoformat() for day in days]
        self.assertEqual(sessions_with(stream, "AAA"), iso[:x] + iso[x + 1:])


class BoostStreamTest(unittest.TestCase):
    """Boost reads one instrument's bars and the session closes, and refuses
    any other input type (targetweight.Handler.Apply), so its stream carries
    no calendar and no universe snapshot."""

    def test_a_boost_stream_carries_only_the_one_instruments_bars_and_the_closes(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)   # a universe is recorded for 11-30: it must not appear
            stream = run(d, required=["SPY"], optional=[], engine="boost")
        self.assertEqual([e["type"] for e in stream], ["market.bar.completed", "market.session.closed"] * 5)
        self.assertEqual({e["payload"]["instrument_id"] for e in of(stream, "market.bar.completed")}, {"SPY"})
        self.assertEqual([e["sequence"] for e in stream], list(range(2, 12)))

    def test_a_boost_stream_names_exactly_one_required_instrument(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            for kw in ({"required": ["SPY", "IEF"], "optional": []}, {"required": ["SPY"], "optional": ["AAA"]},
                       {"required": ["SPY"], "optional": [], "universe_members": True}):
                with self.subTest(kw), self.assertRaises(ValueError):
                    run(d, engine="boost", **kw)
            with self.assertRaises(ValueError):
                run(d, engine="turtle")

    def test_the_cli_writes_a_boost_stream(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            out = os.path.join(d, "boost.jsonl")
            status = cli.main(["encode", "--out", d, "--first", "2026-11-23", "--asof", "2026-11-30",
                               "--instruments", "SPY", "--engine", "boost", "--configuration-hash", "hash-1",
                               "--strategy-version", "momentum/test", "--run-id", "run-1", "--stream", out])
            self.assertEqual(status, 0)
            got = [json.loads(line) for line in Path(out).read_text().splitlines()]
            self.assertEqual(got, run(d, required=["SPY"], optional=[], engine="boost"))


class BoostRetractionTest(unittest.TestCase):
    """A session the exchange cancelled is no session to a Boost stream: with the retraction recorded the day is
    skipped and nothing is written for it, since Boost reads no calendar and no retraction (ADR 0026 point 5). A
    missing day with no retraction is still a gap."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = self.tmp.name
        build(self.dir)
        self.whole = self.boost()

    def tearDown(self):
        self.tmp.cleanup()

    def boost(self, **kw):
        return run(self.dir, required=["SPY"], optional=[], engine="boost", **kw)

    def remove_bars(self, day):
        for kind in ("grouped", "universe"):
            path = os.path.join(self.dir, "{}_{}.json".format(kind, day))
            if os.path.exists(path):
                os.remove(path)

    def retract(self, day):
        encode.record_retraction(self.dir, D.fromisoformat(day), "NYSE closed (synthetic)",
                                 recorded_at="2026-11-24T23:00:00Z")

    def without(self, *days):
        """The whole stream with the days' envelopes taken out and the rest numbered again."""
        kept = [e for e in self.whole if e["id"].rsplit(":", 1)[1] not in days]
        return [dict(e, sequence=n) for n, e in enumerate(kept, 2)]

    def test_a_retraction_records_its_time_in_utc_whatever_the_clocks_zone(self):
        new_york = dt.timezone(dt.timedelta(hours=-5))
        with tempfile.TemporaryDirectory() as d:
            path = encode.record_retraction(d, D(2026, 11, 25), "NYSE closed (synthetic)",
                                            now=lambda: dt.datetime(2026, 11, 24, 18, 0, 0, tzinfo=new_york))
            self.assertEqual(record.read(path)["fetched_at"], "2026-11-24T23:00:00Z")

    def test_a_retraction_time_the_reader_would_refuse_is_refused_before_it_is_written(self):
        # load_retractions takes only the canonical fetch time, and a
        # retraction is never overwritten, so a bad one is refused at write.
        for bad in ("2026-11-24T23:00:00z", "2026-11-24 23:00:00", "2026-11-24T23:0:00Z", "", False, 0):
            with self.subTest(bad=bad), tempfile.TemporaryDirectory() as d:
                with self.assertRaises(encode.Malformed):
                    encode.record_retraction(d, D(2026, 11, 25), "NYSE closed (synthetic)", recorded_at=bad)
                self.assertEqual(os.listdir(d), [])

    def test_a_retracted_day_is_skipped_with_nothing_written_for_it(self):
        # 11-24 lies between two sessions; 11-25 is before Thanksgiving, 11-27 the half-day after it, 11-30 the
        # Monday after the weekend and the stream's last day.
        for day in ("2026-11-24", "2026-11-25", "2026-11-27", "2026-11-30"):
            with self.subTest(day), tempfile.TemporaryDirectory() as self.dir:
                build(self.dir)
                self.remove_bars(day)
                self.retract(day)
                got = self.boost()
                self.assertEqual(got, self.without(day))
                self.assertEqual({e["type"] for e in got}, {"market.bar.completed", "market.session.closed"})
                self.assertEqual(got, self.boost(), "the same recordings give the same stream")

    def test_two_retracted_days_in_a_row_around_the_holiday_are_skipped(self):
        for day in ("2026-11-25", "2026-11-27"):
            self.remove_bars(day)
            self.retract(day)
        self.assertEqual(self.boost(), self.without("2026-11-25", "2026-11-27"))

    def test_a_retracted_first_day_after_the_base_is_skipped(self):
        self.remove_bars("2026-11-24")
        self.retract("2026-11-24")
        got = self.boost(first=D(2026, 11, 24), base=FIRST)
        self.assertEqual(got, self.without("2026-11-23", "2026-11-24"))

    def test_a_retracted_base_or_a_span_of_only_retracted_days_is_refused(self):
        self.remove_bars("2026-11-23")
        self.retract("2026-11-23")
        with self.assertRaisesRegex(encode.Malformed, "base 2026-11-23 is not a loaded session"):
            self.boost()
        self.remove_bars("2026-11-30")
        self.retract("2026-11-30")
        with self.assertRaisesRegex(encode.MissingData, "no session in"):
            self.boost(first=LAST, base=D(2026, 11, 24))

    def test_a_retracted_day_with_bars_recorded_is_refused_as_momentums_is(self):
        for day, kind in (("2026-11-27", "grouped"), ("2026-11-30", "universe")):
            with self.subTest(day), tempfile.TemporaryDirectory() as self.dir:
                build(self.dir)
                self.retract(day)
                for stream in (self.boost, lambda: run(self.dir)):
                    with self.assertRaisesRegex(encode.Conflict, "{} is retracted, but its {} bars".format(day, kind)):
                        stream()

    def test_a_missing_day_without_its_own_retraction_is_still_a_gap(self):
        self.remove_bars("2026-11-25")
        with self.assertRaisesRegex(encode.Gap, "2026-11-25"):
            self.boost()
        # Another day's retraction excuses that day alone.
        self.remove_bars("2026-11-27")
        self.retract("2026-11-27")
        with self.assertRaisesRegex(encode.Gap, "2026-11-25"):
            self.boost()

    def test_a_retraction_outside_the_span_changes_no_byte(self):
        self.retract("2026-12-01")
        self.retract("2026-11-20")
        self.assertEqual(self.boost(), self.whole)

    def test_a_retraction_recording_that_cannot_be_read_as_one_is_refused(self):
        record.write(self.dir, {"kind": "retraction", "source": encode.RETRACTION_SOURCE, "session": "2026-11-28",
                                "fetched_at": "2026-11-24T23:00:00Z", "reason": "a Saturday"})
        with self.assertRaises(encode.Malformed):
            self.boost()

    def test_a_dividend_dated_on_the_retracted_day_is_applied_at_the_next_session(self):
        self.remove_bars("2026-11-25")
        self.retract("2026-11-25")
        record.write(self.dir, {"kind": "dividends", "source": "massive", "session": "2026-11-30", "from": "2026-11-24",
                                "fetched_at": stamp(LAST),
                                "rows": [{"id": "V2", "ticker": "SPY", "ex_dividend_date": "2026-11-25",
                                          "currency": "USD", "cash_amount": 6.0}]})
        closes = [e["payload"]["adjusted"]["close"] for e in of(self.boost(), "market.bar.completed")]
        # P / (P - cash) with P the 600.00 close of 11-24, the last session before the cancelled day.
        after = 600.0 * (600.0 / 594.0)
        for got, want in zip(closes, (600.0, 600.0, after, after), strict=True):
            self.assertAlmostEqual(got, want, places=9)


class CalendarEndTest(unittest.TestCase):
    """Only a stream that writes a calendar reaches past its last session for it. Boost reads no calendar
    (BoostStreamTest), so a Boost stream ending at the last session the NYSE rules know is encoded, while a
    momentum stream, whose calendar must list a session past its last, is still refused there."""

    END = D(nyse_calendar.LAST_YEAR, 12, 31)

    def build_end(self, d):
        days = nyse_calendar.sessions(self.END - dt.timedelta(days=3), self.END)
        for day in days:
            record.write(d, {"kind": "grouped", "source": "massive", "session": day.isoformat(),
                             "fetched_at": stamp(day), "adjusted": False,
                             "bars": dated(day, [row("SPY", 600.0), row("IEF", 95.0)])})
        for kind in ("splits", "dividends"):
            record.write(d, {"kind": kind, "source": "massive", "session": self.END.isoformat(),
                             "from": days[0].isoformat(), "fetched_at": stamp(self.END), "rows": []})
        return days

    def test_a_boost_stream_ending_at_the_calendars_last_session_is_encoded(self):
        with tempfile.TemporaryDirectory() as d:
            days = self.build_end(d)
            stream = encode.encode(d, days[0], days[-1], IDENTITY, required=["SPY"], engine="boost")
        self.assertEqual([e["type"] for e in stream], ["market.bar.completed", "market.session.closed"] * len(days))

    def test_a_momentum_stream_ending_there_is_still_refused(self):
        with tempfile.TemporaryDirectory() as d:
            days = self.build_end(d)
            with self.assertRaises(nyse_calendar.OutOfRange):
                encode.encode(d, days[0], days[-1], IDENTITY, required=["SPY", "IEF"])


class LoadRetractionsTest(unittest.TestCase):
    """load_retractions refuses rather than reading a recordings folder it cannot list, a retraction file that
    is not a retraction recording, or two recordings of one session as fewer retractions (AGENTS.md rule 5;
    docs/manual/market-data.md, "A session the exchange cancels")."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = self.tmp.name

    def tearDown(self):
        self.tmp.cleanup()

    def retract(self, day):
        return encode.record_retraction(self.dir, day, "NYSE closed (synthetic)", recorded_at="2026-11-24T23:00:00Z")

    def test_a_folder_not_made_yet_has_no_retractions(self):
        self.assertEqual(encode.load_retractions(os.path.join(self.dir, "not-made-yet")), {})

    def test_a_folder_that_cannot_be_listed_is_refused(self):
        self.retract(D(2026, 11, 25))
        with mock.patch("marketdata.encode.os.scandir", side_effect=PermissionError(13, "Permission denied")):
            with self.assertRaisesRegex(encode.Malformed, "cannot be listed"):
                encode.load_retractions(self.dir)
        not_a_folder = os.path.join(self.dir, "a-file")
        Path(not_a_folder).write_text("")
        with self.assertRaisesRegex(encode.Malformed, "cannot be listed"):
            encode.load_retractions(not_a_folder)

    def test_a_retraction_file_of_another_kind_or_source_is_refused(self):
        for field, value in (("kind", "grouped"), ("source", "massive")):
            with self.subTest(field), tempfile.TemporaryDirectory() as self.dir:
                rec = {"kind": "retraction", "source": encode.RETRACTION_SOURCE, "session": "2026-11-25",
                       "fetched_at": "2026-11-24T23:00:00Z", "reason": "NYSE closed (synthetic)", field: value}
                if rec["kind"] == "grouped":
                    rec["bars"] = []
                path = record.write(self.dir, rec)
                os.rename(path, os.path.join(self.dir, "retraction_2026-11-25.json"))
                with self.assertRaisesRegex(encode.Malformed, "retraction_2026-11-25.json is not a retraction "
                                                              "recording") as caught:
                    encode.load_retractions(self.dir)
                self.assertNotIn(value, str(caught.exception).replace(self.dir, ""))

    def test_a_retraction_file_whose_record_is_not_an_object_is_refused(self):
        for value in (["retraction"], "retraction", 7, None):
            with self.subTest(value=value):
                text = record.canonical(value)
                doc = {"sha256": hashlib.sha256(text.encode()).hexdigest(), "record": value}
                Path(self.dir, "retraction_2026-11-25.json").write_text(json.dumps(doc))
                with self.assertRaisesRegex(encode.Malformed, "retraction_2026-11-25.json is not a retraction "
                                                              "recording"):
                    encode.load_retractions(self.dir)

    def test_two_recordings_of_one_session_are_refused(self):
        path = self.retract(D(2026, 11, 25))
        Path(self.dir, "retraction_copy.json").write_bytes(Path(path).read_bytes())
        with self.assertRaisesRegex(encode.Conflict, "retraction_2026-11-25.json and retraction_copy.json"):
            encode.load_retractions(self.dir)

    def test_each_recorded_retraction_is_read_by_its_session(self):
        self.retract(D(2026, 11, 25))
        self.retract(D(2026, 11, 27))
        self.assertEqual(sorted(encode.load_retractions(self.dir)), [D(2026, 11, 25), D(2026, 11, 27)])


class FailClosedTest(unittest.TestCase):
    def assertRefused(self, error, **build_kw):
        with tempfile.TemporaryDirectory() as d:
            build(d, **build_kw)
            with self.assertRaises(error):
                run(d)

    def test_a_trading_day_with_no_recording_is_a_gap(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            os.remove(os.path.join(d, "grouped_2026-11-24.json"))
            with self.assertRaises(encode.Gap):
                run(d)

    def test_a_required_instrument_without_a_bar_writes_nothing(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            with self.assertRaisesRegex(encode.MissingData, "NOPE"):
                run(d, required=["SPY", "NOPE"])

    def test_actions_that_do_not_cover_the_sessions_are_refused(self):
        self.assertRefused(encode.MissingData, splits_windows=(("2026-11-01", "2026-11-25"),))

    def test_actions_are_read_through_the_history_reader(self):
        # One reader of the action recordings (history.load_actions), so its
        # per-id dedup and coverage rules apply to the encoder too.
        with tempfile.TemporaryDirectory() as d:
            build(d)
            with mock.patch.object(history, "load_actions", wraps=history.load_actions) as reader:
                run(d)
        self.assertEqual(sorted(c.args for c in reader.call_args_list),
                         [(d, "dividends", FIRST + dt.timedelta(days=1), LAST, set(REQUIRED) | set(OPTIONAL)),
                          (d, "splits", FIRST + dt.timedelta(days=1), LAST, set(REQUIRED) | set(OPTIONAL))])

    def test_conflicting_copies_of_one_action_are_refused(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            record.write(d, {"kind": "splits", "source": "massive", "session": "2026-11-30", "from": "2026-11-25",
                             "fetched_at": stamp(LAST), "rows": [{"id": "S1", "ticker": "BBB",
                                                                  "execution_date": "2026-11-25",
                                                                  "split_from": 1, "split_to": 3}]})
            with self.assertRaisesRegex(encode.Conflict, "S1"):
                run(d)

    def test_a_universe_without_recent_sector_recordings_is_refused(self):
        self.assertRefused(encode.MissingData, sector_session=None)
        self.assertRefused(encode.MissingData, sector_session="2026-11-02")

    def test_a_malformed_bar_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            path = os.path.join(d, "grouped_2026-11-25.json")
            rec = record.read(path)
            os.remove(path)
            rec["bars"][0]["h"] = 1.0   # SPY's high below its close
            record.write(d, rec)
            with self.assertRaisesRegex(encode.Malformed, "SPY"):
                run(d)

    def test_two_recordings_of_one_session_that_disagree_are_refused(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            record.write(d, {"kind": "grouped", "source": "massive", "session": "2026-11-30",
                             "fetched_at": stamp(LAST), "adjusted": False, "bars": bars_for(LAST)[:-1]})
            with self.assertRaises(encode.Conflict):
                run(d)

    def test_a_base_after_the_first_session_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            with self.assertRaises(ValueError):
                run(d, base=D(2026, 11, 24))


class ReplayTest(unittest.TestCase):
    def test_two_runs_write_byte_identical_streams_without_touching_the_network(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            with mock.patch.object(socket, "socket", side_effect=AssertionError("network used")), \
                    mock.patch("urllib.request.urlopen", side_effect=AssertionError("network used")):
                one, two = os.path.join(d, "one.jsonl"), os.path.join(d, "two.jsonl")
                encode.write_stream(one, run(d))
                encode.write_stream(two, run(d))
            self.assertEqual(Path(one).read_bytes(), Path(two).read_bytes())
            with self.assertRaises(FileExistsError):
                encode.write_stream(one, run(d))

    def test_a_failed_write_leaves_no_file_and_a_retry_succeeds(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            stream, path = run(d), os.path.join(d, "stream.jsonl")
            with self.assertRaises(ValueError):   # NaN is refused after the earlier lines were written
                encode.write_stream(path, stream + [{"bad": float("nan")}])
            self.assertEqual(sorted(f for f in os.listdir(d) if f.endswith((".jsonl", ".part"))), [])
            encode.write_stream(path, stream)
            self.assertEqual([json.loads(line) for line in Path(path).read_text().splitlines()], stream)

    def test_the_cli_encodes_without_a_key(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            out = os.path.join(d, "stream.jsonl")
            with mock.patch.dict(os.environ, {}, clear=True), \
                    mock.patch("marketdata.massive.load_key", side_effect=AssertionError("key loaded")), \
                    mock.patch("urllib.request.urlopen", side_effect=AssertionError("network used")):
                status = cli.main(["encode", "--out", d, "--first", "2026-11-23", "--asof", "2026-11-30",
                                   "--instruments", "SPY,IEF", "--optional", "AAA,BBB,CCC,DDD",
                                   "--configuration-hash", "hash-1", "--strategy-version", "momentum/test",
                                   "--run-id", "run-1", "--stream", out])
            self.assertEqual(status, 0)
            lines = Path(out).read_text().splitlines()
            self.assertEqual([json.loads(line) for line in lines], run(d))


    def test_the_sectors_command_needs_no_massive_key(self):
        with tempfile.TemporaryDirectory() as d, \
                mock.patch("marketdata.massive.load_key", side_effect=AssertionError("key loaded")), \
                mock.patch("marketdata.sectors.record_sectors", return_value=["p"]) as rec:
            self.assertEqual(cli.main(["sectors", "--out", d, "--asof", "2026-11-30"]), 0)
            rec.assert_called_once_with(d, D(2026, 11, 30), settle=dt.timedelta(minutes=60))

    def test_the_sectors_command_names_the_installed_file_when_its_temporary_file_stays(self):
        installed = record.NotCleanedUp("/data\ncopy/sectors-iwv_2026-11-27.json", "/data\ncopy/tmp1.part",
                                        OSError(13, "permission\ndenied"))
        with tempfile.TemporaryDirectory() as d, \
                mock.patch("marketdata.sectors.record_sectors", side_effect=installed), \
                mock.patch("sys.stderr", new_callable=io.StringIO) as err:
            self.assertEqual(cli.main(["sectors", "--out", d, "--asof", "2026-11-29", "--settle-minutes", "5"]), 1)
        line = err.getvalue()
        self.assertEqual(len(line.splitlines()), 1, line)
        self.assertTrue(line.startswith("marketdata failed: NotCleanedUp: keep the recording, "
                                        "do not record or re-fetch it again"), line)
        self.assertIn(r"/data\ncopy/sectors-iwv_2026-11-27.json is recorded and its directory synced", line)
        self.assertIn(r"/data\ncopy/tmp1.part failed: permission\ndenied", line)

    def test_the_sectors_command_records_the_last_trading_day_on_or_before_asof(self):
        with tempfile.TemporaryDirectory() as d, \
                mock.patch("marketdata.sectors.record_sectors", return_value=["p"]) as rec:
            self.assertEqual(cli.main(["sectors", "--out", d, "--asof", "2026-11-29", "--settle-minutes", "5"]), 0)
            rec.assert_called_once_with(d, D(2026, 11, 27), settle=dt.timedelta(minutes=5))   # Sunday -> Friday


class WriteStreamDurableTest(unittest.TestCase):
    """ADR 0018: once the stream is linked, its folder is synced even when removing the temporary file fails."""

    def test_a_failed_temporary_removal_after_the_link_still_syncs_and_names_the_installed_stream(self):
        with tempfile.TemporaryDirectory() as d:
            path, removal = os.path.join(d, "stream.jsonl"), OSError(13, "EACCES")
            with mock.patch.object(encode.os, "remove", side_effect=removal), \
                    mock.patch.object(record, "_sync_dir") as sync:
                with self.assertRaises(record.NotCleanedUp) as cm:
                    encode.write_stream(path, [{"n": 1}])
            self.assertEqual(cm.exception.path, path)
            self.assertIs(cm.exception.__cause__, removal)
            self.assertIn(path + " is recorded and its directory synced", str(cm.exception))
            self.assertEqual([c.args[0] for c in sync.call_args_list], [d])
            self.assertEqual(Path(path).read_text(), '{"n":1}\n')

    def test_a_failed_temporary_removal_and_a_failed_sync_say_the_stream_is_installed(self):
        with tempfile.TemporaryDirectory() as d:
            path, removal = os.path.join(d, "stream.jsonl"), OSError(13, "EACCES")
            with mock.patch.object(encode.os, "remove", side_effect=removal), \
                    mock.patch.object(record, "_sync_dir", side_effect=OSError(5, "EIO")):
                with self.assertRaises(record.NotDurable) as cm:
                    encode.write_stream(path, [{"n": 1}])
            self.assertEqual(cm.exception.path, path)
            self.assertIs(cm.exception.__cause__, removal)

    def test_a_failed_temporary_removal_never_hides_why_the_file_was_refused(self):
        refused = ValueError("refused by its check")

        def check(_):
            raise refused

        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "stream.jsonl")
            with mock.patch.object(encode.os, "remove", side_effect=OSError(13, "EACCES")):
                with self.assertRaises(ValueError) as cm:
                    encode.write_stream(path, [{"n": 1}], check=check)
            self.assertIs(cm.exception, refused)
            self.assertFalse(os.path.exists(path))


class GoContractTest(unittest.TestCase):
    """The stream decodes and validates against internal/event's contracts."""

    def check(self, path):
        with open(path) as f:
            return subprocess.run(["go", "run", "./adapter/marketdata/tests/testdata/envelope_contract.go"],
                                  cwd=REPO, stdin=f, text=True, capture_output=True)

    def test_the_encoded_stream_satisfies_the_go_validators(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            path = os.path.join(d, "stream.jsonl")
            encode.write_stream(path, run(d, universe_members=True))
            result = self.check(path)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn("envelopes valid", result.stdout)

    def test_a_boost_stream_satisfies_the_go_validators(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            path = os.path.join(d, "boost.jsonl")
            encode.write_stream(path, run(d, required=["SPY"], optional=[], engine="boost"))
            result = self.check(path)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_a_boost_stream_that_skips_a_retracted_day_satisfies_the_go_validators(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            os.remove(os.path.join(d, "grouped_2026-11-25.json"))
            encode.record_retraction(d, D(2026, 11, 25), "NYSE closed (synthetic)", recorded_at="2026-11-24T23:00:00Z")
            path = os.path.join(d, "boost.jsonl")
            encode.write_stream(path, run(d, required=["SPY"], optional=[], engine="boost"))
            result = self.check(path)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_the_checker_refuses_a_stream_go_would_refuse(self):
        with tempfile.TemporaryDirectory() as d:
            build(d)
            stream = run(d)
            bad = next(e for e in stream if e["type"] == "market.bar.completed")
            bad["payload"]["adjusted_base"] = "2027-01-01"   # after the bar's session
            raw = json.dumps(bad["payload"], separators=(",", ":"))
            bad["payload_hash"] = hashlib.sha256(raw.encode()).hexdigest()
            path = os.path.join(d, "stream.jsonl")
            encode.write_stream(path, stream)
            result = self.check(path)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("adjusted base", result.stderr)


if __name__ == "__main__":
    unittest.main()
