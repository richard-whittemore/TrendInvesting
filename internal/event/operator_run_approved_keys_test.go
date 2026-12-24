package event_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// approvalJSON renders p as a JSON object whose keys a test can rewrite,
// in the key order encoding/json writes them.
func approvalJSON(t *testing.T, p event.OperatorRunApprovedPayload) string {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestAnApprovalSpellsEveryKeyExactlyOnce: the presence checks read an
// approval's keys exactly as spelt, so a key the struct decoder would match
// case-insensitively, or a key stated twice, could state required state the
// checks never read. Every object, at every depth, must spell each key as
// its field names it and state it once, or the approval is refused (ADR
// 0015; ADR 0019; ADR 0026, point 5).
func TestAnApprovalSpellsEveryKeyExactlyOnce(t *testing.T) {
	version := event.OperatorRunApprovedSchemaVersion
	first := approvalJSON(t, firstRunApproval())
	if _, err := event.DecodeRecordedOperatorRunApproved([]byte(first), version); err != nil {
		t.Fatalf("the well-formed first-run approval: %v", err)
	}
	fresh := validOperatorRunApproved()
	noBook := approvalJSON(t, fresh)
	if !strings.Contains(noBook, `"starting_book":null`) {
		t.Fatalf("fixture: %s", noBook)
	}
	bookJSON := `{"positions":[{"instrument_id":"SPY","quantity":147}],"total_cash":-4211.37,"currency":"USD"}`
	incident := approvalJSON(t, validOperatorRunApprovedInIncident())
	cases := []struct {
		name, raw, want string
	}{
		{"a null book then an upper-case book", strings.Replace(noBook, `"starting_book":null`, `"starting_book":null,"STARTING_BOOK":`+bookJSON, 1), "STARTING_BOOK"},
		{"total cash stated twice in two spellings", strings.Replace(first, `"total_cash":`, `"TOTAL_CASH":999,"total_cash":`, 1), "TOTAL_CASH"},
		{"total cash stated twice", strings.Replace(first, `"total_cash":`, `"total_cash":999,"total_cash":`, 1), "total_cash"},
		{"the latch stated twice", strings.Replace(noBook, `"latched":true`, `"latched":false,"latched":true`, 1), "latched"},
		{"the latch in another case", strings.Replace(noBook, `"latched":true`, `"Latched":true`, 1), "Latched"},
		{"a null incident then an upper-case one", strings.Replace(incident, `"incident_in_force":`, `"incident_in_force":null,"Incident_In_Force":`, 1), "Incident_In_Force"},
		{"the incident stated twice", strings.Replace(incident, `"incident_in_force":`, `"incident_in_force":null,"incident_in_force":`, 1), "incident_in_force"},
		{"a holding's quantity in another case", strings.Replace(first, `"quantity":147`, `"Quantity":147`, 1), "Quantity"},
		{"a holding's quantity stated twice", strings.Replace(first, `"quantity":147`, `"quantity":1,"quantity":147`, 1), "quantity"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.raw == first || c.raw == noBook || c.raw == incident {
				t.Fatal("fixture: the rewrite changed nothing")
			}
			_, err := event.DecodeRecordedOperatorRunApproved([]byte(c.raw), version)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("DecodeRecordedOperatorRunApproved(%s) = %v, want a refusal naming %q", c.raw, err, c.want)
			}
		})
	}
}

