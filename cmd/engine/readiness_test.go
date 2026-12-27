package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// errReadinessWrite is what failingReadiness returns for the readiness line.
var errReadinessWrite = errors.New("the readiness line could not be written")

// failingReadiness accepts every write except the engine's readiness line
// ("listening on <path>", docs/manual/engine.md), which it refuses.
type failingReadiness struct{ written bytes.Buffer }

func (w *failingReadiness) Write(p []byte) (int, error) {
	if strings.HasPrefix(string(p), "listening on ") {
		return 0, errReadinessWrite
	}
	return w.written.Write(p)
}

// TestARunThatCannotReportReadinessReleasesItsSocket: a run whose readiness
// line fails to write returns that failure and leaves no listener bound to
// its socket path, so a later start in the same process can listen there.
func TestARunThatCannotReportReadinessReleasesItsSocket(t *testing.T) {
	dir := t.TempDir()
	socketPath := filepath.Join(shortSocketDir(t), "engine.sock")
	opts := options{mode: modeDryRun, socketPath: socketPath, configPath: boostConfigPath, asOf: testAsOf, outPath: filepath.Join(dir, "run.journal"), logPath: filepath.Join(dir, "run.log"), build: "test-build"}

	err := run(context.Background(), opts, &failingReadiness{})
	if !errors.Is(err, errReadinessWrite) || !strings.Contains(err.Error(), "report readiness") {
		t.Fatalf("run returned %v, want the readiness write's failure", err)
	}

	refuse := func(context.Context, event.Envelope) (event.Envelope, error) {
		return event.Envelope{}, errors.New("no decision expected")
	}
	again, err := transport.Listen(socketPath, refuse, transport.ServerConfig{})
	if err != nil {
		t.Fatalf("listen again on the socket the failed run used: %v", err)
	}
	if err := again.Close(); err != nil {
		t.Fatalf("close the second listener: %v", err)
	}
}
