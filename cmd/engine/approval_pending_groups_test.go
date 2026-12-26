package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// TestTheEngineRefusesAFreshStartPastABrokenReconciliationGroup: an IRA's
// log holding a reconciliation with no result of its own, only a
// settlement of a pending difference, or a repeat of no open original
// difference, refuses the fresh start, with or
// without a starting book stated, and leaves no log behind (ADR 0019, note
// of 2026-12-25; fail closed, AGENTS.md). A marked reconciliation with no
// result still gets the refused-observation message first
// (TestAnIRAFreshRunIsRefusedPastARefusedObservation).
func TestTheEngineRefusesAFreshStartPastABrokenReconciliationGroup(t *testing.T) {
	_, log, cfg, path := runPaperMonthMidRebalance(t)
	recovery := recoverFile(t, log)
	end, err := restart.ReadEndState(recovery.Entries, cfg.AccountID, "run.log")
	if err != nil {
		t.Fatal(err)
	}
	var lastInput, lastDecision event.Envelope
	for _, e := range recovery.Entries {
		if e.Kind == journal.KindInput {
			lastInput = e.Envelope
		} else {
			lastDecision = e.Envelope
		}
	}
	in := lastInput
	in.ID, in.Type, in.SchemaVersion, in.Sequence = "z:"+event.ReconciliationEventType, event.ReconciliationEventType, event.ReconciliationSchemaVersion, lastInput.Sequence+1
	raw, err := json.Marshal(event.ReconciliationPayload{AccountID: cfg.AccountID, ReconciliationID: "z", AsOf: lastInput.EventTime,
		Trigger: event.ReconciliationTriggerMorning, Unreadable: []string{}, Positions: []event.AccountPosition{}, TotalCash: 0, Currency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	in.Payload, in.PayloadHash = raw, event.HashPayload(raw)
	settlement := lastDecision
	settlement.ID, settlement.Type, settlement.SchemaVersion, settlement.CausationID, settlement.Sequence = "reconciliation-result:"+cfg.AccountID+":"+in.ID+":pending-cash:y", event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, in.ID, 1
	raw, err = json.Marshal(event.ReconciliationResultPayload{AccountID: cfg.AccountID, ReconciliationID: "y", InputID: "y",
		Classification: event.ReconciliationExplained, Action: event.ReconciliationActionContinue, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 50000, Observed: 50000, Explained: true, Explanations: []string{"cash-movement:x"}}},
		Detail:     "explained: x"})
	if err != nil {
		t.Fatal(err)
	}
	settlement.Payload, settlement.PayloadHash = raw, event.HashPayload(raw)
	// A repeat of a pending difference naming no open original (risklimit
	// records repeats one deep, joined to an open original).
	orphan := settlement
	orphan.ID = "reconciliation-result:" + cfg.AccountID + ":" + in.ID
	raw, err = json.Marshal(event.ReconciliationResultPayload{AccountID: cfg.AccountID, ReconciliationID: "z", InputID: in.ID, RepeatOf: "y",
		Classification: event.ReconciliationPendingCashRead, Action: event.ReconciliationActionAlert, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 50000, Residual: -50000}},
		Detail:     "pending-cash-read: x"})
	if err != nil {
		t.Fatal(err)
	}
	orphan.Payload, orphan.PayloadHash = raw, event.HashPayload(raw)
	for name, group := range map[string][]journal.Entry{
		"no result of its own":                {{Kind: journal.KindInput, Envelope: in}},
		"a settlement without its own result": {{Kind: journal.KindInput, Envelope: in}, {Kind: journal.KindDecision, Envelope: settlement}},
		"a repeat of no open original":        {{Kind: journal.KindInput, Envelope: in}, {Kind: journal.KindDecision, Envelope: orphan}},
	} {
		for _, book := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				broken := recovery
				broken.Entries = append(append([]journal.Entry{}, recovery.Entries...), group...)
				written := rewriteLog(t, "run.log", broken, broken.Header, nil, nil)
				dir := filepath.Dir(written)
				proposed, err := restart.ProposeApproval(end, restart.ApprovalRequest{
					AccountID: cfg.AccountID, PreviousLog: "run.log", PreviousLogFinalHash: recoverFile(t, written).FinalRecordHash,
					ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC), StartingBook: book,
				})
				if err != nil {
					t.Fatal(err)
				}
				if book {
					proposed.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 10000, Currency: "USD"}
				}
				opts := momentumOptions(t, dir)
				opts.mode, opts.configPath, opts.asOf = modePaper, path, "2025-02-03T21:00:00Z"
				opts.outPath, opts.logPath = filepath.Join(dir, "fresh.journal"), filepath.Join(dir, "fresh.log")
				opts.approvalPath = writeJSON(t, "fresh-approval.json", proposed)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				err = run(ctx, opts, io.Discard)
				cancel()
				for _, want := range []string{"run.log", "does not read whole", in.ID, "stop for a person"} {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("run(book=%t) = %v, want a refusal saying %q", book, err, want)
						break
					}
				}
				if _, statErr := os.Stat(opts.logPath); !os.IsNotExist(statErr) {
					t.Error("the refused run left a durable log behind")
				}
			})
		}
	}
}

