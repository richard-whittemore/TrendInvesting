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

func TestDuplicateScanConsumesEachNestedValue(t *testing.T) {
	for _, raw := range []string{`{"a":[1,]}`, `{"a":[{}`, `{"a":{"x":1]`, `{"a":{"x":1,"X":2}}`} {
		if err := RefuseDuplicatePayloadKeys([]byte(raw), "test"); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	if err := RefuseDuplicatePayloadKeys([]byte(`{"a":[1e999,{},[],null,true,"x"]}`), "test"); err != nil {
		t.Errorf("the key scan interpreted a number as a float: %v", err)
	}
}

// A refused payload remains evidence in an unambiguous envelope (ADR 0027).
func TestTopLevelScanLeavesPayloadToItsReader(t *testing.T) {
	raw := []byte(`{"payload":{"price":1,"price":2}}`)
	if err := RefuseDuplicateKeys(raw, "envelope"); err != nil {
		t.Fatal(err)
	}
	if err := RefuseDuplicatePayloadKeys(raw, "payload"); err == nil {
		t.Fatal("the recursive scan accepted a repeated price")
	}
}
