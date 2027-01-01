package targetweight

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

type laterRun struct {
	*boostOpeningProbe
	writer *stateWriter
	rec    *journal.Recorder
	log    durableLog
	// book is the run-local book memory bound to the final handler's
	// builder, read back by the book tests (ADR 0030 §2).
	book *boostBook
}

type laterStart struct {
	mode       string
	deciding   bool
	approvedAt time.Time
}

func (s laterStart) start(t *testing.T, resume []byte) *laterRun {
	t.Helper()
	h, w, config := newBoostOpening(t, s.mode)
	if h.cfg.Mode != s.mode {
		t.Fatalf("want mode %s, got %s", s.mode, h.cfg.Mode)
	}
	approved := s.mode != event.TradingModeDryRun
	var recovered journal.Recovery
	if resume != nil {
		var err error
		recovered, err = journal.RecoverLog(bytes.NewReader(resume))
		if err != nil || recovered.Torn != nil || len(recovered.Entries) == 0 {
			t.Fatalf("recover: %v, torn %v", err, recovered.Torn)
		}
	}
	if !approved {
		// A fresh dry run defaults to a quiet close. On resume only the
		// recorded configuration sets the decision boundary (ADR 0027 §6).
		at := refusalAt.Add(time.Hour)
		if resume != nil {
			at = recovered.Entries[0].Envelope.EventTime
		} else if s.deciding {
			at = refusalAt
		}
		config.EventTime, config.RecordedAt = at, at
		var err error
		h, err = New(h.strategyVersion, h.cfg, Options{DecideFrom: at})
		if err != nil {
			t.Fatal(err)
		}
		w = WithAccountState(h, BoostState(h))
	}
	if resume != nil {
		config = recovered.Entries[0].Envelope
	}
	if !config.EventTime.Equal(h.decideFrom) || !config.RecordedAt.Equal(h.decideFrom) {
		t.Fatalf("configuration at %v/%v, handler decides from %v", config.EventTime, config.RecordedAt, h.decideFrom)
	}
	r := &laterRun{boostOpeningProbe: &boostOpeningProbe{Handler: h}, writer: w, book: newBoostBook(h)}
	w.inner, w.build = r.boostOpeningProbe, boostStateWith(h, r.book)
	if approved {
		w.AwaitApproval()
	}
	log, err := journal.CreateLog(&r.log, journal.NewLogHeader(h.hash, h.strategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	r.rec = journal.NewAccountStateRecorder(w, log, journal.DefaultMaxRecords)
	if resume != nil {
		if err := journal.Resume(t.Context(), r.rec, r.rec, recovered); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(r.log.Bytes(), resume) {
			t.Fatal("resume changed the committed bytes")
		}
		return r
	}
	if out, err := r.rec.Apply(t.Context(), config); err != nil || len(out) != 0 {
		t.Fatalf("configuration: %v, %v", out, err)
	}
	in, disposition := boostOpeningBar(t, h, "SPY"), "dry"
	if approved {
		a := boostApproval(h, "first_holdings")
		if !s.approvedAt.IsZero() {
			a.ApprovedAt = s.approvedAt
		}
		in, disposition = boostApprovalInput(t, h, a), "accepted"
	}
	out, err := r.rec.Apply(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	checkBoostStart(t, h, in, out, disposition)
	return r
}

var laterDepositAt = time.Date(2026, 6, 2, 4, 0, 0, 0, time.UTC)

func laterInput(t *testing.T, h *Handler, kind string) event.Envelope {
	t.Helper()
	a := h.cfg.AccountID
	o := event.OrderReleasedPayload{AccountID: a, ClientOrderID: "tw-unknown", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 7, LimitPrice: 10}
	switch kind {
	case "bar", "second_bar":
		in := boostOpeningBar(t, h, "SPY")
		in.ID = "bar:second"
		if kind == "bar" {
			var bar event.CompletedBarAdjustedPayload
			if err := json.Unmarshal(in.Payload, &bar); err != nil {
				t.Fatal(err)
			}
			bar.PeriodEnd = refusalAt.Add(24 * time.Hour)
			in = reportOf(t, h, "bar:later", in.Type, in.SchemaVersion, bar)
			in.Source = "marketdata"
		}
		return in
	case "session", "deciding_session":
		in := reportOf(t, h, "session", event.SessionClosedEventType, event.SessionClosedSchemaVersion,
			event.SessionClosedPayload{PeriodEnd: refusalAt, InstrumentIDs: []string{"SPY"}})
		in.Source = "marketdata"
		return in
	case "mark", "successor":
		at := laterDepositAt.Add(time.Hour)
		if kind == "successor" {
			at = at.Add(time.Hour)
		}
		in := reportOf(t, h, kind, event.MarkRecordedEventType, event.MarkRecordedSchemaVersion,
			event.MarkRecordedPayload{InstrumentID: "SPY", Price: 100, AsOf: at, Source: event.AdapterIBKR})
		in.Source = h.cfg.Adapter
		return in
	case "switch", "engaged_switch", "second_disengage":
		at := refusalAt
		if kind == "second_disengage" {
			at = at.Add(time.Hour)
		}
		return reportOf(t, h, kind, event.KillSwitchEventType, event.KillSwitchSchemaVersion,
			event.KillSwitchPayload{AccountID: a, AsOf: at, Operator: "owner", Detail: kind, Engaged: kind == "engaged_switch"})
	case "cash_movement":
		return reportOf(t, h, "ibkr-flex:T1", event.CashMovementEventType, event.CashMovementTransferVersion,
			event.CashMovementPayload{AsOf: laterDepositAt, Amount: 1000, Currency: "USD", EquityBefore: 20000, TransactionID: "T1"})
	case "cost":
		return reportOf(t, h, "ibkr-flex:C1", event.CostEventType, event.CostSchemaVersion,
			event.CostPayload{AsOf: refusalAt, Kind: event.CostFee, Amount: -1, Currency: "USD", TransactionID: "C1"})
	case "flex_status":
		return reportOf(t, h, "ibkr-flex-status:1", event.FlexStatusEventType, event.FlexStatusSchemaVersion,
			event.FlexStatusPayload{AccountID: a, State: event.FlexStateRunning, CheckedAt: refusalAt})
	case "corporate_action":
		return reportOf(t, h, kind, event.MarketCorporateActionEventType, event.MarketCorporateActionSchemaVersion,
			event.CorporateActionPayload{InstrumentID: "SPY", EffectiveAt: refusalAt, Kind: event.CorporateActionKindDividend, CashAmount: 17.25, Currency: "USD"})
	case "recovered":
		// The recovered latch and target follow ADR 0026 point 5 (docs/manual/boost.md).
		p := event.TargetsDecidedPayload{AccountID: a, StrategyID: "boost", DecisionTime: refusalAt, SessionPeriodEnd: refusalAt,
			Outcome: event.TargetsOutcomeDecided,
			Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 1.47}},
			Boost:   event.BoostFigures{InstrumentID: "SPY", LatchedAfter: true, Close: 100}}
		return reportOf(t, h, kind, event.TargetsDecidedEventType, p.SchemaVersion(), p)
	case "refused_clearance":
		return reportOf(t, h, kind, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion,
			event.RebalanceClearedPayload{AccountID: a, AsOf: refusalAt, DecisionID: "d",
				ClientOrderIDs: []string{o.ClientOrderID}, Operator: "owner", Detail: "never sent"})
	case "refused_retirement":
		typ, v, p := retirementOf(o)
		return reportOf(t, h, "retire", typ, v, p)
	case "undecodable":
		in := laterInput(t, h, "refused_lifecycle")
		in.Payload = bytes.Replace(in.Payload, []byte(`"quantity":7`), []byte(`"quantity":"seven"`), 1)
		in.PayloadHash = event.HashPayload(in.Payload)
		return in
	case "dry_status", "refused_lifecycle":
		p := event.LimitOrderLifecyclePayload{AccountID: a, ClientOrderID: o.ClientOrderID, OrderID: "order:11:7", InstrumentID: "SPY", Side: o.Side,
			Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity,
			LimitPrice: o.LimitPrice, OccurredAt: refusalAt}
		return reportOf(t, h, "status", event.OrderLifecycleEventType, p.SchemaVersion(), p)
	case "refused_fill":
		return unsupportedBoostInput(t, h, "unknown_fill")
	case "broker_clear":
		return unsupportedBoostInput(t, h, "broker_no_release")
	case "margin":
		return unsupportedBoostInput(t, h, "margin_no_release")
	default:
		return unsupportedBoostInput(t, h, kind)
	}
}

// Each injected reference alone makes empty order replacements unsafe (ADR 0030 §§2, 4).
func injectLaterHistory(h *Handler, kind string) {
	o := event.OrderReleasedPayload{ClientOrderID: "tw-history"}
	switch kind {
	case "history_released":
		h.released = map[string]event.OrderReleasedPayload{o.ClientOrderID: o}
	case "history_working":
		h.working = []undecidedOrder{{id: o.ClientOrderID}}
	case "history_cleared":
		h.cleared = []string{o.ClientOrderID}
	case "history_named":
		h.named = map[string]bool{o.ClientOrderID: true}
	case "history_retired":
		h.retired = []event.BoostRetiredOrder{{ClientOrderID: o.ClientOrderID}}
	case "history_watched":
		h.watch = &watched{order: o}
	case "history_undecided":
		h.verdicts.Release(o.ClientOrderID)
	case "history_rejected":
		h.verdicts.rejections = 1
		h.verdicts.inARow = []event.BoostRejectedOrder{{ClientOrderID: o.ClientOrderID}}
	case "rejection_count":
		h.verdicts.rejections = 1
	}
}

func TestBoostLaterState(t *testing.T) {
	for i, name := range []string{"session", "later_bar", "mark"} {
		t.Run("quiet/"+name, func(t *testing.T) {
			testLaterStream(t, event.TradingModeDryRun, []string{"session", "bar", "mark"}[:i+1])
		})
	}
	t.Run("unmarked/second_bar", func(t *testing.T) { testLaterStream(t, event.TradingModeDryRun, []string{"second_bar"}) })
	for _, tradingMode := range []string{event.TradingModeDryRun, event.TradingModePaper} {
		mode := "dry"
		if tradingMode == event.TradingModePaper {
			mode = "approved"
		}
		for i, name := range []string{"switch_off_" + mode, "cash_movement/" + mode, "mark_after/" + mode, "second_disengage/" + mode} {
			t.Run("prelude/"+name, func(t *testing.T) {
				testLaterStream(t, tradingMode, []string{"switch", "cash_movement", "mark", "second_disengage"}[:i+1])
			})
		}
	}

	t.Run("boundary", func(t *testing.T) {
		t.Run("partial_switch", func(t *testing.T) {
			h, _ := boostOpening(t, false)
			g := h.gate.StandingSnapshot()
			g.LastKillSet = true
			if _, err := boostLaterStanding(g, false); err == nil || err.Error() != "cannot state Boost switch or reading evidence on a later input" {
				t.Fatalf("partial switch: %v", err)
			}
		})
		for _, kind := range []string{
			"account_snapshot", "deciding_session", "urgent_release", "broker_clear", "margin", "engaged_switch",
			"refused_fill", "dry_status", "refused_clearance", "recovered", "engine_state", "calendar",
			"cost", "flex_status", "corporate_action", "history_released", "history_working", "history_cleared",
			"history_named", "history_retired", "history_watched", "history_undecided", "history_rejected", "rejection_count",
		} {
			t.Run(kind, func(t *testing.T) { checkLaterBoundary(t, kind, "") })
		}
	})
	t.Run("untrusted", func(t *testing.T) {
		for _, fault := range []string{"repeated", "nested", "non_ascii", "case", "depth", "positions_dup", "foreign_config", "other_build"} {
			inputs := "bar mark session switch cash_movement second_bar account_snapshot"
			if fault == "foreign_config" || fault == "other_build" {
				inputs += " refused_lifecycle refused_retirement"
			}
			if fault == "case" || fault == "depth" || fault == "positions_dup" {
				inputs = "account_snapshot"
			}
			for _, kind := range strings.Fields(inputs) {
				t.Run(fault+"/"+kind, func(t *testing.T) { checkLaterBoundary(t, kind, fault) })
			}
		}
	})
}

// A gap must predate the session that consumes it (ADR 0026 point 5).
// Once the close advances, failed target construction cannot leave a
// quiet state in the committed log (ADR 0030 §§1, 4).
func TestBoostFailedSessionStopsBeforeCommit(t *testing.T) {
	fixture := laterStart{mode: event.TradingModePaper, deciding: true}
	r := fixture.start(t, nil)
	at := r.decideFrom.Add(-time.Hour)
	gap := reportOf(t, r.Handler, "gap", event.SessionClosedEventType, event.SessionClosedSchemaVersion,
		event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"OTHER"}})
	gap.Sequence, gap.EventTime, gap.Source = 3, at, "marketdata"
	if out, err := r.rec.Apply(t.Context(), gap); err != nil || len(out) != 1 || out[0].Type != event.AccountStateEventType {
		t.Fatalf("quiet gap: %d decisions, %v", len(out), err)
	}
	bar := boostOpeningBar(t, r.Handler, "SPY")
	bar.Sequence = 4
	if out, err := r.rec.Apply(t.Context(), bar); err != nil || len(out) != 1 || out[0].Type != event.AccountStateEventType {
		t.Fatalf("bar: %d decisions, %v", len(out), err)
	}
	before := bytes.Clone(r.log.Bytes())
	in := laterInput(t, r.Handler, "deciding_session")
	in.Sequence = 5
	r.watchBuild(t, r.writer, in)
	out, err := r.rec.Apply(t.Context(), in)
	if r.cause == nil || !strings.Contains(r.cause.Error(), "boost gap session "+at.Format(time.DateOnly)+" is not before") ||
		len(r.prefix) != 0 || !r.lastPeriod.Equal(r.decideFrom) || r.bar != nil || len(r.gap) != 0 {
		t.Fatalf("expected a failed target after consuming the bar and gap, got %v", r.cause)
	}
	var failed *event.ProcessingFailedError
	if r.builds != 1 || r.construction == nil || !errors.Is(err, r.construction) || !errors.Is(err, r.cause) || errors.As(err, &failed) {
		t.Fatalf("want construction failure preserving the session error, got %v", err)
	}
	if _, ok := r.rec.Committed(in.ID); ok || !r.rec.Failed() || len(out) != 0 || !bytes.Equal(before, r.log.Bytes()) {
		t.Fatal("failed close committed, delivered or left recorder usable")
	}
	r.checkNext(t, r.writer, r.rec, &r.log, in, err, false)
	resumed := fixture.start(t, r.log.Bytes())
	if _, ok := resumed.rec.Committed(in.ID); ok || !resumed.lastPeriod.Equal(at) || resumed.bar == nil ||
		!resumed.bar.PeriodEnd.Equal(r.decideFrom) || !reflect.DeepEqual(resumed.gap, []string{at.Format(time.DateOnly)}) {
		t.Fatal("resume must end with the gap and unconsumed SPY bar")
	}
}

