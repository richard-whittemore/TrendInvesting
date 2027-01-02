package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// Check the recorded result independently of the handler (ADR 0030 §2).
// Only the comparison books take the owner's holdings and cash.
func checkBoostOpeningFacts(t *testing.T, f startFixture, s event.AccountStatePayload, accepted *string) {
	t.Helper()
	want := f.initialState(event.Envelope{ID: s.InputID, Type: s.InputType, Sequence: 2})
	want.Standing[0].AcceptedApprovalID = accepted
	want.Strategy.Boost = &event.StateBoost{UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
	if accepted != nil {
		a := f.approval
		want.Strategy.Boost.Latched = *a.Boost.Latched
		book := a.StartingBook
		if book == nil {
			t.Fatal("real Boost approval needs a starting book")
		}
		for i := range 2 {
			b := &want.Book[i]
			b.SourceID, b.SourceSequence, b.Cutoff = accepted, new(uint64(2)), &a.ApprovedAt
			b.Currency, b.TotalCashRead, b.TotalCash = &book.Currency, true, &book.TotalCash
			for _, p := range book.Positions {
				b.Positions = append(b.Positions, event.StatePosition{InstrumentID: p.InstrumentID, Quantity: p.Quantity, QuantityScale: 0})
			}
		}
	}
	want.Start = s.Start
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("wrong Boost opening facts: got %+v, want %+v", s, want)
	}
}

func testDryBoostState(t *testing.T) {
	f := firstFixture(t, "boost", "config")
	f.realBoost = true
	f.replayBoostOpening(t, false, "")
}

// The Boost writer replaces no book on a refused first snapshot
// (docs/manual/engine.md, "The book section"). If it is still the latest
// snapshot and remains unpaired at restart, the next approval requires a
// stated book (docs/manual/restart.md, "A previous close whose total cash
// was not recorded").
func TestBoostRefusedFirstSnapshotRestart(t *testing.T) {
	s := newOpeningStream(t, firstFixture(t, "boost", "empty"), false)
	for _, in := range s.inputs {
		s.apply(t, in)
	}
	s.checkOpening(t, "accepted")
	at := s.last().EventTime.Add(time.Hour)
	p := event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
			AccountID: "other", AsOf: at, Currency: "USD", NetLiquidation: 10000, Positions: []event.AccountPosition{}},
		TotalCash: 10000, SettledCash: new(10000.0)}
	in := s.envelope(t, "x:account.snapshot", event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, at,
		fsPayload(t, event.AccountSnapshotCashVersion, p))
	_, err := s.engine.Apply(t.Context(), in)
	requireText(t, err, "this run decides")
	r := readStart(t, s.sink.flushed[len(s.sink.flushed)-1], false, false)
	if len(r.Entries) != 5 || r.Entries[3].Envelope.ID != in.ID {
		t.Fatal("missing the refused snapshot and its state after the approved opening")
	}
	d := r.Entries[4].Envelope
	state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	startCheck(t, err)
	if state.InputID != in.ID || !reflect.DeepEqual(state.Book, []event.StateBook{}) {
		t.Fatalf("refused snapshot must restate no book, got %+v", state.Book)
	}
	end, err := restart.ReadEndState(r.Entries, s.cfg.AccountID, filepath.Base(s.opts.logPath))
	startCheck(t, err)
	if !end.LatestSnapshotMissingCash {
		t.Fatal("restart must require a stated book after the unpaired refused snapshot")
	}
}

func TestBoostOpeningReplay(t *testing.T) {
	for _, kind := range []string{"first_zero_cash", "first_holdings", "fresh_with_book_unlatched", "fresh_with_book_latched", "unarmed"} {
		t.Run(kind, func(t *testing.T) {
			variant := "empty"
			switch kind {
			case "fresh_with_book_unlatched":
				variant = "unlatched"
			case "fresh_with_book_latched":
				variant = "latched"
			}
			f := firstFixture(t, "boost", variant)
			f.realBoost = true
			f.approval.ApprovedAt = f.approval.ApprovedAt.Add(987654321 * time.Nanosecond)
			book := &event.StartingBook{Currency: "USD", Positions: []event.AccountPosition{}}
			if kind != "first_zero_cash" {
				book.TotalCash = 4000.75
				book.Positions = []event.AccountPosition{{InstrumentID: "ABC", Quantity: 2}, {InstrumentID: "SPY", Quantity: 5}}
			}
			f.approval.StartingBook = book
			f.replayBoostOpening(t, kind != "unarmed", "")
		})
	}
}

