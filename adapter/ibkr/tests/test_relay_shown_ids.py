"""How the start's hand-over line shows an input ID that a relay refusal names (docs/manual/ibkr-adapter.md, "The margin ratio").

Two relay refusals reach the start's pending-input line whole: an input
awaiting its reply with no readable recorded_at, so no earlier run can be
found for it (relay._earlier_logs), and a committed broker snapshot or
reconciliation the engine marked (relay._mark). Each names its input's ID as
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
from test_outbox_guard import STOP, reading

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
        # engine refused; reading it stops (docs/manual/restart.md).
        for kind in (BROKER_SNAPSHOT_TYPE, "account.reconciliation"):
            for name, (ident, raw) in DAMAGED.items():
                with self.subTest(kind, name=name):
                    self.setUp()
                    engine = self.site.engine
                    engine.decisions[ident] = [{"type": "strategy.input.refused", "schema_version": 1,
                                                "payload": {"input_id": ident, "input_type": kind, "reason": "bad"}}]
                    fixtures.commit(engine, ident, kind=kind, payload={"as_of": "2027-01-14T21:00:00Z"})
                    self.save_pending("tick")
                    message = self.refused()
                    self.assert_one_line(message, ident, raw, f"the engine refused {kind} ")


if __name__ == "__main__":
    unittest.main()
