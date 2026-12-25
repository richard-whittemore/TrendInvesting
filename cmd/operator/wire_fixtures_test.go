package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// wireAt is the time every wire fixture states (ADR 0015).
const wireAt = "2026-10-17T14:30:05Z"

// TestTheOperatorToolWritesTheEnginesInboxFixtures: the bytes the tool
// writes into the engine's inbox are the synthetic fixtures the engine's own
// test decodes (cmd/engine, TestTheEngineReadsTheOperatorToolsInboxFixtures),
// so a changed field name on either side fails a test (ADR 0015).
func TestTheOperatorToolWritesTheEnginesInboxFixtures(t *testing.T) {
	dir := "../../internal/operator/testdata/"
	common := []string{"-account", "acct-fixture-1", "-by", "owner", "-detail", "synthetic fixture", "-at", wireAt}
	for _, c := range []struct {
		fixture string
		args    []string
	}{
		{"kill-switch.json", []string{"kill-switch", "-state", "engaged"}},
		{"rebalance-cleared.json", []string{"rebalance-cleared", "-decision", "decision-fixture-1", "-orders", "order-fixture-2,order-fixture-1"}},
		{"alert-acknowledged.json", []string{"acknowledge", "-alert", "alert-key-fixture-1"}},
	} {
		t.Run(c.fixture, func(t *testing.T) {
			inbox := t.TempDir()
			if _, err := invoke(t, append(append(c.args, common...), "-inbox", inbox)...); err != nil {
				t.Fatal(err)
			}
			written := inboxFiles(t, inbox)
			if len(written) != 1 {
				t.Fatalf("the tool wrote %d files, want 1", len(written))
			}
			want, err := os.ReadFile(filepath.Join(dir, c.fixture))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(written[0], want) {
				t.Errorf("the tool wrote\n%s\nthe fixture %s holds\n%s", written[0], c.fixture, want)
			}
		})
	}
}

// TestTheOperatorToolWritesTheRunApprovalFixture: the approval the tool
// writes for an account's first run is the synthetic fixture the engine, the
// data job and the IBKR adapter's tests read (ADR 0015, ADR 0027).
func TestTheOperatorToolWritesTheRunApprovalFixture(t *testing.T) {
	out := filepath.Join(t.TempDir(), "approval.json")
	if _, err := invoke(t, "approve", "-first-run", "-state-dir", filepath.Dir(out), "-account", "acct-fixture-1", "-by", "owner", "-at", wireAt,
		"-positions", "AAA=10,BBB=5", "-cash", "1000.5", "-currency", "USD", "-out", out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/run-approved.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the tool wrote\n%s\nthe fixture holds\n%s", got, want)
	}
}

// inboxFiles returns the bytes of every file in dir.
func inboxFiles(t *testing.T, dir string) [][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, raw)
	}
	return out
}
