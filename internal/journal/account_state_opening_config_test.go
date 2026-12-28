package journal_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// Freeze the emissions before changing any input or stamp. The header
// independently identifies the run (ADR 0016, ADR 0030 §§1–2).
type openingFixture struct {
	header journal.LogHeader
	steps  []stateStep
	prior  []journal.Entry
}

func openingControl(t *testing.T, steps []stateStep) openingFixture {
	t.Helper()
	control := newStateRun(t, steps, true, intact)
	control.commit(t, steps, intact)
	steps[len(steps)-1].prefix = slices.Clone(control.emitted)
	entries := control.Entries()
	return openingFixture{control.log.Header(), steps, entries[:len(entries)-1-len(control.emitted)]}
}

func (f openingFixture) state() *event.Envelope {
	out := f.steps[len(f.steps)-1].prefix
	return &out[len(out)-1]
}

// Only the opted-out source may commit the faulty group (ADR 0030 §§1, 4).
func (f openingFixture) source(t *testing.T) (source *stateRun, prior, group []journal.Entry) {
	t.Helper()
	last := len(f.steps) - 1
	step := f.steps[last]
	prior = slices.Clone(f.prior)
	if len(prior) > 0 {
		prior[0].Envelope = f.steps[0].in
	}
	group = expectedGroup(step, prior, step.prefix)
	for _, e := range joined(prior, group) {
		d := e.Envelope
		stateCheck(t, d.Validate())
		if d.Type == event.AccountStateEventType {
			_, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			stateCheck(t, err)
		}
	}
	source = newStateRunWithHeader(t, f.steps, false, dropState, f.header)
	source.commit(t, f.steps, dropState)
	assertEntries(t, source.Entries(), joined(prior, group))
	return source, prior, group
}

func (f openingFixture) reject(t *testing.T, defect string) {
	t.Helper()
	f.rejectWithCause(t, defect, "")
}

func (f openingFixture) rejectWithCause(t *testing.T, defect, leaf string) {
	t.Helper()
	source, prior, group := f.source(t)
	step := f.steps[len(f.steps)-1]
	want := fmt.Sprintf("journal: event %s at input %d: strategy.account.state at emission %d: %s",
		step.in.ID, step.in.Sequence, len(step.prefix)-1, defect)
	diagnostic := func(err error, _ string) bool {
		if leaf != "" {
			return hasStampCause(err, want, leaf)
		}
		switch defect {
		case "opening-version decomposition error":
			_, _, _, cause := event.DecomposeStrategyVersion(f.header.StrategyVersion)
			return cause != nil && hasStampCause(err, "", cause.Error()) && strings.Contains(err.Error(), want)
		case "cannot decode opening configuration":
			var cause *json.UnmarshalTypeError
			return errors.As(err, &cause) && strings.Contains(err.Error(), want+" "+f.steps[0].in.ID)
		}
		return err != nil && strings.Contains(err.Error(), want)
	}
	source.checkRejectedEmissions(t, f.steps, dropState, step.prefix, prior, group, matchingPrefix, diagnostic, want)
}

func otherBuild(t *testing.T, version string) string {
	t.Helper()
	id, rules, build, err := event.DecomposeStrategyVersion(version)
	stateCheck(t, err)
	return event.ComposeStrategyVersion(id, rules, build+"-other")
}

func foreignConfiguration(t *testing.T, in event.Envelope) event.Envelope {
	t.Helper()
	var cfg event.TargetWeightConfigurationPayload
	stateCheck(t, event.DecodeStrict(in.Payload, &cfg))
	cfg.AccountID = "foreign-account"
	foreign := stateEnvelope(t, in, in.ID, in.Type, in.SchemaVersion, cfg)
	foreign.Source, foreign.Sequence = in.Source, in.Sequence
	foreign.ConfigurationHash = event.TargetWeightConfigurationHash(cfg)
	stateCheck(t, foreign.Validate())
	return foreign
}

