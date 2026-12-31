# ADR 0027: A live run streams a durable log, and sends nothing it has not flushed

- Status: Accepted (2026-10-17, by the owner)
- Accepted together with the owner's decisions of 2026-10-16 recorded as an amendment (PR #348): the durable log is mandatory outside backtests, and no run resumes across builds.
- Date: 2026-10-16
- Amended 2026-12-15, ratified by the owner the same day as proposed: "a clean stop marks its log" (the last section).
- Relates to: ADR 0014, ADR 0016, ADR 0017, ADR 0018, ADR 0019 (amended 2026-09-24), ADR 0022, ADR 0026 (§3, §5, Consequences)

## In plain English

*A summary. Where it differs from the text below, the text governs.*

A backtest writes its journal once, at the end. A live engine runs for weeks,
so a crash would lose everything it decided since it started, including
orders the adapter may already have sent. So a live engine now also writes a
**durable log** as it goes. For each input it writes the input and every
decision that input caused, then forces it to disk, and only then hands the
decisions to the adapter. An order that is not safely on disk can't be sent.

After a crash, the engine is restarted from that log. It feeds the logged
inputs through a fresh reducer and checks each step reproduces exactly what
the log says. Then it carries on. If the crash cut the last write short, that
unfinished input is left out. None of its decisions were sent, so the
adapter sends that input again. Any other damage stops the restart and needs
a person.

The journal itself doesn't change.

## Context

