package event_test

import (
	"slices"
	"strings"
	"testing"
)

func stateBranchTests(t *testing.T, boost, momentum string) {
	t.Run("branch/unknown", func(t *testing.T) { refuseBoth(t, stateReplace(boost, `"boost"`, `"other"`), "strategy_id") })
	for _, name := range []string{"missing", "null", "mixed", "opposite", "foreign"} {
		t.Run("branch/"+name, func(t *testing.T) {
			for _, b := range []struct{ raw, branch, other, id string }{{boost, stateBoost, stateMomentum, "boost"}, {momentum, stateMomentum, stateBoost, "momentum"}} {
				change := func(v string) string { return stateReplace(b.raw, b.branch, v) }
				switch name {
				case "missing":
					refuseBoth(t, change("{}"), "strategy")
				case "null":
					refuseState(t, change(`{"`+b.id+`":null}`), b.id)
					refuseState(t, change("null"), "strategy")
				case "mixed":
					refuseBoth(t, change(b.branch[:len(b.branch)-1]+","+b.other[1:]), "strategy")
				case "opposite":
					refuseBoth(t, change(b.other), "strategy")
				case "foreign":
					key := "latched"
					if b.id == "boost" {
						key = "rebalance"
					}
					for _, bad := range []string{"null", "[]"} {
						refuseState(t, change(b.branch[:len(b.branch)-2]+`,"`+key+`":`+bad+"}}"), key)
					}
				}
			}
			if name == "foreign" {
				for _, key := range []string{"cash_account", "releases"} {
					for _, bad := range []string{"null", "[]"} {
						refuseState(t, boost[:len(boost)-1]+`,"`+key+`":`+bad+"}", key)
					}
				}
			}
		})
	}
}

func stateOrderingTests(t *testing.T, boost, momentum string) {
	// The non-key change must leave the replacement valid in isolation.
	cases := []struct{ raw, key, entry, oldID, newID, oldFact, newFact string }{
		{boost, "orders", stateOrder, `"a"`, `"b"`, `"remaining_quantity":2`, `"remaining_quantity":1`},
		{boost, "working_sells", stateReserved, `"x"`, `"y"`, `"quantity":1`, `"quantity":2`},
		{boost, "fills", stateFill, `"z"`, `"zz"`, `"price":1.25`, `"price":1.5`},
		{boost, "standing", stateStanding, `"joint"`, `"other"`, `"degraded"`, `"halted"`},
		{boost, "sales", stateSale, `"x"`, `"y"`, "false", "true"},
		{boost, "book", stateBook, `"daily"`, `"gate"`, `"total_cash":0`, `"total_cash":1`},
		{boost, "pending_cash", statePending, `"recon"`, `"second"`, "-1", "-2"},
		{momentum, "releases", stateRelease, `"a"`, `"b"`, `"release"`, `"other"`},
		{momentum, "cash_account", stateCash, `"ira"`, `"other"`, `"cash"`, `"margin"`},
		{momentum, "outcomes", stateOutcome, `"done"`, `"second"`, "completed", "cleared"},
		{boost, "positions", statePosition, `"x"`, `"y"`, `"quantity":1`, `"quantity":2`},
		{boost, "scope_order_instruments", `{"order_id":"a","instrument_id":"x"}`, `"a"`, `"aa"`, `"x"`, `"y"`},
	}
	for _, name := range []string{"keyDuplicate", "keyConflict", "keyOrder"} {
		t.Run("values/"+name, func(t *testing.T) {
			for _, c := range cases {
				first, next := c.entry, c.entry
				switch name {
				case "keyConflict":
					next = stateReplace(c.entry, c.oldFact, c.newFact)
				case "keyOrder":
					if c.key == "standing" || c.key == "cash_account" {
						// A distinct second account already contradicts the root.
						next = stateReplace(c.entry, c.oldID, `"aaa"`)
					} else {
						first = stateReplace(c.entry, c.oldID, c.newID)
					}
				}
				refuseBoth(t, stateReplace(c.raw, c.entry, first+","+next), c.key+"[1]")
			}
		})
	}
	t.Run("values/saleKeyConflict", func(t *testing.T) {
		alarm := stateReplace(stateSale, "incident", "alarm")
		refuseBoth(t, stateReplace(boost, stateSale, alarm+","+stateSale), "sales[1]")
		later := stateReplace(alarm, `"x"`, `"y"`)
		stateRoundTrip(t, stateReplace(boost, stateSale, stateSale+","+later))
		refuseBoth(t, stateReplace(boost, stateSale, later+","+stateSale), "sales[1]")
		nextTag := stateReplace(alarm, `"a"`, `"b"`)
		stateRoundTrip(t, stateReplace(boost, stateSale, stateSale+","+nextTag))
		refuseBoth(t, stateReplace(boost, stateSale, nextTag+","+stateSale), "sales[1]")
	})
	for _, name := range []string{"setDuplicate", "setOrder"} {
		t.Run("values/"+name, func(t *testing.T) {
			for _, raw := range []string{boost, momentum} {
				for _, s := range stateSpans(raw) {
					if !strings.HasPrefix(raw[s.begin:s.end], `["`) || s.key == "rejected_order_ids" || s.key == "intervening_cashless_snapshot_ids" ||
						(name == "setOrder" && s.key == "undecided_order_ids") {
						continue
					}
					bad := `["a","a"]`
					if name == "setOrder" {
						bad = `["b","a"]`
					}
					refuseBoth(t, raw[:s.begin]+bad+raw[s.end:], s.path+"[1]")
				}
			}
		})
	}
	t.Run("values/orderedFacts", func(t *testing.T) {
		next := stateAt(stateFill, "fill_id", `"zz"`)
		next = stateAt(next, "input_id", `"other"`)
		next = stateAt(next, "input_sequence", "8")
		raw := stateReplace(boost, stateFill, stateFill+","+next)
		raw = stateReplace(raw, stateBook, stateReplace(stateBook, "daily", "cumulative")+","+stateBook)
		stateRoundTrip(t, raw)
		stateRoundTrip(t, momentum)
	})
}

