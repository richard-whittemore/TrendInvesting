package restart_test

import (
	"encoding/json"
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
	// A later reading settles the pending difference under risklimit's
	// settlement ID (its own result's ID, ":pending-cash:" and the pending
	// input), never as a second result of the pending input's own.
	result := func(id, input, classification string) journal.Entry {
		return accountResultEntry(t, proposal.AccountID, id, input, classification)
	}
	pendingIn := reconciliationInput(t, "reconciliation:7", settlementTime(9))
	laterIn := reconciliationInput(t, "reconciliation:8", settlementTime(10))
	trigger := "reconciliation-result:" + proposal.AccountID + ":reconciliation:8"
	pending := caused(result("reconciliation-result:"+proposal.AccountID+":reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), pendingIn)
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
			check(settled, []journal.Entry{pendingIn, pending, laterIn, caused(result(trigger+":pending-cash:reconciliation:7", "reconciliation:7", settled), laterIn), caused(result(trigger, "reconciliation:8", event.ReconciliationExplained), laterIn)}, startingBook, "")
		}
		check("unreadable", []journal.Entry{pendingIn, atVersion(pending, 0)}, startingBook, pending.Envelope.ID+" in run-1.log")
	}
	check("pending", []journal.Entry{pendingIn, pending}, nil, "reconciliation morning:2026-10-20 (input reconciliation:7) found -500.00 USD")
	check("pending", []journal.Entry{pendingIn, pending}, book, "")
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
	in := reconciliationInput(t, "reconciliation:7", settlementTime(9))
	pending := []journal.Entry{in, caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), in)}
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
		in7, in8 := reconciliationInput(t, "reconciliation:7", settlementTime(9)), reconciliationInput(t, "reconciliation:8", settlementTime(10))
		entries := []journal.Entry{
			in7, caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), in7),
			in8, caused(resultEntry(t, "reconciliation-result:joint:reconciliation:8:pending-cash:reconciliation:7", "reconciliation:7", settled), in8),
			caused(resultEntry(t, "reconciliation-result:joint:reconciliation:8", "reconciliation:8", event.ReconciliationExplained), in8),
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
	in := reconciliationInput(t, "reconciliation:7", settlementTime(9))
	pending := caused(resultEntry(t, id, "reconciliation:7", event.ReconciliationPendingCashRead), in)
	fractional := edited(t, pending, event.ReconciliationResultFractionalVersion, func(keys map[string]any) { keys["quantity_scale"] = event.FractionalQuantityScale })
	for _, entry := range []journal.Entry{pending, fractional} {
		if end, err := restart.ReadEndState([]journal.Entry{in, entry}, "joint", "run-1.log"); err != nil || len(end.PendingCash) != 1 {
			t.Errorf("version %d: pending %+v, %v; want the one difference", entry.Envelope.SchemaVersion, end.PendingCash, err)
		}
	}
	for name, entry := range map[string]journal.Entry{
		"no version":        edited(t, pending, 0, nil),
		"a later version":   edited(t, pending, event.ReconciliationResultFractionalVersion+1, nil),
		"no classification": edited(t, pending, event.ReconciliationResultSchemaVersion, func(keys map[string]any) { delete(keys, "classification") }),
	} {
		entries := []journal.Entry{in, entry}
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
	case event.ReconciliationUnexplained:
		cash.Expected, cash.Residual, action, scope = 100000, -50000, event.ReconciliationActionDegrade, []string{event.ReconciliationComponentCash}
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
	in7, in8 := reconciliationInput(t, "reconciliation:7", settlementTime(9)), reconciliationInput(t, "reconciliation:8", settlementTime(10))
	pending := caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), in7)
	own := caused(resultEntry(t, "reconciliation-result:joint:reconciliation:8", "reconciliation:8", event.ReconciliationExplained), in8)
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for _, c := range []string{event.ReconciliationMatched, event.ReconciliationUnverifiable, event.ReconciliationPendingCashRead} {
		settlement := caused(settlementEntry(t, "reconciliation-result:joint:reconciliation:8", "reconciliation:7", c), in8)
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			err := restart.CheckPendingCash([]journal.Entry{in7, pending, in8, settlement, own}, proposal, log)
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
	in7 := reconciliationInput(t, "reconciliation:7", settlementTime(9))
	pending := []journal.Entry{in7, caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), in7)}
	matched := []journal.Entry{in7, caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationExplained), in7)}
	// settle is the group of the later input trigger, read at hour h,
	// settling reconciliation:7 once per count before its own result.
	settle := func(trigger string, h, count int) []journal.Entry {
		in := reconciliationInput(t, trigger, settlementTime(h))
		group := []journal.Entry{in}
		for range count {
			group = append(group, caused(settlementEntry(t, "reconciliation-result:joint:"+trigger, "reconciliation:7", event.ReconciliationExplained), in))
		}
		return append(group, caused(resultEntry(t, "reconciliation-result:joint:"+trigger, trigger, event.ReconciliationExplained), in))
	}
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for name, entries := range map[string][]journal.Entry{
		"missing":                     settle("reconciliation:8", 10, 1),
		"never pending":               slices.Concat(matched, settle("reconciliation:8", 10, 1)),
		"already settled":             slices.Concat(pending, settle("reconciliation:8", 10, 2)),
		"already settled later group": slices.Concat(pending, settle("reconciliation:8", 10, 1), settle("reconciliation:9", 11, 1)),
		"pending later in the log":    slices.Concat(settle("reconciliation:8", 10, 1), pending),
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

// reconciliationInput is a journalled account.reconciliation input id, read
// at asOf.
func reconciliationInput(t *testing.T, id string, asOf time.Time) journal.Entry {
	t.Helper()
	return familyInput(t, id, asOf, "morning:2026-10-20")
}

// familyInput is reconciliationInput stating reconciliationID, the ID its
// own result carries (reconcile.Reconcile copies it).
func familyInput(t *testing.T, id string, asOf time.Time, reconciliationID string) journal.Entry {
	t.Helper()
	return recorded(t, journal.KindInput, id, event.ReconciliationEventType, event.ReconciliationSchemaVersion, event.ReconciliationPayload{AccountID: "joint", ReconciliationID: reconciliationID, AsOf: asOf, Unreadable: []string{}})
}

// snapshotInput is a journalled account.snapshot input id, read at asOf,
// stating no settled cash at the version that states it unavailable (a
// Momentum settled-cash snapshot the engine reconciles as a reading).
func snapshotInput(t *testing.T, id string, asOf time.Time) journal.Entry {
	t.Helper()
	return recorded(t, journal.KindInput, id, event.AccountSnapshotEventType, event.AccountSnapshotFractionalUnavailableSettledCashVersion, event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: asOf, NetLiquidation: 1000, Currency: "USD", Positions: []event.AccountPosition{}, QuantityScale: event.FractionalQuantityScale},
		TotalCash:                       1000,
	})
}

