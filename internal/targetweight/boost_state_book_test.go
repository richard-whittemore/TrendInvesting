package targetweight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// The book section on a later Boost input (ADR 0030 §2, the daily and gate
// bases; docs/manual/engine.md, "The book section"). The figures are
// synthetic; the holdings are the starting book's (boostApproval).

var bookAt = refusalAt.Add(2 * time.Hour)

// bookSnapshot is a version 4 snapshot id of the starting book's holdings
// with total cash.
func bookSnapshot(t *testing.T, h *Handler, id string, seq uint64, asOf time.Time, cash float64) event.Envelope {
	t.Helper()
	p := event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: h.cfg.AccountID,
		AsOf: asOf, NetLiquidation: 8530, Currency: "USD",
		Positions: []event.AccountPosition{{InstrumentID: "ABC", Quantity: 3}, {InstrumentID: h.cfg.Boost.InstrumentID, Quantity: 22}}},
		SettledCash: new(cash), TotalCash: cash}
	in := reportOf(t, h, id, event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, p)
	in.Sequence, in.Source = seq, h.cfg.Adapter
	return in
}

// editSnapshot re-encodes in after change edits its decoded payload.
func editSnapshot(t *testing.T, in event.Envelope, change func(*event.AccountCashSnapshotPayload)) event.Envelope {
	t.Helper()
	var p event.AccountCashSnapshotPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		t.Fatal(err)
	}
	change(&p)
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	in.Payload, in.PayloadHash = raw, event.HashPayload(raw)
	return in
}

// wantBooks is the daily and gate entries an accepted version 4 snapshot
// states before its reconciliation, built from the input alone.
func wantBooks(t *testing.T, in event.Envelope) []event.StateBook {
	t.Helper()
	var p event.AccountCashSnapshotPayload
	if err := json.Unmarshal(in.Payload, &p); err != nil {
		t.Fatal(err)
	}
	var books []event.StateBook
	for _, basis := range []string{"daily", "gate"} {
		b := event.StateBook{Basis: basis, SourceID: new(in.ID), SourceSequence: new(in.Sequence), Cutoff: new(p.AsOf), Currency: new(p.Currency),
			SnapshotID: new(in.ID), Positions: []event.StatePosition{},
			InterveningCashlessSnapshotIDs: []string{}, FillsThroughBasis: []event.StateFillReference{}, WindowFills: []event.StateFillReference{}}
		for _, q := range p.Positions {
			b.Positions = append(b.Positions, event.StatePosition{InstrumentID: q.InstrumentID, Quantity: q.Quantity, QuantityScale: p.QuantityScale})
		}
		if basis == "gate" {
			b.TotalCashRead, b.TotalCash = true, new(p.TotalCash)
		}
		books = append(books, b)
	}
	return books
}

// commitBook applies in through the recorder and returns the state it committed.
func (r *laterRun) commitBook(t *testing.T, in event.Envelope) (state event.AccountStatePayload, refusal string) {
	t.Helper()
	out, err := r.rec.Apply(t.Context(), in)
	group, ok := r.rec.Committed(in.ID)
	if !ok || r.rec.Failed() || len(out) == 0 {
		t.Fatalf("%s did not commit: %v", in.ID, err)
	}
	last := group.Decisions[len(group.Decisions)-1]
	if last.Type != event.AccountStateEventType {
		t.Fatal("missing final state")
	}
	s, err := event.DecodeAccountState(last.Payload, last.SchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.PendingCash, []event.StatePendingCash{}) {
		t.Fatal("stated pending cash")
	}
	return s, group.Refusal
}

// failBook applies in through the recorder and requires a build error
// naming want: no commit, no delivery and the durable log unchanged.
func (r *laterRun) failBook(t *testing.T, in event.Envelope, want string) {
	t.Helper()
	before := bytes.Clone(r.log.Bytes())
	out, err := r.rec.Apply(t.Context(), in)
	if err == nil || !strings.Contains(err.Error(), "build account state") || !strings.Contains(err.Error(), want) {
		t.Fatalf("want a build error naming %q, got %v", want, err)
	}
	if _, ok := r.rec.Committed(in.ID); ok || !r.rec.Failed() || len(out) != 0 || !bytes.Equal(before, r.log.Bytes()) {
		t.Fatal("build error committed, delivered or left the recorder usable")
	}
}

// swapHandler gives the bound handler another input in place of each
// named one, while the writer and recorder keep the original: a
// deliberately wrong composition (ADR 0030 §§1–2).
type swapHandler struct {
	*boostOpeningProbe
	swap map[string]event.Envelope
	fail error // reported for a swapped input after the handler applied it
}

func (s *swapHandler) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	if other, ok := s.swap[in.ID]; ok {
		out, err := s.boostOpeningProbe.Apply(ctx, other)
		if s.fail != nil {
			err = s.fail
		}
		return out, err
	}
	return s.boostOpeningProbe.Apply(ctx, in)
}

type bookMemory struct {
	Seen             map[string]string
	LatestSnapshotID string
	BasisID          string
	Reading          *boostReading
}

func (b *boostBook) memory() bookMemory {
	m := bookMemory{Seen: b.seen, LatestSnapshotID: b.latestSnapshotID, Reading: b.reading}
	if b.basis != nil {
		m.BasisID = b.basis.in.ID
	}
	return m
}

func startBook(t *testing.T, startingBook bool) (laterStart, *laterRun) {
	t.Helper()
	fixture := laterStart{mode: event.TradingModeDryRun}
	if startingBook {
		fixture.mode = event.TradingModePaper
	}
	return fixture, fixture.start(t, nil)
}

func TestBoostBookState(t *testing.T) {
	const disagrees = "gate book disagrees with the accepted snapshot"
	t.Run("unpaired", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cash float64
			id   string
		}{{"first", 8530, "s1:account.snapshot"}, {"no_suffix", 8530, "plain"}, {"zero_cash", 0, "s1:account.snapshot"}, {"fractional_cent", 8530.004, "s1:account.snapshot"}} {
			t.Run(tc.name, func(t *testing.T) {
				_, r := startBook(t, true)
				in := bookSnapshot(t, r.Handler, tc.id, 3, bookAt, tc.cash)
				s, refusal := r.commitBook(t, in)
				if refusal != "" || !reflect.DeepEqual(s.Book, wantBooks(t, in)) {
					t.Fatalf("books %+v, want %+v (%s)", s.Book, wantBooks(t, in), refusal)
				}
				// The gate entry states the input's dollar figure, never its cents (ADR 0019).
				if got := *s.Book[1].TotalCash; got != tc.cash || s.Book[1].SettledCash != nil || s.Book[0].TotalCash != nil || s.Book[0].TotalCashRead {
					t.Fatalf("cash %v, settled %v, daily %v", got, s.Book[1].SettledCash, s.Book[0].TotalCash)
				}
				if m := r.book.memory(); m.LatestSnapshotID != in.ID || m.BasisID != in.ID || m.Reading != nil {
					t.Fatalf("memory %+v", m)
				}
			})
		}
		t.Run("superseding", func(t *testing.T) {
			_, r := startBook(t, true)
			r.commitBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530))
			in := bookSnapshot(t, r.Handler, "s2:account.snapshot", 4, bookAt.Add(time.Hour), 8531)
			if s, _ := r.commitBook(t, in); !reflect.DeepEqual(s.Book, wantBooks(t, in)) {
				t.Fatalf("books %+v", s.Book)
			}
		})
		t.Run("gate_fault", func(t *testing.T) {
			// IBKR's unset marker is finite, so the snapshot is accepted
			// with a book whose cash is no cent count (docs/manual/ibkr-adapter.md, "The book basis").
			_, r := startBook(t, true)
			r.failBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, math.MaxFloat64), "unreadable gate cash")
		})
		for _, tc := range []struct {
			name   string
			change func(*event.Envelope, *event.AccountCashSnapshotPayload)
		}{
			{"anchor", func(in *event.Envelope, _ *event.AccountCashSnapshotPayload) { in.ID = "other:account.snapshot" }},
			{"cutoff", func(_ *event.Envelope, p *event.AccountCashSnapshotPayload) { p.AsOf = p.AsOf.Add(time.Second) }},
			{"currency", func(_ *event.Envelope, p *event.AccountCashSnapshotPayload) { p.Currency = "CAD" }},
			{"holdings", func(_ *event.Envelope, p *event.AccountCashSnapshotPayload) { p.Positions[0].Quantity++ }},
			{"cents", func(_ *event.Envelope, p *event.AccountCashSnapshotPayload) {
				p.TotalCash, p.SettledCash = 8530.01, new(8530.01)
			}},
		} {
			name := "gate_disagrees/" + tc.name
			if tc.name == "cents" {
				name = "cents_disagree"
			}
			t.Run(name, func(t *testing.T) {
				_, r := startBook(t, true)
				in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
				id := in.ID
				handled := editSnapshot(t, in, func(q *event.AccountCashSnapshotPayload) {
					e := in
					tc.change(&e, q)
					id = e.ID
				})
				handled.ID = id
				r.writer.inner = &swapHandler{boostOpeningProbe: r.boostOpeningProbe, swap: map[string]event.Envelope{in.ID: handled}}
				r.failBook(t, in, disagrees)
			})
		}
		// Each wrong composition below fails closed rather than stating a
		// book the gate did not adopt (ADR 0030 §§1–2).
		t.Run("composition", func(t *testing.T) {
			for _, tc := range []struct{ name, want string }{
				{"undecodable_writer_input", "cannot unmarshal"},
				{"no_gate_book", "holds no book"},
				{"writer_cash_unreadable", "unreadable gate cash"},
				{"refused_moved_gate", "moved the Boost gate's book"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					_, r := startBook(t, true)
					in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
					sw := &swapHandler{boostOpeningProbe: r.boostOpeningProbe, swap: map[string]event.Envelope{in.ID: in}}
					switch tc.name {
					case "undecodable_writer_input":
						in = rawSnapshot(t, in, `"currency":"USD"`, `"currency":1`)
					case "no_gate_book":
						sw.swap[in.ID] = laterInput(t, r.Handler, "cash_movement")
					case "writer_cash_unreadable":
						in = editSnapshot(t, in, func(p *event.AccountCashSnapshotPayload) {
							p.TotalCash, p.SettledCash = math.MaxFloat64, new(math.MaxFloat64)
						})
					case "refused_moved_gate":
						sw.fail = errors.New("a refusal after the gate adopted the snapshot")
					}
					r.writer.inner = sw
					r.failBook(t, in, tc.want)
				})
			}
		})
		t.Run("same_cent_residual", func(t *testing.T) {
			// Documented residual (ADR 0019, cents; docs/manual/engine.md, "The
			// book section"): a wrong decorator in our own composition that
			// hands the bound handler 8530.001 while the writer keeps 8530.004
			// passes every check here, because the gate keeps only the
			// 853000 cents both round to. The writer-slot identity check
			// (the writer's handler must be the handler its builder is bound
			// to) closes it; this pins today's behaviour until then.
			_, r := startBook(t, true)
			in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530.004)
			handled := editSnapshot(t, in, func(p *event.AccountCashSnapshotPayload) { p.TotalCash, p.SettledCash = 8530.001, new(8530.001) })
			r.writer.inner = &swapHandler{boostOpeningProbe: r.boostOpeningProbe, swap: map[string]event.Envelope{in.ID: handled}}
			if s, _ := r.commitBook(t, in); *s.Book[1].TotalCash != 8530.004 {
				t.Fatalf("published %v", *s.Book[1].TotalCash)
			}
		})
	})
	t.Run("unsupported", func(t *testing.T) {
		basis := "cannot state the Boost cumulative basis for snapshot "
		t.Run("v3_after_starting_book", func(t *testing.T) {
			_, r := startBook(t, true)
			in := reportOf(t, r.Handler, "s1:account.snapshot", event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion,
				event.AccountPositionsSnapshotPayload{AccountID: r.cfg.AccountID, AsOf: bookAt, Currency: "USD", NetLiquidation: 8530,
					Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 22}}})
			in.Sequence, in.Source = 3, r.cfg.Adapter
			r.failBook(t, in, basis+in.ID)
		})
		t.Run("dry_v4", func(t *testing.T) {
			_, r := startBook(t, false)
			in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
			r.failBook(t, in, basis+in.ID)
		})
	})
	t.Run("reconciliation", testBookReconciliation)
	t.Run("boundary", testBookBoundary)
	t.Run("refused_snapshot", testBookRefused)
	t.Run("holdings", testBookHoldings)
	t.Run("ambiguous", testBookAmbiguous)
	t.Run("resume", testBookResume)
	t.Run("evidence", testBookEvidence)
	t.Run("refused_after_starting_cash", testBookRefusedAfterStartingCash)
}

