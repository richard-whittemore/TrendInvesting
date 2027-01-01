# Restarting an engine

*For the owner. When an engine stops, how it starts again, and why you are
the one who starts it.*

## The rule

You decided this on 2026-10-16:

- **After a crash, the engine resumes.** It reads its durable log, rebuilds
  exactly where it was, and carries on with the same run.
- **After anything else, it starts a fresh run, and only once you approve.**
  "Anything else" is: you stopped it, the server rebooted, you are taking
  the account out of Halted, you installed a new build, or you cleared a
  rebalance that stopped midway.

systemd never restarts an engine, and engines do not start at boot. Every
start is a step you take, written down in `docs/runbooks/durable-log.md`,
"Restarting an engine": you write `TI_RUN`, `TI_AS_OF` and
`TI_RESTART_ARGS` in the account's `run.env`, then `sudo systemctl start
ti-engine@<instance>` ([engine](engine.md), "How it is started").

A normal server shutdown sends SIGTERM. After a deliberate stop or normal
reboot, approve a fresh run even if the engine failed to write its journal
and left no stopped mark (ADR 0027, amended 2026-10-17 and 2026-12-15).
After a power cut or hard reset, check [the stop sentence](#the-stop-sentence)
and [the service journal](#what-the-engine-cannot-tell). If the journal is
incomplete or lost, treat it as not a crash. Resolve all stop conditions
before approving a fresh run.

## Why

A crash is the one case where the log is the whole truth: the engine stopped
mid-stride and the log says exactly where. In every other case something
happened between the old run and the new one (a person decided something, a
new program, a reboot during which the market moved), so the engine must not
quietly carry on as if nothing had. A fresh run starts from what you have
checked and approved, and the approval is recorded as the run's own input,
so the record shows who allowed the restart, what they looked at, and what
state the account was in.

The [version 1 account state record](../account-state-v1.md), strict
decoder, [read-only Go helper and Python handoff](engine.md#account-state-in-tests)
are test-only. The engine does not write these records yet. Restart and
approval checks are unchanged.

Through the requested input, the helper requires the configuration to
stand alone and each later group to end in one version 1 state linked
to its input and predecessor. It checks refusal marks and stops on a
processing failure or stopping refusal. No running reader calls it.
The first restart reader still needs the full version allowlist
([ADR 0030 §6](../adr/0030-engine-written-state.md#6-slices)).

## When the engine refuses a broker snapshot or reconciliation

From rules 1.46.0, refusing `account.broker.snapshot` or
`account.reconciliation` stops the engine for a person to investigate.
The log keeps the input and its `strategy.input.refused` mark. The engine
applies no later input.

From rules 1.47.0 the Traditional IRA's engine also refuses a broker
snapshot that lists an order it already retired as never sent: the listing
shows the retirement was wrong ([momentum](momentum.md), "IBKR lists an
order, and its retirement"), and from Boost rules 1.53.0 (built, not yet
installed) the joint account's engine does too, by the same exact match
([boost](boost.md), "IBKR lists a retired order"). It stops the same way.
Check and cancel that order at IBKR before anything else. A restart's
read-back applies the same rule to a Boost log, so a listing left without
its mark (the run stopped before the mark was written) is refused too: a
fresh run's `-approval` and `operator approve -log` stop for a person on
that log, whatever rules version wrote it (ADR 0026, note of 2026-12-26).

From Momentum 1.48.0 this also applies when an open-order row repeats a
field or the IRA snapshot lists a `tw-` ID without an earlier release in
this run ([Momentum listing checks](momentum.md#ibkr-lists-an-order-and-its-retirement)).
A received refusal ends delivery. A lost reply can cause one reconnect
retry. A committed refusal still stops the run and cannot be applied twice.

**Neither the engine nor the adapter will start on that log.** This blocks
`-resume` and a fresh run even if the approval states a starting book.
`operator approve -log` writes no fresh run's approval from that log
either, for Boost or an IRA, with or without a stated book. The message
names the log and the refused observation.

**Stop for a person.** Keep the engine and adapter stopped, and keep the
log and the adapter's pending input unchanged. There is no built route on
from this log yet. Do not start from an older log or as a first run: why is
set out below, after the refusal marks ("Keep the engine and adapter
stopped for a person to investigate").

**Any refusal mark that cannot be fully validated also stops both starts
for a person**, even on a fill. The engine and adapter check each committed
`strategy.input.refused` record against its own group. It must be a
decision with a valid version 1 refusal or version 2 processing failure.
Each top-level payload field must appear exactly once, and a payload with
more fields than the four a processing failure has is refused. The engine
stops reading it at the fifth field, however long it is; the adapter reads
the whole payload and refuses its set of fields. Its reason must not be blank: a reason of only spaces,
tabs, line breaks or the separator characters U+001C to U+001F is refused.
The engine also refuses a payload that is not valid UTF-8 text or holds a
lone surrogate escape (such as `\ud800` without its pair), which it would
otherwise read as the replacement character. The mark's `input_id` and
`input_type` must match the group's input, and its envelope's
`causation_id` must be that input's ID. A mark recorded as an input fails
this check too (see [A refusal mark recorded as an input](#a-refusal-mark-recorded-as-an-input)). The adapter stops as soon as the group commits, regardless
of which other inputs appear before or after it.

**A log with a complete line that repeats a key stops both starts for a person**,
whatever record the line holds. Every log in the folder is read in full
first, and the reader refuses the whole log when any object in a complete
line, at any depth and inside lists too, states a key twice. That covers a
key in another letter case, an escaped spelling of the same key, and any key
outside ASCII. The line can be committed or not. A repeated key can leave
the record readable and its chain intact while an earlier copy says
otherwise, so the reader refuses the log instead of reading the last copy.
The message names the log, the line and where the key is, never a value,
and says to stop for a person, keep the log unchanged where it is, and not
quarantine, edit, delete or restore over it (`docs/runbooks/durable-log.md`,
"A log that repeats a key"). From Boost rules 1.50.0 and Momentum rules 1.51.0 the live engine checks
the same way before it reads an input: an `account.broker.snapshot`,
`account.reconciliation`, `execution.fill`, `execution.order.lifecycle`,
`execution.order.retired` or `operator.rebalance.cleared` whose payload
repeats a key at any depth, states a key outside ASCII, or nests deeper than
9997 levels is refused whole, before any check reads it. The engine stops.
A fill or order status so refused names every order released before it,
so none is retired as never sent ([engine](engine.md#an-input-that-repeats-a-key)).
When the input and its `strategy.input.refused` mark each fit a durable
log line, the engine commits them together and both starts refuse the log.
If the mark exceeds both 8 MiB line limits, the log ends at the previous
commit and no journal is installed. The log cannot block a restart on
this refusal. Follow [the stop sentence](#the-stop-sentence) even when
the prefix reads cleanly.

A clearance from the operator inbox is
refused earlier, before it is recorded: the inbox does not decode a file
that repeats a field or is not the record the operator tool writes, so the
run stops with `engine: operator record <file> cannot be decoded`, no input
or mark is committed, and the file stays pending; keep it unchanged. 9997 is the deepest payload whose log line,
three objects deeper, a later start can read back; a deeper one the socket
admits is not written to the durable log at all, so neither it nor its mark
is committed there: the run stops on the recording failure, the durable log
reads clean to its previous commit, and the next start does not refuse it by
itself. The end-of-run journal's records enclose the payload in two
objects, so what it holds depends on the depth: at 9998 levels the journal
is written and holds the input and its version 1 mark (keep it unchanged);
at 9999 levels, the deepest the socket admits, the journal write fails
too, no journal is installed, and the stop error adds `the journal was not
written; the durable log <log> holds the decisions committed before the
failure`. Recovery establishes where the log ends. A payload of 10000 levels
or more is rejected by the socket as `invalid_frame` before the check,
records nothing and does not stop the engine; only the adapter stops on
that reply. Stopping the engine then is a clean stop, which writes the
journal and appends the clean-stop mark to the log: an expected change,
not tampering. The stop sentence below still applies. Where the run
stopped, the stop message, the adapter's pending input and any such journal
are the evidence; at 10000 levels or more the engine gives no stop message,
so the adapter's stop, the `invalid_frame` reply in the adapter's log and
its pending input are.
The durable log reader's repeated-key check also covers the bytes the reader keeps but
does not decode in full: an incomplete or oversized header or line, the
partial line at the end of a log, and anything after a clean stop's mark.
A repeat found there stops for a person in the same way, ahead of a torn
tail, a clean stop and damage, so a partial line shaped like the mark that
repeats a key is never resumed as a crash. The check stops at the first
bytes that are not JSON; bytes past that point, or past the prefix the reader
keeps of an oversized line (its first 8 MiB and one byte more, newline
excluded, for a complete line as for a partial line at the end of a log),
keep their outcome below. A line with anything else after
its object is refused as damage.
A partial line at the end longer than 8 MiB is damage too, even one that
begins with a clean stop's mark, but when the log's committed records hold a refusal that stops both starts, that refusal
answers: the engine says `<log> refuses a start: the run stopped for a person
at ...` and stops, whichever log that is. Every start reads every log in the
folder first, so the message ends `...; every log in the directory is read to
find the latest run, so no start goes on`. An older log behind a newer run
stops every start the same way, and is never set aside. That stop answers
ahead of any other log in the folder that cannot be read or is damaged, so
no message advises setting either log aside.

#### The stop sentence

**If this log holds, or may hold, a stopping refusal, do not use the steps
below, whichever message, row or section sent you here, even if the log
reads back.** This sentence comes before every other instruction, including
one that says a fresh run, a resume or another row takes precedence: the
engine manual's rows for a duplicate top-level key, a decision timeout and
an unwritten journal included. A stopping refusal is held or suspected when
any of these exists: a `strategy.input.refused` mark that stopped its run,
whether intact, torn or missing; the engine's stop error naming a refused
input, or a recording failure on one (`journalctl -u ti-engine@<instance>`);
a refused reply that identifies a stopping refusal, or any refusal not yet
explained, since an ordinary refusal also stops the adapter; or a decision
timeout, an abandoned decision, a frame refused while a decision ran, or a
recording failure, while the adapter's pending input is an
`account.broker.snapshot`, `account.reconciliation`, `execution.fill`,
`execution.order.lifecycle` or `execution.order.retired` not yet shown to be
free of a repeated key, a key outside ASCII and deeper nesting than the
engine checks. This holds even if no byte of that input reached the log: a
log that reads clean to its last commit, and a missing mark, rule nothing
out, and the pending input and end-of-run journal may be the only evidence.
Keep both programs stopped. Keep the log, pending input, outbox and journals
unchanged. Do not settle the pending input as from an ended run, start a
fresh run, resume, or move a log. Follow `docs/runbooks/durable-log.md`, "A
log that repeats a key", steps 1-3. If the log is already in the quarantine
folder, leave it there and go no further. The ordinary procedure applies
only once every indication above is resolved: each refusal shown to be
ordinary, and a pending input shown clean only where that unchecked input
was the sole reason for suspicion. A clean pending input alone clears
nothing else: a broker snapshot free of repeated keys can still be a
stopping refusal (one listing an order already retired, for example), and
a recording failure can leave its mark out of the log.

**Keep the engine and adapter stopped for a person to investigate. Do not
use the quarantine procedure until a recovery route for this case is built.**
Leave the log in place and preserve the adapter's pending input unchanged.
Do not start from an older log or as a first run.

An older log can omit a halt, a sale attempt, Boost's latch or an unfinished
IRA rebalance. Checking holdings, cash, executions and open orders at IBKR
cannot establish all of that state. Approving another run against the same
earlier log can also reuse the stopped run's approval ID and cause the
adapter to retry its pending input.

**A stale sequence can leave the engine running.** After a crash before
the snapshot commits, the adapter retries the same input on a verified
resume. If the sequence is unchanged, the usual listing checks apply.
If an operator or Flex input committed ahead of it, the saved sequence
is stale. The engine rejects it with `non-contiguous sequence` before the
strategy sees it. The adapter stops but the engine can keep running.
There is no durable snapshot refusal to block a fresh approval.

While the engine is running, an identical redelivery of a committed input
gets the saved answer.
Changed content under the same ID also fails before the strategy, with
no new log group. On either a stale sequence or conflicting content,
**stop both programs and investigate**. Preserve the logs, outbox,
pending input and its `.run` file unchanged. Check IBKR and open an issue.
Do not resequence, discard the input with ended-run settlement or start
a replacement run.

## A listing that could name the sale

A Boost incident's sale back to 98% is tried once. A released sale stays
attempted unless it is retired as never sent (ADR 0019, amended
2026-10-17, reading 4). A broker snapshot recorded after that release
lists IBKR's open orders. If the listing cannot show which orders it
holds, the sale may be on it, so no approval can say the sale was never
sent.

So `operator approve -log` refuses the log when a snapshot recorded after
the release of the incident's sale, or of an order named in the
`-never-sent` file it is given, has an open-order listing as below. The
engine's own approval check repeats the refusal only for what the approval
carries: the incident's sale and the settlements carried with it. A
settlement of any other order (in a run with no incident, say) is checked
by `operator approve` alone, so keep the settlement file and always supply
it. The listing refuses when it:

- is left out, `null`, or declared unreadable (`"unreadable"` lists
  `open-orders`). An absent or `null` declaration is accepted; any other
  must be a list of recognised component names in strictly ascending
  order, or the listing refuses;
- is in a snapshot at a schema version this engine does not read, even one
  that looks clear;
- does not decode (a number where an account, client order ID or
  instrument belongs, a list that is not a list, or a row that is a
  number, text, `true`, `false` or a list instead of an object), or has a
  `null` row or one that does not decode as a broker order;
- has no account, or a row without a client order ID or instrument, or one
  that is empty, blank or has spaces around it;
- states any field of the snapshot, or of a row, twice, even in another
  case;
- spells the account, the `unreadable` declaration, the list, or a row's
  client order ID or instrument in another case (such as `Unreadable`),
  which the engine would still read as that field; or
- holds an account, client order ID or instrument that does not decode
  exactly (invalid UTF-8, a lone surrogate escape, or the replacement
  character itself).

The refusal reads `engine: the sale attempt in <log> cannot be read back:
broker snapshot <input> may list order(s) <ids>, released before it, but
the open-order listing <why>`. The tool writes no approval file and the
engine does not start. The first such listing decides. A later clear
listing, a retirement, a `-never-sent` settlement, `-sale-attempted`, a
stated book or `-clear-incident` does not change the refusal. A listing
recorded before the sale's release does not refuse the log, and nor does
one in a log with no incident and no `-never-sent` file. One exception:
in a log that is checked, a snapshot that does not decode as a broker
snapshot at all (a number where an account, client order ID or instrument
belongs, a list that is not a list, or a row that is a number, text,
`true`, `false` or a list, as in `"open_orders":[1]`) refuses the log even before the release, with the
decode error as the reason.

**Keep the adapter and engine stopped.** Leave the log, the adapter's
pending input and any `.never-sent` file in place. Check IBKR's open
orders, order history and executions by orderRef for each order named.
A reporter page on such a history names, as the earlier sales to check,
at least the incident's sales the tool names, but not the other orders
the tool lists from a `-never-sent` file: with two of the incident's sales
released before the listing (the first retired, then a second), both.
It can name more: the tool stops at the first such listing, so a sale of
the incident released after it, with another such listing following, is
named on the page but not in the tool's refusal. Check every order the
tool names and every order the page names.
Keep the log and what IBKR shows private, on the server: the code
repository is public, so never paste a log, account data or IBKR's orders
and executions into an issue there. Open an issue that only describes the
refusal: the log's file name, the snapshot's input ID and the orders named,
with any account number replaced by `<account>`. Anything more goes in the
private alerts repository ([alerts](alerts-and-dashboard.md), "Two
repositories"). Do not start from an
older log, or leave out the settlement file, to get past the refusal.

**What this costs.** A routine event can leave such a listing: a change in
the connection to IBKR while the list is read, or an order placed by hand,
which has no orderRef. After that, the only way on is a first run that the
owner approves from the book read in IBKR (`operator approve -first-run`,
[operator](operator.md)). A first run carries nothing over from the old
run. It states the boost not latched and no incident, and it starts with
the kill switch released, whatever the old log held.

Before that first run:

1. Check that the adapter holds no input awaiting a reply, and no unsent
   or held report. If it does, keep it on the server, note in the issue
   that it exists (not its content) and stay stopped.
2. Check that IBKR shows no open order and no trade of today in the joint
   account. The new run cannot explain them, and its adapter stops.
3. If the kill switch was engaged, record it again in Boost's inbox
   ([the kill switch](states-and-kill-switch.md#the-kill-switch)).
4. Move each of Boost's logs, unchanged, out of the state directory to an
   evidence folder, as [A log set aside in quarantine](#a-log-set-aside-in-quarantine)
   says. A first run is refused while an earlier log is in the folder, and a
   Boost start is refused while a log sits in its `quarantine/`. Then approve
   the first run with
   `operator approve -first-run -state-dir /var/lib/trend-investing/engines/boost ...`.

A running engine is unchanged: it reads each listing as before, and a
crash resume replays the log as recorded. Only a new approval is refused.

The reporter pages each listing that blocks: `<account>: approval from this
history is blocked, check IBKR by orderRef first`, urgent, raised from the
listing's own record and again only when a later listing adds a sale. It
names at least the orders the tool names (the incident's sales), and gives
no stop, since a running engine's own sale may still go and a stop would
strand it. A stated limit: while a blocked Boost log holds an engine,
adapter or Gateway unit down, Boost's exit and the margin alarm's sale back
to 98% wait for the person who decides.

## What the approval says

A small file `operator approve` writes for you from the previous log
([operator](operator.md)), or that you write by hand (the durable log
runbook has the template; the file must also hold the key `starting_book`,
`null` when you state no book). `operator` is installed on the server: run it as
`sudo -u ti-trader operator approve ...`. It holds:

- the account;
- the name of the previous run's log, and the fingerprint of its last
  record (its "final record hash"), so the approval is tied to the exact
  evidence you reviewed;
- the incident you are clearing, if any;
- who approved and when;
- the state in force: whether Boost's boost was on ("latched") when the
  previous run ended. The new run starts from that, rather than working it
  out again from prices. An IRA's approval states no latch: it states the
  rebalance the previous run left in progress, or that there was none;
- the incident still in force, if the previous run ended in one (otherwise
  `null`): whether it holds the account Degraded (and on which instruments,
  orders and cash) or Halted, so the new run starts under the same
  restrictions. An order in a Degraded scope freezes its instrument (ADR
  0019), and sells of the other instruments go on. The approval says which
  instrument each order is on (`scope_order_instruments`, from schema version
  8), which `operator approve` takes from the log's own order records and
  from what the log's state records and its own approval already said. When
  nothing says, or two records disagree, the order is listed without an
  instrument, and the new run freezes **every** instrument: buys stay
  refused and so does every sell except the one sale back to 98%, until you
  clear the incident. Once listed without an instrument it stays so through
  every later fresh run, whatever later records say. In an IRA's log, an
  approval at schema version 7 names orders without instruments, so each
  freezes every instrument, and versions 6 and earlier name none (see "An
  incident whose orders are unknown" below). A Boost approval that old was
  recorded under older Boost rules, so recovery refuses it under the rules
  version check below; and whether
  its one sale back to 98% was already attempted, with
  that sale's client order ID if it was sent. The rule is one attempt per
  incident (ADR 0019), so a new run told "attempted" never tries it again.
  If the log marks a retirement as refused (`strategy.input.refused`), the
  sale still counts as attempted even when the retirement matches the release.
  A later retirement of that order cannot free the attempt. Both
  `operator approve` and the start check refuse a never-sent settlement
  of that order. Keep the evidence unchanged and check the order at IBKR.
  The attempt also stays used up when the log retires the sale as never sent
  after a report from IBKR that the engine refused and that may have been
  about that sale: the sale may have reached IBKR. Engines before rules
  version 1.42.0 accepted such a retirement, and could then plan another
  sale. The incident still counts as attempted, whatever became of the later
  one ([engine](engine.md), "A refused report from IBKR, and the order it
  names");
- the **starting book**, or `null`: the holdings and total cash you checked
  in IBKR. A fresh run's approval states it after a change no fill the
  program recorded explains: you moved shares or cash in or out, or you
  **sold by hand** (that sale is not an order the program released, so no
  fill of it is recorded). Then the adapter
  compares the fresh run's first reading after a close with it instead of
  with the previous run's last close (ADR 0019 and ADR 0027, amended
  2026-10-18); approved without it after such a change, that first reading
  is not the book and the fresh run halts on it (below). Read the book in
  IBKR after your last change has filled and type the approval right
  after: its time is the book's cutoff. The cash is IBKR's `TotalCashValue` in USD, the currency the
  adapter reads IBKR's cash in; `operator approve` refuses another, and the
  adapter never compares a book stated in one.

**A previous close whose total cash was not recorded** cannot be used by
the adapter. When the previous log's latest `account.snapshot` input, whatever
account it names (as the adapter reads it), has no reconciliation of the same reading with total cash read,
`operator approve -log` refuses to write an approval unless you state the
starting book. The pairing replaces the input ID's final `:account.snapshot`
with `:account.reconciliation`; the paired input must not list `total-cash`
in `unreadable`. A refused snapshot is still a recorded input and counts
for this rule, even when it has no decisions. This applies to both Boost
and momentum. Without a stated book the adapter would refuse that
snapshot at its first [basis selection](ibkr-adapter.md#the-book-basis).
First define
[`engine_account`](operator.md#reading-the-account) and replace `<instance>`
with `boost` or `trad-ira`. Check the account in IBKR and approve the fresh
run with the book you find there, typed right after reading it.

```sh
sudo -u ti-trader operator approve -log <previous log> -account "$(engine_account <instance>)" -by owner \
  -positions 'SYM=shares,...' -cash <TotalCashValue> -currency USD -out <approval file>
