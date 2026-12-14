package restart_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// engineStateEntry is a recorded strategy.engine.state decision.
func engineStateEntry(t *testing.T, p event.EngineStatePayload) journal.Entry {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return journal.Entry{Kind: journal.KindDecision, Envelope: event.Envelope{
		ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion, Payload: raw,
	}}
}

// TestAnApprovalNeverLoosensThePreviousRunsState: the previous log's
// strategy.engine.state records are the evidence of the state it ended in,
// and a fresh run resumes in that state and scope; leaving Degraded or
// Halted is never automatic (ADR 0019, amended 2026-09-24, "The state
// survives a restart"). So an approval of a run that ended Degraded or
// Halted either clears the incident by its ID (ADR 0019's recovery
// procedure) or carries it in force at least as tight as it ended.
func TestAnApprovalNeverLoosensThePreviousRunsState(t *testing.T) {
	degraded := func(ids ...string) journal.Entry {
		return engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x", ScopeInstrumentIDs: ids})
	}
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	inForce := func(state string, ids ...string) *event.IncidentInForce {
		return &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: state, ScopeInstrumentIDs: ids, SaleAttempted: new(false)}
	}
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		clears  string
		in      *event.IncidentInForce
		refusal string
	}{
		{"normal, none in force", nil, "", nil, ""},
		{"degraded, cleared", []journal.Entry{degraded("SPY")}, "engine-state:joint:1", nil, ""},
		{"degraded, carried", []journal.Entry{degraded("SPY")}, "", inForce(event.EngineStateDegraded, "SPY"), ""},
		{"degraded, carried halted", []journal.Entry{degraded("SPY")}, "", inForce(event.EngineStateHalted), ""},
		{"degraded, scopes merged", []journal.Entry{degraded("SPY"), degraded("TLT")}, "", inForce(event.EngineStateDegraded, "SPY", "TLT"), ""},
		{"halted after degraded, carried", []journal.Entry{degraded("SPY"), halted}, "", inForce(event.EngineStateHalted), ""},
		{"degraded, dropped", []journal.Entry{degraded("SPY")}, "", nil, "ended degraded"},
		{"halted, dropped", []journal.Entry{halted}, "", nil, "ended halted"},
		{"halted, carried degraded", []journal.Entry{halted}, "", inForce(event.EngineStateDegraded, "SPY"), "ended halted"},
		{"degraded, scope narrowed", []journal.Entry{degraded("SPY"), degraded("TLT")}, "", inForce(event.EngineStateDegraded, "SPY"), "TLT"},
		{"degraded, another incident cleared", []journal.Entry{degraded("SPY")}, "incident-9", nil, "engine-state:joint:1"},
		{"halted, another incident cleared", []journal.Entry{halted}, "incident-9", nil, "engine-state:joint:1"},
		{"halted, carried under another id", []journal.Entry{halted}, "", otherIncident(event.EngineStateHalted), "engine-state:joint:1"},
		{"normal, an incident cleared", nil, "incident-9", nil, "no incident"},
		{"normal, an incident carried in force", nil, "", otherIncident(event.EngineStateHalted), "no incident"},
		{"normal, the would-be ID carried in force", nil, "", inForce(event.EngineStateDegraded, "SPY"), "no incident"},
	} {
		approval := event.OperatorRunApprovedPayload{IncidentID: c.clears, IncidentInForce: c.in}
		err := restart.CheckIncidentInForce(c.entries, approval, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal saying %q", c.name, err, c.refusal)
		}
	}
}

// otherIncident is an incident in force under an ID the logs in these
// tests never record.
func otherIncident(state string, ids ...string) *event.IncidentInForce {
	return &event.IncidentInForce{IncidentID: "engine-state:joint:9", State: state, ScopeInstrumentIDs: ids, SaleAttempted: new(false)}
}

// approvalEntry is a recorded operator.run.approved input.
func approvalEntry(t *testing.T, p event.OperatorRunApprovedPayload) journal.Entry {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{
		ID: "operator-run-approved:x", Type: event.OperatorRunApprovedEventType, SchemaVersion: event.OperatorRunApprovedSchemaVersion, Payload: raw,
	}}
}

