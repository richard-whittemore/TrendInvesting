"""engine_log.Follower: the shared reader of the engine's durable log, read again and again, gives read's answer
and parses only the lines appended since its last read. Synthetic logs only."""
import datetime
import hashlib
import json
import os
import tempfile
import unittest
from unittest import mock

from marketdata import encode, engine_log, kinds
from marketdata import nyse_calendar

AT = "2026-10-17T13:30:00Z"


class Log:
    """A durable log written as internal/journal writes one, each record's hash on the real chain."""

    def __init__(self, path):
        self.path = path
        header = {"chain_algorithm": engine_log.LOG_CHAIN_ALGORITHM, "configuration_hash": "sha256:" + "1" * 64,
                  "log_version": engine_log.LOG_VERSION, "strategy_version": "test/1.0.0"}
        self.header = header
        self.chain = engine_log.chain_seed(header)
        self.sequence = 0
        with open(path, "w", encoding="utf-8") as f:
            f.write(json.dumps(header, separators=(",", ":")) + "\n")

    def group(self, input_id, decisions=0, committed=True, payload=None, decision_payload=None):
        """Append one input with its decisions, closed by its commit unless committed is false.

        payload, if given, is the input's payload text exactly as written; decision_payload, if given, is each
        decision's, and each decision then names its input as causation_id, as the engine writes one."""
        lines, last = [], None
        for k in range(decisions + 1):
            self.sequence += 1
            kind = engine_log.LOG_DECISION if k else engine_log.LOG_INPUT
            raw = json.dumps({"n": self.sequence}, separators=(",", ":")) if k or payload is None else payload
            if k and decision_payload is not None:
                raw = decision_payload
            envelope = {"id": input_id if not k else "{}:decision:{}".format(input_id, k), "type": "test.input",
                        "envelope_version": 1, "schema_version": 1, "event_time": AT, "recorded_at": AT,
                        "sequence": self.sequence, "source": "test", "strategy_version": self.header["strategy_version"],
                        "configuration_hash": self.header["configuration_hash"],
                        "payload_hash": hashlib.sha256(raw.encode()).hexdigest()}
            if k and decision_payload is not None:
                envelope["causation_id"] = input_id
            self.chain = engine_log.chain_next(self.chain, kind, envelope, raw.encode())
            last = "sha256:" + self.chain.hex()
            head = json.dumps(envelope, separators=(",", ":"))
            lines.append('{{"record":{{"sequence":{},"kind":"{}","envelope":{},"payload":{}}},"record_hash":"{}"}}}}\n'
                         .format(self.sequence, kind, head[:-1], raw, last))
        if committed:
            lines.append(json.dumps({"commit": {"sequence": self.sequence, "record_hash": last}},
                                    separators=(",", ":")) + "\n")
        with open(self.path, "a", encoding="utf-8") as f:
            f.write("".join(lines))


def ids(groups):
    return [g[0][2]["id"] for g in groups]


class FollowerTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = os.path.join(self.dir.name, "engine.log")
        self.log = Log(self.path)
        self.parsed = []
        parse = engine_log._json

        def counted(path, n, raw):
            self.parsed.append(n)
            return parse(path, n, raw)
        patcher = mock.patch.object(engine_log, "_json", counted)
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_the_groups_read_since_each_read_add_up_to_reads_and_only_the_appended_lines_are_parsed(self):
        follower = engine_log.Follower(self.path)
        seen = []
        first = follower.read()
        self.assertEqual(first.restarted, "unread")
        seen += first.groups
        for n in range(1, 21):
            self.log.group("input:{}".format(n), decisions=n % 3)
            self.parsed.clear()
            found = follower.read()
            self.assertIsNone(found.restarted)
            self.assertEqual(len(self.parsed), n % 3 + 2, "the input, its decisions and its commit")
            seen += found.groups
            whole = engine_log.read(self.path)
            self.assertEqual(seen, whole.groups)
            self.assertEqual((found.header, found.final_hash, found.chain_break),
                             (whole.header, whole.final_hash, whole.chain_break))
        self.assertIsNone(engine_log.read(self.path).chain_break)

    def test_commit_sequence_must_be_a_positive_integer(self):
        for sequence in (True, False, 1.0, 0, -1):
            with self.subTest(sequence=sequence):
                log = Log(self.path)
                log.group("input:1", committed=False)
                with open(self.path, "a", encoding="utf-8") as f:
                    f.write(json.dumps({"commit": {"sequence": sequence,
                                                   "record_hash": "sha256:" + log.chain.hex()}}) + "\n")
                with self.assertRaisesRegex(engine_log.LogUnreadable, "not the commit"):
                    engine_log.read(self.path)

    def test_a_group_not_yet_committed_is_returned_once_it_is_committed(self):
        follower = engine_log.Follower(self.path, keep=lambda group: group[0][2]["id"])
        self.log.group("input:1")
        self.assertEqual(follower.read().groups, ["input:1"])
        self.log.group("input:2", committed=False)
        self.assertEqual(follower.read().groups, [])
        with open(self.path, "a", encoding="utf-8") as f:
            f.write(json.dumps({"commit": {"sequence": self.log.sequence,
                                           "record_hash": "sha256:" + self.log.chain.hex()}},
                               separators=(",", ":")) + "\n")
        found = follower.read()
        self.assertIsNone(found.restarted)
        self.assertEqual(found.groups, ["input:2"])

    def test_changed_earlier_bytes_are_read_whole_again_and_a_refused_read_keeps_nothing(self):
        follower = engine_log.Follower(self.path)
        self.log.group("input:1")
        self.log.group("input:2")
        follower.read()
        with open(self.path, "rb") as f:
            data = f.read()
        with open(self.path, "r+b") as f:
            f.write(data.replace(b'"n":2', b'"n":9', 1))
        with self.assertRaises(engine_log.LogUnreadable) as whole:
            engine_log.read(self.path)
        with self.assertRaises(engine_log.LogUnreadable) as caught:
            follower.read()
        self.assertEqual(str(caught.exception), str(whole.exception))
        with open(self.path, "wb") as f:
            f.write(data)
        found = follower.read()
        self.assertEqual(found.restarted, "unread")
        self.assertEqual(ids(found.groups), ["input:1", "input:2"])



