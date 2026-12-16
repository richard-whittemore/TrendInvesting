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
	"reflect"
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

	decisionJournal     = "internal/targetweight/testdata/held-one-lot-short.journal.jsonl"
	decisionJournalTest = "internal/targetweight/momentum_d7_held_replay_test.go:TestHeldOneLotShortReplayFixture"

	// turtleOnly holds for a type only the Turtle reducer (internal/strategy)
	// or a backtest of it makes: cmd/engine's registry of live strategies
	// does not hold it.
	turtleOnly = "retired with Turtle (ADR 0029): no live strategy makes it"
)

// wireCoverage names every event type internal/event declares. A live
// program is the IBKR adapter, the data job, the operator tool, the engine
// outside -mode backtest, or a reader of the engine's log (the reporter, the
// dashboard, the restart check). A new type needs an entry here: a fixture
// if a live program sends it to another, else the reason none does.
var wireCoverage = map[string]wireEntry{
	// The IBKR adapter to the engine: its tests write exactly these files
	// (ADR 0025).
	"account.snapshot":          {fixture: adapterFixtures + "account_snapshot.json", test: adapterPayloadTest, payload: func() any { return new(event.AccountPositionsSnapshotPayload) }, version: event.AccountSnapshotPositionsVersion},
	"account.broker.snapshot":   {fixture: adapterFixtures + "broker_snapshot.json", test: adapterPayloadTest, payload: func() any { return new(event.BrokerSnapshotPayload) }, version: event.BrokerSnapshotReadAtVersion},
	"account.reconciliation":    {fixture: adapterFixtures + "reconciliation.json", test: adapterPayloadTest, payload: func() any { return new(event.ReconciliationPayload) }, version: event.ReconciliationSchemaVersion},
	"account.cash-movement":     {fixture: adapterFixtures + "cash_movement.json", test: adapterPayloadTest, payload: func() any { return new(event.CashMovementPayload) }, version: event.CashMovementTransferVersion},
	"account.cost":              {fixture: adapterFixtures + "cost.json", test: adapterPayloadTest, payload: func() any { return new(event.CostPayload) }, version: event.CostSchemaVersion},
	"market.mark.recorded":      {fixture: adapterFixtures + "mark.json", test: adapterPayloadTest, payload: func() any { return new(event.MarkRecordedPayload) }, version: event.MarkRecordedEvidenceVersion},
	"execution.fill":            {fixture: adapterFixtures + "paper_reports.json", test: adapterReportsTest, payload: func() any { return new(event.TargetWeightFillPayload) }},
	"execution.order.lifecycle": {fixture: adapterFixtures + "paper_reports.json", test: adapterReportsTest, payload: func() any { return new(event.LimitOrderLifecyclePayload) }},
	"execution.order.retired":   {fixture: adapterFixtures + "paper_retired.json", test: adapterRetiredTest, payload: func() any { return new(event.OrderRetiredPayload) }},
	// The engine to the IBKR adapter, which sends the order it releases.
	"risk.order.released": {fixture: adapterFixtures + "paper_released.json", test: adapterReportsTest, payload: func() any { return new(event.OrderReleasedPayload) }, version: event.OrderReleasedSchemaVersion},
	// The data job to the engine, through the IBKR adapter: its test streams
	// all six kinds through the contract program.
	"market.session.calendar":  {fixture: dataJobContract, test: dataJobTest},
	"market.universe.snapshot": {fixture: dataJobContract, test: dataJobTest},
	"market.bar.completed":     {fixture: dataJobContract, test: dataJobTest},
	"market.session.closed":    {fixture: dataJobContract, test: dataJobTest},
	"market.close.history":     {fixture: dataJobContract, test: dataJobTest},
	"market.session.retracted": {fixture: dataJobContract, test: dataJobTest},
	// The engine's log to the programs that read it (ADR 0027).
	"strategy.target-weight.configuration": {fixture: engineLog, test: engineLogTest, payload: func() any { return new(event.TargetWeightConfigurationPayload) }},
	"strategy.engine.state":                {fixture: engineLog, test: engineLogTest, payload: func() any { return new(event.EngineStatePayload) }},
	"strategy.targets.decided":             {fixture: decisionJournal, test: decisionJournalTest, payload: func() any { return new(event.TargetsDecidedPayload) }},
	"strategy.order.planned":               {fixture: decisionJournal, test: decisionJournalTest, payload: func() any { return new(event.OrderPlannedPayload) }},
	// Known gaps: sent between live programs, with no fixture.
	"market.mark.unavailable":        {knownGap: "the IBKR adapter (snapshot.py) sends it to the engine"},
	"account.flex-status":            {knownGap: "the Flex reader (flex.py) writes the status file the engine reads it from"},
	"operator.kill-switch":           {knownGap: "the operator tool writes it to the engine's inbox"},
	"operator.rebalance.cleared":     {knownGap: "the operator tool writes it to the engine's inbox"},
	"operator.alert.acknowledged":    {knownGap: "the operator tool writes it to the engine's inbox"},
	"operator.run.approved":          {knownGap: "the operator tool writes the approval file the engine reads; the adapter and the data job read it from the engine's log"},
	"strategy.run.approval-accepted": {knownGap: "the engine logs it; the operator tool's restart check reads it"},
	"strategy.order.skipped":         {knownGap: "the engine logs it; the reporter reads it"},
	"risk.order.refused":             {knownGap: "the engine logs it; the reporter and the IBKR adapter's probe read it"},
	"risk.sale.withheld":             {knownGap: "the engine logs it; the reporter reads it"},
	"risk.margin.alarm":              {knownGap: "the engine logs it; the reporter reads it"},
	"risk.reconciliation.result":     {knownGap: "the engine logs it; the reporter and the IBKR adapter (book_basis.py) read it"},
	// No live program sends these to another.
	"account.margin.reading":                  {noBoundary: "no program sends one yet: the engine only reads it (docs/manual/README.md, \"Built today and not built yet\")"},
	"market.corporate-action":                 {noBoundary: "no live program writes one: the Flex reader keeps dividends in a file of its own (ADR 0019)"},
	"market.instrument-classification":        {noBoundary: "no program writes one: only the retired Turtle reducer reads it (ADR 0009, ADR 0029)"},
	"adapter.run.stopped":                     {noBoundary: "no program writes one: the LEAN adapter that did is retired (ADR 0012, ADR 0029)"},
	"replay.run.completed":                    {noBoundary: "ends a backtest: no live program sends it"},
	"strategy.configuration":                  {noBoundary: turtleOnly},
	"strategy.setup.evaluated":                {noBoundary: turtleOnly},
	"strategy.signal":                         {noBoundary: turtleOnly},
	"strategy.watchlist.published":            {noBoundary: turtleOnly},
	"strategy.universe.eligibility":           {noBoundary: turtleOnly},
	"strategy.trade.proposed":                 {noBoundary: turtleOnly},
	"strategy.add.proposed":                   {noBoundary: turtleOnly},
	"strategy.exit.proposed":                  {noBoundary: turtleOnly},
	"strategy.proposal.declined":              {noBoundary: turtleOnly},
	"strategy.proposal.expired":               {noBoundary: turtleOnly},
	"strategy.protective-stop.set":            {noBoundary: turtleOnly},
	"strategy.exit-order.set":                 {noBoundary: turtleOnly},
	"strategy.campaign.opened":                {noBoundary: turtleOnly},
	"strategy.campaign.unit-added":            {noBoundary: turtleOnly},
	"strategy.campaign.units-stopped":         {noBoundary: turtleOnly},
	"strategy.campaign.evaluated":             {noBoundary: turtleOnly},
	"strategy.campaign.exited":                {noBoundary: turtleOnly},
	"strategy.campaign.cash-in-lieu":          {noBoundary: turtleOnly},
	"strategy.campaign.dividend":              {noBoundary: turtleOnly},
	"strategy.drawdown-step.applied":          {noBoundary: turtleOnly},
	"strategy.notional-account.cash-adjusted": {noBoundary: turtleOnly},
	"strategy.notional-account.rebased":       {noBoundary: turtleOnly},
	"strategy.notional-account.recovered":     {noBoundary: turtleOnly},
	"strategy.instrument.symbol-changed":      {noBoundary: turtleOnly},
}

