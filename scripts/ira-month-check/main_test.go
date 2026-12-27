package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

const (
	data       = "../../cmd/engine/testdata/"
	monthLog   = data + "shadow-replay/momentum-" + targetweight.MomentumRulesVersion + ".log"
	monthClose = "2025-01-31T21:00:00Z"
)

func TestInstalledMonth(t *testing.T) {
	cfg := monthConfig(t, monthLog)
	log := contents(t, monthLog)
	committed, _, stopped := bytes.Cut(log, []byte(`{"stopped":`))
	if !stopped {
		t.Fatal("fixture lacks a clean stop")
	}
	torn := append(bytes.Clone(committed), `{"record":`...)
	damaged := bytes.Replace(log, []byte(`"send":false`), []byte(`"send":true`), 1)
	changed := bytes.Replace(cfg, []byte(`"max_order_fraction": 0.9`), []byte(`"max_order_fraction": 0.5`), 1)
	paper := bytes.Replace(cfg, []byte("dry-run"), []byte("paper"), 1)
	for _, tc := range []struct {
		name, build, end string
		config, records  []byte
		want             string
	}{
		{"clean month", "test-build", monthClose, cfg, log, ""},
		{"wrong build", "other", monthClose, cfg, log, "installed strategy version differs"},
		{"earlier session", "test-build", "2025-01-30T21:00:00Z", cfg, log, "month-end close"},
		{"wrong hour", "test-build", "2025-01-31T20:00:00Z", cfg, log, "month-end close"},
		{"changed limit", "test-build", monthClose, changed, log, "installed configuration or hash differs"},
		{"paper", "test-build", monthClose, paper, log, "Momentum dry-run configuration"},
		{"uncommitted tail", "test-build", monthClose, cfg, torn, ""},
		{"damaged chain", "test-build", monthClose, cfg, damaged, "invalid durable log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "month.log")
			write(t, path, tc.records)
			checkMonth(t, path, tc.config, tc.build, tc.end, tc.want)
		})
	}
}

// TestMonthIsPairedWithItsOwnConfiguration checks that each log pairs with the
// committed configuration its header names, never with a fixed one
// (ADR 0016, ADR 0026 point 2 "D7-L").
func TestMonthIsPairedWithItsOwnConfiguration(t *testing.T) {
	d7l, d7f := data+"momentum-dry-run.json", data+"momentum-d7f-dry-run.json"
	candidates := []string{d7l, d7f}
	for _, tc := range []struct{ name, config string }{{"D7-L", d7l}, {"D7-F", d7f}} {
		t.Run(tc.name, func(t *testing.T) {
			raw := contents(t, tc.config)
			cfg, err := targetweight.LoadConfiguration(tc.config, raw)
			if err != nil {
				t.Fatal(err)
			}
			hash := event.TargetWeightConfigurationHash(cfg)
			log := fixture(t)
			log.Header.ConfigurationHash = hash
			for i := range log.Entries {
				e := &log.Entries[i].Envelope
				e.ConfigurationHash = hash
				if i == 0 {
					e.ID = "configuration:" + hash
					e.Payload = encode(t, cfg)
				}
			}
			path := filepath.Join(t.TempDir(), "month.log")
			record(t, path, log.Header, log.Entries)
			got, err := configFor(path, candidates)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, raw) {
				t.Fatalf("log recorded under %s was paired with other configuration bytes", tc.name)
			}
			checkMonth(t, path, got, "test-build", monthClose, "")
		})
	}
	t.Run("no fixture matches", func(t *testing.T) {
		log := fixture(t)
		log.Header.ConfigurationHash = "sha256:" + strings.Repeat("0", 64)
		path := filepath.Join(t.TempDir(), "month.log")
		record(t, path, log.Header, log.Entries)
		_, err := configFor(path, candidates)
		if err == nil || !strings.Contains(err.Error(), "header names no committed configuration") {
			t.Fatalf("configFor = %v, want a header-names-no-committed-configuration error", err)
		}
	})
	t.Run("several fixtures match", func(t *testing.T) {
		log := fixture(t)
		log.Header.ConfigurationHash = event.TargetWeightConfigurationHash(mustLoad(t, d7f))
		path := filepath.Join(t.TempDir(), "month.log")
		record(t, path, log.Header, log.Entries)
		copied := filepath.Join(t.TempDir(), "copy-of-d7f.json")
		write(t, copied, contents(t, d7f))
		_, err := configFor(path, []string{d7f, copied})
		if err == nil || !strings.Contains(err.Error(), "several committed configurations") {
			t.Fatalf("configFor = %v, want a several-committed-configurations error", err)
		}
	})
	t.Run("broken fixture is an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "month.log")
		record(t, path, fixture(t).Header, fixture(t).Entries)
		broken := filepath.Join(t.TempDir(), "broken.json")
		write(t, broken, []byte("{not a configuration"))
		_, err := configFor(path, []string{d7f, broken})
		if err == nil || !strings.Contains(err.Error(), broken) || strings.Contains(err.Error(), "names no committed") {
			t.Fatalf("configFor = %v, want the load error naming %s", err, broken)
		}
	})
}

