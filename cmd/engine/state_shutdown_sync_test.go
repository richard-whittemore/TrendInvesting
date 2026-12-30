package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

const shutdownKeyCause = `account.broker.snapshot payload: key "a" is stated more than once, at x.a`
const shutdownReason = "the engine refused account.broker.snapshot broker:amb, so its state needs investigation: " + shutdownKeyCause

// A stopping refusal must finish its one flush before the decision reply
// and shutdown journal (ADR 0027 §§2–5, ADR 0030 §§1, 3).
func TestStoppingRefusalWaitsForSync(t *testing.T) {
	for _, variant := range []string{"held", "abandoned_success", "abandoned_failure"} {
		t.Run(variant, func(t *testing.T) { exerciseShutdown(t, variant) })
	}
}

func exerciseShutdown(t *testing.T, variant string) {
	a := ambFault{"repeat", "nested", `"x":{"a":1,"a":2}`, event.KeyFinding{Key: "a", Path: "x.a", Quoted: true}}
	c := ambSetup(t, "momentum", "snapshot", a)
	in := c.target()
	startCheck(t, servingIdentity(c.comp).check(in))
	frame := wireBytes(t, in)
	if c.cause != shutdownKeyCause || c.reason() != shutdownReason || in.CorrelationID != "explicit:amb" ||
		bytes.Count(frame, []byte(a.member)) != 1 || !bytes.Contains(frame, in.Payload) {
		t.Fatal("expected the intact nested repeat in the admitted broker snapshot")
	}
	// Check the outer keys independently of the payload scan (ADR 0025 point 3).
	outer := bytes.Replace(frame, in.Payload, []byte("{}"), 1)
	finding, err := event.WalkKeys(outer, event.LivePayloadKeyDepth)
	startCheck(t, err)
	if finding != nil {
		t.Fatalf("ambiguous outer envelope: %+v", finding)
	}
	later := c.next(t)
	control, _ := c.control(t, []event.Envelope{c.inputs[0], c.inputs[1], c.clean, later})
	if len(control.Entries) < 4 || control.Entries[2].Kind != journal.KindInput {
		t.Fatal("expected a quiet book followed by the clean snapshot")
	}
	compareStartEnvelope(t, control.Entries[2].Envelope, c.clean)
	var off []byte
	for _, enabled := range []bool{false, true} {
		// The clean opening and book are quiet. Supply the independently
		// expected stopping reason, never the observed error (ADR 0030 §3).
		want := c.expected(t, []fsResult{{}, {}, {err: errors.New(shutdownReason)}}, enabled)
		compareStartEntries(t, control.Entries[:2], want[:2])
		r := newShutdownRun(t, c, enabled, want, variant)
		r.serve(t, frame, later)
		r.evidence(t)
		if !enabled {
			off = r.frame
		} else if !bytes.Equal(off, r.frame) {
			t.Fatal("writer changed the response bytes")
		}
	}
}

func (r *shutdownRun) prefix(t *testing.T) {
	r.before(t, r.o.logPath, r.enabled)
	history := readStart(t, r.prior, false, false)
	if history.Header != logHeader(r.c.comp) || r.attempts.Load() != 3 {
		t.Fatal("wrong opening identity or flush attempts")
	}
	compareStartEntries(t, history.Entries, r.want[:len(r.want)-2])
	if !r.enabled {
		return
	}
	d := history.Entries[2].Envelope
	s, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	startCheck(t, err)
	if d.ID != "account-state:2" || s.Start == nil || s.Start.ConfigurationInputID != r.c.inputs[0].ID ||
		s.Start.ApprovalDisposition != "dry" || s.PreviousStateID != nil || s.Report != nil ||
		s.StrategyID != "momentum" || s.AccountID != r.c.cfg.AccountID || s.InputID != "book" ||
		s.InputType != event.AccountSnapshotEventType || s.InputSequence != 2 || s.Strategy.Momentum == nil ||
		s.Strategy.Boost != nil || s.Strategy.Momentum.Outcomes == nil || s.Releases == nil ||
		len(s.Standing) != 1 || len(s.Book) != 3 || len(s.CashAccount) != 1 {
		t.Fatalf("wrong dry Momentum state before the refusal: %+v", s)
	}
}

