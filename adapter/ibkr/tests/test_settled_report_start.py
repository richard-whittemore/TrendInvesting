"""Resolving and starting after an interrupted report settlement (ADR 0025, docs/manual/redelivery.md)."""
import io
import json
import sys
import unittest
from contextlib import ExitStack, contextmanager, redirect_stderr, redirect_stdout
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))

import loop
import relay
import test_loop
from fake_tws import ACCOUNT
from test_relay import fill_payload
from test_relay_nan_refusal import writers_watched
import test_relay_owner_links as owner

STATUS = "ibkr:execution.order.lifecycle:" + "abcd" * 8
FILL = "ibkr:execution.fill:" + "0123" * 8


class SettledReportStartTests(unittest.TestCase):
    setUp = test_loop.LoopTests.setUp
    gateway = test_loop.LoopTests.gateway
    loop = test_loop.LoopTests.loop
    fresh_run = test_loop.LoopTests.fresh_run
    approve_run = test_loop.LoopTests.approve_run
    final_hash = test_loop.LoopTests.final_hash
    lifecycle_entry = test_loop.LoopTests.lifecycle_entry
    save_pending_entry = test_loop.LoopTests.save_pending_entry
    envelope_of = test_loop.LoopTests.envelope_of
    settle_as_resolve_does = test_loop.LoopTests.settle_as_resolve_does

    def fill_entry(self):
        payload = dict(fill_payload("later.01", ACCOUNT), client_order_id="tw-paper-1")
        return dict(id=FILL, event_type=relay.FILL_TYPE, schema_version=5,
                    event_time=payload["filled_at"], payload=payload)

    def prepare(self, ident=STATUS, *, earlier_report=None):
        first = self.loop()
        self.files, self.queue = first.pending, first.outbox
        Path(self.files.lock_path).touch()
        close = dict(id="session:1", event_type="market.session.closed", schema_version=1,
                     event_time=test_loop.SESSION_CLOSED, payload=test_loop.CLOSE_PAYLOAD)
        self.close_input = (self.save_pending_entry(first, close) if ident == close["id"]
                            else self.envelope_of(first, close))
        self.engine.decide(self.close_input)
        if earlier_report is not None:
            self.engine.decide(self.envelope_of(first, earlier_report))
        status = self.lifecycle_entry()
        self.cancel = dict(status, id="cancel", payload=dict(status["payload"], status="canceled"))
        if ident == close["id"]:
            entry = close
            self.waiting = self.close_input
        else:
            entry = self.fill_entry() if ident == FILL else dict(status, id=ident)
            self.waiting = self.save_pending_entry(first, entry)
        self.queue.extend([entry, self.cancel])
        self.current = self.fresh_run("engine.log", "run-2.log")
        folder = Path(self.dir.name) / "streams"
        (folder / self.current.path.stem).mkdir(parents=True)
        self.adapter = self.loop(engine=self.current, engine_log=self.current.path, streams=str(folder))

    def resolve(self, *, journal=None, aside=False):
        return relay.resolve_run_ended(self.files, self.waiting["id"], "fresh run", journal or str(self.current.path),
                                       today=test_loop.SESSION, set_aside_malformed=aside)

    def interrupt(self, *, before_clear=False, aside=False):
        target, method = (self.files, "clear") if before_clear else (relay.Outbox, "strike_all")
        with mock.patch.object(target, method, side_effect=OSError("interrupted")), self.assertRaisesRegex(
                OSError, "interrupted"):
            self.resolve(aside=aside)
        line = self.files.run_ended()[0]
        self.assertEqual(line["input"], self.waiting)
        self.assertEqual(line["outbox"], [self.cancel])
        self.assertEqual(self.files.load(), self.waiting)

    def evidence(self):
        return {p: p.read_bytes() for p in Path(self.dir.name).rglob("*") if p.is_file()}

    @contextmanager
    def unchanged_by_command(self):
        before = self.evidence()
        with ExitStack() as stack:
            spies = [stack.enter_context(mock.patch.object(obj, name, autospec=True, side_effect=getattr(obj, name)))
                     for obj, name in ((relay.Outbox, "set_aside"), (relay.PendingInput, "record_run_ended"),
                                       (relay.Outbox, "strike_all"), (relay.PendingInput, "clear"),
                                       (relay.PendingInput, "refusal"), (relay, "_earlier_run"))]
            yield
        for spy in spies:
            spy.assert_not_called()
        self.assertEqual(self.evidence(), before)

    def command(self, ident=None):
        args = ["resolve", "--run-ended", self.pending, ident or self.waiting["id"], "--journal", str(self.current.path),
                "--reason", "fresh run"]
        with self.unchanged_by_command(), redirect_stdout(io.StringIO()) as out, redirect_stderr(io.StringIO()) as err:
            code = relay.main(args, today=test_loop.SESSION)
        return code, out.getvalue(), err.getvalue()

    def assert_message(self, message, shown, number=1):
        self.assertIn(f"line {number} of .run-ended already settles input {shown}", message)
        self.assertIn("this command changed nothing", message)
        message = message.lower()
        for part in ("stop for a person",
                     "reconcile the account by hand (docs/runbooks/reconciliation.md)",
                     "do not run this command again or start the adapter"):
            self.assertIn(part, message)
        self.assertEqual(message.count("start the adapter"), 1)
        for advice in ("--set-aside-malformed", "retry", "resume"):
            self.assertNotIn(advice, message)

    def assert_retry_refused(self, shown, number=1, **options):
        with self.unchanged_by_command(), self.assertRaises(relay.ResolveRefused) as refused:
            self.resolve(**options)
        self.assert_message(str(refused.exception), shown, number)

    def assert_refused(self, refusal):
        """The start raises refusal before any book refresh, write, delivery or IBKR contact."""
        before = self.evidence()
        adapter = self.adapter
        with ExitStack() as stack:
            spies = [stack.enter_context(mock.patch.object(obj, name, wraps=getattr(obj, name)))
                     for obj, name in ((adapter, "_check_book_basis"), (adapter, "_check_pending_fill"),
                                       (adapter.delivery, "resume"), (adapter, "_drop_unsent"),
                                       (loop, "OrderReportJournal"), (adapter, "reconcile"))]
            with self.assertRaises(refusal) as stop:
                adapter.run(lambda: True)
        for spy in spies:
            spy.assert_not_called()
        self.assertEqual(self.evidence(), before)
        self.assertFalse(self.fake.connect_timeouts)
        self.assertFalse(self.fake.placed)
        self.assertEqual([i["type"] for i in self.current.received], ["operator.run.approved"])
        return stop.exception

    def assert_stopped(self, shown, number=1):
        stop = self.assert_refused(relay.EarlierRunInput)
        self.assertEqual(stop.ended.input_id, self.waiting["id"])
        # The stop examines no earlier log, so what the earlier run did is unknown.
        self.assertIsNone(stop.ended.committed)
        self.assertIsNone(stop.ended.unsent)
        message = str(stop)
        self.assertIn(f"line {number} of .run-ended already settles input {shown}", message)
        self.assertIn("settlement stopped part way", message)
        self.assertIn("nothing was recorded, struck or sent", message)
        self.assertIn("IBKR was not contacted", message)
        self.assertIn("stop for a person", message.lower())
        self.assertIn("docs/manual/redelivery.md", message)
        for command in ("retry", "resolve", "--set-aside-malformed", "resume"):
            self.assertNotIn(command, message.lower())
        return message

    def test_a_status_report_retry_refuses_changing_nothing(self):
        self.prepare()
        self.interrupt()
        self.assertEqual([entry["id"] for entry in self.queue.load()], [STATUS, "cancel"])
        self.assert_retry_refused(STATUS)
        self.assert_stopped(STATUS)

    def test_the_cli_refusal_prints_refused_and_exits_one(self):
        self.prepare("saved-" + ACCOUNT + "\nline")
        self.interrupt()
        code, out, err = self.command()
        self.assertEqual((code, out), (1, ""))
        self.assertTrue(err.startswith("refused: "))
        self.assertEqual(len(err.splitlines()), 1)
        self.assertNotIn(ACCOUNT, err)
        shown = r'"saved-<account>\nline"'
        self.assert_message(err, shown)
        self.assert_stopped(shown)

    def test_a_fill_retry_after_the_strike_refuses_changing_nothing(self):
        for changed in (False, True):
            with self.subTest(changed=changed):
                self.setUp()
                self.prepare(FILL)
                if changed:
                    strike = relay.Outbox.strike_all

                    def strike_then_change(queue, ids, **kwargs):
                        strike(queue, ids, **kwargs)
                        self.files.save(dict(self.waiting, sequence=self.waiting["sequence"] + 1))

                    with mock.patch.object(relay.Outbox, "strike_all", strike_then_change), self.assertRaises(
                            relay.SettledNotCleared):
                        self.resolve()
                else:
                    self.interrupt(before_clear=True)
                self.assertEqual(self.queue.load(), [])
                self.assertEqual(self.files.load()["id"], FILL)
                self.assert_retry_refused(FILL)
                self.assert_stopped(FILL)

    def queue_bad_retirement(self):
        self.queue.append(dict(self.cancel, id="bad-retirement", event_type=relay.RETIRED_TYPE, schema_version=99))

    def test_a_report_whose_strike_read_fails_refuses_every_retry(self):
        for aside in (False, True):
            for inject in (False, True):
                with self.subTest(aside=aside, inject=inject):
                    self.setUp()
                    self.prepare()
                    notices = []
                    if aside:
                        self.queue_bad_retirement()
                        notices.append(self.queue.load_texts()[-1][1])
                    change = ({"fault": "loads"} if inject else
                              {"append": json.dumps(owner.RunEndedPendingReadTests.report(65))})
                    with owner.at_strike(**change) as (snapshots, reached), writers_watched() as writers, \
                            self.assertRaises(relay.OutboxInvalid) as refused:
                        self.resolve(aside=aside)
                    self.assertEqual(len(reached), int(inject))
                    self.assertEqual(refused.exception.set_aside, notices)
                    self.assertIn("The strike did not run", str(refused.exception))
                    self.assertEqual([w.call_count for w in writers], [int(aside), 1, 1, 0])
                    self.assertEqual(snapshots, [Path(self.queue.path).read_bytes()])
                    self.assertEqual(self.files.run_ended()[0]["input"], self.waiting)
                    self.assertEqual(self.files.load(), self.waiting)
                    for flag in (False, True):
                        self.assert_retry_refused(STATUS, aside=flag)
                    if inject:
                        self.assert_stopped(STATUS)

    def test_a_set_aside_retry_refuses_before_setting_anything_aside(self):
        for aside in (True, False):
            with self.subTest(aside=aside):
                self.setUp()
                self.prepare()
                self.queue_bad_retirement()
                self.interrupt(aside=True)
                self.assertTrue(self.files.run_ended()[0]["set_aside"])
                self.assertTrue(Path(self.queue.set_aside_path).is_file())
                self.assert_retry_refused(STATUS, aside=aside)
                self.assert_stopped(STATUS)

    def test_a_report_retry_that_would_list_a_new_report_refuses(self):
        self.prepare()
        self.interrupt()
        self.queue.append(self.fill_entry())
        self.assert_retry_refused(STATUS)
        self.assertEqual(len(self.files.run_ended()), 1)
        self.assert_stopped(STATUS)

    def test_a_running_run_report_retry_refuses_without_start_advice(self):
        self.prepare()
        self.interrupt()
        self.assert_retry_refused(STATUS, journal=self.engine_log)
        with self.assertRaises(relay.HandoverRecordInvalid):
            self.loop().start()

    def test_a_report_retry_refuses_when_only_the_settlement_copy_is_a_report(self):
        self.prepare()
        self.interrupt()
        self.files.save(dict(self.waiting, type="account.cost"))
        self.assert_retry_refused(STATUS)
        self.assert_stopped(STATUS)

    def test_a_report_retry_refuses_when_only_the_pending_copy_is_a_report(self):
        self.prepare()
        self.record_settlement(dict(self.waiting, type="account.cost"))
        self.assert_retry_refused(STATUS)
        self.assert_stopped(STATUS)

    def test_a_report_retry_refuses_an_id_the_engine_would_read_changed(self):
        unsafe, replacement = "saved-" + ACCOUNT + "\ud800", "saved-" + ACCOUNT + "\ufffd"
        for waiting, saved in ((unsafe, replacement), (replacement, unsafe), (unsafe, None), (STATUS, unsafe)):
            with self.subTest(waiting=waiting, saved=saved):
                self.setUp()
                self.prepare(waiting)
                if saved is not None:
                    original = self.close_input if waiting == STATUS else self.waiting
                    self.record_settlement(dict(original, id=saved))
                with self.unchanged_by_command(), self.assertRaisesRegex(relay.ResolveRefused,
                                                                        "engine would read changed"):
                    self.resolve()
                code, out, err = self.command()
                self.assertEqual((code, out), (1, ""))
                self.assertTrue(err.startswith("refused: "))
                self.assertIn("engine would read changed", err)
                self.assertNotIn(ACCOUNT, err)
                with self.assertRaises(relay.HandoverRecordInvalid):
                    self.adapter.start()

    def test_a_market_data_retry_still_settles_as_today(self):
        self.prepare("session:1")
        self.interrupt()
        late = self.fill_entry()
        self.queue.append(late)
        self.resolve()
        first, second = self.files.run_ended()
        self.assertEqual([first["outbox"], second["outbox"]], [[self.cancel], [late]])
        self.assertEqual(self.queue.load(), [])
        self.assertIsNone(self.files.load())

    def test_a_first_report_settlement_is_unchanged(self):
        for evidence in ("missing", "empty", "session", "reports"):
            with self.subTest(evidence=evidence):
                self.setUp()
                self.prepare()
                if evidence == "empty":
                    Path(self.files.run_ended_path).touch()
                elif evidence == "session":
                    self.record_settlement(self.close_input)
                elif evidence == "reports":
                    for entry in (self.lifecycle_entry(), self.fill_entry()):
                        self.record_settlement(self.envelope_of(self.adapter, entry))
                earlier = self.files.run_ended()
                self.resolve()
                *prior, line = self.files.run_ended()
                self.assertEqual(prior, earlier)
                self.assertEqual(line["input"], self.waiting)
                self.assertEqual(line["outbox"], [self.cancel])
                self.assertEqual(self.queue.load(), [])
                self.assertIsNone(self.files.load())

    def test_a_cleared_report_reprints_only_named_set_aside_texts(self):
        for aside in (True, False):
            with self.subTest(aside=aside):
                self.setUp()
                self.prepare()
                if aside:
                    self.queue_bad_retirement()
                self.resolve(aside=aside)
                self.assertIsNone(self.files.load())
                code, out, err = self.command()
                if aside:
                    self.assertEqual((code, err), (0, ""))
                    [text] = self.files.run_ended()[0]["set_aside"]
                    self.assertEqual(out.count("set aside outbox entry bad-retirement"), 1)
                    self.assertEqual(out.count(relay.mask_account_numbers(text)), 1)
                else:
                    self.assertEqual((code, out), (1, ""))
                    self.assertIn("refused: no input awaits its reply", err)

    def test_status_settlement_before_strike_stops_without_creating_the_book_basis(self):
        self.prepare()
        self.interrupt()
        self.assertFalse(Path(self.pending + ".basis").exists())
        self.assert_stopped(STATUS)

    def test_fill_settlement_before_clear_stops_without_replacing_the_book_basis(self):
        self.prepare(FILL)
        self.interrupt(before_clear=True)
        self.assertEqual(self.queue.load(), [])
        Path(self.pending + ".basis").write_bytes(b"previous basis")
        self.assert_stopped(FILL)

    def test_set_aside_stop_names_the_physical_line(self):
        self.prepare()
        self.queue_bad_retirement()
        Path(self.files.run_ended_path).write_text("\n  \n", encoding="utf-8")
        self.interrupt(aside=True)
        self.assertTrue(self.files.run_ended()[0]["set_aside"])
        self.assert_stopped(STATUS, number=3)

    def test_a_later_set_aside_line_identifies_the_interruption(self):
        self.prepare()
        self.interrupt()
        self.queue_bad_retirement()
        # An older build could add a second line naming newly set-aside text (ADR 0025).
        _, text = self.queue.load_texts()[-1]
        self.queue.set_aside([text])
        self.files.record_run_ended(dict(self.files.run_ended()[0], outbox=[], set_aside=[text]))
        first, later = self.files.run_ended()
        self.assertNotIn("set_aside", first)
        self.assertTrue(later["set_aside"])
        self.assert_retry_refused(STATUS, number=2)
        self.assert_stopped(STATUS, number=2)

    def test_the_settlement_copy_alone_can_identify_the_report(self):
        self.prepare()
        self.interrupt()
        self.files.save(dict(self.waiting, type="account.cost"))
        self.assert_stopped(STATUS)

    def test_non_generated_id_is_masked_and_escaped(self):
        self.prepare("saved-" + ACCOUNT + "\nline")
        self.interrupt()
        message = self.assert_stopped(r'"saved-<account>\nline"')
        self.assertNotIn(ACCOUNT, message)
        self.assertNotIn("\n", message)

    def record_settlement(self, report):
        self.settle_as_resolve_does(report, run=self.files.run_of()["run"])

    def test_an_unreadable_earlier_report_cannot_replace_the_settlement_stop(self):
        earlier = dict(self.lifecycle_entry(), id="history-" + ACCOUNT + "\ninjected", schema_version=99)
        self.prepare("saved-" + ACCOUNT, earlier_report=earlier)
        self.record_settlement(self.waiting)
        message = self.assert_stopped('"saved-<account>"')
        for text in (ACCOUNT, "\n", "history-", "injected", "version 99", "install", "fresh run"):
            self.assertNotIn(text, message)

    def test_an_unsupported_settlement_version_cannot_replace_the_stop(self):
        self.prepare("saved-" + ACCOUNT + "\nline")
        self.record_settlement(dict(self.waiting, schema_version=99))
        message = self.assert_stopped(r'"saved-<account>\nline"')
        for text in (ACCOUNT, "\n", "version 99", "install", "fresh run"):
            self.assertNotIn(text, message)

    def test_a_report_id_shaped_like_a_client_order_id_is_masked(self):
        self.prepare("tw-123456781234567812345678")
        self.interrupt()
        message = self.assert_stopped('"tw-<account>"')
        self.assertNotIn(self.waiting["id"], message)

    def test_an_input_committed_in_the_running_log_is_current(self):
        self.prepare()
        earlier, _ = relay._classify_run(self.files, self.current.path, self.current.received[0])
        self.assertFalse(earlier)

    def test_a_run_record_naming_the_running_run_is_current(self):
        self.prepare()
        earlier, _ = relay._classify_run(self.files, self.engine_log, self.waiting)
        self.assertFalse(earlier)

    def test_an_uncommitted_input_without_a_run_record_is_earlier(self):
        self.prepare()
        Path(self.files.run_path).unlink()
        earlier, sent_to = relay._classify_run(self.files, self.current.path, self.waiting)
        self.assertTrue(earlier)
        self.assertIsNone(sent_to)

    def assert_ordinary_stop(self):
        with self.assertRaisesRegex(relay.EarlierRunInput, "awaits its reply from an earlier engine run") as stop:
            self.adapter.start()
        self.assertTrue(self.adapter.ready())
        self.assertIn("resolve --run-ended", str(stop.exception))

    def test_unsettled_report_still_stops_after_reconciliation(self):
        self.prepare()
        self.assert_ordinary_stop()

    def test_a_report_only_listed_in_the_outbox_is_not_a_settled_input(self):
        self.prepare()
        self.interrupt()
        self.save_pending_entry(self.adapter, self.cancel)
        self.assert_ordinary_stop()

    def assert_unsafe_id_refused(self):
        stop = self.assert_refused(relay.HandoverRecordInvalid)
        message = str(stop)
        self.assertIn("engine would read", message)
        self.assertIn("Stop for a person", message)
        self.assertIn("docs/manual/redelivery.md", message)
        self.assertIn("IBKR was not contacted", message)
        self.assertNotIn(ACCOUNT, message)
        self.assertNotIn("\n", message)

    def test_an_unsafe_waiting_id_stops_before_the_book_check(self):
        # Go reads a lone surrogate as U+FFFD, so the two name one input there.
        self.prepare("saved-" + ACCOUNT + "\ud800")
        self.record_settlement(dict(self.waiting, id="saved-" + ACCOUNT + "\ufffd"))
        self.assert_unsafe_id_refused()

    def test_an_unsafe_settled_report_id_stops_before_the_book_check(self):
        self.prepare("saved-" + ACCOUNT + "\ufffd")
        self.record_settlement(dict(self.waiting, id="saved-" + ACCOUNT + "\ud800"))
        self.assert_unsafe_id_refused()

    def test_an_unsafe_waiting_report_id_stops_with_no_settlement_line(self):
        for written in (None, "", "\n  \n"):
            with self.subTest(run_ended=written):
                self.setUp()
                self.prepare("saved-" + ACCOUNT + "\ud800")
                path = Path(self.files.run_ended_path)
                if written is None:
                    self.assertFalse(path.exists())
                else:
                    path.write_text(written, encoding="utf-8")
                self.assert_unsafe_id_refused()

    def test_an_unsafe_line_after_a_set_aside_match_stops(self):
        self.prepare()
        self.queue_bad_retirement()
        self.interrupt(aside=True)
        line = self.files.run_ended()[0]
        self.assertTrue(line["set_aside"])
        later = dict(line, input=dict(self.cancel, id="other-" + ACCOUNT + "\ud800"), outbox=[])
        del later["set_aside"]
        with open(self.files.run_ended_path, "a", encoding="utf-8") as f:
            f.write(relay.json.dumps(later, sort_keys=True) + "\n")
        self.assert_unsafe_id_refused()

    def test_a_run_record_stating_a_field_twice_stops_before_the_book_check(self):
        self.prepare()
        self.interrupt()
        sent_to = self.files.run_of()
        # The last "run" names the running run, the first the run it was sent to.
        text = '{{"input_id": {}, "log": {}, "run": {}, "run": {}}}'.format(
            *(relay.json.dumps(v) for v in (sent_to["input_id"], sent_to["log"], sent_to["run"],
                                              relay.run_identity(self.current.path))))
        Path(self.files.run_path).write_text(text, encoding="utf-8")
        stop = self.assert_refused(relay.HandoverRecordInvalid)
        self.assertIn("states the field", str(stop))
        self.assertIn("twice", str(stop))

    def test_the_settlement_stop_leaves_what_the_earlier_run_did_unknown(self):
        self.prepare()
        self.interrupt()
        self.assert_stopped(STATUS)

    def append_settlement_line(self, **fields):
        """Append a copy of the first settlement line with fields replaced, as no adapter writes it."""
        line = dict(self.files.run_ended()[0])
        line.pop("set_aside", None)
        line.update(fields)
        with open(self.files.run_ended_path, "a", encoding="utf-8") as f:
            f.write(relay.json.dumps(line, sort_keys=True) + "\n")

    def assert_command_refused(self):
        code, out, err = self.command()
        self.assertEqual((code, out), (1, ""))
        self.assertTrue(err.startswith("refused: "))
        self.assertEqual(len(err.splitlines()), 1)
        self.assertNotIn("Traceback", err)
        return err

    def test_the_cli_masks_a_later_settlement_naming_no_run(self):
        self.prepare()
        self.interrupt()
        # Inside a longer word, so only the refusal's own masking hides it.
        self.append_settlement_line(input=dict(self.cancel, id="savedDU0000000x\nline"), run="", outbox=[])
        err = self.assert_command_refused()
        self.assertIn("line 2", err)
        self.assertIn("no recorded run", err)
        self.assertNotIn("DU0000000", err)
        self.assertIn(r'"saved<account>x\nline"', err)
        self.assertNotIn("\n", err.rstrip("\n"))

    def test_the_cli_refuses_a_set_aside_text_nested_too_deeply(self):
        self.prepare()
        self.interrupt()
        self.append_settlement_line(input=dict(self.cancel, id="other"), outbox=[],
                                    set_aside=["[" * 1000000 + "]" * 1000000])
        err = self.assert_command_refused()
        self.assertIn("line 2 is not a settled input as resolve --run-ended writes one", err)

    def test_a_damaged_report_id_refuses_the_command_in_its_own_words(self):
        self.prepare("saved-DU0000000\ud800")
        with self.unchanged_by_command(), self.assertRaises(relay.ResolveRefused) as refused:
            self.resolve()
        message = str(refused.exception)
        self.assertNotIsInstance(refused.exception, relay.HandoverRecordInvalid)
        self.assertIn("engine would read changed", message)
        self.assertIn("Stop for a person", message)
        self.assertIn("this command changed nothing", message.lower())
        self.assertNotIn("On this start", message)
        self.assertNotIn("DU0000000", message)
        stop = self.assert_refused(relay.HandoverRecordInvalid)
        self.assertIn("On this start nothing was recorded, struck or sent. IBKR was not contacted.", str(stop))

    def test_a_fill_retry_refuses_with_a_queued_fill_of_the_same_execution(self):
        self.prepare(FILL)
        self.interrupt()
        later = self.fill_entry()
        self.queue.append(dict(later, id="ibkr:execution.fill:" + "4567" * 8,
                               payload=dict(later["payload"], fill_id="later.02")))
        self.assert_retry_refused(FILL)

    def test_a_fill_retry_refuses_when_the_saved_fill_fails_validation(self):
        self.prepare(FILL)
        self.interrupt()
        self.files.save(dict(self.waiting, payload=dict(self.waiting["payload"], quantity=-4)))
        self.assert_retry_refused(FILL)

    DEEP = '{"a":' * 100000 + '{}' + '}' * 100000

    def append_deep_line(self, **fields):
        """Append a settlement line as append_settlement_line does, each DEEP value nested deeper than JSON re-encodes."""
        deep = self.DEEP
        line = relay.json.loads(Path(self.files.run_ended_path).read_text(encoding="utf-8").splitlines()[0])
        line.pop("set_aside", None)
        line.update(fields)
        with open(self.files.run_ended_path, "a", encoding="utf-8") as f:
            f.write(relay.json.dumps(line, sort_keys=True).replace('"DEEP"', deep) + "\n")

    def test_a_line_nested_too_deeply_to_compare_refuses_by_number(self):
        # A value that decodes but does not encode again is far past the
        # fixed cap on a line's depth, so the cap refuses it by number before
        # any re-encode (docs/manual/redelivery.md, "Who runs the commands").
        try:
            value = relay._strict_loads(self.DEEP)
        except RecursionError:
            self.skipTest("this interpreter's JSON decoder refuses the depth itself, before the re-encode check")
        with self.assertRaises(RecursionError):
            relay._canonical_json(value)
        for repeated in (False, True):
            with self.subTest(repeated=repeated):
                self.setUp()
                self.prepare()
                self.interrupt()
                if repeated:
                    other = dict(self.cancel, id="other", payload="DEEP")
                    self.append_deep_line(input=other, outbox=[])
                    self.append_deep_line(input=other, outbox=[], run="run-9")
                else:
                    entry = dict(self.cancel, id="deep", payload="DEEP")
                    envelope = dict(id="deep", type=entry["event_type"], schema_version=entry["schema_version"],
                                    event_time=entry["event_time"], payload="DEEP")
                    self.append_deep_line(input=dict(self.cancel, id="other"), outbox=[dict(entry, envelope=envelope)])
                err = self.assert_command_refused()
                self.assertIn("line 2 nests values more than 66 levels deep", err)
                self.assertIn("this command changed nothing", err)
                stop = self.assert_refused(relay.HandoverRecordInvalid)
                self.assertIn("line 2 nests values more than 66 levels deep", str(stop))

    def test_the_cli_refuses_a_damaged_saved_id_before_comparing_it(self):
        damaged = "saved" + ACCOUNT + "x\n\ud800"
        self.prepare(damaged)
        # Python's argv carries an undecodable byte as U+DC80..U+DCFF, never a
        # high surrogate such as U+D800: U+FFFD stands in its place here.
        err = self.assert_command_refused_for(damaged.replace("\ud800", "\ufffd"))
        self.assertIn("engine would read changed", err)
        self.assertNotIn(ACCOUNT, err)
        self.assertIn(r'"saved<account>x\n\ud800"', err)

    def assert_command_refused_for(self, ident):
        code, out, err = self.command(ident)
        self.assertEqual((code, out), (1, ""))
        self.assertTrue(err.startswith("refused: "))
        self.assertEqual(len(err.splitlines()), 1)
        self.assertNotIn("Traceback", err)
        return err

    def test_the_cli_masks_and_escapes_both_ids_of_a_mismatch(self):
        self.prepare("saved" + ACCOUNT + "x\nline")
        err = self.assert_command_refused_for("typed" + ACCOUNT + "y\nline")
        self.assertNotIn(ACCOUNT, err)
        self.assertIn(r'"saved<account>x\nline"', err)
        self.assertIn(r'"typed<account>y\nline"', err)

    def assert_nothing_written(self, pattern):
        before = self.evidence()
        with ExitStack() as stack:
            spies = [stack.enter_context(mock.patch.object(obj, name, autospec=True, side_effect=getattr(obj, name)))
                     for obj, name in ((relay.Outbox, "set_aside"), (relay.PendingInput, "record_run_ended"),
                                       (relay.Outbox, "strike_all"), (relay.PendingInput, "clear"))]
            with self.assertRaisesRegex(relay.ResolveRefused, pattern) as refused:
                self.resolve()
        for spy in spies:
            spy.assert_not_called()
        self.assertEqual(self.evidence(), before)
        return str(refused.exception)

    def test_a_queued_outbox_id_the_engine_would_read_changed_refuses_the_first_settlement(self):
        self.prepare("saved-\ufffd")
        # Go reads this queued report's ID as the waiting input's own.
        self.queue.append(dict(self.cancel, id="saved-\ud800"))
        self.assertFalse(Path(self.files.run_ended_path).exists())
        self.assert_nothing_written("engine would read changed")

    def test_a_cleared_input_refuses_a_settlement_line_the_engine_would_read_changed(self):
        self.prepare("saved-\ufffd")
        self.queue_bad_retirement()
        self.assertTrue(self.resolve(aside=True))
        self.assertIsNone(self.files.load())
        # Go reads this line's input ID as the cleared input's own.
        self.append_settlement_line(input=dict(self.cancel, id="saved-\ud800"), outbox=[])
        with self.unchanged_by_command(), self.assertRaisesRegex(relay.ResolveRefused, "engine would read changed"):
            self.resolve()

    def test_a_pending_input_with_no_usable_id_refuses_as_missing_or_unreadable(self):
        for ident in (None, "", 5):
            with self.subTest(ident=ident):
                self.setUp()
                self.prepare()
                saved = dict(self.waiting)
                if ident is None:
                    del saved["id"]
                else:
                    saved["id"] = ident
                Path(self.files.path).write_text(relay.json.dumps(saved), encoding="utf-8")
                with self.unchanged_by_command(), self.assertRaises(relay.ResolveRefused) as refused:
                    self.resolve()
                message = str(refused.exception)
                self.assertIn("ID is missing or unreadable", message)
                self.assertNotIn("engine would read changed", message)
                self.assertIn("This command changed nothing", message)

    def test_a_comparison_too_deep_after_decoding_refuses_by_number(self):
        # Comparing copies encodes them again, deeper in the stack than the
        # preflight encode, so a value that decodes and encodes at the top
        # can still exceed the depth there: the marker stands in for it.
        real = relay._same_json

        def too_deep(a, b):
            if "nested-past-the-stack" in relay.json.dumps(a):
                raise RecursionError("maximum recursion depth exceeded")
            return real(a, b)

        marker = {"nested-past-the-stack": []}
        for repeated in (False, True):
            with self.subTest(repeated=repeated):
                self.setUp()
                self.prepare()
                self.interrupt()
                if repeated:
                    other = dict(self.cancel, id="other", payload=marker)
                    self.append_settlement_line(input=other, outbox=[])
                    self.append_settlement_line(input=other, outbox=[], run="run-9")
                    number = 3
                else:
                    entry = dict(self.cancel, id="deep", payload=marker)
                    envelope = dict(id="deep", type=entry["event_type"], schema_version=entry["schema_version"],
                                    event_time=entry["event_time"], payload=marker)
                    self.append_settlement_line(input=dict(self.cancel, id="other"),
                                                outbox=[dict(entry, envelope=envelope)])
                    number = 2
                with mock.patch.object(relay, "_same_json", side_effect=too_deep):
                    err = self.assert_command_refused()
                    self.assertIn(f"line {number} is too deeply nested", err)
                    self.assertIn("this command changed nothing", err)
                    stop = self.assert_refused(relay.HandoverRecordInvalid)
                    self.assertIn(f"line {number} is too deeply nested", str(stop))

    def test_a_listed_outbox_id_the_engine_would_read_changed_refuses_the_settlement(self):
        self.prepare("saved-\ufffd")
        self.record_settlement(self.close_input)
        # Go reads this listed ID as the waiting input's own.
        self.append_settlement_line(input=dict(self.close_input, id="session:2"),
                                    outbox=[dict(self.cancel, id="saved-\ud800")])
        with self.unchanged_by_command(), self.assertRaisesRegex(relay.ResolveRefused, "engine would read changed"):
            self.resolve()