ADR 0017 composes a journal in memory and writes it in one pass, because its
header states the span of input times and the chain is seeded from the
header. For a backtest the exposure is one run long. For `cmd/engine` it is
the process's lifetime, and decisions cross to an adapter that may act on
them while their only record is in memory (#151).

Three accepted or proposed rules need more than that:

- ADR 0019 (amended 2026-09-24): Degraded and Halted states survive a restart,
  read back from a durable record, and durable retention of inputs and
  terminal decisions is required before further live action.
- ADR 0026 §3: only a released order, once durably journalled, may be sent:
  **journal-before-send**.
- ADR 0026 §5: a restart reads its state from the durable journal and never
  recomputes it from a fresh window of broker data.

Issue #151 weighed three shapes: an incremental journal, a second durability
record beside the journal, and a journal rolled on a fixed boundary.

## Decision

### 1. A durable log beside the journal; ADR 0017's format is unchanged

A live run streams a **durable log**: an append-only file distinct from the
journal. The journal is still composed and written exactly as ADR 0017 states.

An incremental *journal* would need its header before its span is known. ADR
0017 already rejects each way of doing that (a footer, a placeholder header
rewritten at close, a two-pass span). A log whose header states no span
avoids the problem without reopening any of them. Rolling the journal daily
(#151's third option) bounds the loss to a day, but does nothing for
journal-before-send: an order sent at 10:00 would still have no durable record
until the roll.

### 2. The log format

The first line is a header naming the run, with no span:

```
{"log_version":1,"chain_algorithm":"seed=sha256(canonical_log_header_bytes); record=sha256(previous_record_hash||kind||canonical_envelope_bytes)","configuration_hash":"...","strategy_version":"..."}
```

Then, for each input, one **group**:

```
{"record":{"sequence":N,"kind":"input","envelope":{...},"record_hash":"sha256:..."}}
{"record":{"sequence":N+1,"kind":"decision","envelope":{...},"record_hash":"sha256:..."}}
...
{"commit":{"sequence":M,"record_hash":"sha256:..."}}
```

A record is ADR 0017's record, chained by ADR 0017's record formula. The seed
is `SHA-256(canonical_log_header_bytes)`, through `event.CanonicalBytes`, so
re-attributing a log to another configuration or build breaks record 1, as
for a journal. A group is exactly one input followed by the decisions the
reducer returned for it, in the order `journal.Recorder` records them. The
commit names the group's last record and its hash. A group with no commit was
never made durable as a whole.

The log is created exclusively and never appended to by a second process (ADR
0018). A version other than 1 is refused in both directions (ADR 0015's rule).

### 3. The fsync policy

- **One write and one fsync per input.** The whole group and its commit are
  written in one `write` call, then flushed. `Append` returns only after the
  flush succeeds.
- **The header is flushed before the log is used**, and the composition root
  flushes the log's directory after creating it, so the name survives too.
- **A failed write or flush ends the log.** It accepts nothing further and is
  never retried. After a failed `fsync` the kernel may already have dropped
  the unflushed pages, so a retry that reports success proves nothing. The
  recorder refuses every later input, and the run continues only by
  restarting from the log.

At daily bars this is a few hundred flushes a trading day. A flush per record
would add flushes without adding a guarantee, because nothing is released
part way through a group.

### 4. Journal-before-send

A durable `journal.Recorder` appends and flushes an input's group before
`Apply` returns any of that input's decisions. `Apply`'s return value is the
only path a decision has to the adapter (`cmd/engine`'s decider sends nothing
on an error), so the ordering is structural, not a convention a caller must
remember. On any error of its own (durability, the emission ceiling, an
unstampable decision) a durable recorder returns no decisions at all.

The guarantee runs one way: **not durable means never sent**. Durable means
*possibly* sent. A crash after the flush and before the send, or a group
written before a flush that then failed and that survives the crash anyway,
leaves a decision on disk that the adapter never acted on. That is the normal
in-between state of journal-before-send, and it is why restart never resends
(§6). Orders that were logged but may not have been sent are resolved by
deterministic client order IDs, reconnect matching (ADR 0026 §1) and
reconciliation (ADR 0019).

### 5. The truncated-tail rule

`journal.RecoverLog` accepts a log only when it is:

1. a complete, valid header line; then
2. zero or more committed groups, every line complete and valid, the chain
   intact and the sequence contiguous from 1; then optionally
3. a **torn tail**: some complete, valid record lines of *one* uncommitted
   group, followed by at most one final fragment with no newline (a part line,
   or the NUL bytes of a file extended before its data reached the disk).

The torn tail is what a crash during one `Append` leaves. It was never
committed, so none of its decisions was released. It is excluded from what is
recovered and reported with its byte offset and length. **The file is never
modified**: the torn bytes stay as evidence (AGENTS.md rule 6).

Anything else is **damage** and is refused with `journal.LogDamageError`.
That includes a complete line that does not parse, a broken chain, a missing
commit before a later group, a commit naming the wrong record, or NUL bytes
followed by more lines. Trimming damage could drop a committed group whose
orders were sent. A log with no complete header is refused too: nothing was
ever recorded in it.

This rule is deliberately strict. A disk that persisted pages out of order
during the crash can leave a valid commit after a hole. That is refused
rather than guessed at, and goes to a person.

### 6. Restart

`cmd/engine -log <new> -resume <old>`:

1. recovers `<old>` under §5 and refuses a log recorded under another
   configuration hash or strategy version, or one whose first input is not the
   configuration input this invocation composed (another `-config` or
   `-as-of`). These checks run before `<new>` is created;
2. feeds every recovered input, configuration first, through the same
   `replay.Engine` the socket uses (so the contiguity cursor ends where the
   log ends) into a fresh reducer wrapped by a durable recorder on `<new>`;
3. requires each input to regenerate **exactly** the group the log records,
   compared by kind and canonical envelope bytes (ADR 0016's definition of
   the same envelope). A difference stops the restart with
   `journal.ResumeDivergenceError`. An error the reducer also returned in the
   recorded run (a refused input, a halt) is part of that run and does not.

Under the same build and configuration, `<new>` therefore begins with the
committed part of `<old>`, byte for byte, and continues from there. The
reducer's state, including Degraded or Halted when ADR 0019's states exist,
is the recorded run's, read back from the log (ADR 0026 §5). Decisions
regenerated during the restart are **not sent**. The adapter's next input
continues the recovered sequence. A torn input is sent again.

### 7. What is bounded, and what is not

- **A crash loses at most the one input whose `Append` it interrupted**, and
  none of that input's decisions were released. This is the bound #151 asks
  to be stated.
- The journal is still written at shutdown. A resumed process's journal
  covers the whole run, the recovered part included. It verifies under
  `journal.Verify` and replays byte-identically. A journal can also be
  composed from a log directly (`Recovery.JournalHeader` and `journal.Write`).
- Memory is not bounded by this decision: the recorder still holds the run
  until shutdown, under ADR 0017's record bound.

## Alternatives rejected

- **Stream the journal itself.** ADR 0017 rejects every way of writing its
  span-seeded header before the span is known. Reopening that is a change to
  an accepted ADR and to every journal reader, for no guarantee the log does
  not already give.
- **Roll the journal daily.** Bounds the loss, but not journal-before-send.
- **One line per group.** Commits are atomic per line, but a group can hold
  `MaxEmissionsPerInput` decisions, far past the 8 MiB line bound a reader
  needs to resist a corrupt file.
- **Truncate a torn tail in place and keep appending.** Edits recorded
  evidence. A new log per process keeps every file write-once.
- **Accept any unparseable tail as torn.** It could silently drop a committed
  group whose orders were sent.

## Consequences

- `internal/journal` gains `CreateLog`, `LogWriter`, `RecoverLog`,
  `NewDurableRecorder` and `Resume`. The package still opens no path, because
  the composition root hands it a `SyncWriter` (an `*os.File`).
- `cmd/engine` gains `-log` and `-resume`. **`-log` was optional in this
  slice**, so existing invocations, including the LEAN adapter's end-to-end
  test, were unchanged. Superseded by the amendment below, which makes it
  mandatory outside `-mode backtest`.
- **A restart must use the same build.** The strategy version, which includes
  the build (ADR 0016), is stamped on every decision. Another build therefore
  regenerates different bytes, and the restart is refused. Superseded by the
  amendment below: a run does not resume across builds, and an upgrade starts a
  fresh run.
- A refused log (§5) or a refused restart (§6) needs a runbook entry: what an
  operator checks, and how a new run is started from a reconciled baseline
  (ADR 0019's recovery procedure).
- Every existing journal, journal test and replay test is unchanged.

## Amendment (2026-10-16, owner decisions #336, #337; accepted with the ADR 2026-10-17)

*This section records two decisions the owner made on 2026-10-16. The owner
accepted them together with this ADR on 2026-10-17.*

- **The durable log is mandatory before paper trading (#336).** This replaces
  the Consequences' statement that `-log` is optional. `cmd/engine` takes
  `-mode backtest|dry-run|paper|live`, which is required and has no default,
  so a live run that forgets it is refused rather than run without the log. In
  any mode but `backtest` it refuses to start without `-log`. A backtest,
  including the LEAN adapter's end-to-end test (which passes `-mode backtest`),
  keeps `-log` optional. The mode is a
  declaration by the person starting the engine; the live engine's
  configuration naming its adapter (ADR 0025 point 3, still to be built) is
  what will later bind a live adapter to a live mode.
- **A build upgrade starts a fresh run; it never resumes (#337).** This
  settles the question Consequences leaves open. An upgrade stops the run at
  the end of a session, with the old log kept as evidence, and starts a fresh
  run on the new build from a reconciled baseline (ADR 0019 recovery). There
  is no resume across builds, and the build part of the strategy version is
  never ignored when comparing decisions. `-resume` therefore refuses a log
  recorded by another build, and its message names this procedure. The
  runbook is `docs/runbooks/durable-log.md`.

## Amendment (2026-10-17, owner decision #365, accepted)

*The owner chose the restart model on 2026-10-16 and accepted this section,
which records how `cmd/engine` implements it, on 2026-10-17.*

- **A crash resumes; every other restart is a fresh run.** A crash is
  resumed with `-resume` as §4 and §6 describe. The crashed run is always
  the latest, so `-resume` must name the most recent run in the directory
  of `-log`, where an abandoned resume attempt is not a run (§6; amended
  below, "Abandoned resume attempts"); an older log is refused. Leaving Halted, a build
  upgrade, a cleared rebalance, a reboot or any deliberate stop is a fresh
  run with a new log. The decision-prelude model (feeding an earlier run's
  decisions into a new one, PR #364) is dropped.
- **A fresh run after an earlier one needs the owner's recorded approval.**
  In any mode but `backtest`, when the directory of `-log` already holds a
  durable log (`*.log`), the engine refuses to start without `-approval`, a
  file holding an `operator.run.approved` v1 payload: the account, the
  latest earlier log's file name and its final record hash, the incident it
  clears (if any), who approved and when, and the state in force: Boost's
  latch, and the incident in force (null when none) with the engine state
  and scope it holds the account in (Degraded with its instruments, or
  Halted; ADR 0019, amended 2026-09-24, "The state survives a restart") and
  whether its one sale back to 98% was attempted and the attempt's client
  order ID if sent (ADR 0019, amended 2026-10-15: one attempt per
  incident). Every key is
  required, null where there is none, and an unknown key is refused, so no
  state is a default. The engine checks that the log named is the most
  recent run in the directory (as above), that its last committed record
  hash is the one approved, and that the approved latch is the one that log
  ends with (its last decision's `latched_after`, or its own approval's
  latch when it decided nothing), and that the approval does not loosen
  the engine state that log ends in (the incident its own approval
  carried in force, then its `strategy.engine.state` decisions, since a
  restored incident records no state decision): it either clears the incident by its ID or carries it in
  force as Halted, or as Degraded over at least the same instruments. It
  then records the approval as the run's second input (sequence 2,
  straight after the configuration), so the adapter's first input carries
  sequence 3. The target-weight handler starts from the approved latch, in
  the incident's state and scope before any market input, and a sale
  recorded as attempted is never attempted again by the fresh run.
  `-approval` with a backtest or with no earlier run is refused, and so is
  `-approval` with `-resume`, except for one case: a fresh run records its
  configuration and its approval one input at a time, so a crash between
  them leaves a log holding nothing past its configuration. Such a log, in
  a directory holding an earlier run, resumes only with `-approval` naming
  that earlier run, checked as above and recorded as its second input;
  resumed alone, it would start from no latch and no incident. Its resume
  records the configuration before the approval, so a second crash in that
  window leaves another such log: a log recorded under the same
  configuration and build, opening with the same configuration input and
  holding nothing past it, is an attempt at the same start, and the earlier
  run the approval names is the latest log that is not one. A first run cut
  short likewise resumes without an approval however many attempts there
  are. So that no fresh run can be taken for such an attempt, a fresh run
  whose configuration input is the one the latest log opens with, when that
  log holds nothing past it, is refused: resume that log, or declare a new
  start with `-as-of`.
- **Build identity.** `-mode dry-run`, `paper` and `live` refuse an
  unstamped build ("dev"); `make engine` and `deploy/build-engine.sh` stamp
  it with `scripts/build-stamp.sh`: `git describe --always --dirty`, and for
  a dirty tree, one holding an untracked file that is not ignored included
  (`go build` compiles it), the hash of its whole working tree after
  "-dirty-", so two
  different uncommitted changes are two builds. A bare "-dirty" stamp, which
  names every dirty tree at its commit alike, is refused by `-resume`.
  `deploy/build-engine.sh` still refuses a dirty tree for the server.
- **No engine starts at boot.** The provisioner enables no engine and
  disables every engine instance an earlier provisioner enabled.
- **Mode binding.** `-mode` must equal the mode in the hashed configuration;
  a Turtle configuration, which declares none, runs only as a backtest. A
  paper configuration must name an IBKR paper account (ID beginning "DU"),
  and a live one must not.
- **Not decided here:** the engine cannot tell a crashed log from one a clean
  stop ended, so choosing `-resume` is the owner's judgement, guided by the
  runbook (`docs/runbooks/durable-log.md`, "Restarting an engine").
  (Superseded by the amendment of 2026-12-15 below, for a log written by a
  build that marks a clean stop.)

## Amendment (2026-10-17, later the same day: abandoned resume attempts)

*This section corrects how `cmd/engine` implements the restart model the
owner decided (#365, above); it changes no owner decision. The sentence
"`-resume` must name the most recently modified log" above is amended to
"the most recent run, where an abandoned resume attempt is not a run".*

- **An abandoned resume attempt is not a run.** A resume creates its new log
  and then copies the old log's committed groups into it one by one, the
  configuration first (§6). A resume refused for divergence, or one that
  crashes before or during the copy, therefore leaves a newer log whose
  committed records are a prefix of the older log's under the same header:
  empty, the configuration only, or more. Such a log is an abandoned
  attempt. It is never the latest run, never the run an approval names and
  never the run before a start; `-resume` of it is refused, naming the log
  it copied; it stays in the directory as evidence (ADR 0018). This
  replaces the attempt-at-the-same-start rule above: a second crash of a
  resume of a start cut short leaves a prefix of the first attempt, so the
  first attempt is the one resumed, with the same approval, and a first run
  cut short resumes without one. A log holding nothing past its
  configuration that is no such prefix is a start cut short, and stays a
  run.
- **A fresh run never repeats an earlier log's start.** So that a fresh run
  cut short can never be taken for an abandoned resume, a fresh run whose
  configuration input is the one any earlier log in the directory opens
  with, under the same header, is refused: declare a new start with
  `-as-of`. (A fresh run always starts at the first session it decides,
  after the previous run's.)
- **An approval of a log that ended Normal carries no incident in force.**
  It clears none and carries none: `incident_in_force` is the incident the
  previous run ended in, so for a log recording no incident any value but
  `null` is refused.
- **An unrecoverable log is set aside, never edited or deleted.** Every
  `*.log` in the root of the directory of `-log` is read to find the latest
  run, so a log that cannot be recovered (§5) refuses every start, and the
  refusal names the step: move the log, unchanged, into the `quarantine`
  folder in that directory. The engine reads only the directory's root, so
  it never reads the quarantine folder.

  Note (2026-12-25, stricter, fail closed; supervisor-ratified): a log set
  aside may hold a later latch, incident or spent sale, so no Boost start
  (fresh, resume, first run, or `operator approve`) goes on while that
  directory's `quarantine/` (a folder of that name in any letter case)
  holds any entry at all, whatever its name or type, or is not a plain
  folder, or cannot be read. The engine
  lists the folder's entries and never reads their contents. The operator
  names the directory from a full, clean, link-free `-log` or, for a Boost
  first run, the required `-state-dir`. The owner moves every entry, unchanged,
  to an evidence folder outside the state directory (docs/manual/restart.md
  "A log set aside in quarantine"). IRA starts are unchanged.

  Note (2026-12-26, stricter, fail closed; ratified by the supervisor under
  the 2026-12-16 standing permission): on `-resume X`, for both strategies,
  after the refusal of a `-log` that already exists, the engine reads the
  start of each entry in that directory's quarantine folder (every spelling
  of the 2026-12-25 note), opening only a regular file without following a
  link, and only to refuse. An entry of X's start (same header and first
  committed entry) that is not a committed prefix of X ending without a
  clean stop, or is such a prefix but ending in a torn tail, continued X or
  forked from its history, so X is never resumed;
  an entry that repeats a key is kept where it is for a person. For an IRA
  resume, any entry not shown to be such a prefix of X refuses too, whatever
  its start, name or type, because a fresh run that followed X may have been
  set aside. Nothing read there is used as recovery evidence. *(The rest of this note,
  to "a stated limit", was reworded 2026-12-31, ratified by the supervisor as
  wording only: no refusal changes.)* Where an entry of X's start continued X or
  forked from its history, as above, or cannot be shown not to, or, for an
  IRA, an entry not shown to be such a prefix may be a run that continued or
  followed X, or a person cannot tell, the way on is a fresh run from a
  reconciled baseline (ADR 0019) after every entry is moved to an evidence
  folder outside the state directory: X is never resumed, and moving an entry
  out does not make X resumable. An IRA entry not shown to be such a prefix
  has one other way on. It applies only when every entry of X's start has been
  shown neither to continue X nor to fork from its history, and a person has
  established, from its records, that no run after X released an order or
  recorded a decision: move every entry out the same way and resume X. Beside
  an entry that repeats a key, every move-out, fresh run and resume waits for
  the owner's decision and the engine stays stopped. The engine cannot see a
  log moved out (a stated limit). For `-resume`, this note supersedes "it never reads the quarantine
  folder", "never reads their contents" and "IRA starts are unchanged"
  above; IRA fresh starts are still unchanged.

## Amendment (2026-10-17, accepted by the owner 2026-10-18: re-delivery on request, and an order's lifecycle state)

*Accepted by the owner on 2026-10-18. It adds to §4 and §6 and changes no
owner decision: the engine still never resends anything on its own.*

- **The adapter asks for a committed reply by sending the input again.** An
  input whose ID names a committed group (§2) is answered with the reply
  built from that group and is not applied again, so the same input never
  yields a second order. The reply is byte-identical however often it is
  asked for, before a restart or after one: it is built from the group, and
  its own `recorded_at` is its input's, never the wall clock. A refused
  input's reply is its refusal, repeated. An input sent under a committed
  input's ID with different content is refused and records nothing: an input
  ID names one input. An input that was never committed (refused before it
  was recorded, or the torn tail of §5) has no committed reply and is applied
  as new.
- **§6's "decisions regenerated during the restart are not sent" stands.**
  Resume rebuilds the index of committed replies from the log; nothing is
  pushed to the adapter. After a crash the adapter, which alone knows what it
  received, asks again for the input it holds no reply to. That closes §4's
  in-between state for an order the adapter never received: it is served
  again, unchanged, under the same client order ID.
- **The adapter's obligations.** It keeps the input awaiting its reply on
  durable storage until it has acted on the reply, asks for that input again
  after its own or the engine's restart before sending anything new, sends
  its next input only once it holds the reply to its last, and hands each
  released order marked `send` to the broker once, never one the broker
  already holds under that client order ID (reconnect matching, ADR 0026
  point 1).
- **An order's lifecycle state is read from the log.** *Committed*: its
  `risk.order.released` is in a committed group. *Released*: a later input is
  committed, which by the adapter's obligation above shows it holds the
  reply. *Acknowledged*: the venue's report naming its client order ID is
  committed (`execution.order.lifecycle` version 2, or `execution.fill`
  version 5). No new record type is needed.
- **An order not acknowledged in time is an incident** (ADR 0019,
  "Alerting"): the reporter raises one urgent alert per order marked `send`
  that is not acknowledged within its configured bound of its commit, and,
  once it is acknowledged, a routine notice that it cleared.

## Amendment (2026-10-18, owner decision: the starting book in the Run approval)

A fresh run's first reading after a close must never be adopted as the book
unchecked (ADR 0019, amended 2026-10-18): the IBKR adapter compares it with
the previous close's book, found back through the chain of runs the Run
approvals name. An account's first run has no earlier run, so its book is
stated by the owner instead:

- **`operator.run.approved` schema version 3** adds `starting_book`: the
  holdings in raw shares (strictly ascending, none zero; `[]` when none),
  IBKR's total cash and its currency, as the owner checked them in IBKR. The
  key is required, `null` when the approval states none. Versions 1 and 2
  stay readable and state none.
- **`operator.run.approved` schema version 4** (amendment of 2026-10-22)
  adds `incident_in_force.sale_retired_attempts`: how many of the
  incident's sales back to 98% the approved log, and the approvals before
  it, record as retired as never sent by a retirement the engine applied.
  Each had a client order ID of its own, so the fresh run's next attempt
  takes the next one (ADR 0026, point 2, "Order identity"). It is left out
  when none; the engine refuses an approval stating fewer than the log
  records. Versions 1 to 3 stay readable and state none.
- **`operator.run.approved` schema version 5** (ADR 0019's refinement of
  2026-10-22, "A sale an ended run never sent") adds
  `incident_in_force.sale_settlements`: the IBKR adapter's settlement of
  each of the incident's sales back to 98% the approved log released and
  the adapter never sent, written once that run ended (the log by file
  name, the run, the releasing input, the adapter's evidence, and the
  owner's retirement it amounts to). Each is counted in
  `sale_retired_attempts`; the engine applies each to the approved log by
  its own retirement rule before the fresh run starts and refuses the
  approval for one the log does not bear out. It is left out when none.
  Versions 1 to 4 stay readable and carry none.
- **A first run's approval.** It names no previous log and no final hash,
  states the starting book, and states the boost not latched and no
  incident, since no earlier run had either. Its input ID is
  `operator-run-approved:first-run:<the run's -as-of>:<the payload's
  hash>`, so the run's identity is its approval's, as a fresh run's is. In
  `-mode paper` or `live` an account's first run decides nothing without it
  (`operator approve -first-run -positions ... -cash ... -currency ...`);
  another first run may be given one. A first run cut short before its
  approval was recorded resumes with the same approval, as a fresh run's
  does. A first run's approval given to a directory that holds an earlier
  run, or a fresh run's given to one that holds none, is refused.
- **A fresh run's approval** may state a starting book too: the book the
  owner confirms after a change no fill explains (a transfer, a deposit),
  which then is the latest book the first reading is compared with.
- **The chain.** It ends at a first run's approval or at a run with none;
  the adapter's comparison walks it to its end, however old the runs, while
  its reconciliation of IBKR's lists still reads only the runs those lists
  can show (relay.run_logs).

## Note (2026-10-28): an IRA's approval states its rebalance in progress

The approval's "state in force" was Boost's latch. A momentum run (an IRA)
has no latch; what a fresh run of it cannot recompute is the rebalance in
progress, which ADR 0026, point 5 says a restart sends nothing for until the
owner clears it. So:

- **`operator.run.approved` schema version 6** adds `momentum`, stated by an
  IRA's approval only: `{"rebalance_in_progress": null}` when the approved
  log ends with every order terminal, or the rebalance's decision ID,
  decision time, phase (`sells-working`: its sells working and its buys never
  planned; `buys-working`: every sell terminal and its buys working) and
  every order not terminal. An IRA's approval states `"boost": null`; a Boost
  approval states no `momentum` key and is otherwise unchanged. An approval
  states one strategy's state, never both. Versions 1 to 5 stay readable and
  state no momentum state.
- **The run records what it accepted.** Accepting an IRA approval, the
  momentum run records a decision, `strategy.run.approval-accepted` (schema
  version 1), naming the approval input it accepted (its ID and sequence),
  the account, and the rebalance it carries in (`null` when none). An
  approval it refuses records nothing, and the log commits a refused input
  with no mark of the refusal, so this record is the only evidence of
  acceptance.
- **The engine checks it** against the approved log before it starts, from
  recorded facts only, never by recomputing the run under the running
  build's rules (section 6 refuses that for a resume, and a fresh run is
  often an upgrade): the rebalance the last acceptance record carries in,
  until a clearance the run read names it and exactly its orders; else the
  orders the run released, and the venue's reports, retirements and
  clearances on them, read by the rule the momentum run and the reporter
  read orders by (`event.OrderReports`). A record it cannot decode or
  validate, or holds at a schema version the build does not read, refuses
  the approval ("cannot be read back"), never reads as no rebalance in
  progress; so does a log whose run refused the approval it was given and
  accepted none, since the rebalance that approval named was never carried
  and the state in force is the run's before it, or, when that run was the
  account's first, there is none and the account starts again as a first
  run (`operator approve -first-run -strategy momentum`). An approval
  stating none where one is, or one the
  log does not hold, is refused, and so is a Boost-shaped approval for a
  momentum configuration, or an IRA one for Boost. When the approved log is
  a start cut short and no earlier run holds more, its own configuration is
  the state (no rebalance in progress); in `-mode paper` or `live` that
  start is resumed with its first run's approval, and an approval stating
  no starting book is refused.
- **The fresh run holds**: it withholds every decision as
  `rebalance-in-progress`, planning nothing, until the owner's
  `operator.rebalance.cleared` names that rebalance and exactly its orders;
  the next decision time then decides afresh (target-weight rules version
  1.27.0). `operator approve` reads the strategy from the log and writes
  either shape; `-first-run -strategy momentum` writes an IRA's first run's.

## Amendment (2026-11-21): Turtle and the LEAN backtest path are retired

Under [ADR 0029](0029-strategies-plug-in-through-one-interface-and-turtle-is-retired-to-history.md), Turtle and the LEAN backtest path are retired to history. The
durable log stands for every live strategy. Moot: "a Turtle configuration,
which declares none, runs only as a backtest", and the LEAN adapter's
end-to-end test as a user of `-mode backtest`. Whether `-mode backtest`
stays, and for what, is decided in the change that removes them.

## Status note (2026-12-15): the engine checks its adapter's identity

The decision is unchanged. The 2026-10-17 text above calls the live engine's
configuration naming its adapter "still to be built". It is now built: see ADR
0025's status note of the same date.

## Amendment (2026-12-15, accepted by the owner the same day: a clean stop marks its log)

*Accepted as proposed, all four points. It supersedes the "Not
decided here" bullet of the 2026-10-17 amendment, whose text is kept, and
amends §2 (the log may end in a marker), §3 (one more write and flush), §5
(one more ending a log may have), §6 (one more refusal) and the amendment
"Abandoned resume attempts" (one exception). It changes no owner decision:
it makes the engine enforce "a crash resumes; every other restart is a fresh
run", which today rests on the owner picking the right flag.*

**What the owner ratified:**

1. When the engine is asked to stop and finishes everything properly, it
   adds a short "stopped" mark to the very end of its log. A crash, a kill,
   or an engine that stops itself with an error leaves no mark.
2. `-resume` refuses a log with that mark and says to start a fresh run with
   the owner's approval. There is no override.
3. A resumed run that is stopped cleanly before it does anything new still
   counts as a run. Today the engine ignores it and offers the older,
   crashed log for resuming, which would get round the refusal.
4. A log without the mark is treated exactly as today.

**The gap.** SIGTERM leaves a log that looks like a crashed one, so
`-resume` of it is accepted and the owner's approval of a fresh run is never
asked for.

### The marker

- **What.** The last bytes of a cleanly stopped log are one fragment, with
  **no newline after it**, naming the log's last commit:

  ```
  {"stopped":{"sequence":M,"record_hash":"sha256:..."}}
  ```

  `M` and the hash are the last commit's own, so the bytes are fully
  determined by the log before them. The fragment states no time and no
  reason.
- **When.** It is the last thing the engine does: the socket is closed, any
  decision still running has finished and its group is flushed, the journal
  is installed and its directory flushed, and the run is reported. Then the
  log's own writer appends the marker in one write and one fsync, under §3's
  rule: a log that has already failed takes no marker, and a failed marker
  is never retried.
- **What counts as a clean stop.** The process was asked to stop (SIGTERM or
  SIGINT; a normal server shutdown is a SIGTERM) and would otherwise exit
  with no error. A journal on disk is not enough: the engine also writes one
  when it stops itself with an error, and that run gets no marker.

  | How the run ended | Marker |
  | --- | --- |
  | SIGTERM while idle | Yes |
  | SIGTERM during an input | Yes. If the engine had begun applying the input, its group is flushed first; if not, nothing of it is recorded. The adapter gets no reply; the fresh run's procedure settles that, as today |
  | SIGTERM while operator or Flex records are delivered ahead of an input | Yes: the records already taken are in the log, and the rest wait for the next start. Only if the signal lands in the instant before a record is applied does the engine exit with an error, and then No |
  | SIGTERM before a start, or a resume's copy, is complete | No: the engine exits with an error, and a partial copy stays an abandoned attempt |
  | SIGTERM while a resume applies the last copied input | Yes: the copy finishes, and the engine opens its socket and stops. If the resume still has an approval to record, No: that is refused and the engine exits with an error |
  | SIGTERM after the engine has begun stopping itself with an error | No: it still exits with that error |
  | SIGTERM of a run that is Halted, Degraded, or deciding nothing more after a decision passed its deadline | Yes: these states do not end the process, and the stop is deliberate |
  | The engine stops itself with an error (a failed log write, the record bound, an adapter it was not configured for) | No |
  | The journal could not be written, or its directory not flushed | No; the engine exits with an error |
  | SIGKILL, including systemd's after its stop timeout, out of memory, a panic, a power cut | No |
  | The log holds nothing past its configuration | No: it decided nothing, and the existing cut-short rules already say how it restarts |

- **If writing the marker fails**, the engine exits with an error that says
  the journal was written and the log may not be marked. The log then reads
  by what reached the disk, below.

### How it is read

- §5's torn tail gains one exception: when no record follows the last commit
  and the final fragment is **exactly** the marker's bytes for that commit,
  the log is cleanly stopped and has no torn tail. `RecoverLog` reports that
  as a fact of its own beside the committed groups.
- Any other final fragment is a torn tail, as today, so a crash part way
  through the marker leaves a log that reads as crashed, with every
  committed group intact. Bytes after the marker, a newline included, are
  damage, as today: the engine writes none.
- The two possible mistakes are not equal. A marker lost to a crash gives
  today's behaviour. A marker that survives a failed flush costs the owner
  an approval and loses nothing, since everything was committed before it.
- `RecoverLogStart` follows the same rule when a log is shorter than the
  groups asked for and it reads to the end: it reports a clean stop, never a
  torn tail. When it stops earlier, it reports neither. The dashboard and
  the reporter ask for two groups, and a marked log holds at least two, so
  they stop before the marker. The latest-run rule reads logs whole where
  the marker matters.

Note (2026-12-25): a complete line that repeats a key, at any depth and in any spelling encoding/json merges, is refused whole as its own refusal: stop for a person, keep the log unchanged, never quarantine. The writer is unchanged; bytes the reader does not decode (an incomplete or oversized header or line, a torn final fragment) keep their outcome above.

Note (2026-12-25, second): the reader also walks, for a repeated key, the bytes it keeps of a line it does not decode in full: an incomplete or oversized header or line, a final fragment, and bytes after the marker. The walk runs across successive JSON values, up to its first failure. A complete key token that repeats one before it, or a key outside ASCII, refuses the log as a repeat: stop for a person, keep it unchanged, never quarantine. This holds ahead of a torn tail, a clean stop and damage. A marker-shaped fragment that repeats a key is therefore never a torn tail. Bytes after the walk's first failure, past the kept prefix of an oversized line, or after a damaged line are not inspected. Those bytes, and bytes with no repeat, keep their outcome above. A final fragment longer than the line bound is damage, not a torn tail: the writer never writes such a line. The bound is on a line, not on a group, which is written in one write. A power loss on a filesystem that persists the file's extension before its data (§5) can therefore leave a zero-filled region with no newline longer than the bound; it is refused as damage too, failing closed, and recovered by the steps for an unrecoverable log. That damage never loosens a committed refusal's stop for a person: the engine and `operator approve` both stop on the refusal, the log kept where it is.

### Why it is not a record

It is not an input (no adapter or owner sent it, and it would spend a
sequence number the adapter counts) and not a decision (no strategy rule
produced it). It has no sequence of its own, is not chained, and is in
neither the journal nor the recovered entries. So `journal.Resume`, the
final record hash an approval names, the journal's bytes and shadow replay,
all computed from committed records alone, are unchanged. It is not proof
against editing: it can be removed by hand without breaking the chain, which
gives today's behaviour, or added by hand, which only costs an approval. The
service journal remains the record of how the process ended.

### Resume, abandoned attempts and approvals

- **`-resume` of a log ending in the marker is refused**, in every mode,
  before a new log is created. The message names the log, says its run was
  stopped cleanly and did not crash, and gives the step: start a fresh run
  with a new `-log`, a new `-as-of` and `-approval` naming this log
  (`operator approve -log <log>`; runbook, "Start a fresh run after an
  earlier one"). Nothing overrides it.
- **Which refusal comes first.** Outside a backtest, a log that holds no
  record, is an abandoned attempt or is not the latest run is refused for
  that, as today. The marker refusal comes next, so it speaks only of the
  latest run. It comes before the checks of the approval and of the build,
  configuration and `-as-of`, because their advice (resume with other
  settings) would be wrong for a marked log. A backtest has no latest-run
  check, so there the marker refusal comes first.
- **No refusal suggests resuming a marked log.** Those that today say to
  resume the latest run (an abandoned start, an abandoned attempt, a log
  that is not the latest, a fresh run with no approval) say to start a fresh
  run with `-approval` when the latest run is marked. The refusal of a
  `-log` that already exists does the same when that log is marked.
- **A log ending in the marker is never an abandoned resume attempt.** The
  rule above calls a newer log whose records are a prefix of an older one's
  an attempt, and an equal log is such a prefix. So if A crashed, B resumed
  it, and B was stopped cleanly before any new input, B is set aside today
  and the engine offers A for resuming, which would bypass the refusal. The
  marker proves B finished its copy and ran, so B is a run, and here the
  latest. The prefix comparison itself is unchanged: it compares committed
  records, and the marker is not one.
- **Approvals are unchanged.** They name a log by file name and final record
  hash, and the marker alters neither. A fresh run after a crashed log is
  still allowed.

### Other readers, older builds and older logs

- **Older logs** have no marker and keep today's behaviour exactly,
  including that a clean stop made by an older build can still be resumed by
  that build. The runbook's judgement still applies to them.
- **Older readers accept a marked log**, because §5 already allows a final
  fragment with no newline. Go programs (engine, operator, reporter,
  dashboard, journal-query, shadow replay) recover every committed group and
  report a torn tail. The Python reader that the IBKR adapter and the data
  job share never reads an unfinished last line, so it needs no change.
- **What an older reader gets wrong** is wording and naming: it calls the
  marker a torn tail, and an older `journal-query reconcile` refuses the log
  as cut short. In the A and B case above, an older dashboard or reporter
  also names A, not B, as the current run; the records shown are the same.
  Install the readers no later than the engine.
- **Rolling the engine back is safe.** The older build finds the latest run
  and checks an approval as before. It cannot resume the newer build's log,
  since no run resumes across builds. It does not know the abandoned-attempt
  exception, so in the A and B case above it wants the approval to name A,
  whose committed records are the same.

### systemd

`ti-engine@.service` has `Restart=no`, and no engine starts at boot, so
nothing restarts an engine after a clean stop. The owner's next start passes
whatever `TI_RESTART_ARGS` holds in `run.env`. A `-resume` chosen by mistake,
or left from an earlier crash, is what the refusal catches. No unit changes.

### Alternatives rejected

- **A complete line, with its newline.** Every existing reader refuses an
  unknown line as damage. After a rollback the older engine would refuse
  every start and send the owner to quarantine a good log, and an older
  adapter could not read the run it has to settle.
- **A new log version.** Refused by every older reader for the whole run,
  not only after a stop.
- **An ordinary committed record.** Older readers accept it, but it spends a
  sequence, changes the final record hash, and puts an input no one sent
  before the strategy, the journal and shadow replay.
- **A marker file beside the log.** Older readers ignore it, but it can be
  parted from its log by a copy, a restore or the move to quarantine.
- **Infer it from the journal at `-out`.** The log does not name that path,
  and the journal can be installed by a run that then exits with an error.
- **Ask systemd how the unit ended.** That is not in the evidence, does not
  survive a move to another machine, and the engine also runs without it.

### What stays undecided

- A log with no marker does not prove a crash: an older build, a failed
  marker or a stop that overran systemd's timeout leaves none. `-resume`
  still accepts it, guided by the runbook.
- Whether the dashboard or reporter should show that a run ended cleanly.
- Whether the stop should record who asked for it, or when.

## Status note (2026-12-15): `-mode backtest` is removed

The mode left `cmd/engine` with the Turtle composition (ADR 0029, point 4),
so `-log` is required in every mode, and every fresh run after an earlier one
needs the owner's approval. Nothing changes for dry-run, paper or live.

## Note (2026-12-17, approved by the owner): a refused venue report is marked in the log

The 2026-10-28 note above says the log "commits a refused input with no mark of
the refusal". From rules version 1.43.0 that holds for a refused approval only.
A fill, order status, retirement or clearance the engine refuses is followed by
a `strategy.input.refused` record naming it and the reason. A refused
approval still records nothing, so `strategy.run.approval-accepted` is still the
only evidence of acceptance. ADR 0026's note of the same date records the
owner's decision on reading a later true report.

## Note (2026-12-17): a report counted before the engine failed is not a refusal

This only makes things stricter. No trading rule, size or setting changes.

- **Two outcomes, told apart.** A fill, order status, retirement or clearance
  that a check refuses before the engine changes its books is recorded as
  `strategy.input.refused` version 1, as before. From rules version 1.44.0 an
  error after the engine has changed its books is recorded as version 2 of that
  record, with `"outcome": "processing_failed"`, the input's ID and type, and the
  reason. The code sets which it is where it changes the books, never from the
  error's words.
- **A version, not a new type.** A reader built before this note finds a version
  it does not read and fails closed (ADR 0015). It would pass over a type it
  does not know, and read the report as if nothing had happened.
- **The engine stops for a person.** It answers the adapter, applies no further
  input and exits with an error. `-resume` refuses a log holding the record.
- **No reader takes such a report as uncounted.** Every reader that counts
  nothing from a refused report treats this one as "state needs investigation"
  and fails closed. The check of the holdings after the close doesn't read the
  record, and still counts the fill.
  The reporter's pages about a sale ("sell incomplete" and "sell ended") count
  the report too, so that none asks for shares already sold to be sold again.
  They decide nothing, and the reporter still pages that the orders can't be
  read.
- **A log of rules 1.43.0 can't tell the two apart.** There a version 1 record
  may stand beside a report the engine counted.

This also corrects the note above. It says the log's silence about a refusal
"holds for a refused approval only". In fact only the four report types named
there are marked: any other input the engine refuses, an approval among them, is
in the log with no mark.

## Note (2026-12-26, stricter, fail closed; ratified by the supervisor): a refused broker snapshot or reconciliation stops the run

This only makes things stricter. No trading rule, size or setting changes.

- **Two more marked inputs.** From target-weight rules 1.46.0 a broker snapshot
  or reconciliation the engine refuses is followed by a `strategy.input.refused`
  version 1 record, as a refused fill is (`event.RecordsRefusal`).
- **Every such refusal stops the run.** The engine returns a
  `ProcessingFailedError` with `Refused` true (`event.RefusalStopsRun`). It
  applies no later input and exits with an error for a person to investigate
  (see the restart manual, "When the engine refuses a broker snapshot or
  reconciliation").
- **An ambiguous payload stops the run too.** From target-weight rules 1.50.0
  (Momentum's rules, 1.51.0) so does any of the six input types with a payload
  that repeats a key, states a key outside ASCII, or nests deeper than
  `event.LivePayloadKeyDepth`, at any depth (`event.RefuseAmbiguousPayload`).
  Rules 1.49.0 refused only a top-level repeat in a broker snapshot or
  reconciliation. A fill or lifecycle report so refused still names the orders
  it may be about. The mark of a too-deep payload is never durable: the recording
  fails and the run stops on that failure.
- **What it corrects.** The two notes of 2026-12-17 name only four report types
  (a fill, an order status, a retirement and a clearance). Six input types are
  marked, and a refusal of the two added here stops the run. So does an
  ambiguous payload of any of the six, from the rules above.
- **No state record.** Once ADR 0030's state record exists, a refusal that stops
  the run writes none. Every state reader then stops as on a processing failure
  (ADR 0030, section 3).

## Note (2026-12-26, owner decision): the state record joins every group

*Accepted by the owner on 2026-12-26 with ADR 0030 (its §7, decision 2).
It amends the "An order's lifecycle state is read from the log" bullet of
the 2026-10-17 amendment, whose text is kept.*

- **One more record in every group.** That bullet says no new record type
  is needed. Once ADR 0030's state record is installed, the engine also
  writes it into the group of every input after configuration, last in
  the group. A
  processing failure and a refusal that stops the run write none (ADR
  0030, sections 1 and 3).
- **The reply is unchanged.** The state record is filtered out of the
  reply in one place, on first delivery and on re-delivery, so the reply
  is byte-identical to the reply without it. The committed group stays
  whole. The adapter's obligations do not change.
- **The lifecycle states keep their definitions.** *Committed*,
  *released* and *acknowledged* are read as that bullet says. Which
  readers move to the state record is decided in ADR 0030, section 5.
