package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// A failed append must preserve both the stopping outcome and its
// complete stamped evidence without releasing a prefix (ADR 0030 §§1, 3).
func TestStateFatalLogIO(t *testing.T) {
	for _, fault := range []string{"short_write", "flush"} {
		for _, kind := range []string{"F", "S"} {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				var c *fsCase
				if kind == "F" {
					c = fsPrefix(t)
				} else {
					c = fsForeign(t, "boost", "broker")
				}
				logIOCase{fsCase: c, fault: fault, failed: len(c.inputs)}.exerciseIO(t)
			})
		}
	}
}

// The paper close itself fails recording, before any fill. A readable
// order and even a readable commit earn no reply (ADR 0027 §§4–5).
func TestStateReleaseLogIO(t *testing.T) {
	for _, fault := range []string{"write_error", "full_write_error", "flush"} {
		t.Run("release/"+fault, func(t *testing.T) {
			c, order := fsReleased(t, "boost", false)
			if c.last().ID != "session:0" || len(c.releases) != 1 || fsOrder(t, c.releases[0], c.cfg.AccountID).ClientOrderID != order.ClientOrderID {
				t.Fatal("expected the first sendable Boost close")
			}
			logIOCase{fsCase: c, fault: fault, failed: len(c.inputs)}.exerciseIO(t)
		})
	}
}

type logIOCase struct {
	*fsCase
	fault               string
	failed              int // actual input sequence, also the Write index after the header
	switches, transfers int
	progress            uint64
}

func (p logIOCase) exerciseIO(t *testing.T) {
	off := p.controlIO(t, false, nil)
	for _, mode := range []string{"off", "on"} {
		t.Run(mode, func(t *testing.T) {
			enabled := mode == "on"
			twin := off
			if enabled {
				twin = p.controlIO(t, true, off)
			}
			paths := []string{"guard", "socket"}
			if p.transfers == 0 {
				paths = []string{"recorder", "engine", "guard", "socket"}
			}
			for _, path := range paths {
				t.Run(path, func(t *testing.T) {
					r := p.faultRun(t, enabled, twin)
					if path == "socket" {
						r.socketIO(t)
					} else {
						r.driveIO(t, path)
					}
				})
			}
		})
	}
}

// Keep the buffer offered by the log apart from the bytes accepted
// by the file and the snapshots actually synced (ADR 0027 §§2–5).
type logIOSink struct {
	file          startSink
	target        int
	fault         string
	cut           int
	cause         error
	offered       [][]byte
	calls         []string
	returns       []logIOReturn
	writes, syncs atomic.Int64
	fired         bool
}

type logIOReturn struct {
	n   int
	err error
}

func (s *logIOSink) Write(b []byte) (int, error) {
	s.writes.Add(1)
	s.calls = append(s.calls, "write")
	s.offered = append(s.offered, bytes.Clone(b))
	inject := len(s.offered) == s.target+1 && s.fault != "" && s.fault != "flush"
	if inject {
		s.fired = true
		b = b[:min(s.cut, len(b))]
	}
	n, err := s.file.Write(b)
	if inject && err == nil && s.fault != "short_write" {
		err = s.cause
	}
	s.returns = append(s.returns, logIOReturn{n, err})
	return n, err
}

func (s *logIOSink) Sync() error {
	s.syncs.Add(1)
	s.calls = append(s.calls, "sync")
	var err error
	if s.fault == "flush" && !s.fired && len(s.offered) == s.target+1 {
		s.fired = true
		err = s.cause
	} else {
		err = s.file.Sync()
	}
	s.returns = append(s.returns, logIOReturn{err: err})
	return err
}

// Split inside the commit, or inside the state immediately before it.
// An incomplete group is never a usable fault fixture (ADR 0027 §2).
func logIOCut(group []byte, state bool) (int, error) {
	lines := bytes.Split(group, []byte("\n"))
	i := len(lines) - 2
	if i < 1 || len(lines[i+1]) != 0 || !bytes.HasPrefix(lines[i], []byte(`{"commit":`)) {
		return 0, errors.New("missing complete commit")
	}
	if state {
		i--
		if i < 1 || !bytes.Contains(lines[i], []byte(event.AccountStateEventType)) {
			return 0, errors.New("missing final state")
		}
	}
	return len(bytes.Join(lines[:i], []byte("\n"))) + 1 + len(lines[i])/2, nil
}

