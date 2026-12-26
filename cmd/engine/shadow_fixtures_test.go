package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
)

var addShadowLogs = flag.Bool("add-shadow-logs", false,
	"record a synthetic durable log for each live strategy whose current rules version has none in testdata/shadow-replay; an existing log is never rewritten")

// shadowLogsDir holds the committed synthetic durable logs the release and
// the nightly run on main shadow-replay (docs/manual/shadow-replay.md, "In
// the release and nightly on main"). Each was recorded by the real engine
// from invented inputs, so it names no real broker account (the filled
// paper run names the placeholder paperPlaceholderAccount) and holds no
// market price. Each is named <strategy>-<rules version>.log, or
// <strategy>-<rules version>-<run>.log for a strategy's further runs
// (furtherShadowRuns); SHA256SUMS beside them pins each log's SHA-256
// (shadowLogsSums).
const shadowLogsDir = "testdata/shadow-replay"

// shadowLogsExpected is the declarations file the committed logs are
// replayed with when it exists: a change that decides a committed log
// differently under the same rules version declares it there, tied to its
// ADR or manual section (docs/manual/shadow-replay.md, "Declaring an
// expected difference").
const shadowLogsExpected = shadowLogsDir + "/expected.json"

// currentRulesOf is the rules version this build records for strategy id,
// read from the strategy version it composes (ADR 0016).
func currentRulesOf(t *testing.T, id string) string {
	t.Helper()
	path, ok := recordedConfigurations[id]
	if !ok {
		t.Fatalf("no synthetic configuration for the registry entry %q", id)
	}
	comp, err := compose(path, "fixture", time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("compose %s: %v", path, err)
	}
	_, rules, _, err := event.DecomposeStrategyVersion(comp.strategyVersion)
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

// TestEveryLiveStrategyHasACommittedLogUnderItsCurrentRules: the committed
// logs hold, for every strategy in the registry (ADR 0029, point 2), a run
// recorded under the rules version this build decides by, so the release's
// replay gates the current rules and not only older ones
// (docs/manual/shadow-replay.md, "Logs recorded under older rules"). A
// rules version change adds its log with -add-shadow-logs; the logs of
// older rules stay, replayed and reported (AGENTS.md rule 6).
func TestEveryLiveStrategyHasACommittedLogUnderItsCurrentRules(t *testing.T) {
	for _, s := range liveStrategies {
		rules := currentRulesOf(t, s.id)
		runs := append([]shadowRun{{suffix: ".log", record: shadowRecorders[s.id]}}, furtherShadowRuns[s.id]...)
		for _, r := range runs {
			name := s.id + "-" + rules + r.suffix
			path := filepath.Join(shadowLogsDir, name)
			_, err := os.Stat(path)
			if errors.Is(err, fs.ErrNotExist) && *addShadowLogs {
				if r.record == nil {
					t.Fatalf("the registry entry %q has no synthetic run to record", s.id)
				}
				addCommittedLog(t, path, r.record(t))
				_, err = os.Stat(path)
			}
			if err != nil {
				t.Errorf("%s: no committed log %s under the current rules %s (record it with go test ./cmd/engine -run %s -add-shadow-logs): %v",
					s.id, name, rules, t.Name(), err)
				continue
			}
			header := recoverFile(t, path).Header
			if id, recorded, _, err := event.DecomposeStrategyVersion(header.StrategyVersion); err != nil || id != s.id || recorded != rules {
				t.Errorf("%s records %q, want %s under rules %s", path, header.StrategyVersion, s.id, rules)
			}
		}
	}
}

// A strategy's further committed logs under a rules version are named by
// these suffixes: a run long enough to reach the rules the short run never
// does, a run that opens with a held book, a run whose order the risk
// gate refuses, moving the account to Degraded, a paper run whose order
// fills in part, then crashes, resumes and fills the rest, a run that
// moves to Halted, and a run under the cash-account rule
// (docs/manual/shadow-replay.md, "In the release and nightly on main").
const (
	longShadowLogSuffix    = "-long.log"
	heldShadowLogSuffix    = "-held.log"
	refusedShadowLogSuffix = "-refused.log"
	filledShadowLogSuffix  = "-filled.log"
	haltedShadowLogSuffix  = "-halted.log"
	cashShadowLogSuffix    = "-cash.log"
)

// shadowRun is one synthetic run of a strategy that is committed as a log:
// the suffix its file name ends in and the function that records it.
type shadowRun struct {
	suffix string
	record func(*testing.T) string
}

// furtherShadowRuns holds, per strategy, the runs committed beside its
// short one (shadowRecorders), each reaching rules the short run never
// does.
var furtherShadowRuns = map[string][]shadowRun{
	event.TargetWeightStrategyBoost: {
		{longShadowLogSuffix, boostLongDryRunLog},
		{heldShadowLogSuffix, boostHeldDryRunLog},
		{refusedShadowLogSuffix, boostRefusedDryRunLog},
		{filledShadowLogSuffix, boostFilledPaperLog},
		{haltedShadowLogSuffix, boostHaltedDryRunLog},
	},
	event.TargetWeightStrategyMomentum: {
		{heldShadowLogSuffix, momentumHeldDryRunLog},
		{refusedShadowLogSuffix, momentumRefusedDryRunLog},
		{cashShadowLogSuffix, momentumCashAccountDryRunLog},
	},
}

// boostLongDryRunLog records a synthetic Boost dry run of 260 sessions with
// the real engine: longer than the configuration's 200-session trend, so
// its decisions take the boost, the latch and the exit (ADR 0026; boost.md).
func boostLongDryRunLog(t *testing.T) string {
	t.Helper()
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 260)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// boostHeldDryRunLog records a synthetic Boost dry run of three sessions
// whose account opens holding 15 SPY on 4,000 of net liquidation, about
// 150%, above the 98% weight an unready trend gives: the first decision
// sells 5 of them, and the next two keep the target in force and plan
// nothing (ADR 0026; docs/manual/boost.md). A dry run sends nothing, so
// nothing fills and the book stays as it opened.
func boostHeldDryRunLog(t *testing.T) string {
	t.Helper()
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.held, feed.cash = 15, 4000-float64(15*boostClose(0))
	feed.sessions(0, 3)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// refusedMarkAbove is how far above its close the refused runs record one
// mark: 10%, outside the 5% price band both configurations set.
const refusedMarkAbove = 1.10

// boostRefusedDryRunLog records a synthetic Boost dry run of three sessions
// from cash whose first mark is 10% above the session's close. The gate
// refuses the first decision's buy of SPY for the price band, a hard-limit
// breach that moves the account to Degraded with SPY in its scope; the next
// two sessions decide the same target and plan nothing, since a buy refused
// while the account is not Normal is not planned again, and nothing returns
// it to Normal by itself (ADR 0026, points 3 and 4; ADR 0019, amended
// 2026-09-24; docs/manual/states-and-kill-switch.md, "The three states";
// docs/manual/boost.md, "A refused or unfilled order is planned again
// (re-plan)"). The mark is invented.
func boostRefusedDryRunLog(t *testing.T) string {
	t.Helper()
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.markPrice = func(i int, sessionClose float64) float64 {
		if i == 0 {
			return math.Round(sessionClose*refusedMarkAbove*100) / 100
		}
		return sessionClose
	}
	feed.sessions(0, 3)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// momentumRefusedMark is the mark of the refused Momentum run that is
// recorded above its close: AAA's at the month end the run decides.
const momentumRefusedMark = "mark:AAA:2025-01-31"

// momentumRefusedDryRunLog records a synthetic Momentum dry run of the
// committed month (momentumMonthPath) whose mark for AAA at its month end is
// 10% above AAA's close. The month's decision plans buys of AAA and CCC; the
// gate refuses AAA's for the price band, a hard-limit breach that moves the
// account to Degraded with AAA in its scope, and then refuses CCC's because
// a Degraded account allows no buy (ADR 0026, points 3 and 4; ADR 0019,
// amended 2026-09-24; docs/manual/states-and-kill-switch.md, "The three
// states"). The mark is invented.
func momentumRefusedDryRunLog(t *testing.T) string {
	t.Helper()
	opts := momentumOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, boostConfiguration(t, momentumConfigPath), "test-build", 2)
	marked := false
	for _, in := range readMonth(t, momentumMonthPath) {
		if in.ID == momentumRefusedMark {
			var mark event.MarkRecordedPayload
			if err := json.Unmarshal(in.Payload, &mark); err != nil {
				t.Fatal(err)
			}
			mark.Price = math.Round(mark.Price*refusedMarkAbove*100) / 100
			raw, err := json.Marshal(mark)
			if err != nil {
				t.Fatal(err)
			}
			in.Payload, marked = raw, true
		}
		feed.send(in)
	}
	if !marked {
		t.Fatalf("the month %s holds no input %s", momentumMonthPath, momentumRefusedMark)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// momentumHeldBirth is an invented birth month: the owner is 45 at the
// run's decisions, between the glide's first two anchors, so the bond share
// is above zero and grows from one month to the next
// (docs/manual/glide-path.md).
const momentumHeldBirth = "1979-08"

// momentumHeldDryRunLog records a synthetic Momentum dry run over two
// month ends with the real engine. The account opens holding AAA and CCC,
// which both months pick, and DDD, which neither does. SPY rises in January
// and falls at the end of February, so January is decided risk-on, selling
// DDD whole and leaving CCC alone inside the rebalance band, and February
// risk-off, its halved weights trimming AAA and CCC as well. Both months
// hold a glide share (ADR 0026; docs/manual/momentum.md,
// docs/manual/glide-path.md). Prices and holdings are invented.
func momentumHeldDryRunLog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cfg := boostConfiguration(t, momentumConfigPath)
	cfg.Glide.Birth = momentumHeldBirth
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	opts := momentumOptions(t, dir)
	opts.configPath = filepath.Join(dir, "momentum-held.json")
	if err := os.WriteFile(opts.configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sessions := weekdays(time.Date(2025, time.January, 20, 0, 0, 0, 0, time.UTC), time.Date(2025, time.March, 3, 0, 0, 0, 0, time.UTC))
	opts.asOf = sessions[0] + "T21:00:00Z"
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", 2)
	for _, in := range momentumInputs(t, syntheticMonths{
		sessions: sessions,
		price: func(n monthName, i int) float64 {
			p := monthPrice(n, i)
			// From 2025-02-24 SPY loses 1% a session.
			if n.id == "SPY" && i > 24 {
				p = math.Round(monthPrice(n, 24)*math.Pow(0.99, float64(i-24))*100) / 100
			}
			return p
		},
		cash:      1500,
		positions: []event.AccountPosition{{InstrumentID: "AAA", Quantity: 40}, {InstrumentID: "CCC", Quantity: 150}, {InstrumentID: "DDD", Quantity: 100}},
	}) {
		feed.send(in)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// momentumCashAccountDryRunLog records a synthetic Momentum dry run over
// two month ends with the real engine, under the cash-account rule
// (execution.cash_rule cash-account, account_type cash) with fractional
// shares, the only share rule it pairs with. The account opens holding AAA
// and CCC, which both months pick, beside cash. SPY falls 1% a session over
// January's last five sessions and then rises again, so January is decided
// risk-off: its halved weights sell part of CCC and would buy AAA, held
// below its weight, and the Treasury, a rebalance that sells, so the
// cash-account rule skips both buys as cash-account-sold and releases the
// sell alone. February is decided risk-on: its full weights put AAA below
// its weight and leave CCC inside the rebalance band, so it plans one buy,
// of AAA, and no sell, and the rule leaves it to the budget (ADR 0026,
// amendment of 2026-12-25;
// docs/manual/momentum.md). A dry run sends nothing, so nothing fills and the
// book stays as it opened. Prices and holdings are invented.
func momentumCashAccountDryRunLog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cfg := boostConfiguration(t, momentumConfigPath)
	cfg.Execution.CashRule, cfg.Execution.AccountType = event.CashRuleCashAccount, event.AccountTypeCash
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	opts := momentumOptions(t, dir)
	opts.configPath = filepath.Join(dir, "momentum-cash.json")
	if err := os.WriteFile(opts.configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sessions := weekdays(time.Date(2025, time.January, 2, 0, 0, 0, 0, time.UTC), time.Date(2025, time.March, 3, 0, 0, 0, 0, time.UTC))
	opts.asOf = sessions[0] + "T21:00:00Z"
	// January's sessions are 0 to 21; SPY falls from session 17 to 21.
	const fallFrom, fallTo = 16, 21
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", 2)
	for _, in := range momentumInputs(t, syntheticMonths{
		sessions: sessions,
		price: func(n monthName, i int) float64 {
			if n.id != "SPY" || i <= fallFrom {
				return monthPrice(n, i)
			}
			low := monthPrice(n, fallFrom) * math.Pow(0.99, float64(min(i, fallTo)-fallFrom))
			return math.Round(low*math.Pow(n.g, float64(max(i-fallTo, 0)))*100) / 100
		},
		cash:      10000,
		positions: []event.AccountPosition{{InstrumentID: "AAA", Quantity: 40}, {InstrumentID: "CCC", Quantity: 200}},
	}) {
		feed.send(in)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// TestTheCommittedLogsReachMomentumsCashAccountRule: Momentum's committed
// cash-account log under the current rules holds a selling month, whose
// every planned buy is skipped as cash-account-sold and none released, and
// a following buy-only month, whose buys are planned and released with no
// skip; every release is of an order planned under its own tag, so a
// change to the cash-account rule's skip decides a committed log
// differently (ADR 0026, amendment of 2026-12-25; ADR 0016).
func TestTheCommittedLogsReachMomentumsCashAccountRule(t *testing.T) {
	id := event.TargetWeightStrategyMomentum
	path := filepath.Join(shadowLogsDir, id+"-"+currentRulesOf(t, id)+cashShadowLogSuffix)
	var cfg event.TargetWeightConfigurationPayload
	var targets []string
	planned := map[string][]event.OrderPlannedPayload{}
	skipped := map[string][]event.OrderSkippedPayload{}
	released := map[string]int{}
	plannedTag := map[string]string{}
	// release counts a release under its own tag, and fails one of an order
	// not planned under that tag: a release of a buy the rule skipped is
	// never planned, so it spends what the rule held back (ADR 0026,
	// amendment of 2026-12-25, "The rule").
	release := func(p event.OrderReleasedPayload) {
		if tag, ok := plannedTag[p.ClientOrderID]; !ok || tag != p.Tag {
			t.Errorf("%s releases %s %s %s under %q, an order not planned under that tag", path, p.Side, p.InstrumentID, p.ClientOrderID, p.Tag)
		}
		released[p.Tag]++
	}
	for i, e := range recoverFile(t, path).Entries {
		decode := func(into any) {
			if err := json.Unmarshal(e.Envelope.Payload, into); err != nil {
				t.Fatalf("decode %s: %v", e.Envelope.ID, err)
			}
		}
		if i == 0 {
			decode(&cfg)
		}
		if e.Kind != journal.KindDecision {
			continue
		}
		switch e.Envelope.Type {
		case event.TargetsDecidedEventType:
			var p event.TargetsDecidedPayload
			decode(&p)
			if p.Outcome == event.TargetsOutcomeDecided {
				targets = append(targets, e.Envelope.ID)
			}
		case event.OrderPlannedEventType:
			var p event.OrderPlannedPayload
			decode(&p)
			planned[p.Tag] = append(planned[p.Tag], p)
			plannedTag[p.ClientOrderID] = p.Tag
		case event.OrderSkippedEventType:
			var p event.OrderSkippedPayload
			decode(&p)
			skipped[p.Tag] = append(skipped[p.Tag], p)
		case event.OrderReleasedEventType:
			var p event.OrderReleasedPayload
			decode(&p)
			release(p)
		}
	}
	if cfg.Execution.CashRule != event.CashRuleCashAccount || cfg.Execution.ShareQuantity != event.ShareQuantityFractional {
		t.Fatalf("%s opens with execution %+v, want the cash-account rule with fractional shares", path, cfg.Execution)
	}
	if len(targets) != 2 {
		t.Fatalf("%s: %d decided month ends, want two", path, len(targets))
	}
	selling, buyOnly := targets[0], targets[1]
	var sells, buys int
	for _, p := range planned[selling] {
		if p.Side == event.OrderSideSell {
			sells++
		} else {
			buys++
		}
	}
	if sells == 0 || buys != 0 {
		t.Errorf("the selling month plans %d sells and %d buys, want sells and no buy", sells, buys)
	}
	if len(skipped[selling]) == 0 {
		t.Errorf("the selling month skips nothing, want its planned buys skipped as %s", event.OrderSkippedCashAccountSold)
	}
	for _, p := range skipped[selling] {
		if p.Side != event.OrderSideBuy || p.Reason != event.OrderSkippedCashAccountSold {
			t.Errorf("the selling month skips %+v, want only buys skipped as %s", p, event.OrderSkippedCashAccountSold)
		}
	}
	if released[selling] != sells {
		t.Errorf("the selling month releases %d orders, want its %d sells alone", released[selling], sells)
	}
	buys = 0
	for _, p := range planned[buyOnly] {
		if p.Side != event.OrderSideBuy {
			t.Errorf("the buy-only month plans %+v, want buys alone", p)
			continue
		}
		buys++
	}
	if buys == 0 || len(skipped[buyOnly]) != 0 || released[buyOnly] != buys {
		t.Errorf("the buy-only month plans %d buys, skips %+v and releases %d, want buys each released and none skipped", buys, skipped[buyOnly], released[buyOnly])
	}
}

// shadowLogsSums pins every committed log's SHA-256, so a log cut short,
// torn or edited fails make check rather than replaying fewer sessions and
// still passing (AGENTS.md rule 6: a committed log is evidence and is never
// rewritten).
const shadowLogsSums = shadowLogsDir + "/SHA256SUMS"

// addCommittedLog writes a new committed log from the recorded file at
// from: to a temporary file first, linked into place only when whole, so a
// failed write leaves no partial log and an existing log is never
// rewritten (AGENTS.md rule 6); its SHA-256 is added to shadowLogsSums.
func addCommittedLog(t *testing.T, path, from string) {
	t.Helper()
	raw, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".adding-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		t.Fatal(err)
	}
	// os.Link refuses an existing path: the log is never rewritten.
	if err := os.Link(tmp.Name(), path); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	sums, err := os.OpenFile(shadowLogsSums, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(sums, "%s  %s\n", hex.EncodeToString(sum[:]), filepath.Base(path)); err != nil {
		t.Fatal(err)
	}
	if err := sums.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestEveryCommittedLogIsWholeAsRecorded: every committed log is listed in
// shadowLogsSums with the SHA-256 recorded when it was added, and the list
// names no log that is missing (AGENTS.md rule 6).
func TestEveryCommittedLogIsWholeAsRecorded(t *testing.T) {
	raw, err := os.ReadFile(shadowLogsSums)
	if err != nil {
		t.Fatalf("%s: %v", shadowLogsSums, err)
	}
	if err := committedLogsMatchSums(string(raw), shadowLogsDir); err != nil {
		t.Error(err)
	}
}

// TestTheSumsCheckRefusesALogNotAsRecorded: committedLogsMatchSums fails on
// a log cut short or edited, a log the list does not name, a listed log
// that is missing and a name listed twice, so none of them replays fewer or
// other sessions and still passes (AGENTS.md rule 6).
func TestTheSumsCheckRefusesALogNotAsRecorded(t *testing.T) {
	whole := []byte("a committed log, whole as recorded\n")
	other := []byte("another committed log\n")
	line := func(name string, content []byte) string {
		sum := sha256.Sum256(content)
		return hex.EncodeToString(sum[:]) + "  " + name + "\n"
	}
	good := line("a.log", whole) + line("b.log", other)
	cases := []struct {
		name  string
		sums  string
		files map[string][]byte
		want  string
	}{
		{"as recorded", good, map[string][]byte{"a.log": whole, "b.log": other}, ""},
		{"a log cut short", good, map[string][]byte{"a.log": whole[:10], "b.log": other}, "a.log has SHA-256"},
		{"an edited log", good, map[string][]byte{"a.log": []byte("a committed log, edited as recorded\n"), "b.log": other}, "a.log has SHA-256"},
		{"an unlisted log", good, map[string][]byte{"a.log": whole, "b.log": other, "c.log": other}, "c.log is not pinned"},
		{"a listed log missing", good, map[string][]byte{"a.log": whole}, "b.log, which is not committed"},
		{"a name listed twice", line("a.log", other) + good, map[string][]byte{"a.log": whole, "b.log": other}, "a.log twice"},
		{"a line not a sum", "not a sum line\n" + good, map[string][]byte{"a.log": whole, "b.log": other}, "line 1"},
		{"no sums", "", map[string][]byte{"a.log": whole}, "a.log is not pinned"},
		{"a leftover temporary file", good, map[string][]byte{"a.log": whole, "b.log": other, ".adding-123": whole}, ".adding-123 is a leftover"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range c.files {
				if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			err := committedLogsMatchSums(c.sums, dir)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("logs as recorded = %v, want nil", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("committedLogsMatchSums = %v, want a failure naming %q", err, c.want)
			}
		})
	}
}

// committedLogsMatchSums checks every *.log in dir against sums, the text
// of a SHA256SUMS file ("<sha256>  <name>" per line): each log is listed
// once, with the SHA-256 recorded when it was added, and every listed log
// is in dir. It reports every mismatch, so a log cut short, torn, edited,
// unlisted or missing, or a name listed twice, fails (AGENTS.md rule 6: a
// committed log is evidence and is never rewritten). A ".adding-*"
// temporary file that a stopped run left behind also fails, since the "*.log"
// listing never shows it.
func committedLogsMatchSums(sums, dir string) error {
	var problems []string
	pinned := map[string]string{}
	for i, line := range strings.Split(strings.TrimSpace(sums), "\n") {
		if line == "" {
			continue
		}
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || len(sum) != 64 || name == "" {
			return fmt.Errorf("%s line %d is not \"<sha256>  <name>\": %q", shadowLogsSums, i+1, line)
		}
		if _, twice := pinned[name]; twice {
			return fmt.Errorf("%s lists %s twice: a log has one recorded SHA-256", shadowLogsSums, name)
		}
		pinned[name] = sum
	}
	logs, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		return err
	}
	for _, path := range logs {
		name := filepath.Base(path)
		want, ok := pinned[name]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s is not pinned in %s", name, shadowLogsSums))
			continue
		}
		delete(pinned, name)
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if got := sha256.Sum256(content); hex.EncodeToString(got[:]) != want {
			problems = append(problems, fmt.Sprintf("%s has SHA-256 %x, want %s as recorded: a committed log is never rewritten or cut", name, got, want))
		}
	}
	for name := range pinned {
		problems = append(problems, fmt.Sprintf("%s pins %s, which is not committed", shadowLogsSums, name))
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".adding-*"))
	if err != nil {
		return err
	}
	for _, path := range leftovers {
		problems = append(problems, fmt.Sprintf("%s is a leftover of a stopped -add-shadow-logs run: delete it", filepath.Base(path)))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// TestTheCommittedShadowLogsPassOnThisBuild: this build re-decides every
// committed log as the release and the nightly run will, with the
// committed declarations when there are any, and every live strategy is
// compared. A change that decides them differently fails here, in its own
// pull request, before a release is ever built from it.
func TestTheCommittedShadowLogsPassOnThisBuild(t *testing.T) {
	args := []string{"-repo", filepath.Join("..", "..")}
	if _, err := os.Stat(shadowLogsExpected); err == nil {
		args = append(args, "-expected", shadowLogsExpected)
	}
	report, err := shadowReplayOf(t, append(args, shadowLogsDir)...)
	if err := committedReplayVerdict(report, err); err != nil {
		t.Fatalf("shadow-replay of the committed logs = %v\n%s", err, report)
	}
	for _, s := range liveStrategies {
		if !strings.Contains(report, "("+s.id+")") {
			t.Errorf("no session of %s was compared:\n%s", s.id, report)
		}
	}
	if !strings.Contains(report, "PASS") {
		t.Errorf("the report does not pass:\n%s", report)
	}
}

// TestTheVerdictCheckAcceptsThisBuildsReport: the strict verdict check the
// release and the nightly run apply (scripts/shadow-replay/verdict.py) takes
// this build's own report of the committed logs as a PASS, so a change to the
// report's wording that the check does not follow fails here, before merge,
// not in the next release (docs/manual/shadow-replay.md, "In the release and
// nightly on main").
func TestTheVerdictCheckAcceptsThisBuildsReport(t *testing.T) {
	args := []string{"-repo", filepath.Join("..", "..")}
	if _, err := os.Stat(shadowLogsExpected); err == nil {
		args = append(args, "-expected", shadowLogsExpected)
	}
	report, err := shadowReplayOf(t, append(args, shadowLogsDir)...)
	if err != nil {
		t.Fatalf("shadow-replay of the committed logs = %v\n%s", err, report)
	}
	verdictCheckAccepts(t, report)
}

// TestTheVerdictCheckAcceptsAShortenedValueInAPass: the engine shortens a
// long value with U+2026, so a passing report that quotes one, here in an
// older-rules reported difference, is taken as a PASS by the strict verdict
// check (docs/manual/shadow-replay.md, "In the release and nightly on main").
func TestTheVerdictCheckAcceptsAShortenedValueInAPass(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	older := rewriteLog(t, "older.log", recovery, underRules(t, recovery.Header, "1.20.0"), nil,
		changeRecordedOutcome(t, event.TargetsDecidedEventType, strings.Repeat("x", 200)))
	report, err := shadowReplayOf(t, current, older)
	if err != nil {
		t.Fatalf("an older-rules log failed the replay: %v\n%s", err, report)
	}
	for _, want := range []string{"reported difference: account joint", "xxx\u2026", "PASS: every decision of"} {
		if !strings.Contains(report, want) {
			t.Fatalf("the report does not state %q:\n%s", want, report)
		}
	}
	verdictCheckAccepts(t, report)
}

// verdictCheckAccepts fails t unless the strict verdict check of the release
// and the nightly run (scripts/shadow-replay/verdict.py) takes report as a
// PASS. The script is read here, not by the child, so Go's test cache counts
// it as an input: a change to verdict.py alone re-runs the tests that call
// this.
func verdictCheckAccepts(t *testing.T, report string) {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "shadow-replay", "verdict.py"))
	if err != nil {
		t.Fatal(err)
	}
	check := exec.Command("python3", "-c", string(script))
	check.Stdin = strings.NewReader(report)
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("verdict.py refused a passing report: %v %s\n%s", err, out, report)
	}
}

// TestTheCommittedLogsReachBoostsRules: the long Boost log's decoded
// decisions hold, in recorded order, no latch before the trend mean is
// ready, then from readiness on a latch turning on (off before, on after)
// whose decision targets SPY at 147%, then a later exit (on before, off
// after), so a change to the boost sizing, the latch or the exit above the
// short mean decides a committed log differently (ADR 0026,
// docs/manual/boost.md).
func TestTheCommittedLogsReachBoostsRules(t *testing.T) {
	decisions, _, _ := committedDecisions(t, event.TargetWeightStrategyBoost, longShadowLogSuffix)
	if len(decisions) == 0 {
		t.Fatal("long Boost log has no session with a targets decision")
	}
	targetsSPYAtBoost := func(d event.TargetsDecidedPayload) bool {
		for _, target := range d.Targets {
			if target.InstrumentID == "SPY" && target.Weight == 1.47 {
				return true
			}
		}
		return false
	}
	var readySession, latchSession string
	var exited bool
	for _, d := range decisions {
		session := d.SessionPeriodEnd.Format(time.DateOnly)
		if readySession == "" && d.Boost.TrendMeanReady {
			readySession = session
		}
		if readySession == "" {
			if d.Boost.LatchedBefore || d.Boost.LatchedAfter {
				t.Errorf("session %s holds the Boost latch on before the trend mean is ready", session)
			}
			continue
		}
		switch {
		case latchSession == "":
			if !d.Boost.LatchedBefore && d.Boost.LatchedAfter && targetsSPYAtBoost(d) {
				latchSession = session
			}
		case !exited:
			exited = d.Boost.LatchedBefore && !d.Boost.LatchedAfter
		}
	}
	last := decisions[len(decisions)-1].SessionPeriodEnd.Format(time.DateOnly)
	switch {
	case readySession == "":
		t.Errorf("through session %s, the Boost trend mean was never ready", last)
	case latchSession == "":
		t.Errorf("from trend readiness in session %s, no Boost latch turned on with SPY at weight 1.47", readySession)
	case !exited:
		t.Errorf("no Boost exit after the latch in session %s", latchSession)
	}
}

// committedDecisions reads the decisions of strategy id's committed log
// under the current rules whose name ends in suffix: its targets decisions
// and its planned and released orders, in recorded order.
func committedDecisions(t *testing.T, id, suffix string) (targets []event.TargetsDecidedPayload, planned []event.OrderPlannedPayload, released []event.OrderReleasedPayload) {
	t.Helper()
	decode := func(e event.Envelope, into any) {
		if err := json.Unmarshal(e.Payload, into); err != nil {
			t.Fatalf("decode %s: %v", e.ID, err)
		}
	}
	for _, e := range recoverFile(t, filepath.Join(shadowLogsDir, id+"-"+currentRulesOf(t, id)+suffix)).Entries {
		if e.Kind != journal.KindDecision {
			continue
		}
		switch e.Envelope.Type {
		case event.TargetsDecidedEventType:
			var p event.TargetsDecidedPayload
			decode(e.Envelope, &p)
			targets = append(targets, p)
		case event.OrderPlannedEventType:
			var p event.OrderPlannedPayload
			decode(e.Envelope, &p)
			planned = append(planned, p)
		case event.OrderReleasedEventType:
			var p event.OrderReleasedPayload
			decode(e.Envelope, &p)
			released = append(released, p)
		}
	}
	return targets, planned, released
}

// heldRun is what Momentum's held log records about its first decision: the
// run's configuration, the decision's envelope ID (its orders' tag), and the
// account snapshot and raw closes it was sized from.
type heldRun struct {
	cfg       event.TargetWeightConfigurationPayload
	decision  string
	snapshot  event.AccountCashSnapshotPayload
	rawCloses map[string]float64
}

// committedHeldRun reads heldRun from the inputs recorded before the first
// targets decision of Momentum's committed held log: the last snapshot and
// raw closes before it.
func committedHeldRun(t *testing.T) heldRun {
	t.Helper()
	id := event.TargetWeightStrategyMomentum
	run := heldRun{rawCloses: map[string]float64{}}
	for _, e := range recoverFile(t, filepath.Join(shadowLogsDir, id+"-"+currentRulesOf(t, id)+heldShadowLogSuffix)).Entries {
		var err error
		switch e.Envelope.Type {
		case event.TargetWeightConfigurationEventType:
			err = json.Unmarshal(e.Envelope.Payload, &run.cfg)
		case event.AccountSnapshotEventType:
			run.snapshot = event.AccountCashSnapshotPayload{}
			err = json.Unmarshal(e.Envelope.Payload, &run.snapshot)
		case event.CompletedBarEventType:
			var bar event.CompletedBarAdjustedPayload
			err = json.Unmarshal(e.Envelope.Payload, &bar)
			run.rawCloses[bar.InstrumentID] = bar.Raw.Close
		case event.TargetsDecidedEventType:
			run.decision = e.Envelope.ID
			return run
		}
		if err != nil {
			t.Fatalf("decode %s: %v", e.Envelope.ID, err)
		}
	}
	t.Fatal("Momentum's held log holds no targets decision")
	return run
}

// sleeveWeight is the weight sleeve contributes to id's target in d, 0 when
// it contributes none.
func sleeveWeight(d event.TargetsDecidedPayload, id, sleeve string) float64 {
	for _, target := range d.Targets {
		if target.InstrumentID != id {
			continue
		}
		for _, share := range target.Shares {
			if share.Sleeve == sleeve {
				return share.Weight
			}
		}
	}
	return 0
}

// TestTheCommittedLogsReachBoostsSale: the gated Boost logs hold a sale
// planned from a held book and released unsent, for part of the holding, so
// a change to Boost's sell planning or sell sizing decides a committed log
// differently (ADR 0026; docs/manual/boost.md).
func TestTheCommittedLogsReachBoostsSale(t *testing.T) {
	_, planned, released := committedDecisions(t, event.TargetWeightStrategyBoost, heldShadowLogSuffix)
	if len(planned) == 0 || planned[0].Side != event.OrderSideSell || planned[0].HeldQuantity != 15 ||
		planned[0].Quantity <= 0 || planned[0].Quantity >= planned[0].HeldQuantity {
		t.Errorf("planned %+v, want the first to sell part of the 15 SPY held", planned)
	}
	if len(released) == 0 || released[0].Side != event.OrderSideSell || released[0].Send {
		t.Errorf("released %+v, want the first a sale with send false", released)
	}
}

// TestTheCommittedLogsReachARiskRefusalAndADegradedState: the refused Boost
// log holds a buy of SPY the risk gate refuses for the price band, the move
// to Degraded that refusal makes, for risk-limit-breached with SPY in its
// scope, and later decided sessions that plan nothing, since a buy refused
// while the account is not Normal is not planned again. So a build that
// no longer refuses a price 9.1% from its mark (the one deviation the log
// records, so only a band widened past that), that moves a hard-limit
// breach to another state, or that plans the refused buy again decides a
// committed log differently; a narrowed band, or one widened to under
// 9.1%, does not (ADR 0026, points 3 and 4; ADR 0019, amended 2026-09-24; docs/manual/states-and-kill-switch.md, "The
// three states"; docs/manual/boost.md, "A refused or unfilled order is
// planned again (re-plan)").
func TestTheCommittedLogsReachARiskRefusalAndADegradedState(t *testing.T) {
	id := event.TargetWeightStrategyBoost
	refused, states := committedSafetyRecords(t, id, refusedShadowLogSuffix)
	targets, planned, released := committedDecisions(t, id, refusedShadowLogSuffix)
	if len(refused) != 1 || refused[0].Reason != event.RefusedPriceBand || refused[0].InstrumentID != "SPY" || refused[0].Side != event.OrderSideBuy {
		t.Errorf("refused %+v, want one buy of SPY refused for the price band", refused)
	}
	if len(states) != 1 || states[0].State != event.EngineStateDegraded || states[0].Reason != event.EngineStateReasonRiskLimitBreached ||
		len(states[0].ScopeInstrumentIDs) != 1 || states[0].ScopeInstrumentIDs[0] != "SPY" {
		t.Errorf("engine states %+v, want one: Degraded for risk-limit-breached with SPY in its scope", states)
	}
	if len(targets) != 3 {
		t.Fatalf("%d targets decisions, want three: the session of the refusal and two after it", len(targets))
	}
	for i, d := range targets[1:] {
		if d.Outcome != event.TargetsOutcomeDecided || len(d.Targets) != 1 || d.Targets[0].InstrumentID != "SPY" ||
			d.Targets[0].Weight != 0.98 || d.Boost.ReplanPending {
			t.Errorf("targets decision %d after the refusal = %+v, want decided at SPY 0.98 with no re-plan pending", i+1, d)
		}
	}
	if len(planned) != 1 || len(released) != 0 {
		t.Errorf("planned %+v and released %+v, want only the refused buy planned and nothing released", planned, released)
	}
}

// TestTheCommittedLogsReachMomentumsRefusalAndDegradedState: the refused
// Momentum log holds, at its month end, a buy of AAA the risk gate refuses
// for the price band, the move to Degraded that refusal makes, for
// risk-limit-breached with AAA in its scope, and then the buy of CCC
// refused because the account is Degraded, which allows no buy, with nothing
// released. So a change to the price band, to the state a hard-limit breach
// moves to or to what Degraded lets through decides a committed log
// differently; of the price band, only a widening past the 9.1% mark
// deviation the log records is seen (ADR 0026, points 3 and 4; ADR 0019, amended 2026-09-24;
// docs/manual/states-and-kill-switch.md, "The three states").
func TestTheCommittedLogsReachMomentumsRefusalAndDegradedState(t *testing.T) {
	id := event.TargetWeightStrategyMomentum
	refused, states := committedSafetyRecords(t, id, refusedShadowLogSuffix)
	_, planned, released := committedDecisions(t, id, refusedShadowLogSuffix)
	if len(refused) != 2 ||
		refused[0].Reason != event.RefusedPriceBand || refused[0].InstrumentID != "AAA" || refused[0].Side != event.OrderSideBuy ||
		refused[1].Reason != event.RefusedEngineDegraded || refused[1].InstrumentID != "CCC" || refused[1].Side != event.OrderSideBuy {
		t.Errorf("refused %+v, want a buy of AAA refused for the price band, then a buy of CCC refused because the account is Degraded", refused)
	}
	if len(states) != 1 || states[0].State != event.EngineStateDegraded || states[0].Reason != event.EngineStateReasonRiskLimitBreached ||
		len(states[0].ScopeInstrumentIDs) != 1 || states[0].ScopeInstrumentIDs[0] != "AAA" {
		t.Errorf("engine states %+v, want one: Degraded for risk-limit-breached with AAA in its scope", states)
	}
	if len(planned) != 2 || len(released) != 0 {
		t.Errorf("planned %+v and released %+v, want the two refused buys planned and nothing released", planned, released)
	}
}

// TestARefusalOrStateDecidedDifferentlyFailsTheCommittedReplay: a build
// whose gate refuses a refused log's first refused order for another reason,
// or whose refusal moves the account to another state, fails the replay of
// that committed log, naming the session, the record and the field that
// differs, while this build passes it. So a refusal decided for another
// reason, or a hard-limit breach moved to another state, cannot reach a
// release unseen. It covers those, and a band widened past
// the 9.1% mark deviation the refused logs record; a narrowed band, or one
// widened to under 9.1%, replays identically and is left to the gate's own
// limit tests (ADR 0026, points 3 and 4; docs/manual/shadow-replay.md, "In the release
// and nightly on main").
func TestARefusalOrStateDecidedDifferentlyFailsTheCommittedReplay(t *testing.T) {
	for _, s := range []struct{ id, account string }{
		{event.TargetWeightStrategyBoost, "joint"},
		{event.TargetWeightStrategyMomentum, "trad-ira"},
	} {
		log := filepath.Join(shadowLogsDir, s.id+"-"+currentRulesOf(t, s.id)+refusedShadowLogSuffix)
		if report, err := shadowReplayOf(t, log); err != nil || !strings.Contains(report, "PASS") {
			t.Fatalf("this build's replay of %s = %v, want a pass before any change:\n%s", log, err, report)
		}
		for _, c := range []struct {
			eventType, field, recorded, candidate string
		}{
			{event.OrderRefusedEventType, "reason", event.RefusedPriceBand, event.RefusedOrderSize},
			{event.EngineStateEventType, "state", event.EngineStateDegraded, event.EngineStateHalted},
		} {
			t.Run(s.id+"/"+c.eventType, func(t *testing.T) {
				record, session := firstRecordOf(t, log, c.eventType)
				decideFirstDifferently(t, c.eventType, c.field, c.candidate)
				report, err := shadowReplayOf(t, log)
				if err == nil {
					t.Fatalf("a candidate deciding %s %s %q passed:\n%s", c.eventType, c.field, c.candidate, report)
				}
				for _, want := range []string{
					"difference: account " + s.account + ", session " + session + ", record " + strconv.Itoa(record) + " (" + c.eventType,
					fmt.Sprintf("payload.%s: recorded %q", c.field, c.recorded), fmt.Sprintf("candidate %q", c.candidate),
					"FAIL: 1 undeclared difference(s)",
				} {
					if !strings.Contains(report, want) {
						t.Errorf("the report does not state %q:\n%s", want, report)
					}
				}
			})
		}
	}
}

// decideFirstDifferently makes the shadow candidate set field to value in
// the first decision of eventType it makes, as a build deciding that record
// differently would, until t ends.
func decideFirstDifferently(t *testing.T, eventType, field, value string) {
	t.Helper()
	original := shadowCandidate
	t.Cleanup(func() { shadowCandidate = original })
	shadowCandidate = func(c composition) replay.Handler {
		handler, changed := original(c), false
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := handler.Apply(ctx, in)
			for i := range out {
				if changed || out[i].Type != eventType {
					continue
				}
				var payload map[string]any
				if decodeErr := json.Unmarshal(out[i].Payload, &payload); decodeErr != nil {
					t.Fatal(decodeErr)
				}
				payload[field] = value
				raw, encodeErr := json.Marshal(payload)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				out[i].Payload, out[i].PayloadHash = raw, event.HashPayload(raw)
				changed = true
			}
			return out, err
		})
	}
}

// committedSafetyRecords reads the order refusals and engine-state records
// of strategy id's committed log under the current rules whose name ends in
// suffix, in recorded order.
func committedSafetyRecords(t *testing.T, id, suffix string) (refused []event.OrderRefusedPayload, states []event.EngineStatePayload) {
	t.Helper()
	for _, e := range recoverFile(t, filepath.Join(shadowLogsDir, id+"-"+currentRulesOf(t, id)+suffix)).Entries {
		if e.Kind != journal.KindDecision {
			continue
		}
		var err error
		switch e.Envelope.Type {
		case event.OrderRefusedEventType:
			var p event.OrderRefusedPayload
			err = json.Unmarshal(e.Envelope.Payload, &p)
			refused = append(refused, p)
		case event.EngineStateEventType:
			var p event.EngineStatePayload
			err = json.Unmarshal(e.Envelope.Payload, &p)
			states = append(states, p)
		}
		if err != nil {
			t.Fatalf("decode %s: %v", e.Envelope.ID, err)
		}
	}
	return refused, states
}

// TestTheCommittedLogsReachMomentumsRules: the gated Momentum logs hold a
// decided risk-on month and a decided risk-off month with its Treasury
// sleeve, each with a glide share and its bond funds, and from a held book
// the sale of a whole holding with no target and the trim of one above its
// weight, with one inside the rebalance band left alone, so a change to any
// of those rules decides a committed log differently (ADR 0026;
// docs/manual/momentum.md; docs/manual/glide-path.md).
func TestTheCommittedLogsReachMomentumsRules(t *testing.T) {
	targets, planned, released := committedDecisions(t, event.TargetWeightStrategyMomentum, heldShadowLogSuffix)
	if len(targets) != 2 {
		t.Fatalf("%d targets decisions, want one for each of two month ends", len(targets))
	}
	run := committedHeldRun(t)
	if len(run.cfg.Glide.BondFunds) == 0 {
		t.Fatalf("configuration %+v, want a glide with bond funds", run.cfg)
	}
	for i, riskOff := range []bool{false, true} {
		d := targets[i]
		if d.Outcome != event.TargetsOutcomeDecided || d.Momentum.RiskOff != riskOff {
			t.Errorf("month end %d: %+v, want a decided month with risk_off %v", i+1, d, riskOff)
		}
		if d.Glide.BondShare <= 0 {
			t.Errorf("month end %d: glide %+v, want a bond share above zero", i+1, d.Glide)
		}
		for _, fund := range run.cfg.Glide.BondFunds {
			if sleeveWeight(d, fund.InstrumentID, event.SleeveBond) <= 0 {
				t.Errorf("month end %d: targets %+v, want a bond-sleeve share of %s", i+1, d.Targets, fund.InstrumentID)
			}
		}
		treasury := run.cfg.Momentum.RiskOffInstrument
		if got := sleeveWeight(d, treasury, event.SleeveMomentum); (got > 0) != riskOff {
			t.Errorf("month end %d: momentum-sleeve share of %s is %v, want one only when risk-off (%v)", i+1, treasury, got, riskOff)
		}
	}
	if a, b := targets[0].Glide, targets[1].Glide; a.BondShare >= b.BondShare {
		t.Errorf("bond shares %v then %v, want the second month's larger: the glide is read by the month", a.BondShare, b.BondShare)
	}
	// The first month must really meet the band rule with CCC: held and
	// targeted, at least a whole share away from its target, and by no more
	// than the band allows (docs/manual/momentum.md, rebalance_band).
	target, price, netLiquidation := 0.0, run.rawCloses["CCC"], run.snapshot.NetLiquidation
	for _, w := range targets[0].Targets {
		if w.InstrumentID == "CCC" {
			target = w.Weight
		}
	}
	held := run.snapshot.Quantity("CCC")
	if target <= 0 || held <= 0 || price <= 0 || netLiquidation <= 0 {
		t.Fatalf("CCC target %v, held %d at %v of net liquidation %v, want it held and targeted in the first month", target, held, price, netLiquidation)
	}
	away := math.Abs(float64(float64(held)*price)/netLiquidation - target)
	if shares := away * netLiquidation / price; shares < 1 {
		t.Errorf("CCC is %v shares from its target, want at least one, so only the band leaves it alone", shares)
	}
	if band := run.cfg.Momentum.RebalanceBand * target; away > band {
		t.Errorf("CCC is %v of net liquidation from its target, want it inside the band of %v", away, band)
	}
	whole, trim, first := false, false, 0
	for _, p := range planned {
		if p.Tag == run.decision {
			first++
			if p.InstrumentID == "CCC" {
				t.Errorf("the first month plans %+v, want CCC left alone inside the rebalance band", p)
			}
		}
		if p.Side != event.OrderSideSell || p.HeldQuantity == 0 {
			continue
		}
		whole = whole || (p.TargetWeight == 0 && p.Quantity == p.HeldQuantity)
		trim = trim || (p.TargetWeight > 0 && p.Quantity > 0 && p.Quantity < p.HeldQuantity)
	}
	if first == 0 {
		t.Errorf("no planned order carries the first decision's tag %q, so the band check compared nothing", run.decision)
	}
	if !whole || !trim {
		t.Errorf("planned %+v, want the sale of a whole holding (%v) and the trim of another (%v)", planned, whole, trim)
	}
	if len(released) == 0 || released[0].Side != event.OrderSideSell || released[0].Send {
		t.Errorf("released %+v, want the first a sale with send false", released)
	}
}

// TestACommittedDeclarationNoGatedLogUsesFailsTheReplay: a committed
// declaration that covers no difference in a log under the current rules
// fails the committed logs' replay. The entry here is one left behind after
// its rules version's logs are superseded: it names a committed log under
// older rules and a record that log holds, so the log is reported, not
// gated, and the entry is listed as "declared but not seen". It covers
// nothing and would only mislead a reader of the file; the check is a second
// guard behind the binding to a log (docs/manual/shadow-replay.md, "In the
// release and nightly on main").
func TestACommittedDeclarationNoGatedLogUsesFailsTheReplay(t *testing.T) {
	expected := filepath.Join(t.TempDir(), "expected.json")
	stale := `{"declarations":[{"reference":"docs/manual/shadow-replay.md#in-the-release-and-nightly-on-main",` +
		`"reason":"an entry left behind by an earlier rules version","strategy":"boost",` +
		`"record_type":"strategy.order.planned","kind":"changed","session":"2024-01-02",` +
		`"record_id":"order-planned:tw-9f9552d6c02157b88b0f6f8f","log":"boost-1.49.0.log"}]}`
	if err := narrowCommittedDeclarations(mustReadDeclarations(t, stale)); err != nil {
		t.Fatalf("the stale entry is not one the committed logs take, so it tests nothing: %v", err)
	}
	if err := os.WriteFile(expected, []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	report, err := shadowReplayOf(t, "-repo", filepath.Join("..", ".."), "-expected", expected, shadowLogsDir)
	verdict := committedReplayVerdict(report, err)
	if verdict == nil || !strings.Contains(verdict.Error(), "declared but not seen") {
		t.Errorf("the committed replay with a declaration bound to a log no longer gated = %v, want it refused as declared but not seen\n%s", verdict, report)
	}
}

func mustReadDeclarations(t *testing.T, file string) []shadow.Declaration {
	t.Helper()
	declarations, err := shadow.ReadDeclarations(strings.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	return declarations
}

// TestACommittedDeclarationMustNameItsSessionAndRecord: a declaration for
// the committed logs names the one session and the one record it covers,
// and the committed log it covers, so it can never cover the same record
// in another log.
// The logs are never rewritten, so a broader one (a whole record type, or
// a record ID prefix) would exempt every later change of that kind in that
// log from the release's replay for as long as its rules version is
// current (docs/manual/shadow-replay.md, "In the release and nightly on
// main").
func TestACommittedDeclarationMustNameItsSessionAndRecord(t *testing.T) {
	narrow := shadow.Declaration{Strategy: "boost", RecordType: "strategy.order.planned", Kind: "changed",
		Session: "2024-01-03", RecordID: "order-1", Log: "boost-1.49.0.log"}
	if err := narrowCommittedDeclarations([]shadow.Declaration{narrow}); err != nil {
		t.Errorf("a declaration naming its session, record and log was refused: %v", err)
	}
	noSession, noRecord, prefix, noLog, uncommitted := narrow, narrow, narrow, narrow, narrow
	noSession.Session = ""
	noRecord.RecordID = ""
	prefix.RecordID = "order-*"
	noLog.Log = ""
	uncommitted.Log = "boost-0.0.0.log"
	for name, d := range map[string]shadow.Declaration{"no session": noSession, "no record": noRecord, "a record prefix": prefix,
		"no log": noLog, "a log not committed": uncommitted} {
		err := narrowCommittedDeclarations([]shadow.Declaration{narrow, d})
		if err == nil || !strings.Contains(err.Error(), "declaration 2") {
			t.Errorf("a declaration with %s = %v, want it refused, naming declaration 2", name, err)
		}
	}
}

// TestTheCommittedDeclarationsAreNarrow: the committed declarations file,
// when there is one, holds only declarations naming their session, their
// exact record and the committed log they cover.
func TestTheCommittedDeclarationsAreNarrow(t *testing.T) {
	file, err := os.Open(shadowLogsExpected)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	declarations, err := shadow.ReadDeclarations(file)
	if err != nil {
		t.Fatalf("%s: %v", shadowLogsExpected, err)
	}
	if err := narrowCommittedDeclarations(declarations); err != nil {
		t.Errorf("%s: %v", shadowLogsExpected, err)
	}
}

// narrowCommittedDeclarations refuses, naming it, the first declaration
// that is not exact (Declaration.Exact: one session and one exact record
// ID, no "*" prefix) or that does not name, in its log field, a committed
// log: the committed logs take only those (docs/manual/shadow-replay.md,
// "In the release and nightly on main").
func narrowCommittedDeclarations(declarations []shadow.Declaration) error {
	for i, d := range declarations {
		if d.Log == "" {
			return fmt.Errorf("declaration %d names no log; a declaration for the committed logs names the log it covers", i+1)
		}
		if info, err := os.Lstat(filepath.Join(shadowLogsDir, d.Log)); err != nil || !info.Mode().IsRegular() || filepath.Ext(d.Log) != ".log" {
			return fmt.Errorf("declaration %d names the log %q, which is not a committed log in %s", i+1, d.Log, shadowLogsDir)
		}
		if d.Exact() {
			continue
		}
		switch {
		case d.Session == "":
			return fmt.Errorf("declaration %d names no session; a declaration for the committed logs names the session it covers", i+1)
		case d.RecordID == "":
			return fmt.Errorf("declaration %d names no record_id; a declaration for the committed logs names the record it covers", i+1)
		default:
			return fmt.Errorf("declaration %d covers the record ID prefix %q; a declaration for the committed logs names one record", i+1, d.RecordID)
		}
	}
	return nil
}

// committedReplayVerdict is the result of a replay of the committed logs:
// the engine's own result, and a failure when the report lists a committed
// declaration as "declared but not seen". The engine declares only the
// differences of logs under the current rules, so an unused entry is one no
// gated log needs: most often it names a log no longer gated, so it covers
// nothing and is removed, the check standing as a second guard behind the
// binding to a log (docs/manual/shadow-replay.md, "In the release and
// nightly on main").
func committedReplayVerdict(report string, err error) error {
	if err != nil {
		return err
	}
	for _, line := range strings.Split(report, "\n") {
		if strings.Contains(line, "declared but not seen:") {
			return fmt.Errorf("a committed declaration covers no difference in a log under the current rules; remove it from %s: %s",
				shadowLogsExpected, strings.TrimSpace(line))
		}
	}
	return nil
}
