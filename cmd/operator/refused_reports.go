package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// writeRefusedSaleReports writes, before what the approval states, each
// report from IBKR in the ended log that its engine refused and that names a
// sale the log released, or whose order the log did not release, with what was
// refused, and tells the person to check IBKR first
// (docs/manual/operator.md, "A refused report on a sale"). It writes nothing
// when there is none.
//
// The reports are those the reporter pages as unread (report.OrderLifecycles):
// each the log marks as refused (strategy.input.refused, from rules 1.43.0),
// one only the risk gate refused among them, and, marked or not, each the
// run's rule for its orders refuses. A log of earlier rules marks none, so a
// report only the gate refused is not named from it. With them comes each
// report that matched no order released when it arrived, which that rule leaves
// to reconciliation (unmatchedReports). A refused report moved nothing in the log (ADR
// 0019, "Explained means"), so neither the approval nor the fresh run holds
// what it says, and a margin alarm's sale made while the account was Normal
// belongs to no incident, so the approval does not state that sale either.
// A status the log already read of a sale it counts as filled in full adds
// nothing and is left out, and any other late status of such a sale is named
// with that count (readLateStatus). A report on an
// order released as a buy is left out only when the report itself says buy.
//
// It reports whether the approval needs a stated book: when anything is
// named but plain late statuses of sales the log counts as filled, or when
// this build does not read the log's order records, so that the reports
// could not be looked for and a sale cannot be ruled out (fail closed,
// AGENTS.md).
//
// Invariant: a caller writes no approval without a stated book when it
// reports true, and what it writes never changes what an approval states.
func writeRefusedSaleReports(b *strings.Builder, name string, entries []journal.Entry, end restart.EndState, bookStated bool) (needsBook bool) {
	strategy := event.TargetWeightStrategyBoost
	if end.Momentum {
		strategy = event.TargetWeightStrategyMomentum
	}
	const first = "CHECK IBKR FIRST: "
	const section = " (docs/manual/operator.md, \"A refused report on a sale\")\n"
	// -positions takes whole shares only, so a rounded fraction would be a
	// book the fresh run's first reading never matches.
	const stateBook = ", and only then read the holdings and cash and approve again with that book, whether or not it sold anything: -positions SYM=shares,... (empty when none) -cash <TotalCashValue> -currency " + accountCurrency +
		"; if IBKR shows a fraction of a share, don't round it: stop and raise it"
	orders, unread, err := report.OrderLifecycles(entries, strategy)
	if err != nil {
		fmt.Fprintf(b, "%s%s could not be read for reports from IBKR on a sale that the engine refused (%v): before you start the fresh run, check IBKR's open orders, trades and holdings against the orders it released, and wait until IBKR shows each sale filled or cancelled", first, name, err)
		if bookStated {
			b.WriteString("; the book you stated must be the one after that")
		} else {
			b.WriteString(stateBook)
		}
		b.WriteString(section)
		return true
	}
	released := map[string]report.Order{}
	for _, o := range orders {
		released[o.ClientOrderID] = o
	}
	payloads := map[string]json.RawMessage{}
	for _, entry := range entries {
		if entry.Kind == journal.KindInput {
			payloads[entry.Envelope.ID] = entry.Envelope.Payload
		}
	}
	var lines []string
	onlyLate := true // every report named is a plain late status of a sale the log counts as filled
	unmatched, mayBeSales := unmatchedReports(entries, unread)
	// What the engine did not read of any order: a fill or status counts
	// toward a sale only when the engine read it.
	notRead := maps.Clone(unmatched)
	for _, u := range unread {
		notRead[u.InputID] = true
	}
	for _, u := range slices.Concat(unread, mayBeSales) {
		if u.Type != event.FillEventType && u.Type != event.OrderLifecycleEventType {
			continue // the owner's clearance, not a report from IBKR
		}
		// A report at a version this build does not read still names its
		// order when it carries the ID where every version has.
		var named struct {
			ClientOrderID string `json:"client_order_id"`
			Side          string `json:"side"`
		}
		_ = json.Unmarshal(payloads[u.InputID], &named) // one that does not decode names no order
		what := "an order the report does not name, which may be a sale"
		if named.ClientOrderID != "" {
			// Quoted: it is the report's own text, not an ID the engine released.
			what = fmt.Sprintf("order %q, which the log did not release before the report and which may be a sale", named.ClientOrderID)
		}
		var late lateStatus
		counted := ""
		if o, ok := released[named.ClientOrderID]; ok && !unmatched[u.InputID] {
			order := fmt.Sprintf("%s (%s %s)", o.ClientOrderID, event.FormatQuantity(o.Quantity, o.QuantityScale), o.InstrumentID)
			if o.Side == event.OrderSideSell {
				late = readLateStatus(entries, notRead, o, u.InputID)
			}
			switch {
			case late.filled && late.repeat:
				continue
			case o.Side == event.OrderSideSell:
				what = "sale " + order
				if late.filled {
					counted = fmt.Sprintf(" (the log counts all %s of its shares as filled)", event.FormatQuantity(o.Quantity, o.QuantityScale))
				}
			case named.Side == event.OrderSideSell:
				what = "order " + order + ", released as a buy, which the report calls a sale"
			case named.Side != event.OrderSideBuy:
				// The side of a report this build does not read may be
				// missing or spelled another way, so only "buy" rules a
				// sale out (fail closed, AGENTS.md).
				what = "order " + order + ", released as a buy, which the report does not call a buy"
			default:
				continue
			}
		}
		lines = append(lines, fmt.Sprintf("  %s: %s %s, refused: %s%s\n", what, u.Type, u.InputID, u.Reason, counted))
		onlyLate = onlyLate && late.filled && late.plain
	}
	if len(lines) == 0 {
		return false
	}
	if onlyLate {
		fmt.Fprintf(b, "%sthe engine refused late status report(s) from IBKR on a sale whose every share the log counts as filled:\n%s", first, strings.Join(lines, ""))
		b.WriteString("before you start the fresh run, check in IBKR's open orders and trades (its orderRef is the ID above) that the sale filled once and nothing of it is still working; ")
		if bookStated {
			b.WriteString("the book you stated must be the one after the sale; ")
		} else {
			b.WriteString("if IBKR agrees, this sale needs no stated book; ")
		}
		b.WriteString("if IBKR disagrees, cancel what is still working, wait until IBKR shows it filled or cancelled, and only then read the holdings and cash and approve again, to a new -out file, with that book: -positions, -cash and -currency" + section)
		return false
	}
	fmt.Fprintf(b, "%sthe engine refused report(s) from IBKR that may be about a sale, so it may have filled or may still be working, and the fresh run knows nothing of what they say:\n%s", first, strings.Join(lines, ""))
	b.WriteString("before you start the fresh run, find the order in IBKR's open orders and trades (its orderRef is the client order ID above; where a line gives none, or IBKR shows no order with it, check every order and trade), cancel what is still working, wait until IBKR shows it filled or cancelled")
	if bookStated {
		b.WriteString(", and only then read the holdings and cash; the book you stated must be the one after that")
	} else {
		b.WriteString(stateBook)
	}
	b.WriteString(section)
	return true
}

