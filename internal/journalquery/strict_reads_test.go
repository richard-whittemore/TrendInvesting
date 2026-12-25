package journalquery_test

import (
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// TestARefusalOfAKillSwitchRefusesTheFile: a kill switch is an input the
// queries read but the engine never marks (docs/manual/engine.md, "A venue
// report the engine refuses"), so a mark beside one, whatever input type it
// names, refuses the whole file in both formats rather than standing as a
// refused report of a kind no view can describe.
func TestARefusalOfAKillSwitchRefusesTheFile(t *testing.T) {
	const id = "operator.kill-switch:DU0000000:2026-03-02T21:00:00Z"
	killed := identified(rec{journal.KindInput, event.KillSwitchEventType, event.KillSwitchSchemaVersion, wireAt,
		event.KillSwitchPayload{AccountID: "DU0000000", AsOf: wireAt, Engaged: true, Operator: "owner", Detail: "stop"}}, id)
	for _, named := range []string{event.KillSwitchEventType, event.FillEventType} {
		for format, js := range inBothFormats(t, limitFill("one", "buy", 3, 0, wireAt), killed, markOf(id, named)) {
			line := 3
			if format == "log" {
				line++
			}
			want := fmt.Sprintf("%s: line %d: refusal mark on unsupported input type at input line %d", format, line+1, line)
			for view, query := range allViews {
				tab, err := query(js, journalquery.Filter{})
				if err == nil || err.Error() != want || len(tab.Rows) != 0 {
					t.Errorf("%s/%s/%s: got %d rows and %v, want only %q", named, format, view, len(tab.Rows), err, want)
				}
			}
		}
	}
}

// TestAGroupedMarkOfAnUnknownVersionNamesItsInput: a refusal mark at a
// version this build does not read is refused (ADR 0015), and the error
// locates the mark and the input it is grouped with, as for any other mark
// it cannot read (docs/manual/journal-query.md, "Refused reports").
func TestAGroupedMarkOfAnUnknownVersionNamesItsInput(t *testing.T) {
	fill := limitFill("one", "buy", 3, 0, wireAt)
	state := dec(event.EngineStateEventType, event.EngineStateScopedVersion, wireAt,
		event.EngineStatePayload{State: "halted", Reason: "risk-limit-breached", Detail: "x"})
	mark := dec(event.InputRefusedEventType, 3, wireAt, event.InputRefusedPayload{InputID: "e2", InputType: event.FillEventType, Reason: "for DU0000000"})
	for _, records := range [][]rec{{wireInput(), fill, mark}, {wireInput(), fill, state, mark}} {
		for format, js := range inBothFormats(t, records...) {
			inputLine, markLine := 3, len(records)+1
			if format == "log" {
				inputLine++
				markLine++
			}
			want := fmt.Sprintf("%s: line %d: unsupported refusal mark schema version after input line %d", format, markLine, inputLine)
			for view, query := range allViews {
				tab, err := query(js, journalquery.Filter{})
				if err == nil || err.Error() != want || len(tab.Rows) != 0 {
					t.Errorf("%s/%s: got %d rows and %v, want only %q", format, view, len(tab.Rows), err, want)
				}
			}
		}
	}
	// A mark before any input has no input to name.
	orphan := dec(event.InputRefusedEventType, 3, wireAt, event.InputRefusedPayload{InputID: "e0", InputType: event.FillEventType, Reason: "x"})
	js := []journalquery.Journal{load(t, "orphan", buildVersion(t, markVersion, orphan, wireInput()))}
	if _, err := journalquery.Orders(js, journalquery.Filter{}); err == nil || err.Error() != "orphan: line 2: unsupported refusal mark schema version" {
		t.Errorf("orphan: %v", err)
	}
}

// withDuplicate is r's payload as JSON with field stated a second time.
func withDuplicate(t *testing.T, r rec, field string) rec {
	t.Helper()
	raw, err := json.Marshal(r.payload)
	if err != nil {
		t.Fatal(err)
	}
	r.payload = json.RawMessage(string(raw[:len(raw)-1]) + `,"` + field + `":99}`)
	return r
}

// TestAFillStatingAFieldTwiceIsRefused: encoding/json keeps the last of two
// copies of a key, in any letter case, so a fill stating its quantity twice
// would count whichever came last. It is ambiguous evidence and is refused
// (ADR 0015, fail closed), in every view and both formats.
func TestAFillStatingAFieldTwiceIsRefused(t *testing.T) {
	turtle := rec{journal.KindInput, event.FillEventType, event.FillSchemaVersion, wireAt, event.FillPayload{
		FillID: "t1", ProposalID: "p-1", InstrumentID: "AAA", Kind: event.FillKindEntry, Direction: event.DirectionLong,
		Quantity: 3, Price: 2, Level: 2, FilledAt: wireAt}}
	for name, fill := range map[string]rec{
		"target-weight":        withDuplicate(t, limitFill("one", "buy", 3, 0, wireAt), "quantity"),
		"target-weight, cased": withDuplicate(t, limitFill("one", "buy", 3, 0, wireAt), "Quantity"),
		"fractional":           withDuplicate(t, scaledFill("I", "one", "buy", 30000, 10000, wireAt), "quantity"),
		"turtle":               withDuplicate(t, turtle, "quantity"),
	} {
		for format, raw := range map[string][]byte{
			"journal": build(t, wireInput(), fill),
			"log":     buildLogVersion(t, "s", false, wireInput(), fill),
		} {
			js := []journalquery.Journal{load(t, format, raw)}
			for view, query := range allViews {
				if _, err := query(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "more than once") {
					t.Errorf("%s/%s/%s: %v, want the fill refused for stating a field twice", name, format, view, err)
				}
			}
		}
	}
}

// TestAnUnsupportedQuantityScaleMasksTheAccount: an error naming an account
// masks its number (docs/live-trading/lessons-2026-10.md L12), even one stated
// by a record the queries otherwise pass over.
func TestAnUnsupportedQuantityScaleMasksTheAccount(t *testing.T) {
	unknown := rec{journal.KindInput, "test.unknown", 1, wireAt, json.RawMessage(`{"account_id":"DU0000000","quantity_scale":7}`)}
	js := []journalquery.Journal{load(t, "j", build(t, wireInput(), unknown))}
	for view, query := range aggregationViews {
		_, err := query(js, journalquery.Filter{})
		if err == nil || !strings.Contains(err.Error(), "unsupported quantity scale 7") || strings.Contains(err.Error(), "DU0000000") ||
			!strings.Contains(err.Error(), "…00") {
			t.Errorf("%s: %v, want the scale refused with the account masked", view, err)
		}
	}
}

// firstKeyTwice is r's payload as JSON with its first key stated again, with
// the same value, at the end: it decodes to the same payload, so only the
// repetition can refuse it.
func firstKeyTwice(t *testing.T, r rec) rec {
	t.Helper()
	raw, ok := r.payload.(json.RawMessage)
	if !ok {
		var err error
		if raw, err = json.Marshal(r.payload); err != nil {
			t.Fatal(err)
		}
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("payload %s is not an object", raw)
	}
	key, err := d.Token()
	if err != nil {
		t.Fatal(err)
	}
	var value json.RawMessage
	if err := d.Decode(&value); err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimRight(string(raw), " \t\r\n")
	r.payload = json.RawMessage(trimmed[:len(trimmed)-1] + `,"` + key.(string) + `":` + string(value) + "}")
	return r
}

// TestEveryPayloadStatingAKeyTwiceIsRefused: the rule for fills holds for
// every payload the queries read (ADR 0015, fail closed): encoding/json would
// keep the last copy.
func TestEveryPayloadStatingAKeyTwiceIsRefused(t *testing.T) {
	d := at(time.March, 2)
	released := event.OrderReleasedPayload{AccountID: "I", ClientOrderID: "c1", PlanID: "p", Tag: "t", InstrumentID: "AAA", Side: "sell",
		Quantity: 5, LimitPrice: 2.5, Mode: "paper", Send: true, Figures: cashFigures}
	for name, r := range map[string]rec{
		"approval": {journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, event.OperatorRunApprovedPayload{
			AccountID: "A", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
			ApprovedBy: "owner", ApprovedAt: d, Boost: event.BoostStateInForce{Latched: new(true)},
		}},
		"planned":          dec(event.OrderPlannedEventType, 1, d, plannedPayload("AAA", "buy")),
		"released":         dec(event.OrderReleasedEventType, released.SchemaVersion(), d, released),
		"refused":          engineWire(t, "order-refused.json"),
		"sale withheld":    engineWire(t, "sale-withheld.json"),
		"skipped":          engineWire(t, "order-skipped.json"),
		"limit lifecycle":  limitLifecycle(d),
		"retired":          retiredRec(retiredPayload(5, 0, d)),
		"symbol change":    symbolChange("AAA", "BBB", d),
		"engine state":     dec(event.EngineStateEventType, event.EngineStateScopedVersion, d, event.EngineStatePayload{State: "halted", Reason: "risk-limit-breached", Detail: "x"}),
		"kill switch":      operatorWire(t, "kill-switch.json"),
		"clearance":        operatorWire(t, "rebalance-cleared.json"),
		"split":            split("AAA", 0, d),
		"delisting":        delisting("AAA", d),
		"cash in lieu":     cashInLieu("AAA", "e1", 3, d),
		"delisting exit":   delistingExit(t, "c", "AAA", 3, d),
		"snapshot":         cashSnap(d),
		"positions":        snap(d),
		"turtle lifecycle": {journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleSchemaVersion, d, event.OrderLifecyclePayload{InstrumentID: "AAA", OrderID: "o1", Status: "submitted", Tag: "t", Quantity: 1, StopPrice: 2, OccurredAt: d}},
	} {
		js := []journalquery.Journal{load(t, "j", build(t, wireInput(), firstKeyTwice(t, r)))}
		for view, query := range allViews {
			if _, err := query(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "more than once") {
				t.Errorf("%s/%s: %v, want the payload refused for stating a key twice", name, view, err)
			}
		}
	}
}

// TestALineStatingAKeyTwiceIsRefused: a record line or its envelope stating
// a key twice (two payloads, say) verifies on the copy encoding/json kept, so
// it is refused as ambiguous in both formats (ADR 0015, fail closed; the
// durable reader's Envelope.Ambiguity).
func TestALineStatingAKeyTwiceIsRefused(t *testing.T) {
	fill := limitFill("one", "buy", 3, 0, wireAt)
	for name, mutate := range map[string]func(string) string{
		"payload": func(line string) string {
			return strings.Replace(line, `"envelope":{`, `"envelope":{"payload":{"quantity":99,"account_id":"I"},`, 1)
		},
		// In a durable log the kind is the record's, inside the line.
		"kind": func(line string) string {
			if strings.Contains(line, `"record":{`) {
				return strings.Replace(line, `"record":{`, `"record":{"kind":"decision",`, 1)
			}
			return strings.Replace(line, "{", `{"kind":"decision",`, 1)
		},
		"payload, another case": func(line string) string {
			return strings.Replace(line, `"envelope":{`, `"envelope":{"PayLoad":{"quantity":99,"account_id":"I"},`, 1)
		},
		// U+212A KELVIN SIGN folds to k, as strings.EqualFold matches it.
		"kind, folded": func(line string) string {
			if strings.Contains(line, `"record":{`) {
				return strings.Replace(line, `"record":{`, "\"record\":{\"\u212Aind\":\"decision\",", 1)
			}
			return strings.Replace(line, "{", "{\"\u212Aind\":\"decision\",", 1)
		},
	} {
		for format, raw := range map[string][]byte{
			"journal": build(t, wireInput(), fill),
			"log":     buildLogVersion(t, "s", false, wireInput(), fill),
		} {
			lines := strings.Split(string(raw), "\n")
			found := false
			for i, line := range lines {
				if strings.Contains(line, `"fill_id":"one"`) {
					lines[i], found = mutate(line), true
				}
			}
			if !found {
				t.Fatalf("%s: no fill line in %s", format, raw)
			}
			j, err := journalquery.Load(format, []byte(strings.Join(lines, "\n")))
			if err != nil {
				t.Fatalf("%s/%s: %v, want the file loaded and the record refused when read", name, format, err)
			}
			for view, query := range allViews {
				if _, err := query([]journalquery.Journal{j}, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "more than once") {
					t.Errorf("%s/%s/%s: %v, want the line refused as ambiguous", name, format, view, err)
				}
			}
		}
	}
}

// TestARepeatedQuantityScaleIsRefused: the scale preflight reads every
// record, so a repeated quantity_scale, which would leave the last copy to
// decide, is refused (ADR 0015; ADR 0026 D7-F).
func TestARepeatedQuantityScaleIsRefused(t *testing.T) {
	for name, payload := range map[string]string{
		"same case":    `{"account_id":"I","quantity_scale":7,"quantity_scale":0}`,
		"another case": `{"account_id":"I","Quantity_Scale":7,"quantity_scale":10000}`,
	} {
		unknown := rec{journal.KindInput, "test.unknown", 1, wireAt, json.RawMessage(payload)}
		js := []journalquery.Journal{load(t, "j", build(t, wireInput(), unknown))}
		for view, query := range aggregationViews {
			if _, err := query(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "quantity_scale") {
				t.Errorf("%s/%s: %v, want the repeated scale refused", name, view, err)
			}
		}
	}
}

// TestErrorsNamingAnAccountMaskIt: every journal-query error that names an
// account masks its number, even when the recorded id carries a control or
// invisible character that quoting escapes into letters and digits
// (docs/live-trading/lessons-2026-10.md L12).
func TestErrorsNamingAnAccountMaskIt(t *testing.T) {
	const number, settled = "DU0000000", "DU7654321"
	d := at(time.March, 2)
	for _, prefix := range []string{"", "\t", "\x00", "\u200b"} {
		id := prefix + number
		unknownView := snap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 11})
		p := unknownView.payload.(event.AccountPositionsSnapshotPayload)
		p.AccountID = id
		unknownView.payload = p
		cases := map[string]struct {
			recs []rec
			want []string
		}{
			"mixed scales": {[]rec{scaledFill(id, "f", "buy", 1, 10000, d), scaledSnapshot(id, 1, 0, d)}, []string{"mixed quantity scales", "<account …00>"}},
			"upcast":       {[]rec{scaledSnapshot(id, -1, 0, d), scaledSnapshot(id, 10000, 10000, d)}, []string{"cannot upcast", "<account …00>"}},
			"split view":   {[]rec{unknownView, split("AAA", 0, at(time.March, 3))}, []string{"does not show whether", "<account …00>"}},
			"split ticks":  {[]rec{scaledSnapshot(id, 1, 10000, at(time.January, 1)), split("AAA", 0, at(time.March, 3)), scaledFill(id, "f-1", "sell", 1, 10000, at(time.March, 4))}, []string{"the split of AAA in account", "<account …00>"}},
			"scale":        {[]rec{scaledSnapshot(id, 1, 7, d)}, []string{"unsupported quantity scale", "<account …00>"}},
		}
		if prefix == "" {
			// The settlement names another account than the approval, so
			// each number must be masked on its own.
			cases["approval"] = struct {
				recs []rec
				want []string
			}{[]rec{{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, event.OperatorRunApprovedPayload{
				AccountID: id, PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
				ApprovedBy: "owner", ApprovedAt: d, Boost: event.BoostStateInForce{Latched: new(true)},
				IncidentInForce: &event.IncidentInForce{IncidentID: "engine-state:x:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"}, SaleAttempted: new(true), SaleRetiredAttempts: 1,
					SaleSettlements: []event.NeverSentSettlement{{Log: "run-1.log", Retirement: event.OrderRetiredPayload{AccountID: settled, ClientOrderID: "c"}}}},
			}}}, []string{"the approval is for", "<account …00>", "<account …21>"}}
		}
		for name, c := range cases {
			name := fmt.Sprintf("%s/%q", name, prefix)
			js := []journalquery.Journal{load(t, "j", build(t, c.recs...))}
			named := false
			for view, query := range allViews {
				_, err := query(js, journalquery.Filter{})
				if err == nil {
					continue
				}
				for _, digits := range []string{"0000000", "7654321"} {
					if strings.Contains(err.Error(), digits) {
						t.Errorf("%s/%s: %v names an account unmasked", name, view, err)
					}
				}
				all := true
				for _, w := range c.want {
					all = all && strings.Contains(err.Error(), w)
				}
				named = named || all
			}
			if !named {
				t.Errorf("%s: no view gave all of %q: %v", name, c.want, func() error { _, e := journalquery.Operator(js, journalquery.Filter{}); return e }())
			}
		}
	}
}

