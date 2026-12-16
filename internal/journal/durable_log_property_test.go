package journal_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// truncationCases fixes the random logs the truncation property runs over, so
// every run checks the same cases; a failure names its seed and length as the
// subtest. They stay short because the cost of cutting a log at every byte
// grows with the square of its length.
var truncationCases = []struct {
	seed   uint64
	groups int
}{{1, 0}, {2, 1}, {3, 1}, {4, 2}, {5, 2}, {6, 2}, {7, 2}, {8, 3}, {9, 3}, {10, 3}}

// errScriptedRefusal is a reducer's error for an input it refuses. The
// recorded run met it too, so a resume must not stop on it (ADR 0027 §6).
var errScriptedRefusal = errors.New("refused by the script")

// scriptedGroup is one input with the decisions it causes, exactly as the
// log must record them, and whether the handler also returns an error for it.
type scriptedGroup struct {
	entries []journal.Entry
	refused bool
}

// scriptedRun is a run whose every record the test chose, and what its log
// must hold. Nothing in it comes from RecoverLog.
type scriptedRun struct {
	groups []scriptedGroup
	// log is the uninterrupted log: the header, every group, then the mark of
	// a clean stop when the run recorded any group.
	log []byte
	// ends[n] is the log's length once its first n groups were durable, as
	// the disk held it then; ends[0] is the header's.
	ends []int
	// hashes[n] is the record hash of the last record in the first n groups,
	// chained here by ADR 0027 §2's formula; hashes[0] is "".
	hashes []string
}

func (r scriptedRun) entries(groups int) []journal.Entry {
	var out []journal.Entry
	for _, g := range r.groups[:groups] {
		out = append(out, g.entries...)
	}
	return out
}