func (p logIOCase) faultRun(t *testing.T, enabled bool, twin *logIORun) *logIORun {
	r := p.newIO(t, enabled)
	r.twin = twin
	s := &r.disk
	s.target, s.fault = p.failed, p.fault
	group := twin.disk.offered[p.failed]
	s.cut = len(group)
	s.cause = errors.New("injected log write failure")
	if p.fault == "flush" {
		s.cause = errors.New("injected log flush failure")
	}
	if p.fault == "short_write" {
		s.cause = io.ErrShortWrite
	}
	if p.fault == "short_write" || p.fault == "write_error" {
		n, err := logIOCut(group, enabled && p.fault == "write_error")
		startCheck(t, err)
		s.cut = n
	}
	return r
}

type logIOCounts struct {
	fsCounts
	attempts int64
}

func (r *logIORun) countsIO() logIOCounts {
	return logIOCounts{fsCounts{r.probe.applies.Load(), r.probe.called.Load(), r.disk.writes.Load(), int64(r.disk.file.completed.Load())}, r.disk.syncs.Load()}
}

func (r *logIORun) checkCounts(t *testing.T, where string, got logIOCounts) {
	t.Helper()
	n := int64(r.failed)
	want := logIOCounts{fsCounts{applies: n, writes: n + 1, syncs: n}, n}
	if r.fault == "flush" {
		want.attempts++
	}
	if r.enabled {
		want.builds = n - 1
		if r.diagnostic != "" {
			want.builds--
		}
	}
	if got != want {
		t.Fatalf("%s: got %+v, want %+v (including Sync attempts)", where, got, want)
	}
}

// Use the intact writer-off decisions and independently predict each
// additional state and its position in the decision stream (ADR 0030 §1).
func (r *logIORun) predict(t *testing.T, off *logIORun) []journal.Entry {
	if r.diagnostic != "" {
		return r.expected(t, off.probe.results, r.enabled)
	}
	var want []journal.Entry
	var seq uint64
	for i, in := range r.applied {
		want = append(want, journal.Entry{Kind: journal.KindInput, Envelope: in})
		ds := slices.Clone(off.probe.results[i].out)
		if i == 0 && len(ds) != 0 {
			t.Fatal("configuration emitted decisions")
		}
		if r.enabled && i > 0 {
			p, err := r.state(in, false)
			startCheck(t, err)
			ds = append(ds, fsEmission(in, fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, 1, startJSON(t, p)))
		}
		for _, d := range ds {
			seq++
			d.Sequence, d.CausationID, d.CorrelationID = seq, in.ID, in.CorrelationID
			if d.CorrelationID == "" {
				d.CorrelationID = in.ID
			}
			startCheck(t, d.Validate())
			want = append(want, journal.Entry{Kind: journal.KindDecision, Envelope: d})
		}
	}
	return want
}

func (r *logIORun) checkProbe(t *testing.T, off *logIORun, n int) {
	p := &r.probe
	if len(p.results) != n || len(off.probe.results) < n {
		t.Fatalf("Apply count %d, control %d, want through %d", len(p.results), len(off.probe.results), n)
	}
	builds := 0
	for i, in := range r.applied[:n] {
		result, control := p.results[i], off.probe.results[i]
		compareStartEnvelope(t, result.input, in)
		compareStartEnvelope(t, control.input, in)
		if !reflect.DeepEqual(result.out, control.out) || fmt.Sprint(result.err) != fmt.Sprint(control.err) {
			t.Fatalf("Apply changed at %s", in.ID)
		}
		if r.diagnostic != "" && i == r.failed-1 {
			_ = r.checkCause(t, result.err)
			if p.cause != nil && !errors.Is(result.err, p.cause) {
				t.Fatal("wrong injected counted cause")
			}
			continue
		}
		startCheck(t, result.err)
		for _, d := range result.out {
			if d.Type == event.AccountStateEventType {
				t.Fatal("inner handler produced account state")
			}
		}
		if !r.enabled || i == 0 {
			continue
		}
		if builds >= len(p.builds) {
			t.Fatalf("missing build for %s", in.ID)
		}
		b := p.builds[builds]
		builds++
		compareStartEnvelope(t, b.Opening, r.inputs[0])
		compareStartEnvelope(t, b.Input, in)
		if !reflect.DeepEqual(b.Decisions, result.out) || b.Err != nil {
			t.Fatalf("builder lost original outcome at %s", in.ID)
		}
	}
	if builds != len(p.builds) {
		t.Fatalf("got %d builds, want %d", len(p.builds), builds)
	}
}