```

Replace the positions with every holding and its shares, or use
`-positions ''` when none are held. Cash is IBKR's `TotalCashValue`.
For a halted run, add `-clear-incident <id>` after completing recovery.
The refusal names [reconciliation](reconciliation.md). A previous log with
no account snapshot is allowed: the adapter follows the Run approval chain
to an earlier snapshot or the latest stated starting book. A snapshot with
its paired cash read, or a stated starting book, follows the existing approval
procedure.

**A refused report from IBKR that may be about a sale** needs the book too:
`operator approve -log` refuses (`no approval is written without a stated
book`) until you state it, because the last close may not show the sale. Wait until IBKR shows the sale
filled or cancelled before you read the book ([operator](operator.md), "A
refused report on a sale").

**A refused cancellation of one of two sells** (the Traditional IRA).
The engine can refuse a cancellation of one sell because it carries another
sell's IBKR order ID ([engine](engine.md), "When two sells carry one IBKR
order ID"). The engine then keeps that sell working, and records the refusal
(`strategy.input.refused`). `operator approve` and the fresh run's start check
read that record, so the approval states what the engine held:

- **The sell is still unfinished:** the approval names the rebalance in
  progress with that sell, and with the other one if it is unfinished too. The
  start check refuses an approval stating none.
- **You cleared the rebalance, naming every order the engine listed:** the
  clearance counts, and a later rebalance is read on its own.

In both cases `operator approve` names the refused cancellation and asks for the
book, because the sell may have filled or still be working at IBKR. Do what the
message says before you start the run ([operator](operator.md), "A refused
report on a sale"). `-positions` takes whole shares only: if the account holds a
fraction of a share, don't start the run, and open an issue.

If a mark on an order report or clearance is damaged or names the wrong
input, [stop for a person](#when-the-engine-refuses-a-broker-snapshot-or-reconciliation):
`operator approve` writes no approval from that log, for either strategy and
wherever the mark stands, and the engine would refuse to start on it anyway.
A mark recorded as an input is one such mark; the restart readers' own
check behind it is in
[A refusal mark recorded as an input](#a-refusal-mark-recorded-as-an-input).
For a valid mark it can read, the command still checks the rest: for the
Traditional IRA it reports `cannot be read back` when it cannot tell whether
the engine counted a report, and for Boost it checks the sales of the
incident the log ended in, even when the approval clears it or states the
attempt spent.
Neither `-clear-incident` nor `-sale-attempted` bypasses a refusal. Leave
the log unchanged, check every open order at IBKR and open an issue.

**An order report or clearance the engine counted before it failed**
(rules version 1.44.0 on) blocks approval in the same cases. The message
says the `state needs investigation`. The engine
stopped itself at that report, and `-resume` refuses the log too, so a fresh run
is the only way on once the cause is known. For Boost, if the mark affects
neither an incident sale nor a settlement, `operator approve -log` warns
`CHECK IBKR FIRST` and requires the book (`-positions`, `-cash`, `-currency`).
See [engine](engine.md), "A report counted before the engine failed".

A log of rules before 1.43.0 (its first line names the version) holds no such
record. There the tool reads the sell as cancelled and gives no warning, so
check both sells at IBKR before you approve.

`operator` and the engine must both be builds that read the record. If only
`operator` does, the engine refuses the approval at its start (`ends with no
rebalance in progress`), or, after a clearance, because the approval states none;
nothing runs until both match.

**The IRA records which approval it accepted.** A Momentum log may
contain refused inputs, including other approvals. The
`strategy.run.approval-accepted` decision states the rebalance carried in
and identifies the approval that supplied any inherited incident by input
ID and sequence. The fresh-run safety checks use the one accepted approval
even after a refused input, but at restart the adapter still refuses a log
with more than one approval input (see the [`holds more than one run approval`
row](#starting-a-fresh-run)). If the log holds an approval, recovery stops
when it records no acceptance or a second acceptance, even in the same
input group (ADR 0027, note of 2026-10-28). An acceptance stops recovery
unless the configuration identifies Momentum and the acceptance names an
approval input in its own group. That approval must state the same account
and the same rebalance in progress (or none) as the acceptance. A Boost
latch cannot stand in for Momentum state. The cash check verifies this at
the recorded schema versions even with a starting book (ADR 0015). The
acceptance must also have been caused by the approval input it names (its
envelope's `causation_id` is that input's ID, as the engine records every
decision), and that approval input must carry the configuration input's
configuration hash. The hashes are compared as recorded, never recomputed,
so a log an older build wrote still reads. An acceptance that states a key
in another case (`Account_ID` for `account_id`), at any depth including the
nested rebalance, is refused before it is read. That is the `cannot be read
back` row in [Starting a fresh run](#starting-a-fresh-run), never `accepted
none`. An acceptance that states a key twice never gets that far: read from
disk, the whole log is refused first by the journal's repeated-key walk
(`docs/runbooks/durable-log.md`, "A log that repeats a key"). The readers that apply
them are the engine's fresh-run approval check (at the start of every
`-approval` run, over the previous log), `operator approve`, the chain of
runs and `scripts/ira-month-check`; the running handler and `-resume` never
read an acceptance.

**Boost checks the recorded approval.** Boost leaves no mark when it
refuses an approval. Before using the log's latch, incident or sale attempt,
both `operator approve -log` and the engine check the approval the run
started with, even if the run later recorded a decision. It must match the
opening configuration's hash and account, state Boost's latch and pass the
current Boost handler's checks at its recorded schema. An unknown key,
a key stated twice in one object, a key spelt in another case (`Latched`,
`STARTING_BOOK`), or extra data after the approval stops recovery: at
every depth, each key is written once and exactly as `operator approve`
writes it, so no stated cash, holding or latch can hide behind a second
spelling.

The approval's `strategy_version` must name Boost and the current rules
version, or an earlier version listed as recoverable (none is listed in
this build; see "The recoverable list" below), and must equal the opening configuration's `strategy_version`
exactly, build included (ADR 0016). A different build with the same rules
passes this check, provided both records carry that build, as every run
the engine records does. A log without an approval needs no such check.

**The recoverable list.** The program carries a hand-maintained list of
earlier Boost rules versions whose recorded latch, incident and sale
attempt a restart may read (`BoostRecoverableRules`, next to Boost's rules
version in the code). **No version is listed in this build**, so
everything below about another rules version applies to every earlier
version. An earlier run that holds no approval is not refused by this check
(its latch is derived from its decisions), which is one reason a Boost start
with anything in quarantine stops for a person
([A log set aside in quarantine](#a-log-set-aside-in-quarantine)). A version joins the list only by its own reviewed change, never
by a setting, and only with a written statement that the four restart
readers (`ReadEndState`, `CheckApprovedLatch`, `CheckIncidentInForce`,
`CheckSaleAttempt`) give the same result under the new rules (ADR 0016,
note of 2026-12-25). The statement must also cover the pending cash check
(`CheckPendingCash`) and the pending cash difference, whether the latest
snapshot is missing cash, and the kill switch that `ReadEndState` returns, since the same rules check
gates them. That change must also meet the note's listing
prerequisites first, among them a guard that refuses any Boost start while
the state directory's quarantine/ holds a log of the account that ends
latched, has an incident in force, has an undecided pending cash
difference, or cannot be read, until the owner records a clearance. A listed version changes only the rules
check: the stamps must still match exactly, build included, the approval
must still decode strictly at its recorded schema, sit at input sequence
2, and be the run's only approval. Unknown, newer and unlisted versions
refuse as below. The source of truth is the list in the installed build's
code, `BoostRecoverableRules` in `internal/targetweight/handler.go`; it is
empty today, and any addition is its own reviewed change. When the old
version is not in it, the install hold below applies.

**If the approval was recorded under another Boost rules version that is
not listed, recovery stops.** The refusal names the log and approval ID. Every Boost
run after the account's first starts from an approval, so after a build
that changes Boost's rules version the joint account's latest log, and
every earlier one, is refused this way: `operator approve -log` on the new
build writes nothing, and the new engine refuses a fresh start from it. An
approval written with the old build before the install does not get round
this: the new engine makes the same check of the log when it starts. The
only start left is a first run (`operator approve -first-run`), which states
the boost not latched and no incident.

**Before installing a build that changes Boost's rules version** (its
Boost strategy version names a different rules version from the
`strategy_version` the latest log records) and does not list that version
as recoverable (no build lists one today), the supervisor checks the joint
account. The durable log runbook, "Upgrading the build", has the steps:

1. Before stopping anything, with the old engine still running, check
   that no pending cash difference is undecided
   (`docs/runbooks/reconciliation.md`, *Recover*). If one is, leave the old
   engine running and try after a later session: a stopped run cannot be
   resumed to settle it, and a first run's book would drop it.
2. With the adapter and the old engine stopped at the end of a session,
   and the old build still installed, run the old build's `operator approve
   -log <latest>.log` to a new file. It reads the log's end state the way
   the engine does, including a latch or an incident the run carried in
   from its own approval and never recorded again, which the log's own
   `latched_after` and state records may not show. Go on only if it exits
   0, names the log you stopped, and its `boost.latched` is `false` and
   its `incident_in_force` is `null`. The file is only evidence of the
   check: the new build refuses it.
3. If not, **hold the install**. Start a fresh run on the old build with
   an approval of that log, as usual. A first run cannot state a latch or
   an incident (ADR 0026, point 5; ADR 0019, "The state survives a
   restart"), so installing would leave Boost with no start that keeps its
   state. Install once the account is unlatched with no incident in force.
4. Hold it too for anything the adapter still holds from the old run,
   and while IBKR shows any open order or trade of today in the joint
   account. The new run's adapter reads no log from before its first run,
   so it cannot explain them and stops at start ([paper
   trading](paper-trading.md), "no order the engine released explains").
5. If the command says the kill switch was engaged when the log ended,
   record it again in Boost's inbox ([the kill
   switch](states-and-kill-switch.md#the-kill-switch)) before the new run
   starts: a first run starts with it released.
6. Then install, set Boost's old logs aside, unchanged, and start Boost as
   a first run, with `operator approve -first-run` and the book you checked
   in IBKR.

If you find the refusal after an install anyway, keep the engine stopped
and follow [Investigating a Boost approval](#investigating-a-boost-approval).

**An account's first run** has no previous log, so its approval names none
and states the starting book instead, the boost not latched and no
incident (`operator approve -first-run`; [operator](operator.md)). A first
run in paper or live mode does not start without it: the adapter compares
the run's first reading after a close with that book, and a reading that
does not match is never taken as the book.

Every item must be written, even when it is "none" (`null`): the engine
refuses an approval that leaves one out rather than guess, so a forgotten
latch can never quietly switch the boost off.

## An incident whose orders are unknown

This section is for an IRA's log. A Boost approval at schema version 7 or
earlier was recorded under older Boost rules, so `operator approve` refuses
that log under the rules version check (the `recorded strategy version ...
does not establish the current Boost rules` row below) before reading its
incident.

An approval at schema version 6 or earlier could not record which orders a
Degraded incident named. When `operator approve` reads a log whose own
approval is that old and carried a Degraded incident in force, it writes
`"orders_unknown": true` in the new approval, and the new run freezes
**every** instrument: buys and sells are refused, except the joint account's
one sale back to 98%. Every later approval of that incident says the same.
It ends when you clear the incident (`operator approve -clear-incident <id>`,
after the recovery in `docs/runbooks/reconciliation.md`). The engine refuses
an approval that leaves the mark out, so you cannot list the orders by hand
instead.

An incident that opened in the log being approved is not affected: the
approval reads that log's own records, orders included.

One case the tool cannot see: a version 7 approval that itself carried the
incident from a version 6 one. Version 7 had no way to say the orders were
unknown, so it reads as naming none. If the log's `run-approved` row in
`journal-query operator <log>` reads `incident <id> in force, degraded` and
names no `orders`, and an earlier run's approval carried the same incident,
clear the incident rather than carry it.

## A previous run of another account

`operator approve -log` approves only the account's own run. Before it writes
anything it checks the log's identity:

- The log's first record is the engine's configuration input at input
  sequence 1, and it is not an ambiguous record.
- That configuration states `strategy_id` and `account_id` once each, spelt
  exactly, and each is a non-empty text value. A key in another case counts
  as missing.
- The configuration is at a schema version this build derives a
  configuration hash for, reads strictly (no unknown field, every value of
  the right type), and hashes by that version's derivation (ADR 0016) to
  exactly the configuration hash it records. A blank or padded account or
  strategy, or one that does not decode losslessly, fails this check.
- The configuration's strategy version names the same strategy, and the
  log's header names the same configuration and strategy version. An empty
  header fails this check.
- The configuration is valid at its recorded schema version, as the engine
  checks its own configuration when it starts.
- Only then is the account compared with the one given with `-account`. So
  only the reason `its opening configuration <id> names account "..."`
  says the log is another account's; every other reason says its identity
  could not be verified.

If any check fails, the tool writes no approval. It names the log and says
what did not match. This check comes first, before the log's end state or
any `-never-sent` file is read, so the refusal is this one, not a remedy
for that other run's records. Nothing that log records is carried into the new run:
not its latch, incident, sale attempt, pending cash or starting book. The
check compares records inside one log only, so a run under another build or
rules version than the one before it still passes, but only while this build
can hash and accept that run's recorded configuration. If it cannot (a
configuration at a schema version this build does not hash, or one this
build no longer accepts), there is no built route from that log: keep it and
stop and ask the developer.

The engine also checks the identity of the log named in `-approval` against
the account in its configuration. If that log holds only the configuration
and an older run supplies the state still in force, the engine checks both
logs. When you use `-resume` with `-approval` to finish a fresh start cut
short before it recorded the approval, the same checks apply to the run
before that start.

The engine checks identity after its other approval checks. If a log fails
the identity check, the engine names the log and gives the reason. It stops
before creating a new log or opening its socket. On the engine's
`-approval` check, a refusal that comes before the identity check (the
strategy, a rebalance in progress, the latch, an incident, a sale attempt
or pending cash) says nothing about whether the log's identity verifies.

Configuration keys other than the identity fields are read as Go's JSON
decoder reads them, ignoring the case of a key's letters: a `Limits` key
is read as `limits`, and the hash is checked over the configuration it
decodes to. The identity fields `strategy_id` and `account_id` must be
spelt exactly; a log whose identity key is spelt another way is refused
as stating no `strategy_id` or `account_id`.

## What can go wrong, and what the engine does then

Every engine check below is made before the engine opens its socket, so a refused
start decides nothing and sends nothing. Messages are quoted from what the
engine prints (after `engine:`, or `restart:` where the row shows it); the rest names the files and values
concerned. Read them with `journalctl -u ti-engine@<instance> -n 20`. A message
marked (`operator approve ...`) is printed by that tool at your terminal when
you prepare the approval, not by the engine, so it is not in the journal. The
steps for each case are in `docs/runbooks/durable-log.md` (the "durable log
runbook"); the section is named where there is one.

### Starting a fresh run

Before step 1, read [the stop sentence](#the-stop-sentence): it overrides
this procedure when a stopping refusal is held or suspected.

1. Before approving a Momentum fresh run, check IBKR for working `tw-`
   orders. Cancel them or let them finish first. Confirm they have ended
   and reconcile the account.
2. Before installing a Momentum 1.48.0 build, with the old engine still
   running, read the IRA's current log back with the 1.48.0 `operator`
   tool. On a copy of the log off the server (as [shadow replay](shadow-replay.md)
   step 2 copies one), run

   ```
   operator approve -log <copy> -account <the IRA's account ID> -by owner -out <scratch file>
   ```

   (the command of [operator, "An approval"](operator.md#an-approval),
   with the copy as `-log` and a scratch file as `-out`, which you then
   discard). This is the required check: it reads the log back as a fresh
   run would. Install only if it reads back. Only two refusals let the
   install go ahead, and only when no other refusal comes with them: the
   two that ask you to state the book (`-positions`, `-cash` and
   `-currency`) because the log may hold a sale its last close does not
   show, or because its latest snapshot is missing cash (no total cash read). The
   log read back, and you handle it as [operator, "An
   approval"](operator.md#an-approval) says when you approve the real
   fresh run. Every other refusal blocks the install, whether or not it is
   named here. That includes a cash difference pending a reading of IBKR's
   statement (`ends with a cash difference pending a reading of IBKR's
   statement and not yet decided`), even though it also offers to state
   the book: keep the old engine running until the difference is
   explained or decided ([reconciliation](../runbooks/reconciliation.md)),
   then run this check again. Other examples: `... cannot be read back
   ...`, `this run has no release for <id>`, or a repeated field in an
   open-order row (`open order <n>: key ... is stated more than once`). If you get one, do not
   install and do not stop the old engine for the upgrade: leave the log
   unchanged and open an issue
   ([Momentum](momentum.md#ibkr-lists-an-order-and-its-retirement)).
   You may also run the 1.48.0 `ti-engine shadow-replay -expected
   cmd/engine/testdata/shadow-replay-declared/1.48.0.json <folder>` as an
   additional check. It does not read the log back as a restart does, so
   it does not replace `operator approve`; but a FAIL from it also means do
   not install.
3. For Momentum, use matching engine and operator builds with rules 1.48.0 or later.
   Do not roll back for a fresh run. Version 1.47.0 still blocks a
   committed observation refusal but can accept a clean predecessor
   without enforcing the new listing check on the next run.

| What you see | What the program does | What you do |
| --- | --- | --- |
| `adapter stopped: ResolveRefused: daily book in <log>, input <id> has no readable total_cash` (or `cumulative book`) in the adapter journal | The adapter stops at basis selection before staging the batch. An approval without a book leaves the same problem. | If the reason is `not an object`, `invalid unreadable list`, `ambiguous total_cash`, `not a number`, `missing currency`, `empty currency`, `currency not text`, `currency '<code>'`, `ambiguous currency`, `listed unreadable with a value` or `malformed pairing`, the earlier log's evidence is malformed or the cash is in another currency. The message then says "keep every log and file exactly as it is, approve nothing and ask the developer". Keep every file intact and ask the developer before approving anything, since `operator approve` may not read that log. Only for `missing`, `null`, `listed unreadable` or `unpaired` does the message say to approve a fresh run, and those are reported only for a reading with nothing else malformed and no currency other than USD (cash listed unreadable must carry no value other than zero and an empty currency; a reconciliation that is JSON `null` is `not an object`): check the account and orders in IBKR. For unsent orders or an unanswered input follow the [relay settlement instructions](ibkr-adapter.md#the-settling-commands-at-a-glance). With the engine stopped, use `settle-ended-run` for orders never sent before approving, and pass the settlement file to `operator approve -never-sent`. [Approve a fresh run](#what-the-approval-says) with the checked holdings and USD TotalCashValue (`-positions`, `-cash`, `-currency USD`). [Never round fractional holdings](operator.md). Stop and ask for help if you see any. Once the fresh engine is running, settle any earlier unanswered input with `resolve --run-ended` before starting the adapter, or it will stop on that input. |
| `... already holds an earlier run's durable log, ..., so this is a fresh run, and a fresh run decides nothing until the owner's approval is recorded` | Refuses to start, naming the latest log. | Write the approval with `operator approve` and set `TI_RESTART_ARGS=-approval <file>` (durable log runbook, "Start a fresh run after an earlier one"). After a crash, resume instead; the message ends `that run was stopped cleanly, so it is not resumed` when the latest run did not crash. |
| `... holds no earlier run, so this is the account's first run, and a first paper run decides nothing until the owner's approval states the starting book ...` (or `a first live run`) | Refuses: a paper or live account's first run needs an approval that states the book you checked in IBKR. | [Write the approval](operator.md#an-accounts-first-run) with `operator approve -first-run` for Boost or `operator approve -first-run -strategy momentum` for an IRA. Set `TI_RESTART_ARGS=-approval <file>`. |
| `the approval in ... names an earlier run, "...", but ... holds no earlier run's durable log (*.log): this is a first run ...` | Refuses: the approval is a fresh run's, and the folder holds no run. | Check the folder first: if the account has run before, its logs are missing, so find them. For a true first run, write the approval with the command the message names: `operator approve -first-run`, with `-strategy momentum` for an IRA. |
| `the approval in ... is a first run's, but ... holds an earlier run, ...` | Refuses: a first run's approval never starts a run after another. | Approve the latest run with `operator approve -log`. |
| `another engine of this instance runs: it holds ..., the instance lock ...` | Refuses: one engine at a time for each account. | Stop the running engine first, or leave it running. |
| `-approval and -resume cannot both be given` | Refuses: a crash resume needs no approval. The one exception is a cut-short start (below). | Pass one or the other. |
| `the approval in ... is for account "..."; this configuration decides "..."` | Refuses. | Approve the right account's log. |
| `operator: restart: <log> is refused as the previous run of account "...": ...` or `engine: -approval: restart: <log> is refused as the previous run of account "...": ...` (for example `names account "..."`, `states no "account_id" as a non-empty string`, `does not match its header`, `for which this build derives no configuration hash`, `does not decode strictly`, `hashes to ..., not the configuration hash ... it records`, or `is not a valid configuration at schema version ...`) | The log belongs to another account or its identity is unclear. `operator approve -log` writes no approval. It checks identity after ruling out empty and cut-short logs and before reading the end state or any `-never-sent` file. The engine refuses to start even with an existing approval. | Keep the log unchanged. Check which account and strategy wrote it. **If the reason is an ambiguous committed record** (`is ambiguous`, or a key stated `twice` or `more than once`), the identity cannot be told, so do not move the log: [keep the engine and adapter stopped for investigation](#when-the-engine-refuses-a-broker-snapshot-or-reconciliation), leave the log in place and do not quarantine it. **Only when you have confirmed the log is another account's or strategy's** (the reason `its opening configuration <id> names account "..."`) and it does not belong in this folder, move it, unchanged, into the quarantine folder beside it (`docs/runbooks/durable-log.md`, "An unrecoverable log"), then approve the account's own latest run and move it on, unchanged, to an evidence folder outside the state directory before the fresh run starts, or that run's own crash `-resume` is refused while it sits there ([A log set aside in quarantine](#a-log-set-aside-in-quarantine)). If what is left is only a start cut short before it decided anything, or no run at all, `operator approve` cannot approve it: stop and ask the developer how this account restarts from what remains. `for which this build derives no configuration hash` is unsupported historical evidence: keep the log, stop and ask the developer. Any other reason (`states no "account_id" as a non-empty string`, `is blank or padded`, `does not decode losslessly`, `does not match its header`, `does not decode strictly`, `hashes to ..., not the configuration hash ... it records`, `is not a valid configuration at schema version ...`, including a nested `mode paper names account`) is malformed evidence: keep the log and ask the developer before approving anything. Neither is ever quarantined. See [A previous run of another account](#a-previous-run-of-another-account). |
| `engine: -approval: <log> is no longer among the runs in <folder>; check the log folder before approving again` | Refuses: the log folder changed while the engine was checking the approval (the approved log was moved, or another log appeared), so it cannot tell which older run holds the state in force. It stops before creating a new log or opening its socket. | Do not move or add logs while an engine starts. For a fresh run: find which log is now the latest run, then approve that one again (`operator approve -log`). For a `-resume` with `-approval` of a start cut short ("Resuming after a crash", below): keep the engine stopped and the approval you have, which names the run before that start; find out why that log is no longer listed in the folder (if it was moved, put it back unchanged) before resuming again. Do not approve the log you are resuming (the start cut short); the approval keeps naming the log in the message. |
| `the approval in ... names ..., but the latest earlier run in ... is ...; approve the latest run` | Refuses, naming the latest run. | Approve that log. |
| `the approval in ... names ... with final record hash ..., but that log's final record hash is ...` | Refuses: the approval is not of the log as it stands. | Write the approval again from the log (`operator approve` reads the hash from it). |
| `the run stopped for a person at` a broker snapshot, reconciliation, invalid refusal mark or ambiguous record | The engine refuses both resume and a fresh run. The adapter also refuses the log. | [Stop for a person](#when-the-engine-refuses-a-broker-snapshot-or-reconciliation): keep both stopped and the log and the adapter's pending input unchanged, in place. There is no built route on from this log yet. Do not quarantine it. |
| `the approval states ... twice; every key is stated once` or `the approval states ..., not ... as its schema names it; every key is spelt exactly` | Refuses: a key stated twice, or in another case, could carry a book, cash figure or latch the approval's checks never read. | Write the approval again with `operator approve`, which writes each key once, in lower case. |
| `a schema version <n> approval cannot state incident_in_force.<key>, whatever its value; version <m> states it` | Refuses: an approval recorded in a log at an earlier schema version states an incident key only a later version has (its retired sale attempts, settlements, a settlement's `quantity_scale`, order scope, order instruments or `orders_unknown`). The key is refused even when it is zero, empty or null, since an empty value is never read as the key being absent. The engine never records such an approval, so the log was not written by an engine as it stands. It is read on `-resume`, when an incident or latch is restored, and by the reporter and `journal-query`; the approval file itself is always read at the current version. | Do not start the run, and keep the log unchanged as evidence. Have the record examined (`journal-query`). Writing a new approval does not help: it still names this log, so the same record is refused again. |
| `the approval states no ...; every key is required, null where there is none`, or `the approval in ... is refused: ...` (for example `boost latched is required`, `incident in force: sale attempted is required`, `the approval states no momentum.rebalance_in_progress`, or a schema version this build does not read) | Refuses rather than guess: a forgotten latch can never quietly switch the boost off. | Write every key, `null` where there is none; `operator approve` writes them all. |
| `the approval in ... is Boost-shaped: it states Boost's latch and no momentum state`, or `the approval in ... states an IRA's momentum state and no latch, but this configuration is a Boost run's` | Refuses before anything is created: an IRA is approved with the rebalance its last run left in progress (or none), Boost with its latch, so a Boost-shaped approval can never start an IRA as if nothing were working (ADR 0026, point 5). | Write the approval with `operator approve -log <the IRA's latest log>`, which reads the strategy from the log ([operator](operator.md), "An approval"). For an IRA's first run, which has no log, the message says so: use `operator approve -first-run -strategy momentum`. |
| `... ends mid-rebalance (..., orders ... not terminal), but the approval states none in progress`, or `the approval names rebalance ... but ... ends with ...: the approval's is a rebalance it cannot find` | Refuses: the approval's rebalance in progress must be the one the IRA's previous log ends with, read from what that log records: the rebalance its run recorded carrying in when it accepted its own approval (a refused approval records nothing), and the orders it released and the venue's reports on them. A record it cannot read refuses (`cannot be read back`). | Write the approval again with `operator approve`; end each order at IBKR before the fresh run starts, and clear the rebalance once its engine is up, before starting the adapter (`docs/runbooks/missed-rebalance.md`, "A restart mid-rebalance"). |
| `... is this account's first start, cut short before its approval was recorded, and no earlier run holds more, so a -mode paper run after it would start from a book nobody checked` | Refuses: a paper or live account's first start that crashed before its approval was recorded is resumed with that first run's approval, which states the book you checked. | Resume that log with `-resume` and the first run's approval (`operator approve -first-run` for Boost or `operator approve -first-run -strategy momentum` for an IRA), or state the starting book in this approval (`-positions`, `-cash`, `-currency`). |
| `the rebalance in progress of ... cannot be read back: broker snapshot ... lists order <id>, which was retired as never sent ...` | Refuses: the log retired order `<id>` as never sent, and a later IBKR snapshot in the same log lists it, marked as refused or (before rules 1.47.0) not, so the retirement was wrong and the rebalance in progress is not known. Read-back also never takes as retired an order an IBKR snapshot of the log listed earlier, even where a run before 1.47.0 retired it: that order is still in the rebalance in progress, so the approval must carry it (ADR 0026, point 2, note of 2026-12-24). From 1.48.0 an unexplained `tw-` ID in the next run stops it independently | Keep the run stopped. Settle order `<id>` at IBKR first (check it and cancel it there). No run starts from this log: leave it unchanged and open an issue ([momentum](momentum.md), "IBKR lists an order, and its retirement") |
| `engine: <log> cannot be read back: broker snapshot ... lists order <id>, which was retired as never sent ...`, or `... broker snapshot ... does not decode ...`, or a release or recovered decision that does not decode (Boost) | Refuses (Boost, rules 1.53.0 and later): the log retired order `<id>` as never sent, by a retirement or in a recovered decision, and a later IBKR snapshot of the account in the same log lists it, marked as refused or not (a stop before the mark leaves it unmarked), so the retirement was wrong and the order may be working at IBKR. A snapshot whose account or open-order rows cannot be read (one at a schema version this build does not read, empty, naming no account, or stating no open orders without marking them unreadable), or a release or recovered decision that cannot be read, refuses too, since it may hide such a listing. `operator approve -log`, a fresh run's `-approval` and `-resume` all refuse it | Keep the run stopped. Check order `<id>` at IBKR and cancel it there. No run starts from this log: leave it unchanged and open an issue ([boost](boost.md#ibkr-lists-a-retired-order)) |
| `the rebalance in progress of ... cannot be read back: it ends with orders of two rebalances not terminal, ... because its run retired order <id> as never sent though a venue record earlier in the log names it, as rules before 1.47.0 did ...` | Refuses: a run of rules before 1.47.0 retired order `<id>` after an IBKR snapshot (or another venue record) had named it. Read back by the rule of 1.47.0 the order is still working, beside a later rebalance's orders, so the log ends with no single rebalance in progress, and it is refused rather than read as either | Keep the run stopped. Settle order `<id>` at IBKR (check it and cancel it there). No run starts from this log: leave it unchanged and open an issue ([momentum](momentum.md), "IBKR lists an order, and its retirement") |
| `the rebalance in progress of ... cannot be read back: ...` | Refuses: a record the IRA's check reads cannot be read. That is the configuration input's account and strategy (only `account_id` and `strategy_id` are read, so a configuration from another build reads back here; the approval check also requires it to verify against its configuration hash and validate, and a refusal from that check is unsupported or malformed evidence: keep the log, stop and ask the developer), the run's record of the approval it accepted (including one not caused by the approval it names, one whose approval carries another configuration hash than the configuration input, or one stating a key in another case; a log that states a key twice is refused whole first, by the journal's repeated-key walk, `docs/runbooks/durable-log.md`, "A log that repeats a key"), or a decision or order release that does not decode or is at a schema version this build does not read. It never reads as no rebalance in progress. When it says `its run refused its approval ... and accepted none`, the run was given an approval and accepted none, so it never carried the rebalance that approval named. The equity card's "history unavailable: the chain of runs is broken at <log>" over such a log ([alerts and dashboard](alerts-and-dashboard.md)) takes this row's remedy only when the chain's reason names `its run refused its approval ... and accepted none`, that is, for an approval otherwise well-formed; where the chain refuses the approval for its place or contents, its reason says "keep the log unchanged and stop for a person", and that stands. An acceptance refused for its causation, its approval's configuration hash or a key in another case never says `accepted none`: do not start the run, keep the log unchanged as evidence, have the record examined (`journal-query`) and open an issue; never quarantine it, restore over it or recover from an older log. | Do not start the run. If `-resume` already refused this log, "Resuming after a crash" comes first and the IRA stays stopped: set the log aside only once that investigation has shown, from the log's own records, that the run accepted no approval, released no order and recorded no incident. For a refused approval: **Check the log's identity first**, before moving anything: run `operator approve -log <that log> -account <this account's ID> -by owner -out <scratch file>` and discard the scratch file ([A previous run of another account](#a-previous-run-of-another-account)). The refusal on this row comes before the engine's identity check, so it says nothing about whose log this is. If the tool refuses with the reason `its opening configuration <id> names account "..."`, the log is another account's: follow that refusal's row above. Any other `is refused as the previous run of account` reason is unsupported or malformed evidence, and a refusal that the log cannot be read, holds no committed record or holds nothing past its configuration, or one that says to stop for a person (`no approval is written from ...`), can come before the identity check and verifies nothing: in each case keep the log in place, do not quarantine it, and stop and ask the developer. Only when the tool gets past the identity check (it writes the scratch approval, or gives a refusal other than those) is the log verified as this account's: then move the log, unchanged, into the quarantine folder beside it (`docs/runbooks/durable-log.md`, "An unrecoverable log") and on to an evidence folder outside the state directory before the fresh run starts, or that run's own crash `-resume` is refused while it sits there ([A log set aside in quarantine](#a-log-set-aside-in-quarantine)), then approve the run before it (the message names it when the refused approval reads as this account's, else the latest run left in the folder); if it was the account's first run, start again as a first run with `operator approve -first-run -strategy momentum`. Otherwise keep the log as evidence and have the record examined (`journal-query`). |
| `engine: <log> cannot be read back: <id> records an approval acceptance but the configuration does not establish Momentum (ADR 0027)` | Refuses: the log records an approval acceptance, a decision only a Momentum run makes, but its configuration's `strategy_id` is not Momentum's (a Boost log, say), so the log contradicts itself. It never reads as no rebalance in progress. | Do not start the run. Keep the log unchanged as evidence and have the record examined (`journal-query`); open an issue. |
| `... is not a momentum run's log: its configuration names strategy "...", so it is not this IRA's run` | Refuses: the latest log in the IRA's folder reads, but its configuration names another strategy (a Boost log, say), so it is not this IRA's run. A log whose configuration does not read is refused as `cannot be read back` instead. | **Check the log's identity first**, before moving anything: run `operator approve -log <that log> -account <this account's ID> -by owner -out <scratch file>` and discard the scratch file ([A previous run of another account](#a-previous-run-of-another-account)). The refusal on this row comes before the engine's identity check, so it says nothing about whose log this is. Only if the tool refuses with the verified reason `its opening configuration <id> names account "..."` is the log another account's: then move it, unchanged, into the quarantine folder beside it (`docs/runbooks/durable-log.md`, "An unrecoverable log") and approve the IRA's own latest run and move it on, unchanged, to an evidence folder outside the state directory before the fresh run starts, or that run's own crash `-resume` is refused while it sits there ([A log set aside in quarantine](#a-log-set-aside-in-quarantine)). Any other `is refused as the previous run of account` reason is unsupported or malformed evidence, and a refusal that the log cannot be read, holds no committed record or holds nothing past its configuration, or one that says to stop for a person (`no approval is written from ...`), can come before the identity check and verifies nothing: in each case keep the log in place, do not quarantine it, and stop and ask the developer. If the tool gets past the identity check, the log is this account's own although it names another strategy: keep it in place and stop and ask the developer. |
| `...'s last decision, ..., has latched_after X, but the approval states latched Y`, or `... decided nothing, and the approval it started from, ..., states latched X` | Refuses, naming the latch the log ended with: the latch is restored, never changed by a restart. | State that latch. |
| `<id> in ... states no boost latched_after; the latch in force is restored, never assumed` | Refuses: the last decision in the log read as Boost's leaves Boost's latch out, so it never reads as not latched. No build writes a Boost decision without it; a momentum run's decision states none. | **Check the log's identity first**, before moving anything: run `operator approve -log <that log> -account <this account's ID> -by owner -out <scratch file>` and discard the scratch file ([A previous run of another account](#a-previous-run-of-another-account)). The refusal on this row comes before the engine's identity check, so it says nothing about whose log this is. Only if the tool refuses with the verified reason `its opening configuration <id> names account "..."` is the log another account's: then move it, unchanged, into the quarantine folder beside it and approve Boost's own latest run. Any other `is refused as the previous run of account` reason is unsupported or malformed evidence, and a refusal that the log cannot be read, holds no committed record or holds nothing past its configuration, or one that says to stop for a person (`no approval is written from ...`), can come before the identity check and verifies nothing: in each case keep the log in place, do not quarantine it, and stop and ask the developer. If the tool gets past the identity check, the log is Boost's own: treat it as damaged. Both are in `docs/runbooks/durable-log.md`, "An unrecoverable log". |
| `... holds more than one run approval, <id> and <id>`, `... holds run approval <id> at input sequence N`, `... at input sequence N as its record M, not its second record`, or `... with a different configuration hash` | The adapter refuses multiple approval inputs for either strategy at restart, and a misplaced one (not its log's second record, straight after its configuration) in any log of the chain of runs it reads; the walk is lazy, so a start refuses one only in a log it reaches, never in an older log it does not read ([IBKR adapter](ibkr-adapter.md#every-stop-and-the-command-that-settles-it)). For Boost, `operator approve` and the engine also refuse multiple approvals, a misplaced approval or one with the wrong configuration hash. The approval is placed by record, not by counting inputs: the engine's own resume refuses an approval at any other record, so a decision between the configuration and the approval moves it out of its place. The dashboard and the reporter show the history of earlier runs as broken at a log holding more than one approval, a misplaced one, or one the engine did not apply ([alerts](alerts-and-dashboard.md)). | Keep the log unchanged and open an issue. For Boost, follow [Investigating a Boost approval](#investigating-a-boost-approval) before restarting. |
| `recorded strategy version ... does not establish the current Boost rules` | The recorded approval has older or newer rules, names another strategy or has an unreadable version. The operator writes no approval and the engine refuses the fresh start. | Keep the log unchanged. Follow [Investigating a Boost approval](#investigating-a-boost-approval) to establish the state for a fresh run. |
| `approval strategy version ... differs from the opening configuration's` | The recorded approval and the configuration it follows carry different strategy versions, so the log cannot show which build's rules the approval was checked under (ADR 0016). The operator writes no approval and the engine refuses the fresh start. | Keep the log unchanged and open an issue. Follow [Investigating a Boost approval](#investigating-a-boost-approval). |
| `<id> in <log>` with `another account`, `no readable account`, `momentum state`, an unsupported approval schema or a decoding error | Boost cannot establish what the recorded approval restored. | Keep the engine stopped and [investigate the recorded approval](#investigating-a-boost-approval). |
| `... ended degraded (or halted), but the approval neither clears that incident (incident_id) nor carries it in force (incident_in_force)` | Refuses: leaving Degraded or Halted is never automatic (ADR 0019). An incident the previous run was itself approved to continue counts, even when that run recorded no new state. | Clear it with `operator approve -clear-incident <id>` after the recovery in `docs/runbooks/reconciliation.md`, or carry it in force (leave `-clear-incident` out). |
| `... ended halted, but the approval carries its incident in force as degraded: a restart never loosens Halted`, or `... a restart never narrows a Degraded scope` (also `... does not name the order <id>`, when the approval leaves out an order the incident's scope names) | Refuses: a restart never loosens the state. | Carry it at least as tightly as the log ended: `operator approve` copies the orders into `scope_order_ids`. |
| `... ended degraded on orders an earlier approval could not state, but the approval's incident in force does not say so (orders_unknown)` | Refuses: the incident came from an approval at schema version 6 or earlier, so every instrument stays frozen until you clear it. Only an IRA's log reaches this: a Boost log that old is refused under the rules version check first. | Write the approval again with `operator approve`, which sets `orders_unknown`, or clear the incident. |
| `the approval's incident in force places the order <id> on <instrument>, but ... does not` | Refuses: an order placed on the wrong instrument would leave its own free to trade. | Write the approval again with `operator approve`, without hand edits. Leaving an order out of `scope_order_instruments` is always accepted: it freezes every instrument. |
| `<id> in ... is at schema version <n>, not one of [...] this build reads`, or an order record that `cannot be read back` (read when the incident names an order) | Refuses: a record of the state, the last decision (which states Boost's latch), a reconciliation result (which may leave a cash difference pending), one that may place the incident's order, or one that may be the incident's one sale back to 98% (planned, released or withheld), or the cash reading paired with the latest account snapshot, is never passed over. `operator approve` refuses the same way, and also for a kill switch. A decision below version 7 is refused too: those are from builds before 2026-10-22. | Use the build that wrote the log, or a newer one. The cash reading is the adapter's record, not the engine's: if the adapter was newer than the engine, use the `operator` of the engine build that matches that adapter. |
| `the approval clears incident "...", but ... ended ... in incident ...: an approval clears only that incident, by its ID`, or `the approval carries incident "..." in force, but ... the incident in force is that one, under its ID` | Refuses, naming the log's incident: the continued incident's ID, or else the ID of the first `strategy.engine.state` record out of Normal. | Use that ID. |
| `the approval clears incident "...", but ... records no incident: it ended normal`, or `the approval carries incident "..." in force, but ... records no incident: it ended normal` | Refuses: there is nothing to clear or continue. | Write `"incident_id": ""` and `"incident_in_force": null`. |
| `... records an attempt of incident ...'s one sale back to 98% ..., but the approval states it not attempted` | Refuses: the new run would try the sale again, and the rule is one attempt per incident (ADR 0019, amended 2026-10-15). You may state a hand sale once the attempt can be read. | Write the approval again with `operator approve`, without hand edits and without `-sale-attempted`: the tool takes the recorded attempt from the log and carries it attempted (it refuses the flag here, since the log already records the attempt) ([operator](operator.md), "An approval"). |
| `the approval carries the settlement of order(s) ... as never sent, which ... does not record as a sale of incident ...`, or `... records <n> of incident ...'s sales back to 98% retired as never sent, but the approval states <m>` | Refuses: the approval's account of the incident's sales is not the log's. | Write the approval again with `operator approve`, without hand edits. |
| `restart: <file> line <n> is not a settlement as the adapter writes one: it states "<key>" twice` (`operator approve -never-sent`) | The tool writes no approval. The repeated key makes the evidence ambiguous, so the sale stays attempted. | Keep the file as it is. Do not edit or delete it or rerun `settle-ended-run`, which can discard one of the values. Investigate the order and executions at IBKR, then approve without `-never-sent`. Open an issue with the file and the log. |
| `restart: <file> line <n> is not a settlement as the adapter writes one: settlement nesting exceeds 3 levels` (`operator approve -never-sent`) | The tool writes no approval. The file holds objects or arrays nested more deeply than the adapter writes, so it is not read as evidence and the sale stays attempted. | Follow the same steps as for a key stated twice, in the row above. |
| `restart: the adapter's settlement of order <id> as never sent names run <run>, but ... is the log of run <other>: the settlement is not of that run's release` | The settlement names a different run. The log identifies its run by its approval or, if it has none, its first input's ID and recorded time. | Check that `-log` and the settlement file belong to the same run. Rerunning `settle-ended-run` cannot repair a run mismatch. Follow the [operator troubleshooting table](operator.md#when-you-run-the-tool) for this message. |
| `... begins with no committed input, so it names no run: the settlement is not of its release` | This is a defensive check that ordinary startup never reaches. Startup skips empty logs and every committed group must begin with an input. | Keep the log unchanged. For a damaged log, follow [An unrecoverable log](../runbooks/durable-log.md#an-unrecoverable-log) in the durable log runbook. |
| `restart: ... ends with a cash difference pending a reading of IBKR's statement and not yet decided: ...` | Refuses an approval that states no starting book: the fresh run would forget the difference (ADR 0019, amended 2026-10-21). | If the difference is a transfer you made, check the account in IBKR after the transfer and write the approval again with that book (`-positions`, `-cash`, `-currency`): the book you state replaces the pending difference, which is then no longer tracked. If you can't explain it, don't state a book to get past this: follow [reconciliation](reconciliation.md) first. Waiting works only while the run can still go on: a crashed run can be resumed and left to settle the difference, but a run you stopped cannot, so next time stop the engine only once it is settled. |
| `restart: ... holds a reconciliation group that does not read whole: <id>: <check>; ...` | Refuses the approval, **whether or not it states the starting book**: a reconciliation in the log has no result of its own or more than one, a reconciliation result names no causing input in the log or carries another ID or input than its group gives it (`reconciliation-result:<account>:<input>`, and for a settlement that ID, `:pending-cash:` and the pending input) or, as a reconciliation's own result, another reconciliation ID than the reading's, or stands in the group of an input that is neither a reconciliation nor a broker snapshot; or, in a broker snapshot's group, its own result is named neither `snapshot-cash:` nor `close-snapshot:` and the snapshot's ID, is pending, or the group holds both; or a `snapshot-cash:` result's snapshot states settled cash or is not a cash snapshot; or a `close-snapshot:` group holds a settlement, or a pending cash settlement does not match an open, earlier difference in the same log, settles it other than `explained` or `unexplained`, stands in the pending's own group or after its group's own result, or comes from a reading not later than the difference's first reading; or a repeated difference names no open first reading, or is not settled together with that first reading in one group; or the reading a settlement must be compared with is not in the log; or the input under the latest broker snapshot's paired ID (`<x>:account.reconciliation`) is not an `account.reconciliation`. Such a log cannot be trusted for the cash it leaves pending, so stating the book does not get round it (ADR 0019, note of 2026-12-25). A reading a settlement must be compared with, or the latest snapshot's paired reconciliation, that this build cannot read at its recorded version or decode refuses with `engine: <id> in <log> is at schema version <n>, not one of [...] this build reads (ADR 0015)` or `engine: decode <id> in <log>: ...` instead, and a `snapshot-cash:` result's snapshot that does not validate at its recorded version refuses as a damaged record, `engine: <id> in <log>: ...` (treat the log as damaged: `docs/runbooks/durable-log.md`). `operator approve` writes nothing; the engine refuses the fresh start. | Stop for a person. Keep the log and the adapter's pending input unchanged, and open an issue with the log. No built route gets past it yet. |
| `restart: <log> holds reconciliation result <id>: its account_id <a> is not the account <b> the approval names: check the -account value first; ...` | Refuses the approval, **whether or not it states the starting book**: a reconciliation result in the log names another account than the one the approval is for. For a Boost log that account is the `-account` you gave, so the likely cause is a mistyped `-account`, not a broken log (ADR 0019, note of 2026-12-25). `operator approve` writes nothing; the engine refuses the fresh start. | Check the `-account` value first and approve again with the right one. If it already names this log's account, the group is broken: stop for a person, keep the log and the adapter's pending input unchanged, and open an issue with the log. |
| `... holds nothing past its configuration, and this run's configuration input is the one it opens with ...: resume ... with -resume, or declare a new start with -as-of` | Refuses: the latest log is a start cut short with this very start (configuration and `-as-of`), and a crash of this run before its approval was recorded could not be told apart from it. | Resume that log, or pick a new `TI_AS_OF`. |
| `... opens with this run's configuration input, so a crash of this run before its approval was recorded would leave a log no resume could tell from a resume of ... abandoned after its configuration` | Refuses: `TI_AS_OF` repeats the start of an earlier run in the folder. | Pick a new `TI_AS_OF`. |
| `... already exists: a durable log is recorded evidence and is never appended to or overwritten` | Refuses: `TI_RUN` names an existing log. The message says whether that log's run can be resumed or was stopped cleanly; for a log that repeats a key it gives the repeated-key refusal instead and never offers `-resume` over it. | Set `TI_RUN` to a new name. For a log that repeats a key, stop for a person and keep the log unchanged (`docs/runbooks/durable-log.md`, "A log that repeats a key"). |
| `-log ... does not end in .log` or `-resume ... does not end in .log: a later start finds the latest run only among the files ending in .log in the folder of -log` | Refuses before anything is created: no log, no instance lock, no journal. Every restart check finds the latest run by reading the files whose names end in `.log` (lower case) in the root of the `-log` folder, so a log under any other name, `B.data` or `B.LOG`, would hold releases or a refusal that no later start reads, and a later start would resume or approve from older state (ADR 0027). | Name the log `<run>.log`. For `-resume`, pass the latest crashed run's log under the name the folder lists it by; never rename a recorded log (ADR 0018). The deployed unit builds `-log` itself, as `${TI_STATE_DIR}/${TI_RUN}.log`, but passes `-resume` from the owner-written `TI_RESTART_ARGS` unchanged, so a mistyped `-resume` there reaches this refusal: check it against the latest run the folder lists. Leave any log already written under another name exactly as it is, as evidence, and stop for a person. |
| `-out ... ends in .log, the durable log's suffix` | Refuses before anything is created. The journal is never named like a durable log, in any case: in the `-log` folder a later start would read it as one, and on a disk that folds case it could share a name with `-log` (ADR 0027). | Name the journal `<run>.journal`, as the deployed unit does. |
| `recorded the owner's approval of the account's first run at sequence 2; the adapter's first input carries sequence 3` | The engine recorded the starting book you approved before opening its socket. | Confirm the engine is `active` and reports `listening on <socket>` for this start. Before starting the adapter, [warm up the run and check its stream](#before-starting-the-first-runs-adapter). |
| `recorded the owner's approval of a fresh run after ... at sequence 2; the adapter's first input carries sequence 3` | Accepted: the approval is the run's second input, following the configuration. When the latest log holds nothing past its configuration (a start cut short), the approval still names that log and its fingerprint, but the latch and incident are checked against the latest earlier log that holds more. | Confirm the engine is `active` and reports `listening on <socket>` for this start. Complete the fresh run's [market-data warm-up](market-data.md) before starting the adapter. |
| `... arrived before the owner's approval; a fresh run after an earlier one reads nothing but its configuration until the approval is recorded` | Refuses the input (a bar, a snapshot, a mark, a state, a kill switch, a fill or order report): nothing, not even a sale back to 98%, happens before the approval. A refused input can appear in the log before the approval the IRA accepted. For Boost, which records nothing when it refuses, a refused input recorded before the approval moves the approval off its place as the second input, so every later reading of that log refuses it. A log holding an approval whose configuration names neither Boost nor Momentum, or cannot be read, also refuses every reading. | Nothing in normal running: the engine records the approval before it opens its socket. If you see it, open an issue. |

### Before starting the first run's adapter

Wait for the warm-up to finish before starting the adapter.

- **Boost.** For a dry run, follow [first dry-run day](../runbooks/first-dry-run-day.md),
  step 5. For paper, follow [first paper order](../runbooks/first-paper-order.md),
  B4 steps 8 and 9. Step 9 checks Boost's stream only.
- **Traditional IRA.** For a dry run, follow [first dry-run day](../runbooks/first-dry-run-day.md),
  I-5, the IRA's one-time warm-up. For paper, use the IRA warm-up in
  [A job for the IRAs](market-data.md#a-job-for-the-iras) (B4 step 8).
  In either case, `sudo ls /var/lib/trend-investing/data/streams/trad-ira/<TI_RUN>/`
  must list `trad-ira-<date>.jsonl` for the last settled session. This is
  the stream check at the start of I-7. If the file is missing, keep the
  adapter stopped.

For the IRA dry run, step I-6 sets up the Flex reader with the IRA's own token and
query IDs in `accounts/trad-ira.env` ([reconciliation](reconciliation.md),
"What you set up once"). Boost's credentials belong to a different login.
Before starting the adapter, run `ti-flex@trad-ira` once, check that it
read the executions and enable `ti-flex@trad-ira.timer`.

### A refusal mark recorded as an input

A refusal mark (`strategy.input.refused`, either version) belongs among the
decisions of the input it refuses. One recorded as an input marks nothing,
so the report it was meant to refuse would read as applied: a retirement
could free the incident's one sale back to 98%, or a cancellation could make
an IRA sell that is still working read as ended.

**What you see.** Both engine starts, `-resume` and a fresh run, refuse any
log holding such a mark, Boost or IRA, wherever it stands: the message says
the run stopped for a person and to `inspect invalid mark <id>` (see "Any
refusal mark that cannot be fully validated" above). `operator approve -log`
writes no approval from any such log either, Boost or IRA, whether or not
you state a starting book, and whatever else the log records: its message
says `no approval is written from <log>: it holds strategy.input.refused
record <id>, which cannot be verified` and that the mark is recorded as an
input, not a decision. (A log naming another account may be refused
first, with its own message: see
[A previous run of another account](#a-previous-run-of-another-account).)

**The restart readers' own check.** Behind those, the readers of a log's
sale attempt, latch, incident, pending cash and rebalance refuse such a
mark too, so no reading of the log can free a sale or end a sell. You
should not reach this check through either command:

- **Every strategy, Boost and Traditional IRA (Momentum) alike:** any such
  mark, whatever input ID it states and wherever it stands, refuses every
  reading of the log's sale attempt, latch, incident, pending cash and
  rebalance, whether the run ended Normal or in an incident and whatever
  else the log records. A log whose strategy is missing, unreadable or
  unknown is refused the same way, so a strategy that cannot be read never
  loosens the check. A mark placed among the decisions of the input it
  refuses does not refuse the log: the readers take it as the refusal of
  that input alone.

Their message says `<log> cannot be read back` and names the mark's type
and ID.

**What to do:** keep the adapter and engine stopped and leave the log
unchanged. Check at IBKR every order the log released, then open an issue.
Don't edit the log to move or remove the mark.

### Investigating a Boost approval

Look up the approval by its ID and recorded input sequence. The engine
records the configuration at input sequence 1 and, when there is an approval,
records it at input sequence 2. Both inputs must have source `engine`
and the same `configuration_hash` and `strategy_version`.
The approval must also be the log's second record: a decision between the
two inputs moves it out of its place, since the engine's resume applies an
approval only there. A second approval, an approval out of its place, or an
unexpected source or sequence leaves Boost's inherited state uncertain
(ADR 0027, amendment of 2026-10-17). Rewriting the new approval cannot fix
the previous log.

If you set the log aside, follow [An unrecoverable log](../runbooks/durable-log.md#an-unrecoverable-log).
Reconcile positions, cash, open orders and any incident sale at IBKR. Use
the set-aside log's last `latched_after` as evidence when investigating.
IBKR cannot tell you the latch.

- If a run remains, approve the latest remaining run with the book you
  checked. The engine checks the latch and incident against that run, or
  the latest earlier run with more than a configuration if the start was
  cut short. After a build that changed Boost's rules version, every
  remaining run holding a Boost approval of an unlisted version (none is
  listed today) is refused the same way, so none can be approved.
- The engine can still technically accept a remaining run without an
  approval, a cut-short start or a first run after a log was set aside.
  That acceptance does **not** establish the set-aside log's latch or
  incident: the engine lists quarantine/'s entries, never their contents.
  What the code enforces is that a recorded Boost approval names the current
  rules (or a listed version), and that no Boost start goes on while
  quarantine/ holds any entry ([A log set aside in quarantine](#a-log-set-aside-in-quarantine)).
  That guard is not the clearance ADR 0016's note of 2026-12-25 asks for:
  it records nothing, so moving the files out of quarantine/ admits the
  next start with no record of who cleared them or why, and it never sees a
  log moved straight from the state directory to an evidence folder. Only
  the owner's procedure below, not the code, establishes that a set-aside
  log's latch, incident and spent sales were dealt with.
- If no run remains, `operator approve -first-run` requires the checked
  starting book, Boost unlatched and no incident.

**Keep the engine stopped** if the evidence disagrees with the required
state or you cannot establish it. Resolve the discrepancy before restarting.
An approval cannot carry a latch change recorded only in the set-aside log
(ADR 0026, point 5).

### Resuming after a crash

Before anything here, read [the stop sentence](#the-stop-sentence).

| What you see | What the program does | What you do |
| --- | --- | --- |
| `resumed N record(s) from ...` and `the adapter's next input carries sequence N` | Accepted: it rebuilt the run from the log. | Nothing. Start the adapter. |
| `left out a torn tail of N byte(s) at byte M of ...` | Accepted: the crash cut the last input's write short; none of its decisions was released, so the adapter sends it again. | Nothing (durable log runbook, "A torn tail"). |
| `-resume names ..., whose run was stopped cleanly and did not crash, so it is not resumed` | Refuses, whatever else is set: the log ends in the mark a clean stop leaves, so the run did not crash. Nothing is created, and nothing overrides it. | Start a fresh run: a new `TI_RUN`, a new `TI_AS_OF`, and `TI_RESTART_ARGS=-approval <file>` with the approval `operator approve -log <that log>` writes (durable log runbook, "Start a fresh run after an earlier one"). |
| `-resume names ..., but the latest run in ..., the directory of -log, is "..."` | Refuses: only the crashed run, which is the latest run, is resumed. | Resume that log, typing its name exactly as the message quotes it, letter case included, or start a fresh run with an approval; when the message says that run was stopped cleanly, only the fresh run. A `-resume` that spells an abandoned copy or empty log (the rows for a resume abandoned partway and for a log with no committed record) in another letter case, keeps the `.log` suffix, and matches neither the latest run nor an abandoned log exactly gets this refusal, not theirs: those two match the name exactly, as this one does. When the folder holds no run at all (only an empty log, say) and `-resume` names a log in that same folder, the message says it `holds no run to resume` and gives the first-run step of the empty-log row below, for the run's mode. |
| `-resume names ..., a log outside the directory of -log, and ..., the directory of -log, holds no run` | Refuses: `-resume` names a log in another folder, and the folder of `-log` holds no run. The engine cannot tell whether that log is the account's crashed latest run, a stopped run, or a log set aside in quarantine or an evidence folder, so it offers neither a retry nor the first-run step. A folder that cannot be checked counts as another folder. | Stop for a person: find the account's state directory and its latest run before starting again. Never start in a quarantine or evidence folder. |
| `-resume names ..., a resume of ... abandoned partway: its committed records are a prefix of that log's` | Refuses: a newer log holding an exact copy of the start of an older log's records is a resume that stopped partway (refused for divergence, or crashed), not a run. The engine skips it when finding the latest run and names the run it copied (the newest one, never another such copy). It matches the name exactly, letter case included: on a disk that keeps case apart, a copy whose name differs from the crashed latest run's only in case (`A.log` beside `a.log`) never refuses `-resume a.log`, the exact latest, which resumes. | Resume or approve the named run (approve it only, when the message says it was stopped cleanly); keep the copy as evidence (ADR 0027 §6). |
| `-resume names ..., which holds no committed record` | Refuses: a log with only its header is an abandoned start (a fresh run or a resume that crashed before its first record), and nothing in it tells which. It matches the name exactly, letter case included: on a disk that keeps case apart, an empty log whose name differs from the crashed latest run's only in case (`A.log` beside `a.log`) never refuses `-resume a.log`, the exact latest, which resumes. | Start the fresh run again with its `-as-of` and approval; only if the latest run itself crashed, resume that. Keep the empty log. When the folder holds no earlier run, the message gives the step for the run's mode: a paper or live first run needs the first run's approval (`operator approve -first-run`, with `-strategy momentum` for an IRA, [first paper order](../runbooks/first-paper-order.md)). The engine starts a first dry run without one, but a dry run the IBKR adapter feeds halts on its first reading without the starting book, so give it the same approval, with `-strategy momentum` for an IRA ([first dry-run day](../runbooks/first-dry-run-day.md), step 2, or for an IRA step I-2). |
| `... holds nothing past its configuration, and ... holds an earlier run, ..., so its start was a fresh run whose approval was never recorded: resume it with -approval naming ...` | Refuses the resume without the approval: the fresh run crashed before recording it. | Resume with `-resume` and the same `-approval`; the engine checks it against the earlier run and records it. If that crashed too, resume the same cut-short log again with the same approval. |
| `-resume refuses` a recorded approval (`belongs to another configuration`, `names source`, `was recorded at strategy version`, `is at schema version`, `is invalid`, `is not its second record`, wrong account or strategy, or `holds a second run approval`), or the log `holds inputs past its configuration but records no approval` | Refuses before creating a log or opening the socket. Resume checks that the engine recorded the approval and that its strategy version matches the log header and this build. A paper or live run needs an approval before it decides. If the checks pass but replay leaves the run awaiting approval, it refuses every input and decides nothing. | Keep the engine stopped, leave the log unchanged and open an issue. Do not approve this log. For Boost, follow [Investigating a Boost approval](#investigating-a-boost-approval). For an IRA, follow the next row. |
| The same refusal for an IRA, whatever the log holds | The refused log may still hold the IRA's trading state: an accepted approval and the rebalance it carried in, or orders and incidents the run itself recorded, with or without an approval. An older log can omit an unfinished rebalance or a later incident (ADR 0027, note of 2026-10-28). The engine cannot tell you which, so it stays stopped. | **Keep the engine stopped. Do not set this log aside, and do not recover from an older log or a first run.** Open an issue and leave the log where it is, unchanged. The IRA stays stopped until the investigation has established, from the log's own records, every approval and acceptance (matched by input ID and sequence), every order released and every incident, and the issue records how to restart. This row comes before any other row or message that says to move the log into the quarantine folder (a fresh run's or `operator approve`'s `cannot be read back ... refused its approval ... and accepted none`): follow that step only as the investigation's recorded outcome. Reconciliation at IBKR alone cannot establish whether a rebalance still needs clearance. |
| The adapter's start stops with `... has no readable total_cash (unpaired)` after a crash | The engine committed the reading's account snapshot, but its reconciliation is still queued, so the book is unproven. The adapter sends nothing. | Keep the adapter stopped and the logs and queue as they are. Check IBKR, follow the manual recovery and approve a fresh run with checked holdings and USD TotalCashValue. Settle any waiting input against it with `resolve --run-ended`, using the pending file's `id`, then restart the adapter ([IBKR adapter](ibkr-adapter.md#the-book-basis)). |
| `the durable log opens with a different configuration input from the one this invocation composed; resume with the -config and -as-of the logged run started with` | Refuses. | Keep `TI_AS_OF` as the crashed run had it, and the configuration unchanged. |
| `the durable log was recorded by run ... / ..., not this run ... / ...` | Refuses: the configuration changed, so this is not the same run. A resume on a build with another rules version is refused this way too, not with the build message below. | Start a fresh run you approve instead. After a build that changed Boost's rules version, the joint account starts as a first run instead, and only if it was unlatched with no incident in force ("Before installing a build that changes Boost's rules version", above). |
| `the durable log was recorded by build "...", not this build "...", and a run does not resume across builds` | Refuses. | Durable log runbook, "Upgrading the build": stop at the end of a session, keep the old log, start a fresh run on the new build. |
| `-resume refuses build "...-dirty"` | Refuses: a stamp ending only "-dirty" cannot tell two different uncommitted changes apart. | Build from a committed tree (`deploy/build-engine.sh` refuses a dirty one). |
| `resuming from the durable log, event ... did not reproduce what the log records for it` | The engine stops if it decides differently, produces an invalid decision or exceeds the per-input decision limit. Even if every decision before an invalid one matches the log, the same build refuses to continue. The new log holds only the preceding groups, an abandoned resume the engine skips from then on. | Durable log runbook, "A resume that does not reproduce its log": keep both logs, do not retry, open an issue, and start a fresh run from a reconciled baseline. |

### A log in the folder the engine cannot use

Every start reads every log in the folder to find the latest run, so these
refuse a fresh run and a resume alike.

| What you see | What the program does | What you do |
| --- | --- | --- |
| `... refuses a start: the run stopped for a person at ...; every log in the directory is read to find the latest run, so no start goes on` | Refuses every start, even one from a newer run: a log's committed refusal stops for a person, and the damage after it (a final fragment past the 8 MiB line bound) does not change that, nor does another log in the folder that cannot be read or is damaged. | Stop for a person, as for that refusal above. Keep the log unchanged where it is; do not quarantine it. |
| `...; every log in the directory is read to find the latest run, so move ..., unchanged, into .../quarantine and start again, never editing or deleting it` | Refuses every start: a log is damaged, or a stray file ends in `.log`. The engine reads only the folder's own logs to find the latest run; it lists `quarantine`'s entries to refuse a Boost start, and a `-resume` reads the start of each entry only to refuse ([A log set aside in quarantine](#a-log-set-aside-in-quarantine)). For Boost, a log left in `quarantine/` refuses every start, and for both strategies a later `-resume` refuses while it sits there, so moving it there and starting again is refused a second time: the message says so. The message also says which older log is never resumed after this: by name when the damaged log's start reads and another log in the folder shares it (a resume of that log), else in general words (if it continued or followed an older log, or you cannot tell). | Durable log runbook, "An unrecoverable log". Never resume a log the message names. Then move the log on to an evidence folder outside the state directory as [A log set aside in quarantine](#a-log-set-aside-in-quarantine) says, before the start. |
| `... could not be read, as the engine is not permitted to read it` | Refuses every start; the engine never skips it. | Fix the file's owner or mode (it belongs to `ti-trader`) and start again, leaving the log where it is. |
| `... could not be read, a fault in reading it, such as the disk, ... so it is or may be the latest run, an intact crashed run` | Refuses every start. This includes a stalled read (`multiple Read calls return no data or error`). | Fix the disk and start again, leaving the log where it is, never in `quarantine`. If the disk is written off, follow the give-up steps in the durable log runbook, "A log that cannot be read" (below). |
| `... could not be read, a fault in reading it, ...; if it persists, ..., a log holding a record, was modified after it` | Refuses every start: an older log cannot be read, and a newer one holding a record exists. | Fix the disk if you can; if not, check the service journal as the runbook says ("A log that cannot be read") before moving the file, unchanged, into `quarantine`, then on to an evidence folder outside the state directory: a Boost start and a later `-resume` refuse while it sits there. |

**Giving up an unreadable latest log.** Move it, unchanged, into
`quarantine` as evidence, and start a fresh run from a reconciled baseline
with an approval naming the latest run that can still be read. The engine
can check that approval only against that older log, so the approval is
your statement of what you checked at IBKR before the start: positions and
cash against the last readable journal; open orders cancelled or recorded;
the incident that log ended in carried in force (never loosened, cleared
only by its ID through the recorded recovery); and the Boost latch that log
ended with. An incident or latch change recorded only in the lost log
cannot be expressed in the approval, and decisions recorded only there are
gone. The kill switch is not part of the approval: a fresh run starts with
it released. Always state the book you read at IBKR in the approval
(`-positions`, `-cash`, `-currency USD`, typed right after reading it),
because the older log's last close is stale by at least a day and any fill
recorded only in the lost log would make the first reading differ from it
and halt the account. If you believe the lost log opened an incident,
settle the positions by hand at IBKR first. The reconciliation does
run: the fresh run's first reading from IBKR is compared with the book it
starts from, the one you state or else the readable log's last close, and a
reading that differs halts the account as unverifiable
([reconciliation](reconciliation.md), "What can go wrong"). But it compares
only positions and cash, not open orders, and it cannot know what the lost
log recorded, so it does not replace your check.

## A log set aside in quarantine

While Boost's state directory (`/var/lib/trend-investing/engines/boost`) has
a `quarantine/` holding any entry (a log or anything else; a folder named
`Quarantine/` or in any other letter case counts too), no Boost start goes on: not a fresh run, not a
resume, not a first run, and `operator approve` writes no approval for one.
A log set aside may hold a later latch, incident or spent sale the next start
would lose, and a fresh start never reads it to find out (a `-resume` reads the start of each entry only to refuse, below). The refusal reads:

| Message | What it means |
|---|---|
| `<prog>: <dir>/quarantine holds "a.log", "sub", set aside, so no Boost start goes on: stop for a person and follow docs/manual/restart.md "A log set aside in quarantine"` | Every entry of the folder is named, whatever its name or type (`run-7.log`, `run-7.log.gz`, `run-7.LOG`, `notes.txt`, a folder, a link, a pipe): the folder must be empty or absent for a Boost start. |
| `<prog>: <dir>/quarantine is a symbolic link` (or `regular file`, `special file`) `, not a plain folder, ...` | `quarantine` itself is not a real folder. |
| `<prog>: cannot read <dir>/quarantine: ...; no Boost start goes on: ...` | The folder could not be inspected or listed. |
| `operator: cannot name the engine's state directory: ...; give the full path as the manual's commands do` | The operator's `-log` or `-state-dir` is relative or unclean, has a component named `quarantine` in any case, has a symbolic link anywhere in it, or a part of it cannot be inspected. Nothing is followed or normalised. |
| `operator: -state-dir is required for a Boost first run` | A Boost first run's command names the state directory in full. IRA first runs leave `-state-dir` out. |
| `operator: -out ... is not written in -state-dir ...` | A Boost first run's `-out` must be an absolute, clean name directly in `-state-dir`, as the manual's command writes it, so a mistyped or other instance's `-state-dir` cannot pass the check for another folder. The approval itself does not record `-state-dir`. |

The check runs once, at admission, after every other refusal (an existing
`-log` or `-out` keeps its own refusal). It does not see a change made after
it; leave the state directory and its quarantine folder unchanged from the
approval until the start is admitted. The operator opens its `-log` before
this check, as it always has, so a `-log` that is a pipe can still block
that open: name only the regular log file. IRA (Momentum) fresh starts are
not checked against the folder.

**A resume, for both strategies.** Before Boost's check above, a `-resume X`
reads the start of each entry in `quarantine/` (every spelling), opening only
a regular file and never following a link (an entry swapped for a pipe or a
link after it was checked is refused for an IRA, `not a regular file, not
read` or the open's error, never waited on or read through; the opened file
itself is checked, so a pipe put back as a regular file after the open is
still refused), and only to
refuse (ADR 0027, "An
unrecoverable log is set aside", note of 2026-12-26). Nothing is created by a
refusal, and it repeats the same way at every restart until a person acts:

| Message | What it means |
|---|---|
| `engine: -resume names <X>, but <dir>/quarantine/<Q> (<cause>) is a log of the same start that continues it, or cannot be shown to hold nothing beyond it (ADR 0027 §6): a log that a set-aside run continued is never resumed, ...` | `<Q>` shares X's header and first record and holds more than X, differs from it, ends in a clean stop or in a torn tail (an unfinished last group, which may be a released group whose commit line was lost), or cannot be read past its start. ` (<cause>)` follows `<Q>` when its read stopped on a fault, and names that fault; an entry read whole has none. A resume of X would lose what that run recorded. **Never resume X**, even after `<Q>` is moved out. First establish from its records whether any entry repeats a key: the engine reads only the start of each entry, so it cannot rule one out further on. If one does, or you cannot tell, every move-out, fresh run and resume waits for the owner's decision and the engine stays stopped (the next row). If none does, start a fresh run from a reconciled baseline with `-approval` naming X ([durable log runbook](../runbooks/durable-log.md#an-unrecoverable-log), step 3), after moving every entry to an evidence folder outside the state directory. An entry the third row names beside this one, in the same message, gets this instruction too (its text says `The instruction above holds for it too.`). For an IRA the fresh run is the investigating person's recorded decision. **Except beside an entry that repeats a key** (the next row, in the same message): that entry stays where it is, and the message orders neither the move nor the fresh run. Both wait for the owner's decision on that entry; leave the engine stopped ([runbook](../runbooks/durable-log.md#a-log-that-repeats-a-key), step 3). |
| `... <Q> repeats a key (...): it should not have been set aside; stop for a person; keep it unchanged where it is; do not move, ...` | Stop for a person. This wins over every other instruction about the same folder, including the procedure below: a log that repeats a key is never moved by it; the owner decides ([runbook](../runbooks/durable-log.md#a-log-that-repeats-a-key)). |
| `engine: -resume names <X>, but <dir>/quarantine/<Q> (<cause>) is not shown to hold nothing beyond <X>: ... so no IRA resume goes on while it sits there` | IRA only. `<Q>` is another start (a fresh run that followed X may have been set aside), unreadable, a stray file, a folder, link or pipe. First establish from its records whether any entry repeats a key: the engine reads only the start of each entry, so it cannot rule one out further on. If one does, or you cannot tell, every move-out, fresh run and resume waits for the owner's decision and the engine stays stopped (the second row). If none does, and it may be a run that continued or followed X, or you cannot tell, **never resume X**: start a fresh run from a reconciled baseline after moving every entry in quarantine, unchanged, to an evidence folder outside the state directory (the procedure below). If you leave an entry in quarantine, the fresh run's own crash `-resume` is refused too. Only once a person has established from its records both that every entry of X's start has been shown neither to continue X nor to fork from its history, and that no run after X released an order or recorded a decision, move every entry out the same way and resume X. |
| `engine: <dir>/quarantine is a <kind>, not a plain folder, so no IRA resume goes on: ...` (or `cannot read ...; no IRA resume goes on`) | IRA only: the folder itself is not a real folder or cannot be listed. The message says to stop for a person and move nothing (step 1 of the procedure below). |

An IRA resume goes on beside an entry only when that entry is shown to be a
committed prefix of X that ends in neither a clean stop nor a torn tail (an
abandoned copy of X, or the log X resumed). A Boost resume beside anything still gets Boost's
presence refusal above. The engine cannot see a log moved out of the state
directory (a stated limit): once you move a continuation out, it is your
record, not the engine, that says X is never resumed.

The check is made only on a `-resume`, so it never blocks the recovery a
refusal names: once every entry is moved out (the procedure below), the fresh
run F with `-approval` naming X, written by `operator approve -log X`, starts
for both strategies, and a later `-resume F` of that run after a crash goes on.
An IRA fresh start is not checked against the folder, so F also starts with
an entry left in `quarantine/`, but `-resume F` is then refused while it sits
there: an entry of X's start is another start than F's, never shown to hold
nothing beyond F. The refusal's way on holds here too: stop for a person and
keep every log unchanged, and first establish from its records whether any
entry repeats a key, since the engine reads only the start of each entry: if
one does, or you cannot tell, every move-out, fresh run and resume waits for
the owner's decision and the engine stays stopped (the second row above). A
fresh run approved from F, or a resume of F that
cannot be read from its first record, gets the same refusal (a resume of F
whose first record reads, and that holds anything beyond F, differs from it,
ends in a clean stop or a torn tail, or cannot be read past its start, gets
the continuation refusal above instead), so never move an entry out
on the message alone. Only once a person has established,
from its records, that no entry repeats a key, that every entry of F's start has been shown neither to
continue F nor to fork from its history, and that no run after F released
an order or recorded a decision (for example, that every entry is of X's start, X's history and not
F's), move every entry out by the procedure below and resume F. If no entry
repeats a key, and an entry may be such a run, or you cannot tell, never
resume F: move every entry out by the procedure below, then start a fresh run
from a reconciled baseline. Dry-run and paper runs apply the same rule; a live
`-resume` is refused by the sending gate before the folder is read.

**The procedure**, done by the owner with the engine and adapter stopped and
every prerequisite of "An unrecoverable log"
([durable log runbook](../runbooks/durable-log.md#an-unrecoverable-log),
steps 1 to 3: evidence kept, reconciled baseline, the adapter's recent
history, inbox re-delivery) still met:

1. **Inventory first.** `ls -la` the state directory's `quarantine/` and write
   down every entry, name, type and size, before moving anything; do the
   same for any folder there named `quarantine` in another letter case
   (`Quarantine/`). Check each such folder is a real directory (`ls -ld`
   shows `d`, not `l`). **If one is not** (a linked `quarantine`, a regular
   file or pipe of that name) **or a check fails, stop for a person and
   investigate; move nothing.** Every entry inside, whatever its name or
   type (a log, `notes.txt`, a subfolder, a pipe, a link), is moved out in
   step 3: the folder must end up empty. **If the engine named an entry as
   repeating a key, stop: it is not moved by this procedure; the owner
   decides.** If the engine named a continuation or a later run, or you
   cannot tell, the run it continued or followed is never resumed after the
   move.
2. **Inspect the evidence folder.** Choose an evidence folder physically
   outside the state directory, such as `/var/lib/trend-investing/evidence/<date>`.
   Create it with `mkdir` (no `-p`), then check with `ls -ld` that it and
   every folder above it is a real directory, not a link, and that its full
   path does not start with the state directory's. If any check fails, stop
   for a person.
3. **Move every entry unchanged** with `mv -n` into the evidence folder (a link
   is moved as the link itself, never what it points to), and check each move
   against the inventory: the source is gone and the destination exists with
   the same type and size (`mv -n` silently skips an existing name). A
   skipped or failed move: stop for a person.
4. Check `quarantine/` and any other-case spelling of it are empty or gone
   (any entry left, whatever its name, refuses),
   then follow the existing give-up or first-run procedure.

The same steps 1 to 3 apply to a log moved straight from the state directory
to the evidence folder.

This **only restores today's ordinary admission checks**. It is **not** a
statement that the next start is safe: the engine still cannot tell whether
a set-aside log held a later run's latch, incident or spent sale, whether an
abandoned resume copy becomes a run again, whether an approval reuses a lost
run's ID, or whether an inbox instruction recorded only there is delivered
again. Every existing prohibition stands ("Keep the engine and adapter
stopped" above, [Investigating a Boost approval](#investigating-a-boost-approval),
and the operator manual's inbox re-delivery). IRA procedures are unchanged.

**Install precondition.** At the 2026-12-24 install, nine Boost logs were set
aside in the server's `engines/boost/quarantine/` (copies are on the Mac
mini). Before installing a build with this check, follow the procedure above
for them, or Boost's next start refuses (safe, but a stopped session).

## What the engine cannot tell

When you stop an engine, the last thing it does is add a short "stopped" mark
to the end of its log, and the engine refuses to resume a log with that mark
(ADR 0027, amended 2026-12-15). A run that resumed a crashed one and was
stopped before anything new happened is marked too, and is then the latest
run.

If anything is added after the mark, the engine treats the log as damaged and
refuses every start until you set it aside (durable log runbook, "An
unrecoverable log"), rather than take it for a crash. There are two
exceptions. When what follows the mark repeats a key or states one outside
ASCII, the message says the log "repeats a key" (or "states a key outside
ASCII"), and that instruction wins: stop for a person, keep the log unchanged
where it is, and do not set it aside (durable log runbook, "A log that
repeats a key"). And when the log's committed records hold a refusal that
stops both starts for a person, such as a refused broker snapshot or
reconciliation, a final fragment after it longer than any line the engine
writes, whether or not it begins with the mark, never changes that stop: the
message gives the refusal's stop for a person, and the log stays where it is
(ADR 0027, note of 2026-12-25, second). Shorter bytes after the mark are the
damage above even then: the log is refused as unrecoverable, and the
message gives the set-aside step, not the refusal's stop. Set a log aside only when the message
itself says to move it.

The absence of a mark does not prove a crash. These stops leave none either:

- a run stopped by a build older than the mark;
- a stop whose journal write failed before the engine could mark the log
  (`the journal was not written; ...`): the engine prints this only after
  it stops serving, never after a crash. Never resume this run. Once all
  stop conditions are resolved, the next start is a fresh run with the
  owner's approval (ADR 0027, amended 2026-10-17 and 2026-12-15). Use an
  earlier error's [manual row](engine.md#while-it-runs) only to investigate
  and preserve evidence;
- a stop where the engine installed the journal but could not flush its
  folder to disk (`the journal was written, but its name is not yet durable`).
  Follow the [engine manual](engine.md#while-it-runs) to preserve the
  journal. Never resume this run (ADR 0027, amended 2026-12-15);
- a stop whose mark could not be written (`the journal was written, but the
  durable log ... may not be marked as stopped cleanly`), or that overran
  systemd's stop timeout and was killed;
- a run stopped before it recorded anything past its configuration, which
  decided nothing: it restarts as a start cut short;
- a run that stopped itself with an error.

Without a clean-stop mark the engine goes on to its other resume checks;
they can still refuse the log, as for an input it failed to record or
process, or a replay that diverges (see the table above). Even if they pass,
**resume only a crash**. The engine died without being asked to stop or
stopping itself, for example in a panic or an out-of-memory kill. Check the
complete service journal for that run (`sudo journalctl -u ti-engine@<instance>`).
It must show no stop request from systemd (`Stopping ti-engine@...`), no
`wrote <journal>: N record(s)` line and no `engine: ...` stop error. A failed
unit alone does not prove a crash. A stop that overran systemd's timeout
is still a deliberate stop even if systemd killed the engine.

If you cannot tell, including when the service journal is incomplete or
lost after a power cut, treat it as **not a crash**. Keep both programs
stopped until all stop conditions are resolved, then start a
[fresh run](../runbooks/durable-log.md#start-a-fresh-run-after-an-earlier-one)
with the owner's approval (ADR 0027, amended 2026-10-17 and 2026-12-15).

The mark is not part of the record: it changes neither the final record hash
an approval names nor the journal. A program older than the mark reports it as
a torn tail of about a hundred bytes and reads everything else the same, so
install the reporter, the dashboard and the other readers no later than the
engine.

## What backs this

ADR 0027 and its amendments of 2026-10-17 and 2026-12-15 (accepted); ADR 0026, point 5
(state recovered from the record, never recomputed); ADR 0019 (recovery from
Degraded and Halted; one sale back to 98% per incident). Tests:
`TestAFreshRunAfterAPriorRunNeedsTheOwnersApproval`,
`TestAnApprovalMustNameTheLatestRun`, `TestAnApprovalFileStatesEveryKey`,
`TestACrashBeforeTheApprovalIsRecordedResumesWithIt`,
`TestARepeatedCrashBeforeTheApprovalIsRecordedResumesWithTheSameApproval`,
`TestACutShortFirstRunResumesWithoutAnApprovalAfterRepeatedCrashes`,
`TestAFreshRunCannotRepeatAStartThatRecordedNothing`,
`TestAFreshRunCannotRepeatTheStartOfAnEarlierRun`,
`TestAFreshRunAfterACutShortStartIsCheckedAgainstTheRunBeforeIt`,
`TestAResumeAbandonedPartwayIsNeverTheLatestRun`,
`TestAResumeAbandonedBeforeItCopiedPastItsConfigurationIsNeverTheLatestRun`,
`TestTheExactLatestResumesBesideAnAbandonedLogNamedAlikeButForCase`,
`TestAnAbandonedLogNamedExactlyIsStillRefusedWithItsOwnStep`,
`TestAWrongCaseSpellingOfAnAbandonedLogGetsTheLatestRunRefusal`,
`TestAWrongCaseSpellingOfALoneAbandonedStartGetsTheFirstRunStep`,
`TestAResumeOfALogOutsideAnEmptyLogDirectoryIsNotGivenTheFirstRunStep`,
`TestAnUnrecoverableLogIsSetAsideInTheQuarantineFolder`,
`TestACleanStopMarksItsLogAndACrashLeavesNone`,
`TestARunThatDidNotStopCleanlyLeavesNoMark`,
`TestAMarkThatCannotBeWrittenFailsTheStop`,
`TestAStopDuringAnInputMarksTheLogAfterItsGroup`,
`TestAStopBeforeTheStartIsCompleteLeavesNoMark`,
`TestAStopDuringAnInputTheRecorderRefusesIsNoCleanStop`,
`TestAnExistingStoppedLogIsRefusedWithTheFreshRunsStep`,
`TestAResumeOfACleanlyStoppedLogIsRefused`,
`TestAResumedRunStoppedBeforeAnyNewInputIsTheLatestRun`,
`TestNoRefusalSuggestsResumingACleanlyStoppedRun`,
`TestADecisionThatStartsAfterTheStopRecordsNothing`,
`TestABoostRunDoesNotResumeAcrossBuilds`,
`TestADirtyBuildThatDoesNotIdentifyItsTreeNeverResumes`,
`TestAnApprovalCannotUnderstateTheIncidentsSaleAttempt` (`cmd/engine`);
`TestAnApprovalNeverLoosensThePreviousRunsState`,
`TestAnInheritedIncidentSurvivesARunThatRecordsNoStateChange`,
`TestAnUndecodableRecordRefusesTheIncidentCheck`,
`TestAnApprovedLatchIsTheOneTheApprovedLogEndsWith`,
`TestALatchThatCannotBeReadRefusesTheStart`,
`TestTheLatchIsReadAtEveryVersionARetainedBoostLogHolds`,
`TestAReconciliationResultThatCannotBeReadRefusesTheFreshRun`,
`TestAKillSwitchAtAnUnknownVersionRefusesTheReading`,
`TestACashReadingAtAnUnknownVersionRefusesTheReading`,
`TestAnApprovalNeverUnderstatesTheSaleAttempt`,
`TestALogDirectoryIsClassifiedIntoRunsAttemptsAndEmptyStarts`,
`TestACleanlyStoppedLogIsNeverAnAbandonedAttempt`,
`TestChainHeadIsAResumedRunStoppedBeforeAnyNewInput`,
`TestAnEmptyDirectoryHasNoLatestRun`,
`TestAStartCutShortHoldsNothingPastItsConfiguration`,
`TestAnAttemptAtAStartIsALogOfThatStartHoldingNothingPastIt`,
`TestAReadFaultIsToldApartFromTheLatestRun` (`internal/restart`, where
these rules live; the commands only list and read the logs);
`TestAnApprovedFreshRunStartsFromTheApprovedLatch`, `TestApprovalInputRules`,
`TestAFreshRunNeverAttemptsAnIncidentsSaleTwice`,
`TestARecoveredDecisionNeverFollowsAnApproval`,
`TestAFreshRunReadsNothingBeforeItsApproval`,
`TestAnApprovalIsTheFirstInputAfterTheConfiguration` (`internal/targetweight`);
`TestAnIncidentsSaleIsAttemptedOnce` (`internal/risklimit`);
`TestOperatorRunApprovedValidate`, `TestAnApprovalStatesBoostsLatchExplicitly`,
`TestAnApprovalCarriesTheIncidentSaleAttempt`,
`TestDecodeOperatorRunApprovedRequiresEveryKey` (`internal/event`);
`TestALogCutAtAnyByteRecoversItsCommittedPrefixAndResumes`
(`internal/journal`: random short logs, each cut at every byte).

The engine writes the approval's attempt into its risk gate's one record
of the incident's sale, the same record the sale back to 98%
([states-and-kill-switch](states-and-kill-switch.md)) checks before
planning one and updates when it does: an incident whose sale was attempted
is never sold again, and one whose sale was not attempted is sold once,
tagged with that incident (`TestARestoredIncidentsEarlierAttemptIsNotRepeated`,
`internal/risklimit`).
