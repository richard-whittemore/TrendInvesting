"""The saved order-ID high-water mark: durable before an order goes out, never lowered, and refused when unreadable.

docs/manual/ibkr-adapter.md, "The saved order number". IBKR assigns order IDs
per client ID (orders.order_key).
"""
import json
import os
import re
import stat
import subprocess
import sys
import tempfile
import unittest
from datetime import date, datetime, timezone
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

import order_id_mark
from order_id_mark import MARK_SUFFIX, OrderIDMark, OrderIDMarkInvalid, OrderIDNotSaved
from relay import HandoverStalled, HandoverUnconfirmed, resolve
from sender import MAX_ORDER_ID, PaperSender, SendRefused, make_sender
import test_loop
from test_loop import SESSION_CLOSED, released_order
from test_sender import SESSION, limit_request, paper_harness

CLIENT = 7


class MarkTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = str(Path(self.dir.name) / "pending.json") + MARK_SUFFIX

    def mark(self, client_id=CLIENT, owned=True):
        return OrderIDMark(self.path, client_id, lambda: owned)

    def loaded(self):
        mark = self.mark()
        mark.load()
        return mark

    def saved(self):
        with open(self.path, encoding="utf-8") as f:
            return json.load(f)

    def test_a_missing_mark_reads_as_none_saved(self):
        self.assertEqual(self.mark().load(), 0)
        self.assertFalse(os.path.exists(self.path), "reading writes nothing")

    def test_a_reserved_id_is_read_back_by_the_next_start(self):
        self.loaded().reserve(41, "tag-1")
        self.assertEqual(self.saved(), {"version": 1, "client_id": CLIENT, "order_id": 41})
        self.assertEqual(self.mark().load(), 41)

    def test_the_mark_never_goes_down_and_no_id_is_reserved_twice(self):
        mark = self.loaded()
        mark.reserve(41, "tag-1")
        for used in (41, 40, 1):
            with self.subTest(used=used), self.assertRaises(OrderIDNotSaved):
                mark.reserve(used, "tag-2")
        mark.raise_to(12)
        self.assertEqual(self.saved()["order_id"], 41)
        mark.raise_to(50)
        self.assertEqual(self.mark().load(), 50)

    def test_raising_to_no_id_writes_nothing(self):
        self.loaded().raise_to(0)
        self.assertFalse(os.path.exists(self.path))

    def test_a_mark_the_adapter_did_not_write_is_refused_naming_the_file(self):
        good = {"version": 1, "client_id": CLIENT, "order_id": 41}
        texts = ["", "{", "41", "null", "[]", '"41"', "\x00" * 60,
                 '{"version":1,"client_id":7,"order_id":41,"order_id":3}']
        for order_id in ("41", 41.0, 41.5, True, None, -1, 0, MAX_ORDER_ID + 1, [41], float("nan"), float("inf")):
            texts.append(json.dumps(dict(good, order_id=order_id)))
        for version in (0, 2, True, 1.0, "1", None):
            texts.append(json.dumps(dict(good, version=version)))
        for client_id in (True, "7", 7.0, None):
            texts.append(json.dumps(dict(good, client_id=client_id)))
        texts.append(json.dumps(dict(good, extra=1)))
        texts += [json.dumps({k: v for k, v in good.items() if k != missing}) for missing in good]
        for text in texts:
            with self.subTest(text=text):
                Path(self.path).write_text(text, encoding="utf-8")
                with self.assertRaises(OrderIDMarkInvalid) as refused:
                    self.mark().load()
                self.assertIn(self.path, str(refused.exception))
                self.assertEqual(Path(self.path).read_text(encoding="utf-8"), text, "the file is left as it was")

    def test_a_mark_that_cannot_be_read_is_refused_not_taken_as_missing(self):
        Path(self.path).write_bytes(b"\xff\xfe")
        with self.assertRaises(OrderIDMarkInvalid):
            self.mark().load()
        os.remove(self.path)
        os.mkdir(self.path)
        with self.assertRaises(OrderIDMarkInvalid) as refused:
            self.mark().load()
        self.assertIn(self.path, str(refused.exception))

    def test_another_client_ids_mark_is_refused_and_kept(self):
        self.loaded().reserve(41, "tag-1")
        with self.assertRaises(OrderIDMarkInvalid) as refused:
            self.mark(client_id=8).load()
        for named in (self.path, "client ID 7", "client ID 8"):
            self.assertIn(named, str(refused.exception))
        self.assertEqual(self.mark().load(), 41)

    def test_nothing_is_reserved_before_the_mark_is_read_or_without_the_adapters_lock(self):
        with self.assertRaises(OrderIDNotSaved):
            self.mark().reserve(41, "tag-1")
        held = [True]
        closed = OrderIDMark(self.path, CLIENT, lambda: held[0])
        closed.load()
        held[0] = False
        with self.assertRaises(OrderIDNotSaved):
            closed.reserve(41, "tag-1")
        self.assertFalse(os.path.exists(self.path))

    def test_the_mark_is_not_read_without_the_adapters_lock(self):
        self.loaded().reserve(41, "tag-1")
        unlocked = self.mark(owned=False)
        with self.assertRaises(OrderIDMarkInvalid) as refused:
            unlocked.load()
        self.assertIn("exclusive lock", str(refused.exception))

    def test_the_mark_is_synced_then_renamed_then_its_folder_synced(self):
        steps = []
        fsync, replace = os.fsync, os.replace

        def synced(fd):
            steps.append("folder" if stat.S_ISDIR(os.fstat(fd).st_mode) else "file")
            fsync(fd)

        def replaced(a, b):
            steps.append("rename")
            replace(a, b)
        mark = self.loaded()
        with mock.patch("os.fsync", synced), mock.patch("os.replace", replaced):
            mark.reserve(41, "tag-1")
        self.assertEqual(steps, ["file", "rename", "folder"])

    def test_a_failed_write_says_only_what_is_known(self):
        for step in ("os.fsync", "os.replace"):
            with self.subTest(step=step):
                mark = self.loaded()
                with mock.patch(step, side_effect=OSError(28, "No space left on device")):
                    with self.assertRaises(OrderIDNotSaved) as stopped:
                        mark.reserve(60, "tag-1")
                self.assertIsInstance(stopped.exception, HandoverUnconfirmed)
                self.assertIs(stopped.exception.handed_over, False)
                text = str(stopped.exception)
                for said in (self.path, "No space left on device", "tag-1", "nothing was handed to IB Gateway",
                             "may or may not"):
                    self.assertIn(said, text)
                with self.subTest(check="history first"):
                    self.assertLess(text.index("IBKR's order history"), text.index("--resend"))
                    self.assertLess(text.index("orderRef is tag-1"), text.index("--resend"))
                commands = re.findall(r'python3 adapter/ibkr/relay\.py resolve PENDING_FILE tag-1 (\S+) '
                                      r'--reason "[^"]*[^"\s][^"]*"', text)
                self.assertCountEqual(commands, ["--resend", "--not-handed-over", "--sent"])
                self.assertEqual(text.count("relay.py resolve"), len(commands))
                self.assertIn("permission is dated", text)
                self.assertNotIn("\n", text)

    def test_a_journalled_id_that_cannot_be_saved_refuses_the_start(self):
        mark = self.loaded()
        with mock.patch("os.replace", side_effect=OSError(28, "No space left on device")):
            with self.assertRaises(OrderIDMarkInvalid) as refused:
                mark.raise_to(41)
        self.assertIn(self.path, str(refused.exception))