// settlementTime is a synthetic reading time, hour h of one morning.
func settlementTime(h int) time.Time {
	return time.Date(2026, time.October, 20, h, 0, 0, 0, time.UTC)
}

// A settlement stands in a later group than the pending it settles, before
// its own group's result, and its group's input is read after the family
// original's pending reading; that input must be readable at its recorded
// version. Otherwise the group is broken, refused whether or not a starting
// book is stated (ADR 0019, note of 2026-12-25; ADR 0015).
func TestASettlementOutOfOrderRefusesTheFreshRun(t *testing.T) {
	const log = "run-1.log"
	pendingIn := reconciliationInput(t, "reconciliation:7", settlementTime(9))
	pending := caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), pendingIn)
	group := func(in journal.Entry, ownFirst bool) []journal.Entry {
		trigger := "reconciliation-result:joint:" + in.Envelope.ID
		settle := caused(settlementEntry(t, trigger, "reconciliation:7", event.ReconciliationExplained), in)
		own := caused(resultEntry(t, trigger, in.Envelope.ID, event.ReconciliationExplained), in)
		if ownFirst {
			return []journal.Entry{in, own, settle}
		}
		return []journal.Entry{in, settle, own}
	}
	later := reconciliationInput(t, "reconciliation:8", settlementTime(10))
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for name, c := range map[string]struct {
		entries []journal.Entry
		want    string
	}{
		"after own result":                        {slices.Concat([]journal.Entry{pendingIn, pending}, group(later, true)), "it stands after its group's own result"},
		"same group as its pending":               {[]journal.Entry{pendingIn, pending, caused(settlementEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationExplained), pendingIn)}, "it stands in the group of the pending difference it settles"},
		"as_of not after, reconciliation trigger": {slices.Concat([]journal.Entry{pendingIn, pending}, group(reconciliationInput(t, "reconciliation:8", settlementTime(9)), false)), "its group's input is not read after the pending reading"},
		"as_of not after, snapshot trigger":       {slices.Concat([]journal.Entry{pendingIn, pending}, group(snapshotInput(t, "snapshot:8", settlementTime(8)), false)), "its group's input is not read after the pending reading"},
		"input unreadable at its version":         {slices.Concat([]journal.Entry{pendingIn, pending}, group(atVersion(later, 0), false)), "reconciliation:8 in run-1.log is at schema version 0"},
	} {
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			err := restart.CheckPendingCash(c.entries, proposal, log)
			for _, part := range []string{log, c.want} {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("CheckPendingCash(%s, book=%t) = %v, want %q", name, startingBook != nil, err, part)
					break
				}
			}
		}
	}
	// The same settlement in order is no bar.
	if err := restart.CheckPendingCash(slices.Concat([]journal.Entry{pendingIn, pending}, group(later, false)), boostApprovalPayload(false, false), log); err != nil {
		t.Errorf("CheckPendingCash(in order) = %v, want nil", err)
	}
}