func bookReconciliation(t *testing.T, h *Handler, id string, seq uint64, cash float64) event.Envelope {
	t.Helper()
	in := reportOf(t, h, id, event.ReconciliationEventType, event.ReconciliationSchemaVersion,
		event.ReconciliationPayload{AccountID: h.cfg.AccountID, AsOf: laterDepositAt.Add(time.Hour),
			Trigger: event.ReconciliationTriggerMorning, ReconciliationID: "morning", Currency: "USD", TotalCash: cash,
			Positions:  []event.AccountPosition{{InstrumentID: "ABC", Quantity: 3}, {InstrumentID: h.cfg.Boost.InstrumentID, Quantity: 22}},
			Unreadable: []string{}})
	in.Sequence, in.Source = seq, h.cfg.Adapter
	return in
}

// bookResult takes the handler's own unstamped decision. The recorder
// cannot commit a reconciliation
// in this build (ADR 0030 §2, the daily basis).
func bookResult(t *testing.T, r *laterRun, in event.Envelope, class string) (StateResult, event.ReconciliationResultPayload) {
	t.Helper()
	out, err := r.Handler.Apply(t.Context(), in)
	if err != nil || len(out) != 1 || out[0].Type != event.ReconciliationResultEventType {
		t.Fatalf("want one gate result, got %+v, %v", out, err)
	}
	result, err := decodeAt[event.ReconciliationResultPayload](out[0])
	g, ok := r.gate.BookSnapshot()
	if err != nil || !ok || result.AnchorID != g.AnchorID || result.InputID != in.ID || result.Classification != class ||
		result.CashCompared != g.CashSet || g.CashSet && result.Currency != g.Currency || !g.CashSet && result.Currency != "" {
		t.Fatalf("want %s against %+v, got %+v, %v", class, g, result, err)
	}
	return StateResult{Input: in, Decisions: out}, result
}

// writeBookResult checks construction alone, after the gate has acted.
// A refusal publishes neither book nor pending cash (ADR 0030 §§1–2).
func writeBookResult(t *testing.T, r *laterRun, res StateResult, want string) []event.StateBook {
	t.Helper()
	books, _ := checkBookResult(t, r, res, want)
	return books
}

// checkBookResult also returns the build error for checking its cause.
func checkBookResult(t *testing.T, r *laterRun, res StateResult, want string) ([]event.StateBook, error) {
	t.Helper()
	before, ok := r.gate.BookSnapshot()
	var p event.AccountStatePayload
	err := r.book.write(res, boostStateFrame{}, &p)
	if after, held := r.gate.BookSnapshot(); !ok || !held || !reflect.DeepEqual(before, after) {
		t.Fatalf("writer changed gate book from %+v to %+v", before, after)
	}
	if len(p.PendingCash) != 0 || err != nil && len(p.Book) != 0 {
		t.Fatalf("partial replacements: %+v / %+v", p.Book, p.PendingCash)
	}
	if want == "" && err != nil || want != "" && (err == nil || err.Error() != want) {
		t.Fatalf("want %q, got %v", want, err)
	}
	return p.Book, err
}

func testBookBoundary(t *testing.T) {
	const id = "s1:account.reconciliation"
	const until = " until slice 1b-6b"
	startV4 := func(t *testing.T) *laterRun {
		t.Helper()
		_, r := startBook(t, true)
		r.commitBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, laterDepositAt.Add(-time.Hour), 8530))
		return r
	}
	for _, class := range []string{event.ReconciliationMatched, event.ReconciliationExplained} {
		t.Run("qualifying_"+class, func(t *testing.T) {
			r := startV4(t)
			seq, cash := uint64(4), 8530.0
			if class == event.ReconciliationExplained {
				r.applyLater(t, "cash_movement", seq)
				seq, cash = seq+1, cash+1000
			}
			res, result := bookResult(t, r, bookReconciliation(t, r.Handler, id, seq, cash), class)
			if class == event.ReconciliationExplained {
				t.Run("explained_single_transfer", func(t *testing.T) {
					var explanations []string
					for _, c := range result.Components {
						explanations = append(explanations, c.Explanations...)
					}
					if !reflect.DeepEqual(explanations, []string{"ibkr-flex:T1"}) {
						t.Fatalf("transfer explanations %v", explanations)
					}
					writeBookResult(t, r, res, "cannot state the Boost cumulative basis for reconciliation "+id+until)
				})
				return
			}
			writeBookResult(t, r, res, "cannot state the Boost cumulative basis for reconciliation "+id+until)
		})
	}
	t.Run("pending_function_level", func(t *testing.T) {
		r := startV4(t)
		// Test-only gate fixture. Flex status cannot pass the Boost writer
		// yet (ADR 0019, amended 2026-10-21, pending cash reads).
		h := r.Handler
		if err := h.gate.ObserveFlexStatus(event.FlexStatusPayload{AccountID: h.cfg.AccountID, State: event.FlexStateRunning, CheckedAt: laterDepositAt}); err != nil {
			t.Fatal(err)
		}
		res, _ := bookResult(t, r, bookReconciliation(t, h, id, 4, 9530), event.ReconciliationPendingCashRead)
		writeBookResult(t, r, res, "cannot state Boost pending cash for reconciliation "+id+until)
	})
	t.Run("settlement_function_level", func(t *testing.T) {
		for _, kind := range []string{"only", "with_own", "reserved_marker"} {
			t.Run(kind, func(t *testing.T) {
				r := startV4(t)
				inputID := id
				if kind == "reserved_marker" {
					inputID += ":pending-cash:earlier"
				}
				res, _ := bookResult(t, r, bookReconciliation(t, r.Handler, inputID, 4, 8530), event.ReconciliationMatched)
				settlement := res.Decisions[0]
				settlement.ID += ":pending-cash:earlier"
				switch kind {
				case "only":
					res.Decisions = []event.Envelope{settlement}
				case "with_own":
					res.Decisions = append(res.Decisions, settlement)
				}
				writeBookResult(t, r, res, "reconciliation "+inputID+" carries a settlement, unexpected in this slice")
			})
		}
	})
	for _, name := range []string{"no_own_result", "duplicate_own", "undecodable", "wrong_input", "unverifiable", "unexplained", "observe_first"} {
		t.Run(name, func(t *testing.T) {
			r := startV4(t)
			res, result := bookResult(t, r, bookReconciliation(t, r.Handler, id, 4, 8530), event.ReconciliationMatched)
			want := "reconciliation " + id + " has no single own result this slice can state"
			switch name {
			case "no_own_result":
				res.Decisions = nil
			case "duplicate_own":
				res.Decisions = append(res.Decisions, res.Decisions[0])
			case "undecodable":
				res.Decisions[0].Payload = []byte(`"not a result"`)
				want = "reconciliation " + id + " has an unreadable own result"
			case "observe_first":
				r.book.cash = nil
				want = "cannot read Boost reconciliation cash in this build"
			case "wrong_input":
				result.InputID = "another"
				want = "reconciliation " + id + ": it names input another, not its group's " + id
			case "unverifiable":
				result.Classification, result.Action = event.ReconciliationUnverifiable, event.ReconciliationActionHalt
				result.Unverifiable = []string{"unreadable positions"}
			case "unexplained":
				result.Classification, result.Action = event.ReconciliationUnexplained, event.ReconciliationActionDegrade
				result.ScopeCashComponents = []string{event.ReconciliationComponentCash}
				for i, c := range result.Components {
					if c.Component == event.ReconciliationComponentCash {
						result.Components[i].Explained = false
						result.Components[i].Observed++
						result.Components[i].Residual = 1
					}
				}
			}
			// Inject a schema-valid contradiction without moving the gate
			// or adding an engine.state decision (ADR 0030 §2).
			if result.InputID != id || result.Classification != event.ReconciliationMatched {
				if result.InputID == id {
					want = "reconciliation " + id + " is " + name + ", unexpected with Normal standing"
				}
				d := res.Decisions[0]
				var err error
				res.Decisions[0], err = r.stamp(d.ID, d.Type, d.SchemaVersion, d.EventTime, res.Input, result)
				if err != nil {
					t.Fatal(err)
				}
			}
			writeBookResult(t, r, res, want)
		})
	}
	t.Run("non_qualifying_commits_daily", func(t *testing.T) {
		_, r := startBook(t, true)
		h := r.Handler
		cashless(t, r, "old:account.snapshot", 3, bookAt)
		s := cashless(t, r, "s1:account.snapshot", 4, laterDepositAt)
		res, result := bookResult(t, r, bookReconciliation(t, h, id, 5, 8530.5), event.ReconciliationMatched)
		if result.CashCompared || result.Currency != "" {
			t.Fatalf("v3 result compared cash: %+v", result)
		}
		t.Run("pair_completion_daily_only", func(t *testing.T) {
			want := wantBooks(t, s)[0]
			want.ReconciliationInputID, want.TotalCashRead, want.TotalCash = new(id), true, new(8530.5)
			if got := writeBookResult(t, r, res, ""); !reflect.DeepEqual(got, []event.StateBook{want}) {
				t.Fatalf("want only the complete daily pair, got %+v", got)
			}
		})
		t.Run("superseded_mate_no_replacement", func(t *testing.T) {
			// The superseded mate is current by as_of. It cannot restate
			// even the already complete daily pair (ADR 0030 §2).
			late, _ := bookResult(t, r, bookReconciliation(t, h, "old:account.reconciliation", 6, 9999), event.ReconciliationMatched)
			if got := writeBookResult(t, r, late, ""); len(got) != 0 {
				t.Fatalf("superseded mate restated %+v", got)
			}
		})
	})
	// A late mate of an older accepted snapshot cannot complete its pair
	// while the latest snapshot is refused. The writer cannot state that
	// snapshot's daily basis, whichever mate arrives first (ADR 0030 §2).
	t.Run("late_mate_after_refused", func(t *testing.T) {
		_, r := startBook(t, true)
		cashless(t, r, "s1:account.snapshot", 3, laterDepositAt)
		x := bookSnapshot(t, r.Handler, "s2:account.snapshot", 4, laterDepositAt.Add(30*time.Minute), 9000)
		writeBookResult(t, r, StateResult{Input: x, Err: errors.New("refused")}, "")
		res, _ := bookResult(t, r, bookReconciliation(t, r.Handler, id, 5, 8530.5), event.ReconciliationMatched)
		writeBookResult(t, r, res, "reconciliation "+id+" pairs snapshot s1:account.snapshot, but the latest snapshot s2:account.snapshot is refused")
	})
	for _, order := range []string{"pair_first", "refusal_first"} {
		t.Run("unavailable_pair/"+order, func(t *testing.T) {
			_, r := startBook(t, true)
			cashless(t, r, "s1:account.snapshot", 3, bookAt)
			in := cashInput(t, r.Handler, "null", `"USD"`, "[]")
			refuse := func(seq uint64, want string) {
				t.Helper()
				x, _ := refusedSnapshot(t, r.Handler, "account", seq)
				_, err := r.Handler.Apply(t.Context(), x)
				if err == nil {
					t.Fatal("handler accepted a foreign snapshot")
				}
				writeBookResult(t, r, StateResult{Input: x, Err: err}, want)
			}
			if order == "refusal_first" {
				refuse(4, "")
				in.Sequence = 5
			}
			res, _ := bookResult(t, r, in, event.ReconciliationMatched)
			if order == "refusal_first" {
				writeBookResult(t, r, res, "reconciliation "+id+" pairs snapshot s1:account.snapshot, but the latest snapshot x:account.snapshot is refused")
				return
			}
			got := writeBookResult(t, r, res, "")
			if len(got) != 1 || got[0].ReconciliationInputID == nil || *got[0].ReconciliationInputID != id || got[0].TotalCashRead || got[0].TotalCash != nil {
				t.Fatalf("want a completed pair with unavailable cash, got %+v", got)
			}
			refuse(5, "the latest snapshot x:account.snapshot is refused, but the stated daily pair is complete")
		})
	}
	// Even a readable mate for the refused snapshot cannot make it an
	// accepted basis. The writer still stops on the older snapshot's
	// late mate in either order (ADR 0030 §2).
	for name, mateFirst := range map[string]bool{"refused_mate_before": true, "refused_mate_after": false} {
		t.Run("late_mate_after_"+name, func(t *testing.T) {
			_, r := startBook(t, true)
			cashless(t, r, "s1:account.snapshot", 3, laterDepositAt)
			unchanged := func(res StateResult) {
				t.Helper()
				if got := writeBookResult(t, r, res, ""); !reflect.DeepEqual(got, []event.StateBook{}) {
					t.Errorf("%s restated books: %+v", res.Input.ID, got)
				}
				if m := r.book.memory(); m.BasisID != "s1:account.snapshot" || m.Reading != nil {
					t.Fatalf("%s changed the unpaired accepted basis: %+v", res.Input.ID, m)
				}
			}
			mate := func(seq uint64) {
				m, _ := bookResult(t, r, bookReconciliation(t, r.Handler, "s2:account.reconciliation", seq, 9000), event.ReconciliationMatched)
				unchanged(m)
			}
			if mateFirst {
				mate(4)
			}
			x := bookSnapshot(t, r.Handler, "s2:account.snapshot", 5, laterDepositAt.Add(30*time.Minute), 9000)
			unchanged(StateResult{Input: x, Err: errors.New("refused")})
			if !mateFirst {
				mate(6)
			}
			res, _ := bookResult(t, r, bookReconciliation(t, r.Handler, id, 7, 8530.5), event.ReconciliationMatched)
			writeBookResult(t, r, res, "reconciliation "+id+" pairs snapshot s1:account.snapshot, but the latest snapshot s2:account.snapshot is refused")
		})
	}
	// Without cash the refusal is conservative: an explained result may
	// depend on fills, or other explanations, whose window the daily pair
	// cannot state yet (ADR 0030 §2, "For both comparisons take fills
	// committed after the basis").
	t.Run("explained_cashless", func(t *testing.T) {
		_, r := startBook(t, true)
		cashless(t, r, "s1:account.snapshot", 3, laterDepositAt)
		res, result := bookResult(t, r, bookReconciliation(t, r.Handler, id, 4, 8530.5), event.ReconciliationMatched)
		result.Classification = event.ReconciliationExplained
		result.Components[0].Explanations = []string{"fill-1"}
		d := res.Decisions[0]
		var err error
		if res.Decisions[0], err = r.stamp(d.ID, d.Type, d.SchemaVersion, d.EventTime, res.Input, result); err != nil {
			t.Fatal(err)
		}
		writeBookResult(t, r, res, "cannot state the Boost daily basis for reconciliation "+id+": its fill window is not built")
	})
	t.Run("stale_mate_composition", func(t *testing.T) {
		r := startV4(t)
		s := bookSnapshot(t, r.Handler, "s2:account.snapshot", 4, laterDepositAt.Add(2*time.Hour), 8530)
		r.commitBook(t, s)
		// Here the superseded mate also predates the new book. Standing
		// stops the group before the book writer (ADR 0019, stale readings).
		r.failBook(t, bookReconciliation(t, r.Handler, id, 5, 8530), "cannot state a Boost incident")
		if g, ok := r.gate.BookSnapshot(); !ok || g.AnchorID != s.ID || r.gate.StandingSnapshot().State != event.EngineStateHalted {
			t.Fatal("stale reading did not halt with the latest gate book intact")
		}
	})
	t.Run("dry_starting_book_commits", func(t *testing.T) {
		h, w, opening := newBoostOpening(t, event.TradingModeDryRun)
		w.AwaitApproval()
		a := boostApproval(h, "first_holdings")
		in := boostApprovalInput(t, h, a)
		rec, _, out, err := recordBoost(t, h, w, opening, in)
		if err != nil {
			t.Fatal(err)
		}
		checkOpeningBooks(t, checkBoostStart(t, h, in, out, "accepted"), &a)
		s := bookSnapshot(t, h, "s1:account.snapshot", 3, bookAt, 8530)
		state, refusal := (&laterRun{rec: rec}).commitBook(t, s)
		if refusal != "" || !reflect.DeepEqual(state.Book, wantBooks(t, s)) {
			t.Fatalf("dry books %+v, refusal %q", state.Book, refusal)
		}
	})
}

