package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

func (c conclusionCase) exercise(t *testing.T) {
	p := c.plan(t)
	for _, path := range []string{"recorder", "engine", "resume", "guard"} {
		t.Run(path, func(t *testing.T) {
			if path == "resume" {
				p.resume(t, false)
				if c.markBuild() {
					p.resume(t, true)
				}
				return
			}
			p.drive(t, path, false)
			p.drive(t, path, true)
		})
	}
	t.Run("socket", func(t *testing.T) {
		t.Run("intact", func(t *testing.T) { p.serve(t, false) })
		t.Run("fault", func(t *testing.T) { p.serve(t, true) })
	})
}

// A wrapped defect must be present on its own branch, even when the
// application and replay also supply causes (ADR 0030 §§1, 3).
func conclusionCause(err error, location, leaf string) bool {
	if err == nil {
		return false
	}
	if inner := errors.Unwrap(err); inner != nil {
		if strings.HasPrefix(err.Error(), location) {
			location = ""
		}
		return conclusionCause(inner, location, leaf)
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if conclusionCause(child, location, leaf) {
				return true
			}
		}
		return false
	}
	return location == "" && err.Error() == leaf
}

func (q *conclusionProbe) diagnostic(t *testing.T, text string, driver bool) {
	t.Helper()
	p := q.plan
	s := p.target()
	prefix := fmt.Sprintf("journal: event %s at input %d", s.in.ID, p.seq)
	var want []string
	switch {
	case p.fatal():
		mark := s.complete[len(s.complete)-1]
		want = append(want, fmt.Sprintf("%s %s version %d mark %s with its original reason", prefix, missingMark, mark.SchemaVersion, mark.ID))
	case strings.HasPrefix(p.name, "decode/"):
		want = append(want, prefix+" cannot decode strategy.account.state at emission 1: "+p.detail)
	case p.detail == missingState || p.name == "incomplete_refusal/missing_mark":
		want = append(want, prefix+" "+p.detail)
	default:
		at := fmt.Sprintf("%s: strategy.account.state at emission %d: ", prefix, len(s.complete)-1)
		want = append(want, at+p.detail)
		if p.name == "input/consistent_wrong_pair" {
			want = append(want, at+"state ID mismatch")
		}
	}
	if p.badStamp() {
		want = append(want, "journal: emission 1 of event "+s.in.ID+" cannot be journalled: invalid event envelope: event source is required")
	}
	if s.reason != "" {
		want = append(want, s.reason)
	}
	if q.construction != nil {
		want = append(want, q.construction.Error())
	}
	if p.markBuild() {
		want = append(want, "the refusal could not be recorded", "reason is required")
	}
	if driver {
		want = append(want, fmt.Sprintf("%s was given sequence %d and not recorded; the run stops, so its log ends at sequence %d", s.in.ID, p.seq, p.seq-1))
	}
	for _, part := range want {
		if !strings.Contains(text, part) {
			t.Fatalf("missing %q in %q", part, text)
		}
	}
	if strings.Contains(text, invalidOrdinaryMark) != (p.name == "incomplete_refusal/missing_mark") {
		t.Fatalf("wrong ordinary refusal mark diagnostic for %s: %s", p.name, text)
	}
	if p.name == "input/sequence" && strings.Contains(text, "state ID mismatch") ||
		p.name == "input/state_id" && strings.Contains(text, "input sequence mismatch") {
		t.Fatalf("unexpected companion mismatch for %s: %s", p.name, text)
	}
	if strings.Contains(text, missingState) != (p.detail == missingState) || strings.Contains(text, "cannot be journalled") != p.badStamp() ||
		strings.Contains(text, "the refusal could not be recorded") != p.markBuild() || strings.Contains(text, "build account state") != p.stateBuild() ||
		strings.Contains(text, "with incomplete decisions") || strings.Contains(text, "recover the log to see where it ends") {
		t.Fatalf("unexpected rejection branch: %s", text)
	}
}

