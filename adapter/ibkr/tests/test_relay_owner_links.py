"""Owner commands use the files they inspected (docs/manual/redelivery.md, "Who runs the commands")."""
import contextlib
import errno
import io
import json
import json.scanner
import os
import shutil
import signal
import stat
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import relay
import test_loop
import test_relay
from test_relay_nan_refusal import assert_refused_with_no_write, snapshot, writers_watched


BAD_LOG_NAMES = ("", "a/b", "/abs.log", ".", "..", "a\x00.log")
NESTED_RUN = "[" * 200 + "]" * 200


def nested(depth):
    """A JSON array depth levels deep, the outermost array level 1."""
    value = []
    for _ in range(depth - 1):
        value = [value]
    return value


@contextlib.contextmanager
def at_strike(*, append=None, replace_first=None, fault=None):
    """Change only the strike's snapshot or fail only its read. Preserve the other entries' exact bytes."""
    strike = relay.Outbox.strike_all
    snapshots, reached = [], []

    def during_strike(box, ids, **kwargs):
        path = Path(box.path)
        data = path.read_bytes()
        if append is not None:
            path.write_bytes(data.rstrip()[:-1] + b"," + append.encode() + b"]")
        if replace_first is not None:
            first = relay._element_texts(data.decode())[0]
            path.write_bytes(data.replace(first.encode(), replace_first.encode(), 1))
        snapshots.append(path.read_bytes())
        if not fault:
            return strike(box, ids, **kwargs)
        target = relay.json if fault == "loads" else relay
        original = getattr(target, fault)

        def fail(value, *args, **options):
            if (value == snapshots[0].decode() if fault != "_same_json" else {"marker": "stream"} in (value, args[0])):
                reached.append(value)
                raise RecursionError("maximum recursion depth exceeded")
            return original(value, *args, **options)

        with mock.patch.object(target, fault, fail):
            return strike(box, ids, **kwargs)

    with mock.patch.object(relay.Outbox, "strike_all", during_strike):
        yield snapshots, reached


def assert_settlement_kept_strike_refused(test, args, reason, *, new_settlement, notices, writes):
    """Check the command's progress, masked notices and each write, including the absence of any strike rewrite."""
    pending = relay.PendingInput(args[2])
    box = relay.Outbox(pending.path + relay.OUTBOX_SUFFIX)
    waiting = Path(pending.path).read_bytes()
    side, record = Path(box.set_aside_path), Path(pending.run_ended_path)
    if not new_settlement:
        before = record.read_bytes(), side.read_bytes()
    out, err = io.StringIO(), io.StringIO()
    with writers_watched() as writers, mock.patch.object(
            relay.Outbox, "_write_text", autospec=True, side_effect=relay.Outbox._write_text) as write, \
            contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        code = relay.main(args, today=test_loop.SESSION)
    test.assertEqual(code, 1, err.getvalue())
    test.assertEqual(out.getvalue(), "")
    test.assertEqual([w.call_count for w in writers], writes)
    test.assertEqual([c.args[2] for c in write.call_args_list], [str(side)] if notices and new_settlement else [])
    test.assertEqual(Path(pending.path).read_bytes(), waiting)
    [line] = pending.run_ended()
    test.assertEqual(line["input"]["id"], "session:1")
    test.assertEqual(line.get("set_aside", []), notices)
    if notices:
        test.assertEqual(side.read_bytes(), ("[" + ",".join(notices) + "]").encode())
    if not new_settlement:
        test.assertEqual((record.read_bytes(), side.read_bytes()), before)
    progress = (f"This command recorded the settlement in {record}." if new_settlement else
                f"The settlement already recorded in {record} stands. No new settlement line was recorded.")
    if notices:
        progress += f" Each entry listed below is named in {record}."
    expected = (f"refused: {reason}. {progress} The strike did not run: every entry queued in {box.path} remains "
                f"queued, and the pending input remains in {pending.path}. Stop for a person: leave the adapter "
                "stopped and keep the files as they are (docs/manual/redelivery.md).")
    message, *printed = err.getvalue().splitlines()
    test.assertEqual(message, relay.mask_account_numbers(expected))
    test.assertNotIn("changed nothing", message)
    test.assertNotIn("struck", message)
    test.assertNotIn("[[", err.getvalue())
    test.assertNotIn(test_loop.ACCOUNT, err.getvalue())
    test.assertEqual(len(printed), len(notices))
    for notice, text in zip(printed, notices):
        test.assertIn("set aside outbox entry", notice)
        test.assertEqual(notice.count(relay.mask_account_numbers(text)), 1)


def assert_refused_inside_set_aside(test, args, path, reason):
    """The locked read can refuse inside set_aside, before it or any later step writes evidence."""
    pending = relay.PendingInput(args[2])
    box = relay.Outbox(pending.path + relay.OUTBOX_SUFFIX)
    Path(pending.lock_path).touch()
    Path(box.lock_path).touch()
    before = snapshot(path.parent)
    out, err = io.StringIO(), io.StringIO()
    with writers_watched() as writers, mock.patch.object(
            relay.Outbox, "_write_text", autospec=True, side_effect=relay.Outbox._write_text) as write, \
            contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        code = relay.main(args, today=test_loop.SESSION)
    test.assertEqual(code, 1, err.getvalue())
    test.assertEqual(out.getvalue(), "")
    test.assertEqual([w.call_count for w in writers], [1, 0, 0, 0])
    write.assert_not_called()
    test.assertEqual(snapshot(path.parent), before)
    test.assertNotIn("[[", err.getvalue())
    test.assertEqual(err.getvalue().splitlines(), [relay.mask_account_numbers(
        f"refused: {path} {reason}; nothing was set aside. This command changed no settlement evidence: "
        f"it set nothing aside, recorded nothing and struck nothing, and the pending input remains in {pending.path}. "
        f"Any settlement already in {pending.run_ended_path} and any copy already in {path} stand. "
        "Stop for a person: leave the adapter stopped and keep the files as they are (docs/manual/redelivery.md).")])


def refuse_nested_run():
    """Simulate the decoder's depth limit only for the nested .run (AGENTS.md rule 5)."""
    decode = relay._strict_loads

    def loads(text):
        if text == NESTED_RUN:
            raise RecursionError("maximum recursion depth exceeded")
        return decode(text)

    return mock.patch.object(relay, "_strict_loads", loads)


def assert_run_refusal(test, error, path, kind):
    message = str(error)
    test.assertIn(path, message)
    diagnostic = message.replace(path, "")
    test.assertNotIn("(a link or a folder?)", diagnostic)
    test.assertIn("is not a regular file (a {})".format(kind), diagnostic)


class RelayLockTests(unittest.TestCase):
    """Both callers must lock the file at the pending lock path (docs/manual/ibkr-adapter.md)."""

    def setUp(self):
        test_relay.RelayTests.setUp(self)
        self.lock = Path(self.pending.lock_path)
        self.other = self.lock.with_name("other")

    def start(self):
        test_relay.RelayTests.relay(self, None)

    def owner(self):
        fd, _ = relay._lock_for_owner(self.pending, "resolves an order")
        self.addCleanup(os.close, fd)

    def check_change(self, change, acquire=None, refusal=relay.PendingInUse):
        acquire = acquire or self.start
        flock = relay.fcntl.flock
        opened = []

        def lock_then_change(fd, flags):
            flock(fd, flags)
            opened.append(fd)
            with mock.patch.object(relay.fcntl, "flock", flock):
                change()

        with mock.patch.object(relay.fcntl, "flock", lock_then_change):
            with self.assertRaisesRegex(refusal, "check the adapter's folder") as caught:
                acquire()
        self.assertIn(self.pending.lock_path, str(caught.exception))
        with self.assertRaises(OSError) as closed:
            os.fstat(opened[0])
        self.assertEqual(closed.exception.errno, errno.EBADF)

    def test_relay_refuses_replacement_and_releases_descriptor(self):
        self.other.touch()
        self.check_change(lambda: self.other.replace(self.lock))

    def test_relay_refuses_removed_lock(self):
        self.check_change(self.lock.unlink)

    def test_relay_refuses_symlink_to_locked_inode(self):
        self.check_change(lambda: self.lock.symlink_to(self.lock.rename(self.other)))

    def test_relay_refuses_added_hard_link(self):
        self.check_change(lambda: os.link(self.lock, self.other))

    def test_relay_refuses_hard_link_before_flock(self):
        self.other.touch()
        os.link(self.other, self.lock)
        with mock.patch.object(relay.fcntl, "flock") as flock:
            with self.assertRaisesRegex(relay.PendingInUse, "hard link"):
                self.start()
            flock.assert_not_called()

    def test_relay_releases_descriptor_on_flock_error(self):
        with mock.patch.object(relay.fcntl, "flock", side_effect=OSError("disk error")) as flock:
            with self.assertRaisesRegex(OSError, "disk error"):
                self.start()
        fd = flock.call_args.args[0]
        with self.assertRaises(OSError) as closed:
            os.fstat(fd)
        self.assertEqual(closed.exception.errno, errno.EBADF)

    def test_relay_never_follows_lock_symlink_at_open(self):
        self.lock.symlink_to(self.other)
        with self.assertRaisesRegex(relay.PendingInUse, "cannot open the lock"):
            self.start()
        self.assertFalse(self.other.exists())

    def test_relay_refuses_fifo_without_blocking(self):
        def timed_out(signum, frame):
            self.fail("blocked on lock FIFO")

        os.mkfifo(self.lock)
        previous = signal.signal(signal.SIGALRM, timed_out)
        self.addCleanup(signal.signal, signal.SIGALRM, previous)
        signal.alarm(5)
        self.addCleanup(signal.alarm, 0)
        # An O_RDWR open of a FIFO returns at once whatever O_NONBLOCK says,
        # so the flag itself is checked as well.
        with mock.patch.object(relay.os, "open", wraps=os.open) as opened:
            with self.assertRaisesRegex(relay.PendingInUse, "not a regular file"):
                self.start()
        [flags] = [c.args[1] for c in opened.call_args_list if c.args[0] == self.pending.lock_path]
        self.assertTrue(flags & os.O_NONBLOCK, "the lock is opened without waiting")

    @unittest.skipIf(os.geteuid() == 0, "the legitimate owner is a non-root user")
    def test_owner_refuses_lock_whose_owner_changed_during_flock(self):
        lstat = relay._owner_stat

        def other_owner(path, **options):
            found = lstat(path, **options)
            if path != self.pending.lock_path or found is None:
                return found
            fields = list(found[:10])
            fields[4] += 1
            return os.stat_result(fields)

        def change():
            patcher = mock.patch.object(relay, "_owner_stat", other_owner)
            patcher.start()
            self.addCleanup(patcher.stop)

        self.check_change(change, self.owner, relay.ResolveRefused)

    def test_relay_refuses_lock_whose_owner_changed_during_flock(self):
        lstat = relay._owner_stat

        def other_owner(path, **options):
            found = lstat(path, **options)
            if path != self.pending.lock_path or found is None:
                return found
            fields = list(found[:10])
            fields[4] += 1
            return os.stat_result(fields)

        def change():
            patcher = mock.patch.object(relay, "_owner_stat", other_owner)
            patcher.start()
            self.addCleanup(patcher.stop)

        self.check_change(change)

    @unittest.skipIf(os.geteuid() == 0, "the legitimate owner is a non-root user")
    def test_relay_refuses_replacement_held_by_owner(self):
        def replace():
            self.lock.rename(self.other)
            self.owner()

        self.check_change(replace)

    @unittest.skipIf(os.geteuid() == 0, "the legitimate owner is a non-root user")
    def test_owner_refuses_replacement_held_by_relay(self):
        def replace():
            self.lock.rename(self.other)
            self.start()

        self.check_change(replace, self.owner, relay.ResolveRefused)


class LockIntactTests(unittest.TestCase):
    """A held lock is still the single regular file at its path (docs/manual/ibkr-adapter.md)."""

    def setUp(self):
        self.dir = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.dir)
        self.lock = self.dir / "pending.lock"
        self.other = self.dir / "other"
        self.fd = os.open(self.lock, os.O_RDWR | os.O_CREAT, 0o600)
        self.addCleanup(os.close, self.fd)

    def refused(self):
        with self.assertRaisesRegex(relay.ResolveRefused, str(self.lock)):
            relay._lock_intact(self.fd, str(self.lock))

    def test_intact_lock_passes(self):
        relay._lock_intact(self.fd, str(self.lock))
        relay._lock_intact(self.fd, str(self.lock), owner=os.getuid())

    def test_refuses_missing_path(self):
        self.lock.unlink()
        self.refused()

    def test_refuses_replaced_inode(self):
        self.other.touch()
        self.other.replace(self.lock)
        self.refused()

    def test_refuses_extra_hard_link(self):
        os.link(self.lock, self.other)
        self.refused()

    def test_refuses_non_regular(self):
        self.lock.unlink()
        self.lock.mkdir()
        self.refused()

    def test_refuses_symlink_to_held_inode(self):
        self.lock.rename(self.other)
        self.lock.symlink_to(self.other)
        self.refused()

    def held_shows(self, field, delta):
        fstat = os.fstat

        def changed(fd):
            found = fstat(fd)
            if fd != self.fd:
                return found
            fields = list(found[:10])
            fields[field] += delta
            return os.stat_result(fields)

        return mock.patch.object(relay.os, "fstat", changed)

    def test_refuses_extra_link_seen_on_held_descriptor(self):
        with self.held_shows(3, 1):
            self.refused()

    def test_refuses_other_owner_seen_on_held_descriptor(self):
        with self.held_shows(4, 1):
            with self.assertRaisesRegex(relay.ResolveRefused, str(self.lock)):
                relay._lock_intact(self.fd, str(self.lock), owner=os.getuid())

    def test_refuses_other_owner(self):
        with self.assertRaisesRegex(relay.ResolveRefused, str(self.lock)):
            relay._lock_intact(self.fd, str(self.lock), owner=os.getuid() + 1)


