package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// FieldDivergence names the exact field two envelopes disagree on first,
// refining Divergence's own "which envelope differs" to "which field, and
// what each side had". Path is dotted for an object field
// ("recorded_at", "payload.protective_stop.level") and bracket-indexed for
// an array element ("payload.units[2].price"); array position is never
// treated as a named field, since sorting it away would report the wrong
// element as "the same". Want and Got are the two values found there,
// decoded from JSON: a number is a float64 when float64 holds its value
// exactly — and, for two numbers compared, the other's too — and otherwise
// a json.Number holding its exact literal (see
// envelopeTree, diffNumber and normalizeLoneNumber); an object or array is
// the decoded map[string]any or []any, whose numbers are still json.Number
// and are rendered by encodeValue by that same float64-when-exact rule; and
// a path present on only one side holds an absentField, with the matching
// *Absent flag also set.
//
// WantAbsent/GotAbsent, not the value at Want/Got, are what a caller must
// check for absence: a path can be genuinely present with a value that
// happens to equal however a renderer would describe "missing", and that
// value must still be reported as present.
type FieldDivergence struct {
	Path string
	Want any
	Got  any
	// WantAbsent and GotAbsent report whether Path exists at all on that
	// side. At most one is ever true: diffMap and diffSlice only take the
	// missing-side branch when a path is absent from exactly one side; a
	// path absent from both never enters the walk.
	WantAbsent bool
	GotAbsent  bool
}

// absentField marks the side of a FieldDivergence where the path does not
// exist at all: a key missing from an object, or an index beyond a shorter
// array. It is distinct from a field that is present and explicitly JSON
// null, which decodes as a plain nil and is reported as such.
//
// Its own String() exists only for direct inspection of a Want/Got value
// (via fmt, or a test); Report's own renderers do not call it; they read
// WantAbsent/GotAbsent instead, so that a field genuinely present with a
// value equal to this type's own text is never mistaken for one that does
// not exist at all.
type absentField struct{}

func (absentField) String() string { return "<absent>" }

// Field derives the FieldDivergence for d: the first field at which d.Want
// and d.Got disagree.
//
// It returns (nil, nil) when d is nil (Equivalent found no divergence) or
// when d models a length mismatch (Want or Got nil): there is no field to
// point to when an event has no counterpart on the other side, only the
// point at which one stream ended, and Divergence already states that,
// reused here rather than re-derived.
//
// When both are present, Field always returns a non-nil result: Equivalent
// found these two envelopes' canonical bytes to differ, so there is always
// something to report. The one case that needs a fallback is a payload
// whose raw bytes differ (an insignificant-whitespace or alternate but
// equal-valued number literal) but whose decoded values compare equal field
// for field — CanonicalEnvelopeBytes hashes the payload's raw bytes, not its
// decoded shape (see that function's own doc comment), so this is a real
// possibility, not a defensive dead branch. In that case Field reports the
// whole payload, by its raw bytes, rather than silently finding no field
// difference for an envelope Equivalent has already said differs.
func Field(d *Divergence) (*FieldDivergence, error) {
	if d == nil || d.Want == nil || d.Got == nil {
		return nil, nil
	}
	want, err := envelopeTree(*d.Want)
	if err != nil {
		return nil, fmt.Errorf("replay: decode envelope %s for field-level diff: %w", d.Want.ID, err)
	}
	got, err := envelopeTree(*d.Got)
	if err != nil {
		return nil, fmt.Errorf("replay: decode envelope %s for field-level diff: %w", d.Got.ID, err)
	}

	if path, wantVal, gotVal, found := diffAny("", want, got); found {
		_, wantAbsent := wantVal.(absentField)
		_, gotAbsent := gotVal.(absentField)
		return &FieldDivergence{Path: path, Want: wantVal, Got: gotVal, WantAbsent: wantAbsent, GotAbsent: gotAbsent}, nil
	}
	return &FieldDivergence{Path: "payload", Want: string(d.Want.Payload), Got: string(d.Got.Payload)}, nil
}

