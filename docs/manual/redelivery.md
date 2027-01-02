# Re-delivery: an order the engine decided is never lost and never doubled

*For the owner. What happens to an order when the engine or the adapter
stops at the wrong moment, and why it is sent exactly once.*

## What it does

The engine writes every decision to its durable log, forces it to disk, and
only then replies to the adapter (journal-before-send, ADR 0027). So there is
a moment, after the write and before the reply arrives, when an order exists
on disk but the adapter has not received it. A crash in that moment would
leave the order decided but never sent.

Re-delivery closes that gap:

- **The adapter can ask for the reply to any input it sent.** It asks by
  sending that input again, unchanged, under the same ID. The engine looks up
  what it recorded for that input and sends back exactly that reply, byte for
  byte (or, if it refused that input, the same refusal). It does not decide again.
- **This works after a restart too.** When the engine resumes from its log
  after a crash (see [restart](restart.md)), it rebuilds the record of every
  reply. Once startup checks pass, the adapter asks again for the input
  it never got an answer to and receives the order decided before the
  crash. When the engine committed a batch's account snapshot but its paired
  reconciliation is still queued, the adapter's start stops with `... has no
  readable total_cash (unpaired)` and asks for and replays nothing; see [the
  IBKR adapter](ibkr-adapter.md), "The book basis", for what to do.
- **The same input never makes a second order.** Asking again returns the
  same reply; the input is not applied twice, so nothing new is recorded.
  An input sent under an ID the engine has already used, but with different
  content, is refused: one ID names one input.
- **The adapter remembers what it is waiting for.** Before it sends an input,
  the IBKR adapter writes it to a small file. It deletes the file only after it
  has acted on the reply. On restart it checks the outbox first. If a
  margin reading or urgent snapshot input is still queued alongside the
  pending file, startup stops for a person. Otherwise, once the checks
  pass, it asks for the pending reply before sending anything new.
  If the input belongs to the current run but a settlement in
  `PENDING_FILE.run-ended` names its ID, the adapter stops before replay,
  even if the content matches. If a line already settles an earlier
  run's pending status report or fill as its input, startup stops for
  a person before contacting IBKR. See
  [An interrupted report settlement](#an-interrupted-report-settlement).
- **The adapter sends each order once.** It hands an order to IBKR only if the
  reply marks it to be sent (dry-run orders never are), it has not sent it
  already, and IBKR shows no order with that order's tag (its client order
  ID, which IBKR calls `orderRef`), neither open nor already executed.
- **The adapter writes down that it is about to send, before it sends.**
  Once the order's request to IBKR is fully built, and just before it is
  handed over, it records on disk "about to send this client order ID", and
  the moment the sender returns, "sent". If the request cannot be built, the
  relay records the refusal without writing a hand-over mark, since it never
  left the adapter. See
  [expiry and refusal](../runbooks/first-paper-order.md#d1-expiry-and-refusal).
- **The adapter also records "sent" when IBKR already shows the order.**
  It checks IBKR's open orders **and** its executions (an order that has
  already filled is no longer open). If either shows the tag, the adapter
  writes "sent" to disk before moving to the next order. This applies to
  an order with no mark, one marked "about to send" and one with a dated
  resend permission. If you or the adapter settled it as never sent, the
  adapter stops for you to check the contradiction instead.
  The adapter never sends an order marked "sent" again, even if a later
  order stops the adapter and the first is cancelled unfilled before restart.
  IBKR's acknowledgement is the separate lifecycle report that moves the
  order to acknowledged.

  If the adapter restarts with an order still marked "about to send" and
  neither list shows it, the adapter stops with "was being handed to the
  broker when the adapter stopped" and sends nothing more until you have
  looked. The order may have reached IBKR and been cancelled, or never
  arrived, and only you can tell which.
- **An order IBKR can never accept is retired, and a retired order is never
  sent.** An order refused before "about to send" for good no longer
  wedges the adapter (the owner's decision of 2026-10-22). One whose day is
  over is retired by the adapter itself; one IBKR can never accept as it
  stands (not a limit order, a fraction of a share on an account set up for
  whole shares, no contract number), or one outside a hard limit when the
  adapter checks the limits again ([momentum](momentum.md), "The hard limits
  in plain words"), stops the adapter until you retire it with
  `relay.py retire`. Either way
  the adapter records the retirement for the engine first, then in its
  decisions file, then marks the order never sent, so a stop part-way
  through retires it again on restart without a second record, and asking
  again for the reply that released it passes over the order. The order is
  never sent, the next input goes on, and IBKR is checked first as for any
  order: an order IBKR shows under its tag is never retired. A retirement
  still queued once its input is no longer waiting is checked at IBKR again
  just before it is sent, on a reconciled link: one IBKR shows is kept,
  unsent, and the adapter stops at it at every start until `resolve
  ... --sent` ([IBKR adapter](ibkr-adapter.md), "A queued retirement is
  checked at IBKR before it is sent", with its stated limits: an order ended
  in an earlier session is not read, and a retirement already sent and
  awaiting its reply is asked for again unchecked). See [paper
  trading](paper-trading.md), "What can go wrong", and
  [operator](operator.md), "Retiring an order the adapter can never send".
- **An order an ended run left unsent is settled for the fresh run, so a
  sale back to 98% is tried again.** When an engine run ends (you stop it
  to leave Halted, to upgrade, after a reboot) while the adapter is still
  waiting on an input whose reply released orders it never sent, that
  run's engine can no longer be told they were never sent, so its log
  still counts the incident's one sale back to 98% as attempted. Before you
  approve the fresh run, with the adapter and the engine stopped, settle
  them (the owner's decision of 2026-10-22):

  ```
  sudo -u ti-trader python3 adapter/ibkr/relay.py settle-ended-run PENDING_FILE --journal ENDED_LOG --by "your name" --reason "why the run ended"
  ```

  `ENDED_LOG` is the durable log of the run that ended (its `-log` file),
  the run the adapter sent the waiting input to, if one is waiting. It
  reads every input that log commits, not only the waiting one: an order
  you settled `--never-sent` or `--not-handed-over` at an earlier input,
  or that the adapter retired, is covered too. A decision counts only
  when it names the input and the run it was made in: one an earlier
  build recorded without its input or its run is never evidence, so its
  order is listed not settled with that reason and its sale stays
  attempted (check IBKR and sell by hand if the sale is still needed).

  The command checks every outbox entry named or typed as a retirement.
  Its entry ID must name the same order as its payload and the engine
  must read the ID unchanged. Both timestamps must give valid New York
  dates. If a retirement to be removed names an input after the order ID,
  it must name the exact input that released the order in the ended log.
  A mismatch or any malformed retirement stops the whole command before
  it records a decision, creates or withdraws a settlement, changes a mark
  or removes a queued entry. Leave the adapter stopped and the files intact.
  Have a person check IBKR and the saved records before retrying.

  After such a stop, lines already in `PENDING_FILE.never-sent` stay as
  they were. A line for an order you have since marked sent is not
  withdrawn until the command completes, so **do not approve
  a fresh run with `-never-sent` from that file until a person has checked
  each line against IBKR**.

  When a committed reply released an order for sending and the adapter's
  records show it was never sent, the command writes one settlement line
  to `PENDING_FILE.never-sent`. The line includes the log, the
  run, the input that released it, the adapter's evidence (`unmarked`,
  `refused` or `never-sent`) and the retirement it amounts to, retired by
  you with your reason. It then marks the order never sent, so no adapter
  ever sends it, and strikes off any retirement of it still queued for the
  ended run's engine, which the fresh run's engine would refuse. It never
  settles an order that may have reached IBKR. It prints "order ID not
  settled" with the reason only for an order you must act on: one marked
  about to be sent or allowed to be sent again; one the adapter found IBKR
  showing (when the adapter stops with "settled as never sent, but IBKR
  shows" it records the order `at-broker` first, before it strikes any
  retirement of it, so a stop part way still leaves it `at-broker`); one
  the ended log released more than once, since one release may have been
  sent; one whose last recorded decision was made in another run; one IBKR
  reported on (the ended log or the outbox holds a venue's report) though
  the adapter's records show it never sent; a never-sent mark no recorded
  decision backs; a never-sent decision recorded for another input, or
  with no input or no run; and one whose last decision records a run
  that is not a run's identifier (a damaged file: check it). When any is listed it then prints "N order(s) not settled above:
  each one's sale stays attempted in the fresh run until you act on it as
  its line says". An order simply sent (marked sent, reported on by IBKR,
  or already retired in the ended log) needs nothing of you: it is not
  listed, only counted in one line, "N order(s) the ended run sent or its
  log already retires: nothing to settle". The last line gives the count
  settled and says whether to approve with `-never-sent`. Running it again
  settles nothing twice. It refuses while the adapter runs, for a waiting
  input sent to another run, while the engine of `ENDED_LOG`'s run still
  runs (stop it first), with no input waiting for a log that is not the
  run that ended (the run the adapter's decisions last record: give
  `--journal` the log of the run the message names), with no input
  waiting and no decision that records its run (the message says so:
  which run ended, and which of its orders were never sent, cannot be
  proved, so nothing is settled; each sale stays attempted, so check IBKR
  for every order that run released, sell by hand any sale still needed,
  and approve without `-never-sent`), as root or as any user but the one
  that owns the adapter's files (as `retire`), and without your name and
  a reason. A damaged line in the decisions file refuses it naming the
  line; do not edit the file.

  **Which reports count.** The command checks the ended log and the
  lifecycle reports and fills recorded and still queued when it takes
  the outbox lock. It makes no IBKR query. A writer waiting behind the
  command records too late for this pass, even if the trade happened
  earlier. Each retry checks the evidence again. A matching report
  defeats a never-sent claim even for an earlier input whose marks
  were cleared. The command withdraws any such line for this log,
  preserves the decisions, marks, report and queued retirements for that
  order, and judges other orders separately. If the order has no hand-over
  mark, even after an interrupted settlement, `--sent` cannot resolve it.
  Leave the adapter stopped and have a person check IBKR and the saved
  records. Never add a mark by hand.

  The command takes three locks in order. It takes `PENDING_FILE.lock`
  exclusively and shares the instance's `engine.lock`, both without
  waiting. It then takes `PENDING_FILE.outbox.lock` exclusively, waiting
  for a writer to finish. It holds all three from the first queue read
  through classification, the final engine check, the decisions, the
  settlement file, the marks and the removal of queued retirements.
  It releases them in reverse order, including on refusal.

  The engine locks `engine.lock` in its state folder (the folder of its
  `-log`, `/var/lib/trend-investing/engines/<instance>/` on the server)
  for as long as it runs, even when it resumes into a newer log.
  `settle-ended-run` refuses while the engine holds the lock ("still runs")
  or if the file is missing or cannot be inspected or locked. It requires
  one regular file with exactly one hard link. It refuses a symbolic link,
  a second hard link, a FIFO (named pipe) or a folder without waiting.

  The command checks that the file it locked is still the one at
  `engine.lock` twice, immediately after taking the shared lock and again
  after reading the records and classifying the orders, just before it
  writes. If either check fails, the command creates no settlement and
  withdraws none. Existing `.never-sent` lines stay unchanged. Any that
  apply still count when supplied to `operator approve -never-sent`.
  A refusal that says the lock "changed, or is not a regular file with
  one link" means someone moved, linked or replaced the file in the
  engine's state folder: find out who before anything else. Confirm the
  engine is stopped, then check IBKR and sell by hand any sale still
  needed. Don't create a new `engine.lock`.

  **Never remove or replace `engine.lock`.** The checks cannot detect a
  replacement made before the command opens the file or after the last
  check, even while the command writes. An engine could still hold the
  old file. Neither approval nor the next engine start proves the file
  was never replaced.

  An [outbox lock failure](#who-runs-the-commands) also leaves every
  applicable line in force. Do not approve a fresh run until the cause
  and the evidence have been checked. A later write failure can leave
  some steps complete. Each file is replaced separately. Check the
  files before retrying, even if the error mentions a failed sync.

  The command writes the settlement file whole each time (a temporary file renamed
  over it), so a stop never leaves half a line. A file left with a torn
  last line (a write cut short, by a power loss under an earlier build) is
  repaired by running the command again: it drops that line, prints
  "dropped a torn last line", and writes the file whole from the adapter's
  records. Only a last line with no line end after it is torn: any other
  line it cannot read, a whole damaged last line included, refuses the
  command; do not edit the file. Each decision it records is written the
  same way, whole or not at all.

  `--sent` is only for an order IBKR actually shows, and it cannot be
  undone: it strikes off the order's queued retirement, so the engine is
  never told the order was not sent, and the engine keeps the sale as
  working. Check IBKR first (open orders, cancelled orders and trade
  history, for the order reference that is the client order ID) and run
  it only once you have found the order there.

  If you find an order it settled at IBKR (open, cancelled or traded), it
  was sent. If the order is marked `never-sent` or `at-broker`, keep the
  adapter stopped and mark it sent with
  `sudo -u ti-trader python3 adapter/ibkr/relay.py resolve PENDING_FILE CLIENT_ORDER_ID --sent --reason "what IBKR shows"`.
  Then run `settle-ended-run` again, which
  now refuses that order and withdraws its line (it prints "settlement
  withdrawn"); a line is never applied for an order marked sent. `--sent`
  marks the order `at-broker` first (the mark the adapter stops at on
  every start, removing any retirement of it still queued), then records
  your finding, strikes off any retirement of the order still queued, and
  marks it sent last; if it stops part way (it prints a refusal or an
  error), investigate the stop first. Once it is safe, repeat the same
  `--sent` to finish what the stop left. It records your finding only once.
  Then
  approve with `operator approve ... -never-sent PENDING_FILE.never-sent`
  (or without `-never-sent` when the command says no order is settled): the
  tool checks each line against the log by the engine's own retirement
  rule and the input that released the order, refuses the approval
  naming any line it does not bear out, and states each settled sale back
  to 98% not attempted, with one more of the incident's sales retired and
  the line carried as its evidence (`sale_settlements`). The engine checks
  the same lines against the log again before it starts, and the fresh run
  tries the sale again under the next attempt's client order ID. At the
  fresh run's start, settle the waiting input with `resolve --run-ended`
  as before; nothing of it is sent, and a retirement still queued of an
  order of it the adapter found at IBKR (`at-broker`) is struck off with
  it, so it never reaches the fresh run's engine.
- **A changed ordinary or batch copy chosen under a settled input's ID is not struck unseen.** When the
  next input the adapter would send is an ordinary outbox entry or a batch's
  adapter entry (not a stream entry), and its ID is the input of a line in
  `PENDING_FILE.run-ended`, it is struck off unsent only if it is that
  input, field for field, under every such line: the source is the adapter
  (`ibkr`), and the ID, type, schema version, event time and payload are
  equal as JSON, each value's type included (`false` is not `0`, `1` is not
  `1.0`, a missing field is not `null`). Otherwise the adapter stops for a
  person before anything is struck or sent: "outbox ... differs from
  .run-ended, kept unsent" ("What can go wrong" below). The same stop
  comes back each time that entry is next chosen, a restart included.
- **A fresh warm-up can repeat a settled session.** When the drain chooses
  a stream entry under the ID of a settled **input** in `PENDING_FILE.run-ended`,
  it compares the queued envelope with every input settled under that ID.
  Both must name `marketdata` as their source and the same supported event
  type and integer schema version from the data job's [table](../../adapter/marketdata/kinds.py).
  Otherwise the adapter stops with "outbox ... is no market-data copy,
  kept unsent".

  The adapter recomputes the hash of the queued envelope's payload in
  the key order it would send. If the payload cannot be encoded or its
  hash is missing, malformed or wrong, the adapter stops with "outbox ...
  fails its payload hash, kept unsent". It checks the verified hash and
  decoded payload against every settlement. It cannot recompute the
  original hash from the settled copy because storage sorts the keys.

  Five top-level fields may differ. Both envelopes must give nonempty
  text for `correlation_id`, `recorded_at`, `configuration_hash` and
  `strategy_version`, and an integer for `sequence` (a boolean fails).
  The rest must match as decoded JSON, including field names, value types,
  the entire payload and the stored `payload_hash`. A missing or malformed
  run or send field, a different settled hash or any other difference
  stops the adapter with "outbox ... differs from .run-ended, kept unsent".

  An unchanged repeat is struck off unsent even under a new configuration
  or rules version. A corrected close, a different instrument list or a
  new warm-up start that changes the adjustment base stops delivery.
  An encoder change that alters the payload bytes and hence the hash also
  stops delivery, even if the decoded payloads agree. Leave the entry
  queued for a person to investigate under
  [market-data recovery](market-data.md#what-happens-to-the-file).
- **An entry listed behind a settled input must match the whole listed copy.**
  When the drain chooses an entry whose ID appears in a settlement's
  `outbox` list, it compares the entry with the one copy listed under
  that ID anywhere in `PENDING_FILE.run-ended`. This includes the `run`
  field when present and every field of a stream envelope, even
  `correlation_id`, `sequence` and `recorded_at`. Field order can differ.
  A match is struck off unsent. A difference stops the adapter with
  "outbox ... differs from .run-ended (listed), kept unsent". The entry
  stays queued. Earlier work in the same drain stands.

  The comparison guarantees equality of decoded values only, including
  their types. It cannot establish that the recorded numbers are valid.
  In an otherwise matching non-margin payload, two `NaN` values compare
  equal, as do a listed `1e-400` (decoded as zero) and a queued `0.0`.
  The drain strikes the entry in both cases. This is a known limitation
  pending [#2296](https://github.com/richard-whittemore/TrendInvesting/issues/2296).
  It applies to outbox cleanup's settlement check too (below). Cleanup's
  separate commit check still compares the queued text exactly, so
  rounding cannot hide a difference from a commit.
  At startup the margin check still refuses a zero excess liquidity
  reading before the drain. A zero queued after startup can reach the
  comparison and stop there if the listed reading differs.

  The same settled-input and listed comparisons, with the same stop
  messages, also run in margin and urgent snapshot cleanup, at startup
  and at the top of each turn, before cleanup reads the engine log or
  drops anything. Cleanup judges every entry it would drop first. If
  `PENDING_FILE.run-ended` names any of them with other content, or holds
  an ID the engine would read changed, cleanup stops for a person and
  drops none of them, not even the ones that match. If all pass, cleanup
  still compares each entry with every commit under its ID in this run's
  verified log. The comparisons do not cover strikes of an earlier run's
  entire stream batch, retirement removal during an exchange, or staged-delivery
  discards. The separate settlement check before pending replay uses the ID
  alone. On a later turn cleanup leaves the pending ID to that check.

  If cleanup itself finds `PENDING_FILE.run-ended` malformed or unreadable,
  it also stops without dropping anything. These cleanup stops all end
  with a line beginning "Outbox cleanup stopped".
  The startup guard normally reads `.run-ended` first. A malformed record
  stops startup with a list of files to leave untouched. A permission error
  can stop startup without a warning to check IBKR. If an input was pending,
  check IBKR's open orders, executions and order history before restarting,
  even if the warning is absent.

- **A pending file stops startup cleanup.** Before releasing held order
  reports or connecting to IBKR, the adapter looks for queued
  [margin readings and extra full snapshot inputs](ibkr-adapter.md#the-margin-reading-during-the-day).
  If it finds any and cannot confirm the pending file is absent, it stops
  for a person. The file can hold an unrelated input, an exact copy,
  `null`, unreadable data or nothing at all. Cleanup removes nothing and
  replay does not begin. With no such queued entries, the usual replay
  checks apply. On later turns, cleanup keeps the pending ID for replay.
  Before removing other entries, cleanup compares each one that
  `PENDING_FILE.run-ended` names with that record (above), then checks
  every commit under each candidate ID in this run's verified log.
- **A changed input never replaces the one waiting for its reply.** If the
  adapter is asked to send an input under the ID of the one it is still
  waiting on, but with different content, it first finishes the original
  (asks for its reply and sends its orders once), then refuses the changed
  copy. The original is never overwritten on disk.

## Who runs the commands

Stop the adapter first. On the server, run the commands from
`/opt/trend-investing/adapter` as `ti-trader`, the user that owns the
adapter's files. All relay commands refuse root and other users without
changing any files.

All relay commands check the pending file's owner before taking the lock.
If no input is waiting, `retire` refuses and the other commands check the
lock file's owner, or the directory's owner if neither file exists.
In that case `settle-ended-run` also requires a regular `.handover.decisions`
file owned by the same user.
If the pending file or the lock is a link (even one pointing nowhere) or
a folder, the command refuses without changing anything: the adapter's
files are never links. It also refuses when the lock belongs to another
user than the pending file, or can't be opened. A command that reads the
pending input refuses if the file appeared, disappeared or was replaced
(even by a link to the same file) since the owner check. A command
also refuses if someone replaces an existing lock or the required
decisions file between the owner check and opening it. After taking
the lock, it checks that the lock path still names the file it locked.
If the lock disappeared or changed, the command releases it and refuses.
Keep the adapter stopped and check the adapter's folder. Never remove
the lock file.

**An outbox lock failure.** Every writer opens `PENDING_FILE.outbox.lock`
without following a symbolic link or waiting on a FIFO. The writer can
create an absent outbox lock and leave it in place even on refusal.
The lock must be a regular file with one hard link, distinct from the
pending lock the writer holds and, for ended-run settlement, the engine
lock. After taking the lock the writer
checks that the path still names the same single file. A change before
opening or after verification can escape detection. **Never remove or
replace any lock.** Leave the adapter stopped and all files intact. Have
the developer investigate the named path and failed step before retrying,
restarting or approving a fresh run. Check IBKR and the saved records.
Never bypass the lock or edit the queue.

- `settle-ended-run` creates or withdraws no settlement on this failure.
  `retire` stops before recording the retirement. A failure to take the
  lock for a set-aside copy stops `resolve --run-ended` before its new record.
- If `resolve --sent` cannot lock the queue to remove retirements, the
  `at-broker` mark and your sent finding stand. The retirements remain
  queued and the final sent mark is still due.
- If `resolve --run-ended` cannot lock the queue for the removal, the
  `.run-ended` record and any set-aside copies stand. The command prints
  the masked notices, leaves the entries queued and keeps the pending
  input. For a pending status report or fill, [stop for a person](#an-interrupted-report-settlement).
  For other inputs, after investigation repeat the same command with
  unchanged evidence. It checks the input and listed copies, repeats the
  notices and finishes without duplicating a line or copy.
- If the command says **“The strike did not run”** after a refusal
  reading the locked outbox, keep the adapter stopped and the files
  intact. Have the developer inspect the named entry and any change
  another writer made between reads. For a status report or fill,
  **do not retry**. Follow [An interrupted report settlement](#an-interrupted-report-settlement).
  For another input, a retry against the same over-limit entry refuses
  at the first read and changes nothing. Only after investigation can
  a retry following a transient read fault finish the settlement.

Every `resolve` decision, `resolve --run-ended`, `retire` and
`settle-ended-run` check the run record (`PENDING_FILE.run`) under the
pending lock whenever they read it. This includes `settle-ended-run`
when no input waits. The command refuses a symbolic link (even one
pointing nowhere), a FIFO (named pipe) or a folder without opening it.
The message names the path and says "is not a regular file" followed
by "(a link)", "(a FIFO)" or "(a folder)".

If a FIFO replaces a regular file between inspection and opening, the
command refuses without waiting or reading. A different device or inode
gives "the run record ... changed". Only if the FIFO reuses the inspected
inode on the same device does the message say "is not a regular file
(a FIFO or a device?)".

The commands also refuse an empty run ID, one made up entirely of
whitespace or one with leading or trailing whitespace. The `log` field
must be a bare file name. The commands refuse an empty name, `.`, `..`
or any name containing `/` or a NUL byte.
The commands never trim either field or treat a damaged record as missing.
A regular record for a different input cannot supply the run for a
decision. With an input waiting, `settle-ended-run` needs a matching
record. Once the input is cleared, it checks the ended run against the
recorded decisions.

Before settling a waiting input, `resolve --run-ended` checks the run ID
if the input's `.run` record names a log the command inspects. That
includes the fresh log, the earlier logs it searches for the input and
the log that stops the search. If the named log belongs to a different
run, the command refuses before it sets anything aside or writes a
settlement. A crash resume can copy the run to a new file, so the
original name need not appear in the chain. The command never extends
the search to find it.

A run-record refusal leaves the pending input and all records intact.
The command makes no mark, records no decision or settlement and neither
queues nor strikes an outbox entry. It may have created an empty
`PENDING_FILE.lock` before checking the run record. Leave that file in
place too.

When the adapter retires an order itself, it reads the run record before
queuing the retirement. If it cannot decode the record or the fields have
the wrong shape, it stops before queuing, recording a decision or marking
the order never sent. Only the owner commands apply the run ID and file
name checks above.

Each owner command that reads the pending input refuses it if any
object repeats a field, even inside the payload or with identical
values. The adapter's own start read keeps its rules ([IBKR
adapter](ibkr-adapter.md), "What can go wrong").
`resolve --run-ended` checks the pending input again before recording
the settlement. A replacement or a change to the input at this check
stops the command without changing anything.

`resolve --run-ended` reads only a pending file that is missing or holds
one input object. A file that is there but holds anything else (`null`,
an array, a string, a number, `true` or `false`) refuses with **“…
not an input object”**, even if an earlier settlement of that input set
entries aside. Only a missing file counts as an input already cleared.
With the file missing, the command prints the entries named as set aside
for that input and exits 0. If none are named it refuses with **“no input
awaits its reply”** and exits 1. Neither changes anything.
If a status report or fill still waits after the settlement was recorded,
`resolve --run-ended` refuses a repeat, changing nothing. **Stop for a
person** and follow
[An interrupted report settlement](#an-interrupted-report-settlement).
For other inputs a retry after a stop part way or **SettledNotCleared**
can finish settling the input, print any set-aside entries and exit 0.
A pending input whose `type` is there but is not
a string refuses with **“… has a type that is not a string”**, and an
input whose record of the run it was sent to names an empty run refuses
as one with no record of its run: the adapter would refuse either
settlement at every later start. A
pending file the command cannot read as JSON (cut short, not JSON, a
number with more digits than Python reads, or arrays nested too deeply)
refuses with **“… cannot be read as JSON: …”**, whether at the first
read or at either check before anything is written. A field stated twice
or a number that would read as zero keeps its own reason. Each of these
refusals names the pending file, prints one `refused:` line and changes
nothing. They say **“this command changed nothing”**, not that nothing
is settled: on a rerun after **SettledNotCleared** the input's settlement
is already recorded.

The command writes the settlement line exactly as it encoded it before
setting anything aside, and first reads that line back as the adapter
reads it. If the settlement cannot be encoded or read back because a
value in it is nested too deeply, the command refuses with **“this
command changed nothing: … too deeply nested to encode or read”**,
naming the file it would have written, and changes nothing. A settlement
line the adapter cannot read for its depth stops it with the line named,
never a traceback.

The command counts the outermost object or array as level 1. It allows
64 levels for the pending input, each entry from the initial outbox read
and each set-aside text a settlement quotes. A saved `.run-ended` line
can have 66 levels because it holds the input one level down and each
struck entry two. If any of these initial checks finds a value over
its limit, the command refuses before setting aside, recording, striking
or removing anything. It names
the location and omits the value. The messages are **“the pending
file … nests values more than 64 levels deep”**, **“… outbox element N
nests values more than 64 levels deep”**, **“… .run-ended line N nests
values more than 66 levels deep”** or **“… .run-ended line N names a
set-aside text nested more than 64 levels deep”**.

The same 64-level limit applies at two more points. Count each entry
as level 1, excluding the list that holds it. At either stop, leave the
adapter stopped and keep the files as they are.

- **Before copying**, the command checks every existing
  `.outbox.set-aside` entry under the outbox lock, even if the copy
  is already there. An entry over the limit or a file too deeply nested
  to read stops the command before any settlement write. It sets nothing
  aside, records nothing, strikes nothing and keeps the pending input.
  Earlier settlement lines and copies stand. With an input pending but
  nothing to copy, the command still checks the file before writing.
- **Before striking**, the command rereads the outbox under lock.
  Another writer may have changed it since the first read. After the
  usual structural checks, the command checks the depth of every entry,
  including those about to be removed. A failed file read, invalid JSON
  or an entry over the limit gives **“The strike did not run”**.
  If the first read found entries and the file is missing at the locked
  reread, the command reports a read failure. An outbox absent at both
  reads still counts as empty.
  The command names the file and, for a depth violation, the element
  in that snapshot. It says whether it recorded a new settlement line.
  The settlement and any copies stand. **The command removes no entries
  and leaves the pending input in place.** The refusal goes to standard error,
  followed by one masked notice per distinct entry text named in this
  input's settlement lines, in order of first appearance. An earlier
  line may be the only one that names an entry. The depth check does
  not compare identities again. A successful strike still removes
  entries by ID, leaving additions under distinct, untargeted IDs queued.

An earlier build could write a `.run-ended` line or quote a set-aside
text beyond these limits. The adapter reads the same lines at startup,
so either condition also stops startup after an upgrade. **Stop and ask
the owner** about the named file and line. Keep the adapter stopped and
all evidence intact. Do not edit or delete the line to get past the stop.

With an input pending, `resolve --run-ended` refuses without changing
anything if it cannot read an existing `.outbox.set-aside` file, even
when there is nothing new to set aside. A link there (dangling or not),
a FIFO or a folder is refused the same way, never read as an absent file.
When copying, the command inspects the file before waiting for the
outbox lock. It opens the file under lock without following links or
waiting on a pipe. After reading, it checks both the open file and the
path against the original inspection. It stops before any settlement write if
the file disappears or the opened file is no longer the same regular
file. Even if the device and inode match, a change in file size,
modification time or status change time also stops the command.
The lock protects only against writers that use it. A replacement after
the final check and before the write can go undetected. Keep the adapter
stopped and the files intact while the developer checks what changed.

If the initial outbox read cannot finish because of nesting, the command
refuses with **“… .outbox cannot be read as JSON: …”**. Before writing,
including on retries and reprints, it formats each set-aside notice and
checks that it encodes as UTF-8. On standard error, the command escapes
control characters and line breaks in the retirement ID and entry text
so each notice fits on one line. The saved text keeps its original bytes.
The masked notice must also encode
without replacement for both standard output and standard error, and
neither may be missing or closed (the refusal then says there is no
stdout, or no stderr, to print it to) or take no text ("stdout takes no
text"). When one stream is missing, the refusal prints on the other; when
both are, only the exit status 1 shows it.
If any check fails, **“… holds a
set-aside text that cannot be shown”** names the `.run-ended` line or
outbox element. For each of these refusals the command prints one
`refused:` line and exits 1. It says **“this command changed nothing”**
except when the `.run-ended` reader refuses a line with no input waiting.

The adapter checks all of `PENDING_FILE.run-ended` before resuming delivery.
`resolve --run-ended` checks it too, even on a rerun after the pending
input has cleared. Each outbox ID can appear only once in the file's
outbox lists and can never be a settled input's ID. When an input ID
appears on several lines, the whole input must match as JSON, including
each value's type. Field order can differ. The adapter reads every copy,
so conflicting reports could change which orders it treats as finished.

For the same input and run, each later line must add an outbox entry
or name the exact text of a set-aside entry that no earlier line for
that input has named under any run. Either alone is enough. For example,
when the waiting input is a session close, a new report from IBKR can
add a second line while a report on the first line is still queued.
The retry removes both reports and lists only the new one on the
second line. An unchanged retry adds no line. If the waiting input is
itself an IBKR report already settled on a line, the command refuses
even an unchanged retry. Older files can still hold more than one line
for a report (see rule 4 below).

**The waiting input's own outbox copy.** On the first settlement and
every retry that reaches the outbox, `resolve --run-ended` checks the
entry under the waiting input's ID before it writes anything about the
settlement. The copy can already be gone if the adapter or the command
stopped after removing it but before clearing the pending file.
Even then, the command refuses a pending decimal that would round when
read. A pending input with source `marketdata` must pass all the stream
checks below even when its queued copy is gone.
If the copy is there, the pending input's `source` determines what
the command must find.

- For `ibkr`, an ordinary or batch entry must state the same ID, event
  type, schema version, event time and payload as the pending input.
  Only account snapshots, broker snapshots, reconciliations and recorded
  or unavailable marks can carry a batch's `run`. It names the stream
  folder and need not equal the engine identity in `PENDING_FILE.run`.
- For `marketdata`, the pending envelope and any queued envelope must
  have exactly the stream fields and name the same event type and integer
  schema version from the [data job's table](../../adapter/marketdata/kinds.py).
  A fill or cancellation fails this check even if both copies say `marketdata`.
  Each must give the supported integer `envelope_version` and nonempty
  text for `correlation_id`, `strategy_version` and `configuration_hash`.
  Each `sequence` must be an integer from 1 through 2⁶⁴ − 1 (a boolean
  fails). Both `event_time` and `recorded_at` must be valid RFC 3339
  times with their zones and must not represent Go's zero instant
  (`0001-01-01T00:00:00Z`). Each payload must be a JSON object. Its
  `payload_hash` must match the SHA-256 of the compact payload in its
  original key order, written as 64 lowercase hexadecimal digits.
  Only the top-level `sequence` and `recorded_at` can differ because the
  adapter replaces them when it sends the input. Every other field,
  including the payload hash, must match. The fresh warm-up exception
  applies only when draining the outbox.
- A missing or unrecognised source cannot identify a queued copy.

Field order can differ outside the hashed payload. Each compared field
must be present on both sides and match as JSON, type for type. A missing field differs from
`null`, and `true`, `1` and `1.0` are distinct. Every number in the copy
must be finite and within floating-point range, even in a field replaced
at send time. The command checks the original number text in both the
pending file and the queued copy. It refuses a decimal that would round
to a different value when read, even if both would then look the same
(for example, `0.0049999999999999999999` and `0.005`).
A malformed retirement under the waiting ID always stops
the command, even with `--set-aside-malformed`. The retirement type or
an ID starting with `order-retired:` triggers that check for either source.
On any conflict, keep the adapter stopped and preserve the files for
comparison with the engine's logs.

If the final check just before removal finds a change or cannot read the
file, the command reports **“input … is settled”** even though it exits
with a refusal. The settlement stands in `PENDING_FILE.run-ended` and its
entries have been struck from the outbox. The command leaves the pending
file in place. In this case and on success, the command prints one notice
on standard output per distinct set-aside text for the pending input,
in order of first appearance. A reprint after the pending input clears
uses the same order and prints each distinct text once.
With **“The strike did not run”**, the command removes no entries and
the notices go to standard error instead.

The command can stop after recording the settlement but before striking the entries.
For a status report or fill, the command refuses a repeat and leaves
the queued copies and pending file intact. Stop for a person and follow
[An interrupted report settlement](#an-interrupted-report-settlement).
For other inputs, after investigation, a retry that passes the checks
records nothing new for those entries and
strikes any listed in the settlement that are still queued. It strikes
the waiting input and any eligible malformed retirement as the first run does,
so the fresh run starts from the same outbox as after an uninterrupted
settlement. The waiting input and each listed entry must match the
settlement as JSON, including each value's type. Field order can differ.
An ID alone is insufficient. If one differs, the retry
refuses with **“does not match the settlement record”** and changes
nothing. A listed entry changed so that it is no longer a well-formed
retirement (a wrong schema version, say) can be refused earlier, as a
malformed retirement, with that check's own message. After any of these refusals, leave the adapter
stopped, keep the files intact and check the pending input and outbox
against the settlement and the engine's logs before starting.

The adapter must be able to read both `.handover` and `.handover.decisions`
at startup. It can replace read-only files in its writable directory, but
if it cannot read either record it stops. Never edit or delete the records
to get past a stop.

### An interrupted report settlement

**“line N of .run-ended already settles input …”** means the settlement
was recorded but the report still awaits its reply. At startup this
message concerns an earlier run. `resolve --run-ended` refuses a repeat
for **any** run, changing nothing. It checks before looking up the run,
setting anything aside, recording another line, removing queued copies
or clearing the pending file. This preserves the pending fill for
inspection even if its outbox copy is gone. The original command
already created the lock file. As with other commands, taking the
lock can create that file if it is missing.

**Keep the adapter stopped.** Do not repeat the command. Preserve the
pending file, outbox, `.run-ended`, the rest of the adapter's folder and
the engine's logs. Call the supervisor or owner to compare the files
with the engine's logs and IBKR's orders and executions and
[reconcile the account by hand](../runbooks/reconciliation.md).
There is no procedure built yet to clear this stop.

The pending ID must match the **input** of a settlement line. An ID
listed only in its outbox does not count. Either copy can identify a
status report (`execution.order.lifecycle`) or fill (`execution.fill`).
The message counts blank lines and points to the line naming set-aside
entries if there is one. It shows generated report IDs in full and masks
account numbers in other IDs.

**“line N of .run-ended or the input awaiting its reply … has an ID the
engine would read changed”** (or **“the input awaiting its reply … has an
ID the engine would read changed”**) stops the start, and refuses
`resolve --run-ended`, the same way; the command's refusal says "this
command changed nothing" in place of the start's wording. The engine reads
a damaged character (a lone surrogate) as the replacement character `�`,
so two IDs that differ in the files could name one input there, and the
adapter cannot tell which report a line settles. This early stop happens
when the pending input is a status report or fill whose ID is damaged,
whatever `.run-ended` holds (even when it is missing or empty), or when
`.run-ended` holds a line that could settle the pending input as a status
report or fill (either copy is one) and that line's ID or the pending ID
is damaged. Every such line is checked, including lines after the one
that settles the input. Any other damaged ID, in another line of
`.run-ended` or in a pending input that is not a report, is refused later
instead, when the start replays the pending input: after the book check
and after IBKR is contacted, but before that input is sent again.

`resolve --run-ended` refuses a little more, changing nothing. It checks
the pending input's ID before comparing it with the ID you typed, report
or not: a damaged pending ID could match another ID in the engine, so it
is refused as damaged, never as a mismatch. A pending input with no ID,
an empty one or one that is not text is refused as **“has no usable ID:
its ID is missing or unreadable”**. The command also refuses **“line N
of .run-ended has an ID the engine would read changed”** when any line's
input ID, or any ID listed in its outbox, is damaged, because the
command compares those IDs to decide what is already settled. It checks
this even when the pending input is already cleared, before it reprints
what the input's settlements set aside. It refuses **“… outbox element
N has an ID the engine would read changed”** when an entry still queued
in the outbox has a damaged ID, because that ID would be compared and
could be written into the new settlement. When the pending ID and the
one you typed simply differ, the refusal shows both. A generated status
report or fill ID is shown in full as it is. Any other ID is quoted, with
line breaks escaped, account numbers masked and a long ID cut short.

A `.run` record that states a field twice also stops the start early, but
only when `.run-ended` holds a line settling the pending input as a status
report or fill and the running engine log has not recorded that input:
only then does the early check read `.run`. Otherwise the replay reads it
when it needs the run the input was sent to, and refuses it there, before
the input is sent again. Either way, which run it names is not certain.
Treat all of these as above: keep the adapter stopped, preserve the files
and have a person reconcile by hand.

At startup the early check comes after the adapter has connected to
the engine and checked the saved inputs.
It stops before creating or replacing `.basis`, resuming delivery,
cleaning the outbox, opening the report journal or contacting IBKR.
It records, strikes and sends nothing. As with other stops for a person,
it can create the lock file and end an open incomplete-read episode.

### A retry for a report: what a settlement may write

The refusal in rule 3 covers every retry of a recorded report settlement
while the input still waits. The command also checks the waiting input's
own copy as described in [Who runs the commands](#who-runs-the-commands).
The full design below is pending (ADR 0025, note of 2026-12-31).
These rules leave orders, sizes, amounts and settings unchanged.
A *report* here is IBKR's word on
an order as the adapter records it: a status report
(`execution.order.lifecycle`) or a fill (`execution.fill`).

1. **How a report is known.** A report has two names, each with one use.
   Its input ID (`id`) names the report itself. Its client order ID
   (`client_order_id`: `tw-` then letters, digits and hyphens, the engine's
   name for the order) names the order it is on; every status report and
   every fill carries one. The settlement never tells a report's order by
   IBKR's order number (`order:<client>:<number>` in a status report's
   `order_id`), because a fill does not carry it; but the adapter's report
   journal keeps each order's latest status by that number, so its form is
   checked too. A report is refused if its client order ID is missing, not
   text, empty, has a space at either end or is not of that form, or, for a
   status report, if its `order_id` is not of that form or its number is 0
   or less, or above 2147483647 (the adapter sends order IDs 1 to
   2147483647). `resolve --run-ended` refuses such a report
   wherever it finds one (the pending file, the outbox or `.run-ended`),
   and a start stops on one in `.run-ended`.
2. **Every queued copy must match what it is a copy of.** Before writing
   anything, the first settlement and every retry compare each outbox entry
   under the ID of the waiting input, of an input in `.run-ended`, or of an
   entry a settlement lists, with the input or listed entry it is a copy of.
   Under an input's ID the
   comparison is the drain's (above): the source, ID, type, schema version,
   event time and payload equal as JSON, each value's type included, and a
   market-data copy by the warm-up rule. Under a listed ID it is the whole
   entry. Any difference refuses, with nothing set aside, recorded, struck
   or cleared. Today the command checks the waiting input's own copy
   more strictly for streams, allowing only the two send-time differences.
   A retry of an already settled report stops before this check.
   An entry under another settlement's ID is left for the drain to stop on.
3. **A retry for a report adds nothing.** Once `.run-ended` holds a line for
   the waiting input and that input is a report, a retry writes no new line.
   A retry that would list a new entry or name a new set-aside text
   refuses, changing nothing. **Today the command goes further and
   refuses even when there is nothing to add.** Finishing the settlement
   is not built yet. Under the design, after rule 2's check, the command
   could strike the waiting input's copy, the entries that line lists and
   each queued entry whose exact text that line names as set aside, then
   clear the pending file. Retries for other inputs are unchanged.
4. **A report is settled on one line only.** If `.run-ended` holds one
   report's input ID as the input of more than one line, the file itself is
   refused wherever it is read. Every start stops before any status is
   taken from it or anything is sent, with no command run, and every relay
   command that reads it refuses, changing nothing. The check is in the
   adapter's reading of the file, not in a command, because every start
   reads the file, and a repeated line replays the report's older status
   after a later one: an order cancelled at IBKR would read as still
   working. Rule 3 means no build that has it writes such a file, but an
   earlier build may have, and an earlier build also accepts a line rule 1
   refuses. So before each build that adds rule 1's or rule 4's check to the
   `.run-ended` reader is installed, the server's `.run-ended` files are
   read, read-only, for a repeat and for any report rule 1 refuses; if one
   holds either, the install waits for the owner. If rules 1 and 4 come in
   different builds, the files are read again before the later one. Until
   rule 4's check is installed, no start or command reports such a repeat
   already in a file, and each start replays it. Whether the files should
   also be read earlier than the first such build is an open point, not
   decided.

**If a report settlement stops part way, stop for a person.** Once the
line is recorded and the report still waits, the command refuses a
repeat, changing nothing. Do not rerun it or start the adapter. Stop
the adapter if running. Follow
[An interrupted report settlement](#an-interrupted-report-settlement)
and [reconcile the account by hand](../runbooks/reconciliation.md).
Keep the files as step 2 below says. Read the client order ID
(`client_order_id` in the payload) in a copy of the pending file, check
IBKR for it as step 4 below says, and give the developer what IBKR shows
and when the command first stopped.

**What to do when it refuses** (rules 1 to 4, or a start that stops on them):

1. Leave the adapter stopped. Do not run the command again in the hope it
   passes, and do not start the adapter to get past it.
2. Keep every file in the adapter's folder as it is, among them the pending
   file and its `.run`, `.run-ended`, `.outbox`, `.outbox.set-aside`,
   `.refused`, `.held`, `.never-sent`, `.handover` and `.handover.decisions`
   files, and the engine's logs. They are the evidence
   of what happened (AGENTS.md rule 6). Never edit, empty, delete, move or
   restore any of them to make a command pass. Copying one elsewhere to
   read it is fine.
3. Keep the message: the `refused:` line the command printed, or the stop
   in the adapter's systemd journal (`journalctl -u` the adapter's unit).
   It names the file, the input or entry ID and the field or line at fault.
4. Find the order: read the client order ID (`client_order_id` in the
   payload) in a copy of the entry the message names; for a rule 4 refusal,
   that is the input on the lines at fault. Check IBKR for it: open orders,
   today's executions and order history, by that ID (the order's
   `orderRef`); if the entry has none, or the one it has is not of the form
   rule 1 gives, check every open order and today's executions for the
   account. Write down what IBKR shows. Place nothing and cancel nothing by
   hand to make the files agree.
5. Give the developer the message, what IBKR shows and when the stop came.
   No command gets past these refusals: the developer compares the copies
   with the engine's logs and IBKR, and the owner decides the way forward.

## Why

A real order can be decided once and must be sent once. Sending it twice
doubles the position; not sending it at all leaves the account off its
target without anyone knowing. The engine cannot tell whether a reply
reached the adapter, so it never resends on its own (ADR 0027 §6). The
adapter is the only side that knows what it received, so the adapter asks.
Because the answer always comes from the log, it is the same answer before
and after a crash.

## The rules and their sources

- ADR 0027 §4: journal-before-send. Durable means *possibly* sent.
- ADR 0027 §6: a restart rebuilds the run from the log and sends nothing by
  itself. The amendment "Re-delivery on request" records that the adapter
  asks for a reply by sending its input again.
- ADR 0026 point 2: every order carries a client order ID derived from the
  decision, which is what lets IBKR and reconciliation recognise it.
- ADR 0019: an order IBKR holds that the log does not explain is a
  reconciliation difference, which is why the adapter checks IBKR before
  sending anything a second time.

## The tests

- `cmd/engine`, `TestAnInputSentAgainIsAnsweredWithItsCommittedReply`: the
  same input sent twice gets the same reply, byte for byte, and the log holds
  one order.
- `cmd/engine`, `TestAnotherInputUnderACommittedIDIsRefused`: a different
  input under a used ID is refused and nothing is recorded.
- `cmd/engine`, `TestAResumedEngineServesACommittedButUnsentOrderAgain`: the
  engine stops after recording an order the adapter never received; resumed
  from its log, it hands over the same reply, the order included, and the new
  log holds no second order.
- `adapter/ibkr/tests/test_relay.py`: the adapter asks again after a crash
  and sends the order once; it never sends an order twice when the reply comes
  twice; it skips an order IBKR shows open or executed; after its own restart
  it asks for the pending input before the next one; it never sends a dry-run
  order.
  - `OwnerCommandTests` checks that only the file owner can settle or
    acknowledge and that a refusal leaves even the lock file unchanged.
  - `test_an_order_handed_over_before_a_crash_is_never_sent_again`: the
    adapter stops mid-send; by its restart the order has filled, so only its
    execution shows it, and it is not sent again.
  - `test_broker_confirmation_marks_an_unmarked_order_sent_before_the_next_order`,
    `test_broker_confirmation_marks_a_handing_over_order_sent_before_the_next_order`
    and `test_broker_confirmation_prevents_a_resend_after_a_later_order_stops_the_relay`
    cover an unmarked order, an interrupted hand-over and a resend permission.
    IBKR shows the first order open. The adapter records "sent" on disk
    before the second order stops it. Even after the first order disappears
    from both lists, the restarted adapter skips it and stops at the second.
  - `test_a_handover_the_broker_does_not_show_stops_the_relay_rather_than_resend`:
    the adapter stops mid-send and IBKR shows nothing; the restarted adapter
    refuses to go on, every time, and the order is sent once only.
  - `test_a_handover_record_with_an_unknown_mark_stops_the_relay_and_sends_nothing`:
    a hand-edited mark such as `"Sent"` stops the adapter; the order is not
    sent again.
  - `test_resolving_a_handover_as_sent_lets_the_relay_go_on_without_sending_it`
    and `test_resolving_a_same_session_handover_for_resend_sends_it_once_more`:
    the resolve command's two decisions; a resend goes out at the original
    limit.
  - `test_a_resend_is_refused_unless_the_order_was_committed_in_todays_session`
    and `test_resolving_an_order_the_record_does_not_hold_is_refused`: the
    command changes nothing for an earlier session's order, an unknown client
    order ID, an unknown decision or an empty reason.
  - `test_an_order_marked_sent_cannot_be_resolved` checks that neither
    decision can undo a "sent" mark. The mark stands whether the adapter
    handed the order over or found it at IBKR.
  - `test_a_resend_permission_expires_with_its_day_and_stops_for_another_check`:
    an adapter started the day after a resend was allowed sends nothing and
    stops, and the order can then only be marked sent.
  - `test_a_resend_permission_can_be_withdrawn_by_marking_the_order_sent`:
    an owner who allowed a resend and then found the order at IBKR marks it
    sent; a second resend is refused, both decisions are kept, and nothing is
    sent again.
  - `test_a_resend_mark_is_read_only_in_the_shape_resolve_writes`: a resend
    date in any form but `YYYY-MM-DD` (such as `20261016` or a week date)
    stops the adapter, whatever the Python version reads as a date.
  - `test_resolve_is_refused_while_an_adapter_holds_the_pending_file`,
    `test_an_adapter_cannot_start_while_resolve_or_another_adapter_holds_the_pending_file`
    and `test_each_relay_holds_its_own_lock_and_a_closed_relay_never_edits_or_sends`:
    the adapter and the command never edit the record at the same time, and
    a stopped relay edits and sends nothing.
  - `test_a_relay_closed_during_the_broker_read_neither_marks_nor_sends_an_open_order`
    shows that closing during the read leaves the hand-over mark unchanged and sends nothing.
  - `test_a_relay_closed_before_the_engine_is_asked_neither_connects_nor_asks`,
    `test_a_connection_opened_while_the_relay_was_being_closed_is_closed_and_never_asked`
    and `test_a_relay_closed_while_the_engine_is_asked_does_not_reconnect`:
    a stopped relay leaves no connection to the engine open, so the next
    adapter can connect, and the input stays saved for it to ask again.
  - `test_a_relay_closed_by_a_send_that_handed_nothing_over_records_nothing_and_still_raises_it`:
    a stopped relay does not write down that nothing was handed over, but
    the stop still names the order, which stays marked "about to send".
  - `test_close_from_another_thread_waits_for_the_record_being_cleared`,
    `test_close_gives_up_after_its_timeout_while_the_sender_runs_and_works_once_it_returns`
    and their neighbours: stopping the adapter from another thread waits for
    the order or record edit in flight (at most `close_timeout`, 60 seconds
    by default), then raises `RelayCloseTimeout` and leaves the adapter
    running and holding the file, so a supervisor sees a stuck sender
    instead of a hang.
  - `test_an_order_the_mapper_cannot_shape_leaves_no_mark_and_is_sent_after_a_restart`:
    an order whose broker request cannot be built never reached IBKR, so it
    leaves no "about to send" record and is sent once after a restart.
  - `test_a_never_sent_order_ibkr_shows_open_or_executed_stops_for_a_person`,
    `test_never_sent_is_refused_for_any_order_but_the_one_the_relay_is_refusing`
    and `test_never_sent_is_refused_when_the_relay_recorded_no_refusal_for_the_waiting_input`:
    a never-sent settlement names only the order the adapter is refusing,
    and is honoured only while IBKR shows nothing under its tag.
  - `RetireTests` in `adapter/ibkr/tests/test_relay.py`:
    `test_an_order_whose_session_is_over_is_retired_by_the_relay_which_goes_on`,
    `test_a_retired_order_is_never_sent_when_its_input_is_asked_for_again`
    (a stop before the mark, or after it before the input is cleared, sends
    nothing and records the retirement once),
    `test_an_order_whose_session_is_over_that_ibkr_shows_is_never_retired`,
    `test_a_retirement_recorded_with_no_input_is_never_queued_for_an_order_ibkr_shows`,
    `test_a_retirement_recorded_with_no_input_is_finished_only_while_the_relay_holds_the_lock`,
    `test_a_retirement_recorded_with_no_input_that_is_not_as_the_relay_writes_one_stops_the_relay`,
    `test_a_retirement_recorded_with_no_input_is_queued_once_across_a_stop`,
    `test_a_retirement_already_queued_is_struck_off_for_an_order_ibkr_shows`,
    `test_an_order_ibkr_can_never_accept_stops_the_relay_for_the_owner` and
    the retire command's tests; `adapter/ibkr/tests/test_paper.py`,
    `test_a_release_left_waiting_past_its_session_is_retired_and_never_sent`.
  - `adapter/ibkr/tests/test_loop.py`,
    `test_an_earlier_runs_uncommitted_input_stops_a_fresh_run_for_a_person_and_is_never_sent_to_it`
    and `test_an_earlier_runs_committed_reply_with_an_unsent_order_stops_naming_it_and_settles_without_sending`:
    a fresh run is never sent an earlier run's waiting input, and never sends
    an order the earlier run released; the adapter stops naming them, and
    after `resolve --run-ended` nothing of them is sent.
    `test_a_pending_input_a_settlement_names_is_never_replayed_to_the_run_now_running`
    checks the stop at start and after a held start, including an ID listed
    only in a settlement's outbox and a damaged refusal record.
    `test_an_interrupted_settlement_under_a_fresh_run_still_stops_as_an_earlier_runs_input`
    checks that a session close still takes the ordinary earlier-run stop.
    `adapter/ibkr/tests/test_settled_report_start.py` checks that the
    command refuses a repeat without changing the files and that an
    earlier run's interrupted report settlement stops startup before
    the book check or IBKR contact.
    `test_run_ended_is_refused_for_an_input_of_the_current_run` and
    `test_after_an_earlier_runs_input_is_settled_the_fresh_runs_own_first_input_goes_through`:
    the settlement is refused for the running run's own input, and once it
    is made the fresh run's own inputs go through.
    `test_run_ended_settles_each_report_on_an_earlier_runs_order_so_none_drains_into_the_fresh_run`
    and `test_an_outbox_entry_recorded_at_a_settlement_is_never_sent_even_if_the_strike_was_cut_short`:
    every input waiting behind the settled one is settled with it and never
    sent to the fresh run.
    `adapter/ibkr/tests/test_relay_waiting_copy.py` checks the owner's
    command on first settlement and after an interrupted strike. A matching
    or absent copy permits settlement. A conflict leaves the files and
    their inodes unchanged, including with the set-aside flag.
    `test_a_changed_copy_under_a_settled_input_id_stops_the_adapter_and_is_neither_struck_nor_sent`
    and `test_an_exact_copy_under_a_settled_input_id_is_struck_unsent`:
    the next ordinary or batch entry chosen under a settled input's ID is
    struck unsent only when it is that input under every line settling it;
    any other content stops the adapter with nothing struck, settled,
    recorded or sent, and again after a restart.
    `test_a_changed_copy_of_an_entry_a_settlement_lists_stops_the_adapter`
    checks whole listed copies, including stream envelopes, later lines
    and the second entry on a line. It also checks that an unsafe ID stops
    even an exact match, earlier strikes stand and the pending warning fits
    on the failed-unit page.
    `test_settlement_never_exempts_an_entry_or_an_interrupted_pending_copy`
    (`adapter/ibkr/tests/test_outbox_guard.py`) checks a changed snapshot
    on the first turn and distinguishes a zero present at startup from
    one queued while running.
    `test_two_unapproved_starts_are_two_runs_and_the_first_ones_input_stops_the_second`
    and `test_an_approved_fresh_run_resumed_after_a_crash_takes_its_own_input_awaiting_its_reply`:
    a run with no Run approval still has an identity of its own, and a
    resumed run, approved or not, is asked for its own input again.
    `test_a_crash_resume_keeps_the_saved_batch_and_delivers_the_rest_of_it_once`
    and `test_a_crash_resume_after_every_input_was_committed_sends_nothing_again`
    (`adapter/ibkr/tests/test_delivery.py`): a crash resume under a new
    `TI_RUN` keeps the day's market-data batch and its stream folder (found
    by the run's identity, [market data](market-data.md), "A crash
    resume"), so what the crashed run committed is never sent again and the
    rest goes once; `test_a_fresh_run_drops_the_earlier_runs_batch_and_needs_its_own_warm_up_folder`:
    a fresh run never takes the earlier run's batch or folder.
  - `adapter/ibkr/tests/test_loop.py`,
    `test_settle_ended_run_records_each_order_the_ended_run_released_and_the_adapter_never_sent`:
    the ended run's unsent order is settled once, with its evidence, in the
    line `operator approve -never-sent` reads (`cmd/operator`,
    `TestTheAdaptersSettlementLineIsOneTheApprovalReads`), marked never
    sent, and never sent by the fresh run;
    `test_settle_ended_run_never_settles_an_order_the_adapter_may_have_sent`,
    `test_settle_ended_run_names_the_order_the_adapter_recorded_it_refused`,
    `test_settle_ended_run_never_settles_an_order_the_ended_log_shows_retired_or_reported`,
    `test_settle_ended_run_never_settles_an_order_the_relay_found_at_ibkr`,
    `test_a_stop_after_any_write_of_the_at_broker_record_leaves_the_order_refused_by_settle_ended_run`,
    `test_marking_sent_an_order_stopped_at_the_broker_strikes_any_retirement_of_it_still_queued`,
    `test_settle_ended_run_never_settles_a_client_order_id_released_twice_or_decided_in_another_run`,
    `test_settle_ended_run_prints_only_the_orders_the_owner_must_act_on_and_counts_the_sent_ones`,
    `test_settle_ended_run_with_no_input_waiting_is_refused_for_a_log_that_is_not_the_run_that_ended`,
    `test_settle_ended_run_is_refused_while_the_ended_runs_engine_still_holds_its_instance_lock`
    (`cmd/engine`,
    `TestTheEngineHoldsItsInstanceLockWhileItRunsWhateverLogItWrites`,
    `TestTheEngineRefusesToStartWhileItsInstanceLockIsHeld` and
    `TestAnInstanceLockTheFilesystemCannotTakeRefusesTheStartAndLeavesNoLog`),
    `test_settle_ended_run_never_settles_on_a_decision_recorded_with_no_input_or_no_run`,
    `test_settle_ended_run_refuses_an_order_whose_last_decision_records_a_malformed_run`,
    `test_settle_ended_run_with_no_input_waiting_refuses_damaged_decisions_naming_the_line`,
    `test_marking_sent_a_never_sent_order_records_the_decision_before_it_strikes_any_queued_retirement`,
    `test_marking_sent_a_never_sent_order_stopped_after_any_step_delivers_no_retirement_on_restart`,
    `test_run_ended_strikes_a_queued_retirement_of_an_order_the_relay_found_at_ibkr`,
    `test_run_ended_strikes_a_queued_retirement_of_any_order_an_earlier_run_of_the_chain_released`,
    `test_run_ended_reads_no_log_older_than_the_bounded_walk_and_refuses_a_missing_log_the_walk_reads`,
    `test_run_ended_keeps_a_queued_retirement_of_an_order_the_fresh_run_released_and_it_is_delivered`,
    `test_an_order_marked_at_the_broker_is_never_read_as_settled_never_sent_whatever_its_last_decision_says`,
    `test_a_newline_terminated_damaged_settlement_line_is_refused_never_dropped_as_torn`,
    `test_a_decision_cut_short_mid_write_leaves_the_decisions_readable_and_settle_ended_run_runs_again`,
    `test_settle_ended_run_is_refused_for_a_log_that_is_not_the_run_the_input_was_sent_to`,
    `test_settle_ended_run_is_refused_as_root_or_any_user_but_the_owner_of_the_adapters_files`
    and `test_settle_ended_run_is_refused_without_a_person_and_a_reason_and_while_the_adapter_runs`:
    an order that may have reached IBKR, or that the log already ends, is
    never settled, and the command changes nothing when refused;
    `test_settle_ended_run_settles_a_never_sent_sale_an_earlier_input_of_the_run_released`:
    every input of the run is covered;
    `test_settle_ended_run_strikes_every_retirement_queued_for_the_ended_run`:
    no queued retirement reaches the fresh run;
    `test_settle_ended_run_repairs_a_torn_last_line`: the file is written
    whole and a torn tail repaired;
    `test_a_settled_order_found_at_ibkr_is_marked_sent_and_its_settlement_withdrawn`:
    marking it sent withdraws its line. `adapter/ibkr/tests/test_relay.py`,
    `test_a_never_sent_order_ibkr_shows_open_or_executed_stops_for_a_person`
    and `test_a_retired_order_ibkr_shows_is_marked_at_broker_and_its_queued_retirement_struck_off`:
    the relay records the order `at-broker` before it stops;
    `test_a_damaged_decision_line_stops_the_relay_as_an_invalid_record_naming_it`:
    a damaged decisions line stops the relay naming it.
    `adapter/ibkr/tests/test_loop.py`,
    `test_a_queued_retirement_is_checked_at_ibkr_before_it_is_sent`,
    `test_an_urgent_named_retirement_queued_in_the_drain_of_its_extra_snapshot_is_checked_at_ibkr`,
    `test_an_urgent_named_retirement_left_queued_outlives_the_extra_snapshots_clean_up`,
    `test_a_queued_retirement_stopped_part_way_through_its_check_is_never_sent`,
    `test_a_queued_retirement_found_at_ibkr_stops_at_every_start_until_sent`,
    `test_a_queued_retirement_found_at_ibkr_is_settled_by_sent_with_no_input_waiting`
    and `test_a_queued_retirement_found_at_ibkr_stops_again_after_sent_stopped_part_way`:
    a queued retirement IBKR shows is kept, unsent, and the adapter stops at
    it at every start until `--sent`;
    `test_a_queued_retirement_waits_until_ibkr_can_be_read_on_a_reconciled_link`,
    `test_a_queued_retirement_whose_ibkr_read_is_cut_off_is_held_and_counted`,
    `test_a_queued_retirement_whose_ibkr_read_fails_stops_with_it_kept`
    and `test_a_queued_retirement_the_relay_cannot_name_stops_before_it_is_sent`:
    it is never sent on a read not made in full on a reconciled link, nor
    when the relay cannot match it to one order;
    `test_a_pending_retirement_is_asked_for_again_byte_for_byte` and
    `test_a_report_on_an_order_whose_retirement_was_delivered_reaches_the_engine_and_stops_the_adapter`
    pin the stated limit and the adapter's side of the engine's backstop.
    `adapter/ibkr/tests/test_relay.py`,
    `test_check_queued_retirement_follows_the_closed_table_on_the_last_decision_and_the_mark`:
    the relay's own record is matched before IBKR is read.
    `cmd/operator`, `TestTheApprovalReadsTheAdaptersSettlementOfANeverSentSale`,
    and `internal/restart`,
    `TestASaleTheAdapterNeverSentIsNotAttemptedOnceSettled`,
    `TestASaleTheAdapterSentStaysAttempted`,
    `TestASettlementThatDoesNotMatchTheLogIsRefused` and
    `TestTheEngineChecksTheApprovalsSettlements`: the approval states a
    settled sale not attempted, a sale that was sent stays attempted, and a
    settlement the log does not bear out is refused, by the operator tool
    and the engine alike; `cmd/engine`,
    `TestAFreshRunApprovedAfterASettledNeverSentSaleSellsUnderTheNextAttemptsID`:
    the fresh run sells under the next attempt's client order ID.
  - `test_a_changed_retry_under_a_pending_id_is_refused_and_the_original_settled`:
    a changed copy under the waiting input's ID is refused; the original's
    reply is asked for and its order sent once.
- `adapter/ibkr/tests/test_scenarios.py`, `ReplyLostTests`, with the real
  engine and adapter: the engine commits Monday's close and the socket closes
  before the adapter reads a byte of the reply; the engine is then killed and
  resumed from its log, and the adapter started again. Started the same
  morning, it asks again and hands the order to IBKR once, and a further
  start sends nothing more (`test_5a_...`; `test_5c_...` the same with the
  engine that lost the reply still running); started the next morning, the
  order keeps its original recorded date, so it is retired `session over`
  and never sent (`test_5b_...`).

## What can go wrong, and what the program does then

The adapter's pending file, hand-over and outbox are in the [glossary](glossary.md).

Every line the `relay.py` recovery commands print (`resolve`, `retire`, `settle-ended-run`, `acknowledge-late-fill` and `acknowledge-correction`, their refusals included) shows account numbers masked as `<account>`, so a printout can be pasted into a ticket or chat (ADR 0028); the files they write keep the full evidence.

| What you see | What the program does | What you do |
| --- | --- | --- |
| The adapter stops at start with "line N of .run-ended already settles input …" | An earlier run's report still waits after its settlement was recorded. `resolve --run-ended` refuses a repeat, changing nothing. | Stop for a person. Keep the adapter stopped and the files intact. Follow [An interrupted report settlement](#an-interrupted-report-settlement). |
| `resolve --run-ended` prints "refused: line N of .run-ended already settles input …" and "this command changed nothing" | The pending status report or fill already has a settlement line. The command leaves the pending file, outbox and settlement intact. | Do not run the command again or start the adapter. Call the supervisor or owner to [reconcile the account by hand](../runbooks/reconciliation.md). |
| The adapter stops at start, or `resolve --run-ended` prints "refused: …", with "… has an ID the engine would read changed" | The pending status report or fill, or a `.run-ended` line that could settle it, has a damaged ID (a lone surrogate), so which report the line settles cannot be known. The command also refuses a damaged pending ID of any input, a damaged input or outbox ID on any `.run-ended` line (even once the input is cleared) and a damaged ID queued in the outbox. The start records, strikes and sends nothing and does not contact IBKR; the command changes nothing. | Stop for a person. Keep the adapter stopped, do not run the command again and keep the files intact. Follow [An interrupted report settlement](#an-interrupted-report-settlement). |
| The adapter stops (at startup or while running) or `resolve --run-ended` refuses, naming `.run-ended` and one or two line numbers | An outbox ID occurs twice or also names a settled input, one ID names different inputs, or a repeat for the same input and run adds no new outbox entry or set-aside text. The message counts blank lines. Delivery stays paused and the command leaves the evidence intact. | Leave the adapter stopped. Keep the files as they are. Check IBKR's open orders, executions and order history for the orders involved. Give the developer the message and the line numbers. |
| The adapter stops with "input ... is in .run-ended: replay stopped." | A settlement names the ID awaiting the current run's reply, either as its input or in its list of outbox entries. At startup or on a later drain, the adapter stops before asking for that reply again and leaves the input pending. | Check IBKR's open orders, executions and order history first. Leave the adapter stopped, edit nothing and give the message to the developer. Do not run `resolve --run-ended` for this [stop](ibkr-adapter.md#every-stop-and-the-command-that-settles-it). |
| The adapter stops with "pending input ID must be nonempty UTF-8 text" or "ID in .run-ended is not valid UTF-8 text" | The replay check rejects a missing, empty or non-text pending ID. It also rejects a lone surrogate in the pending ID or any input or outbox ID in the settlement file. The engine would read it as a replacement character, so two different IDs could mean the same input. The check leaves the input pending and sends or removes nothing. | Check IBKR's open orders, executions and order history first. Leave the adapter stopped, edit nothing and give the message to the developer. |
| "an outbox ID or the pending input ID is not valid UTF-8 text, kept unsent" | The engine would read a queued ID differently. On a later turn this check also covers the pending ID. Cleanup stops before reading the log or removing any entries. | If an input was pending, check IBKR's open orders, executions and order history first. Leave the adapter stopped, keep the files unchanged and give the developer the message. |
| "a pending input file may be present" | Startup found a queued margin reading, urgent reconciliation or urgent snapshot and could not confirm that the pending file was absent. Cleanup leaves the outbox intact and stops before replay. | Check IBKR's open orders, executions and order history first. Leave the adapter stopped, keep all files intact and give the message to the developer. |
| "outbox cleanup failed" | The adapter could not complete the single outbox write. A failure before replacement leaves the old file intact. A failure afterwards can leave the entire removal in place, so the message lists every entry it may have dropped, by kind, as committed or unsent. While the alarm is urgent, an unsent snapshot there means the sale is still waiting. | Leave the adapter stopped. If an input was pending, check IBKR first. Keep the outbox and any temporary file and give the developer the error. |
| The adapter stops with "outbox ID or an ID in .run-ended is not valid UTF-8 text, kept unsent" | The next outbox entry or an input or outbox entry in `.run-ended` has an ID the engine would read differently. Even with no input pending, the adapter stops before comparing IDs and leaves the chosen entry in the outbox unsent. Earlier work in the same drain still stands. When the message ends with "Outbox cleanup stopped", margin and urgent snapshot cleanup found it before reading the engine log, and dropped nothing. | If the message says a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped, edit none of the files it names and give the message to the developer. |
| The adapter stops with "outbox ... differs from .run-ended, kept unsent" | The chosen ordinary or batch entry fails the source or field checks above, or a stream copy has a missing or malformed run or send field or differs elsewhere in the envelope. The adapter neither strikes, records nor sends that entry. Earlier work in the same drain stands, including a pending input asked for again and any broker action it caused. Choosing the same entry again repeats the stop, even after a restart. When the message ends with "Outbox cleanup stopped", the entry is a margin reading or an urgent reconciliation or snapshot that cleanup would have dropped: cleanup stopped before reading the engine log and dropped none of the entries it judged, those that match included. | If a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped. Keep the named files intact and give the developer the message. Do not repeat `resolve --run-ended`. For a stream entry follow [market-data recovery](market-data.md#what-happens-to-the-file) under “When a warm-up repeats a settled input”. |
| The adapter stops with "outbox ... is no market-data copy, kept unsent" | The chosen stream entry and the settled input under its ID do not both name `marketdata` and the same supported type and schema version. The entry stays queued and unsent. | If a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped. Keep the named files intact and give the developer the message. Do not repeat `resolve --run-ended`. For a stream entry follow [market-data recovery](market-data.md#what-happens-to-the-file) under “When a warm-up repeats a settled input”. |
| The adapter stops with "outbox ... fails its payload hash, kept unsent" | The queued stream envelope repeats a settled input ID, but its payload cannot be encoded or its own hash is missing, malformed or wrong. The adapter stops before removing or sending the entry. | If a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped. Keep the named files intact and give the developer the message. Do not repeat `resolve --run-ended`. For a stream entry follow [market-data recovery](market-data.md#what-happens-to-the-file) under “When a warm-up repeats a settled input”. |
| The adapter stops with "outbox ... differs from .run-ended (listed), kept unsent" | A settlement lists a different copy of the chosen entry under the same ID. The adapter keeps the entry unsent and leaves the outbox, pending file and settlement record as they were when it chose the entry. Earlier work stands. Choosing the same conflicting entry again repeats the stop. When the message ends with "Outbox cleanup stopped", cleanup found the conflict before reading the engine log and dropped none of the entries it judged. | If a pending input was waiting, check IBKR's open orders, executions and order history first. Leave the adapter stopped. Do not edit the files or run `resolve --run-ended` again. Give the developer the message to compare the two copies with the engine's logs. |
| The adapter stops with "the staged batch ... cannot be read: line N disagrees with the outbox copy of ..." | A stop left a batch's inputs both in the outbox and in its staged file, and the two copies of one input differ. The adapter cannot tell which is right, so it strikes nothing off the outbox and sends nothing more of the batch. | Leave the adapter stopped and both files as they are; never edit either. Give the message to the developer, who restores the staged file and its delivery record from backup ([market data](market-data.md), "What happens to the file"). |
| The adapter stops with "was being handed to the broker when the adapter stopped" | The adapter stopped while sending that order, and IBKR shows it neither open nor executed (the order may have been taken and cancelled, or never arrived). It will not guess: it does not send that order again, or anything else, until you settle it. | Before any command, [check IBKR first](../runbooks/first-paper-order.md#d2-the-program-stopped-while-sending). Match `orderRef` to the client order ID in open orders, executions and order history. If unsure, leave the adapter stopped and ask. Do not place it by hand. Leave the adapter stopped (the command refuses with "stop it first" while the adapter runs), and settle the order with the adapter's resolve command; never edit the `.handover` file by hand (the adapter refuses any value in it it does not know and stops again). On the server, run `sudo -u ti-trader python3 adapter/ibkr/relay.py resolve PENDING_FILE CLIENT_ORDER_ID --sent --reason "what IBKR showed"`, or `--resend` in place of `--sent`. `PENDING_FILE` is the adapter's pending file (not the `.handover` file next to it). Choose: **`--sent`** if IBKR shows the order at all (working, filled or cancelled): it is never sent again. **`--resend`** only if the order's session is today (the input's recorded New York date if first recorded no later than the next NYSE session after its close, otherwise its close's New York date; both times must be readable, as [paper trading](paper-trading.md), "A paper day", specifies; for an order a fill or a cancel released, such as a momentum rebalance's buys, the session of the order that report was on, so add `--journal ENGINE_LOG`, the running engine's durable log, from which the command reads it, and without which it refuses: [order lifecycle](order-lifecycle.md), "An order IBKR can never accept") and IBKR has no trace of it today (open orders, cancelled orders and today's trades): the adapter sends it again at its **original limit**, whatever the price has done since. Start the adapter the same day, more than 5 minutes before the session's close (from then on the adapter retires the order as session over instead of sending it: [order lifecycle](order-lifecycle.md), "An order IBKR can never accept"): the permission is dated, and an adapter started on a later day does not send the order but stops with "was allowed to be sent again on", and the order needs settling again, after checking IBKR's history for every day since: by `--not-handed-over` if IBKR shows no trace and `PENDING_FILE.not-handed-over` names the order, otherwise by `--sent`. If, after choosing `--resend`, you find the order at IBKR after all (for example the audit trail shows it accepted and then cancelled), withdraw the permission before starting the adapter: run the same command with `--sent`. That is the only change the command accepts for an order already allowed to be sent again; a second `--resend` is refused. The command refuses `--resend` for an order from an earlier session, because one that filled or was cancelled on an earlier day no longer shows in today's lists: check IBKR's order and trade history for every day since the order was committed (an Account Management activity statement or the audit trail), then mark it `--sent`, or `--not-handed-over` if IBKR shows no trace and `PENDING_FILE.not-handed-over` names the order. If IBKR shows no trace, or shows the order cancelled or expired, the engine still waits for the order, whichever of these you used, and does not plan it again by itself: follow "The engine side of an order IBKR will never report on" in the [IBKR adapter](ibkr-adapter.md#the-engine-side-of-an-order-ibkr-will-never-report-on) chapter. The command also refuses a client order ID the record does not hold or does not mark `"handing-over"` or `"resend:"` and a date (the adapter marks an order `"sent"` when it hands it over or finds it at IBKR, and no decision is needed or can undo that mark), so a typo naming any other order changes nothing; it keeps each decision, its reason, the time (UTC) and the session date it was judged against in the file ending `.handover.decisions`. A third decision, **`--never-sent`**, is only for the order the adapter is refusing before it wrote "about to send" and always will; it is refused for any order the record marks and for any order but the one the adapter recorded it is refusing (the command names that one). An order whose day is over is retired by the adapter itself, and one IBKR can never accept as it stands is retired with `relay.py retire` ([operator](operator.md), "Retiring an order the adapter can never send"), which also tells the engine; `--never-sent` tells the engine nothing, so it is refused for an order IBKR can never accept, whose only settlement is `retire`; keep it for a refusal neither covers. See [paper trading](paper-trading.md), "What can go wrong", for when to use it and the engine-side clearance that follows. A fourth, **`--not-handed-over`**, is only for an order the adapter stopped on **before** placeOrder ("so nothing was handed to IB Gateway": the socket had closed, the clock check no longer held, or the order's number could not be saved), which it records in `PENDING_FILE.not-handed-over`: after IBKR's order history shows no order under its client order ID, it settles that order as never sent on any day, where `--resend` is accepted only in the order's own session. It is refused for any other order, including one stopped mid-send. See [paper trading](paper-trading.md), the row "IB Gateway closed the connection as an order went out". Leave the pending file alone, and do not edit the engine's log: the log is the record of what the engine committed, and the adapter asks for the waiting input's committed reply again on restart. Then start the adapter. |
| The adapter stops with "order ... has no session it was released in" on an input that is a fill or a cancel | The input is an order report (a fill, or a cancel or refusal from IBKR), and the engine released orders on it, such as a momentum rebalance's buys after its last sell. Such orders are dated by the session of the order the report is on, which the adapter reads from this run's durable log ([order lifecycle](order-lifecycle.md), "An order IBKR can never accept"). That order is not in the log, or the time of the input that released it cannot be read, so the adapter cannot tell which session the new order belongs to. It sends nothing, records which order it is refusing for that input beside the pending file, and stops rather than guess. | Investigate the missing session. Follow [expiry and refusal](../runbooks/first-paper-order.md#d1-expiry-and-refusal) before using `--never-sent`. A missing date alone proves nothing about delivery. If in doubt, stop for a person. After settlement the engine still holds the order as released. Follow the [engine checks for your account](ibkr-adapter.md#the-engine-side-of-an-order-ibkr-will-never-report-on) before any clearance. |
| The adapter stops with "was settled as never sent, but IBKR shows", or "but the adapter's record says IBKR showed" | IBKR shows an open order or trade for an order marked never sent, or the adapter's record says it did for a queued retirement (nothing is read then; [IBKR adapter](ibkr-adapter.md), "A queued retirement is checked at IBKR before it is sent"). This can also happen after a retirement. The adapter will not pass over an order the broker has: it stops and sends nothing more. | Check the order at IBKR. With the adapter stopped, mark it `sudo -u ti-trader python3 adapter/ibkr/relay.py resolve PENDING_FILE CLIENT_ORDER_ID --sent --reason "what IBKR showed"` (the only decision accepted for a never-sent order), reconcile, then start the adapter. |
| The adapter stops naming the `.handover.decisions` file with "retirement, with no input, as" and "not a retirement as the relay records one" | A retirement in that file was recorded by an older adapter, with no input named, or edited by hand, and its reason, its detail or who retired it is not one the adapter writes (`session over` by `adapter`, or `owner retired` by the owner named, each with its reason). The adapter would have to tell the engine of that retirement again for the order now waiting, and it never sends the engine a retirement it would refuse, so it stops with nothing sent, queued or marked. | Do not guess. Restore the line from your backup; if no backup holds it, correct it to what the adapter wrote (the reason, the detail and who retired it, as the adapter's earlier stop message or the engine's log of that retirement shows), then start the adapter. If IBKR shows the order under its tag, the adapter marks it `at-broker` and stops with "was settled as never sent, but IBKR shows" (the row above): settle it with `--sent`; nothing is told to the engine, and any retirement of that order still waiting in the outbox is removed first, so `--sent` never lets one through. |
| The engine refuses a retirement of an order it has retired already, just after the adapter started again | A known limit. An older adapter queued the retirement under the order's ID alone; it reached the engine, and the adapter stopped before it marked the order. On restart the adapter cannot tell whether that retirement was this order's, so it tells the engine of it again, and the engine, which already ended the order, refuses the second one rather than end an order twice. Nothing is sent to IBKR. | Read the refusal as the [engine](engine.md) chapter's row for an input refused with a message starting `targetweight:` says. Then check two things: the engine's log holds the order's first retirement, and IBKR shows nothing under the order's tag. If both hold, the order is retired once, as it should be. If IBKR shows the order, it is working at IBKR: settle it as the row "was settled as never sent, but IBKR shows" says, and reconcile the account. Do not edit the engine's log or the outbox. |
| The adapter or a command stops naming `.handover` or `.handover.decisions` with "states the field ... twice in one object" | A hand-over record gives two marks for one order or repeats a field in a decision. Even identical values are refused. For two marks, the message names the order's client order ID in full when it has the engine's own form (`tw-` and 24 hex digits); any other name, a hand-edited one included, has account numbers masked. The adapter checks both files before resuming delivery so a second mark cannot turn a sent order into permission to send it again. | Leave the adapter stopped, keep the files intact and check the orders against IBKR. Give the message to the developer. |
| The adapter stops naming the `.handover` file with "which is none of", "not an object of marks" or "is not JSON" | The `.handover` file holds something other than the adapter's own marks, most likely after a hand edit. The adapter stops and sends nothing while it is so. | Do not guess which orders it covered. Restore the file to a JSON object from client order ID to `"handing-over"`, `"sent"`, `"never-sent"`, `"at-broker"` (IBKR showed an order settled as never sent: only `--sent` settles it) or `"resend:"` and a date written exactly `YYYY-MM-DD` as the adapter wrote it (any other date form, such as `20261016`, is refused), then settle each `"handing-over"` order with the resolve command above. |
| The adapter, or the resolve command, stops naming the `.handover.decisions` file with "line N is not JSON" or "is not a decision as relay.py resolve writes one" | The file of your resolve decisions holds a line the adapter did not write: a hand edit, a disk fault, or a last line cut short by an adapter build from before each decision was written whole. N is the line's number in the file, blank lines counted. Each decision is now written whole (a temporary file renamed over the file), so a stop never cuts one short. The adapter reads every decision strictly, at every start, reconnect, resolve and settle-ended-run command, because a later decision can undo an earlier one (`--sent` after `--never-sent`), so it sends nothing while any line is unreadable. | Do not delete or edit lines to make it start. Restore the file from your backup, then start the adapter. If no backup holds it, leave the adapter stopped and check every order the file names at IBKR before deciding anything: a damaged line may be a decision that took effect, so it is never simply removed. |
| The adapter stops naming the `.refused` file with "is not JSON" or "is not a refusal as the relay writes one" | The record of the order the adapter refused, and why, holds something the adapter did not write: most likely a hand edit. The relay checks this file before sending an input. If a settlement names the pending input awaiting the current run's reply, the adapter reports the settlement conflict first. The damaged `.refused` file stays in place and stops the next exchange that reaches the relay. It never replaces the file with a refusal of its own and never removes it when an input is settled, so what it said is kept for you (ADR 0026, note of 2026-12-12, item 4). | No command removes it or gets the adapter past it: `resolve --never-sent`, `retire`, `resolve --run-ended` and `settle-ended-run` read the file strictly and refuse, changing nothing, while it cannot be read; the other `resolve` decisions do not read it, and the adapter still stops after them. Leave the adapter stopped, and do not delete, edit or move the file to make it start: if it was the adapter's refusal of an order under a hard limit, losing it could let that order be retired as session over, or sent on a later start, without the limit it was refused under. Keep a copy of it as it is. As the adapter writes it, the file is one JSON object with exactly these fields: `client_order_id`, `input_id` (the `id` of the input in `PENDING_FILE`), `reason` (the text of the adapter's stop, for example `adapter-limit:price-band: ...`), `unsendable` (`true` or `false`) and `order` (the order as the engine released it when `unsendable` is `true`, otherwise `null`). It exists only while an input is stopped at a refused order, and settling that input removes it, so the only backup that can hold it is Lightsail's daily snapshot ([server](server.md), "Backups"). A copy from a snapshot is the record only if it is exactly what the adapter last wrote to the file for the input now in `PENDING_FILE`, whichever order that names. Only three things change the file. A stop reading "order ID can never be sent as it stands (REASON)" writes `client_order_id` ID, `reason` REASON, `unsendable` `true` and the order. Any other fault while the adapter checks an order (a configuration, engine-log or link fault, for example) writes that order with the whole stop text as `reason` and `unsendable` `false`, except at an order whose hard-limit refusal the file already holds, which it leaves alone. Settling the input removes the file. Nothing else changes it: the engine unavailable, a stop before the adapter checks an order (IBKR showing it, an unconfirmed hand-over, an expired resend), or this stop for an unreadable file. The stop does not carry every field, so each field is checked against the place that does. Take the input's latest "can never be sent as it stands" stop from the adapter service's systemd journal (`journalctl -u` the adapter's unit), not from a page alone, which may be missing; if that journal does not reach back to the time of the snapshot's copy, the copy fails. The stop names the order ID and the reason and no more: check `client_order_id` against the order ID it names, and `reason` against everything between "as it stands (" and the closing "); it is never sent and the adapter stops here", word for word (a reason may hold brackets of its own). That stop is also the only sign of `unsendable`: the copy must say `true` and hold an `order`; a copy that says `false` fails, because this stop never writes `false`. The stop does not name the input, so check `input_id` against the `id` of the input now in `PENDING_FILE`, which holds that input for as long as it waits. The pending file does not hold the order the engine released, so check `order` against the engine's durable log ([durable log runbook](../runbooks/durable-log.md); read it, never edit it). Which log: `PENDING_FILE.run` records the run the input was first sent to. Its `input_id` must equal the waiting input's `id`, and its `log` is the bare name of that run's log, in `/var/lib/trend-investing/engines/<instance>/` ([server](server.md)). If that file is missing, unreadable or names another input, you cannot tell which log, and the copy fails. If the run was resumed after a crash, the resumed run's log holds a copy of the crashed run's records and may be where the engine committed the input, so look in that run's newest log as well. In either log, count a group only when a `commit` line closes it; lines after the last commit prove nothing. Find the line of kind `input` whose envelope `id` is the copy's `input_id`; in the lines of kind `decision` straight after it, find the envelope of type `risk.order.released` whose `payload` has that `client_order_id`. That `payload` alone (not the whole envelope) must match the copy's `order` field for field; compare the values, since the adapter writes numbers in plain JSON form. A field with no such source cannot be checked, and you must not fill it in or guess it: if the stop cannot be found, if `PENDING_FILE` holds no input or an input with another `id`, or if the log cannot be read or shows no such released order, the copy fails and you stop and ask the developer. The copy also fails if any field differs, or if a later stop for the input was a fault while checking an order, unless that refusal's reason begins `adapter-limit:` and the fault's stop names its order: any other such fault may have replaced the record, and its text need not say with which order. A copy that passes: put it back and start the adapter, which stops again at that order as before, to be settled as that stop's own row says. Otherwise, or if no input waits in `PENDING_FILE` at all, there is no documented way on: check at IBKR every order the waiting input released (an order whose `orderRef` is its client order ID; the engine's log names them), place nothing by hand, and tell the developer, with the file, the copy you kept, the stop message and what IBKR shows. A record the adapter did not write needs investigating before anything is changed. |
| The adapter stops at start with "has no occurred_at that can be read" or "has no filled_at that can be read" | A report on an order (a status or a fill) in one of the adapter's own records, the engine's log of a run, the outbox, the file of inputs settled as left by an earlier run, or the pending file, has no time in the form the adapter writes. The adapter reads IBKR's reports from these records to know each order's latest status, and will not take one it did not write as it writes one. The message names the report and where it is (the file, or the run whose log holds it). | Do not edit the file to make it start. The record was changed outside the adapter: restore the file named from your backup, check the order named against IBKR, and start the adapter again. Never edit the engine's log; if the message names it, follow `docs/runbooks/durable-log.md`. |
| The adapter stops at start naming the `.run-ended` file with "with no recorded run", or `resolve --run-ended` refuses with "has no record of the run it was sent to" | A settlement of an input left by an earlier run must name that run, so the adapter knows where its reports fall among the runs and which status of each order is the latest. The adapter records the run an input is sent to (the `.run` file) before it saves the input, so a settlement with no run, or a waiting input with no `.run` record of its own, is not something the adapter wrote: the file was edited, or written by another tool. The adapter will not guess where it belongs; it sends nothing. | Do not edit the file to make it start. Restore the `.run-ended` or `.run` file named (and the pending file beside it) from your backup, check the orders the input names against IBKR, and start the adapter again. If no backup holds the record, leave the adapter stopped and investigate before anything is sent. |
| `resolve --run-ended` refuses naming the pending file with "not an input object" or "cannot be read as JSON", or "has a type that is not a string", or refuses with "this command changed nothing" and "too deeply nested to encode or read" | The pending file is there but does not hold one input object (it holds `null`, an array, a string, a number, `true` or `false`), or the command cannot read it as JSON (cut short, not JSON, a number with more digits than Python reads, or arrays nested too deeply), at its first read or at either check before it writes anything; or the pending input's `type` is not a string; or the settlement it built holds a value too deeply nested to write or read back. It also refuses, naming the place and never the value, a pending input, an entry on the initial outbox read or a quoted set-aside text nested more than 64 levels deep, a `.run-ended` line nested more than 66 ("nests values more than … levels deep", "names a set-aside text nested more than 64 levels deep"), an initial outbox read that fails ("cannot be read as JSON", naming `.outbox`) and a set-aside text that "cannot be shown". A file holding `null` is never read as an input already settled: only a missing pending file is. These checks precede all settlement writes. The command sets nothing aside, records nothing, strikes nothing and leaves the pending file in place. | Leave the adapter stopped and keep the files as they are: never edit, empty or delete the pending file to get past the refusal. Check IBKR's open orders, executions and order history for the orders the input may have released, and give the developer the message. |
| `resolve --run-ended` names `.outbox.set-aside` and says “This command changed no settlement evidence” | An existing entry exceeds 64 levels or the file cannot be read as recorded. This attempt leaves earlier copies, settlements, the queue and the pending file intact. | Leave the adapter stopped. Preserve all files and have the developer check the named file. |
| `resolve --run-ended` refuses with “The strike did not run” | The locked reread failed (including a missing outbox after the first read found entries) or found invalid outbox data or nesting beyond 64 levels. The settlement and any copies stand. The command removes no entries and leaves the pending input in place. | Keep the adapter stopped and files intact. Give the developer the refusal and masked notices. Never retry a status report or fill. Follow [An interrupted report settlement](#an-interrupted-report-settlement). For other inputs, investigate the read failure or queue change before any retry. |
| The adapter stops at start, or a `relay.py` command refuses, naming the `.run-ended` file and a line with "states the field ... twice in one object" or "is not a settled input" | The line is not as `resolve --run-ended` writes one. "States the field ... twice in one object" identifies a repeated field, such as an outbox entry’s `id`. "Is not a settled input" covers any invalid settlement structure, including a repeated field inside a set-aside text. The adapter checks settlements before resuming delivery, so it leaves a half-made move unfinished and the evidence intact. | Do not edit the file to make it start. Leave the adapter stopped, check IBKR's open orders and today's trades for the orders the line names, and tell the developer, with the stop message. |
| `resolve --run-ended` says an input “names an unsupported market-data kind”, “has an invalid market-data envelope”, “holds a number that would change when read”, “does not match the input awaiting its reply” or “holds a non-finite number or an integer outside a float's range” | The pending input can fail the stream envelope, payload hash or decimal checks even when its queued copy is gone. A copy that remains must match the input and pass the checks on its shape, stream fields and numbers. The command leaves the queue, pending file and settlement evidence unchanged. | Keep the adapter stopped and the files intact. Have the developer compare the pending input and any queued copy with the engine's logs. Never remove the copy to get past this check. |
| `resolve --run-ended` refuses with “cannot determine the earlier run for input INPUT_ID in PENDING_FILE. This command changed nothing. Check recorded_at and the engine's logs before starting.” | The pending input's `recorded_at` is Go's zero instant (`0001-01-01T00:00:00Z`). In New York that falls before year one, so the command cannot determine the session. | Keep the adapter stopped and the files intact. Have the developer check `recorded_at` against the engine's logs before starting. |
| `resolve --run-ended` refuses with “input changed while being read (ID INPUT_ID). The pending file PENDING_FILE changed; check the adapter's folder” | The pending text changed between reads before recording. Even a change in key order or whitespace stops the command. It leaves every file unchanged. | Keep the adapter stopped. Find what rewrote the file and compare it and any queued copy with the engine's logs. If the command says “input … is settled”, the settlement stands, the entries have been struck and the pending file remains. With “The strike did not run”, the entries remain queued. |
| `resolve --run-ended` says the waiting input's own copy is “not a retirement as the relay queues one” | The same ID would be both settled and set aside. The command refuses both actions, even with `--set-aside-malformed`. | Keep the adapter stopped and the files intact. Have the developer check the entry against the pending input and the engine's logs. Check any order it names at IBKR. |
| `resolve --run-ended` refuses naming the outbox file and an entry with "not a retirement as the relay queues one" | Before it settles the waiting input, the command reads every retirement still queued in the adapter's outbox (the file ending `.outbox` beside the pending file) as the adapter writes one: version 1, or version 2 for an account that trades D7-F (the Traditional IRA), the fields the adapter writes and no others, the order as the engine released it (its account, instrument, `buy` or `sell`, a quantity above zero, in whole shares or, in version 2, in ten-thousandths of a share, and a limit price above zero), a client order ID of the engine's form (`tw-` then letters, digits and hyphens), one of the two reasons with who retired it fitting the reason (`session over` by `adapter`, or `owner retired` by the owner named), its detail, a real time to the second, an entry time no earlier than the retirement's session, and an entry ID of `order-retired:` and that client order ID, or that and an input ID. The entry named is not that, so it is not something the adapter wrote: a hand edit, another tool, an older adapter build, or a disk fault. The command will not guess whose retirement it is, so it refuses the whole settlement: nothing is struck off the outbox, nothing is recorded as settled, and the input still waits. | There is no backup of the outbox: it is a live queue the adapter rewrites on every change, so never restore an old copy (it would lose inputs recorded since), and never edit or delete the entry by hand. If the ID is the waiting input's own, stop as above. The flag never sets that copy aside. For another ID, with the adapter stopped, check the order the entry names at IBKR, then run the same command again with `--set-aside-malformed` added: `sudo -u ti-trader python3 adapter/ibkr/relay.py resolve --run-ended PENDING_FILE INPUT_ID --journal ENGINE_LOG --reason "..." --set-aside-malformed`. It moves each such entry, byte for byte as the outbox holds it, into the file ending `.outbox.set-aside` beside the outbox (kept for good, never sent, never deleted), records it with the settlement in `PENDING_FILE.run-ended`, prints each one (account numbers masked as `<account>`; the `.outbox.set-aside` file keeps the entry whole), and then settles the input as usual. It sets aside only an entry naming no order the fresh run released: the fresh run's engine refuses a retirement of any order it did not release, so nothing the fresh run reads is set aside. An entry naming an order the fresh run did release is refused instead (the next row). A retirement set aside does not settle its order, so that order's sale stays attempted: if the printout names an order whose sale should go ahead, sell it by hand at IBKR. If the command stops part way while settling a status report or fill, **stop for a person**. Once the settlement is recorded and the report still waits, the command refuses a repeat, changing nothing, even with `--set-aside-malformed`. Follow [An interrupted report settlement](#an-interrupted-report-settlement). For other inputs, investigate any refusal first. If “The strike did not run”, preserve the queue for the developer to check before any retry. After investigation, repeat the command with unchanged evidence. It prints each entry it set aside without copying or recording it twice. Once the pending file is cleared, another run prints those entries and changes nothing. Without `--set-aside-malformed` the refusal stands. |
| `resolve --run-ended` refuses naming the outbox file, an entry and the fresh run's log with "which the fresh run's log" and "released" | The entry is a queued retirement the adapter could not have written (the row above), and the order it names, in its own fields or in its entry ID, is one the engine run now running released. It may be that run's own retirement, which its engine reads, so it is never set aside, not even with `--set-aside-malformed`: nothing is struck off the outbox, nothing is recorded as settled, and the input still waits. | Keep the adapter stopped and the outbox as it is: never edit, delete or restore it by hand. Check the order the entry names at IBKR, and have the entry repaired by someone who knows the adapter's files before you start the adapter again. |
| The adapter, or the resolve command, refuses with "is held by another adapter or by relay.py resolve" or "stop it first" | Another process still has the pending file open: an adapter that is still running (perhaps hung) or a resolve command still at work. Only one may edit the hand-over record at a time. | Find that process and stop it, then try again. Never delete the file ending `.lock` beside the pending file: it stays on disk after every stop by design and is not a stale lock. Deleting it while a process still holds it lets a second one lock a new file, and two of them then edit the record at once. |
| The adapter stops on IBKR's correction of a trade it recorded (two execution IDs that differ only at the end) | It records no second fill and stops at every start until you acknowledge the correction. | Check IBKR's trades, then, with the adapter stopped: `sudo -u ti-trader python3 adapter/ibkr/relay.py acknowledge-correction PENDING_FILE --journal ENGINE_LOG EXEC_ID --corrects ORIGINAL_EXEC_ID --reason "what IBKR shows"`. `ENGINE_LOG` is the engine's `-log` file. The full row is in [paper trading](paper-trading.md), "What can go wrong". |
| The adapter stops on a trade IBKR reported after the order was recorded cancelled or refused ("after the order was recorded as") | The engine reads nothing on an order that has ended, so it cannot record the trade as a fill. The adapter stops at every start until you acknowledge it. | Check IBKR, then, with the adapter stopped: `sudo -u ti-trader python3 adapter/ibkr/relay.py acknowledge-late-fill PENDING_FILE --journal ENGINE_LOG EXEC_ID --after CLIENT_ORDER_ID --reason "what IBKR shows"`, and reconcile the account by hand. The full row is in [paper trading](paper-trading.md), "What can go wrong". |
| `acknowledge-late-fill` refuses with "the engine refused execution" or "this log does not record refusals" | The engine's log holds the trade, so the adapter sent it, and the engine refused it: it is in no book ([engine](engine.md), "A venue report the engine refuses"). Nothing is acknowledged, because an acknowledgement would not help: the engine refuses the saved input again at every start. A log of rules before 1.43.0 does not record refusals, so the command cannot tell a refused trade from a counted one and says only that. | Check the trade in IBKR. For "does not record refusals", check whether the adapter stopped on this input (its last message names the input the engine refused); if it did not, the trade was counted and there is nothing to settle. If the engine refused it: with both stopped, settle the ended run (`settle-ended-run`, above), start an approved fresh run ([restart](restart.md)) from a book that matches IBKR, and when the adapter stops with "awaits its reply from an earlier engine run", follow that row below. |
| The adapter reports "retried with other content" | The adapter was given a copy of its waiting input with something changed. It finished the original first (asked for its reply and sent its orders once) and refused the changed copy; the original on disk is untouched. | A fault in the adapter. Find why the input changed before starting again. |
| The adapter reports "committed with different content" | The adapter sent a different input under an ID the engine had already used. The engine refused it and recorded nothing. That is a fault in the adapter, not the market. | Stop the adapter. Find why the input changed before starting again. |
| An urgent alert that an order was not acknowledged (see [order lifecycle](order-lifecycle.md)) | The reporter alerts once: the order is on disk and IBKR has not reported on it. Re-delivery is what resends an order the adapter never received. | Follow the alert's text. Look in IBKR for an order whose `orderRef` is the alert's client order ID **before** anything is placed by hand. |
| The engine was resumed and the adapter has no pending file | The adapter received its last reply before the crash and acted on it, so it has nothing to ask for. | Nothing: the adapter sends its next input as usual. |
| The adapter stops at start with "awaits its reply from an earlier engine run" | The input it was waiting on was sent to an earlier run, and the engine now running is a fresh run. Re-delivery only ever asks the same run again (a crash is resumed); a fresh run never takes the earlier run's input and never sends the orders the earlier run decided. | Follow the row with the same words in [paper trading](paper-trading.md), "What can go wrong": resume the crashed run if that was meant, or check IBKR and settle the input with `relay.py resolve --run-ended`. |
| The engine refuses to resume | The log could not be resumed (see [restart](restart.md)), so the engine does not start the run. No reply can be re-delivered from a run that did not resume. | Follow `docs/runbooks/durable-log.md`. A fresh run starts from a reconciled baseline, so check IBKR's open orders first. |

What this does **not** do yet: sending is built for paper only. Orders have
been sent to IBKR's paper servers and filled since 2026-11-24
([README](README.md), "What this program is"), but the crashes and stops in
this chapter are tested against a stand-in for IB Gateway, not against IBKR.
Live stays switched off (AGENTS.md rule 5).
