package event_test

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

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

// TestALedgerLineNotUTF8RefusesTheLedger holds both ledgers to the Flex
// reader's own check (adapter/ibkr/flex.py read_ledger, read_costs): a JSON
// decoder reads a byte that is not UTF-8 as U+FFFD, so two damaged IDs could
// be taken for one and a damaged record for a good one. It reads half a
// surrogate pair escaped alone the same way. U+FFFD written in the file, as
// itself or escaped, is valid text, and is read like any other.
func TestALedgerLineNotUTF8RefusesTheLedger(t *testing.T) {
	t.Parallel()

	cash := func(raw []byte) (ids []string, err error) {
		records, err := event.DecodeFlexLedger(raw)
		for _, r := range records {
			ids = append(ids, r.ID)
		}
		return ids, err
	}
	costs := func(raw []byte) (ids []string, err error) {
		records, err := event.DecodeFlexCosts(raw)
		for _, r := range records {
			ids = append(ids, r.ID)
		}
		return ids, err
	}
	for _, ledger := range []struct {
		name, first, line, from string
		decode                  func([]byte) ([]string, error)
	}{
		{"cash, its transaction ID", ledgerLine, strings.ReplaceAll(ledgerLine, `T1"`, `T2"`), `T2"`, cash},
		{"costs, its transaction ID", costLine, strings.ReplaceAll(costLine, `C1"`, `C2"`), `C2"`, costs},
		{"costs, a restatement's note", costLine, restatedLine("1", "11.5"), `restated: was `, costs},
	} {
		for _, tc := range []struct {
			name, text string
			read       bool
			want       string
		}{
			{"a byte no text holds", "\xff", false, "UTF-8"},
			{"a character cut short", "\xc3", false, "UTF-8"},
			{"half a surrogate pair", "\xed\xa0\x80", false, "UTF-8"},
			{"accented text", "\u00e9\u20ac", true, ""},
			{"a character past U+FFFF", "\U0001f4b0", true, ""},
			{"U+FFFD as written", "\ufffd", true, ""},
			{"the first half of a pair escaped alone", `\ud800`, false, "surrogate"},
			{"the second half of a pair escaped alone", `\uDFFF`, false, "surrogate"},
			{"a pair escaped the wrong way round", `\udcb0\ud83d`, false, "surrogate"},
			{"a first half before another escape", `\ud83d\u00e9`, false, "surrogate"},
			{"a first half after an escaped backslash", `\\\ud83d`, false, "surrogate"},
			{"a whole pair escaped", `\ud83d\udcb0`, true, ""},
			{"U+FFFD escaped", `\ufffd`, true, ""},
			{"an escaped backslash and the letters ud800", `\\ud800`, true, ""},
		} {
			t.Run(ledger.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				to := tc.text + ledger.from
				if strings.HasPrefix(ledger.from, "restated") {
					to = ledger.from + tc.text
				}
				line := strings.ReplaceAll(ledger.line, ledger.from, to)
				if line == ledger.line {
					t.Fatalf("the line does not hold %s", ledger.from)
				}
				ids, err := ledger.decode([]byte(ledger.first + "\n" + line + "\n"))
				if tc.read {
					if err != nil || len(ids) != 2 {
						t.Errorf("got %q, %v; want both records read", ids, err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), tc.want) || ids != nil {
					t.Errorf("got %q, %v; want the ledger refused, naming line 2 and %s", ids, err, tc.want)
				}
			})
		}
	}
}

// A transfer recovered from the journal must carry the identity the engine
// gives a Flex ledger record (DecodeFlexLedgerLine): from ibkr-flex, under
// the prefix and an unpadded, unrestated transaction ID, at its as of.
func TestCheckFlexTransferIdentity(t *testing.T) {
	at := time.Date(2025, 1, 2, 21, 5, 0, 0, time.UTC)
	good := func() (event.Envelope, event.CashMovementPayload) {
		return event.Envelope{ID: event.FlexLedgerIDPrefix + "T1", Source: event.FlexSource, EventTime: at, RecordedAt: at},
			event.CashMovementPayload{AsOf: at, Amount: 1000, Currency: "USD", EquityBefore: 20000, TransactionID: "T1"}
	}
	if in, p := good(); event.CheckFlexTransfer(in, p) != nil {
		t.Fatal("want the reader's own identity accepted")
	}
	// A transaction ID stating U+FFFD as written is its own text.
	if in, p := good(); true {
		p.TransactionID, in.ID = "T1\ufffd", event.FlexLedgerIDPrefix+"T1\ufffd"
		in.Payload = []byte(`{"transaction_id":"T1\ufffd"}`)
		if err := event.CheckFlexTransfer(in, p); err != nil {
			t.Fatalf("want a written U+FFFD accepted: %v", err)
		}
	}
	for name, change := range map[string]func(*event.Envelope, *event.CashMovementPayload){
		"blank": func(in *event.Envelope, p *event.CashMovementPayload) {
			p.TransactionID, in.ID = "", event.FlexLedgerIDPrefix
		},
		"padded_end": func(in *event.Envelope, p *event.CashMovementPayload) {
			p.TransactionID, in.ID = "T1 ", event.FlexLedgerIDPrefix+"T1 "
		},
		"padded_start": func(in *event.Envelope, p *event.CashMovementPayload) {
			p.TransactionID, in.ID = "\tT1", event.FlexLedgerIDPrefix+"\tT1"
		},
		"separator": func(in *event.Envelope, p *event.CashMovementPayload) {
			p.TransactionID, in.ID = "T1\x1f", event.FlexLedgerIDPrefix+"T1\x1f"
		},
		"restated": func(in *event.Envelope, p *event.CashMovementPayload) {
			p.TransactionID, in.ID = "T1"+event.FlexCostRestated+"1", event.FlexLedgerIDPrefix+"T1"+event.FlexCostRestated+"1"
		},
		"other_source": func(in *event.Envelope, _ *event.CashMovementPayload) { in.Source = "operator" },
		"other_id":     func(in *event.Envelope, _ *event.CashMovementPayload) { in.ID = "cash:T1" },
		"event_time":   func(in *event.Envelope, _ *event.CashMovementPayload) { in.EventTime = at.Add(time.Second) },
		"recorded_at":  func(in *event.Envelope, _ *event.CashMovementPayload) { in.RecordedAt = at.Add(time.Second) },
		// Neither the ledger nor the reader supplies provenance links.
		"causation":   func(in *event.Envelope, _ *event.CashMovementPayload) { in.CausationID = "mark:0" },
		"correlation": func(in *event.Envelope, _ *event.CashMovementPayload) { in.CorrelationID = "fixture" },
		// Recorded text that decodes to other text than it states (ADR 0015).
		"lone_surrogate": func(in *event.Envelope, p *event.CashMovementPayload) {
			p.TransactionID, in.ID = "T1\ufffd", event.FlexLedgerIDPrefix+"T1\ufffd"
			in.Payload = []byte(`{"transaction_id":"T1\ud800"}`)
		},
		"not_utf8": func(in *event.Envelope, p *event.CashMovementPayload) {
			p.TransactionID, in.ID = "T1\ufffd", event.FlexLedgerIDPrefix+"T1\ufffd"
			in.Payload = []byte("{\"transaction_id\":\"T1\xff\"}")
		},
	} {
		in, p := good()
		change(&in, &p)
		if err := event.CheckFlexTransfer(in, p); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
	}
}
