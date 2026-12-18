package main

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/cmd/internal/alertalias"
	"github.com/richard-whittemore/TrendInvesting/cmd/internal/aliastest"
	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

func TestAliasValidationPreservesEvidence(t *testing.T) {
	first := alertalias.Bind("A@joint", [16]byte{1})
	x, y := string(first), string(alertalias.Bind("A@joint", [16]byte{2}))
	for _, member := range []string{"A@joint", "A\\u0040joint", "\\ud800", "\xff", "bad\\nkey"} {
		state := filepath.Join(t.TempDir(), "state")
		path := alertalias.Path(state)
		raw := `{"A@joint":"` + x + `","` + member + `":"` + y + `"}`
		aliastest.Write(t, path, raw)
		if _, err := storedAlias(state, "B@joint", strings.NewReader(strings.Repeat("a", 16))); err == nil || !strings.Contains(err.Error(), "invalid or duplicate alert key") {
			t.Errorf("corrupt member %q: %v", member, err)
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != raw {
			t.Errorf("damaged file rewritten for %q", member)
		}
	}
}

func TestAliasFaultStillPagesBothChannels(t *testing.T) {
	for _, fault := range []string{"locked", "fifo", "lock fifo", "link", "lock link", "oversize"} {
		t.Run(fault, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			path := alertalias.Path(state)
			switch fault {
			case "locked":
				f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = f.Close() }()
				if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
			case "fifo", "lock fifo":
				if fault == "lock fifo" {
					path += ".lock"
				}
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			case "link", "lock link":
				if fault == "lock link" {
					path += ".lock"
				}
				if err := os.Symlink(state+".missing", path); err != nil {
					t.Fatal(err)
				}
			case "oversize":
				aliastest.Write(t, path, "{}"+strings.Repeat(" ", 4<<20))
			}
			done := make(chan struct{})
			r := &relay{sent: map[string][]string{}}
			var out bytes.Buffer
			args := []string{"-journal", writeJournal(t, filepath.Dir(state)), "-state", state, "-channel", "ntfy,pushover"}
			go func() {
				defer close(done)
				_ = run(args, withPushover, func() time.Time { return t0.Add(time.Hour) }, &out, &http.Client{Transport: r})
			}()
			select {
			case <-time.After(2 * time.Second):
				t.Fatal("alias storage blocked delivery")
			case <-done:
			}
			if !strings.Contains(out.String(), "alert key redacted") {
				t.Error("missing alias fault warning")
			}
			for _, host := range []string{ntfyHost, "api.pushover.net"} {
				body := strings.Join(r.to(host), "\n")
				var err error
				if host != ntfyHost {
					body, err = url.QueryUnescape(body)
				}
				if err != nil || !strings.Contains(body, "engine halted") || !strings.Contains(body, report.Redacted) || strings.Contains(body, "ack:") || strings.Contains(body, "joint") {
					t.Errorf("%s missing redacted page: %s", host, body)
				}
			}
		})
	}
}

func TestDailySummariesDoNotAccumulateAliases(t *testing.T) {
	const account = "DU0000001"
	state := filepath.Join(t.TempDir(), "state")
	n := notificationSettings{account: account, instance: "boost", state: state}
	for day := range 3 {
		a := report.Alert{Key: "summary:" + account + ":" + t0.AddDate(0, 0, day).Format(time.DateOnly), AccountID: account, Kind: kindSummary}
		if got := n.notification(a); got.Key != report.Redacted {
			t.Errorf("summary stored as %s", got.Key)
		}
	}
	if _, err := os.Stat(alertalias.Path(state)); !os.IsNotExist(err) {
		t.Error("daily alias file exists")
	}
}

