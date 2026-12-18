package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/cmd/internal/alertalias"
	"github.com/richard-whittemore/TrendInvesting/cmd/internal/aliastest"
	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// keyIn returns the alert key a repeating alert's text ends with, the key
// the owner copies into `operator acknowledge`.
func keyIn(t *testing.T, message string) string {
	t.Helper()
	const marker = "acknowledge with alert key: "
	i := strings.Index(message, marker)
	if i < 0 {
		t.Fatalf("the alert states no key to acknowledge:\n%s", message)
	}
	return strings.TrimSpace(message[i+len(marker):])
}

// TestAnAcknowledgementTheOperatorToolRecordsStopsTheRepeats: a Halted
// engine's alert repeats on both channels at the repeat interval until the
// owner acknowledges it. The owner copies its alias from the alert into
// `operator acknowledge`, which records the local key in the engine's inbox. The journal
// gets that record as the engine's inbox delivers it, read back by
// operator.Decode and enveloped by Record.Envelope, the functions
// cmd/engine applies (that the engine delivers and journals it is
// cmd/engine's TestAnAlertAcknowledgementIsDeliveredAndJournalled); from then on neither channel repeats the alert (ADR 0019, amended
// 2026-09-24, "Alerting": "repeats at a fixed interval until the owner
// acknowledges it. Acknowledgement is recorded").
func TestAnAcknowledgementTheOperatorToolRecordsStopsTheRepeats(t *testing.T) {
	if testing.Short() {
		t.Skip("builds cmd/operator; skipped in -short")
	}
	tool := filepath.Join(t.TempDir(), "operator")
	if out, err := exec.Command("go", "build", "-o", tool, "../operator").CombinedOutput(); err != nil {
		t.Fatalf("build the operator tool: %v\n%s", err, out)
	}

	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	dir := t.TempDir()
	entries := haltedEntries(t)
	logPath := filepath.Join(dir, "joint.log")
	// The engine's durable log, which it appends the delivered record to.
	write := func() {
		t.Helper()
		writeEntriesLog(t, logPath, entries)
		if err := os.Chtimes(logPath, t0, t0); err != nil {
			t.Fatal(err)
		}
	}
	write()
	args := []string{"-journal", logPath, "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents", "-repeat-interval", "30m"}
	runAt := func(after time.Duration) {
		t.Helper()
		if err := run(args, twoChannels(), func() time.Time { return t0.Add(after) }, &bytes.Buffer{}, client); err != nil {
			t.Fatal(err)
		}
	}
	halts := func(host string) int { return count(r.to(host), "engine halted") }

	runAt(time.Hour)
	runAt(time.Hour + 31*time.Minute)
	for _, host := range []string{"ntfy.private.test", "incidents.test"} {
		if got := halts(host); got != 2 {
			t.Fatalf("%s: the halt and one repeat before the acknowledgement, got %d:\n%s", host, got, strings.Join(r.to(host), "\n---\n"))
		}
	}
	var halt string
	for _, m := range r.to("ntfy.private.test") {
		if strings.Contains(m, "engine halted") {
			halt = m
		}
	}
	key := keyIn(t, halt)

	inbox := t.TempDir()
	acknowledge := exec.Command(tool, "acknowledge", "-state", filepath.Join(dir, "s.json"), "-inbox", inbox, "-account", "joint", "-alert", key, "-by", "owner",
		"-detail", "seen; reconciling at IBKR", "-at", t0.Add(time.Hour+40*time.Minute).Format(time.RFC3339))
	if out, err := acknowledge.CombinedOutput(); err != nil || !strings.Contains(string(out), "recorded operator.alert.acknowledged:joint:") {
		t.Fatalf("operator acknowledge: %v\n%s", err, out)
	}
	files, err := os.ReadDir(inbox)
	if err != nil || len(files) != 1 {
		t.Fatalf("the inbox holds %v (%v), want the one record", files, err)
	}
	raw, err := os.ReadFile(filepath.Join(inbox, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	record, err := operator.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	var ack event.AlertAcknowledgedPayload
	if err := json.Unmarshal(record.Payload, &ack); err != nil || ack.AlertKey != alertKey(t, entries, report.KindHalted) || ack.AlertKey == key {
		t.Fatalf("the journal must receive the original key for the phone alias: %+v, %v", ack, err)
	}
	entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: record.Envelope(6, "v", "h")})
	write()

	runAt(2*time.Hour + 2*time.Minute)
	runAt(3 * time.Hour)
	for _, host := range []string{"ntfy.private.test", "incidents.test"} {
		if got := halts(host); got != 2 {
			t.Errorf("%s: an acknowledged alert is never repeated, got %d halts:\n%s", host, got, strings.Join(r.to(host), "\n---\n"))
		}
	}
}