@unittest.skipIf(os.geteuid() == 0, "the legitimate owner is a non-root user")
class OwnerLinkTests(unittest.TestCase):
    setUp = test_relay.OwnerCommandTests.setUp
    files = test_relay.OwnerCommandTests.files

    def resolve(self):
        relay.resolve(self.pending, "tw-1", "sent", "IBKR shows tw-1", today=self.today)

    def check_swap(self, command, path, replace):
        flock = relay.fcntl.flock

        def lock_then_replace(fd, flags):
            flock(fd, flags)
            if flags & relay.fcntl.LOCK_EX:
                replace(Path(path))

        with mock.patch.object(relay.fcntl, "flock", lock_then_replace):
            with self.assertRaisesRegex(relay.ResolveRefused, "check the adapter's folder") as caught:
                command()
        self.assertIn(path, str(caught.exception))

    def check_pending_swap(self, command, replace):
        self.pending.mark("tw-1", "handing-over")
        self.check_swap(command, self.pending.path, replace)
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertEqual(self.pending.decisions(), [])

    def replace_with_fifo(self, path):
        def timed_out(signum, frame):
            self.fail("blocked on FIFO {}".format(path))

        path.rename(self.folder / "original")
        os.mkfifo(path)
        previous = signal.signal(signal.SIGALRM, timed_out)
        self.addCleanup(signal.signal, signal.SIGALRM, previous)
        signal.alarm(5)
        self.addCleanup(signal.alarm, 0)

    def test_pending_fifo_is_refused_without_blocking(self):
        self.pending.save(test_relay.envelope(0))
        self.check_pending_swap(self.resolve, self.replace_with_fifo)

    def test_pending_link_to_the_inspected_inode_is_refused(self):
        journal = test_relay.write_engine_journal(self.folder / "engine.log", [])
        (self.folder / relay.ENGINE_LOCK).touch()

        def run_ended():
            relay.resolve_run_ended(self.pending, "session:0", "run ended", journal, today=self.today)

        def late_fill():
            relay.acknowledge_late_fill(self.pending, "e.5.01", "tw-1", "checked IBKR", set(), set())

        def link(path):
            target = path.rename(self.folder / "original")
            path.symlink_to(target)

        for command in (self.resolve, run_ended, late_fill, self.retire, self.settle):
            with self.subTest(command=command.__name__):
                self.pending = relay.PendingInput(str(self.folder / command.__name__))
                self.pending.save(test_relay.envelope(0))
                self.check_pending_swap(command, link)

    def test_another_regular_pending_file_is_refused(self):
        self.pending.save(test_relay.envelope(0))
        self.check_pending_swap(self.resolve, lambda path: self.pending.save(test_relay.envelope(1)))

    def test_a_pending_file_that_disappears_is_refused(self):
        self.pending.save(test_relay.envelope(0))
        self.check_pending_swap(self.resolve, Path.unlink)

    def test_a_pending_file_that_appears_is_refused(self):
        self.check_pending_swap(self.resolve, lambda path: self.pending.save(test_relay.envelope(0)))

    def test_run_ended_refuses_a_changed_input_during_refusal(self):
        journal = self.folder / "fresh.log"
        journal.write_text(test_relay.chained([test_relay.log_header()] + test_relay.log_group(1, [
            ("input", "market.session.closed", 1, {"session": "2026-10-16"})])))
        original = dict(test_relay.envelope(0), recorded_at="2026-10-16T20:00:00Z")
        current = dict(original, id="e:1")

        def substitute():
            if in_place:
                Path(self.pending.path).write_text(json.dumps(replacement))
            else:
                self.pending.save(replacement)

        for in_place, replacement in ((False, current), (True, current), (True, dict(original, sequence=2.0))):
            with self.subTest(in_place=in_place, replacement=replacement):
                self.pending.record_run("session:0", "earlier", "earlier.log")
                self.pending.save(original)
                with mock.patch.object(self.pending, "refusal", substitute):
                    with self.assertRaisesRegex(relay.ResolveRefused,
                                                "pending file .* changed; check the adapter's folder"):
                        relay.resolve_run_ended(self.pending, "session:0", "run ended", str(journal), today=self.today)
                self.assertEqual(self.pending.load(), replacement)
                self.assertEqual(self.pending.run_ended(), [])

    def earlier_input_and_fresh_log(self):
        journal = self.folder / "fresh.log"
        journal.write_text(test_relay.chained([test_relay.log_header()] + test_relay.log_group(1, [
            ("input", "market.session.closed", 1, {"session": "2026-10-16"})])))
        original = dict(test_relay.envelope(0), recorded_at="2026-10-16T20:00:00Z")
        self.pending.record_run("session:0", "earlier", "earlier.log")
        self.pending.save(original)
        return original, str(journal)

    def run_ended_with_input_replaced_during(self, target, attribute, in_place):
        original, journal = self.earlier_input_and_fresh_log()
        replacement = dict(original, sequence=2.0) if in_place else dict(original, id="e:1")
        real = getattr(target, attribute)

        def substitute(*args, **kwargs):
            if in_place:
                Path(self.pending.path).write_text(json.dumps(replacement))
            else:
                self.pending.save(replacement)
            return real(*args, **kwargs)

        with mock.patch.object(target, attribute, substitute), self.assertRaises(relay.ResolveRefused) as caught:
            relay.resolve_run_ended(self.pending, "session:0", "run ended", journal, today=self.today)
        self.assertEqual(self.pending.load(), replacement)
        return original, caught.exception

    def test_run_ended_refuses_an_input_replaced_before_the_settlement_is_recorded(self):
        for target, attribute in ((relay.Outbox, "load_texts"), (relay, "released_client_order_ids")):
            for in_place in (False, True):
                with self.subTest(attribute=attribute, in_place=in_place):
                    _, err = self.run_ended_with_input_replaced_during(target, attribute, in_place)
                    self.assertNotIsInstance(err, relay.SettledNotCleared)
                    self.assertRegex(str(err), "pending file .* changed; check the adapter's folder")
                    self.assertEqual(self.pending.run_ended(), [])

    def test_run_ended_never_clears_an_input_replaced_after_the_settlement_is_recorded(self):
        for in_place in (False, True):
            with self.subTest(in_place=in_place):
                self.pending = relay.PendingInput(str(self.folder / ("rewrite" if in_place else "replace")))
                original, err = self.run_ended_with_input_replaced_during(relay.Outbox, "strike_all", in_place)
                self.assertEqual([e["input"] for e in self.pending.run_ended()], [original])
                self.assertIn("input session:0 is settled", str(err))
                self.assertIn(self.pending.run_ended_path, str(err))
                self.assertIn("outbox entries struck", str(err))
                self.assertIn("pending file {} changed".format(self.pending.path), str(err))
                self.assertIsInstance(err, relay.SettledNotCleared)

    def test_run_ended_retry_refuses_a_rewrite_under_the_settled_id(self):
        original, err = self.run_ended_with_input_replaced_during(relay.Outbox, "strike_all", in_place=True)
        self.assertIsInstance(err, relay.SettledNotCleared)
        self.assertEqual(self.pending.run_ended()[0]["input"], original)
        before = self.files()
        with self.assertRaisesRegex(relay.ResolveRefused, "does not match") as caught:
            relay.resolve_run_ended(self.pending, "session:0", "retry", str(self.folder / "fresh.log"),
                                    today=self.today)
        self.assertNotIsInstance(caught.exception, relay.SettledNotCleared)
        self.assertEqual(self.files(), before)

    def test_run_ended_refuses_an_id_recorded_only_in_another_inputs_outbox(self):
        original, journal = self.earlier_input_and_fresh_log()
        entry = {"id": original["id"], "event_type": original["type"], "schema_version": 1,
                 "event_time": original["recorded_at"], "payload": {}}
        self.pending.record_run_ended({"input": {"id": "session:9"}, "refused": "run ended", "reason": "fresh",
                                       "run": "earlier", "unsent": [], "outbox": [entry],
                                       "at": original["recorded_at"], "session_date": self.today.isoformat()})
        Path(self.pending.lock_path).touch()
        before = self.files()
        with self.assertRaisesRegex(relay.ResolveRefused, "does not match"):
            relay.resolve_run_ended(self.pending, original["id"], "retry", journal, today=self.today)
        self.assertEqual(self.files(), before)

    def test_run_ended_retry_refuses_an_id_another_settlement_lists_in_its_outbox(self):
        for waiting in (True, False):
            with self.subTest(waiting=waiting):
                self.pending = relay.PendingInput(str(self.folder / f"pending-{waiting}"))
                original, journal, outbox, retirement = self.queued_retirement()
                damaged = [dict(retirement, schema_version=True)]
                outbox._write_text(json.dumps(damaged, separators=(",", ":")), outbox.path)
                Path(self.pending.lock_path).touch()
                with mock.patch.object(relay.Outbox, "strike_all", side_effect=OSError("disk full")):
                    with self.assertRaisesRegex(OSError, "disk full"):
                        relay.resolve_run_ended(self.pending, original["id"], "fresh", journal, today=self.today,
                                                set_aside_malformed=True)
                [first] = self.pending.run_ended()
                copy = dict(id=original["id"], event_type=original["type"], schema_version=1,
                            event_time=original["recorded_at"], payload={})
                other = dict(first, input={"id": "session:9"}, outbox=[copy])
                del other["set_aside"]
                self.pending.record_run_ended(other)
                if not waiting:
                    self.pending.clear()
                before = self.files()
                # With an input waiting, the early report check reads the
                # file first and refuses in the command's own words.
                refusal = relay.ResolveRefused if waiting else relay.HandoverRecordInvalid
                with self.assertRaises(refusal) as caught:
                    relay.resolve_run_ended(self.pending, original["id"], "retry", journal, today=self.today,
                                            set_aside_malformed=True)
                for part in (self.pending.run_ended_path, "line 1", "line 2", original["id"]):
                    self.assertIn(part, str(caught.exception))
                self.assertEqual(self.files(), before)

    def test_run_ended_retry_with_a_new_report_appends_one_line_and_a_further_retry_none(self):
        site = test_loop.LoopTests()
        self.addCleanup(site.doCleanups)
        site.setUp()
        second, damaged = site.damaged_retirement_left_by_the_first_run(lambda e: e.update(schema_version=True))
        self.folder = Path(site.dir.name)
        pending = relay.PendingInput(site.pending)
        outbox = relay.Outbox(site.pending + relay.OUTBOX_SUFFIX)
        Path(pending.lock_path).touch()
        earlier = dict(id="ibkr:execution.order.lifecycle:early", event_type=relay.LIFECYCLE_TYPE,
                       schema_version=2, event_time="2026-10-16T20:00:01Z",
                       payload=test_relay.lifecycle_payload("tw-paper-1", "submitted"))
        late = dict(earlier, id="ibkr:execution.order.lifecycle:late", event_time="2026-10-16T20:00:02Z",
                    payload=test_relay.lifecycle_payload("tw-paper-1", "canceled"))

        def settle():
            relay.resolve_run_ended(pending, "session:1", "fresh", str(second.path), today=self.today,
                                    set_aside_malformed=True)

        outbox.append(earlier)
        with mock.patch.object(relay.Outbox, "strike_all", side_effect=OSError("disk full")):
            with self.assertRaisesRegex(OSError, "disk full"):
                settle()
        self.assertIn(earlier, outbox.load())
        self.assertEqual(pending.run_ended()[0]["unsent"], ["tw-paper-1"])
        pending.mark("tw-paper-1", relay.SENT)
        outbox.append(late)
        with mock.patch.object(relay.PendingInput, "clear", side_effect=OSError("disk full")):
            with self.assertRaisesRegex(OSError, "disk full"):
                settle()
        first, retry = pending.run_ended()
        self.assertEqual([first["outbox"], retry["outbox"]], [[earlier], [late]])
        self.assertEqual(retry["unsent"], [])
        self.assertNotIn("set_aside", retry)
        self.assertEqual(outbox.load(), [])
        self.assertIsNotNone(pending.load())
        self.assertEqual(json.loads(Path(outbox.set_aside_path).read_bytes()), [damaged])
        before = self.files()
        for waiting in (True, False):
            with self.subTest(waiting=waiting), mock.patch("sys.stdout", new_callable=io.StringIO) as printed:
                self.assertEqual(relay.main(site.set_aside_args(second), today=self.today), 0)
                self.assertEqual(printed.getvalue().count("set aside outbox entry order-retired:tw-paper-1"), 1)
                self.assertEqual(printed.getvalue().count(relay.mask_account_numbers(first["set_aside"][0])), 1)
                self.assertIsNone(pending.load())
                self.assertIsNone(pending.run_of())
                self.assertEqual(outbox.load(), [])
                after = self.files()
                if waiting:
                    for path in (pending.run_ended_path, outbox.set_aside_path):
                        self.assertEqual(after[Path(path).name], before[Path(path).name])
                else:
                    self.assertEqual(after, before)
                before = after

    def test_run_ended_refuses_repeated_pending_fields_before_recording(self):
        for field in ("id", "session"):
            with self.subTest(field=field):
                self.pending = relay.PendingInput(str(self.folder / field))
                original, journal = self.earlier_input_and_fresh_log()
                original["payload"] = {"session": "2026-10-16"}
                key = json.dumps(field) + ":"
                data = json.dumps(original).replace(key, key + '"other",' + key)
                Path(self.pending.path).write_text(data)
                with self.assertRaisesRegex(relay.OutboxInvalid, "states the field .* twice"):
                    relay.resolve_run_ended(self.pending, "session:0", "run ended", journal, today=self.today)
                self.assertEqual(self.pending.run_ended(), [])
                self.assertEqual(Path(self.pending.path).read_text(), data)
                # Only the owner commands read strictly; the adapter's own
                # read keeps its start rules (docs/manual/ibkr-adapter.md).
                self.assertIsInstance(self.pending.load(), dict)

    def entries(self):
        """The folder as lstat sees it: a regular file by its bytes, a link by its target, anything else by its kind.

        Never follows a link, so a refusal that changed a link, or wrote
        through one, shows here.
        """
        found = {}
        for p in self.folder.iterdir():
            mode = p.lstat().st_mode
            if stat.S_ISREG(mode):
                found[p.name] = ("file", p.read_bytes())
            elif stat.S_ISLNK(mode):
                found[p.name] = ("link", os.readlink(p))
            else:
                found[p.name] = (stat.S_IFMT(mode), None)
        return found

    def check_run_record_refused(self, name, replace, kind):
        """resolve --run-ended refuses, by name, a .run record replace(path) left not a regular file, changing nothing."""
        self.pending = relay.PendingInput(str(self.folder / name))
        _, journal = self.earlier_input_and_fresh_log()
        Path(self.pending.lock_path).touch()
        replace(Path(self.pending.run_path))
        before = self.entries()
        with self.assertRaises(relay.ResolveRefused) as caught:
            relay.resolve_run_ended(self.pending, "session:0", "run ended", journal, today=self.today)
        signal.alarm(0)
        assert_run_refusal(self, caught.exception, self.pending.run_path, kind)
        self.assertEqual(self.entries(), before)
        self.assertFalse(os.path.lexists(self.pending.run_ended_path))

    def test_run_ended_refuses_a_run_record_that_is_not_a_regular_file(self):
        # The .run record is read only as the regular file inspected, never
        # through a link, never by opening a FIFO, and a folder is refused by
        # name (docs/manual/redelivery.md, "Who runs the commands"; fail
        # closed, AGENTS.md rule 5).
        def link_to_a_valid_record(path):
            path.symlink_to(path.rename(path.with_name(path.name + ".target")))

        def folder(path):
            path.unlink()
            path.mkdir()

        for kind, replace in (("link", link_to_a_valid_record), ("FIFO", self.replace_with_fifo), ("folder", folder)):
            with self.subTest(kind=kind):
                self.check_run_record_refused(kind, replace, kind)

    def test_run_ended_names_a_dangling_run_record_link_as_not_a_regular_file(self):
        # A dangling link was refused as a missing record; it is named as
        # what it is (docs/manual/redelivery.md, "Who runs the commands").
        def dangling(path):
            path.unlink()
            path.symlink_to(path.with_name("nowhere"))

        self.check_run_record_refused("dangling", dangling, "link")

    def test_run_ended_refuses_a_run_record_opened_as_a_non_regular_file_with_the_inspected_identity(self):
        # A .run removed after the lstat and its inode reused by a FIFO keeps
        # the device and inode the identity check compares, so the opened
        # file must itself be a regular file before anything is read from it
        # (docs/manual/redelivery.md, "Who runs the commands"; fail closed,
        # AGENTS.md rule 5).
        _, journal = self.earlier_input_and_fresh_log()
        Path(self.pending.lock_path).touch()
        inspected = os.lstat(self.pending.run_path)
        fstat = os.fstat

        def reused_by_a_fifo(fd):
            found = fstat(fd)
            if os.path.samestat(found, inspected):
                return os.stat_result((stat.S_IFIFO | 0o600,) + tuple(found)[1:])
            return found

        before = self.entries()
        with mock.patch.object(relay.os, "fstat", reused_by_a_fifo), \
                mock.patch.object(relay.PendingInput, "_read_run", side_effect=AssertionError("read")):
            with self.assertRaisesRegex(relay.ResolveRefused, r"is not a regular file \(a FIFO or a device\?\)") as caught:
                relay.resolve_run_ended(self.pending, "session:0", "run ended", journal, today=self.today)
        self.assertIn(self.pending.run_path, str(caught.exception))
        self.assertEqual(self.entries(), before)
        self.assertFalse(os.path.lexists(self.pending.run_ended_path))

    def test_run_record_that_is_a_regular_file_reads_for_the_owner_as_the_adapter_reads_it(self):
        self.earlier_input_and_fresh_log()
        self.assertEqual(self.pending.run_of_for_owner(),
                         {"input_id": "session:0", "log": "earlier.log", "run": "earlier"})
        self.assertEqual(self.pending.run_of_for_owner(), self.pending.run_of())

    def test_run_ended_refuses_a_padded_current_run_before_clearing_the_input(self):
        original, journal = self.earlier_input_and_fresh_log()
        self.pending.record_run(original["id"], relay.run_identity(journal) + " ", "fresh.log")
        Path(self.pending.lock_path).touch()
        before = self.entries()
        with self.assertRaisesRegex(relay.ResolveRefused, "not a run's identifier") as caught:
            relay.resolve_run_ended(self.pending, original["id"], "run ended", journal, today=self.today)
        self.assertIn(self.pending.run_path, str(caught.exception))
        self.assertEqual(self.entries(), before)

    def queued_retirement(self):
        original, journal = self.earlier_input_and_fresh_log()
        order = json.loads((test_relay.TESTDATA / "paper_released.json").read_text())
        relay.retire_order(self.pending, order, "session over", "its session is over", "adapter",
                           test_relay.RETIRED_AT, self.today, "session:0")
        outbox = relay.Outbox(self.pending.path + relay.OUTBOX_SUFFIX)
        [entry] = outbox.load()
        return original, journal, outbox, entry

    def stop_before_strike(self):
        original, journal, outbox, entry = self.queued_retirement()
        with mock.patch.object(relay.Outbox, "strike_all", side_effect=OSError("disk full")):
            with self.assertRaisesRegex(OSError, "disk full"):
                relay.resolve_run_ended(self.pending, original["id"], "run ended", journal, today=self.today)
        self.assertEqual(self.pending.run_ended()[0]["outbox"], [entry])
        self.assertEqual(outbox.load(), [entry])
        return original, journal, outbox, entry

    def test_run_ended_retry_strikes_only_its_recorded_entries_before_a_late_replacement(self):
        original, journal, outbox, _ = self.stop_before_strike()
        other = {"id": "session:8", "event_type": original["type"], "schema_version": 1,
                 "event_time": original["recorded_at"], "payload": {}}
        self.pending.record_run_ended(dict(self.pending.run_ended()[0], input={"id": "session:9"}, outbox=[other]))
        fresh = dict(other, id="session:10")
        outbox.extend([other, fresh])
        recorded = Path(self.pending.run_ended_path).read_bytes()
        replacement = dict(original, id="e:1")
        strike_all = relay.Outbox.strike_all

        def strike_then_replace(box, ids, **kwargs):
            strike_all(box, ids, **kwargs)
            self.pending.save(replacement)

        with mock.patch.object(relay.Outbox, "strike_all", strike_then_replace):
            with self.assertRaisesRegex(relay.SettledNotCleared, "outbox entries struck"):
                relay.resolve_run_ended(self.pending, original["id"], "retry", journal, today=self.today)
        self.assertEqual(self.pending.load(), replacement)
        self.assertEqual(Path(self.pending.run_ended_path).read_bytes(), recorded)
        self.assertEqual(outbox.load(), [other, fresh])

    def test_run_ended_retry_refuses_a_changed_recorded_outbox_entry(self):
        original, journal, outbox, entry = self.stop_before_strike()
        entry["payload"]["detail"] = "different retirement"
        outbox._write_text(json.dumps([entry], separators=(",", ":")), outbox.path)
        before = self.files()
        with self.assertRaisesRegex(relay.ResolveRefused, "outbox entry .* does not match"):
            relay.resolve_run_ended(self.pending, original["id"], "retry", journal, today=self.today)
        self.assertEqual(self.files(), before)

    def malformed_retirement_and_replacement(self, rewrite=None):
        original, journal, outbox, entry = self.queued_retirement()
        entry["schema_version"] = True
        outbox._write_text(json.dumps([entry], separators=(",", ":")), outbox.path)
        [(_, text)] = outbox.load_texts()
        strike_all = relay.Outbox.strike_all

        def strike_then_replace(box, ids, **kwargs):
            strike_all(box, ids, **kwargs)
            if rewrite is None:
                self.pending.save(dict(original, id="e:1"))
            else:
                Path(self.pending.path).write_bytes(rewrite)

        return journal, text, mock.patch.object(relay.Outbox, "strike_all", strike_then_replace)

    def test_run_ended_reports_settlement_on_a_failed_final_read(self):
        for case, data, failure in (
                ("torn", b'{"id":', json.JSONDecodeError),
                ("encoding", b'\xff', UnicodeDecodeError),
                ("underflow", b'{"amount":1e-400}', relay.OutboxInvalid),
                ("repeat", b'{"id":"other","id":"session:0","type":"market.session.closed",'
                           b'"sequence":2,"recorded_at":"2026-10-16T20:00:00Z"}', relay.OutboxInvalid),
                ("nested", b'[' * (sys.getrecursionlimit() + 1), (RecursionError, json.JSONDecodeError)),
                ("deep65", json.dumps({"deep": nested(64)}).encode(), relay.ResolveRefused),
                ("changed", b'{}', relay.ResolveRefused)):
            with self.subTest(case=case):
                self.pending = relay.PendingInput(str(self.folder / case))
                journal, text, replace = self.malformed_retirement_and_replacement(data)
                with replace, writers_watched() as writers, mock.patch.object(
                        relay.Outbox, "_write_text", autospec=True, side_effect=relay.Outbox._write_text) as write, \
                        self.assertRaises(relay.SettledNotCleared) as caught:
                    relay.resolve_run_ended(self.pending, "session:0", "run ended", journal, today=self.today,
                                            set_aside_malformed=True)
                self.assertEqual([w.call_count for w in writers], [1, 1, 1, 0])
                self.assertEqual([c.args[2] for c in write.call_args_list].count(self.pending.path + relay.OUTBOX_SUFFIX), 1)
                self.assertIsInstance(caught.exception.__cause__, failure)
                if case == "deep65":
                    self.assertIn("input changed while being read", str(caught.exception.__cause__))
                self.assertEqual(caught.exception.set_aside, [text])
                self.assertEqual(self.pending.run_ended()[0]["set_aside"], [text])
                self.assertEqual(relay.Outbox(self.pending.path + relay.OUTBOX_SUFFIX).load(), [])
                self.assertEqual(Path(self.pending.path).read_bytes(), data)

    def test_settled_not_cleared_carries_the_set_aside_retirement(self):
        journal, text, replace = self.malformed_retirement_and_replacement()
        with replace, self.assertRaises(relay.ResolveRefused) as caught:
            relay.resolve_run_ended(self.pending, "session:0", "run ended", journal, today=self.today,
                                    set_aside_malformed=True)
        self.assertIsInstance(caught.exception, relay.SettledNotCleared)
        self.assertEqual(caught.exception.set_aside, [text])
        self.assertEqual(self.pending.run_ended()[0]["set_aside"], [text])
        self.assertEqual(relay.Outbox(self.pending.path + relay.OUTBOX_SUFFIX).load(), [])
        self.assertEqual(self.pending.load()["id"], "e:1")

    def test_run_ended_prints_the_set_aside_retirement_when_it_leaves_the_replacement(self):
        data = json.dumps({"deep": nested(64)}).encode()
        journal, text, replace = self.malformed_retirement_and_replacement(data)
        with replace, mock.patch("sys.stdout", new_callable=io.StringIO) as out, \
                mock.patch("sys.stderr", new_callable=io.StringIO) as err:
            code = relay.main(["resolve", "--run-ended", self.pending.path, "session:0", "--journal", journal,
                               "--reason", "run ended", "--set-aside-malformed"], today=self.today)
        self.assertEqual(code, 1)
        self.assertIn("set aside outbox entry order-retired:tw-paper-1", out.getvalue())
        self.assertEqual(out.getvalue().count(relay.mask_account_numbers(text)), 1)
        self.assertNotIn(relay.mask_account_numbers(text), err.getvalue())
        self.assertIn("outbox entries struck", err.getvalue())
        self.assertNotIn("The strike did not run", err.getvalue())
        self.assertNotIn("changed nothing", err.getvalue())
        self.assertEqual(Path(self.pending.path).read_bytes(), data)
        self.assertIn("sell by hand", out.getvalue())
        self.assertIn("refused: input session:0 is settled", err.getvalue())

    def test_lock_replaced_with_a_link_at_open_is_refused(self):
        self.pending.save(test_relay.envelope(0))
        lock = Path(self.pending.lock_path)
        lock.touch()
        target = self.folder / "elsewhere"
        target.write_bytes(b"keep this")
        real_open = os.open

        def swap(path, flags, *args, **kwargs):
            if path == self.pending.lock_path:
                lock.unlink()
                lock.symlink_to(target)
            return real_open(path, flags, *args, **kwargs)

        with mock.patch.object(os, "open", swap):
            with self.assertRaisesRegex(relay.ResolveRefused, "cannot open the lock"):
                self.resolve()
        self.assertTrue(lock.is_symlink())
        self.assertEqual(target.read_bytes(), b"keep this")

    def test_lock_replaced_with_another_regular_file_is_refused_before_flock(self):
        self.pending.save(test_relay.envelope(0))
        self.pending.mark("tw-1", "handing-over")
        replacement = self.folder / "replacement"
        replacement.touch()
        real_open = os.open

        def swap(path, flags, *args, **kwargs):
            if path == self.pending.lock_path:
                replacement.replace(path)
            return real_open(path, flags, *args, **kwargs)

        with open(self.pending.lock_path, "w") as held:
            relay.fcntl.flock(held, relay.fcntl.LOCK_EX)
            with mock.patch.object(os, "open", swap), mock.patch.object(relay.fcntl, "flock") as flock:
                with self.assertRaisesRegex(relay.ResolveRefused, "lock .* changed; check the adapter's folder"):
                    self.resolve()
                flock.assert_not_called()
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertEqual(self.pending.decisions(), [])

    def test_lock_replaced_by_a_locked_file_between_open_and_flock_is_refused(self):
        self.pending.save(test_relay.envelope(0))
        self.pending.mark("tw-1", "handing-over")
        replacement = self.folder / "replacement"
        flock = relay.fcntl.flock
        opened = []

        def swap_then_lock(fd, flags):
            opened.append(fd)
            replacement.replace(self.pending.lock_path)
            flock(fd, flags)

        with replacement.open("w") as held:
            flock(held, relay.fcntl.LOCK_EX)
            with mock.patch.object(relay.fcntl, "flock", swap_then_lock):
                with self.assertRaisesRegex(relay.ResolveRefused, "lock .* changed; check the adapter's folder"):
                    self.resolve()
            self.assertTrue(os.path.samestat(os.fstat(held.fileno()), os.lstat(self.pending.lock_path)))
            with self.assertRaises(OSError):
                os.fstat(opened[0])
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertEqual(self.pending.decisions(), [])

    def test_distinct_owners_are_refused_on_opposite_sides_of_the_lock_open(self):
        self.pending.save(test_relay.envelope(0))
        lock = Path(self.pending.lock_path)
        lock.touch()
        lock_owner = lock.stat().st_uid
        pending_owner = lock_owner + 1
        pending = os.lstat(self.pending.path)

        def owned(real):
            def inspect(*args, **kwargs):
                result = real(*args, **kwargs)
                if os.path.samestat(result, pending):
                    return mock.Mock(wraps=result, st_uid=pending_owner, st_mode=result.st_mode,
                                     st_dev=result.st_dev, st_ino=result.st_ino)
                return result
            return inspect

        with mock.patch.object(os, "lstat", owned(os.lstat)), \
                mock.patch.object(os, "fstat", side_effect=owned(os.fstat)) as checked, \
                mock.patch.object(os, "open", wraps=os.open) as opened:
            with mock.patch.object(relay, "_effective_user", return_value=lock_owner):
                with self.assertRaisesRegex(relay.ResolveRefused, "only the owner"):
                    self.resolve()
            opened.assert_not_called()
            with mock.patch.object(relay, "_effective_user", return_value=pending_owner):
                with self.assertRaisesRegex(relay.ResolveRefused, "not a regular file the owner"):
                    self.resolve()
            opened.assert_called_once()
            self.assertEqual(opened.call_args.args[0], self.pending.lock_path)
            checked.assert_called_once()

    def retire(self):
        relay.retire(self.pending, "tw-1", "owner", "no contract", today=self.today)

    def settle(self):
        relay.settle_ended_run(self.pending, str(self.folder / "engine.log"), "owner", "run ended")

    def decisions_without_pending_input(self):
        journal = test_relay.write_engine_journal(self.folder / "engine.log", [])
        (self.folder / relay.ENGINE_LOCK).touch()
        self.pending.record_decision({"client_order_id": "tw-1", "decision": "sent",
                                      "run": relay.run_identity(journal)})

    def test_settle_refuses_decisions_replaced_with_a_link_or_regular_file(self):
        self.decisions_without_pending_input()

        def replace(path):
            original = path.rename(self.folder / "original")
            if link:
                path.symlink_to(original)
            else:
                path.write_bytes(original.read_bytes())

        for link in (False, True):
            with self.subTest(link=link):
                self.check_swap(self.settle, self.pending.decisions_path, replace)

    def test_settle_refuses_a_decisions_fifo_without_blocking(self):
        self.decisions_without_pending_input()
        self.check_swap(self.settle, self.pending.decisions_path, self.replace_with_fifo)
        self.assertEqual(self.pending.handovers(), {})
        self.assertFalse(Path(self.pending.never_sent_path).exists())

    def test_settle_uses_one_decisions_snapshot_without_pending_input(self):
        self.decisions_without_pending_input()
        with mock.patch("builtins.open", wraps=open) as opened:
            self.settle()
        reads = [call for call in opened.call_args_list if call.args[0] == self.pending.decisions_path]
        self.assertEqual(len(reads), 1)

    def test_null_pending_input_cannot_authorize_uninspected_decisions(self):
        self.decisions_without_pending_input()
        Path(self.pending.path).write_text("null")
        with self.assertRaises(relay.ResolveRefused):
            self.settle()

    def test_retire_and_settle_refuse_a_pending_link_before_creating_the_lock(self):
        self.pending.save(test_relay.envelope(0))
        path = Path(self.pending.path)
        path.symlink_to(path.rename(self.folder / "original"))
        for command in (self.retire, self.settle):
            with self.subTest(command=command.__name__):
                with self.assertRaisesRegex(relay.ResolveRefused, "not a regular file"):
                    command()
                self.assertFalse(Path(self.pending.lock_path).exists())

    def test_retire_and_settle_refuse_a_lock_link(self):
        self.pending.save(test_relay.envelope(0))
        target = self.folder / "elsewhere"
        Path(self.pending.lock_path).symlink_to(target)
        for command in (self.retire, self.settle):
            with self.subTest(command=command.__name__):
                with self.assertRaisesRegex(relay.ResolveRefused, "not a regular file"):
                    command()
                self.assertFalse(target.exists())

    def test_settle_refuses_a_link_as_the_only_record_of_a_decision(self):
        target = self.folder / "elsewhere"
        target.touch()
        Path(self.pending.decisions_path).symlink_to(target)
        with self.assertRaisesRegex(relay.ResolveRefused, "not a regular file"):
            self.settle()
        self.assertFalse(Path(self.pending.lock_path).exists())

    def test_settle_still_requires_the_decisions_owner_when_no_input_waits(self):
        Path(self.pending.decisions_path).touch()
        lstat = os.lstat

        def other_owner(path):
            found = lstat(path)
            if path == self.pending.decisions_path:
                return mock.Mock(st_uid=found.st_uid + 1, st_mode=found.st_mode)
            return found

        with mock.patch.object(os, "lstat", other_owner):
            with self.assertRaisesRegex(relay.ResolveRefused, "only the owner"):
                self.settle()
        self.assertFalse(Path(self.pending.lock_path).exists())

    def test_no_input_or_decisions_refuses_before_creating_a_lock(self):
        with self.assertRaisesRegex(relay.ResolveRefused, "no input awaits its reply .*so no order is stopped"):
            self.retire()
        with self.assertRaisesRegex(relay.ResolveRefused, "no input awaits its reply .*approve the fresh run without "
                                                         "-never-sent"):
            self.settle()
        self.assertFalse(Path(self.pending.lock_path).exists())


