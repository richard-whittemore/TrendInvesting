package journal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// maxKeyDepth is how deeply the repeated-key walk nests objects and arrays,
// encoding/json's own bound, so a line the decoders would refuse is refused
// as damage by the walk too, on its own stack and without recursion.
const maxKeyDepth = 10000

// maxPathSegments is how many of a key's innermost path segments a refusal
// names, so a deep line cannot make the error text long.
const maxPathSegments = 16

// RepeatedKeyError refuses a whole durable log or end-of-run journal whose
// line Line (1 is the header), starting at byte Offset, complete or the part
// of it the reader keeps (RecoverLog), states a key twice in one object, at
// any depth, or states a key outside ASCII.
// encoding/json keeps the last copy of a repeated key, merges a repeated
// object, and matches keys in any case and some non-ASCII spellings, so the
// chain can verify the decoded values while an earlier copy says otherwise.
// The refusal means stop for a person: keep the log unchanged, and do not
// quarantine, edit, delete or restore over it (ADR 0027, "How it is read";
// docs/runbooks/durable-log.md, "A log that repeats a key").
//
// Path names where the key is, from the line's root; Key is the key itself
// only when Quoted, a plain lower-case name of at most 64 letters and
// underscores, and is "" otherwise. Neither ever holds a value, so the
// refusal can be shown without showing recorded content.
type RepeatedKeyError struct {
	Line     int
	Offset   int64
	Path     string
	Key      string
	Quoted   bool
	NonASCII bool
}

func (e *RepeatedKeyError) Error() string {
	what := "a key"
	if e.Quoted {
		what = strconv.Quote(e.Key)
	}
	how := "states " + what + " twice in one object"
	if e.NonASCII {
		how = "states " + what + " outside ASCII, which encoding/json can match to another key"
	}
	return fmt.Sprintf("journal: line %d (byte %d) %s, at %s; the log is refused whole: stop for a person, keep the log unchanged, and do not quarantine, edit, delete or restore over it (docs/runbooks/durable-log.md, \"A log that repeats a key\")",
		e.Line, e.Offset, how, e.Path)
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

// scanRepeatedKeys walks line, the bytes of one line, token by token and
// reports the first key an object in it states twice, or a key outside
// ASCII, as a non-nil match with Line and Offset left for the caller. It
// reads numbers as json.Number, so a valid number no float64 holds never
// stops the walk. Any walk error in the line's first value, a line nested
// past maxKeyDepth included, is returned and is damage: it never falls
// through to ordinary decoding (ADR 0027, fail closed). The walk goes on
// across the values after the first, so a repeat in any of them is found;
// a walk error after the first value ends the walk with no match, leaving
// the strict decoder to refuse those bytes as trailing data, as before
// (ADR 0027, "How it is read", note of 2026-12-25, second).
func scanRepeatedKeys(line []byte) (*RepeatedKeyError, error) {
	d := json.NewDecoder(bytes.NewReader(line))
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
			if len(stack) >= maxKeyDepth {
				return nil, fmt.Errorf("the line nests deeper than the %d levels a line may take", maxKeyDepth)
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

// match is the refusal of key, the key just read in the innermost object.
func match(stack []keyFrame, key string, nonASCII bool) *RepeatedKeyError {
	segments := make([]string, 0, len(stack))
	for _, f := range stack {
		if f.object {
			name := "<a key>"
			if quotable(f.key) {
				name = f.key
			}
			segments = append(segments, "."+name)
		} else {
			segments = append(segments, "["+strconv.Itoa(f.index)+"]")
		}
	}
	prefix := ""
	if len(segments) > maxPathSegments {
		segments = segments[len(segments)-maxPathSegments:]
		prefix = "..."
	}
	path := prefix + strings.TrimPrefix(strings.Join(segments, ""), ".")
	e := &RepeatedKeyError{Path: path, NonASCII: nonASCII}
	if quotable(key) {
		e.Key, e.Quoted = key, true
	}
	return e
}

// refuseRepeatedKeys is the durable log reader's check of one complete line:
// a *RepeatedKeyError for a repeat, a *LogDamageError for a line the walk
// cannot read, or nil.
func refuseRepeatedKeys(line []byte, number int, offset int64) error {
	repeated, err := scanRepeatedKeys(line)
	switch {
	case err != nil:
		return &LogDamageError{Line: number, Offset: offset, Reason: fmt.Sprintf("the line is not a durable log line: %v", err)}
	case repeated != nil:
		repeated.Line, repeated.Offset = number, offset
		return repeated
	}
	return nil
}

// refuseRepeatInPart is the durable log reader's check of bytes it keeps
// but does not decode in full, an incomplete or oversized line or a final
// fragment: the *RepeatedKeyError for a repeat or a key outside ASCII the
// walk reaches before its first failure, at line number and byte offset, or
// nil. A walk error is not returned, since those bytes keep the outcome
// they have without a repeat (ADR 0027, "How it is read", note of
// 2026-12-25, second).
func refuseRepeatInPart(part []byte, number int, offset int64) error {
	repeated, walkErr := scanRepeatedKeys(part)
	if repeated == nil {
		// walkErr, if any, is the outcome those bytes keep, which the
		// caller decides on.
		_ = walkErr
		return nil
	}
	repeated.Line, repeated.Offset = number, offset
	return repeated
}

// readLineRepeats is journal.Read's check of the line it is about to decode,
// line number at byte offset: nil, or the error to return. A read fault
// the scanner has seen is returned in place of the line's own fault, since
// the scanner hands back a partial line when the reader fails mid-line.
func readLineRepeats(scanner interface{ Err() error }, raw []byte, number int, offset int64, what string) error {
	repeated, err := scanRepeatedKeys(raw)
	if err == nil && repeated == nil {
		return nil
	}
	if readErr := scanner.Err(); readErr != nil {
		return fmt.Errorf("journal: read %s: %w", what, readErr)
	}
	if err != nil {
		return fmt.Errorf("journal: decode %s: %w", what, err)
	}
	repeated.Line, repeated.Offset = number, offset
	return fmt.Errorf("journal: %s: %w", what, repeated)
}
