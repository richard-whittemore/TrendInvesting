# Hard limits before the adapter sends an order

**Decided by the owner on 2026-12-24.** The text below is kept as the proposal the owner answered; its "Proposal only" and "Owner to set" wording describes it before that answer. The [ADR 0026 amendment of 2026-12-24](../adr/0026-target-weight-strategies-decide-targets-and-limits-are-checked-outside-them.md#amendment-2026-12-24-owner-decision-the-adapters-hard-limits-are-its-own-not-a-mirror-of-the-engines) records the decisions.

## Purpose and status

**Proposal only. Nothing changes on either paper account.** The owner
approved this direction on 2026-12-17 (the architecture plan of that day,
decision C, recorded on the issue tracker); it is not yet in ADR 0026,
whose 2026-12-17 notes still describe the mirrored check. Nothing here is
decided until the owner answers "What the owner must decide" below and the
amendment is accepted. Go still decides whether to
release an order. Python would stop rebuilding Go's verdict. Before each
send it would check the order against its own reading of IBKR.

[ADR 0026](../adr/0026-target-weight-strategies-decide-targets-and-limits-are-checked-outside-them.md),
point 3, “Hard limits are checked outside the strategy, in Go, and again in
the adapter”, still requires the same checks from the same hashed
configuration. Its note “how the adapter's check is built” describes today's
scope. After the owner's answers, the amendment is drafted, then the new
checks are built and run beside the old ones ("Migration" below). The engine's
gate stays unchanged throughout.

## Today's check

`adapter/ibkr/limits.py` reads **no live IBKR data**. For each release,
`LimitCheck` reads the engine log through the input that released it.
It takes the latest account snapshot and marks, measures age at the
input's event time and values other holdings at their raw closes.
The snapshot cannot postdate that time. A mark recorded for the close
can carry a later timestamp. The sender checks the clock separately.
Earlier releases in the reply change the shares and commit IRA cash
before the next check. A restart repeats that calculation.

For IRA buys triggered by a sell report, `decision_account` goes back to
the snapshot at exactly the decision close. It subtracts filled shares
and, under total cash, adds net sale proceeds once per execution.
It has to work out which reports the engine counted. Both checks can
therefore agree on the same wrong book.

### Where the numbers come from

These are the checked-in values in `deploy/etc/engines/boost.config` and
`deploy/etc/engines/trad-ira.config`. Both ship in dry-run mode. For a
paper run the authority is the installed file passed as the engine's
`-config` and the adapter's `--engine-config`. At startup and on a change
of journal hash, `adapter/ibkr/engine_config.py` (`load_limits`) applies
the defaults and checks the configuration hash against the run header.
See ADR 0026 point 6, “Configuration and its hash”, and
`internal/event/target_weight_configuration.go` (`TargetWeightConfigurationHash`).

| Hashed key | Boost · joint | Momentum · Traditional IRA |
| --- | --- | --- |
| `strategy_id` | `boost` | `momentum` (turns on the cash check) |
| `limits.max_exposure` | 1.5 (150%) | 1 (100%) |
| `limits.max_orders_per_decision` | 1 | 40 |
| `limits.max_order_fraction` | 1.5 (150%) | 0.6 (60%) |
| `limits.price_band` | 0.05 (5%) | 0.05 (5%) |
| `execution.max_snapshot_age_minutes` | 30 | 30 |
| `execution.cash_rule` | omitted, unused | `total-cash` |
| `execution.max_fees_per_order` | omitted, unused | $2.00 |
| `execution.share_quantity` / `execution.fractional_increment` | omitted, whole shares | `fractional` / `"1"` share |
| `execution.cash_buffer_fraction` | omitted | 0.01 (1%) |
| `execution.rounding_slack_per_order` | unused | $0.10 by default |

The last two rows constrain Go's IRA budget. Python does not hold them
back. Boost's `limits.excess_liquidity_warning` (0.4),
`limits.excess_liquidity_urgent` (0.2) and
`limits.excess_liquidity_stale_minutes` (30) drive the engine's alarm.
They are absent for Momentum. Neither file sets a dollar ceiling or a
daily order count.

### What can stop an order today

These are all the refusal constants in `adapter/ibkr/limits.py`.
The name in the second column follows `adapter-limit:`. **V** means
net liquidation, the account's value after debt.

| Constant | Name | What trips it |
| --- | --- | --- |
| `CONFIGURATION` | `configuration` | Missing, unreadable, unsupported or mismatched engine configuration. Stops all sends. |
| `RELEASE_FIGURES` | `release-figures` | Unreadable quantity, or a non-exempt order without positive finite reference and limit prices or with an unreadable companion release. |
| `RISK_REDUCING_FLAG` | `risk-reducing-flag` | A release claims to reduce risk but is a buy or sells more than the snapshot shows when one is available. |
| `NET_LIQUIDATION_UNAVAILABLE` | `net-liquidation-unavailable` | No positive finite V from a snapshot in the age window. |
| `MAX_ORDER_FRACTION` | `max-order-fraction` | Shares × reference price exceeds the configured share of V. |
| `MARK_UNAVAILABLE` | `mark-unavailable` | No usable recorded mark within the age rule. |
| `PRICE_BAND` | `price-band` | Reference differs by more than 5% of recorded IBKR last, falling back to the official close if last is absent. |
| `MAX_ORDERS_PER_DECISION` | `max-orders-per-decision` | Too many non-exempt releases with the same decision tag in this reply. Refuses that decision's buys. |
| `UNVALUED_HOLDING` | `unvalued-holding` | A buy needs a holding's price that the book lacks. |
| `MAX_EXPOSURE` | `max-exposure` | A buy takes total holdings above the cap, using its reference for that instrument and closing values for the others. |
| `CASH` | `cash` | IRA buys together cost more than the reconstructed cash at their limits, rounding fractional costs up to cents and adding fees. |
| `STALE_DECISION` | `stale-decision` | The report triggering buys cannot be tied to a sell of that rebalance on the first NYSE session after the decision. |
| `SELL_FILLS` | `sell-fills` | Uncertain sell history, including conflicting execution IDs, refused fills, unreadable refusal records, wrong account or scale, ended orders, missing releases or excess fills. |

Only a claim to **reduce** risk gets the flag test. A sell so marked
passes even without a snapshot. It skips size, band, count and exposure
and needs no mark or V. A sell marked increasing gets the size and band
checks and counts toward the decision limit. Python has no separate
holding limit for every sell today.

Sources are `docs/manual/momentum.md`, “The hard limits in plain words”
and “From targets to orders: the order planner”, `docs/manual/boost.md`,
“The hard limits for this account”, and ADR 0026, “the adapter's limit
on sell fills reads the refusal record”.

## The proposed limits

Check the actual outgoing DAY limit order. Verify the IBKR account and
contract. Match side, shares and limit to the release. Require positive,
finite quantities and limits, and a positive, finite reference for buys.
Keep the configuration hash check. Never let the engine's risk flag
grant an exemption. A covered sell below means one that passes both
sell checks.

**Stop and page** below means send nothing at that order. Record the
named refusal in `PENDING_FILE.refused` before the “about to send” mark.
Stop the relay there. The reporter pages urgently for the unacknowledged
order. No automatic Degraded state, resizing or skipping ahead. Keep
the refusal across restarts until the owner investigates and retires
the unsent order with `relay.py retire`. A configuration fault still
calls for fixing the file and restarting, without retiring an order.
See `adapter/ibkr/relay.py` and `docs/manual/operator.md`, “Retiring an
order the adapter can never send”.

### Require a complete IBKR read

Read this account's positions, open orders and executions. Require the
lists to finish. Match them to outstanding sends. For buys require
positive USD `NetLiquidation`, the prices needed below and, for the IRA,
finite USD `TotalCashValue`. Missing settled cash alone is allowed under
`total-cash` after a complete download. A covered sell needs no price
feed or V.

Request fresh data before every send, even within the age limit. Reuse
`execution.max_snapshot_age_minutes` (30 for both) as the outer bound
at **send time** for the read. Reject future or unknown times.

**The price a buy is checked against depends on when it is sent.**
Boost's one order, and any Momentum buy the morning decision releases
(a plan with no sells, ADR 0026 point 2, “IRA execution”), reach the
sender soon after the morning data file appears. The data jobs run at
06:05, 07:05 and 08:05 New York for Boost and 06:15, 07:15 and 08:15
for the IRA, and the reading waits for the executions proof until 09:00
(`deploy/systemd/ti-data.timer`, `deploy/systemd/ti-data@.timer`;
`docs/manual/boost.md`, “One Boost day, from the data to IBKR and
back”; `docs/manual/momentum.md`, “One IRA month, end to end”). That is
before the 09:30 open, when no fresh last trade exists. Momentum buys
released by the last sell's report reach the sender during regular
hours, and the sender retires anything from 5 minutes before the close
(`adapter/ibkr/sender.py`, `PaperSender.check`). So:

- **A send before the open**, or on a day with no session: IBKR's
  official close, read with its session date. Its age bound is the
  calendar: it must be the close of the latest NYSE session completed
  before the send, with no regular session opened since.
- **A send during regular hours**: IBKR's last trade, timed no more than
  30 minutes (`execution.max_snapshot_age_minutes`) before the send.

Neither substitutes for the other. **Stop and page** if the price for
the send's time is missing, undated, untimed or outside its bound.
“Send-time price” below means this price. If the link changes or an execution, balance or order
change makes the readings inconsistent, discard them. Never combine
readings across a disconnect. A missing list is never an empty list.

This replaces `NET_LIQUIDATION_UNAVAILABLE`, `MARK_UNAVAILABLE` and the
broker-data part of `UNVALUED_HOLDING`. Keep `CONFIGURATION` and validate
the outgoing figures from `RELEASE_FIGURES`. A good read now cannot
expose a missing close, stale decision snapshot, unreadable sibling
release or wrong trigger then. There is no equivalent of
`STALE_DECISION` or the history checks in `SELL_FILLS`.
**Stop and page** if the required read cannot be established, even for
an urgent sell. This can delay the sale back to 98%.

See `adapter/ibkr/snapshot.py` (`read_account`, `read_marks`) and
`docs/manual/ibkr-adapter.md`, “How the balances are read”.
Today's `read_marks` returns IBKR's last price alone. The proposal needs
evidence of trade time too, and the official close with its session
date for sends before the open.

### No short or opening sell

For either account, IBKR must show a positive holding in the exact
contract being sold. Refuse a short-sale instruction or any sell when
the position is zero or negative. An expected buy cannot establish ownership.
This follows ADR 0026 point 4, “What a risk-reducing order is”.

This replaces the side test in `RISK_REDUCING_FLAG`. A buy mislabeled
as reducing could now pass as an ordinary buy if it meets every buy
limit. The false label itself would go undetected. **Stop and page**
on a prohibited sale.

### Never sell more than is free

For either account, require **new sell shares ≤ IBKR shares held less
all outstanding sell shares** in that contract. Include manual orders,
pending cancellations and earlier sends still awaiting confirmation.
Reserve each order once, even if both the adapter and IBKR show it.
Use the full open quantity when only the total is known. Refuse if
the amount at risk cannot be bounded.

This replaces the quantity test in `RISK_REDUCING_FLAG` and the
oversell protection implicit in `SELL_FILLS`. It applies to every
sell, including the sale back to 98%. It cannot detect a past fill
above a release or a sale larger than the old book allowed if shares
have since arrived. **Stop and page** on any excess.

See `adapter/ibkr/snapshot.py` (`_take_order`) and
`docs/manual/states-and-kill-switch.md`, “The one sale back to 98%”.

### Momentum IRA buys must fit cash

Use `TotalCashValue` under `execution.cash_rule = total-cash`. Count
sale proceeds only once IBKR includes them. Never add proceeds from the
log. "Includes" needs a test the adapter can read, and a read taken
later than the execution is not proof on its own: IBKR's cash can lag
its execution reports, so the cash may change one or more reads after
the execution was reported. The proposal therefore uses one plain rule
and stops for a person in every other case:

- A filled buy's reservation is released, and a sale's proceeds count,
  only when one complete IBKR read shows both that execution's change
  in cash and its change in position, and no other execution of that
  account is unaccounted for at all (not only since the previous
  complete read). Both changes must be wholly explained by that single
  execution, its commission included. Each execution is accounted for
  once and never counts again.
- The one waiting case: exactly one execution of the account is
  unaccounted for, and a complete read shows no change in cash or
  position, or shows only one of that execution's two effects (its
  position but not yet its cash, or the reverse) and nothing else.
  That read releases nothing and counts no proceeds; the reservation
  stays and the adapter waits, without a page, for a later complete
  read that shows both effects, however many reads pass. If the cash
  and position effects post at different reads, nothing is released
  until a single read shows both.
