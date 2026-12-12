package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestWriteJournalFlushesTheDirectoryThatHoldsTheJournal: a ".." after a
// symbolic link climbs from the link's target, so link/../run.journal lands
// in the target's parent (ADR 0018). The temporary file and the directory
// flushed after the link must both be that directory, resolved as spelled,
// not the link's parent that cleaning the path would name. The link's parent
// is made unreadable, so flushing it fails while flushing the journal's own
// directory succeeds.
func TestWriteJournalFlushesTheDirectoryThatHoldsTheJournal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions and symbolic links differ on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits this test relies on")
	}
	root := t.TempDir()
	nested := filepath.Join(root, "other", "nested")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("make the link's target: %v", err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(nested, link); err != nil {
		t.Fatalf("link: %v", err)
	}
	// Traversable but not readable: a path through root still resolves,
	// but root itself cannot be opened to be flushed.
	if err := os.Chmod(root, 0o300); err != nil {
		t.Fatalf("make the link's parent unreadable: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	sep := string(filepath.Separator)
	path := link + sep + ".." + sep + "run.journal"

	at := time.Unix(0, 0).UTC()
	payload := json.RawMessage(`{}`)
	envelope := event.Envelope{
		ID:                "evt-1",
		Type:              "test.event",
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		SchemaVersion:     1,
		EventTime:         at,
		RecordedAt:        at,
		Sequence:          1,
		Source:            "fixture",
		StrategyVersion:   "boost/1.0.0+test",
		ConfigurationHash: "sha256:abc",
		PayloadHash:       event.HashPayload(payload),
		Payload:           payload,
	}
	header := journal.NewHeader("sha256:abc", "boost/1.0.0+test", at, at)
	entries := []journal.Entry{{Kind: journal.KindInput, Envelope: envelope}}
	if err := writeJournal(path, header, entries); err != nil {
		t.Fatalf("writeJournal(%s) = %v, want the journal installed and its own directory flushed", path, err)
	}
	left, err := os.ReadDir(filepath.Join(root, "other"))
	if err != nil {
		t.Fatalf("read the holding directory: %v", err)
	}
	var names []string
	for _, entry := range left {
		names = append(names, entry.Name())
	}
	if want := []string{"nested", "run.journal"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("the holding directory has %v, want %v: the journal in the link target's parent and no temporary file left", names, want)
	}
}
