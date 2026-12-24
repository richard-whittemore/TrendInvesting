package journalquery

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// step is the position in one instrument after one fill, or after a split,
// its cash in lieu or a delisting changed it. kind is the fill's kind,
// "split", "cash-in-lieu" or "delisting"; scale is the quantity scale of change and position.
type step struct {
	it         item
	instrument string
	kind       string
	scale      int64
	change     int64
	position   int64
}

// shareView is whose shares an account's book counts: the engine's
// split-adjusted shares, which a Turtle run's fills and its cash-in-lieu
// decisions are in (ADR 0004, as amended; ADR 0023), or the broker's own,
// which a target-weight run's fills and orders are in (ADR 0026).
type shareView int

const (
	viewUnknown shareView = iota
	viewSplitAdjusted
	viewBroker
	viewMixed
)

// shareViews reads each account's view from every record that names or is
// attributed to the account and belongs to one strategy only: a Turtle
// fill, cash-in-lieu decision, Delisting Exit or stop order's lifecycle
// change; or a
// target-weight fill, planned, released, refused, skipped, withheld or
// retired order, or limit order's lifecycle change. A journal is one run of one strategy,
// so an account seen in both is mixed.
func shareViews(items []item) map[string]shareView {
	views := map[string]shareView{}
	for _, it := range items {
		var v shareView
		switch {
		case it.fill != nil && it.fill.turtle != nil, it.cashInLieu != nil, it.delisted != nil, it.lifecycle != nil && it.lifecycle.Side == "":
			v = viewSplitAdjusted
		case it.fill != nil, it.lifecycle != nil, it.planned != nil, it.released != nil, it.refused != nil, it.skipped != nil, it.withheld != nil, it.retired != nil:
			v = viewBroker
		default:
			continue
		}
		switch views[it.account] {
		case viewUnknown:
			views[it.account] = v
		case v:
		default:
			views[it.account] = viewMixed
		}
	}
	return views
}

// check compares what the fills since the previous snapshot imply with what
// the next snapshot reports, for one instrument.
type check struct {
	it         item
	instrument string
	fills      int64
	snapshot   int64
}

// addQuantity adds two position quantities and reports false rather than
// wrapping when the sum does not fit an int64, so a figure that cannot be
// represented is refused instead of reported wrong.
func addQuantity(a, b int64) (int64, bool) {
	sum := a + b
	if (b > 0 && sum < a) || (b < 0 && sum > a) {
		return 0, false
	}
	return sum, true
}

