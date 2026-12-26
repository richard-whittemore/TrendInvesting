package restart_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// The chain of runs follows a log's approval only when the engine that
// wrote the log applied it (ADR 0027, amended 2026-10-17, notes of
// 2026-10-28 and 2026-12-17; ADR 0025, point 3): the engine's second input,
// straight after its configuration, at input sequences 1 and 2, of the
// configuration's hash, strategy version and account, at a schema version
// this build reads, carrying the state of the strategy the configuration
// names, and, for an IRA, named by the run's acceptance. Every fixture here
// is synthetic.

const appliedHash = "sha256:" + "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00"

// engineRun is a synthetic paper log shaped as the engine starts one for
// strategy (boost or momentum): its configuration, then its approval, both
// recorded by the engine, and for Momentum the run's acceptance of the
// approval. previous "" states a starting book.
func engineRun(t *testing.T, name, previous, strategy string) journal.Recovery {
	t.Helper()
	account, version := "joint", boostVersion
	approval := event.OperatorRunApprovedPayload{
		AccountID: account, ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC),
	}
	if strategy == event.TargetWeightStrategyMomentum {
		account, version = "ira", momentumVersion
		approval.AccountID = account
		approval.Momentum = &event.MomentumStateInForce{}
	} else {
		approval.Boost = event.BoostStateInForce{Latched: new(false)}
	}
	if previous == "" {
		approval.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 1000, Currency: "USD"}
	} else {
		approval.PreviousLog, approval.PreviousLogFinalHash = previous, hashOf(previous)
	}
	config := recorded(t, journal.KindInput, "cfg:"+name, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion,
		event.TargetWeightConfigurationPayload{StrategyID: strategy, AccountID: account, Mode: event.TradingModePaper})
	ap := recorded(t, journal.KindInput, "approved:"+name, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, approval)
	for i, e := range []*journal.Entry{&config, &ap} {
		e.Envelope.Source, e.Envelope.Sequence, e.Envelope.StrategyVersion, e.Envelope.ConfigurationHash = "engine", uint64(i+1), version, appliedHash
	}
	entries := []journal.Entry{config, ap}
	if strategy == event.TargetWeightStrategyMomentum {
		entries = append(entries, caused(recorded(t, journal.KindDecision, "accepted:"+name, event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion,
			event.RunApprovalAcceptedPayload{AccountID: account, ApprovalID: ap.Envelope.ID, ApprovalSequence: 2}), ap))
	}
	return journal.Recovery{Entries: entries, FinalRecordHash: hashOf(name)}
}

// rewrite returns recovery with fn applied to a copy of its entries.
func rewrite(recovery journal.Recovery, fn func([]journal.Entry) []journal.Entry) journal.Recovery {
	entries := append([]journal.Entry(nil), recovery.Entries...)
	recovery.Entries = fn(entries)
	return recovery
}

// rePayload re-encodes the payload of entry through fn.
func rePayload[P any](t *testing.T, entry *journal.Entry, fn func(*P)) {
	t.Helper()
	var p P
	if err := json.Unmarshal(entry.Envelope.Payload, &p); err != nil {
		t.Fatal(err)
	}
	fn(&p)
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	entry.Envelope.Payload = raw
}

// checkRefusedAt follows the chain b.log -> a.log of strategy with fn
// applied to the log at, and wants a CauseApproval break at that log,
// raised before the log its approval names is read, with the newer runs
// kept intact, and naming want in its reason.
func checkRefusedAt(t *testing.T, strategy, at, want string, fn func(*testing.T, []journal.Entry) []journal.Entry) {
	t.Helper()
	logs := map[string]journal.Recovery{
		"a.log": engineRun(t, "a.log", "", strategy),
		"b.log": engineRun(t, "b.log", "a.log", strategy),
	}
	logs[at] = rewrite(logs[at], func(e []journal.Entry) []journal.Entry { return fn(t, e) })
	asked := map[string]bool{}
	chain, err := restart.FollowChain("b.log", recordingReader(logs, asked))
	var ce *restart.ChainError
	if !errors.As(err, &ce) || ce.Run != at || ce.Cause != restart.CauseApproval || !strings.Contains(ce.Reason, want) {
		t.Fatalf("FollowChain = %v, %v; want a %q break at %s naming %q", names(chain), err, restart.CauseApproval, at, want)
	}
	if at == "b.log" && asked["a.log"] {
		t.Errorf("a.log was read, but the approval naming it was refused first")
	}
	if wantIntact := map[string]int{"b.log": 0, "a.log": 1}[at]; len(ce.Intact) != wantIntact {
		t.Errorf("Intact = %v, want %d newer runs", names(ce.Intact), wantIntact)
	}
}

