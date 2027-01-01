package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// underAnotherConfigurationHash keeps the payloads and build but stamps
// the header and every record with another account's configuration hash
// (ADR 0016). Recover the new chain so the approval names its final hash.
func underAnotherConfigurationHash(t *testing.T, name string, original journal.Recovery) (string, journal.Recovery) {
	t.Helper()
	var other event.TargetWeightConfigurationPayload
	if err := event.DecodeStrict(original.Entries[0].Envelope.Payload, &other); err != nil {
		t.Fatal(err)
	}
	if event.TargetWeightConfigurationHash(other) != original.Header.ConfigurationHash {
		t.Fatal("the original opening already disagrees with its header")
	}
	other.AccountID += "2"
	header := original.Header
	header.ConfigurationHash = event.TargetWeightConfigurationHash(other)
	if header.ConfigurationHash == original.Header.ConfigurationHash {
		t.Fatal("the two configurations have the same hash")
	}
	path := rewriteLog(t, name, original, header, nil, func(group []journal.Entry) {
		for i := range group {
			group[i].Envelope.ConfigurationHash = header.ConfigurationHash
		}
	})
	return path, recoverFile(t, path)
}

// The directory orders runs by modification time (ADR 0027). Separate
// the cut-short start from the state log even on a coarse clock.
func dateCutShortStartLast(t *testing.T, path string) time.Time {
	t.Helper()
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	return later
}

func openingHashRefusal(original, rewritten journal.Recovery) string {
	return fmt.Sprintf("its opening configuration %s hashes to %s, not the configuration hash %s it records",
		original.Entries[0].Envelope.ID, original.Header.ConfigurationHash, rewritten.Header.ConfigurationHash)
}

// A cut-short resume can pass approval of the previous run yet fail its
// own header check. With the same build and opening time the refusal names
// both hashes (ADR 0027, docs/manual/restart.md, "Resuming after a crash").
func TestCutShortResumeRefusesItsOwnMismatchedHash(t *testing.T) {
	opts := boostOptions(t, t.TempDir())
	opts.asOf = laterAsOf
	original := recordedLog(t, opts.logPath, opts)
	path, cut := underAnotherConfigurationHash(t, "cut.log", original)
	dir := filepath.Dir(path)
	previous := craftedLog(t, filepath.Join(dir, "previous.log"), previousBoost(t, modeDryRun, "joint", 0))
	dateCutShortStartLast(t, path)
	resumed := boostOptions(t, dir)
	resumed.asOf, resumed.resumePath = opts.asOf, path
	resumed.approvalPath = writeApproval(t, dir, "previous.log", previous.FinalRecordHash, false)
	checkPreviousRunApproval(t, resumed, "previous.log", "")
	refusedStart(t, resumed, fmt.Sprintf("engine: the durable log was recorded by run %s / %s, not this run %s / %s; a log resumes only under the configuration and build that recorded it",
		cut.Header.ConfigurationHash, original.Header.StrategyVersion, original.Header.ConfigurationHash, original.Header.StrategyVersion))
}

// An abandoned copy of the cut-short start cannot hide the run its
// approval must name and verify (ADR 0027 section 6, ADR 0016).
func TestCutShortResumeChecksPreviousHashPastAbandonedCopy(t *testing.T) {
	original := craftedLog(t, filepath.Join(t.TempDir(), "previous.log"), previousBoost(t, modeDryRun, "joint", 0))
	path, previous := underAnotherConfigurationHash(t, "previous.log", original)
	dir := filepath.Dir(path)
	resumed := boostOptions(t, dir)
	resumed.asOf = laterAsOf
	resumed.resumePath = filepath.Join(dir, "cut.log")
	recordedLog(t, resumed.resumePath, resumed)
	later := dateCutShortStartLast(t, resumed.resumePath)
	committedPrefix(t, resumed.resumePath, dir, "abandoned.log", 1, later.Add(time.Hour))
	found, err := runsByAge(resumed)
	if err != nil {
		t.Fatal(err)
	}
	if found.Abandoned["abandoned.log"] != "cut.log" {
		t.Fatalf("want an abandoned copy of cut.log, got %+v", found)
	}
	resumed.approvalPath = writeApproval(t, dir, filepath.Base(path), previous.FinalRecordHash, false)
	checkPreviousRunApproval(t, resumed, filepath.Base(path), openingHashRefusal(original, previous))
}

