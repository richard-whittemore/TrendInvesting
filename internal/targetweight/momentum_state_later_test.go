package targetweight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

type momentumLaterRun struct {
	*Handler
	writer *stateWriter
	rec    *journal.Recorder
	log    durableLog
	result StateResult
}

// momentumSwitchAt is when the first synthetic switch states it was set.
var momentumSwitchAt = refusalAt.Add(10 * time.Minute)

// momentumStatedSwitch is the standing a later state names after an
// applied switch: a fresh Normal gate plus the switch's input ID (ADR 0030 §2).
func momentumStatedSwitch(t *testing.T, cfg event.TargetWeightConfigurationPayload, id string) event.StateStanding {
	t.Helper()
	fresh, err := NewGate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s, err := projectMomentumOpeningStanding(fresh.StandingSnapshot(), false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.KillSwitchInputID = &id
	return s
}

// Replay uses the configuration's recorded decision boundary (ADR 0027 §6).
func startMomentumLater(t *testing.T, resume []byte, approved bool) *momentumLaterRun {
	t.Helper()
	cfg := momentumOpeningConfig()
	if !approved {
		cfg.Mode = event.TradingModeDryRun
	}
	return startMomentumLaterWithConfig(t, resume, approved, cfg)
}

func startMomentumLaterWithConfig(t *testing.T, resume []byte, approved bool, cfg event.TargetWeightConfigurationPayload) *momentumLaterRun {
	t.Helper()
	h, _, config := newMomentumOpening(t, cfg, false)
	var recovered journal.Recovery
	if resume != nil {
		var err error
		recovered, err = journal.RecoverLog(bytes.NewReader(resume))
		if err != nil || recovered.Torn != nil {
			t.Fatalf("recover: %v, torn %v", err, recovered.Torn)
		}
		config = recovered.Entries[0].Envelope
		h, err = New(config.StrategyVersion, cfg, Options{DecideFrom: config.EventTime})
		if err != nil {
			t.Fatal(err)
		}
	}
	r := &momentumLaterRun{Handler: h}
	build := MomentumState(h)
	r.writer = WithAccountState(h, func(s StateResult) (event.AccountStatePayload, error) {
		r.result = s
		return build(s)
	})
	if approved {
		r.writer.AwaitApproval()
	}
	log, err := journal.CreateLog(&r.log, journal.NewLogHeader(h.hash, h.strategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	r.rec = journal.NewAccountStateRecorder(r.writer, log, journal.DefaultMaxRecords)
	if resume != nil {
		if err := journal.Resume(t.Context(), r.rec, r.rec, recovered); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(resume, r.log.Bytes()) || !h.decideFrom.Equal(config.EventTime) {
			t.Fatal("resume changed prefix or decision boundary")
		}
		return r
	}
	if _, err := r.rec.Apply(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	in, disposition := openingCalendar(t, h), "dry"
	if approved {
		in, disposition = momentumApprovalInput(t, h, openingIRAApproval()), "accepted"
	}
	out, err := r.rec.Apply(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	checkMomentumStart(t, h, in, out, disposition)
	return r
}

// momentumSwitchEnvelope is p as the operator tool records and delivers it.
func momentumSwitchEnvelope(t *testing.T, h *Handler, p event.KillSwitchPayload) event.Envelope {
	t.Helper()
	rec, err := operator.KillSwitch(p)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Envelope(1, h.strategyVersion, h.hash)
}

func momentumLaterInput(t *testing.T, h *Handler, kind string, seq uint64) (in event.Envelope, reason string) {
	t.Helper()
	switch kind {
	case "bar", "second_bar", "next_bar":
		view := func(name string) event.PriceView {
			return event.PriceView{View: name, Open: 100, High: 101, Low: 99, Close: 100, Volume: 1e6}
		}
		bar := event.CompletedBarAdjustedPayload{CompletedBarPayload: event.CompletedBarPayload{InstrumentID: "SPY", PeriodEnd: refusalAt,
			SplitAdjusted: view(event.ViewSplitAdjusted), Raw: view(event.ViewRaw)},
			Adjusted: view(event.ViewAdjusted), AdjustedBase: "2024-12-31"}
		id := "bar"
		if kind == "next_bar" {
			id = "bar:next"
			bar.PeriodEnd = refusalAt.AddDate(0, 0, 1)
		}
		if kind == "second_bar" {
			id = "bar:second"
			bar.Raw.Close = 101
			reason = "targetweight: a second bar for SPY before its session closed"
		}
		in = reportOf(t, h, id, event.CompletedBarEventType, event.CompletedBarAdjustedVersion, bar)
		in.EventTime, in.RecordedAt = bar.PeriodEnd, bar.PeriodEnd
	case "session":
		in = reportOf(t, h, kind, event.SessionClosedEventType, event.SessionClosedSchemaVersion,
			event.SessionClosedPayload{PeriodEnd: refusalAt, InstrumentIDs: []string{"SPY"}})
	case "mark", "stale_mark", "earlier_mark", "successor", "ief_mark", "ief_stale":
		id, first := "SPY", refusalAt.Add(time.Minute)
		if kind == "ief_mark" || kind == "ief_stale" {
			id, first = "IEF", refusalAt.Add(2*time.Minute)
		}
		p := event.MarkRecordedPayload{InstrumentID: id, Price: 100, Source: event.AdapterIBKR, AsOf: first}
		if kind == "successor" {
			p.AsOf = first.Add(time.Hour)
		}
		if kind == "stale_mark" || kind == "earlier_mark" || kind == "ief_stale" {
			p.Price = 101
			if kind == "earlier_mark" {
				p.AsOf = first.Add(-time.Second)
			}
			reason = fmt.Sprintf("targetweight: mark for %s as of %s does not follow the last, %s", id, p.AsOf, first)
		}
		in = reportOf(t, h, kind, event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, p)
	case "refused_lifecycle", "undecodable", "foreign_lifecycle":
		scale := h.momentum.exec.QuantityScale()
		p := event.LimitOrderLifecyclePayload{AccountID: h.cfg.AccountID, ClientOrderID: "tw-unknown", OrderID: "order:11:7", InstrumentID: "SPY",
			Side: event.OrderSideSell, Status: event.OrderLifecycleStatusCanceled, Quantity: 7 * scale, QuantityScale: scale, LimitPrice: 100, OccurredAt: refusalAt}
		reason = "targetweight: execution.order.lifecycle status names order tw-unknown, which this run never released"
		if kind == "foreign_lifecycle" {
			p.AccountID = "other"
			reason = fmt.Sprintf("targetweight: execution.order.lifecycle status is for account %q; this run decides %q", "other", h.cfg.AccountID)
		}
		in = reportOf(t, h, "status", event.OrderLifecycleEventType, p.SchemaVersion(), p)
		if kind == "undecodable" {
			in.Payload = bytes.Replace(in.Payload, []byte(`"limit_price":100`), []byte(`"limit_price":"one hundred"`), 1)
			in.PayloadHash = event.HashPayload(in.Payload)
			_, err := decodeVersions[event.LimitOrderLifecyclePayload](in, []uint32{event.OrderLifecycleLimitVersion, event.OrderLifecycleFractionalVersion})
			if err == nil {
				t.Fatal("expected an undecodable report")
			}
			reason = err.Error()
		}
	case "dry_retirement", "malformed_retirement", "unknown_retirement", "foreign_retirement", "wrong_scale_retirement":
		scale := h.momentum.exec.QuantityScale()
		order := event.OrderReleasedPayload{AccountID: h.cfg.AccountID, ClientOrderID: "tw-unknown", InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: 7 * scale, QuantityScale: scale, LimitPrice: 100}
		switch kind {
		case "dry_retirement":
			reason = "targetweight: retirement retire names order tw-unknown in a dry-run, which sends no order and ends each it releases with its own synthetic cancel, so it has nothing to retire: find what fed it before going on"
		case "unknown_retirement":
			reason = "targetweight: execution.order.retired retire names order tw-unknown, which this run never released"
		case "foreign_retirement":
			order.AccountID = "other"
			reason = fmt.Sprintf("targetweight: execution.order.retired retire is for account %q; this run decides %q", order.AccountID, h.cfg.AccountID)
		case "wrong_scale_retirement":
			// A valid whole-share retirement reaches the scale check before CheckRetire.
			order.Quantity, order.QuantityScale = 7, 0
			reason = "targetweight: report quantity scale 0 does not match account scale 10000"
		}
		typ, v, p := retirementOf(order)
		in = reportOf(t, h, "retire", typ, v, p)
		if kind == "malformed_retirement" {
			in.SchemaVersion = 999
			_, err := decodeVersions[event.OrderRetiredPayload](in, event.OrderRetiredVersions())
			if err == nil {
				t.Fatal("expected an unsupported retirement")
			}
			reason = err.Error()
		}
	case "switch_off", "switch_off_again", "stale_switch", "foreign_switch", "engaging_switch":
		p := event.KillSwitchPayload{AccountID: h.cfg.AccountID, AsOf: momentumSwitchAt, Operator: "owner", Detail: kind, Engaged: kind == "engaging_switch"}
		switch kind {
		case "switch_off_again":
			p.AsOf = momentumSwitchAt.Add(10 * time.Minute)
		case "stale_switch":
			// Follows switch_off, so the gate refuses it by its stated time (ADR 0019).
			p.AsOf = momentumSwitchAt.Add(-time.Minute)
		case "foreign_switch":
			p.AccountID = "other"
		}
		// The operator tool's own envelope (internal/operator, Record.Envelope).
		in = momentumSwitchEnvelope(t, h, p)
		switch kind {
		case "stale_switch":
			first := momentumSwitchEnvelope(t, h, event.KillSwitchPayload{AccountID: h.cfg.AccountID, AsOf: momentumSwitchAt, Operator: "owner", Detail: "switch_off"})
			reason = fmt.Sprintf("targetweight: %s %s: risklimit: kill switch %s states %s, earlier than %s, already applied for account %s at %s; the owner's instructions are ordered by the time they state, so this one would undo a later one: record it again with the current time if it is still meant",
				event.KillSwitchEventType, in.ID, in.ID, p.AsOf.UTC().Format(time.RFC3339), first.ID, h.cfg.AccountID, momentumSwitchAt.UTC().Format(time.RFC3339))
		case "foreign_switch":
			reason = fmt.Sprintf("targetweight: %s %s: risklimit: kill switch for account %q; this gate is %q", event.KillSwitchEventType, in.ID, "other", h.cfg.AccountID)
		}
	case "cash_movement":
		// The engine's Flex ledger envelope (cmd/engine, flexLedger.envelope).
		p := event.CashMovementPayload{AsOf: refusalAt.Add(5 * time.Minute), Amount: 1000, Currency: "USD", EquityBefore: 20000, TransactionID: "T1"}
		in = reportOf(t, h, event.FlexLedgerIDPrefix+p.TransactionID, event.CashMovementEventType, event.CashMovementTransferVersion, p)
		in.Source, in.EventTime, in.RecordedAt = event.FlexSource, p.AsOf, p.AsOf
	default:
		t.Fatalf("unknown input %s", kind)
	}
	in.Sequence = seq
	return in, reason
}

// A plain refusal credits nothing: the report names its mark alone, and
// a lifecycle report over an empty order history names every earlier
// release (ADR 0030 §§2–3).
func TestMomentumPlainState(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		paper      bool
	}{
		{"status/unknown_id", "refused_lifecycle", false},
		{"status/undecodable", "undecodable", false},
		{"status/foreign_account", "foreign_lifecycle", false},
		{"retire/dry", "dry_retirement", false},
		{"retire/malformed", "malformed_retirement", false},
		{"status/paper/unknown_id", "refused_lifecycle", true},
	} {
		for _, path := range []string{"replay", "resume_then_next"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				live := startMomentumLater(t, nil, tc.paper)
				seq := uint64(3)
				if !tc.paper {
					live.applyLater(t, "mark", seq)
					seq++
				} else if live.cfg.Mode != event.TradingModePaper || live.momentum.exec.QuantityScale() != event.FractionalQuantityScale {
					t.Fatal("expected a fractional paper account")
				}
				live.applyLater(t, tc.kind, seq)
				if !reflect.DeepEqual(live.momentum.orders, event.NewOrderReports()) {
					t.Fatal("refusal changed the order history")
				}
				if clean, err := NewGate(live.cfg); err != nil || !reflect.DeepEqual(live.gate, clean) {
					t.Fatal("refusal changed the gate")
				}
				resumed := startMomentumLater(t, live.log.Bytes(), tc.paper)
				if path == "resume_then_next" {
					live.applyLater(t, "successor", seq+1)
					resumed.applyLater(t, "successor", seq+1)
					if !bytes.Equal(live.log.Bytes(), resumed.log.Bytes()) {
						t.Fatal("resume changed continuation")
					}
				}
			})
		}
	}
	// Retirement has no per-call proof of the handler and input. Keep the
	// handler's reason but stop before committing a paper group (ADR 0030 §§1–3).
	for _, kind := range []string{"unknown_retirement", "foreign_retirement", "wrong_scale_retirement"} {
		for _, path := range []string{"fresh", "resume"} {
			t.Run("retire/paper/"+kind+"/"+path, func(t *testing.T) {
				r := startMomentumLater(t, nil, true)
				if path == "resume" {
					r = startMomentumLater(t, r.log.Bytes(), true)
				}
				in, reason := momentumLaterInput(t, r.Handler, kind, 3)
				r.refuse(t, in, "cannot prove the Momentum paper refusal")
				if r.result.Err == nil || r.result.Err.Error() != reason || len(r.result.Decisions) != 1 || r.result.Decisions[0].Type != event.InputRefusedEventType {
					t.Fatalf("want retirement refusal %q, got %v", reason, r.result.Err)
				}
			})
		}
	}
	// Only the handler's own mark, and its readable reason, is credited
	// (ADR 0030 §§2–3; docs/manual/engine.md, "Apply error inspection").
	for _, tc := range []struct{ name, kind string }{{"status", "refused_lifecycle"}, {"retire", "dry_retirement"}} {
		for _, field := range []string{"source", "id", "type", "version", "event_time", "recorded_at", "configuration_hash",
			"strategy_build", "reason", "input_id", "input_type", "nil_err", "typed_nil_err", "panicking_err", "empty_err", "wrapped_err",
			"zero_marks", "two_marks"} {
			t.Run("integrity/"+tc.name+"/"+field, func(t *testing.T) {
				r := startMomentumLater(t, nil, false)
				in, reason := momentumLaterInput(t, r.Handler, tc.kind, 3)
				in.RecordedAt = in.EventTime.Add(time.Second)
				var unreadable error
				switch field {
				case "typed_nil_err":
					unreadable = (*momentumRefusalErr)(nil)
				case "panicking_err":
					unreadable = &momentumRefusalErr{panics: true}
				case "empty_err":
					unreadable = errors.New("")
				}
				if unreadable != nil {
					r.writer.inner = momentumErrorHandler{r.Handler, unreadable}
				}
				build := r.writer.build
				var buildErr error
				r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
					if len(s.Decisions) != 1 || s.Err == nil {
						t.Fatal("expected a plain refusal")
					}
					mark := s.Decisions[0]
					refusal := event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason}
					switch field {
					case "source":
						mark.Source = "engine"
					case "id":
						mark.ID = "input-refused:other"
					case "type":
						mark.Type = event.MarkRecordedEventType
					case "version":
						mark.SchemaVersion++
					case "event_time":
						mark.EventTime = in.RecordedAt
					case "recorded_at":
						mark.RecordedAt = in.EventTime
					case "configuration_hash":
						mark.ConfigurationHash = event.HashPayload([]byte("foreign"))
					case "strategy_build":
						mark.StrategyVersion = "momentum/" + MomentumRulesVersion + "+other"
					case "reason":
						refusal.Reason = "another reason"
					case "input_id":
						refusal.InputID = "other"
					case "input_type":
						refusal.InputType = event.MarkRecordedEventType
					case "nil_err":
						s.Err = nil
					case "wrapped_err":
						s.Err = fmt.Errorf("decorated: %w", s.Err)
					}
					if field == "reason" || field == "input_id" || field == "input_type" {
						payload, err := json.Marshal(refusal)
						if err != nil {
							t.Fatal(err)
						}
						mark.Payload, mark.PayloadHash = payload, event.HashPayload(payload)
					}
					s.Decisions = []event.Envelope{mark}
					switch field {
					case "zero_marks":
						s.Decisions = nil
					case "two_marks":
						s.Decisions = append(s.Decisions, mark)
					}
					state, err := build(s)
					buildErr = err
					return state, err
				}
				want := "refusal mark"
				if field == "typed_nil_err" || field == "panicking_err" {
					want = "Error() panicked"
				}
				r.refuse(t, in, want)
				if unreadable != nil {
					exact := in.Type + " refusal mark cannot be checked: the handler error gives no readable reason"
					if !errors.Is(r.result.Err, unreadable) || buildErr == nil || buildErr.Error() != exact {
						t.Fatalf("want builder error %q for %T, got %v", exact, unreadable, buildErr)
					}
				}
				// A failed build leaves the builder's predecessor where it was,
				// and the failed recorder refuses the successor (ADR 0030 §1).
				r.writer.build = build
				r.writer.inner = r.Handler
				next, _ := momentumLaterInput(t, r.Handler, "mark", 4)
				before := bytes.Clone(r.log.Bytes())
				if out, err := r.rec.Apply(t.Context(), next); len(out) != 0 || err == nil || !bytes.Equal(before, r.log.Bytes()) {
					t.Fatalf("failed recorder accepted the successor: %d decisions, %v", len(out), err)
				}
				out, err := r.writer.Apply(t.Context(), next)
				if err != nil || len(out) != 1 {
					t.Fatalf("successor: %v, %v", out, err)
				}
				p, err := event.DecodeAccountState(out[0].Payload, out[0].SchemaVersion)
				if err != nil || p.PreviousStateID == nil || *p.PreviousStateID != "account-state:2" {
					t.Fatalf("failed build moved the predecessor: %+v, %v", p, err)
				}
			})
		}
	}
	// A decorator's error with the handler's own text is read from its
	// root, as the recorder reads it (ADR 0030 §3).
	for _, tc := range []struct{ name, kind string }{{"status", "refused_lifecycle"}, {"retire", "dry_retirement"}} {
		t.Run("integrity/"+tc.name+"/same_text_wrapper", func(t *testing.T) {
			r := startMomentumLater(t, nil, false)
			in, _ := momentumLaterInput(t, r.Handler, tc.kind, 3)
			build := r.writer.build
			r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
				s.Err = &momentumRefusalErr{text: s.Err.Error(), cause: s.Err}
				return build(s)
			}
			if out, err := r.rec.Apply(t.Context(), in); err == nil || len(out) != 2 || r.rec.Failed() {
				t.Fatalf("want the refusal and its state, got %d decisions, %v", len(out), err)
			}
		})
	}
	// History is refused before the report is read, whether it is a
	// working or ended order, a gate reservation or a gate book (ADR 0030 §2).
	for _, history := range []string{"orders_working", "orders_ended", "gate_reservation", "gate_book"} {
		for _, tc := range []struct{ name, kind string }{{"status", "refused_lifecycle"}, {"retire", "dry_retirement"}} {
			t.Run("boundary/"+history+"/"+tc.name, func(t *testing.T) {
				r := startMomentumLater(t, nil, false)
				injectMomentumHistory(t, r, history)
				in, _ := momentumLaterInput(t, r.Handler, tc.kind, 3)
				r.refuse(t, in, "history")
			})
		}
	}
}

