package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// faultyFile gives the first left bytes of a file and then a fault that
// names the file's path.
type faultyFile struct {
	f    *os.File
	left int
	// joined has the fault joined beside io.EOF.
	joined bool
	stall  bool
	empty  int
}

func (f *faultyFile) Read(p []byte) (int, error) {
	if f.left == 0 {
		if f.stall {
			if f.empty == 100 {
				return 0, io.EOF
			}
			f.empty++
			return 0, nil
		}
		fault := error(&fs.PathError{Op: "read", Path: f.f.Name(), Err: errors.New("input/output error")})
		if f.joined {
			fault = errors.Join(io.EOF, fault)
		}
		return 0, fault
	}
	n, err := f.f.Read(p[:min(len(p), f.left)])
	f.left -= n
	return n, err
}

func (f *faultyFile) Close() error { return f.f.Close() }

// currentLogSources are the two ways the page is given a current log: a fixed
// journal, opened once a request, and an engine directory, whose logs' starts
// are read first to find the current run. opens is how many times a first
// request opens the log before reading it as the current one.
func currentLogSources(path string) map[string]struct {
	src   source
	opens int
} {
	return map[string]struct {
		src   source
		opens int
	}{
		"fixed journal":    {source{journals: []string{path}}, 0},
		"engine directory": {source{dirs: []string{filepath.Dir(path)}}, 1},
	}
}

// TestTheCurrentLogIsStreamedNeverReadWhole: the current log is recovered as
// it streams on every request, so the page's memory follows the records it
// keeps and never holds the file beside them (docs/manual/
// alerts-and-dashboard.md, "Running the dashboard").
func TestTheCurrentLogIsStreamedNeverReadWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run1.log")
	writeRun(t, filepath.Dir(path), "run1.log", approval("", ""), 0, at(1), halted(t, 2))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range currentLogSources(path) {
		t.Run(name, func(t *testing.T) {
			c := newCounted()
			h := newHandlerCached(tc.src, "SPY", newLogCache(c.readFile, c.open))
			for range 2 {
				c.reset()
				if got := summaryOf(t, h); got.Summary.EngineState != "halted" {
					t.Fatalf("the page does not show the current run: %+v", got.Summary)
				}
				if len(c.whole) != 0 {
					t.Fatalf("read whole %v, want no log", c.whole)
				}
				if c.bytes["run1.log"] < int(info.Size()) {
					t.Fatalf("streamed %d of the log's %d bytes", c.bytes["run1.log"], info.Size())
				}
			}
		})
	}
}

// TestACurrentLogWhoseReadFailsPartWayIsUnavailable: a fault while the log is
// read is a log that cannot be read, never one that does not verify, and
// never a page of the records read before it. The answer names no path. The
// log is longer than the loader's first look at it (journalquery.LoadFrom), so
// the later faults fall while its records are being recovered.
func TestACurrentLogWhoseReadFailsPartWayIsUnavailable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run1.log")
	var extra []journal.Entry
	for i := range 300 {
		extra = append(extra, input(t, 0, at(1), event.KillSwitchEventType, event.KillSwitchSchemaVersion, fmt.Sprintf("ks:%d", i), event.KillSwitchPayload{AccountID: "joint", AsOf: at(1), Operator: "owner"}))
	}
	writeRun(t, filepath.Dir(path), "run1.log", approval("", ""), 0, at(1), append(extra, halted(t, 2))...)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 100<<10 {
		t.Fatalf("the log is %d bytes, too short for a fault past the loader's first look", len(raw))
	}
	committed := strings.LastIndex(strings.TrimRight(string(raw), "\n"), "\n") + 1
	for name, tc := range currentLogSources(path) {
		for cut, left := range map[string]int{"at once": 0, "inside a record": committed - 20, "between records": committed, "at the end, joined with io.EOF": len(raw), "stall": len(raw)} {
			t.Run(name+", "+cut, func(t *testing.T) {
				opened := 0
				logs := newLogCache(os.ReadFile, func(p string) (io.ReadCloser, error) {
					f, err := os.Open(p)
					opened++
					if err != nil || opened <= tc.opens {
						return f, err
					}
					// Only a bare io.EOF is the end of the file (the io.Reader
					// contract): a fault joined beside it is a read fault.
					return &faultyFile{f: f, left: left, joined: left == len(raw), stall: cut == "stall"}, nil
				})
				h := newHandlerCached(tc.src, "SPY", logs)
				body := get(h, http.MethodGet, "/api/summary.json").Body.String()
				if opened != tc.opens+1 {
					t.Fatalf("opened the log %d times, want %d", opened, tc.opens+1)
				}
				if !strings.Contains(body, "journal unavailable") || strings.Contains(body, "halted") || strings.Contains(body, filepath.Dir(path)) {
					t.Fatalf("body %q, want only that the journal is unavailable", body)
				}
			})
		}
	}
}