- Any other case keeps every reservation, counts no proceeds, and
  **stops and pages** for a person: more than one unaccounted
  execution, any cash or position change not wholly explained by the
  single unaccounted execution (a withdrawal, deposit, distribution,
  interest, fee or partial update), an execution without its
  commission, a disconnect, a restart mid-basket, or a correction or
  bust. Only the waiting case above waits without a page. Readings are
  never compared across a disconnect (above).

This may stop more often than a smarter rule would: a bond fund's
monthly distribution or interest, several fills landing between two
reads, or a partial fill will each stop the IRA's buys until a person
clears them. That is deliberate. A rule that matches several
executions to one change is a follow-up for the owner, not part of
this proposal.

The Boost holdings test below applies the same rule to held shares in
each contract. A position change must be wholly explained by a single
execution in that contract, with no other execution of the account
unaccounted for at all, and that execution's cash and position effects
must both be shown by the same complete read. A read that shows only
one of them keeps the reservation and waits as in the waiting case
above; otherwise the next Boost buy stops and pages (a
transfer or a corporate action is never credited). How IBKR's cash
and positions move after a fill must be proved on paper with a
sell-then-buy basket and a Boost entry before this is relied on
(Migration, step 3). If it cannot be proved, the owner chooses what
happens instead (item 9 below). Reserve shares × buy limit rounded up to cents plus
`execution.max_fees_per_order` ($2.00) per order. The new buy and all
outstanding buy commitments must fit that cash. Equality passes.

