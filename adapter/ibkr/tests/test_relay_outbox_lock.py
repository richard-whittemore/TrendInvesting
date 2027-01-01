"""Ended-run evidence and the outbox writer contract (ADR 0019)."""
import contextlib
import errno
import fcntl
import io
import json
import os
from pathlib import Path
import sys
import unittest
from unittest import mock

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

import test_loop as fixtures
import relay
from relay import Outbox, PendingInput

A, B = "tw-paper-1", "tw-paper-2"
INPUT = "session:1"
OPEN, FLOCK, FSTAT = os.open, fcntl.flock, os.fstat


def report(index):
    entry = json.loads((fixtures.TESTDATA / "paper_reports.json").read_text())[index]
    return dict(entry, id="report:" + str(index), event_time=entry["payload"][("occurred_at", "filled_at")[index]])


class OutboxLockTests(unittest.TestCase):
    def fixture(self, *, pair=False, earlier=False, waiting=True):
        f = self.f = fixtures.LoopTests()
        self.addCleanup(f.doCleanups)
        f.setUp()
        self.pending = p = PendingInput(f.pending)
        self.box = Outbox(f.pending + relay.OUTBOX_SUFFIX)
        self.locks = (p.lock_path, str(Path(f.dir.name) / "engine.lock"), self.box.lock_path)
        if pair:
            second = fixtures.released_order()
            second["payload"]["client_order_id"] = B
            f.engine.decisions[INPUT].append(second)
        if earlier:
            f.committed_by_the_first_run(INPUT)
            p.record_refusal(INPUT, A, "no contract ID")
            relay.resolve(p, A, "never-sent", "checked", today=fixtures.SESSION)
            p.clear()
            f.committed_by_the_first_run("session:2")
            p.clear()
            self.assertIsNone(p.load())
            self.assertEqual(p.handovers(), {})
        elif waiting:
            self.fresh = f.left_waiting_by_the_first_run(INPUT, commits=True)

    def queue(self, *orders):
        entries = []
        for cid in orders:
            order = dict(fixtures.released_order()["payload"], client_order_id=cid)
            scratch = PendingInput(str(Path(self.f.dir.name) / cid))
            relay.retire_order(scratch, order, "session over", "session ended", "adapter",
                               fixtures.RECEIVED, fixtures.SESSION, INPUT)
            [entry] = Outbox(scratch.path + relay.OUTBOX_SUFFIX).load()
            entries.extend([entry, dict(entry, id=entry["id"] + ":" + INPUT)])
        self.box.extend(entries)
        return entries

    def settle(self):
        return relay.settle_ended_run(self.pending, self.f.engine_log, "owner", "run ended")

    def probe(self, path, *, held):
        fd = OPEN(path, os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK)
        try:
            if held:
                with self.assertRaises(BlockingIOError, msg=path):
                    FLOCK(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            else:
                FLOCK(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        finally:
            os.close(fd)

    def released(self, fds, paths):
        for fd in fds:
            with self.assertRaises(OSError) as caught:
                FSTAT(fd)
            self.assertEqual(caught.exception.errno, errno.EBADF)
        for path in paths:
            self.probe(path, held=False)

    @contextlib.contextmanager
    def observe(self, fault=None):
        fds, modes, steps, closed = {}, [], [], []
        real_replace, real_close = os.replace, os.close

        def close(fd):
            if fd in fds.values():
                closed.append(fd)
            real_close(fd)
        error = OSError(errno.EIO, "protected operation")

        def opening(path, *args, **kwargs):
            fd = OPEN(path, *args, **kwargs)
            if path in self.locks:
                self.assertNotIn(path, fds)
                fds[path] = fd
            return fd

        def locking(fd, mode):
            self.assertLess(len(modes), 3, "second outbox flock")
            self.assertEqual(fd, fds[self.locks[len(modes)]])
            modes.append(mode)
            FLOCK(fd, mode)

        def check(step):
            for path in self.locks:
                self.probe(path, held=True)
                self.assertTrue(os.path.samestat(FSTAT(fds[path]), os.lstat(path)))
            steps.append(step)
            if step == fault:
                raise error

        def replace(src, dst, *args, **kwargs):
            if dst == fault:
                check(dst)
            return real_replace(src, dst, *args, **kwargs)

        def wrap(obj, name):
            original = getattr(obj, name)

            def watched(*args, **kwargs):
                if name != "_engine_lock_intact" or len(modes) > 2:
                    check(name)
                result = original(*args, **kwargs)
                if name == "_write_text":
                    check("written")
                return result

            return mock.patch.object(obj, name, watched)

        with contextlib.ExitStack() as stack:
            stack.enter_context(mock.patch.object(os, "open", opening))
            stack.enter_context(mock.patch.object(fcntl, "flock", locking))
            stack.enter_context(mock.patch.object(os, "replace", replace))
            stack.enter_context(mock.patch.object(os, "close", close))
            for obj, names in [(Outbox, ("load", "load_texts", "_write_text")),
                               (relay, ("_never_sent_evidence", "_retirements_of", "_engine_lock_intact")),
                               (PendingInput, ("record_decision", "write_never_sent", "mark"))]:
                for name in names:
                    stack.enter_context(wrap(obj, name))
            yield steps, error
        self.released(fds.values(), self.locks)
        self.assertEqual(closed, [fds[path] for path in reversed(self.locks)])
        self.assertEqual(modes, [fcntl.LOCK_EX | fcntl.LOCK_NB, fcntl.LOCK_SH | fcntl.LOCK_NB, fcntl.LOCK_EX])

    def test_one_lock_from_load_through_strike(self):
        for number in ("NaN", "-Infinity", "1e309", None):
            with self.subTest(number=number):
                self.fixture()
                p = self.pending
                entries = self.queue(A) if number else []
                path = Path(self.box.path)
                if number:
                    raw = ('{"event_time":"2026-10-16T20:30:00Z",\r\n "event_type":"x","id":"kept",'
                           '"payload":{"price":' + number + '},"schema_version":1}')
                    path.write_bytes(("[" + raw + "," + path.read_bytes().decode()[1:]).encode())
                kept = [t for e, t in self.box.load_texts() if e not in entries]
                with self.observe() as (steps, _):
                    self.assertEqual(self.settle().settled, (A,))
                self.assertEqual(steps, ["load", "_never_sent_evidence", "_retirements_of", "_engine_lock_intact",
                                         "record_decision", "write_never_sent", "mark", "load_texts"]
                                 + (["_write_text", "written"] if entries else []))
                self.assertEqual([t for _, t in self.box.load_texts()], kept)
                self.assertEqual([d["outbox"] for d in p.decisions()], [entries])
                self.assertEqual(len(p.never_sent()), 1)
                self.assertEqual(p.handovers(), {A: relay.NEVER_SENT})

    @contextlib.contextmanager
    def inject(self, index):
        original = Outbox._locked
        entered, snapshot = [], []

        def before(box, *args, **kwargs):
            if not entered:
                entered.append(box.path)
                Outbox(box.path).append(report(index))
                snapshot.extend(box.load_texts())
            return original(box, *args, **kwargs)

        with mock.patch.object(Outbox, "_locked", before):
            yield snapshot
        self.assertEqual(entered, [self.box.path])

    def refused_report(self, done, withdrawal):
        self.assertEqual([cid for cid, _ in done.refused], [A])
        self.assertIn("IBKR reported on it", done.refused[0][1])
        self.assertEqual(done.withdrawn, done.refused if withdrawal else ())
        self.assertNotIn(A, done.settled + done.kept + done.sent)

    def check_unmarked_guidance(self, message):
        self.assertNotIn("--sent", message)
        self.assertIn("leave the adapter stopped", message)
        self.assertIn("have a person check IBKR and the saved records", message)

    def test_report_before_lock_defeats_new_or_existing_settlement(self):
        for index in (0, 1):
            for prior in (False, True):
                for cli in (False, True):
                    with self.subTest(index=index, prior=prior, cli=cli):
                        self.fixture(pair=True)
                        p = self.pending
                        other = dict(json.loads((fixtures.TESTDATA / "never_sent.jsonl").read_text()), log="other.log")
                        p.write_never_sent([other])
                        if prior:
                            self.assertEqual(self.settle().settled, (A, B))
                            self.assertEqual(self.settle().kept, (A, B))
                            self.assertEqual(len(p.never_sent()), 3)
                            self.assertEqual(p.handovers(), {A: relay.NEVER_SENT, B: relay.NEVER_SENT})
                        history = p.decisions()
                        self.queue(A, B)
                        with self.inject(index) as snapshot:
                            if cli:
                                with contextlib.redirect_stdout(io.StringIO()) as output:
                                    self.assertEqual(self.f.settle_ended_run(), 0)
                                self.assertIn("order " + A + " not settled: IBKR reported on it", output.getvalue())
                                self.assertEqual("settlement withdrawn" in output.getvalue(), prior)
                                if prior:
                                    self.assertIn("resolve --sent", output.getvalue())
                                else:
                                    self.check_unmarked_guidance(output.getvalue())
                            else:
                                done = self.settle()
                                self.refused_report(done, prior)
                                self.assertEqual((done.settled, done.kept), ((), (B,)) if prior else ((B,), ()))
                        self.assertEqual(self.box.load_texts(), [(e, t) for e, t in snapshot
                                                                 if e["payload"].get("client_order_id") != B])
                        self.assertEqual([d["client_order_id"] for d in p.decisions()], [A, B] if prior else [B])
                        if prior:
                            self.assertEqual(p.decisions(), history)
                        self.assertEqual(p.handovers(), {k: relay.NEVER_SENT for k in ([A, B] if prior else [B])})
                        saved, line = p.never_sent()
                        self.assertEqual(saved, other)
                        self.assertEqual(line["retirement"]["client_order_id"], B)

    def test_conflicting_retirement_stops_new_and_prior_settlement(self):
        for prior in (False, True):
            for suffix in ("", ":" + INPUT):
                with self.subTest(prior=prior, suffix=suffix):
                    self.fixture(pair=True)
                    if prior:
                        self.assertEqual(self.settle().settled, (A, B))
                    retirement, _ = self.queue(A)
                    conflict = dict(retirement, id=relay.RETIRED_ID + B + suffix)
                    self.box.extend([report(0), conflict])
                    before = self.evidence()
                    with self.assertRaises(relay.ResolveRefused) as refused:
                        self.settle()
                    self.assertIn(conflict["id"], str(refused.exception))
                    self.assertIn("leave the adapter stopped", str(refused.exception))
                    self.assertEqual(self.evidence(), before)

    def test_retirement_for_another_release_stops_new_and_prior_settlement(self):
        # A reused client order ID cannot identify the releasing input
        # (ADR 0026, "The adapter"). Refuse before settling or withdrawing A.
        for prior in (False, True):
            for other in ("session:2", INPUT + ":extra"):
                with self.subTest(prior=prior, other=other):
                    self.fixture(pair=True)
                    if prior:
                        self.assertEqual(self.settle().settled, (A, B))
                        self.box.append(report(0))
                    _, _, retirement, _ = self.queue(A, B)
                    conflict = dict(retirement, id=retirement["id"] + ":" + other)
                    self.box.append(conflict)
                    before = self.evidence()
                    with self.assertRaises(relay.ResolveRefused) as refused:
                        self.settle()
                    self.assertIn(conflict["id"], str(refused.exception))
                    self.assertIn("leave the adapter stopped", str(refused.exception))
                    self.assertEqual(self.evidence(), before)

    def test_unsafe_retirement_id_stops_new_and_prior_settlement(self):
        for prior in (False, True):
            for selected in (False, True):
                with self.subTest(prior=prior, selected=selected):
                    self.fixture(pair=True)
                    if prior:
                        self.assertEqual(self.settle().settled, (A, B))
                    retirement, _ = self.queue(A)
                    if not selected:
                        self.box.append(report(0))
                    self.box.append(dict(retirement, id=retirement["id"] + ":\ud800"))
                    self.assertIn(b"\\ud800", Path(self.box.path).read_bytes())
                    before = self.evidence()
                    with self.assertRaisesRegex(relay.ResolveRefused, "leave the adapter stopped"):
                        self.settle()
                    self.assertEqual(self.evidence(), before)

    def test_settle_ended_run_cli_refuses_retirement_outside_new_york_date_range(self):
        for field in ("event_time", "retired_at"):
            with self.subTest(field=field):
                self.fixture(pair=True)
                retirement, _ = self.queue(A)
                stamp = "0001-01-01T00:00:00Z"
                if field == "event_time":
                    retirement[field] = stamp
                else:
                    retirement["payload"][field] = stamp
                self.box.append(dict(retirement, id=relay.RETIRED_ID + B,
                                     payload=dict(retirement["payload"], client_order_id=B)))
                before = self.evidence()
                with contextlib.redirect_stderr(io.StringIO()) as err, contextlib.redirect_stdout(io.StringIO()) as out:
                    self.assertEqual(self.f.settle_ended_run(), 1)
                self.assertEqual(out.getvalue(), "")
                self.assertIn("refused: outbox entry", err.getvalue())
                self.assertIn("Nothing was settled, withdrawn or struck", err.getvalue())
                self.assertIn("Keep the files intact and leave the adapter stopped", err.getvalue())
                self.assertIn("for a person to check IBKR and the saved records", err.getvalue())
                self.assertEqual(self.evidence(), before)

    def test_report_before_lock_defeats_earlier_decision_alone(self):
        for index in (0, 1):
            with self.subTest(index=index):
                self.fixture(earlier=True)
                self.queue(A)
                p = self.pending
                history = p.decisions()
                with self.inject(index) as snapshot:
                    done = self.settle()
                self.refused_report(done, False)
                self.check_unmarked_guidance(done.refused[0][1])
                self.assertEqual(self.box.load_texts(), snapshot)
                self.assertEqual((p.decisions(), p.handovers(), p.never_sent()), (history, {}, []))

    def test_protected_io_failure_and_retry(self):
        for stage in range(5):
            with self.subTest(stage=stage):
                self.fixture()
                entries = self.queue(A)
                p = self.pending
                fault = ("load", p.decisions_path, p.never_sent_path, p.handover_path, self.box.path)[stage]
                before = self.evidence()
                with self.observe(fault) as (steps, error), self.assertRaises(OSError) as caught:
                    self.settle()
                self.assertIs(caught.exception, error)
                self.assertEqual(steps[-1], fault)
                after = self.evidence()
                changed = [p.decisions_path, p.never_sent_path, p.handover_path][:max(0, stage - 1)]
                self.assertEqual({path: val for path, val in after.items() if path not in changed}, before)
                self.assertEqual([d["outbox"] for d in p.decisions()], [entries] if stage >= 2 else [])
                self.assertEqual(len(p.never_sent()), int(stage >= 3))
                self.assertEqual(p.handovers(), {A: relay.NEVER_SENT} if stage == 4 else {})
                self.settle()
                self.assertEqual(self.settle().kept, (A,))
                self.assertEqual([d["outbox"] for d in p.decisions()], [entries])
                self.assertEqual(len(p.never_sent()), 1)
                self.assertEqual(p.handovers(), {A: relay.NEVER_SENT})
                self.assertEqual([e for e in self.box.load() if e in entries], [])

    def evidence(self):
        return {path: (os.lstat(path).st_ino, data)
                for path, data in fixtures.saved_evidence(self.pending, self.box).items()}

    def test_report_before_retry_withdraws_line_without_mark(self):
        self.fixture()
        self.queue(A)
        p = self.pending
        replace = os.replace

        def interrupt(src, dst):
            if dst == p.handover_path:
                raise OSError("handover interrupted")
            replace(src, dst)

        with mock.patch.object(os, "replace", interrupt), self.assertRaisesRegex(OSError, "handover interrupted"):
            self.settle()
        self.assertEqual(len(p.never_sent()), 1)
        decisions = p.decisions()
        self.assertEqual(len(decisions), 1)
        with self.inject(1) as snapshot:
            done = self.settle()
        self.refused_report(done, True)
        self.check_unmarked_guidance(done.refused[0][1])
        self.assertEqual((p.decisions(), p.handovers(), p.never_sent()), (decisions, {}, []))
        self.assertEqual(self.box.load_texts(), snapshot)

    def test_broker_finding_before_mark_requires_person(self):
        self.fixture()
        with mock.patch.object(self.pending, "mark", side_effect=OSError("handover interrupted")), \
                self.assertRaisesRegex(OSError, "handover interrupted"):
            relay._record_found_at_broker(self.pending, A, INPUT, fixtures.RECEIVED, fixtures.SESSION)
        self.assertEqual(self.pending.handovers(), {})
        [(cid, reason)] = self.settle().refused
        self.assertEqual(cid, A)
        self.assertIn("at-broker", reason)
        self.check_unmarked_guidance(reason)

    @contextlib.contextmanager
    def unsafe(self, case, *, running=None):
        pending, engine, box = self.locks
        path = Path(box)
        spare = path.with_suffix(".displaced")
        fds, attempts, fired, locked = {}, [], [], []
        if running:
            fds[pending] = running.relay._held
        lstat = os.lstat
        outer = {pending, engine}
        if case.startswith("link-") or case in ("fifo", "directory", "hardlink"):
            path.unlink(missing_ok=True)
            if case.startswith("link-"):
                target = Path({"link-pending": pending, "link-engine": engine}.get(case, spare))
                if case == "link-file":
                    target.write_bytes(b"unrelated")
                path.symlink_to(target)
                prior = target.read_bytes() if target.exists() else None
            elif case == "fifo":
                os.mkfifo(box)
            elif case == "directory":
                path.mkdir()
            else:
                spare.touch()
                os.link(spare, box)

        def fail(step):
            if case == step:
                fired.append(step)
                raise OSError(errno.ENOLCK if step == "flock" else errno.EIO, fixtures.ACCOUNT + " " + step)

        def opening(name, flags, *args, **kwargs):
            if name == box:
                attempts.append(flags)
                fail("open")
                if case == "fifo":
                    # Reject a potentially blocking open before calling it.
                    self.assertTrue(flags & os.O_NONBLOCK, "unsafe FIFO open")
                if case in ("rename-pending", "rename-engine"):
                    src = engine if case == "rename-engine" else pending
                    self.probe(src, held=True)
                    os.replace(src, box)
                    outer.remove(src)
                    outer.add(box)
            fd = OPEN(name, flags, *args, **kwargs)
            if name in self.locks:
                fds[name] = fd
                if name == box and case.startswith("rename-"):
                    self.assertEqual(FSTAT(fd).st_nlink, 1)
                    self.assertTrue(os.path.samestat(FSTAT(fd), FSTAT(fds[src])))
            return fd

        def inspect(fd):
            if box in fds:
                if fd == fds[box]:
                    fail("after" if locked else "before")
                elif fd == fds.get(pending):
                    fail("pending")
                elif fd == fds.get(engine):
                    fail("engine")
            return FSTAT(fd)

        def lookup(name, *args, **kwargs):
            if name == box and locked:
                fail("lookup")
            return lstat(name, *args, **kwargs)

        def locking(fd, mode):
            if fd != fds.get(box):
                return FLOCK(fd, mode)
            if case.startswith(("link-", "rename-")) or case in ("fifo", "directory", "hardlink"):
                self.fail("unsafe outbox flock")
            self.assertFalse(locked, "second outbox flock")
            fail("flock")
            FLOCK(fd, mode)
            locked.append(fd)
            if case == "unlink":
                path.unlink()
            elif case == "add-link":
                os.link(box, spare)
            elif case in ("replace", "symlink-back", "change-engine"):
                changed = Path(engine) if case == "change-engine" else path
                changed.rename(spare)
                if case == "symlink-back":
                    path.symlink_to(spare)
                else:
                    new = OPEN(changed, os.O_RDWR | os.O_CREAT | os.O_EXCL, 0o600)
                    self.addCleanup(os.close, new)
                    FLOCK(new, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    self.assertEqual((FSTAT(new).st_nlink, spare.stat().st_nlink), (1, 1))
                    self.assertFalse(os.path.samestat(FSTAT(new), spare.stat()))
                if case == "change-engine":
                    outer.remove(engine)
                    outer.add(box)
            if case in ("replace", "symlink-back", "change-engine", "add-link"):
                outer.add(str(spare))

        with (mock.patch.object(os, "open", opening), mock.patch.object(os, "fstat", inspect),
              mock.patch.object(os, "lstat", lookup), mock.patch.object(fcntl, "flock", locking)):
            yield
        if running:
            running.close()
        if case in ("open", "before", "after", "pending", "engine", "lookup", "flock"):
            self.assertEqual(fired, [case])
            outer.add(box)
        self.released(fds.values(), [name for name in outer if os.path.exists(name)])
        [flags] = attempts
        for required in (os.O_NOFOLLOW, os.O_NONBLOCK, os.O_RDWR, os.O_CREAT):
            self.assertTrue(flags & required)
        if case.startswith("link-"):
            self.assertEqual(target.read_bytes() if target.exists() else None, prior)
        if case == "unlink":
            self.assertFalse(path.exists())

    def check_stop(self, case, *, withdrawal=False, cli=False):
        self.fixture()
        self.queue(A)
        if withdrawal:
            self.settle()
            relay.resolve(self.pending, A, "sent", "checked")
            self.assertEqual(len(self.pending.never_sent()), 1)
        before = self.evidence()
        with self.unsafe(case), contextlib.ExitStack() as stack:
            for owner, name in [(Outbox, "_strike_locked"), (PendingInput, "record_decision"),
                                (PendingInput, "write_never_sent"), (PendingInput, "mark")]:
                stack.enter_context(mock.patch.object(owner, name, side_effect=AssertionError(name)))
            if case != "change-engine":
                for owner, name in [(Outbox, "_read"), (relay, "_never_sent_evidence")]:
                    stack.enter_context(mock.patch.object(owner, name, side_effect=AssertionError(name)))
            if cli:
                self.cli_stop(self.f.settle_ended_run, "flock", "nothing")
            else:
                with self.assertRaises(relay.ResolveRefused) as caught:
                    self.settle()
                if case == "change-engine":
                    self.assertIn(self.locks[1], str(caught.exception))
                else:
                    self.assertIn(self.box.lock_path, str(caught.exception))
                    self.lock_error(caught.exception.__cause__)
        self.assertEqual(self.evidence(), before)

    def lock_error(self, err):
        self.assertIsInstance(err, relay.OutboxLockError)
        self.assertNotIsInstance(err, (OSError, relay.ResolveRefused))
        self.assertIsNotNone(err.__cause__)
        self.assertEqual(err.path, self.box.lock_path)
        self.assertIn(err.step, str(err))
        self.assertIn(self.box.lock_path, str(err))

    def cli_stop(self, command, *parts):
        with contextlib.redirect_stderr(io.StringIO()) as err, contextlib.redirect_stdout(io.StringIO()) as out:
            self.assertEqual(command(), 1)
        self.assertNotIn("Traceback", err.getvalue())
        self.assertNotIn(fixtures.ACCOUNT, out.getvalue() + err.getvalue())
        self.assertEqual(out.getvalue(), "")
        for part in (self.box.lock_path, *parts):
            self.assertIn(part, err.getvalue())
        return err.getvalue()

    def test_refuse_unsafe_open_before_flock(self):
        for case in ("link-pending", "link-engine", "link-file", "link-missing", "fifo", "directory",
                     "hardlink", "rename-pending", "rename-engine"):
            for withdrawal in (False, True):
                with self.subTest(case=case, withdrawal=withdrawal):
                    self.check_stop(case, withdrawal=withdrawal)

    def test_verify_after_flock_before_settlement_or_withdrawal(self):
        for case in ("replace", "unlink", "symlink-back", "add-link", "change-engine"):
            for withdrawal in (False, True):
                with self.subTest(case=case, withdrawal=withdrawal):
                    self.check_stop(case, withdrawal=withdrawal)

    def test_producer_refuses_changed_lock(self):
        for case in ("replace", "unlink", "symlink-back", "add-link"):
            with self.subTest(case=case):
                self.fixture(waiting=False)
                before = self.evidence()
                with self.unsafe(case), self.assertRaises(relay.OutboxLockError) as caught:
                    self.box.append(report(0))
                self.lock_error(caught.exception)
                self.assertEqual(self.evidence(), before)

    def test_inspection_and_lock_errors(self):
        for case in ("open", "before", "pending", "engine", "flock", "after", "lookup"):
            with self.subTest(case=case):
                self.check_stop(case, withdrawal=True)
        self.check_stop("flock", cli=True)

    def test_pending_rename_before_retire_or_running_submit(self):
        for running in (True, False):
            with self.subTest(running=running):
                self.fixture(waiting=False)
                p = self.pending
                if running:
                    loop = self.f.loop()
                    loop.start()
                    command = lambda: self.f.session_closed(loop)
                else:
                    loop = None
                    self.f.committed_by_the_first_run(INPUT)
                    p.record_refusal(INPUT, A, "no contract ID", order=fixtures.released_order()["payload"])
                    command = lambda: relay.retire(p, A, "owner", "no contract ID")
                before = self.evidence()
                error = relay.OutboxLockError if running else relay.ResolveRefused
                with self.unsafe("rename-pending", running=loop), self.assertRaises(error) as caught:
                    command()
                if running:
                    self.lock_error(caught.exception)
                else:
                    self.assertIsInstance(caught.exception, relay.ResolveRefused)
                    self.lock_error(caught.exception.__cause__)
                self.assertEqual(self.evidence(), before)

    @contextlib.contextmanager
    def fail_lock(self, attempt=1):
        box = self.box
        calls = []
        error = OSError(errno.ENOLCK, fixtures.ACCOUNT + " lock failed")

        def saved():
            return {p: Path(p).read_bytes() for p in (box.path, box.set_aside_path) if Path(p).exists()}

        def fail(fd, mode):
            if mode == fcntl.LOCK_EX and os.path.samestat(FSTAT(fd), os.lstat(box.lock_path)):
                calls.append(saved())
                if len(calls) == attempt:
                    raise error
            return FLOCK(fd, mode)

        with mock.patch.object(fcntl, "flock", fail):
            yield
        self.assertEqual(len(calls), attempt)
        self.assertEqual(saved(), calls[-1])
        self.probe(box.lock_path, held=False)

    @contextlib.contextmanager
    def stopped(self, attempt=1):
        with self.fail_lock(attempt), self.assertRaises(relay.OutboxLockError) as caught:
            yield caught
        self.lock_error(caught.exception)
        self.assertIn("flock", str(caught.exception))

    def test_shared_writers_stop_on_acquisition_failure(self):
        entry = report(0)
        for name, arg in (("append", entry), ("extend", [entry]), ("append_once", entry),
                          ("strike", entry["id"]), ("strike_all", [entry["id"]]),
                          ("set_aside", [json.dumps(entry)])):
            with self.subTest(name=name):
                self.fixture(waiting=False)
                self.box.append(report(1))
                self.box.set_aside([json.dumps(report(1))])
                if name.startswith("strike"):
                    self.box.append(entry)
                with self.stopped():
                    getattr(self.box, name)(arg)

    def test_automatic_retirement_and_broker_finding_stop_at_failed_write(self):
        self.fixture()
        p = self.pending
        before = self.evidence()
        with self.stopped():
            relay.retire_order(p, fixtures.released_order()["payload"], "session over", "session ended", "adapter",
                               fixtures.RECEIVED, fixtures.SESSION, INPUT)
        self.assertEqual(self.evidence(), before)
        self.queue(A)
        with self.stopped() as caught:
            relay._record_at_broker(p, A, INPUT, fixtures.RECEIVED, fixtures.SESSION)
        self.assertIn("at-broker", str(caught.exception))
        self.assertIn("queued", str(caught.exception))
        self.assertEqual([d["decision"] for d in p.decisions()], [relay.DECIDE_AT_BROKER])
        self.assertEqual(p.handovers(), {A: relay.AT_BROKER})

    def test_sent_reports_progress_and_finishes_once(self):
        for cli in (False, True):
            with self.subTest(cli=cli):
                self.fixture()
                p = self.pending
                self.settle()
                self.queue(A)
                command = lambda: relay.main(["resolve", p.path, A, "--sent", "--reason", "checked"])
                if cli:
                    with self.fail_lock():
                        self.cli_stop(command, "flock", "at-broker", "sent finding", "queued", "sent mark")
                else:
                    with self.stopped() as caught:
                        relay.resolve(p, A, "sent", "checked")
                    self.assertIn("sent finding", caught.exception.progress)
                history = p.decisions()
                self.assertEqual([d["decision"] for d in history], ["never-sent", "sent"])
                self.assertEqual(p.handovers(), {A: relay.AT_BROKER})
                with contextlib.redirect_stdout(io.StringIO()):
                    self.assertEqual(command(), 0)
                self.assertEqual(p.decisions(), history)
                self.assertEqual(p.handovers(), {A: relay.SENT})
                self.assertEqual([e for e in self.box.load() if e["event_type"] == relay.RETIRED_TYPE], [])

    def test_run_ended_reports_progress_and_retries_same_input_only(self):
        for malformed, attempt in ((False, 1), (True, 1), (True, 2)):
            for cli in (False, True):
                with self.subTest(malformed=malformed, attempt=attempt, cli=cli):
                    self.fixture(waiting=False)
                    p = self.pending
                    if malformed:
                        fresh, damaged = self.f.damaged_retirement_left_by_the_first_run(
                            lambda e: e.update(schema_version=True))
                        aside = [json.dumps(damaged, separators=(",", ":"))]
                    else:
                        fresh = self.f.left_waiting_by_the_first_run(INPUT, commits=True)
                        self.queue(A)
                        aside = []
                    args = self.f.set_aside_args(fresh)
                    if not malformed:
                        args.pop()
                    command = lambda: relay.resolve_run_ended(p, INPUT, "a fresh run after a reboot", str(fresh.path),
                                                              set_aside_malformed=malformed)
                    before = self.evidence()
                    first = malformed and attempt == 1
                    if cli:
                        with self.fail_lock(attempt):
                            parts = ("nothing",) if first else (".run-ended", "queued", "pending")
                            printed = self.cli_stop(lambda: relay.main(args), "flock", *parts)
                            if malformed and not first:
                                self.assertIn(fixtures.mask_account_numbers(aside[0]), printed)
                    elif first:
                        with self.fail_lock(), self.assertRaises(relay.ResolveRefused) as caught:
                            command()
                        self.lock_error(caught.exception.__cause__)
                    else:
                        with self.stopped(attempt) as caught:
                            command()
                        self.assertEqual(caught.exception.set_aside, aside)
                        self.assertIn(p.run_ended_path, caught.exception.progress)
                    if first:
                        self.assertEqual(self.evidence(), before)
                    else:
                        self.assertEqual(len(p.run_ended()), 1)
                        self.assertEqual(self.box.set_aside_texts(), aside)
                        self.assertEqual(p.load()["id"], INPUT)
                        changed = Path(p.path if malformed else self.box.path)
                        data = changed.read_bytes()
                        value = json.loads(data)
                        if malformed:
                            value["recorded_at"] = fixtures.SESSION_CLOSED
                        else:
                            value[-1]["payload"]["detail"] = "different"
                        changed.write_text(json.dumps(value))
                        snapshot = self.evidence()
                        with self.assertRaises(relay.ResolveRefused):
                            command()
                        self.assertEqual(self.evidence(), snapshot)
                        changed.write_bytes(data)
                    with contextlib.redirect_stdout(io.StringIO()) as printed:
                        self.assertEqual(relay.main(args), 0)
                    if malformed:
                        self.assertIn(fixtures.mask_account_numbers(aside[0]), printed.getvalue())
                    self.assertEqual(len(p.run_ended()), 1)
                    self.assertEqual(self.box.set_aside_texts(), aside)
                    self.assertIsNone(p.load())
                    self.assertEqual(self.box.load(), [])

    def site(self, cls, **kwargs):
        site = cls()
        self.addCleanup(site.doCleanups)
        site.setUp(**kwargs)
        return site

    def test_reading_lock_failure_stops_even_after_urgent_claim(self):
        import test_urgent_snapshot as urgent
        for extra in (False, True):
            with self.subTest(extra=extra):
                site = self.site(urgent.ExtraSnapshotTests)
                loop = site.started()
                self.box = loop.outbox
                if extra:
                    site.withheld_only(loop)
                with self.stopped():
                    if extra:
                        loop.step()
                    else:
                        site.at(loop, 9, 35, steps=1)
                self.assertEqual(site.claim.exists(), extra)
                self.assertEqual(site.full(), [])

    def test_cleanup_lock_failure_precedes_drop_notices(self):
        import test_cleanup_commit_check as cleanup
        for which in ("margin", "urgent", "both"):
            with self.subTest(which=which):
                site = self.site(cleanup.CleanupTests)
                entries = site.recorded(which)
                loop = site.loop
                self.box = loop.outbox
                self.box.extend(entries)
                with (mock.patch.object(loop.margin, "dropped") as margin,
                      mock.patch.object(loop.urgent, "dropped") as urgent, self.stopped()):
                    if which == "both":
                        loop.step()
                    else:
                        loop._drop_unsent(at_start=True)
                margin.assert_not_called()
                urgent.assert_not_called()

    def test_cleanup_lock_failure_keeps_pending_warning_on_page(self):
        import test_cleanup_commit_check as cleanup
        import test_outbox_guard as guard
        site = self.site(cleanup.CleanupTests)
        entries = site.recorded()
        loop = site.loop
        self.box = loop.outbox
        self.box.extend(entries)
        loop.pending.save(site.engine.committed[entries[0]["id"]][0])
        before = site.evidence()
        with self.stopped() as caught:
            loop.step()
        self.assertEqual(site.evidence(), before)
        self.assertEqual(caught.exception.__cause__.errno, errno.ENOLCK)
        last = str(caught.exception).splitlines()[-1]
        self.assertTrue(last.startswith("Outbox cleanup stopped: "), last)
        self.assertIn(guard.CHECK_PENDING + " before anything restarts.", last[:guard.PAGE_REASON])
        self.assertIn(guard.STOP, last)

    def test_delivery_lock_failure_preserves_staging_and_counts(self):
        import delivery
        import test_delivery as stream
        for method in ("_queue_first", "_next_part", "_stage_rest", "_finish_move"):
            with self.subTest(method=method):
                self.fixture(waiting=False)
                entries = [stream._adapter_entry(i) for i in ("a", "b", "c")]
                moving = method in ("_stage_rest", "_finish_move")
                fake, batch, self.box = stream.StagedCopyTests()._deliverer(
                    self.f.dir.name, entries if moving else [], [delivery._text(e) for e in entries])
                with mock.patch.object(delivery, "CHUNK_ENTRIES", 1), self.stopped():
                    getattr(delivery.Deliverer, method)(fake, batch, *([entries] if method == "_queue_first" else []))
                fake.record.mark_queued.assert_not_called()
                fake.record.advance.assert_not_called()
                staged = Path(fake.staged.path).read_text().splitlines()
                self.assertEqual(list(map(json.loads, staged)), entries[1:] if method == "_stage_rest" else entries)
                self.assertEqual(self.box.load(), entries if moving else [])

    def stop_prior_batch(self, **kwargs):
        import test_delivery as stream
        site = self.site(stream.DeliveryTests, **kwargs)
        site.queue_unsent()
        log, engine = site.fresh_run()
        loop = site.loop(engine=engine, engine_log=log)
        self.box = loop.outbox
        before = self.box.load()
        with self.assertLogs("ibkr", level="INFO") as journal, self.stopped():
            loop.start()
            site.settle(loop)
        self.assertEqual(loop.delivery.record.load()[-1]["state"], "dropped")
        self.assertEqual(self.box.load(), before)
        self.assertEqual(len(engine.inputs()), 1)
        return [record.getMessage() for record in journal.records]

    def test_prior_batch_drop_is_durable_on_failed_strike(self):
        self.stop_prior_batch()

    def test_prior_batch_never_claims_success_before_strike(self):
        journal = "\n".join(self.stop_prior_batch())
        self.assertNotIn("struck off unsent", journal)
        # The run name is shown as a stop message shows a name: quoted, masked.
        self.assertIn('stream batch of run "engine" (6 inputs) still queued', journal)

    def test_prior_batch_lock_refusal_masks_and_quotes_the_run(self):
        import test_delivery as stream
        for run, shown in stream.MASKED_RUNS:
            with self.subTest(run=run):
                messages = self.stop_prior_batch(run=run)
                self.assertEqual([line for line in messages if "still queued" in line],
                                 [f"ibkr stream batch of run {shown} (6 inputs) still queued: outbox lock refused"])

    def test_record_reconciliation_and_reply_cleanup_stop(self):
        for case in ("report", "reconciliation", "reply", "committed", "settled"):
            with self.subTest(case=case):
                self.fixture(waiting=case == "settled")
                f = self.f
                if case == "settled":
                    copy = self.box.load()[0]
                    relay.resolve_run_ended(self.pending, INPUT, "run ended", str(self.fresh.path))
                    loop = f.loop(engine=self.fresh, engine_log=self.fresh.path)
                    loop.start()
                    self.box.append(copy)
                else:
                    loop = f.loop()
                    f.fake.on_place = f.fake.accept
                    loop.start()
                    if case in ("reply", "committed"):
                        f.session_closed(loop)
                        if case == "committed":
                            copy = self.box.load()[0]
                            f.settle(loop)
                            self.box.append(copy)
                recorded = loop._reports_recorded, loop._last_report
                loop._reconciliation_due = case == "reconciliation"
                with self.stopped():
                    if case == "report":
                        loop._record(fixtures.SimpleNamespace(**report(0)))
                    elif case == "reconciliation":
                        loop._send_reconciliation()
                    else:
                        loop._drain()
                self.assertEqual((loop._reports_recorded, loop._last_report), recorded)
                self.assertEqual(loop._reconciliation_due, case == "reconciliation")
                self.assertEqual(self.pending.load() is not None, case == "reply")
                loop.close()

    def test_adapter_cli_stops_for_person(self):
        import test_cli
        site = self.site(test_cli.CommandTests)
        self.box = Outbox(str(site.pending) + relay.OUTBOX_SUFFIX)
        self.box.append(report(0))
        with self.fail_lock():
            self.assertEqual(site.run_main(site.argv()), 1)
        self.assertIn("adapter stopped: OutboxLockError", site.err.getvalue())
        self.assertNotIn(fixtures.ACCOUNT, site.err.getvalue())
        self.probe(str(site.pending) + ".lock", held=False)

    def test_pending_rename_before_owner_strikes_keeps_progress(self):
        for sent in (True, False):
            with self.subTest(sent=sent):
                self.fixture()
                p = self.pending
                if sent:
                    self.settle()
                self.queue(A)
                queued = self.box.load_texts()
                waiting = p.load()
                with self.unsafe("rename-pending"), self.assertRaises(relay.OutboxLockError) as caught:
                    if sent:
                        relay.resolve(p, A, "sent", "checked")
                    else:
                        relay.resolve_run_ended(p, INPUT, "run ended", str(self.fresh.path))
                self.assertEqual(self.box.load_texts(), queued)
                self.assertEqual(p.load(), waiting)
                if sent:
                    self.assertEqual(p.handovers(), {A: relay.AT_BROKER})
                    self.assertEqual(p.decisions()[-1]["decision"], "sent")
                else:
                    self.assertEqual(len(p.run_ended()), 1)
                self.assertEqual(caught.exception.path, self.box.lock_path)
                self.assertEqual(caught.exception.step, "compare held locks")
