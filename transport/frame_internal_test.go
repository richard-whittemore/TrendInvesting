package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// The reader's internal buffer is 64 KiB, so an over-long line must exceed
// that to exercise the multi-read resynchronisation path at all.
const beyondReadBuffer = 70 * 1024

func TestNextResynchronisesAfterAnOversizedFrame(t *testing.T) {
	t.Parallel()
	stream := strings.Repeat("A", beyondReadBuffer) + "\n" + `{"ok":true}` + "\n"
	reader := newFrameReader(strings.NewReader(stream), 1024)

	if _, err := reader.next(); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("first frame: err = %v, want ErrFrameTooLarge", err)
	}
	frame, err := reader.next()
	if err != nil {
		t.Fatalf("second frame: %v", err)
	}
	if string(frame) != `{"ok":true}` {
		t.Errorf("second frame = %q, want the frame after the oversized one", frame)
	}
}

func TestNextGivesUpWhenAnOversizedFrameExceedsTheDrainBudget(t *testing.T) {
	t.Parallel()
	// maxDrainRatio * 1024 is far below the length of this line, so the reader
	// must abandon the stream rather than discard unbounded input.
	stream := strings.Repeat("A", 200*1024) + "\n"
	reader := newFrameReader(strings.NewReader(stream), 1024)

	if _, err := reader.next(); !errors.Is(err, errUnsynchronised) {
		t.Fatalf("err = %v, want errUnsynchronised", err)
	}
}

func TestNextReportsAFrameTruncatedByAClosedPeer(t *testing.T) {
	t.Parallel()
	reader := newFrameReader(strings.NewReader(`{"partial":`), DefaultMaxFrameBytes)
	if _, err := reader.next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestNextReportsACleanEndOfStream(t *testing.T) {
	t.Parallel()
	reader := newFrameReader(strings.NewReader(""), DefaultMaxFrameBytes)
	if _, err := reader.next(); !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want io.EOF", err)
	}
}

func TestNextReportsAPeerLostDuringAnOversizedFrame(t *testing.T) {
	t.Parallel()
	// No terminating newline: the oversized frame is also truncated.
	reader := newFrameReader(strings.NewReader(strings.Repeat("A", beyondReadBuffer)), 1024)
	if _, err := reader.next(); !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want io.EOF", err)
	}
}

// The 1 MiB frame limit (ADR 0014 point 6) applies to the whole reply,
// including the newline written by writeFrame.
func TestRefusalReplyAtFrameLimit(t *testing.T) {
	t.Parallel()
	const limit = 1 << 20
	reply := errorResponse(CodeDeciderFailed, "", "broker:synthetic")
	base, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	reply.Error.Message = strings.Repeat("a", limit-len(base)-1)
	var sink strings.Builder
	if err := writeFrame(&sink, reply, DefaultMaxFrameBytes); err != nil {
		t.Fatalf("reply at limit: %v", err)
	}
	if sink.Len() != limit || !strings.HasSuffix(sink.String(), "\n") {
		t.Fatalf("want %d bytes including LF, got %d", limit, sink.Len())
	}

	sink.Reset()
	reply.Error.Message += "a"
	err = writeFrame(&sink, reply, DefaultMaxFrameBytes)
	if !errors.Is(err, ErrFrameTooLarge) || sink.Len() != 0 {
		t.Fatalf("reply one byte over limit: wrote %d bytes, error %v", sink.Len(), err)
	}
}

func TestWriteFrameRefusesAFrameOverTheLimit(t *testing.T) {
	t.Parallel()
	var sink strings.Builder
	err := writeFrame(&sink, strings.Repeat("A", 2048), 1024)
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("err = %v, want ErrFrameTooLarge", err)
	}
	if sink.Len() != 0 {
		t.Errorf("wrote %d bytes; an over-limit frame must not reach the wire", sink.Len())
	}
}

