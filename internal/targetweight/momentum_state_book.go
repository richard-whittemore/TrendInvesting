package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// momentumStateBook writes the opening's three book bases and empty
// list of pending cash reconciliations (ADR 0030 §2).
func momentumStateBook(in event.Envelope, approval event.OperatorRunApprovedPayload, p *event.AccountStatePayload) {
	p.PendingCash = []event.StatePendingCash{}
	p.Book = momentumOpeningBooks(in, approval)
}

// The owner's book supports both comparisons at its stated cutoff. Keep
// whole shares even on D7-F. The gate has no snapshot (ADR 0030 §2).
func momentumOpeningBooks(in event.Envelope, approval event.OperatorRunApprovedPayload) []event.StateBook {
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
