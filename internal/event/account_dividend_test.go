package event_test

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

const dividendJSON = `{"posting":"dividend","symbol":"AAA","amount":123.45,"currency":"USD","as_of":"2026-06-02T04:00:00Z","transaction_id":"T-1001"}`

func validAccountDividend() event.DividendPayload {
	return event.DividendPayload{Posting: "dividend", Symbol: "AAA", Amount: 123.45, Currency: "USD", AsOf: time.Date(2026, 6, 2, 4, 0, 0, 0, time.UTC), TransactionID: "T-1001"}
}

func dividendEnvelope(raw string) event.Envelope {
	return event.Envelope{ID: "ibkr-flex:T-1001", Type: "account.dividend", Source: "ibkr-flex", SchemaVersion: 1, EventTime: validAccountDividend().AsOf, Payload: []byte(raw), PayloadHash: event.HashPayload([]byte(raw))}
}

func refuseDividend(t *testing.T, in event.Envelope, reason string) {
	t.Helper()
	p, n, err := event.DecodeDividendInput(in)
	if err == nil || !strings.Contains(err.Error(), reason) || p != (event.DividendPayload{}) || n != 0 {
		t.Errorf("%s %s: got %+v, %d, %v, want no record and %q", in.ID, in.Payload, p, n, err, reason)
	}
}

func TestADividendPayloadNotStrictlyAsWrittenIsRefused(t *testing.T) {
	if p, n, err := event.DecodeDividendInput(dividendEnvelope(dividendJSON)); err != nil || n != 0 || p != validAccountDividend() {
		t.Fatalf("baseline: %+v %d %v", p, n, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(dividendJSON), &fields); err != nil {
		t.Fatal(err)
	}
	for key, original := range fields {
		for _, replacement := range []string{"", "null", "true"} {
			if replacement == "" {
				delete(fields, key)
			} else {
				fields[key] = []byte(replacement)
			}
			raw, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			refuseDividend(t, dividendEnvelope(string(raw)), key)
		}
		fields[key] = original
	}
	for _, tc := range []struct{ old, new, want string }{
		{`"amount"`, `"Amount"`, "Amount"},
		{`"amount"`, `"amount":123.45,"Amount"`, "Amount"},
		{`"amount"`, `"amount":123.45,"amount"`, "twice"},
		{`"amount"`, `"amount":123.45,"\u0061mount"`, "twice"},
		{`"amount"`, `"cash_amount":1,"amount"`, "cash_amount"},
		{"dividend", "tax", "posting"}, {"AAA", "", "symbol"}, {"AAA", " AAA", "symbol"}, {"AAA", `AAA\u001f`, "symbol"},
		{"USD", "usd", "currency"}, {"USD", "", "currency"}, {"T-1001", "", "transaction_id"},
		{"2026-06-02T04:00:00Z", "0001-01-01T00:00:00Z", "as_of"},
		{"04:00:00Z", "04:00:00.1234567891Z", "RFC 3339"}, {"04:00:00Z", "04:00:00+24:00", "RFC 3339"},
		{"04:00:00Z", "03:00:00-00:60", "RFC 3339"}, {"04:00:00Z", "4:00:00Z", "RFC 3339"},
		{"AAA", "A\xff", "UTF-8"}, {"T-1001", "T-\xff", "UTF-8"},
		{"AAA", `\ud800`, "surrogate"}, {"AAA", `\udc00`, "surrogate"}, {"AAA", `\udc00\ud800`, "surrogate"},
	} {
		refuseDividend(t, dividendEnvelope(strings.Replace(dividendJSON, tc.old, tc.new, 1)), tc.want)
	}
	for _, raw := range []string{"null", "[]", `"x"`} {
		refuseDividend(t, dividendEnvelope(raw), "object")
	}
	for _, tail := range []string{"}", " null"} {
		refuseDividend(t, dividendEnvelope(dividendJSON+tail), "trailing")
	}
	for _, v := range []uint32{0, 2} {
		in := dividendEnvelope(dividendJSON)
		in.SchemaVersion = v
		refuseDividend(t, in, "schema version")
	}
	for raw, want := range map[string]string{`\ud835\udd38AA`: "𝔸AA", "ÁAA": "ÁAA"} {
		p, _, err := event.DecodeDividendInput(dividendEnvelope(strings.Replace(dividendJSON, "AAA", raw, 1)))
		if err != nil || p.Symbol != want {
			t.Errorf("%q: %+v %v", raw, p, err)
		}
	}
}

func TestADividendPayloadMustBeWritable(t *testing.T) {
	p := validAccountDividend()
	p.AsOf = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := p.ValidateSchema(1); err == nil || !strings.Contains(err.Error(), "RFC 3339") {
		t.Fatal(err)
	}
}

func TestADividendRecordIDMustBeItsTransactionOrARestatementOfIt(t *testing.T) {
	in := dividendEnvelope(dividendJSON)
	for _, id := range []string{"ibkr-flex:T-1002", "T-1001", in.ID + ":restated:0", in.ID + ":restated:01", in.ID + ":restated:x"} {
		bad := in
		bad.ID = id
		refuseDividend(t, bad, "record ID")
	}
	for _, id := range []string{" ", " T-1001", "T-1001 ", "T-1001:restated:1"} {
		bad := dividendEnvelope(strings.Replace(dividendJSON, "T-1001", id, 1))
		bad.ID = "ibkr-flex:" + id
		refuseDividend(t, bad, "transaction_id")
	}
	bad := in
	bad.Type = "account.cost"
	refuseDividend(t, bad, "type")
	bad = in
	bad.Source = "fixture"
	refuseDividend(t, bad, "source")
	p := validAccountDividend()
	if err := p.ValidateRecord(in.ID); err != nil {
		t.Fatal(err)
	}
	if err := p.ValidateRecord("ibkr-flex:T-1002"); err == nil {
		t.Fatal("unbound record")
	}
	p.Amount = 0
	if p.Validate() == nil || p.ValidateRecord(in.ID) == nil || p.ValidateRecord(in.ID+":restated:1") != nil {
		t.Fatal("only a restatement may reverse a dividend")
	}
	refuseDividend(t, dividendEnvelope(strings.Replace(dividendJSON, "123.45", "0", 1)), "non-zero")
}

func TestADividendWhoseEventTimeIsNotItsAsOfIsRefused(t *testing.T) {
	in := dividendEnvelope(strings.Replace(dividendJSON, "04:00:00Z", "00:00:00.123456789-04:00", 1))
	in.EventTime = in.EventTime.Add(123456789)
	if _, _, err := event.DecodeDividendInput(in); err != nil {
		t.Fatal(err)
	}
	in.EventTime = in.EventTime.Add(time.Nanosecond)
	refuseDividend(t, in, "event time")
}

func TestAMissingOrNullAmountNeverReversesADividend(t *testing.T) {
	for _, replacement := range []string{"", `"amount":null,`} {
		in := dividendEnvelope(strings.Replace(dividendJSON, `"amount":123.45,`, replacement, 1))
		in.ID += ":restated:1"
		refuseDividend(t, in, "states no amount")
	}
}

func TestADividendAmountMustBeFinite(t *testing.T) {
	for _, x := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		p := validAccountDividend()
		p.Amount = x
		if err := p.ValidateSchema(1); err == nil || !strings.Contains(err.Error(), "finite") {
			t.Errorf("%v: %v", x, err)
		}
	}
}

