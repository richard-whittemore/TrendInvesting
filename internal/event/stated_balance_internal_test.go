package event

import "testing"

// refuseDuplicateKeys leaves a well-formed value that is not an object, and
// full syntax checking, to the caller's decoder; what it meets as malformed
// it refuses.
func TestRefuseDuplicateKeysRefusesWhatItMeetsAsMalformed(t *testing.T) {
	for name, raw := range map[string]string{"not an object": `[1,1]`, "null": `null`} {
		if err := refuseDuplicateKeys([]byte(raw), "test"); err != nil {
			t.Errorf("%s: %v, want none", name, err)
		}
	}
	for name, raw := range map[string]string{
		"empty":            ``,
		"a bad key":        `{1:2}`,
		"a missing value":  `{"a":}`,
		"a truncated pair": `{"a":1,`,
		"a folded repeat":  `{"a":1,"A":2}`,
	} {
		if err := refuseDuplicateKeys([]byte(raw), "test"); err == nil {
			t.Errorf("%s: accepted, want it refused", name)
		}
	}
}
