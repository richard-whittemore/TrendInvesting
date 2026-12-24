package transport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// DefaultMaxFrameBytes bounds a single request or reply. ADR 0014 measured an
// envelope for a 1,000-instrument universe at about 91 KB of JSON, so a
// mebibyte leaves headroom without letting a runaway producer exhaust memory.
// The IBKR adapter holds the same limit (MAX_FRAME_BYTES in
// adapter/ibkr/engine_client.py) and never sends an input above it.
const DefaultMaxFrameBytes = 1 << 20

// maxDrainRatio bounds how much of an oversized line the reader will discard
// while resynchronising. Beyond this the peer is assumed to be broken rather
// than merely wrong, and the connection is abandoned.
const maxDrainRatio = 16

// ErrFrameTooLarge reports a frame longer than the configured maximum. The
// reader has already resynchronised to the next newline when it is returned,
// so the caller may keep using the connection.
var ErrFrameTooLarge = errors.New("transport: frame exceeds maximum size")

// errUnsynchronised reports that an oversized frame could not be skipped
// within the drain budget, so the stream position is no longer known.
var errUnsynchronised = errors.New("transport: cannot resynchronise after oversized frame")

// frameReader reads newline-delimited frames with a hard size ceiling.
//
// bufio.Scanner is not used: its buffer ceiling is a fixed property of the
// scanner and an over-long token is indistinguishable from a broken stream,
// which loses exactly the distinction this protocol needs.
type frameReader struct {
	buf *bufio.Reader
	max int
}

func newFrameReader(r io.Reader, maxFrameBytes int) *frameReader {
	return &frameReader{buf: bufio.NewReaderSize(r, 64*1024), max: maxFrameBytes}
}

