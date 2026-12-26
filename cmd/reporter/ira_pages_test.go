package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// iraEntries is a synthetic Traditional IRA run: its configuration, a month-end
// decision withheld for labels-missing, and a sell released at one session
// and still unfilled when the next closes.
func iraEntries(t *testing.T, brokerAccount string) []journal.Entry {
	t.Helper()
	cfg := event.TargetWeightConfigurationPayload{
		StrategyID: event.TargetWeightStrategyMomentum, AccountID: brokerAccount, Mode: event.TradingModeDryRun, Adapter: event.AdapterIBKR,
		Momentum: event.MomentumConfiguration{
			Rule: event.MomentumRuleTrend, ListingType: "CS", UniverseSize: 500, MinPrice: 5,
			ScoreLookback: 252, ScoreSkip: 21, VolatilityReturns: 252, TopN: 25, SectorCap: 3,
			InverseVolatility: true, Invested: 0.98, TrendInstrument: "SPY", TrendCloses: 200,
			RiskOffInstrument: "IEF", RiskOffFraction: 0.5, RebalanceBand: 0.25,
			UniverseSource: "massive", SectorSources: []string{"ishares-iwv-gics", "nasdaq-screener"},
			UniverseInput: event.UniverseInputCompact, MaxUnlabelledShare: 0.20,
		},
		Glide: event.GlideConfiguration{
			Anchors:            []event.GlideAnchor{{AgeYears: 38, Share: 0}, {AgeYears: 53, Share: 0.308}, {AgeYears: 65, Share: 0.5}, {AgeYears: 72, Share: 0.7}},
			RetirementAgeYears: 65, BondFunds: []event.BondFund{{InstrumentID: "IEF", Fraction: 0.5}, {InstrumentID: "SHY", Fraction: 0.5}}, Birth: "1980-01",
		},
		Execution: event.ExecutionConfiguration{CashRule: event.CashRuleSettled, ShareQuantity: event.ShareQuantityMinimumLot, MaxFeesPerOrder: 1, MaxSnapshotAge: 30},
		Limits:    event.MarginLimits{MaxExposure: 1, MaxOrdersPerDecision: 60, MaxOrderFraction: 0.5, PriceBand: 0.05},
	}
	decided := event.TargetsDecidedPayload{
		AccountID: brokerAccount, StrategyID: event.TargetWeightStrategyMomentum, DecisionTime: t0, SessionPeriodEnd: t0,
		Outcome: event.TargetsOutcomeWithheld, WithheldReason: event.WithheldLabelsMissing, Detail: "too many names unlabelled",
		Glide: event.GlideFigures{RebalanceSession: "2024-01-03", AgeMonths: 360},
		Momentum: event.MomentumFigures{
			CloseSession: "2024-01-02", TrendInstrument: "SPY", TrendCloses: 300, TrendClose: 99, TrendMean: 100, RiskOff: true,
			UniverseRows: 3, UniverseListingType: 2, UniverseAtOrAboveFloor: 2, UniverseMembers: 1,
			Names: []event.MomentumName{{InstrumentID: "AAA", UniverseRank: 1, DollarVolume: 5e8, Sector: "Tech", SectorSource: "ishares-iwv-gics",
				Status: event.MomentumStatusPicked, Closes: 300, Score: 0.3, Volatility: 0.02, ScoreRank: 1, Weight: 0.49, BacktestWouldPick: true}},
		},
	}
	sell := event.OrderReleasedPayload{AccountID: brokerAccount, PlanID: "plan:s", Tag: "targets", ClientOrderID: "tw-sell", InstrumentID: "AAA",
		Side: event.OrderSideSell, Quantity: 10, LimitPrice: 101, Mode: event.TradingModePaper, Send: true,
		Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, ExposureBefore: 0.5, ExposureAfter: 0.98, OrderFraction: 0.48, OrdersInDecision: 1}}
	next := t0.Add(24 * time.Hour)
	return []journal.Entry{
		{Kind: journal.KindInput, Envelope: envelope(t, 1, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "cfg", t0.Add(-time.Hour), cfg)},
		{Kind: journal.KindInput, Envelope: envelope(t, 2, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "s0", t0, event.SessionClosedPayload{PeriodEnd: t0, InstrumentIDs: []string{"SPY"}})},
		{Kind: journal.KindDecision, Envelope: envelope(t, 3, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets", t0, decided)},
		{Kind: journal.KindDecision, Envelope: envelope(t, 4, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, "release", t0, sell)},
		{Kind: journal.KindInput, Envelope: envelope(t, 5, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "s1", next, event.SessionClosedPayload{PeriodEnd: next, InstrumentIDs: []string{"SPY"}})},
	}
}

// TestTheReporterPagesAWithheldRebalanceAndAnIncompleteSellOfAnIRA: the two
// IRA pages reach the reporter's channels from the engine's journal, each
// naming the IRA's own account and no Boost unit.
func TestTheReporterPagesAWithheldRebalanceAndAnIncompleteSellOfAnIRA(t *testing.T) {
	var buf bytes.Buffer
	if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), t0.Add(24*time.Hour)), iraEntries(t, "trad-ira")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "trad-ira.journal")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeEnv, client := acceptingNtfy(t)
	var out bytes.Buffer
	args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, "state.json"), "-channel", "stdout,ntfy"}
	if err := run(args, fakeEnv, func() time.Time { return t0.Add(48 * time.Hour) }, &out, client); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"trad-ira: rebalance withheld (labels-missing)", "trad-ira: sell of AAA incomplete"} {
		if !strings.Contains(got, want) {
			t.Errorf("the firing does not page %q:\n%s", want, got)
		}
	}
	if strings.Contains(strings.ToLower(got), "boost") {
		t.Errorf("an IRA's pages name Boost:\n%s", got)
	}
}