// The recorded close is the first decision session, while the fresh dry-run
// default would treat it as warm-up (docs/manual/boost.md, "Before the first
// decision: the warm-up", ADR 0027 §6).
func TestBoostResumeRecordedDecisionTime(t *testing.T) {
	live := laterStart{mode: event.TradingModeDryRun, deciding: true}.start(t, nil)
	resumed := laterStart{mode: event.TradingModeDryRun}.start(t, live.log.Bytes())
	if !resumed.decideFrom.Equal(refusalAt) {
		t.Fatalf("resumed decision boundary = %v, want %v", resumed.decideFrom, refusalAt)
	}
	for _, r := range []*laterRun{live, resumed} {
		in := laterInput(t, r.Handler, "deciding_session")
		in.Sequence = 3
		before := bytes.Clone(r.log.Bytes())
		out, err := r.rec.Apply(t.Context(), in)
		checkLaterEffect(t, r.boostOpeningProbe, in, "deciding_session")
		if err == nil || !strings.Contains(err.Error(), "cannot state Boost decisions") || len(out) != 0 || !r.rec.Failed() {
			t.Fatalf("deciding close: %d delivered decisions, %v", len(out), err)
		}
		if _, ok := r.rec.Committed(in.ID); ok || !bytes.Equal(before, r.log.Bytes()) {
			t.Fatal("failed deciding close reached the durable log")
		}
	}
	if !reflect.DeepEqual(live.prefix, resumed.prefix) {
		t.Fatal("restart changed the session decisions")
	}
}

