package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// recordedApprovalLog writes, at path, the durable log a Boost run of opts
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
// records its configuration and then the input second returns, through the
// durable recorder, a refusal included (ADR 0027, section 6). It returns the
// log's recovery.
func recordedLog(t *testing.T, path string, opts options, second func(composition, time.Time) event.Envelope) journal.Recovery {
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
	_, _ = wire.Apply(context.Background(), second(comp, asOf.UTC()))
	return recoverFile(t, path)
}

// TestACrashResumeRefusesALogWhoseRecordedApprovalWasRefused: a durable log
// holding this run's configuration and then an approval this run refuses,
// with nothing decided after it, is a valid chain the handler's repeated
// refusal replays exactly, so the resume itself would succeed; but the
// approval's state in force was never restored, and the run would open its
// socket and decide with nothing approved. The resume refuses before it
// creates its log or opens its socket (docs/manual/restart.md, "Resuming
// after a crash"; ADR 0027, amended 2026-10-17; fail closed, AGENTS.md).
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
		{"an approval an adapter supplied", "not the engine's", approval, func(e *event.Envelope) {
			e.Source = "adapter"
		}},
		{"an approval of another build's strategy version", "strategy version", approval, func(e *event.Envelope) {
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

// TestACrashResumeOfAnApprovedLogStillStarts: a durable log whose recorded
// approval this run accepts resumes as before, its approval restored by the
// replay (ADR 0027).
func TestACrashResumeOfAnApprovedLogStillStarts(t *testing.T) {
	dir := t.TempDir()
	crashed := boostOptions(t, dir)
	crashed.logPath = filepath.Join(dir, "run-1.log")
	recordedApprovalLog(t, crashed.logPath, crashed, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + event.HashPayload([]byte("synthetic run-0")),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)},
	}, func(*event.Envelope) {})
	resumed := boostOptions(t, dir)
	resumed.logPath, resumed.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
	resumed.resumePath = crashed.logPath
	run := resumeEngine(t, resumed)
	if err := run.stop(); err != nil {
		t.Fatalf("resume: %v\n%s", err, run.out.String())
	}
	approvals := 0
	for _, entry := range recoverFile(t, resumed.logPath).Entries {
		if entry.Kind == journal.KindInput && entry.Envelope.Type == event.OperatorRunApprovedEventType {
			approvals++
		}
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