// rawSnapshot replaces old with replacement in in's payload bytes.
func rawSnapshot(t *testing.T, in event.Envelope, old, replacement string) event.Envelope {
	t.Helper()
	if !bytes.Contains(in.Payload, []byte(old)) {
		t.Fatalf("payload %s holds no %s", in.Payload, old)
	}
	in.Payload = bytes.Replace(in.Payload, []byte(old), []byte(replacement), 1)
	in.PayloadHash = event.HashPayload(in.Payload)
	return in
}

// An accepted snapshot whose evidence the writer cannot state exactly
// stops the recorder before commit (ADR 0030 §§1–2, ADR 0015 and
// docs/manual/engine.md, "The book section").
func testBookEvidence(t *testing.T) {
	testSnapshotTokens(t)
	for _, tc := range []struct {
		name, want string
		edit       func(*testing.T, event.Envelope) event.Envelope
	}{
		{"cash_underflow", "total cash", func(t *testing.T, in event.Envelope) event.Envelope {
			return rawSnapshot(t, in, `"total_cash":8530`, `"total_cash":1e-400`)
		}},
		{"cash_subnormal", "total cash", func(t *testing.T, in event.Envelope) event.Envelope {
			return rawSnapshot(t, in, `"total_cash":8530`, `"total_cash":5e-324`)
		}},
		{"cash_lossy", "total cash", func(t *testing.T, in event.Envelope) event.Envelope {
			return rawSnapshot(t, in, `"total_cash":8530`, `"total_cash":1234567890123456.785`)
		}},
		{"cash_alias", "total cash", func(t *testing.T, in event.Envelope) event.Envelope {
			return rawSnapshot(t, in, `"total_cash":8530`, `"Total_Cash":1e-400`)
		}},
		{"cutoff_fraction", "as_of", func(t *testing.T, in event.Envelope) event.Envelope {
			at := bookAt.UTC().Format(time.RFC3339)
			return rawSnapshot(t, in, `"as_of":"`+at+`"`, `"as_of":"`+strings.TrimSuffix(at, "Z")+`.0000000001Z"`)
		}},
		{"cutoff_comma_fraction", "as_of", func(t *testing.T, in event.Envelope) event.Envelope {
			at := bookAt.UTC().Format(time.RFC3339)
			return rawSnapshot(t, in, `"as_of":"`+at+`"`, `"as_of":"`+strings.TrimSuffix(at, "Z")+`,0000000001Z"`)
		}},
		{"cutoff_alias", "as_of", func(t *testing.T, in event.Envelope) event.Envelope {
			return rawSnapshot(t, in, `"as_of":`, `"As_Of":`)
		}},
		{"positions_missing", "positions", func(t *testing.T, in event.Envelope) event.Envelope {
			return editRaw(t, in, func(m map[string]json.RawMessage) { delete(m, "positions") })
		}},
		{"positions_null", "positions", func(t *testing.T, in event.Envelope) event.Envelope {
			return editRaw(t, in, func(m map[string]json.RawMessage) { m["positions"] = json.RawMessage("null") })
		}},
		{"lone_surrogate", "surrogate", func(t *testing.T, in event.Envelope) event.Envelope {
			return rawSnapshot(t, in, `"instrument_id":"ABC"`, `"instrument_id":"AB\ud800"`)
		}},
		{"invalid_utf8", "UTF-8", func(t *testing.T, in event.Envelope) event.Envelope {
			return rawSnapshot(t, in, `"instrument_id":"ABC"`, "\"instrument_id\":\"AB\xff\"")
		}},
		{"foreign_source", "source", func(t *testing.T, in event.Envelope) event.Envelope {
			in.Source = "marketdata"
			return in
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			r.failBook(t, tc.edit(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)), tc.want)
		})
	}
	t.Run("explicit_empty_positions", func(t *testing.T) {
		_, r := startBook(t, true)
		in := editSnapshot(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530), func(p *event.AccountCashSnapshotPayload) {
			p.Positions = []event.AccountPosition{}
		})
		if s, _ := r.commitBook(t, in); !reflect.DeepEqual(s.Book, wantBooks(t, in)) {
			t.Fatalf("books %+v", s.Book)
		}
	})
}

// editRaw re-encodes in after change edits its payload's members.
func editRaw(t *testing.T, in event.Envelope, change func(map[string]json.RawMessage)) event.Envelope {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(in.Payload, &m); err != nil {
		t.Fatal(err)
	}
	change(m)
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	in.Payload, in.PayloadHash = raw, event.HashPayload(raw)
	return in
}

// A refused first snapshot after the owner's starting book commits with
// the starting bases unchanged: the refusal restates nothing, the input
// itself records it, and a resumed run reproduces the same bytes and
// memory (ADR 0030 §2; docs/manual/restart.md, "Resuming after a crash").
func testBookRefusedAfterStartingCash(t *testing.T) {
	fixture, live := startBook(t, true)
	x, _ := refusedSnapshot(t, live.Handler, "account", 3)
	if s, _ := live.commitBook(t, x); !reflect.DeepEqual(s.Book, []event.StateBook{}) {
		t.Fatalf("books %+v", s.Book)
	}
	committed := bytes.Clone(live.log.Bytes())
	resumed := fixture.start(t, committed)
	if m := resumed.book.memory(); m.LatestSnapshotID != x.ID || m.BasisID != "" {
		t.Fatalf("resumed memory %+v", m)
	}
	for _, r := range []*laterRun{live, resumed} {
		mark := laterInput(t, r.Handler, "mark")
		mark.Sequence = 4
		if s, _ := r.commitBook(t, mark); !reflect.DeepEqual(s.Book, []event.StateBook{}) {
			t.Fatalf("a mark restated a book: %+v", s.Book)
		}
	}
	if !bytes.Equal(live.log.Bytes(), resumed.log.Bytes()) {
		t.Fatal("the resumed run committed different bytes")
	}
}

// refusedSnapshot is a snapshot the handler refuses for fault, timed after
// prior's cutoff.
func refusedSnapshot(t *testing.T, h *Handler, fault string, seq uint64) (in event.Envelope, reason string) {
	t.Helper()
	in = bookSnapshot(t, h, "x:account.snapshot", seq, bookAt.Add(time.Hour), 9000)
	switch fault {
	case "account":
		return editSnapshot(t, in, func(p *event.AccountCashSnapshotPayload) { p.AccountID = "other" }), "this run decides"
	case "version":
		in.SchemaVersion = event.AccountSnapshotFractionalPositionsVersion
		return in, "is not one of the versions"
	case "invalid":
		return editSnapshot(t, in, func(p *event.AccountCashSnapshotPayload) { p.NetLiquidation = 0 }), "net liquidation"
	case "undecodable":
		in.Payload = bytes.Replace(in.Payload, []byte(`"positions":[`), []byte(`"positions":"x","p":[`), 1)
		in.PayloadHash = event.HashPayload(in.Payload)
		return in, "cannot unmarshal"
	case "not_later":
		return editSnapshot(t, in, func(p *event.AccountCashSnapshotPayload) { p.AsOf = bookAt }), "does not follow the last"
	case "cash_switch":
		var p event.AccountCashSnapshotPayload
		if err := json.Unmarshal(in.Payload, &p); err != nil {
			t.Fatal(err)
		}
		out := reportOf(t, h, in.ID, event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, p.AccountPositionsSnapshotPayload)
		out.Sequence, out.Source = seq, h.cfg.Adapter
		return out, "gains or loses its cash only with a fresh run"
	}
	t.Fatal(fault)
	return in, ""
}

// A refused snapshot commits no book: only the latest snapshot moves
// (ADR 0030 §2; docs/manual/restart.md, "Resuming after a crash").
func testBookRefused(t *testing.T) {
	for _, opening := range []string{"dry", "starting_book"} {
		for _, prior := range []string{"first", "after_unpaired"} {
			if prior == "after_unpaired" && opening == "dry" {
				continue
			}
			faults := []string{"account", "version", "invalid", "undecodable"}
			if prior == "after_unpaired" {
				faults = append(faults, "not_later", "cash_switch")
			}
			for _, fault := range faults {
				t.Run(opening+"/"+prior+"/"+fault, func(t *testing.T) {
					_, r := startBook(t, opening == "starting_book")
					seq := uint64(3)
					var basis event.Envelope
					if prior == "after_unpaired" {
						basis = bookSnapshot(t, r.Handler, "s1:account.snapshot", seq, bookAt, 8530)
						r.commitBook(t, basis)
						seq++
					}
					gateBefore, hadGate := r.gate.BookSnapshot()
					snapshotBefore := r.snapshot
					x, reason := refusedSnapshot(t, r.Handler, fault, seq)
					s, refusal := r.commitBook(t, x)
					if !strings.Contains(refusal, reason) || !reflect.DeepEqual(s.Book, []event.StateBook{}) || !reflect.DeepEqual(s.Standing, []event.StateStanding{}) {
						t.Fatalf("refusal %q, books %+v, standing %+v", refusal, s.Book, s.Standing)
					}
					if gate, ok := r.gate.BookSnapshot(); ok != hadGate || !reflect.DeepEqual(gate, gateBefore) || r.snapshot != snapshotBefore {
						t.Fatal("a refused snapshot moved the gate's book or the handler's snapshot")
					}
					if m := r.book.memory(); m.LatestSnapshotID != x.ID || m.BasisID != basis.ID || m.Seen[x.ID] != event.AccountSnapshotEventType {
						t.Fatalf("memory %+v", m)
					}
					mark := laterInput(t, r.Handler, "mark")
					mark.Sequence = seq + 1
					if s, _ := r.commitBook(t, mark); !reflect.DeepEqual(s.Book, []event.StateBook{}) {
						t.Fatal("a mark restated a book")
					}
					if opening != "starting_book" {
						return
					}
					// The next accepted snapshot is stated from its own input.
					next := bookSnapshot(t, r.Handler, "s3:account.snapshot", seq+2, bookAt.Add(2*time.Hour), 8540)
					if s, _ := r.commitBook(t, next); !reflect.DeepEqual(s.Book, wantBooks(t, next)) {
						t.Fatalf("successor books %+v", s.Book)
					}
				})
			}
		}
	}
	t.Run("starting_book/wrong_type_mate_after_refused", func(t *testing.T) {
		_, r := startBook(t, true)
		r.commitBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530))
		x, _ := refusedSnapshot(t, r.Handler, "account", 4)
		r.commitBook(t, x)
		r.failBook(t, wrongTypeMate(t, r.Handler, 5), "pairs with")
	})
	t.Run("starting_book/wrong_type_mate_before_refused", func(t *testing.T) {
		_, r := startBook(t, true)
		r.commitBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530))
		r.commitBook(t, wrongTypeMate(t, r.Handler, 4))
		before, ok := r.gate.BookSnapshot()
		if !ok || before.AnchorID != "s1:account.snapshot" {
			t.Fatalf("expected the first snapshot in the gate, got %+v", before)
		}
		x, reason := refusedSnapshot(t, r.Handler, "account", 5)
		r.failBook(t, x, "pairs with")
		if r.cause == nil || !strings.Contains(r.cause.Error(), reason) {
			t.Fatalf("want handler refusal containing %q, got %v", reason, r.cause)
		}
		if after, ok := r.gate.BookSnapshot(); !ok || !reflect.DeepEqual(after, before) {
			t.Fatalf("refused snapshot changed the gate's book from %+v to %+v", before, after)
		}
	})
}

