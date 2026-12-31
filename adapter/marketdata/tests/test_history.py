"""Tests for the bar history, corporate-action recording and adjustment.
Synthetic data only."""
import builtins
import datetime as dt
import hashlib
import io
import json
import os
import sys
import tempfile
import unittest
import weakref
from decimal import Decimal
from unittest import mock

from marketdata import adjust, encode, history, massive, record, steps
from marketdata.tests import backward_adjust
from marketdata.tests.test_marketdata import (LATER, NOW, bar, depth_boundary_document, grouped, make_client,
                                              nested_document, ny, write_depth_boundary_dividends)

D = dt.date


def put(directory, day, *rows):
    record.write(directory, {"kind": "grouped", "source": "massive", "session": day.isoformat(),
                             "fetched_at": "x", "adjusted": False, "bars": list(rows)})


class BackfillTest(unittest.TestCase):
    def test_one_session_at_the_start_of_the_calendar_stops_after_that_session(self):
        day = D(2022, 1, 3)
        for source in ("new", "existing", "concurrent"):
            with self.subTest(source=source), tempfile.TemporaryDirectory() as d:
                client, opener, _ = make_client(grouped(bar("A", day=day)))
                if source == "existing":
                    put(d, day, bar("A", day=day))
                elif source == "concurrent":
                    fetch = client.grouped

                    def racing_fetch(session):
                        put(d, session, bar("B", day=session))
                        return fetch(session)

                    client.grouped = racing_fetch
                got = history.backfill(client, d, asof=day, sessions=1, now=lambda: NOW)
                self.assertEqual(got, {"sessions": 1, "fetched": 1 if source == "new" else 0})
                self.assertEqual(len(opener.requests), 0 if source == "existing" else 1)
                rec = record.read(os.path.join(d, "grouped_2022-01-03.json"))
                self.assertEqual(rec["bars"][0]["T"], "B" if source == "concurrent" else "A")

    def test_records_one_request_per_session_and_skips_existing(self):
        with tempfile.TemporaryDirectory() as d:
            put(d, D(2026, 3, 26), bar("A", day=D(2026, 3, 26)))
            client, opener, _ = make_client(grouped(bar("A", 11)), grouped(bar("A", 12, day=D(2026, 3, 25))))
            got = history.backfill(client, d, asof=D(2026, 3, 27), sessions=3, now=lambda: NOW)
            self.assertEqual(len(opener.requests), 2)        # 03-27 and 03-25; 03-26 was on disk
            self.assertEqual(got["fetched"], 2)
            self.assertEqual(sorted(os.listdir(d)), ["grouped_2026-03-25.json", "grouped_2026-03-26.json",
                                                     "grouped_2026-03-27.json"])

    def test_a_calendar_holiday_costs_no_request_and_leaves_no_file(self):
        with tempfile.TemporaryDirectory() as d:
            client, opener, _ = make_client(grouped(bar("A", day=D(2026, 4, 2))),
                                            grouped(bar("A", day=D(2026, 4, 1))))
            history.backfill(client, d, asof=D(2026, 4, 3), sessions=2, now=lambda: LATER)   # Good Friday
            self.assertEqual(len(opener.requests), 2)
            self.assertFalse(os.path.exists(os.path.join(d, "grouped_2026-04-03.json")))

    def test_a_retracted_session_costs_no_request_and_is_not_counted(self):
        with tempfile.TemporaryDirectory() as d:
            client, opener, _ = make_client(grouped(bar("A")),
                                            grouped(bar("A", day=D(2026, 3, 25))))
            got = history.backfill(client, d, asof=D(2026, 3, 27), sessions=2, now=lambda: NOW,
                                   retracted={D(2026, 3, 26)})
            self.assertEqual(got, {"sessions": 2, "fetched": 2})
            self.assertEqual(len(opener.requests), 2)
            self.assertEqual(sorted(os.listdir(d)), ["grouped_2026-03-25.json", "grouped_2026-03-27.json"])

    def test_a_retracted_session_with_its_bars_recorded_stops_the_backfill(self):
        # A retraction of a day whose bars are recorded contradicts itself;
        # the backfill stops for a person before any request and leaves both
        # files in place (docs/manual/market-data.md, retractions).
        for kind in ("grouped", "universe"):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as d:
                held = os.path.join(d, "{}_2026-03-26.json".format(kind))
                with open(held, "w") as f:
                    f.write("{}")
                client, opener, _ = make_client(grouped(bar("A")))
                with self.assertRaises(history.Gap):
                    history.backfill(client, d, asof=D(2026, 3, 27), sessions=2, now=lambda: NOW,
                                     retracted={D(2026, 3, 26)})
                self.assertEqual(len(opener.requests), 0)
                self.assertEqual(sorted(os.listdir(d)), ["{}_2026-03-26.json".format(kind)])

    def test_an_empty_response_on_a_trading_day_records_nothing_and_is_retried_next_run(self):
        with tempfile.TemporaryDirectory() as d:
            client, _, _ = make_client(grouped(bar("A")), grouped())
            with self.assertRaises(history.MissingData):
                history.backfill(client, d, asof=D(2026, 3, 27), sessions=3, now=lambda: NOW)
            self.assertEqual(os.listdir(d), ["grouped_2026-03-27.json"])   # 03-26 not recorded
            client, opener, _ = make_client(grouped(bar("A", day=D(2026, 3, 26))),
                                            grouped(bar("A", day=D(2026, 3, 25))))
            history.backfill(client, d, asof=D(2026, 3, 27), sessions=3, now=lambda: NOW)
            self.assertIn("2026-03-26", opener.requests[0].full_url)

    def test_a_rerun_after_an_interruption_never_overwrites(self):
        with tempfile.TemporaryDirectory() as d:
            client, _, _ = make_client(grouped(bar("A", 1)), 403)
            with self.assertRaises(massive.MarketDataError):
                history.backfill(client, d, asof=D(2026, 3, 27), sessions=3, now=lambda: NOW)
            before = record.read(os.path.join(d, "grouped_2026-03-27.json"))
            client, opener, _ = make_client(grouped(bar("A", 2, day=D(2026, 3, 26))),
                                            grouped(bar("A", 3, day=D(2026, 3, 25))))
            history.backfill(client, d, asof=D(2026, 3, 27), sessions=3, now=lambda: NOW)
            self.assertEqual(record.read(os.path.join(d, "grouped_2026-03-27.json")), before)
            self.assertEqual(len(opener.requests), 2)


REUSED = D(2026, 3, 26)
DROP = object()


def grouped_rec(**fields):
    rec = {"kind": "grouped", "source": "massive", "session": REUSED.isoformat(), "fetched_at": "x",
           "adjusted": False, "bars": [bar("A", day=REUSED), bar("B", day=REUSED)]}
    rec.update(fields)
    return {k: v for k, v in rec.items() if v is not DROP}


def placed(directory, rec):
    """Records ``rec`` (whatever its kind and session) under the grouped name for REUSED."""
    scratch = os.path.join(directory, "scratch")
    path = record.write(scratch, rec)
    final = os.path.join(directory, "grouped_{}.json".format(REUSED.isoformat()))
    os.replace(path, final)
    os.rmdir(scratch)
    return final


def raw(directory, text):
    final = os.path.join(directory, "grouped_{}.json".format(REUSED.isoformat()))
    with open(final, "wb") as f:
        f.write(text if isinstance(text, bytes) else text.encode())
    return final


def document(rec, sha=None, record_first=True, sort=False):
    """A recording's document as text, optionally out of write's layout."""
    digest = sha or hashlib.sha256(record.canonical(rec).encode()).hexdigest()
    doc = {"record": rec, "sha256": digest} if record_first else {"sha256": digest, "record": rec}
    return json.dumps(doc, sort_keys=sort)


def tampered(directory, rec):
    path = placed(directory, rec)
    with open(path) as f:
        doc = json.load(f)
    doc["sha256"] = "0" * 64
    with open(path, "w") as f:
        json.dump(doc, f, sort_keys=True)
    return path


BAD_T = dict(bar("A", day=REUSED), t="1")
OTHER_DAY = bar("B", day=D(2026, 3, 25))

# Each file a backfill may find recorded under a grouped session's name.
GROUPED_FILES = {
    "good": lambda d: placed(d, grouped_rec()),
    "good, one bar": lambda d: placed(d, grouped_rec(bars=[bar("A", day=REUSED)])),
    "wrong kind": lambda d: placed(d, grouped_rec(kind="universe")),
    "wrong session": lambda d: placed(d, grouped_rec(session="2026-03-25")),
    "no kind": lambda d: raw(d, document(grouped_rec(kind=DROP), sort=True)),
    "empty bars": lambda d: placed(d, grouped_rec(bars=[])),
    "adjusted true": lambda d: placed(d, grouped_rec(adjusted=True)),
    "no adjusted": lambda d: placed(d, grouped_rec(adjusted=DROP)),
    "adjusted zero": lambda d: placed(d, grouped_rec(adjusted=0)),
    "bar with text t": lambda d: placed(d, grouped_rec(bars=[bar("A", day=REUSED), BAD_T])),
    "bar with float t": lambda d: placed(d, grouped_rec(bars=[dict(bar("A", day=REUSED), t=1.0)])),
    "bar with no t": lambda d: placed(d, grouped_rec(bars=[{"T": "A"}])),
    "bar not an object": lambda d: placed(d, grouped_rec(bars=[bar("A", day=REUSED), 7])),
    "bar out of range": lambda d: placed(d, grouped_rec(bars=[dict(bar("A", day=REUSED), t=10 ** 20)])),
    "bar on another day": lambda d: placed(d, grouped_rec(bars=[bar("A", day=REUSED), OTHER_DAY])),
    "two bad bars, first kept": lambda d: placed(d, grouped_rec(bars=[bar("A", day=REUSED), OTHER_DAY, BAD_T])),
    "wrong kind and a bad bar": lambda d: placed(d, grouped_rec(kind="universe", bars=[BAD_T])),
    "wrong session and a bad bar": lambda d: placed(d, grouped_rec(session="2026-03-25", bars=[OTHER_DAY])),
    "adjusted true and a bad bar": lambda d: placed(d, grouped_rec(adjusted=True, bars=[BAD_T])),
}

# These fail before the grouped session or its bars can be used.
CORRUPT_GROUPED_FILES = {
    "bar at decoder depth limit": lambda d: raw(d, depth_boundary_document(
        grouped_rec(bars=[bar("A", day=REUSED)]), "bars")),
    "field at decoder depth limit": lambda d: raw(d, depth_boundary_document(
        grouped_rec(bars=[bar("A", day=REUSED)]), "bars", "field")),
    "repeated bar field at decoder depth limit": lambda d: raw(d, depth_boundary_document(
        grouped_rec(bars=[bar("A", day=REUSED)]), "bars", "repeated")),
    "null bars": lambda d: raw(d, document(grouped_rec(bars=None), sort=True)),
    "no bars": lambda d: raw(d, document(grouped_rec(bars=DROP), sort=True)),
    "bars an object": lambda d: raw(d, document(grouped_rec(bars={"A": 1}), sort=True)),
    "bars a string": lambda d: raw(d, document(grouped_rec(bars="AB"), sort=True)),
    "corrupt digest": lambda d: tampered(d, grouped_rec()),
    "corrupt digest and a bad bar": lambda d: tampered(d, grouped_rec(bars=[BAD_T])),
    "corrupt digest and wrong kind": lambda d: tampered(d, grouped_rec(kind="universe")),
    "truncated": lambda d: raw(d, document(grouped_rec(), sort=True)[:-40]),
    "empty file": lambda d: raw(d, ""),
    "not utf-8": lambda d: raw(d, b"\xff\xfe{}"),
    "document a list": lambda d: raw(d, "[1, 2]"),
    "record not an object": lambda d: raw(d, document([1, 2])),
    "record a string": lambda d: raw(d, document("grouped")),
    "record null": lambda d: raw(d, document(None)),
    "digest first, good": lambda d: raw(d, document(grouped_rec(), record_first=False)),
    "digest first, bad bar": lambda d: raw(d, document(grouped_rec(bars=[OTHER_DAY]), record_first=False)),
    "digest first, wrong kind": lambda d: raw(d, document(grouped_rec(kind="universe"), record_first=False)),
    "fields out of order, good": lambda d: raw(d, document(dict(reversed(list(grouped_rec().items()))))),
    "fields out of order, bad bar": lambda d: raw(d, document(dict(reversed(list(
        grouped_rec(bars=[bar("A", day=REUSED), BAD_T]).items()))))),
    "fields out of order, adjusted true and a bad bar": lambda d: raw(d, document(dict(reversed(list(
        grouped_rec(adjusted=True, bars=[BAD_T]).items()))))),
    "repeated field": lambda d: raw(d, document(grouped_rec(), sort=True).replace(
        '"adjusted": false', '"adjusted": true, "adjusted": false')),
}
GROUPED_FILES.update(CORRUPT_GROUPED_FILES)


