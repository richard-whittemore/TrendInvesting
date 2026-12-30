"""Memory budget of the data job: a recorded session holds every instrument
Massive returns (thousands), but Boost's stream needs only its configured
instrument, so a warm-up or a daily firing keeps one recording in memory at a
time and the configured instrument's bars from the rest. The momentum stream
ranks every instrument, so it reads one session at a time and keeps the
ranked names' windows of closes (MomentumMemoryBudgetTest). Synthetic data
only; no network."""
import datetime as dt
import json
import os
import subprocess
import tempfile
import tracemalloc
import unittest
from pathlib import Path
from unittest import mock

from marketdata import __main__ as cli
from marketdata import encode, history, massive, nyse_calendar, record, sectors
from marketdata.tests.test_marketdata import NOW, make_client, midnight_ms
from marketdata.tests.test_sectors import iwv_csv, screener
from marketdata.tests.test_tidata import BASE, Job, after_settle, spy

REPO = Path(__file__).resolve().parents[3]

SESSIONS = 60        # sessions recorded
INSTRUMENTS = 3000   # instruments in each recorded session (the real day holds ~10,000)
# A parsed recording of 3,000 instruments is about 2 MB, so the whole history
# held at once is ~120 MB. One recording at a time plus the configured
# instrument's history fits well inside this budget (bytes, tracemalloc peak).
BUDGET = 16 * 1024 * 1024
PAIRED_BUDGET = 16 * 1024 * 1024


def record_history(data, days, instruments=INSTRUMENTS, kinds=("grouped",)):
    for day in days:
        ms = midnight_ms(day)
        bars = [spy(day)] + [{"T": "X{:05d}".format(n), "o": 10.0 + n, "h": 11.0 + n, "l": 9.0 + n,
                              "c": 10.5 + n, "v": 1000 + n, "vw": 10.4 + n, "n": 50, "t": ms}
                             for n in range(instruments)]
        for kind in kinds:
            record.write(str(data), {"kind": kind, "source": "synthetic", "session": day.isoformat(),
                                     "fetched_at": "2026-01-01T00:00:00Z", "adjusted": False, "bars": bars})


def peak_of(job, now, *extra):
    tracemalloc.start()
    try:
        tracemalloc.reset_peak()
        status, _, err = job.main(now, *extra)
        peak = tracemalloc.get_traced_memory()[1]
    finally:
        tracemalloc.stop()
    return status, err, peak


class MemoryBudgetTest(unittest.TestCase):
    def setUp(self):
        self.days = nyse_calendar.sessions(BASE, nyse_calendar.sessions_after(BASE, SESSIONS - 1)[-1])

    def test_the_warm_up_stays_inside_the_budget(self):
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            record_history(job.data, self.days)
            status, err, peak = peak_of(job, after_settle(self.days[-2]), "--backfill-from", BASE.isoformat())
            self.assertEqual(status, 0, err)
            self.assertLess(peak, BUDGET, "warm-up peak {:.1f} MB".format(peak / 1e6))

    def test_the_daily_firing_stays_inside_the_budget(self):
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            record_history(job.data, self.days)
            self.assertEqual(job.main(after_settle(self.days[-2]), "--backfill-from", BASE.isoformat())[0], 0)
            status, err, peak = peak_of(job, after_settle(self.days[-1]))
            self.assertEqual(status, 0, err)
            self.assertLess(peak, BUDGET, "daily peak {:.1f} MB".format(peak / 1e6))
            self.assertTrue((job.stream_dir() / "boost-{}.jsonl".format(self.days[-1])).exists())

    def test_a_day_with_both_recordings_stays_inside_the_budget(self):
        # Two recordings of one day are held together for the agreement check,
        # so the peak is two days' recordings plus the kept bars, not more.
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            record_history(job.data, self.days, kinds=("grouped", "universe"))
            status, err, peak = peak_of(job, after_settle(self.days[-2]), "--backfill-from", BASE.isoformat())
            self.assertEqual(status, 0, err)
            print("paired-recording peak {:.2f} MB".format(peak / 1e6))
            self.assertLess(peak, PAIRED_BUDGET, "paired warm-up peak {:.1f} MB".format(peak / 1e6))

    def test_the_other_instruments_change_no_byte_of_the_stream(self):
        days = self.days[:12]
        streams = []
        for instruments in (INSTRUMENTS, 0):
            with tempfile.TemporaryDirectory() as d:
                job = Job(d)
                record_history(job.data, days, instruments)
                self.assertEqual(job.main(after_settle(days[-1]), "--backfill-from", BASE.isoformat())[0], 0)
                streams.append((job.stream_dir() / "boost-{}.jsonl".format(days[-1])).read_bytes())
        self.assertEqual(streams[0], streams[1])


