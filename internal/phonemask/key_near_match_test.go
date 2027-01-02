package phonemask

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A multi-MiB key that carries an account number and nearly matches a long,
// repetitive body at almost every offset is searched for and not found without
// rescanning the key at each offset, so one such record cannot spend the
// reporter's service deadline (ADR 0028). The account sits at the key's end in
// one case and at its start in the other, so a rescan comparing from either end
// of the key meets a long near-match. The key is redacted whole, and the body,
// which does not hold it, keeps everything but its own account number
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
//
// The deadline is relative to masking the same body with a short key, which
// pays for the same passes over the body under whatever instrumentation is
// active, so a slower build does not fail a linear search. A search that
// rescans the key at each offset makes about four million million byte
// comparisons and overruns it.
func TestPhoneMasksLongNearMatchKeyQuickly(t *testing.T) {
	run := strings.Repeat("a", 1<<22)
	body := run + " U5678"

	began := time.Now()
	Redact(report.Alert{Key: "U1234", Body: body})
	baseline := time.Since(began)
	deadline := 5*baseline + 5*time.Second

	for _, tc := range []struct{ name, key string }{
		{"account at the key's end", run[:1<<21] + ":U1234"},
		{"account at the key's start", "U1234:" + run[:1<<21]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan report.Alert, 1)
			go func() {
				done <- Redact(report.Alert{Key: tc.key, Body: body})
			}()
			select {
			case got := <-done:
				if got.Key != report.Redacted {
					t.Errorf("got a key of %d bytes, want it redacted whole", len(got.Key))
				}
				if want := run + " " + report.Redacted; got.Body != want {
					t.Errorf("got a body of %d bytes ending %q, want %d bytes with only the account number redacted",
						len(got.Body), got.Body[max(0, len(got.Body)-40):], len(want))
				}
			case <-time.After(deadline):
				t.Fatalf("masking with a long near-match key took more than %v (%v with a short key)", deadline, baseline)
			}
		})
	}
}