// wireGaps is how many known gaps wireCoverage holds. Only ever lower it: a
// new type that crosses a boundary comes with its fixture.
const wireGaps = 12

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

// checkFixture checks that entry's fixture exists and holds eventType, and
// that the test it names decodes it.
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
		if found := mentions(program); !found.names[constant] || !found.decodes {
			return fmt.Errorf("the contract program %s does not decode event.%s", entry.fixture, constant)
		}
		return checkPythonTest(repo, entry)
	}
	if entry.payload == nil {
		return fmt.Errorf("the fixture %s needs the payload it decodes into", entry.fixture)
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

// found is what a piece of Go source mentions.
type found struct {
	names    map[string]bool
	literals []string
	// decodes is whether it calls a JSON or journal decoder, and skips
	// whether it can skip its test.
	decodes, skips bool
}

func mentions(nodes ...ast.Node) found {
	f := found{names: map[string]bool{}}
	for _, node := range nodes {
		ast.Inspect(node, func(n ast.Node) bool {
			if value, ok := stringLiteral(n); ok {
				f.literals = append(f.literals, value)
			}
			if name, ok := n.(*ast.Ident); ok {
				f.names[name.Name] = true
			}
			if call, ok := n.(*ast.CallExpr); ok {
				if called, ok := call.Fun.(*ast.SelectorExpr); ok {
					of, _ := called.X.(*ast.Ident)
					switch called.Sel.Name {
					case "Unmarshal", "Decode", "DecodeStrict", "RecoverLog":
						f.decodes = true
					case "Read":
						f.decodes = f.decodes || of != nil && of.Name == "journal"
					case "Skip", "Skipf", "SkipNow":
						f.skips = true
					}
				}
			}
			return true
		})
	}
	return f
}

// checkGoTest checks that entry's Go test, with the functions and values of
// its own package it reaches by name, names the fixture's path and calls a
// decoder, and, for a fixture that states no type, names the payload type.
func checkGoTest(repo fs.FS, entry wireEntry) error {
	file, test, _ := strings.Cut(entry.test, ":")
	if !strings.HasSuffix(file, "_test.go") || !strings.HasPrefix(test, "Test") {
		return fmt.Errorf("%q names no Go test", entry.test)
	}
	files, err := parseGoDir(repo, path.Dir(file), func(string) bool { return true })
	if err != nil {
		return err
	}
	var start ast.Node
	declarations := map[string][]ast.Node{}
	for name, parsed := range files {
		for _, decl := range parsed.Decls {
			if f, ok := decl.(*ast.FuncDecl); ok && f.Body != nil {
				declarations[f.Name.Name] = append(declarations[f.Name.Name], f.Body)
				if name == file && f.Recv == nil && f.Name.Name == test {
					start = f.Body
				}
			}
		}
		for name, value := range packageValues(parsed) {
			if value != nil {
				declarations[name] = append(declarations[name], value)
			}
		}
	}
	if start == nil {
		return fmt.Errorf("%s declares no %s", file, test)
	}
	if mentions(start).skips {
		return fmt.Errorf("%s can be skipped", entry.test)
	}
	reached, seen := []ast.Node{start}, map[string]bool{}
	for i := 0; i < len(reached); i++ {
		for name := range mentions(reached[i]).names {
			if !seen[name] {
				seen[name] = true
				reached = append(reached, declarations[name]...)
			}
		}
	}
	all := mentions(reached...)
	names := slices.ContainsFunc(all.literals, func(literal string) bool {
		for strings.HasPrefix(literal, "../") {
			literal = strings.TrimPrefix(literal, "../")
		}
		return path.Base(literal) == path.Base(entry.fixture) && strings.HasSuffix("/"+entry.fixture, "/"+literal)
	})
	if !names || !all.decodes {
		return fmt.Errorf("%s does not decode %s", entry.test, entry.fixture)
	}
	if payload := reflect.TypeOf(entry.payload()).Elem().Name(); entry.version != 0 && !all.names[payload] {
		return fmt.Errorf("%s does not decode %s as event.%s", entry.test, entry.fixture, payload)
	}
	return nil
}

// checkPythonTest checks that entry's Python test itself runs the contract
// program with go run.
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
			body.WriteString(code + "\n")
		} else if strings.HasPrefix(code, "def "+test+"(") {
			inside, indent = true, at
		}
	}
	if !inside {
		return fmt.Errorf("%s defines no %s", file, test)
	}
	if !strings.Contains(body.String(), `["go", "run", "./`+entry.fixture+`"`) || strings.Contains(body.String(), "skipTest(") {
		return fmt.Errorf("%s does not run %s", entry.test, entry.fixture)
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

// adapterSources returns the two adapters' Python programs, tests left out.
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
		runs     = "class T:\n    def test_cost(self):\n        run([\"go\", \"run\", \"./fixtures/contract.go\"])\n\n    def test_other(self):\n        pass\n"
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
		{name: "fixture no test names", entry: covered, files: map[string]string{"internal/event/cost_test.go": strings.Replace(decodes, "cost.json", "other.json", 1)}, want: "does not decode fixtures/cost.json"},
		{name: "fixture only commented on", entry: covered, files: map[string]string{"internal/event/cost_test.go": strings.Replace(decodes, "load(file)", "/* ../../fixtures/cost.json */ load(``)", 1)}, want: "does not decode fixtures/cost.json"},
		{name: "fixture read and not decoded", entry: covered, files: map[string]string{"internal/event/cost_test.go": strings.Replace(decodes, "json.Unmarshal", "use", 1)}, want: "does not decode fixtures/cost.json"},
		{name: "payload decoded as another type", entry: alone, files: map[string]string{"fixtures/cost.json": payload, "internal/event/cost_test.go": strings.Replace(decodes, "CostPayload", "FillPayload", 1)}, want: "as event.CostPayload"},
		{name: "missing test", entry: covered, files: map[string]string{"internal/event/cost_test.go": "package event_test\n"}, want: "declares no TestCost"},
		{name: "skipped test", entry: covered, files: map[string]string{"internal/event/cost_test.go": strings.Replace(decodes, "{ load", "{ t.Skip(); load", 1)}, want: "can be skipped"},
		{name: "contract without the type", entry: program, files: map[string]string{"fixtures/contract.go": strings.Replace(contract, "CostEventType", "FillEventType", 1)}, want: "does not decode event.CostEventType"},
		{name: "contract the test does not run", entry: program, files: map[string]string{"fixtures/test_cost.py": strings.Replace(runs, "run([", "# run([", 1)}, want: "does not run fixtures/contract.go"},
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
