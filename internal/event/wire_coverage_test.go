package event_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// wireEntry says how one event type's wire form is proved (ADR 0015).
// Exactly one of fixture, noBoundary and knownGap is set.
type wireEntry struct {
	// fixture is the committed file, from the repository root, that both
	// sides of a process boundary are held to: a data file, or a Go contract
	// program (envelope_contract.go) the sender's own tests pipe their output
	// through.
	fixture string
	// test is the test that decodes fixture, "<file>:<test function>": a Go
	// test for a data file, a Python test for a contract program.
	test string
	// payload is the type a data file's payloads decode into.
	payload func() any
	// version is the schema version of a data file that holds payloads alone
	// and so names neither type nor version; 0 for a file of records that
	// state both.
	version uint32
	// decode reads fixture whole, in place of payload and version, for a file
	// whose records are not Envelopes and have a decoder of their own.
	decode func(raw []byte) error
	// noBoundary is why no live program sends the type to another.
	noBoundary string
	// knownGap names the programs the type crosses between with no fixture
	// to hold them to one form.
	knownGap string
}

const (
	adapterFixtures    = "adapter/ibkr/tests/testdata/"
	adapterPayloadTest = "internal/event/reconciliation_test.go:TestTheIBKRAdapterPayloadsDecodeAndValidate"
	adapterReportsTest = "internal/event/order_reports_test.go:TestTheIBKRAdaptersPaperReportsAreReadByOrderReports"
	adapterRetiredTest = "internal/event/order_reports_test.go:TestTheIBKRAdaptersRetirementIsReadByOrderReports"

	dataJobContract = "adapter/marketdata/tests/testdata/envelope_contract.go"
	dataJobTest     = "adapter/marketdata/tests/test_compact.py:test_the_retracted_stream_satisfies_the_go_validators"

	engineLog     = "adapter/marketdata/tests/testdata/boost-fixture.log"
	engineLogTest = "cmd/engine/data_job_log_fixture_test.go:TestTheDataJobsEngineLogFixtureIsTheLogTheEngineWrites"
	// The engine's decisions, as cmd/journal-query reads them.
	decisionJournal     = "internal/targetweight/testdata/held-one-lot-short.journal.jsonl"
	decisionJournalTest = "cmd/journal-query/compatibility_test.go:TestWholeShareViewsMatchMainGolden"

	// The operator tool's inbox records, as the engine reads them.
	operatorFixtures  = "internal/operator/testdata/"
	operatorInboxTest = "cmd/engine/operator_wire_test.go:TestTheEngineReadsTheOperatorToolsInboxFixtures"

	// The engine's wire fixtures, as the reporter reads them.
	engineWire     = "internal/targetweight/testdata/wire/"
	engineWireTest = "internal/report/wire_fixtures_test.go:TestTheReporterReadsTheEnginesWireFixtures"
	// engineDecisionTest reads a momentum month's decision, skip and refusal.
	engineDecisionTest = "internal/report/wire_fixtures_test.go:TestTheReporterReadsTheEnginesDecisionFixtures"

	// turtleOnly holds for a type only the Turtle reducer (internal/strategy)
	// or a backtest of it makes: cmd/engine's registry of live strategies
	// does not hold it.
	turtleOnly = "retired with Turtle (ADR 0029): no live strategy makes it"
)

// flexStatusFile is the Flex reader's status file read by the engine's own
// decoder. The file names neither an account nor an event type: the engine
// adds its own account (event.DecodeFlexStatus).
type flexStatusFile struct{ event.FlexStatusPayload }

func (f *flexStatusFile) UnmarshalJSON(raw []byte) (err error) {
	f.FlexStatusPayload, err = event.DecodeFlexStatus(raw, "boost")
	return err
}

