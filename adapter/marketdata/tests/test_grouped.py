"""Whole-market inputs at fetch and replay (manual, Market data, Recording)."""
import datetime as dt
import os
import tempfile
import unittest
from functools import partial
from unittest.mock import Mock, patch

from marketdata import encode, history, massive, record, steps, tidata
from marketdata.tests.test_marketdata import NOW, agg, ticker

DAY = dt.date(2026, 3, 10)


def rows(day=DAY):
    return [dict(agg(DAY, 10), T="A"), dict(agg(day, 11), T="B")]


def recording(kind="grouped"):
    return dict(kind=kind, session=str(DAY), source="massive", adjusted=False,
                fetched_at="2026-03-27T21:05:00Z", bars=rows())


def bad_inputs():
    for day in (dt.date(2026, 3, 9), dt.date(2026, 3, 11)):
        yield {"bars": rows(day)}, str(day)
    for flag in (True, 0, "false", None):
        yield {"adjusted": flag}, "adjusted"
    for value in (None, "0", 10**30, True):
        bars = rows()
        bars[1]["t"] = value
        yield {"bars": bars}, "timestamp"
    bars = rows()
    del bars[1]["t"]
    yield {"bars": bars}, "timestamp"


class GroupedTest(unittest.TestCase):
    def test_refuse_before_recording(self):
        for changes, reason in bad_inputs():
            body = dict(adjusted=changes.get("adjusted", False), results=changes.get("bars", rows()))
            client = Mock()
            client.grouped.return_value = body
            client.tickers.return_value = [{"results": [ticker("A")]}]
            with tempfile.TemporaryDirectory() as d:
                for fetch in (partial(history.backfill, client, d, DAY, 1),
                              partial(steps.run_universe, client, DAY, d),
                              partial(steps.find_session, client, DAY)):
                    with self.subTest(changes=changes, fetch=fetch.func.__name__):
                        with self.assertRaises(steps.MissingData) as caught:
                            fetch(now=lambda: NOW)
                        self.assertIn("grouped", str(caught.exception))
                        self.assertIn(str(DAY), str(caught.exception))
                        self.assertIn(reason, str(caught.exception))
                        self.assertEqual(os.listdir(d), [])
                        client.tickers.assert_not_called()

    def test_missing_flag_cannot_establish_raw_status(self):
        with tempfile.TemporaryDirectory() as d:
            client = Mock()
            client.grouped.return_value = {"results": rows()}
            with self.assertRaisesRegex(steps.MissingData, "adjusted"):
                history.backfill(client, d, DAY, 1, now=lambda: NOW)
            rec = recording()
            del rec["adjusted"]
            record.write(d, rec)
            with self.assertRaisesRegex(massive.MarketDataError, "adjusted"):
                encode.load_sessions(d, DAY, DAY)

    def test_refuse_even_a_digest_valid_file_before_reuse_or_filtering(self):
        for kind in ("grouped", "universe"):
            other = "universe" if kind == "grouped" else "grouped"
            for changes, reason in [*bad_inputs(), ({"kind": other}, "kind"), ({"session": "2026-03-09"}, "session")]:
                with tempfile.TemporaryDirectory() as d:
                    name = "{}_{}.json".format(kind, DAY)
                    path = record.write(d, dict(recording(kind), **changes))
                    if os.path.basename(path) != name:
                        os.rename(path, os.path.join(d, name))
                    reads = {"filtered": lambda: encode.load_sessions(d, DAY, DAY, tickers={"A"}),
                             "listed": lambda: list(encode.iter_sessions(d, DAY, DAY, listing=encode.list_recordings(d)))}
                    if kind == "grouped":
                        reads["backfill"] = lambda: history.backfill(None, d, DAY, 1)
                    for label, read in reads.items():
                        with self.subTest(kind=kind, changes=changes, read=label):
                            with self.assertRaises(massive.MarketDataError) as caught:
                                read()
                            self.assertIn(name, str(caught.exception))
                            self.assertIn(reason, str(caught.exception))

    def test_check_both_files_even_when_bars_agree(self):
        with tempfile.TemporaryDirectory() as d:
            record.write(d, recording())
            record.write(d, dict(recording("universe"), adjusted=True))
            with self.assertRaisesRegex(massive.MarketDataError, "universe_2026-03-10.json.*adjusted"):
                encode.load_sessions(d, DAY, DAY)

            # The compact encoder selects actions using the universe before its first session pass.
            identity = encode.Identity("hash", "momentum/test", "run")
            with patch.object(history, "load_actions", return_value=[]) as actions:
                with self.assertRaisesRegex(massive.MarketDataError, "universe_2026-03-10.json.*adjusted"):
                    encode.encode(d, DAY, DAY, identity, required=["A"], ranker=Mock())
                actions.assert_not_called()

    def test_universe_cannot_relabel_an_existing_grouped_file(self):
        with tempfile.TemporaryDirectory() as d:
            record.write(d, dict(recording(), adjusted=True))
            client = Mock()
            client.tickers.return_value = [{"results": [ticker("A")]}]
            with self.assertRaisesRegex(massive.MarketDataError, "grouped_2026-03-10.json.*adjusted"):
                tidata._record_universe(client, d, DAY, lambda: NOW, steps.SETTLE, None)
            self.assertEqual(os.listdir(d), ["grouped_2026-03-10.json"])

    def test_new_york_midnight_on_either_side_of_spring_forward(self):
        for day, hour in ((dt.date(2026, 3, 6), 5), (dt.date(2026, 3, 9), 4)):
            midnight = int(dt.datetime.combine(day, dt.time(hour), dt.timezone.utc).timestamp()) * 1000
            with self.subTest(day=day), tempfile.TemporaryDirectory() as d:
                client = Mock()
                bar = dict(agg(day, 10), T="A", t=midnight - 1)
                client.grouped.return_value = dict(adjusted=False, results=[bar])
                with self.assertRaises(steps.MissingData):
                    history.backfill(client, d, day, 1, now=lambda: NOW)
                with tempfile.TemporaryDirectory() as replay:
                    record.write(replay, dict(recording(), session=str(day), bars=[bar]))
                    with self.assertRaisesRegex(massive.MarketDataError, "timestamp"):
                        encode.load_sessions(replay, day, day)
                bar["t"] = midnight
                history.backfill(client, d, day, 1, now=lambda: NOW)
                self.assertEqual(encode.load_sessions(d, day, day)[0].bars["A"], bar)
