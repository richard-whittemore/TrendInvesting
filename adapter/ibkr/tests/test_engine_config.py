"""The adapter reads the engine's hashed configuration for its limit check (ADR 0026 point 3).

engine_config.configuration_hash is a port of the engine's
TargetWeightConfigurationHash (ADR 0016's derivation); its pins are the
engine's own golden hashes for the same synthetic fixtures, so a drift in
either encoder fails here. A configuration whose hash differs from the
run's journalled hash, or that cannot be read, gives no limits: the
adapter sends nothing (fail closed).
"""
import copy
import json
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from decimal import Decimal
from pathlib import Path

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import engine_config
import limits
from engine_config import ConfigurationRefused, configuration_hash, load_limits
from relay import CommittedInput

# The engine's validTargetWeightConfiguration (Boost), as its configuration file would carry it.
BOOST = {
    "strategy_id": "boost", "account_id": "joint", "mode": "dry-run", "adapter": "ibkr",
    "boost": {"instrument_id": "SPY", "invested_fraction": 0.98, "boost_size": 1.5, "rsi_period": 2,
              "rsi_entry": 10, "trend_days": 200, "exit_sma": 5, "warm_up_start": "1998-01-02"},
    "limits": {"max_exposure": 1.5, "max_orders_per_decision": 1, "max_order_fraction": 0.6, "price_band": 0.05,
               "excess_liquidity_warning": 0.4, "excess_liquidity_urgent": 0.2, "excess_liquidity_stale_minutes": 30},
    "execution": {"max_fees_per_order": 0, "max_snapshot_age_minutes": 30},
}
BOOST_HASH = "sha256:cbe13a7346255f651df696fa89851de0ae3b4b628b8abfe3233208d75fdd2b45"

# The engine's validMomentumConfiguration, glide included.
MOMENTUM = {
    "strategy_id": "momentum", "account_id": "ira-traditional", "mode": "dry-run", "adapter": "ibkr",
    "momentum": {"rule": "mom_trend", "listing_type": "CS", "universe_size": 500, "min_price": 5,
                 "score_lookback": 252, "score_skip": 21, "volatility_returns": 252, "top_n": 25, "sector_cap": 3,
                 "inverse_volatility": True, "invested": 0.98, "trend_instrument": "SPY", "trend_closes": 200,
                 "risk_off_instrument": "IEF", "risk_off_fraction": 0.5, "rebalance_band": 0.25,
                 "universe_source": "massive", "sector_sources": ["ishares-iwv-gics", "nasdaq-screener"],
                 "universe_input": "compact", "max_unlabelled_share": 0.20},
    "glide": {"anchors": [{"age_years": 38, "share": 0}, {"age_years": 53, "share": 0.308},
                          {"age_years": 65, "share": 0.5}, {"age_years": 72, "share": 0.7}],
              "retirement_age_years": 65,
              "bond_funds": [{"instrument_id": "IEF", "fraction": 0.5}, {"instrument_id": "SHY", "fraction": 0.5}],
              "birth": "1980-01"},
    "execution": {"cash_rule": "settled-cash", "share_quantity": "minimum-lot", "max_fees_per_order": 1,
                  "max_snapshot_age_minutes": 30},
    "limits": {"max_exposure": 1, "max_orders_per_decision": 60, "max_order_fraction": 0.5, "price_band": 0.05},
}
MOMENTUM_HASH = "sha256:b0a3a1bf3e326d830695020d2727adb223f51e2532586c8f69d785cb0f9b30ba"
MOMENTUM_FRACTIONAL_HASH = "sha256:c3bd4e8bb887afd22067c6d11683a35a4540011edbf56c871866c15e7e92487d"
# The engine's cashAccountConfiguration: account type cash with the cash-account rule, under D7-F (ADR 0026, 2026-12-25).
CASH_ACCOUNT_HASH = "sha256:d0b22cc5220d16fc067eae73ea4560fba00cffec51ade5c4e27e48af2daad62f"


def cash_account():
    cfg = copy.deepcopy(MOMENTUM)
    cfg["execution"]["account_type"] = "cash"
    cfg["execution"]["cash_rule"] = "cash-account"
    cfg["execution"]["share_quantity"] = "fractional"
    return cfg


