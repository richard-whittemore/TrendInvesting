"""A reading taken after the next session's open can stand for the close (ADR 0026, amended 2026-12-15).

The rule alone: nothing calls it yet, so a reading after that open still
withholds the session. Synthetic figures only; nothing here reaches IBKR.
"""
import sys
import unittest
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path
from types import SimpleNamespace

tests_dir = Path(__file__).resolve().parent
for path in (str(tests_dir.parent), str(tests_dir)):
    if path not in sys.path:
        sys.path.insert(0, path)

from delivery import nyse_calendar
from flex import PROOF_NONE, PROOF_READ, PROOF_SET_ASIDE, Proof
from late_reading import LastPrice, why_not_for_close
from orders import BrokerOrders
from snapshot import AccountReading

SECOND = timedelta(seconds=1)
# Friday 2026-12-11's close, read on Monday 2026-12-14: no holiday between.
FRIDAY, MONDAY = date(2026, 12, 11), date(2026, 12, 14)


def ny(day, hour, minute=0, second=0):
    return datetime(day.year, day.month, day.day, hour, minute, second, tzinfo=nyse_calendar.NEW_YORK)


def execution(at, exec_id="synthetic.01"):
    return SimpleNamespace(exec_id=exec_id, occurred_at=at)


def facts(closed=FRIDAY, read_on=MONDAY, at=None, **changed):
    """The rule's facts for a reading at (10 a.m. on read_on unless given) that stands for closed's close."""
    at = ny(read_on, 10) if at is None else at
    out = {
        "close": nyse_calendar.session_close(closed),
        "reading": AccountReading("DU0000000", {}, {}, [], frozenset(), at.astimezone(timezone.utc)),
        "broker": BrokerOrders((), ()),
        "proof": Proof(PROOF_READ, "", None, closed, read_on, ny(read_on, 0), []),
        "other_reasons": [],
        "asked": ("SPY",),
        "last_prices": {"SPY": LastPrice(Decimal("100.00"), ny(read_on, 9, 45))},
    }
    out.update(changed)
    return out


