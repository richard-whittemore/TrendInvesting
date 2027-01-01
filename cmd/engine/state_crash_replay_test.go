package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// The TestStateCrashReplay tests check re-delivery on request after a
// committed group survives a crash (ADR 0027, amendment "re-delivery on
// request" of 2026-10-17, accepted 2026-10-18; ADR 0030 §4). Each
// checkpoint starts from its own copy, before any repeat or conflict. The
// cases are spread over several top-level tests so the engine shards can
// balance them (docs/development.md, "Sharded Go tests").
func TestStateCrashReplayBoost(t *testing.T) {
	crashReplies(t)
	// Each fill case runs here for Boost and in its own test for Momentum.
	for _, fill := range crashFills {
		crashFill(t, "boost", fill)
	}
}

// crashReplyTests names the reply cases each Momentum test runs; these
// cases use the Momentum strategy. Boost runs every other reply case, so a
// new case is covered by default.
var crashReplyTests = map[string][]string{
	"MomentumPaper":    {"order/momentum_paper"},
	"MomentumCalendar": {"order/momentum_calendar"},
}

// crashFillTests names the fill case each Momentum fill test runs; together
// they cover the fill table exactly once.
var crashFillTests = map[string][]string{
	"MomentumFillAccepted": {"accepted"},
	"MomentumFillRefused":  {"refused"},
	"MomentumFillBuyRest":  {"buy_rest"},
	"MomentumFillSellRest": {"sell_rest"},
}

func TestStateCrashReplayMomentumPaper(t *testing.T) {
	crashReplies(t)
}

func TestStateCrashReplayMomentumCalendar(t *testing.T) {
	crashReplies(t)
}

func TestStateCrashReplayMomentumFillAccepted(t *testing.T) {
	crashMomentumFills(t)
}

func TestStateCrashReplayMomentumFillRefused(t *testing.T) {
	crashMomentumFills(t)
}

func TestStateCrashReplayMomentumFillBuyRest(t *testing.T) {
	crashMomentumFills(t)
}

func TestStateCrashReplayMomentumFillSellRest(t *testing.T) {
	crashMomentumFills(t)
}

type crashReply struct {
	name                        string
	setup                       func(*testing.T, *replyPlan)
	sent, applied, wire, stored uint64
}

var crashReplyCases = []crashReply{
	{"order/operator_flex", shiftedRelease, 5, 7, 2, 7},
	{"order/boost_dry", boostRelease, 6, 6, 2, 6},
	{"order/momentum_paper", momentumRelease, 401, 401, 3, 402},
	{"order/momentum_calendar", dualClose, 401, 401, 3, 402},
	{"engine_state", haltReply, 3, 3, 1, 2},
	{"refused/operator_flex", shiftedRefusal, 3, 5, 0, 0},
	{"refused/lifecycle", unshiftedRefusal, 3, 3, 0, 0},
	{"refused/second_bar", secondBar, 5, 5, 1, 4},
	{"quiet_mark", quietReplies, 3, 3, 0, 0},
}

type crashFillCase struct {
	name, id string
	sell     bool
}

var crashFills = []crashFillCase{
	{"accepted", "fill:part", false}, {"refused", "fill:unknown", false},
	{"buy_rest", "fill:rest", false}, {"sell_rest", "fill:rest", true},
}

// crashReplies runs, in table order, the reply cases that crashReplyTests
// selects for the calling top-level test, checking re-delivery on request
// (ADR 0027, amendment "re-delivery on request"; ADR 0030 §4). The selection
// must cover the reply table exactly once and give the test at least one
// reply case.
func crashReplies(t *testing.T) {
	test := crashTestKey(t)
	selected := crashSelected(t, crashReplyNames(), crashReplyTests, "Boost", test)
	for _, tc := range crashReplyCases {
		if !slices.Contains(selected, tc.name) {
			continue
		}
		crashCheckpoints(t, tc.name, func(t *testing.T) *redeliveryPlan {
			strategy, variant := "boost", "config"
			if test != "Boost" {
				strategy, variant = "momentum", "empty"
			}
			p := &redeliveryPlan{replyPlan: &replyPlan{startFixture: firstFixture(t, strategy, variant)}, dual: tc.name == "order/momentum_calendar"}
			p.comp = p.compose(t)
			p.inputs = []event.Envelope{p.comp.configEnvelope}
			tc.setup(t, p.replyPlan)
			p.freeze(t)
			p.checkNumbers(t, tc.sent, tc.applied, tc.wire, tc.stored)
			p.target = p.requests[len(p.requests)-1]
			if p.withheld {
				if !p.requests[2].repeat || p.requests[1].sent.ID != "bar:second" {
					t.Fatal("missing second bar or repeat")
				}
				p.target = p.requests[1]
				p.requests = slices.Delete(p.requests, 2, 3)
			}
			return p
		})
	}
}