class GoldenHashes(unittest.TestCase):
    def test_boost(self):
        self.assertEqual(configuration_hash(BOOST), BOOST_HASH)

    def test_momentum(self):
        self.assertEqual(configuration_hash(MOMENTUM), MOMENTUM_HASH)

    def test_momentum_fractional(self):
        cfg = copy.deepcopy(MOMENTUM)
        cfg["execution"]["share_quantity"] = "fractional"
        self.assertEqual(configuration_hash(cfg), MOMENTUM_FRACTIONAL_HASH)

    def test_go_float_formatting(self):
        for value, want in ((1.0, "1"), (0.98, "0.98"), (1e6, "1e+06"), (123456.0, "123456"),
                            (0.0001, "0.0001"), (0.00001, "1e-05"), (1.5e21, "1.5e+21"), (-2.5, "-2.5")):
            with self.subTest(value=value):
                self.assertEqual(engine_config.go_float(value), want)

    def test_strings_are_quoted_as_go_json_marshal_quotes_them(self):
        # Go escapes <, >, & and U+2028/U+2029; other non-ASCII stays UTF-8.
        self.assertEqual(engine_config._string("a<b>&c\u2028\u2029é"),
                         '"a\\u003cb\\u003e\\u0026c\\u2028\\u2029é"')


class Load(unittest.TestCase):
    def write(self, cfg):
        handle = tempfile.NamedTemporaryFile("w", suffix=".json", delete=False)
        self.addCleanup(Path(handle.name).unlink)
        with handle:
            json.dump(cfg, handle)
        return handle.name

    def test_limits_come_from_a_file_whose_hash_matches_the_journal(self):
        lim = load_limits(self.write(BOOST), BOOST_HASH)
        self.assertEqual((lim.max_exposure, lim.max_orders_per_decision, lim.max_order_fraction, lim.price_band),
                         (1.5, 1, 0.6, 0.05))
        self.assertEqual(lim.max_snapshot_age, timedelta(minutes=30))
        self.assertFalse(lim.cash_account)

    def test_momentum_load_applies_the_engines_cash_buffer_default(self):
        # The engine defaults a momentum file's cash_buffer_fraction to 0.01 before hashing.
        defaulted = copy.deepcopy(MOMENTUM)
        defaulted["execution"]["cash_buffer_fraction"] = 0.01
        lim = load_limits(self.write(MOMENTUM), configuration_hash(defaulted))
        self.assertTrue(lim.cash_account)
        self.assertEqual((lim.max_fees_per_order, lim.cash_rule), (1, "settled-cash"))

    def test_a_hash_mismatch_is_refused(self):
        with self.assertRaisesRegex(ConfigurationRefused, "hash"):
            load_limits(self.write(BOOST), MOMENTUM_HASH)

    def test_an_unreadable_file_is_refused(self):
        with self.assertRaises(ConfigurationRefused):
            load_limits("/nonexistent/engine.json", BOOST_HASH)
        path = self.write(BOOST)
        Path(path).write_text("{not json")
        with self.assertRaises(ConfigurationRefused):
            load_limits(path, BOOST_HASH)

    def test_an_unknown_field_is_refused_as_the_engine_refuses_it(self):
        cfg = copy.deepcopy(BOOST)
        cfg["limits"]["max_notional"] = 1
        with self.assertRaisesRegex(ConfigurationRefused, "max_notional"):
            configuration_hash(cfg)



