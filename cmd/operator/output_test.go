package main

import (
	"errors"
	"flag"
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

// operatorRefusal runs the operator with args and returns its stderr, failing
// the test unless it exits 1 with nothing on stdout.
func operatorRefusal(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestOperatorCommand$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "TEST_OPERATOR_MAIN=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(stdout) != 0 {
		t.Errorf("want a refusal on stderr only, got %v, stdout %q, stderr %q", err, stdout, stderr.String())
	}
	return stderr.String()
}

// The tool's refusals are masked like its receipts: an error can quote the
// account in full (docs/manual/operator.md, "Checking the switch").
func TestOperatorMasksStderr(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"mismatched account", []string{"acknowledge", "-account", "DU0000001", "-alert", "recon@DU0000002", "-inbox", dir, "-by", "owner"},
			`-account "<account …01>" is not the account the alert key ends with "<account …02>"`},
		{"lower-case mismatched account", []string{"acknowledge", "-account", "du0000001", "-alert", "recon@du0000002", "-inbox", dir, "-by", "owner"},
			`-account "<account …01>" is not the account the alert key ends with "<account …02>"`},
		{"missing log", []string{"approve", "-account", "DU0000001", "-log", filepath.Join(dir, "runDU0000002.log"), "-out", filepath.Join(dir, "approval.json"), "-by", "owner"},
			"run<account …02>.log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := operatorRefusal(t, tc.args...)
			if strings.Contains(got, "0000001") || strings.Contains(got, "0000002") || !strings.Contains(got, tc.want) {
				t.Errorf("want a masked refusal containing %q, got %q", tc.want, got)
			}
			if files := inboxFiles(t, dir); len(files) != 0 {
				t.Errorf("a refusal left %d files in the inbox", len(files))
			}
		})
	}
}