// Substitute only the report bytes on the way to Apply, keeping even
// the original envelope hash (ADR 0030 §1).
type momentumReportSubstitution struct {
	*Handler
	payload []byte
}

func (s momentumReportSubstitution) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	in.Payload = s.payload
	return s.Handler.Apply(ctx, in)
}

func TestMomentumPaperRefusalEvidence(t *testing.T) {
	for _, fault := range []string{"substituted_payload", "other_handler"} {
		t.Run(fault, func(t *testing.T) {
			r := startMomentumLater(t, nil, true)
			in, reason := momentumLaterInput(t, r.Handler, "refused_lifecycle", 3)
			if fault == "substituted_payload" {
				other, foreign := momentumLaterInput(t, r.Handler, "foreign_lifecycle", 3)
				r.writer.inner = momentumReportSubstitution{r.Handler, other.Payload}
				reason = foreign
			} else {
				r.writer.inner = startMomentumLater(t, nil, true).Handler
			}
			r.refuse(t, in, "cannot prove the Momentum paper refusal")
			if r.result.Err == nil || r.result.Err.Error() != reason || len(r.result.Decisions) != 1 || r.result.Decisions[0].Type != event.InputRefusedEventType {
				t.Fatalf("want lifecycle refusal %q, got %v", reason, r.result.Err)
			}
		})
	}
}