// family sets a journalled reconciliation result's reconciliation ID and
// repeat_of (the reconciliation ID of the reading that first found it).
func family(t *testing.T, entry journal.Entry, reconciliationID, repeatOf string) journal.Entry {
	t.Helper()
	var p event.ReconciliationResultPayload
	if err := json.Unmarshal(entry.Envelope.Payload, &p); err != nil {
		t.Fatal(err)
	}
	p.ReconciliationID, p.RepeatOf = reconciliationID, repeatOf
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	entry.Envelope.Payload = raw
	return entry
}

// A repeat of a pending difference joins one open original (a pending with
// no repeat_of) by its reconciliation ID, and the family is settled as one:
// the original's settlement, then at once in the same group one settlement
// of each repeat, classified the same, naming the original. A family broken
// any other way is refused whether or not a starting book is stated (ADR
// 0019, note of 2026-12-25).
func TestABrokenRepeatFamilyRefusesTheFreshRun(t *testing.T) {
	const log = "run-1.log"
	// Each reading states the reconciliation ID its own result copies.
	in := func(id string, h int) journal.Entry {
		return familyInput(t, id, settlementTime(h), "r:"+strings.TrimPrefix(id, "reconciliation:"))
	}
	in7, in8, in9, in10 := in("reconciliation:7", 9), in("reconciliation:8", 10), in("reconciliation:9", 11), in("reconciliation:10", 12)
	own := func(input journal.Entry, c, reconciliationID, repeatOf string) journal.Entry {
		id := input.Envelope.ID
		return family(t, caused(resultEntry(t, "reconciliation-result:joint:"+id, id, c), input), reconciliationID, repeatOf)
	}
	settle := func(trigger journal.Entry, pendingInput, c, repeatOf string) journal.Entry {
		return family(t, caused(settlementEntry(t, "reconciliation-result:joint:"+trigger.Envelope.ID, pendingInput, c), trigger), "r:"+trigger.Envelope.ID, repeatOf)
	}
	original := own(in7, event.ReconciliationPendingCashRead, "r:7", "")
	repeat := own(in8, event.ReconciliationPendingCashRead, "r:8", "r:7")
	opened := []journal.Entry{in7, original, in8, repeat}
	explained, unexplained := event.ReconciliationExplained, event.ReconciliationUnexplained
	closing := own(in9, explained, "r:9", "")
	shared := familyInput(t, "reconciliation:8", settlementTime(10), "r:7")
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for name, c := range map[string]struct {
		entries []journal.Entry
		want    string
	}{
		"orphan repeat_of":         {[]journal.Entry{in7, own(in7, event.ReconciliationPendingCashRead, "r:7", "r:6")}, "names no open original pending difference"},
		"repeat of a repeat":       {slices.Concat(opened, []journal.Entry{in9, own(in9, event.ReconciliationPendingCashRead, "r:9", "r:8")}), "names no open original pending difference"},
		"self":                     {[]journal.Entry{in7, own(in7, event.ReconciliationPendingCashRead, "r:7", "r:7")}, "names no open original pending difference"},
		"shared reconciliation ID": {[]journal.Entry{in7, original, shared, own(shared, event.ReconciliationPendingCashRead, "r:7", "")}, "an open pending difference already holds reconciliation ID r:7"},
		"repeat left open":         {slices.Concat(opened, []journal.Entry{in9, settle(in9, "reconciliation:7", explained, ""), closing}), "is not settled with its original"},
		"repeat settled alone":     {slices.Concat(opened, []journal.Entry{in9, settle(in9, "reconciliation:8", explained, "r:7"), closing}), "settles a repeat apart from its original"},
		"repeat in another group": {slices.Concat(opened, []journal.Entry{in9, settle(in9, "reconciliation:7", explained, ""), closing,
			in10, settle(in10, "reconciliation:8", explained, "r:7"), own(in10, explained, "r:10", "")}), "is not settled with its original"},
		"mixed classification":                {slices.Concat(opened, []journal.Entry{in9, settle(in9, "reconciliation:7", explained, ""), settle(in9, "reconciliation:8", unexplained, "r:7"), closing}), "is not settled with its original"},
		"original's settlement repeat_of":     {slices.Concat(opened, []journal.Entry{in9, settle(in9, "reconciliation:7", explained, "r:7"), settle(in9, "reconciliation:8", explained, "r:7"), closing}), "settles an original pending difference and names a repeat_of"},
		"repeat's settlement repeat_of wrong": {slices.Concat(opened, []journal.Entry{in9, settle(in9, "reconciliation:7", explained, ""), settle(in9, "reconciliation:8", explained, "r:8"), closing}), "is not settled with its original"},
	} {
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			err := restart.CheckPendingCash(c.entries, proposal, log)
			for _, part := range []string{log, c.want, "stop for a person"} {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("CheckPendingCash(%s, book=%t) = %v, want %q", name, startingBook != nil, err, part)
					break
				}
			}
		}
	}
	// The family settled as one is no bar.
	whole := slices.Concat(opened, []journal.Entry{in9, settle(in9, "reconciliation:7", explained, ""), settle(in9, "reconciliation:8", explained, "r:7"), closing})
	if err := restart.CheckPendingCash(whole, boostApprovalPayload(false, false), log); err != nil {
		t.Errorf("CheckPendingCash(family settled as one) = %v, want nil", err)
	}
}