Include manual, working and unconfirmed buys, each once. Keep filled
amounts reserved until a read accounts for their executions (above). Release
the unfilled balance only when it can no longer fill. A cancellation
request alone frees nothing. A missing limit or uncertain commitment
stops the buy. The snapshot's open-order summary lacks limit prices.
Take them from `adapter/ibkr/orders.py` (`open_order_record`) and the
adapter's own pending sends.

This replaces `CASH` and the proceeds calculation in `SELL_FILLS`.
Leave the IRA's `MAX_EXPOSURE` and `UNVALUED_HOLDING` to Go. Cash alone
cannot detect exposure above 100%, an invalid sale history or a buy
funded by cash that arrived after the decision. **Stop and page**
if cash is short or uncertain.

### Boost buys must fit the exposure cap

For the joint account use `limits.max_exposure = 1.5`. Add the absolute
value of each holding, all outstanding buys and the proposed buy.
Use each contract's send-time price. Include manual and unconfirmed
buys once each. Count a buy's whole quantity, filled and unfilled, on
the order. Its filled shares move from the order to the holding at the
read that accounts for their execution (the rule above), so they are
counted once, in one place. Its unfilled balance stays on the order
until it can no longer fill; a cancellation request alone frees nothing.
A position change not wholly explained by a single execution stops and
pages.
Give no credit for unfilled sells.
The sum must be at most **150% of IBKR net liquidation**. This is a
pre-trade test. A move above the cap alone never orders a sale or
blocks a covered exit.