func (q *conclusionProbe) causes(t *testing.T, err error) {
	t.Helper()
	var failed *event.ProcessingFailedError
	if err == nil || errors.As(err, &failed) != (q.fatal != nil) || failed != q.fatal || q.original != nil && !errors.Is(err, q.original) ||
		failed != nil && (*failed != q.saved || !errors.Is(err, q.saved.Err)) {
		t.Fatalf("lost or changed original outcome: %v", err)
	}
	if q.construction != nil && !errors.Is(err, q.construction) {
		t.Fatalf("lost construction cause identity: %v", err)
	}
}

func (q *conclusionProbe) rejection(t *testing.T, err error, driver bool) {
	t.Helper()
	q.causes(t, err)
	q.diagnostic(t, err.Error(), driver)
	if errors.As(err, new(*journal.DurabilityError)) || errors.As(err, new(*transport.SequencedError)) || errors.As(err, new(*refusalError)) {
		t.Fatalf("wrong stop path: %v", err)
	}
	p := q.plan
	if p.badStamp() && !conclusionCause(err, "journal: emission 1 of event "+p.target().in.ID+" cannot be journalled", "event source is required") {
		t.Fatalf("missing stamp cause: %v", err)
	}
	if strings.HasPrefix(p.name, "decode/") && !conclusionCause(err, fmt.Sprintf("journal: event %s at input %d cannot decode strategy.account.state at emission 1", p.target().in.ID, p.seq), p.detail) {
		t.Fatalf("missing decode cause: %v", err)
	}
}

// A file snapshot is taken at each answer. Synchronize the sink trace
// separately from the socket so the test can inspect completed Syncs.
type conclusionDisk struct {
	path string
	sink startSink
}

type conclusionSnapshot struct {
	calls           []string
	writes, flushed [][]byte
	raw             []byte
	recovery        journal.Recovery
}

func (d *conclusionDisk) snapshot(t *testing.T) conclusionSnapshot {
	t.Helper()
	s := &d.sink
	s.mu.Lock()
	defer s.mu.Unlock()
	raw := readFile(t, d.path)
	r, err := journal.RecoverLog(bytes.NewReader(raw))
	startCheck(t, err)
	return conclusionSnapshot{slices.Clone(s.calls), slices.Clone(s.writes), slices.Clone(s.flushed), raw, r}
}

func (x conclusionSnapshot) check(t *testing.T, p *conclusionPlan, want []journal.Entry, stopped bool) {
	t.Helper()
	r := x.recovery
	if r.Header != logHeader(p.comp) || r.Torn != nil || r.Stopped != stopped {
		t.Fatalf("unexpected recovery: stopped %t torn %v", r.Stopped, r.Torn)
	}
	compareStartEntries(t, r.Entries, want)
	count := 1
	for _, e := range want {
		if e.Kind == journal.KindInput {
			count++
		}
	}
	if stopped {
		count++
	}
	if len(x.writes) != count || len(x.flushed) != count || len(x.calls) != 2*count {
		t.Fatalf("want %d writes and flushes, got %v", count, x.calls)
	}
	for i := range x.writes {
		if x.calls[2*i] != "write" || x.calls[2*i+1] != "sync" || !bytes.Equal(bytes.Join(x.writes[:i+1], nil), x.flushed[i]) {
			t.Fatalf("write %d not separately flushed", i)
		}
	}
	if !bytes.Equal(x.raw, x.flushed[count-1]) {
		t.Fatal("disk differs from completed Sync")
	}
	checkStartWrites(t, &startSink{writes: x.writes}, r)
	h := r.Header
	seed := sha256.Sum256(event.CanonicalBytes(map[string]any{"log_version": h.LogVersion, "chain_algorithm": h.ChainAlgorithm, "configuration_hash": h.ConfigurationHash, "strategy_version": h.StrategyVersion}))
	i := 0
	for _, raw := range bytes.Split(x.raw, []byte("\n")) {
		if !bytes.HasPrefix(raw, []byte(`{"record":`)) {
			continue
		}
		var line startLine
		startCheck(t, event.DecodeStrict(raw, &line))
		seed = checkConclusionHash(t, seed, want[i], line.Record.RecordHash)
		i++
	}
	if i != len(want) || r.FinalRecordHash != fmt.Sprintf("sha256:%x", seed) {
		t.Fatal("wrong final log chain")
	}
}

