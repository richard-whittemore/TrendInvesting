package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// momentumStateBook writes the opening's three book bases and empty
// list of pending cash reconciliations (ADR 0030 §2).
func (h *Handler) momentumStateBook(_ StateResult, p *event.AccountStatePayload) error {
	p.PendingCash = []event.StatePendingCash{}
	p.Book = momentumOpeningBooks()
	return nil
}

// A dry or refused start has no book: every basis is unstated and the gate
// has no snapshot (ADR 0030 §2).
func momentumOpeningBooks() []event.StateBook {
	books := []event.StateBook{{Basis: "cumulative"}, {Basis: "daily"}, {Basis: "gate"}}
	for i := range books {
		b := &books[i]
		b.Positions = []event.StatePosition{}
		b.InterveningCashlessSnapshotIDs = []string{}
		b.FillsThroughBasis = []event.StateFillReference{}
		b.WindowFills = []event.StateFillReference{}
	}
	return books
}