// Use the Momentum dry-run configuration and its complete start with
// the same quiet market input as the Boost control (ADR 0030 §2).
func momentumOpening(t *testing.T) openingFixture {
	t.Helper()
	steps := stateSteps(t, "quiet_first")
	raw, err := os.ReadFile("../../cmd/engine/testdata/momentum-dry-run.json")
	stateCheck(t, err)
	var cfg event.TargetWeightConfigurationPayload
	stateCheck(t, event.DecodeStrict(raw, &cfg))
	cfg.DefaultCashBuffer()
	hash := event.TargetWeightConfigurationHash(cfg)
	version := event.ComposeStrategyVersion(cfg.StrategyID, targetweight.MomentumRulesVersion, "synthetic")
	for i := range steps {
		steps[i].in.ConfigurationHash, steps[i].in.StrategyVersion = hash, version
	}
	config := stateEnvelope(t, steps[0].in, "configuration:"+hash, event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), cfg)
	config.Sequence, config.Source = 1, "engine"
	steps[0].in = config
	state, err := buildState(t, config.ID, steps[1], false)
	stateCheck(t, err)
	changeRunState(t, &state, func(p *event.AccountStatePayload) {
		p.AccountID = cfg.AccountID
		p.Standing[0].AccountID = cfg.AccountID
		foreignStrategy(p)
	})
	steps[1].prefix = []event.Envelope{state}
	control := newStateRun(t, steps, true, dropState)
	control.commit(t, steps, dropState)
	entries := control.Entries()
	control.checkState(t, steps[1], entries[2].Envelope, entries[:1])
	return openingFixture{control.log.Header(), steps, entries[:1]}
}

func checkOpeningConfiguration(t *testing.T) {
	t.Run("opening_absent", checkOpeningAbsent)
	t.Run("opening_undecodable", checkOpeningUndecodable)
	t.Run("opening_ambiguous", checkOpeningAmbiguous)
	t.Run("first_state", checkFirstState)
	t.Run("opening_identity", checkOpeningIdentity)
	t.Run("opening_strategy", checkOpeningStrategy)
	t.Run("second_configuration", func(t *testing.T) {
		steps := stateSteps(t, "second_configuration")
		other := foreignConfiguration(t, steps[1].in)
		steps[1].in.Payload, steps[1].in.PayloadHash = other.Payload, other.PayloadHash
		f := openingControl(t, steps)
		changeRunState(t, f.state(), foreignAccount)
		f.reject(t, "account mismatch")
	})
	t.Run("refused_first_state", func(t *testing.T) {
		f := refusedClearance(t, 2)
		changeRunState(t, f.state(), foreignAccount)
		f.reject(t, "account mismatch")
	})
	t.Run("resume_first_state", checkFirstStateResume)
	t.Run("refused_replacement", func(t *testing.T) {
		f := refusedClearance(t, 3)
		changeRunState(t, f.state(), foreignAccount)
		f.reject(t, "account mismatch")
	})
	t.Run("resume_replacement", func(t *testing.T) {
		steps := stateSteps(t, "release_after_state")
		source, prior, _ := stateReplacementSource(t, steps, false, func(d *event.Envelope) {
			changeRunState(t, d, foreignAccount)
		})
		want := "journal: event close at input 3: strategy.account.state at emission 1: account mismatch"
		checkResumeStateFailure(t, steps, source, prior, "", want, false)
	})
}

func checkFirstState(t *testing.T) {
	t.Run("momentum", func(t *testing.T) { momentumOpening(t) })
	for _, field := range []string{"account", "strategy", "configuration hash", "strategy version", "build", "source"} {
		t.Run(field, func(t *testing.T) {
			f := openingControl(t, stateSteps(t, "quiet_first"))
			d := f.state()
			want := field + " mismatch"
			switch field {
			case "account":
				changeRunState(t, d, foreignAccount)
			case "strategy":
				changeRunState(t, d, foreignStrategy)
			case "configuration hash":
				d.ConfigurationHash = foreignConfiguration(t, f.steps[0].in).ConfigurationHash
			case "strategy version":
				d.StrategyVersion = event.ComposeStrategyVersion("momentum", targetweight.MomentumRulesVersion, "synthetic")
			case "build":
				d.StrategyVersion = otherBuild(t, d.StrategyVersion)
				want = "strategy version mismatch"
			case "source":
				d.Source = "foreign-source"
			}
			f.reject(t, want)
		})
	}
}

