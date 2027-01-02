package event

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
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

// jsonNumber is the JSON number grammar (RFC 8259 §6): no sign but a
// leading minus, no leading zero, digits on both sides of a point, and an
// exponent with digits (RE2's \d is ASCII only). big.Rat's parser accepts more ("01", ".5", "0x10").
var jsonNumber = regexp.MustCompile(`^-?(0|[1-9]\d*)(\.\d+)?([eE][+-]?\d+)?$`)

// CheckStatedDecimal is checkJSONDecimal for a payload read outside the
// Flex decoders, such as a transfer recovered from the journal (ADR 0019,
// "Quantities and unexplained cash residuals both have zero tolerance").
// No decoder has checked raw's syntax or value, so it refuses a token
// outside the JSON number grammar and a value that is not finite, which
// has no decimal to compare (DecimalRat).
func CheckStatedDecimal(raw []byte, value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return errors.New("is not a finite number")
	}
	if len(raw) != 0 && len(raw) <= maxJSONDecimalLength && !jsonNumber.Match(raw) {
		return errors.New("is not a JSON number")
	}
	return checkJSONDecimal(raw, value)
}