func stateApproval(start, disposition, id string) string {
	opening := stateReplace(stateReplace(stateStart, `"accepted"`, `"`+disposition+`"`), `"approval"`, id)
	raw := stateReplace(start, stateStart, opening)
	if disposition != "accepted" {
		raw = stateReplace(raw, stateInitialStanding, stateReplace(stateInitialStanding, `"approval"`, "null"))
	}
	if disposition == "dry" {
		raw = stateReplace(raw, `"operator.run.approved"`, `"market.bar.completed"`)
	}
	return raw
}

func stateIdentityTests(t *testing.T, boost, start string) {
	t.Run("values/reconciliationID", func(t *testing.T) {
		const path = "pending_cash[0].reconciliation_id"
		t.Run("missing", func(t *testing.T) {
			refuseBoth(t, stateReplace(boost, `"reconciliation_id":"difference",`, ""), path)
		})
		t.Run("distinct", func(t *testing.T) {
			stateRoundTrip(t, boost)
			other := stateReplace(statePending, `"difference"`, `"other"`)
			refuseBoth(t, stateReplace(boost, statePending, statePending+","+other), "pending_cash[1]")
		})
	})
	t.Run("values/inputSequence", func(t *testing.T) {
		refuseBoth(t, stateReplace(boost, `"input_sequence":9`, `"input_sequence":0`), "input_sequence")
		refuseBoth(t, stateReplace(boost, `"input_sequence":7`, `"input_sequence":0`), "fills[0].input_sequence")
	})
	t.Run("values/groupIdentity", func(t *testing.T) {
		raw := stateReplace(boost, stateOrigin, stateReplace(stateOrigin, "prior", "other"))
		stateRoundTrip(t, raw)
	})
	t.Run("values/incompleteLink", func(t *testing.T) {
		for _, key := range []string{"approval_link", "earlier_group"} {
			for _, s := range stateSpans(stateOrigin) {
				if s.key == key {
					refuseState(t, stateReplace(boost, stateOrigin, stateOrigin[:s.begin]+"null"+stateOrigin[s.end:]), key)
				}
			}
		}
	})
	for _, tc := range []struct {
		name, key, value string
		bad              []string
	}{
		{"previousLog", "previous_log", "old.log", []string{"", " ", "a/b", `a\\b`, ".", ".."}},
		{"groupLogID", "log_id", "prior", []string{"", " "}},
		{"groupHashBlank", "record_hash", "sha256:" + strings.Repeat("b", 64), []string{"", " "}},
	} {
		t.Run("values/"+tc.name, func(t *testing.T) {
			for _, bad := range tc.bad {
				refuseBoth(t, stateReplace(boost, `"`+tc.value+`"`, `"`+bad+`"`), tc.key)
			}
		})
	}
	t.Run("values/groupSequence", func(t *testing.T) {
		refuseBoth(t, stateReplace(boost, `"commit_sequence":7`, `"commit_sequence":0`), "commit_sequence")
	})
	for _, tc := range []struct{ name, key, digit string }{{"groupHashFormat", "record_hash", "b"}, {"finalHash", "previous_log_final_hash", "a"}} {
		t.Run("values/"+tc.name, func(t *testing.T) {
			hex := strings.Repeat(tc.digit, 64)
			for _, bad := range []string{"", " ", "sha1:" + hex, "sha256:" + hex[1:], "sha256:" + strings.ToUpper(hex), "sha256:g" + hex[1:]} {
				refuseBoth(t, stateReplace(boost, "sha256:"+hex, bad), tc.key)
			}
		})
	}
	t.Run("approval/accepted", func(t *testing.T) {
		stateRoundTrip(t, start)
		refuseBoth(t, stateReplace(start, stateInitialStanding, stateReplace(stateInitialStanding, `"approval"`, `"other"`)), "standing[0].accepted_approval_id")
	})
	t.Run("approval/dry", func(t *testing.T) { stateRoundTrip(t, stateApproval(start, "dry", "null")) })
	t.Run("approval/unaccepted", func(t *testing.T) { stateRoundTrip(t, stateApproval(start, "required-approval-not-accepted", "null")) })
	t.Run("approval/blank", func(t *testing.T) {
		for _, v := range []string{"", " "} {
			refuseBoth(t, stateApproval(start, v, "null"), "approval_disposition")
		}
	})
	t.Run("approval/unknown", func(t *testing.T) {
		for _, v := range []string{"DRY", "other"} {
			refuseBoth(t, stateApproval(start, v, "null"), "approval_disposition")
		}
	})
	t.Run("approval/missingID", func(t *testing.T) {
		for _, id := range []string{"null", `""`, `" "`} {
			refuseBoth(t, stateApproval(start, "accepted", id), "accepted_approval_id")
		}
	})
	t.Run("approval/unexpectedID", func(t *testing.T) {
		for _, v := range []string{"dry", "required-approval-not-accepted"} {
			refuseBoth(t, stateApproval(start, v, `"id"`), "accepted_approval_id")
		}
	})
}

