package accountidtest

import "testing"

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

// TestTheShippedTableIsRead: the table that ships holds rows, each with a
// text in and a text out.
func TestTheShippedTableIsRead(t *testing.T) {
	cases, err := Cases()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.In == "" || c.Out == "" {
			t.Errorf("a row of the shared table is incomplete: %+v", c)
		}
	}
}
