"""Tests for deploy/feed-month.py, the stand-in adapter that replays a synthetic month into an engine in dry-run.

Standard-library Python only; the engine is played by a stand-in socket server that answers each input with an
engine.decisions frame, as cmd/engine's wire contract does (cmd/engine/engine.go).
"""
import hashlib
import contextlib
import io
import importlib.util
import json
import os
from pathlib import Path
import runpy
import socket
import sys
import tempfile
import threading
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("feed_month", os.path.join(HERE, "..", "feed-month.py"))
feed_month = importlib.util.module_from_spec(spec)
spec.loader.exec_module(feed_month)

stream_spec = importlib.util.spec_from_file_location("ira_stream", os.path.join(HERE, "ira-stream.py"))
ira_stream = importlib.util.module_from_spec(stream_spec)
stream_spec.loader.exec_module(ira_stream)

MONTH = os.path.join(HERE, "..", "..", "cmd", "engine", "testdata", "momentum-month.jsonl")


class SocketSourceTest(unittest.TestCase):
    def test_synthetic_month_uses_the_same_sources_as_the_adapter(self):
        # Both stand-ins forward the data job's rows and supply their own snapshots and marks (ADR 0025, point 3).
        spec = importlib.util.spec_from_file_location("drills", os.path.join(HERE, "ira-drills.py"))
        drills = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(drills)
        venue = drills.FakeVenue.__new__(drills.FakeVenue)
        venue.header = {"configuration_hash": "sha256:cfg", "strategy_version": "momentum/1"}
        venue.sequence, venue.conn, venue.decisions = 2, mock.Mock(), []
        rows = {row["type"]: row for row in drills.month(Path(MONTH))}
        kinds = runpy.run_path(str(Path(HERE).parents[1] / "adapter/marketdata/kinds.py"))
        data_types = {kind for kind, _ in kinds["KINDS"]}
        self.assertEqual(feed_month.MARKET_DATA, data_types)
        for kind, row in rows.items():
            expected = kinds["SOURCE"] if kind in data_types else "ibkr"
            with self.subTest(sender="feed-month", kind=kind):
                self.assertEqual(feed_month.stamp(row, venue.header, drills.ACCOUNT, 2)["source"], expected)
            with self.subTest(sender="ira-drills", kind=kind):
                reply = {"type": "engine.decisions", "sequence": venue.sequence, "payload": {}}
                venue.replies = io.StringIO(json.dumps({"envelope": reply}))
                venue.send(row)
                self.assertEqual(json.loads(venue.conn.sendall.call_args.args[0])["source"], expected)