// bothStrategies runs fn once for Boost and once for Momentum, at the
// current log and at the earlier one.
func bothStrategies(t *testing.T, fn func(t *testing.T, strategy, at string)) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		for _, at := range []string{"b.log", "a.log"} {
			t.Run(strategy+" "+at, func(t *testing.T) { fn(t, strategy, at) })
		}
	}
}

// TestEngineShapedChainsFollowWhole pins the positive side: Boost and IRA
// chains shaped as the engine starts them, each IRA log with its
// acceptance, follow whole from a starting-book first run.
func TestEngineShapedChainsFollowWhole(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		t.Run(strategy, func(t *testing.T) {
			logs := map[string]journal.Recovery{
				"a.log": engineRun(t, "a.log", "", strategy),
				"b.log": engineRun(t, "b.log", "a.log", strategy),
				"c.log": engineRun(t, "c.log", "b.log", strategy),
			}
			chain, err := restart.FollowChain("c.log", reader(logs))
			if err != nil || strings.Join(names(chain), ",") != "a.log,b.log,c.log" {
				t.Fatalf("FollowChain = %v, %v; want the whole chain", names(chain), err)
			}
		})
	}
}

// TestFollowChainRefusesAnApprovalTheEngineDidNotRecord: an input not from
// the engine is not one the engine applied (ADR 0025, point 3).
func TestFollowChainRefusesAnApprovalTheEngineDidNotRecord(t *testing.T) {
	for _, index := range []int{0, 1} {
		bothStrategies(t, func(t *testing.T, strategy, at string) {
			checkRefusedAt(t, strategy, at, "from the engine", func(_ *testing.T, e []journal.Entry) []journal.Entry {
				e[index].Envelope.Source = "adapter"
				return e
			})
		})
	}
}

// TestFollowChainRefusesAnApprovalOfAnotherConfiguration: the approval
// carries its configuration input's hash.
func TestFollowChainRefusesAnApprovalOfAnotherConfiguration(t *testing.T) {
	bothStrategies(t, func(t *testing.T, strategy, at string) {
		checkRefusedAt(t, strategy, at, "different configuration hash", func(_ *testing.T, e []journal.Entry) []journal.Entry {
			e[1].Envelope.ConfigurationHash = hashOf("other")
			return e
		})
	})
}

// TestFollowChainRefusesAnApprovalOfAnotherStrategyVersion: the approval
// carries its configuration's strategy version. An older rules version on
// both records still follows: every upgrade is a fresh run, so a chain
// spans rules versions.
func TestFollowChainRefusesAnApprovalOfAnotherStrategyVersion(t *testing.T) {
	bothStrategies(t, func(t *testing.T, strategy, at string) {
		checkRefusedAt(t, strategy, at, "differs from the opening configuration's", func(_ *testing.T, e []journal.Entry) []journal.Entry {
			e[1].Envelope.StrategyVersion += ".other"
			return e
		})
	})
	logs := map[string]journal.Recovery{
		"a.log": rewrite(engineRun(t, "a.log", "", event.TargetWeightStrategyBoost), func(e []journal.Entry) []journal.Entry {
			e[0].Envelope.StrategyVersion, e[1].Envelope.StrategyVersion = "boost/1.0.0+old", "boost/1.0.0+old"
			return e
		}),
		"b.log": engineRun(t, "b.log", "a.log", event.TargetWeightStrategyBoost),
	}
	if chain, err := restart.FollowChain("b.log", reader(logs)); err != nil || len(chain) != 2 {
		t.Errorf("an older rules version on both records: FollowChain = %v, %v; want both runs", names(chain), err)
	}
}

// TestFollowChainRefusesAnApprovalOutOfItsInputSequence: the configuration
// and approval are input sequences 1 and 2.
func TestFollowChainRefusesAnApprovalOutOfItsInputSequence(t *testing.T) {
	for _, index := range []int{0, 1} {
		bothStrategies(t, func(t *testing.T, strategy, at string) {
			checkRefusedAt(t, strategy, at, "at sequences 1 and 2", func(_ *testing.T, e []journal.Entry) []journal.Entry {
				e[index].Envelope.Sequence = 3
				return e
			})
		})
	}
}

