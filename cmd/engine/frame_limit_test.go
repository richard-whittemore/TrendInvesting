package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// ADR 0014 fixes the frame limit, and the adapter holds the same value as a
// constant, so no invocation may give the engine a different one.
func TestEngineRefusesAFrameLimitFlag(t *testing.T) {
	var out bytes.Buffer
	err := parseAndRun(context.Background(), []string{"-max-frame", "2097152"}, &out)
	if err == nil || !strings.Contains(err.Error(), "flag provided but not defined: -max-frame") {
		t.Fatalf("parseAndRun(-max-frame) = %v, want the flag refused as unknown", err)
	}
}
