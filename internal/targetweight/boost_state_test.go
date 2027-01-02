package targetweight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

func newBoostOpening(t *testing.T, mode string) (*Handler, *stateWriter, event.Envelope) {
	t.Helper()
	raw, err := os.ReadFile("../../cmd/engine/testdata/boost-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Mode = mode
	if mode == event.TradingModePaper {
		cfg.AccountID = event.PaperAccountPrefix + "fixture"
	}
	h, err := New("boost/"+BoostRulesVersion+"+fixture", cfg, Options{DecideFrom: refusalAt})
	if err != nil {
		t.Fatal(err)
	}
	w := WithAccountState(h, BoostState(h))
	opening := reportOf(t, h, "config", event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), cfg)
	opening.Source = "engine"
	return h, w, opening
}

func boostOpening(t *testing.T, armed bool) (*Handler, *stateWriter) {
	t.Helper()
	h, w, opening := newBoostOpening(t, event.TradingModeDryRun)
	if armed {
		w.AwaitApproval()
	}
	if out, err := w.Apply(t.Context(), opening); err != nil || len(out) != 0 {
		t.Fatalf("configuration: %d decisions, %v", len(out), err)
	}
	return h, w
}

func checkBoostStart(t *testing.T, h *Handler, in event.Envelope, out []event.Envelope, disposition string) event.AccountStatePayload {
	t.Helper()
	if len(out) != 1 || out[0].Type != event.AccountStateEventType || out[0].ID != "account-state:2" {
		t.Fatalf("want only account-state:2, got %v", out)
	}
	s, err := event.DecodeAccountState(out[0].Payload, out[0].SchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	start := event.StateStart{ConfigurationInputID: "config", ApprovalDisposition: disposition}
	if disposition == "accepted" {
		start.AcceptedApprovalID = &in.ID
	}
	if !reflect.DeepEqual(s.Start, &start) || s.PreviousStateID != nil || s.AccountID != h.cfg.AccountID ||
		s.StrategyID != "boost" || s.InputID != in.ID || s.InputType != in.Type || s.InputSequence != 2 {
		t.Fatalf("wrong start or identity: %+v", s)
	}
	g := h.gate.StandingSnapshot()
	want := event.StateStanding{AccountID: g.AccountID, AcceptedApprovalID: start.AcceptedApprovalID, State: g.State,
		MarginLevel: g.AlarmLevel, ScopeInstrumentIDs: g.ScopeInstrumentIDs, ScopeCashComponents: g.ScopeCashComponents,
		ScopeOrderIDs: g.ScopeOrderIDs, ScopeOrderInstruments: g.ScopeOrderInstruments}
	if g.State != "normal" || g.IncidentID != "" || g.OrdersUnknown ||
		g.KillEngaged || g.KillID != "" || g.LastKill != "" || g.LastKillSet || !g.LastKillAt.IsZero() ||
		g.Broker != nil || g.BrokerID != "" || g.AlarmLevel != "clear" || g.AlarmID != "" ||
		!reflect.DeepEqual(s.Standing, []event.StateStanding{want}) {
		t.Fatalf("standing %+v, gate %+v", s.Standing, g)
	}
	b := s.Strategy.Boost
	if b == nil || b.Latched != h.latched || b.WatchedOrderID != nil || h.watch != nil ||
		len(b.UndecidedOrderIDs) != 0 || len(h.verdicts.undecided) != 0 ||
		b.RejectionCount != uint64(h.verdicts.Rejections()) || len(b.RejectedOrderIDs) != 0 ||
		len(h.verdicts.inARow) != 0 || b.BuyStop != h.verdicts.Stopped() {
		t.Fatalf("wrong Boost state: %+v", b)
	}
	if s.Strategy.Momentum != nil || s.Releases != nil || s.CashAccount != nil || s.Report != nil ||
		len(s.Sales)+len(s.Orders)+len(s.WorkingSells)+len(s.Fills)+len(s.PendingCash) != 0 {
		t.Fatal("unexpected activity or foreign state at opening")
	}
	return s
}

func checkOpeningBooks(t *testing.T, s event.AccountStatePayload, a *event.OperatorRunApprovedPayload) {
	t.Helper()
	var want []event.StateBook
	for _, basis := range []string{"cumulative", "daily", "gate"} {
		b := event.StateBook{Basis: basis, Positions: []event.StatePosition{},
			InterveningCashlessSnapshotIDs: []string{},
			FillsThroughBasis:              []event.StateFillReference{}, WindowFills: []event.StateFillReference{}}
		if a != nil && basis != "gate" {
			book := a.StartingBook
			b.SourceID, b.SourceSequence, b.Cutoff = &s.InputID, new(uint64(2)), &a.ApprovedAt
			b.TotalCashRead, b.TotalCash, b.Currency = true, &book.TotalCash, &book.Currency
			for _, p := range book.Positions {
				b.Positions = append(b.Positions, event.StatePosition{InstrumentID: p.InstrumentID, Quantity: p.Quantity})
			}
		}
		want = append(want, b)
	}
	if !reflect.DeepEqual(s.Book, want) {
		t.Fatalf("books = %+v, want %+v", s.Book, want)
	}
}

func TestBoostFirstState(t *testing.T) {
	t.Run("rejected", testBoostRejected)
	t.Run("opening_book", testBoostOpeningBook)
	t.Run("refused", testBoostRefused)
	t.Run("unsupported", testBoostUnsupported)
	t.Run("dry/bar", func(t *testing.T) {
		h, w := boostOpening(t, false)
		in := boostOpeningBar(t, h, h.cfg.Boost.InstrumentID)
		out, err := w.Apply(t.Context(), in)
		if err != nil || !h.started || h.approved || h.latched {
			t.Fatalf("dry start: %v", err)
		}
		checkOpeningBooks(t, checkBoostStart(t, h, in, out, "dry"), nil)
	})
}

func boostOpeningBar(t *testing.T, h *Handler, instrument string) event.Envelope {
	t.Helper()
	view := func(name string) event.PriceView {
		return event.PriceView{View: name, Open: 100, High: 100, Low: 100, Close: 100, Volume: 1e6}
	}
	bar := event.CompletedBarAdjustedPayload{CompletedBarPayload: event.CompletedBarPayload{InstrumentID: instrument, PeriodEnd: refusalAt,
		SplitAdjusted: view(event.ViewSplitAdjusted), Raw: view(event.ViewRaw)},
		Adjusted: view(event.ViewAdjusted), AdjustedBase: "2024-12-31"}
	in := reportOf(t, h, "bar", event.CompletedBarEventType, event.CompletedBarAdjustedVersion, bar)
	in.Sequence, in.Source = 2, "marketdata"
	return in
}

// Only a successful first bar in dry-run mode can start without approval
// (ADR 0030 §§1–2). The recorder must leave only the configuration committed.
func TestBoostDryOpeningRefused(t *testing.T) {
	const reason = "unsupported Boost opening input or disposition"
	for _, mode := range []string{event.TradingModeDryRun, event.TradingModePaper} {
		t.Run(mode, func(t *testing.T) {
			h, w, opening := newBoostOpening(t, mode)
			instrument := h.cfg.Boost.InstrumentID
			if mode == event.TradingModeDryRun {
				instrument = "OTHER"
			}
			in := boostOpeningBar(t, h, instrument)
			checkBoostOpeningRefusal(t, h, w, opening, in, "dry", mode == event.TradingModeDryRun, reason)
		})
	}
}

// A dry opening must pass the same key checks as log recovery (ADR 0030 §4).
func TestBoostDryOpeningAmbiguousPayload(t *testing.T) {
	for _, tc := range []struct{ name, key, extra string }{
		{"top_level", `"instrument_id":`, `"instrument_id":"OTHER",`},
		{"nested", `"close":`, `"close":1,`},
		{"non_ascii", `"open":`, `"é":1,`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, w, opening := newBoostOpening(t, event.TradingModeDryRun)
			in := boostOpeningBar(t, h, h.cfg.Boost.InstrumentID)
			in.Payload = []byte(strings.Replace(string(in.Payload), tc.key, tc.extra+tc.key, 1))
			in.PayloadHash = event.HashPayload(in.Payload)
			err := event.RefuseAmbiguousPayload(in.Type, in.Payload)
			if err == nil {
				t.Fatal("fixture must fail the durable reader's key check")
			}
			checkBoostOpeningRefusal(t, h, w, opening, in, "dry", false, err.Error())
		})
	}
}

// A refused approval at the opening must pass the same key checks as log
// recovery, unread (ADR 0030 §4).
func TestBoostRefusedApprovalAmbiguousPayload(t *testing.T) {
	for _, tc := range []struct{ name, key, extra string }{
		{"top_level", `"account_id":`, `"account_id":"other",`},
		{"nested", `"total_cash":`, `"total_cash":1,`},
		{"non_ascii", `"approved_by":`, `"é":1,`},
		{"malformed", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, w, opening := newBoostOpening(t, event.TradingModeDryRun)
			w.AwaitApproval()
			in := boostApprovalInput(t, h, boostApproval(h, "fresh_with_book_latched"))
			in.Payload = []byte(strings.Replace(string(in.Payload), tc.key, tc.extra+tc.key, 1))
			if tc.key == "" {
				in.Payload = []byte("{")
			}
			in.PayloadHash = event.HashPayload(in.Payload)
			err := event.RefuseAmbiguousPayload(in.Type, in.Payload)
			if err == nil {
				t.Fatal("fixture must fail the durable reader's key check")
			}
			checkBoostOpeningRefusal(t, h, w, opening, in, "required-approval-not-accepted", true, err.Error())
		})
	}
}

