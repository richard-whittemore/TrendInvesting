# The engine

*For the owner. What the engine does, why it is built this way, what backs
each claim, and what happens when something goes wrong.*

## What it is

The engine is one program, `ti-engine` (source: `cmd/engine`). It makes every
trading decision. It does not talk to IBKR: a separate program, the
[IBKR adapter](ibkr-adapter.md), feeds it market data and account figures
and carries out what it decides. The two talk over a private socket (a
local connection between two programs on the same server), one message at
a time (ADR 0014, ADR 0025).

Before decoding a request, including a retry, the engine checks that each
field name appears only once in the outer JSON object. This includes
unknown fields and pairs with identical values. The engine reads JSON
escapes and ignores case as Go's JSON decoder does, so `configuration_hash`
and `Configuration_Hash` count as the same name. A repeated name stops
the run just as a refused sender does (ADR 0025, point 3). This check
leaves the payload bytes and each payload's own validation rules unchanged.

The engine checks the source and type of every message on that socket
(ADR 0025, point 3). The adapter uses `ibkr` for account and broker
snapshots, reconciliations, margin readings, prices (including a report
that a price is unavailable), fills, order updates and retirements.
It keeps the data job's name, `marketdata`, when forwarding bars, session
closes, calendars, session retractions, close histories and universe
snapshots. Each name is allowed only for its own messages.

The engine also checks every message, including a retry, against its own
configuration hash (`configuration_hash`) and full strategy version
(`strategy_version`, including the build, ADR 0016). Both fields are
already required on the socket. A missing or empty field still fails
envelope validation. A different value **stops the run** before the engine
looks up a previous reply, delivers operator or Flex records or spends a
sequence. The engine logs the refusal in the service journal. It adds
nothing to the durable log and writes only the earlier records to the
end-of-run journal.

Your instructions go through the [operator inbox](operator.md), where the
engine checks their times. Run approvals and Flex records come from their
own files. None of these can come over the socket. A resume or shadow
replay uses the log as recorded, without applying this socket check again.

The adapter is built: its main loop, its link to the engine's socket, the
real IBKR client, the paper sending switch (`paper_sending_enabled`, off as
shipped) and the delivery of the daily data job's stream (SPY's bar and the
session's close) behind one account reading after the close: the account
snapshot, the broker snapshot and the recorded mark (the bar's official
close), with a reconciliation of the same reading. A session is withheld
(`stale-account-snapshot`, below) only when that reading cannot stand for
the close, and a run's first reading that is not the book it is compared
with halts the account instead ([reconciliation](reconciliation.md)).
`make demo-boost-dry-run` shows a full run with an invented account.

One engine runs per account. Today the Boost account (the joint margin
account) and the Traditional IRA each have a configuration and run in
**paper** on the server: the engine decides and records everything, and the
adapter sends each order to IBKR's paper account (since 2026-11-20 for Boost
and 2026-11-30 for the IRA; [paper trading](paper-trading.md)). The Roth IRA
is on hold. Its template names D7-F with a one-share increment, as the
Traditional IRA does, and has a placeholder for your birth month. Neither an engine nor an adapter runs
for it. In **dry-run**, which the demo uses, the engine marks every order
"do not send".

## What it does, step by step

