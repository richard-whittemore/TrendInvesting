"""The adapter reads the engine's durable log for the run's identity and the inputs it has committed (ADR 0027)."""
import hashlib
import json
import os
import sys
import tempfile
import unittest
from datetime import date
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import relay as relay_module
from engine_double import LoggedEngine, final_hash, run_approval
from relay import FollowedEngineLog, ResolveRefused, journalled_reports, read_engine_log, run_identity
from test_relay import CONFIGURATION, LOG_CONFIGURATION, LOG_STRATEGY, chained, fill_payload, log_group, log_header, refusal

engine_log = relay_module.engine_log

TESTDATA = Path(__file__).resolve().parent / "testdata"


class RefusalChecks(unittest.TestCase):
    def assert_stopped(self, error):
        message = str(error)
        self.assertIn("stopped for a person", message)
        self.assertIn("Do not start on this log. Do not quarantine the log. See docs/manual/restart.md", message)
        self.assertNotIn("durable-log.md", message)
        self.assertNotIn("engine.md", message)

    def assert_mark_stops_readers(self, followed=None):
        path = str(self.path)
        followed = followed or FollowedEngineLog(path)
        messages = []
        for read in (followed.read, lambda: read_engine_log(path), lambda: list(relay_module.run_chain(path)),
                     lambda: journalled_reports(path)):
            with self.assertRaises(ResolveRefused) as caught:
                read()
            self.assert_stopped(caught.exception)
            messages.append(str(caught.exception))
        self.assertEqual(len(set(messages)), 1)
        return messages[0]


