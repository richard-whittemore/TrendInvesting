package main

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestPhoneOrderReferences covers both an ordinary order and one whose hex
// contains an account shape (ADR 0026, "Order identity", ADR 0028).
func TestPhoneOrderReferences(t *testing.T) {
	for _, date := range []string{"2026-12-14", "2026-12-18"} {
		t.Run(date, func(t *testing.T) {
			const account = "DU0000001"
			id := orderplan.ClientOrderID("targets-decided:"+account+":"+date+"T21:00:00Z", "SPY", "buy")
			entries := paperEntries(t, false)
			for i := range entries {
				p := entries[i].Envelope.Payload
				p = bytes.ReplaceAll(p, []byte("DU1234567"), []byte(account))
				entries[i].Envelope.Payload = bytes.ReplaceAll(p, []byte("tw-a"), []byte(id))
				entries[i].Envelope.PayloadHash = event.HashPayload(entries[i].Envelope.Payload)
			}
			dir := t.TempDir()
			log, state := filepath.Join(dir, "run.log"), filepath.Join(dir, "s")
			writeEntriesLog(t, log, entries)
			now := func() time.Time { return t0.Add(time.Hour) }
			r := &relay{sent: map[string][]string{}}
			client := &http.Client{Transport: r}
			var local bytes.Buffer
			if err := run([]string{"-journal", log, "-state", state, "-account", "boost", "-channel", "stdout,ntfy,pushover"}, withPushover, now, &local, client); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(local.String(), "orderRef is "+id) {
				t.Fatalf("lost local ID: %s", local.String())
			}
			ntfy := strings.Join(r.to(ntfyHost), "\n")
			push, err := url.QueryUnescape(strings.Join(r.to("api.pushover.net"), "\n"))
			if err != nil {
				t.Fatal(err)
			}
			ref := regexp.MustCompile(`ord:[a-f0-9]{32}`).FindString(ntfy)
			for _, msg := range []string{ntfy, push} {
				if ref == "" || !strings.Contains(msg, ref) || strings.Contains(msg, id) || strings.Contains(msg, account) || strings.Contains(msg, "tw-[redacted]") || strings.Contains(msg, "orderRef is ord:") || !strings.Contains(msg, "ti-reporter order-ref") || !strings.Contains(msg, "orderRef") || !strings.Contains(msg, "IBKR") || !strings.Contains(msg, "by hand") {
					t.Errorf("unsafe order page: %s", msg)
				}
			}
			lookup := func(state, path, ref string) (string, error) {
				var out bytes.Buffer
				err := run([]string{"order-ref", "-state", state, "-journal", path, "-ref", ref}, withPushover, now, &out, client)
				return out.String(), err
			}
			if got, err := lookup(state, log, ref); err != nil || got != "orderRef: "+id+"\n" {
				t.Errorf("local lookup: %q %v", got, err)
			}
			_, _, _, alerts, err := readJournal(log, "boost", now(), time.Minute, nil)
			if err != nil {
				t.Fatal(err)
			}
			other := filepath.Join(dir, "other")
			for _, a := range alerts {
				if a.Kind != report.KindUnacknowledged {
					continue
				}
				a.PublicBody = a.Body
				for _, path := range []string{state, other} {
					phone := notificationSettings{state: path, instance: "boost"}.notification(a)
					if strings.Contains(phone.PublicBody+phone.Body+phone.Title+phone.Key, id) || (strings.Contains(phone.PublicBody, ref) != (path == state)) {
						t.Errorf("unexpected reference across restarts or instances: %+v", phone)
					}
				}
			}
			for _, args := range [][3]string{{other, log, ref}, {state, log, ref + "0"}, {state, writeJournal(t, dir), ref}, {state, state, ref}} {
				if got, err := lookup(args[0], args[1], args[2]); err == nil || got != "" {
					t.Errorf("unsafe lookup: %q, %v", got, err)
				}
			}
		})
	}
}

// TestOrderLookupFaultStillWarns keeps the duplicate-order warning even
// when the private lookup key cannot be trusted (ADR 0019, ADR 0028).
func TestOrderLookupFaultStillWarns(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(state+".orders.key", []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := orderplan.ClientOrderID("targets-decided:DU0000001:2026-12-14T21:00:00Z", "SPY", "buy")
	a := report.UnacknowledgedAlerts([]report.Order{{AccountID: "DU0000001", ClientOrderID: id, Send: true, CommittedAt: t0}}, t0.Add(time.Hour), time.Minute, nil)[0]
	phone := notificationSettings{state: state, instance: "boost", warn: io.Discard}.notification(a)
	for _, msg := range []string{phone.Body, pushoverMessage(phone)} {
		if strings.Contains(msg, id) || strings.Contains(msg, "ord:") || strings.Contains(msg, "lookup for [redacted]") || !strings.Contains(msg, "dashboard") || !strings.Contains(msg, "by hand") {
			t.Errorf("lost safe fallback: %s", msg)
		}
	}
}