class InexactNumberTests(unittest.TestCase):
    """A number in the log whose float differs from its JSON text, such as a cash amount that underflows to zero
    or whose cents change, is refused naming the line and input (docs/manual/ibkr-adapter.md, "A number the
    engine would not write"); every float the engine writes reads as before."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = os.path.join(self.dir.name, "engine.log")
        self.log = Log(self.path)

    def test_a_cash_amount_that_underflows_to_zero_is_refused_naming_the_input(self):
        self.log.group("in-1", payload='{"total_cash":1e-400}')
        with self.assertRaises(engine_log.LogUnreadable) as caught:
            engine_log.read(self.path)
        self.assertEqual(caught.exception.line, 2)
        self.assertIn("1e-400", caught.exception.why)
        self.assertIn("in-1", caught.exception.why)

    def test_a_cash_amount_whose_cents_change_in_the_float_is_refused_naming_the_input(self):
        self.log.group("in-1", payload='{"total_cash":0.0049999999999999999999}')
        with self.assertRaises(engine_log.LogUnreadable) as caught:
            engine_log.read(self.path)
        self.assertEqual(caught.exception.line, 2)
        self.assertIn("0.0049999999999999999999", caught.exception.why)
        self.assertIn("in-1", caught.exception.why)

    def test_the_head_refuses_the_same_number(self):
        self.log.group("in-1", payload='{"total_cash":1e-400}')
        with self.assertRaisesRegex(engine_log.LogUnreadable, "1e-400"):
            engine_log.head(self.path)

    def test_every_float_as_the_engine_writes_one_reads_unchanged(self):
        # Go's encoding/json writes a float64 as its shortest round-trip text.
        stated = ["1234.56", "0", "0.0", "-0", "0.01", "-250.75", "1e-07", "1e+21", "123456789012.34",
                  "-0.005", "5e-324", "1.7976931348623157e+308"]
        for k, text in enumerate(stated):
            self.log.group("in-{}".format(k), payload='{{"total_cash":{}}}'.format(text))
        groups = engine_log.read(self.path).groups
        self.assertEqual([g[0][2]["payload"]["total_cash"] for g in groups], [float(t) for t in stated])

    def test_a_number_whose_exponent_is_beyond_any_decimal_is_refused_by_every_reader(self):
        for text in ("1e-99999999999999999999999", "1e99999999999999999999999"):
            with self.subTest(text=text):
                log = Log(self.path)
                log.group("in-1", payload='{{"total_cash":{}}}'.format(text))
                with self.assertRaises(engine_log.LogUnreadable) as caught:
                    engine_log.read(self.path)
                self.assertEqual(caught.exception.line, 2)
                self.assertIn("in-1", caught.exception.why)
                with self.assertRaises(engine_log.LogUnreadable):
                    engine_log.head(self.path)
                with self.assertRaises(engine_log.LogUnreadable):
                    engine_log.Follower(self.path).read()

    def test_a_refused_decision_names_the_input_that_caused_it(self):
        self.log.group("in-7", decisions=1, decision_payload='{"total_cash":1e-400}')
        with self.assertRaises(engine_log.LogUnreadable) as caught:
            engine_log.read(self.path)
        self.assertEqual(caught.exception.line, 3)
        self.assertIn("in-7:decision:1", caught.exception.why)
        self.assertIn("caused by input 'in-7'", caught.exception.why)


class ReadStreamOrderTests(unittest.TestCase):
    """read_stream refuses a file whose session closes do not go strictly forward; gaps between them are allowed."""

    RUN, HASH, VERSION = "run-1", "sha256:" + "1" * 64, "test/1.0.0"

    def stream(self, sessions, name=None):
        """A synthetic stream file closing each session in order, named for the last; its path. A session is a
        date (closed at 4 p.m. New York in winter, 21:00Z), a (period_end, event_time) pair, or a (period_end,
        event_time, payload) triple whose payload replaces the close's own."""
        lines = []
        for n, session in enumerate(sessions, 1):
            end, at = session[:2] if isinstance(session, tuple) else ["{}T21:00:00Z".format(session)] * 2
            payload = session[2] if isinstance(session, tuple) and len(session) > 2 else {
                "period_end": end, "instrument_ids": ["SPY"]}
            raw = json.dumps(payload, separators=(",", ":"), allow_nan=False).encode("utf-8")
            lines.append(json.dumps({
                "id": "close-{}".format(n), "type": kinds.SESSION_CLOSED[0], "envelope_version": 1,
                "schema_version": kinds.SESSION_CLOSED[1], "event_time": at, "recorded_at": AT, "sequence": n,
                "source": kinds.SOURCE, "correlation_id": self.RUN, "strategy_version": self.VERSION,
                "configuration_hash": self.HASH, "payload_hash": hashlib.sha256(raw).hexdigest(),
                "payload": payload}) + "\n")
        name = name or "momentum-{}.jsonl".format(sessions[-1])
        path = os.path.join(self.dir.name, name)
        with open(path, "w", encoding="utf-8") as f:
            f.write("".join(lines))
        return path, name

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)

    def read(self, sessions, name=None):
        path, name = self.stream(sessions, name)
        return engine_log.read_stream(path, name, self.RUN, self.HASH, self.VERSION, kinds, nyse_calendar,
                                      lambda envelope: None)

    def test_closes_that_go_back_are_refused_naming_the_line_and_both_sessions(self):
        with self.assertRaises(engine_log.StreamFault) as caught:
            self.read(["2027-01-13", "2027-01-12", "2027-01-14"])
        self.assertEqual(str(caught.exception), "line 2 closes session 2027-01-12, which is not after the session "
                                                "2027-01-13 an earlier line closes")

    def test_a_session_closed_twice_is_refused(self):
        with self.assertRaises(engine_log.StreamFault) as caught:
            self.read(["2027-01-13", "2027-01-14", "2027-01-14"])
        self.assertEqual(str(caught.exception), "line 3 closes session 2027-01-14, which is not after the session "
                                                "2027-01-14 an earlier line closes")

    def test_a_gap_of_several_days_between_closes_is_read(self):
        read = self.read(["2027-01-08", "2027-01-13", "2027-01-14"])
        self.assertEqual((str(read.first), str(read.session)), ("2027-01-08", "2027-01-14"))


