package targetweight

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// Use the short lookbacks of momentum_stream_test.go with fractional shares
// (ADR 0026, D7-F). The handler sees only its recorded inputs.
func momentumOpeningConfig() event.TargetWeightConfigurationPayload {
	return event.TargetWeightConfigurationPayload{
		StrategyID: event.TargetWeightStrategyMomentum, AccountID: "DUIRA", Mode: event.TradingModePaper, Adapter: event.AdapterIBKR,
		Momentum: event.MomentumConfiguration{
			Rule: event.MomentumRuleTrend, ListingType: "CS", UniverseSize: 5, MinPrice: 5,
			ScoreLookback: 6, ScoreSkip: 1, VolatilityReturns: 4, TopN: 2, SectorCap: 1,
			InverseVolatility: true, Invested: 0.98, TrendInstrument: "SPY", TrendCloses: 5,
			RiskOffInstrument: "IEF", RiskOffFraction: 0.5, RebalanceBand: 0.25,
			UniverseSource: "fixture-universe", SectorSources: []string{"gics", "screener"},
			UniverseInput: event.UniverseInputBars, MaxUnlabelledShare: 0.20,
		},
		Glide: event.GlideConfiguration{
			Anchors: []event.GlideAnchor{
				{AgeYears: 38, Share: 0}, {AgeYears: 53, Share: 0.308}, {AgeYears: 65, Share: 0.5}, {AgeYears: 72, Share: 0.7},
			},
			RetirementAgeYears: 65,
			BondFunds:          []event.BondFund{{InstrumentID: "IEF", Fraction: 0.5}, {InstrumentID: "SHY", Fraction: 0.5}},
			Birth:              "1995-06",
		},
		Execution: event.ExecutionConfiguration{CashRule: event.CashRuleTotal, ShareQuantity: event.ShareQuantityFractional,
			MaxFeesPerOrder: 1, MaxSnapshotAge: 30},
		Limits: event.MarginLimits{MaxExposure: 1, MaxOrdersPerDecision: 10, MaxOrderFraction: 0.9, PriceBand: 0.05},
	}
}

func momentumOpening(t *testing.T, cfg event.TargetWeightConfigurationPayload, armed bool) (*Handler, *stateWriter) {
	t.Helper()
	h, err := New("momentum/"+MomentumRulesVersion+"+fixture", cfg, Options{DecideFrom: refusalAt})
	if err != nil {
		t.Fatal(err)
	}
	w := WithAccountState(h, MomentumState(h))
	if armed {
		w.AwaitApproval()
	}
	in := reportOf(t, h, "config", event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), cfg)
	in.Source = "engine"
	if out, err := w.Apply(t.Context(), in); err != nil || len(out) != 0 {
		t.Fatalf("configuration: %d decisions, %v", len(out), err)
	}
	return h, w
}

func openingCalendar(t *testing.T, h *Handler) event.Envelope {
	t.Helper()
	in := reportOf(t, h, "calendar", event.SessionCalendarEventType, event.SessionCalendarSchemaVersion,
		event.SessionCalendarPayload{Source: "fixture", Sessions: []string{"2025-01-02", "2025-01-03"}})
	in.Sequence = 2
	return in
}

func checkMomentumStart(t *testing.T, h *Handler, in event.Envelope, out []event.Envelope, disposition string) event.AccountStatePayload {
	t.Helper()
	if disposition == "accepted" {
		if len(out) != 2 || out[0].Type != event.RunApprovalAcceptedEventType || !h.approved {
			t.Fatalf("missing approval acceptance before state: %d decisions", len(out))
		}
		out = out[1:]
	}
	if len(out) != 1 || out[0].Type != event.AccountStateEventType || out[0].ID != "account-state:2" {
		t.Fatalf("want account-state:2, got %d decisions", len(out))
	}
	s, err := event.DecodeAccountState(out[0].Payload, out[0].SchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	start := event.StateStart{ConfigurationInputID: "config", ApprovalDisposition: disposition}
	if disposition == "accepted" {
		start.AcceptedApprovalID = &in.ID
	}
	if !reflect.DeepEqual(s.Start, &start) || s.PreviousStateID != nil ||
		s.InputID != in.ID || s.InputSequence != 2 || s.InputType != in.Type ||
		s.AccountID != h.cfg.AccountID || s.StrategyID != "momentum" {
		t.Fatalf("wrong opening identity or start: %+v", s)
	}
	standing := event.StateStanding{AccountID: h.cfg.AccountID, State: "normal", MarginLevel: "clear",
		ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{},
		ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{}}
	standing.AcceptedApprovalID = start.AcceptedApprovalID
	if !reflect.DeepEqual(s.Standing, []event.StateStanding{standing}) {
		t.Fatalf("standing: %+v", s.Standing)
	}
	cash := event.StateCashAccount{AccountID: h.cfg.AccountID, CashRule: h.cfg.Execution.CashRule}
	if v := h.cfg.Execution.AccountType; v != "" {
		cash.AccountType = &v
	}
	if cash.CashRule == "cash-account" {
		cash.Settlement = &event.StateSettlement{WindowDays: 7, FillIDs: []string{}}
	}
	if !reflect.DeepEqual(s.CashAccount, []event.StateCashAccount{cash}) {
		t.Fatalf("cash: %+v, want %+v", s.CashAccount, cash)
	}
	strategy := event.StateStrategy{Momentum: &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}}
	if !reflect.DeepEqual(s.Strategy, strategy) || !reflect.DeepEqual(s.Releases, []event.StateRelease{}) || !reflect.DeepEqual(s.Sales, []event.StateSale{}) ||
		s.Report != nil || len(s.Orders)+len(s.WorkingSells)+len(s.Fills)+len(s.PendingCash) != 0 {
		t.Fatalf("unexpected activity at opening: %+v", s)
	}
	return s
}