// TestANestedKeyStatedTwiceIsRefused: the rule holds at any depth, in an
// object or in an array's objects, in any letter case (ADR 0015, fail closed).
func TestANestedKeyStatedTwiceIsRefused(t *testing.T) {
	d := at(time.March, 2)
	positions := `{"account_id":"I","as_of":"2026-03-02T21:00:00Z","net_liquidation":1,"currency":"USD","positions":[{"instrument_id":"AAA","quantity":1,"Quantity":2}]}`
	released := event.OrderReleasedPayload{AccountID: "I", ClientOrderID: "c1", PlanID: "p", Tag: "t", InstrumentID: "AAA", Side: "sell",
		Quantity: 5, LimitPrice: 2.5, Mode: "paper", Send: true, Figures: cashFigures}
	raw, err := json.Marshal(released)
	if err != nil {
		t.Fatal(err)
	}
	figures := strings.Replace(string(raw), `"figures":{`, `"figures":{"x":1,"X":2,`, 1)
	for name, r := range map[string]rec{
		"in an array":  {journal.KindInput, event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, d, json.RawMessage(positions)},
		"in an object": dec(event.OrderReleasedEventType, released.SchemaVersion(), d, json.RawMessage(figures)),
	} {
		js := []journalquery.Journal{load(t, "j", build(t, wireInput(), r))}
		for view, query := range allViews {
			if _, err := query(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "more than once") {
				t.Errorf("%s/%s: %v, want the nested repetition refused", name, view, err)
			}
		}
	}
}

