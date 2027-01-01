package main

import (
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The firing reads the failure just before the scheduled interruption ends.
// While it waits for the lock, the window closes and the hook can page first
// (alerts-and-dashboard.md, "Paging invariant" and "Maintenance windows").
func TestUnitStepAfterQuietWindowEndsDuringLockWait(t *testing.T) {
	end := lockSaturday.Add(-11 * time.Hour) // 01:00 ET
	at := end.Add(-time.Second)
	key := report.UnitFailedKey(lockUnit, firstRun)
	for _, tc := range []string{"first page", "hook emergency", "later run reminder"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "unit-failures.json")
			systemd := newStandInSystemd(t)
			settings := quietWindowAt(t, dir)
			settings["TI_ESCALATE_AFTER"] = "0"
			settings["MONITOR_UNIT"], settings["MONITOR_INVOCATION_ID"] = lockUnit, firstRun
			getenv := withSettings(settings, withPushover)
			policy, err := loadPagingPolicy(getenv)
			if err != nil {
				t.Fatal(err)
			}
			phone := &incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}}
			ntfy := &policyRecorder{channel: "ntfy"}
			run := firstRun
			if tc == "later run reminder" {
				run = secondRun
				took := end.Add(-2 * unitReminderInterval) // Before the interruption.
				ck := channelKey("pushover", key)
				if err := saveState(path, map[string]bool{ck: true}, map[string]time.Time{ck: took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
					t.Fatal(err)
				}
			}
			release := heldLock(t, path)
			fakeUnitLockClock(t, at, func(now time.Time) {
				if now.Before(end) {
					return
				}
				release()
				if tc == "hook emergency" {
					transport := &pagingReceiptTransport{}
					if err := notifyAt(t, transport, dir, systemd, getenv, now, lockUnit, "-channel", "pushover", "-maintenance", filepath.Join(dir, "maintenance.json")); err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(transport.paths, []string{"/1/messages.json"}) {
						t.Fatalf("hook requests = %v, want one emergency", transport.paths)
					}
				}
			})
			samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: run}}
			soft, hard := unitStep(path, []string{lockUnit}, nil, samples, at.Add(-time.Second), systemd.journalctl(), nil,
				[]sender{ntfy, phone}, nil, at, unitLockNow, false, time.Hour, nil, nil, nil, policy)
			if soft != nil || hard != nil {
				t.Fatalf("unit step: soft %v, hard %v", soft, hard)
			}
			seen, sent, _, _, err := loadUnitRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := sent[channelKey("ntfy", key)]; !got.Equal(at) {
				t.Errorf("page ordering stamp = %v, want pre-lock reading %v", got, at)
			}
			if tc == "hook emergency" {
				if len(phone.cancelled) != 0 || len(phone.alerts) != 0 {
					t.Errorf("firing cancelled %v and sent %d pages, want the hook emergency left ringing", phone.cancelled, len(phone.alerts))
				}
				receipt := channelKey(receiptChannel("pushover", "synthetic", end)+":"+string(report.Operational), key)
				if !seen[receipt] || seen["cancel:"+receipt] {
					t.Error("hook receipt missing or queued for cancellation")
				}
				return
			}
			if tc == "later run reminder" {
				if got := sent[failedRunKey(run, key)]; !got.Equal(at) {
					t.Errorf("later run stamp = %v, want %v", got, at)
				}
			} else if got := sent[channelKey("observed", key)]; !got.Equal(at) {
				t.Errorf("observation = %v, want %v", got, at)
			}
			if len(phone.alerts) != 1 {
				t.Fatalf("Pushover sends after interruption = %d, want 1", len(phone.alerts))
			}
			receipt := channelKey(receiptChannel("pushover", "synthetic-1", end)+":"+string(report.Operational), key)
			if !seen[receipt] || !sent[remindedKey("pushover", key)].Equal(end) {
				t.Errorf("receipt and reminder baseline must use delivery time %v", end)
			}
		})
	}
}

// A recovery cancels only receipts still live when the firing can act on
// them (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging invariant").
func TestUnitStepRecoverySkipsReceiptThatExpiredDuringLockWait(t *testing.T) {
	at := lockSaturday
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	key := report.UnitFailedKey(lockUnit, firstRun)
	ck := channelKey("pushover", key)
	took := at.Add(-pushoverExpire - receiptMargin)
	receipt := channelKey(receiptChannel("pushover", "synthetic", took)+":"+string(report.Operational), key)
	if err := saveState(path, map[string]bool{ck: true, receipt: true}, map[string]time.Time{ck: took}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	release := heldLock(t, path)
	fakeUnitLockClock(t, at, func(time.Time) { release() })
	transport := &pagingReceiptTransport{}
	phone := &pushoverSender{url: "https://synthetic.test/1/messages.json", client: &http.Client{Transport: transport}}
	healthy := map[string]unitSample{lockUnit: {state: "active"}}
	soft, hard := unitStep(path, []string{lockUnit}, nil, healthy, at, "", nil,
		[]sender{phone}, nil, at, unitLockNow, false, time.Hour, nil, nil, nil, nil)
	if soft != nil || hard != nil {
		t.Fatalf("unit step: soft %v, hard %v", soft, hard)
	}
	if len(transport.paths) != 0 {
		t.Errorf("recovery sent %v for an expired receipt", transport.paths)
	}
	seen, _, _, _, err := loadUnitRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if seen[ck] || seen[receipt] || seen["cancel:"+receipt] {
		t.Error("recovery left an open page or pending cancellation")
	}
}