func TestBoostDuplicateSessionKeepsOrdinaryRefusal(t *testing.T) {
	fixture := laterStart{mode: event.TradingModeDryRun}
	r := fixture.start(t, nil)
	r.applyLater(t, "session", 3)
	in := laterInput(t, r.Handler, "session")
	in.ID, in.Sequence = "duplicate", 4
	out, err := r.rec.Apply(t.Context(), in)
	if err == nil || !strings.Contains(err.Error(), "does not follow the last") || r.rec.Failed() ||
		len(out) != 1 || out[0].Type != event.AccountStateEventType {
		t.Fatalf("duplicate close: %d decisions, %v", len(out), err)
	}
	fixture.start(t, r.log.Bytes()).applyLater(t, "bar", 5)
}

func laterFault(t *testing.T, in *event.Envelope, fault string) string {
	t.Helper()
	switch fault {
	case "foreign_config":
		in.ConfigurationHash = event.HashPayload([]byte("foreign"))
	case "other_build":
		in.StrategyVersion = "boost/" + BoostRulesVersion + "+other"
	case "positions_dup":
		in.Payload = bytes.Replace(in.Payload, []byte(`{"instrument_id"`), []byte(`{"quantity":9,"instrument_id"`), 1)
		in.PayloadHash = event.HashPayload(in.Payload)
		err := event.RefuseAmbiguousPayload(in.Type, in.Payload)
		if err == nil {
			t.Fatal("unambiguous fixture")
		}
		return err.Error()
	default:
		// Account_ID folds to account_id, a genuine collision; AccountID does
		// not (TestBoostBookState/ambiguous/accountid_control). The depth
		// fixture nests one key past what recovery walks (event.LivePayloadKeyDepth).
		extra := map[string]string{"repeated": `"x":1,"X":2,`, "nested": `"x":{"y":1,"y":2},`, "non_ascii": `"é":1,`,
			"case":  `"Account_ID":"other",`,
			"depth": `"x":` + strings.Repeat(`{"x":`, event.LivePayloadKeyDepth) + "1" + strings.Repeat("}", event.LivePayloadKeyDepth) + ","}[fault]
		in.Payload = append([]byte("{"+extra), in.Payload[1:]...)
		in.PayloadHash = event.HashPayload(in.Payload)
		err := event.RefuseAmbiguousPayload(in.Type, in.Payload)
		if err == nil {
			t.Fatal("unambiguous fixture")
		}
		return err.Error()
	}
	return "does not match this Boost handler"
}

