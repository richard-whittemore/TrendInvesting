# The retired minimum-lot rule (D7-L)

**D7-L is retired; this page is history.** The owner decided on 2026-12-17
to delete it (ADR 0026, "Note (2026-12-23): D7-L is retired"). The engine
refuses `execution.share_quantity: "minimum-lot"` at start, and no shipped
configuration names it. It keeps the rule below only to replay recorded
logs. Leave those logs unchanged.

[Momentum](momentum.md) now accepts only D7-F (`"fractional"`). The
Traditional IRA uses a one-share increment because IBKR refuses fractional
orders over its API. A buy worth less than one share is skipped
(`below-increment`). Its money stays in cash and no other stock takes its place.
A sell outside the rebalance band is rounded down to whole shares too. If
that leaves nothing (one share held against a target of half a share, say),
the sell is skipped as `below-increment` and the holding stays.

## How to read a D7-L decision

Under the whole-share choice (D7-L), an account buys whole shares only. A
one-share order costs a commission whatever its size. A small account can
therefore be handed a target it cannot buy: the momentum book might ask for
$300 of a stock that costs $450 a share. (Fractional orders, D7-F, avoid
this; see the note above.)

The minimum-lot rule, called D7-L in the design (ADR 0026, point 2, and the
2026-10-17 amendment to it), deals with this before any order is planned. For
each stock the momentum book would hold, it compares the price of one share
(the previous session's raw close) with the dollar value that stock would get:
its weight, times the momentum share of the account (1 minus the bond share
from the glide path), times the account's net liquidation value (what the
account would be worth if everything were sold now; see the [glossary](glossary.md)).

If one share costs more than that value, the stock is **skipped** and the
next-ranked stock that is eligible, and within the sector cap, takes its
place. Weights are then worked out again for the new picks, and the check is
repeated until every stock in the book is affordable. A skipped stock is
never reconsidered in the same decision.

The decision records each skipped stock with the status `unaffordable`, the
price of one share and the target value it exceeded.

## A stock the account already holds is kept, not sold

Since rules version 1.17.0 (the owner's decision of 2026-10-18, ADR 0026
amendment of that date) the rule treats a stock the account already holds
differently. Before, a held stock that was still in the book but whose
target had dropped below one share's price was skipped like any other, so
the program sold the whole holding. Had the stock kept its target, the 25%
rebalance band or the whole-share rounding of the trade would have left a
holding of one share alone, and trimmed a holding of more shares down to one
share. Now the holding is neither sold
nor trimmed.

Now such a stock is **kept**:

- it keeps its place in the book, its sector slot and its weight, so no other
  stock takes its place;
- the program places **no order** in it at that rebalance: nothing is bought
  and nothing is sold, and it is not resized;
- the decision records it with the status `held-one-lot-short`, the price of
  one share, the target value, and the holding it keeps: the number of
  shares, what they are worth at the previous close, and that value as a
  share of the account. The decision's detail repeats these figures in a
  sentence.

At the next rebalance the stock is compared afresh. A stock that is **not**
held is still skipped and replaced as described above, and a held stock that
has dropped out of the book altogether is still sold in full.

**What this costs.** A kept holding is not trimmed, so it can be worth more
than its target, by up to about one share's price for each share held. The
owner accepted this for now; the recorded share of the account is how paper
trading will show how large it gets. The measurement behind the decision
(`docs/research/d7l-held-name-2026-10.md`) found the situation rare at
$30,000 (a stock kept three times in ten and a half years, never in the seventeen
years before) and no harm: returns and drawdown within noise, a few orders
and dollars of commission saved.

## When nothing is affordable

The rule only compares a stock whose target is above zero. Three cases follow
(ADR 0026 amendment, 2026-10-17, accepted by the owner 2026-10-18):

- **(a) Fully risk-off by design.** In a risk-off month with the risk-off
  fraction at 1, every stock's target is zero, so nothing is compared. The
  decision is made: the whole invested fraction goes to the risk-off
  instrument and every held stock is sold, as the risk-off rule asks. The
  decision's detail says so.
- **(b) Every stock with a target is unaffordable.** If no stock can be
  bought at its target and at least one was skipped as unaffordable or kept
  as a held stock one lot short, the decision is **withheld** with
  the reason `all-unaffordable`, and the account keeps the book it has. This
  is the same in a risk-on month and a partly risk-off month. A wrong net
  liquidation value or wrong prices would look exactly like this, and
  selling every stock on a wrong figure is the worse mistake. Every skipped
  stock is recorded `unaffordable` with its one-share price and target value,
  and the detail names the lot (one share), the momentum scale and the net
  liquidation value used. It also counts the candidates valued and found
  unaffordable, and the candidates left out for another reason (identical daily
  returns over the volatility window, so zero volatility), so a left-out name is never reported as
  valued. A stock with no sector label is not left out: it is ranked and
  valued like any other ([momentum-universe](momentum-universe.md)). The
  reporter sends this as an urgent alert, repeated until you acknowledge it.
