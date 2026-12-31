package event

import (
	"math"
	"strings"
	"testing"
)

// TestExactJSONDecimalBoundsItsToken refuses absent, empty and over-long
// tokens and reads an exact token at the bound (ADR 0019, "Quantities and
// unexplained cash residuals both have zero tolerance").
func TestExactJSONDecimalBoundsItsToken(t *testing.T) {
	t.Parallel()

	atBound := "1000." + strings.Repeat("0", maxJSONDecimalLength-len("1000."))
	for _, tc := range []struct {
		name  string
		raw   []byte
		value float64
		want  bool
	}{
		{"nil", nil, 0, false},
		{"empty", []byte{}, 0, false},
		{"exactly at the bound", []byte(atBound), 1000, true},
		{"one over the bound", []byte(atBound + "0"), 1000, false},
		{"a short exact token", []byte("1000.0"), 1000, true},
		{"smallest positive float", []byte("5e-324"), math.SmallestNonzeroFloat64, true},
		{"largest finite float", []byte("1.7976931348623157e308"), math.MaxFloat64, true},
		{"zero", []byte("0"), 0, true},
		{"signed zero", []byte("-0"), math.Copysign(0, -1), true},
		{"zero exponent", []byte("0e0"), 0, true},
		{"negative exponent bound", []byte("0e-400"), 0, true},
		{"positive exponent bound", []byte("0E+400"), 0, true},
		{"padded exponent", []byte("1e-00000001"), 0.1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := checkJSONDecimal(tc.raw, tc.value); (err == nil) != tc.want {
				t.Errorf("checkJSONDecimal(%q, %v) = %v, want accepted=%v", tc.raw, tc.value, err, tc.want)
			}
		})
	}
}

// TestExactJSONDecimalBoundsItsExponent checks that even a short token
// cannot allocate a large power before the exact comparison (ADR 0019,
// "Quantities and unexplained cash residuals both have zero tolerance").
func TestExactJSONDecimalBoundsItsExponent(t *testing.T) {
	for _, token := range []string{"1e-1000000", "0e-1000000", "1E+999999", "-1e-401", "0e401", "0e18446744073709551616"} {
		raw := []byte(token)
		var accepted bool
		allocs := testing.AllocsPerRun(5, func() {
			accepted = checkJSONDecimal(raw, 0) == nil
		})
		if accepted || allocs != 0 {
			t.Errorf("%s: accepted=%t, allocations=%g, want refusal without allocation", token, accepted, allocs)
		}
	}
}