// growthOf is how many times more processor time load uses on the input of 8n
// keys than on the input of n, for the linear-time checks on the repeated-key
// read (docs/manual/journal-query.md, "Refused reports"). Each input is built
// before any timing starts. A wall-clock ceiling fails on a slow or loaded
// runner; a ratio does not, and it still separates a linear check (about 8)
// from a quadratic one (about 64). The ratio is of the whole process's
// processor time, not elapsed time: on a crowded runner a long timing waits
// for the processor more often than a short one, which inflates an
// elapsed-time ratio, while the work a load does is the same however long it
// waits. The process's other threads (the collector, the race detector) are
// counted too; a collection before each timing keeps the last timing's garbage
// from being charged to the next, and the repeats below ride out background
// work that remains. Nothing else in the process may be working during a
// timing, so a test that uses growthOf never runs in parallel. Each measurement
// alternates the two sizes five times. The minimum for each size dampens
// isolated spikes. To handle a burst that covers a whole measurement, growthOf
// retries when the ratio exceeds linearGrowthLimit, up to three measurements
// in all. It returns the lowest ratio and the number of measurements taken.
func growthOf(t *testing.T, n int, input func(keys int) []byte, load func(raw []byte)) (growth float64, attempts int) {
	t.Helper()
	smallRaw, largeRaw := input(n), input(8*n)
	timed := func(raw []byte) time.Duration {
		runtime.GC()
		start := processorTime(t)
		load(raw)
		return processorTime(t) - start
	}
	growth = math.Inf(1)
	for attempt := range 3 {
		attempts++
		small, large := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
		for range 5 {
			small = min(small, timed(smallRaw))
			large = min(large, timed(largeRaw))
		}
		if small < time.Microsecond || large < time.Microsecond {
			t.Fatalf("a timing used under a microsecond of processor time (n: %v, 8n: %v), too little to measure growth", small, large)
		}
		ratio := float64(large) / float64(small)
		t.Logf("attempt %d: eight times the keys used %.1f times the processor time", attempt+1, ratio)
		growth = min(growth, ratio)
		if growth <= linearGrowthLimit {
			break
		}
	}
	return growth, attempts
}

