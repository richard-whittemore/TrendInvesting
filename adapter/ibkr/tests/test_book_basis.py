"""The book a reading after the close is compared with, found back through the chain of runs (book_basis).

ADR 0019 and ADR 0027, amended 2026-10-18: the latest account snapshot of the
chain or the latest starting book an approval states, whichever is later,
with every fill since; and, for the unexplained cash, the latest
reconciliation whose cash the engine explained or the starting book.
Synthetic figures only.
"""
import hashlib
import json
import sys
import tempfile
import unittest
from datetime import datetime, timezone
from decimal import Decimal
from pathlib import Path

tests_dir = Path(__file__).resolve().parent
if str(tests_dir) not in sys.path:
    sys.path.insert(0, str(tests_dir))

import book_basis
from book_basis import cash_change, cents, commission_cents, fills_since, holdings_after, previous_close
from relay import RELEASED, ResolveRefused, _shown_name, read_engine_log
from engine_double import LoggedEngine, final_hash, run_approval
from fake_tws import ACCOUNT, OTHER_ACCOUNT
from test_delivery import commit

FILL = {"account_id": ACCOUNT, "client_order_id": "tw-1", "fill_id": "f1", "instrument_id": "SPY", "side": "buy",
        "quantity": 9, "price": 401.25, "commission": 1.0, "filled_at": "2027-01-14T15:00:00Z"}


def commit_null(engine, ident, kind):
    """An input whose payload is JSON null, which commit replaces with its default."""
    engine.decide({"id": ident, "type": kind, "envelope_version": 1, "schema_version": 1,
                   "event_time": "2027-01-14T22:05:00Z", "recorded_at": "2027-01-14T22:05:00Z",
                   "sequence": engine.next_sequence, "source": "engine",
                   "configuration_hash": engine.configuration_hash, "strategy_version": engine.strategy_version,
                   "payload": None, "payload_hash": hashlib.sha256(b"null").hexdigest()})


def snapshot(engine, ident, positions, cash, version=3):
    """A batch's account snapshot and the reconciliation of the same reading, as the adapter derives their IDs."""
    commit(engine, ident + ":account.reconciliation", kind="account.reconciliation", payload={
        "as_of": "2027-01-13T21:00:00Z", "total_cash": cash, "currency": "USD", "unreadable": []})
    commit(engine, ident + ":account.snapshot", kind="account.snapshot", version=version, payload={
        "as_of": "2027-01-13T21:00:00Z", "positions": [{"instrument_id": s, "quantity": q}
                                                        for s, q in sorted(positions.items())]})


class BookBasisTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.root = Path(self.dir.name)

    def test_a_first_runs_starting_book_is_the_basis_with_the_fills_since(self):
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({"SPY": 1}, 500.0)))
        commit(engine, "fill", kind="execution.fill", version=5, payload=FILL)
        daily, unexplained = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertEqual((daily.positions, daily.cash, daily.fills, daily.own), ({"SPY": 1}, Decimal("500.0"), [FILL],
                                                                                 False))
        self.assertIn("starting book", daily.source)
        self.assertEqual((unexplained.cash, unexplained.fills), (Decimal("500.0"), [FILL]))

    def test_a_fill_the_engine_counted_before_it_failed_stays_in_the_book(self):
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({"SPY": 1}, 500.0)))
        engine.decisions["fill"] = [{"type": "strategy.input.refused", "schema_version": 2, "payload": {
            "input_id": "fill", "input_type": "execution.fill", "outcome": "processing_failed", "reason": "no buys"}}]
        commit(engine, "fill", kind="execution.fill", version=5, payload=FILL)
        item = read_engine_log(str(self.root / "a.log")).inputs[-1]
        self.assertIn("state needs investigation", item.damaged)
        daily, unexplained = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertEqual((daily.fills, unexplained.fills), ([FILL], [FILL]))

    def test_a_fresh_run_reads_back_to_the_earlier_runs_last_snapshot(self):
        first = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        snapshot(first, "b1", {"SPY": 2}, 90.0)
        commit(first, "fill", kind="execution.fill", version=5, payload=FILL)
        fresh = LoggedEngine(str(self.root / "b.log"), approval=run_approval(
            ACCOUNT, previous_log="a.log", previous_log_final_hash=final_hash(self.root / "a.log")))
        commit(fresh, "fill-2", kind="execution.fill", version=5, payload=dict(FILL, fill_id="f2"))
        daily, unexplained = previous_close(str(self.root / "b.log"), account_id=ACCOUNT)
        self.assertEqual((daily.positions, daily.cash, len(daily.fills), daily.own), ({"SPY": 2}, Decimal("90.0"), 2,
                                                                                     False))
        self.assertIn("a.log", daily.source)
        self.assertEqual((unexplained.cash, len(unexplained.fills)), (Decimal("100.0"), 2),
                         "a Boost book states no cash, so the owner's starting book is the last cash explained")

    def test_a_basis_says_whether_its_snapshot_states_cash_kept_or_walked(self):
        for version, cashless in ((3, True), (4, False)):
            with self.subTest(version=version):
                first, fresh, cache = (str(self.root / "{}{}".format(name, version)) for name in ("a.log", "b.log", "basis"))
                engine = LoggedEngine(first, approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
                snapshot(engine, "b1", {}, 90, version)
                LoggedEngine(fresh, approval=run_approval(ACCOUNT, previous_log=Path(first).name,
                                                          previous_log_final_hash=final_hash(first)))
                for read in ("walked", "kept"):
                    daily, unexplained = previous_close(fresh, cache, account_id=ACCOUNT)
                    self.assertEqual((daily.cashless, unexplained.cashless), (cashless, False), read)

    def cash_result(self, engine, ident, classification, compared):
        """A reconciliation of IBKR's cash, 90.00, and the engine's result on it."""
        engine.decisions[ident] = [{"type": "risk.reconciliation.result", "payload": {
            "classification": classification, "cash_compared": compared, "input_id": ident}}]
        commit(engine, ident, kind="account.reconciliation", payload={
            "as_of": "2027-01-13T21:00:00Z", "total_cash": 90.0, "currency": "USD", "unreadable": []})

    def book_at(self, engine, ident, version):
        snapshot(engine, ident, {}, 90, version)

    def test_cash_is_verified_only_by_a_book_or_result_newer_than_the_last_cashless_snapshot(self):
        # The engine's log keeps a snapshot it refused, such as a version 4
        # one in a version 3 run, with no mark of the refusal, so the latest
        # snapshot's version alone never says the cash was compared.
        for name, steps, cashless in (
                ("refused", [3, 4], True),
                ("not-compared", [3, ("matched", False), 4], True),
                ("unexplained", [3, ("unexplained", True), 4], True),
                ("explained", [3, ("explained", True), 4], False),
                ("cashless-after", [4, ("matched", True), 3, 4], True),
                ("always-cash", [4, 4], False)):
            for book in (({}, 100.0), None):
                with self.subTest(name=name, book=book):
                    first, fresh, cache = (str(self.root / "{}-{}{}".format(name, book is None, end))
                                           for end in (".log", "-2.log", ".basis"))
                    engine = LoggedEngine(first, approval=run_approval(ACCOUNT, starting_book=book) if book else None)
                    for n, step in enumerate(steps):
                        if isinstance(step, int):
                            self.book_at(engine, "b{}".format(n), step)
                        else:
                            self.cash_result(engine, "r{}".format(n), *step)
                    LoggedEngine(fresh, approval=run_approval(ACCOUNT, previous_log=Path(first).name,
                                                              previous_log_final_hash=final_hash(first)))
                    for read in ("walked", "kept"):
                        self.assertEqual(previous_close(fresh, cache, account_id=ACCOUNT)[0].cashless, cashless, read)

    def test_a_runs_own_cash_book_is_cashless_while_the_runs_before_it_verified_none(self):
        # The run now running holds its own snapshot, which states cash, but
        # no starting book and no explained result: whether its cash was
        # verified is what the runs before it say.
        for name, steps, cashless in (
                ("never-verified", [3], True),
                ("explained", [3, ("explained", True)], False),
                ("always-cash", [4], False)):
            for book in (({}, 100.0), None):
                with self.subTest(name=name, book=book):
                    first, fresh, cache = (str(self.root / "{}-{}{}".format(name, book is None, end))
                                           for end in (".log", "-2.log", ".basis"))
                    engine = LoggedEngine(first, approval=run_approval(ACCOUNT, starting_book=book) if book else None)
                    for n, step in enumerate(steps):
                        if isinstance(step, int):
                            self.book_at(engine, "b{}".format(n), step)
                        else:
                            self.cash_result(engine, "r{}".format(n), *step)
                    running = LoggedEngine(fresh, approval=run_approval(ACCOUNT, previous_log=Path(first).name,
                                                                        previous_log_final_hash=final_hash(first)))
                    self.book_at(running, "own", 4)
                    for read in ("walked", "kept"):
                        daily, _ = previous_close(fresh, cache, account_id=ACCOUNT)
                        self.assertEqual((daily.own, daily.cashless), (True, cashless), read)

    def test_the_runs_own_snapshot_is_its_book(self):
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        snapshot(engine, "b1", {"SPY": 2}, 90.0)
        daily, _ = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertTrue(daily.own)

    def test_a_reconciliation_the_engine_explained_resets_the_unexplained_cash(self):
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)),
                              decisions={"b1:account.reconciliation": [{"type": "risk.reconciliation.result",
                                                                         "payload": {"classification": "matched",
                                                                                     "cash_compared": True}}]})
        snapshot(engine, "b1", {"SPY": 2}, 90.0)
        _, unexplained = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertEqual((unexplained.cash, unexplained.own), (Decimal("90.0"), True))
        self.assertIn("explained", unexplained.source)

    # -- the records a transfer adds to the engine's log (ADR 0019, amended 2026-10-21) --
    def transfer_log(self, settled_in_r2, r2_own):
        """A run whose log holds the Flex reader's status, reconciliation r1 found pending a reading, and r2.

        settled_in_r2 is the classification r2's group gives r1's pending
        difference when it decides it (None: still pending); r2_own is
        r2's own result.
        """
        def result(input_id, classification):
            return {"type": "risk.reconciliation.result", "payload": {
                "input_id": input_id, "classification": classification, "cash_compared": True}}
        r2 = ([result("r1", settled_in_r2)] if settled_in_r2 else []) + [result("r2", r2_own)]
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)),
                              decisions={"r1": [result("r1", "pending-cash-read")], "r2": r2})
        commit(engine, "flex-status:a", kind="account.flex-status", payload={
            "account_id": ACCOUNT, "state": "read", "checked_at": "2027-01-13T02:30:00Z", "covered_to": "20270111"})
        commit(engine, "r1", kind="account.reconciliation", payload={
            "as_of": "2027-01-13T15:00:00Z", "total_cash": 80.0, "currency": "USD", "unreadable": []})
        commit(engine, "r2", kind="account.reconciliation", payload={
            "as_of": "2027-01-14T15:00:00Z", "total_cash": 95.0, "currency": "USD", "unreadable": []})
        return previous_close(str(self.root / "a.log"), account_id=ACCOUNT)[1]

    def test_a_pending_cash_read_does_not_reset_the_unexplained_cash(self):
        unexplained = self.transfer_log(None, "unexplained")
        self.assertEqual(unexplained.cash, Decimal("100.0"), "neither reading's cash was explained: the starting book")

    def test_a_pending_difference_settled_explained_makes_its_reading_the_basis(self):
        # r2 decides r1's difference explained by the transfers the reader
        # recorded since, and finds its own cash unexplained: r1's cash is the
        # last the engine explained, not r2's.
        unexplained = self.transfer_log("explained", "unexplained")
        self.assertEqual(unexplained.cash, Decimal("80.0"), unexplained.source)
        self.assertIn("r1", unexplained.source)

    def test_a_pending_difference_settled_unexplained_resets_nothing(self):
        unexplained = self.transfer_log("unexplained", "matched")
        self.assertEqual(unexplained.cash, Decimal("95.0"), "r2's own cash matched: it is the basis")

    def test_a_chain_with_no_starting_book_takes_the_daily_basis_for_the_unexplained_cash(self):
        engine = LoggedEngine(str(self.root / "a.log"))
        self.assertEqual(previous_close(str(self.root / "a.log"), account_id=ACCOUNT), (None, None))
        snapshot(engine, "b1", {"SPY": 2}, 90.0)
        daily, unexplained = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertEqual((unexplained.cash, unexplained.fills, unexplained.source), (daily.cash, daily.fills,
                                                                                      daily.source))

    # -- the runs before this one, read once per run --------------------------
    def chain(self):
        """a.log, the account's first run, with a snapshot and a fill; b.log, a fresh run approving it, with a fill."""
        first = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        snapshot(first, "b1", {"SPY": 2}, 90.0)
        commit(first, "fill", kind="execution.fill", version=5, payload=FILL)
        fresh = LoggedEngine(str(self.root / "b.log"), approval=run_approval(
            ACCOUNT, previous_log="a.log", previous_log_final_hash=final_hash(self.root / "a.log")))
        commit(fresh, "fill-2", kind="execution.fill", version=5, payload=dict(FILL, fill_id="f2"))
        return fresh

    def test_the_runs_before_this_one_are_read_once_and_the_basis_kept(self):
        fresh = self.chain()
        cache = str(self.root / "pending.json.basis")
        walked = previous_close(str(self.root / "b.log"), cache, account_id=ACCOUNT)
        # The earlier run's log is never read again for this run: the basis
        # its walk found is kept beside the adapter's files.
        (self.root / "a.log").unlink()
        self.assertEqual(previous_close(str(self.root / "b.log"), cache, account_id=ACCOUNT), walked)
        commit(fresh, "fill-3", kind="execution.fill", version=5, payload=dict(FILL, fill_id="f3"))
        daily, unexplained = previous_close(str(self.root / "b.log"), cache, account_id=ACCOUNT)
        self.assertEqual((daily.positions, daily.cash, len(daily.fills)), ({"SPY": 2}, Decimal("90.0"), 3),
                         "this run's own log is read every time; only the runs before it are kept")
        self.assertEqual((unexplained.cash, len(unexplained.fills)), (Decimal("100.0"), 3))

    def test_a_kept_basis_of_another_approval_is_walked_again(self):
        self.chain()
        cache = str(self.root / "pending.json.basis")
        previous_close(str(self.root / "b.log"), cache, account_id=ACCOUNT)
        LoggedEngine(str(self.root / "c.log"), approval=run_approval(
            ACCOUNT, previous_log="b.log", previous_log_final_hash=final_hash(self.root / "b.log")))
        daily, _ = previous_close(str(self.root / "c.log"), cache, account_id=ACCOUNT)
        self.assertEqual(len(daily.fills), 2, "a fresh run's chain is walked once for it, b.log's fill included")
        self.assertIn("a.log", daily.source)

    def test_a_kept_basis_that_does_not_read_is_walked_again(self):
        self.chain()
        cache = self.root / "pending.json.basis"
        cache.write_text("{not json")
        daily, _ = previous_close(str(self.root / "b.log"), str(cache), account_id=ACCOUNT)
        self.assertEqual(daily.positions, {"SPY": 2})

    def test_a_kept_basis_whose_fields_are_malformed_is_logged_walked_again_and_replaced(self):
        self.chain()
        cache = self.root / "pending.json.basis"
        walked = previous_close(str(self.root / "b.log"), str(cache), account_id=ACCOUNT)
        good = json.loads(cache.read_text())
        broken = {
            "a fill missing its fields": lambda kept: kept["daily"]["fills"].append({}),
            "a fill on no side": lambda kept: kept["daily"]["fills"].append(dict(FILL, side="hold")),
            "a fill of no shares": lambda kept: kept["daily"]["fills"].append(dict(FILL, quantity=0)),
            "a fill at a time that is no time": lambda kept: kept["daily"]["fills"].append(
                dict(FILL, filled_at="yesterday")),
            "a fill priced at nothing": lambda kept: kept["daily"]["fills"].append(dict(FILL, price=0)),
            "a fill with a negative commission": lambda kept: kept["daily"]["fills"].append(
                dict(FILL, commission=-1)),
            "a cash that is not a number": lambda kept: kept["daily"].update(cash="NaN"),
            "a cash that is infinite": lambda kept: kept["unexplained"].update(cash="Infinity"),
            "a cash that is not text": lambda kept: kept["daily"].update(cash=90),
            "a cash held as true": lambda kept: kept["daily"].update(cash=True),
            "a cash at IBKR's unset marker": lambda kept: kept["daily"].update(cash="1.7E308"),
            "a cash at the negative unset marker": lambda kept: kept["unexplained"].update(cash="-1.7E308"),
            "a cash at the float's largest": lambda kept: kept["daily"].update(cash="1.7976931348623157E+308"),
            "a subnormal cash": lambda kept: kept["daily"].update(cash="5E-324"),
            "a negative subnormal cash": lambda kept: kept["unexplained"].update(cash="-1E-310"),
            "daily cash missing": lambda kept: kept["daily"].pop("cash"),
            "cumulative cash missing": lambda kept: kept["unexplained"].pop("cash"),
            "daily cash null": lambda kept: kept["daily"].update(cash=None),
            "cumulative cash null": lambda kept: kept["unexplained"].update(cash=None),
            "a position held as true": lambda kept: kept["daily"].update(positions={"SPY": True}),
            "a time that is not text": lambda kept: kept["daily"].update(as_of=5),
            "a basis that is not an object": lambda kept: kept.update(daily=[]),
            "a booked fill missing its fields": lambda kept: kept["later"].append({}),
            "a fill of another account": lambda kept: kept["daily"]["fills"].append(
                dict(FILL, account_id=OTHER_ACCOUNT)),
            "a booked fill of another account": lambda kept: kept["later"].append(
                dict(FILL, account_id=OTHER_ACCOUNT)),
            "an order named by no text": lambda kept: kept["complete"].append(5),
            "no booked fills": lambda kept: kept.pop("later"),
        }
        for name, spoil in broken.items():
            with self.subTest(name):
                kept = json.loads(json.dumps(good))
                spoil(kept)
                cache.write_text(json.dumps(kept))
                with self.assertLogs("ibkr", level="WARNING") as logged:
                    self.assertEqual(previous_close(str(self.root / "b.log"), str(cache), account_id=ACCOUNT), walked,
                                     "a malformed kept file is walked again, never crashes a reading")
                self.assertIn(str(cache), "\n".join(logged.output), "the file discarded is named")
                self.assertEqual(json.loads(cache.read_text()), good, "and it is replaced")

    def test_a_kept_basis_that_is_not_utf8_is_logged_walked_again_and_replaced(self):
        self.chain()
        cache = self.root / "pending.json.basis"
        walked = previous_close(str(self.root / "b.log"), str(cache), account_id=ACCOUNT)
        good = cache.read_text()
        cache.write_bytes(b"\xff\xfe{\x80")
        with self.assertLogs("ibkr", level="WARNING") as logged:
            self.assertEqual(previous_close(str(self.root / "b.log"), str(cache), account_id=ACCOUNT), walked)
        self.assertIn(str(cache), "\n".join(logged.output), "the file discarded is named")
        self.assertEqual(cache.read_text(), good, "and it is replaced")

    def test_a_missing_earlier_log_stops_naming_it(self):
        self.chain()
        (self.root / "a.log").unlink()
        with self.assertRaises(ResolveRefused) as caught:
            previous_close(str(self.root / "b.log"), str(self.root / "pending.json.basis"), account_id=ACCOUNT)
        self.assertIn("a.log", str(caught.exception))
        self.assertIn("the run before it", str(caught.exception))

    def test_a_starting_book_in_another_currency_is_never_compared(self):
        approval = run_approval(ACCOUNT, starting_book=({"SPY": 1}, 500.0))
        approval["starting_book"]["currency"] = "CAD"
        LoggedEngine(str(self.root / "a.log"), approval=approval)
        daily, unexplained = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertIn("CAD", daily.refused)
        self.assertIn("USD", daily.refused)
        self.assertEqual(unexplained.refused, daily.refused)

    # -- a book's fills are those after its as-of time (internal/reconcile) --
    def test_a_fill_the_starting_book_already_shows_is_not_counted_again(self):
        # The owner checked IBKR, which already showed an execution the
        # adapter then replays after the approval (run_approval's approved_at
        # is 2026-10-17T14:00:00Z): it is in the book, never added to it.
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({"SPY": 9}, 500.0)))
        commit(engine, "fill", kind="execution.fill", version=5, payload=dict(FILL, filled_at="2026-10-17T13:59:59Z"))
        commit(engine, "fill-2", kind="execution.fill", version=5, payload=dict(FILL, fill_id="f2", filled_at="2026-10-17T14:00:00Z"))
        daily, unexplained = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertEqual([f["fill_id"] for f in daily.fills], ["f2"])
        self.assertEqual([f["fill_id"] for f in unexplained.fills], ["f2"])

    def test_a_fill_before_the_snapshots_as_of_time_is_in_the_snapshot(self):
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        snapshot(engine, "b1", {"SPY": 2}, 90.0)  # as of 2027-01-13T21:00:00Z
        commit(engine, "fill", kind="execution.fill", version=5, payload=dict(FILL, filled_at="2027-01-13T20:59:59Z"))
        commit(engine, "fill-2", kind="execution.fill", version=5, payload=dict(FILL, fill_id="f2"))
        daily, _ = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertEqual([f["fill_id"] for f in daily.fills], ["f2"])

    def test_fills_since_selects_by_the_books_and_the_readings_times(self):
        early, inside, late = (dict(FILL, fill_id=i, filled_at=t) for i, t in (
            ("early", "2027-01-13T20:59:59Z"), ("inside", "2027-01-13T21:00:00.400Z"), ("late", "2027-01-14T22:05:00Z")))
        at = datetime(2027, 1, 13, 21, tzinfo=timezone.utc)
        read = datetime(2027, 1, 14, 22, 5, tzinfo=timezone.utc)
        self.assertEqual([f["fill_id"] for f in fills_since([late, inside, early], at, read)], ["inside"])

    # -- an earlier run's log is read only when its record hash chain holds --
    def test_a_log_whose_record_hash_chain_is_broken_stops_naming_it(self):
        self.chain()
        a = self.root / "a.log"
        text = a.read_text(encoding="utf-8")
        # A record's schema version changed: its payload hash and the log's
        # final record hash still read, its record hash does not.
        tampered = text.replace('"type":"account.snapshot","envelope_version":1,"schema_version":3',
                                '"type":"account.snapshot","envelope_version":1,"schema_version":4', 1)
        self.assertNotEqual(tampered, text, "setup: the snapshot's record")
        a.write_text(tampered, encoding="utf-8")
        with self.assertRaises(ResolveRefused) as caught:
            previous_close(str(self.root / "b.log"), account_id=ACCOUNT)
        self.assertIn("a.log", str(caught.exception))
        self.assertIn("record hash chain", str(caught.exception))

    def test_a_committed_fill_of_another_account_stops_the_walk_naming_it(self):
        # A fill is counted towards this account's book only when it names
        # this account, as the report journal is seeded (reports.OrderReportJournal):
        # another account's buy never explains this one's shares and cash
        # (ADR 0019; AGENTS.md: fail closed).
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 4000.0)))
        commit(engine, "fill-other", kind="execution.fill", version=5, payload=dict(
            FILL, account_id=OTHER_ACCOUNT, fill_id="f-other"))
        with self.assertRaises(ResolveRefused) as caught:
            previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        message = str(caught.exception)
        self.assertIn("a.log", message)
        self.assertIn("fill-other", message)
        self.assertIn("another account", message)
        self.assertNotIn(OTHER_ACCOUNT, message)

    def test_fills_move_holdings_and_cash_as_ibkr_books_them(self):
        sell = dict(FILL, fill_id="f2", side="sell", quantity=2, price=10.005, commission=0.004)
        self.assertEqual(holdings_after({"SPY": 2}, [sell]), {})
        self.assertEqual(cash_change([FILL, sell]), Decimal("-3612.25") + Decimal("20.01") - Decimal("0.00"))


