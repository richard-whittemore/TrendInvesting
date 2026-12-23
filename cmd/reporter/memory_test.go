package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// fileSyncer is a log file the durable log writer can sync.
type fileSyncer struct{ *bufio.Writer }

func (fileSyncer) Sync() error { return nil }

// writeLargeDurableLog writes the halted run as a durable log with warmUp
// synthetic warm-up inputs before it, each padded to about padBytes, as a
// long-running engine's log is mostly its warm-up inputs. It returns the
// log's path and size.
func writeLargeDurableLog(t *testing.T, dir string, warmUp, padBytes int) (path string, size int64) {
	t.Helper()
	path = filepath.Join(dir, "joint.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	log, err := journal.CreateLog(fileSyncer{w}, journal.NewLogHeader("h", "v"))
	if err != nil {
		t.Fatal(err)
	}
	halted := haltedEntries(t)
	seq := uint64(0)
	next := func(e event.Envelope) event.Envelope {
		seq++
		e.Sequence = seq
		return e
	}
	if err := log.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: next(halted[0].Envelope)}}); err != nil {
		t.Fatal(err)
	}
	pad := strings.Repeat("x", padBytes)
	for i := 0; i < warmUp; i++ {
		at := t0.Add(-time.Duration(warmUp-i) * time.Minute)
		payload := map[string]any{"instrument_id": "SPY", "filler": pad}
		e := envelope(t, 0, "test.warm-up.input", 1, fmt.Sprintf("warm-%d", i), at, payload)
		if err := log.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: next(e)}}); err != nil {
			t.Fatal(err)
		}
	}
	var group []journal.Entry
	for _, e := range halted[1:] {
		if e.Kind == journal.KindInput && len(group) > 0 {
			if err := log.Append(group); err != nil {
				t.Fatal(err)
			}
			group = nil
		}
		group = append(group, journal.Entry{Kind: e.Kind, Envelope: next(e.Envelope)})
	}
	if err := log.Append(group); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, info.Size()
}

// peakHeap runs f with the collector set to keep the heap close to its live
// data, sampling the heap's size every millisecond, and returns the largest
// sample above the heap's size before f began.
func peakHeap(t *testing.T, f func()) uint64 {
	t.Helper()
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	sample := func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if m.HeapAlloc > peak.Load() {
			peak.Store(m.HeapAlloc)
		}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				sample()
			}
		}
	}()
	f()
	sample()
	close(stop)
	<-done
	if peak.Load() < base.HeapAlloc {
		return 0
	}
	return peak.Load() - base.HeapAlloc
}

// TestReadJournalMemoryIsBoundedByTheRecordsKept pins the reporter's memory
// over a long run's log: the log is read as a stream and recovered once, so
// the heap holds the run's records and never a copy of the whole file or a
// second recovery of it. A 2 GB server has no room for a reporter that holds
// several copies of a tens-of-megabytes log at once.
func TestReadJournalMemoryIsBoundedByTheRecordsKept(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a large log")
	}
	path, size := writeLargeDurableLog(t, t.TempDir(), 12000, 2000)
	if size < 20<<20 {
		t.Fatalf("the synthetic log is %d bytes, want at least 20 MiB", size)
	}
	var (
		envelopes []event.Envelope
		account   string
		alerts    []report.Alert
		err       error
	)
	peak := peakHeap(t, func() {
		_, envelopes, account, alerts, err = readJournal(path, "boost", t0.Add(time.Hour), time.Minute, map[string]bool{})
	})
	if err != nil {
		t.Fatal(err)
	}
	if account != "joint" || len(envelopes) != 12005 || len(alerts) == 0 {
		t.Fatalf("account %q, %d envelopes, %d alerts: the log was not read whole", account, len(envelopes), len(alerts))
	}
	t.Logf("log %d bytes, peak heap %d bytes (%.2fx)", size, peak, float64(peak)/float64(size))
	if ceiling := uint64(size) * 2; peak > ceiling {
		t.Fatalf("reading a %d-byte log peaked at %d bytes of heap, over the ceiling of %d (twice the log)", size, peak, ceiling)
	}
}

