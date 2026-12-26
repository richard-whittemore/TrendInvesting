package restart_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// The IRA's acceptance is read as the record of which approval its run
// accepted only when it states every key once and exactly, it was caused by
// the approval input it names, and that input carries the configuration
// input's configuration hash as recorded (docs/manual/restart.md, "The IRA
// records which approval it accepted"; ADR 0027, note of 2026-10-28). Each
// refusal is the readers' "cannot be read back", never "accepted none", so
// its remedy is to keep the log unchanged and stop for a person, never to
// quarantine it. Every fixture here is synthetic.

// checkAcceptanceRefused wants every restart reader of entries to refuse,
// naming the log, the acceptance and want, and none to say "accepted none",
// whose remedy is the quarantine folder: ReadEndState, CheckApprovedLatch,
// CheckIncidentInForce, CheckSaleAttempt, CheckPendingCash, RebalanceAtEnd
// and CheckRebalanceInProgress (FollowChain is checked by
// TestFollowChainRefusesAnEarlierIRALogsUnreadableAcceptance).
func checkAcceptanceRefused(t *testing.T, entries []journal.Entry, acceptance, want string) {
	t.Helper()
	const log = "run-1.log"
	ira := event.OperatorRunApprovedPayload{AccountID: iraLogAccount}
	momentum := event.OperatorRunApprovedPayload{AccountID: iraLogAccount, Momentum: &event.MomentumStateInForce{RebalanceInProgress: december()}}
	latch := boostApprovalPayload(false, false)
	latch.AccountID, latch.IncidentInForce = iraLogAccount, nil
	_, endState := restart.ReadEndState(entries, iraLogAccount, log)
	_, atEnd := restart.RebalanceAtEnd(entries, log)
	for reader, err := range map[string]error{
		"ReadEndState":             endState,
		"CheckApprovedLatch":       restart.CheckApprovedLatch(entries, latch, log),
		"CheckIncidentInForce":     restart.CheckIncidentInForce(entries, ira, log),
		"CheckSaleAttempt":         restart.CheckSaleAttempt(entries, ira, log),
		"CheckPendingCash":         restart.CheckPendingCash(entries, ira, log),
		"RebalanceAtEnd":           atEnd,
		"CheckRebalanceInProgress": restart.CheckRebalanceInProgress(entries, momentum, log),
	} {
		if err == nil || !strings.Contains(err.Error(), log+" cannot be read back") || !strings.Contains(err.Error(), acceptance) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = %v, want a refusal that %s cannot be read back naming %s and %q", reader, err, log, acceptance, want)
		}
		if err != nil && strings.Contains(err.Error(), "accepted none") {
			t.Errorf("%s = %v, want no \"accepted none\": the quarantine remedy does not apply", reader, err)
		}
	}
}

// acceptedRun is a real handler run that accepted an approval carrying a
// rebalance: entries[1] is the approval input and entries[2] its acceptance.
func acceptedRun(t *testing.T) []journal.Entry {
	t.Helper()
	run, _ := newHandlerRun(t)
	run.approve("approval:ira", run.hash, december())
	if err := run.errs["approval:ira"]; err != nil {
		t.Fatalf("setup: the handler refused the approval: %v", err)
	}
	entries := run.recorder.Entries()
	if entries[2].Envelope.Type != event.RunApprovalAcceptedEventType || entries[2].Envelope.CausationID != "approval:ira" {
		t.Fatalf("setup: entries[2] = %s caused by %q, want the acceptance of approval:ira", entries[2].Envelope.Type, entries[2].Envelope.CausationID)
	}
	return entries
}

// TestAnIRAAcceptanceOfAnotherConfigurationsApprovalIsRefused: the accepted
// approval's recorded configuration hash must be the configuration input's,
// compared as recorded and never recomputed, so an older build's log still
// reads.
func TestAnIRAAcceptanceOfAnotherConfigurationsApprovalIsRefused(t *testing.T) {
	entries := acceptedRun(t)
	entries[1].Envelope.ConfigurationHash = "sha256:other"
	checkAcceptanceRefused(t, entries, entries[2].Envelope.ID,
		"accepts approval approval:ira whose configuration hash sha256:other is not configuration input "+entries[0].Envelope.ID+"'s")
}