# The momentum stream (the compact universe input, encode with a ranker) over
# recordings shaped like the real ones: thousands of instruments in every
# session, two years of sessions, each with its universe recording, quarterly
# dividends and a few splits. The rule ranks the whole market each session
# (dollar volume, top 500) and keeps 260 sessions of closes per ranked name
# (ADR 0026 points 1 and 5), so the data job cannot keep only some
# instruments, but it never needs every instrument of every session at once
# (docs/live-trading/lessons-2026-10.md L1: loading them all killed the 2 GB
# server). Synthetic tickers and prices only.
MOMENTUM_INSTRUMENTS = 2000   # listed stocks in each session (the real day lists ~5,000)
RANKED = 500                  # the configured universe size
WINDOW = 260                  # closes kept per ranked name (the Go ranker's window)
# Two years (502 sessions) when TI_MOMENTUM_MEMORY_FULL=1, as make check sets it (Makefile, marketdata-full-test);
# otherwise fourteen months (291 sessions), still longer than the window, so
# the ordinary unit run checks the same bound in about half the time.
FULL = os.environ.get("TI_MOMENTUM_MEMORY_FULL") == "1"
MOMENTUM_BASE = dt.date(2025, 1, 2) if FULL else dt.date(2025, 11, 3)
MOMENTUM_LAST = dt.date(2026, 12, 31)
NAMED = ("IEF", "SHY", "SPY")
# The stated budget (tracemalloc peak in bytes, the measure the Boost tests
# use; docs/manual/market-data.md states it): one session's recordings and
# snapshot, the closes of the names ranked at the decisions whose windows
# cover the session (about RANKED x WINDOW floats, more where the ranked set
# churns), small per-ticker figures, and the span's split and dividend rows.
# It does not grow with the history beyond those rows. One budget holds at
# the real market's size: this 2,000-name fixture peaks at ~13 MB and a
# one-off run on 10,000 names measured ~43 MB (FIXTURE_PEAK_MB, REAL_PEAK_MB),
# both under it. Every instrument of every session held at once, as before,
# peaked at ~2.3 GB here.
MOMENTUM_BUDGET = 64 * 1024 * 1024
# Measured peaks (tracemalloc, MB): this fixture over two years, and the same
# two years at the real market's 10,000 instruments (measured once, by hand).
FIXTURE_PEAK_MB, REAL_PEAK_MB = 13.2, 43.2
# The fixture's own ceiling: MOMENTUM_BUDGET scaled by the fixture's share of
# the real peak, in whole MiB rounded down (19 MiB). A regression that grows
# the peak in proportion past MOMENTUM_BUDGET at the real size (about 1.5x)
# grows the fixture past this first, so it fails here.
FIXTURE_BUDGET = int(MOMENTUM_BUDGET * FIXTURE_PEAK_MB / REAL_PEAK_MB) // (1024 * 1024) * 1024 * 1024