// crashMomentumFills runs, for Momentum, the fill cases that crashFillTests
// selects for the calling top-level test.
func crashMomentumFills(t *testing.T) {
	selected := crashSelected(t, crashFillNames(), crashFillTests, "", crashTestKey(t))
	for _, fill := range crashFills {
		if slices.Contains(selected, fill.name) {
			crashFill(t, "momentum", fill)
		}
	}
}

// crashTestPrefix starts the name of every top-level crash replay test; the
// rest of the name is the test's key in crashReplyTests or crashFillTests.
const crashTestPrefix = "TestStateCrashReplay"

// crashTestKey returns the selection key of the top-level test t, so a test
// can only run the cases listed under its own name.
func crashTestKey(t *testing.T) string {
	t.Helper()
	key, ok := strings.CutPrefix(t.Name(), crashTestPrefix)
	if !ok || key == "" || strings.Contains(key, "/") {
		t.Fatalf("%s is not a top-level %s<key> test", t.Name(), crashTestPrefix)
	}
	return key
}

func crashReplyNames() []string {
	names := make([]string, len(crashReplyCases))
	for i, tc := range crashReplyCases {
		names[i] = tc.name
	}
	return names
}

func crashFillNames() []string {
	names := make([]string, len(crashFills))
	for i, fill := range crashFills {
		names[i] = fill.name
	}
	return names
}

// crashSelected returns the case names that test runs, failing when the
// selection does not cover names exactly once.
func crashSelected(t *testing.T, names []string, listed map[string][]string, rest, test string) []string {
	t.Helper()
	tests, err := crashSelect(names, listed, rest)
	if err != nil {
		t.Fatal(err)
	}
	selected, ok := tests[test]
	if !ok {
		t.Fatalf("no crash case selection for %s", test)
	}
	return selected
}

func crashFill(t *testing.T, strategy string, fill crashFillCase) {
	crashCheckpoints(t, fill.name+"/fill_"+strategy, func(t *testing.T) *redeliveryPlan {
		return redeliveryFills(t, strategy, fill.id, fill.sell)
	})
}

// The probe cursor n precedes the frozen suffix only at immediate.
// The fresh mark always follows that suffix (ADR 0027 §4). With pending
// set, the second clearance and T2 are already waiting when the engine
// resumes, so only the request path may deliver them (ADR 0030 §4).
type crashPlan struct {
	*redeliveryPlan
	cut     int
	n, f    uint64
	pending bool
}

func crashCheckpoints(t *testing.T, name string, build func(*testing.T) *redeliveryPlan) {
	checkpoints := []string{"immediate", "after_continuation"}
	if strings.HasSuffix(name, "/operator_flex") {
		checkpoints = append(checkpoints, "pending_at_resume")
	}
	for _, when := range checkpoints {
		t.Run(name+"/"+when, func(t *testing.T) {
			pending := when == "pending_at_resume"
			if pending {
				when = "immediate"
			}
			p := build(t)
			if pending && p.clearance.ID == "" {
				t.Fatal("pending work needs a clearance plan")
			}
			cut := slices.IndexFunc(p.requests, func(q replyRequest) bool { return q.at == p.target.at }) + 1
			if cut == 0 {
				t.Fatal("missing crash target")
			}
			var suffix uint64
			switch p.target.sent.ID {
			case "bar:second", "fill:part":
				suffix = 2
			case "fill:unknown":
				suffix = 1
			}
			n := p.target.at + 1
			f := n + suffix
			if when == "after_continuation" {
				if suffix == 0 {
					p.extend(t, "newer", false)
					f++
				}
				n = f
			}
			p.continueAt(t, when)
			fresh := p.requests[len(p.requests)-1]
			if fresh.sent.Sequence != f || p.requests[p.checkpoint].sent.Sequence != n || fresh.sent.ID != "mark:fresh" {
				t.Fatalf("probe and fresh cursors want %d and %d, got %d and %d", n, f, p.requests[p.checkpoint].sent.Sequence, fresh.sent.Sequence)
			}
			plan := crashPlan{p, cut, n, f, pending}
			var runs [2][2]*crashRun
			var originals [2]crashCopy
			for mode := range originals {
				var destinations []options
				for driver := range runs {
					run := plan.newRun(t, mode == 1)
					run.opts.resumePath = filepath.Join(filepath.Dir(run.opts.logPath), "crash.log")
					run.opts.approvalPath = ""
					runs[driver][mode] = run
					destinations = append(destinations, run.opts)
				}
				originals[mode] = plan.capture(t, destinations, mode == 1)
			}
			for index, driver := range []string{"direct", "socket"} {
				t.Run(driver, func(t *testing.T) {
					var frames [2][][]byte
					for i, mode := range []string{"off", "on"} {
						t.Run(mode, func(t *testing.T) {
							frames[i] = runs[index][i].exerciseCrash(t, driver == "socket", originals[i])
						})
					}
					if frames[0] != nil && frames[1] != nil && !slices.EqualFunc(frames[0], frames[1], bytes.Equal) {
						t.Fatal("writer changed the response stream")
					}
				})
			}
		})
	}
}

