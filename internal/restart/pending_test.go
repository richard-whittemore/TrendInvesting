package restart_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// A fresh run starts with no pending cash difference, so one the approved
// log leaves undecided would be forgotten: the approval is refused unless it
// states the starting book the owner checked in IBKR after the transfer,
// which supersedes it (ADR 0019, amended 2026-10-21).

// resultEntry is a journalled reconciliation result of input, classified c.
func resultEntry(t *testing.T, id, input, c string) journal.Entry {
	return accountResultEntry(t, "joint", id, input, c)
}

func accountResultEntry(t *testing.T, account, id, input, c string) journal.Entry {
	action := map[string]string{
		event.ReconciliationPendingCashRead: event.ReconciliationActionAlert,
		event.ReconciliationExplained:       event.ReconciliationActionContinue,
		event.ReconciliationUnexplained:     event.ReconciliationActionDegrade,
	}[c]
	cash := event.ReconciliationComponent{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 50000, Residual: -50000}
	var scope []string
	switch c {
	case event.ReconciliationExplained:
		cash.Expected, cash.Residual, cash.Explained, cash.Explanations = cash.Observed, 0, true, []string{"cash-movement:x"}
	case event.ReconciliationUnexplained:
		scope = []string{event.ReconciliationComponentCash}
	}
	return recorded(t, journal.KindDecision, id, event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, event.ReconciliationResultPayload{
		AccountID: account, ReconciliationID: "morning:2026-10-20", InputID: input, Classification: c, Action: action, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{cash}, ScopeCashComponents: scope,
		Detail: c + ": x",
	})
}

// Approval errors precede every cash outcome (ADR 0027, ADR 0015). A
// starting book supersedes only an undecided difference (ADR 0019,
// amended 2026-10-21).
func checkCashOutcomes(t *testing.T, history []journal.Entry, proposal event.OperatorRunApprovedPayload, approvalError ...string) {
	t.Helper()
	const log = "run-1.log"
	result := func(id, classification string) journal.Entry {
		return accountResultEntry(t, proposal.AccountID, id, "reconciliation:7", classification)
	}
	pending := result("result:pending", event.ReconciliationPendingCashRead)
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	check := func(name string, results []journal.Entry, startingBook *event.StartingBook, cashError string) {
		t.Helper()
		proposal.StartingBook = startingBook
		err := restart.CheckPendingCash(slices.Concat(history, results), proposal, log)
		want := approvalError
		if len(want) == 0 && cashError != "" {
			want = []string{cashError}
		}
		if len(want) == 0 {
			if err != nil {
				t.Errorf("CheckPendingCash(%s, book=%t) = %v, want nil", name, startingBook != nil, err)
			}
			return
		}
		for _, part := range append([]string{log}, want...) {
			if err == nil || !strings.Contains(err.Error(), part) {
				t.Errorf("CheckPendingCash(%s, book=%t) = %v, want %q and %q", name, startingBook != nil, err, log, want)
				return
			}
		}
	}
	for _, startingBook := range []*event.StartingBook{nil, book} {
		check("none", nil, startingBook, "")
		for _, settled := range []string{event.ReconciliationExplained, event.ReconciliationUnexplained} {
			check(settled, []journal.Entry{pending, result("result:settled", settled)}, startingBook, "")
		}
		check("unreadable", []journal.Entry{atVersion(pending, 0)}, startingBook, "result:pending in run-1.log")
	}
	check("pending", []journal.Entry{pending}, nil, "reconciliation morning:2026-10-20 (input reconciliation:7) found -500.00 USD")
	check("pending", []journal.Entry{pending}, book, "")
}

// Only an approval input counts as an offer, and a Momentum acceptance
// must identify one in its own input group (ADR 0027, note of 2026-10-28).
func TestPendingCashWithoutAnApprovalInput(t *testing.T) {
	checkCashOutcomes(t, nil, boostApprovalPayload(false, false))
	proposal := event.OperatorRunApprovedPayload{AccountID: iraLogAccount, Momentum: &event.MomentumStateInForce{}}
	checkCashOutcomes(t, recordedLog(t), proposal)
	checkAcceptedApproval(t, recordedLog(t), nil)
	t.Run("approval only as a decision", func(t *testing.T) {
		decision := recorded(t, journal.KindDecision, "approval", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, map[string]string{})
		checkCashOutcomes(t, recordedLog(t, decision), proposal)
	})

	accepted := recorded(t, journal.KindDecision, "acceptance", event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion,
		event.RunApprovalAcceptedPayload{AccountID: iraLogAccount, ApprovalID: "approval", ApprovalSequence: 2})
	second := accepted
	second.Envelope.ID = "second-acceptance"
	for name, entries := range map[string][]journal.Entry{
		"orphan acceptance": recordedLog(t, accepted),
		"unreadable orphan": recordedLog(t, atVersion(accepted, 99)),
		"duplicate orphans": recordedLog(t, accepted, second),
	} {
		t.Run(name, func(t *testing.T) {
			checkCashOutcomes(t, entries, proposal, "cannot be read back")
		})
	}
}

