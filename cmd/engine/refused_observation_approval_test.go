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

// TestAnIRAFreshRunIsRefusedPastARefusedObservation: an IRA's log that holds
// a refused broker snapshot or reconciliation refuses a fresh run's approval
// naming it, even the approval proposed from its end state, as Boost's does
// (docs/manual/restart.md, "When the engine refuses a broker snapshot or
// reconciliation"). The refusal names the log and the observation and
// leaves no log behind (fail closed, AGENTS.md).
func TestAnIRAFreshRunIsRefusedPastARefusedObservation(t *testing.T) {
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
	for _, kind := range []string{event.BrokerSnapshotEventType, event.ReconciliationEventType} {
		t.Run(kind, func(t *testing.T) {
			in := lastInput
			in.ID, in.Type, in.SchemaVersion, in.Sequence = "a:"+kind, kind, 1, lastInput.Sequence+1
			in.Payload = json.RawMessage(`{}`)
			in.PayloadHash = event.HashPayload(in.Payload)
			mark := lastDecision
			mark.ID, mark.Type, mark.SchemaVersion, mark.CausationID, mark.Sequence = "input-refused:"+in.ID, event.InputRefusedEventType, event.InputRefusedSchemaVersion, in.ID, 1
			raw, err := json.Marshal(event.InputRefusedPayload{InputID: in.ID, InputType: kind, Reason: "synthetic refusal"})
			if err != nil {
				t.Fatal(err)
			}
			mark.Payload, mark.PayloadHash = raw, event.HashPayload(raw)
			refused := recovery
			refused.Entries = append(append([]journal.Entry{}, recovery.Entries...),
				journal.Entry{Kind: journal.KindInput, Envelope: in}, journal.Entry{Kind: journal.KindDecision, Envelope: mark})
			written := rewriteLog(t, "run.log", refused, refused.Header, nil, nil)
			dir := filepath.Dir(written)
			proposed, err := restart.ProposeApproval(end, restart.ApprovalRequest{
				AccountID: cfg.AccountID, PreviousLog: "run.log", PreviousLogFinalHash: recoverFile(t, written).FinalRecordHash,
				ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC),
			})
			if err != nil {
				t.Fatal(err)
			}
			opts := momentumOptions(t, dir)
			opts.mode, opts.configPath, opts.asOf = modePaper, path, "2025-02-03T21:00:00Z"
			opts.outPath, opts.logPath = filepath.Join(dir, "fresh.journal"), filepath.Join(dir, "fresh.log")
			opts.approvalPath = writeJSON(t, "fresh-approval.json", proposed)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err = run(ctx, opts, io.Discard)
			cancel()
			for _, want := range []string{"-approval refuses run.log", "the run stopped for a person at " + kind + " " + in.ID, "Do not start on this log"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("run() = %v, want a refusal saying %q", err, want)
				}
			}
			if _, statErr := os.Stat(opts.logPath); !os.IsNotExist(statErr) {
				t.Error("the refused run left a durable log behind")
			}
		})
	}
}
