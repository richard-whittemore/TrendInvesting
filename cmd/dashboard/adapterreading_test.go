package main

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The card shows the adapter's incomplete-read episode record (ADR 0025,
// amended 2026-12-14; docs/manual/ibkr-adapter.md, "A reading of positions
// or cash that stays incomplete"). Every record here is synthetic.

const (
	openEpisode = `{"attempts": 4, "deliveries_waiting": [], "last_read": "2026-03-07T15:21:00Z", "order_due": "", ` +
		`"reason": "cash unread", "start_known": true, "started": "2026-03-07T15:00:30.250000Z", "version": 1}`
	waitingLine = "waiting for a complete IBKR reading since 2026-03-07 15:00Z (4 attempts, latest read 2026-03-07 15:21Z)"
	unknownLine = "adapter reading state unknown"
)

// readingRecord is the record's path in instance's adapter folder, which
// exists, and, when raw is not empty, the record in it.
func readingRecord(t *testing.T, instance, raw string) string {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "adapters", instance)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(folder, "pending.json.incomplete-read")
	if raw != "" {
		if err := os.WriteFile(record, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return record
}

func readingHandler(dir, record string, readFile func(string) ([]byte, error)) http.Handler {
	return newHandlerWith(source{dirs: []string{dir}, readings: map[string]string{dir: record}}, "SPY", readFile)
}

// wantReading checks the page and the JSON both show want.
func wantReading(t *testing.T, h http.Handler, want string) {
	t.Helper()
	for _, url := range []string{"/", "/api/summary.json"} {
		rec := get(h, http.MethodGet, url)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: status %d, want %q shown", url, rec.Code, want)
		}
	}
}

func TestTheCardShowsAnOpenIncompleteReadEpisode(t *testing.T) {
	dir, _ := iraDirWithSkips(t, "")
	wantReading(t, readingHandler(dir, readingRecord(t, "trad-ira", openEpisode), os.ReadFile), waitingLine)
}

// The adapter removes the record when a read completes and writes none at a
// start, so a folder without one is what a healthy adapter leaves.
func TestTheCardSaysNothingOfAClosedEpisodeAndFollowsTheRecordOnEachRequest(t *testing.T) {
	dir, _ := iraDirWithSkips(t, "")
	record := readingRecord(t, "trad-ira", openEpisode)
	h := readingHandler(dir, record, os.ReadFile)
	wantReading(t, h, waitingLine)
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"/", "/api/summary.json"} {
		text := get(h, http.MethodGet, url).Body.String()
		for _, no := range []string{"complete IBKR reading", unknownLine, "AdapterReading"} {
			if strings.Contains(text, no) {
				t.Errorf("%s: %q shown with no episode open", url, no)
			}
		}
	}
}

func TestTheCardSaysUnknownWhenTheRecordCannotBeTrusted(t *testing.T) {
	denied := func(record string) func(string) ([]byte, error) {
		return func(path string) ([]byte, error) {
			if path == record {
				return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}
			}
			return os.ReadFile(path)
		}
	}
	dir, _ := iraDirWithSkips(t, "")
	unreadable := readingRecord(t, "trad-ira", openEpisode)
	noFolder := filepath.Join(t.TempDir(), "trad-ira", "pending.json.incomplete-read")
	for name, h := range map[string]http.Handler{
		"unreadable":        readingHandler(dir, unreadable, denied(unreadable)),
		"folder missing":    readingHandler(dir, noFolder, os.ReadFile),
		"empty":             readingHandler(dir, readingRecord(t, "trad-ira", "\n"), os.ReadFile),
		"part of a record":  readingHandler(dir, readingRecord(t, "trad-ira", openEpisode[:60]), os.ReadFile),
		"wrong type":        readingHandler(dir, readingRecord(t, "trad-ira", strings.Replace(openEpisode, `"start_known": true`, `"start_known": "yes"`, 1)), os.ReadFile),
		"another version":   readingHandler(dir, readingRecord(t, "trad-ira", strings.Replace(openEpisode, `"version": 1`, `"version": 2`, 1)), os.ReadFile),
		"no latest read":    readingHandler(dir, readingRecord(t, "trad-ira", strings.Replace(openEpisode, "2026-03-07T15:21:00Z", "unknown", 1)), os.ReadFile),
		"no attempts given": readingHandler(dir, readingRecord(t, "trad-ira", strings.Replace(openEpisode, `"attempts": 4, `, "", 1)), os.ReadFile),
	} {
		t.Run(name, func(t *testing.T) {
			wantReading(t, h, unknownLine)
			page := get(h, http.MethodGet, "/").Body.String()
			if strings.Contains(page, "since 2026-03-07") {
				t.Error("a record that cannot be trusted gave a time")
			}
			if strings.Contains(page, "json:") || strings.Contains(page, "Go struct") {
				t.Error("the page shows the decoder's own text")
			}
			if strings.Contains(page, "pending.json") {
				t.Error("the page names the server's path")
			}
		})
	}
}

