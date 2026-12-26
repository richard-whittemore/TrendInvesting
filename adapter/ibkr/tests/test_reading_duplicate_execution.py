"""One execution under two input IDs stops the post-close reading and the start (docs/manual/ibkr-adapter.md, "The book basis").

The reading and the start take this run's committed fills and the outbox's
queued fills together (AdapterLoop._book_bases). A queued copy under a
committed input ID is the same input and is counted once; but one execution
(one fill_id, IBKR's execution ID) under two different input IDs, both
committed, one committed and one queued, or both queued, would be counted twice: its shares in the holdings and its cash and commission in the
book. Rather than guess which copy is the engine's, the adapter stops for a
person, naming both input IDs as relay._shown_name shows a name (masked,
quoted, escaped, bounded) and never the account (AGENTS.md: fail closed).

Synthetic figures only; nothing here reaches IBKR.
"""
import sys
import unittest
from pathlib import Path

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

from engine_double import STARTED_AT, LoggedEngine, final_hash, run_approval
from fake_tws import ACCOUNT
from test_delivery import commit
import test_post_close as post_close
from relay import ResolveRefused, _shown_name
from reports import FILL_TYPE, FILL_VERSION

AT = "2027-01-14T15:00:00Z"
# One buy of 1 SPY at $1 with $1 commission: the starting book's 147 SPY
# and $100,000 become 148 SPY and $99,998 when it is counted once.
FILL = {"account_id": ACCOUNT, "client_order_id": "tw-test", "fill_id": "0001f4e8.t.01.01",
        "instrument_id": "SPY", "side": "buy", "quantity": 1, "price": 1, "commission": 1, "filled_at": AT}


