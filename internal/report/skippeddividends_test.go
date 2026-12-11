package report

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
)

func readString(text string, err error) func(string) ([]byte, error) {
	return func(string) ([]byte, error) { return []byte(text), err }
}

func TestLoadSkippedDividendsReadsEachLine(t *testing.T) {
	text := `{"skipped_dividend_version":1,"as_of":"2024-01-02","ticker":"AAA","ex_date":"2023-12-14","currency":"ZZZ","reason":"not covered"}` + "\n\n" +
		`{"skipped_dividend_version":1,"as_of":"2024-01-02","ticker":"BBB","ex_date":"2023-12-15","currency":null,"reason":"no currency"}` + "\n"
	items, note := LoadSkippedDividends("p", readString(text, nil))
	want := []SkippedDividend{{"AAA", "2023-12-14", "ZZZ", "not covered", "2024-01-02"}, {"BBB", "2023-12-15", "", "no currency", "2024-01-02"}}
	if note != "" || len(items) != 2 || items[0] != want[0] || items[1] != want[1] {
		t.Fatalf("got %v, %q", items, note)
	}
}

func TestLoadSkippedDividendsNoFileMeansNoSkips(t *testing.T) {
	if items, note := LoadSkippedDividends("", readString("", nil)); items != nil || note != "" {
		t.Errorf("no path: %v, %q", items, note)
	}
	if items, note := LoadSkippedDividends("p", readString("", fs.ErrNotExist)); items != nil || note != "" {
		t.Errorf("missing file: %v, %q", items, note)
	}
}

func TestLoadSkippedDividendsNeverTakesUnreadableForNone(t *testing.T) {
	if _, note := LoadSkippedDividends("p", readString("", errors.New("permission denied"))); !strings.Contains(note, "cannot be read") {
		t.Errorf("read error: %q", note)
	}
	for _, text := range []string{
		"garbage\n",
		`{"skipped_dividend_version":2,"ticker":"A","ex_date":"2023-12-14"}` + "\n",
		`{"ticker":"A","ex_date":"2023-12-14"}` + "\n",
		`{"skipped_dividend_version":1,"ticker":"A"}` + "\n",
		`{"skipped_dividend_version":1,"ticker":"A","ex_date":"2023-12-14"}` + "\n",
		`{"skipped_dividend_version":1,"as_of":"x","ticker":"A","ex_date":"2023-12-14"}` + "\n",
		`{"skipped_dividend_version":1,"as_of":"2024-01-02","ticker":"A","ex_date":"2023-12-14"}` + "\n" +
			`{"skipped_dividend_version":1,"as_of":"2024-01-03","ticker":"B","ex_date":"2023-12-14"}` + "\n",
	} {
		items, note := LoadSkippedDividends("p", readString(text, nil))
		if items != nil || !strings.Contains(note, "cannot be read") {
			t.Errorf("%q: %v, %q", text, items, note)
		}
	}
}
