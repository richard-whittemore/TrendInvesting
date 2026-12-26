package report_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

const run1Hash = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// approvalEnvelope is the approval p recorded in log name, as writeRun
// records it.
func approvalEnvelope(t *testing.T, name string, p *event.OperatorRunApprovedPayload) event.Envelope {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	at := day(0)
	return event.Envelope{ID: "approved:" + name, Type: event.OperatorRunApprovedEventType, EnvelopeVersion: event.CurrentEnvelopeVersion,
		SchemaVersion: event.OperatorRunApprovedSchemaVersion, EventTime: at, RecordedAt: at,
		Sequence: 2, Source: testSource(event.OperatorRunApprovedEventType), StrategyVersion: "v", ConfigurationHash: "h", PayloadHash: event.HashPayload(raw), Payload: raw}
}

// inputs is a recovery of the envelopes, each a committed input.
func inputs(hash string, envelopes ...event.Envelope) journal.Recovery {
	r := journal.Recovery{FinalRecordHash: hash}
	for _, e := range envelopes {
		r.Entries = append(r.Entries, journal.Entry{Kind: journal.KindInput, Envelope: e})
	}
	return r
}

// firstRun is run1.log, a first run of the joint account.
func firstRun(t *testing.T) journal.Recovery {
	cfg := newStream(t).out[0]
	return inputs(run1Hash, cfg, approvalEnvelope(t, "run1.log", approvalOf("", "")))
}

// otherBar is a bar of an instrument that is not the benchmark, which
// ForHistory keeps only as one of a log's first two records.
func otherBar(t *testing.T) event.Envelope {
	s := newStream(t)
	s.bar(0, "QQQ", 300)
	return s.out[1]
}

// TestEarlierRunsOfACurrentLogWithAMisplacedApprovalAreBrokenAtIt: the
// engine applies an approval only as the log's second record, straight after
// its configuration (ADR 0027, amended 2026-10-17), so a current log whose
// approval follows a bar is broken at itself, and the log that approval
// names is never read into the history.
func TestEarlierRunsOfACurrentLogWithAMisplacedApprovalAreBrokenAtIt(t *testing.T) {
	cfg := newStream(t).out[0]
	current := inputs("sha256:2", cfg, otherBar(t), approvalEnvelope(t, "run2.log", approvalOf("run1.log", run1Hash)))
	h := report.EarlierRunsOfRecovery("/logs/run2.log", current, func(path string) (journal.Recovery, error) {
		t.Fatalf("%s was read; a misplaced approval names no earlier run", path)
		return journal.Recovery{}, nil
	})
	if h.Broken == nil || h.Broken.Run != "run2.log" || h.Broken.Previous != "" || h.Broken.Cause != restart.CauseApproval || len(h.Earlier) != 0 {
		t.Fatalf("history = %+v, broken = %+v; want broken at run2.log by its approval, with no earlier runs", h, h.Broken)
	}
	if got := report.HistoryUnavailable(h.Broken); got != "history unavailable: the chain of runs is broken at run2.log" {
		t.Errorf("line = %q", got)
	}
}

