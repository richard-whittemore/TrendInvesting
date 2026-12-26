package shadow

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// Declaration is one difference a change expects, declared before the
// replay is run and tied to the ADR or manual section that decides the
// change (docs/manual/shadow-replay.md, "Declaring an expected
// difference"). It names a strategy, never an account: a declaration is
// committed with the change, and account IDs never enter the repository.
type Declaration struct {
	// Reference is the deciding section: docs/adr/<file>.md#<section> or
	// docs/manual/<file>.md#<section>.
	Reference string `json:"reference"`
	// Reason says, in a sentence, why the record differs.
	Reason string `json:"reason"`
	// Strategy is the strategy whose runs it covers: boost or momentum.
	Strategy string `json:"strategy"`
	// RecordType is the type of the records it covers.
	RecordType string `json:"record_type"`
	// Kind is the kind of difference it covers.
	Kind string `json:"kind"`
	// Session and RecordID narrow it, each when set: the session's New
	// York date, and the record's ID, which may end in "*" to cover every
	// ID with that prefix.
	Session  string `json:"session,omitempty"`
	RecordID string `json:"record_id,omitempty"`
	// Log, when set, is the base name of the one log whose differences it
	// covers (a file name, never a folder), so it can never cover the same
	// record in another log; a replay holding two logs of that name is
	// refused (docs/manual/shadow-replay.md, "Declaring an expected
	// difference"). The committed logs' declarations must set it
	// (docs/manual/shadow-replay.md, "In the release and nightly on main").
	Log string `json:"log,omitempty"`
}

// referencePattern is a section of an ADR or a manual chapter.
var referencePattern = regexp.MustCompile(`^docs/(adr|manual)/[A-Za-z0-9._/-]+\.md#[A-Za-z0-9._-]+$`)

// declarationsFile is the file a change's declarations are read from.
type declarationsFile struct {
	Declarations []Declaration `json:"declarations"`
}

// ReadDeclarations reads a declarations file strictly: an unknown field, a
// declaration not tied to an ADR or manual section, without a reason or
// without what it covers, or a file declaring nothing is refused, so a
// mistyped declaration can never quietly cover nothing or everything.
func ReadDeclarations(r io.Reader) ([]Declaration, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("shadow: read the declarations: %w", err)
	}
	var file declarationsFile
	if err := event.DecodeStrict(raw, &file); err != nil {
		return nil, fmt.Errorf("shadow: read the declarations: %w", err)
	}
	if len(file.Declarations) == 0 {
		return nil, errors.New("shadow: the declarations file declares nothing; leave it out when no difference is expected")
	}
	for i, d := range file.Declarations {
		if err := d.validate(); err != nil {
			return nil, fmt.Errorf("shadow: declaration %d: %w", i+1, err)
		}
	}
	return file.Declarations, nil
}

func (d Declaration) validate() error {
	var errs []error
	if !referencePattern.MatchString(d.Reference) {
		errs = append(errs, fmt.Errorf("reference %q must name a section of an ADR or a manual chapter, docs/adr/<file>.md#<section> or docs/manual/<file>.md#<section>", d.Reference))
	}
	for _, segment := range strings.Split(d.File(), "/") {
		if segment == "." || segment == ".." {
			errs = append(errs, fmt.Errorf("reference %q must name its file directly, with no %q segment, so it stays in the candidate's ADRs or manual", d.Reference, segment))
			break
		}
	}
	if strings.TrimSpace(d.Reason) == "" {
		errs = append(errs, errors.New("reason is required: say why the record differs"))
	}
	if d.Strategy != event.TargetWeightStrategyBoost && d.Strategy != event.TargetWeightStrategyMomentum {
		errs = append(errs, fmt.Errorf("strategy must be %s or %s, not %q", event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum, d.Strategy))
	}
	if d.Log != "" && (d.Log == "." || d.Log == ".." || strings.ContainsAny(d.Log, `/\`) || strings.TrimSpace(d.Log) != d.Log) {
		errs = append(errs, fmt.Errorf("log %q must be the base name of one log file, with no folder and no surrounding space", d.Log))
	}
	if strings.TrimSpace(d.RecordType) == "" {
		errs = append(errs, errors.New("record_type is required"))
	}
	// The kind is required, so a declaration of changed records never
	// covers records the candidate stops making, or the reverse.
	if !declarable(d.Kind) {
		errs = append(errs, fmt.Errorf("kind %q must be one a declaration can cover: %q, %q, %q, %q or %q", d.Kind, KindChanged, KindMissing, KindNew, KindReordered, KindConfiguration))
	}
	return errors.Join(errs...)
}

// declarable limits both file and in-memory declarations to the kinds in
// docs/manual/shadow-replay.md, "Declaring an expected difference".
func declarable(kind string) bool {
	switch kind {
	case KindChanged, KindMissing, KindNew, KindReordered, KindConfiguration:
		return true
	}
	return false
}

// File is the ADR or manual chapter the declaration cites.
func (d Declaration) File() string {
	file, _, _ := strings.Cut(d.Reference, "#")
	return file
}

// Section is the anchor of the section the declaration cites.
func (d Declaration) Section() string {
	_, section, _ := strings.Cut(d.Reference, "#")
	return section
}

// atxHeading is a Markdown heading line: up to three spaces, one to six
// "#", a space, the text, and an optional closing run of "#".
var atxHeading = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(.*?)(?:[ \t]+#+)?[ \t]*$`)

// markdownLink is an inline link or image, whose text alone is a heading's.
var markdownLink = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)

// Sections returns the anchors of a Markdown document's headings, made as
// GitHub makes them: the heading's text in lower case, with every character
// that is not a letter, a digit, a space, "-" or "_" removed and each space
// made "-"; a repeated anchor gets "-1", "-2" and so on. Lines inside a
// fenced code block are not headings.
func Sections(markdown string) map[string]bool {
	sections := map[string]bool{}
	seen := map[string]int{}
	fence := ""
	for _, line := range strings.Split(markdown, "\n") {
		line = strings.TrimSuffix(line, "\r")
		body := strings.TrimLeft(line, " ")
		if fence != "" {
			if strings.HasPrefix(body, fence) {
				fence = ""
			}
			continue
		}
		if len(line)-len(body) <= 3 && (strings.HasPrefix(body, "```") || strings.HasPrefix(body, "~~~")) {
			fence = body[:3]
			continue
		}
		m := atxHeading.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		anchor := slug(m[1])
		if n := seen[anchor]; n > 0 {
			seen[anchor]++
			anchor = fmt.Sprintf("%s-%d", anchor, n)
		} else {
			seen[anchor] = 1
		}
		sections[anchor] = true
	}
	return sections
}

func slug(text string) string {
	text = markdownLink.ReplaceAllString(text, "$1")
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('-')
		}
	}
	return b.String()
}

