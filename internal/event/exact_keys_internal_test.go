package event

import (
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// TestJSONFieldsNamesFieldsAsEncodingJSONDoes: a field is named by its json
// tag, by its Go name when untagged, and left out when tagged "-" or
// unexported, as encoding/json names them.
func TestJSONFieldsNamesFieldsAsEncodingJSONDoes(t *testing.T) {
	type sample struct {
		Tagged   int `json:"tagged,omitempty"`
		Untagged int
		Skipped  int `json:"-"`
		hidden   int
	}
	_ = sample{}.hidden
	got := jsonFields(reflect.TypeFor[sample]())
	want := map[string]reflect.Type{"tagged": reflect.TypeFor[int](), "Untagged": reflect.TypeFor[int]()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("jsonFields = %v, want %v", got, want)
	}
}

// TestCheckExactKeysRefusesMalformedJSON: input the token reader cannot read
// is refused, never taken as checked.
func TestCheckExactKeysRefusesMalformedJSON(t *testing.T) {
	type sample struct {
		A int `json:"a"`
	}
	for _, raw := range []string{``, `{"a":1`, `{1:2}`} {
		if err := checkExactKeys([]byte(raw), reflect.TypeFor[sample]()); err == nil {
			t.Errorf("checkExactKeys(%q) = nil, want an error", raw)
		}
	}
}

// TestCheckExactKeysSkipsValuesNoFieldReads: a value under a key that names
// no field, or of a kind no field holds, is skipped whole, never walked, so a
// long key over deep nesting cannot make the check copy its path at every
// level (memory bounded by the approval's own type depth).
func TestCheckExactKeysSkipsValuesNoFieldReads(t *testing.T) {
	const depth = 9000
	raw := []byte(`{"` + strings.Repeat("k", 4096) + `":` + strings.Repeat("[", depth) + strings.Repeat("]", depth) + `,"account_id":` + strings.Repeat("[", depth) + strings.Repeat("]", depth) + `}`)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := checkExactKeys(raw, reflect.TypeFor[OperatorRunApprovedPayload]()); err != nil {
		t.Fatalf("checkExactKeys = %v, want nil: the strict decoder refuses this input", err)
	}
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 16<<20 {
		t.Errorf("checkExactKeys allocated %d bytes over a %d-byte input; want it bounded", grew, len(raw))
	}
	if _, err := DecodeRecordedOperatorRunApproved(raw, OperatorRunApprovedSchemaVersion); err == nil {
		t.Error("DecodeRecordedOperatorRunApproved accepted a malformed approval")
	}
}