func stateValueTests(t *testing.T, boost, momentum string) {
	scale := func(s string) string {
		return strings.ReplaceAll(momentum, `"quantity_scale":0`, `"quantity_scale":`+s)
	}
	t.Run("values/whole", func(t *testing.T) { stateRoundTrip(t, boost); stateRoundTrip(t, scale("0")) })
	t.Run("values/fractional", func(t *testing.T) { stateRoundTrip(t, scale("10000")) })
	for _, tc := range []struct{ name, entry, quantity, path string }{{"releaseQuantity", stateOrder, "3", "orders[0].quantity"}, {"fillQuantity", stateFill, "1", "fills[0].quantity"}} {
		t.Run("values/"+tc.name, func(t *testing.T) {
			for _, s := range []string{"0", "10000"} {
				entry := stateReplace(tc.entry, `"quantity_scale":0`, `"quantity_scale":`+s)
				stateRoundTrip(t, stateReplace(boost, tc.entry, entry))
				for _, q := range []string{"0", "-1"} {
					bad := stateReplace(entry, `"quantity":`+tc.quantity, `"quantity":`+q)
					refuseBoth(t, stateReplace(boost, tc.entry, bad), tc.path)
				}
			}
		})
	}
}

func stateOtherCashRule(momentum, rule, accountType string) string {
	raw := strings.ReplaceAll(momentum, stateSettlement, "null")
	raw = strings.ReplaceAll(raw, `"cash-account"`, `"`+rule+`"`)
	raw = stateReplace(raw, `"account_type":"cash"`, `"account_type":`+accountType)
	raw = stateReplace(raw, `"total_less_unsettled":0`, `"total_less_unsettled":null`)
	raw = stateReplace(raw, `"smaller_cash":0`, `"smaller_cash":null`)
	return raw
}

func stateConsistencyTests(t *testing.T, boost, momentum string) {
	t.Run("values/cashRuleAgreement", func(t *testing.T) {
		const rule = "strategy.momentum.buy_budget.cash_rule"
		refuseBoth(t, stateAt(momentum, "cash_account[0]", stateInitialCash), rule)
		total := stateOtherCashRule(momentum, "total-cash", `"margin"`)
		total = stateAt(total, "strategy.momentum.buy_budget.skip_reason", "null")
		stateRoundTrip(t, total)
		refuseBoth(t, stateAt(total, "cash_account[0]", stateCash), rule)
		refuseBoth(t, stateAt(total, "cash_account[0].cash_rule", `"settled-cash"`), rule)
	})
	t.Run("presence/report", func(t *testing.T) {
		refuseBoth(t, stateReplace(boost, stateReport, "null"), "report")
		refuseBoth(t, stateReplace(boost, "execution.fill", "market.bar.completed"), "report")
	})
	t.Run("presence/conditional", func(t *testing.T) {
		for _, tc := range []struct{ raw, old, next, path string }{
			{boost, `"repeated"`, `"applied"`, "original_input_id"},
			{boost, `"original"`, "null", "original_input_id"},
			{boost, `"refusal_decision_id":null`, `"refusal_decision_id":"mark"`, "refusal_decision_id"},
			{boost, `"released"`, `"committed"`, "releasing_input_id"},
			{boost, `"closed":false`, `"closed":true`, "settlement_result_id"},
			{boost, `"total_cash_read":true`, `"total_cash_read":false`, "total_cash"},
			{momentum, `"carried":true`, `"carried":false`, "follow_approval"},
			{momentum, stateSettlement, "null", "settlement"},
			{momentum, stateCash, stateReplace(stateCash, stateSettlement, "null"), "cash_account[0].settlement"},
			{momentum, `"total_less_unsettled":0`, `"total_less_unsettled":null`, "total_less_unsettled"},
			{momentum, `"smaller_cash":0`, `"smaller_cash":null`, "smaller_cash"},
			{momentum, `"cash-account"`, `"total-cash"`, "settlement"},
			{momentum, `"window_days":7`, `"window_days":1`, "window_days"},
			{boost, `"price":1.25`, `"price":0`, "price"},
			{boost, `"commission":0`, `"commission":-1`, "commission"},
			{boost, `"limit_price":1.25`, `"limit_price":0`, "limit_price"},
			{boost, `"remaining_quantity":2`, `"remaining_quantity":-1`, "remaining_quantity"},
			{boost, `"filled_quantity":1`, `"filled_quantity":-1`, "filled_quantity"},
			{boost, `"quantity":1`, `"quantity":-1`, "working_sells[0].quantity"},
			{boost, `"original_sequence":7`, `"original_sequence":0`, "original_sequence"},
		} {
			refuseBoth(t, stateReplace(tc.raw, tc.old, tc.next), tc.path)
		}
		refuseState(t, stateReplace(boost, `"2000-01-02T00:00:00Z"`, `"bad"`), "ended_at")
		p := stateFixture("boost")
		p.Orders = nil
		if p.Validate() == nil {
			t.Fatal("typed nil orders")
		}
		p = stateFixture("boost")
		p.Releases = stateFixture("momentum").Releases
		if p.Validate() == nil {
			t.Fatal("typed foreign releases")
		}
		for _, k := range []string{"releases", "cash_account"} {
			for _, s := range stateSpans(momentum) {
				if s.key == k {
					refuseBoth(t, momentum[:s.begin]+"null"+momentum[s.end:], k)
				}
			}
		}
	})
}

