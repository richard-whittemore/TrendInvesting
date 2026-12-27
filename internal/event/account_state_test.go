package event_test

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func stateReplace(raw, old, next string) string {
	if !strings.Contains(raw, old) {
		panic("fixture does not contain " + old)
	}
	return strings.Replace(raw, old, next, 1)
}

func stateWithReport(raw, outcome string) string {
	report := stateReplace(stateReport, "repeated", outcome)
	report = stateReplace(report, `"original"`, "null")
	if outcome == "refused" {
		report = stateReplace(report, `"refusal_decision_id":null`, `"refusal_decision_id":"mark"`)
	}
	return stateReplace(raw, stateReport, report)
}

func stateRoundTrip(t *testing.T, raw string) event.AccountStatePayload {
	t.Helper()
	var built event.AccountStatePayload
	if err := json.Unmarshal([]byte(raw), &built); err != nil {
		t.Fatalf("bad test mutation: %v", err)
	}
	if err := built.Validate(); err != nil {
		t.Errorf("typed: %v", err)
	}
	p, err := event.DecodeAccountState([]byte(raw), 1)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var before, after any
	if err = json.Unmarshal([]byte(raw), &before); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(encoded, &after); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("changed state: %s -> %s (%v)", raw, encoded, err)
	}
	return p
}

func refuseState(t *testing.T, raw, path string) {
	t.Helper()
	p, err := event.DecodeAccountState([]byte(raw), 1)
	if err == nil || !strings.Contains(err.Error(), path) || !reflect.ValueOf(p).IsZero() {
		t.Fatalf("want refusal at %q and zero state, got %v (zero=%v)", path, err, reflect.ValueOf(p).IsZero())
	}
}

// Check the same representable bad value in a Go-built state and on the wire.
func refuseBoth(t *testing.T, raw, path string) {
	t.Helper()
	var p event.AccountStatePayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("bad test mutation: %v", err)
	}
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("typed: want refusal at %q, got %v", path, err)
	}
	refuseState(t, raw, path)
}

// stateSpans locates fields in the original bytes before any map or struct
// can collapse a duplicate (ADR 0030 §4). Offsets include later array items.
type stateSpan struct {
	key, path         string
	keyAt, begin, end int
}

func stateSpans(raw string) []stateSpan {
	d := json.NewDecoder(strings.NewReader(raw))
	token := func() json.Token {
		v, err := d.Token()
		if err != nil {
			panic(err)
		}
		return v
	}
	var spans []stateSpan
	var walk func(stateSpan)
	walk = func(s stateSpan) {
		at := int(d.InputOffset())
		s.begin = at + len(raw[at:]) - len(strings.TrimLeft(raw[at:], ",: \n\t"))
		switch token() {
		case json.Delim('{'):
			for d.More() {
				key := token().(string)
				walk(stateSpan{key: key, keyAt: int(d.InputOffset()) - len(key) - 2, path: strings.TrimPrefix(s.path+"."+key, ".")})
			}
			token()
		case json.Delim('['):
			for i := 0; d.More(); i++ {
				walk(stateSpan{path: fmt.Sprintf("%s[%d]", s.path, i)})
			}
			token()
		}
		s.end = int(d.InputOffset())
		spans = append(spans, s)
	}
	walk(stateSpan{})
	return spans
}

