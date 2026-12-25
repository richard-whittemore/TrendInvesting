package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// MaxSocketPathBytes is the longest Unix-domain socket path this package will
// accept.
//
// The limit is the platform's, not ours: sockaddr_un.sun_path is 104 bytes on
// Darwin and 108 on Linux, both including the terminating NUL. The smaller of
// the two is used unconditionally so that a path which binds on a developer's
// Mac also binds on the Linux server, and so that the failure is a
// legible error here rather than a bare "invalid argument" from bind(2).
const MaxSocketPathBytes = 103

// Decider turns an input envelope into a decision envelope. It is the
// whole of the Go side's contract with the adapter.
//
// A Decider must honour ctx: the server abandons a decision whose deadline
// passes, and a Decider that ignores cancellation keeps a goroutine alive
// until it returns on its own.
type Decider func(ctx context.Context, input event.Envelope) (event.Envelope, error)

// ServerConfig configures a Server. The zero value is usable.
type ServerConfig struct {
	// MaxFrameBytes bounds one request or reply. Zero selects
	// DefaultMaxFrameBytes.
	MaxFrameBytes int
	// DecisionTimeout bounds one call to the Decider. Zero means no bound,
	// in which case a stuck Decider stalls its connection for ever.
	DecisionTimeout time.Duration
	// MaxConnections bounds how many connections may be open at once. Zero
	// means unlimited, which is every existing caller's behaviour before
	// this field existed.
	//
	// A connection beyond the bound is refused at accept time — its socket
	// is closed immediately, before a single frame is read from it, so it
	// never reaches the Decider at all — while the server keeps accepting:
	// a server already at capacity does not stop serving the connection it
	// already has over one that arrived too late to be admitted. This is
	// the seam a Decider itself cannot provide, because a Decider is called
	// per REQUEST with no connection identity of its own (Decider's own doc
	// comment: it "turns an input envelope into a decision
	// envelope", nothing more); admission is a fact about a CONNECTION, and
	// only Server ever sees one of those.
	MaxConnections int
	// BeforeRefusal lets the engine arm its stop before a duplicate-key
	// reply can block (ADR 0025, point 3). It receives the same fixed
	// cause as AfterReply and must not wait for the server.
	BeforeRefusal func(cause error)
	// AfterReply, when set, is called on a connection's goroutine each
	// time a reply to a request has been written to it, before the next
	// request is read, and once more when the connection's goroutine ends
	// for any reason, including a reply that could not be written. A
	// caller that must stop serving because of an answer stops it here, so
	// the answer reaches the client first, and an answer that cannot reach
	// it still stops serving. It must not block on the server (Close waits
	// for this goroutine).
	// Only a repeated top-level key supplies a stop cause (ADR 0025,
	// point 3). It is a fixed reason, independent of the sender's text.
	AfterReply func(cause error)
	// Stopped, when set, reports whether serving has been stopped. It is
	// asked after every reply that would keep the connection reading (after
	// AfterReply for a request, and after an oversized-frame reply), and
	// when it reports true that connection ends before another request is
	// read on it. Stopping a server through ServeContext's context closes it
	// on another goroutine, so without this a request sent straight after
	// the stopping reply on the same connection could be read and answered
	// by a stopped engine; with it, that request is not read and the client
	// sees the engine unavailable (ADR 0025, point 3). It does not stop the
	// server accepting: a new connection made before Close runs can still
	// have a request read, which the caller must refuse with its stop cause.
	// It must not block on the server.
	Stopped func() bool
}

func (c ServerConfig) maxFrameBytes() int {
	if c.MaxFrameBytes <= 0 {
		return DefaultMaxFrameBytes
	}
	return c.MaxFrameBytes
}

// maxConnections reports the configured bound, or 0 for unlimited.
func (c ServerConfig) maxConnections() int {
	if c.MaxConnections <= 0 {
		return 0
	}
	return c.MaxConnections
}