// Check every return, including a full-count error. startSink records
// only calls forwarded to the file (ADR 0027 §§2–5).
func (r *logIORun) checkTrace(t *testing.T) {
	s := &r.disk
	count := len(r.applied) + 1
	if r.twin != nil {
		count = r.failed + 1
	}
	if len(s.offered) != count || len(s.file.writes) != count {
		t.Fatalf("got %d writes, want %d", len(s.offered), count)
	}
	var calls []string
	var returns []logIOReturn
	for i, b := range s.offered {
		n := len(b)
		var writeErr, syncErr error
		if r.twin != nil {
			if !bytes.Equal(b, r.twin.disk.offered[i]) {
				t.Fatalf("Write %d differs from verified control", i)
			}
			if i == r.failed {
				n = s.cut
				switch s.fault {
				case "flush":
					syncErr = s.cause
				case "write_error", "full_write_error":
					writeErr = s.cause
				}
			}
		}
		if !bytes.Equal(s.file.writes[i], b[:n]) {
			t.Fatalf("file accepted wrong bytes at Write %d", i)
		}
		calls = append(calls, "write")
		returns = append(returns, logIOReturn{n, writeErr})
		if n == len(b) && writeErr == nil {
			calls = append(calls, "sync")
			returns = append(returns, logIOReturn{err: syncErr})
		}
	}
	if !slices.Equal(s.calls, calls) || !slices.Equal(s.returns, returns) {
		t.Fatalf("wrong Write/Sync trace %v, want %v", s.calls, calls)
	}
}