// rebuild replays a journal's fills against its account snapshots, one book
// per account, in integer units at that account's scale (ADR 0026 D7-F).
// Items must have passed decodeAggregations before replay.
//
// An account's first snapshot is its baseline, taking the account's holdings
// as the broker reported them, unless a fill came first, in which case the
// book started empty and that snapshot is compared like any other. Every
// later snapshot is compared with the book the fills built and then becomes
// the book, so one disagreement is reported once rather than carried into
// every later comparison.
//
// A Turtle fill (version 4) names no account. It belongs to its journal's
// single account; a journal naming several accounts has no way to say which
// one such a fill hit, so rebuild refuses it rather than guess. A
// target-weight fill (versions 5 and 6) names its own account (ADR 0026 D7-F).
//
// A split moves an account's holding by whose shares the account counts
// (shareViews). In the engine's split-adjusted shares the split itself moves
// nothing, and the reducer's cash-in-lieu decision takes its engine shares
// lost off the holding once, exactly as the engine's simulated account does
// (ADR 0004, as amended; ADR 0023). In the broker's own shares the split
// converts the holding at its ratio (reconcile.SplitShares), the same
// conversion the reconciliation makes. An account whose view the
// journal does not state, or states both ways, cannot be split without a
// guess, so the report is refused by record (ADR 0015).
func rebuild(items []item) (steps []step, checks []check, trailing []step, err error) {
	accounts := namedAccounts(items)
	views := shareViews(items)
	scales := map[string]int64{}
	asOf := map[string]time.Time{}
	books := map[string]map[string]int64{}
	started := map[string]bool{}
	pending := map[string][]step{}
	for _, it := range items {
		switch {
		case it.fill != nil:
			if it.account == "" && len(accounts) > 1 {
				return nil, nil, nil, it.problem("cannot attribute fill", fmt.Errorf("the fill cannot be attributed to an account: the journal names %d accounts and a fill names none", len(accounts)))
			}
			book := books[it.account]
			if book == nil {
				book = map[string]int64{}
				books[it.account] = book
			}
			started[it.account] = true
			scales[it.account] = it.fill.QuantityScale
			change := signedQuantity(it.fill.Kind, it.fill.Quantity)
			sum, ok := addQuantity(book[it.fill.InstrumentID], change)
			if !ok {
				return nil, nil, nil, it.problem("position overflow", fmt.Errorf("the fill takes %s past the largest position that can be reported (int64 overflow)", it.fill.InstrumentID))
			}
			book[it.fill.InstrumentID] = sum
			s := step{it, it.fill.InstrumentID, it.fill.Kind, it.fill.QuantityScale, change, book[it.fill.InstrumentID]}
			steps = append(steps, s)
			pending[it.account] = append(pending[it.account], s)
		case it.renamed != nil:
			// The holding continues under the new id without a fill (ADR
			// 0024), in every account that holds it.
			for _, book := range books {
				if q, ok := book[it.renamed.InstrumentID]; ok {
					sum, ok := addQuantity(book[it.renamed.NewInstrumentID], q)
					if !ok {
						return nil, nil, nil, it.problem("position overflow on rename", fmt.Errorf("renaming %s to %s overflows the position quantity (int64 overflow)", it.renamed.InstrumentID, it.renamed.NewInstrumentID))
					}
					book[it.renamed.NewInstrumentID] = sum
					delete(book, it.renamed.InstrumentID)
				}
			}
		case it.cashInLieu != nil:
			c := it.cashInLieu
			if it.account == "" && len(accounts) > 1 {
				return nil, nil, nil, it.problem("cannot attribute cash in lieu", fmt.Errorf("the cash in lieu cannot be attributed to an account: the journal names %d accounts and the decision names none", len(accounts)))
			}
			// As the engine's simulated account does, the holding must be
			// the decision's quantity before, or settling it would leave the
			// position off its quantity after (ADR 0023). A second delivery
			// of one decision fails here rather than reducing twice.
			if held := books[it.account][c.InstrumentID]; held != c.QuantityBefore {
				return nil, nil, nil, it.problem("cash in lieu disagrees with position", fmt.Errorf("the cash in lieu of campaign %q expects a position of %s in %s, but the rebuilt position is %s (ADR 0023)", c.CampaignID, event.FormatQuantity(c.QuantityBefore, scales[it.account]), c.InstrumentID, event.FormatQuantity(held, scales[it.account])))
			}
			books[it.account][c.InstrumentID] = c.QuantityAfter
			s := step{it, c.InstrumentID, "cash-in-lieu", scales[it.account], -c.EngineSharesLost, c.QuantityAfter}
			steps = append(steps, s)
			pending[it.account] = append(pending[it.account], s)
		case it.delisted != nil:
			d := it.delisted
			if it.account == "" && len(accounts) > 1 {
				return nil, nil, nil, it.problem("cannot attribute delisting exit", fmt.Errorf("the delisting exit cannot be attributed to an account: the journal names %d accounts and the exit names none", len(accounts)))
			}
			held := books[it.account][d.InstrumentID]
			if held == 0 || d.ExitedAt.Truncate(time.Second).Before(asOf[it.account]) {
				continue
			}
			delete(books[it.account], d.InstrumentID)
			s := step{it, d.InstrumentID, "delisting", scales[it.account], -held, 0}
			steps = append(steps, s)
			pending[it.account] = append(pending[it.account], s)
		case it.split != nil:
			held := make([]string, 0, len(books))
			for account, book := range books {
				if book[it.split.InstrumentID] != 0 {
					held = append(held, account)
				}
			}
			sort.Strings(held)
			for _, account := range held {
				book := books[account]
				switch views[account] {
				case viewSplitAdjusted:
					continue
				case viewBroker:
				default:
					return nil, nil, nil, it.problem("cannot determine share units for split", fmt.Errorf("the split of %s cannot be applied to account %q: the journal does not show whether its position is counted in the engine's split-adjusted shares or the broker's own, so the position after it would be a guess (ADR 0015)", it.split.InstrumentID, maskAccounts(dash(account))))
				}
				// A split effective before the snapshot the book was last
				// set from is already in it, as the engine's reconciliation
				// judges a change dated before its book (ADR 0019).
				if it.split.EffectiveAt.Truncate(time.Second).Before(asOf[account]) {
					continue
				}
				before := book[it.split.InstrumentID]
				after, err := reconcile.SplitShares(before, it.split.NewShares, it.split.OldShares, scales[account])
				if err != nil {
					return nil, nil, nil, it.problem("cannot apply split", fmt.Errorf("the split of %s in account %q: %w", it.split.InstrumentID, maskAccounts(dash(account)), err))
				}
				book[it.split.InstrumentID] = after
				row := it
				row.account = account
				s := step{row, it.split.InstrumentID, "split", scales[account], after - before, after}
				steps = append(steps, s)
				pending[account] = append(pending[account], s)
			}
		case it.snapshot != nil:
			scales[it.account] = it.snapshot.QuantityScale
			asOf[it.account] = it.snapshot.AsOf
			reported := map[string]int64{}
			for _, p := range it.snapshot.Positions {
				reported[p.InstrumentID] = p.Quantity
			}
			if started[it.account] {
				ids := map[string]bool{}
				for id := range books[it.account] {
					ids[id] = true
				}
				for id := range reported {
					ids[id] = true
				}
				sorted := make([]string, 0, len(ids))
				for id := range ids {
					sorted = append(sorted, id)
				}
				sort.Strings(sorted)
				for _, id := range sorted {
					checks = append(checks, check{it, id, books[it.account][id], reported[id]})
				}
				if len(sorted) == 0 {
					// No holdings against no holdings is still a comparison:
					// an all-cash account's later snapshot checked something.
					checks = append(checks, check{it: it, instrument: noHoldings})
				}
			}
			delete(pending, it.account)
			started[it.account] = true
			books[it.account] = reported
		}
	}
	for _, fills := range pending {
		trailing = append(trailing, fills...)
	}
	sort.Slice(trailing, func(a, b int) bool { return trailing[a].it.seq < trailing[b].it.seq })
	return steps, checks, trailing, nil
}