// Recompute the two chains independently from their different headers
// (ADR 0017, ADR 0027 §2). A journal includes the input span.
func checkConclusionHash(t *testing.T, previous [32]byte, e journal.Entry, got string) [32]byte {
	t.Helper()
	data := append(previous[:], e.Kind...)
	hash := sha256.Sum256(append(data, event.CanonicalEnvelopeBytes(e.Envelope)...))
	if got != fmt.Sprintf("sha256:%x", hash) {
		t.Fatalf("wrong record hash at %s", e.Envelope.ID)
	}
	return hash
}

func (p *conclusionPlan) journal(t *testing.T, raw []byte, want []journal.Entry) {
	t.Helper()
	expected := journal.Recovery{Header: logHeader(p.comp), Entries: want}
	h, err := expected.JournalHeader()
	startCheck(t, err)
	var buf bytes.Buffer
	startCheck(t, journal.Write(&buf, h, want))
	if !bytes.Equal(raw, buf.Bytes()) {
		t.Fatal("shutdown journal differs from predicted evidence")
	}
	checkStartJournal(t, raw, expected)
	_, records, err := journal.Read(bytes.NewReader(raw))
	startCheck(t, err)
	seed := sha256.Sum256(event.CanonicalBytes(map[string]any{"journal_version": h.JournalVersion, "chain_algorithm": h.ChainAlgorithm, "configuration_hash": h.ConfigurationHash, "strategy_version": h.StrategyVersion,
		"span_start": h.SpanStart.UTC().Format(time.RFC3339Nano), "span_end": h.SpanEnd.UTC().Format(time.RFC3339Nano)}))
	for i, rec := range records {
		seed = checkConclusionHash(t, seed, want[i], rec.RecordHash)
	}
}

type conclusionRun struct {
	*conclusionProbe
	disk   conclusionDisk
	rec    *journal.Recorder
	engine *replay.Engine
	log    *journal.LogWriter
}