// next returns the next frame without its terminating newline.
func (fr *frameReader) next() ([]byte, error) {
	frame := make([]byte, 0, 512)
	for {
		chunk, err := fr.buf.ReadSlice('\n')
		if len(frame)+len(chunk) > fr.max {
			return nil, fr.discardOversized(err)
		}
		frame = append(frame, chunk...)
		switch {
		case err == nil:
			return frame[:len(frame)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(frame) > 0:
			// A peer that died mid-frame is not a clean end of stream, and
			// conflating the two would hide a crash as an orderly shutdown.
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// discardOversized resynchronises after an over-long frame and reports why the
// frame was rejected.
//
// readErr is the error from the read that crossed the limit. If it is nil the
// terminating newline has already been consumed and the stream is back in
// step; draining again would block for ever waiting for a newline that has
// already gone past.
func (fr *frameReader) discardOversized(readErr error) error {
	switch {
	case readErr == nil:
		return ErrFrameTooLarge
	case errors.Is(readErr, bufio.ErrBufferFull):
		if err := fr.drain(); err != nil {
			return err
		}
		return ErrFrameTooLarge
	default:
		// The peer died or failed part-way through an oversized frame; that
		// is a broken connection, not a rejected message.
		return readErr
	}
}

// drain discards input up to and including the next newline, so that one
// oversized message costs one message rather than the whole session.
func (fr *frameReader) drain() error {
	budget := fr.max * maxDrainRatio
	for {
		chunk, err := fr.buf.ReadSlice('\n')
		budget -= len(chunk)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, bufio.ErrBufferFull):
			if budget <= 0 {
				return errUnsynchronised
			}
			continue
		default:
			return err
		}
	}
}

// writeFrame encodes v as one newline-terminated JSON frame. The frame is
// written with a single Write so that a reader never observes a partial frame
// interleaved with another goroutine's.
func writeFrame(w io.Writer, v any, maxFrameBytes int) error {
	encoded, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("transport: encode frame: %w", err)
	}
	if len(encoded)+1 > maxFrameBytes {
		return fmt.Errorf("%w: %d bytes exceeds %d", ErrFrameTooLarge, len(encoded)+1, maxFrameBytes)
	}
	if _, err := w.Write(append(encoded, '\n')); err != nil {
		return fmt.Errorf("transport: write frame: %w", err)
	}
	return nil
}

var (
	errDuplicateFrameKey  = errors.New("duplicate top-level JSON key")
	errMalformedFrameKeys = errors.New("malformed JSON object")
)

// frameKeyScan checks one size-bounded request before decoding can discard
// earlier fields (ADR 0014 point 6, docs/manual/engine.md, "What it is").
// The cursors are offsets into the original bytes. The counters measure the
// two structural walks, radix visits and pending ranges independently of time.
type frameKeyScan struct {
	frame      []byte
	cursors    []uint32
	walked     int
	partitions uint64
	maxPending int
}

func (s *frameKeyScan) check(frame []byte) error {
	*s = frameKeyScan{frame: bytes.TrimLeft(frame, " \t\r\n")}
	if len(s.frame) == 0 || s.frame[0] != '{' {
		return nil
	}
	if uint64(len(s.frame)) > math.MaxUint32 {
		return errMalformedFrameKeys
	}
	count := s.walk()
	// Even an empty name with a one-byte value costs five bytes including
	// its comma. The braces account for the missing final comma plus one.
	if count < 0 || count > (len(s.frame)-1)/5 {
		return errMalformedFrameKeys
	}
	if count < 2 {
		return nil
	}
	s.cursors = make([]uint32, count)
	s.walk()
	return s.compare(s.cursors, 1<<20, 0)
}

// walk counts outer names, filling cursors on the identical second pass.
// It skips values structurally. Unmarshal still checks the whole frame,
// including numbers, matching delimiters and any trailing data (ADR 0014).
func (s *frameKeyScan) walk() int {
	depth, count := 0, 0
	inString, name := false, false
	for i := 0; i < len(s.frame); i++ {
		s.walked++
		c := s.frame[i]
		if inString {
			switch c {
			case '\\':
				_, width := frameEscape(s.frame[i:])
				if width == 0 {
					return -1
				}
				i += width - 1
				s.walked += width - 1
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '{', '[':
			depth++
			name = depth == 1
		case '}', ']':
			depth--
			if depth == 0 {
				return count
			}
		case ',':
			name = depth == 1
		case '"':
			inString = true
			if name {
				if s.cursors != nil {
					s.cursors[count] = uint32(i + 1)
				}
				count++
				name = false
			}
		}
	}
	return -1
}

// compare partitions names in place, most significant bit first. Each
// folded rune plus one fits in 21 bits. Zero means end of name, distinct
// from U+0000. Only the smaller half recurses, so even a frame-long common
// prefix needs no extra stack (ADR 0014, point 6).
func (s *frameKeyScan) compare(group []uint32, bit rune, pending int) error {
	s.maxPending = max(s.maxPending, pending)
	for len(group) > 1 {
		if bit == 0 {
			// The whole symbol matched. Each cursor can advance at most
			// to its closing quote, within the checked uint32 frame bound.
			for i, at := range group {
				symbol, width := frameSymbol(s.frame[at:])
				if symbol == 0 {
					return errDuplicateFrameKey
				}
				if width < 1 || width > 12 { // two UTF-16 escapes at most
					return errMalformedFrameKeys
				}
				group[i] += uint32(width)
			}
			bit = 1 << 20
		}
		s.partitions += uint64(len(group))
		split := 0
		for i, at := range group {
			symbol, _ := frameSymbol(s.frame[at:])
			if symbol&bit == 0 {
				group[split], group[i] = group[i], group[split]
				split++
			}
		}
		bit >>= 1
		small, large := group[:split], group[split:]
		if len(small) > len(large) {
			small, large = large, small
		}
		if len(small) > 1 {
			if err := s.compare(small, bit, pending+1); err != nil {
				return err
			}
		}
		group = large
	}
	return nil
}

// frameSymbol reads one symbol of a structurally complete name. Like
// encoding/json, use the least rune in the SimpleFold cycle and replace
// invalid UTF-8 or unpaired surrogates with U+FFFD (docs/manual/engine.md,
// "What it is").
func frameSymbol(raw []byte) (symbol rune, width int) {
	if raw[0] == '"' {
		return 0, 0
	}
	r, width := utf8.DecodeRune(raw)
	if raw[0] == '\\' {
		r, width = frameEscape(raw)
	}
	if 'a' <= r && r <= 'z' {
		r -= 'a' - 'A'
	} else if r >= utf8.RuneSelf {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				r = next
				break
			}
			r = next
		}
	}
	return r + 1, width
}

// frameEscape decodes one JSON escape beginning at a backslash. A zero
// width signals a broken escape. A lone surrogate consumes only its own
// six bytes, as in encoding/json (docs/manual/engine.md, "What it is").
func frameEscape(raw []byte) (decoded rune, width int) {
	if len(raw) < 2 {
		return 0, 0
	}
	switch raw[1] {
	case '"', '\\', '/':
		return rune(raw[1]), 2
	case 'b':
		return '\b', 2
	case 'f':
		return '\f', 2
	case 'n':
		return '\n', 2
	case 'r':
		return '\r', 2
	case 't':
		return '\t', 2
	case 'u':
		if len(raw) < 6 {
			return 0, 0
		}
		n, err := strconv.ParseUint(string(raw[2:6]), 16, 16)
		if err != nil {
			return 0, 0
		}
		r := rune(n)
		if !utf16.IsSurrogate(r) {
			return r, 6
		}
		if len(raw) >= 12 && raw[6] == '\\' && raw[7] == 'u' {
			low, err := strconv.ParseUint(string(raw[8:12]), 16, 16)
			if err == nil {
				if pair := utf16.DecodeRune(r, rune(low)); pair != utf8.RuneError {
					return pair, 12
				}
			}
		}
		return utf8.RuneError, 6
	default:
		return 0, 0
	}
}
