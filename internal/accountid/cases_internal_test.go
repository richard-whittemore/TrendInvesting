package accountid

import "testing"

// TestAnUnreadableTableIsRefused: a table that is not JSON yields an error,
// never an empty table that would pass every caller's test.
func TestAnUnreadableTableIsRefused(t *testing.T) {
	if _, err := decodeCases([]byte("{not json")); err == nil {
		t.Fatal("an unreadable table was read")
	}
}
