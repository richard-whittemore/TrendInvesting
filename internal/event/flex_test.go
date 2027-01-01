package event_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// ledgerLine is one line as the Flex reader writes it (adapter/ibkr/flex.py
// _record): a synthetic deposit of $1,000 on a made-up day.
const ledgerLine = `{"event_time": "2026-06-02T04:00:00Z", "id": "ibkr-flex:T1", "payload": {"amount": 1000.0, "as_of": "2026-06-02T04:00:00Z", "currency": "USD", "equity_before": 20000.0, "transaction_id": "T1"}, "schema_version": 2, "source": "ibkr-flex", "type": "account.cash-movement"}`

func TestTheFlexLedgerIsReadLineByLineAsTheReaderWritesIt(t *testing.T) {
	t.Parallel()

	noted := strings.Replace(ledgerLine, `"type"`, `"note": "an earlier transfer in the same interval was written first; its equity_before omits this one and is not revised", "type"`, 1)
	if _, err := event.DecodeFlexLedger([]byte(noted + "\n")); err != nil {
		t.Errorf("a record with the reader's note: %v", err)
	}
	second := strings.NewReplacer(`T1"`, `T2"`, `1000.0`, `-250.5`, `"equity_before": 20000.0`, `"equity_before": 21000.0, "equity_before_basis": "same-day-snapshot-less-amount"`).Replace(ledgerLine)
	records, err := event.DecodeFlexLedger([]byte(ledgerLine + "\n" + second + "\n"))
	if err != nil {
		t.Fatalf("DecodeFlexLedger: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("got %d records, want 2", len(records))
	}
	first := records[0]
	if first.ID != "ibkr-flex:T1" || !first.Payload.AsOf.Equal(time.Date(2026, 6, 2, 4, 0, 0, 0, time.UTC)) || first.Payload.Amount != 1000 || first.Payload.TransactionID != "T1" {
		t.Errorf("first record: %+v", first)
	}
	if records[1].Payload.Amount != -250.5 || records[1].Payload.EquityBeforeBasis != event.EquityBeforeSameDaySnapshotLessAmount {
		t.Errorf("second record: %+v", records[1])
	}
	if empty, err := event.DecodeFlexLedger(nil); err != nil || len(empty) != 0 {
		t.Errorf("an empty ledger holds nothing: %v %v", empty, err)
	}
}

func TestFlexLedgerRefusesInexactDecimals(t *testing.T) {
	t.Parallel()

	for _, field := range []struct{ name, original string }{
		{"amount", "1000.0"},
		{"equity_before", "20000.0"},
	} {
		for _, token := range []string{"1.0049999999999999", "9007199254740993", "1000000000000000128", "12345678901234567890"} {
			t.Run(field.name+"/"+token, func(t *testing.T) {
				line := strings.Replace(ledgerLine, field.original, token, 1)
				record, err := event.DecodeFlexLedgerLine([]byte(line))
				if err == nil {
					t.Fatalf("accepted %s as amount %v, equity_before %v", token, record.Payload.Amount, record.Payload.EquityBefore)
				}
				if !strings.Contains(err.Error(), field.name) {
					t.Errorf("refusal does not name %s: %v", field.name, err)
				}
			})
		}
	}
}

func TestFlexLedgerAcceptsExactDecimals(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		amount, equity         string
		wantAmount, wantEquity float64
	}{
		{"1.005", "1.0050", 1.005, 1.005},
		{"100", "100.5", 100, 100.5},
		{"-25.75", "1e2", -25.75, 100},
		{"1e+16", "1.0000000000000001e+18", 1e16, 1.0000000000000001e18},
		{"1000000000000000100", "9007199254740992.0", 1.0000000000000001e18, 9007199254740992},
		{"5e-324", "1e-07", 5e-324, 1e-7},
		{"-100", "20000", -100, 20000},
		{"12345678901234567000", "9007199254740992", 1.2345678901234567e19, 9007199254740992},
	} {
		t.Run(tc.amount+"/"+tc.equity, func(t *testing.T) {
			line := strings.NewReplacer("1000.0", tc.amount, "20000.0", tc.equity).Replace(ledgerLine)
			record, err := event.DecodeFlexLedgerLine([]byte(line))
			if err != nil {
				t.Fatal(err)
			}
			if p := record.Payload; p.Amount != tc.wantAmount || p.EquityBefore != tc.wantEquity {
				t.Errorf("amount %v, equity_before %v, want %v and %v", p.Amount, p.EquityBefore, tc.wantAmount, tc.wantEquity)
			}
		})
	}
}

