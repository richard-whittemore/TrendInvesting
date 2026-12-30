package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// An ambiguous payload of any of the six marked input types, after a good
// paper prefix, reaches the real outer Apply and is a stopping refusal: one
// version 1 mark, no account state, the bytes kept exactly, both readers
// refusing the line and both starts refusing the log, with the writer off
// and on (ADR 0027, "How it is read"; ADR 0030 §§1, 3;
// docs/manual/restart.md, "The stop sentence"). Two cases also run over
// the socket, and one through the still-open guard.
func TestAmbiguousPayloadInStateLog(t *testing.T) {
	ambCases(t, func(t *testing.T, strategy, kind string, a ambFault) {
		c := ambSetup(t, strategy, kind, a)
		var off *fsRun
		for _, mode := range []string{"off", "on"} {
			t.Run(mode, func(t *testing.T) {
				enabled := mode == "on"
				r := c.record(t, enabled)
				if off == nil {
					off = r
				}
				c.check(t, r, off, enabled)
			})
		}
		name := strategy + "/" + kind + "/" + a.depth
		if a.fault == "repeat" && (name == "boost/fill/top/folded_escaped" || name == "momentum/snapshot/nested") {
			t.Run("socket", func(t *testing.T) { c.exerciseSocket(t) })
		}
		if a.fault == "repeat" && name == "boost/fill/top/folded_escaped" {
			t.Run("guard", func(t *testing.T) { c.exerciseGuard(t) })
		}
	})
}

// ambFault is one member inserted into a clean payload and the finding the
// key walk must report for it. The second decoded key decides whether a
// repeat can name its key (ADR 0027, "How it is read").
type ambFault struct {
	fault, depth, member string
	finding              event.KeyFinding
}

func ambCases(t *testing.T, run func(*testing.T, string, string, ambFault)) {
	for _, strategy := range []string{"boost", "momentum"} {
		for _, kind := range []string{"fill", "lifecycle", "retirement", "clearance", "snapshot", "reconciliation"} {
			add := func(fault, depth, member, key, path string) {
				a := ambFault{fault, depth, member, event.KeyFinding{Path: path, Key: key, Quoted: key != "", NonASCII: fault == "non_ascii"}}
				t.Run(fault+"/"+strategy+"/"+kind+"/"+depth, func(t *testing.T) { run(t, strategy, kind, a) })
			}
			add("repeat", "top", `"account_id":"other-account"`, "account_id", "account_id")
			add("repeat", "nested", `"x":{"a":1,"a":2}`, "a", "x.a")
			add("non_ascii", "top", `"ſide":1`, "", "<a key>")
			add("non_ascii", "nested", `"x":{"ſide":1}`, "", "x.<a key>")
			if kind == "fill" {
				for _, v := range []struct{ name, root, inner string }{
					{"case", "ACCOUNT_ID", "A"},
					{"escape", `account_\u0069d`, `\u0061`},
					{"folded_escaped", `ACCOUNT_\u0049D`, `\u0041`},
				} {
					add("repeat", "top/"+v.name, `"`+v.root+`":"other-account"`, "account_id", "account_id")
					add("repeat", "nested/"+v.name, `"x":{"`+v.inner+`":1,"a":2}`, "a", "x.a")
				}
				add("repeat", "top/case_reversed", `"account_id":"other-account"`, "", "<a key>")
				add("non_ascii", "top/escaped", `"\u017fide":"sell"`, "", "<a key>")
				add("non_ascii", "nested/escaped", `"x":{"\u017fide":"sell"}`, "", "x.<a key>")
			}
			if kind == "reconciliation" {
				add("repeat", "array", `"quantity":99`, "quantity", "positions[0].quantity")
				add("non_ascii", "array", `"\u017fnstrument_id":"other"`, "", "positions[0].<a key>")
			}
		}
	}
}

