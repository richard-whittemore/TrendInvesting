# Live trading plan (reviewed 2026-10-15)

Status: **reviewed** by the owner and independently (2026-10-15). Built since: slices 1 to 6, 8 and 9 (the Boost engine in dry-run, the momentum rule and order planner, the risk gate and its states, the durable log and restarts, the morning reconciliation's engine side, the reporter and dashboard programs, paper sending against a stand-in gateway, the daily data job for Boost). What is built and what is not is kept in one place, `docs/manual/README.md`, "Built today and not built yet". Owner decisions are marked
**Decision** and are listed together at the end.

This plan moves the strategies the research kept from QuantConnect
backtests into automated trading at Interactive Brokers (IBKR). This system
will trade real money: the AGENTS.md non-negotiables apply in full,
especially rule 5 (no live orders before the paper-trading and limited-live
gates).

## 1. What runs where

| Account (IBKR) | Size at start | Strategy | Source of the rule |
| --- | --- | --- | --- |
| Roth IRA (Roth 401(k) rollover) | ~$80k | Momentum + bond sleeve on a glide path | `research/edge-search/momentum/defensive_v2.py` as configured by `F_COMBO` in `research/edge-search/build_variants.py`; bond sleeve: `docs/research/retirement-bonds-2026-10.md` (PRs #291, #295) |
| Traditional IRA (401(k) rollover) | ~$30k | Same as the Roth IRA | Same |
| Joint taxable, margin | ~$4k | Boost on SPY | `research/edge-search/boost/template.py`; execution study `BE_IB_OPEN` |

Out of scope: the M1 accounts (stay manual at M1), the custodial account
(VOO held at M1), the wife's accounts, and any strategy not listed.

## 2. The rules, as backtested

The live rules must be the backtested rules. Each is restated from its
source file, and a parity test (section 6) checks the live code against the
backtest's own decisions.

**Momentum, combination** (chosen, D1). `defensive_v2.py` as configured by
the `F_COMBO` variant in `build_variants.py` (`mom_trend`, TOP_N 25,
RISK_OFF_FRACTION 0.5, SECTOR_CAP 3, INV_VOL; the file's own defaults
differ). Provenance: 12-1 momentum, Jegadeesh & Titman 1993; the trend
filter, motivated by Daniel & Moskowitz 2016; the half fraction, sector cap
and inverse volatility are this project's research settings, chosen on
1999–2015 and checked once on 2016–mid-2026
(`docs/research/boost-followup-2026-09.md`). The same script gives
different figures on two QuantConnect data states
(`docs/research/r4-rerun-discrepancy-2026-10.md`, #403). CAGR / worst
drawdown on daily equity:

| Data state | 1999–2015 | 2016 to 2026-06-30 | Runs |
| --- | --- | --- | --- |
| 2026-10-04 (recorded R4; no longer reproducible) | 11.25% / 34.0% | 20.85% / 31.0% | F_COMBO_R4 24bdb0a9, OOS_F_COMBO_R4 dd45f8ec |
| Current, since at least 2026-10-16 | 13.09% / 46.05% | 20.06% / 40.47% | F_COMBO eee58c08 / F_COMBO_RR d3d11664, OOS_F_COMBO a752a0ae / OOS_F_COMBO_RR 28914125 |

- **Risk planning uses the current state's drawdowns** (46.05% / 40.47%).
- **Comparisons use baselines on the current data.** Parity (#398, #324)
  and the $30k commission runs (#399, #376) compare against the
  2026-10-16 F / FU reruns, not R4.
- **Pair and fingerprint every run.** QuantConnect's data can change
  without notice. Every comparison runs as a same-day pair and records the
  run's `Fundamentals` counter.
- **How clean that check is.** The combination was declared before its own
  held-out run, but after the full filter's held-out run had shown the
  whipsaw problem that the half fraction answers. So its held-out result is
  weaker evidence than a blind test. Any threshold for "the live strategy
  is not behaving as expected" is set from the tuning years' figures, not
  the held-out ones.
- On the first session of each month, before the open, using closes up to
  the last session of the previous month.
- Universe: the 500 largest US common stocks by one day's dollar volume
  (QuantConnect's coarse `DollarVolume`, `defensive_v2.py:174-176`), price
  at least $5, with fundamental data.
- Momentum is counted in sessions: the close 21 sessions back over the
  close 252 sessions back, minus one (`px.iloc[-22] / px.iloc[-253]`,
  `defensive_v2.py:289`). A stock with fewer than 253 closes is left out, so
  a listing under a year old cannot be picked (287-288).
- Take the top 25, at most 3 per Morningstar sector (a stock with no sector
  is not capped, `defensive_book`, 69-74), weighted by inverse volatility:
  the population standard deviation of the last 252 daily returns (291);
  98% invested in total.
- Risk-off: SPY's last close below the mean of its last 200 closes, that
  close included (280). Half of the book then goes to IEF.
- A held name is resized only when it is more than 25% off its target.
- The live module reproduces each of these exactly; the golden tests and
  the parity backtest (section 6) check them one by one.
- The half filter (`F_HALF`) is the same without the sector cap and
  inverse volatility. It is not to be built.

**Bond sleeve and glide path**: a share *b* of each IRA, set from a
schedule based on the owner's age, held in a bond fund; the rest, 1 − *b*, is the momentum
sleeve. This is exactly what the research measured (two curves weighted and
reset monthly):
- The momentum sleeve runs the rule above on its own 1 − *b* of the
  account, keeping its own 98% invested and its own risk-off IEF. Risk-off
  IEF counts toward the momentum sleeve, not toward *b*.
- The bond sleeve holds 98% of *b* in its fund.
- Both sleeves are reset to 1 − *b* and *b* at the month's rebalance.
  The 25% band applies to the account's holdings after the two sleeves'
  targets are summed: IEF, which both sleeves can hold, is one position
  with one target, resized only past the band like any other.
- When both hold the same fund, the account holds one position, the sum of
  the two targets; the journal records each sleeve's share.
**Decision D2**: the fund is **half IEF, half SHY** (decided 2026-10-14;
tested in `docs/research/retirement-bonds-2026-10.md`, whose held-out
figures for the split are not independent of the IEF and SHY runs they
blend). The schedule
(decided 2026-10-15) sets *b* by the owner's age, since both IRAs are in
his name. From age 53 it is a straight-line version of Vanguard's
target-date glide path through its published anchor points (90% stocks
until 25 years before retirement, 50% at retirement, 30% seven years later;
Vanguard, "Target-date fund glide path", workplace.vanguard.com). Vanguard
does not publish a straight line between those points, and its funds' own
mix at a given age differs a little (for example 40% conventional bonds at
60, against 42% here) and includes short-term TIPS later on; this schedule
does not copy those details. Before 53 it starts lower, at 0%, and rises
evenly to meet the straight-line path there, as the owner asked:

| Owner's age | *b* (bonds) | Momentum, 1 − *b* |
| --- | --- | --- |
| 38 to 53 | rises evenly, 0% to 30.8% (about 2.05 points a year) | 100% to 69.2% |
| 53 to 65 | Vanguard anchors: rises evenly, 30.8% to 50% (1.6 points a year) | 69.2% to 50% |
| 65 to 72 | Vanguard anchors: rises evenly, 50% to 70% (about 2.9 points a year) | 50% to 30% |
| 72 and over | 70% | 30% |

At every age it holds no more bonds than the straight-line path through
Vanguard's anchors, which is 10% until 40 and 30.8% at 53.

- Age is counted in whole months on the rebalance date, and *b* is
  interpolated linearly within each stretch, so it changes a little each
  month rather than in steps.
- The first stretch starts from age 38, not from the first live
  rebalance, so trading that starts later starts above 0%.
- Retirement is taken as age 65. The owner's birth year and month (never
  the day, which the schedule does not use) are a configured value on the
  server, not part of this repository (owner decision 2026-10-16).
- Not tested as a path: the research measured fixed mixes (100/0, 90/10,
  70/30, 50/50), and the schedule moves between them. Mixes beyond 50%
  bonds, reached after 65, were not measured. So the schedule gets its own
  backtest before any IRA trades live. It runs as one QuantConnect account
  (the combination plus a bond sleeve, with the band as above), not as two
  curves blended outside it, on 2002–2015 and on 2016–September 2026.
  Each window is a run of 10–14 years and the path spans 34, so each
  window is run three times, starting the path at age 38, 53 and 65 on its
  first date. Each run is compared with two fixed mixes, run as the same
  one-account backtest on the same dates with the same band, worst drop
  measured on daily equity in all three. The two mixes bracket the bond
  shares the path passes through: the lower has *b* at the path's starting
  share rounded down to 10 points, the upper at its ending share rounded up
  to 10 points.

  | Window | Path starts at age | *b* over the run | Lower mix (bonds) | Upper mix (bonds) |
  | --- | --- | --- | --- | --- |
  | 2002–2015 (14 years) | 38 | 0% → 28.7% | 0% | 30% |
  | 2002–2015 | 53 | 30.8% → 55.7% | 30% | 60% |
  | 2002–2015 | 65 | 50% → 70% | 50% | 70% |
  | 2016–Sep 2026 (10.75 years) | 38 | 0% → 22.1% | 0% | 30% |
  | 2016–Sep 2026 | 53 | 30.8% → 48.0% | 30% | 50% |
  | 2016–Sep 2026 | 65 | 50% → 70% | 50% | 70% |

  **Correction (2026-10-16):** QuantConnect's US equity data ends on 2026-07-18, so these runs, set to end in September 2026, ended on 2026-07-17 or 2026-07-18 (`docs/research/universe-massive-2026-10.md`). The figures are unchanged; only the label was wrong.

  It is a gate in section 6 and Phase 2. Its result is recorded whether or
  not it flatters the path, and a run **fails** if its return per year is
  below both of its mixes' or its worst drop is deeper than both. A failure
  goes back to the owner before any IRA trades.
  **Result (2026-10-16): all six runs pass**, return and worst drop
  between the two mixes in every case
  (`docs/research/glide-path-2026-10.md`).

The schedule is part of the account configuration and its one hash (ADR
0016; ADR 0026, point 6), so a change is
recorded, never silent.

**Boost** (`boost/template.py`, SPY, BOOST_SIZE 1.5, RSI_ENTRY 10,
TREND_DAYS 200, EXIT_SMA 5):
- Hold SPY at 98%. When SPY's 2-day RSI is below 10 and its close is above
  its 200-day average, go to 147%; return to 98% once a close is above the
  5-day average.
- Decide after the close, trade at the next open: the execution study kept
  the whole edge this way (`BE_IB_OPEN` 10.19% a year against 10.31% for
  market-on-close), and the decision uses final closes, not a provisional
  15:44 price.
- Whether a boost is on is state (`sig` latches in
  `boost/template.py:89-94`). After a restart it is recovered from the
  journal, never recomputed; a missing daily bar fails closed rather than
  computing RSI across the gap. *(Amended 2026-10-18 by the owner, ADR
  0026 point 5: the session with no bar is withheld and skipped, and the
  readings continue at the next bar over the closes received.)*
- The joint account is taxable: its tax lot method is set to LIFO at IBKR
  before the first trade, so a boost's exit sells the shares it bought days
  earlier, not the core holding (the tax study's assumption,
  `research/edge-search/tax/tax_drag.py`).
- **Decision D3**: **margin Boost** (decided 2026-10-14), not SSO. The
  joint account borrows for the step to 147%; the 150% limit (section 5)
  applies.

## 3. Architecture

LEAN cannot be used live without a paid QuantConnect license (its IBKR
connector checks one), so the brokerage side changes. ADR 0025 records that
decision (accepted 2026-10-15) and `docs/architecture.md` now reflects it:
LEAN for backtests, our own IBKR adapter for live trading.

```text
Lightsail VM (Ubuntu, 4 GB plan, $24/month since 2026-12-10, US East)
  IB Gateway, kept logged in by IBC (nightly restart, weekly 2FA on the phone)
  market-data step: fetches each day's bars once, recorded as the input every engine reads
  one engine per account (decided 2026-10-16), three in all, each with:
    broker adapter (Python, IBKR's TWS API client; ADR 0025; its own client ID): orders, fills, positions
       -> same envelope transport as today (Unix socket, NDJSON; ADR 0014)
    decision core (Go): momentum or Boost, glide path, risk checks, its own journal
  reporter: daily summary, equity against SPY, alerts
  dashboard (read-only, reachable only over Tailscale)
```

- **Go keeps the decisions**, so the existing envelope, journal,
  tamper-evidence and replay machinery (ADRs 0014–0019, 0022) carry over.
  The Turtle reducer does not: these strategies are target-weight
  rebalancers, so they are new strategy modules beside it, not changes to
  it (rule 4).
- **The broker adapter replaces LEAN for live trading only.** LEAN stays for
  backtests. It has no strategy logic: it turns envelopes into IBKR orders
  and IBKR events into envelopes.
- **Reconciliation is an input** (ADR 0019, as amended): every morning the
  adapter reports IBKR's positions and cash. A difference the evidence
  bounds puts the account in **Degraded**: no new risk, risk-reducing orders
  continue. Unverifiable evidence or an unbounded difference puts it in
  **Halted** until a person clears it. For these strategies, which have no
  stops, a **risk-reducing order** is one that moves the account's
  exposure toward 98% or lower: Boost's exit, and a momentum or bond sell.
  ADR 0025 does not define this. It requires a separate target-weight
  strategy ADR before code (its Consequences), a Phase 2 deliverable, and
  that ADR must adopt this definition or replace it with a stricter one.
- **Decision D6** (decided 2026-10-15): a Halted joint account still
  flattens to 98% by itself when Boost's exit fires or the margin alarm is
  urgent, and the owner is told each step:
  - an urgent alert when any account enters Degraded or Halted, with the
    reason (the reconciliation difference or the missing evidence);
  - an alert when the automatic flatten is sent, and another when it fills
    or fails (*not built yet, 2026-10-18: the reporter sends neither, nor an
    alert for the margin alarm or for a sale withheld for the owner to act
    by hand; tracked with the reporter follow-up on missing alerts.
    `docs/manual/alerts-and-dashboard.md` lists what is sent*);
  - the flatten is sell-only and sized from IBKR's own figures, never the
    journal's (which is what is in doubt), taken from the latest account
    snapshot only (the latest journalled at or before the event that
    triggers the sale, ADR 0019 reading 1). The quantity is the smallest
    of three bounds: what reaches 98%, IBKR's reported holding minus
    every working or pending sell (ours or unknown), and that holding
    minus those sells minus the shares kept. So no combination of fills
    can open a short or take exposure below 98% (ADR 0019 amendment
    2026-10-17, readings 1 and 10);
  - if the latest snapshot, holding, account values or open orders cannot
    be read, or a working sell is one the journal does not recognise, no
    order is sent, the attempt is used up and the urgent alert asks the
    owner to act by hand. If the snapshot is readable but older than
    `MaxSnapshotAge` or stamped later than the event that triggers the
    sale, or its net liquidation value or mark is zero or
    negative, no order is sent either (reasons `stale-broker-snapshot` and
    `non-positive-broker-values`), but the attempt is not used up: while
    the exit or the urgent alarm still stands, the next good snapshot
    re-evaluates the sale. The exit stands while any of the causes that
    refuse a sell (the kill switch engaged, the account Halted, or Degraded
    on the instrument) still applies, whichever fired it, so a hand-off in
    either direction between engagement and incident does not end it;
    Degraded to Halted is the same incident. It also ends when a decision that
    is not withheld no longer plans the sell. Once neither stands, the
    withheld sale lapses: it is journalled with reason `lapsed` and reported
    in the daily summary, not paged (ADR 0019 reading 1, "The snapshot rule",
    and readings 2 and 4; ADR 0026 points 3 to 6 and its 2026-10-17
    amendment);
  - this is the one exception to ADR 0019's "no order changes" while
    Halted, recorded as an amendment to ADR 0019 (2026-10-15), so the
    target-weight strategy ADR has a single order rule to follow;
  - it is journalled like any other order, and the account stays Halted
    afterwards until the owner clears it.
- **Alternative considered**: one standalone Python program. Faster to
  write, but it would duplicate the journal and replay guarantees the
  repository already tests. The owner chose the Go core (D4).

## 4. Data

- **Prices**: daily bars from Massive (#326), not IBKR's historical bars:
  the data step records raw bars and Massive's split adjustment, and
  derives the adjusted closes from the raw bars and recorded dividends.
  Each use has one price series:
  - **signals** (momentum, volatility, trend) and target-weight weights use
    split- and dividend-adjusted closes (ADR 0026, point 1), adjusted
    *forward* from a fixed base date (#343, #363). A later dividend never
    rewrites a stored level, which is the look-ahead ADR 0004 rules out for
    a backward-adjusted series, so a replayed decision matches the live one.
    Its returns match QuantConnect's backward series; its levels differ by
    a constant, so signals use only ratios. This is a third view beside
    ADR 0004's split-adjusted and raw views, and the Go core labels it as
    such;
  - **orders and the $5 floor** use the raw, unadjusted trade close (ADR
    0004: raw closes trade), and the account is accounted at raw prices.

  SPY, IEF, SHY and the held stocks are fetched per instrument
  (about three requests each at the free plan's 5 a minute, one overnight
  run); the ranked universe's history comes from the grouped daily bars,
  one request a session, with bulk splits and dividends.
- **Universe** (the hard part): IBKR gives no ready "500 largest by dollar
  volume with fundamentals" list. The first proposal, IWB's holdings, failed
  the parity study (62% overlap, `docs/research/universe-parity-2026-10.md`).
  **Decision D8** (2026-10-15): build the universe as the backtest does,
  from every US-listed common stock:
  - **listings**: Nasdaq Trader's free daily symbol directory
    (`nasdaqlisted.txt`, `otherlisted.txt`); funds and test issues dropped by
    their `ETF` and `Test Issue` fields, preferred shares, warrants, units
    and rights by security name. Companies headquartered outside the US
    with US listings stay in, as in the backtest. **As built and measured
    (2026-10-16):** the listing source is Massive's reference tickers dated
    the ranked session, type CS (common stock). Companies listed directly
    from abroad (Shopify, Teck) are CS and stay in; ADRs are left out,
    because QuantConnect's universe leaves them out
    (`docs/research/universe-massive-2026-10.md`);
  - **rank**: one session's dollar volume (close × volume), the last session
    before the rebalance, as QuantConnect's coarse `DollarVolume` is; price
    at least $5 on that close; keep the top 500. Ranking and the $5 test use
    the **unadjusted** trade close and volume (for IBKR, `TRADES` bars, not
    `ADJUSTED_LAST`), since an adjusted close can move a stock across $5 or
    in and out of the top 500. The momentum, volatility and trend
    calculations use the split- and dividend-adjusted closes described
    under Prices;
  - **data source** for that one session's close and volume for every
    listed stock: **chosen 2026-10-16, Massive's free Basic plan** (grouped
    daily bars, two years of history, individual use; the owner's account,
    its key in the Keychain). The options weighed were: IBKR's own historical bars (free with the
    account, but one request per stock, several thousand a month; whether
    that fits IBKR's pacing limits is unconfirmed, IBKR questions 5–6), or a
    market-data service
    whose one request returns every stock's day (an account the owner
    opens; terms and cost checked first);
  - **known gaps**: QuantConnect's `HasFundamentalData` (Morningstar
    coverage) has no free equivalent and is left out, so a few extra names
    may enter; the sector cap's Morningstar labels need a source (below).
  - **checked against the backtest before Phase 2**: once the data source
    exists, the rule is run on as many recent months as the source's free
    history covers (24 for a two-year history), and each month's 500 names
    are compared with QuantConnect's coarse universe for the same month.
    This replaces the IWB comparison above for the chosen approach; Phase 1
    stays open until it is done. Every input must be as of the tested
    month, never today's:
    - which stocks existed and traded: that session's market-wide daily
      bars, which hold only the stocks that traded that day;
    - which were common stock: a listing or classification snapshot dated
      that month. Nasdaq Trader's files are current only, so they cannot
      serve. The candidate is the data service's reference list of tickers
      as of a given date (its type field separates common stock, ADRs and
      funds), to be confirmed when the source is chosen;
    - if no dated classification is available, the comparison covers only
      months from the start of a daily archive of Nasdaq Trader's files,
      which the system keeps from the day it starts, and says so. The
      comparison is not used as the gate until it rests on dated inputs;
  - **checked continuously**: during dry-run and paper trading, each
    month's live universe and picks are compared with a QuantConnect
    backtest of the same rule run to that month (free), and the
    differences are recorded. A large or growing difference stops the move
    to live trading.
- **Sectors**: the backtest's cap (at most 3 per sector) used Morningstar
  sectors, and no free source gives them. Free candidates, each to be
  compared with Morningstar on today's universe before one is chosen:
  - the GICS sectors in iShares' daily holdings files (IWV covers most US
    companies, but not those headquartered abroad);
  - the SEC's industry code (SIC) for every company that files with it,
    including foreign issuers, mapped to sectors.
  Labels that differ change which names the cap allows; the comparison
  measures how often that changes a month's picks. A paid fundamentals
  source (which would also close the `HasFundamentalData` gap) is the
  fallback.
  **Measured (2026-10-15, `docs/research/sector-labels-2026-10.md`):**
  GICS from IWV agrees with Morningstar on 95.8% of the names it covers and
  changes about one pick a month with no material change in return (20.08%
  against 20.10% a year); SIC agrees on 14 of 20 of the names IWV lacks,
  Nasdaq's screener sectors on 15 of 19.
  **Chosen:** GICS from IWV where it covers a stock, Nasdaq's screener
  sector otherwise, with each label's source recorded and the effect
  measured monthly through dry-run and paper trading. *(Superseded on
  2026-10-18 by the change below:)* A stock with no label from either source (six at the snapshot: APGE, ATAI, CRNX, EA, WBD, WBS)
  is left out of that month's ranking, recorded, and alerted if it would
  otherwise have been among the top 25; it is never left uncapped.
  **Changed 2026-10-18 (owner decision, #461; ADR 0026 point 8):** a stock
  with no label from either source is ranked and can be picked, counted
  toward the 25 but toward no sector's cap, as `defensive_book` treated a
  stock with no Morningstar sector (69-74). The parity run found the
  exclusion changed the book in most months compared
  (`docs/research/parity-2026-10.md`); the owner chose parity. A month in
  which more than 20% of the ranked stocks have no label (the configured
  `max_unlabelled_share`; 3.5–5.3% in the backtest) is a label outage and
  is withheld as `labels-missing`, the book kept; the market-data step
  refuses a session whose labels have all failed to map.
- **Universe parity study first** (research, before any build): for each
  month of 2016–2026, compare the 25 names this approach would pick with
  the backtest's own picks, and the return difference.
- **Where dated holdings come from** (checked 2026-10-14):
  - iShares' site now offers only three holdings dates (the latest, the
    last month-end and the last year-end), and its old dated-download link
    returns the fund page, not a file. It serves live trading, not the
    study.
  - QuantConnect's US ETF Constituents dataset includes IWB: daily from
    January 2015, monthly from June 2009 to 2014. It is free for universe
    selection in QuantConnect Cloud, so the study runs there, comparing a
    universe built from IWB's holdings on each date with the backtest's own
    selection. Both use QuantConnect's Morningstar sectors. Downloading the
    files for local use costs money; the study does not need that.
  - QuantConnect says the dataset may lag the sponsor's files by up to a
    week, and documents no separate availability date. So each month's
    universe uses the latest holdings dated at least 7 calendar days before
    the rebalance, never a later one. That snapshot is older than the
    previous day's iShares file live trading reads; the study reports how
    much the result moves with a 1-day lag instead.
  - SEC EDGAR has IWB's own holdings every quarter (series S000004347):
    N-PORT (CUSIP, shares, value) from September 2019, N-Q and N-CSR
    schedules from 2006. It is a free, independent check of the
    QuantConnect data at a few quarter-ends.
  - None of these settles the sector difference: live trading gets GICS
    sectors from the iShares file, the backtest used Morningstar. The study
    measures it separately, comparing the two labels for today's holdings
    and rerunning the cap with GICS where they differ.
  - It needs each month's holdings and sectors as published at the time. A
    current holdings file would leave out companies that have since gone
    and include others before they joined, which flatters the match.
  - The study runs from January 2016 to September 2026, the last full
    month before it was planned (2026-10-14); QuantConnect's dataset covers
    that span, so it needs no purchased data. Later months are not added.
    If the overlap is poor, the fallback is a paid data source (cost to be
    priced against the edge, `cost-constraint`).

## 5. Safety

- **Fail closed** on anything unexpected: stale data, missing bars,
  reconciliation differences, an order rejected or partly filled, a
  restarted gateway mid-rebalance.
- **Hard limits outside the strategy code**: IRA exposure at most 100% and
  never on margin; at most N orders per run; no order larger than a set
  share of the account; a price-sanity band per order.
- **The joint account's 150% is a pre-trade check**: an order is refused if
  the exposure it would leave, valued at the previous close, exceeds 150%.
  Held exposure is not capped. After a buy to 147%, a fall of about 4% in
  SPY takes held exposure past 150% by itself (147(1 − x)/(100 − 147x) =
  1.5 at x ≈ 4.1%), in exactly the dips Boost buys, and selling there would
  not be the backtested rule.
- **A margin-cushion alarm**, separate from that check: the adapter reads
  IBKR's Excess Liquidity for the joint account every few minutes while the
  market is open, and alerts by Excess Liquidity as a share of the
  account's net liquidation value:
  - **Warning from 20% to below 40%.** At 147% exposure under the standard
    25% maintenance requirement the ratio is about 63%, so a warning needs
    a deep fall or a higher IBKR house requirement. The owner checks the
    position the same day.
  - **Urgent below 20%** or on a reading with net liquidation of zero or
    less, even when the market is closed. The system triggers the sale
    back to 98% (D6) and alerts the owner. The sale is journalled like any
    other order.
  - **Silence alone cannot trigger the alarm.** The alarm turns urgent for
    `no-reading` only when the engine accepts a full snapshot taken with the
    market open and either figure unreadable. Its `as_of` must be at least
    30 minutes after the latest reading's `as_of`, including time the market
    was closed. With no reading yet, the run's first full snapshot starts
    the clock.

  The thresholds are part of the account configuration and its one hash
  (ADR 0016; ADR 0026, point 6). The
  runbook, `docs/runbooks/margin-warning.md`, is written in Phase 3 with
  the action, who acts (the owner), and when the alarm clears (40% or
  higher). It is rehearsed in paper trading before Phase 5.
- **No order sent twice**: a stable ID derived from the decision is only a
  label. What prevents a resend is that:
  - every order is written to the journal before it is sent, and its
    acknowledgement and fills are written as they arrive (ADR 0022);
  - the decision's tag is kept separate from IBKR's own order ID, as the
    existing contract does;
  - on every start and every reconnect, IBKR's open orders, executions of
    the session and positions are read and matched to the journal before
    anything is sent. An order IBKR has but the journal lacks (a crash after
    IBKR accepted it), or the other way round, halts the account (ADR
    0019).
- **IRA execution** (not settled by the backtest, which ran as a margin
  account, `defensive_v2.py:137-139`, to avoid settlement lag):
  - sells go first; buys are sent only once the sells have filled, and
    are sized from the cash actually realised, so they execute after the
    open, not at it. The parity backtest is rerun with that delay
    (`momentum/execution.py`'s one-session delay is the nearest measured
    case);
  - the IBKR IRA account type, and whether it lets a buy use unsettled sale
    proceeds, are confirmed with IBKR (D5). For the Traditional IRA, a Cash
    account, IBKR's cash-account documentation and the `cash-account` cash
    rule are recorded in ADR 0026, amendment of 2026-12-25;
  - **whole shares**: on the ~$30k IRA a name gets about $1,000. A stock
    priced above its target cannot be held, and one priced at a large share
    of it cannot be kept within the band. Decision D7: fractional shares
    through the API, if IBKR offers them for IRAs, or else a
    minimum-lot rule (for example, skip a name whose one share exceeds its
    target and give the weight to the next eligible name). Whichever is
    chosen goes into the parity backtest. **Decided 2026-10-16: the
    minimum-lot rule** (section 10, D7).
- **Day-trading margin rules: settled for the joint account (D5).** FINRA
  replaced the pattern-day-trader designation and its $25,000 minimum with
  intraday margin standards in Rule 4210(d)(2), effective 2026-06-04, and
  lets brokers phase the change in until 2027-10-20 (FINRA Regulatory
  Notice 26-10). **IBKR moved the joint account to the new standards
  effective 2026-12-10** (IBKR's message to the owner of 2026-12-09 and
  IBKR's FAQ, recorded on #331). The pattern-day-trader rule and its
  $25,000 minimum no longer apply to it, and nobody counts day trades; Reg
  T's $2,000 minimum still applies to trades on margin. *(Note, 2026-12-16,
  owner decision, #821: the day-trade count is retired for Boost, live and
  paper. None is built or kept by hand, because Boost decides once a day from
  the close, so its own rule makes no same-day round trips; the Excess
  Liquidity alarm is the guard. ADR 0026, amendment of that date.)* What applies now:
  - **An intraday margin deficiency (IMD)** is the largest
    maintenance-margin deficiency at, or immediately after, a transaction
    that reduces excess liquidity (a purchase or sale, an option expiring
    or assigned, a withdrawal) during a trading day. IBKR issues the call
    the next business day. It is met by net deposits or a rise in excess
    liquidity (closing trades count) from the end of that day to the end
    of a later day.
  - **The restriction.** An IMD not met within five business days, by a
    client who makes a practice of it (from the fourth instance, judged
    across all the client's Reg T margin accounts; an IMD up to the lesser
    of 5% of equity or $1,000 does not count), restricts all those accounts
    for 90 calendar days, or until met, from creating or increasing a debit
    balance or a short position.
  - **For Boost.** At 98% (latch off) there is no debit, so no IMD is
    possible. At 147% (latch on, a debit of about 47% of equity) a
    deficiency needs SPY to fall about 54–57% from the boost buy's price
    (57.4% at a 25% maintenance rate, 54.3% at 30%; IBKR's house rate for
    SPY is still to be confirmed, #331), and an IMD is measured only at a
    transaction; long before such a fall the urgent alarm sells back to 98%
    and IBKR's own liquidation would act. A restriction would stop the boost buy, which
    increases a debit balance, but not sales or holding at 98%: the same
    cost the plan accepted under the legacy rule (Boost makes no boost buy
    while it lasts). The guard is the Excess Liquidity alarm above. The
    response to any IMD call (margin-warning runbook): first check Excess
    Liquidity and the call's status at IBKR, since closing trades count and
    the urgent alarm's sale back to 98% or Boost's 5-day exit may already
    have met it; otherwise act the same day (IBKR asks for promptly, ideally
    within 3 business days; five is the limit, and a deposit takes days to
    arrive), by a deposit or a hand sale back to 98% (which ends the run, so
    the fresh run's approval states the book), so a restriction never
    starts.
  - The Traditional IRA is a Cash account today (owner, Client Portal,
    2026-11-29; #742), so these standards do not apply to it. If it becomes
    a margin IRA (D5's decision, not yet carried out), it still never borrows, so it carries no debit and
    cannot have an IMD; whether IBKR counts it among the client's Reg T
    margin accounts for the across-accounts tally is to confirm (#331).
- **Legacy pattern-day-trader rule (retired for the joint account
  2026-12-10, kept for the record)**: the joint account was a margin
  account under $25,000. Boost's normal round trip (buy at one open, sell at
  a later open) is not a day trade, but an emergency same-day sell after a
  morning buy is. The margin runbook counted day trades and kept to at most
  three in five sessions, with one exception: **a risk-reducing sale always
  takes priority** (an urgent Excess Liquidity sale, a halt-driven flatten
  to 98%), even if it is a fourth day trade. A broker's pattern-day-trader
  restriction limits new buying, not closing sales, so the cost was that
  Boost stops: no boost buy while the restriction lasts, SPY held at 98%.
  *(Note, 2026-12-16: the margin runbook no longer counts day trades, for the
  paper account either; owner decision, #821.)*
- **Kill switch**: a file or command that stops all new orders, with one
  exception: the margin account's one sale back to 98% (D6; ADR 0019's
  2026-10-15 and 2026-10-16 amendments) still goes, so leverage is never
  kept because the switch is on. Routine sells, the IRAs' included, stop
  (owner decision 2026-10-16). A full stop remains outside the program:
  cancel orders already at the broker in IBKR's own app. (Note, 2026-10-18:
  stopping the gateway is not a cancel; it only delays a released order,
  which goes out once the gateway is back the same day.)
- **Modes**: dry-run (decide and journal, send nothing) → IBKR paper →
  live, set per account in configuration.

## 6. Testing and gates

1. **Unit tests first** (rule 1) for every rule, with golden cases taken
   from the backtest's own runs.
2. **Backtest parity**: feed the Go strategy the same daily data the
   research used for a stretch of months and require the same targets as
   the QuantConnect run, month by month (momentum) and day by day (Boost).
   The glide path has its own backtest (section 2) before any IRA trades
   live; it passed on 2026-10-16 (`docs/research/glide-path-2026-10.md`).
3. **Dry-run on live data** requires one month for Boost. For each Momentum
   IRA, require one clean real month-end (about one week of clean deliveries
   instead for the Traditional IRA, 2026-11-04) and [one rehearsed month
   replayed through the installed server engine](../runbooks/missed-rebalance.md#replay-and-check-the-selected-run)
   (2026-10-28 owner decision).
4. **IBKR paper trading**: 2–3 months, all three accounts, with daily
   reconciliation and the dashboard. Gate: no unexplained difference, no
   missed rebalance, fills close to the paper model.
5. **Limited live**: the $4k joint account first, then the Traditional IRA,
   then the Roth IRA, one at a time, each after a clean month.

## 7. Operations

- Daily: data refresh after the close, decisions, a summary to the phone
  (the owner's own ntfy server over Tailscale; never Pushover, never the
  public relay; owner decision 2026-10-22), heartbeat
  to Healthchecks.io; an alert if the heartbeat is missed (*the reporter
  pings `TI_HEARTBEAT_URL` at the end of every clean firing; the owner's
  check pages through Pushover; docs/manual/server.md, "The outside
  heartbeat"*).
- Alert channels (owner decision, 2026-10-17; the second channel changed from
  PagerDuty to Pushover on 2026-10-23, since PagerDuty's sign-up refuses
  personal email addresses): ntfy plus Pushover (the owner buys the app; the
  reporter uses its messages API at emergency priority for a page and reads the
  answer back). An alert is delivered only when every real
  channel has taken it, a failure on one channel never counts as delivered,
  and `stdout` is a terminal echo, never a channel. The daily summary carries
  balances: it goes to the owner's own ntfy server only (owner decision
  2026-10-22), opens no Pushover page, and is not sent without that
  server. See
  `docs/manual/alerts-and-dashboard.md`.
- Weekly: approve IBC's 2FA prompt on the phone (Sunday).
- Monthly: momentum rebalance on the first session; report against SPY.
- Logs and the journal are kept on the VM and copied off it nightly (*not
  built yet: `docs/manual/server.md`, "Backups"*); Lightsail's automatic
  snapshots are on (since 2026-12-10).
- Runbooks for a halted account, a missed rebalance, a gateway that will
  not log in, and a margin warning.

## 8. Costs

| Item | Per year |
| --- | --- |
| Lightsail 4 GB plan ($24 a month since 2026-12-10; the 2 GB plan, about $170 a year, ran out of memory), snapshots | ~$288, plus snapshots |
| Tailscale, Healthchecks.io, ntfy (free tiers) | $0 |
| IBKR market data for API bars, if required | about $10/month (~$120/year); daily bars come from Massive (#326), so a subscription may be needed only for the marks the price band checks; budget it until paper trading shows otherwise |
| Commissions | Pro (every account, since Lite has no API access; D5 revised 2026-10-16): ~$28 for Boost; for an IRA, the $100–200 a year estimate (assumed order counts) is superseded by the measured combination backtests below, about $350–490 a year on a $30k start. Fee model: IBKR Pro Fixed, $0.005 a share, at least $1 and at most 1% of the order's value (ADR 0013's model). So the commission is min(max($1, $0.005 × shares), 1% × order value): at least $1, plus $0.005 a share for every share above 200 (a 300-share order costs $1.50), unless the 1% cap is lower, which happens when the order's value is under $100 for 200 shares or fewer and under $150 for a 300-share order (300 shares at $0.25 are a $75 order and cost $0.75); a cheap stock or a bond-fund purchase can pass 200 shares. Measured at a $30k start in the combination backtests (`docs/research/commissions-30k-2026-10.md`): the average fee is $1.49 (FU, 1999-2015), $1.03 (FU, 2016-2026-06), $1.36 (F, 1999-2015) and $1.03 (F, 2016-2026-06) per order; the fee totals imply $8,257 (FU) and $6,975 (F) over 17 years (about $486 and $410 a year) and $3,896 (FU) and $3,658 (F) over 10.5 years (about $371 and $348 a year) on a $30k start, growing with the account. Scope: those are single-account backtests of the combination (one $30k account); an IRA running only the momentum sleeve could cost less, so use the measured figure for a combination IRA until paper trading shows otherwise. The planner's per-order fee allowance is $2.00, the configured value pending paper trading (above every observed average, below the $2.50 that 500 shares would cost before the 1% cap, which lowers it for a cheap stock: 500 shares at $0.25 cost $1.25). The earlier ~$28 and $100–200 figures were estimates from assumed order counts, not measured |

**Decision D5** (revised 2026-10-16; section 10): **IBKR Pro for every
account**, since Lite has no API access, and margin IRAs (decided, not yet
carried out for the Traditional IRA: see section 10, D5). The original
questions, kept for the record (answers in #331):
- that Lite is allowed on both IRAs and on a joint margin account;
- what the API's daily bars cost on Lite;
- that the three accounts can be linked under one username, so one IB
  Gateway and one weekly 2FA serve them all. Otherwise it is three
  gateways, three 2FA prompts and possibly three data subscriptions;
- the IRA account type, settlement of sale proceeds, and fractional shares
  through the API (D7);
- which day-trading margin regime the joint account is under (legacy
  pattern-day-trader rule or FINRA's new intraday margin standards), and,
  under the legacy rule, how a restriction works and is lifted (section 5).
  **Settled 2026-12-10**: IBKR moved the joint account to the intraday
  margin standards, so the day-trade count is retired and the guard is the
  Excess Liquidity alarm, with each IMD call met within five business days
  (section 5). Still open on #331: SPY's house margin, whether the joint
  account's paper account mirrors the migration, and D7's IRA questions.
  *(Note, 2026-12-16, owner decision: the count is retired for the paper
  account too, whichever regime IBKR applies to it; section 5.)*

Momentum's monthly trades
make Pro's $1 minimum matter for the smaller IRA, and the IRAs never borrow,
so Pro's margin rate does not help them.

## 9. Phases

| Phase | Work | Gate to move on |
| --- | --- | --- |
| 0 | Owner decisions D5 and D7 (D6 decided 2026-10-15); the broker-adapter ADR (0025, accepted 2026-10-15); this plan reviewed (owner, and an independent review on 2026-10-15) | Done: D5 revised and D7 decided 2026-10-16 (section 10); the remaining IBKR confirmations (#331) are settled in paper trading |
| 1 | Universe parity study (research, QuantConnect free) | IWB tested and failed (2026-10-15); D8 builds the universe from all US listings. Data source chosen (Massive, 2026-10-16) and the D8 rule's comparison recorded: 96.4% agreement with QuantConnect's selection over 21 months (`docs/research/universe-massive-2026-10.md`). The sector check is done (2026-10-15). Timing decided 2026-10-16: live ranks the latest session (section 10, D8); its effect on returns was measured (+1.69 pp/yr in-sample, -1.41 pp/yr held out, drawdown slightly shallower in both, 6-7% more orders) and choice A stands (`docs/research/universe-massive-2026-10.md`) |
| 2 | The target-weight strategy ADR (decision contract, risk limits, the risk-reducing definition in section 3); Go strategy modules and risk limits, test first; backtest parity; the glide-path backtest (section 2) | Parity passes, and the glide-path backtest passes its stated test |
| 3 | Broker adapter, journal wiring, reporter, dashboard; dry-run on Lightsail | A clean dry-run month for Boost. The Roth IRA requires one real month-end decided cleanly plus [one rehearsed month replayed through the installed engine on the server](../runbooks/missed-rebalance.md#replay-and-check-the-selected-run) (2026-10-28 owner decision). Require both a shadow-replay PASS on the copied log and the recorded month checks. On 2026-11-04 the owner replaced the Traditional IRA’s real month-end requirement with about one week of clean dry-run deliveries. The Traditional IRA met the amended gate, including the rehearsed month and restart drills, and switched to paper before its first real month-end close on 2026-11-30 |
| 4 | IBKR paper trading, each account on its own paper login: Boost in the joint account's paper account and Momentum in the Traditional IRA's, in parallel; the Roth IRA on hold (2026-11-03 owner decision, superseding the 2026-10-29 sequencing on one paper account) | 2–3 clean months, per account |
| 5 | Limited live: each account goes live as soon as its own gates are met, in parallel, with no serialisation between accounts (owner decision 2026-10-17, superseding "one account at a time") | A clean live month for each account, judged per account. The joint account goes live only after the margin-warning runbook has been rehearsed in paper trading (an injected low Excess Liquidity reading, handled end to end, IBKR giving a last price for SPY in session), and only with the adapter's extra full snapshot for an urgent sale withheld as stale installed on the server, with an engine on rules 1.40.0 or later (`docs/manual/ibkr-adapter.md`, "The extra full snapshot for an urgent sale") |

Each phase is a ticket with its own work log, worked test-first and merged
only after the findings of the review are addressed. Every PR head gets an
independent Claude review (owner decision 2026-12-11); Greptile reviews only
when asked (owner decision 2026-12-16). A
merge needs CI green on both architectures and no unresolved review threads
(`docs/development.md`, "Review cost").

## 10. Owner decisions

- **D1** Momentum version: **combination** (decided 2026-10-14).
- **D2** Glide path: **half IEF, half SHY** (decided 2026-10-14), on a
  schedule by the owner's age: 0% at 38 rising to meet Vanguard's glide
  path at 53, then Vanguard's (decided 2026-10-15; section 2).
- **D3** Joint account: **margin Boost** (decided 2026-10-14).
- **D4** Architecture: **Go decision core with a Python broker adapter**
  (decided 2026-10-14).
- **D5** **IBKR Pro for every account** (revised 2026-10-16; owner: "yes"):
  IBKR Lite has no API access (IBKR's TWS API requirements page names a
  funded IBKR Pro account), so the 2026-10-14 choice of Lite cannot hold.
  **Both IRAs are opened as margin IRAs** (owner decision 2026-10-16): a
  margin IRA never borrows but may buy with unsettled sale proceeds, while
  a cash IRA cannot: IBKR requires settled cash for a cash account's stock
  purchases, so a rebalance's buys would wait for its sales to settle (and
  a buy paid with unsettled proceeds, then sold before they settle, is the
  free-riding violation that brings a 90-day restriction). The
  planner's cash rule is therefore `total-cash` for the IRAs. **As found
  on 2026-11-29 the Traditional IRA is a Cash account** (#742): the switch
  to IRA Margin is the owner's pending step, being made in Client Portal
  (recorded by #744). Until it is done, a cash account's settled-cash
  limits apply to it. For a Cash-type IRA the `cash-account` cash rule is
  decided and its first slice built (Momentum rules 1.52.0; ADR 0026,
  amendment of 2026-12-25); no configuration uses it yet, and the paper IRA
  stays on `total-cash` until the slices for unseen sales and the settlement
  calendar land. Still to
  confirm with IBKR (#331): SPY's house margin, whether the joint account's
  paper account mirrors its move to the intraday margin standards, and that
  each IRA's paper account is the same type. The joint account's
  day-trading regime is settled: IBKR moved it to the intraday margin
  standards effective 2026-12-10 (section 5). *(Note, 2026-12-16, owner
  decision: the day-trade count is retired for the paper account too,
  whichever regime IBKR applies to it; section 5.)* Research with sources:
  #331.
- **D6** A Halted joint account **flattens to 98% by itself**, with an
  alert when the account freezes, when the sale is sent and when it fills
  or fails (decided 2026-10-15; section 3).
- **D7** **Whole shares in the IRAs, with the minimum-lot rule** (D7-L;
  decided 2026-10-16, owner: "yes"; section 5): IBKR's FAQ says fractional
  orders are not supported through the TWS API. Fractional (D7-F) stays
  built as configuration, and its availability is checked in paper trading.
- **D8** Live universe: **every US-listed common stock ranked by one
  session's dollar volume, as the backtest does** (decided 2026-10-15;
  section 4). Data source: Massive's free plan (account opened by the owner
  2026-10-16). Measured against QuantConnect's selection on 21 months: 96.4%
  of names shared when ranked on the same session (selection agreement)
  (`docs/research/universe-massive-2026-10.md`). **Timing decided
  2026-10-16 (owner: "Choice A"):** live always ranks the last session
  before the rebalance, also in the months whose 1st is a Sunday or a
  Monday, where the backtest ranked the previous month's universe (about 80%
  of names shared with it in those months). The owner asked for the effect
  on returns to be measured, and it was (2026-10-16, paired backtests,
  variants `FU_COMBO`, `OOS_FU_COMBO`): +1.69 pp/yr in-sample and
  -1.41 pp/yr held out (to 2026-06-30), drawdown 2.6 and 1.0 points
  shallower, 7% and 6% more orders. **Choice A stands** as the owner's
  decision (`docs/research/universe-massive-2026-10.md`, "Effect of the
  timing on returns"). The paired `F_COMBO` / `OOS_F_COMBO` reruns show
  worst drawdowns of 46.05% and 40.47% against the recorded 34.0% and 31.0%;
  the cause was unresolved and under investigation in #403.
  *(Note, 2026-10-18: parity for the rule passed once the owner's decisions
  of that date were applied: `docs/research/parity-2026-10.md`. The figures
  this plan cites stand as recorded.)*
- **D9** Slice 5's eleven readings of ADR 0019 and ADR 0026 (the sale back
  to 98%, kill switch, incidents, order count, event types): **approved as
  built** (decided 2026-10-17, #352; ADR 0019 and ADR 0026 amendments).
- **D10** Slice 2's planner choices (budget-fitting buy scaling,
  `rebalance-in-progress`, parallel execution-report versions, a $2.00
  per-order fee allowance pending paper trading): **approved as built**
  (decided 2026-10-17, #357; ADR 0026 amendment).
- **D11** The fresh-run approval input `operator.run.approved`: **accepted**
  as specified in PR #414 (decided 2026-10-17, #365); ADR 0027 records it
  when that PR merges.
- Account opening, funding, rollovers and the Lightsail sign-up are the
  owner's to do; nothing here signs up for or pays for anything.
