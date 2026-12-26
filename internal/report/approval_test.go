package report_test

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// approvalAt is p as an engine recorded it at schema version: versions 1 and 2
// hold no starting_book key (event.DecodeRecordedOperatorRunApproved).
func approvalAt(t *testing.T, version uint32, p event.OperatorRunApprovedPayload) map[string]any {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	if version < 3 {
		delete(keys, "starting_book")
	}
	return keys
}

func (s *stream) addBoostApproval(id string, payload any) {
	s.t.Helper()
	s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, id, day(0), payload)
	for i := range s.out {
		s.out[i].StrategyVersion = "boost/" + targetweight.BoostRulesVersion + "+test"
	}
}

// TestEveryReaderRefusesAnApprovalTheEngineRefuses: an approval states every
// key and no other, so a state the owner did not state is never a default
// (ADR 0026, point 5; ADR 0015). The engine reads it by
// event.DecodeRecordedOperatorRunApproved, and so must every other reader of
// the log: the reporter's pages and its state at start, the summary and the
// dashboard, the restart checks and journal-query. Each reads the same
// approval unaltered.
func TestEveryReaderRefusesAnApprovalTheEngineRefuses(t *testing.T) {
	raw, err := json.Marshal(approvalOf("run-0.log", "sha256:"+strings.Repeat("0", 64)))
	if err != nil {
		t.Fatal(err)
	}
	var whole map[string]any
	if err := json.Unmarshal(raw, &whole); err != nil {
		t.Fatal(err)
	}
	without := func(key string) map[string]any {
		keys := maps.Clone(whole)
		delete(keys, key)
		return keys
	}
	unknown := maps.Clone(whole)
	unknown["not_a_key"] = true
	for _, c := range []struct {
		name    string
		payload map[string]any
		refusal string // "" when it is read
	}{
		{"whole", whole, ""},
		{"no incident_in_force key", without("incident_in_force"), "incident_in_force"},
		{"no starting_book key", without("starting_book"), "starting_book"},
		{"an unknown key", unknown, "not_a_key"},
	} {
		s := newStream(t)
		s.addBoostApproval("operator-run-approved:x", c.payload)
		entries, records := make([]journal.Entry, len(s.out)), make([]journal.Record, len(s.out))
		for i, e := range s.out {
			entries[i] = journal.Entry{Kind: journal.KindInput, Envelope: e}
			records[i] = journal.Record{Kind: journal.KindInput, Envelope: e}
		}
		approval := s.out[len(s.out)-1]
		for reader, read := range map[string]func() error{
			"the approval's decoder": func() error {
				_, err := event.DecodeRecordedOperatorRunApproved(approval.Payload, approval.SchemaVersion)
				return err
			},
			"the reporter's alerts": func() error { _, err := report.Alerts(s.out, "boost"); return err },
			"the reporter's state at start": func() error {
				_, _, err := report.StateAtStartAlert(s.out, nil)
				return err
			},
			"the dashboard's alerts": func() error { _, err := report.AlertsForDashboard(s.out, ""); return err },
			"the summary":            func() error { _, err := report.Summarize(s.out, "2024-01-02", "SPY"); return err },
			"the restart's end state": func() error {
				_, err := restart.ReadEndState(entries, "joint", "run-1.log")
				return err
			},
			"journal-query": func() error {
				_, err := journalquery.Operator([]journalquery.Journal{{Name: "run-1.log", Records: records}}, journalquery.Filter{})
				return err
			},
		} {
			err := read()
			switch {
			case c.refusal == "" && err != nil:
				t.Errorf("%s: %s refuses it: %v", c.name, reader, err)
			case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
				t.Errorf("%s: %s = %v, want a refusal naming %s", c.name, reader, err, c.refusal)
			}
		}
	}
}