// A typed nil may still supply the exact reason the handler marked
// (ADR 0030 §3, docs/manual/engine.md, "Apply error inspection").
type nilSafeMomentumError struct{}

func (*nilSafeMomentumError) Error() string {
	return "targetweight: execution.order.lifecycle status names order tw-unknown, which this run never released"
}

func TestMomentumNilSafeReason(t *testing.T) {
	r := startMomentumLater(t, nil, false)
	r.writer.inner = momentumErrorHandler{r.Handler, (*nilSafeMomentumError)(nil)}
	r.applyLater(t, "refused_lifecycle", 3)
}

// momentumRefusalErr stands in for a decorator's error: its text, a
// panic, or a typed nil whose Error dereferences its receiver.
type momentumRefusalErr struct {
	text   string
	panics bool
	cause  error
}

func (e *momentumRefusalErr) Error() string {
	if e.panics {
		panic("Error panicked")
	}
	return e.text
}

func (e *momentumRefusalErr) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// An observation applied outside the writer cannot support a recorded
// refusal or session close, even if an earlier mark has a state (ADR 0030 §§1, 4).
func TestMomentumUnbuiltObservation(t *testing.T) {
	for _, tc := range []struct{ skipped, refused string }{
		{"bar", "second_bar"},
		{"bar", "session"},
		{"successor", "stale_mark"},
	} {
		t.Run(tc.refused, func(t *testing.T) {
			r := startMomentumLater(t, nil, false)
			r.applyLater(t, "mark", 3)
			skipped, _ := momentumLaterInput(t, r.Handler, tc.skipped, 4)
			if out, err := r.Apply(t.Context(), skipped); err != nil || len(out) != 0 {
				t.Fatalf("skipped observation: %d decisions, %v", len(out), err)
			}
			in, reason := momentumLaterInput(t, r.Handler, tc.refused, 4)
			if tc.refused == "stale_mark" {
				first := refusalAt.Add(time.Minute)
				reason = fmt.Sprintf("targetweight: mark for SPY as of %s does not follow the last, %s", first, first.Add(time.Hour))
			}
			r.refuse(t, in, "cannot state this input")
			if tc.refused == "session" {
				if r.result.Err != nil || !r.momentum.lastEnd.Equal(refusalAt) {
					t.Fatalf("expected the handler to close the session, got %v", r.result.Err)
				}
				return
			}
			if r.result.Err == nil || r.result.Err.Error() != reason {
				t.Fatalf("expected handler refusal %q, got %v", reason, r.result.Err)
			}
		})
	}
}

// A close must consume exactly the session the writer can replay (ADR 0030 §4).
func TestMomentumQuietCloseBars(t *testing.T) {
	r := startMomentumLater(t, nil, false)
	r.applyLater(t, "bar", 3)
	ief := r.momentum.bars["SPY"]
	ief.InstrumentID = "IEF"
	in := reportOf(t, r.Handler, "bar:ief", event.CompletedBarEventType, event.CompletedBarAdjustedVersion, ief)
	in.Sequence = 4
	if _, err := r.rec.Apply(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	bars := maps.Clone(r.momentum.bars)
	closeInput := reportOf(t, r.Handler, "session", event.SessionClosedEventType, event.SessionClosedSchemaVersion,
		event.SessionClosedPayload{PeriodEnd: refusalAt, InstrumentIDs: []string{"IEF", "SPY"}})
	closeInput.Sequence = 5
	if _, err := r.rec.Apply(t.Context(), closeInput); err != nil {
		t.Fatal(err)
	}
	for _, fault := range []string{"extra_bar", "different_instrument", "different_end"} {
		t.Run(fault, func(t *testing.T) {
			later := momentumLater{bars: maps.Clone(bars)}
			bar := bars["SPY"]
			if fault == "different_end" {
				bar.PeriodEnd = bar.PeriodEnd.Add(time.Minute)
			} else {
				bar.InstrumentID = "QQQ"
				if fault == "different_instrument" {
					delete(later.bars, "SPY")
				}
			}
			later.bars[bar.InstrumentID] = bar
			before := maps.Clone(later.bars)
			if r.momentum.quietResult(r.result, &later) || !reflect.DeepEqual(later.bars, before) {
				t.Fatal("close accepted or cleared mismatched bars")
			}
		})
	}
}

// Substitute only the error on the way out of the real handler (ADR 0030 §3).
type momentumErrorHandler struct {
	*Handler
	err error
}

func (h momentumErrorHandler) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	out, err := h.Handler.Apply(ctx, in)
	if err != nil {
		return out, h.err
	}
	return out, nil
}