def outcome(call):
    try:
        return "accepted", call()
    except Exception as e:   # every refusal is compared by type and message
        return type(e), str(e)


class RecordingStreamTest(unittest.TestCase):
    def test_large_unfinished_row_and_renamed_rows_stop_at_the_value_bound(self):
        for body in ('{"record":{"rows":["' + "x" * (4 << 20),
                     document({"rowz": ["x" * 1024] * 4096}, sort=True)):
            with self.subTest(prefix=body[:20]), tempfile.TemporaryDirectory() as d:
                path = raw(d, body)
                header = {}
                with mock.patch.object(record._Text, "_more", autospec=True, side_effect=record._Text._more) as more:
                    with self.assertRaisesRegex(record.Corrupt, "value.*1048576 bytes") as caught:
                        list(record.iter_rows(path, header))
                    self.assertLessEqual(more.call_count, (1 << 20) // record.CHUNK + 1)
                self.assertIsInstance(caught.exception.__cause__, ValueError)
                self.assertEqual(header, {})

    def test_split_value_never_retries_the_accumulated_text_per_chunk(self):
        row = {"a": [None, "", 'a\\"[},]' * 5000, True, -1.3e-17]}
        body = document({"rows": [row, None, [], {}, ""]}, sort=True)
        decode = record._DECODER.raw_decode
        attempts = []

        def count(text, idx=0):
            attempts.append(len(text) - idx)
            return decode(text, idx)

        with tempfile.TemporaryDirectory() as d, mock.patch.object(record, "CHUNK", 127), \
                mock.patch.object(record._DECODER, "raw_decode", count):
            self.assertEqual(list(record.iter_rows(raw(d, body), {})), [row, None, [], {}, ""])
            self.assertLessEqual(sum(attempts), len(body) + 12 * record.CHUNK)

    def test_value_and_combined_header_bounds_count_encoded_bytes(self):
        for target in ("value", "header"):
            for extra in ("", "x"):
                with self.subTest(target=target, extra=extra), tempfile.TemporaryDirectory() as d:
                    if target == "value":
                        rec = {"rows": ["é" * ((1 << 19) - 1) + extra]}
                    else:
                        # Two quoted keys and their quoted values total 64 KiB before the extra byte.
                        rec = {"a": "x" * 32763, "rows": [], "z": "y" * 32763 + extra}
                    path = raw(d, document(rec, sort=True).replace(r"\u00e9", "é"))
                    header = {}
                    if extra:
                        with self.assertRaisesRegex(record.Corrupt, target):
                            list(record.iter_rows(path, header))
                        self.assertEqual(header, {})
                    else:
                        self.assertEqual(list(record.iter_rows(path, header)), rec.pop("rows"))
                        self.assertEqual(header, rec)

    def test_changed_open_recording_never_publishes_its_header(self):
        scan = record.nested_deeper_than_stream_depth
        for change in ("append", "mtime", "during decode"):
            with self.subTest(change=change), tempfile.TemporaryDirectory() as d:
                body = document({"kind": "splits", "rows": [1, 2]}, sort=True)
                if change == "append":
                    body = nested_document({"kind": "splits", "rows": [{}]}, "rows", 65)
                path = raw(d, body.split('{"extra"')[0] if change == "append" else body)
                before = os.stat(path)

                def touch():
                    os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns - 2000000000))

                def change_after_scan(f):
                    deep = scan(f)
                    if change == "append":
                        with open(path, "a") as out:
                            out.write(body[before.st_size:])
                    elif change == "mtime":
                        touch()
                    return deep

                header, seen = {"prior": True}, []
                with mock.patch.object(record, "nested_deeper_than_stream_depth", change_after_scan):
                    rows = record.iter_rows(path, header)
                    with self.assertRaisesRegex(record.Corrupt, "changed"):
                        if change == "during decode":
                            self.assertEqual(next(rows), 1)
                            touch()
                        seen.extend(rows)
                if change == "append":
                    self.assertEqual(seen, [])
                self.assertEqual(header, {"prior": True})

    def check_refusal(self, path, reason):
        checks = (("verify", lambda: record.verify(path, "bars")),
                  ("reuse", lambda: history.read_grouped(path, REUSED)),
                  ("grouped", lambda: history.verify_grouped(path, REUSED)),
                  ("replay", lambda: list(record.iter_rows(path, {}, "bars"))),
                  ("stream", lambda: list(record.stream_checked(path, {}, "bars"))))
        for name, check in checks:
            with self.subTest(reader=name), mock.patch.object(record, "read_open", wraps=record.read_open) as whole:
                with self.assertRaises(record.Corrupt) as caught:
                    check()
                whole.assert_not_called()
                self.assertIn(path, str(caught.exception))
                self.assertRegex(str(caught.exception), reason)

    def test_corrupt_recordings_never_retry_whole(self):
        rec = grouped_rec()
        text = document(rec, sort=True)
        prefix = text.split('"sha256":')[0] + '"sha256":'
        cases = (
            ("null digest", prefix + "null}", "sha256"),
            ("numeric digest", prefix + "42}", "sha256"),
            ("object digest", prefix + "{}}", "sha256"),
            ("wrong digest", document(rec, sha="0" * 64, sort=True), "digest"),
            ("first token", "!", "expected"),
            ("first bar", text.replace('"bars": [', '"bars": [tru!,'), "JSON"),
            ("later bar", text.replace('}, {', '}, !, {'), "JSON"),
            ("digest first", document(rec, record_first=False), "record"),
            ("unordered fields", document(rec), "order"),
            ("repeated field", text.replace('"adjusted":', '"adjusted": true, "adjusted":'), "repeated"),
            ("repeated bar field", text.replace('"T":', '"T": "other", "T":'), "repeated"),
            ("unordered bar", document(grouped_rec(bars=[dict(t=1, T="A")]), sort=True)
             .replace('"T": "A", "t": 1', '"t": 1, "T": "A"'), "order"),
            ("not an object", document([1, 2]), "object"),
            ("missing bars", document(grouped_rec(bars=DROP), sort=True), "bars"),
            ("null bars", document(grouped_rec(bars=None), sort=True), "bars"),
            ("deep", nested_document(grouped_rec(), "bars", record.STREAM_DEPTH + 1), "64"),
            ("invalid UTF-8", text.encode() + b"\xff", "UTF-8"),
        )
        for name, body, reason in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as d:
                self.check_refusal(raw(d, body), reason)

    def test_swapping_after_a_row_cannot_append_rows_from_a_second_file(self):
        with tempfile.TemporaryDirectory() as d:
            path = raw(d, '{"record":{"rows":[1]},"sha256":null}')
            other = record.write(d, {"kind": "splits", "session": "2026-03-26", "rows": [2]})
            header = {}
            rows = record.iter_rows(path, header)
            self.assertEqual(next(rows), 1)
            os.replace(other, path)
            with self.assertRaisesRegex(record.Corrupt, "sha256"):
                next(rows)
            self.assertEqual(header, {})

    def test_scan_and_replay_use_the_same_open_file(self):
        with tempfile.TemporaryDirectory() as d:
            path = raw(d, document({"rows": [1]}, sort=True))
            other = record.write(d, {"kind": "splits", "session": "2026-03-26", "rows": [2]})
            scan = record.nested_deeper_than_stream_depth

            def swap(*args):
                deep = scan(*args)
                os.replace(other, path)
                return deep

            with mock.patch.object(record, "nested_deeper_than_stream_depth", swap):
                self.assertEqual(list(record.iter_rows(path, {})), [1])

    def test_exact_limit_streams_and_over_limit_is_refused_before_reading(self):
        with tempfile.TemporaryDirectory() as d:
            rec = grouped_rec(label="café", ratio=-1.25e-10)
            path = record.write(d, rec)
            size = os.path.getsize(path)
            with mock.patch.object(massive, "MAX_PAGED_BYTES", size), mock.patch.object(record, "CHUNK", 1), \
                    mock.patch.object(record, "read_open", side_effect=AssertionError("read whole")):
                history.verify_grouped(path, REUSED)
                record.verify(path, "bars")
                header = {}
                self.assertEqual(list(record.iter_rows(path, header, "bars")), rec.pop("bars"))
                self.assertEqual(header, rec)
            with mock.patch.object(massive, "MAX_PAGED_BYTES", size - 1), \
                    mock.patch.object(record, "nested_deeper_than_stream_depth", side_effect=AssertionError("scanned")):
                self.check_refusal(path, "{} bytes".format(size - 1))

    def test_growth_after_fstat_stops_one_byte_past_the_cap(self):
        fstat = os.fstat

        def grow(fd):
            before = fstat(fd)
            with open(path, "ab") as f:
                f.write(b" " * 4096)
            self.reader = os.fdopen(os.dup(fd), "rb", buffering=0)
            self.addCleanup(self.reader.close)
            return before

        with tempfile.TemporaryDirectory() as d:
            path = record.write(d, grouped_rec())
            limit = os.path.getsize(path)
            with mock.patch.object(massive, "MAX_PAGED_BYTES", limit), mock.patch.object(os, "fstat", grow):
                with self.assertRaisesRegex(record.Corrupt, "{} bytes".format(limit)):
                    history.verify_grouped(path, REUSED)
                self.assertEqual(self.reader.tell(), limit + 1)

    def test_bad_tokens_and_unordered_fields_stop_in_the_first_parser_chunk(self):
        self.addCleanup(sys.set_int_max_str_digits, sys.get_int_max_str_digits())
        sys.set_int_max_str_digits(4300)
        for token in ("!", "tru!", '{"x":!', "{!", r'"\q', "9" * 4301):
            for earlier in ("", "1,"):
                body = '{"record":{"rows":[' + earlier + token
                with self.subTest(token=token[:8], earlier=earlier):
                    self.assert_refused_in_first_chunk(body)
        self.assert_refused_in_first_chunk('{"record":{"session":"x","rows":[')

    def assert_refused_in_first_chunk(self, body):
        with tempfile.TemporaryDirectory() as d:
            path = raw(d, body + " " * (2 * record.CHUNK))
            with mock.patch.object(record, "read_open", side_effect=AssertionError("read whole")), \
                    mock.patch.object(record._Text, "_more", autospec=True, side_effect=record._Text._more) as more:
                with self.assertRaises(record.Corrupt):
                    list(record.iter_rows(path, {}))
                more.assert_called_once()

    def test_numeric_header_streams_across_fraction_and_exponent_splits(self):
        for token in ("1.25", "1e+25", "1e-25", "-0", "-1.5", "-1e-5", "-Infinity"):
            with tempfile.TemporaryDirectory() as d:
                number = json.loads(token)
                text = document({"ratio": number, "rows": []}, sort=True).replace(json.dumps(number), token, 1)
                path = raw(d, text)
                start = text.index(token)
                for split in range(1, len(token) + 1):
                    with self.subTest(token=token, split=split), mock.patch.object(record, "CHUNK", start + split), \
                            mock.patch.object(record, "read_open", side_effect=AssertionError("read whole")):
                        self.assertIsNone(record.verify(path))