// Matches reports whether the declaration covers a difference found in a
// run of strategy recorded in the log with base name log. An unrecorded
// input or wrong strategy identity is never covered
// (docs/manual/shadow-replay.md, "Reading the result"), and a declaration
// naming a log covers no other log's difference
// (docs/manual/shadow-replay.md, "Declaring an expected difference").
func (d Declaration) Matches(strategy, log string, diff Difference) bool {
	if !declarable(diff.Kind) || strategy != d.Strategy || diff.Type != d.RecordType {
		return false
	}
	if d.Log != "" && d.Log != log {
		return false
	}
	if d.Kind != diff.Kind {
		return false
	}
	if d.Session != "" && d.Session != diff.Session {
		return false
	}
	if prefix, wild := strings.CutSuffix(d.RecordID, "*"); wild {
		return strings.HasPrefix(diff.ID, prefix)
	}
	return d.RecordID == "" || d.RecordID == diff.ID
}

// Exact reports whether the declaration names one session and one exact
// record ID (no trailing "*"). Such a declaration covers exactly one
// difference across the whole replay, the first it is offered: when it
// names a log, in that log; when it names none, the first matching
// difference no exact entry naming its log took
// (docs/manual/shadow-replay.md, "Declaring an expected difference").
func (d Declaration) Exact() bool {
	return d.Session != "" && d.RecordID != "" && !strings.HasSuffix(d.RecordID, "*")
}

// Declare marks each difference of a run of strategy, recorded in the log
// with base name log, with an available matching declaration and records
// its index in used. Every exact declaration is tried before any broad
// one, and within each, those naming the log before those naming none,
// each in file order: so a broad entry never takes the one difference an
// exact entry names, wherever either is listed, and an entry naming no log
// never takes a difference another entry of its kind is bound to. A bound
// broad entry an unbound exact one leaves unused is listed as declared but
// not seen, never left to cover nothing silently. An exact declaration covers
// one difference across the replay, and an exact entry naming no log covers
// the first matching difference in the order the logs are given, so which
// log's difference it takes depends on that order
// (docs/manual/shadow-replay.md, "Declaring an expected difference"). Share
// the same declarations and used map across all runs.
func Declare(strategy, log string, run *Run, declarations []Declaration, used map[int]bool) {
	for i := range run.Differences {
		declareOne(strategy, log, &run.Differences[i], declarations, used)
	}
}

func declareOne(strategy, log string, diff *Difference, declarations []Declaration, used map[int]bool) {
	for _, group := range [][2]bool{{true, true}, {false, true}, {true, false}, {false, false}} {
		bound, exact := group[0], group[1]
		for j := range declarations {
			if (declarations[j].Log != "") != bound || declarations[j].Exact() != exact {
				continue
			}
			if used[j] && declarations[j].Exact() {
				continue
			}
			if declarations[j].Matches(strategy, log, *diff) {
				diff.Declared = &declarations[j]
				used[j] = true
				return
			}
		}
	}
}
