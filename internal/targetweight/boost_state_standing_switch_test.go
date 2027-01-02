package targetweight

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

const engagedSwitchError = "cannot state an engaged Boost switch"

func TestBoostStandingSwitch(t *testing.T) {
	t.Run("backdated", testBoostBackdatedSwitch)
	t.Run("equal_time", testBoostEqualTimeSwitch)
	t.Run("while_engaged", testBoostWhileEngaged)
	t.Run("structure", testBoostSwitchStructure)
}

// Seed only the live gate. The writer cannot commit an engagement yet,
// so replay must recover the preceding disengaged state (ADR 0030 §§1–2, 4).
func (r *laterRun) engageSwitch(t *testing.T) {
	t.Helper()
	p := event.KillSwitchPayload{AccountID: r.cfg.AccountID, AsOf: refusalAt, Engaged: true, Operator: "owner", Detail: "stop"}
	if err := r.gate.SetKillSwitch("first", p); err != nil {
		t.Fatal(err)
	}
	g := r.gate.StandingSnapshot()
	if !g.KillEngaged || g.KillID != "first" || !g.LastKillSet || g.LastKill != "first" || !g.LastKillAt.Equal(refusalAt) {
		t.Fatalf("missing initial engagement: %+v", g)
	}
}

// A stale instruction leaves the switch in force (ADR 0019, amendment
// of 2026-10-17). Its refusal emits no mark, even when the engaged
// standing also prevents construction (ADR 0030 §§1–3).
func testBoostBackdatedSwitch(t *testing.T) {
	const refusal = "targetweight: operator.kill-switch stale: risklimit: kill switch stale states 2025-01-02T20:00:00Z, earlier than %s, already applied for account joint at 2025-01-02T21:00:00Z; " +
		"the owner's instructions are ordered by the time they state, so this one would undo a later one: record it again with the current time if it is still meant"
	for _, tc := range []struct {
		name, prior string
		engaged     bool
	}{
		{"disengage_after_engage", "first", false},
		{"while_engaged", "first", true},
		{"never_engaged", "switch", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := laterStart{mode: event.TradingModeDryRun}
			r := fixture.start(t, nil)
			in := reportOf(t, r.Handler, "stale", event.KillSwitchEventType, event.KillSwitchSchemaVersion,
				event.KillSwitchPayload{AccountID: r.cfg.AccountID, AsOf: refusalAt.Add(-time.Hour), Engaged: tc.engaged, Operator: "owner", Detail: "stale"})
			want := fmt.Sprintf(refusal, tc.prior)
			if tc.prior == "switch" {
				r.applyLater(t, "switch", 3)
				in.Sequence = 4
				r.checkDisengagedCommit(t, in, fixture, want)
				return
			}
			r.engageSwitch(t)
			before := r.gate.StandingSnapshot()
			in.Sequence = 3
			r.checkSwitchFailure(t, in, fixture, fixture.start(t, nil), want, engagedSwitchError)
			if len(r.prefix) != 0 || !reflect.DeepEqual(before, r.gate.StandingSnapshot()) {
				t.Fatal("backdated switch emitted decisions or changed standing")
			}
		})
	}
}

// At equal times the later instruction wins (ADR 0019, amendment of
// 2026-10-17). A repeat keeps the original engagement. Construction
// refuses an engaged result (ADR 0030 §§1–2). Whether a release may
// commit over an uncommitted engagement remains open.
func testBoostEqualTimeSwitch(t *testing.T) {
	fixture := laterStart{mode: event.TradingModeDryRun}
	t.Run("disengage_after_disengage", func(t *testing.T) {
		r := fixture.start(t, nil)
		r.applyLater(t, "switch", 3)
		in := laterInput(t, r.Handler, "switch")
		in.ID, in.Sequence = "repeat", 4
		r.checkDisengagedCommit(t, in, fixture, "")
	})
	for _, tc := range []struct {
		name, engagement string
	}{
		{"engage_after_engage", "first"},
		{"engage_after_disengage", "engaged_switch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, control := fixture.start(t, nil), fixture.start(t, nil)
			in := laterInput(t, r.Handler, "engaged_switch")
			if tc.engagement == "first" {
				r.engageSwitch(t)
				in.Sequence = 3
			} else {
				r.applyLater(t, "switch", 3)
				control.applyLater(t, "switch", 3)
				in.Sequence = 4
			}
			r.checkSwitchFailure(t, in, fixture, control, "", engagedSwitchError)
			g := r.gate.StandingSnapshot()
			if len(r.prefix) != 0 || !g.KillEngaged || g.KillID != tc.engagement ||
				!g.LastKillSet || g.LastKill != in.ID || !g.LastKillAt.Equal(refusalAt) {
				t.Fatalf("want engagement %q without decisions, got %+v, %d decisions", tc.engagement, g, len(r.prefix))
			}
		})
	}
}