func TestMomentumFirstState(t *testing.T) {
	for _, kind := range []string{"configuration", "account", "boost_shaped", "carried_incident"} {
		t.Run("rejected/"+kind, func(t *testing.T) { checkMomentumRejected(t, kind) })
	}
	t.Run("armed_then_approval", func(t *testing.T) { checkMomentumRejected(t, "calendar") })
	for _, kind := range []string{"no_book", "stated_book", "later_input"} {
		t.Run("carried_refused/"+kind, func(t *testing.T) {
			a := carriedIRAApproval()
			if kind != "stated_book" {
				a.StartingBook = nil
			}
			if kind == "later_input" {
				a.PreviousLogFinalHash = "sha256:" + strings.Repeat("b", 64)
			}
			checkEarlierGroupRefusal(t, a, "carried rebalance")
		})
	}
	t.Run("refused/accepted_first", func(t *testing.T) { checkMomentumApproval(t, openingIRAApproval()) })
	for _, state := range []string{"halted_unscoped", "degraded_scoped"} {
		t.Run("incident_refused/"+state, func(t *testing.T) {
			a := priorIRAApproval()
			a.IncidentInForce = openingIncident(state == "degraded_scoped")
			checkEarlierGroupRefusal(t, a, "restored incident")
		})
	}
	for _, name := range []string{"dry", "dry_cash_account"} {
		t.Run(name, func(t *testing.T) {
			cfg := momentumOpeningConfig()
			cfg.Mode = event.TradingModeDryRun
			if name == "dry_cash_account" {
				cfg.Execution.AccountType, cfg.Execution.CashRule = event.AccountTypeCash, event.CashRuleCashAccount
			}
			h, w := momentumOpening(t, cfg, false)
			in := openingCalendar(t, h)
			out, err := w.Apply(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			checkOpeningBooks(t, checkMomentumStart(t, h, in, out, "dry"), nil)
		})
	}
}

func openingIRAApproval() event.OperatorRunApprovedPayload {
	return event.OperatorRunApprovedPayload{AccountID: "DUIRA", ApprovedBy: "owner", ApprovedAt: refusalAt.Add(-time.Hour + 123456789*time.Nanosecond),
		Momentum: &event.MomentumStateInForce{}, StartingBook: &event.StartingBook{Currency: "USD", TotalCash: 10000, Positions: []event.AccountPosition{}}}
}

func priorIRAApproval() event.OperatorRunApprovedPayload {
	a := openingIRAApproval()
	a.PreviousLog, a.PreviousLogFinalHash = "run-1.log", "sha256:"+strings.Repeat("a", 64)
	return a
}

func openingIncident(scoped bool) *event.IncidentInForce {
	inc := &event.IncidentInForce{IncidentID: "engine-state:DUIRA:1", State: event.EngineStateHalted, SaleAttempted: new(false),
		ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{},
		ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{}}
	if scoped {
		inc.State, inc.OrdersUnknown = event.EngineStateDegraded, true
		inc.ScopeInstrumentIDs = []string{"HHH"}
		inc.ScopeCashComponents = []string{event.ReconciliationComponentCash}
		inc.ScopeOrderIDs = []string{"tw-earlier"}
		inc.ScopeOrderInstruments = []event.OrderInstrument{{OrderID: "tw-earlier", InstrumentID: "ZZZ"}}
	}
	return inc
}

func momentumApprovalInput(t *testing.T, h *Handler, a event.OperatorRunApprovedPayload) event.Envelope {
	t.Helper()
	in := reportOf(t, h, "approval", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, a)
	in.Sequence, in.Source = 2, "engine"
	return in
}

// unestablishedBook is the refusal of every accepted opening: the builder
// does not yet check the book against the handler's accepted-approval record,
// so the opening still stops for a person (ADR 0030 §§1–2).
const unestablishedBook = "cannot establish the accepted approval's starting book"

// The handler accepts the approval, but the opening cannot establish its
// book, so the recorder stops before commit and the start is unusable
// (ADR 0030 §§1–3).
func checkMomentumApproval(t *testing.T, a event.OperatorRunApprovedPayload) {
	t.Helper()
	h, w := momentumOpening(t, momentumOpeningConfig(), true)
	out, err := w.Apply(t.Context(), momentumApprovalInput(t, h, a))
	if !h.approved || len(out) != 1 || out[0].Type != event.RunApprovalAcceptedEventType {
		t.Fatalf("expected accepted approval alone, got %d decisions, %v", len(out), err)
	}
	if !errors.Is(err, errStartingBookUnestablished) || !strings.Contains(err.Error(), unestablishedBook) ||
		!strings.Contains(err.Error(), event.OperatorRunApprovedEventType) {
		t.Fatalf("want unestablished starting book, got %v", err)
	}
	later := openingCalendar(t, h)
	later.Sequence = 3
	if out, err = w.Apply(t.Context(), later); len(out) != 0 || err == nil || !strings.Contains(err.Error(), "no usable starting state") {
		t.Fatalf("calendar after unusable start: %v", err)
	}
}

// acceptedBase applies a in a fresh armed handler without the writer.
func acceptedBase(t *testing.T, a event.OperatorRunApprovedPayload) (*Handler, StateResult) {
	t.Helper()
	h, w := momentumOpening(t, momentumOpeningConfig(), true)
	in := momentumApprovalInput(t, h, a)
	out, err := h.Apply(t.Context(), in)
	if err != nil || !h.approved || len(out) != 1 || out[0].Type != event.RunApprovalAcceptedEventType {
		t.Fatalf("approval not accepted: %d decisions, %v", len(out), err)
	}
	return h, StateResult{Opening: w.opening, Input: in, Decisions: out, ApprovalDisposition: "accepted"}
}

// checkConsistent requires the unfaulted result to reach the last check:
// a dry or refused start builds, and an accepted one is refused only for
// its unestablished book.
func checkConsistent(t *testing.T, h *Handler, r StateResult) {
	t.Helper()
	_, err := MomentumState(h)(r)
	if r.ApprovalDisposition == "accepted" {
		if !errors.Is(err, errStartingBookUnestablished) {
			t.Fatalf("consistent accepted result must reach the book check: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("consistent result must build: %v", err)
	}
}

// The builder does not yet compare the supplied approval with the identity
// the handler retained, so every accepted opening stops, substituted book or
// not (ADR 0030 §§1–2).
func TestMomentumAcceptedOpeningRefusesUnestablishedBook(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(*event.OperatorRunApprovedPayload)
	}{
		{"accepted", func(*event.OperatorRunApprovedPayload) {}},
		{"substituted_cash", func(a *event.OperatorRunApprovedPayload) { a.StartingBook.TotalCash = 20000 }},
		{"substituted_holdings", func(a *event.OperatorRunApprovedPayload) {
			a.StartingBook.Positions = []event.AccountPosition{{InstrumentID: "AAA", Quantity: 2}}
		}},
		{"substituted_cutoff", func(a *event.OperatorRunApprovedPayload) { a.ApprovedAt = a.ApprovedAt.Add(time.Nanosecond) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, r := acceptedBase(t, openingIRAApproval())
			a := openingIRAApproval()
			c.edit(&a)
			in := momentumApprovalInput(t, h, a)
			in.ID = r.Input.ID
			r.Input = in
			s, err := MomentumState(h)(r)
			if !errors.Is(err, errStartingBookUnestablished) || !strings.Contains(err.Error(), unestablishedBook) ||
				!reflect.DeepEqual(s, event.AccountStatePayload{}) {
				t.Fatalf("want unestablished starting book and no state, got %+v, %v", s, err)
			}
		})
	}
}

func TestMomentumBookState(t *testing.T) {
	for _, kind := range []string{"engine_state", "snapshot", "kill_switch", "input_3"} {
		t.Run("refused/"+kind, func(t *testing.T) { checkUnsupportedMomentum(t, kind) })
	}
	t.Run("refused/prior_basis", func(t *testing.T) {
		a := priorIRAApproval()
		a.StartingBook = nil
		checkEarlierGroupRefusal(t, a, "comparison basis")
	})
	for _, kind := range []string{"empty", "holdings_d7f"} {
		t.Run("refused/opening/"+kind, func(t *testing.T) {
			a := openingIRAApproval()
			if kind == "empty" {
				a.StartingBook.TotalCash = 0
			} else {
				a.StartingBook.Positions = []event.AccountPosition{{InstrumentID: "AAA", Quantity: 2}, {InstrumentID: "CCC", Quantity: 5}}
			}
			checkMomentumApproval(t, a)
		})
	}
}

func carriedIRAApproval() event.OperatorRunApprovedPayload {
	a := priorIRAApproval()
	a.Momentum.RebalanceInProgress = &event.RebalanceInProgress{
		DecisionID: "targets-decided:DUIRA:2024-12-31T21:00:00Z", DecisionTime: time.Date(2024, 12, 31, 21, 0, 0, 0, time.UTC),
		Phase: event.RebalancePhaseBuysWorking, ClientOrderIDs: []string{"tw-earlier"}}
	return a
}

// Acceptance is still in the uncommitted prefix. An approval link alone
// cannot identify an earlier group (ADR 0030 §2).
func checkEarlierGroupRefusal(t *testing.T, a event.OperatorRunApprovedPayload, missing string) {
	t.Helper()
	h, w := momentumOpening(t, momentumOpeningConfig(), true)
	out, err := w.Apply(t.Context(), momentumApprovalInput(t, h, a))
	if !h.approved || len(out) != 1 || out[0].Type != event.RunApprovalAcceptedEventType ||
		!reflect.DeepEqual(h.momentum.carried, a.Momentum.RebalanceInProgress) {
		t.Fatalf("expected accepted approval alone, got %d decisions, %v", len(out), err)
	}
	if !errors.Is(err, errEarlierGroupUndecided) || !strings.Contains(err.Error(), missing) ||
		!strings.Contains(err.Error(), event.OperatorRunApprovedEventType) || !strings.Contains(err.Error(), "cannot state a Momentum opening") {
		t.Fatalf("want missing earlier group for %s, got %v", missing, err)
	}
	later := openingCalendar(t, h)
	later.Sequence = 3
	out, err = w.Apply(t.Context(), later)
	if h.prelude || len(out) != 0 || err == nil || !strings.Contains(err.Error(), "no usable starting state") {
		t.Fatalf("calendar after unusable start: %v", err)
	}
}

// Refused facts cannot seed the opening. After an armed calendar refusal
// the writer must stop a late approval before Apply (ADR 0030 §§2–3).
func checkMomentumRejected(t *testing.T, kind string) {
	t.Helper()
	h, w := momentumOpening(t, momentumOpeningConfig(), true)
	a := openingIRAApproval()
	reason := "another configuration"
	switch kind {
	case "account":
		a.AccountID, reason = "DUOTHER", "another account"
	case "boost_shaped":
		a.Momentum, a.Boost.Latched, reason = nil, new(false), "Boost-shaped"
	case "carried_incident":
		a = carriedIRAApproval()
		a.IncidentInForce = openingIncident(true)
	}
	in := momentumApprovalInput(t, h, a)
	switch kind {
	case "configuration", "carried_incident":
		in.ConfigurationHash = event.HashPayload([]byte("other"))
	case "calendar":
		in, reason = openingCalendar(t, h), "before the owner's approval"
	}
	out, err := w.Apply(t.Context(), in)
	if err == nil || !strings.Contains(err.Error(), reason) || h.approved || h.momentum.carried != nil || h.prelude {
		t.Fatalf("wrong rejection: %v", err)
	}
	checkOpeningBooks(t, checkMomentumStart(t, h, in, out, "required-approval-not-accepted"), nil)
	if kind == "calendar" {
		late := momentumApprovalInput(t, h, a)
		late.Sequence = 3
		out, err = w.Apply(t.Context(), late)
		if h.approved || len(out) != 0 || err == nil || !strings.Contains(err.Error(), "no usable starting state") {
			t.Fatalf("late approval: %v", err)
		}
	}
}

// Examples outside the opening allowlist. Each input succeeds at Apply.
// Fatal refusals bypass construction and retain their mark only if encoding,
// writing and synchronization succeed (ADR 0030 §3).
func checkUnsupportedMomentum(t *testing.T, kind string) {
	t.Helper()
	cfg := momentumOpeningConfig()
	cfg.Mode = event.TradingModeDryRun
	h, w := momentumOpening(t, cfg, false)
	var in event.Envelope
	switch kind {
	case "engine_state":
		in = reportOf(t, h, "engine-state:DUIRA:1", event.EngineStateEventType, event.EngineStateScopedVersion,
			event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})
	case "snapshot":
		p := event.AccountCashSnapshotPayload{
			AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
				AccountID: cfg.AccountID, AsOf: refusalAt, Currency: "USD", NetLiquidation: 10000, Positions: []event.AccountPosition{}},
			SettledCash: new(10000.0), TotalCash: 10000}
		in = reportOf(t, h, "snapshot", event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, p)
	case "kill_switch":
		in = reportOf(t, h, "kill", event.KillSwitchEventType, event.KillSwitchSchemaVersion,
			event.KillSwitchPayload{AccountID: cfg.AccountID, AsOf: refusalAt, Engaged: true, Operator: "owner", Detail: "test"})
	case "input_3":
		in = openingCalendar(t, h)
		if _, err := w.Apply(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		in.ID = "calendar-again"
	}
	in.Sequence = 2
	if kind == "input_3" {
		in.Sequence = 3
	}
	build := w.build
	w.build = func(r StateResult) (event.AccountStatePayload, error) {
		if r.Err != nil {
			t.Fatalf("expected successful Apply: %v", r.Err)
		}
		return build(r)
	}
	out, err := w.Apply(t.Context(), in)
	if len(out) != 0 || !errors.Is(err, errUnsupportedOpening) ||
		!strings.Contains(err.Error(), in.Type) || !strings.Contains(err.Error(), "cannot state this input") {
		t.Fatalf("want unsupported %s, got %d decisions, %v", in.Type, len(out), err)
	}
}

// The builder trusts only what the accepted approval says. If what it is
// given disagrees with the handler, it states nothing and does not fall
// back to a partial opening (ADR 0030 §§2–3).
func TestMomentumAcceptedStateRefusesInconsistentResult(t *testing.T) {
	for _, fault := range []string{"no_decision", "unexpected_decision", "extra_decision", "broken_payload"} {
		t.Run(fault, func(t *testing.T) {
			h, r := acceptedBase(t, openingIRAApproval())
			out := r.Decisions
			checkConsistent(t, h, r)
			switch fault {
			case "no_decision":
				r.Decisions = nil
			case "unexpected_decision":
				r.Decisions = []event.Envelope{{ID: "unexpected", Type: event.AccountStateEventType}}
			case "extra_decision":
				r.Decisions = append(append([]event.Envelope{}, out...), event.Envelope{ID: "extra"})
			case "broken_payload":
				r.Input.Payload = nil
			}
			s, err := MomentumState(h)(r)
			if err == nil || !reflect.DeepEqual(s, event.AccountStatePayload{}) {
				t.Fatalf("want refusal and no state, got %+v, %v", s, err)
			}
			if fault != "broken_payload" && !errors.Is(err, errUnsupportedOpening) {
				t.Fatalf("want unsupported opening, got %v", err)
			}
			if fault == "broken_payload" && (errors.Is(err, errUnsupportedOpening) || errors.Is(err, errStartingBookUnestablished)) {
				t.Fatalf("want the decode failure, got %v", err)
			}
		})
	}
}

// Every usable opening belongs to this run down to the build, and every
// stated fact is one recovery can read back: keys checked at every depth,
// USD cash that is not IBKR's unset marker, and an acceptance that names
// this approval (ADR 0030 §§1–4, ADR 0019).
func TestMomentumOpeningRefusesUncheckedFacts(t *testing.T) {
	accepted := acceptedBase
	dry := func(t *testing.T) (*Handler, StateResult) {
		t.Helper()
		cfg := momentumOpeningConfig()
		cfg.Mode = event.TradingModeDryRun
		h, w := momentumOpening(t, cfg, false)
		in := openingCalendar(t, h)
		out, err := h.Apply(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		return h, StateResult{Opening: w.opening, Input: in, Decisions: out, ApprovalDisposition: "dry"}
	}
	refused := func(t *testing.T) (*Handler, StateResult) {
		t.Helper()
		h, w := momentumOpening(t, momentumOpeningConfig(), true)
		in := momentumApprovalInput(t, h, openingIRAApproval())
		in.ConfigurationHash = event.HashPayload([]byte("other"))
		out, err := h.Apply(t.Context(), in)
		if err == nil || h.approved {
			t.Fatal("approval not refused")
		}
		return h, StateResult{Opening: w.opening, Input: in, Decisions: out, Err: err, ApprovalDisposition: "required-approval-not-accepted"}
	}
	book := func(edit func(*event.StartingBook)) func(t *testing.T) (*Handler, StateResult) {
		return func(t *testing.T) (*Handler, StateResult) {
			a := openingIRAApproval()
			edit(a.StartingBook)
			return accepted(t, a)
		}
	}
	acceptance := func(edit func(*event.RunApprovalAcceptedPayload)) func(*StateResult) {
		return func(r *StateResult) {
			d := r.Decisions[0]
			p, err := event.DecodeRunApprovalAccepted(d.Payload, d.SchemaVersion)
			if err != nil {
				panic(err)
			}
			edit(&p)
			raw, err := json.Marshal(p)
			if err != nil {
				panic(err)
			}
			d.Payload, d.PayloadHash = raw, event.HashPayload(raw)
			r.Decisions = []event.Envelope{d}
		}
	}
	// Each ambiguous payload keeps a valid stamp, so only the key check can refuse it.
	rewrite := func(old, replacement string) func(*StateResult) {
		return func(r *StateResult) {
			raw := strings.Replace(string(r.Input.Payload), old, replacement, 1)
			if raw == string(r.Input.Payload) {
				panic("payload lacks " + old)
			}
			r.Input.Payload, r.Input.PayloadHash = []byte(raw), event.HashPayload([]byte(raw))
		}
	}
	calendarRepeat, calendarNested, calendarNonASCII := rewrite(`{`, `{"source":"x",`), rewrite(`{`, `{"x":{"k":1,"k":2},`), rewrite(`{`, `{"ſource":"x",`)
	approvalRepeat := rewrite(`{`, `{"account_id":"DUIRA",`)
	approvalNested := rewrite(`"currency":"USD"`, `"currency":"USD","currency":"USD"`)
	approvalNonASCII := rewrite(`{`, `{"ſtarting_book":null,`)
	foreignHash := func(r *StateResult) { r.Input.ConfigurationHash = event.HashPayload([]byte("other")) }
	foreignBuild := func(r *StateResult) { r.Input.StrategyVersion += "-other" }
	extra := func(r *StateResult) { r.Decisions = append(r.Decisions, event.Envelope{ID: "extra"}) }
	cases := []struct {
		name  string
		base  func(t *testing.T) (*Handler, StateResult)
		fault func(*StateResult)
		want  string
	}{
		{"book/eur", book(func(b *event.StartingBook) { b.Currency = "EUR" }), nil, "USD"},
		{"book/unset_cash", book(func(b *event.StartingBook) { b.TotalCash = 1.7976931348623157e308 }), nil, "unreadable starting cash"},
		{"book/negative_unset_cash", book(func(b *event.StartingBook) { b.TotalCash = -1.7976931348623157e308 }), nil, "unreadable starting cash"},
		{"book/subnormal_cash", book(func(b *event.StartingBook) { b.TotalCash = 5e-324 }), nil, "unreadable starting cash"},
		{"accepted/adapter_source", accepted2(accepted), func(r *StateResult) { r.Input.Source = "adapter" }, "must come from the engine"},
		{"accepted/foreign_hash", accepted2(accepted), foreignHash, "does not match this Momentum handler"},
		{"accepted/foreign_build", accepted2(accepted), foreignBuild, "does not match this Momentum handler"},
		{"accepted/acceptance_account", accepted2(accepted), acceptance(func(p *event.RunApprovalAcceptedPayload) { p.AccountID = "DUOTHER" }), "acceptance does not name this approval"},
		{"accepted/acceptance_id", accepted2(accepted), acceptance(func(p *event.RunApprovalAcceptedPayload) { p.ApprovalID = "other" }), "acceptance does not name this approval"},
		{"accepted/acceptance_sequence", accepted2(accepted), acceptance(func(p *event.RunApprovalAcceptedPayload) { p.ApprovalSequence = 3 }), "acceptance does not name this approval"},
		{"accepted/acceptance_rebalance", accepted2(accepted), acceptance(func(p *event.RunApprovalAcceptedPayload) {
			p.RebalanceInProgress = carriedIRAApproval().Momentum.RebalanceInProgress
		}), "acceptance does not name this approval"},
		{"accepted/acceptance_schema", accepted2(accepted), func(r *StateResult) { r.Decisions[0].SchemaVersion++ }, "schema version"},
		{"dry/foreign_hash", dry, foreignHash, "does not match this Momentum handler"},
		{"dry/foreign_build", dry, foreignBuild, "does not match this Momentum handler"},
		{"accepted/repeated_key", accepted2(accepted), approvalRepeat, "account_id"},
		{"accepted/nested_repeated_key", accepted2(accepted), approvalNested, "currency"},
		{"accepted/non_ascii_key", accepted2(accepted), approvalNonASCII, "starting_book"},
		{"dry/repeated_key", dry, calendarRepeat, "source"},
		{"dry/nested_repeated_key", dry, calendarNested, "x.k"},
		{"dry/non_ascii_key", dry, calendarNonASCII, "outside ASCII"},
		{"dry/extra_decision", dry, extra, "cannot state this input"},
		{"refused/repeated_key", refused, approvalRepeat, "account_id"},
		{"refused/nested_repeated_key", refused, approvalNested, "currency"},
		{"refused/non_ascii_key", refused, approvalNonASCII, "outside ASCII"},
		{"refused/extra_decision", refused, extra, "cannot state this input"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, r := c.base(t)
			if c.fault != nil {
				checkConsistent(t, h, r)
				c.fault(&r)
			}
			s, err := MomentumState(h)(r)
			if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, errStartingBookUnestablished) ||
				!reflect.DeepEqual(s, event.AccountStatePayload{}) {
				t.Fatalf("want refusal %q and no state, got %+v, %v", c.want, s, err)
			}
		})
	}
}

