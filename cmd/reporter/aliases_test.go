package main

import (
	"bytes"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/cmd/internal/alertalias"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

func TestAliasValidationPreservesEvidence(t *testing.T) {
	const x = "ack:00000000000000000000000000000001"
	const y = "ack:00000000000000000000000000000002"
	for _, member := range []string{"A@joint", "A\\u0040joint", "\\ud800", "\xff", "bad\\nkey"} {
		state := filepath.Join(t.TempDir(), "state")
		path := alertalias.Path(state)
		raw := `{"A@joint":"` + x + `","` + member + `":"` + y + `"}`
		if err := os.WriteFile(path, []byte(raw), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := storedAlias(state, "B@joint", strings.NewReader(strings.Repeat("a", 16))); err == nil {
			t.Errorf("accepted corrupt member %q", member)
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
				if err := os.WriteFile(path, []byte("{}"+strings.Repeat(" ", 4<<20)), 0o640); err != nil {
					t.Fatal(err)
				}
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

func TestFiringPrunesOnlyUndeliveredAliases(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	const stale = "lost@joint"
	const keep = "incident:part|two@joint"
	for i, key := range []string{stale, keep} {
		if _, err := storedAlias(state, key, bytes.NewReader(bytes.Repeat([]byte{byte(i)}, 16))); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveState(state, map[string]bool{channelKey("ntfy", keep): true}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	r := &relay{sent: map[string][]string{}}
	args := []string{"-journal", writeJournal(t, dir), "-state", state, "-channel", "ntfy"}
	if err := run(args, twoChannels(), func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	got, err := alertalias.Load(state)
	if err != nil || got[stale] != "" || got[keep] == "" || got[alertKey(t, haltedEntries(t), report.KindHalted)] == "" {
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
	if err != nil || len(got) != 1 || got[local] != alias {
		t.Fatalf("lost published binding: %v", err)
	}
}
