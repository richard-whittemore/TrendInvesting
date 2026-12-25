// Command ira-month-check checks the committed evidence that decision equality
// alone cannot establish (docs/runbooks/missed-rebalance.md, Rehearsing a month).
// It reads private copies only and never prints paths, payloads or account IDs.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

func main() {
	if len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "usage: ira-month-check trad-ira.config|roth-ira.config BUILD MONTH.log YYYY-MM-DDTHH:MM:SSZ")
		os.Exit(2)
	}
	if err := check(os.Args[1], os.Args[2], os.Args[3], os.Args[4]); err != nil {
		fmt.Fprintln(os.Stderr, "IRA rehearsal pending:", err)
		os.Exit(1)
	}
	fmt.Println(os.Args[4], "recorded month checks passed. Check the shadow report separately.")
}

// read reports only the location of damage. ADR 0027 recovery errors
// can contain private paths, identifiers and record contents.
func read(path string) (journal.Recovery, error) {
	dir, name := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	f, err := os.OpenInRoot(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return journal.Recovery{}, errors.New("missing durable log")
	}
	if err != nil {
		return journal.Recovery{}, errors.New("cannot open durable log")
	}
	defer func() { _ = f.Close() }()
	log, err := journal.RecoverLog(f)
	if err == nil {
		return log, nil
	}
	var damage *journal.LogDamageError
	var readErr *fs.PathError
	switch {
	case errors.As(err, &damage):
		return journal.Recovery{}, fmt.Errorf("invalid durable log at line %d", damage.Line)
	case errors.As(err, &readErr):
		return journal.Recovery{}, errors.New("cannot read durable log")
	}
	if info, statErr := f.Stat(); statErr == nil && info.Size() == 0 {
		return journal.Recovery{}, errors.New("empty durable log")
	}
	return journal.Recovery{}, errors.New("invalid durable log header")
}

func check(config, build, path, closeUTC string) error {
	const layout = "2006-01-02T15:04:05Z"
	end, err := time.Parse(layout, closeUTC)
	if err != nil || end.Format(layout) != closeUTC {
		return errors.New("use the UTC month-end close")
	}
	name := filepath.Base(config)
	if name != "trad-ira.config" && name != "roth-ira.config" {
		return errors.New("expected an IRA configuration")
	}
	raw, err := fs.ReadFile(os.DirFS(filepath.Dir(config)), name)
	if err != nil {
		return errors.New("cannot read installed configuration")
	}
	cfg, err := targetweight.LoadConfiguration(config, raw)
	if err != nil || cfg.Mode != event.TradingModeDryRun || cfg.StrategyID != event.TargetWeightStrategyMomentum {
		return errors.New("expected a valid Momentum dry-run configuration")
	}
	if filepath.Ext(path) != ".log" {
		return errors.New("expected a .log file")
	}
	log, err := read(path)
	if err != nil {
		return err
	}
	if len(log.Entries) == 0 {
		return errors.New("durable log has no committed records")
	}
	if build == "" || build == "dev" || log.Header.StrategyVersion != event.ComposeStrategyVersion(cfg.StrategyID, targetweight.MomentumRulesVersion, build) {
		return errors.New("installed strategy version differs")
	}
	first := log.Entries[0]
	encoded, err := json.Marshal(cfg)
	if err != nil || first.Kind != journal.KindInput || first.Envelope.Type != event.TargetWeightConfigurationEventType ||
		!bytes.Equal(encoded, first.Envelope.Payload) || event.TargetWeightConfigurationHash(cfg) != log.Header.ConfigurationHash {
		return errors.New("installed configuration or hash differs")
	}
	day := shadow.SessionOf(end)
	var approval event.OperatorRunApprovedPayload
	var following, tag string
	var closed bool
	for i, entry := range log.Entries {
		e := entry.Envelope
		if entry.Kind == journal.KindInput {
			var account struct {
				ID *string `json:"account_id"`
			}
			id := cfg.AccountID
			account.ID = &id
			if json.Unmarshal(e.Payload, &account) != nil || account.ID == nil || *account.ID != cfg.AccountID {
				return errors.New("invalid input or different account")
			}
			switch e.Type {
			case event.TargetWeightConfigurationEventType:
				if i != 0 {
					return errors.New("duplicate configuration")
				}
			case event.OperatorRunApprovedEventType:
				if i != 1 {
					return errors.New("approval must be second")
				}
				a, err := event.DecodeOperatorRunApproved(e.Payload)
				if err != nil || a.StrategyID() != cfg.StrategyID {
					return errors.New("invalid IRA approval")
				}
				approval = a
			case event.SessionCalendarEventType:
				var cal event.SessionCalendarPayload
				if json.Unmarshal(e.Payload, &cal) != nil || cal.Validate() != nil {
					return errors.New("invalid month-end calendar")
				}
				for _, s := range cal.Sessions {
					if s > day && (following == "" || s < following) {
						following = s
					}
				}
			case event.SessionClosedEventType:
				var session event.SessionClosedPayload
				if json.Unmarshal(e.Payload, &session) != nil {
					return errors.New("invalid session close")
				}
				closed = closed || session.PeriodEnd.Equal(end)
			}
		} else if e.Type == event.TargetsDecidedEventType {
			var p event.TargetsDecidedPayload
			if json.Unmarshal(e.Payload, &p) != nil {
				return errors.New("invalid decision")
			}
			if p.SessionPeriodEnd.Equal(end) {
				if tag != "" {
					return errors.New("duplicate decision")
				}
				if p.Outcome != event.TargetsOutcomeDecided || len(p.WithheldPicks) > 0 {
					return errors.New("withheld decision or picks")
				}
				tag = e.ID
			}
		}
	}
	if err := history(path, log, approval); err != nil {
		return err
	}
	if !closed || following == "" || following[:7] == day[:7] {
		return errors.New("month-end close and following session not proved")
	}
	if tag == "" {
		return errors.New("missing decision")
	}
	return orders(log.Entries, tag)
}