func TestNewChannelReceivesAlreadyIncompleteSellOncePerSession(t *testing.T) {
	withBaseline(t)
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	var buf bytes.Buffer
	if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), t0.Add(24*time.Hour)), iraEntries(t, "trad-ira")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "ira.journal")
	writeFileT(t, path, buf.String())
	args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, "new-state.json"), "-channel", "ntfy"}
	environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"})
	now := t0.Add(48 * time.Hour)
	for firing := 0; firing < 2; firing++ {
		if err := run(args, environment, func() time.Time { return now }, &bytes.Buffer{}, client); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, body := range r.to("ntfy.test") {
			title, _, _ := strings.Cut(body, "\n")
			if strings.Contains(title, "sell of AAA incomplete") {
				count++
			}
		}
		if count != 1 {
			t.Errorf("firing %d: received %d incomplete-sell pages, want one", firing, count)
		}
		now = now.Add(2 * time.Hour)
	}
}

func TestReporterIRAUnitsUseFlagInsteadOfBrokerAccount(t *testing.T) {
	var buf bytes.Buffer
	if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), t0.Add(24*time.Hour)), iraEntries(t, "DU0000001")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "run.log")
	writeFileT(t, path, buf.String())
	var out bytes.Buffer
	args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, "state.json"), "-channel", "stdout,ntfy"}
	if err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}), func() time.Time { return t0.Add(48 * time.Hour) }, &out, &http.Client{Transport: &relay{sent: map[string][]string{}}}); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, unit := range []string{"ti-adapter@trad-ira", "ti-engine@trad-ira"} {
		if !strings.Contains(text, unit) {
			t.Errorf("missing %s: %s", unit, text)
		}
	}
	if strings.Contains(text, "ti-adapter@DU") || strings.Contains(text, "ti-engine@DU") {
		t.Errorf("broker account used as a unit: %s", text)
	}
}

func TestReporterRefusesIRAUnitsWithoutInstance(t *testing.T) {
	var buf bytes.Buffer
	if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), t0.Add(24*time.Hour)), iraEntries(t, "DU0000001")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "run.log")
	writeFileT(t, path, buf.String())
	args := []string{"-journal", path, "-state", filepath.Join(dir, "state.json"), "-channel", "stdout,ntfy"}
	var out bytes.Buffer
	err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}), func() time.Time { return t0.Add(48 * time.Hour) }, &out, &http.Client{Transport: &relay{sent: map[string][]string{}}})
	if err == nil || !strings.Contains(out.String()+err.Error(), "engine instance") {
		t.Fatalf("missing instance was not refused: err=%v output=%s", err, out.String())
	}
}

func TestReporterInvalidInstanceOmitsUnitCommands(t *testing.T) {
	for _, instance := range []string{"trad ira", "trad;ira", "trad/ira"} {
		t.Run(instance, func(t *testing.T) {
			var buf bytes.Buffer
			if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), t0.Add(24*time.Hour)), iraEntries(t, "DU0000001")); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "run.log")
			writeFileT(t, path, buf.String())
			var out bytes.Buffer
			args := []string{"-journal", path, "-account", instance, "-state", filepath.Join(dir, "state.json"), "-channel", "stdout,ntfy"}
			if err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}), func() time.Time { return t0.Add(48 * time.Hour) }, &out, &http.Client{Transport: &relay{sent: map[string][]string{}}}); err != nil {
				t.Fatal(err)
			}
			text := out.String()
			if !strings.Contains(text, "instance unknown: run the reporter for the account to get the exact units") {
				t.Error("missing unknown-instance line")
			}
			for _, forbidden := range []string{"systemctl stop", "ti-adapter", "ti-engine"} {
				if strings.Contains(text, forbidden) {
					t.Errorf("invalid instance contains %s", forbidden)
				}
			}
		})
	}
}

