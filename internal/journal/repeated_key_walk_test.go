package journal

import (
	"bytes"
	"errors"
	"testing"
)

// nested is depth arrays, one inside the next.
func nested(depth int) []byte {
	return append(bytes.Repeat([]byte("["), depth), bytes.Repeat([]byte("]"), depth)...)
}

// The walk keeps its own bound, encoding/json's, so a line no decoder
// accepts is refused as damage without a deep recursion (ADR 0027, fail
// closed).
func TestTheWalkRefusesDepthPastItsBound(t *testing.T) {
	if match, err := scanRepeatedKeys(nested(maxKeyDepth)); match != nil || err != nil {
		t.Errorf("depth %d: match %v, error %v; want it walked", maxKeyDepth, match, err)
	}
	match, err := scanRepeatedKeys(nested(maxKeyDepth + 1))
	if match != nil || err == nil {
		t.Errorf("depth %d: match %v, error %v; want the depth refused", maxKeyDepth+1, match, err)
	}
	if maxKeyDepth != 10000 {
		t.Errorf("maxKeyDepth = %d, want encoding/json's 10000", maxKeyDepth)
	}
}

// An empty key is a key: the match is its own result, never told from
// "no repeat" by the key's text.
func TestTheEmptyKeyRepeatedIsAMatch(t *testing.T) {
	match, err := scanRepeatedKeys([]byte(`{"":0,"":1}`))
	if err != nil || match == nil {
		t.Fatalf("match %v, error %v; want a match", match, err)
	}
	if match.Key != "" || match.Quoted || match.Path != "<a key>" {
		t.Errorf("match = %+v, want the empty key, unquoted", match)
	}
	if match, err := scanRepeatedKeys([]byte(`{"":0}`)); match != nil || err != nil {
		t.Errorf("one empty key: match %v, error %v", match, err)
	}
}

// A raw byte that is not UTF-8 decodes to U+FFFD, a key outside ASCII,
// refused outright.
func TestARawNonUTF8KeyIsRefused(t *testing.T) {
	match, err := scanRepeatedKeys([]byte("{\"o\":{\"\xff\":1}}"))
	if err != nil || match == nil || !match.NonASCII || match.Path != "o.<a key>" {
		t.Errorf("match %+v, error %v; want the key refused", match, err)
	}
}

func TestAWalkErrorIsNotAMatch(t *testing.T) {
	for _, line := range []string{`{"a":`, `{"a":1,}`, `[1,2`, `{"a" 1}`} {
		match, err := scanRepeatedKeys([]byte(line))
		if match != nil || err == nil {
			t.Errorf("%s: match %v, error %v; want a walk error", line, match, err)
		}
		var repeated *RepeatedKeyError
		if errors.As(err, &repeated) {
			t.Errorf("%s: a walk error is a RepeatedKeyError", line)
		}
	}
}

func BenchmarkRepeatedKey(b *testing.B) {
	line := []byte(`{"record":{"sequence":7,"kind":"input","envelope":{"id":"evt-7","type":"broker.snapshot","envelope_version":1,"schema_version":1,"event_time":"2026-02-07T00:00:00Z","recorded_at":"2026-02-07T00:00:00Z","sequence":7,"source":"fixture","strategy_version":"s/1","configuration_hash":"c","payload_hash":"h","payload":{"account_id":"joint","positions":[{"symbol":"SPY","quantity":10},{"symbol":"BIL","quantity":3}],"open_orders":[],"net_liquidation":1000,"excess_liquidity":500}},"record_hash":"r"}}`)
	b.ReportAllocs()
	for b.Loop() {
		if match, err := scanRepeatedKeys(line); match != nil || err != nil {
			b.Fatal(match, err)
		}
	}
}

// A key outside ASCII is named as such, and a deep path keeps only its
// innermost segments.
func TestTheRefusalTextForAnOddKeyAndADeepPath(t *testing.T) {
	match, _ := scanRepeatedKeys([]byte("{\"o\":{\"sell_\u212a\":1}}"))
	if match == nil || !match.NonASCII || !bytes.Contains([]byte(match.Error()), []byte("outside ASCII")) {
		t.Errorf("match %v, want the key named outside ASCII", match)
	}
	deep := bytes.Repeat([]byte(`{"a":`), 20)
	deep = append(deep, []byte(`{"q":1,"q":2}`)...)
	deep = append(deep, bytes.Repeat([]byte("}"), 20)...)
	match, err := scanRepeatedKeys(deep)
	if err != nil || match == nil || !bytes.HasPrefix([]byte(match.Path), []byte("...")) || bytes.Count([]byte(match.Path), []byte(".a")) != maxPathSegments-1 {
		t.Errorf("match %+v, %v; want the path cut to its innermost %d segments", match, err, maxPathSegments)
	}
}

// A header the walk cannot read is never accepted, even when the strict
// decoder would accept it (ADR 0027, fail closed): it is line damage.
func TestAHeaderTheWalkRefusesIsRefusedWhenItDecodes(t *testing.T) {
	line := canonicalLogHeaderBytes(NewLogHeader("configuration", "strategy"))
	_, err := decodeLogHeader(line, nil, errors.New("the walk failed"))
	var damage *LogDamageError
	if !errors.As(err, &damage) || damage.Line != 1 {
		t.Errorf("error = %v, want line 1 damage", err)
	}
}

// The walk goes on across successive values and stops at its first failure:
// a key token is a match as soon as it is read, before its colon; a key cut
// mid-token or an escape cut short is a walk error with no match; a walk
// error in a value after the first is no match and no error, so the strict
// decoder refuses those bytes with its own reason (ADR 0027, note of
// 2026-12-25, second).
func TestTheWalkCrossesValuesUpToItsFirstFailure(t *testing.T) {
	for name, line := range map[string]string{
		"a second value":            `{}{"a":1,"a":2}`,
		"a third value":             `{} [1] {"a":{"b":1,"b":2}}`,
		"a key read before a colon": `{"a":1,"a"`,
	} {
		if match, _ := scanRepeatedKeys([]byte(line)); match == nil {
			t.Errorf("%s: no match, want one", name)
		}
	}
	for name, line := range map[string]string{
		"a key cut mid-token": `{"a":1,"a`,
		"a cut escape":        `{"a":1,"\u00`,
	} {
		if match, err := scanRepeatedKeys([]byte(line)); match != nil || err == nil {
			t.Errorf("%s: match %v, error %v; want a walk error and no match", name, match, err)
		}
	}
	for name, line := range map[string]string{
		"a whole object":             `{"a":1}`,
		"two plain values":           `{"a":1}{"a":1}`,
		"a malformed second":         `{"a":1}x{"a":1,"a":2}`,
		"a second cut short":         `{"a":1}{"b":`,
		"the same key in two values": `{"a":1}{"a":2}`,
	} {
		if match, err := scanRepeatedKeys([]byte(line)); match != nil || err != nil {
			t.Errorf("%s: match %v, error %v; want neither", name, match, err)
		}
	}
	if match, err := scanRepeatedKeys([]byte(`{"a":1,x}{"a":1,"a":2}`)); match != nil || err == nil {
		t.Errorf("a first value the walk refuses: match %v, error %v; want the error", match, err)
	}
}
