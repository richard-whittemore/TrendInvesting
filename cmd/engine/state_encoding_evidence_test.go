package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// Number full decisions independently of the unshifted replies. The
// stopping input ends in its mark alone (ADR 0030 §§1, 3).
func (x *encodingCase) entries(t *testing.T, on bool) []journal.Entry {
	var want []journal.Entry
	var seq uint64
	for i := 0; i < len(x.prefix); {
		in := x.prefix[i].Envelope
		want = append(want, x.prefix[i])
		i++
		var ds []event.Envelope
		for i < len(x.prefix) && x.prefix[i].Kind == journal.KindDecision {
			ds = append(ds, x.prefix[i].Envelope)
			i++
		}
		if on && in.Sequence > 1 {
			state, err := x.state(in, false)
			startCheck(t, err)
			ds = append(ds, fsEmission(in, fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, 1, startJSON(t, state)))
		}
		for _, d := range stampOriginal(t, in, ds, &seq) {
			want = append(want, journal.Entry{Kind: journal.KindDecision, Envelope: d})
		}
	}
	if x.depth == 10000 {
		return want
	}
	mark := stampOriginal(t, x.target(), []event.Envelope{x.mark(t)}, &seq)[0]
	return append(want, journal.Entry{Kind: journal.KindInput, Envelope: x.target()}, journal.Entry{Kind: journal.KindDecision, Envelope: mark})
}

func (r *encodingRun) checkPrefix(t *testing.T, x *encodingCase) {
	r.before(t, r.path, r.on)
	if r.sinkAttempts.attempts.Load() != r.counts().syncs {
		t.Fatal("prefix Sync incomplete")
	}
	got := readStart(t, r.prior, false, false)
	prefix := r.want
	if x.depth != 10000 {
		prefix = prefix[:len(prefix)-2]
	}
	compareStartEntries(t, got.Entries, prefix)
	_, hash := ambRaw(t, logHeader(x.comp), got.Entries, r.prior, true, event.KeyFinding{})
	if hash != got.FinalRecordHash {
		t.Fatal("prefix hash differs")
	}
	for _, e := range got.Entries {
		d := e.Envelope
		if d.Type != event.AccountStateEventType {
			continue
		}
		s, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		startCheck(t, err)
		if !r.on || s.AccountID != x.cfg.AccountID || s.StrategyID != "momentum" || s.Strategy.Momentum == nil {
			t.Fatal("unexpected account state")
		}
		if s.InputSequence == 2 {
			approval := x.inputs[1].ID
			if s.Start == nil || s.Start.ConfigurationInputID != x.inputs[0].ID || s.Start.ApprovalDisposition != "accepted" ||
				s.Start.AcceptedApprovalID == nil || *s.Start.AcceptedApprovalID != approval || s.PreviousStateID != nil ||
				len(s.Standing) != 1 || s.Standing[0].AcceptedApprovalID == nil || *s.Standing[0].AcceptedApprovalID != approval ||
				len(s.Book) != 3 || len(s.CashAccount) != 1 {
				t.Fatal("wrong approval state")
			}
		} else if s.Start != nil || s.PreviousStateID == nil || *s.PreviousStateID != fmt.Sprintf("account-state:%d", s.InputSequence-1) {
			t.Fatal("wrong predecessor")
		}
	}
}