func TestALedgerLineNotAsTheReaderWritesItRefusesTheLedger(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, raw, want string }{
		{"no final newline", ledgerLine, "whole line"},
		{"not json", "nope\n", "line 1"},
		{"another type", strings.Replace(ledgerLine, `"account.cash-movement"`, `"account.snapshot"`, 1) + "\n", "line 1"},
		{"version 1", strings.Replace(ledgerLine, `"schema_version": 2`, `"schema_version": 1`, 1) + "\n", "line 1"},
		{"another source", strings.Replace(ledgerLine, `"ibkr-flex"`, `"fixture"`, 1) + "\n", "line 1"},
		{"an id not the transaction's", strings.Replace(ledgerLine, `"ibkr-flex:T1"`, `"ibkr-flex:T9"`, 1) + "\n", "line 1"},
		{"an event time not the as of", strings.Replace(ledgerLine, `"event_time": "2026-06-02T04:00:00Z"`, `"event_time": "2026-06-03T04:00:00Z"`, 1) + "\n", "line 1"},
		{"an unknown field", strings.Replace(ledgerLine, `"type"`, `"extra": 1, "type"`, 1) + "\n", "line 1"},
		{"an unknown payload field", strings.Replace(ledgerLine, `"amount"`, `"account_id": "x", "amount"`, 1) + "\n", "line 1"},
		{"a zero amount", strings.Replace(ledgerLine, `1000.0`, `0`, 1) + "\n", "line 1"},
		{"a line twice", ledgerLine + "\n" + ledgerLine + "\n", "line 2"},
		{"a note the reader does not write", strings.Replace(ledgerLine, `"type"`, `"note": "edited by hand", "type"`, 1) + "\n", "line 1"},
		{"two values on a line", ledgerLine + " " + ledgerLine + "\n", "line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := event.DecodeFlexLedger([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("DecodeFlexLedger = %v, want an error naming %q", err, tc.want)
			}
		})
	}
}

func TestTheFlexStatusIsReadWithItsCoverage(t *testing.T) {
	t.Parallel()

	read, err := event.DecodeFlexStatus([]byte(`{"checked_at": "2026-06-02T01:30:00Z", "covered_to": "20260601", "postings": 3, "state": "read", "written": 1}`+"\n"), "ira")
	if err != nil {
		t.Fatalf("DecodeFlexStatus: %v", err)
	}
	want := event.FlexStatusPayload{AccountID: "ira", State: event.FlexStateRead, CheckedAt: time.Date(2026, 6, 2, 1, 30, 0, 0, time.UTC), CoveredTo: "20260601"}
	if read != want {
		t.Fatalf("got %+v, want %+v", read, want)
	}
	// The day of a New York time: 20260601 is covered, 20260602 is not.
	if !read.Covers(time.Date(2026, 6, 2, 3, 59, 0, 0, time.UTC)) || read.Covers(time.Date(2026, 6, 2, 4, 0, 0, 0, time.UTC)) {
		t.Errorf("covered to 20260601 covers 1 June in New York and not 2 June")
	}
	aside, err := event.DecodeFlexStatus([]byte(`{"checked_at": "2026-06-02T01:30:00Z", "code": "1019", "reason": "busy", "state": "set-aside"}`), "ira")
	if err != nil || aside.State != event.FlexStateSetAside || aside.CoveredTo != "" {
		t.Fatalf("a set-aside status: %+v %v", aside, err)
	}
	if aside.Covers(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a status that is not read covers no day")
	}
}

func TestAFlexStatusNotAsTheReaderWritesItIsRefused(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		`nope`,
		`{"checked_at": "2026-06-02T01:30:00Z", "state": "read"}`,
		`{"checked_at": "2026-06-02T01:30:00Z", "covered_to": "2026-06-01", "state": "read"}`,
		`{"checked_at": "2026-06-02T01:30:00Z", "covered_to": "20260601", "state": "running"}`,
		`{"checked_at": "2026-06-02T01:30:00Z", "state": "asleep"}`,
		`{"state": "running"}`,
	} {
		if _, err := event.DecodeFlexStatus([]byte(raw), "ira"); err == nil {
			t.Errorf("DecodeFlexStatus(%s) was accepted", raw)
		}
	}
	if err := (event.FlexStatusPayload{State: event.FlexStateRunning, CheckedAt: time.Now()}).Validate(); err == nil {
		t.Errorf("a status names its account")
	}
}

