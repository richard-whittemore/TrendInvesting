package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

const (
	data       = "../../cmd/engine/testdata/"
	monthLog   = data + "shadow-replay/momentum-" + targetweight.RulesVersion + ".log"
	monthClose = "2025-01-31T21:00:00Z"
)

func TestInstalledMonth(t *testing.T) {
	cfg := contents(t, data+"momentum-dry-run.json")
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
			checkMonth(t, path, contents(t, data+"momentum-dry-run.json"), "test-build", monthClose, tc.want)
		})
	}
}

func TestApprovalHistory(t *testing.T) {
	for _, tc := range []struct {
		name            string
		wrongHash, late bool
		want            string
	}{
		{"approved predecessor", false, false, ""},
		{"different final hash", true, false, "approval predecessor or final hash differs"},
		{"late approval", false, true, "approval must be second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log := fixture(t)
			first := log.Entries[0]
			first.Envelope.EventTime = time.Date(2024, 12, 1, 21, 0, 0, 0, time.UTC)
			hash := record(t, filepath.Join(dir, "earlier.log"), log.Header, []journal.Entry{first})
			if tc.wrongHash {
				hash = "sha256:" + strings.Repeat("0", 64)
			}
			approval := log.Entries[0]
			e := &approval.Envelope
			e.ID, e.Type, e.SchemaVersion = "approval", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion
			e.Payload = encode(t, event.OperatorRunApprovedPayload{
				AccountID: "trad-ira", PreviousLog: "earlier.log", PreviousLogFinalHash: hash,
				ApprovedBy: "synthetic-owner", ApprovedAt: time.Date(2025, 1, 2, 13, 0, 0, 0, time.UTC),
				Momentum:     &event.MomentumStateInForce{},
				StartingBook: &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 10000, Currency: "USD"},
			})
			pos := 1
			if tc.late {
				pos = len(log.Entries)
			}
			path := filepath.Join(dir, "month.log")
			record(t, path, log.Header, slices.Insert(log.Entries, pos, approval))
			checkMonth(t, path, contents(t, data+"momentum-dry-run.json"), "test-build", monthClose, tc.want)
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
