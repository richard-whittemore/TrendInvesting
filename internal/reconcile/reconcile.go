// Package reconcile classifies one reconciliation of an account's book
// against the broker (ADR 0019, "Explain changes by causing events; never
// adopt a balance"): the journal's book, every journalled change since it,
// and IBKR's observation give each component a residual, and a component is
// explained only when its residual is zero. It is pure: everything it
// compares arrives as an argument, and it never adopts the broker's figure.
package reconcile

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

// Book is the journal's book a reconciliation starts from: the latest
// account snapshot the engine read, the book its decisions rest on (ADR 0026,
// point 2). Positions count whole shares at scale 0 or ten-thousandths at
// scale 10000 (ADR 0026 D7-F). Cash is in whole cents and set only when the
// snapshot states it.
type Book struct {
	QuantityScale int64
	AnchorID      string
	AsOf          time.Time
	Positions     map[string]int64
	CashSet       bool
	Cash          int64
	Currency      string
	// Fault, when set, is why the book's cash is no cent count: Classify
	// cannot compare against it and reports the book unverifiable.
	Fault string
}

// PositionsBook is the book of account.snapshot version 3, envelope id: its
// holdings, and no cash, which that version does not carry. Version 5
// carries the same fields with fixed-point quantities (ADR 0015).
func PositionsBook(id string, p event.AccountPositionsSnapshotPayload) Book {
	positions := make(map[string]int64, len(p.Positions))
	for _, position := range p.Positions {
		positions[position.InstrumentID] = position.Quantity
	}
	return Book{QuantityScale: p.QuantityScale, AnchorID: id, AsOf: p.AsOf, Positions: positions, Currency: p.Currency}
}

// CashBook is the book of account.snapshot version 4, envelope id: its
// holdings and its total cash, which includes unsettled proceeds and so is
// the balance IBKR's TotalCashValue reports. Version 6 carries the same
// fields with fixed-point quantities; version 7 omits settled cash, which
// this total-cash book does not use (ADRs 0015 and 0026 D7-F).
func CashBook(id string, p event.AccountCashSnapshotPayload) Book {
	b := PositionsBook(id, p.AccountPositionsSnapshotPayload)
	b.CashSet = true
	cash, err := Cents(p.TotalCash)
	if err != nil {
		b.Fault = fmt.Sprintf("the book's total cash: %v", err)
	}
	b.Cash = cash
	return b
}

// The kinds of change a book can be bridged by.
const (
	ChangeFill     = "fill"
	ChangeDividend = event.CorporateActionKindDividend
	ChangeSplit    = event.CorporateActionKindSplit
	// ChangeCashMovement is a deposit or withdrawal the Flex reader
	// journalled (account.cash-movement version 2): it moves cash alone.
	ChangeCashMovement = "cash-movement"
	// ChangeCost is a commission, fee or broker-interest posting the Flex
	// reader journalled (account.cost version 1): it moves cash alone, as a
	// transfer does (ADR 0019, amended 2026-12-04).
	ChangeCost = "cost"
)

// MovesCashAlone reports whether c is a change the Flex reader journalled,
// a transfer or a cost, which moves cash and no holding.
func MovesCashAlone(c Change) bool {
	return c.Kind == ChangeCashMovement || c.Kind == ChangeCost
}

// Change is one journalled event that changes the book: a fill of a released
// order, a dividend's posted cash, or a split (ADR 0019, "Explained means":
// "a typed, validated event recorded before this reconciliation input"). ID
// is its stable identity, a fill's fill ID or a corporate action's envelope
// ID. Shares is a fill's signed change in the book's quantity units, declared
// by QuantityScale (ADR 0026 D7-F); Cash is its signed effect
// in whole cents, and Commission the part of Cash that is a fill's
// commission, in whole cents, a cost already inside Cash (so Cash+Commission
// is the fill's signed value: negative for a buy's cost, positive for a
// sale's proceeds). Any other corporate action is recorded with its own kind, which no
// book can apply.
type Change struct {
	QuantityScale int64
	ID            string
	Kind          string
	InstrumentID  string
	At            time.Time
	Shares        int64
	Cash          int64
	Commission    int64
	// Currency is the currency of a corporate action's cash, empty for a
	// fill, which is in the account's own.
	Currency             string
	NewShares, OldShares int64
	// CashFault, when set, is why a cash figure of the change (a fill's value
	// or commission, a dividend's amount, cash in lieu) is no cent count:
	// Classify reports the reconciliation unverifiable if it applies the
	// change while comparing cash, and ignores it when it does not. Share
	// counts are int64 already; their arithmetic is checked as it is applied.
	CashFault string
	// NewInstrumentID is a symbol change's new instrument, so a change the
	// book cannot apply also leaves that instrument's residual unshown
	// (ADR 0019, "Explained means").
	NewInstrumentID string
	// TransactionID is a transfer's IBKR transaction ID, which orders
	// transfers of the same time as the Flex reader writes them (as of, then
	// transaction ID), and a cost's, by which a commission posting is matched
	// to a journalled fill (fillCommissions); empty for any other change.
	TransactionID string
	// CostKind is a cost's kind (event.CostKinds); empty for any other change.
	CostKind string
}

// FillChange is the change of fill p when it is its order's first fill:
// OrderFillChange with no earlier fills.
func FillChange(p event.TargetWeightFillPayload) Change {
	return OrderFillChange(p, nil)
}

