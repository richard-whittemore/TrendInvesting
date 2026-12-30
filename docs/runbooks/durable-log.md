# Runbook: the durable log, a refused restart and a build upgrade

This is the durable-log runbook (ADR 0027). The entries here follow the
owner's decisions of 2026-10-16: no resume across builds, and the restart
model; "An unrecoverable log" is the step for a log whose content the engine
cannot recover; "A log that cannot be read" is the step for one it cannot
open or read; "A resume that does not reproduce its log" and "A torn tail"
are the other two refusals and reports a resume can give.

## Upgrading the build

A run does not resume across builds. Every decision carries the strategy
version, which includes the build (ADR 0016), so a new build cannot reproduce
the old log's bytes, and `engine -resume` refuses it with an error naming this
procedure. An upgrade is always a new run.

1. **Shadow-replay the new build first, with the old engine still
   running.** On the Mac mini, copy the account's logs off the server
   read-only (finished runs' logs never change; the running one's copy is
   replayed up to its last commit), build the release's commit with `make
   engine`, and run `bin/ti-engine shadow-replay <copied logs folder>` with
   the release's declarations, if it has any (`-expected <file>`). Go on only
   on **PASS**: every session recorded under the rules version production
   runs now (the newest any copied log records) decided exactly as
   production did, or differing only as declared in advance. Logs recorded
   under older rules versions are replayed and their differences reported
   in their own section, which does not fail the replay unless one names
   an account with no session compared, or no account at all ([shadow
   replay](../manual/shadow-replay.md), "Logs recorded under older rules");
   read it. On **FAIL**, stop here and leave
   the old engine running ([shadow replay](../manual/shadow-replay.md), "At
   a fresh-run approval").
   **If the build changes Boost's rules version**, read
   [restart](../manual/restart.md), "The recoverable list" and "Before
   installing a build that changes Boost's rules version". Unless the
   rules-bump change listed the old version in `BoostRecoverableRules`
   (no build lists one today), the new build refuses every Boost log whose
   approval was recorded under the old rules, so `operator approve -log`
   (step 7) writes nothing for Boost, and an approval the old build wrote
   before the install is refused by the new engine's own start check. Boost
   can then start only as a first run, which states the boost not latched
   and no incident. The check is at step 3a. An IRA's log is not affected.
2. **Wait for the end of a session.** Do not upgrade with a session in
   progress or an order working that the old engine placed and has not seen
   settle. For Boost after a rules version change, also check now, with the
   engine still running, for an undecided pending cash difference, as in
   `reconciliation.md`, *Recover* ("Before you stop anything, check for an
   undecided pending cash difference"), just before the stop commands of
   step 3. Go on only if it says nothing is
   pending; otherwise leave the old engine running and try after a later
   session. A stopped run cannot be resumed to settle one, and a first
   run's stated book would drop it.
3. **Stop the adapter, then the old engine**, as two commands:
   `sudo systemctl stop ti-adapter-boost` (an IRA's is
   `ti-adapter@<instance>`), then `sudo systemctl stop ti-engine@<instance>`,
   which lets the engine write its journal. If the first fails, stop there and
   read the adapter's journal. Stopping only the engine is not enough: an
   order it has released waits in the adapter.
   Step 5 refuses while any account's engine is running, so do this for every
   account with an engine, each adapter before its engine. Each account then
   needs its own reconciled fresh run. Step 5 also refuses an engine that has
   failed, and stopping it does not clear that: first decide between a resume
   and a fresh run ("Restarting an engine", below), and follow what the refusal
   prints.

   3a. **For Boost after a rules version change, check before installing.**
   If the new build lists the old rules version as recoverable (none does
   today), the restart readers (the end state, the latch, the incident, the
   sale attempt and the pending cash check) read the old log as if it had
   been recorded under the new rules, so the new build carries its latch
   and incident forward. No build carries the kill switch: a fresh run
   starts with it released, whatever the old log recorded. Then skip the first-run steps (the
   first-run approval) and the hold on a
   latch or incident in the "end state is unlatched with no incident"
   bullet below; step 7 approves the latest log as for any fresh run. Still
   run that bullet's `operator approve -log` command: it must still exit 0
   and its file must name the log you stopped, and only its `boost.latched`
   and `incident_in_force` values are set aside. It prints the kill switch
   line only when it writes the approval, so a refusal holds the install
   and never counts as "not engaged". Every other check below still applies.
   If the new build does not list the old version (every version today),
   every reader refuses the old log with `does not establish the current
   Boost rules`, so nothing it recorded carries forward and every check
   below applies, the latch and incident hold included. In both cases, with
   the old build still installed, hold the install unless every check that
   applies holds. Holding means: start a fresh run on the old build with an
   approval of the latest log ("Start a fresh run after an earlier one"),
   and try again after a later session.
   - **Still no undecided pending cash difference.** Run the same check as
     at step 2 again on the stopped log. Go on only if it prints `nothing
     pending` and exits 0. On an error or no output, run it again exactly
     as printed; if it still fails, hold the install, state no book, leave
     the adapter and engine stopped, open an issue, and neither set aside
     nor approve the log until the error is explained. If it prints a
     pending line, hold the install. The run is stopped, so the only start is a fresh run
     on the old build with a stated book (`reconciliation.md`, *Recover*,
     steps 4 and 5), and only once the difference is explained at IBKR.
     Never go on to the install or a first run with it unexplained.
   - **The end state is unlatched with no incident.** Run `sudo -u ti-trader
     operator approve -log <latest>.log -account "$(engine_account boost)"
     -by owner -out <new file>` to a file name not used before. It reads the
     end state as the engine does, including a latch or incident the run
     carried in from its own approval and never recorded again. Go on only
     if the command exits 0, the file's `previous_log` and
     `previous_log_final_hash` name the log you stopped (step 2 of "Start a
     fresh run after an earlier one" shows the hash), its `boost.latched` is
     `false` and its `incident_in_force` key is present and `null`:
     `sudo -u ti-trader python3 -I -c 'import json,sys; a=json.load(open(sys.argv[1])); sys.exit(0 if a["boost"]["latched"] is False and "incident_in_force" in a and a["incident_in_force"] is None else 1)' <new file>`
     must exit 0. If it asks for a book only because of a pending cash
     difference, hold, as in the bullet above.
   - **Nothing the adapter still holds from the old run.** Its pending file
     holds no input awaiting a reply, and its outbox and held reports hold
     nothing. Settle any of them on the old build first, with the old log in
     place ([paper trading](../manual/paper-trading.md)): the new run's
     adapter reads no log from before its first run, so it could not tell
     what the old run committed.
   - **IBKR shows no open order and no trade of today in the joint account**,
     whatever placed it (the adapter's New York session date). The new
     run's adapter cannot explain any of them, and stops at start ([paper
     trading](../manual/paper-trading.md), "no order the engine released
     explains").

   If the command says the kill switch was engaged when the log ended,
   record it again in Boost's inbox before the new run starts, with the
   full command in [the kill switch](../manual/states-and-kill-switch.md#the-kill-switch),
   and check that it was recorded: a fresh run or a first run starts with
   it released.
4. **Keep the old durable log and journal.** They are recorded evidence and
   are never edited or deleted (ADR 0018).
5. **Install the new build** with `sudo ti-release --engine vX.Y.Z` and its pinned inputs. It refuses a release
   whose own shadow-replay result is missing or is not a PASS ([shadow replay](../manual/shadow-replay.md), "In the release and nightly on main").
6. **Reconcile.** Start the new run from a reconciled baseline under ADR 0019's
   recovery procedure (`reconciliation.md`, *Recover*): the broker's positions,
   cash and open orders are compared and the baseline is journalled before any
   trading decision.
7. **Approve the fresh run** as described in “Start a fresh run after an earlier one” below, then **start a fresh run** with `-mode` as before, a new `-log` path, and no
   `-resume`. The new log begins with its own configuration input. For
   Boost after a change to a rules version the new build does not list as
   recoverable (checked at step 3a), approve a first run instead: a first run's approval is refused while the state directory
   holds an earlier run, so first move each of Boost's logs, unchanged, out
   of the state directory to an evidence folder outside it, as
   [A log set aside in quarantine](../manual/restart.md#a-log-set-aside-in-quarantine)
   says (steps 1 to 3 apply to a log moved straight there), never into
   `quarantine/`: a Boost start and its approval are refused while
   `quarantine/` holds any entry. The new run's adapter follows the Run
   approvals back only to the first run, so it reads none of them. Then use
   `operator approve -first-run -state-dir /var/lib/trend-investing/engines/boost`
   with the book you reconciled at step 6 and `-out` directly in that folder
   ([operator](../manual/operator.md)). The
   new `TI_RUN` needs its market-data warm-up before the adapter starts, as
   for any new run ([market data](../manual/market-data.md)).
8. **Check** the new run's first session against the broker before leaving it
   unattended.

If `-resume` is refused with "does not resume across builds", you are at step
2 (after the shadow replay of step 1). If it is refused for a different configuration, that is not an upgrade:
resume with the `-config` and `-as-of` the logged run started with.

## Restarting an engine

Before anything here, read the stop sentence in [restart](../manual/restart.md#the-stop-sentence), "Stop for a person": it comes before every step below, and before any row or message that says a fresh run, a resume or another row takes precedence, when a stopping refusal is held or suspected.


systemd never restarts an engine (`Restart=no`), and a reboot leaves every
engine stopped. Every start is this owner step. First decide which case it is
(ADR 0027, amended 2026-10-17 and 2026-12-15):

- **A crash** means the engine died without being asked to stop or stopping
  itself, for example in a panic or an out-of-memory kill. Check the complete
  service journal for that run (`sudo journalctl -u ti-engine@<instance>`).
  It must show no stop request from systemd (`Stopping ti-engine@...`), no
  `wrote <journal>: N record(s)` line and no `engine: ...` stop error.
  A failed unit alone does not prove a crash. A stop that overran
  systemd's timeout is still a deliberate stop even if systemd killed the
  engine. Only **resume** a confirmed crash, after checking the adapter's
  log against the [engine manual](../manual/engine.md#while-it-runs),
  including the timeout row. The engine refuses to resume a marked log.
- **Anything else** (you stopped it, a reboot, leaving Halted, a build
  upgrade, a cleared rebalance): a **fresh run**, which starts only after your
  recorded approval, even if the journal write failed. The engine prints `the
  journal was not written; ...` only after it stops serving, never after a
  crash. Never resume this run (ADR 0027, amended 2026-10-17 and 2026-12-15).
  Use an earlier error's [manual row](../manual/engine.md#while-it-runs)
  only to investigate and preserve evidence.
- **If you cannot tell**, treat it as **not a crash**. This includes an
  incomplete or lost service journal, for example after a power cut. Keep
  both programs stopped until all stop conditions are resolved, then start
  a fresh run with the owner's approval (ADR 0027, amended 2026-12-15).

The engine reads its settings from
`/var/lib/trend-investing/engines/<instance>/run.env` (the example is
`deploy/etc/engines/run.env.example`). Edit it with `sudo -u ti-trader -e`.

### Resume after a crash

1. Keep `TI_AS_OF` as it was. Set `TI_RUN` to a new name (a log is never
   reused) and `TI_RESTART_ARGS=-resume /var/lib/trend-investing/engines/<instance>/<crashed TI_RUN>.log`.
2. `sudo systemctl start ti-engine@<instance>`, then
   `journalctl -u ti-engine@<instance> -n 20`. Expect `resumed N record(s)`,
   and possibly a torn tail of one input, which the adapter sends again.
   The adapter then asks again for the reply to the input it was waiting
   on, and the engine serves the reply it recorded before the crash,
   unchanged; an order in it is sent once (docs/manual/redelivery.md; ADR
   0027, amendment "re-delivery on request"). Run the reporter: an "order …
   not acknowledged" alert names any order still unaccounted for.
   Start the data job and the adapter as they are (`run.env` now names the
   new `TI_RUN`): both keep the run's market-data folder, the one named
   after the run that began it, found by the run's identity in the copied
   log, and the adapter carries on with the batch it had written down. Do
   not run the data job's warm-up for the new name, and keep the crashed
   run's log (and the first run's, if this is a resume of a resume) where
   it is (docs/manual/market-data.md, "A crash resume"). Both stop, and
   write or send nothing, in these cases, each with its remedy:
   - "nothing shows it is that run's crash resume": a first run that
     crashed having committed only its configuration has nothing to keep,
     and its resume cannot be told from a second start of it, nor can a log
     that is not a copy of the crashed run's records. Start a fresh run with
     its approval instead ("Start a fresh run after an earlier one",
     below), or resume the crashed run's own log with `engine -resume`.
   - "cannot be matched to any run": the first run's log (or another log
     beside a stream folder) is missing its readable head, with or without
     a folder of the new name. Write nothing, stop every data timer, keep
     the logs and folders as they are and bring it to the owner; never
     restore a server snapshot for it (the only backup is the whole server,
     server.md, "Backups"), and never run the data job's warm-up for the new
     name. Only for an old run's log, once its run has ended, move its
     folder and its log aside as "A crash resume" says.
   - "does not follow its record hash chain": a log compared was changed
     after the engine wrote it. Never edit it: write nothing, stop every
     data timer, keep the log as the engine wrote it and bring it to the
     owner; never restore a server snapshot for it.
   - "has more than one stream folder": a warm-up was run for the new name.
     Move that folder out of `streams/boost/`, keeping it.
   The full list is market-data.md, "A crash resume".
3. A refusal naming another build or configuration means this is not a
   crash restart: follow "Upgrading the build" or start a fresh run. A
   refusal saying the run was stopped cleanly and did not crash means the
   same: start a fresh run, approving that log, with the steps below. Nothing
   overrides it, and the mark is never edited off a log (ADR 0018). A
   refusal naming a later log means the log you named is not the crashed
   run: only the latest run in the state directory is resumed. A refusal
   saying the log is a resume abandoned partway means an earlier resume
   stopped while copying (refused, or crashed), even if it copied only the
   configuration: resume the log it names, the crashed run, and leave the
   partial copy where it is as evidence; the engine skips it when finding
   the latest run (ADR 0027 §6). A refusal saying the log holds no
   committed record means a fresh run crashed before its first record, or
   a resume crashed before copying anything: nothing in the log tells which,
   and it holds nothing to resume. If you were starting a fresh run, start
   it again ("Start a fresh run after an earlier one") with the same
   `TI_AS_OF` and approval and a new `TI_RUN`; only if the latest run the
   refusal names itself crashed, resume that log. Leave the empty log where
   it is; the engine skips it when finding the latest run. A refusal saying
   the log holds nothing past its configuration means a fresh run crashed
   before recording its approval: add
   `-approval <the approval it was started with>` to `TI_RESTART_ARGS`
   beside `-resume`, and start again. If that start crashes too, it leaves
   a copy the engine treats as an abandoned attempt: resume the same
   cut-short log again, with the same approval.

### Start a fresh run after an earlier one

Before anything here, read the stop sentence in [restart](../manual/restart.md#the-stop-sentence), "Stop for a person": it comes before every step below, and before any row or message that says a fresh run, a resume or another row takes precedence, when a stopping refusal is held or suspected.


**Before a Momentum fresh run**, check IBKR for working orders with a client order ID
starting with `tw-`. Cancel them or let them finish before the fresh run.
Confirm cancellation or completion before reconciling. A new run has no
release for those IDs ([Momentum](../manual/momentum.md#ibkr-lists-an-order-and-its-retirement)).

**Before installing a Momentum 1.48.0 build**, with the old engine still
running, read the IRA's current log back with the 1.48.0 `operator` tool,
on a copy of the log off the server: `operator approve -log <copy>
-account <the IRA's account ID> -by owner -out <scratch file>`, then
discard the scratch file ([operator, "An
approval"](../manual/operator.md#an-approval)). This is the required check.
Install only if the log reads back. Only the two refusals [restart,
step 2](../manual/restart.md#starting-a-fresh-run) names as asking you to
state the book (`-positions`, `-cash` and `-currency`) for a possible
sale or a missing snapshot cash figure let the install go ahead, and only
when no other refusal comes with them: the log read back, and you handle
it as that operator section says when you approve the real fresh run.
Every other refusal blocks the install, whether or not it is named here.
That includes a cash difference pending a reading of IBKR's statement,
even though it also offers to state the book: keep the old engine running
until it is explained or decided ([reconciliation](reconciliation.md)),
then check again. Other examples: one saying the log
`cannot be read back`, `this run has no release for <id>`, or a field
stated twice in an open-order row (`open order <n>: key ... is stated
more than once`). Then do not install and do not stop the old engine for
the upgrade; leave the log unchanged and open an issue
([restart](../manual/restart.md#starting-a-fresh-run), step 2). The
1.48.0 `ti-engine shadow-replay -expected
cmd/engine/testdata/shadow-replay-declared/1.48.0.json <folder>` is an
additional check only, as it does not run the restart read-back; a FAIL
from it also means do not install.

1. Wait for the end of a session; reconcile under ADR 0019's recovery
   procedure (`reconciliation.md`, *Recover*). If they still run, stop the
   adapter, then the engine, as in "Upgrading the build", step 3. Start the
   adapter again only after the fresh run's engine is running.
2. Find the latest log and its final record hash: the `record_hash` of the
   last commit line, `grep '"commit"' <latest>.log | tail -n 1`.
3. Write the approval, for example `approval-<new TI_RUN>.json` in the
   account's state directory. First define
   [`engine_account`](../manual/operator.md#reading-the-account) and replace
   `<instance>` with `boost` or `trad-ira`. (For Boost on a build that
   changed its rules version since that log, this refuses with `does not
   establish the current Boost rules`: see "Upgrading the build", steps 3a
   and 7.) `sudo -u ti-trader operator approve -log
   <latest>.log -account "$(engine_account <instance>)" -by owner -out <file>` writes it from the log, with the final
   hash, the latch and the incident in force read from the log itself, and
   `-clear-incident <id>` clears the incident instead
   ([operator](../manual/operator.md)); if the kill switch was engaged when
   that log ended, it says so, and you record it again before the start (a
   fresh run starts with it released). If it says
   `no approval is written without a stated book`, do what it says and add the book. Here is a dry-run example. Use the approval the tool writes for your run.

   ```json
   {"account_id": "joint", "previous_log": "run-2026-10-20.log",
    "previous_log_final_hash": "sha256:<64 hex digits>",
    "incident_id": "", "approved_by": "owner",
    "approved_at": "2026-10-21T13:00:00Z", "boost": {"latched": false},
    "incident_in_force": null, "starting_book": null}
   ```

   Every key is required (`null` where there is none); one left out, or one
   the engine does not know, is refused. `starting_book` is `null` when the
   fresh run carries on from the previous run's last close: that log's latest
   account snapshot has its total cash read, and nothing but recorded fills
   has changed the account since. State the book you checked in IBKR,
   `{"positions": [{"instrument_id": "SPY", "quantity": 100}], "total_cash":
   10000.00, "currency": "USD"}`, when you moved shares or cash or sold by
   hand, when that cash was not read, when the log ends with a pending
   cash difference that a transfer you made explains, or when the engine
   refused a report from IBKR that may be about a sale: check IBKR first
   ([operator](../manual/operator.md), "A refused report on a sale"). With a book,
   `approved_at` is the moment you read it in IBKR: it is the book's cutoff,
   so a fill before it is taken as in the book and a later one as a change
   since. `positions` is `[]` when nothing is held, else the instruments in
   ascending order, each once and none with quantity 0. `quantity` is in
   **whole shares for every account, the Traditional IRA included**: 50 shares
   is `50`, never the ten-thousandths of a share that IRA's log records
   (`500000`). A book can't state a fraction of a share. This program's orders
   are whole shares today, but a fraction could still reach the account from
   outside, such as a corporate action. If IBKR shows one, don't round it:
   stop and raise it, because no book you can state would match the first
   reading. The engine itself
   refuses `null` only for the pending difference (and for a paper or live
   account whose only start was cut short); in the other cases it starts and
   then halts on its first reading, or, after a refused report on a sale, may
   sell the same shares again, so use `operator approve`, which also
   checks the cash and looks for such a report. `boost.latched` is the state in
   force: the `latched_after` of the latest `strategy.targets.decided` in the
   previous log, or, if that run decided nothing, the latch its own approval
   stated; the engine refuses any other value. An IRA's approval states
   `"boost": null` and, in its place, `"momentum": {"rebalance_in_progress":
   ...}`: the rebalance the previous log ends with in progress, or `null`
   when none is, which the engine checks against that log the same way
   (`docs/runbooks/missed-rebalance.md`, "A restart mid-rebalance").
   `operator approve` writes the right one from the log. `incident_id` names the
   incident you are clearing, or is empty; it must be the ID of the incident
   the previous log ended in (the `incident_id` its own approval carried in
   force, or else the `id` of its first `strategy.engine.state` record out
   of normal), and must be empty if that log ended normal. `incident_in_force` is `null`
   unless the new run continues an incident; then it is
   `{"incident_id": "<id>", "state": "degraded"|"halted",
   "scope_instrument_ids": ["SPY"], "scope_cash_components": ["total-cash"],
   "scope_order_ids": ["<id>", "... left out when none"],
   "scope_order_instruments": [{"order_id": "<id>", "instrument_id": "SPY"}],
   "orders_unknown": <true, left out when false>,
   "sale_attempted": true|false,
   "sale_client_order_id": "<id, only if the sale was sent>",
   "sale_retired_attempts": <n, left out when none>}`: the state
   and scope the incident holds the account in (degraded names its
   instruments, its cash components and its orders, each in ascending order,
   at least one of them: `["total-cash"]` when a reconciliation found unexplained
   cash, which refuses every buy, else `[]`; an order freezes its instrument,
   the one `scope_order_instruments` gives it, and an order left out of that
   list freezes every instrument; `orders_unknown` is set when an approval at
   schema version 6 or earlier carried the incident, and freezes every
   instrument until you clear it; halted names none: `[]` for
   both, no orders), from the last
   `strategy.engine.state` records in the previous log, or, if it recorded
   none since its start, the `incident_in_force` its own approval carried
   (a continued incident records no new state); the new run starts
   in them (ADR 0019, amended 2026-09-24). And whether that incident's one
   sale back to 98% was attempted (ADR 0019, amended 2026-10-15). A run
   approved with `true` never attempts it again. `sale_retired_attempts`
   is how many of that incident's sales the log (and the approvals before
   it) records as retired as never sent; each had a client order ID of its
   own, so the new run's next attempt takes the next one. `operator
   approve` fills it in, and the engine refuses fewer than the log records.
   If the run ended while the adapter held a sale it released and never
   sent, settle it first with `relay.py settle-ended-run` and approve with
   `-never-sent PENDING_FILE.never-sent`
   ([re-delivery](../manual/redelivery.md), "An order an ended run left
   unsent"): the approval then states the sale not attempted, counts it in
   `sale_retired_attempts` and carries the adapter's settlement in
   `"sale_settlements": [...]`, which the engine checks against the log
   before it starts. Never write a settlement by hand.
   If the previous log ended
   degraded or halted, the approval must either clear that incident
   (`incident_id`) or carry it in force, under that incident's ID, at least
   as tight; the engine refuses one that would loosen it or names another
   incident. If the latest log holds nothing past its configuration (a
   start cut short), the approval still names it and its final record hash,
   but take the latch and incident from the latest earlier log that holds
   more: the engine checks them against that log.
4. Set `TI_RUN` to a new name, `TI_AS_OF` to the first session the new run
   decides, and `TI_RESTART_ARGS=-approval <that file>`. `TI_AS_OF` must
   differ from every earlier run's in the state directory: the engine
   refuses to repeat a start (if the latest log holds nothing past its
   configuration, resume that log instead).
5. `sudo systemctl start ti-engine@<instance>`. Expect `recorded the owner's
   approval ... the adapter's first input carries sequence 3`. A refusal
   names what does not match: a later log than the one approved, a final hash
   that is not the log's, a latch the log does not end with, an incident
   state looser than the one the log ended in, an incident ID that is not
   the log's, a carried-in-force incident when the log ended normal, an
   incident's sale stated not attempted when the log records an attempt, a
   repeated start, or another account. Every log in the state directory is
   read to find the latest run, so a log the engine cannot recover (ADR
   0027 §5) stops every start until it is set aside: see "An unrecoverable
   log"; a log it cannot open or read stops every start until the fault is
   fixed, it is set aside if it is a superseded log, or the runbook's
   give-up steps are followed if the disk is written off: see "A log that
   cannot be read".

## A log that cannot be read

Before anything here, read the stop sentence in [restart](../manual/restart.md#the-stop-sentence), "Stop for a person": it comes before every step below, and before any row or message that says a fresh run, a resume or another row takes precedence, when a stopping refusal is held or suspected.


A log the engine cannot open or read (its owner or mode after a manual
copy, or a disk fault) refuses every start with a message saying it "could
not be read". The engine never skips it: until it is read, nothing tells
whether it is the crashed run. The message says which case it is.

1. **A permission fault** ("not permitted to read it"): fix the file's owner
   or mode, never quarantine it:
   `sudo chown ti-trader: /var/lib/trend-investing/engines/<instance>/<name>.log`
   and `sudo chmod 600` on it. Start again.
2. **A disk fault on a log that is or may be the latest run** ("it is or may
   be the latest run", given when no log holding a record was modified after
   it; a log the engine could not read or recover never counts as one: a
   read fault, a repeated key, or an unrecoverable log; a log read cleanly whose committed records hold a
   refusal that stops both starts still counts, and so names this log
   superseded, step 3): fix
   the disk the error names and start again, leaving the log where
   it is. Never quarantine it while the disk may yet be fixed: it may be the
   intact crashed run. If the disk
   cannot be recovered, the crashed run cannot be resumed, and only then do
   you give it up:
   1. Write the disk off (replace it or restore the folder from backup;
      do not keep retrying it).
   2. Move the unreadable log, unchanged, into the quarantine folder as
      evidence, as in "An unrecoverable log" step 2 (a move needs no read),
      then on to an evidence folder outside the state directory before the
      fresh run: a Boost start refuses while it sits there, and so does a
      later `-resume`, Boost or IRA (docs/manual/restart.md, "A log set
      aside in quarantine").
   3. Start a fresh run from a reconciled baseline (ADR 0019's recovery
      procedure), with an approval naming the latest run the engine can
      still read. The engine can check the approval only against that older
      log, which does not hold what the lost log recorded, so the approval
      is your attestation of the following, and you reconcile each at the
      broker before the start:
      - Positions and cash agree with the book at the last record of the
        journal you can still read; any difference is explained, not
        assumed.
      - Open orders are cancelled at the broker or recorded.
      - `incident_in_force` carries the incident the last readable log
        ended in, under its ID. If that log ended in an incident, carry it
        Halted (or as the same state); never loosen it on a guess, and
        clear it only by that ID through the recorded recovery.
      - `boost.latched` is the latch the last readable log ended with (for
        an IRA, `momentum.rebalance_in_progress` is the rebalance it ended
        with in progress, or `null`).

      The engine checks the approval against that log alone. The latch must
      be exactly the one it ended with. The incident must be the one it
      ended in, under its ID: carried as the same state or tightened (Halted
      for a Degraded log, or a wider Degraded scope), never loosened, and
      cleared only by that ID. A log that ended Normal accepts no incident.
      An incident or latch change recorded only in the lost log therefore
      cannot be expressed in the approval. The kill switch is not part of
      the approval: a fresh run starts with it released, so if you want it
      on, record it again with `operator kill-switch`: the engine reads it
      before the fresh run's first input from the adapter
      ([operator](../manual/operator.md), "An approval").
      The server's service file passes `-operator` with the account's
      inbox, `/var/lib/trend-investing/engines/<instance>/operator`, so record
      the switch there ([operator](../manual/operator.md), "The operator
      inbox"); an engine that is started some other way must be given the
      inbox you recorded into, or a restart can release the switch. There is
      no configuration fallback, so:
      - If the last readable log ended in an incident, carry it Halted
        under that ID.
      - If it ended Normal and you believe the lost log opened an incident,
        the approval cannot say so. Resolve positions by hand at the broker,
        and rely on the first session's broker reconciliation, which
        Degrades or Halts on any unexplained difference.

   Any decision recorded only in the lost log is gone. The broker
   reconciliation is the baseline, not that log.
3. **A disk fault on a superseded log** (the message names a newer log
   holding a record, and the quarantine folder): fix the disk if you can and
   start again. If the fault persists, confirm the log is not the crashed
   run: the newer log is the latest run unless it is a resume of this one
   abandoned while copying it. Check the service journal for a start after
   the log was last written that finished its resume or recorded an
   approval:

   ```sh
   sudo journalctl -u ti-engine@<instance> \
     --since "$(date -r /var/lib/trend-investing/engines/<instance>/<name>.log '+%F %T')" \
     | grep -E "resumed [0-9]+ record\(s\) from|recorded the owner's approval of a fresh run after"
   ```

   A line here comes from a start that completed its copy (`resumed`) or
   began a fresh run (`recorded the owner's approval`) after the log was last
   written, so a later run supersedes it. With such a line, follow "An
   unrecoverable log" step 2 to move it, unchanged, into the quarantine
   folder (a move needs no read), then on to an evidence folder outside the
   state directory, since a Boost start and a later `-resume`, Boost or IRA,
   refuse while it sits there (docs/manual/restart.md, "A log set aside in
   quarantine"), then start again. With no line, treat it as case 2: leave
   it where it is.
4. If the engine then reads the log and finds its content unrecoverable,
   follow "An unrecoverable log".

## A log that repeats a key

A complete line of a durable log, or of an end-of-run journal, that states one key twice in one object, at any depth and in any spelling `encoding/json` would match (another letter case, an escaped spelling, or any key outside ASCII), is refused whole by the shared reader. The engine's starts, resume and fresh run alike, read every log first, so one such log stops every start. The message names the log, the line, the byte where the line starts and where the key is, never a value, and says: stop for a person; keep the log unchanged where it is; do not quarantine, edit, delete or restore over it. The engine's message says the log "repeats a key", or "states a key outside ASCII" when one key outside ASCII is the cause.

What to do:

1. Do not move the log into the quarantine folder, and do not edit, delete or restore a backup over it. It is evidence (AGENTS.md rule 6; ADR 0018).
2. Stop and ask the owner. The repeat means a recorded input or decision says two things at once, and which one the run acted on cannot be read from the log.
3. Leave the engine stopped until the owner decides.

   This holds for a log already in `quarantine/` that the engine names as
   repeating a key: it is not moved by the procedure in [A log set aside in
   quarantine](../manual/restart.md#a-log-set-aside-in-quarantine), whatever
   another refusal of that folder says; stop for a person.

There is no way in the system today to set such a log aside: the engine stays stopped, and no step here ends that. The owner decides, by comparing what the line states for the repeated key, or, for a key outside ASCII, whether `encoding/json` would match it to another key the line or its target holds (the reader refuses every such key, matched or not). Any way out is a code change or an owner-approved procedure, which is not written yet. The live engine now refuses such an input before reading it only for the types "The live path" below names, and only when the input is recorded; a new log can still hold a repeated key in a record of another type (an `account.margin.reading`, for example), which the engine decided from on whichever copy `encoding/json` kept. Do not infer from this log alone that nothing was acted on: the owner checks the account's orders and positions against IBKR.

Known exceptions, not covered yet:

- **The live path.** From Boost rules 1.50.0 and Momentum rules 1.51.0 the engine refuses, before any check reads it, an `account.broker.snapshot`, `account.reconciliation`, `execution.fill`, `execution.order.lifecycle`, `execution.order.retired` or `operator.rebalance.cleared` whose payload repeats a key at any depth, states a key outside ASCII, or nests deeper than 9997 levels. It commits the input with one `strategy.input.refused` mark and stops, and the next start refuses the log as above (a clearance from the operator inbox is refused earlier, by the inbox's own decoder: the run stops with `engine: operator record <file> cannot be decoded`, nothing of it is committed, and the file stays pending; keep it unchanged); so for these inputs the owner decides as in the steps above, from a log the engine stopped on rather than one it decided from. A payload deeper than 9997 levels that the engine's socket admits cannot be written to the durable log at all (its line would nest past what the reader walks), so neither it nor its mark is committed there: the run stops on a recording failure (`engine: recording failed, so the run stops; recover the log to see where it ends`), with no byte of the input in the durable log, and that log reads clean to its previous commit. What the end-of-run journal holds depends on the depth, since a journal record encloses the payload in two objects rather than three. At 9998 levels the journal is written on the way out and holds the input and its version 1 mark; keep that journal unchanged. At 9999 levels, the deepest the socket admits, the journal write fails too: no journal is installed, and the stop message adds `the journal was not written; the durable log <log> holds the decisions committed before the failure`. Recovery establishes where the log ends. A payload of 10000 levels or more never reaches the check: the socket rejects the request as `invalid_frame`, past `encoding/json`'s nesting limit, records nothing and does not stop the engine; only the adapter stops on that reply, with the input pending. Stopping the engine after that is a clean stop: it writes the journal and appends the clean-stop mark to the durable log, an expected change and not tampering. The next start does not refuse the durable log by itself. Where the run stopped, the stop message, the adapter's pending input and any such journal are the evidence; at 10000 levels or more the engine gives no stop message, so the adapter's stop, the `invalid_frame` reply in the adapter's log and its pending input are. The stop sentence still applies. Builds before those versions checked only the top level, and decided on whichever copy `encoding/json` kept; a log they wrote is refused at the next start as above. Stop for a person ([restart](../manual/restart.md#the-stop-sentence)); the owner decides.
- **Bytes the reader does not decode in full.** An incomplete header, a header or line longer than the line bound (the first 8 MiB of it and one byte more, its newline excluded, for a complete line as for the partial line at the end of a log), the partial line at the end of a log, and bytes after a clean stop's mark are walked for a repeat too, across every JSON value they hold, up to the first bytes that are not JSON. A repeat found there is refused as above, ahead of a torn tail, a clean stop and damage. Bytes past that point, past that kept prefix, and bytes with no repeat keep the outcome given in "An unrecoverable log" and "A torn tail". A header line that is not JSON at all keeps its header error, refused as an undecodable header as before.

## An unrecoverable log

Before anything here, read the stop sentence in [restart](../manual/restart.md#the-stop-sentence), "Stop for a person": it comes before every step below, and before any row or message that says a fresh run, a resume or another row takes precedence, when a stopping refusal is held or suspected.


Every `*.log` in the root of the account's state directory,
`/var/lib/trend-investing/engines/<instance>/`, is read to find the latest
run. The engine refuses a `-log` or `-resume` whose name does not end in
`.log` before it creates anything, so no run's log can sit where this
reading would pass it over ([restart](../manual/restart.md)). A log whose content the engine cannot recover (ADR 0027 §5: a damaged file, an old
log whose bytes rotted after it was superseded and still read back, or a stray file ending in
`.log`; rot the disk reports as a read error is "A log that cannot be read") refuses every start, resume and fresh run alike, with a message
ending "move `<name>`, unchanged, into `<state directory>/quarantine`". An
IRA's log whose run refused the only approval it was given refuses a fresh
run's approval the same way: "the rebalance in progress of `<name>` cannot be
read back: its run refused its approval ... and accepted none: move `<name>`,
unchanged, into the quarantine folder beside it, then ..." (the steps below,
with step 3 as that message says).

1. **Do not edit or delete the file.** It is recorded evidence (ADR 0018).
2. **Move it, unchanged, into the quarantine folder** beside the logs:

   If `quarantine` exists, check it is a real directory (`ls -ld` shows `d`,
   not `l`); if it is anything else, stop for a person and move nothing. If
   it is absent, create it without `-p`. Then move with `mv -n`, which never
   overwrites a same-named log already there (ADR 0018):

   ```sh
   sudo -u ti-trader ls -ld /var/lib/trend-investing/engines/<instance>/quarantine \
     || sudo -u ti-trader mkdir /var/lib/trend-investing/engines/<instance>/quarantine
   sudo -u ti-trader mv -n /var/lib/trend-investing/engines/<instance>/<name>.log \
     /var/lib/trend-investing/engines/<instance>/quarantine/
   ```

   Check the move: the source is gone and `quarantine/<name>.log` exists
   with the original size. If the source is still there (a same-named log
   already in quarantine: `mv -n` skipped it), stop for a person: both files
   are evidence; neither is moved again or renamed by guesswork.

   The engine reads only the state directory's root logs to find the latest
   run, so the file is kept and no longer counted as a run. It lists the
   quarantine folder's entries to refuse a Boost start, and on a `-resume`
   (either strategy) reads the start of each entry only to refuse (ADR 0027,
   "An unrecoverable log is set aside", note of 2026-12-26).
   **For Boost, a log left in `quarantine/` refuses every start** (the
   engine's message says so): move it on to an evidence folder as
   [A log set aside in quarantine](../manual/restart.md#a-log-set-aside-in-quarantine)
   says before the start. **For an IRA, a log left there refuses every
   `-resume`** unless it is shown to be a committed prefix of the resumed
   log ending in neither a clean stop nor a torn tail, so move it on the same way before the run you approve, or its crash
   resume is refused. A log that continued or followed an older run (a
   resume of it, or a fresh run approved from it) means that older run is
   never resumed: the engine refuses that `-resume` while the set-aside log
   is in quarantine, and once it is moved out the engine cannot tell, so
   never resume it; if unsure, treat it as continued. A same-start log that
   cannot be read through ends the resume route too. The IBKR
   adapter still reads a superseded log through the chain of Run approvals
   when it is one of those its manual says to keep ([paper
   trading](../manual/paper-trading.md), "cannot read the engine's durable
   log"): quarantining such a log stops the adapter or withholds every
   session's reading after it. The way past a log the readings need is a
   fresh run approved with the starting book read from IBKR's statement
   (`operator approve -log <latest run>.log -positions ... -cash ...
   -currency USD`), approved before that session's close (or accept one
   more session withheld): the journal check (the readings' search of the
   logs for a fill at or after the close) and the previous-close
   comparison stop at that run, for closes at or after the approval. The
   logs the adapter reads at start for recent order history (today's and
   yesterday's session, the first run before them, and every run with an
   order still working) must still be present: quarantining one of those
   still stops the adapter.
3. **Decide the restart again** ("Restarting an engine"): with the file set
   aside, the latest run may be a different log. If the quarantined log was
   the crashed run itself, it cannot be resumed: start a fresh run from a
   reconciled baseline (ADR 0019's recovery procedure), with an approval
   naming the latest run left in the directory. For an IRA's log whose run
   refused its approval, approve the run before it: the message names it
   when the refused approval reads as this account's, else it is the latest
   run left in the folder. If it was the account's first run, there is
   none: start again as an IRA's first run (`operator approve -first-run
   -strategy momentum`).

## A resume that does not reproduce its log

A resume re-applies every input of the crashed log, in order, and checks
that this build makes exactly the decisions the log records for each. A
refusal saying "did not reproduce what the log records" (a
`journal.ResumeDivergenceError`) names the first input whose decisions
differ. The engine stops; the new log it started holds a copy of the records
before that input, an abandoned resume attempt the engine skips from then on
(ADR 0027 §6).

1. **Check the start settings first.** The same `-config`, `-as-of` and
   build as the crashed run? A different configuration or build is refused
   earlier with its own message; a divergence on the same ones means the
   program decided differently from the same inputs, which it must never do.
2. **Keep both logs**, unchanged. Do not retry the resume in a loop: it
   diverges the same way every time.
3. **Open an issue** with the input the refusal names and both logs. It is a
   defect (a rule that depends on something outside the log), not an
   operator error.
4. **Restart from a reconciled baseline**: a fresh run, approved by
   `operator approve` naming the crashed log (it is still the latest run),
   after reconciling at IBKR (`reconciliation.md`, *Recover*). The fresh run
   does not replay the crashed log, so it does not meet the divergence.

## A torn tail

Before anything here, read the stop sentence in [restart](../manual/restart.md#the-stop-sentence), "Stop for a person": it comes before every step below, and before any row or message that says a fresh run, a resume or another row takes precedence, when a stopping refusal is held or suspected.


A crash can interrupt the write of the last input, leaving a partial group
after the last commit. A resume reports `left out a torn tail of N byte(s)`
and recovers every committed group before it. Nothing from that input was
released (journal-before-send, ADR 0027), so the adapter sends it again at
the sequence the resume reports (`the adapter's next input carries sequence
N`; a resume of a start cut short that records an approval states it once,
on the approval's line, `the adapter's first input carries sequence 3`).
There is nothing to do. A cleanly stopped log also ends without a newline, in
`{"stopped":{"sequence":M,"record_hash":"sha256:..."}}`: that mark is not a
torn tail, though a program older than it reports it as one. Any other partial
line at the end is a torn tail, so a crash while the mark was being written
reads as a crash; bytes after the whole mark are damage, since the engine
writes none. A partial line at the end that repeats a key, the mark's own
keys included, is not a torn tail either: it is refused as in "A log that
repeats a key". A partial line at the end longer than the line bound
(8 MiB), even one that begins with a clean stop's mark, is not a torn tail: the writer never writes a line that long, and it
is damage, refused as in "An unrecoverable log". A power loss can still leave
one, as a zero-filled region with no newline, on a filesystem that keeps a
file's new length before its data; it is refused as damage too, failing
closed. When the log's committed groups hold a refusal that stops both starts
for a person, that stop still comes first, from the engine and from `operator
approve`, and the log is not set aside. That holds for an older log behind a
newer run too: every log in the folder is read to find the latest run, so
the older log's refusal stops every start. It answers ahead of any other
log's read fault or damage, so neither log is set aside; and a log whose refusal
sits behind a damaged final fragment never counts as a later log holding a
record when another log cannot be read, since its file time may date the
damage, not its records. A partial
line anywhere but the end is not a torn tail: it is damage, refused as in
"An unrecoverable log".