// TestTheEngineRefusesAFreshStartPastAPairedInputOfAnotherType: the latest
// snapshot's paired reading is found by its ID (docs/manual/reconciliation.md),
// so a log holding an input of another type under that ID refuses the fresh
// start, with or without a starting book stated, and leaves no log behind
// (ADR 0019, note of 2026-12-25; fail closed, AGENTS.md).
func TestTheEngineRefusesAFreshStartPastAPairedInputOfAnotherType(t *testing.T) {
	_, log, cfg, path := runPaperMonthMidRebalance(t)
	recovery := recoverFile(t, log)
	end, err := restart.ReadEndState(recovery.Entries, cfg.AccountID, "run.log")
	if err != nil {
		t.Fatal(err)
	}
	var lastInput, snapshot event.Envelope
	for _, e := range recovery.Entries {
		if e.Kind == journal.KindInput {
			lastInput = e.Envelope
			if e.Envelope.Type == event.AccountSnapshotEventType {
				snapshot = e.Envelope
			}
		}
	}
	if snapshot.ID == "" {
		t.Fatal("the paper run recorded no account snapshot")
	}
	latest := snapshot
	latest.ID, latest.Sequence = "z:"+event.AccountSnapshotEventType, lastInput.Sequence+1
	other := lastInput
	other.ID, other.Type, other.Sequence = "z:"+event.ReconciliationEventType, "synthetic.other", lastInput.Sequence+2
	for _, book := range []bool{false, true} {
		t.Run(map[bool]string{false: "no book", true: "book stated"}[book], func(t *testing.T) {
			broken := recovery
			broken.Entries = append(append([]journal.Entry{}, recovery.Entries...),
				journal.Entry{Kind: journal.KindInput, Envelope: latest}, journal.Entry{Kind: journal.KindInput, Envelope: other})
			written := rewriteLog(t, "run.log", broken, broken.Header, nil, nil)
			dir := filepath.Dir(written)
			proposed, err := restart.ProposeApproval(end, restart.ApprovalRequest{
				AccountID: cfg.AccountID, PreviousLog: "run.log", PreviousLogFinalHash: recoverFile(t, written).FinalRecordHash,
				ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC), StartingBook: book,
			})
			if err != nil {
				t.Fatal(err)
			}
			if book {
				proposed.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 10000, Currency: "USD"}
			}
			opts := momentumOptions(t, dir)
			opts.mode, opts.configPath, opts.asOf = modePaper, path, "2025-02-03T21:00:00Z"
			opts.outPath, opts.logPath = filepath.Join(dir, "fresh.journal"), filepath.Join(dir, "fresh.log")
			opts.approvalPath = writeJSON(t, "fresh-approval.json", proposed)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err = run(ctx, opts, io.Discard)
			cancel()
			for _, want := range []string{"run.log", "does not read whole", other.ID, "synthetic.other", "stop for a person"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("run(book=%t) = %v, want a refusal saying %q", book, err, want)
					break
				}
			}
			if _, statErr := os.Stat(opts.logPath); !os.IsNotExist(statErr) {
				t.Error("the refused run left a durable log behind")
			}
		})
	}
}
