package journalquery_test

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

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