class LateReadingTest(unittest.TestCase):
    def assert_stands(self, **given):
        self.assertEqual(why_not_for_close(**given), [])

    def assert_not(self, given, *texts):
        """The reading does not stand, with exactly one reason per text, in order."""
        reasons = why_not_for_close(**given)
        self.assertEqual(len(reasons), len(texts), reasons)
        for reason, text in zip(reasons, texts):
            self.assertIn(text, reason)

    # -- condition 4: within the next session, at least 30 minutes before its pre-close cut-off --

    def test_a_reading_with_every_condition_met_stands(self):
        self.assert_stands(**facts())

    def test_it_stands_from_the_next_open(self):
        price = {"SPY": LastPrice(Decimal("100.00"), ny(MONDAY, 9, 30))}
        self.assert_stands(**facts(at=ny(MONDAY, 9, 30), last_prices=price))

    def test_a_reading_before_the_next_open_is_not_this_rules(self):
        price = {"SPY": LastPrice(Decimal("100.00"), ny(MONDAY, 9, 30))}
        given = facts(at=ny(MONDAY, 9, 30) - SECOND, last_prices=price)
        self.assertIn("before the next session's open", why_not_for_close(**given)[0])

    def test_it_stands_up_to_30_minutes_before_the_cut_off(self):
        self.assert_stands(**facts(at=ny(MONDAY, 15, 25)))
        self.assert_not(facts(at=ny(MONDAY, 15, 25) + SECOND), "after 2026-12-14T20:25:00Z")
        # The bound is exact: no part of a second later is early enough.
        self.assert_not(facts(at=ny(MONDAY, 15, 25) + timedelta(microseconds=1)), "after 2026-12-14T20:25:00Z")

    def test_an_early_close_moves_the_bound(self):
        # The day after Thanksgiving closes at 1 p.m.; the close it stands for is Wednesday's.
        wednesday, early = date(2026, 11, 25), date(2026, 11, 27)
        self.assert_stands(**facts(wednesday, early, ny(early, 12, 25)))
        self.assert_not(facts(wednesday, early, ny(early, 12, 25) + SECOND), "after 2026-11-27T17:25:00Z")

    def test_a_reading_for_an_early_close_itself(self):
        early, monday = date(2026, 11, 27), date(2026, 11, 30)
        self.assert_stands(**facts(early, monday))

    def test_a_weekday_holiday_is_no_session(self):
        # Labor Day, Monday 2026-09-07: Friday's close is followed by Tuesday's session.
        friday, holiday, tuesday = date(2026, 9, 4), date(2026, 9, 7), date(2026, 9, 8)
        self.assert_stands(**facts(friday, tuesday))
        self.assertIn("before the next session's open", why_not_for_close(**facts(friday, holiday))[0])

    def test_a_reading_in_a_later_session_does_not_stand(self):
        tuesday = date(2026, 12, 15)
        self.assertIn("after 2026-12-14T20:25:00Z", why_not_for_close(**facts(read_on=tuesday))[0])

    def test_the_bounds_follow_new_york_time_across_a_clock_change(self):
        # Clocks go forward on Sunday 2026-03-08: 3:25 p.m. is 19:25 UTC on Monday, 20:25 the week before.
        friday, monday = date(2026, 3, 6), date(2026, 3, 9)
        self.assert_stands(**facts(friday, monday, datetime(2026, 3, 9, 19, 25, tzinfo=timezone.utc)))
        self.assert_not(facts(friday, monday, datetime(2026, 3, 9, 19, 25, 1, tzinfo=timezone.utc)),
                        "after 2026-03-09T19:25:00Z")

    def test_an_unknown_time_or_close_does_not_stand(self):
        reading = facts()["reading"]
        self.assert_not(facts(reading=None), "the account was not read")
        for unknown in (None, datetime(2026, 12, 14, 10)):
            self.assert_not(facts(reading=reading._replace(as_of=unknown)), "the reading's own time is unknown")
            self.assert_not(facts(close=unknown), "not an NYSE session's close")
        for close in (ny(FRIDAY, 13), ny(date(2026, 12, 12), 16), ny(date(2099, 1, 2), 16)):
            self.assert_not(facts(close=close), "not an NYSE session's close")

    def test_a_next_session_outside_the_calendar_does_not_stand(self):
        last = date(nyse_calendar.LAST_YEAR, 12, 31)
        self.assert_not(facts(last, date(2031, 1, 2)), "outside the NYSE calendar")

    # -- condition 1: no trade since the close, proven end to end --

    def test_the_flex_proof_must_reach_the_midnight_the_readings_day_starts_at(self):
        proof, midnight = facts()["proof"], ny(MONDAY, 0)
        self.assert_stands(**facts(proof=proof._replace(covered_until=midnight)))
        self.assert_not(facts(proof=proof._replace(covered_until=midnight - SECOND)), "only up to 2026-12-14T04:59:59Z")
        self.assert_not(facts(proof=proof._replace(covered_until=None)), "only up to an unknown time")

    def test_the_midnight_is_the_readings_own_after_a_holiday(self):
        # Friday's close, Labor Day, a Tuesday reading: a proof up to Monday's midnight leaves Monday unproven.
        friday, tuesday = date(2026, 9, 4), date(2026, 9, 8)
        proof = facts(friday, tuesday)["proof"]
        self.assert_not(facts(friday, tuesday, proof=proof._replace(covered_until=ny(date(2026, 9, 7), 0))),
                        "not up to 2026-09-08T04:00:00Z")

    def test_the_flex_proof_must_start_by_the_closes_day(self):
        proof = facts()["proof"]
        self.assert_stands(**facts(proof=proof._replace(from_day=FRIDAY - timedelta(days=1))))
        self.assert_not(facts(proof=proof._replace(from_day=FRIDAY + timedelta(days=1))), "starts on 2026-12-12")
        self.assert_not(facts(proof=proof._replace(from_day=None)), "starts on an unknown day")

    def test_the_flex_proof_must_list_nothing_from_the_close_on(self):
        proof, close = facts()["proof"], ny(FRIDAY, 16)
        self.assert_stands(**facts(proof=proof._replace(executions=[("flex.01", close - SECOND)])))
        for at in (close, close + SECOND, None):
            self.assert_not(facts(proof=proof._replace(executions=[("flex.01", at)])),
                            "at or after the close, or at an unknown time: flex.01")

    def test_a_flex_proof_not_read_proves_nothing(self):
        self.assert_not(facts(proof=None), "no executions proof")
        for state in (PROOF_NONE, PROOF_SET_ASIDE):
            self.assert_not(facts(proof=Proof(state, "synthetic reason", None, None, None, None, [])),
                            "the executions proof is {}: synthetic reason".format(state))
        self.assert_not(facts(proof=facts()["proof"]._replace(executions=None)), "does not state its executions")

    def test_ibkrs_own_list_must_show_nothing_since_the_midnight(self):
        for at in (ny(MONDAY, 0), ny(MONDAY, 9, 31), None, datetime(2026, 12, 14, 9, 31)):
            self.assert_not(facts(broker=BrokerOrders((), (execution(at),))), "IBKR's own list shows 1 execution(s)")

    def test_ibkrs_own_list_counts_from_the_close(self):
        close = ny(FRIDAY, 16)
        self.assert_not(facts(broker=BrokerOrders((), (execution(close),))), "IBKR's own list shows 1 execution(s)")
        # One before the close is for today's own check, whose reasons are other_reasons.
        self.assert_stands(**facts(broker=BrokerOrders((), (execution(close - SECOND),))))

    def test_ibkrs_lists_not_read_in_full_prove_nothing(self):
        for broker in (None, "unread"):
            self.assert_not(facts(broker=broker), "IBKR's open orders and executions were not read in full")
        self.assert_not(facts(broker=BrokerOrders((), None)), "IBKR's open orders and executions were not read in full")
        self.assert_not(facts(broker=BrokerOrders(None, ())), "IBKR's open orders and executions were not read in full")

    # -- condition 2: no order open --

    def test_an_order_in_either_list_does_not_stand(self):
        for status in ("working", "pending", "cancel-pending"):
            row = {"broker_order_id": "11", "status": status}
            self.assert_not(facts(reading=facts()["reading"]._replace(open_orders=[row])),
                            "the account read shows 1 open order(s)")
        self.assert_not(facts(broker=BrokerOrders((SimpleNamespace(broker_order_id=11),), ())),
                        "IBKR's last open-order list shows 1 open order(s)")

    def test_an_account_not_read_in_full_does_not_stand(self):
        reading = facts()["reading"]
        self.assert_not(facts(reading=reading._replace(unread=frozenset({"open-orders"}))),
                        "could not be read in full: open-orders")
        self.assert_not(facts(reading=reading._replace(unended=frozenset({"positions"}))),
                        "could not be read in full: positions")
        self.assert_not(facts(reading=reading._replace(open_orders=None)), "could not be read in full: open-orders")
        self.assert_not(facts(reading=reading._replace(unread=frozenset({1, "positions"}))),
                        "could not be read in full: 1, positions")

    # -- condition 3: every other condition of today's reading --

    def test_any_other_condition_that_failed_is_passed_on(self):
        self.assert_not(facts(other_reasons=["synthetic: cash drift", "synthetic: gateway clock"]),
                        "synthetic: cash drift", "synthetic: gateway clock")

    def test_other_conditions_not_judged_do_not_stand(self):
        # An empty string is how loop._not_as_of_close says "stands"; it is no list of judged conditions.
        for unjudged in (None, "", "synthetic"):
            self.assert_not(facts(other_reasons=unjudged), "the other conditions of a reading after the close were not")

    # -- condition 5: IBKR's last price, traded since the open --

    def test_a_last_price_must_have_traded_at_or_after_the_open(self):
        def priced(traded_at):
            return facts(last_prices={"SPY": LastPrice(Decimal("100.00"), traded_at)})
        opens = ny(MONDAY, 9, 30)
        self.assert_stands(**priced(opens))
        self.assert_not(priced(opens - SECOND), "SPY (traded at 2026-12-14T14:29:59Z, before the open)")
        self.assert_not(priced(ny(FRIDAY, 15, 59)), "SPY (traded at 2026-12-11T20:59:00Z, before the open)")

    def test_a_last_price_of_unknown_time_does_not_count(self):
        for unknown in (None, datetime(2026, 12, 14, 9, 45)):
            self.assert_not(facts(last_prices={"SPY": LastPrice(Decimal("100.00"), unknown)}),
                            "SPY (its trade time is unknown)")

    def test_a_last_price_timed_after_the_reading_has_no_known_time(self):
        at = ny(MONDAY, 10)
        self.assert_stands(**facts(last_prices={"SPY": LastPrice(Decimal("100.00"), at)}))
        self.assert_not(facts(last_prices={"SPY": LastPrice(Decimal("100.00"), at + SECOND)}),
                        "SPY (traded at 2026-12-14T15:00:01Z, after the reading)")

    def test_no_usable_last_price_does_not_stand(self):
        for price in (None, Decimal("0"), Decimal("-1"), Decimal("NaN"), Decimal("Infinity"), "not a price", True):
            self.assert_not(facts(last_prices={"SPY": LastPrice(price, ny(MONDAY, 9, 45))}), "SPY (no last price)")
        for prices in ({}, {"SPY": None}, {"QQQ": facts()["last_prices"]["SPY"]}):
            self.assert_not(facts(last_prices=prices), "SPY (no last price)")
        self.assert_stands(**facts(last_prices={"SPY": LastPrice(Decimal("0.0001"), ny(MONDAY, 9, 45))}))

    def test_one_missing_price_among_many_fails_the_whole_reading(self):
        good = facts()["last_prices"]["SPY"]
        asked = ("AAA", "BBB", "CCC")
        self.assert_stands(**facts(asked=asked, last_prices=dict.fromkeys(asked, good)))
        self.assert_not(facts(asked=asked, last_prices={"AAA": good, "CCC": good}),
                        "IBKR gave no last price traded since the open for 1 of 3 instrument(s): BBB (no last price)")

    def test_prices_never_asked_for_do_not_stand(self):
        for asked in (None, (), set()):
            self.assert_not(facts(asked=asked), "no instrument's last price was asked for")
        self.assert_not(facts(last_prices=None), "SPY (no last price)")

    # -- all together --

    def test_every_failed_condition_is_named(self):
        late = facts(at=ny(MONDAY, 15, 26), proof=None, broker="unread", other_reasons=["synthetic: drift"],
                     last_prices={})
        self.assert_not(late, "the latest", "no executions proof", "not read in full", "synthetic: drift",
                        "no last price")

    # -- inputs of the wrong shape fail their condition, with a reason, and never raise --

    def test_a_bare_price_has_no_trade_time(self):
        # snapshot.read_marks returns bare Decimals.
        self.assert_not(facts(last_prices={"SPY": Decimal("100.00")}), "SPY (its trade time is unknown)")

    def test_last_prices_that_are_no_mapping_are_no_prices(self):
        for prices in ([("SPY", facts()["last_prices"]["SPY"])], "SPY", 5):
            self.assert_not(facts(last_prices=prices), "SPY (no last price)")

    def test_instruments_that_are_no_collection_of_names_were_not_asked(self):
        for asked in ("SPY", 5, ("SPY", None)):
            self.assert_not(facts(asked=asked), "no instrument's last price was asked for")

    def test_broker_lists_of_another_shape_were_not_read(self):
        for broker in ("not read", "", ((), ()), BrokerOrders("", ()), BrokerOrders((), 5)):
            self.assert_not(facts(broker=broker), "IBKR's open orders and executions were not read in full")

    def test_an_execution_of_another_shape_counts_as_since_the_close(self):
        self.assert_not(facts(broker=BrokerOrders((), (None,))), "IBKR's own list shows 1 execution(s)")
        self.assert_not(facts(proof=facts()["proof"]._replace(executions=["flex.01"])),
                        "the executions proof lists 1 execution(s)")

    def test_an_open_order_of_another_shape_is_still_open(self):
        self.assert_not(facts(broker=BrokerOrders((None,), ())), "IBKR's last open-order list shows 1 open order(s)")
        self.assert_not(facts(reading=facts()["reading"]._replace(open_orders=[None])),
                        "the account read shows 1 open order(s)")

    def test_an_account_read_that_does_not_say_what_is_unread_proves_nothing(self):
        reading = facts()["reading"]
        for changed in ({"unread": None}, {"unended": None}, {"unread": ""}):
            self.assert_not(facts(reading=reading._replace(**changed)),
                            "does not say which of its components could not be read")
        self.assert_not(facts(reading=reading._replace(open_orders="")), "could not be read in full: open-orders")
        self.assert_not(facts(reading="unread"), "the account was not read")

    def test_a_proofs_first_day_must_be_a_date(self):
        proof = facts()["proof"]
        for day in (ny(FRIDAY, 0), "2026-12-11"):
            self.assert_not(facts(proof=proof._replace(from_day=day)), "starts on an unknown day")

    def test_a_proof_of_another_shape_was_not_read(self):
        self.assert_not(facts(proof="read"), "no executions proof was read")
        self.assert_not(facts(proof=facts()["proof"]._replace(executions="")), "does not state its executions")


if __name__ == "__main__":
    unittest.main()