// noHoldings stands in the instrument column of a comparison in which both
// the fills and the snapshot hold nothing.
const noHoldings = "-"

// Positions lists each fill, and each split, cash in lieu or delisting that
// moved a position (rebuild), with the position it leaves in its instrument,
// rebuilt from the account's baseline snapshot. The running position never
// depends on f: a filter only chooses which rows to show. A marked file
// shows only positions in the file (docs/manual/journal-query.md, "Refused reports").
func Positions(journals []Journal, f Filter) (Table, error) {
	if err := distinct(journals); err != nil {
		return Table{}, err
	}
	t := Table{Columns: []string{"journal", "seq", "time", "account", "instrument", "kind", "change", "position"}}
	decoded, err := decodeAggregations(journals)
	if err != nil {
		return Table{}, err
	}
	for i := range journals {
		steps, _, _, err := rebuild(decoded[i])
		if err != nil {
			return Table{}, err
		}
		for _, s := range steps {
			if !f.keep(s.it, s.instrument) {
				continue
			}
			if s.it.line != 0 {
				t.addWithheld(s.it, "", "")
				continue
			}
			t.Rows = append(t.Rows, []string{
				s.it.journal, strconv.FormatUint(s.it.seq, 10), s.it.at.UTC().Format("2006-01-02"), dash(s.it.account),
				s.instrument, s.kind, event.FormatQuantity(s.change, s.scale), event.FormatQuantity(s.position, s.scale),
			})
		}
	}
	return t, nil
}

