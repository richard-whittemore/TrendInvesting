package parity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
)

// The logging templates' payload formats
// (research/edge-search/momentum/parity_log.py and
// research/edge-search/boost/parity_log.py). Numbers are written with
// Python's repr, the shortest string that round-trips, so they decode to
// the very float64 QuantConnect held.

// The required scalars, and the values of weights and short, are pointers,
// so a field or value that is missing or null is refused rather than read
// as zero.
type momentumPayload struct {
	Month     *string               `json:"month"`
	RiskOff   *bool                 `json:"risk_off"`
	SPYClose  *float64              `json:"spy_close"`
	SPYMean   *float64              `json:"spy_mean"`
	SPYCloses *int                  `json:"spy_n"`
	Members   *int                  `json:"members"`
	Scored    *int                  `json:"scored"`
	Index     []string              `json:"index"`
	Ranked    [][]json.RawMessage   `json:"ranked"`
	Weights   map[string]*float64   `json:"weights"`
	Short     orderedCounts         `json:"short"`
	Closes    map[string][]*float64 `json:"closes"`
}

// DecodeMomentum decodes one logged month, refusing an unknown field, a
// required field missing or null, a null weight or close count, a short name
// listed twice, a ranked row that is not [ticker, score, volatility, sector
// or null, mark], an empty ticker and an unknown mark.
func DecodeMomentum(raw []byte) (MomentumMonth, error) {
	var p momentumPayload
	if err := strictDecode(raw, &p); err != nil {
		return MomentumMonth{}, err
	}
	if p.Month == nil || *p.Month == "" {
		return MomentumMonth{}, errors.New("parity: momentum payload has no month")
	}
	for _, f := range []struct {
		name    string
		present bool
	}{
		{"risk_off", p.RiskOff != nil}, {"spy_close", p.SPYClose != nil}, {"spy_mean", p.SPYMean != nil},
		{"spy_n", p.SPYCloses != nil}, {"members", p.Members != nil}, {"scored", p.Scored != nil},
		{"weights", p.Weights != nil}, {"short", p.Short.counts != nil},
	} {
		if !f.present {
			return MomentumMonth{}, fmt.Errorf("parity: %s: %s missing or null", *p.Month, f.name)
		}
	}
	weights, err := required(*p.Month, "weights", p.Weights)
	if err != nil {
		return MomentumMonth{}, err
	}
	short, err := required(*p.Month, "short", p.Short.counts)
	if err != nil {
		return MomentumMonth{}, err
	}
	m := MomentumMonth{Month: *p.Month, RiskOff: *p.RiskOff, SPYClose: *p.SPYClose, SPYMean: *p.SPYMean,
		SPYCloses: *p.SPYCloses, Members: *p.Members, Scored: *p.Scored, Index: p.Index,
		Weights: weights, Short: short, ShortOrder: p.Short.order, Closes: p.Closes}
	for i, row := range p.Ranked {
		e, err := rankedEntry(row)
		if err != nil {
			return MomentumMonth{}, fmt.Errorf("parity: %s ranked row %d: %w", *p.Month, i+1, err)
		}
		m.Ranked = append(m.Ranked, e)
	}
	return m, nil
}

// orderedCounts is a JSON object of close counts that remembers the order
// of its keys, which is the order the template sampled them in.
type orderedCounts struct {
	counts map[string]*int
	order  []string
}

func (o *orderedCounts) UnmarshalJSON(raw []byte) error {
	if err := json.Unmarshal(raw, &o.counts); err != nil || o.counts == nil {
		return err
	}
	// The object is valid JSON by now, so its tokens read without error.
	dec := json.NewDecoder(bytes.NewReader(raw))
	_, _ = dec.Token()
	seen := map[string]struct{}{}
	for dec.More() {
		key, _ := dec.Token()
		name := key.(string)
		if _, dup := seen[name]; dup {
			return fmt.Errorf("parity: short lists %q twice", name)
		}
		seen[name] = struct{}{}
		o.order = append(o.order, name)
		var value json.RawMessage
		_ = dec.Decode(&value)
	}
	return nil
}