func TestBoostFirstState(t *testing.T) {
	// A rejected approval stops before listening. Check its committed input
	// and refusal separately from the accepted controls (ADR 0030 §§1–3).
	for _, kind := range []string{"empty", "latched", "attempted", "retired"} {
		t.Run("rejected/"+kind, func(t *testing.T) {
			f := firstFixture(t, "boost", kind)
			f.realBoost = true
			got := f.drive(t, true, true)
			f.reproduce(t, got, true)
		})
	}
	// This control checks only the encoding of the approved retirement.
	// The gate's own count is checked in the targetweight package.
	t.Run("synthetic/retired", func(t *testing.T) {
		f := firstFixture(t, "boost", "retired")
		f.replayBoostOpening(t, true, "")
	})

	t.Run("refused/prefix_replays_config_only", func(t *testing.T) {
		for _, kind := range []string{"latched", "retired", "incident_with_book"} {
			t.Run(kind, func(t *testing.T) {
				variant := kind
				if kind == "incident_with_book" {
					variant = "attempted"
				}
				f := firstFixture(t, "boost", variant)
				f.realBoost = true
				reason := "earlier group"
				if kind == "incident_with_book" {
					f.approval.StartingBook = &event.StartingBook{Currency: "USD", Positions: []event.AccountPosition{}}
					reason = "incident sale"
				}
				f.replayBoostOpening(t, true, reason)
			})
		}
	})
}

// Record through input two, then resume only the flushed bytes into a fresh
// handler with the same approval guard (ADR 0027 §6, ADR 0030 §§1–3).
func (f startFixture) replayBoostOpening(t *testing.T, armed bool, refusal string) {
	t.Helper()
	var source []byte
	for pass := 0; pass < 2; pass++ {
		c := fsOpen(t, f)
		p, w := f.instrument(t, c.comp, true, false)
		if armed {
			startCheck(t, armApproval(w, &f.approval))
		}
		var dest memoryLog
		sink := &startSink{SyncWriter: &dest}
		log, err := journal.CreateLog(sink, logHeader(c.comp))
		startCheck(t, err)
		rec := testRecorder(t, true, w, log)
		engine, err := replay.New(rec)
		startCheck(t, err)
		if pass == 0 {
			_, err = engine.Apply(t.Context(), c.comp.configEnvelope)
			startCheck(t, err)
			if f.opts.approvalPath == "" {
				c.bar(t)
			}
			in := c.last()
			before := bytes.Clone(dest.Bytes())
			out, err := engine.Apply(t.Context(), in)
			if refusal != "" {
				requireText(t, err, refusal, "missing final "+event.AccountStateEventType)
				if _, ok := rec.Committed(in.ID); ok || !rec.Failed() || len(out) != 0 ||
					!bytes.Equal(before, dest.Bytes()) || len(rec.Entries()) != 2 ||
					len(p.builds) != 1 || p.cause != nil || p.builds[0].ApprovalDisposition != "accepted" {
					t.Fatal("approval must reach the handler and remain uncommitted")
				}
			} else {
				startCheck(t, err)
				if rec.Failed() || len(out) != 1 {
					t.Fatal("missing state")
				}
			}
			source = bytes.Clone(sink.flushed[len(sink.flushed)-1])
		} else {
			startCheck(t, resumeRun(t.Context(), engine, rec, readStart(t, source, false, refusal != "")))
			if rec.Failed() || !bytes.Equal(source, dest.Bytes()) {
				t.Fatal("resume did not reproduce the committed bytes")
			}
		}
		if p.armedAtOpening != armed || p.armed != armed {
			t.Fatal("changed approval guard")
		}
		r := readStart(t, dest.Bytes(), false, refusal != "")
		checkStartWrites(t, sink, r)
		if refusal != "" {
			if len(r.Entries) != 1 || r.Entries[0].Envelope.Type != event.TargetWeightConfigurationEventType || pass == 1 && (len(p.applied) != 1 || len(p.builds) != 0) {
				t.Fatal("uncommitted approval survived replay")
			}
			continue
		}
		if f.opts.approvalPath != "" {
			f.checkStart(t, r, p, true, false)
			if !f.realBoost {
				continue
			}
			in := r.Entries[1].Envelope
			a, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
			startCheck(t, err)
			if a.ApprovedAt.Nanosecond() == 0 || a.ApprovedAt.Equal(in.EventTime) ||
				a.PreviousLog != f.approval.PreviousLog || a.PreviousLogFinalHash != f.approval.PreviousLogFinalHash {
				t.Fatal("approval lost its cutoff or prior log identity")
			}
			continue
		}
		if len(r.Entries) != 3 || len(p.builds) != 1 || len(p.applied) != 2 || r.Entries[1].Envelope.Type != event.CompletedBarEventType {
			t.Fatal("want configuration, bar, state")
		}
		d := r.Entries[2].Envelope
		s, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		startCheck(t, err)
		if d.ID != "account-state:2" || s.Start == nil || s.Start.ConfigurationInputID != c.comp.configEnvelope.ID ||
			s.Start.ApprovalDisposition != "dry" || s.Start.AcceptedApprovalID != nil ||
			s.InputID != r.Entries[1].Envelope.ID || s.InputType != event.CompletedBarEventType {
			t.Fatal("wrong dry opening")
		}
		checkBoostOpeningFacts(t, f, s, nil)
	}
}

