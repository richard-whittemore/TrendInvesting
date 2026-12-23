package event_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// approvalJSON renders p as a JSON object whose keys a test can rewrite,
// in the key order encoding/json writes them.
func approvalJSON(t *testing.T, p event.OperatorRunApprovedPayload) string {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestAnApprovalSpellsEveryKeyExactlyOnce: the presence checks read an
// approval's keys exactly as spelt, so a key the struct decoder would match
// case-insensitively, or a key stated twice, could state required state the
// checks never read. Every object, at every depth, must spell each key as
// its field names it and state it once, or the approval is refused (ADR
// 0015; ADR 0019; ADR 0026, point 5).
func TestAnApprovalSpellsEveryKeyExactlyOnce(t *testing.T) {
	version := event.OperatorRunApprovedSchemaVersion
	first := approvalJSON(t, firstRunApproval())
	if _, err := event.DecodeRecordedOperatorRunApproved([]byte(first), version); err != nil {
		t.Fatalf("the well-formed first-run approval: %v", err)
	}
	fresh := validOperatorRunApproved()
	noBook := approvalJSON(t, fresh)
	if !strings.Contains(noBook, `"starting_book":null`) {
		t.Fatalf("fixture: %s", noBook)
	}
	bookJSON := `{"positions":[{"instrument_id":"SPY","quantity":147}],"total_cash":-4211.37,"currency":"USD"}`
	incident := approvalJSON(t, validOperatorRunApprovedInIncident())
	cases := []struct {
		name, raw, want string
	}{
		{"a null book then an upper-case book", strings.Replace(noBook, `"starting_book":null`, `"starting_book":null,"STARTING_BOOK":`+bookJSON, 1), "STARTING_BOOK"},
		{"total cash stated twice in two spellings", strings.Replace(first, `"total_cash":`, `"TOTAL_CASH":999,"total_cash":`, 1), "TOTAL_CASH"},
		{"total cash stated twice", strings.Replace(first, `"total_cash":`, `"total_cash":999,"total_cash":`, 1), "total_cash"},
		{"the latch stated twice", strings.Replace(noBook, `"latched":true`, `"latched":false,"latched":true`, 1), "latched"},
		{"the latch in another case", strings.Replace(noBook, `"latched":true`, `"Latched":true`, 1), "Latched"},
		{"a null incident then an upper-case one", strings.Replace(incident, `"incident_in_force":`, `"incident_in_force":null,"Incident_In_Force":`, 1), "Incident_In_Force"},
		{"the incident stated twice", strings.Replace(incident, `"incident_in_force":`, `"incident_in_force":null,"incident_in_force":`, 1), "incident_in_force"},
		{"a holding's quantity in another case", strings.Replace(first, `"quantity":147`, `"Quantity":147`, 1), "Quantity"},
		{"a holding's quantity stated twice", strings.Replace(first, `"quantity":147`, `"quantity":1,"quantity":147`, 1), "quantity"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.raw == first || c.raw == noBook || c.raw == incident {
				t.Fatal("fixture: the rewrite changed nothing")
			}
			_, err := event.DecodeRecordedOperatorRunApproved([]byte(c.raw), version)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("DecodeRecordedOperatorRunApproved(%s) = %v, want a refusal naming %q", c.raw, err, c.want)
			}
		})
	}
}

// TestAnApprovalSpellsNestedKeysExactlyOnce: the same holds inside an
// incident's settlements and an IRA's rebalance in progress, and each
// object's keys are counted on their own, so two holdings may each state
// their quantity (ADR 0015).
func TestAnApprovalSpellsNestedKeysExactlyOnce(t *testing.T) {
	version := event.OperatorRunApprovedSchemaVersion
	settled := approvalJSON(t, validOperatorRunApprovedSettled())
	ira := approvalJSON(t, iraApprovalMidRebalance())
	for _, raw := range []string{settled, ira} {
		if _, err := event.DecodeRecordedOperatorRunApproved([]byte(raw), version); err != nil {
			t.Fatalf("the well-formed approval %s: %v", raw, err)
		}
	}
	cases := []struct {
		name, from, old, new, want string
	}{
		{"a settlement's retirement quantity stated twice", settled, `"quantity":5`, `"quantity":50,"quantity":5`, "retirement.quantity twice"},
		{"a settlement's retirement quantity in another case", settled, `"quantity":5`, `"QUANTITY":5`, "QUANTITY"},
		{"the rebalance's phase stated twice", ira, `"phase":`, `"phase":"buys","phase":`, "rebalance_in_progress.phase twice"},
		{"the rebalance stated null and in another case", ira, `"rebalance_in_progress":`, `"rebalance_in_progress":null,"Rebalance_In_Progress":`, "Rebalance_In_Progress"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := strings.Replace(c.from, c.old, c.new, 1)
			if raw == c.from {
				t.Fatal("fixture: the rewrite changed nothing")
			}
			_, err := event.DecodeRecordedOperatorRunApproved([]byte(raw), version)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("DecodeRecordedOperatorRunApproved(%s) = %v, want a refusal naming %q", raw, err, c.want)
			}
		})
	}
}