// ambCase is an fsCase whose last input is the mutated target.
type ambCase struct {
	*fsCase
	a      ambFault
	clean  event.Envelope
	cause  string
	ids    []string
	stated string
}

// Reports follow a first paper close's releases. Observations follow the
// matching-account book, as for the refused observations (ADR 0026 points
// 2 and 5, ADR 0030 §2).
func ambSetup(t *testing.T, strategy, kind string, a ambFault) *ambCase {
	var c *fsCase
	var o event.OrderReleasedPayload
	ac := &ambCase{a: a}
	observation := kind == "snapshot" || kind == "reconciliation"
	var positions []event.AccountPosition
	if observation {
		c = fsOpen(t, firstFixture(t, strategy, "config"))
		at := mustAsOf(t, c.opts.asOf)
		book := event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
			AccountID: c.cfg.AccountID, AsOf: at, Currency: "USD", NetLiquidation: 5000, Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 10}}},
			SettledCash: new(float64(1000)), TotalCash: 1000}
		if strategy == "momentum" {
			startCheck(t, event.DecodeStrict(readMonth(t, momentumMonthPath)[9].Payload, &book))
			// The month's first cash snapshot is flat; a held position gives
			// the reconciliation a first position to repeat a key in.
			book.Positions = []event.AccountPosition{{InstrumentID: "AAA", Quantity: 10}}
		}
		c.add(t, "book", event.AccountSnapshotEventType, 4, at, book)
		positions = book.Positions
		if len(positions) == 0 {
			t.Fatal("the book states no position")
		}
	} else {
		c, o = fsReleased(t, strategy, false)
		for _, d := range c.releases {
			r := fsOrder(t, d, c.cfg.AccountID)
			if r.Side != event.OrderSideBuy || r.Tag != o.Tag {
				t.Fatalf("not one decision's buys: %+v", r)
			}
			ac.ids = append(ac.ids, r.ClientOrderID)
		}
		slices.Sort(ac.ids)
		ac.stated = o.ClientOrderID
		var entries []journal.Entry
		for _, in := range c.inputs {
			entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: in})
		}
		fsUnreported(t, entries, o.ClientOrderID)
	}
	ac.fsCase = c
	at := c.last().EventTime.Add(time.Minute)
	switch kind {
	case "fill":
		p := fillOf(o, "execution:amb", o.Quantity, 0, at)
		ac.clean = c.envelope(t, "fill:amb", event.FillEventType, p.SchemaVersion(), at, fsPayload(t, p.SchemaVersion(), p))
	case "lifecycle":
		p := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-1", InstrumentID: o.InstrumentID,
			Side: o.Side, Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, Status: event.OrderLifecycleStatusCanceled, OccurredAt: at}
		ac.clean = c.envelope(t, "lifecycle:amb", event.OrderLifecycleEventType, p.SchemaVersion(), at, fsPayload(t, p.SchemaVersion(), p))
	case "retirement":
		p := event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
			QuantityScale: o.QuantityScale, Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver,
			Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
		ac.clean = c.envelope(t, "retired:amb", event.OrderRetiredEventType, p.SchemaVersion(), at, fsPayload(t, p.SchemaVersion(), p))
	case "clearance":
		// The operator's clearance of the decision's whole working set, in
		// ascending order, delivered as the inbox delivers it (ADR 0026 point 5).
		rec, err := operator.RebalanceCleared(event.RebalanceClearedPayload{AccountID: c.cfg.AccountID, AsOf: at, DecisionID: o.Tag,
			ClientOrderIDs: ac.ids, Operator: "owner", Detail: "cancelled"})
		startCheck(t, err)
		ac.clean = rec.Envelope(c.last().Sequence+1, c.comp.strategyVersion, c.comp.configurationHash)
	case "snapshot":
		at = at.Add(23 * time.Hour)
		ac.clean = c.broker(t, "broker:amb", c.cfg.AccountID, at)
	case "reconciliation":
		at = at.Add(23 * time.Hour)
		p := event.ReconciliationPayload{AccountID: c.cfg.AccountID, ReconciliationID: "morning", Trigger: event.ReconciliationTriggerMorning, AsOf: at,
			Unreadable: []string{}, Positions: positions, TotalCash: 1000, Currency: "USD"}
		ac.clean = c.envelope(t, "morning:amb", event.ReconciliationEventType, p.SchemaVersion(), at, fsPayload(t, p.SchemaVersion(), p))
	}
	if strategy == "momentum" {
		// Supplied correlation for Momentum, the ID fallback for Boost.
		ac.clean.CorrelationID = "explicit:amb"
	}
	startCheck(t, ac.clean.Validate())
	startCheck(t, event.RefuseAmbiguousPayload(ac.clean.Type, ac.clean.Payload))
	// The unmutated target succeeds on a separate real handler.
	c.control(t, append(slices.Clone(c.inputs), ac.clean))
	target, cause := a.mutate(t, ac.clean, c.cfg.AccountID)
	if err := event.RefuseAmbiguousPayload(target.Type, target.Payload); err == nil || err.Error() != cause {
		t.Fatalf("ambiguity check = %v, want %s", err, cause)
	}
	if kind == "fill" || kind == "lifecycle" {
		ambNames(t, ac.clean, target, ac.ids, ac.stated)
	}
	c.inputs = append(c.inputs, target)
	ac.cause, c.diagnostic = cause, cause
	return ac
}