// An ordinary refusal still needs state. A broker snapshot can even emit
// a release before construction fails. Neither group earns a reply or a
// durable record in the opening-only composition (ADR 0030 §§1–3).
func TestBoostAccountStateBuilderFailureStopsBeforeCommit(t *testing.T) {
	for _, kind := range []string{"unknown_fill", "calendar", "urgent_release"} {
		t.Run(kind, func(t *testing.T) {
			f := firstFixture(t, "boost", "config")
			f.realBoost = true
			c := fsOpen(t, f)
			at := mustAsOf(t, f.opts.asOf)
			var prefix []string
			switch kind {
			case "unknown_fill":
				c.fill(t, event.OrderReleasedPayload{AccountID: f.cfg.AccountID, ClientOrderID: "tw-unknown",
					InstrumentID: "SPY", Side: event.OrderSideBuy, LimitPrice: 10}, kind, 1, at)
				prefix = []string{event.InputRefusedEventType}
			case "calendar":
				c.add(t, kind, event.SessionCalendarEventType, event.SessionCalendarSchemaVersion, at,
					event.SessionCalendarPayload{Source: "fixture", Sessions: []string{at.Format(time.DateOnly)}})
			case "urgent_release":
				c.add(t, kind, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, at, event.BrokerSnapshotPayload{
					AccountID: f.cfg.AccountID, AsOf: at, MarketOpen: true, NetLiquidation: 10000, ExcessLiquidity: 1000,
					Positions: []event.BrokerPosition{{InstrumentID: "SPY", Quantity: 120, Mark: 100, MarkSet: true}}, OpenOrders: []event.BrokerOrder{}, Unreadable: []string{}})
				prefix = []string{event.MarginAlarmEventType, event.OrderPlannedEventType, event.OrderReleasedEventType, event.OrderLifecycleEventType}
			}
			p, w := f.instrument(t, c.comp, true, false)
			var dest memoryLog
			log, err := journal.CreateLog(&dest, logHeader(c.comp))
			startCheck(t, err)
			rec := testRecorder(t, true, w, log)
			engine, err := replay.New(rec)
			startCheck(t, err)
			_, err = engine.Apply(t.Context(), c.comp.configEnvelope)
			startCheck(t, err)
			before := bytes.Clone(dest.Bytes())
			g := &wireGuard{identity: servingIdentity(c.comp)}
			defer g.close()
			decide := newDecider(g, engine, rec, c.comp.strategyVersion, c.comp.configurationHash, nil)
			in := c.last()
			reply, err := decide(t.Context(), in)
			requireText(t, err, "build account state", "missing final "+event.AccountStateEventType)
			if _, ok := rec.Committed(in.ID); ok || !rec.Failed() || !g.isStopped() || !reflect.DeepEqual(reply, event.Envelope{}) ||
				!bytes.Equal(dest.Bytes(), before) || len(p.builds) != 1 || len(p.prefix) != len(prefix) {
				t.Fatalf("expected one failed build and no delivery, got %d builds, %d decisions, %v", len(p.builds), len(p.prefix), err)
			}
			if (p.cause == nil) != (kind == "urgent_release") || p.cause != nil && !errors.Is(err, p.cause) {
				t.Fatalf("handler returned %v, decider returned %v", p.cause, err)
			}
			held := rec.Entries()
			if len(held) != 2+len(prefix) {
				t.Fatal("lost uncommitted evidence")
			}
			compareStartEnvelope(t, held[1].Envelope, in)
			for i, typ := range prefix {
				d := held[i+2].Envelope
				if d.Type != typ {
					t.Fatalf("decision %d: got %s, want %s", i, d.Type, typ)
				}
				compareStartEnvelope(t, d, replay.Stamp(in, p.prefix[i], uint64(i+1)))
				if typ == event.InputRefusedEventType {
					reason, markErr := event.RefusalMarkReason(in, d)
					if markErr != nil || d.SchemaVersion != 1 || reason != p.cause.Error() {
						t.Fatalf("wrong refusal: %q, %v", reason, markErr)
					}
				}
			}
			c.bar(t)
			reply, err = decide(t.Context(), c.last())
			if !errors.Is(err, g.failure()) || !reflect.DeepEqual(reply, event.Envelope{}) || len(p.applied) != 2 ||
				!reflect.DeepEqual(held, rec.Entries()) || !bytes.Equal(dest.Bytes(), before) {
				t.Fatal("stopped engine applied or delivered another input")
			}
		})
	}
}

