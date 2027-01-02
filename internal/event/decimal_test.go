package event_test

import (
	"math"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func TestDecimalRatIsTheShortestDecimalExactly(t *testing.T) {
	for _, tt := range []struct {
		value float64
		want  *big.Rat
	}{
		{0, new(big.Rat)},
		{math.Copysign(0, -1), new(big.Rat)},
		{0.1, big.NewRat(1, 10)},
		{-0.1, big.NewRat(-1, 10)},
		{0.0001, big.NewRat(1, 10000)},
		{10.10, big.NewRat(101, 10)},
		{1234567.89, big.NewRat(123456789, 100)},
		{1e-7, big.NewRat(1, 10000000)},
		{1e18, big.NewRat(1000000000000000000, 1)},
		{1 << 53, big.NewRat(1<<53, 1)},
	} {
		got := event.DecimalRat(tt.value)
		if got == nil || got.Cmp(tt.want) != 0 {
			t.Errorf("DecimalRat(%v) = %v, want %v", tt.value, got, tt.want)
		}
	}
}

func TestDecimalRatReturnsAFreshValue(t *testing.T) {
	first := event.DecimalRat(0.1)
	first.Add(first, big.NewRat(1, 1))
	if got := event.DecimalRat(0.1); got.Cmp(big.NewRat(1, 10)) != 0 {
		t.Errorf("DecimalRat(0.1) = %v after a caller changed an earlier result, want 1/10", got)
	}
}

func TestDecimalRatIsNilForAFigureThatIsNotFinite(t *testing.T) {
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got := event.DecimalRat(value); got != nil {
			t.Errorf("DecimalRat(%v) = %v, want nil", value, got)
		}
	}
}

// TestDecimalRatIsTheSameFigureInEitherNotation covers every finite binary
// exponent, both signs: the shortest decimal denotes one exact figure whether
// it is written in plain ('f') or exponent ('g') notation, and that figure
// reads back as the same float.
func TestDecimalRatIsTheSameFigureInEitherNotation(t *testing.T) {
	check := func(value float64) {
		t.Helper()
		plain, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'f', -1, 64))
		if !ok {
			t.Fatalf("%v has no plain decimal", value)
		}
		got := event.DecimalRat(value)
		if got == nil || got.Cmp(plain) != 0 {
			t.Fatalf("DecimalRat(%v) = %v, want the plain notation's %v", value, got, plain)
		}
		if back, _ := got.Float64(); back != value {
			t.Fatalf("DecimalRat(%v) reads back as %v", value, back)
		}
	}
	for _, value := range []float64{
		0, 0.01, 0.05, 0.0001, 0.98, 1, 99.99, 100.005, 4000, 123456.78, 999999.99, 1e6, 1e20, 1e21, 1e22, 1e-4, 1e-5,
		math.MaxFloat64, math.SmallestNonzeroFloat64, math.Nextafter(1, 0), math.Nextafter(1, 2),
	} {
		check(value)
		check(-value)
	}
	const mantissaBits, maxFiniteExponent = 52, 2046
	for exponent := uint64(0); exponent <= maxFiniteExponent; exponent++ {
		for _, mantissa := range []uint64{0, 1, 0x5555555555555, 0x9e3779b97f4a7, 1<<mantissaBits - 1} {
			value := math.Float64frombits(exponent<<mantissaBits | mantissa)
			check(value)
			check(-value)
		}
	}
}

func TestDefaultFractionalIncrement(t *testing.T) {
	if event.DefaultFractionalIncrement != "0.0001" {
		t.Errorf("default increment = %q, want ADR 0026's 0.0001", event.DefaultFractionalIncrement)
	}
	unset, err := event.FractionalIncrementTicks("")
	if err != nil {
		t.Fatal(err)
	}
	stated, err := event.FractionalIncrementTicks(event.DefaultFractionalIncrement)
	if err != nil || unset != stated || stated != 1 {
		t.Errorf("unset increment = %d ticks, stated default = %d (%v), want 1 each", unset, stated, err)
	}

	p := validMomentumConfiguration()
	p.Execution.ShareQuantity = event.ShareQuantityFractional
	p.Execution.FractionalIncrement = ""
	before := event.TargetWeightConfigurationHash(p)
	p.Execution.FractionalIncrement = event.DefaultFractionalIncrement
	if after := event.TargetWeightConfigurationHash(p); after != before {
		t.Errorf("stating the default increment changed the configuration hash: %s, want %s", after, before)
	}
}