func validFlexStatus() event.FlexStatusPayload {
	return event.FlexStatusPayload{AccountID: "ira", State: event.FlexStateRead, CheckedAt: time.Date(2026, 6, 2, 1, 30, 0, 0, time.UTC), CoveredTo: "20260601"}
}

// pendingResult is a reconciliation that found a cash difference only, as
// Classify states one.
func pendingResult() event.ReconciliationResultPayload {
	return event.ReconciliationResultPayload{
		AccountID: "ira", ReconciliationID: "r1", InputID: "in1", AnchorID: "s1",
		Classification: event.ReconciliationPendingCashRead, Action: event.ReconciliationActionAlert,
		CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{
			{Component: event.ReconciliationComponentCash, Book: 100, Expected: 100, Observed: 200, Residual: 100, Explanations: []string{}},
			{Component: event.ReconciliationComponentPosition, InstrumentID: "SPY", Book: 1, Expected: 1, Observed: 1, Explanations: []string{}, Explained: true},
		},
		Detail: "pending-cash-read: total cash",
	}
}

func TestAPendingCashReadIsACashOnlyDifferenceThatAlertsAndScopesNothing(t *testing.T) {
	t.Parallel()

	if err := pendingResult().Validate(); err != nil {
		t.Fatalf("a pending cash read: %v", err)
	}
	for name, mutate := range map[string]func(*event.ReconciliationResultPayload){
		"degrades": func(p *event.ReconciliationResultPayload) { p.Action = event.ReconciliationActionDegrade },
		"scopes cash": func(p *event.ReconciliationResultPayload) {
			p.ScopeCashComponents = []string{event.ReconciliationComponentCash}
		},
		"cash explained": func(p *event.ReconciliationResultPayload) {
			p.Components[0].Observed, p.Components[0].Residual, p.Components[0].Explained = 100, 0, true
		},
		"a holding differs": func(p *event.ReconciliationResultPayload) {
			p.Components[1].Observed, p.Components[1].Residual, p.Components[1].Explained = 2, 1, false
		},
		"no cash compared": func(p *event.ReconciliationResultPayload) {
			p.CashCompared, p.Currency, p.Components = false, "", p.Components[1:]
		},
	} {
		p := pendingResult()
		mutate(&p)
		if err := p.Validate(); err == nil {
			t.Errorf("%s: a pending cash read that %s was accepted", name, name)
		}
	}
	alert := pendingResult()
	alert.Classification = event.ReconciliationUnexplained
	if err := alert.Validate(); err == nil {
		t.Errorf("only a pending cash read alerts")
	}
}

func TestARepeatOfIsAllowedOnlyOnAPendingCashReadAndItsDecision(t *testing.T) {
	t.Parallel()

	repeat := pendingResult()
	repeat.RepeatOf = "r0"
	if err := repeat.Validate(); err != nil {
		t.Fatalf("a repeated pending cash read naming the first reading: %v", err)
	}
	self := pendingResult()
	self.RepeatOf = self.InputID
	if err := self.Validate(); err == nil {
		t.Errorf("a repeat naming its own input was accepted")
	}
	matched := event.ReconciliationResultPayload{
		AccountID: "ira", ReconciliationID: "r1", InputID: "in1", Classification: event.ReconciliationMatched,
		Action: event.ReconciliationActionContinue, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 1, Expected: 1, Observed: 1, Explanations: []string{}, Explained: true}},
		Detail:     "matched", RepeatOf: "r0",
	}
	if err := matched.Validate(); err == nil {
		t.Errorf("a matched result naming a repeat was accepted")
	}
	halt := event.ReconciliationResultPayload{
		AccountID: "ira", ReconciliationID: "r1", InputID: "in1", Classification: event.ReconciliationUnverifiable,
		Action: event.ReconciliationActionHalt, Unverifiable: []string{"stale"}, Components: []event.ReconciliationComponent{},
		Detail: "unverifiable", RepeatOf: "r0",
	}
	if err := halt.Validate(); err == nil {
		t.Errorf("an unverifiable result naming a repeat was accepted")
	}
	halt.RepeatOf = ""
	if err := halt.Validate(); err != nil {
		t.Fatalf("the halt fixture must be valid without a repeat: %v", err)
	}
}

