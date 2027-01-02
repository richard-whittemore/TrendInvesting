package targetweight

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// boostBasis is an accepted snapshot as its own input states it: the
// figures a book entry publishes, never the gate's rounded cents
// (ADR 0030 §2, the daily and gate bases).
type boostBasis struct {
	in   event.Envelope
	p    event.AccountCashSnapshotPayload
	cash bool // version 4: the input states total cash
}

// boostReading keeps the stated currency even when decoding missing or
// null cash clears it (ADR 0030 §2, the daily basis, and ADR 0019,
// "An unavailable balance is not zero").
type boostReading struct {
	read     bool
	cash     float64
	currency string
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
	reading  *boostReading
	readings map[string]boostReading
	// startingBook is whether the opening was an accepted owner's book.
	startingBook bool
	cash         func(event.Envelope, event.ReconciliationPayload) (boostReading, error)
}

// newBoostBook starts one run with no observed pair (ADR 0030 §§2, 4).
func newBoostBook(h *Handler) *boostBook {
	return &boostBook{h: h, seen: map[string]string{}, readings: map[string]boostReading{}, cash: boostComparisonCash}
}

// boostPairOf is the reconciliation input ID that pairs with snapshot id:
// only a final :account.snapshot suffix is replaced (ADR 0030 §2, the
// daily basis, and docs/manual/restart.md, "Resuming after a crash").
func boostPairOf(id string) (string, bool) {
	suffix := ":" + event.AccountSnapshotEventType
	if !strings.HasSuffix(id, suffix) {
		return "", false
	}
	return strings.TrimSuffix(id, event.AccountSnapshotEventType) + event.ReconciliationEventType, true
}

// pairsBasis keeps the remembered reading and the daily replacement tied
// to the same accepted snapshot (ADR 0030 §2, the daily basis).
func (b *boostBook) pairsBasis(id string) bool {
	if b.basis == nil {
		return false
	}
	mate, ok := boostPairOf(b.basis.in.ID)
	return ok && mate == id
}

// boostCompletePair checks a stated currency against the snapshot that
// supplies the daily currency, whichever arrived last (ADR 0030 §2).
// Listed unreadable cash states no currency (adapter/ibkr/book_basis.py).
func boostCompletePair(basis *boostBasis, reading boostReading) (*boostReading, error) {
	if reading.currency != "" && reading.currency != basis.p.Currency {
		mate, _ := boostPairOf(basis.in.ID)
		return nil, fmt.Errorf("reconciliation %s states cash in %s; its snapshot %s states %s", mate, reading.currency, basis.in.ID, basis.p.Currency)
	}
	return &reading, nil
}

