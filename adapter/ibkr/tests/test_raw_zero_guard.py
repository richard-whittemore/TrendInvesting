"""Saved margin inputs: a nonzero number that reads as zero, folded envelope names and staged repeats.

The loaders of the outbox, the pending input and the staged batch refuse a
number token whose mantissa holds a nonzero digit but whose float is zero,
and an embedded envelope whose field names fold together, before anything
judges, strikes, moves or sends (fail closed, AGENTS.md; ADR 0019; ADR 0027;
docs/manual/ibkr-adapter.md, "The margin ratio").
"""

import json
import os
import sys
import tempfile
import unittest
from pathlib import Path

tests_dir = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(tests_dir))

import delivery  # noqa: E402
import relay  # noqa: E402
from relay import Outbox, OutboxInvalid, PendingInput  # noqa: E402

SNAP = {"excess_liquidity": 5.0, "net_liquidation": 10.0}


def entry(eid="e-1", payload=None, envelope=False, run=None):
    payload = dict(SNAP) if payload is None else payload
    e = {"id": eid, "event_type": "broker.snapshot", "schema_version": 1, "event_time": "2026-12-24T21:00:00Z",
         "payload": payload}
    if envelope:
        e["envelope"] = {"id": eid, "type": "broker.snapshot", "schema_version": 1,
                         "event_time": "2026-12-24T21:00:00Z", "payload": payload, "correlation_id": run}
    return e


def raw(value_text, obj):
    """obj's JSON with the placeholder number 5.0 written as value_text."""
    return json.dumps(obj, separators=(",", ":")).replace("5.0", value_text)


UNDERFLOWS = ("1e-400", "-1e-400", "1.5E-999", "0.0000000000000000000000000000000000000000001e-300")
ZEROS = ("0", "-0", "0.0", "-0.0", "0.00", "0e5", "-0e-400")