This replaces Boost's `MAX_EXPOSURE` and `UNVALUED_HOLDING`. Changes in
prices or V can hide a breach at the close or stop a valid release.
A fill above that price can also leave exposure above 150%.
Using the buy limit instead would be stricter but could block a normal
purchase from cash to 147% with a 5% limit premium. **Stop and page**
on excess or an unpriced holding.

See `docs/manual/boost.md`, “The one order” and “The hard limits
for this account”.

### Cap the notional value of each buy

Compare the outgoing shares × limit price, before fees, with a fixed
ceiling for the IBKR account. Verify the account and contract against
the broker read. The order supplies the amount. A rise in reported V
cannot raise this ceiling. Exempt covered sells so a large exit can go.

| Account | Dollar ceiling — owner to set | Suggested basis |
| --- | ---: | --- |
| Boost | $6,300 | Planned starting capital × 1.5 × 1.05 |
| Momentum | $18,900 | Planned starting capital × 0.6 × 1.05 |

These suggestions use the approximate starting sizes in
`docs/live-trading/plan.md`, “What runs where”, `limits.max_order_fraction`
and the buy limit premium from `limits.price_band`. Check them against
the intended paper funding before adoption. Review them when capital
changes. They are **not configured yet**: if adopted, they go into the
hashed configuration. ADR 0026 point 3 treats a
limit that refuses an order the backtest made as a configuration error.
A fixed dollar ceiling or daily cap can do exactly that after the account
grows, so the proposal is that the amendment exempts these two limits
from that rule (a refusal stops and pages, and the owner raises the
value). That exemption is the owner's to approve (item 6 below). Every
change of either value is a change of the hashed configuration, so it
needs a fresh approved run (ADR 0026 point 6).