// writePending leaves the second clearance and T2 waiting in the inbox
// and the ledger (ADR 0027 §4).
func (r *crashRun) writePending(t *testing.T) {
	o, p := r.opts, r.plan
	startCheck(t, os.WriteFile(filepath.Join(o.operatorDir, p.second.FileName()), p.second.Encode(), 0o600))
	appendFile(t, o.cashLedger, ledgerRecord("T2"))
}

func (r *crashRun) driveCrash(t *testing.T, first []byte) {
	p := r.plan
	fresh := p.requests[len(p.requests)-1]
	advance := func(requests []replyRequest) {
		for _, q := range requests {
			got := r.sendCrash(t, q.sent, q.frame, q.at+1)
			if p.original[q.at-1].reason != "" {
				checkRedeliveryError(t, got, q.sent.Sequence, q.at)
			}
		}
	}
	advance(p.requests[p.cut:p.checkpoint])
	if p.second.ID != "" && !p.pending {
		r.writePending(t)
	}
	checked := r.probes(t, p.n)
	p.probeRecovered(t, checked, first)
	advance(p.requests[p.checkpoint : len(p.requests)-1])
	if p.n != p.f && (p.withheld || p.target.sent.ID == "fill:unknown") {
		p.repeatAt(t, r.probes(t, p.f), first, p.target.at, p.f)
	}
	if r.sink.completed.Load() != p.f {
		t.Fatalf("fresh mark must start at %d", p.f)
	}
	advance([]replyRequest{fresh})
	if p.second.ID != "" {
		t.Run("fresh_shift", func(t *testing.T) {
			f := p.f
			if f != p.n || fresh.at != f+2 || p.inputs[f-1].ID != p.second.ID || p.original[f-1].reason == "" || p.inputs[f].ID != "ibkr-flex:T2" {
				t.Fatal("expected refused clearance, T2 and fresh mark in order")
			}
			r.checkNotes(t, p.clearance, p.second)
			next := f + 3
			send := r.probes(t, next)
			for _, seq := range []uint64{f, f + 2, f + 1, f} {
				in := fresh.sent
				in.Sequence = seq
				if seq == f+1 {
					got := send(t, in, conflictFrame(t, in.ID), next)
					checkRedeliveryError(t, got, seq, 0)
				} else {
					send(t, in, fresh.frame, next)
				}
			}
			for seq := p.target.sent.Sequence; seq <= p.target.at; seq++ {
				p.repeatAt(t, send, first, seq, next)
			}
		})
	}
}

// A shifted refusal reports progress only below the recorded sequence.
// The original send must also match the source decider's actual frame
// (ADR 0027 §4, ADR 0030 §1).
func (p crashPlan) repeatAt(t *testing.T, send redeliverySend, first []byte, seq, next uint64) {
	q := p.target
	in := q.sent
	in.Sequence = seq
	result := p.original[q.at-1]
	got := send(t, in, expectedFrame(t, result.input, seq, q.wire, result.reason), next)
	if result.reason != "" {
		checkRedeliveryError(t, got, seq, q.at)
	}
	if result.reason == "" || seq < q.at || q.sent.Sequence == q.at {
		startCheck(t, frameMismatch(first, got))
	}
}

