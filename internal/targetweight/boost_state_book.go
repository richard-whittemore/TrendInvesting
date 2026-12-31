package targetweight

import (
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// boostBasis is an accepted snapshot as its own input states it: the
// figures a book entry publishes, never the gate's rounded cents.
type boostBasis struct {
	in   event.Envelope
	p    event.AccountCashSnapshotPayload
	cash bool // version 4: the input states total cash
}

// boostBook is the book writer's run-local memory (ADR 0030 §2). It is
// fresh on every run and replay, like the builder's link, and rebuilt
// from the committed inputs alone (ADR 0030 §4). It holds no durable field.
type boostBook struct {
	h *Handler
	// seen maps every input ID this builder has seen, seeded with the
	// configuration and the opening, to its type.
	seen map[string]string
	// latestSnapshotID is the latest account.snapshot input, refused or
	// accepted: the one restart pairs with its reconciliation
	// (docs/manual/restart.md, "Resuming after a crash").
	latestSnapshotID string
	// basis is the last accepted snapshot. A refusal never changes it.
	basis *boostBasis
	// reading is the paired reconciliation's total cash, when the basis's
	// pair is complete, and readings each reconciliation's by input ID.
	reading  *float64
	readings map[string]float64
	// startingBook is whether the opening was an accepted owner's book.
	startingBook bool
	// cash reads a reconciliation's total cash. It is nil in this build:
	// no reconciliation reaches the book writer until the reconciliation
	// boundary is built (ADR 0030 §2, the daily basis).
	cash func(event.Envelope) (float64, error)
}

func newBoostBook(h *Handler) *boostBook {
	return &boostBook{h: h, seen: map[string]string{}, readings: map[string]float64{}}
}

// boostPairOf is the reconciliation input ID that pairs with snapshot id:
// only a final :account.snapshot suffix is replaced (docs/manual/restart.md,
// "Resuming after a crash").
func boostPairOf(id string) (string, bool) {
	suffix := ":" + event.AccountSnapshotEventType
	if !strings.HasSuffix(id, suffix) {
		return "", false
	}
	return strings.TrimSuffix(id, event.AccountSnapshotEventType) + event.ReconciliationEventType, true
}

// observe is the memory transition for one later input. A refused snapshot
// moves only latestSnapshotID; it is never decoded (ADR 0030 §2). An input
// of another type under the latest snapshot's paired ID is a log whose IDs
// and types disagree, so it is an error, as restart treats it.
func (b *boostBook) observe(r StateResult) error {
	in := r.Input
	b.seen[in.ID] = in.Type
	switch in.Type {
	case event.AccountSnapshotEventType:
		b.latestSnapshotID = in.ID
		if r.Err == nil {
			basis, err := readBoostBasis(in)
			if err != nil {
				return err
			}
			b.basis, b.reading = &basis, nil
			if mate, ok := boostPairOf(in.ID); ok {
				if cash, ok := b.readings[mate]; ok {
					b.reading = new(cash)
				}
			}
		}
	case event.ReconciliationEventType:
		if b.cash == nil {
			return errors.New("cannot read Boost reconciliation cash in this build")
		}
		cash, err := b.cash(in)
		if err != nil {
			return err
		}
		b.readings[in.ID] = cash
		if b.basis != nil {
			if mate, ok := boostPairOf(b.basis.in.ID); ok && mate == in.ID {
				b.reading = new(cash)
			}
		}
	}
	if mate, ok := boostPairOf(b.latestSnapshotID); ok {
		if typ, ok := b.seen[mate]; ok && typ != event.ReconciliationEventType {
			return fmt.Errorf("input %s is a %s, but the latest snapshot %s pairs with it as its %s", mate, typ, b.latestSnapshotID, event.ReconciliationEventType)
		}
	}
	return nil
}

// readBoostBasis decodes an accepted snapshot at the version it arrived at.
func readBoostBasis(in event.Envelope) (boostBasis, error) {
	if in.SchemaVersion == event.AccountSnapshotCashVersion {
		p, err := decodeInput[event.AccountCashSnapshotPayload](in, event.AccountSnapshotCashVersion)
		return boostBasis{in: in, p: p, cash: true}, err
	}
	p, err := decodeVersions[event.AccountPositionsSnapshotPayload](in, boostSnapshotVersions)
	return boostBasis{in: in, p: event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: p}}, err
}

// boostSnapshotBook is the entry basis states for its holdings, cutoff and
// currency, with no cash.
func boostSnapshotBook(name string, basis *boostBasis) event.StateBook {
	in, p := basis.in, basis.p
	b := event.StateBook{Basis: name, SourceID: new(in.ID), SourceSequence: new(in.Sequence), Cutoff: new(p.AsOf), Currency: new(p.Currency),
		SnapshotID: new(in.ID), Positions: []event.StatePosition{}, InterveningCashlessSnapshotIDs: []string{},
		FillsThroughBasis: []event.StateFillReference{}, WindowFills: []event.StateFillReference{}}
	for _, q := range p.Positions {
		b.Positions = append(b.Positions, event.StatePosition{InstrumentID: q.InstrumentID, Quantity: q.Quantity, QuantityScale: p.QuantityScale})
	}
	return b
}

