package targetweight_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

type dividendLog struct{ bytes.Buffer }

func (*dividendLog) Sync() error { return nil }

// TestDividendReplayAcrossTheOldRefusal holds the build stamp fixed for
// resume (ADR 0027). Diagnostics can differ, recorded groups cannot (ADR 0016).
func TestDividendReplayAcrossTheOldRefusal(t *testing.T) {
	for _, tc := range []struct {
		cfg    event.TargetWeightConfigurationPayload
		rules  string
		inputs []event.Envelope
		cash   float64
	}{
		{testConfiguration(), targetweight.BoostRulesVersion, simulate(t, options{}).inputs, 4000},
		{momentumConfiguration(), targetweight.MomentumRulesVersion, simulateMomentum(t, momentumOptions{}).inputs, 10000},
	} {
		t.Run(tc.cfg.StrategyID, func(t *testing.T) {
			version := event.ComposeStrategyVersion(tc.cfg.StrategyID, tc.rules, "fixture")
			header := journal.NewLogHeader(tc.inputs[0].ConfigurationHash, version)
			fresh := func(old bool) replay.Handler {
				h, err := targetweight.New(version, tc.cfg, targetweight.Options{DecideFrom: sessionEnd(0)})
				if err != nil {
					t.Fatal(err)
				}
				if old {
					return oldDividendHandler(h)
				}
				return h
			}
			durable := func(old bool, buf *dividendLog) (*replay.Engine, *journal.Recorder) {
				log, err := journal.CreateLog(buf, header)
				if err != nil {
					t.Fatal(err)
				}
				rec := journal.NewDurableRecorder(fresh(old), log, 1000)
				engine, err := replay.New(rec)
				if err != nil {
					t.Fatal(err)
				}
				return engine, rec
			}
			s := &stream{hash: header.ConfigurationHash}
			dividend := dividendInput(t, s, sessionEnd(0), false)
			control := []event.Envelope{tc.inputs[0]}
			for _, in := range tc.inputs[1:] {
				control = append(control, in)
				if in.Type == event.SessionClosedEventType {
					break
				}
			}
			control = append(control, reconciliationInput(t, s, "reconciliation:1", observation(tc.cfg.AccountID, 0, tc.cash)))
			var baseline []byte
			for _, mode := range []string{"control", "old", "new"} {
				inputs := slices.Clone(control)
				if mode != "control" {
					inputs = slices.Insert(inputs, 1, dividend)
				}
				for i := range inputs {
					inputs[i].StrategyVersion = version
					inputs[i].Sequence = uint64(i + 1)
				}
				old := mode == "old"
				reason := dormantDividend
				if old {
					reason = "unread.dividend"
				}
				var buf dividendLog
				engine, rec := durable(old, &buf)
				for _, in := range inputs {
					if in.Type == event.DividendEventType {
						mustRefuseWithNoOutput(t, engine, in, reason)
						continue
					}
					out, err := engine.Apply(t.Context(), in)
					if err != nil {
						t.Fatalf("%s %s: %v", mode, in.ID, err)
					}
					if in.Type == event.ReconciliationEventType && (len(out) == 0 || out[0].Type != event.ReconciliationResultEventType) {
						t.Fatal("missing reconciliation decision")
					}
				}
				recovered, err := journal.RecoverLog(bytes.NewReader(buf.Bytes()))
				if err != nil {
					t.Fatal(err)
				}
				candidateOld := mode == "new"
				if mode != "control" {
					committed, ok := rec.Committed(dividend.ID)
					if !ok || len(committed.Decisions) != 0 || !strings.Contains(committed.Refusal, reason) || committed.Input.Type != dividend.Type {
						t.Fatalf("dividend group %+v", committed)
					}
					if old {
						baseline = bytes.Clone(buf.Bytes())
					} else if !bytes.Equal(baseline, buf.Bytes()) {
						t.Fatal("durable log changed")
					}
					var resumed dividendLog
					next, again := durable(candidateOld, &resumed)
					if err := journal.Resume(t.Context(), next, again, recovered); err != nil || !bytes.Equal(resumed.Bytes(), buf.Bytes()) {
						t.Fatalf("%s resume: %v", mode, err)
					}
					batch, err := replay.New(fresh(old))
					if err != nil {
						t.Fatal(err)
					}
					out, err := batch.Run(t.Context(), inputs)
					if len(out) != 0 || err == nil || !strings.Contains(err.Error(), dividend.ID+" at sequence 2") || !strings.Contains(err.Error(), reason) {
						t.Fatalf("%s batch: %d decisions, %v", mode, len(out), err)
					}
				}
				run, err := shadow.Replay(t.Context(), recovered, fresh(candidateOld), version)
				if err != nil || len(run.Sessions) != 1 || run.Inputs != len(inputs) || run.Decisions == 0 || len(run.Differences) != 0 || run.Stopped != "" {
					t.Fatalf("%s shadow: %+v, %v", mode, run, err)
				}
				reports := []shadow.LogReport{{Name: "fixture", Strategy: tc.cfg.StrategyID, Account: tc.cfg.AccountID, Mode: tc.cfg.Mode, RecordedStrategy: tc.cfg.StrategyID, RecordedRules: tc.rules, RecordedVersion: version, CandidateVersion: version, Run: run}}
				shadow.ClassifyRules(reports)
				var report bytes.Buffer
				pass, err := shadow.WriteReport(&report, "fixture", reports)
				if err != nil || pass != (mode == "control") {
					t.Fatalf("%s: %s %v", mode, report.String(), err)
				}
				if mode == "control" {
					if run.Refusals != 0 {
						t.Fatal(run)
					}
					continue
				}
				want := dormantDividend
				if candidateOld {
					want = "unread.dividend"
				}
				if run.Refusals != 1 || len(run.UnmatchedRefusedInputs) != 1 || run.UnmatchedRefusedInputs[0].Input != dividend.ID || !strings.Contains(run.UnmatchedRefusedInputs[0].Detail, want) || !strings.Contains(report.String(), "without sufficient evidence, so this log fails") {
					t.Fatalf("%s: %+v %s", mode, run, report.String())
				}
			}
		})
	}
}
