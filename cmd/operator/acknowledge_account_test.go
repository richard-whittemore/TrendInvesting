package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestAnAcknowledgementForAnotherAccountThanItsKeyIsRefusedAtOnce: an alert
// key the owner acknowledges ends with "@" and the IBKR account ID of the
// account it is about, and the engine journals and refuses an
// acknowledgement whose -account is not the account it decides, so the
// alert keeps repeating (docs/manual/operator.md, "Acknowledging an
// alert"). The tool refuses such a mismatch before anything is written,
// naming -account and the account the key ends with, so the slip shows at
// once rather than at the engine's next input.
func TestAnAcknowledgementForAnotherAccountThanItsKeyIsRefusedAtOnce(t *testing.T) {
	for name, c := range map[string]struct{ account, key string }{
		"an instance name":             {"trad-ira", "engine-state:halted:risk-limit-breached:||:2026-12-16T14:00:00Z@DU0000000"},
		"a strategy name":              {"joint", "reconciliation:recon-1@DU0000000"},
		"another case":                 {"du0000000", "reconciliation:recon-1@DU0000000"},
		"the part before the last @":   {"SPY", "engine-state:degraded:x:|o-1@SPY:2026-12-16T14:00:00Z@DU0000000"},
		"a key ending in @":            {"DU0000000", "reconciliation:recon-1@"},
		"the account with a space too": {"DU0000000 ", "reconciliation:recon-1@DU0000000"},
	} {
		t.Run(name, func(t *testing.T) {
			inbox := t.TempDir()
			_, err := invoke(t, "acknowledge", "-inbox", inbox, "-account", c.account, "-alert", c.key, "-by", "owner", "-at", at)
			if err == nil {
				t.Fatalf("-account %q with key %q was recorded, want a refusal", c.account, c.key)
			}
			want := c.key[strings.LastIndex(c.key, "@")+1:]
			for _, part := range []string{"-account", "after the last @", "nothing was written"} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("refusal %q does not say %q", err, part)
				}
			}
			if !strings.Contains(err.Error(), "ends with \""+want+"\"") {
				t.Errorf("refusal %q does not name the account the key ends with, %q", err, want)
			}
			if records := inboxRecords(t, inbox); len(records) != 0 {
				t.Errorf("the inbox holds %+v after a refusal, want nothing", records)
			}
		})
	}
}

// TestAnAcknowledgementMatchingItsKeysAccountIsRecorded: -account equal to
// the part after the key's last "@" is recorded, an "@" earlier in the key
// (an order and its instrument in an engine-state scope) included
// (docs/manual/operator.md, "Acknowledging an alert").
func TestAnAcknowledgementMatchingItsKeysAccountIsRecorded(t *testing.T) {
	for _, key := range []string{
		"reconciliation:recon-1@DU0000000",
		"engine-state:degraded:x:|o-1@SPY:2026-12-16T14:00:00Z@DU0000000",
		"  sell-held-back:o-2@DU0000000\n",
	} {
		inbox := t.TempDir()
		if _, err := invoke(t, "acknowledge", "-inbox", inbox, "-account", "DU0000000", "-alert", key, "-by", "owner", "-at", at); err != nil {
			t.Fatalf("key %q: %v", key, err)
		}
		records := inboxRecords(t, inbox)
		var p event.AlertAcknowledgedPayload
		if len(records) != 1 || json.Unmarshal(records[0].Payload, &p) != nil || p.AccountID != "DU0000000" || p.AlertKey != strings.TrimSpace(key) {
			t.Errorf("key %q: recorded %+v", key, records)
		}
	}
}

// TestAnAcknowledgementOfAKeyWithNoAccountIsCheckedAsBefore: a key with no
// "@" names no account (a Gateway's logged-out key names its host), so the
// tool cannot check -account against it and records it as before; an empty
// -account is still refused as the payload refuses it
// (docs/manual/operator.md, "Acknowledging an alert").
func TestAnAcknowledgementOfAKeyWithNoAccountIsCheckedAsBefore(t *testing.T) {
	inbox := t.TempDir()
	if _, err := invoke(t, "acknowledge", "-inbox", inbox, "-account", "joint", "-alert", "gateway-logged-out:ti-gateway", "-by", "owner", "-at", at); err != nil {
		t.Fatal(err)
	}
	if records := inboxRecords(t, inbox); len(records) != 1 {
		t.Errorf("the inbox holds %+v, want one acknowledgement", records)
	}
	empty := t.TempDir()
	if _, err := invoke(t, "acknowledge", "-inbox", empty, "-account", "", "-alert", "reconciliation:recon-1@DU0000000", "-by", "owner", "-at", at); err == nil || !strings.Contains(err.Error(), "account id is required") {
		t.Errorf("an empty -account: %v, want the payload's refusal", err)
	}
	if records := inboxRecords(t, empty); len(records) != 0 {
		t.Errorf("the inbox holds %+v after a refusal, want nothing", records)
	}
}

func TestOperatorReceiptMasksAccounts(t *testing.T) {
	inbox := t.TempDir()
	const key = "reconciliation:reconDF0000002test@DU0000001"
	out, err := invoke(t, "acknowledge", "-inbox", inbox, "-account", "DU0000001", "-alert", key, "-by", "owner", "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "DU0000001") || strings.Contains(out, "DF0000002") ||
		!strings.Contains(out, "recorded operator.alert.acknowledged:<account …01>:"+at+" (alert reconciliation:recon<account …02>test@<account …01>)") {
		t.Errorf("want the record ID and alert key masked: %s", out)
	}
	records := inboxRecords(t, inbox)
	var payload event.AlertAcknowledgedPayload
	if len(records) != 1 || records[0].ID != "operator.alert.acknowledged:DU0000001:"+at ||
		json.Unmarshal(records[0].Payload, &payload) != nil || payload.AlertKey != key {
		t.Errorf("want the complete inbox ID and alert key, got %+v", records)
	}
}