// Replaying an identical observation under a new ID would return the
// handler's refusal even if a decorator hid it (ADR 0030 §§1, 4).
func TestMomentumSuppressedObservationRefusal(t *testing.T) {
	for _, kind := range []string{"bar", "mark"} {
		t.Run(kind, func(t *testing.T) {
			r := startMomentumLater(t, nil, false)
			r.applyLater(t, kind, 3)
			in := r.result.Input
			in.ID, in.Sequence = kind+":repeat", 4
			r.writer.inner = momentumErrorHandler{r.Handler, nil}
			r.refuse(t, in, "cannot state this input")
			if r.result.Err != nil {
				t.Fatalf("expected suppressed handler error, got %v", r.result.Err)
			}
		})
	}
}

// Even a retained mark cannot move the writer's last built time backwards
// (ADR 0030 §§1, 4, momentumRun.applyMark).
func TestMomentumEarlierMarkReportedAsSuccess(t *testing.T) {
	r := startMomentumLater(t, nil, false)
	r.applyLater(t, "mark", 3)
	last := r.momentum.marks["SPY"]
	later := momentumLater{marks: map[string]momentumBuiltMark{
		"SPY": {id: r.result.Input.ID, version: r.result.Input.SchemaVersion, mark: last},
	}}
	in, _ := momentumLaterInput(t, r.Handler, "earlier_mark", 4)
	earlier, err := decodeVersions[event.MarkRecordedPayload](in, event.MarkRecordedVersions())
	if err != nil {
		t.Fatal(err)
	}
	r.momentum.marks["SPY"] = earlier
	if r.momentum.quietResult(StateResult{Input: in}, &later) || !reflect.DeepEqual(later.marks["SPY"].mark, last) {
		t.Fatal("accepted an earlier mark or replaced the last built mark")
	}
}

// Replay checks the second bar's base against the first bar's recorded
// base even if the handler's base entry changed (ADR 0030 §§3–4).
func TestMomentumSecondBarChangedBaseEntry(t *testing.T) {
	r := startMomentumLater(t, nil, false)
	r.applyLater(t, "bar", 3)
	bar := r.momentum.bars["SPY"]
	bar.AdjustedBase = "2024-12-30"
	r.momentum.bases["SPY"] = bar.AdjustedBase
	in := reportOf(t, r.Handler, "bar:second", event.CompletedBarEventType, event.CompletedBarAdjustedVersion, bar)
	in.Sequence = 4
	r.refuse(t, in, "cannot state this input")
	if r.result.Err == nil || r.result.Err.Error() != "targetweight: a second bar for SPY before its session closed" {
		t.Fatalf("expected the handler's second-bar refusal, got %v", r.result.Err)
	}
}

func TestMomentumPaperShiftingMarkRefusal(t *testing.T) {
	r := startMomentumLater(t, nil, true)
	r.applyLater(t, "mark", 3)
	in, reason := momentumLaterInput(t, r.Handler, "stale_mark", 4)
	r.writer.inner = momentumErrorHandler{r.Handler, &shiftingMomentumErr{first: reason, later: "targetweight: some other reason"}}
	r.refuse(t, in, "cannot state this input")
}

func TestMomentumQuietRefusalText(t *testing.T) {
	for _, tc := range []struct{ first, refused string }{{"bar", "second_bar"}, {"mark", "stale_mark"}} {
		for _, fault := range []struct {
			name string
			err  error
		}{
			{"typed_nil", (*momentumRefusalErr)(nil)},
			{"panicking", &momentumRefusalErr{panics: true}},
			{"empty", errors.New("")},
		} {
			t.Run(tc.refused+"/"+fault.name, func(t *testing.T) {
				r := startMomentumLater(t, nil, false)
				r.applyLater(t, tc.first, 3)
				r.writer.inner = momentumErrorHandler{r.Handler, fault.err}
				in, _ := momentumLaterInput(t, r.Handler, tc.refused, 4)
				out, err := r.writer.Apply(t.Context(), in)
				if len(out) != 0 || !errors.Is(err, errUnsupportedOpening) || !errors.Is(r.result.Err, fault.err) {
					t.Fatalf("expected construction failure for %T, got %d decisions and %T", fault.err, len(out), err)
				}
			})
		}
	}
}

func TestMomentumLaterState(t *testing.T) {
	t.Run("prelude/approved", momentumPaperPrelude)
	for _, tc := range []struct {
		name  string
		kinds []string
	}{
		{"quiet/bar", []string{"bar"}},
		{"quiet/session", []string{"bar", "session"}},
		{"quiet/next_session", []string{"bar", "session", "next_bar"}},
		{"unmarked/two_stale", []string{"mark", "stale_mark", "earlier_mark"}},
		{"unmarked/per_instrument", []string{"mark", "ief_mark", "stale_mark", "ief_stale"}},
		{"quiet/mark", []string{"bar", "session", "mark"}},
		{"unmarked/second_bar", []string{"bar", "second_bar"}},
		{"unmarked/stale_mark", []string{"mark", "stale_mark"}},
		{"unmarked/earlier_mark", []string{"mark", "earlier_mark"}},
		// Dry prelude: an applied switch and a Flex transfer on an otherwise fresh gate (ADR 0030 §2).
		{"switch/prelude", []string{"switch_off", "cash_movement", "mark"}},
		{"switch/second_disengage", []string{"switch_off", "mark", "switch_off_again", "bar"}},
		{"switch/stale", []string{"switch_off", "stale_switch", "mark"}},
		{"switch/foreign", []string{"foreign_switch", "mark", "switch_off"}},
		{"cash/alone", []string{"cash_movement", "bar", "session"}},
	} {
		for _, path := range []string{"replay", "resume_then_next"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				live := startMomentumLater(t, nil, false)
				for i, kind := range tc.kinds {
					live.applyLater(t, kind, uint64(i+3))
				}
				resumed := startMomentumLater(t, live.log.Bytes(), false)
				if path == "resume_then_next" {
					seq := uint64(len(tc.kinds) + 3)
					live.applyLater(t, "successor", seq)
					resumed.applyLater(t, "successor", seq)
					if !bytes.Equal(live.log.Bytes(), resumed.log.Bytes()) {
						t.Fatal("resume changed continuation")
					}
				}
			})
		}
	}
	t.Run("boundary", momentumLaterBoundary)
	for _, fault := range []string{"same_id", "same_id_after_ief", "unbuilt_mark"} {
		t.Run("boundary/"+fault, func(t *testing.T) {
			r := startMomentumLater(t, nil, false)
			first, _ := momentumLaterInput(t, r.Handler, "mark", 3)
			stale, _ := momentumLaterInput(t, r.Handler, "stale_mark", 4)
			if fault != "unbuilt_mark" {
				r.applyLater(t, "mark", 3)
				if fault == "same_id_after_ief" {
					r.applyLater(t, "ief_mark", 4)
					stale.Sequence = 5
				}
				stale.ID = first.ID
			} else if _, err := r.Apply(t.Context(), first); err != nil {
				t.Fatal(err)
			}
			out, err := r.writer.Apply(t.Context(), stale)
			if len(out) != 0 || !errors.Is(err, errUnsupportedOpening) {
				t.Fatalf("expected construction failure, got %d decisions, %v", len(out), err)
			}
		})
	}
	// A replayed gate must equal the handler's exactly (ADR 0030 §2).
	t.Run("boundary/unstated_gate_change", func(t *testing.T) {
		r := startMomentumLater(t, nil, false)
		off, _ := momentumLaterInput(t, r.Handler, "switch_off", 3)
		if err := r.applyKillSwitch(off); err != nil {
			t.Fatal(err)
		}
		in, _ := momentumLaterInput(t, r.Handler, "mark", 3)
		r.refuse(t, in, "gate history")
	})
	t.Run("remembered_link", func(t *testing.T) {
		r := startMomentumLater(t, nil, false)
		r.applyLater(t, "bar", 3)
		in, _ := momentumLaterInput(t, r.Handler, "mark", 5)
		out, err := r.writer.Apply(t.Context(), in)
		if err != nil || len(out) != 1 {
			t.Fatalf("later mark: %v, %v", out, err)
		}
		p, err := event.DecodeAccountState(out[0].Payload, out[0].SchemaVersion)
		if err != nil || p.PreviousStateID == nil || *p.PreviousStateID != "account-state:3" {
			t.Fatalf("lost last built predecessor: %+v, %v", p, err)
		}
	})
}

