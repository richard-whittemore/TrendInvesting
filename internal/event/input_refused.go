package event

import (
	"errors"
	"fmt"
	"strings"
)

// InputRefusedEventType identifies a run's record that it refused a venue
// report (RecordsRefusal): the report is in the log, and the run counted
// nothing from it. It is a decision, recorded beside the report; a report
// the run reads records none, and a refused approval records nothing at all
// (ADR 0027). A log written under target-weight rules before 1.41.0 holds
// none whatever it refused, so a reader must never take its absence there as
// a report counted.
const InputRefusedEventType = "strategy.input.refused"

// InputRefusedSchemaVersion is the current schema version of
// InputRefusedPayload.
const InputRefusedSchemaVersion uint32 = 1

// InputRefusedPayload is one refused venue report.
type InputRefusedPayload struct {
	// InputID and InputType are the refused input's envelope ID and type.
	InputID   string `json:"input_id"`
	InputType string `json:"input_type"`
	// Reason is the refusal as the run returned it. It is part of the
	// record a replay must reproduce (ADR 0016).
	Reason string `json:"reason"`
}

// RecordsRefusal reports whether a run records its refusal of an input of
// this type: a fill, a lifecycle report, a retirement or a clearance, the
// reports that say what became of a released order.
func RecordsRefusal(inputType string) bool {
	switch inputType {
	case FillEventType, OrderLifecycleEventType, OrderRetiredEventType, RebalanceClearedEventType:
		return true
	}
	return false
}

// Validate checks the input named and the reason.
func (p InputRefusedPayload) Validate() error {
	var errs []error
	if p.InputID == "" {
		errs = append(errs, errors.New("input id is required: the record names the report refused"))
	}
	if !RecordsRefusal(p.InputType) {
		errs = append(errs, fmt.Errorf("input type %q is not one whose refusal is recorded", p.InputType))
	}
	if strings.TrimSpace(p.Reason) == "" {
		errs = append(errs, errors.New("reason is required"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid input refused payload: %w", err)
	}
	return nil
}
