package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// recordedApprovalLog writes, at path, the durable log a run of opts
// leaves when it records its configuration and then the approval, changed
// by alter before it is applied, as the engine records it: through the
// durable recorder, which commits a refused input without an acceptance
// decision (ADR 0027, section 6). It returns the log's recovery.
func recordedApprovalLog(t *testing.T, path string, opts options, approval event.OperatorRunApprovedPayload, alter func(*event.Envelope)) journal.Recovery {
	t.Helper()
	return recordedLog(t, path, opts, func(comp composition, asOf time.Time) event.Envelope {
		envelope, err := approvalEnvelope(approval, comp, asOf)
		if err != nil {
			t.Fatal(err)
		}
		alter(&envelope)
		return envelope
	})
}

// recordedLog writes, at path, the durable log a run of opts leaves when it
// records its configuration and then the inputs the given functions return,
// in order, through the durable recorder, a refusal included (ADR 0027,
// section 6). It returns the log's recovery.
func recordedLog(t *testing.T, path string, opts options, inputs ...func(composition, time.Time) event.Envelope) journal.Recovery {
	t.Helper()
	asOf, err := time.Parse(time.RFC3339, opts.asOf)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := compose(opts.configPath, opts.build, asOf.UTC())
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	log, err := journal.CreateLog(file, logHeader(comp))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := replay.New(journal.NewDurableRecorder(comp.handler, log, durableRecordLimit))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wire.Apply(context.Background(), comp.configEnvelope); err != nil {
		t.Fatal(err)
	}
	for _, input := range inputs {
		_, _ = wire.Apply(context.Background(), input(comp, asOf.UTC()))
	}
	return recoverFile(t, path)
}

// TestACrashResumeRefusesALogWhoseRecordedApprovalWasRefused: a Boost
// approval input alone cannot show whether the handler accepted it. Resume
// checks it before creating the log or opening the socket, including the
// source and strategy version the handler ignores (docs/manual/restart.md,
// "Resuming after a crash").
func TestACrashResumeRefusesALogWhoseRecordedApprovalWasRefused(t *testing.T) {
	approval := event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + event.HashPayload([]byte("synthetic run-0")),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)},
	}
	otherAccount := approval
	otherAccount.AccountID = "another-account"
	keep := func(*event.Envelope) {}
	for _, c := range []struct {
		name, want string
		approval   event.OperatorRunApprovedPayload
		alter      func(*event.Envelope)
	}{
		{"an approval of another configuration", "another configuration", approval, func(e *event.Envelope) {
			e.ConfigurationHash = event.HashPayload([]byte("another configuration"))
		}},
		{"an approval for another account", "another-account", otherAccount, keep},
		{"an approval at a version this build does not read", "schema version", approval, func(e *event.Envelope) {
			e.SchemaVersion = 99
		}},
		{"an approval an adapter supplied", "only the engine records an approval, so this resume would restore state in force from an approval the engine did not record", approval, func(e *event.Envelope) {
			e.Source = "adapter"
		}},
		{"an approval of another build's strategy version", "in the log's own header and this build. The log is inconsistent", approval, func(e *event.Envelope) {
			e.StrategyVersion = "another-build"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			crashed := boostOptions(t, dir)
			crashed.logPath = filepath.Join(dir, "run-1.log")
			recovery := recordedApprovalLog(t, crashed.logPath, crashed, c.approval, c.alter)
			if len(recovery.Entries) < 2 || recovery.Entries[1].Envelope.Type != event.OperatorRunApprovedEventType {
				t.Fatalf("the crafted log holds %d records, want the configuration then the approval", len(recovery.Entries))
			}
			resumed := boostOptions(t, dir)
			resumed.logPath, resumed.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
			resumed.resumePath = crashed.logPath
			refuse(t, c.name, resumed, c.want)
			if _, err := os.Stat(resumed.socketPath); !os.IsNotExist(err) {
				t.Errorf("%s: the refused resume opened its socket", c.name)
			}
		})
	}
}

// TestACrashResumeRefusesABoostApprovalInAnIRALog: a recorded approval is
// evidence. A strategy mismatch requires investigation, not a replacement
// approval file (docs/manual/restart.md, "Resuming after a crash").
func TestACrashResumeRefusesABoostApprovalInAnIRALog(t *testing.T) {
	dir := t.TempDir()
	crashed := momentumOptions(t, dir)
	cfg := boostConfiguration(t, crashed.configPath)
	recordedApprovalLog(t, crashed.logPath, crashed, event.OperatorRunApprovedPayload{
		AccountID: cfg.AccountID, PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + event.HashPayload([]byte("synthetic run-0")),
		ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.January, 2, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)},
	}, func(*event.Envelope) {})
	resumed := momentumOptions(t, dir)
	resumed.resumePath = crashed.logPath
	resumed.logPath = filepath.Join(dir, "run-2.log")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := run(ctx, resumed, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "Boost-shaped") || !strings.Contains(err.Error(), "momentum") ||
		!strings.Contains(err.Error(), `docs/manual/restart.md, "Resuming after a crash"`) || strings.Contains(err.Error(), "operator approve") {
		t.Fatalf("want a strategy mismatch directing the owner to investigate the recorded log, got %v", err)
	}
}

