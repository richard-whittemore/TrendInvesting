package event

import (
	"strings"
	"testing"
)

// TestExactJSONDecimalBoundsItsToken holds a stated number to
// maxJSONDecimalLength bytes before it is parsed exactly, and refuses no
// token at all.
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := exactJSONDecimal(tc.raw, tc.value); got != tc.want {
				t.Errorf("exactJSONDecimal(%q, %v) = %v, want %v", tc.raw, tc.value, got, tc.want)
			}
		})
	}
}