// After a committed release, only an accepted repeat replaces standing.
// Both groups link to the release and become the successor's predecessor
// on the live and resumed paths (ADR 0030 §§1–4).
func (r *laterRun) checkDisengagedCommit(t *testing.T, in event.Envelope, fixture laterStart, refusal string) {
	t.Helper()
	want := r.gate.StandingSnapshot()
	if want.KillEngaged || want.KillID != "" || !want.LastKillSet || want.LastKill != "switch" || !want.LastKillAt.Equal(refusalAt) {
		t.Fatalf("missing committed release: %+v", want)
	}
	standing := []event.StateStanding{}
	if refusal == "" {
		want.LastKill = in.ID
		standing = append(standing, event.StateStanding{AccountID: want.AccountID, State: want.State, MarginLevel: want.AlarmLevel,
			ScopeInstrumentIDs: want.ScopeInstrumentIDs, ScopeCashComponents: want.ScopeCashComponents,
			ScopeOrderIDs: want.ScopeOrderIDs, ScopeOrderInstruments: want.ScopeOrderInstruments, KillSwitchInputID: &in.ID})
	}
	out, err := r.rec.Apply(t.Context(), in)
	if (r.cause != nil) != (refusal != "") || r.cause != nil && r.cause.Error() != refusal ||
		!errors.Is(err, r.cause) || err != nil && err.Error() != refusal || len(r.prefix) != 0 {
		t.Fatalf("want %q and no decisions, got handler %v, recorder %v, %d decisions", refusal, r.cause, err, len(r.prefix))
	}
	group, ok := r.rec.Committed(in.ID)
	if !ok || r.rec.Failed() || group.Refusal != refusal || !reflect.DeepEqual(group.Input, in) {
		t.Fatalf("want %s committed with refusal %q, got committed=%t, refusal %q", in.ID, refusal, ok, group.Refusal)
	}
	if len(out) != 1 || len(group.Decisions) != 1 || !reflect.DeepEqual(group.Decisions[0], replay.Stamp(in, out[0], 3)) {
		t.Fatalf("want one matching decision, got %d delivered and %d committed", len(out), len(group.Decisions))
	}
	d := group.Decisions[0]
	if d.Type != event.AccountStateEventType || d.ID != "account-state:4" {
		t.Fatalf("want account-state:4 alone, got %s %s", d.Type, d.ID)
	}
	state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	if err != nil || state.PreviousStateID == nil || *state.PreviousStateID != "account-state:3" ||
		state.Report != nil || !reflect.DeepEqual(state.Standing, standing) {
		t.Fatalf("wrong switch state: %+v, %v", state, err)
	}
	resumed := fixture.start(t, r.log.Bytes())
	for _, run := range []*laterRun{r, resumed} {
		if got := run.gate.StandingSnapshot(); !reflect.DeepEqual(got, want) {
			t.Fatalf("want standing %+v, got %+v", want, got)
		}
		run.applyLater(t, "successor", 5)
	}
	if !bytes.Equal(r.log.Bytes(), resumed.log.Bytes()) {
		t.Fatal("resume changed the successor's committed bytes")
	}
	fixture.start(t, r.log.Bytes())
}

