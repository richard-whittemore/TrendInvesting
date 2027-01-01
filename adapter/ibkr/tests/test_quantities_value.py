"""Fractional quantities are judged by value, not by the broker's spelling (ADR 0026, D7-F)."""
import unittest
from decimal import Decimal

from quantities import units


class UnexpandableDecimal(Decimal):
    """Catch an unsafe conversion before a regression can allocate a billion digits."""

    def __format__(self, spec):
        if spec == "f":
            raise AssertionError("expanded an unchecked exponent")
        return super().__format__(spec)

    def __int__(self):
        raise AssertionError("converted an unchecked exponent to int")


class UnitsByValueTest(unittest.TestCase):
    def test_extreme_exponents_are_refused_before_expansion(self):
        for scale, text, reason in (
            (0, "1E+999999999", "overflows int64 quantity units"),
            (10000, "1E+999999999", "overflows int64 quantity units"),
            (0, "1E-999999999", "is fractional on a whole-share"),
            (10000, "1E-999999999", "exceeds four decimal places"),
        ):
            with self.subTest(scale=scale, text=text), self.assertRaisesRegex(ValueError, reason):
                units(UnexpandableDecimal(text), scale)

    def test_zero_needs_no_expansion_at_either_scale(self):
        for scale in (0, 10000):
            for text in ("0E+999999999", "-0E-999999999"):
                with self.subTest(scale=scale, text=text):
                    self.assertEqual(units(UnexpandableDecimal(text), scale), 0)

    def test_int64_limits_at_each_scale(self):
        self.assertEqual(units("-9223372036854775808.0"), -(1 << 63))
        self.assertEqual(units("9223372036854775807"), (1 << 63) - 1)
        self.assertEqual(units("922337203685477.58070", 10000), (1 << 63) - 1)
        for text, scale in (("-9223372036854775809", 0), ("9223372036854775808", 0),
                            ("922337203685477.5808", 10000)):
            with self.subTest(text=text), self.assertRaisesRegex(ValueError, "overflows int64 quantity units"):
                units(text, scale)

    def test_trailing_zeros_are_the_same_value(self):
        self.assertEqual(units(Decimal("3.50000"), 10000), 35000)
        self.assertEqual(units(Decimal("0E-8"), 10000), 0)
        self.assertEqual(units(Decimal("1E+2"), 10000), 1000000)

    def test_a_fifth_decimal_is_refused(self):
        with self.assertRaisesRegex(ValueError, "four decimal"):
            units(Decimal("3.50001"), 10000)

    def test_a_digit_beyond_the_decimal_context_is_still_refused(self):
        # Read as written: context arithmetic would round this digit away first.
        with self.assertRaisesRegex(ValueError, "four decimal"):
            units(Decimal("3.50000000000000000000000000001"), 10000)
        self.assertEqual(units(Decimal("3.50000000000000000000000000000"), 10000), 35000)