// costLine is a costs ledger line as the Flex reader writes it
// (adapter/ibkr/flex.py _cost_record): synthetic broker interest received on
// a made-up day.
const costLine = `{"event_time": "2026-06-02T04:00:00Z", "id": "ibkr-flex:C1", "payload": {"amount": 12.34, "as_of": "2026-06-02T04:00:00Z", "currency": "USD", "kind": "interest-received", "transaction_id": "C1"}, "schema_version": 1, "source": "ibkr-flex", "type": "account.cost"}`

// restatedLine is costLine's nth restatement to amount, as the reader writes
// it: the cost's ID with its restatement's number, and a note.
func restatedLine(n, amount string) string {
	return strings.NewReplacer(`"ibkr-flex:C1"`, `"ibkr-flex:C1:restated:`+n+`"`, `"amount": 12.34`, `"amount": `+amount,
		`"type"`, `"note": "restated: was interest-received 12.34 USD on 2026-06-02T04:00:00Z, now interest-received `+amount+` USD on 2026-06-02T04:00:00Z", "type"`).Replace(costLine)
}

func TestTheCostsLedgerIsReadWithEachRestatementAsItsOwnRecord(t *testing.T) {
	t.Parallel()

	fee := strings.NewReplacer(`C1`, `C2`, `12.34`, `-5.0`, `"interest-received"`, `"fee"`).Replace(costLine)
	raw := costLine + "\n" + fee + "\n" + restatedLine("1", "10.0") + "\n" + restatedLine("2", "0.0") + "\n"
	records, err := event.DecodeFlexCosts([]byte(raw))
	if err != nil {
		t.Fatalf("DecodeFlexCosts: %v", err)
	}
	if len(records) != 4 {
		t.Fatalf("got %d records, want 4", len(records))
	}
	if r := records[0]; r.ID != "ibkr-flex:C1" || r.Restatement != 0 || r.Payload.Amount != 12.34 || r.Payload.Kind != event.CostInterestReceived {
		t.Errorf("the cost: %+v", r)
	}
	if r := records[1]; r.ID != "ibkr-flex:C2" || r.Payload.Amount != -5 || r.Payload.Kind != event.CostFee {
		t.Errorf("the fee: %+v", r)
	}
	if r := records[2]; r.ID != "ibkr-flex:C1:restated:1" || r.Restatement != 1 || r.Payload.Amount != 10 {
		t.Errorf("the restatement: %+v", r)
	}
	if r := records[3]; r.ID != "ibkr-flex:C1:restated:2" || r.Restatement != 2 || r.Payload.Amount != 0 {
		t.Errorf("the reversal: %+v", r)
	}
	if empty, err := event.DecodeFlexCosts(nil); err != nil || len(empty) != 0 {
		t.Errorf("an empty costs ledger holds nothing: %v %v", empty, err)
	}
}

func TestACostsLineNotAsTheReaderWritesItRefusesTheCostsLedger(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, raw, want string }{
		{"no final newline", costLine, "whole line"},
		{"not json", "nope\n", "line 1"},
		{"a transfer", ledgerLine + "\n", "line 1"},
		{"another source", strings.Replace(costLine, `"ibkr-flex"`, `"fixture"`, 1) + "\n", "line 1"},
		{"an id not the transaction's", strings.Replace(costLine, `"ibkr-flex:C1"`, `"ibkr-flex:C9"`, 1) + "\n", "line 1"},
		{"an event time not the as of", strings.Replace(costLine, `"event_time": "2026-06-02T04:00:00Z"`, `"event_time": "2026-06-03T04:00:00Z"`, 1) + "\n", "line 1"},
		{"an unknown payload field", strings.Replace(costLine, `"amount"`, `"account_id": "x", "amount"`, 1) + "\n", "line 1"},
		{"a new cost of nothing", strings.Replace(costLine, `12.34`, `0.0`, 1) + "\n", "line 1"},
		{"a kind the reader does not write", strings.Replace(costLine, `"interest-received"`, `"dividend"`, 1) + "\n", "line 1"},
		{"a note on a new cost", strings.Replace(costLine, `"type"`, `"note": "restated: was x", "type"`, 1) + "\n", "line 1"},
		{"a cost twice", costLine + "\n" + costLine + "\n", "line 2"},
		{"a restatement before its cost", restatedLine("1", "10.0") + "\n", "line 1"},
		{"a restatement out of turn", costLine + "\n" + restatedLine("2", "10.0") + "\n", "line 2"},
		{"a restatement with no note", costLine + "\n" + strings.Replace(restatedLine("1", "10.0"), `"note": "restated: was`, `"note": "was`, 1) + "\n", "line 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := event.DecodeFlexCosts([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("DecodeFlexCosts = %v, want an error naming %q", err, tc.want)
			}
		})
	}
}

