package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The gate has no network, so its commands are pointed at the folder of
// pinned wheels the job filled, which they may read and not write
// (docs/manual/alerts-and-dashboard.md, "What the session and the gate can
// and cannot do").
func TestTheGateCommandReadsThePinnedWheels(t *testing.T) {
	g := &gateBox{user: "ti-triage-gate", root: "/Users/Shared/ti-triage-gate", path: "/usr/bin:/bin",
		sudo: "/usr/bin/sudo", sandboxExec: "/usr/bin/sandbox-exec"}
	run := "/Users/Shared/ti-triage-gate/runs/r1"
	_, args := g.command(run, "tree", run+"/launched-1", []string{"make", "check"}, nil)
	if !slices.Contains(args, "TI_WHEEL_DIR=/Users/Shared/ti-triage-gate/wheels") {
		t.Errorf("no TI_WHEEL_DIR in %q", args)
	}
	profile := args[5]
	if !strings.Contains(profile, `(allow file-read* (subpath "/Users/Shared/ti-triage-gate/wheels"))`) {
		t.Errorf("the profile does not let the wheels be read:\n%s", profile)
	}
	if strings.Contains(profile, `(allow file-write* (subpath "/Users/Shared/ti-triage-gate/wheels")`) {
		t.Errorf("the profile lets the wheels be written:\n%s", profile)
	}
}

// pipStandIn records pip's commands and writes the wheel it was asked for.
// A command with no index fails with localErr, after a short wait and writing
// a part of the download; every other command, and that one when localErr is
// nil, fails with err.
type pipStandIn struct {
	argv      []string
	calls     [][]string
	env       []string
	deadline  time.Time
	deadlines []time.Time // one a call, zero for none
	failedAt  time.Time   // when the command with no index failed
	localErr  error
	err       error
}

func (p *pipStandIn) Run(ctx context.Context, _ string, env []string, name string, args ...string) (string, error) {
	p.argv = append([]string{name}, args...)
	p.calls = append(p.calls, p.argv)
	p.env = env
	p.deadline, _ = ctx.Deadline()
	p.deadlines = append(p.deadlines, p.deadline)
	if p.err != nil && (p.localErr == nil || !slices.Contains(args, "--no-index")) {
		return "", p.err
	}
	dest := args[slices.Index(args, "--dest")+1]
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return "", err
	}
	if p.localErr != nil && slices.Contains(args, "--no-index") {
		if err := os.WriteFile(filepath.Join(dest, "partial.whl"), []byte("x"), 0o600); err != nil {
			return "", err
		}
		time.Sleep(20 * time.Millisecond)
		p.failedAt = time.Now()
		return "", p.localErr
	}
	return "", os.WriteFile(filepath.Join(dest, "new.whl"), []byte("x"), 0o600)
}