// observe tracks the latest snapshot and its daily pair (ADR 0030 §2).
// It checks readings at their recorded version (ADR 0015). A refused
// snapshot moves only latestSnapshotID and never supplies a basis.
// A different input type under the paired ID contradicts the log's evidence.
func (b *boostBook) observe(r StateResult) error {
	in := r.Input
	b.seen[in.ID] = in.Type
	switch in.Type {
	case event.AccountSnapshotEventType:
		b.latestSnapshotID = in.ID
		// A refusal keeps the raw payload. Check cash and null scales
		// first (ADR 0030 §2, fail closed). Cash requires bounded numbers
		// that read back exactly as zero or normal float64s. Other bounded
		// numbers need only read back exactly through exact_loads.
		if r.Err != nil {
			if err := boostSnapshotNumbers(in); err != nil {
				return err
			}
			if err := boostNullScale(in.Payload); err != nil {
				return fmt.Errorf("snapshot %s: %w", in.ID, err)
			}
			if err := boostRefusedNumbers(in.Payload); err != nil {
				return fmt.Errorf("snapshot %s: %w", in.ID, err)
			}
		}
		if r.Err == nil {
			// ADR 0025's 2026-12-15 identity note exempts recorded inputs
			// from the socket check. The writer independently requires
			// this run's adapter for both book inputs (ADR 0030 §2,
			// docs/manual/engine.md, "The book section").
			if in.Source != b.h.cfg.Adapter {
				return fmt.Errorf("snapshot %s names source %q, not this run's adapter %q", in.ID, in.Source, b.h.cfg.Adapter)
			}
			basis, err := readBoostBasis(in)
			if err != nil {
				return err
			}
			b.basis, b.reading = &basis, nil
			if mate, ok := boostPairOf(in.ID); ok {
				if cash, ok := b.readings[mate]; ok {
					b.reading, err = boostCompletePair(b.basis, cash)
					if err != nil {
						return err
					}
				}
			}
		}
	case event.ReconciliationEventType:
		if b.cash == nil {
			return errors.New("cannot read Boost reconciliation cash in this build")
		}
		if in.Source != b.h.cfg.Adapter {
			return fmt.Errorf("reconciliation %s names source %q, not this run's adapter %q", in.ID, in.Source, b.h.cfg.Adapter)
		}
		// ReconciliationPayload decodes total_cash as float64, even
		// when the reading is listed as unavailable (ADR 0019).
		var raw struct {
			TotalCash json.RawMessage `json:"total_cash"`
		}
		if err := json.Unmarshal(in.Payload, &raw); err != nil {
			return fmt.Errorf("reconciliation %s: %w", in.ID, err)
		}
		if err := boostNumberBounds(raw.TotalCash); err != nil {
			return fmt.Errorf("reconciliation %s total cash: %w", in.ID, err)
		}
		if err := boostNullScale(in.Payload); err != nil {
			return fmt.Errorf("reconciliation %s: %w", in.ID, err)
		}
		var p event.ReconciliationPayload
		if err := json.Unmarshal(in.Payload, &p); err != nil {
			return fmt.Errorf("reconciliation %s: %w", in.ID, err)
		}
		if p.AccountID != b.h.cfg.AccountID {
			return fmt.Errorf("reconciliation %s: input account_id %s is not the account %s the approval names", in.ID, p.AccountID, b.h.cfg.AccountID)
		}
		cash, err := b.cash(in, p)
		if err != nil {
			return fmt.Errorf("reconciliation %s total cash: %w", in.ID, err)
		}
		if err := p.ValidateSchema(in.SchemaVersion); err != nil {
			return fmt.Errorf("reconciliation %s: %w", in.ID, err)
		}
		b.readings[in.ID] = cash
		if b.pairsBasis(in.ID) {
			b.reading, err = boostCompletePair(b.basis, cash)
			if err != nil {
				return err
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

// boostComparisonCash checks the original members against the decoded
// reading at the input's version (ADR 0015, ADR 0030 §2 and
// adapter/ibkr/book_basis.py, _cash). Missing or null cash is unreadable.
// Only an explicit listing permits an empty currency.
func boostComparisonCash(in event.Envelope, p event.ReconciliationPayload) (boostReading, error) {
	if err := event.RefuseRewrittenText(in.Payload); err != nil {
		return boostReading{}, err
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(in.Payload, &m) != nil || m == nil {
		return boostReading{}, errors.New("not an object")
	}
	for _, name := range []string{"total_cash", "unreadable", "currency"} {
		for key := range m {
			if key != name && strings.EqualFold(key, name) {
				if name == "unreadable" {
					return boostReading{}, errors.New("invalid unreadable list")
				}
				return boostReading{}, fmt.Errorf("ambiguous %s", name)
			}
		}
	}
	var list []string
	if json.Unmarshal(m["unreadable"], &list) != nil || list == nil {
		return boostReading{}, errors.New("invalid unreadable list")
	}
	const positions, cash = event.ReconciliationComponentPositions, event.ReconciliationComponentCash
	listed := slices.Contains(list, cash)
	if len(list) > 0 && !slices.Equal(list, []string{positions}) && !slices.Equal(list, []string{cash}) && !slices.Equal(list, []string{positions, cash}) {
		return boostReading{}, errors.New("invalid unreadable list")
	}
	token := m["total_cash"]
	stated := token != nil && !bytes.Equal(token, []byte("null"))
	var amount float64
	if stated {
		var err error
		amount, err = boostExactNumber(token)
		if err != nil {
			return boostReading{}, err
		}
	}
	// Both signs are unset (adapter/ibkr/values.py, is_unset_figure).
	if math.Abs(amount) >= 1.7e308 {
		return boostReading{}, errors.New("is IBKR's unset marker")
	}
	var currency *string
	switch {
	case m["currency"] == nil:
		return boostReading{}, errors.New("missing currency")
	case json.Unmarshal(m["currency"], &currency) != nil || currency == nil:
		return boostReading{}, errors.New("currency not text")
	case *currency == "" && !listed:
		return boostReading{}, errors.New("empty currency")
	case *currency != "" && *currency != "USD":
		return boostReading{}, fmt.Errorf("currency '%s'", *currency)
	case listed && (*currency != "" || amount != 0):
		return boostReading{}, errors.New("listed unreadable with a value")
	}
	read := stated && !listed
	decodedCurrency := *currency
	if !read {
		decodedCurrency = ""
	}
	if !stated && !listed {
		list = append(list, cash)
	}
	if !slices.Equal(p.Unreadable, list) || p.Currency != decodedCurrency || math.Float64bits(p.TotalCash) != math.Float64bits(amount) {
		return boostReading{}, errors.New("decoded cash disagrees with the stated reading")
	}
	return boostReading{read: read, cash: amount, currency: *currency}, nil
}

// readBoostBasis decodes an accepted snapshot at the version it arrived at
// (ADR 0015). It first refuses evidence it could only state altered: text
// the decoder would rewrite, a missing or null positions member (which
// would read as no holdings), a cutoff or cash member absent under its
// exact name, a fractional-second cutoff, a cash figure whose float is
// not the figure stated and a null quantity scale (ADR 0030 §2; ADR 0015,
// fail closed).
func readBoostBasis(in event.Envelope) (boostBasis, error) {
	if err := event.RefuseRewrittenText(in.Payload); err != nil {
		return boostBasis{}, fmt.Errorf("snapshot %s: %w", in.ID, err)
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(in.Payload, &members) != nil || !bytes.HasPrefix(bytes.TrimSpace(members["positions"]), []byte("[")) {
		return boostBasis{}, fmt.Errorf("snapshot %s states no positions array", in.ID)
	}
	// The cutoff and the cash are published as the input wrote them, so
	// each must be its exact member: the decoder folds a key's ASCII case
	// and drops a fraction beyond nanoseconds, which would publish a value
	// the input never stated.
	if err := boostWholeSecondCutoff(members["as_of"]); err != nil {
		return boostBasis{}, fmt.Errorf("snapshot %s as_of: %w", in.ID, err)
	}
	if err := boostSnapshotNumbers(in); err != nil {
		return boostBasis{}, err
	}
	if err := boostNullScale(in.Payload); err != nil {
		return boostBasis{}, fmt.Errorf("snapshot %s: %w", in.ID, err)
	}
	if in.SchemaVersion == event.AccountSnapshotCashVersion {
		token, ok := members["total_cash"]
		if !ok {
			return boostBasis{}, fmt.Errorf("snapshot %s states no total cash", in.ID)
		}
		if _, err := boostExactNumber(token); err != nil {
			return boostBasis{}, fmt.Errorf("snapshot %s total cash: %w", in.ID, err)
		}
		p, err := decodeInput[event.AccountCashSnapshotPayload](in, event.AccountSnapshotCashVersion)
		return boostBasis{in: in, p: p, cash: true}, err
	}
	p, err := decodeVersions[event.AccountPositionsSnapshotPayload](in, boostSnapshotVersions)
	return boostBasis{in: in, p: event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: p}}, err
}

// boostWholeSecondCutoff refuses an as_of member that is absent, not a
// string, or carries a nonzero fraction of a second: the gate orders by the
// whole second IBKR stamps, and the decoder would truncate a fraction
// finer than a nanosecond to a whole second the input never stated
// (ADR 0015, fail closed; ADR 0030 §2).
func boostWholeSecondCutoff(token json.RawMessage) error {
	var text string
	if token == nil || json.Unmarshal(token, &text) != nil {
		return errors.New("is not stated as a string")
	}
	if i := strings.IndexAny(text, ".,"); i >= 0 {
		if rest := strings.TrimLeft(text[i+1:], "0"); rest != "" && rest[0] >= '1' && rest[0] <= '9' {
			return fmt.Errorf("%q is not a whole second", text)
		}
	}
	return nil
}

// boostSnapshotNumbers checks snapshot figures in the order specified
// in docs/manual/engine.md, "The book section".
func boostSnapshotNumbers(in event.Envelope) error {
	return boostInputNumbers(in, "snapshot", "net_liquidation", "settled_cash", "total_cash")
}

// boostInputNumbers requires each stated, non-null figure under any
// folded key the versioned decoder reads to be a number within the
// 64-byte and exponent bounds whose float64 is zero or normal and reads
// back exactly. The adapter's exact_loads checks even refused inputs.
// Strings, booleans and subnormals stop the writer even when exact_loads
// could read them (ADR 0019; ADR 0030 §2, fail closed;
// docs/manual/engine.md, "The book section"). Missing and null figures
// and a payload that is not an object are left to the versioned decoder
// (ADR 0015). Figures and keys are checked in a fixed order, so the same
// input always gives the same error.
func boostInputNumbers(in event.Envelope, kind string, names ...string) error {
	// A payload that is not an object leaves members empty.
	var members map[string]json.RawMessage
	if json.Unmarshal(in.Payload, &members) != nil {
		members = nil
	}
	keys := slices.Sorted(maps.Keys(members))
	for _, name := range names {
		for _, key := range keys {
			token := members[key]
			if !strings.EqualFold(key, name) || bytes.Equal(token, []byte("null")) {
				continue
			}
			if _, err := boostExactNumber(token); err != nil {
				return fmt.Errorf("%s %s %s: %w", kind, in.ID, strings.ReplaceAll(name, "_", " "), err)
			}
		}
	}
	return nil
}

// boostMaxRefusedDepth leaves room for the log line, record, envelope and
// float callback on CPython's stack (docs/manual/engine.md, "The book section").
const boostMaxRefusedDepth = 512

// boostRefusedNumbers checks nesting and every number the adapter's exact_loads will
// read in a refused snapshot (ADR 0019, docs/manual/engine.md, "The book section").
// Walk tokens in document order to see every copy of a repeated key.
// The payload must be one JSON value but need not be an object.
func boostRefusedNumbers(payload json.RawMessage) error {
	if !utf8.Valid(payload) || !json.Valid(payload) {
		return errors.New("payload: invalid JSON")
	}
	d := json.NewDecoder(bytes.NewReader(payload))
	d.UseNumber()
	return boostWalkNumbers(d, nil)
}

// boostWalkNumbers consumes one value, bounding nesting and checking
// numeric tokens in document order (ADR 0019). Callers must enable
// UseNumber on d and supply one path segment per open object or array.
func boostWalkNumbers(d *json.Decoder, path []string) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch v := token.(type) {
	case json.Number:
		// Python reads integers exactly. Only decimal points and
		// exponents send a number through engine_log._exact_float.
		text := v.String()
		err = boostNumberBounds(json.RawMessage(text))
		if err == nil && strings.ContainsAny(text, ".eE") {
			_, err = boostExactFloat(text, false)
		}
		if err != nil {
			return fmt.Errorf("%q: %w", boostNumberPath(path), err)
		}
	case json.Delim:
		if len(path) >= boostMaxRefusedDepth {
			return fmt.Errorf("payload nesting exceeds %d levels", boostMaxRefusedDepth)
		}
		for i := 0; d.More(); i++ {
			var part string
			if v == '{' {
				key, err := d.Token()
				if err != nil {
					return err
				}
				part = "." + event.KeyPathName(key.(string))
			} else {
				part = fmt.Sprintf("[%d]", i)
			}
			if err := boostWalkNumbers(d, append(path, part)); err != nil {
				return err
			}
		}
		_, err = d.Token() // closing delimiter
	}
	return err
}

// boostNumberPath joins the innermost safe segments only on failure,
// as WalkKeys does (ADR 0027, "How it is read"). An empty path names the payload.
func boostNumberPath(path []string) string {
	if len(path) > event.MaxKeyPathSegments {
		tail := path[len(path)-event.MaxKeyPathSegments:]
		return "..." + strings.TrimPrefix(strings.Join(tail, ""), ".")
	}
	return "payload" + strings.Join(path, "")
}

// boostNullScale refuses an explicit null quantity_scale under any folded
// key: the int64 decoder would read it as the whole-share scale zero, a
// scale the input never stated, and adapter/ibkr/quantities.py refuses it
// (ADR 0015, fail closed). An omitted legacy scale is left to the decoder.
func boostNullScale(payload json.RawMessage) error {
	var members map[string]json.RawMessage
	if json.Unmarshal(payload, &members) != nil {
		members = nil
	}
	for key, token := range members {
		if strings.EqualFold(key, "quantity_scale") && bytes.Equal(bytes.TrimSpace(token), []byte("null")) {
			return errors.New("states a null quantity scale")
		}
	}
	return nil
}

// adapter/ibkr/relay.py reads through adapter/marketdata/engine_log.py
// exact_loads. Its Decimal constructor uses 64-bit CPython _decimal's
// MAX_EMAX and MIN_ETINY, even for zero.
const (
	boostMaxEmax        = 999999999999999999
	boostMinEtiny       = -1999999999999999997
	boostMaxNumberBytes = 64
)

// boostNumberBounds limits work before float or rational conversion and
// checks the written exponent less the fractional digit count against the
// adapter's range (docs/manual/engine.md, "The book section"). Missing
// and null readings are left to the versioned decoder (ADR 0015).
func boostNumberBounds(token json.RawMessage) error {
	if len(token) > boostMaxNumberBytes {
		return fmt.Errorf("number exceeds %d bytes", boostMaxNumberBytes)
	}
	text := string(token)
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		exp, err := strconv.ParseInt(text[i+1:], 10, 64)
		_, fraction, _ := strings.Cut(text[:i], ".")
		digits := int64(len(fraction))
		// Check the lower bound before subtracting to avoid int64 underflow.
		if err != nil || exp < boostMinEtiny+digits || exp-digits > boostMaxEmax {
			return errors.New("is not a number the adapter can read exactly")
		}
	}
	return nil
}

// boostExactNumber returns a bounded cash or price figure only if the float
// reads back as the stated decimal and is zero or normal (ADR 0030 §2, ADR 0019 and
// docs/manual/ibkr-adapter.md, "The book basis"). Explicit zero and
// fractional cents stay. The gate checks IBKR's unset marker separately.
func boostExactNumber(token json.RawMessage) (float64, error) {
	if err := boostNumberBounds(token); err != nil {
		return 0, err
	}
	return boostExactFloat(string(token), true)
}

// boostExactFloat compares a number already checked by boostNumberBounds
// with the shortest decimal that reads back to its float64 (ADR 0019).
// The adapter accepts exact subnormals, but the cash rule excludes them.
func boostExactFloat(text string, cash bool) (float64, error) {
	// ParseFloat("1e-400", 64) returns zero without an error. Comparing
	// the exact decimals below distinguishes that underflow from zero.
	v, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, errors.New("not a number representable as float64")
	}
	if cash && v != 0 && math.Abs(v) < 0x1p-1022 {
		return 0, errors.New("is unreadable")
	}
	stated, ok := new(big.Rat).SetString(text)
	read, ok2 := new(big.Rat).SetString(strconv.FormatFloat(v, 'g', -1, 64))
	if !ok || !ok2 || stated.Cmp(read) != 0 {
		return 0, errors.New("does not read back as the figure stated")
	}
	return v, nil
}

// boostSnapshotBook is the entry basis states for its holdings, cutoff and
// currency, with no cash (ADR 0030 §2, the book section's fields).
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
func boostDailyBook(basis *boostBasis, reading *boostReading) event.StateBook {
	b := boostSnapshotBook("daily", basis)
	if mate, ok := boostPairOf(basis.in.ID); ok && reading != nil {
		b.ReconciliationInputID = new(mate)
		if reading.read {
			b.TotalCashRead, b.TotalCash = true, new(reading.cash)
		}
	}
	return b
}

// boostGateBook states the gate's current book, checked against the
// accepted input by its anchor and every figure. Its total cash is the input's dollar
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

// hasCumulativeBasis reports whether the chain has a basis independent of
// the daily pair (ADR 0030 §2, cumulative unexplained cash). A verified
// reconciliation cannot commit in this slice, so only an accepted starting
// book supplies one, in any trading mode.
func (b *boostBook) hasCumulativeBasis() bool {
	return b.startingBook
}

// write states the opening books, both snapshot entries or just the daily
// pair a reconciliation completes (ADR 0030 §2). A refused snapshot and
// other inputs restate nothing.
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
	if in.Type == event.ReconciliationEventType {
		return b.writeReconciliation(r, p)
	}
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
		// The writer cannot state the latest refused snapshot's daily
		// basis, even if its mate arrived (ADR 0030 §2). An older pair
		// cannot stand for it, even with unavailable cash. The owner's
		// starting book is not a snapshot pair.
		if b.basis != nil && b.reading != nil {
			return fmt.Errorf("the latest snapshot %s is refused, but the stated daily pair is complete", in.ID)
		}
		return nil
	}
	if !b.hasCumulativeBasis() || !b.basis.cash {
		return fmt.Errorf("cannot state the Boost cumulative basis for snapshot %s: its reconciliation boundary is not built", in.ID)
	}
	gate, err := boostGateBook(b.h, b.basis)
	if err != nil {
		return err
	}
	p.Book = []event.StateBook{boostDailyBook(b.basis, b.reading), gate}
	return nil
}

