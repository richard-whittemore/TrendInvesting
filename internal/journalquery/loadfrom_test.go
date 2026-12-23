package journalquery_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// TestLoadFromIsLoadOfTheSameBytes pins that reading a file as a stream
// returns exactly what Load returns for its bytes, and refuses exactly what
// Load refuses: a committed log, a torn log, a damaged log, an end-of-run
// journal, an empty file, and a first line longer than the stream's peek.
func TestLoadFromIsLoadOfTheSameBytes(t *testing.T) {
	committed := buildLog(t, false, durableRecs()...)
	damaged := bytes.Replace(committed, []byte(`"quantity":5`), []byte(`"quantity":6`), 1)
	long := append([]byte(`{"pad":"`+strings.Repeat("x", 70<<10)+`","log_version":1}`+"\n"), committed...)
	cases := map[string][]byte{
		"committed log":   committed,
		"torn log":        buildLog(t, true, durableRecs()...),
		"damaged log":     damaged,
		"journal":         build(t, durableRecs()...),
		"empty":           nil,
		"long first line": long,
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			want, wantErr := journalquery.Load("run.log", data)
			// A one-byte reader makes every read short, as a file being
			// appended to can.
			got, gotErr := journalquery.LoadFrom("run.log", iotest.OneByteReader(bytes.NewReader(data)))
			if (wantErr == nil) != (gotErr == nil) || (wantErr != nil && wantErr.Error() != gotErr.Error()) {
				t.Fatalf("LoadFrom error %v, Load error %v", gotErr, wantErr)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("LoadFrom = %+v, Load = %+v", got, want)
			}
		})
	}
}

// TestLoadFromRefusesAFileThatCannotBeRead keeps a read fault a refusal,
// never a partial result.
func TestLoadFromRefusesAFileThatCannotBeRead(t *testing.T) {
	fault := errors.New("disk fault")
	committed := buildLog(t, false, durableRecs()...)
	// A first line past the peek is read whole, so its fault comes after it.
	long := []byte(`{"pad":"` + strings.Repeat("x", 70<<10) + `"}` + "\n")
	for _, r := range []struct {
		name string
		data []byte
	}{{"at the start", nil}, {"after the header", committed[:200]}, {"after the peek", long}} {
		t.Run(r.name, func(t *testing.T) {
			reader := ioMultiFault(r.data, fault)
			if _, err := journalquery.LoadFrom("run.log", reader); !errors.Is(err, fault) {
				t.Fatalf("LoadFrom of a failing reader = %v, want the read fault", err)
			}
		})
	}
}

func TestLoadFromNamesThePathOnceOnReadFailure(t *testing.T) {
	fault := errors.New("disk fault")
	pathErr := &fs.PathError{Op: "read", Path: "run.log", Err: fault}
	// Cross the header peek during a read of either kind of file.
	long := bytes.Repeat([]byte("x"), 70<<10)
	for _, tc := range []struct {
		name   string
		prefix []byte
		want   string
	}{
		{"peek", nil, "run.log: read: disk fault"},
		{"whole file", long, "run.log: read: disk fault"},
		{"durable log", append(buildLog(t, false), long...), "run.log: refused, the durable log cannot be read: disk fault"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := journalquery.LoadFrom(pathErr.Path, ioMultiFault(tc.prefix, pathErr))
			var got *fs.PathError
			if !errors.Is(err, fault) || !errors.As(err, &got) || got != pathErr {
				t.Fatalf("LoadFrom lost the path error or its cause: %v", err)
			}
			if err.Error() != tc.want {
				t.Fatalf("LoadFrom error = %q, want %q", err, tc.want)
			}
		})
	}
}

// TestLoadFromKeepsReadContextItCannotShorten shortens only a read error
// whose message is a read path error naming the file given: any other
// context, another operation or a different path stays in the refusal whole.
func TestLoadFromKeepsReadContextItCannotShorten(t *testing.T) {
	fault := errors.New("disk fault")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"joined", errors.Join(errors.New("checksum fault"), &fs.PathError{Op: "read", Path: "run.log", Err: fault}),
			"run.log: read: checksum fault\nread run.log: disk fault"},
		{"wrapped", fmt.Errorf("mount lost: %w", &fs.PathError{Op: "read", Path: "run.log", Err: fault}),
			"run.log: read: mount lost: read run.log: disk fault"},
		// A wrapper that adds no text has the path error's message: shortening
		// it drops only the repeated operation and path.
		{"transparent wrap", fmt.Errorf("%w", &fs.PathError{Op: "read", Path: "run.log", Err: fault}),
			"run.log: read: disk fault"},
		{"single join", errors.Join(&fs.PathError{Op: "read", Path: "run.log", Err: fault}),
			"run.log: read: disk fault"},
		{"other operation", &fs.PathError{Op: "seek", Path: "run.log", Err: fault},
			"run.log: read: seek run.log: disk fault"},
		{"other path", &fs.PathError{Op: "read", Path: "/mnt/other.log", Err: fault},
			"run.log: read: read /mnt/other.log: disk fault"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := journalquery.LoadFrom("run.log", ioMultiFault(nil, tc.err))
			if err == nil || err.Error() != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("LoadFrom error = %v, want %q wrapping the read error", err, tc.want)
			}
		})
	}
}