// Insert bytes only, into a frozen copy: never through a map or decoded
// fields (ADR 0027, "How it is read").
func (a ambFault) mutate(t *testing.T, clean event.Envelope, account string) (in event.Envelope, cause string) {
	in = clean
	raw := string(clean.Payload)
	if strings.Count(raw, `"account_id":`) != 1 || !strings.Contains(raw, `"account_id":"`+account+`"`) || account == "other-account" || strings.Contains(raw, `"x":`) {
		t.Fatal("wrong clean object")
	}
	start := "{"
	if a.depth == "top/case_reversed" {
		raw = strings.Replace(raw, `"account_id":`, `"ACCOUNT_ID":`, 1)
	}
	if a.depth == "array" {
		start = `"positions":[{`
		if strings.Count(raw, start) != 1 || !strings.Contains(raw, `"quantity":`) || !strings.Contains(raw, `"instrument_id":`) {
			t.Fatal("missing first position")
		}
	}
	in.Payload = []byte(strings.Replace(raw, start, start+a.member+",", 1))
	in.PayloadHash = event.HashPayload(in.Payload)
	startCheck(t, in.Validate())
	if strings.HasSuffix(a.depth, "/escaped") {
		if bytes.Count(clean.Payload, []byte(`"side":"buy"`)) != 1 || bytes.Contains(in.Payload, []byte(`\\u017f`)) || !bytes.Contains(in.Payload, []byte(`"\u017fide":"sell"`)) {
			t.Fatal("wrong escaped buy")
		}
		for _, b := range in.Payload {
			if b >= 128 {
				t.Fatal("escaped payload has a high byte")
			}
		}
		var before, after event.TargetWeightFillPayload
		startCheck(t, json.Unmarshal(clean.Payload, &before))
		startCheck(t, json.Unmarshal(bytes.Clone(in.Payload), &after))
		startCheck(t, after.ValidateSchema(in.SchemaVersion))
		startCheck(t, after.Validate())
		if !reflect.DeepEqual(before, after) || after.Side != event.OrderSideBuy {
			t.Fatal("ordinary decode changed the buy")
		}
	}
	got, err := event.WalkKeys(in.Payload, event.LivePayloadKeyDepth)
	startCheck(t, err)
	if got == nil || *got != a.finding {
		t.Fatalf("finding %+v, want %+v", got, a.finding)
	}
	what := "a key is stated more than once"
	if a.finding.NonASCII {
		what = "a key outside ASCII, which encoding/json can match to another key"
	} else if a.finding.Quoted {
		what = fmt.Sprintf("key %q is stated more than once", a.finding.Key)
	}
	return in, in.Type + " payload: " + what + ", at " + a.finding.Path
}