// required returns the values of field, refusing a null one.
func required[T any](month, field string, in map[string]*T) (map[string]T, error) {
	out := make(map[string]T, len(in))
	for k, v := range in {
		if v == nil {
			return nil, fmt.Errorf("parity: %s: %s[%s] null", month, field, k)
		}
		out[k] = *v
	}
	return out, nil
}

func rankedEntry(row []json.RawMessage) (RankedEntry, error) {
	var e RankedEntry
	if len(row) != 5 {
		return e, fmt.Errorf("%d fields, want 5", len(row))
	}
	var ticker, mark *string
	var score, vol, sector *float64
	for i, dst := range []any{&ticker, &score, &vol, &sector, &mark} {
		if err := json.Unmarshal(row[i], dst); err != nil {
			return e, err
		}
	}
	switch {
	case ticker == nil || *ticker == "":
		return e, errors.New("no ticker")
	case score == nil || vol == nil:
		return e, fmt.Errorf("%s: a null score or volatility", *ticker)
	case mark == nil:
		return e, fmt.Errorf("%s: a null mark", *ticker)
	}
	e.Ticker, e.Score, e.Volatility = *ticker, *score, *vol
	if sector != nil {
		// A Morningstar sector code is a whole number (sector-labels-2026-10.md).
		if *sector != math.Trunc(*sector) || math.Abs(*sector) > 1e9 {
			return e, fmt.Errorf("sector %v is not a whole code", *sector)
		}
		e.Sector = strconv.FormatInt(int64(*sector), 10)
	}
	switch e.Mark = Mark(*mark); e.Mark {
	case MarkPicked, MarkCapped, MarkBeyond:
		return e, nil
	}
	return e, fmt.Errorf("mark %q", *mark)
}

type boostPayload struct {
	Rows [][]json.RawMessage `json:"rows"`
}

// DecodeBoost decodes one chunk of logged sessions, each
// [date, close, RSI, trend mean, exit mean, state, target, net liquidation],
// an indicator not ready, and the last three during warm-up, being null. A
// row of seven fields is an earlier export's, which records no net
// liquidation: it is left nil, never guessed.
func DecodeBoost(raw []byte) ([]BoostSession, error) {
	var p boostPayload
	if err := strictDecode(raw, &p); err != nil {
		return nil, err
	}
	if len(p.Rows) == 0 {
		return nil, errors.New("parity: boost payload has no rows")
	}
	out := make([]BoostSession, 0, len(p.Rows))
	for i, row := range p.Rows {
		s, err := boostSession(row)
		if err != nil {
			return nil, fmt.Errorf("parity: boost row %d: %w", i+1, err)
		}
		out = append(out, s)
	}
	return out, nil
}

func boostSession(row []json.RawMessage) (BoostSession, error) {
	var s BoostSession
	if len(row) != 7 && len(row) != 8 {
		return s, fmt.Errorf("%d fields, want 8, or 7 without net liquidation", len(row))
	}
	var date *string
	var closePx *float64
	var state *int
	var target *float64
	for i, dst := range []any{&date, &closePx, &s.RSI, &s.TrendMean, &s.ExitMean, &state, &target, &s.NetLiquidation}[:len(row)] {
		if err := json.Unmarshal(row[i], dst); err != nil {
			return s, err
		}
	}
	if date == nil || closePx == nil {
		return s, errors.New("a null date or close")
	}
	s.Date, s.Close = *date, *closePx
	switch {
	case state == nil && target == nil:
		s.Warmup = true
	case state == nil || target == nil:
		return s, errors.New("a state without a target, or a target without a state")
	case *state != 0 && *state != 1:
		return s, fmt.Errorf("state %d", *state)
	default:
		s.Latched, s.Target = *state == 1, *target
	}
	switch n := s.NetLiquidation; {
	case s.Warmup && n != nil:
		return s, errors.New("a net liquidation during warm-up")
	case !s.Warmup && len(row) == 8 && n == nil:
		return s, errors.New("a null net liquidation after warm-up")
	case n != nil && !(*n > 0):
		return s, fmt.Errorf("net liquidation %v", *n)
	}
	return s, nil
}

// strictDecode decodes one JSON value, refusing unknown fields and
// trailing data.
func strictDecode(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("parity: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("parity: trailing data after the payload")
	}
	return nil
}
