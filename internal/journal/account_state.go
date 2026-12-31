package journal

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// AccountStateWriter is the handler capability NewAccountStateRecorder
// requires for state and refusal mark checks, including on resume (ADR 0030
// §§1, 3). NewDurableRecorder refuses an outer handler that implements it.
// Every ProcessingFailedError must name the input's ID and type, even
// without a mark. A v1 mark must record the exact Apply error text for
// an ordinary refusal with state or a plain stopping refusal, and the
// ProcessingFailedError text for a typed stopping refusal. A counted
// failure's v2 mark must record the underlying cause (ProcessingFailedError.Err).
type AccountStateWriter interface {
	replay.Handler
	WritesAccountState()
}

// missingAccountState checks an opted-in handler's state and marks before
// append (ADR 0030 §§1, 3). Pass the input followed by the decisions that
// survived stamping, the validated Apply error, the stamp error and the
// processing failures in the Apply error. The input and Apply error
// determine the required outcome. A fatal group on a marked input must end
// in its only mark and contain no account state. The opening configuration
// and processing failures on unmarked inputs must contain neither a mark
// nor an account state. Groups requiring a final state must decode every
// state at its own version. Its input ID, type, sequence, event time and
// recording time must match the recorded input. Its envelope ID must use
// that sequence in decimal. The committed opening configuration sets the
// account and strategy for the first state, which anchors replacements
// (§§1, 2, 4). Every state must come from target-weight and match the log
// header's configuration hash and full strategy version (ADR 0016).
// A start names the opening input and a replacement names the last
// committed state. A report must agree with Apply and identify its own
// mark on an ordinary refusal (ADR 0030 §§2–3).
// A completed group must have exactly one state, last. Only an ordinary
// refusal may carry a mark, exactly once before that state (ADR 0030 §§1, 3).
func (r *Recorder) missingAccountState(group []Entry, applyErr, stampErr error, failures []*event.ProcessingFailedError) error {
	in := group[0].Envelope
	if !r.writesAccountState {
		return nil
	}
	if mismatch := checkFailureInput(in, failures); mismatch != nil {
		return mismatch
	}
	if len(r.entries) == 0 && in.Sequence == 1 && in.Type == event.TargetWeightConfigurationEventType {
		return checkNoConclusion(group)
	}
	if applyErr != nil && (len(failures) > 0 || event.RefusalStopsRun(in.Type)) {
		if !event.RecordsRefusal(in.Type) {
			return checkNoConclusion(group)
		}
		var failed *event.ProcessingFailedError
		if len(failures) > 0 {
			failed = failures[0]
		}
		return checkFatalGroup(group, failed, applyErr, stampErr)
	}
	// A trailing state locates the ordinary refusal mark even when a
	// later stamp failure prevents that state from being final (ADR 0030 §§1, 3).
	last := len(group) - 1
	hasState := last > 0 && group[last].Envelope.Type == event.AccountStateEventType
	if hasState {
		last--
	}
	var problems []error
	ordinaryRefusal := applyErr != nil && event.RecordsRefusal(in.Type)
	if ordinaryRefusal &&
		(last == 0 || !ordinaryRefusalMark(in, group[last].Envelope, applyErr, hasState)) {
		problems = append(problems, fmt.Errorf("journal: event %s at input %d has no valid %s mark. An ordinary refusal needs its own version 1 mark "+
			"immediately before the final state, with the exact error text from Apply as its reason",
			in.ID, in.Sequence, event.InputRefusedEventType))
	}
	if stampErr != nil || !hasState {
		problems = append(problems, missingFinalState(in))
	}
	first, found, referenceErr := r.firstAccountState(in)
	// Only a committed state can be a predecessor, including one that
	// concluded an ordinary refusal (ADR 0030 §§2–3).
	var previousID string
	for _, entry := range slices.Backward(r.entries) {
		if entry.Kind == KindDecision && entry.Envelope.Type == event.AccountStateEventType {
			previousID = entry.Envelope.ID
			break
		}
	}
	account, strategy := first.AccountID, first.StrategyID
	if referenceErr != nil {
		problems = append(problems, referenceErr)
	}
	wantStateID := fmt.Sprintf("account-state:%d", in.Sequence)
	for i, entry := range group[1:] {
		d := entry.Envelope
		if d.Type != event.AccountStateEventType {
			continue
		}
		state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		if err != nil {
			problems = append(problems, fmt.Errorf("journal: event %s at input %d cannot decode %s at emission %d: %w",
				in.ID, in.Sequence, d.Type, i, err))
			continue
		}
		problem := func(detail string) error {
			return fmt.Errorf("journal: event %s at input %d: %s at emission %d: %s",
				in.ID, in.Sequence, d.Type, i, detail)
		}
		mismatch := func(field string) error { return problem(field + " mismatch") }
		if state.InputID != in.ID {
			problems = append(problems, mismatch("input ID"))
		}
		if state.InputType != in.Type {
			problems = append(problems, mismatch("input type"))
		}
		if state.InputSequence != in.Sequence {
			problems = append(problems, mismatch("input sequence"))
		}
		if d.ID != wantStateID {
			problems = append(problems, mismatch("state ID"))
		}
		if !d.EventTime.Equal(in.EventTime) {
			problems = append(problems, mismatch("event time"))
		}
		if !d.RecordedAt.Equal(in.RecordedAt) {
			problems = append(problems, mismatch("recorded at"))
		}
		if referenceErr != nil {
			continue
		}
		if r.log == nil {
			problems = append(problems, fmt.Errorf("journal: event %s at input %d: %s at emission %d: no durable log header to compare",
				in.ID, in.Sequence, d.Type, i))
			continue
		}
		header := r.log.Header()
		if !found {
			account, strategy, referenceErr = r.openingIdentity(header)
			if referenceErr != nil {
				problems = append(problems, fmt.Errorf("journal: event %s at input %d: %s at emission %d: %w",
					in.ID, in.Sequence, d.Type, i, referenceErr))
				continue
			}
			found = true
		}
		// Strict decoding requires either a start or a predecessor, and
		// a refusal ID exactly for a refused report (ADR 0030 §2).
		switch {
		case previousID == "" && state.Start == nil:
			problems = append(problems, problem("missing first start"))
		case previousID != "" && state.Start != nil:
			problems = append(problems, problem("second start"))
		case state.Start != nil && state.Start.ConfigurationInputID != r.entries[0].Envelope.ID:
			problems = append(problems, mismatch("configuration input ID"))
		case state.PreviousStateID != nil && *state.PreviousStateID != previousID:
			problems = append(problems, mismatch("predecessor"))
		}
		if report := state.Report; report != nil {
			switch {
			case applyErr == nil && report.Outcome == "refused":
				problems = append(problems, problem("report claims refusal on success"))
			case applyErr != nil && report.Outcome != "refused":
				problems = append(problems, problem("report claims "+report.Outcome+" on refusal"))
			case report.RefusalDecisionID != nil && *report.RefusalDecisionID != "input-refused:"+in.ID:
				problems = append(problems, mismatch("report refusal decision ID"))
			}
		}
		if state.AccountID != account {
			problems = append(problems, mismatch("account"))
		}
		if state.StrategyID != strategy {
			problems = append(problems, mismatch("strategy"))
		}
		if d.ConfigurationHash != header.ConfigurationHash {
			problems = append(problems, mismatch("configuration hash"))
		}
		if d.StrategyVersion != header.StrategyVersion {
			problems = append(problems, mismatch("strategy version"))
		}
		if d.Source != "target-weight" {
			problems = append(problems, mismatch("source"))
		}
	}
	if err := errors.Join(problems...); err != nil {
		return err
	}
	// The final state is valid. Check for earlier states only after
	// reporting any defects in them. Count marks by type alone, as
	// Refusals does even for foreign or unreadable marks (ADR 0030 §3).
	firstMark := -1
	for i, entry := range group[1 : len(group)-1] {
		switch entry.Envelope.Type {
		case event.AccountStateEventType:
			return fmt.Errorf("journal: event %s at input %d has duplicate %s at emission %d before the final state",
				in.ID, in.Sequence, event.AccountStateEventType, i)
		case event.InputRefusedEventType:
			if !ordinaryRefusal {
				return fmt.Errorf("journal: event %s at input %d has unexpected %s at emission %d",
					in.ID, in.Sequence, event.InputRefusedEventType, i)
			}
			if firstMark >= 0 {
				return fmt.Errorf("journal: event %s at input %d has multiple %s marks at emission %d and emission %d",
					in.ID, in.Sequence, event.InputRefusedEventType, firstMark, i)
			}
			firstMark = i
		}
	}
	return nil
}