// mustLoad parses a committed configuration fixture.
func mustLoad(t *testing.T, path string) event.TargetWeightConfigurationPayload {
	t.Helper()
	cfg, err := targetweight.LoadConfiguration(path, contents(t, path))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestRecordedEvidence checks the IRA gate beyond replay equality
// (docs/manual/shadow-replay.md, Rehearsing an IRA month).
func TestRecordedEvidence(t *testing.T) {
	const (
		target  = event.TargetsDecidedEventType
		plan    = event.OrderPlannedEventType
		release = event.OrderReleasedEventType
	)
	for _, tc := range []struct {
		name, kind                    string
		change                        map[string]any
		duplicate, brokenRef, refused bool
		want                          string
	}{
		{name: "no following session", kind: event.SessionCalendarEventType, change: map[string]any{"sessions": []string{"2025-01-31"}}, want: "month-end close"},
		{name: "other account", kind: event.AccountSnapshotEventType, change: map[string]any{"account_id": "different"}, want: "different account"},
		{name: "null account", kind: event.AccountSnapshotEventType, change: map[string]any{"account_id": nil}, want: "different account"},
		{name: "withheld month", kind: target, change: map[string]any{"outcome": "withheld"}, want: "withheld decision"},
		{name: "withheld pick", kind: target, change: map[string]any{"withheld_picks": []struct{}{{}}}, want: "withheld decision"},
		{name: "send in another month", kind: release, change: map[string]any{"send": true, "tag": "other"}, want: "release without send=false"},
		{name: "null send", kind: release, change: map[string]any{"send": nil}, want: "release without send=false"},
		{name: "missing plan", kind: release, change: map[string]any{"plan_id": "order-planned:missing"}, want: "earlier plan"},
		{name: "empty client", kind: plan, change: map[string]any{"client_order_id": ""}, want: "order identity"},
		{name: "duplicate decision", kind: target, duplicate: true, want: "duplicate decision"},
		{name: "duplicate plan", kind: plan, duplicate: true, want: "order identity"},
		{name: "broken causation", kind: plan, brokenRef: true, want: "unresolved order reference"},
		{name: "refusal this month", kind: release, refused: true, want: "order refused"},
		{name: "refusal another month", kind: release, refused: true, change: map[string]any{"tag": "other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := fixture(t)
			i := slices.IndexFunc(log.Entries, func(r journal.Entry) bool { return r.Envelope.Type == tc.kind })
			if i < 0 {
				t.Fatalf("fixture lacks %s", tc.kind)
			}
			e := &log.Entries[i].Envelope
			if tc.change != nil {
				var p map[string]json.RawMessage
				if err := json.Unmarshal(e.Payload, &p); err != nil {
					t.Fatal(err)
				}
				for key, value := range tc.change {
					p[key] = encode(t, value)
				}
				e.Payload = encode(t, p)
			}
			if tc.brokenRef {
				e.CausationID = "order-planned:missing"
			}
			if tc.refused {
				e.Type = event.OrderRefusedEventType
				e.ID = strings.Replace(e.ID, "released", "refused", 1)
			}
			if tc.duplicate {
				log.Entries = slices.Insert(log.Entries, i+1, log.Entries[i])
			}
			path := filepath.Join(t.TempDir(), "month.log")
			record(t, path, log.Header, log.Entries)
			checkMonth(t, path, monthConfig(t, monthLog), "test-build", monthClose, tc.want)
		})
	}
}

// TestApprovalHistory checks the latest earlier run's identity and the last
// state in force across starts cut short (ADR 0027, ADR 0026 point 5).
func TestApprovalHistory(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		midRebalance, carry       bool
		cutShort, stale           bool
		repeated, wrongHash, late bool
		prefixes                  []int
		diverge, longer           bool
		beforePrevious, missing   bool
		want                      string
	}{
		{name: "approved predecessor"},
		{name: "resume after configuration", prefixes: []int{1}},
		{name: "resume after approval", prefixes: []int{2}},
		{name: "resume mid-month", prefixes: []int{5}},
		{name: "resume of a resume with abandoned copy", prefixes: []int{2, 1, 5}},
		{name: "header-only log after set-aside copy", prefixes: []int{5, 0}},
		{name: "same start longer than selected log", longer: true, want: "repeated start in predecessor log 2"},
		{name: "diverging resume", prefixes: []int{2, 5}, diverge: true, want: "repeated start in predecessor log 3"},
		{name: "same start before approved run", beforePrevious: true, want: "repeated start in predecessor log 1"},
		{name: "resumed without predecessor copy", prefixes: []int{5}, missing: true, want: "no predecessor run found"},
		{name: "resumed with wrong hash", prefixes: []int{5}, wrongHash: true, want: "approval final hash differs"},
		{name: "different final hash", wrongHash: true, want: "approval final hash differs"},
		{name: "late approval", late: true, want: "approval must be second"},
		{name: "missing rebalance", midRebalance: true, want: "approval differs from predecessor state (rebalance in progress, log 1)"},
		{name: "missing rebalance across cut-short start", midRebalance: true, cutShort: true, want: "approval differs from predecessor state (rebalance in progress, log 1)"},
		{name: "carried rebalance across cut-short start", midRebalance: true, cutShort: true, carry: true},
		{name: "repeated start", repeated: true, want: "repeated start in predecessor log 1"},
		{name: "approval skips a newer run", cutShort: true, stale: true, want: "approval predecessor is not the latest run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log := fixture(t)
			first := log.Entries[0]
			if tc.beforePrevious {
				record(t, filepath.Join(dir, "abandoned.log"), log.Header, log.Entries[:1])
			}
			if !tc.repeated {
				first.Envelope.EventTime = time.Date(2024, 12, 1, 21, 0, 0, 0, time.UTC)
			}
			entries := []journal.Entry{first}
			state := &event.MomentumStateInForce{}
			if tc.midRebalance {
				// Leave the released buys working, before their synthetic
				// terminal reports (ADR 0026, point 5).
				i := slices.IndexFunc(log.Entries, func(r journal.Entry) bool { return r.Envelope.Type == event.OrderLifecycleEventType })
				if i <= 1 {
					t.Fatal("fixture lacks synthetic reports")
				}
				entries = append(entries, log.Entries[1:i]...)
				working, err := restart.RebalanceAtEnd(entries, "earlier.log")
				if err != nil || working == nil {
					t.Fatalf("expected a working rebalance, got %v, %v", working, err)
				}
				if tc.carry {
					state.RebalanceInProgress = working
				}
			}
			previous := "earlier.log"
			var hash string
			if !tc.missing {
				hash = record(t, filepath.Join(dir, previous), log.Header, entries)
			}
			if tc.cutShort {
				first.Envelope.EventTime = first.Envelope.EventTime.AddDate(0, 0, 1)
				latestHash := record(t, filepath.Join(dir, "latest.log"), log.Header, []journal.Entry{first})
				if !tc.stale {
					previous, hash = "latest.log", latestHash
				}
			}
			if tc.wrongHash || tc.missing {
				hash = "sha256:" + strings.Repeat("0", 64)
			}
			approval := approvalEntry(t, log.Entries[0], previous, hash, state)
			pos := 1
			if tc.late {
				pos = len(log.Entries)
			}
			month := slices.Insert(log.Entries, pos, approval)
			for i, n := range tc.prefixes {
				source := slices.Clone(month[:n])
				if tc.diverge && i == len(tc.prefixes)-1 {
					source[n-1].Envelope.ID = "private-divergence"
				}
				record(t, filepath.Join(dir, fmt.Sprintf("interrupted-%d.log", i)), log.Header, source)
			}
			if tc.longer {
				tail := month[len(month)-1]
				tail.Envelope.ID = "private-tail"
				record(t, filepath.Join(dir, "interrupted-longer.log"), log.Header, append(slices.Clone(month), tail))
			}
			path := filepath.Join(dir, "month.log")
			record(t, path, log.Header, month)
			checkMonth(t, path, monthConfig(t, monthLog), "test-build", monthClose, tc.want)
		})
	}
}