func stateWireCases(t *testing.T, raw string, spans []stateSpan, kind string, testedBlanks map[string]bool) {
	t.Helper()
	for _, s := range spans {
		key, path := s.key, s.path
		value := raw[s.begin:s.end]
		replace := func(v string) string { return raw[:s.begin] + v + raw[s.end:] }
		switch kind {
		case "presence/omit":
			if key == "" {
				continue
			}
			left, right := len(strings.TrimRight(raw[:s.keyAt], " \n\t")), s.end
			if raw[right] == ',' {
				right++
			} else if raw[left-1] == ',' {
				left--
			}
			refuseState(t, raw[:left]+raw[right:], path)
		case "presence/null":
			if value == "null" || stateNullable(key, path) {
				continue
			}
			refuseState(t, replace("null"), path)
		case "strict/type":
			wrong := "false"
			if value == "false" || value == "true" {
				wrong = "0"
			}
			refuseState(t, replace(wrong), path)
			if strings.ContainsAny(value[:1], "-0123456789") {
				refuseState(t, replace(`"`+value+`"`), path)
				refuseState(t, replace("1e999"), path)
				if !stateDecimal(key) {
					refuseState(t, replace("1.5"), path)
					refuseState(t, replace("18446744073709551616"), path)
				}
			}
		case "strict/duplicate", "strict/case", "strict/unknown":
			if key == "" {
				continue
			}
			prefix, suffix := raw[:s.keyAt], raw[s.end:]
			pair := raw[s.keyAt:s.end]
			switch kind {
			case "strict/unknown":
				refuseState(t, prefix+`"writer_build":null,`+pair+suffix, "writer_build")
			case "strict/duplicate":
				for _, dup := range []string{pair, `"` + key + `":{}`, fmt.Sprintf(`"\u%04x%s":%s`, key[0], key[1:], value)} {
					refuseState(t, prefix+pair+","+dup+suffix, path)
				}
			default:
				alias := strings.ToUpper(key)
				other := `"` + alias + `":` + value
				for _, fields := range []string{other, other + "," + pair, pair + "," + other} {
					refuseState(t, prefix+fields+suffix, alias)
				}
			}
		case "values/blankID":
			if value[0] != '"' || strings.Contains(value, "T00:00:00Z") {
				continue
			}
			for _, bad := range []string{`""`, `" \t"`} {
				refuseBoth(t, replace(bad), path)
			}
			testedBlanks[path] = true
		case "values/scale":
			if key == "quantity_scale" {
				for _, bad := range []string{"-1", "1", "100", "10001"} {
					refuseBoth(t, replace(bad), path)
				}
			}
		}
	}
}

// Compare every declared enum with the independent wire inventory so a new
// literal cannot enter v1 without a failing test (ADR 0030 §4).
func checkStateEnumTags(t *testing.T, want map[string]string) {
	got := make(map[string]string)
	var visit func(reflect.Type, string)
	visit = func(typ reflect.Type, path string) {
		switch typ.Kind() {
		case reflect.Pointer:
			visit(typ.Elem(), path)
		case reflect.Slice:
			visit(typ.Elem(), path+"[0]")
		case reflect.Struct:
			for field := range typ.Fields() {
				key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				if key == "" {
					continue
				}
				child := strings.TrimPrefix(path+"."+key, ".")
				if enum := field.Tag.Get("enum"); enum != "" {
					got[child] = enum
				}
				visit(field.Type, child)
			}
		}
	}
	visit(reflect.TypeFor[event.AccountStatePayload](), "")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("v1 enum tags differ from the wire inventory: got %v, want %v", got, want)
	}
}

func stateDecimal(key string) bool {
	return slices.Contains(strings.Fields("limit_price price commission total_cash settled_cash total_less_unsettled smaller_cash starting_cash proceeds_credited removed cash_buffer worst_cost spent balance"), key)
}

func stateNullable(key, path string) bool {
	switch key {
	case "quantity":
		return strings.HasPrefix(path, "working_sells[")
	case "client_order_id":
		return strings.HasPrefix(path, "sales[")
	case "snapshot_id":
		return strings.HasPrefix(path, "working_sells[") || strings.HasPrefix(path, "book[")
	case "currency", "reconciliation_input_id", "cutoff":
		return strings.HasPrefix(path, "book[")
	}
	return slices.Contains(strings.Fields(`previous_state_id start report accepted_approval_id execution_id original_input_id refusal_decision_id
 end releasing_input_id first_acknowledgement venue_id owner_clearance_id retirement_input_id synthetic_end_id incident_id state_record_id
 engagement_id kill_switch_input_id alarm_id margin_record_id broker_snapshot_id broker_read_at waiting watched_order_id rebalance no_buys buy_budget
 account_type settlement total_less_unsettled smaller_cash skip_reason before_first_buy source_id source_sequence
 total_cash settled_cash follow_approval settlement_result_id`), key)
}

