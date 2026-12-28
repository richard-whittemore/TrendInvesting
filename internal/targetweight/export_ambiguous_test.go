package targetweight

import (
	"fmt"
	"maps"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// Counted and GateFilled expose the two credit checks for a refused input
// (ADR 0030 §3 and ADR 0026 point 3).
func (h *Handler) Counted() bool              { return h.counted }
func (h *Handler) GateFilled(id string) int64 { return h.gate.Filled(id) }

// ExpectUncounted changes only the expected twin. The caller supplies all
// earlier releases for a venue report and none otherwise (ADR 0027, How it is read).
func (h *Handler) ExpectUncounted(ids []string) {
	h.counted = false
	for _, id := range ids {
		if h.momentum != nil {
			o, _ := h.momentum.orders.Order(id)
			o.Venue = true
		} else {
			if h.named == nil {
				h.named = map[string]bool{}
			}
			h.named[id] = true
		}
	}
}

// StageFillIndex changes only a disposable twin's run-wide redelivery
// index, leaving even the order's own fills intact (ADR 0026 point 5).
func (h *Handler) StageFillIndex(f event.TargetWeightFillPayload) error {
	book := h.momentum.orders
	original, ok := book.Order(f.ClientOrderID)
	if !ok {
		return fmt.Errorf("no order %s", f.ClientOrderID)
	}
	staged := book.StageReleases()
	o, repeat, err := staged.Fill(f)
	if err != nil {
		return err
	}
	if repeat {
		return fmt.Errorf("fill %s already present", f.FillID)
	}
	*o = *original
	o.Fills = maps.Clone(original.Fills)
	h.momentum.orders = staged
	return nil
}
