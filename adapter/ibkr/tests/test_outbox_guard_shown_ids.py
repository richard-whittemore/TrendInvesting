"""How the margin refusal messages show a saved input's ID (docs/manual/ibkr-adapter.md, "The margin ratio").

A saved ID is shown masked, quoted, escaped and cut, as relay._shown_name
shows a name, at start and while running: a damaged ID cannot split the
stop into extra lines, hide its reason or carry an account number (ADR 0028).
All account numbers here are made up.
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
from outbox_guard import check_at_start, check_while_running
from test_outbox_guard import STOP, reading

# Damaged IDs as a hand edit or a torn write could leave them: line breaks of
# every kind str.splitlines reads, terminal control characters, and NUL.
BREAKS = ["tick\nratio rule: none", "tick\r\nx", "tick\rx", "tick\x0bx", "tick\x0cx", "tick\x1cx", "tick\x1dx",
          "tick\x1ex", "tick\x85x", "tick\u2028x", "tick\u2029x"]
CONTROLS = ["tick\x1b[2Kx", "tick\x00x", "tick\x07x", "tick\tx", "tick\x7fx"]
LONG = "x" * 100_000
# Made-up account numbers, standing alone and inside longer words.
ACCOUNTS = {"DU0000001": "0000001", "in-U0000001-x": "0000001", "tickDUABC1234": "DUABC1234",
            "a\nDU0000002": "0000002", "du0000003": "0000003"}
# The most a shown ID takes: relay._shown_name's cut.
SHOWN = 64


class ShownIdTests(unittest.TestCase):
    def setUp(self):
        site = fixtures.DeliveryTests()
        self.addCleanup(site.doCleanups)
        site.setUp()
        self.pending = relay.PendingInput(site.pending)
        self.outbox = relay.Outbox(site.pending + relay.OUTBOX_SUFFIX)
        # No engine log: the start judges nothing against one.
        self.log = site.pending + ".no-engine-log"

    def refused_while_running(self, ident):
        self.outbox.append(reading(ident, excess=1e300, nl=1e-300))
        with self.assertRaises(relay.OutboxInvalid) as caught:
            check_while_running(self.pending, self.outbox)
        return str(caught.exception), f"outbox {self.outbox.path} element 1: ", "ratio rule"

    def refused_at_start(self, ident):
        self.outbox.append(reading(ident, excess=0))
        with self.assertRaises(relay.OutboxInvalid) as caught:
            check_at_start(self.pending, self.outbox, None, self.log)
        return str(caught.exception), f"outbox {self.outbox.path} element 1: ", "zero rule"

    def refused_pending_at_start(self, ident):
        entry = reading(ident, excess=0)
        Path(self.pending.path).write_text(json.dumps(dict(
            id=ident, type=entry["event_type"], schema_version=1, payload=entry["payload"])), encoding="utf-8")
        with self.assertRaises(relay.OutboxInvalid) as caught:
            check_at_start(self.pending, self.outbox, None, self.log)
        return str(caught.exception), f"pending {self.pending.path}: ", "zero rule"

    def checks(self):
        return (("running", self.refused_while_running), ("start", self.refused_at_start),
                ("pending at start", self.refused_pending_at_start))

    def assert_one_line(self, message, where, why):
        """The refusal is one line naming the location, a shown ID within the cut, and the reason after it."""
        lines = message.splitlines()
        self.assertEqual(lines, message.split("\n"), "only \\n may break the message")
        for line in lines:
            self.assertTrue(line.isprintable(), repr(line[:80]))
        mine = [line for line in lines if line.startswith(where)]
        self.assertEqual(len(mine), 1, lines)
        shown, reason = mine[0][len(where):].split(": " + why, 1)
        self.assertTrue(shown.startswith('"'), shown)
        self.assertLessEqual(len(shown), SHOWN)
        self.assertIn(STOP, lines[-1])
        return shown

    def test_a_plain_id_is_shown_quoted(self):
        for name, refuse in self.checks():
            with self.subTest(name):
                self.setUp()
                message, where, why = refuse("tick")
                self.assertIn(f'{where}"tick": {why}', message)

    def test_a_line_break_or_control_character_stays_on_the_refusals_line(self):
        for ident in BREAKS + CONTROLS:
            for name, refuse in self.checks():
                with self.subTest(name, ident=ident):
                    self.setUp()
                    message, where, why = refuse(ident)
                    self.assertEqual(self.assert_one_line(message, where, why), json.dumps(ident))

    def test_a_long_id_is_cut_and_the_reason_stays_visible(self):
        for name, refuse in self.checks():
            with self.subTest(name):
                self.setUp()
                message, where, why = refuse(LONG)
                shown = self.assert_one_line(message, where, why)
                self.assertEqual(shown, '"' + LONG[:62] + "\u2026")
                self.assertLess(len(message), 10_000)

    def test_an_account_shaped_id_is_masked(self):
        for ident, raw in ACCOUNTS.items():
            for name, refuse in self.checks():
                with self.subTest(name, ident=ident):
                    self.setUp()
                    message, where, why = refuse(ident)
                    self.assertIn("<account>", self.assert_one_line(message, where, why))
                    self.assertNotIn(raw, message)

    def test_the_pending_inputs_hand_over_line_shows_its_id_the_same_way(self):
        for ident in ("tick", "DU0000001", "tick\nx", LONG):
            with self.subTest(ident=ident[:20]):
                self.setUp()
                message, _, _ = self.refused_pending_at_start(ident)
                lines = message.splitlines()
                hand_over = [line for line in lines if line.startswith("pending input ")]
                self.assertEqual(len(hand_over), 1, lines)
                self.assertTrue(hand_over[0].startswith("pending input " + relay._shown_name(ident) + ": "),
                                hand_over[0][:120])
                self.assertIn("released orders could not be judged against the engine log", hand_over[0])
                self.assertNotIn("0000001", message)

    def test_an_unusable_id_is_still_named_so(self):
        # The outbox reader refuses an entry without a text ID, so only the pending input can lack one.
        for ident in ("", None, 7):
            for name in ("running", "start"):
                with self.subTest(name, ident=ident):
                    self.setUp()
                    excess, nl, why = (1e300, 1e-300, "ratio rule") if name == "running" else (0, 100, "zero rule")
                    entry = reading("x", excess=excess, nl=nl)
                    Path(self.pending.path).write_text(json.dumps(dict(
                        id=ident, type=entry["event_type"], schema_version=1, payload=entry["payload"])),
                        encoding="utf-8")
                    with self.assertRaises(relay.OutboxInvalid) as caught:
                        if name == "running":
                            check_while_running(self.pending, self.outbox)
                        else:
                            check_at_start(self.pending, self.outbox, None, self.log)
                    self.assertIn(f"pending {self.pending.path}: no usable ID: {why}", str(caught.exception))


if __name__ == "__main__":
    unittest.main()