// wrongTypeMate is a cash movement under the refused snapshot's paired
// reconciliation ID (docs/manual/restart.md, "Resuming after a crash").
func wrongTypeMate(t *testing.T, h *Handler, seq uint64) event.Envelope {
	t.Helper()
	in := laterInput(t, h, "cash_movement")
	in.ID, in.Sequence = "x:"+event.ReconciliationEventType, seq
	return in
}

// A holdings change that moves the standing stops before any writer
// (ADR 0019, amended 2026-10-21; ADR 0030 §§1, 3).
func testBookHoldings(t *testing.T) {
	for _, tc := range []struct {
		name, class, action, state, reason string
		first, second                      int64
	}{
		{"unexplained", event.ReconciliationUnexplained, event.ReconciliationActionDegrade, event.EngineStateDegraded, event.EngineStateReasonReconciliationUnexplained, 22, 23},
		{"overflow_halts", event.ReconciliationUnverifiable, event.ReconciliationActionHalt, event.EngineStateHalted, event.EngineStateReasonReconciliationUnverifiable, math.MaxInt64, -math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, r := startBook(t, true)
			holdings := func(n int64) func(*event.AccountCashSnapshotPayload) {
				return func(p *event.AccountCashSnapshotPayload) {
					p.Positions = []event.AccountPosition{{InstrumentID: r.cfg.Boost.InstrumentID, Quantity: n}}
				}
			}
			s1 := editSnapshot(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530), holdings(tc.first))
			r.commitBook(t, s1)
			s2 := editSnapshot(t, bookSnapshot(t, r.Handler, "s2:account.snapshot", 4, bookAt.Add(time.Hour), 8530), holdings(tc.second))
			r.failBook(t, s2, "cannot state a Boost incident")
			if gate, ok := r.gate.BookSnapshot(); !ok || gate.AnchorID != s2.ID {
				t.Fatalf("gate anchor %q", gate.AnchorID)
			}
			if len(r.prefix) != 2 || r.prefix[0].Type != event.ReconciliationResultEventType || r.prefix[1].Type != event.EngineStateEventType {
				t.Fatalf("prefix %+v", r.prefix)
			}
			entries := r.rec.Entries()
			tail := entries[len(entries)-3:]
			var result event.ReconciliationResultPayload
			var state event.EngineStatePayload
			if tail[0].Envelope.ID != s2.ID || json.Unmarshal(tail[1].Envelope.Payload, &result) != nil || json.Unmarshal(tail[2].Envelope.Payload, &state) != nil ||
				result.Classification != tc.class || result.Action != tc.action || result.InputID != s2.ID || tail[1].Envelope.CausationID != s2.ID ||
				state.State != tc.state || state.Reason != tc.reason || result.CashCompared {
				t.Fatalf("stamped prefix %+v / %+v", result, state)
			}
			for _, e := range tail {
				if e.Envelope.Type == event.AccountStateEventType {
					t.Fatal("stated the incident")
				}
			}
			resumed := fixture.start(t, r.log.Bytes())
			if gate, _ := resumed.gate.BookSnapshot(); gate.AnchorID != s1.ID || resumed.book.memory().BasisID != s1.ID {
				t.Fatal("resume did not reproduce the first snapshot's state")
			}
		})
	}
	t.Run("suppressed_duplicate", func(t *testing.T) {
		t.Skip("needs a prior classified reconciliation, which the reconciliation boundary supplies (ADR 0030 §2)")
	})
}

func testBookAmbiguous(t *testing.T) {
	t.Run("resume_valid", func(t *testing.T) {
		fixture, r := startBook(t, true)
		in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
		bad := in
		bad.Payload = append([]byte(`{"x":1,"X":2,`), in.Payload[1:]...)
		bad.PayloadHash = event.HashPayload(bad.Payload)
		r.failBook(t, bad, "stated more than once")
		resumed := fixture.start(t, r.log.Bytes())
		if s, _ := resumed.commitBook(t, in); !reflect.DeepEqual(s.Book, wantBooks(t, in)) {
			t.Fatalf("books %+v", s.Book)
		}
	})
	// An ambiguous reconciliation is an existing control, refused before
	// any writer (ADR 0030 §2).
	t.Run("reconciliation_control", func(t *testing.T) {
		_, r := startBook(t, true)
		in := reportOf(t, r.Handler, "s1:"+event.ReconciliationEventType, event.ReconciliationEventType, event.ReconciliationSchemaVersion,
			event.ReconciliationPayload{AccountID: r.cfg.AccountID, AsOf: bookAt, Trigger: event.ReconciliationTriggerMorning, ReconciliationID: "morning",
				Positions: []event.AccountPosition{}, Unreadable: []string{}, Currency: "USD", TotalCash: 8530})
		in.Sequence = 3
		in.Payload = append([]byte(`{"x":1,"X":2,`), in.Payload[1:]...)
		in.PayloadHash = event.HashPayload(in.Payload)
		// The handler refuses it in Apply, a stopping refusal that bypasses
		// the builder, so the book memory never sees it (ADR 0030 §2).
		_, err := r.rec.Apply(t.Context(), in)
		if err == nil || !strings.Contains(err.Error(), "stated more than once") || strings.Contains(err.Error(), "build account state") {
			t.Fatalf("want the handler's ambiguity refusal, got %v", err)
		}
		if _, ok := r.book.memory().Seen[in.ID]; ok {
			t.Fatal("the builder observed a refused reconciliation")
		}
	})
	// encoding/json matches a key to a tag exactly or by ASCII case and
	// keeps underscores, so AccountID is an unknown key beside account_id
	// and is ignored in either order (docs/manual/engine.md, "The book section").
	for _, order := range []string{"before", "after"} {
		t.Run("accountid_control/"+order, func(t *testing.T) {
			_, r := startBook(t, true)
			in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
			if order == "before" {
				in.Payload = append([]byte(`{"AccountID":"other",`), in.Payload[1:]...)
			} else {
				in.Payload = append(in.Payload[:len(in.Payload)-1], []byte(`,"AccountID":"other"}`)...)
			}
			in.PayloadHash = event.HashPayload(in.Payload)
			if err := event.RefuseAmbiguousPayload(in.Type, in.Payload); err != nil {
				t.Fatal(err)
			}
			s, refusal := r.commitBook(t, in)
			if refusal != "" || r.snapshot.AccountID != r.cfg.AccountID || !reflect.DeepEqual(s.Book, wantBooks(t, in)) {
				t.Fatalf("account_id lost: %q, %+v", refusal, s.Book)
			}
		})
	}
}

// A restart rebuilds the run-local memory from the committed log alone
// (ADR 0030 §4).
func testBookResume(t *testing.T) {
	t.Run("reconciliation_after_resume", func(t *testing.T) {
		const id = "s1:account.reconciliation"
		fixture, live := startBook(t, true)
		s := bookSnapshot(t, live.Handler, "s1:account.snapshot", 3, bookAt, 8530)
		live.commitBook(t, s)
		resumed := fixture.start(t, live.log.Bytes())
		in := bookReconciliation(t, live.Handler, id, 4, 8530)
		for _, run := range []*laterRun{live, resumed} {
			n := len(run.rec.Entries())
			run.failBook(t, in, "cannot state the Boost cumulative basis for reconciliation "+id+" until slice 1b-6b")
			tail := run.rec.Entries()[n:]
			if len(tail) != 2 || tail[0].Envelope.ID != id || tail[1].Envelope.Type != event.ReconciliationResultEventType || tail[1].Envelope.CausationID != id {
				t.Fatalf("wrong stamped prefix: %+v", tail)
			}
			if m := run.book.memory(); m.BasisID != s.ID || m.Reading == nil || *m.Reading != (boostReading{read: true, cash: 8530, currency: "USD"}) || *m.Reading != run.book.readings[id] {
				t.Fatalf("missing comparison reading: %+v", m)
			}
		}
		if !reflect.DeepEqual(live.book.memory(), resumed.book.memory()) || !reflect.DeepEqual(live.rec.Entries(), resumed.rec.Entries()) {
			t.Fatal("resume changed pairing evidence or stamped prefix")
		}
	})
	for _, path := range []string{"after_unpaired", "after_refused", "wrong_type_mate_after_refused"} {
		t.Run(path, func(t *testing.T) {
			fixture, live := startBook(t, true)
			live.commitBook(t, bookSnapshot(t, live.Handler, "s1:account.snapshot", 3, bookAt, 8530))
			seq, latest := uint64(4), "s1:account.snapshot"
			if path != "after_unpaired" {
				x, _ := refusedSnapshot(t, live.Handler, "account", seq)
				live.commitBook(t, x)
				seq, latest = seq+1, x.ID
			}
			resumed := fixture.start(t, live.log.Bytes())
			want := bookMemory{LatestSnapshotID: latest, BasisID: "s1:account.snapshot", Seen: map[string]string{
				"config": event.TargetWeightConfigurationEventType, "approval": event.OperatorRunApprovedEventType, "s1:account.snapshot": event.AccountSnapshotEventType}}
			if latest != "s1:account.snapshot" {
				want.Seen[latest] = event.AccountSnapshotEventType
			}
			for _, run := range []*laterRun{live, resumed} {
				if got := run.book.memory(); !reflect.DeepEqual(got, want) {
					t.Fatalf("memory %+v, want %+v", got, want)
				}
			}
			for _, run := range []*laterRun{live, resumed} {
				if path == "wrong_type_mate_after_refused" {
					run.failBook(t, wrongTypeMate(t, run.Handler, seq), "pairs with")
					continue
				}
				run.commitBook(t, bookSnapshot(t, run.Handler, "s3:account.snapshot", seq, bookAt.Add(2*time.Hour), 8540))
			}
			if path != "wrong_type_mate_after_refused" && !bytes.Equal(live.log.Bytes(), resumed.log.Bytes()) {
				t.Fatal("restart changed the successor's bytes")
			}
		})
	}
}