func TestTheNextRequestRetriesAFailedLogStartOnAnUnchangedFile(t *testing.T) {
	dir := t.TempDir()
	writeRun(t, dir, "run1.log", approval("", ""), 0, at(1), halted(t, 2))
	first := true
	logs := newLogCache(os.ReadFile, func(path string) (io.ReadCloser, error) {
		f, err := os.Open(path)
		if err != nil || !first {
			return f, err
		}
		first = false
		return &faultyFile{f: f, joined: true}, nil
	})
	h := newHandlerCached(source{dirs: []string{dir}}, "SPY", logs)
	if got := summaryOf(t, h); !strings.Contains(got.Message, "journal unavailable") {
		t.Fatalf("failed prefix read should make the journal unavailable, got %q", got.Message)
	}
	if got := summaryOf(t, h); got.Summary.EngineState != "halted" {
		t.Fatalf("next request got state %q, message %q", got.Summary.EngineState, got.Message)
	}
}

// TestACurrentLogsDamageIsShownForWhatItIs: a torn last write is dropped and
// the committed records shown (ADR 0027), a log whose fingerprints fail does
// not verify, and a missing one is unavailable.
func TestACurrentLogsDamageIsShownForWhatItIs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run1.log")
	writeRun(t, filepath.Dir(path), "run1.log", approval("", ""), 0, at(1), halted(t, 2))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	h := newHandlerFor([]string{path}, nil)
	whole := summaryOf(t, h)
	write := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Time{}, at(1)); err != nil {
			t.Fatal(err)
		}
	}
	write(append(append([]byte{}, raw...), raw[:40]...))
	if got := summaryOf(t, h); !reflect.DeepEqual(got, whole) {
		t.Errorf("with a torn last write the page shows %+v, want %+v", got, whole)
	}
	damaged := append([]byte{}, raw...)
	damaged[len(damaged)-40] ^= 0xff
	write(damaged)
	if rec := get(h, http.MethodGet, "/"); rec.Code != http.StatusInternalServerError || strings.TrimSpace(rec.Body.String()) != "journal does not verify" {
		t.Errorf("damaged: status %d body %q", rec.Code, rec.Body)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if rec := get(h, http.MethodGet, "/"); rec.Code != http.StatusInternalServerError || strings.TrimSpace(rec.Body.String()) != "journal unavailable" {
		t.Errorf("missing: status %d body %q", rec.Code, rec.Body)
	}
}

// TestAFaultJoinedWithTheEndIsAReadFault: only a bare io.EOF is the end of the
// file (the io.Reader contract), so the page's reader takes a fault joined
// beside io.EOF for a read fault, and the log is unavailable, never one that
// does not verify.
func TestAFaultJoinedWithTheEndIsAReadFault(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		faulted bool
	}{
		"a bare io.EOF":         {io.EOF, false},
		"a fault joined beside": {errors.Join(io.EOF, errors.New("input/output error")), true},
	} {
		read := &faultRecorder{r: iotest.ErrReader(tc.err)}
		if _, err := read.Read(make([]byte, 1)); !errors.Is(err, tc.err) {
			t.Fatalf("%s: Read() = %v, want it passed through", name, err)
		}
		if read.faulted != tc.faulted {
			t.Fatalf("%s: faulted = %t, want %t", name, read.faulted, tc.faulted)
		}
	}
}