// TestACostThatStatesNoAmountRefusesTheCostsLedger holds a missing amount
// apart from a stated 0, which on a restatement reverses the cost: a line
// that states none would otherwise cancel a real cost unsaid (ADR 0019,
// "Explained means").
func TestACostThatStatesNoAmountRefusesTheCostsLedger(t *testing.T) {
	t.Parallel()

	restated := restatedLine("1", "10.0")
	for _, tc := range []struct{ name, raw, line string }{
		{"a restatement with no amount", costLine + "\n" + strings.Replace(restated, `"amount": 10.0, `, ``, 1) + "\n", "line 2"},
		{"a restatement of amount null", costLine + "\n" + strings.Replace(restated, `"amount": 10.0`, `"amount": null`, 1) + "\n", "line 2"},
		{"a new cost with no amount", strings.Replace(costLine, `"amount": 12.34, `, ``, 1) + "\n", "line 1"},
		{"a new cost of amount null", strings.Replace(costLine, `"amount": 12.34`, `"amount": null`, 1) + "\n", "line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			records, err := event.DecodeFlexCosts([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.line) || !strings.Contains(err.Error(), "states no amount") {
				t.Fatalf("DecodeFlexCosts = %+v, %v; want an error naming %s and that it states no amount", records, err, tc.line)
			}
			if records != nil {
				t.Errorf("a refused costs ledger gave %d records, want none", len(records))
			}
		})
	}

	for _, zero := range []string{"0", "0.0", "-0.0", "-0"} {
		records, err := event.DecodeFlexCosts([]byte(costLine + "\n" + restatedLine("1", zero) + "\n"))
		if err != nil || len(records) != 2 || records[1].Restatement != 1 || records[1].Payload.Amount != 0 {
			t.Errorf("a restatement to a stated %s = %+v, %v; want a reversal", zero, records, err)
		}
	}
}

// TestACostAmountNotExactAsWrittenRefusesTheCostsLedger holds a cost's
// stated amount to the decimal it decodes to: 1e-400 decodes to 0, which on a
// restatement would reverse the cost, and a large integer to a different
// amount (ADR 0019, "Quantities and unexplained cash residuals both have
// zero tolerance").
func TestACostAmountNotExactAsWrittenRefusesTheCostsLedger(t *testing.T) {
	t.Parallel()

	for _, token := range []string{"1e-400", "-1e-400", "12345678901234567890", "1.0049999999999999"} {
		for _, tc := range []struct{ name, raw, line string }{
			{"a restatement", costLine + "\n" + restatedLine("1", token) + "\n", "line 2"},
			{"a new cost", strings.Replace(costLine, `"amount": 12.34`, `"amount": `+token, 1) + "\n", "line 1"},
		} {
			t.Run(tc.name+"/"+token, func(t *testing.T) {
				t.Parallel()
				records, err := event.DecodeFlexCosts([]byte(tc.raw))
				if err == nil || !strings.Contains(err.Error(), tc.line) || !strings.Contains(err.Error(), "amount") {
					t.Fatalf("DecodeFlexCosts = %+v, %v; want an error naming %s and its amount", records, err, tc.line)
				}
				if records != nil {
					t.Errorf("a refused costs ledger gave %d records, want none", len(records))
				}
			})
		}
	}

	for _, tc := range []struct {
		token string
		want  float64
	}{{"100", 100}, {"-100", -100}, {"12345678901234567000", 1.2345678901234567e19}} {
		records, err := event.DecodeFlexCosts([]byte(costLine + "\n" + restatedLine("1", tc.token) + "\n"))
		if err != nil || len(records) != 2 || records[1].Payload.Amount != tc.want {
			t.Errorf("a restatement to %s = %+v, %v; want amount %v", tc.token, records, err, tc.want)
		}
	}
}