class GroupedReuseCheckTest(unittest.TestCase):
    """Backfill must reject corrupt streams before checking the session and its bars."""

    def test_invalid_bar_stops_retention_but_digest_still_takes_precedence(self):
        class Bar(dict):
            pass

        stream = record.stream_checked
        rec = grouped_rec(bars=[{}] * 1024)
        for sha, error, reason in ((None, steps.MissingData, "bar 0"), ("0" * 64, record.Corrupt, "digest")):
            with self.subTest(sha=sha), tempfile.TemporaryDirectory() as d:
                path = raw(d, document(rec, sha=sha, sort=True))
                live = weakref.WeakValueDictionary()
                peak = 0

                def tracked(*args, **kwargs):
                    nonlocal peak
                    for i, row in enumerate(stream(*args, **kwargs)):
                        item = Bar(row)
                        live[i] = item
                        peak = max(peak, len(live))
                        yield item

                with mock.patch.object(record, "stream_checked", tracked):
                    with self.assertRaisesRegex(error, reason):
                        history.read_grouped(path, REUSED)
                self.assertLessEqual(peak, 2)

    def expected(self, directory, name):
        path = GROUPED_FILES[name](directory)
        if name in CORRUPT_GROUPED_FILES:
            with self.assertRaises(record.Corrupt) as refused:
                list(record.iter_rows(path, {}, "bars"))
            return record.Corrupt, str(refused.exception)
        kind, value = outcome(lambda: history.read_grouped(path, REUSED))
        return (kind, None) if kind == "accepted" else (kind, value)

    def test_the_cases_cover_acceptance_and_every_refusal(self):
        kinds = {}
        for name in GROUPED_FILES:
            with tempfile.TemporaryDirectory() as d:
                kinds[name] = self.expected(d, name)[0]
        for name in ("bar", "field", "repeated bar field"):
            self.assertIs(kinds[name + " at decoder depth limit"], record.Corrupt)
        self.assertEqual(set(kinds.values()), {"accepted", record.Corrupt, steps.MissingData, history.Gap})

    def test_both_engines_and_upgrade_check_refuse_the_same_grouped_layouts(self):
        rec = grouped_rec(fetched_at="2026-03-26T21:05:00Z")
        text = document(rec, sort=True)
        identity = encode.Identity("hash", "synthetic", "run")
        for body, reason in (
                (text.replace('"adjusted":', '"adjusted": true, "adjusted":'), "repeated"),
                (nested_document(rec, "bars", 65), "64"),
                (text, "bytes")):
            with self.subTest(reason=reason), tempfile.TemporaryDirectory() as d, \
                    mock.patch.object(massive, "MAX_PAGED_BYTES", len(body) - (reason == "bytes")):
                path = raw(d, body)
                checks = {
                    "backfill": lambda: history.verify_grouped(path, REUSED),
                    "reuse": lambda: history.read_grouped(path, REUSED),
                    "boost": lambda: encode.encode(d, REUSED, REUSED, identity, required=["A"], engine="boost"),
                    "momentum": lambda: encode.encode(d, REUSED, REUSED, identity, required=["A"], ranker=mock.Mock()),
                }
                for reader, check in checks.items():
                    with self.subTest(reader=reader), self.assertRaisesRegex(record.Corrupt, reason):
                        check()
                count, failed = encode.verify_recordings(d, REUSED, REUSED)
                self.assertEqual(count, 1)
                self.assertEqual(len(failed), 1)
                self.assertRegex(failed[0], "Corrupt.*" + reason)

    def test_valid_grouped_readers_never_use_the_whole_reader(self):
        rec = grouped_rec(fetched_at="2026-03-26T21:05:00Z")
        with tempfile.TemporaryDirectory() as d, mock.patch.object(record, "read_open", side_effect=AssertionError):
            path = raw(d, document(rec, sort=True))
            self.assertEqual(history.read_grouped(path, REUSED), rec)
            self.assertEqual(encode.verify_recordings(d, REUSED, REUSED), (1, []))
            for listing in (None, encode.list_recordings(d)):
                self.assertEqual(len(list(encode.iter_sessions(d, REUSED, REUSED, listing=listing))), 1)

    def test_grouped_listing_checks_the_open_file_even_when_its_name_is_replaced(self):
        rec = grouped_rec(fetched_at="2026-03-26T21:05:00Z")
        with tempfile.TemporaryDirectory() as d:
            path = raw(d, document(rec, sort=True))
            listing = encode.list_recordings(d)
            other = os.path.join(d, "other")
            with open(other, "w") as f:
                f.write("null")
            fstat = os.fstat

            def replace_once(fd):
                if os.path.exists(other):
                    os.replace(other, path)
                return fstat(fd)

            with mock.patch.object(os, "fstat", replace_once), mock.patch.object(
                    record, "read_open", side_effect=AssertionError("read whole")):
                self.assertEqual(len(list(encode.iter_sessions(d, REUSED, REUSED, listing=listing))), 1)
            with self.assertRaisesRegex(encode.Conflict, "changed"):
                list(encode.iter_sessions(d, REUSED, REUSED, listing=listing))

    def test_verify_grouped_refuses_beyond_64_levels_or_a_repeated_field(self):
        for where in ("row", "field", "repeated"):
            for levels in (64, 65):
                with self.subTest(where=where, levels=levels), tempfile.TemporaryDirectory() as d:
                    path = raw(d, nested_document(grouped_rec(bars=[bar("A", day=REUSED)]), "bars", levels, where))
                    if levels == 64 and where != "repeated":
                        self.assertIsNotNone(history.read_grouped(path, REUSED))
                    else:
                        with self.assertRaises(record.Corrupt):
                            history.read_grouped(path, REUSED)
                    with mock.patch.object(history, "read_grouped", wraps=history.read_grouped) as read, \
                            mock.patch.object(record, "nested_deeper_than_stream_depth",
                                              wraps=record.nested_deeper_than_stream_depth) as scan:
                        if levels == 64 and where != "repeated":
                            self.assertIsNone(history.verify_grouped(path, REUSED))
                        else:
                            with self.assertRaises(record.Corrupt):
                                history.verify_grouped(path, REUSED)
                        scan.assert_called_once()
                        read.assert_not_called()

    def test_verify_grouped_checks_the_stream_before_the_bars(self):
        for name in GROUPED_FILES:
            with self.subTest(name), tempfile.TemporaryDirectory() as d:
                want = self.expected(d, name)
                path = os.path.join(d, "grouped_2026-03-26.json")
                got = outcome(lambda: history.verify_grouped(path, REUSED))
                self.assertEqual((got[0], None if got[0] == "accepted" else got[1]), want)

    def test_a_backfill_finding_the_session_on_disk_checks_the_stream_before_the_bars(self):
        for name in GROUPED_FILES:
            with self.subTest(name), tempfile.TemporaryDirectory() as d:
                want = self.expected(d, name)
                client, opener, _ = make_client()
                got = outcome(lambda: history.backfill(client, d, asof=REUSED, sessions=1, now=lambda: NOW))
                self.assertEqual(len(opener.requests), 0)
                if want[0] == "accepted":
                    self.assertEqual(got, ("accepted", {"sessions": 1, "fetched": 0}))
                else:
                    self.assertEqual(got, want)

    def test_a_backfill_losing_the_race_to_another_job_checks_the_stream_before_the_bars(self):
        for name in GROUPED_FILES:
            with self.subTest(name), tempfile.TemporaryDirectory() as d:
                want = self.expected(d, name)
                os.remove(os.path.join(d, "grouped_2026-03-26.json"))
                client, opener, _ = make_client(grouped(bar("Z", day=REUSED)))
                fetch = client.grouped

                def racing_fetch(session):
                    GROUPED_FILES[name](d)   # the other job's recording lands between the check and the write
                    return fetch(session)

                client.grouped = racing_fetch
                got = outcome(lambda: history.backfill(client, d, asof=REUSED, sessions=1, now=lambda: NOW))
                self.assertEqual(len(opener.requests), 1)
                if want[0] == "accepted":
                    self.assertEqual(got, ("accepted", {"sessions": 1, "fetched": 0}))
                else:
                    self.assertEqual(got, want)


class LoadTest(unittest.TestCase):
    def test_load_returns_sessions_in_order_skipping_calendar_holidays(self):
        with tempfile.TemporaryDirectory() as d:
            put(d, D(2026, 4, 2), bar("A", 2))
            put(d, D(2026, 4, 6), bar("A", 3))
            h = backward_adjust.load(d, D(2026, 4, 2), D(2026, 4, 6))   # Good Friday and the weekend have no file
            self.assertEqual([s for s, _ in h], [D(2026, 4, 2), D(2026, 4, 6)])

    def test_a_recording_with_no_bars_on_a_trading_day_is_a_gap(self):
        with tempfile.TemporaryDirectory() as d:
            put(d, D(2026, 4, 2))
            with self.assertRaises(history.Gap):
                backward_adjust.load(d, D(2026, 4, 2), D(2026, 4, 2))

    def test_a_missing_weekday_is_a_gap(self):
        with tempfile.TemporaryDirectory() as d:
            put(d, D(2026, 4, 1), bar("A"))
            put(d, D(2026, 4, 6), bar("A"))
            with self.assertRaises(history.Gap) as cm:
                backward_adjust.load(d, D(2026, 4, 1), D(2026, 4, 6))
            self.assertIn("2026-04-02", str(cm.exception))


DIVIDEND_WINDOW_CASES = (
    ("matching", "dividends", "2026-03-01", "2026-03-27"),
    ("kind", "splits", "2026-03-01", "2026-03-27"),
    ("from", "dividends", "2026-02-01", "2026-03-27"),
    ("session", "dividends", "2026-03-01", "2026-03-20"),
)