// Pairing through the bound memory, one production transition per input:
// the handler applies each snapshot, then observe records it once. The
// reconciliation's cash is stub evidence, validated and keyed by its exact
// input ID; the production cash policy belongs to the reconciliation
// boundary (ADR 0030 §2, the daily basis).
func TestBoostBookPairing(t *testing.T) {
	t.Run("real_policy", testRealBookPairing)
	type step struct {
		in    event.Envelope
		recon bool
	}
	at := func(n int) time.Time { return bookAt.Add(time.Duration(n) * time.Hour) }
	for _, name := range []string{"v3_daily_gate", "newer_replaces_complete", "refused_after_complete", "interleaved"} {
		for _, order := range []string{"snapshot_first", "reconciliation_first"} {
			t.Run(name+"/"+order, func(t *testing.T) {
				_, r := startBook(t, true)
				h := r.Handler
				evidence := map[string]float64{}
				r.book.cash = func(in event.Envelope, _ event.ReconciliationPayload) (boostReading, error) {
					cash, ok := evidence[in.ID]
					if !ok || in.Type != event.ReconciliationEventType {
						t.Fatalf("unexpected cash evidence %s %s", in.Type, in.ID)
					}
					return boostReading{read: true, cash: cash, currency: "USD"}, nil
				}
				reading := func(id string, cash float64) step {
					evidence[id] = cash
					return step{in: bookReconciliation(t, h, id, 0, cash), recon: true}
				}
				snapshot := func(id string, n int, cash float64) step {
					return step{in: bookSnapshot(t, h, id, 0, at(n), cash)}
				}
				sa, ra := snapshot("a:account.snapshot", 0, 8530), reading("a:"+event.ReconciliationEventType, 8530.5)
				pair := []step{sa, ra}
				if order == "reconciliation_first" {
					pair = []step{ra, sa}
				}
				var steps []step
				switch name {
				case "v3_daily_gate":
					var p event.AccountCashSnapshotPayload
					if err := json.Unmarshal(sa.in.Payload, &p); err != nil {
						t.Fatal(err)
					}
					v3 := reportOf(t, h, sa.in.ID, event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, p.AccountPositionsSnapshotPayload)
					v3.Source = h.cfg.Adapter
					steps = []step{{in: v3}}
				case "newer_replaces_complete":
					steps = append(append(steps, pair...), snapshot("b:account.snapshot", 1, 8600))
				case "refused_after_complete":
					x, _ := refusedSnapshot(t, h, "account", 0)
					steps = append(append(steps, pair...), step{in: x})
				case "interleaved":
					rb := reading("b:"+event.ReconciliationEventType, 9999)
					steps = []step{ra, rb, sa}
					if order == "snapshot_first" {
						steps = []step{rb, sa, ra}
					}
				}
				for i, s := range steps {
					s.in.Sequence = uint64(i + 3)
					res := StateResult{Opening: r.rec.Entries()[0].Envelope, Input: s.in}
					if !s.recon {
						_, res.Err = h.Apply(t.Context(), s.in)
					}
					if err := r.book.observe(res); err != nil {
						t.Fatal(err)
					}
					steps[i] = s
				}
				daily := boostDailyBook(r.book.basis, r.book.reading)
				gate, err := boostGateBook(h, r.book.basis)
				if err != nil {
					t.Fatal(err)
				}
				// Expected identities come from the inputs, not the helpers.
				basis, paired := sa.in, ra.in.ID
				switch name {
				case "v3_daily_gate":
					basis, paired = steps[0].in, ""
				case "newer_replaces_complete":
					basis, paired = steps[2].in, ""
				}
				var p event.AccountPositionsSnapshotPayload
				if err := json.Unmarshal(basis.Payload, &p); err != nil {
					t.Fatal(err)
				}
				var seqOf uint64
				for _, s := range steps {
					if s.in.ID == basis.ID {
						seqOf = s.in.Sequence
					}
				}
				for _, b := range []event.StateBook{daily, gate} {
					if *b.SourceID != basis.ID || *b.SnapshotID != basis.ID || *b.SourceSequence != seqOf || !b.Cutoff.Equal(p.AsOf) {
						t.Fatalf("%s identity %v/%v/%v/%v, want %s", b.Basis, *b.SourceID, *b.SnapshotID, *b.SourceSequence, *b.Cutoff, basis.ID)
					}
				}
				if gate.ReconciliationInputID != nil || gate.TotalCashRead != (name != "v3_daily_gate") {
					t.Fatalf("gate %+v", gate)
				}
				if paired == "" {
					if daily.ReconciliationInputID != nil || daily.TotalCashRead || daily.TotalCash != nil {
						t.Fatalf("daily carried a reading over: %+v", daily)
					}
				} else if daily.ReconciliationInputID == nil || *daily.ReconciliationInputID != paired || !daily.TotalCashRead || *daily.TotalCash != 8530.5 {
					t.Fatalf("daily lost its pair: %+v", daily)
				}
				if name == "refused_after_complete" && r.book.latestSnapshotID != steps[2].in.ID {
					t.Fatalf("latest %q", r.book.latestSnapshotID)
				}
				if name == "refused_after_complete" {
					// The older pair cannot stand for the latest refused
					// snapshot's daily basis (ADR 0030 §2).
					res := StateResult{Opening: r.rec.Entries()[0].Envelope, Input: steps[2].in, Err: errors.New("refused")}
					want := "the latest snapshot " + res.Input.ID + " is refused, but the stated daily pair is complete"
					if err := r.book.write(res, boostStateFrame{}, &event.AccountStatePayload{}); err == nil || err.Error() != want {
						t.Fatalf("write after a completed pair = %v", err)
					}
				}
			})
		}
	}
	t.Run("default_policy", func(t *testing.T) {
		_, r := startBook(t, true)
		if r.book.cash == nil {
			t.Fatal("no default reconciliation cash policy")
		}
	})
	t.Run("unexpected_evidence", func(t *testing.T) {
		_, r := startBook(t, true)
		r.book.cash = func(in event.Envelope, _ event.ReconciliationPayload) (boostReading, error) {
			return boostReading{}, errors.New("unexpected cash evidence " + in.ID)
		}
		in := bookReconciliation(t, r.Handler, "a:"+event.ReconciliationEventType, 3, 8530)
		if err := r.book.observe(StateResult{Input: in}); err == nil || !strings.Contains(err.Error(), "unexpected cash evidence") {
			t.Fatalf("accepted unexpected evidence: %v", err)
		}
	})
	t.Run("pair_of", func(t *testing.T) {
		if id, ok := boostPairOf("a:account.snapshot"); !ok || id != "a:account.reconciliation" {
			t.Fatal(id)
		}
		if _, ok := boostPairOf("plain"); ok {
			t.Fatal("paired a suffix-less ID")
		}
	})
}

const bookMate = "s1:account.reconciliation"
const qualifyingRefusal = "cannot state the Boost cumulative basis for reconciliation " + bookMate + " until slice 1b-6b"

// cashInput keeps the original number token, including signed zero. Empty
// arguments omit the corresponding member (ADR 0019, unavailable balances).
func cashInput(t *testing.T, h *Handler, token, currency, list string) event.Envelope {
	t.Helper()
	in := bookReconciliation(t, h, bookMate, 4, 8530)
	return editRaw(t, in, func(m map[string]json.RawMessage) {
		for key, value := range map[string]string{"currency": currency, "total_cash": token, "unreadable": list} {
			if value == "" {
				delete(m, key)
			} else {
				m[key] = json.RawMessage(value)
			}
		}
	})
}

// The raw shapes follow adapter/ibkr/book_basis.py, _cash. Missing or
// null cash can erase the currency in the decoded view (ADR 0019).
func TestBoostComparisonCash(t *testing.T) {
	t.Run("raw", testRawComparison)
	testCashTokens(t)
	const usd = `"USD"`
	const listed = `["total-cash"]`
	for _, tc := range []struct {
		name, token, currency, list string
		want                        *float64
	}{
		{"readable", "8530", usd, "[]", new(8530.0)},
		{"zero", "0", usd, "[]", new(0.0)},
		{"min_normal", "2.2250738585072014e-308", usd, "[]", new(0x1p-1022)},
		{"fractional_cent", "8530.004", usd, "[]", new(8530.004)},
		{"missing_usd", "", usd, "[]", nil},
		{"null_usd", "null", usd, "[]", nil},
		{"listed_empty_currency/absent", "", `""`, listed, nil},
		{"listed_empty_currency/zero", "0", `""`, listed, nil},
		{"listed_empty_currency/null", "null", `""`, listed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			r.commitBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530))
			in := cashInput(t, r.Handler, tc.token, tc.currency, tc.list)
			if err := r.book.observe(StateResult{Input: in}); err != nil {
				t.Fatal(err)
			}
			if got := r.book.readings[in.ID].currency; got != strings.Trim(tc.currency, "\"") {
				t.Fatalf("remembered currency %q", got)
			}
			got := boostDailyBook(r.book.basis, r.book.reading)
			if got.ReconciliationInputID == nil || *got.ReconciliationInputID != in.ID || got.TotalCashRead != (tc.want != nil) || !reflect.DeepEqual(got.TotalCash, tc.want) {
				t.Fatalf("daily pair %+v, want cash %v", got, tc.want)
			}
		})
	}
	for _, tc := range []struct{ name, token, currency, list, alias, want string }{
		{"alias_total_cash", "8530", usd, "[]", "total_cash", "ambiguous total_cash"},
		{"alias_currency", "8530", usd, "[]", "currency", "ambiguous currency"},
		{"alias_unreadable", "8530", usd, "[]", "unreadable", "invalid unreadable list"},
		{"missing_eur", "", `"EUR"`, "[]", "", "currency 'EUR'"},
		{"missing_no_currency", "", "", "[]", "", "missing currency"},
		{"missing_null_currency", "", "null", "[]", "", "currency not text"},
		{"null_empty_currency", "null", `""`, "[]", "", "empty currency"},
		{"null_currency_alias", "null", usd, "[]", "currency", "ambiguous currency"},
		{"listed_usd_function_level", "0", usd, listed, "", "listed unreadable with a value"},
		{"listed_nonzero", "1", `""`, listed, "", "listed unreadable with a value"},
		{"foreign_source", "8530", usd, "[]", "", "names source"},
		{"non_usd", "8530", `"EUR"`, "[]", "", "currency 'EUR'"},
		{"rewritten_text", "8530", `"\ud800"`, "[]", "", "surrogate"},
		{"invalid_list", "8530", usd, `[null]`, "", "invalid unreadable list"},
	} {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			in := cashInput(t, r.Handler, tc.token, tc.currency, tc.list)
			if tc.alias != "" {
				alias := map[string]string{"total_cash": "Total_Cash", "currency": "Currency", "unreadable": "Unreadable"}[tc.alias]
				in = rawSnapshot(t, in, `"`+tc.alias+`":`, `"`+alias+`":`)
			}
			if tc.name == "foreign_source" {
				in.Source = "other"
			}
			refuseReading(t, r, in, tc.want)
		})
	}
}

func refuseReading(t *testing.T, r *laterRun, in event.Envelope, want string) {
	t.Helper()
	err := r.book.observe(StateResult{Input: in})
	if _, ok := r.book.readings[in.ID]; ok || err == nil || !strings.Contains(err.Error(), in.ID) || !strings.Contains(err.Error(), want) {
		t.Fatalf("want refusal naming %s and %q, got %v, readings %+v", in.ID, want, err, r.book.readings)
	}
}

func testBookReconciliation(t *testing.T) {
	t.Run("composed_stamped_causation", func(t *testing.T) {
		_, r := startBook(t, true)
		r.commitBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530))
		r.failBook(t, bookReconciliation(t, r.Handler, bookMate, 4, 8530), qualifyingRefusal)
		entries := r.rec.Entries()
		last := entries[len(entries)-1].Envelope
		if last.Type != event.ReconciliationResultEventType || last.CausationID != bookMate {
			t.Fatalf("stamped result %+v", last)
		}
	})
	t.Run("token", testMatchedTokens)
	t.Run("currency/eur_snapshot_unpaired_commits", func(t *testing.T) {
		_, r := startBook(t, true)
		s := rawSnapshot(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530), `"USD"`, `"EUR"`)
		if p, refusal := r.commitBook(t, s); refusal != "" || !reflect.DeepEqual(p.Book, wantBooks(t, s)) {
			t.Fatalf("books %+v, refusal %s", p.Book, refusal)
		}
	})
	for _, tc := range []struct {
		name, token, want string
		cash              float64
	}{
		{"allowlisted_reaches_writer", "8530", qualifyingRefusal, 8530},
		{"alias_refused", "8530", "ambiguous total_cash", 8530},
		{"eur_gate_refused", "8530", "currency 'EUR'", 8530},
		{"qualifying_refused", "8530.004", qualifyingRefusal, 8530.004},
		{"zero_on_zero_cash_refused_at_k14", "0", qualifyingRefusal, 0},
		{"min_normal_on_zero_cash", "2.2250738585072014e-308", qualifyingRefusal, 0},
		{"unavailable_halts", "null", "cannot state a Boost incident", 8530},
	} {
		t.Run("last/"+tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			s := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, tc.cash)
			in := cashInput(t, r.Handler, tc.token, `"USD"`, "[]")
			switch tc.name {
			case "alias_refused":
				in = rawSnapshot(t, in, `"total_cash":`, `"Total_Cash":`)
			case "eur_gate_refused":
				s = rawSnapshot(t, s, `"USD"`, `"EUR"`)
				in = rawSnapshot(t, in, `"USD"`, `"EUR"`)
			}
			r.commitBook(t, s)
			r.failBook(t, in, tc.want)
			if tc.name == "unavailable_halts" && r.gate.StandingSnapshot().State != event.EngineStateHalted {
				t.Fatal("missing cash did not halt")
			}
		})
	}
}

