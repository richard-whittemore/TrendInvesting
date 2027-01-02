package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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

// Each composition applies and builds the recovered prefix once. A repeated
// request must add no Apply, build or committed group (ADR 0030 §§1, 4).
type momentumLaterProbe struct {
	*targetweight.Handler
	mu             sync.Mutex
	applied, built map[string]int
	sink           startSink
}

func (q *momentumLaterProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	q.mu.Lock()
	q.applied[in.ID]++
	q.mu.Unlock()
	return q.Handler.Apply(ctx, in)
}

func (q *momentumLaterProbe) wrap(c composition) replay.Handler {
	q.Handler = c.handler.(*targetweight.Handler)
	q.applied, q.built = map[string]int{}, map[string]int{}
	build := targetweight.MomentumState(q.Handler)
	return targetweight.WithAccountState(q, func(r targetweight.StateResult) (event.AccountStatePayload, error) {
		q.mu.Lock()
		q.built[r.Input.ID]++
		q.mu.Unlock()
		return build(r)
	})
}

// Inspect the flushed copy before shutdown can add a stop record (ADR 0027 §§3–4).
func (q *momentumLaterProbe) check(t *testing.T, inputs []event.Envelope) []byte {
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

type momentumLaterPlan struct {
	*replyPlan
	reason string
	second operator.Record
	// refusal, when set, is the build error expected to stop the recorder.
	refusal string
}

func newMomentumLaterPlan(t *testing.T, paper bool) *momentumLaterPlan {
	t.Helper()
	var f startFixture
	if paper {
		f = firstFixture(t, "momentum", "empty")
		if f.cfg.Mode != modePaper || f.cfg.Execution.QuantityScale() != event.FractionalQuantityScale {
			t.Fatal("expected a fractional paper account")
		}
	} else {
		f = dryMomentumOpening(t, false)
	}
	c := fsOpen(t, f)
	p := &momentumLaterPlan{replyPlan: &replyPlan{startFixture: f, comp: c.comp, inputs: c.inputs}}
	if !paper {
		at := boostSession(0)
		p.send(t, "calendar", event.SessionCalendarEventType, event.SessionCalendarSchemaVersion, at,
			event.SessionCalendarPayload{Source: "fixture", Sessions: []string{at.Format(time.DateOnly), boostSession(1).Format(time.DateOnly)}}, false)
	}
	return p
}

// Exercise the opt-in writer through the decider and the adapter socket.
// Only the committed log sees the account state (ADR 0030 §1).
func TestMomentumStateLast(t *testing.T) {
	for _, kind := range []string{"quiet", "second_bar", "stale_mark", "status", "retire"} {
		for _, path := range []string{"live", "resume_redeliver"} {
			name := kind + "/" + path
			switch {
			case kind == "status" || kind == "retire":
				name = "plain/" + path + "/" + kind
			case kind != "quiet":
				name = "unmarked/" + path + "/" + kind
			}
			t.Run(name, func(t *testing.T) {
				p := newMomentumLaterPlan(t, false)
				at := boostSession(0)
				switch kind {
				case "quiet":
					p.bar(t, false)
					p.closeSession(t)
					p.mark(t, true)
				case "second_bar":
					p.bar(t, false)
					dup := p.inputs[len(p.inputs)-1]
					dup.ID = "bar:second"
					p.request(t, dup, true)
					p.reason = "targetweight: a second bar for SPY before its session closed"
				case "stale_mark":
					p.mark(t, false)
					dup := p.inputs[len(p.inputs)-1]
					dup.ID = "mark:stale"
					p.request(t, dup, true)
					p.reason = fmt.Sprintf("targetweight: mark for SPY as of %s does not follow the last, %s", at, at)
				case "status", "retire":
					p.plainRefusal(t, kind)
				}
				p.exerciseLater(t, path == "resume_redeliver")
			})
		}
	}
	// A disengaging switch and a Flex transfer on disk precede the mark.
	// A second disengage follows it; the resumed run finds the delivery
	// marker and redelivers the mark (ADR 0030 §§2, 4, ADR 0027 §4).
	for _, mode := range []string{"dry", "approved"} {
		for _, path := range []string{"", "second_disengage/", "resume_marker/"} {
			t.Run("prelude/"+path+mode, func(t *testing.T) {
				p := newMomentumLaterPlan(t, mode == "approved")
				if mode == "dry" {
					p.bar(t, false)
					p.closeSession(t)
				}
				p.clearance = laterSwitch(t, p.cfg.AccountID, 0)
				p.mark(t, true)
				if path == "second_disengage/" {
					p.second = laterSwitch(t, p.cfg.AccountID, 1)
				}
				p.exerciseLater(t, path == "resume_marker/")
			})
		}
	}
	// A later state cannot state an engaged switch, so its state is refused
	// and the recorder stops before commit (ADR 0030 §§2–3, ADR 0019).
	t.Run("prelude/engaging/dry/direct", func(t *testing.T) {
		p := newMomentumLaterPlan(t, false)
		p.bar(t, false)
		p.closeSession(t)
		var err error
		p.clearance, err = operator.KillSwitch(event.KillSwitchPayload{AccountID: p.cfg.AccountID, Engaged: true, Operator: "owner", Detail: "engage", AsOf: time.Date(2026, 10, 18, 13, 0, 0, 0, time.UTC)})
		startCheck(t, err)
		p.mark(t, true)
		p.refusal = "cannot state an engaged Momentum switch or its decisions"
		o := p.isolated(t)
		o.logPath, o.cashLedger = instanceDirs(t, "momentum")
		o.operatorDir = filepath.Join(filepath.Dir(o.logPath), "operator")
		makeOperatorInbox(t, o.operatorDir)
		p.serveLater(t, o, false, func(q *momentumLaterProbe, send func(replyRequest, string) []byte) {
			for _, req := range p.requests {
				p.queue(t, o, req)
				send(req, "")
			}
			q.mu.Lock()
			defer q.mu.Unlock()
			if id := p.clearance.Envelope(0, "", "").ID; q.applied[id] != 1 || q.built[id] != 1 || q.applied["mark:0"] != 0 {
				t.Fatalf("engaging switch: Apply %v builds %v", q.applied, q.built)
			}
			// No durable commit settled the switch, whatever journal evidence
			// the recorder keeps, so it stays pending: unchanged in the inbox
			// with neither a delivered nor a refused note, either of which
			// would settle it on restart (ADR 0027).
			if got, err := os.ReadFile(filepath.Join(o.operatorDir, p.clearance.FileName())); err != nil || !bytes.Equal(got, p.clearance.Encode()) {
				t.Fatalf("engaging switch left the inbox or changed: %q %v", got, err)
			}
			for _, suffix := range []string{deliveredSuffix, refusedSuffix} {
				if _, err := os.Lstat(noteFor(o.operatorDir, p.clearance.FileName(), suffix)); !os.IsNotExist(err) {
					t.Fatalf("engaging switch has a %s note: %v", suffix, err)
				}
			}
		})
	})
}

// A refused paper status keeps its exact reply after resume. Retirements
// lack per-call evidence, so none can advance the log (ADR 0030 §§1–4).
func TestMomentumPlainState(t *testing.T) {
	for _, kind := range []string{"status", "retire", "retire/foreign_account", "retire/wrong_scale"} {
		t.Run(kind+"/paper", func(t *testing.T) {
			p := newMomentumLaterPlan(t, true)
			p.plainRefusal(t, kind)
			if kind == "status" {
				p.exerciseLater(t, true)
				return
			}
			p.refusal = "cannot prove the Momentum paper refusal for this handler and input"
			// The decider returns the handler and builder errors, the missing
			// state and the last committed sequence (ADR 0030 §§1, 3).
			want := "apply event retire at sequence 3: " + p.reason +
				"\ntargetweight: build account state for retire: execution.order.retired: " + p.refusal +
				"\njournal: event retire at input 3 is missing final strategy.account.state decision" +
				" (retire was given sequence 3 and not recorded; the run stops, so its log ends at sequence 2)"
			for _, path := range []string{"direct", "socket"} {
				t.Run(path, func(t *testing.T) {
					p.serveLater(t, p.isolated(t), path == "socket", func(q *momentumLaterProbe, send func(replyRequest, string) []byte) {
						before := q.check(t, p.inputs[:2])
						send(p.requests[0], want)
						q.sink.mu.Lock()
						defer q.sink.mu.Unlock()
						if !bytes.Equal(before, bytes.Join(q.sink.writes, nil)) {
							t.Fatal("paper retirement changed the log")
						}
					})
				})
			}
		})
	}
}

func (p *momentumLaterPlan) plainRefusal(t *testing.T, kind string) {
	t.Helper()
	at := boostSession(0)
	if kind == "status" {
		p.cancelUnknown(t, at, true)
		p.reason = "targetweight: execution.order.lifecycle status:unknown names order tw-unknown, which this run never released"
		return
	}
	retire := event.OrderRetiredPayload{AccountID: p.cfg.AccountID, ClientOrderID: "tw-unknown", InstrumentID: "SPY",
		Side: event.OrderSideBuy, Quantity: 10000, QuantityScale: 10000, LimitPrice: 100,
		Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
	switch {
	case p.cfg.Mode == modeDryRun:
		p.reason = "targetweight: retirement retire names order tw-unknown in a dry-run, which sends no order and ends each it releases with its own synthetic cancel, so it has nothing to retire: find what fed it before going on"
	case kind == "retire/foreign_account":
		retire.AccountID = "other"
		p.reason = fmt.Sprintf("targetweight: execution.order.retired retire is for account %q; this run decides %q", retire.AccountID, p.cfg.AccountID)
	case kind == "retire/wrong_scale":
		retire.Quantity, retire.QuantityScale = 1, 0
		p.reason = "targetweight: report quantity scale 0 does not match account scale 10000"
	default:
		p.reason = "targetweight: execution.order.retired retire names order tw-unknown, which this run never released"
	}
	p.send(t, "retire", event.OrderRetiredEventType, retire.SchemaVersion(), at, retire, true)
}

func (p *momentumLaterPlan) exerciseLater(t *testing.T, repeat bool) {
	t.Helper()
	if p.second.ID != "" {
		p.inputs = append(p.inputs, p.second.Envelope(uint64(len(p.inputs)+1), p.comp.strategyVersion, p.comp.configurationHash))
	}
	next := boostSession(0).Add(time.Hour)
	p.send(t, "mark:fresh", event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, next,
		event.MarkRecordedPayload{InstrumentID: "SPY", Price: 101, Source: event.AdapterIBKR, AsOf: next}, false)
	if p.second.ID != "" {
		// The waiting wire request still carries the next unshifted sequence.
		q := &p.requests[len(p.requests)-1]
		q.sent.Sequence--
		q.raw = append(startJSON(t, q.sent), '\n')
	}
	t.Run("direct", func(t *testing.T) { p.continueLater(t, repeat, false) })
	t.Run("socket", func(t *testing.T) { p.continueLater(t, repeat, true) })
}

func (p *momentumLaterPlan) continueLater(t *testing.T, repeat, socket bool) {
	target := p.requests[len(p.requests)-2]
	var prefix, first, whole, marker []byte
	for _, resume := range []bool{false, true} {
		o := p.isolated(t)
		if p.clearance.ID != "" {
			o.logPath, o.cashLedger = instanceDirs(t, "momentum")
			o.operatorDir = filepath.Join(filepath.Dir(o.logPath), "operator")
			makeOperatorInbox(t, o.operatorDir)
			if resume {
				startCheck(t, os.Mkdir(operatorNotesDir(o.operatorDir), 0o700))
				p.queue(t, o, target)
				// Only the marker keeps the inbox from reading the record
				// again, so a record it cannot decode would stop the run
				// if the marker were ignored (operatorInbox.pending).
				startCheck(t, os.WriteFile(filepath.Join(o.operatorDir, p.clearance.FileName()), []byte("not an operator record\n"), 0o600))
				startCheck(t, os.WriteFile(noteFor(o.operatorDir, p.clearance.FileName(), deliveredSuffix), marker, 0o600))
			}
		}
		if resume {
			o.approvalPath = ""
			o.resumePath = filepath.Join(filepath.Dir(o.logPath), "crash.log")
			startCheck(t, os.WriteFile(o.resumePath, prefix, 0o600))
		}
		p.serveLater(t, o, socket, func(q *momentumLaterProbe, send func(replyRequest, string) []byte) {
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
					if want := fmt.Sprintf("delivered: it is journalled at sequence %d\n", target.at-2); string(marker) != want {
						t.Fatalf("delivery marker %q, want %q", marker, want)
					}
				}
			} else if !bytes.Equal(q.check(t, p.inputs[:target.at]), prefix) {
				t.Fatal("resume changed prefix")
			}
			if repeat && (!bytes.Equal(first, send(target, p.reason)) || !bytes.Equal(q.check(t, p.inputs[:target.at]), prefix)) {
				t.Fatal("redelivery changed reply or log")
			}
			if p.second.ID != "" {
				startCheck(t, os.WriteFile(filepath.Join(o.operatorDir, p.second.FileName()), p.second.Encode(), 0o600))
			}
			send(p.requests[len(p.requests)-1], "")
			got := q.check(t, p.inputs)
			// Once the successor is committed, the quiet mark is stale.
			// Its old ID must still return its original reply (ADR 0027 §4).
			if repeat && target.sent.Type == event.MarkRecordedEventType && p.reason == "" {
				if !bytes.Equal(first, send(target, "")) || !bytes.Equal(q.check(t, p.inputs), got) {
					t.Fatal("redelivering the older mark changed the reply or log")
				}
			}
			if resume && !bytes.Equal(got, whole) {
				t.Fatal("resume changed continuation")
			}
			whole = got
			p.checkLaterStates(t, got)
		})
	}
}

