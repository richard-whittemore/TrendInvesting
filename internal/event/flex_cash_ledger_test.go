package event_test

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestACashLedgerFieldNotSpelledAsTheReaderWritesItRefusesTheLedger holds
// each field of a cash line to one statement under its own name: a JSON
// decoder keeps the last of two and matches a name in any case, so a second
// amount would replace the first unsaid (ADR 0019, "Explained means").
func TestACashLedgerFieldNotSpelledAsTheReaderWritesItRefusesTheLedger(t *testing.T) {
	t.Parallel()

	const twice, unknown = "is stated twice", "is not one the reader writes"
	noted := strings.NewReplacer(`"T1"`, `"T2"`, `:T1"`, `:T2"`,
		`"type"`, `"note": "a later transfer in the same interval was written first; its equity_before omits this one and is not revised", "type"`,
		`"transaction_id"`, `"equity_before_basis": "next-snapshot-less-amount", "transaction_id"`).Replace(ledgerLine)
	if records, err := event.DecodeFlexLedger([]byte(ledgerLine + "\n" + noted + "\n")); err != nil || len(records) != 2 {
		t.Fatalf("the lines as written = %+v, %v", records, err)
	}
	for _, tc := range []struct{ name, from, to, want string }{
		{"the amount twice", `"amount": 1000.0`, `"amount": 1000.0, "amount": 5.0`, `"amount" ` + twice},
		{"the amount twice alike", `"amount": 1000.0`, `"amount": 1000.0, "amount": 1000.0`, `"amount" ` + twice},
		{"the amount again in another case", `"amount": 1000.0`, `"amount": 1000.0, "Amount": 5.0`, `"Amount" ` + unknown},
		{"the amount in another case alone", `"amount": 1000.0`, `"Amount": 1000.0`, `"Amount" ` + unknown},
		{"the equity before twice", `"equity_before": `, `"equity_before": 1.0, "equity_before": `, `"equity_before" ` + twice},
		{"the basis twice", `"equity_before_basis": `, `"equity_before_basis": "", "equity_before_basis": `, `"equity_before_basis" ` + twice},
		{"the record's ID twice", `"id": `, `"id": "ibkr-flex:T9", "id": `, `"id" ` + twice},
		{"the record's ID in another case", `"id": `, `"ID": `, `"ID" ` + unknown},
		{"the payload twice", `"payload": {`, `"payload": {}, "payload": {`, `"payload" ` + twice},
		{"the note twice", `"note": `, `"note": "", "note": `, `"note" ` + twice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			damaged := strings.Replace(noted, tc.from, tc.to, 1)
			if damaged == noted {
				t.Fatalf("the line does not hold %s", tc.from)
			}
			records, err := event.DecodeFlexLedger([]byte(ledgerLine + "\n" + damaged + "\n"))
			if err == nil || !strings.Contains(err.Error(), "the Flex ledger line 2") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("DecodeFlexLedger = %+v, %v; want an error naming the ledger, line 2 and that field %s", records, err, tc.want)
			}
			if records != nil {
				t.Errorf("a refused ledger gave %d records, want none", len(records))
			}
		})
	}
}

// TestTheCashLedgerTheReaderWritesIsRead decodes every form of line the Flex
// reader writes: adapter/ibkr's own tests hold its writer to the same file,
// byte for byte (test_flex.py), so the two sides cannot come to mean
// different things.
func TestTheCashLedgerTheReaderWritesIsRead(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../../adapter/ibkr/tests/testdata/flex/cash-movements.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	records, err := event.DecodeFlexLedger(raw)
	if err != nil {
		t.Fatalf("DecodeFlexLedger: %v", err)
	}
	if want := bytes.Count(raw, []byte("\n")); len(records) != want || want != 9 {
		t.Fatalf("got %d records of %d lines, want 9 of 9", len(records), want)
	}
	if r := records[8]; r.ID != "ibkr-flex:900000409" || r.Payload.Amount != -400.5 || r.Payload.EquityBeforeBasis != event.EquityBeforeSameDaySnapshotLessAmount {
		t.Errorf("last record: %+v", r)
	}
}

