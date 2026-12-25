package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// refusalMark is the engine's strategy.input.refused record of in, at
// version, recorded in in's own group.
func refusalMark(t *testing.T, in event.Envelope, version uint32) event.Envelope {
	payload := map[string]string{"input_id": in.ID, "input_type": in.Type, "reason": "synthetic refusal"}
	if version == event.InputProcessingFailedVersion {
		payload["outcome"] = event.OutcomeProcessingFailed
	}
	return event.Envelope{ID: "input-refused:" + in.ID, Type: event.InputRefusedEventType, SchemaVersion: version,
		CausationID: in.ID, Payload: encoded(t, payload)}
}

// TestAFreshRunIsNotApprovedPastARefusedObservation: a refused broker
// snapshot or reconciliation stops its run for a person, and the log cannot
// say what the refused reading showed (docs/manual/restart.md, "When the
// engine refuses a broker snapshot or reconciliation"). So `operator approve
// -log` writes no fresh run's approval from that log, for Boost or an IRA,
// with or without a stated book: the only way on is a first run's approval
// from the book read in IBKR. It names the log and the refused observation,
// and leaves nothing written (fail closed, AGENTS.md).
func TestAFreshRunIsNotApprovedPastARefusedObservation(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		for _, kind := range []string{event.BrokerSnapshotEventType, event.ReconciliationEventType} {
			for _, version := range []uint32{event.InputRefusedSchemaVersion, event.InputProcessingFailedVersion} {
				for _, book := range []bool{false, true} {
					name := strategy + "/" + kind
					if version == event.InputProcessingFailedVersion {
						name += "/processing-failed"
					}
					if book {
						name += "/stated-book"
					}
					t.Run(name, func(t *testing.T) {
						dir := t.TempDir()
						path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
						observed := event.Envelope{ID: "a:" + kind, Type: kind, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
						endedLogReleasing(t, path, strategy, nil, map[string]event.Envelope{observed.ID: refusalMark(t, observed, version)}, observed)
						args := []string{"approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at}
						if book {
							args = append(args, "-positions", "", "-cash", "100", "-currency", "USD")
						}
						said, err := invoke(t, args...)
						if err == nil {
							t.Fatalf("approved past a refused %s; printed %q", kind, said)
						}
						for _, want := range []string{"run-1.log", kind + " " + observed.ID, "operator approve -first-run", "Check the account in IBKR",
							`docs/manual/restart.md, "When the engine refuses a broker snapshot or reconciliation"`} {
							if !strings.Contains(err.Error(), want) {
								t.Errorf("refusal %q does not contain %q", err, want)
							}
						}
						if strings.Contains(err.Error(), "quarantine") {
							t.Errorf("refusal %q names the quarantine procedure", err)
						}
						left, readErr := os.ReadDir(dir)
						if readErr != nil {
							t.Fatal(readErr)
						}
						if said != "" || len(left) != 1 {
							t.Errorf("printed %q and left %v, want nothing printed and only the log", said, left)
						}
					})
				}
			}
		}
	}
}