// TestAnInheritedIncidentSurvivesARunThatRecordsNoStateChange: a fresh run
// restores the incident its approval carries in force without recording a
// strategy.engine.state decision, and refusing orders while held records
// none either, so the approved log's own approval is evidence of the state
// it ended in. An approval of that log must clear the incident or carry it
// at least as tight; leaving Degraded or Halted is never automatic (ADR
// 0019, amended 2026-09-24, "The state survives a restart").
func TestAnInheritedIncidentSurvivesARunThatRecordsNoStateChange(t *testing.T) {
	inForce := func(state string, ids ...string) *event.IncidentInForce {
		return &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: state, ScopeInstrumentIDs: ids, SaleAttempted: new(false)}
	}
	inherited := func(in *event.IncidentInForce) journal.Entry {
		return approvalEntry(t, event.OperatorRunApprovedPayload{
			AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
			ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
			Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: in,
		})
	}
	degradedTLT := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x", ScopeInstrumentIDs: []string{"TLT"}})
	degradedTLT.Envelope.ID = "engine-state:joint:2"
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		clears  string
		in      *event.IncidentInForce
		refusal string
	}{
		{"inherited none", []journal.Entry{inherited(nil)}, "", nil, ""},
		{"inherited halted, dropped", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "", nil, "ended halted"},
		{"inherited halted, carried degraded", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "", inForce(event.EngineStateDegraded, "SPY"), "ended halted"},
		{"inherited halted, carried", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "", inForce(event.EngineStateHalted), ""},
		{"inherited halted, cleared", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "engine-state:joint:1", nil, ""},
		{"inherited degraded, dropped", []journal.Entry{inherited(inForce(event.EngineStateDegraded, "SPY"))}, "", nil, "ended degraded"},
		{"inherited degraded, widened later", []journal.Entry{inherited(inForce(event.EngineStateDegraded, "SPY")), degradedTLT}, "", inForce(event.EngineStateDegraded, "TLT"), "SPY"},
		{"inherited degraded, widened later, carried", []journal.Entry{inherited(inForce(event.EngineStateDegraded, "SPY")), degradedTLT}, "", inForce(event.EngineStateDegraded, "SPY", "TLT"), ""},
		{"inherited halted, degraded later", []journal.Entry{inherited(inForce(event.EngineStateHalted)), degradedTLT}, "", inForce(event.EngineStateDegraded, "TLT"), "ended halted"},
		{"inherited halted, another incident cleared", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "engine-state:joint:9", nil, "engine-state:joint:1"},
		{"inherited degraded, widened later, the later record cleared", []journal.Entry{inherited(inForce(event.EngineStateDegraded, "SPY")), degradedTLT}, "engine-state:joint:2", nil, "engine-state:joint:1"},
	} {
		approval := event.OperatorRunApprovedPayload{IncidentID: c.clears, IncidentInForce: c.in}
		err := restart.CheckIncidentInForce(c.entries, approval, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal saying %q", c.name, err, c.refusal)
		}
	}
}

// TestAnUndecodableRecordRefusesTheIncidentCheck: the approved log's own
// approval and its strategy.engine.state decisions are the evidence of the
// state it ended in, so one that cannot be decoded refuses the approval
// rather than being read as Normal (ADR 0019, amended 2026-09-24, "The
// state survives a restart").
func TestAnUndecodableRecordRefusesTheIncidentCheck(t *testing.T) {
	brokenApproval := approvalEntry(t, event.OperatorRunApprovedPayload{})
	brokenApproval.Envelope.Payload = json.RawMessage(`{}`)
	brokenState := engineStateEntry(t, event.EngineStatePayload{})
	brokenState.Envelope.Payload = json.RawMessage(`not json`)
	for name, entry := range map[string]journal.Entry{"approval": brokenApproval, "engine state": brokenState} {
		err := restart.CheckIncidentInForce([]journal.Entry{entry}, event.OperatorRunApprovedPayload{}, "run-1.log")
		if err == nil || !strings.Contains(err.Error(), entry.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal naming %s in run-1.log", name, err, entry.Envelope.ID)
		}
	}
}