// envelopeTree builds the same fields CanonicalEnvelopeBytes hashes (ADR
// 0016), except payload is decoded into its native JSON shape instead of
// kept as the raw string CanonicalEnvelopeBytes hashes, so a caller can walk
// into it. Timestamps are rendered as RFC 3339 in UTC, the same treatment
// CanonicalEnvelopeBytes gives them, so two envelopes recording the same
// instant in different zones compare equal here too.
//
// The payload is decoded with json.Decoder.UseNumber, so every JSON number
// becomes a json.Number carrying its exact literal digits rather than a
// plain json.Unmarshal's float64, which would round two distinct integers
// above 2^53 to the same value and make them indistinguishable to the field
// walk. diffNumber is what later decides, field by field, whether float64
// is safe to report or whether the literal itself must be.
//
// A second Decode call, rather than Decoder.More, is what proves nothing
// follows the payload's one value: More reports whether the decoder can
// read another value, which is false the moment the next non-whitespace
// byte is a bare "}" or "]" as well as at genuine end of input, so a
// payload such as `{"a":1}}` would pass a More-based check while still
// holding trailing data. Decode instead returns io.EOF only when nothing
// but whitespace remains; anything else — a second value, or a decode
// error on the leftover bytes — means the payload was not exactly one
// JSON value.
func envelopeTree(e event.Envelope) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(e.Payload))
	decoder.UseNumber()
	var payload any
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("replay: envelope %s: payload has trailing data after its JSON value", e.ID)
	}
	return map[string]any{
		"id":                 e.ID,
		"type":               e.Type,
		"envelope_version":   e.EnvelopeVersion,
		"schema_version":     e.SchemaVersion,
		"event_time":         e.EventTime.UTC().Format(time.RFC3339Nano),
		"recorded_at":        e.RecordedAt.UTC().Format(time.RFC3339Nano),
		"sequence":           e.Sequence,
		"correlation_id":     e.CorrelationID,
		"causation_id":       e.CausationID,
		"source":             e.Source,
		"strategy_version":   e.StrategyVersion,
		"configuration_hash": e.ConfigurationHash,
		"payload_hash":       e.PayloadHash,
		"payload":            payload,
	}, nil
}

// diffAny reports the first field at which want and got disagree, walking
// objects and arrays recursively; found is false when the two are equal all
// the way down. A pair of decoded JSON numbers is routed to diffNumber
// rather than compared here (see its own doc comment for why). Every other
// value is compared with reflect.DeepEqual, the exact-value discipline this
// project already applies to every derived float (see
// CampaignExitedPayload.Validate): two float64 values one bit apart are
// unequal, never rounded together.
func diffAny(path string, want, got any) (foundPath string, wantVal, gotVal any, found bool) {
	if wantMap, ok := want.(map[string]any); ok {
		if gotMap, ok := got.(map[string]any); ok {
			return diffMap(path, wantMap, gotMap)
		}
	}
	if wantSlice, ok := want.([]any); ok {
		if gotSlice, ok := got.([]any); ok {
			return diffSlice(path, wantSlice, gotSlice)
		}
	}
	if wantNum, ok := want.(json.Number); ok {
		if gotNum, ok := got.(json.Number); ok {
			return diffNumber(path, wantNum, gotNum)
		}
	}
	if reflect.DeepEqual(want, got) {
		return "", nil, nil, false
	}
	// A pair of different JSON types (a number against null, a string, an
	// object or an array) has no counterpart number to weigh a lossy
	// conversion against, so each side is rendered as a lone value.
	return path, normalizeLoneNumber(want), normalizeLoneNumber(got), true
}

// diffNumber compares two decoded JSON numbers and reports the pair in the
// representation a caller can trust.
//
// When both sides round-trip through float64 without changing value
// (numberIsFloat64Safe), they are compared and reported as float64 —
// exactly what every other numeric field in this reporter has always done,
// including the one-ULP float divergence this reporter exists to catch.
// When either side does not — an integer literal above float64's 53-bit
// mantissa, where two distinct integers (2^53 and 2^53+1, for instance)
// convert to the identical float64 — comparing the converted floats would
// call them equal, and reporting them would print the same text for two
// different values. Both the comparison and the reported values use the
// literal token itself in that case, never a lossy float64 conversion of
// it.
func diffNumber(path string, want, got json.Number) (foundPath string, wantVal, gotVal any, found bool) {
	if numberIsFloat64Safe(want) && numberIsFloat64Safe(got) {
		// numberIsFloat64Safe already parsed each literal through Float64
		// successfully as part of its own round trip, so neither call here
		// can newly fail.
		wantFloat, _ := want.Float64()
		gotFloat, _ := got.Float64()
		if wantFloat == gotFloat {
			return "", nil, nil, false
		}
		return path, wantFloat, gotFloat, true
	}
	if want == got {
		return "", nil, nil, false
	}
	return path, want, got, true
}