class ActionsTest(unittest.TestCase):
    def test_depth_includes_the_document_before_install_and_on_restart(self):
        for depth in (64, 65):
            with self.subTest(depth=depth), tempfile.TemporaryDirectory() as d:
                extra = None
                for _ in range(depth - 4):
                    extra = [extra]
                split = dict(id="S", ticker="A", execution_date=str(REUSED), split_from=1, split_to=2, extra=extra)
                client, _, _ = make_client(dict(status="OK", results=[split]), dict(status="OK", results=[]))
                if depth == 65:
                    # The row's 62 containers are refused as it is spooled,
                    # before the install's own depth check would see the file.
                    with mock.patch.object(os, "link", wraps=os.link) as link, self.assertRaisesRegex(
                            ValueError, "row nesting exceeds {} containers".format(record.MAX_DEPTH)):
                        history.record_actions(client, REUSED, REUSED, d, now=lambda: NOW)
                    link.assert_not_called()
                    self.assertEqual(os.listdir(d), [])
                    split.pop("extra")
                    client, _, _ = make_client(dict(status="OK", results=[split]), dict(status="OK", results=[]))
                paths = history.record_actions(client, REUSED, REUSED, d, now=lambda: NOW)
                self.assertEqual(list(record.iter_rows(paths[0], {})), [split])
                with self.assertRaises(record.AlreadyRecorded):
                    history.record_actions(None, REUSED, REUSED, d, now=lambda: NOW)

    def test_splits_and_dividends_are_fetched_by_date_and_paginated_and_recorded(self):
        with tempfile.TemporaryDirectory() as d:
            first = dict(id="SA", ticker="A", execution_date="2026-03-10", split_from=1, split_to=2)
            second = dict(id="SB", ticker="B", execution_date="2026-03-11", split_from=10, split_to=1)
            sp = {"status": "OK", "count": 1, "results": [first],
                  "next_url": "https://api.massive.com/v3/reference/splits?cursor=2"}
            sp2 = {"status": "OK", "count": 1, "results": [second]}
            dv = {"status": "OK", "results": [dict(id="DA", ticker="A", ex_dividend_date="2026-03-12",
                                                   currency="USD", cash_amount=0.5)]}
            client, opener, _ = make_client(sp, sp2, dv)
            paths = history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertEqual(len(paths), 2)
            self.assertIn("execution_date.gte=2026-03-01", opener.requests[0].full_url)
            self.assertIn("ex_dividend_date.lte=2026-03-27", opener.requests[2].full_url)
            self.assertEqual(record.read(paths[0])["rows"], [first, second])
            with self.assertRaises(record.AlreadyRecorded):
                history.record_actions(make_client(sp, sp2, dv)[0], D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)

    def test_bulk_actions_keep_bad_rows_but_only_refuse_them_for_the_requested_ticker(self):
        day = D(2026, 3, 27)
        split = dict(ticker="AAA", execution_date=str(day), split_from=1, split_to=2)
        dividend = dict(id="D", ticker="AAA", ex_dividend_date=str(day), cash_amount=None)
        with tempfile.TemporaryDirectory() as d:
            client, _, _ = make_client(dict(status="OK", results=[split]), dict(status="OK", results=[dividend]))
            paths = history.record_actions(client, day, day, d, now=lambda: NOW)
            for kind, path, row, field in (("splits", paths[0], split, "id"),
                                           ("dividends", paths[1], dividend, "cash_amount")):
                with self.subTest(kind=kind):
                    self.assertEqual(record.read(path)["rows"], [row])
                    self.assertEqual(history.load_actions(d, kind, day, day, tickers={"BBB"}), [])
                    with self.assertRaises(history.ConflictingActions) as caught:
                        history.load_actions(d, kind, day, day, tickers={"AAA"})
                    self.assertIn("AAA", str(caught.exception))
                    self.assertIn(field, str(caught.exception))

    def test_a_requested_action_needs_its_date_and_numeric_fields(self):
        day = D(2026, 3, 27)
        split = dict(id="S", ticker="AAA", execution_date=str(day), split_from=1, split_to=2)
        dividend = dict(id="D", ticker="AAA", ex_dividend_date=str(day), cash_amount=1)
        for kind, row, field, value in (("splits", split, "execution_date", "bad"),
                                        ("splits", split, "split_from", True),
                                        ("splits", split, "split_to", None),
                                        ("dividends", dividend, "ex_dividend_date", "2026-02-30"),
                                        ("dividends", dividend, "cash_amount", "1")):
            with self.subTest(field=field), tempfile.TemporaryDirectory() as d:
                bad = dict(row, **{field: value})
                write_window(d, kind, str(day), str(day), [bad])
                self.assertEqual(history.load_actions(d, kind, day, day, tickers={"BBB"}), [])
                with self.assertRaises(history.ConflictingActions) as caught:
                    history.load_actions(d, kind, day, day, tickers={"AAA"})
                self.assertIn("AAA", str(caught.exception))
                self.assertIn(field, str(caught.exception))

    def test_an_unusable_ticker_cannot_be_excluded_by_a_filter(self):
        day = D(2026, 3, 27)
        for ticker in (None, "", [], {}):
            with self.subTest(ticker=ticker), tempfile.TemporaryDirectory() as d:
                row = dict(id="D", ticker=ticker, ex_dividend_date=str(day), cash_amount=1)
                write_window(d, "dividends", str(day), str(day), [row])
                with self.assertRaisesRegex(history.ConflictingActions, "ticker"):
                    history.load_actions(d, "dividends", day, day, tickers={"AAA"})

    def test_load_actions_refuses_a_repeated_field_at_the_decoder_depth_limit(self):
        day = D(2026, 3, 2)
        with tempfile.TemporaryDirectory() as d:
            write_depth_boundary_dividends(d, day)
            with self.assertRaises(record.Corrupt) as refused:
                history.load_actions(d, "dividends", day, day)
            self.assertIn("64", str(refused.exception))

    def test_load_actions_requires_the_kind_and_window_in_the_file_name(self):
        dividend = dict(id="DA", ticker="A", ex_dividend_date="2026-03-12", currency="USD", cash_amount=0.5)
        split = dict(id="SA", ticker="A", execution_date="2026-03-10", split_from=1, split_to=2)
        day = D(2026, 3, 12)
        for field, kind, first, last in DIVIDEND_WINDOW_CASES:
            with self.subTest(field=field), tempfile.TemporaryDirectory() as d, \
                    tempfile.TemporaryDirectory() as elsewhere:
                destination = os.path.join(d, "dividends_2026-03-01_2026-03-27.json")
                other = write_window(elsewhere, kind, first, last, [split if kind == "splits" else dividend])
                os.link(other, destination)
                if field == "matching":
                    self.assertEqual(history.load_actions(d, "dividends", day, day), [dividend])
                else:
                    with self.assertRaises(record.Corrupt) as cm:
                        history.load_actions(d, "dividends", day, day)
                    self.assertIn(destination, str(cm.exception))

    def test_load_actions_refuses_a_row_that_is_not_an_object_as_corrupt(self):
        for tickers in (None, {"A"}):
            with self.subTest(tickers=tickers), tempfile.TemporaryDirectory() as d:
                path = write_window(d, "dividends", "2026-03-01", "2026-03-27", [None])
                with self.assertRaises(record.Corrupt) as refused:
                    history.load_actions(d, "dividends", D(2026, 3, 1), D(2026, 3, 27), tickers=tickers)
                self.assertIn(path, str(refused.exception))

    def test_load_actions_refuses_a_misnamed_window_before_reporting_a_row_conflict(self):
        dividend = dict(id="DA", ticker="A", ex_dividend_date="2026-03-12", currency="USD", cash_amount=0.5)
        with tempfile.TemporaryDirectory() as d, tempfile.TemporaryDirectory() as elsewhere:
            destination = os.path.join(d, "dividends_2026-03-01_2026-03-27.json")
            other = write_window(elsewhere, "dividends", "2026-02-01", "2026-03-27",
                                 [dividend, dict(dividend, cash_amount=1)])
            os.link(other, destination)
            with self.assertRaises(record.Corrupt) as cm:
                history.load_actions(d, "dividends", D(2026, 3, 1), D(2026, 3, 27))
            self.assertIn(destination, str(cm.exception))

    def test_load_actions_merges_recordings(self):
        with tempfile.TemporaryDirectory() as d:
            for ticker, a, b in (("A", "2026-01-01", "2026-02-01"), ("B", "2026-02-02", "2026-03-01")):
                split = dict(id="S" + ticker, ticker=ticker, execution_date=b, split_from=1, split_to=2)
                write_window(d, "splits", a, b, [split])
            write_window(d, "dividends", "2026-01-01", "2026-03-01",
                         [dict(id="DC", ticker="C", ex_dividend_date="2026-02-02", cash_amount=1)])
            got = history.load_actions(d, "splits", D(2026, 1, 1), D(2026, 3, 1))
            self.assertEqual([r["ticker"] for r in got], ["A", "B"])

    def test_an_action_in_overlapping_windows_counts_once(self):
        split = {"id": "S1", "ticker": "A", "execution_date": "2026-03-04", "split_from": 1, "split_to": 2}
        div = {"id": "D1", "ticker": "A", "ex_dividend_date": "2026-03-05", "currency": "USD", "cash_amount": 1.0}
        with tempfile.TemporaryDirectory() as d:
            write_window(d, "splits", "2026-01-01", "2026-03-20", [split])
            write_window(d, "splits", "2026-01-02", "2026-03-23", [dict(split)])
            write_window(d, "dividends", "2026-01-01", "2026-03-20", [div])
            write_window(d, "dividends", "2026-01-02", "2026-03-23", [dict(div)])
            splits = history.load_actions(d, "splits", D(2026, 3, 2), D(2026, 3, 23))
            divs = history.load_actions(d, "dividends", D(2026, 3, 2), D(2026, 3, 23))
            self.assertEqual(splits, [split])
            self.assertEqual(divs, [div])
            h = hist(*zip(DAYS, [100.0, 100.0, 50.0, 50.0]))
            out = [c for _, c in backward_adjust.adjusted_closes(h, "A", splits, divs)]
            self.assertEqual([round(c, 9) for c in out], [49.0, 49.0, 49.0, 50.0])   # 0.5 once, 0.98 once

    def test_an_action_row_without_an_id_is_refused_naming_kind_and_window(self):
        rows = {"splits": {"ticker": "A", "execution_date": "2026-03-04", "split_from": 1, "split_to": 2},
                "dividends": {"ticker": "A", "ex_dividend_date": "2026-03-05", "cash_amount": 1.0}}
        for kind, row in rows.items():
            for identity in ({}, {"id": None}, {"id": ""}, {"id": " "}, {"id": "\t"},
                             {"id": 42}, {"id": True}, {"id": False}, {"id": []},
                             {"id": ["bad"]}, {"id": {}}, {"id": {"bad": 1}}):
                with self.subTest(kind=kind, identity=identity), tempfile.TemporaryDirectory() as d:
                    write_window(d, kind, "2026-01-01", "2026-03-20", [dict(row, **identity)])
                    with self.assertRaises(history.ConflictingActions) as caught:
                        history.load_actions(d, kind, D(2026, 1, 1), D(2026, 3, 20))
                    self.assertEqual(str(caught.exception),
                                     "{} row without an id in the window 2026-01-01 to 2026-03-20 "
                                     "(ticker A)".format(kind))

    def test_a_nonblank_string_id_is_kept_verbatim(self):
        row = {"id": " D1\t", "ticker": "SPY", "ex_dividend_date": "2026-03-05", "cash_amount": 1.0}
        with tempfile.TemporaryDirectory() as d:
            write_window(d, "dividends", "2026-01-01", "2026-03-20", [row])
            self.assertEqual(history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 20)), [row])

    def test_an_id_less_dividend_for_an_unrequested_ticker_is_ignored_only_with_a_filter(self):
        spy = {"id": "D1", "ticker": "SPY", "ex_dividend_date": "2026-03-05", "cash_amount": 1.0}
        other = {"ticker": "A", "ex_dividend_date": "2026-03-05", "cash_amount": 2.0}
        with tempfile.TemporaryDirectory() as d:
            write_window(d, "dividends", "2026-01-01", "2026-03-20", [other, spy])
            self.assertEqual(history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 20),
                                                  tickers={"SPY"}), [spy])
            with self.assertRaises(history.ConflictingActions):
                history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 20))

    def test_an_id_less_row_with_a_requested_or_unknown_ticker_refuses_a_filtered_read(self):
        for ticker in ({"ticker": "SPY"}, {}, {"ticker": None}, {"ticker": 42},
                       {"ticker": True}, {"ticker": []}, {"ticker": {}},
                       {"ticker": ""}, {"ticker": " "}, {"ticker": "\t"}):
            with self.subTest(ticker=ticker), tempfile.TemporaryDirectory() as d:
                row = dict(ticker, ex_dividend_date="2026-03-05", cash_amount=1.0)
                write_window(d, "dividends", "2026-01-01", "2026-03-20", [row])
                with self.assertRaises(history.ConflictingActions):
                    history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 20), tickers={"SPY"})

    def test_two_id_less_copies_of_one_dividend_are_refused_not_both_returned(self):
        first = {"ticker": "A", "ex_dividend_date": "2026-03-05", "cash_amount": 1.0,
                 "declaration_date": "2026-02-01"}
        with tempfile.TemporaryDirectory() as d:
            write_window(d, "dividends", "2026-01-01", "2026-03-20", [first])
            write_window(d, "dividends", "2026-01-02", "2026-03-23", [dict(first, declaration_date="2026-02-02")])
            with self.assertRaises(history.ConflictingActions):
                history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 23))

    def test_conflicting_copies_of_one_action_are_refused(self):
        with tempfile.TemporaryDirectory() as d:
            write_window(d, "dividends", "2026-01-01", "2026-03-20",
                         [{"id": "D1", "ticker": "A", "ex_dividend_date": "2026-03-05", "currency": "USD", "cash_amount": 1.0}])
            write_window(d, "dividends", "2026-01-02", "2026-03-23",
                         [{"id": "D1", "ticker": "A", "ex_dividend_date": "2026-03-05", "currency": "USD", "cash_amount": 1.5}])
            with self.assertRaises(history.ConflictingActions):
                history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 23))

    def test_dividend_date_revisions_keep_the_first_copy(self):
        first = {"id": "D1", "ticker": "A", "ex_dividend_date": "2026-03-05", "currency": "USD", "cash_amount": 1.0,
                 "declaration_date": "2026-02-01", "record_date": "2026-03-06", "pay_date": "2026-03-20"}
        for changes in ({"declaration_date": "2026-02-02"},
                        {"record_date": "2026-03-09", "pay_date": "2026-03-23"}):
            with self.subTest(changes=changes), tempfile.TemporaryDirectory() as d:
                write_window(d, "dividends", "2026-01-01", "2026-03-20", [first])
                write_window(d, "dividends", "2026-01-02", "2026-03-23", [dict(first, **changes)])
                for tickers in (None, {"A"}):
                    self.assertEqual(history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 23),
                                                          tickers=tickers), [first])

    def test_each_material_dividend_field_still_conflicts(self):
        first = {"id": "D1", "ticker": "A", "ex_dividend_date": "2026-03-05", "cash_amount": 1.0,
                 "currency": "USD", "dividend_type": "CD"}
        for field, value in (("ticker", "B"), ("cash_amount", 1.5), ("ex_dividend_date", "2026-03-06"),
                             ("currency", "CAD"), ("dividend_type", "SC")):
            with self.subTest(field=field), tempfile.TemporaryDirectory() as d:
                write_window(d, "dividends", "2026-01-01", "2026-03-20", [first])
                write_window(d, "dividends", "2026-01-02", "2026-03-23", [dict(first, **{field: value})])
                with self.assertRaises(history.ConflictingActions):
                    history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 23))

    def test_each_material_split_field_still_conflicts(self):
        first = {"id": "S1", "ticker": "A", "execution_date": "2026-03-04", "split_from": 1, "split_to": 2}
        for field, value in (("ticker", "B"), ("split_from", 2), ("split_to", 3),
                             ("execution_date", "2026-03-05")):
            with self.subTest(field=field), tempfile.TemporaryDirectory() as d:
                write_window(d, "splits", "2026-01-01", "2026-03-20", [first])
                write_window(d, "splits", "2026-01-02", "2026-03-23", [dict(first, **{field: value})])
                with self.assertRaises(history.ConflictingActions):
                    history.load_actions(d, "splits", D(2026, 1, 1), D(2026, 3, 23))

    def test_a_missing_compared_field_conflicts(self):
        for kind, first, field in (
                ("dividends", {"id": "D1", "ticker": "A", "ex_dividend_date": "2026-03-05",
                               "currency": "USD", "cash_amount": 1.0}, "cash_amount"),
                ("splits", {"id": "S1", "ticker": "A", "execution_date": "2026-03-04",
                            "split_from": 1, "split_to": 2}, "split_to")):
            revised = dict(first)
            del revised[field]
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as d:
                write_window(d, kind, "2026-01-01", "2026-03-20", [first])
                write_window(d, kind, "2026-01-02", "2026-03-23", [revised])
                with self.assertRaises(history.ConflictingActions):
                    history.load_actions(d, kind, D(2026, 1, 1), D(2026, 3, 23))

    def test_split_unused_field_revisions_keep_the_first_copy(self):
        first = {"id": "S1", "ticker": "A", "execution_date": "2026-03-04",
                 "split_from": 1, "split_to": 2, "declaration_date": "2026-02-01"}
        with tempfile.TemporaryDirectory() as d:
            write_window(d, "splits", "2026-01-01", "2026-03-20", [first])
            write_window(d, "splits", "2026-01-02", "2026-03-23",
                         [dict(first, declaration_date="2026-02-02")])
            self.assertEqual(history.load_actions(d, "splits", D(2026, 1, 1), D(2026, 3, 23)), [first])

    def test_a_conflict_is_checked_only_for_the_tickers_asked_for(self):
        old = {"id": "D1", "ticker": "A", "ex_dividend_date": "2026-03-05", "currency": "USD", "cash_amount": 1.0}
        spy = dict(old, ticker="SPY")
        for first, revised, refused in ((old, dict(old, cash_amount=1.5), False),   # another ticker's figure revised
                                        (old, spy, True),                           # an action moved onto the ticker
                                        (spy, old, True)):                          # an action moved off the ticker
            with tempfile.TemporaryDirectory() as d:
                write_window(d, "dividends", "2026-01-01", "2026-03-20", [first])
                write_window(d, "dividends", "2026-01-02", "2026-03-23", [revised])
                if refused:
                    with self.assertRaises(history.ConflictingActions):
                        history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 23), tickers={"SPY"})
                else:
                    self.assertEqual(history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 23),
                                                          tickers={"SPY"}), [])
                with self.assertRaises(history.ConflictingActions):   # every ticker by default
                    history.load_actions(d, "dividends", D(2026, 1, 1), D(2026, 3, 23))

    def test_no_recorded_window_is_a_gap_not_an_empty_list(self):
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaises(history.Gap):
                history.load_actions(d, "splits", D(2026, 3, 2), D(2026, 3, 5))

    def test_windows_that_do_not_cover_the_range_are_a_gap(self):
        with tempfile.TemporaryDirectory() as d:
            write_window(d, "splits", "2026-01-01", "2026-02-01", [])
            write_window(d, "splits", "2026-02-03", "2026-03-01", [])   # 02-02 uncovered
            with self.assertRaises(history.Gap) as cm:
                history.load_actions(d, "splits", D(2026, 1, 15), D(2026, 2, 20))
            self.assertIn("2026-02-02", str(cm.exception))
            with self.assertRaises(history.Gap):
                history.load_actions(d, "splits", D(2026, 2, 10), D(2026, 3, 2))   # past the last window
            self.assertEqual(history.load_actions(d, "splits", D(2026, 2, 3), D(2026, 3, 1)), [])

    def test_a_window_with_only_splits_recorded_resumes_with_dividends(self):
        dv = {"status": "OK", "results": [dict(id="DA", ticker="A", ex_dividend_date="2026-03-12",
                                                   currency="USD", cash_amount=0.5)]}
        with tempfile.TemporaryDirectory() as d:
            existing = write_window(d, "splits", "2026-03-01", "2026-03-27", [{"ticker": "A"}])
            before = slurp(existing)
            client, opener, _ = make_client(dv)
            paths = history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertEqual(len(opener.requests), 1)   # dividends only
            self.assertIn("/v3/reference/dividends", opener.requests[0].full_url)
            self.assertEqual(paths[0], existing)
            self.assertEqual(slurp(existing), before)
            self.assertEqual(record.read(paths[1])["rows"][0]["cash_amount"], 0.5)

    def test_a_corrupt_existing_window_is_not_resumed_over(self):
        with tempfile.TemporaryDirectory() as d:
            existing = write_window(d, "splits", "2026-03-01", "2026-03-27", [{"ticker": "A"}])
            with open(existing) as f:
                doc = json.load(f)
            doc["record"]["rows"][0]["ticker"] = "B"
            with open(existing, "w") as f:
                json.dump(doc, f)
            client, opener, _ = make_client()
            with self.assertRaises(record.Corrupt):
                history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertEqual(opener.requests, [])

    def test_a_window_found_on_restart_must_be_that_kind_and_window(self):
        for field, kind, first, last in DIVIDEND_WINDOW_CASES:
            with self.subTest(field=field), tempfile.TemporaryDirectory() as d, \
                    tempfile.TemporaryDirectory() as elsewhere:
                destination = os.path.join(d, "dividends_2026-03-01_2026-03-27.json")
                other = write_window(elsewhere, kind, first, last, [])
                os.link(other, destination)
                before = slurp(destination)
                client, opener, _ = make_client({"status": "OK", "results": []})
                if field == "matching":
                    paths = history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                    self.assertEqual(paths[1], destination)
                    self.assertEqual(len(opener.requests), 1)
                    self.assertIn(massive.SPLITS, opener.requests[0].full_url)
                else:
                    with self.assertRaises(record.Corrupt) as cm:
                        history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                    self.assertIn(destination, str(cm.exception))
                    self.assertIn("its {} is".format(field), str(cm.exception))
                    self.assertEqual(opener.requests, [])
                self.assertEqual(slurp(destination), before)

    def test_a_corrupt_window_another_job_records_first_is_refused(self):
        sp = {"status": "OK", "results": [dict(id="SA", ticker="A", execution_date="2026-03-10",
                                               split_from=1, split_to=2)]}
        dv = {"status": "OK", "results": [dict(id="DA", ticker="A", ex_dividend_date="2026-03-12",
                                               currency="USD", cash_amount=0.5)]}
        with tempfile.TemporaryDirectory() as d:
            client, _, _ = make_client(sp, dv)
            fetch = client.all_dividends

            def racing_fetch(first, last):
                pages = fetch(first, last)
                other = write_window(d, "dividends", "2026-03-01", "2026-03-27", [{"id": "DB", "ticker": "B"}])
                with open(other) as f:
                    doc = json.load(f)
                doc["record"]["rows"][0]["ticker"] = "C"
                with open(other, "w") as f:
                    json.dump(doc, f, sort_keys=True)
                return pages
            client.all_dividends = racing_fetch
            with self.assertRaises(record.Corrupt) as cm:
                history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertIn(os.path.join(d, "dividends_2026-03-01_2026-03-27.json"), str(cm.exception))
            self.assertIn("sha256 digest mismatch", str(cm.exception))
            self.assertTrue(os.path.exists(os.path.join(d, "splits_2026-03-01_2026-03-27.json")))

    def test_a_window_another_job_records_first_must_be_that_kind_and_window(self):
        sp = {"status": "OK", "results": [dict(id="SA", ticker="A", execution_date="2026-03-10",
                                               split_from=1, split_to=2)]}
        dv = {"status": "OK", "results": [dict(id="DA", ticker="A", ex_dividend_date="2026-03-12",
                                               currency="USD", cash_amount=0.5)]}
        for field, kind, first, last in DIVIDEND_WINDOW_CASES:
            with self.subTest(field=field), tempfile.TemporaryDirectory() as d, \
                    tempfile.TemporaryDirectory() as elsewhere:
                client, _, _ = make_client(sp, dv)
                fetch = client.all_dividends
                destination = os.path.join(d, "dividends_2026-03-01_2026-03-27.json")

                def racing_fetch(start, end):
                    # A digest-valid recording, installed at this window's name first.
                    pages = fetch(start, end)
                    other = write_window(elsewhere, kind, first, last, [{"id": "DB", "ticker": "B"}])
                    os.link(other, destination)
                    return pages
                client.all_dividends = racing_fetch
                if field == "matching":
                    paths = history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                    self.assertEqual(paths[1], destination)
                    self.assertEqual(record.read(destination)["rows"], [{"id": "DB", "ticker": "B"}])
                    continue
                with self.assertRaises(record.Corrupt) as cm:
                    history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                self.assertIn(destination, str(cm.exception))
                self.assertIn("its {} is".format(field), str(cm.exception))
                self.assertTrue(os.path.exists(os.path.join(d, "splits_2026-03-01_2026-03-27.json")))


