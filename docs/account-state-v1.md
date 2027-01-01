# Account state payload v1

[ADR 0030 §§1–4](adr/0030-engine-written-state.md) defines the decision
`strategy.account.state`. The envelope supplies its schema version.
Only tests use `event.DecodeAccountState` today. A successful decode checks
the payload's structure. It cannot verify a log, approve a start or release
an order.

## Field inventory

Each line lists the keys of one object. A named type after `=` expands at
that path. `[]` means a list and `?` permits an explicit null. Every key
is required exactly once, including nullable fields. The only exceptions
are the two strategy alternatives and the two Momentum-only lists. Each
must be absent outside its strategy. No other keys are allowed.

```text
root
  account_id strategy_id input_id input_type input_sequence previous_state_id?
  start? report? orders[] working_sells[] fills[] standing[] sales[] strategy
  releases[] cash_account[] book[] pending_cash[]

start
  configuration_input_id approval_disposition accepted_approval_id?
report
  outcome client_order_ids[] execution_id? original_input_id? refusal_decision_id?
  possible_venue_order_ids[] all_earlier_releases
orders[]
  client_order_id release_decision_id causing_input_id tag account_id instrument_id
  side quantity quantity_scale limit_price mode send filled_quantity remaining_quantity
  end? delivery releasing_input_id? first_acknowledgement? venue_id?
  possible_naming_input_ids[] owner_clearance_id? retirement_input_id? synthetic_end_id?
orders[].end
  cause_id status ended_at
orders[].first_acknowledgement
  input_id at
working_sells[]
  instrument_id quantity? quantity_scale listing_ids[] client_order_ids[] snapshot_id?
fills[]
  account_id fill_id input_id input_sequence client_order_id instrument_id side
  quantity quantity_scale price commission filled_at booked_value_cents booked_commission_cents
standing[]
  account_id accepted_approval_id? state incident_id? state_record_id?
  scope_instrument_ids[] scope_cash_components[] scope_order_ids[] scope_order_instruments[]
  orders_unknown kill_switch_engaged engagement_id? kill_switch_input_id?
  margin_level alarm_id? margin_record_id? broker_snapshot_id? broker_read_at?
standing[].scope_order_instruments[]
  order_id instrument_id
sales[]
  tag_id tag_kind instrument_id trigger attempted attempt_number client_order_id?
  retired_count evidence[] waiting?
sales[].evidence[]
  kind record_id
sales[].waiting
  alarm_time qualifying_reading_followed

strategy
  boost OR momentum
strategy.boost
  latched watched_order_id? undecided_order_ids[] rejection_count rejected_order_ids[] buy_stop
strategy.momentum
  rebalance? outcomes[] buy_budget?=Budget
strategy.momentum.rebalance
  decision_id decision_time carried follow_approval?=Origin phase working_order_ids[] no_buys?=NoBuys
strategy.momentum.outcomes[]
  decision_id outcome no_buys?=NoBuys
NoBuys
  reason skipped_buys[]
NoBuys.skipped_buys[]
  client_order_id skip_decision_id
releases[]
  client_order_id release_decision_id
cash_account[]
  account_id account_type? cash_rule settlement?=Settlement

book[]
  basis source_id? source_sequence? cutoff? currency? positions[]=Position
  snapshot_id? reconciliation_input_id? total_cash_read total_cash? settled_cash?
  follow_approval?=Origin uses_daily_basis intervening_cashless_snapshot_ids[]
  fills_through_basis[]=FillRef window_fills[]=FillRef
FillRef
  account_id fill_id input_id input_sequence follow_approval?=Origin
Origin
  approval_link earlier_group
Origin.approval_link
  previous_log previous_log_final_hash
Origin.earlier_group
  log_id commit_sequence record_hash
pending_cash[]
  reconciliation_input_id reconciliation_id original_sequence currency residual_cents closed settlement_result_id?

Budget
  decision_id snapshot_id snapshot_sequence cutoff currency cash_rule total_cash? settled_cash?
  settlement?=Settlement total_less_unsettled? smaller_cash? starting_cash skip_reason?
  before_first_buy?=Figures result=Figures
Settlement
  unsettled_proceeds_cents? snapshot_as_of? window_days fill_ids[]
Figures
  holdings_after_sales[]=Position proceeds_credited removed cash_buffer commitments[] balance
Figures.commitments[]
  client_order_id worst_cost spent terminal
Position
  instrument_id quantity quantity_scale
```

