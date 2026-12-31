package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// boostStateBook writes the opening books and leaves them unchanged
// on later inputs, with no pending cash replacements (ADR 0030 §2).
func (h *Handler) boostStateBook(r StateResult, f boostStateFrame, p *event.AccountStatePayload) error {
	if f.opening {
		p.Book = boostOpeningBooks(r.Input, f.approval)
	} else {
		p.Book = []event.StateBook{}
	}
	p.PendingCash = []event.StatePendingCash{}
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