// TestACrashResumeRefusesASecondApprovalByStrategy: a log holding two run
// approvals is refused before the log or socket is created. Boost's message
// names its set-aside procedure. An IRA's never tells the owner to set the
// log aside, since the log may hold an accepted approval and the rebalance
// it carried in (ADR 0027, note of 2026-10-28; docs/manual/restart.md,
// "Resuming after a crash").
func TestACrashResumeRefusesASecondApprovalByStrategy(t *testing.T) {
	approvedAt := time.Date(2025, time.January, 2, 13, 0, 0, 0, time.UTC)
	twice := func(t *testing.T, crashed options, approval event.OperatorRunApprovedPayload) {
		t.Helper()
		record := func(id string, sequence uint64) func(composition, time.Time) event.Envelope {
			return func(comp composition, asOf time.Time) event.Envelope {
				envelope, err := approvalEnvelope(approval, comp, asOf)
				if err != nil {
					t.Fatal(err)
				}
				envelope.ID, envelope.Sequence = envelope.ID+id, sequence
				return envelope
			}
		}
		recovery := recordedLog(t, crashed.logPath, crashed, record("", approvalSequence), record(":again", approvalSequence+1))
		approvals := 0
		for _, entry := range recovery.Entries {
			if entry.Kind == journal.KindInput && entry.Envelope.Type == event.OperatorRunApprovedEventType {
				approvals++
			}
		}
		if approvals != 2 {
			t.Fatalf("the crafted log holds %d approval inputs, want two", approvals)
		}
	}
	t.Run("an IRA", func(t *testing.T) {
		dir := t.TempDir()
		crashed := momentumOptions(t, dir)
		twice(t, crashed, event.OperatorRunApprovedPayload{
			AccountID: fixtureAccount, ApprovedBy: "owner", ApprovedAt: approvedAt,
			Momentum:     &event.MomentumStateInForce{},
			StartingBook: &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 10000, Currency: "USD"},
		})
		resumed := momentumOptions(t, dir)
		resumed.resumePath, resumed.logPath = crashed.logPath, filepath.Join(dir, "run-2.log")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := run(ctx, resumed, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "holds a second run approval") ||
			!strings.Contains(err.Error(), "keep the engine stopped and the log unchanged") ||
			!strings.Contains(err.Error(), `docs/manual/restart.md, "Resuming after a crash"`) ||
			strings.Contains(err.Error(), "set the log aside") || strings.Contains(err.Error(), "Investigating a Boost approval") {
			t.Fatalf("want an IRA's second approval refused with the log kept for investigation, never set aside, got %v", err)
		}
		if _, statErr := os.Stat(resumed.logPath); !os.IsNotExist(statErr) {
			t.Error("the refused resume created its log")
		}
		if _, statErr := os.Stat(resumed.socketPath); !os.IsNotExist(statErr) {
			t.Error("the refused resume opened its socket")
		}
	})
	t.Run("Boost", func(t *testing.T) {
		dir := t.TempDir()
		crashed := boostOptions(t, dir)
		crashed.logPath = filepath.Join(dir, "run-1.log")
		twice(t, crashed, event.OperatorRunApprovedPayload{
			AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + event.HashPayload([]byte("synthetic run-0")),
			ApprovedBy: "owner", ApprovedAt: approvedAt, Boost: event.BoostStateInForce{Latched: new(false)},
		})
		resumed := boostOptions(t, dir)
		resumed.logPath, resumed.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
		resumed.resumePath = crashed.logPath
		refuse(t, "a Boost log with two approvals", resumed, `set the log aside as docs/manual/restart.md, "Investigating a Boost approval", says`)
		if _, err := os.Stat(resumed.socketPath); !os.IsNotExist(err) {
			t.Error("the refused resume opened its socket")
		}
	})
}