func (p crashPlan) probeRecovered(t *testing.T, send redeliverySend, first []byte) {
	q := p.target
	s, a := q.sent.Sequence, q.at
	repeat := func(t *testing.T, seq uint64) { p.repeatAt(t, send, first, seq, p.n) }
	t.Run("repeat", func(t *testing.T) {
		for seq := s; seq <= a; seq++ {
			repeat(t, seq)
		}
	})
	refuse := func(t *testing.T, in event.Envelope) {
		got := send(t, in, conflictFrame(t, in.ID), p.n)
		checkRedeliveryError(t, got, in.Sequence, 0)
	}
	conflict := func(t *testing.T, in event.Envelope) {
		refuse(t, in)
		repeat(t, s)
		if s != a {
			repeat(t, a)
			repeat(t, s)
		}
	}
	for _, pos := range []struct {
		name string
		seq  uint64
	}{{"below", s - 1}, {"above", a + 1}, {"next", p.n}} {
		if pos.name == "next" && p.n == a+1 {
			continue
		}
		t.Run("conflict/sequence/"+pos.name, func(t *testing.T) {
			in := q.sent
			in.Sequence = pos.seq
			conflict(t, in)
		})
	}
	if s != a {
		if a != s+2 || p.inputs[s-1].ID != p.clearance.ID || p.inputs[s].ID != "ibkr-flex:T1" {
			t.Fatal("expected clearance and T1")
		}
		for i, name := range []string{"clearance", "T1"} {
			prelude := p.inputs[int(s)-1+i]
			for _, pos := range []string{"recorded", "next"} {
				t.Run("conflict/content/prelude/"+name+"/"+pos, func(t *testing.T) {
					in := p.requests[len(p.requests)-1].sent
					in.ID = prelude.ID
					if pos == "recorded" {
						in.Sequence = prelude.Sequence
					}
					conflict(t, in)
				})
			}
		}
	}
	changes := []string{"correlation", "causation", "recorded_at_1ns", "event_time_1ns"}
	release := q.sent.Type == event.SessionClosedEventType && !p.dual
	switch {
	case p.dual:
		changes = append(changes, "type_only")
	case q.sent.Type == event.MarkRecordedEventType:
		changes = append(changes, "schema_only")
	case release:
		changes = append(changes, "payload", "member_order")
	default:
		changes = append(changes, "payload")
	}
	for seq := s; seq <= a; seq++ {
		base := q.sent
		base.Sequence = seq
		for _, change := range changes {
			t.Run(fmt.Sprintf("conflict/content/%d/%s", seq, change), func(t *testing.T) {
				refuse(t, changedRequest(t, base, change))
				repeat(t, seq)
			})
		}
		if release {
			t.Run(fmt.Sprintf("repeat/same_instant_offset/%d", seq), func(t *testing.T) {
				send(t, changedRequest(t, base, "same_instant_offset"), first, p.n)
			})
		}
	}
}

// Count only the destination's credits, including its recovered prefix
// exactly once. Both modes must reproduce the Apply outcomes and releases
// (ADR 0030 §§1–3).
func (r *crashRun) checkExecutions(t *testing.T, entries []journal.Entry) {
	c := r.p.fill
	if c == nil {
		return
	}
	order := fsOrder(t, c.releases[0], c.cfg.AccountID)
	var credits []event.StateFill
	buys := map[string]bool{}
	for _, e := range entries {
		d := e.Envelope
		switch d.Type {
		case event.AccountStateEventType:
			if !r.enabled {
				t.Fatal("unexpected state with writer off")
			}
			state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			startCheck(t, err)
			credits = append(credits, state.Fills...)
		case event.OrderReleasedEventType:
			if order.Side == event.OrderSideSell && c.cfg.StrategyID == "momentum" && fsOrder(t, d, c.cfg.AccountID).Side == event.OrderSideBuy {
				if d.CausationID != "fill:rest" || buys[d.ID] {
					t.Fatalf("unexpected buy release %s at %s", d.ID, d.CausationID)
				}
				buys[d.ID] = true
			}
		}
	}
	if c.cfg.StrategyID == "momentum" && order.Side == event.OrderSideSell && len(buys) == 0 {
		t.Fatal("missing buys on completing sale")
	}
	if !r.enabled {
		return
	}
	if len(credits) != 2 || credits[0].FillID != "execution:part" || credits[0].InputID != "fill:part" || credits[1].FillID != "execution:rest" || credits[1].InputID != "fill:rest" ||
		credits[0].QuantityScale != order.QuantityScale || credits[1].QuantityScale != order.QuantityScale || credits[0].Quantity+credits[1].Quantity != order.Quantity {
		t.Fatalf("expected only execution:part and execution:rest covering the release, got %d credits", len(credits))
	}
}