1. **It reads the account's configuration** (on the server,
   `/etc/trend-investing/engines/boost.config`). The repository ships a
   dry-run template (`deploy/etc/engines/boost.config`) that names no real
   account; the server's copy is yours to edit, names your account and mode,
   and is kept as you left it by every later `provision.sh`. The
   configuration says which strategy, which account, which mode (dry-run,
   paper or live) and the hard limits. It is fingerprinted (a "configuration
   hash", ADR 0016); any change is a new run, never a silent edit.
2. **It checks it may start.** It refuses to start, with a reason, when:
   - the build is not identified ("unstamped"): see *Build identity* below;
   - the mode you started it with (`-mode`) is not the mode in the
     configuration;
   - a paper configuration names a live account, or a live configuration a
     paper account (IBKR paper account numbers begin "DU");
   - the mode is live: no live order goes out before the limited-live gate,
     so only paper, bound to a paper account, releases orders to send (see
     [paper trading](paper-trading.md));
   - the mode is not dry-run, paper or live (the retired backtest mode is
     refused like any other unknown one, ADR 0029, point 4);
   - there is no durable log (`-log`): every mode needs one;
   - the configuration's `strategy_id` names no live strategy: the engine
     runs only the strategies in its one list, today `boost` and
     `momentum`, and has no fallback (ADR 0029, point 2), whatever the mode;
   - a Momentum file sets `execution.share_quantity` to `"minimum-lot"`.
     Only D7-F (`"fractional"`) is accepted at start. The shadow replay
     can still read recorded [D7-L](momentum-minimum-lot.md) logs, but a
     crashed D7-L run cannot be resumed by this build: `-resume` loads the
     file first, and a D7-F file does not match the D7-L log. Resume it
     with the build and configuration it started under, or move to D7-F
     with a reconciled, approved fresh run ([restart](restart.md)).
   - the durable log or the journal it is told to write already exists
     (a run name is never reused);
   - another engine of the instance is running: before it reads your
     approval or any earlier run's log, and before it creates its own log,
     the engine locks `engine.lock` in its state folder (the folder of
     `-log`) and holds it for as long as it runs, whatever log it writes, a
     resume's new log included, so two never run side by side and the
     approval it checks against the latest run stays true while it runs;
     `-log` and `-out` may not name that file; and an
     engine that cannot take that lock at all (a filesystem without
     `flock`) does not start either, leaving no log behind. The IBKR
     adapter's `settle-ended-run` reads the same lock as its proof that a
     run has ended ([re-delivery](redelivery.md));
   - this is a fresh run after an earlier one and you have not approved it,
     or the approval leaves out the state in force (see
     [restart](restart.md));
   - this is a paper account's first run and no approval states the book you
     checked in IBKR ([restart](restart.md));
   - a resume names a log that is not the latest in its folder, or one whose
     run was stopped cleanly rather than crashing.

   Every refusal, with the words it prints, is in "What can go wrong"
   below.
3. **It records the configuration first** in its durable log, so the log
   always says what it decided under, including the mode.
4. **Each session** the engine needs the SPY bar, an account snapshot
   (positions and value) as of the close, the current price ("mark") and
   "the session closed". The adapter delivers the bar and the close
   from the daily data job's file, behind one account reading after the
   close: the account snapshot and the broker snapshot (IBKR's view of the
   account, which the sale back to 98% and the margin alarm read), and the
   recorded mark. Boost's engine also accepts a **margin reading**
   (`account.margin.reading`) at any time of the day, which moves only the
   margin alarm ([states-and-kill-switch](states-and-kill-switch.md#the-margin-cushion-alarm));
   the adapter sends them every 5 minutes while the market is open, and an engine older than rules version
   1.36.0 refuses them, so the engine is installed first. When the reading cannot be stamped as of the close, the
   session is withheld (see "What can go wrong"). On the
   close the engine decides Boost's target (98% invested, or 147% when the
   boost is on), plans the one order that moves the account there, and
   checks it against the hard limits: the 150% exposure cap, the maximum
   order size, the price band around the mark (ADR 0026, point 3). An order
   that passes is **released**; one that fails is **refused** (the reasons
   and what follows are in [states-and-kill-switch](states-and-kill-switch.md)).
5. **Before it releases decisions, it writes.** The engine writes the input
   and its decisions to the durable log and flushes them to disk before
   releasing any of them (ADR 0027). If it cannot record the full group,
   it releases nothing from that input and stops with an error. A crash
   can lose at most the one input it was writing.
6. **In dry-run, every released order says `send: false`.** The adapter must
   never send it. Paper says `send: true` (live would too, but the engine
   refuses to start in live until the limited-live gate).
7. **When stopped** (SIGTERM, which `systemctl stop` sends, and which a
   normal shutdown of the server sends too), it also writes a journal of the
   whole run (ADR 0017) and prints `wrote <journal>: N record(s) over ...`.
   On a clean stop it marks the end of its durable log, so that log is never
   resumed ([restart](restart.md), "What the engine cannot tell").

### What dry-run simulates, and what it does not

Dry-run rehearses the decisions, not the trading. Nothing reaches a venue, so
no venue ever reports on an order. A momentum IRA plans its buys only once
every sell of the rebalance has ended (ADR 0026, point 2, "IRA execution"),
and would wait on an unsent sell for ever, withholding every later month as
`rebalance-in-progress`; Boost would count an unsent sell as still being
sold, and size every later sell smaller. So in dry-run, and only in dry-run,
the engine, momentum or Boost, records its own **synthetic** terminal report
for each order it releases:
an `execution.order.lifecycle` record at version 3 for a whole-share
order (Boost), or version 5 for a fractional-scale one (a D7-F momentum
IRA), marked
`"synthetic": true`, status `canceled`, with no venue order id and a message
saying it was never sent. The record comes straight after the release, in
the same decision. A momentum rebalance then plans its buys at the same
close, and next month is decided normally.

A synthetic report is never an execution. Nothing fills, so no proceeds,
commission or position change is counted, and the buys are budgeted from
the account's cash alone. The run's own orders never move the holdings, so
unless something else changes the account (a split, a deposit), each
month's dry-run decides from the same positions. `journal-query orders` shows the record as
`synthetic-lifecycle-canceled`. Paper and live never record one: there the
venue's own reports end each order. A synthetic report arriving as an input
is refused.

For Boost, the synthetic report is what keeps a dry-run's sizing honest.
The risk gate counts a released sell as still being sold until it ends, and
sizes every later Boost sell net of the shares still being sold (ADR 0026,
point 2, step 5). The synthetic report ends each dry-run order at its
release, so nothing of the run's own is ever counted as being sold. Each
exit is then sized from the account as the snapshot shows it, exactly as the
paper account would size it from the same holding once its earlier orders
had ended: the holding less the target, nothing netted. The same goes for
the broker-holding check, and the sale back to 98% nets nothing either,
though it is sized from the latest broker snapshot by its own rule. Nothing
of the run's own fills, so its orders never move the holding; each exit is
sized from the latest snapshot, which, with no split, deposit or other
change to the account, still shows the holding the run started with. A
fill or venue report on a dry-run order is refused, since no venue received
it. A dry-run Boost order is never watched for
a re-plan either: nothing can fill it, so its synthetic cancel is not an
order "ended unfilled" and plans nothing again. A run resumed in the middle
of a dry-run exit decides exactly as the run that was never stopped. (Before
target-weight rules version 1.22.0 Boost recorded no synthetic report, so a
dry-run's first exit sell stayed pending for the rest of the run and every
later exit was smaller than paper's, or nothing.)

Nor does a dry-run Boost run wait for a venue's verdict on its orders: it
lists none as awaiting one (`undecided_orders`), and each decision records
`no_venue: "dry-run"` instead, so its rejection count never moves
([boost](boost.md)).

## Build identity

Every decision carries the build that made it. A build is "stamped" with the
git commit it came from by `make engine` or `deploy/build-engine.sh`
(`scripts/build-stamp.sh`: `git describe --always --dirty`, and for a tree
with uncommitted changes a fingerprint of the whole tree after "-dirty-", so
two different sets of changes are two builds). A plain `go build` is
unstamped ("dev"), and the engine refuses to run on it in any mode,
because two different unstamped builds would look like one, and the rule
that a run never continues on a different build (ADR 0027, amendment of
2026-10-16) could not work. For the same reason a build stamped only
"-dirty" may run but is never resumed. `deploy/build-engine.sh` refuses a
dirty tree outright (`scripts/build-stamp.sh --require-clean`): the server
only ever runs a committed build.

## How it is started

systemd starts it from `deploy/systemd/ti-engine@.service` with every setting
written out: `-mode` (from `/etc/trend-investing/engines/<instance>.env`,
`TI_MODE`), `-config`, `-socket` (in `/run/ti-engine-<instance>`, a folder
only the engine's user can open), `-log` and `-out` (named by `TI_RUN`),
`-as-of` (`TI_AS_OF`) and, for a restart, `-approval` or `-resume`
(`TI_RESTART_ARGS`; both together only to resume the latest run, crashed
with its configuration its only committed record before its approval was
recorded; a log holding no committed record, or a resume abandoned
partway, is refused whatever is given; [restart](restart.md), "Resuming
after a crash"). A paper or live first run needs `-approval` too, naming the file
`operator approve -first-run` writes, and so does a dry run the IBKR
adapter feeds, which otherwise halts on its first reading. You write `TI_RUN`, `TI_AS_OF` and `TI_RESTART_ARGS`
before every start in `/var/lib/trend-investing/engines/<instance>/run.env`
(the example is `deploy/etc/engines/run.env.example`; the steps are in
`docs/runbooks/durable-log.md`, "Restarting an engine"). The unit is skipped
until the stamped binary, the account's `.env` and its `.config` are
installed, and systemd refuses to start it after a boot until you unlock the
secrets with `sudo ti-unlock` ([server](server.md), "Unlocking the secrets
after a boot"). The Roth IRA's template is installed too, but the engine
refuses it while its birth month is the placeholder.

systemd never restarts it by itself (`Restart=no`); restarting is your step
([restart](restart.md)). The engines are not started at boot, and the
provisioner disables any engine an earlier version of it had set to start at
boot. Start the engine before its adapter: the adapter reads the engine's
durable log and refuses to start without it.

When it is up it prints `listening on <socket>`. Before that, an approved
first run prints `recorded the owner's approval of the account's first run
...`, a fresh run after an earlier one prints `recorded the owner's approval
of a fresh run after <log> ...`, and a resume prints `resumed N record(s)
from <log>`. Read these with `journalctl -u ti-engine@<instance>`.

## Your instructions while it runs

Started with `-operator <folder>`, the engine reads your kill switch, alert
acknowledgements and rebalance clearances from that folder, which `operator`
writes, and records each in its durable log before its next input from the
adapter ([operator](operator.md)). Recording an instruction proves only
that it reached the log. [Check for a refusal and the effective switch
state](operator.md#checking-the-switch).

The server's service file passes it: `-operator
/var/lib/trend-investing/engines/<instance>/operator`, the folder the
provisioner creates, owned by `ti-operator` in the engine's group, mode
`0750`. The engine refuses to start if the folder is missing, if it could
write it itself, or if it cannot read it ([operator](operator.md), "Who can
write an instruction").

A file the engine has settled (delivered, skipped as a copy or refused)
stays in the folder. While the run lasts, the engine hashes each file that
run settled again at every scan, before it delivers anything, and stops the
run if one changed, is gone, is no longer a regular file (a link is never
followed) or cannot be read, naming it and its hash. The
change is never applied. Follow [When a settled record fails its
check](operator.md#when-a-settled-record-fails-its-check) before starting
again; that section also says what the check does not cover yet (a restart
forgets the hashes).

**If you cannot confirm the switch, need all orders stopped or plan to sell
by hand, stop the adapter first, then the engine.** For Boost run
`sudo systemctl stop ti-adapter-boost && sudo systemctl stop ti-engine@boost`.
For the Traditional IRA run
`sudo systemctl stop ti-adapter@trad-ira && sudo systemctl stop ti-engine@trad-ira`.
If the adapter fails to stop, check its journal before going on. In IBKR's
own app check and cancel working orders and confirm none remain. Follow
[Selling by hand safely](states-and-kill-switch.md#selling-by-hand-safely)
before a hand sale. Even with the switch on, the sale back to 98% can go.

Stopping the engine alone is not enough: an order it has released
waits in the adapter, and goes out once the Gateway is back the same day,
more than 5 minutes before that session's close (from then on the adapter retires the order: [order lifecycle](order-lifecycle.md), "An order IBKR can never accept"). A
fresh run's adapter never sends an earlier run's order: it stops naming it,
and you settle it with `relay.py resolve --run-ended` ([paper
trading](paper-trading.md), "What can go wrong"). For a refusal in the
current run, follow [expiry and refusal](../runbooks/first-paper-order.md#d1-expiry-and-refusal).
The relay retires an expired release itself. A hard-limit refusal, or an
order IBKR cannot accept as written, needs the owner's `retire` command. If the order may have reached IBKR,
[check IBKR first](../runbooks/first-paper-order.md#d2-the-program-stopped-while-sending).

## Your deposits and withdrawals

Started with `-cash-ledger <file>`, the engine also reads the Flex reader's
ledger of the account's deposits and withdrawals, the costs in `costs.jsonl`
and the reader's status beside them. It records new transfers first, costs
next and the status last, before the adapter's next input. The server's
service file passes the account's own: `-cash-ledger
/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl` (through
`TI_FLEX_DIR`). The engine only reads it; a recorded transfer explains the
cash it moved at the next reconciliation ([reconciliation](reconciliation.md),
"Deposits and withdrawals, read from IBKR", which also lists what can go wrong
with it).

## When two inputs share an ID

One ID names one input (ADR 0027). The engine skips an identical copy
without using another sequence number. For [operator instructions](operator.md#the-operator-inbox)
it checks every log in the engine's log folder. For Flex it checks only
this run, including the log it resumed. A fresh run reads the ledgers
again. A cost restatement with its own `:restated:N` ID is a new input.

Flex checks each ledger as a whole first. If a transfer or cost appears
twice under the same ID in one file, the engine reports the line, skips
that entire ledger and continues with the other file.

If the content differs, the engine stops with `ID <id> conflicts with the
input in <log> at sequence <n>`. Look just before the ID for the operator
file or the Flex record type and file. A transfer and a cost can have the
same ID, so check both ledgers. The engine checks each operator file and
each Flex record at its turn, in order, so everything ordered before the
conflict is delivered and nothing after it is touched: a later operator file
gets no `.delivered` or `.refused` note, even a copy or an unreadable one.
An operator file dated too far ahead whose ID the log already holds is this
conflict, not a refusal for its time. The engine leaves the conflicting input
pending, writes no note and applies nothing further, including the adapter's
input. It leaves the Flex files untouched. Earlier records stand. The
number after `recorded through sequence` or `the log ends at sequence` is
the last recorded input and can be later than the original. If the logs
themselves disagree at startup, the engine refuses to start and gives both
log locations and sequence numbers. That happens in two ways:

- The logs in the engine's log folder hold different operator inputs under
  one ID, whether in two logs or within one log (checked on every start with
  `-operator`, fresh or resumed). This check runs first: a resumed log that
  contradicts itself on an operator input gives this operator-history
  message, not the `-resume` one below, and a fresh start is refused too.
- The log being resumed holds two different inputs under one ID, whatever
  their sources, and whether or not `-operator` or `-cash-ledger` is set, or
  holds the same input twice: one log holds one entry per input ID, and a
  resume would apply both. The message starts `-resume <log>:` and ends
  `so the run cannot start`.

Moving an inbox file aside clears neither refusal. A run cannot resume
across builds, but the two-logs comparison reads every log in the folder,
older builds' included, and runs before the resume's build check, so it
can report a contradiction an older build's log holds even when the resume
asked for would be refused for crossing builds. Only the check of the
resumed log itself runs after the build check. The same input in an original log and in the run that resumed it is
not a contradiction: they start normally. Shadow replay checks each log
alone, so it does not find a disagreement between two logs.

To check a log folder for the two-logs case before installing a build, start
that build against a copy of the folder in a scratch directory, with the
account's `-operator` inbox copied beside it. The engine checks the logs
only after its earlier startup checks pass, so set the copy up to pass them:

- a copy of the account's configuration with its mode set to dry-run, run
  with `-mode dry-run` (the installed configurations are paper, and the
  engine refuses dry-run against them);
- an `-approval` for a fresh run that names the copy's latest log, as
  [restart](restart.md#starting-a-fresh-run) says, since a fresh start in a
  folder that holds logs is refused without one;
- the copied inbox and its files owned by a user other than the one running
  the check, and not root, with the mode the
  [inbox steps](operator.md#the-operator-inbox) give.

Any other refusal, from the mode, the approval or the inbox, means the check
did not run and says nothing about the logs. The check passed only when the
engine prints `listening on <socket>` and waits for the adapter; stop it then.

1. Stop the adapter. Preserve its [pending file and outbox](redelivery.md),
   the service output, the logs and the files named in the error. Open an
   issue with both sequence numbers and the ID, with the account number in
   it replaced by `<account>`: an operator ID contains the account, and the
   repository is public. Keep the full ID, the logs and the files on the
   server.
2. Compare the original log entry with the named record. For an instruction,
   follow the [inbox steps](operator.md#the-operator-inbox). For Flex, check
   the account, transaction and amounts against IBKR's statement. For a
   status, compare the reader's check time, including its time zone offset,
   and the day it covered. A change to the counts alone has no effect.
3. Resolve the cause before [restarting](restart.md). Do not edit the logs,
   the ledgers or the adapter's pending input. A resume can stop on the same
   conflict again. If an earlier input took the adapter's sequence, its retry
   will be out of order. Leave the adapter stopped for investigation.
4. End the stop the way its case needs, once the investigation says which
   input is right:
   - **An operator file in a running run:** move the conflicting file out
     of the inbox, unchanged (the
     [inbox steps](operator.md#the-operator-inbox)).
   - **A Flex record in a running run:** a Flex record cannot be moved
     aside, and a resume of the same run reads the same index, so it stops
     again. If the reader's files now hold one record for the ID and the
     conflict is only with the previous run's index, a fresh run clears it:
     it starts with an empty Flex index ([restart](restart.md)). If the
     reader's files still hold both records under the ID (a transfer and a
     cost, say), a fresh run reads both again and stops again. Leave the
     account stopped and open an issue for a reader or data correction that
     keeps the evidence. Approve another run only once a search of both
     files for the ID finds one record.
   - **Two logs that disagree at startup, or a resumed log that
     contradicts itself:** a log is evidence of a run's state, not only of
     the conflicting input, and a log that contradicts itself cannot be
     resumed. Before moving any log, go through the history of every
     affected run: outstanding orders, any incident left in force (a Halted
     account), any sale it attempted, and which later runs and approvals
     name the log. Moving a log loses that history: the engine checks the
     next approval against the latest log left in the folder, and the
     adapter refuses to start while a log its recent run names is missing.
     Before moving a log, move aside, unchanged, every operator inbox file
     that has neither a `.delivered` nor a `.refused` note, whatever it
     holds: once the log is gone, nothing stops the engine applying an
     instruction whose only record was in it, or one whose ID only that log
     held with other content ([operator](operator.md), the inbox markers).
     Deliver none of them again until each one's ID has been searched for in
     the logs left and its intent is settled. A fresh run starts with the
     kill switch released, and `operator approve` reads only the log given
     with `-log`, which must be the latest run left in the folder (the
     engine refuses an approval made against another log at start): if
     the switch should stay engaged, record it again
     with [the account's command](states-and-kill-switch.md#the-kill-switch)
     before you start the engine ([operator](operator.md), the fresh-run
     approval). If the intended switch state cannot be established, keep the
     account stopped.
     Only where the investigation shows the remaining logs and
     IBKR's records establish the account's state, move the log, unchanged, into
     the quarantine folder ([durable log runbook](../runbooks/durable-log.md),
     "An unrecoverable log", step 2), reconcile the account with IBKR, and
     start a fresh run from a starting book you have checked, as
     [restart](restart.md) says. For Boost, a log left in `quarantine/`
     refuses every start: follow [A log set aside in quarantine](restart.md#a-log-set-aside-in-quarantine)
     (its inbox precautions above still stand) before the start. For an IRA
     too, a `-resume` refuses while `quarantine/` holds any entry not shown to
     hold nothing beyond the resumed log ([restart](restart.md#a-log-set-aside-in-quarantine)). Never edit
     or delete a log. If the
     remaining evidence cannot establish a safe restart, keep the account
     stopped for the owner.

## What can go wrong, and what the program does then

Messages are quoted from the start of what the engine prints (after
`engine:`); the rest of each message names the file or value concerned.
Read them with `journalctl -u ti-engine@<instance> -n 20`.

### When it starts

| What you see | What the program does | What you do |
| --- | --- | --- |
| `-mode dry-run refuses an unstamped build ("dev")` (or `paper`, `live`) | Refuses to start; writes nothing. A plain `go build` is unidentified, so its decisions could not be told from another build's. | Build from a committed tree with `deploy/build-engine.sh` (or `make engine` on the Mac), and on the server install a build only as [server](server.md), "Installing a build", says. |
| `-resume refuses build "...-dirty"` | Refuses to resume on a build that names uncommitted changes without its tree fingerprint. | Rebuild from a committed tree; see [restart](restart.md). |
| `-mode X does not match the configuration's mode "Y"` | Refuses: the mode is part of the hashed configuration. | Make `TI_MODE` in `/etc/trend-investing/engines/<instance>.env` match the `mode` in `<instance>.config` beside it. Both are the server's own files: edit them there, since `provision.sh` keeps them and only puts the shipped ones beside them as `.example`. A changed configuration is a new run. |
| `strategy_id "..." is not a live strategy: the engine runs only boost or momentum` | Refuses to start; writes nothing. The configuration names a strategy the engine does not run, and there is no fallback strategy (ADR 0029, point 2). | Correct `strategy_id` in the server's `/etc/trend-investing/engines/<instance>.config` (`boost` for the joint account, `momentum` for an IRA). |
| `the configuration in ...: D7-L (execution.share_quantity "minimum-lot") is retired. Only D7-F ("fractional") is accepted` | Refuses to start; writes nothing. D7-L is retired ([minimum lot](momentum-minimum-lot.md)), and this build does not resume a crashed D7-L run either. | Set `execution.share_quantity` to `"fractional"` with `fractional_increment` `"1"` in the server's `/etc/trend-investing/engines/<instance>.config`, as `trad-ira.config` has, and set the adapter's `account_snapshot_version` to 6 in the same change (the adapter only sends fractional quantities at version 6; [first dry-run day](../runbooks/first-dry-run-day.md), I-1). That is a new run: record a fresh-run approval after reconciling ([restart](restart.md)). To resume a crashed D7-L run, use the build and configuration it started under. |
| `-mode live is refused until the limited-live gate` | Refuses: no live order goes out before that gate. | Nothing. Use dry-run or paper ([paper trading](paper-trading.md)). |
| `the configuration in ... is invalid: ... mode paper names account "...", but an IBKR paper account ID begins "DU"` (or the reverse for live) | Refuses: a paper run is bound to a paper account and a live run to a live one. | Correct `account_id` or `mode` in the server's `/etc/trend-investing/engines/<instance>.config`. Never put your account number in the repository, which is public. |
| `read the configuration`, `decode the target-weight configuration in ...`, or `the configuration in ... is invalid` | Refuses: the file is missing, is not JSON, has a key the engine does not know, or breaks a rule (each broken rule is listed). | Fix the server's `/etc/trend-investing/engines/<instance>.config`, comparing it with the shipped `<instance>.config.example` beside it. For an IRA, `glide birth value must be YYYY-MM ...` means your birth month is not filled in yet ([momentum](momentum.md), "Starting the Traditional IRA's engine in dry-run"). |
| `-mode is required`, `-mode must be one of ...`, `-socket is required`, `-config is required`, `-out is required`, `-as-of is required` or `-log is required in -mode ...` | Refuses: there is no default for any of these. The service file always passes them, so on the server this means `run.env` or the account's `.env` lacks a value. | Fill in `TI_RUN`, `TI_AS_OF` (and `TI_MODE` in the `.env`) as the durable log runbook says. |
| The unit fails at once and `systemctl status` says `Failed to load environment files` | The engine never ran: `run.env` is missing. The unit requires it and does not guess. | Write `/var/lib/trend-investing/engines/<instance>/run.env` (`docs/runbooks/durable-log.md`, "Restarting an engine"). |
| `systemctl status` says the unit was skipped because a condition was not met | The engine never ran: the binary, the account's `.env` or its `.config` is not installed. | Install the missing piece: `sudo deploy/provision.sh services` installs the settings, and [server](server.md), "Installing a build", says how the engine itself is installed. |
| `systemctl start` says `Assertion failed on job for ti-engine@<instance>.service` | The engine never ran: the server was rebooted and the secrets are still locked. | Run `sudo ti-unlock` and type the passphrase ([server](server.md), "Unlocking the secrets after a boot"), then start again. |
| `-as-of must be an RFC 3339 time` or `-as-of must be nonzero` | Refuses. | Write `TI_AS_OF` as `2026-10-20T20:00:00Z`, say. |
| `-log and -out both name ...` | Not seen in practice: the log and the journal must be two files, but a `-log` must end in `.log` and a `-out` must not, so a pair naming one file is refused first by a suffix rule: as `-out ... ends in .log` when the shared name ends in `.log`, and as `-log ... does not end in .log` when it doesn't. The check stays as defence in depth. | Nothing on the server (the unit names them `<TI_RUN>.log` and `<TI_RUN>.journal`). |
| `-out names ..., the instance lock an engine holds in the folder of -log` | Refuses before it writes anything: the journal would be `engine.lock`, the file the engine locks for as long as it runs, so the journal could never be installed when it stops. The engine reserves `engine.lock` in every case spelling (`Engine.Lock` too), so the check also holds on a folder that ignores case. A `-log` naming `engine.lock` is refused first as `-log ... does not end in .log`. | Nothing on the server (`TI_RUN` names `<TI_RUN>.log` and `<TI_RUN>.journal`); by hand, choose another file name. |
| `... already exists: a durable log is recorded evidence and is never appended to or overwritten`, or `... already exists: a journal is recorded evidence and is never overwritten` | Refuses: `TI_RUN` names a run that already has a log or journal. | Set `TI_RUN` to a new name. Never delete or move the old files. |
| `another engine of this instance runs: it holds .../engine.lock, the instance lock ...` | Refuses before it writes anything: another engine of the same account is running from the same state folder. | Check `systemctl status ti-engine@<instance>` and any engine you started by hand; stop the other one before starting this one. Never delete `engine.lock`. |
| `take the instance lock .../engine.lock: ...: the engine does not start without it ...` (`no locks available`, `operation not supported`), or `open the instance lock ...` | Refuses before it writes anything: the state folder's filesystem cannot hold the lock (a network or unusual mount), or the folder cannot be written. No log is left behind, so the same `TI_RUN` can be used again. | Keep `/var/lib/trend-investing/engines/<instance>/` on the server's local disk with its usual owner and mode (`provision.sh`), then start again. |
| `... so this is a fresh run, and a fresh run decides nothing until the owner's approval is recorded` | Refuses: the folder holds an earlier run, so this start needs your approval. | Write one with `operator approve` and pass it as `-approval` in `TI_RESTART_ARGS` ([restart](restart.md)). |
| `... is the one it opens with ...: resume ... or declare a new start with -as-of`, or `... opens with this run's configuration input ...: declare a new start with -as-of` | Refuses: `TI_AS_OF` repeats the start of an earlier run in the folder. | Choose a new `TI_AS_OF`, or resume the cut-short log; see [restart](restart.md). |
| Any other refusal naming an approval, a resume, a log in the folder, a build or a latch | Refuses to start, naming what does not match. | See [restart](restart.md), "What can go wrong", and `docs/runbooks/durable-log.md`. |
| `the operator inbox ...` or `the operator inbox ... is not a directory` | Refuses: the `-operator` folder is missing, cannot be read, or the engine could write it itself. | Run `provision.sh` again, or fix the folder as [operator](operator.md), "Who can write an instruction", says (`sudo chown ti-operator:ti-trader <inbox>`, mode `0750`). |
| `ti-data refused: ... no bars for trading day ...` or `HTTP <code> from ...` in `journalctl -u ti-data` during the warm-up | The configuration's `warm_up_start` is earlier than the history Massive (the market-data provider) gives this account's plan, so the data job writes no stream and the engine gets no bar to decide from. A bar earlier than `warm_up_start` that does reach the engine is refused (`targetweight: bar ... precedes the warm-up start`). | Move `warm_up_start` (in the server's `/etc/trend-investing/engines/boost.config`) to an NYSE session inside Massive's history, still long enough for the indicators (`ti-data` refuses a history shorter than the longest window). That is a new configuration, so a new run: approve a fresh run, run the warm-up with `ti-data --backfill-from <new date>` ([market data](market-data.md)). |
| `ti-data refused: warm_up_start ... is not an NYSE session` | The data job refuses the configuration. | Pick a trading day for `warm_up_start`, as above. |

### While it runs

| What you see | What the program does | What you do |
| --- | --- | --- |
| `stale-account-snapshot`. Alert: `<account>: decision withheld (stale-account-snapshot)`, urgent, sent once for each run of sessions withheld for this reason | No target is decided for the session and no order is planned: there is no account snapshot as of the session's close, or only one taken after it, and orders are valued at that close (ADR 0026, point 2). Boost's latch (whether the boost is on) still moves, so a change withheld one session is ordered the next. The same holds for a momentum IRA, whose month is withheld; its alert is `<account>: rebalance withheld (stale-account-snapshot)`, repeated until you acknowledge it ([momentum](momentum.md)). It happens when the adapter's reading after the close cannot stand for the close; the broker snapshot's `not_as_of_close` names every condition that failed: read before the close, or read on a later New York date than the close without the Flex reader's executions proof reaching the midnight that starts the reading's day (no proof, one set aside, or a statement ending too early), with an execution at or after the close in that proof, or read at or after the next session's open (your decision of 2026-10-27; [reconciliation](reconciliation.md), "The executions proof"); an open order for the account at IBKR from any client (working, pending or cancel-pending); IBKR's executions not read in full; an execution in IBKR's list, or a fill in the program's own record, at or after the close or in the 5 minutes before it (IB Gateway's clock may be that far off); IB Gateway's clock or time zone not trusted; a holding with no official close in the file; IBKR's own net liquidation not above zero; holdings that are not the previous close's adjusted by the fills recorded since; cash more than 1% of the net liquidation at the close (IBKR's own at the read when the account cannot be valued at the close) from the previous close's adjusted by those fills; or a snapshot the engine already holds as of this close or later. Both snapshots are then stamped at the read time. A run's first reading that is not the book it was compared with is different: no snapshot is sent at all, only its reconciliation, and the account **halts** as unverifiable (next row). | Check why in the adapter's log (`journalctl -u ti-adapter-boost`), and that IBKR answered the account read. A session withheld for working orders or a late execution decides normally the next day. |
| A run's first reading is not the book. Alert: `<account>: reconciliation unverifiable (<id>)`, the adapter's log saying the holdings or cash are not the previous close's (or your starting book's) adjusted by the fills | The reading is not the book it was compared with, so the adapter sends its reconciliation alone and no snapshot; the engine, holding no book, finds it unverifiable and the account goes **Halted**. Nothing of that reading is taken as the book. | Read the book in IBKR and start a fresh run whose approval clears the incident and states that book, typed right after reading it ([approval with the starting book](restart.md), adding `-clear-incident <id>`); never a resume. See [reconciliation](reconciliation.md), "What can go wrong". |
| A close snapshot holds shares the book and the fills since it do not explain (a trade during the session the engine did not place, a fill it was never given, or a journalled fill IBKR does not show). Alert: `<account>: reconciliation unexplained (close-snapshot:<snapshot ID>)` | Before every account snapshot after a run's first becomes the book, the engine compares its holdings with the book in force plus the fills, dividends and splits journalled since. A difference goes **Degraded** on that stock (no buys, the stock frozen) and is recorded with the snapshot as its input; the snapshot is still the book the next decision sizes from. A delisting, merger or symbol change journalled since the book cannot be applied, so the check is unverifiable and the account goes **Halted**, as for any unverifiable reconciliation. Cash is not compared. When the delivery's reconciliation already reported the same holdings, with no fill or corporate action dated between the reconciliation's reading and the snapshot's (whichever came first), nothing more is sent; a Halt is sent unless the account is already Halted for the same change. | Find the trade in IBKR, then recover as for any unexplained difference (Halted: a fresh run whose approval clears the incident, `docs/runbooks/halted-account.md`, "Recover"): [reconciliation](reconciliation.md), "What can go wrong", and `docs/runbooks/reconciliation.md`. |
| `missing-bars`. Alert: `<account>: decision withheld (missing-bars)`, urgent, sent once for each run of sessions withheld for this reason | A session closed without the bar the decision needs, so nothing is decided. **Boost** withholds that session only and decides again at the next session with a bar, its readings computed over the closes it has (the missing close is not filled in), naming the gap (`gap_sessions`); one page per gap ([boost](boost.md)). A **momentum IRA** withholds when a held or targeted name, a ranked name or the trend instrument has no bar for the decision session, or a decision session never closed; its alert is `<account>: rebalance withheld (missing-bars)`, repeated until you acknowledge it. | Find why the bar is missing: `journalctl -u ti-data` and the data job's stream ([market data](market-data.md)). For Boost nothing more: the run recovers by itself, so do not start a fresh run for a gap. For a momentum IRA, see [momentum](momentum.md). |
| An order breaks a hard limit, or the kill switch or a Degraded or Halted state stops it | The risk gate refuses it. | See [states-and-kill-switch](states-and-kill-switch.md), "What can go wrong". |
| An input refused with a message starting `targetweight:` (a bar out of order, for another instrument, on another price base, or before the warm-up start) | Nothing is decided from that input; the adapter is told why. | Read the adapter's journal: it is a fault in what was delivered, not in the decision. See [IBKR adapter](ibkr-adapter.md) and [market data](market-data.md). |
| `targetweight: retirement ... names order ..., which a venue has named or reported executed, in a record read or refused` (Boost), or `... retires order ..., which a venue record names, so it was sent or may have been` (the Traditional IRA) | The order may have reached IBKR, so the engine refuses to count it as never sent, and plans nothing in its place: "A refused report from IBKR, and the order it names", below. | Do not retire it again. Look in IBKR for the order and any fill of it, then start a fresh run you approve with what the account really holds ([restart](restart.md)); in Boost, if the order is the sale back to 98%, the approval states it attempted, and any sale still needed is yours to make by hand. |
| `the run stops for a person to investigate ...: the engine counted ... and then failed, so its state needs investigation` | The engine counted a report and then failed at what should follow, such as planning the buys after the last sale. It records that, answers the adapter, and stops with an error, so its unit fails and you are paged. `-resume` refuses the log. | "A report counted before the engine failed", below. Leave the log unchanged, check every open order and trade at IBKR, and open an issue. |
| `input "..." of type "..." names source "...", and this run's configuration names the adapter "ibkr"` | The source is unknown or the message type is not allowed for that source. Even a message labelled `ibkr` is refused if it carries an operator instruction or a data job message. In dry-run, paper or live the engine decides nothing from it and stops with an error, so its unit fails and you are paged (ADR 0025, point 3). The service journal gives the ID, type and source. The durable log has no record of the message. | Read [the stop sentence](restart.md#the-stop-sentence) first. Stop the sender. Compare the ID, type and source in the engine service journal with the adapter’s pending input. If a foreign process sent it, keep that process stopped. If the configured adapter sent it, leave the adapter stopped and open an issue. Preserve its [pending file and outbox](redelivery.md). The adapter retries the same input, so check that the installed builds agree on that type and source before restarting. **The engine stopped itself. Never resume this run.** Once all stop conditions are resolved, start a [fresh run with the owner's approval](../runbooks/durable-log.md#start-a-fresh-run-after-an-earlier-one) (ADR 0027, amended 2026-10-17 and 2026-12-15). If the stopped run only copied an earlier log, keep the copy as evidence and name the original in the approval. |
| `invalid_frame: duplicate top-level JSON key` in the adapter's log | A request repeated a field name. The reply contains only this error, without an input ID or sequence. A frame the engine reads as repeating a field name stops the run even when it is otherwise malformed JSON. This is deliberately strict: the adapter never sends malformed JSON, so such a frame means something is wrong, and the way on is the same as for any repeated field. The engine stops with an error even if it cannot send the reply. Its unit fails and you are paged (ADR 0025, point 3). The service journal gives the duplicate-key reason, or any other failure alongside it or in its place: an earlier stop cause is kept first, and a run already refusing decisions after an abandoned one names that instead. When the frame was refused while an abandoned decision was still running (`while an abandoned decision was still running`, or a `deadline passed` cause when that decision had just passed its deadline), and that decision then fails, the run's final error names that failure too, after the refusal: `the decision still running then failed to record` for a recording failure (followed by `engine: recording failed, so the run stops; recover the log to see where it ends` when the disk failed), or `the decision still running then failed` for any other. The refusal still decides the stop, and the way on starts at [the stop sentence](restart.md#the-stop-sentence), never a resume. The engine skips the lookup of earlier replies, delivers no operator or Flex records and records nothing from the request. | Read [the stop sentence](restart.md#the-stop-sentence) first. The adapter stops and keeps the input. Preserve its [pending file and outbox](redelivery.md). Leave the sender stopped and investigate how it wrote the repeated field. Never edit the saved input to choose one value. **The engine stopped itself. Never resume this run**, even if the duplicate key was the only error. If the service journal names another failure alongside the refusal or in its place, the decision may have failed to record. Use the other row only to investigate and preserve evidence. For a deadline or an abandoned decision, check the timeout row below and every order at IBKR. For a recording or journal failure, check free space and recover the log to see where it ends. Once the sender is fixed and all stop conditions are resolved, start a [fresh run with the owner's approval](../runbooks/durable-log.md#start-a-fresh-run-after-an-earlier-one) (ADR 0027, amended 2026-10-17 and 2026-12-15). If the stopped run only copied an earlier log, keep the copy as evidence and name the original in the approval. |
| `refused input` for a different run, naming `configuration_hash` or `strategy_version` | The sender and engine disagree about the configuration, strategy, rules version or build. The engine stops without recording the exchange. The service journal shows the received and expected values even if the sender lost the reply. Long values are shortened for display. | Stop the sender and preserve the [pending file and outbox](redelivery.md). Check that the adapter reads the log belonging to the engine whose socket it uses. Compare the pending input with the log header and check the account, mode and build. Leave the adapter stopped if you cannot explain the difference. Follow the [restart instructions](restart.md) once the cause is clear. Never edit the pending input to make it match. |
| `... was recorded at sequence N with incomplete decisions, so the run stops` and `emission K of event ... cannot be journalled` | The engine stops with an error even if a deadline or shutdown interrupted the reply. It releases **none** of that input's decisions and leaves no clean-stop mark. The durable log still holds the input and any valid decisions before the first invalid one. It has no separate record of the failure. | Stop the adapter, preserve the files and service output, and open an issue. Check orders and fills against IBKR before approving a [fresh run](restart.md). Do not infer delivery from that last group. Check any affected instruction or Flex input by hand. The run that failed leaves the failed input out of its delivery count and writes it no `.delivered` marker. A resume of that run does not get past the input: the same build replays it, fails the same way and refuses the resume ([restart](restart.md), `did not reproduce what the log records for it`), so the next run is a fresh one. An operator instruction is not delivered again: the fresh run finds its ID in the earlier log in the `-log` folder and then writes its `.delivered` marker, saying it is journalled in that earlier log. That marker shows the input is in a log, not that its decisions were released. A Flex ledger or cost record is delivered anew: a fresh run reads the Flex ledger and the costs file again and delivers every record in them. A Flex status is delivered as the reader's status file then stands, which is the failed input again only if the reader has not written since. Check them in the fresh run's log. A fresh run starts with its kill switch released, so check which switch is in force ([operator](operator.md#checking-the-switch)) and write a new instruction if it is not the one you want. |
| `... was given sequence N and not recorded; the run stops, so its log ends at sequence N-1`, or, when the disk failed, `engine: recording failed, so the run stops; recover the log to see where it ends` | The durable log could not be written (the disk is full, or failing), or the run reached one of its own limits (the records one run may hold, or the decisions one input may cause: ADR 0017); the text says which. It releases nothing more and stops: a decision is never answered before it is on disk (ADR 0027). The process exits with an error. | Read [the stop sentence](restart.md#the-stop-sentence) first: it overrides this row, including its "takes precedence", when a stopping refusal is held or suspected. Free space (`df -h /var/lib/trend-investing`). After a disk failure, stop the adapter and recover the log to see where it ends ([restart](restart.md#resuming-after-a-crash)); the rest of this cell is for a limit. The adapter retries an unrecorded input with the sequence it first sent. If operator or Flex inputs were recorded before it in that exchange, that sequence is already taken: the engine's refusal to the adapter, in the adapter's log, says `recorded through sequence` and names the last one (the engine's own stop message does not). The resumed engine refuses the retry as out of order, and the adapter does not renumber it. Then stop the adapter, preserve its [pending file and outbox](redelivery.md), and open an issue. The log omits the failed input and a resumed run may stop the same way. Open an issue and approve a fresh run after reconciling the account. |
| `the decisions committed for input ... cannot be turned into a reply, so no further decisions will be made` in the **adapter's** log | The engine committed an input's decisions, perhaps a release, but they break the numbering a reply needs (a decision numbered at or below the account states before it, or an account state that is not last), or the reply cannot be encoded, so it can never send them. Whether this happens on the first reply or a repeat, the engine refuses every later input with the same error before applying or recording it. The engine stays running. A different input sent under a committed ID, or a committed refusal, is refused alone and does not cause this. | Stop the adapter, then the engine, as the timeout row below says, and check every order at IBKR. Then start a fresh run you approve ([restart](restart.md)). Open an issue: the recorder should never commit such a group. |
| `the engine refused the input: timeout: ...` in the **adapter's** log (`journalctl -u ti-adapter-boost`), saying `decision abandoned` or `this decision's deadline passed while it was still running ...; no further decisions will be made` | A decision took longer than `-decision-timeout` (5 seconds). The engine can no longer vouch for its state, so it decides nothing more, though it stays running and prints nothing about it itself. The adapter stops with the input unanswered. | Read [the stop sentence](restart.md#the-stop-sentence) first: it overrides this row, including its "takes precedence", when a stopping refusal is held or suspected. Stop the adapter, then the engine, as two commands: `sudo systemctl stop ti-adapter-boost`, then `sudo systemctl stop ti-engine@boost` (for the Traditional IRA, `ti-adapter@trad-ira`, then `ti-engine@trad-ira`). If the first fails, stop there and read the adapter's log. Stopping only the engine is not enough: an order it has released waits in the adapter. Then start a fresh run you approve ([restart](restart.md)), and only then the adapter; if it stops saying the input `awaits its reply from an earlier engine run`, settle that as [paper trading](paper-trading.md), "What can go wrong", says. Open an issue: no decision should take that long. If the engine reports `with incomplete decisions`, `was given sequence N and not recorded` or `recording failed`, follow the matching row above. A recording failure still stops the run with an error during a timeout or shutdown. |
| `ID <id> conflicts with the input in <log> at sequence <n>` | A different instruction or Flex record uses an ID already recorded. The run stops before applying it. | Stop the adapter and follow [When two inputs share an ID](#when-two-inputs-share-an-id). |
| `a record delivered before ... took its ID at sequence N, so it is not applied and the run stops` | An instruction or Flex record took the adapter input's ID in this exchange. The engine keeps the records it made, skips the adapter input and stops. | Stop the adapter, preserve its [pending file and outbox](redelivery.md) and the source files, and open an issue. |
| `the journal was not written; the durable log <log> holds the decisions committed before the failure` when it stops | The journal write failed before the engine could mark the log as stopped. The engine prints this only after it stops serving, never after a crash. If recording also failed, the last group may be missing, partial or unconfirmed. | Follow [the stop sentence](restart.md#the-stop-sentence) first. **Whatever error came before, never resume this run.** Use an earlier error's row only to investigate and preserve evidence. If the adapter's log shows a missed decision deadline, use the timeout row to investigate even if the engine reported none. If in doubt, keep both programs stopped. Fix the cause (often a full disk) and recover the log to see where it ends. Once all stop conditions are resolved, the next start is a [fresh run with the owner's approval](restart.md) (ADR 0027, amended 2026-10-17 and 2026-12-15). |
| `the journal was written, but its name is not yet durable` when it stops | The engine installed the journal at `-out` but could not flush its folder to disk. Its name might not survive a power cut. The engine refuses to reuse an existing journal path. | Follow [the stop sentence](restart.md#the-stop-sentence) first. **If any earlier error was reported, stop for a person and do not approve a fresh run until it is resolved.** Keep a copy in private server storage and never commit it ([IRA journal privacy](glide-path.md)). Check the copy with [`journal-query`](journal-query.md) and keep it even if verification fails. Recover the durable log to see where it ends and investigate the folder permissions and disk. Never resume this run. Only after all stop conditions are resolved may the owner approve a [fresh run](restart.md) with a new `-out`. |
| `the journal was written, but the durable log ... may not be marked as stopped cleanly` when it stops | The run ended and its journal and log are whole; only the mark that says it was stopped, the last thing written, failed. The process exits with an error, and the log may read as a crashed run's. | Find why the disk failed. Do not resume it: the next start is a fresh run you approve ([restart](restart.md)). |
| The engine's unit failed, and you were paged: a page from the server (title ending `failed`, naming `ti-engine@boost.service`) with the failed run's last journal line as the reason | systemd shows the unit failed and never restarts it. `ti-unit-failed@` paged you within a minute through Pushover and your own ntfy server, once for this failure (a restart that fails again before the engine is seen well is the same failure, with a reminder at most once an hour); the reporter's every firing pages it too if that page did not go, and resolves it once the engine is no longer failed. Orders already at IBKR are unaffected | Read the reason on the page and `journalctl -u ti-engine@boost`. A failed unit alone does not prove a crash. Check the next row before restarting. The page's server-side detail is in [alerts and dashboard](alerts-and-dashboard.md), "The reporter itself", the row `<host>: <unit> failed`, and [server](server.md), "A failed unit" |
| The process appears to have crashed | Stays stopped. Nothing restarts it. | Read [the stop sentence](restart.md#the-stop-sentence) first. [Confirm the crash](restart.md#what-the-engine-cannot-tell) before resuming. The engine must have died without being asked to stop or stopping itself. The complete service journal for that run must show no systemd stop request (`Stopping ti-engine@...`), no `wrote <journal>: N record(s)` line and no `engine: ...` stop error. Check the adapter's log too, including the timeout row above. Only then [resume from the log](../runbooks/durable-log.md#resume-after-a-crash). If the service journal is incomplete or lost, or you cannot tell, treat it as not a crash and start a fresh run with the owner's approval once all stop conditions are resolved (ADR 0027, amended 2026-12-15). |
| The server reboots | A normal shutdown sends SIGTERM. The engine writes its journal and marks its log if it stops cleanly. It does not start at boot. | Read [the stop sentence](restart.md#the-stop-sentence) first. Run `sudo ti-unlock` before starting an engine. A normal reboot requires a fresh run with the owner's approval, even if systemd killed the engine after its stop timeout. After a power cut or hard reset, apply [the crash test](restart.md#what-the-engine-cannot-tell) in the row above. A kill in `systemctl status` or a missing journal does not prove a crash. If the service journal is incomplete or lost, the next start is a fresh run with the owner's approval. |
| The configuration file is changed while it runs | Nothing changes for the running run: it decides under the configuration it recorded first. The next resume is refused (`the durable log was recorded by run ... not this run`, or `... opens with a different configuration input ...`). Boost's data job refuses too (`the Boost configuration ... is not the one the engine's durable log ... holds`) when the instrument, `warm_up_start` or an indicator length changed. `provision.sh` never changes it: it keeps the server's file and puts the shipped one beside it as `<instance>.config.example`. | Change a configuration only as a new run: at the end of a session stop the adapter, then the engine, edit the server's file, and approve a fresh run ([restart](restart.md)). |
| You recorded a kill switch, acknowledgement or clearance and nothing changed | The instruction may still be waiting for the next adapter input, or the engine may have journalled it and refused it. A `.delivered` marker proves only delivery. | Check the engine's output for `engine: refused operator record <file>` and its notes folder for `<file>.refused`. [Check which switch is in force](operator.md#checking-the-switch). If unsure, [stop the adapter first, then the engine](#your-instructions-while-it-runs), then check and cancel working orders in IBKR's own app. |

The reporter's own alerts about a silent engine are in
[alerts-and-dashboard](alerts-and-dashboard.md).

### An input that repeats a key

From Boost rules 1.50.0 and Momentum rules 1.51.0 the engine checks, before
it reads anything else in them, every `account.broker.snapshot`,
`account.reconciliation`, `execution.fill`, `execution.order.lifecycle`,
`execution.order.retired` and `operator.rebalance.cleared` it is given. One
whose payload states a key twice in one object at any depth (in any letter
case or escaped spelling), states any key outside ASCII, or nests deeper
than 9997 levels is refused whole: `encoding/json` would read one copy of
the key while the bytes state another, so nothing in it is trusted.

- The engine counts nothing from it: no book, gate, budget, commission or
  order changes.
- When the input and its mark each fit a durable log line, the engine
  commits them together. The one `strategy.input.refused` mark's reason
  reads `the engine refused <type> <id>, so its state needs investigation:
  <type> payload: key "<key>" is stated more than once, at <path>` (a key
  that is not a plain lower-case name reads `a key`), or, for a key outside
  ASCII, `... a key outside ASCII, which encoding/json can match to another
  key, at <path>`. It never shows a value.
- The engine reads one adapter frame at a time on its one connection, so
  another frame reaches it during this recording only after the adapter's
  request has timed out. If that frame repeats a top-level envelope key (a
  key repeated only inside its payload waits for the decision like any
  input), it gets its own `invalid_frame` refusal, stops the run and stays
  the first stop cause; the timed-out request gets no late decision reply.
  If the write or flush then fails, the engine's final error in the service journal
  names the stop first, then `the decision still running then failed to
  record: engine: recording failed, ...`. Recover the log to see where it
  ends. Without a timeout the overlap cannot happen on the socket; a test
  injects it to pin the guard's reply, `engine: recording failed`, whose
  only sequence is that of the last operator or Flex input confirmed in
  the same exchange. If the input was instead committed with an error of
  its own (a refusal committed with it, or its deadline passed after it was
  recorded), that error states the sequence the input was recorded at and
  never says it was not recorded. One committed with incomplete decisions
  says `was recorded at sequence N with incomplete decisions`, as it does
  without the overlap, and the service journal names the stop first. Stop
  the adapter, investigate the incomplete group and keep the files, the
  service output and the adapter's pending input as evidence. Follow
  [the stop sentence](restart.md#the-stop-sentence) before any restart: it
  overrides the rows that point to a fresh run or a resume.
- The engine applies no later input. Both programs stop. If the durable
  log contains the ambiguous input, both resume and a fresh start refuse
  that log for a person ([restart](restart.md#the-stop-sentence)).
- An `operator.rebalance.cleared` you record through the operator inbox
  never reaches this check: the inbox refuses a file that repeats a field,
  or is not the record the operator tool writes, before anything is
  recorded. The run stops with `engine: operator record <file> cannot be
  decoded (...), so it is not settled and the run stops for a person to
  investigate`; no input or mark is committed, and the file stays pending.
  Keep it unchanged as evidence. The mark above is for an input that
  reaches the strategy and is recorded.
- A fill or order status so refused may be about any order released before
  it, even when it states one order's ID clearly, so every such order is
  named and none is retired as never sent. A dry-run names none.
- An unusually long input ID can make the error reply exceed 1 MiB.
  The connection then closes without a reply even if the engine already
  flushed the refusal. If the mark itself exceeds the 8 MiB line limit
  in both recordings, the durable log ends at the previous commit and
  no journal is installed. The readable prefix contains no evidence of
  this refusal to block a restart automatically. It cannot establish that
  restarting is safe. Keep the stop error and pending input and follow
  [the stop sentence](restart.md#the-stop-sentence).
- 9997 is the deepest payload whose log line, three objects deeper, a later
  start can read back. A deeper payload that the engine's socket admits
  cannot be written to the durable log at all, so its mark is never
  committed there either: the run stops on the recording failure
  (`engine: recording failed, so the run stops; recover the log to see
  where it ends: ...`), and the durable log reads clean to its previous
  commit, with no byte of the input. The refusal's reason, `<type> payload
  cannot be walked for repeated keys, so it is refused whole`, is in the
  stop error and the adapter's log, never in a committed mark. What the
  end-of-run journal holds depends on the depth, since a journal record
  encloses the payload in two objects, not three:
  - **9998 levels:** the durable log write fails, but the journal is
    written on the way out and holds the input and its version 1
    `strategy.input.refused` mark. Keep it unchanged.
  - **9999 levels** (the deepest the socket admits): the journal write
    fails too. No journal is installed, and the stop error adds `the
    journal was not written; the durable log <log> holds the decisions
    committed before the failure`. Recovery establishes where the log ends.

  The next start does not refuse the durable log by itself; the stop
  error, the adapter's pending input and any such journal are the
  evidence, so the stop sentence still applies.
- **10000 levels or more:** the socket admits a payload only while the
  whole request, which encloses it in one object, nests within
  `encoding/json`'s 10000 levels. A deeper payload is rejected before it
  reaches this check: the engine replies `invalid_frame`, records nothing,
  does not stop and keeps serving. Only the adapter stops, as on any error
  the engine states, with the input still pending; follow the stop
  sentence the same way. The engine is then still running, so stopping
  it is a clean stop: it writes the end-of-run journal and appends the
  clean-stop mark to the durable log ([restart](restart.md), "What the
  engine cannot tell"). That change to the log is expected and is not
  tampering; the next start refuses a marked log for resuming as it does
  after any clean stop.

What you do: follow [the stop sentence](restart.md#the-stop-sentence). Keep
both programs stopped and the pending input unchanged; do not settle it as
from an ended run or start a fresh run.

### A venue report the engine refuses

A report of what became of an order can be one the engine must refuse: a
trade on an order it never released, one that takes an order past its
shares, a cancellation of an order already ended, a retirement or a
clearance that names the wrong order. The engine's log keeps every input the
strategy receives, even one it refuses (ADR 0027), so it would otherwise
hold that trade looking just like one the engine counted.

From rules version 1.43.0 the engine writes one record beside a refused
trade (`execution.fill`), order status (`execution.order.lifecycle`),
retirement (`execution.order.retired`) or clearance
(`operator.rebalance.cleared`): `strategy.input.refused`, with the input's
ID, its type and the reason, the same words the adapter was given. Both
strategies do. The refusal still reaches the adapter, which still stops.

- **A refused trade is in no book, but IBKR may well have made it.** Your
  account then differs from the engine's book by its shares.
- **A refused report changes nothing the engine counts.** The strategy's own
  record of its orders and the risk gate's each check a report, and neither
  changes until both have accepted it. So an order stays working after a
  cancellation or a retirement the engine refused. A refused trade or order
  status does leave one thing: the order it may be about can no longer be
  retired as never sent ("A refused report from IBKR, and the order it names",
  below). That holds too when only the risk gate refused it, and the refused
  retirement gets a record of its own. A report the engine counted before it
  failed is recorded apart, at version 2 of the record, from rules version
  1.44.0: "A report counted before the engine failed", below.
- **The reporter and a fresh run's approval read this record**, and count
  nothing from a report it names. So an order stays working for them when only
  the risk gate refused its cancellation (it names a venue order ID another
  order already carries), as it does in the engine. "When two sells carry one
  IBKR order ID", below, says what you see.
- **The reason may name account numbers**, when the report was for another
  account. The log is private and keeps them; `acknowledge-late-fill` masks
  them in what it prints.
- **From rules 1.46.0 a refused broker snapshot or reconciliation stops
  the engine.** The log keeps the input and its refusal mark. Neither
  the engine nor the adapter will start on that log. Any refusal mark
  that cannot be fully validated against its own group also stops both
  starts for a person, even if the approval states a starting book.
  [Stop for a person](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation): keep both stopped and the log and the adapter's pending input unchanged; there is no built route on from that log yet.
  Other input types carry no refusal mark (ADR 0027).
- **A log written under earlier rules holds no such record whatever it
  refused.** The log's first line names its rules version; below 1.43.0,
  "no record" never means "counted".
- **These programs read the record:** `operator approve` and the fresh run's
  start check, when they read the rebalance in progress or check the
  incident's sale attempt and any never-sent settlements; the reporter and the
  dashboard, when they read what became of each order and which reports the
  engine refused; the adapter, when it reads at its start which orders have
  ended, and when it checks the buys a Momentum sale releases; and
  `relay.py acknowledge-late-fill`
  ([re-delivery](redelivery.md), "What can go wrong"). They count nothing from
  a report so marked, with one exception: in the adapter's check of those buys,
  a marked rejection or retirement still ends the sell, so a later fill of it
  refuses the buys. If a record is damaged, they can't tell whether the engine
  counted the report. A mark that states a field twice (two `reason`s, say,
  or one in capitals beside one in lower case) is damaged for every one of
  them, and for the engine's own start check, whichever copy would read; a
  processing failure's mark so damaged, every copy of it naming its own
  report, still says the engine counted that report, so no page asks for
  shares already sold to be sold again. For
  the Traditional IRA, `operator approve` refuses a log it cannot read back.
- **For Boost, `operator approve` checks the evidence for a sale.**
  When the log ended in an incident, the command checks its sales even if
  you clear the incident or state the sale attempted. It also checks any
  never-sent settlements supplied to it, even if the log ended Normal. A
  damaged mark beside or naming a retirement, fill or order status that
  may name one of those orders, or the input a settlement names, stops the command
  (`the sale attempt in ... cannot be read back`). A mark recorded beside
  another input that names one of those reports is misplaced, and stops the
  command the same way. A mark that states `input_id` or `input_type` twice,
  in any case (`Input_ID` beside `input_id`, say), names no one input: the
  command reads it as misplaced for every input any copy of `input_id`
  names, its own group's too, whichever copy comes first. One that names no
  input ID at all, or whose `input_id` copies are not all readable (`input_type`
  twice and no `input_id`, say, or one `input_id` copy that is a number beside
  one that is text), has no readable input ID and stops the command as any
  mark with no readable ID does. It is still misplaced for each copy that
  does read. A fill or status with
  an unknown order ID may name any order already released. Any mark that cannot be fully validated stops
  `operator approve` before these checks, wherever it stands and whatever it
  names: stop for a person. The `CHECK IBKR FIRST` warning and its book
  ([operator](operator.md), "A refused report on a sale") are for other
  order evidence it cannot read, such as a valid processing failure on a
  report. The engine also refuses to start if it cannot validate a mark.
- The reporter refuses either log, as for any order record it cannot read.
  The adapter stops for a person for either strategy and refuses the
  buys of a Momentum rebalance
  (`adapter-limit:sell-fills`): leave the log unchanged, check every open order
  at IBKR, and open an issue. That refusal shows the report's input ID
  quoted, with account numbers masked, escaped and cut to 64 characters.
- [`journal-query fills`](journal-query.md#refused-reports) gives the file
  line and engine outcome for each fill in a file with a refusal mark.
  Every view and error withholds recorded values from the entire file.
  Read the client order ID and execution ID privately at that line and
  match both at IBKR. Count only `accepted` rows. If a mark cannot be paired,
  unmarked fills show `not recorded` and every other query refuses the file.
  A version 2 mark also stops `fills`. An unpaired mark takes precedence
  over a processing failure.
- Every `journal-query` report refuses the whole file if a target-weight
  fill is recorded as a decision or a refusal mark is grouped with any
  input outside the six types above. The error gives the fill's
  line or the lines of the mark and its input, without quoting the records.
- Journal-query's `totals`, `positions` and `reconcile` count no refused
  fill, and `reconcile` fails on any selection holding one, even one whose
  execution was later redelivered and accepted; `orders` lists a refused status or retirement as `engine-refused-...`,
  not as an end; `operator` lists a refused clearance as `refused, not
  cleared`; `refusals` lists every refused report (`report-refused`).
- The comparison after the close, the daily summary (except for a
  retirement the engine refused: [alerts and
  dashboard](alerts-and-dashboard.md), "Reading the figures") and the state
  page at the reporter's start still show or count a refused
  report like any other. The same applies to three of the
  adapter's own checks: which earlier runs' logs it still needs, whether an
  order is still open before planned maintenance, and whether the order named
  in `acknowledge-late-fill` had ended. The alerts on a sale back to 98% don't
  read it either, but leave out a fill the engine refused, by checking the fill
  themselves ([alerts and dashboard](alerts-and-dashboard.md)).

`TestARefusedVenueReportIsRecordedWithItsReason` and
`TestOnlyAVenueReportsRefusalIsRecorded` (`internal/targetweight`) check what
is recorded, `TestAReportOnlyTheGateRefusesLeavesTheHandlerAsItWas` that a
refused report changes no book and still stops its order's retirement,
`TestALogHoldingARefusedFillResumesUnderTheSameBuild`
(`cmd/engine`) that a log holding a refused fill resumes, and
`test_a_trade_the_engine_refused_is_said_to_be_in_no_book_and_is_never_acknowledged`
(`adapter/ibkr`) what the command says. `TestRefusalsReadsEachMarkBesideItsInput`
(`internal/journal`) checks how a record is read.

#### When two sells carry one IBKR order ID

This is the Traditional IRA's case of a cancellation only the risk gate
refused. Sell 1 carries an IBKR order ID, and a cancellation of sell 2 arrives
with that same ID. The engine refuses it, records the refusal, and keeps sell
2 working. The reporter, `operator approve` and the adapter read the record and
keep sell 2 working too.

- **The refused cancellation raises the urgent "venue report not read" alert**
  ([order lifecycle](order-lifecycle.md)), with the engine's reason. Look for
  sell 2 at IBKR: it may be working, filled or cancelled.
- **A later fill of sell 2 that the engine counts raises no such alert.** The
  shares and cash are in the engine's book. Do not enter it again.
- **No page says sell 2 ended** because of that cancellation. While it is
  unfinished it pages as "sell incomplete" each session, as any sell does.
- **The running engine accepts only a clearance naming both sells**, while
  both are unfinished. It refuses any other `operator rebalance-cleared` and
  lists the orders it wants. Deal with both at IBKR, then clear with every
  order it lists. After a clearance naming both sells, their "sell incomplete"
  pages stop, and `operator approve` counts the rebalance as cleared.
- **If sell 1 had already ended**, `operator approve` states the rebalance in
  progress with sell 2 alone. While the engine runs, deal with sell 2 at IBKR,
  then clear the rebalance naming sell 2 alone.
- **`operator approve` asks for the book** whenever the log holds the refused
  cancellation, cleared or not ([restart](restart.md), "A refused cancellation
  of one of two sells").
- **The adapter keeps sell 2 working too.** It sends a later fill of sell 2 to
  the engine, also under the IBKR order ID of the refused cancellation, and that
  cancellation does not stop the buys such a fill releases. It does not report
  the refused cancellation to the engine a second time. If IBKR then reports on
  another order under that ID while sell 2 is unfinished, the adapter stops
  (`has not ended`): check both orders at IBKR.
- **The adapter stops first, at the refused cancellation itself**, and goes on
  only in a fresh run ([operator](operator.md), "A report on a cleared order",
  gives the steps). The fresh run did not release sell 2, so its engine refuses
  a fill of it and the adapter stops again. So wait until IBKR shows sell 2
  filled or cancelled before you read the book for the approval.
- **Before the adapter's first start on the fresh run, acknowledge sell 2's
  trades.** Do it for each trade of sell 2 that IBKR shows, that the ended run's
  log does not hold, and that carries the same IBKR order ID as the refused
  cancellation. With the adapter stopped:
  `sudo -u ti-trader python3 adapter/ibkr/relay.py acknowledge-late-fill PENDING_FILE --journal ENGINE_LOG EXEC_ID --after CLIENT_ORDER_ID --reason "what IBKR shows"`.
  `ENGINE_LOG` is the ended run's log, `EXEC_ID` the trade's execution ID, and
  `CLIENT_ORDER_ID` sell 2's. The book you stated already includes these trades,
  and the adapter then passes over them. Without this it sends them to the new
  engine, which refuses them, and the adapter stops. After that the command
  refuses too, given the new run's log, and the way on is another fresh run.
  - **Don't acknowledge a trade of sell 2 under another IBKR order ID.** The
    adapter holds no end of sell 2 under that ID, so it would stop on the
    acknowledgement (`the order is not recorded as ended`). Wait, as below.
  - **Waiting alone avoids the stop only once IBKR no longer replays those
    trades.** It repeats the day's trades every time the adapter starts.
  - A trade you had already acknowledged stays passed over.

All this needs a log of rules version 1.43.0 or later. A log of earlier rules
holds no record of the refusal, so the reporter, `operator approve` and the
adapter read sell 2 as cancelled, as their builds from before they read the
record do for any log.

`TestAReportOnlyTheGateRefusedEndsNoOrderAtTheLogsEnd`,
`TestARebalanceAfterAClearedCollisionIsReadBack` and
`TestADamagedRefusalMarkRefusesTheLog` check the IRA approval.
`TestRefusedRetirementLeavesSaleAttempted`,
`TestDamagedSaleMarkRefusesApprovalAndStart`,
`TestMisplacedMarkNamesSaleEvidence` (a mark names sale evidence in
another input's group, including by one of two copies of its input ID or
beside a repeated input type),
`TestRepeatedMarkIdentityIsMisplacedForEveryInput`,
`TestDamagedMarkOutsideTheSaleAttempt` and `TestDamagedMarkOnASettledOrder`
check the Boost sale attempt. All are in `internal/restart`.
`TestAFillAfterACancellationTheGateRefusedIsRead`,
`TestAClearanceOfBothSellsStopsTheIncompletePages`,
`TestASubmittedReportTheGateRefusedAcknowledgesNothing` and
`TestADamagedRefusalMarkIsNeverReadAsAReportCounted` (`internal/report`) check what
the reporter does. `test_a_fill_after_a_cancellation_the_engine_refused_is_journalled`,
`test_a_report_a_runs_log_marks_as_refused_is_seeded_as_refused_wherever_a_copy_lies`
and `AReportTheEngineRefusedEndsNoSell` (`adapter/ibkr`) check what the adapter
does.

#### A report counted before the engine failed

This is a defect of the engine, not a refusal. The engine counts a report in its
books and then fails at what should follow. Two cases are known: a report ends
the last sale of a Traditional IRA rebalance, and the engine then fails to plan
the buys; or the engine ends a retired Boost order, and then fails to count the
retirement. The engine's books then hold the report, but not what should have
come after it.

From rules version 1.44.0 the engine says so in its log. It writes
`strategy.input.refused` at **version 2**, with `"outcome": "processing_failed"`,
the report's ID, its type and the reason. A plain refusal stays version 1. Both
use one record type on purpose: a program older than version 2 finds a version
it does not know and stops, where it would pass over a type it does not know
(ADR 0027, note of 2026-12-17).

The [account state tests](#account-state-in-tests) simulate the failure
after a Momentum sell fills or is canceled and after Boost retires a sell
as never sent. They check that the original report and its version 2
mark survive together and that the log blocks resume. The tests leave
the fresh start checks below unchanged.

- **The engine stops for you.** It answers the adapter with `the engine counted
  ... and then failed, so its state needs investigation`, applies nothing more,
  and exits with an error, so its unit fails and you are paged. The adapter
  stops too.
- **`-resume` refuses that log**, with the same words, and makes no new log.
- **For the Traditional IRA, `operator approve` refuses the log** (`cannot be read
  back: ... state needs investigation`), and so does a fresh run's start check.
- **For Boost, both checks treat version 2 as a damaged mark** on the
  evidence described above. If it affects an incident sale or a settlement
  they check, both refuse with `the sale attempt in ... cannot be read back`
  and `state needs investigation`. Neither `-clear-incident` nor
  `-sale-attempted` bypasses this check. Otherwise `operator approve` warns
  `CHECK IBKR FIRST`, gives the reason and requires the book.
- **The reporter pages urgently that it cannot read the journal**
  (`<account>: the reporter cannot read the journal`), with the reason, and
  sends no other page from that log: no "sell incomplete" or "sell ended" page
  comes. The dashboard shows `<account>: the orders in the journal cannot be
  read` and, for a Momentum rebalance sale, still lists the sale alerts,
  counting the report (Boost has neither alert). Its
  "sell incomplete" alert leaves out a sale that filled and gives the shares
  left of one that filled in part; the log has no session after the stop, so
  there may be no such alert at all. If the report ended a sale with shares
  unsold, its "sell ended" alert says the engine stopped and plans no more
  buys, and so does any other sale's "sell ended" alert from that log, its
  cannot-be-told wording included: each says to start no run from the log
  until the cause is found. Its history wording never shows, since the
  dashboard lists no history alert and the reporter sends no other page from
  the log. **Check the sale at IBKR before you
  sell anything.**
- **The adapter does not start on the log**, for either strategy, refuses the buys
  of a Momentum rebalance (`adapter-limit:sell-fills`), and
  `relay.py acknowledge-late-fill` refuses to read it.
- **`journal-query` refuses the log**, and so do the dashboard's tables made by
  it. Read the log's own lines instead.
- **The check of your holdings after the close still counts a trade so marked**,
  because the engine did count it. The reporter sends no daily summary for
  that log: it pages urgently that the journal cannot be read
  ([alerts and dashboard](alerts-and-dashboard.md), "Reading the figures").

What to do: leave the log unchanged, check every open order and trade at IBKR,
and open an issue. The report is real, and the engine counted it, so do not
enter it again. Start no run from the log until the cause is found. If the
Traditional IRA must run before then, its log goes to quarantine as a log that
cannot be read does (`docs/runbooks/durable-log.md`, "An unrecoverable log"),
and the approval states the book you read at IBKR once every order is finished.

#### A report marked more than once

A run marks a report at most once. A report that carries two marks, such as a
refusal and a processing failure, or two refusals, says nothing sure about
whether the engine counted it, so every reader fails closed: none takes the
report as uncounted.

- **`-resume` refuses the log** (`marks one report more than once`) and makes no
  new log.
- **The reporter pages that the orders cannot be read**; the dashboard counts no
  fill from that report and names any automatic sale back to 98% as unresolved.
- **The Traditional IRA's sell pages read the report as counted**, never as
  shares still outstanding, and say the engine may have stopped, so no buys are
  taken as planned.
- **The adapter stops on any log it reads.** Every walk of the chain of
  runs' logs refuses a report marked more than once in any log it reads, not
  only the readers that judge an order by that report: the adapter's start
  (the book basis), the walk of the runs IBKR's lists still show (the
  reconciliation, the report journal, the order-due check and a run-ended
  settlement), the Flex reader's walk for the statement, and the check for
  fills since a close, which then names the log as its reason. The error names
  the log, the line of the second mark and `more than one
  strategy.input.refused mark`; none reads the report as refused or counted.

What to do: leave the log unchanged, start no run from it, and check the order
the report names, and every open order and trade, at IBKR: the log cannot say
whether the engine counted the report, so take IBKR's holdings and executions
as the truth. Then open an issue.

**A log of rules version 1.43.0 can't tell the two apart.** There the engine
marked such a report as refused (version 1), and went on running. The reporter,
`operator approve` and the adapter hold the sale as unfinished:

- The report raises "venue report not read", and the sale pages as "sell
  incomplete" every session. **Don't sell again because of it.**
- **The running engine refuses a clearance of that sale**, since it holds no
  such order as unfinished. So a clearance does not stop the pages.
- `operator approve` states the rebalance in progress with that sale, and asks
  for the book.
- **While a later rebalance has an order working, no approval can be written**:
  it refuses with `cannot be read back: it ends with orders of two rebalances
  not terminal`. The log is not damaged. Leave the engine and the adapter
  running until that rebalance's orders have all finished, then do the steps
  below.

The way on from such a log is a fresh run, before the next month-end decision.
Stop the adapter, then the engine. Wait until IBKR shows every order of the
rebalance filled or cancelled, approve with the book you read then, start the
fresh run, and record the clearance `operator approve` printed. The fresh run
carries the rebalance, so it takes that clearance, and its log does not hold the
sale, so the pages stop. It does not plan the missed buys: the next month-end
decides afresh.

`TestACountedLastSellWhoseBuysCannotBePlannedIsAProcessingFailure` and
`TestABoostRetirementItsCountFailsOnIsAProcessingFailure`
(`internal/targetweight`) check what is recorded,
`TestAProcessingFailureStopsTheRun` and
`TestALogHoldingAProcessingFailureIsNotResumed` (`cmd/engine`) that the engine
stops and stays stopped, `TestAProcessingFailureIsNeverReadAsARefusal`
(`internal/restart`, `internal/report`, `internal/journalquery`) and
`TestAProcessingFailureNeedsTheBook` (`cmd/operator`) what the readers do, and
`test_a_report_the_engine_counted_before_it_failed_is_damage_never_a_refusal` and
`test_a_fill_the_engine_counted_before_it_failed_stays_in_the_book`
(`adapter/ibkr`) the adapter's. `TestALastSellsReportCountedThenMarkedReadsAsUnfinished`
(`internal/report`) checks how a log of 1.43.0 reads.

### A refused report from IBKR, and the order it names

The engine refuses a fill for more shares than its order has left, and a fill
or status report at a schema version it does not know. Such a report changes
no holding, count or target. But it still says that the order it names may
have reached IBKR. So from then on the engine refuses the **retirement** of
that order as never sent: a retirement would let the order, or the one sale
back to 98%, be planned a second time while the first may have been filled
(ADR 0026, the amendment of 2026-10-22; rules version 1.42.0). That a refused
report counts as naming an order is stated in the ADR's clarification of
2026-12-16 (point 2).

- It holds for every fill or status report the engine refuses and keeps in its
  log, for Boost and for the Traditional IRA, and whatever account the report
  states.
- From a refused report the engine takes only the order's ID. If there is none,
  if it cannot be read, or if it matches no order this run released (it may be
  cut short, or have a stray space), the report may be about any order, so no
  order released before it can be retired in that run. An order released later
  can. The cost: a report about an order that is not this run's, such as one an
  earlier run released, also stops every retirement until a fresh run you
  approve.
- A report naming another order this run released stops nothing for this one.
- The log keeps the refused report, and a resumed engine reads it again, so it
  gives the same answer as one that never stopped. The reporter's pages and
  `operator approve` read the log by the same rule: the order is not shown as
  retired, and a sale back to 98% stays attempted.

*Limits.* A report the engine turns away before its rules read it is not kept
in the log and names no order: one whose contents do not match its checksum,
for example, or one out of sequence. A list of open orders (a broker snapshot) that the engine refuses
names no order. A new approval is stricter: after the incident's sale is
released, a listing the engine accepted but that does not identify each row
it lists makes `operator approve` and the fresh run's check refuse the log
([restart](restart.md#a-listing-that-could-name-the-sale)). A running
engine and a crash resume read it as before. And your own clearance of a Boost order as never sent
(`operator rebalance-cleared`) is not stopped by a refused report; the cleared
order stays counted, so it is not planned again in that run.

*A settlement after the run has ended* (`relay.py settle-ended-run`) is checked
by the same rule. If the ended log holds a refused report that may be about the
sale, `operator approve -never-sent` refuses the settlement and writes nothing.
Check IBKR, then approve without `-never-sent`: the sale stays attempted, and
any sale still needed is yours to make by hand.

A settlement also names the run that released the order, as the adapter names
runs: the ended log's own run approval, or, for a log with none, its first
input's ID and recorded time. `operator approve -never-sent` and the fresh
run's start check refuse a settlement that names any other run, even when the
log's file name, the input and the order match: it is not that run's release,
and a sale that was sent must never be tried again.
One limit: a fresh run's approval is named by the log it follows, so two
fresh runs approved after the same log (a run whose approval was refused,
quarantined and approved again) share one name. Run `settle-ended-run` for
the run you approve, never reuse a settlement file written for another.

*Logs written before rules version 1.42.0.* The engine that wrote them accepted
such a retirement. `operator approve` and the reporter still read every log by
the one rule above, so for a log holding a refused report and then a retirement
it stops:

- **Boost's sale back to 98%** stays attempted, so the fresh run makes no other
  in that incident. That holds even if the old engine went on to plan the sale
  again and that one was retired too, since the first may have reached IBKR.
  The approval then also counts the first as retired, once, so its order ID is
  never used again. `operator approve` names the refused report under `CHECK
  IBKR FIRST` ([operator](operator.md), "A refused report on a sale"): do that
  check, and any sale still needed is yours to make by hand.
- **An order of the Traditional IRA's rebalance** still counts as working. If
  the old engine then planned another rebalance, the approval is refused,
  saying the log ends with orders of two rebalances; the cause is the
  retirement this build does not accept.
- **The reporter** is installed before the engine. Until the engine is too, it
  treats as still open a sale that the running engine has counted as ended, so
  it does not page that the sale ended.

An engine never resumes a log of another rules version, so a resume is not
affected.

## Account state in tests

The installed engine does not yet write [account state decisions](../account-state-v1.md).
In startup tests, the writer waits for the usual handler to finish before
recording whether the owner's approval took effect. The same checks apply
on replay.

The Boost opening builder takes the latch from the verified, accepted
approval. A successful first bar in a dry run has no approval and no
book. For that bar or a refused approval the latch starts off, even if
the refused approval says it is on. A different latch in the handler
stops construction before commit (ADR 0030 §2). The builder also checks
the handler's order history and the risk gate's restrictions.

If Boost accepts an approval with a readable starting book and no
incident in force, the daily and cumulative comparisons each get a
separate copy of the owner's whole shares and total cash,
including an explicit zero. Both comparisons use the approval time as
their cutoff, including fractional seconds. The gate still has no
snapshot. On a fresh run the prior log name and hash stay
on the approval input. Neither comparison needs to follow that link
when the owner supplies the book. Tests replay these starts byte for byte.

The handler keeps, in memory only, the identity of the approval it
accepted: the input ID, the schema version, the SHA-256 of the exact
payload bytes it decoded (never the envelope's own hash field), and the
envelope's source, strategy version, configuration hash, input number
and both times. The times are compared as instants in UTC, as the
log's canonical bytes render them. A refused
approval sets nothing. The opening builder states the books only when
the accepted input it is given has that same identity. The builder first
runs its other checks: the source, decoding, run, account and latch. If
those pass and the identity differs, it stops before commit with "the
accepted approval is not the one this Boost handler accepted", alongside
any missing-book or incident reason. Tests check a changed cash amount,
holding, cutoff, owner name, book added or removed, reordered keys,
schema version, input ID, source, strategy version, input number, event
time and recorded time, and a second approval given to the builder
directly. The same times given in another time zone still match. A
restart that recovers only the configuration restores no identity: the
builder refuses an accepted opening until the fresh handler has applied
the approval again, and then builds it as on a first start. A handler
marked approved with no identity refuses it too. Resuming a committed
opening from its log through a fresh handler, writer and recorder
rewrites the log byte for byte and rebuilds the identity from the
recorded approval bytes, including an approval whose keys arrived in
another order.

The writer gives the handler its own copy of the input's bytes, as the
recorder gives the writer, so a handler or wrapper that edits its
argument in place cannot change what the builder states. For each input
the writer also hands the handler a fresh, private note, in memory only,
in which the handler names itself when it moves from unapproved to
approved with no error during that call. The note ends when the writer's
call returns, so a saved result or context cannot authorize an opening
later. Nothing outside the engine's own package can write the note,
and it adds nothing to the log. The opening builder states the books
only if the note names exactly one handler, the one it is bound to.
Otherwise it stops before commit with "this Boost handler did not accept
this approval in this Apply". Tests check a wrapper that sends the
approval to another handler, drops or reuses an earlier call's context,
lets two handlers accept in either order, or returns acceptance without
calling the handler, a handler approved earlier that accepts another
input in the call, and a builder bound to a handler that accepted the
same input outside the writer. A Momentum handler, like a Boost one,
returns the same records and errors with or without the note. A replay
makes a fresh note for each call, so a committed opening still resumes
byte for byte.

One case is a known limit (ADR 0030 §1): a wrapper that embeds the bound
handler can send the honest approval to another handler under a context
of its own and the recorded approval to the bound handler under the
writer's. The note then names the bound handler alone and the opening
commits the recorded approval's book. The note cannot check how a
wrapper delegates; that is settled before the first reader.

A refused approval leaves both comparisons empty.

Only the configuration remains for replay if the builder stops before
committing input 2. This happens on a refused first dry bar, a recovered decision
or an accepted approval that needs a book from an earlier run. The
builder also stops in these cases.

- The first dry bar or a refused approval repeats a key or uses a
  non-ASCII key, even inside a price view or the starting book. Recovery
  would refuse the whole log.
- The dry bar or accepted approval has a different configuration hash
  or strategy version from this run. The build must match too.
- The accepted approval names a source other than the engine.
- An approval this builder's handler did not accept in this Apply: the
  writer's note for the call names no handler, another handler, or more
  than one.
- The risk gate already took a margin reading, even if the alarm stayed clear.
- The starting book's `currency` differs from `USD`, even in case.
- Starting cash is [IBKR's unset marker of either sign or a nonzero
  subnormal amount](ibkr-adapter.md#the-book-basis).
- The decoder would have to rewrite an instrument ID in the starting
  book. The builder also refuses a literal replacement character
  (`U+FFFD`) because it cannot tell whether the decoder put it there.
- The handler already tracks a watched, undecided or rejected order.
  The opening state has no orders to support those references.
- An incident is still in force. Even with a new book, the builder
  cannot establish what triggered the incident sale.

The Boost opening builder handles only a dry bar or an approval at input 2.
A fill for an unknown order and a session calendar both reach the builder
once after Boost refuses them. The recorder stops immediately and reports
both the original refusal and the construction error. The live journal
keeps the input and, for the fill, its version 1 refusal mark. A calendar
has no mark. Neither input commits or gets a reply with decisions.

Even a valid account snapshot, recorded engine state, kill switch setting,
broker snapshot or margin reading cannot start this writer. If an urgent
broker snapshot triggers a sale, the live journal keeps the alarm, plan
and release. The recorder delivers none of them. A failure after counting
a retirement takes a different path. In a test with an injected counting
defect, the writer skips construction and the recorder commits the version 2
failure mark. The writer blocks the next input before Boost sees it.

After a usable opening, the Boost test writer ends each supported input
group with one state. It names the preceding state in that run, repeats
the full Boost strategy state and replaces only entries that changed
(ADR 0030 §§1–3). A later state has no `start`. A quiet session close,
a later bar and a mark leave every replacement list empty unless an
order's delivery changes.

Bars and closes must come from `marketdata` and marks from the configured
adapter. A wrong source stops construction even if Boost refused the input.
In that case the recorder reports both errors. It commits no group for
that input and leaves earlier orders' delivery unchanged. With the right source,
a second bar before the close keeps its original error and gets a state
with no refusal mark or report. The next input links to that state.
The same holds for a duplicate close refused before the session advances.
Recorded bars and marks that Boost accepts must match the handler's
values, including the mark's schema version.
The writer works out each mark's outcome again from the mark itself and
the last mark it has stated, using the same check Boost uses. If Boost
accepts a mark that check refuses, refuses one it accepts, or refuses one
with a different error type or text, construction stops before commit.
Before committing an accepted or refused mark, the writer checks the
original `price` and `broker_last` numbers, in that order, including
variants of the keys that differ only in case. The same limits as for
snapshot figures in the book section apply. The adapter reads the
original numbers even on a refusal, so rounding `100.00000000000000001`
to `100` or reading `1e-400` as zero stops construction.
Boost prints both times in a stale mark refusal in UTC so the same
input gives the same reason on a different host.
After every input the handler's mark and its schema version must equal
the stated mark, so a refused mark cannot move it.

For every successful close, even during warm-up, the handler must have
counted the recorded period. Decision IDs use whole seconds. To avoid
giving two targets the same ID, the writer checks the original
`period_end` text before distinguishing quiet and deciding closes.
A nonzero fraction stops construction, even after a comma or beyond
the ninth decimal place where decoding loses it. All-zero fractions
are allowed. A key spelled only as `Period_End` fails the exact-key
check. Repeated keys, including case variants, fail the earlier key
check. A missing period gets the handler's ordinary refusal before
the session advances.

A quiet close must have no other decisions.
A quiet close with a SPY bar pending for its period must name SPY. A gap
with neither SPY nor that bar stays quiet.
If Boost advances the session and then fails to build the target, the
recorder stops before committing the close, even if Boost returned no
decisions. Replay ends at the previous commit, with any bar consumed
by the failed close still pending.

**Orders at the close.** In the Boost test writer, an ordinary paper
release follows exactly one decided target and one limit order plan.
The writer checks the target's adjusted close, latch and weight, the
plan's raw close and price band, and the release's reference price and
mark figures. The target may claim only the order history the writer
can account for. A release requires a USD account snapshot as of that
close. The writer checks holdings and net liquidation against the handler.
At release and on later inputs it checks the snapshot ID, cutoff, currency,
positions, quantity scale and cash against the gate's book. Missing or
conflicting evidence or an extra decision stops construction.
On every input, after the book checks, the gate's account observation
(the snapshot its sell reservations count against) must match the stated
snapshot's cutoff and holdings, and there must be none before a snapshot is
stated. A refused snapshot can commit only if no stated sell reserves
shares and the book checks below pass. If the refusal moved the gate's
observation, construction stops before commit.

The new `orders` entry names the close and release. It starts open,
unfilled, watched and awaiting a verdict. An exit sell also replaces
`working_sells` with the reserved shares, contributing client order ID
and snapshot ID. The writer checks the contributor against the handler's
release history and checks both its remaining quantity and the total
reservation against the gate. The gate must still hold the sell as open,
unlisted and without a venue order ID. An empty later list leaves the
reservation in force.

A later accepted account snapshot restates `working_sells` when the Boost
holding is unchanged and each sell remains unnamed, unlisted and without
a venue end. The instrument's entry gives the sum of the release quantities,
the sorted client order IDs, no listing IDs and the new snapshot ID.
A sell the owner cleared still contributes its full quantity.

The first guard to detect unsupported evidence stops construction before
commit. These messages identify where it stopped.

- A holding change that raises an incident stops at the standing check
  with "cannot state a Boost incident". With normal standing, a broker
  snapshot that supplies a listing stops there with "cannot state Boost
  switch or reading evidence on a later input". If a listed sell reaches
  the gate cross-check, it reports "pending Boost sell disagrees with
  stated release" followed by the client order ID.
- A fill that reaches the later-input type check stops with "unsupported
  later Boost input execution.fill".
- An applied sell status that starts a rejection count stops at the
  rejection-history check with "cannot state rejected Boost orders".
  Otherwise the order report check stops an applied sell status, including
  a venue end, with "cannot state how an applied venue status changes a
  Boost sell reservation (ADR 0030 §2)".
- A refused account snapshot after a stated sell stops in the order
  writer with "cannot change a stated Boost sell reservation (ADR 0030 §2)".
  For example, if the later snapshot repeats the previous `as_of`, the
  handler first refuses it with "does not follow the last".
- The reservation check itself reports "the Boost sell reservation
  history is outside the stated rule and stops for a person (ADR 0030 §2)".
  It needs both snapshot bases, the same Boost holding and sells matching
  the instrument and new quantity scale. An accepted snapshot from another
  source or one the writer cannot read leaves it without a new basis.
  The check rejects a venue ID,
  acknowledgement, possible naming or an end without owner clearance.
  A refused status can leave possible naming that triggers this check on
  the next accepted snapshot.
- A deciding close after clearance stops first with "cannot state a Boost
  decision after an owner clearance". The release reader rejects a second
  release behind an open order with "cannot state a second release with
  a Boost order open". If a new release reaches the release writer while
  an earlier sell still reserves shares, it gives the same "outside the
  stated rule" error as the reservation check. It cannot replace the
  earlier reservation with the new sell alone.

The engine tests use a first paper run holding more SPY than its target.
The deciding close releases one sell. The next accepted snapshot restates
its reservation with no decision. Re-sending the close returns the committed
reply without applying it again, before or after a newer input and after a
resume. A different body under the same input ID is refused. Crash copies
taken just after the release and just after the restatement both reproduce
the uninterrupted log through the next mark. Changing only the reservation's
snapshot ID stops replay at that input.

In an approved dry run, a buy has `send=false`. A synthetic cancellation
in the same group ends it at the close and supplies the end evidence.
All shares remain unfilled. There is no venue acknowledgement, watch,
undecided order or incoming report.

Both orders start with delivery `committed`. The next input with a state
replaces the order once with delivery `released` and that input's ID,
even for the ended dry buy. A bar, an ordinary refusal, a switch setting
or a Flex transfer can make this change. Repeating a request adds no
input. If construction fails, resume starts from the last durable group
and the next stated input still makes the change. Neither delivery
stage proves that IBKR saw the order (ADR 0030 §2).

An operator instruction setting the switch to off, a Flex transfer and
an adapter mark get three separate commits, in that order. Even if the
switch was already off, its new input ID replaces the prior evidence in
`standing`. The engagement ID stays null. The accepted approval ID stays
on the account, or stays null for an unapproved dry run. The transfer
itself remains in the log for reconciliation. It changes no comparison
book or pending cash entry in the state. A comparison spanning the
deposit still counts it when the deposit predates approval, including
after replay.

For example, a mark sent at sequence 3 after those two records were queued
gets a reply at sequence 5. After a crash, resending the original request
at 3 returns the same reply. The next fresh request starts at 6. Replay
rebuilds the state links and standing from the flushed log. Redelivery
applies none of the three inputs again. Interleaved Boost accounts and a
synthetic Momentum control each produce the same log as when run alone.
With those records queued on disk, the approved paper Momentum test
also shifts the mark from 3 to 5. The dry Momentum test shifts it from
5 to 7. In both, the switch replaces `standing` with its input ID.
A second switch set to off, queued after the mark, replaces it again.
Both replacements keep the paper approval ID, including when the second
switch arrives after resume. After a crash, the delivery marker keeps the
switch from being delivered again, and each fresh or resumed run applies
and states each input once.
An engaging switch queued the same way stops the recorder before commit,
and the record stays in the inbox.

**Paper order reports.** The first status the handler applies to a buy
sets the venue ID and the acknowledgement's input ID and time. A
`submitted` order still awaits a verdict. A first `cancel-pending`
counts as acceptance and leaves the order working. A first `canceled`
both acknowledges and ends the order. An `invalid` after acceptance
can end it too. A rejection that starts a rejection count still stops
construction (ADR 0026 point 2, ADR 0030 §2).

The first terminal report sets the venue end. Both times come from
`occurred_at` in UTC, through nanoseconds. Even an earlier-dated report
or a different venue ID cannot replace the first evidence. Each applied
report names the affected order. Only a change to the order produces a
replacement. When the report also advances delivery, one replacement
records both changes.

**Refusals.** A refused paper status keeps its original input and one
version 1 refusal mark. The writer checks the mark's ID, source, times,
configuration hash, full strategy version and exact reason. For each
refused status or clearance, the writer also checks the input ID, type,
schema version and payload hash against its own handler's call without
decoding the refused business fields. It uses only
`event.VenueReportNames` to identify possible orders. A recognized client
order ID names that order. An unreadable or unknown ID names all earlier
releases, even when there are none. No later release inherits that report.
The writer sorts both the possible client order IDs and each order's
possible naming input IDs. No refusal acknowledges or ends an order.

For example, a cancellation for 47 shares against a 48-share buy leaves
all 48 unfilled. The possible naming survives a subsequent valid cancel.
An attempted retirement as never sent fails because the venue may have
seen the order. A refused retirement or owner clearance keeps its checked
mark and names no orders.

**Owner clearance.** If the handler accepts the owner's exact settlement
of a never-sent order, the end is `cleared` at the clearance's `as_of` in
UTC. The end and `owner_clearance_id` name the clearance input. The order
leaves the undecided list, stays watched and retains its remaining quantity.
The handler can accept a clearance after a refused status. It refuses one
after learning a venue ID, even from a submission. A later status that
contradicts a clearance adds possible naming and leaves the end intact.
A cleared sell still reserves its shares. The writer independently
requires an undecided order released with `send=true` outside dry-run,
with no prior clearance, end, synthetic end ID, acknowledgement, venue
ID or acceptance (ADR 0026 point 2, ADR 0030 §2).

The writer checks the order history against the handler and gate after
each input. An applied status must come from the configured adapter and
a clearance from the operator with event time equal to `as_of`. Neither
may carry extra decisions. For each applied status or clearance, even
after an order ends, the writer checks the input ID, type, schema version
and payload hash recorded by its own handler during that call.
Missing or conflicting evidence, rewritten text or a time the state
cannot represent stops construction.

Before a later deciding close can record a release or a target withheld
for a stale snapshot, the writer checks the orders it has already stated
(ADR 0030 §2). An owner clearance stops construction first, since it also
ends the order. A venue acknowledgement, acceptance, possible naming,
venue ID or end also stops construction, even when the target omits that
history. Only a synthetic end with both its ID and the verified dry
cancellation is exempt. With no such history, a stale close behind a
paper buy or sell reservation still stops for that order.

**The book section.** After a stated paper sell, a later accepted snapshot
that passes the order checks restates `working_sells` alongside the books.
This includes a sell ended by owner clearance. A refused snapshot still
stops at the order check before either book can change.

After an accepted starting book, a later Boost
account snapshot at version 4 that Boost accepts commits a state whose
`book` replaces two entries, `daily` and `gate`, both stated from that
snapshot's own input: its ID as source and snapshot, its input number,
its `as_of` as the cutoff, its currency, and its whole-share holdings
with their quantity scale. The `gate` entry states the snapshot's total
cash exactly as the input wrote it, so 8530.004 stays 8530.004, and
leaves settled cash null. Before stating it, the builder reads back the
risk gate's book and checks it against the input: the anchor ID, cutoff,
currency, holdings, quantity scale and the cents the figure rounds to.
Any difference stops the recorder before commit, and so does IBKR's
unset marker, which leaves the gate's cash unreadable. The builder also
stops before commit, recording nothing, for an accepted snapshot whose
evidence it could not state exactly: a source other than this run's
adapter (recorded inputs skip the socket's check, so the builder repeats
it), text the decoder would rewrite (invalid UTF-8 or a lone surrogate
escape), a missing or null `positions` member (an explicit empty list
is a valid cash-only book), an `as_of` or `total_cash` member missing
under its exact name (the decoder would read `As_Of` or `Total_Cash` too),
an `as_of` with a nonzero fraction of a second, written with `.` or `,`
(the decoder truncates a fraction finer than a nanosecond, so
`00.0000000001Z` would read as the whole second), or a `total_cash` that
is subnormal or does not read back as the figure written (an underflow
such as `1e-400` or a decimal a 64-bit float rounds). Explicit zero and
fractional cents stay valid. The `daily` entry has the same source with
its reconciliation input ID null and its cash unread, because the
snapshot's paired reconciliation is not yet stated.
The cumulative entry is not restated. A newer accepted snapshot replaces
both entries and never carries an older reading over. Other later inputs
that commit a state leave `book` empty.

Boost can refuse a snapshot for another account, an unread version,
a payload that fails the snapshot schema, a cutoff no later than the
last, or a change between cash and no cash. With no stated sell and a raw
payload that passes the checks below, the refusal commits a state with
an empty `book` in a dry run, right after the owner's starting book, or
after an accepted snapshot whose paired reconciliation has yet to arrive.
The builder checks the raw JSON without decoding it as a versioned
snapshot and remembers the refusal as the latest snapshot. Restart
looks up that snapshot's paired ID, checks the input type and tests
whether the reconciliation's cash is readable, regardless of whether
Boost accepted the snapshot (see
[restart.md](restart.md#resuming-after-a-crash)). The gate's book and the
last accepted snapshot stay in force, and a later accepted snapshot is
stated as above. An input of another type under the latest snapshot's
paired `account.reconciliation` ID stops the recorder before commit.
This memory lives only in the run. Replay and resume rebuild it from the
committed inputs, and a resumed run commits the next snapshot byte for
byte as the uninterrupted one does.

In tests, an applied reconciliation with Normal standing now reaches
the book writer. It checks the run's adapter and refuses a reconciliation
input that names an account other than the one in the approval. It reads
the original `total_cash`, `currency` and `unreadable` members alongside
the decoded input. It refuses rewritten text, other capitalizations of
those keys, a malformed list, a readable amount outside USD and either
sign of IBKR's unset marker. Both snapshot and reconciliation totals must
read back exactly, including a numeric value listed as unreadable.

The writer checks both inputs' `total_cash` and the snapshot's
`net_liquidation` and `settled_cash` (required in version 4, absent from
version 3), even in a refused snapshot. Each stated, non-null figure
must be a number that reads back exactly as a zero or normal 64-bit
float. Signed zero keeps its sign. Strings, booleans and subnormal
numbers stop the writer even when the adapter's `exact_loads` can read
them (ADR 0030 §2, fail closed). With several unreadable snapshot
figures, the error names the first of `net_liquidation`, `settled_cash`
and `total_cash`.

Each cash figure and every other number in a refused snapshot must fit
in 64 bytes before conversion. Even for zero, the written
exponent minus the number of fractional digits must fall between
`-1999999999999999997` and `999999999999999999`, inclusive. These are the
limits of 64-bit CPython's `_decimal`, used by the adapter's
`exact_loads`. The versioned decoder requires integer quantities and
scales without exponents. An explicit null `quantity_scale` in either
input, a refused snapshot included, stops the writer.

When a refusal commits, the log keeps the snapshot as written. Before
any section writer runs, `boostLaterInput` calls
`event.RefuseAmbiguousPayload` to reject repeated keys regardless of
their values. After the cash and
null scale checks, the book writer requires one valid JSON value with at
most 512 levels of nesting. Each object or array counts as one level.
This leaves room for the enclosing log objects and the float callback
when CPython reads the log on restart.

The numeric helper checks every number in document order, including
numbers in arrays. Called on its own, it inspects every occurrence of a
repeated key. Within the bounds above, other numbers need only read back
exactly through `exact_loads` (ADR 0019). It reads integers exactly and compares
each decimal or exponent form with the shortest decimal for its 64-bit
float. For example, `5e-324` passes in a refused position's `quantity`
but stops the writer in `settled_cash`. A quantity of `1e-400` reads as
zero and stops the writer before commit. The error names the snapshot,
the first failing number's location and the reason. The path shows at
most the last 16 segments. It replaces a key with `<a key>` unless the
name consists of 1 to 64 lowercase ASCII letters or underscores.

The writer distinguishes a stated zero from unavailable cash. A missing
or null total requires `USD` unless the input lists `total-cash` as
unreadable. That listing requires an empty currency and a missing, null
or zero total. An unavailable reading against a gate holding cash halts
the account, so the incident stops the writer earlier. In direct tests
an unavailable pair keeps both IDs, `total_cash_read` false and cash null.

The pair matches by replacing only the final `:account.snapshot` with
`:account.reconciliation`. The reading can arrive first or last and its
cutoff can differ. At completion a nonempty stated currency must match
the snapshot's, even if decoding erased it. Both books keep the snapshot's
currency. A late reading for a superseded snapshot replaces neither book.

The group must contain exactly one valid result for that account, input
and reconciliation ID. The writer refuses the reconciliation's own
result if it repeats a key, even with different capitalization. Its
decision ID and any supplied cause must match the input. The recorder
supplies an absent cause after construction.
A settlement, a holdings check for another input or an extra decision
stops construction. The result must name the gate's anchor and agree
on whether it compared cash. Only a cash comparison names the gate's
currency. An unexplained or unverifiable result contradicts Normal standing.

A match or explanation with cash stops before the cumulative update.
A pending cash read stops before the pending update. Neither update is
built yet. In direct tests a match without a cash comparison can complete
only the `daily` pair. An explanation without cash may need a fill window
the writer cannot state yet, so it stops.

The writer cannot state the latest refused snapshot's daily basis
(ADR 0030 §2). It stops if a refused snapshot follows a completed daily
pair or if an older pair completes while the refused snapshot is still
the latest. This holds even when the older pair's cash is unavailable
or the refused snapshot's reconciliation has arrived with readable cash.

No applied reconciliation commits an account state in this test setup.
After a build error the recorder fails, keeps the stamped prefix in
memory and delivers nothing. The durable log ends at the previous commit.
Resuming from that log and applying the same reading reproduces the
pairing evidence and the refusal. A reconciliation the handler refuses
still stops the run and commits its input and refusal mark without an
account state, as described below.

Without an accepted starting book, or for a version 3 snapshot, the
builder stops before commit with "cannot state the Boost cumulative basis
for snapshot …: its reconciliation boundary is not built". A dry run with
an accepted starting book can commit a version 4 snapshot. A snapshot whose
holdings check degrades or halts the account stops earlier, as any
incident does, after the result and engine state are stamped; replay
ends at the previous snapshot. One gap remains: the gate keeps only
cents, so a wrongly composed writer that handed the strategy a different
figure rounding to the same cent would still publish the writer's figure.
Tests pin that behaviour. The planned check that the writer's handler is
the one its builder is bound to closes it (ADR 0030 §1).

The Boost builder still stops before commit for an order status outside
paper mode (dry-run or live), a fill, an applied retirement,
a second release while an order is open, a safety sale, a dry sell or a
live release. A deciding close without a release also stops construction,
including a target requiring no order or a refused plan. The one
exception is a target withheld because the account snapshot is missing or
not as of the close: with no paper order stated and no missing-bar
session pending, the builder states it and moves only the latch. The
target must name the run, the close, the exact withheld text the handler
gives for that snapshot, the stated prior latch and target in force, and
no gap sessions. A stale close behind a paper buy or sell reservation, or
after a missing-bar session that no bar has since cleared, still stops
construction, and so does any deciding close whose prior latch or target
in force disagrees with the states before it. After every input the
handler's latch, target in force and pending gap must match that stated
history. Other examples include a recovered decision, a session calendar,
a cost, a Flex status update and a corporate action. An engaged switch,
a snapshot it cannot state, a margin reading or an incident still in
force also stops the builder. It refuses later inputs with the
wrong configuration hash or full strategy version, and unmarked inputs
with repeated or non-ASCII keys at any depth. Only the previously committed
groups replay. A stopping refusal or a processing failure bypasses the
builder and follows the separate rules below.

The Momentum opening builder reads the handler and gate after input 2.
A dry run can start with a session calendar. The state names the configured
account type, if any, and cash rule. Under `cash-account` it records the
seven-day settlement window and an empty fill list. Unsettled proceeds and
their snapshot time stay null until a reading exists. Every run starts
with an empty release set.

When Momentum accepts an approval, the handler keeps its input ID, schema
version and the SHA-256 hash it computes from the payload bytes in memory.
A refused approval, including a second approval after one was accepted,
leaves that record unchanged. If the acceptance cannot be stamped, the
handler stays approved and keeps the record, but the start is unusable and
the account-state writer refuses every later input. A test forces this by
giving the writer an approval with an empty input ID directly; the engine
itself rejects such an input before the handler sees it. Replay
rebuilds the record from the recorded input (ADR 0030 §§1–2, 4). With the
plain recorder, tests interleave two Momentum runs and match each log to
its separate run, and to its resumed log, byte for byte.

The test-only Momentum opening builder checks the input ID, schema
version and payload hash against the handler's record. It hashes the
exact payload bytes again, including who approved it. Copying the original
hash fails even if only the whitespace changed. Two runs can accept
identical bytes, so the writer must also show that this handler alone
accepted the approval in this call. A paper handler must also be armed
to require approval. If any check fails, the builder returns no state.
The live journal keeps the approval and acceptance, but only the
configuration reaches the log.
The recorder delivers nothing and the writer blocks later inputs.

On a match, the acceptance precedes `account-state:2`. The owner's book
starts both the cumulative and daily comparisons. Each names the approval
input and its sequence, uses the owner's approval time as the cutoff and
records the USD cash and positions in their original units, including
whole shares under D7-F. The gate book stays empty until the gate takes
a snapshot. A dry calendar or refused start leaves all three books empty
(ADR 0030 §§1–2). Tests with the Momentum builder compare two interleaved
accepted runs with their separate logs byte for byte. Separate crash tests
replay an accepted opening and resume a run cut short after configuration.
Both reproduce the same opening bytes. After a mismatch stop, resuming the
configuration-only log with a builder that is again given a different book
stops at the same check.

The builder decodes and checks the approval before comparing identities
so that each earlier refusal keeps its specific reason. It builds no
state from unverified bytes. As for Boost, the dry calendar or
accepted approval must match the run's configuration hash and full
strategy version, including the build, and an accepted approval must come
from the engine. Its acceptance must name the approval's ID, input number
and account and the same carried rebalance. It must carry this run's
configuration hash, strategy version and the target-weight source, the ID
`run-approval-accepted:` followed by the approval's ID, and the approval's
event and recording times. The approval itself must name this account,
state Momentum's facts and carry the same rebalance as its acceptance. Its
book must be in `USD`, and its cash cannot be IBKR's unset marker of
either sign or a nonzero subnormal. Like Boost, Momentum stops before
commit if the decoder would have to rewrite a starting instrument ID
or the ID already contains the replacement character (`U+FFFD`).
Any opening input, accepted or refused, stops before commit if it repeats a
key or uses a non-ASCII key at any depth, because recovery would refuse that
log. So does any opening whose risk gate already holds a kill-switch
setting, a margin or broker reading, a raised alarm or an incident, or
whose handler already adopted an account snapshot, since the opening
cannot name the records behind them (ADR 0030 §§2, 4).

If Momentum refuses the approval, or refuses a calendar while waiting for
approval, the writer records an unusable start with no inherited facts.
A later approval cannot repair it. If Momentum accepts a carried rebalance
or restores an incident, or needs a comparison book from an earlier log,
the recorder stops before committing the approval or its acceptance. An
incident's ID and order scope belong to the earlier run, and a reference
across runs must name the earlier group (ADR 0030 §§2, 4). The previous log's name and
final hash alone cannot identify the group that supplied each fact.
Only the configuration remains.

The Momentum test writer links later states after a successful dry
calendar opening or an accepted paper approval. A dry run must stay dry
with no approval evidence. A paper run must stay on paper with the
handler armed and approved. The builder compares the handler's acceptance
record with the opening approval's ID, schema version and payload hash
on every input, including after resume. A paper handler that already
holds a calendar, bars or session history stops the build before commit.
Both runs link each price mark to the last state built. Only the dry
calendar opening supports bars and quiet session closes.
A quiet close is a non-decision session with no pending or missed
decision and no emissions. The close must name exactly the instruments
whose bars the writer recorded for the open session. Every bar must
have the same period end as the close. Even a decision session that
emits nothing during warm-up stops the builder.

The builder stops before commit if the handler reports success for a
second bar for the same instrument in the open session or for a mark
whose `as_of` is equal to or earlier than the last mark the writer
accepted for that instrument. If the handler refuses the stale mark,
the writer requires an error of the type the handler uses to store the
reason. The recorder then reads the same text the builder checked.
A second bar for the same instrument and session keeps its original
error only if its adjusted base matches both the recorded bar and the
handler's current base.
For either refusal, the builder stops if the handler's retained observation
does not match one the builder recorded for that instrument or if it
cannot verify the error text. Neither refusal replaces the price. The
group contains just the input and its state, with no refusal mark.
The next state links to it. Asking again for that input after resume
returns the same refusal without another group (ADR 0030 §§1–4).

With no order history, a refused order status or dry-run retirement
keeps its version 1 refusal mark immediately before its state. For a
paper status, the writer must prove that the bound handler refused
this input in this call. It checks the ID, type, schema version and
hash of the bytes the handler received. A retirement leaves no such
evidence, so a refused paper retirement stops the builder before
commit. Tests check that the log stays unchanged for an unknown order,
a foreign account and a quantity scale that differs from the account's.

For a verified refusal, the state's report is `refused`. It names the
mark and gives no credit for an order, execution or original input.
A refused order status
names every earlier release (there are none) and a retirement names
none. After checking the history and gate, the builder requires a handler
error and exactly one decision. It reads the error's own text and checks
the mark's ID, type, version, `target-weight` source, times, configuration
hash, full strategy version and reason. A typed nil can supply a reason
if its `Error` method handles a nil receiver and returns nonempty text.
The builder treats empty text or a panic from `Error` as an unreadable
reason. Any mismatch or unreadable reason stops the build
before commit. The recorder separately inspects the error tree
(ADR 0030 §§2–3, "Apply error inspection").

In the other later states, `start` and `report` are null, every
replacement list is empty except the standing after an applied switch
set to off (below), and Momentum has no rebalance, outcome or buy budget.
The builder checks the run identity and payload keys again. It requires
an empty order history, including ended orders, and no rebalance,
snapshot, universe, close history, retraction, unavailable mark or sell
fill. The builder keeps, in order, each kill switch and Flex cash
movement it has stated. On every later input it builds a fresh Normal
gate, replays those inputs through the same gate calls the handler
makes, and requires the handler's whole gate to match it exactly. So a
book, a pending sell on another instrument, or any gate change the
builder did not state stops the build. Every switch must be the
operator tool's own record as the engine delivers it from the inbox:
source `operator`, the ID the tool gives its type, account and time, and
event and recorded times both the payload's `as_of`, exactly the payload
bytes the tool writes for it (the inbox refuses any other), and no
causation or correlation ID. Any other switch
stops the build, whatever the handler did with it. A switch set to off
replaces standing with the fresh gate's standing, the switch's input ID
and the opening's `accepted_approval_id` (null for a dry calendar).
Later states replace standing again only when the switch ID changes.
A stale switch (one stating an earlier time than the
last applied) or a switch for another account keeps the handler's
unmarked error. The builder requires that error to be the one the
replayed gate gives for the same input, and to store its text, so the
text it checks is the text the recorder keeps; the state has no standing
replacement. A switch that engages stops the build, even when the handler
refused it as stale or foreign: a later state cannot state an engaged
switch (ADR 0030 §2). A Flex
cash movement must apply without error; its state has empty
replacements, and the transfer remains evidence for reconciliation
(ADR 0019). It must carry the identity the engine's Flex ledger gives
it: source `ibkr-flex`, a transaction ID that is not empty, not padded
with white space (the Flex reader's rule: what Python's `str.strip`
removes) and holds no restatement suffix, the ID `ibkr-flex:` and that
transaction ID, event and recorded times both its `as_of`, no causation
or correlation ID, and a payload whose text decodes as written (valid
UTF-8, no lone surrogate escape read as U+FFFD), so the transaction ID is
the one recorded. The engine's Flex ledger decoder does not itself refuse
a padded transaction ID; only this builder does. One Flex
transaction then has one ID: the gate knows a transfer by its ID alone,
so a transaction under a second ID would be counted twice. The build
also stops when the movement's amount or equity before is not a JSON
number, not finite, or not written as the exact decimal the engine
reads. A test reconciles the handler's gate
afterwards, with the book and the broker reading both at Momentum's own
quantity scale, and the transfer explains the cash change, fresh or
resumed. Switches and transfers, like market data, leave the handler's
decisions, refusals and state as they are without the writer. A resumed
run rebuilds the builder's list from the log. Any other input reaching the builder stops before commit. For example,
a second calendar at input 3 leaves the log at `account-state:2`.

The startup tests below use a synthetic writer for inherited sales,
carried rebalances and accepted Momentum openings. The clean stop after
an accepted Momentum approval also uses that writer.

- **Configuration alone** is still a start cut short. The log contains
  no account state or clean stop marker. A requested stop also writes
  a journal with just the configuration.
- **Accepted approval** at input 2 gives the first state the approval
  input's ID in both `start` and `standing`. In the Momentum tests,
  the acceptance decision precedes the state. For a carried rebalance,
  the tests check both the previous log's final hash and the commit that
  contains the rebalance decision. Later inputs can make them different.
- **Clean stop after approval** leaves the journal in place before the
  engine reports the run. Only after the report finishes does the engine
  write and flush the stop marker. It names the log's last commit, the
  account state at record 3 for Boost or record 4 for the synthetic
  Momentum opening. It adds no record to the log or journal. The tests
  check when the journal becomes visible and verify its contents. They
  cannot show what survives a power loss.
- **Refused approval** has two possible outcomes. An invalid approval
  file stops startup before the engine creates a log. If the file passes
  those checks but the strategy refuses the input, the test engine flushes
  the original approval and a state marked `required-approval-not-accepted`.
  The writer sets the approval IDs in `start` and `standing` to null.
  The state leaves out the refused book, latch, incident, sale
  attempt and rebalance. There is no acceptance decision or refusal mark.
  The engine returns the original error before
  opening the socket or writing a shutdown journal. The log has no clean
  stop marker. Neither the input nor the presence of a state proves approval.
  The writer also classifies the start as `required-approval-not-accepted`
  if the strategy refuses an approval on a run that did not require one,
  or refuses a bar while waiting for a required approval. The writer
  refuses every later input before the strategy applies it, even if
  building or stamping the first state failed. Tests send a later
  approval, bar or broker snapshot through the writer after the durable
  recorder commits a refused approval. In each case the recorder stops,
  releases no decisions and leaves the log unchanged.
  A builder or stamp error never counts as a processing failure. If it
  contains one, the writer preserves the text of the failure and its
  wrappers, but drops their types and identities. `errors.Is` and
  `errors.As` can still find causes off those paths.
- **Input 2 is the first input after configuration.** If processing it
  fails or a refusal stops the run, there is no first account state.
  The same is true if the writer cannot build or record that state,
  even on a dry run or after the strategy accepts approval. In all
  these cases the writer refuses every later input before the strategy
  sees it, even a valid approval.

The resume tests use synthetic logs flushed through input 3 with no stop
marker. An unchanged copy and a copy rewritten without changes both
replay byte for byte. Changing only `standing[0].orders_unknown` from
false to true in the first state produces a different log. With its
payload hash, record chain and commits rebuilt, that copy recovers cleanly
and matches a fresh run whose test builder wrote the changed value.

With the original builder, replay reports a divergence at input 2.
The state is second in the first bar's group for dry Boost and third
in the approval group for paper Momentum, after the acceptance decision.
The new log holds only the configuration. The engine never opens the
socket, sends a decision, installs a journal or adds a stop marker.
Input 3 reaches neither the handler nor the builder. The direct test
also checks that the replay cursor still points to input 3. All source
logs keep their original bytes.

This comparison happens group by group after the new log is created.
The earlier state check required by [ADR 0030 §4](../adr/0030-engine-written-state.md)
is still pending. For a real restart, follow [the restart procedure](restart.md).

The first-reply tests use synthetic inputs for dry Boost and paper
Momentum. They compare the complete reply with the writer on and off,
including the payload hash and final newline. The log and journal keep
the extra account state. The adapter still gets an empty list on a quiet
input, the plans and releases in their original order on a trade, and
the reconciliation result followed by the change to Halted when the
engine halts the account. A release in these tests sends nothing to IBKR.

An ordinary refusal still returns only the error. If an operator
instruction and a Flex transfer arrive first, the reply gives the actual
input number. For example, a close sent as input 5 becomes input 7.
The refused clearance uses decision 1, so the close starts at decision 2
in the reply and decision 7 in the test log. The reply contains neither
earlier input. Asking again immediately about a refused second bar
returns the same error without another record. With no account snapshot,
the next close still reports a withheld target as decision 1 in the
reply and decision 4 in the log. Only the test client continues after
a refusal. The installed engine and adapter are unchanged.

While the test engine still remembers the number sent and has no stop
pending, a request can repeat at that number or the number recorded.
The close sent at 5 and recorded at 7 returns the same orders and client
IDs at either number, even after a newer input. At 6 it gets only an ID
conflict. For a refused order status sent at 3 and recorded at 5,
asking at 3 returns the refusal with `sequence` set to 5 and explains
the change. Asking at 5 omits both the explanation and the `sequence`
field. Conflicts also omit that field. A zero would fail the check.

For each type of request tested, changing the causation ID or moving
either timestamp by one nanosecond gets only a conflict. For a session
close, reordering the JSON payload fields also gets a conflict, while
writing the same instants with a different UTC offset preserves the reply.
The adapter cannot claim the ID of a recorded operator instruction or
Flex transfer either. Neither a repeat nor a conflict uses the next
input number, writes another group or delivers pending work. Only a
fresh request at that number delivers the waiting clearance and transfer.

In paper tests for both Boost and Momentum, the engine accepts one
share, refuses a fill for an unknown order and accepts the remainder.
The tests repeat and alter all three requests for buys and the final
fill for sales, both immediately and after a later input. The recorded
states still credit the first share and the remainder exactly once each.
In a separate buy test for each strategy, the same one-share execution
arrives under a new input ID. The engine records a new group. The test
builder marks the report `repeated`, names the first input and the
released order, and adds no fill. Both strategies accept the exact
remainder. The test then compares the strategy's books, including
Momentum's buy budget, with a separate run that received each execution
once. Boost refuses one more share because it would exceed the order
quantity. Momentum refuses it because the order is already complete.
In both cases the test builder records only that order as one the
venue may have received.
All these requests are synthetic.
On conflicting content in a running account,
[stop both programs and investigate](restart.md#the-stop-sentence).

After a crash, the log has the recorded number but no separate note
of the number sent. The engine uses the operator and Flex inputs
immediately before the request to determine the possible range.
Without the account state writer, [the operator resume test](../../cmd/engine/operator_test.go)
(`TestAResumedLogEndingInOperatorInputsAnswersTheNextInput`) sends a
request at 4 that the engine records at 5. Before the next restart,
the test checks that 4 and 5 work and that 2, 3 and 6 are refused.
After that restart it checks that 4 and 5 still work and that 1 and 6
are refused. It does not try 2 or 3 again.
[The Boost resume test](../../cmd/engine/redelivery_test.go)
(`TestAResumedEngineServesACommittedButUnsentOrderAgain`) checks that
the same order comes back without another release.

With the writer enabled, [`TestAccountStateResumeRedeliversCommittedRelease`](../../cmd/engine/state_redelivery_test.go)
resumes a Boost log with no clean stop marker. Repeating the request
reproduces the original adapter reply byte for byte. The durable log
keeps its full decision numbering, including account states. After replay,
only the next new observation reaches the handler and adds a group to the log.

Also with the writer enabled, [`TestStateRedeliveryAfterResume`](../../cmd/engine/state_redelivery_test.go)
resumes two logs through `resumeRun`. In the first, the close was sent
and recorded at 6. Asking again at 6 returns the original reply byte
for byte. In the second, an operator clearance and a Flex transfer
shifted the close from 5 to 7. After resume, asking at 5, 6 or 7
returns the original reply byte for byte. Asking at 4 or 8 gets only
a conflict. The close's first decision is number 2 in both replies,
stored as 6 in the first log and 7 in the second. Account state stays
out of the reply. Changing the content under the same ID gets only a
conflict. Neither a repeat nor a conflict applies the input again,
builds another state, writes to the log or uses the next input number.

[The crash replay tests](../../cmd/engine/state_crash_replay_test.go)
run with the account state writer off and on. They copy the log just
after the engine flushes a group, before the reply returns. With the
same build, configuration and start, a fresh engine recreates the copy
byte for byte, including any account states. A client that sends no
request gets no reply. Asking again at the original number returns the
original bytes, including the Halted decision or the refusal text.

The recovered close recorded at 7 now answers at 5, 6 and 7. The
refusal recorded at 5 gives the same explanation and `sequence` at
3 and 4, and omits both at 5. Changed content or a number outside
the recovered range gets only an ID conflict. Neither a repeat nor
a conflict applies the input again or delivers the next clearance and
transfer. A fresh request delivers both. It can repeat only at the number
sent or the number recorded. When the clearance and transfer are already
waiting as the engine resumes, nothing is delivered at resume or to a
silent client either. In the paper fill tests, each accepted
execution still counts once and the refused fill earns no credit.
The final Momentum sale releases buys once. Repeating its reply says
nothing about whether a broker received those orders.

With the test writer enabled, `-resume` refuses the latest cleanly stopped
run even with the original approval, a different build, a later start or
a changed configuration. An older log with identical records and no marker
does not make the stopped run an abandoned attempt. Naming either that
older log or an older stopped run gives a different refusal that identifies
the latest run. Both messages direct the owner to approve a fresh run
from the latest log ([restart](restart.md#resuming-after-a-crash)).
The tests check that neither refusal starts replay, opens a socket,
creates a log or journal, or changes the original files. The installed
engine and its restart checks are unchanged.

The recording failure tests use a dry Boost run. Once the engine is
listening, a missing or invalid conclusion stops the run even
when the handler would ordinarily continue. The adapter gets one error
reply naming the input, the recording problem and the last committed
input sequence. It gets no decisions or sequence credit. The engine
closes the connection without applying a second request already waiting
on it. It writes the shutdown journal and exits in error. The journal
keeps the input and every decision before the first invalid envelope.
It keeps a decision rejected for its content if its envelope and all
earlier envelopes passed their checks. The durable log ends at the
preceding commit with no clean stop marker.

The serving tests (ADR 0030 §§1, 3) use the same test writer
after startup. They check the log and the shutdown journal against
the original inputs and decisions. The account facts are synthetic.
The tests do not establish how much cash or stock the strategy credited.

The tests also interrupt the log write or fail the flush for a complete
group (ADR 0027 §§4–5). A short write can leave a partial group. A write
that reports an error after accepting every byte, or a failed flush,
can leave a readable commit. In all three cases the engine stops without
a clean stop marker. It returns no decisions from that group, even when
the bytes include a paper order release. The shutdown journal keeps the
whole group. If the handler had already stopped on a report or refused
an observation, the error also keeps that original cause.

The adapter's error reply reports a sequence only for earlier operator
or Flex inputs confirmed in the same exchange. For example, if a switch
and a transfer took positions 3 and 4, the adapter's request sent at 3
was applied at 5. If its flush fails, the reply reports 4. A failed
instruction gets no delivery note. The engine accepts no retry on that
run. Preserve the evidence and follow [the stop sentence](restart.md#the-stop-sentence)
when a stopping refusal is known or suspected.

The recorder rejects any `strategy.input.refused` decision
after a successful `Apply` or on an input that never records refusals,
such as a bar. This includes a bar that returns a plain error.
Neither the opening configuration nor a bar that returns a
`ProcessingFailedError` may contain an account state or a refusal mark.
The recorder stops before commit and names the input and the unexpected
decision's position, counting from zero. On the opening configuration
this leaves only the log header.

From the second input on, a success or an ordinary error requires exactly
one account state decision. An engine state decision alone does not
count. The account state must come last, after any order release or
engine state change. Before writing the group, the recorder rejects a
second account state even if both states are valid and their contents
differ. Through the requested input, the read-only helper requires
every group after configuration to end with exactly one account state.
A missing state in an earlier group blocks the read even if the
requested group is complete
([ADR 0030 §§1, 3–4](../adr/0030-engine-written-state.md#1-one-more-decision-in-the-same-group)).

Before writing a group that needs a final state, the recorder reads each
account state using the version on that decision. This includes a successful
broker snapshot, an ordinary refusal and a second configuration that the
engine rejects. Only version 1 is supported. Even a valid version 1
payload stops the group if its envelope says version 2. The tests check
this before a version 1 refusal mark and at each state in a group that
also contains order releases and an engine state decision. An empty
orders list is valid, but `null` stops the group even if a later state
is valid. The recorder also checks the original JSON bytes for missing
or repeated keys, at every depth. For example, when a dry run's `start`
object has no accepted approval (`"approval_disposition": "dry"`), it
must still include `"accepted_approval_id": null` exactly once.

The recorder also stops if any state's input ID, type, sequence number,
event time or recording time differs from the recorded input. Both times
must match to the nanosecond. Different UTC offsets are fine when they
represent the same instants. Each state envelope ID must be `account-state:`
followed by the recorded input sequence in decimal, without leading zeros
([ADR 0030 §2](../adr/0030-engine-written-state.md#2-what-version-1-states)).
For input 3, only `account-state:3` matches. An earlier state with
`account-state:03` or `ACCOUNT-STATE:3` stops the whole group even if
the final state has the correct ID and replay matches the source.

The input ID check starts with the first state. If the state for input 2
names a different input, the recorder reports `input ID mismatch`.
Only the opening configuration remains committed.

For both applied and refused order status reports, the recorder stops
the group if the state gives another input's ID or calls the status
report a retirement. On a refusal, the original run's journal keeps the
version 1 mark and the recording error includes the original reason.

For an applied fill, the state and its execution entry can agree with
each other and still be wrong. If both give sequence number 4 for input
3, the recorder reports `input sequence mismatch`. If both name another
input, it reports `input ID mismatch`. When input 3 repeats a fill from
input 2, the report points back to input 2 and adds no execution. The
state must still name input 3.

At the first state, the recorder looks for the configuration the engine
committed as input 1. If it is missing or its source is anything other
than `engine`, the recorder stops with `missing opening configuration`.
It also stops if it cannot decode the configuration or validate it at
the recorded version. The error includes the reason.

The recorder reports `ambiguous opening configuration` if any object
repeats a key (ignoring case), even inside a section such as `limits`,
or if any key contains a non-ASCII character. The keys `account_id` and
`strategy_id` must have those exact spellings. Their values must be
nonempty strings with no surrounding whitespace or replacement character
(`U+FFFD`), even if the decoder inserted it to repair invalid text.

The recorder derives the hash from the recorded configuration without
applying new defaults. If the hash differs from the durable log header,
the error is `opening-to-header mismatch`.
If the hash matches the header but differs from the opening input's
stamp, the error is `opening-stamp mismatch`.

The opening stamp must also carry the header's full strategy version,
including the build (`opening-version mismatch`). The recorder splits
that version into strategy, rules version and build. A malformed version
gives `opening-version decomposition error`. A version naming a different
strategy from the configuration gives `opening-strategy mismatch`.

The first state must match the opening configuration's `account_id` and
`strategy_id`. A second configuration or a refused clearance for another
account cannot change which account the state describes. Even on exact
replay, a foreign first state stops the group with `account mismatch` or
`strategy mismatch`. Every later state must keep that identity, including
one in the same group. If the recorder cannot read the first committed
state, it stops and identifies the current input, the original input,
the record number, the decision ID and sequence, and the position within
the original group. It never takes a replacement as a new reference.

The first state must have a `start` and a null `previous_state_id`.
Naming the configuration or `account-state:1` as its predecessor gives
`missing first start`. The start must name the actual ID of the
configuration input. Rebuilding the ID as `configuration:<hash>` gives
`configuration input ID mismatch` if the engine used a different ID.

Every later state must point to the last committed state. Starting
again gives `second start`. If input 3 was an ordinary refusal, its
state still counts. Input 4 must point to `account-state:3`, even if
input 4 is also refused. Pointing to `account-state:2` gives
`predecessor mismatch`.

In both paper fixtures, the engine accepts a one-share fill and then
refuses a fill for an unknown order. Asking again for that refusal
returns the same error without recording another input. The engine
accepts the rest of the original order and links its state to the refused
fill's state.

Every state must name `target-weight` as the source in its envelope.
The recorder compares its configuration hash and full strategy version,
including the build, with the header that opened the durable log.
If the input and the state both name a different build, the recorder
still stops the group. This applies even when the state is the only
decision or a later state matches the header on exact replay.

For an unreadable state or a mismatch, the error names the input,
the decision's position (counting from zero) and the reason. The
recorder keeps any original error from `Apply`. Nothing from
the group reaches the durable log or the caller. When all the envelopes
are valid, the original run's journal keeps the whole group, including
the faulty state and any earlier order release or refusal mark. If a key
appears twice, the journal keeps both copies and the journal reader
refuses the file.

When the engine refuses a fill, order status, retirement or rebalance
clearance and can continue, it must put that input's version 1 refusal
mark immediately before the final state. It must be the only mark in
the group. The recorder counts every `strategy.input.refused` decision.
Even if the final mark and state agree, an earlier mark stops recording.
This includes a mark separated by an engine state change, one for another
input and one with an unsupported version. The mark must name the refused
input's ID and type. Its reason must match the error text returned by
`Apply` exactly.

For those four reports, broker snapshots and reconciliations, two
outcomes require exactly one mark as the **last decision** and no account
state anywhere in the group. If the handler returns a
`ProcessingFailedError`, its input ID and type must match the current input.

- If a refusal stops the run, the input's version 1 mark records the
  full refusal error. This includes a refused broker snapshot or
  reconciliation even when the handler returns a plain error.
- If the engine counted the input and then failed, the input's version 2
  mark records `processing_failed` and the underlying cause.

When recording succeeds within the decision deadline, the engine flushes
the mark before answering with the original error, applies nothing further
and exits without a clean stop marker. In one simulated failure, an order
release and an engine state change precede the mark. Both stay in the
recordings. Neither goes to the adapter. The earlier account state is
history only.

**If the connection ends during the flush**, shutdown still waits.
In dry-run Momentum tests a broker snapshot repeats a nested key.
Within the decision deadline, the engine sends the refusal only after
the flush succeeds. If the deadline passes first, the test client gets
a timeout. It then sends a frame with a repeated top-level key on the
same connection. The engine replies with a frame error and closes the
connection. Neither transport error confirms recording.

The tests check that the engine is waiting for the decision before it
writes the shutdown journal. Whether the flush succeeds or fails, the
journal keeps the snapshot and refusal mark. The engine sends no late
reply and exits in error without a clean stop marker. The final error
names the frame refusal first and preserves the late failure. If the
flush failed, even a visible commit leaves durability unknown. Keep
the stop error with the recordings and follow the
[stop sentence](restart.md#the-stop-sentence) even if the first error
mentions a fresh run.

The observation tests cover the wrong account, a listing of a retired
order and a Momentum order this run never released, even if the owner
carried it forward in the approval. A marked observation blocks both
resume and a fresh start, even with a stated book. Follow the
[stop instructions](restart.md#the-stop-sentence).

Strategy tests also send an ambiguous payload after a good start, for
Boost and Momentum, to a fill, order status, retirement, clearance,
broker snapshot and reconciliation. The payload repeats a key, at the
top or nested, or states a key outside ASCII. Fills also repeat
`account_id` in other case or with an escape, and state the key outside
ASCII as an escape on a paper buy. A reconciliation repeats a key inside
its first position. Each case runs directly and through a durable
recorder with the writer off and on. The engine refuses the input before
counting it: no credit, no target state and exactly one version 1 mark
with the exact reason. A fill or order status marks every earlier release
as possibly named, and nothing else in the strategy changes. The log
and journal keep the payload byte for byte, the earlier account states
stay as they were, and both readers refuse the input line.

Engine tests send the same cases through the engine's own composition and
durable log, with the writer off and on. They compare every line of the
log and the journal and recompute both hash chains. A resume and a fresh
run with an approval naming that log's final hash both refuse it for a
person, leave it in place, and create nothing. Over the socket, a refused
fill (with `account_id` repeated in other case and with an escape) and a
nested repeat in a Momentum broker snapshot each get one error reply.
In these cases the mark is flushed within the decision deadline and the
reply fits the frame. The connection then ends, the next input gets no
answer, and the run stops by itself with no clean stop marker. Before the
guard closes, it answers the earlier session close that released an order,
the same fill sent again, and the next snapshot with the stop alone. None of
them is applied or written. None of these clearances reaches the strategy: one sent
over the socket under the adapter's name with `account_id` repeated, the same
clearance sent there clean, and operator inbox clearances that repeat
`decision_id` plainly or with an escape (`decision\u005fid`), add
`Decision_id` or `deciſion_id` beside it, or repeat `client_order_id`
inside an object in `client_order_ids`. Go's `encoding/json` matches
the long s (`ſ`) in `deciſion_id` to the s in `decision_id`. The socket
identity check refuses both clearances under the adapter's name. In the
inbox the operator record's decoder refuses each file before delivery,
naming the repeated or unknown field. It detects the nested repeat before
checking that each order ID is a string. In each case the engine records
no clearance and leaves the next instruction pending without a note.
The log reads cleanly to its previous commit.

### Apply error inspection

For every input type, the live recorder stops if the handler refuses
the input and either the refusal text or the input ID contains `(PANIC=`.
The replay engine adds the ID to the refusal. Resume cannot distinguish
that text, even inside an instrument or account name, from a panic
while formatting the error. The recorder reports the inspected text
and releases no decisions. An accepted input has no refusal to format,
so this check allows the marker in its ID or payload.

If the engine counted a fill, order status, retirement or clearance
and then failed, the recorder keeps the report, any decisions and the
final version 2 processing failure mark together. It does so only when
it can verify the whole group, including the exact cause of the failure.
It writes no account state. The run stops and `-resume` refuses the log
because the engine failed after counting the report. For every other
refusal carrying this marker, the recorder writes nothing for that
input to the journal, log or committed index.

This stop's error names a refused input, so
[the stop sentence](restart.md#the-stop-sentence) applies first, even
with nothing of that input in the log. Where it allows a recovery,
recover only by a fresh run you approve, with a broker reconciliation of
positions and open orders, never by a resume.

If a log already holds a valid version 1 refusal mark with `(PANIC=`
in the input ID or the recorded reason, `-resume` refuses the log before
creating a new one. Invalid marks, refused broker observations, processing
failures and multiple marks still take precedence. The startup checks
that run earlier also answer first: a log that is not the latest run in
its folder gets that refusal, and a log whose engine stopped cleanly gets
the clean-stop advice instead. Otherwise the error names the first such
refused input in recording order, with its type and ID in quotes so any
line break or control character in them shows escaped. Follow
[the stop sentence](restart.md#the-stop-sentence).

With account-state checks enabled, every processing failure must name
the current input's ID and type, even on the opening configuration or
a bar. If a wrapped or joined error contains several failures, they
must agree on whether the engine refused or counted the input. When a
mark is required, the first processing failure supplies its reason.
The recorder keeps the original error and all its causes when it can
inspect them safely, except that the reserved diagnostic stop above
reports a copy of the processing failure made from the inspected text.
An order release or an engine state change may precede the mark. A
second mark stops recording even if the two marks agree. An earlier
input's mark never counts for this input, even when both inputs are
retirements. Every recorder checks processing failures supplied by a
custom `As` method as well as those in the error tree, even without
account-state checks. A nil `*ProcessingFailedError`, a nil journal error
wrapper or a `LogReadError` with no cause stops recording. The recorder
also stops if a branch contains a cycle, exceeds 64 errors along one
path, or panics during unwrapping, formatting or matching. The recorder
allows up to 1024 errors in the whole tree. Each occurrence counts,
including every slot in a list of causes, even an empty slot. The
recorder inspects a repeated error each time until one of its methods
panics. It skips that error on later visits, including in the outer
handler's error on resume. It reports a diagnostic in place of a
typed nil, a cycle or a branch past a limit, and keeps other causes it
can inspect safely. A depth limit applies to the path. If a shorter path
reaches the same error, the recorder still inspects it. Replay reports
each depth limit once per input.

An error can pass once and panic the next time. After a panic or a
failed unwrap, the recorder discards the entire handler error, including
its other causes. If this happens during Apply or either inspection on
resume, replay discards the errors from both the inner and outer
handlers and stops for a person. It reports the first difference from
the log and keeps the recorder's own diagnostics, including a failed
flush, the position of a bad stamp or an earlier inspection limit.
After a panic, a write or flush failure keeps its recorded message
but drops any custom error supplied by the writer. If reinspection
runs out of room for the original diagnostics, replay keeps the
recorder's complete report in place of the partial error tree.

Replay reports a recorder failure once even if the outer handler
wraps it several times. It also reports independent problems. For
example, a nil processing failure still appears alongside a matcher
that panicked. To recognize shared errors, replay uses Go equality
only. An error that equality cannot compare, such as a slice, has no
known identity. Replay stops on it before calling any of its methods,
in the recorder's Apply, the outer handler's error and the writer's
cause alike. A live durable recorder also refuses a tree with an unknown
identity before it can commit an otherwise valid group.

If a handler or its error calls `Apply` again on the same recorder, the
nested input never reaches the handler. The recorder stops for a person
and writes neither group. If an error method also panics during
inspection, including in the outer handler's error, resume reports
both problems. It skips an error that panicked if the outer handler
returns it again. If the second call comes from the log
writer, the first append is already under way. The flush rules below apply.

On resume the recorder holds a group that matches the source until the
outer handler's error has passed inspection, and only then writes it to
the new log. The recorder formats the handler's refusal once, while
inspecting it in Apply, records that text, and never formats the
handler's error after the write. A recorder with account-state checks
compares a refusal's mark with that same text. It compares a processing
failure's mark with the text the failure and its cause gave when first
inspected, and the failure's text must be the one its cause's text gives.
No method of the handler's error runs during that check, so an error whose
text changes or that panics on a later call neither validates other text
nor panics through Apply: the mark fails its check instead. Apply
returns none of the group's decisions on resume. If `Error()` panics
while the recorder reads a mark's reason, the diagnostic names the method.

If the outer handler returns the same custom refusal with no `Unwrap`
method, resume checks its matchers but cannot verify its message without
calling `Error()` again. That call could panic or hang. Resume stops
before writing and reports the captured message. Errors from `errors.New`
store their text and can be checked again.

Resume stops for a person, with nothing of the group written, flushed or
committed, when the outer error cannot be inspected or reports a
durability failure or divergence the recorder did not, including
through a custom `As` method that matches a journal error but supplies
none, or when the inner handler reported a durability failure or
divergence. It also stops when the outer error does not carry exactly the
processing failures the inner error did, in the same order and with the
same fields (input, type, refused or counted, and cause) and the same
text for each failure and its cause as when they were inspected, so it
neither hides, replaces, reorders, repeats, changes nor adds one, even
through a cause whose message changes in place. It stops, too, when
either inspection could not read one text for a failure that has a
cause, as when the error carries the same failure twice and its cause
reads differently each time: two texts that were never read consistently
prove nothing, so they never match. It stops when the outer handler refuses an input the inner
Apply accepted. It stops when the outer error's text is not the refusal
as inspected, either alone or after a wrapper's `: ` prefix, or when it
holds fmt's `(PANIC=` diagnostic, as happens when a wrapper such as the
replay engine's formats a refusal whose method panics there. It also
stops when inspecting the outer error applies an input, when the handler
applies the input a second time or from inside its own Apply, or when
either the inner or the outer refusal's text is empty, which would read as
a success. An error whose method passes once and panics on a later call
stops resume the same way. A failed write or flush after that keeps only
the log's own message.

An Apply made while a group is being written or flushed stops the live
recorder or resume and releases nothing. If that flush succeeds, the
original group is durable and indexed as committed. If the flush fails,
the group is not indexed and its durability is unknown: the bytes
appended before the flush may survive, so recovering that log may still
find the complete group (ADR 0027 §4). During resume, even a successful
flush leaves the new log as an abandoned attempt. A restart uses the
original log (ADR 0027, amendment of 2026-10-17 on abandoned resume attempts).

None of these failures releases decisions. If inspection reads an empty
message from the live handler's error, the recorder adds no entries to
the journal, the durable log or the committed index. This holds even if
the error wraps a `LogReadError` with no cause, its own `As` method
returns an invalid match, or a decision fails to stamp. An empty
message in the index would answer a repeated input as a success. The
same holds when inspection never reads the error's own message because
a method of one of its causes panicked, failed to unwrap or returned an
invalid match: that message may be empty too. It also holds when a
decision fails to stamp and inspection stopped before that message for
any other reason, such as a nil journal error or nil processing failure
among the causes, a cycle, or a chain past the depth or node limit. The
recorder reports the missing reason without calling the handler's
`Error()` again when someone reads the failure or retries the input, and
so does resume, even when the group also diverges, a decision fails to
stamp or the handler decides too many.

If a decision fails to stamp during live recording without account-state
checks, the plain durable recorder normally commits the input and the
valid decisions before the bad stamp as evidence only (ADR 0027).
An empty or unreadable refusal, the reserved diagnostic in a refusal
or its input ID, or a second `Apply` during the handler or its error
inspection prevents that append. A partial commit does not permit a resume.

With account-state checks enabled, the recorder checks every stamped
envelope in order, including any output from the opening configuration.
The same check applies when a bar returns a `ProcessingFailedError`
without a refusal mark and when the handler returns a plain refusal.
At the first invalid envelope the recorder reports the input, the
decision's position (counting from zero) and the reason, such as a
missing source or a payload hash that does not match. When the recorder
can safely inspect the application error and its refusal passes the
checks above, it keeps the original error, including its wrappers,
the processing failure and its cause, and any errors joined with it.

Nothing from that group reaches the durable log or the caller, even if
a valid mark or state came first. Except when the refusal checks above
prevent any entry, the original run's journal keeps the input and only
the decisions before the fault. For example, if a refusal mark fails
the check, the journal keeps any earlier release and leaves out both
the mark and the state that follows it. An invalid envelope on
the first decision of the opening configuration leaves just the input
in the journal and just the header in the log.

Suppose the engine emits a valid mark for a stopping refusal or a
counted input that failed. If a later decision fails to stamp, the
recorder reports the final mark as missing alongside the stamp error.
For a plain stopping refusal with no typed processing failure, it also
reports the missing final state. The journal keeps the valid mark, but
only a fully stamped group can establish that it came last.

If the engine applies an input successfully but cannot build the account
state, the recorder stops and keeps the original error. This also applies
to broker snapshots and reconciliations. A plain error alone cannot show
that the engine refused the input, even when the words match a stopping
refusal. When a plain error on any of these six input types comes with
neither the final state nor the input's version 1 mark, the recorder
reports both omissions. If a later decision fails to stamp, an account
state at the end of the surviving prefix does not count as final.
The recorder still checks the ordinary refusal mark immediately before
that state.
The recorder never adds a mark or turns the error into a processing failure.

For a refused fill, order status report, retirement or clearance, the
state's report must say `refused`. Claiming that the input was applied
or repeated gives `report claims applied on refusal` or
`report claims repeated on refusal`. The report must name the refusal
mark immediately before the final state. Naming an earlier input's mark
gives `report refusal decision ID mismatch`, even if the reasons match.
After a successful `Apply`, a report that says `refused` gives
`report claims refusal on success`. The handler decides whether a
successful report was applied or repeated. The recorder accepts either.

The durable recorder names the input and the unmet requirement if a
required final state is missing or repeated, a state or refusal mark appears
where none is allowed, the error names another input, or a required mark is
missing, repeated, misplaced or invalid. For an ordinary refusal with no
trailing state, it checks only the surviving mark's envelope type, version
and ID. If any of those are wrong, it reports both the invalid mark and
the missing state.

For example, the tests put a dry order release before a counted fill's
version 2 mark or a refused broker snapshot's version 1 mark. If the
engine cannot build the mark or the mark lacks a source, the error
preserves both the original failure and the recording problem. The
journal keeps the input and the release. The durable log gets neither.
With an intact mark and a successful write and flush, the engine commits
the whole group before answering with the original error and stopping.
In both cases the adapter receives no release.

Keep the error with the journal. Only the durable log proves a commit.
A readable log with no new mark does not give permission to restart.
If a stopping refusal is known or suspected, keep both programs stopped
and preserve the log, pending input, outbox and journals unchanged.
Follow the [restart instructions](restart.md).

On both a fresh start and a resume, the strategy composition declares one
of two durable recorders. Boost and Momentum use the plain recorder.
Only tests select the account state recorder. Before creating the log,
the engine refuses an unset or unknown choice, a missing handler (including
a typed nil), or a mismatch between the recorder and the handler's
`WritesAccountState` declaration. It binds either recorder to the run's
own log so every decision is flushed before delivery (ADR 0027 §4).
If construction fails, resume reports the cause even when the log is missing.

`NewAccountStateRecorder` enables the account state
and refusal mark checks. The outer handler must declare `WritesAccountState`.
`NewDurableRecorder` refuses that handler before the first input, even if
it inherited the declaration by embedding the writer's concrete type.
A wrapper that embeds the writer only as `replay.Handler` hides the
declaration. `NewDurableRecorder` records that wrapper plainly, without
the account state or refusal mark checks.

With the checks enabled, the recorder reads each account state in every
group that needs a final state using the version on that decision, even
when replay matches the source exactly. A null `orders` list, an
omitted `report` field (even when its value would be `null`) or a version 2
decision carrying valid version 1 data stops replay. With a plain handler,
`NewDurableRecorder` can reproduce the same log byte for byte without
decoding the account state payload.

For example, suppose the source records `"input_sequence": 4` and
`account-state:4` together on input 3. Even if replay reproduces the
release and state exactly, an opted-in recorder reports
`input sequence mismatch` without a `ResumeDivergenceError`. An opted-out recorder
reproduces the entire source, including that group.

With the checks enabled, replay stops if a required state or mark is
missing, repeated or misplaced. It also stops if a state or mark appears
where none is allowed. This holds even if the source log has the same defect.
An exact replay of a wrong predecessor or a reference to an earlier
refusal mark also stops with the same recording error and no
`ResumeDivergenceError`. An invalid stamp also stops
replay, even if the source contains exactly the release and mark that
survived the check. The new log and journal keep only the preceding
groups. The failing input causes no write or flush, and the source
stays unchanged.

Replay compares the surviving records with the source. Only if they
differ does the recorder report a `ResumeDivergenceError` alongside the
stamp or state error. Replay checks the handler's returned error under
the same depth and size limits as recording, plus eight more errors and
eight more levels for the wrappers its own path adds (the replay engine
adds one), even when a group is missing. A refusal recording accepted at
either limit therefore replays. Beyond the allowance, replay stops and
reports the limit it applied: 1032 errors on replay, 1024 when recording.
It puts a disk failure, or an indexed stamp error and the missing final
state it leaves, ahead of the handler's error so the limit cannot hide
the recording problem.
The recorder puts its first difference ahead of the handler error it
wraps, even if that error reports a different mismatch. A handler that
wraps the recorder and joins its own mismatch ahead of the recorder's
error keeps that order. If replay cannot safely inspect the handler's
error, it stops and reports the inspection problem in that error's
place. A nil processing failure found there names the recovered input
and its sequence; the other inspection problems do not.

The recorder identifies the first difference by decision ID and group
position, counting the input as position 1. For example, if replay
changes a valid state after an order release to one with
`"orders": null`, the recorder reports both the invalid list and the
changed state at position 3. Once the recorder finds a difference, it
does not also report that the input was missing. A missing sole mark is
at position 2. A release at that position also differs if only its
recording time changed, even when its payload and hash match
([ADR 0030 §4](../adr/0030-engine-written-state.md#4-reading-replay-and-restart)).
When the new recorder opts out and both runs omit the mark, the group
commits and the original processing failure still stops replay.

The v1 codec checks a state record's `fills` list and both cash histories
(`window_fills` and `fills_through_basis`) across all book bases. Within
one run, a fill ID must always point to the same input ID and sequence
number. Two fills cannot share either, even if both are absent from
`fills`. The same reference can appear in several histories, but only
once in each. For references linked by `follow_approval`, the codec
applies these checks separately for each earlier group's `log_id`.
Different runs may reuse IDs and sequence numbers (ADR 0030 §2).

Tests build synthetic Boost and Momentum recordings and call a read-only
Go helper, `cmd/state-check`, through
`adapter/ibkr/tests/account_state.py`. Both are test-only. Neither is used to
restart an account or send an order.

The helper recovers committed groups from a log or verifies an end-of-run
journal. Across the whole recording, inputs and decisions have separate
sequences. Each starts at 1 and increases by one, even after the requested
input. Refusal marks and account states count as decisions. The helper
refuses either one filed as an input and any decision before the first
input. Every input and decision must carry the opening
configuration's hash and full strategy version, which must match the header.

The configuration must stand alone at input sequence 1. The helper
validates it without applying defaults. Both `account_id` and `strategy_id`
must be present and nonempty strings. The helper is stricter than the
recorder about a later configuration: a configuration input at any
sequence after 1 blocks the read from that input on, even when the
engine rejected it as an ordinary error and recorded it with its account
state.

From input 2 through the requested input, each group must end with exactly
one version 1 account state from `target-weight` naming the configured
account and strategy. The first state must name the opening configuration
in `start` and have a null `previous_state_id`. Each replacement must name
the preceding state. The helper does not check later group conclusions,
marks or state links.

The helper checks the state ID and the input's ID, type and sequence.
The state's event and recording times must match the input's. Its
causation ID must be the input ID. It inherits the input's correlation ID
or, if the input has none, the input ID
([ADR 0030 §§2, 4](../adr/0030-engine-written-state.md#2-what-version-1-states)).

An ordinary refusal needs one matching version 1 mark immediately before
the state. Its ID must be `input-refused:` followed by the input ID.
The mark must come from `target-weight` and carry the same configuration
hash, strategy version, event and recording times, causation ID and
correlation ID as the state.
The report in that state must name the mark. A damaged, misplaced or
duplicate mark blocks the read. A version 2 processing failure mark or
a refusal that stops the run gives “state needs investigation” even if
a state follows. Python raises `ResolveRefused` and returns no state.

Existing recording and envelope checks still apply. Matching the
recorded strategy version does not establish that a restart reader
supports it. The first restart reader still needs the full version
allowlist for marks, other decisions, decoded inputs, strategy, recording
and envelope ([ADR 0030 §§5–6](../adr/0030-engine-written-state.md#5-who-reads-the-state)).

### Encoding limits in paper Momentum tests

The same synthetic inputs run with the account state writer off and on.
For each refusal that reaches the strategy, the tests compare its books
with a separate run stopped just before the input. The broker reading
stays unchanged. A fill can name every earlier release without crediting
a single share. The recorder holds the input and its refusal mark, with
no new account state.

| What the test peer sends | Durable log | Shutdown journal | What the peer receives |
| --- | --- | --- | --- |
| Snapshot or fill nested 9998 levels | Ends at the previous commit | Keeps the input and mark | Recording error, then closure |
| Snapshot nested 9999 levels | Ends at the previous commit | No file. The stop reports both failures | Recording error, then closure |
| Snapshot nested 10000 levels | No new group | No entry for the bad frame | `invalid_frame`. The engine keeps serving |
| Snapshot repeating `quantity` with 600,000 letters `a` after `broker:` in its ID | Commits the input and mark | Keeps both | No bytes before closure |
| Same repeat with 600,000 literal `<` characters instead | Ends at the previous commit | No file. The escaped mark exceeds both line limits | No bytes before closure |

Both readers reject the repeated key wherever it was recorded. Both
starts refuse the log that contains it. After a failed recording, even
asking again for the earlier session close that released the buys returns
only the stop. A journal alone cannot establish a durable commit.

Only the synthetic peer continues after `invalid_frame`. A valid reading
at the same sequence gets one success reply. The peer ends its writes
and checks for EOF with no further reply bytes before requesting a stop.
The engine then writes the journal and marks the log. The adapter still
stops on the error. Follow
[the stop sentence](restart.md#the-stop-sentence) even if the log reads
cleanly or there was no reply.

## Try it

**Never run `boost-demo` on the server or point it at a live engine's
socket.** Use the isolated dry-run engine started by the command below.
The demo reads a log and connects to a socket supplied separately.
A mismatch stops the engine it reaches. Two engines with the same
configuration and build can have identical stamps.

`make demo-boost-dry-run` builds a stamped engine and plays the adapter with an
invented SPY series (never market data). The demo starts on January 2, 2025
and uses NYSE trading dates and closing times, including early closes. It
refuses a series beyond the calendar's coverage before sending any inputs.
Before it connects, it also refuses a configuration that is not Boost in
dry-run (a paper or live Boost configuration, or a Momentum one), and one
that disagrees with the supplied log. It loads the configuration strictly,
reads the header as the engine does during recovery and rejects an unknown
log format or chain algorithm. It checks the computed hash, strategy and
rules version against the header, then sends the log's hash and full
strategy version with every message.

It prints one line per session (the
target, any order, "released (send false)" and the engine's "canceled
(synthetic, never sent)" after it), then restarts a second engine from a
copy of the first one's log without its "stopped" mark, as a crash would have
left it, and checks the two runs' logs are identical byte for byte. Its
simulated account starts holding 14 SPY bought on margin ($4,000 of net
liquidation, 140% invested) and, since a dry-run sends nothing, nothing
ever fills: the first session sells down to 98%, and every Boost exit after
it sells again, sized from the 14 shares held.

## What backs this

- ADRs: 0014 (socket), 0016 (configuration hash and build), 0017 (journal),
  0019 (Degraded and Halted; the instance lock, "A sale an ended run never
  sent"), 0025 (IBKR adapter), 0026 (target-weight strategies and the risk
  gate), 0027 (durable log, restart), 0028 (no start after a boot until
  the secrets are unlocked), 0029 (the one list of live strategies).
- The delivery tests in `cmd/engine` cover repeated IDs in `TestOperatorID`,
  `TestTransferID`, `TestCostID`, `TestFlexCollision` and `TestStatusID`.
  `TestContradictoryRecoveredInputs`, `TestRecoveredInputsConflictAcrossSources`
  and `TestAResumeRefusesContradictoryInputsWithoutDeliveryFlags` cover
  conflicting log entries. `TestOperatorConflictSettlesInFileOrder`,
  `TestFlexConflictKeepsEarlierRecords` and
  `TestFutureOperatorRecordConflictsBeforeClockRefusal` cover the order in
  which a conflict stops delivery.
- Tests of the instance lock, in `cmd/engine`:
  `TestTheEngineHoldsItsInstanceLockWhileItRunsWhateverLogItWrites`,
  `TestTheEngineRefusesToStartWhileItsInstanceLockIsHeld`,
  `TestASecondEngineRefusesAtTheInstanceLockBeforeItReadsTheApprovalOrTheRuns`,
  `TestTheJournalAndTheDurableLogNeverNameTheInstanceLock`,
  `TestAnInstanceLockTheFilesystemCannotTakeRefusesTheStartAndLeavesNoLog`.
- The synthetic report: ADR 0026, point 3, "Mode" (amended 2026-10-17);
  introduced for momentum in target-weight rules version 1.11.0 and for
  Boost in 1.22.0 (ADR 0016; the rules have moved on since (the current version is in the README's [versions table](README.md#built-today-and-not-built-yet)); the changes up to 1.25.0 were: 1.23.0 also reads a retired order, [order lifecycle](order-lifecycle.md), 1.24.0 keeps a sale back to 98% IBKR has named across a restart, and 1.25.0 keeps one that had ended, so a late fill of it is read, [states and the kill switch](states-and-kill-switch.md)), so a dry-run
  journal written under an earlier rules version does not replay.
- Tests of a refused report and its order's retirement:
  `TestARefusedVenueRecordRefusesTheRetirementOfItsOrder`,
  `TestARefusedVenueRecordNamingNoOrderRefusesEveryRetirement`,
  `TestARecoveredRunRefusesTheRetirementARefusedRecordForbids` and
  `TestAMomentumRefusedVenueRecordRefusesTheRetirementOfItsOrder` in
  `internal/targetweight`;
  `TestAResumedEngineRefusesTheRetirementARefusedRecordForbids` in
  `cmd/engine`, after a crash, which also checks that the resumed log is byte
  for byte the log of an engine that never stopped; and
  `TestARetirementAfterAReportTheEngineRefusedEndsNoOrder` and
  `TestARefusedReportNamingNoOrderOfTheRunStopsEveryRetirement` in
  `internal/report`; and, for a log an earlier engine wrote,
  `TestARetirementAnEarlierEngineAppliedUsesUpItsSalesID` in
  `internal/restart`.
- Tests of the withheld sessions, in `internal/targetweight`:
  `TestAMissingBarIsSkippedAndBoostDecidesAcrossTheGap`,
  `TestAGapWhileBoostedNeverBlocksTheExit`,
  `TestAStaleSnapshotWithholdsButTheLatchAdvances`,
  `TestASnapshotAfterTheCloseWithholds`.
- Tests of the synthetic reports, in `internal/targetweight`:
  `TestRulesVersionDeclaresTheDryRunSyntheticReports`,
  `TestADryRunRebalanceThatSellsPlansItsBuysInTheSameRun`,
  `TestOnlyADryRunRecordsSyntheticReports`,
  `TestADryRunCountsNoProceedsOrCommissionFromASyntheticReport`,
  `TestADryRunJournalReplays`; in `internal/journalquery`:
  `TestASyntheticReportIsShownAndCountsNoFill`; in `internal/report`:
  `TestASyntheticReportAcknowledgesNothing`; in `internal/event`:
  `TestLimitOrderLifecycleIsReadAtBothItsVersions`. For Boost, in
  `internal/targetweight`: `TestADryRunBoostExitIsSizedAsPaperWouldSizeIt`,
  `TestADryRunBoostRecordsEachUnsentReleaseCanceled`,
  `TestADryRunBoostRestartedMidExitDecidesAsTheFullRun`,
  `TestRulesVersionDeclaresTheDryRunBoostSyntheticReports`.
- Tests in `cmd/engine`: `TestADryRunEngineRunsBoostAndSendsNothing`,
  `TestTheDeclaredModeMustBeTheConfiguredMode`,
  `TestTheRegistryListsExactlyTheLiveStrategies`,
  `TestAnUnknownStrategyIDIsRefused`,
  `TestAnUnknownStrategyIDIsRefusedAtStart`,
  `TestTheAccountMustMatchTheMode`,
  `TestAForeignEnvelopeIsRefusedUnrecordedAndStopsTheRun`,
  `TestARunStoppedByAForeignEnvelopeResumes`,
  `TestForeignRunStampsStopBeforeRecording`,
  `TestMissingStampKeepsEnvelopeValidationAndMatchingPairCommits`,
  `TestRunIdentityAfterQueueCommit`,
  `TestAnUnstampedBuildIsRefusedInEveryMode`, `TestTheBacktestModeIsRefused`,
  `TestARetiredTurtleConfigurationIsRefusedInEveryMode`,
  `TestTheMakefileStampsTheBuildTheEngineRecords`,
  `TestTheServiceFileStartsTheEngineWithExplicitSettings`, and for the
  IRAs `TestAMomentumConfigurationIsComposed`,
  `TestMinimumLotIsRefusedAtStartButReplays`,
  `TestADryRunEngineDecidesASyntheticIRAMonthAndStopsCleanly`,
  `TestAMomentumRunInLiveModeIsRefused`,
  `TestTheTradIRAEngineStartsAsItsUnitStartsIt`; in
  `cmd/boost-demo`: `TestTheDemoDrivesTheRealEngineInDryRun`,
  `TestDemoRefusesAConfigurationThatIsNotTheLogsBoostDryRunBeforeConnecting`.

## Not built yet

- A paper run against IBKR's paper servers is built and running: Boost's
  first paper order filled on 2026-11-24 and the Traditional IRA's first
  month-end rebalance on 2026-12-01 ([paper trading](paper-trading.md);
  [IBKR adapter](ibkr-adapter.md)).
- The reconciliations ADR 0019 also asks for after every fill, before every
  order and on a timer; a comparison of open orders; and the joint
  account's cash. The engine's reconciliation can compare it, but does not on
  the server, because the joint account's adapter still sends account snapshot
  version 3, which states none ([reconciliation](reconciliation.md), "The
  joint account's cash"); the adapter's own check
  compares it only on a run's first reading, with the stated book or the
  previous close, and afterwards reports the daily cash as drift and
  unexplained cash. The
  ones at every start, reconnect and delivery are built
  ([reconciliation](reconciliation.md), "What is not built yet").
- The Roth IRA: it is on hold (owner decision of 2026-11-03). Its
  configuration is only a template with placeholders, and no engine or adapter runs for it. The Traditional IRA's engine runs in paper on
  the server from `trad-ira.config`, fed by its own daily stream and
  adapter, and its first month-end rebalance filled on 2026-12-01
  ([momentum](momentum.md), "Where this stands"). Still open for it:
  fractional orders (IBKR's API refuses them, so orders are whole shares)
  and, because the real IRA is a cash account, the rest of the
  `cash-account` budget source before it goes live: covering sales the run
  cannot see, the recorded settlement calendar and the adapter's cash
  limit, then switching its configuration to it (ADR 0026, amendment of
  2026-12-25), or else the account switched to IRA Margin, the owner's
  pending step under plan decision D5.

Re-delivery of released orders after a restart is built: see
[re-delivery](redelivery.md). The README's
[built today / not built yet](README.md#built-today-and-not-built-yet) table
is the one list for the whole program.