// Server answers input envelopes with decision envelopes over a Unix-domain
// socket.
type Server struct {
	listener net.Listener
	path     string
	decide   Decider
	cfg      ServerConfig

	// lifetime is cancelled by Close and is the parent of every decision
	// context, so that shutdown is bounded even when a Decider is stuck.
	// Without it, Close would wait for a handler that is itself waiting for a
	// decision that never arrives.
	lifetime context.Context
	stop     context.CancelFunc

	wg sync.WaitGroup

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

// Listen binds a Unix-domain socket at path and prepares to serve.
//
// ADR 0014 requires a 0600 socket inside a 0700 directory owned by the engine
// UID. The caller must keep its ancestors trusted and stable (including symlink
// targets), and provision the adapter under that same dedicated UID.
//
// A socket file left behind by a killed process is removed if nothing is
// listening on it. A socket that still answers is left alone and reported as
// an error, because two decision engines answering the same adapter would
// violate the single-active-executor invariant in docs/architecture.md.
func Listen(path string, decide Decider, cfg ServerConfig) (*Server, error) {
	if decide == nil {
		return nil, errors.New("transport: a decider is required")
	}
	if path == "" || strings.HasPrefix(path, "@") || strings.ContainsRune(path, 0) {
		return nil, errors.New("transport: socket requires a filesystem pathname")
	}
	if len(path) > MaxSocketPathBytes {
		return nil, fmt.Errorf(
			"transport: socket path is %d bytes, limit is %d: %s",
			len(path), MaxSocketPathBytes, path,
		)
	}
	if err := prepareSocketDirectory(filepath.Dir(path), os.Geteuid()); err != nil {
		return nil, err
	}
	if err := clearStaleSocket(path); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", unixAddr(path))
	if err != nil {
		return nil, fmt.Errorf("transport: listen on %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("transport: restrict socket %s: %w", path, err)
	}
	lifetime, stop := context.WithCancel(context.Background())
	return &Server{
		listener: listener,
		path:     path,
		decide:   decide,
		cfg:      cfg,
		lifetime: lifetime,
		stop:     stop,
		conns:    make(map[net.Conn]struct{}),
	}, nil
}

// prepareSocketDirectory establishes the private parent before bind (ADR 0014).
// Existing directories are validated, never repaired; the caller must keep the
// ancestor path stable and inaccessible to replacement by untrusted users.
func prepareSocketDirectory(dir string, uid int) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("transport: create socket directory %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("transport: inspect socket directory %s: %w", dir, err)
	}
	if info.Mode() != os.ModeDir|0o700 {
		return fmt.Errorf("transport: socket directory %s must be a directory with mode 0700, got %s", dir, info.Mode())
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(stat.Uid) != int64(uid) {
		return fmt.Errorf("transport: socket directory %s must have owner UID %d", dir, uid)
	}
	return nil
}

// unixAddr names a Unix-domain endpoint.
//
// The address-family-specific net.DialUnix and net.ListenUnix are used rather
// than net.Dial and net.Listen: those parse an address string and reach
// net.LookupPort, which is both meaningless for a socket path and the subject
// of GO-2026-4971. Naming the family removes that path entirely.
func unixAddr(path string) *net.UnixAddr {
	return &net.UnixAddr{Name: path, Net: "unix"}
}

// clearStaleSocket removes a socket file that no process is listening on.
//
// Two things have to be true before anything is deleted, and both are checked
// rather than inferred.
//
// The path must already be a socket. A configured path can name anything, and
// a typo that made this function delete a regular file or a directory would
// turn a misconfiguration into data loss. Only a socket file is ever removed.
//
// Nothing must be listening on it. That is established by connecting, because
// the file's existence says nothing about whether a process is behind it — a
// killed engine always leaves its socket on disk. Only ECONNREFUSED proves
// absence: it is the kernel saying the socket exists and has no listener.
// Every other probe failure (EACCES, EAGAIN, a file that vanished after the
// stat) means the probe did not answer the question, and binding over a server
// that might still be live would break the single-active-executor invariant in
// docs/architecture.md. Those fail closed instead.
func clearStaleSocket(path string) error {
	// Lstat, not Stat: a symlink must be judged as itself, so that a link
	// pointing at something important is never followed and unlinked.
	info, statErr := os.Lstat(path)
	switch {
	case errors.Is(statErr, os.ErrNotExist):
		return nil
	case statErr != nil:
		return fmt.Errorf("transport: inspect %s: %w", path, statErr)
	case info.Mode()&os.ModeSocket == 0:
		return fmt.Errorf(
			"transport: %s exists and is not a socket (%s); refusing to remove it",
			path, info.Mode().Type(),
		)
	}

	conn, dialErr := net.DialUnix("unix", nil, unixAddr(path))
	if dialErr == nil {
		_ = conn.Close()
		return fmt.Errorf("transport: a server is already listening on %s", path)
	}
	if !errors.Is(dialErr, syscall.ECONNREFUSED) {
		return fmt.Errorf(
			"transport: cannot tell whether a server is listening on %s: %w", path, dialErr)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("transport: remove stale socket %s: %w", path, err)
	}
	return nil
}

// Path reports the socket path the server is bound to.
func (s *Server) Path() string { return s.path }

// Serve accepts connections until Close is called. It returns nil on an
// orderly shutdown.
//
// A connection beyond ServerConfig.MaxConnections is refused and the loop
// keeps running (below, admitted == false, closing == false): the server is
// still open, just full, and the connection it already has is not ended by
// one that arrived too late to be admitted. A connection arriving after
// Close, by contrast, ends Serve itself (closing == true): the server is
// gone, not merely full, and there is nothing left to keep accepting for.
func (s *Server) Serve() error {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if s.isClosed() {
				return nil
			}
			return fmt.Errorf("transport: accept: %w", err)
		}
		admitted, closing := s.track(conn)
		if closing {
			_ = conn.Close()
			return nil
		}
		if !admitted {
			_ = conn.Close()
			continue
		}
		go func() {
			defer s.wg.Done()
			defer s.untrack(conn)
			s.handle(conn)
		}()
	}
}