func TestADividendAmountTokenMustBeRepresentable(t *testing.T) {
	for _, raw := range []string{"1e-400", "-1e-400", "1e-1000001", "1e999", "-1e999", "1.0049999999999999", "9007199254740993", `"123.45"`} {
		in := dividendEnvelope(strings.Replace(dividendJSON, "123.45", raw, 1))
		in.ID += ":restated:1"
		refuseDividend(t, in, "amount")
	}
	for raw, want := range map[string]float64{"0": 0, "0.0": 0, "-0": 0, "0e5": 0, "-18.525": -18.525, "1234.5678": 1234.5678, "5e-324": 5e-324, "1.005": 1.005, "1.00": 1, "1e0": 1} {
		in := dividendEnvelope(strings.Replace(dividendJSON, "123.45", raw, 1))
		rev := 0
		if want == 0 {
			in.ID += ":restated:1"
			rev = 1
		}
		if p, n, err := event.DecodeDividendInput(in); err != nil || p.Amount != want || n != rev {
			t.Errorf("%s: %+v %d %v", raw, p, n, err)
		}
	}
}

// TestDividendDecodersBoundTheAmount reads an exact 64-byte amount and
// refuses one more trailing zero in both signed posting formats (ADR 0019,
// "signed Flex dividend postings").
func TestDividendDecodersBoundTheAmount(t *testing.T) {
	atBound := "1." + strings.Repeat("0", 62)
	overBound := atBound + "0"
	const reason = "dividend amount exceeds 64 bytes"

	in := dividendEnvelope(strings.Replace(dividendJSON, "123.45", atBound, 1))
	if p, n, err := event.DecodeDividendInput(in); err != nil || p.Amount != 1 || n != 0 {
		t.Errorf("64-byte input: %+v, revision %d, %v", p, n, err)
	}
	refuseDividend(t, dividendEnvelope(strings.Replace(dividendJSON, "123.45", overBound, 1)), reason)

	records := decodeDividends(t, strings.Replace(dividendLine, "100.0", atBound, 1)+"\n")
	if len(records) != 1 || records[0].Row.CashAmount != 1 {
		t.Errorf("64-byte file amount: %+v", records)
	}
	records, err := event.DecodeFlexDividends([]byte(dividendLine + "\n" + restatedDividend("1", overBound) + "\n"))
	if records != nil || err == nil || !strings.Contains(err.Error(), reason) {
		t.Errorf("65-byte file amount: got %+v, %v, want no records and %q", records, err, reason)
	}
}