// Resume binds both starts to the run, including the build. Only the engine
// records approvals (ADR 0030 §§1, 4, docs/manual/restart.md, "Resuming after a crash").
func TestBoostOpeningInputIdentity(t *testing.T) {
	for _, tc := range []struct{ disposition, fault, reason string }{
		{"dry", "configuration_hash", "dry bar does not match this Boost handler"},
		{"dry", "configuration_hash_case", "dry bar does not match this Boost handler"},
		{"dry", "strategy_build", "dry bar does not match this Boost handler"},
		{"dry", "strategy_build_case", "dry bar does not match this Boost handler"},
		{"accepted", "strategy_build", "accepted approval does not match this Boost handler"},
		{"accepted", "strategy_build_case", "accepted approval does not match this Boost handler"},
		{"accepted", "source", "accepted approval must come from the engine"},
		{"accepted", "source_case", "accepted approval must come from the engine"},
	} {
		t.Run(tc.disposition+"/"+tc.fault, func(t *testing.T) {
			h, w, opening := newBoostOpening(t, event.TradingModeDryRun)
			in := boostOpeningBar(t, h, h.cfg.Boost.InstrumentID)
			if tc.disposition == "accepted" {
				w.AwaitApproval()
				in = boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
			}
			switch tc.fault {
			case "configuration_hash":
				in.ConfigurationHash = event.HashPayload([]byte("foreign"))
			case "configuration_hash_case":
				in.ConfigurationHash = strings.ToUpper(in.ConfigurationHash)
			case "strategy_build":
				in.StrategyVersion = "boost/" + BoostRulesVersion + "+other"
			case "strategy_build_case":
				in.StrategyVersion = strings.Replace(in.StrategyVersion, "+fixture", "+Fixture", 1)
			case "source":
				in.Source = "operator"
			case "source_case":
				in.Source = "Engine"
			}
			checkBoostOpeningRefusal(t, h, w, opening, in, tc.disposition, false, tc.reason)
		})
	}
}

func checkBoostOpeningRefusal(t *testing.T, h *Handler, w *stateWriter, opening, in event.Envelope, disposition string, applyFailed bool, reason string) {
	t.Helper()
	var buf durableLog
	log, err := journal.CreateLog(&buf, journal.NewLogHeader(h.hash, h.strategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	rec := journal.NewAccountStateRecorder(w, log, journal.DefaultMaxRecords)
	if _, err := rec.Apply(t.Context(), opening); err != nil {
		t.Fatal(err)
	}
	before := buf.Len()
	build := w.build
	w.build = func(r StateResult) (event.AccountStatePayload, error) {
		if r.ApprovalDisposition != disposition || (r.Err != nil) != applyFailed {
			t.Fatalf("unexpected disposition %q or handler result %v", r.ApprovalDisposition, r.Err)
		}
		// The acceptance evidence expires when the writer returns (ADR 0030 §1).
		s, err := build(r)
		if err == nil || !strings.Contains(err.Error(), reason) || !reflect.DeepEqual(s, event.AccountStatePayload{}) {
			t.Errorf("builder returned state or missed refusal %q: %+v, %v", reason, s, err)
		}
		return s, err
	}
	out, err := rec.Apply(t.Context(), in)
	checkNoBoostStart(t, w, in, out, err, reason)
	if _, ok := rec.Committed(in.ID); ok || !rec.Failed() || buf.Len() != before {
		t.Error("input must fail before commit")
	}
	recovered, err := journal.RecoverLog(&buf)
	if err != nil || recovered.Torn != nil || len(recovered.Entries) != 1 || recovered.Entries[0].Envelope.ID != opening.ID {
		t.Errorf("want only the opening configuration on recovery, got %d entries, %v", len(recovered.Entries), err)
	}
}

func checkNoBoostStart(t *testing.T, w *stateWriter, in event.Envelope, out []event.Envelope, err error, reason string) {
	t.Helper()
	if len(out) != 0 || err == nil || !strings.Contains(err.Error(), "build account state") || !strings.Contains(err.Error(), reason) {
		t.Errorf("want build refusal %q, got %d decisions and %v", reason, len(out), err)
	}
	in.Sequence++
	if out, err := w.Apply(t.Context(), in); err == nil || !strings.Contains(err.Error(), "no usable starting state") || len(out) != 0 {
		t.Errorf("writer did not block the next input: %v", err)
	}
}

func testBoostRefused(t *testing.T) {
	t.Run("accepted", testBoostDeferred)
	for _, kind := range []string{"latch_only", "with_order", "with_fill", "with_sale"} {
		t.Run("recovered_"+kind, func(t *testing.T) {
			h, w := boostOpening(t, false)
			instrument := h.cfg.Boost.InstrumentID
			b := event.BoostFigures{InstrumentID: instrument, LatchedAfter: true, Close: 100}
			switch kind {
			case "with_order":
				b.VenueRejections = 2
				b.RejectedInARow = []event.BoostRejectedOrder{{ClientOrderID: "tw-z"}, {ClientOrderID: "tw-a"}}
				b.UndecidedOrders = []event.BoostUndecidedOrder{
					{ClientOrderID: "tw-order", Side: "sell", Released: 5, LimitPrice: 100},
					{ClientOrderID: "tw-next", Side: "sell", Released: 2, LimitPrice: 100},
				}
			case "with_fill":
				b.Watched = event.BoostWatchedOrder{ClientOrderID: "tw-order", Side: "sell", Released: 5, LimitPrice: 100, Filled: 1,
					Fills: []event.BoostWatchedFill{{FillID: "exec", Quantity: 1, Price: 100, FilledAt: refusalAt}}}
			case "with_sale":
				b.RestoredSale = &event.BoostRestoredSale{IncidentID: "incident", Attempted: true}
			}
			// Recover the approved latch and target (ADR 0026 point 5, docs/manual/boost.md).
			p := event.TargetsDecidedPayload{AccountID: h.cfg.AccountID, StrategyID: "boost",
				DecisionTime: refusalAt, SessionPeriodEnd: refusalAt, Outcome: event.TargetsOutcomeDecided,
				Targets: []event.TargetWeight{{InstrumentID: instrument, Weight: 1.47}}, Boost: b}
			in := reportOf(t, h, "recovery", event.TargetsDecidedEventType, p.SchemaVersion(), p)
			in.Sequence = 2
			out, err := w.Apply(t.Context(), in)
			if !h.recovered || !h.latched {
				t.Fatalf("handler did not restore decision: %v", err)
			}
			if kind == "with_order" && !h.verdicts.Holds("tw-order") ||
				kind == "with_fill" && h.gate.Filled("tw-order") != 1 ||
				kind == "with_sale" && h.gate.RestoredIncident() != "incident" {
				t.Fatal("missing recovered effect")
			}
			// Inspect the restored strategy alone. The full state still lacks provenance.
			strategy := h.boostState()
			if kind == "with_order" && (!reflect.DeepEqual(strategy.UndecidedOrderIDs, []string{"tw-order", "tw-next"}) ||
				!reflect.DeepEqual(strategy.RejectedOrderIDs, []string{"tw-z", "tw-a"}) || strategy.RejectionCount != 2 || !strategy.BuyStop) {
				t.Fatalf("lost order history: %+v", strategy)
			}
			if kind == "with_fill" && (strategy.WatchedOrderID == nil || *strategy.WatchedOrderID != "tw-order") {
				t.Fatal("lost watched order")
			}
			checkNoBoostStart(t, w, in, out, err, "recovered decision")
		})
	}
}

func boostApproval(h *Handler, kind string) event.OperatorRunApprovedPayload {
	a := event.OperatorRunApprovedPayload{AccountID: h.cfg.AccountID, PreviousLog: "run.log", PreviousLogFinalHash: "sha256:" + event.HashPayload([]byte("prior")),
		ApprovedBy: "owner", ApprovedAt: refusalAt.Add(-time.Hour + 123456789*time.Nanosecond), Boost: event.BoostStateInForce{Latched: new(kind == "latched" || kind == "fresh_with_book_latched")}}
	book := &event.StartingBook{Currency: "USD", TotalCash: 4000.25, Positions: []event.AccountPosition{{InstrumentID: "ABC", Quantity: 3}, {InstrumentID: h.cfg.Boost.InstrumentID, Quantity: 22}}}
	switch kind {
	case "first_zero_cash", "first_holdings", "unarmed":
		a.PreviousLog, a.PreviousLogFinalHash = "", ""
		if kind == "first_zero_cash" {
			book.TotalCash, book.Positions = 0, []event.AccountPosition{}
		}
		a.StartingBook = book
	case "fresh_with_book_latched", "fresh_with_book_unlatched":
		a.StartingBook = book
	case "latched", "plain_no_book":
	default:
		i := &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateHalted, SaleAttempted: new(false)}
		a.IncidentInForce = i
		instrument := h.cfg.Boost.InstrumentID
		id := orderplan.SaleClientOrderID(i.IncidentID, instrument)
		switch kind {
		case "incident_with_book":
			a.StartingBook = book
		case "attempted", "sent_id", "attempted_after_retired":
			*i.SaleAttempted = true
			if kind == "sent_id" {
				i.SaleClientOrderID = id
			}
			if kind == "attempted_after_retired" {
				i.SaleRetiredAttempts = 1
			}
		case "retired_settled":
			a.ApprovedAt = time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC)
			i.SaleRetiredAttempts = 1
			i.SaleSettlements = []event.NeverSentSettlement{{Log: a.PreviousLog, Run: "configuration:" + h.hash + "@2024-01-02T21:00:00Z",
				InputID: "session:1", Evidence: event.NeverSentUnmarked,
				Retirement: event.OrderRetiredPayload{AccountID: a.AccountID, ClientOrderID: id, InstrumentID: instrument, Side: event.OrderSideSell, Quantity: 1, LimitPrice: 99,
					Reason: event.OrderRetiredByOwnerReason, Detail: "ended before send", RetiredBy: "owner", RetiredAt: a.ApprovedAt.Add(-time.Hour)}}}
		case "degraded_scope":
			i.State = event.EngineStateDegraded
			i.ScopeInstrumentIDs = []string{"AAA", "XYZ"}
			i.ScopeCashComponents = []string{"USD"}
			i.ScopeOrderIDs = []string{"a", "b", "c"}
			i.ScopeOrderInstruments = []event.OrderInstrument{{OrderID: "a", InstrumentID: "AAA"}, {OrderID: "c", InstrumentID: "XYZ"}}
			i.OrdersUnknown = true
		}
	}
	return a
}