// TestFirstMonthHistory checks that only a first dry-run may omit a
// predecessor, including after a crash (ADR 0027, restart model).
func TestFirstMonthHistory(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		approval, earlier, stopped bool
		want                       string
	}{
		{name: "resumed without approval"},
		{name: "resumed with first approval", approval: true},
		{name: "missing approval", earlier: true, want: "earlier run requires predecessor approval"},
		{name: "first approval after earlier run", earlier: true, approval: true, want: "earlier run requires predecessor approval"},
		{name: "clean stop cannot resume", stopped: true, want: "repeated start in predecessor log 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log := fixture(t)
			if tc.earlier {
				first := log.Entries[0]
				first.Envelope.EventTime = first.Envelope.EventTime.AddDate(0, -1, 0)
				record(t, filepath.Join(dir, "earlier.log"), log.Header, []journal.Entry{first})
			}
			if tc.approval {
				a := approvalEntry(t, log.Entries[0], "", "", &event.MomentumStateInForce{})
				log.Entries = slices.Insert(log.Entries, 1, a)
			}
			source := filepath.Join(dir, "interrupted.log")
			if tc.stopped {
				write(t, source, contents(t, monthLog))
			} else {
				record(t, source, log.Header, log.Entries[:2])
			}
			path := filepath.Join(dir, "month.log")
			record(t, path, log.Header, log.Entries)
			checkMonth(t, path, monthConfig(t, monthLog), "test-build", monthClose, tc.want)
		})
	}
}

