package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// groupResult is a reconciliation result the engine records in reading's
// group, under id, for the pending difference of input, classified c.
func groupResult(t *testing.T, reading event.Envelope, id, input, c string) journal.Entry {
	t.Helper()
	result := ownReconciliationResult(t, reading)
	var p event.ReconciliationResultPayload
	if err := json.Unmarshal(result.Envelope.Payload, &p); err != nil {
		t.Fatal(err)
	}
	cash := event.ReconciliationComponent{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 50000, Observed: 50000, Explained: true}
	p.InputID, p.Classification, p.Action, p.Unverifiable = input, c, event.ReconciliationActionContinue, nil
	switch c {
	case event.ReconciliationExplained:
		cash.Explanations = []string{"cash-movement:x"}
	case event.ReconciliationPendingCashRead:
		cash.Expected, cash.Residual, cash.Explained, p.Action = 100000, -50000, false, event.ReconciliationActionAlert
	}
	p.Components, p.Detail = []event.ReconciliationComponent{cash}, c+": x"
	raw := encoded(t, p)
	result.Envelope.ID, result.Envelope.Payload, result.Envelope.PayloadHash = id, raw, event.HashPayload(raw)
	return result
}

// A log whose reconciliation groups do not read whole is refused for a
// person: operator approve writes nothing, whether or not the starting book
// is stated (ADR 0019, note of 2026-12-25).
func TestApproveWritesNothingPastABrokenReconciliationGroup(t *testing.T) {
	a, b := approvalReading(t, "a", true), approvalReading(t, "b", true)
	pending := groupResult(t, a, "reconciliation-result:joint:"+a.ID, a.ID, event.ReconciliationPendingCashRead)
	settle := func(input, c string) journal.Entry {
		return groupResult(t, b, "reconciliation-result:joint:"+b.ID+":pending-cash:"+input, input, c)
	}
	own := ownReconciliationResult(t, b)
	// An own result whose reconciliation ID is not its reading's, as
	// reconcile.Reconcile never writes it.
	renamed := ownReconciliationResult(t, b)
	var rp event.ReconciliationResultPayload
	if err := json.Unmarshal(renamed.Envelope.Payload, &rp); err != nil {
		t.Fatal(err)
	}
	rp.ReconciliationID += ":renamed"
	raw := encoded(t, rp)
	renamed.Envelope.Payload, renamed.Envelope.PayloadHash = raw, event.HashPayload(raw)
	for name, groups := range map[string][][]journal.Entry{
		"own reconciliation ID not its reading's": {{{Kind: journal.KindInput, Envelope: b}, renamed}},
		"no result of its own":                    {{{Kind: journal.KindInput, Envelope: a}}},
		"settles no open pending": {
			{{Kind: journal.KindInput, Envelope: b}, settle("ibkr:account.broker.snapshot:z:account.reconciliation", event.ReconciliationExplained), own},
		},
		"settled matched": {
			{{Kind: journal.KindInput, Envelope: a}, pending},
			{{Kind: journal.KindInput, Envelope: b}, settle(a.ID, event.ReconciliationMatched), own},
		},
	} {
		for _, book := range [][]string{nil, {"-positions", "", "-cash", "1000", "-currency", "USD"}} {
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				logPath, approvalPath := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
				approvalOnlyGroups(t, logPath, event.TargetWeightStrategyBoost, groups...)
				args := append([]string{"approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approvalPath, "-at", at}, book...)
				_, err := invoke(t, args...)
				for _, part := range []string{"run-1.log", "does not read whole", "stop for a person"} {
					if err == nil || !strings.Contains(err.Error(), part) {
						t.Errorf("approve (book=%t) = %v, want %q", book != nil, err, part)
						break
					}
				}
				if _, err := os.Stat(approvalPath); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("approval file exists or cannot be checked: %v", err)
				}
			})
		}
	}
}

// readLater is the reconciliation reading env read d later: risklimit
// settles a pending difference only from a reading after the one that found
// it.
func readLater(t *testing.T, env event.Envelope, d time.Duration) event.Envelope {
	t.Helper()
	var p event.ReconciliationPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		t.Fatal(err)
	}
	p.AsOf = p.AsOf.Add(d)
	env.Payload = encoded(t, p)
	env.PayloadHash = event.HashPayload(env.Payload)
	return env
}

// A pending difference settled explained in a later reconciliation's group
// is no bar to the approval (ADR 0019, note of 2026-12-25).
func TestApproveWritesTheApprovalAfterAValidSettlement(t *testing.T) {
	a, b := approvalReading(t, "a", true), readLater(t, approvalReading(t, "b", true), time.Hour)
	pending := groupResult(t, a, "reconciliation-result:joint:"+a.ID, a.ID, event.ReconciliationPendingCashRead)
	settled := groupResult(t, b, "reconciliation-result:joint:"+b.ID+":pending-cash:"+a.ID, a.ID, event.ReconciliationExplained)
	dir := t.TempDir()
	logPath, approvalPath := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
	approvalOnlyGroups(t, logPath, event.TargetWeightStrategyBoost,
		[]journal.Entry{{Kind: journal.KindInput, Envelope: a}, pending},
		[]journal.Entry{{Kind: journal.KindInput, Envelope: b}, settled, ownReconciliationResult(t, b)})
	if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approvalPath, "-at", at); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(approvalPath); err != nil {
		t.Fatal(err)
	}
}
