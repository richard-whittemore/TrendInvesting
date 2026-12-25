package restart

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
)

// readDir lists the quarantine folder. It is a variable only so a test can
// force a listing fault; production never swaps it.
var readDir = os.ReadDir

// QuarantineLayoutError is a quarantine entry that is not a plain folder
// (a regular file, a symbolic link or anything else). It is its own result,
// never a blocker named "quarantine", so the refusal says what is there.
type QuarantineLayoutError struct {
	Path string
	Kind string
}

func (e *QuarantineLayoutError) Error() string {
	return fmt.Sprintf("%s is a %s, not a plain folder", e.Path, e.Kind)
}

// QuarantineBlockers lists, in name order, every entry of stateDir's
// quarantine folder, each of which stops a Boost start: a log set aside
// under any spelling (run-7.log, run-7.log.gz, run-7.LOG) or any other
// entry, which is ambiguous. A log set aside in quarantine may hold state
// the next start would lose, so its presence alone refuses; stop for
// a person (docs/manual/restart.md "A log set aside in quarantine"; fail
// closed, AGENTS.md). A folder named quarantine under any letter case
// counts (Quarantine, QUARANTINE); an entry of one not spelled exactly
// "quarantine" is listed with that folder's spelling in front, as in
// Quarantine/run-7.log. Paths are stateDir as spelled plus the folder's
// name, never cleaned, so link/.. climbs from the link's target as the
// log's own creation does. It reads entries' names and types only, never
// a log's contents or times. An absent folder blocks nothing; one that
// cannot be inspected or listed is an error, never none. An empty stateDir
// names no folder (a separator would make it the file system root), so it
// is an error too.
func QuarantineBlockers(stateDir string) ([]string, error) {
	if stateDir == "" {
		return nil, errors.New("cannot read the quarantine folder: the state directory is empty")
	}
	root := stateDir
	if !strings.HasSuffix(root, string(os.PathSeparator)) {
		root += string(os.PathSeparator)
	}
	top, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", root, err)
	}
	var blockers []string
	for _, folder := range top {
		name := folder.Name()
		if !strings.EqualFold(name, "quarantine") {
			continue
		}
		entries, err := quarantineEntries(root + name)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if name != "quarantine" {
				entry = name + "/" + entry
			}
			blockers = append(blockers, entry)
		}
	}
	sort.Strings(blockers)
	return blockers, nil
}

// quarantineEntries lists the names in the one quarantine folder at path,
// which the state directory's listing just named: one that cannot then be
// inspected, gone included, is an error, never none.
func quarantineEntries(path string) ([]string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	if !info.IsDir() {
		return nil, &QuarantineLayoutError{Path: path, Kind: kindOf(info.Mode())}
	}
	entries, err := readDir(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, nil
}

func kindOf(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeSymlink != 0:
		return "symbolic link"
	case mode.IsRegular():
		return "regular file"
	default:
		return "special file"
	}
}

// QuarantineRefusal turns QuarantineBlockers' answer for dir into
// the refusal a person reads, or nil when nothing blocks.
func QuarantineRefusal(prog, dir string) error {
	const follow = `stop for a person and follow docs/manual/restart.md "A log set aside in quarantine"`
	q := dir
	if !strings.HasSuffix(q, string(os.PathSeparator)) {
		q += string(os.PathSeparator)
	}
	q += "quarantine"
	blockers, err := QuarantineBlockers(dir)
	var layout *QuarantineLayoutError
	switch {
	case errors.As(err, &layout):
		return fmt.Errorf("%s: %s is a %s, not a plain folder, so no Boost start goes on: %s", prog, layout.Path, layout.Kind, follow)
	case err != nil:
		return fmt.Errorf("%s: %w; no Boost start goes on: %s", prog, err, follow)
	case len(blockers) > 0:
		quoted := make([]string, len(blockers))
		for i, b := range blockers {
			quoted[i] = strconv.Quote(b)
		}
		return fmt.Errorf("%s: %s holds %s, set aside, so no Boost start goes on: %s", prog, q, strings.Join(quoted, ", "), follow)
	}
	return nil
}