// A full start can precede any reading. Unknown amounts must survive without
// becoming either zero proceeds or an empty position claimed by the gate
// (ADR 0030 §2).
func stateOpeningTests(t *testing.T, boost, momentum string) {
	t.Run("presence/beforeReading", func(t *testing.T) {
		const unread = `{"unsettled_proceeds_cents":null,"snapshot_as_of":null,"window_days":7,"fill_ids":[]}`
		cash := stateReplace(stateCash, stateSettlement, unread)
		stateRoundTrip(t, stateReplace(momentum, stateCash, cash))
		refuseBoth(t, stateReplace(momentum, stateCash, stateReplace(cash, `"unsettled_proceeds_cents":null`, `"unsettled_proceeds_cents":0`)), "snapshot_as_of")
	})
	t.Run("presence/otherRules", func(t *testing.T) {
		raw := stateOtherCashRule(momentum, "settled-cash", "null")
		refuseBoth(t, raw, "skip_reason")
		stateRoundTrip(t, stateReplace(raw, `"skip_reason":"negative-cash"`, `"skip_reason":null`))
	})
	t.Run("values/account", func(t *testing.T) {
		for _, raw := range []string{boost, momentum} {
			for _, s := range stateSpans(raw) {
				if s.key == "account_id" && s.path != "account_id" {
					refuseBoth(t, raw[:s.begin]+`"other"`+raw[s.end:], s.path)
				}
			}
		}
	})
	t.Run("presence/source", func(t *testing.T) {
		refuseBoth(t, stateReplace(boost, `"source_id":"source"`, `"source_id":null`), "source_id")
		refuseBoth(t, stateReplace(boost, `"source_sequence":7`, `"source_sequence":null`), "source_sequence")
		refuseBoth(t, stateReplace(momentum, `"working_order_ids":["a","b"]`, `"working_order_ids":[]`), "working_order_ids")
	})
}

// Keep v1's accepted literals independent of the validator (ADR 0030 §§2, 4).
func stateEnumTests(t *testing.T, boost, momentum, start string) {
	vocabulary := map[string]string{
		"strategy_id":                                  "boost momentum",
		"start.approval_disposition":                   "dry accepted required-approval-not-accepted",
		"report.outcome":                               "applied repeated refused",
		"orders[0].side":                               "buy sell",
		"orders[0].mode":                               "dry-run paper live",
		"orders[0].end.status":                         "filled canceled invalid retired cleared",
		"orders[0].delivery":                           "committed released",
		"fills[0].side":                                "buy sell",
		"standing[0].state":                            "normal degraded halted",
		"standing[0].margin_level":                     "clear warning urgent",
		"sales[0].tag_kind":                            "incident switch-engagement alarm",
		"sales[0].trigger":                             "exit margin-urgent",
		"sales[0].evidence[0].kind":                    "plan withhold lapse retirement approval",
		"strategy.momentum.rebalance.phase":            "sells-working buys-working",
		"strategy.momentum.rebalance.no_buys.reason":   "cash-account-sold negative-cash sell-retired",
		"strategy.momentum.outcomes[0].outcome":        "completed cleared",
		"strategy.momentum.outcomes[0].no_buys.reason": "cash-account-sold negative-cash sell-retired",
		"strategy.momentum.buy_budget.cash_rule":       "cash-account settled-cash total-cash",
		"strategy.momentum.buy_budget.skip_reason":     "negative-cash cash-account-sold",
		"cash_account[0].account_type":                 "cash margin",
		"cash_account[0].cash_rule":                    "cash-account settled-cash total-cash",
		"book[0].basis":                                "gate daily cumulative",
	}
	checkStateEnumTags(t, vocabulary)
	seen := make(map[string]bool)
	for _, raw := range stateEnumExamples(boost, momentum, start) {
		stateRoundTrip(t, raw)
		for _, s := range stateSpans(raw) {
			allowed, ok := vocabulary[s.path]
			if !ok || raw[s.begin:s.end] == "null" {
				continue
			}
			value := strings.Trim(raw[s.begin:s.end], `"`)
			if !slices.Contains(strings.Fields(allowed), value) {
				t.Fatalf("unexpected %s at %s", value, s.path)
			}
			if !seen[s.path] {
				for _, bad := range []string{"other", strings.ToUpper(value), "pending", "applied", "completed", "sell-retired"} {
					if !slices.Contains(strings.Fields(allowed), bad) {
						refuseBoth(t, raw[:s.begin]+`"`+bad+`"`+raw[s.end:], s.path)
					}
				}
				seen[s.path] = true
			}
			seen[s.path+"="+value] = true
		}
	}
	for path, allowed := range vocabulary {
		for _, value := range strings.Fields(allowed) {
			if !seen[path+"="+value] {
				t.Errorf("missing valid control for %s=%s", path, value)
			}
		}
	}
}

