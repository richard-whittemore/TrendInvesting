package event_test

import (
	"errors"
	"io"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func TestDecodeStrictReadsExactlyOneValue(t *testing.T) {
	t.Parallel()

	type value struct {
		A int `json:"a"`
	}
	for _, raw := range []string{`{"a":1}`, "{\"a\":1}\n", " \t\r\n{\"a\":1} \t\r\n"} {
		var v value
		if err := event.DecodeStrict([]byte(raw), &v); err != nil || v.A != 1 {
			t.Errorf("DecodeStrict(%q) = %+v, %v; want a of 1", raw, v, err)
		}
	}
	for _, tail := range []string{"}", "]", "\n}", `{"a":2}`, ` {"a":2}`, " 2", "null", ",", "x", "\x00"} {
		var v value
		if err := event.DecodeStrict([]byte(`{"a":1}`+tail), &v); !errors.Is(err, event.ErrTrailingData) {
			t.Errorf("DecodeStrict with %q after the value = %v, want ErrTrailingData", tail, err)
		}
		if v.A != 1 {
			t.Errorf("DecodeStrict with %q after the value left a of %d, want the first value's 1", tail, v.A)
		}
	}
	for _, raw := range []string{`{"a":1,"b":2}`, `{"a":"x"}`, `{"a":1`, "]"} {
		var v value
		if err := event.DecodeStrict([]byte(raw), &v); err == nil || errors.Is(err, event.ErrTrailingData) {
			t.Errorf("DecodeStrict(%q) = %v, want a decode error", raw, err)
		}
	}
	for _, raw := range []string{"", " \n"} {
		var v value
		if err := event.DecodeStrict([]byte(raw), &v); !errors.Is(err, io.EOF) {
			t.Errorf("DecodeStrict(%q) = %v, want io.EOF", raw, err)
		}
	}
}

// TestARecordWithAnythingAfterItIsRefused drives this package's readers of
// recorded payloads (ADR 0015) and of the Flex reader's two ledgers
// (ADR 0019, "Explained means"): each reads one whole record or refuses it.
func TestARecordWithAnythingAfterItIsRefused(t *testing.T) {
	t.Parallel()

	const delisting = `{"instrument_id":"AAPL","kind":"delisting","effective_at":"2026-02-27T00:00:00Z"}`
	corporateAction := func(version uint32) func(string) error {
		return func(raw string) error {
			_, err := event.UpcastCorporateActionPayload(version, []byte(raw))
			return err
		}
	}
	for _, tc := range []struct {
		name, record string
		read         func(string) error
	}{
		{"corporate action schema 1", delisting, corporateAction(1)},
		{"corporate action schema 2", delisting, corporateAction(2)},
		{"corporate action schema 3", delisting, corporateAction(3)},
		{"Flex cash ledger", ledgerLine, func(raw string) error {
			_, err := event.DecodeFlexLedger([]byte(raw + "\n"))
			return err
		}},
		{"Flex costs ledger", costLine, func(raw string) error {
			_, err := event.DecodeFlexCosts([]byte(raw + "\n"))
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, space := range []string{"", " ", "\r"} {
				if err := tc.read(tc.record + space); err != nil {
					t.Errorf("followed by %q: %v", space, err)
				}
			}
			for _, tail := range []string{"}", "]", " {}", "x"} {
				if err := tc.read(tc.record + tail); !errors.Is(err, event.ErrTrailingData) {
					t.Errorf("followed by %q: error = %v, want ErrTrailingData", tail, err)
				}
			}
		})
	}
}