// TestAnIRAAcceptanceMustBeCausedByItsApproval: an acceptance whose
// causation is not the approval input it names is refused, even when its
// payload names that approval in its group.
func TestAnIRAAcceptanceMustBeCausedByItsApproval(t *testing.T) {
	for name, causation := range map[string]string{"no causation": "", "another input": "approval:refused"} {
		t.Run(name, func(t *testing.T) {
			entries := acceptedRun(t)
			entries[2].Envelope.CausationID = causation
			checkAcceptanceRefused(t, entries, entries[2].Envelope.ID, `was caused by input "`+causation+`", not approval approval:ira it accepts`)
		})
	}
}

// acceptanceKeyCases restate the acceptance's payload with a key repeated
// or in another case, at the top level and nested, each against the
// approval's own rebalance.
func acceptanceKeyCases(approvalID string) map[string]struct{ raw, want string } {
	base := `"account_id":"DUIRA","approval_id":"` + approvalID + `","approval_sequence":2`
	return map[string]struct{ raw, want string }{
		"a repeated key": {`{` + base + `,"rebalance_in_progress":null,"rebalance_in_progress":null}`, "states rebalance_in_progress twice"},
		"a case alias":   {`{` + base + `,"rebalance_in_progress":null,"Rebalance_In_Progress":null}`, "states Rebalance_In_Progress, not rebalance_in_progress"},
		"a nested alias": {`{` + base + `,"rebalance_in_progress":{"decision_id":"d","decision_time":"2025-01-31T21:00:00Z","phase":"sells-working","client_order_ids":["o"],"Client_Order_IDs":["p"]}}`, "states rebalance_in_progress.Client_Order_IDs"},
		"a lone alias":   {`{"Account_ID":"DUIRA","approval_id":"` + approvalID + `","approval_sequence":2,"rebalance_in_progress":null}`, "states Account_ID, not account_id"},
	}
}

// TestAnAcceptanceStatingAKeyTwiceOrInAnotherCaseIsRefused: the shared
// decoder's exact-key check refuses it in every reader.
func TestAnAcceptanceStatingAKeyTwiceOrInAnotherCaseIsRefused(t *testing.T) {
	for name, c := range acceptanceKeyCases("approval:ira") {
		t.Run(name, func(t *testing.T) {
			entries := acceptedRun(t)
			entries[2].Envelope.Payload = json.RawMessage(c.raw)
			checkAcceptanceRefused(t, entries, entries[2].Envelope.ID, c.want)
		})
	}
}