func stateEnumExamples(boost, momentum, start string) []string {
	examples := []string{
		boost, momentum, start,
		stateApproval(start, "dry", "null"),
		stateApproval(start, "required-approval-not-accepted", "null"),
		stateAppliedFill(boost),
		stateWithReport(boost, "refused"),
		strings.ReplaceAll(boost, `"sell"`, `"buy"`),
		stateReplace(boost, `"paper","send":true`, `"dry-run","send":false`),
		stateReplace(boost, `"paper"`, `"live"`),
		stateReplace(boost, `"released","releasing_input_id":"next"`, `"committed","releasing_input_id":null`),
		stateReplace(boost, `"degraded"`, `"halted"`),
		stateReplace(boost, `"urgent"`, `"warning"`),
		stateReplace(boost, `"tag_kind":"incident"`, `"tag_kind":"switch-engagement"`),
		stateReplace(boost, `"tag_kind":"incident","instrument_id":"x","trigger":"exit"`, `"tag_kind":"alarm","instrument_id":"x","trigger":"margin-urgent"`),
		stateReplace(boost, `"daily"`, `"gate"`),
		stateReplace(momentum, "sells-working", "buys-working"),
		stateReplace(momentum, "completed", "cleared"),
		stateReplace(momentum, `"skip_reason":"negative-cash"`, `"skip_reason":"cash-account-sold"`),
	}
	for _, status := range []string{"filled", "invalid", "retired", "cleared"} {
		raw := stateReplace(boost, "canceled", status)
		if status == "filled" {
			raw = stateReplace(raw, `"filled_quantity":1,"remaining_quantity":2`, `"filled_quantity":3,"remaining_quantity":0`)
		}
		examples = append(examples, raw)
	}
	for _, kind := range []string{"withhold", "lapse", "retirement", "approval"} {
		examples = append(examples, stateReplace(boost, `"kind":"plan"`, `"kind":"`+kind+`"`))
	}
	for _, reason := range []string{"negative-cash", "sell-retired"} {
		examples = append(examples, strings.ReplaceAll(momentum, "cash-account-sold", reason))
	}
	for _, rule := range []string{"settled-cash", "total-cash"} {
		raw := stateOtherCashRule(momentum, rule, `"margin"`)
		examples = append(examples, stateReplace(raw, `"skip_reason":"negative-cash"`, `"skip_reason":null`))
	}
	return examples
}

func stateAt(raw, path, value string) string {
	for _, s := range stateSpans(raw) {
		if s.path == path {
			return raw[:s.begin] + value + raw[s.end:]
		}
	}
	panic("missing fixture path " + path)
}

func stateReplacementTests(t *testing.T, boost, momentum string) {
	for _, strategy := range []string{"boost", "momentum"} {
		start := stateExample(strategy, true, false)
		for _, path := range []string{"standing", "book", "cash_account"} {
			if strategy == "boost" && path == "cash_account" {
				continue
			}
			t.Run("presence/completeStart/"+strategy+"/"+path, func(t *testing.T) {
				refuseBoth(t, stateAt(start, path, "[]"), path)
			})
		}
		t.Run("presence/completeStart/"+strategy+"/partialBook", func(t *testing.T) {
			refuseBoth(t, stateAt(start, "book", "["+stateInitialBook+"]"), "book")
		})
	}
	for _, tc := range []struct{ path, value, want string }{
		{"standing[0].kill_switch_engaged", "true", "engagement_id"},
		{"standing[0].broker_read_at", "null", "broker_read_at"},
		{"standing[0].broker_snapshot_id", "null", "broker_snapshot_id"},
		{"cash_account[0].settlement.unsettled_proceeds_cents", "-1", "unsettled_proceeds_cents"},
		{"strategy.momentum.buy_budget.settlement.unsettled_proceeds_cents", "-1", "unsettled_proceeds_cents"},
	} {
		t.Run("presence/conditional/"+tc.path, func(t *testing.T) {
			refuseBoth(t, stateAt(momentum, tc.path, tc.value), tc.want)
		})
	}
	for _, scale := range []string{"0", "10000"} {
		const maxQuantity = "9223372036854775807"
		order := stateAt(boost, "orders[0].quantity_scale", scale)
		bound := stateAt(order, "orders[0].quantity", maxQuantity)
		bound = stateAt(bound, "orders[0].filled_quantity", "9223372036854775806")
		t.Run("values/orderBounds/"+scale, func(t *testing.T) {
			stateRoundTrip(t, stateAt(bound, "orders[0].remaining_quantity", "1"))
			stateRoundTrip(t, stateAt(order, "orders[0].remaining_quantity", "0"))
		})
		for _, tc := range []struct{ name, raw, path string }{
			{"overfilled", stateAt(order, "orders[0].filled_quantity", "4"), "filled_quantity"},
			{"excessRemaining", stateAt(order, "orders[0].remaining_quantity", "4"), "remaining_quantity"},
			{"sum", stateAt(order, "orders[0].remaining_quantity", "3"), "remaining_quantity"},
			{"overflow", bound, "remaining_quantity"},
			{"filledEnd", stateAt(order, "orders[0].end.status", `"filled"`), "remaining_quantity"},
		} {
			t.Run("presence/conditional/"+scale+"/"+tc.name, func(t *testing.T) {
				refuseBoth(t, tc.raw, "orders[0]."+tc.path)
			})
		}
	}
}

func stateLocalFill() string {
	fill := stateAt(stateFill, "fill_id", `"a"`)
	fill = stateAt(fill, "input_id", `"second"`)
	return stateAt(fill, "input_sequence", "6")
}

func stateCurrentFill() string {
	fill := stateAt(stateFill, "input_sequence", "9")
	return stateAt(fill, "input_id", `"input"`)
}

func stateAppliedFill(boost string) string {
	return stateReplace(stateWithReport(boost, "applied"), stateFill, stateCurrentFill())
}

// stateReusedInputTests checks that one input cannot count two executions
// (ADR 0030 §2). Start with distinct fill IDs sharing both input fields.
func stateReusedInputTests(t *testing.T, raw, path string) {
	second := path + "[1]."
	for _, tc := range []struct{ name, raw, field string }{
		{"sameInput", raw, "input_id"},
		{"sameSequence", stateAt(raw, second+"input_id", `"other"`), "input_sequence"},
		{"sameID", stateAt(raw, second+"input_sequence", "5"), "input_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refuseBoth(t, tc.raw, second+tc.field)
		})
	}
}