func (r *encodingRun) checkTarget(t *testing.T, x *encodingCase) *event.ProcessingFailedError {
	in := x.target()
	n := int64(in.Sequence)
	builds := int64(0)
	if r.on {
		builds = n - 2
	}
	flushes := n
	if x.committed {
		flushes++
	}
	if r.counts() != (fsCounts{n, builds, flushes, flushes}) || r.sinkAttempts.attempts.Load() != flushes || len(r.probe.results) != int(n) || len(r.probe.builds) != int(builds) {
		t.Fatalf("wrong Apply/build/Write/Sync counts: %+v", r.counts())
	}
	for i, result := range r.probe.results {
		compareStartEnvelope(t, result.input, x.inputs[i])
		if i < len(x.inputs)-1 {
			startCheck(t, result.err)
		}
	}
	for i, b := range r.probe.builds {
		compareStartEnvelope(t, b.Input, x.inputs[i+1])
	}
	result := r.probe.results[n-1]
	failed := x.checkCause(t, result.err)
	if failed.Err.Error() != x.cause || !sameErrorValue(result.cause, failed.Err) || !reflect.DeepEqual(result.out, []event.Envelope{x.mark(t)}) {
		t.Fatal("wrong inner cause or mark")
	}
	r.raw = readFile(t, r.path)
	if x.committed {
		if !bytes.HasPrefix(r.raw, r.prior) || !bytes.Equal(bytes.Join(r.sink.writes, nil), r.raw) || !reflect.DeepEqual(r.sink.writes, r.sink.flushed) || !bytes.Equal(r.sink.writes[n], r.raw[len(r.prior):]) {
			t.Fatal("incomplete mark write or flush")
		}
		return failed
	}
	if !bytes.Equal(r.raw, r.prior) {
		t.Fatal("failed append changed log bytes")
	}
	r.checkWrites(t, readStart(t, r.raw, false, false), int(n)-1)
	return failed
}

func (x *encodingCase) recording(t *testing.T, err error, failed *event.ProcessingFailedError) *journal.DurabilityError {
	t.Helper()
	var d *journal.DurabilityError
	var got *event.ProcessingFailedError
	if !errors.As(err, &d) || d.Input != x.target().ID || !errors.As(err, &got) || got != failed ||
		!errors.Is(err, failed.Err) || !errors.Is(err, failed) || !errors.Is(err, d.Err) ||
		errors.As(err, new(*journal.LogFailedError)) || errors.As(err, new(*journal.RecordLimitError)) || errors.As(err, new(*journal.EmissionLimitError)) {
		t.Fatal("lost original stopping refusal or durability cause")
	}
	if x.depth == 0 {
		if !strings.HasPrefix(d.Err.Error(), "journal: entry 2 of a durable log group encodes to") || !strings.Contains(d.Err.Error(), "recovery reads at most 8388608") {
			t.Fatal("wrong log overflow")
		}
	} else if !strings.HasPrefix(d.Err.Error(), "journal: encode line:") || !strings.Contains(d.Err.Error(), "exceeded max depth") {
		t.Fatalf("wrong encoding error: %.250s", d.Err)
	}
	return d
}

func (x *encodingCase) checkJournal(t *testing.T, r *encodingRun) {
	h := logHeader(x.comp)
	if x.committed {
		lv, final := ambRaw(t, h, r.want, r.raw, true, x.a.finding)
		jv, _ := ambRaw(t, h, r.want, r.journal, false, x.a.finding)
		ambReaders(t, r.raw, r.journal, lv, jv)
		_, records, err := journal.Read(bytes.NewReader(r.journal))
		ambVeto(t, err, jv)
		if records != nil {
			t.Fatal("journal reader returned records on veto")
		}
		if r.rec == nil {
			x.restartVetoes(t, r.raw, lv, final)
		}
		return
	}
	ambRaw(t, h, r.want, r.journal, false, event.KeyFinding{})
	checkStartJournal(t, r.journal, journal.Recovery{Header: h, Entries: r.want})
	x.checkMark(t, r.want, x.reason())
}

// Every lookup includes the original sent sequence and the number of
// earlier states, even after the recorder stops (ADR 0027 §4, ADR 0030 §1).
func (r *encodingRun) lookups(t *testing.T, entries []journal.Entry, guard bool) {
	var states uint64
	for i := 0; i < len(entries); {
		in := entries[i].Envelope
		i++
		want := journal.Committed{Input: in, WritesAccountState: r.on, AccountStatesBefore: states}
		if guard && in.Sequence > 2 {
			want.Sent = in.Sequence
		}
		for i < len(entries) && entries[i].Kind == journal.KindDecision {
			d := entries[i].Envelope
			want.Decisions = append(want.Decisions, d)
			if d.Type == event.AccountStateEventType {
				states++
			}
			i++
		}
		if got, ok := r.rec.Committed(in.ID); !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("changed committed lookup at sequence %d", in.Sequence)
		}
	}
}

