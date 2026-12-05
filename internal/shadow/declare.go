package shadow

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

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
	// Kind, Session and RecordID narrow it, each when set: the kind of
	// difference, the session's New York date, and the record's ID, which
	// may end in "*" to cover every ID with that prefix.
	Kind     string `json:"kind,omitempty"`
	Session  string `json:"session,omitempty"`
	RecordID string `json:"record_id,omitempty"`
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
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	var file declarationsFile
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("shadow: read the declarations: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("shadow: read the declarations: the file holds more than one JSON value")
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
	if strings.TrimSpace(d.Reason) == "" {
		errs = append(errs, errors.New("reason is required: say why the record differs"))
	}
	if d.Strategy != event.TargetWeightStrategyBoost && d.Strategy != event.TargetWeightStrategyMomentum {
		errs = append(errs, fmt.Errorf("strategy must be %s or %s, not %q", event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum, d.Strategy))
	}
	if strings.TrimSpace(d.RecordType) == "" {
		errs = append(errs, errors.New("record_type is required"))
	}
	switch d.Kind {
	case "", KindChanged, KindMissing, KindNew, KindReordered, KindConfiguration:
	default:
		errs = append(errs, fmt.Errorf("kind %q is not one a replay names (%q, %q, %q, %q or %q)", d.Kind, KindChanged, KindMissing, KindNew, KindReordered, KindConfiguration))
	}
	return errors.Join(errs...)
}

// File is the ADR or manual chapter the declaration cites.
func (d Declaration) File() string {
	file, _, _ := strings.Cut(d.Reference, "#")
	return file
}

// Matches reports whether the declaration covers a difference found in a
// run of strategy. An input the candidate could not record is never
// covered.
func (d Declaration) Matches(strategy string, diff Difference) bool {
	if diff.Kind == KindNotRecorded || strategy != d.Strategy || diff.Type != d.RecordType {
		return false
	}
	if d.Kind != "" && d.Kind != diff.Kind {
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

// Declare marks each difference of run that a declaration covers with the
// first declaration covering it, and marks in used the index of each
// declaration that covered one.
func Declare(strategy string, run *Run, declarations []Declaration, used map[int]bool) {
	for i := range run.Differences {
		for j := range declarations {
			if declarations[j].Matches(strategy, run.Differences[i]) {
				run.Differences[i].Declared = &declarations[j]
				used[j] = true
				break
			}
		}
	}
}