// A repeated or non-ASCII key prevents both readers from returning any records (ADR 0027).
// Check the live refusal and the unchanged log directly (ADR 0030 §§1–2).
func (f openingFixture) rejectOpeningKey(t *testing.T, key string, nonASCII bool) {
	t.Helper()
	opening, step := f.steps[0].in, f.steps[1]
	prior := []journal.Entry{{Kind: journal.KindInput, Envelope: opening}}
	held := joined(prior, expectedGroup(step, prior, step.prefix))
	records := make([]journal.Record, len(held))
	for i, e := range held {
		stateCheck(t, e.Envelope.Validate())
		records[i] = journal.Record{Sequence: uint64(i + 1), Kind: e.Kind, Envelope: e.Envelope}
	}
	_, err := event.DecodeAccountState(f.state().Payload, f.state().SchemaVersion)
	stateCheck(t, err)
	want := "journal: event close at input 2: strategy.account.state at emission 1: ambiguous opening configuration " + opening.ID
	cause := event.RefuseAmbiguousPayload(opening.Type, opening.Payload)
	if cause == nil {
		t.Fatal("expected an ambiguous payload")
	}
	diagnostic := func(err error) bool { return hasStampCause(err, want, cause.Error()) }
	checkReader := func(t *testing.T, err error, count int) {
		t.Helper()
		repeated := wantRepeated(t, err)
		if count != 0 || repeated.Line != 2 || repeated.Key != key || repeated.NonASCII != nonASCII {
			t.Fatalf("reader returned %d records and %v, want opening key %q, non-ASCII=%t", count, err, key, nonASCII)
		}
	}
	for _, path := range []string{"recorder", "engine"} {
		t.Run(path, func(t *testing.T) {
			r := newStateRunWithHeader(t, f.steps, true, dropState, f.header)
			out, err := r.through.Apply(t.Context(), opening)
			stateCheck(t, err)
			assertEntries(t, r.Entries(), prior)
			before, ok := r.Committed(opening.ID)
			if !ok || len(out) != 0 || !reflect.DeepEqual(before.Input, opening) {
				t.Fatal("opening configuration was not committed")
			}
			calls, hash := slices.Clone(r.disk.calls), r.log.FinalRecordHash()
			written, durable := bytes.Clone(r.disk.written.Bytes()), bytes.Clone(r.disk.durable)
			if !bytes.Equal(written, durable) || !bytes.Contains(durable, opening.Payload) {
				t.Fatal("log did not preserve the opening payload")
			}
			recovery, err := journal.RecoverLog(bytes.NewReader(durable))
			checkReader(t, err, len(recovery.Entries))
			apply := r.Apply
			if path == "engine" {
				apply = r.through.Apply
			}
			input := step.in
			input.Payload = bytes.Clone(input.Payload)
			out, err = apply(t.Context(), input)
			input.Payload[0] = '!'
			if !reflect.DeepEqual(r.emitted, step.prefix) {
				t.Fatal("handler did not emit the expected release and state")
			}
			for _, d := range r.emitted {
				d.Payload[0] = '!'
			}
			checkStateCause(t, step, err, dropState)
			if out != nil || !r.Failed() || !diagnostic(err) {
				t.Fatalf("released=%d, failed=%t, got %v, want %s", len(out), r.Failed(), err, want)
			}
			h, err := r.Header(f.header.ConfigurationHash, f.header.StrategyVersion)
			stateCheck(t, err)
			expected := rechainJournal(t, h, records)
			r.checkRejectionRetries(t, step, dropState, diagnostic, func() {
				got, ok := r.Committed(opening.ID)
				if !ok || !reflect.DeepEqual(got, before) || r.calls != 2 || !slices.Equal(calls, r.disk.calls) ||
					hash != r.log.FinalRecordHash() || !bytes.Equal(written, r.disk.written.Bytes()) || !bytes.Equal(durable, r.disk.durable) {
					t.Fatal("changed durable history after ambiguous opening")
				}
				assertEntries(t, r.Entries(), held)
				var actual bytes.Buffer
				stateCheck(t, r.WriteJournal(&actual, h))
				if !bytes.Equal(actual.Bytes(), expected) {
					t.Fatal("journal lost live evidence")
				}
				_, read, err := journal.Read(&actual)
				checkReader(t, err, len(read))
			})
		})
	}
}

