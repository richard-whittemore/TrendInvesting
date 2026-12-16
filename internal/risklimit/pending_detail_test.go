package risklimit_test

import (
	"testing"
	"time"
)

// TestAPendingCashReadDetailStatesTheDifferenceUnderItsOwnClass: a pending
// cash read's detail opens with its own class, then states the difference
// without the unexplained class it was found under (ADR 0019, amended
// 2026-10-21). The detail is journalled, so its wording is replayed.
func TestAPendingCashReadDetailStatesTheDifferenceUnderItsOwnClass(t *testing.T) {
	g := booked(t)
	flexRead(t, g, "20250304", at.Add(-12*time.Hour))
	r := reconcileWith(t, g, "reconciliation:1", morningOf(1500, 10))
	want := "pending-cash-read: total cash: book 1000.00, fills 0.00, commissions 0.00, dividends 0.00, cash in lieu 0.00, expected 1000.00 USD, broker 1500.00 (residual 500.00); cash is compared as one net total, IBKR's TotalCashValue, so unjournalled cash activities that offset one another are not detected; the Flex reader has read IBKR's cash transactions only through 20250304, so a deposit or withdrawal it has not yet recorded may explain it; it is a cash increase of 500.00 USD, like a deposit: this result withholds no buy, and buys are sized from the cash less it until the reader's records explain it, so a credit that is reversed is never invested; the account stays Normal; the difference is checked again at each reconciliation until the reader's records explain it, or it is Degraded on cash once the reader has covered 20250305 or more than 2 sessions have closed since"
	if r.Result.Detail != want {
		t.Errorf("got  %q\nwant %q", r.Result.Detail, want)
	}
}