// wireCoverage names every event type internal/event declares. A live
// program is the IBKR adapter, the data job, the operator tool, the engine
// outside -mode backtest, or a reader of the engine's log (the reporter, the
// dashboard, the restart check). A new type needs an entry here: a fixture
// if a live program sends it to another, else the reason none does. The
// table proves one version of each type; the other versions live programs
// send rest on their own contract tests.
var wireCoverage = map[string]wireEntry{
	// The IBKR adapter to the engine: its tests write exactly these files
	// (ADR 0025).
	"account.snapshot":          {fixture: adapterFixtures + "account_snapshot.json", test: adapterPayloadTest, payload: func() any { return new(event.AccountPositionsSnapshotPayload) }, version: event.AccountSnapshotPositionsVersion},
	"account.broker.snapshot":   {fixture: adapterFixtures + "broker_snapshot.json", test: adapterPayloadTest, payload: func() any { return new(event.BrokerSnapshotPayload) }, version: event.BrokerSnapshotReadAtVersion},
	"account.reconciliation":    {fixture: adapterFixtures + "reconciliation.json", test: adapterPayloadTest, payload: func() any { return new(event.ReconciliationPayload) }, version: event.ReconciliationSchemaVersion},
	"account.cash-movement":     {fixture: adapterFixtures + "cash_movement.json", test: adapterPayloadTest, payload: func() any { return new(event.CashMovementPayload) }, version: event.CashMovementTransferVersion},
	"account.cost":              {fixture: adapterFixtures + "cost.json", test: adapterPayloadTest, payload: func() any { return new(event.CostPayload) }, version: event.CostSchemaVersion},
	"account.margin.reading":    {fixture: adapterFixtures + "margin_reading.json", test: adapterPayloadTest, payload: func() any { return new(event.MarginReadingPayload) }, version: event.MarginReadingSchemaVersion},
	"market.mark.recorded":      {fixture: adapterFixtures + "mark.json", test: adapterPayloadTest, payload: func() any { return new(event.MarkRecordedPayload) }, version: event.MarkRecordedEvidenceVersion},
	"market.mark.unavailable":   {fixture: adapterFixtures + "mark_unavailable.json", test: "internal/targetweight/missing_mark_test.go:TestTheHandlerReadsTheAdaptersUnavailableMarkFixture", payload: func() any { return new(event.MarkUnavailablePayload) }, version: event.MarkUnavailableSchemaVersion},
	"execution.fill":            {fixture: adapterFixtures + "paper_reports.json", test: adapterReportsTest, payload: func() any { return new(event.TargetWeightFillPayload) }},
	"execution.order.lifecycle": {fixture: adapterFixtures + "paper_reports.json", test: adapterReportsTest, payload: func() any { return new(event.LimitOrderLifecyclePayload) }},
	"execution.order.retired":   {fixture: adapterFixtures + "paper_retired.json", test: adapterRetiredTest, payload: func() any { return new(event.OrderRetiredPayload) }},
	// The engine's own dividend input (ADR 0019): no program sends one yet.
	"account.dividend": {noBoundary: "no program sends one yet, the Flex reader writes ibkr-flex.dividend records only"},
	// The Flex reader's dividends file to the engine (ADR 0019): the reader's
	// test writes exactly this file. Nothing calls the engine's decoder yet.
	"ibkr-flex.dividend": {fixture: adapterFixtures + "flex/dividends.jsonl", test: "internal/event/flex_dividends_test.go:TestTheFileTheReaderWritesIsRead", decode: func(raw []byte) error { _, err := event.DecodeFlexDividends(raw); return err }},
	// The Flex reader's status file to the engine, which makes the event of it.
	"account.flex-status": {fixture: adapterFixtures + "flex/status.json", test: "cmd/engine/flex_test.go:TestTheEngineReadsTheStatusFileTheFlexReaderWrites", payload: func() any { return new(flexStatusFile) }, version: event.FlexStatusSchemaVersion},
	// The engine to the IBKR adapter, which sends the order it releases.
	"risk.order.released": {fixture: adapterFixtures + "paper_released.json", test: adapterReportsTest, payload: func() any { return new(event.OrderReleasedPayload) }, version: event.OrderReleasedSchemaVersion},
	// The data job to the engine, through the IBKR adapter: the contract
	// program its test streams through decodes all six kinds, and the test
	// passes the program -require-all-kinds, so the stream it writes must
	// carry each of the six and fails when it drops one. This test does not
	// run that program; other callers stream subsets without the flag.
	"market.session.calendar":  {fixture: dataJobContract, test: dataJobTest},
	"market.universe.snapshot": {fixture: dataJobContract, test: dataJobTest},
	"market.bar.completed":     {fixture: dataJobContract, test: dataJobTest},
	"market.session.closed":    {fixture: dataJobContract, test: dataJobTest},
	"market.close.history":     {fixture: dataJobContract, test: dataJobTest},
	"market.session.retracted": {fixture: dataJobContract, test: dataJobTest},
	// The engine's log to the programs that read it (ADR 0027).
	"strategy.target-weight.configuration": {fixture: engineLog, test: engineLogTest, payload: func() any { return new(event.TargetWeightConfigurationPayload) }},
	"strategy.engine.state":                {fixture: engineLog, test: engineLogTest, payload: func() any { return new(event.EngineStatePayload) }},
	"strategy.input.refused":               {fixture: adapterFixtures + "engine_log_refused.jsonl", test: "internal/event/input_refused_test.go:TestTheRefusedInputsLogFixtureDecodes", payload: func() any { return new(event.InputRefusedPayload) }},
	"strategy.order.planned":               {fixture: decisionJournal, test: decisionJournalTest, payload: func() any { return new(event.OrderPlannedPayload) }},
	// The operator tool to the engine, which reads its inbox and approval
	// file; for the approval, the IBKR adapter and the data job read it from
	// the engine's log. The tool's tests write exactly these files
	// (cmd/operator/wire_fixtures_test.go).
	"operator.kill-switch":        {fixture: operatorFixtures + "kill-switch.json", test: operatorInboxTest, payload: func() any { return new(event.KillSwitchPayload) }},
	"operator.rebalance.cleared":  {fixture: operatorFixtures + "rebalance-cleared.json", test: operatorInboxTest, payload: func() any { return new(event.RebalanceClearedPayload) }},
	"operator.alert.acknowledged": {fixture: operatorFixtures + "alert-acknowledged.json", test: operatorInboxTest, payload: func() any { return new(event.AlertAcknowledgedPayload) }},
	"operator.run.approved":       {fixture: "cmd/operator/testdata/run-approved.json", test: "cmd/engine/operator_wire_test.go:TestTheEngineReadsTheOperatorToolsRunApprovalFixture", payload: func() any { return new(event.OperatorRunApprovedPayload) }, version: event.OperatorRunApprovedSchemaVersion},
	// The engine to the reporter, which reads its log: the engine's tests
	// write exactly these files (internal/targetweight/wire_fixtures_test.go).
	// The restart check reads the withheld-sale fixtures
	// (sale-withheld.json, sale-withheld-incident.json) and the
	// reconciliation-result fixtures (reconciliation-result.json,
	// reconciliation-result-pending.json, reconciliation-result-matched.json)
	// in internal/restart/wire_fixtures_test.go, and journal-query reads the
	// same two withheld-sale fixtures in
	// internal/journalquery/wire_fixtures_test.go. journal-query does not
	// decode risk.reconciliation.result, so no fixture holds it to one. The IBKR adapter's
	// book basis is held to the result's fixtures and a matched one beside
	// it (adapter/ibkr/tests/test_reconciliation_result_fixture.py).
	"risk.margin.alarm":          {fixture: engineWire + "margin-alarm.json", test: engineWireTest, payload: func() any { return new(event.MarginAlarmPayload) }},
	"risk.sale.withheld":         {fixture: engineWire + "sale-withheld.json", test: engineWireTest, payload: func() any { return new(event.SaleWithheldPayload) }},
	"risk.reconciliation.result": {fixture: engineWire + "reconciliation-result.json", test: engineWireTest, payload: func() any { return new(event.ReconciliationResultPayload) }},
	// The IBKR adapter's probe is held to the decision and the refusal
	// (adapter/ibkr/tests/test_decision_fixtures.py), and the restart
	// check's latch to a Boost decision beside them
	// (internal/restart/latch_test.go). An entry names one fixture and one
	// test, so nothing here checks that Boost fixture,
	// targets-decided-latched.json, or that its reader's test exists; the
	// engine's tests hold its bytes. The restart check reads
	// targets-decided.json with order-released.json for its rebalance in
	// progress (internal/restart/wire_fixtures_test.go), and journal-query
	// reads order-skipped.json and order-refused.json
	// (internal/journalquery/wire_fixtures_test.go). journal-query does not
	// decode strategy.targets.decided, so no fixture holds it to one.
	"strategy.targets.decided": {fixture: engineWire + "targets-decided.json", test: engineDecisionTest, payload: func() any { return new(event.TargetsDecidedPayload) }},
	"strategy.order.skipped":   {fixture: engineWire + "order-skipped.json", test: engineDecisionTest, payload: func() any { return new(event.OrderSkippedPayload) }},
	"risk.order.refused":       {fixture: engineWire + "order-refused.json", test: engineDecisionTest, payload: func() any { return new(event.OrderRefusedPayload) }},
	// The engine to the operator tool's restart check, which reads the
	// rebalance an accepted approval carried in (ADR 0027, note of 2026-10-28).
	"strategy.run.approval-accepted": {fixture: engineWire + "run-approval-accepted.json", test: "internal/restart/rebalance_handler_test.go:TestTheRestartCheckReadsTheEnginesApprovalAcceptedFixture", payload: func() any { return new(event.RunApprovalAcceptedPayload) }},
	// No live program sends these to another.
	"strategy.account.state":             {noBoundary: "test composition only, no installed writer or reader (ADR 0030 §6)"},
	"market.corporate-action":            {noBoundary: "no live program writes one: the Flex reader keeps dividends in a file of its own (ADR 0019)"},
	"adapter.run.stopped":                {noBoundary: "no program writes one: the LEAN adapter that did is retired (ADR 0012, ADR 0029)"},
	"replay.run.completed":               {noBoundary: "ends a backtest: no live program sends it"},
	"strategy.configuration":             {noBoundary: turtleOnly},
	"strategy.campaign.exited":           {noBoundary: turtleOnly},
	"strategy.campaign.cash-in-lieu":     {noBoundary: turtleOnly},
	"strategy.instrument.symbol-changed": {noBoundary: turtleOnly},
}