class NumberRule(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.path = os.path.join(self.dir, "pending.json")

    def test_outbox_refuses_a_nonzero_number_reading_as_zero_and_leaves_the_file_byte_identical(self):
        outbox = Outbox(self.path + ".outbox")
        for token in UNDERFLOWS:
            with self.subTest(token=token):
                Path(outbox.path).write_text("[" + raw(token, entry()) + "]")
                before = Path(outbox.path).read_bytes()
                for act in (outbox.load, outbox.load_texts, lambda: outbox.extend([entry("e-2")]),
                            lambda: outbox.append_once(entry("e-2")), lambda: outbox.strike_all(["e-1"])):
                    with self.assertRaisesRegex(OutboxInvalid, r"outbox states the number [^,]+, which reads as zero"):
                        act()
                    self.assertEqual(Path(outbox.path).read_bytes(), before)

    def test_a_long_token_is_cut_with_a_mark_and_its_full_length(self):
        outbox = Outbox(self.path + ".outbox")
        token = "0." + "0" * 60 + "1e-400"
        Path(outbox.path).write_text("[" + raw(token, entry()) + "]")
        with self.assertRaises(OutboxInvalid) as ctx:
            outbox.load()
        message = str(ctx.exception)
        self.assertNotIn("1e-400", message)
        self.assertIn("\u2026 ({} characters)".format(len(token)), message)

    def test_outbox_names_the_token_in_the_refusal(self):
        outbox = Outbox(self.path + ".outbox")
        Path(outbox.path).write_text("[" + raw("1e-400", entry()) + "]")
        with self.assertRaisesRegex(OutboxInvalid, r"outbox states the number 1e-400, which reads as zero"):
            outbox.load()

    def test_pending_refuses_a_nonzero_number_reading_as_zero_as_outbox_invalid(self):
        pending = PendingInput(self.path)
        for token in UNDERFLOWS:
            with self.subTest(token=token):
                Path(self.path).write_text(raw(token, {"type": "account.snapshot", "payload": {"settled_cash": 5.0}}))
                with self.assertRaisesRegex(OutboxInvalid, r"pending\.json states the number [^,]+, which reads as "
                                            "zero"):
                    pending.load()

    def test_any_number_in_any_entry_is_ruled_not_only_margin_fields(self):
        outbox = Outbox(self.path + ".outbox")
        Path(outbox.path).write_text("[" + raw("1e-400", entry(payload={"rows": [{"quantity": 5.0}]})) + "]")
        with self.assertRaises(OutboxInvalid):
            outbox.load()

    def test_genuine_zeros_and_other_numbers_are_read_as_today(self):
        outbox, pending = Outbox(self.path + ".outbox"), PendingInput(self.path)
        for token in ZEROS + ("1e-320", "1e400", "0.1", "-2.5e3"):
            with self.subTest(token=token):
                Path(outbox.path).write_text("[" + raw(token, entry()) + "]")
                self.assertEqual(outbox.load()[0]["payload"]["excess_liquidity"], json.loads(token))
                Path(self.path).write_text(raw(token, {"payload": {"x": 5.0}}))
                self.assertEqual(pending.load()["payload"]["x"], json.loads(token))


class EnvelopeNames(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.path = os.path.join(self.dir, "pending.json.outbox")

    def folded(self, name, variant):
        text = json.dumps(entry(envelope=True, run="r-1"), separators=(",", ":"))
        value = json.dumps(entry(envelope=True)["envelope"][name], separators=(",", ":"))
        return text.replace('"envelope":{', '"envelope":{' + '"' + variant + '":' + value + ',', 1)

    def test_outbox_refuses_envelope_names_that_fold_together_naming_the_name_byte_identical(self):
        outbox = Outbox(self.path)
        for name, variant in (("type", "Type"), ("payload", "Payload"), ("schema_version", "Schema_Version"),
                              ("id", "ID")):
            with self.subTest(variant=variant):
                Path(self.path).write_text("[" + self.folded(name, variant) + "]")
                before = Path(self.path).read_bytes()
                for act in (outbox.load, lambda: outbox.extend([entry("e-2")]),
                            lambda: outbox.append_once(entry("e-2"))):
                    with self.assertRaisesRegex(OutboxInvalid, r"element 1's envelope states \"(?i:{})\" more than "
                                                "once under the engine's case-insensitive match".format(name)):
                        act()
                    self.assertEqual(Path(self.path).read_bytes(), before)

    def test_outbox_refuses_to_record_an_entry_whose_envelope_names_fold(self):
        outbox = Outbox(self.path)
        bad = entry(envelope=True, run="r-1")
        bad["envelope"]["Type"] = "broker.snapshot"
        for act in (lambda: outbox.extend([bad]), lambda: outbox.append_once(bad)):
            with self.assertRaises(ValueError):
                act()
            self.assertFalse(Path(self.path).exists())

    def test_extend_words_a_folded_new_entry_as_a_refused_input_naming_the_field(self):
        outbox = Outbox(self.path)
        Path(self.path).write_text("[" + json.dumps(entry("e-0"), separators=(",", ":")) + "]")
        before = Path(self.path).read_bytes()
        bad = entry(envelope=True, run="r-1")
        bad["envelope"]["Type"] = "broker.snapshot"
        with self.assertRaises(OutboxInvalid) as ctx:
            outbox.extend([entry("e-2"), bad])
        message = str(ctx.exception)
        self.assertRegex(message, r"^an input for .*outbox")
        self.assertIn("states \"type\" more than once", message.lower())
        self.assertTrue(message.endswith("nothing was recorded"), message)
        self.assertNotIn("element", message)
        self.assertEqual(Path(self.path).read_bytes(), before)

    def test_extend_checks_a_folded_entry_given_as_a_one_shot_iterator(self):
        outbox = Outbox(self.path)
        Path(self.path).write_text("[" + json.dumps(entry("e-0"), separators=(",", ":")) + "]")
        before = Path(self.path).read_bytes()
        bad = entry(envelope=True, run="r-1")
        bad["envelope"]["Type"] = "broker.snapshot"
        with self.assertRaises(OutboxInvalid) as ctx:
            outbox.extend(e for e in [entry("e-2"), bad])
        self.assertIn("states \"type\" more than once", str(ctx.exception).lower())
        self.assertEqual(Path(self.path).read_bytes(), before)


class StagedScan(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.batch = delivery.StagedBatch(os.path.join(self.dir, "staged"))

    def staged(self, text):
        return self.batch.write([text])

    def test_staged_line_with_an_underflowing_number_refused_at_start_and_read(self):
        for payload in (dict(SNAP), {"rows": [{"close": 5.0}]}):
            with self.subTest(payload=payload):
                rec = self.staged(raw("1e-400", entry(payload=payload, envelope=True, run="r-1")))
                before = Path(self.batch.path).read_bytes()
                with self.assertRaisesRegex(delivery.DeliveryRecordInvalid, "line 1 states the number 1e-400, which "
                                            "reads as zero"):
                    self.batch.read(rec, "r-1", 0, 1)
                with self.assertRaisesRegex(delivery.DeliveryRecordInvalid, "line 1 states the number 1e-400"):
                    self.batch.ids(rec, "r-1")
                self.assertEqual(Path(self.batch.path).read_bytes(), before)

    def test_staged_envelope_names_that_fold_together_refused_by_the_scan_naming_the_name(self):
        text = json.dumps(entry(envelope=True, run="r-1"), separators=(",", ":")).replace(
            '"envelope":{', '"envelope":{"Type":"broker.snapshot",', 1)
        rec = self.staged(text)
        with self.assertRaisesRegex(delivery.DeliveryRecordInvalid, "line 1's envelope states \"(?i:type)\" more than "
                                    "once under the engine's case-insensitive match"):
            self.batch.read(rec, "r-1", 0, 1)

    def test_staged_line_repeating_a_key_exactly_refused_by_the_scan(self):
        text = json.dumps(entry(envelope=True, run="r-1"), separators=(",", ":")).replace(
            '"excess_liquidity":5.0', '"excess_liquidity":5.0,"excess_liquidity":0.0')
        rec = self.staged(text)
        with self.assertRaisesRegex(delivery.DeliveryRecordInvalid, 'line 1 states the field "excess_liquidity" '
                                    'twice'):
            self.batch.read(rec, "r-1", 0, 1)

    def test_staged_genuine_zero_is_read(self):
        rec = self.staged(raw("-0.0", entry(envelope=True, run="r-1")))
        self.assertEqual(self.batch.read(rec, "r-1", 0, 1)[0]["payload"]["excess_liquidity"], -0.0)



class HandoverReadsUnchanged(unittest.TestCase):
    """The number rule is the three saved-input loaders' only; the handover side files read as before.

    A never-sent last line cut short is dropped by the repair as torn, never
    refused as a number, so no settlement evidence is lost to the rule
    (docs/manual/redelivery.md; docs/manual/ibkr-adapter.md, "The margin ratio").
    """

    def setUp(self):
        self.pending = PendingInput(os.path.join(tempfile.mkdtemp(), "pending.json"))

    def test_a_torn_never_sent_line_holding_an_underflowing_number_is_still_dropped_as_torn(self):
        torn = '{"input_id": "i-1", "quantity": 1e-400'
        Path(self.pending.never_sent_path).write_text(torn)
        self.assertEqual(self.pending.read_never_sent(repair=True), ([], torn))

    def test_a_decision_holding_an_underflowing_number_is_read_as_before(self):
        line = '{"client_order_id": "c-1", "decision": "%s", "note": 1e-400}\n'
        decision = sorted(relay.RECORDED_DECISIONS)[0]
        Path(self.pending.decisions_path).write_text(line % decision)
        self.assertEqual(self.pending.decisions(), [dict(client_order_id="c-1", decision=decision, note=0.0)])


if __name__ == "__main__":
    unittest.main()
