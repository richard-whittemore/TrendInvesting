package event

import (
	"math/big"
	"strconv"
)

// DecimalRat is value's shortest round-trip decimal, exactly: 0.1 is 1/10,
// not the nearest binary fraction. ADR 0026's capital arithmetic (point 2,
// D7-F) is done on these decimals. Each call returns a value of its own,
// which the caller may change.
//
// It returns nil for NaN and the infinities, which have no decimal, and for
// nothing else. A caller must refuse such a figure first: arithmetic on the
// nil panics, so it never becomes an amount.
func DecimalRat(value float64) *big.Rat {
	result, _ := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, 64))
	return result
}

// exactJSONDecimal reports whether raw states the shortest round-trip decimal
// of the finite value decoded from it, regardless of notation (ADR 0019).
func exactJSONDecimal(raw []byte, value float64) bool {
	exact, ok := new(big.Rat).SetString(string(raw))
	return ok && exact.Cmp(DecimalRat(value)) == 0
}