// randomPayload is a JSON payload whose text tries to be mistaken for the
// log's own structure: line ends, commits and marks inside a string.
func randomPayload(t *testing.T, rng *rand.Rand) json.RawMessage {
	t.Helper()
	pieces := []string{"a", "\n", "\x00", `"`, `\`, "}}", "<&>", "é", " ", `{"commit":{"sequence":1`, stoppedMark(1, "sha256:0")}
	var text strings.Builder
	for range rng.IntN(5) {
		text.WriteString(pieces[rng.IntN(len(pieces))])
	}
	payload, err := json.Marshal(map[string]any{"n": rng.IntN(1000), "text": text.String()})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return payload
}

// newScriptedRun writes the log of count random groups, each one input and
// up to two decisions, and records what it must hold.
func newScriptedRun(t *testing.T, rng *rand.Rand, count int) scriptedRun {
	t.Helper()
	d := &disk{}
	log := createLog(t, d)
	run := scriptedRun{ends: []int{len(d.durable)}, hashes: []string{""}}
	previous := sha256.Sum256(event.CanonicalBytes(map[string]any{
		"log_version":        uint32(1),
		"chain_algorithm":    journal.LogChainAlgorithm,
		"configuration_hash": testConfigurationHash,
		"strategy_version":   testStrategyVersion,
	}))
	var decided uint64
	for i := range count {
		input := testEnvelope(uint64(i + 1))
		input.Payload = randomPayload(t, rng)
		input.PayloadHash = event.HashPayload(input.Payload)
		g := scriptedGroup{entries: []journal.Entry{{Kind: journal.KindInput, Envelope: input}}, refused: rng.IntN(4) == 0}
		for j := range rng.IntN(3) {
			decided++
			decision := decisionFor(input.Sequence, j)
			decision.Payload = randomPayload(t, rng)
			decision.PayloadHash = event.HashPayload(decision.Payload)
			decision.Sequence = decided
			decision.CausationID, decision.CorrelationID = input.ID, input.ID
			g.entries = append(g.entries, journal.Entry{Kind: journal.KindDecision, Envelope: decision})
		}
		for _, entry := range g.entries {
			previous = chainHash(previous, entry.Kind, entry.Envelope)
		}
		appendGroups(t, log, g.entries)
		run.groups = append(run.groups, g)
		run.ends = append(run.ends, len(d.durable))
		run.hashes = append(run.hashes, hashString(previous))
	}
	if count > 0 {
		if err := log.MarkStopped(); err != nil {
			t.Fatalf("MarkStopped() error = %v", err)
		}
	}
	run.log = d.durable
	return run
}

// scriptedHandler decides what the script says for each input in turn, so it
// is stateful: an input skipped, repeated or out of order is an error the
// script does not hold, and its decisions are then missing.
type scriptedHandler struct {
	groups []scriptedGroup
	next   int
}

func (h *scriptedHandler) Apply(_ context.Context, input event.Envelope) ([]event.Envelope, error) {
	if h.next >= len(h.groups) || h.groups[h.next].entries[0].Envelope.ID != input.ID {
		return nil, fmt.Errorf("input %s is not the script's input %d", input.ID, h.next+1)
	}
	g := h.groups[h.next]
	h.next++
	var decisions []event.Envelope
	for _, entry := range g.entries[1:] {
		decision := entry.Envelope
		// The recorder states these three; the handler leaves them unset.
		decision.Sequence, decision.CausationID, decision.CorrelationID = 0, "", ""
		decisions = append(decisions, decision)
	}
	if g.refused {
		return decisions, errScriptedRefusal
	}
	return decisions, nil
}

// wantRecovery is what the log's first cut bytes, at least a whole header,
// must recover to, and how many groups that is. It uses only the lengths the
// disk had at each flush, the script, and the count of line ends in the tail:
// every group whose commit is whole, newline included, is recovered, and
// anything after the last is a torn tail (ADR 0027 §5), except the whole mark
// of a clean stop, which is reported as that and is no torn tail (ADR 0027,
// amended 2026-12-15, "How it is read").
func (r scriptedRun) wantRecovery(cut int) (want journal.Recovery, groups int) {
	for groups+1 < len(r.ends) && r.ends[groups+1] <= cut {
		groups++
	}
	end := r.ends[groups]
	want = journal.Recovery{
		Header:          testLogHeader(),
		Entries:         r.entries(groups),
		FinalRecordHash: r.hashes[groups],
		Stopped:         groups > 0 && cut == len(r.log),
	}
	if cut > end && !want.Stopped {
		want.Torn = &journal.TornTail{Offset: int64(end), Length: int64(cut - end), Records: bytes.Count(r.log[end:cut], []byte("\n"))}
	}
	return want, groups
}

// checkRecovery fails unless got is want in every field.
func checkRecovery(t *testing.T, cut int, got, want journal.Recovery) {
	t.Helper()
	if len(got.Entries) != len(want.Entries) {
		t.Fatalf("cut at byte %d: recovered %d records, want the %d committed", cut, len(got.Entries), len(want.Entries))
	}
	for i := range want.Entries {
		if !reflect.DeepEqual(got.Entries[i], want.Entries[i]) {
			t.Fatalf("cut at byte %d: record %d is %s %s, want %s %s", cut, i+1, got.Entries[i].Kind, got.Entries[i].Envelope.ID, want.Entries[i].Kind, want.Entries[i].Envelope.ID)
		}
	}
	if got.Header != want.Header || got.FinalRecordHash != want.FinalRecordHash || got.Stopped != want.Stopped {
		t.Fatalf("cut at byte %d: header %+v, final hash %q, Stopped %t; want %+v, %q, %t", cut, got.Header, got.FinalRecordHash, got.Stopped, want.Header, want.FinalRecordHash, want.Stopped)
	}
	if (got.Torn == nil) != (want.Torn == nil) || got.Torn != nil && *got.Torn != *want.Torn {
		t.Fatalf("cut at byte %d: torn tail %+v, want %+v", cut, got.Torn, want.Torn)
	}
}

// checkResume resumes recovery, the log's first groups groups, into a new
// log, which must hold exactly their bytes; then it carries the run on to its
// end, and the new log must be the uninterrupted one, mark included (ADR 0027
// §6). A clean stop's mark is not a record, so Resume copies none: refusing a
// marked log is the engine's rule, made before Resume is called.
func (r scriptedRun) checkResume(t *testing.T, cut, groups int, recovery journal.Recovery) {
	t.Helper()
	d := &disk{}
	resumed := &scriptedHandler{groups: r.groups}
	log := createLog(t, d)
	recorder := journal.NewDurableRecorder(resumed, log, journal.DefaultMaxRecords)
	if err := journal.Resume(context.Background(), recorder, recorder, recovery); err != nil {
		t.Fatalf("cut at byte %d: Resume() error = %v", cut, err)
	}
	if want := r.log[:r.ends[groups]]; !bytes.Equal(d.durable, want) {
		t.Fatalf("cut at byte %d: the resumed log is\n%s\nwant the committed prefix\n%s", cut, d.durable, want)
	}
	for i, g := range r.groups[groups:] {
		_, err := recorder.Apply(context.Background(), g.entries[0].Envelope)
		if g.refused != errors.Is(err, errScriptedRefusal) || !g.refused && err != nil {
			t.Fatalf("cut at byte %d: Apply(input %d) after the resume: error = %v, refused by the script = %t", cut, groups+i+1, err, g.refused)
		}
	}
	if len(r.groups) > 0 {
		if err := log.MarkStopped(); err != nil {
			t.Fatalf("cut at byte %d: MarkStopped() after the resume: %v", cut, err)
		}
	}
	if !bytes.Equal(d.durable, r.log) {
		t.Fatalf("cut at byte %d: the resumed run's log is\n%s\nwant the uninterrupted one\n%s", cut, d.durable, r.log)
	}
}

// TestALogCutAtAnyByteRecoversItsCommittedPrefixAndResumes is the
// truncated-tail rule (ADR 0027 §5) and the restart rule (§6) over random
// runs, each cut at every byte from nothing to the whole log. A cut inside
// the header is refused: nothing was ever recorded. Every other cut recovers
// exactly the groups whose commits are whole.
//
// Resume reads only the header and records of a recovery, which every cut
// checks, so it runs at the first and last cut of each line rather than at
// every byte.
func TestALogCutAtAnyByteRecoversItsCommittedPrefixAndResumes(t *testing.T) {
	t.Parallel()

	for _, c := range truncationCases {
		t.Run(fmt.Sprintf("seed=%d,groups=%d", c.seed, c.groups), func(t *testing.T) {
			t.Parallel()
			run := newScriptedRun(t, rand.New(rand.NewPCG(c.seed, 27)), c.groups)
			resumes := 0
			for cut := range len(run.log) + 1 {
				got, err := journal.RecoverLog(bytes.NewReader(run.log[:cut]))
				if cut < run.ends[0] {
					if err == nil || len(got.Entries) != 0 {
						t.Fatalf("cut at byte %d, inside the header: recovered %d records, err = %v; want a refusal", cut, len(got.Entries), err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("cut at byte %d: RecoverLog() error = %v", cut, err)
				}
				want, groups := run.wantRecovery(cut)
				checkRecovery(t, cut, got, want)
				startsLine := run.log[cut-1] == '\n'
				endsLine := cut == len(run.log) || run.log[cut] == '\n'
				if startsLine || endsLine {
					run.checkResume(t, cut, groups, got)
					resumes++
				}
			}
			refused, undecided := 0, 0
			for _, g := range run.groups {
				if g.refused {
					refused++
				}
				if len(g.entries) == 1 {
					undecided++
				}
			}
			t.Logf("%d groups (%d refused, %d with no decision), %d records: %d cuts, %d resumed", len(run.groups), refused, undecided, len(run.entries(len(run.groups))), len(run.log)+1, resumes)
		})
	}
}
