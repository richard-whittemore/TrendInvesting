package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// A first paper run holding more SPY than Boost's target: the deciding
// close releases one sell through the real builder, and a later v4
// snapshot names it while it works (ADR 0030 §§1, 4; docs/manual/boost.md,
// "The one order").
func newOrderRunPlan(t *testing.T) *laterPlan {
	t.Helper()
	f := laterFixture(t, true)
	f.approval.StartingBook = &event.StartingBook{Currency: "USD", TotalCash: -2000,
		Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 30}}}
	f.opts.approvalPath = writeJSON(t, "approval.json", f.approval)
	p := newLaterPlan(t, f)
	if len(p.inputs) != 2 || p.inputs[1].Type != event.OperatorRunApprovedEventType {
		t.Fatal("expected the configuration and the first-run approval")
	}
	p.bar(t, false)
	p.orderSnapshot(t, "snapshot:0", boostSession(0))
	p.mark(t, false)
	p.closeSession(t)
	p.orderSnapshot(t, "snapshot:1", boostSession(0).Add(time.Minute))
	return p
}

func (p *laterPlan) orderSnapshot(t *testing.T, id string, at time.Time) {
	p.send(t, id, event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, at, event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: p.cfg.AccountID, AsOf: at, Currency: "USD",
			NetLiquidation: 10000, Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 30}}},
		SettledCash: new(float64(-2000)), TotalCash: -2000,
	}, false)
}

type orderRunSend func(req replyRequest) (reply []byte, cause error)

// Drive the guard without transport. A repeat must leave the cursor where it
// was; a new input must advance it by one (ADR 0027 §4, ADR 0030 §4).
func (p *laterPlan) directOrderRun(t *testing.T, o options, drive func(*laterProbe, orderRunSend)) {
	t.Helper()
	p.directOrderResume(t, o, nil, drive)
}

// directOrderResume hands a resume error to refused instead of failing, with
// the probe, so a caller can inspect what the new log holds.
func (p *laterPlan) directOrderResume(t *testing.T, o options, refused func(*laterProbe, error), drive func(*laterProbe, orderRunSend)) {
	t.Helper()
	var q laterProbe
	restore := p.installWriter(&q.sink, true, q.wrap)
	defer restore()
	c, err := compose(o.configPath, o.build, mustAsOf(t, o.asOf))
	startCheck(t, err)
	approval, err := freshRunApproval(o, c)
	startCheck(t, err)
	var recovery journal.Recovery
	if o.resumePath != "" {
		recovery = recoverFile(t, o.resumePath)
		approval, err = checkRecordedApproval(o, c, recovery)
		startCheck(t, err)
	}
	startCheck(t, armApproval(c.handler, approval))
	var dest memoryLog
	q.sink.SyncWriter = &dest
	log, err := journal.CreateLog(&q.sink, logHeader(c))
	startCheck(t, err)
	rec := testRecorder(t, true, c.handler, log)
	engine, err := replay.New(rec)
	startCheck(t, err)
	if o.resumePath != "" {
		err = resumeRun(t.Context(), engine, rec, recovery)
		if refused != nil {
			refused(&q, err)
			return
		}
		startCheck(t, err)
	} else {
		for _, in := range p.inputs[:p.requests[0].sent.Sequence-1] {
			_, err = engine.Apply(t.Context(), in)
			startCheck(t, err)
		}
	}
	guard := &wireGuard{identity: servingIdentity(c)}
	defer guard.close()
	decide := newDecider(guard, engine, rec, c.strategyVersion, c.configurationHash, nil)
	drive(&q, func(req replyRequest) ([]byte, error) {
		before, _ := engine.Next()
		reply, cause := decide(t.Context(), req.sent)
		want := req.at + 1
		if req.at < before {
			want = before
		}
		// A refused snapshot behind the sell stops construction before
		// commit. A redelivery conflict leaves the run usable (ADR 0030 §§2, 4).
		wantStop := cause != nil && req.at == before && req.sent.Type == event.AccountSnapshotEventType
		if next, ok := engine.Next(); !ok || next != want || rec.Failed() != wantStop || guard.isStopped() != wantStop {
			t.Fatalf("%s next=%d want %d failed=%t: %v", req.sent.ID, next, want, rec.Failed(), cause)
		}
		if cause != nil {
			if !reflect.DeepEqual(reply, event.Envelope{}) {
				t.Fatalf("%s: a refusal carried a reply", req.sent.ID)
			}
			return []byte(cause.Error()), cause
		}
		return append(startJSON(t, transport.Response{Envelope: &reply}), '\n'), nil
	})
}

