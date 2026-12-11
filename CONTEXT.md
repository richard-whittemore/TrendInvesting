# Trend Investing

A stock-first trend-following research and trading platform. It evaluates a source-verified Turtle control, a rules-based Sublime control, and predeclared hybrid experiments, and must be able to explain and reproduce every decision it makes.

This glossary is deliberately opinionated: several of these concepts have near-synonyms in the source material that mean subtly different things, and conflating them has already caused real bugs.

## Language

### Price and volatility

**True Range**:
The greatest of a bar's own high-to-low range, the distance from the previous close up to the current high, and the distance from the previous close down to the current low. It measures a bar's movement including any opening gap.

**N**:
The 20-day Wilder average of True Range, and the project's canonical volatility measure for the Turtle rules. It is an average of True Range, never of price.
_Avoid_: ATR (means something narrower here), volatility, sigma.

**ATR**:
The volatility measure used by the Sublime rules, whose lookback period the sources do not disclose. Deliberately a separate term from **N**: the two are conceptually similar but are not interchangeable, and a rule citing one must not be implemented with the other.

**Completed bar**:
A bar whose period has ended. Every signal is computed from completed bars only; the bar being decided on is never an input to its own decision. This applies to *every* input to that decision, not only the **Entry Channel**: **N**, the Setup's **Tier**, the **Unit** size and the **Protective Stop** are all computed from the completed bars preceding the decision bar. Warm-up is likewise counted in completed bars, never calendar days.

