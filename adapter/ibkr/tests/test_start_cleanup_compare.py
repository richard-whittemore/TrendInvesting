"""Startup cleanup before broker connection (docs/manual/ibkr-adapter.md, "Never late")."""
import copy
import json
import logging
import sys
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

import loop
import relay
import test_outbox_guard as guard
import urgent_snapshot
from snapshot import RECONCILIATION_TYPE
from test_cleanup_commit_check import change
from test_delivery import RUN, commit

CONFLICT = "carries other content than the input the engine committed"
OTHER = dict(id="other", event_type="test.input", schema_version=1, event_time=guard.AT, payload={})


def candidates(prefix="urgent"):
    reading = guard.reading("margin")
    snapshot = guard.snapshot(prefix + urgent_snapshot.ID_SUFFIX)
    snapshot.pop("run")
    for entry in (reading, snapshot):
        entry["payload"].pop("account_id")
    snapshot["payload"].update(market_open=True, not_as_of_close=urgent_snapshot.WHY)
    ident = snapshot["id"] + ":" + RECONCILIATION_TYPE
    reconciliation = dict(id=ident, event_type=RECONCILIATION_TYPE, schema_version=1, event_time=guard.AT,
                          payload=dict(reconciliation_id=ident, as_of=guard.AT, total_cash=10.0))
    return [reading, reconciliation, snapshot]


