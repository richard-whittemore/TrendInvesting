package event

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
// what this scan meets as malformed it refuses.
func refuseDuplicateKeys(raw []byte, what string) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	open, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if open != json.Delim('{') {
		return nil
	}
	var seen []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		// Inside an object the decoder yields a key here or fails above.
		key, _ := token.(string)
		for _, earlier := range seen {
			if strings.EqualFold(earlier, key) {
				return fmt.Errorf("%s: key %q is stated more than once (first as %q); a duplicated key is ambiguous evidence", what, key, earlier)
			}
		}
		seen = append(seen, key)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}
	return nil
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