func boostApprovalInput(t *testing.T, h *Handler, a event.OperatorRunApprovedPayload) event.Envelope {
	t.Helper()
	in := reportOf(t, h, "approval", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, a)
	in.Source = "engine"
	in.Sequence = 2
	return in
}

func testBoostRejected(t *testing.T) {
	for _, kind := range []string{"foreign_hash", "momentum_shape", "unarmed_with_defect", "undecodable", "bad_scope"} {
		t.Run(kind, func(t *testing.T) {
			h, w := boostOpening(t, kind != "unarmed_with_defect")
			a := boostApproval(h, "fresh_with_book_latched")
			reason := "another configuration"
			switch kind {
			case "momentum_shape":
				a.Boost.Latched = nil
				a.Momentum = &event.MomentumStateInForce{}
				reason = "IRA's momentum state"
			case "bad_scope":
				a.IncidentInForce = &event.IncidentInForce{IncidentID: "invalid", State: event.EngineStateHalted, ScopeOrderIDs: []string{"order"}, SaleAttempted: new(true)}
				reason = "names no scope"
			case "undecodable":
				reason = "is invalid"
			}
			in := boostApprovalInput(t, h, a)
			switch kind {
			case "foreign_hash", "unarmed_with_defect":
				in.ConfigurationHash = event.HashPayload([]byte("foreign"))
			case "undecodable":
				// Well-formed JSON passes the key walk; the decoder refuses it.
				in.Payload = []byte("[]")
				in.PayloadHash = event.HashPayload(in.Payload)
			}
			out, err := w.Apply(t.Context(), in)
			if err == nil || !strings.Contains(err.Error(), reason) || strings.Contains(err.Error(), "build account state") ||
				h.approved || h.latched || !w.noUsableStart || h.gate.RestoredIncident() != "" {
				t.Fatalf("lost approval refusal or restored state: %v", err)
			}
			checkOpeningBooks(t, checkBoostStart(t, h, in, out, "required-approval-not-accepted"), nil)
			// Check the builder independently of the writer's latch (ADR 0030 §2).
			next := boostOpeningBar(t, h, "SPY")
			next.Sequence = 3
			if _, err := w.build(StateResult{Input: next}); err == nil || !strings.Contains(err.Error(), "without an opening state") {
				t.Fatalf("builder linked a later input to a refused approval: %v", err)
			}
		})
	}
}

func testBoostOpeningBook(t *testing.T) {
	for _, kind := range []string{"first_zero_cash", "first_holdings", "fresh_with_book_unlatched", "fresh_with_book_latched", "unarmed"} {
		t.Run(kind, func(t *testing.T) {
			h, w := boostOpening(t, kind != "unarmed")
			a := boostApproval(h, kind)
			in := boostApprovalInput(t, h, a)
			out, err := w.Apply(t.Context(), in)
			if err != nil || !h.approved || h.latched != *a.Boost.Latched || w.noUsableStart {
				t.Fatalf("approval: %v", err)
			}
			if a.ApprovedAt.Nanosecond() == 0 || a.ApprovedAt.Equal(in.EventTime) {
				t.Fatal("fixture must distinguish cutoff from input time")
			}
			checkOpeningBooks(t, checkBoostStart(t, h, in, out, "accepted"), &a)
		})
	}
}

func TestBoostOpeningUnreadableInstrument(t *testing.T) {
	h, w, opening := newBoostOpening(t, event.TradingModeDryRun)
	w.AwaitApproval()
	in := boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
	in.Payload = bytes.Replace(in.Payload, []byte(`"instrument_id":"SPY"`), []byte(`"instrument_id":"S\ud800Y"`), 1)
	in.PayloadHash = event.HashPayload(in.Payload)
	checkBoostOpeningRefusal(t, h, w, opening, in, "accepted", false, "cannot build Boost comparison books from an unreadable starting instrument")
}

func TestStartingBookUnreadableInstrument(t *testing.T) {
	for _, tc := range []struct{ name, id string }{
		{"replacement_rune", "A\uFFFDC"},
		{"invalid_utf8", "A\xffC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := openingIRAApproval().StartingBook
			book.Positions = []event.AccountPosition{{InstrumentID: tc.id, Quantity: 2}}
			errs := startingBookRefusals(book, "Momentum")
			if len(errs) != 1 || errs[0].Error() != "cannot build Momentum comparison books from an unreadable starting instrument" {
				t.Fatalf("want Momentum starting instrument refusal, got %v", errs)
			}
		})
	}
}

// Both comparisons require the account's exact currency (ADR 0019,
// docs/manual/ibkr-adapter.md, "The book basis").
func TestBoostOpeningCurrency(t *testing.T) {
	for _, currency := range []string{"EUR", "usd"} {
		t.Run(currency, func(t *testing.T) {
			h, w := boostOpening(t, true)
			a := boostApproval(h, "first_holdings")
			a.StartingBook.Currency = currency
			in := boostApprovalInput(t, h, a)
			out, err := w.Apply(t.Context(), in)
			if !h.approved {
				t.Fatalf("approval did not reach the builder as accepted: %v", err)
			}
			checkNoBoostStart(t, w, in, out, err, "the Boost comparison books require starting cash in USD")
		})
	}
}

// Match the adapter's readable range (docs/manual/ibkr-adapter.md,
// "The book basis", adapter/ibkr/values.py, is_unset_figure).
func TestBoostOpeningCash(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cash     float64
		readable bool
	}{
		{"positive_marker", math.MaxFloat64, false},
		{"negative_marker", -math.MaxFloat64, false},
		{"positive_threshold", 1.7e308, false},
		{"negative_threshold", -1.7e308, false},
		{"positive_subnormal", math.SmallestNonzeroFloat64, false},
		{"negative_subnormal", -math.Nextafter(0x1p-1022, 0), false},
		{"zero", 0, true},
		{"smallest_normal", 0x1p-1022, true},
		{"negative_balance", -4211.37, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, w := boostOpening(t, true)
			a := boostApproval(h, "first_holdings")
			a.StartingBook.TotalCash = tc.cash
			in := boostApprovalInput(t, h, a)
			out, err := w.Apply(t.Context(), in)
			if !h.approved {
				t.Fatalf("approval did not reach the builder as accepted: %v", err)
			}
			if !tc.readable {
				checkNoBoostStart(t, w, in, out, err, "unreadable starting cash")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkOpeningBooks(t, checkBoostStart(t, h, in, out, "accepted"), &a)
		})
	}
}

// The comparison bases can move independently (ADR 0030 §2). Check the
// builder's values before encoding and decoding would separate them.
func TestBoostOpeningBooksIndependent(t *testing.T) {
	h, _ := boostOpening(t, true)
	a := boostApproval(h, "first_holdings")
	in := boostApprovalInput(t, h, a)
	books := boostOpeningBooks(in, a)
	cumulative, daily := books[0], books[1]
	*cumulative.SourceID, *cumulative.SourceSequence = "later", 3
	*cumulative.Cutoff = a.ApprovedAt.Add(time.Hour)
	*cumulative.Currency, *cumulative.TotalCash = "changed", 0
	cumulative.Positions[0].Quantity++
	if *daily.SourceID != in.ID || *daily.SourceSequence != in.Sequence || !daily.Cutoff.Equal(a.ApprovedAt) ||
		*daily.Currency != "USD" || *daily.TotalCash != 4000.25 || daily.Positions[0].Quantity != 3 {
		t.Fatal("changing the cumulative book changed the daily book")
	}
	if a.StartingBook.Currency != "USD" || a.StartingBook.TotalCash != 4000.25 || a.StartingBook.Positions[0].Quantity != 3 {
		t.Fatal("changing the cumulative book changed the owner's book")
	}
}

func testBoostDeferred(t *testing.T) {
	for _, kind := range []string{"plain_no_book", "latched", "halted", "attempted", "sent_id", "retired_settled", "attempted_after_retired", "degraded_scope", "incident_with_book"} {
		t.Run(kind, func(t *testing.T) {
			h, w := boostOpening(t, true)
			a := boostApproval(h, kind)
			in := boostApprovalInput(t, h, a)
			out, err := w.Apply(t.Context(), in)
			if !h.approved || h.latched != *a.Boost.Latched {
				t.Fatalf("handler did not accept: %v", err)
			}
			reason := "earlier group"
			if a.IncidentInForce != nil {
				reason = "incident sale"
			}
			checkNoBoostStart(t, w, in, out, err, reason)
			if err != nil && (strings.Contains(err.Error(), "earlier group") != (a.StartingBook == nil) || strings.Contains(err.Error(), "incident sale") != (a.IncidentInForce != nil)) {
				t.Errorf("wrong refusal reasons: %v", err)
			}
		})
	}
}