// Only Momentum records an acceptance (ADR 0027, note of 2026-10-28).
// An unreadable strategy cannot make a carried rebalance disappear (AGENTS.md).
func TestAnAcceptanceRequiresAMomentumLog(t *testing.T) {
	run, _ := newHandlerRun(t)
	run.approve("approval", run.hash, december())
	accepted := run.recorder.Entries()[2]
	proposal := boostApprovalPayload(false, false)
	proposal.AccountID = iraLogAccount
	for name, payload := range map[string]string{
		"missing configuration":    "",
		"unreadable configuration": `{`,
		"no strategy":              `{"account_id":"DUIRA"}`,
		"unknown strategy":         `{"account_id":"DUIRA","strategy_id":"other"}`,
		"Boost":                    `{"account_id":"DUIRA","strategy_id":"boost"}`,
	} {
		t.Run(name, func(t *testing.T) {
			entries := []journal.Entry{accepted}
			if payload != "" {
				cfg := configurationEntry()
				cfg.Envelope.Payload = []byte(payload)
				entries = []journal.Entry{cfg, accepted}
			}
			checkApprovalRefusal(t, entries, proposal, accepted.Envelope.ID, "Momentum")
			if _, err := restart.RebalanceAtEnd(entries, "run-1.log"); err == nil {
				t.Error("RebalanceAtEnd read an acceptance without a Momentum configuration")
			}
		})
	}
	t.Run("Boost with its own approval", func(t *testing.T) {
		approval := boostApprovalPayload(false, false)
		entries := started(approvalEntry(t, approval), accepted)
		checkApprovalRefusal(t, entries, approval, accepted.Envelope.ID, "Momentum")
		// A Boost log has no rebalance in progress, so its refusal names none.
		if err := restart.CheckPendingCash(entries, approval, "run-1.log"); err == nil || strings.Contains(err.Error(), "rebalance in progress") {
			t.Errorf("CheckPendingCash = %v, want a refusal naming no rebalance in progress", err)
		}
	})
}

func freshRequest() restart.ApprovalRequest {
	return restart.ApprovalRequest{
		AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 21, 15, 0, 0, 0, time.UTC),
	}
}

func TestAFreshRunIsRefusedWhileACashDifferenceIsPendingUnlessItStatesTheBook(t *testing.T) {
	pending := []journal.Entry{resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead)}
	end, err := restart.ReadEndState(pending, "joint", "run-1.log")
	if err != nil {
		t.Fatal(err)
	}
	if len(end.PendingCash) != 1 || end.PendingCash[0].InputID != "reconciliation:7" {
		t.Fatalf("the pending difference is read: %+v", end.PendingCash)
	}
	_, err = restart.ProposeApproval(end, freshRequest())
	if err == nil || !strings.Contains(err.Error(), "reconciliation:7") || !strings.Contains(err.Error(), "-500.00 USD") || !strings.Contains(err.Error(), "-positions") {
		t.Fatalf("want a refusal naming the pending difference and the way out, got %v", err)
	}
	withBook := freshRequest()
	withBook.StartingBook = true
	if _, err := restart.ProposeApproval(end, withBook); err != nil {
		t.Errorf("a starting book supersedes the pending difference: %v", err)
	}

	// The engine refuses such an approval too, whoever wrote it.
	approval := event.OperatorRunApprovedPayload{AccountID: "joint", PreviousLog: "run-1.log", Boost: event.BoostStateInForce{Latched: new(false)}}
	if err := restart.CheckPendingCash(pending, approval, "run-1.log"); err == nil || !strings.Contains(err.Error(), "reconciliation:7") {
		t.Errorf("the engine refuses an approval without a book: %v", err)
	}
	approval.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	if err := restart.CheckPendingCash(pending, approval, "run-1.log"); err != nil {
		t.Errorf("an approval with a starting book: %v", err)
	}
}