// An ambiguous report may name every earlier release, a clean one only
// its own (ADR 0027, "How it is read").
func ambNames(t *testing.T, clean, in event.Envelope, ids []string, stated string) {
	released := func(id string) bool { return slices.Contains(ids, id) }
	single, ok := event.VenueReportNames(clean, released)
	all, named := event.VenueReportNames(in, released)
	if !ok || !named || !released(stated) || !bytes.Contains(in.Payload, []byte(`"client_order_id":"`+stated+`"`)) {
		t.Fatal("lost the stated release")
	}
	for _, id := range ids {
		if single(id) != (id == stated) || !all(id) {
			t.Fatalf("wrong possible naming for %s", id)
		}
	}
}

func (c *ambCase) reason() string {
	in := c.target()
	return fmt.Sprintf("the engine refused %s %s, so its state needs investigation: %s", in.Type, in.ID, c.cause)
}

// The handler's own mark, before replay stamps it (ADR 0030 §3).
func (c *ambCase) mark(t *testing.T) event.Envelope {
	in := c.target()
	p := event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: c.reason()}
	return fsEmission(in, "input-refused:"+in.ID, event.InputRefusedEventType, 1, startJSON(t, p))
}

// ambForward sits between replay and the recorder, so the test sees the
// recorder's own return without applying the target again.
type ambForward struct {
	*journal.Recorder
	out []event.Envelope
	err error
}

func (f *ambForward) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	f.out, f.err = f.Recorder.Apply(ctx, in)
	return f.out, f.err
}

// Record through a fresh real wrapped handler and durable recorder,
// bypassing only wire and inbox admission (ADR 0030 §§1, 3).
func (c *ambCase) record(t *testing.T, enabled bool) *fsRun {
	r := c.newRun(t)
	comp, err := compose(c.opts.configPath, c.opts.build, mustAsOf(t, c.opts.asOf))
	startCheck(t, err)
	handler, err := r.handler(comp, enabled)
	startCheck(t, err)
	approval, err := freshRunApproval(c.isolated(t), comp)
	startCheck(t, err)
	startCheck(t, armApproval(handler, approval))
	file, err := os.CreateTemp(t.TempDir(), "amb-*.log")
	startCheck(t, err)
	t.Cleanup(func() { _ = file.Close() })
	r.sink.SyncWriter = file
	log, err := journal.CreateLog(&r.sink, logHeader(comp))
	startCheck(t, err)
	r.rec = testRecorderConstructor(enabled)(handler, log, durableRecordLimit)
	fwd := &ambForward{Recorder: r.rec}
	engine, err := replay.New(fwd)
	startCheck(t, err)
	target := c.target()
	for _, in := range c.inputs[:len(c.inputs)-1] {
		_, err = engine.Apply(t.Context(), in)
		startCheck(t, err)
	}
	r.before(t, file.Name(), enabled)
	before := r.counts()
	in := target
	in.Payload = bytes.Clone(target.Payload)
	stamped, err := engine.Apply(t.Context(), in)
	want := before
	want.applies, want.writes, want.syncs = want.applies+1, want.writes+1, want.syncs+1
	if r.counts() != want {
		t.Fatalf("target calls %+v, want %+v: one Apply, no build, one Write and one Sync", r.counts(), want)
	}
	result := r.probe.results[len(r.probe.results)-1]
	failed := c.checkCause(t, result.err)
	fsSameFailure(t, err, failed, result.cause)
	fsSameFailure(t, fwd.err, failed, result.cause)
	if !reflect.DeepEqual(fwd.out, result.out) {
		t.Fatal("recorder returned other decisions than the handler")
	}
	m := c.mark(t)
	m.Sequence = uint64(len(r.rec.Entries()) - len(c.inputs))
	m.CausationID, m.CorrelationID = target.ID, target.CorrelationID
	if m.CorrelationID == "" {
		m.CorrelationID = target.ID
	}
	if len(stamped) != 1 {
		t.Fatalf("replay returned %d decisions, want the mark", len(stamped))
	}
	compareStartEnvelope(t, stamped[0], m)
	if next, ok := engine.Next(); !ok || next != target.Sequence+1 {
		t.Fatal("the refusal did not spend its sequence")
	}
	r.raw = readFile(t, file.Name())
	h, err := r.rec.Header(comp.configurationHash, comp.strategyVersion)
	startCheck(t, err)
	var buf bytes.Buffer
	startCheck(t, r.rec.WriteJournal(&buf, h))
	r.journal = buf.Bytes()
	return r
}