class ReadStreamCloseInstantTests(ReadStreamOrderTests):
    """read_stream takes a close only at its New York session's NYSE close instant, early closes included, with its
    event_time that instant (ADR 0021: a close's event_time is its period_end), so a close's New York date and its
    UTC date are the same day and no two closes share a UTC date (docs/manual/market-data.md, "What happens to the
    file")."""

    def refused(self, sessions, name):
        with self.assertRaises(engine_log.StreamFault) as caught:
            self.read(sessions, name)
        return str(caught.exception)

    def test_closes_on_consecutive_new_york_dates_but_one_utc_date_are_refused(self):
        # 01:00Z on the 14th is 8 p.m. New York on the 13th: a later New York date than nothing before it, but the
        # same UTC date as the 14th's close.
        said = self.refused([("2027-01-14T01:00:00Z", "2027-01-14T01:00:00Z"), "2027-01-14"],
                            "momentum-2027-01-14.jsonl")
        self.assertEqual(said, "line 1 closes session 2027-01-13 at 2027-01-14T01:00:00Z, which is not that "
                               "session's NYSE close 2027-01-13T21:00:00Z")

    def test_a_close_whose_event_time_is_not_its_period_end_is_refused(self):
        said = self.refused(["2027-01-13", ("2027-01-14T21:00:00Z", "2027-01-14T13:30:00Z")],
                            "momentum-2027-01-14.jsonl")
        self.assertEqual(said, "line 2 closes session 2027-01-14 with event time 2027-01-14T13:30:00Z, which is "
                               "not its period_end 2027-01-14T21:00:00Z (ADR 0021)")

    def test_a_close_on_a_day_the_nyse_does_not_trade_is_refused(self):
        said = self.refused([("2027-01-16T21:00:00Z", "2027-01-16T21:00:00Z")], "momentum-2027-01-16.jsonl")
        self.assertEqual(said, "line 1 closes session 2027-01-16, which is not an NYSE trading day")

    def test_a_close_in_a_year_the_calendar_does_not_cover_is_refused(self):
        said = self.refused([("2031-01-15T21:00:00Z", "2031-01-15T21:00:00Z")], "momentum-2031-01-15.jsonl")
        self.assertEqual(said, "line 1 closes session 2031-01-15, in a year the NYSE calendar does not cover")

    def test_an_early_close_is_taken_at_1_pm_and_refused_at_4_pm(self):
        # The day after Thanksgiving 2027 closes at 1 p.m. New York (18:00Z).
        read = self.read([("2027-11-26T18:00:00Z", "2027-11-26T18:00:00Z")], "momentum-2027-11-26.jsonl")
        self.assertEqual(str(read.session), "2027-11-26")
        said = self.refused([("2027-11-26T21:00:00Z", "2027-11-26T21:00:00Z")], "momentum-2027-11-26.jsonl")
        self.assertEqual(said, "line 1 closes session 2027-11-26 at 2027-11-26T21:00:00Z, which is not that "
                               "session's NYSE close 2027-11-26T18:00:00Z")

    def test_a_close_a_nanosecond_after_the_nyse_close_is_refused(self):
        said = self.refused([("2027-01-14T21:00:00.000000001Z", "2027-01-14T21:00:00.000000001Z")],
                            "momentum-2027-01-14.jsonl")
        self.assertIn("at 2027-01-14T21:00:00.000000001Z, which is not that session's NYSE close", said)
        said = self.refused([("2027-01-14T21:00:00Z", "2027-01-14T21:00:00.000000001Z")], "momentum-2027-01-14.jsonl")
        self.assertIn("with event time 2027-01-14T21:00:00.000000001Z, which is not its period_end", said)

    def test_a_summer_close_is_taken_at_4_pm_daylight_time(self):
        read = self.read([("2027-07-14T20:00:00Z", "2027-07-14T20:00:00Z"),
                          ("2027-07-15T16:00:00-04:00", "2027-07-15T20:00:00Z")], "momentum-2027-07-15.jsonl")
        self.assertEqual((str(read.first), str(read.session)), ("2027-07-14", "2027-07-15"))
        said = self.refused([("2027-07-14T21:00:00Z", "2027-07-14T21:00:00Z")], "momentum-2027-07-14.jsonl")
        self.assertIn("which is not that session's NYSE close 2027-07-14T20:00:00Z", said)

    def test_a_close_time_beyond_the_datetime_range_is_refused_naming_the_line(self):
        # Shaped as RFC 3339 times, but their UTC or New York instant falls outside year 1 to 9999.
        said = self.refused([("2027-01-14T21:00:00Z", "0001-01-01T00:00:00+01:00")], "momentum-2027-01-14.jsonl")
        self.assertEqual(said, "line 1 closes session 2027-01-14 with event time 0001-01-01T00:00:00+01:00, which "
                               "cannot be read as an instant")
        said = self.refused([("2027-01-14T21:00:00Z", "9999-12-31T23:59:59-01:00")], "momentum-2027-01-14.jsonl")
        self.assertIn("with event time 9999-12-31T23:59:59-01:00, which cannot be read as an instant", said)
        for end in ("0001-01-01T00:00:00Z", "0001-01-01T00:00:00+01:00", "9999-12-31T23:59:59-01:00"):
            said = self.refused([(end, end)], "momentum-2027-01-14.jsonl")
            self.assertEqual(said, "line 1 closes a session with no period_end that can be read")

    def test_a_close_payload_with_a_field_named_only_by_case_like_period_end_is_refused(self):
        # The engine's decoder matches field names without regard to case and keeps the last copy, so it would
        # read the second period_end, 01:00Z on the 15th, which this check never saw.
        for extra in ("PERIOD_END", "Period_End"):
            payload = {"period_end": "2027-01-14T21:00:00Z", "instrument_ids": ["SPY"],
                       extra: "2027-01-15T01:00:00Z"}
            said = self.refused([("2027-01-14T21:00:00Z", "2027-01-14T21:00:00Z", payload)],
                                "momentum-2027-01-14.jsonl")
            self.assertEqual(said, "line 1 closes a session with a payload that does not carry exactly the fields "
                                   "instrument_ids, period_end")
        # U+017F LATIN SMALL LETTER LONG S folds to "s" under Go's EqualFold, so the engine reads this key as
        # instrument_ids.
        long_s = "in\u017ftrument_ids"
        payload = {"period_end": "2027-01-14T21:00:00Z", "instrument_ids": ["SPY"], long_s: ["QQQ"]}
        path, name = self.stream([("2027-01-14T21:00:00Z", "2027-01-14T21:00:00Z", payload)],
                                 "momentum-2027-01-14.jsonl")
        with open(path, "rb") as f:
            self.assertIn(json.dumps(long_s).encode("utf-8"), f.read())
        said = self.refused([("2027-01-14T21:00:00Z", "2027-01-14T21:00:00Z", payload)], "momentum-2027-01-14.jsonl")
        self.assertEqual(said, "line 1 closes a session with a payload that does not carry exactly the fields "
                               "instrument_ids, period_end")
        payload = {"period_end": "2027-01-14T21:00:00Z", "INSTRUMENT_IDS": ["SPY"]}
        said = self.refused([("2027-01-14T21:00:00Z", "2027-01-14T21:00:00Z", payload)], "momentum-2027-01-14.jsonl")
        self.assertIn("does not carry exactly the fields instrument_ids, period_end", said)


    def test_a_close_whose_instrument_ids_break_the_engine_contract_is_refused_naming_the_line(self):
        # internal/event/session.go, SessionClosedPayload.Validate: a non-empty list of non-empty ids, strictly
        # ascending.
        for ids, want in (("SPY", "line 1 closes a session whose instrument_ids is not a non-empty list"),
                          ({"SPY": 1}, "line 1 closes a session whose instrument_ids is not a non-empty list"),
                          ([], "line 1 closes a session whose instrument_ids is not a non-empty list"),
                          (["SPY", 7], "line 1 closes a session whose instrument id 2 is not a non-empty string"),
                          (["", "SPY"], "line 1 closes a session whose instrument id 1 is not a non-empty string"),
                          (["SPY", "SPY"], "line 1 closes a session whose instrument ids are not strictly "
                                           "ascending: 'SPY' follows 'SPY'"),
                          (["SPY", "QQQ"], "line 1 closes a session whose instrument ids are not strictly "
                                           "ascending: 'QQQ' follows 'SPY'"),
                          # Go's decoder reads a lone surrogate escape as U+FFFD, so these two would be one ID to
                          # the engine, and the second pair would descend.
                          (["\ud800", "\ud801"], "line 1 closes a session whose instrument id 1 is not valid "
                                                 "UTF-8 text"),
                          (["SPY", "\ud800", "\ue000"], "line 1 closes a session whose instrument id 2 is not "
                                                       "valid UTF-8 text")):
            with self.subTest(ids=ids):
                payload = {"period_end": "2027-01-14T21:00:00Z", "instrument_ids": ids}
                said = self.refused([("2027-01-14T21:00:00Z", "2027-01-14T21:00:00Z", payload)],
                                    "momentum-2027-01-14.jsonl")
                self.assertEqual(said, want)
        # A surrogate pair escaped in the file is one valid character, read alike by both.
        for ids in (["AAPL", "QQQ", "SPY"], ["SPY", "\U0001F600"]):
            payload = {"period_end": "2027-01-14T21:00:00Z", "instrument_ids": ids}
            path, name = self.stream([("2027-01-14T21:00:00Z", "2027-01-14T21:00:00Z", payload)],
                                     "momentum-2027-01-14.jsonl")
            read = engine_log.read_stream(path, name, self.RUN, self.HASH, self.VERSION, kinds, nyse_calendar,
                                          lambda envelope: None)
            self.assertEqual(str(read.session), "2027-01-14")
        with open(path, "rb") as f:
            self.assertIn(b"\\ud83d\\ude00", f.read())


