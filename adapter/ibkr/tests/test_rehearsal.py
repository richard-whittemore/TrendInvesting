"""deploy/rehearse-paper.sh's rehearsal passes here, and fails, exiting 1, when the adapter stops.

The rehearsal runs synthetic paper days with the real engine (cmd/engine,
Boost, paper mode): the data job's warm-up and day's stream written by
ti-data from synthetic Massive answers, delivered by the adapter behind one
account reading as of each close (the owner's decision of 2026-10-18), the
engine's decision and the release of one order, the order sent once; a
crash of the engine with that order in flight, its acknowledgement held
back, resumed on a morning clock without sending it again, then accepted,
reconciled across a reconnect and a restart; the next day's fills
after the close, which make the reading stand at its read time and the
engine withhold; a crash resume of the engine under a new run name that
takes the next day's stream from the run's own folder; and a holding no
order explains, which takes the engine out of Normal at the next start.
"""
import datetime
import io
import os
import sys
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest import mock

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import rehearse_paper
from fake_tws import FakeTWS


class RehearsalTests(unittest.TestCase):
    def run_rehearsal(self, **env):
        out = io.StringIO()
        with mock.patch.dict(os.environ, env), redirect_stdout(out):
            status = rehearse_paper.main()
        return status, out.getvalue()

    def test_the_rehearsal_passes_against_the_fake_gateway(self):
        status, out = self.run_rehearsal(TI_REHEARSAL_ACCOUNT="")
        self.assertEqual(status, 0, out)
        self.assertEqual(out.count("PASS:"), 17)
        self.assertNotIn("FAIL", out)
        for line in ("PASS: the account's first run began with the owner's approval stating its starting book",
                     "PASS: the warm-up reached the engine behind one reading as of that evening's close, in file "
                     "order, and the engine matched the start-of-run reconciliation",
                     "PASS: the day's stream reached the engine as its account and broker snapshots as of the close "
                     "(read after it, its cash that of the starting book: no drift, none unexplained), its bar, its "
                     "mark from the bar's official close, then its close",
                     "PASS: the engine decided the day and its durable log shows one buy released to be sent",
                     "PASS: the order went out once, only after the day's close released it, as released, the release "
                     "committed in the engine's log and the hand-over marked when the gateway took it",
                     "PASS: the engine was killed and the adapter stopped mid-hand-over: the order taken by IB "
                     "Gateway, its acceptance not yet heard, the day's close still awaiting its reply and the order "
                     "still marked as being handed over",
                     "PASS: after a crash resume on a morning clock with the order mid-hand-over, the day's close was "
                     "asked for again and settled, the order found at IBKR: the placement list was unchanged, so it "
                     "was not sent again",
                     "PASS: the resumed engine served the day's close's committed release again, once and "
                     "unchanged, under its client order ID",
                     "PASS: IBKR's live acceptance reached the resumed engine as one lifecycle input (submitted)",
                     "PASS: the reconnect and a restart reconciled the account again, the engine matched every "
                     "reconciliation (each batch's too), and nothing was sent twice",
                     "PASS: with an execution since the close, the reading was stamped at its read time with the "
                     "reason, and the engine withheld the session as stale-account-snapshot, ordering nothing",
                     "PASS: after a crash resume under a new run name, the next day's stream went from the run's own "
                     "folder to the resumed run, once, as of its close, with the order's fills since the approval "
                     "counted as cash unexplained, and the resumed engine decided it; nothing earlier was sent again",
                     "PASS: no further order reached the fake gateway at the resumed run's next start",
                     "PASS: a holding no journalled order explains was found at the next start's reconciliation, and "
                     "the engine left Normal: Degraded on SPY (ADR 0019)"):
            self.assertIn(line, out)

    def test_the_rehearsal_passes_when_its_second_session_closes_early(self):
        # 2026-12-24 closes at 1 p.m. New York (ADR 0026, amended 2026-12-05):
        # the fills after that session's close come before its evening
        # reading, not after.
        self.assert_passes_counted_from(datetime.date(2026, 12, 23))

    def test_the_rehearsal_passes_when_its_sessions_are_full_days(self):
        # 2026-12-17, 18 and 21 all close at 4 p.m. New York.
        gateway = FakeTWS()
        gateway.next_order_id = 43
        with mock.patch.object(rehearse_paper, "FakeTWS", return_value=gateway):
            self.assert_passes_counted_from(datetime.date(2026, 12, 17))
        self.assertEqual([order_id for order_id, _, _ in gateway.placed], [43])

    def assert_passes_counted_from(self, today):
        with mock.patch.object(rehearse_paper, "TODAY", today):
            status, out = self.run_rehearsal(TI_REHEARSAL_ACCOUNT="")
        self.assertEqual(status, 0, out)
        self.assertEqual(out.count("PASS:"), 17)

    def test_an_account_not_beginning_du_fails_before_anything_runs(self):
        status, out = self.run_rehearsal(TI_REHEARSAL_ACCOUNT="U1234567")
        self.assertEqual(status, 1)
        self.assertNotIn("U1234567", out, "the account is never printed")

    def test_the_owners_account_is_used_and_never_printed(self):
        status, out = self.run_rehearsal(TI_REHEARSAL_ACCOUNT="DU7654321")
        self.assertEqual(status, 0, out)
        self.assertNotIn("DU7654321", out)

    def test_a_stream_the_adapter_refuses_fails_the_rehearsal(self):
        with mock.patch.object(rehearse_paper, "STREAM_TAMPER", True):
            status, out = self.run_rehearsal(TI_REHEARSAL_ACCOUNT="")
        self.assertEqual(status, 1)
        self.assertIn("FAIL: the adapter stopped", out)
        self.assertIn("StreamRefused", out)

    def test_a_first_reading_that_is_not_the_starting_book_halts_the_real_engine(self):
        # ADR 0019 and ADR 0027, amended 2026-10-18: the real engine, holding
        # no book, classifies the reconciliation the adapter sends alone,
        # the snapshots withheld, unverifiable and halts.
        with mock.patch.object(rehearse_paper, "BOOK_MISMATCH", True):
            status, out = self.run_rehearsal(TI_REHEARSAL_ACCOUNT="")
        self.assertEqual(status, 0, out)
        self.assertIn("PASS: a first reading that is not the owner's starting book was never taken as the book", out)

    def test_an_order_with_no_record_behind_it_fails_the_rehearsal(self):
        # The guard's own cases are test_placement_guard.py's; this is that
        # the rehearsal gives the gateway the guard and hears its verdict.
        gateway = FakeTWS()
        first_order_id = gateway.next_order_id
        with mock.patch.object(rehearse_paper, "FakeTWS", return_value=gateway), \
                mock.patch.object(rehearse_paper, "unbacked", return_value="synthetic: no record"):
            status, out = self.run_rehearsal(TI_REHEARSAL_ACCOUNT="")
        self.assertEqual(status, 1, out)
        order_id, _, _ = gateway.placed[0]
        self.assertEqual(order_id, first_order_id)
        self.assertIn(f"FAIL: an order reached IB Gateway before its record: order {order_id} (", out)
        self.assertIn("synthetic: no record", out)

    def test_an_adapter_that_stops_fails_the_rehearsal(self):
        class Refusing(FakeTWS):
            def place_order(self, order_id, contract_, order_):
                raise ConnectionError("synthetic: the gateway refused the socket write")
        with mock.patch.object(rehearse_paper, "FakeTWS", Refusing):
            status, out = self.run_rehearsal(TI_REHEARSAL_ACCOUNT="")
        self.assertEqual(status, 1)
        self.assertIn("FAIL: the adapter stopped", out)