func approvalEntry(t *testing.T, entry journal.Entry, previous, hash string, state *event.MomentumStateInForce) journal.Entry {
	t.Helper()
	e := &entry.Envelope
	e.ID, e.Type, e.SchemaVersion = "approval", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion
	e.Payload = encode(t, event.OperatorRunApprovedPayload{
		AccountID: "trad-ira", PreviousLog: previous, PreviousLogFinalHash: hash,
		ApprovedBy: "synthetic-owner", ApprovedAt: time.Date(2025, 1, 2, 13, 0, 0, 0, time.UTC),
		Momentum:     state,
		StartingBook: &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 10000, Currency: "USD"},
	})
	return entry
}

// TestLogDiagnostics limits the IRA rehearsal report to safe locations
// within the evidence (docs/runbooks/missed-rebalance.md, Freeze the evidence).
func TestLogDiagnostics(t *testing.T) {
	log := contents(t, monthLog)
	header, _, _ := bytes.Cut(log, []byte("\n"))
	edited := bytes.Replace(log, []byte(`"id":"calendar"`), []byte(`"id":"private-id"`), 1)
	for _, tc := range []struct {
		name string
		raw  []byte
		want string
	}{
		{"private.log", nil, "missing durable log"},
		{"private.txt", log, "expected a .log file"},
		{"empty.log", []byte{}, "empty durable log"},
		{"header.log", append(bytes.Clone(header), '\n'), "durable log has no committed records"},
		{"bad-header.log", []byte(`{"private-account":1}` + "\n"), "invalid durable log header"},
		{"bad-line.log", append(bytes.Clone(header), "\nprivate-data\n"...), "invalid durable log at line 2"},
		{"bad-chain.log", edited, "invalid durable log at line 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tc.name)
			if tc.raw != nil {
				write(t, path, tc.raw)
			}
			config := filepath.Join(dir, "trad-ira.config")
			write(t, config, monthConfig(t, monthLog))
			if err := check(config, "test-build", path, monthClose); err == nil || err.Error() != tc.want {
				t.Fatalf("check = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestPredecessorDiagnostics checks each state refusal separately (ADR 0019)
// without exposing the log name or the incident and order IDs
// (docs/runbooks/missed-rebalance.md, Private evidence, lesson L12).
func TestPredecessorDiagnostics(t *testing.T) {
	log := fixture(t)
	first := log.Entries[0]
	first.Envelope.EventTime = first.Envelope.EventTime.AddDate(0, -1, 0)
	decision := func(id, kind string, version uint32, payload any) journal.Entry {
		d := first
		d.Kind = journal.KindDecision
		d.Envelope.ID, d.Envelope.Type, d.Envelope.SchemaVersion = id, kind, version
		d.Envelope.Payload = encode(t, payload)
		return d
	}
	const incident = "private-incident"
	halted := decision(incident, event.EngineStateEventType, event.EngineStateScopedVersion, event.EngineStatePayload{
		State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "synthetic",
	})
	sale := decision("sale", event.SaleWithheldEventType, event.SaleWithheldSchemaVersion, event.SaleWithheldPayload{
		AccountID: "trad-ira", Tag: incident, ClientOrderID: "private-order", InstrumentID: "SPY",
		Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, Reason: event.SaleWithheldUnreadable, Detail: "synthetic",
	})
	// A whole pending group: the reconciliation input that caused it and its
	// own result, which carries the ID risklimit gives it and the reading's
	// reconciliation ID (ADR 0019, note of 2026-12-25).
	reading := first
	reading.Kind = journal.KindInput
	reading.Envelope.ID, reading.Envelope.Type, reading.Envelope.SchemaVersion = "private-input", event.ReconciliationEventType, event.ReconciliationSchemaVersion
	reading.Envelope.Payload = encode(t, event.ReconciliationPayload{
		AccountID: "trad-ira", ReconciliationID: "private-reading", Trigger: "synthetic", AsOf: first.Envelope.EventTime,
		Unreadable: []string{}, Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD",
	})
	pending := decision("reconciliation-result:trad-ira:private-input", event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, event.ReconciliationResultPayload{
		AccountID: "trad-ira", ReconciliationID: "private-reading", InputID: "private-input",
		Classification: event.ReconciliationPendingCashRead, Action: event.ReconciliationActionAlert, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 50000, Residual: -50000}},
		Detail:     "synthetic",
	})
	pending.Envelope.CausationID = reading.Envelope.ID
	// A settlement of no open pending: a broken reconciliation group fails
	// the month check with the pending-cash line, a stated book or not (ADR
	// 0019, note of 2026-12-25).
	settlement := decision("reconciliation-result:trad-ira:private-trigger:pending-cash:private-input", event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, event.ReconciliationResultPayload{
		AccountID: "trad-ira", ReconciliationID: "private-reading", InputID: "private-input",
		Classification: event.ReconciliationExplained, Action: event.ReconciliationActionContinue, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 50000, Observed: 50000, Explained: true, Explanations: []string{"cash-movement:x"}}},
		Detail:     "synthetic",
	})
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for _, tc := range []struct {
		name      string
		decisions []journal.Entry
		inForce   *event.IncidentInForce
		want      string
		book      *event.StartingBook
	}{
		{"damaged", nil, nil, "predecessor log 1: invalid durable log header", nil},
		{"incident", []journal.Entry{halted}, nil, "approval differs from predecessor state (incident in force, log 1)", nil},
		{"sale", []journal.Entry{halted, sale}, &event.IncidentInForce{IncidentID: incident, State: event.EngineStateHalted, SaleAttempted: new(false)}, "approval differs from predecessor state (sale attempt, log 1)", nil},
		{"cash", []journal.Entry{reading, pending}, nil, "approval differs from predecessor state (pending cash, log 1)", nil},
		// The book stated supersedes a whole pending difference, where it
		// does not get round a broken group (ADR 0019, amended 2026-10-21).
		{"cash, book stated", []journal.Entry{reading, pending}, nil, "", book},
		{"broken reconciliation group", []journal.Entry{settlement}, nil, "approval differs from predecessor state (pending cash, log 1)", nil},
		{"broken reconciliation group, book stated", []journal.Entry{settlement}, nil, "approval differs from predecessor state (pending cash, log 1)", book},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a := event.OperatorRunApprovedPayload{AccountID: "trad-ira", PreviousLog: "private.log", Momentum: &event.MomentumStateInForce{}, IncidentInForce: tc.inForce, StartingBook: tc.book}
			prev := filepath.Join(dir, a.PreviousLog)
			if tc.decisions == nil {
				write(t, prev, []byte("private-data\n"))
			} else {
				a.PreviousLogFinalHash = record(t, prev, log.Header, append([]journal.Entry{first}, tc.decisions...))
			}
			path := filepath.Join(dir, "selected.log")
			write(t, path, contents(t, monthLog))
			if err := history(path, log, a); tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
				t.Fatalf("history = %v, want %q", err, tc.want)
			}
		})
	}
}

