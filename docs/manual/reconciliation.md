# The morning reconciliation

## What it does and why it exists

The engine keeps its own record of what each account holds. IBKR keeps the
real one. They can drift apart: a fill report goes missing, a dividend posts,
someone trades by hand, or IBKR liquidates a position. The morning check
built so far catches only some of these (see "What the morning check covers,
and what it does not"). Every decision the
engine makes rests on what it believes you hold, so a difference it cannot
explain is a reason to stop taking on new risk (ADR 0019).

At every start of the IBKR adapter, at every reconnect, and with every
delivery of market data, the adapter reads the account's positions and cash
from IBKR and records them in the journal. A delivery's goes ahead of that
day's account snapshot, so the engine compares IBKR's holdings with the book
it holds before the new snapshot replaces it: shares no fill explains are
found, never taken over. A run's first delivery carries it right behind the
first account snapshot, which is the engine's first book. A start's or a
reconnect's is read only once every trade IBKR replayed has its commission
and its fill has reached the engine. Before the engine holds any account
snapshot there is no book to compare, so the adapter sends none at a start
or reconnect then. At a start or reconnect the adapter also reads IBKR's
open-order list, each time to its end, until two reads in a row agree, and
then the account, whose own list must show the same working orders (if an
order filled, was cancelled or was placed meanwhile, both are read again, up
to four account reads), before it compares anything or sends any order: an
order still working at IBKR is matched to the engine's order, never reported
missing because one read was cut short. After each of these reads the
adapter waits until IBKR has sent no open-order message for 2 seconds; a
read during or after which an order or an end-of-list mark arrived that no
list was waiting for may have been cut short, so it counts as no read and
the list is read again. Messages that never pause for 2 seconds within 10
drop the link, which is made again and matched again; a link dropped during
three reconciles (these reads and the account read) in a row, with none
completed between them, stops the adapter (`ReconcileIncomplete`), and so
does a list IBKR never finishes three times in a row. Between 23:40 and 1:00
New York, while the Gateway restarts, the adapter does not stop for an
incomplete read, even with an order due: it waits and reads everything again
after 1:00 ([IBKR adapter](ibkr-adapter.md), "Nightly Gateway restart"). An
execution that arrives during these reads and is not among the executions
just read (an order placed by hand that filled at once) has everything read
again. After three
disagreements in a row, or four account reads that never agree, the adapter
stops (`ReconcileIncomplete`) and nothing is sent; start it again once
nothing is being placed, filled or cancelled at IBKR. An account read at a start or reconnect that IBKR answers without the positions or the cash
is different when no order is due: the adapter keeps its link, sends
nothing, and reads again after 1, 5 and 15 minutes, then every 30, and the
reporter pages once after 60 minutes, or at once for a delivery waiting
behind it (ADR 0019 and ADR 0025, amended 2026-12-14; [IBKR
adapter](ibkr-adapter.md), "A reading of positions or cash that stays
incomplete"). With an order due it is still three reads, then a stop (outside the
nightly restart). An order or a trade of that day at IBKR that no run of the
engine released (one you placed by hand, say) also stops the adapter, at any
hour: it sends nothing, and no reconciliation for that read ([IBKR
adapter](ibkr-adapter.md), "IBKR shows N unexplained open order(s) or
execution(s)").

The engine compares IBKR's figures with its own book and decides one of five
things:

| Result | What it means | What happens |
| --- | --- | --- |
| **matched** | IBKR's figures equal the book, and nothing has changed since it | nothing; no alert |
| **explained** | they differ, but journalled events account for every difference exactly | nothing; no alert |
| **unexplained** | a difference no journalled event accounts for | the account goes **Degraded** on exactly what differs, and you get one urgent alert |
| **unverifiable** | IBKR's figures could not be read, or cannot be compared | the account goes **Halted**, and you get one urgent alert |
| **pending-cash-read** | only the cash differs, on a day the Flex reader has not yet read (a deposit or withdrawal, or broker interest, a fee or a commission adjustment, it has not yet recorded may explain it) | the account's state does not change, and you get one reconciliation alert. **More cash** than the book (like a deposit): buys are not stopped, but they are sized without the new cash until the reader's record explains it, so a credit IBKR reverses is never invested. **Less cash** (like a withdrawal): every buy waits (refused `pending-cash-decrease`) until it is settled, and the first refused buy sends one more urgent page, the later ones none; sells and exits go on. The difference is checked again at each later reconciliation (below, "A deposit or withdrawal you make") |

A matching reconciliation changes nothing and sends nothing.

## What the morning check covers, and what it does not

The book is replaced by every close's account snapshot, and that snapshot
already contains the session's fills. Two checks keep a difference from
slipping into it:

- **The reconciliation with each delivery** compares IBKR's holdings and cash
  with **the previous close's snapshot, plus the events the journal recorded
  since that close**. It is taken when the session's market data is
  delivered (normally the morning after the close), from the same reading as
  the new snapshot, and goes ahead of it, so it covers the whole session as
  well as the night before. It catches a manual trade placed overnight, before the open
  or during the session, a dividend, split or fee posted overnight, IBKR
  liquidating a position, a fill whose report the engine never received, and a
  fill the journal recorded that IBKR does not show.
- **The close-snapshot check** (built 2026-10-21, ADR 0019 amended): before a
  new account snapshot becomes the book, the engine itself compares the
  snapshot's holdings with the book in force plus the fills, dividends and
  splits journalled since. A holding they do not explain (shares bought or
  sold by hand during the session, a fill the engine was never given, or a
  fill the journal recorded that IBKR does not show) is an unexplained
  difference: the account goes **Degraded** on that stock and you get the
  reconciliation alert, its ID `close-snapshot:<snapshot ID>`. A delisting,
  merger or symbol change journalled since the book cannot be applied, so the
  check is unverifiable and the account goes **Halted**, as for any
  unverifiable reconciliation. This does not rely on the adapter: it holds
  for every snapshot after a run's first, stamped at the close or at the read
  time, whether or not a reconciliation came with it. When the delivery's
  reconciliation already found the same holdings against the same book, with
  no fill or corporate action journalled after it or dated between the
  reconciliation's reading and the snapshot's (whichever came first), the
  check sends nothing more: one difference is one alert. A Halt is sent
  unless the account is already Halted for the same change. It compares holdings only, never cash.

What neither catches:

- **A difference within one session that leaves the holdings as they were**,
  such as a sale and a repurchase of the same shares by another program. It
  shows only in cash, which is compared as one net total (below) and, for the
  joint account, not at all.
- **The run's first book.** The engine has nothing to compare a run's first
  snapshot with; the adapter compares that reading with the previous run's
  last close or the starting book you approved, and halts the account if it
  differs ("What can go wrong").
- **A difference that remains in the close snapshot after arising between the
  checks while the market is open.** The after-fill, pre-order and scheduled
  reconciliations ADR 0019 asks for are not built yet (see the last section),
  so such a difference is found at that session's close, not when it happens.

## What "the book" is

The book is the last account snapshot the engine read: the holdings (and, for
an IRA, the cash) IBKR reported at the previous close, which is what the
engine sized its orders from. The reconciliation starts from that and applies
every event the journal recorded since:

- **a fill** of one of our orders: its shares, and its cost or proceeds and
  commission;
- **a dividend**: the cash IBKR posted;
- **a split**: the holding converted at the split's ratio, and any cash paid
  for a fraction of a share;
- **a deposit or withdrawal** the Flex reader recorded (below): the cash in
  or out, and nothing else. One dated before the book is already in it; so
  is one dated the evening of a close, after 4 p.m., since the close's
  reading is taken after the close (the next morning);
- **broker interest, a fee or a commission adjustment** the Flex reader
  recorded in its costs ledger (below): the amount as IBKR states it, so
  interest received adds to the cash and interest paid, a fee or a
  commission adjustment takes from it, at its latest value when IBKR has
  restated it (a reversal counts as nothing), each cost rounded to the cent
  on its own. It is dated and placed as a deposit is: one dated before the
  book is already in it. If IBKR restates a cost a pending difference
  already counted to a date outside that difference's window, what it was
  counted at comes off the difference again. A commission posting under the
  execution ID of any fill logged in the run is that fill's commission,
  which the fill already counts, so it is not counted again, even when the
  fill is older than the book (built 2026-12-04, ADR 0019 amended).

Anything else that changes a holding (a delisting, a merger, a symbol change)
is not something the book can apply yet, so a reconciliation that meets one is
unverifiable.

The rules are strict on purpose:

- **Every share and every cent counts.** There is no "small enough to
  ignore". A difference of one share or one cent, in either direction, is a
  difference.
- **The engine never copies IBKR's figures to make a difference go away.** It
  only accepts a difference that a recorded event explains.
- **Timing.** An event stamped in the same second as a snapshot counts as
  coming after it, so it is never counted on both sides. A fill stamped in the
  same second as the morning read is therefore not in that read; if IBKR's
  figure does include it, the result is a difference and the account is
  Degraded. That is the safe side to err on.
- **Cash.** Cash is compared in whole cents, with a half cent rounded away
  from zero: $0.145 is 15 cents. Each fill's value (its quantity times its
  price, worked out exactly) is rounded to the cent fill by fill. A
  commission is rounded **once per order**: the exact commissions of all the
  order's fills are added up and the order's total is rounded. An order
  filled in three parts at $0.004 each costs one cent ($0.012), not nothing.
  Each fill carries the cents the order's rounded running total gained with
  it (here 0, 1 and 0), taking the fills in the order they were made, so the
  fills' cents always add up to the order's rounded total, a check between
  two fills of an order counts the right cents, and a replay or a resumed
  run books the same cents. A run recovered from a decision books the same
  cents only if that decision lists every fill of the order: a fill the
  earlier run journalled after the decision is not in the order's running
  total there. This rule was adopted because it reproduced
  IBKR's total cash to the cent on the Traditional IRA's paper account on
  2026-12-01 (81 fills of 27 orders: $42.97 of commission, where rounding
  each fill's gave $42.98, a cent off). That day does not prove how IBKR
  rounds: IBKR keeping the exact fractions and rounding only its cash total
  fits it too, and the two can differ by a cent over many orders. IBKR's
  per-execution commission (`ibCommission` on a Flex Trade Confirmation,
  not yet in the saved trades query) would settle it. If they ever differ,
  the cent shows up as a cash difference (pending-cash-read, then
  unexplained), never silently. The
  joint account's cash is not compared on the server yet (below, "The joint
  account's cash"); the result says so. Its positions are.
- **Cash is one net total.** IBKR's total cash (`TotalCashValue`) is a single
  figure, so the engine can compare only the whole: the book's cash plus every
  journalled fill, commission, dividend, cash in lieu, deposit and withdrawal,
  against IBKR's one number. When they differ, the result lists those parts
  beside the difference (`deposits and withdrawals` only when there was one). But two activities the journal has not recorded that cancel
  each other out (a $12.30 fee and a $12.30 credit, say) leave the total
  unchanged, so they are **not detected**, and a recorded dividend does not
  prove that nothing else moved. A comparison's detail states this limit
  whenever it compares cash, an unverifiable one whenever it reports a cash
  difference. A later settlement of pending cash names its remaining
  difference without repeating it.
  Matching each cash activity to one of IBKR's own activity rows
  is not built yet.

## What Degraded means here

The scope is exactly what differs:

- **A holding that differs** (SPY 140 at IBKR where the book says 147, a
  position IBKR shows that the book does not, or one the book has that IBKR no
  longer shows): that instrument is frozen. No order goes for it, except, for
  the joint account, the one sale back to 98% described in
  [states-and-kill-switch](states-and-kill-switch.md). Sells on other
  instruments carry on.
- **Cash that differs**: no instrument is frozen. Every buy is refused, since
  buys are sized from cash, and sells carry on.

A later difference widens the scope; it never narrows it. A later matching
reconciliation does **not** bring the account back to Normal. Only you can,
through the recovery procedure in `docs/runbooks/reconciliation.md`: a
fresh run you approve, clearing the incident by its ID.

## What you see

The journal records, for every reconciliation:

- `account.reconciliation`: what IBKR reported, recorded as an input, so a
  replay never asks IBKR again;
- `risk.reconciliation.result`: the engine's verdict, with every component
  listed (unchanged ones too), its book, expected and observed figures, the
  difference, and the events that explained it. A close-snapshot check that
  found a difference is recorded the same way, its ID `close-snapshot:` and
  the snapshot's ID, its input the `account.snapshot`, and cash not
  compared;
- `strategy.engine.state`, only when the state moved: Degraded with its scope,
  or Halted, with the reason `reconciliation-unexplained` or
  `reconciliation-unverifiable`.

A replay of the same journal gives the same verdict and the same state change,
byte for byte.

The alert (see [alerts-and-dashboard](alerts-and-dashboard.md)) is one per
mismatch, urgent, on every channel you named. It includes the engine-state
change the reconciliation caused. A reconciliation that matches or is
explained sends nothing. The alert says what differs, the state the account
is now in, what it still does and what it has stopped doing.
The state is the account's whole state, not just this
reconciliation's: an account already Halted is told it is still Halted, and a
Degraded account's scope includes what was already frozen. The alert repeats
(every 30 minutes by default) until you acknowledge it with
`operator acknowledge` ([operator](operator.md)), with one exception: a
pending cash increase is sent once, for information, when the account is
Normal, the kill switch is off and no earlier decrease is undecided
([alerts-and-dashboard](alerts-and-dashboard.md), "Action needed or for information").

Read the full alert on your own ntfy server or the dashboard for the figures
and the reasons a comparison failed. For an **unverifiable** result, the
private alert lists those reasons first, then the differences the engine
can still verify. For each position it names the instrument and shows the
book, expected and IBKR quantities in shares, including fractions. An
**unexplained** difference on a Degraded account reads the same way in the
alert: a fractional holding shows as, for example, `SPY: book 12.3456,
expected 12.3456, broker 12.3455 (residual -0.0001)`, and a whole holding
on that account reads in shares too (`book 5`, not `book 50000`). Only an
account kept in whole shares reads exactly as before. The Degraded state's
own alert and the session-start state alert, whose detail names the
reconciliation and repeats its result, show the same figures in shares when
the result is in the journal they read. The journal itself keeps that result's
detail in ten-thousandths of a share (`book 123456, expected 123456, broker
123455 (residual -1)`), the form it has always recorded, so that replaying a
recorded journal reproduces it byte for byte; the alert converts each
position's figures to shares from the result's components. If the alert
cannot match a position's figures to the journalled detail exactly once, it
shows the journalled detail unchanged rather than guess. Likewise, a state
alert whose result is not in the journal it reads, or whose detail is not
exactly "reconciliation", the reconciliation ID and that result's detail,
shows the state's detail as recorded, in ten-thousandths. The
signed residual is IBKR's quantity minus the quantity expected after
journalled changes. A cash difference includes the parts of the expected
balance and the limit of comparing one net total.

If the observation predates the book, or no book has been recorded yet (for
example, the first snapshot was refused because IBKR sent no settled cash),
there is nothing to compare against and the alert shows no residuals. If a
fault prevents the engine from applying a journalled change, it leaves out
the residual for that instrument (for a symbol change, the new symbol's
too) and the cash difference. For example, if
the engine cannot convert a TLT fill's value to cents, it can still show a
SPY difference. A fault in the book's cash or an unknown cutoff for cash
postings rules out only the cash comparison. The journal keeps the
component figures for audit. An omitted residual does not mean the figures
matched. The whole account stays **Halted**.

Pushover carries a short page. The public ntfy relay
names what is in doubt without figures. If the comparison could not be
verified, the relay says so and points you to the private channel for the
reasons, which can include amounts. The private GitHub alerts repository
gets a redacted copy of that public text.

`journal-query refusals` shows the engine-state change and its detail, but
no `journal-query` report lists the reconciliation result's figures
themselves ([journal-query](journal-query.md)).

## What the adapter sends

If the [daily or cumulative book](ibkr-adapter.md#the-book-basis) lacks
readable total cash, the adapter stops **before comparison**. It stages
no batch and reports `ResolveRefused` with the log and input ID. Follow
[starting a fresh run](restart.md#starting-a-fresh-run). A comparison
mismatch happens later, when the new reading differs from the book
after accounting for the movements since its cutoff.

The adapter reads positions, the account values (net liquidation, total cash,
Excess Liquidity, from IBKR's account updates: [the IBKR adapter](ibkr-adapter.md),
"How the balances are read") and every open order in one pass, then asks IBKR the time.
The open orders in the records below are the list taken in that one-pass
read. The rule of two agreeing reads (and the stop after three disagreements)
belongs to the start's and reconnect's reconciliation read, described at the
top of this page, not to this read. The adapter asks for one list at a time,
so an earlier list's late orders are never read as a later one's, and takes
the list and end-of-list mark IB Gateway sends unasked as a session starts
before it asks for anything. Whether a live Gateway always sends that mark in
time is still to be confirmed on the first live Gateway ([the IBKR adapter](ibkr-adapter.md), "Reports").
From that one read it builds the records the engine reads:

- the engine's **account snapshot** (`account.snapshot`), positions and net
  liquidation, the **book** the strategy decides from;
- the **broker snapshot** (`account.broker.snapshot`), which the risk gate
  sizes sells and the sale back to 98% from, and the margin alarm watches;
- the **reconciliation** (`account.reconciliation`), positions and total cash
  for the comparison, stamped with the true read time.

After a session's close, the account and broker snapshots are stamped as of
that close when the reading can stand for it (your decision of 2026-10-18:
nothing working at IBKR, no execution since the close, read on the close's
own date or, from your decision of 2026-10-27, the next morning with the
Flex reader's executions proof, below), else at the read time ([paper trading](paper-trading.md), "A
paper day"). The reconciliation always carries the read time, so it is
never earlier than the book it is compared with.

Its main loop sends all three with every delivery of market data, the
reconciliation ahead of the snapshots once the engine holds a book, and a
reconciliation alone at every start and reconnect once it does.

Every field is always stated. A list with nothing in it is sent as an empty
list. Something IBKR did not deliver, or delivered in a form the engine cannot
represent (a fractional share, an option, a balance in another currency, an
order with an unknown status), is named as **unreadable** and carries no
value; it is never sent as zero. Times are whole seconds. If IBKR could not
answer the time after the read, the read is not bounded by IBKR's clock and
every component is unreadable.

The engine reads these records the same way when a field is missing. A
total cash, net liquidation or excess liquidity that a record leaves out, or
sends as `null`, counts as **unreadable**, exactly as if the adapter had
listed it. It never counts as zero, and the rest of the record is still used
(ADR 0019, "An unavailable balance is not zero"). A reconciliation
without its cash halts a cash-bearing book as unverifiable. When Boost's
book states no cash, only positions are compared and a match sends no page.
A broker snapshot the reporter cannot decode for any reason has its own
[urgent alert](alerts-and-dashboard.md). A readable snapshot
without net liquidation withholds the sale back to 98% as
`broker-values-unreadable` rather than raising a false urgent alarm. The
engine refuses two records outright:

- a broker snapshot that leaves net liquidation out but states IBKR's figure
  at the read (`read_net_liquidation`), as it refuses one that lists net
  liquidation unreadable beside that figure;
- any record of either kind that states a top-level field twice, including
  in another letter case. The engine would otherwise use whichever copy came
  last.

The journal keeps the record's bytes as they arrived. No writer in this
project sends a missing balance or a repeated field, so these rules guard
against a faulty producer. They are not part of normal running.

Two conservative choices, both of which can only make a sale smaller:

- an open order's remaining quantity is its total quantity, since IBKR's
  open-order report does not carry what has filled;
- an order IBKR holds back (`Inactive`) counts as one that may still execute.

## Deposits and withdrawals, read from IBKR

**In short: deposit any time; nothing to do.** The reader records it the
next weekday morning (from 5:30 a.m.) once IBKR's statement lists it,
sometimes a day later, and the strategy invests it at the next decision after
the reader has recorded it (until then buys are sized without it). A deposit
of more than 1% of the account's value (a typical IRA contribution is), if
the reader has not recorded it before the session's morning reading, makes
that reading stamped at its read time, so the engine withholds any decision
due. The joint account has one due every session, so it pages `decision
withheld`. The Traditional IRA has one due only at a month's last session: that
day the page is `rebalance withheld`; on any other day nothing is withheld, and
the page says the reading after the close could not stand for the close
([market data](market-data.md), "When a failed reading pages you"). Either is
expected, and it is still nothing to do, except that a withheld rebalance is
skipped for the month ([the runbook](../runbooks/missed-rebalance.md)). A
withdrawal is the same, except that buys wait until the reader has recorded it
(sells and exits go on); the next decision then sizes from what is left. (Keep
a withdrawal within the account's cash: IBKR refuses one larger, and the
program treats a recorded one as a difference.)

### The joint account's cash

Boost's engine reads the account snapshot in two versions. Version 3, which
the joint account's adapter sends today, states no cash, so the
reconciliation compares positions only and its result says so
(`"cash_compared": false`). Version 4 states IBKR's total cash, a margin loan
as a negative figure, and the engine then compares it to the cent, as an
IRA's (built 2026-12-15, rules version 1.39.0; not yet switched on):

- one cent that nothing recorded explains makes the account Degraded on
  `total-cash`: buys stop, sells carry on;
- fills, transfers, broker interest and fees explain the cash they moved, as
  below. Interest on the margin loan is pending until the Flex reader
  records it, and because it lowers the cash, **every buy waits** meanwhile.

**The first cash figure is never taken on trust.** A run's snapshots all
state cash or none do: the engine refuses a change of version within a run,
so the switch comes with a fresh run. How that run's first reading is checked
depends on its approval:

- **You state no cash in it.** The adapter counts the cash from the last one
  verified (the last you stated, or the last a reconciliation explained),
  with every fill, transfer and cost since. It must be **exact to the cent**.
  If it is not, or there is none to count from, the reading is not sent as
  the book, the account is Halted, and the adapter's log says why.
- **You state the cash in it** (`operator approve ... -positions ... -cash
  <TotalCashValue> -currency USD`). Your figure is the one compared with. As
  for any run, a first reading **within 1% of net liquidation** of it is
  taken, the difference recorded as `cash drift`; beyond that the account is
  Halted.

State the cash when you make the switch: months of small postings make an
exact match unlikely.

**Do not set `account_snapshot_version` to 4 for the joint account yet.**
Three things come first:

- IBKR must be seen to send `SettledCash` for the joint account ([IBKR
  adapter](ibkr-adapter.md), "Listing the account's balance keys"). Version 4
  needs it, and IBKR does not send it for the paper IRA. Without it no
  reading is complete and nothing is delivered;
- the engine must read the Flex reader's dividends. Until it does, each SPY
  dividend is a cash difference nothing explains, and degrades the account;
- it must be decided what Boost's buys do while a cash **increase** is
  pending. An IRA leaves the new cash out of its buys. Boost sizes from the
  account's net liquidation, which includes it, and does not leave it out.

### A deposit or withdrawal you make

What happens to an IRA's reconciliation when you move money (built
2026-10-21, ADR 0019 amended; the joint account's book carries no cash today, so
there nothing changes and the next decision simply sees the new net
liquidation):

1. **During the day**, the money lands at IBKR. The Flex reader runs only
   the next weekday morning (from 5:30 a.m.), and IBKR may list a day's
   transfer only a day later, so a reconciliation before the reader has
   recorded it finds IBKR's cash higher (or lower) than the book and nothing
   recorded to explain it.
   Because the reader has not yet read that day, this is a **pending cash
   read**, not a difference: one reconciliation alert, `<account>: reconciliation
   pending-cash-read (<id>)`, and the account's state does not change. What
   it does to buys depends on which way the cash moved:
   - **more cash than the book** (a deposit): buys carry on, but they are
     sized from the cash in IBKR's snapshot that the decision used, less
     the new cash, so money IBKR reverses or posted in error is never
     invested. The new cash is taken off whenever the snapshot's cash could
     include it: the reconciliation that found it was read no later than
     the snapshot's cash. A close's snapshot is labelled with the close but
     read after it (the next morning, when the day's file arrives),
     alongside its reconciliation, so it counts as holding everything up to
     midnight New York time on the close's day; a reconciliation of that
     day is taken off, and one on a later day is not. If the engine cannot tell
     how long the snapshot's cash holds, it takes the new cash off. If the
     sum of those pending increases exceeds the largest amount the engine
     can count in cents, Momentum leaves no buy budget at all, including
     any sale proceeds available then or later, and records each buy as
     skipped at zero scale.
     The deposit is invested at the first decision after the reader's
     record explains it;
   - **less cash than the book** (a withdrawal): every buy on the account
     waits, refused with the reason `pending-cash-decrease`, so no order is
     sized on cash that may not be there; sells and exits go on, as while
     Degraded. Each refused buy is recorded, but only the first one pages you
     (`<account>: order refused (pending-cash-decrease)`), once for the whole
     pending difference. Buys go again as soon as the difference is settled.
   A reconnect that reads the account again before the book changes finds
   the same difference, even after a trade has filled: its result says so,
   it sends no second alert, and it is settled with the first.
   The alert's text says how much, which way, on what day, the state the
   account stays in, what buys and sells do in that state, and what happens
   if it stays unexplained, for example: "trad-ira: cash differs from the book by 500.00 USD (an
   increase, like a deposit) on 2026-10-21; the Flex reader has not covered
   that day yet; the account stays Normal; buys continue, sized without the
   increase until the reader explains it; it becomes Degraded if unexplained
   after the Flex reader covers 2026-10-21 or more than 2 sessions close
   since, whichever comes first." For a withdrawal it says "(a decrease,
   like a withdrawal)" and "buys are withheld until the reader explains it,
   and sells and exits continue". When the account is already Degraded or
   Halted, or the kill switch is engaged or its latest record cannot be
   read, either way the text says instead what the gate refuses in that
   state: Halted refuses every order, and an engaged kill switch every order
   (in the joint account, both but the one sale back to 98%); Degraded
   refuses every buy and the sells its scope freezes; an unreadable kill
   switch record gives what the state refuses for certain, then what an
   engaged switch would. The closing clause follows the state: a Degraded
   account's scope takes in cash if the difference is unexplained (one
   already Degraded on cash remains so), and a Halted account stays Halted
   ([alerts and the
   dashboard](alerts-and-dashboard.md), the pending-cash-read row, has the
   words). The private text keeps the gate's figures but, outside Normal or
   with the kill switch not off, not the gate's own words on buys (a
   detail whose words on buys are not the gate's own keeps only its
   figures). The
   public relay's copy leaves the amount out.
2. **The next morning**, the Flex reader runs first (5:30), and records the
   transfer if IBKR's statement already shows it; the adapter's reading then
   finds it explained. If the statement does not show it yet, the adapter
   compares the reading after the close with the previous close with the
   transfer unrecorded, so a deposit
   or withdrawal of more than 1% of the account's net liquidation is more
   than the adapter's drift bound: the reading is stamped at its read time
   (`not_as_of_close`), the engine withholds any decision due as stale, and
   the reporter pages that as well, for the Traditional IRA on a day with no
   decision too ([market data](market-data.md), "When a failed reading pages
   you"). A smaller one is within the bound: for a
   deposit, that session's decision goes ahead but sizes its buys without the
   new cash, still unexplained; for a withdrawal, its sells go and its buys
   wait, as step 1 says. A later morning's reading records the transfer in
   the ledger once IBKR's statement shows it, and the engine journals it
   before IBKR's next reading reaches it.
3. **At the first reconciliation after the reader has covered the day**
   (usually the next morning, sometimes the one after), the engine checks the
   pending difference again against what the reader has recorded since.
   Explained to the cent, it is settled: a `risk.reconciliation.result`
   saying `explained`, with the transfer's ID (or the cost's, for broker
   interest, a fee or a commission adjustment), and no alert. That is the
   usual end. The strategy invests a deposit at the next decision after the
   reader has recorded it, usually the following morning.
4. **If the record never explains it**: once the reader's status says it has
   read that day (`covered_to` on or after it) and the difference remains, or
   once more than **two sessions** have closed since it, whatever the reader
   says, the account goes **Degraded** on cash as for any unexplained
   difference (buys stop; you get the reconciliation alert). A difference
   never waits longer than that, so a reader set aside for a week cannot hide
   one.

A deposit the reader has already recorded when the reconciliation runs
(made a day or more before) is simply part of the expected cash: the result
is `explained`, and nothing is sent.

What still goes Degraded at once, as before: a holding that differs; a cash
difference when no Flex reader status has been recorded (the reader not set
up for the account); one on a day the reader has already read, provided its
latest reading was a good one (after a failed reading the engine counts no
day as read, so the difference is pending, for at most two sessions); and a
recorded withdrawal larger than the cash before it, which the result names
(the cash is counted in time order, so a deposit and a withdrawal on the same
day are never mistaken for an overdraft, and a withdrawal IBKR dates by day
alone counts after that day's sales, so one the day's sales paid for is not
either, while a deposit IBKR dates by day alone counts from the start of its
day). Only a transfer in the account's own
currency explains a difference.

**Do not approve a fresh run while a cash read is pending.** A fresh run
starts with nothing pending, so the difference would never be decided:
`operator approve` refuses, naming the pending difference, and the engine
refuses such an approval too. Wait for it to be settled, or, if you must
restart now, check the account in IBKR after the transfer and state that book
in the approval (`-positions`, `-cash`, `-currency`, as for a first run); the
book you state replaces the pending difference.


The adapter reads the account's balances, not the reasons they move. A deposit
or withdrawal you make changes IBKR's cash without any fill, so on its own it
shows only as cash drift (above, and the daily summary's `cash drift` and
`unexplained cash`). To record it, a small program, the **Flex reader**, asks
IBKR once a day for the account's cash transactions and writes down each
deposit and withdrawal.

**What is read.** IBKR's Flex Web Service gives a saved report, a *Flex
query*, to a program holding a *Flex token*. The reader asks for yours, reads
its **Cash Transactions** section, and sorts each row by IBKR's type:
deposits and withdrawals, dividends, broker interest paid and received,
commission adjustments, and other fees, each with IBKR's own transaction ID,
its date, amount and currency. The deposits and withdrawals go to the cash
ledger; the commissions, fees and broker interest go to a second ledger, the
costs ledger (below). Which times are a session's close comes from
the NYSE calendar the adapter and the data job share
(`adapter/marketdata/nyse_calendar.py`), which holds 2022 to 2030; past its
last year the reader refuses rather than guess (below, "What can go wrong").

**What is written.** Each deposit or withdrawal not already recorded becomes
one cash movement (`account.cash-movement`, version 2) in the account's
**ledger**, `/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl`
(`boost`, `trad-ira` or `roth-ira`): the amount (positive in, negative out),
the date, the currency, IBKR's transaction ID, and the account's equity
before it. A posting whose type the reader does not know is counted in the
status file (`unknown_types`) and named in its log, never dropped without a
word. Dividends and withholding tax are written only with the dividends
switch on (below, "The dividends file"); with it off, as on the server
today, they are read but not written.

For each deposit or withdrawal, the reader keeps two figures exact
("Amounts are kept exact", below). One is the amount IBKR reports. The
other is the account's equity just before the transfer, as calculated from
snapshots and transfers. Before working out equity, the reader checks the
amount of every new transfer due to be recorded. It adds and subtracts the
transfers exactly, including those already in the ledger. The engine must
be able to read both figures exactly. Equity must be finite and above zero
both before and after the transfer.

If a figure fails these checks, the reader sets the cash reading aside, names the
transfer ID and the figure, and leaves the cash ledger and its coverage
unchanged. It still reads the costs. Each morning that the statement
includes the same problem, the refusal repeats and holds back every other
transfer in that reading. The cash those transfers moved stays unexplained.

**Account Capabilities (built, pending installation).** To see what IBKR
reports, add **Account Information** with **Account Capabilities** to each
account's **Activity Flex Query** (step 1 below). Look beside the cash
ledger in `cash-movements.jsonl.account-capabilities.json`. The reader
records the observation under the ledger lock only after accepting the
cash statement and finishing the costs, any enabled dividends, the final
cash status and the executions proof.

Any previous observation stays in place if the reader sets the cash
reading aside or stops before replacing the file. This includes a busy
token, a failed Activity query, a refused cash statement or log chain,
a coverage gap, an ambiguous transfer, unreadable transfer decisions, or
an error reading or writing the cash ledger or its coverage. The same
holds if the reader cannot write the final cash status, crashes during
the proof step or while releasing the token, or cannot prepare or replace
the observation. The reader removes any stale `.tmp` entry and refuses
to write through a link that appears in its place.

Match `checked_at` to `checked_at` in `cash-movements.jsonl.status.json`
to identify the same reading. Check that the cash status says `read` to
confirm acceptance. The costs, dividends or executions proof can still
fail independently. If the reader cannot confirm the observation, it logs
`flex: account capabilities: could not be recorded` when possible. If the
directory sync fails after replacement, the new file is visible but may
not survive a crash. The reading's usual closing message stays last.

Only when `state` is `present` does the file include `capability`, one of
`Cash`, `Margin` or `Portfolio Margin`. The unit logs one line such as
`flex: account capabilities: present (Margin)`. Otherwise it logs the state
alone. Look for `absent` if the section is missing, `missing` if the field
is missing, `repeated` for multiple sections anywhere in the selected
statement or a section with child elements, and `other-account` if the
section names another account. For any other value the reader records
`unrecognised` and discards the value. Neither the observation file nor
its log line includes free text or an account number.

This is for observation only. It changes neither the reading's result nor
trading or sizing. The check that would refuse an order before sending it
when IBKR's report disagrees with the configured `account_type` is not built.
First confirm that both accounts show `present` after installation.

**The dividends file (built 2026-12-12, switched off).** Run with
`--dividends`, the reader also writes each dividend, payment in lieu of a
dividend and withholding-tax row to a file of its own,
`/var/lib/trend-investing/flex/<instance>/dividends.jsonl`, beside the costs
ledger, never in it (ADR 0019, amended 2026-12-12). Each row is one record
of the reader's own (`ibkr-flex.dividend`, version 1; not yet an engine
event, the engine upgrade that reads the file turns the records into ADR
0024's dividends): the symbol IBKR names, the amount as IBKR states it (a
withholding is negative), the date, the currency, IBKR's transaction ID, and
`posting`, which says whether the row is the dividend or the tax withheld
from it. A dividend and its withholding are two records, and the records of
a day add up exactly to the cash the dividends moved. A dividend on a stock
the account does not hold is recorded all the same, and the unit's log
names its symbol (every record written is named there, with its symbol).
Some rules are the costs ledger's: a row already recorded is never written
again, so reading the same statement twice adds nothing; a row IBKR later
states differently is recorded again as a numbered restatement
(`ibkr-flex:<ID>:restated:1`, then `:restated:2`), never changed, and the
latest value counts; a restatement to zero is a reversal, so the dividend
then counts as nothing, and a reversal IBKR posts as a row of its own is one
more record that nets the first to zero. A row dated before the New York day
you approved the first run is not written. An amount is kept exact as a cost's
is ("Amounts are kept exact", below): a row whose amount the file cannot hold
exactly sets the dividends aside. No dividend or withholding is recorded.

The dividends file keeps **its own period**, as the costs ledger does
(`dividends.jsonl.coverage.json`), so it never has a hole. Its first reading
must reach back to the day you approved the first run, even when the switch
is turned on months later: the saved query covers only the last 30 days, so
that first reading is refused as a **coverage gap** (status
`coverage-gap`), nothing written, until you read once with a custom period
from the approval day (the same steps as for the ledgers, in the table
under "What to do when it goes wrong"). The same refusal follows if the
dividends were set aside for longer than the statement's window.

**A dividend row with no symbol** is refused: a dividend always names its
stock, so its missing symbol means the saved query does not export the
**Symbol** field. A new one is refused whatever its amount, zero included,
and whatever its day: the symbol is checked before the reader skips a row of
amount 0 or one dated before the approval day (built 2027-01-01; an earlier
dividend is still never written). The dividends are set aside (status
`set-aside`, the unit fails), and a withholding with no symbol beside it is
not listed under `unattributed`. No dividend is written and coverage is held
back. After you add
the field, the statement must still reach the uncovered day (see
"Coverage after a refusal").

**A new withholding row with no symbol** (IBKR's tax withheld on broker
interest, for example, names no stock) cannot be credited to any stock.
The reader skips a new withholding dated before the approval day. From
that day on, an ID containing `:restated:` sets the dividends aside and
holds coverage back, even if the amount is zero. An amount the reader
cannot record exactly also sets the dividends aside. With an ordinary ID
and an exact amount, **including zero**, the reader leaves the row unwritten
and continues with the others. The dividends status lists the ID under
`unattributed` and the unit's log names it on every successful dividends
reading while it is in the statement. Look it up in IBKR's statement by
that ID. Any cash difference stays unexplained. The ID leaves the list
once it leaves the statement's 30 days. If IBKR removes the symbol from
a withholding already recorded, the reader refuses the correction and
holds coverage back.

The dividends are their own step, after the costs and before the cash
status, with their own status file (`dividends.jsonl.status.json`: "read"
with `dividends_written`, the `symbols` written, the `period` and
`covered_to`, and any `unattributed`; or "set-aside" or "coverage-gap" with
the reason). A damaged dividends file sets aside the dividends alone.
The unit fails so you see it, but the transfers and costs can still be
recorded. If the whole statement is refused, none of its rows are recorded.

**Why it is switched off.** The engine installed on the server does not
read the dividends file, so until an engine that does is installed (by hand,
with its own fresh run), recording them changes nothing it decides: a
dividend is still a cash difference it cannot explain (the table under
"What to do when it goes wrong"). The switch stays off on the server until
then, and with it off the reader writes exactly what it wrote before,
byte for byte, in every file the engine reads. Turning it on is checking
that the saved query's Cash Transactions section exports **Symbol** ("What
you set up once", step 1), then adding `--dividends` to the `ti-flex@`
unit's command, after that engine is in.

**The engine's side (built, not connected).** The engine reads neither
`dividends.jsonl` nor its status. The file decoder checks each row and
refuses the whole file for a damaged or incomplete line, a duplicate ID
or a restatement out of order. Both the file and journal decoders refuse
an empty transaction ID or one with leading or trailing whitespace.
The mapping to `account.dividend` version 1 keeps each signed row separate,
including withholding, corrections and zero reversals. No running component
delivers those inputs.

Boost and Momentum still refuse **every** `account.dividend`. A malformed
input gets the reason it failed validation. A valid one is also refused
and never reaches reconciliation. Its cash remains unexplained, including
when a pending difference is reconsidered. Leave `--dividends` off.

Both decoders reject amounts that lose precision when read. They also
refuse an amount written with more than 64 bytes or with an exponent
below −400 or above 400. The Python writer refuses an amount it cannot
write exactly, so it no longer loses digits; a record written before that
check may have. Before enabling delivery, check precision against the
first real dividend row at installation. Neither strategy changes
rules version here. The upgrade that first accepts postings will change
both. Follow [the full Boost installation checks](restart.md#what-the-approval-says)
for that upgrade (ADR 0019, amended 2026-12-31).

**The costs ledger.** Each commission, fee and broker-interest posting not
already recorded becomes one cost (`account.cost`, version 1) in
`/var/lib/trend-investing/flex/<instance>/costs.jsonl`, in the same folder as
the cash ledger, under the same lock: its kind (`commission`, `fee`,
`interest-paid` or `interest-received`), the amount as IBKR states it
(negative is money out of the account), the date, the currency and IBKR's
transaction ID. It follows the cash ledger's rules: a posting whose
transaction ID is already in it is never written again, a posting IBKR later
states with another amount, kind, date or currency is recorded again as a
restatement (below), never changed, and a ledger
line that is not as the reader writes it (or not UTF-8 text), or a file that
does not end with a whole line, is never appended to.

The engine, the reporter and the dashboard read each costs line by one rule,
and refuse the whole ledger when one line breaks it. The amount must be
stated: a line with no amount, or an empty one (`null`), is damaged, and is
never read as 0, which on a restatement means the cost was reversed. Every
field must be under the reader's own spelling and stated only once, so a line
holding `amount` twice, or `Amount` in place of or beside `amount`, is refused
rather than one of the two being picked. The note belongs to a restatement
alone: a cost's first record that states one, even an empty one, is refused.
The reader writes no such line; only a damaged or hand-edited file could hold
one.

**A field stated twice, in any of the three files (built 2026-12-16).** The
Flex reader checks the cash ledger, the costs ledger and the dividends file
the same way before it adds to them: a line that states a field twice, even
with the same value, or under another spelling, is not as the reader writes
it. The reader then adds nothing to that file and its status says
"set-aside", naming the line. Each file is checked separately. A damaged
cash ledger stops the transfers but the reader still reads the statement's
costs and, when enabled, dividends. The adapter's cash
check after the close reads the cash and costs ledgers by the same rule, so
it fails rather than count one of the two values. The engine, the reporter and
the dashboard read the cash ledger by the same rule too, and refuse the whole
ledger, naming the line: the engine delivers none of its transfers, and the
daily summary and the dashboard say the deposits and withdrawals are not
readable and that the comparison assumes none. They also refuse, in the cash
and costs ledgers, a time in any form but the reader's own
(`2026-06-02T04:00:00Z`: no offset, no part second) and a currency that is not
three capital letters; and, in the cash ledger, a note or an equity before
basis stated with no value. The engine, reporter and dashboard also refuse
the whole cash ledger if a line's `amount` or `equity_before` differs in value
from its shortest round-trip decimal (for example, `1.0049999999999999`
would become `1.005`), and the whole costs ledger if a line's `amount` does
(for example, `1e-400` would become `0`, which on a restatement would cancel
the cost). A number written with more than 64 bytes or with an exponent
below −400 or above 400 is refused the same way. The reader never writes a
number longer than 24 bytes.

**Numbers already in the Flex files.** The adapter and the engine's file
decoders apply the same check to each transfer's `amount` and `equity_before`,
each cost's `amount` and each dividend's `cash_amount`, including restatements.
A number must fit in 64 bytes, be written with an exponent from −400
to 400, read as a finite float and equal that float's shortest decimal in
value (ADR 0019). The exponent bound holds for a zero too: both readers refuse
`0e-401`. For example, `100` and `1e2`
both pass, as does `1.0050`. Both readers refuse `1.0049999999999999` and
`12345678901234567890` because reading them loses digits. They also refuse
`1e-400`, which would turn a restatement into a reversal to zero.

The Flex reader adds nothing to the affected file. A refused cash or costs
ledger fails the adapter's cash check after the close. On a fresh run the
reading is unverified, even if rounding a posting would explain the entire
difference. For transfers the reader also checks that equity stays finite
and above zero. A refusal names the line and, when readable, the transfer ID.

**A ledger that is not UTF-8 text (built 2026-12-16).** The Flex reader
refuses a cash ledger, a costs ledger or a dividends file holding a byte that
is not UTF-8 text, naming the file, and adds nothing to it; the adapter's cash
check after the close then fails for either of the two ledgers. The engine,
the reporter and the dashboard refuse the same ledger, naming the line, rather
than read the byte as another character. All of them also refuse a line that
escapes half a character (a JSON surrogate such as `\ud800` without its other
half), naming the line: the engine would read it as another character, and so
as another transaction ID than the Flex reader does. Accented and other valid
text is read as written.

The file of your recorded decisions on ambiguous transfers
(`cash-movements.jsonl.resolutions.json`) is refused too when it holds a byte
that is not UTF-8 text: the reading is set aside, or `--resolve` says
"refused", naming the file, and nothing is written. Only the Flex reader reads
that file, and it does not check it for half an escaped character: an ID
holding one matches no transfer, so that decision is not applied.

**A transaction ID holding `:restated:` (built 2026-12-16).** The reader adds
that mark to a record's ID when IBKR restates a cost or a dividend (below), so
a transaction ID that already held it would read as another transaction's
restatement, and the engine would refuse the whole costs ledger. The reader
therefore refuses to write one. For a cost or a dividend, that step alone is
set aside; for a deposit or withdrawal, no transfer of that reading is
written, and the costs are still read. For a dividend, the mark is reserved
only when it falls entirely inside the transaction ID. For example,
`restated:7` is a valid dividend transaction ID, and the first correction of
`T:restated` has the record ID `ibkr-flex:T:restated:restated:1`.

For a cost the rule is wider (built 2027-01-01). The engine splits a cost's
record ID at the mark, so it refuses some records of a cost whose transaction
ID merely contains `restated`: the first record of `restated:7`, and the first
correction of `restated` or `T:restated`. The reader therefore refuses any new
cost it would write (one dated from the approval day on), or correction of a
recorded one, whose transaction ID contains `restated` anywhere (`unrestated`
too), whatever its amount and before writing it. A new cost dated before the
approval day is never written, so it is not refused: the unit's log lists it
as dated before the approval day, as it does any such cost. The costs alone are set aside, with coverage held back (see "Coverage
after a refusal"); transfers and dividends are still read. This prevents new
lines only: a costs line already written is read as before, so an unchanged
recorded cost with such an ID sets nothing aside. For a line an earlier build
already wrote that the engine cannot read, and for any record of a cost with
an empty transaction ID, the engine still refuses the whole costs ledger, as
it did before.

The Flex reader, adapter, engine, reporter and dashboard all refuse a cash
ledger line whose transaction ID contains the mark. Its record could share
an ID with a cost's restatement, and the engine records each ID once.
IBKR's transaction IDs are plain
numbers as far as has been seen, so this is not expected.

The costs are read **in their own step, after the cash ledger is written**,
so nothing in the costs can stop a deposit or withdrawal being recorded: a
cost IBKR restates to an amount too large to record, a damaged costs ledger, or a costs status file that
cannot be written, sets aside the costs alone. The cash ledger and its period
are written as usual, then the costs, and only then the cash status file
(`state` "read"): the engine reads that status before both ledgers, so a
status saying a day is read is never delivered without that day's costs
(built 2026-12-04). The costs keep their own status file beside the costs ledger
(`costs.jsonl.status.json`), "running" from the moment the costs step
starts, then "read" with the costs written and how
far they are recorded (`covered_to`), or "set-aside" (or "coverage-gap")
with the reason. The unit still fails, so you see it, and the reporter's
costs line says "costs incomplete" until a good reading clears it. The costs
also keep their own period (`costs.jsonl.coverage.json`), checked as the
cash ledger's is: the first costs reading (an installation whose cash ledger
was read before the costs were, or a lost costs period file) must start on
or before the New York day you approved the first run, or the costs alone
are set aside as a coverage gap until a statement reaching back to that day
is read. A reading that gets no statement at all (a rejected token or a
service error) sets aside both. A reading stopped
before its costs step leaves the previous costs status as it was, so the
costs fall behind and the reporter says so ("behind as of <day>").

**A cost IBKR restates.** When IBKR states a cost already in the costs
ledger with another amount, kind, date or currency, the reader never
changes the line it wrote: it adds a restatement line for the same
transaction (`ibkr-flex:<ID>:restated:1`, then `:restated:2`, and so on)
holding what IBKR now states, with a note naming the old and the new value
("restated: was fee -10.0 USD on …, now fee -11.0 USD on …"). The restatement is
written with the reading's other costs and the reading goes on, so the period
still advances; the costs status says how many were restated ("restated") and
the unit's log names each, once. A cost IBKR restates to zero is a reversal: it
is written as a restatement line with an amount of 0 (a zero amount is accepted
on a restatement line only, never on a new cost) and from then on counts at
zero, so the earlier amount no longer counts. For a fee or interest paid, or an
unmatched commission, the total falls by that amount; for interest received, the
net cost rises by it; a commission already counted on a fill still counts once,
from the fill. A cost IBKR restates to an amount too large
to record is not written: the costs are set aside with the transaction named.

**Amounts are kept exact (built 2026-12-31).** The ledger writes each cost's
amount as a number, and the engine reads that number back as its shortest
decimal. The reader writes a cost, new or restated, only when that number is
exactly IBKR's figure. An amount it cannot hold exactly is never rounded into
another figure. Instead the costs are set aside with the transaction and IBKR's
own digits named. No cost is recorded. That covers a figure so small it would
be written as 0 (`1e-400`), one with more places than the number carries
(`1.0049999999999999`, which would be written the same as `1.005`), and one
too large to record. The reader compares IBKR's figure with the one already
recorded exactly, so `1.0050` is unchanged from a recorded `1.005`, and
`1.0049999999999999` never is. Every amount that already fit is written byte
for byte as before. The dividends file follows the same rule, and setting it
aside leaves the dividends aside alone.

An inexact amount stays refused: each reading that holds the row sets the
costs (or dividends) aside again, and the reason names IBKR's figure and, for a
restatement, the recorded line ("recorded: ..."). The same happens to a line
recorded before this rule was built from a figure that did not fit (it was
written rounded, so IBKR's figure now reads as a restatement). While a row is
refused, the reading records no new cost (or dividend) of that statement at all.

A missing, malformed or nonfinite amount refuses the whole statement,
including transfers. Amounts use ASCII decimal digits with an optional
sign, decimal point and exponent. Spaces and underscores are refused,
even in a zero that would reverse a recorded cost.

**What a whole-statement refusal can leave unread.** A refusal of the whole
statement writes no transfer and leaves the cash coverage as it was. The
costs and dividends hold their own coverage back, so a later statement that
starts too late is a costs (or dividends) gap and fails the unit, but the
cash ledger has nothing to hold: a later statement that no longer reaches
the refused window can read the cash without it. So a late deposit or
withdrawal dated in that window, or a change IBKR made there to a transfer
already recorded, can go unread while the costs gap fails the unit
meanwhile. Two checks back this up, and neither proves every transaction
was read. The engine compares the account's **total** cash on an account
whose snapshot states cash (the IRAs; the joint account only once snapshot
version 4 is switched on, "The joint account's cash"): an unexplained
difference goes pending and then Degraded, or Degraded at once on a day
the reader has already read after a good reading. And the adapter's own cash-drift check,
which runs whatever the snapshot version, keeps a reading from standing for
the close when its cash since the previous close differs by more than 1% of
net liquidation ("A deposit or withdrawal you make"). Both compare
totals: a transfer with a moved date, or two differences that offset, can
hide one. On the joint account today the
backstop is your own check of IBKR's statement. **After any whole-statement
refusal**, check IBKR's activity statement for deposits, withdrawals and
changed transfers in the refused window, and tell the developer.

**Coverage after a refusal (built 2027-01-01).** A late posting or
correction may fall on a day already covered. A refusal that discards a
batch holds back the affected ledger's coverage. This includes a failed
write of the costs or dividends "running" status (the step is set aside
with the batch discarded), a coverage
gap and a refusal of a pending posting for a transaction ID containing
`:restated:` (for a cost, `restated` anywhere) or a missing required
symbol. From the approval day on, the reader checks new costs, dividends
and withholding for these reserved IDs before skipping a zero amount or
listing a withholding as unattributed. A new dividend with no symbol is
refused even at zero and even before the approval day. Each affected
ledger moves `covered_to` back, if necessary, to the day before its earliest discarded
posting by New York date, even a new dividend dated before the approval
day (so the next statement must reach back to that day). That includes
valid new or changed rows lost from the same reading. For a refused
correction, the newly reported date determines the posting day and the
last accepted amount keeps counting.

A statement starting too late then stops with a **coverage gap**. Widen
the period to reach the day named in the status. The reader will refuse
the row again if it is still invalid. Once corrected, it can be recorded
and coverage can advance. No command clears a refused row.

Once the reader can collect statement rows, the costs and dividends steps
each read their **coverage file first**, even for an empty Cash Transactions
section. If the reader cannot collect rows at all (for example, the section
is missing), it leaves both coverage files alone.

- If the coverage file is unreadable or malformed, the reader removes it
  and sets that step aside without reading the ledger. A repeated field
  or a date with no representable following day makes the file invalid.
- If the costs or dividends ledger cannot be read, the reader sets that
  step aside and leaves the ledger untouched. It cannot tell which rows
  correct recorded postings, so it makes no adjustment from those rows.
  If the coverage file was absent, it stays absent. Otherwise the reader
  compares the day after the validated `covered_to` with the New York day
  of the first run's approval. If that next day is **earlier** than the
  approval day, the reader leaves the file untouched. If it is the same
  day or later, the reader removes the file.

When the status says **coverage kept**, start the next statement on or
before the day it names. This preserves the earlier hold assuming the
reader's own coverage file is intact. Validation checks only the file's
format and dates. It cannot establish who wrote it or how recent it is.
If IBKR moved a correction to a day on or before the kept `covered_to`,
the next statement can still miss it. The last accepted amount keeps
counting. Check the correction against IBKR's activity statement.

With a readable ledger, the reader also removes coverage if the posting
day is unknown, has no preceding date the reader can store or the earlier
coverage cannot be saved.

When the status says **coverage removed**, do not put the file back.
The next reading for that ledger must reach back to the first run's
approval day. Removal loses any earlier hold, even if the error reading
the coverage file was temporary. A statement starting on the approval day
can then pass without a correction dated before approval. Check it against
IBKR's activity statement.

If the status says **could not durably remove stale coverage**, stop and
tell the developer before relying on another reading.

Report any refusal to the developer. Leave the ledger unchanged and
treat unexplained cash as in the row "A dividend, interest charge, fee
or fill the journal has not recorded" ("What can go wrong").

The reporter and the dashboard count each cost once, at its
latest value. The costs text counts every restatement line, so a cost restated
a second time raises the count ("N restatement(s) by IBKR (latest <day>)",
where the day is the New York posting date (IBKR's as-of date) of the restatement
line last in the file, not the day IBKR restated it, so it can be older than the
reading and can move back when an older cost is restated), says how many
reversed a cost to zero, and says how many the last reading recorded ("N
restated in the last reading", from the costs status).

A cost IBKR dates before the New York day you
approved the first run is not written, as it belongs to the account before the
book you stated; a posting of nothing is not written. Nothing in the costs
ledger can place an order. The reporter and the dashboard total it (alerts and
dashboard chapter, "Costs: commissions, fees and interest"), and since
2026-12-04 the engine reads it too (ADR 0019, amended 2026-12-04): before each
of the adapter's inputs it journals every cost line it has not yet journalled,
after the cash ledger's records and before the reader's status, each
restatement as its own input (`account.cost`, version 1), and a
reconciliation counts each cost in the expected cash as it counts a
deposit, at its latest value. So IBKR's monthly interest credit, found as a
pending cash read the morning it posts, is settled `explained` by the
reader's record of it (target-weight rules 1.33.0). A costs ledger the engine
cannot read is refused whole and said once in the engine's log. A line that
states no amount (missing, or `null`) is one it cannot read; only a stated 0
on a restatement is a reversal. While the ledger is refused, no further cost
is delivered from it, so a difference an undelivered cost would have explained
stays a difference; a cost the run had already journalled still counts. The adapter's cash check after the close subtracts the same
costs, with the transfers, before it applies its 1% bound, so the
`cash drift` and `unexplained cash` it records agree with the engine, with
one exception after a fresh run, described below.
For that check a commission posting is a fill's own, and so not a cost,
when its transaction ID is the execution ID, or a correction of the
execution, of a fill the chain's logs hold: any fill this run logged, any
still waiting in the adapter's queue (except a queued fill that is only the
queued copy of an input a log already holds: an earlier run's log, or this
run's when the fill was logged after the check read it. An earlier run's is
matched as the logged fill is, so not when it is stamped before both books;
ADR 0019, note of 2026-12-26, "A fill before both bases". This run's is
matched in that reading only if it is among the fills counted since one of
the books, as the earlier-run fills below are; otherwise it is matched at the
next reading, which reads it from this run's log, and until then its
commission shows as a difference, which fails closed), and any fill an earlier run of the
chain logged that is stamped at or after either book the check starts from (the previous close,
and the book the cash was last explained at) and was logged after that book. It is one list for both
comparisons, so a fill stamped between those two books, whose commission is
already in one book's cash and in the fills counted since the other, is not
charged a second time in either when IBKR posts its commission a day late
(since 2026-12-26; ADR 0019, amended 2026-12-04, and its note of
2026-12-26). Before this, such a late posting showed as a difference of the
commission in both figures. A commission posting that names no fill in that
list is still counted as a cost.

Two cases are not covered yet, and both fail closed: they show a difference
of the commission in the figures; where the cash must be explained to the
cent (an account whose book states cash) that is an unexplained cash
difference, which makes the account Degraded on cash until a person
explains it. (So does an earlier run's fill logged before both books but
stamped at or after one, for example one logged between the close and the
post-close reading.)

- **An earlier run's fill stamped before both books.** It is in neither
  window's fills, so it is not in the list, and a late posting of its
  commission still counts as a cost: the check records a cash drift and
  unexplained cash of the commission (beyond the 1% bound, or where the cash
  must be explained to the cent, the reading is withheld). Explain it as any
  cash difference: find the posting in the Flex costs ledger and the fill it
  names.
- **The engine after a fresh run.** A fresh run does not replay the earlier
  run's log, so the engine matches a commission posting only against the
  fills its own run has journalled. A late posting for a fill an earlier run
  logged, dated after the book the engine compares with, is a cost to the
  engine's reconciliation: on an account whose book
  states cash it shows as a cash difference of the commission (pending a
  reading, then unexplained and Degraded on cash once the Flex reader covers
  the day), while the adapter's figures above show none. The same check
  applies: if the posting's transaction ID is the earlier run's fill's
  execution ID, or a correction of it, the difference is that fill's own
  commission counted twice.

**Interest and fees dated by day alone count after a book read that day.**
IBKR dates interest and most fees by day only, with no time, so the reader
records them at midnight at the start of that day. As far as the evidence so far
shows, IBKR posts them with its end-of-day processing that evening (not yet
checked against a live statement). A book taken at the close holds
the rest of its day, so that day's interest is already in it and is not
counted again (unchanged). But a book stamped at the time it was read during
the day, a post-close reading held back because its drift was over 1%, or
the starting book you state when you approve a run, was read before the
posting, so the day's interest or fee is counted after that book (since
2026-12-04, target-weight rules 1.34.0; ADR 0019, amended 2026-12-04, "A
cost dated by day alone"). Before this, such a cost was taken as already in
the book, and the next reading showed it as a difference on cash the book
did hold: Degraded against a held-back reading, and cash drift (or, beyond
1%, a halt) against a starting book you stated. The
engine and the adapter's cash check place it the same way. If you approve a
run late in the evening, after IBKR has already posted that day's interest,
and state the cash including it, the adapter's check after the close will
show that interest as a difference against your stated book: within its 1%
bound it is recorded as cash drift and the close's reading is taken as the
book; beyond it the reading is held back and the engine, holding no book,
halts. It is never hidden. Approving during the day avoids it.

**The reader writes every commission, and the reporter and the reconciliation count each once.**
A trade's own commission comes from its fill: IBKR reports it with each
execution, and the engine's log keeps it on the fill. Cash Transactions
normally carries no per-trade commissions; the only commission type the
reader takes from it is "Commission Adjustments", IBKR's later corrections
of a commission, and those carry IBKR's numeric transaction ID, not an
execution ID. The reader cannot see the engine's log, so it writes every
commission posting it finds. The reporter and the dashboard leave out a
commission posting whose transaction ID is a logged fill's execution ID, or
a correction of that execution (the same ID but its last dot-separated
part), and count the fill's (the engine's reconciliation and the adapter's
cash check leave it out of the expected cash the same way); and a corrected execution logged twice (the
same ID but its last part) is counted once, at its latest commission: the
one with the higher last part, whatever order the log holds them in, so the
original execution delivered again after its correction never replaces the
corrected commission. **This
matching is an assumption until the first live statement is checked**
against the owner's activity statement: it guards against IBKR listing a
trade's commission in Cash Transactions under its execution ID
(`0001f4e8.65a1b2c3.01.01`), which IBKR's documentation does not show. If
the first live statement shows per-trade commissions there under a numeric
ID, they would be counted twice, and the matching has to change before the
totals are relied on. **A further assumption:** a "Commission Adjustment"
under a numeric transaction ID that corrects a logged execution's commission
cannot be matched to that execution (nothing in it names it), so it is
counted as an adjustment, on top of the fill's commission; if IBKR also
redelivers the corrected execution with its new commission, that correction
would be counted twice. The first live statement settles this too. Interest
and fees have no fill, so they are always the ledger's.

**The equity before a transfer** comes from the engine's close snapshots
(the reading after each close), found back through the chain of runs:

- normally, the last close snapshot before the transfer, plus any transfers
  between that snapshot and this one;
- for a transfer IBKR times **after the close** (4 p.m. New York, 1 p.m. on
  an early-close day such as the day after Thanksgiving: the session's
  official close, from the same NYSE calendar the adapter stamps its close
  snapshot by), that day's close snapshot, less the transfer (and any later
  that evening): the snapshot is read after the data step (the next
  morning, from 6:05 a.m.), so it already holds the transfer. The record says so:
  `"equity_before_basis": "same-day-snapshot-less-amount"`;
- for a transfer **after you approved the first run but before its first
  close snapshot**, the first snapshot after it, less the transfer (and any
  others up to that snapshot). The market's move between the transfer and
  that close is in the figure, so it is an approximation, and the record
  says so: `"equity_before_basis": "next-snapshot-less-amount"`. Until that
  first snapshot exists the reading is set aside (below), and the first
  reading after it writes the transfer.

If a snapshot states net liquidation as a whole number, it must fit the
engine's number exactly before the reader uses it, even if subtracting a
transfer would leave a figure that fits. The reader keeps all the digits
of the snapshot when working out equity, including any fraction of a cent.

Both approximations take the close snapshot as read after the transfer, as
the next morning's reading is; a transfer IBKR times later on the close's own
day is counted as held by it. What the records are for, the running record of money in and out,
needs only each transfer's amount and date, which are exact.

- **Each transfer once.** The ledger is the record of what has been read: a
  transfer whose transaction ID is already in it is never written again,
  however many days IBKR's report repeats it. If IBKR ever states a recorded
  transfer with another amount, date or currency, nothing is changed and the
  reader stops (below).
- **Only this account.** A report for another account, or with a row for
  another account, is refused whole.
- **The first book is the one you stated** when you approved the first run
  (the starting book, `operator approve ... -positions ... -cash ...`), and
  the approval's time is its cutoff. A transfer dated **before** that time is
  already in that book, so it is not written: the reader's log names it and
  the status file counts it (`in_first_book`). A transfer at or after that
  time is always written, never skipped. A transfer IBKR dates by **day
  alone on the approval's own day** (IBKR usually dates deposits and
  withdrawals so) depends on when you approved:
  - **before that day's close** (4 p.m. New York, 1 p.m. on an early close):
    it is taken as after the approval and written. You read the book in IBKR
    before the day's business, so the book cannot hold it. Its equity before
    is the first close snapshot after it less the transfers up to it
    (`next-snapshot-less-amount`), and the status file counts it
    (`date_only_on_approval_day`). If such a transfer was in fact made before
    you read the book, it is in both the book and the ledger: tell the
    developer.
  - **after that day's close** (an evening approval, as after a restart or a
    recovery, or on a weekend or holiday): the day's business may be in the
    book you read or not, so the reader cannot tell. That reading writes
    nothing and stops as an **ambiguous transfer**, naming the transfer and
    its amount (below, "What can go wrong"), until you record which side it
    is on. Every later reading honours what you recorded. To avoid this,
    move no money on the day you approve a first run.