func TestTheDividendsFileRefusesAnInexactAmount(t *testing.T) {
	for _, raw := range []string{"1e-400", "-1e-400", "1e-1000001", "1.0049999999999999", "9007199254740993"} {
		records, err := event.DecodeFlexDividends([]byte(dividendLine + "\n" + restatedDividend("1", raw) + "\n"))
		if records != nil || err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "amount") {
			t.Errorf("%s: %+v %v", raw, records, err)
		}
	}
	for raw, want := range map[string]float64{"1.005": 1.005, "1.00": 1, "1e0": 1, "-18.525": -18.525, "0e5": 0} {
		got := decodeDividends(t, dividendLine+"\n"+restatedDividend("1", raw)+"\n")
		if got[1].Row.CashAmount != want {
			t.Errorf("%s: %+v", raw, got)
		}
	}
}

func TestAReaderDividendRecordMapsToAnInputThatDecodesBack(t *testing.T) {
	fixture, err := os.ReadFile("../../adapter/ibkr/tests/testdata/flex/dividends.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	// A payment in lieu carries the dividend posting (ADR 0019).
	synthetic := strings.NewReplacer("D1", "T-1001", "D2", "T-1002", "XYZQ", "AAA").Replace(dividendLine + "\n" + withholdingLine + "\n" + restatedDividend("1", "0") + "\n")
	for _, r := range append(decodeDividends(t, string(fixture)), decodeDividends(t, synthetic)...) {
		id, p := event.DividendInputFromFlex(r)
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		in := event.Envelope{ID: id, Type: event.DividendEventType, SchemaVersion: event.DividendSchemaVersion, Source: event.FlexSource, EventTime: p.AsOf, RecordedAt: p.AsOf, Payload: raw, PayloadHash: event.HashPayload(raw)}
		row := r.Row
		if in.ID != r.ID || in.EventTime != row.EffectiveAt || in.Source != "ibkr-flex" || in.SchemaVersion != 1 || in.Type != "account.dividend" {
			t.Fatalf("%+v became %+v", r, in)
		}
		got, n, err := event.DecodeDividendInput(in)
		if err != nil || n != r.Restatement || got.TransactionID != row.TransactionID || got.Posting != row.Posting || got.Symbol != row.Symbol || got.Amount != row.CashAmount || got.Currency != row.Currency || !got.AsOf.Equal(row.EffectiveAt) {
			t.Errorf("%+v became %+v revision %d: %v", r, got, n, err)
		}
	}
}

func TestDividendInputBindsTheWholeTransactionID(t *testing.T) {
	for _, tx := range []string{"restated:7", "T:restated"} {
		in := dividendEnvelope(strings.Replace(dividendJSON, "T-1001", tx, 1))
		base := "ibkr-flex:" + tx
		for n, suffix := range []string{"", ":restated:1"} {
			in.ID = base + suffix
			p, revision, err := event.DecodeDividendInput(in)
			if err != nil || p.TransactionID != tx || revision != n {
				t.Errorf("%s: got transaction %q, revision %d, %v", in.ID, p.TransactionID, revision, err)
			}
		}
		for _, suffix := range []string{"x", ":1", ":restated:", ":restated:0", ":restated:01", ":restated:+1", ":restated:1:restated:2", ":restated:9223372036854775808"} {
			in.ID = base + suffix
			refuseDividend(t, in, "record ID")
		}
	}
	// A zero amount is valid only on a restatement, so the record ID is
	// checked first and names the real fault.
	in := dividendEnvelope(strings.Replace(dividendJSON, "123.45", "0", 1))
	in.ID = "ibkr-flex:U:restated:1"
	refuseDividend(t, in, "record ID")
}

func TestDividendAmountRefusalNamesTheFailedCheck(t *testing.T) {
	for _, tc := range []struct{ token, reason string }{
		{"1.0049999999999999", "differs in value from the decoded float64's shortest round-trip decimal"},
		{"1e-400", "differs in value from the decoded float64's shortest round-trip decimal"},
		{"0e-401", "exponent outside [-400, 400]"},
	} {
		in := dividendEnvelope(strings.Replace(dividendJSON, "123.45", tc.token, 1))
		in.ID += ":restated:1"
		refuseDividend(t, in, tc.reason)
		records, err := event.DecodeFlexDividends([]byte(dividendLine + "\n" + restatedDividend("1", tc.token) + "\n"))
		if records != nil || err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("%s: got %d records, %v, want no records and %q", tc.token, len(records), err, tc.reason)
		}
	}
}
