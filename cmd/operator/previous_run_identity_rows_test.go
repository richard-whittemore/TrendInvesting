package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

func requireApprovalRefusal(t *testing.T, path, want string) {
	t.Helper()
	dir := filepath.Dir(path)
	out := filepath.Join(dir, "approval.json")
	said, err := invoke(t, "approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("approve = %v, want a refusal saying %q", err, want)
	}
	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if said != "" || len(left) != 1 || left[0].Name() != filepath.Base(path) {
		t.Errorf("printed %q and left %v, want silence and only the original log", said, left)
	}
}

// A configuration alone gets resume advice before the operator checks
// its hash. No approval is written (ADR 0027, docs/manual/restart.md,
// "A previous run of another account").
func TestApproveCutShortStartBeforeHashCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cut.log")
	cfg := validOpening(t, event.TargetWeightStrategyBoost, "joint")
	other := derived(validOpening(t, event.TargetWeightStrategyBoost, "other"))
	cut := previousLogFrom(t, path, runVersion(cfg.StrategyID), underHash(cfg, other.hash))
	if len(cut.Entries) != 1 || cut.Entries[0].Kind != journal.KindInput || cut.Entries[0].Envelope.Type != event.TargetWeightConfigurationEventType {
		t.Fatal("want only the opening configuration")
	}
	if cut.Header.ConfigurationHash != other.hash || cut.Entries[0].Envelope.ConfigurationHash != other.hash || other.hash == derived(cfg).hash {
		t.Fatal("want the opening and header stamped with another configuration's hash")
	}
	requireApprovalRefusal(t, path, "cut.log holds nothing past its configuration: its start was cut short, so resume it with the engine's -resume, and the approval it was started with if it had one")
}

// For a log past its opening the operator refuses a mismatched hash
// before reporting even a valid snapshot refusal (ADR 0016,
// docs/manual/restart.md, "A previous run of another account").
func TestApproveChecksOpeningHashBeforeRefusedObservation(t *testing.T) {
	cfg := validOpening(t, event.TargetWeightStrategyBoost, "joint")
	other := derived(validOpening(t, event.TargetWeightStrategyBoost, "other"))
	snapshot := event.Envelope{ID: "a:snapshot", Type: event.BrokerSnapshotEventType, SchemaVersion: event.BrokerSnapshotSchemaVersion, Payload: encoded(t, struct{}{})}
	log := previousLogThen(t, filepath.Join(t.TempDir(), "inputs.log"), runVersion(cfg.StrategyID), underHash(cfg, other.hash), []event.Envelope{snapshot})
	log.Entries[1].Envelope.Sequence, log.Entries[1].Envelope.Source = 2, cfg.Adapter
	input := log.Entries[1].Envelope
	mark := refusalMark(t, input, event.InputRefusedSchemaVersion)
	mark.EnvelopeVersion, mark.EventTime, mark.RecordedAt = input.EnvelopeVersion, input.EventTime, input.RecordedAt
	mark.Sequence, mark.Source, mark.StrategyVersion = 1, "engine", input.StrategyVersion
	mark.ConfigurationHash, mark.PayloadHash = other.hash, event.HashPayload(mark.Payload)
	if _, err := event.RefusalMarkReason(input, mark); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "state.log")
	writeGroups(t, path, other.hash, [][]journal.Entry{
		{log.Entries[0]},
		{log.Entries[1], {Kind: journal.KindDecision, Envelope: mark}},
	})
	requireApprovalRefusal(t, path, fmt.Sprintf("state.log is refused as the previous run of account %q: its opening configuration %s hashes to %s, not the configuration hash %s it records",
		cfg.AccountID, log.Entries[0].Envelope.ID, derived(cfg).hash, other.hash))
}
