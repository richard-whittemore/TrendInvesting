"""Whole-market inputs at fetch and replay (manual, Market data, Recording)."""
import datetime as dt
import os
import tempfile
import unittest
from functools import partial
from unittest.mock import Mock, patch

from marketdata import __main__ as cli
from marketdata import encode, history, massive, record, steps, tidata
from marketdata.tests.test_history import document
from marketdata.tests.test_marketdata import NOW, agg, grouped, ticker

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
            body = dict(grouped(*changes.get("bars", rows())), adjusted=changes.get("adjusted", False))
            client = Mock()
            client.grouped.return_value = body
            client.tickers.return_value = [{"status": "OK", "results": [ticker("A")]}]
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

    def test_a_fresh_grouped_ticker_the_jobs_refuse_is_never_recorded(self):
        # A recording is immutable, so a repeated ticker, which iter_sessions
        # refuses, is refused in Massive's answer before any file is written
        # (manual, Market data, "Recording"); the page check already refuses a
        # missing or blank one.
        bars = rows()
        bars[1]["T"] = "A"
        client = Mock()
        client.grouped.return_value = dict(grouped(*bars), adjusted=False)
        client.tickers.return_value = [{"status": "OK", "results": [ticker("A")]}]
        with tempfile.TemporaryDirectory() as d:
            for fetch in (partial(history.backfill, client, d, DAY, 1),
                          partial(steps.run_universe, client, DAY, d),
                          partial(steps.find_session, client, DAY)):
                with self.subTest(fetch=fetch.func.__name__):
                    with self.assertRaisesRegex(steps.MissingData,
                                                "Massive grouped response for 2026-03-10.*missing or repeated ticker"):
                        fetch(now=lambda: NOW)
                    self.assertEqual(os.listdir(d), [])
                    client.tickers.assert_not_called()

    def test_missing_flag_cannot_establish_raw_status(self):
        with tempfile.TemporaryDirectory() as d:
            client = Mock()
            client.grouped.return_value = {"status": "OK", "resultsCount": 2, "results": rows()}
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

    def test_the_jobs_refuse_a_blank_ticker_and_a_fetch_time_the_stream_reader_refuses(self):
        # The pre-upgrade check and the jobs apply one rule (manual, Market
        # data, "Checking recordings before an upgrade").
        bars = rows()
        bars[1]["T"] = "  "
        for changes, reason in (({"bars": bars}, "missing or repeated ticker"),
                                ({"fetched_at": "2026-3-27T21:05:00Z"}, "fetch time"),
                                ({"fetched_at": "2026-03-27T21:05:00z"}, "fetch time")):
            with self.subTest(changes=changes), tempfile.TemporaryDirectory() as d:
                record.write(d, dict(recording(), **changes))
                with self.assertRaisesRegex(encode.Malformed, reason):
                    encode.load_sessions(d, DAY, DAY)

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
            client.tickers.return_value = [{"status": "OK", "results": [ticker("A")]}]
            with self.assertRaisesRegex(massive.MarketDataError, "grouped_2026-03-10.json.*adjusted"):
                tidata._record_universe(client, d, DAY, lambda: NOW, steps.SETTLE, None)
            self.assertEqual(os.listdir(d), ["grouped_2026-03-10.json"])

    def test_a_grouped_ticker_the_jobs_refuse_is_never_copied_into_a_universe(self):
        # A universe is never replaced, so a bar row iter_sessions refuses must
        # not reach one; the grouped file alone stays to be re-fetched (manual,
        # Market data, "Re-fetching one grouped file").
        for bad in ("", "  ", None, "A"):
            with self.subTest(bad=bad), tempfile.TemporaryDirectory() as d:
                bars = rows()
                bars[1]["T"] = bad
                record.write(d, dict(recording(), bars=bars))
                client = Mock()
                client.tickers.return_value = [{"status": "OK", "results": [ticker("A")]}]
                with self.assertRaisesRegex(encode.Malformed, "grouped_2026-03-10.json.*missing or repeated ticker"):
                    tidata._record_universe(client, d, DAY, lambda: NOW, steps.SETTLE, None)
                self.assertEqual(os.listdir(d), ["grouped_2026-03-10.json"])
                client.tickers.assert_not_called()

    def test_a_grouped_fetch_time_the_jobs_refuse_is_never_copied_into_a_universe(self):
        # The encoder refuses the grouped file's fetch time (_fetched_at), and a
        # universe is never replaced, so none is written beside it.
        for stamp in ("2026-3-27T21:05:00Z", "2026-03-27T21:05:00z", None):
            with self.subTest(stamp=stamp), tempfile.TemporaryDirectory() as d:
                record.write(d, dict(recording(), fetched_at=stamp))
                client = Mock()
                client.tickers.return_value = [{"status": "OK", "results": [ticker("A")]}]
                with self.assertRaisesRegex(encode.Malformed, "grouped_2026-03-10.json.*fetch time"):
                    tidata._record_universe(client, d, DAY, lambda: NOW, steps.SETTLE, None)
                self.assertEqual(os.listdir(d), ["grouped_2026-03-10.json"])
                client.tickers.assert_not_called()

    def test_new_york_midnight_on_either_side_of_spring_forward(self):
        for day, hour in ((dt.date(2026, 3, 6), 5), (dt.date(2026, 3, 9), 4)):
            midnight = int(dt.datetime.combine(day, dt.time(hour), dt.timezone.utc).timestamp()) * 1000
            with self.subTest(day=day), tempfile.TemporaryDirectory() as d:
                client = Mock()
                bar = dict(agg(day, 10), T="A", t=midnight - 1)
                client.grouped.return_value = grouped(bar)
                with self.assertRaises(steps.MissingData):
                    history.backfill(client, d, day, 1, now=lambda: NOW)
                with tempfile.TemporaryDirectory() as replay:
                    record.write(replay, dict(recording(), session=str(day), bars=[bar]))
                    with self.assertRaisesRegex(massive.MarketDataError, "timestamp"):
                        encode.load_sessions(replay, day, day)
                bar["t"] = midnight
                history.backfill(client, d, day, 1, now=lambda: NOW)
                self.assertEqual(encode.load_sessions(d, day, day)[0].bars["A"], bar)