// Replay the entire prelude or resume at the shifted mark before the
// next operator instruction (ADR 0030 §§2, 4 and ADR 0027 §4).
func momentumPaperPrelude(t *testing.T) {
	for _, kind := range []string{"switch_off_again", "stale_switch", "foreign_switch"} {
		for _, path := range []string{"replay", "resume_then_next"} {
			t.Run(kind+"/"+path, func(t *testing.T) {
				live := startMomentumLater(t, nil, true)
				live.applyLater(t, "switch_off", 3)
				live.applyLater(t, "cash_movement", 4)
				live.applyLater(t, "mark", 5)
				finish := func(r *momentumLaterRun) {
					t.Helper()
					r.applyLater(t, kind, 6)
					r.applyLater(t, "successor", 7)
				}
				if path == "replay" {
					finish(live)
				}
				resumed := startMomentumLater(t, live.log.Bytes(), true)
				if path == "resume_then_next" {
					finish(live)
					finish(resumed)
					if !bytes.Equal(live.log.Bytes(), resumed.log.Bytes()) {
						t.Fatal("resume changed the prelude continuation")
					}
				}
				checkMomentumLaterCash(t, live.Handler)
				checkMomentumLaterCash(t, resumed.Handler)
			})
		}
	}
}

// The writer observes market data without changing Momentum's decisions,
// refusals or retained prices (ADR 0030 §§1–3).
func TestMomentumMarketDataWithAndWithoutWriter(t *testing.T) {
	r := startMomentumLater(t, nil, false)
	plain, _, config := newMomentumOpening(t, r.cfg, false)
	for _, in := range []event.Envelope{config, openingCalendar(t, plain)} {
		if out, err := plain.Apply(t.Context(), in); err != nil || len(out) != 0 {
			t.Fatalf("plain opening %s: %d decisions, %v", in.ID, len(out), err)
		}
	}
	for i, kind := range []string{"bar", "second_bar", "mark", "ief_mark", "stale_mark", "earlier_mark", "ief_stale", "session", "successor", "next_bar",
		"switch_off", "stale_switch", "cash_movement", "foreign_switch", "switch_off_again"} {
		r.applyLater(t, kind, uint64(i+3))
		out, err := plain.Apply(t.Context(), r.result.Input)
		if !reflect.DeepEqual(out, r.result.Decisions) || !reflect.DeepEqual(err, r.result.Err) {
			t.Fatalf("%s: plain handler returned %v, %v, with writer %v, %v", kind, out, err, r.result.Decisions, r.result.Err)
		}
		if !SameState(plain, r.Handler) {
			t.Fatalf("%s: writer changed handler state", kind)
		}
	}
}

// The writer leaves the handler's gate holding the Flex deposit at
// Momentum's own quantity scale, fresh or resumed (ADR 0019, amended
// 2026-10-21; ADR 0026 D7-F; ADR 0030 §2).
func TestMomentumLaterCash(t *testing.T) {
	for _, kinds := range [][]string{{"switch_off", "cash_movement", "mark"}, {"cash_movement", "bar", "session"}} {
		t.Run(kinds[0], func(t *testing.T) {
			live := startMomentumLater(t, nil, false)
			for i, kind := range kinds {
				live.applyLater(t, kind, uint64(i+3))
			}
			checkMomentumLaterCash(t, live.Handler)
			checkMomentumLaterCash(t, startMomentumLater(t, live.log.Bytes(), false).Handler)
		})
	}
}

// Reconcile once, straddling the deposit, from a book read before the
// close (a book stamped at the close holds the rest of its day), with the
// book and the reconciliation both at Momentum's quantity scale (ADR 0019).
func checkMomentumLaterCash(t *testing.T, h *Handler) {
	t.Helper()
	scale := h.momentum.exec.QuantityScale()
	book := reconcile.CashBook("before", event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: h.cfg.AccountID,
		AsOf: refusalAt.Add(-time.Hour), Positions: []event.AccountPosition{}, Currency: "USD", QuantityScale: scale,
		NetLiquidation: 20000}, TotalCash: 20000, SettledCash: new(20000.0)})
	if err := h.gate.SetBook(book); err != nil {
		t.Fatal(err)
	}
	got, err := h.gate.Reconcile("after", event.ReconciliationPayload{AccountID: h.cfg.AccountID, AsOf: refusalAt.Add(time.Hour),
		Trigger: event.ReconciliationTriggerMorning, ReconciliationID: "morning", QuantityScale: scale,
		Positions: []event.AccountPosition{}, Unreadable: []string{}, Currency: "USD", TotalCash: 21000})
	if err != nil || got.State != nil || got.Result.Classification != event.ReconciliationExplained || !got.Result.CashCompared || len(got.Result.Components) != 1 {
		t.Fatalf("reconciliation: %+v, %v", got, err)
	}
	cash := got.Result.Components[0]
	if cash.Component != event.ReconciliationComponentCash || cash.Book != 2_000_000 || cash.Expected != 2_100_000 ||
		cash.Observed != cash.Expected || cash.Residual != 0 || !cash.Explained || !reflect.DeepEqual(cash.Explanations, []string{event.FlexLedgerIDPrefix + "T1"}) {
		t.Fatalf("wrong deposit evidence: %+v", cash)
	}
}