// TestJournalledAliasCannotStopRepeats keeps mutable phone aliases
// out of journal evidence (ADR 0019, "Alerting").
func TestJournalledAliasCannotStopRepeats(t *testing.T) {
	dir := t.TempDir()
	entries := haltedEntries(t)
	local := alertKey(t, entries, report.KindHalted)
	state := filepath.Join(dir, "s.json")
	binding := alertalias.Bind(local, [16]byte{1})
	alias := binding.Alias()
	aliastest.Write(t, state+".aliases.json", `{"`+local+`":"`+string(binding)+`"}`)
	r := &relay{sent: map[string][]string{}}
	fire := func(after time.Duration) {
		t.Helper()
		args := []string{"-journal", writeRun(t, dir, entries), "-state", state, "-channel", "ntfy"}
		if err := run(args, twoChannels(), func() time.Time { return t0.Add(after) }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
	}
	fire(time.Hour)
	for i, account := range []string{"other", "joint"} {
		at := t0.Add(time.Duration(i+2) * time.Hour)
		p := event.AlertAcknowledgedPayload{AccountID: account, AlertKey: alias, AcknowledgedBy: "owner", AcknowledgedAt: at}
		entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, uint64(6+i), event.AlertAcknowledgedEventType, event.AlertAcknowledgedSchemaVersion, "ack-"+account, t0, p)})
		fire(at.Sub(t0))
		if n := count(r.to(ntfyHost), "engine halted"); n != i+2 {
			t.Errorf("after alias for %s got %d halt pages, want %d", account, n, i+2)
		}
	}
}

// TestSwappedAliasesCannotRedirectAcknowledgement exercises the inbox boundary
// with two real phone aliases for the same account (ADR 0026).
func TestSwappedAliasesCannotRedirectAcknowledgement(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "s")
	tool := filepath.Join(dir, "operator")
	if out, err := exec.Command("go", "build", "-o", tool, "../operator").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	const a, b = "halt:A@joint", "halt:B@joint"
	n := notificationSettings{state: state}
	x, y := n.alias(a), n.alias(b)
	if x == y || x == report.Redacted || y == report.Redacted {
		t.Fatal("missing aliases")
	}
	path := state + ".aliases.json"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var bindings map[string]json.RawMessage
	if err := json.Unmarshal(raw, &bindings); err != nil {
		t.Fatal(err)
	}
	bindings[a], bindings[b] = bindings[b], bindings[a]
	swapped, err := json.Marshal(bindings)
	if err != nil {
		t.Fatal(err)
	}
	aliastest.Write(t, path, string(swapped))
	inbox := t.TempDir()
	out, err := exec.Command(tool, "acknowledge", "-state", state, "-inbox", inbox, "-account", "joint", "-alert", x, "-by", "owner").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "binding") {
		t.Errorf("swapped aliases: %v: %s", err, out)
	}
	if files, err := os.ReadDir(inbox); err != nil || len(files) != 0 {
		t.Fatalf("inbox: %v, %v", files, err)
	}
}