func TestADecidedPendingCashDifferenceIsNoBarToAFreshRun(t *testing.T) {
	for _, settled := range []string{event.ReconciliationExplained, event.ReconciliationUnexplained} {
		entries := []journal.Entry{
			resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead),
			resultEntry(t, "reconciliation-result:joint:reconciliation:8:pending-cash:reconciliation:7", "reconciliation:7", settled),
		}
		end, err := restart.ReadEndState(entries, "joint", "run-1.log")
		if err != nil || len(end.PendingCash) != 0 {
			t.Fatalf("%s: %+v %v", settled, end.PendingCash, err)
		}
		approval := event.OperatorRunApprovedPayload{AccountID: "joint"}
		if err := restart.CheckPendingCash(entries, approval, "run-1.log"); err != nil {
			t.Errorf("%s: %v", settled, err)
		}
	}
	bad := recorded(t, journal.KindDecision, "reconciliation-result:joint:x", event.ReconciliationResultEventType, 1, "not a result")
	if _, err := restart.ReadEndState([]journal.Entry{bad}, "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), "reconciliation-result:joint:x") {
		t.Errorf("an undecodable result is refused, named: %v", err)
	}
}

// TestAReconciliationResultThatCannotBeReadRefusesTheFreshRun: a result is
// read only at a schema version this build reads and valid at it, so a
// pending cash difference is never passed over, nor taken as settled (ADR
// 0015; ADR 0019, amended 2026-10-21). The engine's check and the operator's
// reading both refuse, naming the record.
func TestAReconciliationResultThatCannotBeReadRefusesTheFreshRun(t *testing.T) {
	const id = "reconciliation-result:joint:reconciliation:7"
	pending := resultEntry(t, id, "reconciliation:7", event.ReconciliationPendingCashRead)
	fractional := edited(t, pending, event.ReconciliationResultFractionalVersion, func(keys map[string]any) { keys["quantity_scale"] = event.FractionalQuantityScale })
	for _, entry := range []journal.Entry{pending, fractional} {
		if end, err := restart.ReadEndState([]journal.Entry{entry}, "joint", "run-1.log"); err != nil || len(end.PendingCash) != 1 {
			t.Errorf("version %d: pending %+v, %v; want the one difference", entry.Envelope.SchemaVersion, end.PendingCash, err)
		}
	}
	for name, entry := range map[string]journal.Entry{
		"no version":        edited(t, pending, 0, nil),
		"a later version":   edited(t, pending, event.ReconciliationResultFractionalVersion+1, nil),
		"no classification": edited(t, pending, event.ReconciliationResultSchemaVersion, func(keys map[string]any) { delete(keys, "classification") }),
	} {
		entries := []journal.Entry{entry}
		if _, err := restart.ReadEndState(entries, "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), id+" in run-1.log") {
			t.Errorf("%s: ReadEndState = %v, want a refusal naming %s", name, err, id)
		}
		// Only the naming tells this refusal from the pending difference's own.
		if err := restart.CheckPendingCash(entries, event.OperatorRunApprovedPayload{AccountID: "joint"}, "run-1.log"); err == nil || !strings.Contains(err.Error(), id+" in run-1.log") {
			t.Errorf("%s: CheckPendingCash = %v, want a refusal naming %s", name, err, id)
		}
	}
}

// settlementEntry is a journalled settlement, by the reconciliation result
// trigger, of the pending difference input left, classified c: risklimit
// names it trigger + ":pending-cash:" + input.
func settlementEntry(t *testing.T, trigger, input, c string) journal.Entry {
	t.Helper()
	cash := event.ReconciliationComponent{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 50000, Observed: 50000}
	action, scope, reasons := event.ReconciliationActionContinue, []string(nil), []string(nil)
	switch c {
	case event.ReconciliationExplained:
		cash.Explained, cash.Explanations = true, []string{"cash-movement:x"}
	case event.ReconciliationMatched:
		cash.Explained = true
	case event.ReconciliationUnverifiable:
		action, reasons = event.ReconciliationActionHalt, []string{"x"}
	case event.ReconciliationPendingCashRead:
		cash.Expected, cash.Residual, action = 100000, -50000, event.ReconciliationActionAlert
	}
	return recorded(t, journal.KindDecision, trigger+":pending-cash:"+input, event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, event.ReconciliationResultPayload{
		AccountID: "joint", ReconciliationID: "morning:2026-10-20", InputID: input, Classification: c, Action: action, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{cash}, ScopeCashComponents: scope, Unverifiable: reasons, Detail: c + ": x",
	})
}