// openingIdentity binds the first state to the engine's configuration
// committed at input 1 (ADR 0030 §§1–2, ADR 0025 point 3). Refuse ambiguous
// keys before decoding (ADR 0027). Derive the hash without load-time defaults
// and check the stamp and the durable header independently (ADR 0016).
func (r *Recorder) openingIdentity(header LogHeader) (account, strategy string, err error) {
	if len(r.entries) == 0 || r.entries[0].Kind != KindInput || r.entries[0].Envelope.Sequence != 1 ||
		r.entries[0].Envelope.Type != event.TargetWeightConfigurationEventType || r.entries[0].Envelope.Source != "engine" {
		return "", "", errors.New("missing opening configuration")
	}
	opening := r.entries[0].Envelope
	if err := event.RefuseAmbiguousPayload(opening.Type, opening.Payload); err != nil {
		return "", "", fmt.Errorf("ambiguous opening configuration %s: %w", opening.ID, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(opening.Payload, &fields); err != nil {
		return "", "", fmt.Errorf("cannot decode opening configuration %s: %w", opening.ID, err)
	}
	account, err = openingIdentityField(fields, "account_id", opening.ID)
	if err != nil {
		return "", "", err
	}
	strategy, err = openingIdentityField(fields, "strategy_id", opening.ID)
	if err != nil {
		return "", "", err
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := event.DecodeStrict(opening.Payload, &cfg); err != nil {
		return "", "", fmt.Errorf("cannot decode opening configuration %s: %w", opening.ID, err)
	}
	if err := cfg.ValidateSchema(opening.SchemaVersion); err != nil {
		return "", "", fmt.Errorf("invalid opening configuration %s: %w", opening.ID, err)
	}
	hash := event.TargetWeightConfigurationHash(cfg)
	if hash != header.ConfigurationHash {
		return "", "", errors.New("opening-to-header mismatch")
	}
	if opening.ConfigurationHash != hash {
		return "", "", errors.New("opening-stamp mismatch")
	}
	if opening.StrategyVersion != header.StrategyVersion {
		return "", "", errors.New("opening-version mismatch")
	}
	id, _, _, err := event.DecomposeStrategyVersion(opening.StrategyVersion)
	if err != nil {
		return "", "", fmt.Errorf("opening-version decomposition error: %w", err)
	}
	if id != strategy {
		return "", "", errors.New("opening-strategy mismatch")
	}
	return account, strategy, nil
}

// Read only the exact key (ADR 0030 §§1–2). A replacement rune could be
// encoding/json's silent repair of invalid UTF-8 or an unpaired surrogate.
func openingIdentityField(fields map[string]json.RawMessage, key, id string) (string, error) {
	raw, ok := fields[key]
	if !ok {
		return "", fmt.Errorf("ambiguous opening configuration %s: missing %q", id, key)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("cannot decode opening configuration %s: %s: %w", id, key, err)
	}
	if value == "" || strings.TrimSpace(value) != value || !utf8.Valid(raw) || strings.ContainsRune(value, utf8.RuneError) {
		return "", fmt.Errorf("ambiguous opening configuration %s: %s must decode losslessly to a nonempty, unpadded string", id, key)
	}
	return value, nil
}

// Live and resumed runs hold only preceding committed groups at this
// point. A release can precede the first state, so count emissions from
// its own input, independently of record and decision sequences (ADR 0030 §§1–2).
func (r *Recorder) firstAccountState(in event.Envelope) (event.AccountStatePayload, bool, error) {
	var inputIndex int
	for i, entry := range r.entries {
		if entry.Kind == KindInput {
			inputIndex = i
			continue
		}
		d := entry.Envelope
		if entry.Kind != KindDecision || d.Type != event.AccountStateEventType {
			continue
		}
		first, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		if err != nil {
			origin := r.entries[inputIndex].Envelope
			return event.AccountStatePayload{}, false, fmt.Errorf("journal: event %s at input %d cannot decode reference %s %s at record %d (decision %d, event %s at input %d, emission %d): %w",
				in.ID, in.Sequence, d.Type, d.ID, i+1, d.Sequence, origin.ID, origin.Sequence, i-inputIndex-1, err)
		}
		return first, true, nil
	}
	return event.AccountStatePayload{}, false, nil
}

// The opening configuration and failures on unmarked inputs allow
// neither an account state nor a refusal mark (ADR 0030 §§1–3).
func checkNoConclusion(group []Entry) error {
	in := group[0].Envelope
	for i, entry := range group[1:] {
		if entry.Envelope.Type == event.AccountStateEventType || entry.Envelope.Type == event.InputRefusedEventType {
			return fmt.Errorf("journal: event %s at input %d has unexpected %s at emission %d",
				in.ID, in.Sequence, entry.Envelope.Type, i)
		}
	}
	return nil
}

func missingFinalState(in event.Envelope) error {
	return fmt.Errorf("journal: event %s at input %d is missing final %s decision", in.ID, in.Sequence, event.AccountStateEventType)
}

// All failures must name the input and agree on refusal. On marked
// inputs the first inspected match supplies the mark reason (ADR 0030 §3).
func checkFailureInput(in event.Envelope, failures []*event.ProcessingFailedError) error {
	for _, failed := range failures {
		if failed.InputID != in.ID || failed.InputType != in.Type {
			return fmt.Errorf("journal: event %s at input %d has type %s but the processing failure names %s of type %s",
				in.ID, in.Sequence, in.Type, failed.InputID, failed.InputType)
		}
		if failed.Refused != failures[0].Refused {
			return fmt.Errorf("journal: event %s at input %d has conflicting processing failure Refused flags", in.ID, in.Sequence)
		}
	}
	return nil
}

// errorWalk counts every occurrence toward the 1024-error limit. The
// recorder inspects a shared error each time it appears because its
// methods can pass once and panic later (ADR 0027 §6, ADR 0030 §3).
type errorWalk struct {
	budget    int
	exhausted bool // the budget refusal has been reported once
	// allowance extends both limits for the wrappers a handler path such
	// as the replay engine adds around a recorded refusal on resume
	// (ADR 0027 §6). Apply itself inspects with none.
	allowance int
	// Resume classifies the error during this guarded walk (ADR 0027 §6).
	target    error // recorder failure to match by identity
	found     bool
	firstStop int // earliest divergence or durability match in errors.As order

	// Each visited subtree occupies nodes[i:end[i]] in inspection order.
	// A zero end marks a rejected branch. A negative end skips a subtree
	// reached only through As, outside the returned chain (ADR 0030 §3).
	nodes []error
	end   []int

	// unsafe holds the rejection keys of errors whose own methods failed.
	// A later walk of the same failure is given it, so a probe that
	// passes there cannot restore them (ADR 0027 §6, ADR 0030 §3).
	unsafe map[any]bool
}

// markUnsafe records that node's own methods failed inspection.
func (walk *errorWalk) markUnsafe(node error) {
	if walk.unsafe == nil {
		walk.unsafe = make(map[any]bool)
	}
	walk.unsafe[rejectionKey(node)] = true
}

// rejectionKey names an error for rejection: the value itself when ==
// finds it again, otherwise its type. A value that is not comparable, or
// does not equal itself as with a NaN field, is rejected together with
// every error of its type, failing closed (ADR 0030 §3).
func rejectionKey(node error) any {
	if v := reflect.ValueOf(node); v.Comparable() && v.Equal(reflect.ValueOf(node)) {
		return node
	}
	return reflect.TypeOf(node)
}

// rejectedIn reports whether set holds node by identity or by type.
func rejectedIn(set map[any]bool, node error) bool {
	return set[reflect.TypeOf(node)] || set[rejectionKey(node)]
}

// inspectApplyError checks every recorder's failure chain before exemptions
// (ADR 0030 §3). Even after a violation, inspect every branch so a later
// panic cannot reach callers through a retained wrapper.
func inspectApplyError(in event.Envelope, err error) (safe error, failures []*event.ProcessingFailedError, invalid error) {
	var walk errorWalk
	return walk.inspectApplyError(in, err)
}

func (walk *errorWalk) inspectApplyError(in event.Envelope, err error) (safe error, failures []*event.ProcessingFailedError, invalid error) {
	walk.budget = maxApplyErrorNodes + walk.allowance
	walk.firstStop = walk.budget
	failures, problem := inspectBranch(err, nil, walk, func(node error) error {
		switch any(node) {
		case (*DurabilityError)(nil), (*LogFailedError)(nil), (*LogReadError)(nil), (*ResumeDivergenceError)(nil):
			return fmt.Errorf("journal: nil %T in Apply error", node)
		case (*event.ProcessingFailedError)(nil):
			return fmt.Errorf("journal: event %s at input %d has a nil processing failure", in.ID, in.Sequence)
		}
		switch any(node).(type) {
		case *ResumeDivergenceError, *DurabilityError:
			walk.firstStop = min(walk.firstStop, len(walk.nodes)-1)
		}
		if e, ok := any(node).(*LogReadError); ok && e.Err == nil {
			invalid = errors.New("journal: LogReadError with nil cause in Apply error")
		}
		return nil
	})
	// Only an Unwrap path carries the recorder failure by identity.
	// Move it ahead of a competing match, preserving independent causes
	// without probing any method twice (docs/manual/engine.md, "Account state in tests").
	target := -1
	if walk.target != nil {
		for i := 0; i < len(walk.nodes); i++ {
			if walk.end[i] < 0 {
				i = -walk.end[i] - 1
				continue
			}
			node := walk.nodes[i]
			if reflect.ValueOf(node).Comparable() && any(node) == any(walk.target) {
				target = i
				break
			}
		}
	}
	walk.found = target >= 0
	if problem == nil && target <= walk.firstStop {
		return err, failures, invalid
	}

	// A later occurrence can invalidate an earlier one. Drop every
	// enclosing wrapper without calling Unwrap again. For values without
	// identity, fail closed by type (rejectionKey, ADR 0030 §3).
	rejected := make(map[any]bool)
	for i, node := range walk.nodes {
		if walk.end[i] == 0 {
			rejected[rejectionKey(node)] = true
		}
	}
	var kept []error
	var alias []bool
	if problem == nil {
		// The recorder failure goes first, once: every Unwrap-reachable
		// alias of it moves there too.
		kept = append(kept, walk.target)
		alias = make([]bool, len(walk.nodes))
		for i := target; i < len(walk.nodes); {
			switch end := walk.end[i]; {
			case end < 0: // As-only match, outside the returned chain.
				i = -end
			case reflect.ValueOf(walk.nodes[i]).Comparable() && any(walk.nodes[i]) == any(walk.target):
				alias[i] = true
				walk.end[i] = -end
				i = end
			default:
				i++
			}
		}
	}
	nextBad := len(walk.nodes)
	for i, node := range slices.Backward(walk.nodes) {
		if problem == nil && alias[i] || rejectedIn(rejected, node) {
			nextBad = i
		}
		if walk.end[i] > nextBad {
			walk.end[i] = 0
		}
	}
	for i := 0; i < len(walk.nodes); {
		switch end := walk.end[i]; {
		case end < 0: // As-only match, outside the returned chain.
			i = -end
		case end == 0:
			i++
		default:
			kept = append(kept, walk.nodes[i])
			i = end
		}
	}
	if problem != nil {
		walk.found = target >= 0 && walk.end[target] > 0
		return errors.Join(kept...), nil, errors.Join(problem, invalid)
	}
	return errors.Join(kept...), failures, invalid
}

const maxApplyErrorDepth = 64

// maxApplyErrorNodes bounds the whole walk, not just one path: a shared or
// self-repeating non-comparable cause would otherwise multiply the work at
// every level up to the depth bound (ADR 0027, ADR 0030 §3).
const maxApplyErrorNodes = 1024

// resumeWrapperAllowance is how many errors and levels resume accepts
// beyond either limit: the wrappers its handler path and the recorder's
// own failures add. Past it, resume stops (ADR 0027 §6, docs/manual/engine.md).
const resumeWrapperAllowance = 8

const applyErrorLimitFormat = "journal: Apply error exceeds inspection limit of %d errors, so it cannot be inspected"

// inspectBranch records the extent of each safe branch so a rejection
// can keep independent siblings by identity (ADR 0027, ADR 0030 §3).
func inspectBranch(node error, path []error, walk *errorWalk, visit func(error) error) (failures []*event.ProcessingFailedError, problem error) {
	if node == nil {
		return nil, nil
	}
	if walk.budget <= 0 {
		walk.exhausted = true
		return nil, fmt.Errorf(applyErrorLimitFormat, maxApplyErrorNodes+walk.allowance)
	}
	walk.budget--
	index := len(walk.nodes)
	walk.nodes = append(walk.nodes, node)
	walk.end = append(walk.end, 0)
	// The depth bound also stops cycles through non-comparable errors.
	// A cause shared by separate branches is valid (ADR 0030 §3).
	if len(path) >= maxApplyErrorDepth+walk.allowance {
		return nil, fmt.Errorf("journal: Apply error exceeds inspection depth %d", maxApplyErrorDepth+walk.allowance)
	}
	if reflect.ValueOf(node).Comparable() && slices.Contains(path, node) {
		return nil, fmt.Errorf("journal: cycle through %T in Apply error", node)
	}
	if rejectedIn(walk.unsafe, node) {
		return nil, fmt.Errorf("journal: %T in the Apply error cannot be inspected", node)
	}
	as, hasAs := any(node).(interface{ As(any) bool })
	is, hasIs := any(node).(interface{ Is(error) bool })
	path = append(path, node)
	if err := visit(node); err != nil {
		return nil, err
	}
	next, err := unwrapNode(node)
	if err != nil {
		walk.markUnsafe(node)
		return nil, err
	}
	if failed, ok := any(node).(*event.ProcessingFailedError); ok {
		failures = append(failures, failed)
	}
	for i := range next {
		if walk.budget <= 0 {
			if !walk.exhausted {
				problem = errors.Join(problem, fmt.Errorf(applyErrorLimitFormat, maxApplyErrorNodes+walk.allowance))
				walk.exhausted = true
			}
			break
		}
		// A nil slot in a multi-error still costs a visit (ADR 0030 §3,
		// docs/manual/engine.md, "Account state in tests").
		child := next[i]
		if child == nil {
			walk.budget--
			continue
		}
		matches, issue := inspectBranch(child, path, walk, visit)
		failures = append(failures, matches...)
		if issue != nil {
			problem = errors.Join(problem, issue)
		}
	}
	if problem != nil {
		return nil, problem
	}
	// Probe the methods used for classification and refusal text only
	// after the children are safe to keep without their parent (ADR 0027 §6).
	defer func() {
		if recover() != nil {
			walk.markUnsafe(node)
			failures = nil
			problem = fmt.Errorf("journal: %T in the Apply error cannot be inspected", node)
		}
	}()
	if hasIs {
		is.Is(ErrProcessingFailed)
	}
	if hasAs {
		// A stop match without a result cannot be classified, so it is
		// rejected like a nil processing failure (ADR 0027 §6).
		var divergence *ResumeDivergenceError
		var durability *DurabilityError
		if as.As(&divergence) {
			if divergence == nil {
				walk.markUnsafe(node)
				return nil, fmt.Errorf("journal: %T in the Apply error cannot be inspected: its As reports a nil %T", node, divergence)
			}
			walk.firstStop = min(walk.firstStop, index)
		}
		if as.As(&durability) {
			if durability == nil {
				walk.markUnsafe(node)
				return nil, fmt.Errorf("journal: %T in the Apply error cannot be inspected: its As reports a nil %T", node, durability)
			}
			walk.firstStop = min(walk.firstStop, index)
		}
		var failed *event.ProcessingFailedError
		if as.As(&failed) {
			// As matches before Unwrap. A match outside the tree must
			// pass the same checks, including its cause (ADR 0030 §3).
			if i := slices.Index(failures, failed); i >= 0 {
				copy(failures[1:i+1], failures[:i])
				failures[0] = failed
			} else {
				start := len(walk.nodes)
				matches, issue := inspectBranch(failed, path, walk, visit)
				if len(walk.nodes) > start {
					walk.end[start] = -len(walk.nodes)
				}
				if issue != nil {
					return nil, issue
				}
				failures = append(matches, failures...)
			}
		}
	}
	_ = node.Error()
	walk.end[index] = len(walk.nodes)
	return failures, nil
}

// unwrapNode stops recording when a wrapper's Unwrap panics, for example
// on a nil receiver: an error tree that cannot be walked cannot prove a
// valid failure chain (ADR 0030 §3). It never formats the wrapper itself.
func unwrapNode(node error) (next []error, err error) {
	defer func() {
		if recover() != nil {
			next, err = nil, fmt.Errorf("journal: %T in the Apply error cannot be unwrapped", node)
		}
	}()
	switch e := any(node).(type) {
	case interface{ Unwrap() error }:
		if child := e.Unwrap(); child != nil {
			return []error{child}, nil
		}
		return nil, nil
	case interface{ Unwrap() []error }:
		return e.Unwrap(), nil
	}
	return nil, nil
}

// checkFatalGroup requires the final mark's ID, version and reason to
// match the input and its outcome (ADR 0030 §3). No earlier mark or
// account state is allowed. If failed is nil, the plain stopping refusal
// takes its reason from the Apply error. Otherwise pass the first validated
// failure for its refusal text or, for a counted input, its underlying cause.
// Pass the marked input first and preserve any stamp error. A stamped
// prefix alone can never satisfy the check.
func checkFatalGroup(group []Entry, failed *event.ProcessingFailedError, applyErr, stampErr error) error {
	in := group[0].Envelope
	id, version := "input-refused:"+in.ID, event.InputRefusedSchemaVersion
	reason := applyErr
	if failed != nil {
		reason = failed
		if !failed.Refused {
			id, version = "input-processing-failed:"+in.ID, event.InputProcessingFailedVersion
			reason = failed.Err
		}
	}
	last := len(group) - 1
	mark := group[last].Envelope
	var unexpected error
	for i := 1; i <= last; i++ {
		d := group[i].Envelope
		extraMark := i < last && d.Type == event.InputRefusedEventType && mark.Type == event.InputRefusedEventType
		if d.Type == event.AccountStateEventType || extraMark {
			unexpected = fmt.Errorf("journal: event %s at input %d has unexpected %s decision %s",
				in.ID, in.Sequence, d.Type, d.ID)
			break
		}
	}
	var validationErr error
	if stampErr == nil && last > 0 && mark.Type == event.InputRefusedEventType && mark.SchemaVersion == version && mark.ID == id {
		var got string
		got, validationErr = event.RefusalMarkReason(in, mark)
		if validationErr == nil && reason != nil && got == reason.Error() {
			return unexpected
		}
	}
	// A plain observation error can come from building state after
	// success. Without the observation's own mark it proves no refusal.
	// Also report a missing final state unless stamping completed
	// and the group ends in state (ADR 0030 §§1, 3).
	var missingState error
	if failed == nil && (stampErr != nil || mark.Type != event.AccountStateEventType) {
		missingState = missingFinalState(in)
	}
	return errors.Join(unexpected, fmt.Errorf("journal: event %s at input %d is missing final %s version %d mark %s with its original reason",
		in.ID, in.Sequence, event.InputRefusedEventType, version, id), validationErr, missingState)
}

// An ordinary refusal keeps its own version 1 mark and reason (ADR 0030 §3).
// When state is missing, Apply can also carry the builder failure. Identify
// the surviving mark without comparing its reason to that combined error.
func ordinaryRefusalMark(in, mark event.Envelope, applyErr error, hasState bool) bool {
	if mark.Type != event.InputRefusedEventType || mark.SchemaVersion != event.InputRefusedSchemaVersion ||
		mark.ID != "input-refused:"+in.ID {
		return false
	}
	if !hasState {
		return true
	}
	reason, err := event.RefusalMarkReason(in, mark)
	return err == nil && reason == applyErr.Error()
}