// OrderFillChange is fill p's change, booked after earlier, the fills of its
// order (by client order ID) that come before it in booking order
// (OrderFillChanges): a buy adds its shares and costs its value and
// commission, a sell removes its shares and credits its value less
// commission. The booking rule (ADR 0019, amended 2026-12-02): the fill's
// value, the exact product of the quantity and the decimal price, is
// rounded to the cent, half away from zero, fill by fill; the commission is
// rounded once per order, on the exact sum of its fills' commissions. A fill
// books the order's rounded running commission through it less the rounded
// running commission before it, so each fill's cents are whole, an order's
// fills together book its once-rounded total, and any run of them books the
// difference of the rounded totals at its ends. A fill of earlier that names
// another order is not counted.
func OrderFillChange(p event.TargetWeightFillPayload, earlier []event.TargetWeightFillPayload) Change {
	value := fillValue(p)
	before := new(big.Rat)
	for _, f := range earlier {
		if f.ClientOrderID == p.ClientOrderID {
			before.Add(before, decimal(f.Commission))
		}
	}
	return bookFill(p, value, before)
}

// fillValue is fill p's value in exact dollars, the product of its quantity
// and its decimal price, before any rounding.
func fillValue(p event.TargetWeightFillPayload) *big.Rat {
	return new(big.Rat).Mul(decimal(p.Price), new(big.Rat).SetFrac64(p.Quantity, event.QuantityUnits(p.QuantityScale)))
}

// bookFill is fill p's change given its exact value and before, the exact
// sum of the commissions of its order's fills booked before it
// (OrderFillChange's rule). before is read, never changed.
func bookFill(p event.TargetWeightFillPayload, exactValue, before *big.Rat) Change {
	value, valueErr := roundCents(exactValue)
	through := new(big.Rat).Add(before, decimal(p.Commission))
	roundedBefore, beforeErr := roundCents(before)
	roundedThrough, throughErr := roundCents(through)
	commission, commissionErr := int64(0), errors.Join(beforeErr, throughErr)
	if commissionErr == nil {
		commission, commissionErr = subCents(roundedThrough, roundedBefore)
	}
	c := Change{QuantityScale: p.QuantityScale, ID: p.FillID, Kind: ChangeFill, InstrumentID: p.InstrumentID, At: p.FilledAt, Shares: p.Quantity, Commission: commission}
	var sumErr error
	if p.Side == event.OrderSideSell {
		c.Shares = -p.Quantity
		c.Cash, sumErr = subCents(value, commission)
	} else {
		var cost int64
		if cost, sumErr = addCents(value, commission); sumErr == nil {
			c.Cash, sumErr = subCents(0, cost)
		}
	}
	if err := errors.Join(valueErr, commissionErr, sumErr); err != nil {
		c.CashFault = fmt.Sprintf("fill %s: %v", p.FillID, err)
	}
	return c
}

// OrderFillChanges is the changes of fills, one order's fills in the order
// they were applied, in that order, each booked by OrderFillChange after the
// fills that come before it in booking order: the order they were made, by
// FilledAt to the second, and the order applied within one second. A
// reconciliation counts the changes dated inside its window to the second
// (Classify), so the fills of an order it counts are always a run in booking
// order, and they book the order's rounded running commission at the
// window's end less that at its start, the cents IBKR's cash moved by (ADR
// 0019, amended 2026-12-02), even when the venue reported a fill after a
// later one. The cents depend only on the fills and the order applied, so a
// replay or a resumed run that applies the same fills in the same order
// books the same cents; a fill applied later but made earlier moves the
// cents of the order's later-made fills, never the order's total.
func OrderFillChanges(fills []event.TargetWeightFillPayload) []Change {
	booking := make([]int, len(fills))
	for i := range booking {
		booking[i] = i
	}
	slices.SortStableFunc(booking, func(a, b int) int {
		return fills[a].FilledAt.Truncate(time.Second).Compare(fills[b].FilledAt.Truncate(time.Second))
	})
	// Each order's exact running commission is carried along the booking
	// order, so a fill's sum before it is that of OrderFillChange over the
	// fills booked before it, without adding them again for every fill.
	changes := make([]Change, len(fills))
	running := map[string]*big.Rat{}
	for _, i := range booking {
		p := fills[i]
		value := fillValue(p)
		before, ok := running[p.ClientOrderID]
		if !ok {
			before = new(big.Rat)
			running[p.ClientOrderID] = before
		}
		changes[i] = bookFill(p, value, before)
		before.Add(before, decimal(p.Commission))
	}
	return changes
}

// CorporateActionChange is the change of corporate action p, envelope id: a
// dividend credits its posted cash, a split converts the holding at its
// ratio and credits its cash in lieu (ADRs 0023 and 0024). Any other kind
// keeps its kind, which Classify cannot apply.
func CorporateActionChange(id string, p event.CorporateActionPayload) Change {
	c := Change{ID: id, Kind: p.Kind, InstrumentID: p.InstrumentID, NewInstrumentID: p.NewInstrumentID, At: p.EffectiveAt, Currency: p.Currency}
	var err error
	switch p.Kind {
	case event.CorporateActionKindDividend:
		c.Cash, err = Cents(p.CashAmount)
	case event.CorporateActionKindSplit:
		c.NewShares, c.OldShares = p.NewShares, p.OldShares
		c.Cash, err = Cents(p.CashInLieu)
	}
	if err != nil {
		c.CashFault = fmt.Sprintf("corporate action %s: %v", id, err)
	}
	return c
}