func (r *encodingRun) render(t *testing.T, x *encodingCase) []byte {
	h, err := r.rec.Header(x.comp.configurationHash, x.comp.strategyVersion)
	startCheck(t, err)
	var b bytes.Buffer
	err = r.rec.WriteJournal(&b, h)
	if x.journalFails() {
		if x.depth == 0 {
			if err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("journal: record %d encodes to", len(r.want))) || !strings.Contains(err.Error(), "Read scans at most 8388608") {
				t.Fatal("wrong journal mark overflow")
			}
		} else if err == nil || !strings.HasPrefix(err.Error(), "journal: encode line:") || !strings.Contains(err.Error(), "exceeded max depth") {
			t.Fatal("missing independent journal depth failure")
		}
		if r.journalError == "" {
			t.Logf("journal encoding failure: %v", err)
			r.journalError = err.Error()
		}
		if r.journalError != err.Error() {
			t.Fatal("journal cause changed")
		}
	} else {
		startCheck(t, err)
	}
	return b.Bytes()
}

type encodingEvidence struct {
	journal      []byte
	message      string
	journalError string
	invalid      []byte
	release      []byte
}

type encodingPath int

const (
	throughReplay encodingPath = iota
	healthyGuard
	stoppingGuard
)

// Replay exposes the returned decisions. The guard separately exposes
// the actual reply and the stop that takes precedence over lookup (ADR 0030 §1).
func (x *encodingCase) direct(t *testing.T, on bool, path encodingPath) encodingEvidence {
	guard := path != throughReplay
	r := x.openLimits(t, on)
	comp, err := compose(x.opts.configPath, x.opts.build, mustAsOf(t, x.opts.asOf))
	startCheck(t, err)
	handler, err := r.handler(comp, on)
	startCheck(t, err)
	approval, err := freshRunApproval(x.isolated(t), comp)
	startCheck(t, err)
	startCheck(t, armApproval(handler, approval))
	file, err := os.CreateTemp(t.TempDir(), "direct-*.log")
	startCheck(t, err)
	t.Cleanup(func() { _ = file.Close() })
	r.path = file.Name()
	r.sink.SyncWriter = file
	r.sinkAttempts.SyncWriter = &r.sink
	log, err := journal.CreateLog(&r.sinkAttempts, logHeader(comp))
	startCheck(t, err)
	r.rec = testRecorderConstructor(on)(handler, log, durableRecordLimit)
	fwd := &ambForward{Recorder: r.rec}
	engine, err := replay.New(fwd)
	startCheck(t, err)
	stopped := make(chan error, 2)
	g := &wireGuard{identity: servingIdentity(comp), stopGrace: time.Hour, stop: func(err error) { stopped <- err }}
	decide := newDecider(g, engine, r.rec, comp.strategyVersion, comp.configurationHash, nil)
	driver := encodingDriver{encodingRun: r, engine: engine, g: g, decide: decide, stopped: stopped, fwd: fwd, guard: guard}
	session, release := driver.prefix(t, x, path)
	if path == healthyGuard {
		return encodingEvidence{release: release}
	}
	in := x.target()
	var reply event.Envelope
	var emitted []event.Envelope
	if guard {
		reply, err = decide(t.Context(), in)
	} else {
		emitted, err = engine.Apply(t.Context(), in)
	}
	failed := r.checkTarget(t, x)

	if x.committed {
		return driver.committedRefusal(t, x, failed, reply, emitted, err)
	}
	evidence := driver.failedAppend(t, x, failed, reply, emitted, err, session)
	evidence.release = release
	return evidence
}

