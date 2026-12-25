"""How the start's hand-over line shows an input ID that a relay refusal names (docs/manual/ibkr-adapter.md, "The margin ratio").

Two relay refusals reach the start's pending-input line whole: an input
awaiting its reply with no readable recorded_at, so no earlier run can be
found for it (relay._earlier_logs), and a committed broker snapshot or
reconciliation the engine marked (relay._mark). A committed report the engine
counted and then failed on is kept as its input's damage, which stops the
start whole (relay._mark). Each names its input's ID as
relay._shown_name shows a name: account numbers masked (ADR 0028), then
quoted and escaped, then cut, so a damaged ID cannot split the stop into
extra lines, bury its reason or carry an account number. All account
numbers here are made up.
"""
import json
import sys
import unittest
from pathlib import Path

adapter_dir = str(Path(__file__).resolve().parents[1])
if adapter_dir not in sys.path:
    sys.path.insert(0, adapter_dir)

import test_delivery as fixtures
import relay
from outbox_guard import check_at_start
from snapshot import BROKER_SNAPSHOT_TYPE
from test_book_basis import FILL
from test_outbox_guard import STOP, reading
import limits
from datetime import datetime, timedelta, timezone
from decimal import Decimal
from test_limits import DECIDED, REBALANCE, SOLD, lifecycle_input, snapshot_input

# Damaged IDs as a hand edit or a torn write could leave them: a line break
# that would forge a journal line, a terminal control character, NUL, made-up
# account numbers alone and inside a word, and a very long ID.
DAMAGED = {"line break": ("tick\nratio rule: none", None), "carriage return": ("tick\r\nx", None),
           "line separator": ("tick\u2028x", None), "escape": ("tick\x1b[2Kx", None), "nul": ("tick\x00x", None),
           "account": ("DU0000001", "0000001"), "account in a word": ("in-U0000001-x", "0000001"),
           "account after a break": ("a\nDU0000002", "0000002"), "long": ("x" * 100_000, None)}
HAND_OVER = "pending input "
# Far above any one shown ID (relay._shown_name cuts at 64) and its line's
# fixed text, far below the 100,000-character ID uncut.
BOUNDED = 2_000