// A pending difference settled once, whole, in a valid later group is no
// bar to a fresh run: the pending is gone, and a Degraded scope (with its
// state record, or none when the engine was already Degraded on that scope
// or Halted) is the incident reader's, unchanged. This guards the group
// checks against refusing the engine's own logs (ADR 0019, note of
// 2026-12-25).
func TestAValidSettlementInALaterGroupIsNoBarToAFreshRun(t *testing.T) {
	const log = "run-1.log"
	// Each reading states the reconciliation ID its own result copies.
	in := func(id string, h int) journal.Entry {
		return familyInput(t, id, settlementTime(h), "r:"+strings.TrimPrefix(id, "reconciliation:"))
	}
	own := func(input journal.Entry, c, reconciliationID, repeatOf string) journal.Entry {
		id := input.Envelope.ID
		return family(t, caused(resultEntry(t, "reconciliation-result:joint:"+id, id, c), input), reconciliationID, repeatOf)
	}
	settle := func(trigger journal.Entry, pendingInput, c, repeatOf string) journal.Entry {
		return family(t, caused(settlementEntry(t, "reconciliation-result:joint:"+trigger.Envelope.ID, pendingInput, c), trigger), "r:"+trigger.Envelope.ID, repeatOf)
	}
	pend := func(input journal.Entry, reconciliationID, repeatOf string) journal.Entry {
		return own(input, event.ReconciliationPendingCashRead, reconciliationID, repeatOf)
	}
	in7, in8, in9 := in("reconciliation:7", 9), in("reconciliation:8", 10), in("reconciliation:9", 11)
	explained, unexplained := event.ReconciliationExplained, event.ReconciliationUnexplained
	degraded := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeCashComponents: []string{event.ReconciliationComponentCash}})
	later := func(trigger journal.Entry, settlements ...journal.Entry) []journal.Entry {
		return slices.Concat([]journal.Entry{trigger}, settlements, []journal.Entry{own(trigger, explained, "r:"+strings.TrimPrefix(trigger.Envelope.ID, "reconciliation:"), "")})
	}
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for name, entries := range map[string][]journal.Entry{
		"explained": slices.Concat([]journal.Entry{in7, pend(in7, "r:7", "")}, later(in8, settle(in8, "reconciliation:7", explained, ""))),
		"unexplained with its Degraded state": slices.Concat([]journal.Entry{in7, pend(in7, "r:7", "")},
			[]journal.Entry{in8, settle(in8, "reconciliation:7", unexplained, ""), degraded, own(in8, explained, "r:8", "")}),
		"unexplained already Degraded, no state": slices.Concat([]journal.Entry{degraded, in7, pend(in7, "r:7", "")}, later(in8, settle(in8, "reconciliation:7", unexplained, ""))),
		"unexplained while Halted, no state": slices.Concat([]journal.Entry{engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonReconciliationUnverifiable, Detail: "x"}), in7, pend(in7, "r:7", "")},
			later(in8, settle(in8, "reconciliation:7", unexplained, ""))),
		"repeat family": slices.Concat([]journal.Entry{in7, pend(in7, "r:7", ""), in8, pend(in8, "r:8", "r:7")},
			later(in9, settle(in9, "reconciliation:7", explained, ""), settle(in9, "reconciliation:8", explained, "r:7"))),
		// Original t1, repeat t3, the trigger t2 settles both: the trigger is
		// compared with the original's reading, never the repeat's.
		"repeat read later than the settling input": slices.Concat([]journal.Entry{in("reconciliation:7", 9), pend(in("reconciliation:7", 9), "r:7", ""), in("reconciliation:8", 11), pend(in("reconciliation:8", 11), "r:8", "r:7")},
			later(in("reconciliation:9", 10), settle(in("reconciliation:9", 10), "reconciliation:7", explained, ""), settle(in("reconciliation:9", 10), "reconciliation:8", explained, "r:7"))),
		"repeat read at or before the original": slices.Concat([]journal.Entry{in("reconciliation:7", 9), pend(in("reconciliation:7", 9), "r:7", ""), in("reconciliation:8", 8), pend(in("reconciliation:8", 8), "r:8", "r:7")},
			later(in9, settle(in9, "reconciliation:7", explained, ""), settle(in9, "reconciliation:8", explained, "r:7"))),
		"two pendings in pending order": slices.Concat([]journal.Entry{in7, pend(in7, "r:7", ""), in8, pend(in8, "r:8", "")},
			later(in9, settle(in9, "reconciliation:7", explained, ""), settle(in9, "reconciliation:8", unexplained, ""))),
		"a fill between": slices.Concat([]journal.Entry{in7, pend(in7, "r:7", ""), fillOf(t, "joint-1", "joint")}, later(in8, settle(in8, "reconciliation:7", explained, ""))),
	} {
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			if err := restart.CheckPendingCash(entries, proposal, log); err != nil {
				t.Errorf("CheckPendingCash(%s, book=%t) = %v, want nil", name, startingBook != nil, err)
			}
		}
	}
}