// TestAnApprovalSpellsNestedKeysExactlyOnce: the same holds inside an
// incident's settlements and an IRA's rebalance in progress, and each
// object's keys are counted on their own, so two holdings may each state
// their quantity (ADR 0015).
func TestAnApprovalSpellsNestedKeysExactlyOnce(t *testing.T) {
	version := event.OperatorRunApprovedSchemaVersion
	settled := approvalJSON(t, validOperatorRunApprovedSettled())
	ira := approvalJSON(t, iraApprovalMidRebalance())
	for _, raw := range []string{settled, ira} {
		if _, err := event.DecodeRecordedOperatorRunApproved([]byte(raw), version); err != nil {
			t.Fatalf("the well-formed approval %s: %v", raw, err)
		}
	}
	cases := []struct {
		name, from, old, new, want string
	}{
		{"a settlement's retirement quantity stated twice", settled, `"quantity":5`, `"quantity":50,"quantity":5`, "retirement.quantity twice"},
		{"a settlement's retirement quantity in another case", settled, `"quantity":5`, `"QUANTITY":5`, "QUANTITY"},
		{"the rebalance's phase stated twice", ira, `"phase":`, `"phase":"buys","phase":`, "rebalance_in_progress.phase twice"},
		{"the rebalance stated null and in another case", ira, `"rebalance_in_progress":`, `"rebalance_in_progress":null,"Rebalance_In_Progress":`, "Rebalance_In_Progress"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := strings.Replace(c.from, c.old, c.new, 1)
			if raw == c.from {
				t.Fatal("fixture: the rewrite changed nothing")
			}
			_, err := event.DecodeRecordedOperatorRunApproved([]byte(raw), version)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("DecodeRecordedOperatorRunApproved(%s) = %v, want a refusal naming %q", raw, err, c.want)
			}
		})
	}
}

// TestAnEarlierApprovalCannotStateALaterIncidentKey: an approval recorded
// under a schema version that cannot state an incident key is refused when
// the key is present at all, whatever its value, zero and null included: a
// key is never read as absent because its value is empty (ADR 0015; ADR
// 0019, amended 2026-09-24).
func TestAnEarlierApprovalCannotStateALaterIncidentKey(t *testing.T) {
	incident := approvalJSON(t, validOperatorRunApprovedInIncident())
	const opening = `"incident_in_force":{`
	if !strings.Contains(incident, opening) {
		t.Fatalf("fixture: %s", incident)
	}
	keys := []struct {
		key   string
		first uint32
		empty []string
	}{
		{"sale_retired_attempts", 4, []string{"0", "null"}},
		{"sale_settlements", 5, []string{"[]", "null"}},
		{"scope_order_ids", 7, []string{"[]", "null"}},
		{"scope_order_instruments", 8, []string{"[]", "null"}},
		{"orders_unknown", 8, []string{"false", "null"}},
	}
	for _, k := range keys {
		for version := event.OperatorRunApprovedNoCashScopeVersion; version < k.first; version++ {
			base := incident
			if version == event.OperatorRunApprovedNoCashScopeVersion {
				base = stripKey(t, base, "scope_cash_components")
			}
			if version < 3 {
				base = strings.Replace(strings.Replace(base, `"starting_book":null,`, "", 1), `,"starting_book":null`, "", 1)
			}
			if _, err := event.DecodeRecordedOperatorRunApproved([]byte(base), version); err != nil {
				t.Fatalf("fixture: version %d refuses the incident approval: %v", version, err)
			}
			for _, empty := range k.empty {
				raw := strings.Replace(base, opening, opening+`"`+k.key+`":`+empty+",", 1)
				_, err := event.DecodeRecordedOperatorRunApproved([]byte(raw), version)
				if err == nil || !strings.Contains(err.Error(), k.key) {
					t.Errorf("version %d with %s %s: %v, want a refusal naming the key", version, k.key, empty, err)
				}
			}
		}
		raw := strings.Replace(incident, opening, opening+`"`+k.key+`":`+k.empty[0]+",", 1)
		if _, err := event.DecodeRecordedOperatorRunApproved([]byte(raw), k.first); err != nil {
			t.Errorf("version %d may state %s: %v", k.first, k.key, err)
		}
	}
}