// Even when Apply has released a sale, a construction error must keep the
// whole prefix out of the durable log and reply (ADR 0030 §§1, 3).
func checkLaterBoundary(t *testing.T, kind, fault string) {
	paper := kind == "bar" || kind == "urgent_release" || kind == "engine_state" || strings.HasPrefix(kind, "refused_")
	fixture := laterStart{mode: event.TradingModeDryRun, deciding: kind == "deciding_session"}
	if paper {
		fixture.mode = event.TradingModePaper
	}
	r := fixture.start(t, nil)
	input := kind
	if strings.HasPrefix(kind, "history_") || kind == "rejection_count" {
		injectLaterHistory(r.Handler, kind)
		input = "mark"
	}
	in := laterInput(t, r.Handler, input)
	in.Sequence = 3
	want := "unsupported later Boost input " + in.Type
	switch kind {
	case "recovered":
		want = "provenance of a recovered decision"
	case "rejection_count":
		want = "rejection count"
	case "deciding_session":
		want = "decisions"
	case "refused_clearance":
		want = "cannot state a Boost clearance (ADR 0030 §2)"
	case "engaged_switch":
		want = "engaged"
	case "margin", "broker_clear", "urgent_release":
		want = "cannot state Boost switch or reading evidence on a later input"
	case "engine_state":
		want = "incident"
	case "account_snapshot":
		// A dry v3 snapshot leaves the cumulative basis unknown (ADR 0030 §2).
		want = "cannot state the Boost cumulative basis for snapshot " + in.ID + ": its reconciliation boundary is not built"
	}
	if strings.HasPrefix(kind, "history_") {
		want = strings.TrimPrefix(kind, "history_")
		switch kind {
		case "history_released":
			want = "released Boost orders disagree with stated history"
		case "history_watched":
			want = "watched Boost order disagrees with stated history"
		case "history_undecided":
			want = "undecided Boost orders disagree with stated history"
		case "history_named":
			want = "cannot state named Boost orders"
		case "history_cleared":
			want = "cannot state cleared Boost orders"
		}
	}
	if fault != "" {
		want = laterFault(t, &in, fault)
	}
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	before, held := bytes.Clone(r.log.Bytes()), r.rec.Entries()
	r.watchBuild(t, r.writer, in)
	out, err := r.rec.Apply(t.Context(), in)
	checkLaterEffect(t, r.boostOpeningProbe, in, kind)
	checkLaterFailure(t, r, in, want, before, held, out, err)
	fixture.start(t, r.log.Bytes())
}