// TestForHistoryKeepsAMisplacedApprovalMisplaced: ForHistory keeps a log's
// first two records and every later approval in order, so an earlier log
// kept between reads holds a misplaced approval out of its place still, and
// the chain is broken at that log, the log it names never read.
func TestForHistoryKeepsAMisplacedApprovalMisplaced(t *testing.T) {
	cfg := newStream(t).out[0]
	bar := otherBar(t)
	run2 := inputs("sha256:2222222222222222222222222222222222222222222222222222222222222222", cfg, bar, bar, approvalEnvelope(t, "run2.log", approvalOf("run1.log", run1Hash)))
	run2.Entries[2].Envelope.ID = "bar:other"
	kept := report.ForHistory(run2, "SPY")
	var types []string
	for _, e := range kept.Entries {
		types = append(types, e.Envelope.Type)
	}
	if want := []string{event.TargetWeightConfigurationEventType, event.CompletedBarEventType, event.OperatorRunApprovedEventType}; strings.Join(types, ",") != strings.Join(want, ",") {
		t.Fatalf("kept %v, want the configuration, the first bar and the approval", types)
	}
	current := inputs("sha256:3", cfg, approvalEnvelope(t, "run3.log", approvalOf("run2.log", run2.FinalRecordHash)))
	h := report.EarlierRunsOfRecovery("/logs/run3.log", current, func(path string) (journal.Recovery, error) {
		if path == "/logs/run2.log" {
			return kept, nil
		}
		t.Fatalf("%s was read; the break is at run2.log", path)
		return journal.Recovery{}, nil
	})
	if h.Broken == nil || h.Broken.Run != "run2.log" || h.Broken.Cause != restart.CauseApproval || len(h.Earlier) != 0 {
		t.Fatalf("broken = %+v, earlier = %d; want broken at run2.log by its approval", h.Broken, len(h.Earlier))
	}
	placed := report.ForHistory(firstRun(t), "SPY")
	whole := report.EarlierRunsOfRecovery("/logs/run2.log", inputs("sha256:2", cfg, approvalEnvelope(t, "run2.log", approvalOf("run1.log", run1Hash))), func(string) (journal.Recovery, error) { return placed, nil })
	if whole.Broken != nil || len(whole.Earlier) != 2 {
		t.Fatalf("a placed approval through ForHistory: broken = %+v, earlier = %d", whole.Broken, len(whole.Earlier))
	}
}

// TestTheChainAndTheReadersAgreeOnWhereTheApprovalIs: the chain of runs and
// the report's readers each hold the placement rule (ADR 0027, amended
// 2026-10-17), the chain because the report reads it. Over inputs alone, on
// Boost logs with a configuration that reads in full, an approval is applied
// exactly when the chain follows it. Out of scope here: the readers' checks
// the chain does not make (the configuration reading, the account and
// momentum state, an IRA's acceptance) and the chain's check of the record's
// kind, which the readers do not make.
func TestTheChainAndTheReadersAgreeOnWhereTheApprovalIs(t *testing.T) {
	cfg := newStream(t).out[0]
	bar := otherBar(t)
	ap := approvalEnvelope(t, "run2.log", approvalOf("run1.log", run1Hash))
	for name, c := range map[string]struct {
		log []event.Envelope
		at  int
	}{
		"second, after the configuration": {[]event.Envelope{cfg, ap}, 1},
		"after a bar":                     {[]event.Envelope{cfg, bar, ap}, 2},
		"at another index":                {[]event.Envelope{cfg, bar, bar, ap}, 3},
		"second, configuration later":     {[]event.Envelope{bar, ap, cfg}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			applied, err := report.AppliedApproval(c.log, c.at)
			if err != nil {
				t.Fatal(err)
			}
			_, chainErr := restart.FollowChain("run2.log", func(name string) (journal.Recovery, error) {
				switch name {
				case "run2.log":
					return inputs("sha256:2", c.log...), nil
				case "run1.log":
					return firstRun(t), nil
				}
				return journal.Recovery{}, errors.New("no such log")
			})
			if applied != (chainErr == nil) {
				t.Fatalf("applied = %t, chain error = %v; the two disagree", applied, chainErr)
			}
		})
	}
}

// iraRun is a synthetic IRA paper log as the engine starts one: its
// configuration, its approval naming previous (a starting book when ""),
// the run's acceptance of that approval, then a bar. Its final record hash
// is hash.
func iraRun(t *testing.T, name, previous, previousHash, hash string) journal.Recovery {
	t.Helper()
	encode := func(p any) json.RawMessage {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	at := day(0)
	shaped := func(id, eventType string, version uint32, seq uint64, p any) event.Envelope {
		raw := encode(p)
		return event.Envelope{ID: id, Type: eventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: version, EventTime: at, RecordedAt: at,
			Sequence: seq, Source: testSource(eventType), StrategyVersion: "v", ConfigurationHash: "h", PayloadHash: event.HashPayload(raw), Payload: raw}
	}
	approval := event.OperatorRunApprovedPayload{AccountID: "ira", ApprovedBy: "owner", ApprovedAt: at, Momentum: &event.MomentumStateInForce{}}
	if previous == "" {
		approval.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 1000, Currency: "USD"}
	} else {
		approval.PreviousLog, approval.PreviousLogFinalHash = previous, previousHash
	}
	cfg := shaped("cfg:"+name, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, 1,
		event.TargetWeightConfigurationPayload{StrategyID: event.TargetWeightStrategyMomentum, AccountID: "ira", Mode: event.TradingModePaper})
	ap := shaped("approved:"+name, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, 2, approval)
	accepted := shaped("accepted:"+name, event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion, 0,
		event.RunApprovalAcceptedPayload{AccountID: "ira", ApprovalID: ap.ID, ApprovalSequence: 2})
	accepted.CausationID = ap.ID // the run's recorder stamps the approval it decided on
	bar := otherBar(t)
	bar.Sequence = 3
	return journal.Recovery{FinalRecordHash: hash, Entries: []journal.Entry{
		{Kind: journal.KindInput, Envelope: cfg}, {Kind: journal.KindInput, Envelope: ap},
		{Kind: journal.KindDecision, Envelope: accepted}, {Kind: journal.KindInput, Envelope: bar},
	}}
}