This replaces `MAX_ORDER_FRACTION`. After a withdrawal or a loss, a buy
under the dollar ceiling could exceed the old fraction of V. After
growth the ceiling could stop a valid buy. **Stop and page** above it.

### Keep the price band

For buys in both accounts use `limits.price_band = 0.05`. Require the
absolute difference between the release reference and the send-time
price to be at most **5% of that price**. Also require the
outgoing buy limit to be at most 5% above the reference, the planner's
existing upper bound (ADR 0026 point 2, “Order type and price”).
Exempt covered sells, including those marked increasing that Python
would band and size today.

This replaces `PRICE_BAND` and `MARK_UNAVAILABLE`. A discrepancy against
the earlier mark may have disappeared. For a buy sent during regular
hours, a move since the close can now stop a valid buy. Without IBKR
market-data permission even a valid paper buy may stop. **Stop and
page** on a missing send-time price or a breach. See `docs/manual/market-data.md`, “What happens to the file”.

### Cap orders per account per day

**Boost — owner to set.** Suggest **2** submissions. Allow the usual
single order plus room for a protective sale.

**Momentum — owner to set.** Suggest **80** submissions. Allow a sell
phase as large as the configured 40-buy allowance and then the buys.
That leaves room for a full change of the 25 picks and the bond funds.
These are new daily limits. Today's 1 and 40 apply per decision.

Count every adapter submission for the account on the New York trading
date, buys and sells together. A rejection or cancellation still counts.
A partial fill or a duplicate report adds nothing. Reserve a slot durably
with the handover mark. Count uncertain handovers and any actual resend.
Carry the count across restarts and new runs. Match it to IBKR open
orders and executions. Those lists alone can miss cancelled or rejected
orders. Manual trades affect holdings and cash but use no adapter slot.

This replaces `MAX_ORDERS_PER_DECISION`. A bad decision can spend
several slots before the daily cap catches it. Earlier orders may
already be at IBKR. **Stop and page** before exceeding the cap or if
the count cannot be proved. An exhausted cap would also block an
urgent sale. Another order could use the extra Boost slot first.

See `docs/manual/boost.md`, “The one order”, `docs/manual/momentum.md`,
“From targets to orders: the order planner”, and
`docs/manual/redelivery.md`, “What it does”.

## What stays engine-only

Go keeps every existing check in `internal/risklimit/risklimit.go`
(`Gate.Check`, `breach`). It owns the decision record, the kill switch
and its narrow exception, account state, incident and margin rules,
working sells in the journal and snapshot freshness at the trigger.
It still sizes the sale back to 98%.