func checkLaterFailure(t *testing.T, r *laterRun, in event.Envelope, want string, before []byte, held []journal.Entry, out []event.Envelope, err error) {
	t.Helper()
	if r.cause != nil && !errors.Is(err, r.cause) {
		t.Fatalf("lost handler error %v in %v", r.cause, err)
	}
	var failed *event.ProcessingFailedError
	if r.builds != 1 || r.construction == nil || !strings.Contains(r.construction.Error(), want) ||
		errors.As(err, &failed) || !strings.Contains(err.Error(), "build account state") || !errors.Is(err, r.construction) || !strings.Contains(err.Error(), "missing final "+event.AccountStateEventType) {
		t.Fatalf("want one construction failure naming %q, got %d builds, %v", want, r.builds, err)
	}
	if _, ok := r.rec.Committed(in.ID); ok || !r.rec.Failed() || len(out) != 0 || !bytes.Equal(before, r.log.Bytes()) {
		t.Fatal("failure committed, delivered or left recorder usable")
	}
	next := uint64(1)
	for _, e := range held {
		if e.Kind == journal.KindDecision {
			next++
		}
	}
	held = append(held, journal.Entry{Kind: journal.KindInput, Envelope: in})
	for i, d := range r.prefix {
		held = append(held, journal.Entry{Kind: journal.KindDecision, Envelope: replay.Stamp(in, d, next+uint64(i))})
	}
	if !reflect.DeepEqual(held, r.rec.Entries()) {
		t.Fatal("live journal lost input or run-wide stamped prefix")
	}
	r.checkNext(t, r.writer, r.rec, &r.log, in, err, false)
}

func checkLaterEffect(t *testing.T, p *boostOpeningProbe, in event.Envelope, kind string) {
	t.Helper()
	refusal := map[string]string{
		"refused_fill": "tw-unknown", "dry_status": "in a dry-run",
		"refused_clearance": "not an order this run released",
		"calendar":          "not one this handler reads", "recovered": "a recovered decision comes once",
		"second_bar":         "a second bar",
		"refused_lifecycle":  "which this run did not release",
		"refused_retirement": "which this run did not release",
	}[kind]
	if (p.cause != nil) != (refusal != "") || p.cause != nil && !strings.Contains(p.cause.Error(), refusal) {
		t.Fatalf("want handler reason %q, got %v", refusal, p.cause)
	}
	switch kind {
	case "urgent_release":
		// Only a decided session starts the watch and verdict count. An
		// urgent sale leaves both untouched (ADR 0026 points 2, 6).
		checkUnsupportedBoostEffect(t, p, in, kind)
		if p.watch != nil || len(p.verdicts.undecided) != 0 || p.latched || p.verdicts.Rejections() != 0 {
			t.Fatal("urgent sale changed session strategy")
		}
	case "account_snapshot", "engine_state":
		checkUnsupportedBoostEffect(t, p, in, kind)
	case "broker_clear":
		checkUnsupportedBoostEffect(t, p, in, "broker_no_release")
	case "margin":
		checkUnsupportedBoostEffect(t, p, in, "margin_no_release")
	case "deciding_session":
		var d event.TargetsDecidedPayload
		if len(p.prefix) != 1 || p.prefix[0].Type != event.TargetsDecidedEventType || json.Unmarshal(p.prefix[0].Payload, &d) != nil || d.Outcome != event.TargetsOutcomeWithheld {
			t.Fatal("want one withheld target")
		}
	case "engaged_switch":
		if len(p.prefix) != 0 || !p.gate.StandingSnapshot().KillEngaged {
			t.Fatal("switch did not engage")
		}
	default:
		if event.RecordsRefusal(in.Type) {
			if len(p.prefix) != 1 {
				t.Fatal("missing refusal")
			}
			checkLaterMark(t, p.Handler, in, replay.Stamp(in, p.prefix[0], 2), p.cause.Error())
		} else if len(p.prefix) != 0 {
			t.Fatal("unexpected prefix")
		}
	}
}