func (p *conclusionPlan) open(t *testing.T, fault bool, source replay.Handler) *conclusionRun {
	q := &conclusionProbe{plan: p, fault: fault}
	r := &conclusionRun{conclusionProbe: q}
	r.disk.path = filepath.Join(t.TempDir(), "run.log")
	f, err := os.OpenFile(r.disk.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	startCheck(t, err)
	t.Cleanup(func() { _ = f.Close() })
	r.disk.sink.SyncWriter = f
	r.log, err = journal.CreateLog(&r.disk.sink, logHeader(p.comp))
	startCheck(t, err)
	outer := source
	if outer == nil {
		outer = q.wrap(p.compose(t))
	}
	if _, ok := outer.(journal.AccountStateWriter); ok != (source == nil) {
		t.Fatal("wrong writer declaration before Apply")
	}
	r.rec = testRecorderConstructor(source == nil)(outer, r.log, durableRecordLimit)
	r.engine, err = replay.New(r.rec)
	startCheck(t, err)
	return r
}

func (r *conclusionRun) heldJournal(t *testing.T, want []journal.Entry) {
	t.Helper()
	compareStartEntries(t, r.rec.Entries(), want)
	h, err := r.rec.Header(r.plan.comp.configurationHash, r.plan.comp.strategyVersion)
	startCheck(t, err)
	var buf bytes.Buffer
	startCheck(t, r.rec.WriteJournal(&buf, h))
	r.plan.journal(t, buf.Bytes(), want)
}

func (r *conclusionRun) lookups(t *testing.T, entries []journal.Entry) []journal.Committed {
	t.Helper()
	var groups []journal.Committed
	for i, e := range entries {
		if e.Kind != journal.KindInput {
			continue
		}
		c, ok := r.rec.Committed(e.Envelope.ID)
		if !ok {
			t.Fatalf("lost commit %s", e.Envelope.ID)
		}
		compareStartEnvelope(t, c.Input, e.Envelope)
		var decisions []event.Envelope
		for _, d := range entries[i+1:] {
			if d.Kind == journal.KindInput {
				break
			}
			decisions = append(decisions, d.Envelope)
		}
		if !reflect.DeepEqual(c.Decisions, decisions) || c.Refusal != r.plan.steps[len(groups)].reason {
			t.Fatalf("wrong committed group %s", e.Envelope.ID)
		}
		groups = append(groups, c)
	}
	return groups
}

func (p *conclusionPlan) marks(t *testing.T, entries []journal.Entry) {
	t.Helper()
	marks := journal.Refusals(entries)
	n := 0
	for i, e := range entries {
		if e.Kind != journal.KindInput {
			continue
		}
		s := p.steps[e.Envelope.Sequence-1]
		if s.kind != "refusal" && s.kind != "F" && s.kind != "S" {
			continue
		}
		n++
		m, ok := marks[i]
		if !ok {
			t.Fatalf("no mark at record %d", i+1)
		}
		if s.kind == "F" {
			if !errors.Is(m.Damaged, journal.ErrProcessingFailed) || !errors.Is(resumeRefusal(entries), journal.ErrProcessingFailed) {
				t.Fatal("missing processing failure veto")
			}
		} else {
			if m.Damaged != nil || m.Reason != s.reason {
				t.Fatalf("wrong mark at %d: %+v", i, m)
			}
			if s.kind == "S" {
				if err := refusalStop(entries); err == nil || !strings.Contains(err.Error(), s.reason) {
					t.Fatalf("missing stopping refusal veto: %v", err)
				}
			}
		}
	}
	if len(marks) != n {
		t.Fatalf("unexpected refusal count %d", len(marks))
	}
}

func (p *conclusionPlan) drive(t *testing.T, path string, fault bool) {
	r := p.open(t, fault, nil)
	g := &wireGuard{identity: servingIdentity(p.comp)}
	defer g.close()
	decide := newDecider(g, r.engine, r.rec, p.comp.strategyVersion, p.comp.configurationHash, nil)
	for i, s := range p.steps[:len(p.steps)-1] {
		var err error
		if path == "guard" && i > 0 {
			reply, cause := decide(t.Context(), s.in)
			checkConclusionReply(t, s, reply, cause)
			err = cause
		} else {
			_, err = r.engine.Apply(t.Context(), s.in)
		}
		if (err != nil) != (s.reason != "") || err != nil && !strings.Contains(err.Error(), s.reason) || r.rec.Failed() || g.failure() != nil {
			t.Fatalf("setup %s: %v", s.in.ID, err)
		}
	}
	before := r.disk.snapshot(t)
	before.check(t, p, p.prior, false)
	compareStartEntries(t, r.rec.Entries(), p.prior)
	commits := r.lookups(t, p.prior)
	if len(r.calls) != len(p.steps)-1 {
		t.Fatal("unexpected setup calls")
	}
	s := p.target()
	in := s.in
	in.Payload = bytes.Clone(in.Payload)
	var out []event.Envelope
	var reply event.Envelope
	var err error
	switch path {
	case "recorder":
		out, err = r.rec.Apply(t.Context(), in)
	case "engine":
		out, err = r.engine.Apply(t.Context(), in)
	case "guard":
		reply, err = decide(t.Context(), in)
	}
	r.check(t)
	after := r.disk.snapshot(t)
	if fault && !reflect.DeepEqual(before, after) {
		t.Fatalf("forbidden disk commit for %s: records %d -> %d, reply error %t", in.ID, len(before.recovery.Entries), len(after.recovery.Entries), err != nil)
	}
	if !fault {
		after.check(t, p, p.intact, false)
		p.marks(t, after.recovery.Entries)
		r.heldJournal(t, p.intact)
		complete := r.lookups(t, p.intact)
		if r.rec.Failed() || (err != nil) != (s.reason != "") {
			t.Fatalf("intact Apply: %v", err)
		}
		if err != nil {
			r.causes(t, err)
		}
		if path == "guard" {
			checkConclusionReply(t, s, reply, err)
			if p.fatal() {
				r.causes(t, g.failure())
				checkLatched(t, decide, g.failure(), p.next)
				r.unchanged(t, after, complete, p.intact)
			} else {
				startCheck(t, g.failure())
			}
		} else {
			expected := s.complete
			if path == "engine" {
				expected = complete[len(complete)-1].Decisions
			}
			if !reflect.DeepEqual(out, expected) {
				t.Fatal("intact decisions changed")
			}
		}
		return
	}
	if out != nil || !reflect.DeepEqual(reply, event.Envelope{}) || !r.rec.Failed() {
		t.Fatalf("rejected input returned decisions or failed to stop: %v", err)
	}
	r.rejection(t, err, path == "guard")
	clear(in.Payload)
	for _, d := range r.returned {
		clear(d.Payload)
	}
	r.unchanged(t, before, commits, p.held)
	if path == "guard" {
		r.rejection(t, g.failure(), true)
		checkLatched(t, decide, g.failure(), s.in, p.next)
	}
	r.rec.NoteSent(s.in.ID, p.seq)
	for _, retry := range []event.Envelope{s.in, p.next} {
		decisions, cause := r.rec.Apply(t.Context(), retry)
		var stopped *journal.DurabilityError
		if decisions != nil || !errors.As(cause, &stopped) || stopped.Input != retry.ID || !errors.Is(err, stopped.Err) {
			t.Fatalf("retry lost original failure: %v", cause)
		}
		r.rejection(t, stopped.Err, false)
		r.unchanged(t, before, commits, p.held)
	}
}

func checkConclusionReply(t *testing.T, s conclusionStep, reply event.Envelope, cause error) {
	t.Helper()
	if s.reason != "" {
		if cause == nil || cause.Error() != s.reason || !reflect.DeepEqual(reply, event.Envelope{}) {
			t.Fatalf("expected only refusal %q, got %v", s.reason, cause)
		}
		return
	}
	startCheck(t, cause)
	startCheck(t, reply.Validate())
	if reply.CausationID != s.in.ID || reply.Type != decisionsEventType || reply.Sequence != s.in.Sequence {
		t.Fatalf("wrong answer for %s", s.in.ID)
	}
	// Check all other decisions independently of account-state projection
	// (ADR 0030 §1, ADR 0027 §4).
	var bundle decisionsPayload
	startCheck(t, event.DecodeStrict(reply.Payload, &bundle))
	if bundle.Decisions == nil {
		t.Fatal("missing decisions array")
	}
	i := 0
	for _, d := range bundle.Decisions {
		if d.Type == event.AccountStateEventType {
			t.Fatalf("reply for %s leaked account state", s.in.ID)
		}
		if i >= len(s.wire) {
			t.Fatalf("unexpected decision %s for %s", d.ID, s.in.ID)
		}
		compareStartEnvelope(t, d, s.wire[i])
		i++
	}
	if i != len(s.wire) {
		t.Fatalf("reply for %s kept %d of %d non-account-state decisions", s.in.ID, i, len(s.wire))
	}
}

func checkLatched(t *testing.T, decide transport.Decider, stop error, inputs ...event.Envelope) {
	t.Helper()
	for _, in := range inputs {
		reply, err := decide(t.Context(), in)
		if stop == nil || !sameConclusionError(err, stop) || !reflect.DeepEqual(reply, event.Envelope{}) {
			t.Fatalf("later request did not return latched stop: %v", err)
		}
	}
}

func (r *conclusionRun) unchanged(t *testing.T, disk conclusionSnapshot, groups []journal.Committed, held []journal.Entry) {
	t.Helper()
	r.check(t)
	r.heldJournal(t, held)
	if !reflect.DeepEqual(disk, r.disk.snapshot(t)) || disk.recovery.FinalRecordHash != r.log.FinalRecordHash() || !reflect.DeepEqual(groups, r.lookups(t, disk.recovery.Entries)) {
		t.Fatal("changed disk, hash or committed evidence after stop")
	}
	if _, ok := r.rec.Committed(r.plan.next.ID); ok {
		t.Fatal("later input committed")
	}
	if r.fault {
		if _, ok := r.rec.Committed(r.plan.target().in.ID); ok || !r.rec.Failed() {
			t.Fatal("failed input indexed or recording resumed")
		}
		r.plan.marks(t, disk.recovery.Entries)
		if r.plan.fatal() && len(journal.Refusals(held)) != 0 {
			t.Fatal("rejected fatal group gained a mark")
		}
	}
}

// Matching sources use a writer-off fixture. For a bad final mark let
// that recorder commit its valid prefix. For other bad stamps supply the
// prefix directly. A separate intact fatal commit tests divergence.
// These isolated logs grant no restart permission
// (ADR 0027 §6, ADR 0030 §4).
func (p *conclusionPlan) resume(t *testing.T, divergent bool) {
	want := p.held
	if divergent {
		want = p.intact
	}
	badFinal := strings.HasSuffix(p.name, "/stamp")
	var synthetic replay.Handler
	if !divergent {
		synthetic = replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
			if badFinal && in.Sequence == p.seq {
				return cloneConclusion(p.faulty), newConclusionFailure(in, p.kind)
			}
			var out []event.Envelope
			for _, e := range want {
				if e.Kind == journal.KindDecision && e.Envelope.CausationID == in.ID {
					out = append(out, e.Envelope)
				}
			}
			return out, nil
		})
	}
	source := p.open(t, false, synthetic)
	for _, s := range p.steps {
		out, err := source.engine.Apply(t.Context(), s.in)
		switch {
		case s.in.Sequence == p.seq && badFinal:
			if out != nil || !source.rec.Failed() || !conclusionCause(err, "journal: emission 1 of event "+s.in.ID+" cannot be journalled", "event source is required") {
				t.Fatalf("writer-off source did not fail stamping: %v", err)
			}
		case s.in.Sequence == p.seq && divergent:
			source.check(t)
			source.causes(t, err)
			if source.rec.Failed() {
				t.Fatal("intact source failed to commit")
			}
		default:
			startCheck(t, err)
		}
	}
	snapshot := source.disk.snapshot(t)
	snapshot.check(t, p, want, false)
	dest := p.open(t, true, nil)
	err := resumeRun(t.Context(), dest.engine, dest.rec, snapshot.recovery)
	dest.check(t)
	dest.rejection(t, err, false)
	var diff *journal.ResumeDivergenceError
	s := p.target()
	if !dest.rec.Failed() || errors.As(err, &diff) != divergent || divergent && (diff.Input != s.in.ID || !strings.Contains(diff.Reason, s.complete[len(s.complete)-1].ID+" at position 3 of the group")) {
		t.Fatalf("unexpected resume outcome: %v", err)
	}
	if !reflect.DeepEqual(snapshot, source.disk.snapshot(t)) {
		t.Fatal("source changed on resume")
	}
	got := dest.disk.snapshot(t)
	got.check(t, p, p.prior, false)
	if !bytes.Equal(got.raw, snapshot.flushed[len(p.steps)-1]) {
		t.Fatal("resume destination differs from prior commits")
	}
	dest.heldJournal(t, p.prior)
	for _, c := range dest.lookups(t, p.prior) {
		if c.Sent != 0 {
			t.Fatal("resume sent a reply")
		}
	}
	if _, ok := dest.rec.Committed(s.in.ID); ok {
		t.Fatal("resumed group indexed")
	}
}