// The target, plan and sell release are this run's first three wire
// decisions. Earlier account states take no wire numbers (ADR 0030 §1).
func checkOrderRelease(t *testing.T, raw []byte, deciding event.Envelope) {
	t.Helper()
	var r transport.Response
	startCheck(t, json.Unmarshal(raw, &r))
	if r.Envelope == nil || r.Envelope.CausationID != deciding.ID || r.Envelope.Sequence != deciding.Sequence {
		t.Fatalf("wrong release reply %s", raw)
	}
	var body struct {
		Decisions []event.Envelope `json:"decisions"`
	}
	startCheck(t, json.Unmarshal(r.Envelope.Payload, &body))
	want := []string{event.TargetsDecidedEventType, event.OrderPlannedEventType, event.OrderReleasedEventType}
	if len(body.Decisions) != len(want) {
		t.Fatalf("release reply has %d decisions, want %d", len(body.Decisions), len(want))
	}
	for i, d := range body.Decisions {
		if d.Type != want[i] || d.Sequence != uint64(i+1) || d.CausationID != deciding.ID {
			t.Fatalf("decision %d: %s sequence %d", i, d.Type, d.Sequence)
		}
	}
	var release event.OrderReleasedPayload
	decodeReplyPayload(t, body.Decisions[2], &release)
	if release.Side != event.OrderSideSell || release.Mode != modePaper || !release.Send || release.InstrumentID != "SPY" || release.Quantity <= 0 {
		t.Fatalf("expected a paper sell to send, got %+v", release)
	}
}

// The committed state after the close names the working sell; the second v4
// snapshot commits with no decision (ADR 0030 §§1, 4).
func checkOrderStates(t *testing.T, raw []byte, inputs []event.Envelope) {
	t.Helper()
	entries := readStart(t, raw, false, false).Entries
	states := map[string]event.AccountStatePayload{}
	decisions := map[string]int{}
	var last string
	for _, e := range entries {
		if e.Kind == journal.KindInput {
			last = e.Envelope.ID
			continue
		}
		if e.Envelope.Type == event.AccountStateEventType {
			s, err := event.DecodeAccountState(e.Envelope.Payload, e.Envelope.SchemaVersion)
			startCheck(t, err)
			states[last] = s
			continue
		}
		decisions[last]++
	}
	closing, snapshot := inputs[5], inputs[6]
	if decisions[closing.ID] != 3 || decisions[snapshot.ID] != 0 {
		t.Fatalf("decisions per input %v", decisions)
	}
	for _, id := range []string{closing.ID, snapshot.ID} {
		s, ok := states[id]
		if !ok || len(s.Orders) != 1 || s.Orders[0].Side != event.OrderSideSell || s.Orders[0].End != nil || s.Orders[0].CausingInputID != closing.ID {
			t.Fatalf("%s: expected one working sell, got %+v", id, s)
		}
	}
	// The release reserves against the deciding snapshot; the next snapshot
	// moves the basis (ADR 0030 §2).
	for id, basis := range map[string]string{closing.ID: inputs[3].ID, snapshot.ID: snapshot.ID} {
		w, sell := states[id].WorkingSells, states[id].Orders[0]
		if len(w) != 1 || w[0].SnapshotID == nil || *w[0].SnapshotID != basis || w[0].Quantity == nil || *w[0].Quantity != sell.Quantity ||
			!reflect.DeepEqual(w[0].ClientOrderIDs, []string{sell.ClientOrderID}) {
			t.Fatalf("%s: wrong reservation %+v", id, w)
		}
	}
}

