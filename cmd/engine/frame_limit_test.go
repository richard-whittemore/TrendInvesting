package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/transport"
)

// ADR 0014 sets 1 MiB as the frame limit. The engine and the adapter each
// hold it as a constant, so no invocation can make them disagree.
func TestEngineRefusesAFrameLimitFlag(t *testing.T) {
	var out bytes.Buffer
	err := parseAndRun(context.Background(), []string{"-max-frame", "2097152"}, &out)
	if err == nil || !strings.Contains(err.Error(), "flag provided but not defined: -max-frame") {
		t.Fatalf("parseAndRun(-max-frame) = %v, want the flag refused as unknown", err)
	}
}

// The running engine's socket takes a frame of exactly
// transport.DefaultMaxFrameBytes, its newline counted, and refuses one a
// byte longer for its size (ADR 0014). The frames are not JSON, so one that
// is within the limit is answered as invalid and never reaches the strategy.
func TestTheRunningEngineHoldsTheDefaultFrameLimit(t *testing.T) {
	opts, _ := paperBoostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	conn, err := net.Dial("unix", opts.socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(testWaitBound(t))); err != nil {
		t.Fatal(err)
	}
	replies := bufio.NewReader(conn)

	for _, tc := range []struct {
		name string
		size int
		want string
	}{
		{"exactly the limit", transport.DefaultMaxFrameBytes, transport.CodeInvalidFrame},
		{"one byte over", transport.DefaultMaxFrameBytes + 1, transport.CodeOversized},
	} {
		frame := append(bytes.Repeat([]byte("x"), tc.size-1), '\n')
		if _, err := conn.Write(frame); err != nil {
			t.Fatalf("%s: send %d bytes: %v", tc.name, tc.size, err)
		}
		line, err := replies.ReadBytes('\n')
		if err != nil {
			t.Fatalf("%s: read the reply: %v", tc.name, err)
		}
		var reply transport.Response
		if err := json.Unmarshal(line, &reply); err != nil {
			t.Fatalf("%s: decode the reply %s: %v", tc.name, line, err)
		}
		if reply.Error == nil || reply.Error.Code != tc.want {
			t.Errorf("%s: reply to %d bytes = %s, want code %q", tc.name, tc.size, bytes.TrimSpace(line), tc.want)
		}
	}

	_ = conn.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
}