func (p *momentumLaterPlan) checkLaterStates(t *testing.T, raw []byte) {
	t.Helper()
	entries := readStart(t, raw, false, false).Entries
	var previous string
	var approvalID *string
	for i, in := range p.inputs {
		if len(entries) == 0 || entries[0].Kind != journal.KindInput || !reflect.DeepEqual(entries[0].Envelope, in) {
			t.Fatalf("wrong input at %d: want %s", i+1, in.ID)
		}
		entries = entries[1:]
		if i == 0 {
			continue
		}
		if i == 1 && p.cfg.Mode == modePaper {
			if in.Type != event.OperatorRunApprovedEventType || len(entries) == 0 || entries[0].Kind != journal.KindDecision ||
				entries[0].Envelope.Type != event.RunApprovalAcceptedEventType || entries[0].Envelope.ID != "run-approval-accepted:"+in.ID ||
				entries[0].Envelope.CausationID != in.ID {
				t.Fatal("missing approval acceptance before opening state")
			}
			approvalID = &in.ID
			entries = entries[1:]
		}
		// A plain refusal's mark comes first, then the state (ADR 0030 §3).
		var refusal *string
		if event.RecordsRefusal(in.Type) {
			if len(entries) == 0 || entries[0].Kind != journal.KindDecision || entries[0].Envelope.ID != "input-refused:"+in.ID ||
				entries[0].Envelope.Type != event.InputRefusedEventType || entries[0].Envelope.CausationID != in.ID {
				t.Fatalf("%s: missing refusal mark", in.ID)
			}
			mark := entries[0].Envelope
			reason, err := event.RefusalMarkReason(in, mark)
			if err != nil || mark.Source != "target-weight" || mark.SchemaVersion != event.InputRefusedSchemaVersion || reason != p.reason {
				t.Fatalf("%s: wrong refusal mark from %q at version %d: %q, %v", in.ID, mark.Source, mark.SchemaVersion, reason, err)
			}
			refusal = &mark.ID
			entries = entries[1:]
		}
		if len(entries) == 0 || entries[0].Kind != journal.KindDecision {
			t.Fatal("missing state")
		}
		d := entries[0].Envelope
		entries = entries[1:]
		got, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		startCheck(t, err)
		if d.ID != fmt.Sprintf("account-state:%d", i+1) || d.Type != event.AccountStateEventType {
			t.Fatal("missing final state")
		}
		if i == 1 {
			start := event.StateStart{ConfigurationInputID: p.inputs[0].ID, ApprovalDisposition: "dry"}
			if approvalID != nil {
				start.ApprovalDisposition, start.AcceptedApprovalID = "accepted", approvalID
			}
			if !reflect.DeepEqual(got.Start, &start) || got.PreviousStateID != nil ||
				len(got.Standing) != 1 || !reflect.DeepEqual(got.Standing[0].AcceptedApprovalID, approvalID) {
				t.Fatal("wrong opening or approval link")
			}
		} else {
			want := p.initialState(in)
			want.PreviousStateID = &previous
			want.Book = []event.StateBook{}
			// A disengaging switch replaces the standing with its own input
			// ID; any other later input leaves it unchanged (ADR 0030 §2).
			if in.Type == event.KillSwitchEventType {
				want.Standing[0].KillSwitchInputID = &in.ID
				want.Standing[0].AcceptedApprovalID = approvalID
			} else {
				want.Standing = []event.StateStanding{}
			}
			want.Releases = []event.StateRelease{}
			want.CashAccount = []event.StateCashAccount{}
			want.Strategy.Momentum = &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}
			if refusal != nil {
				want.Report = &event.StateReport{Outcome: "refused", ClientOrderIDs: []string{}, RefusalDecisionID: refusal,
					PossibleVenueOrderIDs: []string{}, AllEarlierReleases: in.Type == event.OrderLifecycleEventType}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: got %+v, want %+v", in.ID, got, want)
			}
		}
		previous = d.ID
	}
	if len(entries) != 0 {
		t.Fatal("unexpected trailing records")
	}
}

