package restart_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// TestTheConfigurationInputIsReadFieldByField: the strategy, the account
// and the account with its mode are each read from the log's first
// target-weight configuration input, and each reading depends on its own
// fields alone, so one field that does not read never refuses a reading of
// another. A log with no such input, or one whose field does not read, is
// refused as damaged (ADR 0026, point 5; ADR 0027).
func TestTheConfigurationInputIsReadFieldByField(t *testing.T) {
	const (
		good      = `{"strategy_id":"momentum","account_id":"DUIRA","mode":"paper"}`
		boost     = `{"strategy_id":"boost","account_id":"DUOTHER","mode":"live"}`
		unread    = "engine: the rebalance in progress of run-1.log cannot be read back: "
		missing   = unread + "it holds no target-weight configuration input"
		noID      = "its configuration does not name its account and a mode of dry-run, paper or live"
		undecoded = unread + "decode its configuration input c1: "
		noInput   = "it records no target-weight configuration, so its account and mode are unknown"
	)
	input := func(id, payload string) journal.Entry {
		return journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: id, Type: event.TargetWeightConfigurationEventType,
			SchemaVersion: event.TargetWeightConfigurationSchemaVersion, Payload: json.RawMessage(payload)}}
	}
	decision := input("c0", boost)
	decision.Kind = journal.KindDecision
	other := input("c0", boost)
	other.Envelope.Type = event.SessionClosedEventType
	cases := map[string]struct {
		entries []journal.Entry
		// momentum is IsMomentumLog's answer; strategy, account and identity
		// are the refusals of CheckRebalanceInProgress, RebalanceAtEnd and
		// FollowChain, "" for none. undecoded is followed by encoding/json's
		// own words, which a Go release may change.
		momentum                    bool
		strategy, account, identity string
	}{
		"no entries":     {nil, false, missing, missing, noInput},
		"only others":    {[]journal.Entry{decision, other}, false, missing, missing, noInput},
		"one":            {[]journal.Entry{input("c1", good)}, true, "", "", ""},
		"after others":   {[]journal.Entry{decision, other, input("c1", good)}, true, "", "", ""},
		"two, first won": {[]journal.Entry{input("c1", good), input("c2", boost)}, true, "", "", ""},
		"two, first damaged": {[]journal.Entry{input("c1", `{}`), input("c2", good)}, false,
			unread + "its configuration input c1 names no strategy", unread + "its configuration input c1 names no account", noID},
		"not JSON": {[]journal.Entry{input("c1", `{`)}, false,
			undecoded,
			undecoded, noID},
		"not an object": {[]journal.Entry{input("c1", `"x"`)}, false,
			undecoded,
			undecoded, noID},
		"null": {[]journal.Entry{input("c1", `null`)}, false,
			unread + "its configuration input c1 names no strategy", unread + "its configuration input c1 names no account", noID},
		"only the strategy unreadable": {[]journal.Entry{input("c1", `{"strategy_id":1,"account_id":"DUIRA","mode":"paper"}`)}, false,
			undecoded, "", ""},
		"only the account unreadable": {[]journal.Entry{input("c1", `{"strategy_id":"momentum","account_id":1,"mode":"paper"}`)}, true,
			undecoded,
			undecoded, noID},
		"only the mode unreadable": {[]journal.Entry{input("c1", `{"strategy_id":"momentum","account_id":"DUIRA","mode":1}`)}, true, "", "", noID},
		"no account":               {[]journal.Entry{input("c1", `{"strategy_id":"momentum","mode":"paper"}`)}, true, unread + "its configuration input c1 names no account", unread + "its configuration input c1 names no account", noID},
		"no known mode":            {[]journal.Entry{input("c1", `{"strategy_id":"momentum","account_id":"DUIRA","mode":"x"}`)}, true, "", "", noID},
	}
	says := func(err error, want string) bool {
		if err == nil || want == "" {
			return err == nil && want == ""
		}
		if want == undecoded {
			return strings.HasPrefix(err.Error(), undecoded) && len(err.Error()) > len(undecoded)
		}
		return err.Error() == want
	}
	approval := event.OperatorRunApprovedPayload{AccountID: "DUIRA", Momentum: &event.MomentumStateInForce{}}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := restart.IsMomentumLog(c.entries); got != c.momentum {
				t.Errorf("IsMomentumLog = %t, want %t", got, c.momentum)
			}
			if err := restart.CheckRebalanceInProgress(c.entries, approval, "run-1.log"); !says(err, c.strategy) {
				t.Errorf("CheckRebalanceInProgress:\n got %v\nwant %s", err, c.strategy)
			}
			if _, err := restart.RebalanceAtEnd(c.entries, "run-1.log"); !says(err, c.account) {
				t.Errorf("RebalanceAtEnd:\n got %v\nwant %s", err, c.account)
			}
			// An identity that reads leaves the chain to be judged on the rest of
			// the log, so only its own refusals are compared.
			_, refused := restart.FollowChain("run-1.log", reader(map[string]journal.Recovery{"run-1.log": {Entries: c.entries}}))
			got := ""
			var broken *restart.ChainError
			if errors.As(refused, &broken) && broken.Cause == restart.CauseIdentity {
				got = broken.Reason
			}
			if got != c.identity {
				t.Errorf("FollowChain:\n got %s\nwant %s", got, c.identity)
			}
		})
	}
}
