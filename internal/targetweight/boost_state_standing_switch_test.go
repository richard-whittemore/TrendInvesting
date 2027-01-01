package targetweight

import (
	"bytes"
	"errors"
	"reflect"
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
	const want = "targetweight: operator.kill-switch stale: risklimit: kill switch stale states 2025-01-02T20:00:00Z, earlier than first, already applied for account joint at 2025-01-02T21:00:00Z; " +
		"the owner's instructions are ordered by the time they state, so this one would undo a later one: record it again with the current time if it is still meant"
	for _, tc := range []struct {
		name    string
		engaged bool
	}{{"disengage_after_engage", false}, {"while_engaged", true}} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := laterStart{mode: event.TradingModeDryRun}
			r := fixture.start(t, nil)
			r.engageSwitch(t)
			before := r.gate.StandingSnapshot()
			in := reportOf(t, r.Handler, "stale", event.KillSwitchEventType, event.KillSwitchSchemaVersion,
				event.KillSwitchPayload{AccountID: r.cfg.AccountID, AsOf: refusalAt.Add(-time.Hour), Engaged: tc.engaged, Operator: "owner", Detail: "stale"})
			in.Sequence = 3
			r.checkSwitchFailure(t, in, fixture, fixture.start(t, nil))
			if r.cause == nil || r.cause.Error() != want || len(r.prefix) != 0 {
				t.Fatalf("want %q and no decisions, got %v and %d decisions", want, r.cause, len(r.prefix))
			}
			if !reflect.DeepEqual(before, r.gate.StandingSnapshot()) {
				t.Fatal("backdated switch changed standing")
			}
		})
	}
}

// Equal times admit the later instruction without starting a new
// engagement (ADR 0019, amendment of 2026-10-17). The resulting
// engaged standing still stops construction (ADR 0030 §§1–2).
func testBoostEqualTimeSwitch(t *testing.T) {
	fixture := laterStart{mode: event.TradingModeDryRun}
	r := fixture.start(t, nil)
	r.engageSwitch(t)
	in := laterInput(t, r.Handler, "engaged_switch")
	in.Sequence = 3
	r.checkSwitchFailure(t, in, fixture, fixture.start(t, nil))
	g := r.gate.StandingSnapshot()
	if r.cause != nil || len(r.prefix) != 0 || !g.KillEngaged || g.KillID != "first" ||
		!g.LastKillSet || g.LastKill != in.ID || !g.LastKillAt.Equal(refusalAt) {
		t.Fatalf("want accepted repeat without decisions, got %+v, %v, %d decisions", g, r.cause, len(r.prefix))
	}
}

func testBoostWhileEngaged(t *testing.T) {
	for _, tc := range []struct {
		name, kind, mode, refusal string
	}{
		{"mark", "mark", event.TradingModeDryRun, ""},
		{"cash_movement", "cash_movement", event.TradingModeDryRun, ""},
		{"bar", "bar", event.TradingModePaper, ""},
		{"quiet_session", "session", event.TradingModeDryRun, ""},
		{"duplicate_close", "session", event.TradingModeDryRun, "does not follow the last"},
		{"refused_retirement/dry", "refused_retirement", event.TradingModeDryRun, "nothing to retire"},
		{"refused_retirement/paper", "refused_retirement", event.TradingModePaper, "which this run did not release"},
		{"refused_lifecycle", "refused_lifecycle", event.TradingModePaper, "which this run did not release"},
		{"snapshot_accepted", "snapshot_accepted", event.TradingModePaper, ""},
		{"snapshot_refused", "snapshot_refused", event.TradingModePaper, "this run decides"},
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
			r.checkSwitchFailure(t, in, fixture, control)
			if !reflect.DeepEqual(before, r.gate.StandingSnapshot()) {
				t.Fatal("later input changed engaged standing")
			}
			if (r.cause != nil) != (tc.refusal != "") || r.cause != nil && !strings.Contains(r.cause.Error(), tc.refusal) {
				t.Fatalf("want handler reason %q, got %v", tc.refusal, r.cause)
			}
			switch tc.kind {
			case "refused_retirement", "refused_lifecycle":
				if len(r.prefix) != 1 {
					t.Fatalf("want one refusal mark, got %d decisions", len(r.prefix))
				}
				checkLaterMark(t, r.Handler, in, replay.Stamp(in, r.prefix[0], 2), r.cause.Error())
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
				if r.snapshot != nil {
					t.Fatal("handler adopted a refused snapshot")
				}
			}
		})
	}
}

// Construction failure preserves both causes and the live prefix, stops
// the recorder and releases nothing. Only a fresh run may continue from
// the last committed state (ADR 0030 §§1–4).
func (r *laterRun) checkSwitchFailure(t *testing.T, in event.Envelope, fixture laterStart, control *laterRun) {
	t.Helper()
	before, held := bytes.Clone(r.log.Bytes()), r.rec.Entries()
	r.watchBuild(t, r.writer, in)
	out, err := r.rec.Apply(t.Context(), in)
	if r.builds != 1 || r.construction == nil || r.construction.Error() != engagedSwitchError ||
		!errors.Is(err, r.construction) || !strings.Contains(err.Error(), "build account state") {
		t.Fatalf("want one build failure naming %q, got %d builds, %v", engagedSwitchError, r.builds, err)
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
