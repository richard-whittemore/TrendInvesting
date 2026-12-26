package restart_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// otherInput is an input that is neither a configuration nor an approval.
func otherInput(t *testing.T, id string) journal.Entry {
	t.Helper()
	return recorded(t, journal.KindInput, id, event.KillSwitchEventType, event.KillSwitchSchemaVersion, struct{}{})
}

// misplaced is run(name, previous) with before inserted between its
// configuration and its approval, so the approval is not its second record.
func misplaced(t *testing.T, name, previous string, before ...journal.Entry) journal.Recovery {
	t.Helper()
	r := run(t, name, previous)
	entries := append([]journal.Entry{r.Entries[0]}, before...)
	r.Entries = append(entries, r.Entries[1:]...)
	return r
}

// recordingReader is reader(logs) that also notes each name it is asked for.
func recordingReader(logs map[string]journal.Recovery, asked map[string]bool) restart.LogReader {
	read := reader(logs)
	return func(name string) (journal.Recovery, error) {
		asked[name] = true
		return read(name)
	}
}

// wantMisplaced checks that err is the misplaced-approval break at run, with
// intact the runs newer than it.
func wantMisplaced(t *testing.T, err error, run string, intact []string) {
	t.Helper()
	var broken *restart.ChainError
	if !errors.As(err, &broken) {
		t.Fatalf("err = %v, want a *restart.ChainError", err)
	}
	if broken.Run != run || broken.Previous != "" || broken.Cause != restart.CauseApproval {
		t.Fatalf("break = run %q, previous %q, cause %q; want run %q, no previous, cause %q", broken.Run, broken.Previous, broken.Cause, run, restart.CauseApproval)
	}
	for _, want := range []string{"approved:" + run, "not its second record", "ADR 0027, amended 2026-10-17", "stop for a person"} {
		if !strings.Contains(broken.Reason, want) {
			t.Errorf("reason does not say %q: %s", want, broken.Reason)
		}
	}
	if got := names(broken.Intact); !slices.Equal(got, intact) {
		t.Errorf("intact = %v, want %v", got, intact)
	}
}

// TestFollowChainRefusesAMisplacedApprovalInTheCurrentLog: the engine applies
// an approval only as the log's second record, straight after its
// configuration (ADR 0027, amended 2026-10-17), so one anywhere else names no
// earlier run the engine started from. The chain is broken at that log,
// before the log it names is read, so no other log's equity or costs join
// the history (fail closed, AGENTS.md).
func TestFollowChainRefusesAMisplacedApprovalInTheCurrentLog(t *testing.T) {
	notFirst := run(t, "b.log", "a.log")
	notFirst.Entries = []journal.Entry{otherInput(t, "x"), notFirst.Entries[1], notFirst.Entries[0]}
	cases := map[string]journal.Recovery{
		"after another input":                  misplaced(t, "b.log", "a.log", otherInput(t, "x")),
		"at another index":                     misplaced(t, "b.log", "a.log", otherInput(t, "x"), otherInput(t, "y")),
		"second but not after a configuration": notFirst,
		"a first run's approval out of place":  misplaced(t, "b.log", "", otherInput(t, "x")),
	}
	for name, current := range cases {
		t.Run(name, func(t *testing.T) {
			asked := map[string]bool{}
			chain, err := restart.FollowChain("b.log", recordingReader(map[string]journal.Recovery{"a.log": run(t, "a.log", ""), "b.log": current}, asked))
			if chain != nil {
				t.Fatalf("chain = %v, want none", names(chain))
			}
			wantMisplaced(t, err, "b.log", nil)
			if asked["a.log"] {
				t.Error("a.log, named by the misplaced approval, was read")
			}
		})
	}
}

// TestFollowChainNeverFollowsAMisplacedApprovalToALogThatIsBroken: the log a
// misplaced approval names is never read, so its being missing or changed is
// not what the break reports: the break is at the log holding the approval.
func TestFollowChainNeverFollowsAMisplacedApprovalToALogThatIsBroken(t *testing.T) {
	changed := run(t, "a.log", "")
	changed.FinalRecordHash = hashOf("zz")
	for name, logs := range map[string]map[string]journal.Recovery{
		"missing": {"b.log": misplaced(t, "b.log", "a.log", otherInput(t, "x"))},
		"changed": {"a.log": changed, "b.log": misplaced(t, "b.log", "a.log", otherInput(t, "x"))},
	} {
		t.Run(name, func(t *testing.T) {
			asked := map[string]bool{}
			_, err := restart.FollowChain("b.log", recordingReader(logs, asked))
			wantMisplaced(t, err, "b.log", nil)
			if asked["a.log"] {
				t.Error("a.log was read")
			}
		})
	}
}