// TestValidateSchemaRefusesLaterOrderKeys: a payload built in code, not
// decoded, is held to the same versions: a version 7 approval states no
// order instruments and never says its orders are unknown (ADR 0015; ADR
// 0019, amended 2026-09-24).
func TestValidateSchemaRefusesLaterOrderKeys(t *testing.T) {
	for key, mutate := range map[string]func(*event.IncidentInForce){
		"scope_order_instruments": func(in *event.IncidentInForce) {
			in.ScopeOrderInstruments = []event.OrderInstrument{{OrderID: "o-1", InstrumentID: "SPY"}}
		},
		"orders_unknown": func(in *event.IncidentInForce) { in.OrdersUnknown = true },
	} {
		p := validOperatorRunApprovedInIncident()
		mutate(p.IncidentInForce)
		err := p.ValidateSchema(event.OperatorRunApprovedOrderScopeVersion)
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("ValidateSchema(7) with %s = %v, want a refusal naming it", key, err)
		}
	}
}

// stripKey removes one "key":value pair whose value is a JSON array or
// scalar from raw, for fixtures of an earlier schema version.
func stripKey(t *testing.T, raw, key string) string {
	t.Helper()
	i := strings.Index(raw, `"`+key+`":`)
	if i < 0 {
		t.Fatalf("fixture: no %s in %s", key, raw)
	}
	depth, j := 0, i+len(key)+3
	for ; j < len(raw); j++ {
		switch raw[j] {
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		}
		if depth < 0 || (depth == 0 && raw[j] == ',') {
			break
		}
	}
	if depth == 0 && j < len(raw) && raw[j] == ',' {
		return raw[:i] + raw[j+1:]
	}
	return strings.TrimSuffix(raw[:i], ",") + raw[j:]
}

// TestAVersion5SettlementStatesNoQuantityScale: quantity units came with
// the IRA's fractional shares while schema version 6 was current, so a
// version 5
// approval's settlement retirement that states quantity_scale at all is
// refused, while version 6 may state it (ADR 0015).
func TestAVersion5SettlementStatesNoQuantityScale(t *testing.T) {
	settled := approvalJSON(t, validOperatorRunApprovedSettled())
	const opening = `"retirement":{`
	if !strings.Contains(settled, opening) || strings.Contains(settled, `"quantity_scale"`) {
		t.Fatalf("fixture: %s", settled)
	}
	if _, err := event.DecodeRecordedOperatorRunApproved([]byte(settled), 5); err != nil {
		t.Fatalf("a version 5 settlement without the scale: %v", err)
	}
	notList := strings.Replace(stripKey(t, settled, "sale_settlements"), `"incident_in_force":{`, `"incident_in_force":{"sale_settlements":"x",`, 1)
	if _, err := event.DecodeRecordedOperatorRunApproved([]byte(notList), 5); err == nil || !strings.Contains(err.Error(), "sale_settlements") {
		t.Errorf("version 5 with settlements that are not a list: %v, want a refusal naming them", err)
	}
	for _, value := range []string{"0", "null", "10000"} {
		raw := strings.Replace(settled, opening, opening+`"quantity_scale":`+value+",", 1)
		_, err := event.DecodeRecordedOperatorRunApproved([]byte(raw), 5)
		if err == nil || !strings.Contains(err.Error(), "quantity_scale") {
			t.Errorf("version 5 with quantity_scale %s: %v, want a refusal naming it", value, err)
		}
		if value == "10000" {
			if _, err := event.DecodeRecordedOperatorRunApproved([]byte(raw), 6); err != nil {
				t.Errorf("version 6 may state quantity_scale: %v", err)
			}
		}
	}
}

// TestValidateSchemaRefusesAVersion5SettlementScale: a payload built in code
// is held to the same versions as a decoded one (ADR 0015).
func TestValidateSchemaRefusesAVersion5SettlementScale(t *testing.T) {
	p := validOperatorRunApprovedSettled()
	p.IncidentInForce.SaleSettlements[0].Retirement.QuantityScale = 10000
	if err := p.ValidateSchema(5); err == nil || !strings.Contains(err.Error(), "quantity_scale") {
		t.Errorf("ValidateSchema(5) with a scale = %v, want a refusal naming it", err)
	}
	if err := p.ValidateSchema(6); err != nil {
		t.Errorf("ValidateSchema(6) with a scale: %v", err)
	}
}
