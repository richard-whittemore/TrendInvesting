package event_test

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// dividendLine is a synthetic dividend on a made-up symbol, with the fields
// and values the Flex reader writes (adapter/ibkr/flex.py _dividend_record)
// but not its spacing or field order; the reader's exact form is the file
// TestTheFileTheReaderWritesIsRead decodes.
const dividendLine = `{"event_time": "2026-06-02T04:00:00Z", "id": "ibkr-flex:D1", "payload": {"cash_amount": 100.0, "currency": "USD", "effective_at": "2026-06-02T04:00:00Z", "kind": "dividend", "posting": "dividend", "symbol": "XYZQ", "transaction_id": "D1"}, "schema_version": 1, "source": "ibkr-flex", "type": "ibkr-flex.dividend"}`

// withholdingLine is the tax withheld from dividendLine, a record of its own.
var withholdingLine = strings.NewReplacer(`D1`, `D2`, `100.0`, `-15.0`, `"posting": "dividend"`, `"posting": "withholding-tax"`).Replace(dividendLine)

// restatedDividend is dividendLine's nth restatement to amount, its note
// shorter than the one the reader writes.
func restatedDividend(n, amount string) string {
	return strings.NewReplacer(`"ibkr-flex:D1"`, `"ibkr-flex:D1:restated:`+n+`"`, `100.0`, amount,
		`"type"`, `"note": "restated: was dividend XYZQ 100.0 USD", "type"`).Replace(dividendLine)
}

func wantDividend() event.FlexDividendRecord {
	return event.FlexDividendRecord{ID: "ibkr-flex:D1", Row: event.FlexDividendRow{
		Kind: "dividend", Posting: event.FlexDividendPosting, Symbol: "XYZQ",
		EffectiveAt: time.Date(2026, 6, 2, 4, 0, 0, 0, time.UTC), CashAmount: 100, Currency: "USD", TransactionID: "D1",
	}}
}

func decodeDividends(t *testing.T, raw string) []event.FlexDividendRecord {
	t.Helper()
	records, err := event.DecodeFlexDividends([]byte(raw))
	if err != nil {
		t.Fatalf("DecodeFlexDividends: %v", err)
	}
	return records
}