class RunEndedPendingReadTests(unittest.TestCase):
    """resolve --run-ended judges only a pending file that is absent or holds one input object it can read.

    Refusals before and after recording the settlement preserve different
    evidence (docs/manual/redelivery.md, "Who runs the commands";
    fail closed, AGENTS.md rule 5).
    """

    def site(self, damaged=True):
        """The first run's input left waiting, with an eligible malformed retirement unless not damaged; the args."""
        site = test_loop.LoopTests("setUp")
        site.setUp()
        self.addCleanup(site.doCleanups)
        if damaged:
            second, _ = site.damaged_retirement_left_by_the_first_run(lambda e: e.update(schema_version=True))
        else:
            second = site.left_waiting_by_the_first_run("session:1", commits=True)
        Path(site.pending + ".lock").touch()
        return site.pending, site.set_aside_args(second)

    def settle(self, args):
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            self.assertEqual(relay.main(args, today=test_loop.SESSION), 0)
        self.assertFalse(Path(args[2]).exists())
        return printed.getvalue()

    def test_run_ended_refuses_a_pending_file_that_is_not_an_input_object(self):
        deep = b"[" * 200 + b"]" * 200
        cases = [("a", b"null", False), ("b", b"null", True)]
        cases += [("c", data, False) for data in (b"[]", b'"x"', b"1", b"true", b"false")]
        cases += [("d", data, False) for data in (b"[[[1]]]", deep)]
        for case, data, settled_first in cases:
            with self.subTest(case=case, data=data[:8]):
                path, args = self.site()
                if settled_first:
                    self.assertIn("set aside outbox entry order-retired:tw-paper-1", self.settle(args))
                Path(path).write_bytes(data)
                assert_refused_with_no_write(self, args, path, "not an input object")

    def test_run_ended_reprints_notices_only_when_the_pending_file_is_absent(self):
        path, args = self.site()
        text = self.settle(args)
        [aside] = relay.PendingInput(path).run_ended()[0]["set_aside"]
        self.assertEqual(text.count(relay.mask_account_numbers(aside)), 1)
        before = snapshot(Path(path).parent)
        for _ in range(2):
            again = self.settle(args)
            self.assertEqual(again.count("set aside outbox entry order-retired:tw-paper-1"), 1)
            self.assertEqual(again.count(relay.mask_account_numbers(aside)), 1)
            self.assertEqual(snapshot(Path(path).parent), before)
        Path(path).write_bytes(b"null")
        assert_refused_with_no_write(self, args, path, "not an input object")
        with self.subTest("absent, with no settlement naming a set-aside text"):
            path, args = self.site(damaged=False)
            self.settle(args)
            assert_refused_with_no_write(self, args, path, "no input awaits its reply")

    def test_run_ended_refuses_an_unreadable_pending_file_at_each_pre_write_read(self):
        # (a) one digit past the interpreter's integer limit, (b) not JSON,
        # (c) arrays nested past the recursion limit under the pure-Python
        # scanner, which recurses where the C one may not. Written in place
        # just before the first read, and before each of the two rereads
        # ahead of any write.
        limit = sys.get_int_max_str_digits()
        depth = sys.getrecursionlimit() + 1
        cases = (("a", b'{"id":"session:1","n":' + b"1" * (limit + 1) + b"}"),
                 ("b", b"{bad"),
                 ("c", b"[" * depth + b"]" * depth))
        real = relay.PendingInput.load_for_owner
        for read in (1, 2, 3):
            for case, data in cases:
                with self.subTest(read=read, case=case):
                    if case == "a" and limit == 0:
                        self.skipTest("the interpreter has no integer digit limit")
                    path, args = self.site()
                    expected = dict(snapshot(Path(path).parent), **{Path(path).name: data})
                    calls = []

                    def load(pending, inspected, **options):
                        calls.append(inspected)
                        if len(calls) == read:
                            Path(pending.path).write_bytes(data)
                        return real(pending, inspected, **options)

                    scanner = (mock.patch.object(json.scanner, "make_scanner", json.scanner.py_make_scanner)
                               if case == "c" else contextlib.nullcontext())
                    with scanner, mock.patch.object(relay.PendingInput, "load_for_owner", autospec=True,
                                                    side_effect=load):
                        assert_refused_with_no_write(self, args, path, "cannot be read as JSON: ", expected)
                    self.assertEqual(len(calls), read, "refused at the read the file was damaged before")

    def test_run_ended_refuses_a_pending_input_whose_type_is_not_a_string(self):
        # A settlement whose input type is not a string is one run_ended
        # refuses at every later start, so none is written (fail closed,
        # AGENTS.md rule 5).
        for kind in (None, False, 1, [], {}):
            with self.subTest(kind=kind):
                path, args = self.site()
                waiting = json.loads(Path(path).read_bytes())
                waiting["type"] = kind
                Path(path).write_text(json.dumps(waiting), encoding="utf-8")
                line = assert_refused_with_no_write(self, args, path, "type that is not a string")
                self.assertIn("this command changed nothing", line)

    def test_run_ended_refuses_an_input_whose_recorded_run_is_empty(self):
        # An empty run is no run: run_ended refuses a settlement naming it
        # (fail closed, AGENTS.md rule 5).
        path, args = self.site()
        pending = relay.PendingInput(path)
        record = json.loads(Path(pending.run_path).read_bytes())
        record["run"] = ""
        Path(pending.run_path).write_text(json.dumps(record), encoding="utf-8")
        line = assert_refused_with_no_write(self, args, pending.run_path, "no record of the run it was sent to")
        self.assertIn("this command changed nothing", line)

    def test_run_ended_refuses_an_unusable_run_record_before_any_write(self):
        path, args = self.site()
        pending = relay.PendingInput(path)
        current = relay.run_identity(args[args.index("--journal") + 1])
        for run in ("", " \t", " r ", current + " "):
            with self.subTest(run=run):
                pending.record_run("session:1", run, "engine.log")
                reason = "names an empty run" if not run else "not a run's identifier"
                line = assert_refused_with_no_write(self, args, pending.run_path, reason)
                self.assertIn("this command changed nothing", line)

        for log in BAD_LOG_NAMES:
            with self.subTest(log=log):
                path, args = self.site()
                pending = relay.PendingInput(path)
                pending.record_run("session:1", pending.run_of()["run"], log)
                line = assert_refused_with_no_write(self, args, pending.run_path, "not a log file name")
                self.assertIn("this command changed nothing", line)

        # A crash resume can copy the run to another log (ADR 0027 section 6).
        with self.subTest(log="crashed.log"):
            path, args = self.site(damaged=False)
            pending = relay.PendingInput(path)
            run = pending.run_of()["run"]
            pending.record_run("session:1", run, "crashed.log")
            self.settle(args)
            self.assertEqual([line["run"] for line in pending.run_ended()], [run])
            self.assertIsNone(pending.load())

    def run_chain_site(self):
        """Three distinct runs. The walk keeps c and b and stops at a (relay.run_logs, ADR 0027)."""
        logs = test_relay.RunLogsTests("setUp")
        logs.setUp()
        self.addCleanup(logs.doCleanups)
        first = logs.write("a.log", at="2026-10-15T15:00:00Z")
        second = logs.write("b.log", ["a.log"], at="2026-10-17T03:30:00Z")
        fresh = Path(logs.dir.name) / "c.log"
        approval = test_relay.log_group(2, [("input", "operator.run.approved", 2, {
            "previous_log": "b.log", "previous_log_final_hash": logs.final_hash("b.log")})])
        # The approval ID names the run. Give c its own before hashing the chain (ADR 0027).
        approval[0] = approval[0].replace('"id":"e:2"', '"id":"approval:c"')
        lines = [test_relay.log_header()] + test_relay.log_group(1, [test_relay.CONFIGURATION]) + approval
        fresh.write_text(test_relay.chained(lines), encoding="utf-8")
        runs = {Path(log).name: relay.run_identity(log) for log in (first, second, str(fresh))}
        self.assertEqual(len(set(runs.values())), 3)
        self.assertEqual(relay.run_logs(str(fresh), today=test_relay.TODAY), [str(fresh), second])
        return fresh, runs

    def waiting_on_chain(self, fresh, log, run):
        pending = relay.PendingInput(str(fresh.with_name("pending-" + Path(log).stem + ".json")))
        Path(pending.lock_path).touch()
        pending.record_run("session:0", run, log)
        pending.save(dict(test_relay.envelope(0), recorded_at="2026-10-17T13:30:00Z"))
        return pending, ["resolve", "--run-ended", pending.path, "session:0", "--journal", str(fresh),
                         "--reason", "a fresh run after a reboot"]

    def test_run_ended_refuses_a_run_record_whose_identity_contradicts_the_log_it_names(self):
        def check(pending, args, log, run):
            line = assert_refused_with_no_write(self, args, pending.run_path, log)
            self.assertIn("this command changed nothing", line)
            self.assertNotIn(run, line)

        fresh, runs = self.run_chain_site()
        for case, log, run in (("fresh log", "c.log", runs["b.log"]),
                               ("a log the walk returns", "b.log", runs["a.log"]),
                               ("the log that stopped the walk", "a.log", runs["b.log"])):
            with self.subTest(case):
                pending, args = self.waiting_on_chain(fresh, log, run)
                check(pending, args, log, run)

        for damaged in (False, True):
            with self.subTest("a log the walk returns, committing an unsent release", damaged=damaged):
                path, args = self.site(damaged=damaged)
                pending = relay.PendingInput(path)
                run = "synthetic-contradicting-run-X"
                pending.record_run("session:1", run, "engine.log")
                check(pending, args, "engine.log", run)

    def test_run_ended_settles_a_run_record_that_matches_the_log_it_names(self):
        fresh, runs = self.run_chain_site()
        for log in ("b.log", "a.log"):
            with self.subTest(log=log):
                pending, args = self.waiting_on_chain(fresh, log, runs[log])
                self.settle(args)
                self.assertEqual([entry["run"] for entry in pending.run_ended()], [runs[log]])

    def test_run_ended_refuses_a_deeply_nested_run_record_naming_it(self):
        path, args = self.site()
        record = Path(relay.PendingInput(path).run_path)
        record.write_text(NESTED_RUN, encoding="utf-8")
        with refuse_nested_run():
            assert_refused_with_no_write(self, args, str(record), "too deeply nested")

    def test_run_ended_refuses_a_settlement_it_cannot_read_back(self):
        # The settlement's line is read back as run_ended reads it before
        # anything is written: one too deeply nested to read refuses with
        # nothing changed (fail closed, AGENTS.md rule 5).
        path, args = self.site()
        pending = relay.PendingInput(path)
        real = relay._strict_loads
        reached = []

        def loads(text):
            if '"refused":"run ended"' in text:
                reached.append(text)
                raise RecursionError("maximum recursion depth exceeded")
            return real(text)

        with mock.patch.object(relay, "_strict_loads", loads):
            line = assert_refused_with_no_write(self, args, pending.run_ended_path, "too deeply nested")
        self.assertEqual(len(reached), 1, "the settlement's own line was the one read back")
        self.assertIn("this command changed nothing", line)

    def test_run_ended_reader_names_a_settlement_too_deeply_nested_to_read(self):
        # A settlement line the decoder cannot read for its depth stops the
        # reader with HandoverRecordInvalid, never a traceback (fail closed,
        # AGENTS.md rule 5).
        path, args = self.site()
        self.settle(args)
        pending = relay.PendingInput(path)
        with mock.patch.object(relay, "_strict_loads", side_effect=RecursionError("maximum recursion depth")):
            with self.assertRaises(relay.HandoverRecordInvalid) as caught:
                pending.run_ended()
        self.assertIn(pending.run_ended_path + " line 1", str(caught.exception))
        self.assertIn("too deeply nested", str(caught.exception))

    def test_run_ended_pending_refusals_say_this_command_changed_nothing(self):
        # A rerun after SettledNotCleared meets an input already settled, so
        # the pending-file refusals never say nothing is settled.
        path, args = self.site()
        Path(path).write_bytes(b"null")
        line = assert_refused_with_no_write(self, args, path, "not an input object")
        self.assertNotIn("nothing is settled", line)
        self.assertIn("this command changed nothing", line)
        path, args = self.site()
        Path(path).write_bytes(b"{bad")
        line = assert_refused_with_no_write(self, args, path, "cannot be read as JSON: ")
        self.assertNotIn("nothing is settled", line)
        self.assertIn("this command changed nothing", line)

    # The fixed nesting cap resolve --run-ended judges values by: 64 levels
    # for a pending input, a queued outbox entry and a quoted set-aside text,
    # 66 for a saved .run-ended line, the top level counted as 1
    # (docs/manual/redelivery.md, "Who runs the commands"; fail closed,
    # AGENTS.md rule 5).

    def without_copy(self, path, change):
        """Drop the waiting input's same-ID copy from the outbox, then change the pending input by change; the input."""
        outbox = Path(path + relay.OUTBOX_SUFFIX)
        entries = [e for e in json.loads(outbox.read_bytes()) if e["id"] != "session:1"]
        outbox.write_text(json.dumps(entries, separators=(",", ":")), encoding="utf-8")
        waiting = json.loads(Path(path).read_bytes())
        change(waiting)
        Path(path).write_text(json.dumps(waiting), encoding="utf-8")
        return waiting

    @staticmethod
    def pending_changes(depth):
        # (a) an array beside a 401-digit integer; (b) a fill's version. The
        # input object is level 1, so nested(depth - 1) nests it depth deep.
        return (("a", lambda w: w.update(deep=nested(depth - 1), big=10 ** 400)),
                ("b", lambda w: w.update(type=relay.FILL_TYPE, schema_version=nested(depth - 1))))

    def test_run_ended_refuses_a_pending_value_nested_past_the_cap(self):
        for case, change in self.pending_changes(65):
            with self.subTest(case=case):
                path, args = self.site()
                self.without_copy(path, change)
                line = assert_refused_with_no_write(self, args, path, "nests values more than 64 levels deep")
                self.assertIn("this command changed nothing", line)
                self.assertNotIn("does not match", line)
                self.assertNotIn("this build reads only versions", line)
                self.assertNotIn("[[", line, "no damaged value is printed")

    def test_run_ended_settles_a_pending_value_nested_exactly_to_the_cap(self):
        (_, settles), (_, fill) = self.pending_changes(64)
        path, args = self.site()
        waiting = self.without_copy(path, settles)
        self.settle(args)
        self.assertEqual(relay.PendingInput(path).run_ended()[0]["input"], waiting)
        path, args = self.site()
        self.without_copy(path, fill)
        line = assert_refused_with_no_write(self, args, "session:1", "this build reads only versions")
        self.assertNotIn("levels deep", line)

    def stop_before_strike(self, path):
        """The first settlement of the site's input stopped by a failed strike: recorded and set aside, nothing struck."""
        with mock.patch.object(relay.Outbox, "strike_all", side_effect=OSError("disk full")):
            with self.assertRaisesRegex(OSError, "disk full"):
                relay.resolve_run_ended(relay.PendingInput(path), "session:1", "a fresh run after a reboot",
                                        str(Path(path).parent / "run-2.log"), today=test_loop.SESSION,
                                        set_aside_malformed=True)
        self.assertEqual(len(relay.PendingInput(path).run_ended()), 1)

    @staticmethod
    def rewrite_outbox(path, change):
        outbox = Path(path + relay.OUTBOX_SUFFIX)
        entries = json.loads(outbox.read_bytes())
        change(entries)
        outbox.write_text(json.dumps(entries, separators=(",", ":")), encoding="utf-8")

    @staticmethod
    def report(depth):
        """A lifecycle report on the earlier run's order tw-paper-1, nested depth deep (the entry is level 1)."""
        payload = dict(test_relay.lifecycle_payload("tw-paper-1", "submitted"), deep=nested(depth - 2))
        return dict(id="ibkr:execution.order.lifecycle:early", event_type=relay.LIFECYCLE_TYPE, schema_version=2,
                    event_time="2026-10-16T20:00:01Z", payload=payload)

    def test_run_ended_refuses_a_queued_entry_nested_past_the_cap(self):
        deep = nested(63)  # level 3 to 65 under an entry's payload

        def copy(entries):
            entries[0]["payload"]["deep"] = deep

        def retirement(entries):
            entries[1]["payload"]["deep"] = deep

        cases = (("a", copy, False, 1), ("b", lambda entries: entries.append(self.report(65)), False, 3),
                 ("c-flag-on", retirement, False, 2), ("c-flag-off", retirement, False, 2),
                 ("r1", copy, True, 1), ("r2", retirement, True, 2))
        for case, change, retry, element in cases:
            with self.subTest(case=case):
                path, args = self.site()
                if case == "c-flag-off":
                    args = args[:-1]
                if retry:
                    self.stop_before_strike(path)
                self.rewrite_outbox(path, change)
                outbox = path + relay.OUTBOX_SUFFIX
                line = assert_refused_with_no_write(
                    self, args, "{} element {} nests values more than 64 levels deep".format(outbox, element),
                    "this command changed nothing")
                self.assertNotIn("[[", line, "no damaged value is printed")
        with self.subTest("r1 control: the retry appends nothing"):
            path, args = self.site()
            self.stop_before_strike(path)
            recorded = Path(relay.PendingInput(path).run_ended_path).read_bytes()
            self.settle(args)
            self.assertEqual(Path(relay.PendingInput(path).run_ended_path).read_bytes(), recorded)

    def test_run_ended_settles_a_queued_report_nested_exactly_to_the_cap(self):
        path, args = self.site()
        report = self.report(64)
        self.rewrite_outbox(path, lambda entries: entries.append(report))
        self.settle(args)
        self.assertEqual(relay.PendingInput(path).run_ended()[0]["outbox"], [report])

    @staticmethod
    def stream_entry(ident, payload):
        """An outbox entry with an envelope naming the same five fields, as a stream's entry is recorded."""
        fields = {"id": ident, "schema_version": 1, "event_time": "2026-10-16T20:00:03Z", "payload": payload}
        return dict(fields, event_type="t", envelope=dict(fields, type="t"))

    def test_run_ended_refuses_an_outbox_whose_stream_check_recurses(self):
        marker = {"marker": "stream"}
        same_json, loads = relay._same_json, json.loads

        for case in ("a", "b"):
            for retry in (False, True):
                with self.subTest(case=case, retry=retry):
                    path, args = self.site()
                    if retry:
                        self.stop_before_strike(path)
                    self.rewrite_outbox(path, lambda entries: entries.append(self.stream_entry("s:1", marker)))
                    text = Path(path + relay.OUTBOX_SUFFIX).read_text(encoding="utf-8")
                    reached = []

                    def compare(a, b):
                        if a == marker or b == marker:
                            reached.append(a)
                            raise RecursionError("maximum recursion depth exceeded")
                        return same_json(a, b)

                    def decode(s, *options, **named):
                        if s == text:
                            reached.append(s)
                            raise RecursionError("maximum recursion depth exceeded")
                        return loads(s, *options, **named)

                    patch = (mock.patch.object(relay, "_same_json", compare) if case == "a"
                             else mock.patch.object(relay.json, "loads", decode))
                    with patch:
                        assert_refused_with_no_write(self, args, path + relay.OUTBOX_SUFFIX,
                                                     "cannot be read as JSON")
                    self.assertTrue(reached, "the injected fault was reached")

    def strike_refusal(self, args, *, retry=False, fault=None, replace=False):
        box = relay.Outbox(args[2] + relay.OUTBOX_SUFFIX)
        (_, _), (_, notice) = box.load_texts()
        if fault:
            change = {"fault": fault}
            if fault == "_same_json":
                change["append"] = json.dumps(self.stream_entry("s:1", {"marker": "stream"}))
            reason = (f"{box.path} cannot be read as JSON at the strike's locked reread: "
                      "maximum recursion depth exceeded")
        else:
            entry = self.report(65)
            if replace:
                entry["id"] = "session:1"
            change = {"replace_first" if replace else "append": json.dumps(entry)}
            reason = (f"{box.path} element {1 if replace else 3} of the strike's locked reread nests values "
                      "more than 64 levels deep: it is not as the adapter records an entry")
        with at_strike(**change) as (snapshots, reached):
            assert_settlement_kept_strike_refused(self, args, reason, new_settlement=not retry, notices=[notice],
                                                  writes=[1, 0 if retry else 1, 1, 0])
        self.assertEqual(len(reached), int(bool(fault)))
        self.assertEqual(snapshots, [Path(box.path).read_bytes()])
        return notice

    def test_run_ended_keeps_the_settlement_if_the_strike_reads_a_deep_outbox(self):
        for replace in (False, True):
            with self.subTest(replace=replace):
                _, args = self.site()
                self.strike_refusal(args, replace=replace)
        with self.subTest(depth=64):
            path, args = self.site()
            entry = json.dumps(self.report(64), separators=(", ", ": "))
            with at_strike(append=entry):
                self.settle(args)
            self.assertEqual(Path(path + relay.OUTBOX_SUFFIX).read_bytes(), ("[" + entry + "]").encode())

    def test_run_ended_keeps_the_settlement_if_the_strike_cannot_read_the_outbox(self):
        for fault in ("loads", "_same_json", "_element_texts"):
            with self.subTest(fault=fault):
                _, args = self.site()
                self.strike_refusal(args, fault=fault)

    def test_run_ended_reports_the_settlement_if_the_locked_reread_raises_oserror(self):
        for number in (errno.EIO, errno.ENOENT):
            with self.subTest(errno=number):
                path, args = self.site()
                box = relay.Outbox(path + relay.OUTBOX_SUFFIX)
                (_, _), (_, notice) = box.load_texts()
                folder = Path(path).parent
                before = snapshot(folder)
                error = OSError(number, os.strerror(number), box.path)
                reads = []

                def fail_reread(name, *args, **options):
                    if name == box.path:
                        reads.append(name)
                        if len(reads) == 2:
                            raise error
                    return open(name, *args, **options)

                with mock.patch.object(relay, "open", fail_reread, create=True):
                    reason = f"{box.path} cannot be read at the strike's locked reread: {error.strerror}"
                    assert_settlement_kept_strike_refused(self, args, reason, new_settlement=True, notices=[notice],
                                                          writes=[1, 1, 1, 0])
                self.assertEqual(len(reads), 2)
                for name, data in before.items():
                    self.assertEqual((folder / name).read_bytes(), data, name)

    def test_run_ended_retry_keeps_the_settlement_if_only_its_strike_reads_a_deep_outbox(self):
        for fault in (None, "loads"):
            with self.subTest(fault=fault):
                path, args = self.site()
                self.stop_before_strike(path)
                self.strike_refusal(args, retry=True, fault=fault)

    def strike_refusal_lines(self, args, *, lock_failure=False):
        """The refusal and its notices when only the strike fails (docs/manual/redelivery.md)."""
        out, err = io.StringIO(), io.StringIO()
        if lock_failure:
            box = relay.Outbox(args[2] + relay.OUTBOX_SUFFIX)
            failure = mock.patch.object(relay.Outbox, "strike_all",
                                        side_effect=relay.OutboxLockError(box.lock_path, "flock", "failed"))
        else:
            failure = at_strike(fault="loads")
        with failure, contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            self.assertEqual(relay.main(args, today=test_loop.SESSION), 1)
        self.assertEqual(out.getvalue(), "")
        self.assertNotIn(test_loop.ACCOUNT, err.getvalue())
        lines = err.getvalue().splitlines()
        self.assertIn("The strike did not run", lines[0])
        return lines

    def test_run_ended_strike_refusal_prints_each_historical_text_once_in_order(self):
        path, args = self.site()
        self.stop_before_strike(path)
        box = relay.Outbox(path + relay.OUTBOX_SUFFIX)
        [first] = box.set_aside_texts()
        second = json.dumps(json.loads(first), separators=(", ", ": "))
        self.assertNotEqual(first, second)
        box.set_aside([second])
        self.settled_line(path, lambda line: line["set_aside"].extend([second, first, second]))
        before = snapshot(Path(path).parent)
        for lock_failure in (False, True):
            with self.subTest(lock_failure=lock_failure):
                _, *notices = self.strike_refusal_lines(args, lock_failure=lock_failure)
                self.assertEqual(snapshot(Path(path).parent), before)
                self.assertEqual(len(notices), 2)
                for text, notice in zip((first, second), notices):
                    self.assertIn(relay.mask_account_numbers(text), notice)
                    self.assertIn("<account>", notice)

    def test_run_ended_retry_prints_each_notice_once_after_the_strike(self):
        strike = relay.Outbox.strike_all
        for changed in (False, True):
            with self.subTest(pending_changed=changed):
                path, args = self.site()
                self.stop_before_strike(path)
                box = relay.Outbox(path + relay.OUTBOX_SUFFIX)
                [first] = box.set_aside_texts()
                second = json.dumps(json.loads(first), separators=(", ", ": "))
                self.assertNotEqual(first, second)
                box.set_aside([second])
                self.settled_line(path, lambda line: line["set_aside"].extend([second, first]))

                def strike_then_change(box, ids, **options):
                    strike(box, ids, **options)
                    if changed:
                        Path(path).write_bytes(b"{}")

                out, err = io.StringIO(), io.StringIO()
                with mock.patch.object(relay.Outbox, "strike_all", strike_then_change), \
                        contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                    code = relay.main(args, today=test_loop.SESSION)
                self.assertEqual(code, 1 if changed else 0, err.getvalue())
                self.assertEqual(Path(path).exists(), changed)
                if changed:
                    self.assertIn("input session:1 is settled", err.getvalue())
                outputs = [out.getvalue()]
                if not changed:
                    before = snapshot(Path(path).parent)
                    outputs.append(self.settle(args))
                    self.assertEqual(snapshot(Path(path).parent), before)
                first_notice, second_notice = map(relay.mask_account_numbers, (first, second))
                for printed in outputs:
                    self.assertEqual(printed.count(first_notice), 1)
                    self.assertEqual(printed.count(second_notice), 1)
                    self.assertLess(printed.index(first_notice), printed.index(second_notice))

    def test_run_ended_strike_refusal_escapes_the_retirement_id_and_entry_on_one_line(self):
        path, args = self.site()
        box = relay.Outbox(path + relay.OUTBOX_SUFFIX)
        (copy, _), (entry, _) = box.load_texts()
        entry["id"] += "\nextra\t\x1b\u2028line"
        text = json.dumps(entry, ensure_ascii=False).replace("{", "{\r\n", 1)
        queued = ("[" + json.dumps(copy) + "," + text + "]").encode()
        Path(box.path).write_bytes(queued)
        _, *notices = self.strike_refusal_lines(args)
        self.assertEqual(Path(box.path).read_bytes(), queued)
        self.assertEqual(Path(box.set_aside_path).read_bytes(), ("[" + text + "]").encode())
        self.assertEqual(relay.PendingInput(path).run_ended()[0]["set_aside"], [text])
        self.assertEqual(len(notices), 1)
        self.assertIn(r"order-retired:tw-paper-1\nextra\t\u001b\u2028line into", notices[0])
        self.assertIn(r"{\r\n", notices[0])
        self.assertNotIn("\x1b", notices[0])
        self.assertIn("<account>", notices[0])

    def test_run_ended_strike_refusal_identifies_entries_named_only_by_an_earlier_line(self):
        path, args = self.site()
        self.stop_before_strike(path)
        pending = relay.PendingInput(path)
        report = self.report(3)
        relay.Outbox(path + relay.OUTBOX_SUFFIX).append(report)
        message, notice = self.strike_refusal_lines(args)
        earlier, latest = pending.run_ended()
        self.assertEqual(latest["outbox"], [report])
        self.assertNotIn("set_aside", latest)
        self.assertIn(relay.mask_account_numbers(earlier["set_aside"][0]), notice)
        self.assertIn(f"Each entry listed below is named in {pending.run_ended_path}.", message)

    def test_run_ended_refuses_persistent_strike_time_damage_at_the_first_read(self):
        path, args = self.site()
        self.strike_refusal(args)
        line = assert_refused_with_no_write(self, args, path + relay.OUTBOX_SUFFIX,
                                            "element 3 nests values more than 64 levels deep")
        self.assertIn("this command changed nothing", line)

    def test_run_ended_retry_finishes_after_a_transient_strike_fault(self):
        path, args = self.site()
        notice = self.strike_refusal(args, fault="loads")
        record = Path(relay.PendingInput(path).run_ended_path)
        before = record.read_bytes()
        with writers_watched() as writers:
            printed = self.settle(args)
        self.assertEqual([w.call_count for w in writers], [1, 0, 1, 1])
        self.assertEqual(printed.count(relay.mask_account_numbers(notice)), 1)
        self.assertEqual(record.read_bytes(), before)
        self.assertEqual(relay.Outbox(path + relay.OUTBOX_SUFFIX).load(), [])

    def check_set_aside_change(self, change, *, during_read=False):
        path, _ = self.site()
        pending = relay.PendingInput(path)
        box = relay.Outbox(path + relay.OUTBOX_SUFFIX)
        side = Path(box.set_aside_path)
        side.write_bytes(b'[{"id":"earlier"}]')
        Path(box.lock_path).touch()
        before = snapshot(side.parent)
        inspect = relay._owner_stat
        original = side.stat()
        fstat = os.fstat
        read_started = False

        def change_file():
            if change == "replace":
                other = side.with_name("replacement")
                other.write_bytes(b"[]")
                other.replace(side)
                before[side.name] = b"[]"
            elif change == "rewrite":
                side.write_bytes(b"[]")
                self.assertTrue(os.path.samestat(original, side.stat()))
                before[side.name] = b"[]"
            elif change == "remove":
                side.unlink()
                del before[side.name]

        def inspect_then_change(name, **options):
            found = inspect(name, **options)
            if name == str(side) and not during_read:
                change_file()
            return found

        def open_for_read(name, *args, **options):
            stream = open(name, *args, **options)
            if name == str(side) and during_read:
                read = stream.read

                def changed_read():
                    nonlocal read_started
                    read_started = True
                    change_file()
                    return read()

                stream.read = changed_read
            return stream

        def descriptor_stat(fd):
            found = fstat(fd)
            if not read_started or not os.path.samestat(original, found):
                return found
            if change == "replace":
                # Only the path reveals the replacement, even if unlink changed ctime.
                return original
            if change in ("st_mtime_ns", "st_ctime_ns"):
                fields = {key: getattr(original, key) for key in
                          ("st_mode", "st_dev", "st_ino", "st_size", "st_mtime_ns", "st_ctime_ns")}
                fields[change] += 1
                return mock.Mock(**fields)
            return found

        with mock.patch.object(relay, "_owner_stat", inspect_then_change), \
                mock.patch.object(relay, "open", open_for_read, create=True), \
                mock.patch.object(relay.os, "fstat", descriptor_stat), writers_watched() as writers, \
                mock.patch.object(relay.Outbox, "_write_text", autospec=True,
                                  side_effect=relay.Outbox._write_text) as write, \
                self.assertRaises(relay.ResolveRefused) as refused:
            relay.resolve_run_ended(pending, "session:1", "a fresh run after a reboot",
                                    str(side.parent / "run-2.log"), today=test_loop.SESSION, set_aside_malformed=True)
        self.assertIn(str(side), str(refused.exception))
        self.assertIn("This command changed nothing", str(refused.exception))
        if during_read:
            self.assertTrue(read_started)
            self.assertEqual(str(refused.exception), f"The set-aside file {side} changed. This command changed "
                             "nothing. Keep the adapter stopped and the files intact.")
        self.assertEqual([w.call_count for w in writers], [1, 0, 0, 0])
        write.assert_not_called()
        self.assertEqual(snapshot(side.parent), before)

    def test_run_ended_refuses_if_the_set_aside_file_changes_before_the_copy(self):
        # The command's first inspection is kept for the copy's locked read,
        # so a change after it, even before the copy looks again, is refused.
        for replace in (False, True):
            with self.subTest(replace=replace):
                path, _ = self.site()
                pending = relay.PendingInput(path)
                box = relay.Outbox(path + relay.OUTBOX_SUFFIX)
                side = Path(box.set_aside_path)
                side.write_bytes(b'[{"id":"earlier"}]')
                copy = relay.Outbox.set_aside

                def change_then_copy(outbox, texts, **options):
                    if replace:
                        other = side.with_name("replacement")
                        other.write_bytes(b"[]")
                        other.replace(side)
                    else:
                        side.unlink()
                    return copy(outbox, texts, **options)

                with mock.patch.object(relay.Outbox, "set_aside", change_then_copy), \
                        mock.patch.object(relay.Outbox, "_write_text", autospec=True,
                                          side_effect=relay.Outbox._write_text) as write, \
                        self.assertRaises(relay.ResolveRefused) as refused:
                    relay.resolve_run_ended(pending, "session:1", "a fresh run after a reboot",
                                            str(side.parent / "run-2.log"), today=test_loop.SESSION,
                                            set_aside_malformed=True)
                self.assertIn(str(side), str(refused.exception))
                self.assertIn("This command changed nothing", str(refused.exception))
                write.assert_not_called()
                self.assertFalse(Path(pending.run_ended_path).exists())

    def test_run_ended_refuses_if_the_inspected_set_aside_file_vanishes(self):
        self.check_set_aside_change("remove")

    def test_run_ended_refuses_if_the_inspected_set_aside_file_is_replaced(self):
        self.check_set_aside_change("replace")

    def test_run_ended_refuses_if_the_set_aside_file_changes_on_the_same_inode(self):
        self.check_set_aside_change("rewrite")

    def test_run_ended_refuses_a_set_aside_change_during_the_read(self):
        for change in ("rewrite", "replace", "st_mtime_ns", "st_ctime_ns"):
            with self.subTest(change=change):
                self.check_set_aside_change(change, during_read=True)

    def test_run_ended_refuses_a_deep_entry_in_the_existing_set_aside_file(self):
        for retry in (False, True):
            for depth in (65, 64):
                with self.subTest(retry=retry, depth=depth):
                    path, args = self.site()
                    box = relay.Outbox(path + relay.OUTBOX_SUFFIX)
                    side = Path(box.set_aside_path)
                    copied = box.load_texts()[1][1]
                    if retry:
                        self.stop_before_strike(path)
                        self.assertEqual(side.read_bytes(), ("[" + copied + "]").encode())
                    deep = json.dumps(self.report(depth))
                    side.write_text("[" + deep + ("," + copied if retry else "") + "]", encoding="utf-8")
                    if depth == 65:
                        assert_refused_inside_set_aside(
                            self, args, side, "element 1 nests values more than 64 levels deep: "
                            "it is not as the adapter sets an entry aside")
                    else:
                        with mock.patch.object(relay.Outbox, "_write_text", autospec=True,
                                               side_effect=relay.Outbox._write_text) as write:
                            self.settle(args)
                        self.assertEqual([c.args[2] for c in write.call_args_list].count(str(side)), int(not retry))
                        self.assertEqual(side.read_bytes(), ("[" + deep + "," + copied + "]").encode())

    def test_run_ended_checks_set_aside_depth_even_without_a_new_copy(self):
        path, args = self.site(damaged=False)
        side = Path(path + relay.OUTBOX_SUFFIX + relay.SET_ASIDE_SUFFIX)
        side.write_text(json.dumps([self.report(65)]), encoding="utf-8")
        line = assert_refused_with_no_write(self, args[:-1], str(side), "element 1 nests values more than 64 levels deep")
        self.assertIn("Stop for a person: leave the adapter stopped and keep the files as they are", line)

    def test_run_ended_refuses_a_set_aside_file_too_deeply_nested_to_read(self):
        for retry in (False, True):
            for function in ("_strict_loads", "_element_texts"):
                with self.subTest(retry=retry, function=function):
                    path, args = self.site()
                    side = Path(path + relay.OUTBOX_SUFFIX + relay.SET_ASIDE_SUFFIX)
                    if retry:
                        self.stop_before_strike(path)
                    else:
                        side.write_text('[{"id":"aside:earlier","note":"kept"}]', encoding="utf-8")
                    saved = side.read_text(encoding="utf-8")
                    original, reached = getattr(relay, function), []

                    def fail(text):
                        if text == saved:
                            reached.append(text)
                            raise RecursionError("maximum recursion depth exceeded")
                        return original(text)

                    with mock.patch.object(relay, function, fail):
                        assert_refused_inside_set_aside(
                            self, args, side, "cannot be read as JSON: it is nested too deeply to read")
                    self.assertEqual(len(reached), 1)

    def settled_line(self, path, change):
        """Rewrite the site's first settlement with change, after two blank lines so it is line 3; its path."""
        pending = relay.PendingInput(path)
        line = json.loads(Path(pending.run_ended_path).read_bytes().splitlines()[0])
        change(line)
        Path(pending.run_ended_path).write_text("\n\n" + json.dumps(line) + "\n", encoding="utf-8")
        return pending

    def test_run_ended_reader_refuses_a_line_nested_past_the_cap(self):
        # The line is level 1 and its input level 2, so nested(depth - 2)
        # nests the line depth deep.
        for depth in (66, 67):
            with self.subTest(depth=depth):
                path, args = self.site()
                self.settle(args)
                pending = self.settled_line(path, lambda line: line["input"].update(deep=nested(depth - 2)))
                if depth == 66:
                    self.assertEqual(pending.run_ended()[0]["input"]["deep"], nested(64))
                    continue
                with self.assertRaises(relay.HandoverRecordInvalid) as caught:
                    pending.run_ended()
                self.assertEqual(str(caught.exception), "{} line 3 nests values more than 66 levels deep".format(
                    pending.run_ended_path))

    def test_run_ended_refuses_a_saved_line_nested_past_the_cap_before_any_write(self):
        for waiting in (False, True):
            with self.subTest(waiting=waiting):
                path, args = self.site()
                saved = Path(path).read_bytes()
                self.settle(args)
                pending = self.settled_line(path, lambda line: line["outbox"].append(nested(65)))
                if waiting:
                    Path(path).write_bytes(saved)
                expected = "refused: {} line 3 nests values more than 66 levels deep".format(pending.run_ended_path)
                if waiting:
                    expected += "; this command changed nothing"
                line = assert_refused_with_no_write(self, args, pending.run_ended_path, "levels deep")
                self.assertEqual(line, expected)

    def test_run_ended_refuses_a_set_aside_text_it_cannot_show_before_any_write(self):
        notice = relay._set_aside_notice
        for case in ("first", "retry", "reprint"):
            with self.subTest(case=case):
                path, args = self.site()
                pending = relay.PendingInput(path)
                [(_, text)] = [(e, t) for e, t in relay.Outbox(path + relay.OUTBOX_SUFFIX).load_texts()
                               if e["id"] == "order-retired:tw-paper-1"]
                where = "{} element 2".format(path + relay.OUTBOX_SUFFIX)
                if case == "retry":
                    self.stop_before_strike(path)
                    where = "{} line 1".format(pending.run_ended_path)
                elif case == "reprint":
                    self.settle(args)
                    Path(pending.run_ended_path).write_bytes(b"\n" + Path(pending.run_ended_path).read_bytes())
                    where = "{} line 2".format(pending.run_ended_path)
                reached = []

                def shown(quoted, set_aside_path):
                    if quoted == text:
                        reached.append(quoted)
                        raise RecursionError("maximum recursion depth exceeded")
                    return notice(quoted, set_aside_path)

                with mock.patch.object(relay, "_set_aside_notice", shown):
                    line = assert_refused_with_no_write(self, args, where, "cannot be shown")
                self.assertTrue(reached, "the injected fault was reached")
                self.assertIn("this command changed nothing", line)

    def test_run_ended_refuses_a_notice_either_output_stream_cannot_encode(self):
        for stdout, stderr in (("ascii", "utf-8"), ("utf-8", "ascii")):
            with self.subTest(stdout=stdout, stderr=stderr):
                path, args = self.site()
                self.rewrite_outbox(path, lambda entries: entries[1]["payload"].update(client_order_id="café"))
                before = snapshot(Path(path).parent)
                output, error = io.BytesIO(), io.BytesIO()
                with io.TextIOWrapper(output, encoding=stdout, write_through=True) as out, \
                        io.TextIOWrapper(error, encoding=stderr, errors="backslashreplace", write_through=True) as err, \
                        writers_watched() as writers, contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                    self.assertEqual(relay.main(args, today=test_loop.SESSION), 1)
                    self.assertEqual(output.getvalue(), b"")
                    [message] = error.getvalue().decode(stderr).splitlines()
                self.assertIn(f"refused: {path}{relay.OUTBOX_SUFFIX} element 2 holds a set-aside text that cannot be shown",
                              message)
                self.assertIn("this command changed nothing", message)
                for writer in writers:
                    writer.assert_not_called()
                self.assertEqual(snapshot(Path(path).parent), before)

    def test_run_ended_refuses_a_notice_when_an_output_stream_is_closed(self):
        for closed in ("stdout", "stderr"):
            with self.subTest(closed=closed):
                path, args = self.site()
                before = snapshot(Path(path).parent)
                output, err = io.StringIO(), io.StringIO()
                out_stream = None if closed == "stdout" else output
                err_stream = None if closed == "stderr" else err
                with writers_watched() as writers, contextlib.redirect_stdout(out_stream), \
                        contextlib.redirect_stderr(err_stream):
                    self.assertEqual(relay.main(args, today=test_loop.SESSION), 1)
                shown = err if closed == "stdout" else output
                [message] = shown.getvalue().splitlines()
                self.assertIn(f"refused: {path}{relay.OUTBOX_SUFFIX} element 2 holds a set-aside text that cannot "
                              "be shown", message)
                self.assertIn(f"there is no {closed} to print it to", message)
                self.assertIn("this command changed nothing", message)
                for writer in writers:
                    writer.assert_not_called()
                self.assertEqual(snapshot(Path(path).parent), before)

    def test_run_ended_refuses_a_notice_when_stdout_is_closed_or_takes_no_text(self):
        closed = io.TextIOWrapper(io.BytesIO(), encoding="utf-8")
        closed.close()
        for case, stream, reason in (("closed", closed, "there is no stdout to print it to"),
                                     ("binary", io.BytesIO(), "stdout takes no text")):
            with self.subTest(case=case):
                path, args = self.site()
                before = snapshot(Path(path).parent)
                err = io.StringIO()
                with writers_watched() as writers, contextlib.redirect_stdout(stream), \
                        contextlib.redirect_stderr(err):
                    self.assertEqual(relay.main(args, today=test_loop.SESSION), 1)
                [message] = err.getvalue().splitlines()
                self.assertIn(f"refused: {path}{relay.OUTBOX_SUFFIX} element 2 holds a set-aside text that cannot "
                              "be shown", message)
                self.assertIn(reason, message)
                self.assertIn("this command changed nothing", message)
                for writer in writers:
                    writer.assert_not_called()
                self.assertEqual(snapshot(Path(path).parent), before)

    def test_run_ended_refuses_a_saved_notice_that_cannot_encode_as_utf8(self):
        def add_bad_notice(line):
            entry = json.loads(line["set_aside"][0])
            entry["id"] = "unprintable:\ud800"
            line["set_aside"].append(json.dumps(entry))

        for retry in (True, False):
            with self.subTest(retry=retry):
                path, args = self.site()
                if retry:
                    self.stop_before_strike(path)
                else:
                    self.settle(args)
                pending = self.settled_line(path, add_bad_notice)
                before = snapshot(Path(path).parent)
                output, err = io.BytesIO(), io.StringIO()
                with io.TextIOWrapper(output, encoding="utf-8", write_through=True) as out, \
                        writers_watched() as writers, contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                    self.assertEqual(relay.main(args, today=test_loop.SESSION), 1)
                    self.assertEqual(output.getvalue(), b"")
                [message] = err.getvalue().splitlines()
                self.assertIn(f"refused: {pending.run_ended_path} line 3 holds a set-aside text that cannot be shown",
                              message)
                self.assertIn("UTF-8", message)
                self.assertIn("this command changed nothing", message)
                self.assertNotIn("unprintable", message)
                for writer in writers:
                    writer.assert_not_called()
                self.assertEqual(snapshot(Path(path).parent), before)

    def test_run_ended_reader_refuses_a_quoted_text_nested_past_the_cap(self):
        def quote(depth):
            def change(line):
                entry = json.loads(line["set_aside"][0])
                entry["payload"]["client_order_id"] = nested(depth - 2)
                line["set_aside"][0] = json.dumps(entry, separators=(",", ":"))
            return change

        for retry in (False, True):
            for depth in (64, 65):
                with self.subTest(retry=retry, depth=depth):
                    path, args = self.site()
                    if retry:
                        self.stop_before_strike(path)
                    else:
                        self.settle(args)
                    pending = self.settled_line(path, quote(depth))
                    if depth == 64:
                        self.assertEqual(len(pending.run_ended()), 1)
                        with contextlib.redirect_stdout(io.StringIO()):
                            self.assertEqual(relay.main(args, today=test_loop.SESSION), 0)
                        continue
                    expected = "refused: {} line 3 names a set-aside text nested more than 64 levels deep".format(
                        pending.run_ended_path)
                    if retry:
                        expected += "; this command changed nothing"
                    line = assert_refused_with_no_write(self, args, pending.run_ended_path, "levels deep")
                    self.assertEqual(line, expected)
        with self.subTest("a quoted stream entry is never compared past the cap"):
            path, args = self.site()
            self.settle(args)
            deep = {"deep": nested(62)}  # entry, envelope and payload bring the depth to 65
            quoted = json.dumps(self.stream_entry("s:1", deep), separators=(",", ":"))
            pending = self.settled_line(path, lambda line: line["set_aside"].append(quoted))
            same_json = relay._same_json

            def compare(a, b):
                if deep in (a, b):
                    raise AssertionError("compared past the cap")
                return same_json(a, b)

            with mock.patch.object(relay, "_same_json", compare):
                self.assertFalse(relay._is_entry_text(quoted))
                with self.assertRaises(relay.HandoverRecordInvalid) as caught:
                    pending.run_ended()
            self.assertEqual(str(caught.exception), "{} line 3 names a set-aside text nested more than 64 levels "
                             "deep".format(pending.run_ended_path))