// CashMovementChange is the change of a journalled deposit (a positive
// Amount) or withdrawal, envelope id: its amount in whole cents, dated at its
// as of (ADR 0007; ADR 0019, amended 2026-10-21). It moves no holding.
func CashMovementChange(id string, p event.CashMovementPayload) Change {
	c := Change{ID: id, Kind: ChangeCashMovement, At: p.AsOf, Currency: p.Currency, TransactionID: p.TransactionID}
	var err error
	if c.Cash, err = Cents(p.Amount); err != nil {
		c.CashFault = fmt.Sprintf("cash movement %s: %v", id, err)
	}
	return c
}

// CostChange is the change of a cost the Flex reader journalled, the costs
// ledger record id, at its latest value: its amount in whole cents, as IBKR
// states it (money in positive, money out negative, whatever its kind), so
// interest received adds to the cash and interest paid, a fee or a
// commission charged takes from it; a restatement to nothing is 0. It is
// dated at its as of and moves no holding (ADR 0019, amended 2026-12-04).
func CostChange(id string, p event.CostPayload) Change {
	c := Change{ID: id, Kind: ChangeCost, At: p.AsOf, Currency: p.Currency, TransactionID: p.TransactionID, CostKind: p.Kind}
	var err error
	if c.Cash, err = Cents(p.Amount); err != nil {
		c.CashFault = fmt.Sprintf("cost %s: %v", id, err)
	}
	return c
}

// fillCommissions returns the IDs of the commission costs among changes
// that are a journalled fill's own commission, which the fill already
// books: a posting whose transaction ID is a fill's execution ID, or a
// correction of the same execution (the ID with another last segment;
// adapter/ibkr/reports.py, _exec_base). The Flex reader writes every
// commission posting, and Cash Transactions is expected to hold only
// commission adjustments under IBKR's own numeric IDs; one that is a fill's
// is counted once, as the fill's (internal/report, costMatchesFill; ADR
// 0019, amended 2026-12-04).
func fillCommissions(changes []Change) map[string]bool {
	fills, bases := map[string]bool{}, map[string]bool{}
	for _, c := range changes {
		if c.Kind == ChangeFill {
			fills[c.ID] = true
			if b := executionBase(c.ID); b != "" {
				bases[b] = true
			}
		}
	}
	matched := map[string]bool{}
	for _, c := range changes {
		if c.Kind == ChangeCost && c.CostKind == event.CostCommission &&
			(fills[c.TransactionID] || (executionBase(c.TransactionID) != "" && bases[executionBase(c.TransactionID)])) {
			matched[c.ID] = true
		}
	}
	return matched
}

// executionBase is an IBKR execution ID without its last segment, which a
// correction of the execution changes; "" when the ID has none.
func executionBase(id string) string {
	i := strings.LastIndex(id, ".")
	if i <= 0 || i == len(id)-1 {
		return ""
	}
	return id[:i]
}

// HeldUntil is the moment up to which book's cash holds every transfer: a
// book stamped at its New York session's official close was read after the
// close, so it holds the rest of that New York day, as the Flex reader
// takes it to (adapter/ibkr/flex.py _held_until; ADR 0019, "the reading
// after the close counts as the close"); any other book holds what came
// before its own time. A book in a year the NYSE calendar does not hold is
// an error: whether it is a close is not known.
func HeldUntil(book Book) (time.Time, error) {
	local := book.AsOf.In(nysecalendar.NewYork)
	trading, err := nysecalendar.IsTradingDay(local)
	if err != nil {
		return time.Time{}, fmt.Errorf("whether the book as of %s is a close is not known: %w", stamp(book.AsOf), err)
	}
	if !trading {
		return book.AsOf, nil
	}
	// SessionClose fails only for a day that is no session or is out of
	// range, and IsTradingDay has just ruled out both.
	if closed, _ := nysecalendar.SessionClose(local); !closed.Equal(book.AsOf) {
		return book.AsOf, nil
	}
	y, m, d := local.Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, nysecalendar.NewYork), nil
}

// countedFrom is the moment from which a window starting at from counts c.
// The Flex reader stamps a posting IBKR dates by day alone at 00:00 New
// York on its day (adapter/ibkr/flex.py _flex_time), but IBKR posts a cost
// so dated, interest or a fee, with that day's end-of-day processing, after
// any reading during the day: a cost stamped at a New York midnight counts
// from the start of from's New York day, so it counts after a book stamped
// at its reading time on its day (a withheld post-close reading; the adapter's
// check after the close also places it after a starting book stated at an
// approval, a book the engine never holds). A book stamped at its close holds the rest of
// its day (HeldUntil is the next midnight), so its day's cost stays in it.
// A transfer is placed by the Flex reader itself and keeps from (ADR 0019,
// amended 2026-12-04, "A cost dated by day alone"; the adapter's
// flex.cost_counted_from).
func countedFrom(c Change, from time.Time) time.Time {
	if c.Kind != ChangeCost {
		return from
	}
	if !datedByDayAlone(c.At) {
		return from
	}
	y, m, d := from.In(nysecalendar.NewYork).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, nysecalendar.NewYork)
}

// datedByDayAlone reports whether at is midnight in New York, exactly: the
// Flex reader's stamp on a posting IBKR dates by day alone
// (adapter/ibkr/flex.py, Posting.dated_only; ADR 0019, amended 2026-12-04, "A
// cost dated by day alone").
func datedByDayAlone(at time.Time) bool {
	local := at.In(nysecalendar.NewYork)
	return local.Hour() == 0 && local.Minute() == 0 && local.Second() == 0 && local.Nanosecond() == 0
}