// TestReadJournalReportsAReadFaultAsARead keeps a disk fault part-way
// through the current log a refusal that says the journal could not be
// read, never one that says the log does not verify, and keeps the host's
// path out of it, as an earlier run's log read does (recoverLogFile).
func TestReadJournalReportsAReadFaultAsARead(t *testing.T) {
	path, size := writeLargeDurableLog(t, t.TempDir(), 100, 2000)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Past the first line's peek, so the fault reaches the streaming recovery.
	cut := int(size) * 3 / 4
	if cut <= 64<<10 {
		t.Fatalf("the synthetic log is %d bytes, too short to fault past the peek", size)
	}
	const hostPath = "/var/lib/host-only/joint.log"
	cause := errors.New("input/output error")
	pathErr := &fs.PathError{Op: "read", Path: hostPath, Err: cause}
	was := openJournal
	t.Cleanup(func() { openJournal = was })
	// Only a bare io.EOF is the end of the file (the io.Reader contract), so a
	// path fault joined beside io.EOF is reported as the same read fault.
	for name, fault := range map[string]error{
		"a path fault":                 pathErr,
		"a path fault joined with EOF": errors.Join(io.EOF, pathErr),
	} {
		openJournal = func(string) (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(bytes.NewReader(data[:cut]), &failingRead{fault})), nil
		}
		_, _, _, _, err = readJournal(path, "boost", t0.Add(time.Hour), time.Minute, map[string]bool{})
		if err == nil {
			t.Fatalf("%s: a log that could not be read whole was accepted", name)
		}
		if !errors.Is(err, cause) || !strings.Contains(err.Error(), "reporter: read journal") {
			t.Fatalf("%s: error %q, want a read fault naming %q", name, err, cause)
		}
		if strings.Contains(err.Error(), "does not verify") {
			t.Fatalf("%s: error %q reports a read fault as a log that does not verify", name, err)
		}
		if strings.Contains(err.Error(), hostPath) {
			t.Fatalf("%s: error %q names the host's path", name, err)
		}
	}
}

func TestStrippingAPathNeverTurnsAFaultIntoBareEOF(t *testing.T) {
	const path = "/var/lib/host-only/joint.log"
	end := &fs.PathError{Op: "read", Path: path, Err: io.EOF}
	disk := errors.New("disk fault")
	for name, fault := range map[string]error{
		"path wraps EOF":                end,
		"path wraps EOF beside a fault": errors.Join(end, disk),
		"wrapped join":                  fmt.Errorf("read: %w", errors.Join(end, disk)),
		"both faults name a path":       errors.Join(end, &fs.PathError{Op: "read", Path: path, Err: disk}),
	} {
		read := &faultRecorder{r: pathlessReader{&failingRead{fault}}}
		_, err := read.Read(make([]byte, 1))
		if read.fault == nil || !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), path) {
			t.Errorf("%s: Read = %v, recorded %v, want a path-free read fault", name, err, read.fault)
		}
		if errors.Is(fault, disk) && (!errors.Is(err, disk) || !strings.Contains(err.Error(), disk.Error())) {
			t.Errorf("%s: lost the disk fault in %v", name, err)
		}
	}
}

// emptyJoin is a multi-error with no causes, which Go's error contract
// allows.
type emptyJoin struct{}

func (emptyJoin) Error() string   { return "no causes" }
func (emptyJoin) Unwrap() []error { return nil }

func TestStrippingAPathKeepsAFaultWithNoCauses(t *testing.T) {
	const path = "/var/lib/host-only/joint.log"
	for name, fault := range map[string]error{
		"empty multi-error": &fs.PathError{Op: "read", Path: path, Err: emptyJoin{}},
		"no cause":          &fs.PathError{Op: "read", Path: path, Err: nil},
	} {
		err := withoutPath(fault)
		if err == nil || strings.Contains(err.Error(), path) {
			t.Fatalf("%s: withoutPath = %v, want a non-nil path-free fault", name, err)
		}
		if !errors.Is(err, errNoStatedCause) {
			t.Errorf("%s: withoutPath = %v, want it to say the read failed with no stated cause", name, err)
		}
		read := &faultRecorder{r: pathlessReader{&failingRead{fault}}}
		if _, err := read.Read(make([]byte, 1)); err == nil || read.fault == nil {
			t.Fatalf("%s: Read = %v, recorded %v, want a read fault", name, err, read.fault)
		}
	}
}

// failingRead fails every read with err.
type failingRead struct{ err error }

func (f *failingRead) Read([]byte) (int, error) { return 0, f.err }