func (p *momentumLaterPlan) serveLater(t *testing.T, o options, socket bool, drive func(*momentumLaterProbe, func(replyRequest, string) []byte)) {
	t.Helper()
	var q momentumLaterProbe
	restore := p.installWriter(&q.sink, true, q.wrap)
	defer restore()
	if !socket {
		p.directLater(t, o, &q, drive)
		return
	}
	stop := startEngine(t, o)
	defer func() {
		err := stop()
		if p.refusal != "" {
			if err == nil || !strings.Contains(err.Error(), p.refusal) {
				t.Errorf("want engine stop for %q, got %v", p.refusal, err)
			}
		} else if err != nil && !t.Failed() {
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

// Exercise the guard without transport, including its recovered cursor (ADR 0027 §4).
func (p *momentumLaterPlan) directLater(t *testing.T, o options, q *momentumLaterProbe, drive func(*momentumLaterProbe, func(replyRequest, string) []byte)) {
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
		before, _ := engine.Next()
		reply, cause := decide(t.Context(), req.sent)
		if p.refusal != "" && req.at == p.requests[len(p.requests)-1].at {
			if cause == nil || !strings.Contains(cause.Error(), p.refusal) || (reason != "" && cause.Error() != reason) ||
				!rec.Failed() || !reflect.DeepEqual(reply, event.Envelope{}) {
				t.Fatalf("%s: want the recorder stopped by %q, got %v", req.sent.ID, p.refusal, cause)
			}
			return nil
		}
		if next, ok := engine.Next(); !ok || next != max(before, req.at+1) || rec.Failed() || guard.failure() != nil {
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