// TestAnApprovalNeverDropsTheCashScope: a reconciliation's unexplained cash
// Degrades the account on its cash, which blocks buys, and a fresh run
// resumes in that same scope (ADR 0019, amended 2026-09-24, "The state
// survives a restart"), so an approval carrying the incident Degraded must
// name the cash scope the log ended in, whether the log recorded it or
// inherited it from its own approval; one recorded by an earlier build, at
// schema version 1, could carry none.
func TestAnApprovalNeverDropsTheCashScope(t *testing.T) {
	cash := []string{event.ReconciliationComponentCash}
	degraded := func(ids, cashScope []string) journal.Entry {
		return engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeInstrumentIDs: ids, ScopeCashComponents: cashScope})
	}
	inForce := func(ids, cashScope []string) *event.IncidentInForce {
		return &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: ids, ScopeCashComponents: cashScope, SaleAttempted: new(false)}
	}
	inherited := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: inForce(nil, cash),
	})
	version1 := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: inForce([]string{"SPY"}, nil),
	})
	var keys map[string]json.RawMessage
	var incident map[string]json.RawMessage
	if err := json.Unmarshal(version1.Envelope.Payload, &keys); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(keys["incident_in_force"], &incident); err != nil {
		t.Fatal(err)
	}
	delete(incident, "scope_cash_components")
	delete(keys, "starting_book") // version 3's
	var err error
	if keys["incident_in_force"], err = json.Marshal(incident); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	version1.Envelope.Payload, version1.Envelope.SchemaVersion = raw, 1
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		in      *event.IncidentInForce
		refusal string
	}{
		{"cash recorded, carried", []journal.Entry{degraded(nil, cash)}, inForce(nil, cash), ""},
		{"cash recorded, dropped", []journal.Entry{degraded(nil, cash)}, inForce([]string{"SPY"}, nil), "total-cash"},
		{"instrument and cash recorded, cash dropped", []journal.Entry{degraded([]string{"SPY"}, cash)}, inForce([]string{"SPY"}, nil), "total-cash"},
		{"cash inherited, dropped", []journal.Entry{inherited}, inForce([]string{"SPY"}, nil), "total-cash"},
		{"cash inherited, carried", []journal.Entry{inherited}, inForce(nil, cash), ""},
		{"version 1 inherited, carried", []journal.Entry{version1}, inForce([]string{"SPY"}, nil), ""},
	} {
		err := restart.CheckIncidentInForce(c.entries, event.OperatorRunApprovedPayload{IncidentInForce: c.in}, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal saying %q", c.name, err, c.refusal)
		}
	}
}

// TestAnApprovalNeverDropsAnIncidentsOrders: a Degraded scope can name
// orders, and "an affected order freezes its instrument" (ADR 0019, amended
// 2026-09-24); a restart resumes "in that same state and scope", so an
// approval carrying the incident in force names at least the orders the log
// ended with, whether a strategy.engine.state record or the log's own
// approval named them, and one that drops an order is refused.
func TestAnApprovalNeverDropsAnIncidentsOrders(t *testing.T) {
	recorded := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x", ScopeInstrumentIDs: []string{"SPY"}, ScopeOrderIDs: []string{"tw-1"}})
	inForce := func(orders ...string) *event.IncidentInForce {
		return &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"}, ScopeOrderIDs: orders, SaleAttempted: new(false)}
	}
	inherited := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: inForce("tw-1"),
	})
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		in      *event.IncidentInForce
		refusal string
	}{
		{"recorded, carried", []journal.Entry{recorded}, inForce("tw-1"), ""},
		{"recorded, widened", []journal.Entry{recorded}, inForce("tw-1", "tw-2"), ""},
		{"recorded, dropped", []journal.Entry{recorded}, inForce(), "tw-1"},
		{"inherited, carried", []journal.Entry{inherited}, inForce("tw-1"), ""},
		{"inherited, dropped", []journal.Entry{inherited}, inForce(), "tw-1"},
	} {
		err := restart.CheckIncidentInForce(c.entries, event.OperatorRunApprovedPayload{IncidentInForce: c.in}, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal naming %q", c.name, err, c.refusal)
		}
	}
}
