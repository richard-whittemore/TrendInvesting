package accountidtest

import (
	"strings"
	"testing"
)

// TestAnUnreadableTableIsRefused: a table that is not JSON yields an error,
// never an empty table that would pass every caller's test.
func TestAnUnreadableTableIsRefused(t *testing.T) {
	if _, err := decodeCases([]byte("{not json")); err == nil {
		t.Fatal("an unreadable table was read")
	}
}

// TestAnEmptyTableIsRefused: a table with no rows yields an error, never an
// empty table that every caller's loop would pass over without checking
// anything.
func TestAnEmptyTableIsRefused(t *testing.T) {
	for _, raw := range []string{`{}`, `{"cases": []}`} {
		if _, err := decodeCases([]byte(raw)); err == nil {
			t.Errorf("the empty table %s was read", raw)
		}
	}
}

// TestTheShippedTableIsRead: the table that ships holds rows whose parts agree
// with one another: every listed account number occurs in the text in and not
// in the text out, the text out names one "<account>" per listed number, and
// the text out differs from the text in exactly when a number is listed. A row
// whose list is incomplete or mistyped would otherwise leave a masker
// unchecked on that number (ADR 0028).
func TestTheShippedTableIsRead(t *testing.T) {
	cases, err := Cases()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.In == "" || c.Out == "" {
			t.Errorf("a row of the shared table is incomplete: %+v", c)
		}
		for _, id := range c.IDs {
			if !strings.Contains(c.In, id) {
				t.Errorf("the listed number %q is not in the text in: %+v", id, c)
			}
			if strings.Contains(c.Out, id) {
				t.Errorf("the listed number %q survives in the text out: %+v", id, c)
			}
		}
		if n := strings.Count(c.Out, "<account>"); n != len(c.IDs) {
			t.Errorf("the text out holds %d <account> but %d numbers are listed: %+v", n, len(c.IDs), c)
		}
		if (c.In != c.Out) != (len(c.IDs) > 0) {
			t.Errorf("the text out differs from the text in only when numbers are listed: %+v", c)
		}
	}
}
