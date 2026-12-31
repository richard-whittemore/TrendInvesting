package main

import (
	"bytes"
	"reflect"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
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