// Check the entire replacement set and the handler's original refusal (ADR 0030 §§1–3).
func (r *momentumLaterRun) applyLater(t *testing.T, kind string, seq uint64) {
	t.Helper()
	in, reason := momentumLaterInput(t, r.Handler, kind, seq)
	m := r.momentum
	bars, bases, marks, markAt := maps.Clone(m.bars), maps.Clone(m.bases), maps.Clone(m.marks), maps.Clone(m.markAt)
	before := r.rec.Entries()
	prior := before[len(before)-1].Envelope
	standing := r.gate.StandingSnapshot()
	out, err := r.rec.Apply(t.Context(), in)
	if (err != nil) != (reason != "") || err != nil && (err.Error() != reason || !errors.Is(err, r.result.Err)) {
		t.Fatalf("%s: want original reason %q, got %v", kind, reason, err)
	}
	if reason != "" && (!reflect.DeepEqual(bars, m.bars) || !maps.Equal(bases, m.bases) ||
		!reflect.DeepEqual(marks, m.marks) || !maps.Equal(markAt, m.markAt)) {
		t.Fatal("refusal changed prices or their provenance")
	}
	// A plain refusal's v1 mark comes first, then the state (ADR 0030 §3).
	refusals := 0
	if event.RecordsRefusal(in.Type) {
		refusals = 1
	}
	group, ok := r.rec.Committed(in.ID)
	if !ok || r.rec.Failed() || group.Refusal != reason || !reflect.DeepEqual(group.Input, in) ||
		len(r.result.Decisions) != refusals || len(out) != refusals+1 || len(group.Decisions) != refusals+1 ||
		!bytes.Equal(group.Decisions[refusals].Payload, out[refusals].Payload) || len(r.rec.Entries()) != len(before)+2+refusals {
		t.Fatalf("%s: want just input, %d refusals and state", kind, refusals)
	}
	if refusals == 1 && (group.Decisions[0].Type != event.InputRefusedEventType || group.Decisions[0].ID != "input-refused:"+in.ID) {
		t.Fatal("refusal mark missing or not first")
	}
	state := group.Decisions[refusals]
	if state.Type != event.AccountStateEventType || state.ID != fmt.Sprintf("account-state:%d", seq) {
		t.Fatal("missing final state")
	}
	got, err := event.DecodeAccountState(state.Payload, state.SchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	want := event.AccountStatePayload{AccountID: r.cfg.AccountID, StrategyID: "momentum", InputID: in.ID, InputType: in.Type, InputSequence: seq,
		PreviousStateID: &prior.ID,
		Strategy:        event.StateStrategy{Momentum: &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}},
		Orders:          []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
		Standing: []event.StateStanding{}, Sales: []event.StateSale{}, Releases: []event.StateRelease{},
		CashAccount: []event.StateCashAccount{}, Book: []event.StateBook{}, PendingCash: []event.StatePendingCash{}}
	if event.RecordsRefusal(in.Type) {
		mark := "input-refused:" + in.ID
		want.Report = &event.StateReport{Outcome: "refused", ClientOrderIDs: []string{}, RefusalDecisionID: &mark,
			PossibleVenueOrderIDs: []string{}, AllEarlierReleases: in.Type == event.OrderLifecycleEventType}
	}
	// Only a changed switch ID replaces the standing (ADR 0030 §2).
	if in.Type == event.KillSwitchEventType {
		after := r.gate.StandingSnapshot()
		if reason == "" {
			if !after.LastKillSet || after.LastKill != in.ID || !after.LastKillAt.Equal(in.EventTime) || after.KillEngaged || after.KillID != "" {
				t.Fatalf("gate did not apply switch %s: %+v", in.ID, after)
			}
			want.Standing = []event.StateStanding{momentumStatedSwitch(t, r.cfg, in.ID)}
			if r.cfg.Mode == event.TradingModePaper {
				want.Standing[0].AcceptedApprovalID = &before[1].Envelope.ID
			}
		} else if !reflect.DeepEqual(standing, after) {
			t.Fatal("refused switch changed the gate standing")
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: state %+v, want %+v", kind, got, want)
	}
}

// No calendar, bar or session can have reached a paper handler through
// the writer, even if the next input is a supported mark (ADR 0030 §§2, 4).
func TestMomentumPaperSessionHistory(t *testing.T) {
	for _, fault := range []string{"direct_bar", "calendar", "started", "bars", "bases", "last", "last_end", "adjusted", "raw", "barred"} {
		for _, path := range []string{"fresh", "resume"} {
			t.Run(fault+"/"+path, func(t *testing.T) {
				r := startMomentumLater(t, nil, true)
				if path == "resume" {
					r = startMomentumLater(t, r.log.Bytes(), true)
				}
				m := r.momentum
				switch fault {
				case "direct_bar":
					bar, _ := momentumLaterInput(t, r.Handler, "bar", 3)
					if out, err := r.Apply(t.Context(), bar); err != nil || len(out) != 0 || !r.started || len(m.bars) != 1 || len(m.bases) != 1 {
						t.Fatalf("direct bar: %d decisions, %v", len(out), err)
					}
				case "calendar":
					m.calendar = []string{"2025-01-02", "2025-01-03"}
				case "started":
					r.started = true
				case "bars":
					m.bars["SPY"] = event.CompletedBarAdjustedPayload{}
				case "bases":
					m.bases["SPY"] = "2024-12-31"
				case "last":
					m.last = "2025-01-02"
				case "last_end":
					m.lastEnd = refusalAt
				case "adjusted":
					m.adjusted["SPY"] = map[string]float64{"2025-01-02": 100}
				case "raw":
					m.raw = map[string]float64{"SPY": 100}
				case "barred":
					m.barred = map[string]bool{"SPY": true}
				}
				in, _ := momentumLaterInput(t, r.Handler, "mark", 3)
				r.refuse(t, in, "session history")
			})
		}
	}
}

// Isolate the builder's memory from the handler's approval flags (ADR 0030 §§1–2).
func momentumLaterBoundary(t *testing.T) {
	for _, kind := range []string{"non_dry", "accepted_opening", "approved_flag", "approval_evidence", "no_opening"} {
		for _, path := range []string{"fresh", "resume"} {
			t.Run(kind+"/"+path, func(t *testing.T) {
				approved := kind == "accepted_opening"
				cfg := momentumOpeningConfig()
				cfg.Mode = event.TradingModeDryRun
				r := startMomentumLaterWithConfig(t, nil, approved, cfg)
				if path == "resume" {
					r = startMomentumLaterWithConfig(t, r.log.Bytes(), approved, cfg)
				}
				switch kind {
				case "non_dry":
					r.cfg.Mode = event.TradingModePaper
				case "accepted_opening":
					r.approved, r.awaiting, r.momentum.accepted = false, false, acceptedApproval{}
				case "approved_flag":
					r.approved = true
				case "approval_evidence":
					r.momentum.accepted = acceptedApproval{id: "approval", schemaVersion: 1, payloadHash: "accepted"}
				case "no_opening":
					r.writer.build = MomentumState(r.Handler)
				}
				in, _ := momentumLaterInput(t, r.Handler, "mark", 3)
				r.refuse(t, in, "dry calendar")
			})
		}
	}
	for _, fault := range []string{"no_opening", "wrong_id", "missing_record", "wrong_hash", "wrong_schema",
		"unapproved", "unapproved_lifecycle", "unarmed", "live", "bar"} {
		for _, path := range []string{"fresh", "resume"} {
			t.Run("paper/"+fault+"/"+path, func(t *testing.T) {
				r := startMomentumLater(t, nil, true)
				r.applyLater(t, "switch_off", 3)
				if path == "resume" {
					r = startMomentumLater(t, r.log.Bytes(), true)
				}
				kind, want := "mark", "approved paper opening"
				switch fault {
				case "no_opening":
					r.writer.build = MomentumState(r.Handler)
				case "wrong_id":
					r.momentum.accepted.id = "another"
				case "missing_record":
					r.momentum.accepted.payloadHash = ""
				case "wrong_hash":
					a := openingIRAApproval()
					a.StartingBook.TotalCash++
					r.momentum.accepted.payloadHash = momentumApprovalInput(t, r.Handler, a).PayloadHash
				case "wrong_schema":
					r.momentum.accepted.schemaVersion--
				case "unapproved", "unapproved_lifecycle":
					r.approved = false
					if fault == "unapproved_lifecycle" {
						kind = "refused_lifecycle"
					}
				case "unarmed":
					r.awaiting = false
				case "live":
					r.cfg.Mode = event.TradingModeLive
				case "bar":
					kind, want = "bar", "cannot state this input"
				}
				in, _ := momentumLaterInput(t, r.Handler, kind, 4)
				r.refuse(t, in, want)
				if kind == "refused_lifecycle" && (r.result.Err == nil || len(r.result.Decisions) != 1 || r.result.Decisions[0].Type != event.InputRefusedEventType) {
					t.Fatal("expected a refused lifecycle report")
				}
			})
		}
	}
	for _, kind := range []string{"orders_nil", "orders_zero", "orders_working", "orders_ended",
		"rebalance", "carried", "pending", "snapshot", "universe", "histories", "retracted", "unavailable", "sell_fills",
		"gate_book", "gate_reservation", "switch", "incident", "broker"} {
		t.Run("history_"+kind, func(t *testing.T) {
			r := startMomentumLater(t, nil, false)
			injectMomentumHistory(t, r, kind)
			in, _ := momentumLaterInput(t, r.Handler, "mark", 3)
			r.refuse(t, in, "history")
		})
	}
	for _, kind := range []string{"foreign_config", "other_build", "nested", "decisions", "missing_mark_version", "missing_bar", "changed_bar", "bad_mark", "bad_bar", "failed_session",
		"warmup_decision", "different_session", "different_base", "calendar", "engaging_switch", "mismatched_switch_refusal", "switch_decisions", "bad_switch", "bad_cash", "refused_cash",
		"builder_switch_version", "builder_cash_version", "switch_source", "switch_id", "switch_event_time", "switch_recorded_at",
		"stale_switch_source", "shifting_switch_refusal", "switch_extra_field", "switch_recased_key", "stale_switch_extra_field",
		"switch_causation", "switch_correlation"} {
		t.Run(kind, func(t *testing.T) {
			r := startMomentumLater(t, nil, false)
			in, _ := momentumLaterInput(t, r.Handler, "mark", 3)
			want := "cannot state this input"
			switch kind {
			case "foreign_config":
				in.ConfigurationHash = event.HashPayload([]byte("other"))
				want = "does not match"
			case "other_build":
				in.StrategyVersion = "momentum/" + MomentumRulesVersion + "+other"
				want = "does not match"
			case "nested":
				in.Payload = bytes.Replace(in.Payload, []byte("{"), []byte(`{"nested":{"a":1,"a":2},`), 1)
				in.PayloadHash = event.HashPayload(in.Payload)
				want = "more than once"
			case "decisions":
				build := r.writer.build
				r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
					s.Decisions = []event.Envelope{{Type: event.InputRefusedEventType}}
					return build(s)
				}
				want = "decisions"
			case "missing_mark_version":
				build := r.writer.build
				r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
					delete(r.momentum.markAt, "SPY")
					return build(s)
				}
			case "missing_bar", "changed_bar":
				in, _ = momentumLaterInput(t, r.Handler, "bar", 3)
				build := r.writer.build
				r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
					if kind == "missing_bar" {
						delete(r.momentum.bars, "SPY")
					} else {
						bar := r.momentum.bars["SPY"]
						bar.Raw.Close = 101
						r.momentum.bars["SPY"] = bar
					}
					return build(s)
				}
			case "bad_mark":
				in.SchemaVersion = 999
			case "bad_bar":
				in, _ = momentumLaterInput(t, r.Handler, "bar", 3)
				in.SchemaVersion = 999
			case "failed_session":
				in, _ = momentumLaterInput(t, r.Handler, "session", 3)
			case "warmup_decision":
				r.momentum.calendar = []string{"2025-01-02", "2025-02-03"}
				r.decideFrom = refusalAt.Add(time.Hour)
				r.applyLater(t, "bar", 3)
				in, _ = momentumLaterInput(t, r.Handler, "session", 4)
			case "different_session", "different_base":
				r.applyLater(t, "bar", 3)
				bar := r.momentum.bars["SPY"]
				if kind == "different_base" {
					bar.AdjustedBase = "2024-12-30"
				} else {
					bar.PeriodEnd = bar.PeriodEnd.Add(24 * time.Hour)
				}
				in = reportOf(t, r.Handler, "bar:second", event.CompletedBarEventType, event.CompletedBarAdjustedVersion, bar)
				in.Sequence = 4
			case "calendar":
				in = openingCalendar(t, r.Handler)
				in.ID, in.Sequence = "later", 3
			case "engaging_switch":
				// A later state cannot state an engaged switch (ADR 0030 §2).
				in, _ = momentumLaterInput(t, r.Handler, kind, 3)
				want = "engaged"
			case "mismatched_switch_refusal":
				// A switch error the replayed gate would not give is not stated.
				in, _ = momentumLaterInput(t, r.Handler, "foreign_switch", 3)
				build := r.writer.build
				r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
					// A stored-text error, so only its reason can differ.
					s.Err = fmt.Errorf("targetweight: some other reason: %w", s.Err)
					return build(s)
				}
				want = "does not match the replayed gate"
			case "switch_decisions":
				in, _ = momentumLaterInput(t, r.Handler, "switch_off", 3)
				build := r.writer.build
				r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
					s.Decisions = []event.Envelope{{Type: event.InputRefusedEventType}}
					return build(s)
				}
				want = "its decisions"
			case "bad_switch", "bad_cash":
				in, _ = momentumLaterInput(t, r.Handler, map[string]string{"bad_switch": "switch_off", "bad_cash": "cash_movement"}[kind], 3)
				in.SchemaVersion = 999
				want = "version"
			case "builder_switch_version", "builder_cash_version":
				// The handler read the input at its own version; the builder
				// checks the version it is handed itself (ADR 0015).
				in, _ = momentumLaterInput(t, r.Handler, map[string]string{"builder_switch_version": "switch_off", "builder_cash_version": "cash_movement"}[kind], 3)
				build := r.writer.build
				r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
					s.Input.SchemaVersion = 999
					return build(s)
				}
				want = "schema version 999 is not the version"
			case "switch_source", "switch_id", "switch_event_time", "switch_recorded_at", "stale_switch_source":
				// Only the operator tool's own envelope states a switch
				// (internal/operator, Record.Envelope; ADR 0030 §2).
				if kind == "stale_switch_source" {
					r.applyLater(t, "switch_off", 3)
					in, _ = momentumLaterInput(t, r.Handler, "stale_switch", 4)
				} else {
					in, _ = momentumLaterInput(t, r.Handler, "switch_off", 3)
				}
				switch kind {
				case "switch_source", "stale_switch_source":
					in.Source = "fixture"
				case "switch_id":
					in.ID = "switch_off"
				case "switch_event_time":
					in.EventTime = in.EventTime.Add(time.Second)
				case "switch_recorded_at":
					in.RecordedAt = in.RecordedAt.Add(time.Second)
				}
				want = "not the operator tool's record"
			case "switch_extra_field", "switch_recased_key", "stale_switch_extra_field", "switch_causation", "switch_correlation":
				// The operator tool writes exactly its payload and no
				// provenance links; its inbox refuses any other bytes
				// (internal/operator, Decode and Record.Envelope; ADR 0030 §2).
				if kind == "stale_switch_extra_field" {
					r.applyLater(t, "switch_off", 3)
					in, _ = momentumLaterInput(t, r.Handler, "stale_switch", 4)
				} else {
					in, _ = momentumLaterInput(t, r.Handler, "switch_off", 3)
				}
				raw := bytes.Clone(in.Payload)
				switch kind {
				case "switch_extra_field", "stale_switch_extra_field":
					raw = append(raw[:len(raw)-1], []byte(`,"note":"x"}`)...)
				case "switch_recased_key":
					raw = bytes.Replace(raw, []byte(`"engaged"`), []byte(`"Engaged"`), 1)
				case "switch_causation":
					in.CausationID = "mark:0"
				case "switch_correlation":
					in.CorrelationID = "fixture"
				}
				if bytes.Equal(raw, in.Payload) && in.CausationID == "" && in.CorrelationID == "" {
					t.Fatal("the fixture changed nothing")
				}
				in.Payload, in.PayloadHash = raw, event.HashPayload(raw)
				want = "not the operator tool's record"
			case "shifting_switch_refusal":
				// The builder must check the text the recorder keeps, not a
				// first reading of an error whose text later changes (ADR 0030 §3).
				r.applyLater(t, "switch_off", 3)
				var reason string
				in, reason = momentumLaterInput(t, r.Handler, "stale_switch", 4)
				r.writer.inner = momentumErrorHandler{r.Handler, &shiftingMomentumErr{first: reason, later: "targetweight: some other reason"}}
				want = "does not match the replayed gate"
			case "refused_cash":
				// A refused transfer (only an ID reused for another movement,
				// which delivery refuses first) is not stated (ADR 0019).
				in, _ = momentumLaterInput(t, r.Handler, "cash_movement", 3)
				build := r.writer.build
				r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
					s.Err = errors.New("targetweight: refused")
					return build(s)
				}
				want = "refused Momentum cash movement"
			}
			r.refuse(t, in, want)
			if kind == "warmup_decision" && (r.result.Err != nil || len(r.result.Decisions) != 0 || !r.momentum.lastEnd.Equal(refusalAt)) {
				t.Fatal("expected a silent decision close")
			}
		})
	}
}