// Equal state IDs resolve only within their own logs (ADR 0030 §2).
// Start both streams before either approval, then compare each whole
// opening with the same inputs applied in isolation.
func TestBoostStatePerRun(t *testing.T) {
	for _, tc := range []struct{ name, other string }{
		{"two_boost", "boost"},
		{"boost_with_momentum", "momentum"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := firstFixture(t, "boost", "latched")
			a.realBoost = true
			a.approval.StartingBook = &event.StartingBook{Currency: "USD", TotalCash: 4000.75,
				Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 5}}}
			b := firstFixture(t, tc.other, "empty")
			b.realBoost = tc.other == "boost"
			if a.cfg.AccountID == b.cfg.AccountID || event.TargetWeightConfigurationHash(a.cfg) == event.TargetWeightConfigurationHash(b.cfg) {
				t.Fatal("runs must have distinct accounts and configurations")
			}
			runA := beginInterleavedOpening(t, a)
			wantA := runA()
			runB := beginInterleavedOpening(t, b)
			wantB := runB()
			finishA := beginInterleavedOpening(t, a)
			finishB := beginInterleavedOpening(t, b)
			gotA, gotB := finishA(), finishB()
			if !bytes.Equal(gotA, wantA) {
				t.Errorf("interleaving changed the opening log for %s", a.cfg.AccountID)
			}
			if !bytes.Equal(gotB, wantB) {
				t.Errorf("interleaving changed the opening log for %s", b.cfg.AccountID)
			}
		})
	}
}

// Configure a fresh writer and return the step that records its approval
// (ADR 0030 §§1–2). Momentum uses the synthetic opening facts only.
func beginInterleavedOpening(t *testing.T, f startFixture) func() []byte {
	t.Helper()
	c := fsOpen(t, f)
	p, w := f.instrument(t, c.comp, true, false)
	startCheck(t, armApproval(w, &f.approval))
	var dest memoryLog
	log, err := journal.CreateLog(&dest, logHeader(c.comp))
	startCheck(t, err)
	rec := testRecorder(t, true, w, log)
	engine, err := replay.New(rec)
	startCheck(t, err)
	_, err = engine.Apply(t.Context(), c.comp.configEnvelope)
	startCheck(t, err)
	return func() []byte {
		t.Helper()
		_, err := engine.Apply(t.Context(), c.last())
		startCheck(t, err)
		r := readStart(t, dest.Bytes(), false, false)
		f.checkStart(t, r, p, true, false)
		// Decoding into pointers alone cannot distinguish absence from null
		// (docs/account-state-v1.md, ADR 0030 §2).
		var wire struct {
			Strategy map[string]json.RawMessage `json:"strategy"`
			Previous json.RawMessage            `json:"previous_state_id"`
		}
		state := r.Entries[len(r.Entries)-1].Envelope
		startCheck(t, json.Unmarshal(state.Payload, &wire))
		if len(wire.Strategy) != 1 || !bytes.HasPrefix(wire.Strategy[f.cfg.StrategyID], []byte("{")) || string(wire.Previous) != "null" {
			t.Fatalf("wrong strategy keys or predecessor for %s: %s, %s", f.cfg.AccountID, wire.Strategy, wire.Previous)
		}
		return bytes.Clone(dest.Bytes())
	}
}
