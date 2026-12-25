package main

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// folderNames returns the sorted names in dir.
func folderNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

// approvalFolder returns a log to approve from and an empty approvals folder
// beside it.
func approvalFolder(t *testing.T) (logPath, approvals string) {
	t.Helper()
	dir := t.TempDir()
	logPath = killSwitchLog(t, dir, "joint")
	approvals = filepath.Join(dir, "approvals")
	if err := os.Mkdir(approvals, 0o700); err != nil {
		t.Fatal(err)
	}
	return logPath, approvals
}

// TestAnApprovalFailedBeforePublicationLeavesNothing: an approval is
// evidence (ADR 0018), so a flush of its contents that fails leaves no file
// at its name, and no temporary file behind, and nothing is reported
// written.
func TestAnApprovalFailedBeforePublicationLeavesNothing(t *testing.T) {
	original := flushFile
	t.Cleanup(func() { flushFile = original })
	flushFile = func(*os.File) error { return errors.New("injected file flush fault") }

	logPath, approvals := approvalFolder(t)
	approval := filepath.Join(approvals, "a.json")
	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approval, "-at", at)
	if err == nil || !strings.Contains(err.Error(), "injected file flush fault") || strings.Contains(out, "wrote") {
		t.Fatalf("a failed flush: printed %q, err %v; want the fault and nothing reported written", out, err)
	}
	if names := folderNames(t, approvals); len(names) != 0 {
		t.Errorf("a failed flush left %v in the approvals folder, want nothing", names)
	}
}

// TestAnApprovalIsPublishedWholeAndPrivate: a published approval is mode
// 0600, holds the whole approval, and no temporary file is left beside it.
func TestAnApprovalIsPublishedWholeAndPrivate(t *testing.T) {
	logPath, approvals := approvalFolder(t)
	approval := filepath.Join(approvals, "a.json")
	if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approval, "-at", at); err != nil {
		t.Fatal(err)
	}
	if names := folderNames(t, approvals); len(names) != 1 || names[0] != "a.json" {
		t.Errorf("the approvals folder holds %v, want only a.json", names)
	}
	info, err := os.Stat(approval)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("approval mode %v, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(approval)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(raw), "}\n") {
		t.Errorf("approval %q is not one whole line of JSON", raw)
	}
}

// TestAnExistingApprovalIsNeverOverwritten: an approval already at the name
// keeps its bytes, and the refused attempt leaves no temporary file.
func TestAnExistingApprovalIsNeverOverwritten(t *testing.T) {
	logPath, approvals := approvalFolder(t)
	approval := filepath.Join(approvals, "a.json")
	if err := os.WriteFile(approval, []byte("earlier evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approval, "-at", at)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err %v, want the existing approval refused", err)
	}
	raw, err := os.ReadFile(approval)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "earlier evidence\n" {
		t.Errorf("the existing approval now holds %q", raw)
	}
	if names := folderNames(t, approvals); len(names) != 1 {
		t.Errorf("the approvals folder holds %v, want only the existing approval", names)
	}
}

// TestAnApprovalWhoseFolderFlushFailsSaysItIsWritten: the directory flush
// comes after the approval is at its name, so the refusal says so.
func TestAnApprovalWhoseFolderFlushFailsSaysItIsWritten(t *testing.T) {
	original := syncDirectory
	t.Cleanup(func() { syncDirectory = original })
	syncDirectory = func(string) error { return errors.New("injected flush fault") }

	logPath, approvals := approvalFolder(t)
	approval := filepath.Join(approvals, "a.json")
	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", approval, "-at", at)
	if err == nil || !strings.Contains(err.Error(), "the approval is already written at "+approval) {
		t.Errorf("err %v, want it to say the approval is already written", err)
	}
	if names := folderNames(t, approvals); len(names) != 1 || names[0] != "a.json" {
		t.Errorf("the approvals folder holds %v, want only a.json", names)
	}
	// The approval is whole at its name, so what it states is still printed:
	// here the kill switch the run left engaged.
	if !strings.Contains(out, "wrote "+approval) || !strings.Contains(out, "the kill switch was engaged when it ended") {
		t.Errorf("printed %q, want the approval's description despite the failed folder flush", out)
	}

	first := filepath.Join(approvals, "first.json")
	out, err = invoke(t, "approve", "-first-run", "-state-dir", filepath.Dir(first), "-account", "joint", "-by", "owner", "-positions", "SPY=7", "-cash", "100", "-currency", "USD", "-out", first, "-at", at)
	if err == nil || !strings.Contains(err.Error(), "the approval is already written at "+first) {
		t.Errorf("first run: err %v, want it to say the approval is already written", err)
	}
	if !strings.Contains(out, "holdings SPY 7") || !strings.Contains(out, "wrote "+first) {
		t.Errorf("first run: printed %q, want the book and the approval's path despite the failed folder flush", out)
	}
}

// TestARecordCollisionSaysHowToStateADistinctTime: a fixed -at names the
// same file again, so the advice is a distinct -at, not waiting a second.
func TestARecordCollisionSaysHowToStateADistinctTime(t *testing.T) {
	inbox := t.TempDir()
	args := []string{"kill-switch", "-inbox", inbox, "-account", "joint", "-state", "engaged", "-by", "owner", "-detail", "x", "-at", at}
	if _, err := invoke(t, args...); err != nil {
		t.Fatal(err)
	}
	_, err := invoke(t, args...)
	if err == nil || strings.Contains(err.Error(), "record it again a second later") {
		t.Fatalf("err %v, want the collision refused without the old advice", err)
	}
	// The record already there may be this same instruction, linked by an
	// earlier run whose flush failed: recording it again at another time
	// would deliver it twice, so the check comes before the new time.
	msg := err.Error()
	check, again := strings.Index(msg, "do not record it again if it is this same instruction"), strings.Index(msg, "-at a later second than "+at)
	if check < 0 || again < 0 || check > again || !strings.Contains(msg, "check it, the inbox and the run's durable log") {
		t.Errorf("err %v, want it to say to check the record there, and not to record the same instruction again, before advising a later -at", err)
	}
}

// TestARecordWhoseInboxFlushFailsMayBePublished: the inbox flush comes
// after the record is at its name, where the engine may already take it, so
// the refusal says to check the inbox and the durable log before retrying.
func TestARecordWhoseInboxFlushFailsMayBePublished(t *testing.T) {
	original := syncDirectory
	t.Cleanup(func() { syncDirectory = original })
	syncDirectory = func(string) error { return errors.New("injected flush fault") }

	inbox := t.TempDir()
	_, err := invoke(t, "kill-switch", "-inbox", inbox, "-account", "joint", "-state", "engaged", "-by", "owner", "-detail", "x", "-at", at)
	if err == nil {
		t.Fatal("a failed inbox flush was not reported")
	}
	for _, want := range []string{"may already be published", "check the inbox", "durable log", "before recording it again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %v, want it to say %q", err, want)
		}
	}
}
