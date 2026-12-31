# Runbook: a margin warning on the joint account

Boost borrows to hold 147% of the joint account in SPY while its boost is
on (its target, 98% x 1.5); the separate hard limit no buy may exceed is
150% ([boost](../manual/boost.md)). The
margin-cushion alarm watches IBKR's Excess Liquidity as a share of net
liquidation using full broker snapshots and intraday margin
readings (plan.md section 5; ADR 0026, point 6 and the note of 2026-12-15).
The [IBKR adapter](../manual/ibkr-adapter.md#the-margin-reading-during-the-day)
tries to send a margin reading every 5 minutes while the market is open.
One that fails is simply missing. If IBKR never finishes sending one, they all
stop until the next full account read makes the connection again, normally
after the close; the adapter's journal then says `an earlier account-values
download never ended; no reading until the connection is made again`
(`journalctl -u ti-adapter-boost`).

**During a fast fall, watch Excess Liquidity in IBKR's own app.** Nothing
pages you just because the readings stop.

Silence alone cannot trigger the alarm. The engine checks for `no-reading`
only when it accepts a full broker snapshot. A snapshot read before the
latest intraday margin reading leaves the alarm unchanged. Otherwise, if
both figures are readable, the engine uses them even after a long gap.
Net liquidation of zero or less is urgent even when the market is closed.
If either figure is unreadable, `no-reading` requires the snapshot to
report the market open. Its `as_of` must be at least 30 minutes after the
last reading's `as_of`, including time the market was closed. With no
reading yet, count from the run's first full snapshot instead.

The alarm thresholds are in the account's hashed configuration
(`excess_liquidity_warning`, `excess_liquidity_urgent`,
`excess_liquidity_stale_minutes`). Each change of level is recorded as a
`risk.margin.alarm` decision and alerted: "margin cushion warning" and
"margin cushion clear" as routine messages, "margin cushion urgent" as an
urgent one. Each alert states the thresholds and gives the reading or
says there was none. On the server the [reporter](../manual/alerts-and-dashboard.md)
checks every 5 minutes, around the clock, seven days a week.

| Level | When | What the program does | What you do |
| --- | --- | --- | --- |
| **warning** | from 20% to below 40% | records and alerts; orders as usual | check the position the same day (below) |
| **urgent** | below 20%, a reading with net liquidation of zero or less, or a full snapshot showing the market open and either figure unreadable after at least 30 minutes without a reading | records, alerts, and triggers the sale back to 98% once per urgent alarm (ADR 0019, amended 2026-10-15; ADR 0026, point 4) | below |
| **clear** | 40% or higher | records and alerts the clear | nothing |

## Before you intervene

**Check IBKR's open orders and executions first.** The alert
"sale back to 98% released for sending" means the engine released the sale.
It cannot tell you whether IBKR received it. Check even if no alert arrived.

1. Match the client order ID from the alert or the `released` note in
   `journal-query orders <log>` to the order reference at IBKR.
2. Run `journal-query fills <log>`. Match `client_order_id` to that reference
   and `fill_id` to each IBKR execution ID. Compare the shares on each trade.
   Count each execution once, only on an `accepted` row, for the engine's
   total. A sell has a negative quantity.
3. A `refused` trade may still have happened at IBKR. Read the reason.
   If a row says `not recorded`, an ID is uncertain or the records disagree,
   do not clear the order or place another sale on that evidence. Check
   the actual holding and settle the difference with IBKR first. Follow
   [Selling by hand safely](../manual/states-and-kill-switch.md#selling-by-hand-safely)
   before any hand sale. Check again after stopping the adapter and engine.

## A warning

1. **Look at the account at IBKR**: Excess Liquidity, the SPY holding, any
   open order, and IBKR's house margin requirement for SPY (it can rise
   without notice).
2. **Compare with the program's view**: the alarm's reading and cause are in
   its record in the durable log (`grep '"risk.margin.alarm"' <log>`), and
   `journal-query positions <log>` gives the holding the journal holds.
3. **Decide.** At 147% under the standard 25% maintenance requirement the
   ratio is about 63%, so a warning means either a deep fall in SPY or a
   higher house requirement. If the requirement rose, the boost is riskier
   than the backtest assumed: you may engage the kill switch to stop the
   next boost buy. Use [Boost's command](../manual/states-and-kill-switch.md#the-kill-switch)
   and [check acceptance](../manual/operator.md#checking-the-switch).
   The sale back to 98% can still go. Selling by
   hand is your call; if you do, stop the adapter, then the engine, first
   (`sudo systemctl stop ti-adapter-boost`, then `sudo systemctl stop ti-engine@boost`;
   if the first fails, stop there and read `journalctl -u ti-adapter-boost`), as
   the manual's "Selling by hand safely" says
   (`docs/manual/states-and-kill-switch.md`): the kill switch does not stop
   the sale back to 98%, so the program could sell beside you.

## An urgent alarm

If a page says approval from this history is blocked, the steps below are not for it: follow the page alone. It gives no sale by hand, and gives a stop only where the program will not make the sale ([restart](../manual/restart.md), "A listing that could name the sale").

1. **Read whether the sale waits.** The phone page from Pushover does not
   say: it carries only the title, a short instruction, where the full text
   is and the alert key
   ([Pushover details](../manual/alerts-and-dashboard.md#where-alerts-go)).
   For the urgent margin alarm it says `Full text: the reporter's other
   channels and the dashboard` (the dashboard is left out once the alert is
   only history). Read the full "margin cushion urgent" alert there: on the
   [dashboard](../manual/alerts-and-dashboard.md), on your ntfy server or in
   the private alerts repository. Its action sentence tells you which case
   you are in:
   - *The automatic sale was withheld to wait for a fresh account reading*:
     the sale waited when the alarm was raised.
   - *The program sells back to 98% of net liquidation once for this alarm*:
     it did not wait. The sale may still have been withheld or refused and
     left to you, so also look for "sale of ... withheld, sell by hand",
     "sale of ... withheld, check IBKR before any sale" and
     "sale back to 98% refused, sell by hand" alerts, or, where approval from
     this history is blocked, the same alerts ending "check IBKR by orderRef
     first" in place of "sell by hand" or "check IBKR before any sale"
     (step 2).

   **If you cannot read the dashboard or those channels**, read the durable log
   on the server, as `ti-trader`. `journal-query refusals <log>` lists a
   `sale-withheld` row with its reason (`stale-broker-snapshot` is a sale
   waiting for a fresh reading; step 2 has the other reasons) and a `refused`
   row for a sale the gate refused, and `grep '"risk.margin.alarm"' <log>`
   shows the alarm itself. `journal-query orders <log>` cannot show whether
   the sale went (below). If you cannot read the log either,
   [check IBKR first](#before-you-intervene).

   If the sale waited, nothing
   had been sold when the alarm was raised: it came from a reading during the
   day, and the latest full IBKR snapshot was too old to size the sale. **First
   look for "sale back to 98% released for sending"** with the alarm's alert
   or just after it. Without the alerts, `journal-query orders <log>` cannot
   tell you whether the sale went: a `released` SPY sell row does not say
   which sale it belongs to, so do not take one as the sale back to 98%.
   [Check IBKR first](#before-you-intervene) and recalculate from IBKR's
   holding.
   The adapter takes one extra full snapshot at once. The program
   can sell from it during the session. If no release alert arrived, read the adapter's
   journal (`journalctl -u ti-adapter-boost | grep 'extra full snapshot'`).
   If `dropped copies already committed` names the **snapshot**, the engine
   may already have released the sale. **Do not repeat the sale.** Check
   [IBKR's open orders and executions](#before-you-intervene) by order reference.
   If the line names only the reconciliation, look for a separate warning
   for the snapshot. If none follows and the adapter has not restarted
   since the extra snapshot was recorded, the snapshot may be the pending
   input: the running cleanup leaves the pending input alone and logs no
   line for it, and no line is logged when it is answered either. The
   engine may already be deciding the sale from it, and that order may not
   be at IBKR yet, so an empty IBKR check proves nothing. **Do not sell by
   hand on this alone,** and a release alert means the program is selling:
   do not repeat it. Give the developer the message. If you must act, stop
   the adapter, then the engine, as below, and follow "Selling by hand
   safely" with all its checks; while the exchange is still unfinished, the
   next start stops before the replay with the pending input kept (the
   "A pending file stops startup cleanup" item of
   [Redelivery](../manual/redelivery.md)). After a restart, a line naming
   only the reconciliation means the snapshot was not queued: it may
   already have been delivered and released the sale, so treat it as above
   and do not repeat the sale.
   `not sent` or `dropped unsent` for the snapshot means it failed and is
   not tried again for this alarm. (The adapter's part is on the server
   since 2026-12-16. Until an engine on rules 1.40.0 or later is installed
   there too, the journal has no such line.) The program then decides the sale
   again at the next full snapshot read at or after the reading that raised
   the alarm, normally after the close, if the alarm is still urgent. A full
   snapshot read before that reading is passed over, and nothing records or
   alerts that: the journal shows the snapshot and no sale, and the sale is
   still waiting. If you cannot wait, [check IBKR first](#before-you-intervene).
   **Stop the adapter, then the engine** before selling by hand. Follow
   "Selling by hand safely". The program could still sell beside you.
   **Otherwise the program sells back to 98%** from the latest IBKR snapshot,
   once for this alarm. Watch for "sale back to 98% released for sending"
   and one alert for each fill the engine accepts ("filled N of M").
   [Check the order reference at IBKR before you act](#before-you-intervene).
   If IBKR cancels or rejects it, the urgent page says "sale back to 98%
   failed". The count in that alert's full text can miss a refused fill or a
   later execution.
   Follow [Selling by hand safely](../manual/states-and-kill-switch.md#selling-by-hand-safely)
   from the start. Once nothing is working, use step 5 to check IBKR's
   executions and recalculate from the current holding, net liquidation
   and price. Use the alert's count only as a cross-check.
2. **If the sale was withheld or refused** (`sale-withheld` or `refused`
   in `journal-query refusals`):
   - `broker-values-unreadable`: the program will not try again, and the
     urgent "sale withheld, sell by hand" alert says so. **Act by hand at
     IBKR now**: sell back to 98% of net liquidation, following the manual's
     "Selling by hand safely" (stop the adapter, then the engine, cancel and
     confirm nothing is working in IBKR's app, then sell).
   - `unknown-working-sell` (only while the account is Halted, Degraded on
     SPY or under the kill switch; CONTAINMENT REQUIRED): IBKR lists a sell
     of the instrument, which may be this program's own, and the urgent
     "sale withheld, check IBKR before any sale" alert says so. The
     program will not try again. **Sell nothing by hand yet**: stop the adapter, then the
     engine, cancel every listed sell (never leave one to fill: on a flat or
     short holding, or past the part over 98%, its fill oversells) and
     confirm none is open; then check IBKR's executions and the current
     holding and recalculate. At or below 98% of net liquidation, flat or
     short included, sell nothing; otherwise sell by hand only the part over
     98%, following the manual's "Selling by hand safely".
   - `stale-broker-snapshot` or `non-positive-broker-values`: the program
     decides it again from the next good snapshot while the alarm is urgent
     (a stale one, from the next read at or after the alarm's reading).
     The first stale one of an outage alerts (once per stale episode), and the
     urgent alarm's own full text says its sale was withheld to wait; a
     non-positive one pages "sale withheld, sell by hand" once per sale,
     with the hand-sale steps in its full text, since nothing sells until a
     positive snapshot comes. Where approval from this history is blocked it
     pages "sale withheld, check IBKR by orderRef first" instead, and its full
     text gives no hand-sale steps: only the orderRef check and raising it,
     since the program's own sale may still go.
     If the snapshots stay bad (the gateway is down: `gateway-login.md`), act
     by hand, but stop the adapter, then the engine, first ("Selling by hand
     safely", step 1, with its guard): the attempt is unspent, so the program
     can still sell from the next good snapshot, beside your sale.
   - **Refused at the gate as `broker-holding`** (the sale is larger than
     IBKR's holding): the refusal spends the attempt, and the urgent "sale
     back to 98% refused, sell by hand" page says so. Check the holding at
     IBKR and, if still above 98%, sell back to 98% by hand, following the
     steps the alert's full text gives ("Selling by hand safely"). Where
     approval from this history is blocked the page is "sale back to 98%
     refused, check IBKR by orderRef first" instead: sell nothing, check IBKR
     by orderRef as its full text says, and raise it.
   - **The adapter stopped with "the engine refused the input"** after the
     sale went out: the engine could not accept IBKR's report on it. Treat the
     sale as sent, and check its order and trades at IBKR before any sale by
     hand. Look at every stop since the alarm, not only the latest
     (`journalctl -u ti-adapter-boost --since '2027-01-11 10:00' | grep 'adapter stopped:'`,
     with the alarm's own date and time, in the server's time zone, in place of these;
     keep the colon, which leaves out the stops that were asked for). If the first
     says "schema version ... is not the version ... this build reads", or a
     later start's says the engine's durable log "cannot be read at line ...",
     the programs installed cannot read that report, and a fresh run's adapter
     would stop too. Leave the adapter stopped, stop the engine, which is still
     running (`sudo systemctl stop ti-engine@boost`), and manage the position
     at IBKR by hand. Then install the adapter and data job build that reads
     the version the stop names, and an engine that reads it, and do the usual
     fresh run, stating the book you read at IBKR. If no build reads it, stay
     stopped until a reviewed fix does. The steps, for this and for any other
     refused report, are in
     [order lifecycle](../manual/order-lifecycle.md), "After a refused report".
3. **If the cause is `no-reading`**, the full snapshot marked Excess
   Liquidity, net liquidation or both unreadable. Check the gateway first
   ([Gateway login](gateway-login.md)).
4. **After the sale**, the account stays Normal unless something else
   moved it; the boost may buy again when Boost's rule says so. If you want
   it not to, engage the kill switch or stop the
   engine.

## An intraday margin call (IMD)

Since 2026-12-10 IBKR applies FINRA's intraday margin standards to the joint
account, not the pattern-day-trader rule (plan.md section 5, D5). **Day
trades are no longer counted**, and the $25,000 minimum no longer applies;
Reg T's $2,000 minimum still applies to trades on margin.

**The day-trade count is retired for the paper account too** (owner decision,
2026-12-16; ADR 0026, amendment of that date). No counter is built and you
keep none by hand: do not count day trades before a sale, urgent or by hand.
The reason: Boost decides once a day, from the close, so its own rule makes no
same-day round trips. An urgent sale, or a sale by hand, on the day of a buy
can still be one: make the sale anyway, and don't count it. The guard is the
Excess Liquidity alarm above.

**What a call is.** If, at or just after a trade (or a withdrawal) that
lowers Excess Liquidity during the day, the account's maintenance margin is
more than its equity, the largest such shortfall that day is an intraday
margin deficiency, and IBKR sends a call for it the next business day. At
98% SPY there is no borrowing and no call is possible. At 147% a call
would need SPY to fall about 54–57% from the boost buy's price (57.4% at a
25% maintenance rate, 54.3% at 30%), and an IMD is measured only at a
transaction. Long before such a fall the urgent alarm sells back to 98%,
and IBKR's own liquidation would act, so a call is very unlikely.

**What you do when a call arrives:**

1. **Check first, at IBKR:** the account's Excess Liquidity and the call's
   status. Closing trades count toward meeting it, so the urgent alarm's
   sale back to 98%, or Boost's own 5-day exit, may already have met it.
2. **If it is not met, act the same day.** IBKR asks for a call to be met
   promptly, ideally within 3 business days; five is the limit, and a
   deposit takes days to arrive.
3. **Then deposit at least the amount called, or sell SPY back to 98% by
   hand**, following "Selling by hand safely" (stop the adapter, then the
   engine, first, as under "A warning"). A hand sale ends the run: the
   engine's next start is a fresh run whose approval states the book as it
   now is ([restart](../manual/restart.md)). Excess Liquidity rising by the
   amount, from the end of the day of the call's shortfall to the end of a
   later day, also meets it.

**Why it matters.** Calls not met within five business days, once IBKR
judges it a practice (from the fourth, counted across all your Reg T margin
accounts; a call up to the lesser of 5% of equity or $1,000 does not count),
restrict those accounts for 90 calendar days, or until met, from creating or
increasing a debit balance or a short position. For Boost that means no
boost buy while it lasts; sales and holding at 98% are unaffected.

## Before live money

The joint account goes live only after both of these (plan.md section 9,
phase 5):

- the extra full snapshot for an urgent sale
  ([IBKR adapter](../manual/ibkr-adapter.md#the-extra-full-snapshot-for-an-urgent-sale))
  and an engine on rules 1.40.0 or later are installed on the server;
- this runbook has been rehearsed in paper trading with an injected low Excess
  Liquidity reading, handled end to end, the sale during the session
  included. Check in it that IBKR gives a last price for SPY in session: the
  sale is sized from it, and without one the extra snapshot fails (`IBKR gave
  no last price for SPY` in the adapter's journal).