// TestFollowChainRefusesAMisplacedApprovalInAnEarlierLog: an earlier log
// holding a misplaced approval is the break, the runs newer than it intact,
// and the log it names is not read.
func TestFollowChainRefusesAMisplacedApprovalInAnEarlierLog(t *testing.T) {
	asked := map[string]bool{}
	logs := map[string]journal.Recovery{"a.log": run(t, "a.log", ""), "b.log": misplaced(t, "b.log", "a.log", otherInput(t, "x")), "c.log": run(t, "c.log", "b.log")}
	_, err := restart.FollowChain("c.log", recordingReader(logs, asked))
	wantMisplaced(t, err, "b.log", []string{"c.log"})
	if asked["a.log"] {
		t.Error("a.log was read")
	}
}

// TestFollowChainOrdersApprovalChecksAsTheEngineDoes: each approval input is
// checked in log order as the engine's resume checks it: a second approval
// first, then the placement of the first, then the rest of the engine's
// checks, its decoding among them.
func TestFollowChainOrdersApprovalChecksAsTheEngineDoes(t *testing.T) {
	const two, unread = "more than one run approval", "every key is required"
	placed := run(t, "b.log", "a.log")
	ap := placed.Entries[1]
	bad := ap
	bad.Envelope.Payload = []byte(`{}`)
	cfg := placed.Entries[0]
	x := otherInput(t, "x")
	for name, c := range map[string]struct {
		entries []journal.Entry
		want    string
	}{
		"second approval misplaced": {[]journal.Entry{cfg, ap, x, ap}, two},
		"first approval misplaced":  {[]journal.Entry{cfg, x, ap, ap}, "not its second record"},
		"placed and unreadable":     {[]journal.Entry{cfg, bad}, unread},
		"misplaced and unreadable":  {[]journal.Entry{cfg, x, bad}, "not its second record"},
		"unreadable, then a second": {[]journal.Entry{cfg, bad, ap}, unread},
	} {
		t.Run(name, func(t *testing.T) {
			current := journal.Recovery{Entries: c.entries, FinalRecordHash: hashOf("b.log")}
			_, err := restart.FollowChain("b.log", reader(map[string]journal.Recovery{"a.log": run(t, "a.log", ""), "b.log": current}))
			var broken *restart.ChainError
			if !errors.As(err, &broken) || broken.Run != "b.log" || broken.Cause != restart.CauseApproval || !strings.Contains(broken.Reason, c.want) {
				t.Fatalf("err = %v, want an approval break at b.log saying %q", err, c.want)
			}
		})
	}
}

// TestFollowChainReadsOnlyAnApprovalInput: a record of the approval's type
// that is not an input is not the approval the engine read, so it neither
// takes the second record's place nor counts as a second approval.
func TestFollowChainReadsOnlyAnApprovalInput(t *testing.T) {
	placed := run(t, "b.log", "a.log")
	decision := placed.Entries[1]
	decision.Kind = journal.KindDecision
	before := journal.Recovery{Entries: []journal.Entry{placed.Entries[0], decision, placed.Entries[1]}, FinalRecordHash: hashOf("b.log")}
	_, err := restart.FollowChain("b.log", reader(map[string]journal.Recovery{"a.log": run(t, "a.log", ""), "b.log": before}))
	wantMisplaced(t, err, "b.log", nil)
	after := run(t, "b.log", "a.log", decision)
	if chain, err := restart.FollowChain("b.log", reader(map[string]journal.Recovery{"a.log": run(t, "a.log", ""), "b.log": after})); err != nil || len(chain) != 2 {
		t.Fatalf("chain = %v, err = %v; want a.log then b.log", names(chain), err)
	}
}

// TestChainHeadKeepsALogWithAMisplacedApprovalAsTheHead: a misplaced
// approval still names its previous log when the head is found with a
// whole-log start read, so the log holding it stays the head and following
// the chain from it refuses it. Otherwise the log it names, restored with a
// newer time, would stand as the head with a whole history and the break
// would go unseen.
func TestChainHeadKeepsALogWithAMisplacedApprovalAsTheHead(t *testing.T) {
	at := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)
	logs := map[string]journal.Recovery{"a.log": run(t, "a.log", ""), "b.log": misplaced(t, "b.log", "a.log", otherInput(t, "x"))}
	files := []restart.LoggedFile{{Name: "a.log", Modified: at.Add(time.Hour)}, {Name: "b.log", Modified: at}}
	whole := func(name string) (journal.Recovery, error) { return logs[name], nil }
	head, newer, err := restart.ChainHead(files, whole, whole)
	if err != nil || head != "b.log" || newer != "a.log" {
		t.Fatalf("head = %q, newer = %q, err = %v; want b.log, with a.log newer", head, newer, err)
	}
	_, err = restart.FollowChain(head, reader(logs))
	wantMisplaced(t, err, "b.log", nil)
}
