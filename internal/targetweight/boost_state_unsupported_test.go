package targetweight

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// Capture the handler's own result before the writer joins a construction
// error or the recorder withholds the decisions (ADR 0030 §§1, 3).
type boostOpeningProbe struct {
	*Handler
	calls, builds       int
	prefix              []event.Envelope
	cause, construction error
}

func (p *boostOpeningProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	p.calls++
	p.prefix, p.cause = p.Handler.Apply(ctx, in)
	return p.prefix, p.cause
}

func testBoostUnsupported(t *testing.T) {
	const (
		input   = "unsupported Boost opening input or disposition"
		state   = "unsupported Boost opening state"
		reading = "cannot state switch or reading evidence"
	)
	for _, tc := range []struct {
		name, original, construction string
	}{
		{"unknown_fill", "reports order tw-unknown in a dry-run", state},
		{"calendar", "is not one this handler reads", input},
		{"injected_processing_failure", "the count is broken", ""},
		{"account_snapshot", "", input},
		{"urgent_release", "", state},
		{"engine_state", "", input},
		{"kill_switch", "", reading},
		{"broker_no_release", "", reading},
		{"margin_no_release", "", reading},
		{"later_bar", "", state},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := event.TradingModeDryRun
			fatal := tc.name == "injected_processing_failure"
			if fatal || tc.name == "urgent_release" {
				mode = event.TradingModePaper
			}
			h, w, opening := newBoostOpening(t, mode)
			p := &boostOpeningProbe{Handler: h}
			w.inner = p
			var buf durableLog
			log, err := journal.CreateLog(&buf, journal.NewLogHeader(h.hash, h.strategyVersion))
			if err != nil {
				t.Fatal(err)
			}
			rec := journal.NewAccountStateRecorder(w, log, journal.DefaultMaxRecords)
			if tc.name == "later_bar" {
				w.AwaitApproval()
			}
			if out, err := rec.Apply(t.Context(), opening); err != nil || len(out) != 0 {
				t.Fatalf("configuration: %d decisions, %v", len(out), err)
			}
			in := unsupportedBoostInput(t, h, tc.name)
			in.Sequence = 2
			if tc.name == "later_bar" {
				approval := boostApprovalInput(t, h, boostApproval(h, "first_holdings"))
				out, err := rec.Apply(t.Context(), approval)
				if err != nil {
					t.Fatal(err)
				}
				checkBoostStart(t, h, approval, out, "accepted")
				in.Sequence++
			}
			if err := in.Validate(); err != nil {
				t.Fatal(err)
			}
			before, held := bytes.Clone(buf.Bytes()), rec.Entries()
			p.watchBuild(t, w, in)
			out, err := rec.Apply(t.Context(), in)
			if (p.cause != nil) != (tc.original != "") || p.cause != nil && (!strings.Contains(p.cause.Error(), tc.original) || !errors.Is(err, p.cause)) {
				t.Fatalf("want original %q, got handler %v, recorder %v", tc.original, p.cause, err)
			}
			checkUnsupportedBoostEffect(t, p, in, tc.name)
			held = append(held, journal.Entry{Kind: journal.KindInput, Envelope: in})
			for i, d := range p.prefix {
				held = append(held, journal.Entry{Kind: journal.KindDecision, Envelope: replay.Stamp(in, d, uint64(i+1))})
			}
			if !reflect.DeepEqual(rec.Entries(), held) {
				t.Fatal("live journal lost the input or stamped prefix")
			}
			if fatal {
				wantProcessingFailed(t, in, out, err, tc.original)
				group, ok := rec.Committed(in.ID)
				r, readErr := journal.RecoverLog(bytes.NewReader(buf.Bytes()))
				if p.builds != 0 || rec.Failed() || !ok || group.Sent != 0 || group.Refusal != p.cause.Error() ||
					!reflect.DeepEqual(group.Decisions, []event.Envelope{held[2].Envelope}) ||
					readErr != nil || r.Torn != nil || !reflect.DeepEqual(r.Entries, held) {
					t.Fatalf("fatal mark must commit alone before the recorder stops: builds=%d failed=%t read=%v", p.builds, rec.Failed(), readErr)
				}
			} else {
				var failed *event.ProcessingFailedError
				if p.builds != 1 || p.construction == nil || !strings.Contains(p.construction.Error(), tc.construction) ||
					!errors.Is(err, p.construction) || errors.As(err, &failed) || !strings.Contains(err.Error(), "build account state") ||
					!strings.Contains(err.Error(), "missing final "+event.AccountStateEventType) {
					t.Fatalf("want one build and construction refusal %q, got %d builds, %v", tc.construction, p.builds, err)
				}
				if _, ok := rec.Committed(in.ID); ok || !rec.Failed() || len(out) != 0 || !bytes.Equal(buf.Bytes(), before) {
					t.Fatal("construction failure must stop immediately without commit or delivery")
				}
			}
			p.checkNext(t, w, rec, &buf, in, err, fatal)
		})
	}
}

