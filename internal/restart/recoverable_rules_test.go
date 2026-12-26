package restart_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// earlierRules is a synthetic earlier Boost rules version; no fixture here
// is a log any real build recorded (ADR 0016, note of 2026-12-25).
const earlierRules = "1.47.0"

// The production list starts empty, and the readers consult exactly it
// (ADR 0016, note of 2026-12-25).
func TestTheReadersConsultTheEmptyProductionList(t *testing.T) {
	if got := restart.RecoverableBoostRules(); len(got) != 0 {
		t.Fatalf("readers consult %v, want the empty production list", got)
	}
}

// Only a source edit to targetweight.BoostRecoverableRules can list a
// version: the readers' variable is assigned only where it is declared, and
// nothing else in the program names the list (ADR 0016, note of 2026-12-25).
func TestOnlyTheReadersNameTheRecoverableList(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == ".git" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		if strings.Contains(string(src), "BoostRecoverableRules") && rel != "internal/targetweight/handler.go" && rel != "internal/restart/latch.go" {
			t.Errorf("%s names BoostRecoverableRules; only the handler declares it and the restart readers read it", rel)
		}
		if strings.HasPrefix(rel, "internal/restart/") {
			assignsSeam(t, rel, src)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assignsSeam(t *testing.T, rel string, src []byte) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), rel, src, 0)
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range assign.Lhs {
			if id, ok := lhs.(*ast.Ident); ok && id.Name == "recoverableBoostRules" {
				t.Errorf("%s assigns recoverableBoostRules outside its declaration", rel)
			}
		}
		return true
	})
}

// stamped is the Boost approval fixture with both opening inputs stamped
// rules (ADR 0016).
func stamped(t *testing.T, rules, build string) (entries []journal.Entry, approvalID string) {
	t.Helper()
	approval := boostApproval(t, "approval:earlier", true, true)
	approval.Envelope.StrategyVersion = "boost/" + rules + "+" + build
	entries = started(approval)
	entries[0].Envelope.StrategyVersion = approval.Envelope.StrategyVersion
	return entries, approval.Envelope.ID
}

type readings map[string]string

// readAll is every restart reader's outcome on entries for proposal, the
// empty string for an acceptance.
func readAll(entries []journal.Entry, proposal event.OperatorRunApprovedPayload) readings {
	const log = "run-1.log"
	text := func(err error) string {
		if err == nil {
			return ""
		}
		return err.Error()
	}
	end, readErr := restart.ReadEndState(entries, proposal.AccountID, log)
	out := readings{
		"ReadEndState":         text(readErr),
		"CheckApprovedLatch":   text(restart.CheckApprovedLatch(entries, proposal, log)),
		"CheckIncidentInForce": text(restart.CheckIncidentInForce(entries, proposal, log)),
		"CheckSaleAttempt":     text(restart.CheckSaleAttempt(entries, proposal, log)),
		"CheckPendingCash":     text(restart.CheckPendingCash(entries, proposal, log)),
	}
	if readErr == nil {
		out["end"] = strings.Join([]string{boolText(end.Latched), end.IncidentID, end.State, boolText(end.SaleAttempted), end.SaleClientOrderID}, "|")
	}
	return out
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// With the list empty an earlier Boost version refuses in every reader as
// it did before the list existed; listed, the readers derive exactly what
// they derive from the same log under the current rules, refusals included
// (ADR 0016, note of 2026-12-25; ADR 0026, point 5; ADR 0019).
func TestAListedEarlierVersionReadsAsTheCurrentRulesDo(t *testing.T) {
	for name, proposal := range map[string]event.OperatorRunApprovedPayload{
		"restored":         boostApprovalPayload(true, true),
		"latch loosened":   boostApprovalPayload(false, true),
		"attempt un-spent": boostApprovalPayload(true, false),
		"incident dropped": func() event.OperatorRunApprovedPayload {
			p := boostApprovalPayload(true, true)
			p.IncidentInForce = nil
			return p
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			current, _ := stamped(t, targetweight.BoostRulesVersion, "test")
			want := readAll(current, proposal)
			if name == "restored" {
				for reader, w := range want {
					if reader != "end" && w != "" {
						t.Fatalf("base fixture: %s refuses under the current rules: %s", reader, w)
					}
				}
			}
			earlier, id := stamped(t, earlierRules, "test")
			// An unlisted earlier version must still get the refusal text for a version that does not establish the current rules.
			refusal := fmt.Sprintf("recorded strategy version %q does not establish the current Boost rules %s (ADR 0016)", "boost/"+earlierRules+"+test", targetweight.BoostRulesVersion)
			for reader, got := range readAll(earlier, proposal) {
				if reader == "end" {
					t.Errorf("unlisted earlier rules yielded an end state %q", got)
				} else if !strings.Contains(got, id) || !strings.Contains(got, refusal) {
					t.Errorf("unlisted %s = %q, want the unchanged rules refusal %q naming %s", reader, got, refusal, id)
				}
			}
			restart.DeclareRecoverableBoostRules(t, earlierRules)
			got := readAll(earlier, proposal)
			for reader, w := range want {
				if got[reader] != w {
					t.Errorf("listed %s = %q, want %q as under the current rules", reader, got[reader], w)
				}
			}
			if _, ok := got["end"]; ok != (want["end"] != "") {
				t.Errorf("listed end state presence differs from the current rules'")
			}
		})
	}
}

