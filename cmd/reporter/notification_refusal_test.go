package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// An account in a shape the masker does not recognise must still stay off
// the phone when the reporter refuses the journal (ADR 0028).
func TestJournalRefusedPhoneCopyQuotesNoAccount(t *testing.T) {
	const configured = "SYNTH-J7"
	refused := errors.New(`configuration account "` + configured + `" does not match paper mode`)
	at := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	a := report.JournalRefusedAlert("boost", refused, "the calendar cannot answer", at)
	phone := notificationSettings{instance: "boost", state: filepath.Join(t.TempDir(), "state")}.notification(a)
	for _, msg := range []string{phone.Title, phone.Body, phone.PublicBody, phone.Key, phone.AccountID, pushoverMessage(phone)} {
		if strings.Contains(msg, configured) || strings.Contains(msg, "does not match") {
			t.Errorf("refusal reason reached the phone: %s", msg)
		}
	}
	if !strings.Contains(phone.Body, "on the server only") || !strings.Contains(phone.Body, "NOT checked") {
		t.Errorf("phone copy lost the refusal guidance: %s", phone.Body)
	}
}

// A gateway-session notice names the host, never an account, even when the
// journal gave no account (manual "When another login takes the Gateway's
// session").
func TestGatewaySessionIsAHostAlert(t *testing.T) {
	a := report.Alert{Key: "gateway-session:ti:2026-12-18T16:00:00Z", Kind: kindGatewaySession, Severity: report.Urgent, AccountID: "ti",
		Title: "ti: IB Gateway session used by another login", Body: "Another login used this Gateway's username (ti-gateway.service)."}
	phone := notificationSettings{instance: "boost", state: filepath.Join(t.TempDir(), "state")}.notification(a)
	if !strings.Contains(phone.Body, "ti-gateway.service") || strings.Contains(phone.Body, "boost-gateway") {
		t.Errorf("hostname treated as the account: %s", phone.Body)
	}
}
