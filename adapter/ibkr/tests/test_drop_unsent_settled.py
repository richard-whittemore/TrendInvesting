"""Outbox cleanup checks .run-ended before it strikes (docs/manual/redelivery.md, "What can go wrong").

Cleanup strikes nothing until every candidate named by .run-ended matches
that record, with the drain's comparison and the drain's reason. A match
only passes the candidate on to the commit check; it never bypasses it.
"""
import contextlib
import copy
import logging
import re
import sys
import unittest
from pathlib import Path
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

import loop
import relay
import test_outbox_guard as guard
import test_start_cleanup_compare as compare
from test_cleanup_commit_check import change

DIFFERS = "differs from .run-ended, kept unsent"
LISTED = "differs from .run-ended (listed), kept unsent"
UNSAFE = "outbox ID or an ID in .run-ended is not valid UTF-8 text, kept unsent"
LAST = "Outbox cleanup stopped:"
KINDS = ("margin", "reconciliation", "snapshot")
BEHIND = dict(id="behind", event_type="test.input", schema_version=1, event_time=guard.AT, payload={})


class DropUnsentSettledTests(unittest.TestCase):
    waiting = guard.StartTests.waiting
    commit = compare.StartCleanupTests.commit
    evidence = compare.StartCleanupTests.evidence
    observe = compare.StartCleanupTests.observe
    verified = compare.StartCleanupTests.verified
    cleaned = compare.StartCleanupTests.cleaned

    def prepare(self, running, prefix="urgent"):
        """Candidates in index order margin, reconciliation, snapshot; a running loop has started first."""
        guard.StartTests.fresh(self, streams=False)
        self.path = self.engine.path
        self.moved = []
        self.running = running
        if running:
            self.loop.start()
        return compare.candidates(prefix)

    def envelope(self, entry):
        return self.loop._envelope(entry, relay.read_engine_log(self.site.engine_log))

    def settle(self, settled, listed=()):
        """Record one settlement line: settled (an outbox-shaped entry) as the input, listed as its outbox."""
        self.loop.pending.record_run_ended({
            "input": settled if "envelope_version" in settled else self.envelope(settled), "refused": relay.RUN_ENDED,
            "reason": "a fresh run", "run": "run-a", "unsent": [], "outbox": [copy.deepcopy(e) for e in listed],
            "at": "2027-01-15T07:30:00+00:00", "session_date": "2027-01-15"})

    def name(self, entry, role, differ=None):
        """Name entry in .run-ended in role I (settled input) or L (listed behind another input).

        differ, when given, changes the recorded copy: "payload", and for I
        "no source" or "other source", for L "run tag".
        """
        recorded = copy.deepcopy(entry)
        if differ == "payload":
            change(recorded)
        if role == "I":
            envelope = self.envelope(recorded)
            if differ == "no source":
                envelope.pop("source")
            elif differ == "other source":
                envelope["source"] = "other"
            self.settle(envelope)
        else:
            if differ == "run tag":
                recorded["run"] = "run-a"
            self.settle(BEHIND, listed=[recorded])

    def stopped(self, entries, reason, *, error=relay.OutboxInvalid, inject=None):
        """A cleanup stop: nothing struck, no log read, no broker or drain reached, cleanup's last line."""
        with mock.patch.object(loop.Connection, "maintain", autospec=True,
                               side_effect=loop.Connection.maintain) as maintain, \
                mock.patch.object(self.loop, "_drain", wraps=self.loop._drain) as drain:
            self.observe(entries, error=error, reason=re.escape(reason), running=self.running, inject=inject)
        maintain.assert_not_called()
        drain.assert_not_called()
        self.assertEqual(self.reads, [])
        self.assertEqual(self.cleanup, [])
        self.assertTrue(self.message.splitlines()[-1].startswith(LAST), self.message)
        self.assertIn(guard.STOP, self.message.splitlines()[-1])

    def struck(self, entries, committed):
        """Cleanup strikes every candidate in one write after one verified log read, as today."""
        if not self.running:
            self.cleaned(entries, committed)
            return
        adapter = self.loop
        adapter.outbox.extend(entries)
        clean, strike, reads, strikes = adapter._drop_unsent, relay.Outbox.strike_all, [], []
        inside = []

        def at_cleanup(*args, **kwargs):
            inside.append(True)
            try:
                clean(*args, **kwargs)
            finally:
                inside.pop()

        def read(*args, **kwargs):
            if inside:
                reads.append(mock.call(*args, **kwargs))
            return relay.read_engine_log(*args, **kwargs)

        def remove(box, ids):
            if inside:
                strikes.append(list(ids))
            return strike(box, ids)

        with mock.patch.object(adapter, "_drop_unsent", side_effect=at_cleanup), \
                mock.patch.object(loop, "read_engine_log", side_effect=read), \
                mock.patch.object(relay.Outbox, "strike_all", autospec=True, side_effect=remove), \
                self.assertLogs("ibkr", "DEBUG") as journal:
            logging.getLogger("ibkr").debug("observing cleanup")
            adapter.step()
        self.assertEqual(strikes, [[e["id"] for e in entries]])
        self.assertEqual(reads, [mock.call(str(self.path), verify_chain=True)])
        self.assertEqual(adapter.outbox.load(), [])
        for entry in entries:
            said = [r.getMessage() for r in journal.records
                    if " dropped " in r.getMessage() and relay._shown_id(entry["id"]) in r.getMessage()]
            self.assertEqual(len(said), 1, said)
            self.assertIn("dropped copies already committed" if entry in committed else "dropped unsent", said[0])

    def cases(self, roles=("I", "L")):
        for running in (False, True):
            for index, kind in enumerate(KINDS):
                for role in roles:
                    yield running, index, kind, role

    # A copy in .run-ended that differs from the candidate stops cleanup with the drain's reason.
    def test_cleanup_stops_on_a_settled_copy_that_differs(self):
        for running, index, kind, role in self.cases():
            for differ in ("payload",) + (("no source", "other source") if role == "I" else ("run tag",)):
                with self.subTest(running=running, kind=kind, role=role, differ=differ):
                    entries = self.prepare(running)
                    self.name(entries[index], role, differ)
                    self.stopped(entries, DIFFERS if role == "I" else LISTED)
                    self.assertIn(relay._shown_id(entries[index]["id"]), self.message)

    # A copy in .run-ended identical to the candidate lets cleanup strike it.
    def test_cleanup_strikes_an_identical_settled_copy(self):
        for running, index, kind, role in self.cases():
            with self.subTest(running=running, kind=kind, role=role):
                entries = self.prepare(running)
                self.name(entries[index], role)
                self.struck(entries, [])

    # A .run-ended match still meets the commit check: a differing commit
    # stops, an identical one drops it as committed, an unreadable log stops.
    def test_a_settled_match_still_meets_the_commit_check(self):
        for running, index, kind, role in self.cases():
            with self.subTest(running=running, kind=kind, role=role):
                entries = self.prepare(running)
                self.name(entries[index], role)
                recorded = copy.deepcopy(entries)
                change(recorded[index])
                self.commit(recorded)
                self.observe(entries, error=relay.OutboxInvalid, reason=compare.CONFLICT, running=running)
                self.verified()
                self.assertEqual(self.cleanup, [])

    def test_a_settled_match_with_an_identical_commit_is_dropped_as_committed(self):
        for running, index, kind, role in self.cases():
            with self.subTest(running=running, kind=kind, role=role):
                entries = self.prepare(running)
                self.name(entries[index], role)
                self.commit(entries)
                self.struck(entries, entries)

    def test_a_settled_match_still_needs_a_readable_log(self):
        def malformed():
            with self.path.open("ab") as f:
                f.write(b"{broken\n")

        for running, index, kind, role in self.cases():
            with self.subTest(running=running, kind=kind, role=role):
                entries = self.prepare(running)
                self.name(entries[index], role)
                self.commit(entries)
                self.observe(entries, error=relay.ResolveRefused, reason="not JSON", running=running,
                             inject=malformed)
                self.verified()

    # A matching commit never passes a .run-ended conflict.
    def test_a_commit_match_does_not_pass_a_settled_conflict(self):
        for running, index, kind, role in self.cases():
            with self.subTest(running=running, kind=kind, role=role):
                entries = self.prepare(running)
                self.commit(entries)
                self.name(entries[index], role, "payload")
                self.stopped(entries, DIFFERS if role == "I" else LISTED)

    # A .run-ended conflict stops before the engine log is read, whatever the log's state.
    def test_a_settled_conflict_stops_before_the_log_is_read(self):
        def malformed():
            with self.path.open("ab") as f:
                f.write(b"{broken\n")

        def edit():
            data = self.path.read_bytes()
            self.path.write_bytes(data.replace(b'"id":"margin"', b'"id":"hidden"', 1))

        for running in (False, True):
            for role in ("I", "L"):
                for case, inject in (("missing", lambda: self.path.unlink()), ("malformed", malformed),
                                     ("chain", edit)):
                    with self.subTest(running=running, role=role, case=case):
                        entries = self.prepare(running)
                        self.commit(entries)
                        self.name(entries[0], role, "payload")
                        self.stopped(entries, DIFFERS if role == "I" else LISTED, inject=inject)

    # One conflict among several candidates strikes none of them.
    def test_one_settled_conflict_strikes_no_candidate(self):
        for running in (False, True):
            with self.subTest(running=running):
                entries = self.prepare(running)
                margin, reconciliation, snapshot = entries
                self.name(margin, "I")
                self.name(snapshot, "L", "payload")
                self.stopped(entries, LISTED)
                self.assertIn(relay._shown_id(snapshot["id"]), self.message)
                for other in (margin, reconciliation):
                    self.assertNotIn(relay._shown_id(other["id"]), self.message)

    # A running conflict with an unrelated pending input stops before replay, with the check-IBKR warning.
    def test_running_settled_conflict_with_an_unrelated_pending_input(self):
        long = "alarm:" + "x" * 200
        for index, kind in enumerate(KINDS):
            with self.subTest(kind=kind):
                entries = self.prepare(True, long)
                self.commit(entries)
                self.waiting(dict(compare.OTHER, id="waiting:" + "y" * 200))
                pending = Path(self.loop.pending.path).read_bytes()
                self.name(entries[index], "I", "payload")
                with mock.patch.object(self.loop, "_settle_waiting", wraps=self.loop._settle_waiting) as replay:
                    self.stopped(entries, DIFFERS)
                replay.assert_not_called()
                self.assertEqual(Path(self.loop.pending.path).read_bytes(), pending)
                last = "adapter stopped: OutboxInvalid: {}".format(self.message).splitlines()[-1]
                self.assertIn(guard.CHECK_PENDING + " before anything restarts.", last[:guard.PAGE_REASON], last)

    def test_running_cleanup_stop_on_an_unreadable_run_ended_keeps_the_cleanup_line(self):
        # A .run-ended damaged while the adapter runs is read first by
        # cleanup; its stop still ends on the cleanup line with the
        # check-IBKR warning (docs/manual/ibkr-adapter.md, "Never late").
        def damage():
            with open(self.loop.pending.run_ended_path, "a", encoding="utf-8") as f:
                f.write("{broken\n")
            return contextlib.nullcontext()

        def unreadable():
            return mock.patch.object(self.loop.pending, "run_ended",
                                     side_effect=PermissionError(13, "Permission denied"))

        for case, make, error, reason in (
                ("malformed", damage, relay.HandoverRecordInvalid, "line 1 is not JSON"),
                ("unreadable", unreadable, relay.OutboxInvalid, "could not be read: [Errno 13] Permission denied")):
            with self.subTest(case=case):
                entries = self.prepare(True)
                self.waiting(dict(compare.OTHER, id="waiting"))
                pending = Path(self.loop.pending.path).read_bytes()
                with make(), mock.patch.object(self.loop, "_settle_waiting",
                                               wraps=self.loop._settle_waiting) as replay:
                    self.stopped(entries, reason, error=error)
                replay.assert_not_called()
                self.assertEqual(Path(self.loop.pending.path).read_bytes(), pending)
                last = "adapter stopped: {}: {}".format(error.__name__, self.message).splitlines()[-1]
                self.assertIn(guard.CHECK_PENDING + " before anything restarts.", last[:guard.PAGE_REASON], last)

    def test_running_cleanup_leaves_the_pending_candidate_to_the_replay_refusal(self):
        # The pending ID is discarded before the settlement check; replay's
        # own "is in .run-ended" stop judges it (docs/manual/redelivery.md).
        entries = self.prepare(True)
        margin, reconciliation, snapshot = entries
        self.waiting(margin)
        self.name(margin, "I", "payload")
        adapter, strike, strikes = self.loop, relay.Outbox.strike_all, []

        def remove(box, ids):
            strikes.append(list(ids))
            return strike(box, ids)

        adapter.outbox.extend(entries)
        with mock.patch.object(relay.Outbox, "strike_all", autospec=True, side_effect=remove), \
                self.assertRaisesRegex(relay.HandoverRecordInvalid, re.escape(
                    "input {} is in .run-ended: replay stopped.".format(relay._shown_id(margin["id"])))):
            adapter.step()
        self.assertEqual(strikes, [[reconciliation["id"], snapshot["id"]]])
        self.assertEqual(adapter.outbox.load(), [margin])

    # An ID in .run-ended that is not valid UTF-8 text stops cleanup, wherever it stands.
    def test_cleanup_stops_on_an_unsafe_settlement_id(self):
        unsafe = dict(BEHIND, id="b\ud800")
        for running in (False, True):
            for case in ("own line, input", "own line, listed", "later line"):
                with self.subTest(running=running, case=case):
                    entries = self.prepare(running)
                    margin = entries[0]
                    if case == "own line, input":
                        self.settle(margin, listed=[unsafe])
                    elif case == "own line, listed":
                        self.settle(unsafe, listed=[margin])
                    else:
                        self.name(margin, "I")
                        self.settle(unsafe)
                    self.assertTrue(self.loop.pending.run_ended(), "the reader accepts a lone surrogate")
                    self.stopped(entries, UNSAFE)

    def test_an_unsafe_candidate_id_keeps_the_earlier_stop(self):
        for running in (False, True):
            with self.subTest(running=running):
                entries = self.prepare(running)
                entries[0] = dict(entries[0], id="m\ud800")
                self.settle(dict(BEHIND, id="b\ud800"))
                self.stopped(entries, "an outbox ID or the pending input ID is not valid UTF-8 text, kept unsent")


if __name__ == "__main__":
    unittest.main()