// TransfersIn sums, in whole cents, the journalled transfers and costs
// among changes dated from from up to, not including, to, and names them in
// journal order. A change counted already, in counted with the cents it was
// counted at, adds nothing, except a cost IBKR has restated since, which
// adds the difference between its latest value and those cents, its latest
// value 0 when the restatement dates it outside the window; a
// commission that is a journalled fill's own adds nothing (fillCommissions),
// and a cost at 0 that was never counted is not named when its amount was
// read. A change whose amount is no cent count, one in a currency other than
// currency, the difference's (which Classify finds unverifiable: ADR 0019,
// "Explained means"), or a sum that does not fit an int64, is an error (ADR
// 0019, amended 2026-10-21 and 2026-12-04). A cost whose amount could not be
// read carries 0 cents and its CashFault: in the window, counted or not, it
// is that error, never a real 0 passed over, so another change cannot be
// taken as the whole explanation. A fill's own commission, and a counted
// cost now dated outside the window, are taken at 0: one never counted or
// counted at 0 adds nothing whatever its amount; one counted at other cents
// has those cents come off, or is its fault's error when its amount could
// not be read.
func TransfersIn(changes []Change, from, to time.Time, counted map[string]int64, currency string) (sum int64, ids []string, err error) {
	ids = []string{}
	matched := fillCommissions(changes)
	for _, c := range changes {
		if !MovesCashAlone(c) {
			continue
		}
		at := c.At.Truncate(time.Second)
		was, seen := counted[c.ID]
		cash, read := c.Cash, c.CashFault == ""
		if at.Before(countedFrom(c, from)) || !at.Before(to) {
			// A counted cost IBKR has since dated outside the window adds
			// nothing to it now, so the cents it was counted at come off;
			// anything else outside the window is not this window's.
			if !seen || c.Kind != ChangeCost {
				continue
			}
			cash, read = 0, true
		}
		if matched[c.ID] {
			cash, read = 0, true
		}
		switch {
		case seen && c.Kind == ChangeCashMovement:
			continue
		case seen:
			if read && cash == was {
				continue
			}
		case read && cash == 0 && c.Kind == ChangeCost:
			continue
		}
		if c.CashFault != "" {
			return 0, nil, errors.New(c.CashFault)
		}
		if c.Currency != currency {
			return 0, nil, fmt.Errorf("%s moves cash in %s; the difference is in %s", c.ID, c.Currency, currency)
		}
		if seen {
			if cash, err = subCents(cash, was); err != nil {
				return 0, nil, err
			}
		}
		if sum, err = addCents(sum, cash); err != nil {
			return 0, nil, err
		}
		ids = append(ids, c.ID)
	}
	return sum, ids, nil
}

// Cents is x dollars in whole cents, rounded half away from zero on x's
// decimal figure, the shortest decimal that reads back as x (the figure its
// producer wrote), never on the binary product x*100, which puts a half cent
// such as 0.145 just below the half: binary floating-point epsilon is not a
// monetary tolerance (ADR 0019, "Quantities and unexplained cash residuals
// both have zero tolerance"). x is finite: the payloads it comes from refuse
// anything else. A finite figure whose cents do not fit an int64 is an error,
// never a wrapped count.
func Cents(x float64) (int64, error) { return roundCents(decimal(x)) }

// addCents is a+b in whole cents; it is an error when the sum does not fit an
// int64, never a wrapped count.
func addCents(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, fmt.Errorf("%d cents plus %d cents is more cents than a book can count", a, b)
	}
	return a + b, nil
}

// sharesAfter is held shares after c: a fill adds its shares and a split
// converts them (SplitShares). It is an error when the count does not fit an
// int64, or when SplitShares refuses the split.
func sharesAfter(held int64, c Change) (int64, error) {
	if c.Kind != ChangeSplit {
		if (c.Shares > 0 && held > math.MaxInt64-c.Shares) || (c.Shares < 0 && held < math.MinInt64-c.Shares) {
			return 0, fmt.Errorf("%d shares plus %d shares is more shares than a book can count", held, c.Shares)
		}
		return held + c.Shares, nil
	}
	return SplitShares(held, c.NewShares, c.OldShares, c.QuantityScale)
}

// SplitShares is held, in the broker's own shares, after a split of newShares
// for oldShares (ADR 0019, "Explained means"; ADR 0023). At scale 0 it
// truncates toward zero, the fraction being what the broker paid cash in lieu
// for; at a fractional scale a remainder is refused rather than a tick
// discarded (ADR 0026 D7-F). It is an error when the split has no old or no
// new shares, or when the result does not fit an int64. The reconciliation
// records these errors as journalled reasons, so their wording is replayed.
func SplitShares(held, newShares, oldShares, scale int64) (int64, error) {
	if oldShares <= 0 || newShares <= 0 {
		return 0, fmt.Errorf("a split of %d new for %d old shares is no split", newShares, oldShares)
	}
	scaled := new(big.Int).Mul(big.NewInt(held), big.NewInt(newShares))
	remainder := new(big.Int)
	scaled.QuoRem(scaled, big.NewInt(oldShares), remainder)
	if scale != 0 && remainder.Sign() != 0 {
		return 0, errors.New("split produces more than four decimal places; no fractional tick may be discarded")
	}
	if !scaled.IsInt64() {
		return 0, fmt.Errorf("%d shares split %d for %d is more shares than a book can count", held, newShares, oldShares)
	}
	return scaled.Int64(), nil
}

