package restart_test

import (
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// resumedRun is a synthetic log X: a configuration and an approval, then a
// decision, each its own record, so its two groups hold three records.
func resumedRun(t *testing.T) journal.Recovery {
	t.Helper()
	x := run(t, "x.log", "")
	x.Header = journal.NewLogHeader(appliedHash, boostVersion)
	decision := recorded(t, journal.KindDecision, "decided:x", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, event.OperatorRunApprovedPayload{AccountID: "joint"})
	x.Entries = append(x.Entries, decision)
	return x
}

func withEntries(r journal.Recovery, entries []journal.Entry) journal.Recovery {
	r.Entries = append([]journal.Entry(nil), entries...)
	return r
}

// A set-aside log is of the resumed run's start only when it has the same
// header and the same first committed entry, as a resume's copy has (ADR
// 0027 §6); another header or another first entry is another start.
func TestASetAsideLogOfAnotherStartIsNotOfTheResumedRunsStart(t *testing.T) {
	x := resumedRun(t)
	otherHeader := x
	otherHeader.Header.StrategyVersion += "-other"
	if restart.OfStart(x, otherHeader) {
		t.Error("a log under another header is of X's start")
	}
	otherFirst := withEntries(x, x.Entries)
	otherFirst.Entries[0] = configOf(t, "y.log", "joint", event.TradingModePaper)
	if restart.OfStart(x, otherFirst) {
		t.Error("a log with another first entry is of X's start")
	}
	if !restart.OfStart(x, withEntries(x, nil)) {
		t.Error("a header alone under X's header is not of X's start")
	}
}

// Of X's start is decided on the first entry alone: a log that shares it
// and differs later is still of X's start (a fork), never another start.
func TestASetAsideLogThatSharesTheFirstEntryAndDiffersLaterIsOfTheStart(t *testing.T) {
	x := resumedRun(t)
	fork := withEntries(x, x.Entries)
	fork.Entries[1] = recorded(t, journal.KindInput, "approved:fork", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, event.OperatorRunApprovedPayload{AccountID: "joint"})
	if !restart.OfStart(x, fork) {
		t.Error("a fork after the first entry is not of X's start")
	}
	if !restart.ContinuesStart(x, fork) {
		t.Error("a fork after the first entry is not found as continuing X")
	}
}

// A longer log of X's start continued X (a resume of X, or a chain through
// it): it holds what X does not.
func TestASetAsideLogThatContinuesTheResumedRunIsFound(t *testing.T) {
	x := resumedRun(t)
	more := recorded(t, journal.KindInput, "later:x", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, event.OperatorRunApprovedPayload{AccountID: "joint"})
	longer := withEntries(x, append(append([]journal.Entry(nil), x.Entries...), more))
	if !restart.OfStart(x, longer) || !restart.ContinuesStart(x, longer) {
		t.Error("a longer log of X's start is not found as continuing X")
	}
}

// A non-stopped committed prefix of X, X's equal included, holds nothing
// beyond X: an abandoned copy, or the log X resumed.
func TestASetAsideLogWithinTheResumedRunIsNot(t *testing.T) {
	x := resumedRun(t)
	for n := 0; n <= len(x.Entries); n++ {
		if restart.ContinuesStart(x, withEntries(x, x.Entries[:n])) {
			t.Errorf("a prefix of %d entries is found as continuing X", n)
		}
	}
}

// A stopped copy is a run that ended, never assumed harmless, even equal
// to X.
func TestASetAsideStoppedCopyIsFound(t *testing.T) {
	x := resumedRun(t)
	stopped := withEntries(x, x.Entries)
	stopped.Stopped = true
	if !restart.ContinuesStart(x, stopped) {
		t.Error("a stopped copy equal to X is not found")
	}
}
