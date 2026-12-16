"""Dividend currency rules, synthetic prices and reference rates only."""
import datetime as dt
import unittest

from marketdata import adjust, fx
from marketdata.tests import backward_adjust

D = dt.date
DAYS = [D(2026, 3, 3), D(2026, 3, 4), D(2026, 3, 5)]
RATES = fx.parse('Date,USD,GBP\n2026-03-04,2,4\n2026-03-03,2,4\n')


class DividendCurrencyTest(unittest.TestCase):
    def forward(self, currency, cash=2, rates=RATES, day='2026-03-04'):
        return adjust.forward_factors('AAA', DAYS, dict.fromkeys(DAYS, 20), [],
                                      [dict(ticker='AAA', ex_dividend_date=day, cash_amount=cash, currency=currency)],
                                      DAYS[0], rates=rates)

    def backward(self, currency, cash=2, rates=RATES, day='2026-03-04'):
        return backward_adjust.adjusted_closes([(d, [dict(T='AAA', c=20)]) for d in DAYS], 'AAA', [],
                                      [dict(ticker='AAA', ex_dividend_date=day, cash_amount=cash, currency=currency)],
                                      rates=rates)

    def test_eur_gbp_usd_and_holiday_in_both_directions(self):
        for currency, cash_usd in [('EUR', 4), ('GBP', 1), ('USD', 2)]:
            for day in ['2026-03-04', '2026-03-05']:
                with self.subTest(currency=currency, day=day):
                    f = self.forward(currency, day=day)
                    b = self.backward(currency, day=day)
                    self.assertAlmostEqual(f[D.fromisoformat(day)][1], 20 / (20 - cash_usd))
                    self.assertAlmostEqual(b[0][1], 20 - cash_usd)
        self.assertEqual(self.forward('USD', rates=None)[DAYS[1]][1], 20 / 18)

    def test_cash_guard_refuses_each_currency_with_ticker_and_date(self):
        for method in [self.forward, self.backward]:
            for currency in ['USD', 'EUR', 'GBP']:
                for cash in [0, -1, 80, float('nan'), float('inf'), True]:
                    with self.subTest(currency=currency, cash=cash), self.assertRaisesRegex(
                            adjust.CannotAdjust, 'AAA.*2026-03-04'):
                        method(currency, cash)

    def test_missing_rates_are_a_recording_failure(self):
        with self.assertRaisesRegex(fx.MissingData, 'ECB'):
            self.forward('EUR', rates=None)

    def test_gpt_dividends_through_first_observed_close_need_no_fx(self):
        history = [(D(2026, 3, 2), []), (D(2026, 3, 3), []),
                   (D(2026, 3, 4), [dict(T='GPT', c=20)]),
                   (D(2026, 3, 5), [dict(T='GPT', c=21)])]
        for ex in ('2026-03-03', '2026-03-04'):
            with self.subTest(ex=ex):
                def rates():
                    self.fail('irrelevant dividend requested FX')
                got = backward_adjust.adjusted_closes(history, 'GPT', [],
                      [dict(ticker='GPT', ex_dividend_date=ex, cash_amount=2, currency='GBP')], rates=rates)
                self.assertEqual(got, [(D(2026, 3, 4), 20), (D(2026, 3, 5), 21)])


class NumberChecksTest(unittest.TestCase):
    def test_finite_and_positive_refuse_what_is_not_a_real_number_above_zero(self):
        inf, nan = float("inf"), float("nan")
        for x, finite, positive in [(1, True, True), (1.5, True, True), (0, True, False), (-0.0, True, False),
                                    (-1.5, True, False), (nan, False, False), (inf, False, False),
                                    (-inf, False, False), (True, False, False), (None, False, False),
                                    ("1", False, False)]:
            with self.subTest(x=x):
                self.assertEqual(adjust.finite(x), finite)
                self.assertEqual(adjust.positive(x), positive)
