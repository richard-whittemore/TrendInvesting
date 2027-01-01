package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// The service journal shows a masked ID. The durable log keeps the exact input
// for recovery (docs/manual/operator.md, "Checking the switch", ADR 0027).
func TestOperatorOutputMasksAccounts(t *testing.T) {
	const account, other = "DU0000001", "DU0000002"
	for _, tc := range []struct {
		name, id, mask string
		at             time.Time
		recorded       bool
		refusal        string
	}{
		{"accepted", account, "<account …01>", boostSession(0), true, ""},
		{"embedded", "runDU0000002test", "run<account …02>test", boostSession(0), true, `kill switch for account "run<account …02>test"; this gate is "<account …01>"`},
		{"refused", account, "<account …01>", time.Now().UTC().Add(time.Hour).Truncate(time.Second), false, "later than now"},
		{"mismatched", other, "<account …02>", boostSession(0), true, `kill switch for account "<account …02>"; this gate is "<account …01>"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			opts := inboxOptions(t, dir)
			opts.configPath = writeBoostConfiguration(t, dir, opts.mode, account)
			comp, err := compose(opts.configPath, opts.build, boostSession(0))
			if err != nil {
				t.Fatal(err)
			}
			var stdout strings.Builder
			inbox, err := openOperatorInbox(opts, comp, &stdout)
			if err != nil {
				t.Fatal(err)
			}
			recorder, engine := divergenceRecorder(t, opts, comp)
			inbox.recorder = recorder
			if _, err := engine.Apply(t.Context(), comp.configEnvelope); err != nil {
				t.Fatal(err)
			}
			r := writeKillSwitch(t, opts.operatorDir, tc.id, tc.at, true)
			if _, err := inbox.deliver(t.Context(), engine, event.Envelope{Sequence: 2}); err != nil {
				t.Fatal(err)
			}

			got := stdout.String()
			if strings.Contains(got, account) || strings.Contains(got, other) {
				t.Errorf("account in service output:\n%s", got)
			}
			id := "operator.kill-switch:" + tc.mask + ":" + tc.at.Format(time.RFC3339)
			refused := strings.Contains(got, "engine: refused operator record "+r.FileName()+":")
			if refused != (tc.refusal != "") || !strings.Contains(got, tc.refusal) || !strings.Contains(got, id) {
				t.Errorf("want %s and refusal %q:\n%s", id, tc.refusal, got)
			}
			inputs := operatorInputs(recoverFile(t, opts.logPath).Entries)
			if !tc.recorded {
				if len(inputs) != 0 || strings.Contains(got, "recorded operator input") {
					t.Error("the engine recorded a future instruction")
				}
				return
			}
			if !strings.Contains(got, "engine: recorded operator input "+id+" at sequence 2") {
				t.Errorf("missing masked recording at sequence 2:\n%s", got)
			}
			if len(inputs) != 1 || inputs[0].ID != "operator.kill-switch:"+tc.id+":"+tc.at.Format(time.RFC3339) || !bytes.Equal(inputs[0].Payload, r.Payload) {
				t.Errorf("the durable log did not preserve the full operator input: %+v", inputs)
			}
		})
	}
}

func TestApprovalErrorMasksAccounts(t *testing.T) {
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	binary := buildEngine(t, dir, "-X "+stampSymbol+"=test-build")
	ctx, cancel := context.WithTimeout(t.Context(), testWaitBound(t))
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-mode", opts.mode, "-socket", opts.socketPath,
		"-config", writeBoostConfiguration(t, dir, opts.mode, "DU0000001"),
		"-approval", writeFirstRunApproval(t, "DU0000002"), "-as-of", opts.asOf, "-out", opts.outPath, "-log", opts.logPath)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err == nil || !strings.Contains(stderr.String(), `is for account "<account …02>"; this configuration decides "<account …01>"`) {
		t.Errorf("want a masked approval refusal, got %v, %s", err, &stderr)
	}
	for _, id := range []string{"DU0000001", "DU0000002"} {
		if strings.Contains(stdout.String(), id) || strings.Contains(stderr.String(), id) {
			t.Errorf("account leaked on stdout or stderr: %s %s", &stdout, &stderr)
		}
	}
}

func TestServiceDiagnosticsKeepTheInstanceAndMaskAccounts(t *testing.T) {
	var out strings.Builder
	recovery := journal.Recovery{Entries: []journal.Entry{{Kind: journal.KindInput}}}
	if err := reportResume(&out, "boost/DU0000001.log", recovery, false); err != nil {
		t.Fatal(err)
	}
	ledger := flexLedger{out: &out}
	var said string
	ledger.say(&said, "engine: read trad-ira/DU0000002.json")
	if err := parseAndRun(t.Context(), []string{"-DU0000001"}, &out); err == nil {
		t.Fatal("unexpected flag accepted")
	}
	for _, want := range []string{"boost/<account …01>.log", "trad-ira/<account …02>.json", "-<account …01>"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(out.String(), "DU000000") {
		t.Error("an engine diagnostic exposed an account")
	}
}

func TestServiceMasksEmbeddedAccounts(t *testing.T) {
	var out strings.Builder
	recovery := journal.Recovery{Entries: []journal.Entry{{Kind: journal.KindInput}}}
	if err := reportResume(&out, "boost/runDU0000001.log", recovery, false); err != nil {
		t.Fatal(err)
	}
	wrapped := fmt.Errorf("engine: read ledger: %w", errors.New("bad entryU0000002suffix"))
	if err := servicePrintf(&out, "%v\n", wrapped); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"boost/run<account …01>.log", "engine: read ledger: bad entry<account …02>suffix"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %q", want, out.String())
		}
	}
}

func TestFlagUsagePreservesWriteFailureAndHelp(t *testing.T) {
	out := shadowWriteFunc(func([]byte) (int, error) { return 0, io.ErrClosedPipe })
	err := parseAndRun(t.Context(), []string{"-h"}, out)
	if !errors.Is(err, flag.ErrHelp) || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("engine -h returned %v, want both flag.ErrHelp and the write failure", err)
	}
}