func TestBoostOrderStateRun(t *testing.T) {
	t.Run("premises", func(t *testing.T) {
		p := newOrderRunPlan(t)
		p.directOrderRun(t, p.isolated(t), func(q *laterProbe, send orderRunSend) {
			for _, req := range p.requests {
				reply, cause := send(req)
				startCheck(t, cause)
				if req.sent.ID == "session:0" {
					checkOrderRelease(t, reply, p.inputs[req.at-1])
				}
			}
			checkOrderStates(t, q.check(t, p.inputs), p.inputs)
		})
	})
	release := 3 // p.requests index of the deciding close
	t.Run("basis_same_second", func(t *testing.T) {
		p := newOrderRunPlan(t)
		p.directOrderRun(t, p.isolated(t), func(q *laterProbe, send orderRunSend) {
			for _, req := range p.requests[:release+1] {
				_, cause := send(req)
				startCheck(t, cause)
			}
			prefix := q.check(t, p.inputs[:p.requests[release].at])
			req := p.requests[release+1]
			req.sent.Payload, req.sent.PayloadHash = p.inputs[3].Payload, p.inputs[3].PayloadHash
			_, cause := send(req)
			if cause == nil || !strings.Contains(cause.Error(), "does not follow the last") ||
				!strings.Contains(cause.Error(), "cannot change a stated Boost sell reservation") {
				t.Fatalf("same cutoff: %v", cause)
			}
			q.sink.mu.Lock()
			defer q.sink.mu.Unlock()
			if !bytes.Equal(q.sink.flushed[len(q.sink.flushed)-1], prefix) {
				t.Fatal("refused snapshot changed the committed log")
			}
		})
	})
	for _, when := range []string{"immediate", "after_newer", "after_resume"} {
		t.Run("redelivery/release/"+when, func(t *testing.T) {
			p := newOrderRunPlan(t)
			target := p.requests[release]
			if target.sent.ID != "session:0" {
				t.Fatal("wrong release request")
			}
			var first, whole, prefix []byte
			o := p.isolated(t)
			p.directOrderRun(t, o, func(q *laterProbe, send orderRunSend) {
				for i, req := range p.requests {
					reply, cause := send(req)
					startCheck(t, cause)
					if i == release {
						first = reply
						prefix = q.check(t, p.inputs[:target.at])
						if when == "immediate" {
							p.checkRepeat(t, q, send, target, first, prefix, target.at)
						}
					}
				}
				whole = q.check(t, p.inputs)
				if when == "after_newer" {
					p.checkRepeat(t, q, send, target, first, whole, uint64(len(p.inputs)))
				}
			})
			checkOrderRelease(t, first, p.inputs[target.at-1])
			if when != "after_resume" {
				return
			}
			// Resume a crash copy taken after the release, then continue.
			o = p.isolated(t)
			o.resumePath = filepath.Join(filepath.Dir(o.logPath), "crash.log")
			o.approvalPath = ""
			startCheck(t, os.WriteFile(o.resumePath, prefix, 0o600))
			p.directOrderRun(t, o, func(q *laterProbe, send orderRunSend) {
				if !bytes.Equal(q.check(t, p.inputs[:target.at]), prefix) {
					t.Fatal("resume changed prefix")
				}
				p.checkRepeat(t, q, send, target, first, prefix, target.at)
				_, cause := send(p.requests[release+1])
				startCheck(t, cause)
				if !bytes.Equal(q.check(t, p.inputs), whole) {
					t.Fatal("continuation differs from uninterrupted log")
				}
			})
		})
	}
	t.Run("redelivery/conflict", func(t *testing.T) {
		p := newOrderRunPlan(t)
		target := p.requests[release]
		var prefix []byte
		p.directOrderRun(t, p.isolated(t), func(q *laterProbe, send orderRunSend) {
			for _, req := range p.requests[:release+1] {
				_, cause := send(req)
				startCheck(t, cause)
			}
			prefix = q.check(t, p.inputs[:target.at])
			changed := target
			changed.sent.RecordedAt = changed.sent.RecordedAt.Add(1)
			reply, cause := send(changed)
			if cause == nil || !strings.Contains(cause.Error(), "was committed with different content") {
				t.Fatalf("conflicting body: %s", reply)
			}
			if !bytes.Equal(q.check(t, p.inputs[:target.at]), prefix) {
				t.Fatal("conflict changed the log")
			}
		})
	})
}

