package journal

import "path/filepath"

// SplitAsSpelled splits path after its last separator into the directory
// that holds a journal or durable log and the file's name, without
// cleaning: the directory keeps every component the file system must
// resolve, or is "." when there is none. filepath.Dir cleans, and cleaning
// resolves "link/.." lexically to the link's parent while the file system
// climbs from the link's target; only the uncleaned spelling names the
// directory that really holds the file, so only it can be the one a
// temporary file is created in and the one flushed for the file's name to
// be durable (ADR 0018). It is string arithmetic only and touches no file.
func SplitAsSpelled(path string) (dir, name string) {
	dir, name = filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	return dir, name
}