// TestFollowChainRefusesAnApprovalForAnotherAccount: the approval is for
// the account its configuration names, even when the log it names is of
// the current account.
func TestFollowChainRefusesAnApprovalForAnotherAccount(t *testing.T) {
	bothStrategies(t, func(t *testing.T, strategy, at string) {
		checkRefusedAt(t, strategy, at, "approval is for another account", func(t *testing.T, e []journal.Entry) []journal.Entry {
			rePayload(t, &e[1], func(p *event.OperatorRunApprovedPayload) { p.AccountID = "other" })
			if strategy == event.TargetWeightStrategyMomentum {
				rePayload(t, &e[2], func(p *event.RunApprovalAcceptedPayload) { p.AccountID = "other" })
			}
			return e
		})
	})
}

// TestFollowChainRefusesAnApprovalCarryingTheOtherStrategysState: Boost's
// approval states its latch and no momentum state; an IRA's its momentum
// state (ADR 0026, point 5).
func TestFollowChainRefusesAnApprovalCarryingTheOtherStrategysState(t *testing.T) {
	for _, at := range []string{"b.log", "a.log"} {
		checkRefusedAt(t, event.TargetWeightStrategyBoost, at, "momentum state instead of Boost's latch", func(t *testing.T, e []journal.Entry) []journal.Entry {
			rePayload(t, &e[1], func(p *event.OperatorRunApprovedPayload) {
				p.Boost, p.Momentum = event.BoostStateInForce{}, &event.MomentumStateInForce{}
			})
			return e
		})
		// Refused for its contents, though its run accepted none: the
		// quarantine remedy is only for an otherwise well-formed approval
		// (docs/manual/restart.md), so this keeps the stop for a person.
		for _, want := range []string{"Boost's latch instead of an IRA's momentum state", "keep the log unchanged and stop for a person"} {
			checkRefusedAt(t, event.TargetWeightStrategyMomentum, at, want, func(t *testing.T, e []journal.Entry) []journal.Entry {
				rePayload(t, &e[1], func(p *event.OperatorRunApprovedPayload) {
					p.Boost, p.Momentum = event.BoostStateInForce{Latched: new(false)}, nil
				})
				return e[:2]
			})
		}
	}
}

// TestFollowChainRefusesAnApprovalInALogOfNoKnownStrategy: without Boost or
// Momentum named, no approval rule applies.
func TestFollowChainRefusesAnApprovalInALogOfNoKnownStrategy(t *testing.T) {
	for name, strategy := range map[string]string{"none": "", "unknown": "turtle"} {
		t.Run(name, func(t *testing.T) {
			for _, at := range []string{"b.log", "a.log"} {
				checkRefusedAt(t, event.TargetWeightStrategyBoost, at, "approval rule applies", func(t *testing.T, e []journal.Entry) []journal.Entry {
					rePayload(t, &e[0], func(p *map[string]any) { (*p)["strategy_id"] = strategy })
					return e
				})
			}
		})
	}
}

// TestFollowChainRefusesAnApprovalAtASchemaVersionThisBuildDoesNotRead:
// version 1 of the approval, and an unknown version, are not ones the
// engine's handler reads (ADR 0015).
func TestFollowChainRefusesAnApprovalAtASchemaVersionThisBuildDoesNotRead(t *testing.T) {
	for _, version := range []uint32{1, 99} {
		bothStrategies(t, func(t *testing.T, strategy, at string) {
			checkRefusedAt(t, strategy, at, "schema version", func(_ *testing.T, e []journal.Entry) []journal.Entry {
				e[1].Envelope.SchemaVersion = version
				return e
			})
		})
	}
}

// TestFollowChainRefusesAnIRAApprovalItsRunDidNotAccept: an IRA run commits
// a refused approval with no mark, so its acceptance is the only evidence
// the approval was applied (ADR 0027, note of 2026-10-28). A run that
// accepted none is given restart.md's remedy for that refusal: check the
// log's identity, quarantine it, approve the run before it.
func TestFollowChainRefusesAnIRAApprovalItsRunDidNotAccept(t *testing.T) {
	const remedy = "as docs/manual/restart.md says for `its run refused its approval ... and accepted none`"
	for _, at := range []string{"b.log", "a.log"} {
		for _, want := range []string{"refused its approval", remedy} {
			checkRefusedAt(t, event.TargetWeightStrategyMomentum, at, want, func(_ *testing.T, e []journal.Entry) []journal.Entry {
				return e[:2]
			})
		}
		// The run accepted a later approval input, not the one in its
		// place: the placed one was not applied.
		checkRefusedAt(t, event.TargetWeightStrategyMomentum, at, "accepted no approval at its second record", func(t *testing.T, e []journal.Entry) []journal.Entry {
			later := e[1]
			later.Envelope.ID, later.Envelope.Sequence = "approved:later", 3
			acceptance := caused(e[2], later)
			rePayload(t, &acceptance, func(p *event.RunApprovalAcceptedPayload) { p.ApprovalID, p.ApprovalSequence = "approved:later", 3 })
			return []journal.Entry{e[0], e[1], later, acceptance}
		})
	}
}