type encodingDriver struct {
	*encodingRun
	engine  *replay.Engine
	g       *wireGuard
	decide  transport.Decider
	stopped chan error
	fwd     *ambForward
	guard   bool
}

// Save the exact release-producing close, so a stopped guard has a
// deliverable reply to withhold (ADR 0027 §4, ADR 0030 §1).
func (v encodingDriver) prefix(t *testing.T, x *encodingCase, path encodingPath) (reply event.Envelope, raw []byte) {
	r, guard, engine, decide, g := v.encodingRun, v.guard, v.engine, v.decide, v.g
	var session, saved event.Envelope
	for i, in := range x.inputs[:len(x.inputs)-1] {
		if !guard || i < x.startup() {
			_, err := engine.Apply(t.Context(), in)
			startCheck(t, err)
			continue
		}
		reply, err := decide(t.Context(), in)
		startCheck(t, err)
		fsFlushed(t, "guard", r.counts(), in.Sequence)
		if !bytes.Equal(append(startJSON(t, transport.Response{Envelope: &reply}), '\n'), x.frames[in.ID]) {
			t.Fatal("different successful prefix reply")
		}
		if x.stated != "" && i == len(x.inputs)-2 {
			copies := fsCopy([]event.Envelope{in, reply})
			session, saved = copies[0], copies[1]
		}
	}
	r.checkPrefix(t, x)
	prefix := r.want[:len(r.want)-2]
	r.lookups(t, prefix, guard)
	in := x.target()
	var release []byte
	if guard && x.stated != "" {
		committed, ok := r.rec.Committed(session.ID)
		if !ok || committed.Sent != session.Sequence || committed.Refusal != "" || g.failure() != nil || session.Type != event.SessionClosedEventType {
			t.Fatal("release not deliverable")
		}
		var bundle struct {
			Decisions []event.Envelope `json:"decisions"`
		}
		startCheck(t, event.DecodeStrict(saved.Payload, &bundle))
		for _, ds := range [][]event.Envelope{committed.Decisions, bundle.Decisions} {
			matches := 0
			for _, d := range ds {
				if d.Type == event.OrderReleasedEventType && d.CausationID == session.ID && fsOrder(t, d, x.cfg.AccountID).ClientOrderID == x.stated {
					matches++
				}
			}
			if matches != 1 {
				t.Fatal("stated order absent from close")
			}
		}
		release = wireBytes(t, saved)
		if path == healthyGuard {
			again, err := decide(t.Context(), session)
			startCheck(t, err)
			if n, ok := engine.Next(); !ok || n != in.Sequence || !reflect.DeepEqual(again, saved) || g.failure() != nil || !bytes.Equal(readFile(t, r.path), r.prior) {
				t.Fatal("healthy redelivery changed reply or run")
			}
			r.checkPrefix(t, x)
			r.lookups(t, prefix, true)
			compareStartEntries(t, r.rec.Entries(), prefix)
			r.raw = r.prior
			r.checkWrites(t, readStart(t, r.raw, false, false), int(in.Sequence-1))
			g.close()
			return session, release
		}
	}

	return session, release
}