class CloseFaultTests(unittest.TestCase):
    """close_fault is the per-close rule read_stream holds each close to, for a close saved outside a stream file:
    it gives the reason read_stream gives, without the line number, and a reason, never another error, for any
    decoded JSON value (docs/manual/market-data.md, "What happens to the file"; ADR 0015, fail closed)."""

    RUN, HASH, VERSION = ReadStreamOrderTests.RUN, ReadStreamOrderTests.HASH, ReadStreamOrderTests.VERSION
    stream, setUp, read = ReadStreamOrderTests.stream, ReadStreamOrderTests.setUp, ReadStreamOrderTests.read
    refused = ReadStreamCloseInstantTests.refused

    @staticmethod
    def close(end="2027-01-14T21:00:00Z", at=None, payload=None, version=1):
        envelope = {"type": kinds.SESSION_CLOSED[0], "schema_version": version, "event_time": end if at is None else at,
                    "payload": {"period_end": end, "instrument_ids": ["SPY"]} if payload is None else payload}
        return envelope

    def test_close_fault_is_the_rule_read_stream_holds_each_close_to(self):
        end = "2027-01-14T21:00:00Z"
        for at, payload, name in (
                ("2027-01-14T01:00:00Z", {"period_end": "2027-01-14T01:00:00Z", "instrument_ids": ["SPY"]}, None),
                ("2027-01-14T13:30:00Z", None, None),
                ("2027-01-14T21:00:00.5Z", None, None),
                ("2027-01-16T21:00:00Z", {"period_end": "2027-01-16T21:00:00Z", "instrument_ids": ["SPY"]},
                 "momentum-2027-01-16.jsonl"),
                ("2031-01-15T21:00:00Z", {"period_end": "2031-01-15T21:00:00Z", "instrument_ids": ["SPY"]},
                 "momentum-2031-01-15.jsonl"),
                ("2027-11-26T21:00:00Z", {"period_end": "2027-11-26T21:00:00Z", "instrument_ids": ["SPY"]},
                 "momentum-2027-11-26.jsonl"),
                (end, {"period_end": end, "instrument_ids": ["SPY"], "Period_End": end}, None),
                (end, {"period_end": end}, None),
                (end, {"instrument_ids": ["SPY"], "period_end": "2027-01-14"}, None),
                (end, {"instrument_ids": [], "period_end": end}, None),
                (end, {"instrument_ids": ["SPY", "QQQ"], "period_end": end}, None),
                (end, {"instrument_ids": ["\ud800"], "period_end": end}, None)):
            with self.subTest(at=at, payload=payload):
                body = payload or {"period_end": end, "instrument_ids": ["SPY"]}
                said = self.refused([(body["period_end"] if "period_end" in body else end, at, body)],
                                    name or "momentum-2027-01-14.jsonl")
                self.assertTrue(said.startswith("line 1 "), said)
                self.assertEqual(engine_log.close_fault(self.close(end, at, body), kinds, nyse_calendar), said[7:])
        self.assertIsNone(engine_log.close_fault(self.close(), kinds, nyse_calendar))
        self.assertIsNone(engine_log.close_fault(self.close("2027-11-26T13:00:00-05:00",
                                                            "2027-11-26T18:00:00.000Z"), kinds, nyse_calendar))

    def test_close_fault_gives_a_reason_for_any_saved_value_never_another_error(self):
        events = "has an event time that is not an RFC 3339 time with its zone"
        for close, want in (
                ([], "is not a JSON object"),
                ({"type": kinds.SESSION_CLOSED[0], "schema_version": 1, "payload": {}}, events),
                (self.close(at=1800000000), events),
                (self.close(at="yesterday"), events),
                (self.close(at="2027-02-30T21:00:00Z"), events),
                (self.close(payload=["SPY"]), "has a payload that is not a JSON object"),
                (self.close(payload="x"), "has a payload that is not a JSON object"),
                (self.close(version=True), "has no schema version"),
                (self.close(version=1.0), "has no schema version"),
                (self.close(version=None), "has no schema version"),
                (self.close(version=2), "is market.session.closed version 2, which the data job does not write"),
                (self.close(payload={"period_end": "2027-02-30T21:00:00Z", "instrument_ids": ["SPY"]}),
                 "closes a session with no period_end that can be read"),
                (self.close(payload={"period_end": 5, "instrument_ids": ["SPY"]}),
                 "closes a session with no period_end that can be read")):
            with self.subTest(close=close):
                self.assertEqual(engine_log.close_fault(close, kinds, nyse_calendar), want)
        missing = self.close()
        del missing["schema_version"]
        self.assertEqual(engine_log.close_fault(missing, kinds, nyse_calendar), "has no schema version")

    def test_close_fault_bounds_a_huge_schema_version(self):
        # A stop the owner reads is bounded (ADR 0028): the version is cut to
        # 64 characters, as each name is (docs/manual/market-data.md).
        said = engine_log.close_fault(self.close(version=10 ** 200), kinds, nyse_calendar)
        self.assertEqual(said, "is market.session.closed version {}, which the data job does not write".format(
            "1" + "0" * 63))

    def test_read_stream_reports_a_close_payload_fields_fault_before_its_hash_or_run(self):
        # The payload fields are checked with the envelope's shape, before the
        # payload hash and the run identity, as before the rule was shared.
        payload = {"period_end": "2027-01-14T21:00:00Z", "instrument_ids": ["SPY"], "extra": 1}
        path, name = self.stream([("2027-01-14T21:00:00Z", "2027-01-14T21:00:00Z", payload)],
                                 "momentum-2027-01-14.jsonl")
        with open(path, encoding="utf-8") as f:
            line = json.loads(f.read())
        line["payload_hash"], line["correlation_id"] = "0" * 64, "another-run"
        with open(path, "w", encoding="utf-8") as f:
            f.write(json.dumps(line) + "\n")
        with self.assertRaises(engine_log.StreamFault) as caught:
            engine_log.read_stream(path, name, self.RUN, self.HASH, self.VERSION, kinds, nyse_calendar,
                                   lambda envelope: None)
        self.assertEqual(str(caught.exception), "line 1 closes a session with a payload that does not carry exactly "
                                                "the fields instrument_ids, period_end")


