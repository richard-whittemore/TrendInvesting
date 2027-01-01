package shadow

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// LogReport is one log's part of the report: the run it holds, as recorded
// and as the candidate composes it, and its replay, or why it could not be
// replayed.
type LogReport struct {
	Name                              string
	Strategy, Account, Mode           string
	RecordedVersion, CandidateVersion string
	// RecordedStrategy and RecordedRules are the strategy and rules version
	// the log's header records (its strategy version, ADR 0016), empty when
	// the header could not be read, when it names another strategy than the
	// log's configuration does, when the configuration's strategy_id
	// cannot be read, or when CheckRecordedIdentity refuses the log (its
	// header's rules are not dot-separated numbers, or one of its committed
	// records, input or decision, does not carry the header's identity):
	// such a log is never classified as older, so its Failure decides the
	// result.
	RecordedStrategy, RecordedRules string
	// CurrentRules is the newest rules version any copied log of the same
	// strategy records: the rules production runs now (ClassifyRules).
	CurrentRules string
	// OlderRules is set when the log was recorded under a rules version
	// older than CurrentRules: its replay is reported, and does not decide
	// the result (docs/manual/shadow-replay.md, "Logs recorded under older
	// rules").
	OlderRules bool
	// IdentityRefused records a refused candidate identity, including a
	// configuration input that contradicts the composed version. No rules
	// change explains that, so it fails the replay even in a log under older
	// rules (ADR 0016; docs/manual/shadow-replay.md, "Logs recorded under
	// older rules").
	IdentityRefused bool
	// Abandoned is set when the log holds its header and no committed
	// record: the evidence an abandoned start leaves (ADR 0027, the restart
	// model). There is nothing in it to compare.
	Abandoned bool
	// Undeclarable is set when no declaration may cover the log's
	// differences: a run this build cannot re-decide at all.
	Undeclarable bool
	// Failure says why the log could not be replayed; Run is then empty, and
	// Account is still the one the log names when that can be read.
	Failure string
	// Missing distinguishes missing evidence (a path absent when named or
	// when opened, or an empty log folder) from a failure to replay a log
	// that was supplied.
	Missing bool
	// Torn is the torn tail the log ends in, left out of the replay, or nil.
	Torn *journal.TornTail
	Run  Run
}

// ClassifyRules finds, for each strategy, the newest rules version its
// logs' headers record, which is the rules production runs now, and marks
// each log recorded under an older one. A rule a build changes is a new
// rules version (AGENTS.md rule 4; ADR 0016), so a log recorded under
// older rules may decide differently for reasons already decided and
// installed; only logs under the current rules must match the candidate.
// An abandoned start decided nothing, so it neither sets the newest nor
// qualifies for the older-rules exemption. Its rules version must still
// be valid (docs/manual/shadow-replay.md, "Logs recorded under older rules").
func ClassifyRules(logs []LogReport) {
	newest := map[string][]int{}
	parsed := make([][]int, len(logs))
	for i, l := range logs {
		if l.RecordedRules == "" {
			continue
		}
		v, ok := rulesNumbers(l.RecordedRules)
		if !ok {
			if logs[i].Failure == "" {
				logs[i].Failure = fmt.Sprintf("its header records rules version %q, which is not dot-separated numbers, so it cannot be ordered against the other logs' rules", l.RecordedRules)
			}
			continue
		}
		if l.Abandoned {
			continue
		}
		parsed[i] = v
		if n, seen := newest[l.RecordedStrategy]; !seen || compareRules(v, n) > 0 {
			newest[l.RecordedStrategy] = v
		}
	}
	for i := range logs {
		n, ok := newest[logs[i].RecordedStrategy]
		if parsed[i] == nil || !ok {
			continue
		}
		logs[i].CurrentRules = joinRules(n)
		logs[i].OlderRules = compareRules(parsed[i], n) < 0
	}
}

