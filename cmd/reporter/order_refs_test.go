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
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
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

func lookupFixture(t *testing.T, path string) []string {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	key, err := orderKey(state, true)
	if err != nil {
		t.Fatal(err)
	}
	return []string{"-state", state, "-journal", path, "-ref", orderReference(key, lookupID)}
}

const lookupID = "tw-0123456789abcdef01234567"

func TestLookupRequiresValidatedRelease(t *testing.T) {
	for _, tc := range []struct {
		name     string
		entries  []journal.Entry
		index    int
		from, to string
	}{
		{"longer ID", paperEntries(t, false), 2, "tw-a", lookupID + "-extra"},
		{"detail", haltedEntries(t), 4, "figures", lookupID},
		{"risk refusal", haltedEntries(t), 3, "tw-a", lookupID},
		{"venue report", paperEntries(t, true), 3, "tw-a", lookupID},
		{"other account", paperEntries(t, false), 2, "tw-a", lookupID},
		{"unsupported release", paperEntries(t, false), 2, "tw-a", lookupID},
		{"invalid release", paperEntries(t, false), 2, "tw-a", lookupID},
		{"unsupported configuration", paperEntries(t, false), 2, "tw-a", lookupID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &tc.entries[tc.index].Envelope
			e.Payload = bytes.ReplaceAll(e.Payload, []byte(tc.from), []byte(tc.to))
			switch tc.name {
			case "other account":
				e.Payload = bytes.ReplaceAll(e.Payload, []byte("DU1234567"), []byte("DU0000002"))
			case "unsupported release":
				e.SchemaVersion = 99
			case "invalid release":
				e.Payload = bytes.ReplaceAll(e.Payload, []byte("SPY"), nil)
			case "unsupported configuration":
				tc.entries[0].Envelope.SchemaVersion = 99
			}
			e.PayloadHash = event.HashPayload(e.Payload)
			path := filepath.Join(t.TempDir(), "run.log")
			writeEntriesLog(t, path, tc.entries)
			var out bytes.Buffer
			if err := lookupOrderRef(lookupFixture(t, path), &out); err == nil || out.Len() != 0 {
				t.Errorf("untrusted order: %q, %v", out.String(), err)
			}
		})
	}
}

func TestLookupRejectsUnsafeJournal(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	args := lookupFixture(t, fifo)
	done := make(chan error, 1)
	go func() { done <- lookupOrderRef(args, io.Discard) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Errorf("fifo: %v", err)
		}
	case <-time.After(time.Second):
		if f, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
		t.Error("lookup blocked on FIFO")
	}
	link := filepath.Join(dir, "link")
	entries := paperEntries(t, false)
	e := &entries[2].Envelope
	e.Payload = bytes.ReplaceAll(e.Payload, []byte("tw-a"), []byte(lookupID))
	e.PayloadHash = event.HashPayload(e.Payload)
	if err := os.Symlink(writeRun(t, dir, entries), link); err != nil {
		t.Fatal(err)
	}
	if err := lookupOrderRef(lookupFixture(t, link), io.Discard); err == nil {
		t.Error("followed journal symlink")
	}
}

func TestPhoneNeverPublishesTruncatedOrderID(t *testing.T) {
	n := notificationSettings{instance: "boost", state: filepath.Join(t.TempDir(), "state")}
	for _, id := range []string{lookupID + "-extra", lookupID + "a", "prefix" + lookupID, lookupID + ".2", lookupID + "/2", lookupID + ":2", "venue." + lookupID} {
		a := report.UnreadReportAlerts("DU0000001", []report.UnreadReport{{ClientOrderID: id, Type: event.OrderLifecycleEventType}})[0]
		body := n.notification(a).Body
		if strings.Contains(body, "ord:") || strings.Contains(body, lookupID) || !strings.Contains(body, report.Redacted) || !strings.Contains(body, "dashboard") || strings.Contains(body, "ti-reporter order-ref") {
			t.Errorf("unsafe partial ID: %s", body)
		}
	}
}

func TestLookupRejectsAmbiguousIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		index    int
		from, to string
	}{
		{"mixed case client", 2, `"client_order_id":"` + lookupID + `"`, `"client_order_id":"tw-abcdef0123456789abcdef01","CLIENT_ORDER_ID":"` + lookupID + `"`},
		{"duplicate client", 2, `"client_order_id":`, `"client_order_id":"tw-abcdef0123456789abcdef01","client_order_id":`},
		{"release account", 2, `"account_id":`, `"account_id":"other","ACCOUNT_ID":`},
		{"configuration account", 0, `"account_id":`, `"account_id":"other","ACCOUNT_ID":`},
		{"configuration strategy", 0, `"strategy_id":`, `"strategy_id":"momentum","strategy_id":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := lookupEntries(t)
			e := &entries[tc.index].Envelope
			e.Payload = bytes.Replace(e.Payload, []byte(tc.from), []byte(tc.to), 1)
			e.PayloadHash = event.HashPayload(e.Payload)
			path := filepath.Join(t.TempDir(), "run.log")
			writeEntriesLog(t, path, entries)
			var out bytes.Buffer
			if err := lookupOrderRef(lookupFixture(t, path), &out); err == nil || out.Len() != 0 {
				t.Errorf("ambiguous identity: %q, %v", out.String(), err)
			}
		})
	}
}

func lookupEntries(t *testing.T) []journal.Entry {
	t.Helper()
	entries := paperEntries(t, false)
	e := &entries[2].Envelope
	e.Payload = bytes.ReplaceAll(e.Payload, []byte("tw-a"), []byte(lookupID))
	e.PayloadHash = event.HashPayload(e.Payload)
	return entries
}

func TestLookupChecksEveryRelease(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"identical", "SPY", "SPY"},
		{"instrument", "SPY", "AAA"},
		{"quantity", `"quantity":9`, `"quantity":8`},
		{"account", "DU1234567", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := lookupEntries(t)
			again := entries[2]
			e := &again.Envelope
			e.ID, e.Sequence = "another-release", 4
			e.Payload = bytes.Replace(e.Payload, []byte(tc.from), []byte(tc.to), 1)
			e.PayloadHash = event.HashPayload(e.Payload)
			path := filepath.Join(t.TempDir(), "run.log")
			writeEntriesLog(t, path, append(entries, again))
			var out bytes.Buffer
			err := lookupOrderRef(lookupFixture(t, path), &out)
			if tc.name == "identical" {
				if err != nil || out.String() != "orderRef: "+lookupID+"\n" {
					t.Errorf("identical replay: %q, %v", out.String(), err)
				}
			} else if err == nil || out.Len() != 0 {
				t.Errorf("conflicting releases: %q, %v", out.String(), err)
			}
		})
	}
}

func TestPhoneUnreleasedSales(t *testing.T) {
	plan := event.OrderPlannedPayload{AccountID: "joint", Tag: "alarm:u", ClientOrderID: lookupID, InstrumentID: "SPY",
		Side: event.OrderSideSell, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, Quantity: 20, LimitPrice: 95,
		TargetWeight: 0.98, NetLiquidation: 4000, HeldQuantity: 60, ReferencePrice: 100, PriceBand: 0.05,
		Sale: event.SaleFigures{Kind: event.SaleKindUrgent, Trigger: event.SaleTriggerMarginUrgent, SnapshotID: "broker:u",
			KeepShares: 40, ToTarget: 20, WithinHolding: 60, NeverBelow: 20}}
	refused := event.OrderRefusedPayload{AccountID: "joint", PlanID: "plan", Tag: plan.Tag, ClientOrderID: lookupID,
		InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95, Reason: event.RefusedBrokerHolding, Detail: "broker holds 10",
		Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, ExposureBefore: 1.5, ExposureAfter: 0.98,
			OrderFraction: 0.5, OrdersInDecision: 1, RiskReducing: true, BrokerSet: true, BrokerHolding: 10}}
	withheld := event.SaleWithheldPayload{AccountID: "joint", Tag: plan.Tag, ClientOrderID: lookupID, InstrumentID: "SPY",
		Kind: plan.Sale.Kind, Trigger: plan.Sale.Trigger, Reason: event.SaleWithheldUnreadable, Detail: "missing values", SnapshotID: plan.Sale.SnapshotID}
	cfg := haltedEntries(t)[0].Envelope
	for name, records := range map[string][]event.Envelope{
		"refused": {cfg, envelope(t, 2, event.OrderPlannedEventType, event.OrderPlannedSafetyVersion, "plan", t0, plan),
			envelope(t, 3, event.OrderRefusedEventType, refused.SchemaVersion(), "refusal", t0, refused)},
		"withheld": {cfg, envelope(t, 2, event.SaleWithheldEventType, event.SaleWithheldSchemaVersion, "withheld", t0, withheld)},
	} {
		t.Run(name, func(t *testing.T) {
			alerts, err := report.Alerts(records, "boost")
			if err != nil {
				t.Fatal(err)
			}
			hand := false
			for _, a := range alerts {
				phone := notificationSettings{instance: "boost", state: filepath.Join(t.TempDir(), "state")}.notification(a)
				for _, msg := range []string{phone.Body, pushoverMessage(phone)} {
					if strings.Contains(msg, lookupID) || strings.Contains(msg, "ord:") || strings.Contains(msg, "order-ref") || strings.Contains(msg, "actual orderRef") {
						t.Errorf("lookup for an unreleased sale: %s", msg)
					}
					if a.Kind == report.KindSaleByHand {
						hand = true
						if !strings.Contains(msg, "never released") || !strings.Contains(msg, "adapter") || !strings.Contains(msg, "engine") {
							t.Errorf("missing hand-sale warning: %s", msg)
						}
					}
				}
			}
			if !hand {
				t.Fatal("missing hand-sale page")
			}
		})
	}
}

func TestPhoneRejectsFreeTextOrderReference(t *testing.T) {
	n := notificationSettings{instance: "boost", state: filepath.Join(t.TempDir(), "state")}
	a := report.UnreadReportAlerts("joint", []report.UnreadReport{{ClientOrderID: "other", Reason: "mentions " + lookupID, Type: event.OrderLifecycleEventType}})[0]
	if body := n.notification(a).Body; strings.Contains(body, "ord:") || strings.Contains(body, lookupID) || strings.Contains(body, "ti-reporter order-ref") {
		t.Errorf("free text became an order reference: %s", body)
	}
}

func TestAmbiguousReleaseStillWarnsWithoutLookup(t *testing.T) {
	entries := lookupEntries(t)
	e := &entries[2].Envelope
	e.Payload = bytes.Replace(e.Payload, []byte(`"client_order_id":`), []byte(`"client_order_id":"tw-abcdef0123456789abcdef01","CLIENT_ORDER_ID":`), 1)
	e.PayloadHash = event.HashPayload(e.Payload)
	dir := t.TempDir()
	path := filepath.Join(dir, "run.log")
	writeEntriesLog(t, path, entries)
	_, _, _, alerts, err := readJournal(path, "boost", t0.Add(time.Hour), time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range alerts {
		if a.Kind == report.KindUnacknowledged {
			phone := notificationSettings{instance: "boost", state: filepath.Join(dir, "state")}.notification(a)
			for _, msg := range []string{phone.Body, pushoverMessage(phone)} {
				if strings.Contains(msg, lookupID) || strings.Contains(msg, "ord:") || strings.Contains(msg, "ti-reporter order-ref") || !strings.Contains(msg, "dashboard") || !strings.Contains(msg, "by hand") {
					t.Errorf("unsafe fallback: %s", msg)
				}
			}
			return
		}
	}
	t.Fatal("ambiguous evidence suppressed the warning")
}