// DisagreementError reports fills and snapshots that do not agree. Reconcile
// returns it together with the full table, so the rows are never hidden.
// Trailing counts the fills that no snapshot has covered yet, when they were
// not allowed, and Refused the fills the engine refused, which are never
// reconciled (RefusedFillsError).
type DisagreementError struct{ Count, Trailing, Refused int }

func (e *DisagreementError) Error() string {
	msg := fmt.Sprintf("%d disagreement(s) between the fills and the account snapshots", e.Count)
	if e.Trailing > 0 {
		msg += fmt.Sprintf("; %d fills not yet covered by a snapshot", e.Trailing)
	}
	if e.Refused > 0 {
		msg += "; " + refusedFills(e.Refused)
	}
	return msg
}

// RefusedFillsError reports fills the engine refused in the selection.
// Reconcile returns it together with the full table, whether or not trailing
// fills are allowed: the engine's book leaves a refused fill out, but IBKR
// may still have made the trade, and no snapshot in the journal can say
// which refused execution it covers, so the code cannot tell whether one
// agrees and does not pass it (docs/manual/journal-query.md, "Example questions"; fail
// closed, AGENTS.md). Trailing counts the accepted fills no snapshot has
// covered yet, when they were not allowed.
type RefusedFillsError struct{ Count, Trailing int }

func (e *RefusedFillsError) Error() string {
	msg := refusedFills(e.Count)
	if e.Trailing > 0 {
		msg += fmt.Sprintf("; %d fills not yet covered by a snapshot", e.Trailing)
	}
	return msg + "; the comparisons above leave them out"
}

func refusedFills(n int) string {
	return fmt.Sprintf("%d fill(s) the engine refused are not reconciled: IBKR may still have made them, so check each against IBKR's own trade records (journal-query fills lists them as refused)", n)
}

// KeepsTable is whether err is one Reconcile returns together with its full
// table, so a caller prints the rows before it fails and hides nothing.
func KeepsTable(err error) bool {
	var disagreement *DisagreementError
	var refused *RefusedFillsError
	var trailing *TrailingFillsError
	return errors.As(err, &disagreement) || errors.As(err, &refused) || errors.As(err, &trailing)
}

// TrailingFillsError reports fills recorded after the last snapshot of their
// account. Reconcile returns it together with the full table: what was
// compared agrees, but a pass would cover fills no snapshot has checked.
type TrailingFillsError struct{ Count int }

func (e *TrailingFillsError) Error() string {
	return fmt.Sprintf("%d fills not yet covered by a snapshot: the comparisons above agree, but those fills have not been checked against the broker's positions (use -allow-trailing-fills to accept this)", e.Count)
}