// Checks shared by every driver. r.rec is set where the fixture owns the
// recorder (ADR 0030 §3).
func (c *ambCase) check(t *testing.T, r, off *fsRun, enabled bool) {
	p := &r.probe
	if len(p.results) != len(c.inputs) || len(off.probe.results) != len(c.inputs) {
		t.Fatalf("Apply calls = %d, want %d ending at the target", len(p.results), len(c.inputs))
	}
	target := c.target()
	result := p.results[len(c.inputs)-1]
	failed := c.checkCause(t, result.err)
	if failed.Err.Error() != c.cause || result.err.Error() != c.reason() || !errors.Is(result.err, result.cause) {
		t.Fatalf("cause = %v, want exactly %s", failed.Err, c.cause)
	}
	if !bytes.Equal(result.input.Payload, target.Payload) || !reflect.DeepEqual(result.out, []event.Envelope{c.mark(t)}) {
		t.Fatal("Apply saw other bytes, or emitted more than the one mark")
	}
	builds := 0
	for i, in := range c.inputs {
		res, twin := p.results[i], off.probe.results[i]
		compareStartEnvelope(t, res.input, in)
		if !reflect.DeepEqual(res.out, twin.out) || fmt.Sprint(res.err) != fmt.Sprint(twin.err) {
			t.Fatalf("original Apply differs between writer modes at %s", in.ID)
		}
		if i < len(c.inputs)-1 {
			startCheck(t, res.err)
			if enabled && i > 0 {
				if builds >= len(p.builds) || p.builds[builds].Input.ID != in.ID {
					t.Fatalf("missing state build for %s", in.ID)
				}
				builds++
			}
		}
	}
	if len(p.builds) != builds || p.called.Load() != int64(builds) {
		t.Fatalf("state builder called %d times, want %d: none for the target", len(p.builds), builds)
	}
	if r.exit != nil {
		fsSameFailure(t, r.exit, failed, result.cause)
	}
	want := c.expected(t, off.probe.results, enabled)
	if enabled {
		last := want[len(want)-3].Envelope
		if last.ID != fmt.Sprintf("account-state:%d", target.Sequence-1) {
			t.Fatal("no committed account state before the target")
		}
		_, err := event.DecodeAccountState(last.Payload, last.SchemaVersion)
		startCheck(t, err)
	} else {
		for _, e := range want {
			if e.Envelope.Type == event.AccountStateEventType {
				t.Fatal("writer-off recording holds an account state")
			}
		}
	}
	if r.rec != nil {
		c.checkHeld(t, r, want)
	}
	if !bytes.HasPrefix(r.raw, r.prior) {
		t.Fatal("the refusal changed earlier committed bytes")
	}
	s := &r.sink
	if len(s.writes) != 1+len(c.inputs) || !bytes.Equal(bytes.Join(s.writes, nil), r.raw) || !reflect.DeepEqual(s.writes, s.flushed) {
		t.Fatal("writes, completed flushes and final log disagree")
	}
	lv, final := ambRaw(t, logHeader(c.comp), want, r.raw, true, c.a.finding)
	jv, _ := ambRaw(t, logHeader(c.comp), want, r.journal, false, c.a.finding)
	ambReaders(t, r.raw, r.journal, lv, jv)
	c.restartVetoes(t, r.raw, lv, final)
}