// The job downloads the pinned wheels hash-checked, from main's own
// requirements, into a folder that replaces the last one, readable by the
// gate's group.
func TestTheJobFetchesThePinnedWheelsHashChecked(t *testing.T) {
	tree, root := t.TempDir(), t.TempDir()
	for _, name := range toolRequirements {
		write(t, tree, name, "x==1\n")
	}
	write(t, root, "wheels/old.whl", "old")
	bin := t.TempDir()
	write(t, bin, "python3", "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, "python3"), 0o700); err != nil {
		t.Fatal(err)
	}
	pip := &pipStandIn{localErr: errors.New("exit status 1")}
	w := &gitWorkspace{run: pip, env: []string{"HOME=/Users/job", "PATH=/Users/job/bin:/usr/bin"},
		gate: &gateBox{root: root, path: strings.Join([]string{filepath.Join(bin, "missing"),
			filepath.Join(bin, "unrunnable"), filepath.Join(bin, "folder"), bin}, ":")}}
	// A python3 that is not an executable file is passed over, as exec does.
	write(t, bin, "unrunnable/python3", "#!/bin/sh\n")
	if err := os.MkdirAll(filepath.Join(bin, "folder", "python3"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := w.fetchWheels(context.Background(), tree); err != nil {
		t.Fatal(err)
	}
	// The gate's own python3 installs the wheels, so the same one fetches them.
	// The program is named by its absolute path: a bare name would be looked
	// up on the job's own PATH, whatever the child's environment says.
	if pip.argv[0] != filepath.Join(bin, "python3") {
		t.Errorf("pip ran with %q, want the gate's python3 %s", pip.argv[0], filepath.Join(bin, "python3"))
	}
	if !slices.Contains(pip.env, "PATH="+w.gate.path) || slices.Contains(pip.env, "PATH=/Users/job/bin:/usr/bin") {
		t.Errorf("pip ran with %q, want the gate's PATH alone", pip.env)
	}
	w.gate.path = filepath.Join(bin, "missing")
	if err := w.fetchWheels(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "python3") {
		t.Errorf("err %v, want no python3 on the gate's PATH refused", err)
	}
	if pip.deadline.IsZero() || pip.deadline.After(start.Add(wheelTimeout+time.Second)) {
		t.Errorf("the download's deadline %v is not bounded by %v", pip.deadline, wheelTimeout)
	}
	command := strings.Join(pip.argv, " ")
	for _, want := range []string{"python3 -I -m pip download", "--retries 5", "--require-hashes",
		"--only-binary :all:", "--no-deps",
		"-r " + filepath.Join(tree, toolRequirements[0]),
		"-r " + filepath.Join(tree, toolRequirements[1])} {
		if !strings.Contains(command, want) {
			t.Errorf("pip's command lacks %q: %s", want, command)
		}
	}
	info, err := os.Stat(filepath.Join(root, "wheels", "new.whl"))
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("the wheel: %v %v, want mode 640", info, err)
	}
	if _, err := os.Stat(filepath.Join(root, "wheels", "old.whl")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an earlier wheel was left: %v", err)
	}
}

// Wheels already in the folder that satisfy the pins are used with no index
// asked, still hash-checked, so an index fault stops no session.
func TestWheelsOnDiskAreUsedWithoutTheIndex(t *testing.T) {
	tree, root := t.TempDir(), t.TempDir()
	write(t, tree, toolRequirements[0], "x==1\n")
	write(t, root, "wheels/old.whl", "old")
	pip := &pipStandIn{}
	w := &gitWorkspace{run: pip, gate: &gateBox{root: root}}
	if err := w.fetchWheels(context.Background(), tree); err != nil {
		t.Fatal(err)
	}
	if len(pip.calls) != 1 {
		t.Fatalf("pip ran %d times, want once: %q", len(pip.calls), pip.calls)
	}
	command := strings.Join(pip.calls[0], " ")
	for _, want := range []string{"pip download", "--no-index", "--find-links " + filepath.Join(root, "wheels"),
		"--require-hashes", "--only-binary :all:", "--no-deps",
		"-r " + filepath.Join(tree, toolRequirements[0])} {
		if !strings.Contains(command, want) {
			t.Errorf("pip's command lacks %q: %s", want, command)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "wheels", "new.whl")); err != nil {
		t.Error(err)
	}
}

// A folder that cannot satisfy the pins sends the job to the index, with the
// same hash check, from an empty destination and under its own deadline.
func TestTheIndexIsAskedWhenTheWheelsOnDiskDoNotServe(t *testing.T) {
	tree, root := t.TempDir(), t.TempDir()
	write(t, tree, toolRequirements[0], "x==1\n")
	pip := &pipStandIn{localErr: errors.New("exit status 1")}
	w := &gitWorkspace{run: pip, gate: &gateBox{root: root}}
	start := time.Now()
	if err := w.fetchWheels(context.Background(), tree); err != nil {
		t.Fatal(err)
	}
	if len(pip.calls) != 2 || !slices.Contains(pip.calls[0], "--no-index") {
		t.Fatalf("want the folder tried, then the index: %q", pip.calls)
	}
	index := pip.calls[1]
	if slices.Contains(index, "--no-index") || slices.Contains(index, "--find-links") ||
		!slices.Contains(index, "--require-hashes") {
		t.Errorf("the index download is %q", index)
	}
	folder, own := pip.deadlines[0], pip.deadlines[1]
	if folder.IsZero() || folder.After(start.Add(wheelTimeout+time.Second)) {
		t.Errorf("the folder attempt's deadline %v is not bounded by %v", folder, wheelTimeout)
	}
	// A deadline shared with the folder attempt would end before this.
	if own.Before(pip.failedAt.Add(wheelTimeout)) {
		t.Errorf("the index download's deadline %v is not its own %v", own, wheelTimeout)
	}
	if _, err := os.Stat(filepath.Join(root, "wheels", "new.whl")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(root, "wheels", "partial.whl")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a part of the failed attempt was kept: %v", err)
	}
}

// A failed download is an error and leaves the folder as it was.
func TestAFailedWheelDownloadIsAnError(t *testing.T) {
	tree, root := t.TempDir(), t.TempDir()
	write(t, tree, toolRequirements[0], "x==1\n")
	write(t, root, "wheels/old.whl", "old")
	local, index := errors.New("hash mismatch"), errors.New("index unreachable")
	w := &gitWorkspace{run: &pipStandIn{localErr: local, err: index}, gate: &gateBox{root: root}}
	err := w.fetchWheels(context.Background(), tree)
	if !errors.Is(err, index) || !errors.Is(err, local) ||
		!strings.Contains(err.Error(), index.Error()) || !strings.Contains(err.Error(), local.Error()) {
		t.Fatalf("err %v, want both attempts' causes named", err)
	}
	if _, err := os.Stat(filepath.Join(root, "wheels", "old.whl")); err != nil {
		t.Error(err)
	}
}

// The requirements the job reads are the installers' own.
func TestTheToolRequirementsExist(t *testing.T) {
	for _, name := range toolRequirements {
		if _, err := os.Stat(filepath.Join("..", "..", name)); err != nil {
			t.Error(err)
		}
	}
}

// pythonStandIn runs pip's command on the stand-in and every other on inner.
type pythonStandIn struct {
	inner runner
	pip   *pipStandIn
}

func (p pythonStandIn) Run(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	if filepath.Base(name) == "python3" {
		return p.pip.Run(ctx, dir, env, name, args...)
	}
	return p.inner.Run(ctx, dir, env, name, args...)
}

// Prepare fills the wheels' folder from the fresh worktree of main, before
// any session writes in it, and fails when it cannot.
func TestPrepareFillsTheWheelsFromMain(t *testing.T) {
	w, r, origin := gitWorld(t)
	seed := filepath.Join(t.TempDir(), "other")
	mustGit(t, filepath.Dir(seed), "clone", "--quiet", origin, seed)
	write(t, seed, toolRequirements[0], "x==1\n")
	mustGit(t, seed, "add", ".")
	mustGit(t, seed, "commit", "--quiet", "-m", "requirements")
	mustGit(t, seed, "push", "--quiet", "origin", "main")
	pip := &pipStandIn{}
	w.run = pythonStandIn{inner: r, pip: pip}
	ctx := context.Background()
	dir, err := w.Prepare(ctx, "triage/alert-60")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Remove(ctx, dir)
	if !slices.Contains(pip.argv, filepath.Join(dir, toolRequirements[0])) {
		t.Errorf("pip was not given the worktree's requirements: %q", pip.argv)
	}
	pip.err = errors.New("no")
	if _, err := w.Prepare(ctx, "triage/alert-61"); err == nil || !strings.Contains(err.Error(), "wheels") {
		t.Errorf("err %v, want the wheels named", err)
	}
}