// The engine stops for the refused snapshot before checking the opening
// hash, even when a later start decided nothing (ADR 0027,
// docs/manual/restart.md, "When the engine refuses a broker snapshot or reconciliation").
func TestApprovalStopsAtRefusedObservationBeforeOpeningHash(t *testing.T) {
	first := fsOpen(t, firstFixture(t, event.TargetWeightStrategyBoost, "config"))
	original := recordedLog(t, first.opts.logPath, first.opts, func(composition, time.Time) event.Envelope {
		return first.envelope(t, "a:snapshot", event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, boostSession(0), []byte("{}"))
	})
	if len(original.Entries) != 3 || original.Entries[1].Envelope.Type != event.BrokerSnapshotEventType ||
		original.Entries[2].Kind != journal.KindDecision || original.Entries[2].Envelope.Type != event.InputRefusedEventType {
		t.Fatal("want the configuration, snapshot and its refusal mark")
	}
	for _, tc := range []struct {
		name     string
		cutShort bool
	}{
		{"latest", false},
		{"behind cut-short start", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, state := underAnotherConfigurationHash(t, "state.log", original)
			dir := filepath.Dir(path)
			input, mark := state.Entries[1].Envelope, state.Entries[2].Envelope
			reason, err := event.RefusalMarkReason(input, mark)
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("-approval refuses %s: the run stopped for a person at %s %s: %s", filepath.Base(path), input.Type, input.ID, reason)

			latest, finalHash := filepath.Base(path), state.FinalRecordHash
			if tc.cutShort {
				cut := boostOptions(t, dir)
				cut.asOf = laterAsOf
				latest = "cut.log"
				cutPath := filepath.Join(dir, latest)
				finalHash = recordedLog(t, cutPath, cut).FinalRecordHash
				dateCutShortStartLast(t, cutPath)
			}
			fresh := boostOptions(t, dir)
			fresh.asOf = boostSession(4).Format(time.RFC3339)
			fresh.approvalPath = writeApproval(t, dir, latest, finalHash, false)
			checkPreviousRunApproval(t, fresh, filepath.Base(path), want)
		})
	}
}

// After a cut-short start the latest log must verify even if an older
// run supplies the state. A first paper start without a checked book
// stops earlier (ADR 0027, docs/manual/restart.md, "Starting a fresh run").
func TestApprovalChecksCutShortOpeningHashAfterStartingBook(t *testing.T) {
	for _, tc := range []struct {
		mode, account string
	}{
		{modeDryRun, "joint"},
		{modePaper, "DUfixture"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			opts := boostOptions(t, t.TempDir())
			opts.mode = tc.mode
			opts.configPath = writeBoostConfiguration(t, t.TempDir(), tc.mode, tc.account)
			opts.asOf = boostSession(2).Format(time.RFC3339)
			original := recordedLog(t, opts.logPath, opts)
			path, cut := underAnotherConfigurationHash(t, "cut.log", original)
			dir := filepath.Dir(path)
			want := "a -mode paper run after it would start from a book nobody checked: resume cut.log with -resume and the first run's approval"
			if tc.mode == modeDryRun {
				craftedLog(t, filepath.Join(dir, "state.log"), previousBoost(t, tc.mode, tc.account, 0))
				dateCutShortStartLast(t, path)
				want = openingHashRefusal(original, cut)
			}
			fresh := boostOptions(t, dir)
			fresh.mode, fresh.configPath, fresh.asOf = opts.mode, opts.configPath, laterAsOf
			fresh.approvalPath = writeJSON(t, "approval.json", event.OperatorRunApprovedPayload{
				AccountID: tc.account, PreviousLog: filepath.Base(path), PreviousLogFinalHash: cut.FinalRecordHash,
				ApprovedBy: "owner", ApprovedAt: boostSession(2), Boost: event.BoostStateInForce{Latched: new(false)},
			})
			checkPreviousRunApproval(t, fresh, filepath.Base(path), want)
		})
	}
}

// An IRA approval must carry the working rebalance before the engine
// verifies the previous opening. Matching the rebalance never excuses a
// mismatched hash (ADR 0026 point 5, ADR 0016, docs/manual/restart.md,
// "A previous run of another account").
func TestMomentumApprovalChecksRebalanceBeforeOpeningHash(t *testing.T) {
	month := fsPaper(t, event.TargetWeightStrategyMomentum, false)
	original, _ := month.control(t, month.inputs)
	path, previous := underAnotherConfigurationHash(t, "previous.log", original)
	name := filepath.Base(path)
	end, err := restart.ReadEndState(previous.Entries, month.cfg.AccountID, name)
	if err != nil {
		t.Fatal(err)
	}
	if end.Rebalance == nil || end.Rebalance.Phase != event.RebalancePhaseBuysWorking || len(end.Rebalance.ClientOrderIDs) == 0 {
		t.Fatalf("want the month's buys still working, got %+v", end.Rebalance)
	}
	proposed, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: month.cfg.AccountID, PreviousLog: name, PreviousLogFinalHash: previous.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	other := proposed
	rebalance := *end.Rebalance
	rebalance.ClientOrderIDs = []string{"DUIRA-not-an-order"}
	other.Momentum = &event.MomentumStateInForce{RebalanceInProgress: &rebalance}
	for _, tc := range []struct {
		name     string
		approval event.OperatorRunApprovedPayload
		want     string
	}{
		{"different rebalance", other, "in progress: the approval's is a rebalance it cannot find"},
		{"matching rebalance", proposed, openingHashRefusal(original, previous)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := momentumOptions(t, filepath.Dir(path))
			fresh.mode, fresh.configPath, fresh.asOf = modePaper, month.opts.configPath, "2025-02-03T21:00:00Z"
			fresh.approvalPath = writeJSON(t, "approval.json", tc.approval)
			checkPreviousRunApproval(t, fresh, name, tc.want)
		})
	}
}
