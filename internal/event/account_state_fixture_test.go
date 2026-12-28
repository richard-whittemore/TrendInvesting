package event_test

import (
	"encoding/json"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// These synthetic JSON examples inventory the v1 fields independently of the
// Go types (ADR 0030 §2). They exercise the format, not a replay of a trade.
const (
	stateStart  = `{"configuration_input_id":"config","approval_disposition":"accepted","accepted_approval_id":"approval"}`
	stateOrigin = `{"approval_link":{"previous_log":"old.log","previous_log_final_hash":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
 "earlier_group":{"log_id":"prior","commit_sequence":7,"record_hash":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}`
	stateReport = `{"outcome":"repeated","client_order_ids":["a","b"],"execution_id":"z","original_input_id":"original","refusal_decision_id":null,
 "possible_venue_order_ids":["a","b"],"all_earlier_releases":false}`
	stateOrder = `{"client_order_id":"a","release_decision_id":"release","causing_input_id":"cause","tag":"tag","account_id":"joint","instrument_id":"x",
 "side":"sell","quantity":3,"quantity_scale":0,"limit_price":1.25,"mode":"paper","send":true,"filled_quantity":1,"remaining_quantity":2,
 "end":{"cause_id":"report","status":"canceled","ended_at":"2000-01-02T00:00:00Z"},
 "delivery":"released","releasing_input_id":"next","first_acknowledgement":{"input_id":"ack","at":"2000-01-01T00:00:00Z"},
 "venue_id":"venue","possible_naming_input_ids":["a","b"],"owner_clearance_id":"clear","retirement_input_id":"retire","synthetic_end_id":"end"}`
	stateReserved = `{"instrument_id":"x","quantity":1,"quantity_scale":0,"listing_ids":["l","m"],"client_order_ids":["a","b"],"snapshot_id":"reading"}`
	stateFill     = `{"account_id":"joint","fill_id":"z","input_id":"original","input_sequence":7,"client_order_id":"a","instrument_id":"x","side":"sell",
 "quantity":1,"quantity_scale":0,"price":1.25,"commission":0,"filled_at":"2000-01-01T00:00:00Z","booked_value_cents":125,"booked_commission_cents":0}`
	stateStanding = `{"account_id":"joint","accepted_approval_id":"approval","state":"degraded","incident_id":"incident","state_record_id":"state",
 "scope_instrument_ids":["x","y"],"scope_cash_components":["a","b"],"scope_order_ids":["a","b"],
 "scope_order_instruments":[{"order_id":"a","instrument_id":"x"},{"order_id":"b","instrument_id":"y"}],"orders_unknown":false,
 "kill_switch_engaged":false,"engagement_id":null,"kill_switch_input_id":"switch",
 "margin_level":"urgent","alarm_id":"alarm","margin_record_id":"margin","broker_snapshot_id":"reading","broker_read_at":"2000-01-01T00:00:00Z"}`
	stateSale = `{"tag_id":"a","tag_kind":"incident","instrument_id":"x","trigger":"exit","attempted":false,"attempt_number":1,"client_order_id":"a",
 "retired_count":0,"evidence":[{"kind":"plan","record_id":"plan"}],"waiting":{"alarm_time":"2000-01-01T00:00:00Z","qualifying_reading_followed":false}}`
	statePosition     = `{"instrument_id":"x","quantity":1,"quantity_scale":0}`
	statePriorFillRef = `{"account_id":"joint","fill_id":"z","input_id":"first","input_sequence":7,"follow_approval":` + stateOrigin + `}`
	stateLocalFillRef = `{"account_id":"joint","fill_id":"a","input_id":"second","input_sequence":6,"follow_approval":null}`
	stateHistory      = "[" + statePriorFillRef + "," + stateLocalFillRef + "]"
	stateBook         = `{"basis":"daily","source_id":"source","source_sequence":7,"cutoff":"2000-01-01T00:00:00Z","currency":"USD","positions":[` + statePosition + `],
 "snapshot_id":"snapshot","reconciliation_input_id":"recon","total_cash_read":true,"total_cash":0,"settled_cash":null,
 "follow_approval":` + stateOrigin + `,"uses_daily_basis":false,"intervening_cashless_snapshot_ids":["z","a"],
 "fills_through_basis":` + stateHistory + `,"window_fills":` + stateHistory + `}`
	statePending   = `{"reconciliation_input_id":"recon","reconciliation_id":"difference","original_sequence":7,"currency":"USD","residual_cents":-1,"closed":false,"settlement_result_id":null}`
	stateBoost     = `{"boost":{"latched":false,"watched_order_id":"a","undecided_order_ids":["a","b"],"rejection_count":2,"rejected_order_ids":["b","a"],"buy_stop":true}}`
	stateSkip      = `{"reason":"cash-account-sold","skipped_buys":[{"client_order_id":"a","skip_decision_id":"skipped"}]}`
	stateRebalance = `{"decision_id":"decision","decision_time":"2000-01-01T00:00:00Z","carried":true,"follow_approval":` + stateOrigin + `,"phase":"sells-working",
 "working_order_ids":["a","b"],"no_buys":` + stateSkip + `}`
	stateOutcome    = `{"decision_id":"done","outcome":"completed","no_buys":` + stateSkip + `}`
	stateSettlement = `{"unsettled_proceeds_cents":0,"snapshot_as_of":"2000-01-01T00:00:00Z","window_days":7,"fill_ids":["a","z"]}`
	stateCash       = `{"account_id":"ira","account_type":"cash","cash_rule":"cash-account","settlement":` + stateSettlement + `}`
	stateRelease    = `{"client_order_id":"a","release_decision_id":"release"}`
	stateFigures    = `{"holdings_after_sales":[` + statePosition + `],"proceeds_credited":0,"removed":0,"cash_buffer":0,
 "commitments":[{"client_order_id":"b","worst_cost":1.25,"spent":0,"terminal":false}],"balance":0}`
	stateBudget = `{"decision_id":"decision","snapshot_id":"snapshot","snapshot_sequence":7,"cutoff":"2000-01-01T00:00:00Z","currency":"USD",
 "cash_rule":"cash-account","total_cash":0,"settled_cash":0,"settlement":` + stateSettlement + `,
 "total_less_unsettled":0,"smaller_cash":0,"starting_cash":0,"skip_reason":"negative-cash","before_first_buy":` + stateFigures + `,"result":` + stateFigures + `}`
	stateMomentum = `{"momentum":{"rebalance":` + stateRebalance + `,"outcomes":[` + stateOutcome + `],"buy_budget":` + stateBudget + `}}`
)

const (
	stateInitialStanding = `{"account_id":"joint","accepted_approval_id":"approval","state":"normal","incident_id":null,"state_record_id":null,
 "scope_instrument_ids":[],"scope_cash_components":[],"scope_order_ids":[],"scope_order_instruments":[],"orders_unknown":false,
 "kill_switch_engaged":false,"engagement_id":null,"kill_switch_input_id":null,"margin_level":"clear","alarm_id":null,
 "margin_record_id":null,"broker_snapshot_id":null,"broker_read_at":null}`
	stateInitialBook = `{"basis":"gate","source_id":null,"source_sequence":null,"cutoff":null,"currency":null,"positions":[],
 "snapshot_id":null,"reconciliation_input_id":null,"total_cash_read":false,"total_cash":null,"settled_cash":null,
 "follow_approval":null,"uses_daily_basis":false,"intervening_cashless_snapshot_ids":[],"fills_through_basis":[],"window_fills":[]}`
	stateIdleBoost    = `{"boost":{"latched":false,"watched_order_id":null,"undecided_order_ids":[],"rejection_count":0,"rejected_order_ids":[],"buy_stop":false}}`
	stateIdleMomentum = `{"momentum":{"rebalance":null,"outcomes":[],"buy_budget":null}}`
	stateInitialCash  = `{"account_id":"ira","account_type":null,"cash_rule":"settled-cash","settlement":null}`
)

func stateExample(strategy string, first, quiet bool) string {
	start, previous, sequence := "null", `"account-state:2"`, "9"
	inputID, input, report := "input", "execution.fill", stateReport
	standing, book, cash := stateStanding, stateBook, stateCash
	branch, extra := stateBoost, ""
	if first || quiet {
		input, report = "market.bar.completed", "null"
		branch = stateIdleBoost
	}
	if first {
		start, previous, sequence = stateStart, "null", "2"
		inputID, input = "approval", "operator.run.approved"
		standing, cash = stateInitialStanding, stateInitialCash
		book = stateReplace(stateInitialBook, "gate", "cumulative") + "," + stateReplace(stateInitialBook, "gate", "daily") + "," + stateInitialBook
	}
	list := func(entry string) string {
		if quiet || (first && entry != standing && entry != cash && entry != book) {
			return "[]"
		}
		return "[" + entry + "]"
	}
	if strategy == "momentum" {
		branch = stateMomentum
		if first || quiet {
			branch = stateIdleMomentum
		}
		extra = `,"releases":` + list(stateRelease) + `,"cash_account":` + list(cash)
	}
	raw := `{"account_id":"joint","strategy_id":"` + strategy + `","input_id":"` + inputID + `","input_type":"` + input + `","input_sequence":` + sequence +
		`,"previous_state_id":` + previous + `,"start":` + start + `,"report":` + report + `,"orders":` + list(stateOrder) + `,"working_sells":` + list(stateReserved) +
		`,"fills":` + list(stateFill) + `,"standing":` + list(standing) + `,"sales":` + list(stateSale) + `,"strategy":` + branch + extra +
		`,"book":` + list(book) + `,"pending_cash":` + list(statePending) + "}"
	if strategy == "momentum" {
		raw = strings.ReplaceAll(raw, `"joint"`, `"ira"`)
	}
	return raw
}

func stateFixture(strategy string) event.AccountStatePayload {
	var p event.AccountStatePayload
	if err := json.Unmarshal([]byte(stateExample(strategy, false, false)), &p); err != nil {
		panic(err)
	}
	return p
}