// wireGaps is how many known gaps wireCoverage holds. Only ever lower it: a
// new type that crosses a boundary comes with its fixture.
const wireGaps = 0

// TestEveryEventTypeHasAWireFixtureOrAStatedReason holds wireCoverage to the
// source: the event types internal/event declares, the fixtures that prove
// their wire form and the tests that decode those fixtures (ADR 0015).
func TestEveryEventTypeHasAWireFixtureOrAStatedReason(t *testing.T) {
	for _, problem := range checkWireCoverage(os.DirFS("../.."), wireCoverage, wireGaps) {
		t.Error(problem)
	}
}

// checkWireCoverage returns every way table fails to account for the event
// types declared under repo's internal/event, sorted.
func checkWireCoverage(repo fs.FS, table map[string]wireEntry, gaps int) []string {
	declared, problems := declaredEventTypes(repo, "internal/event")
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	for eventType, constant := range declared {
		if _, ok := table[eventType]; !ok {
			report("%s (%s) is declared with no wireCoverage entry: name its fixture, or why no live program sends it to another", eventType, constant)
		}
	}
	recorded, err := recordedTypes(repo)
	if err != nil {
		report("read the adapters' fixtures: %v", err)
	}
	sources, err := adapterSources(repo)
	if err != nil {
		report("read the adapters' sources: %v", err)
	}
	gapsFound := 0
	for eventType, entry := range table {
		constant, ok := declared[eventType]
		if !ok {
			report("%s has a wireCoverage entry but internal/event no longer declares it: remove the entry", eventType)
			continue
		}
		if stated := slices.DeleteFunc([]string{entry.fixture, entry.noBoundary, entry.knownGap}, func(s string) bool { return s == "" }); len(stated) != 1 {
			report("%s states %d of fixture, noBoundary and knownGap, want exactly one", eventType, len(stated))
			continue
		}
		if entry.fixture != "" {
			if err := checkFixture(repo, eventType, constant, entry); err != nil {
				report("%s: %v", eventType, err)
			}
			continue
		}
		if entry.knownGap != "" {
			gapsFound++
		}
		if where := recorded[eventType]; where != "" {
			report("%s is recorded in %s: name that fixture in place of its reason or known gap", eventType, where)
		}
		if entry.noBoundary != "" {
			for name, source := range sources {
				if strings.Contains(source, strconv.Quote(eventType)) {
					report("%s is said to cross no process boundary, but %s names it", eventType, name)
				}
			}
		}
	}
	if gapsFound != gaps {
		report("wireCoverage holds %d known gaps, wireGaps says %d: a new type needs a fixture, and a closed gap lowers the count", gapsFound, gaps)
	}
	slices.Sort(problems)
	return problems
}