class MonthStreamTest(unittest.TestCase):
    def test_retry_after_publication_cleanup_crash_preserves_evidence(self):
        # ADR 0027 retains published evidence even when publication cleanup is interrupted.
        with tempfile.TemporaryDirectory(dir="/tmp") as directory:
            root = Path(directory)
            log, month = root / "synthetic.log", root / "month.jsonl"
            log.write_text(json.dumps({"configuration_hash": "sha256:cfg", "strategy_version": "momentum/1"}) + "\n")
            month.write_text(json.dumps({"id": "first", "type": "market.session.closed",
                                        "event_time": "2025-01-31T21:00:00Z", "payload": {}}) + "\n")
            target = root / "streams/synthetic/synthetic-month.jsonl"
            with contextlib.redirect_stdout(io.StringIO()):
                with mock.patch.object(ira_stream.os, "unlink", side_effect=KeyboardInterrupt):
                    with self.assertRaises(KeyboardInterrupt):
                        ira_stream.write_month(str(log), str(root / "streams"), str(month))
                published = target.read_bytes()
                month.write_text(month.read_text().replace('first', 'retry'))
                with self.assertRaises(FileExistsError):
                    ira_stream.write_month(str(log), str(root / "streams"), str(month))
                self.assertEqual(target.read_bytes(), published)

    def test_concurrent_attempt_cannot_modify_published_inode(self):
        # ADR 0027 gives each attempt its own inode through publication and cleanup.
        with tempfile.TemporaryDirectory(dir="/tmp") as directory:
            root = Path(directory)
            log, month = root / "synthetic.log", root / "month.jsonl"
            log.write_text(json.dumps({"configuration_hash": "sha256:cfg", "strategy_version": "momentum/1"}) + "\n")
            month.write_text(json.dumps({"id": "first", "type": "market.session.closed",
                                        "event_time": "2025-01-31T21:00:00Z", "payload": {}}) + "\n")
            target = root / "streams/synthetic/synthetic-month.jsonl"
            link = os.link
            attempts = []

            def publish_and_race(source, destination):
                attempts.append(source)
                link(source, destination)
                published = target.read_bytes()
                month.write_text(month.read_text().replace('first', 'racer'))
                with mock.patch.object(ira_stream.os, "link", side_effect=lambda src, dst: (attempts.append(src), link(src, dst))):
                    with self.assertRaises(FileExistsError):
                        ira_stream.write_month(str(log), str(root / "streams"), str(month))
                self.assertEqual(target.read_bytes(), published)

            with contextlib.redirect_stdout(io.StringIO()), mock.patch.object(ira_stream.os, "link", side_effect=publish_and_race):
                ira_stream.write_month(str(log), str(root / "streams"), str(month))
            self.assertEqual(len(set(attempts)), 2)
            self.assertFalse(any(Path(attempt).exists() for attempt in attempts))

    def test_serialized_payload_bytes_match_their_hash(self):
        # ADR 0016 hashes the payload bytes consumed by the engine, including JSON spacing.
        with tempfile.TemporaryDirectory(dir="/tmp") as directory:
            root = Path(directory)
            log = root / "synthetic.log"
            log.write_text(json.dumps({"configuration_hash": "sha256:cfg", "strategy_version": "momentum/1"}) + "\n")
            with contextlib.redirect_stdout(io.StringIO()):
                ira_stream.write_month(str(log), str(root / "streams"), MONTH)
            for raw in (root / "streams/synthetic/synthetic-month.jsonl").read_text().splitlines():
                envelope = json.loads(raw)
                payload_start = raw.index('"payload":') + len('"payload":')
                payload_text = raw[payload_start:].lstrip()
                _, end = json.JSONDecoder().raw_decode(payload_text)
                self.assertEqual(envelope["payload_hash"], hashlib.sha256(payload_text[:end].encode()).hexdigest())


    def test_failed_or_interrupted_write_never_publishes_partial_month_and_can_retry(self):
        # AGENTS.md preserves evidence; the stream file contract publishes complete files only.
        for interrupt in (False, True):
            with self.subTest(interrupt=interrupt), tempfile.TemporaryDirectory(dir="/tmp") as directory:
                root = Path(directory)
                log, month = root / "synthetic.log", root / "month.jsonl"
                log.write_text(json.dumps({"configuration_hash": "sha256:cfg", "strategy_version": "momentum/1"}) + "\n")
                row = {"id": "synthetic", "type": "market.session.closed", "event_time": "2025-01-31T21:00:00Z",
                       "payload": {"period_end": "2025-01-31T21:00:00Z"}}
                valid = json.dumps(row) + "\n"
                month.write_text(valid + (valid if interrupt else "malformed\n"))
                target = root / "streams/synthetic/synthetic-month.jsonl"
                loads = json.loads
                calls = 0

                def interrupted_loads(raw):
                    nonlocal calls
                    calls += 1
                    if calls == 3:
                        raise KeyboardInterrupt()
                    return loads(raw)

                with contextlib.redirect_stdout(io.StringIO()):
                    with mock.patch.object(ira_stream.json, "loads", side_effect=interrupted_loads if interrupt else loads):
                        with self.assertRaises(KeyboardInterrupt if interrupt else json.JSONDecodeError):
                            ira_stream.write_month(str(log), str(root / "streams"), str(month))
                    self.assertFalse(target.exists(), "partial month must not be published")
                    month.write_text(valid + valid)
                    ira_stream.write_month(str(log), str(root / "streams"), str(month))
                    complete = target.read_bytes()
                    self.assertEqual(len(complete.splitlines()), 2)
                    with self.assertRaises(FileExistsError):
                        ira_stream.write_month(str(log), str(root / "streams"), str(month))
                    self.assertEqual(target.read_bytes(), complete, "published evidence must not be replaced")