// The dashboard does not ask systemd whether the adapter runs. With it
// stopped, an episode left open or a record it cannot trust is still shown,
// and on an account whose engine cannot be shown too; a folder with no
// record adds nothing to that card.
func TestAStoppedAdaptersRecordIsStillShownOnACardWithNoRun(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "roth-ira")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for raw, want := range map[string]string{openEpisode: waitingLine, "{part": unknownLine} {
		wantReading(t, readingHandler(dir, readingRecord(t, "roth-ira", raw), os.ReadFile), want)
	}
	h := readingHandler(dir, readingRecord(t, "roth-ira", ""), os.ReadFile)
	if page := get(h, http.MethodGet, "/").Body.String(); !strings.Contains(page, "no run yet") || strings.Contains(page, unknownLine) {
		t.Error("an account never started must say only that it has no run yet")
	}
	var cards []map[string]any
	if err := json.Unmarshal(get(h, http.MethodGet, "/api/summary.json").Body.Bytes(), &cards); err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 || len(cards[0]) != 2 {
		t.Errorf("a message card is its name and message alone: %v", cards)
	}
}

// Each adapter's record shows on its own account's card and no other, for an
// engine folder and for a fixed journal.
func TestEachRecordShowsOnlyOnItsOwnAccountsCard(t *testing.T) {
	root := t.TempDir()
	var dirs []string
	for _, a := range []string{"trad-ira", "roth-ira"} {
		dir := filepath.Join(root, "engines", a)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	boost := filepath.Join(root, "engines", "boost")
	if err := os.MkdirAll(boost, 0o700); err != nil {
		t.Fatal(err)
	}
	journal := writeJournal(t, boost)
	for _, open := range []string{"boost", "trad-ira", "roth-ira"} {
		raw := map[string]string{open: openEpisode}
		h := newHandlerWith(source{journals: []string{journal}, dirs: dirs, readings: map[string]string{
			journal: readingRecord(t, "boost", raw["boost"]),
			dirs[0]: readingRecord(t, "trad-ira", raw["trad-ira"]),
			dirs[1]: readingRecord(t, "roth-ira", raw["roth-ira"]),
		}}, "SPY", os.ReadFile)
		var cards []struct{ AdapterReading string }
		if err := json.Unmarshal(get(h, http.MethodGet, "/api/summary.json").Body.Bytes(), &cards); err != nil {
			t.Fatal(err)
		}
		if len(cards) != 3 {
			t.Fatalf("%d cards, want 3", len(cards))
		}
		for i, a := range []string{"boost", "trad-ira", "roth-ira"} {
			want := ""
			if a == open {
				want = waitingLine
			}
			if cards[i].AdapterReading != want {
				t.Errorf("episode open on %s: %s's card says %q, want %q", open, a, cards[i].AdapterReading, want)
			}
		}
	}
}

// A record in another account's adapter folder is never read for this one,
// as a ledger from another folder is not (report.LoadCashLedgerFor), open
// episode or none.
func TestARecordOfAnotherAccountIsNotShownOnTheCard(t *testing.T) {
	ira, _ := iraDirWithSkips(t, "")
	boost := filepath.Join(t.TempDir(), "boost")
	if err := os.Mkdir(boost, 0o700); err != nil {
		t.Fatal(err)
	}
	journal := writeJournal(t, boost)
	for _, raw := range []string{openEpisode, ""} {
		record := readingRecord(t, "roth-ira", raw)
		for instance, src := range map[string]source{
			"trad-ira": {dirs: []string{ira}, readings: map[string]string{ira: record}},
			"boost":    {journals: []string{journal}, readings: map[string]string{journal: record}},
		} {
			h := newHandlerWith(src, "SPY", os.ReadFile)
			wantReading(t, h, unknownLine+" (the incomplete-read record belongs to roth-ira, not "+instance+")")
			page := get(h, http.MethodGet, "/").Body.String()
			if strings.Contains(page, "complete IBKR reading") || strings.Contains(page, "pending.json") {
				t.Errorf("%s: the page shows another account's episode, or a path", instance)
			}
		}
	}
}

func TestIncompleteReadFlagPlacesEachRecordWithItsAccount(t *testing.T) {
	one, two := "/engines/a", "/engines/b"
	got, err := readingsOf([]string{two + "=/adapters/b/record"}, nil, []string{one, two})
	if err != nil || len(got) != 1 || got[two] != "/adapters/b/record" {
		t.Fatalf("named path: %v, %v", got, err)
	}
	if _, err := readingsOf([]string{"/x"}, nil, []string{one, two}); err == nil || !strings.Contains(err.Error(), "-incomplete-read") {
		t.Errorf("an unplaceable path was accepted, or the error names the wrong flag: %v", err)
	}
}

// The unit names every account's record, where its adapter's -pending puts
// it, and reads it with no access beyond what it had: the adapters' folders
// belong to ti-trader, the dashboard's user, under its ReadOnlyPaths.
func TestTheServiceFileReadsEveryAdaptersIncompleteReadRecord(t *testing.T) {
	_, execStart := serviceSettings(t, dashboardUnitPath)
	words := strings.Fields(execStart)
	var records []string
	for i, w := range words {
		if w == "-incomplete-read" && i+1 < len(words) {
			records = append(records, words[i+1])
		}
	}
	for _, a := range []string{"boost", "trad-ira", "roth-ira"} {
		want := "/var/lib/trend-investing/engines/" + a + "=/var/lib/trend-investing/adapters/" + a + "/pending.json.incomplete-read"
		if !slices.Contains(records, want) {
			t.Errorf("-incomplete-read does not name %s", want)
		}
	}
	raw, err := os.ReadFile(dashboardUnitPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\nUser=ti-trader\n", "\nProtectSystem=strict\n", "\nReadOnlyPaths=/var/lib/trend-investing\n"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the unit lacks %q", strings.TrimSpace(want))
		}
	}
	if strings.Contains(string(raw), "\nReadWritePaths=") {
		t.Error("the dashboard's unit may write")
	}
}