class ResumedHandOverChecks(unittest.TestCase):
    """The crash resume's own checks, against what a broken resume would show them (ADR 0027, amendment of
    2026-10-17, re-delivery on request: the release is served again, unchanged, under the same client order ID)."""

    committed = {"client_order_id": "tw-1", "side": "buy", "quantity": 5, "limit_price": 401.0, "send": True}

    def reply(self, *payloads):
        return {"payload": {"decisions": [{"type": rehearse_paper.RELEASED, "payload": p} for p in payloads]}}

    def test_the_committed_release_once_and_unchanged_passes(self):
        self.assertEqual(rehearse_paper.resumed_release_problem(self.committed, [self.reply(dict(self.committed))]),
                         "")

    def test_a_resumed_release_with_a_changed_quantity_fails(self):
        changed = dict(self.committed, quantity=6)
        self.assertIn("differs", rehearse_paper.resumed_release_problem(self.committed, [self.reply(changed)]))

    def test_a_changed_release_names_its_fields_but_never_their_values(self):
        # The account number is never printed (docs/manual/paper-trading.md).
        committed = dict(self.committed, account_id="DU0000001")
        why = rehearse_paper.resumed_release_problem(committed, [self.reply(dict(committed, quantity=6))])
        self.assertIn("quantity", why)
        self.assertNotIn("DU0000001", why)
        self.assertNotIn("6", why)

    def test_an_unknown_field_is_counted_never_named(self):
        # An account-shaped key the committed release does not have is not printed (docs/manual/paper-trading.md).
        one = rehearse_paper.resumed_release_problem(
            self.committed, [self.reply(dict(self.committed, DU1234567=1))])
        self.assertIn("an extra field", one)
        self.assertNotIn("DU1234567", one)
        two = rehearse_paper.resumed_release_problem(
            self.committed, [self.reply(dict(self.committed, U1234567=1, DF7654321=2, quantity=6))])
        self.assertIn("quantity", two)
        self.assertIn("2 extra fields", two)
        self.assertNotIn("U1234567", two)
        self.assertNotIn("DF7654321", two)

    def test_a_release_changed_only_in_type_fails(self):
        for field, value in (("quantity", 5.0), ("send", 1)):
            with self.subTest(field=field):
                changed = dict(self.committed, **{field: value})
                self.assertIn(field, rehearse_paper.resumed_release_problem(self.committed, [self.reply(changed)]))

    def test_a_resumed_release_served_twice_fails(self):
        twice = [self.reply(dict(self.committed)), self.reply(dict(self.committed))]
        self.assertIn("2 releases", rehearse_paper.resumed_release_problem(self.committed, twice))
        self.assertIn("2 releases", rehearse_paper.resumed_release_problem(
            self.committed, [self.reply(dict(self.committed), dict(self.committed))]))

    def test_no_resumed_release_fails(self):
        self.assertIn("0 releases", rehearse_paper.resumed_release_problem(self.committed, [self.reply()]))
        self.assertIn("not asked", rehearse_paper.resumed_release_problem(self.committed, []))

    def test_a_sent_mark_that_is_not_written_is_seen_as_not_sent(self):
        class Record:
            def __init__(self, writes):
                self.marks, self.writes = {"tw-1": rehearse_paper.HANDING_OVER}, writes

            def mark(self, client_order_id, state):
                if self.writes:
                    self.marks[client_order_id] = state

            def handovers(self):
                return dict(self.marks)

        for writes, seen in ((False, rehearse_paper.HANDING_OVER), (True, rehearse_paper.SENT)):
            marked = []
            observed = rehearse_paper.observing(Record.mark, marked)
            observed(Record(writes), "tw-1", rehearse_paper.SENT)
            self.assertEqual(marked, [("tw-1", seen)])


if __name__ == "__main__":
    unittest.main()
