"""Saved pending inputs and unreadable broker balances (ADR 0019, docs/manual/ibkr-adapter.md, "The margin ratio")."""
import copy
import json
import unittest
from datetime import datetime, timezone
from decimal import Decimal
from itertools import product
from pathlib import Path

import test_outbox_guard as guard
from account import TOTAL_CASH, Money
from fake_tws import ACCOUNT
from unittest import mock

import outbox_guard
import relay
from snapshot import BROKER_SNAPSHOT_TYPE, AccountReading, reconciliation_record
from test_outbox_guard import AT, SNAPSHOTS, account, reading, snapshot, stage
from urgent_snapshot import ID_SUFFIX

ABSENT = object()
EXCESS = "excess-liquidity"
NET = "net-liquidation"
CHECK_ANY = "check IBKR for any order this input released."
HIDDEN = "xDU1234567"
MASKED = "x<account>"
DIFFER = "the entry and its envelope state different content"


def shown(value):
    """A saved value as a stop shows it: masked, then JSON, then cut to 64 (ADR 0028)."""
    text = relay._NAME_TOKEN.sub(relay._mask_name_token, json.dumps(value))
    return text if len(text) <= 64 else text[:63] + "\u2026"


def reconciliation(ident="r"):
    held = {TOTAL_CASH: Money(Decimal("2500.00"), "USD")}
    values = AccountReading(ACCOUNT, {"SPY": 3}, held, [], frozenset(), datetime(2027, 1, 14, 22, 5, tzinfo=timezone.utc))
    record = reconciliation_record(values, ident)
    return dict(id=ident, event_type=record.event_type, schema_version=record.schema_version, event_time=AT,
                payload=record.payload)


def set_field(item, key, value):
    if value is ABSENT:
        item.pop(key, None)
    else:
        item[key] = value


