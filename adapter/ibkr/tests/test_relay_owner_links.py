"""Owner commands use the files they inspected (docs/manual/redelivery.md, "Who runs the commands")."""
import io
import json
import os
import signal
import sys
import unittest
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import relay
import test_relay


def guard_against_self_lock(case):
    def timed_out(signum, frame):
        case.fail("blocked trying to acquire the same lock twice")

    previous = signal.signal(signal.SIGALRM, timed_out)
    case.addCleanup(signal.signal, signal.SIGALRM, previous)
    signal.alarm(5)
    case.addCleanup(signal.alarm, 0)


class RelayLockTests(unittest.TestCase):
    setUp = test_relay.RelayTests.setUp
    relay = test_relay.RelayTests.relay

    def check_start_refused(self):
        with self.assertRaises(relay.PendingInUse) as caught:
            self.relay(test_relay.Restarts({}, {}))
        self.assertIn(self.pending.lock_path, str(caught.exception))

    def check_change_before_flock(self, change):
        flock = relay.fcntl.flock
        opened = []

        def change_then_lock(fd, flags):
            opened.append(fd)
            change(Path(self.pending.lock_path))
            flock(fd, flags)

        with mock.patch.object(relay.fcntl, "flock", change_then_lock):
            self.check_start_refused()
        with self.assertRaises(OSError):
            os.fstat(opened[0])

    def test_relay_start_refuses_a_lock_replaced_between_open_and_flock(self):
        # The command holds the replacement as the adapter locks the old
        # file (docs/manual/redelivery.md, "Who runs the commands").
        replacement = Path(self.dir.name) / "replacement"
        with replacement.open("w") as held:
            relay.fcntl.flock(held, relay.fcntl.LOCK_EX)
            self.check_change_before_flock(replacement.replace)
            self.assertTrue(os.path.samestat(os.fstat(held.fileno()), os.lstat(self.pending.lock_path)))

    def test_relay_start_refuses_a_lock_removed_between_open_and_flock(self):
        self.check_change_before_flock(Path.unlink)
        self.assertFalse(Path(self.pending.lock_path).exists())

    def test_relay_start_refuses_a_link_back_to_the_opened_lock(self):
        def link(path):
            path.symlink_to(path.rename(path.with_suffix(".original")))

        self.check_change_before_flock(link)

    def test_relay_start_refuses_a_hard_link_added_during_acquisition(self):
        outbox = relay.Outbox(self.pending.path + relay.OUTBOX_SUFFIX)
        self.check_change_before_flock(lambda path: os.link(path, outbox.lock_path))

    def test_relay_refuses_its_own_lock_renamed_to_the_outbox_lock(self):
        self.relay(test_relay.Restarts({}, {}))
        outbox = relay.Outbox(self.pending.path + relay.OUTBOX_SUFFIX)
        os.replace(self.pending.lock_path, outbox.lock_path)
        order = json.loads((test_relay.TESTDATA / "paper_released.json").read_text())
        guard_against_self_lock(self)
        with self.assertRaises(relay.ResolveRefused) as caught:
            relay.retire_order(self.pending, order, "session over", "its session is over", "adapter",
                               test_relay.RETIRED_AT, test_relay.RETIRED_AT.date(), "session:0")
        self.assertIn(outbox.lock_path, str(caught.exception))
        self.assertEqual(outbox.load(), [])
        self.assertEqual(self.pending.decisions(), [])

    def test_outbox_refuses_a_hard_link_added_during_acquisition(self):
        outbox = relay.Outbox(self.pending.path + relay.OUTBOX_SUFFIX)
        flock = relay.fcntl.flock

        def link_then_lock(fd, flags):
            os.link(outbox.lock_path, self.pending.lock_path)
            flock(fd, flags)

        with mock.patch.object(relay.fcntl, "flock", link_then_lock), self.assertRaises(relay.ResolveRefused) as caught:
            outbox.strike("session:0")
        self.assertIn(outbox.lock_path, str(caught.exception))

    def test_relay_start_never_follows_a_lock_link(self):
        target = Path(self.dir.name) / "elsewhere"
        Path(self.pending.lock_path).symlink_to(target)
        self.check_start_refused()
        self.assertFalse(target.exists())

    def test_relay_start_refuses_a_fifo_and_closes_it_before_flock(self):
        os.mkfifo(self.pending.lock_path)
        opened = []
        fstat = os.fstat

        def inspect(fd):
            opened.append(fd)
            return fstat(fd)

        with mock.patch.object(os, "fstat", inspect), mock.patch.object(relay.fcntl, "flock") as flock:
            self.check_start_refused()
            flock.assert_not_called()
        with self.assertRaises(OSError):
            os.fstat(opened[0])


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

    def unmarked_order(self):
        journal = self.folder / "engine.log"
        journal.write_text(test_relay.chained([test_relay.log_header()] + test_relay.log_group(1, [
            ("input", "market.session.closed", 1, {"session": "2026-10-16"}),
            ("decision", relay.RELEASED, 3, test_relay.go_release("tw-1")["payload"])])))
        (self.folder / relay.ENGINE_LOCK).touch()
        Path(self.pending.lock_path).touch()
        self.pending.record_run("e:1", relay.run_identity(str(journal)), journal.name)
        stamp = "2026-10-16T20:00:00Z"
        self.pending.save(dict(test_relay.envelope(0), id="e:1", event_time=stamp, recorded_at=stamp))
        return str(journal)

    def test_owner_commands_refuse_nonfinite_pending_numbers_before_acting(self):
        for command in ("--resend", "--run-ended", "settle-ended-run"):
            for token in ("1e400", "NaN", "Infinity", "-Infinity"):
                with self.subTest(command=command, token=token):
                    self.pending = relay.PendingInput(str(self.folder / f"{command}-{token}"))
                    pending = self.pending
                    if command == "--resend":
                        self.unmarked_order()
                        pending.mark("tw-1", relay.HANDING_OVER)
                        args = ["resolve", pending.path, "tw-1", command]
                    elif command == "--run-ended":
                        original, fresh = self.earlier_input_and_fresh_log()
                        Path(pending.lock_path).touch()
                        args = ["resolve", pending.path, original["id"], command, "--journal", fresh]
                    else:
                        args = [command, pending.path, "--journal", self.unmarked_order(), "--by", "owner"]
                    data = {"payload": {"rows": [{"amount": "TOKEN"}]}, **pending.load()}
                    Path(pending.path).write_text(json.dumps(data).replace('"TOKEN"', token))
                    before = self.files()
                    with mock.patch("sys.stderr", new_callable=io.StringIO) as err, \
                            mock.patch.object(relay, "_earlier_run", wraps=relay._earlier_run) as earlier:
                        code = relay.main(args + ["--reason", "checked IBKR"], today=self.today)
                    self.assertEqual(code, 1)
                    self.assertIn(f"refused: cannot encode {pending.path}: it holds or would hold NaN or an infinity",
                                  err.getvalue())
                    self.assertIn(data["id"], err.getvalue())
                    self.assertEqual(len(err.getvalue().splitlines()), 1)
                    earlier.assert_not_called()
                    self.assertEqual(self.files(), before)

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

    def queued_retirement(self):
        original, journal = self.earlier_input_and_fresh_log()
        order = json.loads((test_relay.TESTDATA / "paper_released.json").read_text())
        relay.retire_order(self.pending, order, "session over", "its session is over", "adapter",
                           test_relay.RETIRED_AT, self.today, "session:0")
        outbox = relay.Outbox(self.pending.path + relay.OUTBOX_SUFFIX)
        [entry] = outbox.load()
        return original, journal, outbox, entry

    def test_run_ended_refuses_non_string_pending_type_before_recording_or_striking(self):
        for index, kind in enumerate((None, False, 1, [], {})):
            with self.subTest(kind=kind):
                self.pending = relay.PendingInput(str(self.folder / f"pending-{index}"))
                original, journal, _, _ = self.queued_retirement()
                self.pending.save(dict(original, type=kind))
                Path(self.pending.lock_path).touch()
                before = self.files()
                with self.assertRaisesRegex(relay.ResolveRefused, "type") as caught:
                    relay.resolve_run_ended(self.pending, original["id"], "run ended", journal, today=self.today)
                self.assertIn(self.pending.path, str(caught.exception))
                self.assertEqual(self.files(), before)

    def test_run_ended_refuses_outbox_lock_symlink_to_pending_lock(self):
        original, journal, outbox, _ = self.queued_retirement()
        Path(self.pending.lock_path).touch()
        lock = Path(outbox.lock_path)
        lock.unlink()
        lock.symlink_to(self.pending.lock_path)
        before = self.files()
        guard_against_self_lock(self)
        with self.assertRaises(relay.ResolveRefused) as caught:
            relay.resolve_run_ended(self.pending, original["id"], "run ended", journal, today=self.today)
        self.assertIn(outbox.lock_path, str(caught.exception))
        self.assertEqual(self.files(), before)

    def test_run_ended_refuses_held_pending_lock_renamed_to_outbox_lock(self):
        original, journal, outbox, entry = self.queued_retirement()
        load_texts = relay.Outbox.load_texts

        def move_lock(box):
            # One link remains, so only the held descriptor identifies the
            # lock the command already owns (docs/manual/redelivery.md).
            os.replace(self.pending.lock_path, outbox.lock_path)
            return load_texts(box)

        guard_against_self_lock(self)
        with mock.patch.object(relay.Outbox, "load_texts", move_lock), self.assertRaises(relay.ResolveRefused) as caught:
            relay.resolve_run_ended(self.pending, original["id"], "run ended", journal, today=self.today)
        self.assertIn(outbox.lock_path, str(caught.exception))
        self.assertEqual(self.pending.run_ended(), [])
        self.assertEqual(self.pending.load(), original)
        self.assertEqual(outbox.load(), [entry])

    def test_outbox_refuses_a_second_hard_link_before_striking(self):
        _, _, outbox, entry = self.queued_retirement()
        os.link(outbox.lock_path, self.folder / "another-name")
        before = self.files()
        with self.assertRaisesRegex(relay.ResolveRefused, "exactly one hard link") as caught:
            outbox.strike(entry["id"])
        self.assertIn(outbox.lock_path, str(caught.exception))
        self.assertEqual(self.files(), before)

    def test_outbox_refuses_a_fifo_before_flock(self):
        _, _, outbox, entry = self.queued_retirement()
        os.unlink(outbox.lock_path)
        os.mkfifo(outbox.lock_path)
        with mock.patch.object(relay.fcntl, "flock") as flock:
            with self.assertRaises(relay.ResolveRefused) as caught:
                outbox.strike(entry["id"])
            flock.assert_not_called()
        self.assertIn(outbox.lock_path, str(caught.exception))
        self.assertEqual(outbox.load(), [entry])

    def test_run_ended_strikes_the_retirement_with_distinct_locks(self):
        original, journal, outbox, entry = self.queued_retirement()
        relay.resolve_run_ended(self.pending, original["id"], "run ended", journal, today=self.today)
        self.assertEqual(self.pending.run_ended()[0]["outbox"], [entry])
        self.assertEqual(outbox.load(), [])
        self.assertIsNone(self.pending.load())

    def test_run_ended_refuses_hard_link_to_outbox_lock_before_flock(self):
        original, journal, outbox, _ = self.queued_retirement()
        os.link(outbox.lock_path, self.pending.lock_path)
        before = self.files()
        opened = []
        real_open = os.open

        def track_open(path, *args, **kwargs):
            fd = real_open(path, *args, **kwargs)
            if path == self.pending.lock_path:
                opened.append(fd)
            return fd

        guard_against_self_lock(self)
        with mock.patch.object(os, "open", track_open), \
                mock.patch.object(relay.fcntl, "flock", wraps=relay.fcntl.flock) as flock:
            with self.assertRaises(relay.ResolveRefused) as caught:
                relay.resolve_run_ended(self.pending, original["id"], "run ended", journal, today=self.today)
            flock.assert_not_called()
        self.assertIn(self.pending.lock_path, str(caught.exception))
        self.assertEqual(len(opened), 1)
        with self.assertRaises(OSError):
            os.fstat(opened[0])
        self.assertEqual(self.files(), before)

    def check_pending_decode_refused(self, text):
        original, journal, _, _ = self.queued_retirement()
        Path(self.pending.lock_path).touch()
        Path(self.pending.path).write_text(text)
        before = self.files()
        with mock.patch("sys.stderr", new_callable=io.StringIO) as err:
            code = relay.main(["resolve", "--run-ended", self.pending.path, original["id"],
                               "--journal", journal, "--reason", "run ended"], today=self.today)
        self.assertEqual(code, 1)
        self.assertTrue(err.getvalue().startswith("refused: "), err.getvalue())
        self.assertIn(self.pending.path, err.getvalue())
        self.assertEqual(len(err.getvalue().splitlines()), 1)
        self.assertEqual(self.files(), before)

    def test_run_ended_refuses_pending_integer_beyond_decoder_limit(self):
        limit = sys.get_int_max_str_digits()
        if not limit:
            self.skipTest("integer conversion limit disabled")
        self.check_pending_decode_refused("1" + "0" * limit)

    def test_run_ended_refuses_pending_nesting_beyond_decoder_limit(self):
        depth = sys.getrecursionlimit() + 1
        # Exercise the recursive decoder even on Python versions whose C
        # scanner can read this depth (AGENTS.md rule 5).
        with mock.patch.object(json.scanner, "make_scanner", json.scanner.py_make_scanner):
            self.check_pending_decode_refused("[" * depth + "]" * depth)

    def test_run_ended_refuses_deeply_nested_settlement_and_outbox_evidence(self):
        depth = sys.getrecursionlimit() + 1
        nested = "[" * depth + "]" * depth
        for location in ("settlement", "embedded text", "outbox", "set-aside"):
            with self.subTest(location=location):
                self.pending = relay.PendingInput(str(self.folder / location))
                original, journal, box, entry = self.malformed_retirement()
                Path(self.pending.lock_path).touch()
                entry["payload"]["pad"] = "TOKEN"
                text = json.dumps(entry).replace('"TOKEN"', nested)
                if location in ("settlement", "embedded text"):
                    path = self.pending.run_ended_path
                    record = dict(input={"id": "other"}, outbox=[], unsent=[], refused=relay.RUN_ENDED,
                                  run="earlier", reason="fresh", at=original["recorded_at"],
                                  session_date=self.today.isoformat())
                    if location == "embedded text":
                        record["set_aside"] = [text]
                    else:
                        record["input"]["payload"] = "TOKEN"
                    Path(path).write_text("\n" + json.dumps(record).replace('"TOKEN"', nested) + "\n")
                    where = f"{path} line 2"
                else:
                    where = box.path if location == "outbox" else box.set_aside_path
                    Path(where).write_text("[" + text + "]")
                before = self.files()
                with mock.patch.object(json.scanner, "make_scanner", json.scanner.py_make_scanner), \
                        mock.patch("sys.stderr", new_callable=io.StringIO) as err:
                    code = relay.main(["resolve", "--run-ended", self.pending.path, original["id"],
                                       "--journal", journal, "--reason", "run ended", "--set-aside-malformed"],
                                      today=self.today)
                self.assertEqual(code, 1)
                self.assertTrue(err.getvalue().startswith("refused: "), err.getvalue())
                self.assertIn(where, err.getvalue())
                self.assertEqual(len(err.getvalue().splitlines()), 1)
                self.assertEqual(self.files(), before)

    def test_outbox_names_the_file_if_the_entry_text_decoder_exceeds_its_depth(self):
        _, _, box, _ = self.queued_retirement()
        Path(box.set_aside_path).write_bytes(Path(box.path).read_bytes())
        before = self.files()
        for path, read in ((box.path, box.load_texts), (box.set_aside_path, box.set_aside_texts)):
            with self.subTest(path=path), mock.patch.object(relay._JSON_DECODER, "raw_decode",
                                                          side_effect=RecursionError("maximum recursion depth")):
                with self.assertRaises(relay.OutboxInvalid) as caught:
                    read()
                self.assertIn(path, str(caught.exception))
                self.assertEqual(self.files(), before)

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

        def strike_then_replace(box, ids):
            strike_all(box, ids)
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
        outbox._write([entry])
        before = self.files()
        with self.assertRaisesRegex(relay.ResolveRefused, "outbox entry .* does not match"):
            relay.resolve_run_ended(self.pending, original["id"], "retry", journal, today=self.today)
        self.assertEqual(self.files(), before)

    def malformed_retirement(self):
        original, journal, outbox, entry = self.queued_retirement()
        entry["schema_version"] = True
        outbox._write([entry])
        return original, journal, outbox, entry

    def malformed_retirement_and_replacement(self, rewrite=None):
        original, journal, outbox, _ = self.malformed_retirement()
        [(_, text)] = outbox.load_texts()
        strike_all = relay.Outbox.strike_all

        def strike_then_replace(box, ids):
            strike_all(box, ids)
            if rewrite is None:
                self.pending.save(dict(original, id="e:1"))
            else:
                Path(self.pending.path).write_bytes(rewrite)

        return journal, text, mock.patch.object(relay.Outbox, "strike_all", strike_then_replace)

    def test_run_ended_rechecks_pending_under_lock_before_setting_aside(self):
        _, journal, _, _ = self.malformed_retirement()
        flock = relay.fcntl.flock
        replaced = []

        def replace_on_lock(fd, flags):
            flock(fd, flags)
            if flags == relay.fcntl.LOCK_EX and not replaced:
                self.pending.save(test_relay.envelope(1))
                replaced.append(self.files())

        guard_against_self_lock(self)
        with mock.patch.object(relay.fcntl, "flock", replace_on_lock):
            with self.assertRaisesRegex(relay.ResolveRefused, "pending file .* changed") as caught:
                relay.resolve_run_ended(self.pending, "session:0", "run ended", journal, today=self.today,
                                        set_aside_malformed=True)
        self.assertNotIsInstance(caught.exception, relay.SettledNotCleared)
        self.assertEqual(self.files(), replaced[0])

    def test_run_ended_reports_settlement_on_a_failed_final_read(self):
        for case, data, failure in (
                ("torn", b'{"id":', json.JSONDecodeError),
                ("encoding", b'\xff', UnicodeDecodeError),
                ("underflow", b'{"amount":1e-400}', relay.OutboxInvalid),
                ("repeat", b'{"id":"other","id":"session:0","type":"market.session.closed",'
                           b'"sequence":2,"recorded_at":"2026-10-16T20:00:00Z"}', relay.OutboxInvalid),
                ("nested", b'[' * (sys.getrecursionlimit() + 1), (RecursionError, json.JSONDecodeError)),
                ("changed", b'{}', relay.ResolveRefused)):
            with self.subTest(case=case):
                self.pending = relay.PendingInput(str(self.folder / case))
                journal, text, replace = self.malformed_retirement_and_replacement(data)
                with replace, self.assertRaises(relay.SettledNotCleared) as caught:
                    relay.resolve_run_ended(self.pending, "session:0", "run ended", journal, today=self.today,
                                            set_aside_malformed=True)
                cause = caught.exception.__cause__
                if case in ("torn", "encoding", "nested"):
                    self.assertIsInstance(cause, relay.OutboxInvalid)
                    self.assertIn(self.pending.path, str(cause))
                    cause = cause.__cause__
                self.assertIsInstance(cause, failure)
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
        journal, text, replace = self.malformed_retirement_and_replacement()
        with replace, mock.patch("sys.stdout", new_callable=io.StringIO) as out, \
                mock.patch("sys.stderr", new_callable=io.StringIO) as err:
            code = relay.main(["resolve", "--run-ended", self.pending.path, "session:0", "--journal", journal,
                               "--reason", "run ended", "--set-aside-malformed"], today=self.today)
        self.assertEqual(code, 1)
        self.assertIn("set aside outbox entry order-retired:tw-paper-1", out.getvalue())
        self.assertIn(relay.mask_account_numbers(text), out.getvalue())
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

    def test_settle_refuses_unsafe_outbox_lock_before_any_evidence_changes(self):
        for kind in ("symlink", "hard link", "directory"):
            with self.subTest(kind=kind):
                self.pending = relay.PendingInput(str(self.folder / kind))
                self.unmarked_order()
                lock = Path(self.pending.outbox.lock_path)
                if kind == "symlink":
                    lock.symlink_to(self.pending.lock_path)
                elif kind == "hard link":
                    lock.touch()
                    os.link(lock, self.folder / "other-name")
                else:
                    lock.mkdir()
                before = test_relay.saved_evidence(self.pending, self.pending.outbox)
                with self.assertRaises(relay.ResolveRefused) as caught:
                    self.settle()
                self.assertIn(str(lock), str(caught.exception))
                self.assertEqual(test_relay.saved_evidence(self.pending, self.pending.outbox), before)

    def test_settle_refuses_symbolic_engine_lock(self):
        self.unmarked_order()
        engine = self.folder / relay.ENGINE_LOCK
        engine.rename(self.pending.outbox.lock_path)
        engine.symlink_to(self.pending.outbox.lock_path)
        before = self.files()
        guard_against_self_lock(self)
        with self.assertRaises(relay.ResolveRefused) as caught:
            self.settle()
        self.assertIn(str(engine), str(caught.exception))
        self.assertEqual(self.files(), before)

    def test_settle_refuses_held_lock_renamed_to_outbox_lock_before_waiting(self):
        flock = relay.fcntl.flock
        for held in (self.folder / relay.ENGINE_LOCK, Path(self.pending.lock_path)):
            with self.subTest(held=held):
                self.unmarked_order()
                moved = []

                def move_after_engine_lock(fd, flags):
                    self.assertTrue(flags & relay.fcntl.LOCK_NB, "would block on a lock already held")
                    flock(fd, flags)
                    if flags & relay.fcntl.LOCK_SH:
                        held.replace(self.pending.outbox.lock_path)
                        moved.append(self.files())

                with mock.patch.object(relay.fcntl, "flock", move_after_engine_lock):
                    with self.assertRaises(relay.ResolveRefused) as caught:
                        self.settle()
                self.assertIn(self.pending.outbox.lock_path, str(caught.exception))
                self.assertEqual(self.files(), moved[0])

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