func (v encodingDriver) committedRefusal(t *testing.T, x *encodingCase, failed *event.ProcessingFailedError, reply event.Envelope, emitted []event.Envelope, err error) encodingEvidence {
	r, guard, engine, decide, g := v.encodingRun, v.guard, v.engine, v.decide, v.g
	fwd, stopped := v.fwd, v.stopped
	in, next := x.target(), x.next(t)
	prefix := r.want[:len(r.want)-2]
	r.exit = g.failure()
	fsSameFailure(t, err, failed, failed.Err)
	fsSameFailure(t, fwd.err, failed, failed.Err)
	if !errors.Is(err, fwd.err) || !reflect.DeepEqual(fwd.out, []event.Envelope{x.mark(t)}) {
		t.Fatal("lost original recorder emission")
	}
	r.journal = r.render(t, x)
	x.checkJournal(t, r)
	x.sizes(t, r, x.reason(), "")
	check := func() {
		x.checkHeld(t, r.fsRun, r.want)
		r.lookups(t, prefix, guard)
		got, _ := r.rec.Committed(in.ID)
		if n, ok := engine.Next(); !ok || n != 4 || got.WritesAccountState != r.on || got.AccountStatesBefore != uint64(len(prefix)-3) || !bytes.Equal(r.render(t, x), r.journal) {
			t.Fatal("changed committed state history")
		}
		_ = r.checkTarget(t, x)
	}
	check()
	if guard {
		fsSameFailure(t, r.exit, failed, failed.Err)
		if !reflect.DeepEqual(reply, event.Envelope{}) || err.Error() != x.reason() || !strings.Contains(r.exit.Error(), "the run stops for a person to investigate") || len(stopped) != 0 {
			t.Fatal("wrong committed refusal")
		}
		g.afterReply(nil)
		if len(stopped) != 1 || !sameErrorValue(<-stopped, r.exit) {
			t.Fatal("wrong stop after refusal")
		}
		for _, probe := range []event.Envelope{in, next} {
			answer, again := decide(t.Context(), probe)
			if !reflect.DeepEqual(answer, event.Envelope{}) || !sameErrorValue(again, r.exit) {
				t.Fatal("guard did not retain investigation stop")
			}
			check()
		}
		g.close()
		if !sameErrorValue(g.runFailure(), r.exit) {
			t.Fatal("close lost investigation stop")
		}
	} else if !reflect.DeepEqual(emitted, []event.Envelope{r.want[len(r.want)-1].Envelope}) {
		t.Fatal("replay lost stamped mark")
	}
	return encodingEvidence{journal: r.journal, message: x.reason()}

}

func (v encodingDriver) failedAppend(t *testing.T, x *encodingCase, failed *event.ProcessingFailedError, reply event.Envelope, emitted []event.Envelope, err error, session event.Envelope) encodingEvidence {
	r, guard, engine, decide, g := v.encodingRun, v.guard, v.engine, v.decide, v.g
	fwd, stopped := v.fwd, v.stopped
	in, next := x.target(), x.next(t)
	prefix := r.want[:len(r.want)-2]
	d := x.recording(t, err, failed)
	if !errors.Is(err, fwd.err) || x.recording(t, fwd.err, failed) != d || fwd.out != nil || emitted != nil {
		t.Fatal("recorder or replay leaked decisions or replaced the failure")
	}
	joined, ok := fwd.err.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) != 2 || !sameErrorValue(joined.Unwrap()[0], failed) || !sameErrorValue(joined.Unwrap()[1], d) {
		t.Fatal("wrong recorder error branches")
	}
	message := "engine: recording failed, so the run stops; recover the log to see where it ends: " + x.reason() + "; " + d.Error()
	t.Logf("writer=%t log rejected group at %d: %s", r.on, in.Sequence, d.Err)
	if guard {
		var recording *recordingFailed
		if !errors.As(err, &recording) || !errors.Is(recording, err) || !reflect.DeepEqual(reply, event.Envelope{}) || !sameErrorValue(err, g.failure()) || err.Error() != message || len(stopped) != 0 {
			t.Fatal("wrong guard stop or nonempty reply")
		}
		g.afterReply(nil)
		if len(stopped) != 1 || !sameErrorValue(<-stopped, err) {
			t.Fatal("wrong stop callback")
		}
	}
	r.journal = r.render(t, x)
	if x.depth == 0 {
		x.sizes(t, r, message, d.Err.Error())
	}
	if r.journalError == "" {
		x.checkJournal(t, r)
	} else {
		x.checkMark(t, r.rec.Entries(), x.reason())
	}
	check := func() {
		t.Helper()
		if n, ok := engine.Next(); !ok || n != in.Sequence+1 || !r.rec.Failed() {
			t.Fatal("wrong cursor or failed flag")
		}
		compareStartEntries(t, r.rec.Entries(), r.want)
		r.lookups(t, prefix, guard)
		for _, id := range []string{in.ID, next.ID} {
			if got, ok := r.rec.Committed(id); ok || !reflect.DeepEqual(got, journal.Committed{}) {
				t.Fatal("unexpected credit after failed append")
			}
		}
		if !bytes.Equal(r.render(t, x), r.journal) {
			t.Fatal("held journal changed")
		}
		_ = r.checkTarget(t, x)
	}
	check()
	probes := []event.Envelope{in, next}
	if session.ID != "" {
		probes = append([]event.Envelope{session}, probes...)
	}
	for _, probe := range probes {
		if guard {
			answer, again := decide(t.Context(), probe)
			if !reflect.DeepEqual(answer, event.Envelope{}) || !sameErrorValue(again, err) || !errors.Is(err, again) || !errors.Is(again, err) || !sameErrorValue(x.recording(t, again, failed), d) {
				t.Fatal("stopped guard returned a reply or changed the cause")
			}
		} else {
			out, again := r.rec.Apply(t.Context(), probe)
			var wrap *journal.DurabilityError
			if !errors.As(again, &wrap) || !errors.Is(wrap, again) || wrap == d || wrap.Input != probe.ID || !sameErrorValue(wrap.Err, fwd.err) || out != nil {
				t.Fatal("failed recorder did not preserve original stop")
			}
		}
		check()
	}
	g.close()
	if guard && !sameErrorValue(g.runFailure(), err) {
		t.Fatal("close changed the stop")
	}
	return encodingEvidence{journal: r.journal, message: message, journalError: r.journalError}

}

