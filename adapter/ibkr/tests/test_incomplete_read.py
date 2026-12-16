"""The incomplete-read episode record: the adapter's hand-off to the reporter, which pages from it.

Rule: ADR 0019 ("Alerting": the reporter delivers every alert) and ADR 0025,
amended 2026-12-14 (an incomplete read waits when no order is due; one page
at 60 minutes, at once for a waiting delivery; a page is accepted once the
alert path has it). The record written whole is that acceptance. Synthetic
clocks and IDs only.
"""
import json
import os
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest import mock

ibkr_dir = Path(__file__).resolve().parent.parent
if str(ibkr_dir) not in sys.path:
    sys.path.insert(0, str(ibkr_dir))

from incomplete_read import EpisodeInvalid, IncompleteReadWait, read_episode  # noqa: E402

START = datetime(2026, 10, 16, 14, 0, tzinfo=timezone.utc)


class Clock:
    def __init__(self):
        self.wall = START
        self.mono = 100.0

    def now(self):
        return self.wall

    def monotonic(self):
        return self.mono

    def advance(self, seconds):
        self.wall += timedelta(seconds=seconds)
        self.mono += seconds


class EpisodeRecordTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = os.path.join(self.dir.name, "pending.json.incomplete-read")
        self.clock = Clock()

    def wait(self):
        return IncompleteReadWait(self.path, self.clock.now, self.clock.monotonic)

    def test_the_first_incomplete_read_writes_the_versioned_record(self):
        self.wait().incomplete("positions unread", ["ibkr:wait:1"])
        record = json.loads(Path(self.path).read_text())
        self.assertEqual(record, {
            "version": 1,
            "started": "2026-10-16T14:00:00Z",
            "start_known": True,
            "attempts": 1,
            "last_read": "2026-10-16T14:00:00Z",
            "reason": "positions unread",
            "deliveries_waiting": ["ibkr:wait:1"],
            "order_due": "",
        })
        self.assertEqual(read_episode(self.path), record)
        self.assertFalse(os.path.exists(self.path + ".tmp"), "written whole, then put in place")

    def test_later_reads_count_attempts_and_keep_the_start(self):
        wait = self.wait()
        wait.incomplete("positions unread")
        self.clock.advance(60)
        wait.incomplete("cash unread", ["ibkr:wait:2"])
        record = read_episode(self.path)
        self.assertEqual(record["started"], "2026-10-16T14:00:00Z")
        self.assertEqual(record["attempts"], 2)
        self.assertEqual(record["last_read"], "2026-10-16T14:01:00Z")
        self.assertEqual(record["reason"], "cash unread")
        self.assertEqual(record["deliveries_waiting"], ["ibkr:wait:2"])

    def test_a_restart_mid_episode_keeps_the_start_and_the_count(self):
        self.wait().incomplete("positions unread")
        self.clock.advance(3000)
        self.clock.mono = 5.0  # a new process: its measured clock starts afresh
        restarted = self.wait()
        restarted.incomplete("positions unread")
        record = read_episode(self.path)
        self.assertEqual(record["started"], "2026-10-16T14:00:00Z", "the 60-minute clock is not reset")
        self.assertTrue(record["start_known"])
        self.assertEqual(record["attempts"], 2, "counted once per read, not again for the restart")
        self.assertEqual(restarted.remaining(), 300.0, "the back-off goes on from the second read")

    def test_an_unreadable_record_is_an_episode_whose_start_is_unknown(self):
        Path(self.path).write_text("{part")
        self.wait().incomplete("positions unread")
        record = read_episode(self.path)
        self.assertFalse(record["start_known"], "the reporter pages at once: the 60 minutes may have passed")
        self.assertEqual(record["attempts"], 1)

    def test_an_order_due_read_is_recorded_without_a_back_off(self):
        wait = self.wait()
        wait.record("cash unread", [], "an input awaits the engine's reply")
        self.assertEqual(read_episode(self.path)["order_due"], "an input awaits the engine's reply")
        self.assertFalse(wait.waiting(), "the three-tries rule keeps its own pace")

    def test_a_complete_read_and_a_stop_clear_the_record(self):
        wait = self.wait()
        wait.incomplete("positions unread")
        wait.complete()
        self.assertFalse(os.path.exists(self.path))
        wait.incomplete("positions unread")
        wait.stopped()
        self.assertFalse(os.path.exists(self.path))
        self.wait().incomplete("positions unread")
        self.assertEqual(read_episode(self.path)["attempts"], 1, "a cleared episode never resumes")

    def test_a_delivery_that_starts_waiting_during_the_back_off_is_written_at_once(self):
        wait = self.wait()
        wait.incomplete("positions unread", [])
        self.clock.advance(10)
        wait.tick(["stream file boost-2026-10-16.jsonl"])
        record = read_episode(self.path)
        self.assertEqual(record["deliveries_waiting"], ["stream file boost-2026-10-16.jsonl"])
        self.assertEqual(record["attempts"], 1, "no read is counted")
        self.assertTrue(wait.waiting(), "the back-off runs on")

    def test_measured_time_past_60_minutes_marks_the_start_unknown_when_the_wall_clock_stepped_back(self):
        wait = self.wait()
        wait.incomplete("positions unread", [])
        self.clock.advance(50 * 60)
        self.clock.wall -= timedelta(minutes=30)  # the wall clock steps back 30 minutes
        wait.tick([])
        self.assertTrue(read_episode(self.path)["start_known"], "measured 50 minutes: not yet")
        self.clock.advance(10 * 60)
        wait.tick([])
        self.assertFalse(read_episode(self.path)["start_known"], "measured 60 minutes: page at once")

    def test_a_wall_clock_before_the_latest_read_marks_the_start_unknown_and_keeps_last_read(self):
        wait = self.wait()
        wait.incomplete("positions unread", [])
        self.clock.advance(120)
        self.clock.wall -= timedelta(minutes=10)
        wait.record("positions unread", [], "")
        record = read_episode(self.path)
        self.assertFalse(record["start_known"])
        self.assertEqual(record["last_read"], "2026-10-16T14:00:00Z", "never before the start or an earlier read")

    def test_a_wall_clock_back_between_reads_but_after_the_start_marks_the_start_unknown(self):
        wait = self.wait()
        wait.incomplete("positions unread", [])
        self.clock.advance(21 * 60)
        wait.record("positions unread", [], "")
        self.clock.advance(60)
        self.clock.wall -= timedelta(minutes=6)  # after the start, before the latest read
        record = wait.record("positions unread", [], "")
        self.assertFalse(record["start_known"])
        self.assertEqual(record["last_read"], "2026-10-16T14:21:00Z", "last_read never goes back")

    # -- an episode a reading after the close began (incomplete_read, AFTER_CLOSE) --
    def test_a_reconcile_never_ends_an_episode_a_reading_after_the_close_began(self):
        self.wait().cut_off("at 2026-10-16T20:00:00Z was cut off: IBKR did not finish its positions")
        before = read_episode(self.path)
        restarted = self.wait()
        restarted.reconciled()
        self.assertEqual(read_episode(self.path), before)
        restarted.complete()
        self.assertFalse(os.path.exists(self.path))

    def test_a_reconcile_ends_an_episode_a_reconnect_read_began(self):
        wait = self.wait()
        wait.incomplete("positions unread")
        wait.reconciled()
        self.assertFalse(os.path.exists(self.path))

    def test_a_reconnect_read_in_such_an_episode_backs_off_from_one_minute_and_keeps_its_reason(self):
        wait = self.wait()
        for _ in range(9):
            wait.cut_off("at C was cut off")
            self.assertFalse(wait.waiting(), "a cut-off postpones nothing")
        for seconds in (60.0, 300.0):
            wait.incomplete("cash unread", ["ibkr:wait:1"])
            self.assertEqual(wait.remaining(), seconds)
        self.assertEqual(read_episode(self.path)["reason"],
                         "the reading after the close at C was cut off; since then, at a start or reconnect: "
                         "cash unread", "joined once, however many reads")
        self.assertEqual(read_episode(self.path)["attempts"], 11)
        wait.reconciled()
        self.assertFalse(wait.waiting())
        wait.incomplete("cash unread")
        self.assertEqual(wait.remaining(), 60.0)
        restarted = self.wait()
        restarted.incomplete("cash unread")
        self.assertEqual(restarted.remaining(), 60.0)

    def test_a_wait_is_named_once_and_replaced_by_the_next_thing_that_happens(self):
        wait = self.wait()
        wait.cut_off("at C was cut off")
        wait.no_reading("the batch is held")
        cut = "the reading after the close at C was cut off"
        self.assertEqual(read_episode(self.path)["reason"], cut + "; no reading is taken now: the batch is held")
        with mock.patch("incomplete_read._write_whole", side_effect=AssertionError("written again")):
            wait.no_reading("the batch is held")
        wait.incomplete("cash unread")
        joined = cut + "; since then, at a start or reconnect: cash unread"
        self.assertEqual(read_episode(self.path)["reason"], joined)
        wait.reconciled()
        wait.no_reading("an execution awaits its commission")
        self.assertEqual(read_episode(self.path)["reason"],
                         cut + "; no reading is taken now: an execution awaits its commission")
        self.assertEqual(read_episode(self.path)["attempts"], 2, "no wait is counted")

    def test_a_wait_leaves_every_other_record_alone(self):
        self.wait().no_reading("the batch is held")
        self.assertFalse(os.path.exists(self.path), "no episode, so nothing to page for")
        Path(self.path).write_text("{part")
        self.wait().no_reading("the batch is held")
        self.assertEqual(Path(self.path).read_text(), "{part", "the reporter says it cannot be read")
        os.remove(self.path)
        wait = self.wait()
        wait.incomplete("cash unread")
        wait.no_reading("the batch is held")
        self.assertEqual(read_episode(self.path)["reason"], "cash unread")

    def test_a_reconciliation_cut_off_postpones_nothing_and_leaves_the_back_off_as_it_was(self):
        wait = self.wait()
        for _ in range(5):
            wait.owed_cut_off("IBKR did not finish its positions", ["ibkr:wait:1"])
            self.assertFalse(wait.waiting())
        self.assertEqual(read_episode(self.path)["attempts"], 5)
        self.assertEqual(read_episode(self.path)["deliveries_waiting"], ["ibkr:wait:1"])
        wait.incomplete("cash unread")
        self.assertEqual(wait.remaining(), 60.0)
        wait.owed_cut_off("IBKR did not finish its positions", [])
        wait.incomplete("cash unread")
        self.assertEqual(wait.remaining(), 300.0)
        wait.reconciled()
        self.assertFalse(os.path.exists(self.path))

    def test_a_restart_never_counts_a_reconciliation_cut_off_in_the_back_off(self):
        # Before the restart: cut-offs alone, then cut-offs and a read left unread since.
        owed = "the reconciliation owed after the start or reconnect was cut off: IBKR did not finish its positions"
        for unread_since in (0, 1):
            with self.subTest(unread_since=unread_since):
                wait = self.wait()
                for _ in range(20):
                    wait.owed_cut_off("IBKR did not finish its positions")
                for _ in range(unread_since):
                    wait.incomplete("cash unread")
                before = read_episode(self.path)
                restarted = self.wait()
                restarted.incomplete("cash unread")
                self.assertEqual(restarted.remaining(), 60.0)
                after = read_episode(self.path)
                self.assertEqual((after["started"], after["attempts"]), (before["started"], before["attempts"] + 1))
                self.assertEqual(after["reason"], owed + "; since then, at a start or reconnect: cash unread")
                restarted.owed_cut_off("IBKR did not finish its positions")
                self.assertEqual(read_episode(self.path)["reason"], owed, "the latest read is a cut-off again")
                restarted.reconciled()
                self.assertFalse(os.path.exists(self.path))

    # -- a delivery behind a reconciliation owed, named from the second cut-off in a row
    # (ADR 0025, clarification of 2026-12-15) --
    UNENDED = "IBKR did not finish its positions"
    BEHIND = ["stream file synthetic"]

    def named(self):
        return read_episode(self.path)["deliveries_waiting"]

    def test_a_delivery_is_named_from_the_second_cut_off_in_a_row(self):
        wait = self.wait()
        wait.owed_cut_off(self.UNENDED, self.BEHIND)
        first = read_episode(self.path)
        self.assertEqual(first["deliveries_waiting"], [], "one brief cut-off pages nobody at once")
        self.assertEqual((first["attempts"], first["started"], first["start_known"]),
                         (1, "2026-10-16T14:00:00Z", True), "the 60 minutes run from the first cut-off")
        for attempts in (2, 3):
            self.clock.advance(60)
            wait.owed_cut_off(self.UNENDED, self.BEHIND)
            self.assertEqual(self.named(), self.BEHIND)
            record = read_episode(self.path)
            self.assertEqual((record["attempts"], record["started"]), (attempts, first["started"]))

    def test_a_good_reading_between_starts_the_count_again(self):
        for after_close in (False, True):  # a good reconciliation leaves an after-close episode open
            with self.subTest(after_close=after_close):
                wait = self.wait()
                if after_close:
                    wait.cut_off("at C was cut off")
                for _ in range(2):
                    wait.owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), self.BEHIND)
                wait.reconciled()
                wait.owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), [])
                wait.owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), self.BEHIND)

    def test_a_restart_goes_on_with_the_count_from_the_record(self):
        for after_close in (False, True):
            with self.subTest(after_close=after_close):
                wait = self.wait()
                if after_close:
                    wait.cut_off("at C was cut off")
                wait.owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), [])
                self.wait().owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), self.BEHIND, "the cut-off before the restart is the first in the row")
                restarted = self.wait()
                restarted.reconciled()
                restarted.owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), [], "a good reading since the restart")
                wait.complete()

    def test_after_a_restart_only_a_record_that_shows_no_unfinished_reconnect_read_withholds_the_names(self):
        self.wait().cut_off("at C was cut off")
        self.wait().owed_cut_off(self.UNENDED, self.BEHIND)
        self.assertEqual(self.named(), [], "only the reading after the close was cut off before")
        Path(self.path).write_text("{part")
        self.wait().owed_cut_off(self.UNENDED, self.BEHIND)
        self.assertEqual(self.named(), self.BEHIND, "a record that cannot be read cannot say this is the first")

    def test_a_cut_off_after_a_read_left_unread_keeps_the_delivery_named(self):
        # Clarification 3 names it at once behind the unread read; the
        # reporter may not have read the record yet, so no cut-off takes it out.
        for restart in (False, True):
            with self.subTest(restart=restart):
                wait = self.wait()
                wait.incomplete("cash unread", self.BEHIND)
                self.assertEqual(self.named(), self.BEHIND)
                wait = self.wait() if restart else wait
                wait.owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), self.BEHIND)
                wait.complete()

    def test_a_read_left_unread_after_a_good_reconciliation_keeps_the_delivery_named_at_the_next_cut_off(self):
        # In one process, so what it remembers decides and not the record.
        for due in ("", "an order is working at IBKR"):
            with self.subTest(due=due):
                wait = self.wait()
                wait.cut_off("at C was cut off")
                wait.reconciled()
                if due:
                    wait.record("cash unread", self.BEHIND, due)
                else:
                    wait.incomplete("cash unread", self.BEHIND)
                self.assertEqual(self.named(), self.BEHIND)
                wait.owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), self.BEHIND)
                wait.complete()

    def test_a_reading_after_the_close_cut_off_names_no_delivery_however_often(self):
        wait = self.wait()
        for _ in range(3):
            wait.cut_off("at C was cut off")
            self.assertEqual(self.named(), [])

    CUT = "the reading after the close at C was cut off"
    HELD = CUT + "; no reading is taken now: the batch is held"

    def refused(self):
        return mock.patch("flex.os.replace", side_effect=OSError(28, "no space"))

    def test_a_refused_wait_is_tried_again_at_each_step_and_said_once(self):
        for restarted in (False, True):
            with self.subTest(restarted=restarted):
                wait = self.wait()
                wait.cut_off("at C was cut off")
                before = Path(self.path).read_bytes()
                if restarted:
                    wait = self.wait()
                with self.refused() as replace, self.assertLogs("ibkr", "WARNING") as logs:
                    for _ in range(3):
                        wait.no_reading("the batch is held")
                    self.assertEqual(replace.call_count, 3, "every step tries again")
                    self.assertEqual(len(logs.output), 1, logs.output)
                    for _ in range(2):
                        wait.no_reading("an execution awaits its commission")
                        wait.no_reading("the batch is held")
                self.assertEqual(len(logs.output), 2, "once for each wait")
                self.assertEqual(Path(self.path).read_bytes(), before)
                wait.no_reading("the batch is held")
                self.assertEqual(read_episode(self.path), dict(json.loads(before), reason=self.HELD))
                with self.refused(), self.assertLogs("ibkr", "ERROR"):
                    wait.no_reading("an execution awaits its commission")  # said again after a write that worked
                wait.complete()

    def test_a_clock_step_back_found_at_a_refused_wait_is_remembered_by_this_run(self):
        # ADR 0025, amended 2026-12-14, clarification 4: the page comes at
        # once, even if the wall clock is right again before the disk is.
        def same_wait(wait):
            wait.no_reading("the batch is held")

        def cut_off(wait):
            wait.cut_off("at C was cut off")

        def reconnect(wait):
            wait.record("cash unread", [], "")

        def earlier_wait(wait):
            wait.no_reading("the first wait")

        def tick(wait):
            wait.tick([])
        for then in (same_wait, cut_off, reconnect, earlier_wait, tick):
            with self.subTest(then=then.__name__):
                wait = self.wait()
                wait.cut_off("at C was cut off")
                wait.no_reading("the first wait")
                self.clock.advance(60)
                self.clock.wall -= timedelta(hours=2)
                with self.refused(), self.assertLogs("ibkr", "WARNING") as logs:
                    for _ in range(3):
                        wait.no_reading("the batch is held")
                self.assertEqual(len(logs.output), 2, "the step back and the refusal, each said once")
                self.assertIn("mark its start unknown, so until a write works the page may be late by the wall "
                              "clock's step back", logs.output[1])
                self.assertTrue(read_episode(self.path)["start_known"], "setup: the disk refused the mark")
                self.clock.wall += timedelta(hours=2)
                then(wait)
                self.assertFalse(read_episode(self.path)["start_known"])
                wait.complete()
                wait.cut_off("at D was cut off")
                self.assertTrue(read_episode(self.path)["start_known"], "a new episode has a start of its own")
                wait.complete()

    # -- a named wait judges the wall clock at every step (ADR 0025, amended
    # 2026-12-14, clarification 4: a step back never delays the page) --
    def named_wait(self):
        wait = self.wait()
        wait.cut_off("at C was cut off")
        wait.no_reading("the batch is held")
        self.assertEqual(read_episode(self.path)["reason"], self.HELD)
        return wait

    def test_a_clock_step_back_during_a_named_wait_marks_the_start_unknown_at_60_measured_minutes(self):
        wait = self.named_wait()
        self.clock.advance(50 * 60)
        self.clock.wall -= timedelta(minutes=30)  # still after the latest read, so only the measured time shows it
        wait.no_reading("the batch is held")
        self.assertTrue(read_episode(self.path)["start_known"], "measured 50 minutes: not yet")
        self.clock.advance(12 * 60)
        before = read_episode(self.path)
        with self.assertLogs("ibkr", "WARNING") as logs:
            wait.no_reading("the batch is held")
        self.assertEqual(read_episode(self.path), dict(before, start_known=False), "measured 62 minutes: page at once")
        self.assertEqual(len(logs.output), 1, logs.output)

    def test_a_clock_before_the_latest_read_during_a_named_wait_marks_the_start_unknown_at_once(self):
        wait = self.named_wait()
        self.clock.advance(5 * 60)
        self.clock.wall -= timedelta(minutes=30)
        before = read_episode(self.path)
        wait.no_reading("the batch is held")
        self.assertEqual(read_episode(self.path), dict(before, start_known=False))

    def test_a_restart_during_a_named_wait_judges_the_clock_from_the_time_already_waited(self):
        for minutes_back, marked_at_once in ((30, False), (90, True)):
            with self.subTest(minutes_back=minutes_back):
                self.named_wait()
                self.clock.advance(40 * 60)
                wait = self.wait()
                wait.no_reading("the batch is held")  # the name is on disk already: nothing to write
                self.assertTrue(read_episode(self.path)["start_known"])
                self.clock.wall -= timedelta(minutes=minutes_back)
                wait.no_reading("the batch is held")
                self.assertEqual(read_episode(self.path)["start_known"], not marked_at_once)
                self.clock.advance(20 * 60)
                wait.no_reading("the batch is held")
                self.assertFalse(read_episode(self.path)["start_known"], "40 minutes before the restart and 20 since")
                self.assertEqual(read_episode(self.path)["attempts"], 1)
                wait.complete()

    def test_a_named_wait_writes_nothing_while_the_clock_is_right_nor_once_marked(self):
        for restarted in (False, True):
            with self.subTest(restarted=restarted):
                self.clock = Clock()  # the last subtest left its clock back, which would mark this one's start
                wait = self.named_wait()
                if restarted:
                    wait = self.wait()
                with mock.patch("incomplete_read._write_whole", side_effect=AssertionError("written again")):
                    for _ in range(90):
                        self.clock.advance(60)
                        wait.no_reading("the batch is held")
                self.clock.wall -= timedelta(hours=3)
                wait.no_reading("the batch is held")
                self.assertFalse(read_episode(self.path)["start_known"])
                with mock.patch("incomplete_read._write_whole", side_effect=AssertionError("written again")):
                    for _ in range(90):
                        self.clock.advance(60)
                        wait.no_reading("the batch is held")
                    self.wait().no_reading("the batch is held")
                wait.complete()

    def test_the_clock_judged_marks_any_open_episode_and_a_refused_mark_is_said_once_and_tried_again(self):
        for after_close in (True, False):
            with self.subTest(after_close=after_close):
                self.clock = Clock()
                wait = self.wait()
                if after_close:
                    wait.cut_off("at C was cut off")
                else:
                    wait.incomplete("positions unread")
                before = read_episode(self.path)
                self.clock.advance(40 * 60)
                self.clock.wall -= timedelta(minutes=30)
                wait.judge_clock()
                self.assertEqual(read_episode(self.path), before, "measured 40 minutes: not yet")
                self.clock.advance(20 * 60)
                with self.refused() as replace, self.assertLogs("ibkr", "WARNING") as logs:
                    for _ in range(3):
                        wait.judge_clock()
                self.assertEqual(replace.call_count, 3, "every step tries again")
                self.assertEqual(len(logs.output), 2, "the step back and the refusal, each said once")
                self.assertEqual(read_episode(self.path), before)
                wait.judge_clock()
                self.assertEqual(read_episode(self.path), dict(before, start_known=False))
                wait.complete()

    def test_the_clock_judged_with_no_record_or_an_unreadable_one_writes_nothing(self):
        wait = self.wait()
        wait.judge_clock()
        self.assertFalse(os.path.exists(self.path))
        Path(self.path).write_text("{part")
        with self.assertNoLogs("ibkr", "INFO"):
            wait.judge_clock()
        self.assertEqual(Path(self.path).read_text(), "{part")

    def test_a_record_that_is_not_utf_8_is_unreadable_and_fails_closed(self):
        raw = b'{"version": 1, "reason": "\xff"}'
        Path(self.path).write_bytes(raw)
        with self.assertRaises(EpisodeInvalid):
            read_episode(self.path)
        wait = self.wait()
        self.assertFalse(wait.judge_clock(), "no step, start or wait to connect stops for it")
        wait.no_reading("the batch is held")
        wait.reconciled()
        self.assertEqual(Path(self.path).read_bytes(), raw, "kept: the reporter says it cannot be read")
        wait.cut_off("at C was cut off")
        self.assertFalse(read_episode(self.path)["start_known"], "the reporter pages at once")

    def test_a_finished_episode_whose_record_stays_is_neither_marked_nor_named_until_the_next_one(self):
        for end in ("finished", "stopped"):
            with self.subTest(end=end):
                self.clock = Clock()
                wait = self.wait()
                wait.cut_off("at C was cut off")
                before = read_episode(self.path)
                with mock.patch("incomplete_read.os.remove", side_effect=PermissionError(13, "denied")), \
                        self.assertLogs("ibkr", "ERROR") as logs:
                    getattr(wait, end)()
                self.assertIn("could not be removed", logs.output[0])
                self.clock.wall -= timedelta(minutes=5)
                self.assertFalse(wait.judge_clock(), "no episode is open")
                wait.no_reading("the batch is held")
                self.assertEqual(read_episode(self.path), before, "a step back brings no page forward")
                wait.cut_off("at D was cut off")
                self.assertTrue(wait.judge_clock(), "an episode is open again")
                self.clock.wall -= timedelta(minutes=5)
                wait.judge_clock()
                self.assertFalse(read_episode(self.path)["start_known"], "and its clock is judged as ever")
                wait.complete()

    def left_over(self, end, reads=1):
        """A wait whose episode of reads cut-offs, begun at START, ended (end) with its record not removed."""
        wait = self.wait()
        for _ in range(reads):
            wait.cut_off("at C was cut off")
        with mock.patch("incomplete_read.os.remove", side_effect=PermissionError(13, "denied")), \
                self.assertLogs("ibkr", "ERROR"):
            getattr(wait, end)()
        self.clock.advance(24 * 3600)
        return wait

    def test_a_new_episode_never_takes_the_start_of_a_finished_one_whose_record_stays(self):
        # The reporter pages once per start, so a start it has paged would page nobody again.
        for end in ("finished", "stopped"):
            for read in ("cut_off", "incomplete"):
                with self.subTest(end=end, read=read):
                    self.clock = Clock()
                    wait = self.left_over(end)
                    getattr(wait, read)("at D was cut off")
                    record = read_episode(self.path)
                    self.assertEqual((record["started"], record["attempts"], record["start_known"]),
                                     ("2026-10-17T14:00:00Z", 1, True))
                    self.assertNotIn("at C", record["reason"])
                    wait.complete()

    def test_a_reconciliation_cut_off_after_a_record_that_stays_starts_an_episode_of_its_own(self):
        for begun_by in ("cut_off", "owed_cut_off"):
            with self.subTest(begun_by=begun_by):
                self.clock = Clock()
                wait = self.wait()
                for _ in range(3):
                    getattr(wait, begun_by)(self.UNENDED)
                before = read_episode(self.path)
                with mock.patch("incomplete_read.os.remove", side_effect=PermissionError(13, "denied")), \
                        self.assertLogs("ibkr", "ERROR"):
                    wait.stopped()
                self.clock.wall -= timedelta(minutes=5)
                self.assertFalse(wait.judge_clock(), "no episode is open")
                self.assertEqual(read_episode(self.path), before, "a step back marks no finished episode")
                self.clock.advance(24 * 3600)
                wait.owed_cut_off(self.UNENDED, self.BEHIND)
                record = read_episode(self.path)
                self.assertEqual((record["started"], record["attempts"], record["start_known"]),
                                 ("2026-10-17T13:55:00Z", 1, True))
                self.assertTrue(record["reason"].startswith("the reconciliation owed"))
                self.assertEqual(self.named(), [], "the first of its own row")
                wait.owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), self.BEHIND)
                wait.reconciled()
                self.assertFalse(os.path.exists(self.path))

    def test_a_new_episode_after_a_record_that_stays_keeps_its_own_start_through_a_refused_write(self):
        for end in ("finished", "stopped"):
            with self.subTest(end=end):
                self.clock = Clock()
                wait = self.left_over(end)
                with self.refused(), self.assertRaises(OSError):
                    wait.cut_off("at D was cut off")
                self.assertEqual(read_episode(self.path)["started"], "2026-10-16T14:00:00Z", "setup: not written")
                self.clock.advance(60)
                wait.cut_off("at D was cut off")
                self.assertEqual(read_episode(self.path)["started"], "2026-10-17T14:00:00Z")
                wait.complete()

    def stuck(self):
        return mock.patch("incomplete_read.os.remove", side_effect=PermissionError(13, "denied"))

    def test_a_reconcile_after_a_record_that_stays_leaves_the_next_back_off_whole(self):
        wait = self.left_over("finished", reads=6)
        with self.stuck(), self.assertLogs("ibkr", "ERROR"):
            wait.reconciled()
        for pause in (60, 300):
            wait.incomplete("positions unread")
            self.assertEqual(wait.remaining(), pause)

    def test_a_record_a_good_reconcile_cannot_remove_stops_nothing_and_is_tried_again(self):
        # ADR 0025, "How it is built": a removal that fails is logged and decides nothing else.
        for reads_after_close in (True, False):
            with self.subTest(reads_after_close=reads_after_close):
                self.clock = Clock()
                wait = IncompleteReadWait(self.path, self.clock.now, self.clock.monotonic, reads_after_close)
                wait.incomplete("positions unread")
                with self.stuck(), self.assertLogs("ibkr", "ERROR") as logs:
                    wait.reconciled()
                self.assertIn("could not be removed", logs.output[0])
                self.assertIsNotNone(read_episode(self.path), "setup: the record stays")
                wait.reconciled()
                self.assertIsNone(read_episode(self.path))

    def test_a_removal_tried_again_does_not_say_again_that_the_episode_closed(self):
        wait = self.left_over("finished")
        with self.stuck(), self.assertLogs("ibkr", "INFO") as logs:
            wait.reconciled()
        self.assertEqual([line for line in logs.output if "the episode is closed" in line], [])
        self.assertIn("could not be removed", logs.output[0])

    def test_a_good_reconcile_removes_the_record_of_a_finished_episode_that_stayed(self):
        for end in ("finished", "stopped"):
            with self.subTest(end=end):
                self.clock = Clock()
                self.left_over(end).reconciled()
                self.assertFalse(os.path.exists(self.path))
                restarted = self.wait()
                restarted.cut_off("at D was cut off")
                self.assertEqual(read_episode(self.path)["started"], "2026-10-17T14:00:00Z",
                                 "a restart has no finished episode to resume, so the reporter pages again")
                restarted.complete()

    def test_a_removal_that_fails_again_stops_nothing_and_is_tried_at_the_next_good_reconcile(self):
        wait = self.left_over("finished")
        with self.stuck() as remove, self.assertLogs("ibkr", "ERROR") as logs:
            wait.reconciled()
            wait.reconciled()
        self.assertEqual(remove.call_count, 2)
        self.assertIn("could not be removed", logs.output[0])
        self.assertTrue(os.path.exists(self.path), "setup: the record is still there")
        wait.reconciled()
        self.assertFalse(os.path.exists(self.path))

    def test_a_good_reconcile_keeps_the_episode_begun_after_a_record_that_stayed(self):
        wait = self.left_over("finished")
        wait.cut_off("at D was cut off")
        wait.reconciled()
        self.assertEqual(read_episode(self.path)["started"], "2026-10-17T14:00:00Z", "it is open: its 60 minutes run on")

    def test_after_a_restart_only_a_finished_reading_shows_the_episode_is_over(self):
        # On disk an open episode and a finished one whose record stayed are the same, so a start keeps both.
        self.left_over("finished")
        before = read_episode(self.path)
        restarted = self.wait()
        restarted.reconciled()
        self.assertEqual(read_episode(self.path), before, "it may be open: its 60 minutes are never restarted")
        with self.stuck(), self.assertLogs("ibkr", "ERROR"):
            restarted.finished()
        restarted.reconciled()
        self.assertFalse(os.path.exists(self.path), "this run knows it is over, so its good reconcile tries again")

    def test_a_recorded_reconciliation_whose_record_stays_stops_nothing_and_is_tried_again(self):
        # ADR 0025, "How it is built": the two kinds of episode share one record, and a removal that fails is
        # logged and decides nothing else, whichever kind the record is of.
        for reads_after_close in (True, False):
            with self.subTest(reads_after_close=reads_after_close):
                self.clock = Clock()
                wait = IncompleteReadWait(self.path, self.clock.now, self.clock.monotonic, reads_after_close)
                for _ in range(2):
                    wait.owed_cut_off(self.UNENDED, self.BEHIND)
                with self.stuck(), self.assertLogs("ibkr", "ERROR") as logs:
                    wait.reconciled()
                self.assertIn("could not be removed", logs.output[0])
                self.assertEqual(self.named(), self.BEHIND, "setup: the record stays")
                wait.reconciled()
                self.assertIsNone(read_episode(self.path))
                wait.owed_cut_off(self.UNENDED, self.BEHIND)
                self.assertEqual(self.named(), [], "the first of a new row")
                wait.complete()

    def test_a_record_that_stays_never_joins_an_episode_of_the_other_kind(self):
        # Each way round: the new episode has its own start, count and row, and ends only as its own kind does.
        for first, then in (("cut_off", "owed_cut_off"), ("owed_cut_off", "cut_off")):
            with self.subTest(first=first, then=then):
                self.clock = Clock()
                wait = self.wait()
                for _ in range(3):
                    getattr(wait, first)(self.UNENDED)
                with self.stuck(), self.assertLogs("ibkr", "ERROR"):
                    (wait.finished if first == "cut_off" else wait.reconciled)()
                    wait.reconciled()
                self.clock.advance(24 * 3600)
                getattr(wait, then)(self.UNENDED)
                record = read_episode(self.path)
                self.assertEqual((record["started"], record["attempts"]), ("2026-10-17T14:00:00Z", 1))
                self.assertNotIn("; since then", record["reason"])
                wait.reconciled()
                if then == "owed_cut_off":
                    self.assertIsNone(read_episode(self.path), "a recorded reconciliation ends its own kind")
                else:
                    self.assertEqual(read_episode(self.path), record, "only a finished reading after the close ends it")
                    wait.owed_cut_off(self.UNENDED, self.BEHIND)
                    self.assertEqual(self.named(), [], "the first of its own row")
                    self.assertEqual(read_episode(self.path)["started"], record["started"])
                    wait.finished()
                    self.assertIsNone(read_episode(self.path))

    def test_the_clock_judged_after_a_restart_leaves_the_back_off_as_it_was(self):
        for step_back in (False, True):
            with self.subTest(step_back=step_back):
                self.clock = Clock()
                wait = self.wait()
                for _ in range(3):
                    wait.cut_off("at C was cut off")
                wait = self.wait()
                if step_back:
                    self.clock.wall -= timedelta(minutes=5)
                wait.judge_clock()
                self.assertEqual(read_episode(self.path)["start_known"], not step_back)
                wait.incomplete("positions unread")
                self.assertEqual(wait.remaining(), 60, "a resumed after-close episode starts its back-off afresh")
                self.assertEqual(read_episode(self.path)["attempts"], 4)
                wait.complete()

    def test_a_wait_whose_folder_cannot_be_synced_leaves_a_whole_record_and_says_no_more(self):
        wait = self.wait()
        wait.cut_off("at C was cut off")
        before = read_episode(self.path)
        with mock.patch("flex._sync_directory", side_effect=OSError(5, "input/output error")), \
                self.assertLogs("ibkr", "ERROR") as logs:
            for _ in range(2):
                wait.no_reading("the batch is held")
        self.assertEqual(read_episode(self.path), dict(before, reason=self.HELD), "the rename came first")
        self.assertEqual(len(logs.output), 1, logs.output)
        self.assertIn("a whole record stays", logs.output[0])
        self.assertIn("with or without the wait's name", logs.output[0])
        with mock.patch("flex._sync_directory") as sync:
            wait.no_reading("the batch is held")
        self.assertEqual(sync.call_count, 1, "tried again until it is durable")
        self.assertEqual(read_episode(self.path), dict(before, reason=self.HELD))

    def test_a_reconcile_keeps_an_unreadable_record(self):
        Path(self.path).write_text("{part")
        self.wait().reconciled()
        self.assertTrue(os.path.exists(self.path), "it may be an episode a reading after the close began")
        wait = self.wait()
        wait.cut_off("at C was cut off")
        self.assertFalse(read_episode(self.path)["start_known"], "the reporter pages at once")

    def test_the_reader_is_strict(self):
        good = {"version": 1, "started": "2026-10-16T14:00:00Z", "start_known": True, "attempts": 1,
                "last_read": "2026-10-16T14:00:00Z", "reason": "r", "deliveries_waiting": [], "order_due": ""}
        bad = [
            dict(good, version=2),
            dict(good, extra=1),
            {k: v for k, v in good.items() if k != "attempts"},
            dict(good, attempts=0),
            dict(good, attempts=True),
            dict(good, started="2026-10-16T14:00:00"),
            dict(good, last_read="yesterday"),
            dict(good, start_known="yes"),
            dict(good, deliveries_waiting=[1]),
            dict(good, order_due=None),
            dict(good, version=1.0),
            dict(good, started="2026-10-16 14:00:00Z"),
            dict(good, deliveries_waiting=[""]),
            dict(good, last_read="2026-10-16T13:59:59Z"),
            [good],
        ]
        for value in bad:
            Path(self.path).write_text(json.dumps(value))
            with self.subTest(value=value), self.assertRaises(EpisodeInvalid):
                read_episode(self.path)
        Path(self.path).write_text("{part")
        with self.assertRaises(EpisodeInvalid):
            read_episode(self.path)
        os.remove(self.path)
        self.assertIsNone(read_episode(self.path), "no record: no episode")


if __name__ == "__main__":
    unittest.main()