// A pending cash difference is settled only explained (continue) or
// unexplained (degrade, cash scope); a settlement classified any other way
// is a broken group, refused whether or not a starting book is stated (ADR
// 0019, note of 2026-12-25).
func TestOnlyExplainedOrUnexplainedSettlesAPendingDifference(t *testing.T) {
	const log = "run-1.log"
	pending := resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead)
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for _, c := range []string{event.ReconciliationMatched, event.ReconciliationUnverifiable, event.ReconciliationPendingCashRead} {
		settlement := settlementEntry(t, "reconciliation-result:joint:reconciliation:8", "reconciliation:7", c)
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			err := restart.CheckPendingCash([]journal.Entry{pending, settlement}, proposal, log)
			for _, part := range []string{log, settlement.Envelope.ID, "settles a pending cash difference only explained or unexplained", "stop for a person"} {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("CheckPendingCash(settlement %s, book=%t) = %v, want %q", c, startingBook != nil, err, part)
					break
				}
			}
		}
	}
}

// A settlement names an earlier pending difference still open in the same
// log; one that names none is a broken group, refused whether or not a
// starting book is stated (ADR 0019, note of 2026-12-25).
func TestASettlementOfNoOpenPendingRefusesTheFreshRun(t *testing.T) {
	const log = "run-1.log"
	pending := resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead)
	matched := resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationExplained)
	settle := func(trigger string) journal.Entry {
		return settlementEntry(t, "reconciliation-result:joint:"+trigger, "reconciliation:7", event.ReconciliationExplained)
	}
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for name, entries := range map[string][]journal.Entry{
		"missing":                     {settle("reconciliation:8")},
		"never pending":               {matched, settle("reconciliation:8")},
		"already settled":             {pending, settle("reconciliation:8"), settle("reconciliation:8")},
		"already settled later group": {pending, settle("reconciliation:8"), settle("reconciliation:9")},
		"pending later in the log":    {settle("reconciliation:8"), pending},
	} {
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			err := restart.CheckPendingCash(entries, proposal, log)
			for _, part := range []string{log, ":pending-cash:reconciliation:7", "settles no open pending cash difference earlier in this log", "stop for a person"} {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("CheckPendingCash(%s, book=%t) = %v, want %q", name, startingBook != nil, err, part)
					break
				}
			}
		}
	}
}

// A committed account.reconciliation input has exactly its own result after
// it; one with none (a processing failure, a stamp failure that kept a valid
// prefix, or a refusal before marks) leaves the log's pending cash unknown,
// so the approval is refused whether or not a starting book is stated, and
// before any settlement in that group applies (ADR 0019, note of 2026-12-25).
func TestAReconciliationWithNoResultOfItsOwnRefusesTheFreshRun(t *testing.T) {
	const log = "run-1.log"
	input := func(id string) journal.Entry {
		return recorded(t, journal.KindInput, id, event.ReconciliationEventType, event.ReconciliationSchemaVersion, event.ReconciliationPayload{Unreadable: []string{}})
	}
	pending := caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), input("reconciliation:7"))
	settlement := caused(settlementEntry(t, "reconciliation-result:joint:reconciliation:8", "reconciliation:7", event.ReconciliationExplained), input("reconciliation:8"))
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	// The input is read at its recorded version first (ADR 0015).
	if err := restart.CheckPendingCash([]journal.Entry{atVersion(input("reconciliation:8"), 0)}, boostApprovalPayload(false, false), log); err == nil || !strings.Contains(err.Error(), "reconciliation:8 in run-1.log is at schema version 0") {
		t.Errorf("CheckPendingCash(unreadable reconciliation) = %v, want its version refused", err)
	}
	for name, entries := range map[string][]journal.Entry{
		"no emissions":                   {input("reconciliation:8")},
		"settlements without own result": {input("reconciliation:7"), pending, input("reconciliation:8"), settlement},
	} {
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			err := restart.CheckPendingCash(entries, proposal, log)
			for _, part := range []string{log, "reconciliation:8", "has no result of its own", "stop for a person"} {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("CheckPendingCash(%s, book=%t) = %v, want %q", name, startingBook != nil, err, part)
					break
				}
			}
		}
	}
}