// Check both raw chains before using the normal readers, which must
// reject the repeated key (ADR 0027, "How it is read").
func (r *shutdownRun) evidence(t *testing.T) {
	c, p := r.c, &r.probe
	r.raw, r.journal = readFile(t, r.o.logPath), readFile(t, r.o.outPath)
	if len(p.results) != 3 || len(p.builds) != int(r.atReturn.builds) {
		t.Fatal("unexpected Apply or state build count")
	}
	for i, res := range p.results {
		compareStartEnvelope(t, res.input, c.inputs[i])
		if i < 2 && (res.err != nil || len(res.out) != 0) {
			t.Fatalf("unexpected original decision at %s", res.input.ID)
		}
	}
	if r.enabled {
		if len(p.builds) != 1 || p.builds[0].Err != nil || len(p.builds[0].Decisions) != 0 {
			t.Fatal("only the quiet book should reach the state builder")
		}
		compareStartEnvelope(t, p.builds[0].Opening, c.inputs[0])
		compareStartEnvelope(t, p.builds[0].Input, c.inputs[1])
	}
	target := p.results[2]
	failed := c.checkCause(t, target.err)
	if failed.Err.Error() != shutdownKeyCause || !reflect.DeepEqual(target.out, []event.Envelope{c.mark(t)}) {
		t.Fatal("expected just the original nested-key refusal")
	}
	r.checkExit(t, failed)
	r.checkTrace(t)
	lv, final := ambRaw(t, logHeader(c.comp), r.want, r.raw, true, c.a.finding)
	jv, _ := ambRaw(t, logHeader(c.comp), r.want, r.journal, false, c.a.finding)
	// Read the captured stamped entries without decoding the nested
	// payload through a map. Neither normal reader returns partial data.
	var entries []journal.Entry
	for _, line := range bytes.Split(bytes.TrimSuffix(r.journal, []byte("\n")), []byte("\n"))[1:] {
		var rec journal.Record
		startCheck(t, json.Unmarshal(line, &rec))
		entries = append(entries, journal.Entry{Kind: rec.Kind, Envelope: rec.Envelope})
	}
	c.checkMark(t, entries, shutdownReason)
	ambReaders(t, r.raw, r.journal, lv, jv)
	if r.fault == nil {
		c.restartVetoes(t, r.raw, lv, final)
	}
}

func (r *shutdownRun) checkExit(t *testing.T, failed *event.ProcessingFailedError) {
	err := r.exit
	if errors.As(err, new(*transport.SequencedError)) || errors.As(err, new(*refusalError)) || errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected shutdown error: %v", err)
	}
	if r.abandoned {
		r.checkLate(t, failed)
		return
	}
	fsSameFailure(t, err, failed, failed.Err)
	if errors.Is(err, errRefusedDuringDecision) || errors.As(err, new(*recordingFailed)) || !strings.Contains(err.Error(), "the run stops for a person to investigate") {
		t.Fatalf("wrong stopping refusal: %v", err)
	}
}

func shutdownBranches(t *testing.T, err error, count int) []error {
	t.Helper()
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) != count {
		t.Fatalf("expected %d ordered causes in %v", count, err)
	}
	return joined.Unwrap()
}