func testBoostWhileEngaged(t *testing.T) {
	t.Run("fail", testBoostEngagedFailures)
	for _, tc := range []struct {
		name, kind, mode, refusal string
	}{
		{"mark", "mark", event.TradingModeDryRun, ""},
		{"cash_movement", "cash_movement", event.TradingModeDryRun, ""},
		{"bar", "bar", event.TradingModePaper, ""},
		{"quiet_session", "session", event.TradingModeDryRun, ""},
		{"duplicate_close", "session", event.TradingModeDryRun, "targetweight: session 2025-01-02 21:00:00 +0000 UTC does not follow the last, 2025-01-02 21:00:00 +0000 UTC"},
		{"refused_retirement/dry", "refused_retirement", event.TradingModeDryRun,
			"targetweight: retirement retire names order tw-unknown in a dry-run, which sends no order and ends each it releases " +
				"with its own synthetic cancel, so it has nothing to retire: find what fed it before going on"},
		{"refused_retirement/paper", "refused_retirement", event.TradingModePaper, "targetweight: retirement retire names order tw-unknown, which this run did not release"},
		{"refused_lifecycle", "refused_lifecycle", event.TradingModePaper, "targetweight: lifecycle status reports order tw-unknown, which this run did not release"},
		{"snapshot_accepted", "snapshot_accepted", event.TradingModePaper, ""},
		{"snapshot_refused", "snapshot_refused", event.TradingModePaper, `targetweight: snapshot for account "other"; this run decides "DUfixture"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := laterStart{mode: tc.mode}
			r, control := fixture.start(t, nil), fixture.start(t, nil)
			var in event.Envelope
			switch tc.name {
			case "duplicate_close":
				r.applyLater(t, "session", 3)
				control.applyLater(t, "session", 3)
				in = laterInput(t, r.Handler, tc.kind)
				in.ID, in.Sequence = "duplicate", 4
			case "snapshot_accepted":
				in = bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, bookAt, 8530)
			case "snapshot_refused":
				in, _ = refusedSnapshot(t, r.Handler, "account", 3)
			default:
				in = laterInput(t, r.Handler, tc.kind)
				in.Sequence = 3
			}
			r.engageSwitch(t)
			before := r.gate.StandingSnapshot()
			bookBefore, hadBook := r.gate.BookSnapshot()
			r.checkSwitchFailure(t, in, fixture, control, tc.refusal, engagedSwitchError)
			if !reflect.DeepEqual(before, r.gate.StandingSnapshot()) {
				t.Fatal("later input changed engaged standing")
			}
			switch tc.kind {
			case "refused_retirement", "refused_lifecycle":
				if len(r.prefix) != 1 {
					t.Fatalf("want one refusal mark, got %d decisions", len(r.prefix))
				}
				checkLaterMark(t, r.Handler, in, replay.Stamp(in, r.prefix[0], 2), tc.refusal)
			default:
				if len(r.prefix) != 0 {
					t.Fatalf("want no decisions, got %d", len(r.prefix))
				}
			}
			switch tc.kind {
			case "mark":
				if r.mark == nil || !r.mark.AsOf.Equal(laterDepositAt.Add(time.Hour)) {
					t.Fatal("handler did not adopt the mark")
				}
			case "cash_movement":
				checkLaterCash(t, r.Handler)
			case "bar":
				if r.bar == nil || !r.bar.PeriodEnd.Equal(refusalAt.Add(24*time.Hour)) {
					t.Fatal("handler did not retain the bar")
				}
			case "session":
				if r.counted != (tc.name == "quiet_session") || !r.lastPeriod.Equal(refusalAt) {
					t.Fatal("only the quiet close should advance the session")
				}
			case "snapshot_accepted":
				book, ok := r.gate.BookSnapshot()
				if !ok || book.AnchorID != in.ID || r.snapshot == nil || !r.snapshotCash || !r.snapshot.AsOf.Equal(bookAt) {
					t.Fatal("handler and gate must adopt the cash snapshot before construction fails")
				}
			case "snapshot_refused":
				book, ok := r.gate.BookSnapshot()
				if ok != hadBook || !reflect.DeepEqual(book, bookBefore) || r.snapshot != nil || r.snapshotCash {
					t.Fatal("refused snapshot changed the gate book or the handler snapshot")
				}
			}
		})
	}
}

// An incident takes precedence over engagement. Engagement masks the
// checks for readings, an advanced close and decisions (ADR 0030 §§1–3).
func testBoostEngagedFailures(t *testing.T) {
	const failedClose = "targetweight: targetweight: strategy.targets.decided targets-decided:DUfixture:2025-01-02T21:00:00Z: " +
		"invalid targets decided payload: boost gap session 2025-01-02 is not before the session 2025-01-02 whose bar the decision read"
	for _, tc := range []struct {
		name, kind, mode, refusal, construction string
	}{
		{"deciding_buy", "deciding_session", event.TradingModePaper, "", engagedSwitchError},
		{"failed_after_advance", "deciding_session", event.TradingModePaper, failedClose, engagedSwitchError},
		{"unexpected_switch_decision", "engaged_switch", event.TradingModeDryRun, "", engagedSwitchError},
		{"margin", "margin", event.TradingModeDryRun, "", engagedSwitchError},
		{"broker", "broker_clear", event.TradingModeDryRun, "", engagedSwitchError},
		{"incident", "engine_state", event.TradingModePaper, "", "cannot state a Boost incident"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := laterStart{mode: tc.mode}
			r, control := fixture.start(t, nil), fixture.start(t, nil)
			in := laterInput(t, r.Handler, tc.kind)
			in.Sequence = 3
			if tc.kind == "deciding_session" {
				for _, run := range []*laterRun{r, control} {
					run.prepareSwitchClose(t, tc.name == "deciding_buy")
				}
				in.Sequence = 5
			}
			r.engageSwitch(t)
			last := "first"
			if tc.kind == "engaged_switch" {
				last = in.ID
				r.writer.inner = &switchDecisionProbe{r.boostOpeningProbe, laterInput(t, r.Handler, "recovered")}
			}
			r.checkSwitchFailure(t, in, fixture, control, tc.refusal, tc.construction)
			g := r.gate.StandingSnapshot()
			if !g.KillEngaged || g.KillID != "first" || !g.LastKillSet || g.LastKill != last || !g.LastKillAt.Equal(refusalAt) {
				t.Fatalf("lost engagement or last switch: %+v", g)
			}
			switch tc.kind {
			case "deciding_session":
				if !r.counted || !r.lastPeriod.Equal(refusalAt) || r.bar != nil || len(r.gap) != 0 {
					t.Fatal("close did not advance and consume the bar and gap")
				}
				if tc.name == "deciding_buy" {
					checkEngagedBuy(t, r.prefix)
				} else if len(r.prefix) != 0 {
					t.Fatal("failed close emitted decisions")
				}
			case "engaged_switch":
				if len(r.prefix) != 1 || r.prefix[0].Type != event.TargetsDecidedEventType || r.prefix[0].ID != "recovered" {
					t.Fatal("missing injected switch decision")
				}
			default:
				checkLaterEffect(t, r.boostOpeningProbe, in, tc.kind)
			}
		})
	}
}

// The matching snapshot leads to a buy plan. A gap on the bar's own date
// fails target validation after the close advances (ADR 0026 point 5).
func (r *laterRun) prepareSwitchClose(t *testing.T, buy bool) {
	t.Helper()
	var first event.Envelope
	if buy {
		first = bookSnapshot(t, r.Handler, "s1:account.snapshot", 3, refusalAt, 8530)
	} else {
		at := refusalAt.Add(-time.Hour)
		first = reportOf(t, r.Handler, "gap", event.SessionClosedEventType, event.SessionClosedSchemaVersion,
			event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"OTHER"}})
		first.Sequence, first.EventTime, first.Source = 3, at, "marketdata"
	}
	bar := boostOpeningBar(t, r.Handler, "SPY")
	bar.Sequence = 4
	for _, in := range []event.Envelope{first, bar} {
		if out, err := r.rec.Apply(t.Context(), in); err != nil || len(out) != 1 || out[0].Type != event.AccountStateEventType {
			t.Fatalf("%s: want only a committed state, got %d decisions, %v", in.ID, len(out), err)
		}
	}
}

// The switch refuses the planned buy (ADR 0026 point 3). The whole
// prefix remains live evidence only (ADR 0030 §1).
func checkEngagedBuy(t *testing.T, prefix []event.Envelope) {
	t.Helper()
	if len(prefix) != 3 || prefix[0].Type != event.TargetsDecidedEventType ||
		prefix[1].Type != event.OrderPlannedEventType || prefix[2].Type != event.OrderRefusedEventType {
		t.Fatal("want a target, buy plan and refusal")
	}
	var target event.TargetsDecidedPayload
	if err := event.DecodeStrict(prefix[0].Payload, &target); err != nil || target.Outcome != event.TargetsOutcomeDecided {
		t.Fatalf("want decided target, got %q, %v", target.Outcome, err)
	}
	var plan event.OrderPlannedPayload
	var refusal event.OrderRefusedPayload
	if err := event.DecodeStrict(prefix[1].Payload, &plan); err != nil {
		t.Fatal(err)
	}
	if err := event.DecodeStrict(prefix[2].Payload, &refusal); err != nil {
		t.Fatal(err)
	}
	if len(target.Targets) != 1 || target.Targets[0].InstrumentID != "SPY" || target.Targets[0].Weight != 0.98 {
		t.Errorf("want a single SPY target at 0.98, got %+v", target.Targets)
	}
	if plan.Tag != prefix[0].ID || plan.Side != event.OrderSideBuy || plan.InstrumentID != "SPY" ||
		plan.TargetWeight != 0.98 || plan.Quantity != 61 || plan.LimitPrice != 105 ||
		refusal.InstrumentID != plan.InstrumentID || refusal.Quantity != plan.Quantity ||
		refusal.PlanID != prefix[1].ID || refusal.ClientOrderID != plan.ClientOrderID || refusal.Side != event.OrderSideBuy ||
		refusal.Reason != event.RefusedKillSwitch ||
		refusal.Detail != "the kill switch is engaged (first): every order is refused except the margin account's one sale back to 98%" {
		t.Fatalf("wrong buy or switch refusal: %+v, %+v", plan, refusal)
	}
}

// Inject a decision after the real switch update so the writer and
// recorder both see the unexpected prefix (ADR 0030 §1).
type switchDecisionProbe struct {
	*boostOpeningProbe
	decision event.Envelope
}

func (p *switchDecisionProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	out, err := p.boostOpeningProbe.Apply(ctx, in)
	out = append(out, p.decision)
	p.prefix = out
	return p.prefix, err
}

// Construction failure preserves both causes and the live prefix, stops
// the recorder and releases nothing. A fresh recorder, handler and
// builder resume the committed log (ADR 0030 §§1–4).
func (r *laterRun) checkSwitchFailure(t *testing.T, in event.Envelope, fixture laterStart, control *laterRun, refusal, construction string) {
	t.Helper()
	before, held := bytes.Clone(r.log.Bytes()), r.rec.Entries()
	r.watchBuild(t, r.writer, in)
	out, err := r.rec.Apply(t.Context(), in)
	if (r.cause != nil) != (refusal != "") || r.cause != nil && r.cause.Error() != refusal {
		t.Fatalf("want handler reason %q, got %v", refusal, r.cause)
	}
	want := "targetweight: build account state for " + in.ID + ": " + construction
	if r.builds != 1 || r.construction == nil || r.construction.Error() != construction ||
		!errors.Is(err, r.construction) || !slices.Contains(strings.Split(err.Error(), "\n"), want) {
		t.Fatalf("want one build failure %q, got %d builds, %v", want, r.builds, err)
	}
	if r.cause != nil && !errors.Is(err, r.cause) {
		t.Fatalf("lost handler refusal %v in %v", r.cause, err)
	}
	if _, ok := r.rec.Committed(in.ID); ok || !r.rec.Failed() || len(out) != 0 || !bytes.Equal(before, r.log.Bytes()) {
		t.Fatal("construction failure committed, delivered or left the recorder usable")
	}
	next := held[len(held)-1].Envelope.Sequence + 1
	held = append(held, journal.Entry{Kind: journal.KindInput, Envelope: in})
	for i, d := range r.prefix {
		held = append(held, journal.Entry{Kind: journal.KindDecision, Envelope: replay.Stamp(in, d, next+uint64(i))})
	}
	if !reflect.DeepEqual(held, r.rec.Entries()) {
		t.Fatal("live journal lost the input or stamped prefix")
	}
	r.checkNext(t, r.writer, r.rec, &r.log, in, err, false)
	resumed := fixture.start(t, r.log.Bytes())
	if !reflect.DeepEqual(resumed.gate.StandingSnapshot(), control.gate.StandingSnapshot()) {
		t.Fatal("recovery changed the last committed standing")
	}
	for _, run := range []*laterRun{resumed, control} {
		run.applyLater(t, "successor", in.Sequence)
	}
	if !bytes.Equal(resumed.log.Bytes(), control.log.Bytes()) {
		t.Fatal("recovery changed the successor's committed bytes")
	}
}

// ADR 0030 §2 requires the effective engagement and the input that set
// the switch. A repeat can have different IDs. The later provenance
// check must decide that case from history. Today it is refused.
func testBoostSwitchStructure(t *testing.T) {
	h, _ := boostOpening(t, false)
	for _, tc := range []struct {
		name     string
		engaged  bool
		id, last string
	}{
		{"engaged_without_id", true, "", "first"},
		{"id_without_engaged", false, "first", "first"},
		{"engaged_without_last", true, "first", ""},
		{"engaged_empty_last", true, "first", ""},
		{"repeat_ids_differ", true, "first", "repeat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := h.gate.StandingSnapshot()
			g.KillEngaged, g.KillID = tc.engaged, tc.id
			if tc.name != "engaged_without_last" {
				g.LastKillSet, g.LastKill, g.LastKillAt = true, tc.last, refusalAt
			}
			if got, err := boostLaterStanding(g, false); err == nil || err.Error() != engagedSwitchError || !reflect.DeepEqual(got, event.StateStanding{}) {
				t.Fatalf("want empty standing and %q, got %+v, %v", engagedSwitchError, got, err)
			}
		})
	}
}
