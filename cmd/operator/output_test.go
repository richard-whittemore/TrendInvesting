package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestOperatorCommand runs main in a child process, so a test can read its
// stderr and exit status together (docs/manual/operator.md, "What can go
// wrong"). It does nothing unless the parent test asks for it.
func TestOperatorCommand(t *testing.T) {
	if os.Getenv("TEST_OPERATOR_MAIN") != "1" {
		return
	}
	os.Args = append([]string{"operator"}, flag.Args()...)
	main()
}

// operatorFailure captures both streams from a refused command
// (docs/manual/operator.md, "Checking the switch").
func operatorFailure(t *testing.T, args ...string) (standardOut, standardErr string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestOperatorCommand$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "TEST_OPERATOR_MAIN=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("want exit 1, got %v, stdout %q, stderr %q", err, stdout, stderr.String())
	}
	return string(stdout), stderr.String()
}

func operatorRefusal(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr := operatorFailure(t, args...)
	if stdout != "" {
		t.Errorf("want a refusal on stderr only, got stdout %q", stdout)
	}
	return stderr
}

// Flag errors quote user input in the usage and again on stderr
// (docs/manual/operator.md, "Checking the switch").
func TestOperatorMasksFlagDiagnostics(t *testing.T) {
	for _, tc := range []struct{ command, arg, forbidden, want string }{
		{"acknowledge", `-logs\u1234567.log`, "1234567", `-logs\<account …67>.log`},
		{"acknowledge", `-logs\U0000001copy.log`, "00001", `-logs\<account …01>copy.log`},
		{"acknowledge", `-logs\\u1234567.log`, "1234567", `-logs\\<account …67>.log`},
		{"acknowledge", `-logs\xDF1234567.log`, "1234567", `-logs\x<account …67>.log`},
		{"acknowledge", `-logs\uAB12345.log`, "12345", `-logs\u<account …45>.log`},
		{"acknowledge", "-dirty-df1234567890", "1234567890", "-dirty-<account …90>"},
		{"acknowledge", "-logs:delivery:df12345678901234.log", "12345678901234", "-logs:delivery:<account …34>.log"},
		{"acknowledge", "-runDU0000001.log", "00001", "-run<account …01>.log"},
		{"kill-switch", "-runAB00001", "00001", "-run<account …01>"},
		{"rebalance-cleared", "-du0000001", "00001", "-<account …01>"},
		{"approve", "-first-run=DU0000001", "00001", "<account …01>"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			stdout, stderr := operatorFailure(t, tc.command, tc.arg)
			if !strings.Contains(stdout, "Usage of operator "+tc.command+":") {
				t.Errorf("missing usage on stdout: %q", stdout)
			}
			for stream, got := range map[string]string{"stdout": stdout, "stderr": stderr} {
				if strings.Contains(got, tc.forbidden) || !strings.Contains(got, tc.want) {
					t.Errorf("%s: want %q without %q, got %q", stream, tc.want, tc.forbidden, got)
				}
			}
		})
	}
}

func TestOperatorPreservesHelpAndWriteError(t *testing.T) {
	r, w := io.Pipe()
	_ = r.Close()
	defer func() { _ = w.Close() }()
	err := run([]string{"approve", "-h"}, w)
	if !errors.Is(err, flag.ErrHelp) || !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("want help and write error, got %v", err)
	}
}

// The tool's refusals are masked like its receipts: an error can quote the
// account in full (docs/manual/operator.md, "Checking the switch").
func TestOperatorMasksStderr(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name      string
		args      []string
		forbidden []string
		want      string
	}{
		{"mismatched account", []string{"acknowledge", "-account", "DU0000001", "-alert", "recon@DU0000002", "-inbox", dir, "-by", "owner"},
			[]string{"0000001", "0000002"},
			`-account "<account …01>" is not the account the alert key ends with "<account …02>"`},
		{"long DF accounts", []string{"acknowledge", "-account", "df12345678901234", "-alert", "recon@df12345678901235", "-inbox", dir, "-by", "owner"},
			[]string{"12345678901234", "12345678901235"},
			`-account "<account …34>" is not the account the alert key ends with "<account …35>"`},
		{"missing log", []string{"approve", "-account", "DU0000001", "-log", filepath.Join(dir, "runDU0000002.log"), "-out", filepath.Join(dir, "approval.json"), "-by", "owner"},
			[]string{"0000001", "0000002"},
			"run<account …02>.log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := operatorRefusal(t, tc.args...)
			for _, digits := range tc.forbidden {
				if strings.Contains(got, digits) {
					t.Errorf("unmasked digits %q in refusal %q", digits, got)
				}
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("want a masked refusal containing %q, got %q", tc.want, got)
			}
			if files := inboxFiles(t, dir); len(files) != 0 {
				t.Errorf("a refusal left %d files in the inbox", len(files))
			}
		})
	}
}