- **Times.** The reader dates a posting by its Date/Time field alone
  (`dateTime`). IBKR's documentation gives it in New York time; that is
  taken as so until the first live statement has been checked against your
  activity statement. A date with no time is read as the start of that New
  York day, so the equity before it is the previous close's (on the first
  run's approval day, see the first book, above).
- **A transfer IBKR adds a day late.** It is written with the right equity
  before it. If a transfer from the same stretch between snapshots was
  already written and its figure should have counted this one (a transfer
  later the same day before the close, or earlier the same evening after
  it), that earlier record is **not** changed: records are never rewritten.
  The new record says so in its `note` ("a later transfer in the same
  interval was written first ..." or "an earlier transfer ..."), the
  reader's log names it, and the status file counts it (`out_of_order`).
  The earlier record's `equity_before` stays off by this transfer's amount.
- **No day is skipped.** Each reading keeps the days its statement covered
  (`cash-movements.jsonl.coverage.json`, beside the ledger) up to the day
  **before** its last day: IBKR may post a transfer for that last day after
  the reading, so the next statement must start on or before it
  and read it again (a transfer read twice is still written once). A
  statement that starts later would leave days unread, and a transfer on them
  would be lost once it dropped out of the query's window, so that reading
  writes nothing and stops as a **coverage gap** (below). The **first
  reading** must reach back to the New York day you approved the first run,
  since every transfer from then on is to be written: a 30-day query does
  when you turn the reader on no later than 29 days after that approval day
  (the first 30-day statement then still starts on or before it). Otherwise the
  first reading is a coverage gap naming both days, and you run the reader
  once with a query whose period starts on the approval day (below). A
  coverage file that is lost is treated the same way, as a first reading:
  a copy put back unchanged lets the next reading go on from it, but the
  only copy is in Lightsail's daily snapshot of the whole server, as no
  backup of single files is built yet (see the note under "What can go
  wrong"). Without a copy, the fallback is the custom-range reading below, which only
  reaches as far back as IBKR lets a custom period go: 365 days, from IBKR's
  documentation and not yet verified against the live Client Portal. When the
  approval day is further back than that, no reading can reach it: tell the
  developer rather than making the file by hand.
- **The engine reads the ledger, and never writes it.** Before each of the
  adapter's inputs it journals every record and the reader's latest status it
  has not yet journalled in the run (`account.cash-movement` and
  `account.flex-status`), so a replay reads them from the journal. Each line
  is checked as the reader writes it; a ledger with one line that is not is
  not read at all (the engine's log says which line), so a cash difference it
  would have explained is a difference. The ledger is read only by its own
  account's engine: one in another account's folder stops the engine at its
  start. A record can explain cash; it cannot place an order. The costs
  ledger beside it is delivered the same way, after the transfers, and
  refused on its own (`the Flex costs ledger beside ... is refused`), never
  stopping a transfer. The adapter's cash-drift check subtracts the recorded
  transfers and costs before applying its 1% bound; one the reader missed
  still shows as drift.
- **The SPY comparison reads it too.** The daily summary and the dashboard
  read the ledger directly (their `-cash-ledger` flag) and mirror each deposit
  and withdrawal in the SPY shadow account, so a transfer is never counted as
  a gain or a loss of the strategy (alerts and dashboard chapter, "How the
  comparison with SPY works"). Until the reader has written the ledger, or
  recorded a reading in its status file, they say the comparison assumes no
  transfer. They also read the status file's `covered_to` and say
  "transfers recorded through <day>", adding that deposits or
  withdrawals from the last two trading sessions may not be recorded yet when
  the summary's day is later (a transfer is in the summary two trading
  sessions after it posts: a Friday transfer in Tuesday's), and they take a
  ledger only from the account's own `flex/<instance>` folder.

**When.** `ti-flex@<instance>.timer` (one per account: `ti-flex@boost`,
`ti-flex@trad-ira`, `ti-flex@roth-ira`) runs it each weekday morning at
5:30, 6:30 and 7:30 New York time, each before one of the data job's
firings (6:05, 7:05, 8:05), because the morning delivery needs its
executions proof (below). IBKR refreshes an Activity statement once a day,
at close of business, so a morning reading holds the day before; IBKR may
still add a day's transfer to the report only after its own end-of-day
processing, so a transfer can appear a day late; the query covers the last
30 days (below), so the next reading writes it. A later firing the same
morning reads again and writes nothing twice.

**The IRA readers fire later than Boost's.** One reading runs at a time on
the server, whichever token it uses (an account with its own IBKR login has a
token of its own, but the readers still take turns, as IBKR's request rate
was measured for one token). Another waits at most 4 minutes, then sets
itself aside, so the IRA readers do not fire at Boost's 5:30, 6:30 and 7:30:
the Traditional IRA's fires at 5:45, 6:45 and 7:45, and the Roth IRA's, once
its timer is enabled, at 6:00, 7:00 and 8:00. You write nothing for this:
`sudo deploy/provision.sh services` installs each account's times as
`/etc/systemd/system/ti-flex@<instance>.timer.d/stagger.conf`, and
`systemctl list-timers ti-flex@trad-ira.timer` shows the next firing of an
enabled timer. A reader takes the equity before a transfer from its engine's
account snapshots, and reads versions 3, 4, 6 and 7. Every reader, once
it holds the token, waits a full 61 seconds before its first request to
IBKR, so its requests never share a minute with the reader's before it,
even one stopped straight after a request. That costs each reading a
minute.

**The executions proof.** The adapter delivers a session's file the next
morning (Massive's free plan serves a day's prices only then) and reads the
account at that moment. IBKR's own list of executions, which the adapter
asks for, reaches back only to midnight, so it cannot show a trade between
the close and midnight (an after-hours trade, or one in IBKR's overnight
session, which starts at 8 p.m.). The Flex reader closes that gap: every
reading also writes
`/var/lib/trend-investing/flex/<instance>/executions.json`, the
**executions proof**, with every execution IBKR's statement lists for the
account (its execution or trade ID and time), the statement's first and
last day, when it was asked for, and `covered_until`, the moment up to
which the statement lists every execution: the start of the statement's
last day, and no later than an hour before it was asked for (IBKR: a new
execution is typically in a Trade Confirmation report within 5 to 10
minutes). The morning reading stands for the close only when the proof
reaches the midnight that starts the reading's day and lists nothing at or
after the close ([paper trading](paper-trading.md), "A paper day"; ADR 0019,
amended 2026-10-27). IBKR's own list starts at midnight in IB Gateway's
time zone, which its unit sets to New York's (`TZ=America/New_York` in
`ti-gateway.service` and `ti-gateway@.service`; do not change it, and keep the Gateway login's time
zone New York's). The adapter checks it at every connect and reconnect,
whether or not anything has executed: it reads the connection time the
Gateway gives (for example `20261027 07:10:01 US/Eastern`, or `20261028
09:49:19 EST`). Its zone must be a New York name (`US/Eastern`,
`America/New_York`, `EST5EDT`) or an Eastern label (`EST`, `EDT`, `Eastern
Standard Time`, `Eastern Daylight Time`). All these names and labels are
read using `America/New_York` (ADR 0019, note of 2026-10-28). The adapter
requires that zone at startup; `sudo deploy/provision.sh base` installs
it through `tzdata`. The legacy `US/Eastern` zone and `tzdata-legacy`
package are not required. IBKR's label does not follow
daylight saving time (on 2026-10-28 a Gateway on New York time said `EST`
in summer time), so the label is not taken to say the season: instead the
time it states, read on New York's clock, must be within 5 minutes of the
adapter's own clock when it connected. A Gateway on a fixed `EST` all year
is an hour off in summer, and one in another zone is hours off; either
withholds the morning reading, and the message says how far off it was and
which way (for example `60 minutes 3 seconds behind`). In the hour repeated
when the clocks go back, the reading that matches the adapter's clock is
taken. Only a **natural handshake** refreshes this check: at startup or
when the link itself reconnects. The adapter never disconnects a healthy
link to check its clock. Re-reading ibapi's cached connection time cannot
renew it, and `reqCurrentTime` measures IBKR's server time, not Gateway's
local clock.

The check is valid for `gateway_clock_check_interval` seconds, **43200
seconds (12 hours) by default**, configurable from **3600 to 172800 seconds
(1 to 48 hours)**. IBC restarts the joint account's Gateway nightly at **23:45 New York** and
the Traditional IRA's at 23:55, so
the morning reading uses a check within the default interval. That reading
has no clock time of its own: the adapter takes it when the data job's file
for the session appears, ordinarily soon after the job's first run (**06:05**
for Boost, **06:15** for the IRA), and waits until **09:00** at the latest for
the Flex reader's executions proof.
A Gateway that missed that nightly restart is stale by the next morning.
When the interval expires, the link is **unchecked**: executions take the
later of Gateway time and receipt time, and the next post-close reading
withholds, saying `IB Gateway's clock check passed at <checked_at> but is
older than the interval (<N> hours); only a new handshake (the Gateway's
nightly restart or a reconnect) renews it`. If no check passed on this link,
it says `IB Gateway's clock check has not passed on this link; only a new
handshake (the Gateway's nightly restart or a reconnect) renews it`. Expiry
causes no reconnect, queue drain, or delay in journalling reports. New York's
clocks changing also invalidates the check until a fresh handshake passes.

There is also a **passive cross-check** on a first live execution for an
order this run actually sent in paper mode (or live mode once its sending
gate is enabled). The account, client ID, broker order ID and client order
ID must match that send. Requested execution replays, however identified,
unsolicited redeliveries of executions already seen, and reports for orders
this run did not send supply no evidence of current clock drift and are
never cross-checked. They remain subject to reconciliation (ADR 0019) and
the later-of stamping rule on an unchecked link. There is no historical-age
allowance, request-window bookkeeping or calendar-day calculation.

On a checked link, an absolute difference **greater than 5 minutes** between
a qualifying report's Gateway timestamp and callback receipt marks the link
unchecked immediately, before the report is stamped. Receipt is captured
when the callback enters the inbox, so time spent queued does not count as
clock drift. The fault journals both times and the next post-close reading
withholds, naming Gateway's clock. IBKR's `orderStatus` callback carries
**no Gateway timestamp** and therefore supplies no passive clock evidence;
its lifecycle time remains the adapter's receipt time. A fault stays
unchecked until a natural new handshake passes.
A late first delivery (the first report after Gateway restores its link to
IBKR's servers, or an IBKR correction carrying the original time) can fault
a correct clock; the adapter then withholds the reading rather than risk
accepting an unsafe one, and the fault clears at the next passing handshake.

In **dry-run**, no orders are sent and the passive check never fires; the
**12-hour validity interval** is the only ongoing clock rule there (or the
configured interval). Drift within tolerance is not rejected, even at a
handshake. A natural handshake measures and logs the current offset and
rejects it only if it exceeds tolerance. Between handshakes, only a
qualifying live report whose offset exceeds tolerance can expose drift;
without one, the validity interval still expires normally.

Each handshake logs `ibkr gateway clock recheck at=... checked_at=...
offset_seconds=... verdict=checked|unchecked reason=...`. Each post-close
reading and reconciliation checks staleness, logging only when the verdict,
reason or handshake time changes: `ibkr gateway clock staleness at=...
checked_at=... interval_seconds=... verdict=checked|unchecked reason=...`.
The passive check logs `ibkr gateway clock cross-check gateway_at=...
received_at=... verdict=checked|unchecked reason=...`,
including both times on a fault. These are observations in the adapter's
system journal, never engine inputs or orders. The post-install probe
prints the last clock observation, including a staleness or cross-check
verdict.

Every execution's time must be in one of the same zones; the passive
comparison uses only first live executions for orders this run sent, never
requested executions. While the link's check holds it
is read on New York's clock whatever its label; until then, the adapter
records it at the time it heard of it (or the Gateway's time, if later),
so a fill after the close is never recorded as one before it, even by a
Gateway whose clock is slow. A fill recorded that way may carry a time
later than it happened: by as long as the adapter took to hear of it, or,
when the Gateway's time is the later, by as much as the Gateway's clock is
fast (hours, for a Gateway on another zone's clock). On an evening reading
over such a link, an execution listed since the close is withheld with the
Gateway's clock named first as the cause. Because a Gateway up to 5 minutes
slow still passes the check, an execution or fill stamped within five
minutes before that session's close (from 3:55 p.m. on a normal day,
12:55 p.m. on a 1 p.m. early close) is taken as at the close, and the
reading is withheld; the reason names each one and says whether it is
after the close or within those five minutes. A fill in the journal in
that window keeps that session's reading withheld for good (the journal
is never rewritten), on the evening reading as well as the next morning's.
The check reads the earlier runs' logs back through the chain of approvals
as far as the newest run holding a reading that stood for a close under
this check (a broker snapshot stamped as of a close, recorded by this
version of the adapter), or approved with a starting book you stated:
that reading's own check, or your stated book, already covers every log
behind it. Until the first such reading after this version is installed,
it reads back to the account's first run. A log it needs and cannot read
withholds that session's reading too, and the session stays withheld once
the reading is sent; put the log back before the next session's reading.
If it cannot be put back, start a fresh run approved with the starting
book you read from IBKR's statement (`operator approve -log <latest
run>.log -positions ... -cash ... -currency USD`, [operator](operator.md)).
Approve it before that session's close: the journal check (this search of
the logs for a fill at or after the close) and the
previous-close comparison stop at that run only for closes at or after the
approval, so a run approved after the close leaves that session withheld
too. The logs the adapter reads at start for recent order history must
still be present ([paper trading](paper-trading.md), "cannot read the
engine's durable log"). A log the comparison with the previous close also
needs stops the adapter instead.
An
execution at a time New York skipped when the clocks went forward stops the
adapter (send the journal line to the developer). Any other zone, a
connection time New York skipped, or a time it cannot read, withholds the
morning reading, the page and the adapter's journal (`journalctl -u ti-adapter-boost`, or
`ti-adapter@trad-ira` for the Traditional IRA) quoting the
Gateway's text exactly as it gave it (send that to the developer if it is
New York time in a form not listed here); once the
Gateway is set right and the adapter reconnects, it is trusted again. IBKR's
Python library hands the connection time over as raw bytes rather than
text; the adapter turns them into text first. Whether it arrives as bytes
or as text, a time with any character outside plain ASCII is refused. If
the message quotes the connection time as `None`, the adapter had no
session or the Gateway's time was not plain ASCII text; that is a fault to send to the developer, not a Gateway
setting to change. A fill recorded with a
time that has no zone withholds it too.

**Only a Trade Confirmation query can prove the evening.** An Activity
statement (your cash query) is refreshed once a day, and IBKR's day for
securities closes at 8:20 p.m.: a trade after that, or in the overnight
session (dated the next trade day), is in the next day's statement, which
is ready only around the next midnight. So an Activity statement read the
next morning never reaches the midnight, and its Trades section, if you add
one, cannot prove the evening: every session would be withheld. The proof
comes from a separate **Trade Confirmation** Flex query (below, step 4),
read with the same token in the same reading, right after the cash query.
Without one (leave the `TI_IBKR_FLEX_TRADES_QUERY_ID` line out of the account file: an empty value there is refused; an empty value is accepted only in `secrets.env`, which Boost's reader falls back to when its account file holds no Flex lines) the reader writes
`"state": "none"` (a Trades section in the cash query is never used), and
the cash reading still succeeds; sessions delivered the next morning are
then withheld, each page saying why.

| `executions.json` field | When | What it says |
| --- | --- | --- |
| `state` | always | `"read"`, `"none"` (no trades query named) or `"set-aside"` |
| `account_id` | always | the account the statement was checked against; the adapter refuses a proof for any other |
| `checked_at` | always | when the reading started (UTC) |
| `query`, `section` | `read` | always `trades` and `TradeConfirms` |
| `from_date`, `to_date` | `read` | the statement's first and last day (`yyyyMMdd`) |
| `fetched_at` | `read` | when the reader asked IBKR for that statement |
| `covered_until` | `read` | every execution up to this moment is listed |
| `executions` | `read` | each execution's `id` and `at` (UTC) |
| `reason`, `code` | `none`, `set-aside` | why, and IBKR's error code (`set-aside` only) |

A trades query IBKR refuses, a statement with no Trade Confirmations
section, a summary row in it (the query must list executions, not
summaries), any element in the section that is not a trade confirmation,
an execution dated by day alone (keep the default date/time format, with
the time) or one of another account sets the proof aside alone: the cash
ledger and the costs are still written, the proof says `"set-aside"` with
why, and the unit fails so you see it. Once a reading holds the reader's
lock it rewrites the proof as `"set-aside"` ("a Flex reading began at ...
and has not finished") first, before its status file and before it asks
IBKR for anything, and again, whole, when it ends. So a reading stopped
part way (its unit's 90-minute limit, a reboot, a kill) leaves that
set-aside proof, and the morning delivery waits for the next firing, then
withholds. If the proof itself cannot be written, the deposits,
withdrawals and costs are still recorded, the earlier proof is deleted
(the morning delivery then finds none), and the unit fails, its journal
saying `the executions proof cannot be written`. A reading leaves the
earlier proof in place in these cases only:

- its command refused before reading (`refused:`: a missing argument, a
  secrets or account file it cannot read, a token or query ID line not
  filled in as it needs);
- it cannot open its lock file (the folder missing or not writable): a
  Python error naming the path;
- the proof can neither be written nor deleted (the folder not writable),
  which the journal says.

The adapter still checks any proof's account, period, fetch time and
coverage, so an earlier proof covers only the days it was read for.

**The trades query's dates.** The portal fixes a Trade Confirmation query's
period at *Today*, so the reader asks IBKR for the dates itself each
reading: the 7 New York calendar days before its own day through that day
(the Flex Web Service's `fd` and `td`). If the statement IBKR returns does
not cover them, the proof says `"set-aside"` with "IBKR ignored the
requested dates" and the two periods, and the unit fails. After the first
morning reading, `sudo cat /var/lib/trend-investing/flex/boost/executions.json`
should show `from_date` a week back (or the first session after it, when
that day was a holiday: IBKR's statement has nothing to cover before it),
`to_date` as that day and `covered_until` as that day's midnight (05:00 or
04:00 UTC); tell the developer if it does not. On a weekday holiday the
statement may end on the session before; it then covers only to that
session's start, so a file delivered that morning waits for the proof
until 09:00 and is then withheld, which is expected.

**What you set up once, in IBKR's Client Portal.** These steps, menu names
and formats are from IBKR's documentation, not yet verified against a live
statement; if a screen differs, follow what IBKR shows and tell the
developer.

1. Create the Flex query: **Performance & Reports → Flex Queries → Activity
   Flex Query → +**. Give it a name, tick the **Cash Transactions** section
   and, inside it, select all fields (or at least Account ID, Currency, Type,
   Date/Time, Amount, Transaction ID, Level of Detail, Symbol: the dividends
   reader refuses a dividend with no symbol). In **Account Information**,
   select **Account Capabilities** for each account's query. Set **Format** to
   XML, **Period** to *Last 30 Calendar Days*, and leave the date
   format (`yyyyMMdd`), the time format (`HHmmss`) and the date/time
   separator (`;`) at their defaults: the reader refuses any other. Save it
   and note its **Query ID**. Why 30 days: while the reader is set aside
   (an expired token, an outage, a refusal waiting for the developer) it
   writes nothing, and each statement holds only the query's window. A
   window shorter than the longest such stretch would let a transfer drop
   out unread; the reader then stops as a coverage gap rather than lose it,
   but 30 days gives you a month to put things right before that happens.
2. Create the token: **Performance & Reports → Flex Queries → Flex Web
   Service Configuration**, turn the service on and **generate a token**.
   Record the date separately as described under [Flex token expiry](#flex-token-expiry).
3. By default, put Boost's token and query ID in the server's secrets file: `sudo ti-secrets
   edit secrets.env`, the lines `TI_IBKR_FLEX_TOKEN=` and
   `TI_IBKR_FLEX_QUERY_ID=` (no quotes, no spaces). The token is a password
   to your account's reports: never paste it into a chat, an issue or a
   command line. An account with its own IBKR login, such as the Traditional
   IRA's paper account, puts its three Flex lines (`TI_IBKR_FLEX_TOKEN`,
   `TI_IBKR_FLEX_QUERY_ID`, `TI_IBKR_FLEX_TRADES_QUERY_ID`) in
   `accounts/<account>.env`, beside `IBKR_ACCOUNT_<X>`, **not in secrets.env**:
   `sudo ti-secrets edit accounts/trad-ira.env`. A Flex query covers only the
   accounts of the login that made it. If the account file has any Flex lines,
   the token and cash query must both be there; the reader never borrows a
   missing value from secrets.env. The trades query may be omitted; if present,
   its line must be filled in. Duplicate lines, empty values, quotes and spaces
   are refused, and so is any line naming `TI_IBKR_FLEX` that is not exactly
   one of the three keys (an indent, an `export` prefix, a typo). With no Flex
   lines in the account file, Boost's reader uses secrets.env as before; an
   IRA's reader refuses instead, because secrets.env's token belongs to Boost's
   login. Each reading's log says **account file** or **secrets file**, never
   the values, and a rejected token's status names the file to fix. The IRA's
   adapter is handed the same account file (systemd `LoadCredential`) and
   reads only its account line; it never uses the Flex lines.
4. For the morning delivery's executions proof, a second query:
   **Performance & Reports → Flex Queries → Trade Confirmation Flex Query →
   +**. Give it a name, tick **Trade Confirmations** and, inside it, select
   all fields (or at least Account ID, Symbol, Quantity, Date/Time, Trade
   ID, Exec ID, Level of Detail). Set **Format** to XML. The **Period** is
   greyed out at *Today*: leave it, the reader asks IBKR for the last 7 days
   itself (above, "The trades query's dates"). Leave the date format
   (`yyyyMMdd`), the time format (`HHmmss`) and the separator (`;`) at
   their defaults. Save it,
   note its **Query ID**, and put it in the same file as its token and cash
   query (step 3), the line
   `TI_IBKR_FLEX_TRADES_QUERY_ID=`. The same Flex token reads it. Adding a
   Trades section to the cash query instead does not work (above, "Only a
   Trade Confirmation query can prove the evening").
5. For an IRA account, its number in its own file, the same shape as
   `accounts/boost.env`: fill in `IBKR_ACCOUNT_TRAD_IRA=` with
   `sudo ti-secrets edit accounts/trad-ira.env`, or `IBKR_ACCOUNT_ROTH_IRA=`
   with `sudo ti-secrets edit accounts/roth-ira.env`. The provisioner creates
   both, encrypted, with the line named only, so an IRA reader started before you
   fill it in fails saying which line is empty (`systemctl status
   ti-flex@trad-ira` shows the reader's message). Do not delete the file:
   without it systemd refuses the start before the reader runs (below, "The
   status file").
6. Turn the reader on (`docs/runbooks/lightsail-deployment.md`, "The Flex
   reader"). Two things differ from that runbook for an IRA: its Flex token
   and query IDs go in its own account file, never in `secrets.env` (step 3),
   and its later times are already installed (above, "The IRA readers fire
   later than Boost's"), so do not write them yourself.

### Flex token expiry

After installing the updated reporter, use `sudoedit /etc/trend-investing/reporter.env`
to set the date shown in **Flex Web Service Configuration** for each paper
login. If the file is missing, start with the [server instructions](server.md#the-gateway-is-logged-out).
Keep the existing paging settings. Enter the New York calendar date only,
without the time, and **never put a token in this file**.

| Paper login | Setting in `reporter.env` | Where to replace the token |
| --- | --- | --- |
| Joint (Boost) | `TI_FLEX_EXPIRY_BOOST=YYYY-MM-DD` | `sudo ti-secrets edit secrets.env` by default. If `accounts/boost.env` has any Flex settings, use `sudo ti-secrets edit accounts/boost.env` instead. |
| Traditional IRA | `TI_FLEX_EXPIRY_TRAD_IRA=YYYY-MM-DD` | `sudo ti-secrets edit accounts/trad-ira.env` |

Each account's reporter checks its own date on every firing. The server
supplies `-account` and `-cash-ledger`. The reporter never needs the Flex
token. A missing or empty date gives one routine notice. An invalid date
gives one routine notice explaining the format without quoting the input.
Neither notice clears an existing expiry warning or cancels a page. While
the date is missing or invalid, the reporter keeps using the date of the
warning it already sent. The weekly warning still repeats. At 7 days the
reporter sends the urgent alert and closes that date's weekly warning,
just as it does with a valid date. The weekly issue's closing comment
says the warning reached the urgent stage and you still need to renew
the token. A channel that failed to take an alert
(or Pushover, still waiting for session time) is sent it at the next
eligible firing. A warning for a token you already renewed does not come
back, even if its alerts issue has not closed yet. Restoring the same date
keeps the earlier delivery on record.

Starting **30 calendar days** before expiry the reporter warns on ntfy and
the alerts issue, then repeats seven days after each successful delivery.
A repeat due during a quiet IBKR window waits until the window closes.
At **7 days** it switches to one urgent alert for that date. This also
works if the first check is on or after expiry. Pushover follows the
[operational paging policy](alerts-and-dashboard.md#paging-invariant),
so by default it rings at the first eligible session time if still due.
The earlier warnings cannot suppress the page. If the clock moves back,
the reporter keeps the highest stage reached for that date. Crossing the
seven-day boundary again does not send a second page.

**To renew**, sign in with the affected account's paper login. Follow
“What you set up once”, steps 2 and 3 above, replacing `TI_IBKR_FLEX_TOKEN`
in the file the reader names in its log as **account file** or **secrets file**.
Run `sudo systemctl start ti-flex@<instance>` and check
`journalctl -u ti-flex@<instance>` for a successful reading from that file
([deployment runbook](../runbooks/lightsail-deployment.md), “The Flex reader”).
Only then update that login's expiry in `reporter.env`. The next reporter
firing picks up the new date and clears the old alert. The warning or
page's GitHub issue waits for the account save and folder flush after all
deliveries (alerts-and-dashboard.md, "How an issue closes").

If either query returns IBKR error **1012**, the reader records the cause
in the cash status or executions proof for that query. Its last log line
and the failed unit's Pushover instruction say “token expired: generate a
new one with that account's paper login”. If the reader cannot write the
final cash status, it logs the write error and fails the reading. When the
cash query already returned 1012, the renewal instruction still comes last.

**When it cannot read.** The reader *sets itself aside* for that reading:
it writes nothing to the ledger, records why in the status file beside the
ledger (`cash-movements.jsonl.status.json`, `"state": "set-aside"`, with
IBKR's error code when IBKR gave one), and its unit shows as failed
(`systemctl --failed`, `journalctl -u ti-flex@<instance>`). Trading carries on.
While it is set aside, a cash difference stays a pending cash read for at most
two sessions and then degrades the account on cash (above, "A deposit or
withdrawal you make"), and the executions proof says `"set-aside"`, so the
morning delivery withholds its session after 9:00. The next firing tries again, and a good reading
puts the status back to `"read"`.

**You are paged once.** The failed unit sends the page `<host>:
ti-flex@<instance>.service failed`: to
ntfy and the alerts repository within a minute, and to Pushover only between
5:30 a.m. and 4 p.m. New York on a trading day ([alerts and
dashboard](alerts-and-dashboard.md)). Your own ntfy server's copy quotes the
reading's last journal line; the alerts repository's and a public ntfy
relay's leave it out. While a maintenance window is open (`ti-release` opens
one for an install, `ti-maintenance` by hand; 30 minutes at most) the page is
held, and sent after it closes if the reader is still failed. It is not repeated: a reading that
fails again, the next morning too, is the same failure until one reads well.
So a reader that stays broken for days says nothing new until the withheld
sessions or a Degraded account do.

**When no reading ran.** A reader systemd refuses to start (the secrets still locked after a boot:
"Assertion failed"), or whose timer is stopped, is not a failed unit, so the
page above never comes. The reporter checks for it instead (built 2026-12-26,
not yet installed on the server), for Boost and the Traditional IRA, the
readers whose [token expiry](#flex-token-expiry) it tracks, even when it
cannot load `reporter.env`. At every firing it looks at the last trading day
whose 09:00 New York has passed (after every reader's last firing and the
adapter's wait for the executions proof): a status file whose `checked_at` is
before that day, or after the reporter's own clock as it reads the file (a
clock that stepped back, or a file restored or edited: a reading that begins
while the reporter is firing is stamped before that clock, so it counts as
begun), sends one urgent page,
`<account>: no Flex reading began on the last trading morning
(ti-flex@<account>.service)`, its text naming that day. So does a status file
that is missing, cannot be read or is not as the reader writes it, and a
ledger outside the account's own `flex/<instance>` folder, at any firing,
whatever the day or hour. On a weekend, a holiday or before 09:00 the last
trading morning is still the one checked, so a page still open stays open,
and a morning that no channel took (the reporter down, or both channels
failing) can first page the next day, a Saturday included. It is not repeated
while no reading begins. Any reading that begins, even one set aside (whose
failed unit then pages), resolves it; a later trading morning with no reading
is a new page. The GitHub issue closes only after the reporter saves the
recovery and flushes the state folder after all deliveries
(alerts-and-dashboard.md, "How an issue closes").

A reader that fails before it writes its status file (a token or account
file it refuses, or a missing `run.env`) fails its unit too, so this page can
come alongside that failed-unit page for the same fault.

What to do: `journalctl -u ti-flex@<instance>`, `systemctl status
ti-flex@<instance>` and `systemctl list-timers ti-flex@<instance>.timer`. If
the reader failed before it began, its failed-unit page and the journal say
why: follow that page's row below. If the start was refused because the
secrets are locked, unlock them ([server](server.md), "Unlocking the secrets after a
boot"), then `sudo systemctl start ti-flex@<instance>` and check `journalctl
-u ti-flex@<instance>` says it read. If the timer is not listed, enable it
again (`sudo systemctl enable --now ti-flex@<instance>.timer`).

**The status file.** `sudo cat
/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl.status.json`
shows one JSON object, rewritten whole at each reading that gets as far as
writing it:

| Field | When | What it says |
| --- | --- | --- |
| `state` | always | `"running"` from the moment a reading starts; `"read"`, `"set-aside"`, `"coverage-gap"` or `"ambiguous-transfer"` when it ends |
| `checked_at` | always | when the reading started (UTC) |
| `written` | `read` | how many cash movements this reading added to the ledger |
| `period` | `read` | the statement's first and last day, as IBKR states them (`yyyyMMdd`) |
| `covered_to` | `read` | the last complete day every reading so far has covered, the day before the latest statement's last day, kept in `cash-movements.jsonl.coverage.json`; the next statement must start on or before the day after it, so that last day is read again |
| `postings` | `read` | how many detail rows the Cash Transactions section held |
| `in_first_book` | `read` | how many transfers were dated before the first run's approval, so not written |
| `date_only_on_approval_day` | `read` | how many transfers IBKR dated by day alone on the approval's day, approved before that day's close, so taken as after it and written |
| `resolved` | `read` | how many transfers were placed by a decision you recorded with `--resolve` (those in the starting book are counted in `in_first_book` too) |
| `out_of_order` | `read` | how many transfers this reading wrote with a `note` that a record from the same stretch was written first |
| `unknown_types` | `read` | each IBKR type the reader does not classify, with how many rows had it (`{}` when none) |
| `reason` | `set-aside`, `coverage-gap`, `ambiguous-transfer` | why, in words |
| `code` | `set-aside`, `coverage-gap`, `ambiguous-transfer` | IBKR's error code, or `null` when IBKR gave none |
| `ambiguous` | `ambiguous-transfer` | the transaction IDs this reading set aside as ambiguous, the only ones `--resolve` accepts a new decision for; gone after the next good reading |

A reading writes `"running"` before it asks IBKR for anything, so if it is
stopped part way (its unit's 90-minute limit, a reboot, a kill), the file
keeps saying `"running"` with that start time, never the previous reading's
`"read"`. A `"running"` whose `checked_at` is more than 90 minutes old means
the reading was stopped: `journalctl -u ti-flex@<instance>` says why, and
the next firing reads again. A reading that stops before it writes `"running"` leaves the file as the last
reading left it, possibly an older `"read"`, so when the status file has no `checked_at` of this morning, or says `"read"` although the unit failed,
read the journal, not the file. A reading that never ran, or stopped that early, is one of these, and
`journalctl -u ti-flex@<instance>` names it:

- systemd refused the start: after a reboot, until `sudo ti-unlock`, or when the reader's unlocked secrets or the
  account's unlocked file is missing under `/run/trend-investing/secrets/`. The journal says "Starting requested but
  asserts failed". Such a unit is refused, not failed, so `systemctl --failed` does not list it and no
  page about it comes: look at the journal, then unlock ([server](server.md), "Unlocking the secrets after a boot").
  A firing refused meanwhile is not made up: if one was missed, start the reading yourself, `sudo systemctl start
  ti-flex@<instance>`. To keep that morning's session it must finish before 9:00 New York, and it takes over a minute;
  later, start it all the same, for the deposits, withdrawals and costs.
- The unit never reached the reader: `run.env` missing or empty (the start step prints which file);
  the flex directory missing (systemd cannot set up the unit's file access, status `226/NAMESPACE`).
- argparse rejected the command line before the reader ran, with exit status 2: an instance name that is not
  `boost`, `trad-ira` or `roth-ira` (`invalid choice`), or a missing `--ledger` (`the following arguments are
  required`). Under the unit, an unknown instance stops earlier still: systemd refuses the start, as above, for want of
  its `accounts/<name>.env`.
- The reader refused before it opened the ledger's lock, printing `refused:` (exit status 1): a missing
  `--secrets`, `--account-secrets`, `--instance` or `--engine-log`; a secrets file it cannot read; the Flex token or
  query ID line missing, empty, repeated, or quoted or holding a space; the account's line missing or empty, which is
  the expected first failure of a new instance (fill it in).
- The reader could not open its lock file (the flex directory missing or not writable): it stops with a Python error naming the path.
- Another reading holds the lock: this one waits for it, and writes `"running"` only once it has the lock; if the
  unit's 90-minute limit ends the wait first, the file keeps whatever it said.

A refusal that prints `refused:` is also the quick test: the status file was not touched. Every other set-aside,
including each row below that names a status file, is written to it.
Nothing is written to the ledger until a
reading has checked everything, so a stopped reading leaves it as it was.

## What can go wrong, and what the program does then

**A damaged Flex file.** No backup of single files is built yet. The only
copy is Lightsail's daily snapshot, up to a day old, and restoring it brings
back the **whole server** as it was then: every engine then needs a fresh run
you approve, and everything recorded since is gone ([server](server.md),
"Backups"). Do not do that for one Flex file. Unless its row below gives steps
of its own, leave the file as it is and tell the developer.

| What you see | What the program does | What you do |
| --- | --- | --- |
| The adapter stops at the start or at a reading: `ResolveRefused: IBKR execution "<fill_id>" is in the fills counted since the previous close more than once: <copies>, <with the same content \| differing in <fields>>; none is counted. ...` | One IBKR execution (its `fill_id`, a correction of it included: a correction keeps every segment of the ID but the last) is twice in a list of fills the adapter counts since the previous close: the fills since the daily basis, the fills since the cumulative basis, or the fills booked with them, each together with the fills still queued in the outbox. Each copy is named: `input "<ID>" at line <n> in <log>` (this run's log or an earlier run's the walk reached, the same input ID twice included), `outbox entry "<ID>"`, or `a copy kept from the runs before this one in <kept file>`. The fields that differ are listed (`filled_at` compared as a time, so one time written in two offsets is the same content; a different account is shown as `account`, never its number). The adapter counts none of the copies and never picks one: it exits 1 before it returns a book or writes the kept bases file, and the unit's failure page fires. A queued fill that is the very input a log commits under its ID, with that event type, schema version and content, and the only copy of the execution the walk read in any log, is the same input, not a duplicate, and is counted once (one an earlier run left stops the start with its own message and steps: [re-delivery](redelivery.md)). While both copies are still read the stop repeats at every start; a fresh run whose approval states the book leaves an earlier run's pair unread (an older pair, read only to complete an order's fills, is still counted once without a word: the walk does not yet check those) | Stay stopped. Look the execution up in IBKR's trades for the day to see whether it was one trade or two, and tell the developer. Never edit the engine's log or the outbox to make the start pass. A loop-level stop for the same fault, `the fill "A" in FILE and the fill "B" in FILE name the same execution ...`, takes the same steps ([the IBKR adapter](ibkr-adapter.md), "One execution under two input IDs") |
| A fresh run's approval names a broken reconciliation group: `restart: <log> holds a reconciliation group that does not read whole: <id>: <check>; ...` | `operator approve` writes nothing and the engine refuses the fresh start, whether or not the approval states the starting book. The log holds a reconciliation with no result of its own or more than one, a result that names no causing input in the log or carries another ID or input than its group gives it or, as a reconciliation's own result, another reconciliation ID than the reading's, or stands in the group of an input that is neither a reconciliation nor a broker snapshot; or, in a broker snapshot's group, its own result is named neither `snapshot-cash:` nor `close-snapshot:` and the snapshot's ID, is pending, or the group holds both; or a `snapshot-cash:` result's snapshot states settled cash or is not a cash snapshot; or a `close-snapshot:` group holds a settlement, or a settlement of a pending cash difference that names no open, earlier difference in the same log, settles it other than `explained` or `unexplained`, stands in the pending's own group or after its group's own result, or comes from a reading not later than the difference's first reading; or a repeated difference names no open first reading, or is not settled together with that first reading in one group; or the input under the latest broker snapshot's paired ID (`<x>:account.reconciliation`) is not an `account.reconciliation`. A pending difference settled once, whole, in a later reading (a reconciliation or a Momentum snapshot) is no bar. Such a log cannot be trusted for the pending cash, the incident or the scope (ADR 0019, note of 2026-12-25). | Stop for a person. Keep the log and the adapter's pending input unchanged and open an issue with the log ([restart](restart.md), "Starting a fresh run"). |
| A fresh run's approval names a result on another account: `restart: <log> holds reconciliation result <id>: its account_id <a> is not the account <b> the approval names: check the -account value first; ...` | `operator approve` writes nothing and the engine refuses the fresh start, whether or not the approval states the starting book. A reconciliation result in the log names another account than the one the approval is for, which for a Boost log is the `-account` value given, so a mistyped `-account` is the likely cause (ADR 0019, note of 2026-12-25). | Check the `-account` value first and approve again with the right one. If it already names this log's account, stop for a person: keep the log and the adapter's pending input unchanged and open an issue with the log ([restart](restart.md), "Starting a fresh run"). |
| Alert: `<account>: reconciliation <classification> (<id>)`, urgent, repeating until acknowledged (a `pending-cash-read` with more cash than the book on a Normal account, with the kill switch off and no earlier read of less cash undecided, is sent once instead: [alerts](alerts-and-dashboard.md), "Action needed or for information"); `<classification>` is `unexplained`, `unverifiable` or `pending-cash-read`, `<id>` the reconciliation's ID | Sent once per reconciliation that degrades or halts, and once per pending cash read: a later reading of the same pending difference, and its decision, send nothing more. Its text names what differs (or "evidence that could not be compared"), the account's whole state after it, what it still does and what it has stopped; on the public relay and GitHub, no figures. Degraded on the cash alone: every buy refused, every sell continues. Degraded on an instrument, or on an order (an order freezes its instrument, so a state naming one is never cash-only, even when the reconciliation found only cash): buys refused, the named instruments and the named orders' instruments (shown in brackets after each order) frozen and sells of other instruments continuing, except that when an order's instrument is not recorded, or the orders are unknown, every instrument is frozen and no other sell goes; only the joint account's text adds the one sale back toward 98% of the instrument Boost holds. After a fresh run whose approval, written before approvals recorded orders (schema version 6 or earlier), carried a Degraded incident in force, until the next approval: the approval does not record which orders that incident named, and the engine is given none, so this alert and the pending-cash-read alert name the state as on "any orders the incident in force named", and the text of a reconciliation that degrades never says every sell continues. Instead it says, once, to treat the instruments of those orders as frozen, and that this run's gate was not told the orders, so the engine's own sells of their instruments may continue. It says that the kill switch stops them (`docs/runbooks/reconciliation.md`, "First, in every case", step 4), and what else it stops: every order of the account, every sell included (an IRA's whole sell phase), except, in the joint account's text alone, the one sale back toward 98%; and that it cancels nothing already at IBKR, which you cancel in IBKR's own app. It says where to find the orders: the `scope_order_ids` of the incident's `strategy.engine.state` records from the one whose ID is the incident's onward, in the run log where the incident opened and in every later run's log up to this one, since each fresh run that carries the incident keeps its ID and may write records of its own, and a later record widens a Degraded scope; `journal-query operator` on the approved run's log shows the incident's ID ([operator](operator.md), "Seeing what was recorded"). This holds even after the run writes a state record of its own, because the engine's records carry the incident forward without its orders. An approval at schema version 7 or later records the incident's orders (`scope_order_ids`) and the engine restores them, so the alert says what they freeze and adds none of this; from version 8 it records each order's instrument too, and when the incident came from an approval at schema version 6 or earlier it records the orders as unknown: the engine then freezes every instrument, the alert says "orders no record states", and only clearing the incident ends it ([restart](restart.md), "An incident whose orders are unknown", which also names the one case the program cannot see). The engine-state alert ([states and the kill switch](states-and-kill-switch.md)) states only its own record's scope. Halted: no order released; again only the joint account's text names that sale, since it does not apply to the IRAs. It ends "Recovery is a person's: docs/runbooks/reconciliation.md." | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise follow `docs/runbooks/reconciliation.md`, "First, in every case". Read the full text on your own ntfy server or the dashboard. Pushover carries a short page. For a repeating alert, run `operator acknowledge` with the full key. If the phone shows `[redacted]`, [find the full key on the server](alerts-and-dashboard.md#account-numbers-on-the-phone). |
| `reconciliation-unexplained`. Alert: `<account>: reconciliation unexplained (<id>)` | A difference no journalled event accounts for. The account goes **Degraded** on exactly what differs: a holding's instrument is frozen, unexplained cash refuses every buy. A later difference widens the scope; a later match never brings it back to Normal. | `docs/runbooks/reconciliation.md`, "Find the cause", then "Recover": explain each difference at IBKR, then start a fresh run whose approval clears the incident (`operator approve -clear-incident <id>`), or carries it in force if something is still unexplained ([restart](restart.md)). |
| `reconciliation-unverifiable`. Alert: `<account>: reconciliation unverifiable (<id>)` | The figures could not be compared, so the account goes **Halted**: no order is released, except, for the joint account, the one sale back to 98%. The private text lists why, for example `the broker's positions could not be read`, `the broker's total cash could not be read`, `no account snapshot has been recorded, so the journal has no book to compare`, `the observation as of ... precedes the book as of ...`, or `the broker's cash is in ...; the book's is in ...`. | Fix what could not be read (the adapter's link: `journalctl -u ti-adapter-boost`, or `ti-adapter@trad-ira` for the Traditional IRA), then follow the runbook's "Recover". Leaving Halted is never automatic: it takes a fresh run you approve. |
| `pending-cash-read`. Alert: `<account>: reconciliation pending-cash-read (<id>)` | Only the cash differs, on a day the Flex reader has not yet read, so a deposit or withdrawal, or broker interest, a fee or a commission adjustment, it has not recorded yet may explain it. **No state changes.** More cash than the book: buys are not stopped, but are sized without the new cash until it is explained. Less cash: every buy is refused (`pending-cash-decrease`) until it is settled, the first refusal paging once; sells and exits go on. The private text says how far the reader has read. At each later reconciliation the difference is checked against the transfers and costs recorded since (a month's interest credit is the usual one): explained to the cent, it is settled (a result `explained` for it, no alert); once the reader has read its day with the difference still there, or after more than two sessions, the account goes **Degraded** on cash (the `unexplained` row below, same `<id>`). The alert's text says so: the amount and direction, the day, that the account stays in its state (Normal, or the Degraded or Halted state already in force), what buys and sells do in that state, and what happens if it stays unexplained | If you moved money that day, nothing: it clears at the first reconciliation after the reader has covered the day, usually the next morning, sometimes the one after. Acknowledge the alert if it repeats (it does when the cash is less than the book, or an earlier read of less cash is undecided, or the account is not Normal or the kill switch is engaged; otherwise it is sent once and listed in the daily summary until it clears). If you did not, check IBKR's activity for what moved the cash. Do not approve a fresh run while a cash read is pending: `operator approve` refuses one unless you state the book you checked in IBKR after the transfer |
| A pending cash read becomes Degraded: the private text says the Flex reader `has covered <day> and its records do not explain it`, or that `<n> sessions have closed since it, more than the 2 sessions a difference may wait for the Flex reader` (the cap is `event.PendingCashReadSessions`) | The difference was not a transfer the reader recorded, or the reader was set aside too long: the account is Degraded on cash, buys stop | Check `ti-flex@<instance>`'s status file; if the reader was set aside, fix it (rows below) and check the ledger now holds the transfer. Then recover as for any unexplained difference (`docs/runbooks/reconciliation.md`) |
| The private text names `withdrawal ibkr-flex:<id> of <amount> is more than the cash on hand before it, ..., which IBKR refuses` | A recorded withdrawal larger than the account's cash: IBKR would have refused it, so the record and the account disagree. Degraded on cash at once, never pending | Check the withdrawal in IBKR's activity statement and tell the developer; recover as for any unexplained difference |
| The engine's log says `the Flex costs ledger beside ... is refused, so none of its costs is delivered` (naming the line) | A costs line is not as the reader writes it, so no further cost reaches the engine; costs the run had already journalled still count, and a cash difference an undelivered cost would have explained (a month's interest, a fee) is a difference. Transfers are still delivered. Said once until it changes | Leave the file as it is, never edit it by hand, and tell the developer (the note above this table; do not restore the server for it) |
| The engine's log says `the Flex ledger ... is refused, so none of its transfers is delivered` (naming the line) | A ledger line is not as the reader writes it, so no record of that ledger reaches the engine; a cash difference a record would have explained is a difference. Said once until it changes | Leave the file as it is, never edit it by hand, and tell the developer (the note above this table; do not restore the server for it) |
| The engine will not start: `the Flex ledger ... is instance <a>'s, but this engine's state folder is <b>'s` | `-cash-ledger` names another account's ledger. The records carry no account, so each account's engine reads only its own folder | Correct the unit (`ti-engine@.service` passes `${TI_FLEX_DIR}`, `/var/lib/trend-investing/flex/%i`) |
| The engine will not start: `the Flex ledger's folder: ... no such file or directory` | The account's Flex folder is missing (the provisioner creates it) | Run the provisioner's services step again (`docs/manual/server.md`) |
| A dividend, interest charge, fee or fill the journal has not recorded | Broker interest, fees and commission adjustments the Flex reader records explain the cash by themselves (built 2026-12-04): this row is for one it has not recorded (its costs step set aside, or an amount it cannot write), a dividend, or a fill. Cash (or that instrument) differs, so the account goes Degraded: on cash, buys stop. **No command records the missing event**: `operator` has four commands (the kill switch, an approval, a rebalance clearance and an acknowledgement), and none records a market or account event. | Check the item on IBKR's activity, write down what you found, and either approve a fresh run that clears the incident (`operator approve -clear-incident <id>`) or one that carries it in force (leave `-clear-incident` out; for cash its scope is `"scope_cash_components": ["total-cash"]`, so buys stay refused) (`docs/runbooks/reconciliation.md`, "Recover"). |
| Private text names `corporate action ... (... of ...) is not one a target-weight book can apply` | A delisting, merger or symbol change: the book can apply only fills, dividends and splits, so the reconciliation is unverifiable and the account goes Halted. | Check at IBKR what the account now holds for that stock. There is no way to record the action for the program: clear the incident in a fresh run once the holding is understood. For an IRA, the next rebalance sells what the rule no longer targets. |
| The adapter's link to IB Gateway is lost (IBKR's message 1100, the connection closing, or both) while orders are working | Nothing is sent while the link is down. When it is back the adapter reads the positions, the cash and IBKR's whole open-order list again, matches the working orders to the engine's, and, once the engine holds a book, records a reconciliation for the engine to compare. A working order is matched, not reported missing: the reconnect itself changes nothing in the account's state. The adapter waits on a closed connection not at all, and for Gateway to restore IBKR's servers at most `restore_timeout`, or until the end of a scheduled IBKR interruption if that is later ([the IBKR adapter](ibkr-adapter.md), "What can go wrong") | Nothing, unless the adapter stops: then the stop's own row in [the IBKR adapter](ibkr-adapter.md) |
| An account has no account snapshot yet (a start or reconnect before the run's first delivery) | The adapter sends no reconciliation: with no book to compare, it would be unverifiable and halt the account. The run's first delivery carries the first, right behind its account snapshot. | Nothing. |
| A run's first reading is not the book it was compared with (the previous run's last close, or your starting book) | The adapter sends its reconciliation alone and withholds its snapshots, so the engine, holding no book, finds it unverifiable and **Halted**; nothing of that reading is adopted as this run's book. A snapshot the engine refuses can still be recorded as an input and selected by the adapter as a later run's previous close. | Clear it with a fresh run whose approval states the book you check in IBKR (use [the starting book command](restart.md) with `-clear-incident <id>`, typed right after reading the book in IBKR, with every holding listed or `-positions ''` when none are held; [restart](restart.md)). For both Boost and momentum, `operator approve -log` refuses to write an approval when you omit the starting book and the previous log's latest `account.snapshot` input, whatever account it names (as the adapter reads it), lacks a reconciliation of the same reading with total cash read. Pairing replaces the ID's final `:account.snapshot` with `:account.reconciliation`; `total-cash` in that input's `unreadable` list means cash was not read. Refused snapshot inputs count too. The refusal explains that the adapter would stop at its first basis selection without a stated book. No snapshot in the previous log is allowed: the adapter follows the Run approval chain to an earlier snapshot or the latest stated starting book. |
| The daily summary shows `cash drift` and `unexplained cash` | Information only: the drift since the previous close and that drift added up since the cash was last explained (an explained reconciliation, else the starting book). The program does not act on it, and the post-close reading is stamped at its read time instead of the close when the drift exceeds 1% of net liquidation (the session is then withheld). | A small posting day (interest, a dividend) is expected; a figure that keeps growing is a cash movement to find at IBKR before approving anything. |
| The engine refuses an account snapshot: `this run's earlier snapshots are not: the book gains or loses its cash only with a fresh run` | `account_snapshot_version` was changed in the joint account's adapter configuration during a run. The earlier book stays in force | Put the configured version back, or approve a fresh run that states the cash ("The joint account's cash") |
| The adapter's log says `an account snapshot newer than the last cash verified states no cash` | The joint account's snapshots now state cash, but that cash cannot be verified. Either IBKR's cash `differs by` an amount, to the cent, from the last cash verified (the last you stated, or the last a reconciliation explained) and everything recorded since, or there is none to count from: the cash `has no starting book or explained reconciliation behind it`. On a fresh run's first reading, the reading is not adopted and the account is **Halted**. During a run, the usual cause is that `account_snapshot_version` was changed; the engine then refuses the snapshot (the row above). In a run that already holds its own book, the reading is only stamped at the time it was read | Check the cash in IBKR first: a difference shown is real until you have explained it, and putting the version back stops this message without explaining it. Then, if `account_snapshot_version` was changed during this run, put the configured version back. Otherwise approve a fresh run with `-positions`, `-cash` and `-currency USD` |
| Margin interest on the joint account | Not compared while the joint account's adapter sends account snapshot version 3, which states no cash; the result says so. Nothing is seen. | Check the interest on IBKR's monthly statement yourself. |
| A $12.30 fee and a $12.30 credit, both unrecorded | Not detected: cash is compared as one net total, and the two cancel. | The statement is the only check. |
| `<account>: Flex token expiry date <problem>` | The date is missing or invalid. One routine notice explains why the reporter cannot time a reminder. | Record the expiry date from this account's paper login in `reporter.env` as YYYY-MM-DD. See [Flex token expiry](#flex-token-expiry). |
| `<account>: Flex token <expires or expired> on <date>` | Weekly warnings start 30 days before expiry. One urgent alert follows at 7 days or when first detected later. | Generate a new token with this account's paper login and update the expiry date in `reporter.env`. Follow [Flex token expiry](#flex-token-expiry). |
| `<account>: no Flex reading began on the last trading morning (ti-flex@<account>.service)` | By 09:00 New York on the trading day the text names, the reader began no reading: its status file's last reading is from an earlier day or after the reporter's clock, or the file is missing, cannot be read or is in another account's folder. The likeliest causes are the secrets locked after a boot, the timer not running, or the reader failing before it wrote its status file; that last one fails its unit, so its failed-unit page may have come too. Deposits, withdrawals, costs and the executions proof are not read | Read `journalctl -u ti-flex@<instance>`: if the reader failed before it began, its failed-unit page says why; otherwise unlock the secrets if a boot left them locked, enable the reader's timer again if `systemctl list-timers` does not list it, then `sudo systemctl start ti-flex@<instance>` and check it read. The commands are under "When no reading ran", above |
| `ti-flex@<instance>` failed; its status file says IBKR's Flex Web Service **rejected the token or the query** (error 1012 the token expired, see [Flex token expiry](#flex-token-expiry) to renew and record the new date, 1015 the token is invalid, 1014 the query is invalid, 1011, 1013 or 1016 the service, its IP address or the account is not allowed, and 1010 and 1020, which the reader treats the same way; these codes are from IBKR's documentation, not yet verified against a live statement) | The Flex reader is set aside for this reading: no request for the statement is made, nothing is written to the ledger, and the token is never printed. Trading is unaffected. It tries again at the next firing | In Client Portal, check the Flex Web Service is on and the token not expired (generate a new one if it is), and the query ID; correct `TI_IBKR_FLEX_TOKEN` or `TI_IBKR_FLEX_QUERY_ID` in the file the status names. Use the [Flex token expiry table](#flex-token-expiry) to find the right command for that file. Never put an IRA's token in secrets.env. Then `sudo systemctl start ti-flex@<instance>` and check `journalctl -u ti-flex@<instance>` says it read |
| `ti-flex@<instance>` failed; its status file says the Flex Web Service **gave no statement** (busy, error 1009; too many requests from the token, 1018, still answered after the reader asked again 10, 30 and 60 seconds later; not ready, 1003 to 1008; still generating after 30 tries 10 seconds apart, 1019; the codes from IBKR's documentation, not yet verified against a live statement; or IBKR could not be reached, or answered with a redirect, which the reader never follows since the token would go with it) | Set aside for this reading, nothing written; the next firing asks again. The reader keeps IBKR's limit of 1 request a second and 10 a minute for the token across both queries, every poll counted, and starts the trades query 5 seconds after the cash query. Every account's reader shares the server's one Flex lock, so only one reading runs at a time, whichever token it uses (a lock on `/var/lib/trend-investing/flex`; the reader that takes it waits 61 seconds before its first request, so a reader stopped straight after a request still leaves its minute to the next); another account's reader waits for it at most 4 minutes, then sets itself aside, asking IBKR nothing, with "another Flex reader on this server held the Flex token". So a 1018 should come only when something off the server uses the same token | Nothing, if the next firing reads. If it keeps failing, check the server's network and IBKR's system status; for 1018, that no other program (a second server, a portfolio tool) asks IBKR's Flex Web Service with the same token |
| The Flex statement **is for another account** and there is no statement for this account | The reader stops before collecting rows. It writes no ledger entries, changes no coverage and prints neither account number | In Client Portal, include this account in the query's account selection, even if the query covers several accounts |
| The statement **has no Cash Transactions section** | The reader cannot tell whether anything moved. It collects no rows, writes no ledger entries and changes no coverage | Edit the Flex query in Client Portal and tick **Cash Transactions** (above, "What you set up once") |
| The Flex statement **is not XML** | The reader stops before collecting rows. It writes no ledger entries and changes no coverage | Set the query's format to XML in Client Portal |
| A **Cash Transactions detail row** is **for another account**, lacks a type or has a missing or invalid transaction ID, currency, amount or date | The reader refuses the whole statement and writes no ledger entries. Cash coverage stays unchanged. For each readable costs or dividends ledger, the reader holds coverage back before its earliest discarded posting or removes coverage if the day is unknown. If the ledger is unreadable, the reader keeps a readable coverage file only if it requires a start before the approval day. For rows that fail parsing, an unknown type affects both ledgers and a recorded ID also affects its original ledger even if the type changed | Check the account selection and fields in Client Portal. Restore the default date, time and separator formats (`yyyyMMdd`, `HHmmss`, `;`). After repair, the next statement's period may still leave a coverage gap. Check each ledger's status and see "Coverage after a refusal" |
| `ti-flex@<instance>` failed; its status file says **transaction N is in the ledger as one amount, but IBKR now states another** | Refused: a recorded cash movement is never changed or written twice | Check the transfer in IBKR's activity statement. Leave the ledger as it is and tell the developer: a corrected transfer needs its own recorded correction, which is not built |
| `ti-flex@<instance>` failed; its status file says **the ledger line N is not a cash movement as this reader writes it**, or the ledger **is not UTF-8 text** or **does not end with a whole line** | The ledger is never appended to while a line in it cannot be read: each line's fields and their types are checked (an amount and an equity before as numbers, the currency as three capital letters), each field must be stated once, no transaction ID may hold `:restated:`, and each time must be written in full, leading zeros included | Leave the file as it is, never edit it by hand, and tell the developer (the note above this table; do not restore the server for it) |
| `ti-flex@<instance>` failed: "the secrets file ... does not hold exactly one filled-in TI_IBKR_FLEX_TOKEN line" (or `TI_IBKR_FLEX_QUERY_ID`, or the account's line; the message names the file, which for an IRA is its account file), or "the account file ... holds no TI_IBKR_FLEX_TOKEN line" | Refused before anything is asked of IBKR | Fill the line in (above, "What you set up once"), or turn the reader's timer off until you have: `sudo systemctl disable --now ti-flex@<instance>.timer` |
| `ti-flex@<instance>` failed; its status file says **transfer N ... is after the first run's approval, but no close snapshot is committed yet** | Set aside: the equity before it cannot be known until the first close snapshot. Nothing written | Nothing: the first reading after the first close snapshot writes it. If it persists past that close, check the engine and the adapter ran the close |
| `ti-flex@<instance>` failed and its status file says the transfer **is in** another currency, is **of nothing**, **requires finite equity above zero before and after**, or **has a transaction ID holding ':restated:'** | The engine cannot apply the movement. The reader writes no transfers from that statement and still reads the costs | Check the transfer in IBKR's activity statement and tell the developer |
| `ti-flex@<instance>` failed and its status file says the reader cannot use the snapshot's **net liquidation**, calculate the **equity before transfer N** or record the equity or **amount of transfer N** exactly | The reader leaves the cash ledger and its coverage unchanged. It still reads the costs | Check the named transfer in IBKR's activity statement and tell the developer which figure the reader refused. Leave the ledger unchanged |
| `ti-flex@<instance>` failed; its status file says **the account snapshot ... is at version N, which this reader does not read** | Refused rather than read as if no snapshot were there, which would misdate every transfer. Nothing written | Tell the developer: the reader must be updated with the adapter |
| `ti-flex@<instance>` failed; its status file says **the chain of runs ... ends without a first run's approval stating the starting book** | Refused: without the starting book's time the reader cannot tell a transfer in the first book from one after it | Tell the developer; check `run.env` names the account's current run |
| `ti-flex@<instance>` failed; its status file says a log **holds its Run approval ... not as its second record straight after its configuration** | Refused: the reader walks the whole chain of runs to the first run, and that log's approval is not the one the engine applied, so it names no earlier run (ADR 0027, amended 2026-10-17). Nothing is written to the cash ledger, and every reading is refused the same way while the log is in the chain, even when the adapter itself starts | Keep the log unchanged and stop for a person ([IBKR adapter](ibkr-adapter.md#every-stop-and-the-command-that-settles-it)) |
| `ti-flex@<instance>` failed; its status file says `"state": "coverage-gap"`: **the Flex statement starts on D2, but the last reading covered up to D1** (and names the day the next statement must start on or before, the day after D1) | Nothing written, and the kept days not moved on: a transfer between D1 and D2 would otherwise be lost. Every later reading stops the same way until a statement reaches back | In Client Portal, set the Flex query's period to reach back to the day it names (a custom date range, or *Last 365 Calendar Days*), run `sudo systemctl start ti-flex@<instance>` and check it read; then set the period back to *Last 30 Calendar Days*. A transfer already in the ledger is never written twice |
| The costs or dividends status says `"state": "coverage-gap"` | The statement **starts too late** to cover the first unread day or **ends too early** to be current. Discarded postings can move the required start earlier even on this reading | If it **starts too late**, move the start to or before the date that ledger's reason names. If it **ends too early**, extend the end through the latest session named or the session before it. Keep the start early enough for each affected ledger. Check any refused transaction in IBKR's activity statement and tell the developer (see "Coverage after a refusal") |
| `ti-flex@<instance>` failed; its status file says `"state": "coverage-gap"`: **the Flex statement starts on D2, but no earlier reading is kept ... and the first run was approved on D1** | The first reading (or the first after the coverage file was lost) starts after the approval day, so a transfer between D1 and D2 would be in no statement. Nothing written, no coverage kept | In Client Portal, set the Flex query's period to a custom date range starting on D1 and ending today, run `sudo systemctl start ti-flex@<instance>` and check it read; then set the period back to *Last 30 Calendar Days*. The same steps serve when the coverage file was lost; a custom period reaches back 365 days at most (IBKR's documentation, unverified), so if the approval day is further back than that, tell the developer. Turning the reader on no later than 29 days after the first run's approval day avoids this |
| `ti-flex@<instance>` failed; its status file says `"state": "coverage-gap"`: **the Flex statement ends on D1, but a current one ends on D2 or the session before** (the period was left as a custom range, or is not Last 30 Calendar Days) | Nothing written, the coverage file not moved on: transfers after D1 are in no statement, and every later reading would return the same window. D2 is the last NYSE session before the reading's New York day; a statement ending on D2, the session before it, or yesterday's date is read, so a weekend or a market holiday never trips it | In Client Portal, check the Flex query's period and set it back to *Last 30 Calendar Days*, run `sudo systemctl start ti-flex@<instance>` and check it read. If the period already is Last 30 Calendar Days (IBKR ended it earlier than expected after several closed days), the next reading clears it; tell the developer if it repeats |
| `ti-flex@<instance>` failed; its status file says `"state": "ambiguous-transfer"`: **the first run was approved at T, after that session's close, and IBKR dates transfer N of AMOUNT by that day alone** | IBKR gives no time for the transfer, and you approved after the day's close, so the reader cannot tell whether the book you stated holds it. Nothing written, the account number never shown; every reading stops the same way until you decide. Trading is unaffected | Check in IBKR's activity when the transfer reached the account against when you read the book. Then record it, once: `sudo -u ti-trader env -C /opt/trend-investing/adapter /opt/trend-investing/adapter-venv/bin/python3 -m adapter.ibkr flex --ledger /var/lib/trend-investing/flex/<instance>/cash-movements.jsonl --resolve N=in-first-book` if the book you read already held it, or `--resolve N=after-approval` if it came after; then `sudo systemctl start ti-flex@<instance>` and check it read. The decision is kept in `cash-movements.jsonl.resolutions.json` and never changed (a second, different `--resolve` for the same transfer is refused). `--resolve` also refuses a transfer already in the ledger ("already journalled as ...") and any transfer the last reading did not name as ambiguous, saying what the reader is waiting on; and if a reading is running it waits up to 10 seconds, then says "a reading is running, try again in a few minutes" (try again once it has finished). If IBKR later dates the transfer otherwise than when you decided, and that contradicts your decision, the reader is set aside ("was recorded by the owner as ..., but IBKR now dates it ..."): tell the developer. Avoid it: move no money on the day you approve a first run |
| `ti-flex@<instance>` failed; its status file says **the snapshot as of ... is in a year the NYSE calendar does not hold** (or the first run's approval is), or **the reading's day, D, is in a year the NYSE calendar does not hold** (D as `yyyymmdd`) | Refused rather than guess whether the snapshot is a session's close, or whether the statement is current. Nothing written. The snapshot case: from the first close snapshot past the calendar's last year (2030), every reading that has a new transfer is refused this way. The reading's-day case: the reader looks up the last session before its own day, so from 2 January 2031 every reading is refused this way, whether or not it has a new transfer. Until the calendar is extended; the market-data job stops at the same year | Tell the developer to extend `adapter/marketdata/nyse_calendar.py` (checked against NYSE's published holidays and early closes) and install the new build; the next reading then writes the transfers, none lost while they are within the query's window (or a custom-period reading reaches back) |
| `ti-flex@<instance>` failed; its status file says **the resolutions file ... is not as this reader writes it** or **is not UTF-8 text** | Refused: your recorded decisions on ambiguous transfers are not known | Never edit the file by hand, and do not restore the server for it (the note above this table). `--resolve` is refused while the damaged file is there, and after that until a reading names the transfer. So: (1) move the file aside, unedited: `sudo mv /var/lib/trend-investing/flex/<instance>/cash-movements.jsonl.resolutions.json{,.damaged}`; (2) `sudo systemctl start ti-flex@<instance>`. If it read, no decision is needed now. If it says `ambiguous-transfer`, (3) record each transfer it names with `--resolve` (that row, above), on the same side as before: the earlier decision is no longer there to refuse a different one; (4) start the reader again and check it read. A decision is not recovered, and `--resolve` refuses it, for a transfer already in the ledger (it needs none) or one no longer in the statement's period. The second is asked for again only if a later reading reaches back to it, for example with a custom period. If step 2 says `coverage-gap` instead, follow that row first |
| `ti-flex@<instance>` failed; its status file says the Flex statement **does not state its period** | Refused: without its first and last day the reader cannot check that no day was skipped | Keep the query's date format at the default (`yyyyMMdd`); tell the developer if it is |
| `ti-flex@<instance>` failed and a status file says **the coverage file ... cannot be read**, **is not UTF-8 text** or **is not as this reader writes it** | The reader cannot tell which days were covered. It leaves cash coverage in place. For costs or dividends it removes the affected coverage file and sets that step aside | Leave the cash coverage file unchanged and tell the developer. Never edit a coverage file or restore the server for it. After removal, the next statement must reach back to the first run's approval day. Any hold earlier than that day is lost. If removal failed, stop and tell the developer. See "Coverage after a refusal" |
| A ledger record has a `note` that a later (or earlier) transfer in the same interval was written first; the status file's `out_of_order` is above 0 | Information only: the transfer reached IBKR's report a day late. It is written, with the right figure; the record written before it keeps an `equity_before` that leaves this transfer out, and is not rewritten | Nothing; keep it in mind when reading that record's `equity_before` |
| The reader's log says "transfer N is dated by day alone on the first run's approval day" | Information only: the approval came before that day's close, so it is written as after the approval (above, "The first book"); counted in `date_only_on_approval_day` | Check the transfer was made after you read the book in IBKR; if it was before, tell the developer |
| `ti-flex@<instance>` failed; the cash status file says `"state": "read"` but the costs status file (`costs.jsonl.status.json`) says `"set-aside"` or `"coverage-gap"`: **cost N is stated as … which is not a cost this reader can write**, **the costs status cannot be written** (in the unit's log), **the costs ledger ... line N is not a cost as this reader writes it** (or the ledger cannot be read, is not UTF-8 text or does not end with a whole line), or the first costs reading **starts after the first run's approval day** | The costs alone are set aside: the deposits and withdrawals are still written and the cash status is "read". The cash check after the close still runs when a cost is refused. A new cost is missing from the check. For a refused correction, the last accepted amount keeps counting until a valid correction is recorded. A **damaged costs ledger** (a line not as written, not UTF-8 text, or no whole last line) fails that check until it is put back: the reading is stamped at the time it was read, not the close, and the reason it gives is "the Flex ledger cannot be read, so the cash since the previous close cannot be checked: the costs ledger ...". No new cost is written; the daily summary's costs line says "costs incomplete" | For a refused amount, check the cost in IBKR's activity statement and tell the developer (see "Amounts are kept exact"). A cost whose transaction ID contains `restated` (the reason says so): tell the developer; the reader refuses it before writing, on every reading while it is in the statement (a new cost dated before the approval day is never written, so it is listed in the log as before the approval day instead; a correction of a recorded cost is refused whatever its day). If the engine refuses the whole costs ledger for a line an earlier build wrote with such an ID: leave the file as it is and tell the developer. (A restatement the reader can write exactly, including one to zero, sets nothing aside; it is recorded, said in the unit's log and counted in the daily costs text.) A costs status that cannot be written: check the folder `/var/lib/trend-investing/flex/<instance>/` is writable by the unit and that `costs.jsonl.status.json` is a file, then `sudo systemctl start ti-flex@<instance>`. If the costs ledger is damaged or unreadable, leave it unchanged and tell the developer (do not restore the server for it). If the status says **coverage kept**, the next costs reading must reach back to the earlier day it names. After **coverage removed**, reach back to the first run's approval day. If removal failed, stop and tell the developer. See "Coverage after a refusal". A first reading that does not reach back: set the Flex query's period to a custom range from the approval day, `sudo systemctl start ti-flex@<instance>`, then set it back, as for the cash coverage gap above |
| `ti-flex@<instance>` failed, run with `--dividends` (off on the server today); the dividends status file (`dividends.jsonl.status.json`) says `"set-aside"` or `"coverage-gap"`: **dividend or withholding-tax N is stated as … which is not a dividend this reader can write**, **dividend N names no symbol**, **the dividends file ... line N is not a dividend as this reader writes it** (or the file cannot be read, is not UTF-8 text or does not end with a whole line), **no statement was read for the dividends**, or the first dividends reading **starts after the first run's approval day** | No dividend is written. A refusal confined to the dividends step still allows transfers and costs to be recorded. A whole-statement refusal stops all three steps | A row IBKR restates to one that cannot be written (no symbol, or an amount too large to record): if it is restated to no symbol, first check that the saved query still exports **Symbol** in its Cash Transactions fields ("What you set up once", step 1), the likeliest cause; if it did not, add it back and run `sudo systemctl start ti-flex@<instance>`. Otherwise check the transaction in IBKR's activity statement by its ID; tell the developer. Any refused row can lead to a coverage gap (see "Coverage after a refusal"). A transaction ID holding `:restated:`: tell the developer. A dividend with no symbol: add **Symbol** to the saved query's Cash Transactions fields ("What you set up once", step 1), then `sudo systemctl start ti-flex@<instance>`; the statement must reach back to the first uncovered day. If **Symbol** is already exported in the query and the dividend still names no symbol, tell the developer: the reading refuses it on every run. If the dividends file is damaged or unreadable, leave it unchanged and tell the developer (do not restore the server for it). If the status says **coverage kept**, the next dividends reading must reach back to the earlier day it names. After **coverage removed**, reach back to the first run's approval day. If removal failed, stop and tell the developer. See "Coverage after a refusal". No statement: fix the cash reading first (its own row above). A first reading that does not reach back (the switch turned on more than 29 days after the approval day, or the dividends set aside for longer than the statement's window): set the Flex query's period to a custom range from the day it names, `sudo systemctl start ti-flex@<instance>`, then set it back, as for the cash coverage gap above |
| `ti-flex@<instance>` failed, but the cash and costs status files both say `"read"` | The executions proof alone was set aside: the trades query was refused, or its statement is not one the reader can use (above, "Only a Trade Confirmation query can prove the evening"). Deposits, withdrawals and costs are recorded. The morning delivery waits for a later firing until 9:00, then withholds its session | `sudo cat /var/lib/trend-investing/flex/<instance>/executions.json` says why, if its `checked_at` is this reading's. If the file is missing or older, the proof could not be written: `journalctl -u ti-flex@<instance>` says `the executions proof cannot be written` and why. If the file says the query was rejected, check `TI_IBKR_FLEX_TRADES_QUERY_ID`. Then, before 9:00, `sudo systemctl start ti-flex@<instance>` |
| The status file says `"state": "running"` with a `checked_at` more than 90 minutes old | The reading was stopped part way (above, "The status file"); the ledger is as it was | Read `journalctl -u ti-flex@<instance>`; the next firing reads again |
| The status file's `unknown_types` is not `{}` | Information only: those rows are read but not classified, so not written | Tell the developer the type's name, so the reader can learn it |
| The reader's log says "transfer N not written: ... before the first run's approval" | Information only: that transfer is already in the starting book you stated; the status file counts it (`in_first_book`) | Nothing |
| A fill stamped in the same second as the morning read | It counts as after the read. If IBKR's figure includes it, the result is a difference and the account goes Degraded on that instrument: the safe side. | Check the fill at IBKR, then recover as for any difference. |
| A trade during a session that the engine did not place (one you made by hand in IBKR, or another program's), a fill report the engine was never given, or a journalled fill IBKR does not show. Alert: `<account>: reconciliation unexplained (close-snapshot:<snapshot ID>)` | The session's close snapshot holds shares that the book and the fills journalled since it do not explain. The engine records the check (`risk.reconciliation.result`, its input the snapshot) and the account goes **Degraded** on that stock: no buys, the stock frozen, the snapshot still taken as the book the next decision sizes from. A delisting, merger or symbol change journalled since the book cannot be applied, so the check is unverifiable and the account goes **Halted**, as for any unverifiable reconciliation. If the delivery's reconciliation from the same reading already reported the same holdings, and no fill or corporate action is dated between the reconciliation's reading and the snapshot's (whichever came first), nothing more is sent: you get that reconciliation's alert instead. If the adapter starts or reconnects later the same day, it also finds the trade among IBKR's and stops (top of this page). The same difference, with the same shares, is not reported again after a fill of another stock; once a later reconciliation finds the stock matched, the same difference recurring is reported anew. A Halt is sent unless the account is already Halted for the same change. Nothing is recorded for a snapshot the fills explain. | Find the trade in IBKR's trade log for the session. If the adapter stopped too, follow its row in [the IBKR adapter](ibkr-adapter.md), "What can go wrong". Then follow `docs/runbooks/reconciliation.md`, "Recover", as for any unexplained difference: a fresh run whose approval clears the incident, or carries it in force. Halted: recover as `docs/runbooks/halted-account.md`, "Recover", says: after a session ends with none of the program's orders working, reconcile against IBKR, stop the adapter, then the engine, and start a fresh run whose approval clears the incident (`-clear-incident`). Start the adapter again only once the fresh run's engine is running. Stating the book (`-positions`) is only for a run's first reading that was not the book. |
| A difference that arises while the market is open and remains in the close snapshot | Found at that session's close, by the delivery's reconciliation or the close-snapshot check (above), not when it happens: the after-fill and pre-order reconciliations are not built. A difference reversed before the close, such as a holding-neutral trade, is not seen by either check. | Compare IBKR with the journal yourself when anything looks wrong during the day. |

## What is not built yet

- The reconciliations ADR 0019 also asks for after every fill, before every
  order and on a timer (the start, reconnect and daily-delivery ones are
  sent, and every close snapshot is checked); until they exist, a difference
  that arises during a session (a lost fill report among them) is found only
  at that session's close. Also the joint account's cash on the server (the
  engine compares it; the adapter is not switched to it, "The joint account's
  cash"); matching each cash
  activity to IBKR's activity rows rather than comparing one net total. These
  are tracked as follow-up issues.
- The check of open orders. The comparison itself is written
  (`internal/reconcile`, ADR 0019) but **nothing runs it**: the engine does not
  call it, so it sends no alert and changes no engine state. Given the orders
  the journal has working and IBKR's open orders, it names the stock of each
  order that is unknown, missing (cancelled, expired or lost with nothing
  recorded) or changed, and marks **CONTAINMENT REQUIRED** where the working
  sells exceed the shares held. For each stock, every sell row IBKR lists with
  shares still to fill counts toward that total, even one listed twice (the safe side; the duplicate also makes the reading
  unverifiable). When the holdings could not be read, the reading is
  unverifiable and only working sells too large to state at all are marked
  CONTAINMENT REQUIRED, saying the holding was not read. A cancel, an expiry, a fill or your own
  clearance of a rebalance explains the change when the journal recorded it
  before the reading; that is judged by when IBKR's list was truly read, not
  by the close the reading stands for. A report that arrives in the same
  second as the reading, just after it, can give a false difference: the safe
  side. A fill after your clearance, or IBKR's first word on an order cleared
  before it had any, is a difference on that stock. Orders IBKR could not supply, or supplied
  in part, count as unverifiable, never as "no orders". Before it can run, the
  adapter has to report more of each order than it does today: its type, its
  limit and stop prices, how long it stays in force, and how much has filled
  and is left.
- Built: the engine's reconciliation, the daily summary and the dashboard all
  read the ledger's deposits and withdrawals (see the sections above).
  A reading the Flex reader sets aside pages you once, as a failed unit (above,
  "When it cannot read"), and a trading morning with no reading begun pages
  once from the reporter (above, "When no reading ran"; built, not yet
  installed on the server). Not built: a
  reminder while it stays broken. Built since: the reader records the commissions, fees and
  broker interest it parses in the costs ledger, and the reporter and the
  dashboard total them (alerts and dashboard chapter, "Costs"). That narrows
  what the cash-drift bound has to allow for, since a fee or an interest
  posting is now a recorded posting rather than an unknown one; the bound
  itself is unchanged. Built since, switched off: the dividends file
  (above, "The dividends file"), and the engine's decoder for it, not
  connected. Still not read by the engine: the dividends
  and withholding tax, so a dividend is still a cash difference until an
  engine that reads the dividends file is installed and the switch is on.
  As of December 2026 the readers of the joint account and the Traditional
  IRA are on, by the status table in the [manual's front page](README.md).
  The Roth IRA's, on hold, runs only once that account's engine runs (its `run.env`)
  and you fill in its account file.