@unittest.skipIf(os.geteuid() == 0, "the legitimate owner is a non-root user")
class OwnerRunTests(unittest.TestCase):
    """Every owner decision uses the inspected run under lock (docs/manual/redelivery.md, "Who runs the commands")."""

    entries = OwnerLinkTests.entries
    new_decisions = ("sent", "resend", "never-sent", "not-handed-over", "sent from never-sent",
                     "retire", "settle-ended-run", "settle after clear")
    commands = new_decisions + ("sent retry",)

    def prepare(self, command, *, lock=True):
        site = test_loop.LoopTests("setUp")
        site.setUp()
        self.addCleanup(site.doCleanups)
        site.committed_by_the_first_run("session:1")
        self.folder = Path(site.dir.name)
        self.journal = site.engine_log
        pending = relay.PendingInput(site.pending)
        self.run_id = relay.run_identity(self.journal)
        cid = "tw-paper-1"
        if command in ("never-sent", "settle after clear"):
            pending.record_refusal("session:1", cid, "no contract ID")
            if command == "settle after clear":
                relay.resolve(pending, cid, "never-sent", "IBKR shows nothing", today=test_loop.SESSION)
                pending.clear()
                self.assertFalse(os.path.lexists(pending.run_path))
                if not lock:
                    # Start with just the decisions beside a fresh pending path. Never remove a lock.
                    cleared = relay.PendingInput(str(self.folder / "cleared"))
                    shutil.copyfile(pending.decisions_path, cleared.decisions_path)
                    pending = cleared
        elif command == "retire":
            pending.record_refusal("session:1", cid, "no contract ID", order=test_loop.released_order()["payload"])
        elif command == "sent from never-sent":
            pending.mark(cid, relay.NEVER_SENT)
        elif command == "sent retry":
            # --sent stopped after the decision, before striking the retirement (ADR 0026, "The adapter").
            relay.retire_order(pending, test_loop.released_order()["payload"], "session over", "its session is over",
                               "adapter", test_relay.RETIRED_AT, test_loop.SESSION, "session:1")
            with mock.patch.object(relay.Outbox, "strike_all", side_effect=OSError("stopped before strike")):
                with self.assertRaisesRegex(OSError, "stopped before strike"):
                    relay.resolve(pending, cid, "sent", "checked IBKR", today=test_loop.SESSION)
            self.assertEqual(pending.handovers()[cid], relay.AT_BROKER)
            self.assertTrue(relay._last_decided(pending, cid, "sent", "session:1"))
            [queued] = relay.Outbox(pending.path + relay.OUTBOX_SUFFIX).load()
            self.assertEqual(queued["id"], relay.RETIRED_ID + cid)
        elif command != "settle-ended-run":
            pending.mark(cid, relay.HANDING_OVER)
            if command == "not-handed-over":
                pending.record_not_handed_over("session:1", cid, "socket closed")
        self.pending = pending
        self.path = Path(pending.run_path)
        self.lock = Path(pending.lock_path)
        if lock:
            self.lock.touch()
        else:
            self.assertFalse(self.lock.exists())
        if command.startswith("settle"):
            return lambda: relay.settle_ended_run(pending, self.journal, "owner", "run ended")
        if command == "retire":
            return lambda: relay.retire(pending, cid, "owner", "no contract ID", today=test_loop.SESSION)
        decision = "sent" if command in ("sent from never-sent", "sent retry") else command
        return lambda: relay.resolve(pending, cid, decision, "checked IBKR", today=test_loop.SESSION)

    def ensure_run(self):
        if not self.path.exists():
            self.pending.record_run("session:1", self.run_id, "engine.log")

    def refusal_without_writes(self, invoke, expected):
        with mock.patch.object(relay.Outbox, "append_once", autospec=True,
                               side_effect=relay.Outbox.append_once) as append, \
                mock.patch.object(relay.Outbox, "strike_all", autospec=True,
                                  side_effect=relay.Outbox.strike_all) as strike, \
                self.assertRaises(relay.ResolveRefused) as caught:
            invoke()
        append.assert_not_called()
        strike.assert_not_called()
        self.assertEqual(self.entries(), expected)
        return caught.exception

    def refused(self, invoke, kind, expected):
        def timed_out(signum, frame):
            self.fail("blocked on the .run FIFO")

        pending = self.pending
        previous = signal.signal(signal.SIGALRM, timed_out)
        try:
            signal.alarm(5)
            with mock.patch.object(pending, "run_of", wraps=pending.run_of) as plain, \
                    mock.patch.object(pending, "run_of_for_owner", wraps=pending.run_of_for_owner) as owner, \
                    mock.patch.object(pending, "_read_run", wraps=pending._read_run) as read, \
                    mock.patch("builtins.open", wraps=open) as opened, \
                    mock.patch.object(os, "open", wraps=os.open) as descriptors:
                error = self.refusal_without_writes(invoke, expected)
        finally:
            signal.alarm(0)
            signal.signal(signal.SIGALRM, previous)
        if kind == "changed":
            message = str(error)
            self.assertIn(pending.run_path, message)
            self.assertIn("the run record <path> changed", message.replace(pending.run_path, "<path>"))
        else:
            assert_run_refusal(self, error, pending.run_path, kind)
        if kind in ("link", "folder", "FIFO"):
            for call in opened.call_args_list + descriptors.call_args_list:
                self.assertNotIn(call.args[0], (pending.run_path, self.path))
        read.assert_not_called()
        plain.assert_not_called()
        owner.assert_called_once_with()

    def test_refuse_malformed_run_id_before_writing(self):
        for command in self.commands:
            for run in ("", " \t", " padded", "padded "):
                with self.subTest(command=command, run=run):
                    invoke = self.prepare(command)
                    self.pending.record_run("session:1", run, "engine.log")
                    # The relay's own reader keeps the record as written: the check is the owner's alone.
                    self.assertEqual(self.pending.run_of()["run"], run)
                    reason = "no record of the run it was sent to" if not run else "not a run's identifier"
                    error = self.refusal_without_writes(invoke, self.entries())
                    self.assertIn(self.pending.run_path, str(error))
                    self.assertIn(reason, str(error))

    def test_refuse_malformed_run_log_before_writing(self):
        for command in self.commands:
            for log in BAD_LOG_NAMES:
                with self.subTest(command=command, log=log):
                    invoke = self.prepare(command)
                    self.pending.record_run("session:1", self.run_id, log)
                    self.assertEqual(self.pending.run_of()["log"], log)
                    error = self.refusal_without_writes(invoke, self.entries())
                    self.assertIn(self.pending.run_path, str(error))
                    self.assertIn("not a log file name", str(error))

    def test_refuse_nonregular_run_without_opening_it(self):
        for command in self.commands:
            for kind in ("link", "dangling", "FIFO", "folder"):
                with self.subTest(command=command, kind=kind):
                    invoke = self.prepare(command)
                    if kind == "link":
                        self.ensure_run()
                        self.path.symlink_to(self.path.rename(self.folder / "target"))
                    else:
                        self.path.unlink(missing_ok=True)
                        if kind == "dangling":
                            self.path.symlink_to("missing")
                        elif kind == "FIFO":
                            os.mkfifo(self.path)
                        else:
                            self.path.mkdir()
                    self.refused(invoke, "link" if kind == "dangling" else kind, self.entries())

    def test_dangling_run_keeps_the_new_lock_across_retry(self):
        real_open = os.open
        # An interrupted --sent has already created its lock, which is never removed.
        for command in self.new_decisions:
            with self.subTest(command=command):
                invoke = self.prepare(command, lock=False)
                self.path.unlink(missing_ok=True)
                self.path.symlink_to("missing")
                expected = self.entries()
                expected[self.lock.name] = ("file", b"")
                locks = []

                def capture(path, flags, *args, **kwargs):
                    fd = real_open(path, flags, *args, **kwargs)
                    if path == self.pending.lock_path:
                        locks.append(os.fstat(fd))
                    return fd

                with mock.patch.object(os, "open", capture), mock.patch.object(os, "unlink", wraps=os.unlink) as unlink, \
                        mock.patch.object(os, "remove", wraps=os.remove) as remove:
                    for attempt in (1, 2):
                        self.refused(invoke, "link", expected)
                        self.assertEqual(len(locks), attempt)
                        self.assertTrue(os.path.samestat(locks[0], self.lock.lstat()))
                        self.assertTrue(os.path.samestat(locks[0], locks[-1]))
                        unlink.assert_not_called()
                        remove.assert_not_called()

    def test_refuse_run_replaced_after_inspection(self):
        real_lstat = os.lstat
        for command in self.commands:
            for replacement in ("file", "FIFO"):
                with self.subTest(command=command, replacement=replacement):
                    invoke = self.prepare(command)
                    self.ensure_run()
                    expected = self.entries()
                    original = self.folder / "original"
                    expected[original.name] = expected[self.path.name]
                    if replacement == "FIFO":
                        expected[self.path.name] = (stat.S_IFIFO, None)
                    swapped = []

                    def swap(path):
                        inspected = real_lstat(path)
                        if path == self.pending.run_path and not swapped:
                            swapped.append(inspected)
                            self.path.rename(original)
                            if replacement == "FIFO":
                                os.mkfifo(self.path)
                            else:
                                self.path.write_bytes(original.read_bytes())
                        return inspected

                    with mock.patch.object(os, "lstat", swap):
                        self.refused(invoke, "changed", expected)
                    self.assertEqual(len(swapped), 1)
                    self.assertFalse(os.path.samestat(swapped[0], self.path.lstat()))

    def test_refuse_fifo_mode_with_inspected_run_identity(self):
        real_fstat = os.fstat
        for command in self.commands:
            with self.subTest(command=command):
                invoke = self.prepare(command)
                self.ensure_run()
                inspected = self.path.lstat()

                def reused(fd):
                    opened = real_fstat(fd)
                    if os.path.samestat(opened, inspected):
                        return os.stat_result((stat.S_IFIFO | 0o600,) + tuple(opened)[1:])
                    return opened

                with mock.patch.object(os, "fstat", reused):
                    self.refused(invoke, "FIFO or a device?", self.entries())

    def test_owner_reads_run_once_under_lock_before_writing(self):
        for command in self.new_decisions:
            for record in ("absent", "matching", "other input", "other input, same run"):
                with self.subTest(command=command, record=record):
                    invoke = self.prepare(command)
                    if record == "absent":
                        self.path.unlink(missing_ok=True)
                    elif record == "other input":
                        self.pending.record_run("session:2", "other-run", "other.log")
                    elif record == "other input, same run":
                        self.pending.record_run("session:2", self.run_id, "engine.log")
                    else:
                        self.ensure_run()
                    pending = self.pending
                    before = self.entries()
                    decisions = pending.decisions()
                    read = pending.run_of_for_owner

                    def under_lock():
                        with self.lock.open() as other:
                            with self.assertRaises(BlockingIOError):
                                relay.fcntl.flock(other, relay.fcntl.LOCK_EX | relay.fcntl.LOCK_NB)
                        self.assertEqual(self.entries(), before)
                        result = read()
                        if record == "absent":
                            self.assertIsNone(result)
                        elif record == "other input":
                            self.assertEqual(result["run"], "other-run")
                        elif record == "other input, same run":
                            self.assertEqual(result["input_id"], "session:2")
                        return result

                    with mock.patch.object(pending, "run_of_for_owner", side_effect=under_lock) as owner, \
                            mock.patch.object(pending, "run_of", wraps=pending.run_of) as plain:
                        if record != "matching" and command == "settle-ended-run":
                            error = self.refusal_without_writes(invoke, before)
                            self.assertRegex(str(error), "was not sent to the run.*nothing for it")
                        else:
                            invoke()
                            after = pending.decisions()
                            self.assertEqual(len(after), len(decisions) + 1)
                            self.assertEqual(after[:-1], decisions)
                            decision = after[-1]
                            self.assertEqual(decision["client_order_id"], "tw-paper-1")
                            if command.startswith("settle"):
                                self.assertEqual(decision["decision"], "never-sent")
                                self.assertEqual(decision["log"], "engine.log")
                                [settlement] = pending.never_sent()
                                self.assertEqual(settlement["run"], self.run_id)
                            if record != "matching" and not command.startswith("settle"):
                                self.assertNotIn("run", decision)
                            else:
                                self.assertEqual(decision["run"], self.run_id)
                        plain.assert_not_called()
                        owner.assert_called_once_with()