// TestACostsFieldNotSpelledAsTheReaderWritesItRefusesTheCostsLedger holds
// each field of a costs line to one statement under its own name: a JSON
// decoder keeps the last of two and matches a name in any case, so a second
// amount would replace the first unsaid (ADR 0019, "Explained means").
func TestACostsFieldNotSpelledAsTheReaderWritesItRefusesTheCostsLedger(t *testing.T) {
	t.Parallel()

	const twice, unknown = "is stated twice", "is not one the reader writes"
	for _, tc := range []struct{ name, from, to, want string }{
		{"the amount twice", `"amount": 10.0`, `"amount": 10.0, "amount": 0.0`, `"amount" ` + twice},
		{"the amount twice alike", `"amount": 10.0`, `"amount": 10.0, "amount": 10.0`, `"amount" ` + twice},
		{"the amount again in another case", `"amount": 10.0`, `"amount": 10.0, "Amount": 0.0`, `"Amount" ` + unknown},
		{"the amount first in another case", `"amount": 10.0`, `"Amount": 0.0, "amount": 10.0`, `"Amount" ` + unknown},
		{"the amount in another case alone", `"amount": 10.0`, `"Amount": 10.0`, `"Amount" ` + unknown},
		{"the kind twice", `"kind": "interest-received"`, `"kind": "fee", "kind": "interest-received"`, `"kind" ` + twice},
		{"the payload twice", `"payload": {`, `"payload": {}, "payload": {`, `"payload" ` + twice},
		{"the note twice", `"note": `, `"note": "restated: was x", "note": `, `"note" ` + twice},
		{"the record's ID in another case", `"id": `, `"ID": `, `"ID" ` + unknown},
		{"the payload in another case", `"payload": `, `"Payload": `, `"Payload" ` + unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			line := restatedLine("1", "10.0")
			damaged := strings.Replace(line, tc.from, tc.to, 1)
			if damaged == line {
				t.Fatalf("the line does not hold %s", tc.from)
			}
			records, err := event.DecodeFlexCosts([]byte(costLine + "\n" + damaged + "\n"))
			if err == nil || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("DecodeFlexCosts = %+v, %v; want an error naming line 2 and that field %s", records, err, tc.want)
			}
			if records != nil {
				t.Errorf("a refused costs ledger gave %d records, want none", len(records))
			}
		})
	}
}

// TestAFirstCostRecordThatStatesANoteRefusesTheCostsLedger holds the note to
// a restatement, even one that says nothing: the reader writes the field on
// no other record (docs/manual/reconciliation.md, "The costs ledger").
func TestAFirstCostRecordThatStatesANoteRefusesTheCostsLedger(t *testing.T) {
	t.Parallel()

	for _, note := range []string{`null`, `""`, `"restated: was x"`} {
		t.Run(note, func(t *testing.T) {
			t.Parallel()
			records, err := event.DecodeFlexCosts([]byte(strings.Replace(costLine, `{`, `{"note": `+note+`, `, 1) + "\n"))
			if err == nil || !strings.Contains(err.Error(), "line 1") || !strings.Contains(err.Error(), "note") {
				t.Fatalf("DecodeFlexCosts = %+v, %v; want an error naming line 1 and its note", records, err)
			}
		})
	}
}

func TestACostRecordIsCheckedAgainstItsLedgerID(t *testing.T) {
	t.Parallel()

	p := event.CostPayload{Kind: event.CostInterestReceived, Amount: 12.34, Currency: "USD", AsOf: time.Date(2026, 6, 2, 4, 0, 0, 0, time.UTC), TransactionID: "C1"}
	if err := p.ValidateRecord("ibkr-flex:C1"); err != nil {
		t.Errorf("a cost under its own ID: %v", err)
	}
	if err := p.ValidateRecord("ibkr-flex:C1:restated:3"); err != nil {
		t.Errorf("a restatement: %v", err)
	}
	reversed := p
	reversed.Amount = 0
	if err := reversed.ValidateRecord("ibkr-flex:C1:restated:1"); err != nil {
		t.Errorf("a reversal is a restatement to nothing: %v", err)
	}
	for _, tc := range []struct {
		name, id string
		p        event.CostPayload
	}{
		{"a new cost of nothing", "ibkr-flex:C1", reversed},
		{"another transaction's ID", "ibkr-flex:C2", p},
		{"no prefix", "C1", p},
		{"a restatement numbered 0", "ibkr-flex:C1:restated:0", p},
		{"a restatement not numbered", "ibkr-flex:C1:restated:x", p},
	} {
		if err := tc.p.ValidateRecord(tc.id); err == nil {
			t.Errorf("%s: %s validated", tc.name, tc.id)
		}
	}
	base, n, err := event.FlexCostID("ibkr-flex:C1:restated:2", p)
	if err != nil || base != "ibkr-flex:C1" || n != 2 {
		t.Errorf("FlexCostID = %q %d %v", base, n, err)
	}
}