// Inspect the actual gate on two independent applications of the same
// approval. Settlement is already counted in the approved retirement total
// (ADR 0026 point 5, ADR 0030 §2).
func TestBoostStandingPart(t *testing.T) {
	for _, kind := range []string{"halted", "degraded_scope", "retired_settled", "attempted_after_retired"} {
		t.Run(kind, func(t *testing.T) {
			var in event.Envelope
			for pass := 0; pass < 2; pass++ {
				h, _ := boostOpening(t, true)
				a := boostApproval(h, kind)
				i := a.IncidentInForce
				if pass == 0 {
					in = boostApprovalInput(t, h, a)
				}
				if _, err := h.Apply(t.Context(), in); err != nil {
					t.Fatal(err)
				}
				g := h.gate.StandingSnapshot()
				s, err := boostOpeningStanding(g, h.gate.HasMarginReading())
				want := event.StateStanding{AccountID: a.AccountID, State: i.State, IncidentID: &i.IncidentID,
					ScopeInstrumentIDs:    append([]string{}, i.ScopeInstrumentIDs...),
					ScopeCashComponents:   append([]string{}, i.ScopeCashComponents...),
					ScopeOrderIDs:         append([]string{}, i.ScopeOrderIDs...),
					ScopeOrderInstruments: append([]event.OrderInstrument{}, i.ScopeOrderInstruments...),
					OrdersUnknown:         i.OrdersUnknown, MarginLevel: "clear"}
				if err != nil || !reflect.DeepEqual(s, want) || s.State != g.State || g.IncidentID != i.IncidentID {
					t.Errorf("standing %+v, want %+v, error %v", s, want, err)
				}
				instrument := h.cfg.Boost.InstrumentID
				id, attempted, retired, ok := h.gate.RestoredSaleAttempt(instrument)
				if !ok || id != i.IncidentID || attempted != *i.SaleAttempted || retired != i.SaleRetiredAttempts {
					t.Errorf("pass %d restored %q attempted=%t retired=%d", pass, id, attempted, retired)
				}
				if kind == "retired_settled" && (attempted || retired != 1 || len(i.SaleSettlements) != 1) {
					t.Error("settlement counted twice or lost")
				}
				if _, released := h.gate.OwnReleasedSale(id, instrument); released {
					t.Error("inherited attempt became a local release")
				}
			}
		})
	}
}

// A decorator must pass the result from the bound handler. An accepted
// disposition alone cannot authorize a different account's book (ADR 0030 §§1–2).
func TestBoostOpeningResult(t *testing.T) {
	for _, tc := range []struct{ fault, reason string }{
		{"control", ""},
		{"foreign_hash", "accepted approval does not match this Boost handler"},
		{"foreign_book", "accepted approval does not match this Boost handler"},
		{"absent_latch", "accepted approval does not match this Boost handler"},
		{"different_latch", "accepted approval does not match this Boost handler"},
		{"broken_payload", "decode the approval"},
		{"wrong_disposition", "unsupported Boost opening input or disposition"},
		{"unexpected_decision", "unsupported Boost opening state"},
		{"wrong_count", "rejection count disagrees with its order history"},
		{"prior_switch", "cannot state switch or reading evidence"},
		{"clear_margin_reading", "cannot state switch or reading evidence"},
		{"broker_and_alarm", "cannot state switch or reading evidence"},
		{"watched", "cannot state order history"},
		{"undecided", "cannot state order history"},
		{"rejected", "cannot state order history"},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			h, w := boostOpening(t, true)
			a := boostApproval(h, "first_holdings")
			in := boostApprovalInput(t, h, a)
			if _, err := h.Apply(t.Context(), in); err != nil {
				t.Fatal(err)
			}
			// The writer would note h as the handler that accepted in this call.
			r := StateResult{Opening: w.opening, Input: in, ApprovalDisposition: "accepted", evidence: &acceptance{by: []*Handler{h}}}
			switch tc.fault {
			case "foreign_hash":
				r.Input.ConfigurationHash = event.HashPayload([]byte("foreign"))
			case "foreign_book":
				a.AccountID = "other"
				r.Input = boostApprovalInput(t, h, a)
			case "absent_latch":
				// Only an IRA approval can omit the latch (ADR 0026 point 5).
				a.Boost.Latched = nil
				a.Momentum = &event.MomentumStateInForce{}
				r.Input = boostApprovalInput(t, h, a)
			case "different_latch":
				r.Input = boostApprovalInput(t, h, boostApproval(h, "fresh_with_book_latched"))
			case "broken_payload":
				r.Input.Payload = nil
			case "wrong_disposition":
				r.ApprovalDisposition = "dry"
			case "unexpected_decision":
				r.Decisions = []event.Envelope{{ID: "unexpected"}}
			case "wrong_count":
				h.verdicts.rejections = -1
			case "prior_switch":
				if err := h.gate.SetKillSwitch("off", event.KillSwitchPayload{AccountID: a.AccountID, AsOf: refusalAt, Operator: "owner", Detail: "off"}); err != nil {
					t.Fatal(err)
				}
			case "clear_margin_reading":
				obs, err := h.gate.ObserveMarginReading("reading", event.MarginReadingPayload{
					AccountID: a.AccountID, AsOf: refusalAt, Currency: "USD", NetLiquidation: 10000, ExcessLiquidity: 9000,
				})
				if err != nil || obs.Alarm != nil {
					t.Fatalf("expected a reading without an alarm change, got %+v, %v", obs, err)
				}
			case "broker_and_alarm":
				obs, err := h.gate.ObserveBroker("reading", event.BrokerSnapshotPayload{
					AccountID: a.AccountID, AsOf: refusalAt, NetLiquidation: 10000, ExcessLiquidity: 100,
					Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, Unreadable: []string{},
				})
				if err != nil || !obs.Urgent {
					t.Fatalf("expected an urgent margin alarm, got %+v, %v", obs, err)
				}
				// Each piece of evidence alone rules out a fresh gate (ADR 0030 §2).
				g := h.gate.StandingSnapshot()
				for field, one := range map[string]risklimit.StandingSnapshot{
					"broker":      {Broker: g.Broker, AlarmLevel: event.MarginAlarmClear},
					"broker_id":   {BrokerID: g.BrokerID, AlarmLevel: event.MarginAlarmClear},
					"alarm_level": {AlarmLevel: g.AlarmLevel},
					"alarm_id":    {AlarmID: g.AlarmID, AlarmLevel: event.MarginAlarmClear},
				} {
					if _, err := boostOpeningStanding(one, false); err == nil || !strings.Contains(err.Error(), tc.reason) {
						t.Errorf("%s alone: want refusal containing %q, got %v", field, tc.reason, err)
					}
				}
			case "watched":
				h.watch = &watched{order: event.OrderReleasedPayload{ClientOrderID: "watched"}}
			case "undecided":
				h.verdicts.undecided = []undecidedOrder{{id: "pending"}}
			case "rejected":
				h.verdicts.rejections = 1
				h.verdicts.inARow = []event.BoostRejectedOrder{{ClientOrderID: "rejected"}}
			}
			s, err := w.build(r)
			if tc.fault == "control" {
				if err != nil {
					t.Fatal(err)
				}
				checkOpeningBooks(t, s, &a)
			} else if err == nil || !strings.Contains(err.Error(), tc.reason) || !reflect.DeepEqual(s, event.AccountStatePayload{}) {
				t.Fatalf("want empty state and refusal containing %q, got %v", tc.reason, err)
			}
		})
	}
}

// substituteHandler applies the honest approval to the bound handler while
// the writer and recorder receive another input (ADR 0030 §§1–2).
type substituteHandler struct {
	*Handler
	honest event.Envelope
}

func (s *substituteHandler) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	if in.Sequence == 2 && in.Type == event.OperatorRunApprovedEventType {
		return s.Handler.Apply(ctx, s.honest)
	}
	return s.Handler.Apply(ctx, in)
}

// boostSubstitution builds an armed Boost run: the writer receives the
// approval as changed, but only the honest approval reaches the handler.
func boostSubstitution(t *testing.T, kind string, change func(*event.OperatorRunApprovedPayload, *event.Envelope)) (h *Handler, w *stateWriter, opening, honest, sub event.Envelope) {
	t.Helper()
	h, _, opening = newBoostOpening(t, event.TradingModeDryRun)
	honest = boostApprovalInput(t, h, boostApproval(h, kind))
	a := boostApproval(h, kind)
	sub = boostApprovalInput(t, h, a)
	change(&a, &sub)
	w = WithAccountState(&substituteHandler{Handler: h, honest: honest}, BoostState(h))
	w.AwaitApproval()
	return h, w, opening, honest, sub
}

// reencode encodes a and recomputes the input's hash.
func reencode(t *testing.T, a event.OperatorRunApprovedPayload, in *event.Envelope) {
	t.Helper()
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	in.Payload, in.PayloadHash = raw, event.HashPayload(raw)
}