// Hold the input's Sync until the decider and any workers are blocked.
// Neither decisions nor a committed refusal may escape during the flush
// (ADR 0030 §§1, 3, ADR 0027 §§3–4).
func TestStateRecordingFlushBeforeReply(t *testing.T) {
	for _, c := range []conclusionCase{
		{"missing_state/release", "close", 2, missingState},
		{"incomplete_refusal/missing_state", "refusal", 3, missingState},
		{"missing_fatal_mark/F", "F", 3, missingMark},
		{"missing_fatal_mark/S", "S", 3, missingMark},
	} {
		t.Run(c.kind, func(t *testing.T) {
			p := c.plan(t)
			r := p.open(t, false, nil)
			for _, step := range p.steps[:len(p.steps)-1] {
				_, err := r.engine.Apply(t.Context(), step.in)
				startCheck(t, err)
			}
			s := p.target()
			sink := &r.disk.sink
			synctest.Test(t, func(t *testing.T) {
				g := &wireGuard{identity: servingIdentity(p.comp)}
				defer g.close()
				decide := newDecider(g, r.engine, r.rec, p.comp.strategyVersion, p.comp.configurationHash, nil)
				release := make(chan struct{})
				entered := false
				sink.beforeSync = func() {
					entered = true
					<-release
				}
				var reply event.Envelope
				var cause error
				returned := make(chan struct{})
				go func() {
					reply, cause = decide(t.Context(), s.in)
					close(returned)
				}()
				synctest.Wait()
				if !entered || sink.completed.Load() != s.in.Sequence {
					t.Error("target Sync did not block with only earlier flushes complete")
				}
				select {
				case <-returned:
					t.Error("decider returned while the target Sync was blocked")
				default:
				}
				close(release)
				<-returned
				if sink.completed.Load() != s.in.Sequence+1 {
					t.Fatal("decider returned without completing the target Sync")
				}
				checkConclusionReply(t, s, reply, cause)
			})
		})
	}
}