// Close stops accepting, drops every live connection, and waits for the
// handlers to finish. It models the decision engine going away: an adapter
// blocked on a reply sees its connection end rather than hanging.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.conns = make(map[net.Conn]struct{})
	s.mu.Unlock()

	s.stop()
	err := s.listener.Close()
	for _, conn := range conns {
		_ = conn.Close()
	}
	s.wg.Wait()
	if err != nil {
		return fmt.Errorf("transport: close listener: %w", err)
	}
	return nil
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// track registers conn and counts it, unless the server is closing or
// already holds ServerConfig.MaxConnections connections.
//
// admitted and closing are never both true, and the caller (Serve) must
// check closing first: closing means the server itself is gone and Serve
// must stop, while admitted false with closing false means only that THIS
// connection lost a race for a full server's one remaining slot — every
// other connection this server already holds continues exactly as before.
//
// The WaitGroup counter is incremented HERE, under the same lock that decides
// whether the server is still open, and not by the caller afterwards. sync
// requires that an Add which takes the counter off zero happens before a
// concurrent Wait; doing it after track returned left a window in which Close
// observed a zero counter, waited on nothing, and returned while a connection
// goroutine was still being launched.
func (s *Server) track(conn net.Conn) (admitted, closing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, true
	}
	if bound := s.cfg.maxConnections(); bound > 0 && len(s.conns) >= bound {
		return false, false
	}
	s.conns[conn] = struct{}{}
	s.wg.Add(1)
	return true, false
}

func (s *Server) untrack(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, conn)
	_ = conn.Close()
}

