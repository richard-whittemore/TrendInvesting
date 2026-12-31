package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// Count by input identity. The gate deduplicates identical transfers, so
// cash alone cannot expose a second Apply (ADR 0019, ADR 0030 §§1, 4).
type laterProbe struct {
	*targetweight.Handler
	mu             sync.Mutex
	applied, built map[string]int
	sink           startSink
}

func (q *laterProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	q.mu.Lock()
	q.applied[in.ID]++
	q.mu.Unlock()
	return q.Handler.Apply(ctx, in)
}

func (q *laterProbe) wrap(c composition) replay.Handler {
	q.Handler = c.handler.(*targetweight.Handler)
	q.applied, q.built = map[string]int{}, map[string]int{}
	build := targetweight.BoostState(q.Handler)
	return targetweight.WithAccountState(q, func(r targetweight.StateResult) (event.AccountStatePayload, error) {
		q.mu.Lock()
		q.built[r.Input.ID]++
		q.mu.Unlock()
		return build(r)
	})
}

// Inspect the flushed copy before shutdown can add a stop record (ADR 0027 §§3–4).
func (q *laterProbe) check(t *testing.T, inputs []event.Envelope) []byte {
	t.Helper()
	q.sink.mu.Lock()
	defer q.sink.mu.Unlock()
	raw := q.sink.flushed[len(q.sink.flushed)-1]
	recovered := readStart(t, raw, false, false)
	checkStartWrites(t, &q.sink, recovered)
	commits := map[string]int{}
	for _, e := range recovered.Entries {
		if e.Kind == journal.KindInput {
			commits[e.Envelope.ID]++
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.applied) != len(inputs) || len(q.built) != len(inputs)-1 || len(commits) != len(inputs) || len(q.sink.flushed) != len(inputs)+1 {
		t.Fatalf("unexpected counts for %d inputs: Apply %v builds %v commits %v", len(inputs), q.applied, q.built, commits)
	}
	for i, in := range inputs {
		builds := 1
		if i == 0 {
			builds = 0
		}
		if q.applied[in.ID] != 1 || q.built[in.ID] != builds || commits[in.ID] != 1 {
			t.Fatalf("%s: Apply %d builds %d commits %d", in.ID, q.applied[in.ID], q.built[in.ID], commits[in.ID])
		}
	}
	return raw
}

type laterPlan struct {
	*replyPlan
	reason string
	second operator.Record
}

func laterSwitch(t *testing.T, account string, minute int) operator.Record {
	t.Helper()
	op, err := operator.KillSwitch(event.KillSwitchPayload{AccountID: account, Operator: "owner", Detail: "disengage", AsOf: time.Date(2026, 10, 18, 13, minute, 0, 0, time.UTC)})
	startCheck(t, err)
	return op
}

func newLaterPlan(t *testing.T, f startFixture) *laterPlan {
	t.Helper()
	c := fsOpen(t, f)
	p := &laterPlan{replyPlan: &replyPlan{startFixture: f, comp: c.comp, inputs: c.inputs}}
	if f.opts.approvalPath == "" {
		p.bar(t, false)
	}
	return p
}

func (p *laterPlan) fresh(t *testing.T) {
	at := time.Date(2026, 10, 19, 14, 0, 0, 0, time.UTC)
	p.send(t, "mark:fresh", event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, at,
		event.MarkRecordedPayload{InstrumentID: "SPY", Price: 100, Source: "ibkr", AsOf: at}, false)
	if p.second.ID != "" {
		// The waiting wire request still carries the next unshifted sequence.
		q := &p.requests[len(p.requests)-1]
		q.sent.Sequence--
		q.raw = append(startJSON(t, q.sent), '\n')
	}
}

func laterFixture(t *testing.T, paper bool) startFixture {
	t.Helper()
	variant, mode := "config", modeDryRun
	if paper {
		variant, mode = "empty", modePaper
	}
	f := firstFixture(t, "boost", variant)
	f.realBoost = true
	if f.opts.mode != mode || f.cfg.Mode != mode {
		t.Fatal("wrong trading mode")
	}
	return f
}

func TestBoostStateLast(t *testing.T) {
	t.Run("quiet", func(t *testing.T) {
		f := laterFixture(t, false)
		f.opts.asOf = boostSession(0).Add(time.Hour).Format(time.RFC3339)
		p := newLaterPlan(t, f)
		p.closeSession(t)
		p.request(t, identityBar(t, &boostFeed{version: p.comp.strategyVersion, hash: p.comp.configurationHash}, 1, sourceMarketData, 4), true)
		p.mark(t, true)
		p.exerciseLater(t, false)
	})
	for _, path := range []string{"live", "resume_redeliver"} {
		t.Run("unmarked/"+path, func(t *testing.T) {
			p := newLaterPlan(t, laterFixture(t, false))
			dup := p.inputs[1]
			dup.ID = "bar:second"
			p.request(t, dup, true)
			p.reason = "targetweight: a second bar for SPY before its session closed"
			p.exerciseLater(t, path == "resume_redeliver")
		})
	}
	for _, paper := range []bool{false, true} {
		mode := "dry"
		if paper {
			mode = "approved"
		}
		for _, path := range []string{"", "second_disengage/", "resume_marker/"} {
			t.Run("prelude/"+path+mode, func(t *testing.T) {
				p := newLaterPlan(t, laterFixture(t, paper))
				p.clearance = laterSwitch(t, p.cfg.AccountID, 0)
				p.mark(t, true)
				if path == "second_disengage/" {
					p.second = laterSwitch(t, p.cfg.AccountID, 1)
				}
				p.exerciseLater(t, path == "resume_marker/")
			})
		}
	}
}

func TestBoostPlainState(t *testing.T) {
	for _, kind := range []string{"status/unknown_id", "status/undecodable", "retire/unknown_id", "retire/dry"} {
		t.Run(kind, func(t *testing.T) {
			p := newLaterPlan(t, laterFixture(t, kind != "retire/dry"))
			at := boostSession(0)
			switch kind {
			case "status/unknown_id", "status/undecodable":
				p.cancelUnknown(t, at, true)
				p.reason = "targetweight: lifecycle status:unknown reports order tw-unknown, which this run did not release"
				if kind == "status/undecodable" {
					in := p.inputs[2]
					in.Payload = bytes.Replace(in.Payload, []byte(`"quantity":1`), []byte(`"quantity":"one"`), 1)
					in.PayloadHash = event.HashPayload(in.Payload)
					p.inputs = p.inputs[:2]
					p.requests = nil
					p.request(t, in, true)
					p.reason = "targetweight: decode execution.order.lifecycle status:unknown: json: cannot unmarshal string into Go struct field LimitOrderLifecyclePayload.quantity of type int64"
				}
			default:
				p.send(t, "retire", event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, at,
					event.OrderRetiredPayload{AccountID: p.cfg.AccountID, ClientOrderID: "tw-unknown", InstrumentID: "SPY",
						Side: event.OrderSideBuy, Quantity: 1, LimitPrice: 100,
						Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}, true)
				p.reason = "targetweight: retirement retire names order tw-unknown, which this run did not release"
				if kind == "retire/dry" {
					p.reason = "targetweight: retirement retire names order tw-unknown in a dry-run, which sends no order and ends each it releases with its own synthetic cancel, so it has nothing to retire: find what fed it before going on"
				}
			}
			p.exerciseLater(t, false)
		})
	}
}

// Save a crash copy before the next mark. Resume with the same ledger and
// delivery marker, then compare the complete continuation (ADR 0030 §4).
func (p *laterPlan) exerciseLater(t *testing.T, repeat bool) {
	t.Helper()
	if p.second.ID != "" {
		p.inputs = append(p.inputs, p.second.Envelope(6, p.comp.strategyVersion, p.comp.configurationHash))
	}
	p.fresh(t)
	for _, socket := range []bool{false, true} {
		name := "direct"
		if socket {
			name = "socket"
		}
		t.Run(name, func(t *testing.T) { p.continueLater(t, repeat, socket) })
	}
}

func (p *laterPlan) continueLater(t *testing.T, repeat, socket bool) {
	target := p.requests[len(p.requests)-2]
	var prefix, first, whole []byte
	var marker []byte
	for _, resume := range []bool{false, true} {
		o := p.isolated(t)
		if p.clearance.ID != "" {
			o.logPath, o.cashLedger = instanceDirs(t, "joint")
			o.operatorDir = filepath.Join(filepath.Dir(o.logPath), "operator")
			makeOperatorInbox(t, o.operatorDir)
			if resume {
				startCheck(t, os.Mkdir(operatorNotesDir(o.operatorDir), 0o700))
				p.queue(t, o, target)
				startCheck(t, os.WriteFile(noteFor(o.operatorDir, p.clearance.FileName(), deliveredSuffix), marker, 0o600))
			}
		}
		if resume {
			o.resumePath = filepath.Join(filepath.Dir(o.logPath), "crash.log")
			o.approvalPath = ""
			startCheck(t, os.WriteFile(o.resumePath, prefix, 0o600))
		}
		p.serveLater(t, o, socket, func(q *laterProbe, send func(replyRequest, string) []byte) {
			if !resume {
				for _, req := range p.requests[:len(p.requests)-1] {
					if p.clearance.ID != "" {
						p.queue(t, o, req)
					}
					reason := ""
					if req.at == target.at {
						reason = p.reason
					}
					first = send(req, reason)
				}
				prefix = q.check(t, p.inputs[:target.at])
				if p.clearance.ID != "" {
					marker = readFile(t, noteFor(o.operatorDir, p.clearance.FileName(), deliveredSuffix))
					if string(marker) != "delivered: it is journalled at sequence 3\n" {
						t.Fatalf("delivery marker %q", marker)
					}
				}
			} else if !bytes.Equal(q.check(t, p.inputs[:target.at]), prefix) {
				t.Fatal("resume changed prefix")
			}
			if repeat {
				if target.sent.Sequence != 3 || p.clearance.ID != "" && target.at != 5 {
					t.Fatal("wrong original request or applied sequence")
				}
				if !bytes.Equal(first, send(target, p.reason)) || !bytes.Equal(q.check(t, p.inputs[:target.at]), prefix) {
					t.Fatal("redelivery changed reply or log")
				}
			}
			if p.second.ID != "" {
				startCheck(t, os.WriteFile(filepath.Join(o.operatorDir, p.second.FileName()), p.second.Encode(), 0o600))
			}
			fresh := p.requests[len(p.requests)-1]
			if p.clearance.ID != "" && fresh.sent.Sequence != 6 {
				t.Fatal("fresh request must start at 6")
			}
			send(fresh, "")
			got := q.check(t, p.inputs)
			if resume {
				if !bytes.Equal(got, whole) {
					t.Fatal("continuation differs from uninterrupted log")
				}
			} else {
				whole = got
			}
			p.checkLaterStates(t, got)
		})
	}
}

func (p *laterPlan) serveLater(t *testing.T, o options, socket bool, drive func(*laterProbe, func(replyRequest, string) []byte)) {
	t.Helper()
	var q laterProbe
	restore := p.installWriter(&q.sink, true, q.wrap)
	defer restore()
	if !socket {
		p.directLater(t, o, &q, drive)
		return
	}
	stop := startEngine(t, o)
	defer func() {
		if err := stop(); err != nil && !t.Failed() {
			t.Error(err)
		}
	}()
	conn, err := net.DialTimeout("unix", o.socketPath, testWaitBound(t))
	startCheck(t, err)
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	drive(&q, func(req replyRequest, reason string) []byte {
		t.Helper()
		startCheck(t, conn.SetDeadline(time.Now().Add(testWaitBound(t))))
		_, err := conn.Write(req.raw)
		startCheck(t, err)
		frame, err := reader.ReadBytes('\n')
		startCheck(t, err)
		want := expectedFrame(t, p.inputs[req.at-1], req.sent.Sequence, nil, reason)
		if !bytes.Equal(frame, want) {
			t.Fatalf("%s: got %s want %s", req.sent.ID, frame, want)
		}
		return frame
	})
}

func (p *laterPlan) checkLaterStates(t *testing.T, raw []byte) {
	t.Helper()
	entries := readStart(t, raw, false, false).Entries
	var cfg event.TargetWeightConfigurationPayload
	startCheck(t, json.Unmarshal(entries[0].Envelope.Payload, &cfg))
	if cfg.Mode != p.opts.mode {
		t.Fatal("recorded configuration changed mode")
	}
	var approval *string
	var previous string
	for i, in := range p.inputs {
		if len(entries) == 0 || entries[0].Kind != journal.KindInput || !reflect.DeepEqual(entries[0].Envelope, in) {
			t.Fatalf("wrong input at %d: want %s", i+1, in.ID)
		}
		entries = entries[1:]
		if i == 0 {
			continue
		}
		var report *event.StateReport
		if in.Type == event.OrderLifecycleEventType || in.Type == event.OrderRetiredEventType {
			mark := entries[0].Envelope
			reason, err := event.RefusalMarkReason(in, mark)
			if err != nil || reason != p.reason || mark.Type != event.InputRefusedEventType || mark.ID != "input-refused:"+in.ID || mark.SchemaVersion != 1 {
				t.Fatalf("wrong mark %q: %v", reason, err)
			}
			report = &event.StateReport{Outcome: "refused", ClientOrderIDs: []string{}, PossibleVenueOrderIDs: []string{},
				AllEarlierReleases: in.Type == event.OrderLifecycleEventType, RefusalDecisionID: &mark.ID}
			entries = entries[1:]
		}
		d := entries[0].Envelope
		entries = entries[1:]
		got, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		startCheck(t, err)
		if d.ID != fmt.Sprintf("account-state:%d", i+1) || d.Type != event.AccountStateEventType {
			t.Fatal("missing state last")
		}
		if i == 1 {
			if in.Type == event.OperatorRunApprovedEventType {
				approval = &in.ID
			}
			checkBoostOpeningFacts(t, p.startFixture, got, approval)
		} else {
			want := p.initialState(in)
			want.Book = []event.StateBook{}
			want.PreviousStateID = &previous
			want.Report = report
			want.Strategy.Boost = &event.StateBoost{Latched: approval != nil && *p.approval.Boost.Latched, UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
			if in.Type == event.KillSwitchEventType {
				want.Standing[0].AcceptedApprovalID = approval
				want.Standing[0].KillSwitchInputID = &in.ID
			} else {
				want.Standing = []event.StateStanding{}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s got %+v, want %+v", in.ID, got, want)
			}
		}
		previous = d.ID
	}
	if len(entries) != 0 {
		t.Fatal("unexpected trailing records")
	}
}

// Exercise the guard without transport, including its recovered cursor (ADR 0027 §4).
func (p *laterPlan) directLater(t *testing.T, o options, q *laterProbe, drive func(*laterProbe, func(replyRequest, string) []byte)) {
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
		startCheck(t, resumeRun(t.Context(), engine, rec, recovery))
	} else {
		for _, in := range p.inputs[:p.requests[0].sent.Sequence-1] {
			_, err = engine.Apply(t.Context(), in)
			startCheck(t, err)
		}
	}
	guard := &wireGuard{identity: servingIdentity(c)}
	defer guard.close()
	var inbox *operatorInbox
	if o.operatorDir != "" {
		inbox, err = openOperatorInbox(o, c, io.Discard)
		startCheck(t, err)
		inbox.recorder = rec
		guard.ledger, err = openFlexLedger(o, c, &recovery, io.Discard)
		startCheck(t, err)
		guard.ledger.recorder = rec
	}
	decide := newDecider(guard, engine, rec, c.strategyVersion, c.configurationHash, inbox)
	drive(q, func(req replyRequest, reason string) []byte {
		reply, cause := decide(t.Context(), req.sent)
		if next, ok := engine.Next(); !ok || next != req.at+1 || rec.Failed() || guard.failure() != nil {
			t.Fatalf("%s next=%d failed=%t: %v", req.sent.ID, next, rec.Failed(), cause)
		}
		if cause != nil {
			if cause.Error() != reason || !reflect.DeepEqual(reply, event.Envelope{}) {
				t.Fatalf("wrong refusal: %v", cause)
			}
			return []byte(cause.Error())
		}
		got := append(startJSON(t, transport.Response{Envelope: &reply}), '\n')
		startCheck(t, frameMismatch(expectedFrame(t, p.inputs[req.at-1], req.sent.Sequence, nil, reason), got))
		return got
	})
}

// Interleave distinct approved runs. Momentum supplies only the synthetic
// frame control, with its own builder and recorder (ADR 0030 §§1–2).
func TestBoostStatePerRunLater(t *testing.T) {
	a := firstFixture(t, "boost", "latched")
	a.realBoost = true
	a.approval.StartingBook = &event.StartingBook{Currency: "USD", TotalCash: 4000.75, Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 5}}}
	a.opts.approvalPath = writeJSON(t, "approval.json", a.approval)
	fixtures := []startFixture{a, laterFixture(t, true), firstFixture(t, "momentum", "empty")}
	plans := make([]*laterPlan, len(fixtures))
	for i, f := range fixtures {
		p := newLaterPlan(t, f)
		p.clearance = laterSwitch(t, f.cfg.AccountID, i)
		p.mark(t, true)
		if i != 1 {
			p.fresh(t)
		}
		if i == 0 {
			op := laterSwitch(t, f.cfg.AccountID, 5)
			p.inputs = append(p.inputs, op.Envelope(7, p.comp.strategyVersion, p.comp.configurationHash))
		}
		plans[i] = p
	}
	if plans[0].cfg.AccountID == plans[1].cfg.AccountID || plans[0].inputs[1].ID == plans[1].inputs[1].ID || *plans[0].approval.Boost.Latched == *plans[1].approval.Boost.Latched {
		t.Fatal("need different approved Boost runs")
	}
	type stream struct {
		dest memoryLog
		rec  *journal.Recorder
	}
	begin := func(p *laterPlan) *stream {
		s := new(stream)
		c := p.compose(t)
		var w replay.Handler
		if p.realBoost {
			w = (&laterProbe{}).wrap(c)
		} else {
			w = targetweight.WithAccountState(c.handler.(*targetweight.Handler), func(r targetweight.StateResult) (event.AccountStatePayload, error) { return p.stub(r.Input), nil })
		}
		approval, err := readApproval(p.opts.approvalPath)
		startCheck(t, err)
		startCheck(t, armApproval(w, &approval))
		log, err := journal.CreateLog(&s.dest, logHeader(c))
		startCheck(t, err)
		s.rec = testRecorder(t, true, w, log)
		return s
	}
	step := func(s *stream, in event.Envelope) {
		_, err := s.rec.Apply(t.Context(), in)
		startCheck(t, err)
	}
	var runs []*stream
	var solo [][]byte
	for _, p := range plans {
		s := begin(p)
		for _, in := range p.inputs {
			step(s, in)
		}
		if p.realBoost {
			p.checkLaterStates(t, s.dest.Bytes())
		}
		solo = append(solo, s.dest.Bytes())
	}
	for _, p := range plans {
		runs = append(runs, begin(p))
	}
	for j := range plans[0].inputs {
		for i, p := range plans {
			if j < len(p.inputs) {
				step(runs[i], p.inputs[j])
			}
		}
	}
	for i, r := range runs {
		if !bytes.Equal(solo[i], r.dest.Bytes()) {
			t.Errorf("interleaving changed %s", plans[i].cfg.AccountID)
		}
	}
}
