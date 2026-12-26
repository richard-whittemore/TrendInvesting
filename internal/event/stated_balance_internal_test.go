package event

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode"
)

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

// foldedKey makes two keys equal exactly when strings.EqualFold does, which
// is how encoding/json matches a key to a field: ASCII case, Unicode simple
// folding (the long s and the Kelvin sign), length, and invalid UTF-8, which
// both read as U+FFFD.
func TestFoldedKeyMatchesEqualFold(t *testing.T) {
	keys := []string{
		"", "a", "A", "total_cash", "Total_Cash", "TOTAL_CASH", "total_caſh",
		"total_cas", "total_cashh", "k", "K", "\u212a", "kk", "\u212aK", "s", "S", "ſ",
		"\u00df", "\u1e9e", "ss", "\u03c3", "\u03c2", "\u03a3", "\u0130", "i", "I", "\u0131",
		"\xff", "\xfe", "\ufffd", "a\xffb", "a\ufffdb", "A\xfeB", "\xc3", "\xc3\xa9", "\u00c9",
		"\u01c4", "\u01c5", "\u01c6", "\u0345", "\u03b9", "\u0399", "\u1fbe", "\U00010400", "\U00010428",
	}
	for _, a := range keys {
		for _, b := range keys {
			if got, want := foldedKey(a) == foldedKey(b), strings.EqualFold(a, b); got != want {
				t.Errorf("foldedKey(%q) == foldedKey(%q) is %v, strings.EqualFold says %v", a, b, got, want)
			}
		}
	}
}

// Across the whole Unicode range, every rune folds to a rune of its own
// simple-fold orbit, and every rune of that orbit folds to the same one.
// Orbits do not overlap, so two runes fold alike exactly when
// strings.EqualFold matches them.
func TestFoldedKeyMatchesEqualFoldForEveryRune(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		folded := foldedKey(string(r))
		if !strings.EqualFold(string(r), folded) {
			t.Fatalf("foldedKey(%q) is %q, outside its fold orbit", r, folded)
		}
		for other := unicode.SimpleFold(r); other != r; other = unicode.SimpleFold(other) {
			if foldedKey(string(other)) != folded {
				t.Fatalf("foldedKey(%q) != foldedKey(%q), but strings.EqualFold says they are equal", r, other)
			}
		}
	}
}

// The refusal covers every alias encoding/json would merge only if json sets
// a field exactly when strings.EqualFold matches the key to its name. Every
// one-rune key below U+20000 (all cased scripts) is decoded against the field
// names i, k and s, whose orbits hold the dotted and dotless i, the Kelvin
// sign and the long s. Multi-rune keys are decoded against total_cash and ss,
// so a json that folds ß to ss or ignores "_" or "-" fails here too.
func TestJSONFieldMatchIsEqualFold(t *testing.T) {
	for _, key := range []string{
		"total_cash", "TOTAL_CASH", "Total_Cash", "total_caſh", "totalcash", "total-cash", "total cash", "totalCash",
		"ss", "SS", "sS", "ſſ", "ſs", "ß", "ẞ", "s", "sss",
	} {
		encoded, err := json.Marshal(key)
		if err != nil {
			t.Fatal(err)
		}
		var fields struct {
			TotalCash *int `json:"total_cash"`
			SS        *int `json:"ss"`
		}
		if err := json.Unmarshal([]byte("{"+string(encoded)+":1}"), &fields); err != nil {
			t.Fatalf("decoding key %q: %v", key, err)
		}
		for name, set := range map[string]bool{"total_cash": fields.TotalCash != nil, "ss": fields.SS != nil} {
			if want := strings.EqualFold(key, name); set != want {
				t.Fatalf("json sets field %q from key %q: %v; strings.EqualFold says %v", name, key, set, want)
			}
		}
	}
	for r := rune(0); r < 0x20000; r++ {
		if 0xD800 <= r && r <= 0xDFFF {
			continue
		}
		key, err := json.Marshal(string(r))
		if err != nil {
			t.Fatal(err)
		}
		var fields struct {
			I *int `json:"i"`
			K *int `json:"k"`
			S *int `json:"s"`
		}
		if err := json.Unmarshal([]byte("{"+string(key)+":1}"), &fields); err != nil {
			t.Fatalf("decoding key %q: %v", r, err)
		}
		for name, set := range map[string]bool{"i": fields.I != nil, "k": fields.K != nil, "s": fields.S != nil} {
			if want := strings.EqualFold(string(r), name); set != want {
				t.Fatalf("json sets field %q from key %q: %v; strings.EqualFold says %v", name, r, set, want)
			}
		}
	}
}

// The diagnostic names the repeated spelling and the first earlier spelling
// that folds to it.
func TestRefuseDuplicateKeysNamesTheFirstSpelling(t *testing.T) {
	err := refuseDuplicateKeys([]byte(`{"total_cash":1,"b":2,"TOTAL_CASH":3,"total_caſh":4}`), "test")
	want := `test: key "TOTAL_CASH" is stated more than once (first as "total_cash"); a duplicated key is ambiguous evidence`
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %s", err, want)
	}
	err = refuseDuplicateKeys([]byte(`{"k":1,"\u212a":2}`), "test")
	want = fmt.Sprintf(`test: key %q is stated more than once (first as "k"); a duplicated key is ambiguous evidence`, "\u212a")
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %s", err, want)
	}
}

// largeObject is an object of n distinct keys, then the first key again in
// capitals when repeat is set.
func largeObject(n int, repeat bool) []byte {
	var b strings.Builder
	b.WriteString("{")
	for i := range n {
		fmt.Fprintf(&b, `"key_%d":%d,`, i, i)
	}
	if repeat {
		b.WriteString(`"KEY_0":0,`)
	}
	b.WriteString(`"end":0}`)
	return []byte(b.String())
}

// A large object is read whole: every distinct key is accepted, and a repeat
// at its end is still found and named against its first spelling.
func TestRefuseDuplicateKeysLargeObject(t *testing.T) {
	if err := refuseDuplicateKeys(largeObject(200_000, false), "test"); err != nil {
		t.Fatalf("distinct keys: %v, want none", err)
	}
	err := refuseDuplicateKeys(largeObject(200_000, true), "test")
	want := `test: key "KEY_0" is stated more than once (first as "key_0"); a duplicated key is ambiguous evidence`
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %s", err, want)
	}
}

// The scan's cost per key stays flat as the object grows: compare ns/op
// across the sizes, which grow tenfold each.
func BenchmarkRefuseDuplicateKeys(b *testing.B) {
	for _, n := range []int{1_000, 10_000, 100_000} {
		raw := largeObject(n, false)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				if err := refuseDuplicateKeys(raw, "bench"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestRefuseDuplicateKeysExportedRefusesARepeat: the exported check, which
// restart.PreviousRun applies to an opening configuration's payload, refuses
// a top-level key stated twice in any case, as the unexported one does
// (ADR 0015, fail closed).
func TestRefuseDuplicateKeysExportedRefusesARepeat(t *testing.T) {
	if err := RefuseDuplicateKeys([]byte(`{"account_id":"a","ACCOUNT_ID":"b"}`), "test"); err == nil {
		t.Fatal("RefuseDuplicateKeys accepted a repeated key")
	}
	if err := RefuseDuplicateKeys([]byte(`{"account_id":"a"}`), "test"); err != nil {
		t.Fatalf("RefuseDuplicateKeys = %v, want nil", err)
	}
}