// recordBoost records the configuration and input 2 through a durable log.
func recordBoost(t *testing.T, h *Handler, w *stateWriter, opening, in event.Envelope) (*journal.Recorder, *durableLog, []event.Envelope, error) {
	t.Helper()
	var buf durableLog
	log, err := journal.CreateLog(&buf, journal.NewLogHeader(h.hash, h.strategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	rec := journal.NewAccountStateRecorder(w, log, journal.DefaultMaxRecords)
	if _, err := rec.Apply(t.Context(), opening); err != nil {
		t.Fatal(err)
	}
	out, err := rec.Apply(t.Context(), in)
	return rec, &buf, out, err
}

// checkBoostCommitted requires input 2 to commit the accepted approval's
// comparison books and to resume byte for byte through a fresh handler,
// writer and recorder, whose identity is the recorded approval's (ADR 0030
// §§1–2, 4).
func checkBoostCommitted(t *testing.T, h *Handler, w *stateWriter, opening, in event.Envelope, a event.OperatorRunApprovedPayload) {
	t.Helper()
	rec, buf, out, err := recordBoost(t, h, w, opening, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rec.Committed(in.ID); !ok || rec.Failed() {
		t.Fatal("input 2 did not commit")
	}
	checkOpeningBooks(t, checkBoostStart(t, h, in, out, "accepted"), &a)
	logged := append([]byte(nil), buf.Bytes()...)
	recovered, err := journal.RecoverLog(bytes.NewReader(logged))
	if err != nil || recovered.Torn != nil {
		t.Fatalf("recovery: %v", err)
	}
	// Resume replays every recovered input through a fresh handler, writer
	// and account-state recorder, and must rewrite the log byte for byte.
	fresh, _, _ := newBoostOpening(t, event.TradingModeDryRun)
	fw := WithAccountState(fresh, BoostState(fresh))
	fw.AwaitApproval()
	var resumed durableLog
	freshLog, err := journal.CreateLog(&resumed, journal.NewLogHeader(fresh.hash, fresh.strategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	freshRec := journal.NewAccountStateRecorder(fw, freshLog, journal.DefaultMaxRecords)
	if err := journal.Resume(t.Context(), freshRec, freshRec, recovered); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if !bytes.Equal(resumed.Bytes(), logged) || !fresh.approved {
		t.Fatal("resume did not reproduce the recorded log byte for byte")
	}
	var approval event.Envelope
	for _, e := range recovered.Entries {
		if e.Envelope.Type == event.OperatorRunApprovedEventType {
			approval = e.Envelope
		}
	}
	want := approvalIdentity{
		id: in.ID, schemaVersion: in.SchemaVersion, payloadHash: event.HashPayload(in.Payload), source: in.Source,
		strategyVersion: in.StrategyVersion, configurationHash: in.ConfigurationHash, sequence: in.Sequence,
		eventTime: in.EventTime.UTC().Format(time.RFC3339Nano), recordedAt: in.RecordedAt.UTC().Format(time.RFC3339Nano),
	}
	if fresh.accepted != want || string(approval.Payload) != string(in.Payload) {
		t.Fatalf("replay rebuilt identity %+v, want %+v from the recorded approval bytes", fresh.accepted, want)
	}
}

// The Boost opening states only the approval its bound handler accepted,
// down to the exact bytes, ID and schema version (ADR 0030 §§1–2, 4).
func TestBoostOpeningIsTheAcceptedApproval(t *testing.T) {
	const identity = "the accepted approval is not the one this Boost handler accepted"
	t.Run("honest", func(t *testing.T) {
		h, w, opening, honest, _ := boostSubstitution(t, "first_holdings", func(*event.OperatorRunApprovedPayload, *event.Envelope) {})
		checkBoostCommitted(t, h, w, opening, honest, boostApproval(h, "first_holdings"))
		s, err := BoostState(h)(StateResult{Opening: opening, Input: honest, ApprovalDisposition: "accepted", evidence: &acceptance{by: []*Handler{h}}})
		if err != nil {
			t.Fatal(err)
		}
		checkOpeningBooks(t, s, new(boostApproval(h, "first_holdings")))
	})
	for _, tc := range []struct {
		name, kind string
		change     func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope)
		also       string
	}{
		{"substituted_cash/hash_kept", "first_holdings", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			a.StartingBook.TotalCash = 9000.25
			hash := in.PayloadHash
			reencode(t, *a, in)
			in.PayloadHash = hash
		}, ""},
		{"substituted_cash/hash_recomputed", "first_holdings", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			a.StartingBook.TotalCash = 9000.25
			reencode(t, *a, in)
		}, ""},
		{"substituted_holdings/quantity", "first_holdings", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			a.StartingBook.Positions[1].Quantity = 220
			reencode(t, *a, in)
		}, ""},
		{"substituted_holdings/added", "first_holdings", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			a.StartingBook.Positions = append(a.StartingBook.Positions, event.AccountPosition{InstrumentID: "ZZZ", Quantity: 1})
			reencode(t, *a, in)
		}, ""},
		{"substituted_cutoff", "first_holdings", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			a.ApprovedAt = a.ApprovedAt.Add(time.Second)
			reencode(t, *a, in)
		}, ""},
		{"substituted_metadata", "first_holdings", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			a.ApprovedBy = "another owner"
			reencode(t, *a, in)
		}, ""},
		{"reencoded_bytes", "first_holdings", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(in.Payload, &keys); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(keys)
			if err != nil {
				t.Fatal(err)
			}
			before, err1 := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
			after, err2 := event.DecodeRecordedOperatorRunApproved(raw, in.SchemaVersion)
			if err1 != nil || err2 != nil || !reflect.DeepEqual(before, after) || string(raw) == string(in.Payload) {
				t.Fatalf("fixture must reorder keys of an equal approval: %v, %v", err1, err2)
			}
			in.Payload, in.PayloadHash = raw, event.HashPayload(raw)
		}, ""},
		{"added_book", "plain_no_book", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			a.StartingBook = &event.StartingBook{Currency: "USD", TotalCash: 4000.25, Positions: []event.AccountPosition{{InstrumentID: "ABC", Quantity: 3}}}
			reencode(t, *a, in)
		}, ""},
		{"removed_book", "fresh_with_book_unlatched", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			a.StartingBook = nil
			reencode(t, *a, in)
		}, "the Boost comparison bases require the earlier group identity"},
		{"other_schema_version", "first_holdings", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			if _, err := event.DecodeRecordedOperatorRunApproved(in.Payload, 7); err != nil {
				t.Fatalf("fixture must decode at version 7: %v", err)
			}
			in.SchemaVersion = 7
		}, ""},
		{"other_id", "first_holdings", func(t *testing.T, a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			in.ID = "approval-other"
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, w, opening, _, sub := boostSubstitution(t, tc.kind, func(a *event.OperatorRunApprovedPayload, in *event.Envelope) { tc.change(t, a, in) })
			checkBoostOpeningRefusal(t, h, w, opening, sub, "accepted", false, identity)
			if !h.approved {
				t.Fatal("the bound handler did not accept the honest approval")
			}
			if tc.also != "" {
				_, err := BoostState(h)(StateResult{Opening: opening, Input: sub, ApprovalDisposition: "accepted"})
				if err == nil || !strings.Contains(err.Error(), identity) || !strings.Contains(err.Error(), tc.also) {
					t.Errorf("want both %q and %q, got %v", identity, tc.also, err)
				}
			}
		})
	}
	t.Run("hash_field_only/recorder", func(t *testing.T) {
		h, w := boostOpening(t, true)
		in := boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
		in.PayloadHash = event.HashPayload([]byte("other"))
		// The builder hashes the bytes, so it states the accepted approval's comparison books.
		if _, err := h.Apply(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		s, err := BoostState(h)(StateResult{Opening: w.opening, Input: in, ApprovalDisposition: "accepted", evidence: &acceptance{by: []*Handler{h}}})
		if err != nil {
			t.Fatal(err)
		}
		checkOpeningBooks(t, s, new(boostApproval(h, "first_holdings")))
		// Through the recorder, the durable log refuses the stale hash.
		h, w, opening := newBoostOpening(t, event.TradingModeDryRun)
		w.AwaitApproval()
		in = boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
		in.PayloadHash = event.HashPayload([]byte("other"))
		var buf durableLog
		log, err := journal.CreateLog(&buf, journal.NewLogHeader(h.hash, h.strategyVersion))
		if err != nil {
			t.Fatal(err)
		}
		rec := journal.NewAccountStateRecorder(w, log, journal.DefaultMaxRecords)
		if _, err := rec.Apply(t.Context(), opening); err != nil {
			t.Fatal(err)
		}
		before := buf.Len()
		_, err = rec.Apply(t.Context(), in)
		var durability *journal.DurabilityError
		if err == nil || !strings.Contains(err.Error(), "payload hash does not match payload") || !errors.As(err, &durability) {
			t.Fatalf("want the durable log's hash refusal, got %v", err)
		}
		if _, ok := rec.Committed(in.ID); ok || !rec.Failed() || buf.Len() != before {
			t.Error("input must fail before commit")
		}
		recovered, err := journal.RecoverLog(&buf)
		if err != nil || recovered.Torn != nil || len(recovered.Entries) != 1 {
			t.Errorf("want only the configuration on recovery, got %d entries, %v", len(recovered.Entries), err)
		}
		next := boostOpeningBar(t, h, h.cfg.Boost.InstrumentID)
		next.Sequence = 3
		if _, err := rec.Apply(t.Context(), next); err == nil || strings.Contains(err.Error(), "no usable starting state") {
			t.Errorf("want the stopped recorder to refuse input 3, got %v", err)
		}
	})
	t.Run("hash_field_only/handler", func(t *testing.T) {
		h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
		in := boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
		wrong := in
		wrong.PayloadHash = event.HashPayload([]byte("other"))
		w := WithAccountState(&substituteHandler{Handler: h, honest: wrong}, BoostState(h))
		w.AwaitApproval()
		checkBoostCommitted(t, h, w, opening, in, boostApproval(h, "first_holdings"))
	})
	t.Run("same_instants_other_zone", func(t *testing.T) {
		// Times compare as instants, as canonical envelope bytes render them.
		h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
		in := boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
		zoned := in
		zone := time.FixedZone("UTC-5", -5*3600)
		zoned.EventTime, zoned.RecordedAt = in.EventTime.In(zone), in.RecordedAt.In(zone)
		w := WithAccountState(&substituteHandler{Handler: h, honest: zoned}, BoostState(h))
		w.AwaitApproval()
		checkBoostCommitted(t, h, w, opening, in, boostApproval(h, "first_holdings"))
	})
	t.Run("refused_leaves_empty", func(t *testing.T) {
		h, w := boostOpening(t, true)
		in := boostApprovalInput(t, h, boostApproval(h, "fresh_with_book_latched"))
		in.ConfigurationHash = event.HashPayload([]byte("foreign"))
		out, err := w.Apply(t.Context(), in)
		if err == nil || h.approved || !w.noUsableStart {
			t.Fatalf("want the approval refused: %v", err)
		}
		checkOpeningBooks(t, checkBoostStart(t, h, in, out, "required-approval-not-accepted"), nil)
		checkNoAcceptedIdentity(t, h)
	})
	t.Run("second_refused_keeps_first", func(t *testing.T) {
		h, w := boostOpening(t, true)
		a := boostApproval(h, "first_holdings")
		in := boostApprovalInput(t, h, a)
		if _, err := w.Apply(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		b := boostApproval(h, "first_holdings")
		b.StartingBook.TotalCash = 9000.25
		second := boostApprovalInput(t, h, b)
		second.ID = "approval-2"
		if _, err := h.Apply(t.Context(), second); err == nil || !strings.Contains(err.Error(), "an approval comes once") {
			t.Fatalf("want the second approval refused, got %v", err)
		}
		build := BoostState(h)
		if s, err := build(StateResult{Opening: w.opening, Input: second, ApprovalDisposition: "accepted"}); err == nil || !strings.Contains(err.Error(), identity) || !reflect.DeepEqual(s, event.AccountStatePayload{}) {
			t.Fatalf("want the identity refusal for the second approval, got %v", err)
		}
		s, err := build(StateResult{Opening: w.opening, Input: in, ApprovalDisposition: "accepted", evidence: &acceptance{by: []*Handler{h}}})
		if err != nil {
			t.Fatal(err)
		}
		checkOpeningBooks(t, s, &a)
	})
	t.Run("restart_without_approval", func(t *testing.T) {
		h, w, opening, honest, sub := boostSubstitution(t, "first_holdings", func(a *event.OperatorRunApprovedPayload, in *event.Envelope) {
			a.StartingBook.TotalCash = 9000.25
			reencode(t, *a, in)
		})
		_, buf, _, err := recordBoost(t, h, w, opening, sub)
		if err == nil {
			t.Fatal("the substitution must not commit")
		}
		recovered, err := journal.RecoverLog(buf)
		if err != nil || recovered.Torn != nil || len(recovered.Entries) != 1 {
			t.Fatalf("want configuration-only recovery, got %d entries, %v", len(recovered.Entries), err)
		}
		fresh, _, _ := newBoostOpening(t, event.TradingModeDryRun)
		fw := WithAccountState(fresh, BoostState(fresh))
		fw.AwaitApproval()
		if _, err := fw.Apply(t.Context(), recovered.Entries[0].Envelope); err != nil {
			t.Fatal(err)
		}
		checkNoAcceptedIdentity(t, fresh)
		for _, in := range []event.Envelope{honest, sub} {
			if s, err := BoostState(fresh)(StateResult{Opening: fw.opening, Input: in, ApprovalDisposition: "accepted"}); err == nil || !reflect.DeepEqual(s, event.AccountStatePayload{}) {
				t.Fatalf("an opening built before the approval is applied again must be refused, got %v", err)
			} else if !strings.Contains(err.Error(), "unsupported Boost opening input or disposition") {
				t.Fatalf("want the unapproved handler's refusal, got %v", err)
			}
		}
		// A handler marked approved that holds no identity still refuses
		// the honest approval: the identity, not the flag, seeds the books.
		fresh.approved = true
		if s, err := BoostState(fresh)(StateResult{Opening: fw.opening, Input: honest, ApprovalDisposition: "accepted"}); err == nil || !strings.Contains(err.Error(), identity) || !reflect.DeepEqual(s, event.AccountStatePayload{}) {
			t.Fatalf("want the identity refusal with no accepted identity, got %v", err)
		}
	})
	t.Run("replayed_reordered_keys", func(t *testing.T) {
		h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
		a := boostApproval(h, "first_holdings")
		encoded := boostApprovalInput(t, h, a)
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(encoded.Payload, &keys); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(keys)
		if err != nil || string(raw) == string(encoded.Payload) {
			t.Fatalf("fixture must reorder keys: %v", err)
		}
		reordered := encoded
		reordered.Payload, reordered.PayloadHash = raw, event.HashPayload(raw)
		// The handler names the bytes it was given, not a re-encoding.
		w := WithAccountState(h, BoostState(h))
		w.AwaitApproval()
		checkBoostCommitted(t, h, w, opening, reordered, a)
		h, _, opening = newBoostOpening(t, event.TradingModeDryRun)
		w = WithAccountState(&substituteHandler{Handler: h, honest: reordered}, BoostState(h))
		w.AwaitApproval()
		checkBoostOpeningRefusal(t, h, w, opening, encoded, "accepted", false, identity)
	})
	// The handler accepts an approval by its configuration, schema version
	// and payload; the envelope's source, strategy version, sequence and
	// both times are part of what it accepted, so a copy that changes only
	// one of those is not it.
	for _, tc := range []struct {
		name   string
		change func(*event.Envelope)
	}{
		{"accepted_other_source", func(in *event.Envelope) { in.Source = "operator" }},
		{"accepted_other_strategy_version", func(in *event.Envelope) { in.StrategyVersion = "other-build" }},
		{"accepted_other_sequence", func(in *event.Envelope) { in.Sequence = 3 }},
		{"accepted_other_event_time", func(in *event.Envelope) { in.EventTime = in.EventTime.Add(time.Nanosecond) }},
		{"accepted_other_recorded_at", func(in *event.Envelope) { in.RecordedAt = in.RecordedAt.Add(time.Nanosecond) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
			sub := boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
			honest := sub
			tc.change(&honest)
			w := WithAccountState(&substituteHandler{Handler: h, honest: honest}, BoostState(h))
			w.AwaitApproval()
			checkBoostOpeningRefusal(t, h, w, opening, sub, "accepted", false, identity)
			if !h.approved {
				t.Fatal("the bound handler did not accept the changed approval")
			}
		})
	}
}

// checkNoAcceptedIdentity requires a handler that accepted nothing to hold
// no approval identity (ADR 0030 §§1–2).
func checkNoAcceptedIdentity(t *testing.T, h *Handler) {
	t.Helper()
	if h.approved || h.accepted != (approvalIdentity{}) {
		t.Fatalf("a handler that accepted no approval holds identity %+v", h.accepted)
	}
}

// forgingHandler substitutes the test's Apply to probe the opening evidence
// (ADR 0030 §1). The identity_cleared case also clears the handler's
// accepted identity directly.
type forgingHandler struct {
	*Handler
	apply func(ctx context.Context, in event.Envelope) ([]event.Envelope, error)
}

func (f *forgingHandler) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	return f.apply(ctx, in)
}