class ShownIdTests(unittest.TestCase):
    def setUp(self):
        self.site = fixtures.DeliveryTests()
        self.addCleanup(self.site.doCleanups)
        self.site.setUp()
        self.pending = relay.PendingInput(self.site.pending)
        self.outbox = relay.Outbox(self.site.pending + relay.OUTBOX_SUFFIX)

    def save_pending(self, ident):
        """A pending input refused by the zero rule, with no recorded_at and no record of its run."""
        entry = reading(ident, excess=0)
        Path(self.pending.path).write_text(json.dumps(dict(
            id=ident, type=entry["event_type"], schema_version=1, payload=entry["payload"])), encoding="utf-8")

    def refused(self):
        with self.assertRaises(relay.OutboxInvalid) as caught:
            check_at_start(self.pending, self.outbox, None, self.site.engine_log)
        return str(caught.exception)

    def assert_one_line(self, message, ident, raw, why):
        """The stop is one line per location, its hand-over line names the shown ID and the reason, and no raw account."""
        lines = message.splitlines()
        self.assertEqual(lines, message.split("\n"), "only \\n may break the message")
        for line in lines:
            self.assertTrue(line.isprintable(), repr(line[:120]))
        self.assertEqual(len([line for line in lines if line.startswith(f"pending {self.pending.path}: ")]), 1, lines)
        hand_over = [line for line in lines if line.startswith(HAND_OVER)]
        self.assertEqual(len(hand_over), 1, [line[:120] for line in lines])
        self.assertIn(relay._shown_name(ident), hand_over[0])
        self.assertIn(why, hand_over[0])
        self.assertLess(len(hand_over[0]), BOUNDED, hand_over[0][:200])
        self.assertIn("check IBKR for any order this input released", hand_over[0])
        self.assertIn(STOP, lines[-1])
        if raw is not None:
            self.assertNotIn(raw, message)

    def test_an_input_with_no_recorded_at_and_no_run_record_shows_its_id_once(self):
        # The current log is readable and does not commit the input; no run
        # record names it, so the earlier run is sought from recorded_at.
        for name, (ident, raw) in DAMAGED.items():
            with self.subTest(name):
                self.setUp()
                self.save_pending(ident)
                self.assertIsNone(self.pending.run_of())
                message = self.refused()
                self.assert_one_line(message, ident, raw, "has no recorded_at that can be read")

    def test_a_marked_observation_with_a_damaged_id_shows_its_id_once(self):
        # The current log commits a broker snapshot or reconciliation the
        # engine refused, or counted and then failed on; reading it stops
        # (docs/manual/restart.md).
        for kind in (BROKER_SNAPSHOT_TYPE, "account.reconciliation"):
            for version, payload, why in ((1, {}, f"the engine refused {kind} "),
                                          (relay.PROCESSING_FAILED_VERSION, {"outcome": relay.PROCESSING_FAILED},
                                           f"the engine counted {kind} ")):
                for name, (ident, raw) in DAMAGED.items():
                    with self.subTest(kind, why=why, name=name):
                        self.setUp()
                        engine = self.site.engine
                        engine.decisions[ident] = [{"type": "strategy.input.refused", "schema_version": version,
                                                    "payload": dict(payload, input_id=ident, input_type=kind,
                                                                    reason="bad")}]
                        fixtures.commit(engine, ident, kind=kind, payload={"as_of": "2027-01-14T21:00:00Z"})
                        self.save_pending("tick")
                        message = self.refused()
                        self.assert_one_line(message, ident, raw, why)
                        if version != 1:
                            self.assertIn("and then failed", message)

    def test_a_fill_counted_before_a_failure_names_its_damaged_id_as_shown(self):
        # A fill the engine counted and then failed on is kept as the
        # input's damage (docs/manual/engine.md, "A report counted before the
        # engine failed"); the start stops on it whole (relay.CommittedInput
        # damaged, read by the start's journal walk and by
        # relay.journalled_reports), so its ID is shown as relay._shown_id
        # shows one.
        for name, (ident, raw) in DAMAGED.items():
            with self.subTest(name):
                self.setUp()
                engine = self.site.engine
                engine.decisions[ident] = [{"type": "strategy.input.refused",
                                            "schema_version": relay.PROCESSING_FAILED_VERSION,
                                            "payload": {"input_id": ident, "input_type": relay.FILL_TYPE,
                                                        "outcome": relay.PROCESSING_FAILED, "reason": "no buys"}}]
                fixtures.commit(engine, ident, kind=relay.FILL_TYPE, version=5, payload=FILL)
                item, = [i for i in relay.read_engine_log(self.site.engine_log).inputs if i.id == ident]
                with self.assertRaises(relay.ResolveRefused) as caught:
                    relay.journalled_reports(self.site.engine_log)
                for damage in (item.damaged, str(caught.exception)):
                    self.assertIn("state needs investigation", damage)
                    self.assertIn(f"the engine counted {relay.FILL_TYPE} {relay._shown_id(ident)} and then failed: "
                                  "no buys", damage)
                    self.assertEqual(damage.splitlines(), [damage], "the damage is one line")
                    self.assertTrue(damage.isprintable(), repr(damage[:120]))
                    self.assertLess(len(damage), BOUNDED, damage[:200])
                    if raw is not None:
                        self.assertNotIn(raw, damage)


    def assert_shown_once(self, message, ident, raw):
        """A refusal naming a damaged ID is one printable, bounded line showing the ID as relay._shown_id does."""
        self.assertEqual(message.splitlines(), [message], "the refusal is one line")
        self.assertTrue(message.isprintable(), repr(message[:120]))
        self.assertLess(len(message), BOUNDED, message[:200])
        self.assertIn(relay._shown_id(ident), message)
        if raw is not None:
            self.assertNotIn(raw, message)

    def test_a_committed_report_at_an_unlisted_version_shows_its_id_as_shown(self):
        # A report of IBKR's at a version this build never wrote stops the
        # log's reading (docs/manual/order-lifecycle.md, "After a refused
        # report"), and the stop reaches the start's line whole.
        for name, (ident, raw) in DAMAGED.items():
            with self.subTest(name):
                envelope = {"id": ident, "type": relay.FILL_TYPE, "schema_version": 99, "payload": {}}
                with self.assertRaises(relay.ResolveRefused) as caught:
                    relay._refuse_unlisted("engine.log", 3, relay.LOG_INPUT, envelope)
                self.assertIn("version 99", str(caught.exception))
                self.assert_shown_once(str(caught.exception), ident, raw)

    def test_a_settled_report_at_an_unlisted_version_shows_its_id_as_shown(self):
        # An earlier run's settled input that is such a report stops the
        # hand-over record's reading (relay.PendingInput.settled_orders).
        for name, (ident, raw) in DAMAGED.items():
            with self.subTest(name):
                self.setUp()
                settled = {"id": ident, "type": relay.FILL_TYPE, "schema_version": 99, "payload": {}}
                self.pending.record_run_ended(dict(input=settled, outbox=[], unsent=[], refused=relay.RUN_ENDED,
                                                   reason="a fresh run", run="earlier", at="2027-01-14T21:00:00Z",
                                                   session_date="2027-01-14"))
                with self.assertRaises(relay.HandoverRecordInvalid) as caught:
                    self.pending.settled_orders()
                self.assertIn("version 99", str(caught.exception))
                self.assert_shown_once(str(caught.exception), ident, raw)

    def test_a_damaged_report_refusing_the_buys_shows_its_id_as_shown(self):
        # The sell-fill limit refuses the buys on a report whose counting is
        # not known (ADR 0026, note of 2026-12-17), naming the report.
        for name, (ident, raw) in DAMAGED.items():
            with self.subTest(name):
                end = lifecycle_input(2, SOLD, "AAA", "submitted", "2030-01-07T15:05:00Z")._replace(
                    id=ident, damaged="the log cannot be read at line 4")
                inputs = [snapshot_input(1, DECIDED, net=10000.0, positions=[("AAA", 50)], total=5000.0), end]
                with self.assertRaises(limits.LimitRefused) as caught:
                    limits.decision_account(inputs, "total-cash", datetime(2030, 1, 4, 21, 0, tzinfo=timezone.utc),
                                            REBALANCE, timedelta(minutes=30), 9, {SOLD: Decimal(50)}, {SOLD: 1})
                self.assertIn("line 4", str(caught.exception))
                self.assert_shown_once(str(caught.exception), ident, raw)


if __name__ == "__main__":
    unittest.main()
