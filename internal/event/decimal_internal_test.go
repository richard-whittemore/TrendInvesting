package event

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"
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

// TestDecimalBoundRefusalsWrapTheirCheck checks that each decoder keeps the
// bound it refused a token for, so a caller can tell the two bounds apart
// (ADR 0019, "Quantities and unexplained cash residuals both have zero
// tolerance").
func TestDecimalBoundRefusalsWrapTheirCheck(t *testing.T) {
	t.Parallel()

	const cash = `{"event_time": "2026-06-02T04:00:00Z", "id": "ibkr-flex:T1", "payload": {"amount": 1000.0, "as_of": "2026-06-02T04:00:00Z", "currency": "USD", "equity_before": 20000.0, "transaction_id": "T1"}, "schema_version": 2, "source": "ibkr-flex", "type": "account.cash-movement"}`
	const cost = `{"event_time": "2026-06-02T04:00:00Z", "id": "ibkr-flex:C1", "payload": {"amount": 12.34, "as_of": "2026-06-02T04:00:00Z", "currency": "USD", "kind": "interest-received", "transaction_id": "C1"}, "schema_version": 1, "source": "ibkr-flex", "type": "account.cost"}`
	const dividend = `{"event_time": "2026-06-02T04:00:00Z", "id": "ibkr-flex:D1", "payload": {"cash_amount": 100.0, "currency": "USD", "effective_at": "2026-06-02T04:00:00Z", "kind": "dividend", "posting": "dividend", "symbol": "XYZQ", "transaction_id": "D1"}, "schema_version": 1, "source": "ibkr-flex", "type": "ibkr-flex.dividend"}`
	for _, tc := range []struct {
		token string
		want  error
	}{
		{"1." + strings.Repeat("0", 63), errDecimalLength},
		{"1e-401", errDecimalExponent},
	} {
		decoders := map[string]func() error{
			"cash amount": func() error {
				_, err := DecodeFlexLedger([]byte(strings.Replace(cash, "1000.0", tc.token, 1) + "\n"))
				return err
			},
			"cash equity_before": func() error {
				_, err := DecodeFlexLedger([]byte(strings.Replace(cash, "20000.0", tc.token, 1) + "\n"))
				return err
			},
			"cost": func() error {
				_, err := DecodeFlexCosts([]byte(strings.Replace(cost, "12.34", tc.token, 1) + "\n"))
				return err
			},
			"dividends file": func() error {
				_, err := DecodeFlexDividends([]byte(strings.Replace(dividend, "100.0", tc.token, 1) + "\n"))
				return err
			},
			"dividend input": func() error {
				raw := `{"posting":"dividend","symbol":"AAA","amount":` + tc.token + `,"currency":"USD","as_of":"2026-06-02T04:00:00Z","transaction_id":"T-1001"}`
				asOf := time.Date(2026, 6, 2, 4, 0, 0, 0, time.UTC)
				_, _, err := DecodeDividendInput(Envelope{ID: "ibkr-flex:T-1001", Type: DividendEventType, Source: FlexSource, SchemaVersion: DividendSchemaVersion, EventTime: asOf, Payload: []byte(raw), PayloadHash: HashPayload([]byte(raw))})
				return err
			},
		}
		for name, decode := range decoders {
			if err := decode(); !errors.Is(err, tc.want) {
				t.Errorf("%s %s: got %v, want it to wrap %v", name, tc.token, err, tc.want)
			}
		}
	}
}