// processorTime is the processor time this test process has used so far,
// in user and system mode together.
func processorTime(t *testing.T) time.Duration {
	t.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatalf("reading the processor time used: %v", err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// linearGrowthLimit is the most growthOf may report for a check to count as
// linear: three times the linear ratio, well short of the quadratic one.
const linearGrowthLimit = 24

// distinctKeys is n distinct keys, each followed by a comma.
func distinctKeys(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, `"k%d":0,`, i)
	}
	return b.String()
}

// TestALargeObjectIsCheckedForRepeatsInLinearTime: the repeated-key check
// takes time proportional to the header size (docs/manual/journal-query.md,
// "Refused reports"). The journal reader ignores extra fields, so each load
// must succeed after checking all the distinct keys for repeats.
func TestALargeObjectIsCheckedForRepeatsInLinearTime(t *testing.T) {
	head, rest, _ := strings.Cut(string(build(t, wireInput())), "\n")
	var firstErr error
	growth, _ := growthOf(t, 6_250, func(n int) []byte {
		mutated := strings.Replace(head, "{", "{"+distinctKeys(n), 1)
		if mutated == head {
			t.Fatalf("inserting %d keys left the header unchanged", n)
		}
		return []byte(mutated + "\n" + rest)
	}, func(raw []byte) {
		if _, err := journalquery.Load("journal", raw); err != nil && firstErr == nil {
			firstErr = err
		}
	})
	if firstErr != nil {
		t.Fatalf("%v, want the journal read", firstErr)
	}
	if growth > linearGrowthLimit {
		t.Errorf("eight times the keys used %.1f times the processor time, want under %d (linear)", growth, linearGrowthLimit)
	}
}