// Count builds for the challenged input only. A later bar follows a
// separately committed opening approval (ADR 0030 §§1–2).
func (p *boostOpeningProbe) watchBuild(t *testing.T, w *stateWriter, in event.Envelope) {
	t.Helper()
	build := w.build
	w.build = func(r StateResult) (event.AccountStatePayload, error) {
		p.builds++
		if !reflect.DeepEqual(r.Input, in) || !reflect.DeepEqual(r.Decisions, p.prefix) ||
			!errors.Is(r.Err, p.cause) || !errors.Is(p.cause, r.Err) {
			t.Fatal("builder lost the handler result")
		}
		s, err := build(r)
		p.construction = err
		if !reflect.DeepEqual(s, event.AccountStatePayload{}) {
			t.Error("builder returned a partial state")
		}
		return s, err
	}
}

// An opening failure blocks the writer. After a later construction
// failure the recorder alone blocks the next input (ADR 0030 §§1–3).
func (p *boostOpeningProbe) checkNext(t *testing.T, w *stateWriter, rec *journal.Recorder, buf *durableLog, in event.Envelope, err error, fatal bool) {
	t.Helper()
	held := rec.Entries()
	if w.noUsableStart != (in.Sequence == 2) {
		t.Fatal("only an opening failure should latch the writer")
	}
	next := boostOpeningBar(t, p.Handler, p.cfg.Boost.InstrumentID)
	next.ID, next.Sequence = "next", in.Sequence+1
	calls, built := p.calls, p.builds
	if w.noUsableStart && !fatal {
		if out, err := w.Apply(t.Context(), next); err == nil || !strings.Contains(err.Error(), "no usable starting state") || len(out) != 0 {
			t.Fatalf("writer allowed the next input: %v", err)
		}
	}
	before := bytes.Clone(buf.Bytes())
	out, nextErr := rec.Apply(t.Context(), next)
	if fatal {
		if nextErr == nil || !strings.Contains(nextErr.Error(), "no usable starting state") {
			t.Fatalf("missing writer guard after fatal input: %v", nextErr)
		}
		held = append(held, journal.Entry{Kind: journal.KindInput, Envelope: next})
	} else if !errors.Is(nextErr, err) {
		t.Fatalf("recorder lost its failure: %v", nextErr)
	}
	if _, ok := rec.Committed(next.ID); ok || !rec.Failed() || p.calls != calls || p.builds != built ||
		len(out) != 0 || !bytes.Equal(buf.Bytes(), before) || !reflect.DeepEqual(rec.Entries(), held) {
		t.Fatal("next input reached the handler, changed evidence or was delivered")
	}
}

func unsupportedBoostInput(t *testing.T, h *Handler, kind string) event.Envelope {
	t.Helper()
	account, instrument := h.cfg.AccountID, h.cfg.Boost.InstrumentID
	switch kind {
	case "unknown_fill":
		return fillOf(t, h, event.OrderReleasedPayload{AccountID: account, ClientOrderID: "tw-unknown", InstrumentID: instrument, Side: event.OrderSideBuy}, 1)
	case "calendar":
		p := event.SessionCalendarPayload{Source: "fixture", Sessions: []string{refusalAt.Format(time.DateOnly)}}
		if err := p.Validate(); err != nil {
			t.Fatal(err)
		}
		return reportOf(t, h, kind, event.SessionCalendarEventType, event.SessionCalendarSchemaVersion, p)
	case "injected_processing_failure":
		// Fault injection only. The retirement ends the pending sale before
		// the verdict count fails (ADR 0027, note of 2026-12-17).
		o := event.OrderReleasedPayload{AccountID: account, ClientOrderID: "tw-sell", InstrumentID: instrument, Side: event.OrderSideSell, Quantity: 7, LimitPrice: 10}
		h.release(o)
		h.watch = &watched{order: o}
		h.verdicts.Release(o.ClientOrderID)
		if err := h.gate.RestoreReleased(o, nil, time.Time{}, ""); err != nil {
			t.Fatal(err)
		}
		if h.gate.PendingSells(instrument) != o.Quantity {
			t.Fatal("missing preloaded sale")
		}
		h.retireVerdict = func(string, string) error { return errors.New("the count is broken") }
		typ, version, p := retirementOf(o)
		return reportOf(t, h, kind, typ, version, p)
	case "account_snapshot":
		p := event.AccountPositionsSnapshotPayload{AccountID: account, AsOf: refusalAt, Currency: "USD", NetLiquidation: 10000,
			Positions: []event.AccountPosition{{InstrumentID: instrument, Quantity: 10}}}
		return reportOf(t, h, kind, event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, p)
	case "urgent_release", "broker_no_release":
		p := event.BrokerSnapshotPayload{AccountID: account, AsOf: refusalAt, MarketOpen: true, NetLiquidation: 10000, ExcessLiquidity: 9000,
			Positions: []event.BrokerPosition{{InstrumentID: instrument, Quantity: 120, Mark: 100, MarkSet: true}}, OpenOrders: []event.BrokerOrder{}, Unreadable: []string{}}
		if kind == "urgent_release" {
			p.ExcessLiquidity = 1000
		}
		return reportOf(t, h, kind, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, p)
	case "engine_state":
		p := event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "recorded"}
		return reportOf(t, h, "engine-state:joint:1", event.EngineStateEventType, event.EngineStateScopedVersion, p)
	case "kill_switch":
		p := event.KillSwitchPayload{AccountID: account, AsOf: refusalAt, Operator: "owner", Detail: "off"}
		return reportOf(t, h, kind, event.KillSwitchEventType, event.KillSwitchSchemaVersion, p)
	case "margin_no_release":
		p := event.MarginReadingPayload{AccountID: account, AsOf: refusalAt, Currency: "USD", NetLiquidation: 10000, ExcessLiquidity: 9000}
		return reportOf(t, h, kind, event.MarginReadingEventType, event.MarginReadingSchemaVersion, p)
	case "later_bar":
		return boostOpeningBar(t, h, instrument)
	default:
		t.Fatal(kind)
		return event.Envelope{}
	}
}