class EngineLogTests(RefusalChecks):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = Path(self.dir.name) / "engine.log"

    def write(self, *groups, tail=""):
        self.path.write_text(log_header() + "".join("".join(g) for g in groups) + tail)

    def test_the_run_identity_and_every_committed_input_in_order(self):
        self.write(log_group(1, [("input", "market.session.closed", 1, {"period_end": "x"}),
                                 ("decision", "risk.order.released", 1, {"send": True})]),
                   log_group(3, [("input", "execution.fill", 5, fill_payload("e.1.01"))]))
        log = read_engine_log(str(self.path))
        self.assertEqual((log.configuration_hash, log.strategy_version), (LOG_CONFIGURATION, LOG_STRATEGY))
        self.assertEqual([(i.id, i.event_type, i.schema_version, i.sequence) for i in log.inputs],
                         [("e:1", "market.session.closed", 1, 1), ("e:3", "execution.fill", 5, 3)])
        self.assertEqual(log.inputs[1].payload, fill_payload("e.1.01"))
        self.assertEqual(log.next_sequence, 4)

    def test_a_group_not_yet_committed_holds_no_input(self):
        self.write(log_group(1, [("input", "market.session.closed", 1, {"period_end": "x"})]),
                   log_group(2, [("input", "execution.fill", 5, fill_payload("e.1.01"))], committed=False))
        log = read_engine_log(str(self.path))
        self.assertEqual([i.id for i in log.inputs], ["e:1"])
        self.assertEqual(log.next_sequence, 2)

    def test_a_log_with_no_input_yet_starts_at_sequence_one(self):
        self.write()
        self.assertEqual(read_engine_log(str(self.path)).next_sequence, 1)

    def test_the_engines_own_log_is_read(self):
        log = read_engine_log(str(TESTDATA / "engine_log.jsonl"))
        self.assertTrue(log.inputs)
        self.assertEqual(log.next_sequence, max(i.sequence for i in log.inputs) + 1)
        # The same reading as the owner's commands make of it.
        fills = journalled_reports(str(TESTDATA / "engine_log.jsonl")).fills
        self.assertEqual({i.payload["fill_id"] for i in log.inputs if i.event_type == "execution.fill"}, set(fills))

    def test_the_engines_own_record_of_a_refused_fill_sets_it_apart_from_the_fills(self):
        # testdata/engine_log_refused.jsonl is written by the engine's Boost
        # handler and log writer (internal/targetweight pins it to their
        # bytes): it refuses one fill, lifecycle report, retirement and
        # clearance. Every input is still read as IBKR's or the owner's.
        path = str(TESTDATA / "engine_log_refused.jsonl")
        reports = journalled_reports(path)
        self.assertEqual(reports.fills, set())
        self.assertEqual(list(reports.refused), ["0001f4e8.refused.01.01"])
        self.assertIn("which the gate never released", reports.refused["0001f4e8.refused.01.01"])
        self.assertTrue(reports.records_refusals)
        self.assertEqual([i.event_type for i in read_engine_log(path).inputs][1:], [
            "execution.fill", "execution.order.lifecycle", "execution.order.retired", "operator.rebalance.cleared"])

    def test_each_input_carries_the_engines_mark_that_it_refused_it(self):
        log = read_engine_log(str(TESTDATA / "engine_log_refused.jsonl"))
        self.assertIsNone(log.inputs[0].refused)
        for item in log.inputs[1:]:
            self.assertTrue(item.refused, item.event_type)
        self.assertEqual({i.damaged for i in log.inputs}, {None})
        self.assertIn("which the gate never released", log.inputs[1].refused)
        # A log whose rules mark nothing reads as holding none.
        self.assertEqual({(i.refused, i.damaged) for i in read_engine_log(str(TESTDATA / "engine_log.jsonl")).inputs},
                         {(None, None)})

    def test_a_refused_observation_stops_the_log_readers(self):
        for kind, version in (relay_module.kinds.BROKER_SNAPSHOT, relay_module.kinds.RECONCILIATION):
            self.write(log_group(1, [("input", kind, version, {}), refusal("e:1", kind, "wrong account")]))
            for read in (read_engine_log, journalled_reports):
                with self.subTest(kind=kind, reader=read.__name__):
                    with self.assertRaisesRegex(ResolveRefused, "engine refused .*stopped for a person.*Do not quarantine"):
                        read(str(self.path))

    def test_start_refuses_a_marked_observation_in_the_previous_run(self):
        previous = self.path.with_name("previous.log")
        for kind, version in (relay_module.kinds.BROKER_SNAPSHOT, relay_module.kinds.RECONCILIATION):
            failed = ("decision", "strategy.input.refused", 2, {"input_id": "e:1", "input_type": kind,
                                                               "outcome": "processing_failed", "reason": "failed"})
            observation = ("input", kind, version, {})
            unrelated = ("input", "market.session.closed", 1, {})
            for name, records in (
                    ("refused", log_group(1, [observation, refusal("e:1", kind)])),
                    ("failed", log_group(1, [observation, failed])),
                    ("damaged", log_group(1, [observation, refusal("wrong-id", kind)])),
                    ("misplaced", log_group(1, [observation]) + log_group(2, [unrelated, refusal("e:1", kind)]))):
                with self.subTest(kind=kind, mark=name):
                    previous.write_text(chained([log_header()] + records))
                    approval = run_approval("joint", previous.name, final_hash(previous), starting_book=({}, 1000))
                    # The approval is the run's second record, straight after
                    # its configuration (ADR 0027, amended 2026-10-17).
                    self.path.write_text(chained([log_header()] + log_group(1, [CONFIGURATION]) + log_group(
                        2, [("input", "operator.run.approved", 3, approval)])))
                    with self.assertRaisesRegex(ResolveRefused, "previous.log") as caught:
                        relay_module.run_logs(str(self.path), today=date(2026, 10, 22))
                    self.assert_stopped(caught.exception)

    def test_a_damaged_mark_stops_the_readers_even_on_a_fill(self):
        close, fill = ("input", "market.session.closed", 1, {"period_end": "x"}), ("input", "execution.fill", 5,
                                                                                  fill_payload("e.1.01"))
        for name, entries in (("another input", [fill, refusal("e:9")]), ("another type", [fill, refusal(
                "e:1", "execution.order.lifecycle")]), ("no reason", [fill, refusal("e:1", reason=" ")]),
                ("not a report", [close, refusal("e:1", "market.session.closed")]),
                ("damaged then whole", [fill, refusal("e:9"), refusal("e:1")]),
                ("no ID", [fill, ("decision", "strategy.input.refused", 1, {"input_type": "execution.fill"})]),
                ("no type", [fill, ("decision", "strategy.input.refused", 1, {"input_id": "e:1"})]),
                ("bad ID", [fill, refusal([])]), ("bad type", [fill, refusal("e:1", {})])):
            with self.subTest(name):
                self.path.write_text(chained([log_header()] + log_group(1, entries)))
                self.assert_mark_stops_readers()

    def test_a_second_mark_in_any_order_is_named_as_more_than_one_mark(self):
        # docs/manual/engine.md, "A report marked more than once".
        fill = ("input", "execution.fill", 5, fill_payload("e.1.01"))
        failed = ("decision", "strategy.input.refused", 2, {"input_id": "e:1", "input_type": "execution.fill",
                                                            "outcome": "processing_failed", "reason": "no buys"})
        damaged = ("decision", "strategy.input.refused", 1, "x")
        for name, marks in (("refused, then failed", [refusal("e:1"), failed]), ("failed, then refused", [failed, refusal("e:1")]),
                            ("failed, then damaged", [failed, damaged]), ("damaged, then failed", [damaged, failed]),
                            ("refused twice", [refusal("e:1"), refusal("e:1")])):
            with self.subTest(name):
                self.write(log_group(1, [fill] + marks))
                if damaged in marks:
                    self.path.write_text(chained([log_header()] + log_group(1, [fill] + marks)))
                    self.assert_mark_stops_readers()
                    continue
                item, = read_engine_log(str(self.path)).inputs
                self.assertIsNone(item.refused)
                self.assertIn("more than one strategy.input.refused mark", item.damaged)
                self.assertNotIn("state needs investigation", item.damaged)

    def test_a_report_the_engine_counted_before_it_failed_is_damage_never_a_refusal(self):
        # testdata/engine_log_processing_failed.jsonl is written by the
        # engine's Momentum handler and log writer (internal/targetweight pins
        # it to their bytes): it counts the fill of a rebalance's last sell and
        # then fails to plan the buys.
        path = str(TESTDATA / "engine_log_processing_failed.jsonl")
        item, = read_engine_log(path).inputs
        self.assertIsNone(item.refused)
        self.assertIn("state needs investigation", item.damaged)
        self.assertIn("buy tw-buy refused", item.damaged)
        with self.assertRaisesRegex(ResolveRefused, "state needs investigation"):
            journalled_reports(path)

    def test_an_invalid_processing_failure_stops_the_readers(self):
        fill = ("input", "execution.fill", 5, fill_payload("e.1.01"))
        good = {"input_id": "e:1", "input_type": "execution.fill", "outcome": "processing_failed", "reason": "no buys"}
        for name, version, payload in (("another input", 2, dict(good, input_id="e:9")), ("another outcome", 2, dict(
                good, outcome="refused")), ("an extra field", 2, dict(good, extra=1)), ("a version unknown", 3, good),
                ("at a refusal's version", 1, good)):
            with self.subTest(name):
                mark = ("decision", "strategy.input.refused", version, payload)
                self.path.write_text(chained([log_header()] + log_group(1, [fill, mark])))
                self.assert_mark_stops_readers()

    def test_duplicate_refusal_fields_stop_the_readers_in_either_order(self):
        fill = ("input", "execution.fill", 5, fill_payload("e.1.01"))
        for kind, version in (relay_module.kinds.BROKER_SNAPSHOT, relay_module.kinds.RECONCILIATION):
            prefix = [log_header()] + log_group(1, [("input", kind, version, {})])
            mark = refusal("e:2")
            group = log_group(2, [fill, mark])
            self.path.write_text(chained(prefix + group))
            self.assertEqual(read_engine_log(str(self.path)).inputs[-1].refused, mark[3]["reason"])
            self.assertEqual(FollowedEngineLog(str(self.path)).read().next_sequence, 3)
            self.assertEqual(len(list(relay_module.run_chain(str(self.path)))), 1)
            raw = json.dumps(mark[3], separators=(",", ":"))
            for key, value in (("input_id", "e:1"), ("input_type", kind), ("reason", "again")):
                extra = json.dumps({key: value}, separators=(",", ":"))
                for before in (True, False):
                    with self.subTest(kind=kind, field=key, first=before):
                        duplicate = extra[:-1] + "," + raw[1:] if before else raw[:-1] + "," + extra[1:]
                        lines = group.copy()
                        lines[1] = lines[1].replace(raw, duplicate).replace(
                            hashlib.sha256(raw.encode()).hexdigest(), hashlib.sha256(duplicate.encode()).hexdigest())
                        self.path.write_text(chained(prefix + lines))
                        self.assertIsNone(engine_log.read(self.path).chain_break)
                        self.assert_mark_stops_readers()

    def test_duplicate_refusal_envelope_fields_stop_the_readers_in_either_order(self):
        kind, version = relay_module.kinds.BROKER_SNAPSHOT
        prefix = [log_header()] + log_group(1, [("input", kind, version, {})])
        fill = ("input", "execution.fill", 5, fill_payload("e.1.01"))
        cause, other = '"causation_id":"e:2"', '"causation_id":"e:1"'
        mark_id = '"id":"e:3"'
        for field, repeated in ((cause, cause + "," + other), (cause, other + "," + cause),
                                (mark_id, mark_id + "," + mark_id)):
            with self.subTest(repeated=repeated):
                group = log_group(2, [fill, refusal("e:2")])
                group[1] = group[1].replace(field, repeated)
                self.path.write_text(chained(prefix + group))
                self.assertIsNone(engine_log.read(self.path).chain_break)
                self.assertIn("repeats a key", self.assert_mark_stops_readers())

    def test_a_key_repeated_at_any_level_the_scan_reads_stops_the_readers(self):
        # Every line is one JSON object stating each key once, envelope
        # included, whatever its last copy says (docs/manual/restart.md).
        kind, version = relay_module.kinds.BROKER_SNAPSHOT
        prefix = [log_header()] + log_group(1, [("input", kind, version, {})])
        fill = ("input", "execution.fill", 5, fill_payload("e.1.01"))
        refused, other = '"type":"strategy.input.refused"', '"type":"risk.order.refused"'
        not_a_mark = ("decision", "risk.order.refused", 1, refusal("e:2")[3])
        for name, mark, line, old, new in (
                ("type repeated, refusal first", not_a_mark, 1, other, refused + "," + other),
                ("type repeated, refusal last", refusal("e:2"), 1, refused, other + "," + refused),
                ("second envelope first", refusal("e:2"), 1, '"envelope":{', '"envelope":{},"envelope":{'),
                ("second record first", refusal("e:2"), 1, '{"record":{', '{"record":{},"record":{'),
                ("repeated field on a fill", refusal("e:2"), 0, '"source":"ibkr-adapter"',
                 '"source":"ibkr-adapter","source":"ibkr-adapter"'),
                ("repeated commit field", refusal("e:2"), 2, '{"commit":{', '{"commit":{"sequence":3,')):
            with self.subTest(name):
                group = log_group(2, [fill, mark])
                changed = group[line].replace(old, new, 1)
                self.assertNotEqual(changed, group[line])
                group[line] = changed
                self.path.write_text(chained(prefix + group))
                self.assertIsNone(engine_log.read(self.path).chain_break)
                self.assertIn("repeats a key", self.assert_mark_stops_readers())

    def test_a_line_holding_more_than_one_json_value_is_refused(self):
        fill = ("input", "execution.fill", 5, fill_payload("e.1.01"))
        for name, extra in (("second object", '{"commit":{"sequence":1,"record_hash":"x"}}'), ("text", " x")):
            with self.subTest(name):
                group = log_group(1, [fill, refusal("e:1")])
                group[1] = group[1].rstrip("\n") + extra + "\n"
                self.path.write_text(chained([log_header()] + group))
                path = str(self.path)
                for read in (FollowedEngineLog(path).read, lambda: read_engine_log(path),
                             lambda: list(relay_module.run_chain(path)), lambda: journalled_reports(path)):
                    with self.assertRaises(ResolveRefused):
                        read()

    def test_refusal_causation_must_name_its_groups_input(self):
        fill = ("input", "execution.fill", 5, fill_payload("e.1.01"))
        for kind, version in (relay_module.kinds.BROKER_SNAPSHOT, relay_module.kinds.RECONCILIATION):
            prefix = [log_header()] + log_group(1, [("input", kind, version, {})])
            for cause in ('"causation_id":"e:1",', ''):
                for mark in (refusal("e:2"), ("decision", "strategy.input.refused", 1, {"input_type": "execution.fill"})):
                    with self.subTest(kind=kind, cause=cause, mark=mark):
                        group = log_group(2, [fill, mark])
                        group[1] = group[1].replace('"causation_id":"e:2",', cause)
                        self.path.write_text(chained(prefix + group))
                        self.assert_mark_stops_readers()

    def test_a_refusal_recorded_as_an_input_stops_the_readers(self):
        for kind, version in (relay_module.kinds.BROKER_SNAPSHOT, relay_module.kinds.RECONCILIATION):
            with self.subTest(kind=kind):
                mark = ("input", "strategy.input.refused", 1, {"input_id": "e:1"})
                self.path.write_text(chained([log_header()] + log_group(1, [("input", kind, version, {})])
                                             + log_group(2, [mark])))
                self.assert_mark_stops_readers()

    def test_a_mark_in_a_group_not_yet_committed_is_not_read_without_its_input(self):
        self.write(log_group(1, [("input", "execution.fill", 5, fill_payload("e.1.01")), refusal("e:1")],
                             committed=False))
        self.assertEqual(read_engine_log(str(self.path)).inputs, ())

    def release_groups(self, releases=True):
        """A close releasing a sell, a refused buy and an uncommitted release; with releases False, the inputs alone."""
        sell = {"client_order_id": "c-sell", "side": "sell", "quantity": 20, "send": True}
        unsent = {"client_order_id": "c-shadow", "side": "sell", "quantity": 5, "send": False}
        late = {"client_order_id": "c-late", "side": "sell", "quantity": 7, "send": True}
        close = [("input", "market.session.closed", 1, {"period_end": "x"})]
        fill = [("input", "execution.fill", 5, fill_payload("e.1.01"))]
        if releases:
            close += [("decision", "risk.order.released", 3, sell),
                      ("decision", "risk.order.refused", 3, {"client_order_id": "c-buy"}),
                      ("decision", "risk.order.released", 3, unsent)]
            fill += [("decision", "risk.order.released", 3, late)]
        return (log_group(1, close), log_group(1 + len(close), fill, committed=False)), sell, unsent

    def test_the_engines_released_orders_are_kept_with_the_sequence_of_the_input_that_released_them(self):
        groups, sell, unsent = self.release_groups()
        self.write(*groups)
        log = read_engine_log(str(self.path))
        # A refused order is not a release, and an uncommitted group releases nothing.
        self.assertEqual(log.released, ((1, sell), (1, unsent)))
        self.assertEqual([(r.sequence, r.payload) for r in log.released], [(1, sell), (1, unsent)])

    def test_releases_leave_every_other_reading_unchanged(self):
        # The loop and delivery read the inputs, identity and next sequence:
        # the same log with and without its decisions reads the same. The
        # next sequence follows the last committed input, not the last record.
        groups, _, _ = self.release_groups()
        self.write(*groups)
        with_releases = read_engine_log(str(self.path))
        self.write(*self.release_groups(releases=False)[0])
        without = read_engine_log(str(self.path))
        self.assertEqual(without.released, ())
        self.assertEqual([(i.id, i.event_type, i.schema_version, i.sequence, i.payload) for i in with_releases.inputs],
                         [(i.id, i.event_type, i.schema_version, i.sequence, i.payload) for i in without.inputs])
        self.assertEqual([i.sequence for i in without.inputs], [1])
        self.assertEqual((with_releases.configuration_hash, with_releases.strategy_version),
                         (without.configuration_hash, without.strategy_version))
        self.assertEqual(with_releases.next_sequence, without.next_sequence)
        self.assertEqual(without.next_sequence, 2)

    def test_the_loops_cached_reader_gives_the_releases_as_read(self):
        import loop
        groups, sell, unsent = self.release_groups()
        self.write(*groups)
        cached = loop._StatCachedLog(str(self.path))
        self.assertEqual(cached().released, ((1, sell), (1, unsent)))
        self.assertEqual(cached(), read_engine_log(str(self.path)))

    def test_delivery_reads_the_committed_inputs_as_before(self):
        import delivery
        groups, _, _ = self.release_groups()
        self.write(*groups)
        self.assertIs(delivery.read_engine_log, read_engine_log)
        self.assertEqual([i.id for i in read_engine_log(str(self.path)).inputs], ["e:1"])

    def test_an_unreadable_log_is_refused_never_read_as_empty(self):
        with self.assertRaises(ResolveRefused):
            read_engine_log(str(self.path))
        self.path.write_text('{"journal_version":1}\n')
        with self.assertRaises(ResolveRefused):
            read_engine_log(str(self.path))
        self.write(log_group(2, [("input", "market.session.closed", 1, {})]))
        with self.assertRaises(ResolveRefused):
            read_engine_log(str(self.path))


