package targetweight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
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
	h, w, in := newMomentumOpening(t, cfg, armed)
	if out, err := w.Apply(t.Context(), in); err != nil || len(out) != 0 {
		t.Fatalf("configuration: %d decisions, %v", len(out), err)
	}
	return h, w
}

func newMomentumOpening(t *testing.T, cfg event.TargetWeightConfigurationPayload, armed bool) (*Handler, *stateWriter, event.Envelope) {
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
	return h, w, in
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
	t.Run("accepted_first", func(t *testing.T) { checkMomentumApproval(t, openingIRAApproval()) })
	for _, state := range []string{"halted_unscoped", "degraded_scoped"} {
		t.Run("incident_refused/"+state, func(t *testing.T) {
			a := priorIRAApproval()
			a.IncidentInForce = openingIncident(state == "degraded_scoped")
			checkEarlierGroupRefusal(t, a, "restored incident")
		})
	}
	for _, name := range []string{"dry", "dry_cash_account"} {
		t.Run(name, func(t *testing.T) { checkMomentumDry(t, name) })
	}
}

func checkMomentumDry(t *testing.T, kind string) []event.Envelope {
	t.Helper()
	cfg := momentumOpeningConfig()
	cfg.Mode = event.TradingModeDryRun
	if kind == "dry_cash_account" {
		cfg.Execution.AccountType, cfg.Execution.CashRule = event.AccountTypeCash, event.CashRuleCashAccount
	}
	h, w := momentumOpening(t, cfg, false)
	in := openingCalendar(t, h)
	out, err := w.Apply(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	checkOpeningBooks(t, checkMomentumStart(t, h, in, out, "dry"), nil)
	return out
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

func checkMomentumApproval(t *testing.T, a event.OperatorRunApprovedPayload) {
	t.Helper()
	h, w := momentumOpening(t, momentumOpeningConfig(), true)
	in := momentumApprovalInput(t, h, a)
	out, err := w.Apply(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	checkOpeningBooks(t, checkMomentumStart(t, h, in, out, "accepted"), &a)
}

// An accepted book in another run must leave dry and refused openings
// byte-for-byte unchanged, even under the same account and input IDs (ADR 0030 §2).
func TestMomentumOpeningBytesWithoutApproval(t *testing.T) {
	for _, kind := range []string{"dry", "dry_cash_account", "refused"} {
		t.Run(kind, func(t *testing.T) {
			open := func() []byte {
				t.Helper()
				var out []event.Envelope
				if kind == "refused" {
					out = checkMomentumRejected(t, "configuration")
				} else {
					out = checkMomentumDry(t, kind)
				}
				raw, err := json.Marshal(out)
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			before := open()
			checkMomentumApproval(t, openingIRAApproval())
			if !bytes.Equal(before, open()) {
				t.Fatal("another run's acceptance changed the opening")
			}
		})
	}
}

// acceptedBase applies a in a fresh armed handler without the writer.
func acceptedBase(t *testing.T, a event.OperatorRunApprovedPayload) (*Handler, StateResult) {
	t.Helper()
	h, w := momentumOpening(t, momentumOpeningConfig(), true)
	in := momentumApprovalInput(t, h, a)
	ev := &acceptance{}
	out, err := h.Apply(context.WithValue(t.Context(), acceptanceKey{}, ev), in)
	if err != nil || !h.approved || len(out) != 1 || out[0].Type != event.RunApprovalAcceptedEventType {
		t.Fatalf("approval not accepted: %d decisions, %v", len(out), err)
	}
	return h, StateResult{Opening: w.opening, Input: in, Decisions: out, ApprovalDisposition: "accepted", evidence: ev}
}

func checkConsistent(t *testing.T, h *Handler, r StateResult) {
	t.Helper()
	if _, err := MomentumState(h)(r); err != nil {
		t.Fatalf("consistent result must build: %v", err)
	}
}

func checkMomentumMismatch(t *testing.T, h *Handler, r StateResult) {
	t.Helper()
	s, err := MomentumState(h)(r)
	if !errors.Is(err, errAcceptedApprovalMismatch) || !reflect.DeepEqual(s, event.AccountStatePayload{}) {
		t.Fatalf("want accepted approval mismatch and no state, got %+v, %v", s, err)
	}
}

// The acceptance identifies the approval but omits the book. Only the
// handler's record can establish the full input identity (ADR 0030 §§1–2).
func TestMomentumAcceptedOpeningRefusesSubstitutedApproval(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(*event.OperatorRunApprovedPayload)
	}{
		{"substituted_cash", func(a *event.OperatorRunApprovedPayload) { a.StartingBook.TotalCash = 20000 }},
		{"substituted_holdings", func(a *event.OperatorRunApprovedPayload) {
			a.StartingBook.Positions = []event.AccountPosition{{InstrumentID: "AAA", Quantity: 2}}
		}},
		{"substituted_cutoff", func(a *event.OperatorRunApprovedPayload) { a.ApprovedAt = a.ApprovedAt.Add(time.Nanosecond) }},
		{"substituted_metadata", func(a *event.OperatorRunApprovedPayload) { a.ApprovedBy = "another owner" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, r := acceptedBase(t, openingIRAApproval())
			a := openingIRAApproval()
			c.edit(&a)
			r.Input = momentumApprovalInput(t, h, a)
			checkMomentumMismatch(t, h, r)
		})
	}
	t.Run("whitespace_original_hash", func(t *testing.T) {
		h, r := acceptedBase(t, openingIRAApproval())
		checkConsistent(t, h, r)
		r.Input.Payload = append(r.Input.Payload, ' ')
		checkMomentumMismatch(t, h, r)
	})
	t.Run("original_payload_hash", func(t *testing.T) {
		h, r := acceptedBase(t, openingIRAApproval())
		a := openingIRAApproval()
		a.StartingBook.TotalCash++
		r.Input.Payload = momentumApprovalInput(t, h, a).Payload
		checkMomentumMismatch(t, h, r)
	})
	t.Run("substituted_id", func(t *testing.T) {
		h, r := acceptedBase(t, openingIRAApproval())
		r.Input.ID = "other"
		d, err := h.stamp("run-approval-accepted:"+r.Input.ID, event.RunApprovalAcceptedEventType,
			event.RunApprovalAcceptedSchemaVersion, r.Input.EventTime, r.Input, event.RunApprovalAcceptedPayload{
				AccountID: h.cfg.AccountID, ApprovalID: r.Input.ID, ApprovalSequence: r.Input.Sequence,
			})
		if err != nil {
			t.Fatal(err)
		}
		r.Decisions = []event.Envelope{d}
		checkMomentumMismatch(t, h, r)
	})
	t.Run("substituted_schema_version", func(t *testing.T) {
		h, r := acceptedBase(t, openingIRAApproval())
		if r.Input.SchemaVersion != 8 {
			t.Fatalf("want accepted version 8, got %d", r.Input.SchemaVersion)
		}
		r.Input.SchemaVersion = 7
		if _, err := event.DecodeRecordedOperatorRunApproved(r.Input.Payload, r.Input.SchemaVersion); err != nil {
			t.Fatalf("same bytes must decode as version 7: %v", err)
		}
		checkMomentumMismatch(t, h, r)
	})
	t.Run("missing_record", func(t *testing.T) {
		h, r := acceptedBase(t, openingIRAApproval())
		h.momentum.accepted = acceptedApproval{}
		checkMomentumMismatch(t, h, r)
	})
}

func TestMomentumUnarmedPaperOpening(t *testing.T) {
	h, w, config := newMomentumOpening(t, momentumOpeningConfig(), false)
	r := &momentumLaterRun{Handler: h, writer: w}
	log, err := journal.CreateLog(&r.log, journal.NewLogHeader(h.hash, h.strategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	r.rec = journal.NewAccountStateRecorder(w, log, journal.DefaultMaxRecords)
	if _, err := r.rec.Apply(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	in := momentumApprovalInput(t, h, openingIRAApproval())
	r.refuse(t, in, errAcceptedApprovalMismatch.Error())
	if h.awaiting || !h.approved || !w.noUsableStart {
		t.Fatal("an unarmed acceptance must leave no usable paper start")
	}
	checkAcceptedRecord(t, h, in)
}

func TestMomentumAcceptedOpeningIsBoundToItsHandler(t *testing.T) {
	_, r := acceptedBase(t, openingIRAApproval())
	t.Run("nil_evidence", func(t *testing.T) {
		h, r := acceptedBase(t, openingIRAApproval())
		checkConsistent(t, h, r)
		r.evidence = nil
		checkMomentumMismatch(t, h, r)
	})
	t.Run("other_handler", func(t *testing.T) {
		a := openingIRAApproval()
		a.StartingBook.TotalCash++
		h, _ := acceptedBase(t, a)
		checkMomentumMismatch(t, h, r)
	})
	t.Run("fresh_handler", func(t *testing.T) {
		h, _ := momentumOpening(t, momentumOpeningConfig(), true)
		checkMomentumMismatch(t, h, r)
	})
	t.Run("other_handler_same_bytes", func(t *testing.T) {
		other, _ := acceptedBase(t, openingIRAApproval())
		h, w := momentumOpening(t, momentumOpeningConfig(), true)
		w.build = MomentumState(other)
		out, err := w.Apply(t.Context(), momentumApprovalInput(t, h, openingIRAApproval()))
		if !errors.Is(err, errAcceptedApprovalMismatch) || len(out) != 1 || out[0].Type != event.RunApprovalAcceptedEventType {
			t.Fatalf("want mismatch with only the acceptance, got %d decisions, %v", len(out), err)
		}
	})
}

// A substituted approval must leave the acceptance in the live journal
// alone, with no delivery or usable start (ADR 0030 §§1–3).
func TestMomentumApprovalMismatchStopsRecorder(t *testing.T) {
	h, w, config := newMomentumOpening(t, momentumOpeningConfig(), true)
	var buf durableLog
	log, err := journal.CreateLog(&buf, journal.NewLogHeader(h.hash, h.strategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	rec := journal.NewAccountStateRecorder(w, log, journal.DefaultMaxRecords)
	if _, err := rec.Apply(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	before := bytes.Clone(buf.Bytes())
	build := w.build
	w.build = func(r StateResult) (event.AccountStatePayload, error) {
		a := openingIRAApproval()
		a.StartingBook.TotalCash++
		r.Input = momentumApprovalInput(t, h, a)
		return build(r)
	}
	in := momentumApprovalInput(t, h, openingIRAApproval())
	out, err := rec.Apply(t.Context(), in)
	if !errors.Is(err, errAcceptedApprovalMismatch) || len(out) != 0 || !rec.Failed() {
		t.Fatalf("want mismatch without delivery, got %d decisions, %v", len(out), err)
	}
	checkAcceptedRecord(t, h, in)
	if _, ok := rec.Committed(in.ID); ok || !bytes.Equal(before, buf.Bytes()) {
		t.Fatal("recorder committed past the configuration")
	}
	if entries := rec.Entries(); len(entries) != 3 || entries[1].Envelope.ID != in.ID || entries[2].Envelope.Type != event.RunApprovalAcceptedEventType {
		t.Fatal("live journal must retain the approval and its acceptance alone after configuration")
	}
	later := openingCalendar(t, h)
	later.Sequence = 3
	if out, err := w.Apply(t.Context(), later); h.prelude || len(out) != 0 || err == nil || !strings.Contains(err.Error(), "no usable starting state") {
		t.Fatalf("calendar after mismatch: %d decisions, %v", len(out), err)
	}
}

// A starting instrument the decoder rewrote, or one that already holds
// U+FFFD, stops the durable recorder before commit, and recovery holds
// only the configuration (ADR 0030 §1, ADR 0015).
func TestMomentumOpeningUnreadableInstrument(t *testing.T) {
	const reason = "cannot build Momentum comparison books from an unreadable starting instrument"
	for _, tc := range []struct{ name, raw string }{
		{"replacement_rune", `"A\ufffdC"`},
		{"invalid_utf8", "\"A\xffC\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, w, config := newMomentumOpening(t, momentumOpeningConfig(), true)
			var buf durableLog
			log, err := journal.CreateLog(&buf, journal.NewLogHeader(h.hash, h.strategyVersion))
			if err != nil {
				t.Fatal(err)
			}
			rec := journal.NewAccountStateRecorder(w, log, journal.DefaultMaxRecords)
			if _, err := rec.Apply(t.Context(), config); err != nil {
				t.Fatal(err)
			}
			before := bytes.Clone(buf.Bytes())
			a := openingIRAApproval()
			a.StartingBook.Positions = []event.AccountPosition{{InstrumentID: "ABC", Quantity: 2}}
			in := momentumApprovalInput(t, h, a)
			in.Payload = bytes.Replace(in.Payload, []byte(`"instrument_id":"ABC"`), []byte(`"instrument_id":`+tc.raw), 1)
			in.PayloadHash = event.HashPayload(in.Payload)
			var result StateResult
			var built event.AccountStatePayload
			var buildErr error
			calls := 0
			build := w.build
			w.build = func(r StateResult) (event.AccountStatePayload, error) {
				calls++
				result = r
				built, buildErr = build(r)
				return built, buildErr
			}
			out, err := rec.Apply(t.Context(), in)
			if result.ApprovalDisposition != "accepted" || result.Err != nil || !h.approved {
				t.Fatalf("unexpected disposition %q or handler result %v", result.ApprovalDisposition, result.Err)
			}
			if calls != 1 || buildErr == nil || buildErr.Error() != reason || !reflect.DeepEqual(built, event.AccountStatePayload{}) {
				t.Fatalf("recorder's build (%d calls) returned state or missed refusal %q: %v", calls, reason, buildErr)
			}
			if len(out) != 0 || err == nil || !strings.Contains(err.Error(), "build account state") || !strings.Contains(err.Error(), reason) {
				t.Fatalf("want build refusal %q, got %d decisions and %v", reason, len(out), err)
			}
			if _, ok := rec.Committed(in.ID); ok || !rec.Failed() || !bytes.Equal(before, buf.Bytes()) {
				t.Fatal("input must fail before commit")
			}
			recovered, err := journal.RecoverLog(&buf)
			if err != nil || recovered.Torn != nil || len(recovered.Entries) != 1 || recovered.Entries[0].Envelope.ID != config.ID {
				t.Fatalf("want only the opening configuration on recovery, got %d entries, %v", len(recovered.Entries), err)
			}
			later := openingCalendar(t, h)
			later.Sequence = 3
			if out, err := w.Apply(t.Context(), later); len(out) != 0 || err == nil || !strings.Contains(err.Error(), "no usable starting state") {
				t.Fatalf("calendar after unusable start: %d decisions, %v", len(out), err)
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
		t.Run("opening/"+kind, func(t *testing.T) {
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
	if !errors.Is(err, errEarlierGroupUndecided) || errors.Is(err, errAcceptedApprovalMismatch) || !strings.Contains(err.Error(), missing) ||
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
func checkMomentumRejected(t *testing.T, kind string) []event.Envelope {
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
		out, err := w.Apply(t.Context(), late)
		if h.approved || len(out) != 0 || err == nil || !strings.Contains(err.Error(), "no usable starting state") {
			t.Fatalf("late approval: %v", err)
		}
	}
	return out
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
			if fault == "broken_payload" && (errors.Is(err, errUnsupportedOpening) || errors.Is(err, errAcceptedApprovalMismatch)) {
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
			if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, errAcceptedApprovalMismatch) ||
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
// rebalance (ADR 0030 §§2, 4). On acceptance, the approval and acceptance
// checks catch restored incidents and changed carried facts before standing.
func TestMomentumOpeningRefusesGateEvidence(t *testing.T) {
	const reading, earlier = "cannot state switch or reading evidence", "cannot state an incident or carried rebalance"
	bases := []struct {
		name string
		open func(t *testing.T) (*Handler, StateResult)
	}{
		{"accepted", accepted2(acceptedBase)},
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
				want, group := f.want, f.want == earlier
				if base.name == "accepted" {
					switch f.name {
					case "incident":
						want = "for restored incident"
					case "carried":
						want, group = "acceptance does not name this approval", false
					}
				}
				if err == nil || !strings.Contains(err.Error(), want) || group != errors.Is(err, errEarlierGroupUndecided) ||
					errors.Is(err, errAcceptedApprovalMismatch) ||
					!reflect.DeepEqual(s, event.AccountStatePayload{}) {
					t.Fatalf("want refusal %q and no state, got %+v, %v", want, s, err)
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
			if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, errAcceptedApprovalMismatch) ||
				!reflect.DeepEqual(s, event.AccountStatePayload{}) {
				t.Fatalf("want refusal %q and no state, got %+v, %v", c.want, s, err)
			}
		})
	}
}