// dottedName is the shape of every event type.
var dottedName = regexp.MustCompile(`^[a-z][a-z-]*(\.[a-z][a-z-]*)+$`)

// declaredEventTypes returns each event type the package in dir declares and
// the name that declares it, read from every non-test file whatever its
// build constraint. A type is a package-level XxxEventType; XxxSchemaVersion
// must pair with one. It reports, rather than passes over, a declaration it
// cannot read: a value that is not a string literal, a type declared twice,
// a schema version with no type, or a package-level dotted name under any
// name but XxxEventType and RuleXxx, the rule identifiers.
func declaredEventTypes(repo fs.FS, dir string) (declared map[string]string, problems []string) {
	declared = map[string]string{}
	names, versions := map[string]bool{}, map[string]string{}
	files, err := parseGoDir(repo, dir, func(name string) bool { return !strings.HasSuffix(name, "_test.go") })
	if err != nil {
		return declared, []string{err.Error()}
	}
	for file, parsed := range files {
		for name, value := range packageValues(parsed) {
			at := file + ": " + name
			literal, isString := stringLiteral(value)
			switch {
			case strings.HasSuffix(name, "SchemaVersion"):
				versions[strings.TrimSuffix(name, "SchemaVersion")] = at
			case strings.HasSuffix(name, "EventType") && !isString:
				problems = append(problems, at+" is not a string literal, so its event type cannot be read")
			case strings.HasSuffix(name, "EventType"):
				names[strings.TrimSuffix(name, "EventType")] = true
				if other, twice := declared[literal]; twice {
					problems = append(problems, fmt.Sprintf("%s declares %s, as %s does", at, literal, other))
				}
				declared[literal] = name
			case isString && dottedName.MatchString(literal) && !strings.HasPrefix(name, "Rule"):
				problems = append(problems, fmt.Sprintf("%s is %q, the shape of an event type: name it XxxEventType", at, literal))
			}
		}
	}
	for prefix, at := range versions {
		if !names[prefix] {
			problems = append(problems, fmt.Sprintf("%s has no %sEventType", at, prefix))
		}
	}
	if len(declared) == 0 {
		problems = append(problems, dir+" declares no event type")
	}
	return declared, problems
}

