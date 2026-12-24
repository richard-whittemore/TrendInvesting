package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

func writeEntries(t *testing.T, path string, entries []journal.Entry) {
	t.Helper()
	var buf bytes.Buffer
	if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), t0), entries); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A journal that does not load, or a decision in it that does not decode,
// must not silence the one path that reaches a person: the failure is itself
// an urgent alert, the heartbeat is still checked, and then the error is
// returned (ADR 0019, "Alerting").
func TestAJournalTheReporterCannotReadStillAlertsAndChecksTheHeartbeat(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	modified := time.Date(2026, time.October, 12, 18, 0, 0, 0, newYork)
	now := func() time.Time { return time.Date(2026, time.October, 14, 16, 30, 0, 0, newYork) }
	for name, c := range map[string]struct {
		write   func(t *testing.T, path string)
		extra   []string
		account string
		want    string
	}{
		"garbage, named by the account flag": {
			write: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			extra: []string{"-account", "ira"}, account: "ira", want: "report:",
		},
		"garbage, named by the file": {
			write: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			account: "joint.journal", want: "report:",
		},
		"a decision at an unknown schema version": {
			write: func(t *testing.T, path string) {
				entries := haltedEntries(t)
				entries[3].Envelope.SchemaVersion = 99
				writeEntries(t, path, entries)
			},
			account: "joint", want: "schema version 99",
		},
		"an acknowledgement at an unknown schema version": {
			write: func(t *testing.T, path string) {
				ack := event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: "k", AcknowledgedBy: "owner", AcknowledgedAt: t0}
				entries := append(haltedEntries(t), journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.AlertAcknowledgedEventType, 99, "ack", t0, ack)})
				writeEntries(t, path, entries)
			},
			account: "joint", want: "schema version 99",
		},
		// Every key is required (event.DecodeRecordedOperatorRunApproved).
		"an approval with a key left out": {
			write: func(t *testing.T, path string) {
				approval := map[string]any{
					"account_id": "joint", "previous_log": "run-0.log", "previous_log_final_hash": "sha256:" + strings.Repeat("0", 64),
					"incident_id": "", "approved_by": "owner", "approved_at": t0, "boost": map[string]any{"latched": false}, "starting_book": nil,
				}
				entries := append(haltedEntries(t), journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", t0, approval)})
				writeEntries(t, path, entries)
			},
			account: "joint", want: "incident_in_force",
		},
		"an order plan at an unknown schema version": {
			write: func(t *testing.T, path string) {
				plan := event.OrderPlannedPayload{AccountID: "joint", ClientOrderID: "sale-1", InstrumentID: "SPY"}
				entries := append(haltedEntries(t), journal.Entry{Kind: journal.KindDecision, Envelope: envelope(t, 6, event.OrderPlannedEventType, 99, "plan-sale-1", t0, plan)})
				writeEntries(t, path, entries)
			},
			account: "joint", want: `"plan-sale-1" is at schema version 99`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "joint.journal")
			c.write(t, path)
			if err := os.Chtimes(path, modified, modified); err != nil {
				t.Fatal(err)
			}
			r := &relay{sent: map[string][]string{}}
			args := append([]string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "incidents", "-summary"}, c.extra...)
			environment := env(map[string]string{"TEST_INCIDENTS_KEY": "k", "TEST_INCIDENTS_URL": "https://incidents.test"})
			err := run(args, environment, now, &bytes.Buffer{}, &http.Client{Transport: r})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("the failure must still be returned, got %v", err)
			}
			sent := r.to("incidents.test")
			all := strings.Join(sent, "\n")
			for _, want := range []string{"The heartbeat is still checked", c.account + ": the reporter cannot read the journal", c.account + ": no engine heartbeat", `"severity":"critical"`} {
				if !strings.Contains(all, want) {
					t.Errorf("%q was not delivered:\n%s", want, all)
				}
			}
			if err := run(args, environment, now, &bytes.Buffer{}, &http.Client{Transport: r}); err == nil {
				t.Fatal("the failure must be returned on every run")
			}
			if again := r.to("incidents.test"); len(again) != len(sent) {
				t.Fatalf("one failure must be sent once, not every run: %d then %d", len(sent), len(again))
			}
		})
	}
}