// unmatchedReports returns the input ID of each report from IBKR in entries
// that gave no order ID released when it arrived, and, as mayBeSales, those
// that arrived after a sale was released, without those in unread. An order
// released later under such an ID is not the report's. The ID may be damaged
// (cut short, a stray space), so the report may be about any order released
// before it, that sale included
// (event.VenueReportNames; ADR 0026, point 2, "Boost", clarified 2026-12-16).
//
// Invariant: a release whose order does not decode counts as a sale, so one
// that cannot be ruled out is never passed over (fail closed, AGENTS.md).
func unmatchedReports(entries []journal.Entry, unread []report.UnreadReport) (unmatched map[string]bool, mayBeSales []report.UnreadReport) {
	listed := map[string]bool{}
	for _, u := range unread {
		listed[u.InputID] = true
	}
	released, sale := map[string]bool{}, false
	unmatched = map[string]bool{}
	for _, entry := range entries {
		e := entry.Envelope
		if entry.Kind != journal.KindInput {
			if e.Type == event.OrderReleasedEventType {
				var o struct {
					ClientOrderID string `json:"client_order_id"`
					Side          string `json:"side"`
				}
				err := json.Unmarshal(e.Payload, &o)
				released[o.ClientOrderID] = true
				sale = sale || err != nil || o.Side != event.OrderSideBuy
			}
			continue
		}
		matched := false
		_, ok := event.VenueReportNames(e, func(id string) bool { matched = released[id]; return matched })
		if !ok || matched {
			continue
		}
		unmatched[e.ID] = true
		if sale && !listed[e.ID] {
			mayBeSales = append(mayBeSales, report.UnreadReport{InputID: e.ID, Type: e.Type, Reason: "its client order ID matches no order released before it", At: e.RecordedAt})
		}
	}
	return unmatched, mayBeSales
}

// lateStatus is what the log shows of a refused report on a sale.
type lateStatus struct {
	// filled: the fills the engine read are the whole sale and it refused
	// none, so nothing more of the order can execute.
	filled bool
	// repeat: the report is a status equal, but for its time, to one the
	// engine read, so it says nothing new.
	repeat bool
	// plain: the report is a status at a version this build reads that
	// describes the sale as released, does not end it, and names the one
	// venue order ID every status of the sale names.
	plain bool
}

