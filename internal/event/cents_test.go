package event_test

import (
	"math"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestFormatCents pins the text journalled details carry: a replay compares
// them byte for byte (ADR 0019).
func TestFormatCents(t *testing.T) {
	for _, tt := range []struct {
		cents int64
		want  string
	}{
		{0, "0.00"},
		{1, "0.01"},
		{-1, "-0.01"},
		{10, "0.10"},
		{99, "0.99"},
		{-99, "-0.99"},
		{100, "1.00"},
		{-100, "-1.00"},
		{-101, "-1.01"},
		{105, "1.05"},
		{123456789, "1234567.89"},
		{-123456789, "-1234567.89"},
		{math.MaxInt64, "92233720368547758.07"},
		{-math.MaxInt64, "-92233720368547758.07"},
		// The lowest int64 has no positive counterpart; it still prints as
		// an amount, never as a doubled sign.
		{math.MinInt64, "-92233720368547758.08"},
	} {
		if got := event.FormatCents(tt.cents); got != tt.want {
			t.Errorf("FormatCents(%d) = %q, want %q", tt.cents, got, tt.want)
		}
	}
}
