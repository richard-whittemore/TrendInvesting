"""Owner commands use the files they inspected (docs/manual/redelivery.md, "Who runs the commands")."""
import os
import sys
import unittest
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import relay
import test_relay


@unittest.skipIf(os.geteuid() == 0, "the legitimate owner is a non-root user")
class OwnerLinkTests(unittest.TestCase):
    setUp = test_relay.OwnerCommandTests.setUp

    def resolve(self):
        relay.resolve(self.pending, "tw-1", "sent", "IBKR shows tw-1", today=self.today)

    def check_pending_swap(self, command, replace):
        self.pending.mark("tw-1", "handing-over")
        flock = relay.fcntl.flock

        def lock_then_replace(fd, flags):
            flock(fd, flags)
            if flags & relay.fcntl.LOCK_EX:
                replace(Path(self.pending.path))

        with mock.patch.object(relay.fcntl, "flock", lock_then_replace):
            with self.assertRaisesRegex(relay.ResolveRefused, "check the adapter's folder") as caught:
                command()
        self.assertIn(self.pending.path, str(caught.exception))
        self.assertEqual(self.pending.handovers(), {"tw-1": "handing-over"})
        self.assertEqual(self.pending.decisions(), [])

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