func TestFlexLedgerDecimalRefusalsNameTheFailedCheck(t *testing.T) {
	for _, tc := range []struct{ token, reason string }{
		{"1." + strings.Repeat("0", 63), "exceeds 64 bytes"},
		{"1.0049999999999999", "differs in value from the decoded float64's shortest round-trip decimal"},
		// Exactly representable as a float64, but its shortest round-trip
		// decimal is 1000000000000000100.
		{"1000000000000000128", "differs in value from the decoded float64's shortest round-trip decimal"},
		// Each decodes to zero, so the check must come before the nonzero
		// amount and positive equity checks.
		{"1e-401", "exponent outside [-400, 400]"},
		{"1e-400", "differs in value from the decoded float64's shortest round-trip decimal"},
		{"0." + strings.Repeat("0", 63), "exceeds 64 bytes"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			for _, field := range []struct{ original, name string }{
				{"1000.0", "amount"},
				{"20000.0", "equity_before"},
			} {
				raw := strings.Replace(ledgerLine, field.original, tc.token, 1) + "\n"
				records, err := event.DecodeFlexLedger([]byte(raw))
				if records != nil || err == nil || !strings.Contains(err.Error(), field.name) || !strings.Contains(err.Error(), tc.reason) {
					t.Errorf("cash %s: got %d records, %v, want refusal naming %q", field.name, len(records), err, tc.reason)
				}
			}
			records, err := event.DecodeFlexCosts([]byte(costLine + "\n" + restatedLine("1", tc.token) + "\n"))
			if records != nil || err == nil || !strings.Contains(err.Error(), "amount") || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("cost: got %d records, %v, want refusal naming %q", len(records), err, tc.reason)
			}
		})
	}
}

func TestCheckStatedDecimalRefusesWhatTheFlexDecodersRefuse(t *testing.T) {
	if err := event.CheckStatedDecimal([]byte("1000.5"), 1000.5); err != nil {
		t.Fatalf("a figure stated as its shortest decimal: %v", err)
	}
	for _, tc := range []struct {
		raw    []byte
		value  float64
		reason string
	}{
		{nil, 0, "is missing"},
		{[]byte{}, 0, "is missing"},
		{[]byte("1." + strings.Repeat("0", 63)), 1, "exceeds 64 bytes"},
		{[]byte("1e-401"), 0, "exponent outside [-400, 400]"},
		{[]byte("1.0049999999999999"), 1.005, "differs in value"},
	} {
		if err := event.CheckStatedDecimal(tc.raw, tc.value); err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("CheckStatedDecimal(%q, %v) = %v, want refusal naming %q", tc.raw, tc.value, err, tc.reason)
		}
	}
}

// A payload recovered from the journal skips the JSON decoder's syntax
// check, so CheckStatedDecimal refuses any token outside the JSON number
// grammar (RFC 8259 §6) and a figure with no decimal, and accepts each
// notation of the same finite decimal (ADR 0019, "Quantities and
// unexplained cash residuals both have zero tolerance").
func TestCheckStatedDecimalHoldsToTheJSONNumberGrammar(t *testing.T) {
	for _, tt := range []struct {
		raw   string
		value float64
	}{
		{"", 0}, {" 1", 1}, {"1 ", 1}, {"+1", 1}, {"01", 1}, {"-01", -1}, {"1.", 1}, {".5", 0.5},
		{"1e", 1}, {"1e+", 1}, {"1E-", 1}, {"1.0e", 1}, {"0x10", 16}, {"1_000", 1000}, {"--1", 1},
		{"NaN", math.NaN()}, {"Inf", math.Inf(1)}, {"-Infinity", math.Inf(-1)}, {`"1"`, 1}, {"null", 0},
		{"1", math.NaN()}, {"1", math.Inf(1)}, {"-1", math.Inf(-1)},
	} {
		if err := event.CheckStatedDecimal([]byte(tt.raw), tt.value); err == nil {
			t.Errorf("CheckStatedDecimal(%q, %v) = nil, want a refusal", tt.raw, tt.value)
		}
	}
	for _, tt := range []struct {
		raw   string
		value float64
	}{
		{"0", 0}, {"-0", 0}, {"1000", 1000}, {"-1000.5", -1000.5}, {"0.1", 0.1}, {"1e3", 1000}, {"1E3", 1000},
		{"1e+3", 1000}, {"1.5e-3", 0.0015}, {"10.00", 10}, {"0e0", 0},
	} {
		if err := event.CheckStatedDecimal([]byte(tt.raw), tt.value); err != nil {
			t.Errorf("CheckStatedDecimal(%q, %v) = %v, want nil", tt.raw, tt.value, err)
		}
	}
}
