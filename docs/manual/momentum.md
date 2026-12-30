# Momentum: the IRAs' rule, the order planner and the hard limits

*For the owner. How the momentum rule picks and weights the IRAs' stocks
each month, how a decision becomes orders, which hard limits every order
must pass, and what can go wrong. The finer points have their own
chapters: [momentum universe](momentum-universe.md),
[minimum lot](momentum-minimum-lot.md) and [glide path](glide-path.md).
This chapter puts the whole rule in one place.*

Terms such as net liquidation, mark, broker snapshot, Degraded and the kill
switch are explained in the [glossary](glossary.md).

## Where this stands

The rule, the planner and the limits are built and tested in Go
(`internal/targetweight/momentum`, `internal/targetweight/momentum_run.go`,
`internal/orderplan`, `internal/risklimit`), and parity with the backtest
was checked for the rule itself, the glide path, the minimum lot (D7-L), the
IRA buy delay and buy scaling without a cash buffer ([parity](parity.md)).
Those checks pass on the rules as they stood on 2026-10-19. The Traditional
IRA's engine now runs D7-F at a one-share increment with a 1% cash buffer and
per-order rounding slack. D7-F at increment 1 has its own tests (ADR 0026,
"Amendment (2026-10-18, owner decision): the remaining parity scope").
[Parity](parity.md) reads ADR 0026 point 2's parity rerun as covering
buffered buy scaling, which has its own tests, named there, but no parity
PASS since the buffer.
That parity run is planned (issue #892); until it has passed, the path the
IRA trades on paper is not described as parity-checked. If it fails, what that means for the running IRA
is the owner's decision.
**The Traditional IRA's engine began on the server in dry-run** (2026-10-28)
and has run on IBKR paper trading since 2026-11-30, with no real account
(see the README): the engine program composes a momentum configuration
(`cmd/engine/compose.go`), `deploy/etc/engines/trad-ira.config` is its
dry-run configuration (placeholders for the account and your birth month,
which you name on the server), and a fresh IRA run is approved with the
rebalance its previous run left in progress, or none, and holds until you
clear it ([restart](restart.md); `docs/runbooks/missed-rebalance.md`). The daily data job
writes the Traditional IRA's compact stream each weekday morning
(`ti-data@trad-ira`, [market data](market-data.md), "A job for the IRAs"),
and **its own adapter, `ti-adapter@trad-ira`, delivers it** with IBKR's
account snapshot and a mark and contract for every name the engine can
decide ([IBKR adapter](ibkr-adapter.md), "The IRAs' adapter"), so the engine
had about a week of clean dry-run deliveries (owner decision 2026-11-04) and a
rehearsed month replayed with `-as-of`; its first real month-end, 2026-11-30,
was decided in paper (`docs/runbooks/first-dry-run-day.md`,
"The Traditional IRA"; the config file ships in `dry-run` mode). **The Traditional IRA sends orders to IBKR paper
trading only; no real IRA account trades**, and the Roth IRA is on hold. The reporter and dashboard read the IRA's decimal
holdings and fills. The configuration's hard limits (`max_orders_per_decision`
40, `max_order_fraction` 0.6) and its cash rule and share quantity
(`total-cash`, `fractional`: decisions D5 and D7) are recorded in the
configuration. The owner selected fractional shares (D7-F) on 2026-10-29;
the Traditional IRA's shipped and server configurations use an increment of
`1` share (owner decision 2026-11-29; ADR 0026, amendment of 2026-11-29),
because IBKR refuses fractional stock orders over the API (below). The "one IRA month" walk-through
below gives the dry-run and the paper path side by side in step 5.

## What it is and why

The Traditional IRA runs the momentum "combination" the owner chose on 2026-10-14
(plan decision D1): `research/edge-search/momentum/defensive_v2.py` as the
`F_COMBO` variant configures it (`research/edge-search/build_variants.py`;
plan section 2, "Momentum, combination").

At month-end, Momentum ranks qualifying US stocks by their adjusted return
from 252 sessions ago to 21 sessions ago. It picks up to 25, highest return
first, with at most three per labelled sector. Stocks without a sector label
count toward the 25 only. It gives more weight to steadier stocks and moves
half the stock money into a bond fund when the market's trend turns down.
A bond sleeve sized by the owner's age sits beside it ([glide path](glide-path.md)).

## The rule, step by step

**1. When.** At the close of each month's last trading session. The
orders are for the next session, the first of the new month (plan section
2; `TestMomentumRunDecidesOnTheLastSessionOfEachMonth`). Every month
records one decision, decided or withheld with a reason, so a month is
never skipped silently (ADR 0026, point 1).

