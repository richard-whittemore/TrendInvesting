"""Exact decimal reading of the numbers IBKR reports (ADR 0019: no binary-float money)."""
import re
import sys
from decimal import ROUND_HALF_UP, Context, Decimal, InvalidOperation, Overflow

# ibapi's UNSET_DOUBLE is sys.float_info.max. Figures this large in either
# direction are unavailable evidence (ADR 0019).
UNSET_FIGURE = Decimal("1.7E308")
_UNSET_FLOAT = float(UNSET_FIGURE)
# Enough digits to hold any figure below UNSET_FIGURE to the cent, exactly.
_CENTS_CONTEXT = Context(prec=320, rounding=ROUND_HALF_UP)
_CENT = Decimal("0.01")
_BROKER_NUMBER = re.compile(r"[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?")


def is_unset_figure(value):
    """True when a Decimal from to_decimal is IBKR's unset marker, of either sign, or cannot be sent (ADR 0019).

    Any magnitude at or above UNSET_FIGURE is the marker, never a balance
    or a price; a magnitude too large to compare is unreadable too. So is
    one just below it that rounds to it as the float the engine is sent,
    since the engine could not tell it from the marker, and a non-zero
    figure below that float's normal range, which the engine would read as
    zero or as a subnormal of lost precision. So, last, is a figure whose
    whole cents change on the trip through that float: the engine counts
    cents half away from zero on the float's shortest decimal
    (internal/reconcile.Cents), so its cents must equal the figure's own.
    All of these are unverifiable, never a balance. A true zero is a balance.
    """
    try:
        if abs(value) >= UNSET_FIGURE:
            return True
        as_float = float(value)
        if abs(as_float) >= _UNSET_FLOAT or (value != 0 and abs(as_float) < sys.float_info.min):
            return True
        sent = Decimal(repr(as_float))
        return _CENTS_CONTEXT.quantize(sent, _CENT) != _CENTS_CONTEXT.quantize(value, _CENT)
    except (Overflow, InvalidOperation):
        return True


def to_decimal(value, what):
    """Return value as a finite Decimal, or raise ValueError naming what.

    IBKR delivers account values as strings, quantities as Decimal, and prices
    as Python floats. For exact decimal handling (ADR 0019), a float is read
    through repr, its shortest round-trip form, so 101.25 becomes Decimal("101.25").
    The adapter accepts only ASCII decimal text without whitespace or digit
    separators. Booleans, NaN and infinities are refused rather than coerced.
    """
    if isinstance(value, bool) or value is None:
        raise ValueError("{} is not a number: {!r}".format(what, value))
    if isinstance(value, Decimal):
        result = value
    elif isinstance(value, int):
        result = Decimal(value)
    elif isinstance(value, float):
        result = Decimal(repr(value))
    elif isinstance(value, str):
        if not _BROKER_NUMBER.fullmatch(value):
            if re.fullmatch(r"[+-]?(?:inf(?:inity)?|s?nan[0-9]*)", value, re.ASCII | re.IGNORECASE):
                raise ValueError("{} is not finite: {!r}".format(what, value))
            raise ValueError("{} is not a number: {!r}".format(what, value))
        try:
            result = Decimal(value)
        except InvalidOperation:
            raise ValueError("{} is not a number: {!r}".format(what, value)) from None
    else:
        raise ValueError("{} is not a number: {!r}".format(what, value))
    if not result.is_finite():
        raise ValueError("{} is not finite: {!r}".format(what, value))
    return result