- **(c) Some stocks are affordable.** The book is the affordable stocks after
  substitution, and the decision is made as usual.

A book with no stock and nothing skipped (nothing eligible) is withheld as
`no-eligible-names`.

## Orders that round to nothing: `strategy.order.skipped`

Whole shares also mean that a small trade can round down to zero shares. The
program records every such trade as a `strategy.order.skipped` event instead
of dropping it silently. It names the instrument, the shares the rule asked
for and one of the three reasons below. (Under D7-F, which the Traditional
IRA runs, the first two are replaced by `below-increment` and
`scaled-below-increment`: see "What can go wrong" below.) No alert is sent
for the first two; `held-by-working-sells` pages in an IRA. The daily summary
and the dashboard list the day's skipped trades under "Trades skipped", and
`journal-query orders` lists each as `skipped`.

- `below-one-share`: the trade the planner sized is less than one share. For
  a stock already held this is a trade past the rebalance band; a buy of a
  stock not held has no band.
- `scaled-below-one-share`: a buy was scaled down to fit the budget (the cash
  available, less the cash buffer and fees) and is left with less than one share.
  It records 0 shares when the scaled buys were still a hair over the cash
  and this, the last buy, gave up its only share ([momentum](momentum.md), step 9).
- `held-by-working-sells`: a sell finds its whole holding already committed to
  sells that are working.

## What is recorded, and when

Each momentum decision (`strategy.targets.decided`) carries the **MinimumLot
figures**: the net liquidation value and the momentum scale the stocks were
valued against. They are recorded exactly when D7-L valued the stocks: a book
the momentum rule decided under it, or one it withheld as `all-unaffordable`.
If the run then withholds a decided book (for example because bars are
missing or a rebalance is still in progress) the figures stay on the withheld
decision beside the unaffordable stocks they value. A decision the rule
withheld for any other reason compared no stock and records none.

The rule is not applied at all when there is no account snapshot as of the
previous close (the decision is withheld whatever the picks), or when the bond
share is 1 and there is no momentum sleeve.

## Rules versions 1.4.0 and 1.17.0

Keeping a held stock one lot short changes what the program does with it,
so the rules version moved to **1.17.0**; a journal written under 1.16.0 or
earlier does not replay under this build. The decision record stays at
version 5: the new status and figures appear only on a kept stock.


Applying D7-L changes which stocks the momentum rule picks, so the rules
version moved to **1.4.0**. The decision record is version 4 and the
configuration version 4 (share quantity `minimum-lot`). A journal written by
an earlier build was made without the substitution, so replaying it here
would pick different stocks. Such journals do not replay under this build and
the build refuses to claim an earlier version.

## Tests that back it

In `internal/targetweight/momentum/minimum_lot_test.go`:
`TestMinimumLotSkipsAPickWhoseOneShareExceedsItsTarget`,
`TestMinimumLotFreesTheSectorSlot`,
`TestMinimumLotIteratesUntilEveryPickIsAffordable`,
`TestMinimumLotUsesTheMomentumSleevesScale`,
`TestMinimumLotWithEveryPickAffordableIsTheBook`,
`TestMinimumLotWithNoAffordablePickPicksNothing`,
`TestMinimumLotRefusesBadInputs`, `TestDecideRecordsTheMinimumLot`,
`TestDecideSubstitutesAnUnlabelledNameForADearOne`,
`TestDecideExplainsAFullyRiskOffLiquidation`,
`TestMinimumLotLeavesAFullyRiskOffBookAsSelectBookMakesIt`,
`TestDecideWithholdsAnUnaffordablePartialRiskOffBook` and
`TestDecideWithNoCandidateUnderTheLotIsStillWithheld`.

In `internal/targetweight/momentum/minimum_lot_held_test.go`:
`TestMinimumLotKeepsAHeldPickOneLotShort`,
`TestMinimumLotKeepsAHeldPicksSectorSlot`,
`TestMinimumLotStillSkipsAPickNotHeld`,
`TestMinimumLotKeepsAHeldPickThatBecomesDearOnALaterPass`,
`TestMinimumLotPicksAHeldNameThatBecomesAffordable`,
`TestMinimumLotRefusesABadHolding`,
`TestDecideKeepsAHeldPickOneLotShort` and
`TestDecideWithholdsABookWithNoAffordablePickThoughOneIsHeld`.

