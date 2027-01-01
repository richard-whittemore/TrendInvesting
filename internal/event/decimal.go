package event

import (
	"bytes"
	"errors"
	"fmt"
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

// maxJSONDecimalLength bounds a stated number before it is parsed exactly.
// The Flex reader writes a float's shortest repr, at most 24 bytes
// (-2.2250738585072014e-308), so a longer token is not one it writes.
const maxJSONDecimalLength = 64

// maxJSONDecimalExponent is an implementation bound of 400 on the exponent
// magnitude for ADR 0019's exact decimal comparison. It limits the power of
// ten built by big.Rat even for short tokens. The shortest decimals of
// finite float64s need only exponents from -324 to 308.
const maxJSONDecimalExponent = 400

var (
	errDecimalLength   = fmt.Errorf("exceeds %d bytes", maxJSONDecimalLength)
	errDecimalExponent = fmt.Errorf("has an exponent outside [-%d, %d]", maxJSONDecimalExponent, maxJSONDecimalExponent)
)

// checkJSONDecimal checks that raw states the shortest round-trip decimal
// of the finite value decoded from it, regardless of notation (ADR 0019,
// "Quantities and unexplained cash residuals both have zero tolerance").
// Check the token length and exponent magnitude before building either rational.
func checkJSONDecimal(raw []byte, value float64) error {
	if len(raw) == 0 {
		return errors.New("is missing")
	}
	if len(raw) > maxJSONDecimalLength {
		return errDecimalLength
	}
	if e := bytes.IndexAny(raw, "eE"); e >= 0 {
		// The JSON decoder has checked the syntax. Stop at the first digit
		// that takes the magnitude over the bound so it cannot overflow.
		magnitude := 0
		for i, digit := range raw[e+1:] {
			if i == 0 && (digit == '+' || digit == '-') {
				continue
			}
			magnitude = magnitude*10 + int(digit-'0')
			if magnitude > maxJSONDecimalExponent {
				return errDecimalExponent
			}
		}
	}
	exact, ok := new(big.Rat).SetString(string(raw))
	if !ok || exact.Cmp(DecimalRat(value)) != 0 {
		return errors.New("differs in value from the decoded float64's shortest round-trip decimal")
	}
	return nil
}

// CheckStatedDecimal is checkJSONDecimal for a payload read outside the
// Flex decoders, such as a transfer recovered from the journal (ADR 0019,
// "Quantities and unexplained cash residuals both have zero tolerance").
func CheckStatedDecimal(raw []byte, value float64) error {
	return checkJSONDecimal(raw, value)
}