func checkMonth(t *testing.T, path string, cfg []byte, build, end, want string) {
	t.Helper()
	config := filepath.Join(filepath.Dir(path), "trad-ira.config")
	write(t, config, cfg)
	before := evidence(t, filepath.Dir(path))
	err := check(config, build, path, end)
	if !maps.Equal(before, evidence(t, filepath.Dir(path))) {
		t.Error("check changed the evidence directory")
	}
	if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
		t.Fatalf("check = %v, want %q", err, want)
	}
}

func evidence(t *testing.T, dir string) map[string][sha256.Size]byte {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	hashes := make(map[string][sha256.Size]byte)
	for _, file := range files {
		hashes[file.Name()] = sha256.Sum256(contents(t, filepath.Join(dir, file.Name())))
	}
	return hashes
}

func fixture(t *testing.T) journal.Recovery {
	t.Helper()
	log, err := read(monthLog)
	if err != nil {
		t.Fatal(err)
	}
	return log
}

type memoryLog struct{ bytes.Buffer }

func (*memoryLog) Sync() error { return nil }

// record rebuilds the payload hashes and committed groups after a change
// so the gate sees intact evidence (ADR 0027).
func record(t *testing.T, path string, header journal.LogHeader, entries []journal.Entry) string {
	t.Helper()
	var buf memoryLog
	w, err := journal.CreateLog(&buf, header)
	if err != nil {
		t.Fatal(err)
	}
	start := 0
	for i := range entries {
		e := &entries[i].Envelope
		e.PayloadHash = event.HashPayload(e.Payload)
		if i+1 == len(entries) || entries[i+1].Kind == journal.KindInput {
			if err := w.Append(entries[start : i+1]); err != nil {
				t.Fatal(err)
			}
			start = i + 1
		}
	}
	write(t, path, buf.Bytes())
	return w.FinalRecordHash()
}