// Listing one version admits no other: newer, unrelated, momentum-stamped
// or undecomposable stamps still refuse, as does any stamp disagreement
// (ADR 0016, note of 2026-12-25: unknown, newer and unlisted versions refuse
// as today).
func TestOnlyAListedBoostVersionIsAdmitted(t *testing.T) {
	restart.DeclareRecoverableBoostRules(t, "1.46.0")
	proposal := boostApprovalPayload(true, true)
	const rulesRefusal = "does not establish the current Boost rules"
	for name, stamp := range map[string]string{
		"unlisted earlier": "boost/" + earlierRules + "+test",
		"newer":            "boost/999.0.0+test",
		"momentum's":       "boost/1.48.0+test",
		"momentum listed":  "momentum/1.46.0+test",
		"no build":         "boost/1.46.0",
		"empty":            "",
		"empty build":      "boost/1.46.0+",
	} {
		t.Run(name, func(t *testing.T) {
			approval := boostApproval(t, "approval:stamp", true, true)
			approval.Envelope.StrategyVersion = stamp
			entries := started(approval)
			entries[0].Envelope.StrategyVersion = stamp
			for reader, got := range readAll(entries, proposal) {
				if reader != "end" && !strings.Contains(got, rulesRefusal) {
					t.Errorf("%s = %q, want %q", reader, got, rulesRefusal)
				}
			}
		})
	}
	for name, stamps := range map[string][2]string{
		"approval listed, configuration current": {"boost/1.46.0+test", boostVersion},
		"approval current, configuration listed": {boostVersion, "boost/1.46.0+test"},
		"listed rules, builds differ":            {"boost/1.46.0+b1", "boost/1.46.0+b2"},
	} {
		t.Run(name, func(t *testing.T) {
			approval := boostApproval(t, "approval:stamp", true, true)
			approval.Envelope.StrategyVersion = stamps[0]
			entries := started(approval)
			entries[0].Envelope.StrategyVersion = stamps[1]
			checkApprovalRefusal(t, entries, proposal, approval.Envelope.ID, "differs from the opening configuration's")
		})
	}
}

// A listed version keeps the two-approval refusal and every strict check
// after the rules (ADR 0016, note of 2026-12-25; ADR 0027, amended
// 2026-10-17; ADR 0015).
func TestAListedVersionKeepsEveryOtherCheck(t *testing.T) {
	proposal := boostApprovalPayload(true, true)
	second := boostApproval(t, "approval:second", false, false)
	entries, _ := stamped(t, earlierRules, "test")
	second.Envelope.StrategyVersion = entries[1].Envelope.StrategyVersion
	twice := slices.Concat(entries, []journal.Entry{second})
	restart.DeclareRecoverableBoostRules(t, earlierRules)
	checkApprovalRefusal(t, twice, proposal, "approval:second", "more than one run approval")

	for _, schema := range []uint32{0, 1, 9} {
		entries, id := stamped(t, earlierRules, "test")
		entries[1].Envelope.SchemaVersion = schema
		checkApprovalRefusal(t, entries, proposal, id, "not one the Boost handler reads")
	}
	other, id := stamped(t, earlierRules, "test")
	other[0].Envelope.Payload = []byte(`{"strategy_id":"boost","account_id":"other"}`)
	checkApprovalRefusal(t, other, proposal, id, "another account")
}