// TestTheReporterPagesAnEndedSellOnceAndStopsTheStillWorkingPage: once the
// IRA's sell is cancelled with shares unsold, the reporter sends one
// sell-ended page for the order across firings, and the still-working page
// no longer comes (docs/manual/alerts-and-dashboard.md, "What pages for an
// IRA").
func TestTheReporterPagesAnEndedSellOnceAndStopsTheStillWorkingPage(t *testing.T) {
	entries := iraEntries(t, "DU0000001")
	sell := entries[3].Envelope
	var released event.OrderReleasedPayload
	if err := json.Unmarshal(sell.Payload, &released); err != nil {
		t.Fatal(err)
	}
	at := t0.Add(30 * time.Hour)
	cancel := event.LimitOrderLifecyclePayload{AccountID: released.AccountID, ClientOrderID: released.ClientOrderID, OrderID: "7", InstrumentID: released.InstrumentID,
		Side: released.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: released.Quantity, LimitPrice: released.LimitPrice, OccurredAt: at}
	entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "cancel", at, cancel)})
	var buf bytes.Buffer
	if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), at), entries); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "ira.journal")
	writeFileT(t, path, buf.String())
	r := &relay{sent: map[string][]string{}}
	args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, "state.json"), "-channel", "ntfy"}
	environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"})
	now := t0.Add(48 * time.Hour)
	for firing := 0; firing < 2; firing++ {
		if err := run(args, environment, func() time.Time { return now }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		ended, working := 0, 0
		for _, body := range r.to("ntfy.test") {
			title, _, _ := strings.Cut(body, "\n")
			if strings.Contains(title, "trad-ira: sell of AAA ended cancelled, 10 shares still held") {
				ended++
				if strings.Contains(body, "DU0000001") {
					t.Errorf("the sell-ended page names the broker account: %s", body)
				}
			}
			if strings.Contains(title, "sell of AAA incomplete") {
				working++
			}
		}
		if ended != 1 || working != 0 {
			t.Errorf("firing %d: %d sell-ended and %d still-working pages, want one and none", firing, ended, working)
		}
		now = now.Add(2 * time.Hour)
	}
}

// TestTheReporterPagesASellSupersededBeforeItsFirstDelivery: a sell that
// ends unsold and is superseded by the account's next decided rebalance
// before the reporter's next firing is still paged, once: supersession takes
// the dashboard card away but never a page that was not delivered (ADR 0026,
// amendment of 2026-12-05, "a Momentum sell that ends unfilled pages once").
func TestTheReporterPagesASellSupersededBeforeItsFirstDelivery(t *testing.T) {
	entries := iraEntries(t, "DU0000001")
	var released event.OrderReleasedPayload
	if err := json.Unmarshal(entries[3].Envelope.Payload, &released); err != nil {
		t.Fatal(err)
	}
	var decided event.TargetsDecidedPayload
	if err := json.Unmarshal(entries[2].Envelope.Payload, &decided); err != nil {
		t.Fatal(err)
	}
	at := t0.Add(30 * time.Hour)
	cancel := event.LimitOrderLifecyclePayload{AccountID: released.AccountID, ClientOrderID: released.ClientOrderID, OrderID: "7", InstrumentID: released.InstrumentID,
		Side: released.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: released.Quantity, LimitPrice: released.LimitPrice, OccurredAt: at}
	later := t0.Add(32 * time.Hour)
	decided.Outcome, decided.WithheldReason, decided.Detail = event.TargetsOutcomeDecided, "", ""
	decided.DecisionTime, decided.SessionPeriodEnd = later, later
	decided.Momentum.CloseSession = later.Format(time.DateOnly)
	decided.Glide.RebalanceSession = later.AddDate(0, 0, 1).Format(time.DateOnly)
	decided.Targets = []event.TargetWeight{{InstrumentID: "AAA", Weight: 0.49, Shares: []event.SleeveShare{{Sleeve: event.SleeveMomentum, Weight: 0.49}}}}
	entries = append(entries,
		journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "cancel", at, cancel)},
		journal.Entry{Kind: journal.KindDecision, Envelope: envelope(t, 7, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:next", later, decided)})
	var buf bytes.Buffer
	if err := journal.Write(&buf, journal.NewHeader("h", "v", t0.Add(-time.Hour), at), entries); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "ira.journal")
	writeFileT(t, path, buf.String())
	r := &relay{sent: map[string][]string{}}
	args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, "state.json"), "-channel", "ntfy"}
	environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"})
	now := t0.Add(48 * time.Hour)
	for firing := 0; firing < 2; firing++ {
		if err := run(args, environment, func() time.Time { return now }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		ended := 0
		for _, body := range r.to("ntfy.test") {
			title, _, _ := strings.Cut(body, "\n")
			if strings.Contains(title, "trad-ira: sell of AAA ended cancelled, 10 shares still held") {
				t.Errorf("firing %d: the superseded sell is paged as a current holding: %s", firing, title)
			}
			if strings.Contains(title, "trad-ira: sell of AAA ended cancelled, 10 shares unsold at its end; a later rebalance has since been decided") {
				ended++
			}
		}
		if ended != 1 {
			t.Errorf("firing %d: %d sell-ended pages, want exactly one", firing, ended)
		}
		now = now.Add(2 * time.Hour)
	}
}