// Resume just before and after the sell release and after the next snapshot
// restates its reservation. Through the next mark, the continued run must
// reproduce the uninterrupted replies and log byte for byte (ADR 0030 §4).
func TestBoostOrderStateRunResume(t *testing.T) {
	p := newOrderRunPlan(t)
	p.fresh(t)
	var whole []byte
	prefixes := make([][]byte, len(p.requests))
	replies := make([][]byte, len(p.requests))
	p.directOrderRun(t, p.isolated(t), func(q *laterProbe, send orderRunSend) {
		for i, req := range p.requests {
			reply, cause := send(req)
			startCheck(t, cause)
			replies[i] = reply
			prefixes[i] = q.check(t, p.inputs[:req.at])
		}
		whole = q.check(t, p.inputs)
		checkOrderStates(t, whole, p.inputs)
	})
	const release, restatement = 3, 4
	if p.requests[release].sent.ID != "session:0" || p.requests[restatement].sent.ID != "snapshot:1" {
		t.Fatal("wrong release or reservation snapshot")
	}
	for name, i := range map[string]int{
		"before_release":    release - 1,
		"after_release":     release,
		"after_restatement": restatement,
	} {
		t.Run(name, func(t *testing.T) {
			prefix := prefixes[i]
			o := p.isolated(t)
			o.resumePath = filepath.Join(filepath.Dir(o.logPath), "crash.log")
			o.approvalPath = ""
			startCheck(t, os.WriteFile(o.resumePath, prefix, 0o600))
			p.directOrderRun(t, o, func(q *laterProbe, send orderRunSend) {
				if !bytes.Equal(q.check(t, p.inputs[:p.requests[i].at]), prefix) {
					t.Fatal("resume changed prefix")
				}
				for j := i + 1; j < len(p.requests); j++ {
					req := p.requests[j]
					reply, cause := send(req)
					startCheck(t, cause)
					if !bytes.Equal(reply, replies[j]) {
						t.Fatalf("%s: continuation reply differs from uninterrupted reply", req.sent.ID)
					}
				}
				if !bytes.Equal(q.check(t, p.inputs), whole) {
					t.Fatal("continuation differs from uninterrupted log")
				}
			})
		})
	}
	// Change only the working sell's reservation basis in the committed state
	// of the second snapshot, with a freshly computed hash chain: resume stops
	// at that input before it commits (ADR 0030 §4; ADR 0016).
	t.Run("diverge/working_sell", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "whole.log")
		startCheck(t, os.WriteFile(src, whole, 0o600))
		recovery := recoverFile(t, src)
		snapshot := p.inputs[6]
		changed := false
		path := rewriteLog(t, "crash.log", recovery, recovery.Header, nil, func(g []journal.Entry) {
			if g[0].Envelope.ID != snapshot.ID {
				return
			}
			d := &g[len(g)-1].Envelope
			s, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			startCheck(t, err)
			if len(s.WorkingSells) != 1 || *s.WorkingSells[0].SnapshotID != snapshot.ID {
				t.Fatal("expected the stated reservation")
			}
			s.WorkingSells[0].SnapshotID = new(p.inputs[3].ID)
			d.Payload = startJSON(t, s)
			d.PayloadHash = event.HashPayload(d.Payload)
			startCheck(t, d.Validate())
			changed = true
		})
		if !changed {
			t.Fatal("no state rewritten")
		}
		o := p.isolated(t)
		o.resumePath, o.approvalPath = filepath.Join(filepath.Dir(o.logPath), "crash.log"), ""
		startCheck(t, os.WriteFile(o.resumePath, readFile(t, path), 0o600))
		p.directOrderResume(t, o, func(q *laterProbe, err error) {
			var div *journal.ResumeDivergenceError
			if !errors.As(err, &div) || div.Input != snapshot.ID {
				t.Fatalf("want divergence at %s, got %v", snapshot.ID, err)
			}
			q.sink.mu.Lock()
			raw := q.sink.flushed[len(q.sink.flushed)-1]
			q.sink.mu.Unlock()
			if !bytes.Equal(raw, prefixes[release]) {
				t.Fatal("the new log holds more than the prefix before the differing input")
			}
		}, func(*laterProbe, orderRunSend) { t.Fatal("resume went on") })
	})
}

// checkRepeat re-sends the committed release: same reply bytes, no further
// Apply or build, unchanged durable bytes (ADR 0030 §4).
func (p *laterPlan) checkRepeat(t *testing.T, q *laterProbe, send orderRunSend, target replyRequest, first, log []byte, committed uint64) {
	t.Helper()
	again, cause := send(target)
	startCheck(t, cause)
	if !bytes.Equal(again, first) {
		t.Fatalf("redelivery changed reply: %s", again)
	}
	if !bytes.Equal(q.check(t, p.inputs[:committed]), log) {
		t.Fatal("redelivery changed log or counts")
	}
}