class StandIn(threading.Thread):
    """An engine stand-in: records each envelope and answers it with one decision on a session close."""

    def __init__(self, path):
        super().__init__(daemon=True)
        self.server = socket.socket(socket.AF_UNIX)
        self.server.bind(path)
        self.server.listen(1)
        self.received = []

    def run(self):
        conn, _ = self.server.accept()
        with conn, conn.makefile("rwb") as stream:
            for line in stream:
                envelope = json.loads(line)
                self.received.append(envelope)
                decisions = []
                if envelope["type"] == "market.session.closed":
                    decisions = [{"type": "strategy.targets.decided", "id": "d", "payload": {
                        "outcome": "withheld", "withheld_reason": "histories-missing", "session_period_end": envelope["event_time"]}}]
                reply = {"envelope": {"type": "engine.decisions", "sequence": envelope["sequence"],
                                      "payload": {"decisions": decisions}}}
                stream.write((json.dumps(reply) + "\n").encode())
                stream.flush()


class FeedMonthTest(unittest.TestCase):
    def setUp(self):
        # The review gate names its run's own socket folder (docs/development.md, "Ending processes").
        self.dir = tempfile.mkdtemp(dir=os.environ.get("TI_TEST_SOCKET_DIR") or "/tmp")
        self.socket = os.path.join(self.dir, "engine.sock")
        self.write_run("dry-run")

    def write_run(self, mode, logged_mode=None, logged_account="DUTEST0001"):
        """The engine's configuration file and its durable log: the header, then the configuration input."""
        self.config = os.path.join(self.dir, "trad-ira.config")
        with open(self.config, "w") as f:
            json.dump({"strategy_id": "momentum", "account_id": "DUTEST0001", "mode": mode}, f)
        self.log = os.path.join(self.dir, "run.log")
        configuration = {"strategy_id": "momentum", "account_id": logged_account, "mode": logged_mode or mode}
        with open(self.log, "w") as f:
            f.write(json.dumps({"log_version": 1, "configuration_hash": "sha256:cfg", "strategy_version": "momentum/1.26.0+x"}) + "\n")
            f.write(json.dumps({"record": {"sequence": 1, "kind": "input", "envelope": {
                "id": "configuration:sha256:cfg", "type": "strategy.target-weight.configuration", "payload": configuration}}}) + "\n")

    def tearDown(self):
        for name in os.listdir(self.dir):
            os.remove(os.path.join(self.dir, name))
        os.rmdir(self.dir)

    def test_each_input_is_stamped_with_the_runs_identity_and_the_configured_account(self):
        engine = StandIn(self.socket)
        engine.start()
        lines = feed_month.feed(self.socket, self.log, self.config, MONTH, first_sequence=2)
        engine.join(5)
        with open(MONTH) as f:
            month = [json.loads(line) for line in f]
        self.assertEqual(len(engine.received), len(month))
        for i, (sent, line) in enumerate(zip(engine.received, month)):
            self.assertEqual(sent["sequence"], 2 + i)
            self.assertEqual((sent["id"], sent["type"], sent["schema_version"]), (line["id"], line["type"], line["schema_version"]))
            self.assertEqual((sent["configuration_hash"], sent["strategy_version"]), ("sha256:cfg", "momentum/1.26.0+x"))
            raw = json.dumps(sent["payload"], separators=(",", ":"))
            self.assertEqual(sent["payload_hash"], hashlib.sha256(raw.encode()).hexdigest())
            self.assertNotIn("trad-ira", raw, "the fixture's placeholder account is replaced")
        snapshots = [s for s in engine.received if s["type"] == "account.snapshot"]
        self.assertTrue(snapshots and all(s["payload"]["account_id"] == "DUTEST0001" for s in snapshots))
        self.assertIn("withheld histories-missing", "\n".join(lines))
        self.assertTrue(all("DUTEST0001" not in line for line in lines), "the account is never printed")

    def test_only_a_dry_run_is_fed(self):
        # Invented prices and cash recorded in a paper or live run would be its account's facts (AGENTS.md rule 5),
        # so the feed refuses before it connects: the configuration and the log's own configuration must both say
        # dry-run and name the same account.
        for mode, logged, account, want in (("paper", None, "DUTEST0001", "dry-run"), ("live", None, "DUTEST0001", "dry-run"),
                                            ("dry-run", "paper", "DUTEST0001", "dry-run"), (None, None, "DUTEST0001", "dry-run"),
                                            ("dry-run", None, "DUOTHER0001", "not the run")):
            with self.subTest(mode=mode, logged=logged, account=account):
                self.write_run(mode, logged, account)
                with self.assertRaises(SystemExit) as stop:
                    feed_month.feed(self.socket, self.log, self.config, MONTH, first_sequence=2)
                self.assertIn(want, str(stop.exception))
                self.assertNotIn("DUTEST0001", str(stop.exception))

    def test_a_refused_input_stops_the_feed_naming_it(self):
        server = socket.socket(socket.AF_UNIX)
        server.bind(self.socket)
        server.listen(1)

        def refuse():
            conn, _ = server.accept()
            with conn, conn.makefile("rwb") as stream:
                stream.readline()
                stream.write(b'{"error":{"message":"refused"}}\n')
                stream.flush()
        threading.Thread(target=refuse, daemon=True).start()
        with self.assertRaises(SystemExit) as stop:
            feed_month.feed(self.socket, self.log, self.config, MONTH, first_sequence=2)
        self.assertIn("calendar", str(stop.exception))
        server.close()


