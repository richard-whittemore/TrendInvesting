package journal_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// Keep the complete release and start from input 2 even when the run
// never committed the configuration that start names (ADR 0030 §§1–2).
func checkOpeningAbsent(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		f := openingControl(t, stateSteps(t, "release"))
		f.steps, f.prior = f.steps[1:], nil
		f.reject(t, "missing opening configuration")
	})
	t.Run("non_engine_source", func(t *testing.T) {
		f := openingControl(t, stateSteps(t, "release"))
		f.steps[0].in.Source = "adapter"
		f.reject(t, "missing opening configuration")
	})
}

func (f openingFixture) changeOpening(t *testing.T, from, to string) {
	t.Helper()
	in := &f.steps[0].in
	if bytes.Count(in.Payload, []byte(from)) != 1 {
		t.Fatalf("expected exactly one %s in the opening configuration", from)
	}
	in.Payload = bytes.Replace(in.Payload, []byte(from), []byte(to), 1)
	in.PayloadHash = event.HashPayload(in.Payload)
}

// A matching hash cannot replace strict decoding and validation at the
// recorded version (ADR 0015, ADR 0016, ADR 0030 §1).
func checkOpeningUndecodable(t *testing.T) {
	t.Run("wrong_type", func(t *testing.T) {
		f := openingControl(t, stateSteps(t, "release"))
		f.changeOpening(t, `"mode":"dry-run"`, `"mode":42`)
		f.reject(t, "cannot decode opening configuration")
	})
	for _, tc := range []struct {
		name    string
		version uint32
		leaf    string
	}{
		{"unknown_field", 7, `json: unknown field "unexpected"`},
		{"incompatible_version", 8, `configuration version 8 does not describe execution rule ""`},
		{"unsupported_version", 9, `configuration version 9 does not describe execution rule ""`},
		{"invalid_boost", 7, "a boost configuration sets no momentum or execution section beyond the execution max snapshot age"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := openingControl(t, stateSteps(t, "release"))
			in := &f.steps[0].in
			in.SchemaVersion = tc.version
			defect := "invalid opening configuration "
			switch tc.name {
			case "unknown_field":
				f.changeOpening(t, `"mode":`, `"unexpected":true,"mode":`)
				defect = "cannot decode opening configuration "
			case "invalid_boost":
				f.changeOpening(t, `"execution":{`, `"execution":{"fractional_increment":"0.0001",`)
			}
			var cfg event.TargetWeightConfigurationPayload
			stateCheck(t, json.Unmarshal(in.Payload, &cfg))
			if event.TargetWeightConfigurationHash(cfg) != f.header.ConfigurationHash {
				t.Fatal("fault changed the derived configuration hash")
			}
			f.rejectWithCause(t, defect+in.ID, tc.leaf)
		})
	}
}

func checkOpeningAmbiguous(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		key            string
		nonASCII       bool
	}{
		{"duplicate_account", `"account_id"`, `"account_id":"foreign-account","account_id"`, "account_id", false},
		{"nested_duplicate", `"max_exposure"`, `"max_exposure":1,"max_exposure"`, "max_exposure", false},
		{"case_fold_duplicate", `"max_exposure"`, `"MAX_EXPOSURE":1,"max_exposure"`, "max_exposure", false},
		{"non_ascii_key", `"limits"`, `"limitſ"`, "", true},
		{"case_alias/account_id", `"account_id"`, `"Account_ID"`, "", false},
		{"case_alias/strategy_id", `"strategy_id"`, `"Strategy_ID"`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := openingControl(t, stateSteps(t, "release"))
			in := &f.steps[0].in
			var original, cfg event.TargetWeightConfigurationPayload
			stateCheck(t, event.DecodeStrict(in.Payload, &original))
			f.changeOpening(t, tc.from, tc.to)
			stateCheck(t, event.DecodeStrict(in.Payload, &cfg))
			stateCheck(t, cfg.ValidateSchema(in.SchemaVersion))
			if !reflect.DeepEqual(cfg, original) || event.TargetWeightConfigurationHash(cfg) != f.header.ConfigurationHash {
				t.Fatal("key mutation changed the decoded configuration or its hash")
			}
			if tc.key != "" || tc.nonASCII {
				f.rejectOpeningKey(t, tc.key, tc.nonASCII)
				return
			}
			f.reject(t, fmt.Sprintf("ambiguous opening configuration %s: missing %s", in.ID, tc.from))
		})
	}
	t.Run("lossless", checkOpeningAccountText)
}

// Match the release, start and run identity to the account encoding/json
// returns. Only the opening text should disqualify the run (ADR 0030 §§1–2).
func checkOpeningAccountText(t *testing.T) {
	for _, tc := range []struct{ name, account string }{
		{"lone_surrogate", `"synthetic-boost\ud800"`},
		{"explicit_replacement", `"synthetic-boost\ufffd"`},
		{"padded", `"synthetic-boost "`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := openingControl(t, stateSteps(t, "release"))
			f.changeOpening(t, `"synthetic-boost"`, tc.account)
			in, step := &f.steps[0].in, &f.steps[1]
			var cfg event.TargetWeightConfigurationPayload
			stateCheck(t, event.DecodeStrict(in.Payload, &cfg))
			stateCheck(t, cfg.ValidateSchema(in.SchemaVersion))
			hash := event.TargetWeightConfigurationHash(cfg)
			in.ID = "configuration:" + hash
			f.header.ConfigurationHash, in.ConfigurationHash, step.in.ConfigurationHash = hash, hash, hash

			d := &step.prefix[0]
			var release event.OrderReleasedPayload
			stateCheck(t, event.DecodeStrict(d.Payload, &release))
			release.AccountID = cfg.AccountID
			*d = stateEnvelope(t, step.in, d.ID, d.Type, d.SchemaVersion, release)
			f.state().ConfigurationHash = hash
			changeRunState(t, f.state(), func(p *event.AccountStatePayload) {
				p.AccountID, p.Standing[0].AccountID = cfg.AccountID, cfg.AccountID
				p.Start.ConfigurationInputID = in.ID
			})
			f.reject(t, "ambiguous opening configuration "+in.ID+": account_id must decode losslessly to a nonempty, unpadded string")
		})
	}
}