// ioMultiFault reads prefix, then fails with fault.
func ioMultiFault(prefix []byte, fault error) *faultReader {
	return &faultReader{rest: prefix, fault: fault}
}

type faultReader struct {
	rest  []byte
	fault error
}

func (f *faultReader) Read(p []byte) (int, error) {
	if len(f.rest) == 0 {
		return 0, f.fault
	}
	n := copy(p, f.rest)
	f.rest = f.rest[n:]
	return n, nil
}

// TestAReadFaultInADurableLogIsNotReportedAsDamage keeps inaccessible
// evidence apart from damaged evidence: a fault after the header of a
// durable log says the log cannot be read, never that it does not verify
// (docs/manual/journal-query.md, "What can go wrong, and what the tool does").
func TestAReadFaultInADurableLogIsNotReportedAsDamage(t *testing.T) {
	fault := errors.New("disk fault")
	// A log longer than the stream's peek, so the fault comes after the
	// log has been recognised as a durable log and recovery has begun.
	var recs []rec
	for len(buildLog(t, false, recs...)) < 80<<10 {
		recs = append(recs, durableRecs()...)
	}
	committed := buildLog(t, false, recs...)
	if _, err := journalquery.LoadFrom("run.log", bytes.NewReader(committed)); err != nil {
		t.Fatalf("the whole log is refused: %v", err)
	}
	_, err := journalquery.LoadFrom("run.log", ioMultiFault(committed[:72<<10], fault))
	var readErr *journal.LogReadError
	if !errors.As(err, &readErr) || !errors.Is(err, fault) || strings.Contains(err.Error(), "does not verify") || !strings.Contains(err.Error(), "cannot be read: disk fault") {
		t.Fatalf("LoadFrom of a durable log failing after its header = %v, want a read refusal naming the fault", err)
	}
}

// TestAReadFaultAfterAWholeDurableLogIsRefused: a fault in place of the end
// of the file is never read as the end of the log, so the log is refused,
// never reported from what was read (ADR 0027). A log longer than the
// stream's peek reaches durable-log recovery, which reports the fault as a
// read fault, never as a log that does not verify.
func TestAReadFaultAfterAWholeDurableLogIsRefused(t *testing.T) {
	fault := errors.New("disk fault")
	committed := buildLog(t, false, durableRecs()...)
	var recs []rec
	for len(buildLog(t, false, recs...)) < 80<<10 {
		recs = append(recs, durableRecs()...)
	}
	long := buildLog(t, false, recs...)
	for name, r := range map[string]io.Reader{
		"after the whole log": ioMultiFault(committed, fault),
		"one byte at a time":  iotest.OneByteReader(ioMultiFault(committed, fault)),
		"after a long log":    ioMultiFault(long, fault),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := journalquery.LoadFrom("run.log", r); !errors.Is(err, fault) {
				t.Fatalf("LoadFrom = %v, want the read fault", err)
			}
		})
	}
	_, err := journalquery.LoadFrom("run.log", ioMultiFault(long, fault))
	if !errors.Is(err, fault) || strings.Contains(err.Error(), "does not verify") || !strings.Contains(err.Error(), "durable log cannot be read: disk fault") {
		t.Fatalf("LoadFrom of a long durable log failing at its end = %v, want a read refusal naming the fault", err)
	}
}

// TestAReadFaultJoinedWithTheEndOfTheFileIsRefused: only a bare io.EOF is the
// end of the file (the io.Reader contract); a read error that merely wraps
// io.EOF beside a fault is a read fault, so the file is refused with an empty
// Journal, never reported from what was read (docs/manual/journal-query.md,
// "What can go wrong, and what the tool does").
func TestAReadFaultJoinedWithTheEndOfTheFileIsRefused(t *testing.T) {
	fault := errors.New("disk fault")
	pathErr := &fs.PathError{Op: "read", Path: "run.log", Err: fault}
	joined := errors.Join(io.EOF, pathErr)
	// A snapshot input gives an end-of-run journal its span.
	first := snap(at(time.March, 2))
	journalRecs := []rec{first}
	var logRecs []rec
	for len(build(t, journalRecs...)) < 80<<10 {
		journalRecs = append(journalRecs, durableRecs()...)
	}
	for len(buildLog(t, false, logRecs...)) < 80<<10 {
		logRecs = append(logRecs, durableRecs()...)
	}
	long := buildLog(t, false, logRecs...)
	for _, tc := range []struct {
		name   string
		data   []byte
		joined error
		// says is what the refusal says of the file: that it cannot be read,
		// never that it does not verify.
		says string
	}{
		// A journal shorter than the peek meets the fault during the peek.
		{"during the peek", build(t, append([]rec{first}, durableRecs()...)...), joined, "run.log: read: "},
		// A journal longer than the peek meets it during the whole-file read.
		{"during the whole-file read", build(t, journalRecs...), joined, "run.log: read: "},
		// A log longer than the peek meets it after recovery has begun.
		{"after a durable log has started streaming", long, joined, "refused, the durable log cannot be read"},
		// bufio.ErrBufferFull, the sentinel a long line is read past, joined
		// beside the fault does not hide it either.
		{"joined with bufio.ErrBufferFull while streaming", long, errors.Join(io.EOF, bufio.ErrBufferFull, pathErr), "refused, the durable log cannot be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := journalquery.LoadFrom("run.log", bytes.NewReader(tc.data)); err != nil {
				t.Fatalf("the whole file is refused: %v", err)
			}
			got, err := journalquery.LoadFrom("run.log", &joinedEOFReader{rest: tc.data, joined: tc.joined})
			if !errors.Is(err, fault) || !errors.Is(err, pathErr) {
				t.Fatalf("LoadFrom = %v, want a refusal naming the read fault", err)
			}
			if !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), "does not verify") {
				t.Fatalf("LoadFrom = %v, want a refusal saying %q, never that the file does not verify", err, tc.says)
			}
			if !reflect.DeepEqual(got, journalquery.Journal{}) {
				t.Fatalf("LoadFrom refused with %+v, want an empty Journal", got)
			}
		})
	}
}

