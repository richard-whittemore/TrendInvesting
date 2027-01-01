"""Exact broker number text and IBKR's unset marker (ADR 0019)."""
import unittest
from decimal import Decimal

from values import is_unset_figure, to_decimal


class BrokerNumberTest(unittest.TestCase):
    def test_only_ascii_decimal_text_is_a_number(self):
        for text in ("1_000", " 1 000", "١٢", "1E٢", " 1", "1\n", "\u00a01", "", ".", "+", "1e-"):
            with self.subTest(text=text):
                with self.assertRaises(ValueError) as caught:
                    to_decimal(text, "balance")
                self.assertEqual(str(caught.exception), "balance is not a number: {!r}".format(text))

    def test_decimal_text_keeps_its_exact_value(self):
        for text in ("101.25", "-3", "3.50000", "1.5E2", "+.5e-2", "1.e+2"):
            with self.subTest(text=text):
                value = to_decimal(text, "balance")
                self.assertEqual(value.as_tuple(), Decimal(text).as_tuple())
                self.assertFalse(is_unset_figure(value))

    def test_the_unset_marker_is_read_and_recognised(self):
        for text in ("1.7976931348623157E308", "-1.7976931348623157e+308"):
            with self.subTest(text=text):
                self.assertTrue(is_unset_figure(to_decimal(text, "balance")))

    def test_nonfinite_numbers_are_refused(self):
        for value in ("NaN", "Infinity", Decimal("NaN"), float("-inf")):
            with self.subTest(value=value), self.assertRaisesRegex(ValueError, "balance is not finite"):
                to_decimal(value, "balance")
