package restart_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// identityRun is a synthetic recovery of one run: its header and opening
// configuration as the engine records them, with payload as the
// configuration's payload and version as every stamp.
func identityRun(payload, version string) journal.Recovery {
	config := configurationEntry()
	config.Envelope.Payload = []byte(payload)
	config.Envelope.StrategyVersion = version
	config.Envelope.ConfigurationHash = "sha256:cfg"
	return journal.Recovery{
		Header:  journal.NewLogHeader("sha256:cfg", version),
		Entries: []journal.Entry{config},
	}
}

// TestPreviousRunAcceptsItsOwnAccountsRun: a log whose header, opening
// configuration and stamps agree, naming the configured account, is the
// account's previous run (ADR 0017's identity rule, ADR 0027).
func TestPreviousRunAcceptsItsOwnAccountsRun(t *testing.T) {
	strategy, err := restart.PreviousRun(identityRun(`{"strategy_id":"boost","account_id":"joint"}`, boostVersion), "joint", "run.log")
	if err != nil || strategy != event.TargetWeightStrategyBoost {
		t.Fatalf("PreviousRun = %q, %v; want boost, nil", strategy, err)
	}
}

// TestPreviousRunRefusesAnotherOrUnreadableIdentity: a log naming another
// account, or whose opening identity is missing, misplaced, ambiguous or
// contradicts its header or stamp, is refused for a person to act on, never
// inherited (fail closed, AGENTS.md; docs/manual/restart.md).
func TestPreviousRunRefusesAnotherOrUnreadableIdentity(t *testing.T) {
	momentumVersion := strings.Replace(boostVersion, "boost/", "momentum/", 1)
	own := `{"strategy_id":"boost","account_id":"joint"}`
	cases := []struct {
		name string
		run  func() journal.Recovery
		want string
	}{
		{"another account", func() journal.Recovery {
			return identityRun(`{"strategy_id":"boost","account_id":"other"}`, boostVersion)
		}, `names account "other"`},
		{"no account", func() journal.Recovery { return identityRun(`{"strategy_id":"boost"}`, boostVersion) }, "account_id"},
		{"account not a string", func() journal.Recovery {
			return identityRun(`{"strategy_id":"boost","account_id":7}`, boostVersion)
		}, "account_id"},
		{"account alias", func() journal.Recovery {
			return identityRun(`{"strategy_id":"boost","Account_ID":"joint"}`, boostVersion)
		}, "account_id"},
		{"case-variant duplicate account", func() journal.Recovery {
			return identityRun(`{"strategy_id":"boost","account_id":"joint","ACCOUNT_ID":"other"}`, boostVersion)
		}, "more than once"},
		{"duplicate account, other order", func() journal.Recovery {
			return identityRun(`{"strategy_id":"boost","ACCOUNT_ID":"other","account_id":"joint"}`, boostVersion)
		}, "more than once"},
		{"payload not an object", func() journal.Recovery { return identityRun(`["boost","joint"]`, boostVersion) }, "does not decode"},
		{"no strategy", func() journal.Recovery { return identityRun(`{"account_id":"joint"}`, boostVersion) }, "strategy_id"},
		{"no entries", func() journal.Recovery {
			r := identityRun(own, boostVersion)
			r.Entries = nil
			return r
		}, "opening"},
		{"configuration not from the engine", func() journal.Recovery {
			r := identityRun(own, boostVersion)
			r.Entries[0].Envelope.Source = "test"
			return r
		}, "opening"},
		{"configuration not at sequence 1", func() journal.Recovery {
			r := identityRun(own, boostVersion)
			r.Entries[0].Envelope.Sequence = 2
			return r
		}, "opening"},
		{"configuration not first", func() journal.Recovery {
			r := identityRun(own, boostVersion)
			r.Entries = append([]journal.Entry{boostApproval(t, "approved", false, false)}, r.Entries...)
			return r
		}, "opening"},
		{"ambiguous envelope", func() journal.Recovery {
			r := identityRun(own, boostVersion)
			r.Entries[0].Envelope.Ambiguity = `it states "payload" twice`
			return r
		}, "ambiguous"},
		{"stamp names another strategy", func() journal.Recovery {
			return identityRun(own, momentumVersion)
		}, "strategy version"},
		{"stamp does not decompose", func() journal.Recovery {
			return identityRun(own, "boost/1.6.0/test")
		}, "strategy version"},
		{"header names another strategy", func() journal.Recovery {
			r := identityRun(own, boostVersion)
			r.Header = journal.NewLogHeader("sha256:cfg", momentumVersion)
			return r
		}, "header"},
		{"header names another configuration", func() journal.Recovery {
			r := identityRun(own, boostVersion)
			r.Header = journal.NewLogHeader("sha256:other", boostVersion)
			return r
		}, "header"},
		{"empty header", func() journal.Recovery {
			r := identityRun(own, boostVersion)
			r.Header = journal.LogHeader{}
			return r
		}, "header"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := restart.PreviousRun(c.run(), "joint", "run.log")
			if err == nil {
				t.Fatal("PreviousRun accepted the log")
			}
			if !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "run.log") {
				t.Errorf("PreviousRun = %v; want it to name run.log and say %q", err, c.want)
			}
		})
	}
}
