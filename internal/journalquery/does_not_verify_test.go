package journalquery_test

import (
	"bytes"
	"errors"
	"testing"
	"testing/iotest"

	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// TestAFileThatDoesNotVerifyIsRefusedAsSuch: a refusal of a journal or a
// durable log that does not verify matches journalquery.ErrDoesNotVerify,
// so a reader names it by its type (ADR 0017; ADR 0027), and a read fault
// never does (docs/manual/journal-query.md, "What can go wrong, and what the
// tool does").
func TestAFileThatDoesNotVerifyIsRefusedAsSuch(t *testing.T) {
	if _, err := journalquery.Load("journal", []byte("garbage")); !errors.Is(err, journalquery.ErrDoesNotVerify) {
		t.Errorf("a journal that does not verify = %v, want ErrDoesNotVerify", err)
	}
	log := buildLog(t, false, durableRecs()...)
	damaged := bytes.Replace(log, []byte(`"sequence":1`), []byte(`"sequence":7`), 1)
	if bytes.Equal(damaged, log) {
		t.Fatal("the fixture's log holds no first sequence to damage")
	}
	if _, err := journalquery.Load("run.log", damaged); !errors.Is(err, journalquery.ErrDoesNotVerify) {
		t.Errorf("a durable log that does not verify = %v, want ErrDoesNotVerify", err)
	}
	fault := errors.New("disk fault")
	if _, err := journalquery.LoadFrom("run.log", iotest.ErrReader(fault)); err == nil || errors.Is(err, journalquery.ErrDoesNotVerify) {
		t.Errorf("a read fault = %v, want a refusal that is not ErrDoesNotVerify", err)
	}
}