func (s *Server) handle(conn net.Conn) {
	var unwritten error
	if s.cfg.AfterReply != nil {
		// A reply that could not be written, or a connection that ended,
		// leaves nothing to wait for, so the hook runs on every exit too.
		defer func() { s.cfg.AfterReply(unwritten) }()
	}
	maxFrame := s.cfg.maxFrameBytes()
	reader := newFrameReader(conn, maxFrame)
	for {
		frame, err := reader.next()
		switch {
		case errors.Is(err, ErrFrameTooLarge):
			oversized := errorResponse(
				CodeOversized,
				fmt.Sprintf("frame exceeds %d bytes", maxFrame),
				"",
			)
			if writeFrame(conn, oversized, maxFrame) != nil {
				return
			}
			if s.cfg.Stopped != nil && s.cfg.Stopped() {
				return
			}
			continue
		case err != nil:
			// io.EOF is an adapter that closed cleanly; anything else is a
			// connection that failed. Neither is recoverable here.
			return
		}
		reply, cause := s.respond(frame)
		if cause != nil && s.cfg.BeforeRefusal != nil {
			s.cfg.BeforeRefusal(cause)
		}
		if writeFrame(conn, reply, maxFrame) != nil {
			unwritten = cause
			return
		}
		if s.cfg.AfterReply != nil {
			s.cfg.AfterReply(cause)
		}
		if s.cfg.Stopped != nil && s.cfg.Stopped() {
			return
		}
	}
}

// respond returns the wire reply and any cause for arming a stop before the write
// (ADR 0025, point 3). Ordinary decoding errors leave the run active.
func (s *Server) respond(frame []byte) (Response, error) {
	var keys frameKeyScan
	if err := keys.check(frame); err != nil {
		reply := errorResponse(CodeInvalidFrame, err.Error(), "")
		if errors.Is(err, errDuplicateFrameKey) {
			return reply, errDuplicateFrameKey
		}
		return reply, nil
	}
	var input event.Envelope
	if err := json.Unmarshal(frame, &input); err != nil {
		return errorResponse(CodeInvalidFrame, err.Error(), ""), nil
	}
	if err := input.Validate(); err != nil {
		return errorResponse(CodeInvalidEnvelope, err.Error(), input.ID), nil
	}
	decision, err := s.decideWithTimeout(input)
	if err != nil {
		response := errorResponse(decisionErrorCode(err), err.Error(), input.ID)
		if sequenced := (*SequencedError)(nil); errors.As(err, &sequenced) {
			response.Error.Sequence = sequenced.Sequence
		}
		return response, nil
	}
	return Response{Envelope: &decision, Error: nil}, nil
}

func decisionErrorCode(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return CodeTimeout
	case errors.Is(err, context.Canceled):
		// Only the server's own shutdown cancels a decision context.
		return CodeUnavailable
	default:
		return CodeDeciderFailed
	}
}

type decisionResult struct {
	decision event.Envelope
	err      error
}

func (s *Server) decideWithTimeout(input event.Envelope) (event.Envelope, error) {
	ctx := s.lifetime
	if s.cfg.DecisionTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.cfg.DecisionTimeout)
		defer cancel()
	}
	// The result channel is buffered so that a Decider which outlives its
	// deadline can still finish and be collected instead of blocking for ever.
	results := make(chan decisionResult, 1)
	go func() {
		decision, err := s.decide(ctx, input)
		results <- decisionResult{decision: decision, err: err}
	}()
	select {
	case result := <-results:
		// Close cancels the lifetime and only then closes the connections, so
		// a decision can finish after shutdown has begun and still reach the
		// select first (both cases ready, chosen at random). It is not
		// delivered: an engine that is going away fails closed, and the
		// adapter refuses to trade (ADR 0014).
		if err := s.lifetime.Err(); err != nil {
			return event.Envelope{}, fmt.Errorf("transport: decision finished during shutdown: %w", err)
		}
		return result.decision, result.err
	case <-ctx.Done():
		return event.Envelope{}, fmt.Errorf("transport: decision abandoned: %w", ctx.Err())
	}
}

// ServeContext runs Serve and shuts the server down when ctx is cancelled.
//
// Serving can also end on its own — an accept failure, with the context still
// live. The watcher therefore waits on either cancellation or the end of
// Serve. Waiting only on ctx.Done() would leave it parked for ever in that
// case, and ServeContext would never return the listener error that caused it.
func (s *Server) ServeContext(ctx context.Context) error {
	served := make(chan struct{})
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-served:
		}
	}()
	err := s.Serve()
	close(served)
	_ = s.Close()
	<-watching
	return err
}
