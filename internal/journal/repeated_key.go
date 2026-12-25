package journal

import (
	"fmt"
	"strconv"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// maxKeyDepth is how deeply the repeated-key walk nests objects and arrays,
// encoding/json's own bound, so a line the decoders would refuse is refused
// as damage by the walk too, on its own stack and without recursion.
const maxKeyDepth = 10000

// maxPathSegments is how many of a key's innermost path segments a refusal
// names, so a deep line cannot make the error text long.
const maxPathSegments = event.MaxKeyPathSegments

// RepeatedKeyError refuses a whole durable log or end-of-run journal whose
// complete line Line (1 is the header), starting at byte Offset, states a key
// twice in one object, at any depth, or states a key outside ASCII.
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

// scanRepeatedKeys walks line, the bytes of one complete line, with the
// one key walk the live engine uses too (event.WalkKeys) to maxKeyDepth,
// and reports the first key an object in it states twice, or a key outside
// ASCII, as a non-nil match with Line and Offset left for the caller. Any
// walk error, a line nested past maxKeyDepth included, is returned and is
// damage: it never falls through to ordinary decoding (ADR 0027, fail
// closed). Bytes after the line's first value are left to the strict
// decoder, which refuses them as trailing data.
func scanRepeatedKeys(line []byte) (*RepeatedKeyError, error) {
	finding, err := event.WalkKeys(line, maxKeyDepth)
	if err != nil || finding == nil {
		return nil, err
	}
	return &RepeatedKeyError{Path: finding.Path, Key: finding.Key, Quoted: finding.Quoted, NonASCII: finding.NonASCII}, nil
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