Go alone would check the original prices, size relative to V, exposure
at the close, the whole decision's count and the IRA budget, including
its cash buffer and rounding slack. It owns fill acceptance, reconciliation
and replay. Removing the Python reconstruction removes a second chance
to catch a wrong rebalance, date or fill history. A complete broker
read cannot prove the engine made the right decision.

The adapter keeps its separate contract, mode, paper permission,
session, clock, reconciliation and duplicate-send safeguards. See
`adapter/ibkr/sender.py` (`release_to_request`, `PaperSender.check`)
and `docs/manual/redelivery.md`, “What it does”.

## What the owner must decide

1. Approve the change in coverage. Accept the lost flag, decision and
   fill checks above. Put the new account limits in the hashed
   configuration and keep the stop, page and retirement procedure.
2. Approve a fresh read before each send, with the 30-minute outer bound
   at send time, and the send-time price for buys: before the open
   (Boost's order, sent from about 06:05 New York, and morning-released
   IRA buys, sent from about 06:15 New York), IBKR's official close of
   the latest completed session;
   during regular hours (IRA buys released by the last sell's report),
   an IBKR last trade no more than 30 minutes old. Neither falls back to
   the other; when the one required is not fresh enough, the buy stops
   and pages. Keep both 5% checks and exempt covered sells.
3. Require proof of free long shares for every sell, even if an incomplete
   read delays the emergency sale. Approve counting pending and manual
   orders against available shares, cash and exposure.
4. Keep total cash and the $2.00 fee allowance for the IRA. Leave its
   separate 100% exposure test and budget reserves to Go. Accept that
   buys stop for a person whenever a read is not wholly explained by a
   single execution (distributions, interest, several or partial
   fills); a smarter matching rule is a separate follow-up.
5. Keep Boost at 150% and choose the valuation basis. The suggestion is
   the send-time price for all shares. A buy-limit valuation gives a tighter bound
   with more refusals.
6. Set the fixed buy ceilings for each account and confirm the sell
   exemption. Approve exempting the ceilings and the daily caps from
   ADR 0026 point 3's rule that a limit refusing a backtested order is a
   configuration error, and that each re-set is a hashed-configuration
   change with a fresh approved run. **Owner to set** — suggested $6,300 and $18,900 respectively
   for Boost and Momentum.
7. Set the New York daily submission caps and approve what counts,
   including resends and protective sells. **Owner to set** — suggested
   2 for Boost and 80 for Momentum. Decide whether an urgent sale may
   ever bypass an exhausted cap. The proposal allows no bypass.
8. Accept the paper evidence for each account before removing the mirror.
9. Choose the fallback if paper cannot prove how IBKR's cash and
   positions move after a fill (the read rule under “Momentum IRA
   buys must fit cash”): **keep the mirror** for that account, or
   **wait**, sending no buys until the next session's read. The “wait”
   option is a strategy-rule change, not only a limit change: ADR 0026
   point 2, “IRA execution”, plans the buy phase in the same session as
   the sells, as a second decision caused by the last of them, and buys
   whose sells' session is over are retired, never sent later. Moving
   IRA buys to a later session needs its own ADR 0026 decision
   (AGENTS.md rule 3) before it could be adopted.

## Migration

1. After owner agreement, draft the ADR 0026 point 3 amendment. Record
   the new settings, exceptions and refusal rules. A changed hashed
   configuration needs a fresh approved run under point 6.
2. Install the new checks **beside** the old ones in paper. Either can
   stop a send. Record both results, the configuration hash, the broker
   read time, reservations and the reason for any disagreement. Preserve
   existing logs and refusals.
3. Prove both accounts can trade within the bounds. Include a Boost
   entry and urgent exit, an IRA sell-then-buy basket, partial fills,
   a restart mid-basket and a day change. Exercise exact limits and
   breaches, missing data, competing orders and ambiguous handovers.
   Show no refused order reached IBKR, no duplicate went out and the
   page and recovery worked. Resolve every unexpected difference.
4. Only after the new checks are installed, proven in paper and accepted
   by the owner, remove the mirrored Python calculations. Keep Go's gate,
   the hash check and all evidence. This grants no live-order authority.