func checkOpeningIdentity(t *testing.T) {
	for _, tc := range []struct{ name, key string }{
		{"repeated_key", `"account_id":"foreign-account","account_id"`},
		{"case_alias", `"ACCOUNT_ID"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := openingControl(t, stateSteps(t, "release"))
			opening := &f.steps[0].in
			opening.Payload = bytes.Replace(opening.Payload, []byte(`"account_id"`), []byte(tc.key), 1)
			opening.PayloadHash = event.HashPayload(opening.Payload)
			var cfg event.TargetWeightConfigurationPayload
			stateCheck(t, event.DecodeStrict(opening.Payload, &cfg))
			stateCheck(t, cfg.ValidateSchema(opening.SchemaVersion))
			if event.TargetWeightConfigurationHash(cfg) != f.header.ConfigurationHash {
				t.Fatal("ambiguous key changed the decoded configuration hash")
			}
			if tc.name == "repeated_key" {
				f.rejectOpeningKey(t, "account_id", false)
			} else {
				f.reject(t, "ambiguous opening configuration")
			}
		})
	}
	for _, name := range []string{"a", "a_release", "b", "b_foreign_input", "c"} {
		t.Run(name, func(t *testing.T) {
			fixture := "quiet_first"
			if name == "a_release" {
				fixture = "release"
			}
			f := openingControl(t, stateSteps(t, fixture))
			opening := &f.steps[0].in
			other := foreignConfiguration(t, *opening)
			if name == "c" {
				opening.ConfigurationHash = other.ConfigurationHash
				f.reject(t, "opening-stamp mismatch")
				return
			}
			opening.Payload, opening.PayloadHash = other.Payload, other.PayloadHash
			if name == "b" || name == "b_foreign_input" {
				opening.ConfigurationHash = other.ConfigurationHash
			}
			if name == "b_foreign_input" {
				f.steps[1].in.ConfigurationHash = other.ConfigurationHash
			}
			changeRunState(t, f.state(), foreignAccount)
			f.reject(t, "opening-to-header mismatch")
		})
	}
	t.Run("absent", func(t *testing.T) {
		steps := stateSteps(t, "quiet_first")
		bar := steps[1]
		bar.in.Sequence = 1
		state, err := buildState(t, steps[0].in.ID, bar, false)
		stateCheck(t, err)
		bar.prefix = []event.Envelope{state}
		f := openingFixture{journal.NewLogHeader(bar.in.ConfigurationHash, bar.in.StrategyVersion), []stateStep{bar}, nil}
		f.reject(t, "missing opening configuration")
	})
	for _, tc := range []struct{ name, payload, defect string }{
		{"unreadable", `{"account_id":42}`, "cannot decode opening configuration"},
		{"non_object", `[]`, "cannot decode opening configuration"},
		{"invalid_mode", `{"account_id":"synthetic-boost","strategy_id":"boost","mode":42}`, "cannot decode opening configuration"},
		{"empty", `{"account_id":"","strategy_id":"boost"}`, "ambiguous opening configuration"},
		{"padded", `{"account_id":"synthetic-boost","strategy_id":"boost "}`, "ambiguous opening configuration"},
		{"lossy", `{"account_id":"synthetic-boost\ud800","strategy_id":"boost"}`, "ambiguous opening configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := openingControl(t, stateSteps(t, "quiet_first"))
			opening := &f.steps[0].in
			opening.Payload = []byte(tc.payload)
			opening.PayloadHash = event.HashPayload(opening.Payload)
			f.reject(t, tc.defect)
		})
	}
	t.Run("schema", func(t *testing.T) {
		f := openingControl(t, stateSteps(t, "quiet_first"))
		f.steps[0].in.SchemaVersion++
		f.reject(t, "invalid opening configuration")
	})
}

func checkOpeningStrategy(t *testing.T) {
	for _, name := range []string{"boost", "boost_release", "momentum", "stamp_strategy", "stamp_build", "malformed"} {
		t.Run(name, func(t *testing.T) {
			fixture := "quiet_first"
			if name == "boost_release" {
				fixture = "release"
			}
			f := openingControl(t, stateSteps(t, fixture))
			version := event.ComposeStrategyVersion("momentum", targetweight.MomentumRulesVersion, "synthetic")
			want := "opening-strategy mismatch"
			switch name {
			case "boost_release":
				f.steps[1].in.StrategyVersion = version
				f.steps[1].prefix[0].StrategyVersion = version
			case "momentum":
				version = f.header.StrategyVersion
				f = momentumOpening(t)
			case "stamp_strategy", "stamp_build":
				if name == "stamp_build" {
					version = otherBuild(t, f.header.StrategyVersion)
				}
				f.steps[0].in.StrategyVersion = version
				f.reject(t, "opening-version mismatch")
				return
			case "malformed":
				version, _, _ = strings.Cut(f.header.StrategyVersion, "+")
				want = "opening-version decomposition error"
			}
			f.header.StrategyVersion = version
			f.steps[0].in.StrategyVersion = version
			f.state().StrategyVersion = version
			f.reject(t, want)
		})
	}
}

// A clearance for another account is a plain refusal. Its state still
// describes this run (ADR 0030 §§1–3, targetweight.Handler.applyClearance).
func refusedClearance(t *testing.T, sequence uint64) openingFixture {
	t.Helper()
	steps := stateSteps(t, "quiet_first")[:sequence-1]
	step := refusalStep(t, steps[0].in, "clearance", "clearance", "plain", sequence)
	var p event.RebalanceClearedPayload
	stateCheck(t, event.DecodeStrict(step.in.Payload, &p))
	p.AccountID = "foreign-account"
	stateCheck(t, p.Validate())
	raw, err := json.Marshal(p)
	stateCheck(t, err)
	step.in.Payload, step.in.PayloadHash = raw, event.HashPayload(raw)
	step.err = fmt.Errorf("targetweight: clearance %s is for account %q; this run decides %q", step.in.ID, p.AccountID, "synthetic-boost")
	step.prefix[0] = stateEnvelope(t, step.in, "input-refused:"+step.in.ID, event.InputRefusedEventType, 1,
		event.InputRefusedPayload{InputID: step.in.ID, InputType: step.in.Type, Reason: step.err.Error()})
	return openingControl(t, append(steps, step))
}

func checkFirstStateResume(t *testing.T) {
	f := openingControl(t, stateSteps(t, "quiet_first"))
	changeRunState(t, f.state(), foreignAccount)
	source, prior, _ := f.source(t)
	want := "journal: event bar:1 at input 2: strategy.account.state at emission 0: account mismatch"
	checkResumeStateFailure(t, f.steps, source, prior, "", want, false)
	t.Run("opted_out", func(t *testing.T) {
		dest := newStateRun(t, f.steps, false, dropState)
		_, _, _, err := resumeStateRun(t, source, dest, f.steps[1])
		stateCheck(t, err)
		dest.checkReproduced(t, source.snapshot(t))
	})
}