func TestFiringPrunesHistoricalAliases(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	const stale = "lost@joint"
	const historical = "incident:part|two@joint"
	for i, key := range []string{stale, historical} {
		if _, err := storedAlias(state, key, bytes.NewReader(bytes.Repeat([]byte{byte(i)}, 16))); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveState(state, map[string]bool{channelKey("ntfy", historical): true}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	r := &relay{sent: map[string][]string{}}
	args := []string{"-journal", writeDurableLog(t, dir), "-state", state, "-channel", "ntfy"}
	if err := run(args, twoChannels(), func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	got, err := alertalias.Load(state)
	if err != nil || got[stale] != "" || got[historical] != "" || got[alertKey(t, haltedEntries(t), report.KindHalted)] == "" {
		t.Errorf("after final save: %v, %v", got, err)
	}
}

// TestAliasWriteLimitPreservesPublishedKeys keeps an existing binding
// usable when a new one would overflow (manual "The reporter's memory").
func TestAliasWriteLimitPreservesPublishedKeys(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	const local = "halt@joint"
	alias, err := storedAlias(state, local, strings.NewReader(strings.Repeat("a", 16)))
	if err != nil {
		t.Fatal(err)
	}
	tooLong := strings.Repeat("x", alertalias.MaxBytes) + "@joint"
	if _, err := storedAlias(state, tooLong, strings.NewReader(strings.Repeat("b", 16))); err == nil {
		t.Fatal("oversized replacement succeeded")
	}
	got, err := alertalias.Load(state)
	if err != nil || len(got) != 1 || got[local].Alias() != alias {
		t.Fatalf("lost published binding: %v", err)
	}
}

// TestInterleavedFiringsShareOneSnapshotLock pauses the older firing after
// loading its state while a new halt arrives (manual "The reporter's memory").
func TestInterleavedFiringsShareOneSnapshotLock(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	old := writeRun(t, t.TempDir(), haltedEntries(t)[:3])
	newer := writeJournal(t, t.TempDir())
	r := &relay{sent: map[string][]string{}}
	fire := func(path string) error {
		return run([]string{"-journal", path, "-state", state, "-channel", "ntfy"}, twoChannels(), func() time.Time { return t0.Add(time.Hour) }, io.Discard, &http.Client{Transport: r})
	}
	saved := openJournal
	defer func() { openJournal = saved }()
	attempted := false
	openJournal = func(path string) (io.ReadCloser, error) {
		if path == old {
			attempted = true
			if err := fire(newer); err == nil || !strings.Contains(err.Error(), "firing lock") {
				t.Errorf("overlapping firing: %v", err)
			}
		}
		return saved(path)
	}
	if err := fire(old); err != nil || !attempted {
		t.Fatalf("first firing: %v", err)
	}
	if err := fire(newer); err != nil {
		t.Fatal(err)
	}
	key := alertKey(t, haltedEntries(t), report.KindHalted)
	aliases, err := alertalias.Load(state)
	if err != nil {
		t.Fatal(err)
	}
	pages := r.to(ntfyHost)
	if count(pages, "engine halted") != 1 {
		t.Fatalf("halt delivered more or less than once: %v", pages)
	}
	for _, page := range pages {
		if strings.Contains(page, "engine halted") && keyIn(t, page) != aliases[key].Alias() {
			t.Error("lost published alias")
		}
	}
}

// TestAcknowledgementReclaimsAliasCapacity separates verified incidents
// from delivery deduplication across restarts (ADR 0019, "Alerting").
func TestAcknowledgementReclaimsAliasCapacity(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	entries := haltedEntries(t)
	key := alertKey(t, entries, report.KindHalted)
	fire := func(path string) error {
		return run([]string{"-journal", path, "-state", state, "-channel", "ntfy"}, twoChannels(), func() time.Time { return t0.Add(time.Hour) }, io.Discard, &http.Client{Transport: &relay{sent: map[string][]string{}}})
	}
	path := filepath.Join(dir, "run.log")
	writeEntriesLog(t, path, entries)
	if err := fire(path); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(alertalias.Path(state))
	if err != nil {
		t.Fatal(err)
	}
	if err := fire(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing journal trusted")
	}
	if after, err := os.ReadFile(alertalias.Path(state)); err != nil || !bytes.Equal(before, after) {
		t.Fatal("unverified journal pruned aliases")
	}
	// The next binding needs all the space currently occupied by this one.
	next := strings.Repeat("x", alertalias.MaxBytes-len(before)+len(key)-len("@joint")) + "@joint"
	add := func() error { _, err := storedAlias(state, next, strings.NewReader("0123456789abcdef")); return err }
	if err := add(); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("expected full file: %v", err)
	}
	ack := event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: key, AcknowledgedBy: "owner", AcknowledgedAt: t0.Add(time.Hour)}
	entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.AlertAcknowledgedEventType, event.AlertAcknowledgedSchemaVersion, "ack", t0, ack)})
	writeEntriesLog(t, path, entries)
	if err := fire(path); err != nil {
		t.Fatal(err)
	}
	seen, _, _, _, err := loadState(state)
	if err != nil || !seen[channelKey("ntfy", key)] {
		t.Fatal("lost delivery history")
	}
	if err := add(); err != nil {
		t.Fatalf("capacity still occupied after acknowledgement: %v", err)
	}
}

