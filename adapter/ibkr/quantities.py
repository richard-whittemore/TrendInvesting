"""Exact broker shares and engine units (ADR 0026 D7-F; internal/event/quantity.go).

A missing scale is legacy whole shares; 10000 is ten-thousandths. No other
scale or rounding is allowed. Broker readings use Decimal shares; durable
engine records use signed int64 units, nonnegative for D7-F.
"""
from decimal import Decimal
from values import to_decimal
from wire import kinds

SCALE = 10000
INT64_MAX = (1 << 63) - 1


def valid_scale(scale):
    return type(scale) is int and scale in (0, SCALE)


def quantity_scale(config):
    """The configured account's input contract selects D7-F, never a reported fraction."""
    return SCALE if config.account_snapshot_version == kinds.ACCOUNT_SNAPSHOT_FRACTIONAL_CASH[1] else 0


def _scale(scale):
    if not valid_scale(scale):
        raise ValueError("quantity_scale must be 0 (whole-share) or 10000 (D7-F)")


def units(value, scale=0, what="quantity"):
    """Convert finite broker shares to int64 units without rounding (ADR 0026, D7-F)."""
    _scale(scale)
    value = to_decimal(value, what)
    if value.is_zero():
        return 0
    sign, digits, exponent = value.as_tuple()
    if scale and sign:
        raise ValueError("{} {} must be nonnegative for D7-F".format(what, value))

    # Position of the decimal point in units. Only zeros may follow it:
    # "3.50000" is 3.5, but context arithmetic could hide a far nonzero digit.
    width = len(digits) + exponent + (4 if scale else 0)
    if width <= 0 or any(digits[width:]):
        if not scale:
            raise ValueError("{} {} is fractional on a whole-share (D7-L) account".format(what, value))
        raise ValueError("{} {} exceeds four decimal places".format(what, value))

    # Bound the exponent before expansion. Both int64 limits have 19 digits.
    if width > 19:
        raise ValueError("{} overflows int64 quantity units".format(what))
    scaled = Decimal((sign, digits[:width], max(0, width - len(digits))))
    if scaled < -(1 << 63) or scaled > INT64_MAX:
        raise ValueError("{} overflows int64 quantity units".format(what))
    return int(scaled)


def shares(value, scale=0):
    """Decode exact engine units into broker shares, refusing a malformed wire value."""
    _scale(scale)
    if type(value) is not int or not -(1 << 63) <= value <= INT64_MAX or (scale and value < 0):
        raise ValueError("quantity must be int64 units, nonnegative for D7-F")
    if not scale:
        return Decimal(value)
    return Decimal("{}.{:04d}".format(value // SCALE, value % SCALE))