class StructureCases:
    """Use the same saved records before start and between start and step (docs/manual/ibkr-adapter.md)."""

    fresh = guard.StartTests.fresh
    waiting = guard.StartTests.waiting
    refused = guard.StartTests.refused

    def reject_pending(self, envelope, why):
        self.loop.pending.save(envelope)
        self.reject(f"cannot be judged: {why}", f"pending {self.loop.pending.path}", self.check_orders)

    def test_empty_pending_object_stops_before_any_cleanup(self):
        loop = self.prepare()
        urgent = snapshot("u" + ID_SUFFIX)
        urgent.pop("run")
        loop.outbox.extend([reading(), reconciliation(urgent["id"] + ":account.reconciliation"), urgent])
        self.reject_pending({}, "the pending input states no event type")

    def check_id(self, ident):
        incomplete = snapshot(excess=0)
        incomplete["payload"]["unreadable"] = [EXCESS]
        for entry in (reconciliation(), account(), incomplete, reading()):
            with self.subTest(kind=entry["event_type"], ident=ident):
                self.prepare()
                envelope = self.waiting(entry, record_run=False)
                set_field(envelope, "id", ident)
                self.reject_pending(envelope, "the pending input has no usable ID")

    def test_pending_input_with_no_id(self):
        self.check_id(ABSENT)

    def test_pending_input_without_a_nonempty_text_id(self):
        for ident in (None, "", 5, True, [], {}):
            self.check_id(ident)

    def check_type(self, kind, why):
        for (excess, nl), outbox_shape in product(((40, 100), (1e300, 1e-300)), (False, True)):
            with self.subTest(excess=excess, outbox_shape=outbox_shape, kind=kind):
                self.prepare()
                entry = snapshot(excess=excess, nl=nl)
                envelope = entry if outbox_shape else self.waiting(entry)
                set_field(envelope, "type", kind)
                self.reject_pending(envelope, why)

    def test_pending_input_with_no_event_type(self):
        self.check_type(ABSENT, "the pending input states no event type")

    def test_pending_input_without_a_nonempty_text_event_type(self):
        for kind in (None, "", 5, True, False, [], {}):
            self.check_type(kind, f"the pending input's event type must be non-empty text, not {json.dumps(kind)}")

    def test_unrelated_pending_input_without_an_object_payload(self):
        for payload in (ABSENT, None, [], "x"):
            with self.subTest(payload=payload):
                self.prepare()
                envelope = self.waiting(reconciliation())
                set_field(envelope, "payload", payload)
                self.reject_pending(envelope, "payload must be a JSON object")

    def asked_again(self, entry):
        self.prepare()
        envelope = self.waiting(entry)
        self.advance()
        self.assertEqual([e for e in self.engine.received if e["id"] == envelope["id"]], [envelope])

    def test_well_formed_pending_reconciliation_is_retried(self):
        self.asked_again(reconciliation())

    def test_well_formed_pending_margin_reading_and_snapshot_are_retried(self):
        for entry in (reading(), snapshot()):
            with self.subTest(kind=entry["event_type"]):
                self.asked_again(entry)

    def check_snapshot(self, entry, why=None, token=None):
        """Exercise the two saved copies separately so neither can mask the other (ADR 0019)."""
        for location in ("pending", "outbox"):
            with self.subTest(location=location, version=entry["schema_version"], payload=entry["payload"], token=token):
                loop = self.prepare()
                if location == "pending":
                    self.waiting(entry)
                    path = Path(loop.pending.path)
                else:
                    loop.outbox.append(entry)
                    path = Path(loop.outbox.path)
                if token is not None:
                    path.write_text(path.read_text().replace('"TOKEN"', token))
                if why is None:
                    self.advance()
                    # A passing copy is kept or sent, never dropped (ADR 0019).
                    kept = [e["id"] for e in self.engine.received]
                    if location == "outbox":
                        kept += [e["id"] for e in loop.outbox.load()]
                    self.assertIn(entry["id"], kept)
                else:
                    self.reject(f"cannot be judged: {why}", f"{location} {path}", '"daily"')

    def check_versions(self, names, why, **figures):
        for version, close in SNAPSHOTS:
            entry = snapshot(version=version, close=close)
            entry["payload"].update(unreadable=names, **figures)
            self.check_snapshot(entry, why)

    def test_unknown_unreadable_component(self):
        self.check_versions(["excess"], 'unreadable component "excess" is not recognised')

    def test_value_on_unreadable_excess_liquidity(self):
        for version, close in SNAPSHOTS:
            entry = snapshot(version=version, close=close, excess=1e300, nl=1e-300)
            entry["payload"].update(unreadable=[EXCESS], net_liquidation=1e-300)
            self.check_snapshot(entry, "an unreadable excess liquidity carries no value (excess_liquidity is 1e+300)")

    def test_duplicate_unreadable_component(self):
        self.check_versions([EXCESS, EXCESS], 'unreadable components must be strictly ascending; '
                            '"excess-liquidity" follows "excess-liquidity"', excess_liquidity=0)

    def test_unreadable_balances_out_of_order(self):
        self.check_versions([NET, EXCESS], 'unreadable components must be strictly ascending; '
                            '"excess-liquidity" follows "net-liquidation"',
                            excess_liquidity=0, net_liquidation=0, read_net_liquidation=0)

    def test_unreadable_positions_and_open_orders_out_of_order(self):
        self.check_versions(["positions", "open-orders"], 'unreadable components must be strictly ascending; '
                            '"open-orders" follows "positions"')

    def test_value_on_unreadable_net_liquidation(self):
        for version, close in SNAPSHOTS:
            fields = ["net_liquidation"]
            if version >= 2 and not close:
                fields.append("read_net_liquidation")
            for field in fields:
                entry = snapshot(version=version, close=close, nl=0)
                value = 120 if close else 100
                entry["payload"].update(unreadable=[NET], **{field: value})
                self.check_snapshot(entry, f"an unreadable net liquidation carries no value ({field} is {value})")

    def test_malformed_value_on_unreadable_balance(self):
        tokens = ('"1"', '"0"', "true", "false", "[]", "{}", "NaN", "Infinity", "-Infinity", "1e999", "9" * 400)
        for (version, close), token in product(SNAPSHOTS, tokens):
            for field in ("excess_liquidity", "net_liquidation", "read_net_liquidation"):
                listed = EXCESS if field == "excess_liquidity" else NET
                entry = snapshot(version=version, close=close, nl=100 if listed == EXCESS else 0)
                payload = entry["payload"]
                if listed == NET:
                    payload["net_liquidation"] = 0
                payload.update(unreadable=[listed], **{field: "TOKEN"})
                why = f"an unreadable {listed.replace('-', ' ')} carries no value ({field} is {shown(json.loads(token))})"
                self.check_snapshot(entry, why, token)

    def test_malformed_values_are_shown_masked(self):
        for value in (HIDDEN, [HIDDEN], {"a": HIDDEN}):
            if not isinstance(value, str):  # text is a valid event type
                with self.subTest(value=value, where="event type"):
                    self.prepare()
                    envelope = self.waiting(snapshot())
                    envelope["type"] = value
                    self.loop.pending.save(envelope)
                    with self.assertRaises(relay.OutboxInvalid) as caught:
                        self.advance()
                    self.assertNotIn("DU1234567", str(caught.exception))
                    self.assertIn(shown(value), str(caught.exception))
            with self.subTest(value=value, where="balance"):
                entry = snapshot()
                entry["payload"].update(unreadable=[EXCESS], excess_liquidity=value)
                self.prepare()
                self.loop.outbox.append(entry)
                with self.assertRaises(relay.OutboxInvalid) as caught:
                    self.advance()
                self.assertNotIn("DU1234567", str(caught.exception))
                expected = relay._shown_name(value) if isinstance(value, str) else shown(value)
                self.assertIn(f"(excess_liquidity is {expected})", str(caught.exception))

    def test_outer_entry_must_state_its_envelope_s_json(self):
        """An entry whose two copies differ as JSON is refused: false is not 0 (ADR 0019, fail closed, AGENTS.md)."""
        for outer, inner in ((False, 0), (0, False)):
            with self.subTest(outer=outer, inner=inner):
                loop = self.prepare()
                entry = snapshot("u" + ID_SUFFIX)
                entry.pop("run")
                entry["payload"].update(unreadable=[EXCESS], excess_liquidity=inner)
                entry["envelope"] = guard.fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, entry["id"], AT,
                                                             copy.deepcopy(entry["payload"]), 1)
                entry["payload"]["excess_liquidity"] = outer
                loop.outbox.append(entry)
                self.reject(f"cannot be judged: {DIFFER}", f"outbox {loop.outbox.path}")

    def test_unreadable_must_be_a_list_of_strings(self):
        for names in (None, {}, [1]):
            self.check_versions(names, "unreadable must be a list of strings")

    def test_listed_balances_holding_placeholders_pass(self):
        self.check_versions([], None)
        for names in ([EXCESS, NET], [EXCESS, NET, "open-orders", "positions"]):
            self.check_versions(names, None, excess_liquidity=0, net_liquidation=0, read_net_liquidation=0)
        for version in (1, 2, 3):
            for value in (0, 0.0, -0.0, None, ABSENT):
                entry = snapshot(version=version)
                entry["payload"]["unreadable"] = [EXCESS]
                set_field(entry["payload"], "excess_liquidity", value)
                self.check_snapshot(entry)
            placeholders = (0, -0.0, None, ABSENT)
            for valuation, read in product(placeholders, placeholders if version >= 2 else (ABSENT,)):
                entry = snapshot(version=version)
                entry["payload"]["unreadable"] = [NET]
                set_field(entry["payload"], "net_liquidation", valuation)
                set_field(entry["payload"], "read_net_liquidation", read)
                self.check_snapshot(entry)

    def test_close_requires_a_stated_zero_when_net_is_unreadable(self):
        for version, value in product((2, 3), (ABSENT, None, 0, -0.0)):
            entry = snapshot(version=version, close=True)
            entry["payload"].update(unreadable=[NET], net_liquidation=0)
            set_field(entry["payload"], "read_net_liquidation", value)
            self.check_snapshot(entry, "a close snapshot must state read_net_liquidation" if value in (ABSENT, None)
                                else None)