// boostOwnResult decodes the input and result at their recorded versions
// (ADR 0015) and checks the group against the input and gate before routing
// it (ADR 0030 §2 and internal/restart/endstate.go, inGroup).
// Settlements share the result type and reserve an ID marker
// (ADR 0019, amended 2026-10-21).
func (b *boostBook) boostOwnResult(r StateResult) (event.ReconciliationResultPayload, error) {
	var result event.ReconciliationResultPayload
	id := r.Input.ID
	if r.Err != nil {
		return result, fmt.Errorf("reconciliation %s arrives refused", id)
	}
	for _, d := range r.Decisions {
		switch d.Type {
		case event.ReconciliationResultEventType:
		case event.EngineStateEventType:
			return result, fmt.Errorf("reconciliation %s carries %s, unexpected with Normal standing", id, d.Type)
		default:
			return result, fmt.Errorf("reconciliation %s carries unexpected decision %s", id, d.Type)
		}
	}
	for _, d := range r.Decisions {
		if strings.Contains(d.ID, ":pending-cash:") {
			return result, fmt.Errorf("reconciliation %s carries a settlement, unexpected in this slice", id)
		}
	}
	for _, d := range r.Decisions {
		if err := event.RefuseAmbiguousPayload(d.Type, d.Payload); err != nil {
			return result, fmt.Errorf("reconciliation %s has an unreadable own result: %w", id, err)
		}
		p, err := decodeVersions[event.ReconciliationResultPayload](d, event.ReconciliationResultVersions())
		if err != nil {
			return result, fmt.Errorf("reconciliation %s has an unreadable own result", id)
		}
		// replay.Stamp supplies the cause after construction. Use the
		// same cause on a copy without erasing a contradictory one.
		if d.CausationID == "" {
			d.CausationID = id
		}
		if d.CausationID != id {
			return result, fmt.Errorf("reconciliation %s: its causation %s is not its group's input %s", id, d.CausationID, id)
		}
		if p.AccountID != b.h.cfg.AccountID {
			return result, fmt.Errorf("reconciliation %s: its account_id %s is not the account %s the approval names", id, p.AccountID, b.h.cfg.AccountID)
		}
		if p.InputID != id {
			if b.seen[p.InputID] == event.AccountSnapshotEventType {
				return result, fmt.Errorf("a holdings check of snapshot %s stands in reconciliation %s's group", p.InputID, id)
			}
			return result, fmt.Errorf("reconciliation %s: it names input %s, not its group's %s", id, p.InputID, id)
		}
		if want := "reconciliation-result:" + p.AccountID + ":" + id; d.ID != want {
			return result, fmt.Errorf("reconciliation %s: its ID is not %s", id, want)
		}
		result = p
	}
	if len(r.Decisions) != 1 {
		return result, fmt.Errorf("reconciliation %s has no single own result this slice can state", id)
	}
	in, err := decodeVersions[event.ReconciliationPayload](r.Input, event.ReconciliationVersions())
	if err != nil {
		return result, err
	}
	if result.ReconciliationID != in.ReconciliationID {
		return result, fmt.Errorf("reconciliation %s: its reconciliation ID %s is not its input's %s", id, result.ReconciliationID, in.ReconciliationID)
	}
	g, ok := b.h.gate.BookSnapshot()
	switch {
	case !ok:
		return result, fmt.Errorf("reconciliation %s has no gate book", id)
	case result.AnchorID != g.AnchorID:
		return result, fmt.Errorf("reconciliation %s: its anchor %s is not the gate's %s", id, result.AnchorID, g.AnchorID)
	case result.CashCompared != g.CashSet:
		return result, fmt.Errorf("reconciliation %s: cash_compared disagrees with the gate", id)
	case g.CashSet && result.Currency != g.Currency:
		return result, fmt.Errorf("reconciliation %s: its currency %s is not the gate's %s", id, result.Currency, g.Currency)
	}
	// ValidateSchema already requires an empty currency without cash.
	return result, nil
}