func TestOneDividendIsReadAsIBKRStatesIt(t *testing.T) {
	if got, want := decodeDividends(t, dividendLine+"\n"), []event.FlexDividendRecord{wantDividend()}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestADividendAndItsWithholdingAreTwoRecordsAndNeverNetted(t *testing.T) {
	tax := wantDividend()
	tax.ID, tax.Row.TransactionID = "ibkr-flex:D2", "D2"
	tax.Row.Posting, tax.Row.CashAmount = event.FlexWithholdingPosting, -15
	got := decodeDividends(t, dividendLine+"\n"+withholdingLine+"\n")
	if want := []event.FlexDividendRecord{wantDividend(), tax}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestAnEmptyDividendsFileHoldsNothing(t *testing.T) {
	if got := decodeDividends(t, ""); len(got) != 0 {
		t.Errorf("got %+v, want nothing", got)
	}
}

func TestReadingTheDividendsFileAgainReadsTheSameRecords(t *testing.T) {
	raw := dividendLine + "\n" + withholdingLine + "\n"
	first, second := decodeDividends(t, raw), decodeDividends(t, raw)
	if len(first) != 2 || !reflect.DeepEqual(first, second) {
		t.Errorf("first %+v, again %+v", first, second)
	}
}

// TestAFileStoppedPartwayIsRefusedUntilItIsWhole: a reader stopped while it
// appended leaves a torn line, so nothing is read; once the line is whole,
// the records before it read as they did.
func TestAFileStoppedPartwayIsRefusedUntilItIsWhole(t *testing.T) {
	before := decodeDividends(t, dividendLine+"\n")
	for _, torn := range []string{withholdingLine[:40], withholdingLine} {
		records, err := event.DecodeFlexDividends([]byte(dividendLine + "\n" + torn))
		if err == nil || !strings.Contains(err.Error(), "whole line") || records != nil {
			t.Errorf("a torn file read as %+v, %v", records, err)
		}
	}
	after := decodeDividends(t, dividendLine+"\n"+withholdingLine+"\n")
	if len(after) != 2 || !reflect.DeepEqual(after[:1], before) {
		t.Errorf("before %+v, after %+v", before, after)
	}
}

func TestARestatementIsReadAsItsOwnNumberedRecord(t *testing.T) {
	got := decodeDividends(t, dividendLine+"\n"+restatedDividend("1", "90.0")+"\n"+restatedDividend("2", "0.0")+"\n")
	if len(got) != 3 {
		t.Fatalf("got %d records, want 3", len(got))
	}
	for n, amount := range []float64{100, 90, 0} {
		if got[n].Restatement != n || got[n].Row.CashAmount != amount || got[n].Row.TransactionID != "D1" {
			t.Errorf("record %d: %+v", n, got[n])
		}
	}
}

func TestADividendsFileNotAsTheReaderWritesItIsRefusedWhole(t *testing.T) {
	replace := func(old, replacement string) string {
		changed := strings.Replace(dividendLine, old, replacement, 1)
		if changed == dividendLine {
			t.Fatalf("%q is not in the line", old)
		}
		return changed + "\n"
	}
	for _, tc := range []struct{ name, raw, want string }{
		{"a changed figure under the same ID", dividendLine + "\n" + strings.Replace(dividendLine, `100.0`, `90.0`, 1) + "\n", "line 2"},
		{"a dividend twice", dividendLine + "\n" + dividendLine + "\n", "line 2"},
		{"a good line then a bad one", dividendLine + "\nnot a record\n", "line 2"},
		{"not JSON", "not a record\n", "line 1"},
		{"a blank line", "\n", "line 1"},
		{"a field name with no quotes", replace(`"source"`, `source`), "invalid character 's'"},
		{"a value that is not JSON", replace(`"schema_version": 1`, `"schema_version": one`), "invalid character 'o'"},
		{"a field with no value", replace(`"type": "ibkr-flex.dividend"`, `"type": `), "invalid character '}'"},
		{"a record cut short at a value's end", strings.TrimSuffix(dividendLine, "}") + "\n", "line 1"},
		{"another type", replace(`"ibkr-flex.dividend"`, `"market.corporate-action"`), "line 1"},
		{"a later version", replace(`"schema_version": 1`, `"schema_version": 2`), "line 1"},
		{"another source", replace(`"source": "ibkr-flex"`, `"source": "fixture"`), "line 1"},
		{"an unknown payload field", replace(`"cash_amount"`, `"account_id": "x", "cash_amount"`), "line 1"},
		{"an ID not the transaction's", replace(`"ibkr-flex:D1"`, `"ibkr-flex:D9"`), "line 1"},
		{"an event time not the effective time", replace(`"event_time": "2026-06-02`, `"event_time": "2026-06-03`), "line 1"},
		{"another kind", replace(`"kind": "dividend"`, `"kind": "fee"`), "kind"},
		{"a posting the reader does not write", replace(`"posting": "dividend"`, `"posting": "fee"`), "posting"},
		{"no symbol", replace(`"XYZQ"`, `""`), "symbol"},
		{"a symbol with spaces round it", replace(`"XYZQ"`, `" XYZQ"`), "symbol"},
		{"a dividend of nothing", replace(`100.0`, `0.0`), "amount"},
		{"no amount", replace(`"cash_amount": 100.0, `, ``), "amount"},
		{"an amount in words", replace(`100.0`, `"100.0"`), "line 1"},
		{"an amount out of range", replace(`100.0`, `1e999`), "line 1"},
		{"a currency not three capitals", replace(`"USD"`, `"usd"`), "currency"},
		{"a part second", strings.ReplaceAll(dividendLine, `04:00:00Z`, `04:00:00.5Z`) + "\n", "whole second"},
		{"no transaction ID", strings.ReplaceAll(dividendLine, `D1`, ``) + "\n", "line 1"},
		{"a note on a new dividend", replace(`"type"`, `"note": "restated: was x", "type"`), "note"},
		{"a restatement before its dividend", restatedDividend("1", "90.0") + "\n", "line 1"},
		{"a restatement out of turn", dividendLine + "\n" + restatedDividend("2", "90.0") + "\n", "line 2"},
		{"a restatement with no note", dividendLine + "\n" + strings.Replace(restatedDividend("1", "90.0"), `"note": "restated: was`, `"note": "was`, 1) + "\n", "note"},
		{"a restatement that states no amount", dividendLine + "\n" + strings.Replace(restatedDividend("1", "90.0"), `"cash_amount": 90.0, `, ``, 1) + "\n", "amount"},
		{"a second amount", replace(`"cash_amount": 100.0`, `"cash_amount": 100.0, "cash_amount": 90.0`), "cash_amount"},
		{"the same amount twice", replace(`"cash_amount": 100.0`, `"cash_amount": 100.0, "cash_amount": 100.0`), "cash_amount"},
		{"a second amount with its name escaped", replace(`"cash_amount": 100.0`, `"cash_amount": 100.0, "cash\u005famount": 90.0`), "cash_amount"},
		{"a second amount in another case", replace(`"cash_amount": 100.0`, `"cash_amount": 100.0, "Cash_Amount": 90.0`), "Cash_Amount"},
		{"a payload field in another case", replace(`"symbol"`, `"Symbol"`), "Symbol"},
		{"a second ID", replace(`"id": "ibkr-flex:D1"`, `"id": "ibkr-flex:D9", "id": "ibkr-flex:D1"`), `"id"`},
		{"a second payload", replace(`"payload": `, `"payload": {}, "payload": `), "payload"},
		{"an envelope field in another case", replace(`"source"`, `"Source"`), "Source"},
		{"a payload that is null", `{"event_time": "2026-06-02T04:00:00Z", "id": "ibkr-flex:D1", "payload": null, "schema_version": 1, "source": "ibkr-flex", "type": "ibkr-flex.dividend"}` + "\n", "line 1"},
		{"a symbol not UTF-8", replace(`XYZQ`, "XY\xffZQ"), "UTF-8"},
		{"a symbol ending in half a surrogate pair", replace(`XYZQ`, `XY\ud800`), "surrogate"},
		{"a symbol holding the second half of a pair alone", replace(`XYZQ`, `XY\uDC00Q`), "surrogate"},
		{"a pair the wrong way round", replace(`XYZQ`, `XY\udd38\ud835`), "surrogate"},
		{"a first half before a whole pair", replace(`XYZQ`, `XY\ud835\ud835\udd38`), "surrogate"},
		{"half a pair in a note", dividendLine + "\n" + strings.Replace(restatedDividend("1", "90.0"), `was dividend`, `was \ud800`, 1) + "\n", "surrogate"},
		{"a note not UTF-8", dividendLine + "\n" + strings.Replace(restatedDividend("1", "90.0"), `was dividend`, "was \xff", 1) + "\n", "line 2"},
		{"a time in another zone", strings.ReplaceAll(dividendLine, `04:00:00Z`, `04:00:00+00:00`) + "\n", "whole second"},
		{"a time of no part second, written out", strings.ReplaceAll(dividendLine, `04:00:00Z`, `04:00:00.0Z`) + "\n", "whole second"},
		{"a time with a one-figure hour", strings.ReplaceAll(dividendLine, `T04:00:00Z`, `T4:00:00Z`) + "\n", "whole second"},
		{"a time in the year 0", strings.ReplaceAll(dividendLine, `2026-`, `0000-`) + "\n", "whole second"},
		{"the first second of the year 1", strings.ReplaceAll(dividendLine, `2026-06-02T04:`, `0001-01-01T00:`) + "\n", "whole second"},
		{"an event time written another way", replace(`"event_time": "2026-06-02T04:00:00Z"`, `"event_time": "2026-06-02T00:00:00-04:00"`), "event time"},
		{"an effective time written another way", replace(`"effective_at": "2026-06-02T04:00:00Z"`, `"effective_at": "2026-06-02T00:00:00-04:00"`), "effective at"},
		{"a null note on a new dividend", replace(`"type"`, `"note": null, "type"`), "note"},
		{"an empty note on a new dividend", replace(`"type"`, `"note": "", "type"`), "note"},
		{"a null note on a restatement", dividendLine + "\n" + strings.Replace(restatedDividend("1", "90.0"), `"restated: was dividend XYZQ 100.0 USD"`, `null`, 1) + "\n", "note"},
		{"a symbol after a file separator", replace(`"XYZQ"`, `"\u001cXYZQ"`), "symbol"},
		{"a symbol before a unit separator", replace(`"XYZQ"`, `"XYZQ\u001f"`), "symbol"},
		{"a symbol after a no-break space", replace(`"XYZQ"`, `"\u00a0XYZQ"`), "symbol"},
		{"a second record on the line", dividendLine + " " + withholdingLine + "\n", "line 1"},
		{"a stray brace after the record", dividendLine + "}\n", "line 1"},
		{"a symbol that is a number", replace(`"XYZQ"`, `7`), "symbol"},
		{"a transaction ID that is a number", replace(`"transaction_id": "D1"`, `"transaction_id": 1`), "transaction_id"},
		{"a time that is a number", replace(`"effective_at": "2026-06-02T04:00:00Z"`, `"effective_at": 20260602`), "line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records, err := event.DecodeFlexDividends([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) || records != nil {
				t.Errorf("got %+v, %v; want a refusal naming %q", records, err, tc.want)
			}
		})
	}
}