// crashPrefix matches the committed part copied on resume (ADR 0027 §6).
// A clean stop rules out a crash even when every entry matches.
func crashPrefix(earlier, selected journal.Recovery) bool {
	if earlier.Stopped || earlier.Header != selected.Header || len(earlier.Entries) > len(selected.Entries) {
		return false
	}
	for i, entry := range earlier.Entries {
		other := selected.Entries[i]
		if entry.Kind != other.Kind || !bytes.Equal(event.CanonicalEnvelopeBytes(entry.Envelope), event.CanonicalEnvelopeBytes(other.Envelope)) {
			return false
		}
	}
	return true
}

// history checks the approval against the same predecessor set as a fresh
// start (ADR 0027). Pass the validated approval or its zero value if absent.
// A configuration-only run carries no new state.
func history(path string, log journal.Recovery, a event.OperatorRunApprovedPayload) error {
	dir := filepath.Dir(path)
	files, err := restart.ListLogs(dir, ".log")
	if err != nil {
		return errors.New("cannot list predecessor logs")
	}
	var names []string
	var logs []journal.Recovery
	prior := map[string]journal.Recovery{}
	firstCopy := 0
	for i, file := range files {
		if file.Name == filepath.Base(path) {
			break
		}
		r, err := read(filepath.Join(dir, file.Name))
		if err != nil {
			return fmt.Errorf("predecessor log %d: %w", i+1, err)
		}
		if restart.OpensWith(r, log.Header, log.Entries[0].Envelope) {
			if file.Name == a.PreviousLog || !crashPrefix(r, log) {
				return fmt.Errorf("repeated start in predecessor log %d", i+1)
			}
			if firstCopy == 0 {
				firstCopy = i + 1
			}
			continue
		}
		// Only the latest run can resume. An intervening run makes the
		// earlier match a repeated start (ADR 0027 §6).
		if firstCopy != 0 {
			if len(r.Entries) != 0 {
				return fmt.Errorf("repeated start in predecessor log %d", firstCopy)
			}
			continue
		}
		prior[file.Name] = r
		names = append(names, file.Name)
		logs = append(logs, r)
	}
	runs := restart.Classify(names, logs)
	latest, ok := runs.Latest()
	if a.PreviousLog == "" {
		if ok {
			return errors.New("earlier run requires predecessor approval")
		}
		return nil
	}
	if !ok {
		return errors.New("no predecessor run found")
	}
	if latest != a.PreviousLog {
		return errors.New("approval predecessor is not the latest run")
	}
	if !restart.PreviousLogApproved(prior[latest], a) {
		return errors.New("approval final hash differs")
	}
	state := latest
	if restart.CutShort(prior[latest]) {
		for i := len(runs.Runs) - 2; i >= 0; i-- {
			if !restart.CutShort(prior[runs.Runs[i]]) {
				state = runs.Runs[i]
				break
			}
		}
	}
	entries := prior[state].Entries
	for _, checkState := range []struct {
		name  string
		check func([]journal.Entry, event.OperatorRunApprovedPayload, string) error
	}{
		{"rebalance in progress", restart.CheckRebalanceInProgress},
		{"incident in force", restart.CheckIncidentInForce},
		{"sale attempt", restart.CheckSaleAttempt},
		{"pending cash", restart.CheckPendingCash},
	} {
		if checkState.check(entries, a, state) != nil {
			return fmt.Errorf("approval differs from predecessor state (%s, log %d)", checkState.name, slices.Index(names, state)+1)
		}
	}
	return nil
}

// orders checks both phases under one decision tag (ADR 0026, point 2).
// Every release in the run must explicitly say send=false.
func orders(entries []journal.Entry, tag string) error {
	const plan = "order-planned:"
	prefixes := map[string]string{
		event.OrderPlannedEventType:  plan,
		event.OrderReleasedEventType: "risk-order-released:",
		event.OrderRefusedEventType:  "risk-order-refused:",
	}
	seen := map[string]bool{}
	var refs []string
	for _, entry := range entries {
		e := entry.Envelope
		prefix, order := prefixes[e.Type]
		if entry.Kind != journal.KindDecision {
			continue
		}
		if !order {
			if e.ID == tag {
				refs = append(refs, e.CausationID, e.CorrelationID)
			}
			continue
		}
		var p struct {
			Client string `json:"client_order_id"`
			Plan   string `json:"plan_id"`
			Tag    string `json:"tag"`
			Send   *bool  `json:"send"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			return errors.New("invalid order")
		}
		if e.Type == event.OrderReleasedEventType && (p.Send == nil || *p.Send) {
			return errors.New("release without send=false")
		}
		if p.Tag != tag {
			continue
		}
		if e.Type == event.OrderRefusedEventType {
			return errors.New("order refused for this decision")
		}
		if p.Client == "" || e.ID != prefix+p.Client || seen[e.ID] {
			return errors.New("missing, duplicate or inconsistent order identity")
		}
		if e.Type == event.OrderReleasedEventType && (p.Plan != plan+p.Client || !seen[p.Plan]) {
			return errors.New("release does not name its earlier plan")
		}
		seen[e.ID] = true
		refs = append(refs, e.CausationID, e.CorrelationID, p.Plan)
	}
	for _, ref := range refs {
		for _, prefix := range prefixes {
			if strings.HasPrefix(ref, prefix) && !seen[ref] {
				return errors.New("unresolved order reference")
			}
		}
	}
	return nil
}
