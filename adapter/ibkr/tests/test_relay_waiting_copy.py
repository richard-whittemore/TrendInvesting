"""An earlier run's waiting input and its own queued copy (docs/manual/redelivery.md, "Who runs the commands")."""
import contextlib
import io
import json
import os
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import loop
import relay
import test_relay
from wire import kinds


BATCH = (kinds.ACCOUNT_SNAPSHOT, kinds.BROKER_SNAPSHOT, kinds.RECONCILIATION, kinds.MARK, kinds.MARK_UNAVAILABLE)
REPORTS = (kinds.ORDER_LIFECYCLE_LIMIT, kinds.TARGET_WEIGHT_FILL)
STAMP = "2026-10-16T20:00:00Z"


def ordinary(kind=kinds.RECONCILIATION):
    return {"id": "input:one", "event_type": kind[0], "schema_version": kind[1], "event_time": STAMP,
            "payload": {"count": 1, "optional": None}}


def sent(entry):
    sender = SimpleNamespace(_now=lambda: test_relay.RETIRED_AT)
    log = SimpleNamespace(next_sequence=9, strategy_version=test_relay.LOG_STRATEGY,
                          configuration_hash=test_relay.LOG_CONFIGURATION)
    return loop.AdapterLoop._envelope(sender, entry, log)


def stream(ident="stream:one"):
    entry = dict(ordinary(kinds.SESSION_CLOSED), id=ident)
    envelope = dict(sent(entry), source=kinds.SOURCE, correlation_id="stream-folder", sequence=1, recorded_at=STAMP)
    assert tuple(sorted(envelope)) == relay.engine_log.STREAM_FIELDS
    return dict(entry, envelope=envelope)


def retirement():
    return dict(ordinary(kinds.ORDER_RETIRED), id="order-retired:tw-synthetic", payload={
        "client_order_id": "tw-synthetic", "account_id": "synthetic", "instrument_id": "TEST", "side": "buy",
        "quantity": 1, "limit_price": 1, "retired_at": STAMP, "reason": "session over",
        "detail": "its session is over", "retired_by": "adapter"})


def malformed_copies():
    entry = retirement()
    yield "extra run", sent(entry), entry, dict(entry, run="stream-folder")
    yield "bool version", sent(entry), entry, dict(entry, schema_version=True)
    prefixed = stream("order-retired:tw-stream")
    # Even the matching stream entry is malformed by ID, so introduce it only after the interruption.
    yield "stream", sent(prefixed), None, prefixed