class RepairCommandTests(unittest.TestCase):
    """The manual's two commands that find the highest order ID used, run as printed on the formats they read."""

    def printed(self, holding):
        manual = (Path(__file__).resolve().parents[3] / "docs/manual/ibkr-adapter.md").read_text(encoding="utf-8")
        blocks = [b for b in manual.split("```")[1::2] if holding in b]
        self.assertEqual(len(blocks), 1)
        return blocks[0].split("\n", 1)[1]

    def run_shell(self, command, given=""):
        return subprocess.run(["sh", "-c", command], input=given, capture_output=True, text=True, check=True).stdout

    def engine_command(self, engines, client_id):
        """The engine-log command on the folder engines, each placeholder replaced where it first stands, as a person would."""
        folder = "/var/lib/trend-investing/engines/INSTANCE"
        command = self.printed("sudo -u ti-trader find " + folder).replace("sudo -u ti-trader ", "")
        return command.replace(folder, engines, 1).replace("CLIENT_ID", client_id, 1)

    def engine_log(self, *lines):
        """A folder holding one run's log of lines; its name."""
        engines = tempfile.TemporaryDirectory()
        self.addCleanup(engines.cleanup)
        Path(engines.name, "run-1.log").write_text("".join(line + "\n" for line in lines), encoding="utf-8")
        return engines.name

    def test_each_command_names_each_placeholder_once(self):
        # One left unreplaced could hide numbers behind a line that looks right.
        for holding, named in (("sudo -u ti-trader find", {"INSTANCE": 1, "CLIENT_ID": 1, "UNIT": 0}),
                               ("journalctl -u UNIT", {"INSTANCE": 0, "CLIENT_ID": 0, "UNIT": 1})):
            command = self.printed(holding)
            for placeholder, times in named.items():
                with self.subTest(holding=holding, placeholder=placeholder):
                    self.assertEqual(command.count(placeholder), times)

    def test_the_engine_log_command_reads_every_runs_order_ids(self):
        line = (Path(__file__).resolve().parent / "testdata/engine_log.jsonl").read_text(encoding="utf-8")
        with tempfile.TemporaryDirectory() as engines:
            # A run set aside, its numbers higher and its day earlier; one under another client ID.
            os.mkdir(engines + "/quarantine")
            Path(engines, "run-2.log").write_text(line, encoding="utf-8")
            Path(engines, "quarantine/run-1.log").write_text(
                line.replace("order:11:7", "order:11:120").replace("2026-10-17T", "2026-10-02T")
                + line.replace("order:11:7", "order:12:900"), encoding="utf-8")
            self.assertEqual(self.run_shell(self.engine_command(engines, "11")), "first 2026-10-02T13:30:01Z highest 120\n")

    def test_the_engine_log_command_counts_every_order_id_on_a_line(self):
        # A broker snapshot lists every open order on one line, each under
        # broker_order_id (internal/event BrokerOrder).
        for key in ("order_id", "broker_order_id"):
            orders = ",".join('{{"{}":"order:{}"}}'.format(key, n) for n in ("12:90", "11:700", "12:41"))
            with self.subTest(key=key), tempfile.TemporaryDirectory() as engines:
                # No line end, as a stop can leave a log.
                Path(engines, "run-1.log").write_text(
                    '{"envelope":{"event_time":"2026-12-01T21:00:00Z","payload":{"open_orders":[' + orders + "]}}}",
                    encoding="utf-8")
                Path(engines, "run-2.log").write_text(
                    '{"envelope":{"event_time":"2026-12-02T21:00:00Z","payload":{"open_orders":[' + orders + "]}}}\n",
                    encoding="utf-8")
                self.assertEqual(self.run_shell(self.engine_command(engines, "12")),
                                 "first 2026-12-01T21:00:00Z highest 90\n")

    def test_the_engine_log_command_takes_neither_day_nor_number_from_another_client_id(self):
        line = '{{"event_time":"2026-12-0{}T14:30:00Z","payload":{{"order_id":"order:{}"}}}}'
        others = [line.format(1, n) for n in ("112:900", "12:800", "1:700", "211:600")]
        own = [line.format(3, "11:5"), line.format(2, "11:4")]
        self.assertEqual(self.run_shell(self.engine_command(self.engine_log(*others, *own), "11")),
                         "first 2026-12-02T14:30:00Z highest 5\n")
        # No order ID of this client: no day either, so the line cannot pass for a result.
        self.assertEqual(self.run_shell(self.engine_command(self.engine_log(*others), "11")), "first  highest \n")

    def test_the_engine_log_command_counts_an_order_id_on_a_line_with_no_event_time(self):
        timeless = '{"payload":{"order_id":"order:11:90"}}'
        timed = '{"event_time":"2026-12-02T14:30:00Z","payload":{"order_id":"order:11:4"}}'
        self.assertEqual(self.run_shell(self.engine_command(self.engine_log(timeless, timed), "11")),
                         "first 2026-12-02T14:30:00Z highest 90\n")
        # An empty first, which the manual's step does not accept.
        self.assertEqual(self.run_shell(self.engine_command(self.engine_log(timeless), "11")), "first  highest 90\n")

    def test_the_adapter_log_command_reads_every_send(self):
        command = self.printed("journalctl -u UNIT").replace("sudo journalctl -u UNIT -o cat --no-pager", "cat")
        log = "2026-11-30 09:31:02,118 ibkr sent client_order_id=tw-{} client_id=11 order_id={}\n"
        given = log.format("a", 120) + "2026-12-01 09:31:02,118 ibkr reconciled\n" + log.format("b", 9)
        self.assertEqual(self.run_shell(command, given), "first 2026-11-30 highest 120\n")