// Even a foreign input refused before commit gets the handler's run
// identity and the input's times (ADR 0030 §§1–4).
func checkLaterMark(t *testing.T, h *Handler, in, d event.Envelope, want string) {
	t.Helper()
	reason, err := event.RefusalMarkReason(in, d)
	if d.Source != "target-weight" || !d.EventTime.Equal(in.EventTime) || !d.RecordedAt.Equal(in.RecordedAt) ||
		d.ConfigurationHash != h.hash || d.StrategyVersion != h.strategyVersion {
		t.Fatalf("wrong refusal stamp for %s: %s, %s, %s, %s, %s", in.ID, d.Source, d.EventTime, d.RecordedAt, d.ConfigurationHash, d.StrategyVersion)
	}
	if err != nil || reason != want || d.ID != "input-refused:"+in.ID || d.Type != event.InputRefusedEventType || d.SchemaVersion != 1 {
		t.Fatalf("want v1 mark with %q, got %q, %v", want, reason, err)
	}
}

// The refusal must carry the stamp the reader checks (ADR 0030 §§2–4).
// Exercise construction before the recorder can reject a foreign run.
func TestBoostPlainRefusalStamp(t *testing.T) {
	for _, field := range []string{"source", "event_time", "recorded_at", "configuration_hash", "strategy_build"} {
		t.Run(field, func(t *testing.T) {
			r := laterStart{mode: event.TradingModePaper}.start(t, nil)
			in := laterInput(t, r.Handler, "refused_lifecycle")
			in.Sequence = 3
			in.RecordedAt = in.EventTime.Add(time.Second)
			before := bytes.Clone(r.log.Bytes())
			build := r.writer.build
			r.writer.build = func(result StateResult) (event.AccountStatePayload, error) {
				if len(result.Decisions) != 1 || result.Err == nil {
					t.Fatal("expected a plain refusal")
				}
				mark := result.Decisions[0]
				switch field {
				case "source":
					mark.Source = "engine"
				case "event_time":
					mark.EventTime = in.RecordedAt
				case "recorded_at":
					mark.RecordedAt = in.EventTime
				case "configuration_hash":
					mark.ConfigurationHash = event.HashPayload([]byte("foreign"))
				case "strategy_build":
					mark.StrategyVersion = "boost/" + BoostRulesVersion + "+other"
				}
				result.Decisions = []event.Envelope{mark}
				return build(result)
			}
			r.watchBuild(t, r.writer, in)
			out, err := r.rec.Apply(t.Context(), in)
			if r.construction == nil || !strings.Contains(r.construction.Error(), "refusal mark") ||
				!errors.Is(err, r.construction) || !errors.Is(err, r.cause) {
				t.Fatalf("want a construction refusal for %s, got %v", field, err)
			}
			if _, ok := r.rec.Committed(in.ID); ok || !r.rec.Failed() || len(out) != 0 || !bytes.Equal(before, r.log.Bytes()) {
				t.Fatal("bad refusal stamp committed, delivered or left recorder usable")
			}
		})
	}
}

func TestBoostPlainState(t *testing.T) {
	for _, tc := range []struct {
		name, kind, mode string
	}{
		{"status/unknown_id", "refused_lifecycle", event.TradingModePaper},
		{"status/undecodable", "undecodable", event.TradingModePaper},
		{"retire/unknown_id", "refused_retirement", event.TradingModePaper},
		{"retire/dry", "refused_retirement", event.TradingModeDryRun},
		{"retire/live", "refused_retirement", event.TradingModeLive},
	} {
		t.Run(tc.name, func(t *testing.T) { testLaterStream(t, tc.mode, []string{tc.kind}) })
	}
}