// The flushed prefix, the visible file and the held journal can end
// at three different places (ADR 0027 §§4–5, ADR 0030 §3).
func (r *logIORun) evidence(t *testing.T) {
	s := &r.disk
	twin := r.twin
	n := r.failed
	if !s.fired || len(s.offered) <= n || !bytes.Equal(s.offered[n], twin.disk.offered[n]) {
		t.Fatalf("fault missed the verified Write for %s", r.applied[n-1].ID)
	}
	r.checkCounts(t, "failed append", r.countsIO())
	r.checkTrace(t)
	r.checkProbe(t, twin, n)
	if !bytes.Equal(r.prior, twin.prior) {
		t.Fatal("different pre-exchange log")
	}
	b, g := twin.disk.file.flushed[n-1], twin.disk.offered[n]
	prefix := readStart(t, b, false, false)
	full := readStart(t, twin.disk.file.flushed[n], false, false)
	start := len(prefix.Entries)
	r.want = twin.want[:len(full.Entries)]
	if r.want[start].Envelope.ID != r.applied[n-1].ID {
		t.Fatal("fault hit wrong input")
	}
	if len(s.file.flushed) != n || !reflect.DeepEqual(s.file.flushed, twin.disk.file.flushed[:n]) || !slices.Equal(s.file.calls, twin.disk.file.calls[:2*n+1]) {
		t.Fatal("last successful Sync or forwarded calls changed")
	}
	raw := readFile(t, r.o.logPath)
	if !bytes.Equal(raw, bytes.Join([][]byte{b, g[:s.cut]}, nil)) {
		t.Fatal("wrong physical log tail")
	}
	got, err := journal.RecoverLog(bytes.NewReader(raw))
	startCheck(t, err)
	durable := full
	var torn *journal.TornTail
	if s.cut < len(g) {
		durable = prefix
		records := len(r.want) - start
		if r.enabled && r.fault == "write_error" {
			records--
		}
		torn = &journal.TornTail{Offset: int64(len(b)), Length: int64(s.cut), Records: records}
		if len(journal.Refusals(got.Entries)) != 0 {
			t.Fatal("torn group recovered a mark")
		}
	}
	if got.Header != logHeader(r.comp) || got.Stopped || !reflect.DeepEqual(got.Torn, torn) || got.FinalRecordHash != durable.FinalRecordHash {
		t.Fatalf("unexpected recovery: stopped %t torn %+v hash %s", got.Stopped, got.Torn, got.FinalRecordHash)
	}
	compareStartEntries(t, got.Entries, durable.Entries)
	if r.log != nil && r.log.FinalRecordHash() != prefix.FinalRecordHash {
		t.Fatalf("failed append advanced live hash beyond %s", prefix.FinalRecordHash)
	}
	if r.rec != nil {
		if !r.rec.Failed() {
			t.Fatal("recorder did not latch failure")
		}
		compareStartEntries(t, r.rec.Entries(), r.want)
		h, err := r.rec.Header(r.comp.configurationHash, r.comp.strategyVersion)
		startCheck(t, err)
		var buf bytes.Buffer
		startCheck(t, r.rec.WriteJournal(&buf, h))
		r.journal = buf.Bytes()
	}
	plan := conclusionPlan{comp: r.comp}
	plan.journal(t, r.journal, r.want)
	if r.diagnostic != "" {
		reason := r.probe.results[n-1].err.Error()
		if r.rec != nil {
			r.checkMark(t, r.rec.Entries(), reason)
		}
		_, records, err := journal.Read(bytes.NewReader(r.journal))
		startCheck(t, err)
		var entries []journal.Entry
		for _, v := range records {
			entries = append(entries, journal.Entry{Kind: v.Kind, Envelope: v.Envelope})
		}
		r.checkMark(t, entries, reason)
		if torn == nil {
			r.checkMark(t, got.Entries, reason)
			veto, stop := resumeRefusal(got.Entries), refusalStop(got.Entries)
			if veto == nil || r.counted != "" && (!errors.Is(veto, journal.ErrProcessingFailed) || stop != nil) || r.counted == "" && stop == nil {
				t.Fatalf("wrong restart veto for recovered mark: %v, %v", veto, stop)
			}
		}
	}
	r.checkDelivery(t, n-1)
}

// Check the durability branch itself. A sibling in a joined error
// cannot supply the failed log or its cause (ADR 0027 §4).
func logIOFailure(err error, id string, cause error) *journal.LogFailedError {
	var d *journal.DurabilityError
	var l *journal.LogFailedError
	if id == "" || cause == nil || !errors.As(err, &d) || d == nil || d.Input != id {
		return nil
	}
	if !errors.As(d, &l) || l == nil || !errors.Is(l, cause) || !errors.Is(d, cause) {
		return nil
	}
	return l
}

func logIOProgress(err error, want uint64) bool {
	var s *transport.SequencedError
	if !errors.As(err, &s) {
		return want == 0
	}
	return s != nil && want != 0 && s.Sequence == want
}