// Results a broker snapshot causes are no bar to a fresh run: a Momentum
// settled-cash snapshot's own snapshot-cash: result, alone or after
// settlements of an earlier pending difference (which settle it like a
// reconciliation's), and a close-snapshot: check. This guards the group
// checks against refusing normal Momentum logs (ADR 0019, note of
// 2026-12-25).
func TestSnapshotCausedReconciliationResultsAreNoBarToAFreshRun(t *testing.T) {
	const log = "run-1.log"
	snap := snapshotInput(t, "snapshot:9", settlementTime(11))
	shaped := func(input journal.Entry, id, inputID, reconciliationID, c string) journal.Entry {
		e := settlementEntry(t, "x", inputID, c)
		e.Envelope.ID = id
		return family(t, caused(e, input), reconciliationID, "")
	}
	cashOwn := shaped(snap, "reconciliation-result:joint:snapshot:9", "snapshot:9", "snapshot-cash:snapshot:9", event.ReconciliationUnverifiable)
	in7 := familyInput(t, "reconciliation:7", settlementTime(9), "r:7")
	pending := []journal.Entry{in7, family(t, caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), in7), "r:7", "")}
	settled := family(t, caused(settlementEntry(t, "reconciliation-result:joint:snapshot:9", "reconciliation:7", event.ReconciliationExplained), snap), "r:7", "")
	closeSnap := snapshotInput(t, "snapshot:10", settlementTime(16))
	closeCheck := shaped(closeSnap, "reconciliation-result:joint:snapshot:10", "snapshot:10", "close-snapshot:snapshot:10", event.ReconciliationMatched)
	in8 := familyInput(t, "reconciliation:8", settlementTime(12), "r:8")
	reconciled := family(t, caused(resultEntry(t, "reconciliation-result:joint:reconciliation:8", "reconciliation:8", event.ReconciliationExplained), in8), "r:8", "")
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for name, entries := range map[string][]journal.Entry{
		"snapshot-cash alone":            {snap, cashOwn},
		"snapshot-cash with settlements": slices.Concat(pending, []journal.Entry{snap, settled, cashOwn}),
		"close-snapshot":                 {closeSnap, closeCheck},
		"mixed log":                      slices.Concat(pending, []journal.Entry{snap, settled, cashOwn, in8, reconciled, closeSnap, closeCheck}),
	} {
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			if err := restart.CheckPendingCash(entries, proposal, log); err != nil {
				t.Errorf("CheckPendingCash(%s, book=%t) = %v, want nil", name, startingBook != nil, err)
			}
		}
	}
}