// TestARecordLineIsCheckedForRepeatsInLinearTime: a record line, or its
// envelope, of many distinct keys is read in time linear in their number, as
// a header of them is (docs/manual/journal-query.md, "Refused reports").
func TestARecordLineIsCheckedForRepeatsInLinearTime(t *testing.T) {
	head, line, _ := strings.Cut(string(build(t, wireInput())), "\n")
	for name, mutate := range map[string]func(keys string) string{
		"line":     func(keys string) string { return strings.Replace(line, "{", "{"+keys, 1) },
		"envelope": func(keys string) string { return strings.Replace(line, `"envelope":{`, `"envelope":{`+keys, 1) },
	} {
		var firstErr error
		growth, _ := growthOf(t, 6_250, func(n int) []byte {
			mutated := mutate(distinctKeys(n))
			if mutated == line {
				t.Fatalf("%s: inserting %d keys left the record unchanged", name, n)
			}
			return []byte(head + "\n" + mutated)
		}, func(raw []byte) {
			if _, err := journalquery.Load("journal", raw); err != nil && firstErr == nil {
				firstErr = err
			}
		})
		if firstErr != nil {
			t.Fatalf("%s: %v, want the journal read", name, firstErr)
		}
		if growth > linearGrowthLimit {
			t.Errorf("%s: eight times the keys used %.1f times the processor time, want under %d (linear)", name, growth, linearGrowthLimit)
		}
	}
}

