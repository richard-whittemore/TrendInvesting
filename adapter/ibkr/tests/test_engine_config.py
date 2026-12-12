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
from datetime import timedelta
from pathlib import Path

tests_dir = str(Path(__file__).resolve().parent)
if tests_dir not in sys.path:
    sys.path.insert(0, tests_dir)

import engine_config
from engine_config import ConfigurationRefused, configuration_hash, load_limits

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


if __name__ == "__main__":
    unittest.main()