// subCents is a-b in whole cents, with addCents' guarantee.
func subCents(a, b int64) (int64, error) {
	if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
		return 0, fmt.Errorf("%d cents less %d cents is more cents than a book can count", a, b)
	}
	return a - b, nil
}

// decimal is event.DecimalRat for a figure already known to be finite: it
// panics on one that is not, which the payloads refuse, so such a figure is
// named and never counted.
func decimal(x float64) *big.Rat {
	r := event.DecimalRat(x)
	if r == nil {
		panic(fmt.Sprintf("reconcile: %v has no decimal figure", x))
	}
	return r
}

// roundCents is dollars d in whole cents, rounded half away from zero; it is
// an error when the cents do not fit an int64.
func roundCents(d *big.Rat) (int64, error) {
	scaled := new(big.Rat).Mul(d, big.NewRat(100, 1))
	quo, rem := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int))
	if new(big.Int).Mul(new(big.Int).Abs(rem), big.NewInt(2)).Cmp(scaled.Denom()) >= 0 {
		quo.Add(quo, big.NewInt(int64(scaled.Num().Sign())))
	}
	if !quo.IsInt64() {
		return 0, fmt.Errorf("%s dollars is more cents than a book can count", d.FloatString(2))
	}
	return quo.Int64(), nil
}

// Classify reconciles obs, the account.reconciliation envelope inputID,
// against book and changes, the journal's events since the book in journal
// order (ADR 0019, "Explain changes by causing events").
//
//   - A change is applied when it is stamped at or after the book's second
//     and before the observation's: a fact stamped in a snapshot's second
//     post-dates that snapshot, the convention the pending rule uses
//     (internal/risklimit), so it is never counted on both sides.
//   - The positions compared are the union of the book's, the broker's and
//     those a change touched; an instrument not listed is not held. Every
//     share and every cent counts: no residual is small enough to ignore.
//   - Cash is compared only when the book states it, and as one net total:
//     IBKR's TotalCashValue is one figure, so the expected cash's journalled
//     parts (fills' values, their commissions, dividends, cash in lieu) are
//     stated beside a residual but cannot each be matched, and unjournalled
//     activities that offset one another are not detected. The result's
//     detail says so (ADR 0019, "Explained means": offsetting activities do
//     not explain one another).
//   - No book, an observation that cannot be read or precedes the book, a
//     currency that differs, or a change no book can apply is unverifiable:
//     the action halts. Otherwise a residual is unexplained, and the scope is
//     exactly the unexplained components: the action degrades. Otherwise the
//     result continues, matched when no change was applied.
func Classify(book *Book, changes []Change, inputID string, obs event.ReconciliationPayload) event.ReconciliationResultPayload {
	return Reconcile(book, changes, inputID, obs).Result
}

// Outcome is one reconciliation's result, and whether a journalled
// withdrawal was larger than the cash on hand before it.
type Outcome struct {
	Result event.ReconciliationResultPayload
	// Overdrawn is set when a journalled withdrawal applied takes the
	// expected cash below zero: IBKR refuses a withdrawal of more than the
	// account's cash, so the difference it leaves is named in the detail and
	// is never pending a reading (ADR 0019, amended 2026-10-21).
	Overdrawn bool
	// Differences is the body of an unexplained result's detail, the detail
	// without the lead-in that names its class; it is empty for any other
	// class. A pending cash read states it under its own class (ADR 0019,
	// amended 2026-10-21). It is not journalled.
	Differences string
}

// Reconcile is Classify, with the outcome's facts beside the result.
//
//   - A journalled deposit or withdrawal, or a journalled cost, is applied
//     to the cash alone when it is dated from the moment the book holds
//     transfers until (HeldUntil) and before the observation; a book that
//     states no cash ignores it. A cost dated before that moment is in the
//     book's cash already, as a transfer is, except a cost IBKR dates by day
//     alone on the day of a book stamped at its reading time, which counts
//     after it (countedFrom); a commission that is a journalled fill's own
//     is the fill's, never applied again (fillCommissions; ADR 0019,
//     amended 2026-12-04).
func Reconcile(book *Book, changes []Change, inputID string, obs event.ReconciliationPayload) Outcome {
	return classify(book, changes, inputID, obs, "unexplained: ", "; the book states no cash, so cash is not compared")
}

// comparisonFaults records why a reconciliation must halt and which residuals
// lack the evidence to show in its detail (ADR 0019, "Explain changes by
// causing events"). The journal's components remain available for audit.
type comparisonFaults struct {
	reasons []string
	stale   bool
	// noBaseline is a faulted book with no recorded anchor: it holds no
	// positions to compare, so no position residual is evidence.
	noBaseline bool
	cash       bool
	positions  map[string]bool
}

// skip records a change the book could not apply (ADR 0019, "Explained
// means"). Its instrument and the net cash total are unreliable even if
// later changes can be applied. A zero Cash can itself be a conversion fault.
func (f *comparisonFaults) skip(c Change, reason string) {
	f.reasons = append(f.reasons, reason)
	f.cash = true
	for _, id := range []string{c.InstrumentID, c.NewInstrumentID} {
		if id == "" {
			continue
		}
		if f.positions == nil {
			f.positions = make(map[string]bool)
		}
		f.positions[id] = true
	}
}