func TestStateLogIOHelpers(t *testing.T) {
	for _, b := range [][]byte{nil, {}, []byte("partial"), []byte("{}\n{}\n")} {
		if _, err := logIOCut(b, false); err == nil {
			t.Fatalf("cut incomplete group %q", b)
		}
	}
	commit := []byte("{\"commit\":{}}\n")
	if _, err := logIOCut(append([]byte("{}\n"), commit...), true); err == nil {
		t.Fatal("cut a missing state")
	}
	state := []byte(event.AccountStateEventType + "\n")
	group := bytes.Join([][]byte{[]byte("{}\n"), state, commit}, nil)
	for _, tc := range []struct {
		state bool
		want  int
	}{{true, 3 + (len(state)-1)/2}, {false, 3 + len(state) + (len(commit)-1)/2}} {
		n, err := logIOCut(group, tc.state)
		if err != nil || n != tc.want {
			t.Fatalf("cut state=%t: got %d, %v, want %d", tc.state, n, err, tc.want)
		}
	}
	cause := errors.New("fault")
	l := &journal.LogFailedError{Err: fmt.Errorf("flush: %w", cause)}
	d := &journal.DurabilityError{Input: "in", Err: l}
	wrapped := fmt.Errorf("outer: %w", errors.Join(errors.New("other"), &transport.SequencedError{Sequence: 4, Err: d}))
	if logIOFailure(wrapped, "in", cause) != l || !logIOProgress(wrapped, 4) || logIOProgress(wrapped, 0) || logIOProgress(wrapped, 3) {
		t.Fatal("wrapped failure or sequence lost")
	}
	for _, err := range []error{nil, l, errors.Join(&journal.DurabilityError{Input: "in", Err: errors.New("other")}, l)} {
		if logIOFailure(err, "in", cause) != nil || !logIOProgress(err, 0) || logIOProgress(err, 4) {
			t.Fatal("accepted unrelated cause or progress")
		}
	}
	if logIOFailure(d, "", cause) != nil || logIOFailure(d, "in", nil) != nil || logIOFailure(d, "wrong", cause) != nil || logIOFailure(d, "in", errors.New("fault")) != nil {
		t.Fatal("accepted mismatched input or cause")
	}
}

func (r *logIORun) failure(t *testing.T, err error, driver bool, progress uint64) *journal.LogFailedError {
	t.Helper()
	in := r.applied[r.failed-1]
	l := logIOFailure(err, in.ID, r.disk.cause)
	op := "write"
	if r.fault == "flush" {
		op = "flush"
	}
	if l == nil || l.Err.Error() != op+": "+r.disk.cause.Error() || errors.As(err, new(*refusalError)) {
		t.Fatalf("wrong recording cause for %s: %v", in.ID, err)
	}
	if !logIOProgress(err, progress) {
		var got *transport.SequencedError
		if errors.As(err, &got) && got != nil {
			t.Fatalf("wrong sequence wrapper for %s: got %d, want %d (zero means absent)", in.ID, got.Sequence, progress)
		}
		t.Fatalf("missing sequence %d for %s: %v", progress, in.ID, err)
	}
	var fatal *event.ProcessingFailedError
	result := r.probe.results[r.failed-1]
	if r.diagnostic != "" {
		if !errors.As(err, &fatal) || fatal != r.checkCause(t, result.err) || !errors.Is(err, result.cause) {
			t.Fatalf("lost original fatal cause for %s: %v", in.ID, err)
		}
	} else if errors.As(err, &fatal) {
		t.Fatal("unexpected fatal handler error")
	}
	if !driver {
		return l
	}
	var failed *recordingFailed
	if !errors.As(err, &failed) || logIOFailure(failed, in.ID, r.disk.cause) != l {
		t.Fatalf("missing recordingFailed: %v", err)
	}
	saysOnlyRecordingFailed(t, "recording failure", err)
	if err.Error() != failed.Error() {
		t.Fatalf("extra text around recording failure: %v", err)
	}
	text := failed.Error()
	if !strings.Contains(text, in.ID) || !strings.Contains(text, l.Err.Error()) || fatal != nil && !strings.Contains(text, fatal.Error()) {
		t.Fatalf("incomplete diagnostic %s", text)
	}
	var named *namedRecording
	if in.ID == r.last().ID {
		if errors.As(err, &named) {
			t.Fatal("named an adapter recording as a prelude")
		}
	} else {
		what := "Flex input " + in.ID
		if in.Type == event.KillSwitchEventType {
			what = "operator record " + r.ops[in.Sequence-3].FileName()
		}
		if !errors.As(failed, &named) || named.what != what || !strings.Contains(text, what) {
			t.Fatalf("missing %s in %s", what, text)
		}
	}
	return l
}