// Both encoders can report identical text. Inspect the two branches
// separately (restart manual, "What the engine cannot tell").
func (x *encodingCase) checkJoined(t *testing.T, exit error, path, cause string) {
	joined, ok := exit.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) != 2 {
		t.Fatal("need both stop and journal failure")
	}
	parts := joined.Unwrap()
	var first *recordingFailed
	var durable *journal.DurabilityError
	if !errors.As(parts[0], &first) || !errors.As(first, &durable) || errors.Is(parts[1], durable.Err) || errors.As(parts[1], new(*recordingFailed)) || strings.Contains(parts[0].Error(), "the journal was not written") {
		t.Fatal("wrong shutdown error order")
	}
	text := parts[1].Error()
	for _, s := range []string{"the journal was not written; the durable log " + path + " holds the decisions committed before the failure", "Follow the stop sentence", "never resume this run"} {
		if !strings.Contains(text, s) {
			t.Fatalf("missing %q", s)
		}
	}
	if inner := errors.Unwrap(parts[1]); inner == nil || inner.Error() != cause {
		t.Fatal("wrong independent journal cause")
	}
}

// Only the shallow request can consume the sequence. Verify the journal
// before the separate no-LF stop marker (ADR 0027, "Resume, abandoned attempts and approvals").
func (r *encodingRun) cleanFrameStop(t *testing.T, x *encodingCase, later event.Envelope, o options) {
	want := append(append([]journal.Entry(nil), r.want...), journal.Entry{Kind: journal.KindInput, Envelope: later})
	builds := int64(0)
	if r.on {
		builds = 2
		state, err := x.state(later, false)
		startCheck(t, err)
		ds := []event.Envelope{fsEmission(later, "account-state:3", event.AccountStateEventType, 1, startJSON(t, state))}
		seq := uint64(2)
		want = append(want, journal.Entry{Kind: journal.KindDecision, Envelope: stampOriginal(t, later, ds, &seq)[0]})
	}
	if r.counts() != (fsCounts{3, builds, 5, 5}) || r.sinkAttempts.attempts.Load() != 5 || len(r.probe.results) != 3 {
		t.Fatal("wrong requested-stop counts")
	}
	result := r.probe.results[2]
	compareStartEnvelope(t, result.input, later)
	startCheck(t, result.err)
	if len(result.out) != 0 {
		t.Fatal("unexpected decision on good reading")
	}
	written := readFile(t, o.outPath)
	h := logHeader(x.comp)
	checkStartJournal(t, written, journal.Recovery{Header: h, Entries: want})
	ambRaw(t, h, want, written, false, event.KeyFinding{})
	r.raw = readFile(t, o.logPath)
	got := readStart(t, r.raw, true, false)
	compareStartEntries(t, got.Entries, want)
	if !bytes.HasPrefix(r.raw, r.prior) || len(journal.Refusals(got.Entries)) != 0 {
		t.Fatal("changed prefix or unexpected mark")
	}
	r.checkWrites(t, got, 3)
}