class StartCleanupTests(unittest.TestCase):
    waiting = guard.StartTests.waiting

    def prepare(self, moved=False):
        adapter = guard.StartTests.fresh(self, streams=moved)
        self.path = self.engine.path
        self.moved = []
        if moved:
            tail = guard.snapshot("tail")
            tail["payload"].pop("account_id")
            guard.stage(adapter, [tail], queued=0)
            adapter.outbox.append(tail)
            self.moved = [["tail"]]
        return candidates()

    def commit(self, entries):
        for entry in entries:
            commit(self.engine, entry["id"], entry["event_type"], entry["payload"], entry["schema_version"])

    def evidence(self):
        return guard.evidence(self.loop), self.path.read_bytes() if self.path.exists() else None

    def observe(self, entries, *, error=None, reason="", early=False, inject=None, fault=None, running=False):
        """Observe cleanup after resume, before the report journal and broker connect.

        Resume and reply settlement can strike separately (docs/manual/redelivery.md).
        """
        adapter = self.loop
        if entries:
            adapter.outbox.extend(entries)
        before = self.evidence()
        received = list(self.engine.received)
        self.baseline = None
        self.reads, self.strikes, self.fired = [], [], []
        clean, connect = adapter._drop_unsent, loop.Connection.connect_with_backoff
        settle, strike = adapter._settle_waiting, relay.Outbox.strike_all
        phase = "resume"

        def at_cleanup(*args, **kwargs):
            nonlocal phase
            phase = "cleanup"
            if inject:
                inject()
            self.baseline = self.evidence()
            if not inject and not self.moved:
                self.assertEqual(self.baseline, before)
            clean(*args, **kwargs)
            phase = "journal"

        def at_connect(conn):
            nonlocal phase
            phase = "connect"
            self.kept = adapter.outbox.load()
            return connect(conn)

        def at_replay():
            nonlocal phase
            phase = "replay"
            return settle()

        def read(*args, **kwargs):
            if phase == "cleanup":
                self.reads.append(mock.call(*args, **kwargs))
            return relay.read_engine_log(*args, **kwargs)

        def remove(box, ids):
            self.strikes.append((phase, list(ids)))
            if fault and phase == "cleanup" and any(i.endswith(urgent_snapshot.ID_SUFFIX) for i in ids):
                return fault(strike, box, ids)
            return strike(box, ids)

        if running:
            phase, self.baseline = "cleanup", before
        with mock.patch.object(loop.Connection, "connect_with_backoff", autospec=True, side_effect=at_connect) as broker, \
                mock.patch.object(adapter, "_drop_unsent", side_effect=at_cleanup) as cleanup, \
                mock.patch.object(adapter, "_settle_waiting", side_effect=at_replay) as replay, \
                mock.patch.object(loop, "read_engine_log", side_effect=read), \
                mock.patch.object(relay.Outbox, "strike_all", autospec=True, side_effect=remove), \
                self.assertLogs("ibkr", "DEBUG") as journal:
            logging.getLogger("ibkr").debug("observing cleanup")
            run = adapter.step if running else adapter.start
            if error:
                with self.assertRaisesRegex(error, reason) as stopped:
                    run()
                self.message = str(stopped.exception)
                broker.assert_not_called()
                replay.assert_not_called()
                self.assertEqual(self.engine.received, received)
                self.assertEqual(self.evidence(), before if early else self.baseline)
            else:
                run()
                broker.assert_called_once()
                replay.assert_called_once()
        self.assertEqual(cleanup.call_count, 0 if early else 1)
        self.assertEqual(self.baseline is None, early)
        self.assertEqual([ids for when, ids in self.strikes if when == "resume"], self.moved)
        self.cleanup = [ids for when, ids in self.strikes if when == "cleanup"]
        self.drops = [(r.levelname, r.getMessage()) for r in journal.records if " dropped " in r.getMessage()]
        if error:
            self.assertEqual(self.drops, [])
            if not fault:
                self.assertEqual(self.cleanup, [])

    def verified(self):
        self.assertEqual(self.reads, [mock.call(str(self.path), verify_chain=True)])

    def cleaned(self, entries, committed):
        self.observe(entries + [OTHER])
        self.assertEqual(self.kept, [OTHER])
        self.assertEqual(self.cleanup, [[e["id"] for e in entries]])
        self.verified()
        for entry in entries:
            ident = entry["id"]
            names = [(level, message) for level, message in self.drops if relay._shown_id(ident) in message]
            self.assertEqual(sum(message.count(relay._shown_id(ident)) for _, message in names), 1, names)
            level, message = names[0]
            repeated = entry in committed
            self.assertIn("dropped copies already committed" if repeated else "dropped unsent", message)
            self.assertEqual(level, "INFO" if repeated or ident == "margin" else "WARNING")

    def test_start_cleanup_reads_no_log_without_candidates(self):
        for entries in ([], [OTHER]):
            with self.subTest(entries=entries):
                self.prepare()
                self.observe(entries)
                self.assertEqual(self.kept, entries)
                self.assertEqual((self.reads, self.strikes, self.drops), ([], [], []))

    def test_start_cleanup_drops_both_sets_together(self):
        for case in ("all", "time", "twice", "pair", "margin", "half-moved"):
            with self.subTest(case=case):
                entries = self.prepare(moved=case == "half-moved")
                if case == "pair":
                    entries = entries[1:]
                if case == "margin":
                    entries = entries[:1]
                self.commit(entries)
                if case == "time":
                    for entry in entries:
                        entry["event_time"] = "2027-01-14T22:05:01Z"
                if case == "twice":
                    self.engine.committed.pop(entries[0]["id"])
                    self.commit(entries[:1])
                self.cleaned(entries, entries)

    def test_start_cleanup_accounts_for_uncommitted_inputs(self):
        for case in ("absent", "margin committed", "last uncommitted"):
            with self.subTest(case=case):
                entries = self.prepare()
                committed = [] if case == "absent" else entries[:1]
                if case == "last uncommitted":
                    self.commit(entries)
                    lines = self.path.read_bytes().splitlines(keepends=True)
                    self.assertTrue(lines[-1].startswith(b'{"commit":'))
                    self.path.write_bytes(b"".join(lines[:-1]))
                    change(entries[-1])
                    committed = entries[:-1]
                else:
                    self.commit(committed)
                self.cleaned(entries, committed)

    def conflict(self, entries, index, field):
        recorded = copy.deepcopy(entries)
        if field == "type":
            recorded[index]["event_type"] = "test.input"
        elif field == "schema":
            recorded[index]["schema_version"] += 1
        else:
            change(recorded[index])
        self.commit(recorded)
        self.observe(entries, error=relay.OutboxInvalid, reason=CONFLICT)
        self.verified()
        self.assertIn(relay._shown_id(entries[index]["id"]), self.message)

    def test_start_margin_commit_conflict_stops_with_nothing_struck(self):
        for case in ("payload", "type", "schema", "beside urgent", "half-moved"):
            with self.subTest(case=case):
                entries = self.prepare(moved=case == "half-moved")
                self.conflict(entries if case == "beside urgent" else entries[:1], 0, case)

    def test_start_urgent_commit_conflict_strikes_neither_set(self):
        for index in (-2, -1):
            for case in ("payload", "type", "schema", "urgent only"):
                with self.subTest(index=index, case=case):
                    entries = self.prepare()
                    self.conflict(entries[1:] if case == "urgent only" else entries, index, case)

    def test_start_cleanup_checks_every_commit(self):
        for index in range(3):
            for differs in ("earlier", "later"):
                with self.subTest(index=index, differs=differs):
                    entries = self.prepare()
                    other = copy.deepcopy(entries[index])
                    change(other)
                    self.commit(entries)
                    self.engine.committed.pop(other["id"])
                    self.commit([other])
                    if differs == "earlier":
                        entries[index] = other
                    self.observe(entries, error=relay.OutboxInvalid, reason=CONFLICT)
                    self.verified()

    def damage(self, inject, reason, late):
        if not late:
            inject()
        self.observe(self.entries, error=relay.ResolveRefused, reason=reason,
                     early=not late, inject=inject if late else None)
        if late:
            self.verified()
        else:
            self.assertEqual(self.reads, [])

    def test_start_cleanup_requires_a_readable_log(self):
        def malformed():
            with self.path.open("ab") as f:
                f.write(b"{broken\n")

        for case in ("missing", "early", "late", "torn tail"):
            with self.subTest(case=case):
                self.entries = self.prepare()
                self.commit(self.entries)
                if case == "missing":
                    self.damage(self.path.unlink, "cannot read", False)
                elif case == "torn tail":
                    with self.path.open("ab") as f:
                        f.write(b"{broken")
                    self.cleaned(self.entries, self.entries)
                    self.assertTrue(self.path.read_bytes().endswith(b"{broken"))
                else:
                    self.damage(malformed, "not JSON", case == "late")

    def test_start_cleanup_requires_an_intact_chain(self):
        def edit():
            data = self.path.read_bytes()
            self.assertIn(b'"id":"margin"', data)
            self.path.write_bytes(data.replace(b'"id":"margin"', b'"id":"hidden"', 1))
            self.assertNotIn("margin", [i.id for i in relay.read_engine_log(self.path).inputs])

        for late in (False, True):
            with self.subTest(late=late):
                self.entries = self.prepare()
                self.commit(self.entries)
                self.damage(edit, "breaks its record hash chain", late)

    def test_start_without_cleanup_candidates_replays_the_pending_input(self):
        for index in range(3):
            with self.subTest(index=index):
                entries = self.prepare()
                envelope = self.waiting(entries[index], committed=True)
                before = len(self.engine.received)
                self.observe([OTHER])
                self.assertEqual(self.kept, [OTHER])
                self.assertEqual((self.reads, self.cleanup, self.drops), ([], [], []))
                self.assertEqual(self.engine.received[before:], [envelope])
                self.assertIsNone(self.loop.pending.load())

    def pending_stop(self, entries, inject=None):
        self.observe(entries, error=relay.OutboxInvalid, reason="pending input file", inject=inject)
        self.assertEqual(self.reads, [])
        last = self.message.splitlines()[-1]
        self.assertIn(guard.CHECK_PENDING + " before anything restarts.", last[:guard.PAGE_REASON])
        self.assertIn(guard.STOP, last)

    def test_start_cleanup_refuses_matching_pending(self):
        for index in range(3):
            for case in ("beside others", "only copy", "already struck", "before commit"):
                with self.subTest(index=index, case=case):
                    entries = self.prepare()
                    pending = entries.pop(index)
                    if case == "only copy":
                        entries = []
                    self.commit(entries)
                    self.waiting(pending, committed=case != "before commit")
                    if case != "already struck":
                        entries.append(pending)
                    self.pending_stop(entries)

    def test_start_cleanup_refuses_unrelated_pending_input(self):
        entries = self.prepare()
        self.waiting(OTHER)
        self.pending_stop(entries)

    def test_start_cleanup_refuses_a_mismatched_pending_copy(self):
        entries = self.prepare()
        self.waiting(copy.deepcopy(entries[0]), committed=True)
        change(entries[0])
        self.pending_stop(entries)

    def test_start_cleanup_refuses_pending_after_guard(self):
        for content in (b"null", b"", b"\xff"):
            with self.subTest(content=content):
                entries = self.prepare()
                path = Path(self.loop.pending.path)
                self.pending_stop(entries, inject=lambda: path.write_bytes(content))

    def test_start_cleanup_refuses_failed_pending_lookup(self):
        entries = self.prepare()
        self.waiting(OTHER)
        with guard.NullPendingPresenceTests.unlookable(self.loop):
            self.pending_stop(entries)

    def test_start_cleanup_refuses_reordered_pending_payload(self):
        entries = self.prepare()
        envelope = self.waiting(entries[0], committed=True)
        payload = dict(reversed(list(envelope["payload"].items())))
        self.loop.pending.save(dict(envelope, payload=payload))
        saved = self.loop.pending.load()
        self.assertNotEqual(list(saved["payload"]), list(envelope["payload"]))
        self.assertEqual(saved["payload_hash"], envelope["payload_hash"])
        self.pending_stop(entries)

    def test_cleanup_refuses_retirement_ids_on_margin_readings(self):
        for running in (False, True):
            for suffix in ("tw-paper-1", "tw-paper-1:input-1"):
                with self.subTest(running=running, suffix=suffix):
                    entries = self.prepare()
                    if running:
                        self.loop.start()
                    entries[0]["id"] = relay.RETIRED_ID + suffix
                    self.observe(entries, error=relay.OutboxInvalid, reason="retirement ID", running=running)
                    self.assertIn(relay._shown_id(entries[0]["id"]), self.message)
                    self.assertIn(guard.STOP, self.message)
                    self.assertEqual(self.reads, [])

    def test_cleanup_refuses_a_run_tagged_margin_reading_queued_after_the_guard(self):
        # The guard refuses a batched margin reading saved before it runs
        # (test_outbox_text_preserved); one another writer queues after it
        # is refused by cleanup's own check (docs/manual/ibkr-adapter.md, "Never late").
        for running in (False, True):
            with self.subTest(running=running):
                entries = self.prepare()
                if running:
                    self.loop.start()
                tagged = dict(entries[0], run=RUN)
                self.observe(entries[1:], error=relay.OutboxInvalid, reason="run tag", running=running,
                             inject=lambda: self.loop.outbox.append(tagged))
                self.assertIn(guard.STOP, self.message)
                self.assertEqual(self.reads, [])

    def test_start_cleanup_outbox_failures_strike_nothing(self):
        def fail(*args):
            self.fired.append(case)
            raise OSError("synthetic strike failure")

        def fault(strike, box, ids):
            target = (box, "_read") if case == "locked read" else (relay.os, "fsync")
            with mock.patch.object(*target, side_effect=fail):
                return strike(box, ids)

        for case in ("locked read", "before replace"):
            with self.subTest(case=case):
                entries = self.prepare()
                self.commit(entries)
                self.observe(entries, error=relay.OutboxInvalid, reason="synthetic strike failure", fault=fault)
                self.assertEqual(self.fired, [case])
                self.assertEqual(self.cleanup, [[e["id"] for e in entries]])
                self.verified()

    def test_start_cleanup_refuses_ids_the_engine_reads_differently(self):
        for running in (False, True):
            for case in ("margin", "reconciliation", "snapshot", "pending"):
                with self.subTest(running=running, case=case):
                    entries = self.prepare()
                    if running:
                        self.loop.start()
                    if case == "pending":
                        entries[0]["id"] = "p\ufffd"
                        self.waiting(dict(entries[0], id="p\ud800"))
                    else:
                        index = ("margin", "reconciliation", "snapshot").index(case)
                        damaged = candidates("u\ud800")[index]
                        replacement = candidates("u\ufffd")[index]
                        if case == "margin":
                            damaged["id"], replacement["id"] = "m\ud800", "m\ufffd"
                        entries[index] = damaged
                        change(replacement)
                        self.commit([replacement])
                    if case == "pending" and not running:
                        self.pending_stop(entries)
                        continue
                    self.observe(entries, error=relay.OutboxInvalid, reason="not valid UTF-8 text, kept unsent",
                                 running=running)
                    self.assertEqual(self.reads, [])
                    self.assertEqual(guard.CHECK_PENDING in self.message, case == "pending")
                    self.assertIn(guard.STOP, self.message)

    def test_duplicate_pending_financial_field_stops_before_replay_with_safe_last_value(self):
        for index, field in ((0, "excess_liquidity"), (1, "total_cash"), (2, "excess_liquidity"),
                             (3, "net_liquidation")):
            with self.subTest(index=index, field=field):
                entry = (self.prepare() + [guard.account()])[index]
                self.waiting(entry)
                path = Path(self.loop.pending.path)
                key = json.dumps(field).encode() + b":"
                original = path.read_bytes()
                self.assertEqual(original.count(key), 1)
                path.write_bytes(original.replace(key, key + b"0," + key))
                self.assertEqual(self.loop.pending.load()["payload"][field], entry["payload"][field])
                guard.StartTests.refused(self, f'states the field "{field}" twice')

    def test_start_cleanup_refuses_a_pending_field_stated_twice(self):
        for index, field in ((0, "excess_liquidity"), (1, "total_cash"), (2, "excess_liquidity")):
            with self.subTest(index=index, field=field):
                entries = self.prepare()
                pending = entries[index]
                self.commit([e for e in entries if e is not pending])
                self.waiting(pending, committed=True)
                path = Path(self.loop.pending.path)
                key = json.dumps(field).encode() + b":"
                original = path.read_bytes()
                self.assertGreaterEqual(original.count(key), 1)
                path.write_bytes(original.replace(key, key + b"10," + key, 1))
                self.assertEqual(self.loop.pending.load()["payload"][field], pending["payload"][field],
                                 "the ordinary read keeps the last")
                self.observe(entries, error=relay.OutboxInvalid, reason=f'states the field "{field}" twice', early=True)

    def test_start_cleanup_runs_before_a_held_report_rewrites_the_outbox(self):
        entries = self.prepare()
        entries[1]["payload"]["total_cash"] = 0.005
        self.commit(entries)
        self.loop.outbox.extend(entries)
        box = Path(self.loop.outbox.path)
        original = box.read_bytes()
        self.assertEqual(original.count(b"0.005"), 1)
        inexact = original.replace(b"0.005", b"0.0049999999999999999999")
        box.write_bytes(inexact)
        journal, released = loop.OrderReportJournal, []

        def releasing(account, client, sink, *args, **kwargs):
            # A held report released during the journal's start goes to the
            # outbox, whose write rewrites every queued entry (reports.py).
            released.append(True)
            sink(SimpleNamespace(event_type=loop.LIFECYCLE_TYPE, schema_version=1,
                                 payload={"occurred_at": guard.AT}))
            return journal(account, client, sink, *args, **kwargs)

        sent = list(self.engine.received)
        with mock.patch.object(loop, "OrderReportJournal", side_effect=releasing), \
                mock.patch.object(loop.Connection, "connect_with_backoff", autospec=True,
                                  side_effect=AssertionError("connected")) as broker, \
                self.assertRaisesRegex(relay.OutboxInvalid, CONFLICT):
            self.loop.start()
        broker.assert_not_called()
        self.assertEqual(released, [])
        self.assertEqual(box.read_bytes(), inexact)
        self.assertEqual(self.engine.received, sent)

    def test_start_cleanup_failure_after_replace_names_what_it_struck(self):
        for committed in (1, 0, 3):
            with self.subTest(committed=committed):
                self.struck_after_replace(committed)

    def struck_after_replace(self, committed):
        entries = self.prepare()
        self.commit(entries[:committed])
        self.loop.outbox.extend(entries + [OTHER])
        strike, calls = relay.Outbox.strike_all, []

        def failing(box, ids):
            real = relay.os.fsync

            def fsync(fd):
                calls.append(fd)
                if len(calls) == 2:
                    raise OSError("synthetic directory fsync failure")
                return real(fd)

            with mock.patch.object(relay.os, "fsync", side_effect=fsync):
                return strike(box, ids)

        with mock.patch.object(relay.Outbox, "strike_all", autospec=True, side_effect=failing), \
                mock.patch.object(loop.Connection, "connect_with_backoff", autospec=True,
                                  side_effect=AssertionError("connected")) as broker, \
                self.assertRaisesRegex(relay.OutboxInvalid, "outbox cleanup failed") as stopped:
            self.loop.start()
        broker.assert_not_called()
        self.assertEqual(len(calls), 2, "the second fsync is the folder's, after the replace")
        self.assertEqual(self.loop.outbox.load(), [OTHER])
        message = str(stopped.exception)
        reading, reconciliation, snapshot = (relay._shown_id(e["id"]) for e in entries)
        shown = ["margin reading " + reading, "reconciliation " + reconciliation, "snapshot " + snapshot]
        self.assertIn("synthetic directory fsync failure", message)
        self.assertIn("committed: {}; unsent: {}\n".format(", ".join(shown[:committed]) or "none",
                                                          ", ".join(shown[committed:]) or "none"), message)
        self.assertIn(guard.STOP, message)

    def test_cleanup_refuses_a_margin_reading_with_a_stream_envelope(self):
        # The adapter saves a margin reading as an ordinary entry only; an
        # envelope-bearing copy would be sent as its envelope, which nothing
        # here compares (docs/manual/ibkr-adapter.md, "Never late"). The
        # guard refuses one saved before it runs, so this one is queued after.
        for running in (False, True):
            for case in ("pending other source", "pending same source", "not pending"):
                with self.subTest(running=running, case=case):
                    entries = self.prepare()
                    if running:
                        self.loop.start()
                    reading = entries[0]
                    envelope = self.loop._envelope(reading, relay.read_engine_log(self.site.engine_log))
                    if case != "not pending" and not running:
                        envelope = self.waiting(reading, committed=True)
                    stated = dict(envelope, source="other") if case == "pending other source" else envelope
                    batched = dict(reading, envelope=stated)
                    self.observe(entries[1:], error=relay.OutboxInvalid, reason="stream envelope", running=running,
                                 inject=lambda: self.loop.outbox.append(batched))
                    self.assertEqual(self.reads, [])
                    self.assertIn(guard.STOP, self.message)
                    self.assertEqual(guard.CHECK_PENDING in self.message, case != "not pending" and not running)

    def test_start_cleanup_refuses_an_ambiguous_outbox_entry_after_the_guard(self):
        entries = self.prepare()
        unclear = dict(entries[2], id="plain")

        def inject():
            self.loop.pending.save(self.loop._envelope(OTHER, relay.read_engine_log(self.site.engine_log)))
            self.loop.outbox.append(unclear)

        self.observe(entries, error=relay.OutboxInvalid, reason="cannot be judged", inject=inject)
        self.assertIn(relay._shown_id(unclear["id"]), self.message)
        self.assertIn(guard.CHECK_PENDING, self.message)
        self.assertEqual(self.reads, [])

    def test_cleanup_stop_puts_the_check_ibkr_line_on_the_page(self):
        # A private failed-unit page keeps PAGE_REASON characters of the last
        # journal line, here the CLI's own (cli.py; internal/report.UnitFailedReason).
        long = "alarm:" + "x" * 200
        for case in ("strike failure", "conflict", "pending file", "unsafe id"):
            with self.subTest(case=case):
                entries = self.prepare()
                entries[1:] = candidates(long)[1:]
                self.commit(entries)
                running = case != "pending file"
                if running:
                    self.loop.start()
                self.waiting(dict(OTHER, id="waiting:" + "y" * 200))
                if case == "conflict":
                    change(entries[2])
                if case == "unsafe id":
                    entries[0] = dict(entries[0], id="m\ud800")
                fault = None
                if case == "strike failure":
                    def fault(strike, box, ids):
                        failure = OSError(5, "Input/output error: synthetic fsync failure")
                        with mock.patch.object(relay.os, "fsync", side_effect=failure):
                            return strike(box, ids)
                self.observe(entries, error=relay.OutboxInvalid, fault=fault, running=running)
                last = "adapter stopped: OutboxInvalid: {}".format(self.message).splitlines()[-1]
                self.assertIn(guard.CHECK_PENDING + " before anything restarts.", last[:guard.PAGE_REASON], last)
                self.assertIn(guard.STOP, last)

    def test_start_cleanup_refuses_a_pending_sequence_change(self):
        entries = self.prepare()
        envelope = self.waiting(entries[0], committed=True)
        self.loop.pending.save(dict(envelope, sequence=envelope["sequence"] + 1))
        self.pending_stop(entries)

    def test_cleanup_log_refusal_keeps_the_check_ibkr_line(self):
        def malformed():
            with self.path.open("ab") as f:
                f.write(b"{broken\n")

        def edit():
            data = self.path.read_bytes()
            self.path.write_bytes(data.replace(b'"id":"margin"', b'"id":"hidden"', 1))

        for case, inject, reason in (("corrupt", malformed, "not JSON"),
                                     ("chain", edit, "breaks its record hash chain")):
            with self.subTest(case=case):
                entries = self.prepare()
                self.commit(entries)
                self.loop.start()
                self.waiting(dict(OTHER, id="waiting:" + "y" * 200))
                self.observe(entries, error=relay.ResolveRefused, reason=reason, inject=inject, running=True)
                self.verified()
                last = "adapter stopped: ResolveRefused: {}".format(self.message).splitlines()[-1]
                self.assertIn(guard.CHECK_PENDING + " before anything restarts.", last[:guard.PAGE_REASON], last)
                self.assertIn(guard.STOP, last)
