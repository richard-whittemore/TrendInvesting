package event_test

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

func validOperatorRunApproved() event.OperatorRunApprovedPayload {
	return event.OperatorRunApprovedPayload{
		AccountID:            "joint",
		PreviousLog:          "run-2026-10-16.log",
		PreviousLogFinalHash: "sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		IncidentID:           "",
		ApprovedBy:           "owner",
		ApprovedAt:           time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost:                event.BoostStateInForce{Latched: new(true)},
	}
}

func validOperatorRunApprovedInIncident() event.OperatorRunApprovedPayload {
	p := validOperatorRunApproved()
	p.IncidentInForce = &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateHalted, SaleAttempted: new(true), SaleClientOrderID: "joint-sale-1"}
	return p
}

// TestOperatorRunApprovedValidate: an approval names the account, the
// previous run's durable log by file name and the hash of its last committed
// record, who approved and when; the incident is optional.
func TestOperatorRunApprovedValidate(t *testing.T) {
	v := validOperatorRunApproved()
	if err := v.Validate(); err != nil {
		t.Fatalf("the fixture is invalid: %v", err)
	}
	withIncident := v
	withIncident.IncidentID = "incident-2026-10-16-reconciliation"
	if err := withIncident.Validate(); err != nil {
		t.Errorf("an approval naming an incident: %v", err)
	}
	type P = event.OperatorRunApprovedPayload
	expectInvalid(t, "account", v, func(p *P) { p.AccountID = "" }, "account")
	expectInvalid(t, "previous log", v, func(p *P) { p.PreviousLog = "" }, "previous log")
	expectInvalid(t, "previous log path", v, func(p *P) { p.PreviousLog = "../engines/run.log" }, "file name")
	expectInvalid(t, "previous log dot", v, func(p *P) { p.PreviousLog = ".." }, "file name")
	expectInvalid(t, "hash", v, func(p *P) { p.PreviousLogFinalHash = "" }, "final hash")
	expectInvalid(t, "hash prefix", v, func(p *P) {
		p.PreviousLogFinalHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	}, "final hash")
	expectInvalid(t, "hash short", v, func(p *P) { p.PreviousLogFinalHash = "sha256:0123" }, "final hash")
	expectInvalid(t, "hash upper", v, func(p *P) {
		p.PreviousLogFinalHash = "sha256:0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef"
	}, "final hash")
	expectInvalid(t, "approved by", v, func(p *P) { p.ApprovedBy = "" }, "approved by")
	expectInvalid(t, "approved at", v, func(p *P) { p.ApprovedAt = time.Time{} }, "approved at")
}

// TestAnApprovalStatesBoostsLatchExplicitly: the latch is state a fresh run
// cannot recompute from bars (ADR 0026, point 5), so an approval that does
// not state it is refused; a missing latch is never read as "not latched",
// which would take a boosted account from 1.47 to 0.98 unasked.
func TestAnApprovalStatesBoostsLatchExplicitly(t *testing.T) {
	type P = event.OperatorRunApprovedPayload
	expectInvalid(t, "latch", validOperatorRunApproved(), func(p *P) { p.Boost.Latched = nil }, "latched")
	unlatched := validOperatorRunApproved()
	unlatched.Boost.Latched = new(false)
	if err := unlatched.Validate(); err != nil {
		t.Errorf("an approval stating an unlatched boost: %v", err)
	}
}

// TestAnApprovalCarriesTheIncidentSaleAttempt: a fresh run that continues an
// incident carries the incident's ID and whether its one sale back to 98%
// was attempted (ADR 0019, amended 2026-10-15: one attempt per incident),
// and the attempt's client order ID when one was sent, so the fresh run never
// attempts that sale twice.
func TestAnApprovalCarriesTheIncidentSaleAttempt(t *testing.T) {
	type P = event.OperatorRunApprovedPayload
	v := validOperatorRunApproved()
	for name, in := range map[string]event.IncidentInForce{
		"not attempted":       {IncidentID: "engine-state:joint:1", State: event.EngineStateHalted, SaleAttempted: new(false)},
		"attempted, withheld": {IncidentID: "engine-state:joint:1", State: event.EngineStateHalted, SaleAttempted: new(true)},
		"attempted, sent":     {IncidentID: "engine-state:joint:1", State: event.EngineStateHalted, SaleAttempted: new(true), SaleClientOrderID: "joint-sale-1"},
	} {
		ok := v
		ok.IncidentInForce = &in
		if err := ok.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	in := func(mutate func(*event.IncidentInForce)) func(*P) {
		return func(p *P) {
			i := event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateHalted, SaleAttempted: new(true), SaleClientOrderID: "joint-sale-1"}
			mutate(&i)
			p.IncidentInForce = &i
		}
	}
	expectInvalid(t, "incident id", v, in(func(i *event.IncidentInForce) { i.IncidentID = "" }), "incident in force")
	expectInvalid(t, "sale attempted", v, in(func(i *event.IncidentInForce) { i.SaleAttempted = nil }), "sale attempted")
	expectInvalid(t, "order without attempt", v, in(func(i *event.IncidentInForce) { i.SaleAttempted = new(false) }), "client order")
	expectInvalid(t, "cleared and in force", v, func(p *P) {
		in(func(*event.IncidentInForce) {})(p)
		p.IncidentID = p.IncidentInForce.IncidentID
	}, "clears")
}