// Held entries and lookups. The decider notes a sent sequence; the
// recorder-only path notes none (ADR 0027 §4).
func (c *ambCase) checkHeld(t *testing.T, r *fsRun, want []journal.Entry) {
	rec := r.rec
	if rec.Failed() {
		t.Fatal("recorder failed on an application error")
	}
	compareStartEntries(t, rec.Entries(), want)
	c.checkMark(t, rec.Entries(), c.reason())
	target := c.target()
	got, ok := rec.Committed(target.ID)
	var sent uint64
	if r.exit != nil {
		sent = target.Sequence
	}
	if !ok || got.Refusal != c.reason() || got.Sent != sent || len(got.Decisions) != 1 {
		t.Fatalf("wrong commit for the target: %+v", got)
	}
	compareStartEnvelope(t, got.Input, target)
	compareStartEnvelope(t, got.Decisions[0], want[len(want)-1].Envelope)
	if _, ok := rec.Committed(c.next(t).ID); ok {
		t.Fatal("committed an input after the target")
	}
}

// Over the socket: the admitted report and the observation control each
// flush their mark before the reply, answer once, and end the connection
// and the run by themselves (ADR 0027 §4, ADR 0030 §3).
func (c *ambCase) exerciseSocket(t *testing.T) {
	if !bytes.Contains(wireBytes(t, c.target()), c.target().Payload) || !bytes.Contains(wireBytes(t, c.target()), []byte(c.a.member)) {
		t.Fatal("the wire bytes lost the inserted spelling")
	}
	off := c.socket(t, false)
	c.checkSocket(t, off, off, false)
	on := c.socket(t, true)
	c.checkSocket(t, on, off, true)
	if !bytes.Equal(on.frame, off.frame) {
		t.Fatal("writer changed the refusal frame")
	}
}

func (c *ambCase) checkSocket(t *testing.T, r, off *fsRun, enabled bool) {
	want := transport.Response{Error: &transport.ProtocolError{Code: transport.CodeDeciderFailed, Message: c.reason(), CausationID: c.target().ID}}
	if !bytes.Equal(r.frame, append(startJSON(t, want), '\n')) {
		t.Fatalf("unexpected refusal frame %s", r.frame)
	}
	if r.exit == nil {
		t.Fatal("the run did not stop on the refusal")
	}
	c.check(t, r, off, enabled)
}

// The still-open guard returns the latched stop for every request, the
// earlier release-producing one included, before the guard closes (ADR 0027
// §§4, 6; ADR 0030 §3).
func (c *ambCase) exerciseGuard(t *testing.T) {
	var off *fsRun
	for _, mode := range []string{"off", "on"} {
		t.Run(mode, func(t *testing.T) {
			enabled := mode == "on"
			// An unstopped twin first: the earlier request retrieves its release.
			twin := c.newRun(t)
			synctest.Test(t, func(t *testing.T) { c.driveGuard(t, twin, enabled, false) })
			r := c.newRun(t)
			synctest.Test(t, func(t *testing.T) { c.driveGuard(t, r, enabled, true) })
			if off == nil {
				off = r
			}
			c.check(t, r, off, enabled)
		})
	}
}