func stateFillInputTests(t *testing.T, boost string) {
	applied := stateWithReport(boost, "applied")
	current := stateAppliedFill(boost)
	t.Run("values/fillInput/applied", func(t *testing.T) {
		stateRoundTrip(t, current)
		stateRoundTrip(t, stateAt(current, "report.execution_id", "null"))
		earlier := stateLocalFill()
		stateRoundTrip(t, stateAt(current, "fills", "["+earlier+","+stateCurrentFill()+"]"))
	})
	t.Run("values/fillInput/empty", func(t *testing.T) {
		refuseBoth(t, stateAt(current, "fills", "[]"), "fills")
	})
	t.Run("values/fillInput/earlierOnly", func(t *testing.T) {
		refuseBoth(t, applied, "fills")
	})
	t.Run("values/fillInput/executionMismatch", func(t *testing.T) {
		refuseBoth(t, stateAt(current, "report.execution_id", `"other"`), "fills[0].fill_id")
	})
	t.Run("values/fillInput/twoCurrent", func(t *testing.T) {
		raw := stateAt(current, "report.execution_id", "null")
		first := stateAt(stateCurrentFill(), "fill_id", `"b"`)
		refuseBoth(t, stateAt(raw, "fills", "["+first+","+stateCurrentFill()+"]"), "fills[1].input_id")
	})
	t.Run("values/fillInput/twoEarlier", func(t *testing.T) {
		raw := strings.ReplaceAll(boost, stateHistory, "[]")
		first := stateLocalFill()
		second := stateAt(first, "fill_id", `"b"`)
		stateReusedInputTests(t, stateAt(raw, "fills", "["+first+","+second+"]"), "fills")
	})
	for _, tc := range []struct{ name, raw, path string }{
		{"future", stateAt(applied, "fills[0].input_sequence", "10"), "input_sequence"},
		{"otherID", stateAt(applied, "fills[0].input_sequence", "9"), "input_id"},
		{"otherSequence", stateAt(applied, "fills[0].input_id", `"input"`), "input_sequence"},
		{"repeated", stateAt(current, "report", stateReport), "input_id"},
		{"refused", stateAt(current, "report", stateWithReport(stateReport, "refused")), "input_id"},
		{"noReport", stateAt(stateAt(current, "report", "null"), "input_type", `"market.bar.completed"`), "input_id"},
		{"lifecycle", stateAt(current, "input_type", `"execution.order.lifecycle"`), "input_id"},
	} {
		t.Run("values/fillInput/"+tc.name, func(t *testing.T) {
			refuseBoth(t, tc.raw, "fills[0]."+tc.path)
		})
	}
}

// Across all book bases, each log binds a fill to one input and vice versa
// even if the record omits the unchanged fill (ADR 0030 §2).
func stateAcrossHistoryTests(t *testing.T, boost string) {
	const window = "book[0].window_fills[1]"
	t.Run("identical", func(t *testing.T) {
		stateRoundTrip(t, boost)
	})
	t.Run("sameInput", func(t *testing.T) {
		refuseBoth(t, stateAt(boost, window+".fill_id", `"q"`), window+".input_id")
	})
	t.Run("sameFill", func(t *testing.T) {
		raw := stateAt(boost, window+".input_id", `"third"`)
		refuseBoth(t, stateAt(raw, window+".input_sequence", "5"), window+".input_id")
	})
	t.Run("sameFillDifferentSequence", func(t *testing.T) {
		refuseBoth(t, stateAt(boost, window+".input_sequence", "5"), window+".input_sequence")
	})
	const gate = "book[1].window_fills"
	twoBases := stateAt(boost, "book", "["+stateBook+","+stateInitialBook+"]")
	other := stateAt(stateLocalFillRef, "fill_id", `"q"`)
	twoBases = stateAt(twoBases, gate, "["+other+"]")
	t.Run("otherBasis/sameSequence", func(t *testing.T) {
		refuseBoth(t, stateAt(twoBases, gate+"[0].input_id", `"third"`), gate+"[0].input_sequence")
	})
	t.Run("otherBasis/sameID", func(t *testing.T) {
		refuseBoth(t, stateAt(twoBases, gate+"[0].input_sequence", "5"), gate+"[0].input_id")
	})
	t.Run("priorSameLog", func(t *testing.T) {
		const path = "book[0].window_fills[0]"
		refuseBoth(t, stateAt(boost, path+".fill_id", `"q"`), path+".input_id")
	})
	t.Run("differentPriorLogs", func(t *testing.T) {
		const path = "book[0].window_fills[0]"
		raw := stateAt(boost, path+".fill_id", `"q"`)
		stateRoundTrip(t, stateAt(raw, path+".follow_approval.earlier_group.log_id", `"other"`))
	})
	t.Run("priorSameFill", func(t *testing.T) {
		const path = "book[0].window_fills[0].input_id"
		refuseBoth(t, stateAt(boost, path, `"other"`), path)
	})
}