// classify is Reconcile, with leadIn opening the detail of an unexplained
// result and uncompared stating why cash is not compared when the book states
// none.
func classify(book *Book, changes []Change, inputID string, obs event.ReconciliationPayload, leadIn, uncompared string) Outcome {
	r := event.ReconciliationResultPayload{
		QuantityScale: obs.QuantityScale,
		AccountID:     obs.AccountID, ReconciliationID: obs.ReconciliationID, InputID: inputID, Components: []event.ReconciliationComponent{},
	}
	var faults comparisonFaults
	positionsRead := obs.Readable(event.ReconciliationComponentPositions)
	if !positionsRead {
		faults.reasons = append(faults.reasons, "the broker's positions could not be read")
	}
	if book == nil {
		faults.reasons = append(faults.reasons, "no account snapshot has been recorded, so the journal has no book to compare")
		return finish(r, faults, "", nil, leadIn, uncompared)
	}
	r.AnchorID = book.AnchorID
	if book.QuantityScale != obs.QuantityScale {
		faults.reasons = append(faults.reasons, "observation and book have different quantity scales")
		return finish(r, faults, "", nil, leadIn, uncompared)
	}
	if obs.AsOf.Before(book.AsOf) {
		faults.stale = true
		faults.reasons = append(faults.reasons, fmt.Sprintf("the observation as of %s precedes the book as of %s", stamp(obs.AsOf), stamp(book.AsOf)))
	}
	if book.Fault != "" {
		faults.cash = true
		faults.noBaseline = book.AnchorID == ""
		faults.reasons = append(faults.reasons, book.Fault)
	}
	cashRead := false
	if book.CashSet {
		r.CashCompared, r.Currency = true, book.Currency
		switch {
		case !obs.Readable(event.ReconciliationComponentCash):
			faults.reasons = append(faults.reasons, "the broker's total cash could not be read")
		case obs.Currency != book.Currency:
			faults.reasons = append(faults.reasons, fmt.Sprintf("the broker's cash is in %s; the book's is in %s", obs.Currency, book.Currency))
		default:
			cashRead = true
		}
	}
	observedCash := int64(0)
	if cashRead {
		var err error
		if observedCash, err = Cents(obs.TotalCash); err != nil {
			faults.reasons = append(faults.reasons, fmt.Sprintf("the broker's total cash: %v", err))
			cashRead = false
		}
	}

	expected := map[string]int64{}
	maps.Copy(expected, book.Positions)
	explained := map[string][]string{}
	cash, cashExplained := book.Cash, []string{}
	var parts cashParts
	// applied is every change whose cash was applied, in journal order: the
	// overdrawn test runs over it in time order (overdrawnIn).
	var applied []Change
	heldUntil, heldErr := time.Time{}, error(nil)
	matched := fillCommissions(changes)
	if cashRead && slices.ContainsFunc(changes, MovesCashAlone) {
		if heldUntil, heldErr = HeldUntil(*book); heldErr != nil {
			faults.cash = true
			faults.reasons = append(faults.reasons, heldErr.Error())
		}
	}
	for _, c := range changes {
		at := c.At.Truncate(time.Second)
		if MovesCashAlone(c) {
			// A transfer or a cost moves cash alone: it is applied only
			// when cash is compared, from the moment the book holds
			// transfers until; a reversed cost or a fill's own commission
			// moves nothing.
			if !cashRead || heldErr != nil || at.Before(countedFrom(c, heldUntil)) || !at.Before(obs.AsOf) ||
				matched[c.ID] || (c.Kind == ChangeCost && c.Cash == 0 && c.CashFault == "") {
				continue
			}
		} else if at.Before(book.AsOf) || !at.Before(obs.AsOf) {
			continue
		}
		switch {
		case c.Kind != ChangeFill && c.Kind != ChangeDividend && c.Kind != ChangeSplit && !MovesCashAlone(c):
			faults.skip(c, fmt.Sprintf("corporate action %s (%s of %s) is not one a target-weight book can apply", c.ID, c.Kind, c.InstrumentID))
			continue
		case r.CashCompared && c.Cash != 0 && c.Currency != "" && c.Currency != book.Currency:
			faults.skip(c, fmt.Sprintf("%s pays cash in %s; the book's is in %s", c.ID, c.Currency, book.Currency))
			continue
		}
		if cashRead && c.CashFault != "" {
			faults.skip(c, c.CashFault)
			continue
		}
		if MovesCashAlone(c) {
			next, err := addCents(cash, c.Cash)
			if err == nil {
				err = parts.add(c)
			}
			if err != nil {
				faults.skip(c, fmt.Sprintf("%s: the expected cash: %v", c.ID, err))
				continue
			}
			cash = next
			applied = append(applied, c)
			cashExplained = append(cashExplained, c.ID)
			continue
		}
		if c.Kind == ChangeFill && c.QuantityScale != book.QuantityScale {
			faults.skip(c, fmt.Sprintf("fill %s has quantity scale %d; book scale is %d", c.ID, c.QuantityScale, book.QuantityScale))
			continue
		}
		if c.Kind == ChangeSplit {
			c.QuantityScale = book.QuantityScale
		}
		nextShares, err := sharesAfter(expected[c.InstrumentID], c)
		if err != nil {
			faults.skip(c, fmt.Sprintf("%s: the expected shares of %s: %v", c.ID, c.InstrumentID, err))
			continue
		}
		nextCash := cash
		if cashRead {
			if nextCash, err = addCents(cash, c.Cash); err == nil {
				err = parts.add(c)
			}
			if err != nil {
				faults.skip(c, fmt.Sprintf("%s: the expected cash: %v", c.ID, err))
				continue
			}
		}
		expected[c.InstrumentID] = nextShares
		if c.Kind != ChangeDividend {
			explained[c.InstrumentID] = append(explained[c.InstrumentID], c.ID)
		}
		if cashRead && (c.Cash != 0 || c.Kind == ChangeFill) {
			cash = nextCash
			cashExplained = append(cashExplained, c.ID)
			applied = append(applied, c)
		}
	}
	overdrawn := overdrawnIn(book.Cash, applied)

	if cashRead {
		appendEntry(&r, &faults.reasons, event.ReconciliationComponent{
			Component: event.ReconciliationComponentCash, Book: book.Cash, Expected: cash, Observed: observedCash, Explanations: cashExplained,
		})
	}
	if positionsRead {
		observedQ := map[string]int64{}
		for _, p := range obs.Positions {
			observedQ[p.InstrumentID] = p.Quantity
		}
		ids := slices.Concat(slices.Collect(maps.Keys(expected)), slices.Collect(maps.Keys(observedQ)))
		slices.Sort(ids)
		for _, id := range slices.Compact(ids) {
			appendEntry(&r, &faults.reasons, event.ReconciliationComponent{
				Component: event.ReconciliationComponentPosition, InstrumentID: id,
				Book: book.Positions[id], Expected: expected[id], Observed: observedQ[id], Explanations: append([]string{}, explained[id]...),
			})
		}
	}
	return finish(r, faults, parts.String(book.Cash), overdrawn, leadIn, uncompared)
}