func rulesNumbers(v string) ([]int, bool) {
	var out []int
	for _, part := range strings.Split(v, ".") {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

func compareRules(a, b []int) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func joinRules(v []int) string {
	parts := make([]string, len(v))
	for i, n := range v {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ".")
}

// tally is what the logs that decide the result hold.
type tally struct {
	failed, undeclared, declared int
	// missing counts the failed logs that were missing evidence (Missing),
	// so it never exceeds failed: failed > missing means some
	// supplied log could not be replayed.
	missing int
	// canDeclare is set when an undeclared difference is one a declaration
	// may cover (docs/manual/shadow-replay.md, "Declaring an expected
	// difference").
	canDeclare bool
	// badIdentity is set when a strategy identity difference requires repair (ADR 0016).
	badIdentity bool
	// refusals counts logs with at least one unmatched candidate refusal
	// (docs/manual/shadow-replay.md, "Reading the result").
	refusals int
}

// WriteReport writes the replay's result, every line masked (MaskService), and
// reports whether it passes: every log under the current rules replayed,
// every account named by a log under the current or older rules with at
// least one session compared under the current rules of that log's strategy,
// every difference declared, and no unmatched candidate refusal under
// current rules. A log that cannot be read or replayed
// fails the replay; it is never read as a log with no sessions
// (docs/manual/shadow-replay.md, "Reading the result"). Logs recorded under
// older rules (ClassifyRules) are reported in a section of their own and
// their replay does not decide it, but one naming no account fails it, since
// an account with nothing compared may be the one it holds, and so does a
// strategy identity difference or a refused candidate identity in one, which
// no rules change explains (ADR 0016). Only a valid
// abandoned start has nothing to compare. Declarations that covered no
// difference are listed, and do not fail it.
//
// The verdict must be a separate write so the command can withhold it if
// interrupted during output (docs/manual/shadow-replay.md, "What can go wrong").
func WriteReport(w io.Writer, build string, logs []LogReport, unused ...Declaration) (bool, error) {
	var b strings.Builder
	line := func(format string, args ...any) {
		b.WriteString(MaskService(fmt.Sprintf(format, args...)))
		b.WriteByte('\n')
	}
	line("shadow replay of build %s against %d durable log(s)", build, len(logs))
	var t tally
	gating, older, unnamed := 0, 0, 0
	// sessions holds the distinct sessions compared for each account under
	// each strategy: rules are classified per strategy, so a session under
	// one proves nothing under another. A resumed run's log begins with a
	// copy of the log it resumed (ADR 0027 §6), so one session may be in
	// several logs and is counted once.
	type run struct{ strategy, account string }
	sessions := map[run]map[string]bool{}
	var accounts []run
	// Every account an older-rules log names is checked too, whether or not
	// this build can replay that log: rules are classified per strategy, so
	// another account's newer log can make all of one account's logs older,
	// and that account must then fail for want of a session under the current
	// rules, never drop out of the check.
	account := func(l LogReport) run {
		r := run{l.Strategy, l.Account}
		if _, seen := sessions[r]; !seen {
			sessions[r] = map[string]bool{}
			accounts = append(accounts, r)
		}
		return r
	}
	for _, l := range logs {
		switch {
		case l.Abandoned && l.Failure == "":
			line("log %s: abandoned start, nothing to compare: its header (%s) commits no record, as a start that crashed or was refused before its first record leaves it (ADR 0027, the restart model)", l.Name, l.RecordedVersion)
			if l.Torn != nil {
				line("  left out a torn tail of %d byte(s) at byte %d", l.Torn.Length, l.Torn.Offset)
			}
			continue
		case l.OlderRules:
			older++
			if l.Account == "" {
				unnamed++
			} else {
				account(l)
			}
			continue
		}
		// A header-only log whose header fails is reported and fails, but
		// holds no run, so it never counts as a log holding one.
		if !l.Abandoned {
			gating++
		}
		writeLog(line, l, "difference", &t)
		if l.Failure != "" {
			continue
		}
		r := account(l)
		// A log naming no strategy proves nothing for any, so its sessions
		// are not counted and the check below fails.
		if l.Strategy == "" {
			continue
		}
		for _, s := range l.Run.Sessions {
			sessions[r][s] = true
		}
	}
	total := 0
	var empty []string
	for _, r := range accounts {
		days := make([]string, 0, len(sessions[r]))
		for s := range sessions[r] {
			days = append(days, s)
		}
		if len(days) == 0 {
			empty = append(empty, fmt.Sprintf("%s (%s)", r.account, r.strategy))
			line("account %s (%s): no session compared under the current rules", r.account, r.strategy)
			continue
		}
		sort.Strings(days)
		total += len(days)
		line("account %s (%s): %d session(s) compared, the first %s, the last %s", r.account, r.strategy, len(days), days[0], days[len(days)-1])
	}
	// olderIdentity is set when a log under older rules holds a strategy
	// identity difference, or the candidate's identity was refused for one
	// (IdentityRefused): no rules change explains either, so it fails the
	// replay like a log under the current rules (ADR 0016;
	// docs/manual/shadow-replay.md, "Logs recorded under older rules").
	olderIdentity := false
	if older > 0 {
		line("Logs recorded under older rules: these logs do not decide the result unless an account has no session compared, a log names no account, a log holds a strategy identity difference, or the candidate's strategy identity was refused (docs/manual/shadow-replay.md, \"Logs recorded under older rules\")")
		var ignored tally
		for _, l := range logs {
			if l.OlderRules && !l.Abandoned {
				writeLog(line, l, "reported difference", &ignored)
				if l.Account == "" {
					line("  names no account that can be read, so this log fails the replay")
				}
				if l.IdentityRefused {
					line("  the candidate's strategy identity was refused, which no rules change explains, so this log fails the replay")
					olderIdentity = true
				}
			}
		}
		olderIdentity = olderIdentity || ignored.badIdentity
	}
	for _, d := range unused {
		in := ""
		if d.Log != "" {
			in = " in " + d.Log
		}
		line("declared but not seen: %s %s%s (%s): %s", d.Strategy, d.RecordType, in, d.Reference, d.Reason)
	}
	pass := gating > 0 && t.failed == 0 && t.undeclared == 0 && t.refusals == 0 && len(empty) == 0 && unnamed == 0 && !olderIdentity
	olderNote := ""
	if older > 0 {
		olderNote = fmt.Sprintf("; %d log(s) recorded under older rules are reported above", older)
	}
	body := b.String()
	b.Reset()
	switch {
	case pass && t.declared > 0:
		line("PASS: every decision of %d session(s) in %d log(s) matched production's, but for %d declared difference(s) shown above%s", total, gating, t.declared, olderNote)
	case pass:
		line("PASS: every decision of %d session(s) in %d log(s) matched production's exactly%s", total, gating, olderNote)
	default:
		var why []string
		if gating == 0 {
			why = append(why, "no durable log holding a run was given")
		}
		if t.failed > 0 {
			why = append(why, fmt.Sprintf("%d log(s) cannot be replayed or their replay stopped", t.failed))
		}
		if t.undeclared > 0 {
			why = append(why, fmt.Sprintf("%d undeclared difference(s)", t.undeclared))
		}
		if t.refusals > 0 {
			why = append(why, fmt.Sprintf("%d log(s) lack sufficient evidence for a candidate refusal", t.refusals))
		}
		if len(empty) > 0 {
			why = append(why, "no session was compared for account(s) "+strings.Join(empty, ", ")+", so nothing was proved for them")
		}
		if unnamed > 0 {
			why = append(why, fmt.Sprintf("%d log(s) recorded under older rules name no account, so an account with no session compared may be missed", unnamed))
		}
		if olderIdentity {
			why = append(why, "a log recorded under older rules holds a strategy identity difference, or the candidate's strategy identity was refused for one, which no rules change explains")
		}
		advice := "Do not approve installing this build."
		if t.failed > t.missing || t.refusals > 0 || unnamed > 0 || t.badIdentity || olderIdentity {
			advice += " Repair the defect or obtain complete, valid evidence."
		}
		if t.canDeclare {
			advice += " Fix unintended differences. Declare only reviewed, intentional changes."
		}
		if gating == 0 || t.missing > 0 || len(empty) > 0 {
			advice += " Copy the complete running logs and re-run."
		}
		// An account with no compared session has the manual's remedies
		// beside copying (docs/manual/shadow-replay.md, "Logs under a former
		// account name" and "What can go wrong").
		if len(empty) > 0 {
			advice += " For an account with no session compared: after an upgrade with no session closed yet, wait for one close; " +
				"for an account name no engine runs any more, follow \"Logs under a former account name\"."
		}
		line("FAIL: %s. %s (docs/manual/shadow-replay.md)", strings.Join(why, "; "), advice)
	}
	for _, part := range []string{body, b.String()} {
		if _, err := strings.NewReader(part).WriteTo(w); err != nil {
			return false, fmt.Errorf("shadow: write the report: %w", err)
		}
	}
	return pass, nil
}

// writeLog writes one log's paragraph, naming each difference with label,
// and adds what it holds to t.
func writeLog(line func(string, ...any), l LogReport, label string, t *tally) {
	rules := ""
	if l.RecordedRules != "" {
		rules = "rules " + l.RecordedRules
		if l.OlderRules {
			rules += fmt.Sprintf(", older than %s, the newest any copied %s log records", l.CurrentRules, l.RecordedStrategy)
		}
		rules += "; "
	}
	if l.Failure != "" {
		t.failed++
		if l.Missing {
			t.missing++
		}
		if l.OlderRules {
			line("log %s: %scannot be replayed by this build: %s", l.Name, rules, l.Failure)
		} else {
			line("log %s: %scannot be replayed: %s", l.Name, rules, l.Failure)
		}
		return
	}
	r := l.Run
	line("log %s: %s, account %s, %s; %srecorded by %s, re-decided by %s", l.Name, l.Strategy, l.Account, l.Mode, rules, l.RecordedVersion, l.CandidateVersion)
	span := "no session"
	if n := len(r.Sessions); n > 0 {
		span = fmt.Sprintf("%d session(s), %s to %s", n, r.Sessions[0], r.Sessions[n-1])
	}
	// Inputs and Decisions count the groups reached, so a stopped replay
	// labels them as such (docs/manual/shadow-replay.md, "Reading the result").
	reached := ""
	if r.Stopped != "" {
		reached = " reached before the stop"
	}
	line("  %d record(s): %d input(s) and %d decision(s)%s, over %s", r.Records, r.Inputs, r.Decisions, reached, span)
	if l.Torn != nil {
		line("  left out a torn tail of %d byte(s) at byte %d: an input whose write a crash interrupted, or the end of a copy taken while the engine ran; it was never committed and none of its decisions was released, so the records before it were replayed, as a resume trusts them (ADR 0027)", l.Torn.Length, l.Torn.Offset)
	}
	if len(r.UnmatchedRefusedCloses) > 0 || len(r.UnmatchedRefusedInputs) > 0 {
		t.refusals++
	}
	if r.Refusals > 0 {
		suffix := ""
		if len(r.RefusedCloses) > 0 || len(r.UnmatchedRefusedInputs) > 0 {
			suffix = ", and each refusal listed below is judged separately"
		}
		line("  the candidate refused %d input(s). The replay compares the records each refusal changed%s", r.Refusals, suffix)
	}
	// Name each date once in log order. Any unmatched refusal on a date
	// takes precedence (docs/manual/shadow-replay.md, "Reading the result").
	seen := map[string]bool{}
	unseenDates := func(dates []string) []string {
		var out []string
		for _, date := range dates {
			if !seen[date] {
				seen[date] = true
				out = append(out, date)
			}
		}
		return out
	}
	unmatched := unseenDates(r.UnmatchedRefusedCloses)
	matched := unseenDates(r.RefusedCloses)
	if n := len(matched); n > 0 {
		line("  the candidate refused the close of %d session(s) production's log records as refused the same way, not compared: %s; investigate each before approving, even on a PASS", n, strings.Join(matched, ", "))
	}
	if n := len(unmatched); n > 0 {
		if l.OlderRules {
			line("  the candidate refused the close of %d session(s) production's log does not record as refused the same way; reported for investigation, and the refused close itself does not decide the result: %s", n, strings.Join(unmatched, ", "))
		} else {
			line("  the candidate refused the close of %d session(s) production's log does not record as refused the same way, so this log fails: %s", n, strings.Join(unmatched, ", "))
		}
	}
	if n := len(r.UnmatchedRefusedInputs); n > 0 {
		inputs := make([]string, 0, n)
		for _, d := range r.UnmatchedRefusedInputs {
			// Mask before quoting so an escape such as \n cannot join an
			// account number to a word (docs/manual/shadow-replay.md, "What it never prints").
			name := fmt.Sprintf("record %d (%q %q): %q", d.Record, Mask(d.InputType), Mask(d.Input), Mask(d.Detail))
			if event.RecordsRefusal(d.InputType) {
				name += " [no single readable candidate mark]"
			}
			inputs = append(inputs, name)
		}
		outcome := ", so this log fails"
		if l.OlderRules {
			outcome = "; reported for investigation, and these refusals do not decide the result"
		}
		line("  the candidate refused %d input(s) without sufficient evidence%s: %s", n, outcome, strings.Join(inputs, ", "))
	}
	if r.Stopped != "" {
		t.failed++
		line("  stopped: %s", r.Stopped)
	}
	for _, d := range r.Differences {
		text := label
		if d.Declared != nil {
			text = "declared " + label
			t.declared++
		} else {
			t.undeclared++
			if d.Kind == KindIdentity {
				t.badIdentity = true
			}
			if !l.Undeclarable && declarable(d.Kind) {
				t.canDeclare = true
			}
		}
		line("  %s: account %s, session %s, record %d (%s %s): %s, in the group of input %s (%s): %s",
			text, l.Account, d.Session, d.Record, d.Type, d.ID, d.Kind, d.Input, d.InputType, d.Detail)
		if d.Declared != nil {
			line("    declared in %s: %s", d.Declared.Reference, d.Declared.Reason)
		}
	}
}