class LoopRunTests(unittest.TestCase):
    """Relay expiry, recovery and broker findings still read the relay's own run (ADR 0026, "The adapter")."""

    def test_retire_order_reads_the_run_record_before_queuing_the_retirement(self):
        for text, reason in (("not json", "is not JSON"), ("{}", "is not a record of the run"),
                             (NESTED_RUN, "too deeply nested")):
            with self.subTest(reason=reason), tempfile.TemporaryDirectory() as folder:
                pending = relay.PendingInput(str(Path(folder) / "pending.json"))
                Path(pending.run_path).write_text(text, encoding="utf-8")
                before = snapshot(folder)
                with refuse_nested_run(), self.assertRaises(relay.HandoverRecordInvalid) as caught:
                    relay.retire_order(pending, test_loop.released_order()["payload"], "session over",
                                       "its session is over", "adapter", test_relay.RETIRED_AT,
                                       test_loop.SESSION, "session:1")
                self.assertIn(pending.run_path, str(caught.exception))
                self.assertIn(reason, str(caught.exception))
                self.assertEqual(snapshot(folder), before)

    def test_loop_decisions_use_only_run_of(self):
        for case in ("expiry", "inputless retirement", "queued retirement", "at broker"):
            with self.subTest(case=case):
                site = test_relay.RetireTests("setUp")
                site.setUp()
                self.addCleanup(site.doCleanups)
                pending = site.pending
                if case == "inputless retirement":
                    site.record_inputless_retirement()
                if case == "queued retirement":
                    first = site.relay(test_relay.Restarts({}, {"session:0": [test_relay.released("tw-1")]}),
                                       check=test_relay.session_over)
                    with mock.patch.object(pending, "record_decision", side_effect=OSError("stopped after queue")):
                        with self.assertRaises(OSError):
                            first.exchange(test_relay.envelope(0))
                    first.close()
                if case == "at broker":
                    pending.mark("tw-1", relay.NEVER_SENT)
                pending.record_run("session:0", "first", "engine.log")
                broker = test_relay.holding(executions=["tw-1"] if case == "at broker" else [])
                loop = site.relay(test_relay.Restarts({}, {"session:0": [test_relay.released("tw-1")]}),
                                  broker=broker, check=test_relay.session_over if case == "expiry" else None)
                with mock.patch.object(pending, "run_of", wraps=pending.run_of) as plain, \
                        mock.patch.object(pending, "run_of_for_owner", wraps=pending.run_of_for_owner) as owner:
                    if case == "at broker":
                        with self.assertRaises(relay.NeverSentAtBroker):
                            loop.exchange(test_relay.envelope(0))
                    else:
                        loop.exchange(test_relay.envelope(0))
                    plain.assert_called_once_with()
                    owner.assert_not_called()
                self.assertEqual(pending.decisions()[-1]["run"], "first")