// A settlement's group input is read whole before its time is compared: one
// absent from the log, at a version this build does not read, undecodable,
// or of a type no reconciliation result stands under refuses, and so does a
// pending difference whose own input is unreadable, and a log ending before
// a family's repeats are settled (ADR 0019, note of 2026-12-25; ADR 0015).
func TestASettlementsReadingIsReadWholeOrTheFreshRunIsRefused(t *testing.T) {
	const log = "run-1.log"
	in7 := familyInput(t, "reconciliation:7", settlementTime(9), "r:7")
	pending := family(t, caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), in7), "r:7", "")
	settled := func(trigger journal.Entry) []journal.Entry {
		id := trigger.Envelope.ID
		return []journal.Entry{trigger, caused(settlementEntry(t, "reconciliation-result:joint:"+id, "reconciliation:7", event.ReconciliationExplained), trigger),
			caused(resultEntry(t, "reconciliation-result:joint:"+id, id, event.ReconciliationExplained), trigger)}
	}
	payload := func(e journal.Entry, raw string) journal.Entry {
		e.Envelope.Payload = []byte(raw)
		return e
	}
	absent := caused(settlementEntry(t, "reconciliation-result:joint:reconciliation:8", "reconciliation:7", event.ReconciliationExplained), reconciliationInput(t, "reconciliation:8", settlementTime(10)))
	in8 := familyInput(t, "reconciliation:8", settlementTime(10), "r:8")
	repeat := family(t, caused(resultEntry(t, "reconciliation-result:joint:reconciliation:8", "reconciliation:8", event.ReconciliationPendingCashRead), in8), "r:8", "r:7")
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for name, c := range map[string]struct {
		entries []journal.Entry
		want    string
	}{
		"settling input absent":         {[]journal.Entry{in7, pending, absent}, "its group's input reconciliation:8 is not in this log"},
		"reconciliation undecodable":    {slices.Concat([]journal.Entry{in7, pending}, settled(payload(in8, `{"account_id":"joint"}`))), "decode reconciliation:8 in run-1.log"},
		"snapshot at an unread version": {slices.Concat([]journal.Entry{in7, pending}, settled(atVersion(snapshotInput(t, "snapshot:8", settlementTime(10)), 0))), "snapshot:8 in run-1.log is at schema version 0"},
		"snapshot undecodable":          {slices.Concat([]journal.Entry{in7, pending}, settled(payload(snapshotInput(t, "snapshot:8", settlementTime(10)), `[]`))), "decode snapshot:8 in run-1.log"},
		"another input type":            {slices.Concat([]journal.Entry{in7, pending}, settled(killSwitchEntry(t, "kill:8", true))), "a reconciliation result stands in the group of a " + event.KillSwitchEventType + " input"},
		"pending input unreadable":      {[]journal.Entry{atVersion(in7, 0), pending}, "reconciliation:7 in run-1.log is at schema version 0"},
		// A snapshot group's settlement of the original is the last record:
		// the repeat it owes is never read.
		"log ends owing a repeat": {[]journal.Entry{in7, pending, in8, repeat, snapshotInput(t, "snapshot:9", settlementTime(11)),
			caused(family(t, settlementEntry(t, "reconciliation-result:joint:snapshot:9", "reconciliation:7", event.ReconciliationExplained), "r:7", ""), snapshotInput(t, "snapshot:9", settlementTime(11)))}, "repeat reconciliation:8 of its family is not settled with its original"},
	} {
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			err := restart.CheckPendingCash(c.entries, proposal, log)
			for _, part := range []string{log, c.want} {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("CheckPendingCash(%s, book=%t) = %v, want %q", name, startingBook != nil, err, part)
					break
				}
			}
		}
	}
}

// A reconciliation input has one result of its own; a second, identical or
// conflicting, in its group or in a later group naming the same input, would
// leave the reader to pick first or last, so the approval is refused
// whether or not a starting book is stated (ADR 0019, note of 2026-12-25).
// In a later snapshot group such a result also names another input than
// its group's, which refuses first.
func TestTwoResultsForOneReconciliationRefuseTheFreshRun(t *testing.T) {
	const log = "run-1.log"
	in := reconciliationInput(t, "reconciliation:7", settlementTime(9))
	laterIn := snapshotInput(t, "snapshot:8", settlementTime(10))
	const id = "reconciliation-result:joint:reconciliation:7"
	own := func(c string) journal.Entry { return caused(resultEntry(t, id, "reconciliation:7", c), in) }
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for name, entries := range map[string][]journal.Entry{
		"identical":               {in, own(event.ReconciliationPendingCashRead), own(event.ReconciliationPendingCashRead)},
		"conflicting":             {in, own(event.ReconciliationPendingCashRead), own(event.ReconciliationExplained)},
		"second in a later group": {in, own(event.ReconciliationExplained), laterIn, caused(resultEntry(t, "reconciliation-result:joint:snapshot:8", "reconciliation:7", event.ReconciliationExplained), laterIn)},
	} {
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			err := restart.CheckPendingCash(entries, proposal, log)
			want := "more than one result of its own"
			if name == "second in a later group" {
				want = "it names input reconciliation:7, not its group's snapshot:8"
			}
			for _, part := range []string{log, "reconciliation:7", want, "stop for a person"} {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("CheckPendingCash(%s, book=%t) = %v, want %q", name, startingBook != nil, err, part)
					break
				}
			}
		}
	}
}