def spool_pages(path, *pages):
    """A synthetic paged answer: each list of rows is one page, chained by cursors."""
    out = []
    for n, rows in enumerate(pages):
        page = {"status": "OK", "results": rows}
        if n + 1 < len(pages):
            page["next_url"] = massive.BASE + path + "?cursor=" + str(n + 1)
        out.append(page)
    return out


# Rows with what can change the text between encodings: unicode and escapes,
# floats, negative zero, a large integer, nesting, booleans and null.
SPOOL_SPLITS = [[dict(id="S1", ticker="A", execution_date="2026-03-10", split_from=1, split_to=2)],
                [dict(id="S2", ticker="B\u00e9", execution_date="2026-03-11", split_from=0.1, split_to=1e-7)]]
SPOOL_DIVIDENDS = [[dict(id="D{}".format(n), ticker="X\u2028\"{}\\".format(n), ex_dividend_date="2026-03-12",
                         cash_amount=n / 3, currency="USD", frequency=-0.0, big=2 ** 70,
                         nested={"z": [1, {"b": None, "a": True}], "a": "\u00e9"}) for n in range(40)],
                   [dict(id="DZ", ticker="Z", ex_dividend_date="2026-03-13", cash_amount=1e300)]]


class SpooledActionsTest(unittest.TestCase):
    """record_actions spools each page's rows as it arrives (docs/manual/market-data.md,
    "Memory the data job needs") and installs the same recording record.write gives."""

    def test_a_spooled_window_has_the_bytes_and_digest_of_the_written_record(self):
        for name, splits, dividends in (("rows", SPOOL_SPLITS, SPOOL_DIVIDENDS), ("empty", [[]], [[]])):
            with self.subTest(answer=name), tempfile.TemporaryDirectory() as d, \
                    tempfile.TemporaryDirectory() as expected:
                client, _, _ = make_client(*spool_pages(massive.SPLITS, *splits),
                                           *spool_pages(massive.DIVIDENDS, *dividends))
                paths = history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                for path, kind, pages in zip(paths, history.KINDS, (splits, dividends)):
                    want = record.write(expected, {"kind": kind, "source": steps.SOURCE, "session": "2026-03-27",
                                                   "from": "2026-03-01", "fetched_at": steps._stamp(lambda: NOW),
                                                   "rows": [row for page in pages for row in page]})
                    self.assertEqual(os.path.basename(path), os.path.basename(want))
                    self.assertEqual(slurp(path), slurp(want))
                self.assertEqual(sorted(os.listdir(d)), sorted(os.listdir(expected)))

    def spools(self):
        """Patches the spool's temporary file and returns the list of those opened."""
        opened = []

        def temporary(*args, **kwargs):
            f = real(*args, **kwargs)
            opened.append(f)
            return f
        real = record.tempfile.TemporaryFile
        patcher = mock.patch.object(record.tempfile, "TemporaryFile", side_effect=temporary)
        patcher.start()
        self.addCleanup(patcher.stop)
        return opened

    def test_a_failure_mid_answer_publishes_nothing_and_closes_its_spools(self):
        dividends = spool_pages(massive.DIVIDENDS, *SPOOL_DIVIDENDS)
        for name, answers, message in (
                ("bad page", [dividends[0], {"status": "ERROR"}], "unusable response from dividends"),
                ("http error", [dividends[0], 500], "HTTP 500 from dividends")):
            with self.subTest(failure=name), tempfile.TemporaryDirectory() as d:
                opened = self.spools()
                client, opener, _ = make_client(*spool_pages(massive.SPLITS, *SPOOL_SPLITS), *answers)
                with self.assertRaises(massive.MarketDataError) as caught:
                    history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                self.assertEqual(str(caught.exception), message)
                self.assertEqual(len(opener.requests), 4)
                self.assertEqual(os.listdir(d), [])
                self.assertEqual(len(opened), 2)
                self.assertTrue(all(f.closed for f in opened))

    def test_a_split_over_the_spool_depth_limit_stops_before_fetching_dividends(self):
        value = 1
        for _ in range(64):
            value = [value]
        row = dict(SPOOL_SPLITS[0][0], extra=value)
        client, opener, _ = make_client({"status": "OK", "results": [row]}, 500)
        with tempfile.TemporaryDirectory() as d:
            with self.assertRaisesRegex(ValueError, "exceeds {} containers".format(record.MAX_DEPTH)):
                history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertEqual(len(opener.requests), 1)
            self.assertEqual(os.listdir(d), [])

    def test_a_split_at_the_install_depth_limit_installs_and_one_past_it_stops_at_once(self):
        # The recording file adds three containers around a row (document,
        # record, row list), so the deepest row it can install has
        # STREAM_DEPTH - 3 containers, the row included.
        limit = record.STREAM_DEPTH - 3
        for depth in (limit, limit + 1):
            value = 1
            for _ in range(depth - 1):
                value = [value]
            row = dict(SPOOL_SPLITS[0][0], extra=value)
            dv = {"status": "OK", "results": []}
            with self.subTest(depth=depth), tempfile.TemporaryDirectory() as d:
                client, opener, _ = make_client({"status": "OK", "results": [row]}, dv)
                if depth == limit:
                    paths = history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                    self.assertEqual(record.read(paths[0])["rows"], [row])
                    continue
                with self.assertRaisesRegex(ValueError, "row nesting exceeds"):
                    history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                self.assertEqual(len(opener.requests), 1)
                self.assertEqual(os.listdir(d), [])

    def test_a_page_whose_results_are_not_a_list_is_refused(self):
        # Pages are decoded by json.loads, so results is a plain list or the
        # page is refused (massive.check_page); a dict, even an empty one,
        # or a string is never read as rows.
        for results in ({}, {"S1": SPOOL_SPLITS[0][0]}, "", "S1"):
            with self.subTest(results=results), tempfile.TemporaryDirectory() as d:
                client, opener, _ = make_client({"status": "OK", "results": results}, 500)
                with self.assertRaises(massive.MarketDataError) as caught:
                    history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                self.assertEqual(str(caught.exception), "invalid results from splits")
                self.assertEqual(len(opener.requests), 1)
                self.assertEqual(os.listdir(d), [])

    def test_a_failed_install_closes_its_spools(self):
        with tempfile.TemporaryDirectory() as d:
            opened = self.spools()
            client, _, _ = make_client(*spool_pages(massive.SPLITS, *SPOOL_SPLITS),
                                       *spool_pages(massive.DIVIDENDS, *SPOOL_DIVIDENDS))
            with mock.patch.object(os, "link", side_effect=OSError("synthetic link failure")), \
                    self.assertRaisesRegex(OSError, "synthetic link failure"):
                history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertEqual(os.listdir(d), [])
            self.assertTrue(opened and all(f.closed for f in opened))

    def close_fails_once(self):
        """Patches RowSpool.close to close the spool's file and then raise, the first time only."""
        real, failed = record.RowSpool.close, []

        def close(spool):
            real(spool)
            if not failed:
                failed.append(spool)
                raise OSError("synthetic close failure")
        patcher = mock.patch.object(record.RowSpool, "close", close)
        patcher.start()
        self.addCleanup(patcher.stop)
        return failed

    def test_a_spool_that_cannot_be_closed_still_raises_the_original_failure(self):
        with tempfile.TemporaryDirectory() as d:
            opened = self.spools()
            failed = self.close_fails_once()
            client, _, _ = make_client(*spool_pages(massive.SPLITS, *SPOOL_SPLITS), {"status": "ERROR"})
            with self.assertRaises(massive.MarketDataError) as caught:
                history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertEqual(str(caught.exception), "unusable response from dividends")
            self.assertTrue(any("synthetic close failure" in note for note in caught.exception.__notes__))
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(failed), 1)
            self.assertTrue(len(opened) == 2 and all(f.closed for f in opened))

    def assert_retry_records_the_window(self, d):
        """A rerun with a sound answer installs both kinds, as record.write would."""
        client, _, _ = make_client(*spool_pages(massive.SPLITS, *SPOOL_SPLITS),
                                   *spool_pages(massive.DIVIDENDS, *SPOOL_DIVIDENDS))
        paths = history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
        with tempfile.TemporaryDirectory() as expected:
            for path, kind, pages in zip(paths, history.KINDS, (SPOOL_SPLITS, SPOOL_DIVIDENDS)):
                want = record.write(expected, {"kind": kind, "source": steps.SOURCE, "session": "2026-03-27",
                                               "from": "2026-03-01", "fetched_at": steps._stamp(lambda: NOW),
                                               "rows": [row for page in pages for row in page]})
                self.assertEqual(slurp(path), slurp(want))

    def test_a_spool_that_cannot_be_closed_before_the_link_installs_nothing(self):
        with tempfile.TemporaryDirectory() as d:
            opened = self.spools()
            failed = self.close_fails_once()
            client, _, _ = make_client(*spool_pages(massive.SPLITS, *SPOOL_SPLITS),
                                       *spool_pages(massive.DIVIDENDS, *SPOOL_DIVIDENDS))
            with self.assertRaisesRegex(OSError, "synthetic close failure"):
                history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertEqual(os.listdir(d), [])
            self.assertEqual(len(failed), 1)
            self.assertTrue(len(opened) == 2 and all(f.closed for f in opened))
            self.assert_retry_records_the_window(d)

    def tamper(self, change, kinds=history.KINDS):
        """Patches write_spooled to apply ``change(data)`` to the bytes of each spool of one of ``kinds``
        before the recording is written."""
        real = record.write_spooled

        def write_spooled(directory, header, key, spool):
            if header["kind"] in kinds:
                f = spool._file
                f.flush()
                f.seek(0)
                data = change(f.read())
                f.seek(0)
                f.truncate()
                f.write(data)
            return real(directory, header, key, spool)
        patcher = mock.patch.object(record, "write_spooled", write_spooled)
        patcher.start()
        return patcher

    def test_a_spool_that_no_longer_holds_the_rows_added_installs_nothing(self):
        for name, change in (
                ("truncated at a row boundary", lambda data: data[:data.index(b"\n") + 1]),
                ("a value changed in place", lambda data: data.replace(b'"split_to":2', b'"split_to":9')
                 .replace(b'"cash_amount":1e+300', b'"cash_amount":9e+300')),
                ("an incomplete last row", lambda data: data[:-1]),
                ("cut inside a row", lambda data: data[:data.index(b"\n") + 5]),
                ("a row appended", lambda data: data + data[:data.index(b"\n") + 1])):
            with self.subTest(spool=name), tempfile.TemporaryDirectory() as d:
                opened = self.spools()
                patcher = self.tamper(change)
                client, _, _ = make_client(*spool_pages(massive.SPLITS, *SPOOL_SPLITS),
                                           *spool_pages(massive.DIVIDENDS, *SPOOL_DIVIDENDS))
                try:
                    with self.assertRaisesRegex(record.Corrupt, "row spool"):
                        history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                finally:
                    patcher.stop()
                self.assertEqual(os.listdir(d), [])
                self.assertTrue(opened and all(f.closed for f in opened))
                self.assert_retry_records_the_window(d)

    def test_a_corrupt_dividend_spool_keeps_the_installed_splits_and_a_retry_fetches_only_dividends(self):
        # Splits are installed before the dividends are replayed, so only the dividend recording is
        # refused (docs/manual/market-data.md, "Memory the data job needs").
        with tempfile.TemporaryDirectory() as d:
            opened = self.spools()
            patcher = self.tamper(lambda data: data[:-1], kinds=("dividends",))
            client, _, _ = make_client(*spool_pages(massive.SPLITS, *SPOOL_SPLITS),
                                       *spool_pages(massive.DIVIDENDS, *SPOOL_DIVIDENDS))
            try:
                with self.assertRaisesRegex(record.Corrupt, "row spool"):
                    history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            finally:
                patcher.stop()
            splits = os.path.join(d, "splits_2026-03-01_2026-03-27.json")
            self.assertEqual(os.listdir(d), [os.path.basename(splits)])
            self.assertTrue(opened and all(f.closed for f in opened))
            before = slurp(splits)
            client, opener, _ = make_client(*spool_pages(massive.DIVIDENDS, *SPOOL_DIVIDENDS))
            paths = history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: LATER)
            self.assertTrue(opener.requests and all(massive.DIVIDENDS in r.full_url for r in opener.requests))
            self.assertEqual(paths[0], splits)
            self.assertEqual(slurp(splits), before)
            with tempfile.TemporaryDirectory() as expected:
                want = record.write(expected, {"kind": "dividends", "source": steps.SOURCE, "session": "2026-03-27",
                                               "from": "2026-03-01", "fetched_at": steps._stamp(lambda: LATER),
                                               "rows": [row for page in SPOOL_DIVIDENDS for row in page]})
                self.assertEqual(slurp(paths[1]), slurp(want))

    def test_an_oversized_row_cut_short_installs_no_dividends(self):
        # An oversized row is copied a piece at a time, so its end of file is found while copying.
        for name, change in (("cut by a few bytes", lambda data: data[:-3]),
                             ("cut by more than one piece", lambda data: data[:-(record.CHUNK + 7)]),
                             ("its newline stripped", lambda data: data[:-1])):
            with self.subTest(spool=name), tempfile.TemporaryDirectory() as d:
                opened = self.spools()
                patcher = self.tamper(change, kinds=("dividends",))
                client, _, _ = make_client({"status": "OK", "results": []},
                                           *spool_pages(massive.DIVIDENDS, [OVERSIZED_DIVIDEND]))
                try:
                    with self.assertRaisesRegex(record.Corrupt, "row spool does not hold the rows added to it: "
                                                                "its last row has no newline"):
                        history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
                finally:
                    patcher.stop()
                self.assertEqual(os.listdir(d), ["splits_2026-03-01_2026-03-27.json"])
                self.assertTrue(opened and all(f.closed for f in opened))