class ReadStreamKeyTests(unittest.TestCase):
    """Every payload object must give the engine and adapter the same fields (ADR 0015, fail closed)."""

    END = "2027-01-14T21:00:00Z"

    def read(self, kind, payload, repeat_close=False):
        identity = encode.Identity("sha256:" + "1" * 64, "test/1.0.0", "run-1")
        stream = encode._Stream(identity, 1)
        stream.add(kinds.CALENDAR, "calendar", self.END, AT, {"source": "test", "sessions": ["2027-01-14"]})
        stream.add(kind, "input", self.END, AT, payload)
        stream.add(kinds.SESSION_CLOSED, "close", self.END, AT, {"period_end": self.END, "instrument_ids": ["AAA"]})
        data = "".join(json.dumps(e) + "\n" for e in stream.out)
        if repeat_close:
            # The last copy still matches the hash after json.loads discards the first.
            data = data.replace('"close": 1', '"close": 2, "close": 1')
        name = "momentum-2027-01-14.jsonl"
        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, name)
            with open(path, "w", encoding="utf-8") as f:
                f.write(data)
            return engine_log.read_stream(path, name, identity.run_id, identity.configuration_hash,
                                          identity.strategy_version, kinds, nyse_calendar, lambda envelope: None)

    def test_a_bar_cannot_name_a_second_instrument_by_case_or_long_s(self):
        for key in ("INSTRUMENT_ID", "in\u017ftrument_id"):
            with self.subTest(key=key), self.assertRaisesRegex(engine_log.StreamFault, "line 2 .*more than once"):
                self.read(kinds.BAR, {"instrument_id": "AAA", "period_end": self.END, "raw": {"close": 1},
                                      key: "BBB"})

    def test_a_bar_cannot_state_its_raw_close_twice_by_case(self):
        with self.assertRaisesRegex(engine_log.StreamFault, "line 2 .*more than once"):
            self.read(kinds.BAR, {"instrument_id": "AAA", "period_end": self.END, "raw": {"close": 1, "CLOSE": 2}})

    def test_a_repeated_raw_close_is_refused_even_when_the_last_copy_matches_the_hash(self):
        with self.assertRaisesRegex(engine_log.StreamFault, "line 2 .*more than once"):
            self.read(kinds.BAR, {"instrument_id": "AAA", "period_end": self.END, "raw": {"close": 1}},
                      repeat_close=True)

    def test_a_universe_row_cannot_state_its_close_twice(self):
        rows = [{"instrument_id": "AAA", "close": 1}, {"instrument_id": "BBB", "close": 2, "Clo\u017fe": 3}]
        with self.assertRaisesRegex(engine_log.StreamFault, "line 2 .*more than once"):
            self.read(kinds.UNIVERSE, {"session": "2027-01-14", "rows": rows})

    def test_a_kelvin_sign_folds_onto_k(self):
        # Go's simple folding maps the Kelvin sign (U+212A) onto k, as it maps long s onto s.
        self.assertEqual(engine_log._duplicate_key([("k", 0), ("\u212a", 0)], fold=True), "\u212a")
        with self.assertRaisesRegex(engine_log.StreamFault, "line 2 .*more than once"):
            self.read(kinds.BAR, {"instrument_id": "AAA", "period_end": self.END,
                                  "raw": {"close": 1, "kind": 1, "\u212aind": 2}})

    def test_a_lone_surrogate_field_name_is_refused(self):
        # Go's decoder reads each lone surrogate escape as U+FFFD, so two names distinct here are one there.
        for second in ("\ud801", "\ufffd"):
            with self.subTest(second=second), self.assertRaisesRegex(engine_log.StreamFault,
                                                                     "line 2 .*not valid UTF-8"):
                self.read(kinds.BAR, {"instrument_id": "AAA", "period_end": self.END,
                                      "raw": {"close": 1, "\ud800": 1, second: 2}})

    def test_a_field_name_this_reader_cannot_fold_is_refused(self):
        # A newer Unicode version in the engine's Go could fold a character this Python does not know.
        with self.assertRaisesRegex(engine_log.StreamFault, "line 2 .*Unicode tables do not know"):
            self.read(kinds.BAR, {"instrument_id": "AAA", "period_end": self.END,
                                  "raw": {"close": 1, "\u0378": 2}})

    def test_simple_folding_does_not_expand_one_character_to_two(self):
        self.read(kinds.BAR, {"instrument_id": "AAA", "in\ufb05rument_id": "BBB", "period_end": self.END,
                              "raw": {"close": 1}, "adjusted": {"close": 2}})