// Measure the actual candidate lines. Only the payload's embedded IDs
// were escaped before either outer encoder runs (ADR 0030 §1, ADR 0027 §2).
// The exact 8 MiB and one-byte-over cases live in internal/journal's
// durable_line_bound_test.go (excluding LF) and journal_line_bound_test.go
// (including LF). TestRefusalReplyAtFrameLimit in transport covers the reply.
func (x *encodingCase) sizes(t *testing.T, r *encodingRun, message, logError string) {
	h := logHeader(x.comp)
	jh, err := (journal.Recovery{Header: h, Entries: r.want}).JournalHeader()
	startCheck(t, err)
	for _, log := range []bool{true, false} {
		var header any = jh
		if log {
			header = h
		}
		var fields map[string]any
		startCheck(t, json.Unmarshal(startJSON(t, header), &fields))
		hash := sha256.Sum256(event.CanonicalBytes(fields))
		var sizes []int
		for i, e := range r.want {
			hash = sha256.Sum256(append(append(hash[:], e.Kind...), event.CanonicalEnvelopeBytes(e.Envelope)...))
			if i < len(r.want)-2 {
				continue
			}
			rec := journal.Record{Sequence: uint64(i + 1), Kind: e.Kind, Envelope: e.Envelope, RecordHash: fmt.Sprintf("sha256:%x", hash)}
			var v any = rec
			if log {
				v = struct {
					Record journal.Record `json:"record"`
				}{rec}
			}
			var raw bytes.Buffer
			enc := json.NewEncoder(&raw)
			enc.SetEscapeHTML(false)
			startCheck(t, enc.Encode(v))
			n := raw.Len()
			if log {
				n--
			}
			if i == len(r.want)-1 {
				id := []byte(x.target().ID)
				embedded, literal := id, 5
				if !x.committed {
					literal = 3
					embedded = bytes.ReplaceAll(id, []byte("<"), []byte(`\u003c`))
				}
				if bytes.Count(e.Envelope.Payload, embedded) != 2 || bytes.Count(raw.Bytes(), id) != literal {
					t.Fatal("wrong literal or escaped ID copies")
				}
			}
			sizes = append(sizes, n)
		}
		t.Logf("writer=%t log=%t input/mark bytes at bound %v", r.on, log, sizes)
		if len(sizes) != 2 {
			t.Fatal("expected two recorded lines")
		}
		if !x.committed {
			if log {
				if !strings.Contains(logError, fmt.Sprintf("a %d-byte line", sizes[1])) {
					t.Fatal("log size mismatch")
				}
			} else if !strings.Contains(r.journalError, fmt.Sprintf("a %d-byte line", sizes[1])) {
				t.Fatal("journal size mismatch")
			}
		}
		if sizes[0] > 8<<20 || (sizes[1] <= 8<<20) != x.committed {
			t.Fatal("wrong side of recording bound")
		}
	}
	candidate := expectedFrame(t, x.target(), x.target().Sequence, nil, message)
	t.Logf("candidate response %d bytes including LF", len(candidate))
	if len(candidate) <= 1<<20 {
		t.Fatal("reply fits")
	}
}

// sameErrorValue compares errors with comparable dynamic types. For pointer
// errors this checks identity. ADR 0030 §§1, 3 require the stop. Returning
// the stored error itself is how wireGuard.answer uses wireGuard.failure.
func sameErrorValue(a, b error) bool {
	return any(a) == any(b)
}