class RepeatedKeyTest(unittest.TestCase):
    """A log line or configuration that states a key twice is ambiguous, so the feed refuses it before it connects.

    json.loads keeps a repeated key's last copy, so a configuration payload holding mode paper then dry-run would
    read as dry-run and pass the dry-run check (AGENTS.md rule 5). The feed reads every line strictly by the durable
    log's key rule (ADR 0027; docs/runbooks/durable-log.md): within one object, two keys equal after ASCII case
    folding repeat, and a key holding a code point at or above U+0080 is refused, at every depth.
    """

    HEADER = '{"log_version":1,"configuration_hash":"sha256:cfg","strategy_version":"momentum/1.26.0+x"}'
    CONFIGURATION = ('{"record":{"sequence":1,"kind":"input","envelope":{"id":"configuration:sha256:cfg",'
                     '"type":"strategy.target-weight.configuration","payload":%s}}}')
    PAYLOAD = '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run"}'
    CONFIG = '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run"}'

    def setUp(self):
        self.dir = tempfile.mkdtemp(dir=os.environ.get("TI_TEST_SOCKET_DIR") or "/tmp")
        self.socket = os.path.join(self.dir, "engine.sock")
        self.log = os.path.join(self.dir, "run.log")
        self.config = os.path.join(self.dir, "trad-ira.config")

    def tearDown(self):
        for name in os.listdir(self.dir):
            os.remove(os.path.join(self.dir, name))
        os.rmdir(self.dir)

    def refuse(self, lines, config=CONFIG):
        """Feed a log of lines with config; assert it stops before any socket is made and return the message."""
        with open(self.log, "w") as f:
            f.write("".join(line + "\n" for line in lines))
        with open(self.config, "w") as f:
            f.write(config)
        with mock.patch.object(feed_month.socket, "socket") as made:
            with self.assertRaises(SystemExit) as stop:
                feed_month.feed(self.socket, self.log, self.config, MONTH, first_sequence=2)
        made.assert_not_called()
        message = str(stop.exception)
        self.assertTrue(message.startswith("feed-month: "), message)
        self.assertNotIn("DUTEST0001", message)
        return message

    def test_a_log_line_that_repeats_a_key_is_refused(self):
        config = self.CONFIGURATION % self.PAYLOAD
        cases = {
            "header, exact": ['{"log_version":1,"configuration_hash":"sha256:cfg","configuration_hash":"sha256:x",'
                              '"strategy_version":"momentum/1.26.0+x"}', config],
            "header, case differs": ['{"log_version":1,"configuration_hash":"sha256:cfg",'
                                     '"strategy_version":"momentum/1.26.0+x","Strategy_Version":"momentum/0"}', config],
            "configuration mode paper then dry-run": [self.HEADER, self.CONFIGURATION % (
                '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"paper","mode":"dry-run"}')],
            "configuration mode case differs": [self.HEADER, self.CONFIGURATION % (
                '{"strategy_id":"momentum","account_id":"DUTEST0001","MODE":"paper","mode":"dry-run"}')],
            "record envelope type twice": [self.HEADER, config.replace(
                '"type":', '"type":"strategy.target-weight.configuration","Type":', 1)],
            "array element of an earlier line": [self.HEADER, '{"record":{"sequence":0,"kind":"decision","envelope":'
                                                 '{"type":"x","payload":{"rows":[{"a":1},{"a":1,"A":2}]}}}}', config],
        }
        for name, lines in cases.items():
            with self.subTest(name):
                message = self.refuse(lines)
                self.assertIn(self.log, message)
                self.assertIn("repeats a key", message)

    def test_a_log_line_with_a_key_outside_ascii_is_refused_as_such(self):
        # A single such key repeats nothing, so the message says what is wrong without claiming a repeat.
        cases = {
            "non-ASCII key": [self.HEADER, self.CONFIGURATION % (
                '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run","\uff4dode":"paper"}')],
            "non-ASCII key folding to ASCII": [self.HEADER, self.CONFIGURATION % (
                '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run","\u212a":"paper"}')],
            "only key": [self.HEADER, self.CONFIGURATION % '{"m\u00f6de":"dry-run"}'],
        }
        for name, lines in cases.items():
            with self.subTest(name):
                message = self.refuse(lines)
                self.assertIn(self.log, message)
                self.assertIn("outside ASCII", message)
                self.assertNotIn("repeats a key", message)
                self.assertNotIn("\uff4d", message)
                self.assertNotIn("\u00f6", message)

    def assert_number_refusal(self, message, path, literal):
        self.assertEqual(message, f"feed-month: {path} holds a line with a non-JSON constant or a number that "
                                  "overflows a float, so it is refused")
        self.assertNotIn(literal, message)

    def test_a_log_line_with_a_nonstandard_number_constant_is_refused(self):
        for constant in ("NaN", "Infinity", "-Infinity"):
            payload = '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run","limit":%s}' % constant
            header = '{"log_version":1,"configuration_hash":"sha256:cfg","strategy_version":"momentum/1","x":%s}' % constant
            cases = {"header": [header, self.CONFIGURATION % self.PAYLOAD],
                     "record": [self.HEADER, self.CONFIGURATION % payload]}
            for name, lines in cases.items():
                with self.subTest(constant=constant, where=name):
                    message = self.refuse(lines)
                    self.assert_number_refusal(message, self.log, constant)

    def test_a_configuration_with_a_nonstandard_number_constant_is_refused(self):
        lines = [self.HEADER, self.CONFIGURATION % self.PAYLOAD]
        for constant in ("NaN", "Infinity", "-Infinity"):
            with self.subTest(constant=constant):
                config = '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run","limit":%s}' % constant
                message = self.refuse(lines, config)
                self.assert_number_refusal(message, self.config, constant)

    def test_a_number_too_large_to_hold_is_refused_in_the_configuration_and_the_log(self):
        for literal in ("1e400", "-1e400", "1E+999", "-1.5e400"):
            payload = '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run","limit":%s}' % literal
            header = '{"log_version":1,"configuration_hash":"sha256:cfg","strategy_version":"momentum/1","x":%s}' % literal
            with self.subTest(literal=literal, where="configuration"):
                message = self.refuse([self.HEADER, self.CONFIGURATION % self.PAYLOAD], payload)
                self.assert_number_refusal(message, self.config, literal)
            with self.subTest(literal=literal, where="header"):
                message = self.refuse([header, self.CONFIGURATION % self.PAYLOAD])
                self.assert_number_refusal(message, self.log, literal)
            with self.subTest(literal=literal, where="record"):
                message = self.refuse([self.HEADER, self.CONFIGURATION % payload])
                self.assert_number_refusal(message, self.log, literal)

    def test_an_integer_beyond_the_conversion_limit_is_refused_in_the_configuration_and_the_log(self):
        self.addCleanup(sys.set_int_max_str_digits, sys.get_int_max_str_digits())
        sys.set_int_max_str_digits(640)
        digits = "9" * 641
        payload = '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run","limit":%s}' % digits
        header = '{"log_version":1,"configuration_hash":"sha256:cfg","strategy_version":"momentum/1","x":%s}' % digits
        cases = {"configuration": ([self.HEADER, self.CONFIGURATION % self.PAYLOAD], payload, self.config),
                 "header": ([header, self.CONFIGURATION % self.PAYLOAD], self.CONFIG, self.log),
                 "record": ([self.HEADER, self.CONFIGURATION % payload], self.CONFIG, self.log),
                 "truncated after it": ([self.HEADER, '{"record":{"x":' + digits], self.CONFIG, self.log)}
        for name, (lines, config, path) in cases.items():
            with self.subTest(name):
                message = self.refuse(lines, config)
                self.assertEqual(message, f"feed-month: {path} holds a line with an integer longer than the feed reads, so it is refused")
                self.assertNotIn("99999", message)

    def test_integer_digit_limit_applies_even_when_python_disables_its_limit(self):
        self.addCleanup(sys.set_int_max_str_digits, sys.get_int_max_str_digits())
        sys.set_int_max_str_digits(0)
        for sign in ("", "-"):
            with self.subTest(sign=sign):
                literal = sign + "9" * 4300
                self.assertEqual(feed_month.strict(literal, self.config), int(literal))
                with self.assertRaises(SystemExit) as stop:
                    feed_month.strict(literal + "9", self.config)
                self.assertEqual(str(stop.exception),
                                 f"feed-month: {self.config} holds a line with an integer longer than the feed reads, so it is refused")

    def test_an_integer_longer_than_the_feed_reads_is_refused_as_such(self):
        literal = "9" * 4301
        payload = '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run","limit":%s}' % literal
        message = self.refuse([self.HEADER, self.CONFIGURATION % self.PAYLOAD], payload)
        self.assertEqual(message, f"feed-month: {self.config} holds a line with an integer longer than the feed "
                                  "reads, so it is refused")

    def test_a_missing_empty_or_non_string_account_is_refused_before_connecting(self):
        # The engine requires a nonempty string account_id (internal/event target-weight configuration), so the
        # same-account check compares only two such strings (AGENTS.md rule 5).
        good = '"DUTEST0001"'
        for config_account, logged_account in ((None, '""'), ('""', '""'), ("null", "null"), ("true", "1"),
                                               (good, '""'), ('""', good), (good, "null"), ("1", good)):
            with self.subTest(config=config_account, logged=logged_account):
                def payload(account):
                    if account is None:
                        return '{"strategy_id":"momentum","mode":"dry-run"}'
                    return '{"strategy_id":"momentum","account_id":%s,"mode":"dry-run"}' % account
                message = self.refuse([self.HEADER, self.CONFIGURATION % payload(logged_account)],
                                      payload(config_account))
                self.assertIn("names no account", message)

    def test_truncated_json_is_refused_naming_the_path_only(self):
        full = self.CONFIGURATION % self.PAYLOAD
        cases = {"header": ([self.HEADER[:-20], full], self.CONFIG, self.log),
                 "record": ([self.HEADER, full[:-30]], self.CONFIG, self.log),
                 "record ending after a colon": ([self.HEADER, '{"record":'], self.CONFIG, self.log),
                 "configuration": ([self.HEADER, full], '{"strategy_id":"momentum","mode":', self.config)}
        for name, (lines, config, path) in cases.items():
            with self.subTest(name):
                message = self.refuse(lines, config)
                self.assertEqual(message, f"feed-month: {path} holds a line that is not complete JSON, so it is refused")
                self.assertNotIn("momentum", message)
                self.assertNotIn("sha256", message)

    def test_a_log_line_nested_too_deep_is_refused(self):
        message = self.refuse([self.HEADER, '{"record":' + "[" * 200000 + "]" * 200000 + "}",
                               self.CONFIGURATION % self.PAYLOAD])
        self.assertIn(self.log, message)

    def test_a_configuration_that_repeats_a_key_is_refused(self):
        lines = [self.HEADER, self.CONFIGURATION % self.PAYLOAD]
        for config in ('{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"paper","mode":"dry-run"}',
                       '{"strategy_id":"momentum","account_id":"DUTEST0001","Mode":"paper","mode":"dry-run"}',
                       '{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run","m\u00f6de":"paper"}'):
            with self.subTest(config=config):
                message = self.refuse(lines, config)
                self.assertIn(self.config, message)
                if "\u00f6" in config:
                    self.assertIn("outside ASCII", message)
                    self.assertNotIn("repeats a key", message)
                else:
                    self.assertIn("repeats a key", message)

    def test_the_same_key_in_different_objects_still_feeds(self):
        # Only a key twice within one object is a repeat: a key at two levels, or in two array elements, is not.
        with open(self.log, "w") as f:
            f.write(self.HEADER + "\n")
            f.write(self.CONFIGURATION % ('{"strategy_id":"momentum","account_id":"DUTEST0001","mode":"dry-run",'
                                          '"rows":[{"mode":"a"},{"mode":"b"}],"inner":{"mode":"c","type":"d"}}') + "\n")
        with open(self.config, "w") as f:
            f.write(self.CONFIG)
        engine = StandIn(self.socket)
        engine.start()
        lines = feed_month.feed(self.socket, self.log, self.config, MONTH, first_sequence=2)
        engine.join(5)
        engine.server.close()
        self.assertIn("withheld histories-missing", "\n".join(lines))