// armedBoost returns an armed Boost handler that has applied the configuration
// directly, outside any writer.
func armedBoost(t *testing.T) (*Handler, event.Envelope) {
	t.Helper()
	h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
	h.AwaitApproval()
	if out, err := h.Apply(t.Context(), opening); err != nil || len(out) != 0 {
		t.Fatalf("configuration: %d decisions, %v", len(out), err)
	}
	return h, opening
}

// boostCashPair is an honest first_holdings approval and a valid substitute
// with cash 9000.25, the same ID and schema version and a recomputed
// payload hash, so only the builder can stop it.
func boostCashPair(t *testing.T, h *Handler) (honest, sub event.Envelope) {
	t.Helper()
	honest = boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
	a := boostApproval(h, "first_holdings")
	a.StartingBook.TotalCash = 9000.25
	sub = honest
	reencode(t, a, &sub)
	if len(sub.Payload) != len(honest.Payload) || bytes.Equal(sub.Payload, honest.Payload) {
		t.Fatal("fixture must differ from the honest approval in bytes of the same length")
	}
	return honest, sub
}

// A Boost accepted opening states comparison books only if the handler the
// builder is bound to accepted, in the writer's own call for input 2, the
// bytes the writer received and the recorder records (ADR 0030 §§1–2, 4).
func TestBoostOpeningAcceptedInThisApply(t *testing.T) {
	const (
		thisApply = "this Boost handler did not accept this approval in this Apply"
		identity  = "the accepted approval is not the one this Boost handler accepted"
	)
	t.Run("honest", func(t *testing.T) {
		h, w, opening := newBoostOpening(t, event.TradingModeDryRun)
		w.AwaitApproval()
		honest, _ := boostCashPair(t, h)
		checkBoostCommitted(t, h, w, opening, honest, boostApproval(h, "first_holdings"))
	})
	t.Run("dry_bar", func(t *testing.T) {
		h, w := boostOpening(t, false)
		in := boostOpeningBar(t, h, h.cfg.Boost.InstrumentID)
		out, err := w.Apply(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		checkOpeningBooks(t, checkBoostStart(t, h, in, out, "dry"), nil)
	})
	t.Run("refused_approval", func(t *testing.T) {
		h, w := boostOpening(t, true)
		in := boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
		in.ConfigurationHash = event.HashPayload([]byte("foreign"))
		out, err := w.Apply(t.Context(), in)
		if err == nil || h.approved {
			t.Fatalf("want the approval refused: %v", err)
		}
		checkOpeningBooks(t, checkBoostStart(t, h, in, out, "required-approval-not-accepted"), nil)
	})
	// An approval the handler accepts before the decorator fails is a
	// refused start: the builder never reaches the accepted case.
	t.Run("accept_then_error", func(t *testing.T) {
		h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
		_, sub := boostCashPair(t, h)
		d := &forgingHandler{Handler: h}
		d.apply = func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := h.Apply(ctx, in)
			if in.Sequence == 2 && err == nil {
				return out, errors.New("decorator failed after the handler accepted")
			}
			return out, err
		}
		w := WithAccountState(d, BoostState(h))
		w.AwaitApproval()
		checkBoostOpeningRefusal(t, h, w, opening, sub, "required-approval-not-accepted", true, "unsupported Boost opening input or disposition")
		if !h.approved {
			t.Fatal("the handler did not accept the approval")
		}
	})
	inPlace := func(h *Handler, honest []byte) *forgingHandler {
		d := &forgingHandler{Handler: h}
		d.apply = func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			if in.Sequence == 2 {
				copy(in.Payload, honest)
			}
			return h.Apply(ctx, in)
		}
		return d
	}
	t.Run("in_place/opening", func(t *testing.T) {
		h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
		honest, sub := boostCashPair(t, h)
		w := WithAccountState(inPlace(h, honest.Payload), BoostState(h))
		w.AwaitApproval()
		checkBoostOpeningRefusal(t, h, w, opening, sub, "accepted", false, identity)
		if h.accepted != acceptedIdentity(honest) {
			t.Fatal("the handler did not accept the honest bytes written in place")
		}
	})
	t.Run("in_place/builder_bytes", func(t *testing.T) {
		h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
		honest, sub := boostCashPair(t, h)
		want := bytes.Clone(sub.Payload)
		var built []byte
		build := BoostState(h)
		w := WithAccountState(inPlace(h, honest.Payload), func(r StateResult) (event.AccountStatePayload, error) {
			if r.Input.Sequence == 2 {
				built = bytes.Clone(r.Input.Payload)
			}
			return build(r)
		})
		w.AwaitApproval()
		if _, err := w.Apply(t.Context(), opening); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Apply(t.Context(), sub)
		if !bytes.Equal(built, want) {
			t.Fatalf("the builder read %s, want the bytes the writer received", built)
		}
	})
	t.Run("identity_cleared", func(t *testing.T) {
		h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
		in := boostApprovalInput(t, h, boostApproval(h, "fresh_with_book_latched"))
		d := &forgingHandler{Handler: h}
		d.apply = func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := h.Apply(ctx, in)
			if in.Sequence == 2 {
				h.accepted = approvalIdentity{}
			}
			return out, err
		}
		w := WithAccountState(d, BoostState(h))
		w.AwaitApproval()
		checkBoostOpeningRefusal(t, h, w, opening, in, "accepted", false, identity)
	})
	t.Run("no_acceptance_in_this_apply", func(t *testing.T) {
		h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
		in := boostApprovalInput(t, h, boostApproval(h, "fresh_with_book_latched"))
		d := &forgingHandler{Handler: h}
		d.apply = func(ctx context.Context, e event.Envelope) ([]event.Envelope, error) {
			if e.Sequence != 1 {
				return nil, nil
			}
			out, err := h.Apply(ctx, e)
			// h accepts the same input directly, outside the writer's call.
			if _, err := h.Apply(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			return out, err
		}
		w := WithAccountState(d, BoostState(h))
		w.AwaitApproval()
		checkBoostOpeningRefusal(t, h, w, opening, in, "accepted", false, thisApply)
		if h.accepted != acceptedIdentity(in) {
			t.Fatal("the handler's identity must match the input, so only the call evidence refuses it")
		}
	})
	t.Run("other_handler", func(t *testing.T) {
		h2, opening := armedBoost(t)
		honest, _ := boostCashPair(t, h2)
		if _, err := h2.Apply(t.Context(), honest); err != nil {
			t.Fatal(err)
		}
		h1, _, _ := newBoostOpening(t, event.TradingModeDryRun)
		w := WithAccountState(h1, BoostState(h2))
		w.AwaitApproval()
		checkBoostOpeningRefusal(t, h2, w, opening, honest, "accepted", false, thisApply)
		if !h1.approved {
			t.Fatal("the writer's handler did not accept the approval")
		}
	})
	t.Run("other_handler_substituted", func(t *testing.T) {
		h2, opening := armedBoost(t)
		honest, sub := boostCashPair(t, h2)
		if _, err := h2.Apply(t.Context(), sub); err != nil {
			t.Fatal(err)
		}
		h1, _, _ := newBoostOpening(t, event.TradingModeDryRun)
		w := WithAccountState(&substituteHandler{Handler: h1, honest: honest}, BoostState(h2))
		w.AwaitApproval()
		checkBoostOpeningRefusal(t, h2, w, opening, sub, "accepted", false, thisApply)
		if !h1.approved || h2.accepted != acceptedIdentity(sub) {
			t.Fatal("fixture: h1 must accept the honest approval and h2 the substitute")
		}
	})
	// An embedding decorator D inherits h2's arming and stamp and forwards
	// to h1; none of its variants can name h2 as the accepting handler.
	for _, tc := range []struct {
		name     string
		approved bool // h2 accepted the substitute directly beforehand
		apply    func(t *testing.T, h1, h2 *Handler, honest, sub event.Envelope, config *context.Context) func(context.Context, event.Envelope) ([]event.Envelope, error)
	}{
		{"forwarded_ctx", true, func(t *testing.T, h1, h2 *Handler, honest, sub event.Envelope, _ *context.Context) func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.Sequence == 2 {
					in = honest
				}
				return h1.Apply(ctx, in)
			}
		}},
		{"dropped_ctx", true, func(t *testing.T, h1, h2 *Handler, honest, sub event.Envelope, _ *context.Context) func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.Sequence == 2 {
					in = honest
				}
				return h1.Apply(context.Background(), in)
			}
		}},
		{"second_apply_refused", true, func(t *testing.T, h1, h2 *Handler, honest, sub event.Envelope, _ *context.Context) func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.Sequence != 2 {
					return h1.Apply(ctx, in)
				}
				if _, err := h2.Apply(ctx, sub); err == nil || !strings.Contains(err.Error(), "an approval comes once") {
					t.Errorf("want h2 to refuse a second approval, got %v", err)
				}
				return h1.Apply(ctx, honest)
			}
		}},
		{"two_acceptances", false, func(t *testing.T, h1, h2 *Handler, honest, sub event.Envelope, _ *context.Context) func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.Sequence != 2 {
					return h1.Apply(ctx, in)
				}
				if _, err := h2.Apply(ctx, sub); err != nil {
					t.Fatal(err)
				}
				return h1.Apply(ctx, honest)
			}
		}},
		{"two_acceptances_bound_last", false, func(t *testing.T, h1, h2 *Handler, honest, sub event.Envelope, _ *context.Context) func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.Sequence != 2 {
					return h1.Apply(ctx, in)
				}
				if _, err := h1.Apply(ctx, honest); err != nil {
					t.Fatal(err)
				}
				return h2.Apply(ctx, sub)
			}
		}},
		{"config_ctx_reused", false, func(t *testing.T, h1, h2 *Handler, honest, sub event.Envelope, config *context.Context) func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.Sequence != 2 {
					*config = ctx
					return h1.Apply(ctx, in)
				}
				return h2.Apply(*config, sub)
			}
		}},
		{"accepted_in_config_call", false, func(t *testing.T, h1, h2 *Handler, honest, sub event.Envelope, _ *context.Context) func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.Sequence != 1 {
					return h1.Apply(ctx, honest)
				}
				out, err := h1.Apply(ctx, in)
				if _, err := h2.Apply(ctx, sub); err != nil {
					t.Fatal(err)
				}
				return out, err
			}
		}},
	} {
		t.Run("embedding_decorator/"+tc.name, func(t *testing.T) {
			h2, opening := armedBoost(t)
			honest, sub := boostCashPair(t, h2)
			if tc.approved {
				if _, err := h2.Apply(t.Context(), sub); err != nil {
					t.Fatal(err)
				}
			}
			h1, _, _ := newBoostOpening(t, event.TradingModeDryRun)
			h1.AwaitApproval()
			var config context.Context
			d := &forgingHandler{Handler: h2, apply: tc.apply(t, h1, h2, honest, sub, &config)}
			w := WithAccountState(d, BoostState(h2))
			w.AwaitApproval()
			checkBoostOpeningRefusal(t, h2, w, opening, sub, "accepted", false, thisApply)
			if h2.accepted != acceptedIdentity(sub) {
				t.Fatal("fixture: h2 must hold the substitute's identity, so only the call evidence refuses it")
			}
		})
	}
	// The slot sees only calls made with the writer's context (StateHandler,
	// docs/manual/engine.md, "Account state in tests"). A decorator can
	// hide h1's acceptance under its own context. Only h2 appears in the
	// slot, so the writer commits the book h2 accepted.
	t.Run("residual/delegating_decorator", func(t *testing.T) {
		h2, _, opening := newBoostOpening(t, event.TradingModeDryRun)
		honest, sub := boostCashPair(t, h2)
		h1, _ := armedBoost(t)
		d := &forgingHandler{Handler: h2}
		d.apply = func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			if in.Sequence == 2 {
				if _, err := h1.Apply(context.Background(), honest); err != nil {
					t.Fatal(err)
				}
			}
			return h2.Apply(ctx, in)
		}
		w := WithAccountState(d, BoostState(h2))
		w.AwaitApproval()
		a := boostApproval(h2, "first_holdings")
		a.StartingBook.TotalCash = 9000.25
		checkBoostCommitted(t, h2, w, opening, sub, a)
		if h1.accepted != acceptedIdentity(honest) {
			t.Fatal("fixture: h1 must accept the honest approval")
		}
	})
	// The bound handler, approved beforehand, accepts another input in the
	// writer's call: no transition to approved, so nothing is noted.
	t.Run("approved_before_then_other_input", func(t *testing.T) {
		h, opening := armedBoost(t)
		in := boostApprovalInput(t, h, boostApproval(h, "fresh_with_book_latched"))
		if _, err := h.Apply(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		bar := boostOpeningBar(t, h, h.cfg.Boost.InstrumentID)
		d := &forgingHandler{Handler: h}
		d.apply = func(ctx context.Context, e event.Envelope) ([]event.Envelope, error) {
			if e.Sequence != 2 {
				return nil, nil
			}
			if _, err := h.Apply(ctx, bar); err != nil {
				t.Fatal(err)
			}
			return nil, nil
		}
		var slot []*Handler
		build := BoostState(h)
		w := WithAccountState(d, func(r StateResult) (event.AccountStatePayload, error) {
			if r.Input.Sequence == 2 && r.evidence != nil {
				slot = append([]*Handler(nil), r.evidence.by...)
			}
			return build(r)
		})
		w.AwaitApproval()
		checkBoostOpeningRefusal(t, h, w, opening, in, "accepted", false, thisApply)
		if len(slot) != 0 {
			t.Fatalf("want an empty slot, got %v", slot)
		}
	})
	// The evidence ends with the writer's call: a result a builder saved
	// cannot authorize an opening afterwards, even if a handler accepts an
	// approval through the call's saved context (ADR 0030 §§1, 4).
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("captured_result_expires/late_acceptance=%t", late), func(t *testing.T) {
			h, _, opening := newBoostOpening(t, event.TradingModeDryRun)
			honest, _ := boostCashPair(t, h)
			var saved StateResult
			var savedCtx context.Context
			d := &forgingHandler{Handler: h}
			d.apply = func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.Sequence == 2 && late {
					savedCtx = ctx
					return nil, nil
				}
				return h.Apply(ctx, in)
			}
			build := BoostState(h)
			w := WithAccountState(d, func(r StateResult) (event.AccountStatePayload, error) {
				if r.Input.Sequence == 2 {
					saved = r
				}
				return build(r)
			})
			w.AwaitApproval()
			if _, err := w.Apply(t.Context(), opening); err != nil {
				t.Fatal(err)
			}
			out, err := w.Apply(t.Context(), honest)
			if late {
				if err == nil {
					t.Fatal("the writer's call accepted nothing, so its opening must be refused")
				}
				if _, err := h.Apply(savedCtx, honest); err != nil || !h.approved {
					t.Fatalf("late acceptance: %v", err)
				}
			} else if err != nil || len(out) != 1 {
				t.Fatalf("honest opening: %d decisions, %v", len(out), err)
			}
			s, err := BoostState(h)(saved)
			if err == nil || !strings.Contains(err.Error(), thisApply) || !reflect.DeepEqual(s, event.AccountStatePayload{}) {
				t.Fatalf("a saved result authorized another opening: %v", err)
			}
		})
	}
	// The note emits nothing: a handler applied with and without a slot in
	// its context returns identical output, a refusal included.
	t.Run("plain_apply_unchanged", func(t *testing.T) {
		plain, _ := armedBoost(t)
		slotted, _ := armedBoost(t)
		honest, sub := boostCashPair(t, plain)
		second := sub
		second.ID = "approval-2"
		ev := &acceptance{}
		ctx := context.WithValue(t.Context(), acceptanceKey{}, ev)
		for _, in := range []event.Envelope{honest, second} {
			out1, err1 := plain.Apply(t.Context(), in)
			out2, err2 := slotted.Apply(ctx, in)
			if !reflect.DeepEqual(out1, out2) || (err1 == nil) != (err2 == nil) || err1 != nil && err1.Error() != err2.Error() {
				t.Fatalf("%s: output differs with a slot: %v / %v, %v / %v", in.ID, out1, out2, err1, err2)
			}
		}
		if plain.accepted != slotted.accepted || !plain.approved || len(ev.by) != 1 || ev.by[0] != slotted {
			t.Fatalf("want one note of the slotted handler, got %v", ev.by)
		}
		// A nil context reaches the handler without a panic.
		var none context.Context
		fresh, _ := armedBoost(t)
		if _, err := fresh.Apply(none, honest); err != nil || !fresh.approved {
			t.Fatalf("nil context: %v", err)
		}
	})
	// The Momentum control: identical fresh handlers, with and without a
	// slot, return the same envelopes and errors, and only a successful
	// acceptance notes its handler, once (ADR 0030 §§1–2).
	t.Run("plain_apply_unchanged/momentum", func(t *testing.T) {
		same := func(t *testing.T, plain, slotted *Handler, ctx context.Context, in event.Envelope) error {
			t.Helper()
			out1, err1 := plain.Apply(t.Context(), in)
			out2, err2 := slotted.Apply(ctx, in)
			if !reflect.DeepEqual(out1, out2) || (err1 == nil) != (err2 == nil) || err1 != nil && err1.Error() != err2.Error() {
				t.Fatalf("%s: output differs with a slot: %v / %v, %v / %v", in.ID, out1, out2, err1, err2)
			}
			return err2
		}
		t.Run("accepted_then_second", func(t *testing.T) {
			plain, _ := momentumOpening(t, momentumOpeningConfig(), true)
			slotted, _ := momentumOpening(t, momentumOpeningConfig(), true)
			ev := &acceptance{}
			ctx := context.WithValue(t.Context(), acceptanceKey{}, ev)
			first := momentumApprovalInput(t, plain, openingIRAApproval())
			if err := same(t, plain, slotted, ctx, first); err != nil {
				t.Fatal(err)
			}
			if !ev.only(slotted) {
				t.Errorf("first approval must note only the accepting handler, got %v", ev.by)
			}
			second := momentumApprovalInput(t, plain, carriedIRAApproval())
			second.ID, second.Sequence = "second", 3
			ev = &acceptance{}
			ctx = context.WithValue(t.Context(), acceptanceKey{}, ev)
			if err := same(t, plain, slotted, ctx, second); err == nil || !strings.Contains(err.Error(), "an approval comes once") {
				t.Fatalf("want the second approval refused, got %v", err)
			}
			if !plain.approved || !slotted.approved || len(ev.by) != 0 {
				t.Fatalf("both handlers must stay approved without another note, got %v", ev.by)
			}
			checkAcceptedRecord(t, slotted, first)
		})
		t.Run("acceptance_stamp_failure", func(t *testing.T) {
			plain, _ := momentumOpening(t, momentumOpeningConfig(), true)
			slotted, _ := momentumOpening(t, momentumOpeningConfig(), true)
			ev := &acceptance{}
			ctx := context.WithValue(t.Context(), acceptanceKey{}, ev)
			in := momentumApprovalInput(t, plain, openingIRAApproval())
			in.ID = "" // RunApprovalAcceptedPayload.Validate requires the approval ID.
			if err := same(t, plain, slotted, ctx, in); err == nil || !strings.Contains(err.Error(), "approval id is required") {
				t.Fatalf("want the acceptance stamp to fail, got %v", err)
			}
			if !slotted.approved || len(ev.by) != 0 {
				t.Fatalf("a failed acceptance noted %v", ev.by)
			}
		})
	})
	// A nil context carries no evidence: the opening is refused, not a panic.
	t.Run("nil_ctx", func(t *testing.T) {
		h, w := boostOpening(t, true)
		honest, _ := boostCashPair(t, h)
		var none context.Context
		out, err := w.Apply(none, honest)
		if !h.approved {
			t.Fatalf("the handler did not accept the approval: %v", err)
		}
		checkNoBoostStart(t, w, honest, out, err, thisApply)
	})
}

