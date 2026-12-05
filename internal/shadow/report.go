package shadow

import (
	"fmt"
	"io"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// LogReport is one log's part of the report: the run it holds, as recorded
// and as the candidate composes it, and its replay, or why it could not be
// replayed.
type LogReport struct {
	Name                              string
	Strategy, Account, Mode           string
	RecordedVersion, CandidateVersion string
	// Failure says why the log could not be replayed; Run is then empty.
	Failure string
	// Torn is the torn tail the log ends in, left out of the replay, or nil.
	Torn *journal.TornTail
	Run  Run
}

// WriteReport writes the replay's result, every line masked (Mask), and
// reports whether it passes: every log replayed, at least one session among
// them, and every difference declared. A log that cannot be read or
// replayed fails the replay; it is never read as a log with no sessions
// (docs/manual/shadow-replay.md, "Reading the result"). Declarations that
// covered no difference are listed, and do not fail it.
func WriteReport(w io.Writer, build string, logs []LogReport, unused ...Declaration) (bool, error) {
	var b strings.Builder
	line := func(format string, args ...any) {
		b.WriteString(Mask(fmt.Sprintf(format, args...)))
		b.WriteByte('\n')
	}
	line("shadow replay of build %s against %d durable log(s)", build, len(logs))
	failed, undeclared, declared, sessions := 0, 0, 0, 0
	for _, l := range logs {
		if l.Failure != "" {
			failed++
			line("log %s: cannot be replayed: %s", l.Name, l.Failure)
			continue
		}
		r := l.Run
		sessions += len(r.Sessions)
		line("log %s: %s, account %s, %s; recorded by %s, re-decided by %s", l.Name, l.Strategy, l.Account, l.Mode, l.RecordedVersion, l.CandidateVersion)
		span := "no session"
		if n := len(r.Sessions); n > 0 {
			span = fmt.Sprintf("%d session(s), %s to %s", n, r.Sessions[0], r.Sessions[n-1])
		}
		line("  %d record(s): %d input(s) and %d decision(s), over %s", r.Records, r.Inputs, r.Decisions, span)
		if l.Torn != nil {
			line("  left out a torn tail of %d byte(s) at byte %d: an input whose write a crash interrupted, or the end of a copy taken while the engine ran; it was never committed and none of its decisions was released, so the records before it were replayed, as a resume trusts them (ADR 0027)", l.Torn.Length, l.Torn.Offset)
		}
		if r.Refusals > 0 {
			line("  the candidate refused %d input(s); a log does not record a refusal, so each is compared only through the records it changed", r.Refusals)
		}
		if r.Stopped != "" {
			failed++
			line("  stopped: %s", r.Stopped)
		}
		for _, d := range r.Differences {
			label := "difference"
			if d.Declared != nil {
				label = "declared difference"
				declared++
			} else {
				undeclared++
			}
			line("  %s: account %s, session %s, record %d (%s %s): %s, in the group of input %s (%s): %s",
				label, l.Account, d.Session, d.Record, d.Type, d.ID, d.Kind, d.Input, d.InputType, d.Detail)
			if d.Declared != nil {
				line("    declared in %s: %s", d.Declared.Reference, d.Declared.Reason)
			}
		}
	}
	for _, d := range unused {
		line("declared but not seen: %s %s (%s): %s", d.Strategy, d.RecordType, d.Reference, d.Reason)
	}
	pass := len(logs) > 0 && failed == 0 && undeclared == 0 && sessions > 0
	switch {
	case pass && declared > 0:
		line("PASS: every decision of %d session(s) in %d log(s) matched production's, but for %d declared difference(s) shown above", sessions, len(logs), declared)
	case pass:
		line("PASS: every decision of %d session(s) in %d log(s) matched production's exactly", sessions, len(logs))
	default:
		var why []string
		if len(logs) == 0 {
			why = append(why, "no durable log was given")
		}
		if failed > 0 {
			why = append(why, fmt.Sprintf("%d log(s) cannot be replayed or were not replayed to their end", failed))
		}
		if undeclared > 0 {
			why = append(why, fmt.Sprintf("%d undeclared difference(s)", undeclared))
		}
		if len(logs) > 0 && failed == 0 && sessions == 0 {
			why = append(why, "the logs hold no session, so nothing was proved")
		}
		line("FAIL: %s. Do not approve installing this build until every difference is explained and declared (docs/manual/shadow-replay.md)", strings.Join(why, "; "))
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return false, fmt.Errorf("shadow: write the report: %w", err)
	}
	return pass, nil
}