def momentum_bar(ticker, n, i, ms):
    c = 20.0 + (n % 7) * 0.5 + (i % 30) * 0.01
    # Dollar volume falls with n, with a monthly wobble that churns the names
    # near the ranked set's edge, as real rankings do.
    v = 1000000 - 30 * n + (n * 7919 + (i // 21) * 104729) % 600
    return {"T": ticker, "o": c, "h": c + 0.5, "l": c - 0.5, "c": c, "v": v, "vw": c, "n": 50, "t": ms}


def stamp(day):
    return "{}T23:30:00Z".format(day.isoformat())


def record_momentum_history(directory, days, instruments=MOMENTUM_INSTRUMENTS):
    names = ["M{:05d}".format(n) for n in range(instruments)]
    tickers = [{"ticker": t, "type": "CS", "market": "stocks"} for t in names]
    last_sectors = None
    for i, day in enumerate(days):
        ms = midnight_ms(day)
        bars = [{"T": t, "o": 100.0, "h": 103.0, "l": 99.0, "c": 100.0 + (i % 200) * 0.01, "v": 5000000, "vw": 100.0,
                 "n": 50, "t": ms} for t in NAMED]
        bars += [momentum_bar(t, n, i, ms) for n, t in enumerate(names)]
        record.write(directory, {"kind": "universe", "source": "massive", "session": day.isoformat(),
                                 "fetched_at": stamp(day), "adjusted": False, "ticker_type": "CS",
                                 "bars": bars, "tickers": tickers})
        if last_sectors is None or (day - last_sectors).days >= 5:
            last_sectors = day
            labelled = names[:50]
            record.write(directory, {"kind": "sectors-iwv", "source": sectors.IWV_SOURCE, "session": day.isoformat(),
                                     "fetched_at": stamp(day), "url": sectors.IWV_URL, "as_of": "Jan 2, 2025",
                                     "body": iwv_csv(*((t, "Information Technology", "Equity") for t in labelled))})
            record.write(directory, {"kind": "sectors-nasdaq", "source": sectors.NASDAQ_SOURCE,
                                     "session": day.isoformat(), "fetched_at": stamp(day), "url": sectors.NASDAQ_URL,
                                     "rows": json.loads(screener(*((t, "Finance") for t in labelled)))["data"]["rows"]})
    # Every third name pays a quarterly dividend; every hundredth splits once.
    dividends = [{"id": "V{}-{}".format(n, q), "ticker": t, "ex_dividend_date": days[30 + 63 * q + n % 20].isoformat(),
                  "currency": "USD", "cash_amount": 0.1} for n, t in enumerate(names) if n % 3 == 0 for q in range((len(days) - 50) // 63)]
    splits = [{"id": "S{}".format(n), "ticker": t, "execution_date": days[100 + n % (len(days) - 150)].isoformat(),
               "split_from": 1, "split_to": 2} for n, t in enumerate(names) if n % 100 == 1]
    for kind, rows in (("dividends", dividends), ("splits", splits)):
        record.write(directory, {"kind": kind, "source": "massive", "session": days[-1].isoformat(),
                                 "from": days[0].isoformat(), "fetched_at": stamp(days[-1]), "rows": rows})


class MomentumMemoryBudgetTest(unittest.TestCase):
    """The momentum warm-up and the daily firing (one session written, its
    closes adjusted from the warm-up's base) stay inside MOMENTUM_BUDGET."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        root = Path(cls.tmp.name)
        cls.data = root / "data"
        cls.days = nyse_calendar.sessions(MOMENTUM_BASE, MOMENTUM_LAST)
        record_momentum_history(str(cls.data), cls.days)
        cls.ranker = root / "universe-rank"
        subprocess.run(["go", "build", "-o", str(cls.ranker), "./cmd/universe-rank"], cwd=REPO, check=True)
        config = json.loads((REPO / "cmd/universe-rank/testdata/momentum.json").read_text())
        config["momentum"]["universe_size"] = RANKED
        cls.config = root / "momentum.json"
        cls.config.write_text(json.dumps(config))

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def encode(self, first, out):
        argv = ["encode", "--out", str(self.data), "--first", first.isoformat(), "--asof", self.days[-1].isoformat(),
                "--base", MOMENTUM_BASE.isoformat(), "--instruments", ",".join(NAMED),
                "--ranker", "{} -config {}".format(self.ranker, self.config),
                "--configuration-hash", "hash-1", "--strategy-version", "momentum/test", "--run-id", "run-1",
                "--stream", str(out)]
        tracemalloc.start()
        try:
            tracemalloc.reset_peak()
            status = cli.main(argv)
            peak = tracemalloc.get_traced_memory()[1]
        finally:
            tracemalloc.stop()
        return status, peak

    def histories(self, out):
        """{decision session: histories}; every name trades every session
        with good data, so each history holds exactly the window's sessions:
        all WINDOW of them once the recordings reach back that far."""
        counts = {}
        with open(out) as f:
            for line in f:
                if '"type":"market.close.history"' in line:
                    e = json.loads(line)
                    day = dt.date.fromisoformat(e["payload"]["session"])
                    counts[day.isoformat()] = counts.get(day.isoformat(), 0) + 1
                    window = [d.isoformat() for d in self.days if d <= day][-WINDOW:]
                    self.assertEqual([c["session"] for c in e["payload"]["closes"]], window, e["payload"]["instrument_id"])
        return counts

    def decisions(self):
        return [d.isoformat() for d, n in zip(self.days, self.days[1:] + [dt.date(2027, 1, 4)]) if d.month != n.month]

    def check_peak(self, name, peak):
        print("momentum {} peak {:.1f} MB".format(name, peak / 1e6))
        self.assertLess(peak, MOMENTUM_BUDGET, "momentum {} peak {:.1f} MB".format(name, peak / 1e6))
        self.assertLess(peak, FIXTURE_BUDGET, "momentum {} peak {:.1f} MB".format(name, peak / 1e6))

    def test_the_momentum_warm_up_stays_inside_the_budget(self):
        out = Path(self.tmp.name) / "warm-up.jsonl"
        status, peak = self.encode(MOMENTUM_BASE, out)
        self.assertEqual(status, 0)
        self.check_peak("warm-up", peak)
        counts = self.histories(out)
        self.assertEqual(sorted(counts), self.decisions())   # a decision at each month's end
        self.assertEqual(set(counts.values()), {RANKED})

    def test_the_momentum_daily_firing_stays_inside_the_budget(self):
        # The last session ends a month, so it is a decision: its histories
        # reach back a full window, adjusted from the warm-up's base.
        out = Path(self.tmp.name) / "daily.jsonl"
        status, peak = self.encode(MOMENTUM_LAST, out)
        self.assertEqual(status, 0)
        self.check_peak("daily", peak)
        self.assertEqual(self.histories(out), {MOMENTUM_LAST.isoformat(): RANKED})

    # The data job's own momentum run (ti-data --engine momentum) over the same recordings, with the Go ranker it
    # runs on the server. Its warm-up and its daily firing are two tests, so that they run at once in processes of
    # their own (Makefile, marketdata-test): tracemalloc makes a run several times slower, so the daily firing's
    # test writes the warm-up it starts from untraced, and the warm-up's own peak is the other test's.
    def job(self, root):
        from marketdata.tests.test_tidata_momentum import MomentumJob
        return MomentumJob(root, data=self.data, config=json.loads(self.config.read_text()), sectors_get=_sectors_down)

    def warm_up(self, job):
        return job.main(after_settle(self.days[-2]), "--backfill-from", MOMENTUM_BASE.isoformat(),
                        ranker_path=str(self.ranker))

    def check_job_peak(self, name, run):
        tracemalloc.start()
        try:
            tracemalloc.reset_peak()
            status, _, err = run()
            peak = tracemalloc.get_traced_memory()[1]
        finally:
            tracemalloc.stop()
        self.assertEqual(status, 0, err)
        self.check_peak(name, peak)

    def test_the_iras_data_job_warm_up_stays_inside_the_budget(self):
        from marketdata.tests.test_tidata_momentum import INSTANCE
        with tempfile.TemporaryDirectory() as root:
            job = self.job(root)
            self.check_job_peak("job warm-up", lambda: self.warm_up(job))
            self.assertEqual(sorted(n for n in os.listdir(job.stream_dir()) if n.endswith(".jsonl")),
                             ["{}-{}.jsonl".format(INSTANCE, self.days[-2])])

    def test_the_iras_data_job_daily_firing_stays_inside_the_budget(self):
        """The daily firing also checks the warm-up file still re-encodes from its recordings."""
        from marketdata.tests.test_tidata_momentum import INSTANCE, snapshot
        with tempfile.TemporaryDirectory() as root:
            job = self.job(root)
            status, _, err = self.warm_up(job)
            self.assertEqual(status, 0, err)
            # The engine's log as a year of deliveries leaves it: a universe snapshot of every listed
            # stock each session, then the account's holdings. The job reads the holdings from it a
            # line at a time.
            job.write_log(long_engine_log(self.days[:LOG_SESSIONS]) + [snapshot("M00001")])
            self.check_job_peak("job daily",
                                lambda: job.main(after_settle(self.days[-1]), ranker_path=str(self.ranker)))
            self.assertEqual(self.histories(job.path(MOMENTUM_LAST)), {MOMENTUM_LAST.isoformat(): RANKED})
            self.assertEqual(sorted(n for n in os.listdir(job.stream_dir()) if n.endswith(".jsonl")),
                             ["{}-{}.jsonl".format(INSTANCE, d) for d in self.days[-2:]])


# Sessions of universe snapshots in the long engine log: a year of an IRA's deliveries.
LOG_SESSIONS = 252


def long_engine_log(days):
    """A momentum engine log's inputs for ``days``: one universe snapshot of every listed stock a session, as
    the adapter delivers the stream (about 0.3 MB a session here, 2,000 rows; the real market's 5,000 rows
    are about 0.6 MB). Synthetic tickers and prices only."""
    names = ["M{:05d}".format(n) for n in range(MOMENTUM_INSTRUMENTS)]
    return [("market.universe.snapshot", 1, {"session": day.isoformat(), "source": "massive", "rows": [
        {"instrument_id": t, "type": "CS", "close": 20.5, "volume": 1000000.0 - n, "sector": "Technology",
         "sector_source": "nasdaq-screener"} for n, t in enumerate(names)]}) for day in days]


def _sectors_down(url):
    """The fixture records its sector labels itself; the job's own fetch is refused, and it carries on."""
    raise encode.MarketDataError("no sector source in this test")


def record_stress_history(directory, days, names, broken=()):
    """Universe recordings of ``names`` for ``days``; each name in ``broken``
    has a negative volume, a malformed bar, every session."""
    tickers = [{"ticker": t, "type": "CS", "market": "stocks"} for t in names]
    last_sectors = None
    for i, day in enumerate(days):
        ms = midnight_ms(day)
        bars = [{"T": t, "o": 100.0, "h": 103.0, "l": 99.0, "c": 100.0 + (i % 200) * 0.01, "v": 5000000,
                 "vw": 100.0, "n": 50, "t": ms} for t in NAMED]
        bars += [dict(momentum_bar(t, n, i, ms), v=-1 if t in broken else 1000 + n) for n, t in enumerate(names)]
        record.write(directory, {"kind": "universe", "source": "massive", "session": day.isoformat(),
                                 "fetched_at": stamp(day), "adjusted": False, "ticker_type": "CS",
                                 "bars": bars, "tickers": tickers})
        if last_sectors is None or (day - last_sectors).days >= 5:
            last_sectors = day
            record.write(directory, {"kind": "sectors-iwv", "source": sectors.IWV_SOURCE, "session": day.isoformat(),
                                     "fetched_at": stamp(day), "url": sectors.IWV_URL, "as_of": "Jan 2, 2026",
                                     "body": iwv_csv((names[0], "Information Technology", "Equity"))})
            record.write(directory, {"kind": "sectors-nasdaq", "source": sectors.NASDAQ_SOURCE,
                                     "session": day.isoformat(), "fetched_at": stamp(day), "url": sectors.NASDAQ_URL,
                                     "rows": json.loads(screener((names[0], "Finance")))["data"]["rows"]})
    for kind in ("dividends", "splits"):
        record.write(directory, {"kind": kind, "source": "massive", "session": days[-1].isoformat(),
                                 "from": days[0].isoformat(), "fetched_at": stamp(days[-1]), "rows": []})


def scripted(sets):
    """A ranker that names sets[k % len(sets)] at the k-th decision session."""
    seen = []

    def rank(requests):
        out = []
        for r in requests:
            session, nxt = r["universe"]["session"], r["next_session"]
            decision = session[:7] != nxt[:7]
            if decision:
                seen.append(session)
            out.append({"session": session, "decision_session": decision, "window": WINDOW,
                        "members": list(sets[(len(seen) - 1) % len(sets)]) if decision else []})
        return out
    return rank


class MomentumStressMemoryTest(unittest.TestCase):
    """Two shapes the healthy fixture does not reach: a feed with bad bars
    for many stocks every session, and ranked sets that change completely
    every month. Neither may grow memory by a stored item per stock per
    session (docs/live-trading/lessons-2026-10.md L1). Synthetic data only."""

    NAMES = ["S{:04d}".format(n) for n in range(900)]
    DAYS = nyse_calendar.sessions(dt.date(2026, 1, 2), dt.date(2026, 8, 31))   # 166 sessions, 8 decisions

    def peak(self, broken=(), sets=None, excluded=None):
        with tempfile.TemporaryDirectory() as d:
            record_stress_history(d, self.DAYS, self.NAMES, broken)
            ranker = scripted(sets or [self.NAMES[:110]])
            tracemalloc.start()
            try:
                tracemalloc.reset_peak()
                envelopes = encode.iter_encode(d, self.DAYS[0], self.DAYS[-1], encode.Identity("h", "v", "r"),
                                               required=list(NAMED), ranker=ranker, excluded=excluded)
                encode.write_stream(os.path.join(d, "out.jsonl"), envelopes)
                return tracemalloc.get_traced_memory()[1]
            finally:
                tracemalloc.stop()

    def test_bad_bars_for_many_stocks_every_session_add_no_memory_per_session(self):
        broken, excluded = self.NAMES[450:], {}
        healthy, spoiled = self.peak(), self.peak(broken=broken, excluded=excluded)
        print("bad-bar peak {:.2f} MB, healthy {:.2f} MB".format(spoiled / 1e6, healthy / 1e6))
        self.assertLess(spoiled - healthy, 1024 * 1024)
        self.assertEqual(sorted(excluded), sorted(broken))
        for ticker in broken:   # the first reasons are kept, the rest are one run
            runs = excluded[ticker]
            self.assertLessEqual(len(runs), encode.REASONS_KEPT + 1, ticker)
            self.assertEqual(sum(r.sessions for r in runs), len(self.DAYS), ticker)

    def test_ranked_sets_that_change_every_month_keep_compact_windows(self):
        sets = [self.NAMES[110 * k:110 * (k + 1)] for k in range(8)]   # disjoint: each name ranked once
        steady, rotating = self.peak(), self.peak(sets=sets)
        print("rotating-set peak {:.2f} MB, steady {:.2f} MB".format(rotating / 1e6, steady / 1e6))
        # About 64,000 more closes held (each set from the base to its
        # decision): about 0.5 MB as 8-byte closes, several times that as one
        # Python object per close.
        self.assertLess(rotating - steady, 1024 * 1024)


# Split and dividend recordings are Massive's whole market: every US
# listing's actions, funds' monthly distributions included, over each
# recorded window (history.record_actions), so a two-year window holds on
# the order of a hundred thousand rows whichever instruments a run reads.
# The rows below are of tickers no run here names or ranks. Synthetic only.
MARKET_ACTIONS = 40000   # dividend rows of other listings (about 10 MB recorded)
# Memory the other listings' action rows may add (tracemalloc peak, bytes):
# reading the recordings one row at a time holds a row, never a recording.
ACTIONS_ALLOWANCE = 2 * 1024 * 1024


def record_market_actions(directory, first, last, rows=MARKET_ACTIONS, session=None):
    """A dividends and a splits recording of the window first..last (named
    for ``session``, default ``last``) holding ``rows`` dividends of listings
    "F00000".. and as many splits as one in a hundred of them."""
    span = (last - first).days + 1
    dividends = [{"id": "F-D{:07d}".format(i), "ticker": "F{:05d}".format(i % 8000), "cash_amount": 0.0625,
                  "currency": "USD", "declaration_date": first.isoformat(), "dividend_type": "CD",
                  "ex_dividend_date": (first + dt.timedelta(days=i % span)).isoformat(), "frequency": 12,
                  "pay_date": last.isoformat(), "record_date": last.isoformat()} for i in range(rows)]
    splits = [{"id": "F-S{:07d}".format(i), "ticker": "F{:05d}".format(i), "split_from": 1, "split_to": 2,
               "execution_date": (first + dt.timedelta(days=i % span)).isoformat()} for i in range(rows // 100)]
    for kind, kept in (("dividends", dividends), ("splits", splits)):
        record.write(directory, {"kind": kind, "source": "massive", "session": (session or last).isoformat(),
                                 "from": first.isoformat(), "fetched_at": stamp(session or last), "rows": kept})


class ActionsMemoryTest(unittest.TestCase):
    """The market's split and dividend recordings add no memory per row of
    a listing the run does not read, on Boost's daily firing and on its
    no-op rerun (the session already written, so only the check of the
    files runs), and on the momentum stream (docs/live-trading/
    lessons-2026-10.md L1). Synthetic data only."""

    def boost_peaks(self, rows):
        days = nyse_calendar.sessions(BASE, nyse_calendar.sessions_after(BASE, 11)[-1])
        with tempfile.TemporaryDirectory() as d:
            job = Job(d)
            record_history(job.data, days, instruments=0)
            if rows:
                record_market_actions(str(job.data), BASE + dt.timedelta(days=1), days[-3], rows)
            self.assertEqual(job.main(after_settle(days[-2]), "--backfill-from", BASE.isoformat())[0], 0)
            peaks = []
            for _ in ("daily", "rerun"):
                status, err, peak = peak_of(job, after_settle(days[-1]))
                self.assertEqual(status, 0, err)
                peaks.append(peak)
            return peaks

    def test_the_markets_actions_add_no_memory_to_boosts_firing_or_its_rerun(self):
        (daily, rerun), (quiet_daily, quiet_rerun) = self.boost_peaks(MARKET_ACTIONS), self.boost_peaks(0)
        print("boost with the market's actions: daily {:.2f} MB, rerun {:.2f} MB (without: {:.2f}, {:.2f})".format(
            daily / 1e6, rerun / 1e6, quiet_daily / 1e6, quiet_rerun / 1e6))
        self.assertLess(daily - quiet_daily, ACTIONS_ALLOWANCE, "daily peak {:.1f} MB".format(daily / 1e6))
        self.assertLess(rerun - quiet_rerun, ACTIONS_ALLOWANCE, "rerun peak {:.1f} MB".format(rerun / 1e6))
        self.assertLess(rerun, BUDGET)

    def test_the_markets_actions_add_no_memory_to_the_momentum_stream(self):
        names = MomentumStressMemoryTest.NAMES
        days = MomentumStressMemoryTest.DAYS

        def peak(rows):
            with tempfile.TemporaryDirectory() as d:
                record_stress_history(d, days, names)
                if rows:
                    record_market_actions(d, days[0] + dt.timedelta(days=1), days[-1], rows,
                                          session=days[-2])
                tracemalloc.start()
                try:
                    tracemalloc.reset_peak()
                    envelopes = encode.iter_encode(d, days[0], days[-1], encode.Identity("h", "v", "r"),
                                                   required=list(NAMED), ranker=scripted([names[:110]]))
                    encode.write_stream(os.path.join(d, "out.jsonl"), envelopes)
                    return tracemalloc.get_traced_memory()[1]
                finally:
                    tracemalloc.stop()

        crowded, quiet = peak(MARKET_ACTIONS), peak(0)
        print("momentum with the market's actions: {:.2f} MB (without: {:.2f} MB)".format(crowded / 1e6, quiet / 1e6))
        self.assertLess(crowded - quiet, ACTIONS_ALLOWANCE, "momentum peak {:.1f} MB".format(crowded / 1e6))


# A recording written whole: about 20 MB of canonical JSON (200,000 synthetic
# rows). write takes the digest over the canonical encoding and writes the
# document as each is encoded, so it holds no whole copy of either: its peak
# above the record itself stays under WRITE_ALLOWANCE, a small fraction of
# one copy (three whole copies, the text, its bytes and the document, peaked
# at about three times the record's text).
WRITE_ROWS = 200000
WRITE_ALLOWANCE = 2 * 1024 * 1024


class RecordWriteMemoryTest(unittest.TestCase):
    def test_writing_a_large_recording_holds_no_whole_copy_of_it(self):
        bars = [{"T": "X{:06d}".format(n), "o": 10.0 + n, "h": 11.0 + n, "l": 9.0 + n, "c": 10.5 + n,
                 "v": 1000 + n, "vw": 10.4 + n, "n": 50, "t": 1767225600000} for n in range(WRITE_ROWS)]
        rec = {"kind": "grouped", "source": "synthetic", "session": "2026-01-02",
               "fetched_at": "2026-01-02T21:05:00Z", "adjusted": False, "bars": bars}
        size = len(record.canonical(rec))
        self.assertGreater(size, 20 * 1000 * 1000)
        with tempfile.TemporaryDirectory() as d:
            tracemalloc.start()
            try:
                tracemalloc.reset_peak()
                record.write(d, rec)
                peak = tracemalloc.get_traced_memory()[1]
            finally:
                tracemalloc.stop()
        print("record.write peak: {:.2f} MB for {:.1f} MB of text".format(peak / 1e6, size / 1e6))
        self.assertLess(peak, WRITE_ALLOWANCE, "write peak {:.1f} MB".format(peak / 1e6))


# A window's split and dividend recordings checked again on a rerun (both
# already recorded) or when another job records one first: each is the whole
# market's actions over the window (on the server, 96 MB for two years). The
# check reads it a row at a time, as iter_rows does, so its peak stays under
# CHECK_ALLOWANCE whatever the recording's size (read whole, the text, the
# parsed record and the canonical text's two copies peaked at several times
# the file).
CHECK_ROWS = 150000
CHECK_ALLOWANCE = 2 * 1024 * 1024


def action_rows(n):
    return [{"id": "D{:06d}".format(i), "ticker": "X{:06d}".format(i), "ex_dividend_date": "2026-03-12",
             "pay_date": "2026-03-20", "currency": "USD", "cash_amount": 0.25 + i / 1e6,
             "frequency": 12, "distribution_type": "recurring"} for i in range(n)]


def action_window(directory, kind, rows):
    return record.write(directory, {"kind": kind, "source": "massive", "session": "2026-03-27",
                                    "from": "2026-03-02", "fetched_at": "2026-03-28T21:05:00Z", "rows": rows})


def traced(call):
    tracemalloc.start()
    try:
        tracemalloc.reset_peak()
        call()
        return tracemalloc.get_traced_memory()[1]
    finally:
        tracemalloc.stop()


# Fetch through write (manual, Market data, "Memory the data job needs").
# The runs peaked at 189.52 MB (plain) and 189.50 MB (one 429) for 390,000
# synthetic dividends. The parsed
# rows of all pages stay in memory until the write, so the peak grows with
# the answer. About 40% headroom pins that cost while catching another
# whole parsed copy. A retry may add at most about one page (189.52 MB / 20).
ACQUISITION_PAGES = 20
DIVIDENDS_PER_PAGE = 19500
ACQUISITION_BUDGET = 256 * 1024 * 1024
RETRY_ALLOWANCE = 10 * 1024 * 1024


def acquisition_peak(retry):
    # Build the fake server's queue before tracing. Each response is encoded
    # by FakeOpener and parsed afresh by the client inside the measurement.
    pages = [{"status": "OK", "results": []}]   # no splits
    for i in range(ACQUISITION_PAGES):
        day = (dt.date(2024, 4, 1) + dt.timedelta(days=36 * i)).isoformat()
        rows = [{"id": "D{:02d}-{:05d}".format(i, n), "ticker": "X{:05d}".format(n),
                 "ex_dividend_date": day, "cash_amount": 1, "currency": "USD", "frequency": 12}
                for n in range(DIVIDENDS_PER_PAGE)]
        page = {"status": "OK", "results": rows}
        if i + 1 < ACQUISITION_PAGES:
            page["next_url"] = massive.BASE + massive.DIVIDENDS + "?cursor=" + str(i + 1)
        if retry and i == ACQUISITION_PAGES // 2:
            pages.append(429)
        pages.append(page)
    client, opener, _ = make_client(*pages)
    with tempfile.TemporaryDirectory() as d:
        paths = []
        peak = traced(lambda: paths.extend(history.record_actions(
            client, dt.date(2024, 3, 28), dt.date(2026, 3, 27), d, now=lambda: NOW)))
        size = os.path.getsize(paths[1])
    return peak, size, [req.full_url for req in opener.requests[1:]]


class AcquisitionMemoryTest(unittest.TestCase):
    def test_acquiring_and_recording_paged_dividends_with_and_without_a_retry(self):
        plain, size, urls = acquisition_peak(False)
        retry, retried_size, retried_urls = acquisition_peak(True)
        print("dividend acquisition peak {:.2f} MB, with one 429 {:.2f} MB for a {:.1f} MB recording".format(
            plain / 1e6, retry / 1e6, size / 1e6))
        self.assertEqual(len(urls), ACQUISITION_PAGES)
        middle = ACQUISITION_PAGES // 2
        self.assertEqual(retried_urls, urls[:middle + 1] + urls[middle:])
        self.assertGreater(size, 48 * 1000 * 1000)
        self.assertEqual(retried_size, size)
        self.assertLess(plain, ACQUISITION_BUDGET)
        self.assertLess(retry, ACQUISITION_BUDGET)
        self.assertLess(retry - plain, RETRY_ALLOWANCE)


class RecordedWindowCheckMemoryTest(unittest.TestCase):
    def test_a_rerun_checks_a_recorded_window_without_reading_it_whole(self):
        with tempfile.TemporaryDirectory() as d:
            action_window(d, "splits", [{"id": "S", "ticker": "A"}])
            path = action_window(d, "dividends", action_rows(CHECK_ROWS))
            size = os.path.getsize(path)
            self.assertGreater(size, 20 * 1000 * 1000)

            def rerun():
                with self.assertRaises(record.AlreadyRecorded):
                    history.record_actions(None, dt.date(2026, 3, 2), dt.date(2026, 3, 27), d, now=lambda: NOW)
            peak = traced(rerun)
        print("a rerun's window check: {:.2f} MB for a {:.1f} MB recording".format(peak / 1e6, size / 1e6))
        self.assertLess(peak, CHECK_ALLOWANCE, "rerun check peak {:.1f} MB".format(peak / 1e6))

    def test_a_window_another_job_records_first_is_checked_without_reading_it_whole(self):
        with tempfile.TemporaryDirectory() as d:
            action_window(d, "splits", [{"id": "S", "ticker": "A"}])
            rows = action_rows(CHECK_ROWS)
            client, _, _ = make_client({"status": "OK", "results": rows[:1]})
            fetch = client.all_dividends

            def racing_fetch(first, last):
                pages = fetch(first, last)
                action_window(d, "dividends", rows)   # the other job's recording lands first
                rows.clear()
                return pages
            client.all_dividends = racing_fetch
            got = []
            peak = traced(lambda: got.extend(history.record_actions(client, dt.date(2026, 3, 2),
                                                                    dt.date(2026, 3, 27), d, now=lambda: NOW)))
            size = os.path.getsize(got[1])
        print("a collision's window check: {:.2f} MB for a {:.1f} MB recording".format(peak / 1e6, size / 1e6))
        self.assertLess(peak, CHECK_ALLOWANCE, "collision check peak {:.1f} MB".format(peak / 1e6))


# A grouped session a backfill finds recorded, on disk or written by another
# job first, is checked a bar at a time, so its peak stays under
# CHECK_ALLOWANCE whatever the recording's size (read whole, the parsed
# record and the canonical text's copies peaked at several times the file).
GROUPED_DAY = dt.date(2026, 3, 26)


def grouped_session(bars):
    ms = midnight_ms(GROUPED_DAY)
    return {"kind": "grouped", "source": "massive", "session": GROUPED_DAY.isoformat(),
            "fetched_at": "2026-03-26T21:05:00Z", "adjusted": False,
            "bars": [{"T": "X{:06d}".format(n), "o": 10.0 + n, "h": 11.0 + n, "l": 9.0 + n, "c": 10.5 + n,
                      "v": 1000 + n, "vw": 10.4 + n, "n": 50, "t": ms} for n in range(bars)]}


class VerificationFallbackMemoryTest(unittest.TestCase):
    def test_oversized_header_does_not_retain_every_small_field(self):
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", 1024):
            path = os.path.join(d, "bad.json")
            with open(path, "w", encoding="utf-8") as f:
                f.write('{"record":{"bars":[],')
                for i in range(30000):
                    f.write('"field%05d":0,' % i)
                f.write('"last":0},"sha256":"bad"}')
            for verify, arg in ((record.verify, "bars"), (history.verify_grouped, GROUPED_DAY)):
                with self.subTest(verify=verify.__name__):
                    peak = traced(lambda: self.assertRaisesRegex(
                        record.Corrupt, "verification limit of 1024 bytes", verify, path, arg))
                    self.assertLess(peak, 1024 * 1024)

    def test_oversized_malformed_rows_do_not_buffer_the_rest_of_the_file(self):
        with tempfile.TemporaryDirectory() as d, mock.patch.object(massive, "MAX_PAGED_BYTES", 1024):
            path = os.path.join(d, "bad.json")
            for token in ('!', '"unterminated'):
                with open(path, "w") as f:
                    f.write('{"record":{"bars":[' + token + " " * (4 * 1024 * 1024))
                for verify, arg in ((record.verify, "bars"), (history.verify_grouped, GROUPED_DAY)):
                    with self.subTest(token=token, verify=verify.__name__):
                        peak = traced(lambda: self.assertRaisesRegex(
                            record.Corrupt, "verification limit of 1024 bytes", verify, path, arg))
                        self.assertLess(peak, 1024 * 1024)

    def test_wrong_digest_releases_the_last_row_before_the_whole_read(self):
        # Enough small bars for the whole read to set the peak even with a large last bar.
        # Allow half that bar for variation between runs (manual, Market data, "Memory the data job needs").
        size = 1024 * 1024
        rec = grouped_session(4000)
        rec["bars"][-1]["extra"] = "x" * size
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, record.filename(rec))
            with open(path, "w") as f:
                json.dump({"record": rec, "sha256": "0" * 64}, f, sort_keys=True)

            def peak(call, *args):
                return traced(lambda: self.assertRaises(record.Corrupt, call, path, *args))

            whole = peak(record.read)
            for verify, arg in ((record.verify, "bars"), (history.verify_grouped, GROUPED_DAY)):
                with self.subTest(verify=verify.__name__):
                    self.assertLess(peak(verify, arg) - whole, size // 2)


class RecordedGroupedCheckMemoryTest(unittest.TestCase):
    def test_a_backfill_checks_a_recorded_session_without_reading_it_whole(self):
        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, grouped_session(WRITE_ROWS))
            size = os.path.getsize(path)
            self.assertGreater(size, 20 * 1000 * 1000)
            got = []
            peak = traced(lambda: got.append(history.backfill(None, d, asof=GROUPED_DAY, sessions=1)))
        self.assertEqual(got, [{"sessions": 1, "fetched": 0}])
        print("a backfill's grouped check: {:.2f} MB for a {:.1f} MB recording".format(peak / 1e6, size / 1e6))
        self.assertLess(peak, CHECK_ALLOWANCE, "grouped check peak {:.1f} MB".format(peak / 1e6))

    def test_a_session_another_job_records_first_is_checked_without_reading_it_whole(self):
        with tempfile.TemporaryDirectory() as d:
            rec = grouped_session(WRITE_ROWS)
            client, _, _ = make_client({"status": "OK", "adjusted": False, "resultsCount": 1,
                                        "results": rec["bars"][:1]})
            fetch = client.grouped

            def racing_fetch(session):
                body = fetch(session)
                record.write(d, rec)   # the other job's recording lands first
                rec["bars"].clear()
                return body
            client.grouped = racing_fetch
            got = []
            peak = traced(lambda: got.append(history.backfill(client, d, asof=GROUPED_DAY, sessions=1,
                                                              now=lambda: NOW)))
            size = os.path.getsize(os.path.join(d, "grouped_2026-03-26.json"))
        self.assertEqual(got, [{"sessions": 1, "fetched": 0}])
        print("a collision's grouped check: {:.2f} MB for a {:.1f} MB recording".format(peak / 1e6, size / 1e6))
        self.assertLess(peak, CHECK_ALLOWANCE, "collision grouped check peak {:.1f} MB".format(peak / 1e6))


# The nesting count that runs before every streamed check skips a string's characters without saving
# state per character, so a string many CHUNKs long, plain or all escapes, costs no more than the chunks
# of text it holds (a backtracking match over one chunk of a string peaked at several megabytes).
DEPTH_CHECK_ALLOWANCE = 1024 * 1024


class NestingCountMemoryTest(unittest.TestCase):
    def test_a_long_string_is_counted_inside_the_chunk_bound(self):
        for name, text in (("plain", "x" * (4 * record.CHUNK)), ("escapes", '"\\' * (2 * record.CHUNK))):
            with self.subTest(string=name), tempfile.TemporaryDirectory() as d:
                path = action_window(d, "dividends", [{"id": "D", "ticker": text}])
                got = []
                peak = traced(lambda: got.append(record.nested_deeper_than_stream_depth(path)))
                self.assertEqual(got, [False])
                print("nesting count over a {} string: {:.2f} MB".format(name, peak / 1e6))
                self.assertLess(peak, DEPTH_CHECK_ALLOWANCE, "nesting count peak {:.1f} MB".format(peak / 1e6))

if __name__ == "__main__":
    unittest.main()