// TestFiringLockFaultStillPagesWithoutReplacingState preserves urgent
// delivery when storage fails before the snapshot (ADR 0019, "Alerting").
func TestFiringLockFaultStillPagesWithoutReplacingState(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "s")
	if err := os.Mkdir(state+".firing.lock", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveState(state, map[string]bool{"ntfy|older": true}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{sent: map[string][]string{}}
	err = run([]string{"-journal", writeJournal(t, dir), "-state", state, "-channel", "ntfy"}, twoChannels(), func() time.Time { return t0.Add(time.Hour) }, io.Discard, &http.Client{Transport: r})
	if err == nil || !strings.Contains(err.Error(), "firing lock") {
		t.Errorf("lock fault: %v", err)
	}
	if after, err := os.ReadFile(state); err != nil || !bytes.Equal(before, after) {
		t.Error("replaced delivery state without lock")
	}
	if _, err := os.Lstat(alertalias.Path(state)); !os.IsNotExist(err) {
		t.Error("wrote aliases without lock")
	}
	if msg := strings.Join(r.to(ntfyHost), "\n"); !strings.Contains(msg, "engine halted") || !strings.Contains(msg, "alert key: "+report.Redacted) {
		t.Errorf("missing redacted warning: %s", msg)
	}
}

func TestRecoveredPhoneSkipsAcknowledgedHalt(t *testing.T) {
	for _, host := range []string{ntfyHost, "api.pushover.net"} {
		t.Run(host, func(t *testing.T) {
			dir := t.TempDir()
			path, state := filepath.Join(dir, "run.log"), filepath.Join(dir, "state")
			entries := haltedEntries(t)
			key := alertKey(t, entries, report.KindHalted)
			f := &refusingHost{relay: &relay{sent: map[string][]string{}}, host: host, down: true}
			fire := func() error {
				writeEntriesLog(t, path, entries)
				return run([]string{"-journal", path, "-state", state, "-account", "boost", "-channel", "ntfy,pushover"}, withPushover, func() time.Time { return t0.Add(time.Hour) }, io.Discard, &http.Client{Transport: f})
			}
			if err := fire(); err == nil {
				t.Fatal("missed partial delivery failure")
			}
			aliases, err := alertalias.Load(state)
			if err != nil || aliases[key] == "" {
				t.Fatalf("missing published alias: %v", err)
			}
			ack := event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: key, AcknowledgedBy: "owner", AcknowledgedAt: t0.Add(time.Hour)}
			entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.AlertAcknowledgedEventType, event.AlertAcknowledgedSchemaVersion, "ack", t0, ack)})
			f.down = false
			if err := fire(); err != nil {
				t.Fatal(err)
			}
			msg := strings.Join(f.to(host), "\n")
			if host != ntfyHost {
				msg, err = url.QueryUnescape(msg)
			}
			if err != nil || !strings.Contains(msg, "order refused") || strings.Contains(msg, "engine halted") || strings.Contains(msg, aliases[key].Alias()) {
				t.Errorf("unexpected delivery after recovery: %s, %v", msg, err)
			}
		})
	}
}

func TestResumePreservesPublishedAlias(t *testing.T) {
	for _, scenario := range []string{"starting", "prefix", "grew during read", "archived journal", "unreadable sibling"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			state := filepath.Join(dir, "state")
			entries := haltedEntries(t)
			key := alertKey(t, entries, report.KindHalted)
			fire := func(name string, records []journal.Entry) string {
				path := filepath.Join(dir, name)
				if filepath.Ext(path) == ".journal" {
					writeEntries(t, path, records)
				} else {
					writeEntriesLog(t, path, records)
				}
				if err := run([]string{"-journal", path, "-state", state, "-channel", "ntfy"}, twoChannels(), func() time.Time { return t0.Add(time.Hour) }, io.Discard, &http.Client{Transport: &relay{sent: map[string][]string{}}}); err != nil {
					t.Fatal(err)
				}
				aliases, err := alertalias.Load(state)
				if err != nil {
					t.Fatal(err)
				}
				return aliases[key].Alias()
			}
			first := fire("first.log", entries)
			name, prefix := "resume.log", entries[:2]
			switch scenario {
			case "starting":
				prefix = entries[:1]
			case "archived journal":
				name = "old.journal"
			case "unreadable sibling":
				if err := os.WriteFile(filepath.Join(dir, "broken.log"), []byte("bad"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "grew during read":
				saved := journalReader
				defer func() { journalReader = saved }()
				journalReader = func(path, instance string, now time.Time, within time.Duration, seen map[string]bool) (report.History, []event.Envelope, string, []report.Alert, error) {
					h, e, a, alerts, err := saved(path, instance, now, within, seen)
					ack := event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: key, AcknowledgedBy: "owner", AcknowledgedAt: t0.Add(time.Hour)}
					writeEntriesLog(t, path, append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.AlertAcknowledgedEventType, event.AlertAcknowledgedSchemaVersion, "ack", t0, ack)}))
					return h, e, a, alerts, err
				}
			}
			if first == "" || fire(name, prefix) != first {
				t.Error("lost published alias")
			}
		})
	}
}
