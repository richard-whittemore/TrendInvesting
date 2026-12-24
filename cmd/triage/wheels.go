package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// toolRequirements are the hash-pinned requirements of the Python tools make
// check installs on first use (docs/dependency-policy.md, "Ruff" and
// "ruamel.yaml").
var toolRequirements = []string{"scripts/ruff/requirements.txt", "scripts/ci-jobs/requirements.txt"}

// wheelTimeout bounds each attempt to download the wheels, as the installers
// bound theirs (docs/development.md, "Retried downloads").
const wheelTimeout = 5 * time.Minute

// maxPipCause is the most of pip's output carried from one attempt: its end,
// where pip says why it failed.
const maxPipCause = 2 << 10

// fetchWheels downloads the pinned wheels into the gate's folder, where the
// gate's offline commands install them from (TI_WHEEL_DIR). tree must be a
// checkout of main that no session has written in: its requirements say what
// is fetched. The wheels already in the folder are tried first, with no
// index, and the index is asked if that fails for any reason
// (docs/manual/alerts-and-dashboard.md, "Alerts analysed by Claude"). Both
// ways pip checks every wheel's SHA-256 and takes only wheels, so no package
// code runs. Each failed attempt's error carries the end of what pip
// printed, and a folder that did not serve when the index then did is said in
// the poll's log, as a wheel there failing its hash means the folder was
// changed or damaged. The folder is replaced only once the download is whole;
// the gate user may read it, never change it. A tree with no requirements
// file needs no wheel.
func (w *gitWorkspace) fetchWheels(ctx context.Context, tree string) error {
	var requirements []string
	for _, name := range toolRequirements {
		path := filepath.Join(tree, name)
		if _, err := os.Stat(path); err == nil {
			requirements = append(requirements, "-r", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return errors.New("a requirements file could not be read")
		}
	}
	if len(requirements) == 0 {
		return nil
	}
	dir := w.gate.wheels()
	next := dir + ".next"
	if err := os.RemoveAll(next); err != nil {
		return errors.New("the wheels' folder could not be cleared")
	}
	defer func() { _ = os.RemoveAll(next) }()
	// -I: no module of the folder it runs in is imported.
	args := append([]string{"-I", "-m", "pip", "download", "--quiet", "--disable-pip-version-check", "--no-input",
		"--retries", "5", "--require-hashes", "--only-binary", ":all:", "--no-deps", "--dest", next}, requirements...)
	python, err := w.gatePython()
	if err != nil {
		return err
	}
	download := func(extra ...string) error {
		ctx, cancel := context.WithTimeout(ctx, wheelTimeout)
		defer cancel()
		out, err := w.run.Run(ctx, w.gate.root, w.wheelEnv(), python, append(slices.Clip(args), extra...)...)
		if cause := pipCause(out); err != nil && cause != "" {
			return fmt.Errorf("%w (pip: %s)", err, cause)
		}
		return err
	}
	if folderErr := download("--no-index", "--find-links", dir); folderErr != nil {
		// Nothing the failed attempt left is kept.
		if err := os.RemoveAll(next); err != nil {
			return errors.New("the wheels' folder could not be cleared")
		}
		if err := download(); err != nil {
			return fmt.Errorf("pip download failed: %w; the folder's wheels did not serve: %w", err, folderErr)
		}
		if w.log != nil {
			_, _ = fmt.Fprintf(w.log, "triage: the gate folder's wheels did not serve, so they were downloaded from the index: %v\n", folderErr)
		}
	}
	entries, err := os.ReadDir(next)
	if err != nil {
		return errors.New("the downloaded wheels could not be read")
	}
	for _, e := range entries {
		//nolint:gosec // G302: the gate user, in the gate's group, reads the wheels; no one else can reach the gate's folder (mode 750).
		if err := os.Chmod(filepath.Join(next, e.Name()), 0o640); err != nil {
			return errors.New("a wheel's mode could not be set")
		}
	}
	//nolint:gosec // G302: as above.
	if err := os.Chmod(next, 0o750); err != nil {
		return errors.New("the wheels' folder's mode could not be set")
	}
	// Not atomic: an interruption here leaves no folder, so the gate's
	// installers fail closed until the next Prepare fetches it again.
	if err := os.RemoveAll(dir); err != nil {
		return errors.New("the earlier wheels could not be removed")
	}
	if err := os.Rename(next, dir); err != nil {
		return errors.New("the wheels could not be moved into place")
	}
	return nil
}

// pipCause is the last maxPipCause bytes of what pip printed, on one line.
// It is the one command output an error carries (execRunner): pip is given
// only main's requirements and the folder or the index, never the journal.
func pipCause(out string) string {
	var lines []string
	for line := range strings.Lines(out) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	s := strings.Join(lines, " | ")
	return strings.ToValidUTF8(s[max(0, len(s)-maxPipCause):], "")
}

// gatePython is the first executable python3 on the gate's PATH, by
// absolute path, so the interpreter that fetches the wheels is, as far as the
// job can tell, the one the gate installs them with, and a platform wheel
// fits it (a bare name would be looked up on the job's own PATH). If the
// gate's own lookup differs and no fetched wheel fits its interpreter, its
// install, which has no index, fails closed. None on the gate's PATH is an
// error: the gate could not install them either. With no gate PATH set,
// python3 by name.
func (w *gitWorkspace) gatePython() (string, error) {
	if w.gate.path == "" {
		return "python3", nil
	}
	for _, d := range filepath.SplitList(w.gate.path) {
		p := filepath.Join(d, "python3")
		if info, err := os.Stat(p); err == nil && filepath.IsAbs(p) && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	return "", errors.New("no python3 on the gate's PATH")
}

// wheelEnv is the job's environment with the gate's PATH, which pip and the
// interpreter gatePython names then see.
func (w *gitWorkspace) wheelEnv() []string {
	if w.gate.path == "" {
		return w.env
	}
	env := make([]string, 0, len(w.env)+1)
	for _, kv := range w.env {
		if !strings.HasPrefix(kv, "PATH=") {
			env = append(env, kv)
		}
	}
	return append(env, "PATH="+w.gate.path)
}