// boostDailyBook states the daily basis: the accepted snapshot, with its
// cash unread until its reconciliation pairs with it (ADR 0030 §2).
func boostDailyBook(basis *boostBasis, reading *float64) event.StateBook {
	b := boostSnapshotBook("daily", basis)
	if mate, ok := boostPairOf(basis.in.ID); ok && reading != nil {
		b.ReconciliationInputID, b.TotalCashRead, b.TotalCash = new(mate), true, new(*reading)
	}
	return b
}

// boostGateBook states the gate's book exactly as CheckBook adopted it,
// checked against the accepted input. Its total cash is the input's dollar
// figure, which rounds to the gate's cents; settled cash is not stated
// (ADR 0030 §2, the gate basis; ADR 0019, "Quantities and unexplained cash
// residuals both have zero tolerance").
func boostGateBook(h *Handler, basis *boostBasis) (event.StateBook, error) {
	g, ok := h.gate.BookSnapshot()
	if !ok {
		return event.StateBook{}, errors.New("the Boost gate holds no book for the accepted snapshot")
	}
	p := basis.p
	if g.CashSet && g.Fault != "" {
		return event.StateBook{}, fmt.Errorf("unreadable gate cash for snapshot %s: %s", basis.in.ID, g.Fault)
	}
	positions := make(map[string]int64, len(p.Positions))
	for _, q := range p.Positions {
		positions[q.InstrumentID] = q.Quantity
	}
	cents := int64(0)
	if basis.cash {
		var err error
		if cents, err = reconcile.Cents(p.TotalCash); err != nil {
			return event.StateBook{}, fmt.Errorf("unreadable gate cash for snapshot %s: %w", basis.in.ID, err)
		}
	}
	if g.AnchorID != basis.in.ID || !g.AsOf.Equal(p.AsOf) || g.Currency != p.Currency || g.QuantityScale != p.QuantityScale ||
		!maps.Equal(g.Positions, positions) || g.CashSet != basis.cash || g.Cash != cents {
		return event.StateBook{}, fmt.Errorf("gate book disagrees with the accepted snapshot %s", basis.in.ID)
	}
	b := boostSnapshotBook("gate", basis)
	if basis.cash {
		b.TotalCashRead, b.TotalCash = true, new(p.TotalCash)
	}
	return b, nil
}

// write states the book section. The opening states the owner's books.
// A later accepted snapshot states the daily and gate bases from its own
// input; a refused one, and every other input, restates nothing
// (ADR 0030 §2). Only a version 4 snapshot after an owner's starting book
// is stated: any other leaves the cumulative basis unknown, which needs the
// reconciliation boundary, so it is an error, not a guess.
func (b *boostBook) write(r StateResult, f boostStateFrame, p *event.AccountStatePayload) error {
	p.PendingCash = []event.StatePendingCash{}
	p.Book = []event.StateBook{}
	if f.opening {
		p.Book = boostOpeningBooks(r.Input, f.approval)
		b.seen[r.Opening.ID], b.seen[r.Input.ID] = r.Opening.Type, r.Input.Type
		b.startingBook = f.approval.StartingBook != nil
		return nil
	}
	if err := b.observe(r); err != nil {
		return err
	}
	in := r.Input
	if in.Type != event.AccountSnapshotEventType {
		return nil
	}
	if r.Err != nil {
		// A refused snapshot leaves the gate's book, the last stated
		// basis, in force.
		g, _ := b.h.gate.BookSnapshot()
		if b.basis == nil && g.AnchorID != "" || b.basis != nil && g.AnchorID != b.basis.in.ID {
			return fmt.Errorf("refused snapshot %s moved the Boost gate's book", in.ID)
		}
		return nil
	}
	if !b.startingBook || !b.basis.cash {
		return fmt.Errorf("cannot state the Boost cumulative basis for snapshot %s: its reconciliation boundary is not built", in.ID)
	}
	gate, err := boostGateBook(b.h, b.basis)
	if err != nil {
		return err
	}
	p.Book = []event.StateBook{boostDailyBook(b.basis, b.reading), gate}
	return nil
}

// boostOpeningBooks preserves raw whole shares and the owner's exact cutoff.
// Neither comparison is a gate snapshot (ADR 0030 §2).
func boostOpeningBooks(in event.Envelope, approval event.OperatorRunApprovedPayload) []event.StateBook {
	books := []event.StateBook{{Basis: "cumulative"}, {Basis: "daily"}, {Basis: "gate"}}
	for i := range books {
		b := &books[i]
		b.Positions = []event.StatePosition{}
		b.InterveningCashlessSnapshotIDs = []string{}
		b.FillsThroughBasis = []event.StateFillReference{}
		b.WindowFills = []event.StateFillReference{}
		if book := approval.StartingBook; book != nil && b.Basis != "gate" {
			b.SourceID, b.SourceSequence, b.Cutoff = new(in.ID), new(in.Sequence), new(approval.ApprovedAt)
			b.Currency, b.TotalCashRead, b.TotalCash = new(book.Currency), true, new(book.TotalCash)
			for _, p := range book.Positions {
				b.Positions = append(b.Positions, event.StatePosition{InstrumentID: p.InstrumentID, Quantity: p.Quantity})
			}
		}
	}
	return books
}
