package event

import "testing"

// refuseDuplicateKeys leaves a well-formed value that is not an object to the
// caller's decoder, and refuses malformed input itself.
func TestRefuseDuplicateKeysRefusesMalformedInput(t *testing.T) {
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