// overdrawnIn names each journalled withdrawal among applied, the changes
// whose cash a reconciliation applied, that takes the cash below zero,
// starting from book: IBKR refuses a withdrawal of more than the account's
// cash (ADR 0019, amended 2026-10-21). The cash is run in time order, not
// journal order, since the Flex reader may journal an earlier transfer after
// a later one; transfers of the same time run in IBKR's transaction ID
// order, as the reader writes them (adapter/ibkr/flex.py), and other changes
// of the same time before them, in journal order. A transfer stamped at the
// start of its New York day is one IBKR dated by day alone (the reader's
// stamp, adapter/ibkr/flex.py, Posting.dated_only), which is not when the
// cash moved: such a withdrawal runs after that day's other changes, as at
// the end of the session, so one the day's sells funded is no overdraft,
// and such a deposit keeps the start of its day, so it funds that day's
// withdrawals; a timed transfer keeps its time. The order is the test's
// alone: the cash compared is the same sum in any order.
func overdrawnIn(book int64, applied []Change) []string {
	ordered := slices.Clone(applied)
	slices.SortStableFunc(ordered, func(a, b Change) int {
		if c := overdrawnAt(a).Compare(overdrawnAt(b)); c != 0 {
			return c
		}
		return strings.Compare(a.TransactionID, b.TransactionID)
	})
	var overdrawn []string
	cash := book
	for _, c := range ordered {
		next, err := addCents(cash, c.Cash)
		if err != nil {
			// The journal-order sum fitted; one that does not in time
			// order says nothing about a withdrawal.
			return overdrawn
		}
		if c.Kind == ChangeCashMovement && c.Cash < 0 && next < 0 {
			overdrawn = append(overdrawn, fmt.Sprintf("withdrawal %s of %s is more than the cash on hand before it, %s, which IBKR refuses", c.ID, formatWithdrawal(c.Cash), event.FormatCents(cash)))
		}
		cash = next
	}
	return overdrawn
}

// formatWithdrawal prints a withdrawal's negative cents as the size of the
// cash it takes, in dollars. It splits before negating, so math.MinInt64,
// whose negation overflows back to itself, prints its true size rather than
// a negative amount (docs/manual/reconciliation.md, the "withdrawal ... which
// IBKR refuses" row). Every other withdrawal prints exactly as
// event.FormatCents of its negation, as the journalled Detail has always
// read (ADR 0016).
func formatWithdrawal(cash int64) string {
	return fmt.Sprintf("%d.%02d", -(cash / 100), -(cash % 100))
}

// overdrawnAt is when c runs in the overdrawn test: its time to the second,
// except that a withdrawal dated by day alone, stamped at the start of its
// New York day, runs at the start of the next one, after every change of its
// own day (overdrawnIn). A deposit dated by day alone keeps the start of its
// day: it only adds cash, so counting it early gives the account the benefit
// of the doubt.
func overdrawnAt(c Change) time.Time {
	at := c.At.Truncate(time.Second)
	if c.Kind != ChangeCashMovement || c.Cash >= 0 || !datedByDayAlone(at) {
		return at
	}
	y, m, d := at.In(nysecalendar.NewYork).Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, nysecalendar.NewYork)
}

// appendEntry completes c's residual and whether it is explained, and adds it
// to r; a residual that does not fit an int64 is an unverifiable reason
// instead.
func appendEntry(r *event.ReconciliationResultPayload, reasons *[]string, c event.ReconciliationComponent) {
	residual, err := subCents(c.Observed, c.Expected)
	if err != nil {
		*reasons = append(*reasons, fmt.Sprintf("the %s residual: %v", c.Component, err))
		return
	}
	c.Residual, c.Explained = residual, residual == 0
	r.Components = append(r.Components, c)
}

// cashParts are the journalled parts of the expected cash, in whole cents.
type cashParts struct {
	fills, commissions, dividends, inLieu, transfers, costs int64
	// transferred is set once a transfer is counted, and costed once a cost
	// is, so a result with neither states the terms it always has.
	transferred, costed bool
}