// numberIsFloat64Safe reports whether n's value survives a round trip
// through float64 without changing: parsed to the nearest float64, then
// formatted back with the same shortest round-trip formatting encodeValue
// itself uses for a float64 (strconv.FormatFloat(f, 'g', -1, 64)), does the
// result still name the exact value n started as. Both sides are compared
// as arbitrary-precision rationals (math/big), never by re-parsing either
// one back to another float64, which would just ask the same lossy
// question of itself and always answer yes.
//
// This is a question about n's value, not about how its literal happens to
// be spelled — an integer, a decimal, and an exponent form all go through
// the identical check. TestDiffDistinguishesDecimalLiteralsFloat64WouldCollapse
// pins this rule: trusting a literal containing "." or "e"/"E" on shape
// alone would let excess precision (9007199254740993.0, spelling 2^53+1)
// collide with a different value just as a lossy integer conversion does.
//
// A magnitude float64 cannot represent at all — an exponent large enough
// to overflow to +Inf, or small enough to underflow to 0 without
// strconv.ParseFloat itself reporting an error — fails this the same way:
// the round trip does not reproduce the value either way, so diffNumber
// falls back to comparing and reporting the literal digits instead of a
// lossy float64.
func numberIsFloat64Safe(n json.Number) bool {
	exact, ok := new(big.Rat).SetString(string(n))
	if !ok {
		return false
	}
	f, err := n.Float64()
	if err != nil {
		return false
	}
	roundTripped, ok := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 64))
	if !ok {
		return false
	}
	return exact.Cmp(roundTripped) == 0
}

// normalizeLoneNumber renders a value reported on its own — one side of an
// absent-field pair, where there is no counterpart to weigh a lossy
// conversion against — the same way diffNumber renders a pair: float64 when
// that loses nothing, the literal json.Number when it would.
func normalizeLoneNumber(v any) any {
	if n, ok := v.(json.Number); ok && numberIsFloat64Safe(n) {
		f, _ := n.Float64()
		return f
	}
	return v
}

// diffMap compares two decoded JSON objects key by key, in SORTED key
// order, so the field reported is deterministic regardless of decode order
// (encoding/json's map decoding order is unspecified). A key present on
// only one side is reported at that key's path with absentField on the
// other (this function's own doc comment on CONTEXT.md "a field present on
// one side only").
func diffMap(path string, want, got map[string]any) (foundPath string, wantVal, gotVal any, found bool) {
	keys := make(map[string]struct{}, len(want)+len(got))
	for k := range want {
		keys[k] = struct{}{}
	}
	for k := range got {
		keys[k] = struct{}{}
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)

	for _, key := range sorted {
		childPath := key
		if path != "" {
			childPath = path + "." + key
		}
		wantChild, wantOK := want[key]
		gotChild, gotOK := got[key]
		switch {
		case !wantOK:
			return childPath, absentField{}, normalizeLoneNumber(gotChild), true
		case !gotOK:
			return childPath, normalizeLoneNumber(wantChild), absentField{}, true
		default:
			if p, w, g, found := diffAny(childPath, wantChild, gotChild); found {
				return p, w, g, true
			}
		}
	}
	return "", nil, nil, false
}

// diffSlice compares two decoded JSON arrays element by element, reporting
// the array INDEX in the path rather than sorting elements: array position
// is significant (CONTEXT.md orders a Campaign's Units, a journal's records,
// by position, never by value), so element 2 of want is compared to element
// 2 of got, never matched up by content. An index beyond the shorter array
// is reported as absentField, the same treatment diffMap gives a missing
// key.
func diffSlice(path string, want, got []any) (foundPath string, wantVal, gotVal any, found bool) {
	longest := len(want)
	if len(got) > longest {
		longest = len(got)
	}
	for i := 0; i < longest; i++ {
		childPath := fmt.Sprintf("%s[%d]", path, i)
		switch {
		case i >= len(want):
			return childPath, absentField{}, normalizeLoneNumber(got[i]), true
		case i >= len(got):
			return childPath, normalizeLoneNumber(want[i]), absentField{}, true
		default:
			if p, w, g, found := diffAny(childPath, want[i], got[i]); found {
				return p, w, g, true
			}
		}
	}
	return "", nil, nil, false
}