class SenderMarkTests(unittest.TestCase):
    def test_the_id_is_reserved_before_the_order_is_placed(self):
        h = paper_harness()
        seen = []
        sender = PaperSender(h.conn, [].append, today=lambda: SESSION,
                             reserve=lambda order_id, cid: seen.append((order_id, cid, len(h.fake.placed))))
        sender.send(limit_request())
        self.assertEqual(seen, [(7, "tag-1", 0)])
        self.assertEqual([p[0] for p in h.fake.placed], [7])

    def test_an_id_that_could_not_be_reserved_is_never_placed_nor_used_again(self):
        h = paper_harness()
        journal = []

        def refuse(order_id, cid):
            raise OrderIDNotSaved(cid, order_id, "pending.json.order-id", "disk full")
        with self.assertRaises(OrderIDNotSaved):
            PaperSender(h.conn, journal.append, today=lambda: SESSION, reserve=refuse).send(limit_request())
        self.assertEqual((h.fake.placed, journal), ([], []))
        self.assertEqual((h.conn.next_order_id, h.conn.order_id_floor), (8, 8))

    def test_a_save_that_stalls_past_the_clock_checks_allowance_hands_nothing_over(self):
        # The save is the last thing that can wait on a disk before the
        # hand-over, so the clock check is timed again after it (ADR 0026,
        # amended 2026-12-11).
        for stall, placed in ((120, 1), (121, 0)):
            with self.subTest(stall=stall):
                h = paper_harness()
                journal = []

                def slow(order_id, cid):
                    h.clock.now += stall
                sender = PaperSender(h.conn, journal.append, today=lambda: SESSION, reserve=slow)
                if placed:
                    sender.send(limit_request())
                else:
                    with self.assertRaises(HandoverStalled):
                        sender.send(limit_request())
                self.assertEqual((len(h.fake.placed), len(journal)), (placed, placed))

    def test_a_paper_sender_without_a_saved_mark_is_refused(self):
        h = paper_harness()
        with self.assertRaises(SendRefused):
            make_sender(h.conn.config, [].append, h.conn)
        with self.assertRaises(TypeError):
            PaperSender(h.conn, [].append)

    def test_an_order_id_outside_ibkrs_range_is_refused_before_the_mark(self):
        for next_id, floor in ((7, MAX_ORDER_ID + 1), (MAX_ORDER_ID + 1, 0), (0, 0), (-1, 0)):
            with self.subTest(next_id=next_id, floor=floor):
                h = paper_harness()
                h.conn.next_order_id, h.conn.order_id_floor = next_id, floor
                sender = PaperSender(h.conn, [].append, today=lambda: SESSION, reserve=lambda *a: None)
                with self.assertRaises(SendRefused):
                    sender.check(limit_request())
        h = paper_harness()
        h.conn.order_id_floor = MAX_ORDER_ID
        PaperSender(h.conn, [].append, today=lambda: SESSION, reserve=lambda *a: None).check(limit_request())