class DuplicateExecutionTests(unittest.TestCase):
    # The post-close tests' fixtures, borrowed rather than inherited (nor
    # imported by name) so that their own tests do not run again here.
    setUp = post_close.PostCloseTests.setUp
    loop = post_close.PostCloseTests.loop
    comparison = post_close.PostCloseTests.comparison
    journal_cost = post_close.PostCloseTests.journal_cost

    def assert_stops_both(self, loop, shares, cash, *input_ids):
        for row, run in (("the reading", lambda: self.comparison(loop, shares, cash)),
                         ("the start", loop._check_book_basis)):
            with self.subTest(row):
                with self.assertRaises(ResolveRefused) as caught:
                    run()
                message = str(caught.exception)
                for input_id in input_ids:
                    self.assertIn(_shown_name(input_id), message)
                self.assertIn(_shown_name(FILL["fill_id"]), message)
                self.assertIn("the same execution", message)
                self.assertIn("docs/manual/ibkr-adapter.md", message)
                self.assertNotIn(ACCOUNT, message)
                self.assertNotIn(ACCOUNT[2:], message)

    def test_one_execution_committed_under_one_id_and_queued_under_another_stops_both(self):
        loop = self.loop()
        commit(self.engine, "fill-committed", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL), AT, input_id="fill-queued")
        # Counted once the account would match (148 SPY, $99,998); the
        # refusal comes first, so it never matches by chance either way.
        self.assert_stops_both(loop, 148, "99998", "fill-committed", "fill-queued")
        loop.close()

    def test_one_execution_committed_under_two_ids_stops_both(self):
        # Both copies already in this run's log: the engine took the second
        # as a redelivery of the execution, but the book basis would count
        # it twice, so the reading and the start stop as for a queued copy.
        loop = self.loop()
        commit(self.engine, "fill-first", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        commit(self.engine, "fill-second", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        self.assert_stops_both(loop, 148, "99998", "fill-first", "fill-second")
        loop.close()

    def test_one_execution_queued_under_two_ids_stops_both(self):
        loop = self.loop()
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL), AT, input_id="fill-first")
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL), AT, input_id="fill-second")
        self.assert_stops_both(loop, 148, "99998", "fill-first", "fill-second")
        loop.close()

    def test_a_correction_of_a_committed_execution_queued_under_another_id_stops_both(self):
        # IBKR keeps an execution's base (every segment of its ID but the
        # last) in a correction of it, which is never another fill
        # (reports._exec_base): counted beside the original, its shares
        # and cash would be counted twice.
        loop = self.loop()
        commit(self.engine, "fill-original", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL, fill_id="0001f4e8.t.01.02"), AT,
                    input_id="fill-correction")
        self.assert_stops_both(loop, 149, "99996", "fill-original", "fill-correction")
        loop.close()

    def test_a_queued_fill_under_a_committed_id_with_other_content_stops_both(self):
        # A queued copy is set aside only as the very input committed under
        # its ID; other content under that ID is never left out unseen.
        loop = self.loop()
        commit(self.engine, "fill", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL, fill_id="0001f4e8.t.02.01", quantity=2), AT,
                    input_id="fill")
        for row, run in (("the reading", lambda: self.comparison(loop, 148, "99998")),
                         ("the start", loop._check_book_basis)):
            with self.subTest(row):
                with self.assertRaises(ResolveRefused) as caught:
                    run()
                message = str(caught.exception)
                self.assertIn(_shown_name("fill"), message)
                self.assertIn("other content", message)
                self.assertNotIn(ACCOUNT, message)
        loop.close()

    def test_an_input_id_holding_an_account_number_is_shown_masked(self):
        # The input IDs reach logs and pages: shown by the shared display
        # form, an account number inside one is masked, never printed.
        loop = self.loop()
        committed = "fill-" + ACCOUNT
        commit(self.engine, committed, kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL), AT, input_id="fill\nqueued")
        self.assert_stops_both(loop, 148, "99998", committed, "fill\nqueued")
        loop.close()

    def test_control_a_queued_copy_under_its_committed_id_is_counted_once(self):
        loop = self.loop()
        commit(self.engine, "fill", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL), AT, input_id="fill")
        self.assertEqual(self.comparison(loop, 148, "99998"), (0, 0, False, []))
        loop._check_book_basis()
        loop.close()

    def test_control_two_executions_under_two_ids_are_each_counted(self):
        loop = self.loop()
        commit(self.engine, "fill-committed", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL, fill_id="0001f4e8.t.02.01"), AT, input_id="fill-queued")
        self.assertEqual(self.comparison(loop, 149, "99996"), (0, 0, False, []))
        loop._check_book_basis()
        loop.close()

    def assert_stops_both_once_counted(self, loop, shares, cash, *named):
        """The reading and the start stop with book_basis's duplicate-execution refusal, naming every copy."""
        for row, run in (("the reading", lambda: self.comparison(loop, shares, cash)),
                         ("the start", loop._check_book_basis)):
            with self.subTest(row):
                with self.assertRaises(ResolveRefused) as caught:
                    run()
                message = str(caught.exception)
                self.assertIn("IBKR execution {} is in the fills counted since the previous close more than once"
                              .format(_shown_name(FILL["fill_id"])), message)
                for text in named:
                    self.assertIn(text, message)
                self.assertIn("docs/manual/reconciliation.md", message)
                self.assertNotIn(ACCOUNT, message)
                self.assertNotIn(ACCOUNT[2:], message)

    def test_one_input_committed_twice_in_a_log_stops(self):
        # The same input ID twice in this run's log, each its own record the
        # hash chain verifies: the loop's check compares input IDs, so the
        # book basis's own check stops it (docs/manual/reconciliation.md).
        loop = self.loop()
        commit(self.engine, "fill", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        self.engine.committed.pop("fill")
        commit(self.engine, "fill", kind=FILL_TYPE, version=FILL_VERSION, payload=FILL)
        self.assert_stops_both_once_counted(loop, 149, "99997", "with the same content")
        with self.subTest("a restart on the same files stops again"):
            loop.close()
            again = self.loop()
            with self.assertRaises(ResolveRefused):
                again._check_book_basis()
            again.close()

    def fresh_run(self, *copies, starting_book=None, started_at=STARTED_AT):
        """Move this test's run to a fresh one begun at started_at stating starting_book (none when None), chained
        to an earlier run that states the starting book and commits copies ((input ID, payload)) after it."""
        earlier = str(Path(self.engine_log).with_name("earlier.log"))
        Path(self.engine_log).rename(earlier)
        engine = LoggedEngine(earlier)
        for ident, payload in copies:
            engine.committed.pop(ident, None)
            commit(engine, ident, kind=FILL_TYPE, version=FILL_VERSION, payload=payload)
        self.engine = LoggedEngine(self.engine_log, started_at=started_at, approval=run_approval(
            ACCOUNT, previous_log="earlier.log", previous_log_final_hash=final_hash(earlier),
            starting_book=starting_book))

    def test_an_earlier_runs_fill_queued_again_under_another_id_stops_both(self):
        # Only the book basis sees the earlier run's log: the loop's own
        # check reads this run's (docs/manual/ibkr-adapter.md, "The book basis").
        self.fresh_run(("fill-a", FILL))
        loop = self.loop()
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL), AT, input_id="fill-q")
        self.assert_stops_both_once_counted(loop, 149, "99997", "outbox entry {}".format(_shown_name("fill-q")),
                                            "input {} at line".format(_shown_name("fill-a")))
        loop.close()

    def test_one_execution_twice_in_an_earlier_runs_log_stops_both(self):
        self.fresh_run(("fill-a", FILL), ("fill-b", FILL))
        loop = self.loop()
        self.assert_stops_both_once_counted(loop, 149, "99997", "with the same content", "in earlier.log")
        loop.close()

    def test_control_an_earlier_runs_fill_is_counted_once(self):
        self.fresh_run(("fill-a", FILL))
        loop = self.loop()
        self.assertEqual(self.comparison(loop, 148, "99998"), (0, 0, False, []))
        loop._check_book_basis()
        loop.close()

    def test_an_earlier_runs_input_left_queued_under_its_id_is_counted_once(self):
        # The queued entry is the very input the earlier run's log commits
        # under its ID: the book basis counts it once, as that logged copy,
        # so the loop leaves it out of the outbox's fills it adds
        # (book_basis._refuse_duplicates).
        self.fresh_run(("fill", FILL))
        loop = self.loop()
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL), AT, input_id="fill")
        self.assertEqual(self.comparison(loop, 148, "99998"), (0, 0, False, []))
        loop._check_book_basis()
        loop.close()

    def test_a_commission_of_an_earlier_runs_input_left_queued_before_the_book_fails_closed(self):
        # Stamped before the fresh run's stated book and left out of the
        # outbox's fills as the earlier log's copy, the fill names no
        # execution a commission posting is matched to here, so its own
        # commission is counted as a cost: a false difference in the drift
        # and the unexplained cash, never a miscounted book, as for a fill
        # that was never queued (ADR 0019, amendment of 2026-12-04,
        # "Commissions"; AGENTS.md: fail closed).
        self.journal_cost(FILL["fill_id"], "commission", -1.0, "2027-01-14T17:00:00Z")
        self.fresh_run(("fill", FILL), starting_book=({"SPY": 148}, 99998.0), started_at="2027-01-14T16:00:00Z")
        loop = self.loop()
        loop.submit(FILL_TYPE, FILL_VERSION, dict(FILL), AT, input_id="fill")
        self.assertEqual(self.comparison(loop, 148, "99998"), (1, 1, False, []))
        loop.close()


if __name__ == "__main__":
    unittest.main()