// TestAnApprovalStatesTheIncidentsRestrictions: an incident in force carries
// the engine state and scope the previous run ended in, so the fresh run
// resumes in them: "a crash or restart while Degraded or Halted resumes in
// that same state and scope" and leaving either is never automatic (ADR
// 0019, amended 2026-09-24, "The state survives a restart"). Degraded names
// its instruments, strictly ascending; Halted covers the whole account and
// names none; a missing state is refused, never read as Normal.
func TestAnApprovalStatesTheIncidentsRestrictions(t *testing.T) {
	type P = event.OperatorRunApprovedPayload
	v := validOperatorRunApproved()
	for name, in := range map[string]event.IncidentInForce{
		"halted":   {IncidentID: "engine-state:joint:1", State: event.EngineStateHalted, SaleAttempted: new(false)},
		"degraded": {IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"}, SaleAttempted: new(false)},
	} {
		ok := v
		ok.IncidentInForce = &in
		if err := ok.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	in := func(mutate func(*event.IncidentInForce)) func(*P) {
		return func(p *P) {
			i := event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"}, SaleAttempted: new(false)}
			mutate(&i)
			p.IncidentInForce = &i
		}
	}
	expectInvalid(t, "no state", v, in(func(i *event.IncidentInForce) { i.State, i.ScopeInstrumentIDs = "", nil }), "state")
	expectInvalid(t, "normal", v, in(func(i *event.IncidentInForce) { i.State, i.ScopeInstrumentIDs = "normal", nil }), "state")
	expectInvalid(t, "degraded without scope", v, in(func(i *event.IncidentInForce) { i.ScopeInstrumentIDs = nil }), "scope")
	expectInvalid(t, "halted with scope", v, in(func(i *event.IncidentInForce) { i.State = event.EngineStateHalted }), "scope")
	expectInvalid(t, "scope out of order", v, in(func(i *event.IncidentInForce) { i.ScopeInstrumentIDs = []string{"TLT", "SPY"} }), "ascending")
}

// TestDecodeOperatorRunApprovedRequiresEveryKey: the approval file is
// written outside the engine, so a key it leaves out, or one this build does
// not know, is refused rather than read as a zero value: no Boost state, no
// latch, or no statement of the incident in force (null states that there is
// none) is never a default (ADR 0026, point 5; ADR 0019, amended 2026-10-15).
func TestDecodeOperatorRunApprovedRequiresEveryKey(t *testing.T) {
	base := `"account_id":"joint","previous_log":"run-1.log","previous_log_final_hash":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","incident_id":"","approved_by":"owner","approved_at":"2026-10-17T13:00:00Z","starting_book":null`
	accept := []string{
		`{` + base + `,"boost":{"latched":true},"incident_in_force":null}`,
		`{` + base + `,"boost":{"latched":false},"incident_in_force":{"incident_id":"engine-state:joint:1","state":"halted","scope_instrument_ids":[],"scope_cash_components":[],"sale_attempted":false}}`,
		`{` + base + `,"boost":{"latched":false},"incident_in_force":{"incident_id":"engine-state:joint:1","state":"degraded","scope_instrument_ids":["SPY"],"scope_cash_components":[],"sale_attempted":false}}`,
	}
	for _, raw := range accept {
		if _, err := event.DecodeOperatorRunApproved([]byte(raw)); err != nil {
			t.Errorf("DecodeOperatorRunApproved(%s) = %v", raw, err)
		}
	}
	refuse := map[string]string{
		`{` + base + `,"incident_in_force":null}`:                                                                                          "boost",
		`{` + base + `,"boost":{},"incident_in_force":null}`:                                                                               "latched",
		`{` + base + `,"boost":{"latched":null},"incident_in_force":null}`:                                                                 "latched",
		`{` + base + `,"boost":null,"incident_in_force":null}`:                                                                             "boost",
		`{` + base + `,"boost":{"latched":true}}`:                                                                                          "incident_in_force",
		`{` + base + `,"boost":{"latched":true},"incident_in_force":{"incident_id":"x"}}`:                                                  "incident_in_force.sale_attempted",
		`{` + base + `,"boost":{"latched":true},"incident_in_force":{"incident_id":"x","scope_instrument_ids":[],"sale_attempted":false}}`: "incident_in_force.state",
		`{` + base + `,"boost":{"latched":true},"incident_in_force":{"incident_id":"x","state":"degraded","sale_attempted":false}}`:        "incident_in_force.scope_instrument_ids",
		`{` + base + `,"boost":{"latched":true},"incident_in_force":null,"extra":1}`:                                                       "extra",
		`{` + base + `,"boost":{"latched":true},"incident_in_force":5}`:                                                                    "incident_in_force",
		`{` + base + `,"boost":{"latched":true},"incident_in_force":null} {}`:                                                              "one JSON value",
	}
	for raw, want := range refuse {
		if _, err := event.DecodeOperatorRunApproved([]byte(raw)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("DecodeOperatorRunApproved(%s) = %v, want a refusal mentioning %q", raw, err, want)
		}
	}
}

// TestAnApprovalCarriesTheIncidentsCashScope: a Degraded incident's scope can
// cover cash (a reconciliation's unexplained cash difference, ADR 0019,
// amended 2026-09-24), and a fresh run resumes in that same scope, so the
// approval states the cash components beside the instruments, at schema
// version 2: Degraded names instruments or cash components or both, strictly
// ascending; Halted names neither.
func TestAnApprovalCarriesTheIncidentsCashScope(t *testing.T) {
	if event.OperatorRunApprovedSchemaVersion < 2 {
		t.Errorf("OperatorRunApprovedSchemaVersion = %d, want at least 2 once an incident in force states its cash scope", event.OperatorRunApprovedSchemaVersion)
	}
	type P = event.OperatorRunApprovedPayload
	v := validOperatorRunApproved()
	cash := []string{event.ReconciliationComponentCash}
	for name, in := range map[string]event.IncidentInForce{
		"cash alone":          {IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeCashComponents: cash, SaleAttempted: new(false)},
		"instrument and cash": {IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"}, ScopeCashComponents: cash, SaleAttempted: new(false)},
	} {
		ok := v
		ok.IncidentInForce = &in
		if err := ok.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	in := func(mutate func(*event.IncidentInForce)) func(*P) {
		return func(p *P) {
			i := event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeCashComponents: cash, SaleAttempted: new(false)}
			mutate(&i)
			p.IncidentInForce = &i
		}
	}
	expectInvalid(t, "halted with cash", v, in(func(i *event.IncidentInForce) { i.State = event.EngineStateHalted }), "scope")
	expectInvalid(t, "cash out of order", v, in(func(i *event.IncidentInForce) { i.ScopeCashComponents = []string{"total-cash", "dividends"} }), "ascending")

	base := `"account_id":"joint","previous_log":"run-1.log","previous_log_final_hash":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","incident_id":"","approved_by":"owner","approved_at":"2026-10-17T13:00:00Z","boost":{"latched":false}`
	cashOnly := `{` + base + `,"incident_in_force":{"incident_id":"engine-state:joint:1","state":"degraded","scope_instrument_ids":[],"scope_cash_components":["total-cash"],"sale_attempted":false}}`
	// The file states every key of the current version, the starting book
	// (version 3) included.
	current := func(raw string) []byte {
		return []byte(strings.Replace(raw, `"boost"`, `"starting_book":null,"boost"`, 1))
	}
	p, err := event.DecodeOperatorRunApproved(current(cashOnly))
	if err != nil || p.IncidentInForce == nil || len(p.IncidentInForce.ScopeCashComponents) != 1 {
		t.Errorf("DecodeOperatorRunApproved(cash alone) = %+v, %v", p.IncidentInForce, err)
	}
	unstated := `{` + base + `,"incident_in_force":{"incident_id":"engine-state:joint:1","state":"degraded","scope_instrument_ids":["SPY"],"sale_attempted":false}}`
	if _, err := event.DecodeOperatorRunApproved(current(unstated)); err == nil || !strings.Contains(err.Error(), "incident_in_force.scope_cash_components") {
		t.Errorf("an incident in force that does not state its cash scope: %v", err)
	}

	// A version 1 approval recorded by an earlier build could not state a
	// cash scope, so it is read with none; it may not name one.
	if r, err := event.DecodeRecordedOperatorRunApproved([]byte(unstated), 1); err != nil || len(r.IncidentInForce.ScopeCashComponents) != 0 {
		t.Errorf("a version 1 approval: %+v, %v", r.IncidentInForce, err)
	}
	if _, err := event.DecodeRecordedOperatorRunApproved([]byte(cashOnly), 1); err == nil {
		t.Error("a version 1 approval naming a cash scope was read")
	}
	if _, err := event.DecodeRecordedOperatorRunApproved([]byte(cashOnly), 2); err != nil {
		t.Errorf("a version 2 approval: %v", err)
	}
	if _, err := event.DecodeRecordedOperatorRunApproved([]byte(cashOnly), event.OperatorRunApprovedSchemaVersion+1); err == nil || !strings.Contains(err.Error(), "schema version 9") {
		t.Errorf("an approval at an unknown schema version: %v", err)
	}
}

// TestOperatorRunApprovedValidateSchema: an approval is checked against the
// schema version it was recorded at (ADR 0015): version 1 could not state an
// incident's cash scope, so a payload naming one is refused under it; version
// 2 holds it; any other version is refused.
func TestOperatorRunApprovedValidateSchema(t *testing.T) {
	plain := validOperatorRunApprovedInIncident()
	withCash := validOperatorRunApproved()
	withCash.IncidentInForce = &event.IncidentInForce{
		IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded,
		ScopeCashComponents: []string{event.ReconciliationComponentCash}, SaleAttempted: new(false),
	}
	for _, v := range []uint32{1, 2} {
		if err := plain.ValidateSchema(v); err != nil {
			t.Errorf("version %d, no cash scope: %v", v, err)
		}
	}
	if err := withCash.ValidateSchema(2); err != nil {
		t.Errorf("version 2 with a cash scope: %v", err)
	}
	if err := withCash.ValidateSchema(1); err == nil || !strings.Contains(err.Error(), "cash") {
		t.Errorf("version 1 naming a cash scope: %v", err)
	}
	for _, v := range []uint32{0, event.OperatorRunApprovedSchemaVersion + 1} {
		if err := plain.ValidateSchema(v); err == nil || !strings.Contains(err.Error(), "schema version") {
			t.Errorf("version %d: %v", v, err)
		}
	}
	bad := plain
	bad.AccountID = ""
	if err := bad.ValidateSchema(2); err == nil {
		t.Error("an invalid payload passed ValidateSchema")
	}
}

func firstRunApproval() event.OperatorRunApprovedPayload {
	p := validOperatorRunApproved()
	p.PreviousLog, p.PreviousLogFinalHash, p.Boost.Latched = "", "", new(false)
	p.StartingBook = &event.StartingBook{
		Positions: []event.AccountPosition{{InstrumentID: "IEF", Quantity: 3}, {InstrumentID: "SPY", Quantity: 147}},
		TotalCash: -4211.37, Currency: "USD",
	}
	return p
}

// TestAFirstRunsApprovalStatesTheStartingBook: an account's first run has no
// earlier run whose last account snapshot its first reading can be compared
// with, so its approval states the holdings and total cash the owner confirms
// it starts from (schema version 3), and the adapter compares its first
// reading with that, never adopting IBKR's book unchecked (ADR 0019, amended
// 2026-10-18; ADR 0027). A fresh run's approval may state one too, the book
// the owner confirms after a change no fill explains (a transfer, a deposit).
func TestAFirstRunsApprovalStatesTheStartingBook(t *testing.T) {
	if event.OperatorRunApprovedSchemaVersion < 3 {
		t.Fatalf("OperatorRunApprovedSchemaVersion = %d, want 3 or later once an approval states a starting book", event.OperatorRunApprovedSchemaVersion)
	}
	first := firstRunApproval()
	if err := first.Validate(); err != nil {
		t.Fatalf("a first run's approval: %v", err)
	}
	if !first.FirstRun() || validOperatorRunApproved().FirstRun() {
		t.Error("FirstRun names the approval with no previous log")
	}
	stated := validOperatorRunApproved()
	stated.StartingBook = first.StartingBook
	if err := stated.Validate(); err != nil {
		t.Errorf("a fresh run's approval stating the book the owner confirms: %v", err)
	}
	type P = event.OperatorRunApprovedPayload
	book := func(mutate func(*event.StartingBook)) func(*P) {
		return func(p *P) {
			b := *p.StartingBook
			b.Positions = slices.Clone(b.Positions)
			mutate(&b)
			p.StartingBook = &b
		}
	}
	expectInvalid(t, "first run, no book", first, func(p *P) { p.StartingBook = nil }, "previous log is required")
	expectInvalid(t, "first run, a hash", first, func(p *P) { p.PreviousLogFinalHash = validOperatorRunApproved().PreviousLogFinalHash }, "first run")
	expectInvalid(t, "first run, latched", first, func(p *P) { p.Boost.Latched = new(true) }, "latch")
	expectInvalid(t, "first run, an incident cleared", first, func(p *P) { p.IncidentID = "engine-state:joint:1" }, "incident")
	expectInvalid(t, "first run, an incident in force", first, func(p *P) { p.IncidentInForce = validOperatorRunApprovedInIncident().IncidentInForce }, "incident")
	expectInvalid(t, "positions out of order", first, book(func(b *event.StartingBook) { slices.Reverse(b.Positions) }), "ascending")
	expectInvalid(t, "a zero holding", first, book(func(b *event.StartingBook) { b.Positions[0].Quantity = 0 }), "quantity")
	expectInvalid(t, "an unnamed holding", first, book(func(b *event.StartingBook) { b.Positions[0].InstrumentID = "" }), "instrument")
	expectInvalid(t, "cash not finite", first, book(func(b *event.StartingBook) { b.TotalCash = math.NaN() }), "total cash")
	expectInvalid(t, "no currency", first, book(func(b *event.StartingBook) { b.Currency = "" }), "currency")
	expectInvalid(t, "positions null", first, book(func(b *event.StartingBook) { b.Positions = nil }), "positions")

	if err := first.ValidateSchema(2); err == nil || !strings.Contains(err.Error(), "starting book") {
		t.Errorf("version 2 stating a starting book: %v", err)
	}
	if err := first.ValidateSchema(3); err != nil {
		t.Errorf("version 3: %v", err)
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	back, err := event.DecodeOperatorRunApproved(raw)
	if err != nil || back.StartingBook == nil || back.StartingBook.TotalCash != -4211.37 || len(back.StartingBook.Positions) != 2 {
		t.Fatalf("round trip = %+v, %v from %s", back.StartingBook, err, raw)
	}
	// A starting book that does not state its cash is refused, never read
	// as an approved zero balance: an unavailable balance is not zero (ADR
	// 0019), and the book is the owner's to state (ADR 0027, amended
	// 2026-10-18).
	for name, cash := range map[string]string{"omitted": "", "null": `"total_cash":null,`} {
		book := strings.Replace(string(raw), `"total_cash":-4211.37,`, cash, 1)
		if book == string(raw) {
			t.Fatalf("setup: %s holds no total_cash to replace", raw)
		}
		if _, err := event.DecodeOperatorRunApproved([]byte(book)); err == nil || !strings.Contains(err.Error(), "total_cash") {
			t.Errorf("a starting book with its cash %s: %v", name, err)
		}
	}
	var asObject map[string]json.RawMessage
	_ = json.Unmarshal(raw, &asObject)
	asObject["starting_book"] = json.RawMessage(`[]`)
	notABook, _ := json.Marshal(asObject)
	if _, err := event.DecodeOperatorRunApproved(notABook); err == nil || !strings.Contains(err.Error(), "object or null") {
		t.Errorf("a starting book that is no object: %v", err)
	}
	chained, _ := json.Marshal(validOperatorRunApproved())
	if !strings.Contains(string(chained), `"starting_book":null`) {
		t.Errorf("an approval stating no book does not say so: %s", chained)
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(chained, &keys)
	delete(keys, "starting_book")
	unstated, _ := json.Marshal(keys)
	if _, err := event.DecodeOperatorRunApproved(unstated); err == nil || !strings.Contains(err.Error(), "starting_book") {
		t.Errorf("an approval file that does not state starting_book: %v", err)
	}
	if _, err := event.DecodeRecordedOperatorRunApproved(unstated, 2); err != nil {
		t.Errorf("a version 2 approval, which has no starting book: %v", err)
	}
	if _, err := event.DecodeRecordedOperatorRunApproved(chained, 2); err == nil || !strings.Contains(err.Error(), "starting_book") {
		t.Errorf("a version 2 approval stating starting_book: %v", err)
	}
}

// Only a stated zero is a zero balance, including on replay of the first
// schema with a starting book (ADR 0019, ADR 0027 amended 2026-10-18).
func TestApprovalCashUnderflow(t *testing.T) {
	cfg := validTargetWeightConfiguration()
	opening := validEnvelope()
	opening.Type, opening.SchemaVersion, opening.Source = event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), "engine"
	opening.ConfigurationHash, opening.StrategyVersion = event.TargetWeightConfigurationHash(cfg), "boost/"+targetweight.BoostRulesVersion+"+fixture"
	opening.Payload = mustMarshal(t, cfg)
	opening.PayloadHash = event.HashPayload(opening.Payload)
	for token, underflows := range map[string]bool{"1e-400": true, "-1e-400": true, "0": false, "-0.00E-400": false} {
		t.Run(token, func(t *testing.T) {
			in := opening
			in.ID, in.Type, in.Sequence, in.SchemaVersion = "approval", event.OperatorRunApprovedEventType, 2, 3
			in.Payload = []byte(strings.Replace(approvalJSON(t, firstRunApproval()), `"total_cash":-4211.37`, `"total_cash":`+token, 1))
			in.PayloadHash = event.HashPayload(in.Payload)
			h, err := targetweight.New(opening.StrategyVersion, cfg, targetweight.Options{DecideFrom: twSession})
			if err != nil {
				t.Fatal(err)
			}
			h.AwaitApproval()
			engine, err := replay.New(h)
			if err != nil {
				t.Fatal(err)
			}
			a, decodeErr := event.DecodeOperatorRunApproved(in.Payload)
			_, replayErr := engine.Run(t.Context(), []event.Envelope{opening, in})
			if underflows {
				for path, err := range map[string]error{"current": decodeErr, "replay": replayErr} {
					if err == nil || !strings.Contains(err.Error(), "total_cash underflows to zero") {
						t.Errorf("%s: want underflow refusal, got %v", path, err)
					}
				}
			} else if decodeErr != nil || replayErr != nil || a.StartingBook == nil || a.StartingBook.TotalCash != 0 {
				t.Errorf("lost stated zero: book %+v, decode %v, replay %v", a.StartingBook, decodeErr, replayErr)
			}
		})
	}
}

// TestAnApprovalCarriesTheIncidentsRetiredSaleAttempts: from schema version
// 4 an incident in force states how many of its sales were retired as never
// sent, never fewer than none, so the fresh run's next attempt has a client
// order ID of its own; an earlier version cannot state it, and a decoded
// approval may leave it out, as none (ADR 0026, point 2, "Order identity";
// ADR 0015).
func TestAnApprovalCarriesTheIncidentsRetiredSaleAttempts(t *testing.T) {
	if event.OperatorRunApprovedSchemaVersion < 4 {
		t.Fatalf("OperatorRunApprovedSchemaVersion = %d, want at least 4 once an approval states the retired sale attempts", event.OperatorRunApprovedSchemaVersion)
	}
	p := validOperatorRunApprovedInIncident()
	p.IncidentInForce.SaleRetiredAttempts = 2
	if err := p.ValidateSchema(4); err != nil {
		t.Errorf("version 4 stating two retired attempts: %v", err)
	}
	for _, v := range []uint32{2, 3} {
		if err := p.ValidateSchema(v); err == nil || !strings.Contains(err.Error(), "retired") {
			t.Errorf("version %d stating retired attempts: %v", v, err)
		}
	}
	p.IncidentInForce.SaleRetiredAttempts = -1
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "retired") {
		t.Errorf("a negative count of retired attempts: %v", err)
	}
	p.IncidentInForce.SaleRetiredAttempts = 0
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sale_retired_attempts") {
		t.Errorf("none retired is left out: %s", raw)
	}
	if _, err := event.DecodeRecordedOperatorRunApproved(raw, 4); err != nil {
		t.Errorf("a version 4 approval leaving the retired attempts out: %v", err)
	}
}

// validOperatorRunApprovedSettled is an approval carrying an incident in
// force whose sale the adapter settled as never sent.
func validOperatorRunApprovedSettled() event.OperatorRunApprovedPayload {
	p := validOperatorRunApprovedInIncident()
	p.AccountID, p.PreviousLog = "joint", "run-1.log"
	p.IncidentInForce.SaleAttempted, p.IncidentInForce.SaleClientOrderID = new(false), ""
	p.IncidentInForce.SaleRetiredAttempts = 1
	p.IncidentInForce.SaleSettlements = []event.NeverSentSettlement{settledSale()}
	return p
}

// settledSale is the adapter's settlement of the in-incident approval's
// sale, joint-sale-1, as never sent by the run it names.
func settledSale() event.NeverSentSettlement {
	return event.NeverSentSettlement{
		Log: "run-1.log", Run: "operator-run-approved:run-0.log", InputID: "session:1", Evidence: event.NeverSentUnmarked,
		Retirement: event.OrderRetiredPayload{
			AccountID: "joint", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90,
			Reason: event.OrderRetiredByOwnerReason, Detail: "the run ended before the adapter sent it", RetiredBy: "owner",
			RetiredAt: time.Date(2026, time.October, 17, 21, 0, 0, 0, time.UTC),
		},
	}
}

// TestAnApprovalCarriesTheAdaptersSettlementsOfNeverSentSales: from schema
// version 5 an incident in force carries the adapter's settlement of each
// of its sales the previous run released and the adapter never sent, the
// evidence the engine checks against the approved log before it counts the
// sale retired (ADR 0019, amended 2026-10-17, reading 4, as the owner's
// decision of 2026-10-22 reads it). Each must be valid, name the approved
// log and the approval's account, be counted among the retired attempts and
// name its order once; an earlier version cannot state one, and none is left
// out (ADR 0015).
func TestAnApprovalCarriesTheAdaptersSettlementsOfNeverSentSales(t *testing.T) {
	if event.OperatorRunApprovedSchemaVersion < 5 {
		t.Fatalf("OperatorRunApprovedSchemaVersion = %d, want 5 or later once an approval carries the adapter's settlements", event.OperatorRunApprovedSchemaVersion)
	}
	p := validOperatorRunApprovedInIncident()
	p.AccountID, p.PreviousLog = "joint", "run-1.log"
	p.IncidentInForce.SaleAttempted, p.IncidentInForce.SaleClientOrderID = new(false), ""
	p.IncidentInForce.SaleRetiredAttempts = 1
	p.IncidentInForce.SaleSettlements = []event.NeverSentSettlement{settledSale()}
	if err := p.ValidateSchema(5); err != nil {
		t.Fatalf("version 5 carrying a settlement: %v", err)
	}
	if err := p.ValidateSchema(4); err == nil || !strings.Contains(err.Error(), "sale_settlements") {
		t.Errorf("version 4 carrying a settlement: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := event.DecodeOperatorRunApproved(raw); err != nil {
		t.Errorf("decode a version 5 approval carrying a settlement: %v", err)
	}
	for name, c := range map[string]struct {
		change func(*event.OperatorRunApprovedPayload)
		want   string
	}{
		"another log": {func(p *event.OperatorRunApprovedPayload) { p.IncidentInForce.SaleSettlements[0].Log = "run-0.log" }, "run-0.log"},
		"another account": {func(p *event.OperatorRunApprovedPayload) {
			p.IncidentInForce.SaleSettlements[0].Retirement.AccountID = "ira"
		}, "ira"},
		"uncounted": {func(p *event.OperatorRunApprovedPayload) { p.IncidentInForce.SaleRetiredAttempts = 0 }, "retired attempts"},
		"named twice": {func(p *event.OperatorRunApprovedPayload) {
			p.IncidentInForce.SaleSettlements = append(p.IncidentInForce.SaleSettlements, settledSale())
			p.IncidentInForce.SaleRetiredAttempts = 2
		}, "twice"},
		"no evidence": {func(p *event.OperatorRunApprovedPayload) { p.IncidentInForce.SaleSettlements[0].Evidence = "" }, "evidence"},
		"an invalid order": {func(p *event.OperatorRunApprovedPayload) {
			p.IncidentInForce.SaleSettlements[0].Retirement.Quantity = 0
		}, "quantity"},
		"not the owner's": {func(p *event.OperatorRunApprovedPayload) {
			s := &p.IncidentInForce.SaleSettlements[0].Retirement
			s.Reason, s.RetiredBy = event.OrderRetiredSessionOver, event.OrderRetiredByAdapter
		}, "owner"},
		"no releasing input": {func(p *event.OperatorRunApprovedPayload) { p.IncidentInForce.SaleSettlements[0].InputID = "" }, "input"},
	} {
		q := p
		in := *p.IncidentInForce
		in.SaleSettlements = []event.NeverSentSettlement{settledSale()}
		q.IncidentInForce = &in
		c.change(&q)
		if err := q.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Validate = %v, want a refusal saying %q", name, err, c.want)
		}
	}
	p.IncidentInForce.SaleSettlements = nil
	raw, err = json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sale_settlements") {
		t.Errorf("no settlement is left out: %s", raw)
	}
}

// TestAnApprovalCarriesTheIncidentsOrderScope: a Degraded scope can name
// orders as well as instruments and cash ("named cash components and/or
// named instruments or orders"), and a fresh run resumes "in that same state
// and scope" (ADR 0019, amended 2026-09-24), so from schema version 7 the
// incident in force states the orders its scope names, ascending, left out
// when none. An approval recorded at an earlier version could not state
// them: it is still read, with no order scope, and may not name one (ADR
// 0015).
func TestAnApprovalCarriesTheIncidentsOrderScope(t *testing.T) {
	if event.OperatorRunApprovedSchemaVersion < 7 {
		t.Fatalf("OperatorRunApprovedSchemaVersion = %d, want at least 7 once an approval states the incident's order scope", event.OperatorRunApprovedSchemaVersion)
	}
	p := validOperatorRunApprovedInIncident()
	p.IncidentInForce.State = event.EngineStateDegraded
	p.IncidentInForce.ScopeOrderIDs = []string{"tw-1", "tw-2"}
	if err := p.ValidateSchema(7); err != nil {
		t.Errorf("version 7 stating an order scope alone: %v", err)
	}
	for _, v := range []uint32{2, 6} {
		if err := p.ValidateSchema(v); err == nil || !strings.Contains(err.Error(), "scope_order_ids") {
			t.Errorf("version %d stating an order scope: %v", v, err)
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := event.DecodeRecordedOperatorRunApproved(raw, 7); err != nil || !slices.Equal(r.IncidentInForce.ScopeOrderIDs, []string{"tw-1", "tw-2"}) {
		t.Errorf("a version 7 approval naming orders: %+v, %v", r.IncidentInForce, err)
	}
	if _, err := event.DecodeRecordedOperatorRunApproved(raw, 6); err == nil {
		t.Error("a version 6 approval naming an order scope was read")
	}
	p.IncidentInForce.ScopeOrderIDs = []string{"tw-2", "tw-1"}
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "scope order id") {
		t.Errorf("an order scope out of order: %v", err)
	}

	older := validOperatorRunApprovedInIncident()
	older.IncidentInForce.State, older.IncidentInForce.ScopeInstrumentIDs = event.EngineStateDegraded, []string{"SPY"}
	raw, err = json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "scope_order_ids") {
		t.Errorf("no order scope is left out: %s", raw)
	}
	if r, err := event.DecodeRecordedOperatorRunApproved(raw, 6); err != nil || r.IncidentInForce.ScopeOrderIDs != nil {
		t.Errorf("a version 6 approval is read with no order scope: %+v, %v", r.IncidentInForce, err)
	}
}

// TestAnApprovalNamesEachOrdersInstrument: from schema version 8 the
// incident in force states the instrument of each order its scope names,
// and whether an earlier approval left its orders unknown, so a fresh run
// freezes only those orders' instruments ("an affected order freezes its
// instrument", ADR 0019, amended 2026-09-24). Versions 2 to 7 are still
// read, and may state neither (ADR 0015).
func TestAnApprovalNamesEachOrdersInstrument(t *testing.T) {
	if event.OperatorRunApprovedSchemaVersion < 8 {
		t.Errorf("OperatorRunApprovedSchemaVersion = %d, want at least 8 once an approval states an order's instrument", event.OperatorRunApprovedSchemaVersion)
	}
	degraded := func() event.OperatorRunApprovedPayload {
		p := validOperatorRunApprovedInIncident()
		p.IncidentInForce.State, p.IncidentInForce.ScopeOrderIDs = event.EngineStateDegraded, []string{"tw-1", "tw-2"}
		return p
	}
	older := degraded()
	raw, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := event.DecodeRecordedOperatorRunApproved(raw, 7); err != nil || r.IncidentInForce.ScopeOrderInstruments != nil || r.IncidentInForce.OrdersUnknown {
		t.Errorf("a version 7 approval: %+v, %v", r.IncidentInForce, err)
	}
	named, unknown := degraded(), degraded()
	named.IncidentInForce.ScopeOrderInstruments = []event.OrderInstrument{{OrderID: "tw-2", InstrumentID: "SPY"}}
	unknown.IncidentInForce.OrdersUnknown = true
	for key, p := range map[string]event.OperatorRunApprovedPayload{"scope_order_instruments": named, "orders_unknown": unknown} {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := event.DecodeRecordedOperatorRunApproved(raw, 8); err != nil || !reflect.DeepEqual(r.IncidentInForce, p.IncidentInForce) {
			t.Errorf("a version 8 approval stating %s: %+v, %v", key, r.IncidentInForce, err)
		}
		if _, err := event.DecodeRecordedOperatorRunApproved(raw, 7); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("a version 7 approval stating %s: %v", key, err)
		}
	}
	named.IncidentInForce.ScopeOrderInstruments = []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "IEF"}, {OrderID: "tw-1", InstrumentID: "SPY"}}
	if err := named.Validate(); err == nil {
		t.Error("an order naming two instruments was accepted")
	}
	unknown.IncidentInForce.State, unknown.IncidentInForce.ScopeOrderIDs = event.EngineStateHalted, nil
	if err := unknown.Validate(); err == nil {
		t.Error("a halted incident stating its orders unknown was accepted")
	}
}
