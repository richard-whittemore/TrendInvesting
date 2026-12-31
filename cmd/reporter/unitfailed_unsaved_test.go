package main

import (
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A unit-failure page or reminder sent after the unit-failure record could
// not be saved says so on every channel, Pushover's title included, and keeps
// its instruction (ADR 0019, "Alerting": a page is never withheld, and a state
// that cannot be saved is said; alerts-and-dashboard.md, "Pushover details").

const unsavedUnit = "ti-engine@boost.service"

// unsavedBench is a unit record on a path whose folder is missing, so a save
// fails for real, and the channels the pages go through.
type unsavedBench struct {
	u       *unitState
	r       *relay
	senders []sender
}

func newUnsavedBench(t *testing.T, failSave bool) *unsavedBench {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	if failSave {
		path = filepath.Join(dir, "missing", "unit-failures.json")
	}
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	b := &unsavedBench{
		u: &unitState{path: path, seen: map[string]bool{}, sent: map[string]time.Time{}, repeats: map[string]int{}, baselines: map[string]time.Time{}},
		r: r,
		senders: []sender{
			&ntfySender{server: "https://" + ntfyHost, topic: "t", client: client},
			&pushoverSender{url: "https://api.pushover.net/1/messages.json", token: "t", user: "u", client: client},
		},
	}
	if failSave {
		if err := b.u.record(); err == nil || !b.u.unsaved {
			t.Fatalf("the save did not fail: %v", err)
		}
	}
	return b
}

func (b *unsavedBench) page(t *testing.T) {
	t.Helper()
	journalctl := newStandInSystemd(t).journalctl()
	if err := pageRun(b.u, unsavedUnit, firstRun, "", journalctl, nil, b.senders, t0, time.Hour, nil); err != nil && !b.u.unsaved {
		t.Fatal(err)
	}
}

func (b *unsavedBench) remind(t *testing.T, at time.Time) {
	t.Helper()
	if err := remindRun(b.u, unsavedUnit, firstRun, "", b.senders, at, nil); err != nil && !b.u.unsaved {
		t.Fatal(err)
	}
}

// takeFirstPage marks every channel as having taken the first page at t0.
func (b *unsavedBench) takeFirstPage() {
	key := report.UnitFailedKey(unsavedUnit, firstRun)
	for _, s := range b.senders {
		b.u.seen[channelKey(s.name(), key)], b.u.sent[channelKey(s.name(), key)] = true, t0
	}
}

func (b *unsavedBench) ntfy() string { return strings.Join(b.r.to(ntfyHost), "\n") }

func (b *unsavedBench) pushover(t *testing.T) url.Values {
	t.Helper()
	forms := pushoverForms(t, b.r)
	if len(forms) != 1 {
		t.Fatalf("Pushover took %d messages, want 1", len(forms))
	}
	return forms[0]
}

const unsavedNote = "could not be saved"

func TestAFirstUnitPageAfterAFailedSaveSaysSoOnPushover(t *testing.T) {
	plain := newUnsavedBench(t, false)
	plain.page(t)
	want := plain.pushover(t)
	wantDo := strings.Split(want.Get("message"), "\n\n")[1]

	b := newUnsavedBench(t, true)
	b.page(t)
	form := b.pushover(t)
	title, message := form.Get("title"), form.Get("message")
	if !strings.HasPrefix(title, report.StateNotSavedTitle) || strings.Count(title, report.StateNotSavedTitle) != 1 {
		t.Errorf("Pushover title = %q, want the not-saved prefix once", title)
	}
	if !strings.HasPrefix(message, report.StateNotSavedTitle) {
		t.Errorf("Pushover message = %q, want it to start with the not-saved prefix", message)
	}
	parts := strings.Split(message, "\n\n")
	if len(parts) < 2 || parts[1] != wantDo {
		t.Errorf("Pushover instruction = %q, want the unit-failure instruction %q", parts, wantDo)
	}
	if got := b.ntfy(); !strings.Contains(got, unsavedNote) || strings.Count(got, report.StateNotSavedTitle) != 1 {
		t.Errorf("ntfy page does not say the record was not saved once:\n%s", got)
	}
}

func TestAUnitReminderAfterAFailedSaveSaysSoOnEveryChannel(t *testing.T) {
	plain := newUnsavedBench(t, false)
	plain.takeFirstPage()
	plain.remind(t, t0.Add(2*time.Hour))
	wantDo := strings.Split(plain.pushover(t).Get("message"), "\n\n")[1]

	b := newUnsavedBench(t, true)
	b.takeFirstPage()
	b.remind(t, t0.Add(2*time.Hour))
	form := b.pushover(t)
	if title := form.Get("title"); !strings.HasPrefix(title, report.StateNotSavedTitle) || strings.Count(title, report.StateNotSavedTitle) != 1 {
		t.Errorf("Pushover reminder title = %q, want the not-saved prefix once", title)
	}
	parts := strings.Split(form.Get("message"), "\n\n")
	if len(parts) < 2 || parts[1] != wantDo {
		t.Errorf("Pushover reminder instruction = %q, want %q", parts, wantDo)
	}
	if got := b.ntfy(); !strings.Contains(got, unsavedNote) || strings.Count(got, report.StateNotSavedTitle) != 1 {
		t.Errorf("ntfy reminder does not say the record was not saved once:\n%s", got)
	}
}

func TestUnitPagesAndRemindersCarryNoWarningWhenTheSaveWorked(t *testing.T) {
	b := newUnsavedBench(t, false)
	b.page(t)
	b.remind(t, t0.Add(2*time.Hour))
	for _, form := range pushoverForms(t, b.r) {
		if strings.Contains(form.Get("title"), report.StateNotSavedTitle) || strings.Contains(form.Get("message"), report.StateNotSavedTitle) {
			t.Errorf("a Pushover page carries the warning with no failed save: %q", form.Get("message"))
		}
	}
	if got := b.ntfy(); strings.Contains(got, unsavedNote) || strings.Contains(got, report.StateNotSavedTitle) {
		t.Errorf("an ntfy page carries the warning with no failed save:\n%s", got)
	}
}

// A save that fails inside the firing, on the page's own record, marks the
// reminder the same firing sends after it.
func TestAReminderAfterThePagesOwnFailedSaveSaysSo(t *testing.T) {
	b := newUnsavedBench(t, false)
	b.u.path = filepath.Join(filepath.Dir(b.u.path), "missing", "unit-failures.json")
	if b.u.unsaved {
		t.Fatal("the record was marked unsaved before any save")
	}
	b.page(t)
	if !b.u.unsaved {
		t.Fatal("the page's own failed save did not mark the record unsaved")
	}
	b.r.mu.Lock()
	b.r.sent = map[string][]string{}
	b.r.mu.Unlock()
	b.remind(t, t0.Add(2*time.Hour))
	form := b.pushover(t)
	if title := form.Get("title"); !strings.HasPrefix(title, report.StateNotSavedTitle) {
		t.Errorf("Pushover reminder title = %q, want the not-saved prefix", title)
	}
	if got := b.ntfy(); !strings.Contains(got, unsavedNote) {
		t.Errorf("ntfy reminder does not say the record was not saved:\n%s", got)
	}
}