// TestASymbolNotASCIIIsReadAsWritten: the reader escapes a character outside
// ASCII (adapter/ibkr/flex.py _line); one written as itself is the same name.
func TestASymbolNotASCIIIsReadAsWritten(t *testing.T) {
	for written, want := range map[string]string{`XY\u00c9Q`: "XYÉQ", `XYÉQ`: "XYÉQ", `XY\ud835\udd38`: "XY𝔸", `XY\\ud800`: `XY\ud800`, `XY Q`: "XY Q"} {
		got := decodeDividends(t, strings.Replace(dividendLine, `XYZQ`, written, 1)+"\n")
		if len(got) != 1 || got[0].Row.Symbol != want {
			t.Errorf("%s read as %+v, want symbol %q", written, got, want)
		}
	}
}

// TestAnAmountIsReadToItsLastFigure takes amounts as Python writes a float.
func TestAnAmountIsReadToItsLastFigure(t *testing.T) {
	for written, want := range map[string]float64{
		`0.01`: 0.01, `-0.07`: -0.07, `1234.5678`: 1234.5678, `0.30000000000000004`: 0.30000000000000004,
		`98765432109.87`: 98765432109.87, `1e+16`: 1e16, `-1.5e-07`: -1.5e-07, `1.7976931348623157e+308`: 1.7976931348623157e308,
	} {
		got := decodeDividends(t, strings.Replace(dividendLine, `100.0`, written, 1)+"\n")
		if len(got) != 1 || got[0].Row.CashAmount != want {
			t.Errorf("%s read as %+v, want %v", written, got, want)
		}
	}
}