// parseGoDir parses the Go files directly in dir that keep accepts, by path.
func parseGoDir(repo fs.FS, dir string, keep func(name string) bool) (map[string]*ast.File, error) {
	entries, err := fs.ReadDir(repo, dir)
	if err != nil {
		return nil, err
	}
	files := map[string]*ast.File{}
	for _, entry := range entries {
		name := path.Join(dir, entry.Name())
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || !keep(name) {
			continue
		}
		if files[name], err = parseGo(repo, name); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func parseGo(repo fs.FS, name string) (*ast.File, error) {
	raw, err := fs.ReadFile(repo, name)
	if err != nil {
		return nil, err
	}
	return parser.ParseFile(token.NewFileSet(), name, raw, parser.SkipObjectResolution)
}

// packageValues returns file's package-level constants and variables with
// the expression each is given, nil for one given none of its own.
func packageValues(file *ast.File) map[string]ast.Expr {
	values := map[string]ast.Expr{}
	for _, decl := range file.Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range group.Specs {
			if spec, ok := spec.(*ast.ValueSpec); ok {
				for i, name := range spec.Names {
					values[name.Name] = nil
					if i < len(spec.Values) {
						values[name.Name] = spec.Values[i]
					}
				}
			}
		}
	}
	return values
}

func stringLiteral(n ast.Node) (string, bool) {
	literal, ok := n.(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(literal.Value)
	return value, err == nil
}

// checkFixture checks that entry's fixture exists and proves eventType's
// wire form: a data file decodes strictly into the payload and validates, or
// is read whole by its own decoder, and a contract program decodes the type. The test entry names must still exist.
func checkFixture(repo fs.FS, eventType, constant string, entry wireEntry) error {
	raw, err := fs.ReadFile(repo, entry.fixture)
	if err != nil {
		return fmt.Errorf("its fixture cannot be read: %w", err)
	}
	if strings.HasSuffix(entry.fixture, ".go") {
		program, err := parseGo(repo, entry.fixture)
		if err != nil {
			return err
		}
		if names, _ := mentions(program); !names[constant] || !names["Unmarshal"] && !names["Decode"] {
			return fmt.Errorf("the contract program %s does not decode event.%s", entry.fixture, constant)
		}
		return checkPythonTest(repo, entry)
	}
	if entry.decode != nil && (entry.payload != nil || entry.version != 0) {
		return fmt.Errorf("the fixture %s states both a decoder and a payload or version", entry.fixture)
	}
	if entry.payload == nil && entry.decode == nil {
		return fmt.Errorf("the fixture %s needs the payload it decodes into, or its decoder", entry.fixture)
	}
	if entry.decode != nil {
		if err := entry.decode(raw); err != nil {
			return fmt.Errorf("%s is not what its decoder reads: %w", entry.fixture, err)
		}
	}
	if entry.version != 0 {
		if err := decodePayload(raw, entry.version, entry.payload()); err != nil {
			return fmt.Errorf("%s is not its payload: %w", entry.fixture, err)
		}
		return checkGoTest(repo, entry)
	}
	records, err := recordsIn(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", entry.fixture, err)
	}
	found := false
	for _, r := range records {
		if r.eventType != eventType {
			continue
		}
		found = true
		if entry.decode != nil {
			continue
		}
		if err := decodePayload(r.payload, r.version, entry.payload()); err != nil {
			return fmt.Errorf("a record in %s is not its payload: %w", entry.fixture, err)
		}
	}
	if !found {
		return fmt.Errorf("%s holds no record of it", entry.fixture)
	}
	return checkGoTest(repo, entry)
}

// decodePayload decodes raw strictly into payload and validates it at
// version, as the engine does (ADR 0015).
func decodePayload(raw []byte, version uint32, payload any) error {
	if err := event.DecodeStrict(raw, payload); err != nil {
		return err
	}
	switch p := payload.(type) {
	case interface{ ValidateSchema(version uint32) error }:
		return p.ValidateSchema(version)
	case interface{ Validate() error }:
		return p.Validate()
	}
	return fmt.Errorf("%T validates nothing", payload)
}

// wireRecord is one event found in a fixture.
type wireRecord struct {
	eventType string
	version   uint32
	payload   json.RawMessage
}

// recordsIn returns every event in raw, one JSON value or several: each
// object, at any depth, that states a type, a schema version and a payload,
// as an envelope ("type") or the IBKR adapter's record ("event_type").
func recordsIn(raw []byte) ([]wireRecord, error) {
	var records []wireRecord
	var walk func(json.RawMessage)
	walk = func(value json.RawMessage) {
		var list []json.RawMessage
		if json.Unmarshal(value, &list) == nil {
			for _, item := range list {
				walk(item)
			}
			return
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(value, &object) != nil {
			return
		}
		r := wireRecord{payload: object["payload"]}
		name := object["type"]
		if name == nil {
			name = object["event_type"]
		}
		if json.Unmarshal(name, &r.eventType) == nil && json.Unmarshal(object["schema_version"], &r.version) == nil && r.payload != nil {
			records = append(records, r)
			return
		}
		for _, member := range object {
			walk(member)
		}
	}
	for decoder := json.NewDecoder(bytes.NewReader(raw)); ; {
		var value json.RawMessage
		if err := decoder.Decode(&value); errors.Is(err, io.EOF) {
			return records, nil
		} else if err != nil {
			return nil, err
		}
		walk(value)
	}
}

// mentions returns the identifiers and string literals in a piece of Go
// source, comments left out.
func mentions(node ast.Node) (names map[string]bool, literals []string) {
	names = map[string]bool{}
	ast.Inspect(node, func(n ast.Node) bool {
		if value, ok := stringLiteral(n); ok {
			literals = append(literals, value)
		}
		if name, ok := n.(*ast.Ident); ok {
			names[name.Name] = true
		}
		return true
	})
	return names, literals
}

// checkGoTest checks that entry's Go test exists and does not skip itself,
// and that its file names the fixture. That guards against a stale entry
// only: it does not show that the test decodes the fixture. The proof of the
// wire form is checkFixture's own strict decode.
func checkGoTest(repo fs.FS, entry wireEntry) error {
	file, test, _ := strings.Cut(entry.test, ":")
	if !strings.HasSuffix(file, "_test.go") || !strings.HasPrefix(test, "Test") {
		return fmt.Errorf("%q names no Go test", entry.test)
	}
	parsed, err := parseGo(repo, file)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(parsed.Decls, func(decl ast.Decl) bool {
		f, ok := decl.(*ast.FuncDecl)
		return ok && f.Recv == nil && f.Name.Name == test
	})
	if at < 0 {
		return fmt.Errorf("%s declares no %s", file, test)
	}
	if names, _ := mentions(parsed.Decls[at]); names["Skip"] || names["Skipf"] || names["SkipNow"] {
		return fmt.Errorf("%s can be skipped", entry.test)
	}
	if _, literals := mentions(parsed); !slices.ContainsFunc(literals, func(literal string) bool {
		return path.Base(literal) == path.Base(entry.fixture)
	}) {
		return fmt.Errorf("%s does not name %s", file, entry.fixture)
	}
	return nil
}

// withoutComment cuts a Python line at its first '#' that is outside a single-
// or double-quoted string literal, so a flag named only in a trailing comment
// is not mistaken for code.
func withoutComment(line string) string {
	var quote rune // the open quote character, or 0 outside a string
	escaped := false
	for i, r := range line {
		switch {
		case escaped:
			escaped = false
		case quote != 0 && r == '\\':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '"' || r == '\'':
			quote = r
		case r == '#':
			return strings.TrimSpace(line[:i])
		}
	}
	return line
}

// checkPythonTest checks that entry's Python test itself runs the contract
// program with go run and passes it -require-all-kinds as an element of that
// same argv list, so a stream that drops a kind fails the test. Whole-line and
// trailing comments are ignored.
func checkPythonTest(repo fs.FS, entry wireEntry) error {
	file, test, _ := strings.Cut(entry.test, ":")
	raw, err := fs.ReadFile(repo, file)
	if err != nil {
		return fmt.Errorf("its test cannot be read: %w", err)
	}
	if !strings.HasPrefix(path.Base(file), "test_") || !strings.HasPrefix(test, "test_") {
		return fmt.Errorf("%q names no Python test", entry.test)
	}
	var body strings.Builder
	inside, indent := false, 0
	for line := range strings.Lines(string(raw)) {
		code := strings.TrimSpace(line)
		if code == "" || strings.HasPrefix(code, "#") {
			continue
		}
		at := len(line) - len(strings.TrimLeft(line, " "))
		if inside && at <= indent {
			break
		}
		if inside {
			body.WriteString(withoutComment(code) + "\n")
		} else if strings.HasPrefix(code, "def "+test+"(") {
			inside, indent = true, at
		}
	}
	if !inside {
		return fmt.Errorf("%s defines no %s", file, test)
	}
	_, argv, ran := strings.Cut(body.String(), `["go", "run", "./`+entry.fixture+`"`)
	if !ran || strings.Contains(body.String(), "skipTest(") {
		return fmt.Errorf("%s does not run %s", entry.test, entry.fixture)
	}
	argv, _, _ = strings.Cut(argv, "]")
	if !strings.Contains(argv, `"-require-all-kinds"`) {
		return fmt.Errorf("%s does not pass %s -require-all-kinds", entry.test, entry.fixture)
	}
	return nil
}

// recordedTypes returns the event types recorded in the two adapters' data
// files, each with a file that holds it.
func recordedTypes(repo fs.FS) (map[string]string, error) {
	recorded := map[string]string{}
	for _, pattern := range []string{"*.json", "*.jsonl", "*.log"} {
		names, err := fs.Glob(repo, "adapter/*/tests/testdata/"+pattern)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			raw, err := fs.ReadFile(repo, name)
			if err != nil {
				return nil, err
			}
			records, err := recordsIn(raw)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			for _, r := range records {
				recorded[r.eventType] = name
			}
		}
	}
	return recorded, nil
}

// adapterSources returns the two adapters' top-level Python
// files, adapter/*/*.py, tests left out. Go senders and readers are not
// searched, so a reason one of them contradicts is not caught.
func adapterSources(repo fs.FS) (map[string]string, error) {
	names, err := fs.Glob(repo, "adapter/*/*.py")
	if err != nil {
		return nil, err
	}
	sources := map[string]string{}
	for _, name := range names {
		raw, err := fs.ReadFile(repo, name)
		if err != nil {
			return nil, err
		}
		sources[name] = string(raw)
	}
	return sources, nil
}

// TestWireCoverageRefusesEachWayATableFailsItsSource breaks a small
// synthetic repository one way at a time.
func TestWireCoverageRefusesEachWayATableFailsItsSource(t *testing.T) {
	const (
		declares = "package event\n\nconst CostEventType = \"account.cost\"\n\nconst CostSchemaVersion uint32 = 1\n"
		payload  = `{"kind":"commission","amount":-1,"currency":"USD","as_of":"2027-01-13T05:00:00Z","transaction_id":"1"}`
		record   = `{"event_type":"account.cost","schema_version":1,"payload":` + payload + `}`
		decodes  = "package event_test\n\nconst file = \"../../fixtures/cost.json\"\n\nfunc TestCost(t *testing.T) { load(file) }\n\n" +
			"func load(name string) { raw, _ := os.ReadFile(name); json.Unmarshal(raw, new(event.CostPayload)) }\n"
		contract = "package main\n\nfunc main() { if e.Type == event.CostEventType { json.Unmarshal(raw, &p) } }\n"
		runs     = "class T:\n    def test_cost(self):\n        run([\"go\", \"run\", \"./fixtures/contract.go\",\n            \"-require-all-kinds\"])\n\n    def test_other(self):\n        pass\n"
	)
	costs := func() any { return new(event.CostPayload) }
	covered := wireEntry{fixture: "fixtures/cost.json", test: "internal/event/cost_test.go:TestCost", payload: costs}
	alone := covered
	alone.version = 1
	program := wireEntry{fixture: "fixtures/contract.go", test: "fixtures/test_cost.py:test_cost"}
	for _, tc := range []struct {
		name  string
		files map[string]string
		entry wireEntry
		more  map[string]wireEntry
		gaps  int
		want  string
	}{
		{name: "a record fixture passes", entry: covered},
		{name: "a payload fixture passes", entry: alone, files: map[string]string{"fixtures/cost.json": payload}},
		{name: "a contract program passes", entry: program},
		{name: "a reason passes", entry: wireEntry{noBoundary: "x"}},
		{name: "a counted gap passes", entry: wireEntry{knownGap: "x"}, gaps: 1},
		{name: "missing entry", entry: covered, want: "account.new (NewEventType) is declared with no wireCoverage entry",
			files: map[string]string{"internal/event/new.go": "package event\n\nvar (\n\tNewEventType = \"account.new\"\n)\n"}},
		{name: "stale entry", entry: covered, more: map[string]wireEntry{"account.gone": {noBoundary: "x"}}, want: "account.gone has a wireCoverage entry but internal/event no longer declares it"},
		{name: "empty entry", want: "states 0 of"},
		{name: "two claims", entry: wireEntry{noBoundary: "x", knownGap: "x"}, want: "states 2 of"},
		{name: "missing fixture", entry: wireEntry{fixture: "fixtures/none.json", test: covered.test, payload: costs}, want: "its fixture cannot be read"},
		{name: "fixture without the type", entry: covered, files: map[string]string{"fixtures/cost.json": strings.Replace(record, "account.cost", "account.other", 1)}, want: "holds no record of it"},
		{name: "fixture of another payload", entry: alone, files: map[string]string{"fixtures/cost.json": `{"price":1}`}, want: "is not its payload"},
		{name: "record of another payload", entry: covered, files: map[string]string{"fixtures/cost.json": strings.Replace(record, "kind", "sort", 1)}, want: "is not its payload"},
		{name: "decoder and payload", entry: wireEntry{fixture: covered.fixture, test: covered.test, payload: costs, decode: func([]byte) error { return nil }}, want: "states both a decoder and a payload or version"},
		{name: "decoder and version", entry: wireEntry{fixture: covered.fixture, test: covered.test, version: 1, decode: func([]byte) error { return nil }}, want: "states both a decoder and a payload or version"},
		{name: "file its own decoder refuses", entry: wireEntry{fixture: covered.fixture, test: covered.test, decode: func([]byte) error { return errors.New("refused") }}, want: "is not what its decoder reads"},
		{name: "decoded file without the type", entry: wireEntry{fixture: covered.fixture, test: covered.test, decode: func([]byte) error { return nil }}, files: map[string]string{covered.fixture: `{}`}, want: "holds no record of it"},
		{name: "fixture no test names", entry: covered, files: map[string]string{"internal/event/cost_test.go": strings.Replace(decodes, "cost.json", "other.json", 1)}, want: "internal/event/cost_test.go does not name fixtures/cost.json"},
		{name: "fixture only commented on", entry: covered, files: map[string]string{"internal/event/cost_test.go": strings.Replace(decodes, `"../../fixtures/cost.json"`, "`` // \"../../fixtures/cost.json\"", 1)}, want: "internal/event/cost_test.go does not name fixtures/cost.json"},
		{name: "missing test", entry: covered, files: map[string]string{"internal/event/cost_test.go": "package event_test\n"}, want: "declares no TestCost"},
		{name: "skipped test", entry: covered, files: map[string]string{"internal/event/cost_test.go": strings.Replace(decodes, "{ load", "{ t.Skip(); load", 1)}, want: "can be skipped"},
		{name: "contract without the type", entry: program, files: map[string]string{"fixtures/contract.go": strings.Replace(contract, "CostEventType", "FillEventType", 1)}, want: "does not decode event.CostEventType"},
		{name: "contract the test does not run", entry: program, files: map[string]string{"fixtures/test_cost.py": strings.Replace(runs, "run([", "# run([", 1)}, want: "does not run fixtures/contract.go"},
		{name: "contract the test runs without requiring every kind", entry: program, files: map[string]string{"fixtures/test_cost.py": strings.Replace(runs, "-require-all-kinds", "-quiet", 1)}, want: "-require-all-kinds"},
		{name: "contract the test requires every kind only in a trailing comment inside the argv list", entry: program, files: map[string]string{"fixtures/test_cost.py": strings.Replace(runs, ",\n            \"-require-all-kinds\"])", ",  # \"-require-all-kinds\"\n        ])", 1)}, want: "-require-all-kinds"},
		{name: "contract the test requires every kind only in a trailing comment", entry: program, files: map[string]string{"fixtures/test_cost.py": strings.Replace(runs, "\"-require-all-kinds\"])", "\"-quiet\"])  # was \"-require-all-kinds\"", 1)}, want: "-require-all-kinds"},
		{name: "uncounted gap", entry: wireEntry{knownGap: "x"}, want: "holds 1 known gaps, wireGaps says 0"},
		{name: "closed gap still counted", entry: covered, gaps: 1, want: "holds 0 known gaps, wireGaps says 1"},
		{name: "gap with a fixture", entry: wireEntry{knownGap: "x"}, gaps: 1, files: map[string]string{"adapter/ibkr/tests/testdata/cost.json": "[" + record + "]"}, want: "is recorded in adapter/ibkr/tests/testdata/cost.json"},
		{name: "reason an adapter contradicts", entry: wireEntry{noBoundary: "x"}, files: map[string]string{"adapter/ibkr/cost.py": "COST = (\"account.cost\", 1)\n"}, want: "but adapter/ibkr/cost.py names it"},
		{name: "computed type", entry: covered, files: map[string]string{"internal/event/new.go": "package event\n\nconst NewEventType = \"account.\" + \"new\"\n"}, want: "NewEventType is not a string literal"},
		{name: "type declared twice", entry: covered, files: map[string]string{"internal/event/new.go": "package event\n\nconst NewEventType = \"account.cost\"\n"}, want: "declares account.cost, as"},
		{name: "version without a type", entry: covered, files: map[string]string{"internal/event/new.go": "package event\n\nconst NewSchemaVersion uint32 = 1\n"}, want: "has no NewEventType"},
		{name: "type under another name", entry: covered, files: map[string]string{"internal/event/new.go": "package event\n\nconst NewKind = \"account.new\"\n"}, want: "the shape of an event type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := fstest.MapFS{}
			for _, files := range []map[string]string{{
				"internal/event/cost.go": declares, "internal/event/cost_test.go": decodes, "fixtures/cost.json": record,
				"fixtures/contract.go": contract, "fixtures/test_cost.py": runs,
			}, tc.files} {
				for name, content := range files {
					repo[name] = &fstest.MapFile{Data: []byte(content)}
				}
			}
			table := map[string]wireEntry{"account.cost": tc.entry}
			for eventType, entry := range tc.more {
				table[eventType] = entry
			}
			problems := checkWireCoverage(repo, table, tc.gaps)
			if tc.want == "" && len(problems) != 0 || tc.want != "" && (len(problems) != 1 || !strings.Contains(problems[0], tc.want)) {
				t.Errorf("problems %q, want exactly one holding %q, or none if empty", problems, tc.want)
			}
		})
	}
}