class RehearsalExpectationTest(unittest.TestCase):
    """The rehearsal requires exactly the decision the manual documents for the synthetic month.

    docs/manual/momentum.md, "Starting the Traditional IRA's engine in dry-run", step 5, says the feed prints one
    line: the January close withheld as histories-missing. deploy/rehearsal/inside.sh must compare the feed's whole
    output with that line, so another reason, another session, or any extra target, plan, refusal or release fails
    the rehearsal instead of passing a substring match.
    """

    def test_inside_requires_the_manuals_one_line_exactly(self):
        manual = Path(HERE, "..", "..", "docs", "manual", "momentum.md").read_text()
        start = manual.index("## Starting the Traditional IRA's engine in dry-run")
        section = " ".join(manual[start:].split())
        documented = section.split("Expect one line, `", 1)[1].split("`", 1)[0]
        self.assertEqual(documented, "2025-01-31T21:00:00Z strategy.targets.decided withheld histories-missing")
        inside = Path(HERE, "inside.sh").read_text()
        code = [line for line in inside.splitlines() if not line.lstrip().startswith("#")]
        exact = 'test "$decided" = "{}" ||'.format(documented)
        self.assertTrue(any(exact in line and " fail " in line for line in code),
                        "inside.sh does not require the feed's output to be exactly the manual's line")
        loose = [line for line in code if "strategy.targets.decided withheld" in line and exact not in line]
        self.assertEqual(loose, [], "inside.sh still accepts the withheld decision by a substring match")


if __name__ == "__main__":
    unittest.main()
