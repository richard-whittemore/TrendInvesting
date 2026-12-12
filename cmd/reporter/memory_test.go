package main

import (
	"bufio"
	"fmt"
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