// TestTheCostsLedgerTheReaderWritesIsRead decodes a cost of each kind, a
// restatement and a reversal, in the file adapter/ibkr's own tests hold the
// Flex reader's writer to, byte for byte (test_flex.py).
func TestTheCostsLedgerTheReaderWritesIsRead(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../../adapter/ibkr/tests/testdata/flex/costs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	records, err := event.DecodeFlexCosts(raw)
	if err != nil {
		t.Fatalf("DecodeFlexCosts: %v", err)
	}
	if want := bytes.Count(raw, []byte("\n")); len(records) != want || want != 6 {
		t.Fatalf("got %d records of %d lines, want 6 of 6", len(records), want)
	}
	for n, want := range []struct {
		id, kind    string
		amount      float64
		restatement int
	}{
		{"ibkr-flex:900000501", "commission", -1.25, 0},
		{"ibkr-flex:900000502", "fee", -10, 0},
		{"ibkr-flex:900000503", "interest-paid", -3.5, 0},
		{"ibkr-flex:900000504", "interest-received", 0.75, 0},
		{"ibkr-flex:900000502:restated:1", "fee", -11.5, 1},
		{"ibkr-flex:900000502:restated:2", "fee", 0, 2},
	} {
		if r := records[n]; r.ID != want.id || r.Payload.Kind != want.kind || r.Payload.Amount != want.amount || r.Restatement != want.restatement {
			t.Errorf("record %d = %+v, want %+v", n+1, r, want)
		}
	}
}

// TestALedgerValueNotWrittenAsTheReaderWritesItRefusesTheLedger holds the Go
// readers to what the Flex reader's own check refuses (adapter/ibkr/flex.py
// read_ledger, read_costs): a note or a basis stated with no value, a
// currency not three capital letters, a time in any form but _stamp's, and
// the first second of the year 1, Go's zero time.
func TestALedgerValueNotWrittenAsTheReaderWritesItRefusesTheLedger(t *testing.T) {
	t.Parallel()

	const stamp = `"2026-06-02T04:00:00Z"`
	type damage struct{ name, from, to, want string }
	both := []damage{
		{"a currency in small letters", `"USD"`, `"usd"`, "currency"},
		{"a currency of four letters", `"USD"`, `"USDT"`, "currency"},
	}
	for _, form := range []string{`"2026-06-02T00:00:00-04:00"`, `"2026-06-02T04:00:00+00:00"`, `"2026-06-02T04:00:00.000Z"`, `"0001-01-01T00:00:00Z"`, `null`} {
		both = append(both,
			damage{"both times " + form, stamp, form, "event time"},
			damage{"the event time " + form, `"event_time": ` + stamp, `"event_time": ` + form, "event time"},
			damage{"the as of " + form, `"as_of": ` + stamp, `"as_of": ` + form, "as of"})
	}
	for _, ledger := range []struct {
		name, line string
		decode     func([]byte) (int, error)
		damages    []damage
	}{
		{"cash", ledgerLine, func(raw []byte) (int, error) {
			records, err := event.DecodeFlexLedger(raw)
			return len(records), err
		}, append([]damage{
			{"a null note", `"type"`, `"note": null, "type"`, "note"},
			{"an empty note", `"type"`, `"note": "", "type"`, "note"},
			{"a null basis", `"currency"`, `"equity_before_basis": null, "currency"`, "equity before basis"},
			{"an empty basis", `"currency"`, `"equity_before_basis": "", "currency"`, "equity before basis"},
		}, both...)},
		{"costs", costLine, func(raw []byte) (int, error) {
			records, err := event.DecodeFlexCosts(raw)
			return len(records), err
		}, both},
	} {
		for _, tc := range ledger.damages {
			t.Run(ledger.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				damaged := strings.ReplaceAll(ledger.line, tc.from, tc.to)
				if damaged == ledger.line {
					t.Fatalf("the line does not hold %s", tc.from)
				}
				n, err := ledger.decode([]byte(damaged + "\n"))
				if err == nil || !strings.Contains(err.Error(), "line 1") || !strings.Contains(err.Error(), tc.want) || n != 0 {
					t.Errorf("got %d records, %v; want the ledger refused, naming line 1 and the %s", n, err, tc.want)
				}
			})
		}
	}
}