// A reconciliation result stands in the group of the input that caused it,
// under the ID risklimit gives it there: its own result
// reconciliation-result:<account>:<input> naming that input, a settlement
// that ID, ":pending-cash:" and the pending input. A result naming no
// causing input, or one not in the log, or carrying another ID or input, is
// a broken group, refused whether or not a starting book is stated (ADR
// 0019, note of 2026-12-25).
func TestAResultOutsideItsGroupRefusesTheFreshRun(t *testing.T) {
	const log = "run-1.log"
	pendingIn := reconciliationInput(t, "reconciliation:7", settlementTime(9))
	pending := caused(resultEntry(t, "reconciliation-result:joint:reconciliation:7", "reconciliation:7", event.ReconciliationPendingCashRead), pendingIn)
	later := reconciliationInput(t, "reconciliation:8", settlementTime(10))
	settle := func(trigger string) journal.Entry {
		return caused(settlementEntry(t, trigger, "reconciliation:7", event.ReconciliationExplained), later)
	}
	own := func(id, input string) journal.Entry {
		return caused(resultEntry(t, id, input, event.ReconciliationExplained), later)
	}
	uncaused := pending
	uncaused.Envelope.CausationID = ""
	snap := snapshotInput(t, "snapshot:9", settlementTime(11))
	snapOwn := func(id, inputID, reconciliationID, c string) journal.Entry {
		e := settlementEntry(t, "x", inputID, c)
		e.Envelope.ID = id
		return family(t, caused(e, snap), reconciliationID, "")
	}
	settledCash := 900.0
	settledSnap := recorded(t, journal.KindInput, "snapshot:9", event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: settlementTime(11), NetLiquidation: 1000, Currency: "USD", Positions: []event.AccountPosition{}},
		SettledCash:                     &settledCash, TotalCash: 1000,
	})
	positionsSnap := recorded(t, journal.KindInput, "snapshot:9", event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, event.AccountPositionsSnapshotPayload{
		AccountID: "joint", AsOf: settlementTime(11), NetLiquidation: 1000, Currency: "USD", Positions: []event.AccountPosition{},
	})
	undecodableSnap := snapshotInput(t, "snapshot:9", settlementTime(11))
	undecodableSnap.Envelope.Payload = []byte(`[]`)
	kill := killSwitchEntry(t, "kill:1", true)
	book := &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 500, Currency: "USD"}
	for name, c := range map[string]struct {
		entries []journal.Entry
		want    string
	}{
		"no causation":             {[]journal.Entry{uncaused}, "it names no reconciliation input that caused it"},
		"causing input not in log": {[]journal.Entry{pending}, "its group's input reconciliation:7 is not in this log"},
		"own result ID":            {[]journal.Entry{pendingIn, pending, later, own("reconciliation-result:joint:reconciliation:9", "reconciliation:8")}, "its ID is not reconciliation-result:joint:reconciliation:8"},
		"own input_id":             {[]journal.Entry{pendingIn, pending, later, own("reconciliation-result:joint:reconciliation:8", "reconciliation:9")}, "it names input reconciliation:9, not its group's reconciliation:8"},
		"own reconciliation_id":    {[]journal.Entry{pendingIn, pending, later, family(t, own("reconciliation-result:joint:reconciliation:8", "reconciliation:8"), "morning:2026-10-19", "")}, "its reconciliation ID morning:2026-10-19 is not its input's morning:2026-10-20"},
		"settlement result ID":     {[]journal.Entry{pendingIn, pending, later, settle("reconciliation-result:joint:reconciliation:9"), own("reconciliation-result:joint:reconciliation:8", "reconciliation:8")}, "its ID is not reconciliation-result:joint:reconciliation:8:pending-cash:reconciliation:7"},
		"snapshot-cash prefix":     {[]journal.Entry{snap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "cash:snapshot:9", event.ReconciliationUnverifiable)}, "its reconciliation ID cash:snapshot:9 is neither snapshot-cash:snapshot:9 nor close-snapshot:snapshot:9"},
		"snapshot-cash suffix":     {[]journal.Entry{snap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "snapshot-cash:snapshot:8", event.ReconciliationUnverifiable)}, "its reconciliation ID snapshot-cash:snapshot:8 is neither snapshot-cash:snapshot:9 nor close-snapshot:snapshot:9"},
		"close-snapshot suffix":    {[]journal.Entry{snap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "close-snapshot:anchor-1", event.ReconciliationMatched)}, "its reconciliation ID close-snapshot:anchor-1 is neither snapshot-cash:snapshot:9 nor close-snapshot:snapshot:9"},
		"snapshot result ID":       {[]journal.Entry{snap, snapOwn("reconciliation-result:joint:snapshot:8", "snapshot:9", "snapshot-cash:snapshot:9", event.ReconciliationUnverifiable)}, "its ID is not reconciliation-result:joint:snapshot:9"},
		"snapshot input_id":        {[]journal.Entry{snap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:8", "snapshot-cash:snapshot:9", event.ReconciliationUnverifiable)}, "it names input snapshot:8, not its group's snapshot:9"},
		"snapshot states settled":  {[]journal.Entry{settledSnap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "snapshot-cash:snapshot:9", event.ReconciliationUnverifiable)}, "its snapshot states settled cash, which a snapshot-cash: result is never read from"},
		"positions-only snapshot":  {[]journal.Entry{positionsSnap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "snapshot-cash:snapshot:9", event.ReconciliationUnverifiable)}, "its snapshot is not a cash snapshot (account.snapshot version 3)"},
		"snapshot-cash pending":    {[]journal.Entry{snap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "snapshot-cash:snapshot:9", event.ReconciliationPendingCashRead)}, "a snapshot-cash: or close-snapshot: result is never pending-cash-read"},
		"close-snapshot pending":   {[]journal.Entry{snap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "close-snapshot:snapshot:9", event.ReconciliationPendingCashRead)}, "a snapshot-cash: or close-snapshot: result is never pending-cash-read"},
		"shapes (ii) and (iii)":    {[]journal.Entry{snap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "snapshot-cash:snapshot:9", event.ReconciliationUnverifiable), snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "close-snapshot:snapshot:9", event.ReconciliationMatched)}, "its snapshot group holds both a snapshot-cash: and a close-snapshot: result"},
		"close-snapshot settles":   {[]journal.Entry{pendingIn, pending, snap, caused(settlementEntry(t, "reconciliation-result:joint:snapshot:9", "reconciliation:7", event.ReconciliationExplained), snap), snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "close-snapshot:snapshot:9", event.ReconciliationMatched)}, "it settles a pending cash difference in a close-snapshot: group, which settles none"},
		"unrelated input type":     {[]journal.Entry{kill, caused(resultEntry(t, "reconciliation-result:joint:kill:1", "kill:1", event.ReconciliationExplained), kill)}, "a reconciliation result stands in the group of a " + event.KillSwitchEventType + " input"},
	} {
		for _, startingBook := range []*event.StartingBook{nil, book} {
			proposal := boostApprovalPayload(false, false)
			proposal.StartingBook = startingBook
			err := restart.CheckPendingCash(c.entries, proposal, log)
			for _, part := range []string{log, c.want, "stop for a person"} {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("CheckPendingCash(%s, book=%t) = %v, want %q", name, startingBook != nil, err, part)
					break
				}
			}
		}
	}
	// A snapshot-cash: result's snapshot is read whole before its cash is
	// looked at (ADR 0015).
	if err := restart.CheckPendingCash([]journal.Entry{undecodableSnap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "snapshot-cash:snapshot:9", event.ReconciliationUnverifiable)}, boostApprovalPayload(false, false), log); err == nil || !strings.Contains(err.Error(), "decode snapshot:9 in run-1.log") {
		t.Errorf("CheckPendingCash(snapshot undecodable) = %v, want a refusal decoding snapshot:9", err)
	}
	// A snapshot-cash: result's snapshot is validated at its version, as the
	// engine reads it, so a cash-version snapshot stating nothing is refused,
	// never read as one stating no settled cash (ADR 0015).
	emptySnap := snapshotInput(t, "snapshot:9", settlementTime(11))
	emptySnap.Envelope.Payload = []byte(`{}`)
	if err := restart.CheckPendingCash([]journal.Entry{emptySnap, snapOwn("reconciliation-result:joint:snapshot:9", "snapshot:9", "snapshot-cash:snapshot:9", event.ReconciliationUnverifiable)}, boostApprovalPayload(false, false), log); err == nil || !strings.Contains(err.Error(), "snapshot:9 in run-1.log") {
		t.Errorf("CheckPendingCash(snapshot {}) = %v, want a refusal validating snapshot:9", err)
	}
	// A result on another account than the approval names may be a
	// mistyped -account, not a broken log, so its refusal says so first
	// (ADR 0019, note of 2026-12-25).
	other := []journal.Entry{later, caused(accountResultEntry(t, "ira", "reconciliation-result:ira:reconciliation:8", "reconciliation:8", event.ReconciliationExplained), later)}
	for _, startingBook := range []*event.StartingBook{nil, book} {
		proposal := boostApprovalPayload(false, false)
		proposal.StartingBook = startingBook
		err := restart.CheckPendingCash(other, proposal, log)
		for _, part := range []string{log, "its account_id ira is not the account joint the approval names", "check the -account value", "stop for a person"} {
			if err == nil || !strings.Contains(err.Error(), part) {
				t.Errorf("CheckPendingCash(account, book=%t) = %v, want %q", startingBook != nil, err, part)
				break
			}
		}
		if err != nil && strings.Contains(err.Error(), "does not read whole") {
			t.Errorf("CheckPendingCash(account, book=%t) = %v, want no broken-group cause", startingBook != nil, err)
		}
	}
	// The same groups whole are no bar.
	if err := restart.CheckPendingCash([]journal.Entry{pendingIn, pending, later, settle("reconciliation-result:joint:reconciliation:8"), own("reconciliation-result:joint:reconciliation:8", "reconciliation:8")}, boostApprovalPayload(false, false), log); err != nil {
		t.Errorf("CheckPendingCash(whole) = %v, want nil", err)
	}
}
