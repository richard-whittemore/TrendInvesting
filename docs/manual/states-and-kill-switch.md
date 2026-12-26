# Degraded, Halted and the kill switch

## What this chapter covers

The target-weight engine (Boost in the joint margin account, Momentum in the
Traditional IRA; the Roth IRA is on hold) checks every order it plans against
hard limits before anything can be sent. Those checks live outside the
strategy, in the risk gate. When something goes wrong, the gate moves the
account out of **Normal** into **Degraded** or **Halted**. Separately, you
can turn on the **kill switch** yourself.

This chapter says what each of these does, what still happens while they are
on, the one sale back to 98% that the margin account still makes, and what can
go wrong. The rules come from ADR 0019 (amended 2026-09-24, 2026-10-15,
2026-10-16, 2026-10-17 and 2026-12-15) and ADR 0026, points 3 to 6.

**In short.**

- **Normal**: every order that passes the limits goes.
- **Degraded**: something went wrong on named instruments (an order broke a
  limit, or the check against IBKR found a difference it could not explain).
  No buys at all, nothing on those instruments; sells elsewhere still go.
- **Halted**: something the program cannot contain. Nothing goes.
- **Kill switch**: your own "stop". Nothing goes, but the state does not
  change, and turning it off puts things back.
- In every one of these, the joint margin account may still make **one sale
  back to 98% invested**. Halting the account or turning the switch on does
  not itself sell anything: the sale goes when Boost's own exit comes due and
  is refused, or when the margin alarm turns urgent. Until then a borrowed
  account stays borrowed. If that sale cannot be made safely, it is
  *withheld* and you may have to sell by hand: first stop the adapter, then
  the engine, as "Selling by hand safely" says, since the kill switch does
  not stop that sale.
- Only you bring an account back to Normal, through the [halted-account
  runbook](../runbooks/halted-account.md) and a fresh run you approve.

What is built today: the gate, the states, the kill switch input, the
margin-cushion alarm and the sale, all recorded in the journal and replayed
byte for byte, and the way you switch the kill switch on and off from the
server: `operator kill-switch` ([operator](operator.md)), run as `ti-operator`; the provisioner creates its inbox and the engine's service file passes it.

The reporter alerts you when a state changes, and repeats that alert every
30 minutes until you acknowledge it. It also alerts each change of the margin
alarm's level, each step of the sale back to 98% (release, each fill, and IBKR
ending it unfilled), and a withheld sale you must make by hand; the daily
summary lists every withheld sale, lapses included. On the server it checks
every 5 minutes, around the clock, seven days a week, so these reach you
within 5 minutes, overnight and at weekends too
([alerts-and-dashboard](alerts-and-dashboard.md), "When the reporter runs").
Words like *net liquidation* (the account's value if everything were sold
today), *mark* (the latest recorded price) and *Excess Liquidity* (IBKR's
cushion before it would sell for you) are in the [glossary](glossary.md).

## The three states

| State | What causes it | What still goes | What stops |
| --- | --- | --- | --- |
| **Normal** | the starting state | every order that passes the limits | orders that break a limit |
| **Degraded** | an order broke a limit (too large, outside the price band, no mark, too much exposure, a sell larger than the broker's holding; an IRA's buy with no mark is the exception, withheld alone), or the reconciliation (after a close, at a start and at a reconnect) found a difference no journalled event explains ([reconciliation](reconciliation.md)) | sells on instruments the problem does not name, sized from the broker's latest holding | every buy; every order on a named instrument |
| **Halted** | something the gate cannot contain, such as an order that names no recorded decision, which means a defect in the order path, or a reconciliation whose evidence could not be compared | only the one sale back to 98% (below) | every other order |

Each move out of Normal is written to the journal as a
`strategy.engine.state` record. It says which state, why, and for Degraded
which instruments are frozen (the *scope*). A reconciliation's scope can also
name the account's cash (`total-cash`) when only the cash differs: then no
instrument is frozen, every buy is refused and sells carry on. A second breach
on another instrument widens the scope; it never narrows. A scope can also
name an order (an unknown order, or a cancelled stop): an order freezes its
instrument, and sells of the others go on. The record says which instrument
each order is on (`scope_order_instruments`, `strategy.engine.state` schema
version 3, written when the scope names an order; a record naming none is
still version 2). When it cannot say, for an order this program has no
record of, or when it says `orders_unknown` (an incident carried from an
approval too old to name its orders, [restart](restart.md)), every
instrument is frozen until the incident is cleared. Nothing in the program
puts an order in a scope today. Degraded can become Halted.
Halted never becomes Degraded again.

