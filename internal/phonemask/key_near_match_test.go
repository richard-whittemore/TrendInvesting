package phonemask

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A multi-MiB key that carries an account number and nearly matches a long,
// repetitive body at every offset is searched for and not found without
// rescanning the key at each offset, so one such record cannot spend the
// reporter's service deadline (ADR 0028). The key is redacted whole, and the
// body, which does not hold it, keeps everything but its own account number
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksLongNearMatchKeyQuickly(t *testing.T) {
	// The body's long run matches the key's first 2 MiB at about two million
	// offsets, so even a rescan that compares memory in blocks overruns the
	// deadline many times over.
	run := strings.Repeat("a", 1<<22)
	key := run[:1<<21] + ":U1234"
	done := make(chan report.Alert, 1)
	go func() {
		done <- Redact(report.Alert{Key: key, Body: run + " U5678"})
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
	case <-time.After(10 * time.Second):
		t.Fatal("masking with a long near-match key took more than 10s")
	}
}