// cashless applies and observes an accepted version 3 snapshot.
// Function-level construction only. The recorder cannot commit a v3
// snapshot or a reconciliation yet (ADR 0030 §2).
func cashless(t *testing.T, r *laterRun, id string, seq uint64, at time.Time) event.Envelope {
	t.Helper()
	h := r.Handler
	s := reportOf(t, h, id, event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion,
		event.AccountPositionsSnapshotPayload{AccountID: h.cfg.AccountID, AsOf: at, NetLiquidation: 8530, Currency: "USD",
			Positions: []event.AccountPosition{{InstrumentID: "ABC", Quantity: 3}, {InstrumentID: h.cfg.Boost.InstrumentID, Quantity: 22}}})
	s.Sequence, s.Source = seq, h.cfg.Adapter
	if _, err := h.Apply(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if err := r.book.observe(StateResult{Input: s}); err != nil {
		t.Fatal(err)
	}
	return s
}

// Complete a pair at either input, before any daily replacement. Only
// the final ID suffix links the inputs (ADR 0030 §2).
func testRealBookPairing(t *testing.T) {
	const mismatch = "reconciliation " + bookMate + " states cash in USD; its snapshot s1:account.snapshot states EUR"
	for _, tc := range []struct {
		name, token, currency, list, want string
		first                             bool
	}{
		{"usd_then_eur_snapshot", "8530", `"USD"`, "[]", mismatch, true},
		{"usd_then_usd_snapshot", "8530", `"USD"`, "[]", "", true},
		{"eur_snapshot_then_usd", "8530", `"USD"`, "[]", mismatch, false},
		{"missing_usd_then_eur", "", `"USD"`, "[]", mismatch, true},
		{"listed_then_eur", "0", `""`, `["total-cash"]`, "", true},
	} {
		t.Run("currency/"+tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			s := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
			if tc.name != "usd_then_usd_snapshot" {
				s = rawSnapshot(t, s, `"USD"`, `"EUR"`)
			}
			in := cashInput(t, r.Handler, tc.token, tc.currency, tc.list)
			if tc.first {
				in.Sequence, s.Sequence = 3, 4
				if err := r.book.observe(StateResult{Input: in}); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Handler.Apply(t.Context(), s); err != nil {
					t.Fatal(err)
				}
				got := writeBookResult(t, r, StateResult{Input: s}, tc.want)
				if tc.want == "" {
					want := wantBooks(t, s)
					want[0].ReconciliationInputID = new(in.ID)
					if tc.list == "[]" {
						want[0].TotalCashRead, want[0].TotalCash = true, new(8530.0)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("books %+v, want %+v", got, want)
					}
				}
			} else {
				r.commitBook(t, s)
				writeBookResult(t, r, StateResult{Input: in}, tc.want)
			}
			if tc.want != "" && r.book.reading != nil {
				t.Fatal("retained mismatched pair")
			}
		})
	}
	t.Run("interleaved/own_reading_first", func(t *testing.T) {
		_, r := startBook(t, true)
		own := bookReconciliation(t, r.Handler, bookMate, 3, 8530.5)
		other := bookReconciliation(t, r.Handler, "s2:account.reconciliation", 4, 9999)
		for _, in := range []event.Envelope{own, other} {
			if err := r.book.observe(StateResult{Input: in}); err != nil {
				t.Fatal(err)
			}
		}
		s := bookSnapshot(t, r.Handler, "s1:account.snapshot", 5, bookAt, 8530)
		if _, err := r.Handler.Apply(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		want := wantBooks(t, s)
		want[0].ReconciliationInputID, want[0].TotalCashRead, want[0].TotalCash = new(own.ID), true, new(8530.5)
		if got := writeBookResult(t, r, StateResult{Input: s}, ""); !reflect.DeepEqual(got, want) {
			t.Fatalf("want daily from %s at 8530.5 and the snapshot gate, got %+v", own.ID, got)
		}
	})
	for _, order := range []string{"snapshot_first", "reconciliation_first"} {
		first := order == "reconciliation_first"
		for _, name := range []string{"close_stamped", "interleaved", "refused_mate", "wrong_type"} {
			t.Run(name+"/"+order, func(t *testing.T) {
				_, r := startBook(t, true)
				s := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
				in := bookReconciliation(t, r.Handler, bookMate, 4, 8530.5)
				if name == "interleaved" {
					other := bookReconciliation(t, r.Handler, "s2:account.reconciliation", 3, 9999)
					if err := r.book.observe(StateResult{Input: other}); err != nil {
						t.Fatal(err)
					}
					s.Sequence, in.Sequence = 4, 5
				}
				if name == "wrong_type" {
					in = laterInput(t, r.Handler, "cash_movement")
					in.ID, in.Sequence = bookMate, 4
				}
				if name == "refused_mate" {
					s = editSnapshot(t, s, func(p *event.AccountCashSnapshotPayload) { p.AccountID = "other" })
				}
				steps := []event.Envelope{s, in}
				if first {
					steps = []event.Envelope{in, s}
				}
				for i, e := range steps {
					e.Sequence = s.Sequence + uint64(i)
					res := StateResult{Input: e}
					if e.ID == s.ID {
						_, res.Err = r.Handler.Apply(t.Context(), e)
						if (res.Err != nil) != (name == "refused_mate") {
							t.Fatal(res.Err)
						}
					}
					err := r.book.observe(res)
					if name == "wrong_type" && i == 1 {
						if err == nil || !strings.Contains(err.Error(), "pairs with") {
							t.Fatalf("wrong type: %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if name == "refused_mate" {
					if r.book.basis != nil || r.book.reading != nil {
						t.Fatal("paired a refused snapshot")
					}
					return
				}
				got := boostDailyBook(r.book.basis, r.book.reading)
				if got.ReconciliationInputID == nil || *got.ReconciliationInputID != bookMate || !got.TotalCashRead || *got.TotalCash != 8530.5 || !got.Cutoff.Equal(bookAt) {
					t.Fatalf("daily %+v", got)
				}
			})
		}
	}
	// A late mate necessarily arrives after the newer snapshot. Its
	// cutoff determines whether the gate halts (ADR 0019, stale readings).
	for _, name := range []string{"late_mate_stale", "late_mate_not_stale"} {
		// Complete the newer pair in either order, then deliver the old mate.
		for _, order := range []string{"snapshot_first", "reconciliation_first"} {
			t.Run(name+"/"+order, func(t *testing.T) {
				_, r := startBook(t, true)
				cashless(t, r, "s1:account.snapshot", 3, bookAt)
				at := laterDepositAt
				if name == "late_mate_stale" {
					at = at.Add(2 * time.Hour)
				}
				current := bookReconciliation(t, r.Handler, "s2:account.reconciliation", 5, 9999)
				if order == "snapshot_first" {
					cashless(t, r, "s2:account.snapshot", 4, at)
				} else {
					current.Sequence = 4
				}
				if err := r.book.observe(StateResult{Input: current}); err != nil {
					t.Fatal(err)
				}
				if order == "reconciliation_first" {
					cashless(t, r, "s2:account.snapshot", 5, at)
				}
				late := bookReconciliation(t, r.Handler, bookMate, 6, 8530.5)
				if name == "late_mate_stale" {
					if _, err := r.Handler.Apply(t.Context(), late); err != nil || r.gate.StandingSnapshot().State != event.EngineStateHalted {
						t.Fatalf("stale mate did not halt: %v", err)
					}
				} else {
					res, _ := bookResult(t, r, late, event.ReconciliationMatched)
					if got := writeBookResult(t, r, res, ""); len(got) != 0 || r.book.readings[bookMate].cash != 8530.5 {
						t.Fatalf("late replacement %+v", got)
					}
				}
				if r.book.reading == nil || r.book.reading.cash != 9999 {
					t.Fatalf("lost current reading: %+v", r.book.reading)
				}
			})
		}
	}
}

// The writer must check the original numbers before decoding them. Even
// zero must fit the adapter's Decimal range (adapter/marketdata/engine_log.py,
// exact_loads). A refused reading must not become a basis (ADR 0030 §2).
func TestBoostBookNumberBounds(t *testing.T) {
	const outside = "0e1000000000000000000"
	const exponent = "adapter can read exactly"
	const length = "exceeds 64 bytes"
	atLimit := "1." + strings.Repeat("0", 62)
	for _, tc := range []struct{ name, member, token, want string }{
		{"total_65", "total_cash", atLimit + "0", length},
		{"total_64", "total_cash", atLimit, ""},
		{"net_exp", "net_liquidation", outside, exponent},
		{"net_65", "net_liquidation", atLimit + "0", length},
		{"settled_exp", "settled_cash", outside, exponent},
		{"settled_65", "settled_cash", atLimit + "0", length},
		{"settled_case", "Settled_Cash", "0.00E-1999999999999999996", exponent},
		{"settled_limit", "settled_cash", "0.0e1000000000000000000", ""},
		// The adapter's exact_loads refuses a float that is not the
		// decimal stated, so the other cash figures must read back too.
		{"net_lossy", "net_liquidation", "8530.0000000000000001", "does not read back"},
		{"net_case_lossy", "Net_Liquidation", "8530.0000000000000001", "does not read back"},
		{"settled_underflow", "settled_cash", "1e-400", "does not read back"},
	} {
		t.Run("snapshot/"+tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
			in = editRaw(t, in, func(m map[string]json.RawMessage) {
				delete(m, strings.ToLower(tc.member))
				m[tc.member] = json.RawMessage(tc.token)
			})
			err := r.book.observe(StateResult{Input: in})
			if tc.want == "" {
				if err != nil || r.book.basis == nil {
					t.Fatalf("valid %s: %v", tc.member, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || r.book.basis != nil {
				t.Fatalf("want %s refusal naming %q, got %v", tc.member, tc.want, err)
			}
		})
	}
	// Quantity and scale are integers in both inputs. The versioned
	// decoder already refuses every exponent on them (ADR 0015).
	for _, kind := range []string{"snapshot", "reconciliation"} {
		for _, field := range []string{"quantity_scale", "quantity"} {
			t.Run(kind+"/"+field, func(t *testing.T) {
				_, r := startBook(t, true)
				in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
				if kind == "reconciliation" {
					in = bookReconciliation(t, r.Handler, bookMate, 3, 8530)
				}
				if field == "quantity" {
					in = rawSnapshot(t, in, `"quantity":3`, `"quantity":`+outside)
				} else {
					in = editRaw(t, in, func(m map[string]json.RawMessage) { m[field] = json.RawMessage(outside) })
				}
				err := r.book.observe(StateResult{Input: in})
				var bad *json.UnmarshalTypeError
				if !errors.As(err, &bad) || !strings.HasSuffix(bad.Field, field) || r.book.basis != nil || len(r.book.readings) != 0 {
					t.Fatalf("want %s decoding refusal, got %v", field, err)
				}
			})
		}
	}
	// Even a refused snapshot must meet the writer's stricter cash
	// rule (ADR 0030 §2), including for values exact_loads can read.
	t.Run("snapshot/refused", func(t *testing.T) {
		for _, tc := range []struct{ member, token, want string }{
			{"net_liquidation", outside, exponent},
			{"settled_cash", "1e-400", "does not read back"},
			{"total_cash", "8530.0000000000000001", "does not read back"},
			{"settled_cash", "5e-324", "is unreadable"},
			{"total_cash", `"8530"`, "not a number"},
			{"net_liquidation", "false", "not a number"},
		} {
			_, r := startBook(t, true)
			in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
			in = editRaw(t, in, func(m map[string]json.RawMessage) { m[tc.member] = json.RawMessage(tc.token) })
			err := r.book.observe(StateResult{Input: in, Err: errors.New("refused")})
			if err == nil || !strings.Contains(err.Error(), strings.ReplaceAll(tc.member, "_", " ")) || !strings.Contains(err.Error(), tc.want) || r.book.basis != nil {
				t.Fatalf("refused %s: want refusal naming %q, got %v", tc.member, tc.want, err)
			}
		}
	})
	// The log keeps the raw refusal. Check even numbers a map would
	// discard, in document order after the cash checks (ADR 0019,
	// docs/manual/engine.md, "The book section").
	const quantity = `"quantity":3`
	const position = "payload.positions[0].quantity"
	const lossy = "does not read back"
	for _, tc := range []struct{ name, old, replacement, path, reason string }{
		{"quantity", quantity, `"quantity":1e-400`, position, lossy},
		{"scale", "", `{"quantity_scale":1e-400}`, "payload.quantity_scale", lossy},
		{"overflow", quantity, `"quantity":1e400`, position, "not a number representable as float64"},
		{"integer_65", quantity, `"quantity":` + strings.Repeat("9", 65), position, length},
		{"exponent", quantity, `"quantity":` + outside, position, exponent},
		{"array", "", `[1e-400]`, "payload[0]", lossy},
		{"bare", "", `1e-400`, "payload", lossy},
		{"invalid", "", `not JSON`, "payload", "invalid JSON"},
		{"invalid_utf8", "", "\"\xff\"", "payload", "invalid JSON"},
		{"trailing", "", `{} []`, "payload", "invalid JSON"},
		{"duplicate", "", `{"z":[0,{"q":1.0000000000000001,"q":3}],"a":1e400}`, "payload.z[1].q", lossy},
		{"cash_first", "", `{"positions":[{"quantity":1e-400}],"total_cash":1e-400}`, "total cash", lossy},
		{"subnormal", quantity, `"quantity":5e-324`, "", ""},
		{"fraction", quantity, `"quantity":3.5`, "", ""},
		{"nested", "", `[{"a":[null,true,"1e-400",{"x":3.5E2}]},9007199254740993]`, "", ""},
		{"unchanged", "", "", "", ""},
	} {
		t.Run("snapshot/refused_"+tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
			if tc.old != "" {
				in = rawSnapshot(t, in, tc.old, tc.replacement)
			} else if tc.replacement != "" {
				in = rawSnapshot(t, in, string(in.Payload), tc.replacement)
			}
			err := r.book.observe(StateResult{Input: in, Err: errors.New("refused")})
			if r.book.basis != nil {
				t.Fatal("refused snapshot became the basis")
			}
			if tc.path == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), in.ID) || !strings.Contains(err.Error(), tc.path) || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("want snapshot %s at %s naming %q, got %v", in.ID, tc.path, tc.reason, err)
			}
		})
	}
	// A refused snapshot's explicit null scale is refused too: the record
	// keeps the input as written, and the refusal is unconditional
	// (docs/manual/engine.md, "The book section"; ADR 0015, fail closed).
	for _, key := range []string{"quantity_scale", "QUANTITY_SCALE"} {
		t.Run("snapshot/refused_null_"+key, func(t *testing.T) {
			_, r := startBook(t, true)
			in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
			in = editRaw(t, in, func(m map[string]json.RawMessage) {
				delete(m, "quantity_scale")
				m[key] = json.RawMessage("null")
			})
			err := r.book.observe(StateResult{Input: in, Err: errors.New("refused")})
			if err == nil || !strings.Contains(err.Error(), "null quantity scale") || r.book.basis != nil {
				t.Fatalf("refused snapshot with null %s: want null scale refusal, got %v", key, err)
			}
		})
	}
	// With several unreadable figures the refusal names the first in a
	// fixed order, so identical input bytes give identical errors.
	t.Run("snapshot/first_figure_fixed", func(t *testing.T) {
		payload := json.RawMessage(`{"total_cash":1e-400,"Settled_Cash":1e-400,"settled_cash":1e-400,"net_liquidation":8530.0000000000000001}`)
		for i := 0; i < 64; i++ {
			err := boostSnapshotNumbers(event.Envelope{ID: "s1", Payload: payload})
			if err == nil || !strings.Contains(err.Error(), "snapshot s1 net liquidation") {
				t.Fatalf("attempt %d: want the net liquidation named first, got %v", i, err)
			}
		}
		payload = json.RawMessage(`{"total_cash":1e-400,"settled_cash":1e-400,"Settled_Cash":1,"SETTLED_CASH":2}`)
		for i := 0; i < 64; i++ {
			err := boostSnapshotNumbers(event.Envelope{ID: "s1", Payload: payload})
			if err == nil || !strings.Contains(err.Error(), "snapshot s1 settled cash") {
				t.Fatalf("attempt %d: want the settled cash named first, got %v", i, err)
			}
		}
	})
	t.Run("snapshot/refused_recorder", func(t *testing.T) {
		_, r := startBook(t, true)
		in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
		r.failBook(t, rawSnapshot(t, in, `"net_liquidation":8530`, `"net_liquidation":`+outside), exponent)
	})
	t.Run("snapshot/refused_quantity_recorder", func(t *testing.T) {
		_, r := startBook(t, true)
		in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
		r.failBook(t, rawSnapshot(t, in, quantity, `"quantity":1e-400`), position)
		if r.book.basis != nil {
			t.Fatal("refused snapshot became the basis")
		}
	})
	// An explicit null scale would decode as the whole-share scale zero,
	// a scale the input never stated; an omitted legacy scale is left to
	// the versioned decoder (ADR 0015, fail closed).
	for _, kind := range []string{"snapshot", "reconciliation"} {
		for _, key := range []string{"quantity_scale", "Quantity_Scale"} {
			t.Run(kind+"/null_"+key, func(t *testing.T) {
				_, r := startBook(t, true)
				in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
				if kind == "reconciliation" {
					in = bookReconciliation(t, r.Handler, bookMate, 3, 8530)
				}
				in = editRaw(t, in, func(m map[string]json.RawMessage) {
					delete(m, "quantity_scale")
					m[key] = json.RawMessage("null")
				})
				err := r.book.observe(StateResult{Input: in})
				if err == nil || !strings.Contains(err.Error(), "quantity scale") || r.book.basis != nil || len(r.book.readings) != 0 {
					t.Fatalf("want null scale refusal, got %v", err)
				}
			})
		}
	}
	t.Run("reconciliation/total_65", func(t *testing.T) {
		_, r := startBook(t, true)
		refuseReading(t, r, cashInput(t, r.Handler, atLimit+"0", `"USD"`, "[]"), length)
	})
	t.Run("reconciliation/before_float", func(t *testing.T) {
		_, r := startBook(t, true)
		refuseReading(t, r, cashInput(t, r.Handler, "1e1000000000000000000", `"USD"`, "[]"), exponent)
	})
}

// A refused snapshot stays in the log, where exact_loads must be able to
// read the enclosing record too (ADR 0019, docs/manual/engine.md, "The book section").
func TestBoostBookRefusedDepth(t *testing.T) {
	for _, tc := range []struct {
		name  string
		depth int
	}{
		{"limit", 512},
		{"over", 513},
		{"log_limit", 9997},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
			payload := strings.Repeat("[", tc.depth) + "1.5" + strings.Repeat("]", tc.depth)
			in = rawSnapshot(t, in, string(in.Payload), payload)
			if tc.depth > 512 {
				r.failBook(t, in, "payload nesting exceeds 512 levels")
				return
			}
			if _, refusal := r.commitBook(t, in); refusal == "" || r.book.basis != nil {
				t.Fatal("expected a recorded refusal without a new basis")
			}
		})
	}
	// An empty object still counts as a level even without a number.
	payload := strings.Repeat("[", 512) + "{}" + strings.Repeat("]", 512)
	if err := boostRefusedNumbers([]byte(payload)); err == nil || !strings.Contains(err.Error(), "payload nesting exceeds 512 levels") {
		t.Errorf("want depth refusal for empty object at level 513, got %v", err)
	}
}

