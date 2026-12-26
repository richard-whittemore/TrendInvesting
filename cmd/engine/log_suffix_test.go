package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// suffixRule is the wording every refusal of a misnamed log carries: a later
// start finds the latest run only among the files ending in .log in the
// folder of -log (ADR 0027; docs/manual/restart.md).
const suffixRule = "ending in " + durableLogSuffix

// TestLogSuffixALogNotNamedAsADurableLogIsRefusedBeforeAnythingIsCreated: a
// -log or -resume whose name a later start's listing would skip is refused
// with the rule before the instance lock, the log or the journal is created,
// so no durable log is ever written where no restart check reads it (ADR
// 0027; fail closed, AGENTS.md). The suffix is case-sensitive, as the
// listing's is, so the check and the listing never disagree.
func TestLogSuffixALogNotNamedAsADurableLogIsRefusedBeforeAnythingIsCreated(t *testing.T) {
	for _, tc := range []struct {
		name, log, resume, flag string
	}{
		{"-log with another suffix", "B.data", "", "-log"},
		{"-log with the suffix in another case", "B.LOG", "", "-log"},
		{"-resume with another suffix", "C.log", "B.data", "-resume"},
		{"-resume with the suffix in another case", "C.log", "B.LOG", "-resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			opts := boostOptions(t, dir)
			opts.logPath = filepath.Join(dir, tc.log)
			if tc.resume != "" {
				opts.resumePath = filepath.Join(dir, tc.resume)
				if err := os.WriteFile(opts.resumePath, []byte("an earlier run\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := listFolder(t, dir)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := run(ctx, opts, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.flag) || !strings.Contains(err.Error(), suffixRule) || !strings.Contains(err.Error(), "ADR 0027") {
				t.Fatalf("run = %v, want %s refused with the rule that a later start reads only the files %s", err, tc.flag, suffixRule)
			}
			if after := listFolder(t, dir); after != before {
				t.Fatalf("the refused start changed the folder from [%s] to [%s]: it is refused before anything is created", before, after)
			}
		})
	}
}

// TestLogSuffixALogNamedAsADurableLogPassesTheCheck: a -log ending in .log is
// not refused for its name; the start proceeds as before and creates its
// durable log.
func TestLogSuffixALogNamedAsADurableLogPassesTheCheck(t *testing.T) {
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	opts.logPath = filepath.Join(dir, "B.log")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err := run(ctx, opts, io.Discard)
	if err != nil && strings.Contains(err.Error(), suffixRule) {
		t.Fatalf("run = %v: a log ending in %s was refused for its name", err, durableLogSuffix)
	}
	if _, statErr := os.Stat(opts.logPath); statErr != nil {
		t.Fatalf("the start did not create its durable log %s (%v; run = %v)", opts.logPath, statErr, err)
	}
}

// listFolder names the entries of dir, in order, as one string.
func listFolder(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return strings.Join(names, ", ")
}

// TestLogSuffixAJournalNamedAsADurableLogIsRefused: the end-of-run journal
// (-out) is never named with the durable log's suffix, wherever it is, so it
// can never sit where a later start lists durable logs and be read as one
// (ADR 0027; fail closed, AGENTS.md). Nothing is created.
func TestLogSuffixAJournalNamedAsADurableLogIsRefused(t *testing.T) {
	for _, name := range []string{"B.journal.log", "B.journal.LOG", "B.journal.LoG"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			opts := boostOptions(t, dir)
			opts.logPath = filepath.Join(dir, "B.log")
			opts.outPath = filepath.Join(dir, name)
			before := listFolder(t, dir)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := run(ctx, opts, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "-out") || !strings.Contains(err.Error(), "ends in "+durableLogSuffix) {
				t.Fatalf("run = %v, want -out refused for ending in %s, in any case", err, durableLogSuffix)
			}
			if after := listFolder(t, dir); after != before {
				t.Fatalf("the refused start changed the folder from [%s] to [%s]", before, after)
			}
		})
	}
}

// TestLogSuffixALogAtTheJournalPathIsRefusedForTheSuffix: a log created
// where the journal is to be installed would take that path for the whole
// run. A -log must end in .log and a -out must not, in any case, so a -log
// and a -out naming one .log file are refused by the -out suffix rule,
// before anything is created (ADR 0027). This pins the plainest spelling,
// the same path given twice; the server's unit never names one file for
// both, since it passes <run>.log and <run>.journal.
func TestLogSuffixALogAtTheJournalPathIsRefusedForTheSuffix(t *testing.T) {
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	opts.logPath = filepath.Join(dir, "run.log")
	opts.outPath = opts.logPath
	before := listFolder(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := run(ctx, opts, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "-out "+opts.outPath+" ends in "+durableLogSuffix) {
		t.Fatalf("run = %v, want -out refused for the durable log's suffix, which -log must carry, so the two never name one file", err)
	}
	if after := listFolder(t, dir); after != before {
		t.Fatalf("the refused start changed the folder from [%s] to [%s]", before, after)
	}
}

// TestLogSuffixAResumeRefusalNeverAdvisesRenamingARecordedLog: a recorded
// log is kept unchanged (ADR 0018), so the -resume refusal names the latest
// log the folder lists, never a rename.
func TestLogSuffixAResumeRefusalNeverAdvisesRenamingARecordedLog(t *testing.T) {
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	opts.logPath = filepath.Join(dir, "C.log")
	opts.resumePath = filepath.Join(dir, "B.data")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := run(ctx, opts, io.Discard)
	if err == nil || strings.Contains(err.Error(), "name the log") || !strings.Contains(err.Error(), "never renaming") {
		t.Fatalf("run = %v, want a -resume refusal that names the latest listed log and never advises a rename", err)
	}
}