func checkUnsupportedBoostEffect(t *testing.T, p *boostOpeningProbe, in event.Envelope, kind string) {
	t.Helper()
	g := p.gate.StandingSnapshot()
	out := p.prefix
	switch kind {
	case "unknown_fill":
		if len(out) != 1 || out[0].Type != event.InputRefusedEventType || out[0].SchemaVersion != 1 || out[0].ID != "input-refused:"+in.ID {
			t.Fatal("missing ordinary fill refusal")
		}
		reason, err := event.RefusalMarkReason(in, replay.Stamp(in, out[0], 1))
		if err != nil || reason != p.cause.Error() || p.gate.Filled("tw-unknown") != 0 {
			t.Fatalf("wrong fill refusal: %q, %v", reason, err)
		}
		return
	case "injected_processing_failure":
		wantProcessingFailed(t, in, out, p.cause, "the count is broken")
		if p.gate.PendingSells(p.cfg.Boost.InstrumentID) != 0 {
			t.Fatal("gate did not count retirement")
		}
		return
	case "urgent_release":
		// The broker snapshot fires the sale back to 98% (ADR 0026 point 6).
		if len(out) != 3 || out[0].Type != event.MarginAlarmEventType ||
			out[1].Type != event.OrderPlannedEventType || out[2].Type != event.OrderReleasedEventType ||
			g.BrokerID != in.ID || g.AlarmLevel != event.MarginAlarmUrgent || g.AlarmID != out[0].ID {
			t.Fatalf("want urgent alarm, plan and release, got %d decisions, standing %+v", len(out), g)
		}
		var o event.OrderReleasedPayload
		if err := event.DecodeStrict(out[2].Payload, &o); err != nil {
			t.Fatal(err)
		}
		if o.Validate() != nil || o.ValidateSchema(out[2].SchemaVersion) != nil || !o.Send || o.Mode != event.TradingModePaper || o.Side != event.OrderSideSell || o.Quantity != 22 ||
			o.PlanID != out[1].ID || o.Tag != g.AlarmID || o.AccountID != p.cfg.AccountID || o.InstrumentID != p.cfg.Boost.InstrumentID ||
			!reflect.DeepEqual(p.released[o.ClientOrderID], o) {
			t.Fatalf("wrong paper sale: %+v", o)
		}
		return
	case "account_snapshot":
		if p.snapshot == nil || p.snapshot.NetLiquidation != 10000 {
			t.Error("snapshot not adopted")
		}
	case "engine_state":
		if g.State != event.EngineStateHalted || g.IncidentID != in.ID {
			t.Error("halt not restored")
		}
	case "kill_switch":
		if !g.LastKillSet || g.LastKill != in.ID || g.KillEngaged {
			t.Error("disengaged switch not recorded")
		}
	case "broker_no_release":
		if g.Broker == nil || g.BrokerID != in.ID || g.AlarmLevel != event.MarginAlarmClear {
			t.Error("missing clear broker snapshot")
		}
	case "margin_no_release":
		if !p.gate.HasMarginReading() || g.AlarmLevel != event.MarginAlarmClear {
			t.Error("missing clear margin reading")
		}
	case "later_bar":
		if p.bar == nil || !p.started {
			t.Error("later bar not adopted")
		}
	}
	if len(out) != 0 {
		t.Fatalf("unexpected decisions or marks: %d", len(out))
	}
}
