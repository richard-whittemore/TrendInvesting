package event

import (
	"reflect"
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