// Restart at every committed boundary with a fresh handler and builder
// (ADR 0030 §4). A second switch must retain the original approval.
func testLaterStream(t *testing.T, mode string, kinds []string) {
	t.Helper()
	fixture := laterStart{mode: mode}
	for _, path := range []string{"replay", "resume_then_next"} {
		t.Run(path, func(t *testing.T) {
			live := fixture.start(t, nil)
			for i, kind := range kinds {
				if kind == "second_disengage" {
					resumed := fixture.start(t, live.log.Bytes())
					resumed.applyLater(t, kind, uint64(i+3))
					live.applyLater(t, kind, uint64(i+3))
					if !bytes.Equal(live.log.Bytes(), resumed.log.Bytes()) {
						t.Fatal("restart changed second switch")
					}
					continue
				}
				live.applyLater(t, kind, uint64(i+3))
			}
			resumed := fixture.start(t, live.log.Bytes())
			if path == "resume_then_next" {
				for _, run := range []*laterRun{live, resumed} {
					run.applyLater(t, "successor", uint64(len(kinds)+3))
				}
				if !bytes.Equal(live.log.Bytes(), resumed.log.Bytes()) {
					t.Fatal("restart changed successor")
				}
			}
			if kinds[len(kinds)-1] == "mark" && kinds[0] == "switch" {
				checkLaterCash(t, live.Handler)
				checkLaterCash(t, resumed.Handler)
			}
		})
	}
}