// Reconcile compares, at every account snapshot after the account's first,
// the positions the fills imply with the positions the snapshot reports. It
// lists every comparison and, when any disagree, returns a *DisagreementError
// along with the table. A check that compared nothing is not a pass: a
// journal that is empty or cut short, or one with no snapshot after its
// baseline in the selection, is an error in words and no table (ADR 0017,
// ADR 0027). Fills recorded after an account's last snapshot are not yet
// checked, so they are reported as a *TrailingFillsError with the table unless
// f.AllowTrailingFills accepts them. Fills the engine refused are never
// reconciled: any in the selection make a *RefusedFillsError, or join a
// *DisagreementError, with the table.
func Reconcile(journals []Journal, f Filter) (Table, error) {
	if err := distinct(journals); err != nil {
		return Table{}, err
	}
	t := Table{Columns: []string{"journal", "seq", "time", "account", "instrument", "fills", "snapshot", "status"}}
	disagreements, trailing, refused := 0, 0, 0
	// trailingChecked counts only journals that compared something.
	trailingChecked := 0
	// empties is each journal that compared nothing. Every journal is still
	// read, so the refused and trailing fills of all of them are counted (fail closed,
	// AGENTS.md).
	var empties []error
	for _, j := range journals {
		if why := j.Incomplete(); why != "" {
			return Table{}, fmt.Errorf("reconcile refused: %s", why)
		}
	}
	decoded, err := decodeAggregations(journals)
	if err != nil {
		return Table{}, err
	}
	for i, j := range journals {
		_, checks, tail, err := rebuild(decoded[i])
		if err != nil {
			return Table{}, err
		}
		compared := 0
		for _, c := range checks {
			if !f.keep(c.it, c.instrument) {
				continue
			}
			compared++
			status := "ok"
			if c.fills != c.snapshot {
				status = "DISAGREES"
				disagreements++
			}
			if c.it.line != 0 {
				t.addWithheld(c.it, "status", status)
				continue
			}
			t.Rows = append(t.Rows, []string{
				c.it.journal, strconv.FormatUint(c.it.seq, 10), c.it.at.UTC().Format("2006-01-02"), dash(c.it.account),
				c.instrument, event.FormatQuantity(c.fills, c.it.snapshot.QuantityScale), event.FormatQuantity(c.snapshot, c.it.snapshot.QuantityScale), status,
			})
		}
		// A refused fill is kept whatever account it names: the engine may
		// have refused it for naming another, and which account IBKR booked
		// it to is not known (fail closed, AGENTS.md).
		here := 0
		for _, it := range decoded[i] {
			// A late report states a time long before it was recorded, so
			// either time in the selection keeps it.
			if it.rejected != nil && it.rejected.fill != nil && f.keepInstrument(it.rejected.fill.InstrumentID) && (f.keepTime(it.at) || f.keepTime(it.recordedAt)) {
				here++
			}
		}
		refused += here
		after := 0
		for _, s := range tail {
			if f.keep(s.it, s.instrument) {
				after++
			}
		}
		trailing += after
		if compared > 0 {
			trailingChecked += after
		}
		if compared == 0 {
			empties = append(empties, fmt.Errorf("reconcile compared nothing in %s: no account snapshot after the baseline met the selection, so no fills there were checked against the broker's positions", j.Name))
		}
	}
	if f.AllowTrailingFills {
		trailing, trailingChecked = 0, 0
	}
	if len(empties) > 0 {
		nothing := errors.Join(empties...)
		// The table, kept with the error (KeepsTable), holds what the other
		// journals compared.
		switch {
		case disagreements > 0:
			return t, fmt.Errorf("%w; %w", &DisagreementError{Count: disagreements, Trailing: trailing, Refused: refused}, nothing)
		case refused > 0:
			return t, fmt.Errorf("%w; %w", &RefusedFillsError{Count: refused, Trailing: trailing}, nothing)
		case trailingChecked > 0:
			// No table, as for any empty journal, but the fills after the
			// last snapshot of a journal that did compare are still counted;
			// an empty journal's own fills are already stated as unchecked
			// (docs/manual/journal-query.md).
			return Table{}, fmt.Errorf("%w; %d fills not yet covered by a snapshot have not been checked against the broker's positions either (use -allow-trailing-fills to accept those)", nothing, trailingChecked)
		}
		return Table{}, nothing
	}
	if disagreements > 0 {
		return t, &DisagreementError{Count: disagreements, Trailing: trailing, Refused: refused}
	}
	if refused > 0 {
		return t, &RefusedFillsError{Count: refused, Trailing: trailing}
	}
	if trailing > 0 {
		return t, &TrailingFillsError{Count: trailing}
	}
	return t, nil
}