func (c *ambCase) driveGuard(t *testing.T, r *fsRun, enabled, refuse bool) {
	comp, err := compose(c.opts.configPath, c.opts.build, mustAsOf(t, c.opts.asOf))
	startCheck(t, err)
	handler, err := r.handler(comp, enabled)
	startCheck(t, err)
	approval, err := freshRunApproval(c.isolated(t), comp)
	startCheck(t, err)
	startCheck(t, armApproval(handler, approval))
	file, err := os.CreateTemp(t.TempDir(), "guard-*.log")
	startCheck(t, err)
	t.Cleanup(func() { _ = file.Close() })
	r.sink.SyncWriter = file
	log, err := journal.CreateLog(&r.sink, logHeader(comp))
	startCheck(t, err)
	rec := testRecorderConstructor(enabled)(handler, log, durableRecordLimit)
	r.rec = rec
	engine, err := replay.New(rec)
	startCheck(t, err)
	stopped := make(chan error, 2)
	g := &wireGuard{identity: servingIdentity(comp), stopGrace: time.Hour, stop: func(err error) { stopped <- err }}
	decide := newDecider(g, engine, rec, comp.strategyVersion, comp.configurationHash, nil)
	target := c.target()
	var session event.Envelope
	var saved event.Envelope
	for i, in := range c.inputs[:len(c.inputs)-1] {
		if i < c.startup() {
			_, err = engine.Apply(t.Context(), in)
			startCheck(t, err)
			continue
		}
		reply, err := decide(t.Context(), in)
		startCheck(t, err)
		if reply.Sequence != in.Sequence || g.failure() != nil {
			t.Fatalf("failed successful input %s", in.ID)
		}
		if in.ID == c.releases[0].CausationID {
			session, saved = in, reply
		}
	}
	if session.Type != event.SessionClosedEventType {
		t.Fatal("no session close caused the release")
	}
	committed, ok := rec.Committed(session.ID)
	if !ok || committed.Sent != session.Sequence {
		t.Fatal("the release request was not committed and sent")
	}
	release := c.savedRelease(t, saved, committed, rec.Entries(), enabled)
	if !refuse {
		// Asked again, the earlier request returns the same release and
		// records nothing.
		counts, next := r.counts(), c.last().Sequence
		reply, err := decide(t.Context(), session)
		startCheck(t, err)
		if !reflect.DeepEqual(reply, saved) || counts != r.counts() {
			t.Fatal("the earlier request did not return its saved release")
		}
		if n, _ := engine.Next(); n != next {
			t.Fatal("the repeat advanced the cursor")
		}
		g.close()
		return
	}
	r.before(t, file.Name(), enabled)
	reply, err := decide(t.Context(), target)
	fsFlushed(t, "decider return", r.counts(), target.Sequence)
	result := r.probe.results[len(c.inputs)-1]
	failed := c.checkCause(t, result.err)
	if !reflect.DeepEqual(reply, event.Envelope{}) || err == nil || err.Error() != c.reason() || !errors.Is(err, result.err) {
		t.Fatalf("first answer lost the committed error or delivered decisions: %v, %v", reply.ID, err)
	}
	r.exit = g.failure()
	fsSameFailure(t, r.exit, failed, result.cause)
	if len(stopped) != 0 {
		t.Fatal("stop callback before the reply")
	}
	g.afterReply(nil)
	select {
	case cause := <-stopped:
		if !errors.Is(cause, r.exit) {
			t.Fatal("stop callback lost the guard cause")
		}
	default:
		t.Fatal("no stop after the reply")
	}
	if next, ok := engine.Next(); !ok || next != target.Sequence+1 || rec.Failed() {
		t.Fatal("wrong cursor or failed recorder after the refusal")
	}
	snapshot := func() []journal.Committed {
		var commits []journal.Committed
		for _, e := range c.inputs {
			got, ok := rec.Committed(e.ID)
			if !ok {
				t.Fatalf("missing commit for %s", e.ID)
			}
			commits = append(commits, got)
		}
		return commits
	}
	render := func() []byte {
		h, err := rec.Header(comp.configurationHash, comp.strategyVersion)
		startCheck(t, err)
		var buf bytes.Buffer
		startCheck(t, rec.WriteJournal(&buf, h))
		return buf.Bytes()
	}
	prior, held, counts, raw, rendered, cause := snapshot(), rec.Entries(), r.counts(), readFile(t, file.Name()), render(), r.exit
	if prior[len(prior)-1].Sent != target.Sequence || prior[len(prior)-1].Refusal != c.reason() {
		t.Fatal("the target commit lacks its sent sequence or refusal")
	}
	next := c.next(t)
	for _, probe := range []event.Envelope{session, target, next} {
		reply, err := decide(t.Context(), probe)
		if !reflect.DeepEqual(reply, event.Envelope{}) || !errors.Is(err, cause) || !errors.Is(cause, err) {
			t.Errorf("probe %s did not return the latched stop: %v, %v", probe.ID, reply.ID, err)
		}
		fsSameFailure(t, err, failed, result.cause)
		if n, _ := engine.Next(); n != target.Sequence+1 || counts != r.counts() || !errors.Is(g.failure(), cause) {
			t.Fatalf("probe %s advanced the cursor, calls or cause", probe.ID)
		}
		if _, ok := rec.Committed(next.ID); ok {
			t.Fatal("committed the next input after the stop")
		}
		if rec.Failed() || !reflect.DeepEqual(prior, snapshot()) || !bytes.Equal(raw, readFile(t, file.Name())) || !bytes.Equal(rendered, render()) {
			t.Fatal("a probe changed commits or durable evidence")
		}
		compareStartEntries(t, rec.Entries(), held)
	}
	g.close()
	if !errors.Is(g.runFailure(), cause) {
		t.Fatal("the closed guard lost the stop")
	}
	if !slices.ContainsFunc(prior[session.Sequence-1].Decisions, func(d event.Envelope) bool { return reflect.DeepEqual(d, release) }) {
		t.Fatal("the release is no longer committed")
	}
	r.raw, r.journal = raw, rendered
}