// TestTheFileTheReaderWritesIsRead decodes the file adapter/ibkr's own tests
// hold the Flex reader's output to, byte for byte (test_flex.py,
// DividendTests), so the two sides cannot come to mean different things.
func TestTheFileTheReaderWritesIsRead(t *testing.T) {
	raw, err := os.ReadFile("../../adapter/ibkr/tests/testdata/flex/dividends.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	got := decodeDividends(t, string(raw))
	if len(got) != 3 {
		t.Fatalf("got %d records, want a dividend, its withholding and a restatement", len(got))
	}
	for n, want := range []struct {
		id, posting string
		restatement int
		amount      float64
	}{
		{"ibkr-flex:900000301", event.FlexDividendPosting, 0, 100},
		{"ibkr-flex:900000302", event.FlexWithholdingPosting, 0, -15},
		{"ibkr-flex:900000301:restated:1", event.FlexDividendPosting, 1, 90},
	} {
		r := got[n]
		if r.ID != want.id || r.Row.Posting != want.posting || r.Restatement != want.restatement || r.Row.CashAmount != want.amount {
			t.Errorf("record %d: %+v, want %+v", n, r, want)
		}
	}
}

func TestFlexDividendReversalsKeepTheWholeTransactionID(t *testing.T) {
	for _, tx := range []string{"restated:7", "T:restated"} {
		raw := strings.ReplaceAll(dividendLine+"\n"+restatedDividend("1", "0")+"\n", "D1", tx)
		records, err := event.DecodeFlexDividends([]byte(raw))
		if err != nil || len(records) != 2 {
			t.Errorf("%s: got %d records, %v", tx, len(records), err)
			continue
		}
		for n, r := range records {
			if r.Row.TransactionID != tx || r.Restatement != n {
				t.Errorf("%s record %d: %+v", tx, n, r)
			}
		}
	}
}

func TestPaddedTransactionIDRefusesTheWholeDividendsFile(t *testing.T) {
	for _, tx := range []string{" T-1001", "T-1001 ", "\u00a0T-1001", `T-1001\u001f`} {
		second := strings.ReplaceAll(dividendLine, "D1", tx)
		records, err := event.DecodeFlexDividends([]byte(dividendLine + "\n" + second + "\n"))
		if records != nil || err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "transaction_id") {
			t.Errorf("%q: got %d records, %v, want no records and a line 2 transaction_id error", tx, len(records), err)
		}
	}
}