// A failed section must leave the link and standing at the last complete
// state (ADR 0030 §§1–2). Probe the builder directly, since a recorder
// stops on a build error.
func TestBoostStateSectionFailure(t *testing.T) {
	_, r := startBook(t, true)
	r.commitBook(t, bookSnapshot(t, r.Handler, "x:account.snapshot", 3, bookAt, 8530))

	// The switch changes the standing, but its ID belongs to the snapshot's
	// reconciliation, so the book section fails after the standing is written.
	in := laterInput(t, r.Handler, "switch")
	in.ID, in.Sequence = "x:"+event.ReconciliationEventType, 4
	if _, err := r.Handler.Apply(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	p, err := r.writer.build(StateResult{Input: in})
	if err == nil || !strings.Contains(err.Error(), "pairs with") {
		t.Fatalf("want a book pairing error, got %v", err)
	}
	if !reflect.DeepEqual(p, event.AccountStatePayload{}) {
		t.Error("failed section returned a partial state")
	}

	next := bookSnapshot(t, r.Handler, "y:account.snapshot", 5, bookAt.Add(time.Hour), 8530)
	if _, err := r.Handler.Apply(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	p, err = r.writer.build(StateResult{Input: next})
	if err != nil {
		t.Fatal(err)
	}
	if p.PreviousStateID == nil || *p.PreviousStateID != "account-state:3" {
		t.Error("failed section advanced the previous state link")
	}
	if len(p.Standing) != 1 || p.Standing[0].KillSwitchInputID == nil || *p.Standing[0].KillSwitchInputID != in.ID {
		t.Errorf("want the switch change since the last complete state, got %+v", p.Standing)
	}
}

// Only an accepted approval can start Boost latched (ADR 0030 §2).
// Even a refused approval whose payload says true contributes no state.
func TestBoostOpeningLatch(t *testing.T) {
	for _, kind := range []string{"dry_bar_latched", "refused_approval_latched", "accepted_fresh_with_book_latched"} {
		t.Run(kind, func(t *testing.T) {
			r, config := dryBuy.recorder(t)
			if _, err := r.rec.Apply(t.Context(), config); err != nil {
				t.Fatal(err)
			}
			in := boostApprovalInput(t, r.Handler, boostApproval(r.Handler, "fresh_with_book_latched"))
			resume := dryBuy.resume
			disposition := "required-approval-not-accepted"
			switch kind {
			case "accepted_fresh_with_book_latched":
				out, err := r.rec.Apply(t.Context(), in)
				if err != nil || !checkBoostStart(t, r.Handler, in, out, "accepted").Strategy.Boost.Latched {
					t.Fatalf("accepted latch: %v", err)
				}
				if !resume(t, r.log.Bytes()).latched {
					t.Fatal("resume lost the approved latch")
				}
				return
			case "dry_bar_latched":
				disposition = "dry"
				resume = laterStart{mode: event.TradingModeDryRun}.start
				r = resume(t, r.log.Bytes())
				in = boostOpeningBar(t, r.Handler, "SPY")
			case "refused_approval_latched":
				in.ConfigurationHash = event.HashPayload([]byte("foreign"))
			}
			for _, run := range []*laterRun{r, resume(t, r.log.Bytes())} {
				failOrder(t, run, in, "the Boost opening holds a latch no accepted approval states", func(run *laterRun, x *StateResult) {
					if run.latched || x.ApprovalDisposition != disposition || (x.Err != nil) != (disposition != "dry") {
						t.Fatalf("unexpected opening: %s, %v", x.ApprovalDisposition, x.Err)
					}
					run.latched = true
				})
			}
		})
	}
}