// TestAHeaderStatingAKeyTwiceIsRefused: the header decides the rules a file
// is read under, so one stating a key twice is refused whole, in both formats.
func TestAHeaderStatingAKeyTwiceIsRefused(t *testing.T) {
	for format, raw := range map[string][]byte{
		"journal": build(t, wireInput()),
		"log":     buildLogVersion(t, "s", false, wireInput()),
	} {
		head, rest, _ := strings.Cut(string(raw), "\n")
		mutated := strings.Replace(head, "{", `{"strategy_version":"x",`, 1) + "\n" + rest
		_, err := journalquery.Load(format, []byte(mutated))
		if err == nil || err.Error() != format+": refused, the header states a key twice" {
			t.Errorf("%s: %v, want the header refused", format, err)
		}
		if _, err := journalquery.LoadFrom(format, strings.NewReader(mutated)); err == nil || err.Error() != format+": refused, the header states a key twice" {
			t.Errorf("%s streamed: %v, want the header refused", format, err)
		}
	}
}

// TestRepeatedKeysInAMarkedFileGiveOnlyTheirLine: a file with a refusal mark
// withholds what it records (docs/manual/journal-query.md, "Refused reports"),
// so each repetition gives only its line and a fixed explanation.
func TestRepeatedKeysInAMarkedFileGiveOnlyTheirLine(t *testing.T) {
	marked := []rec{limitFill("refused", "buy", 1, 0, wireAt), markOf("e1", event.FillEventType)}
	scale := rec{journal.KindInput, "test.unknown", 1, wireAt, json.RawMessage(`{"account_id":"I","quantity_scale":0,"quantity_scale":0}`)}
	field := firstKeyTwice(t, limitFill("two", "buy", 3, 0, wireAt))
	for name, c := range map[string]struct {
		recs []rec
		want string
	}{
		"scale": {append(marked, scale), "journal: line 4: invalid quantity metadata (withheld)"},
		"field": {append(marked, field), "journal: line 4: invalid record payload (withheld)"},
	} {
		js := []journalquery.Journal{load(t, "journal", buildVersion(t, markVersion, c.recs...))}
		if _, err := journalquery.Totals(js, journalquery.Filter{}); err == nil || err.Error() != c.want {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	raw := string(buildVersion(t, markVersion, append(marked, limitFill("three", "buy", 3, 0, wireAt))...))
	raw = strings.Replace(raw, `"envelope":{`, `"envelope":{"payload":{},`, 1)
	js := []journalquery.Journal{load(t, "journal", []byte(raw))}
	if _, err := journalquery.Orders(js, journalquery.Filter{}); err == nil || err.Error() != "journal: line 2: ambiguous record (withheld)" {
		t.Errorf("line: %v, want the ambiguous record withheld", err)
	}
}

// TestARawBackslashBeforeAnAccountNumberIsMasked: text an error prints
// unquoted may hold a backslash before an account number, which is not a
// quote escape there, so the number is masked all the same
// (docs/live-trading/lessons-2026-10.md L12).
func TestARawBackslashBeforeAnAccountNumberIsMasked(t *testing.T) {
	d := at(time.March, 2)
	twice := json.RawMessage(`{"account_id":"I","quantity_scale":0,"quantity_scale":0}`)
	book := rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, event.OperatorRunApprovedPayload{
		AccountID: "I", ApprovedBy: "owner", ApprovedAt: d, Boost: event.BoostStateInForce{Latched: new(true)},
		StartingBook: &event.StartingBook{Positions: []event.AccountPosition{{InstrumentID: `\U12345678`, Quantity: 0}}, TotalCash: 1, Currency: "USD"},
	}}
	for name, c := range map[string]struct {
		recs   []rec
		digits string
	}{
		"record type":           {[]rec{{journal.KindInput, `\U12345678`, 1, d, twice}}, "12345678"},
		"record type, 9 digits": {[]rec{{journal.KindInput, `x\U123456789`, 1, d, twice}}, "123456789"},
		"starting book":         {[]rec{book}, "12345678"},
	} {
		js := []journalquery.Journal{load(t, "j", build(t, c.recs...))}
		refused := false
		for view, query := range allViews {
			_, err := query(js, journalquery.Filter{})
			if err == nil {
				continue
			}
			refused = true
			if strings.Contains(err.Error(), c.digits) {
				t.Errorf("%s/%s: %v names an account unmasked", name, view, err)
			}
		}
		if !refused {
			t.Errorf("%s: no view refused the journal", name)
		}
	}
}

// TestAHeaderLineLongerThanALineMayBeIsRefused: a durable log whose header
// line runs past the 8 MiB a line may take is refused at that line, not read
// from its start (docs/manual/journal-query.md, "Refused reports").
func TestAHeaderLineLongerThanALineMayBeIsRefused(t *testing.T) {
	head, rest, _ := strings.Cut(string(buildLog(t, false, wireInput())), "\n")
	raw := head + strings.Repeat(" ", 8<<20) + "not JSON\n" + rest
	const want = "log: refused, the durable log does not verify at line 1"
	if _, err := journalquery.Load("log", []byte(raw)); err == nil || err.Error() != want {
		t.Errorf("Load: %v, want %q", err, want)
	}
	if _, err := journalquery.LoadFrom("log", strings.NewReader(raw)); err == nil || err.Error() != want {
		t.Errorf("LoadFrom: %v, want %q", err, want)
	}
}