## Reading the fields

- A null predecessor goes with a populated start. Only `accepted` names
  an approval. Both `dry` and `required-approval-not-accepted` have a null
  approval ID. The latter supplies no usable starting state.
  Every start includes one standing entry, all three book bases and,
  for Momentum, one cash account entry. An engaged switch names its
  engagement. The broker snapshot ID and read time appear together.
- The original report stays in its input. A repeat names the original
  input and a refusal names the refusal decision. Possible venue naming
  is separate from affected orders. For a refused Boost paper status,
  `possible_venue_order_ids` lists the earlier client order IDs the
  report may name. An unreadable or unknown ID sets `all_earlier_releases`
  even when that list is empty. Each named order keeps the input ID in
  `possible_naming_input_ids`. A refused retirement or clearance names none.
- For a paper Boost buy, the first applied status supplies `venue_id` and
  `first_acknowledgement`, including on submission. The first terminal
  report supplies the venue end. Both times use the report's `occurred_at`
  in UTC. A later report can be `applied` with no order replacement.
  An applied owner clearance supplies both `owner_clearance_id` and the
  end's `cause_id`. Its status is `cleared` and its `ended_at` is the
  clearance's `as_of` in UTC. It preserves possible naming and any sell
  reservation (ADR 0030 §§2–3).
- An ordinary paper release or a dry buy starts with delivery `committed`.
  The next stated input sets `released` and `releasing_input_id` once.
  A dry buy's synthetic end is recorded separately in the release group.
  It leaves the whole quantity unfilled and supplies no acknowledgement.
- A null end means open. A null working sell quantity means unknown.
  Order quantities share one scale.
  Filled and remaining units together cannot exceed the release. A filled
  order has zero remaining units. An applied fill records exactly one
  execution from this input. Its fill ID matches the report's execution ID
  when stated. No other report credits this input. Earlier fills retain
  their input ID and sequence. The codec refuses two entries in the
  same record's `fills` list that share an `input_id` or `input_sequence`.
- After the start, empty replacement lists change nothing. Keys increase
  strictly by client order ID for orders and releases, instrument for working sells
  and positions, (account, fill ID) for fills, account for standing and
  cash accounts, (tag ID, instrument) for sales, order ID for assignments,
  decision ID for outcomes, basis for books and reconciliation input ID
  for pending cash. The separate `reconciliation_id` identifies the
  reconciliation that reported the residual. Tag kind identifies an
  incident, switch engagement or alarm. It never changes the sale key.
- Boost's undecided order IDs are unique and stay in release order.
  Other string lists are strictly increasing sets except for rejection
  history and intervening cashless snapshots. Keep those, sale evidence,
  skipped buys, both fill histories and budget commitments in recorded order.
- The gate, daily comparison and cumulative comparison use separate
  `gate`, `daily` and `cumulative` entries. Each fill reference points
  to the counted execution with its original time. The same reference
  may appear in several histories, but only once per history.
- The codec checks `fills`, `window_fills` and `fills_through_basis`
  together across all book bases in one record. Within one log, each
  `fill_id` must always name the same `input_id` and `input_sequence`.
  Neither input field may identify a second fill, even when unchanged
  fills are absent from `fills` (ADR 0030 §2). A cross-run reference
  names both the approval link and the earlier committed group. The
  codec checks each earlier `follow_approval.earlier_group.log_id`
  separately. Different runs may reuse IDs and sequences.
- Fills and references from this run cannot name a future input. A match
  on the current input's ID or sequence requires a match on both. A
  reference to this input must match its applied execution in `fills`.
- Quantities count whole shares at scale 0 or ten-thousandths at scale
  10000. Fields ending in `_cents` are integer cents. Other monetary
  figures retain the engine's finite dollar values. When both are present,
  Momentum's cash account and buy budget must state the same cash rule.
  Only `cash-account` carries settlement details. Unsettled proceeds
  are nonnegative.
  Before the first reading, both proceeds and the snapshot time can be null.
- Times use RFC 3339 with up to nine fractional digits. Broker reads,
  alarms, executions and snapshot or reconciliation cutoffs use whole
  seconds. Approval cutoffs can retain finer precision. A stated time
  must be nonzero except for Momentum's unknown fill time. The codec
  accepts that zero with or without a cash account or budget entry because
  later records omit unchanged entries (ADR 0030 §2). Under `cash-account`,
  an unknown sale time counts inside the settlement window.