# One row far over the serialized value limit (record.MAX_VALUE_BYTES),
# nested, of non-ASCII text whose escapes make its encoding six times its
# length: about 8.4 MB of canonical text.
OVERSIZED_DIVIDEND = dict(id="DBIG", ticker="A", ex_dividend_date="2026-03-12", cash_amount=1, currency="USD",
                          notes=[{"n": n, "text": "\u00e9" * 1000} for n in range(1400)])


class SpooledOversizedRowTest(unittest.TestCase):
    """A spooled row over the serialized value limit is refused as record.write refuses it, and is never
    held whole on the way (docs/manual/market-data.md, "Memory the data job needs")."""

    def test_an_oversized_row_is_refused_with_the_written_records_refusal(self):
        header = {"kind": "dividends", "source": steps.SOURCE, "session": "2026-03-27", "from": "2026-03-01",
                  "fetched_at": steps._stamp(lambda: NOW)}
        with tempfile.TemporaryDirectory() as expected:
            with self.assertRaises(record.Corrupt) as written:
                record.write(expected, {**header, "rows": [OVERSIZED_DIVIDEND]})
            want = str(written.exception).replace(expected, "<dir>")
        self.assertIn("value exceeds {} bytes".format(record.MAX_VALUE_BYTES), want)
        with tempfile.TemporaryDirectory() as d:
            client, _, _ = make_client({"status": "OK", "results": []},
                                       *spool_pages(massive.DIVIDENDS, [dict(OVERSIZED_DIVIDEND, id="D0")],
                                                    [OVERSIZED_DIVIDEND]))
            with self.assertRaises(record.Corrupt) as caught:
                history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertEqual(str(caught.exception).replace(d, "<dir>"), want)
            self.assertEqual(sorted(os.listdir(d)), ["splits_2026-03-01_2026-03-27.json"])
        with tempfile.TemporaryDirectory() as d:
            # A refused page still comes first, as when every page is fetched before the write.
            client, _, _ = make_client({"status": "OK", "results": []},
                                       {"status": "OK", "results": [OVERSIZED_DIVIDEND],
                                        "next_url": massive.BASE + massive.DIVIDENDS + "?cursor=1"},
                                       {"status": "ERROR"})
            with self.assertRaisesRegex(massive.MarketDataError, "unusable response from dividends"):
                history.record_actions(client, D(2026, 3, 1), D(2026, 3, 27), d, now=lambda: NOW)
            self.assertEqual(os.listdir(d), [])

    def test_a_row_copied_in_pieces_has_the_written_records_text(self):
        # An oversized row is copied without decoding, so its text in the file, and with it the
        # whole-file size checked first, is the text record.write gives.
        small = (1, 2, 7, record.CHUNK)
        for row, sizes in ((OVERSIZED_DIVIDEND, (record.CHUNK - 1, record.CHUNK)), *(
                (row, small) for row in (*SPOOL_SPLITS[1], *SPOOL_DIVIDENDS[0][:2], {"a": "\\\"", "b": [[], {}]}))):
            text = record.canonical(row).encode()
            for size in sizes:
                spaced = record._Spaced()
                got = "".join(spaced.feed(text[at:at + size]) for at in range(0, len(text), size))
                self.assertEqual(got, json.dumps(row, sort_keys=True), "pieces of {} bytes".format(size))

    def test_an_oversized_row_is_spooled_and_replayed_without_being_held_whole(self):
        # Holding the row whole, adding it peaked at 16.9 MB and replaying it at 33.9 MB; a piece at a
        # time they peak at about 0.02 MB and 2.2 MB, the recording's own check included.
        import tracemalloc
        header = {"kind": "dividends", "source": steps.SOURCE, "session": "2026-03-27", "from": "2026-03-01",
                  "fetched_at": steps._stamp(lambda: NOW)}
        bound = 4 * record.MAX_VALUE_BYTES
        with tempfile.TemporaryDirectory() as d, record.RowSpool(d) as spool:
            tracemalloc.start()
            try:
                spool.add(OVERSIZED_DIVIDEND)
                added = tracemalloc.get_traced_memory()[1]
                tracemalloc.reset_peak()
                with self.assertRaisesRegex(record.Corrupt, "value exceeds"):
                    record.write_spooled(d, header, "rows", spool)
                replayed = tracemalloc.get_traced_memory()[1]
            finally:
                tracemalloc.stop()
            self.assertEqual(os.listdir(d), [])
        self.assertLess(added, bound, "add peak {:.1f} MB".format(added / 1e6))
        self.assertLess(replayed, bound, "replay peak {:.1f} MB".format(replayed / 1e6))

    def test_a_row_encoded_in_pieces_has_canonicals_text_and_refusals(self):
        circular = []
        circular.append(circular)
        shared = [1]
        long = "\u00e9\U0001f600\ud800\"\\\n" * (record.CHUNK // 3)
        for row in (*SPOOL_SPLITS[1], *SPOOL_DIVIDENDS[0][:2], {1: "a", 2.5: "b", 3: "c"}, {None: "c"}, {False: "d"},
                    {"t": (1, [], {}), "s": [shared, shared], long: long, "f": float("nan"), "i": -float("inf")}):
            self.assertEqual("".join(record._canonical_pieces(row)), record.canonical(row))
        for row in ({(1,): 1}, {1: 1, "a": 2}, {"a": object()}, circular, {"a": [{"b": circular}]}):
            with self.assertRaises((TypeError, ValueError)) as want:
                "".join(record._CANONICAL.iterencode(row))
            with self.assertRaises(type(want.exception)) as got:
                "".join(record._canonical_pieces(row))
            self.assertEqual(str(got.exception), str(want.exception))

    def test_spooling_refuses_non_builtin_values_before_encoding_them(self):
        class SubstitutingDict(dict):
            def __getitem__(self, key):
                return 7

            def items(self):
                return [("cash_amount", 8)]

        class Text(str):
            pass

        class Amount(float):
            def __eq__(self, other):
                raise AssertionError("compared a float subclass")

        values = [SubstitutingDict(cash_amount=1), Text("A"), Amount(2), object(), Decimal("1.25")]
        if hasattr(builtins, "frozendict"):
            values.append(builtins.frozendict(notes="x" * (record.CHUNK + 1)))
        for value in values:
            name = type(value).__name__
            for row in (value, {"extra": value}):
                with self.subTest(kind=name, nested=row is not value), \
                        mock.patch.object(record._CANONICAL, "encode", side_effect=AssertionError("whole value")), \
                        self.assertRaisesRegex(TypeError, name):
                    "".join(record._canonical_pieces(row))

    def test_spooling_refuses_an_integer_subclass_key_before_sorting(self):
        class Key(int):
            def __lt__(self, other):
                raise AssertionError("compared an integer subclass")

        with self.assertRaisesRegex(TypeError, "Key"):
            "".join(record._canonical_pieces({Key(2): "b", Key(1): "a"}))

    def test_spooling_counts_up_to_max_depth_containers_including_the_row(self):
        long = "x" * (record.CHUNK + 1)
        for name, leaf in (("short", "x"), ("long", long), ("list", [long]), ("empty", []), ("number", 1)):
            with self.subTest(leaf=name):
                value = leaf
                # The row and any list at the leaf each count as one container.
                for _ in range(record.MAX_DEPTH - 1 - isinstance(leaf, list)):
                    value = [value]
                row = {"extra": value}
                self.assertEqual("".join(record._canonical_pieces(row)).encode(), record.canonical(row).encode())
                with self.assertRaisesRegex(ValueError, "exceeds {} containers".format(record.MAX_DEPTH)):
                    "".join(record._canonical_pieces({"extra": [value]}))

    def spool_and_replay(self, row):
        """Adds ``row`` to a spool and installs it; returns the peaks of each, the refusal asserted."""
        import tracemalloc
        header = {"kind": "dividends", "source": steps.SOURCE, "session": "2026-03-27", "from": "2026-03-01",
                  "fetched_at": steps._stamp(lambda: NOW)}
        with tempfile.TemporaryDirectory() as d, record.RowSpool(d) as spool:
            tracemalloc.start()
            try:
                spool.add(row)
                added = tracemalloc.get_traced_memory()[1]
                tracemalloc.reset_peak()
                with self.assertRaisesRegex(record.Corrupt, "value exceeds {} bytes".format(record.MAX_VALUE_BYTES)):
                    record.write_spooled(d, header, "rows", spool)
                replayed = tracemalloc.get_traced_memory()[1]
            finally:
                tracemalloc.stop()
            self.assertEqual(os.listdir(d), [])
        return added, replayed

    def test_one_oversized_string_field_is_spooled_without_being_held_whole(self):
        # Encoded as one chunk, the 8.4 MB escaped string peaked at 16.8 MB while added.
        bound = 4 * record.MAX_VALUE_BYTES
        for name, row in (("value", dict(OVERSIZED_DIVIDEND, notes="\u00e9" * 1400000)),
                          ("key", {"\u00e9" * 1400000: 1, "id": "DKEY"})):
            with self.subTest(field=name):
                spooled = io.BytesIO()
                with tempfile.TemporaryDirectory() as d, record.RowSpool(d) as spool:
                    spool.add(row)
                    spool._file.seek(0)
                    spooled.write(spool._file.read())
                self.assertEqual(spooled.getvalue(), record.canonical(row).encode() + b"\n")
                added, replayed = self.spool_and_replay(row)
                self.assertLess(added, bound, "add peak {:.1f} MB".format(added / 1e6))
                self.assertLess(replayed, bound, "replay peak {:.1f} MB".format(replayed / 1e6))

    def test_a_wide_object_is_spooled_without_a_tuple_per_field(self):
        # Trace the sort and encoding only, after the page has been decoded.
        row = {"id": "DWIDE", "notes": {str(n): n for n in range(125000)}}
        added, _ = self.spool_and_replay(row)
        self.assertLess(added, 4 * record.MAX_VALUE_BYTES, "add peak {:.1f} MB".format(added / 1e6))

    def test_a_row_within_the_canonical_limit_but_over_the_written_one_is_not_decoded_whole(self):
        # The file's separator spaces take this row's 810,023 canonical bytes to 1,080,025; decoded
        # whole, its replay peaked at 19.5 MB.
        row = {"id": "DARR", "notes": [[] for _ in range(270000)]}
        self.assertLess(len(record.canonical(row)), record.MAX_VALUE_BYTES)
        self.assertGreater(len(json.dumps(row, sort_keys=True)), record.MAX_VALUE_BYTES)
        _, replayed = self.spool_and_replay(row)
        self.assertLess(replayed, 4 * record.MAX_VALUE_BYTES, "replay peak {:.1f} MB".format(replayed / 1e6))


class SettleTest(unittest.TestCase):
    def test_backfill_refuses_a_session_that_has_not_settled(self):
        day = D(2026, 3, 27)
        with tempfile.TemporaryDirectory() as d:
            client, opener, _ = make_client(grouped(bar("A")))
            with self.assertRaises(steps.NotSettled):
                history.backfill(client, d, asof=day, sessions=1, now=ny(day, 10))
            self.assertEqual(opener.requests, [])
            self.assertEqual(os.listdir(d), [])

    def test_actions_refuse_a_window_ending_on_an_unsettled_session(self):
        day = D(2026, 3, 27)
        with tempfile.TemporaryDirectory() as d:
            client, opener, _ = make_client()
            with self.assertRaises(steps.NotSettled):
                history.record_actions(client, D(2026, 3, 1), day, d, now=ny(day, 15))
            self.assertEqual(opener.requests, [])
            self.assertEqual(os.listdir(d), [])


def slurp(path):
    with open(path) as f:
        return f.read()


def write_window(directory, kind, first, last, rows):
    return record.write(directory, {"kind": kind, "source": "massive", "session": last, "from": first,
                                    "fetched_at": "x", "rows": rows})


def hist(*closes_by_day):
    """[(session, [bars])] for ticker A from (day, close) pairs."""
    return [(day, [bar("A", c)]) for day, c in closes_by_day]


DAYS = [D(2026, 3, 2), D(2026, 3, 3), D(2026, 3, 4), D(2026, 3, 5)]


class AdjustTest(unittest.TestCase):
    def test_no_actions_leaves_closes_unchanged(self):
        h = hist(*zip(DAYS, [10.0, 11.0, 12.0, 13.0]))
        self.assertEqual([c for _, c in backward_adjust.adjusted_closes(h, "A", [], [])], [10.0, 11.0, 12.0, 13.0])

    def test_a_two_for_one_split_halves_earlier_closes(self):
        h = hist(*zip(DAYS, [100.0, 100.0, 50.0, 51.0]))
        split = [{"ticker": "A", "execution_date": "2026-03-04", "split_from": 1, "split_to": 2}]
        self.assertEqual([c for _, c in backward_adjust.adjusted_closes(h, "A", split, [])], [50.0, 50.0, 50.0, 51.0])

    def test_a_reverse_split_scales_earlier_closes_up(self):
        h = hist(*zip(DAYS, [1.0, 1.0, 10.0, 10.0]))
        split = [{"ticker": "A", "execution_date": "2026-03-04", "split_from": 10, "split_to": 1}]
        self.assertEqual([c for _, c in backward_adjust.adjusted_closes(h, "A", split, [])], [10.0, 10.0, 10.0, 10.0])

    def test_a_dividend_scales_earlier_closes_by_one_minus_cash_over_prior_close(self):
        h = hist(*zip(DAYS, [100.0, 100.0, 98.0, 98.0]))
        div = [{"ticker": "A", "ex_dividend_date": "2026-03-04", "currency": "USD", "cash_amount": 2.0}]
        out = [c for _, c in backward_adjust.adjusted_closes(h, "A", [], div)]
        self.assertEqual([round(c, 9) for c in out], [98.0, 98.0, 98.0, 98.0])

    def test_events_compound_and_other_tickers_are_ignored(self):
        h = hist(*zip(DAYS, [200.0, 100.0, 100.0, 100.0]))
        split = [{"ticker": "A", "execution_date": "2026-03-03", "split_from": 1, "split_to": 2},
                 {"ticker": "Z", "execution_date": "2026-03-03", "split_from": 1, "split_to": 9}]
        div = [{"ticker": "A", "ex_dividend_date": "2026-03-05", "currency": "USD", "cash_amount": 10.0}]
        out = [round(c, 9) for _, c in backward_adjust.adjusted_closes(h, "A", split, div)]
        self.assertEqual(out, [90.0, 90.0, 90.0, 100.0])   # 200 * 0.5 * 0.9 ; 100 * 0.9 ; 100*0.9

    def test_an_event_outside_the_history_is_ignored(self):
        h = hist(*zip(DAYS, [10.0] * 4))
        div = [{"ticker": "A", "ex_dividend_date": "2026-03-02", "currency": "USD", "cash_amount": 1.0},
               {"ticker": "A", "ex_dividend_date": "2026-06-01", "currency": "USD", "cash_amount": 1.0}]
        self.assertEqual([c for _, c in backward_adjust.adjusted_closes(h, "A", [], div)], [10.0] * 4)

    def test_a_dividend_whose_prior_session_lacks_the_ticker_fails_closed(self):
        h = [(DAYS[0], [bar("A", 10.0)]), (DAYS[1], [bar("B", 10.0)]), (DAYS[2], [bar("A", 10.0)])]
        div = [{"ticker": "A", "ex_dividend_date": "2026-03-04", "currency": "USD", "cash_amount": 1.0}]
        with self.assertRaises(adjust.CannotAdjust):
            backward_adjust.adjusted_closes(h, "A", [], div)

    def test_a_session_missing_between_the_first_and_last_bar_fails_closed(self):
        h = [(DAYS[0], [bar("A", 10.0)]), (DAYS[1], [bar("B", 10.0)]), (DAYS[2], [bar("A", 11.0)])]
        with self.assertRaises(adjust.CannotAdjust):
            backward_adjust.adjusted_closes(h, "A", [], [])

    def test_a_duplicate_bar_plus_an_empty_session_cannot_pass_as_complete(self):
        h = [(DAYS[0], [bar("A", 10.0), bar("A", 10.5)]), (DAYS[1], []), (DAYS[2], [bar("A", 11.0)])]
        with self.assertRaises(adjust.CannotAdjust):
            backward_adjust.adjusted_closes(h, "A", [], [])

    def test_a_duplicate_bar_within_one_session_fails_closed(self):
        h = [(DAYS[0], [bar("A", 10.0)]), (DAYS[1], [bar("A", 11.0), bar("A", 11.0)])]
        with self.assertRaises(adjust.CannotAdjust):
            backward_adjust.adjusted_closes(h, "A", [], [])

    def test_sessions_before_the_first_or_after_the_last_bar_are_allowed(self):
        h = [(DAYS[0], [bar("B", 1.0)]), (DAYS[1], [bar("A", 10.0)]), (DAYS[2], [bar("A", 11.0)]),
             (DAYS[3], [bar("B", 1.0)])]
        self.assertEqual([c for _, c in backward_adjust.adjusted_closes(h, "A", [], [])], [10.0, 11.0])

    def test_a_dividend_at_or_above_the_prior_close_fails_closed(self):
        h = hist(*zip(DAYS, [10.0] * 4))
        div = [{"ticker": "A", "ex_dividend_date": "2026-03-04", "currency": "USD", "cash_amount": 10.0}]
        with self.assertRaises(adjust.CannotAdjust):
            backward_adjust.adjusted_closes(h, "A", [], div)

    def test_a_malformed_split_fails_closed(self):
        h = hist(*zip(DAYS, [10.0] * 4))
        with self.assertRaises(adjust.CannotAdjust):
            backward_adjust.adjusted_closes(h, "A", [{"ticker": "A", "execution_date": "2026-03-04",
                                             "split_from": 1, "split_to": 0}], [])

    def test_a_dividend_on_a_split_date_uses_the_post_split_prior_close(self):
        # Cash is on the ex-date share basis; on a split's execution date that
        # is the post-split share, so the prior close 100 is 50 on that basis.
        h = hist(*zip(DAYS, [100.0, 100.0, 48.0, 48.0]))
        split = [{"ticker": "A", "execution_date": "2026-03-04", "split_from": 1, "split_to": 2}]
        div = [{"ticker": "A", "ex_dividend_date": "2026-03-04", "currency": "USD", "cash_amount": 2.0}]
        out = [round(c, 9) for _, c in backward_adjust.adjusted_closes(h, "A", split, div)]
        self.assertEqual(out, [48.0, 48.0, 48.0, 48.0])

    def test_dividends_on_one_ex_date_are_summed_into_one_factor(self):
        # Ordinary 2 and special 3 against a prior close of 100: (100 - 5) / 100,
        # not 0.98 x 0.97.
        h = hist(*zip(DAYS, [100.0, 100.0, 95.0, 95.0]))
        div = [{"id": "D1", "ticker": "A", "ex_dividend_date": "2026-03-04", "currency": "USD", "cash_amount": 2.0},
               {"id": "D2", "ticker": "A", "ex_dividend_date": "2026-03-04", "currency": "USD", "cash_amount": 3.0}]
        out = [round(c, 9) for _, c in backward_adjust.adjusted_closes(h, "A", [], div)]
        self.assertEqual(out, [95.0, 95.0, 95.0, 95.0])

    def test_same_date_dividends_summing_to_the_prior_close_fail_closed(self):
        h = hist(*zip(DAYS, [10.0] * 4))
        div = [{"ticker": "A", "ex_dividend_date": "2026-03-04", "currency": "USD", "cash_amount": 6.0},
               {"ticker": "A", "ex_dividend_date": "2026-03-04", "currency": "USD", "cash_amount": 4.0}]
        with self.assertRaises(adjust.CannotAdjust):
            backward_adjust.adjusted_closes(h, "A", [], div)

    def test_non_finite_or_non_positive_inputs_fail_closed(self):
        nan, inf = float("nan"), float("inf")
        for closes in ([10.0, 0.0, 10.0, 10.0], [10.0, -1.0, 10.0, 10.0], [10.0, nan, 10.0, 10.0],
                       [10.0, inf, 10.0, 10.0], [10.0, "10", 10.0, 10.0], [10.0, True, 10.0, 10.0]):
            with self.assertRaises(adjust.CannotAdjust, msg=repr(closes)):
                backward_adjust.adjusted_closes(hist(*zip(DAYS, closes)), "A", [], [])
        h = hist(*zip(DAYS, [10.0] * 4))
        for frm, to in ((nan, 1), (1, inf), (inf, 1), ("1", 2), (-1, 2)):
            with self.assertRaises(adjust.CannotAdjust, msg=repr((frm, to))):
                backward_adjust.adjusted_closes(h, "A", [{"ticker": "A", "execution_date": "2026-03-04",
                                                 "split_from": frm, "split_to": to}], [])
        for cash in (nan, inf, -0.5, "1"):
            with self.assertRaises(adjust.CannotAdjust, msg=repr(cash)):
                backward_adjust.adjusted_closes(h, "A", [], [{"ticker": "A", "ex_dividend_date": "2026-03-04",
                                                     "currency": "USD", "cash_amount": cash}])

    def test_unknown_ticker_has_no_series(self):
        with self.assertRaises(adjust.CannotAdjust):
            backward_adjust.adjusted_closes(hist((DAYS[0], 1.0)), "NOPE", [], [])


if __name__ == "__main__":
    unittest.main()
