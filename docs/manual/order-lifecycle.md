# An order's lifecycle: committed, released, acknowledged, retired

*For the owner. How to tell from the log where an order stands, and when the
reporter pages you about one.*

## What it does

Every order the risk gate releases passes through three states, and each one
is read from the durable log alone:

| State | What the log shows | What it means |
| --- | --- | --- |
| **committed** | The order's `risk.order.released` record is on disk. | The engine decided it and forced it to disk. It may or may not have reached the adapter yet. |
| **released** | A later input is on disk after it. | The adapter has it. The adapter sends its next input only after it holds the reply to its last one, so a later input proves the reply arrived. |
| **acknowledged** | IBKR's report about it is on disk and the engine read it: an `execution.order.lifecycle` (version 2 for Boost, 4 for the Traditional IRA) naming its client order ID that matches the order as released, or an `execution.fill` (version 5 for Boost, 6 for the Traditional IRA) of it that the run's rule accepts (the shared rule in a momentum run, the risk gate's rule in a Boost run, below). | IBKR has seen the order: accepted it, refused it, cancelled it, or filled it. |
| **retired** | An `execution.order.retired` (version 1 for Boost, 2 for the Traditional IRA) naming it is on disk and the engine read it, and no report from IBKR before it, read or refused, may have been about the order. | The engine recorded that the order never left the adapter, and counts it so. Boost's retirement message does not certify that: a broker listing the message does not read may have named the order, so it says the order may have reached IBKR and asks you to check IBKR by orderRef; only the Traditional IRA's plain message says no venue received it. See "An order IBKR can never accept", below. |

The log keeps every input, including one the engine refused. From rules version
1.43.0 it marks each report refused (`strategy.input.refused`;
[engine](engine.md), "A venue report the engine refuses"), and the reporter
counts nothing from one so marked. From 1.44.0 a report the engine counted before
it failed is marked apart, and the reporter then refuses the log: it pages that
the orders cannot be read ([engine](engine.md), "A report counted before the
engine failed"). The dashboard still counts that verified report for
Boost's [sale alerts](alerts-and-dashboard.md#what-triggers-an-alert) and
warns urgently if it cannot tell how the sale ended. The reporter checks
other reports as the engine does. Only a report the engine would accept counts:

- a lifecycle report must name the order's account, instrument, side and
  quantity, and its limit price to within half a cent (the limit is rounded
  to a cent, and IBKR's copy of it need not match to the last digit; prices
  are never compared for exact equality). The engine's risk gate reads it
  by the same match from rules version 1.8.0; 1.6.0 refused a limit that was
  not identical, so a journal holding such a report does not replay across
  the two;
- in a momentum run, a fill counts only on the order's account, instrument and side, when all its fills
  together come to no more than the order's quantity, and under a fill id
  no other execution has used (the same execution sent twice counts once);
  a Boost run judges its fills by the risk gate's rule instead (below);
- in a momentum run, once an order is filled in full or IBKR reports it
  cancelled or invalid, nothing more about it counts.

The engine and the reporter share this rule in one place, so with the marks the
reporter cannot count a report the engine refused. A log of rules before 1.43.0
has no marks, and there it can count one that only the engine's risk gate
refused.

A dry-run engine, momentum or Boost, records its own **synthetic** report on
each order it releases, since it never sends one (`execution.order.lifecycle`
version 3, or 5 for the Traditional IRA, status canceled, see [the engine](engine.md)). It is the engine's
decision, not IBKR's report, so it acknowledges nothing and counts no fill.
It does end the order, as it did in the engine, so a report from IBKR on
that order afterwards is one the engine refused, and it is "not read".

A **cancelled unsent release** means exactly this: the order was written
down with `send` false, never left the engine, and is over. It is not an
order IBKR cancelled, and nothing about it can still fill. For Boost it also
means the order no longer counts as shares being sold, so the next exit is
sized from the holding alone, as paper would size it ([boost](boost.md),
"In dry-run: how an exit is sized").

A Boost engine orders nothing at the moment IBKR's report about an order
arrives (ADR 0022), but it uses the report in three ways. A cancelled or
invalid sell's remainder stops counting unless IBKR lists it again in a
later second. In that case the program counts what IBKR shows until a
later check of open orders finds it gone (see
[the one sale back to 98%](states-and-kill-switch.md#the-one-sale-back-to-98)).
An order that ended with shares unfilled, or that IBKR rejected, is planned
again at the next session that decides. And two rejections in a row stop
Boost's buys until you start a fresh run ([boost](boost.md), "A refused or
unfilled order is planned again"; ADR 0026, amended 2026-10-18).
A report about an order the run did not release is refused, because only
reconciliation can explain it.

A Boost engine also reads IBKR's fills, for the same purposes, by
the risk gate's own check (`risklimit.CheckFill`) rather than the shared rule
above (it does not, for example, refuse a fill on an order already reported
cancelled). The reporter reads a Boost run's fills by that same check, so a
fill it accepts acknowledges the order, even after a cancellation, and a fill
it refuses acknowledges nothing and is paged as "not read" (below).

IBKR's report on an order carries one of four statuses: submitted (IBKR
reports it working, which is not yet a promise: IBKR's PreSubmitted maps to it and
can still be followed by a rejection, so Boost's count does not take it as the
venue accepting the order), cancel-pending (a cancel was asked for and
the order may still fill), canceled (it no longer works) or invalid (IBKR
refused it). A fill is a separate report. The word "reported" below means
one of these, or a fill.

The reporter (see [alerts and dashboard](alerts-and-dashboard.md)) reads
these states each time it runs, every 5 minutes. For every order marked to
be sent that IBKR has not acknowledged within the allowed time of its
commit, it sends one **urgent** alert, "order … not acknowledged". The
allowed time is the reporter's `-ack-within` setting (default 10 minutes,
which the shipped reporter unit does not change), so the alert can arrive up
to 5 minutes after the bound. It is one alert per order however often the
reporter runs, and it does not repeat. Once the acknowledgement is in the
log, the alert is no longer raised, and if you were already paged, one
**routine** message says "order … acknowledged".

A report the engine refused because it repeats a key at any depth or states a
key outside ASCII is different: the run stops, and the reader refuses the
whole log, so the reporter may raise no alert about the report at all. A
report nested too deep to check is different again, and what happens depends
on how deep it is. At 9998–9999 levels the socket admits it and the run
stops on the recording failure: nothing of the report is in the durable log,
and the log stays readable to its previous commit, so a later start would
accept it (at 9999 levels the end-of-run journal is not written either). At
10000 levels or more the socket rejects it as `invalid_frame`: the engine
records nothing and keeps running, and only the adapter stops. Either way,
keep both programs stopped and investigate. In every case do not wait for an
alert. Where the run stopped, use the engine's stop error and the adapter's
log; at 10000 levels or more the engine gives no stop error (stopping it
then is a clean stop that returns none), so use the adapter's stop and the
`invalid_frame` reply in the adapter's log. Then follow
[the stop sentence](restart.md#the-stop-sentence)
([engine](engine.md#an-input-that-repeats-a-key)).

A report from IBKR that the engine refused acknowledges nothing, and gets its
own **urgent** alert, "venue report … not read", once per report (it does not
repeat). That covers any report the run would read (an order status report or a
fill, in either run) that cannot be read at all, at a version the run does not
read or one that does not validate, whatever order it names: its client order
ID in the alert may be empty, because the report was refused before the order
it names was known, so check IBKR for every order around the time it was
recorded. It also covers a report about an order the run released that the rule
above does not count, or that the engine's log marks as refused
(`strategy.input.refused`, from rules version 1.43.0), such as a status report
whose IBKR order number another order already holds ([engine](engine.md), "When
two sells carry one IBKR order ID"). A log of earlier rules has no such mark, so
there that report counts as the order's acknowledgement and raises no alert. If
a mark itself is damaged, the reporter refuses the log, as it does for an order
record it cannot read, because it can't tell whether the report counted. A report that can be read about an order the run never released raises
no alert: it is reconciliation's to explain. It still stops the retirement of
every order released before it ([engine](engine.md), "A refused report from
IBKR, and the order it names"). The exception is a Boost dry run,
which sends nothing: its engine refuses every report and fill from IBKR, so
each raises the alert. A fill in a Boost run that can be read is judged by the
risk gate's own rule, and one the rule refuses raises this alert at the
reporter's next check, whether the order is acknowledged, retired or still
waiting. On an order that was retired, that you cleared as never sent, or that
a dry run released, the engine refuses every fill and every status report
(submitted, cancel-pending, canceled or invalid), even one that matches the
order, so each raises it: IBKR should never have had that order. The alert
names the order and the reason. It comes once per refused fill, even if the log
holds the same fill twice, and once per refused status report in the log. If
the order is then never acknowledged, its own "not acknowledged" alert comes as
well: two urgent pages for one order. The first check after you install the
reporter that does this also pages once for each refused fill or status report
already in the Boost run's current log that has not been paged. A cleared order
that an earlier reporter took such a report to acknowledge then counts as not
acknowledged, and can page as that too. A channel is not sent one recorded
before that channel began receiving alerts, so no page does not prove the log
holds no refused fill or status report. A fill refused before its order was
retired and recorded again afterwards can page a second time, if an earlier
reporter paged the later record. Only a log written before rules version 1.42.0
can hold that: since then the engine refuses to retire an order a refused fill
names. The reporter's other alerts keep coming: one bad report in the log does
not stop the reporter reading the rest of it. They cannot show what the unread
report would have changed, so check IBKR for the order it names before acting.

Dry-run orders are recorded with `send` false and are never sent, so they are
never acknowledged and never raise the "not acknowledged" alert.

## An order IBKR can never accept

Sometimes the adapter refuses an order before it writes "about to send", so
the order never leaves the adapter. Since the owner's decision of
2026-10-22 such an order no longer wedges the run. There are two cases. (A
third refusal, by the adapter's own check of the hard limits, is a defect to
investigate and has its own steps: [momentum](momentum.md), "The hard limits
in plain words".)

**Its session is over.** An order is a limit order for the day it was
released for: the input's recorded New York date if first recorded no later
than the next NYSE session after its close, otherwise the close's New York date
([paper trading](paper-trading.md), "A paper day"). If the adapter could not send it that day (most often because
the link to IBKR was down until the next day), it is never sent: its limit
and the engine's checks were for a day that has gone. The same holds once
that day's regular hours have ended: an order that reaches the sender at or
after its session's close (4 p.m. New York, 1 p.m. on an early close, from
the NYSE calendar the data job uses) is never sent that evening, since a DAY
order handed to IBKR after the close would work the next session on this
session's limit. Sending already ends **5 minutes before the close** (from
3:55 p.m. New York, 12:55 p.m. on an early close): an order that reaches the
sender within those 5 minutes is retired the same way, so the last order
that passes the check still has 5 minutes before the close to be handed to
IBKR (your decision of 2026-12-10; ADR 0026, amended 2026-12-10). The
adapter's message names the time the sender read and which case it was:
"reached the sender at 15:57:30 New York, within 5 minutes of its session's
16:00 close", or "... at 16:05:00 New York, at or after its session's 16:00
close".

What the margin does not cover, and the clock check that narrows it. The
sender reads the time when it checks the order, from the server's own
clock, the same clock the clock check below validates. Since 2026-12-11 (owner decision, ADR 0026) a send also needs a
recent passing clock check: IBKR's server time, which the adapter's
heartbeat asks for every 30 seconds, must have been answered on the current
link no more than 60 seconds before the check, by both the server's
monotonic clock and its wall clock (a wall clock set back since the answer,
or stepped forward past 60 seconds, counts as no check), and IBKR's time
now must be within 5 minutes of the server's clock (the tolerance of the
adapter's check of IB Gateway's clock, [IBKR adapter](ibkr-adapter.md)).
Without one the order is held, not sent: it goes out once a fresh check
passes, or is retired as session over at the cut-off. A restart, or the
link made again, starts with no check, so the order waits for IBKR's first
answer on the new link. A held order is recorded as the relay's refusal and
logged each time it is held, and pages once, as any order the venue has not
acknowledged in time. So a server clock wrong by more than 5 minutes, or a
link whose answers have stopped, sends nothing. The check is timed again at
the hand-over, after the "about to send" mark: if it is by then more than 2
minutes old (60 seconds plus a 60-second allowance for the hand-over), by
the monotonic clock or by the wall clock (a wall clock set back since the
answer counts as too old), nothing goes to IBKR and the adapter
stops for a person, who settles the order with `relay.py resolve` as for a
socket closed before the order was placed ([redelivery](redelivery.md)).
What is still not covered: a clock wrong by less than 5 minutes passes and
eats into the margin, and a call to IB Gateway that blocks inside the
hand-over itself, after that second timing, is not timed. What keeps the
clock right is the server's time service and the reporter's clock check
([server](server.md), "The clock"). The usual case is an IRA rebalance whose last sell ends by
IBKR's end-of-day cancel: that report reaches the engine after the close,
and the buys it plans are retired, never sent late. That holds however late
the report reaches the adapter: an order report (a fill, or a cancel or
refusal) dates the orders it releases by the session of the order it
reports on, read from the engine's durable log, never by when the adapter
received it. So a cancel of Tuesday's sell first received after midnight,
Friday's received on Saturday, or one received on a holiday releases buys
whose session is already over, and they are retired, never sent the next
morning on stale limits. An order released for a day with no session (a
weekend's or a holiday's morning delivery, such as a month-end close
delivered on New Year's Day) works the next session, so its report's
orders are dated by that next session and go out within it. If the adapter
cannot find that order's session in the log, it sends nothing and stops for
you ([re-delivery](redelivery.md), "What can go wrong", has the way out) (your decision of
2026-12-05; ADR 0026, amended 2026-12-05, release-dating note of 2026-12-11). A morning release for a
weekend or a holiday, as Boost's next-morning decision can be, has no
regular hours to have ended and goes out as before (your decision of
2026-12-05; ADR 0026, amended 2026-12-05).

**For ordinary expiry the adapter retires the order by itself.** Follow
[expiry and refusal](../runbooks/first-paper-order.md#d1-expiry-and-refusal)
if the adapter stops instead. It checks IBKR first, as for every order: if IBKR
shows anything under the order's client order ID, the order was sent and is
not retired. Otherwise the adapter records an `execution.order.retired`
input for the engine, reason `session over`, retired by `adapter`, with the
adapter's own words for why. That is a refusal of an order that never left
the adapter, never a cancel of an order at IBKR. For an order a fill or a
cancel released, this session test comes before the adapter's hard-limit
check ([momentum](momentum.md), "The hard limits in plain words"), so a
late-received cancel's buys are retired here, never stopped by that check;
an order that would be sent still goes through it. An order that check has
already refused stays stopped: restarting the adapter after its session
stops at the same order again until you retire it ([operator](operator.md),
"Retiring an order the adapter can never send"). Then the adapter goes on to
its next order and its next input. You get one **routine** message, "order …
retired (session over)". You are not paged for the retirement itself. A momentum sell retired with shares unsold also gets the urgent sell-ended page ([alerts](alerts-and-dashboard.md), "What pages for an IRA"; [missed rebalance](../runbooks/missed-rebalance.md), "A sell that ended without filling in full").

**IBKR can never accept it as it stands.** The order is not a limit order,
is for a fraction of a share on an account set up for whole shares, or the
stock has no IBKR contract number: none in the adapter's configuration and,
for an IRA, none recorded with the stock's mark (or the two disagree). That will not cure itself, so the adapter
**stops at that order**, every time it is started, and sends nothing more.
Because the order never reaches IBKR, the reporter's **urgent** "order … not
acknowledged" page fires for it within the usual 10 minutes, and the
adapter's stop names the order and the command to run. Find the cause, then
retire the order yourself with `relay.py retire` (see
[operator](operator.md), "Retiring an order the adapter can never send").
That records the same `execution.order.retired` input, reason `owner
retired`, with your name and your reason, and when you start the adapter
again it goes on. You then get the same routine "order … retired (owner
retired)" message; the same sell-ended page follows for a momentum sell
retired with shares unsold.

Either way, in every strategy, the engine reads the retirement as an order
that ended with nothing filled. Boost no longer waits for IBKR's word on it,
no longer counts a retired sell as shares being sold, and plans the
difference to its target again at its next decision (recorded as a re-plan
for an `unfilled` order, [boost](boost.md)). The sale back to 98% is read the
same way: nothing was sent, so its one attempt is not used up, and it is
tried again by its own rule at the next chance (the next broker reading
while what fired it still holds), as a new order with a client order ID of
its own. The reporter counts it as the engine does: a retired order no
longer awaits IBKR's word in Boost's count of rejections in a row, so the
state-at-start message never names it as a rejection that stops buys. In a
momentum rebalance a retired sell ends the rebalance's buying: its buys,
which would have been bought from that decision's prices and cash, are never
planned, and once its orders are all finished the next decision decides
afresh. A report from IBKR on a
retired order afterwards proves the retirement wrong: the engine refuses it,
which stops the adapter, and the reporter raises the "venue report … not
read" alert for it, whether or not it matches the order as released. A
broker snapshot that lists a retired order by its client order ID and
instrument proves the same, and stops the engine: for the Traditional IRA
from Momentum rules 1.47.0, and for the joint account from Boost rules
1.53.0, built, not yet installed ([boost](boost.md), "IBKR lists a retired
order"). The
routine "order … retired" message then no longer says no venue received the
order: it says IBKR reported on it, so it may have reached the venue, and
tells you to check IBKR for an order with its client order ID as orderRef
before acting on it. It names the retirement's reason code (`session over`
or `owner retired`), never the detail recorded with it, which can say the
order is never sent or that no venue received it. That holds for any report
from IBKR in the log naming
the order, read or not. It is a separate message from the plain one, so it
reaches you even when the plain message was sent
first (the usual order: the retirement is told within minutes, IBKR's report
comes later); each is sent once. A report from IBKR the reporter cannot read
at all, names no client order ID it can read, names one that matches no
order released before it (the ID may be damaged, say cut short or with a
trailing space), or states the client order ID twice or with its letters in
another case, may be about any order released before it, so every retired
order released before that report gets the "IBKR reported on it" message
too: in place of the plain one if that was not yet sent, after it if it
was. An order released after the report cannot be its subject and keeps its
plain message. The "IBKR reported on it" message ends "The venue's report is
paged separately." only when the report behind it is paged ("venue report
… not read"); a fill repeating an execution already paged so counts as
paged, though the repeat raises no page of its own. A report that can be read but names an order not released
before it raises no page of its own (reconciliation's to explain, except in
a Boost dry run, where it is paged), so the message then says the report
raises no page of its own and may be the only word of it, and to check IBKR
before acting. A
dry-run never sends an order, so the engine refuses any retirement there.
Engines before target-weight rules version 1.23.0 did not read a
retirement at all, so a journal holding one does not replay under them.

### After a refused report

A report refused for a repeated key, a key outside ASCII or a payload too deep
to check is not this case: it stops the run, and you follow
[the stop sentence](restart.md#the-stop-sentence), keeping both programs
stopped and the pending input unchanged, with no fresh run and no ended-run
settlement. The rest of this section is for an ordinary refusal.

The engine sometimes refuses a report from IBKR: a fill for more shares than
were ordered, for example, or a report at a version it does not read. It
keeps the report in its log and keeps running. The order it names may have
reached IBKR, so it must not be retired as never sent. For the sale back to
98% a retirement would allow a second sale in the same incident (ADR 0019
allows one attempt). For an order of the Traditional IRA's rebalance, it would
count the order as ended with nothing filled, although IBKR may have filled it.

Two things prevent that. Since rules version 1.42.0 **the engine refuses the
retirement** ([engine](engine.md), "A refused report from IBKR, and the order it
names"). And **the adapter stops first, held there by its pending file.** While
that file is in place, no retirement of the order reaches the engine:

- The adapter stops at the refusal (`adapter stopped: EngineRejected: the
  engine refused the input: ...`) and keeps the report in its pending file as
  the input awaiting its reply. Nothing behind it is sent, a retirement
  included.
- Started again on the same run, it stops again, on a later day too, and
  also after the engine crashed and resumed. Either it asks for the same
  report and gets the same refusal, or, for a report at an unknown version, it
  cannot read the engine's log ("cannot be read at line ..."). After a lost
  link it reconnects, sends the report, and stops.
- It retires by itself only an order it has not yet marked as about to be
  sent, while it acts on the reply that released it. An order it has sent is
  never one of those.
- `relay.py retire` and `relay.py resolve --never-sent` refuse the order:
  "the adapter has recorded no refused order for the input awaiting its
  reply". `relay.py settle-ended-run` counts it as sent, so it writes no
  never-sent settlement for it.

*Limit.* If the pending file is lost or deleted (by hand, or by restoring the
server from an older copy), the adapter no longer stops at the report, and only
the engine's refusal is left, for as long as its log holds the report. Never
delete or edit the file to get past the report.

**What tells you.** The failed adapter unit pages you, and the reporter
raises its urgent "venue report … not read". Neither the adapter's first stop
nor those `relay.py` refusals warn you that the order may be at IBKR, and for a
report at an unknown version the first stop does not name the order. Each
later start's stop on such a report does both: it names the report's input ID,
its version and the order, when the report gives one. So **treat the order as sent**: look in IBKR for its `orderRef`, in the open
orders and in the trades, before you do anything else.

**What to do next depends on the report.**

- **A report at a version the program reads** (for example a fill for too
  many shares; the stop names the order): stop the engine, cancel at IBKR
  anything still working, and reconcile. Start a fresh run with the book you
  read in IBKR. Settle the held report with `relay.py resolve --run-ended`.
  Take the whole input ID from the `id` field in the pending file because
  the stop message can mask part of it. Then start the adapter
  ([operator](operator.md), "A report on a cleared order", has the steps).
- **A report at an unknown version.** The first stop says "schema version ...
  is not the version ... this build reads", or for the Traditional IRA "is not
  one of the versions ... this build reads". On a fresh run, the adapter
  stops at every start. For a queued fill, it stops before reading the ended
  run's log and says "pending.json.outbox cannot be read: ...". For a pending
  status report, it says "the engine's durable log ... cannot be read at
  line ...". In both cases, `resolve --run-ended` refuses because it cannot
  read the ended run's log. The way out is a build that can read it:

  1. Leave the adapter stopped, and stop the engine. Treat the order as sent:
     cancel at IBKR anything still working, and manage the position there by
     hand until step 4 is done.
  2. Install the adapter and data job build that reads the version the stop
     names, and an engine that reads it: the engine first, then the adapter
     and the data job. After a rollback, that is the newer build that was
     rolled back from.
  3. Start a fresh run and state the book you read in IBKR, after the order.
     Always state it here: a fresh run that takes the old run's last close
     does not count what the refused report says.
  4. Settle the held report with `relay.py resolve --run-ended`. Take the
     whole input ID from the `id` field in the pending file because the stop
     message can mask part of it. Then start the adapter ([operator](operator.md),
     "A report on a cleared order", has the commands).

  If no build reads that version, the adapter wrote it by mistake. Then there
  is no restart until a reviewed fix that reads it is installed: stay
  stopped and manage the position by hand until then. The same holds for a
  report at a version the program knows whose content it cannot read (the
  stop then names no build to install). Don't edit the log or the pending
  file.

**Before you approve a fresh run**, know that a sale back to 98% made for the
margin alarm while the account was Normal belongs to no incident. `operator
approve` says that the run "ended normal". When the engine refused a report on
the sale, it also prints `CHECK IBKR FIRST` with the sale's order ID, and it
writes no approval until you state the book
([operator](operator.md), "A refused report on a sale"). The approval file
itself states nothing of the sale, so the fresh run does not know of it. If
the alarm turns urgent again there, the fresh run can sell again, sized from a
new IBKR reading. So make sure the first sale is filled or cancelled at IBKR,
and that the book you state includes it.

**Which versions the adapter reads.** Every version it has ever written for a
fill or a status report, not only today's, so an ordinary version change does
not stop a restart: the earlier runs' logs still hold the old version. The
list is in `adapter/marketdata/kinds.py` (`VENUE_REPORT_VERSIONS`): fills 5
(whole shares) and 6 (fractional), status reports 2 and 4. A report at any
other version, or at a version that disagrees with its quantity scale, stops
the start and the settlement, ends no order, and its shares are never counted
in the book the adapter compares a reading with. When a version changes,
install the engine first, then the adapter, and roll back in the opposite
order, never to an adapter that cannot read a log the chain still holds.

## Why

Journal-before-send (ADR 0027) means an order on disk is only *possibly*
sent. Without a check, an order that was lost between the engine and IBKR
would sit unnoticed until the next reconciliation. ADR 0019 asks that every
incident reach a person; an order IBKR never acknowledged is one.

## The rules and their sources

- ADR 0027 §4: durable means possibly sent.
- ADR 0022: an order lifecycle report is recorded evidence, not a decision.
- ADR 0026, Consequences: a target-weight order is a limit order, reported at
  lifecycle version 2 and fill version 5; at versions 4 and 6 for an account
  on D7-F, as the Traditional IRA is.
- ADR 0019, "Alerting": every incident reaches the owner, once.
- The owner's decision of 2026-12-05 (ADR 0026 and ADR 0019, amended
  2026-12-05): an order goes out only within its session's regular hours;
  one reaching the sender at or after the close is retired as session over.
  The owner's decision of 2026-12-10 (ADR 0026, amended 2026-12-10): a
  5-minute pre-close send margin, so one reaching the sender within 5
  minutes of the close is retired the same way.
  An order report dates its releases by the session of the order it
  reports on, however late it arrives (ADR 0026, amended 2026-12-05, release-dating note
  of 2026-12-11).
- The owner's decision of 2026-10-22 (ADR 0026, point 2, "Boost", amended
  2026-10-22): an order whose session is over is retired by the adapter and
  reported as a routine notice; one IBKR can never accept stops the adapter
  and is retired by the owner. Every retirement ends the order with nothing
  filled, the sale back to 98% included, which spends no attempt (ADR 0019,
  amended 2026-10-17, reading 4, as refined 2026-10-22).

## The tests

- `internal/report`, `TestAReleasedOrderIsCommittedThenReleasedThenAcknowledged`.
- `internal/report`, `TestAFillAcknowledgesAnOrder`.
- `internal/report`, `TestOnlyAReportTheEngineReadsAcknowledgesAnOrder`: a
  report with other figures, or a fill larger than the order (in a Boost run
  the gate refuses it, and it is unread), acknowledges nothing; a limit differing by a rounding
  error does.
- `internal/report`, `TestEveryReportTheEngineRefusesIsUnread`: a lifecycle
  report at another version, fills past the order's quantity in total, a
  reused fill id, and a report on a finished order each raise the "not read"
  alert.
- `internal/event`, `TestOrderReportsReadsAReportAsTheMomentumRunDoes`: the
  shared rule itself.
- `internal/report`, `TestAnUnreadVenueReportRaisesItsOwnAlertOnce` and
  `TestOrderLifecyclesReadsOnlyWhatItCanRead`.
- `internal/targetweight`, `TestBoostRecordsAReportOnlyForAnOrderItReleased`
  and `TestMomentumVenueReportRules`: the engine accepts a limit within half a
  cent and refuses one a cent away.
- `internal/report`,
  `TestAnOrderNotAcknowledgedInTimeRaisesOneAlertThatItsAcknowledgementClears`.
- `cmd/reporter`,
  `TestTheReporterAlertsOnceOnAnUnacknowledgedOrderUntilItIsAcknowledged` and
  `TestTheAcknowledgementBoundMustBePositive`.
- `internal/report`, `TestABoostFillAcknowledgesAnOrderByTheGatesRule` and
  `TestAnUnreadableBoostFillPagesByItsInputID`: a Boost fill the gate refuses
  acknowledges nothing and is unread, and one that cannot be
  read pages as not read, keyed by its input ID, even on an acknowledged
  order.
- `internal/report`, `TestEveryFillTheBoostEngineRefusesPagesOnce`, and
  `cmd/reporter`, `TestARefusedBoostFillIsPagedAtOnceAndOnlyOnce`: each fill
  the Boost engine refuses pages once with its order and the reason, before
  or after the order is acknowledged or retired, however often the reporter
  runs, and again only to a channel that failed; an accepted fill never does.
- `internal/report`, `TestEveryStatusReportOnABoostOrderNeverSentPagesOnce`, and
  `cmd/reporter`, `TestAStatusReportOnADryRunsOrderIsPagedAtOnceAndOnlyOnce`:
  each status report on a Boost order you cleared as never sent, or one a dry
  run released, pages once and acknowledges nothing, matching the order or not;
  a matching one on a working order acknowledges it and does not page.
- `internal/report`, `TestEveryVenueReportInABoostDryRunPages`: any report or
  fill in a Boost dry run pages, even on an order the run never released.
- `internal/report`, `TestAVenueReportAfterTheOwnersClearanceIsUnread` and
  `TestASyntheticReportAcknowledgesNothing`: the same in a momentum run, by
  the shared rule.
- `internal/report`, `TestAFillOnAnOrderNeverSentUsesUpNoFillIDInTheStanding`:
  a fill the engine refuses on a cleared or retired order moves nothing in the
  count of rejections the state-at-start message reads.
- `cmd/reporter`, `TestAnUnreadVenueReportDoesNotSilenceTheOtherAlerts`: an
  unreadable report raises its own alert once and the unacknowledged-order
  alert still reaches you.
- `adapter/ibkr`, `test_sender.py`'s `RegularHoursTests` and
  `test_relay.py`'s `test_buys_released_after_the_close_are_retired_never_sent_late`,
  `test_buys_released_within_the_pre_close_margin_are_retired_never_sent`
  and `test_buys_released_before_the_pre_close_margin_are_sent_as_today`: an
  order reaching the sender within 5 minutes of its session's close or after
  it (from 15:55:00, or 12:55:00 on an early close), is retired as session
  over and never handed to IBKR; one at 15:54:59 (12:54:59) is sent; a
  morning release (about 06:05 New York), a weekend's or a holiday's
  included, is unaffected. The sender `make_sender` builds, the one the
  adapter runs, keeps the 5-minute margin; a margin that is not a positive
  whole number of seconds under 3 hours 30 minutes (an early close's regular
  hours) is refused when the sender is built, so the adapter does not start.
- `adapter/ibkr`, `test_relay.py`'s
  `test_buys_a_cancel_first_received_after_midnight_releases_are_retired`,
  its Saturday, holiday and next-morning-fill companions,
  `test_buys_a_cancel_in_its_orders_session_releases_are_sent`,
  `test_a_report_ending_an_order_the_log_does_not_hold_sends_nothing`,
  `test_an_order_with_no_session_it_was_released_in_is_settled_never_sent`,
  `test_buys_a_sell_released_on_a_day_with_no_session_releases_work_its_next_session`,
  `test_buys_a_no_session_days_sell_releases_after_its_next_sessions_close_are_retired`,
  `test_a_resend_of_a_no_session_days_sells_buys_is_dated_by_the_session_it_works`,
  `test_a_morning_close_delivery_recorded_the_next_day_is_sent_as_before`,
  `test_an_order_reports_send_is_dated_by_the_session_of_the_order_it_ends`,
  `test_released_sessions_follow_a_chain_of_reports` and
  `test_a_resend_of_an_order_a_report_released_is_dated_by_the_order_it_ends`,
  and `test_loop.py`'s `test_the_relay_dates_a_reports_releases_by_the_engines_log`:
  an order report's releases are dated by the session of the order it
  reports on (the next session for an order released on a day with none),
  so ones received after that session are retired, one whose session cannot
  be found is never sent, and a close delivered the next
  morning is unaffected.
- `internal/report`, `TestARetiredOrderIsARoutineNoticeNeverAPage`: a
  retired order gets one routine notice and is never paged as
  unacknowledged; a retirement the engine refuses retires nothing; a report
  on a retired order afterwards is "not read".
- `internal/report`, `TestEveryVenueReportOnARetiredOrderPagesOnce`, and
  `cmd/reporter`, `TestABoostFillPastARetiredOrdersQuantityIsPagedOnce`: any
  report or fill naming a retired order, matching it or not, pages once
  however often the log is read.
- `internal/report`, `TestARetiredOrderIsNoRejectionInTheStanding`: a
  report on a retired order is no rejection on the state-at-start message.
- `internal/targetweight`, `TestBoostVerdictsRetireAnOrderNeverSent`: Boost's
  count, shared by the engine and the reporter, takes a retired order off
  the orders awaiting IBKR's word and refuses one IBKR has named.
- `internal/event`, `TestOrderReportsRetiresOnlyAnOrderNoVenueReceived` and
  `TestTheIBKRAdaptersRetirementIsReadByOrderReports`: the shared rule, and
  the adapter's own retirement read by it.
- `internal/targetweight`, `TestARetiredOrderIsReplannedAtTheNextDecision`,
  `TestARetiredSellIsNoLongerCountedAsBeingSold`,
  `TestARetirementOfAnOrderAVenueMayHaveIsRefused`,
  `TestAVenueReportOnARetiredOrderIsRefused`,
  `TestARunWithARetirementIsByteIdenticalAndReplays`,
  `TestARetiredOrderIsRecoveredAsTheFullRun`,
  `TestARetiredOrderSurvivesARecoveryFromAWithheldDecision`,
  `TestRetiredOrdersEndARebalanceInProgress` and
  `TestRetiringARebalancesSellsNeverStartsItsBuys`.
- `internal/targetweight`, `TestARetiredSaleBackTo98IsReattempted`,
  `TestARetiredUrgentSaleReleasedOutsideADecisionIsReattempted`,
  `TestAVenueReportOnARetiredSaleIsRefused`,
  `TestARetirementOfASaleAVenueReportedOnIsRefused`,
  `TestADecisionRecordsTheSaleItsOwnSessionAttempts` and
  `TestARunsOwnSaleRetiredAfterARestartIsAttemptedAgain`;
  `internal/risklimit`, `TestARetiredSaleSpendsNoAttempt`,
  `TestARetiredUrgentSaleIsAttemptedAgainWhileTheAlarmIsUrgent` and
  `TestARunsOwnLiveSaleIsHeldAsItsOwnAfterARestart`;
  `internal/restart`, `TestReadEndStateFindsWhatAFreshRunMustBeToldOf`: a
  retired sale back to 98% spent no attempt and is tried again as a new
  order.
- `internal/targetweight`, `TestARecoveredSaleAVenueNamedWorksOnAsInTheFullRun`
  and `TestARecoveryReadsADecisionRecordedAtVersion7`; `internal/risklimit`,
  `TestARunsOwnLiveSaleAVenueNamedIsRestoredWithItsExecutions`: a sale back
  to 98% IBKR acknowledged or part filled is kept, filled as far as it was
  and named as it was, by a run restarted from a decision, so IBKR's later
  reports on it are read and it is not tried twice
  ([states and the kill switch](states-and-kill-switch.md)).
- `internal/targetweight`, `TestARecoveredPartFilledSaleCountsEachExecutionOnce`:
  an execution of that sale IBKR sends again after the restart counts once,
  its commission with it.
  `TestAVenueReportGivingAnotherOrderTheRecoveredSalesVenueIDIsRefused`: a
  report giving another order the sale's IBKR order ID is refused when it
  arrives. `TestARefusedRecoveryRestoresNothing`, and `internal/risklimit`,
  `TestARecoveryIsRestoredWholeOrNotAtAll`: a decision refused for any part
  of what it restores restores none of it.
- `internal/targetweight`,
  `TestALateFillOfAnEndedSaleIsReadAfterARestartAsInTheFullRun`,
  `TestARedeliveredFillOfASaleFilledInFullIsReadAfterARestart` and
  `TestAFillAnEndedSaleCannotHoldIsRefusedAfterARestartAsInTheFullRun`;
  `internal/risklimit`, `TestARunsOwnEndedSaleIsRestoredAndReadsALateFill`
  and `TestARestoredOwnSaleThatEndedStatesHowItEnded`: a sale back to 98%
  that had ended, or filled in full, when the decision was recorded is kept
  by a run restarted from it, so a late fill after its cancel counts once,
  a fill IBKR sends again counts nothing, a later status report is read,
  and a fill the sale cannot hold is refused as in a run that never
  restarted ([states and the kill switch](states-and-kill-switch.md)).
- `internal/report`,
  `TestABoostRetirementOfAnOrderTheCountDoesNotHoldIsReadByItsOwnRule` and
  `TestARetirementOfAnOrderTheVenueNamedLeavesItsRejectionCounted`.
- `adapter/ibkr`, `RetireTests`:
  `test_an_owners_retirement_a_stop_left_unfinished_is_finished_and_never_sent`
  and `test_never_sent_is_refused_for_an_order_ibkr_can_never_accept`.
- `adapter/ibkr`, `RefusedVenueRecordTests`, with the real engine: after it
  refuses the first report on a sale back to 98% (a fill past its shares, or a
  fill or status report at an unknown version), the adapter stops, and stops
  again at a restart the same day and the next, and after the engine crashed
  and resumed; a lost link, a retirement already queued behind the report, and
  the owner's commands send no retirement either. A fresh run starts the
  adapter again after the fill past its shares, and after either report at an
  unknown version only once the adapter lists that version (a stand-in for
  installing another build); the sale is placed once in all.
- `adapter/ibkr`, `test_report_versions.py`: a version changed without keeping
  the old one fails; old and new versions are both read; an unknown one is
  refused at the start, in a settlement and in the book, naming the way out;
  a broken hash chain, another final hash and a known version that does not
  validate are still refused.
- `adapter/ibkr`, `RefusedIraRecordTests`: the same for an order of the
  Traditional IRA's rebalance, the fresh run and the lost link apart, which are
  not tested there.
- `cmd/engine`, `TestABoostEngineRecordsTheAcknowledgementOfAnOrderItReleased`
  and `TestTheLogRecordsAnOrderCommittedThenReleasedThenAcknowledged`: a real
  paper engine, fed over its socket, records the order and its states.

## What can go wrong, and what the program does then

Alerts come from the reporter, whose urgent alerts do not repeat; see
[alerts and dashboard](alerts-and-dashboard.md) for how they reach you.
`<account>` is the account name in the configuration, such as `joint`
([glossary](glossary.md), "Account names").

| What you see | What the program does | What you do |
| --- | --- | --- |
| Urgent alert `<account>: order <client order ID> not acknowledged`; its text says either that no input followed the order or that the adapter has it | The reporter alerts once, when the order has gone unacknowledged for 10 minutes (the default) from its commit. No input followed: the order is committed and no later input is on disk, so the adapter may never have received it (a crash right after the engine wrote it). The adapter has it: the order is released, so it was sent and lost, or is still waiting at the adapter. | Look in IBKR for an order whose `orderRef` is the client order ID **before** placing anything by hand: a second order with the same tag is one reconciliation cannot explain. No input followed: make sure the adapter is running; on reconnect it asks the engine for that reply again and sends the order once ([re-delivery](redelivery.md)). The adapter has it: if IBKR shows nothing and the adapter is stopped on the order, follow the adapter's stop in [re-delivery](redelivery.md), "What can go wrong". |
| Routine message `<account>: order <client order ID> acknowledged` | IBKR's report on the order is now in the log and was read by the engine. The earlier "not acknowledged" alert is cleared. It is sent once, and only if you were paged. | Nothing. |
| Routine message `<account>: order <client order ID> retired (<reason>)`, where the reason is `session over` or `owner retired` | The order was retired: by the adapter, because its day ended before it could be sent, or by you, with `relay.py retire`. The text names the order, who retired it, when, and why. The engine has read the retirement, so it re-plans at its next decision. For Boost, and for any run whose strategy the reporter does not know, the text gives the reason code (`session over` or `owner retired`) in place of the detail recorded with it, which can say the order is never sent; it says the engine recorded the retirement and that the order may have reached IBKR, and asks you to check IBKR open orders and executions by orderRef: a broker listing the message does not read may have named the order ("retired", above). From Boost rules 1.53.0 (built, not yet installed) a listing the engine reads after the retirement stops it ([boost](boost.md), "IBKR lists a retired order"). For the Traditional IRA the plain text says no venue received it, with the detail. The message is sent once, whether or not the order was paged as "not acknowledged" first, and it answers that page. | Before acting, check IBKR open orders and executions by orderRef (the client order ID), since the order may have reached IBKR, and never approve a fresh run from this notice alone; heed any page saying approval from this history is blocked, and if it was retired because its session was over, find out why it could not go out on its day (usually the link to IBKR was down; see [paper trading](paper-trading.md)). The instruction is the same for every account, as the title is. For `owner retired`, nothing more once IBKR shows no such order. A momentum sell retired with shares unsold also gets the urgent sell-ended page: follow it ([missed rebalance](../runbooks/missed-rebalance.md), "A sell that ended without filling in full"). If IBKR ever shows an order under that client order ID, the retirement was wrong: the adapter stops ("was settled as never sent, but IBKR shows"), so follow [re-delivery](redelivery.md) and reconcile. |
| Urgent alert `<account>: venue report <input> not read` | The log holds a report from IBKR that the engine refused: it is at a version the run does not read, does not validate, does not describe the order it names as it was released, takes it past its quantity, reuses a fill id, arrives after the order finished, is about an order that was retired or that you cleared as never sent, gives the order an IBKR order number another order already holds, or comes in a Boost dry run or on an order a momentum dry run released. It acknowledges nothing. The reporter alerts once per report and goes on with its other alerts. The client order ID in the text may be empty. | Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it; otherwise look in IBKR at the order this report names in the full text, or at every order around the time the full text gives when the ID is empty. For Boost's automatic sale back to 98%, check executions too. The order may have ended unfilled. Follow [Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely) before any hand sale. If that order's "not acknowledged" alert is also open, treat the order as unconfirmed and follow that alert first. If the text says the order was cleared or retired as never sent, IBKR received it after all: reconcile the account with IBKR and start a fresh run ([boost](boost.md)). |
| Urgent alert `<account>: operator clearance <input> not read` | On a Boost account, the log holds a clearance you journalled that the engine did not apply because the record is unreadable: it is at a version the run does not read, does not decode, or does not validate (for example, it names an order twice). It clears nothing, so each order it names still counts as awaiting the venue's word. The text names the clearance's orders when they can be read. One alert per clearance on every channel. | Read the order IDs this clearance names in the full text, check which of them IBKR never received, then journal a corrected clearance. |
| Urgent alert `<account>: operator clearance <input> refused` | On a Boost account, the log holds a clearance you journalled that the engine's rule refuses as a whole: it names an order this run never released (or one the named decision did not release), an order the venue has already named, or it is for another account. It clears nothing, so each order it names still counts as awaiting the venue's word. The text names the clearance's orders when they can be read. One alert per clearance on every channel. | Read the order IDs this clearance names in the full text, check which of them IBKR never received, then journal a corrected clearance. |
| The engine refuses a lifecycle report naming an order "which this run did not release" | IBKR reported an order this run never released, for example one left working by the previous run. The engine applies nothing from it, and the reporter raises no alert for it, except in a Boost dry run, where it is paged as "not read". It is reconciliation's to explain. | Follow [reconciliation](reconciliation.md) and `docs/runbooks/reconciliation.md`. |
| No alert ever fires in dry-run | Expected: dry-run orders are recorded with `send` false and never sent, so none is ever waiting for IBKR, and the engine's own synthetic report acknowledges nothing. | Nothing. |

A fresh Momentum run carries the client order IDs of every order still
unfinished at the end of the approved log. The approved run may have
released the orders itself or carried them in from an earlier run. If it
carried them in, take the IDs from the carried rebalance in the approved
log. In both cases, check IBKR's executions against `journal-query fills`
on the releasing run's log.

The fresh run never released those orders, so it refuses IBKR's fills and
status reports for them. A report naming such an order raises no "not read"
alert. Later months stay blocked until you clear the decision and exactly
those IDs (ADR 0026, point 5). Follow
[A restart mid-rebalance](../runbooks/missed-rebalance.md#a-restart-mid-rebalance)
to settle the orders at IBKR and record the clearance before starting the adapter.

The reporter reads a Boost run's fills by the same rule as the risk gate.
An accepted fill acknowledges its order, and a refused one acknowledges
nothing and raises the "not read" alert.