@unittest.skipIf(os.geteuid() == 0, "the legitimate owner is a non-root user")
class WaitingCopyTests(unittest.TestCase):
    files = test_relay.OwnerCommandTests.files

    @contextlib.contextmanager
    def waiting(self, envelope, initial, retry):
        with tempfile.TemporaryDirectory() as folder:
            self.folder = Path(folder)
            self.journal = self.folder / "fresh.log"
            self.journal.write_text(test_relay.chained([test_relay.log_header()] + test_relay.log_group(1, [
                ("input", "market.session.closed", 1, {"session": "2026-10-16"})])))
            self.pending = relay.PendingInput(str(self.folder / "pending.json"))
            self.outbox = relay.Outbox(self.pending.path + relay.OUTBOX_SUFFIX)
            self.record = Path(self.pending.run_ended_path)
            self.ident = envelope["id"]
            Path(self.pending.lock_path).touch()
            self.pending.record_run(self.ident, "earlier", "earlier.log")
            self.pending.save(envelope)
            if initial is not None:
                self.outbox.append(initial)
            if retry:
                with mock.patch.object(relay.Outbox, "strike_all", side_effect=OSError("strike interrupted")):
                    with self.assertRaisesRegex(OSError, "strike interrupted"):
                        self.resolve()
                self.check_record(envelope)
                self.assertEqual(self.outbox.load(), [] if initial is None else [initial])
                self.assertEqual(self.pending.load(), envelope)
            yield

    def resolve(self, flag=False):
        return relay.resolve_run_ended(self.pending, self.ident, "fresh run", str(self.journal),
                                      today=test_relay.RETIRED_AT.date(), set_aside_malformed=flag)

    def check_record(self, envelope):
        [line] = self.record.read_bytes().splitlines()
        record = json.loads(line)
        self.assertEqual(record["input"], envelope)
        self.assertEqual(record["outbox"], [])
        self.assertNotIn("set_aside", record)

    def check_success(self, envelope, initial, retry):
        with self.waiting(envelope, initial, retry):
            before = self.record.read_bytes() if retry else None
            self.assertEqual(self.resolve(), [])
            self.assertEqual(self.outbox.load(), [])
            self.assertFalse(Path(self.pending.path).exists())
            self.assertFalse(Path(self.outbox.set_aside_path).exists())
            self.check_record(envelope)
            if retry:
                self.assertEqual(self.record.read_bytes(), before)

    def refusal(self, copy, error=relay.ResolveRefused, flag=False):
        self.outbox._write_text(json.dumps([copy]), self.outbox.path)
        before = self.files()
        with self.assertRaises(error) as caught:
            self.resolve(flag)
        self.assertEqual(self.files(), before)
        self.assertFalse(Path(self.outbox.set_aside_path).exists())
        return str(caught.exception)

    def test_run_ended_settles_with_a_matching_outbox_copy_of_the_input(self):
        entries = [ordinary(), retirement(), stream()] + [dict(ordinary(kind), run="stream-folder") for kind in BATCH]
        for entry in entries:
            for retry in (False, True):
                with self.subTest(kind=entry["event_type"], batch="run" in entry, retry=retry):
                    self.check_success(sent(entry), entry, retry)

    def test_run_ended_ignores_key_order_in_a_matching_copy(self):
        for entry in (ordinary(), dict(ordinary(), run="stream-folder"), stream()):
            waiting = sent(entry)
            reordered = dict(reversed(entry.items()))
            reordered["payload"] = dict(reversed(entry["payload"].items()))
            if "envelope" in entry:
                reordered["envelope"] = dict(reversed(entry["envelope"].items()), payload=reordered["payload"])
            self.check_success(waiting, reordered, True)

    def test_run_ended_settles_with_no_outbox_copy_of_the_input(self):
        for waiting in (sent(ordinary()), sent(stream()), dict(sent(ordinary()), source="unknown")):
            with self.subTest(source=waiting["source"]):
                self.check_success(waiting, None, False)

    def test_run_ended_refuses_malformed_retirements_without_the_flag(self):
        for case, envelope, initial, copy in malformed_copies():
            for retry in (False, True):
                with self.subTest(case=case, retry=retry), self.waiting(envelope, initial, retry):
                    message = self.refusal(copy, relay.HandoverRecordInvalid)
                    self.assertIn("not a retirement as the relay queues one", message)
                    self.assertIn(self.ident, message)

    def test_already_settled_reports_stop_before_the_batch_copy_check(self):
        for kind in REPORTS:
            entry = ordinary(kind)
            with self.subTest(kind=kind), self.waiting(sent(entry), entry, True):
                message = self.refusal(dict(entry, run="stream-folder"))
                self.assertIn("already settles input", message)
                self.assertIn("Stop for a person", message)

    def check_mismatch(self, envelope, initial, copy):
        for retry in (False, True):
            with self.subTest(retry=retry), self.waiting(envelope, initial, retry):
                message = self.refusal(copy)
                self.assertIn("outbox entry", message)
                self.assertIn(self.ident, message)
                self.assertIn(self.pending.path, message)
                self.assertIn("does not match the input awaiting its reply", message)

    def test_run_ended_refuses_an_adapter_outbox_copy_of_the_input_that_differs(self):
        for entry in (ordinary(), dict(ordinary(), run="stream-folder")):
            for label, change in (
                    ("value", {"payload": dict(entry["payload"], count=2)}),
                    ("missing nested key", {"payload": {"count": 1}}),
                    ("bool", {"payload": dict(entry["payload"], count=True)}),
                    ("float", {"payload": dict(entry["payload"], count=1.0)}),
                    ("float version", {"schema_version": 1.0}),
                    ("bool version", {"schema_version": True}),
                    ("time", {"event_time": "2026-10-16T20:00:01Z"}),
                    ("type", {"event_type": kinds.ACCOUNT_SNAPSHOT[0]})):
                with self.subTest(case=label, batch="run" in entry):
                    self.check_mismatch(sent(entry), entry, dict(entry, **change))
            for field in ("event_time", "schema_version"):
                with self.subTest(missing=field, batch="run" in entry):
                    waiting = sent(entry)
                    del waiting[field]
                    self.check_mismatch(waiting, None, dict(entry, **{field: None}))

    def test_run_ended_never_sets_aside_the_waiting_inputs_own_malformed_copy(self):
        for case, envelope, initial, copy in malformed_copies():
            for retry in (False, True):
                with self.subTest(case=case, retry=retry), self.waiting(envelope, initial, retry):
                    message = self.refusal(copy, relay.HandoverRecordInvalid, flag=True)
                    self.assertIn(self.ident, message)
                    self.assertIn("not a retirement as the relay queues one", message)
                    self.assertIn("never set aside", message)

    def test_own_malformed_copy_refusal_does_not_recommend_the_flag(self):
        entry = retirement()
        with self.waiting(sent(entry), entry, False):
            message = self.refusal(dict(entry, run="stream-folder"), relay.HandoverRecordInvalid)
            self.assertNotIn("settle again with", message)
            self.assertIn("never set aside", message)

    def test_set_aside_help_excludes_the_waiting_input(self):
        with contextlib.redirect_stdout(io.StringIO()) as output, self.assertRaises(SystemExit):
            relay.main(["resolve", "--help"])
        self.assertIn("never the waiting input", " ".join(output.getvalue().split()))

    def test_run_ended_refuses_a_stream_copy_whose_envelope_differs(self):
        entry = stream()
        for field, value in (("correlation_id", "other-folder"), ("source", loop.SOURCE),
                             ("configuration_hash", "other-configuration"), ("strategy_version", "other-rules"),
                             ("payload_hash", "other-hash"), ("envelope_version", 1.0), ("causation_id", None)):
            with self.subTest(field=field):
                copy = dict(entry, envelope=dict(entry["envelope"], **{field: value}))
                self.check_mismatch(sent(entry), entry, copy)
        for count in (2, True):
            with self.subTest(count=count):
                payload = dict(entry["payload"], count=count)
                copy = dict(entry, payload=payload, envelope=dict(entry["envelope"], payload=payload))
                self.check_mismatch(sent(entry), entry, copy)

    def test_run_ended_refuses_a_copy_whose_shape_does_not_match_the_source(self):
        entry = stream()
        stripped = {k: v for k, v in entry.items() if k != "envelope"}
        for copy in (stripped, dict(stripped, run="stream-folder")):
            with self.subTest(stream_as_batch="run" in copy):
                self.check_mismatch(sent(entry), entry, copy)
        entry = ordinary()
        wrapped = dict(entry, envelope=dict(sent(entry), sequence=1, recorded_at=STAMP))
        with self.subTest(adapter_as_stream=True):
            self.check_mismatch(sent(entry), entry, wrapped)
        for source in (None, [], "other"):
            for copy in (entry, dict(entry, run="stream-folder"), stream(entry["id"])):
                with self.subTest(source=source, shape=sorted(copy)):
                    waiting = sent(copy)
                    if source is None:
                        del waiting["source"]
                    else:
                        waiting["source"] = source
                    # Isolate source dispatch: even a stream envelope agrees with the damaged input.
                    if "envelope" in copy:
                        copy = dict(copy, envelope=waiting)
                    self.check_mismatch(waiting, None, copy)

    def test_run_ended_refuses_a_batch_shaped_report_on_first_settlement(self):
        for kind in REPORTS:
            entry = ordinary(kind)
            with self.subTest(kind=kind), self.waiting(sent(entry), entry, False):
                message = self.refusal(dict(entry, run="stream-folder"))
                self.assertIn("does not match the input awaiting its reply", message)

    def test_run_ended_checks_numbers_in_the_whole_queued_copy(self):
        for number in (10**400, float("nan"), float("inf"), float("-inf")):
            for retry in (False, True):
                for entry in (ordinary(), dict(ordinary(), run="stream-folder"), stream()):
                    with self.subTest(number=number, shape=sorted(entry), retry=retry), \
                            self.waiting(sent(entry), entry, retry):
                        if "envelope" in entry:
                            # Even fields replaced on send must have readable numbers in the queued copy.
                            copy = dict(entry, envelope=dict(entry["envelope"], sequence=number))
                        else:
                            copy = dict(entry, payload={"rows": [{"price": number}]})
                        message = self.refusal(copy)
                        self.assertIn(self.outbox.path, message)
                        self.assertIn(self.ident, message)
                        self.assertIn("number", message)

    def test_run_ended_refuses_even_a_matching_overflowing_integer(self):
        entry = dict(ordinary(), payload={"price": 10**400})
        for retry in (False, True):
            with self.subTest(retry=retry), self.waiting(sent(entry), None, retry):
                self.assertIn("number", self.refusal(entry))