// Numeric refusals expose only the key walker's safe names and innermost
// path segments (ADR 0027, docs/manual/engine.md, "The book section").
func TestBoostBookRefusedPath(t *testing.T) {
	for _, path := range [][]string{nil, {}} {
		d := json.NewDecoder(strings.NewReader("1e-400"))
		d.UseNumber()
		if err := boostWalkNumbers(d, path); err == nil || !strings.HasPrefix(err.Error(), `"payload":`) {
			t.Errorf("want root path for %#v, got %v", path, err)
		}
	}
	const hidden = "payload.<a key>[0]"
	limit := strings.Repeat("a", 64)
	for _, tc := range []struct{ name, key, want string }{
		{"limit", limit, "payload." + limit + "[0]"},
		{"long", limit + "a", hidden},
		{"escaped", strings.Repeat("<", 200000), hidden},
		{"account", "DU1234567", hidden},
		{"dot", "a.b", hidden},
		{"brackets", "a[0]", hidden},
		{"empty", "", hidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := boostRefusedNumbers([]byte(`{"` + tc.key + `":[1e-400]}`))
			if err == nil || err.Error() != `"`+tc.want+`": does not read back as the figure stated` {
				t.Fatalf("want numeric refusal at %q, got %.120v", tc.want, err)
			}
		})
	}
	const n = event.MaxKeyPathSegments
	arrays := strings.Repeat("[", n) + "1e-400" + strings.Repeat("]", n)
	indices := strings.Repeat("[0]", n)
	for _, tc := range []struct{ payload, want string }{
		{arrays, "payload" + indices},
		{`{"outer":` + arrays + `}`, "..." + indices},
		{"[" + strings.Repeat(`{"k":`, n) + "1e-400" + strings.Repeat("}", n) + "]", "...k" + strings.Repeat(".k", n-1)},
	} {
		if err := boostRefusedNumbers([]byte(tc.payload)); err == nil || !strings.Contains(err.Error(), `"`+tc.want+`"`) {
			t.Errorf("want path %q, got %v", tc.want, err)
		}
	}
}

// The writer checks for a single valid JSON value before walking it.
// Exercise the walker's own errors directly for a broken key, value or
// closing delimiter (ADR 0019, fail closed).
func TestBoostBookIncompleteTokens(t *testing.T) {
	for _, payload := range []string{`{"key`, `{"key":`, `{"key":1`} {
		d := json.NewDecoder(strings.NewReader(payload))
		d.UseNumber()
		if err := boostWalkNumbers(d, nil); err == nil {
			t.Errorf("walk accepted incomplete JSON %q", payload)
		}
	}
}

// The adapter reads every total_cash through engine_log.exact_loads.
// Pin the 64-bit CPython _decimal endpoints, including fractional zeros.
func testCashTokens(t *testing.T) {
	if boostMaxEmax != 999999999999999999 || boostMinEtiny != -1999999999999999997 {
		t.Fatal("cash exponent bounds differ from CPython _decimal")
	}
	const exponent = "is not a number the adapter can read exactly"
	const lossy = "does not read back as the figure stated"
	for _, tc := range []struct{ name, token, want string }{
		{"exp_over_max", "0e1000000000000000000", exponent},
		{"neg_zero_exp_over_max", "-0e1000000000000000000", exponent},
		{"exp_under_min", "0e-1999999999999999998", exponent},
		{"frac_exp_under_min", "0.00e-1999999999999999996", exponent},
		{"overflow", "0e9223372036854775808", exponent},
		{"negative_overflow", "0.0e-9223372036854775808", exponent},
		{"underflow_pos", "1e-400", lossy}, {"underflow_neg", "-1e-400", lossy},
		{"lossy_decimal", "8530.0000000000000001", lossy}, {"lossy_integer", "12345678901234567", lossy},
		{"subnormal_pos", "5e-324", "is unreadable"}, {"subnormal_neg", "-5e-324", "is unreadable"},
		{"marker_pos", "1.7e308", "unset marker"}, {"marker_neg", "-1.7e308", "unset marker"},
		{"listed_value_exp_over_max", "0e1000000000000000000", exponent},
		{"listed_underflow", "1e-400", lossy},
	} {
		t.Run("token/"+tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			currency, list := `"USD"`, "[]"
			if strings.HasPrefix(tc.name, "listed_") {
				currency, list = `""`, `["total-cash"]`
			}
			refuseReading(t, r, cashInput(t, r.Handler, tc.token, currency, list), tc.want)
		})
	}
	negZero := math.Copysign(0, -1)
	for _, tc := range []struct {
		name, token string
		want        float64
	}{
		{"zero", "0", 0}, {"neg_zero_sign_kept", "-0", negZero}, {"neg_zero_fraction", "-0.0", negZero}, {"zero_exp", "0e5", 0},
		{"exp_at_max", "0e999999999999999999", 0}, {"frac_exp_at_max", "0.0e1000000000000000000", 0}, {"exp_at_min", "0e-1999999999999999997", 0},
		{"min_normal_pos", "2.2250738585072014e-308", 0x1p-1022}, {"min_normal_neg", "-2.2250738585072014e-308", -0x1p-1022},
		{"fractional_cent", "8530.004", 8530.004},
		{"total_64", "1." + strings.Repeat("0", 62), 1},
	} {
		t.Run("token_control/"+tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			r.commitBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 0))
			in := cashInput(t, r.Handler, tc.token, `"USD"`, "[]")
			if err := r.book.observe(StateResult{Input: in}); err != nil {
				t.Fatal(err)
			}
			got := boostDailyBook(r.book.basis, r.book.reading)
			if !got.TotalCashRead || math.Float64bits(*got.TotalCash) != math.Float64bits(tc.want) {
				t.Fatalf("daily cash %+v, want %s", got, tc.token)
			}
		})
	}
}

func testSnapshotTokens(t *testing.T) {
	for _, tc := range []struct{ name, token, want string }{
		{"exp_over_max", "0e1000000000000000000", "adapter can read exactly"},
		{"neg_zero_exp_over_max", "-0e1000000000000000000", "adapter can read exactly"},
		{"subnormal_neg", "-5e-324", "is unreadable"},
		{"neg_zero", "-0", ""}, {"min_normal", "2.2250738585072014e-308", ""},
	} {
		t.Run("cash_"+tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			s := rawSnapshot(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 0), `"total_cash":0`, `"total_cash":`+tc.token)
			if tc.want != "" {
				r.failBook(t, s, tc.want)
				return
			}
			p, _ := r.commitBook(t, s)
			want := 0x1p-1022
			if tc.name == "neg_zero" {
				want = math.Copysign(0, -1)
			}
			if math.Float64bits(*p.Book[1].TotalCash) != math.Float64bits(want) {
				t.Fatalf("gate cash %v, want %s", *p.Book[1].TotalCash, tc.token)
			}
		})
	}
}