// ADR 0030 §§2, 4 keep application order and scope identities to their run.
func stateHistoryTests(t *testing.T, boost string) {
	t.Run("values/fillReference/acrossHistories", func(t *testing.T) {
		stateAcrossHistoryTests(t, boost)
	})
	first := stateLocalFill()
	last := stateAt(stateFill, "input_sequence", "8")
	// Isolate each history so changing a prior input in distinctRuns
	// leaves no conflicting copy in the other history (ADR 0030 §2).
	emptyHistories := strings.ReplaceAll(boost, stateHistory, "[]")
	twoFills := stateAt(emptyHistories, "fills", "["+first+","+last+"]")
	for _, path := range []string{"book[0].window_fills", "book[0].fills_through_basis"} {
		history := func(first, second string) string {
			return stateAt(emptyHistories, path, "["+first+","+second+"]")
		}
		prior, local := statePriorFillRef, stateLocalFillRef
		other := stateAt(local, "fill_id", `"q"`)
		t.Run("values/fillReference/"+path+"/prior/twoUnlisted", func(t *testing.T) {
			stateReusedInputTests(t, history(prior, stateAt(prior, "fill_id", `"q"`)), path)
		})
		t.Run("values/fillReference/"+path+"/local/twoUnlisted", func(t *testing.T) {
			stateReusedInputTests(t, history(local, other), path)
			distinct := stateAt(stateAt(other, "input_id", `"other"`), "input_sequence", "5")
			stateRoundTrip(t, history(local, distinct))
		})
		t.Run("values/fillReference/"+path+"/prior/unlistedSameInput", func(t *testing.T) {
			stateRoundTrip(t, history(local, stateAt(other, "follow_approval", stateOrigin)))
		})
		current := stateAt(stateAt(local, "input_sequence", "9"), "input_id", `"input"`)
		matching := stateAt(current, "fill_id", `"z"`)
		t.Run("values/fillReference/"+path+"/local/current", func(t *testing.T) {
			stateRoundTrip(t, stateAt(stateAppliedFill(boost), path, "["+matching+"]"))
		})
		earlier := stateAt(stateAt(local, "fill_id", `"z"`), "input_sequence", "7")
		original := stateAt(earlier, "input_id", `"original"`)
		t.Run("values/fillReference/"+path+"/local/appliedAsEarlier", func(t *testing.T) {
			refuseBoth(t, stateAt(stateAppliedFill(boost), path, "["+earlier+"]"), path+"[0].input_id")
		})
		t.Run("values/fillReference/"+path+"/local/fillInputID", func(t *testing.T) {
			refuseBoth(t, history(prior, earlier), path+"[1].input_id")
		})
		t.Run("values/fillReference/"+path+"/local/fillInputSequence", func(t *testing.T) {
			refuseBoth(t, history(prior, stateAt(original, "input_sequence", "8")), path+"[1].input_sequence")
		})
		lastRef := stateAt(original, "input_sequence", "8")
		for _, tc := range []struct{ name, ref string }{{"first", local}, {"last", lastRef}} {
			t.Run("values/fillReference/"+path+"/local/fillInputID/"+tc.name, func(t *testing.T) {
				wrong := stateAt(tc.ref, "input_id", `"other"`)
				refuseBoth(t, stateAt(twoFills, path, "["+wrong+"]"), path+"[0].input_id")
			})
		}
		otherFill := stateAt(twoFills, path, "["+local+","+stateAt(lastRef, "fill_id", `"q"`)+"]")
		t.Run("values/fillReference/"+path+"/local/reusedInput", func(t *testing.T) {
			refuseBoth(t, otherFill, path+"[1].fill_id")
		})
		reusedSequence := stateAt(otherFill, path+"[1].input_id", `"other"`)
		t.Run("values/fillReference/"+path+"/local/reusedSequenceDifferentInput", func(t *testing.T) {
			refuseBoth(t, reusedSequence, path+"[1].fill_id")
		})
		t.Run("values/fillReference/"+path+"/prior/reusedSequenceDifferentInput", func(t *testing.T) {
			stateRoundTrip(t, stateAt(reusedSequence, path+"[1].follow_approval", stateOrigin))
		})
		differentSequence := stateAt(otherFill, path+"[1].input_sequence", "5")
		t.Run("values/fillReference/"+path+"/local/reusedInputDifferentSequence", func(t *testing.T) {
			refuseBoth(t, differentSequence, path+"[1].fill_id")
		})
		t.Run("values/fillReference/"+path+"/prior/sameInput", func(t *testing.T) {
			stateRoundTrip(t, stateAt(otherFill, path+"[1].follow_approval", stateOrigin))
		})
		t.Run("values/fillReference/"+path+"/local/unchanged", func(t *testing.T) {
			stateRoundTrip(t, stateAt(differentSequence, path+"[1].input_id", `"other"`))
		})
		for _, tc := range []struct{ name, raw, ref string }{
			{"marketBar", stateAt(stateAt(boost, "report", "null"), "input_type", `"market.bar.completed"`), matching},
			{"refused", stateWithReport(boost, "refused"), matching},
			{"repeated", boost, matching},
			{"executionMismatch", stateAppliedFill(boost), stateAt(current, "fill_id", `"q"`)},
		} {
			t.Run("values/fillReference/"+path+"/local/"+tc.name, func(t *testing.T) {
				refuseBoth(t, stateAt(tc.raw, path, "["+tc.ref+"]"), path+"[0].fill_id")
			})
		}
		for _, tc := range []struct{ name, ref, field string }{
			{"future", stateAt(local, "input_sequence", "10"), "input_sequence"},
			{"otherID", stateAt(local, "input_sequence", "9"), "input_id"},
			{"otherSequence", stateAt(local, "input_id", `"input"`), "input_sequence"},
		} {
			t.Run("values/fillReference/"+path+"/local/"+tc.name, func(t *testing.T) {
				refuseBoth(t, history(prior, tc.ref), path+"[1]."+tc.field)
			})
		}
		for _, source := range []struct{ name, ref string }{{"prior", prior}, {"local", local}} {
			ref := source.ref
			t.Run("values/fillReference/"+path+"/"+source.name+"/duplicate", func(t *testing.T) {
				refuseBoth(t, history(ref, ref), path+"[1]")
			})
			t.Run("values/fillReference/"+path+"/"+source.name+"/conflict", func(t *testing.T) {
				other := stateAt(ref, "input_id", `"other"`)
				other = stateAt(other, "input_sequence", "8")
				refuseBoth(t, history(ref, other), path+"[1]")
			})
		}
		t.Run("values/fillReference/"+path+"/distinctRuns", func(t *testing.T) {
			stateRoundTrip(t, history(stateAt(prior, "input_id", `"input"`), local))
			stateRoundTrip(t, history(stateAt(prior, "input_sequence", "10"), local))
			stateRoundTrip(t, history(stateAt(prior, "input_sequence", "9"), local))
			stateRoundTrip(t, history(prior, stateReplace(prior, "prior", "other")))
			stateRoundTrip(t, history(prior, original))
		})
	}
	t.Run("values/undecidedReleaseOrder", func(t *testing.T) {
		const ids = "strategy.boost.undecided_order_ids"
		raw := stateAt(boost, ids, `["z","a"]`)
		raw = stateAt(raw, "strategy.boost.rejected_order_ids", `["m"]`)
		raw = stateAt(raw, "strategy.boost.rejection_count", "1")
		raw = stateAt(raw, "strategy.boost.buy_stop", "false")
		raw = stateWithReport(raw, "applied")
		raw = stateAt(raw, "input_type", `"execution.order.lifecycle"`)
		raw = stateAt(raw, "fills", "[]")
		raw = stateAt(raw, "report.execution_id", "null")
		raw = stateAt(raw, "report.client_order_ids", `["m"]`)
		stateRoundTrip(t, raw)
		refuseBoth(t, stateAt(raw, ids, `["z","a","z"]`), ids+"[2]")
		// A late acceptance of z leaves the intervening rejection of m (ADR 0030 §§2, 4).
		later := stateAt(raw, ids, `["a"]`)
		later = stateAt(later, "report.client_order_ids", `["z"]`)
		later = stateAt(later, "previous_state_id", `"account-state:9"`)
		later = stateAt(later, "input_sequence", "11")
		later = stateAt(later, "input_id", `"late-acceptance"`)
		stateRoundTrip(t, later)
	})
}