class StartStructureTests(StructureCases, unittest.TestCase):
    prepare = guard.StartTests.fresh
    reject = guard.StartTests.refused
    check_orders = CHECK_ANY

    def advance(self):
        self.loop.start()

    def test_boolean_placeholder_is_not_reported_as_the_committed_zero(self):
        for committed, saved in ((0, False), (1, True)):
            with self.subTest(committed=committed, saved=saved):
                loop = self.prepare()
                entry = snapshot()
                entry["payload"].update(unreadable=[EXCESS], excess_liquidity=committed)
                self.engine.decide(loop._envelope(copy.deepcopy(entry), relay.read_engine_log(self.site.engine_log)))
                entry["payload"]["excess_liquidity"] = saved
                loop.outbox.append(entry)
                message = self.reject("committed, other content")
                self.assertNotIn("same content", message)

    def test_earlier_run_error_shows_a_damaged_id_masked_on_one_line(self):
        ident = "bad\n" + HIDDEN
        self.prepare()
        envelope = self.waiting(reading(excess=0), record_run=False)
        envelope["id"] = ident
        envelope.pop("recorded_at", None)
        self.loop.pending.save(envelope)
        error = relay.ResolveRefused(f"no run record for {ident}")
        with mock.patch.object(relay, "earlier_run", side_effect=error):
            message = self.reject("the earlier run could not be identified", MASKED, CHECK_ANY)
        self.assertNotIn("DU1234567", message)
        self.assertNotIn("bad\n", message)

    def test_pending_file_without_an_input_object_gets_the_check(self):
        for text in ("null", "[]", "1", '"tick"'):
            with self.subTest(text=text):
                loop = self.prepare()
                Path(loop.pending.path).write_text(text)
                self.reject("not an input object", CHECK_ANY)

    def test_unreadable_pending_file_gets_the_check(self):
        loop = self.prepare()
        Path(loop.pending.path).write_text("{")
        self.reject(loop.pending.path, CHECK_ANY, exception=json.JSONDecodeError)

    def test_staged_entry_whose_copies_differ_is_refused(self):
        """The staged reader does not compare the copies, so the start check does (fail closed, AGENTS.md; ADR 0019)."""
        for change in (dict(excess_liquidity=1e300, net_liquidation=1e-300, read_net_liquidation=1e-300),
                       dict(excess_liquidity=0), dict(market_open=0)):
            with self.subTest(change=change):
                loop = self.prepare()
                entry = snapshot()
                entry.pop("run")
                entry["envelope"] = guard.fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, entry["id"], AT,
                                                             copy.deepcopy(entry["payload"]), 1)
                entry["payload"].update(change)
                stage(loop, [entry])
                self.reject(f"cannot be judged: {DIFFER}", f"staged {loop.delivery.staged.path} line 1")

    def test_staged_entry_whose_copies_agree_passes(self):
        loop = self.prepare()
        entry = snapshot()
        entry.pop("run")
        entry["envelope"] = guard.fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, entry["id"], AT,
                                                     copy.deepcopy(entry["payload"]), 1)
        stage(loop, [entry])
        self.assertEqual(outbox_guard.start_refusals(loop.pending, loop.outbox, loop.delivery)[0], [])

    def test_staged_entry_missing_fields_on_both_copies_is_refused(self):
        """A field absent from either copy is a difference, so resume refuses rather than striking (fail closed, AGENTS.md)."""
        loop = self.prepare()
        kept = snapshot("tail")
        stage(loop, [{"id": "tail", "envelope": {"id": "tail"}}])
        loop.outbox.append(kept)
        self.reject(f"cannot be judged: {DIFFER}", f"staged {loop.delivery.staged.path} line 1")
        self.assertEqual([e["id"] for e in loop.outbox.load()], ["tail"])

    def test_copies_that_cannot_be_written_as_json_differ(self):
        """A non-finite value the adapter's writers refuse (relay._canonical) counts as differing (fail closed, AGENTS.md)."""
        entry = snapshot()
        entry.pop("run")
        entry["envelope"] = guard.fixtures._envelope(BROKER_SNAPSHOT_TYPE, 2, entry["id"], AT,
                                                     copy.deepcopy(entry["payload"]), 1)
        self.assertIsNone(outbox_guard._problem(entry, "staged"))
        # As decoded, 1e400 beside Infinity: both read back as inf.
        entry["payload"]["note"] = entry["envelope"]["payload"]["note"] = float("inf")
        self.assertEqual(outbox_guard._problem(entry, "staged"), f"cannot be judged: {DIFFER}")

    def test_deeply_nested_pending_file_gets_the_check(self):
        """A decoder RecursionError stops with its own type, the check-IBKR line and the do-not-edit line."""
        self.prepare()
        deep = RecursionError("maximum recursion depth exceeded while decoding a JSON array")
        with mock.patch.object(relay.PendingInput, "load", side_effect=deep), \
                self.assertRaises(RecursionError) as caught:
            self.loop.start()
        for word in (CHECK_ANY, guard.STOP):
            self.assertIn(word, str(caught.exception))

    def test_pending_reader_failure_of_any_kind_gets_the_check(self):
        """A pending file the reader cannot load stops with its own error type and the check-IBKR line."""
        loop = self.prepare()
        Path(loop.pending.path).write_text('{"id": %s}' % ("9" * 5000))
        self.reject(CHECK_ANY, exception=ValueError)
        self.prepare()
        denied = PermissionError(13, "Permission denied", "/x/pending.json")
        with mock.patch.object(relay.PendingInput, "load", side_effect=denied), \
                self.assertRaises(PermissionError) as caught:
            self.loop.start()
        for word in (CHECK_ANY, guard.STOP):
            self.assertIn(word, str(caught.exception))
        self.assertEqual(caught.exception.errno, 13)
        # The restated stop chains the reader's own error, its filename and traceback.
        self.assertIs(caught.exception.__cause__, denied)

    def test_staged_value_on_unreadable_excess_liquidity(self):
        loop = self.prepare()
        entry = snapshot(excess=1e300, nl=1e-300)
        entry["payload"]["unreadable"] = [EXCESS]
        stage(loop, [entry])
        self.reject("cannot be judged: an unreadable excess liquidity carries no value (excess_liquidity is 1e+300)",
                    f"staged {loop.delivery.staged.path} line 1")


class RunningStructureTests(StructureCases, unittest.TestCase):
    prepare = guard.RunningTests.started
    reject = guard.RunningTests.stopped
    check_orders = guard.CHECK_PENDING

    def advance(self):
        self.loop.step()