// writeReconciliation stops before changing the cumulative basis or
// pending cash (ADR 0030 §2). Only a matched holdings comparison can
// complete a daily pair without moving either.
func (b *boostBook) writeReconciliation(r StateResult, p *event.AccountStatePayload) error {
	id := r.Input.ID
	result, err := b.boostOwnResult(r)
	if err != nil {
		return err
	}
	switch result.Classification {
	case event.ReconciliationPendingCashRead:
		return fmt.Errorf("cannot state Boost pending cash for reconciliation %s until slice 1b-6b", id)
	case event.ReconciliationMatched, event.ReconciliationExplained:
		if result.CashCompared {
			return fmt.Errorf("cannot state the Boost cumulative basis for reconciliation %s until slice 1b-6b", id)
		}
		// Without cash the refusal is conservative: an explained result
		// may depend on fills, or other explanations, whose window the
		// daily pair cannot state yet (ADR 0030 §2, "For both comparisons
		// take fills committed after the basis").
		if result.Classification == event.ReconciliationExplained {
			return fmt.Errorf("cannot state the Boost daily basis for reconciliation %s: its fill window is not built", id)
		}
	default:
		return fmt.Errorf("reconciliation %s is %s, unexpected with Normal standing", id, result.Classification)
	}
	if !b.pairsBasis(id) {
		return nil
	}
	// Mirror write's stop when the refusal arrives first (ADR 0030 §2).
	// Even a readable mate cannot make the latest refused snapshot an
	// accepted daily basis.
	if latest := b.latestSnapshotID; latest != b.basis.in.ID {
		return fmt.Errorf("reconciliation %s pairs snapshot %s, but the latest snapshot %s is refused", id, b.basis.in.ID, latest)
	}
	p.Book = []event.StateBook{boostDailyBook(b.basis, b.reading)}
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
