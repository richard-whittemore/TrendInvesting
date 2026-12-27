package event_test

import (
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
					if !strings.HasPrefix(raw[s.begin:s.end], `["`) || s.key == "rejected_order_ids" || s.key == "intervening_cashless_snapshot_ids" {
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
		raw := stateReplace(boost, stateFill, stateFill+","+stateReplace(stateFill, `"z"`, `"zz"`))
		raw = stateReplace(raw, stateBook, stateReplace(stateBook, "daily", "cumulative")+","+stateBook)
		stateRoundTrip(t, raw)
		stateRoundTrip(t, momentum)
	})
}

func stateIdentityTests(t *testing.T, boost, start string) {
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
	approval := func(disposition, id string) string {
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
	t.Run("approval/accepted", func(t *testing.T) {
		stateRoundTrip(t, start)
		refuseBoth(t, stateReplace(start, stateInitialStanding, stateReplace(stateInitialStanding, `"approval"`, `"other"`)), "standing[0].accepted_approval_id")
	})
	t.Run("approval/dry", func(t *testing.T) { stateRoundTrip(t, approval("dry", "null")) })
	t.Run("approval/unaccepted", func(t *testing.T) { stateRoundTrip(t, approval("required-approval-not-accepted", "null")) })
	t.Run("approval/blank", func(t *testing.T) {
		for _, v := range []string{"", " "} {
			refuseBoth(t, approval(v, "null"), "approval_disposition")
		}
	})
	t.Run("approval/unknown", func(t *testing.T) {
		for _, v := range []string{"DRY", "other"} {
			refuseBoth(t, approval(v, "null"), "approval_disposition")
		}
	})
	t.Run("approval/missingID", func(t *testing.T) {
		for _, id := range []string{"null", `""`, `" "`} {
			refuseBoth(t, approval("accepted", id), "accepted_approval_id")
		}
	})
	t.Run("approval/unexpectedID", func(t *testing.T) {
		for _, v := range []string{"dry", "required-approval-not-accepted"} {
			refuseBoth(t, approval(v, `"id"`), "accepted_approval_id")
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

func stateConsistencyTests(t *testing.T, boost, momentum string) {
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
		raw := strings.ReplaceAll(momentum, stateSettlement, "null")
		raw = strings.ReplaceAll(raw, `"cash-account"`, `"settled-cash"`)
		raw = stateReplace(raw, `"account_type":"cash"`, `"account_type":null`)
		raw = stateReplace(raw, `"total_less_unsettled":0`, `"total_less_unsettled":null`)
		raw = stateReplace(raw, `"smaller_cash":0`, `"smaller_cash":null`)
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