func (r *laterRun) applyLater(t *testing.T, kind string, seq uint64) {
	t.Helper()
	in := laterInput(t, r.Handler, kind)
	in.Sequence = seq
	// A new builder has no predecessor, even when the handler has one (ADR 0030 §§2, 4).
	if kind == "session" {
		if _, err := BoostState(r.Handler)(StateResult{Input: in}); err == nil {
			t.Fatal("invented a predecessor")
		}
	}
	before := r.rec.Entries()
	prior := before[len(before)-1].Envelope
	reason := ""
	switch kind {
	case "second_bar":
		reason = "targetweight: a second bar for SPY before its session closed"
	case "refused_lifecycle":
		reason = "targetweight: lifecycle status reports order tw-unknown, which this run did not release"
	case "undecodable":
		reason = "targetweight: decode execution.order.lifecycle status: json: cannot unmarshal string into Go struct field LimitOrderLifecyclePayload.quantity of type int64"
	case "refused_retirement":
		reason = "targetweight: retirement retire names order tw-unknown, which this run did not release"
		if r.cfg.Mode == event.TradingModeDryRun {
			reason = "targetweight: retirement retire names order tw-unknown in a dry-run, which sends no order and ends each it releases with its own synthetic cancel, so it has nothing to retire: find what fed it before going on"
		}
	}
	if event.RecordsRefusal(in.Type) {
		in.RecordedAt = in.EventTime.Add(time.Second)
		// A failed construction must not advance the link. Only this input's
		// original refusal can support the report (ADR 0030 §§2–3).
		build := r.writer.build
		r.writer.build = func(result StateResult) (event.AccountStatePayload, error) {
			if len(result.Decisions) != 1 {
				t.Fatal("missing original refusal")
			}
			bad := result
			bad.Decisions = nil
			if _, err := build(bad); err == nil || !strings.Contains(err.Error(), "refusal mark") {
				t.Errorf("missing mark: %v", err)
			}
			bad.Decisions = []event.Envelope{}
			if _, err := build(bad); err == nil || !strings.Contains(err.Error(), "refusal mark") {
				t.Errorf("empty decisions: %v", err)
			}
			bad = result
			for _, cause := range []error{nil, errors.New("unrelated refusal"), fmt.Errorf("changed reason: %w", result.Err)} {
				bad.Err = cause
				if _, err := build(bad); err == nil || !strings.Contains(err.Error(), "refusal mark") {
					t.Errorf("mismatched reason %v: %v", cause, err)
				}
			}
			return build(result)
		}
		defer func() { r.writer.build = build }()
	}
	out, err := r.rec.Apply(t.Context(), in)
	if (err != nil) != (reason != "") || err != nil && (err.Error() != reason || !errors.Is(err, r.cause)) {
		t.Fatalf("%s: want original reason %q, got %v", kind, reason, err)
	}
	group, ok := r.rec.Committed(in.ID)
	if !ok || r.rec.Failed() || group.Refusal != reason || !reflect.DeepEqual(group.Input, in) || len(group.Decisions) != len(out) {
		t.Fatalf("wrong commit at %s", kind)
	}
	var report *event.StateReport
	wantLen := 1
	if event.RecordsRefusal(in.Type) {
		wantLen++
		if len(group.Decisions) != 2 {
			t.Fatal("want mark then state")
		}
		mark := group.Decisions[0]
		checkLaterMark(t, r.Handler, in, mark, reason)
		report = &event.StateReport{Outcome: "refused", RefusalDecisionID: &mark.ID, ClientOrderIDs: []string{}, PossibleVenueOrderIDs: []string{},
			AllEarlierReleases: in.Type == event.OrderLifecycleEventType}
	}
	if len(out) != wantLen || len(r.rec.Entries()) != len(before)+1+wantLen {
		t.Fatal("wrong group size")
	}
	state := group.Decisions[wantLen-1]
	if state.Type != event.AccountStateEventType || state.ID != fmt.Sprintf("account-state:%d", seq) {
		t.Fatal("missing final state")
	}
	got, err := event.DecodeAccountState(state.Payload, state.SchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	if r.counted != (kind == "session") {
		t.Fatalf("unexpected counted flag for %s", kind)
	}
	if len(r.released)+len(r.named)+len(r.retired)+len(r.working)+len(r.cleared)+len(r.verdicts.undecided)+len(r.verdicts.inARow) != 0 || r.watch != nil {
		t.Fatal("unexpected order credit")
	}
	b := &event.StateBoost{Latched: r.latched, RejectionCount: uint64(r.verdicts.Rejections()), BuyStop: r.verdicts.Stopped(), UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
	want := event.AccountStatePayload{AccountID: r.cfg.AccountID, StrategyID: "boost", InputID: in.ID, InputType: in.Type, InputSequence: seq, PreviousStateID: &prior.ID,
		Report: report, Strategy: event.StateStrategy{Boost: b}, Standing: []event.StateStanding{},
		Orders:       []event.StateOrder{},
		WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
		Book: []event.StateBook{}, Sales: []event.StateSale{}, PendingCash: []event.StatePendingCash{}}
	var last event.StateStanding
	for _, e := range before {
		if e.Envelope.Type != event.AccountStateEventType {
			continue
		}
		s, err := event.DecodeAccountState(e.Envelope.Payload, e.Envelope.SchemaVersion)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Standing) > 0 {
			last = s.Standing[0]
		}
	}
	g := r.gate.StandingSnapshot()
	standing := event.StateStanding{AccountID: g.AccountID, State: g.State, MarginLevel: g.AlarmLevel,
		ScopeInstrumentIDs: g.ScopeInstrumentIDs, ScopeCashComponents: g.ScopeCashComponents,
		ScopeOrderIDs: g.ScopeOrderIDs, ScopeOrderInstruments: g.ScopeOrderInstruments}
	if r.approved {
		standing.AcceptedApprovalID = new("approval")
	}
	if g.LastKillSet {
		standing.KillSwitchInputID = &g.LastKill
	}
	if g.KillEngaged || g.KillID != "" || in.Type == event.KillSwitchEventType && g.LastKill != in.ID {
		t.Fatal("wrong switch evidence")
	}
	if !reflect.DeepEqual(last, standing) {
		want.Standing = append(want.Standing, standing)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: state %+v, want %+v", kind, got, want)
	}
}

func TestBoostPreApprovalFlex(t *testing.T) {
	fixture := laterStart{mode: event.TradingModePaper, approvedAt: laterDepositAt.Add(30 * time.Minute)}
	live := fixture.start(t, nil)
	live.applyLater(t, "switch", 3)
	live.applyLater(t, "cash_movement", 4)
	live.applyLater(t, "mark", 5)
	resumed := fixture.start(t, live.log.Bytes())
	for _, run := range []*laterRun{live, resumed} {
		approval, ok := run.rec.Committed("approval")
		if !ok || !run.approved {
			t.Fatal("missing accepted approval")
		}
		a, err := event.DecodeRecordedOperatorRunApproved(approval.Input.Payload, approval.Input.SchemaVersion)
		if err != nil {
			t.Fatal(err)
		}
		deposit, ok := run.rec.Committed("ibkr-flex:T1")
		var cash event.CashMovementPayload
		if !ok || json.Unmarshal(deposit.Input.Payload, &cash) != nil || !cash.AsOf.Before(a.ApprovedAt) {
			t.Fatalf("want deposit %s before approval %s", cash.AsOf, a.ApprovedAt)
		}
		checkLaterCash(t, run.Handler)
	}
}

// Reconcile only at the end. The comparison must straddle the Flex deposit
// even when it predates the approval (ADR 0019, amended 2026-10-21).
func checkLaterCash(t *testing.T, h *Handler) {
	t.Helper()
	book := reconcile.CashBook("before", event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: h.cfg.AccountID,
		AsOf: laterDepositAt.Add(-time.Hour), Positions: []event.AccountPosition{}, Currency: "USD",
		NetLiquidation: 20000}, TotalCash: 20000, SettledCash: new(20000.0)})
	if err := h.gate.SetBook(book); err != nil {
		t.Fatal(err)
	}
	got, err := h.gate.Reconcile("after", event.ReconciliationPayload{AccountID: h.cfg.AccountID, AsOf: laterDepositAt.Add(time.Hour),
		Trigger: event.ReconciliationTriggerMorning, ReconciliationID: "morning",
		Positions: []event.AccountPosition{}, Unreadable: []string{}, Currency: "USD", TotalCash: 21000})
	if err != nil || got.State != nil || got.Result.Classification != event.ReconciliationExplained || !got.Result.CashCompared || len(got.Result.Components) != 1 {
		t.Fatalf("reconciliation: %+v, %v", got, err)
	}
	cash := got.Result.Components[0]
	if cash.Component != event.ReconciliationComponentCash || cash.Book != 2_000_000 || cash.Expected != 2_100_000 ||
		cash.Observed != cash.Expected || cash.Residual != 0 || !cash.Explained || !reflect.DeepEqual(cash.Explanations, []string{"ibkr-flex:T1"}) {
		t.Fatalf("wrong deposit evidence: %+v", cash)
	}
}
