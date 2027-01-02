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


def stream(ident="stream:one", kind=kinds.SESSION_CLOSED, **fields):
    entry = dict(ordinary(kind), id=ident, **fields)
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
    settlement = test_relay.RunLogsTests.settlement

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

    def refusal(self, copy, error=relay.ResolveRefused, flag=False, preceding=()):
        self.outbox._write_text(json.dumps([*preceding, copy]), self.outbox.path)
        return self.check_refused(error, flag)

    def check_refused(self, error=relay.ResolveRefused, flag=False):
        before = self.files()
        with self.assertRaises(error) as caught:
            self.resolve(flag)
        self.assertEqual(self.files(), before)
        self.assertFalse(Path(self.outbox.set_aside_path).exists())
        return str(caught.exception)

    @contextlib.contextmanager
    def historical(self, envelope, copy, retry):
        with self.waiting(envelope, copy, False):
            if retry:
                # An earlier build could settle a malformed input before clearing the pending file.
                self.pending.record_run_ended(self.settlement(input=envelope, run="earlier"))
            yield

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
                # The envelope's hash attests the payload's original key order (ADR 0017).
                reordered["envelope"] = dict(reversed(entry["envelope"].items()))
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
        setup = self.historical if initial is None and envelope.get("source") == kinds.SOURCE else self.waiting
        for retry in (False, True):
            with self.subTest(retry=retry), setup(envelope, initial, retry):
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

    def test_run_ended_requires_send_fields_in_both_stream_envelopes(self):
        entry = stream()
        missing = object()
        for field, values in (("sequence", (missing, None, True, 1.0, "1", 0, -1, 2 ** 64)),
                              ("recorded_at", (missing, None, "", 1, "2026-02-30T20:00:00Z"))):
            for value in values:
                for side in ("queued", "pending"):
                    with self.subTest(field=field, value=value, side=side):
                        waiting = sent(entry)
                        copy = dict(entry, envelope=dict(entry["envelope"]))
                        damaged = waiting if side == "pending" else copy["envelope"]
                        if value is missing:
                            del damaged[field]
                        else:
                            damaged[field] = value
                        if side == "pending" and field == "recorded_at":
                            # The earlier-log walk already needs a readable pending time, even without a copy.
                            with self.waiting(waiting, entry, False):
                                self.assertIn("recorded_at", self.refusal(copy))
                        else:
                            self.check_mismatch(waiting, entry if side == "queued" else None, copy)

    def test_run_ended_accepts_the_largest_stream_sequence_on_either_side(self):
        entry = stream()
        for side in ("queued", "pending"):
            waiting = sent(entry)
            copy = dict(entry, envelope=dict(entry["envelope"]))
            envelope = waiting if side == "pending" else copy["envelope"]
            envelope["sequence"] = 2 ** 64 - 1
            with self.subTest(side=side):
                self.check_success(waiting, copy, True)

    def test_run_ended_requires_a_supported_market_data_kind_even_without_a_queued_copy(self):
        for kind in (kinds.RECONCILIATION, (kinds.SESSION_CLOSED[0], True),
                     (kinds.SESSION_CLOSED[0], 1.0), (kinds.SESSION_CLOSED[0], 99)):
            entry = stream(kind=kind)
            waiting = sent(entry)
            for retry in (False, True):
                for copy in (None, entry):
                    with self.subTest(kind=kind, retry=retry, queued=copy is not None), \
                            self.historical(waiting, copy, retry):
                        message = self.check_refused()
                        self.assertIn(self.ident, message)
                        self.assertIn(self.pending.path, message)
                        if copy is None:
                            self.assertIn("unsupported market-data kind", message)
                        else:
                            self.assertIn("does not match the input awaiting its reply", message)

    def test_run_ended_requires_a_stream_timestamp_even_if_the_session_date_is_readable(self):
        entry = stream()
        waiting = dict(sent(entry), recorded_at="2026-10-16 20:00:00Z")
        self.check_mismatch(waiting, None, entry)

    def test_run_ended_checks_stream_metadata_without_a_queued_copy(self):
        waiting = sent(stream())
        for field, value in (("extra", None), ("correlation_id", ""), ("envelope_version", True),
                             ("envelope_version", 99), ("sequence", 0), ("sequence", -1), ("sequence", 2 ** 64),
                             ("event_time", None), ("recorded_at", "2026-10-16 20:00:00Z"), ("payload_hash", "bad")):
            for retry in (False, True):
                with self.subTest(field=field, value=value, retry=retry), \
                        self.historical(dict(waiting, **{field: value}), None, retry):
                    message = self.check_refused()
                    self.assertIn(self.ident, message)
                    self.assertIn(self.pending.path, message)

    def test_run_ended_refuses_a_stream_id_reserved_for_the_extra_snapshot(self):
        # Only the adapter's extra full snapshot ends its IDs so
        # (docs/manual/market-data.md, "A file the adapter would refuse").
        for suffix in kinds.URGENT_SNAPSHOT_ID_SUFFIXES:
            entry = stream(ident="stream:one" + suffix)
            for queued in (None, entry):
                for retry in (False, True):
                    with self.subTest(suffix=suffix, queued=queued is not None, retry=retry), \
                            self.historical(sent(entry), queued, retry):
                        self.check_refused()

    def test_run_ended_requires_a_stream_payload_object_even_with_its_own_hash(self):
        for retry in (False, True):
            with self.subTest(retry=retry), self.historical(sent(stream(payload=[])), None, retry):
                self.check_refused()

    def test_run_ended_refuses_matching_wrong_stream_hashes_before_setting_aside(self):
        entry = stream()
        entry["envelope"]["payload_hash"] = "0" * 64
        for retry in (False, True):
            for queued in (False, True):
                with self.subTest(retry=retry, queued=queued), self.historical(sent(entry), None, retry):
                    entries = [dict(retirement(), run="stream-folder")]
                    if queued:
                        entries.append(entry)
                    self.outbox._write_text(json.dumps(entries), self.outbox.path)
                    self.check_refused(flag=True)

    def test_run_ended_checks_each_stream_hash_in_payload_key_order(self):
        entry = stream()
        reordered = dict(entry["envelope"], payload=dict(reversed(entry["payload"].items())))
        self.check_mismatch(sent(entry), entry, dict(entry, envelope=reordered))
        self.check_mismatch(sent(dict(entry, envelope=reordered)), None, entry)

    def test_run_ended_refuses_reordered_payload_on_reread_before_recording_or_clearing(self):
        entry = stream()
        waiting = sent(entry)
        reordered = dict(waiting, payload=dict(reversed(waiting["payload"].items())))
        changed = json.dumps(reordered, separators=(",", ":")).encode()
        for clearing, queued in ((False, False), (False, True), (True, False)):
            with self.subTest(clearing=clearing, queued=queued), self.waiting(waiting, None, retry=clearing):
                if clearing:
                    # The settlement already stands and the outbox is empty (docs/manual/redelivery.md).
                    Path(self.outbox.lock_path).touch()
                else:
                    entries = [dict(retirement(), run="stream-folder")]
                    if queued:
                        entries.append(entry)
                    self.outbox._write_text(json.dumps(entries), self.outbox.path)
                path = Path(self.pending.path)
                expected = self.files()
                expected[path.name] = (path.stat().st_ino, changed)
                original = self.pending.load_for_owner

                def read(*args, **kwargs):
                    if load.call_count == (4 if clearing else 3):
                        path.write_bytes(changed)
                    return original(*args, **kwargs)

                error = relay.SettledNotCleared if clearing else relay.ResolveRefused
                with mock.patch.object(self.pending, "load_for_owner", side_effect=read) as load:
                    with self.assertRaises(error) as caught:
                        self.resolve(flag=True)
                self.assertIn(self.ident, str(caught.exception))
                self.assertIn("is settled" if clearing else "input changed while being read", str(caught.exception))
                self.assertEqual(self.files(), expected)

    def test_run_ended_refuses_even_a_line_ending_change_on_reread(self):
        with self.waiting(sent(ordinary()), None, False):
            path = Path(self.pending.path)
            raw = path.read_bytes()
            path.write_bytes(raw + b"\n")
            expected = self.files()
            expected[path.name] = (path.stat().st_ino, raw + b"\r\n")
            with mock.patch.object(self.pending, "refusal", side_effect=lambda: path.write_bytes(raw + b"\r\n")):
                with self.assertRaisesRegex(relay.ResolveRefused, "input changed while being read"):
                    self.resolve()
            self.assertEqual(self.files(), expected)

    def test_run_ended_refuses_the_zero_instant_in_stream_times(self):
        for zero in ("0001-01-01T00:00:00Z", "0001-01-01T01:00:00.000000000+01:00"):
            with self.subTest(event_time=zero):
                entry = stream(event_time=zero)
                self.check_mismatch(sent(entry), None, entry)
            with self.subTest(queued_recorded_at=zero):
                entry = stream()
                self.check_mismatch(sent(entry), entry, dict(entry, envelope=dict(entry["envelope"], recorded_at=zero)))
            for retry in (False, True):
                with self.subTest(pending_recorded_at=zero, retry=retry), \
                        self.historical(dict(sent(stream()), recorded_at=zero), None, retry):
                    self.check_refused()

    def test_run_ended_refuses_a_fill_or_cancellation_disguised_as_market_data(self):
        for kind, payload in ((kinds.TARGET_WEIGHT_FILL, test_relay.fill_payload("e.1.01", "synthetic")),
                              (kinds.ORDER_LIFECYCLE_LIMIT, {"client_order_id": "tw-1", "status": "canceled"})):
            copy = stream(kind=kind, payload=payload)
            for initial in (None, copy):
                with self.subTest(kind=kind, queued=initial is not None), self.waiting(sent(copy), initial, False):
                    message = self.check_refused()
                    self.assertIn("unsupported market-data kind" if initial is None else
                                  "does not match the input awaiting its reply", message)

    def test_run_ended_requires_stream_fields_even_when_both_copies_agree(self):
        for field in ("correlation_id", "configuration_hash", "strategy_version", "payload_hash", "envelope_version"):
            with self.subTest(missing=field):
                copy = stream()
                del copy["envelope"][field]
                self.check_mismatch(sent(copy), None, copy)
        for field in ("correlation_id", "configuration_hash", "strategy_version"):
            with self.subTest(empty=field):
                copy = stream()
                copy["envelope"][field] = ""
                self.check_mismatch(sent(copy), None, copy)

    def test_run_ended_refuses_matching_stream_envelopes_with_invalid_metadata(self):
        for field, values in (("envelope_version", (True, 1.0, 99)),
                              ("event_time", (None, "2026-02-30T20:00:00Z", "2026-10-16T20:00:00")),
                              ("payload_hash", (None, "a" * 63, "G" * 64))):
            for value in values:
                with self.subTest(field=field, value=value):
                    copy = stream()
                    copy["envelope"][field] = value
                    if field == "event_time":
                        copy[field] = value
                    self.check_mismatch(sent(copy), None, copy)

    def test_run_ended_refuses_a_rounded_amount_even_without_a_queued_copy(self):
        for entry in (dict(ordinary(), payload={"amount": 0.005}), stream(payload={"amount": 0.005})):
            for retry in (False, True):
                for side in ("pending", "outbox", "pending alone"):
                    initial = None if side == "pending alone" else entry
                    with self.subTest(shape=sorted(entry), retry=retry, side=side), \
                            self.waiting(sent(entry), initial, retry):
                        path = Path(self.outbox.path if side == "outbox" else self.pending.path)
                        raw = path.read_bytes()
                        self.assertIn(b"0.005", raw)
                        path.write_bytes(raw.replace(b"0.005", b"0.0049999999999999999999"))
                        message = self.check_refused()
                        self.assertIn(str(path), message)
                        self.assertIn(self.ident, message)
                        self.assertIn("number", message)

    def test_run_ended_accepts_equivalent_decimal_text_in_the_waiting_copy(self):
        entry = dict(ordinary(), payload={"amount": 0.005})
        for retry in (False, True):
            with self.subTest(retry=retry), self.waiting(sent(entry), entry, retry):
                path = Path(self.outbox.path)
                path.write_bytes(path.read_bytes().replace(b"0.005", b"5.00e-3"))
                self.assertEqual(self.resolve(), [])
                self.check_record(sent(entry))
                self.assertEqual(self.outbox.load(), [])
                self.assertFalse(Path(self.pending.path).exists())

    def test_run_ended_checks_the_waiting_copy_before_setting_aside_another_retirement(self):
        malformed = dict(retirement(), run="stream-folder")
        for entry in (ordinary(), stream()):
            for retry in (False, True):
                for count, reason in ((2, "does not match"), (float("inf"), "non-finite")):
                    with self.subTest(shape=sorted(entry), retry=retry, count=count), \
                            self.waiting(sent(entry), entry, retry):
                        copy = dict(entry, payload=dict(entry["payload"], count=count))
                        if "envelope" in entry:
                            copy["envelope"] = dict(entry["envelope"], payload=copy["payload"])
                        message = self.refusal(copy, flag=True, preceding=[malformed])
                        self.assertIn(self.ident, message)
                        self.assertIn(reason, message)

    def test_run_ended_keeps_duplicate_and_underflow_refusals_on_both_sides(self):
        entry = dict(ordinary(), payload={"amount": 0.005})
        for replacement, reason in ((b'0.005,"amount":0.005', "twice"), (b"1e-400", "reads as zero")):
            for side in ("pending", "outbox"):
                with self.subTest(reason=reason, side=side), self.waiting(sent(entry), entry, True):
                    path = Path(self.pending.path if side == "pending" else self.outbox.path)
                    path.write_bytes(path.read_bytes().replace(b"0.005", replacement))
                    self.assertIn(reason, self.check_refused(relay.OutboxInvalid))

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