class VerifyTest(unittest.TestCase):
    """The read-only pre-upgrade check (manual, Market data, "Checking recordings before an upgrade")."""

    def write(self, d, rec, name=None):
        path = record.write(d, rec)
        if name and os.path.basename(path) != name:
            os.rename(path, os.path.join(d, name))
        return name or os.path.basename(path)

    def test_clean_folder_passes(self):
        with tempfile.TemporaryDirectory() as d:
            self.write(d, recording())
            self.write(d, recording("universe"))
            self.assertEqual(encode.verify_recordings(d, DAY, DAY), (2, []))

    def test_every_failing_file_is_named_not_only_the_first(self):
        later = DAY + dt.timedelta(days=1)
        with tempfile.TemporaryDirectory() as d:
            self.write(d, dict(recording(), adjusted=True))
            self.write(d, dict(recording("universe"), session=str(later), bars=rows()),
                       "universe_{}.json".format(later))
            self.write(d, dict(recording(), session="2026-03-09"), "grouped_{}.json".format(later))
            before = sorted(os.listdir(d))
            checked, failed = encode.verify_recordings(d, DAY, later)
            self.assertEqual(checked, 3)
            self.assertEqual([os.path.basename(f.split(":")[0]) for f in failed],
                             ["grouped_2026-03-10.json", "grouped_2026-03-11.json", "universe_2026-03-11.json"])
            self.assertIn("adjusted", failed[0])
            self.assertIn("session", failed[1])
            self.assertIn("in New York", failed[2])
            self.assertEqual(sorted(os.listdir(d)), before)

    def test_pair_that_disagrees_and_unreadable_file_are_reported(self):
        with tempfile.TemporaryDirectory() as d:
            self.write(d, recording())
            self.write(d, dict(recording("universe"), bars=rows()[:1]))
            checked, failed = encode.verify_recordings(d, DAY, DAY)
            self.assertEqual(checked, 2)
            self.assertEqual(len(failed), 1)
            self.assertIn("different bars", failed[0])
        with tempfile.TemporaryDirectory() as d:
            with open(os.path.join(d, "grouped_{}.json".format(DAY)), "w") as f:
                f.write("{}")
            checked, failed = encode.verify_recordings(d, DAY, DAY)
            self.assertEqual((checked, len(failed)), (1, 1))
            self.assertIn("grouped_2026-03-10.json", failed[0])

    def test_universe_with_conflicting_reference_types_is_reported(self):
        # The encoder refuses such a listing at re-encode, so the pre-upgrade
        # check must name it first (manual, Market data, "Checking recordings
        # before an upgrade").
        with tempfile.TemporaryDirectory() as d:
            self.write(d, recording())
            self.write(d, dict(recording("universe"), tickers=[
                {"ticker": "A", "type": "CS"}, {"ticker": "A", "type": "ETF"}]))
            checked, failed = encode.verify_recordings(d, DAY, DAY)
            self.assertEqual(checked, 2)
            self.assertEqual(len(failed), 1)
            self.assertIn("universe_2026-03-10.json", failed[0])
            self.assertIn("conflicting reference types for A", failed[0])

    def test_reference_conflict_does_not_hide_a_bar_disagreement(self):
        with tempfile.TemporaryDirectory() as d:
            self.write(d, recording())
            self.write(d, dict(recording("universe"), bars=rows()[:1], tickers=[
                {"ticker": "A", "type": "CS"}, {"ticker": "A", "type": "ETF"}]))
            checked, failed = encode.verify_recordings(d, DAY, DAY)
            self.assertEqual(checked, 2)
            self.assertEqual(len(failed), 2)
            self.assertIn("conflicting reference types for A", failed[0])
            self.assertIn("different bars", failed[1])

    def test_a_missing_or_repeated_bar_ticker_is_reported_as_the_jobs_refuse_it(self):
        # iter_sessions refuses a bar row whose ticker is missing, blank or
        # repeated, so the pre-upgrade check must name it too (manual,
        # Market data, "Checking recordings before an upgrade").
        first = rows()[0]
        for bad in (dict(first), dict(first, T=""), dict(first, T="  "), dict(first, T="\t"),
                    {k: v for k, v in first.items() if k != "T"}):
            with self.subTest(bad=bad), tempfile.TemporaryDirectory() as d:
                bars = rows() + [bad]
                self.write(d, dict(recording(), bars=bars))
                self.write(d, dict(recording("universe"), bars=bars))
                checked, failed = encode.verify_recordings(d, DAY, DAY)
                self.assertEqual(checked, 2)
                self.assertEqual(len(failed), 2, failed)
                self.assertTrue(all("missing or repeated ticker" in f for f in failed), failed)

    def test_a_recording_whose_fetch_time_the_jobs_refuse_is_reported(self):
        # The stream reader takes only the canonical shape, so a time strptime
        # alone would accept (unpadded fields, a lower-case zone) is refused.
        for bad in (None, "", "2026-03-10 21:00:00", "yesterday", "2026-3-10T21:00:00Z",
                    "2026-03-10T21:00:00z", "2026-03-10T21:0:00Z"):
            with self.subTest(bad=bad), tempfile.TemporaryDirectory() as d:
                self.write(d, dict(recording(), fetched_at=bad))
                checked, failed = encode.verify_recordings(d, DAY, DAY)
                self.assertEqual(checked, 1)
                self.assertEqual(len(failed), 1, failed)
                self.assertIn("fetch time", failed[0])

    def test_a_repeated_ticker_does_not_hide_a_reference_conflict_in_the_same_file(self):
        with tempfile.TemporaryDirectory() as d:
            bars = rows() + [dict(rows()[0])]
            self.write(d, dict(recording("universe"), bars=bars, tickers=[
                {"ticker": "A", "type": "CS"}, {"ticker": "A", "type": "ETF"}]))
            checked, failed = encode.verify_recordings(d, DAY, DAY)
            self.assertEqual(checked, 1)
            self.assertEqual(len(failed), 2, failed)
            self.assertIn("missing or repeated ticker", failed[0])
            self.assertIn("conflicting reference types for A", failed[1])

    def test_a_failed_bar_check_does_not_hide_other_problems_in_the_same_file(self):
        with tempfile.TemporaryDirectory() as d:
            self.write(d, dict(recording("universe"), adjusted=True, fetched_at="yesterday", tickers=[
                {"ticker": "A", "type": "CS"}, {"ticker": "A", "type": "ETF"}]))
            checked, failed = encode.verify_recordings(d, DAY, DAY)
            self.assertEqual(checked, 1)
            self.assertEqual(len(failed), 3, failed)
            self.assertIn("adjusted", failed[0])
            self.assertIn("fetch time", failed[1])
            self.assertIn("conflicting reference types for A", failed[2])

    def test_a_failed_bar_check_does_not_hide_a_bar_disagreement(self):
        # iter_sessions refuses both files of such a day, so the check names
        # both problems (manual, Market data, "Checking recordings before an
        # upgrade").
        with tempfile.TemporaryDirectory() as d:
            self.write(d, dict(recording(), adjusted=True))
            self.write(d, dict(recording("universe"), bars=rows()[:1]))
            checked, failed = encode.verify_recordings(d, DAY, DAY)
            self.assertEqual(checked, 2)
            self.assertEqual(len(failed), 2, failed)
            self.assertIn("adjusted", failed[0])
            self.assertIn("different bars", failed[1])

    def test_a_recording_that_is_not_a_bar_recording_is_named_once(self):
        with tempfile.TemporaryDirectory() as d:
            with open(os.path.join(d, "grouped_{}.json".format(DAY)), "w") as f:
                f.write(document(dict(recording(), bars="none"), sort=True))
            checked, failed = encode.verify_recordings(d, DAY, DAY)
            self.assertEqual((checked, len(failed)), (1, 1), failed)
            self.assertIn("list of bars", failed[0])

    def test_files_outside_the_span_are_not_read(self):
        before, after = DAY - dt.timedelta(days=1), DAY + dt.timedelta(days=1)
        with tempfile.TemporaryDirectory() as d:
            for day in (before, after):
                self.write(d, dict(recording(), session=str(day), adjusted=True), "grouped_{}.json".format(day))
            self.write(d, recording())
            self.assertEqual(encode.verify_recordings(d, DAY, DAY), (1, []))

    def test_every_session_without_a_recording_is_named(self):
        later = DAY + dt.timedelta(days=2)
        with tempfile.TemporaryDirectory() as d:
            self.write(d, recording())
            checked, failed = encode.verify_recordings(d, DAY, later)
            self.assertEqual(checked, 1)
            self.assertEqual(failed, ["no recording for trading day 2026-03-11",
                                      "no recording for trading day 2026-03-12"])
            encode.record_retraction(d, dt.date(2026, 3, 11), "test closure")
            self.assertEqual(encode.verify_recordings(d, DAY, later)[1],
                             ["no recording for trading day 2026-03-12"])

    def test_empty_or_wrong_folder_fails(self):
        with tempfile.TemporaryDirectory() as d:
            checked, failed = encode.verify_recordings(d, DAY, DAY)
            self.assertEqual(checked, 0)
            self.assertEqual(failed, ["no recording for trading day 2026-03-10"])
            with patch("sys.stdout"):
                self.assertEqual(cli.main(["verify", "--out", d, "--first", str(DAY), "--asof", str(DAY)]), 1)
            with patch("sys.stdout"):
                self.assertEqual(cli.main(["verify", "--out", os.path.join(d, "nowhere"),
                                           "--first", str(DAY), "--asof", str(DAY)]), 1)

    def test_a_span_without_a_session_is_refused(self):
        saturday, sunday = dt.date(2026, 3, 14), dt.date(2026, 3, 15)
        for first, last in ((DAY, DAY - dt.timedelta(days=1)), (saturday, sunday)):
            with self.subTest(first=first, last=last), tempfile.TemporaryDirectory() as d:
                self.write(d, recording())
                with self.assertRaises(steps.MissingData):
                    encode.verify_recordings(d, first, last)
                with patch("sys.stdout"), patch("sys.stderr"):
                    self.assertEqual(cli.main(["verify", "--out", d, "--first", str(first), "--asof", str(last)]), 1)

    def test_only_the_iso_file_name_is_read(self):
        with tempfile.TemporaryDirectory() as d:
            self.write(d, recording())
            self.write(d, dict(recording("universe"), adjusted=True), "universe_20260310.json")
            self.assertEqual(encode.verify_recordings(d, DAY, DAY), (1, []))

    def test_command_exit_status(self):
        with tempfile.TemporaryDirectory() as d:
            self.write(d, recording())
            with patch("sys.stdout") as out:
                self.assertEqual(cli.main(["verify", "--out", d, "--first", str(DAY), "--asof", str(DAY)]), 0)
            self.assertIn("1 recordings checked, 0 failed", "".join(c.args[0] for c in out.write.call_args_list))
            self.write(d, dict(recording("universe"), adjusted=True))
            with patch("sys.stdout") as out:
                self.assertEqual(cli.main(["verify", "--out", d, "--first", str(DAY), "--asof", str(DAY)]), 1)
            text = "".join(c.args[0] for c in out.write.call_args_list)
            self.assertIn("universe_2026-03-10.json", text)
            self.assertIn("2 recordings checked, 1 failed", text)
            with patch("sys.stderr"):
                self.assertEqual(cli.main(["verify", "--out", d]), 1)