// Report is where two decision streams — in practice, two journals'
// decisions (journal.Split) — first disagree: nil for no divergence,
// otherwise the sequence, id and type of the event compared, and either the
// field the two envelopes disagree on (FieldPath, Want, Got) or which
// stream ended first (EndedStream) — never both. Divergence's own nil
// Want/Got is what decides which case applies (see Explain), reused rather
// than re-modelled.
type Report struct {
	// Sequence, EventID and EventType name the compared event: the
	// envelope's own Sequence (the decision's position in its output
	// stream, ADR 0016 — never the journal's interleaved record number),
	// its ID and its Type.
	Sequence  uint64
	EventID   string
	EventType string

	// EndedStream is "want" or "got" — the stream that has nothing at this
	// position — when the two streams differ only in length. Empty exactly
	// when FieldPath names a real field difference instead.
	EndedStream string

	// FieldPath, Want and Got are set exactly when EndedStream is empty: the
	// field the two envelopes disagree on first, and what each side had.
	FieldPath string
	Want      any
	Got       any
	// WantAbsent and GotAbsent report whether FieldPath exists at all on
	// that side, as opposed to existing with an ordinary value — including
	// one that happens to equal however String or MarshalJSON would
	// otherwise describe "missing". Check these, not Want/Got's own
	// rendering, to tell the two apart.
	WantAbsent bool
	GotAbsent  bool
}

// Explain turns a Divergence into a Report: the field within the compared
// envelopes that differs, or which stream ended first. It returns (nil,
// nil) for a nil Divergence.
func Explain(d *Divergence) (*Report, error) {
	if d == nil {
		return nil, nil
	}
	switch {
	case d.Got == nil:
		return &Report{Sequence: d.Want.Sequence, EventID: d.Want.ID, EventType: d.Want.Type, EndedStream: "got"}, nil
	case d.Want == nil:
		return &Report{Sequence: d.Got.Sequence, EventID: d.Got.ID, EventType: d.Got.Type, EndedStream: "want"}, nil
	}

	field, err := Field(d)
	if err != nil {
		return nil, err
	}
	return &Report{
		Sequence:   d.Want.Sequence,
		EventID:    d.Want.ID,
		EventType:  d.Want.Type,
		FieldPath:  field.Path,
		Want:       field.Want,
		Got:        field.Got,
		WantAbsent: field.WantAbsent,
		GotAbsent:  field.GotAbsent,
	}, nil
}

// Diff compares two decision streams and reports where they first disagree:
// nil for no divergence, otherwise a Report naming the sequence, event id
// and type, and either the differing field and both values or which stream
// ended first. It is Equivalent and Explain composed, the single entry
// point a caller comparing two journals needs.
func Diff(want, got []event.Envelope) (*Report, error) {
	return Explain(Equivalent(want, got))
}

// String renders a Report as one human-readable line.
func (r *Report) String() string {
	if r == nil {
		return "no divergence"
	}
	if r.EndedStream != "" {
		return fmt.Sprintf("the %s stream ends here; the other continues with sequence %d, event %s (%s)",
			r.EndedStream, r.Sequence, r.EventID, r.EventType)
	}
	return fmt.Sprintf("sequence %d, event %s (%s): %s differs — want %s, got %s",
		r.Sequence, r.EventID, r.EventType, r.FieldPath, renderSide(r.Want, r.WantAbsent), renderSide(r.Got, r.GotAbsent))
}

// renderSide renders one side of a field divergence for String(): the bare
// word "absent" when the field does not exist on that side at all, or the
// value itself otherwise. "absent" is not a value renderValue ever
// produces — every real value comes out quoted, bracketed, or as one of
// JSON's own literal tokens (true, false, null) — so a present field whose
// value happens to be the string "<absent>" is never rendered the same way
// as a field that is actually missing.
func renderSide(v any, absent bool) string {
	if absent {
		return "absent"
	}
	return renderValue(v)
}

