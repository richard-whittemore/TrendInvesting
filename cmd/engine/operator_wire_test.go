package main

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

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
	want := event.OperatorRunApprovedPayload{
		AccountID: "acct-fixture-1", ApprovedBy: "owner", ApprovedAt: time.Date(2026, 10, 17, 14, 30, 5, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)},
		StartingBook: &event.StartingBook{
			Positions: []event.AccountPosition{{InstrumentID: "AAA", Quantity: 10}, {InstrumentID: "BBB", Quantity: 5}},
			TotalCash: 1000.5, Currency: "USD",
		},
	}
	if !reflect.DeepEqual(approval, want) {
		t.Errorf("the engine read %+v, book %+v, want %+v, book %+v", approval, approval.StartingBook, want, want.StartingBook)
	}
}