// shiftingMomentumErr gives the handler's text when first read and other
// text after it.
type shiftingMomentumErr struct {
	first, later string
	read         bool
}

func (e *shiftingMomentumErr) Error() string {
	if e.read {
		return e.later
	}
	e.read = true
	return e.first
}

func (r *momentumLaterRun) refuse(t *testing.T, in event.Envelope, want string) {
	t.Helper()
	before := bytes.Clone(r.log.Bytes())
	out, err := r.rec.Apply(t.Context(), in)
	if len(out) != 0 || err == nil || !strings.Contains(err.Error(), want) || !r.rec.Failed() || !bytes.Equal(before, r.log.Bytes()) {
		t.Fatalf("want construction failure %q with no commit, got %d decisions, %v", want, len(out), err)
	}
	if _, ok := r.rec.Committed(in.ID); ok || want == "cannot state this input" && !errors.Is(err, errUnsupportedOpening) {
		t.Fatalf("unexpected commit or refusal: %v", err)
	}
}

// injectMomentumHistory leaves one piece of order, observation or gate
// history that no empty replacement can state (ADR 0030 §2).
func injectMomentumHistory(t *testing.T, r *momentumLaterRun, kind string) {
	t.Helper()
	m := r.momentum
	o := event.OrderReleasedPayload{AccountID: r.cfg.AccountID, ClientOrderID: "tw-other", InstrumentID: "IEF",
		Side: event.OrderSideSell, Quantity: 10000, QuantityScale: m.exec.QuantityScale(), LimitPrice: 100}
	var err error
	switch kind {
	case "orders_nil":
		m.orders = nil
	case "orders_zero":
		m.orders = &event.OrderReports{}
	case "orders_working", "orders_ended":
		m.orders.Release(o)
		if kind == "orders_ended" {
			_, err = m.orders.Lifecycle(event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
				Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, OccurredAt: refusalAt,
				Synthetic: true, Status: event.OrderLifecycleStatusCanceled})
		}
	case "rebalance":
		m.rebalance = &rebalance{}
	case "carried":
		m.carried = &event.RebalanceInProgress{}
	case "pending":
		m.pending = &pendingDecision{}
	case "snapshot":
		m.snapshot = &event.AccountCashSnapshotPayload{}
	case "universe":
		m.universe = &event.UniverseSnapshotPayload{}
	case "histories":
		m.histories["IEF"] = event.CloseHistoryPayload{}
	case "retracted":
		m.retracted["2025-01-01"] = true
	case "unavailable":
		m.unavailable["IEF"] = event.MarkUnavailablePayload{}
	case "sell_fills":
		m.sellFills = []event.TargetWeightFillPayload{{}}
	case "gate_book":
		err = r.gate.SetBook(reconcile.Book{AnchorID: "snapshot", AsOf: refusalAt, QuantityScale: o.QuantityScale})
	case "gate_reservation":
		err = r.gate.RestoreReleased(o, nil, time.Time{}, "")
		if _, book := r.gate.BookSnapshot(); book || r.gate.PendingSells("IEF") != o.Quantity || r.gate.State() != event.EngineStateNormal {
			t.Fatal("expected a reservation alone")
		}
	case "switch":
		err = r.gate.SetKillSwitch("off", event.KillSwitchPayload{AccountID: r.cfg.AccountID, AsOf: refusalAt, Operator: "owner", Detail: "off"})
	case "incident":
		err = r.gate.RestoreIncident(*openingIncident(true))
	case "broker":
		_, err = r.gate.ObserveBroker("reading", event.BrokerSnapshotPayload{AccountID: r.cfg.AccountID, AsOf: refusalAt,
			NetLiquidation: 10000, ExcessLiquidity: 100, QuantityScale: o.QuantityScale,
			Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, Unreadable: []string{}})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Each builder keeps its own stated switches, transfers and predecessor,
// so interleaved dry runs write exactly what each writes alone (ADR 0030 §§1–2).
func TestMomentumStatePerRunLater(t *testing.T) {
	plans := [][]string{{"switch_off", "cash_movement", "mark", "bar"}, {"cash_movement", "bar", "switch_off", "session"}}
	var solo [][]byte
	for _, kinds := range plans {
		r := startMomentumLater(t, nil, false)
		for i, kind := range kinds {
			r.applyLater(t, kind, uint64(i+3))
		}
		solo = append(solo, r.log.Bytes())
	}
	if bytes.Equal(solo[0], solo[1]) {
		t.Fatal("need different runs")
	}
	runs := []*momentumLaterRun{startMomentumLater(t, nil, false), startMomentumLater(t, nil, false)}
	for j := range plans[0] {
		for i, kinds := range plans {
			runs[i].applyLater(t, kinds[j], uint64(j+3))
		}
	}
	for i, r := range runs {
		if !bytes.Equal(r.log.Bytes(), solo[i]) {
			t.Fatalf("run %d: interleaving changed its log", i)
		}
	}
}

// One Flex transaction is one movement, whatever envelope carries it, and
// a recorded amount must be the decimal the float64 holds: either would
// otherwise let the builder certify cash IBKR never moved (ADR 0019,
// "Quantities and unexplained cash residuals both have zero tolerance").
func TestMomentumLaterCashRefusals(t *testing.T) {
	for _, path := range []string{"fresh", "resume"} {
		t.Run("alias/"+path, func(t *testing.T) {
			r := startMomentumLater(t, nil, false)
			r.applyLater(t, "cash_movement", 3)
			if path == "resume" {
				r = startMomentumLater(t, r.log.Bytes(), false)
			}
			in, _ := momentumLaterInput(t, r.Handler, "cash_movement", 4)
			in.ID = "cash_movement:alias"
			r.refuse(t, in, `its ID "cash_movement:alias" is not ibkr-flex:`)
		})
		// A padded transaction ID would pass an exact comparison with the
		// same transaction stated unpadded (the Flex reader's rule, event.CheckFlexTransfer).
		for _, id := range []string{"T1 ", "\tT1", "T1\u00a0"} {
			t.Run("padded/"+path+"/"+strconv.Quote(id), func(t *testing.T) {
				r := startMomentumLater(t, nil, false)
				seq := uint64(3)
				if path == "resume" {
					r.applyLater(t, "cash_movement", 3)
					r = startMomentumLater(t, r.log.Bytes(), false)
					seq = 4
				}
				in := momentumFlexTransfer(t, r.Handler, id, seq)
				r.refuse(t, in, "empty or padded with white space")
			})
		}
	}
	// On replay a transfer carries the identity the engine's Flex ledger
	// gives it (event.CheckFlexTransfer; ADR 0019).
	for _, fault := range []struct{ name, want string }{
		{"source", `its source "fixture" is not ibkr-flex`}, {"restated_id", "is not ibkr-flex: and its transaction ID"},
		{"restated_transaction", "marks a restatement's record"},
		{"event_time", "is not its as of"}, {"recorded_at", "is not its as of"},
		{"causation", "provenance link"}, {"correlation", "provenance link"},
		{"lone_surrogate", "lone surrogate escape"}, {"not_utf8", "not valid UTF-8"},
	} {
		t.Run("identity/"+fault.name, func(t *testing.T) {
			r := startMomentumLater(t, nil, false)
			in := momentumFlexTransfer(t, r.Handler, "T1", 3)
			switch fault.name {
			case "source":
				in.Source = "fixture"
			case "restated_id":
				in.ID += event.FlexCostRestated + "1"
			case "restated_transaction":
				in = momentumFlexTransfer(t, r.Handler, "T1"+event.FlexCostRestated+"1", 3)
			case "event_time":
				in.EventTime = in.EventTime.Add(time.Second)
			case "recorded_at":
				in.RecordedAt = in.RecordedAt.Add(time.Second)
			case "causation":
				in.CausationID = "mark:0"
			case "correlation":
				in.CorrelationID = "fixture"
			case "lone_surrogate", "not_utf8":
				// Decoded, either reads as U+FFFD, matching an envelope ID
				// that states U+FFFD (ADR 0015, fail closed).
				in = momentumFlexTransfer(t, r.Handler, "T1\ufffd", 3)
				bad := map[string]string{"lone_surrogate": `\ud800`, "not_utf8": "\xff"}[fault.name]
				raw := bytes.Replace(in.Payload, []byte("T1\ufffd"), []byte("T1"+bad), 1)
				in.Payload, in.PayloadHash = raw, event.HashPayload(raw)
			}
			r.refuse(t, in, fault.want)
		})
	}
	for _, field := range []string{"amount", "equity_before"} {
		t.Run("lossy/"+field, func(t *testing.T) {
			r := startMomentumLater(t, nil, false)
			in, _ := momentumLaterInput(t, r.Handler, "cash_movement", 3)
			old := map[string]string{"amount": `"amount":1000,`, "equity_before": `"equity_before":20000,`}[field]
			lossy := strings.Replace(old, ",", ".00499999999999999,", 1)
			if !bytes.Contains(in.Payload, []byte(old)) {
				t.Fatalf("payload %s lacks %s", in.Payload, old)
			}
			in.Payload = bytes.Replace(in.Payload, []byte(old), []byte(lossy), 1)
			in.PayloadHash = event.HashPayload(in.Payload)
			r.refuse(t, in, "its "+field)
		})
	}
}

// momentumFlexTransfer is the cash_movement fixture naming transaction id,
// under the engine's Flex envelope for it.
func momentumFlexTransfer(t *testing.T, h *Handler, id string, seq uint64) event.Envelope {
	t.Helper()
	in, _ := momentumLaterInput(t, h, "cash_movement", seq)
	p := event.CashMovementPayload{AsOf: in.EventTime, Amount: 1000, Currency: "USD", EquityBefore: 20000, TransactionID: id}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	in.ID, in.Payload, in.PayloadHash = event.FlexLedgerIDPrefix+id, raw, event.HashPayload(raw)
	return in
}