// TestAccountStateV1 pins the decision payload independently of envelope,
// writer and history checks (ADR 0030 §§1–4).
func TestAccountStateV1(t *testing.T) {
	boost, momentum := stateExample("boost", false, false), stateExample("momentum", false, false)
	start := stateExample("boost", true, false)
	if event.AccountStateEventType != "strategy.account.state" || event.AccountStateSchemaVersion != 1 {
		t.Fatal("unexpected state type or version")
	}
	for _, name := range []string{"zero", "future"} {
		t.Run("version/"+name, func(t *testing.T) {
			versions := []uint32{2, math.MaxUint32}
			if name == "zero" {
				versions = []uint32{0}
			}
			for _, v := range versions {
				for _, raw := range []string{boost, "{"} {
					p, err := event.DecodeAccountState([]byte(raw), v)
					if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("version %d", v)) || !reflect.ValueOf(p).IsZero() {
						t.Fatalf("version %d: %v", v, err)
					}
				}
			}
		})
	}
	t.Run("presence/start", func(t *testing.T) {
		for _, id := range []string{"boost", "momentum"} {
			stateRoundTrip(t, stateExample(id, true, false))
		}
		refuseBoth(t, stateReplace(start, stateStart, "null"), "start")
		refuseBoth(t, stateReplace(boost, `"start":null`, `"start":`+stateStart), "start")
	})
	populated := stateWithReport(boost, "refused")
	populated = stateReplace(populated, `"kill_switch_engaged":false,"engagement_id":null`, `"kill_switch_engaged":true,"engagement_id":"engagement"`)
	populated = stateReplace(populated, `"closed":false,"settlement_result_id":null`, `"closed":true,"settlement_result_id":"result"`)
	t.Run("presence/change", func(t *testing.T) {
		for _, raw := range []string{boost, momentum} {
			stateRoundTrip(t, raw+" \n")
			raw = stateReplace(raw, `"quantity":1`, "\"quantity\":null")
			raw = stateReplace(raw, `"client_order_id":"a",`+"\n "+`"retired_count"`, `"client_order_id":null,"retired_count"`)
			stateRoundTrip(t, raw)
		}
		stateRoundTrip(t, stateReplace(momentum, stateRebalance, "null"))
		stateRoundTrip(t, populated)
	})
	t.Run("presence/quiet", func(t *testing.T) {
		for _, id := range []string{"boost", "momentum"} {
			stateRoundTrip(t, stateExample(id, false, true))
		}
	})
	for _, name := range []string{"presence/omit", "presence/null", "strict/type", "strict/duplicate", "strict/case", "strict/unknown", "values/blankID", "values/scale"} {
		t.Run(name, func(t *testing.T) {
			testedBlanks := make(map[string]bool)
			for _, raw := range []string{start, stateExample("momentum", true, false), boost, momentum, populated, stateExample("momentum", false, true)} {
				stateWireCases(t, raw, stateSpans(raw), name, testedBlanks)
			}
			if name == "values/blankID" {
				for _, path := range []string{"standing[0].engagement_id", "pending_cash[0].settlement_result_id", "report.refusal_decision_id"} {
					if !testedBlanks[path] {
						t.Errorf("blank reference untested at %s", path)
					}
				}
			}
		})
	}
	t.Run("values/enum", func(t *testing.T) { stateEnumTests(t, boost, momentum, start) })
	t.Run("strict/syntax", func(t *testing.T) {
		for _, bad := range []string{"", "{", boost[:len(boost)-1], `{"orders":[}`, `{"account_id":,}`} {
			refuseState(t, bad, "")
		}
	})
	t.Run("strict/trailing", func(t *testing.T) {
		for _, tail := range []string{" {}", "]", "x"} {
			refuseState(t, boost+tail, "")
		}
	})
	t.Run("strict/text", func(t *testing.T) {
		for _, id := range []string{"input", "prior"} {
			for _, bad := range []string{"\xff", `\ud800`, `\udfff`} {
				refuseState(t, stateReplace(boost, `"`+id+`"`, `"`+bad+`"`), "")
			}
		}
		p := stateFixture("boost")
		p.InputID = "\xff"
		if p.Validate() == nil {
			t.Fatal("invalid UTF-8 in identity")
		}
		p = stateFixture("boost")
		p.Book[0].FollowApproval.EarlierGroup.LogID = "\xff"
		if p.Validate() == nil {
			t.Fatal("invalid UTF-8 in evidence")
		}
	})
	t.Run("strict/unicode", func(t *testing.T) {
		for _, id := range []string{"input", "prior"} {
			for _, text := range []string{`\ud83d\ude80`, "�"} {
				stateRoundTrip(t, stateReplace(boost, `"`+id+`"`, `"`+text+`"`))
			}
		}
	})
	t.Run("values/unwritable", func(t *testing.T) {
		for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			p := stateFixture("momentum")
			p.Fills[0].Price = bad
			if p.Validate() == nil {
				t.Fatal("nonfinite price")
			}
		}
		p := stateFixture("momentum")
		p.Fills[0].FilledAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
		if p.Validate() == nil {
			t.Fatal("unwritable time")
		}
	})
	stateBranchTests(t, boost, momentum)
	stateOrderingTests(t, boost, momentum)
	stateIdentityTests(t, boost, start)
	stateValueTests(t, boost, momentum)
	stateConsistencyTests(t, boost, momentum)
	stateOpeningTests(t, boost, momentum)
	stateReplacementTests(t, boost, momentum)
	stateFillInputTests(t, boost)
	stateHistoryTests(t, boost)
	stateTimestampTests(t, boost, momentum)
}
