package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// iraDirWithSkips is an engine folder holding an IRA's log, and, when lines
// is not empty, the data job's skip file beside the streams
// (docs/manual/alerts-and-dashboard.md, "Dividends skipped for want of an
// exchange rate"). It returns the folder and the skip file's path.
func iraDirWithSkips(t *testing.T, lines string) (dir, skips string) {
	t.Helper()
	var buf memoryFile
	log, err := journal.CreateLog(&buf, journal.NewLogHeader("h", "v"))
	if err != nil {
		t.Fatal(err)
	}
	entries := iraEntries(t, "DU0000001")
	for _, group := range [][]journal.Entry{entries[:1], entries[1:4], entries[4:]} {
		if err := log.Append(group); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	dir = filepath.Join(root, "engines", "trad-ira")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.log"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	skips = filepath.Join(root, "streams", "trad-ira", "skipped-dividends.jsonl")
	if lines != "" {
		if err := os.MkdirAll(filepath.Dir(skips), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(skips, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, skips
}

func skipHandler(dir, skips string) http.Handler {
	return newHandlerWith(source{dirs: []string{dir}, skips: map[string]string{dir: skips}}, "SPY", os.ReadFile)
}

const oneSkip = `{"skipped_dividend_version":1,"as_of":"2024-01-02","ticker":"AAA","ex_date":"2023-12-14","currency":"ZZZ","reason":"currency ZZZ not covered by ECB"}` + "\n"

func TestDashboardShowsASkippedDividendOnTheIRAView(t *testing.T) {
	dir, skips := iraDirWithSkips(t, oneSkip)
	h := skipHandler(dir, skips)
	for _, url := range []string{"/", "/api/summary.json"} {
		rec := get(h, http.MethodGet, url)
		text := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", url, rec.Code)
		}
		for _, want := range []string{"AAA", "2023-12-14", "ZZZ", "not covered by ECB", "2024-01-02"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: skip detail %q absent: %s", url, want, text)
			}
		}
	}
	if !strings.Contains(get(h, http.MethodGet, "/").Body.String(), "as of 2024-01-02") {
		t.Error("the card does not date the list")
	}
	if !strings.Contains(get(h, http.MethodGet, "/").Body.String(), "Dividends skipped for want of an exchange rate") {
		t.Error("the page has no skipped-dividends heading")
	}
}

func TestDashboardShowsNothingExtraWithoutSkips(t *testing.T) {
	dir, skips := iraDirWithSkips(t, "") // the file is absent: the run skipped none
	withFile := get(skipHandler(dir, skips), http.MethodGet, "/").Body.String()
	without := get(newHandlerWith(source{dirs: []string{dir}}, "SPY", os.ReadFile), http.MethodGet, "/").Body.String()
	if withFile != without {
		t.Error("an absent skip file changed the page")
	}
	for _, url := range []string{"/", "/api/summary.json"} {
		text := get(skipHandler(dir, skips), http.MethodGet, url).Body.String()
		if strings.Contains(text, "skipped for want") || strings.Contains(text, "SkippedDividends") {
			t.Errorf("%s: skip section shown with no skips", url)
		}
	}
}

func TestDashboardSaysWhenTheSkipFileCannotBeRead(t *testing.T) {
	for name, lines := range map[string]string{
		"later version": `{"skipped_dividend_version":2,"ticker":"AAA"}` + "\n",
		"not JSON":      "garbage\n",
	} {
		dir, skips := iraDirWithSkips(t, lines)
		text := get(skipHandler(dir, skips), http.MethodGet, "/").Body.String()
		if !strings.Contains(text, "skip record cannot be read") {
			t.Errorf("%s: an unreadable skip file was shown as no skips", name)
		}
	}
}

func TestSkippedDividendFlagPlacesEachFileWithItsAccount(t *testing.T) {
	one, two := "/engines/a", "/engines/b"
	got, err := skipsOf([]string{"/streams/a/skipped-dividends.jsonl"}, nil, []string{one})
	if err != nil || got[one] != "/streams/a/skipped-dividends.jsonl" {
		t.Fatalf("bare path: %v, %v", got, err)
	}
	got, err = skipsOf([]string{two + "=/streams/b/skipped-dividends.jsonl"}, nil, []string{one, two})
	if err != nil || got[two] != "/streams/b/skipped-dividends.jsonl" || len(got) != 1 {
		t.Fatalf("named path: %v, %v", got, err)
	}
	if _, err := skipsOf([]string{"/x"}, nil, []string{one, two}); err == nil || !strings.Contains(err.Error(), "-skipped-dividends") {
		t.Errorf("an unplaceable path was accepted, or the error names the wrong flag: %v", err)
	}
}