// readLateStatus reads, from the log's entries, the report refused, one of
// notRead (the inputs the engine did not read of any order), on the released
// sale o.
//
// Invariant: any doubt leaves a field false, and the report is then named
// with the whole warning (fail closed, AGENTS.md). A refused fill on the
// order, before or after, is a doubt about its count; a cancellation without
// the whole fill does not prove every fill was read (ADR 0022: a fill may
// follow a cancel); a cancellation of a filled sale, or another venue order
// ID or quantity, disagrees with the log.
func readLateStatus(entries []journal.Entry, notRead map[string]bool, o report.Order, refused string) lateStatus {
	type status struct {
		version uint32
		report  event.LimitOrderLifecyclePayload
	}
	var late lateStatus
	read, venues := map[status]bool{}, map[string]bool{}
	fills := map[string]int64{} // the shares of each execution read, by fill ID
	for _, entry := range entries {
		e := entry.Envelope
		if entry.Kind != journal.KindInput {
			continue
		}
		switch e.Type {
		case event.FillEventType:
			var p event.TargetWeightFillPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil || p.ClientOrderID != o.ClientOrderID {
				continue
			}
			if notRead[e.ID] {
				return lateStatus{}
			}
			fills[p.FillID] = p.Quantity
		case event.OrderLifecycleEventType:
			s := status{version: e.SchemaVersion}
			if err := json.Unmarshal(e.Payload, &s.report); err != nil || s.report.ClientOrderID != o.ClientOrderID {
				continue
			}
			venues[s.report.OrderID] = true
			p := s.report
			s.report.OccurredAt = time.Time{}
			switch {
			case e.ID == refused:
				late.repeat = read[s]
				late.plain = e.SchemaVersion == p.SchemaVersion() && !p.Synthetic && p.Validate() == nil && !p.Terminal() &&
					p.Describes(event.OrderReleasedPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID,
						Side: o.Side, Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice})
			case !notRead[e.ID]:
				read[s] = true
			}
		}
	}
	var filled int64
	for _, shares := range fills {
		filled += shares
	}
	late.filled = filled == o.Quantity
	late.plain = late.plain && len(venues) == 1
	return late
}

// refusedObservation refuses a fresh run's approval from a log the engine
// would not start from past a refusal mark (strategy.input.refused), by the
// engine's own rule (docs/manual/restart.md, "Any refusal mark that cannot
// be fully validated also stops both starts for a person"): a mark that
// event.RefusalMarkReason cannot validate against its own group's input, or
// that is recorded as an input, wherever it stands and whatever it names, and
// a valid mark of a broker snapshot or reconciliation (event.RefusalStopsRun).
// Either stopped the run for a person, and the log cannot say what the
// reading showed, so no approval from the log can state the account as it
// stands (docs/manual/restart.md, "When the engine refuses a broker snapshot
// or reconciliation"; fail closed, AGENTS.md). The engine's rule lives in
// its own command, so this applies it here through the same validation. The
// refusal says which it found: a refusal, a processing failure (the engine
// counted the reading, then failed), or a mark it cannot verify, which
// includes one recorded as an input (named itself, as the engine does) and
// an observation whose group holds more than one mark. The engine's third
// arm, a committed record whose line repeats a key, is the log reader's:
// journal.RecoverLog refuses such a log whole before any record reaches
// this check.
func refusedObservation(name string, entries []journal.Entry) error {
	const remedy = "Stop for a person: keep the log and the adapter's pending input unchanged, where they are. There is no built route on from this log yet (docs/manual/restart.md, \"When the engine refuses a broker snapshot or reconciliation\")"
	var input event.Envelope
	unverifiable := func(mark event.Envelope, against string, err error) error {
		return fmt.Errorf("operator: no approval is written from %s: it holds %s record %s, which cannot be verified against its own group's input%s (%w), so whether the engine refused that input or counted it is unknown, and the engine stops both starts on it for a person. %s",
			name, mark.Type, mark.ID, against, err, remedy)
	}
	for i, entry := range entries {
		mark := entry.Envelope
		if entry.Kind == journal.KindInput && mark.Type == event.InputRefusedEventType {
			// The engine names the mark itself here: recorded as an
			// input, it opens its own group and has no input beside it.
			return unverifiable(mark, "", errors.New("it is recorded as an input, not a decision, so it opens its own group"))
		}
		if entry.Kind == journal.KindInput {
			input = mark
			continue
		}
		if mark.Type != event.InputRefusedEventType {
			continue
		}
		against := ", " + input.Type + " " + input.ID
		if _, err := event.RefusalMarkReason(input, mark); err != nil {
			return unverifiable(mark, against, err)
		}
		if !event.RefusalStopsRun(input.Type) {
			continue
		}
		// Marks that disagree on one observation say nothing definite
		// about whether the engine counted it (journal.ErrMoreThanOneMark).
		for _, later := range entries[i+1:] {
			if later.Kind == journal.KindInput {
				break
			}
			if later.Envelope.Type == event.InputRefusedEventType {
				return unverifiable(mark, against, fmt.Errorf("its group holds more than one refusal mark, %s and %s", mark.ID, later.Envelope.ID))
			}
		}
		if mark.SchemaVersion == event.InputProcessingFailedVersion {
			return fmt.Errorf("operator: no approval is written from %s: its engine counted %s %s and then failed (record %s), which stopped that run for a person, and the log cannot say what state that failure left, so a fresh run approved from it could start blind to the account. %s",
				name, input.Type, input.ID, mark.ID, remedy)
		}
		return fmt.Errorf("operator: no approval is written from %s: its engine refused %s %s (record %s), which stopped that run for a person, and the log cannot say what that reading showed, so a fresh run approved from it could start blind to the account. %s",
			name, input.Type, input.ID, mark.ID, remedy)
	}
	return nil
}