If the exchange [cancels the last session](momentum-universe.md#a-session-the-exchange-cancels)
after the previous session has closed, the decision moves to that earlier
close. If the engine cannot make or withhold that decision and refuses the
retraction, it keeps the original calendar. A new retraction for the same
day can still trigger the decision. Resending the identical message returns
the original refusal.

**2. The universe.** Every US common stock (Massive's listing type `CS`)
whose raw close that session is at least $5, ranked by that one session's
dollar volume (close x volume, unadjusted); the top **500** are kept. Ties
in dollar volume go by ticker. How the market's data reaches the engine,
and why the 500 are chosen by the engine's own code, is in
[momentum universe](momentum-universe.md); the data step itself is in
[market data](market-data.md).

**3. The score ("12-1 momentum").** For each of the 500, from its split-
and dividend-adjusted closes: the close 21 sessions ago divided by the
close 252 sessions ago, minus one. That is roughly the past year's return
without the last month. A stock needs 253 closes; one with fewer is
`short-history`. A stock not held with a missing session in its window is
`gap` and is not ranked that month. A stock **you hold** with a missing
session is scored across it, from its last 253 closes within the last 260
sessions, as the backtest did (owner's decision of 2026-10-18, rules version
1.15.0; [momentum universe](momentum-universe.md), "A stock you hold with a
missing day"). This applies to a run fed the compact universe stream, the
one the IRAs are meant to use; a run fed whole-market bars still leaves out
every stock with a gap.

**4. The volatility.** The population standard deviation of the stock's
last 252 daily returns. A stock whose returns were all identical has no
volatility to divide by; it is `zero-volatility` and left out.

**5. Ranking and the sector cap.** Highest score first; equal scores by
ticker. Walk down the list and pick until there are **25**, taking at most
**3** from any one sector. A stock passed over for its sector is
`sector-capped`; one after the book is full is `beyond-top-n`. A stock with
**no sector label** (neither iShares nor Nasdaq labels it) is picked like
any other and counts toward the 25 but toward no sector's 3, as the backtest
did (owner's decision of 2026-10-18, rules version 1.13.0). If more than
20% of the 500 have no label in one month, the labels have failed, and the
month is withheld as `labels-missing` ([momentum universe](momentum-universe.md),
"Stocks with no sector label").

**6. The weights.** Each pick gets a weight in proportion to one over its
volatility, and the weights add up to **98%** of the momentum book (2% is
kept as cash).

**7. Risk-off.** If SPY's last close is strictly below the mean of its last
200 closes (that close included), the market is "risk-off": the picks are
scaled down to half (they add up to 49%) and the other **49% goes to IEF**,
an intermediate Treasury fund (`risk_off_fraction` 0.5). With fewer than
200 SPY closes the month is withheld (`insufficient-trend-history`); a
missing SPY close in the window withholds it as `missing-bars`. The
backtest treated both as risk-on; live trading refuses to guess (ADR 0026,
point 8).

**8. Share quantity (D7-F).** A costly share does not change the picks.
If a buy rounds down to zero, its money stays in cash. The engine substitutes
another stock only when replaying old [minimum-lot](momentum-minimum-lot.md) logs.

**9. The bond sleeve.** The whole book above is scaled to (1 - b) of the
account, and 98% of b goes half to IEF and half to SHY, where b is the bond
share for the owner's age that month. IEF held by both sleeves is one
target, the sum ([glide path](glide-path.md)).

The decision record (`strategy.targets.decided`) lists every one of the
500 with its rank, score, volatility, sector, status and weight, the
risk-off reading and the glide figures, so the
month can be read back in full from the run's journal (one JSON line per
record). `journal-query` has no report of decisions; its `orders` and
`refusals` reports list what followed ([journal-query](journal-query.md)).
The dashboard shows each decision's outcome, withheld reason and targets,
rounded to whole percent ([alerts and dashboard](alerts-and-dashboard.md)).

## From targets to orders: the order planner

The planner (`internal/orderplan`, `PlanIRA`) knows no strategy rule. It
turns the month's targets into orders, valued at the account's net
liquidation and each stock's raw close of the decision session (plan
section 5; ADR 0026, point 2):

1. It takes every instrument held or targeted, in alphabetical order.
2. **Held, with no target:** sell the whole holding.
3. **Not held, with a target:** buy target x net liquidation / price
   shares, rounded to the configured increment.
4. **Held, with a target:** trade only when the holding's weight is **more
   than 25% of its target away** from it (`rebalance_band` 0.25, strictly
   more), and then trade back to the target. So a stock targeted at 4% is
   left alone between 3% and 5%.
5. Under D7-F, every quantity is rounded **toward zero** to the configured
   fractional increment (`1` share in `trad-ira.config`, ADR 0026,
   amendment of 2026-11-29). A trade that rounds to nothing is recorded as
   `strategy.order.skipped` with its reason, never dropped silently.
6. No sell is larger than the holding minus every sell already working. The
   planner and the gate's book take the same count, the gate's: the engine's
   own sells, any sell you placed by hand that IBKR's snapshot lists, and a
   sell you cleared that no IBKR report has ended. If IBKR shows more
   shares still for sale than the program expected, even after a
   cancellation, the [working sell rule](states-and-kill-switch.md#the-one-sale-back-to-98)
   counts what IBKR shows. A sell with nothing left
   to sell is skipped as `held-by-working-sells`
   ([minimum lot](momentum-minimum-lot.md)). Skipped or cut, it pages you
   (`sell of <instrument> held back`; [alerts](alerts-and-dashboard.md),
   "What pages for an IRA"), and the rest of the plan goes on, the buys
   within the cash available. A sell you cleared stays counted until a fresh
   run: neither the clearance nor a later IBKR report releases it (ADR 0026,
   point 2.5, clarified 2026-12-15).
7. **Sells first.** The sells are sent at the decision. The **buys** are
   planned only once every sell has finished (filled, cancelled or refused),
   or at once if there were no sells, because an IRA never borrows: the buys
   are paid from the cash actually there (plan section 5, "IRA execution").
8. **The buy budget** uses total cash: `execution.cash_rule` is `total-cash`
   in both `deploy/etc/engines/trad-ira.config` and
   `deploy/etc/engines/roth-ira.config.example` (owner decision 2026-11-02,
   plan decision D5). Buys spend settled and unsettled cash plus the
   rebalance's realised sale proceeds net of commission, after the sells
   finish, so the account stays invested as in the backtest. The 1% cash
   buffer still applies. The IRA never borrows: if IBKR refuses a buy
   funded by unsettled proceeds, that is an order refused (two in a row
   stop the month's buys), never a borrowing
   (ADR 0026, point 2, "Budget" and "Carried forward", and point 3).
   The real Traditional IRA is a Cash account today (drill checklist,
   correction of 2026-11-29). Under plan decision D5 it is to become an IRA
   Margin account before live, the owner's pending step: a cash account
   needs settled cash for its stock purchases, so until the switch IBKR
   refuses a buy funded by unsettled proceeds. Buying with unsettled sale
   proceeds and selling before they settle can be a free-riding violation
   (IBKR's cash-account documentation, cited in ADR 0026, amendment of
   2026-12-25). For a Cash-type IRA the decided budget source is
   `cash-account` (below): built, but configured nowhere yet, so the paper
   IRA stays on `total-cash` until its remaining slices land. Before live
   the IRA needs either those slices and its configuration switched to
   `cash-account`, or the switch to IRA Margin. A paper fill cannot show
   which type the real account is.
   Anything a newer account snapshot shows has gone is subtracted; a later
   cash increase does not enlarge this rebalance's budget. Cash already in
   the account that no recorded transfer or fill explains yet is left out
   too, until the Flex reader's records explain it, so a credit posted in
   error is never invested (ADR 0019, point 3, amended 2026-10-21).
   `settled-cash` is the alternative: buys use settled cash only, excluding
   the rebalance's unsettled sale proceeds (plan decision D5; ADR 0026, point 2).
   `cash-account` is a third choice for a Cash-type account, from Momentum
   rules 1.52.0 (ADR 0026, amendment of 2026-12-25). It is built but no
   configuration uses it: the paper Traditional IRA and the Roth example
   stay on `total-cash`, unchanged, until the slices that cover unseen sales
   and the settlement calendar land. It needs `execution.account_type: cash`.
   Only these pairs load: `cash` with `cash-account`; `margin` or no
   `account_type` with `total-cash` or `settled-cash`. `cash-account` also
   needs `execution.share_quantity: "fractional"` (D7-F). With
   `"minimum-lot"` (D7-L) the engine and the adapter both refuse it, with
   `execution cash rule "cash-account" with share quantity "minimum-lot" is
   refused: a cash-account configuration is D7-F ("fractional") only`. A
   replayed log is checked the same way (ADR 0026, note of 2026-12-26,
   "cash-account is D7-F only"). No recorded log holds this pair: D7-L was
   refused at start before `cash-account` existed. Under it, a month
   that sells anything buys nothing: each planned buy is recorded skipped
   as `cash-account-sold`, and its weight waits in cash for the next
   month. Two selling months in a row both buy nothing, a cash drag no
   backtest models. A month with no sells buys from total cash minus the
   gross of every sale this run filled in the 7 calendar days before the
   snapshot (rounded up to the cent, no commission taken off), and never
   more than the settled cash when IBKR sends it. A snapshot with negative
   cash buys nothing (`negative-cash`). Sells are never held back. A
   `mode: live` Momentum configuration must state `account_type`. That
   field is your declaration of the account's type: neither the engine nor
   the adapter checks it against the type IBKR reports, so a Cash-type
   account written as `margin` runs on `total-cash` or `settled-cash`, as
   configured, with none of this protection. Check the type at IBKR before you write it. Also,
   `mode: live` with `cash-account` is refused at load until sales this run
   cannot see (a previous run's, a hand sale, a Flex-only sale) are covered.
   Until a later slice, the adapter's cash limit refuses every buy under
   `cash-account`.
   IBKR sends no `SettledCash` for the paper Traditional IRA, in either
   account updates or a one-shot summary. An ended download without that
   row records **settled cash unavailable** in account snapshot **version 7**
   (owner decision 2026-11-14). The adapter stays configured for version 6
   and selects 7 from the reading. Total cash still funds the buy budget
   and the unexplained-cash-drop check, so neither needs settled cash.
   The daily report and dashboard show the absence; no other balance,
   including `SettledCashByDate`, stands in for it. Invalid settled-cash rows
   still stop the read, as do missing total cash or other required balances.
   A switch to `settled-cash` needs a settled-cash source first: version 7
   takes the engine's existing unverifiable-balance halt path (ADR 0019).
   For fractional buys, it also holds back explicit **rounding slack per
   planned buy** (`execution.rounding_slack_per_order`, default **$0.10**,
   bounds **$0.01–$1.00**). Each partial execution settles in cents; this
   allowance covers one cent of per-execution rounding for each possible
   fill up to the configured cap (ten fills at the default). The basket is
   scaled against cash minus the total slack. Planned orders and risk
   decisions record it as `rounding_slack`; the insufficient-cash check
   includes the same allowance, held until the order is terminal.
   The structural **cash buffer** is `execution.cash_buffer_fraction`
   times the decision snapshot's net liquidation: default **0.01** (1%),
   with inclusive bounds **0–0.05**. Before scaling buys, subtract this
   reserve from available cash and floor the budget at zero. Worst-case
   limit-price costs, fees, rounding slack and proportional scaling then
   apply as in step 9 below. A zero budget records buys as skipped with a reason;
   the reserve never delays a risk-reducing sell. The target decision
   records the dollar amount as `cash_buffer`; earlier records without
   it mean zero (ADR 0026, owner decision of 2026-10-31).
9. **Each buy is costed at its worst case**: its shares at the limit price
   (the previous close plus the 5% band) plus a **$2.00** fee allowance per
   order (`execution.max_fees_per_order`; $2.00 is the plan's value,
   pending paper trading; plan section 8). If the
   buys do not fit the budget, every buy is scaled down by the same factor
   and rounded down again; a buy left with no share is recorded as skipped.
   Whether the buys fit is decided by adding their worst-case costs in order
   and comparing the sum with the cash, the same sum the risk gate then
   releases each buy by (rules version 1.41.0 on). The sum is kept in binary
   floating point, so buys that cost the cash to the cent go whole only when
   the sum does not land a hair above it. When it does, they are scaled like
   any others. In old D7-L logs, rounding down could then take a
   share from every buy: 7 shares at $1.03 and 26 at $3.09, with $2 fees
   each, cost $91.55, and against $91.55 of cash 6 and 25 are bought. If the
   scaled whole-share buys are themselves still a hair over, the last buy
   gives up one share at a time until they fit; a buy that gives up its only
   share is recorded as skipped with 0 shares. None of this buys more than
   the cash covers.
   This scaling is not in the backtest.

Every order is a DAY limit order at the band's edge. D7-F records quantities
in decimal shares. As for [Boost](boost.md#the-one-order), the decision,
instrument and side determine the client order ID.

While any order of a rebalance is still working, the next month's decision
is withheld (`rebalance-in-progress`) and nothing more is sent, until IBKR
reports the order finished or you clear it
(`docs/runbooks/missed-rebalance.md`; [operator](operator.md), "A
rebalance clearance").

## The hard limits in plain words

Every planned order, Boost's and the IRAs', goes through the risk gate
(`internal/risklimit`) before it can be released. The limits live outside
the strategy so that a defect in a rule cannot break them (ADR 0026, point
3). Each limit's value is in the account's configuration, under `limits`
and is part of its hash. The cash buffer is not one of these limits: it
shrinks the buy budget before the buys are planned (step 8), and the
gate's cash check then applies to what is left. Values are set so that **every order in the
backtests passes**; a value that refuses a backtested order is a
configuration error.

| Limit | What it checks | Joint account (Boost) | IRAs | On a breach |
| --- | --- | --- | --- | --- |
| Exposure (`max_exposure`) | An order that **increases** exposure must not leave holdings, valued at the previous close, above this share of net liquidation. A sell is never refused by it | 1.5 (150%) | at most 1 (100%): an IRA configuration above 1 is refused | refused; Degraded on the instrument (`margin-exposure`, `ira-exposure`) |
| Orders per decision (`max_orders_per_decision`) | Orders that are not risk-reducing at one decision time | 1 | 40 (`trad-ira.config`) | the plan's buys refused; Degraded (`order-count`) |
| Order size (`max_order_fraction`) | One order's value as a share of net liquidation | 1.5 (150%), equal to the exposure limit ([boost](boost.md#the-hard-limits-for-this-account)) | 0.6 (60%) | refused; Degraded (`order-size`) |
| Price band (`price_band`) | The order's reference price (the previous close) must be within this share of IBKR's last price, recorded beside the mark at or after the close. When IBKR gave no last price it is compared with the mark itself, the official close, which is the same figure, so the check then passes whatever IBKR's price was ([boost](boost.md#the-hard-limits-for-this-account)) | 0.05 | 0.05 | refused; Degraded (`price-band`); an IRA buy with no mark is withheld alone (`missing-mark`), with an urgent page and no degradation |
| Cash (IRAs only) | A buy's worst-case cost, added to those of the buys released before it, must be within the cash the buys started from | — | always | refused; Degraded (`insufficient-cash`) |
| Holding | A sell must not exceed the shares held, net of sells already working, in the engine's book and in IBKR's latest snapshot | always | always | refused; Degraded (`sell-exceeds-holding`, `broker-holding`) |
| Snapshot age (`execution.max_snapshot_age_minutes`) | IBKR's latest snapshot must be no older than this when a sell is checked against it | 30 | 30 (required; 1 to 390 is accepted) | refused, **no state change**, re-planned at the next decision (`stale-broker-snapshot`) |
| A recorded decision | Every order must name a decision recorded in this run | always | always | refused; **Halted** (`undecided-order`): a defect in the program |
| Kill switch | Your own stop | always | always | refused, no state change (`kill-switch`); only the joint account's sale back to 98% still goes |

A **risk-reducing** sell (one that moves the account toward 98% invested
or lower: Boost's exit, a momentum or bond sell) is exempt from the order
count, the order size and the price band, but never from the holding check,
the recorded-decision check or the kill switch (ADR 0026, points 3 and 4).
What Degraded and Halted then stop is in
[states-and-kill-switch](states-and-kill-switch.md); the reasons and what
to do are in `docs/runbooks/halted-account.md`.

The adapter checks the limits again before it calls IBKR (ADR 0026,
point 3; "how the adapter's check is built", 2026-12-12). Today that check
mirrors the engine's: the independent hard limits decided in the ADR 0026
amendment of 2026-12-24 are not built yet. It reads the very
file the engine runs with (`--engine-config`, the engine's `-config`), and
uses it only while the file's configuration hash equals the hash the run's
log records. The file is checked when the adapter starts, once the engine
is listening: if it is missing, unreadable or its hash differs, the adapter
does not start (fail closed), with a stop that says so; and if the run's log
later names another hash, the file is checked again and every order is
refused until it matches. Each order is checked, before "about to send" is
written, the way the engine valued it: against the newest account snapshot
in the engine's log (net liquidation, cash, holdings) and the newest IBKR
marks journalled at or before the input whose reply released the order.
Their age is measured at that input's decision time (its `event_time`: the
session's close for a decision, the snapshot's own time for a sale), the
time the engine valued the order at, and may be no more than
`max_snapshot_age_minutes`. It is never measured at the time the adapter
recorded the input (`recorded_at`) or the time the order goes out. So a
close delivered and recorded the next morning, and its order sent then, is
checked against the close's snapshot at the close, as the engine checked it;
whether the order may still go out at send time is the sender's own clock
check. An IRA's buys, released when its last sell's fill or cancellation
is reported in the next session, are the exception: they are checked as of
the decision's close, the time their tag (`targets-decided:<account>:<time>`)
names, against the snapshot taken at exactly that close, never at the
report's own time, and every other holding is valued at that session's
close, never at a later bar. Their holdings are that snapshot's less the
shares the rebalance's sells filled, each fill counted once however often
it is delivered. Under the `total-cash` rule their cash is the snapshot's
plus those sales' proceeds (rounded down to the cent for fractional shares)
less commission; under `settled-cash` it is the snapshot's settled cash
alone, since unsettled proceeds count for nothing, as in the engine. A sell
fill the engine would refuse (its fill ID reused for a different execution,
more shares sold than the snapshot held, more shares sold than the sell
order's own quantity as its order-status reports record it — the smallest
where they differ, and zero once any one of them cannot be read —
a fill on an order already ended by a cancellation, a rejection or a
retirement, another account, or one that cannot be read) cannot be told
from the engine's log, so the buys are refused (`sell-fills`) rather than guess.
From rules version 1.43.0 the log marks each report the engine refused
(`strategy.input.refused`). A cancellation so marked ended nothing, so a later
fill of that sell counts. A rejection or retirement so marked still ends the
sell for this check, so a later fill of it refuses the buys. A sell fill so
marked refuses the buys: IBKR may have made the trade, and it is in no book. So
does a mark that is damaged ([engine](engine.md), "A venue report the engine
refuses").
So are buys that rest on a sell fill when an order-status report recorded
after that sell was released, or a retirement recorded between the snapshot
and that fill, names no order (its client order ID is missing, empty or not
text): it may be that sell's own, so it is not ignored. One recorded earlier
belongs to another order and does not stop a later rebalance.
Each sell's fills are also bounded by the quantity the engine released it
with: a fill on a sell the engine's log shows no release for, or one taking
the sell past its released quantity, refuses the buys (`sell-fills`), since
the engine refuses it too. This holds for a sell that fills at once, before
IBKR reports it as submitted, which has no order-status report to bound it.
The report must be on a sell of the same rebalance and be dated on the
first trading day after the decision, by New York date: a fill by the time
it executed, a cancellation by the time the adapter received it, whatever
the hour that day. Later, or when the NYSE calendar cannot say which day
that is, the buys are refused (`stale-decision`), so an old decision never
buys days later. This never stops the buys of a sell that IBKR cancelled at
its day's end and whose cancel the adapter first received after midnight,
at a weekend or on a holiday (for example, IB Gateway down from Monday
3:50 p.m. to Tuesday 6 a.m.): those buys are dated by the sell's own
session, so the adapter retires them as session over before this check,
sends nothing, goes on, and you get the routine "retired (session over)"
message ([order lifecycle](order-lifecycle.md), "An order IBKR can never
accept"; ADR 0026, release-dating note of 2026-12-11). As in the engine, each order the reply released before this one
moves the account the next is checked against: a sell lowers its holding,
and a buy adds its shares and, for an IRA, takes its cost out of the cash.
So two buys that each fit alone but not together are refused at the second.
The adapter adds up the buys' worst-case costs itself, in the order they were
released, and compares the sum with the decision's cash plus, under
`total-cash`, the sells' proceeds. A sum equal to that cash goes and one cent
more is refused. The engine compares against less: it also takes off the cash
buffer and any cash a newer snapshot shows gone, and adds the rounding slack to
each fractional buy. The adapter leaves those out, so its check is the looser
of the two. A restart part-way through the buys makes the same sum again from
the same reply.
Any price that is not a finite positive number (in the snapshot, a mark or
the release) is never used: an order that needs it is refused.

| Adapter limit (`adapter-limit:<name>`) | What it checks |
| --- | --- |
| `max-order-fraction` | the order's value at its reference price, over net liquidation, is no more than `max_order_fraction` (not checked for a risk-reducing sell) |
| `price-band` | the order's reference price is within `price_band` of IBKR's latest mark (its last price when it carries one) |
| `max-orders-per-decision` | the reply's orders for one decision (its tag), not counting risk-reducing ones, are no more than `max_orders_per_decision`; over it, the decision's buys are refused, as in the engine |
| `max-exposure` | a buy leaves the holdings (at the order's reference price for its own stock, the session's official close for any other, as the engine values them; IBKR's last price is used only for the band) and the order, over the snapshot's net liquidation, at no more than `max_exposure` (100% for an IRA, 150% for the joint account); a sell is never refused by it |
| `unvalued-holding` | a buy when another holding has no close to value it at (the engine refuses it too) |
| `release-figures` | an order that is not risk-reducing whose release carries no usable reference or limit price, or a reply with a release that cannot be read; a risk-reducing sell needs neither and goes |
| `cash` | an IRA buy's cost at its limit price plus `max_fees_per_order` fits the snapshot's cash under the configured cash rule (for buys released by a sell's report under `total-cash`, plus the sells' proceeds less commission; under `settled-cash`, no proceeds), less what the reply's earlier buys may cost |
| `sell-fills` | buys released by a sell's report when one of the rebalance's sell fills is one the engine would refuse or cannot be read (above), including fills past the sell's quantity in its order-status reports: which fills the engine counted is not known, so the buys are refused. Fills on a sell with no release in the engine's log, or past its released quantity, are refused too |
| `stale-decision` | buys released by a fill or cancellation report that is not on a sell of their own rebalance, or not on the first trading day after their decision (above); buys whose sell's session is over are retired as session over before this check, never refused by it |
| `risk-reducing-flag` | an order the engine marks `risk_reducing` is one the adapter reads the same way: a sell of no more than the snapshot's holding. Only that direction is refused: an order the engine calls increasing gets the increasing checks above, even if the snapshot alone would call it risk-reducing (the engine also counts working sells). With no snapshot to read, a sell the engine calls risk-reducing goes, so the sale back to 98% is never stopped here |
| `mark-unavailable`, `net-liquidation-unavailable` | an order that is not risk-reducing, with no usable mark or no usable net liquidation (no snapshot at or before its input, or one too old at that input's decision time), is refused; a risk-reducing sell needs neither |
| `configuration` | the engine's configuration could not be used (above). This is not a fault of the order, so it is not retired: fix `--engine-config` and start the adapter again |

A risk-reducing sell is exempt from the order size, the band, the count and
exposure, as in the engine (ADR 0026, point 3). The holding check, snapshot freshness for sells, the kill
switch and the recorded-decision check are checked once, by the engine
only: they need the engine's journal state, which the adapter does not hold.

The engine checks every one of these first, so a refusal here means a
defect in the order path. The adapter does not send the order and **stops
at it**, as for an order IBKR can never accept: the refusal, with the
limit's name, is in `PENDING_FILE.refused`, the adapter's stop names the
order and the retire command, and, since the order never reaches IBKR, the
reporter pages you urgently, "order ... not acknowledged" ([paper
trading](paper-trading.md), "What can go wrong"). Nothing makes the account Degraded by itself. Read the
refusal, find the defect, then retire the order with `relay.py retire`
([operator](operator.md), "Retiring an order the adapter can never send")
and start the adapter. For `configuration`, the order is not at fault and
is **not** retired: put the right file in place and start the adapter
again; the stop says so.

**Install note** for this check: the units that carry `--engine-config`
and the adapter code that reads it go in together, in one install of the
matching program (an adapter build without this check refuses the unknown
`--engine-config` argument and does not start; a unit without it leaves
the new code refusing every order). Restart the adapters only inside the
trading day's 14:30–20:35 UTC window, never around the close or overnight
([first paper order](../runbooks/first-paper-order.md), D15). `--engine-config` stays required: the
command refuses to start without it, and a wrong file stops the start
(fail closed). Before the install, make sure each unit points at the file
its engine runs with (`/etc/trend-investing/engines/<instance>.config`). If
the check fails closed, paper sending stops and pages: that is intended.

The adapter values the order from the same snapshot, marks and net
liquidation the engine decided on, so a buy the engine passed close to a
limit (Boost's 147% against 150%) passes here too. A refusal is therefore a
real defect in the order path, and it fails closed.

## One IRA month, end to end

Before IRA paper trading, [plan.md §9 Phase 3](../live-trading/plan.md#9-phases)
requires one real month-end decided cleanly plus one rehearsed month
(2026-10-28 owner decision). Use [shadow replay](shadow-replay.md#rehearsing-an-ira-month)
on the server with the installed engine, a copy of the selected log and
the recorded start time. Require its PASS and the separate recorded month
checks.
For the Traditional IRA the owner replaced the real month-end with about one
week of clean dry-run deliveries (2026-11-04), so its first real month-end,
2026-11-30, was decided in paper.
Follow [Rehearsing a month](../runbooks/missed-rebalance.md#rehearsing-a-month)
and record both halves in the [IRA drill checklist](../runbooks/ira-drill-checklist.md).
Each account paper-trades on its own paper login (2026-11-03, superseding the
2026-10-29 sequencing on one paper account).
The owner recorded the real Traditional IRA as a **Cash** account with
fractional trading enabled ([drill checklist](../runbooks/ira-drill-checklist-trad-ira.md),
correction of 2026-11-29). The shipped planner uses `total-cash` for buys
(`deploy/etc/engines/trad-ira.config`, ADR 0026, point 2, "Budget"), which
assumes the IRA Margin account plan decision D5 chose. Before live the IRA
needs either the account switched to IRA Margin, the owner's pending step
under D5, or the `cash-account` budget source finished and configured
(ADR 0026, amendment of 2026-12-25; step 8 above).
It uses D7-F with an increment of one share (ADR 0026, D7-F amendment and
amendment of 2026-11-29). Only D7-F is accepted at start. The engine
refuses `"minimum-lot"` (D7-L) and keeps that rule only to replay
[recorded logs](momentum-minimum-lot.md).

With D7-F (`execution.share_quantity: "fractional"`), the engine plans
fractional quantities for both phases. It divides each trade value by the
reference price and rounds down to `fractional_increment` (the engine's
default is `"0.0001"` share; the Traditional IRA ships `"1"`), then rounds to that increment again if cash scales the
buys. A costly share does not cause the D7-L minimum-lot substitution.
For example, at an increment below one share (not the Traditional IRA's;
IBKR refuses such orders over the API, below), an order for 7.25 shares
filled by 3.5 would leave exactly 3.75 outstanding. The journal records these as integer ten-thousandths with
`quantity_scale: 10000`; the incomplete-sell page shows decimal shares.
The adapter reads IBKR quantities as exact decimals, refuses more than four
decimal places, and journals the scale with the integer units. The reporter,
dashboard and probe read these records; an account configured for whole
shares refuses a fractional holding. The paper gate still controls sending.
Boost keeps its whole-share behavior.

**IBKR refuses fractional orders over the API.** On 2026-11-29 an IBKR
what-if order (checked and priced by IBKR, never placed) on the Traditional
IRA's paper login was refused for 0.5 share of SPY with error 10243,
"Fractional-sized order cannot be placed via API", while 1 share, and
1.0000 and 2.0000 shares written as decimals, were accepted. So the IRA
keeps D7-F with `fractional_increment: "1"`: every buy, sell and
cash-scaled buy is a whole number of shares, and a pick worth less than
one share is skipped (`below-increment`), never rounded up. The adapter
stays at `account_snapshot_version` 6, whose version-7 fallback the paper
IRA needs because IBKR reports no settled cash for it; version 4 (D7-L)
requires settled cash. At this increment a holding of less than one share
(from a fill at a finer increment, a dividend reinvestment or a hand trade)
is never sold: each month skips it as `below-increment`, so sell it by hand
([states and kill switch](states-and-kill-switch.md#selling-by-hand-safely)).
Should a fractional order still reach IBKR (a configuration with a finer
increment), the adapter reads IBKR's error 10243 as that order's refusal:
the order ends as refused (`invalid`) with IBKR's reason, the same as IBKR's
code 201 rejection, so it neither stays working nor stops the adapter
([IBKR adapter](ibkr-adapter.md), "Reports"). Not yet observed against
IBKR: only a what-if order was checked, so the order of IBKR's messages
for a placed fractional order is unconfirmed. The adapter takes the refusal
and an Inactive or Cancelled status in either order only while IBKR has not
shown the order (no openOrder yet); after IBKR has shown it, such a status
before the refusal stops the adapter, fail closed, and you reconcile the
order. Replacing a refused
fractional order with the whole-share one is not built yet.

Before starting the IRA, enable fractional trading for that account in IBKR
(needed only at an increment below one share; the Traditional IRA's increment
of one share sends whole shares) and keep dividend reinvestment (DRIP) off. A dividend reinvestment would
change the holding outside the engine's orders and require reconciliation.
See the [first dry-run runbook](../runbooks/first-dry-run-day.md), I-1 and I-8,
for configuration and the same-day probe.

The last column says whether each step is built.

| # | When | What happens | Built? |
| --- | --- | --- | --- |
| 1 | each session, the next morning | The data job records the whole market, the latest session's universe and sector labels, and writes SPY's, IEF's, SHY's and every holding's bars, the holdings read from the engine's own log ([market data](market-data.md), "A job for the IRAs"). | Built for the Traditional IRA: `ti-data@trad-ira`, weekday mornings at 06:15, 07:15 and 08:15 New York |
| 2 | the morning after the last session of the month | The same job writes the compact stream, exactly as `encode --ranker`: bars for the named instruments, the universe snapshot, and the 500 ranked stocks' price histories ([momentum universe](momentum-universe.md)). | Built |
| 3 | the same morning | The IRA's own adapter, `ti-adapter@trad-ira` (client ID 12), reads the account once and delivers that stream behind it: the account snapshot the engine reads (version 6 for D7-F, or 7 when settled cash is unavailable: exact scaled positions, net liquidation and total cash from the same reading), and, before the session's close, a mark for every name the engine can decide, each ranked stock at its universe close and SPY, IEF, SHY and the holdings at their bars, each with the IBKR contract the adapter resolved for it by name; a name IBKR cannot resolve to one US-dollar stock gets no mark ([IBKR adapter](ibkr-adapter.md), "The IRAs' adapter" and "Contracts and marks for an IRA"). The morning reading stands for the close only with the IRA's own Flex executions proof (`ti-flex@trad-ira`, 05:45, 06:45, 07:45). | Built; the order to start the engine, its warm-up, the adapter and the same-day probe is `docs/runbooks/first-dry-run-day.md`, "The Traditional IRA" |
| 4 | at the close | The engine decides the month and plans the sells, checked against the limits; a buy for a name without a mark as of the close is refused (`missing-mark`) and recorded as a withheld pick. Its allocation stays in cash for the month; the account stays Normal and the other buys proceed subject to the other limits. | Built and tested on recorded inputs, and against the real IRA adapter with the scripted Gateway |
| 5 | next session | In dry-run: nothing is sent; the engine records a synthetic cancel for each order it releases, so the buys are planned at the same close from the snapshot's total cash. In paper (the IRA's mode since 2026-11-30): the adapter sends the sells; when every sell has finished, the engine plans and releases the buys under `execution.cash_rule`. With the selected `total-cash` choice, these sells' realised proceeds net of commission fund the buys (owner decision 2026-11-02, plan decision D5; ADR 0026, point 2). When the last sell ends by IBKR's end-of-day cancel, its report reaches the engine after the close, so the buys it releases are retired as session over, never sent late: the buys are dated by the sell's own session (the next session, for sells released on a holiday morning such as New Year's Day), however late the adapter receives the cancel (after midnight, at a weekend, on a holiday), and they are retired before the adapter's hard-limit check, so the adapter goes on and you get only the routine "retired (session over)" message; the next decision plans afresh ([order lifecycle](order-lifecycle.md), "An order IBKR can never accept"; ADR 0026, amended 2026-12-05, release-dating note of 2026-12-11). Sending ends 5 minutes before the close (3:55 p.m. New York, 12:55 p.m. on an early close): buys released when the last sell finishes within those 5 minutes are retired as session over the same way, never sent (your decision of 2026-12-10; ADR 0026, amended 2026-12-10). | Built: dry-run rehearsed, and the IRA on IBKR paper trading since 2026-11-30 (its first month-end rebalance was sent and filled on 2026-12-01, per the README). The sender takes a configured `con_ids` contract, or the latest version-3 mark contract for that stock before the release in the engine's durable log. Conflicting IDs, invalid recorded contracts and no contract are refused ([IBKR adapter](ibkr-adapter.md), "Contracts and marks for an IRA"). No real IRA order is sent before the limited-live gate (AGENTS.md rule 5) |
| 6 | after | Fills come back; the reporter and the dashboard show the month. | As for Boost ([boost](boost.md#one-boost-day-from-the-data-to-ibkr-and-back)) |

A missing mark is a per-pick exception, under ADR 0026's amendment of
2026-10-29. The decision keeps the intended target weight and records the
withheld instrument, `missing-mark`, and the adapter's exact failure detail.
Its unbought allocation is not redistributed, and a later mark does not
restart that pick during the month, including while the sell phase completes.
Other limit breaches still degrade the account as before.

The adapter asks an unended contract lookup twice within one reading attempt.
If the morning reading must be attempted again, it re-resolves every name
still unresolved, including a name IBKR refused on the earlier attempt. A
resolved name is cached within that reading on the unchanged connection.
The final delivered reading journals the unresolved reason: `transient` for
an unanswered lookup that timed out, `final` for an IBKR refusal or an
unresolvable/ambiguous name. An older input with no reason is reported as
`unknown`, never guessed. IBKR's last-price request remains bounded by
`mark_timeout`; its absence alone does not remove a resolved official-close
mark, which can still feed the price band.

The urgent page is `<account>: <instrument> withheld this month (missing mark:
<transient|final> …)`, with the recorded detail. It is one incident per month
and instrument, repeated until acknowledged. Acknowledging it stops reminders;
it does not buy the pick. See [alerts and dashboard](alerts-and-dashboard.md),
"What pages for an IRA".

## What can go wrong, and what the program does then

Every one of these refuses or withholds rather than guess. Alerts come from
the reporter ([alerts and dashboard](alerts-and-dashboard.md)); `<account>`
is the account the IRA's configuration names. An **urgent** alert pages
you; a **routine** one only informs. A wholly withheld month pages as `<account>: rebalance withheld (<reason>)`, urgent whatever the reason, once per month and reason, repeating until acknowledged; its text says held positions and orders are unchanged. A withheld pick has its own page as described above. The IRA has its own reporter instance (`ti-reporter@trad-ira`, timer enabled; [server](server.md)), so these alerts reach you for the IRA; the same-day probe (`docs/runbooks/first-dry-run-day.md`, I-8) names the
latest decision and any `missing-mark` refusal.

| What you see | What the program does | What you do |
| --- | --- | --- |
| `<account>: <instrument> withheld this month (missing mark: <transient\|final> …)` (urgent, repeated until acknowledged) | Only this pick's buy is withheld. Its unbought weight stays in cash for the month; the account is not degraded by the missing mark, and other buys still face every limit | Check the exact lookup reason and the instrument at IBKR; acknowledge the page after checking it. There is no mid-month catch-up |
| The Traditional IRA's engine will not start, saying `glide birth value must be YYYY-MM with a month 01-12` | The shipped `trad-ira.config` names the placeholder `YYYY-MM`, never your birth month, so the engine refuses rather than decide from a made-up age. Nothing is recorded | Name your birth year and month on the server ("Starting the Traditional IRA's engine in dry-run", step 2) |
| The Traditional IRA's engine will not start, saying `score lookback ... above the operational ceiling 100000` or `trend closes ... above the operational ceiling 100000` | The engine checks both lengths before recording anything. The history request also fails, even on a day with no decision. The 100000-session ceiling (about 400 years of daily bars) guards against typos. The shipped values are 252 for `score_lookback` and 200 for `trend_closes` | Correct the length and start the engine again. Nothing was recorded, so the start goes on as intended: a resume continues its log if the corrected configuration is the one that log was recorded under. A configuration different from the recorded run's needs a fresh run you approve, as [restart.md](restart.md) describes. If the data job's warm-up reported `holds fewer sessions than the ... closes of the trend`, check the history span against the corrected `trend_closes` and rerun warm-up. Neither failure leaves an input awaiting a reply. If the adapter reports "awaits its reply from an earlier engine run", follow [the instructions for that earlier run](ibkr-adapter.md#every-stop-and-the-command-that-settles-it) |
| `ira-exposure`. Alert: `<account>: order refused (ira-exposure)` (urgent), its text naming the exposure after the order and the limit; then `<account>: engine degraded (risk-limit-breached)`, which repeats until you acknowledge it | The risk gate refused a buy that would have left the account's holdings, valued at the previous close, above `max_exposure` (at most 1: an IRA never borrows). Nothing was sent for it. The account is Degraded on that instrument: no buy goes, and the instrument is frozen | Compare holdings, cash and net liquidation at IBKR with the refusal's figures (`journal-query refusals`). Follow `docs/runbooks/halted-account.md`; the way out is a fresh run you approve ([restart](restart.md)) |
| `insufficient-cash`. Alert: `<account>: order refused (insufficient-cash)` (urgent), naming the buy's worst-case cost and the cash available; then `<account>: engine degraded (risk-limit-breached)`, repeating until acknowledged | The gate refused a buy whose worst-case cost (its shares at the limit price rounded up to cents, plus the fee allowance and fractional execution rounding slack) added to those of the buys released before it, exceeds the cash the buys started from. The planner already scales buys to fit the budget by the same sum, so this means the cash changed between the plan and the check. Degraded on that instrument | Check cash at IBKR against the last account snapshot. Follow `docs/runbooks/halted-account.md` |
| `no-eligible-names`. Alert: `<account>: rebalance withheld (no-eligible-names)` (urgent) | The month is withheld: no stock in the ranked 500 could be picked (every one short of history, with a gap, or without volatility), and none was skipped as unaffordable. The book is kept; nothing is ordered | Check the month's data step: the universe snapshot and the ranked stocks' price histories ([momentum universe](momentum-universe.md), [market data](market-data.md)). The next month decides as usual |
| `insufficient-trend-history`. Alert: `<account>: rebalance withheld (insufficient-trend-history)` (urgent), saying SPY has fewer than 200 closes | The month is withheld: the risk-off test needs 200 SPY closes. The backtest treated this as risk-on; live trading refuses to guess (ADR 0026, point 5). The book is kept | Feed the run a stream that starts at least 200 sessions before its first decision. A run already started cannot gain history it was not given: start a fresh run with a longer history ([restart](restart.md)) |
| Alert `<account>: rebalance withheld (missing-bars)` (urgent): a held or targeted instrument, or SPY in its 200-close window, has no bar, or the month's last session never closed | The month is withheld; nothing is ordered. Explained in [engine](engine.md), "What can go wrong" | Fix the feed. The next month decides as usual; there is no mid-month catch-up (`docs/runbooks/missed-rebalance.md`) |
| Alert `<account>: rebalance withheld (stale-account-snapshot)` (urgent) | No account snapshot as of the close: withheld. See [engine](engine.md), "What can go wrong" | Check the adapter and the Gateway (`docs/runbooks/gateway-login.md`) |
| Alert `<account>: rebalance withheld (missing-universe)`, `(histories-missing)` or `(labels-missing)` (urgent) | The month is withheld, the book kept. Explained in [momentum universe](momentum-universe.md), "What can go wrong" | As that chapter says |
| A trade is too small to place | The order rounded down to zero, either before or after scaling buys to fit the budget. | Check the value and increment in [the skip record](momentum-minimum-lot.md). |
| `rebalance-in-progress`. Alert `<account>: rebalance withheld (rebalance-in-progress)` (urgent): last month's rebalance is still working | The month's decision is withheld and nothing more is sent until IBKR reports every order of the rebalance finished or you clear it. An order settled `--never-sent` never finishes, so it holds the next rebalance until you clear it ([paper trading](paper-trading.md), the row "The link stayed down past the end of the order's day") | `docs/runbooks/missed-rebalance.md`; [operator](operator.md), "A rebalance clearance" |
| The sells finish but `journal-query orders` shows smaller buys than planned, or a buy recorded as skipped | The buys were scaled down to fit the cash; a buy left with no share is recorded as skipped | Nothing; the next month decides afresh |
| `journal-query orders` shows a sell failed or was cancelled part-filled | The buys wait for every sell to finish, then are budgeted under `execution.cash_rule`; the selected `total-cash` choice includes only these sells' realised proceeds net of commission (owner decision 2026-11-02, plan decision D5; ADR 0026, point 2). Nothing is ever borrowed. When the last sell ends by IBKR's end-of-day cancel, the buys released after the close are retired as session over, never sent the next day, however late the adapter receives the cancel (after midnight, at a weekend, on a holiday): they are dated by the sell's own session and retired before the adapter's hard-limit check, so the adapter goes on, and the next decision plans afresh; so are buys released within 5 minutes before the close (your decision of 2026-12-10) ([order lifecycle](order-lifecycle.md), "An order IBKR can never accept") | Check the order at IBKR; for buys retired as session over, nothing more |
| Any other refusal: `<account>: order refused (order-count)`, `(order-size)`, `(price-band)`, `(sell-exceeds-holding)`, `(broker-holding)`, `(stale-broker-snapshot)`, `(undecided-order)` or `(kill-switch)` | Refused; the state that follows (Degraded, Halted or none) is in the hard-limits table above. Explained in [states-and-kill-switch](states-and-kill-switch.md), "What can go wrong" | `docs/runbooks/halted-account.md` |
| A fresh run started while a rebalance was working | `operator approve` states the rebalance in progress in the approval, the engine checks it against the previous log, and the fresh run sends nothing for it and withholds every month as `rebalance-in-progress` until you clear it (ADR 0026, point 5). From Momentum 1.48.0 a broker snapshot that still lists one of the carried `tw-` orders stops the run for a person, as this run never released it | Before you start the run, have every carried `tw-` order finished or cancelled at IBKR ([IBKR lists an order, and its retirement](#ibkr-lists-an-order-and-its-retirement)); then `docs/runbooks/missed-rebalance.md`, "A restart mid-rebalance" |

### IBKR lists an order, and its retirement

**Before a Momentum fresh run**, check the IRA's open orders in IBKR for
client order IDs starting with `tw-`. Cancel those orders or let them finish
first. Confirm none is still working or awaiting cancellation, then check
the resulting holdings and cash before approving the run.

From Momentum 1.48.0, each new broker snapshot that reaches the strategy
for this account must pass two more checks (ADR 0026, points 2 and 5,
2026-12-24). A repeated field in an open-order row makes the evidence
ambiguous. Every literal lowercase `tw-` ID must appear in an earlier
release in **this run**. The first snapshot and later snapshots count
alike. A plan, a refused order or a rebalance carried over from another
run supplies no release, even after you clear the rebalance. A legitimate
working order from the last run or a hand order using that prefix can
therefore stop the run. The prefix alone says nothing about who placed it.

From rules version 1.47.0, an IBKR broker snapshot that the engine accepted
shows that a released order reached IBKR when one of its open-order rows has
that order's account, client order ID and instrument exactly (ADR 0026,
point 2, note of 2026-12-24). The engine never retires such an order as never
sent, whether the adapter asks (session over) or you do (`--never-sent`),
even if no fill or status report arrives and later snapshots leave it out.
It refuses the retirement and marks the refusal in the log; the order stays
working and holds the rebalance until IBKR reports it finished or you clear
it. Other orders of the same rebalance still retire. A row on another
instrument or account, or under another client order ID, supplies no
evidence against retiring this order.

| What you see | What the program does | What you do |
| --- | --- | --- |
| `this run has no release for <id>` or a duplicate key in an open-order row | The engine refuses the whole snapshot before counting any row, records the refusal and stops. Approval checks even older logs in order and can refuse an unmarked snapshot for the same reason. | Keep the engine and adapter stopped. Check the order at IBKR. Keep the log and the adapter's pending input unchanged and [stop for a person](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation): there is no built route on from that log yet. Open an issue. |
| A retirement refused with `... which a venue record names, so it was sent or may have been` | The order is not retired; it is still working and holds the next rebalance as `rebalance-in-progress` | Check the order at IBKR. Once IBKR has filled or cancelled it, its report ends it; if it is gone at IBKR with no report, clear the rebalance (`docs/runbooks/missed-rebalance.md`, "A restart mid-rebalance") |
| A broker snapshot refused with `lists order <id>, which was retired as never sent` | The snapshot is refused and counts for nothing, the refusal is marked, and the run stops for a person: `-resume` and `-approval` both refuse the log ([restart](restart.md), "When the engine refuses a broker snapshot or reconciliation") | Keep the run stopped. Check order `<id>` at IBKR and cancel it there. There is no built way to restart from this log yet: open an issue and leave the log unchanged |
| A fresh run's approval refused with `... cannot be read back: broker snapshot ... lists order <id>, which was retired as never sent ... No run starts from this log` | `operator approve` and the engine read the log back by the same check and refuse it, so no fresh run starts from it ([restart](restart.md), "Starting a fresh run") | As the row above: keep the run stopped, settle order `<id>` at IBKR, leave the log unchanged and open an issue |
| A fresh run's approval refused with `... it ends with orders of two rebalances not terminal, ... because its run retired order <id> as never sent though a venue record earlier in the log names it, as rules before 1.47.0 did ...` | The log was recorded under rules before 1.47.0, whose run retired order `<id>` after an IBKR snapshot had listed it. Read back by the rule of 1.47.0 the order is still working, beside a later rebalance's orders, so the log reads as no single rebalance in progress and is refused rather than guessed | Keep the run stopped. Check order `<id>` at IBKR and cancel it there. Leave the log unchanged and open an issue: no run starts from this log yet |

The exact retirement check takes precedence over an unexplained ID in
another row. A local ID on another instrument does not show that order as
sent, so it never bars the order's retirement as never sent. A `tw-` ID this run never released stops it on **any**
instrument. Neither check uses the snapshot's time to infer order
identity. The engine cannot distinguish an old order if it has already
released that ID again. Missing or altered references, missing snapshots
and [delivery failures](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation)
can also leave an order undetected.

For [shadow replay](shadow-replay.md), the declaration in
`cmd/engine/testdata/shadow-replay-declared/1.48.0.json` covers only
new Momentum refusal records matching
`input-refused:ibkr:account.broker.snapshot:*`. Use it with `-expected`
to examine copied logs from earlier rules. Check each reason against the
listing checks above. The pattern can also match unrelated snapshot
refusals, and the refusal of a reconciliation the adapter derives from a
snapshot (its ID extends the snapshot's), so a declared mark is not by
itself a listing refusal. Replay compares
the stopping group and nothing later. A stopped replay under the newest
recorded rules still fails even if every record matches or is declared.
Boost is on 1.49.0.

The committed 1.48.0 shadow-replay logs
(`cmd/engine/testdata/shadow-replay/momentum-1.48.0.log` and
`momentum-1.48.0-held.log`) hold no broker snapshot, so they do not cover
the listing rule: replaying them proves only that the rest of a run is
unchanged. The listing rule is covered by the unit tests
(`internal/targetweight`, `internal/restart`) and the engine tests
(`cmd/engine`).

## Starting the Traditional IRA's engine in dry-run

Dry-run sends nothing to IBKR, ever. On the server, over Tailscale SSH, from
the checkout, once the build with this slice is installed (`sudo ti-release
<tag>`):

1. `git pull`, then `sudo deploy/provision.sh services`. It installs
   `/etc/trend-investing/engines/trad-ira.config` (there is none yet) and
   keeps your `boost.config`, putting the shipped one beside it as
   `boost.config.example`. Check: `sudo grep -c '"account_id": "joint"'
   /etc/trend-investing/engines/boost.config` prints `0`.
2. Name your birth year and month (the glide path counts your age from it;
   the repository holds only `YYYY-MM`), and, if `accounts/trad-ira.env`
   holds the IRA's paper number, the account, as Boost's step 1 does
   (`docs/runbooks/first-dry-run-day.md`): `sudo sed -i
   's/"birth": "YYYY-MM"/"birth": "1975-06"/'
   /etc/trend-investing/engines/trad-ira.config` with your own year and
   month. A dry-run may keep the placeholder account `trad-ira`; a paper run
   may not. Never put either value in the repository.
3. Write the run's start: `sudo -u ti-trader tee
   /var/lib/trend-investing/engines/trad-ira/run.env` with
   `TI_RUN=demo-<today>`, `TI_AS_OF=2025-01-02T21:00:00Z` (the synthetic
   month's first close) and an empty `TI_RESTART_ARGS=`.
4. `sudo systemctl start ti-engine@trad-ira`, then `sudo journalctl -u
   ti-engine@trad-ira -n 3` shows `listening on /run/ti-engine-trad-ira/engine.sock`.
5. Replay the synthetic month (`cmd/engine/testdata/momentum-month.jsonl`,
   invented prices only) as the adapter would: `sudo install -m 0644
   cmd/engine/testdata/momentum-month.jsonl deploy/feed-month.py /tmp/`, then
   `sudo -u ti-trader python3 /tmp/feed-month.py --socket
   /run/ti-engine-trad-ira/engine.sock --log
   /var/lib/trend-investing/engines/trad-ira/demo-<today>.log --config
   /etc/trend-investing/engines/trad-ira.config --month
   /tmp/momentum-month.jsonl`. Expect one line,
   `2025-01-31T21:00:00Z strategy.targets.decided withheld histories-missing`:
   the month's decision is recorded withheld, since the real rule wants 200
   SPY closes and the 500 ranked stocks' histories a month does not hold,
   and nothing is planned or sent. It prints no account number. Invented
   prices must never become a paper or live account's facts, so the feed
   checks before connecting that the configuration and the log's own
   configuration input both say dry-run and name the same account; a
   missing, empty or non-text account on either side is refused.

   In the configuration and every log line from the header through that
   input, the feed refuses a repeated key, a non-ASCII key, non-finite
   numbers and incomplete or unreadable JSON. In one object, both `mode`
   followed by `mode` and `mode` followed by `Mode` are ambiguous. The feed
   rejects non-JSON constants such as `NaN` and `Infinity` as well as valid
   JSON numbers such as `1e400` that overflow a float. Integers may have
   up to 4,300 digits unless Python sets a lower limit; a longer one is
   refused as "an integer longer than the feed reads". Each of these
   refusals names the file and the fault without printing the file's
   contents. A configuration or log that is not UTF-8 text also stops the
   feed before it connects, but with Python's own decoding error.
6. `sudo systemctl stop ti-engine@trad-ira`, then `sudo journalctl -u
   ti-engine@trad-ira -n 3` shows `wrote .../demo-<today>.journal`: the run
   stopped cleanly. `sudo grep -c '"withheld_reason":"histories-missing"'
   /var/lib/trend-investing/engines/trad-ira/demo-<today>.log` prints `1`:
   the durable log holds the withheld month, and `sudo -u ti-trader
   journal-query orders` on it lists no order.
7. Move the demo's `demo-<today>.log`, `.journal` and `run.env` unchanged into
   `/var/lib/trend-investing/engines/trad-ira/demo/` (the engine reads only
   the folder's root), so the IRA's real first run is a first run, not a
   fresh run after the demo.

The same steps are rehearsed in a container by `deploy/rehearse.sh`, which
fails unless the feed prints exactly the one line of step 5, and in
`cmd/engine` by `TestTheShippedIRAConfigurationRecordsTheMonthWithheld`.

## What backs this

- Plan sections 2 ("Momentum, combination"; "Bond sleeve and glide path"),
  4 (universe and sectors), 5 ("IRA execution", hard limits) and 10
  (decisions D1, D2, D5, D7, D8); ADR 0026, points 1 to 5 and 8, and its
  amendments of 2026-10-17 and 2026-10-18, and those of 2026-10-30
  ("D7-F engine implementation reading for the owner", with "Per-execution
  rounding reserve"), 2026-10-31 ("owner decision — momentum IRA cash
  buffer") and 2026-11-29 ("owner decision — the Traditional IRA's D7-F
  increment is one share").
- D7-F at increment 1, the 1% cash buffer and the rounding slack, which no
  parity run covers ([parity](parity.md), "What no parity run covers"):
  in `internal/orderplan`
  `TestFractionalIRAWholeShareIncrementPlansWholeShares`,
  `TestFractionalIRAPlansExactTicks`, `TestCashBufferBudget`,
  `TestFractionalScalingCashBelowRoundingSlack`,
  `TestRoundingSlackCoversFourPartialExecutions` and
  `TestRoundingSlackBasketCoversEverySplitUpToCap`; in `internal/targetweight`
  `TestCashBufferBuyPhase`, `TestCashBufferDecisionAndSells`,
  `TestCashBufferZeroAndHistoricalReplay` and
  `TestRoundingSlackHeldUntilLastExecution`; in `internal/event`
  `TestDefaultCashBufferAppliesOnlyToAMomentumConfigurationWithoutOne`; in
  `internal/report` `TestShippedIRAUsesFractionalShares`; in `cmd/engine`
  `TestFractionalEngineMonth`. `TestADryRunEngineDecidesASyntheticIRAMonthAndStopsCleanly`
  runs increment 1, the default buffer and the rounding slack together in
  one synthetic month, but does not check each one's effect on sizing or
  the reserve. `internal/parity` `TestTheD7FSizingCheckIsTheShippedTradIRAConfig`
  reads the buffer out of the shipped `trad-ira.config` and checks it.
- The rule, in `internal/targetweight/momentum`:
  `TestRankUniverseKeepsCommonStockAtOrAboveTheFloorByDollarVolume`,
  `TestScoreNeeds253ClosesNot252`,
  `TestScoreLeavesOutANameWithAGapInItsWindow`,
  `TestScoreMarksZeroVolatility`,
  `TestTrendRiskOffOnlyStrictlyBelowTheMeanIncludingTheLastClose`,
  `TestTrendWithheldOnShortOrGappedSPY`,
  `TestSelectBookRanksCapsAndExcludes`,
  `TestSelectBookPicksNamesWithNoSectorAsTheBacktestDoes`,
  `TestSelectBookRiskOffMovesHalfToTheBond`,
  `TestSelectBookWeightsSumTo98Percent`, `TestDecideRecordsEveryRankedName`,
  `TestDecideRiskOff`, `TestDecideWithholds`, `TestIsDecisionSession`, and
  the golden months `TestGoldenMonths` (they run only with the QuantConnect
  logs, kept outside the repository). The backtest's own behaviour, kept
  for parity: `TestBacktestBookKeepsTiesInInputOrderAndLeavesNoSectorUncapped`,
  `TestBacktestBookWeightsAZeroVolatilityAsOne`,
  `TestBacktestTrendTreatsAShortHistoryAsRiskOnAndDropsMissingCloses`.
- The engine program and the approval, in `cmd/engine`:
  `TestAMomentumConfigurationIsComposed`,
  `TestADryRunEngineDecidesASyntheticIRAMonthAndStopsCleanly`,
  `TestTheMomentumMonthFixtureIsTheGeneratedOne`,
  `TestAMomentumRunInLiveModeIsRefused`,
  `TestTheShippedIRAConfigurationRecordsTheMonthWithheld`,
  `TestTheTradIRAEngineStartsAsItsUnitStartsIt`,
  `TestAFreshIRARunStartsOnlyFromTheRebalanceItsPreviousLogEndsWith`,
  `TestAMomentumFirstRunRefusesABoostShapedApproval`; in
  `internal/targetweight`: `TestAFreshIRARunMidRebalanceHoldsUntilCleared`,
  `TestAClearanceMustNameTheRebalanceTheApprovalStated`,
  `TestAMomentumRunReadsOnlyAnIRAApproval`, `TestBoostRefusesAnIRAApproval`,
  `TestAFreshIRARunResumesTheIncidentItsApprovalCarries`,
  `TestAMomentumRunRecordsTheApprovalItAccepted`,
  `TestRulesVersionDeclaresTheIRAApproval`; in `internal/restart`:
  `TestTheRebalanceInProgressIsReadFromTheLog`,
  `TestTheEngineRefusesAnApprovalOfAnotherRebalance`,
  `TestRecoveryReadsTheApprovalTheRunAccepted`,
  `TestRecoveryReadsRecordsNotTheRunningBuildsRules`,
  `TestAnAcceptanceThatCannotBeReadBackIsRefused`; in `internal/event`:
  `TestARunRecordsTheApprovalItAccepted`,
  `TestAnIRAApprovalStatesTheRebalanceInProgress`,
  `TestDecodeAnIRAApprovalRequiresTheRebalanceKey`; in `cmd/operator`:
  `TestAnIRAApprovalStatesTheRebalanceInProgress`; provisioning:
  `deploy/rehearsal/test-engine-configs.sh` and `deploy/rehearse.sh`.
- The run, in `internal/targetweight`:
  `TestMomentumRunDecidesOnTheLastSessionOfEachMonth`,
  `TestMomentumBuysAtOnceWithoutSellsThenSellsFirst`,
  `TestMomentumBuysAreBudgetedUnderTheCashRule`,
  `TestMomentumBuyPhaseWaitsForAPartlyFilledSellToBeCancelled`,
  `TestBuysAreBudgetedFromNoMoreCashThanALaterSnapshotExplains`,
  `TestAWithheldRebalancePlansNothing`,
  `TestAMissedDecisionSessionIsWithheldAtTheNextClose`,
  `TestMomentumFailsClosed`, `TestMomentumJournalIsByteIdenticalAndReplays`,
  `TestAnIRAPlanBesideAWorkingSellSellsOnlyTheRest`,
  `TestTheIRAGateBookNetsWorkingSells`,
  `TestAnIRAPlanNetsASellTheRunDidNotRelease`,
  `TestAHandSellIBKRNoLongerListsIsNotNetted`,
  `TestAClearedSellNoReportEndedIsStillNetted` (with the account's state, the
  month's buys and the page).
- The planner, in `internal/orderplan`:
  `TestIRABandAtExactlyAQuarterOfTheTargetDoesNotTrade`,
  `TestIRAEntriesExitsAndSellsFirstInInstrumentOrder`,
  `TestIRAPlanWithNoSellsHasOnlyBuys`,
  `TestIRANeverSellsBeyondTheHoldingNetOfWorkingSells`,
  `TestIRARoundsTowardZero`, `TestBuysAreCostedAtTheBandEdgePlusFees`,
  `TestScaleBuys`, `TestBudgetCarriedThroughReleasesAndPartialFills`,
  `TestBudgetLosesCashANewerSnapshotCannotExplain`.
- The limits, in `internal/risklimit`: `TestMarginExposureAtBelowAndAbove`,
  `TestASellIsNeverRefusedByTheExposureCheck`,
  `TestMaxOrderSizeAtBelowAndAbove`, `TestMaxOrderCountAtBelowAndAbove`,
  `TestPriceBandAtBelowAndAbove`, `TestMissingMarkIsRefused`,
  `TestAnUntaggedOrderIsRefusedAndHalts`,
  `TestARiskReducingSellIsExemptFromMarkBandAndSize`,
  `TestIRAExposureIsAccountWideAtBelowAndAbove`,
  `TestIRABuyCostAtBelowAndAboveTheCashAvailable`,
  `TestIRANeverBuysOnMargin`,
  `TestASellBeyondTheHoldingNetOfWorkingSellsIsRefused`.