func testMatchedTokens(t *testing.T) {
	for _, tc := range []struct{ name, token, want string }{
		{"exp_over_max", "0e1000000000000000000", "adapter can read exactly"},
		{"neg_exp_over_max", "-0e1000000000000000000", "adapter can read exactly"},
		{"underflow", "1e-400", "does not read back"}, {"neg_underflow", "-1e-400", "does not read back"},
		{"lossy", "8530.0000000000000001", "does not read back"},
		{"subnormal", "5e-324", "is unreadable"}, {"neg_subnormal", "-5e-324", "is unreadable"},
	} {
		t.Run(tc.name+"_matched_refused", func(t *testing.T) {
			_, r := startBook(t, true)
			cash := 0.0
			if tc.name == "lossy" {
				cash = 8530
			}
			r.commitBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, cash))
			r.failBook(t, cashInput(t, r.Handler, tc.token, `"USD"`, "[]"), tc.want)
			var result event.ReconciliationResultPayload
			if len(r.prefix) != 1 || json.Unmarshal(r.prefix[0].Payload, &result) != nil || result.Classification != event.ReconciliationMatched {
				t.Fatalf("prefix %+v", r.prefix)
			}
		})
	}
}

// Start with the real unstamped result and change one fact while keeping
// the gate Normal (ADR 0030 §2; internal/restart/endstate.go, inGroup).
func TestBoostBookBoundary(t *testing.T) {
	t.Run("evidence/missing", testMissingEvidence)
	const prefix = "reconciliation " + bookMate
	const snapshot = "s1:account.snapshot"
	t.Run("evidence/other_input_account_cashless", func(t *testing.T) {
		_, r := startBook(t, true)
		cashless(t, r, snapshot, 3, bookAt)
		res, _ := bookResult(t, r, bookReconciliation(t, r.Handler, bookMate, 4, 8530), event.ReconciliationMatched)
		res.Input = editRaw(t, res.Input, func(m map[string]json.RawMessage) {
			m["account_id"] = json.RawMessage(`"other"`)
		})
		writeBookResult(t, r, res, prefix+": input account_id other is not the account "+r.cfg.AccountID+" the approval names")
		if _, ok := r.book.readings[bookMate]; ok || r.book.reading != nil {
			t.Fatal("remembered another account's cash")
		}
	})
	// A contradiction before the gate's cash_compared=false would be
	// lost on decode, even with a different key case (ADR 0030 §4).
	for name, member := range map[string]string{
		"repeated_cashless":    `"cash_compared":true`,
		"case_folded_cashless": `"CASH_COMPARED":true`,
	} {
		t.Run("decisions/"+name, func(t *testing.T) {
			_, r := startBook(t, true)
			cashless(t, r, snapshot, 3, bookAt)
			res, _ := bookResult(t, r, bookReconciliation(t, r.Handler, bookMate, 4, 8530), event.ReconciliationMatched)
			const original = `"cash_compared":false`
			res.Decisions[0] = rawSnapshot(t, res.Decisions[0], original, member+","+original)
			want := event.ReconciliationResultEventType + ` payload: key "cash_compared" is stated more than once, at cash_compared`
			_, err := checkBookResult(t, r, res, prefix+" has an unreadable own result: "+want)
			// RefuseAmbiguousPayload creates a fresh error for each finding.
			var wrapped interface{ Unwrap() error }
			if !errors.As(err, &wrapped) || wrapped.Unwrap() == nil || wrapped.Unwrap().Error() != want {
				t.Fatalf("want wrapped ambiguity %q, got %v", want, err)
			}
		})
	}
	for _, name := range []string{
		"decisions/refused_input", "decisions/engine_state", "decisions/other_type", "decisions/wrong_version",
		"decisions/supplied_causation_other", "decisions/unstamped_causation_control", "decisions/supplied_causation_control",
		"decisions/other_account", "decisions/foreign_snapshot_close_prefix", "decisions/foreign_snapshot_no_prefix",
		"decisions/unseen_input", "decisions/wrong_id",
		"evidence/wrong_reconciliation_id", "evidence/wrong_anchor", "evidence/cash_compared_mismatch", "evidence/currency_mismatch_cash",
		"evidence/currency_on_cashless", "evidence/cash_compared_on_cashless",
		"classification/unverifiable_cashless", "classification/unexplained_cashless",
	} {
		t.Run(name, func(t *testing.T) {
			_, r := startBook(t, true)
			if strings.HasSuffix(name, "_cashless") {
				cashless(t, r, snapshot, 3, bookAt)
			} else {
				r.commitBook(t, bookSnapshot(t, r.Handler, snapshot, 3, bookAt, 8530))
			}
			res, p := bookResult(t, r, bookReconciliation(t, r.Handler, bookMate, 4, 8530), event.ReconciliationMatched)
			d := &res.Decisions[0]
			if d.CausationID != "" {
				t.Fatal("handler already stamped the result")
			}
			want := qualifyingRefusal
			switch name {
			case "decisions/refused_input":
				res.Err = errors.New("refused")
				want = prefix + " arrives refused"
			case "decisions/engine_state":
				res.Decisions = append(res.Decisions, event.Envelope{Type: event.EngineStateEventType})
				want = prefix + " carries " + event.EngineStateEventType + ", unexpected with Normal standing"
			case "decisions/other_type":
				res.Decisions = append(res.Decisions, event.Envelope{Type: event.InputRefusedEventType})
				want = prefix + " carries unexpected decision " + event.InputRefusedEventType
			case "decisions/wrong_version":
				d.SchemaVersion = 99
				want = prefix + " has an unreadable own result"
			case "decisions/supplied_causation_other":
				d.CausationID = "other"
				want = prefix + ": its causation other is not its group's input " + bookMate
			case "decisions/supplied_causation_control":
				d.CausationID = bookMate
			case "decisions/other_account":
				p.AccountID = "other"
				want = prefix + ": its account_id other is not the account " + r.cfg.AccountID + " the approval names"
			case "decisions/foreign_snapshot_close_prefix", "decisions/foreign_snapshot_no_prefix":
				p.InputID = snapshot
				if name == "decisions/foreign_snapshot_close_prefix" {
					p.ReconciliationID = "close-snapshot:" + snapshot
				}
				want = "a holdings check of snapshot " + snapshot + " stands in reconciliation " + bookMate + "'s group"
			case "decisions/unseen_input":
				p.InputID = "unseen"
				want = prefix + ": it names input unseen, not its group's " + bookMate
			case "decisions/wrong_id":
				want = prefix + ": its ID is not " + d.ID
				d.ID = "other"
			case "evidence/wrong_reconciliation_id":
				p.ReconciliationID = "other"
				want = prefix + ": its reconciliation ID other is not its input's morning"
			case "evidence/wrong_anchor":
				p.AnchorID = "other"
				want = prefix + ": its anchor other is not the gate's " + snapshot
			case "evidence/cash_compared_mismatch":
				p.CashCompared, p.Currency, p.Components = false, "", nil
				want = prefix + ": cash_compared disagrees with the gate"
			case "evidence/cash_compared_on_cashless":
				p.CashCompared, p.Currency = true, "USD"
				want = prefix + ": cash_compared disagrees with the gate"
			case "evidence/currency_mismatch_cash":
				p.Currency = "EUR"
				want = prefix + ": its currency EUR is not the gate's USD"
			case "evidence/currency_on_cashless":
				// This contradiction fails the schema itself (ADR 0019).
				p.Currency = "USD"
				want = prefix + " has an unreadable own result"
			case "classification/unverifiable_cashless":
				p.Classification, p.Action = event.ReconciliationUnverifiable, event.ReconciliationActionHalt
				p.Unverifiable = []string{"unreadable positions"}
				want = prefix + " is unverifiable, unexpected with Normal standing"
			case "classification/unexplained_cashless":
				p.Classification, p.Action = event.ReconciliationUnexplained, event.ReconciliationActionDegrade
				c := &p.Components[0]
				c.Explained, c.Observed, c.Residual = false, c.Observed+1, 1
				p.ScopeInstrumentIDs = []string{c.InstrumentID}
				want = prefix + " is unexplained, unexpected with Normal standing"
			}
			if err := p.Validate(); err != nil && name != "evidence/currency_on_cashless" {
				t.Fatal(err)
			}
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			d.Payload, d.PayloadHash = raw, event.HashPayload(raw)
			before := d.CausationID
			writeBookResult(t, r, res, want)
			if res.Decisions[0].CausationID != before {
				t.Fatal("writer mutated supplied causation")
			}
		})
	}
}

// Exercise the raw evidence checks separately from the input decoder,
// which normally stops a malformed reading first (ADR 0019).
func testRawComparison(t *testing.T) {
	_, r := startBook(t, true)
	in := cashInput(t, r.Handler, "8530", `"USD"`, "[]")
	p, err := decodeAt[event.ReconciliationPayload](in)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, payload, want string }{
		{"null", "null", "not an object"},
		{"list_missing", `{"currency":"USD","total_cash":8530}`, "invalid unreadable list"},
		{"numeric_text", `{"currency":"USD","total_cash":"8530","unreadable":[]}`, "not a number"},
		{"decoded_amount", `{"currency":"USD","total_cash":8531,"unreadable":[]}`, "decoded cash disagrees"},
		{"decoded_list", `{"currency":"USD","total_cash":8530,"unreadable":["positions"]}`, "decoded cash disagrees"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := in
			raw.Payload = []byte(tc.payload)
			if _, err := boostComparisonCash(raw, p); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %s, got %v", tc.want, err)
			}
		})
	}
	bad := in
	bad.Payload = []byte(`{"total_cash":`)
	refuseReading(t, r, bad, "unexpected end of JSON input")
	refuseReading(t, r, cashInput(t, r.Handler, "8530", `"USD"`, ""), "unreadable must be stated")
	in.SchemaVersion = 99
	refuseReading(t, r, in, "unsupported reconciliation version")
}

// An otherwise valid own result cannot supply missing input or gate
// evidence (ADR 0030 §2).
func testMissingEvidence(t *testing.T) {
	_, r := startBook(t, true)
	r.commitBook(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530))
	res, _ := bookResult(t, r, bookReconciliation(t, r.Handler, bookMate, 4, 8530), event.ReconciliationMatched)
	_, empty := startBook(t, true)
	if _, err := empty.book.boostOwnResult(res); err == nil || !strings.Contains(err.Error(), "has no gate book") {
		t.Fatalf("without gate: %v", err)
	}
	res.Input.SchemaVersion = 99
	if _, err := r.book.boostOwnResult(res); err == nil || !strings.Contains(err.Error(), "schema version 99") {
		t.Fatalf("unreadable input: %v", err)
	}
}

// The cash and scale checks skip non-objects and missing or null cash
// figures (ADR 0015). The refused snapshot's JSON is checked separately.
func TestBoostBookRawMemberChecks(t *testing.T) {
	for _, payload := range []string{"", "null", "[]", `"text"`, "{}", `{"total_cash":null,"quantity_scale":0}`} {
		in := event.Envelope{ID: "s1:account.snapshot", Payload: json.RawMessage(payload)}
		if err := boostSnapshotNumbers(in); err != nil {
			t.Errorf("numbers %q: %v", payload, err)
		}
		if err := boostNullScale(in.Payload); err != nil {
			t.Errorf("scale %q: %v", payload, err)
		}
	}
	if err := boostNullScale(nil); err != nil {
		t.Errorf("nil scale: %v", err)
	}
	if err := boostNullScale(json.RawMessage(`{"QUANTITY_SCALE": null }`)); err == nil || !strings.Contains(err.Error(), "null quantity scale") {
		t.Errorf("folded null scale: %v", err)
	}
	err := boostSnapshotNumbers(event.Envelope{ID: "s1", Payload: json.RawMessage(`{"TOTAL_CASH":1e-400}`)})
	if err == nil || !strings.Contains(err.Error(), "snapshot s1 total cash") {
		t.Errorf("folded lossy cash: %v", err)
	}
	// The handler refuses a version 4 snapshot without total cash before
	// the book reads it, so readBoostBasis's own check is reached directly:
	// it must refuse too rather than read an absent or null cash as zero.
	for _, tc := range []struct{ name, token, want string }{
		{"cash_missing", "", "states no total cash"},
		{"cash_null", "null", "total cash: not a number"},
		{"cash_folded_null", "", "states no total cash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r := startBook(t, true)
			in := editRaw(t, bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530), func(m map[string]json.RawMessage) {
				delete(m, "total_cash")
				if tc.token != "" {
					m["total_cash"] = json.RawMessage(tc.token)
				}
				if tc.name == "cash_folded_null" {
					m["Total_Cash"] = json.RawMessage("null")
				}
			})
			if _, err := readBoostBasis(in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want refusal naming %q, got %v", tc.want, err)
			}
		})
	}
	t.Run("refused_not_object", func(t *testing.T) {
		_, r := startBook(t, true)
		in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
		in.Payload = json.RawMessage("[]")
		in.PayloadHash = event.HashPayload(in.Payload)
		if err := r.book.observe(StateResult{Input: in, Err: errors.New("refused")}); err != nil || r.book.basis != nil || r.book.latestSnapshotID != in.ID {
			t.Fatalf("refused non-object snapshot: err %v basis %v latest %q", err, r.book.basis, r.book.latestSnapshotID)
		}
	})
}