// crashSelect assigns each of names to exactly one test: every test in
// listed takes the names it lists and rest, when not empty, takes the
// others. It fails when a listed name is not in names, a name is selected
// twice or not at all, or a test selects nothing.
func crashSelect(names []string, listed map[string][]string, rest string) (map[string][]string, error) {
	owner := map[string]string{}
	tests := map[string][]string{}
	for test, sel := range listed {
		if len(sel) == 0 {
			return nil, fmt.Errorf("%s selects no crash case", test)
		}
		for _, name := range sel {
			if !slices.Contains(names, name) {
				return nil, fmt.Errorf("%s selects missing crash case %q", test, name)
			}
			if prev, ok := owner[name]; ok {
				return nil, fmt.Errorf("crash case %q is selected by both %s and %s", name, prev, test)
			}
			owner[name] = test
		}
		tests[test] = sel
	}
	for _, name := range names {
		if _, ok := owner[name]; ok {
			continue
		}
		if rest == "" {
			return nil, fmt.Errorf("crash case %q is not selected by any test", name)
		}
		tests[rest] = append(tests[rest], name)
	}
	if _, ok := tests[rest]; rest != "" && !ok {
		return nil, fmt.Errorf("%s selects no crash case", rest)
	}
	return tests, nil
}

// TestStateCrashReplaySelections checks that the selections the tests above
// run cover the reply and fill tables exactly once, that every selection key
// is in one table and has its own top-level test calling that table's helper,
// and that crashSelect rejects a bad selection.
func TestStateCrashReplaySelections(t *testing.T) {
	if _, err := crashSelect(crashReplyNames(), crashReplyTests, "Boost"); err != nil {
		t.Error(err)
	}
	if _, err := crashSelect(crashFillNames(), crashFillTests, ""); err != nil {
		t.Error(err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), "state_crash_replay_test.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	// calls holds, for each top-level function, the names of the functions it
	// calls anywhere in its body; direct holds those called as a statement of
	// the body itself, so a call inside a closure or a branch is not direct.
	calls := map[string][]string{}
	direct := map[string][]string{}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
			calls[fn.Name.Name] = []string{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
						calls[fn.Name.Name] = append(calls[fn.Name.Name], id.Name)
					}
				}
				return true
			})
			for _, stmt := range fn.Body.List {
				if expr, ok := stmt.(*ast.ExprStmt); ok {
					if call, ok := ast.Unparen(expr.X).(*ast.CallExpr); ok {
						if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
							direct[fn.Name.Name] = append(direct[fn.Name.Name], id.Name)
						}
					}
				}
			}
		}
	}
	count := func(names []string, want string) int {
		n := 0
		for _, name := range names {
			if name == want {
				n++
			}
		}
		return n
	}
	// A key in two tables would run only the cases of the one its test's
	// helper reads, so each key belongs to one table and its test calls that
	// table's helper.
	helper := map[string]string{"Boost": "crashReplies"}
	for key := range crashReplyTests {
		helper[key] = "crashReplies"
	}
	for key := range crashFillTests {
		if _, ok := helper[key]; ok {
			t.Errorf("crash case selection %s is in more than one table", key)
		}
		helper[key] = "crashMomentumFills"
	}
	for key, want := range helper {
		got, ok := calls[crashTestPrefix+key]
		switch {
		case !ok:
			t.Errorf("crash case selection %s has no test %s%s to run it", key, crashTestPrefix, key)
		case count(got, want) != 1 || count(direct[crashTestPrefix+key], want) != 1:
			t.Errorf("%s%s does not call %s exactly once, directly, for its selection", crashTestPrefix, key, want)
		}
	}
	names := []string{"a", "b", "c"}
	for _, tc := range []struct {
		label  string
		listed map[string][]string
		rest   string
		ok     bool
	}{
		{"rest_takes_the_others", map[string][]string{"One": {"b"}}, "Rest", true},
		{"exact_without_rest", map[string][]string{"One": {"a", "b"}, "Two": {"c"}}, "", true},
		{"unselected_case", map[string][]string{"One": {"a"}, "Two": {"c"}}, "", false},
		{"missing_case", map[string][]string{"One": {"a", "b", "c", "d"}}, "", false},
		{"selected_twice", map[string][]string{"One": {"a", "b"}, "Two": {"b", "c"}}, "", false},
		{"empty_rest", map[string][]string{"One": {"a", "b", "c"}}, "Rest", false},
		{"empty_selection", map[string][]string{"One": {}, "Two": {"a", "b", "c"}}, "", false},
	} {
		if _, err := crashSelect(names, tc.listed, tc.rest); (err == nil) != tc.ok {
			t.Errorf("%s: got error %v, want ok %v", tc.label, err, tc.ok)
		}
	}
}