func stateTimestampTests(t *testing.T, boost, momentum string) {
	const (
		zero     = `"0001-01-01T00:00:00Z"`
		fraction = `"2000-01-01T01:02:03.123456789-05:00"`
		decision = "strategy.momentum.rebalance.decision_time"
	)
	for _, path := range []string{
		"orders[0].end.ended_at", "orders[0].first_acknowledgement.at", decision,
		"standing[0].broker_read_at", "sales[0].waiting.alarm_time", "book[0].cutoff",
		"strategy.momentum.buy_budget.cutoff", "strategy.momentum.buy_budget.settlement.snapshot_as_of",
		"cash_account[0].settlement.snapshot_as_of", "fills[0].filled_at",
	} {
		t.Run("values/requiredTime/"+path, func(t *testing.T) {
			raw := momentum
			if path == "fills[0].filled_at" {
				raw = boost
			}
			refuseBoth(t, stateAt(raw, path, zero), path)
		})
		t.Run("values/precision/"+path, func(t *testing.T) {
			raw := stateAt(momentum, path, fraction)
			switch path {
			case "orders[0].end.ended_at", "orders[0].first_acknowledgement.at", decision:
				stateRoundTrip(t, raw)
			default:
				refuseBoth(t, raw, path)
			}
		})
	}
	t.Run("values/unknownFillTime", func(t *testing.T) {
		const budget = "strategy.momentum.buy_budget"
		for _, rule := range []string{"cash-account", "settled-cash", "total-cash"} {
			raw := stateAt(momentum, "fills[0].filled_at", zero)
			if rule != "cash-account" {
				raw = stateOtherCashRule(raw, rule, `"margin"`)
				raw = stateAt(raw, budget+".skip_reason", "null")
			}
			for _, tc := range []struct{ name, raw string }{
				{"both", raw},
				{"budget", stateAt(raw, "cash_account", "[]")},
				{"account", stateAt(raw, budget, "null")},
				{"neither", stateAt(stateAt(raw, "cash_account", "[]"), budget, "null")},
			} {
				t.Run(rule+"/"+tc.name, func(t *testing.T) {
					stateRoundTrip(t, tc.raw)
				})
			}
		}
	})
	t.Run("values/approvalCutoff", func(t *testing.T) {
		raw := stateAt(momentum, "book[0].snapshot_id", "null")
		raw = stateAt(raw, "book[0].reconciliation_input_id", "null")
		stateRoundTrip(t, stateAt(raw, "book[0].cutoff", fraction))
	})
	for _, bad := range []string{"00:00:00+00:60", "00:00:00-24:00", "0:00:00Z", "00:00:00.1234567891Z", "00:00:00,1Z", "25:00:00Z"} {
		t.Run("strict/timestamp/"+bad, func(t *testing.T) {
			refuseState(t, stateAt(momentum, decision, `"2000-01-01T`+bad+`"`), decision)
		})
	}
}