func encode(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// configFor returns the bytes of the one candidate configuration whose hash
// (ADR 0016) the log's header names, and an error when none or several do, or when a candidate fails to load.
func configFor(path string, candidates []string) ([]byte, error) {
	log, err := read(path)
	if err != nil {
		return nil, err
	}
	var found []byte
	var names []string
	for _, candidate := range candidates {
		raw, err := os.ReadFile(candidate)
		if err != nil {
			return nil, err
		}
		cfg, err := targetweight.LoadConfiguration(candidate, raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", candidate, err)
		}
		if event.TargetWeightConfigurationHash(cfg) != log.Header.ConfigurationHash {
			continue
		}
		found = raw
		names = append(names, candidate)
	}
	switch len(names) {
	case 1:
		return found, nil
	case 0:
		return nil, fmt.Errorf("%s: header names no committed configuration (hash %s) among %v", path, log.Header.ConfigurationHash, candidates)
	}
	return nil, fmt.Errorf("%s: header names several committed configurations %v", path, names)
}

// monthConfig is the committed configuration the log's own header names;
// the test fails when no committed fixture matches.
func monthConfig(t *testing.T, logPath string) []byte {
	t.Helper()
	candidates, err := filepath.Glob(data + "momentum*dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := configFor(logPath, candidates)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func contents(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func write(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