// A timed-out run may still use the shared globals. Leave them installed
// unless the engine has finished stopping (ADR 0027, clean-stop amendment).
func joinConclusion(done <-chan struct{}, bound time.Duration, restore func()) bool {
	select {
	case <-done:
		restore()
		return true
	case <-time.After(bound):
		return false
	}
}

func TestStateRecordingCleanup(t *testing.T) {
	restored := false
	restore := func() { restored = true }
	done := make(chan struct{})
	for _, pending := range []<-chan struct{}{nil, done} {
		if joinConclusion(pending, 0, restore) || restored {
			t.Fatal("restored shared globals before joining the run")
		}
	}
	close(done)
	if !joinConclusion(done, testWaitBound(t), restore) || !restored {
		t.Fatal("did not restore shared globals after joining the run")
	}
}

// Wait for the engine's own error exit before cancelling (ADR 0027 §§3–4
// and the clean-stop amendment, ADR 0030 §§1, 3).
func (p *conclusionPlan) serve(t *testing.T, fault bool) {
	o := p.isolated(t)
	disk := &conclusionDisk{path: o.logPath}
	q := &conclusionProbe{plan: p, fault: fault}
	restore := p.installWriter(&disk.sink, true, q.wrap)
	signal := newReadySignal()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var exit error
	t.Cleanup(func() {
		cancel()
		if !joinConclusion(done, testWaitBound(t), restore) {
			t.Fatal("engine cleanup timed out, shared globals left installed")
		}
	})
	go func() { defer close(done); exit = run(ctx, o, signal) }()
	bound := testWaitBound(t)
	select {
	case <-signal.ready:
	case <-done:
		t.Fatalf("exit before readiness: %v", exit)
	case <-time.After(bound):
		t.Fatal("engine never became ready")
	}
	conn, err := net.DialTimeout("unix", o.socketPath, bound)
	startCheck(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	startCheck(t, conn.SetDeadline(time.Now().Add(bound)))
	reader := bufio.NewReader(conn)
	exchange := func(s conclusionStep, queue bool) transport.Response {
		t.Helper()
		frame := append(startJSON(t, s.in), '\n')
		if queue {
			frame = append(frame, startJSON(t, p.next)...)
			frame = append(frame, '\n')
		}
		n, err := conn.Write(frame)
		startCheck(t, err)
		if n != len(frame) {
			t.Fatal("short request write")
		}
		// Observe the first byte without taking the lock held across Sync.
		// Count the header too, but no new group for a rejected input
		// (ADR 0030 §1, ADR 0027 §§3–4).
		want := s.in.Sequence + 1
		if queue {
			want--
		}
		_, err = reader.Peek(1)
		startCheck(t, err)
		if got := disk.sink.completed.Load(); got != want {
			t.Fatalf("reply for %s arrived with %d completed flushes, want %d", s.in.ID, got, want)
		}
		line, err := reader.ReadBytes('\n')
		startCheck(t, err)
		var response transport.Response
		startCheck(t, event.DecodeStrict(line, &response))
		if response.Error != nil {
			e := response.Error
			if e.Code != transport.CodeDeciderFailed || e.CausationID != s.in.ID || e.Sequence != 0 || response.Envelope != nil || !bytes.Equal(line, append(startJSON(t, response), '\n')) {
				t.Fatalf("wrong refusal frame: %s", line)
			}
		} else if response.Envelope == nil {
			t.Fatal("empty response")
		}
		return response
	}
	disk.snapshot(t).check(t, p, p.prior[:1], false)
	end := 1
	for _, s := range p.steps[1 : len(p.steps)-1] {
		response := exchange(s, false)
		end += 1 + len(s.complete)
		disk.snapshot(t).check(t, p, p.prior[:end], false)
		checkConclusionFrame(t, s, response)
	}
	before := disk.snapshot(t)
	s := p.target()
	response := exchange(s, fault)
	after := disk.snapshot(t)
	if fault {
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("forbidden disk commit for %s: records %d -> %d", s.in.ID, len(before.recovery.Entries), len(after.recovery.Entries))
		}
		if response.Error == nil {
			t.Fatal("rejection returned decisions")
		}
	} else {
		after.check(t, p, p.intact, false)
		p.marks(t, after.recovery.Entries)
		checkConclusionFrame(t, s, response)
	}
	requested := !fault && !p.fatal()
	if requested {
		startCheck(t, conn.Close())
		cancel()
	} else {
		extra, err := reader.ReadBytes('\n')
		if len(extra) != 0 || !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("expected closure after one refusal, got %q, %v", extra, err)
		}
	}
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatal("engine did not exit after response")
	}
	q.check(t)
	final := disk.snapshot(t)
	evidence := p.intact
	switch {
	case fault:
		q.rejection(t, exit, true)
		q.diagnostic(t, response.Error.Message, true)
		evidence = p.held
		final.check(t, p, p.prior, false)
	case p.fatal():
		q.causes(t, exit)
		if !strings.Contains(exit.Error(), "the run stops for a person to investigate") || !strings.Contains(exit.Error(), s.reason) {
			t.Fatalf("wrong committed stop: %v", exit)
		}
		final.check(t, p, p.intact, false)
	default:
		startCheck(t, exit)
		final.check(t, p, p.intact, true)
	}
	if !requested && !reflect.DeepEqual(after, final) {
		t.Fatal("log changed after error answer")
	}
	p.journal(t, readFile(t, o.outPath), evidence)
	if !strings.Contains(signal.buf.String(), fmt.Sprintf("wrote %s: %d record(s) over ", o.outPath, len(evidence))) {
		t.Fatalf("missing journal report: %s", signal.buf.String())
	}
}

func checkConclusionFrame(t *testing.T, s conclusionStep, response transport.Response) {
	t.Helper()
	if response.Error != nil {
		checkConclusionReply(t, s, event.Envelope{}, errors.New(response.Error.Message))
		return
	}
	checkConclusionReply(t, s, *response.Envelope, nil)
}