// A journal path that does not exist is a journal the reporter cannot read:
// the refusal is delivered once, there is no modification time so the
// heartbeat is skipped, and the error is returned.
func TestAMissingJournalPathIsAlertedOnceWithoutAHeartbeatCheck(t *testing.T) {
	dir := t.TempDir()
	r := &relay{sent: map[string][]string{}}
	args := []string{"-journal", filepath.Join(dir, "missing.journal"), "-state", filepath.Join(dir, "s.json"), "-channel", "incidents", "-summary"}
	environment := env(map[string]string{"TEST_INCIDENTS_KEY": "k", "TEST_INCIDENTS_URL": "https://incidents.test"})
	now := func() time.Time { return t0.Add(time.Hour) }
	client := &http.Client{Transport: r}
	if err := run(args, environment, now, &bytes.Buffer{}, client); err == nil || !strings.Contains(err.Error(), "read journal") {
		t.Fatalf("the failure must be returned, got %v", err)
	}
	all := strings.Join(r.to("incidents.test"), "\n")
	if !strings.Contains(all, "missing.journal: the reporter cannot read the journal") || strings.Contains(all, "no engine heartbeat") || strings.Contains(all, "The heartbeat is still checked") || !strings.Contains(all, "The heartbeat is NOT checked: the journal file has no modification time") {
		t.Fatalf("want the refusal alert and no heartbeat alert:\n%s", all)
	}
	if !strings.Contains(all, `"dedup_key":"journal-refused:missing.journal:`) || strings.Contains(all, dir) {
		t.Fatalf("want a refusal alert and incident key without the host directory:\n%s", all)
	}
	sent := count(r.to("incidents.test"), "cannot read the journal")
	if err := run(args, environment, now, &bytes.Buffer{}, client); err == nil {
		t.Fatal("the failure must be returned on every run")
	}
	if again := count(r.to("incidents.test"), "cannot read the journal"); again != sent || sent != 1 {
		t.Fatalf("the refusal must be delivered once: %d then %d", sent, again)
	}
}

func TestEachMissingRunLogAlertsOnceForTheSameAccount(t *testing.T) {
	dir := t.TempDir()
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	environment := env(map[string]string{"TEST_INCIDENTS_KEY": "k", "TEST_INCIDENTS_URL": "https://incidents.test"})
	now := func() time.Time { return t0.Add(time.Hour) }
	names := []string{"run-1.log", "run-2.log"}
	for _, name := range names {
		args := []string{"-account", "boost", "-journal", filepath.Join(dir, name), "-state", filepath.Join(dir, "s.json"), "-channel", "incidents"}
		for range 2 {
			if err := run(args, environment, now, &bytes.Buffer{}, client); err == nil {
				t.Fatalf("missing %s was accepted", name)
			}
		}
	}
	sent := r.to("incidents.test")
	if len(sent) != len(names) {
		t.Fatalf("want one incident per missing log, got %v", sent)
	}
	for i, name := range names {
		key := `"dedup_key":"journal-refused:boost:reporter: read journal ` + name + ":"
		if !strings.Contains(sent[i], key) || !strings.Contains(sent[i], `"severity":"critical"`) || strings.Contains(sent[i], dir) {
			t.Errorf("want a refusal for %s without the host directory, got %s", name, sent[i])
		}
	}
}

