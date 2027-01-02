package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// VenueReportNames reads which orders a venue's report in (execution.fill or
// execution.order.lifecycle) may be about, when the engine refuses the
// report: names reports whether a released order's client order ID is one.
// released reports whether the run had released an order under an ID when the
// report arrived.
// It reads only the report's client_order_id, so it reads a report at a
// schema version no build knows and one whose other fields are wrong. The
// refusal does not undo what the report says: the order may have reached
// IBKR, so it is never retired as never sent (ADR 0026, point 2, "Boost",
// amended 2026-10-22; fail closed, AGENTS.md), whatever account the report
// states.
//
// A report that states no such ID, a blank one or one that does not read may
// be about any order released before it, so names holds every one. So may one
// whose ID matches no order the run had released: the ID may be damaged (cut
// short, a trailing space). ADR 0026, point 2, "Boost", clarified 2026-12-16,
// states both cases. An order released later is never named: the caller asks
// only of those released when the report arrives.
//
// So may one whose payload is ambiguous at any depth (WalkKeys within
// LivePayloadKeyDepth finds a repeated key, a key outside ASCII, or cannot
// walk it): the decoder would read one copy of a key while another copy
// may name the order (ADR 0027, "How it is read"; fail closed, AGENTS.md).
//
// ok is false for any other input, which names no order here.
func VenueReportNames(in Envelope, released func(clientOrderID string) bool) (names func(clientOrderID string) bool, ok bool) {
	if in.Type != FillEventType && in.Type != OrderLifecycleEventType {
		return nil, false
	}
	if finding, err := WalkKeys(in.Payload, LivePayloadKeyDepth); finding != nil || err != nil {
		return func(string) bool { return true }, true
	}
	var p struct {
		ClientOrderID string `json:"client_order_id"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil || strings.TrimSpace(p.ClientOrderID) == "" || !released(p.ClientOrderID) {
		return func(string) bool { return true }, true
	}
	return func(id string) bool { return id == p.ClientOrderID }, true
}

// LivePayloadKeyDepth is the deepest an input's payload may nest for the
// live engine to admit it: the durable log reader walks a line to 10000
// levels (journal's maxKeyDepth), and LogWriter.Append encloses the payload
// in three objects (the line, its record and its envelope). A deeper payload
// cannot be encoded into a log line by LogWriter.Append at all, so its
// refusal and mark are never committed and the run stops on the recording
// failure, with no byte of the input in the log (ADR 0027, "How it is
// read"; docs/manual/engine.md, "An input that repeats a key"). That stop
// rests on no check of this package: it is the line encoder's own depth
// limit on the whole line (encoding/json's, the same 10000 levels the reader
// walks). TestTheLivePayloadBoundIsTheDeepestALogReadsBack, in the journal
// package, pins the relation: a payload at this depth reads back clean, and
// one or two levels deeper makes Append fail with no byte written.
const LivePayloadKeyDepth = 10000 - 3

// MaxKeyPathSegments is how many of a key's innermost path segments a
// finding names, so a deep payload cannot make a refusal's text long.
const MaxKeyPathSegments = 16

// KeyFinding is a key WalkKeys refuses: one an object states twice, or one
// outside ASCII (NonASCII). Path names where the key is, from the value's
// root; Key is the key itself only when Quoted, a plain lower-case name of
// at most 64 letters and underscores, and is "" otherwise. Neither ever
// holds a value, so a refusal can show it without showing recorded content
// (ADR 0027, "How it is read").
type KeyFinding struct {
	Path     string
	Key      string
	Quoted   bool
	NonASCII bool
}

// KeyPathName returns the key as WalkKeys may show it in a refusal,
// substituting a placeholder for unsafe names (ADR 0027, "How it is read").
func KeyPathName(key string) string {
	if quotable(key) {
		return key
	}
	return "<a key>"
}

// quotable is whether key may be named in a refusal: ^[a-z_]{1,64}$, so an
// account number or a long or odd key is never shown.
func quotable(key string) bool {
	if key == "" || len(key) > 64 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if c := key[i]; c != '_' && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// foldASCII is key with A-Z lowered, and whether key is all ASCII. Keys are
// compared after JSON unescaping; an ASCII key matches its case-folded
// spelling. A key holding any rune at or past U+0080 (U+FFFD from invalid
// UTF-8 or a lone surrogate included) is refused unconditionally, even when
// no other key in its object matches it: a deliberate superset of the keys
// encoding/json would match to one another, so no non-ASCII spelling is
// ever trusted to be distinct (ADR 0027, "How it is read";
// docs/runbooks/durable-log.md, "A log that repeats a key").
func foldASCII(key string) (string, bool) {
	lower := true
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 0x80 {
			return "", false
		}
		if c >= 'A' && c <= 'Z' {
			lower = false
		}
	}
	if lower {
		return key, true
	}
	return strings.ToLower(key), true
}

// keyFrame is one open object or array in the walk.
type keyFrame struct {
	object    bool
	expectKey bool
	key       string
	index     int
	seen      map[string]struct{}
}

// WalkKeys walks raw, one JSON value, token by token, nesting objects and
// arrays at most maxDepth levels, and reports the first key an object in
// it states twice, or a key outside ASCII, as a non-nil finding; the first
// finding wins. It reads numbers as json.Number, so a valid number no
// float64 holds never stops the walk. Any walk error (raw ends inside a
// value, does not parse, or nests past maxDepth) is returned, and a caller
// refuses raw for it: it never falls through to ordinary decoding (ADR
// 0027, fail closed). The walk ends with the first value; bytes after it,
// and empty input, are the strict decoder's to refuse. It runs on its own
// stack, without recursion. The durable log reader walks each line to
// 10000 levels; the live engine walks a payload to LivePayloadKeyDepth.
func WalkKeys(raw []byte, maxDepth int) (*KeyFinding, error) {
	return walkKeys(raw, maxDepth, false)
}

// WalkKeysAcrossValues is WalkKeys that goes on across the values after
// the first, so a repeat or a key outside ASCII in any of them is found:
// the durable log reader's walk of a line, or of bytes it keeps but does
// not decode in full. A walk error in the first value is returned, as by
// WalkKeys. After the first value, a value nested past maxDepth is still
// returned as the depth error, and no repeat after it is reached; any other
// walk error there ends the walk with no finding and no error, leaving the
// strict decoder to refuse those bytes as trailing data (ADR 0027, "How it
// is read", note of 2026-12-25, second). The live engine's walk of a
// payload is WalkKeys, unchanged.
func WalkKeysAcrossValues(raw []byte, maxDepth int) (*KeyFinding, error) {
	return walkKeys(raw, maxDepth, true)
}

// walkKeys is WalkKeys, or WalkKeysAcrossValues when across is set.
func walkKeys(raw []byte, maxDepth int, across bool) (*KeyFinding, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var stack []keyFrame
	first := true
	for {
		tok, err := d.Token()
		switch {
		case err == io.EOF && len(stack) == 0:
			return nil, nil
		case err != nil && !first:
			// Bytes after the first value are trailing data the strict
			// decoder refuses with its own reason.
			return nil, nil
		case err == io.EOF:
			return nil, errors.New("the line ends inside a value")
		case err != nil:
			return nil, err
		}
		if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].expectKey {
			top := &stack[n-1]
			if tok == json.Delim('}') {
				if stack = closeFrame(stack); len(stack) == 0 {
					if !across {
						return nil, nil
					}
					first = false
				}
				continue
			}
			key, ok := tok.(string)
			if !ok {
				return nil, errors.New("an object key is not a string")
			}
			top.key, top.expectKey = key, false
			folded, ascii := foldASCII(key)
			if !ascii {
				return match(stack, key, true), nil
			}
			if _, repeated := top.seen[folded]; repeated {
				return match(stack, key, false), nil
			}
			top.seen[folded] = struct{}{}
			continue
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			if len(stack) >= maxDepth {
				return nil, fmt.Errorf("the line nests deeper than the %d levels a line may take", maxDepth)
			}
			frame := keyFrame{object: tok == json.Delim('{'), expectKey: true}
			if frame.object {
				frame.seen = map[string]struct{}{}
			}
			stack = append(stack, frame)
		case json.Delim('}'), json.Delim(']'):
			stack = closeFrame(stack)
		default:
			valueDone(stack)
		}
		if len(stack) == 0 {
			if !across {
				// One value is walked; whatever follows it is the strict
				// decoder's to refuse, as trailing data.
				return nil, nil
			}
			// One value is walked; the walk goes on to any value after it.
			first = false
		}
	}
}

// closeFrame pops the innermost frame and marks its value in the parent done.
func closeFrame(stack []keyFrame) []keyFrame {
	stack = stack[:len(stack)-1]
	valueDone(stack)
	return stack
}

// valueDone moves the innermost frame past one value: an object to its next
// key, an array to its next index.
func valueDone(stack []keyFrame) {
	if n := len(stack); n > 0 {
		if stack[n-1].object {
			stack[n-1].expectKey = true
		} else {
			stack[n-1].index++
		}
	}
}

// match is the finding of key, the key just read in the innermost object.
func match(stack []keyFrame, key string, nonASCII bool) *KeyFinding {
	segments := make([]string, 0, len(stack))
	for _, f := range stack {
		if f.object {
			segments = append(segments, "."+KeyPathName(f.key))
		} else {
			segments = append(segments, "["+strconv.Itoa(f.index)+"]")
		}
	}
	prefix := ""
	if len(segments) > MaxKeyPathSegments {
		segments = segments[len(segments)-MaxKeyPathSegments:]
		prefix = "..."
	}
	path := prefix + strings.TrimPrefix(strings.Join(segments, ""), ".")
	f := &KeyFinding{Path: path, NonASCII: nonASCII}
	if quotable(key) {
		f.Key, f.Quoted = key, true
	}
	return f
}

// RefuseAmbiguousPayload is the live engine's check of an input's payload
// before any precondition or decoder reads it: nil, or the refusal of a
// payload that repeats a key at any depth, states a key outside ASCII, or
// cannot be walked within LivePayloadKeyDepth levels. The refusal names
// the key only when quotable and never a value, and a walk error's text is
// fixed, never the decoder's (ADR 0027, "How it is read"; fail closed,
// AGENTS.md).
func RefuseAmbiguousPayload(inputType string, payload []byte) error {
	finding, err := WalkKeys(payload, LivePayloadKeyDepth)
	switch {
	case err != nil:
		return fmt.Errorf("%s payload cannot be walked for repeated keys, so it is refused whole", inputType)
	case finding == nil:
		return nil
	case finding.NonASCII:
		return fmt.Errorf("%s payload: a key outside ASCII, which encoding/json can match to another key, at %s", inputType, finding.Path)
	}
	key := "a key"
	if finding.Quoted {
		key = "key " + strconv.Quote(finding.Key)
	}
	return fmt.Errorf("%s payload: %s is stated more than once, at %s", inputType, key, finding.Path)
}
