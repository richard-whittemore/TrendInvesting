package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A lost delivery key must not turn a GitHub reminder into a first delivery.
// Keep the count, set the tracker aside and still page the halt (ADR 0019,
// "Alerting" and alerts-and-dashboard.md, "The delivery rules").
func TestRepeatCountWithoutKeyWithholdsNoPage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "boost.reporter.json")
	entries := haltedEntries(t)
	halt := alertKey(t, entries, report.KindHalted)
	key := channelKey(issuesChannel, halt)
	entry := fmt.Sprintf("%q:17", key)
	writeFileT(t, path, `{"keys":[],"repeats":{`+entry+`}}`)
	settings := issuesEnv("https://github.test")
	settings["TI_NTFY_TOPIC"], settings["TI_NTFY_SERVER"] = "t", "https://"+ntfyHost
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "github.test" {
			t.Error("the reporter contacted the tracker despite the missing key")
			return nil, errors.New("unexpected tracker request")
		}
		return r.RoundTrip(req)
	})}
	args := []string{"-journal", writeRun(t, dir, entries), "-state", path, "-channel", "ntfy," + issuesChannel}
	err := run(args, env(settings), func() time.Time { return t0 }, io.Discard, client)
	if err == nil || !strings.Contains(err.Error(), "refused, kept and not used") ||
		!strings.Contains(err.Error(), "repeat count without a matching delivery key") ||
		!strings.Contains(err.Error(), "the "+issuesChannel+" channel is set aside") || strings.Contains(err.Error(), halt) {
		t.Errorf("want the refusal and tracker set aside without printing the key, got %v", err)
	}
	if count(r.to(ntfyHost), "engine halted") != 1 {
		t.Errorf("want the halt on ntfy, got %v", r.to(ntfyHost))
	}
	if saved := readBytes(t, path); !bytes.Contains(saved, []byte(entry)) {
		t.Fatalf("refused entry changed in %s", saved)
	}
	st, err := loadFiringState(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, used := st.repeats[key]; used || st.refused[key] != 17 || st.seen[key] || !st.seen[channelKey("ntfy", halt)] {
		t.Errorf("want only the ntfy delivery and the GitHub count kept apart, got %+v", st)
	}

	// The same incident stays open if another count is also out of range.
	setStateCount(t, path, unclosedKey(halt, 1), -1)
	err = run(args, env(settings), func() time.Time { return t0.Add(time.Minute) }, io.Discard, client)
	if !errors.Is(err, errCountOutOfRange) || !strings.Contains(err.Error(), "repeat count without a matching delivery key") {
		t.Errorf("want both reasons for refusal, got %v", err)
	}
	if got := count(r.to(ntfyHost), "cannot deliver to "+issuesChannel); got != 1 {
		t.Errorf("got %d tracker warnings, want one for the continuing incident", got)
	}
}

func TestRepeatCountWithoutKeyNeedsAnExactMatch(t *testing.T) {
	for _, key := range []string{"ntfy|old", "ntfy|close-tries:old", "github-issues|old"} {
		t.Run(key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "unit-failures.json")
			raw := fmt.Sprintf(`{"keys":["ntfy|Old","pushover|old"],"repeats":{%q:0}}`, key)
			writeFileT(t, path, raw)
			_, _, _, _, err := loadState(path)
			if err == nil || !strings.Contains(err.Error(), "the state file is unreadable") ||
				!strings.Contains(err.Error(), "repeat count without a matching delivery key") || strings.Contains(err.Error(), key) {
				t.Errorf("want the missing delivery refused without printing the key, got %v", err)
			}
			if saved := readBytes(t, path); string(saved) != raw {
				t.Errorf("state changed to %s", saved)
			}
		})
	}
}

func TestRepeatCountBookkeepingWithoutKeyLoads(t *testing.T) {
	alert := report.HistoryUnavailableKeyPrefix("joint") + "7"
	unit := report.UnitFailedKey("ti-engine@boost.service", "run")
	for _, key := range []string{
		closeTriesKey(alert), unclosedKey(alert, 1), closedCursorKey(unclosedKey(alert, 1)),
		runsKey(unit), recoveredKey(unit), remindedKey(issuesChannel, unit),
	} {
		t.Run(key, func(t *testing.T) {
			raw := fmt.Sprintf(`{"keys":[],"repeats":{%q:1}}`, key)
			seen, _, counts, _, err := stateFromRaw("state", []byte(raw))
			if err != nil || len(seen) != 0 || counts[key] != 1 {
				t.Errorf("standalone bookkeeping: keys %v, counts %v, error %v", seen, counts, err)
			}
		})
	}
}

func TestRepeatCountWithKeyLoadsWithoutSendTime(t *testing.T) {
	const key = "github-issues|old|alert"
	raw := fmt.Sprintf(`{"keys":[%q],"repeats":{%q:2}}`, key, key)
	seen, _, counts, _, err := stateFromRaw("state", []byte(raw))
	if err != nil || !seen[key] || counts[key] != 2 {
		t.Errorf("matching delivery: keys %v, counts %v, error %v", seen, counts, err)
	}
}