In `internal/targetweight/momentum_d7_held_test.go`:
`TestMinimumLotKeepsAHeldNameOneLotShort` (no order for the kept stock, the
held stock outside the book still sold) and
`TestMinimumLotWithholdsAnAllUnaffordableBookThoughOneIsHeld`.
`TestIRAPlacesNoOrderForAHeldNameKeptOneLotShort` (in `internal/orderplan`)
pins the planner, `TestHeldOneLotShortNamesValidate` (in `internal/event`)
the recorded figures, and `TestRulesVersionDeclaresTheHeldNameKeptOneLotShort`
the version.

`TestHeldOneLotShortReplayFixture` (in `momentum_d7_held_replay_test.go`)
pins a whole synthetic run, with one AAA share kept, byte for byte against
the committed journal `testdata/held-one-lot-short.journal.jsonl` and
replays it to the same decisions. After a deliberate change to the rule or a
rules-version bump, regenerate the journal with
`go test ./internal/targetweight -run TestHeldOneLotShortReplayFixture -update`
and read the diff before committing it.

In `internal/targetweight/momentum_d7_test.go`:
`TestMinimumLotSubstitutesAnUnaffordablePick`,
`TestMinimumLotValuesTheMomentumSleeveAfterTheGlide`,
`TestATradeRoundedToNoShareIsRecorded`,
`TestMinimumLotRunReplaysByteIdentically`,
`TestMinimumLotDoesNotApplyWithNoMomentumSleeve`,
`TestMinimumLotMovesAFullyRiskOffBookToTheRiskOffInstrument`,
`TestMinimumLotIsNotAppliedFromALateSnapshot`,
`TestMinimumLotFiguresOnlyWhenPicksWereValued` and
`TestMinimumLotWithholdsAnAllUnaffordableBook`.

`TestRulesVersionDeclaresMinimumLot` (in `rules_version_test.go`) pins the
version, `TestOrderSkippedValidate` and `TestUnaffordableNamesValidate` (in
`internal/event`) pin the recorded payloads, and
`TestAnAllUnaffordableWithholdIsUrgent` (in `internal/report`) pins the
alert.

## What can go wrong, and what the program does then

The reporter sends no alert for a skipped trade, except `held-by-working-sells`,
which pages in an IRA. The daily summary and the dashboard list the day's skipped trades under "Trades
skipped" (each with its side, the shares the rule asked for and its reason),
and `journal-query orders` lists every one as `skipped`
([journal-query](journal-query.md)).

The two D7-F reasons below (`below-increment` and `scaled-below-increment`)
are the ones the Traditional IRA records. The daily summary, the dashboard and
`journal-query orders` list them too. Such a record states the money the trade
was worth, not a number of shares, so those three show that amount, labelled
`value`, and the increment the record states, for example `value 12.50
(increment 1 share)`, instead of a share count. Money in whole cents shows two
decimals; any other amount keeps every recorded digit (`value 12.345`). For
`scaled-below-increment` the amount is the one before the budget scaled it:
`value 1500.00 before scaling to the budget (increment 1 share)`. A
`held-by-working-sells` skip in the Traditional IRA is a fractional record too
and reads the same way. If the record names no increment, the value is shown
alone. A whole-share record keeps its share count.