**Session**:
The set of **Completed bars** that share one period end, across the whole universe: one trading day. A Session ends when its producer states which instruments it covered (`market.session.closed`). Only then are that day's Adds and entries decided, together and in ADR 0010's order, so the order in which the bars happened to arrive cannot change the outcome (ADR 0021). Each instrument has at most one bar per Session.
_Avoid_: day (ambiguous between a calendar date and a trading session), slice (LEAN's word for one delivery of data).

**Entry Channel**:
The extreme of the preceding 55 completed daily bars, beyond which a new **Campaign** may begin.
_Avoid_: Donchian 55, breakout band.

**Exit Channel**:
The extreme of the preceding 20 completed daily bars, beyond which an open **Campaign** is closed in full.
_Avoid_: Donchian 20, trailing channel.

**Breakout**:
Price exceeding the **Entry Channel**. A Breakout is an event in the market, not a decision to trade.

### Positions

**Unit**:
One indivisible increment of a position: the share count at which a 1N price move equals a declared fraction of account equity. The Turtle rules measure exposure and risk limits in Units rather than in currency.

**Campaign**:
The complete life of a position in one instrument, from the first Unit's entry to the exit of the last. A Campaign, not a Unit, is what gets entered, added to, stopped out, and exited. A Campaign begins **only when a recorded fill says it does** — never when an order is submitted and never from a quoted price — and in the Baseline its **N** and **Unit** size are frozen at that first entry (ADR 0006), measured from the price that actually filled. A proposal that is never filled leaves no Campaign behind. While an instrument is in a Campaign it is not a **Setup**, so no new entry is signalled for it.
_Avoid_: trade, position (both ambiguous between a Unit and the whole Campaign).

**Add**:
A further Unit taken into an already-profitable Campaign.
_Avoid_: pyramid, scale-in, compound (Sublime's word for its own, differently-conditioned version of this).

**Add Ladder**:
The set of prices at which successive Units of a Campaign will be added, determined when the Campaign opens in the Baseline. The declared `recompute-n-at-add` Variant uses preceding-bar N at each Add opportunity (ADR 0006).

**Protective Stop**:
The price at which a Campaign's Units are exited to cap loss. Every open Campaign has one at all times.
_Avoid_: stop-loss, trailing stop (the latter is a distinct Sublime exit variant).

**Stop Ladder**:
The progression of Protective Stops as Units are added to a Campaign.

**Exit Order**:
The one sell order a held Unit rests, for that Unit's own shares: at its **Protective Stop**, or, while an Exit-Channel exit is proposed for the Campaign, at the Exit Channel level if that is higher (a tie names the stop). A Campaign's Exit Orders together cover exactly its holding, so a stop and an exit can never both sell the same shares. The engine decides the level and records each change; a consumer mirroring orders never combines the two levels itself.
_Avoid_: exit proposal (the Campaign-level decision to exit, one of the two inputs), stop order.

**Order lifecycle report**:
A venue's account of a change in an order's lifecycle that is not an execution: acknowledged, amended, pending cancellation, cancelled, or refused, including an order the venue refused before it ever rested (ADR 0022). It moves no position — the only event that may is a **fill** — and the Turtle engine records it without deciding anything from it; it exists so reconciliation (ADR 0019) can tell an ordinary cancel-and-replace from an unexplained difference in the broker's own order book. Two exceptions in the target-weight engine (ADR 0026): a terminal report (canceled or invalid) ends a released sell's pending shares, and a momentum IRA plans its buys only once every sell of the rebalance has a terminal report or fill (point 2, "IRA execution"); and in dry-run only, the engine records a **synthetic** terminal report itself (version 3, `synthetic: true`, canceled, no venue order ID) for each order it releases and never sends, so the rebalance can complete. A synthetic report is the engine's decision, never a venue's account or an input, and is never an execution (ADR 0026, point 3, "Mode", amended 2026-10-17).
_Avoid_: fill, execution (both change a position; a lifecycle report never does).

**Order lifecycle state**:
Where a released order stands, read from the durable log alone (ADR 0027, amendment "re-delivery on request"): **committed** once its `risk.order.released` is in a committed group, **released** once a later input is committed (the adapter sends its next input only once it holds the reply to its last), **acknowledged** once the venue's report naming its client order ID is committed. An order to be sent that is not acknowledged in time is an alert (ADR 0019).
_Avoid_: sent (the log cannot show that an order reached the broker; acknowledged is the evidence it did).

**Committed reply**:
The one reply an input ever gets: built from the group the durable log committed for it, so it is byte-identical however often the adapter asks for it, before a restart or after one. The adapter asks by sending the input again under its ID; the input is never applied twice (ADR 0027, amendment "re-delivery on request").

**IRA dry-run gate**:
The owner-signed operational gate for each IRA installation: one real month-end decided cleanly in dry-run and one rehearsed month over recorded inputs, with every prerequisite and drill passing (docs/live-trading/plan.md §9, owner decision 2026-10-28; for the Traditional IRA the real month-end is replaced by about one week of clean dry-run deliveries, owner decision 2026-11-04; ADR 0026 points 1, 2 and 5; ADR 0027 restart model). The template and every installation copy of docs/runbooks/ira-drill-checklist.md retain all dated attempts. A step's latest attempt determines its status; malformed rows, missing evidence, a blank or a latest FAIL cannot pass. A PASS gate requires the owner's latest sign-off date to be on or after every other step's latest attempt. Earlier failures and sign-offs remain evidence. This gate does not authorize sending orders; paper remains a separate gate.

**risk-free**:
A held Unit whose current Protective Stop, after being raised by the Stop Ladder, sits at or above its own entry price — reachable only by raising, never by an initial stop, which must sit strictly below entry. Its contribution to a Campaign's aggregate open risk is exactly zero: `max(0, EntryPrice − ProtectiveStop)`, a per-share price distance, never a negative figure and never a validation failure — sizing.AggregateOpenRisk scales that distance by the Unit's Quantity and by DollarsPerPoint to reach the account-currency figure. A break-even or profit-protecting stop is a legitimate outcome of the Stop Ladder, not a corrupted one (The Turtle Rules p.23–24).
_Avoid_: risk-free rate (the unrelated finance term).

**Loaded**:
Holding the maximum permitted number of Units for a given risk level — in one instrument, in a correlated group, or in one direction.

### Setups and the Watchlist

**Setup**:
An Eligible instrument that is not in a Campaign, together with its current Tier. Every Eligible instrument outside a Campaign is a Setup; most are far from any entry condition.

**Tier**:
The readiness stage of a Setup. **Tier B** means the Setup is approaching its entry condition; **Tier A** means the entry condition was met on the current completed bar. A Setup can enter Tier A directly without passing through Tier B.
_Avoid_: grade, quality, rank (Tier says nothing about how good a Setup is, only how close).

**Grade**:
The quality band of a Setup, derived from a mechanical score over its trend history, all-time-high proximity, timeframe alignment, and sector strength. Used only by the Sublime Variant. This is what the Sublime webinar calls "Tier A / Tier B"; that usage is deliberately not adopted here.
_Avoid_: tier.

**Signal**:
The event of a Setup reaching Tier A on a completed bar — the strategy recognising that its entry condition is met. In the Baseline a Signal is a Breakout; in the Sublime Variant it is the second breakout. A Signal belongs to one bar and expires with it, and so does the trade proposal a Signal produced: the next completed bar for that instrument supersedes an unfilled proposal (ADR 0011). A fill-chained **Add** is not a Signal: its proposal alone survives one additional Session under ADR 0011's 2026-09-24 amendment.
_Avoid_: breakout (a market event, not a strategy decision), trigger, alert.

**Watchlist**:
The ranked set of every Setup currently in Tier B or Tier A. It is the pre-image of tomorrow's Signals and the first thing reviewed each day, in every strategy configuration.

### Risk

**Unit Volatility Fraction**:
The fraction of account equity that a 1N move in one Unit represents. The primary sizing input under the Turtle rules.

**Stop Multiple**:
The number of N between a Unit's entry and its Protective Stop.

**Risk at Stop**:
The equity fraction lost if a position is stopped out. Under volatility-normalised sizing this is a *derived* quantity, not a configured one.

**Sizing Mode**:
Which quantity position size is keyed to. *Volatility-normalised* sizes from **N**, so a wider stop means the same share count and more Risk at Stop. *Fixed-risk-at-stop* sizes from the entry-to-stop distance, so a wider stop means fewer shares and unchanged Risk at Stop. The two are only equivalent at one particular Stop Multiple.

**Notional Account**:
The equity figure used for position sizing, which is reduced during a drawdown and is therefore not the same as actual account equity.
_Avoid_: equity, balance, capital.

**Price cap**:
The highest price, before slippage, at which an entry or Add may execute. It is the order's level plus a configured multiple of N (1N in the Baseline). The order rests as a stop-limit: a bar that gaps above the cap and never trades back down to it does not fill, and the Unit is skipped. The declared Variant `uncapped` rests a stop-market order with no cap (ADR 0005, as amended).
_Avoid_: limit (ambiguous with a Unit cap), gap buffer (the configured multiple, not the price).

**Hold**:
What a proposed entry or Add reserves from the moment it is proposed until its proposal fills, expires or is cancelled. It reserves its worst-case cost against spendable cash (the price cap plus slippage, times the quantity, plus commission), and one Unit of headroom under every Unit cap the Unit counts towards. Every later proposal is checked against cash less fill debits and standing holds, and against committed plus reserved Units. A fill replaces its hold with the fill's actual cost. A snapshot never releases a hold (ADR 0020, as amended).
_Avoid_: reservation (the act, not the record), margin, buying power (the broker's concept, which this does not model).

**Drawdown Step**:
A 20 % reduction of the Notional Account, triggered each time actual equity falls 10 % below the figure the Notional Account was last measured against.

**Risk-reducing order**:
A target-weight sell that moves the account's exposure toward 98% of net liquidation or lower, sized within the broker-reported holding net of every working or pending sell (with no readable broker snapshot, within the account snapshot's holding it was sized from). No buy is one. It is exempt from the order count, order size and price band, and is all a Degraded account still sends on instruments its discrepancy does not name (ADR 0026, point 4).

**Sale back to 98%**:
One sell-only order that brings a margin account's exposure toward 98% of net liquidation and never below it, sized from one broker snapshot's holding, net liquidation, mark and open orders. While Halted, Degraded on the instrument, or under the Kill switch, it is ADR 0019's one sale, attempted once per incident; in Normal and Degraded elsewhere, an urgent Excess Liquidity alarm makes the same sale (ADR 0019, amended 2026-10-15, 2026-10-16 and 2026-10-17; ADR 0026, point 4). Never for an IRA.
_Avoid_: flatten (it keeps 98%, it does not close the position), D6 sale (the decision's name, not the order's).

**Kill switch**:
A recorded operator input that refuses every order, routine sells included, except a margin account's Sale back to 98%. It changes no engine state (ADR 0026, point 3).

**Strength**:
The mechanical ranking measure applied when several instruments signal at once: an instrument's price change over the preceding 63 completed bars, divided by its N.

### Universe

**Universe**:
The set of instruments the strategy may open a Campaign in on a given day. Membership is decided point-in-time from declared criteria and never from knowledge of what happened afterwards.

**Eligible**:
An instrument that satisfies the Universe criteria on the day in question. Losing eligibility affects only new Campaigns, never open ones.

**Unclassified Group**:
The single correlation group that holds every instrument whose industry and sector are unknown. Its members are treated as correlated with one another.

**Cash in lieu**:
The cash a broker pays, at a split, for a fraction of a share it cannot deliver. It leaves the broker holding up to one raw share fewer per Unit than the Campaign's Units at the exact split ratio. The engine accepts that shortfall only from the split's own recorded event: it takes one raw share off each affected Unit, the most recent Unit first, and re-states their Exit Orders (ADR 0023). Any other difference between the broker's holding and the Units halts (ADR 0019).

**Delisting Exit**:
The forced closing of a Campaign because its instrument ceased to trade, distinct from an Exit-Channel exit or a stop-out.

### Live runs

**Resume**:
Continuing a crashed engine's run from its durable log: every committed input is applied again and must reproduce its recorded decisions exactly (ADR 0027). Only a crash is resumed, and never across builds.

**Fresh run**:
Any engine start after an earlier run that is not a Resume: after a deliberate stop, a reboot, leaving Halted, a build upgrade or a cleared rebalance. It begins a new durable log and decides nothing until a Run approval is its input.

**Run approval**:
The owner's recorded `operator.run.approved` input that lets a Fresh run start: it names the previous run's durable log and that log's final record hash, the incident it clears, if any, and the state in force: Boost's latch, and the incident in force, if any, with the Degraded or Halted state and scope it holds the account in and whether its one sale back to 98% was attempted. Every item is stated, none defaulted. It is the run's second input, straight after the configuration. From schema version 3 it may also state a Starting book; an account's first run in paper or live mode is approved too, with no previous log and its Starting book stated.

**Starting book**:
The holdings and total cash the owner checked in IBKR and stated in a Run approval: an account's first run's must state one, a fresh run's may (after a change no fill explains). The IBKR adapter compares a run's first reading after a close with the latest of the chain's last account snapshot and this book, adjusted by the fills since, and never adopts IBKR's book unchecked (ADR 0019 and ADR 0027, amended 2026-10-18).

### Research

**Baseline**:
The source-verified Turtle stock control against which every experiment is measured.

**Variant**:
A predeclared change to the Baseline along a single dimension, evaluated as an ablation.
_Avoid_: version, tweak, config.

**Golden Scenario**:
A hand-checked worked example transcribed from a primary source and used as a test fixture. Golden Scenarios are transcribed, never invented.

**Regime Window**:
One of seven fixed, named spans of market history over which every result is evaluated separately, so that an improvement confined to one kind of market is recognised as such.

**Provenance tag**:
The classification of a strategy rule as *disclosed*, *reconstructed*, *proxy*, or *excluded*, according to how directly the source material supports it.
