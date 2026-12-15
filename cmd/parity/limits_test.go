package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// configurationFile writes a configuration of deploy/etc/engines, with the
// IRA example's birth month filled in and old replaced by with.
func configurationFile(t *testing.T, name, old, with string) string {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/etc/engines/" + name)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(raw), `"YYYY-MM"`, `"1985-01"`, 1)
	if old != "" {
		if !strings.Contains(text, old) {
			t.Fatalf("%s holds no %q", name, old)
		}
		text = strings.Replace(text, old, with, 1)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// limitsIRAOrders is a synthetic IRA run of one buy, 50 shares of AAA at
// $10 from $1,000, with its export on a cancelled carrier.
func limitsIRAOrders(t *testing.T) string {
	t.Helper()
	tag := strings.NewReplacer(`"AAA":0.98`, `"AAA":0.5`, `"AAA",98`, `"AAA",50`).Replace(iraTag)
	fill := "2002-08-01T20:00:00Z"
	return writeFullOrders(t, []fullOrder{
		{ID: 1, Symbol: map[string]string{"value": "AAA", "id": "AAA X"}, Quantity: 50, Status: 3,
			Time: "2002-08-01T13:00:00Z", LastFillTime: &fill, Tag: "IRAORD1 2002-08 buy", Submission: map[string]float64{"lastPrice": 10}},
		{ID: 2, Symbol: map[string]string{"value": "SPY", "id": "SPY X"}, Quantity: 1, Status: 5,
			Time: "2002-08-01T13:00:00Z", Tag: tag, Events: cancelled},
	})
}

func TestLimitsPassesOnlyWhenEveryOrderIsReleased(t *testing.T) {
	orders := limitsIRAOrders(t)
	var out, errs bytes.Buffer
	pass, err := run([]string{"limits", "-config", configurationFile(t, "trad-ira.config", "", ""), "I=" + orders}, &out, &errs)
	if err != nil || !pass {
		t.Fatalf("pass %v, err %v:\n%s", pass, err, out.String())
	}
	for _, want := range []string{"| I | 2 | 1 | 1 | 0 | 0 | PASS |", "**Overall: PASS**"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	tight := configurationFile(t, "trad-ira.config", `"max_order_fraction": 0.6`, `"max_order_fraction": 0.4`)
	pass, err = run([]string{"limits", "-config", tight, "I=" + orders}, &out, &errs)
	if err != nil || pass {
		t.Fatalf("pass %v, err %v:\n%s", pass, err, out.String())
	}
	for _, want := range []string{"order 1", "AAA", "order-size", "**Overall: FAIL**"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestLimitsFailsOnBoostOrdersItCannotEvaluate(t *testing.T) {
	orders := writeFullOrders(t, []fullOrder{{ID: 1, Symbol: map[string]string{"value": "SPY", "id": "SPY X"}, Quantity: 10, Status: 3,
		Time: "2002-08-01T20:00:00Z", Tag: boostTag(t, boostRows(t, 3, 1))}})
	var out, errs bytes.Buffer
	pass, err := run([]string{"limits", "-config", configurationFile(t, "boost.config", "", ""), "B=" + orders}, &out, &errs)
	if err != nil || pass || !strings.Contains(out.String(), "net liquidation") {
		t.Errorf("pass %v, err %v:\n%s", pass, err, out.String())
	}
}

func TestLimitsRefusesWhatItCannotRead(t *testing.T) {
	ira, boost, orders := configurationFile(t, "trad-ira.config", "", ""), configurationFile(t, "boost.config", "", ""), limitsIRAOrders(t)
	empty := writeFullOrders(t, []fullOrder{})
	for name, args := range map[string][]string{
		"no configuration":          {"I=" + orders},
		"missing configuration":     {"-config", filepath.Join(t.TempDir(), "none"), "I=" + orders},
		"invalid configuration":     {"-config", configurationFile(t, "trad-ira.config", `"price_band": 0.05`, `"price_band": 0`), "I=" + orders},
		"unknown strategy":          {"-config", configurationFile(t, "boost.config", `"strategy_id": "boost"`, `"strategy_id": "other"`), "I=" + orders},
		"no run":                    {"-config", ira},
		"not a run":                 {"-config", ira, "orders.json"},
		"run named twice":           {"-config", ira, "I=" + orders, "I=" + orders},
		"missing orders":            {"-config", ira, "I=" + filepath.Join(t.TempDir(), "none")},
		"no orders":                 {"-config", ira, "I=" + empty},
		"no orders for Boost":       {"-config", boost, "B=" + empty},
		"IRA orders under Boost":    {"-config", boost, "I=" + orders},
		"D7F name, whole-share run": {"-config", ira, "IRA_D7F_PARITY=" + orders},
	} {
		var out, errs bytes.Buffer
		if pass, err := run(append([]string{"limits"}, args...), &out, &errs); err == nil || pass {
			t.Errorf("%s: pass %v, err %v", name, pass, err)
		}
	}
	var errs bytes.Buffer
	if _, err := run([]string{"limits", "-config", ira, "I=" + orders}, brokenWriter{}, &errs); err == nil {
		t.Error("a failed write must be reported")
	}
}