// add counts c in its part; it is an error, leaving p unchanged, when a part
// no longer fits an int64.
func (p *cashParts) add(c Change) error {
	next := *p
	var err error
	switch c.Kind {
	case ChangeFill:
		var value int64
		if value, err = addCents(c.Cash, c.Commission); err == nil {
			if next.fills, err = addCents(next.fills, value); err == nil {
				next.commissions, err = subCents(next.commissions, c.Commission)
			}
		}
	case ChangeDividend:
		next.dividends, err = addCents(next.dividends, c.Cash)
	case ChangeSplit:
		next.inLieu, err = addCents(next.inLieu, c.Cash)
	case ChangeCashMovement:
		next.transfers, err = addCents(next.transfers, c.Cash)
		next.transferred = true
	case ChangeCost:
		next.costs, err = addCents(next.costs, c.Cash)
		next.costed = true
	}
	if err == nil {
		*p = next
	}
	return err
}

// String states the book's cash and each part, the terms the expected cash
// sums.
func (p cashParts) String(book int64) string {
	s := fmt.Sprintf("book %s, fills %s, commissions %s, dividends %s, cash in lieu %s",
		event.FormatCents(book), event.FormatCents(p.fills), event.FormatCents(p.commissions), event.FormatCents(p.dividends), event.FormatCents(p.inLieu))
	if p.transferred {
		s += ", deposits and withdrawals " + event.FormatCents(p.transfers)
	}
	if p.costed {
		s += ", broker interest, fees and commission adjustments " + event.FormatCents(p.costs)
	}
	return s
}

// netCashLimit accompanies every reported cash residual (ADR 0019,
// "Explained means").
const netCashLimit = "; cash is compared as one net total, IBKR's TotalCashValue, so unjournalled cash activities that offset one another are not detected"

// finish classifies r from its components and the unverifiable reasons, and
// states its detail; parts states the expected cash's journalled parts,
// overdrawn each withdrawal larger than the cash before it, leadIn the opening
// of an unexplained detail, and uncompared why cash is not compared when it is
// not. An unexplained outcome carries the detail's body apart from leadIn
// (Outcome.Differences).
func finish(r event.ReconciliationResultPayload, faults comparisonFaults, parts string, overdrawn []string, leadIn, uncompared string) Outcome {
	// differences is the unverifiable detail's form, quantities as shares;
	// recorded is the form unexplained results were journalled in, integer
	// ticks, kept so shadow replay under one rules version reproduces it
	// byte for byte (ADR 0016).
	var differences, recorded []string
	events := map[string]bool{}
	for _, c := range r.Components {
		for _, id := range c.Explanations {
			events[id] = true
		}
		switch {
		case c.Explained || faults.stale || faults.noBaseline || faults.positions[c.InstrumentID]:
		case c.Component == event.ReconciliationComponentCash:
			if faults.cash {
				continue
			}
			r.ScopeCashComponents = append(r.ScopeCashComponents, c.Component)
			difference := fmt.Sprintf("total cash: %s, expected %s %s, broker %s (residual %s)", parts, event.FormatCents(c.Expected), r.Currency, event.FormatCents(c.Observed), event.FormatCents(c.Residual))
			for _, o := range overdrawn {
				difference += "; " + o
			}
			differences = append(differences, difference)
			recorded = append(recorded, difference)
		default:
			r.ScopeInstrumentIDs = append(r.ScopeInstrumentIDs, c.InstrumentID)
			residual := event.FormatQuantity(c.Residual, r.QuantityScale)
			if c.Residual > 0 {
				residual = "+" + residual
			}
			differences = append(differences, fmt.Sprintf("%s: book %s, expected %s, broker %s (residual %s)", c.InstrumentID,
				event.FormatQuantity(c.Book, r.QuantityScale), event.FormatQuantity(c.Expected, r.QuantityScale),
				event.FormatQuantity(c.Observed, r.QuantityScale), residual))
			recorded = append(recorded, fmt.Sprintf("%s: book %d, expected %d, broker %d (residual %+d)", c.InstrumentID, c.Book, c.Expected, c.Observed, c.Residual))
		}
	}
	cash := netCashLimit
	if !r.CashCompared {
		cash = uncompared
	}
	switch {
	case len(faults.reasons) > 0:
		r.Classification, r.Action, r.Unverifiable = event.ReconciliationUnverifiable, event.ReconciliationActionHalt, faults.reasons
		r.Detail = "unverifiable: " + strings.Join(slices.Concat(faults.reasons, differences), "; ")
		if len(r.ScopeCashComponents) > 0 {
			r.Detail += netCashLimit
		}
		r.ScopeInstrumentIDs, r.ScopeCashComponents = nil, nil
	case len(differences) > 0:
		r.Classification, r.Action = event.ReconciliationUnexplained, event.ReconciliationActionDegrade
		body := strings.Join(recorded, "; ") + cash
		r.Detail = leadIn + body
		return Outcome{Result: r, Overdrawn: len(overdrawn) > 0, Differences: body}
	case len(events) > 0:
		r.Classification, r.Action = event.ReconciliationExplained, event.ReconciliationActionContinue
		r.Detail = fmt.Sprintf("explained by %d journalled event(s) since the book %s%s", len(events), r.AnchorID, cash)
	default:
		r.Classification, r.Action = event.ReconciliationMatched, event.ReconciliationActionContinue
		r.Detail = "matched the book " + r.AnchorID + cash
	}
	return Outcome{Result: r}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