class LastClosesTests(unittest.TestCase):
    """LastCloses takes each last-session bar's raw close, skips a bar of another session, and refuses a bar whose
    period_end cannot be read rather than lose its mark."""

    SESSION = datetime.date(2027, 1, 14)

    def bar(self, n, end, instrument="SPY", close=101.5):
        return {"id": "bar-{}".format(n), "type": kinds.BAR[0], "schema_version": kinds.BAR[1],
                "payload": {"instrument_id": instrument, "period_end": end, "raw": {"close": close}}}

    def test_a_bar_whose_period_end_cannot_be_read_is_refused_naming_it(self):
        for end in ("9999-12-31T23:59:59-23:59", "2027-01-14T21:00:00", None):
            with self.subTest(end=end):
                marked = engine_log.LastCloses(self.SESSION, kinds, nyse_calendar.NEW_YORK)
                marked.add(self.bar(1, "2027-01-14T21:00:00Z"))
                with self.assertRaises(engine_log.StreamFault) as caught:
                    marked.add(self.bar(2, end, instrument="QQQ"))
                self.assertEqual(str(caught.exception), "its bar bar-2 has a period_end that cannot be read")

    def test_a_bar_of_another_session_is_skipped(self):
        # Its own instrument, so a later bar cannot hide a mark it should not have given.
        marked = engine_log.LastCloses(self.SESSION, kinds, nyse_calendar.NEW_YORK)
        marked.add(self.bar(1, "2027-01-13T21:00:00Z", instrument="QQQ", close=99.0))
        self.assertEqual(marked.closes(), {})
        marked.add(self.bar(2, "2027-01-14T21:00:00Z"))
        self.assertEqual(marked.closes(), {"SPY": 101.5})


if __name__ == "__main__":
    unittest.main()