func TestProtocolErrorNamesItsCode(t *testing.T) {
	t.Parallel()
	err := &ProtocolError{Code: CodeTimeout, Message: "took too long"}
	if got, want := err.Error(), "transport: timeout: took too long"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// internalTestTimeout bounds the waits in this file. It is separate from the
// external test package's constant only because the two cannot see each other.
const internalTestTimeout = 10 * time.Second

// TestServeContextReportsAnAcceptFailure pins the case where the listener
// fails while the context is still live.
//
// The test reaches for the unexported listener rather than adding a hook to
// production code: closing it is the smallest way to make Accept fail without
// also marking the server closed, which is what Server.Close would do.
func TestServeContextReportsAnAcceptFailure(t *testing.T) {
	t.Parallel()
	root, ok := os.LookupEnv("TI_TEST_SOCKET_DIR")
	if !ok || root == "" { // set but empty is unset
		root = "/tmp"
	}
	dir, err := os.MkdirTemp(root, "ti-")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	decide := func(_ context.Context, bar event.Envelope) (event.Envelope, error) {
		return bar, nil
	}
	server, err := Listen(filepath.Join(dir, "s.sock"), decide, ServerConfig{})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	// Deliberately never cancelled: the accept failure alone must end the call.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	served := make(chan error, 1)
	go func() { served <- server.ServeContext(ctx) }()

	if err := server.listener.Close(); err != nil {
		t.Fatalf("close the listener out from under the server: %v", err)
	}

	select {
	case err := <-served:
		if err == nil {
			t.Fatal("ServeContext returned nil; the accept failure must be reported")
		}
		if !strings.Contains(err.Error(), "accept") {
			t.Errorf("err = %v, want it to name the accept failure", err)
		}
	case <-time.After(internalTestTimeout):
		t.Fatal("ServeContext never returned: its watcher is still waiting on a context that was never cancelled")
	}
}

// Cross-check against Go's own string decoding and field matching, independently
// of how the request reader compares names (docs/manual/engine.md, "What it is").
func TestFrameKeyComparisonMatchesEqualFold(t *testing.T) {
	prefix := strings.Repeat("a", 500000)
	for _, tc := range []struct{ name, a, b string }{
		{"empty", "", ""},
		{"prefix", "x", "xy"},
		{"Kelvin", "k", "K"},
		{"long s", `\u017f`, "S"},
		{"final sigma", "ς", "σ"},
		{"capital sigma", "Σ", "ς"},
		{"sharp s", "ß", "ss"},
		{"combining", "é", `e\u0301`},
		{"NUL", `\u0000a`, `\u0000A`},
		{"NUL vs end", "x", `x\u0000`},
		{"after NUL", `\u0000a`, `\u0000b`},
		{"controls", `\b\f\n\r\t\/\\\"`, `\u0008\u000c\u000a\u000d\u0009/\u005c\u0022`},
		{"surrogates", `\uD801\uDC00`, "𐐨"},
		{"max rune", `\udbff\udfff`, "\U0010ffff"},
		{"lone high", `\ud800a`, "�A"},
		{"lone low", `\udc00`, `\ufffd`},
		{"two high", `\ud800\ud83d\ude00`, "�😀"},
		{"unpaired", `\ud800\u0061`, "�a"},
		{"invalid UTF-8", "\xff\x80", "��"},
		{"invalid vs single", "\xc0\xaf", "�"},
		{"long prefix", prefix + "Z", prefix + "z"},
		{"long distinct", prefix + "y", prefix + "z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decode := func(s string) string {
				var key string
				if err := json.Unmarshal([]byte(`"`+s+`"`), &key); err != nil {
					t.Fatal(err)
				}
				return key
			}
			a, b := decode(tc.a), decode(tc.b)
			frame := `{"` + tc.a + `":1,"` + tc.b + `":2}`
			var want error
			if strings.EqualFold(a, b) {
				want = errDuplicateFrameKey
			}
			checkFrameKeyBound(t, frame, 2, utf8.RuneCountInString(a)+utf8.RuneCountInString(b)+2, want)
		})
	}
	var keys strings.Builder
	for i := range 100000 {
		if i > 0 {
			keys.WriteByte(',')
		}
		fmt.Fprintf(&keys, `"%05d":0`, i)
	}
	many := "{" + keys.String() + "}"
	t.Run("ManyDistinct", func(t *testing.T) { checkFrameKeyBound(t, many, 100000, 600000, nil) })
	t.Run("LateRepeat", func(t *testing.T) {
		checkFrameKeyBound(t, strings.Replace(many, "99999", "00000", 1), 100000, 600000, errDuplicateFrameKey)
	})
	t.Run("MaximumMembers", func(t *testing.T) {
		const k = (DefaultMaxFrameBytes - 2) / 5
		checkFrameKeyBound(t, "{"+strings.Repeat(`"":0,`, k-1)+`"":0}`, k, k, errDuplicateFrameKey)
	})
	t.Run("ExcessStarts", func(t *testing.T) {
		checkFrameKeyBound(t, "{"+strings.Repeat(`"",`, 300000)+"}", 0, 0, errMalformedFrameKeys)
	})
}

func checkFrameKeyBound(t *testing.T, frame string, keys, symbols int, want error) {
	t.Helper()
	var scan frameKeyScan
	if err := scan.check([]byte(frame)); !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
	if got := cap(scan.cursors); got != keys || got*4 > 838856 || got*5+1 > len(frame) {
		t.Fatalf("allocated %d cursors for %d keys in %d bytes", got, keys, len(frame))
	}
	if scan.walked == 0 || scan.walked > 2*len(frame) || scan.partitions > 21*uint64(symbols) ||
		(keys > 1 && (scan.partitions == 0 || scan.maxPending > bits.Len(uint(keys-1)))) {
		t.Fatalf("walked %d bytes, made %d partition visits, held %d ranges for %d keys and %d symbols", scan.walked, scan.partitions, scan.maxPending, keys, symbols)
	}
}