// TestForHistoryKeepsTheApprovalAcceptance: an IRA run's acceptance of its
// approval is the only evidence the approval was applied (ADR 0027, note of
// 2026-10-28), and the chain of runs reads it, so ForHistory keeps it with
// its envelope whole: the restart readers refuse an acceptance not caused by
// its approval (docs/manual/restart.md, "The IRA records which approval it
// accepted").
func TestForHistoryKeepsTheApprovalAcceptance(t *testing.T) {
	kept := report.ForHistory(iraRun(t, "run1.log", "", "", run1Hash), "SPY")
	for _, e := range kept.Entries {
		if e.Kind == journal.KindDecision && e.Envelope.Type == event.RunApprovalAcceptedEventType {
			if e.Envelope.CausationID != "approved:run1.log" {
				t.Fatalf("kept the acceptance caused by %q, want approved:run1.log", e.Envelope.CausationID)
			}
			return
		}
	}
	t.Fatalf("kept %+v, want the approval acceptance kept", kept.Entries)
}

// TestEarlierRunsOfAnIRAChainFollowThroughTheHistoryCache: earlier IRA logs
// kept between reads by ForHistory still follow whole, each with its
// acceptance, its causation and its approval's configuration hash, so the
// history is not broken by the cache.
func TestEarlierRunsOfAnIRAChainFollowThroughTheHistoryCache(t *testing.T) {
	const run2Hash = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	logs := map[string]journal.Recovery{
		"run1.log": iraRun(t, "run1.log", "", "", run1Hash),
		"run2.log": iraRun(t, "run2.log", "run1.log", run1Hash, run2Hash),
	}
	current := iraRun(t, "run3.log", "run2.log", run2Hash, "sha256:3")
	chain, err := restart.FollowChain("run3.log", func(name string) (journal.Recovery, error) {
		if name == "run3.log" {
			return current, nil
		}
		return report.ForHistory(logs[name], "SPY"), nil
	})
	if err != nil || len(chain) != 3 {
		t.Fatalf("FollowChain = %d links, %v; want run1.log, run2.log and run3.log", len(chain), err)
	}
}

// TestAnAcceptanceInALaterInputsGroupIsRefusedThroughTheHistoryCache: an
// acceptance belongs to the group of the nearest input before it (ADR 0027,
// note of 2026-10-28), so an earlier IRA log whose acceptance follows a later
// input accepted nothing at its second record, and the chain refuses it
// through ForHistory as it does over the whole log: the stricter side where
// readers differ (AGENTS.md, fail closed).
func TestAnAcceptanceInALaterInputsGroupIsRefusedThroughTheHistoryCache(t *testing.T) {
	const run2Hash = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	earlier := iraRun(t, "run1.log", "", "", run1Hash)
	e := earlier.Entries
	e[2], e[3] = e[3], e[2]
	e[2].Envelope.Sequence = 3
	current := iraRun(t, "run2.log", "run1.log", run1Hash, run2Hash)
	for _, cached := range []bool{false, true} {
		_, err := restart.FollowChain("run2.log", func(name string) (journal.Recovery, error) {
			if name == "run2.log" {
				return current, nil
			}
			if cached {
				return report.ForHistory(earlier, "SPY"), nil
			}
			return earlier, nil
		})
		if err == nil {
			t.Fatalf("FollowChain (through the history cache: %v) followed run1.log, whose acceptance sits in a later input's group; want it refused", cached)
		}
	}
}