// A heartbeat check the calendar cannot answer is never a silent failure on a
// timer run: it is an urgent alert, once per distinct failure, and the error
// is still returned.
func TestAHeartbeatTheCalendarCannotAnswerIsAnUrgentAlertOnce(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ modified, now time.Time }{
		"the journal was last changed before the calendar begins": {time.Date(2020, time.March, 2, 12, 0, 0, 0, newYork), time.Date(2026, time.October, 14, 16, 30, 0, 0, newYork)},
		"now is after the calendar ends":                          {time.Date(2026, time.October, 12, 18, 0, 0, 0, newYork), time.Date(2035, time.January, 5, 16, 30, 0, 0, newYork)},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeJournal(t, dir)
			if err := os.Chtimes(path, c.modified, c.modified); err != nil {
				t.Fatal(err)
			}
			r := &relay{sent: map[string][]string{}}
			args := []string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "incidents"}
			environment := env(map[string]string{"TEST_INCIDENTS_KEY": "k", "TEST_INCIDENTS_URL": "https://incidents.test"})
			client := &http.Client{Transport: r}
			if err := run(args, environment, func() time.Time { return c.now }, &bytes.Buffer{}, client); err == nil {
				t.Fatal("the failure must be returned")
			}
			all := strings.Join(r.to("incidents.test"), "\n")
			if !strings.Contains(all, "The reporter cannot check the heartbeat:") || !strings.Contains(all, `"severity":"critical"`) {
				t.Fatalf("an urgent alert was not delivered:\n%s", all)
			}
			sent := len(r.to("incidents.test"))
			if err := run(args, environment, func() time.Time { return c.now }, &bytes.Buffer{}, client); err == nil {
				t.Fatal("the failure must be returned on every run")
			}
			if again := len(r.to("incidents.test")); again != sent {
				t.Fatalf("one failure must be sent once: %d then %d", sent, again)
			}
		})
	}
}

// An unreadable journal whose heartbeat check also fails must say so: the
// person paged has to know liveness is unmonitored, not be told it is checked.
func TestAnUnreadableJournalWhoseHeartbeatCannotBeCheckedSaysLivenessIsUnmonitored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "joint.journal")
	if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, time.March, 2, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	r := &relay{sent: map[string][]string{}}
	args := []string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "incidents"}
	environment := env(map[string]string{"TEST_INCIDENTS_KEY": "k", "TEST_INCIDENTS_URL": "https://incidents.test"})
	now := func() time.Time { return time.Date(2026, time.October, 14, 16, 30, 0, 0, time.UTC) }
	if err := run(args, environment, now, &bytes.Buffer{}, &http.Client{Transport: r}); err == nil {
		t.Fatal("the failure must be returned")
	}
	all := strings.Join(r.to("incidents.test"), "\n")
	if !strings.Contains(all, "The heartbeat is NOT checked:") || strings.Contains(all, "The heartbeat is still checked") {
		t.Fatalf("the refusal must say the heartbeat is not checked:\n%s", all)
	}
}

// decidedDay is a day whose session has closed, with its decision.
func decidedDay(t *testing.T) []journal.Entry {
	t.Helper()
	entries := haltedEntries(t)[:2] // the configuration and the snapshot
	decided := event.TargetsDecidedPayload{AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: t0, SessionPeriodEnd: t0,
		Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 0.98}},
		Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100}}
	return append(entries,
		journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 3, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session", t0,
			event.SessionClosedPayload{PeriodEnd: t0, InstrumentIDs: []string{"SPY"}})},
		journal.Entry{Kind: journal.KindDecision, Envelope: envelope(t, 4, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets", t0, decided)})
}

func TestTheSummaryWaitsForTheDaysSessionToCloseAndThenCarriesItsDecision(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "joint.journal")
	writeEntries(t, path, haltedEntries(t)[:2])
	args := []string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy", "-summary"}
	now := func() time.Time { return t0.Add(time.Hour) }
	var early bytes.Buffer
	if err := run(args, fakeEnv, now, &early, fakeClient); err != nil {
		t.Fatalf("a day whose session has not closed is not an error, only not yet due: %v", err)
	}
	if strings.Contains(early.String(), "daily summary") {
		t.Fatalf("a summary was sent before the day's session closed:\n%s", early.String())
	}
	writeEntries(t, path, decidedDay(t))
	var late bytes.Buffer
	if err := run(args, fakeEnv, now, &late, fakeClient); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(late.String(), "daily summary, 2024-01-02") || !strings.Contains(late.String(), "SPY 98%") {
		t.Fatalf("the complete summary, with the day's decision, must be delivered:\n%s", late.String())
	}
}

func TestASummaryForADateWhoseSessionHasNotClosedIsRefused(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-summary", "-date", "2024-01-03"}
	err := run(args, fakeEnv, func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, fakeClient)
	if err == nil || !strings.Contains(err.Error(), "no session closed on 2024-01-03") {
		t.Fatalf("err = %v", err)
	}
}
