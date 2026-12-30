"""Saved pending inputs and unreadable broker balances (ADR 0019, docs/manual/ibkr-adapter.md, "The margin ratio")."""
import json
import unittest
import unittest.mock
from datetime import datetime, timezone
from decimal import Decimal
from itertools import product
from pathlib import Path

import test_outbox_guard as guard
from account import TOTAL_CASH, Money
from fake_tws import ACCOUNT
import outbox_guard
import relay
from snapshot import AccountReading, reconciliation_record
from test_outbox_guard import AT, SNAPSHOTS, account, reading, snapshot, stage
from urgent_snapshot import ID_SUFFIX

ABSENT = object()
EXCESS = "excess-liquidity"
NET = "net-liquidation"
CHECK_ANY = "check IBKR for any order this input released."
HIDDEN = "xDU1234567"


def shown(value):
    """A saved value as a stop shows it: a number as its JSON, anything else masked, then cut to 40 (ADR 0028)."""
    text = json.dumps(value)
    if not (value is None or isinstance(value, (bool, int, float))):
        text = relay._NAME_TOKEN.sub(relay._mask_name_token, text)
    return text if len(text) <= 40 else text[:39] + "\u2026"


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

    def test_unrelated_outbox_entry_without_an_object_payload(self):
        for payload in (ABSENT, None, [], "x"):
            with self.subTest(payload=payload):
                # The outbox's reader refuses the file before any entry is judged.
                loop = self.prepare()
                entry = reconciliation("daily")
                set_field(entry, "payload", payload)
                Path(loop.outbox.path).write_text(json.dumps([entry]))
                self.reject(f"{loop.outbox.path} is not a list of inputs")

    def test_a_judged_field_stated_in_another_case(self):
        """The engine matches a field name in any case (encoding/json), so another spelling is refused (AGENTS.md)."""
        cases = []
        for version, close in SNAPSHOTS:
            entry = snapshot(version=version, close=close)
            del entry["payload"]["unreadable"]
            entry["payload"]["Unreadable"] = ["excess"]
            cases.append((entry, "Unreadable", "unreadable"))
            entry = snapshot(version=version, close=close)
            entry["payload"]["unreadable"] = [EXCESS]
            del entry["payload"]["excess_liquidity"]
            entry["payload"]["Excess_Liquidity"] = 1e300
            cases.append((entry, "Excess_Liquidity", "excess_liquidity"))
        entry = reading("daily")
        entry["payload"]["NET_LIQUIDATION"] = 1
        cases.append((entry, "NET_LIQUIDATION", "net_liquidation"))
        entry = account("daily")
        entry["payload"]["Total_Cash"] = 1
        cases.append((entry, "Total_Cash", "total_cash"))
        for entry, key, field in cases:
            self.check_snapshot(entry, f'{field} is stated in another case, as "{key}"')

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

    def test_a_figure_on_an_unreadable_balance_is_shown_as_itself(self):
        """A number is not a name: the account-number mask never hides the figure refused (ADR 0028)."""
        for version, close in SNAPSHOTS:
            entry = snapshot(version=version, close=close)
            entry["payload"].update(unreadable=[EXCESS], excess_liquidity=25000.5)
            self.check_snapshot(entry, "an unreadable excess liquidity carries no value (excess_liquidity is 25000.5)")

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
        # Lowercase letters survive masking. The 40-character limit includes
        # the opening quote and the ellipsis (adapter manual, "The margin ratio").
        for value, expected in ((HIDDEN, '"x<account>"'), ([HIDDEN], '["x<account>"]'),
                                ({"a": HIDDEN}, '{"a": "x<account>"}'),
                                (HIDDEN + "x" * 48, '"x<account>' + "x" * 28 + "\u2026")):
            with self.subTest(value=value, where="schema version"):
                entry = snapshot()
                entry["schema_version"] = value
                self.prepare()
                self.loop.outbox.append(entry)
                with self.assertRaises(relay.OutboxInvalid) as caught:
                    self.advance()
                self.assertNotIn("DU1234567", str(caught.exception))
                self.assertIn(f"unknown schema_version {expected} for", str(caught.exception))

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

    def test_staged_value_on_unreadable_excess_liquidity(self):
        loop = self.prepare()
        entry = snapshot(excess=1e300, nl=1e-300)
        entry["payload"]["unreadable"] = [EXCESS]
        stage(loop, [entry])
        self.reject("cannot be judged: an unreadable excess liquidity carries no value (excess_liquidity is 1e+300)",
                    f"staged {loop.delivery.staged.path} line 1")


    def test_staged_unrelated_entry_without_an_object_payload(self):
        for payload in (ABSENT, None, [], "x"):
            with self.subTest(payload=payload):
                loop = self.prepare()
                entry = reconciliation("daily")
                set_field(entry, "payload", payload)
                stage(loop, [entry])
                # The staged read refuses a line that is not a whole outbox
                # entry before any judging (docs/manual/market-data.md).
                self.reject(f"the staged batch {loop.delivery.staged.path} cannot be read: "
                            "line 1 is not an outbox entry",
                            exception=guard.delivery.DeliveryRecordInvalid)