func TestAReadFaultWithAnInvalidLineAfterThePeekTakesPrecedence(t *testing.T) {
	prefix := buildLog(t, false, slices.Repeat(durableRecs(), 50)...)
	if len(prefix) <= 64<<10 {
		t.Fatal("log too short to fault after the peek")
	}
	if _, err := journalquery.LoadFrom("run.log", bytes.NewReader(prefix)); err != nil {
		t.Fatalf("invalid prefix: %v", err)
	}
	disk := errors.New("disk fault")
	r := &joinedEOFReader{rest: prefix, final: []byte("invalid\n"), joined: errors.Join(io.EOF, disk)}
	got, err := journalquery.LoadFrom("run.log", r)
	var readErr *journal.LogReadError
	if !errors.As(err, &readErr) || !errors.Is(err, disk) || !strings.Contains(err.Error(), "cannot be read") || strings.Contains(err.Error(), "does not verify") {
		t.Fatalf("want a read refusal naming the disk fault, got %v", err)
	}
	if !reflect.DeepEqual(got, journalquery.Journal{}) {
		t.Fatal("LoadFrom returned a partial journal")
	}
}

// joinedEOFReader reads rest, then returns final with joined once, then a bare io.EOF,
// so a reader that took joined for the end would find nothing more to read.
type joinedEOFReader struct {
	rest   []byte
	final  []byte
	joined error
	done   bool
}

func (r *joinedEOFReader) Read(p []byte) (int, error) {
	if len(r.rest) > 0 {
		n := copy(p, r.rest)
		r.rest = r.rest[n:]
		return n, nil
	}
	if !r.done {
		r.done = true
		return copy(p, r.final), r.joined
	}
	return 0, io.EOF
}

// TestAReadThatMakesNoProgressIsRefused: a reader that returns neither bytes
// nor an error, read after read, is refused with
// io.ErrNoProgress; only a bare io.EOF is the end of the file, so the file is
// refused with an empty Journal (docs/manual/journal-query.md, "What can go
// wrong, and what the tool does").
func TestAReadThatMakesNoProgressIsRefused(t *testing.T) {
	short := build(t, append([]rec{snap(at(time.March, 2))}, durableRecs()...)...)
	recs := slices.Repeat(durableRecs(), 50)
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"peek", short, "run.log: read:"},
		{"whole journal", build(t, recs...), "run.log: read:"},
		{"streaming log", buildLog(t, false, recs...), "durable log cannot be read:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name != "peek" && len(tc.data) <= 64<<10 {
				t.Fatal("file too short to stall after the peek")
			}
			r := io.MultiReader(&stallingReader{empty: 99}, &stallingReader{rest: tc.data, empty: 99})
			if _, err := journalquery.LoadFrom("run.log", r); err != nil {
				t.Fatalf("the whole file with progress between short stalls is refused: %v", err)
			}
			got, err := journalquery.LoadFrom("run.log", &stallingReader{rest: tc.data, empty: 100})
			if !errors.Is(err, io.ErrNoProgress) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "does not verify") {
				t.Fatalf("LoadFrom = %v, want a read refusal naming io.ErrNoProgress", err)
			}
			if !reflect.DeepEqual(got, journalquery.Journal{}) {
				t.Fatal("LoadFrom returned a partial journal")
			}
		})
	}
}

// stallingReader reads rest, then returns (0, nil) empty times, then a bare
// io.EOF.
type stallingReader struct {
	rest  []byte
	empty int
}

func (r *stallingReader) Read(p []byte) (int, error) {
	if len(r.rest) > 0 {
		n := copy(p, r.rest)
		r.rest = r.rest[n:]
		return n, nil
	}
	if r.empty > 0 {
		r.empty--
		return 0, nil
	}
	return 0, io.EOF
}
