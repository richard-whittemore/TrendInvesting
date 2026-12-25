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
// quarantine folder that stops a Boost start: a name ending .log, or an
// entry that is not a regular file. A log set aside in quarantine may hold
// state the next start would lose, so its presence alone refuses; stop for
// a person (docs/manual/restart.md "A log set aside in quarantine"; fail
// closed, AGENTS.md). The path is stateDir as spelled plus "quarantine",
// never cleaned, so link/.. climbs from the link's target as the log's own
// creation does. It reads entries' names and types only, never a log's
// contents or times. An absent folder blocks nothing; one that cannot be
// inspected or listed is an error, never none.
func QuarantineBlockers(stateDir string) ([]string, error) {
	path := stateDir
	if !strings.HasSuffix(path, string(os.PathSeparator)) {
		path += string(os.PathSeparator)
	}
	path += "quarantine"
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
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
	var blockers []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".log") || !entry.Type().IsRegular() {
			blockers = append(blockers, entry.Name())
		}
	}
	sort.Strings(blockers)
	return blockers, nil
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
		return fmt.Errorf("%s: %s is a %s, not a plain folder, so no Boost start goes on: %s", prog, q, layout.Kind, follow)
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
