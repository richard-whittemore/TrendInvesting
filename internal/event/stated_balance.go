package event

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// refuseDuplicateKeys refuses a JSON object that states any top-level key
// twice. encoding/json matches keys case-insensitively, folding Unicode as
// strings.EqualFold does (so "TOTAL_CASH" and "total_caſh" both set
// total_cash), and keeps the last copy: a payload stating a balance, its
// currency or its unreadable list twice would decide on whichever copy came
// last. Such evidence is ambiguous, so it is refused rather than read (ADR
// 0019, "An unavailable balance is not zero"; ADR 0015, fail closed). A value
// that is not an object, and the syntax of the whole value, are left to the
// caller's decoder (encoding/json checks it before calling UnmarshalJSON);
// what this scan meets as malformed it refuses. Keys are looked up by their
// foldedKey, so the scan is linear in the number of keys.
func refuseDuplicateKeys(raw []byte, what string) error {
	return refuseDuplicateKeysAtMost(raw, what, 0)
}

// refuseDuplicateKeysAtMost is refuseDuplicateKeys that also refuses an
// object stating more than most keys when most is above zero, at the key
// past most, so the rest of a long object is never read.
func refuseDuplicateKeysAtMost(raw []byte, what string, most int) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	open, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if open != json.Delim('{') {
		return nil
	}
	seen := map[string]string{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		// Inside an object the decoder yields a key here or fails above.
		key, _ := token.(string)
		if most > 0 && len(seen) == most {
			return fmt.Errorf("%s: it states more than %d fields, more than it may hold", what, most)
		}
		folded := foldedKey(key)
		if earlier, repeated := seen[folded]; repeated {
			return fmt.Errorf("%s: key %q is stated more than once (first as %q); a duplicated key is ambiguous evidence", what, key, earlier)
		}
		seen[folded] = key
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	return nil
}

// foldedKey returns key with each rune replaced by the smallest rune of its
// unicode.SimpleFold orbit, so foldedKey(a) == foldedKey(b) exactly when
// strings.EqualFold(a, b): the case-insensitive match encoding/json uses to
// set a field, which refuseDuplicateKeys refuses to let a repeated key
// exploit (ADR 0015, fail closed). An invalid UTF-8 byte becomes U+FFFD, as
// strings.EqualFold decodes it.
func foldedKey(key string) string {
	var folded strings.Builder
	folded.Grow(len(key))
	for _, r := range key {
		smallest := r
		for other := unicode.SimpleFold(r); other != r; other = unicode.SimpleFold(other) {
			smallest = min(smallest, other)
		}
		folded.WriteRune(smallest)
	}
	return folded.String()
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