class RunningStructureTests(StructureCases, unittest.TestCase):
    prepare = guard.RunningTests.started
    reject = guard.RunningTests.stopped
    check_orders = guard.CHECK_PENDING

    def advance(self):
        self.loop.step()

    def test_stop_with_an_unshowable_event_type_keeps_its_lines(self):
        """A value json cannot encode still leaves the check-IBKR and do-not-edit lines (ADR 0028)."""
        self.prepare()
        deep = []
        for _ in range(100000):
            deep = [deep]
        envelope = self.waiting(snapshot())
        envelope["type"] = deep
        with unittest.mock.patch.object(relay.PendingInput, "load", return_value=envelope), \
                self.assertRaises(relay.OutboxInvalid) as caught:
            self.loop.step()
        message = str(caught.exception)
        for word in (guard.CHECK_PENDING, guard.STOP, "event type must be non-empty text"):
            self.assertIn(word, message)


class ShownValueTests(unittest.TestCase):
    def test_numbers_are_shown_as_themselves_and_text_stays_masked(self):
        for value, text in ((25000.5, "25000.5"), (123456, "123456"), (-0.0, "-0.0"), (True, "true"), (None, "null")):
            self.assertEqual(outbox_guard._shown_value(value), text)
        for value in (HIDDEN, [HIDDEN], {"a": HIDDEN}, {HIDDEN: 1}):
            self.assertNotIn("1234567", outbox_guard._shown_value(value))
            self.assertIn("<account>", outbox_guard._shown_value(value))

    def test_a_shown_value_is_cut_at_40(self):
        """The ratified refusal texts show a value's JSON cut at 40 characters."""
        for value in ("x" * 100, ["x" * 100], {"x" * 100: 1}, int("9" * 400)):
            shown_value = outbox_guard._shown_value(value)
            self.assertEqual(len(shown_value), 40)
            self.assertTrue(shown_value.endswith("\u2026"))
        self.assertEqual(outbox_guard._shown_value("x" * 38), json.dumps("x" * 38))

    def test_a_value_that_cannot_be_encoded_is_shown_bounded(self):
        """Showing a refused value never raises, so the stop keeps its check-IBKR and do-not-edit lines."""
        deep = []
        for _ in range(100000):
            deep = [deep]
        circular = []
        circular.append(circular)
        self.assertLessEqual(len(outbox_guard._shown_value(deep)), 40)
        self.assertIn("cannot be shown", outbox_guard._shown_value(circular))
        deeper = RecursionError("maximum recursion depth exceeded while encoding a JSON object")
        with unittest.mock.patch.object(outbox_guard.json, "dumps", side_effect=deeper):
            self.assertEqual(outbox_guard._shown_value([HIDDEN]), "a list that cannot be shown")