func accepted2(f func(*testing.T, event.OperatorRunApprovedPayload) (*Handler, StateResult)) func(*testing.T) (*Handler, StateResult) {
	return func(t *testing.T) (*Handler, StateResult) { return f(t, openingIRAApproval()) }
}

// Each usable start and each refusal states the gate as the handler left it,
// so the builder refuses any gate evidence an opening cannot name: a switch,
// a reading, an adopted account snapshot, an incident or a carried
// rebalance (ADR 0030 §§2, 4). An accepted start never reaches this check:
// its book is refused first.
func TestMomentumOpeningRefusesGateEvidence(t *testing.T) {
	const reading, earlier = "cannot state switch or reading evidence", "cannot state an incident or carried rebalance"
	bases := []struct {
		name string
		open func(t *testing.T) (*Handler, StateResult)
	}{
		{"dry", func(t *testing.T) (*Handler, StateResult) {
			cfg := momentumOpeningConfig()
			cfg.Mode = event.TradingModeDryRun
			h, w := momentumOpening(t, cfg, false)
			in := openingCalendar(t, h)
			out, err := h.Apply(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			return h, StateResult{Opening: w.opening, Input: in, Decisions: out, ApprovalDisposition: "dry"}
		}},
		{"refused", func(t *testing.T) (*Handler, StateResult) {
			h, w := momentumOpening(t, momentumOpeningConfig(), true)
			in := momentumApprovalInput(t, h, openingIRAApproval())
			in.ConfigurationHash = event.HashPayload([]byte("other"))
			out, err := h.Apply(t.Context(), in)
			if err == nil || h.approved {
				t.Fatal("approval not refused")
			}
			return h, StateResult{Opening: w.opening, Input: in, Decisions: out, Err: err, ApprovalDisposition: "required-approval-not-accepted"}
		}},
	}
	faults := []struct {
		name, want string
		inject     func(t *testing.T, h *Handler)
	}{
		{"prior_switch", reading, func(t *testing.T, h *Handler) {
			if err := h.gate.SetKillSwitch("off", event.KillSwitchPayload{AccountID: h.cfg.AccountID, AsOf: refusalAt, Operator: "owner", Detail: "off"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"engaged_switch", reading, func(t *testing.T, h *Handler) {
			if err := h.gate.SetKillSwitch("on", event.KillSwitchPayload{AccountID: h.cfg.AccountID, AsOf: refusalAt, Engaged: true, Operator: "owner", Detail: "on"}); err != nil {
				t.Fatal(err)
			}
		}},
		// The IRA refuses margin readings (ADR 0026 point 6). Substitute a
		// synthetic margin gate whose only evidence is a clear reading.
		{"margin_reading", reading, func(t *testing.T, h *Handler) {
			limits := h.cfg.Limits
			limits.ExcessLiquidityWarning, limits.ExcessLiquidityUrgent, limits.ExcessLiquidityStaleMinutes = 0.4, 0.2, 30
			g, err := risklimit.NewGate(h.cfg.AccountID, limits, h.cfg.Mode, time.Duration(h.cfg.Execution.MaxSnapshotAge)*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			_, err = g.ObserveMarginReading("reading", event.MarginReadingPayload{
				AccountID: h.cfg.AccountID, AsOf: refusalAt, Currency: "USD", NetLiquidation: 10000, ExcessLiquidity: 9000,
			})
			if err != nil || !g.HasMarginReading() || !reflect.DeepEqual(g.StandingSnapshot(), h.gate.StandingSnapshot()) {
				t.Fatalf("expected a margin reading alone: %v", err)
			}
			h.gate = g
		}},
		{"broker_reading", reading, func(t *testing.T, h *Handler) {
			if _, err := h.gate.ObserveBroker("reading", event.BrokerSnapshotPayload{
				AccountID: h.cfg.AccountID, AsOf: refusalAt, NetLiquidation: 10000, ExcessLiquidity: 100, QuantityScale: event.FractionalQuantityScale,
				Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, Unreadable: []string{},
			}); err != nil {
				t.Fatal(err)
			}
		}},
		// The handler sizes from the snapshot it adopted, and the gate's
		// first book leaves it Normal with no reading (ADR 0030 §2).
		{"account_snapshot", reading, func(_ *testing.T, h *Handler) {
			h.momentum.snapshot = &event.AccountCashSnapshotPayload{
				AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
					AccountID: h.cfg.AccountID, AsOf: refusalAt, Currency: "USD", NetLiquidation: 10000, Positions: []event.AccountPosition{}},
				SettledCash: new(10000.0), TotalCash: 10000}
		}},
		{"incident", earlier, func(t *testing.T, h *Handler) {
			if err := h.gate.RestoreIncident(*openingIncident(true)); err != nil {
				t.Fatal(err)
			}
		}},
		{"halted_without_incident", earlier, func(t *testing.T, h *Handler) {
			if err := h.gate.RestoreIncidentState("", event.EngineStateHalted, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if g := h.gate.StandingSnapshot(); g.State != event.EngineStateHalted || g.IncidentID != "" {
				t.Fatal("expected a halt without an incident ID")
			}
		}},
		{"carried", earlier, func(_ *testing.T, h *Handler) { h.momentum.carried = carriedIRAApproval().Momentum.RebalanceInProgress }},
	}
	for _, base := range bases {
		for _, f := range faults {
			t.Run(base.name+"/"+f.name, func(t *testing.T) {
				h, r := base.open(t)
				checkConsistent(t, h, r)
				f.inject(t, h)
				s, err := MomentumState(h)(r)
				if err == nil || !strings.Contains(err.Error(), f.want) || (f.want == earlier) != errors.Is(err, errEarlierGroupUndecided) ||
					!reflect.DeepEqual(s, event.AccountStatePayload{}) {
					t.Fatalf("want refusal %q and no state, got %+v, %v", f.want, s, err)
				}
			})
		}
	}
}

// The approval the builder decodes must be the one the handler accepted:
// this account, Momentum-shaped, carrying the rebalance the handler and the
// acceptance carry. The acceptance must be this handler's own decision
// (ADR 0030 §§1–3).
func TestMomentumAcceptedStateRefusesForeignFacts(t *testing.T) {
	approval := func(edit func(*event.OperatorRunApprovedPayload)) func(*testing.T, *Handler, *StateResult) {
		return func(t *testing.T, h *Handler, r *StateResult) {
			a := openingIRAApproval()
			edit(&a)
			in := momentumApprovalInput(t, h, a)
			in.ID = r.Input.ID
			r.Input = in
		}
	}
	stamp := func(edit func(*event.Envelope)) func(*testing.T, *Handler, *StateResult) {
		return func(_ *testing.T, _ *Handler, r *StateResult) {
			d := r.Decisions[0]
			edit(&d)
			r.Decisions = []event.Envelope{d}
		}
	}
	for _, c := range []struct {
		name, want string
		fault      func(*testing.T, *Handler, *StateResult)
	}{
		{"approval/account", "approval does not match this Momentum handler", approval(func(a *event.OperatorRunApprovedPayload) { a.AccountID = "DUOTHER" })},
		{"approval/boost_shaped", "approval does not match this Momentum handler", approval(func(a *event.OperatorRunApprovedPayload) {
			a.Momentum, a.Boost.Latched = nil, new(false)
		})},
		{"approval/carried", "approval does not match this Momentum handler", approval(func(a *event.OperatorRunApprovedPayload) {
			*a = carriedIRAApproval()
		})},
		{"acceptance/hash", "acceptance is not this handler's", stamp(func(d *event.Envelope) { d.ConfigurationHash = event.HashPayload([]byte("other")) })},
		{"acceptance/build", "acceptance is not this handler's", stamp(func(d *event.Envelope) { d.StrategyVersion += "-other" })},
		{"acceptance/source", "acceptance is not this handler's", stamp(func(d *event.Envelope) { d.Source = "engine" })},
		// The handler names its acceptance after the approval and stamps it
		// with the approval's instants, which replay compares (ADR 0030 §§1, 3).
		{"acceptance/id", "acceptance is not this handler's", stamp(func(d *event.Envelope) { d.ID = "run-approval-accepted:other" })},
		{"acceptance/event_time", "acceptance is not this handler's", stamp(func(d *event.Envelope) { d.EventTime = d.EventTime.Add(time.Nanosecond) })},
		{"acceptance/recorded_at", "acceptance is not this handler's", stamp(func(d *event.Envelope) { d.RecordedAt = d.RecordedAt.Add(time.Nanosecond) })},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, r := acceptedBase(t, openingIRAApproval())
			checkConsistent(t, h, r)
			c.fault(t, h, &r)
			s, err := MomentumState(h)(r)
			if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, errStartingBookUnestablished) ||
				!reflect.DeepEqual(s, event.AccountStatePayload{}) {
				t.Fatalf("want refusal %q and no state, got %+v, %v", c.want, s, err)
			}
		})
	}
}