def _input(engine, n, event_type="market.session.closed"):
    """A synthetic input envelope the stand-in engine commits as its next input."""
    payload = {"period_end": "2026-10-16T20:00:00Z", "n": n}
    raw = json.dumps(payload, separators=(",", ":"))
    return {"id": "input:{}".format(n), "type": event_type, "envelope_version": 1, "schema_version": 1,
            "event_time": "2026-10-16T20:00:00Z", "recorded_at": "2026-10-17T13:30:00Z",
            "sequence": engine.next_sequence, "source": "ibkr-adapter", "strategy_version": engine.strategy_version,
            "configuration_hash": engine.configuration_hash, "payload_hash": hashlib.sha256(raw.encode()).hexdigest(),
            "payload": payload}


class FollowedLogTests(RefusalChecks):
    """The send loop's reading of the engine's log, parsing only what was appended since its last read, is the
    full read's answer for every log, and refuses every log the full read refuses."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = str(Path(self.dir.name) / "engine.log")
        self.engine = LoggedEngine(self.path, approval=run_approval("DU0000001", starting_book=({}, 1000.0)))
        self.parsed = []
        parse = engine_log._json

        def counted(path, n, raw):
            self.parsed.append(n)
            return parse(path, n, raw)
        patcher = mock.patch.object(engine_log, "_json", counted)
        patcher.start()
        self.addCleanup(patcher.stop)

    def commit(self, *ns):
        for n in ns:
            self.engine.decide(_input(self.engine, n))

    def assert_as_full_read(self, followed):
        """followed's reading is the full read's (read_engine_log, run_identity) of the log as it stands."""
        reading = followed.read()
        whole = read_engine_log(self.path)
        self.assertEqual((reading.configuration_hash, reading.strategy_version, reading.next_sequence),
                         (whole.configuration_hash, whole.strategy_version, whole.next_sequence))
        self.assertEqual(followed.identity(), run_identity(self.path))
        self.assertEqual(followed._ids, {i.id for i in whole.inputs})
        for i in whole.inputs:
            self.assertTrue(followed.holds(i.id), i.id)
        self.assertFalse(followed.holds("input:never"))
        full = engine_log.read(self.path)
        self.assertEqual((reading.final_hash, reading.chain_break), (full.final_hash, full.chain_break))
        return reading

    def refused_alike(self, followed):
        """The follower and the full read both refuse the log, with the same message."""
        with self.assertRaises(ResolveRefused) as whole:
            read_engine_log(self.path)
        with self.assertRaises(ResolveRefused) as caught:
            followed.read()
        self.assertEqual(str(caught.exception), str(whole.exception))
        return caught.exception

    def test_an_id_only_mark_stops_on_commit_in_both_append_orders_even_with_a_shared_id(self):
        fill = ("input", "execution.fill", 5, fill_payload("e.1.01"))
        path = Path(self.path)
        for kind, version in (relay_module.kinds.BROKER_SNAPSHOT, relay_module.kinds.RECONCILIATION):
            for first in (True, False):
                for shared in (True, False):
                    with self.subTest(kind=kind, mark_first=first, shared=shared):
                        fill_seq, obs_seq = (1, 3) if first else (2, 1)
                        obs = log_group(obs_seq, [("input", kind, version, {})])
                        named = "e:{}".format(fill_seq if shared else obs_seq)
                        obs[0] = obs[0].replace('"id":"e:{}"'.format(obs_seq), '"id":"{}"'.format(named))
                        mark = ("decision", "strategy.input.refused", 1, {"input_id": named})
                        prefix = [log_header()] + ([] if first else obs)
                        path.write_text(chained(prefix))
                        followed = FollowedEngineLog(self.path)
                        followed.read()
                        lines = prefix + log_group(fill_seq, [fill, mark])
                        path.write_text(chained(lines))
                        self.assert_mark_stops_readers(followed)
                        self.assertFalse(followed.holds(named))
                        if first:
                            path.write_text(chained(lines + obs))
                            self.assert_mark_stops_readers(followed)

    def test_a_misplaced_observation_mark_stops_both_readers(self):
        unrelated = ("input", "market.session.closed", 1, {})
        path = Path(self.path)
        for kind, version in (relay_module.kinds.BROKER_SNAPSHOT, relay_module.kinds.RECONCILIATION):
            prefix = [log_header()] + log_group(1, [("input", kind, version, {})])
            for payload in (refusal("e:1", kind)[3], {"input_id": "e:1"}, {"input_type": kind}):
                mark = ("decision", "strategy.input.refused", 1, payload)
                damaged = chained(prefix + log_group(2, [unrelated, mark]))
                with self.subTest(kind=kind, payload=payload, read="initial"):
                    path.write_text(damaged)
                    self.assert_stopped(self.refused_alike(FollowedEngineLog(self.path)))
                for change, before in (("append", prefix), ("rewrite", [log_header()] + log_group(1, [unrelated]))):
                    with self.subTest(kind=kind, payload=payload, read=change):
                        path.write_text(chained(before))
                        followed = FollowedEngineLog(self.path)
                        followed.read()
                        self.assertTrue(followed.holds("e:1"))
                        path.write_text(damaged)
                        self.refused_alike(followed)
                        self.assertFalse(followed.holds("e:1"))
                        self.refused_alike(followed)

    def test_marked_observations_are_refused_before_discarding_decisions(self):
        for kind, version in (relay_module.kinds.BROKER_SNAPSHOT, relay_module.kinds.RECONCILIATION):
            failed = ("decision", "strategy.input.refused", 2, {"input_id": "e:2", "input_type": kind,
                                                               "outcome": "processing_failed", "reason": "failed"})
            for mark in (refusal("e:2", kind), failed, refusal("wrong-id", kind)):
                with self.subTest(kind=kind, mark=mark):
                    prefix = [log_header()] + log_group(1, [("input", "market.session.closed", 1, {})])
                    Path(self.path).write_text(chained(prefix))
                    followed = FollowedEngineLog(self.path)
                    followed.read()
                    Path(self.path).write_text(chained(prefix + log_group(2, [("input", kind, version, {}), mark])))
                    self.refused_alike(followed)
                    self.assertFalse(followed.holds("e:1"))
                    self.assert_stopped(self.refused_alike(FollowedEngineLog(self.path)))

    def test_each_read_is_the_full_reads_answer_and_parses_only_the_lines_appended(self):
        followed = FollowedEngineLog(self.path)
        self.assertEqual(self.assert_as_full_read(followed).restarted, "unread", "a first read reads the log whole")
        for n in range(1, 41):
            self.commit(n)
            self.parsed.clear()
            reading = followed.read()
            self.assertFalse(reading.restarted)
            self.assertEqual(len(self.parsed), 2, "one record and its commit appended at input {}".format(n))
            self.assert_as_full_read(followed)

    def test_a_group_not_yet_committed_is_read_once_it_is_committed(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1)
        followed.read()
        with open(self.path, "rb") as f:
            whole = f.read()
        self.commit(2)
        with open(self.path, "rb") as f:
            grown = f.read()
        tail = grown[len(whole):]
        record = tail[:tail.index(b"\n") + 1]
        Path(self.path).write_bytes(whole + record + b'{"commit":')
        self.assert_as_full_read(followed)
        self.assertFalse(followed.holds("input:2"))
        Path(self.path).write_bytes(grown)
        self.parsed.clear()
        reading = followed.read()
        self.assertFalse(reading.restarted)
        self.assertTrue(followed.holds("input:2"))
        self.assertEqual(reading.next_sequence, read_engine_log(self.path).next_sequence)

    def test_a_read_that_sees_a_commit_then_an_uncommitted_record_keeps_only_the_bytes_up_to_the_commit(self):
        # The kept hash is of the bytes up to the last commit read, never of
        # a record after it: the next read parses only the tail.
        followed = FollowedEngineLog(self.path)
        followed.read()
        self.commit(1)
        before = Path(self.path).read_bytes()
        self.commit(2)
        grown = Path(self.path).read_bytes()
        record = grown[len(before):grown.index(b"\n", len(before)) + 1]
        Path(self.path).write_bytes(before + record)
        reading = followed.read()
        self.assertFalse(reading.restarted)
        self.assertTrue(followed.holds("input:1"))
        self.assertFalse(followed.holds("input:2"))
        Path(self.path).write_bytes(grown)
        self.parsed.clear()
        reading = followed.read()
        self.assertFalse(reading.restarted, "the bytes up to the last commit read are unchanged")
        self.assertEqual(len(self.parsed), 2, "only the record and its commit after the last commit read")
        self.assert_as_full_read(followed)

    def test_a_refused_read_keeps_nothing_so_the_next_read_is_whole(self):
        # A refused read may have read commits before the line it refused;
        # what it read of them is never kept.
        followed = FollowedEngineLog(self.path)
        self.commit(1)
        followed.read()
        self.commit(2, 3)
        good = Path(self.path).read_bytes()
        Path(self.path).write_bytes(good + b'{"neither":1}\n')
        self.refused_alike(followed)
        Path(self.path).write_bytes(good)
        self.commit(4)
        reading = self.assert_as_full_read(followed)
        self.assertEqual(reading.restarted, "unread")
        self.assertTrue(followed.holds("input:2"))

    def edit(self, old, new):
        """Rewrite the log in place, its inode kept, with its first old bytes replaced by new."""
        data = Path(self.path).read_bytes()
        self.assertIn(old, data)
        with open(self.path, "r+b") as f:
            f.write(data.replace(old, new, 1))
            f.truncate()

    def test_an_earlier_record_changed_so_it_no_longer_reads_is_refused_as_the_full_read_refuses_it(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1, 2, 3)
        followed.read()
        self.commit(4)
        self.edit(b'"n":2', b'"n":7')  # the payload no longer matches its hash
        caught = self.refused_alike(followed)
        self.assertIn("payload hash", str(caught))
        self.refused_alike(followed)

    def test_an_earlier_record_changed_so_it_still_reads_is_read_whole_again_never_from_what_was_kept(self):
        # The full read takes a record whose envelope changed with its payload
        # hash intact (its chain breaks there); the follower must give that
        # same answer, not the one it kept from before the change.
        followed = FollowedEngineLog(self.path)
        self.commit(1, 2, 3)
        followed.read()
        self.edit(b'"id":"input:2"', b'"id":"input:9"')
        reading = self.assert_as_full_read(followed)
        self.assertEqual(reading.restarted, "bytes")
        self.assertFalse(followed.holds("input:2"))
        self.assertTrue(followed.holds("input:9"))
        self.assertIsNotNone(reading.chain_break)

    def test_the_run_approval_changed_in_place_changes_the_identity_as_the_full_read_does(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1)
        followed.read()
        before = followed.identity()
        self.edit(b'"id":"operator-run-approved:first-run:', b'"id":"operator-run-approved:other-run:')
        self.assert_as_full_read(followed)
        self.assertNotEqual(followed.identity(), before)

    def test_a_truncated_log_is_read_whole_again(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1, 2, 3)
        followed.read()
        data = Path(self.path).read_bytes()
        lines = data.splitlines(keepends=True)
        # Cut back into the committed groups, at a commit and in a record.
        for cut in (b"".join(lines[:-2]), b"".join(lines[:-1])[:-20], b"".join(lines[:1])[:-5]):
            Path(self.path).write_bytes(data)
            followed.read()
            with open(self.path, "r+b") as f:
                f.truncate(len(cut))
            try:
                read_engine_log(self.path)
            except ResolveRefused:
                self.refused_alike(followed)
                continue
            self.assertEqual(self.assert_as_full_read(followed).restarted, "shorter")

    def test_a_replaced_file_is_read_whole_again(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1, 2)
        followed.read()
        other = str(Path(self.dir.name) / "other.log")
        LoggedEngine(other, approval=run_approval("DU0000002", starting_book=({}, 5.0)))
        os.replace(other, self.path)
        reading = self.assert_as_full_read(followed)
        self.assertEqual(reading.restarted, "file")
        self.assertFalse(followed.holds("input:1"))

    def test_a_replaced_file_with_the_same_bytes_and_more_is_read_whole_again(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1)
        followed.read()
        data = Path(self.path).read_bytes()
        self.commit(2)
        grown = Path(self.path).read_bytes()
        # Written beside the original, then renamed over it, so the
        # replacement never reuses the original's inode.
        other = Path(self.dir.name) / "other.log"
        other.write_bytes(grown)
        os.replace(other, self.path)
        self.assertTrue(data and grown.startswith(data))
        self.assertEqual(self.assert_as_full_read(followed).restarted, "file")

    def test_a_replaced_unreadable_file_is_refused(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1)
        followed.read()
        os.remove(self.path)
        Path(self.path).write_text('{"journal_version":1}\n')
        self.refused_alike(followed)
        os.remove(self.path)
        with self.assertRaises(ResolveRefused):
            followed.read()

    def appended(self, line):
        with open(self.path, "a", encoding="utf-8") as f:
            f.write(line)

    def test_a_record_out_of_sequence_at_the_boundary_is_refused_as_the_full_read_refuses_it(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1)
        followed.read()
        data = Path(self.path).read_bytes()
        self.commit(2)
        tail = Path(self.path).read_bytes()[len(data):].decode()
        Path(self.path).write_bytes(data + tail.replace('"sequence":4,"kind"', '"sequence":5,"kind"', 1).encode())
        caught = self.refused_alike(followed)
        self.assertIn("does not follow", str(caught))

    def test_a_commit_naming_another_record_at_the_boundary_is_refused_as_the_full_read_refuses_it(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1)
        followed.read()
        self.commit(2)
        data = Path(self.path).read_bytes()
        last = data.rstrip(b"\n").rsplit(b"\n", 1)[1]
        commit = json.loads(last)
        commit["commit"]["record_hash"] = "sha256:" + "0" * 64
        Path(self.path).write_bytes(data[:len(data) - len(last) - 1] + json.dumps(commit).encode() + b"\n")
        caught = self.refused_alike(followed)
        self.assertIn("not the commit", str(caught))

    def test_a_chain_broken_at_the_boundary_is_reported_where_the_full_read_reports_it(self):
        followed = FollowedEngineLog(self.path)
        self.commit(1)
        followed.read()
        data = Path(self.path).read_bytes()
        self.commit(2)
        grown = Path(self.path).read_bytes()
        tail = grown[len(data):].decode()
        record_hash = json.loads(tail.splitlines()[0])["record"]["record_hash"]
        Path(self.path).write_bytes(data + tail.replace(record_hash, "sha256:" + "a" * 64).encode())
        self.assertEqual(engine_log.read(self.path).chain_break, 4)
        reading = self.assert_as_full_read(followed)
        self.assertFalse(reading.restarted)
        self.assertEqual(reading.chain_break, 4)
        self.commit(3)
        self.assertEqual(self.assert_as_full_read(followed).chain_break, 4)

    def test_a_log_with_no_committed_input_names_no_run(self):
        path = Path(self.dir.name) / "empty.log"
        path.write_text(log_header())
        followed = FollowedEngineLog(str(path))
        self.assertEqual(followed.read().next_sequence, 1)
        with self.assertRaises(ResolveRefused) as caught:
            followed.identity()
        with self.assertRaises(ResolveRefused) as whole:
            run_identity(str(path))
        self.assertEqual(str(caught.exception), str(whole.exception))

    def test_a_dry_run_without_an_approval_is_named_by_its_configuration(self):
        path = str(Path(self.dir.name) / "dry.log")
        LoggedEngine(path)
        followed = FollowedEngineLog(path)
        followed.read()
        self.assertEqual(followed.identity(), run_identity(path))


if __name__ == "__main__":
    unittest.main()