// TestACrashResumeOfAnApprovedLogStillStarts: the first decision after
// resume starts from the latch restored by replaying the recorded approval
// (ADR 0026, point 5; ADR 0027).
func TestACrashResumeOfAnApprovedLogStillStarts(t *testing.T) {
	dir := t.TempDir()
	crashed := boostOptions(t, dir)
	crashed.logPath = filepath.Join(dir, "run-1.log")
	recordedApprovalLog(t, crashed.logPath, crashed, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + event.HashPayload([]byte("synthetic run-0")),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(true)},
	}, func(*event.Envelope) {})
	resumed := boostOptions(t, dir)
	resumed.logPath, resumed.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
	resumed.resumePath = crashed.logPath
	run := resumeEngine(t, resumed)
	feed := newBoostFeed(t, resumed.socketPath, boostConfiguration(t, resumed.configPath), resumed.build, approvalSequence+1)
	feed.sessions(0, 1)
	_ = feed.client.Close()
	if err := run.stop(); err != nil {
		t.Fatalf("resume: %v\n%s", err, run.out.String())
	}
	approvals := 0
	decided := false
	for _, entry := range recoverFile(t, resumed.logPath).Entries {
		if entry.Kind == journal.KindInput && entry.Envelope.Type == event.OperatorRunApprovedEventType {
			approvals++
		}
		if entry.Kind == journal.KindDecision && entry.Envelope.Type == event.TargetsDecidedEventType {
			var p event.TargetsDecidedPayload
			if err := json.Unmarshal(entry.Envelope.Payload, &p); err != nil {
				t.Fatal(err)
			}
			decided = true
			if !p.Boost.LatchedBefore {
				t.Errorf("%s: LatchedBefore = false, want the approved latch restored", entry.Envelope.ID)
			}
		}
	}
	if !decided {
		t.Error("the resumed run made no target decision")
	}
	if approvals != 1 {
		t.Fatalf("the resumed log holds %d approval inputs, want exactly the crashed run's one", approvals)
	}
}

// TestACrashResumeRefusesAnAccountLogThatRecordsNoApproval: a paper or live
// run decides only once its approval is recorded, its second record (ADR
// 0027, amended 2026-10-18), so a log holding inputs past its configuration
// and no approval is not a run this build started, and its resume would
// decide with nothing approved. The resume refuses before it creates its
// log or opens its socket (fail closed, AGENTS.md); a dry run's first run
// needs no approval (docs/manual/restart.md, "Resuming after a crash").
func TestACrashResumeRefusesAnAccountLogThatRecordsNoApproval(t *testing.T) {
	dir := t.TempDir()
	crashed := boostOptions(t, dir)
	crashed.mode, crashed.configPath = modePaper, writeBoostConfiguration(t, dir, modePaper, "DU1234567")
	crashed.logPath = filepath.Join(dir, "run-1.log")
	recovery := recordedLog(t, crashed.logPath, crashed, func(comp composition, _ time.Time) event.Envelope {
		again := comp.configEnvelope
		again.ID, again.Sequence = again.ID+":again", 2
		return again
	})
	if len(recovery.Entries) < 2 || recovery.Entries[1].Envelope.Type == event.OperatorRunApprovedEventType {
		t.Fatalf("the crafted log holds %d records, want the configuration then a non-approval input", len(recovery.Entries))
	}
	resumed := crashed
	resumed.logPath, resumed.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
	resumed.resumePath = crashed.logPath
	refuse(t, "an account log with no approval", resumed, "records no approval")
	if _, err := os.Stat(resumed.socketPath); !os.IsNotExist(err) {
		t.Error("the refused resume opened its socket")
	}
}

// A resume cut short before recording its approval must check the run
// before that start, even when the resumed configuration matches (ADR 0027,
// docs/manual/restart.md, "A previous run of another account"), including
// that its configuration hashes to the hash it records (ADR 0016).
func TestCutShortResumeChecksPreviousRunIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, account, want string
		foreignHash         bool
	}{
		{"joint", "joint", "", false},
		{"other", "other", `names account "other"`, false},
		{"another account's configuration hash", "joint", "not the configuration hash", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			comp := previousBoost(t, modeDryRun, tc.account, 0)
			if tc.foreignHash {
				other := previousBoost(t, modeDryRun, "other", 0)
				comp.configurationHash, comp.configEnvelope.ConfigurationHash = other.configurationHash, other.configurationHash
			}
			previous := craftedLog(t, filepath.Join(dir, "previous.log"), comp)
			resumed := boostOptions(t, dir)
			resumed.asOf = laterAsOf
			resumed.resumePath = filepath.Join(dir, "cut.log")
			recordedLog(t, resumed.resumePath, resumed)
			later := time.Now().Add(time.Hour)
			if err := os.Chtimes(resumed.resumePath, later, later); err != nil {
				t.Fatal(err)
			}
			resumed.approvalPath = writeApproval(t, dir, "previous.log", previous.FinalRecordHash, false)
			checkPreviousRunApproval(t, resumed, "previous.log", tc.want)
		})
	}
}