class AccountType(unittest.TestCase):
    """ADR 0026, amendment of 2026-12-25: the adapter accepts and refuses the combinations the engine does."""

    def write(self, cfg):
        handle = tempfile.NamedTemporaryFile("w", suffix=".json", delete=False)
        self.addCleanup(Path(handle.name).unlink)
        with handle:
            json.dump(cfg, handle)
        return handle.name

    def test_account_type_hash_matches_go(self):
        self.assertEqual(configuration_hash(cash_account()), CASH_ACCOUNT_HASH)
        # Absent, the field leaves the legacy hash byte-identical.
        self.assertEqual(configuration_hash(MOMENTUM), MOMENTUM_HASH)

    def test_cash_account_loads(self):
        cfg = cash_account()
        cfg["execution"]["cash_buffer_fraction"] = 0.01
        lim = load_limits(self.write(cfg), configuration_hash(cfg))
        self.assertEqual(lim.cash_rule, "cash-account")

    def test_account_type_combinations_refused(self):
        cases = {
            "unknown type": ({"account_type": "portfolio-margin"}, "momentum"),
            "cash-account without type": ({"cash_rule": "cash-account"}, "momentum"),
            "cash with total-cash": ({"account_type": "cash", "cash_rule": "total-cash"}, "momentum"),
            "cash with settled-cash": ({"account_type": "cash", "cash_rule": "settled-cash"}, "momentum"),
            "margin with cash-account": ({"account_type": "margin", "cash_rule": "cash-account"}, "momentum"),
            "unknown cash rule": ({"cash_rule": "borrowed"}, "momentum"),
            "account type on boost": ({"account_type": "margin"}, "boost"),
        }
        for name, (fields, strategy) in cases.items():
            with self.subTest(name):
                cfg = copy.deepcopy(BOOST if strategy == "boost" else MOMENTUM)
                cfg["execution"].update(fields)
                cfg["execution"]["cash_buffer_fraction"] = 0.01 if strategy == "momentum" else None
                if cfg["execution"]["cash_buffer_fraction"] is None:
                    del cfg["execution"]["cash_buffer_fraction"]
                with self.assertRaisesRegex(ConfigurationRefused, "account type|cash rule"):
                    load_limits(self.write(cfg), configuration_hash(cfg))
        for rule in ("total-cash", "settled-cash"):
            for account_type in (None, "margin"):
                with self.subTest(rule=rule, account_type=account_type):
                    cfg = copy.deepcopy(MOMENTUM)
                    cfg["execution"].update(cash_rule=rule, cash_buffer_fraction=0.01)
                    if account_type:
                        cfg["execution"]["account_type"] = account_type
                    load_limits(self.write(cfg), configuration_hash(cfg))

    def test_cash_account_with_minimum_lot_refused(self):
        # ADR 0026, note of 2026-12-26, "cash-account is D7-F only": the
        # adapter refuses cash-account with minimum-lot, as the engine does.
        cfg = cash_account()
        cfg["execution"]["share_quantity"] = "minimum-lot"
        cfg["execution"].pop("fractional_increment", None)
        cfg["execution"]["cash_buffer_fraction"] = 0.01
        with self.assertRaises(ConfigurationRefused) as refused:
            load_limits(self.write(cfg), configuration_hash(cfg))
        # The manual quotes one message for both (docs/manual/momentum.md,
        # "From targets to orders: the order planner").
        self.assertEqual(str(refused.exception), 'execution cash rule "cash-account" with share quantity "minimum-lot" '
                         'is refused: a cash-account configuration is D7-F ("fractional") only')

    def test_live_refusals(self):
        live = copy.deepcopy(MOMENTUM)
        live["mode"] = "live"
        live["execution"]["cash_buffer_fraction"] = 0.01
        with self.assertRaisesRegex(ConfigurationRefused, "names its account type"):
            load_limits(self.write(live), configuration_hash(live))
        live_cash = cash_account()
        live_cash["mode"] = "live"
        live_cash["execution"]["cash_buffer_fraction"] = 0.01
        with self.assertRaisesRegex(ConfigurationRefused, "until sales the run cannot see are covered"):
            load_limits(self.write(live_cash), configuration_hash(live_cash))
        live["execution"]["account_type"] = "margin"
        load_limits(self.write(live), configuration_hash(live))

    def test_cash_account_refuses_every_buy_and_passes_a_sell(self):
        # ADR 0026, amendment of 2026-12-25: the adapter's cash limit reads no
        # cash under cash-account, so it refuses every buy (fail closed), however
        # much cash the snapshot carries; a sell needs no cash and still passes.
        cfg = cash_account()
        cfg["execution"]["cash_buffer_fraction"] = 0.01
        lim = load_limits(self.write(cfg), configuration_hash(cfg))
        now = datetime(2030, 1, 7, 15, 0, tzinfo=timezone.utc)
        at = "2030-01-07T14:55:00Z"
        snapshot = {"account_id": "ira-traditional", "as_of": at, "net_liquidation": 100000.0, "currency": "USD",
                    "positions": [{"instrument_id": "AAA", "quantity": 10}],
                    "settled_cash": 90000.0, "total_cash": 90000.0}
        mark = {"instrument_id": "AAA", "as_of": at, "price": 100.0, "source": "ibkr"}
        inputs = [CommittedInput("in:1", "account.snapshot", 4, 1, snapshot),
                  CommittedInput("in:2", "market.mark.recorded", 2, 2, mark)]
        account = limits.account_from_inputs(inputs, lim.cash_rule)
        self.assertIsNone(account.cash)

        def order(side, quantity, reducing):
            price = 100.0
            return limits.Order(client_order_id="d1-AAA-" + side, tag="d1", instrument_id="AAA", side=side,
                                quantity=Decimal(quantity), reference_price=price, risk_reducing=reducing,
                                limit_price=price * (1.01 if side == "buy" else 0.99))

        for quantity in (1, 10, 100):
            with self.subTest(buy=quantity):
                with self.assertRaises(limits.LimitRefused) as refused:
                    limits.check(order("buy", quantity, False), lim, account, orders_in_decision=1, at=now)
                self.assertEqual(refused.exception.limit, limits.CASH)
        limits.check(order("sell", 10, True), lim, account, orders_in_decision=1, at=now)


if __name__ == "__main__":
    unittest.main()
