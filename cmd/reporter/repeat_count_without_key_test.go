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

// The keyless-count rule is the account file's only: the shared unit-failure
// record is read by every unit's failure path, and refusing it whole would
// stop the backup pages of units no account firing samples (ADR 0019,
// "Alerting": a page is never withheld; alerts-and-dashboard.md, "The
// delivery rules").
func TestUnitRecordLoadsARepeatCountWithoutKey(t *testing.T) {
	for _, key := range []string{"ntfy|old", "github-issues|old"} {
		t.Run(key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "unit-failures.json")
			raw := fmt.Sprintf(`{"keys":["ntfy|Old","pushover|old"],"repeats":{%q:0}}`, key)
			writeFileT(t, path, raw)
			_, _, counts, _, err := loadState(path)
			if err != nil {
				t.Fatalf("want the unit record read, got %v", err)
			}
			if n, ok := counts[key]; !ok || n != 0 {
				t.Errorf("want the count kept as read, got %v", counts)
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

// A phone delivery under a keyless count is recorded like any other: its
// key and send time are saved, and the refused count is kept beside it as
// read, so no delivery evidence is dropped and the alert is not sent again at
// the next firing. The firing that found the count fails (ADR 0019,
// "Alerting": a page is never withheld; alerts-and-dashboard.md, "The
// delivery rules").
func TestPhoneDeliveryUnderAKeylessCountIsRecorded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "boost.reporter.json")
	entries := haltedEntries(t)
	halt := alertKey(t, entries, report.KindHalted)
	keys := []string{channelKey("ntfy", halt), channelKey("pushover", halt)}
	entries17 := []string{fmt.Sprintf("%q:17", keys[0]), fmt.Sprintf("%q:17", keys[1])}
	writeFileT(t, path, `{"keys":[],"repeats":{`+entries17[0]+`,`+entries17[1]+`}}`)
	settings := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://" + ntfyHost,
		"TI_PUSHOVER_APP_TOKEN": "synthetic", "TI_PUSHOVER_USER_KEY": "synthetic"}
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	args := []string{"-journal", writeRun(t, dir, entries), "-state", path, "-channel", "ntfy,pushover"}
	if err := run(args, env(settings), func() time.Time { return t0 }, io.Discard, client); !errors.Is(err, errCountWithoutKey) {
		t.Fatalf("want the keyless counts refused, got %v", err)
	}
	saved := readBytes(t, path)
	for _, e := range entries17 {
		if !bytes.Contains(saved, []byte(e)) {
			t.Errorf("refused entry %s changed in %s", e, saved)
		}
	}
	st, err := loadFiringState(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if !st.seen[key] || st.sent[key].IsZero() {
			t.Errorf("want the delivery of %s recorded, got %+v", key, st)
		}
	}
	_ = run(args, env(settings), func() time.Time { return t0.Add(time.Minute) }, io.Discard, client)
	if got := count(r.to(ntfyHost), "engine halted"); got != 1 {
		t.Errorf("%d halt pages on ntfy, want the recorded one only", got)
	}
	if got := count(pushoverMessages(t, r), "engine halted"); got != 1 {
		t.Errorf("%d halt pages on Pushover, want the recorded one only", got)
	}
}

// The phone gets no body, so its instruction for a records set-aside must
// not send the owner to the secrets, nor rest on the cause in the alert's
// key, which keeps the legacy out-of-range wording for a stable incident
// identity across both refusal causes: a page for a missing key alone
// says the same, and the incident is still paged once across both causes
// (alerts-and-dashboard.md, "Pushover details" and "The delivery rules").
func TestRecordsSetAsidePhoneCopyNamesNoSecretsFix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "boost.reporter.json")
	entries := haltedEntries(t)
	halt := alertKey(t, entries, report.KindHalted)
	writeFileT(t, path, fmt.Sprintf(`{"keys":[],"repeats":{%q:17}}`, channelKey(issuesChannel, halt)))
	settings := issuesEnv("https://github.test")
	settings["TI_PUSHOVER_APP_TOKEN"], settings["TI_PUSHOVER_USER_KEY"] = "synthetic", "synthetic"
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	args := []string{"-journal", writeRun(t, dir, entries), "-state", path, "-channel", "pushover," + issuesChannel}
	if err := run(args, env(settings), func() time.Time { return t0 }, io.Discard, client); !errors.Is(err, errCountWithoutKey) {
		t.Fatalf("want the keyless count refused, got %v", err)
	}
	var aside []string
	for _, m := range pushoverMessages(t, r) {
		if strings.Contains(m, "cannot deliver to "+issuesChannel) {
			aside = append(aside, m)
		}
	}
	if len(aside) != 1 || strings.Contains(aside[0], "secrets.env") || !strings.Contains(aside[0], "The secrets are not at fault") ||
		!strings.Contains(aside[0], "journalctl -u ti-reporter@<instance> gives the cause") {
		t.Fatalf("want one records set-aside page with the records instruction, got %q", aside)
	}
	setStateCount(t, path, unclosedKey(halt, 1), -1)
	if err := run(args, env(settings), func() time.Time { return t0.Add(time.Minute) }, io.Discard, client); !errors.Is(err, errCountOutOfRange) {
		t.Fatalf("want the out-of-range count refused too, got %v", err)
	}
	if got := count(pushoverMessages(t, r), "cannot deliver to "+issuesChannel); got != 1 {
		t.Errorf("got %d records set-aside pages on Pushover, want one for the continuing incident", got)
	}
}