// MarshalJSON renders Report for a machine-readable consumer such as CI.
// Want and Got are encoded through event.CanonicalBytes (ADR 0016) rather
// than encoding/json's own float formatting, so a value that must be
// distinguishable in the report — 118.2875 against 118.28750000000001, the
// one defect class this project has actually shipped (docs/development.md,
// "never leave a multiply-add fusible") — still is once JSON has
// round-tripped it.
//
// want/got is omitted, rather than filled with placeholder text, on
// whichever side want_absent/got_absent is true: presence is carried by
// those two fields alone, so a value that happens to equal any particular
// placeholder still round-trips as the present value it is.
func (r Report) MarshalJSON() ([]byte, error) {
	wire := struct {
		Sequence    uint64          `json:"sequence"`
		EventID     string          `json:"event_id"`
		EventType   string          `json:"event_type"`
		EndedStream string          `json:"ended_stream,omitempty"`
		FieldPath   string          `json:"field_path,omitempty"`
		WantAbsent  bool            `json:"want_absent,omitempty"`
		GotAbsent   bool            `json:"got_absent,omitempty"`
		Want        json.RawMessage `json:"want,omitempty"`
		Got         json.RawMessage `json:"got,omitempty"`
	}{
		Sequence:    r.Sequence,
		EventID:     r.EventID,
		EventType:   r.EventType,
		EndedStream: r.EndedStream,
		FieldPath:   r.FieldPath,
		WantAbsent:  r.WantAbsent,
		GotAbsent:   r.GotAbsent,
	}
	if r.EndedStream == "" {
		if !r.WantAbsent {
			wire.Want = encodeValue(r.Want)
		}
		if !r.GotAbsent {
			wire.Got = encodeValue(r.Got)
		}
	}
	return json.Marshal(wire)
}

// renderValue and encodeValue share one formatter for both the
// human-readable (String) and machine-readable (MarshalJSON) reports, so
// the two never disagree about whether a value round-trips.
func renderValue(v any) string {
	return string(encodeValue(v))
}

// encodeValue renders v as a single JSON value through event.CanonicalBytes
// (ADR 0016's canonical encoder), the one place in this project a float64
// is already proven to render with Go's shortest round-trip formatting
// (strconv.FormatFloat(v, 'g', -1, 64)) rather than a second, independently
// maintained formatter that could drift from it. It is never called with an
// absentField: both callers (String, via renderSide; MarshalJSON) check
// WantAbsent/GotAbsent first, since presence is not something a rendered
// value can carry on its own.
//
// CanonicalBytes takes a map of named fields, so v is wrapped as the sole
// field "v" and the wrapper stripped back off: canonicalJSON never emits
// insignificant whitespace, so the result is always exactly `{"v":<value>}`
// and the strip is unconditional.
//
// A json.Number passed in directly is written as its literal: the callers
// have already decided its representation (diffNumber reports both sides of
// a pair as literals when either would lose value through float64;
// normalizeLoneNumber converts a lone safe one to float64 first). A decoded
// object or array is walked here rather than handed to CanonicalBytes
// whole, and each member goes through normalizeLoneNumber first, so every
// number inside it renders exactly as the same number reported on its own:
// as its float64 value through CanonicalBytes when float64 holds it
// exactly, and as its exact literal digits when float64 would lose them.
// Objects are written with their keys in sorted order and each key and leaf
// through CanonicalBytes, the same order and string encoding canonicalJSON
// uses.
// Invariant: no configuration or journal hash passes through encodeValue.
func encodeValue(v any) json.RawMessage {
	switch t := v.(type) {
	case json.Number:
		// json.Number's underlying string is exactly the literal digits
		// UseNumber decoded it from — the entire reason to carry it this way
		// instead of a float64 — so it is written out verbatim as a JSON
		// number rather than through CanonicalBytes, whose reflect-driven
		// encoder sees json.Number's underlying string kind and would quote
		// it, and which formats floats via a float64 conversion that is
		// exactly the lossy step this exists to avoid.
		return json.RawMessage(t.String())
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var buf bytes.Buffer
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(encodeValue(k))
			buf.WriteByte(':')
			buf.Write(encodeValue(normalizeLoneNumber(t[k])))
		}
		buf.WriteByte('}')
		return buf.Bytes()
	case []any:
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, elem := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(encodeValue(normalizeLoneNumber(elem)))
		}
		buf.WriteByte(']')
		return buf.Bytes()
	}
	const prefix = `{"v":`
	wrapped := event.CanonicalBytes(map[string]any{"v": v})
	return json.RawMessage(wrapped[len(prefix) : len(wrapped)-1])
}
