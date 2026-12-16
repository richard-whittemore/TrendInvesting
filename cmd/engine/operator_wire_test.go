package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestTheEngineReadsTheOperatorToolsInboxFixtures: the engine delivers each
// synthetic record the operator tool writes (cmd/operator,
// TestTheOperatorToolWritesTheEnginesInboxFixtures), by type (ADR 0015).
func TestTheEngineReadsTheOperatorToolsInboxFixtures(t *testing.T) {
	fixtures := "../../internal/operator/testdata/"
	opts := inboxOptions(t, t.TempDir())
	want := map[string]string{
		"kill-switch.json":        event.KillSwitchEventType,
		"rebalance-cleared.json":  event.RebalanceClearedEventType,
		"alert-acknowledged.json": event.AlertAcknowledgedEventType,
	}
	for name := range want {
		raw, err := os.ReadFile(filepath.Join(fixtures, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(opts.operatorDir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	inbox, err := openOperatorInbox(opts, composition{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := inbox.pending()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != len(want) {
		t.Fatalf("the engine holds %d records pending, want %d", len(pending), len(want))
	}
	for _, r := range pending {
		if r.Type != want[r.name] || r.AccountID != "acct-fixture-1" {
			t.Errorf("%s decoded as %s for %q, want %s for acct-fixture-1", r.name, r.Type, r.AccountID, want[r.name])
		}
	}
}

// TestTheEngineReadsTheOperatorToolsRunApprovalFixture: the engine reads the
// approval file the operator tool writes for an account's first run (ADR
// 0027).
func TestTheEngineReadsTheOperatorToolsRunApprovalFixture(t *testing.T) {
	approval, err := readApproval("../operator/testdata/run-approved.json")
	if err != nil {
		t.Fatal(err)
	}
	book := approval.StartingBook
	if approval.AccountID != "acct-fixture-1" || approval.ApprovedBy != "owner" || book == nil || len(book.Positions) != 2 ||
		book.Positions[0].InstrumentID != "AAA" || book.Positions[0].Quantity != 10 || book.TotalCash != 1000.5 || book.Currency != "USD" {
		t.Errorf("the engine read %+v, book %+v", approval, book)
	}
}