// writeAndRecover writes entries as a durable log on disk, one group per
// input, under the configuration input's hash and strategy version, and
// reads it back with journal.RecoverLog, as every production reader does.
func writeAndRecover(t *testing.T, entries []journal.Entry) (journal.Recovery, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "run-1.log")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	log, err := journal.CreateLog(file, journal.NewLogHeader(entries[0].Envelope.ConfigurationHash, entries[0].Envelope.StrategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	var group []journal.Entry
	for i, entry := range entries {
		group = append(group, entry)
		if i+1 == len(entries) || entries[i+1].Kind == journal.KindInput {
			if err := log.Append(group); err != nil {
				t.Fatalf("setup: append the group ending at entry %d: %v", i, err)
			}
			group = nil
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return journal.RecoverLog(bytes.NewReader(raw))
}

// TestAnAcceptanceStatingAKeyTwiceOrInAnotherCaseIsRefusedOnDisk pins which
// layer refuses each case for a log read from disk: a repeated key refuses
// the whole log in the journal's repeated-key walk (ADR 0027, "How it is
// read"), before any restart reader sees it, while a lone case alias, which
// the journal reads, is refused by the restart readers' shared decoder
// (docs/manual/restart.md, "The IRA records which approval it accepted").
// Both are fail closed: neither ever reads as "accepted none".
func TestAnAcceptanceStatingAKeyTwiceOrInAnotherCaseIsRefusedOnDisk(t *testing.T) {
	cases := acceptanceKeyCases("approval:ira")
	t.Run("a repeated key", func(t *testing.T) {
		entries := acceptedRun(t)
		entries[2].Envelope.Payload = json.RawMessage(cases["a repeated key"].raw)
		entries[2].Envelope.PayloadHash = event.HashPayload(entries[2].Envelope.Payload)
		recovery, err := writeAndRecover(t, entries)
		var repeated *journal.RepeatedKeyError
		if !errors.As(err, &repeated) || len(recovery.Entries) != 0 {
			t.Fatalf("RecoverLog = %d entries, %v; want the whole log refused with a *journal.RepeatedKeyError", len(recovery.Entries), err)
		}
	})
	t.Run("a lone alias", func(t *testing.T) {
		entries := acceptedRun(t)
		entries[2].Envelope.Payload = json.RawMessage(cases["a lone alias"].raw)
		entries[2].Envelope.PayloadHash = event.HashPayload(entries[2].Envelope.Payload)
		recovery, err := writeAndRecover(t, entries)
		if err != nil {
			t.Fatalf("RecoverLog = %v; want the log read, its acceptance left to the restart readers", err)
		}
		checkAcceptanceRefused(t, recovery.Entries, entries[2].Envelope.ID, "the approval acceptance states Account_ID, not account_id")
	})
}

// TestFollowChainRefusesAnEarlierIRALogsUnreadableAcceptance: the chain of
// runs reads an earlier IRA log's acceptance the same way, and gives the
// remedy for a log it cannot read back: keep it unchanged and stop for a
// person, never the quarantine remedy of a run that accepted none.
func TestFollowChainRefusesAnEarlierIRALogsUnreadableAcceptance(t *testing.T) {
	cases := map[string]struct {
		want   string
		mutate func(*journal.Entry)
	}{
		"no causation":  {`was caused by input "", not approval approved:a.log it accepts`, func(e *journal.Entry) { e.Envelope.CausationID = "" }},
		"another input": {`was caused by input "cfg:a.log", not approval approved:a.log it accepts`, func(e *journal.Entry) { e.Envelope.CausationID = "cfg:a.log" }},
	}
	for name, c := range acceptanceKeyCases("approved:a.log") {
		cases["keys: "+name] = struct {
			want   string
			mutate func(*journal.Entry)
		}{c.want, func(e *journal.Entry) { e.Envelope.Payload = json.RawMessage(c.raw) }}
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			logs := map[string]journal.Recovery{
				"a.log": engineRun(t, "a.log", "", event.TargetWeightStrategyMomentum),
				"b.log": engineRun(t, "b.log", "a.log", event.TargetWeightStrategyMomentum),
			}
			logs["a.log"] = rewrite(logs["a.log"], func(e []journal.Entry) []journal.Entry { c.mutate(&e[2]); return e })
			chain, err := restart.FollowChain("b.log", reader(logs))
			var ce *restart.ChainError
			if !errors.As(err, &ce) || ce.Run != "a.log" || ce.Cause != restart.CauseApproval || !strings.Contains(ce.Reason, c.want) {
				t.Fatalf("FollowChain = %v, %v; want a %q break at a.log naming %q", names(chain), err, restart.CauseApproval, c.want)
			}
			if !strings.Contains(ce.Reason, "keep the log unchanged and stop for a person") || strings.Contains(ce.Reason, "quarantine") || strings.Contains(ce.Reason, "accepted none") {
				t.Errorf("FollowChain's reason %q: want \"keep the log unchanged and stop for a person\", and neither \"quarantine\" nor \"accepted none\"", ce.Reason)
			}
		})
	}
}

// TestFollowChainRefusesAnEarlierIRALogOfAnotherConfigurationsApproval: an
// earlier IRA log whose applied approval carries another configuration hash
// is refused by the approval's place check, before its acceptance is read.
func TestFollowChainRefusesAnEarlierIRALogOfAnotherConfigurationsApproval(t *testing.T) {
	checkRefusedAt(t, event.TargetWeightStrategyMomentum, "a.log", "configuration", func(_ *testing.T, e []journal.Entry) []journal.Entry {
		e[1].Envelope.ConfigurationHash = "sha256:other"
		return e
	})
}