class LoopMarkTests(unittest.TestCase):
    """The mark through the whole adapter: the loop, the relay and the sender on a fake gateway."""

    setUp = test_loop.LoopTests.setUp
    gateway = test_loop.LoopTests.gateway
    loop = test_loop.LoopTests.loop
    settle = test_loop.LoopTests.settle
    session_closed = test_loop.LoopTests.session_closed
    fresh_run = test_loop.LoopTests.fresh_run
    approve_run = test_loop.LoopTests.approve_run
    final_hash = test_loop.LoopTests.final_hash
    fills = test_loop.LoopTests.fills
    filled_under_the_first_run = test_loop.LoopTests.filled_under_the_first_run

    @property
    def mark_path(self):
        return self.pending + MARK_SUFFIX

    def saved(self):
        with open(self.mark_path, encoding="utf-8") as f:
            return json.load(f)["order_id"]

    def save(self, order_id, client_id=None):
        Path(self.mark_path).write_text(json.dumps(
            {"version": 1, "client_id": self.client_id() if client_id is None else client_id,
             "order_id": order_id}), encoding="utf-8")

    def client_id(self):
        return self.loop().config.client_id

    def second_run(self):
        second = self.fresh_run("engine.log", "run-2.log")
        own = released_order()
        own["payload"]["client_order_id"] = "tw-paper-2"
        second.decisions["session:2"] = [own]
        return second

    def send_second(self, second):
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        loop.submit("market.session.closed", 1, {"period_end": SESSION_CLOSED, "instrument_ids": ["SPY"]},
                    SESSION_CLOSED, input_id="session:2")
        self.settle(loop)
        return loop

    def test_a_mark_above_every_journalled_id_wins(self):
        self.filled_under_the_first_run()
        self.save(500)
        self.fake.next_order_id = 1
        self.send_second(self.second_run())
        self.assertEqual([p[0] for p in self.fake.placed][1:], [501])
        self.assertEqual(self.saved(), 501)

    def test_a_journalled_id_above_the_mark_wins(self):
        self.filled_under_the_first_run()
        first = self.fake.placed[0][0]
        self.save(first - 1)
        self.fake.next_order_id = 1
        self.send_second(self.second_run())
        self.assertEqual(self.fake.placed[-1][0], first + 1)
        self.assertEqual(self.saved(), first + 1)

    def test_ibkrs_next_id_above_the_mark_wins(self):
        self.save(500)
        self.fake.next_order_id = 900
        loop = self.loop()
        loop.start()
        self.session_closed(loop)
        self.settle(loop)
        self.assertEqual([p[0] for p in self.fake.placed], [900])
        self.assertEqual(self.saved(), 900)

    def test_a_missing_mark_falls_back_to_the_journal_and_is_saved_at_the_start(self):
        # The first start after the upgrade: the IDs journalled before it are
        # saved at once, so a later fresh run that no longer reads that run
        # still holds them.
        self.filled_under_the_first_run()
        first = self.fake.placed[0][0]
        Path(self.mark_path).unlink(missing_ok=True)
        self.fake.next_order_id = 1
        second = self.second_run()
        loop = self.loop(engine=second, engine_log=second.path)
        loop.start()
        self.assertEqual(loop.conn.order_id_floor, first + 1)
        self.assertEqual(self.saved(), first)

    def test_a_fresh_run_that_no_longer_reads_an_older_runs_log_never_reuses_its_order_id(self):
        # The first run's orders have all ended and its last input is from
        # before yesterday's session, so the fresh run does not read its log
        # (relay.run_logs): only the saved mark still holds its order ID.
        self.filled_under_the_first_run()
        first = self.fake.placed[0][0]
        days_later = datetime(2026, 10, 21, 14, 0, tzinfo=timezone.utc)
        second = self.fresh_run("engine.log", "run-2.log", at="2026-10-21T14:00:00Z")
        self.received = days_later
        self.fake = self.gateway()
        self.fake.next_order_id = 1
        loop = self.loop(engine=second, engine_log=second.path, today=lambda: date(2026, 10, 21))
        loop.start()
        self.assertEqual(loop.reports.highest_order_id(), 0, "no log read at this start names the order ID")
        self.assertEqual(loop.conn.next_order_id, 1)
        self.assertEqual(loop.conn.order_id_floor, first + 1)
        self.assertEqual(self.saved(), first)

    def test_a_corrupt_mark_refuses_the_start_before_ibkr_is_contacted(self):
        for text in ("", "{", '{"version":1,"client_id":7,"order_id":true}'):
            with self.subTest(text=text):
                Path(self.mark_path).write_text(text, encoding="utf-8")
                loop = self.loop()
                with self.assertRaises(OrderIDMarkInvalid) as refused:
                    loop.start()
                self.assertIn(self.mark_path, str(refused.exception))
                self.assertIsNone(loop.conn.connected_at)
                self.assertEqual(self.fake.placed, [])
                loop.close()

    def test_another_clients_mark_refuses_the_start(self):
        self.save(500, client_id=self.client_id() + 1)
        loop = self.loop()
        with self.assertRaises(OrderIDMarkInvalid):
            loop.start()
        self.assertEqual(self.fake.placed, [])

    def test_a_crash_after_the_mark_and_before_the_send_wastes_the_id_and_never_reuses_it(self):
        loop = self.loop()

        class Crash(BaseException):
            pass

        def crash(*args):
            raise Crash()
        place, self.fake.place_order = self.fake.place_order, crash
        loop.start()
        with self.assertRaises(Crash):
            self.session_closed(loop)
            self.settle(loop)
        wasted = self.saved()
        self.assertEqual(self.fake.placed, [])
        loop.close()
        self.fake.place_order = place
        # The relay's own mark stops the restart for a person, who finds no
        # trace at IBKR and allows the order again (docs/manual/redelivery.md).
        loop = self.loop()
        with self.assertRaises(HandoverUnconfirmed) as stopped:
            loop.start()
        loop.close()
        resolve(loop.pending, stopped.exception.client_order_id, "resend", "no trace at IBKR",
                today=self.received.date())
        self.fake.next_order_id = 1
        loop = self.loop()
        loop.start()
        self.settle(loop)
        self.assertEqual([p[0] for p in self.fake.placed], [wasted + 1])
        self.assertEqual(self.saved(), wasted + 1)

    def test_a_failed_save_sends_nothing_and_records_that_nothing_was_handed_over(self):
        loop = self.loop()
        loop.start()
        with mock.patch.object(order_id_mark, "_write_whole", side_effect=OSError(28, "No space left on device")):
            with self.assertRaises(OrderIDNotSaved):
                self.session_closed(loop)
                self.settle(loop)
        self.assertEqual(self.fake.placed, [])
        self.assertIsNotNone(loop.pending.not_handed_over())


if __name__ == "__main__":
    unittest.main()