**A pending cash read is not a state.** When an IRA's reconciliation finds
only its cash different, on a day the Flex reader has not yet read (a deposit
or withdrawal you made that day, which the reader records the next weekday
morning, from 5:30 a.m., once IBKR's statement shows it), the
account stays in the state it is in; you get one reconciliation alert,
`<account>: reconciliation pending-cash-read (<id>)`. With more cash than the
book (a deposit), buys carry on, sized without the new cash until the
reader's record explains it. With less (a withdrawal), every buy waits,
refused `pending-cash-decrease`, until it is settled (the first refused buy
pages once; the rest are recorded only); sells and exits go on,
as while Degraded, but nothing else of Degraded applies. It becomes Degraded on
cash only if the reader's record does not explain it once the reader has read
that day, or after more than two sessions, whichever comes first: it never
waits longer ([reconciliation](reconciliation.md), "A deposit or withdrawal
you make").

**Leaving Degraded or Halted is never automatic.** A later clean check does
not bring the account back to Normal. Only you can, by recovery. A fresh run
starts only after you record an approval (`operator.run.approved`, decided
2026-10-17).

**A crash does not clear the state.** After a crash, the engine replays its
durable log (ADR 0027) and comes back in the same state, scope and incident.
It sends nothing it already sent.

### Sells that keep going while Degraded

A *risk-reducing* sell moves the account toward 98% invested or lower and is
no larger than what the broker says you hold, minus every sell already
working. It is exempt from the order count, the order-size limit and the price
band. One late price mark cannot block Boost's exit. While Degraded, these are
the only orders that go, and only on instruments the problem does not name. A
Degraded sell needs a broker snapshot to size from. Without one it is refused
(`broker-holding`). A sell larger than the broker's holding is refused, not cut
down, and the instrument is added to the scope.

The same holds when IBKR has rejected two of Boost's orders in a row: the
program stops its buys until you start a fresh run, but Boost's exit and
the sale back to 98% still go, and an exit IBKR rejects is planned and sent
again at each decided close while it is due. So a check of IBKR's open
orders that finds none working is not enough: the next close may send the
exit again, sized without a hand sale IBKR has not yet listed. Sell by
hand only as this chapter's hand-sale rule says (below, and the failed-sale
bullet): first stop the adapter, then the engine (`sudo systemctl stop
ti-adapter-boost`, then `sudo systemctl stop ti-engine@boost`; the kill
switch is not enough), cancel
every open SPY order in IBKR's app, confirm in IBKR's app that none is open
and that no `working`, `pending` or `cancel-pending` sell remains, and only
then sell, starting again only as a fresh run
([boost](boost.md#a-refused-or-unfilled-order-is-planned-again-re-plan)).

## The kill switch

**If orders must stop now, [stop the adapter first](engine.md#your-instructions-while-it-runs).**
The switch can wait in the inbox and cannot recall an order already released.

Each account has its own switch. Run the whole block for the account
you want to stop. To engage both switches, run both blocks. Each reads
`account_id` from the installed configuration as `ti-trader` and writes
the instruction as `ti-operator`. On paper the ID begins `DU`. The instance
name picks the file and the inbox. A failed read stops the command.

**Boost**

```sh
instance=boost
account=$(sudo -u ti-trader python3 -I -c '
import json, sys
a = json.load(open(sys.argv[1]))["account_id"]
if not a or a != a.strip(): sys.exit("invalid account_id")
print(a)' "/etc/trend-investing/engines/$instance.config") &&
sudo -u ti-operator operator kill-switch -inbox "/var/lib/trend-investing/engines/$instance/operator" \
  -account "$account" -state engaged -by owner -detail "emergency stop"
```

**Traditional IRA**

```sh
instance=trad-ira
account=$(sudo -u ti-trader python3 -I -c '
import json, sys
a = json.load(open(sys.argv[1]))["account_id"]
if not a or a != a.strip(): sys.exit("invalid account_id")
print(a)' "/etc/trend-investing/engines/$instance.config") &&
sudo -u ti-operator operator kill-switch -inbox "/var/lib/trend-investing/engines/$instance/operator" \
  -account "$account" -state engaged -by owner -detail "emergency stop"
```

To release the switch, run that account's block with `-state released` and
give the reason. The engine reads it before the next input from the adapter.
Until then it waits in the inbox. A switch for another account or one dated
earlier than the last switch accepted is journalled with no effect.

**[Check acceptance](operator.md#checking-the-switch)** after either command.
A `.delivered` marker alone proves only that the engine recorded the input.
If you cannot confirm the switch, **stop the adapter first, then the engine**.
Check and cancel working orders in IBKR's own app and confirm none remain
([steps below](#selling-by-hand-safely), including the IRA's units).

Only `ti-operator` can write the instruction. The engine and the units that read data from
outside run as `ti-trader`, which cannot write the inbox, so a switch in the
log is yours ([operator](operator.md), "Who can write an instruction"). While
it is on:

- every order is refused (`kill-switch`), routine sells and the IRAs'
  included;
- the margin account's one sale back to 98% still goes, when Boost's exit
  comes due and is refused or the margin alarm turns urgent, so the switch
  never blocks the sale that ends the borrowing;
- the engine state does not change. Turning the switch off puts things back
  as they were. Turning it on twice is still one engagement.
- A Boost order refused while the switch was on is planned again at the
  next decision, after the next close: Boost orders the difference between
  what the account holds and its target, even though the target has not
  changed. So if the switch refused the first buy to 98%, the account buys
  at the first close after you turn the switch off that decides (a withheld
  close waits), while the account is Normal; while the switch stays on,
  each close is refused again, but only the engagement's first refusal
  sends you an alert. If the refused order was a sell, a later engagement
  may send one more small sale back to 98% for the share or two left over.
  A run restarted from the last decision of an earlier run picks the
  re-plan up from that decision. This holds for any refusal that leaves the engine
  Normal, a too-old IBKR snapshot included; a refusal while Degraded or
  Halted follows those states' rules below (owner's decision, 2026-10-18).
  An IRA does not plan a refused order again that month: it plans
  afresh at its next decision, the next month-end. So a switch left on over a
  month-end costs the IRA that month's trades.
- A fresh run starts with the switch off. `operator approve` warns you when
  the previous run ended with it on, so you can record it again.

Each input must say `engaged` true or false. An input that leaves it out, or
sets it to null, is rejected rather than read as "off", so a malformed input
can never turn the switch off.

The kill switch stops the engine releasing new orders. It does not recall an
order the engine released before it: one still waiting in the adapter is still
sent. To stop that too, stop the adapter. To cancel orders already at the
broker, cancel them in IBKR's own app. Stopping the Gateway is not a
cancel: it only delays an order the engine has released, which goes out once
the Gateway is back the same day, more than 5 minutes before that session's close (from then on the
adapter retires the order: [order lifecycle](order-lifecycle.md), "An order IBKR can never accept"). Nor does the switch stop the margin
account's sale back to 98%: that sale goes through it, and while the switch
is on, a Boost exit it refuses fires that sale. So before you sell by hand,
follow "Selling by hand safely" below, not the kill switch alone.

## The one sale back to 98%

Boost borrows to hold 147% of the account in SPY while its boost is on (98%
x 1.5, its own target: [boost](boost.md)); 150% is the separate hard limit no
buy may exceed. If the account is
stuck in a state that refuses Boost's exit, it would stay borrowed. So the
margin account gets one sale that brings it back to the unlevered weight, the
configured invested fraction of 98%, and never below.

**When it fires**, in the margin account only, never in an IRA:

- Boost's exit is refused because the account is Halted, Degraded on SPY, or
  under the kill switch; or
- the margin-cushion alarm turns urgent (below).

**How it is sized.** From one IBKR snapshot read together: your holding, net
liquidation, the mark and every open order. It keeps
ceil(0.98 × net liquidation ÷ mark) shares. It sells the smallest of three
amounts: what reaches 98%; your holding minus every working sell (so it never
sells more than that snapshot shows); and that minus the shares to keep (so,
together with a sell of ours still working that IBKR does not list yet, or
beside the margin alarm's own sale, it never takes you below 98%).
"Every working sell" is every sell the program counts as still being sold,
by the rule below, not only the ones that IBKR snapshot lists: a sell it
released a moment ago that IBKR does not list yet still counts.
Boost's own exit is sized from the account snapshot, and is reduced the same
way, so an urgent sale and the exit in one session never sell the same shares
twice. Which sells count is set by one rule, below.
Worked example (ADR 0019): 147 SPY, $4,700 borrowed, mark $90, so net
liquidation is $8,530. It keeps 93 shares and sells 54.

**Which sells count: one rule.** Every sell is sized from a snapshot of
your holding, net of the shares already being sold that the snapshot cannot
show: the shares sold since it was taken, and the shares that may still
sell. The program works that out with one rule, from everything recorded,
in whatever order it arrived:

1. It looks at every snapshot that read your holding: each account
   snapshot, and each IBKR snapshot that read both your positions and your
   open orders.
2. For each, it adds up the most that can still be sold after it was taken:
   - for each sell the program sent, the shares sent minus the shares known
     filled by then, or nothing once a cancellation or refusal report has
     ended it in an earlier second, unless IBKR shows more still working
     as described below;
   - for each sell IBKR lists that the program did not send (a sale you
     placed by hand), what IBKR's latest listing before that snapshot says
     remains, or nothing once IBKR no longer lists it. A snapshot is passed
     over when IBKR lists a hand sale after it that its latest listing did
     not, or lists one with more remaining than the listing before (you
     raised its size): what that sale sold since cannot be known from it.
3. That snapshot's holding minus that sum is a floor: once every working
   sell has filled, you will still hold at least that much. The program
   takes the highest of these floors, never below zero.
4. What a snapshot cannot show is its holding minus that floor. Boost's exit
   is sized from the account snapshot net of it; the sale back to 98% and
   the broker-holding check from the IBKR snapshot net of it.

A sell's shares *known filled* by a snapshot are the most of two things:
its fill reports stamped before the snapshot's second; or what an IBKR
listing at or before it showed (the shares sent minus the quantity IBKR
said remains), plus the fills reported in the seconds between that
listing's second and the snapshot's.

For example, two sells are working, A for 60 and B for 40 of 100. An
account snapshot shows 70, and B's fill report for 30 arrives after it. The
snapshot before the fills gives a floor of 100 - 100 = 0; the one showing
70 gives 70 - (60 + 10) = 0. So 70 shares (A's 60 and B's 10) are still
being sold against the 70, never 40.

**When IBKR shows more still working** (rules version 1.45.0 on). Say
you hold 100 shares and the program sent a sell for 10. If IBKR now lists
30 left on that order, only 70 are free. The same rule applies if IBKR
shows more than the original order or an earlier listing would leave after
reported fills, or lists the sell in a later second after reporting it
cancelled or invalid.

For that stock the program passes over snapshots that could not see the
change. It uses the latest listing each remaining snapshot could see and
subtracts only fills in the seconds strictly between the listing and the
snapshot. If no snapshot read the holding and could see the change, no
shares are free. An earlier cancellation or refusal counts again once a
later IBKR snapshot reads the open orders and no longer lists the sell.
So do fill reports that add up to everything the program sent: IBKR's list
can lag a fill, and such a sell stops counting once a later list leaves it
out. An unreadable list settles nothing. A cancellation reported in the
listing's own second or later ends the sell at once, as before.

**After a restart** the program knows only the listings of the new run. Until
its first IBKR snapshot that can read the open orders, a sell carried over
from the old run counts at what was sent less its reported fills, or at
nothing if it was recorded as ended, even if the old run had seen IBKR list
more (ADR 0026, point 5). Once such a snapshot lists more, the rule above
applies again.

What follows from the rule:

- A fill learned in more than one way is counted once. Nothing is added up
  from separate sources: every share sold between two snapshots is in the
  difference between their holdings, whoever sold it. If the account
  snapshot already showed the 54 shares of the sale sold (147 down to 93),
  the IBKR snapshot and the fill report that follow add nothing, and the
  next exit is not cut down by them a second time.
- A drop in your holding is put down to no sale in particular. Say IBKR
  lists a hand sale of 30, the program sends a sell of 60 against 100, and
  the account snapshot shows 60. Whether yours or the program's sold the 40,
  you will hold 100 - 30 - 60 = 10 once both fill, so 50 of the 60 are
  still being sold.
- A snapshot shows only the fills that had happened when it was taken.
  Fill reports arrive as the fills happen, but snapshots are taken on a
  schedule, so a fill report can be recorded before a snapshot taken a
  moment before the fill. If the urgent sale of 54 fills at 16:00:02 and
  its report is recorded before an account snapshot taken at 16:00:00 that
  still shows 147, the 54 still count as being sold against that snapshot;
  otherwise the session's exit could sell another 54 and leave 39 of 147.
- A fill or a cancellation in the same second as a snapshot is assumed to
  have come after it. IBKR stamps fills to the whole second, and a snapshot
  has no IBKR time of its own, so a fill stamped 16:00:02 may have happened
  just after a snapshot stamped 16:00:02 read your holding. Against that
  snapshot, the 54 still count as being sold; a fill stamped 16:00:01 is one
  it shows. Snapshots stamped in the same second are each taken alone:
  neither is credited with a fill or a listing the other saw, and each one's
  holding gives its own floor. Every snapshot and fill time is a whole
  second; a time with a fraction of a second is refused when it is
  recorded.
- Unless IBKR lists it again in a later second, a cancelled sale stops
  counting once a snapshot taken after the cancellation's second reads
  your holding. Until then, every share it may
  have sold before the cancellation still counts, its fill reported or not,
  because a fill can be reported late and the holding is the only sure
  sign. A sell of 60 of 100 is cancelled at 15:00:02, and an IBKR snapshot
  of 15:00:02 holds 70: the other 30 may have sold after that snapshot's
  read, so they still count against it, and all 60 against an account
  snapshot of 15:00:00 that showed 100. The IBKR snapshot of 15:00:03 shows
  what it finally sold. A fill report stamped after a cancellation (IBKR can
  report a late fill) moves the cancellation's time to that fill's.
- Only a cancellation or refusal report ends a sell. A sell IBKR no longer
  lists, with your holding unchanged, stays counted: it may simply not have
  reached IBKR yet. So an urgent sale of 54 that a snapshot a minute later
  does not list still holds the same session's exit back; otherwise both
  could fill and sell 108 of 147, far below 98%. A sell waiting to be
  cancelled (cancel-pending) may still fill, so it counts in full until the
  cancellation is confirmed.
- One limit is deliberate: a sell is counted until its report arrives, even if
  the holding is later bought back to where it was, because a fall in the
  holding is never assumed to be the program's sale. The error is only ever
  toward selling less, and it clears when IBKR's fill report or the end of
  the order arrives, usually within seconds.
- An IBKR snapshot that cannot read the open orders is not one of the
  snapshots in step 1, and the hand sales are taken from the last IBKR
  snapshot that could read them, never from it. A hand sale IBKR listed
  before it is still counted at its remaining quantity, so its fill is never
  taken as the program's.
- A snapshot taken earlier than one already seen, but recorded after it
  (account and IBKR snapshots each keep their own order), is judged by the
  same rule. An IBKR snapshot from 15:59:55 that still shows 147, recorded
  after the 16:00 account snapshot that showed the 54 sold, still has the
  54 counted as working against its 147, so a sell of 117 is refused rather
  than sold short.
- A sale you make by hand is known to the program only from IBKR's list of
  open orders. One placed after the last IBKR snapshot that could read that
  list is not counted until a snapshot lists it, and if it fills first it
  never is: its shares sold look like fills of the program's working sales,
  so the program can count them as further along than they are and size the
  next exit from shares you have already sold. The same holds for a hand
  sale whose size you raise: the extra shares count from the first IBKR
  listing that shows more remaining than the one before, and if fills
  between two listings outweigh the raise, so IBKR never lists more
  remaining than before, they are never counted. A change to a sell the
  program sent can also go unseen. Do not sell by hand or change a sell
  while a sale of the program's is working or may still
  be decided; if you must, follow "Selling by hand safely" below.

The exit and the broker-holding check use this same rule, so a sell still
working is never sold again, and a sell that was cancelled stops holding the
exit back once a snapshot shows what it sold (ADR 0019, amended 2026-10-15;
ADR 0026, points 2.5 and 4).

**Once per incident.** An incident runs from the first move out of Normal
until recovery. Going from Degraded to Halted is the same incident. Under the
kill switch, it is once per engagement. For the urgent alarm, it is once per
alarm. A sale the adapter never sent and retired (its day was over, or you
retired it because IBKR could never accept it) used nothing up: nothing was
sent, so it is tried again at the next IBKR reading while the exit is still
refused or the alarm still urgent, as a new order with a client order ID of
its own ([order lifecycle](order-lifecycle.md), "An order IBKR can never
accept"). That holds for an urgent-alarm sale made while Halted, Degraded or
under the kill switch too, though it carries the incident's or the
engagement's tag. The new order's ID survives a restart: each decision
records the retired sale and its attempt number, `operator approve`
writes how many of the incident's sales were retired into the fresh run's
approval (`sale_retired_attempts`), and each decision made while the
incident is in force records the count its approval carried, if any, and
whether the sale has been attempted, by an earlier run or this one
(`restored_sale`), whether or not the run was approved, so a run
restarted from any of them, or a later fresh run, never gives an attempt
a retired order's ID, nor attempts again a sale already attempted. The
decision records the sale as it stands once the session's own orders are
done, so a sale its own session fired is recorded as attempted. A sale
the program placed that is still live when the decision is recorded (not
cancelled or expired, and not filled in full) is recorded with its order,
whether or not IBKR has acknowledged it, listed it or filled part of it:
its attempt number, whether IBKR has named it to the program, IBKR's own
ID for it, and every execution so far. A run restarted from that decision
holds it as its own, filled as far as it was: IBKR's next acknowledgement,
listing, fill, cancel or expiry of it is read as in a run that never
restarted, an execution IBKR sends again counts once, only the shares
still unfilled are counted as being sold, and the sale is not tried a
second time while it works. A retirement of it frees the attempt, so the
sale is tried again, only while IBKR has never named it; once IBKR has,
the retirement is refused, as in a run that never restarted. A sale that
had already ended when the decision was recorded (cancelled, expired or
refused by IBKR, part filled or not, or filled in full) is recorded with
its order too, once IBKR has given its own ID for it: how it ended and
when, and every execution so far (rules version 1.25.0). A run restarted
from that decision reads every report IBKR sends on it afterwards as a run
that never restarted would: a late fill after its cancel counts, once; a
fill IBKR sends again, of a part or of a sale filled in full, is
recognised by its execution ID and counts nothing; a later status report
is read. A fill that would take the sale past the shares it released, or
reuse an execution ID for a different trade, is refused by both, with the
same message, and stops the run for you to reconcile. The program reads
such reports on the incident's one sale for as long as the incident stands,
which is the rest of the run, so a decision always carries that one sale.
One case is still refused: a sale that ended before IBKR ever named it by
its own ID (in practice, one filled in full with no acknowledgement or
listing) is recorded as spent, and a restarted run refuses a later report
on it; that stops the run for you to reconcile the account with IBKR. A sale an earlier run released that
the adapter never sent before that run ended is retired for the fresh run
too, though that run's engine can no longer be told: before you approve
the fresh run, `relay.py settle-ended-run` writes the adapter's
settlement of it, and `operator approve -never-sent` reads it, checks it
against the log by the engine's own retirement rule, and states the sale
not attempted, with one more retired (`sale_retired_attempts`) and the
settlement as its evidence (`sale_settlements`); the engine checks it
again before it starts, and the fresh run tries the sale again under the
next attempt's client order ID ([re-delivery](redelivery.md), "An order
an ended run left unsent"). A sale the adapter may have sent (marked about
to be sent, sent or allowed to be sent again, or one IBKR reported on) is
never settled so, and stays attempted. A report from IBKR on the sale that the
engine refused and kept in its log does not free it either: the adapter stops
at that report for you, and the engine refuses the sale's retirement
([order lifecycle](order-lifecycle.md), "After a refused report"). A retirement frees only an attempt the program made in this run or the run
it restarted from: an attempt the approval says an earlier run made stays
attempted.

*Limit.* A decision knows only the attempts made by the time it was
recorded. If the run restarts from a decision made before the incident
began, the restarted run knows nothing of the incident's sale: it refuses
an IBKR reading that would fire that sale until its first bar or session,
and treats the sale as not attempted after that. A decision made during
the incident records its sale, attempted or not, so a restart from one
accepts such a reading. A restart from a decision recorded before the
run's later attempt of the sale does not know that attempt; such a
restart is not used by the production start, which always begins a fresh
run from your `operator approve`, whose approval carries the attempt count
([operator](operator.md)). A restart from a decision reads
that decision before any IBKR reading that would fire the incident's
sale; a reading that arrives first, or after a decision that records no
attempt for that incident, is refused before it changes anything, so the
alarm it would have raised and the sale it would have fired are raised
and fired by the next such reading once the decision has been read.

**When it does not go.** It is *withheld*, and recorded as
`risk.sale.withheld`, when:

- IBKR's values cannot be read (`broker-values-unreadable`); or
- the IBKR snapshot it is decided from lists any working, pending or
  cancel-pending sell of the instrument, whoever placed it, including one
  this program released (marked **CONTAINMENT REQUIRED**,
  `unknown-working-sell`; from Boost rules 1.49.0, before it a sell this
  program released was netted instead; ADR 0019, note of 2026-12-25). This
  is checked before every sizing check, so even with SPY flat or short,
  unmarked, a value not strictly positive, or nothing left to sell, a listed
  sell withholds and spends the one attempt, also when a sale withheld as
  not positive or retired as never sent is decided again; the page names
  the listed shares and asks you to check IBKR and decide by hand. For
  that incident the attempt stays spent across every restart (crash
  resume, recovery fresh run and first run alike), and for that engagement
  while it lasts, and no automatic sale follows for it once the listing
  clears: the way on is yours. A following incident, or a new engagement
  with no incident in force (the switch turned off and on again, or engaged
  after a fresh run, which starts with it off), is a new sale, decided once
  afresh from its own latest snapshot. A sale already sent before a restart
  is not recalled by this. This withholds only an incident's or a
  kill-switch engagement's sale. The margin
  alarm's own sale, with the account Normal (or Degraded on something else)
  and the switch off, still goes, made smaller by the shares that order may
  still sell (ADR 0026, amended 2026-10-17); or
- the latest IBKR snapshot is older, at the trigger, than the configured
  `MaxSnapshotAge` (`stale-broker-snapshot`); or
- the latest IBKR snapshot reports a net liquidation or a mark that is not
  strictly positive (`non-positive-broker-values`): the shares to keep
  would be zero or negative, and the sale could sell into a short; or
- there is nothing to sell, because you are already at or below 98%, the
  sells already working cover the rest, or you hold none (`nothing-to-sell`).

In the first two cases the sale counts as attempted and is never tried again
automatically for that incident or engagement (or, for the first, alarm). The
reporter's urgent "sale withheld, sell by hand" alert (for a listed sell,
"sale withheld, check IBKR before any sale") asks you to act by
hand, and a later automatic sale could duplicate yours. No IBKR snapshot
recorded yet counts as unreadable. In the other three nothing was attempted,
and the engine state does not change. After `nothing-to-sell` the program
does not look again at the next snapshot: the sale is decided again only when
something fires it afresh (Boost's exit refused at a later close, or the
alarm turning urgent again). After the other two, the sale is decided again
at the next IBKR snapshot that is readable and positive, while what fired it
is still in force. An incident's or a kill-switch engagement's sale is also
decided again at the next readable, fresh snapshot that lists a sell of the
instrument, positive or not, which withholds it as `unknown-working-sell`
and spends the attempt (from Boost rules 1.49.0):

- for Boost's exit, until the next decision no longer plans that sell, or
  the account no longer refuses the exit (no longer Halted, Degraded on SPY
  or under the kill switch);
- for the alarm, while it stays urgent. A snapshot with no Excess Liquidity
  reading leaves the alarm where it was, so a later snapshot that can size
  the sale still sends it, even without that reading. A sale withheld as
  `stale-broker-snapshot` also waits for a snapshot **read at or after the
  reading that raised the alarm** (rules version 1.40.0; ADR 0019, amended
  2026-12-15), which can only delay it. Boost's exit does not wait for this.

Otherwise a sale withheld for one of those two reasons lapses, its attempt
unspent, and the program records one more `risk.sale.withheld`, with reason
`lapsed`, so the journal shows it will not be decided again. A lapse is meant
for the daily summary, not an urgent alert, since what needed the sale has
ended. The daily summary lists lapses; `journal-query refusals` does too.
Boost's exit and the alarm can fire the same sale, under the same incident or
engagement. Once either of them plans it, it is not tried again for the other
and never recorded as lapsed; withheld for both, it lapses once, when neither
is still in force. The incident or the engagement only decides the tag,
picked afresh each time. The sale is always sized from the latest snapshot,
never an older one. A snapshot both stale and not positive is withheld as
`stale-broker-snapshot`: freshness is checked first.

A sale withheld for values that are not positive is paged all the same
("sale withheld, sell by hand", once per sale), since nothing sells until a
positive snapshot comes; and a sale the gate refuses as `broker-holding`
spends its attempt and is paged "sale back to 98% refused, sell by hand".
Both pages carry the steps of "Selling by hand safely" below. Where approval
from this history is blocked, both titles end "check IBKR by orderRef first"
in place of "sell by hand", and the pages give no sale step.

**`MaxSnapshotAge`.** Every account's configuration sets it, the IRAs'
included, in minutes, in the execution section
(`execution.max_snapshot_age_minutes`). It has no default: a configuration
without it, with zero or less, or with more than 390 (one regular session,
09:30 to 16:00) is rejected. For the sale, the age is the
triggering input's journalled time (the session's close for the exit, the
snapshot's own time for the urgent alarm) minus the IBKR snapshot's time;
for any other sell, it is measured from that sell's `strategy.order.planned`
time. A snapshot taken after that time is stale too, never fresh, and the
record says by how much. The wall clock is never read.

**No sell is larger than IBKR's latest snapshot shows.** Just before the risk
gate releases a sell, it checks it against the holding in the latest IBKR
snapshot, minus the sells the program counts as working. One share too many
and the whole sell is refused, never cut down, with an urgent
`broker-holding` page. This covers Boost's exit, the IRA's rebalance sells
and the sale back to 98%, first or retried, in whole shares or fractions. Two
limits:

- **No readable snapshot.** While the account is Normal, if there is no IBKR
  snapshot yet, or the latest could not be read, an exit or a rebalance sell
  is checked only against the account's own recorded holding
  (`sell-exceeds-holding`). An older IBKR snapshot is never used instead.
  While Degraded the sell is refused, and the sale back to 98% never goes.
- **A snapshot that is behind.** The check trusts the snapshot. If IBKR still
  shows shares already sold, and neither the snapshot nor this run counts
  that sale as working, a second sale back to 98% passes the check. In a
  fresh run this can follow a sale the earlier run made, so start one only
  once IBKR shows that sale filled or cancelled.

For any other sell, the IBKR snapshot gates only the broker-holding check. A
sell checked against a stale latest snapshot is refused
(`stale-broker-snapshot`) with no state change. The sell is planned again at
the next decision: for Boost, the difference between the holding and its
target, even when the target has not changed.

**One alert per stale episode.** The first stale refusal or stale withhold
for the account opens a *stale episode* and carries its one urgent alert
(the record's `alert` flag). Further stale refusals and withholds in the
episode are recorded without it. The episode ends at the first IBKR snapshot
recorded (fresh by its own time) or the first check, refusal, withhold or
release whose latest snapshot is fresh, whichever comes first. A later
outage opens a new episode and alerts again, even on the same snapshot.
Episodes follow the order the inputs were recorded in, so a replay or a
restart rebuilds them exactly and does not resend the alert. Net liquidation and the mark are read only by the sale's shares to
keep, so they never refuse another sell. The state and kill-switch refusals
come first, so a stale snapshot never stops Boost's exit from firing the
sale.

## The margin-cushion alarm

The alarm measures the joint account's Excess Liquidity as a share of IBKR's
own net liquidation at the same read. It gets those figures from full broker
snapshots (`account.broker.snapshot`) and **margin readings**
(`account.margin.reading`), which the adapter tries to send every 5 minutes
while the market is open. Boost's configuration sets these levels.

| Level | When |
| --- | --- |
| clear | 40% or higher |
| warning | from 20% to below 40% |
| urgent | below 20%, a reading with net liquidation of zero or less, or a full snapshot showing the market open and either figure unreadable after at least 30 minutes without a reading |

**Silence alone cannot trigger `no-reading`.** The gate checks for this
cause only when it accepts a full snapshot. A snapshot read before the
latest intraday margin reading leaves the level unchanged. Otherwise, if
both figures are readable, the gate judges them immediately, even after a
gap. Net liquidation of zero or less makes the alarm urgent at once, even
with the market closed.
There is no ratio in that case (cause `non-positive-net-liquidation`).

If either figure is unreadable, the gate compares the snapshot's `as_of`
with the latest reading's `as_of`. With no reading yet, the run's first
full snapshot starts the clock. The gate counts elapsed minutes, including
time the market was closed. The alarm is urgent for `no-reading` only if
at least 30 minutes have elapsed and the snapshot reports the market open.
Otherwise the level stands.

**A ratio the engine cannot hold never reaches it.** Two figures that are
each a valid number can still divide to infinity: a positive net
liquidation too small to divide by (around 1e-307 dollars), for example. A
positive net liquidation can also be too small for the engine's numbers and
round to zero. The adapter marks the figure it cannot state unreadable
(Excess Liquidity for the ratio, net liquidation for the rounding) and
sends nothing built from it: no margin reading that tick, and the day's
broker snapshot is read up to four times in all, then refused, and the
adapter stops for a person. The extra snapshot for an urgent sale is
different: a read that fails is logged, the adapter does not stop, and the
sale waits for the next scheduled snapshot ([IBKR adapter](ibkr-adapter.md),
"The margin ratio", "The extra full snapshot for an urgent sale" and "What
can go wrong"). Were a snapshot with the figure marked unreadable ever to
reach the engine, it would be no reading, under the 30-minute rule above;
tests hold the engine to that with the records the adapter builds. The
engine itself does not yet check the ratio of a record that states both
figures readable, so it relies on the adapter for this. IBKR's two-decimal
figures should never cause any of this.

**The adapter sends the margin readings** to a Boost engine on rules version
1.36.0 or later ([when, and when not](ibkr-adapter.md#the-margin-reading-during-the-day)).
With an older engine or an older adapter there are none: the only Excess
Liquidity figures are then the full snapshots', normally one after each
close, so a cushion that falls during the day is first seen after the close.

What a margin reading does (ADR 0026, note of 2026-12-15):

- **It moves this alarm and nothing else.** It carries no holdings, orders or
  prices, so no sale is sized from it, and it never replaces the latest full
  snapshot, ends a stale episode or makes a withheld sale go.
- **An urgent reading pages you at once, but the automatic sale usually
  waits.** The sale is sized only from the latest full snapshot, which during
  the day is normally the last close's and too old. It is withheld as
  `stale-broker-snapshot`, its attempt unspent, and decided again at the next
  full snapshot read at or after that reading, if the alarm is still urgent.
  The adapter takes one such snapshot at once, so the sale can go
  during the session
  ([the extra full snapshot](ibkr-adapter.md#the-extra-full-snapshot-for-an-urgent-sale));
  if that fails, the sale waits for the next scheduled one, normally after the
  close. (The adapter's part is on the server since 2026-12-16; until an engine
  on rules 1.40.0 or later is installed there too, the sale always waits for
  the scheduled one.) The page
  says the sale *was withheld to wait for a fresh account reading* and gives
  both cases, since it can reach you after the sale has gone: look
  for "sale back to 98% released for sending" first. Check the order reference
  at IBKR before you act. Before selling by hand, stop the adapter, then
  the engine ("Selling by hand safely").
- **If the latest full snapshot could not be read**, or the run has none yet,
  the sale is withheld as `broker-values-unreadable` and counts as attempted,
  as it always has: you sell by hand. So that a reading during the day never
  spends the one attempt this way, the adapter sends none in those cases, nor
  while that snapshot is still fresh but has a holding with no price. The
  price is that the alarm then sees nothing new until the next full snapshot
  that can be used: watch Excess Liquidity in IBKR's own app meanwhile.
  Nothing pages you about the missing readings themselves yet. The adapter
  never delivers a full snapshot it could not read whole; what it does
  instead is in [IBKR adapter](ibkr-adapter.md), "What can go wrong". If one
  ever did reach the engine's log, it would page you, as a second check.
  Unreadable **positions**: the reconciliation that goes with the snapshot
  halts the account, with an urgent alert
  ([reconciliation](reconciliation.md)). Unreadable **open orders, net
  liquidation or Excess Liquidity**: the reporter sends one urgent page,
  `broker snapshot could not read <values>` ("What can go wrong", below). That
  page changes nothing the engine does or sells.
  **A snapshot record the reporter cannot read at all**: one urgent page,
  `broker snapshot record could not be read`, for each run of them in a row.
  The page itself changes nothing. From rules 1.46.0, a refused broker
  snapshot or reconciliation [stops the engine](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation).
  Neither the engine nor the adapter will start on the marked log.
- **A reading that clears the alarm** lapses the waiting sale.
- **Later evidence wins, by when it was read.** A reading no later than the
  last one is refused. A full snapshot read before the latest margin reading
  becomes the latest snapshot but does not move the alarm back. If it was
  also read before the reading that raised the alarm, the alarm's sale
  withheld as stale keeps waiting for a later one; one read in the same
  second as that reading, or after it, can release the sale. A later urgent
  reading does not move that time (ADR 0019, amended 2026-12-15).
- **A snapshot passed over this way leaves no record of it.** The journal
  shows the snapshot arriving and no sale, and nothing says the sale is still
  waiting; no alert is sent. The snapshot also ends the stale episode, as any
  new one does. So a full snapshot after an urgent alarm does not by itself
  mean the sale was decided: compare its `read_at` (or `as_of`, where it has
  none) with the `as_of` of the margin reading that raised the alarm.
- **A reading that could not be taken leaves no record.** Silence never sells.
- An IRA's engine refuses the record: it has no margin alarm.

Every IBKR snapshot must say whether the market was open and list its open
orders; a snapshot that leaves either out is refused as invalid. "No open
orders" is an empty list. When IBKR cannot supply the orders, the snapshot
marks them unreadable instead: the sale back to 98% is then withheld as
`broker-values-unreadable` (and counts as attempted), and Degraded sells are
refused, because working sells could not be checked.

The thresholds are in the configuration. They were introduced in version 5 of
`strategy.target-weight.configuration`, carried unchanged since, and read
from rules version 1.5.0 on. This build (rules version 1.46.0) reads version
7 and, for an IRA sized as the Traditional IRA is (`fractional`, in steps of
one share), version 8; a journal written under an earlier rules version will
not replay. Only the margin account has them: an IRA has no margin cushion,
so its configuration leaves them out and it gets no alarm. A change of level
is recorded as `risk.margin.alarm`. Turning urgent fires the sale back to
98%.

## Selling by hand safely

If a page says approval from this history is blocked (a listing that blocks the history pages `<account>: approval from this history is blocked, check IBKR by orderRef first` itself), these steps are not for it: a broker listing could name an earlier sale of the program's, which may have reached IBKR ([restart](restart.md), "A listing that could name the sale"). Where the program will not make the sale, the page says only: stop the adapter, then the engine, keep both stopped, check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. Where the program can still make its sale, it gives no stop or sale step: if the sale is withheld, do not sell by hand; check IBKR by orderRef for those sales, and raise it. On such a history the refused and withheld pages take titles that lead with "check IBKR by orderRef first" in place of "sell by hand". Pushover shows only the title, one instruction, where the full text is and the alert key; your private ntfy server and the dashboard carry the full alert, so read it there before acting on a page whose instruction says to.

A sale you place by hand is known to the program only once an IBKR snapshot
lists it (above), so while the program can still sell, it can sell the same
shares again. The kill switch does not prevent that in the margin account:
it refuses Boost's orders but not the sale back to 98%, and a Boost exit it
refuses fires that sale. So before any sale by hand in the margin
account (for the Traditional IRA, see the end of this section):

1. **Stop the program.** Stop the adapter, then the engine, as two commands
   (one command per unit, so a failed adapter stop ends the procedure before
   the engine is stopped; the adapter unit is ordered after the engine's, and
   the engine's declares nothing about the adapter, so a single command would
   not stop on a failure):
   `sudo systemctl stop ti-adapter-boost`, then
   `sudo systemctl stop ti-engine@boost`. If the first fails, stop there and
   read `journalctl -u ti-adapter-boost` before going on. Stopping only the
   engine is not enough: an order it has already released waits in the
   adapter.
2. **Keep a released order from going.** An order the engine released that
   the adapter has not sent waits in the adapter. Do not start the adapter
   again until the fresh run's engine is running (step 6): a fresh run's
   adapter never sends an earlier run's order, but stops at start naming it
   ("awaits its reply from an earlier engine run"), and you settle it with
   `relay.py resolve --run-ended` ([paper trading](paper-trading.md), that
   row).
3. **Cancel what is working at IBKR**, in IBKR's own app: every open order on
   the instrument, the program's (its order reference begins `tw-`) and any
   of your own.
4. **Confirm nothing is working.** IBKR's app lists no open order on the
   instrument, cancel-pending included. That list is the check: with the
   adapter stopped, nothing IBKR does reaches the journal, and
   `journal-query orders` lists what the program planned, released and heard
   back, not what is open now ([journal-query](journal-query.md), "Is a sell
   of the program's still working?").
5. **Work out the sale again after step 4.** At IBKR, check this order's
   executions and any other trades in the same instrument. Make sure the
   current holding reflects every fill. If you cannot verify it, do not sell.
   Use the alert's number only as a cross-check. It can miss a fill the
   engine refused or a fill during cancellation.
   **Never sell more shares than IBKR shows you hold now.**

   **For an IRA, skip the 98% calculation.** Use the IRA instructions
   at the end of this section.

   **Joint account.** The urgent margin sale targets 98% of net liquidation.
   Boost's exit also targets 98% (ADR 0026, point 2,
   [Boost](boost.md#the-one-order)). If the exit was refused or failed
   and you must finish it by hand, sell only the excess over that target.

   - At IBKR, read the shares you hold now, net liquidation and the current
     price together. For the price use the mark behind IBKR's market value
     of the position (market value ÷ shares), so both figures rest on the
     same price.
   - Do not sell if a figure is missing, or the price or net liquidation is zero or negative.
     Read again when IBKR shows all three. If it still does not and the
     account is borrowed, call IBKR. You can also start a fresh run
     (step 6, with the book as it is) and let the program sell.
     A fresh run starts with the kill switch off, so engage it again first
     if you still want it: with it off, Boost can also buy. The fresh run
     makes an alarm's sale anew from its first good snapshot if the alarm is
     still urgent. It makes an incident's sale only if that attempt is
     unspent. An engagement's sale comes only after you engage the switch
     again and Boost's exit is refused or the alarm is urgent. So
     do not sell by hand while the fresh run is running.
   - Multiply the SPY shares you hold now by that price. If that
     position value is at or below 98% of net liquidation, sell nothing.
   - Otherwise, calculate `(position value − 0.98 × net liquidation) ÷ price`.
     Round down to whole shares. If that leaves zero, sell nothing.
     Otherwise sell only that many shares. This rounds **up** the number
     of shares you keep (ADR 0019, "One price basis",
     [PlanSale](../../internal/orderplan/sale.go) and
     [KeepShares](../../internal/event/target_weight_safety.go)).
6. **Start again only once your sale has filled or been cancelled, as a
   fresh run you approve** ([restart](restart.md)), **whose approval states
   the book as it is after your sale.** Not on a blocked history: if the page
   says approval from this history is blocked, no fresh run can be approved
   from this log, so keep the adapter and engine stopped and raise it. Read the holdings and the total cash
   (`TotalCashValue`) in IBKR once the sale has filled, and type the
   approval right after. Use [the approval command](operator.md#an-approval)
   for Boost with `-positions SPY=<shares> -cash <total cash> -currency USD` (`-positions ""` when nothing is
   held; add `-clear-incident <id>` only to clear the incident). The
   adapter compares the fresh run's first reading after a close with the
   previous run's last close adjusted by the fills the program recorded,
   and your sale is not one of them: approved without the book, that
   reading is not the book, and the account halts as unverifiable
   ([reconciliation](reconciliation.md), "What can go wrong"). **Never resume the
   stopped run** (`-resume`). An engine that marks its log at a clean stop
   refuses to ([restart](restart.md)); an older one, or a stop that left no
   mark, would accept it, and a resumed engine hands the adapter the reply it
   had committed, so an order it released that was never sent goes to the
   adapter again, and the adapter sends it beside your sale
   ([redelivery](redelivery.md)). A fresh run's adapter never sends an
   earlier run's order (step 2). The approval carries the incident and
   whether its sale was attempted. `operator approve` writes that from the
   log. If your sale was the incident's (the account Halted, or Degraded with the
   instrument in its scope), what you add depends on the log:
   - **The log already records the attempt** (the sale was released, refused
     at the gate, or withheld as `broker-values-unreadable` or
     `unknown-working-sell`): add nothing. The tool carries it as attempted,
     and refuses `-sale-attempted`, unless you also give `-never-sent` for a
     sale the adapter never sent: that takes the attempt back, so then add
     the flag.
   - **It does not** (withheld as `stale-broker-snapshot`,
     `non-positive-broker-values` or `nothing-to-sell`, lapsed, or never
     fired): add `-sale-attempted`, with the book after the sale, which the
     tool requires with the flag ([operator](operator.md), "An approval").
     It records `incident_in_force.sale_attempted: true`, the one recorded
     safeguard that stops the new run making that sale at all.
   - **You are clearing the incident** (`-clear-incident`): leave the flag
     out; the tool refuses the two together.

   Each page that gives these steps says which case it is, from the log as it
   stood then. If the tool refuses the flag, the log has recorded an attempt
   since: leave it out. A later incident on the instrument can change the
   case too, so if the account's state has changed since the page, go by the
   list above. A retirement of the sale that the log marks refused takes
   nothing back, and nor does any later retirement: the page, like the tool,
   still says the log records the attempt. If a mark beside that retirement
   cannot be read, or a mark names it from the wrong place or names no
   record readably, the tool refuses the log, the reporter pages that it
   cannot read the journal, and the dashboard's warning that the orders
   cannot be read still says to leave the flag out. Any mark that cannot be
   fully validated, beside another order's record too, stops `operator
   approve` for a person before the flag is read. A valid
   refusal or processing-failure mark of a fill, order status or retirement
   beside another order does not stop the
   tool, so there the
   dashboard, like the tool, still lets the sale's own retirement take the
   attempt back, beside its warning. A retirement with no mark that the engine's own rule
   still refuses (an order IBKR had acknowledged or filled, say) takes
   nothing back either. Rules 1.41.0 and earlier could plan a later sale of
   the incident after such a refused retirement, or after a marked one; once
   they did, the earlier sale may have reached IBKR, so the attempt stays
   spent for the rest of that log, even if the later sale is retired as never
   sent, and `-never-sent` for the later sale does not take it back: the
   page, like the tool, then says to leave the flag out, even with
   `-never-sent`.

   If your sale was not the incident's (an instrument outside a Degraded
   incident's scope, or an engagement's or an alarm's sale), leave the flag
   out: stating it would spend the incident's one sale back to 98% and it
   would never be made, while an engagement's or an alarm's sale is a new
   sale in the fresh run whatever the approval says, sized from its first
   snapshot. Otherwise, if the program can still sell (each row of "The sale
   back to 98%" below says), the new run sizes that sale from its first
   readable, fresh IBKR snapshot, which shows your sale in the holding once
   it has filled, so it sells at most what is still above 98%. Any sell
   IBKR still lists then, a hand sale or this program's own, is an unknown
   working sell, and an incident's sale is withheld for it (CONTAINMENT
   REQUIRED); the page says it may be this program's own and that you check
   IBKR's open orders, executions and holding and recalculate before any
   sale by hand. On a blocked history the page drops the advice to cancel
   the listed sells: that sell may be the earlier sale itself, so
   check it at IBKR by orderRef before touching it, and raise it.

Whether the program can still sell after a withheld or failed sale depends
on the reason. `broker-values-unreadable` and `unknown-working-sell` spend
the attempt, as does a sale that was released (sent, filled in part, or
ended by IBKR) or refused at the gate (`broker-holding`, `sale-attempted`):
the program never makes that sale again for that incident, kill-switch
engagement or alarm. `stale-broker-snapshot` and
`non-positive-broker-values` do not: the sale is decided again at the next
readable, positive snapshot (for the alarm's sale withheld as stale, the next
one read at or after the alarm's reading) while what fired it is in force; an
incident's or engagement's sale is also decided again, and withheld as
`unknown-working-sell` with its attempt spent, at the next readable, fresh
snapshot that lists a sell of the instrument (from Boost rules 1.49.0). When
the margin alarm fired that sale and it was withheld as stale, the listing
snapshot must also be read at or after the alarm's reading for the alarm to
decide it again: one read before it does not decide the sale through the
alarm. Boost's exit retry does not wait for the alarm's reading, so while
Boost's exit is also refused and its withheld sale is retried, an earlier
listing can still decide the sale through that retry and spend the attempt.
`nothing-to-sell` and `lapsed` leave the attempt unspent too, but the sale is
decided again only when something fires it afresh (ADR 0019, amendment of 2026-10-17, reading
1; `event.SaleWithheldPayload.Attempted`). Even a spent attempt holds only
for the incident, engagement or alarm the sale belongs to, which the
program picks afresh each time the sale fires, in this order:

- while the account is Halted, or Degraded with the instrument in its
  scope, the sale is the incident's: once per incident;
- otherwise, while the kill switch is engaged, it is the engagement's: once
  per engagement, whether Boost's refused exit or an urgent margin alarm
  fired it (an alarm turning urgent again under the same engagement is not
  a new sale);
- otherwise, with the switch off, a margin alarm turning urgent fires that
  alarm's sale: once per alarm.

So a new incident, a new engagement of the kill switch, or, with neither in
force, a new urgent alarm is a new sale. Stopping the adapter and the engine
stops those too.

**In the Traditional IRA** there is no sale back to 98%, so the kill switch
refuses every new order. It is still not enough before a hand sale: an order
already released still goes, and a hand trade while the engine runs is a
difference it cannot explain, which takes the account out of Normal. Follow the
same six steps with the IRA's own names: `sudo systemctl stop
ti-adapter@trad-ira`, then `sudo systemctl stop ti-engine@trad-ira`. Cancel
and confirm in IBKR's app. In step 5 use the execution and holding checks
only, then work out the quantity like this
([Momentum](momentum.md#from-targets-to-orders-the-order-planner),
ADR 0026, point 2, [PlanIRA](../../internal/orderplan/ira.go)):

- There is one rule for a full exit and for a trim. Sell
  the order's original size minus every share IBKR's executions show sold
  in that stock since the rebalance was decided, whoever placed the order,
  and never more than IBKR shows you hold now.
  If that is zero or less, sell nothing. For example, a sell of 40 that IBKR
  shows filled for 25 leaves 15.
- The original size is on the page that says the sell is incomplete or ended
  ("of its 40 shares"), and in `journal-query orders`. It is
  not the held-back page's number: that page counts shares held and shares
  already being sold.
- A sell that was **held back** may have no order of the full size. If
  `journal-query orders` lists it as `skipped`, that row says what was
  wanted: a number of shares, or a value in dollars, which you divide by the
  reference price on the same row. Round down to whole shares: that is the
  original size. If only part of it was planned, the log does not state the
  full size.
- If the holding differs from the holding at the decision
  by more than the executions explain (a split, for example), do not sell.
- If you cannot find the original size, do not sell. The next month-end
  decides afresh from IBKR's holdings.

Then approve a fresh run with the
[account read from `trad-ira.config`](operator.md#reading-the-account)
and the whole book after your sale (every holding in `-positions`,
not only the one you sold). `-sale-attempted` is never needed there. If a
month's rebalance was still in progress, the
[missed-rebalance runbook](../runbooks/missed-rebalance.md) says how to clear
it.

## Reading it afterwards

`journal-query refusals` lists each refusal with its reason and each state
change. Beside the limits' own reasons, it shows `kill-switch`,
`broker-holding`, `sale-attempted`, `stale-broker-snapshot` and
`pending-cash-decrease`. Each withheld sale is listed
too (event `sale-withheld`) with its reason: `broker-values-unreadable`,
`unknown-working-sell`, `nothing-to-sell`, `stale-broker-snapshot`,
`non-positive-broker-values` or `lapsed`.
A sell exempt as risk-reducing records `risk_reducing`, with or without an
IBKR snapshot, so the journal shows why its mark, band and size were not
checked. A planned sale is version 2 of `strategy.order.planned`.
Releases and refusals with broker figures or one of the new reasons are
version 3 of `risk.order.released` and `risk.order.refused` (version 2 is the account-wide exposure and the IRA's cash check); a
`pending-cash-decrease` refusal is version 4. An account with `fractional`
quantities, as the Traditional IRA has, writes versions 3, 4 and 5 of the
three records. The tool, the reporter and
the dashboard read every version. See [journal-query](journal-query.md).

## What can go wrong

Every refusal reaches you as an urgent alert,
`<account>: order refused (...)` with the reason filled in, within 5 minutes
([alerts-and-dashboard](alerts-and-dashboard.md)). The kill switch, a stale
IBKR snapshot and a pending cash decrease are the exceptions: they alert once
per engagement, outage or pending difference. An IRA's buy refused for a
missing mark has an alert of its own instead (the `missing-mark` row). `sudo -u ti-trader journal-query refusals <log>`
lists order refusals, state changes and withheld sales with their details.
The tables use `joint` as a dry-run example. Paper alerts carry the paper
account ID.

### Orders the gate refuses

| What you see | What the program does | What you do |
| --- | --- | --- |
| `kill-switch`. Alert: `<account>: order refused (kill-switch)`, for the first refusal of each engagement only | Refuses every order except the margin account's one sale back to 98%. The engine state does not change. A refused Boost order is planned again at the first close that decides after you release the switch; a refused IRA order is not, and waits for the next month-end | Nothing, if you meant it. Release it with [that account's command](#the-kill-switch) using `-state released`, then [check acceptance](operator.md#checking-the-switch). The switch does not cancel an order already working at IBKR: cancel that in IBKR's own app |
| `engine-degraded`. Alert: `joint: order refused (engine-degraded)` | The account is Degraded: every buy, and every order on an instrument in the scope, is refused. Sells elsewhere still go | Work the [halted-account runbook](../runbooks/halted-account.md) for the Degraded alert that came first |
| `pending-cash-decrease`. Alert: `<account>: order refused (pending-cash-decrease)` | An IRA's reconciliation found less cash than the book on a day the Flex reader has not yet read (a pending cash read): it may be a withdrawal, so every buy is refused until the reader's record explains it or it is decided (once more than two sessions have closed since it: at most three decisions). Every refusal is recorded; only the first of the pending difference pages, once. Sells and exits go on. The engine state does not change. A refused buy is planned again at the next decision, the next month-end | Nothing, if you withdrew money that day: it clears at the first reconciliation after the reader has covered the day. If you did not, check IBKR's activity for what moved the cash ([reconciliation](reconciliation.md), "A deposit or withdrawal you make") |
| `engine-halted`. Alert: `joint: order refused (engine-halted)` | The account is Halted: every order but the sale back to 98% is refused | The [halted-account runbook](../runbooks/halted-account.md) |
| `undecided-order`. Alerts: `joint: order refused (undecided-order)` and `joint: engine halted (risk-limit-breached)` | An order (or a sale) named no recorded decision. That is a defect in the program's order path, so the account is Halted at once | Do not recover until the cause is found: keep the log, and report it as a defect. Then the [halted-account runbook](../runbooks/halted-account.md) |
| `order-count`. Alerts: `joint: order refused (order-count)` and `joint: engine degraded (risk-limit-breached)` | More orders that are not risk-reducing were planned at one decision than the limit allows. The buys are refused and the instrument is added to the Degraded scope; risk-reducing sells are never counted | Check the plan in `journal-query orders`; then the [halted-account runbook](../runbooks/halted-account.md) |
| `order-size`. Alerts: `joint: order refused (order-size)` and the Degraded alert | The order was a larger share of net liquidation than the limit. Refused, not cut down; the instrument is frozen (Degraded) | Check the order and the account's value at IBKR; then the runbook |
| `price-band`. Alerts: `joint: order refused (price-band)` and the Degraded alert | The order's price was further from the latest mark than the band allows (5% for Boost). Refused; the instrument is frozen | Check the price data (a bad bar or a bad mark); then the runbook |
| `missing-mark`. Alerts: `joint: order refused (missing-mark)`, `<account>: no recorded mark for <instrument>` and the Degraded alert | No mark was recorded for the instrument at or after the session's close, so the price band could not be checked. Refused; the instrument is frozen. A risk-reducing sell needs no mark and is never refused for this. **An IRA's buy is different**: only that stock is withheld for the month, its money stays in cash, the account is not Degraded, and the one alert is `<account>: <instrument> withheld this month (missing mark: ...)` (ADR 0026, amended 2026-10-29; [momentum](momentum.md)) | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise check the adapter is receiving prices (`journalctl -u ti-adapter-boost`, or `ti-adapter@<instance>` for an IRA); then the runbook. For an IRA's withheld buy, acknowledge the page; there is no state to clear |
| `unvalued-holding`. Alerts: `joint: order refused (unvalued-holding)` and the Degraded alert | An order that adds exposure, while a holding has no price, so the account's exposure cannot be worked out. Refused; the instrument is frozen | Check the holding named in the detail has prices; then the runbook |
| `sell-exceeds-holding`. Alerts: `joint: order refused (sell-exceeds-holding)` and the Degraded alert | A sell larger than the account's recorded holding, net of the sells already working. Refused, never cut down; the instrument is frozen | Compare the holding at IBKR with `journal-query positions`; then the runbook |
| `broker-holding`. Alert: `joint: order refused (broker-holding)` | Three cases. (1) A sell larger than IBKR's latest holding net of working sells: refused, and the instrument is frozen (Degraded alert too); in the joint account the sale back to 98% is then decided at once. (2) While Degraded, a sell with no readable IBKR snapshot to size it from: refused, no state change. (3) The sale back to 98% itself, larger than IBKR's holding when checked: refused, no state change, and its one attempt is spent, so the program cannot make that sale again in this incident, engagement or alarm; you are also paged `<account>: sale back to 98% refused, sell by hand (<instrument>)` (the row below) | (1) and (2): check IBKR is connected and its positions match; then the runbook. (3): check the account at IBKR and, if it is still above 98%, sell back to 98% by hand, following "Selling by hand safely" (stop the adapter, then the engine, first: step 1) |
| `sale-attempted`. Alert: `joint: order refused (sale-attempted)` | The one sale back to 98% of this incident, engagement or alarm came to the gate a second time. Refused: the attempt is spent, so the program cannot make that sale again in this incident, engagement or alarm. No state change | Look up the first attempt in `journal-query orders`. Check what IBKR did with it. Follow [Selling by hand safely](#selling-by-hand-safely) from the start. Use step 5 to see whether you still need to sell |
| `stale-broker-snapshot` (a refused sell). Alert: `joint: order refused (stale-broker-snapshot)`, once per outage | A sell checked against an IBKR snapshot older than `MaxSnapshotAge` (30 minutes for both accounts), or taken after the sell was planned. Refused, no state change; planned again at the next decision. A fresh snapshot ends the outage | Check the Gateway and the adapter ([gateway-login runbook](../runbooks/gateway-login.md)). If snapshots come back, nothing more |
| A refusal for exposure above the margin account's limit, or for an IRA's exposure or cash | Refused, and the instrument frozen, as above | See [boost](boost.md) and [momentum](momentum.md), "What can go wrong", which own these reasons |

### The account's state

| What you see | What the program does | What you do |
| --- | --- | --- |
| `<account>: engine <state> (<reason>)`, urgent | The account left Normal (Degraded or Halted), or Degraded widened, or became Halted. The body says since when, why, the scope, and what still goes. It is sent again every 30 minutes, day and night, until you acknowledge it | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise run [`operator acknowledge`](operator.md#acknowledging-an-alert) with the full key, looking it up on the server if the phone shows `[redacted]` (alerts and dashboard, ["Account numbers on the phone"](alerts-and-dashboard.md#account-numbers-on-the-phone)), then follow the [halted-account runbook](../runbooks/halted-account.md). Acknowledging changes nothing else |
| `risk-limit-breached`. Alert: `joint: engine degraded (risk-limit-breached)` or `joint: engine halted (risk-limit-breached)` | An order broke a hard limit (Degraded, its instrument frozen) or named no decision (Halted). It never returns to Normal by itself, not after a clean check and not after a crash | The [halted-account runbook](../runbooks/halted-account.md); recovery ends in a fresh run approved with `operator approve -clear-incident` ([restart](restart.md)) |
| Degraded or Halted after a reconciliation | See [reconciliation](reconciliation.md), "What can go wrong", which owns those reasons | As that chapter says |
| A pending cash read: alert `<account>: reconciliation pending-cash-read (<id>)` after you deposited or withdrew money | No state change: Normal stays Normal. With more cash than the book, buys carry on, sized without the new cash until it is explained; with less, every buy is refused (`pending-cash-decrease`) until it is settled, and sells and exits go on. The engine checks the difference again at each reconciliation; the reader's record of your transfer explains it, usually at the next one. If it does not once the reader has read that day, or after more than two sessions, the account goes Degraded on cash: the `engine degraded (reconciliation-unexplained)` alert follows. The alert's text says the account stays in its state, how much the cash differs and which way, on what day, whether buys continue, and when it becomes Degraded | Acknowledge it if it repeats; with more cash than the book on a Normal account, the kill switch off and no earlier read of less cash undecided, it is sent once and listed in the daily summary until it clears. Nothing else if you moved money that day; otherwise check IBKR's activity ([reconciliation](reconciliation.md), "What can go wrong"). Do not approve a fresh run while it is pending |
| A pending cash read turned Degraded after two sessions with the Flex reader set aside | Degraded on cash: buys stop, sells carry on | Fix the reader (its status file and `journalctl -u ti-flex@<instance>`), check the ledger now records the transfer, then recover with a fresh run that clears the incident ([halted-account runbook](../runbooks/halted-account.md)) |
| The account is Halted and Boost wants to buy | Refused (`engine-halted` above). Only the sale back to 98% goes | Recover as above |
| The engine crashes mid-incident | It replays its durable log and resumes in the same state, scope and incident. It does not repeat a sale it already sent | Resume it ([restart](restart.md)). Resume only after a crash: after a stop you asked for, start a fresh run |
| You upgrade the program mid-incident | A new build never resumes an old log. It starts a fresh run, only after your recorded approval, which carries the incident unless you clear it | Approve with `operator approve` ([operator](operator.md)) |

### The sale back to 98%

| What you see | What the program does | What you do |
| --- | --- | --- |
| `<account>: sale back to 98% released for sending (<instrument>)`, routine | The sale was released to be sent in paper or live. The log is written before the send, so this means "send requested" | Find the client order ID in the full alert on your private ntfy server or the dashboard, then check IBKR for an order with that order reference. Do not trade that instrument by hand while it works |
| `<account>: sale back to 98% released, not sent (<mode>)`, routine | Only in dry-run, which neither account runs today (both are on IBKR paper trading, which sends to the paper account). The sale is recorded, never sent. Nothing reaches IBKR. The release spent the attempt, so the program cannot make that sale again in this incident, engagement or alarm | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise if the account really is borrowed and needs it, stop the adapter, then the engine ("Selling by hand safely", step 1, with its guard), and only then sell back to 98% by hand at IBKR |
| `<account>: sale back to 98% filled <filled> of <wanted> (<instrument>)`, routine, one per fill | Records each fill; the body says how many are still to fill only while the order may still fill and nothing in the log disputes the count, and otherwise says to check IBKR | Check IBKR for this order and its executions before acting: a fill after IBKR ended the order, or one whose count is in doubt, may bring no further alert. |
| `<account>: sale back to 98% complete after IBKR reported <status> (<instrument>)`, urgent | IBKR reported the order canceled or invalid. The fills the engine accepted, before or after that report, account for the full order. The page keeps the time of IBKR's original report | Check IBKR's executions and do not place another order. |
| `<account>: sale back to 98% failed (<status>, <instrument>)`, urgent | IBKR ended the sale (`canceled` or `invalid`, a rejection). The log shows it as incomplete. Its count omits any fill the engine refused. The attempt is spent, so the program cannot make that sale again in this incident, engagement or alarm; the account stays in its state. If approval from this history is blocked, the page says only: stop the adapter, then the engine, keep both stopped, check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. Where the page says the log may mark the report refused, so the program may make the sale again, it gives no stop instead: if the sale is withheld, do not sell by hand; check IBKR by orderRef for the earlier sales it names, and raise it | Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it; otherwise check the account at IBKR; if it is still above 98%, stop the adapter, then the engine, before any hand sale ("Selling by hand safely", step 1; the kill switch does not stop the sale back to 98%). If approval from this history is blocked, the full alert says so: where the program will not make the sale, it gives the stop; where its own sale may still go, it gives no stop and no sale step. Follow [Selling by hand safely](#selling-by-hand-safely). Cancel open orders and confirm none is working. In step 5 check IBKR's executions and recalculate from the current holding, net liquidation and price. The alert's count is only a cross-check |
| `<account>: sale of <instrument> withheld, sell by hand (<reason>)`, urgent | The sale was withheld for IBKR values that could not be read (`broker-values-unreadable`, below), a reason that counts as its one attempt, once per withheld sale: the attempt is spent, so the program cannot make that sale again in this incident, engagement or alarm. A sale withheld beside a listed sell (`unknown-working-sell`) takes its own title, the row after this one. Or it was withheld for IBKR values that are not positive (`non-positive-broker-values`, below), once per sale: not an attempt, but nothing sells until a positive snapshot comes. The page carries the steps of "Selling by hand safely": stop the adapter, then the engine (step 1, with its guard), cancel every open order on the instrument in IBKR's app, confirm none is open, sell, and start again as a fresh run whose approval states the book after your sale. If approval from this history is blocked, the page takes the title `<account>: sale of <instrument> withheld, check IBKR by orderRef first (<reason>)` instead (its own row, below) | Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it; otherwise, before any hand sale, stop the adapter, then the engine ("Selling by hand safely", step 1, with its guard). broker-values-unreadable: no retry; cancel every open order on the instrument, confirm none is open, check IBKR's executions by orderRef and the holding again, and sell by hand only the part over 98% of net liquidation; if you cannot check them, keep both stopped and raise it; never resume the stopped run; the full alert says how to start again. The program will not try again; the runbook is `docs/runbooks/margin-warning.md`. non-positive-broker-values: the program decides the sale again from the next positive IBKR snapshot; check the account at IBKR, and sell by hand only after those two stops, or its sale can go out beside yours |
| `<account>: sale of <instrument> withheld, check IBKR before any sale (<reason>)`, urgent | The sale was withheld because IBKR lists a sell of the instrument (`unknown-working-sell`, below), once per withheld sale: the attempt is spent, so the program cannot make that sale again in this incident or engagement. From Boost rules 1.49.0 that is any listed sell, including one this program placed, so the page says the listed sell may be this program's own and never says who released it. The sale is withheld before the holding is looked at, so the account may be flat or short, or the listed sells may already cover the part over 98%: the title sends you to IBKR before any hand sale, not to one (ADR 0019, note of 2026-12-25, rule 2). The page carries the steps of "Selling by hand safely". If approval from this history is blocked, the page takes the title `<account>: sale of <instrument> withheld, check IBKR by orderRef first (<reason>)` instead (its own row, below) | Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it; otherwise, before any hand sale, stop the adapter, then the engine ("Selling by hand safely", step 1, with its guard). unknown-working-sell: CONTAINMENT REQUIRED: a listed sell may be this program's; cancel each until none is open, check fills and holding, recalculate: at or under 98%, sell nothing, else sell by hand only the excess; if you cannot check, keep both stopped, raise it; never resume the stopped run; the full alert says how to start again. |
| `<account>: sale back to 98% refused, sell by hand (<instrument>)`, urgent, beside `<account>: order refused (broker-holding)` | The risk gate refused the sale back to 98% itself because it is larger than IBKR's holding net of working sells. The refusal spends the attempt, so the program cannot make that sale again in this incident, engagement or alarm. Once per sale. The page names the order and the gate's detail and carries the steps of "Selling by hand safely". If approval from this history is blocked, the page takes the title `<account>: sale back to 98% refused, check IBKR by orderRef first (<instrument>)` instead (its own row, below). | Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it; otherwise, before any hand sale, stop the adapter, then the engine ("Selling by hand safely", step 1, with its guard); then check the holding at IBKR and, if the account is still above 98%, cancel every open order on the instrument, confirm none is open, check IBKR's executions by orderRef and the holding again, and sell by hand only the part over 98% of net liquidation; if you cannot check them, keep both stopped and raise it; never resume the stopped run; the full alert says how to start again. |
| `<account>: sale back to 98% refused, check IBKR by orderRef first (<instrument>)`, urgent, beside `<account>: order refused (broker-holding)` | The refused sale of the row above, on a history from which approval is blocked: a listing that could name an earlier sale of the incident followed its release ([restart](restart.md), "A listing that could name the sale"). The page leads with the orderRef check and gives the refusal, not a sale by hand: an earlier sale may have filled. | Approval from this history is blocked: stop the adapter, then the engine ("Selling by hand safely", step 1, with its guard), keep both stopped, place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (`docs/manual/restart.md`). |
| `<account>: sale of <instrument> withheld, check IBKR by orderRef first (<reason>)`, urgent | A withheld sale of the `sell by hand` or `check IBKR before any sale` rows above, on a history from which approval is blocked ([restart](restart.md), "A listing that could name the sale"). The page gives the refusal where the program will not make the sale (`broker-values-unreadable`, `unknown-working-sell`, whose working sell may be the earlier sale itself, so it is not cancelled or settled before the check), and the sale-pending tail, with no stop, where its own sale may still go (`non-positive-broker-values`). | Approval from this history is blocked: place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (`docs/manual/restart.md`). broker-values-unreadable: first stop the adapter, then the engine ("Selling by hand safely", step 1, with its guard), and keep both stopped. unknown-working-sell: first stop the adapter, then the engine ("Selling by hand safely", step 1, with its guard), and keep both stopped. non-positive-broker-values: do not stop the program and place no order: it may still act on the next positive IBKR snapshot. The page says only that: where the program will not make the sale it gives the stop, and where its own sale may still go, no stop and no sale step. |
| `<account>: approval from this history is blocked, check IBKR by orderRef first`, urgent, repeating until acknowledged | A broker listing after the release of the incident's sale back to 98% could name that sale without identifying it, so the operator tool refuses approval from this log whatever follows ([restart](restart.md), "A listing that could name the sale"). The page comes from that listing's record, before that record's other pages, and names every such sale as an orderRef to check; a later listing pages again only when it adds a sale. A running engine is unchanged by the block: only a new approval is refused. So the page gives no stop, though the tool's refusal says to keep the adapter and engine stopped: the program's own sale (Boost's exit, the margin alarm's sale back to 98%) may still go, and a stop would strand it. A stated limit: while a blocked Boost log holds an engine, adapter or Gateway unit down, Boost's exit and the margin alarm's sale back to 98% wait for the person | Approval from this history is blocked: place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (`docs/manual/restart.md`). |
| `broker-values-unreadable`. Alert: `joint: sale of SPY withheld, sell by hand (broker-values-unreadable)`, or `joint: sale of SPY withheld, check IBKR by orderRef first (broker-values-unreadable)` where approval from this history is blocked | IBKR's holding, net liquidation, open orders or mark could not be read, or no IBKR snapshot is recorded yet. Nothing is guessed; the attempt is spent, so the program cannot make that sale again in this incident, engagement or alarm. Degraded sells are refused too. If approval from this history is blocked, the page says only: stop the adapter, then the engine, keep both stopped, check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. | Check the Gateway ([gateway-login runbook](../runbooks/gateway-login.md)). If approval from this history is blocked, the page says only: stop the adapter, then the engine, keep both stopped, check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. Sell back to 98% by hand if still needed, following "Selling by hand safely" |
| `unknown-working-sell`. Alert: `joint: sale of SPY withheld, check IBKR before any sale (unknown-working-sell)`, or `joint: sale of SPY withheld, check IBKR by orderRef first (unknown-working-sell)` where approval from this history is blocked; the body says CONTAINMENT REQUIRED | IBKR lists a sell of the instrument, any sell, including one this program placed (from Boost rules 1.49.0). The page's first line says IBKR lists a sell of the instrument, which may be this program's own released sale or one placed elsewhere: it never says who released it. The quoted detail names the instrument, the total listed shares and each listed order with its shares and status. The sale is withheld before the holding is looked at, so the account may also be flat or short, or the listed sells may already cover the part over 98%. The attempt is spent, so the program cannot make that sale again in this incident or engagement. The margin alarm's own sale is never withheld for this. If approval from this history is blocked, the page says only: stop the adapter, then the engine, keep both stopped, check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. On a blocked history the page drops the advice to cancel the listed sells: that sell may be the earlier sale itself, so it is checked by orderRef first | If approval from this history is blocked, the page says only: stop the adapter, then the engine, keep both stopped, check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. On a blocked history the page drops the advice to cancel the listed sells. Otherwise sell nothing by hand yet and follow "Selling by hand safely": stop the adapter, then the engine (step 1, with its guard), cancel every listed sell and anything else working at IBKR, never leaving one to fill (on a flat or short holding, or past the part over 98%, its fill oversells), and confirm nothing is working; then check IBKR's open orders, executions (fills) and the current holding, since a listed sell may have filled before its cancel, and recalculate from the current holding, net liquidation and price (step 5). At or below 98% of net liquidation, flat or short included, sell nothing. Only if a sale is still needed, sell back to 98% by hand the part over 98%; then recover |
| `stale-broker-snapshot` (a withheld sale). Alert: `<account>: sale of <instrument> withheld (<reason>)`, urgent, for the first withheld sale of an outage only, its reason always `stale-broker-snapshot` (for example `joint: sale of SPY withheld (stale-broker-snapshot)`) | The latest IBKR snapshot was too old to size the sale. Not an attempt: no state change, and **the program can still sell**: the sale is decided again from the next readable, positive snapshot (for the margin alarm's sale, the next one read at or after the reading that raised the alarm) while what fired it is still in force; otherwise it lapses. From Boost rules 1.49.0 an incident's or engagement's sale is also decided again from the next readable, fresh snapshot that lists a sell of the instrument, which withholds it as `unknown-working-sell` and spends the attempt; when the margin alarm fired that sale, the listing snapshot must also be read at or after the alarm's reading for the alarm to decide it again; Boost's exit retry does not wait for that reading, so while Boost's exit is also refused an earlier listing can still decide the sale through that retry and spend the attempt. If approval from this history is blocked, the page gives no stop or sale step while the program can still make its sale: if the sale is withheld, do not sell by hand; check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. | Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it; otherwise check the Gateway and the adapter; if snapshots stay old and you must sell by hand, first stop the adapter, then the engine ("Selling by hand safely", step 1, with its guard), or the sale decided from the next good snapshot can go out beside yours. If approval from this history is blocked, the full alert says so: where the program will not make the sale, it gives the stop; where its own sale may still go, it gives no stop and no sale step. |
| `non-positive-broker-values`. Alert: `joint: sale of SPY withheld, sell by hand (non-positive-broker-values)`, or `joint: sale of SPY withheld, check IBKR by orderRef first (non-positive-broker-values)` where approval from this history is blocked, urgent, once per sale (the same sale withheld again at the next snapshot sends nothing more); also listed in `journal-query refusals` and the daily summary | IBKR reported a net liquidation or mark of zero or less, so the shares to keep cannot be worked out. Not an attempt, so **the program can still sell**: the sale is decided again from the next positive snapshot; until one comes, nothing sells. From Boost rules 1.49.0 an incident's or engagement's sale is also decided again from the next readable, fresh snapshot that lists a sell of the instrument, positive or not, which withholds it as `unknown-working-sell` and spends the attempt. Other sells are not affected. If approval from this history is blocked, the page gives no stop or sale step while the program can still make its sale: if the sale is withheld, do not sell by hand; check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. | Check the account at IBKR. If approval from this history is blocked, the page gives no stop or sale step while the program can still make its sale: if the sale is withheld, do not sell by hand; check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. If the next snapshots stay wrong and you must sell by hand, follow the steps the page gives ("Selling by hand safely") first: stop the adapter, then the engine (step 1, with its guard), or the sale decided again from the next good snapshot can go out beside yours |
| `nothing-to-sell`. No alert; listed in `journal-query refusals` and the daily summary | The account is already at or below 98%, net of working sells. Nothing is sent, and the sale is not looked at again until Boost's exit is refused at a later close or the alarm turns urgent again. The same reason is recorded when IBKR shows none of the instrument, or a short holding, which the program never sells further; the refusal's detail says which | Nothing if the account is at or below 98%. If the detail says the holding is short, act by hand: check the account in IBKR's app ([reconciliation runbook](../runbooks/reconciliation.md)) |
| `lapsed`. No urgent alert; listed in the daily summary and `journal-query refusals` | What needed a withheld sale has ended (the exit no longer refused or planned, or the alarm no longer urgent), so it will not be decided again. The attempt stays unspent | Nothing, unless the account is still borrowed above Boost's target: then check why with `journal-query` |
| You sold by hand after the "sell by hand" alert (IBKR's values unreadable, or an unknown working sell), or after the sale failed, was refused at the gate or was released in dry-run | The attempt is spent: the program never makes that sale again in that incident, engagement or alarm. A new incident, a new engagement of the kill switch, or, with neither in force, a new urgent alarm is a new sale ("Selling by hand safely" has the rule) | Start the engine again only once your sale has filled or been cancelled, as a fresh run whose approval states the book after your sale (`-positions ... -cash ... -currency USD`, typed right after reading the book in IBKR), or the fresh run halts on its first reading ("Selling by hand safely", step 6) |
| You sold by hand after a sale withheld for a stale IBKR snapshot, for values that are not positive or with nothing to sell, or one that lapsed | The attempt is unspent: after a stale or not-positive snapshot the sale is decided again from the next readable, fresh, positive one while what fired it is in force (or, for an incident's or engagement's sale, from one that lists a sell of the instrument, which withholds it as `unknown-working-sell` and spends the attempt, from Boost rules 1.49.0); after nothing to sell or a lapse, only when something fires it again. If your sale is not yet in that snapshot, the program can sell the same shares again | If you stopped the adapter, then the engine, first, as "Selling by hand safely" says, start them again only once your sale has filled or been cancelled, as a fresh run whose approval states the book after your sale (`-positions ... -cash ... -currency USD`, typed right after reading the book in IBKR; step 6), never a resume. If the approval carries the incident in force and the sale was the incident's (the account Halted, or Degraded with the instrument in its scope), approve with `-sale-attempted` (step 6; the tool refuses it if the log has recorded an attempt since, and then it is not needed), so the new run never makes that sale; otherwise, and for an engagement's or an alarm's sale, the new run sizes the sale from a snapshot that shows yours. If the engine is still running, stop the adapter, then the engine, now (step 1, with its guard), and check IBKR for a sale of the program's |
| The kill switch is on and the margin alarm turns urgent | The sale, the engagement's, still goes. That is intended: the switch never keeps you borrowed. From Boost rules 1.49.0 it is withheld as `unknown-working-sell` (CONTAINMENT REQUIRED), its attempt spent, when the IBKR snapshot it is decided from lists a sell of the instrument | Watch for the sale's alerts; on `unknown-working-sell`, follow that row above |

### The margin-cushion alarm

| What you see | What the program does | What you do |
| --- | --- | --- |
| `<account>: margin cushion <level>`: `warning` and `clear` routine, `urgent` urgent; one alert per change of level (a run starts at clear, so a healthy cushion sends nothing) | Records the level (`risk.margin.alarm`). Turning urgent fires the one sale back to 98% for that alarm, which is withheld as stale, its attempt unspent, when the latest full IBKR snapshot is too old to size it; the body says the reading or that there was none, and whether the sale waits. At the urgent level, if approval from this history is blocked, the page gives no stop or sale step while the program can still make its sale: if the sale is withheld, do not sell by hand; check IBKR open orders and executions by orderRef for the earlier sales it names, and raise it. | Warning: check the account at IBKR the same day. At the urgent level, if approval from this history is blocked, the full alert says so and gives no stop and no sale step while the program's own sale may still go. Urgent: read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it; otherwise the automatic sale may go at once, wait for a fresh account reading, or be left to you, so read this alert's full text and the sale's own alerts; if they say it waits and it matters now, or that you must sell, first stop the adapter, then the engine ("Selling by hand safely", step 1, with its guard), and only then sell back to 98% by hand. Clear: nothing (`docs/runbooks/margin-warning.md`) |
| `<account>: broker snapshot could not read <values>`, urgent; one page until a later full snapshot has read every value it names. `<values>` is any of Excess Liquidity (joint account only: an IRA has no margin alarm), net liquidation and open orders | Nothing new: no value is guessed, and what the engine sells does not change. For the joint account, until a later full snapshot reads net liquidation and the open orders, a sale back to 98% that comes due is withheld as `broker-values-unreadable` with its own page, and the adapter sends no margin readings; without net liquidation or Excess Liquidity the alarm gets no reading from that snapshot. The adapter is built never to send such a snapshot, so the page also means the adapter is at fault | Read the values the title names in IBKR's own app, then check IB Gateway and the adapter's journal (`journalctl -u ti-adapter-boost`, or `ti-adapter@<instance>` for an IRA). |
| `<account>: broker snapshot record could not be read`, urgent; one page for records in a row, until a later broker snapshot for the account reads. The text names the record and why it does not read | The page itself changes nothing. The engine makes the same checks, so it should have refused the record too. From rules 1.46.0 it marks the refusal (`strategy.input.refused` beside the snapshot) and stops, and neither the engine nor the adapter will start on that log; earlier logs leave the refusal unmarked. If it refused, the adapter has stopped, which pages you separately: the record stays in its pending file, nothing more is sent for the account, and every start stops again until a person has settled it. So no later snapshot comes until then, and this page stands. A fresh run starts a new log, so the page leaves the dashboard then, though the input is not yet settled: the adapter still stops until it is. For the joint account the margin alarm then got no reading from it, and a sale back to 98% that comes due has only the earlier snapshot, so it can be withheld as too old. The adapter is built never to send such a record, so the page means a fault, or programs of different releases | Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise look at the account in IBKR's own app and read the adapter's journal (`journalctl -u ti-adapter-boost`, or `ti-adapter@<instance>` for an IRA); if the adapter has stopped, settle it by the IBKR adapter chapter, "[Every stop, and the command that settles it](ibkr-adapter.md#every-stop-and-the-command-that-settles-it)", the row "the engine refused the input", then, after an approved fresh run of the engine, the row "awaits its reply from an earlier engine run". **A refusal mark on the snapshot overrides those instructions.** [Stop for a person](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation): keep both stopped and the log and the adapter's pending input unchanged; there is no built route on from that log yet. Leave the log and pending input in place. Only for an unmarked snapshot, the second row has the command that settles the waiting input. It refuses while the run that refused the input is the current one. Check too that the engine, the adapter and the reporter are from the same release. |