// The saved reply bundles the committed release, a paper send (ADR 0027 §4).
func (c *ambCase) savedRelease(t *testing.T, reply event.Envelope, committed journal.Committed, entries []journal.Entry, enabled bool) event.Envelope {
	var bundle decisionsPayload
	startCheck(t, event.DecodeStrict(reply.Payload, &bundle))
	var release event.Envelope
	for _, d := range committed.Decisions {
		if d.Type == event.OrderReleasedEventType {
			release = d
		}
	}
	if release.ID == "" || release.CausationID != committed.Input.ID {
		t.Fatal("no committed release for the session close")
	}
	o := fsOrder(t, release, c.cfg.AccountID)
	if o.ClientOrderID != c.stated {
		t.Fatalf("release %s, want %s", o.ClientOrderID, c.stated)
	}
	// With the writer on, the reply leaves out the trailing account state
	// and numbers each decision as the writer-off run did (ADR 0030 §1).
	// The test supplies the mode and counts earlier account states in the
	// recorder's entries before this group's input, independently of the
	// values used to build the reply.
	if committed.WritesAccountState != enabled {
		t.Fatal("the committed group misstates the writer mode")
	}
	want, sent := len(committed.Decisions), release
	if enabled {
		if last := committed.Decisions[len(committed.Decisions)-1]; last.Type != event.AccountStateEventType {
			t.Fatal("the writer-on group does not end with its account state")
		}
		var before uint64
		foundInput := false
		for _, e := range entries {
			if e.Kind == journal.KindInput && e.Envelope.ID == committed.Input.ID {
				foundInput = true
				break
			}
			if e.Kind == journal.KindDecision && e.Envelope.Type == event.AccountStateEventType {
				before++
			}
		}
		if !foundInput {
			t.Fatal("recorder entries do not contain the release group's input")
		}
		if before == 0 {
			t.Fatal("testing release renumbering requires at least one account state before the group's input")
		}
		want--
		sent.Sequence -= before
	}
	i := slices.IndexFunc(bundle.Decisions, func(d event.Envelope) bool { return d.ID == release.ID })
	if i < 0 || len(bundle.Decisions) != want {
		t.Fatal("the saved reply lacks the release")
	}
	compareStartEnvelope(t, bundle.Decisions[i], sent)
	return release
}
