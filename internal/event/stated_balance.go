package event

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// RefuseDuplicatePayloadKeys refuses repeated keys in any object in a payload,
// including rows inside arrays. Each object has its own keys. A reader
// must never choose between two statements of a balance or position by
// their order (ADR 0015, ADR 0019, "An unavailable balance is not zero").
// The caller's decoder still checks the whole value and its type.
func RefuseDuplicatePayloadKeys(raw []byte, what string) error {
	return keyScan{recursive: true}.check(raw, what)
}

// refuseDuplicateKeys refuses a key stated twice at the top level of
// raw only, and leaves the contents of each field to its own reader. In particular a durable log can hold a refused payload verbatim
// without making the envelope itself ambiguous (ADR 0027).
func refuseDuplicateKeys(raw []byte, what string) error {
	return keyScan{}.check(raw, what)
}

// keyScan refuses a key stated twice in a JSON object, matching keys as
// encoding/json does (case-insensitively, with its Unicode folding).
// recursive extends the check to every nested object and array; only, when
// set, checks just that one key, so a partial reader can check the one field
// it uses (VenueReportNames).
type keyScan struct {
	recursive bool
	only      string
}

func (s keyScan) check(raw []byte, what string) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := s.value(decoder); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

func (s keyScan) value(decoder *json.Decoder) error {
	open, err := decoder.Token()
	if err != nil {
		return err
	}
	object := open == json.Delim('{')
	if !object && (!s.recursive || open != json.Delim('[')) {
		return nil
	}
	seen := make(map[string]string)
	for decoder.More() {
		if object {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			// Inside an object the decoder yields a key here or fails above.
			key, _ := token.(string)
			if s.only == "" || strings.EqualFold(s.only, key) {
				folded := strings.Map(foldKeyRune, key)
				if earlier, ok := seen[folded]; ok {
					return fmt.Errorf("key %q is stated more than once (first as %q); a duplicated key is ambiguous evidence", key, earlier)
				}
				seen[folded] = key
			}
		}
		if s.recursive {
			err = s.value(decoder)
		} else {
			var skipped json.RawMessage
			err = decoder.Decode(&skipped)
		}
		if err != nil {
			return err
		}
	}
	_, err = decoder.Token() // the matching closing delimiter
	return err
}

// foldKeyRune chooses the least rune in a Unicode simple fold cycle. This
// matches encoding/json's strings.EqualFold (including ſ and S) without
// comparing each key to every earlier one in a large object.
func foldKeyRune(r rune) rune {
	least := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		least = min(least, f)
	}
	return least
}

// withUnstated returns unreadable with component, which it does not list,
// added: the payload left the component's balance out or null, and an
// unstated balance is unreadable, never zero (ADR 0019, "An unavailable
// balance is not zero"). The name goes at its sorted place, and
// the producer's own entries keep their order, so a list Validate refuses
// (unsorted, repeated, unrecognised) is still refused.
func withUnstated(unreadable []string, component string) []string {
	at, _ := slices.BinarySearch(unreadable, component)
	return slices.Insert(slices.Clone(unreadable), at, component)
}