| What you see | What the program does | What you do |
| --- | --- | --- |
| `all-unaffordable`. Alert: `<account>: rebalance withheld (all-unaffordable)`, urgent and repeated until you acknowledge it, with the detail naming the one-share lot, the momentum scale and the net liquidation value used, and how many candidates were valued and found unaffordable | No stock with a target above zero can be bought at its target (or the only ones are held stocks kept one lot short). Decides nothing, keeps the book the account holds, orders nothing. Every skipped stock is recorded `unaffordable` with its one-share price and target value. | Check the net liquidation value in the detail against the broker, and the one-share prices of the `unaffordable` names against the market. If the figures are right, the account is too small for the book; nothing to fix, and the next month decides afresh. If they are wrong, fix the data; the next decision runs on it. |
| `below-one-share`. No alert. Listed under "Trades skipped" in the daily summary and the dashboard, and as `skipped` in `journal-query orders`, with the instrument and the shares the rule asked for | The trade the planner sized is less than one share, so whole-share rounding leaves none. For a stock already held this is a trade past the 25% rebalance band; a buy of a stock not held has no band. Nothing is sent for it. | Nothing. The next month compares again. If it keeps happening for a stock you want, the account is small for that stock's price. |
| `scaled-below-one-share`. No alert. Listed under "Trades skipped" in the daily summary and the dashboard, and as `skipped` in `journal-query orders` (the scale used is in the journal's `strategy.order.skipped` record) | A buy was scaled down to fit the budget (the cash available, less the cash buffer and fees) and is left with less than one share. Nothing is sent for it. | Nothing. The next month decides afresh. |
| `below-increment` in a fractional `strategy.order.skipped` journal record, with the requested monetary value and configured increment | Under D7-F (ADR 0026, D7-F engine implementation amendment), the planner divides the monetary delta by the raw reference price using exact decimal arithmetic and rounds down to the configured increment. The result is zero, so nothing is sent for it. | Check the recorded requested value, reference price and increment against the account configuration. If correct, nothing to fix; the next rebalance compares again. |
| `scaled-below-increment` in a fractional `strategy.order.skipped` journal record, with the requested monetary value, configured increment and budget scale | Under D7-F (ADR 0026, D7-F engine implementation amendment), a buy is scaled down to fit the budget and rounded down to the configured increment. The result is zero, so nothing is sent for it. | Check the recorded budget scale and increment. If correct, nothing to fix; the next month decides afresh. |
| `held-by-working-sells`. In an IRA it pages: `<instance>: sell of <instrument> held back, ...`, urgent, repeated until acknowledged. Listed under "Trades skipped" in the daily summary and the dashboard, and as `skipped` in `journal-query orders` | A sell was sized at one share or more, but the whole holding is already committed to sells counted as still working, so there is nothing left to sell. Nothing more is sent. A sell that is only cut by that count is planned for the rest and pages the same way. | Follow the page ([alerts](alerts-and-dashboard.md), "What pages for an IRA"): check IBKR; a cleared sell no IBKR report has ended stays counted, and the exit is skipped again next month, until a fresh run. If the engine is Halted, or Degraded on the holding, clear that incident in that run's approval, or the sell stays refused. |
| `cash-account-sold`. No alert. Listed under "Trades skipped" in the daily summary and the dashboard, and as `skipped` in `journal-query orders`, with the shares or requested value the buy was planned at | Only under `execution.cash_rule: cash-account` (Momentum 1.52.0; ADR 0026, amendment of 2026-12-25), which no configuration uses yet. The rebalance planned a sell, or met a sell still working or one skipped as `held-by-working-sells`, so its buy phase is never planned: a Cash-type account would otherwise buy with unsettled proceeds. Each planned buy is recorded skipped and its weight stays in cash. Sells are not affected. | Nothing to fix. The next monthly decision plans afresh; two selling months in a row both buy nothing. |
| `negative-cash`. No alert from the engine. Listed under "Trades skipped" in the daily summary and the dashboard, and as `skipped` in `journal-query orders` | Only under `execution.cash_rule: cash-account` (ADR 0026, amendment of 2026-12-25). The decision's account snapshot read negative total cash, or a negative settled cash, so no buy is planned from it. Sells are not affected. | Check the account's cash at IBKR: a debit in a Cash-type IRA is not expected. Follow `docs/runbooks/halted-account.md` if IBKR shows one. |
| A held stock listed `held-one-lot-short` in the decision, with its holding and share of the account | Intended. It keeps its place and weight in the book and no order is placed in it: not bought, not sold, not trimmed. | Check its recorded share of the account. If it has grown large, the account is small for that stock's price. The next rebalance compares it again. |
| A stock listed `unaffordable` while the book still decides | Intended. The stock is skipped and the next-ranked eligible stock within the sector cap takes its place. The decision keeps whether the backtest would have picked it, so the difference can be measured. | Nothing. |
| The decision says every pick's target is zero (fully risk-off) | Intended, not a fault: nothing is compared, the whole invested fraction goes to the risk-off instrument and every held stock is sold. | Nothing. |
| The decision is withheld because there is no account snapshot as of the previous close (a stale account snapshot; owned by [engine](engine.md)) | The minimum-lot rule is not applied and nothing is traded until the next decision. | See the engine chapter's table. |
| The decision is withheld for missing bars, or because an earlier rebalance is still working | Withheld as before; the minimum-lot figures stay on the withheld record beside the unaffordable stocks they value. | See [engine](engine.md) and [momentum](momentum.md). |
| No stock can be picked and none was skipped as unaffordable (nothing eligible; owned by [momentum](momentum.md)) | Withheld, book kept. | See the momentum chapter's table. |
| An old journal will not replay | Journals written before rules version 1.4.0 (and, since the held-stock change, before 1.17.0) do not replay under this build; they are history only. | Start a new run from the current build. |