# The reasons a fresh run may be approved for (docs/manual/restart.md,
# "Starting a fresh run"): IBKR's cash was not stated, so the owner checks it
# and states it. Every other reason is malformed evidence, kept for the
# developer, approving nothing.
APPROVABLE = ("missing", "null", "listed unreadable", "unpaired")


def refusal(slot, name, ident, reason):
    """The whole ResolveRefused message for a basis whose cash does not read, its advice by reason."""
    advice = ("Check IBKR and approve a fresh run with -positions, -cash and -currency USD (docs/manual/restart.md)."
              if reason in APPROVABLE else
              "This evidence is malformed or not in USD: keep every log and file exactly as it is, approve nothing "
              "and ask the developer (docs/manual/restart.md, \"Starting a fresh run\").")
    return f"{slot} book in {name}, input {ident} has no readable total_cash ({reason}). {advice}"


class BookCashTests(unittest.TestCase):
    """Only the newest applicable reading for each basis counts (docs/manual/ibkr-adapter.md)."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.cache = self.root / "pending.json.basis"
        self.first = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100)))

    def fresh(self, name="b.log", book=None, version=3):
        approval = run_approval(ACCOUNT, "a.log", final_hash(self.first.path), book)
        if version < 3:
            del approval["starting_book"]
        return LoggedEngine(str(self.root / name), approval=approval, approval_version=version)

    def bases(self, engine):
        return previous_close(str(engine.path), str(self.cache), account_id=ACCOUNT)

    def refused(self, engine, slot, name, ident, reason):
        before = self.cache.read_bytes() if self.cache.exists() else None
        with self.assertRaises(ResolveRefused) as caught:
            self.bases(engine)
        self.assertEqual(str(caught.exception), refusal(slot, name, ident, reason))
        self.assertEqual(self.cache.read_bytes() if self.cache.exists() else None, before)

    @staticmethod
    def result(ident, classification, compared=True):
        return {"type": "risk.reconciliation.result", "payload": {
            "input_id": ident, "classification": classification, "cash_compared": compared}}

    def reading(self, engine, ident, cash, *results, listed=False, at="2027-01-13T21:00:00Z"):
        engine.decisions[ident] = list(results)
        # Cash listed unreadable carries no currency, as the adapter journals
        # it (internal/event ReconciliationPayload: "an unreadable total cash
        # carries no value"), so it is refused as listed, never as a currency.
        payload = {"as_of": at, "currency": "" if listed else "USD", "unreadable": ["total-cash"] if listed else []}
        if cash != "missing":
            payload["total_cash"] = cash
        commit(engine, ident, kind="account.reconciliation", payload=payload)

    def close(self, engine, ident="b1:account.snapshot"):
        commit(engine, ident, kind="account.snapshot", version=3, payload={
            "as_of": "2027-01-13T21:00:00Z", "positions": []})

    def test_daily_missing_blocks_older_book(self):
        self.reading(self.first, "b1:account.reconciliation", "missing")
        self.close(self.first)
        self.refused(self.fresh(), "daily", "a.log", "b1:account.reconciliation", "missing")

    def test_daily_null(self):
        snapshot(self.first, "b1", {}, None)
        self.refused(self.first, "daily", "a.log", "b1:account.reconciliation", "null")

    def test_daily_listed_zero(self):
        self.reading(self.first, "b1:account.reconciliation", 0, listed=True)
        self.close(self.first)
        self.refused(self.first, "daily", "a.log", "b1:account.reconciliation", "listed unreadable")

    def test_daily_cash_that_is_not_a_finite_number_is_refused(self):
        # Decimal would read "NaN" and "Infinity", and a bool or other text
        # would raise outside the documented stop; numeric text is not a
        # stated JSON number, nor is IBKR's unset marker cash (fail closed,
        # AGENTS.md; ADR 0019, "An unavailable balance is not zero").
        for value in ("NaN", "Infinity", True, False, "abc", [1], "5.00", "0", {}, 1.7976931348623157e308,
                      -1.7976931348623157e308, 1.7e308, -1.7e308, 5e-324, -5e-324, 1e-310):
            with self.subTest(value=value):
                self.setUp()
                self.reading(self.first, "b1:account.reconciliation", value)
                self.close(self.first)
                self.refused(self.first, "daily", "a.log", "b1:account.reconciliation", "not a number")

    def test_daily_zero(self):
        # A true zero is a balance, of either sign and stated as an int or a
        # float (values.is_unset_figure; ADR 0019).
        for value in (0, 0.0, -0.0):
            with self.subTest(value=value):
                self.setUp()
                snapshot(self.first, "b1", {}, value)
                daily, cumulative = self.bases(self.first)
                self.assertEqual((daily.cash, cumulative.cash), (Decimal(0), Decimal(100)))

    def test_each_reason_gets_its_own_advice(self):
        # Only cash that was not stated may be stated afresh by the owner;
        # malformed evidence or another currency approves nothing
        # (docs/manual/restart.md, "Starting a fresh run").
        self.assertEqual(book_basis.APPROVABLE, APPROVABLE)
        for reason in APPROVABLE:
            with self.subTest(reason=reason):
                message = refusal("daily", "a.log", "X", reason)
                self.assertIn("approve a fresh run", message)
                self.assertNotIn("approve nothing", message)
        for reason in ("not an object", "invalid unreadable list", "ambiguous total_cash", "not a number",
                       "missing currency", "empty currency", "currency not text", "currency 'CAD'",
                       "ambiguous currency", "malformed pairing", "listed unreadable with a value"):
            with self.subTest(reason=reason):
                self.assertNotIn(reason, book_basis.APPROVABLE)
                message = refusal("daily", "a.log", "X", reason)
                self.assertNotIn("approve a fresh run", message)
                self.assertIn("approve nothing and ask the developer", message)

    def test_malformed_unstated_cash_escalates(self):
        # A reading whose cash was not stated is approvable only when nothing
        # else in it is malformed or in another currency; the refusal names
        # the malformed field.
        cases = (({"Total_Cash": 90, "currency": "USD", "unreadable": []}, "ambiguous total_cash"),
                 ({"total_cash": None, "TOTAL_CASH": 90, "currency": "USD", "unreadable": []},
                  "ambiguous total_cash"),
                 ({"total_cash": None, "currency": "CAD", "unreadable": "total-cash"}, "invalid unreadable list"),
                 ({"total_cash": None, "currency": "CAD", "unreadable": []}, "currency 'CAD'"),
                 ({"currency": "CAD", "unreadable": []}, "currency 'CAD'"),
                 ({"total_cash": 90, "currency": "CAD", "unreadable": ["total-cash"]}, "currency 'CAD'"),
                 # Cash listed unreadable carries no value and no currency
                 # (internal/event ReconciliationPayload).
                 ({"total_cash": 90, "currency": "", "unreadable": ["total-cash"]}, "listed unreadable with a value"),
                 ({"total_cash": "abc", "currency": "", "unreadable": ["total-cash"]},
                  "listed unreadable with a value"),
                 ({"total_cash": False, "currency": "", "unreadable": ["total-cash"]},
                  "listed unreadable with a value"),
                 ({"total_cash": 0, "currency": "USD", "unreadable": ["total-cash"]},
                  "listed unreadable with a value"),
                 ({"total_cash": 0, "unreadable": ["total-cash"]}, "missing currency"),
                 ({"total_cash": 0, "currency": "", "Currency": "CAD", "unreadable": ["total-cash"]},
                  "ambiguous currency"))
        ident = "b1:account.reconciliation"
        for n, (fields, reason) in enumerate(cases):
            with self.subTest(fields=fields):
                engine = self.fresh(f"m{n}.log")
                commit(engine, ident, kind="account.reconciliation",
                       payload={"as_of": "2027-01-13T21:00:00Z", **fields})
                self.close(engine)
                self.refused(engine, "daily", engine.path.name, ident, reason)

    def test_daily_zero_requires_unambiguous_readability(self):
        ident = "b1:account.reconciliation"
        commit(self.first, ident, kind="account.reconciliation", payload={
            "as_of": "2027-01-13T21:00:00Z", "total_cash": 0, "currency": "", "Unreadable": ["total-cash"]})
        self.close(self.first)
        self.refused(self.fresh(), "daily", "a.log", ident, "invalid unreadable list")

    def test_conflicting_cash_spellings_are_refused(self):
        ident = "b1:account.reconciliation"
        commit(self.first, ident, kind="account.reconciliation", payload={
            "as_of": "2027-01-13T21:00:00Z", "total_cash": 0, "Total_Cash": None, "currency": "USD", "unreadable": []})
        self.close(self.first)
        self.refused(self.first, "daily", "a.log", ident, "ambiguous total_cash")

    def test_explained_cash_requires_a_valid_unreadable_list(self):
        for n, fields in enumerate(({}, {"unreadable": None}, {"unreadable": "positions"}, {"unreadable": [0]},
                                    {"unreadable": ["unknown"]}, {"unreadable": ["positions", "positions"]},
                                    {"unreadable": [], "Unreadable": ["total-cash"]})):
            with self.subTest(fields=fields):
                ident = f"R{n}"
                self.first.decisions[ident] = [self.result(ident, "explained")]
                commit(self.first, ident, kind="account.reconciliation", payload={
                    "as_of": "2027-01-13T21:00:00Z", "total_cash": 0, "currency": "USD", **fields})
                self.refused(self.first, "cumulative", "a.log", ident, "invalid unreadable list")

    def test_reconciliation_cash_requires_usd_for_each_basis(self):
        cases = (({}, "missing currency"),
                 ({"currency": ""}, "empty currency"),
                 ({"currency": None}, "currency not text"),
                 ({"currency": "CAD"}, "currency 'CAD'"),
                 ({"currency": "USD", "Currency": "CAD"}, "ambiguous currency"))
        ident = "b1:account.reconciliation"
        for slot in ("daily", "cumulative"):
            for n, (fields, reason) in enumerate(cases):
                with self.subTest(slot=slot, fields=fields):
                    engine = self.fresh(f"{slot}-{n}.log")
                    if slot == "cumulative":
                        engine.decisions[ident] = [self.result(ident, "explained")]
                    commit(engine, ident, kind="account.reconciliation", payload={
                        "as_of": "2027-01-13T21:00:00Z", "total_cash": 0, "unreadable": [], **fields})
                    if slot == "daily":
                        self.close(engine)
                    self.refused(engine, slot, engine.path.name, ident, reason)

    def test_usd_reconciliation_supplies_both_bases(self):
        ident = "b1:account.reconciliation"
        self.reading(self.first, ident, 90, self.result(ident, "explained"))
        self.close(self.first)
        daily, cumulative = self.bases(self.first)
        self.assertEqual((daily.cash, cumulative.cash), (Decimal(90), Decimal(90)))

    def test_starting_book_with_ambiguous_currency_is_refused(self):
        digest = final_hash(self.first.path)
        approval = run_approval(ACCOUNT, "a.log", digest, ({}, 100))
        approval["starting_book"]["Currency"] = "CAD"
        engine = LoggedEngine(str(self.root / "b.log"), approval=approval)
        self.refused(engine, "daily", "b.log", "operator-run-approved:" + digest, "ambiguous currency")

    def test_unpaired_snapshot(self):
        self.close(self.first)
        self.refused(self.first, "daily", "a.log", "b1:account.snapshot", "unpaired")

    def test_malformed_pairing_escalates(self):
        # The adapter derives a snapshot's ID from its reconciliation's; an ID
        # without the suffix, or a mate of another input type, is malformed.
        with self.subTest(case="no suffix"):
            self.close(self.first, "no-suffix")
            self.refused(self.first, "daily", "a.log", "no-suffix", "malformed pairing")
        with self.subTest(case="mate of another type"):
            engine = self.fresh("mate.log")
            commit(engine, "b1:account.reconciliation", kind="account.snapshot", version=3, payload={
                "as_of": "2027-01-13T21:00:00Z", "positions": []})
            self.close(engine)
            self.refused(engine, "daily", "mate.log", "b1:account.snapshot", "malformed pairing")

    def test_historical_matched_missing(self):
        snapshot(self.first, "valid", {}, 90)
        self.reading(self.first, "P", "missing", self.result("P", "matched"))
        self.refused(self.fresh(), "cumulative", "a.log", "P", "missing")

    def test_explained_null(self):
        self.reading(self.first, "P", None, self.result("P", "explained"))
        self.refused(self.fresh(), "cumulative", "a.log", "P", "null")

    def test_explained_zero(self):
        self.reading(self.first, "P", 0, self.result("P", "explained"))
        self.assertEqual(self.bases(self.fresh())[1].cash, Decimal(0))

    def test_explained_listed_zero(self):
        self.reading(self.first, "P", 0, self.result("P", "explained"), listed=True)
        self.refused(self.first, "cumulative", "a.log", "P", "listed unreadable")

    def test_bad_pair_both_orders(self):
        ident = "b1:account.reconciliation"
        for slot in ("daily", "cumulative"):
            with self.subTest(slot=slot):
                engine = self.fresh(slot + ".log")
                if slot == "cumulative":
                    self.close(engine)
                self.reading(engine, ident, None, self.result(ident, "matched"))
                if slot == "daily":
                    self.close(engine)
                self.refused(engine, slot, engine.path.name, ident, "null")

    def pending(self, cash):
        engine = self.fresh()
        self.reading(engine, "P", cash, self.result("P", "pending-cash-read"))
        return engine

    def settle(self, engine, outcome="explained", own="unexplained"):
        self.reading(engine, "Q", 95, self.result("P", outcome), self.result("Q", own),
                     at="2027-01-14T16:00:00Z")

    def test_no_reset_until_explained(self):
        self.assertEqual(self.bases(self.pending(None))[1].cash, Decimal(100))

    def test_unexplained_settlement(self):
        engine = self.pending(None)
        self.settle(engine, outcome="unexplained")
        self.assertEqual(self.bases(engine)[1].cash, Decimal(100))

    def test_uncompared_missing(self):
        self.reading(self.first, "P", "missing", self.result("P", "matched", False))
        self.assertEqual(self.bases(self.first)[1].cash, Decimal(100))

    def test_settled_uses_p_cutoff(self):
        engine = self.pending(80)
        commit(engine, "fill", kind="execution.fill", version=5, payload=FILL)
        self.settle(engine)
        basis = self.bases(engine)[1]
        self.assertEqual((basis.cash, basis.as_of, basis.fills),
                         (Decimal(80), datetime(2027, 1, 13, 21, tzinfo=timezone.utc), [FILL]))

    def test_late_p_missing(self):
        engine = self.pending("missing")
        self.settle(engine)
        self.refused(engine, "cumulative", "b.log", "P", "missing")

    def test_delayed_p_null_after_cache(self):
        engine = self.pending(None)
        self.assertEqual(self.bases(engine)[1].cash, Decimal(100))
        self.assertTrue(self.cache.exists())
        commit(engine, "fill", kind="execution.fill", version=5, payload=FILL)
        self.reading(engine, "between", 85, self.result("between", "unexplained"))
        self.assertEqual(self.bases(engine)[1].fills, [FILL])
        self.settle(engine)
        self.refused(engine, "cumulative", "b.log", "P", "null")

    def test_q_also_matches(self):
        engine = self.pending(None)
        self.settle(engine, own="matched")
        self.assertEqual(self.bases(engine)[1].cash, Decimal(95))

    def test_approval_missing_or_null(self):
        digest = final_hash(self.first.path)
        for reason in ("missing", "null"):
            with self.subTest(reason=reason):
                approval = run_approval(ACCOUNT, "a.log", digest, ({}, None))
                if reason == "missing":
                    del approval["starting_book"]["total_cash"]
                engine = LoggedEngine(str(self.root / (reason + ".log")), approval=approval)
                self.refused(engine, "daily", engine.path.name, "operator-run-approved:" + digest, reason)

    def test_empty_approval_cannot_clear(self):
        snapshot(self.first, "bad", {}, None)
        self.refused(self.fresh(), "daily", "a.log", "bad:account.reconciliation", "null")

    def test_ordinary_inheritance(self):
        for version in (1, 2, 3):
            with self.subTest(version=version):
                daily, cumulative = self.bases(self.fresh(f"v{version}.log", version=version))
                self.assertEqual((daily.cash, cumulative.cash), (Decimal(100), Decimal(100)))

    def test_daily_only_zero(self):
        engine = LoggedEngine(str(self.root / "alone.log"))
        snapshot(engine, "b1", {"SPY": 2}, 0)
        daily, cumulative = self.bases(engine)
        self.assertTrue(daily.cashless)
        self.assertEqual(daily.cash, Decimal(0))
        self.assertEqual(cumulative, daily._replace(positions={}))

    def test_cache_zero(self):
        # A zero for either basis must survive a cache hit (ADR 0019).
        first = self.fresh("zero.log", book=({}, 0))
        fresh = LoggedEngine(str(self.root / "next.log"), approval=run_approval(
            ACCOUNT, first.path.name, final_hash(first.path)))
        walked = self.bases(fresh)
        first.path.unlink()
        self.assertEqual(self.bases(fresh), walked)
        self.assertEqual([basis.cash for basis in walked], [Decimal(0), Decimal(0)])

    def test_v5_cache_rebuilds_and_stops(self):
        self.reading(self.first, "b1:account.reconciliation", 0, listed=True)
        self.close(self.first)
        engine = self.fresh()
        old = {"version": 5, "key": {"run": "b.log", "previous_log": "a.log",
                                    "previous_log_final_hash": final_hash(self.first.path)},
               "daily": {"positions": {}, "cash": "0", "fills": [], "source": "a.log", "refused": "",
                         "as_of": "2027-01-13T21:00:00+00:00", "cashless": True},
               "unexplained": None, "later": [], "complete": []}
        self.cache.write_text(json.dumps(old))
        self.refused(engine, "daily", "a.log", "b1:account.reconciliation", "listed unreadable")

    def test_v6_cache_from_before_the_currency_check_is_walked_again(self):
        # A version 6 file was written before each basis's reading needed
        # USD: its basis is never taken, the log is walked again and refuses
        # the reading in another currency (docs/manual/ibkr-adapter.md,
        # "The book basis").
        ident = "b1:account.reconciliation"
        commit(self.first, ident, kind="account.reconciliation", payload={
            "as_of": "2027-01-13T21:00:00Z", "total_cash": 90, "currency": "CAD", "unreadable": []})
        self.close(self.first)
        engine = self.fresh()
        kept = {"positions": {}, "cash": "90", "fills": [], "source": "a.log", "refused": "",
                "as_of": "2027-01-13T21:00:00+00:00", "cashless": False}
        old = {"version": 6, "key": {"run": "b.log", "previous_log": "a.log",
                                    "previous_log_final_hash": final_hash(self.first.path)},
               "daily": kept, "unexplained": dict(kept, as_of="2026-10-17T14:00:00+00:00"),
               "later": [], "complete": []}
        self.cache.write_text(json.dumps(old))
        self.refused(engine, "daily", "a.log", ident, "currency 'CAD'")

    def test_v7_null_slot_is_absence(self):
        first = LoggedEngine(str(self.root / "alone.log"))
        snapshot(first, "b1", {}, 0)
        fresh = LoggedEngine(str(self.root / "next.log"), approval=run_approval(
            ACCOUNT, first.path.name, final_hash(first.path)))
        daily, cumulative = self.bases(fresh)
        kept = json.loads(self.cache.read_text())
        self.assertEqual(kept["version"], 7)
        self.assertIsNone(kept["unexplained"])
        first.path.unlink()
        self.assertEqual(self.bases(fresh), (daily, daily._replace(positions={})))
        self.assertTrue(cumulative.cashless)

    def test_bad_slot_not_promoted(self):
        self.reading(self.first, "P", 0, self.result("P", "explained"), listed=True)
        self.close(self.first)
        daily = self.fresh("daily.log")
        snapshot(daily, "valid", {}, 90)
        with self.subTest(slot="cumulative"):
            self.refused(daily, "cumulative", "a.log", "P", "listed unreadable")
        cumulative = self.fresh("cumulative.log")
        self.reading(cumulative, "Q", 80, self.result("Q", "matched"))
        with self.subTest(slot="daily"):
            self.refused(cumulative, "daily", "a.log", "b1:account.snapshot", "unpaired")

    def test_satisfied_slot_ignores_older_bad(self):
        snapshot(self.first, "bad", {}, None)
        daily = self.fresh()
        snapshot(daily, "good", {}, 90, version=4)
        for _ in range(2):
            current, earlier = self.bases(daily)
            self.assertEqual((current.cash, earlier.cash), (Decimal(90), Decimal(100)))
            self.assertTrue(current.cashless)

    def test_satisfied_cumulative_ignores_older_bad(self):
        self.reading(self.first, "P", None, self.result("P", "explained"))
        engine = self.fresh()
        self.reading(engine, "Q", 80, self.result("Q", "matched"))
        for _ in range(2):
            daily, cumulative = self.bases(engine)
            self.assertEqual((daily.cash, cumulative.cash), (Decimal(100), Decimal(80)))

    def test_current_verified_reset_agrees_with_and_without_cache(self):
        snapshot(self.first, "b1", {}, 90)
        engine = self.fresh()
        self.assertTrue(self.bases(engine)[0].cashless)
        self.reading(engine, "Q", 80, self.result("Q", "matched"), at="2027-01-14T16:00:00Z")
        warm = self.bases(engine)
        self.assertEqual(warm, previous_close(str(engine.path), account_id=ACCOUNT))
        self.assertFalse(warm[0].cashless)
        self.assertEqual(warm[1].cash, Decimal(80))

    def test_warm_cache_bad_current(self):
        engine = self.fresh()
        self.assertEqual(self.bases(engine)[0].cash, Decimal(100))
        self.assertTrue(self.cache.exists())
        snapshot(engine, "bad", {}, None)
        self.refused(engine, "daily", "b.log", "bad:account.reconciliation", "null")

    def test_cache_miss_rebuilds(self):
        snapshot(self.first, "good", {}, 90)
        engine = self.fresh()
        walked = self.bases(engine)
        self.assertEqual([basis.cash for basis in walked], [Decimal(90), Decimal(100)])
        good = json.loads(self.cache.read_text())
        for stale in ({"key": {}}, {"version": 4}):
            with self.subTest(stale=stale):
                self.cache.write_text(json.dumps(dict(good, daily=None, **stale)))
                with self.assertNoLogs("ibkr", level="WARNING"):
                    self.assertEqual(self.bases(engine), walked)
                self.assertEqual(json.loads(self.cache.read_text()), good)

    def test_rebuild_bad_history(self):
        self.cache.write_text("{")
        snapshot(self.first, "bad", {}, None)
        with self.assertLogs("ibkr", level="WARNING") as logged:
            self.refused(self.fresh(), "daily", "a.log", "bad:account.reconciliation", "null")
        self.assertIn(f"the kept bases file {self.cache} does not read", logged.output[0])

    def test_a_malformed_kept_file_is_left_when_this_run_holds_a_basis(self):
        # Only a walk for both historical bases rewrites the kept file
        # (previous_close), so the warning never says it is replaced.
        engine = self.fresh()
        snapshot(engine, "good", {}, 90)
        self.cache.write_text("{")
        with self.assertLogs("ibkr", level="WARNING") as logged:
            daily, cumulative = self.bases(engine)
        self.assertEqual((daily.cash, cumulative.cash), (Decimal(90), Decimal(100)))
        self.assertIn("rewritten only when this run's log holds neither basis", logged.output[0])
        self.assertNotIn("replac", logged.output[0])
        self.assertEqual(self.cache.read_text(), "{")

    def test_rebuild_chain_fault(self):
        engine = self.fresh()
        self.bases(engine)
        original = self.first.path.read_text()
        for fault in ("hash", "missing"):
            with self.subTest(fault=fault):
                self.cache.write_text("{")
                if fault == "hash":
                    self.first.path.write_text(original.replace('"source":"engine"', '"source":"changed"', 1))
                else:
                    self.first.path.unlink()
                with self.assertLogs("ibkr", level="WARNING"), self.assertRaisesRegex(ResolveRefused, "a[.]log"):
                    self.bases(engine)
                self.assertEqual(self.cache.read_text(), "{")


def order_fill(client, ident, commission, minute, side="buy", instrument="TLT", day="2027-01-14T15"):
    """A synthetic one-dollar fill of one share for order client, charged commission (as internal/reconcile's
    commission tests build theirs, so the two implementations are pinned to the same figures)."""
    return {"account_id": ACCOUNT, "client_order_id": client, "fill_id": ident, "instrument_id": instrument,
            "side": side, "quantity": 1, "price": 1, "commission": commission,
            "filled_at": "{}:{:02d}:00Z".format(day, minute)}


class CommissionPerOrderTests(unittest.TestCase):
    """IBKR rounds an order's commission once, on the exact sum of its fills' commissions, and the engine books it
    so (ADR 0019, amended 2026-12-02; internal/reconcile's OrderFillChange): each fill books the order's rounded
    running commission through it less the rounded running commission before it. The figures are those of
    internal/reconcile's commission tests."""

    def test_an_orders_commission_is_rounded_once(self):
        fills = [order_fill("tw-1", "exec-{}".format(n), 0.004, n) for n in (1, 2, 3)]
        # Rounded fill by fill each 0.004 is nothing; the order's 0.012 is a cent.
        self.assertEqual(cash_change(fills), Decimal("-3.01"))

    def test_several_interleaved_orders_round_each_order_once(self):
        commissions = [0.003, 0.0049, 0.005, 0.003, 0.0049, 0.005, 0.003]
        self.assertEqual(sum(cents(Decimal(str(c))) for c in commissions), Decimal("0.02"),
                         "the fixture no longer separates the rules")
        orders = ["tw-a", "tw-b", "tw-c", "tw-a", "tw-b", "tw-c", "tw-a"]
        fills = [order_fill(o, "exec-{}".format(n), c, n) for n, (o, c) in enumerate(zip(orders, commissions), 1)]
        # 0.009, 0.0098 and 0.010 each round to a cent: 7.00 + 0.03.
        self.assertEqual(cash_change(fills), Decimal("-7.03"))

    def test_each_fills_cents_are_the_orders_running_rounded_total(self):
        fills = [order_fill("tw-1", "exec-1", 0.004, 1), order_fill("tw-1", "exec-2", 0.004, 2),
                 order_fill("tw-1", "exec-3", 0.004, 3), order_fill("tw-1", "exec-4", 1.0, 4)]
        self.assertEqual(commission_cents(fills), [Decimal("0.00"), Decimal("0.01"), Decimal("0.00"),
                                                   Decimal("1.00")])
        # A fill of another order before it does not count toward this one's.
        self.assertEqual(commission_cents([order_fill("tw-2", "exec-9", 0.004, 5)],
                                          [order_fill("tw-1", "exec-1", 0.004, 1)]), [Decimal("0.00")])

    def test_an_orders_commission_is_booked_in_the_order_its_fills_were_made(self):
        # internal/reconcile's TestAnOrdersCommissionIsBookedInTheOrderItsFillsWereMade:
        # the fill made first is journalled second; the cents follow the
        # times (FilledAt to the second), the journal's order only within a
        # second.
        late = order_fill("tw-1", "exec-late", 0.004, 3)    # journalled first, made at minute 3
        early = order_fill("tw-1", "exec-early", 0.004, 1)  # journalled second, made at minute 1
        same = dict(order_fill("tw-1", "exec-same", 0.004, 3), filled_at="2027-01-14T15:03:00.700Z")
        made = [late, early, same]                            # same: journalled third, in late's second
        self.assertEqual(commission_cents(made), [Decimal("0.01"), Decimal("0.00"), Decimal("0.00")])
        # A book between the two minutes holds the early fill: only the
        # later fills bridge it, the order's 0.012 rounded less its 0.004
        # rounded, a cent.
        self.assertEqual(cash_change([late, same], made), Decimal("-2.01"))
        self.assertEqual(cash_change([early], made), Decimal("-1.00"))
        # A fill still in the outbox but made earlier moves the cents of the
        # journalled fills made after it, never the order's total.
        self.assertEqual(commission_cents([late], [late]), [Decimal("0.00")])
        self.assertEqual(commission_cents([late, early], [late, early]), [Decimal("0.01"), Decimal("0.00")])

    def test_a_sells_commission_is_rounded_per_order_too(self):
        fills = [order_fill("tw-s", "exec-{}".format(n), 0.004, n, side="sell", instrument="SPY") for n in (1, 2)]
        self.assertEqual(cash_change(fills), Decimal("1.99"))

    def test_cents_round_the_decimal_half_away_from_zero(self):
        # internal/reconcile's TestCentsRoundsHalfAwayFromZero and
        # TestCentsRoundsTheDecimalNotItsBinaryNeighbour, figure for figure.
        for x, want in {512.3: 51230, -4700: -470000, 0.005: 1, -0.005: -1, 273.51: 27351, 0.145: 15, 1.005: 101,
                        2.195: 220, 1.025: 103, -0.145: -15, -1.005: -101, 0.144: 14, 1.0049: 100}.items():
            with self.subTest(x):
                self.assertEqual(cents(Decimal(str(x))), Decimal(want) / 100)
        buy = dict(order_fill("tw-1", "f", 0.145, 1), quantity=3, price=1.005)
        self.assertEqual(cash_change([buy]), Decimal("-3.17"))
        sell = dict(order_fill("tw-2", "f", 0.145, 1, side="sell"), quantity=7, price=2.195)
        self.assertEqual(cash_change([sell]), Decimal("15.22"))

    def test_an_orders_half_cent_is_rounded_on_its_sum(self):
        # Two quarter cents are nothing fill by fill and a half cent, a whole
        # cent away from zero, as the order's; a sum just under the half is
        # nothing either way.
        self.assertEqual(cash_change([order_fill("tw-1", "a", 0.0025, 1), order_fill("tw-1", "b", 0.0025, 2)]),
                         Decimal("-2.01"))
        self.assertEqual(cash_change([order_fill("tw-1", "a", 0.0025, 1), order_fill("tw-1", "b", 0.0024, 2)]),
                         Decimal("-2.00"))

    def test_a_window_after_some_of_an_orders_fills_takes_them_as_its_base(self):
        # A book taken between two fills of an order: the fills after it
        # book the rounded running total less what those before booked,
        # however the window was cut (fills_since).
        first, second, third = (order_fill("tw-1", "exec-{}".format(n), 0.004, n) for n in (1, 2, 3))
        booked = [first, second, third]
        self.assertEqual(cash_change([second, third], booked), Decimal("-2.01"))
        self.assertEqual(cash_change([third], booked), Decimal("-1.00"))
        self.assertEqual(cash_change([second], booked), Decimal("-1.01"))
        self.assertEqual(cash_change([second]), Decimal("-1.00"), "without its base the fill is the order's first")
        # The window is booked in the journal's order, whatever order it is given in.
        self.assertEqual(cash_change([third, second], booked), Decimal("-2.01"))
        # A fill not yet in the journal (one still in the outbox) is booked after it.
        fourth = order_fill("tw-1", "exec-4", 0.004, 4)
        # Running 0.016 is two cents, 0.012 one: it books a cent.
        self.assertEqual(commission_cents([fourth], booked), [Decimal("0.01")])
        # A redelivered execution is booked once, as the engine applies it once.
        self.assertEqual(commission_cents([third], [first, second, dict(first), third]), [Decimal("0.00")])


class BookedFillsTests(unittest.TestCase):
    """previous_close's bases carry the fills booked before and with theirs, in journal order (Basis.booked): every
    fill of an order the window may hold, back to the decision that released it."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.root = Path(self.dir.name)

    def released(self, client):
        return {"type": RELEASED, "payload": {"client_order_id": client, "send": True}}

    def test_an_orders_fills_before_the_book_are_its_base(self):
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        before = order_fill("tw-1", "exec-1", 0.004, 30, day="2027-01-13T20")
        commit(engine, "fill-1", kind="execution.fill", version=5, payload=before)
        snapshot(engine, "b1", {"TLT": 1}, 98.99)  # as of 2027-01-13T21:00:00Z
        after = order_fill("tw-1", "exec-2", 0.004, 1)
        commit(engine, "fill-2", kind="execution.fill", version=5, payload=after)
        daily, unexplained = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertEqual(daily.fills, [after])
        self.assertEqual(daily.booked, [before, after])
        self.assertEqual(cash_change(daily.fills, daily.booked), Decimal("-1.01"))
        self.assertEqual(unexplained.booked, daily.booked)

    def test_a_fill_journalled_after_the_book_but_stamped_before_it_is_in_the_base(self):
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        snapshot(engine, "b1", {"TLT": 1}, 98.99)
        replayed = order_fill("tw-1", "exec-1", 0.004, 59, day="2027-01-13T20")
        commit(engine, "fill-1", kind="execution.fill", version=5, payload=replayed)
        after = order_fill("tw-1", "exec-2", 0.004, 1)
        commit(engine, "fill-2", kind="execution.fill", version=5, payload=after)
        daily, _ = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertEqual(daily.fills, [after])
        self.assertEqual(cash_change(daily.fills, daily.booked), Decimal("-1.01"))

    def test_an_order_begun_in_an_earlier_run_takes_its_fills_there_as_its_base(self):
        cache = str(self.root / "pending.json.basis")
        first = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        before = order_fill("tw-1", "exec-1", 0.004, 30, day="2027-01-13T20")
        commit(first, "fill-1", kind="execution.fill", version=5, payload=before)
        snapshot(first, "b1", {"TLT": 1}, 98.99)
        fresh = LoggedEngine(str(self.root / "b.log"), approval=run_approval(
            ACCOUNT, previous_log="a.log", previous_log_final_hash=final_hash(self.root / "a.log")))
        after = order_fill("tw-1", "exec-2", 0.004, 1)
        commit(fresh, "fill-2", kind="execution.fill", version=5, payload=after)
        for _ in range(2):  # walked, then kept
            daily, _ = previous_close(str(self.root / "b.log"), cache, account_id=ACCOUNT)
            self.assertEqual(daily.fills, [after])
            self.assertEqual(cash_change(daily.fills, daily.booked), Decimal("-1.01"))

    def test_an_order_named_only_by_this_run_takes_its_earlier_fills_as_its_base_on_the_first_walk(self):
        # The earlier run's fill of tw-X comes before a fill of tw-Y, which
        # is all the earlier runs' fills name; only this run's fill names
        # tw-X. The first walk books tw-X back to its release as the kept
        # one does.
        cache = str(self.root / "pending.json.basis")
        first = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)),
                             decisions={"bar1": [self.released("tw-Y")], "bar2": [self.released("tw-X")],
                                        "b1:account.reconciliation": [{"type": "risk.reconciliation.result",
                                                                       "payload": {"classification": "matched",
                                                                                   "cash_compared": True}}]})
        commit(first, "bar1", kind="market.bar.completed", version=2)
        commit(first, "bar2", kind="market.bar.completed", version=2)
        x1 = order_fill("tw-X", "x1", 0.004, 30, day="2027-01-13T20")
        commit(first, "fill-x1", kind="execution.fill", version=5, payload=x1)
        snapshot(first, "b1", {"TLT": 1}, 98.99)
        y1 = order_fill("tw-Y", "y1", 0.004, 59, day="2027-01-13T21")
        commit(first, "fill-y1", kind="execution.fill", version=5, payload=y1)
        fresh = LoggedEngine(str(self.root / "b.log"), approval=run_approval(
            ACCOUNT, previous_log="a.log", previous_log_final_hash=final_hash(self.root / "a.log")))
        x2 = order_fill("tw-X", "x2", 0.004, 1)
        commit(fresh, "fill-x2", kind="execution.fill", version=5, payload=x2)
        for _ in range(2):  # walked, then kept
            daily, _ = previous_close(str(self.root / "b.log"), cache, account_id=ACCOUNT)
            self.assertEqual([f["fill_id"] for f in daily.booked], ["x1", "y1", "x2"])
            self.assertEqual(cash_change([x2], daily.booked), Decimal("-1.01"))

    def test_an_order_named_only_by_a_fill_not_yet_journalled_takes_its_journalled_fills_as_its_base(self):
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        before = order_fill("tw-1", "exec-1", 0.004, 30, day="2027-01-13T20")
        commit(engine, "fill-1", kind="execution.fill", version=5, payload=before)
        snapshot(engine, "b1", {"TLT": 1}, 98.99)
        pending = order_fill("tw-1", "exec-2", 0.004, 1)
        daily, _ = previous_close(str(self.root / "a.log"), orders={"tw-1"}, account_id=ACCOUNT)
        self.assertEqual(daily.booked, [before])
        self.assertEqual(cash_change([pending], daily.booked + [pending]), Decimal("-1.01"))

    def test_the_walk_for_an_orders_fills_stops_at_its_release(self):
        LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        fresh = LoggedEngine(str(self.root / "b.log"), approval=run_approval(
            ACCOUNT, previous_log="a.log", previous_log_final_hash=final_hash(self.root / "a.log")),
            decisions={"bar": [self.released("tw-1")],
                       "b1:account.reconciliation": [{"type": "risk.reconciliation.result",
                                                      "payload": {"classification": "matched",
                                                                  "cash_compared": True}}]})
        commit(fresh, "bar", kind="market.bar.completed", version=2)
        before = order_fill("tw-1", "exec-1", 0.004, 30, day="2027-01-13T20")
        commit(fresh, "fill-1", kind="execution.fill", version=5, payload=before)
        snapshot(fresh, "b1", {"TLT": 1}, 98.99)
        after = order_fill("tw-1", "exec-2", 0.004, 1)
        commit(fresh, "fill-2", kind="execution.fill", version=5, payload=after)
        # Both bases are this run's, and the order was released in it: the
        # run before is never read.
        (self.root / "a.log").unlink()
        daily, unexplained = previous_close(str(self.root / "b.log"), account_id=ACCOUNT)
        self.assertEqual(daily.booked, [before, after])
        self.assertEqual(cash_change(unexplained.fills, unexplained.booked), Decimal("-1.01"))


class StartupWalkTests(unittest.TestCase):
    """The adapter's walk reads every required log itself, never a kept file (docs/manual/ibkr-adapter.md, "The book basis")."""

    setUp = BookBasisTests.setUp
    chain = BookBasisTests.chain

    def inherited(self, released_in_b):
        """z.log, then a.log approving it with a starting book, then b.log, bookless, releasing tw-1 when asked; z.log lost.

        Both of b.log's bases are a.log's starting book, so z.log, older than
        both, is not a required log (ADR 0027; ADR 0019, fail closed).
        """
        LoggedEngine(str(self.root / "z.log"), approval=run_approval(ACCOUNT, starting_book=({}, 50.0)))
        LoggedEngine(str(self.root / "a.log"), approval=run_approval(
            ACCOUNT, previous_log="z.log", previous_log_final_hash=final_hash(self.root / "z.log"),
            starting_book=({}, 100.0)))
        decisions = {"bar": [BookedFillsTests.released(self, "tw-1")]} if released_in_b else {}
        fresh = LoggedEngine(str(self.root / "b.log"), approval=run_approval(
            ACCOUNT, previous_log="a.log", previous_log_final_hash=final_hash(self.root / "a.log")),
            decisions=decisions)
        commit(fresh, "bar", kind="market.bar.completed", version=2)
        (self.root / "z.log").unlink()
        return fresh

    def test_a_committed_fill_of_an_order_this_run_released_reads_no_older_log(self):
        fresh = self.inherited(released_in_b=True)
        fill = order_fill("tw-1", "exec-1", 0.004, 1)
        commit(fresh, "fill-1", kind="execution.fill", version=5, payload=fill)
        cache = self.root / "pending.json.basis"
        daily, unexplained = previous_close(str(self.root / "b.log"), str(cache), fresh=True, account_id=ACCOUNT)
        self.assertEqual((daily.cash, daily.fills, daily.booked), (Decimal("100.0"), [fill], [fill]))
        self.assertEqual(unexplained.cash, Decimal("100.0"))
        self.assertEqual(json.loads(cache.read_text())["complete"], [],
                         "the kept file holds the runs before this one, never this run's own orders")

    def test_a_queued_fill_of_an_order_this_run_released_reads_no_older_log(self):
        self.inherited(released_in_b=True)
        cache = self.root / "pending.json.basis"
        daily, unexplained = previous_close(str(self.root / "b.log"), str(cache), orders={"tw-1"}, fresh=True, account_id=ACCOUNT)
        self.assertEqual((daily.cash, daily.booked, unexplained.cash), (Decimal("100.0"), [], Decimal("100.0")))
        self.assertEqual(json.loads(cache.read_text())["complete"], [])

    def test_a_fill_of_an_order_an_earlier_run_released_still_needs_its_history(self):
        fresh = self.inherited(released_in_b=False)
        commit(fresh, "fill-1", kind="execution.fill", version=5, payload=order_fill("tw-1", "exec-1", 0.004, 1))
        for orders in ((), {"tw-1"}):
            with self.subTest(orders=orders), self.assertRaisesRegex(
                    ResolveRefused, "names z[.]log, the run before it, but that log cannot be read"):
                previous_close(str(self.root / "b.log"), str(self.root / "pending.json.basis"), orders=orders,
                               fresh=True, account_id=ACCOUNT)

    def test_a_fresh_walk_stops_on_a_missing_log_even_with_a_matching_kept_file(self):
        self.chain()
        cache = str(self.root / "pending.json.basis")
        previous_close(str(self.root / "b.log"), cache, account_id=ACCOUNT)
        (self.root / "a.log").unlink()
        with self.assertRaisesRegex(ResolveRefused, "names a[.]log, the run before it, but that log cannot be read"):
            previous_close(str(self.root / "b.log"), cache, fresh=True, account_id=ACCOUNT)

    def test_a_fresh_walk_ignores_an_edited_kept_file_and_replaces_it(self):
        self.chain()
        cache = self.root / "pending.json.basis"
        walked = previous_close(str(self.root / "b.log"), str(cache), account_id=ACCOUNT)
        good = cache.read_text()
        edited = json.loads(good)
        edited["daily"]["cash"] = "12345"
        cache.write_text(json.dumps(edited))
        self.assertEqual(previous_close(str(self.root / "b.log"), str(cache), fresh=True, account_id=ACCOUNT), walked)
        self.assertEqual(json.loads(cache.read_text()), json.loads(good))

    def test_a_failed_refresh_names_the_kept_file_and_keeps_the_previous_one(self):
        from unittest import mock
        self.chain()
        cache = self.root / "pending.json.basis"
        previous_close(str(self.root / "b.log"), str(cache), account_id=ACCOUNT)
        before = cache.read_bytes()
        for target in ("json.dump", "os.fsync", "os.replace"):
            with self.subTest(target), mock.patch(target, side_effect=OSError(5, "Input/output error")):
                with self.assertRaises(OSError) as caught:
                    previous_close(str(self.root / "b.log"), str(cache), fresh=True, account_id=ACCOUNT)
                self.assertIn(str(cache), str(caught.exception))
                self.assertIsInstance(caught.exception.__cause__, OSError)
                self.assertEqual(cache.read_bytes(), before)
        real_open = open

        class FlushFails:
            """The temporary file as written, whose flush fails as a full or failing disk's would."""

            def __init__(self, *args, **kwargs):
                self.f = real_open(*args, **kwargs)

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                self.f.close()

            def write(self, data):
                return self.f.write(data)

            def fileno(self):
                return self.f.fileno()

            def flush(self):
                raise OSError(28, "No space left on device")

        with self.subTest("flush"), mock.patch("book_basis.open", FlushFails, create=True):
            with self.assertRaises(OSError) as caught:
                previous_close(str(self.root / "b.log"), str(cache), fresh=True, account_id=ACCOUNT)
            self.assertIn(str(cache), str(caught.exception))
            self.assertIn("No space left on device", str(caught.exception))
            self.assertEqual(cache.read_bytes(), before)
        tmp = Path(str(cache) + ".tmp")
        for target in ("json.dump", "os.fsync", "os.replace"):
            with self.subTest(target + " without an errno"), mock.patch(target, side_effect=OSError("disk gone")):
                with self.assertRaises(OSError) as caught:
                    previous_close(str(self.root / "b.log"), str(cache), fresh=True, account_id=ACCOUNT)
                said = str(caught.exception)
                self.assertIn(str(cache), said)
                self.assertNotIn("Errno None", said)
                self.assertFalse(tmp.exists(), "no temporary file is left behind")
                self.assertEqual(cache.read_bytes(), before)
        with self.subTest("an errno is kept"), mock.patch("os.fsync", side_effect=OSError(5, "Input/output error")):
            with self.assertRaises(OSError) as caught:
                previous_close(str(self.root / "b.log"), str(cache), fresh=True, account_id=ACCOUNT)
            self.assertEqual(caught.exception.errno, 5)
            self.assertFalse(tmp.exists(), "no temporary file is left behind")
        with self.subTest("a failed removal keeps the named error"), \
                mock.patch("os.fsync", side_effect=OSError(5, "Input/output error")), \
                mock.patch("os.unlink", side_effect=PermissionError(13, "Permission denied")):
            with self.assertRaises(OSError) as caught:
                previous_close(str(self.root / "b.log"), str(cache), fresh=True, account_id=ACCOUNT)
            said = str(caught.exception)
            self.assertIn("the kept bases file {} could not be written".format(cache), said)
            self.assertEqual(caught.exception.errno, 5)
            self.assertEqual(cache.read_bytes(), before)

    def test_a_reconciliation_that_is_not_an_object_is_refused_by_name(self):
        # A null payload is a mate that is there, never an unpaired snapshot.
        for n, payload in enumerate((7, None)):
            with self.subTest(payload=payload):
                name = f"a{n}.log"
                engine = LoggedEngine(str(self.root / name), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
                if payload is None:
                    commit_null(engine, "b1:account.reconciliation", "account.reconciliation")
                else:
                    commit(engine, "b1:account.reconciliation", kind="account.reconciliation", payload=payload)
                commit(engine, "b1:account.snapshot", kind="account.snapshot", version=3, payload={
                    "as_of": "2027-01-13T21:00:00Z", "positions": []})
                with self.assertRaises(ResolveRefused) as caught:
                    previous_close(str(self.root / name), fresh=True, account_id=ACCOUNT)
                self.assertEqual(str(caught.exception),
                                 refusal("daily", name, "b1:account.reconciliation", "not an object"))

    def test_an_explained_reconciliation_that_is_null_is_refused_by_name(self):
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        engine.decisions["R"] = [{"type": "risk.reconciliation.result", "payload": {
            "input_id": "R", "classification": "explained", "cash_compared": True}}]
        commit_null(engine, "R", "account.reconciliation")
        with self.assertRaises(ResolveRefused) as caught:
            previous_close(str(self.root / "a.log"), fresh=True, account_id=ACCOUNT)
        self.assertEqual(str(caught.exception), refusal("cumulative", "a.log", "R", "not an object"))

    def test_an_approval_naming_a_file_with_a_nul_is_refused_before_it_is_opened(self):
        LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        LoggedEngine(str(self.root / "b.log"), approval=run_approval(
            ACCOUNT, previous_log="bad\x00.log", previous_log_final_hash=final_hash(self.root / "a.log")))
        with self.assertRaisesRegex(ResolveRefused, "names previous_log 'bad[\\\\]x00[.]log', not a log file name"):
            previous_close(str(self.root / "b.log"), fresh=True, account_id=ACCOUNT)


class DuplicateExecutionTests(unittest.TestCase):
    """One IBKR execution (fill_id) at most once in each list the adapter counts since the previous close, pending
    included: a second copy stops previous_close before it returns a basis or keeps one (docs/manual/reconciliation.md,
    "What can go wrong"; AGENTS.md: fail closed). Synthetic figures only."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.root = Path(self.dir.name)

    def earlier(self, name, *copies, book=None):
        """A chain: name-a.log states a starting book, then commits copies ((input ID, payload, version)) after
        it; name-b.log is a fresh run stating book ((positions, total cash); none when None). (fresh log, kept file
        path)."""
        first, fresh = str(self.root / (name + "-a.log")), str(self.root / (name + "-b.log"))
        engine = LoggedEngine(first, approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        for ident, payload, version in copies:
            engine.committed.pop(ident, None)
            commit(engine, ident, kind="execution.fill", version=version, payload=payload)
        LoggedEngine(fresh, approval=run_approval(ACCOUNT, previous_log=Path(first).name,
                                                  previous_log_final_hash=final_hash(first), starting_book=book))
        return fresh, str(self.root / (name + ".basis"))

    @staticmethod
    def queued(*copies):
        """Outbox entries, as the loop passes them, of copies ((entry ID, payload) or with a version third)."""
        return [{"id": copy[0], "event_type": "execution.fill", "schema_version": copy[2] if len(copy) > 2 else 5,
                 "payload": copy[1]} for copy in copies]

    def refusal(self, *args, **kwargs):
        with self.assertRaises(ResolveRefused) as caught:
            previous_close(*args, account_id=ACCOUNT, **kwargs)
        message = str(caught.exception)
        self.assertIn("IBKR execution {} is in the fills counted since the previous close more than once"
                      .format(_shown_name(FILL["fill_id"])), message)
        self.assertIn("none is counted", message)
        self.assertIn("docs/manual/reconciliation.md", message)
        self.assertNotIn(ACCOUNT, message)
        self.assertNotIn(OTHER_ACCOUNT, message)
        return message

    def test_booked_and_window_overlap_books_each_fill_once(self):
        # Booked holds the window by construction; each list is
        # checked on its own, so the overlap is not a duplicate.
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        before = order_fill("tw-1", "exec-1", 0.004, 30, day="2027-01-13T20")
        commit(engine, "fill-1", kind="execution.fill", version=5, payload=before)
        snapshot(engine, "b1", {"TLT": 1}, 98.99)
        after = order_fill("tw-1", "exec-2", 0.004, 1)
        commit(engine, "fill-2", kind="execution.fill", version=5, payload=after)
        daily, _ = previous_close(str(self.root / "a.log"), account_id=ACCOUNT)
        self.assertEqual((daily.fills, daily.booked), ([after], [before, after]))
        self.assertEqual(cash_change(daily.fills, daily.booked), Decimal("-1.01"))

    def test_one_execution_twice_in_a_log_stops(self):
        # Two inputs, one fill_id, equal content.
        with self.subTest("this run's log"):
            engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
            commit(engine, "fill-a", kind="execution.fill", version=5, payload=FILL)
            commit(engine, "fill-b", kind="execution.fill", version=5, payload=FILL)
            message = self.refusal(str(self.root / "a.log"))
            for ident in ("fill-a", "fill-b"):
                self.assertIn("input {} at line".format(_shown_name(ident)), message)
            self.assertIn("in a.log", message)
            self.assertIn("with the same content", message)
        with self.subTest("an earlier run's log, no kept file written"):
            fresh, cache = self.earlier("twice", ("fill-a", FILL, 5), ("fill-b", FILL, 5))
            message = self.refusal(fresh, cache)
            self.assertIn("in twice-a.log", message)
            self.assertFalse(Path(cache).exists(), "a refusal keeps nothing")
        with self.subTest("control: the same chain without the duplicate keeps its bases"):
            fresh, cache = self.earlier("once", ("fill-a", FILL, 5))
            previous_close(fresh, cache, account_id=ACCOUNT)
            self.assertTrue(Path(cache).exists())

    def test_one_input_committed_twice_in_a_log_stops(self):
        # The same input ID twice in one log, each a record of its
        # own that the hash chain verifies.
        fresh, cache = self.earlier("same-id", ("fill", FILL, 5), ("fill", FILL, 5))
        message = self.refusal(fresh, cache)
        self.assertEqual(message.count("input {} at line".format(_shown_name("fill"))), 2, message)
        self.assertFalse(Path(cache).exists())

    def test_one_execution_with_differing_content_stops(self):
        # Any field differing, filled_at compared as instants.
        cases = (("price", dict(FILL, price=402.5), 5, "differing in price"),
                 ("commission", dict(FILL, commission=2.0), 5, "differing in commission"),
                 ("quantity", dict(FILL, quantity=8), 5, "differing in quantity"),
                 ("side", dict(FILL, side="sell"), 5, "differing in side"),
                 ("instrument", dict(FILL, instrument_id="TLT"), 5, "differing in instrument_id"),
                 ("order", dict(FILL, client_order_id="tw-2"), 5, "differing in client_order_id"),
                 ("instant", dict(FILL, filled_at="2027-01-14T15:00:01Z"), 5, "differing in filled_at"),
                 ("same instant", dict(FILL, filled_at="2027-01-14T10:00:00-05:00"), 5, "with the same content"),
                 ("version 6", dict(FILL, quantity=90000, quantity_scale=10000), 6,
                  "differing in quantity, quantity_scale"))
        for name, other, version, said in cases:
            with self.subTest(name):
                fresh, cache = self.earlier(name.replace(" ", "-"), ("fill-a", FILL, 5), ("fill-b", other, version))
                self.assertIn(said, self.refusal(fresh, cache))
        with self.subTest("account"):
            # A logged copy of another account stops earlier (_fill_of), so
            # this one comes queued; the account is named, never its number.
            engine = LoggedEngine(str(self.root / "acct.log"),
                                  approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
            commit(engine, "fill-a", kind="execution.fill", version=5, payload=FILL)
            message = self.refusal(str(self.root / "acct.log"),
                                   pending=self.queued(("fill-q", dict(FILL, account_id=OTHER_ACCOUNT, price=1.0))))
            self.assertIn("differing in account, price", message)

    def test_a_committed_fill_and_a_queued_copy_stop(self):
        # A log copy and an outbox copy under different IDs.
        fresh, cache = self.earlier("queued", ("fill-a", FILL, 5))
        message = self.refusal(fresh, cache, pending=self.queued(("fill-q", dict(FILL))))
        self.assertIn("input {} at line".format(_shown_name("fill-a")), message)
        self.assertIn("in queued-a.log", message)
        self.assertIn("outbox entry {}".format(_shown_name("fill-q")), message)

    def test_two_queued_copies_stop(self):
        # Two outbox entries under different IDs.
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        message = self.refusal(str(self.root / "a.log"), pending=self.queued(("fill-1", dict(FILL)), ("fill-2", dict(FILL))))
        for ident in ("fill-1", "fill-2"):
            self.assertIn("outbox entry {}".format(_shown_name(ident)), message)
        del engine

    def test_a_queued_fill_committed_since_the_loop_read_the_log_is_not_a_duplicate(self):
        # The engine may commit an outbox fill between the loop's read of
        # the log and the walk's: the queued entry is then the very input
        # this run's log commits under its ID, the invariant's own exception.
        engine = LoggedEngine(str(self.root / "a.log"), approval=run_approval(ACCOUNT, starting_book=({}, 100.0)))
        commit(engine, "fill", kind="execution.fill", version=5, payload=FILL)
        daily, _ = previous_close(str(self.root / "a.log"), pending=self.queued(("fill", dict(FILL))), account_id=ACCOUNT)
        self.assertEqual(daily.fills, [FILL])
        with self.subTest("other content under that ID is no such copy"):
            self.assertIn("differing in price", self.refusal(str(self.root / "a.log"),
                                                              pending=self.queued(("fill", dict(FILL, price=1.0)))))
        with self.subTest("an earlier run's input left queued as the very input its log commits is counted once"):
            fresh, cache = self.earlier("earlier-left", ("fill", FILL, 5))
            daily, _ = previous_close(fresh, cache, pending=self.queued(("fill", dict(FILL))), account_id=ACCOUNT)
            self.assertEqual(daily.fills, [FILL])
        with self.subTest("other version under that ID is no such copy"):
            fresh, cache = self.earlier("earlier-version", ("fill", FILL, 5))
            self.refusal(fresh, cache, pending=self.queued(("fill", dict(FILL), 6)))
        with self.subTest("other event type under that ID is no such copy"):
            fresh, cache = self.earlier("earlier-type", ("fill", FILL, 5))
            entry = self.queued(("fill", dict(FILL)))
            entry[0]["event_type"] = "execution.fill.other"
            self.refusal(fresh, cache, pending=entry)
        with self.subTest("other number type under that ID is no such copy"):
            fresh, cache = self.earlier("earlier-float", ("fill", FILL, 5))
            self.refusal(fresh, cache, pending=self.queued(("fill", dict(FILL, quantity=float(FILL["quantity"])))))
        # A second logged copy of the execution refuses the queued entry
        # whatever the logs' order, even when the walk reads that copy only
        # to complete an order and so counts one logged copy
        # (docs/manual/reconciliation.md, "What can go wrong").
        for name, order in (("second-copy-older", (("fill-b", FILL, 5), ("fill", FILL, 5))),
                            ("second-copy-newer", (("fill", FILL, 5), ("fill-b", FILL, 5)))):
            with self.subTest("nor beside a second logged copy", order=name):
                engine = LoggedEngine(str(self.root / (name + "-a.log")))
                for ident, payload, version in order:
                    commit(engine, ident, kind="execution.fill", version=version, payload=payload)
                first = str(self.root / (name + "-a.log"))
                fresh = str(self.root / (name + "-b.log"))
                LoggedEngine(fresh, approval=run_approval(ACCOUNT, previous_log=Path(first).name,
                                                          previous_log_final_hash=final_hash(first),
                                                          starting_book=({}, 100.0)))
                message = self.refusal(fresh, pending=self.queued(("fill", dict(FILL))),
                                       orders={FILL["client_order_id"]})
                self.assertIn("outbox entry {}".format(_shown_name("fill")), message)

    def test_a_correction_is_the_same_execution(self):
        # A correction keeps its execution's base (reports._exec_base), the
        # identity the loop's own check keys on, so it is never another fill
        # (docs/manual/ibkr-adapter.md, "The book basis").
        original = dict(FILL, fill_id="0001f4e8.t.01.01")
        correction = dict(FILL, fill_id="0001f4e8.t.01.02")
        for name, copies, pending, said in (
                ("both in an earlier run's log", (("fill-a", original, 5), ("fill-b", correction, 5)), (),
                 "input {} at line".format(_shown_name("fill-b"))),
                ("the original logged, its correction queued under another ID", (("fill-a", original, 5),),
                 (("fill-q", correction),), "outbox entry {}".format(_shown_name("fill-q")))):
            with self.subTest(name):
                fresh, cache = self.earlier("corrected-{}".format(len(pending)), *copies)
                with self.assertRaises(ResolveRefused) as caught:
                    previous_close(fresh, cache, pending=self.queued(*pending), account_id=ACCOUNT)
                message = str(caught.exception)
                self.assertIn("more than once", message)
                self.assertIn(said, message)
                self.assertIn("differing in fill_id", message)
                self.assertFalse(Path(cache).exists(), "a refusal keeps nothing")

    def test_a_fresh_run_stating_a_book_leaves_an_earlier_runs_pair_unread(self):
        # The stated book is both bases, so the walk reads no earlier log
        # when no order asks it to (docs/manual/reconciliation.md, "What can
        # go wrong").
        fresh, cache = self.earlier("stated-pair", ("fill-a", FILL, 5), ("fill-b", FILL, 5), book=({}, 100.0))
        daily, unexplained = previous_close(fresh, cache, account_id=ACCOUNT)
        self.assertEqual((daily.fills, daily.booked, unexplained.fills), ([], [], []))
        self.assertEqual(daily.source, "the starting book the owner stated in the Run approval of stated-pair-b.log")

    def test_a_queued_copy_beside_an_earlier_runs_fill_after_a_stated_book_stops(self):
        # The queued fill's order sends the walk back to the earlier run's
        # log to complete it (_complete), which reads the logged copy under
        # another input ID (docs/manual/reconciliation.md, "What can go wrong").
        fresh, cache = self.earlier("stated-queued", ("fill-a", FILL, 5), book=({}, 100.0))
        message = self.refusal(fresh, cache, pending=self.queued(("fill-q", dict(FILL))),
                               orders={FILL["client_order_id"]})
        self.assertIn("input {} at line".format(_shown_name("fill-a")), message)
        self.assertIn("in stated-queued-a.log", message)
        self.assertIn("outbox entry {}".format(_shown_name("fill-q")), message)
        self.assertIn("with the same content", message)

    def test_a_chain_with_neither_basis_still_refuses_a_duplicate(self):
        engine = LoggedEngine(str(self.root / "a.log"))
        commit(engine, "fill-a", kind="execution.fill", version=5, payload=FILL)
        self.assertEqual(previous_close(str(self.root / "a.log"), account_id=ACCOUNT), (None, None))
        commit(engine, "fill-b", kind="execution.fill", version=5, payload=FILL)
        self.refusal(str(self.root / "a.log"))


if __name__ == "__main__":
    unittest.main()