// TestFollowChainRefusesAnIRALogOfTwoApprovalsAcceptingNoneForAPerson: a
// log holds at most one approval (ADR 0027), so a second one, with no
// acceptance, is a stop for a person, never the quarantine remedy for an
// approval its run accepted none of (docs/manual/restart.md).
func TestFollowChainRefusesAnIRALogOfTwoApprovalsAcceptingNoneForAPerson(t *testing.T) {
	for _, at := range []string{"b.log", "a.log"} {
		for _, want := range []string{"keep the log unchanged and stop for a person"} {
			checkRefusedAt(t, event.TargetWeightStrategyMomentum, at, want, func(_ *testing.T, e []journal.Entry) []journal.Entry {
				second := e[1]
				second.Envelope.ID, second.Envelope.Sequence = "approved:second", 3
				return []journal.Entry{e[0], e[1], second}
			})
		}
	}
}

// TestFollowChainRefusesAnIRAAcceptanceThatDoesNotFit: the acceptance names
// the approval's ID, sequence, account and rebalance, inside its group, at
// a version this build reads, once.
func TestFollowChainRefusesAnIRAAcceptanceThatDoesNotFit(t *testing.T) {
	accept := func(fn func(*event.RunApprovalAcceptedPayload)) func(*testing.T, []journal.Entry) []journal.Entry {
		return func(t *testing.T, e []journal.Entry) []journal.Entry {
			rePayload(t, &e[2], fn)
			return e
		}
	}
	for name, fn := range map[string]func(*testing.T, []journal.Entry) []journal.Entry{
		"another approval": accept(func(p *event.RunApprovalAcceptedPayload) { p.ApprovalID = "other" }),
		"another sequence": accept(func(p *event.RunApprovalAcceptedPayload) { p.ApprovalSequence = 3 }),
		"another account":  accept(func(p *event.RunApprovalAcceptedPayload) { p.AccountID = "other" }),
		"another rebalance": accept(func(p *event.RunApprovalAcceptedPayload) {
			p.RebalanceInProgress = &event.RebalanceInProgress{}
		}),
		"does not decode": func(_ *testing.T, e []journal.Entry) []journal.Entry {
			e[2].Envelope.Payload = []byte(`{`)
			return e
		},
		"unknown version": func(_ *testing.T, e []journal.Entry) []journal.Entry {
			e[2].Envelope.SchemaVersion = 99
			return e
		},
		"a second acceptance": func(_ *testing.T, e []journal.Entry) []journal.Entry {
			return append(e, e[2])
		},
		"outside the approval's group": func(t *testing.T, e []journal.Entry) []journal.Entry {
			session := sessionInput(t, "session:1")
			session.Envelope.Sequence = 3
			return append(append(e[:2:2], session), e[2])
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, at := range []string{"b.log", "a.log"} {
				checkRefusedAt(t, event.TargetWeightStrategyMomentum, at, "cannot be read back", fn)
			}
		})
	}
}

// TestFollowChainRefusesAnAcceptanceInABoostLog: only a Momentum run
// records an acceptance (ADR 0027, note of 2026-10-28), as every Boost
// reader holds.
func TestFollowChainRefusesAnAcceptanceInABoostLog(t *testing.T) {
	for _, at := range []string{"b.log", "a.log"} {
		checkRefusedAt(t, event.TargetWeightStrategyBoost, at, "does not establish Momentum", func(t *testing.T, e []journal.Entry) []journal.Entry {
			return append(e, recorded(t, journal.KindDecision, "accepted", event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion,
				event.RunApprovalAcceptedPayload{AccountID: "joint", ApprovalID: e[1].Envelope.ID, ApprovalSequence: 2}))
		})
	}
}

// TestFollowChainRefusesAFirstRunsApprovalTheEngineDidNotApply: a first
// run's approval that the engine did not apply never ends the chain as a
// whole history.
func TestFollowChainRefusesAFirstRunsApprovalTheEngineDidNotApply(t *testing.T) {
	checkRefusedAt(t, event.TargetWeightStrategyBoost, "a.log", "from the engine", func(_ *testing.T, e []journal.Entry) []journal.Entry {
		e[1].Envelope.Source = "test"
		return e
	})
	checkRefusedAt(t, event.TargetWeightStrategyMomentum, "a.log", "refused its approval", func(_ *testing.T, e []journal.Entry) []journal.Entry {
		return e[:2]
	})
}
