"""Running cleanup must check both sets of unsent inputs before striking either.

See docs/manual/ibkr-adapter.md, "Never late". The engine log, broker and
figures are synthetic.
"""
import copy
import sys
import unittest
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

import test_urgent_snapshot as urgent
from margin_reading import MARGIN_READING_TYPE
from outbox_guard import WhileRunningRefused, check_while_running
from relay import OutboxInvalid, ResolveRefused, _shown_id, read_engine_log
from reports import FILL_TYPE, FILL_VERSION
from snapshot import BROKER_SNAPSHOT_TYPE, RECONCILIATION_TYPE
from test_delivery import commit
from test_reading_duplicate_execution import FILL
from wire import marketdata_module


def queued(envelope):
    return {"id": envelope["id"], "event_type": envelope["type"], "schema_version": envelope["schema_version"],
            "event_time": envelope["event_time"], "payload": copy.deepcopy(envelope["payload"])}


def change(entry):
    field = "total_cash" if entry["event_type"] == RECONCILIATION_TYPE else "excess_liquidity"
    entry["payload"][field] += 1.0


class CleanupTests(unittest.TestCase):
    def recorded(self, which="both"):
        """A fresh started loop and copies of the committed inputs to put back in its outbox."""
        site = urgent.ExtraSnapshotTests()
        self.addCleanup(site.doCleanups)
        site.setUp()
        self.engine, self.path = site.engine, Path(site.engine_log)
        self.loop = site.started()
        if which == "margin":
            site.at(self.loop, 9, 35)
            reading, = self.engine.inputs(MARGIN_READING_TYPE)
            return [queued(reading)]
        site.withheld_only(self.loop)
        self.loop.step()
        inputs = self.engine.inputs()[-3:]
        self.assertEqual([e["type"] for e in inputs], [MARGIN_READING_TYPE, RECONCILIATION_TYPE, BROKER_SNAPSHOT_TYPE])
        return [queued(e) for e in (inputs[1:] if which == "urgent" else inputs)]

    def evidence(self):
        paths = (Path(self.loop.outbox.path), Path(self.loop.pending.path), self.path)
        return [p.read_bytes() if p.exists() else None for p in paths]

    def refused(self, entries=(), error=OutboxInvalid, reason="carries other content than the input the engine committed"):
        loop = self.loop
        if entries:
            loop.outbox.extend(entries)
        if error is not WhileRunningRefused:
            check_while_running(loop.pending, loop.outbox, loop.delivery)
        before = self.evidence()
        with mock.patch.object(loop, "_drain") as drain, \
                mock.patch.object(loop.outbox, "strike_all", wraps=loop.outbox.strike_all) as strike:
            with self.assertRaisesRegex(error, reason) as stop:
                loop.step()
            self.assertIs(type(stop.exception), error)
            drain.assert_not_called()
            strike.assert_not_called()
        self.assertEqual(self.evidence(), before)
        return str(stop.exception)

    def test_conflict_masks_escapes_and_bounds_the_input_id(self):
        reading, = self.recorded("margin")
        reading["id"] = "synthetic:prefixDU1234567suffix\n" + "x" * 500
        commit(self.engine, reading["id"], kind=MARGIN_READING_TYPE,
               version=reading["schema_version"], payload=reading["payload"])
        change(reading)
        message = self.refused([reading])
        self.assertNotIn("DU1234567", message)
        # The ID cannot add a line: the reason, then the stop's own last line.
        reason, last = message.split("\n")
        self.assertIn(r'"synthetic:prefix<account>suffix\n', reason)
        self.assertIn("… carries other content than the input the engine committed", reason)
        self.assertLessEqual(len(reason), 300)
        self.assertTrue(last.startswith("Outbox cleanup stopped: developer intervention required"), last)

    def test_margin_commit_conflict(self):
        for case in ("excess", "number type only", "fill", "event type only"):
            with self.subTest(case=case):
                reading, = self.recorded("margin")
                if case == "excess":
                    change(reading)
                elif case == "number type only":
                    self.assertIs(type(reading["payload"]["excess_liquidity"]), float)
                    self.assertEqual(reading["payload"]["excess_liquidity"], 100000.0)
                    reading["payload"]["excess_liquidity"] = 100000
                elif case == "fill":
                    reading["id"] = "fill"
                    commit(self.engine, "fill", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
                else:
                    reading["id"] = "other"
                    commit(self.engine, "other", kind="test.input", version=reading["schema_version"],
                           payload=reading["payload"])
                self.refused([reading])

    def test_urgent_commit_conflict(self):
        for case in ("reconciliation", "snapshot", "schema only"):
            with self.subTest(case=case):
                pair = self.recorded("urgent")
                if case == "schema only":
                    self.assertNotEqual(pair[1]["schema_version"], 1)
                    pair[1]["schema_version"] = 1
                else:
                    change(pair[0 if case == "reconciliation" else 1])
                self.refused(pair)

    def test_exact_loads_preserves_number_types_and_refuses_rounding(self):
        engine_log = marketdata_module("engine_log")
        integer, amount = engine_log.exact_loads("[9007199254740993, 1.0]")
        self.assertIs(type(integer), int)
        self.assertEqual(integer, 9007199254740993)
        self.assertIs(type(amount), float)
        self.assertEqual(amount, 1.0)
        for text in ("0.0049999999999999999999", "1e-400"):
            with self.subTest(text=text), self.assertRaises(engine_log.Inexact):
                engine_log.exact_loads(text)

    def test_cash_conflict_hidden_by_float_rounding(self):
        reading, = self.recorded("margin")
        reconciliation, snapshot = urgent.urgent_pair("cash")
        reconciliation["payload"]["total_cash"] = 0.005
        commit(self.engine, reconciliation["id"], kind=RECONCILIATION_TYPE,
               version=reconciliation["schema_version"], payload=reconciliation["payload"])
        self.loop.outbox.extend([reading, reconciliation, snapshot])
        path = Path(self.loop.outbox.path)
        saved = path.read_text()
        self.assertEqual(saved.count('"total_cash":0.005'), 1)
        path.write_text(saved.replace('"total_cash":0.005', '"total_cash":0.0049999999999999999999'))
        self.refused()

    def test_neither_cleanup_strikes_on_conflict(self):
        for index, case in enumerate(("margin", "reconciliation", "snapshot")):
            with self.subTest(conflict=case):
                entries = self.recorded()
                change(entries[index])
                self.refused(entries)

    def commit_again(self, entry):
        """Forget only the double's cached reply, leaving both commits on the same chain."""
        ident = entry["id"]
        self.engine.committed.pop(ident)
        commit(self.engine, ident, kind=entry["event_type"], version=entry["schema_version"], payload=entry["payload"])
        inputs = read_engine_log(self.path, verify_chain=True).inputs
        self.assertEqual(sum(i.id == ident for i in inputs), 2)

    def test_cleanup_checks_every_commit(self):
        for which in ("margin", "urgent"):
            for matches in ("first", "last"):
                with self.subTest(which=which, matches=matches):
                    entries = self.recorded(which)
                    second = copy.deepcopy(entries[-1])
                    change(second)
                    self.commit_again(second)
                    if matches == "last":
                        entries[-1] = second
                    self.refused(entries)

    def test_cleanup_requires_a_readable_log(self):
        for which in ("margin", "urgent", "both"):
            with self.subTest(which=which):
                entries = self.recorded(which)
                self.path.unlink()
                self.refused(entries, ResolveRefused, "cannot read")

    def test_cleanup_requires_an_intact_chain(self):
        for which in ("margin", "urgent"):
            with self.subTest(hidden=which):
                entries = self.recorded()
                ident = entries[0 if which == "margin" else -1]["id"]
                original = '"id":"' + ident + '"'
                self.path.write_text(self.path.read_text().replace(original, '"id":"hidden"', 1))
                self.assertNotIn(ident, [i.id for i in read_engine_log(self.path).inputs])
                self.refused(entries, ResolveRefused, "breaks its record hash chain")

    def cleaned(self, entries, kept=None):
        """Observe cleanup alone. Pending replay in the drain can settle a queued copy by ID (ADR 0027)."""
        loop = self.loop
        loop.outbox.extend(entries)
        before = self.evidence()
        with mock.patch.object(loop, "_drain"), mock.patch("loop.read_engine_log", wraps=read_engine_log) as read, \
                mock.patch.object(loop.outbox, "strike_all", wraps=loop.outbox.strike_all) as strike:
            loop.step()
        self.assertEqual(loop.outbox.load(), [kept] if kept else [])
        self.assertEqual(self.evidence()[1:], before[1:])
        gone = [e["id"] for e in entries if e != kept]
        if gone:
            strike.assert_called_once()
            self.assertCountEqual(strike.call_args.args[0], gone)
            read.assert_called_once_with(str(self.path), verify_chain=True)
        else:
            strike.assert_not_called()
            read.assert_not_called()

    def test_cleanup_drops_both_sets_together(self):
        for case in ("exact", "two matching commits", "event time only", "absent", "uncommitted tail"):
            with self.subTest(case=case):
                entries = self.recorded()
                if case == "two matching commits":
                    for entry in entries:
                        self.commit_again(entry)
                elif case == "event time only":
                    for entry in entries:
                        entry["event_time"] = "2026-12-16T15:00:01Z"
                elif case == "absent":
                    entries = [dict(entries[0], id="absent"), *urgent.urgent_pair("absent")]
                elif case == "uncommitted tail":
                    # Leave the last group's valid records without their commit. A difference here is immaterial.
                    lines = self.path.read_bytes().splitlines(keepends=True)
                    self.assertTrue(lines[-1].startswith(b'{"commit":'))
                    self.path.write_bytes(b"".join(lines[:-1]))
                    self.assertNotIn(entries[-1]["id"], [i.id for i in read_engine_log(self.path, verify_chain=True).inputs])
                    change(entries[-1])
                self.cleaned(entries)

    def test_margin_cleanup_distinguishes_committed_and_unsent(self):
        for case in ("committed", "unsent", "mixed"):
            with self.subTest(case=case):
                reading, = self.recorded("margin")
                unsent = dict(reading, id="unsent:DU1234567\n" + "x" * 100)
                entries, expected = [], []
                if case != "unsent":
                    entries.append(reading)
                    expected.append("ibkr margin reading dropped copies already committed: " + _shown_id(reading["id"]))
                if case != "committed":
                    entries.append(unsent)
                    expected.append("ibkr margin reading dropped unsent: {} was not sent when it was read".format(
                        _shown_id(unsent["id"])))
                with self.assertLogs("ibkr", "INFO") as said:
                    self.cleaned(entries)
                messages = [r.getMessage() for r in said.records]
                self.assertCountEqual([m for m in messages if "margin reading dropped" in m], expected)

    def test_urgent_cleanup_distinguishes_committed_and_unsent(self):
        for count in (2, 0, 1):
            with self.subTest(committed=count):
                self.recorded("margin")
                pair = urgent.urgent_pair("alarm" if count else "alarm:DU1234567\n")
                committed, unsent = pair[:count], pair[count:]
                for entry in committed:
                    commit(self.engine, entry["id"], kind=entry["event_type"],
                           version=entry["schema_version"], payload=entry["payload"])
                with self.assertLogs("ibkr", "INFO") as said:
                    self.cleaned(pair)
                repeats = [line for line in said.output if "extra full snapshot" in line and "already committed" in line]
                warnings = [line for line in said.output if "extra full snapshot dropped unsent" in line]
                self.assertEqual(len(repeats), 1 if committed else 0)
                self.assertEqual(len(warnings), 1 if unsent else 0)
                if committed:
                    names = ['{} "{}"'.format(kind, entry["id"])
                             for kind, entry in zip(("reconciliation", "snapshot"), committed)]
                    self.assertTrue(repeats[0].endswith(", ".join(names)), repeats[0])
                if unsent:
                    self.assertTrue(warnings[0].startswith("WARNING:"))
                    names = ", ".join('{} {}'.format(kind, _shown_id(e["id"]))
                                      for kind, e in zip(("reconciliation", "snapshot")[count:], unsent))
                    self.assertIn("dropped unsent: {} was not sent".format(names), warnings[0])

    def test_cleanup_keeps_the_pending_id(self):
        for index, case in enumerate(("margin", "reconciliation", "snapshot")):
            with self.subTest(pending=case):
                entries = self.recorded()
                kept = entries[index]
                self.loop.pending.save(self.engine.committed[kept["id"]][0])
                change(kept)
                self.cleaned(entries, kept)

    def test_no_cleanup_read_without_candidates(self):
        self.recorded()
        self.cleaned([])
        reading, = self.recorded("margin")
        self.loop.pending.save(self.engine.committed[reading["id"]][0])
        self.cleaned([reading], reading)

    def test_running_guard_precedes_commit_conflict(self):
        for case in ("ratio rule", "ends as an extra full snapshot", "pending input has no usable ID"):
            with self.subTest(reason=case):
                entries = self.recorded()
                change(entries[0])
                if case == "ratio rule":
                    entries[-1]["payload"].update(excess_liquidity=1e300, net_liquidation=1e-300)
                elif case == "ends as an extra full snapshot":
                    entries[-1]["payload"]["market_open"] = False
                else:
                    self.loop.pending.save(dict(urgent.as_pending(entries[-1]), id=""))
                self.refused(entries, WhileRunningRefused, case)