// The wire refusal determines the stop. Keep the abandoned decision's
// deadline and original typed refusal behind it (ADR 0014, ADR 0030 §3).
func (r *shutdownRun) checkLate(t *testing.T, failed *event.ProcessingFailedError) {
	stop := shutdownBranches(t, r.exit, 1)[0]
	branches := shutdownBranches(t, stop, 2)
	wire, late := branches[0], branches[1]
	causes := shutdownBranches(t, wire, 2)
	if !errors.Is(causes[0], errRefusedDuringDecision) || causes[1].Error() != duplicateFrameReason ||
		wire.Error() != errRefusedDuringDecision.Error()+": "+duplicateFrameReason ||
		r.exit.Error() != wire.Error()+"\n"+late.Error() {
		t.Fatalf("wire refusal did not lead shutdown: %v", r.exit)
	}
	var got *event.ProcessingFailedError
	if !errors.Is(late, context.DeadlineExceeded) || !strings.Contains(late.Error(), context.DeadlineExceeded.Error()) ||
		!errors.As(late, &got) || got != failed ||
		!errors.Is(late, failed.Err) || !strings.Contains(late.Error(), shutdownReason) {
		t.Fatalf("late decision lost its deadline or original typed refusal: %v", late)
	}
	if r.fault != nil {
		var recording *recordingFailed
		if !errors.As(late, &recording) || recording == nil || late.Error() != "engine: the decision still running then failed to record: "+recording.Error() {
			t.Fatalf("expected late recording failure, got %v", late)
		}
		logErr := logIOFailure(recording, r.c.target().ID, r.fault)
		if logErr == nil || logErr.Err.Error() != "flush: "+r.fault.Error() || !errors.Is(r.exit, r.fault) ||
			!strings.Contains(recording.Error(), logErr.Err.Error()) || !errors.Is(recording, failed) || !errors.Is(recording, context.DeadlineExceeded) {
			t.Fatalf("lost target flush cause, refusal or deadline: %v", recording)
		}
		saysOnlyRecordingFailed(t, "late failure", recording)
		return
	}
	if !strings.HasPrefix(late.Error(), "engine: the decision still running then failed: ") ||
		errors.As(late, new(*recordingFailed)) || errors.As(late, new(*journal.DurabilityError)) {
		t.Fatalf("unexpected recording failure after successful Sync: %v", late)
	}
}

func (r *shutdownRun) checkTrace(t *testing.T) {
	startCheck(t, r.boundaryErr)
	startCheck(t, r.reportErr)
	order := []string{"sync", "report", "reported", "return"}
	if r.abandoned {
		order = append([]string{"parked"}, order...)
	}
	if !slices.Equal(r.events, order) {
		t.Fatalf("shutdown order: %v", r.events)
	}
	span := func(at time.Time) string { return at.UTC().Format(time.RFC3339) }
	report := fmt.Sprintf("wrote %s: %d record(s) over %s to %s\n", r.o.outPath, len(r.want), span(r.c.inputs[0].EventTime), span(r.c.target().EventTime))
	if r.report.String() != report || !bytes.Equal(r.snapshot, r.journal) {
		t.Fatalf("journal missing or changed at report %q, want %q", r.report.String(), report)
	}
	want := fsCounts{applies: 3, writes: 4, syncs: 4}
	if r.enabled {
		want.builds = 1
	}
	if r.fault != nil {
		want.syncs--
	}
	if !errors.Is(r.syncResult, r.fault) {
		t.Fatalf("target Sync returned %v, want %v", r.syncResult, r.fault)
	}
	if r.atReturn != want || r.counts() != want || r.attempts.Load() != 4 {
		t.Fatalf("return counts %+v, want %+v, Sync attempts %d", r.atReturn, want, r.attempts.Load())
	}
	s := &r.sink
	if !slices.Equal(s.calls, []string{"write", "sync", "write", "sync", "write", "sync", "write", "sync"}) ||
		!reflect.DeepEqual(r.offered, s.writes) || !reflect.DeepEqual(s.writes[:want.syncs], s.flushed) ||
		!bytes.Equal(bytes.Join(s.writes, nil), r.raw) || !bytes.Equal(bytes.Join(s.writes[:3], nil), r.prior) {
		t.Fatal("offered, written, flushed or final bytes disagree")
	}
	for i, result := range r.returns {
		if result.n != len(r.offered[i]) || result.err != nil {
			t.Fatalf("Write %d: %+v", i, result)
		}
	}
	t.Logf("writer=%t, %+v, target Sync=%v, %v", r.enabled, r.atReturn, r.syncResult, r.events)
}
