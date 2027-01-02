# Shadow replay: does a new build decide the past as the old one did?

## What it does and why it exists

Before a new engine build is installed, you approve a fresh run on it
([restart](restart.md); [durable-log runbook](../runbooks/durable-log.md),
"Upgrading the build"). The shadow replay tells you, at that moment,
whether the new build would have decided every session the server has
already run exactly as production did.

It works because the engine writes down every input it reads, each
followed by the decisions it made from it, in its durable log (ADR 0027),
and decides from those inputs alone. So the new build, the **candidate**,
is given a copy of each log's inputs, in order, and decides again. Each
record it makes is compared with the record production wrote:

- the targets decided each session (`strategy.targets.decided`);
- the orders planned, and the ones skipped and why;
- the risk gate's outcome for each order: released, refused, and the
  kill switch;
- every state change (Normal, Degraded, Halted), reconciliation finding and
  alert record.

Every record the engine writes as a decision is compared, field by field.
The candidate must use the strategy ID from the recorded configuration.
Its configuration input and every decision must carry that ID and the
exact rules version the candidate was composed under (ADR 0016), even
when the log records older rules. The replay ignores the build's name
and each decision's running number so one change is reported once, even
if it shifts every later decision.

This replaces a second "UAT" server. IBKR allows one session per login, a
second server would split the free market-data allowance and cost money
each month, and weeks of live running on it would cover fewer sessions than
the logs already hold, month-ends included. The replay re-decides every
real session to date in minutes. It checks decisions and candidate
refusals in every log under the rules version production runs now.
Logs under older rules have narrower checks (see "Logs recorded
under older rules" below). Right after a rule change that can be a short
span; the report names each account's first and last gated session. The
pre-install comparison runs on the Mac mini or in CI. The [IRA month
rehearsal](#rehearsing-an-ira-month) runs on the trading server. Both
read copied logs and need no IBKR login or market data.

It is `ti-engine shadow-replay`, a subcommand of the engine program itself,
so the build you test is the same commit as the build you install,
re-deciding through the same composition the engine uses to run
(`cmd/engine/shadow.go`, `internal/shadow`). For the pre-install check the
Mac mini builds for macOS on Apple silicon. The server installs the
release's Linux x86_64 program, built from that commit by `release.yml`.

## Running it

On the Mac mini, in a checkout of the candidate (the commit you are about
to install), while the old engine is still running: the logs of finished
runs never change, and the running one's copy is replayed up to its last
commit:

1. **Build the candidate:** `make engine`, which writes `bin/ti-engine`
   stamped with the commit.
2. **Copy the logs off the server, read-only,** into a folder per account
   outside the repository and outside iCloud. The logs name the real
   accounts, so they never go into the repository or an issue. For example:

   ```sh
   mkdir -p ~/shadow/boost
   ssh <server> "sudo -u ti-trader sh -c 'cd /var/lib/trend-investing/engines/boost && tar -cf - *.log'" | tar -C ~/shadow/boost -xf -
   ```

   and the same for `trad-ira`. Nothing on the server is changed. A copy
   taken while the engine runs can end exactly between two decisions, which
   looks like a shorter log; check that each account's last session in the
   report is the most recent close (or that each copy's size matches the
   server's `ls -l`), so no recent session goes uncompared.
3. **Run it** against every copied log (a folder is read for its `*.log`
   files):

   ```sh
   bin/ti-engine shadow-replay ~/shadow/boost ~/shadow/trad-ira
   ```

   With declared differences (below), add `-expected <file>`; run from the
   candidate's root, or name it with `-repo <folder>`.

   A folder is listed by its literal name: characters such as `[` or `*`
   in it select nothing, and every entry named `*.log` is read, hidden
   ones included, in name order. Quote such a name so the shell passes it
   unchanged, for example `bin/ti-engine shadow-replay 'logs[1]'`; an
   unquoted `logs[1]` is expanded by the shell to `logs1` when that exists,
   and the engine then reads that folder instead. An entry named `*.log`
   that is not a regular file (a folder, a named pipe) fails the replay,
   and so does one that is a symbolic link, to a regular file or to
   nothing, with `the log is a symbolic link in the folder`: a link leads
   through paths the replay does not hold, so copy the log itself into the
   folder. A named pipe or
   device given directly as an argument, whatever its name, fails the
   replay the same way.

   The logs are taken one at a time, in that order: each is found, opened,
   checked, read and closed before the next is found, so a replay of many
   logs never holds more than one open. The opened file must be a regular
   file, and the very file at that path once it is open: the path is looked
   up again while the file is held open, and a path replaced between the
   open and that look fails as `the log was replaced while it was opened`;
   a replacement that cannot itself be looked up or opened (a link to
   nothing, say) fails with that error instead, as `the log cannot be
   read`. The log is read only through the opened file, so a path replaced after
   that changes nothing read. A path replaced between being found and being
   opened, by a named pipe or a device, fails as `not a regular file`; by
   another file, as `the log was replaced since it was listed`, unless the
   file system gives the new file the old one's identity (its inode), when
   it is read as the log then at that path; it is still checked once it
   has been read, as every log is (below): its size and modification time
   must be those listed and the bytes read must be that size, or it fails
   as `the log changed while it was read`. None of the files refused at the
   open is read, and a refusal at the folder's listing or open (a linked,
   non-regular or unreadable entry, a folder replaced since it was named or
   while it was listed, a folder that cannot be listed) or at the check
   against the held folder (below) also leaves its files unread. The open
   never waits on a named pipe. A log replaced before it
   is reached, while an earlier one is replayed, is read as the log then at
   that path.

   A log changed in place while it is replayed fails as `the log changed
   while it was read`: once it has been read, its size and modification
   time must still be those it was found with, and the bytes read must be
   that size. The log is then read a second time from the same open file,
   and the two reads must hold the same bytes (their SHA-256 digests are
   compared). So a log cut while it is read and restored also fails, even
   one grown back to its length with zeros that would read as a torn tail.
   A copy cut back to an earlier commit reads as a whole, shorter run, so
   without these checks it would pass with its later sessions never
   compared.

   **Known limit.** A log that passes was read whole twice with the same
   bytes, and its size and modification time matched when it was found,
   once both reads had ended. That is all the replay can show. A change
   that neither read saw passes if the size and modification time are put
   back by then. Examples: an edit present during both reads and undone
   later, an edit made and undone between the two reads, or a log cut back,
   grown back with zeros, and restored only after the second read. Copy
   the logs into a folder nothing else writes, and do not change them
   while the replay runs. Shadow replay is read-only evidence, not a
   trading path: it never sends an order or changes a log. The replay that
   gates an engine install reads the committed synthetic logs in GitHub's
   runners (see [In the release and nightly on
   main](#in-the-release-and-nightly-on-main)), which nothing changes
   mid-read. The IRA dry-run gate replays one copy of the log in a private
   folder only the SSH user can write, and checks its hash before and after
   the replay ([the runbook](../runbooks/missed-rebalance.md#replay-and-check-the-selected-run)).
   These checks cannot see every change made while the logs are read,
   whatever its cause: a program writing to the folder at the same time, or
   an edit whose modification time falls within the filesystem's timestamp
   resolution of the one listed, can leave the size and modification time
   matching. Keeping the folder private and unchanged during the replay is
   what rules those out.

   A folder named through a link is opened as a folder only (a named pipe
   put in its place is refused at once, never waited on), and the folder
   opened must be the one the argument named when the replay looked it up:
   a folder, or the link naming it, replaced between that look-up and the
   open fails with `the folder cannot be read: the folder was replaced
   since it was named`, and nothing in it is read, unless the file system
   gives the new folder the old one's identity (its inode), when it is
   listed as the folder then at that path; each of its logs is still
   checked against the held folder, and read again once recovery has
   read it to its listed size, as every log is. It is held open
   while its logs are read, so a replay holds that one folder and one log
   open at a time; its entries are read through a second open of the same
   path, which must be the same folder and is closed once they are read.
   Each log, once opened, must be the entry of that name in the held
   folder, looked up through the held folder and not through the path, and
   that entry must not be a link. A link pointed at
   another folder after the listing, whether left there or pointed back
   before the check, fails each log read through it with `the folder was
   replaced since it was listed` (or, if the held folder no longer has an
   entry of that name, `the log is no longer in the folder listed`, or, if
   that entry is now a link, `the log is a symbolic link in the folder`),
   so another folder's log of the same name is not read in its place. An
   entry in the other folder that is the very file listed (a hard link to
   it, or a link to it while the held folder's entry is still that file) is
   read as that file: the bytes read are the listed log's own.

A log may end in a **torn tail**: the part after its last commit that a
crash left, or the end of a copy taken while the engine was writing. It was
never committed and none of its decisions was released, so the replay
re-decides the committed records before it, exactly what a resume trusts
(ADR 0027), and says so: `left out a torn tail of N byte(s) at byte M`. A
log damaged in any other way (cut inside its header, a broken record hash
chain) fails.

## Rehearsing an IRA month

For the [IRA dry-run gate](../runbooks/missed-rebalance.md#rehearsing-a-month),
[replay a private copy of the selected log on the server](../runbooks/missed-rebalance.md#replay-and-check-the-selected-run)
with `/opt/trend-investing/bin/ti-engine shadow-replay`. Leave services
running. Require PASS with no declared differences, identical full versions
and no refused inputs. Replay uses the recorded start time. A Mac mini
replay is an optional early check and cannot satisfy the gate.

If the installed build predates the subcommand, also run the same tag's
verified Linux release binary on the server against that copy. Record the
exception and both results. Without a same-tag server PASS the gate stays
pending.

A PASS can reproduce a withheld decision or an order refusal exactly.
Also run `go run ./scripts/ira-month-check` on the Mac mini using the same
frozen log, installed configuration and approval history. Keep the original
modification times. On a crash resume, the helper sets aside the crashed
logs and abandoned copies whose headers match and whose committed records
exactly match the start of the selected log (ADR 0027 §6). A clean stop
rules out a resume. If an earlier run remains, the approval must name the
latest one and its final committed hash. Only a first dry-run can omit
approval or use a first-run approval. A configuration-only
start carries no new state, so the helper checks the approval against the
last earlier run with state. Require a clean month-end with no withheld
picks or refusals for that decision and explicit `send=false` on every
release in the run. Only Richard signs the gate.

## In the release and nightly on main

The server installs the release's Linux x86_64 program, not the Mac mini's
build, so that program is replayed too, in GitHub's runners, before anyone
can install it. Both runs below take the program to replay from
`scripts/shadow-replay/engine-program.sh`, which finds `ti-engine` in
`ti-release`'s list, whatever other programs move with it. If the list
cannot be read, or does not have `ti-engine` exactly once with the class
`engine`, the run fails and nothing is replayed or published.

Both runs require the engine to exit 0 and print **exactly one verdict**
as the last line of its report. `scripts/shadow-replay/verdict.py` checks
the full PASS line from `internal/shadow/report.go` (a Go test feeds it this build's own report, so the two cannot drift apart unseen), including the session
and log counts, the exact match or count of declared differences, and the
optional note about logs recorded under older rules; each count must be one
the engine can print (1 up to 9223372036854775807, with no leading zero). A missing or truncated
verdict, any other line in which `PASS` or `FAIL` comes before any letter (well formed or not, whatever spaces or punctuation precede it), anything after the verdict, or a report holding anything but printable ASCII (space to tilde), tabs and the "…" (U+2026) the engine writes, other than the newlines between lines (a carriage return, a terminal colour code, a NUL byte, an accented or look-alike letter or a character that shows as blank, for example)
fails the replay, even if the engine exited 0. The report is read from the
engine's standard output alone; its standard error is printed as messages
and fails the replay if any of its lines is a verdict line by the same rule, or if it holds such a character. So apart from the "…" that marks a shortened value or a masked account, the report and standard error must be printable ASCII: any other non-ASCII character anywhere in them, such as an em dash or an accented letter in a declaration's reason or a path, fails the replay with the unreadable-text reason.

- **In the release.** The release workflow (`release.yml`) builds the
  programs, then replays the logs with the engine it just built, before it
  attests or publishes anything, and publishes the result with the release:
  `shadow-replay.txt` (the replay's checks and messages, then the
  engine's report, each under its own heading, then one last line, `PASS`
  or `FAIL`) and its checksum, `shadow-replay.sha256`
  (`scripts/shadow-replay/write-release-result.sh`). The attestation covers
  both. The writer checks the engine's report again, the same text the
  nightly run checks (not the checksum lines printed before it, which it
  records too), and appends `PASS` only when the replay exited 0 and the
  report passes the same check. Otherwise it
  records `FAIL`, even if the replay could not run. The writer exits 0
  after recording either result.
  **A FAIL blocks the engine, and `operator`, which moves with it, and nothing
  else.** The release is still
  published, and `sudo ti-release <tag>` installs the other programs from it
  whatever the result says: it keeps the two files with the build on the
  server, in `/opt/trend-investing/releases/<tag>/`, and does not judge them. `sudo ti-release --engine <tag>` installs
  nothing unless the result is there, matches its checksum, is attested for
  the tag's commit and ends in `PASS`. A release made before results were
  published has none, so its engine is refused too.
  A step that hangs is stopped after 10 minutes (the replay takes under a
  second), and that, or a result that cannot be written, does fail the whole
  release: nothing is published. A FAIL opens an issue in this
  repository titled "Shadow replay FAIL: the release's engine is held back",
  or adds a comment to the one already open; it does not page. You also see
  it in the file, in the run's summary, and when `--engine` refuses.
  A retry replays the same tag's tree, so a FAIL stays a FAIL for that tag.
  The fix, or the declaration, is merged as a new change: a merge that
  changes the committed logs, their declarations or any of the four scripts
  (`engine-program.sh`, `replay-committed-logs.sh`, `verdict.py`,
  `write-release-result.sh`) is tagged like a
  program change, so it gets a new tag and its own release, with no hand
  tag needed.
  **There is no override in `ti-release`.** The one exception to a missing or
  failed result is a fresh shadow replay on the Mac mini, above, recorded in
  the install note. `ti-release` cannot read that note and has no way to
  install the engine on it, so in practice the engine waits for a release
  that says `PASS`. `sudo ti-release --engine --rollback` makes the same
  check on the result kept with the previous build, and changes nothing
  unless it is there, matches its checksum, is attested for that release's
  commit and ends in `PASS`. The hand-installed build (`initial`) is the one
  exception: it was never a release, so it has no result. A release made
  before results were published has none either. One installed without
  `--engine` by a `ti-release` from before this check, or whose result files
  failed to download, has none kept. A rollback to any of these engines is
  refused; the runbook says how to fetch a result that failed to download,
  and how to put an engine back by hand
  (`docs/runbooks/lightsail-deployment.md`, "Rolling back").
- **Every night on main** (`shadow-replay-nightly.yml`, 06:30 UTC, or
  started by hand), main's own Linux program is built the same way and
  replayed the same way. A merge that changes a release program is tagged
  and its release replays first, straight after the merge, so the nightly
  adds the merges that get no tag (a change to `deploy/build-engine.sh` or
  the `Makefile`, say) and any change in GitHub's runner or the toolchain.
  It reads and builds only. A failed replay, including an invalid report,
  fails only the nightly run.
- **On full CI runs**, the engine test
  `TestTheCommittedShadowLogsPassOnThisBuild` replays the same logs with the
  build under test. This includes pushes to main and ready pull requests
  that change any of the [manual chapters the engine tests read or
  runbooks they quote](ci.md), including this chapter. Drafts and
  docs-only runs skip the engine tests. Ready docs-only pull
  requests still run all nine deploy shards and `deploy-amd64`.

The report is in each run's log and its summary page, followed there by
the check's own result (`Result of this check: PASS` or `FAIL`, with the
reason for a FAIL), so a report that ends in PASS but was rejected shows as
a FAIL.

**The logs it replays are synthetic, not the server's.** The server's logs
name the real accounts and hold real prices, which never go into the
repository. So CI replays logs the real engine recorded from invented
inputs, for accounts named `joint` and `trad-ira` (and one paper run for
the invented paper account `DU0000000`, a placeholder, not an account of
this project), committed in
`cmd/engine/testdata/shadow-replay/` as `<strategy>-<rules version>.log`,
with Boost's long run as `boost-<rules version>-long.log`, each
strategy's run from a held book as `<strategy>-<rules version>-held.log`,
each strategy's run whose order the risk gate refuses as
`<strategy>-<rules version>-refused.log`, Boost's paper run with fills as
`boost-<rules version>-filled.log`, Boost's run that moves to Halted as
`boost-<rules version>-halted.log` and Momentum's run under the
cash-account rule as `momentum-<rules version>-cash.log`:

- **Boost, 30 sessions** (dry run): the 200-session trend is never ready,
  so every decision is the 98% weight; one buy planned and released with
  send false.
- **Boost, 260 sessions** (dry run): the trend is ready from session 200,
  so it holds the boost to 147%, the latch and the exit below the 5-day
  mean.
- **Boost from a held book, 3 sessions** (dry run, rules 1.40.0 on): the
  account opens holding 15 SPY, 150% of net liquidation, above the 98%
  weight, so the first decision plans and sizes a sale of part of it, and
  the next two keep the target in force and plan nothing.
- **Momentum, one month** (dry run): one rebalance decision from an empty
  book, with two buys.
- **Momentum from a held book, two month ends** (dry run, rules 1.40.0 on):
  January is risk-on and February risk-off, with half the momentum sleeve
  in the Treasury fund. Both months hold a [glide](glide-path.md) share
  (the birth month is invented) and its bond funds. January sells whole a
  holding with no target and leaves alone one inside the 25% rebalance
  band; February also trims two holdings above their weights. Both months'
  buys are planned after the sells end.
- **Boost refused, 3 sessions** (dry run, Boost rules 1.50.0 on): the
  first session's mark is recorded 10% above its close, outside the 5%
  price band, so the gate refuses the buy (`price-band`) and the account
  moves to Degraded (`risk-limit-breached`, SPY in its scope). The next
  two sessions decide the same 98% target and plan nothing: a buy refused
  while the account is not Normal is not planned again
  ([states and kill switch](states-and-kill-switch.md), "The three
  states"; [boost](boost.md), "A refused or unfilled order is planned
  again (re-plan)").
- **Momentum refused, one month** (dry run, Momentum rules 1.52.0 on):
  the one-month run above, with AAA's month-end mark recorded 10% above
  its close. The gate refuses the buy of AAA (`price-band`), the account
  moves to Degraded with AAA in its scope, and the buy of CCC that follows
  is refused because a Degraded account allows no buy
  (`engine-degraded`). Nothing is released.
- **Momentum under the cash-account rule, two month ends** (dry run,
  Momentum rules 1.52.0 on): the configuration states
  `execution.cash_rule` `cash-account` with `account_type` `cash` and
  fractional shares, the only share rule it pairs with ([ADR
  0026](../adr/0026-target-weight-strategies-decide-targets-and-limits-are-checked-outside-them.md),
  amendment of 2026-12-25). The account opens holding AAA and CCC beside
  cash. January is risk-off, so its halved weights sell part of CCC (73
  of its 200 shares) and would buy AAA, held below its weight, and the
  Treasury IEF: a rebalance that sells, so both buys are recorded skipped
  as `cash-account-sold` and only the CCC sell is released. February is
  risk-on: it plans one buy, of AAA, and no sell, CCC being inside the
  rebalance band, and that buy is planned and released with no skip.
  Nothing fills, so the run holds no unsettled sale proceeds.
- **Boost filled across a restart, 3 sessions** (paper, Boost rules 1.50.0
  on, account `DU0000000`): session 0 releases one buy of SPY to send. The
  venue reports a partial fill of half of it; the engine then crashes, its
  log holding that one fill, and is resumed from its log
  ([restart](restart.md), "Resuming after a crash"). The partial fill
  then arrives again (the same fill ID and payload, under another input
  ID), which changes nothing, and the venue reports the rest. That second
  copy is a second input, which the engine reads as the execution it read
  before, by its fill ID, and counts once ([ADR
  0019](../adr/0019-broker-reconciliation-is-an-input-and-unexplained-differences-halt.md),
  "Explained means", points 3 and 4). It is not the re-delivery of ADR
  0027 (amendment "re-delivery on request"), the same input sent again
  under its own ID, which gets the saved answer and is never journalled
  again, so no log holds one. The IBKR adapter does not send this shape:
  it stops at start on two fills under different input IDs naming one
  execution ([IBKR adapter](ibkr-adapter.md), "One execution under two
  input IDs"). The log pins the engine's own count behind it. A reconciliation holding the
  whole order follows, classified `explained` by the two fills, each
  counted once, with the action `continue`. The log committed is the
  resumed run's, which begins with a copy of the crashed one (ADR 0027
  §6). Sessions 1 and 2 close on a snapshot holding the whole order: no
  state change, nothing more planned.
- **Boost halted, 3 sessions** (dry run, Boost rules 1.50.0 on): before
  session 0's close, and so before the first decision, a reconciliation as
  of the book's snapshot arrives whose positions could not be read. An
  unavailable component is not zero, so the reading is unverifiable, for
  that reason alone, and the whole account moves to Halted
  (`reconciliation-unverifiable`, no scope). The first decision's buy of
  SPY is then refused (`engine-halted`) and nothing is released
  ([states and kill switch](states-and-kill-switch.md), "The three
  states").

What the committed logs cover, by log:

| Covered | Log |
|---|---|
| A risk-gate refusal for the price band (`risk.order.refused`, `price-band`) | `boost-1.53.0-refused.log` (SPY), `momentum-1.52.0-refused.log` (AAA) |
| A safety-state change: Normal to Degraded (`strategy.engine.state`, `risk-limit-breached`, the refused instrument as its scope) | `boost-1.53.0-refused.log`, `momentum-1.52.0-refused.log` |
| A buy refused because the account is Degraded (`engine-degraded`) | `momentum-1.52.0-refused.log` (CCC) |
| No re-plan of a buy refused while the account is not Normal | `boost-1.53.0-refused.log` (sessions 2 and 3) |
| A sale from a held book | `boost-1.53.0-held.log`, `momentum-1.52.0-held.log` |
| A fill, partial and full, counted once (`execution.fill`) and its position compared with the broker's by a reconciliation (`explained`; no cash compared) | `boost-1.53.0-filled.log` |
| A fill delivered twice under one fill ID, counted once (recorded across a crash and resume; the replay itself never resumes) | `boost-1.53.0-filled.log` |
| A safety-state change: Normal to Halted (`strategy.engine.state`, `reconciliation-unverifiable`, no scope) | `boost-1.53.0-halted.log` |
| A buy refused because the account is Halted (`engine-halted`) | `boost-1.53.0-halted.log` (SPY) |
| The cash-account rule: a selling month's buys skipped (`strategy.order.skipped`, `cash-account-sold`) and a buy-only month's buys planned | `momentum-1.52.0-cash.log` |

All but the filled log are dry runs, so no order is sent and none fills.
A dry run refuses any venue report, so a log with fills has to be a paper
run, and a paper run must name a paper account (its ID begins `DU`): the
filled log names the invented `DU0000000`, which the replay masks as
`<account …00>` like any account ID. The logs hold no re-plan after an
unfilled remainder, no sale proceeds (so no cash-account budget that
excludes unsettled ones), no snapshot whose settled cash differs from its
total cash (so the cash-account rule's settled-cash cap never binds), no
buy phase held back by a sell still working (the cash log's January sell
is cancelled at once, as every dry-run order is), no `negative-cash` skip, no refusal other than `price-band`,
`engine-degraded` and `engine-halted`, no Halted state from an order that names no decision (`risk-limit-breached`), no
comparison of cash (the filled log's snapshots state no cash) and no
commission (every fill's is 0), and
Boost's sale is only to the 98% weight, not its exit from a held 147%. A
change to those decides no committed log differently; the engine's own
tests are what cover them. A build that drops a fill, counts the fill
delivered twice under one fill ID again as a new execution, or loses the
partial fill and its second copy fails the replay on the filled log, and only on it, at the
reconciliation it then decides differently; a build that moves an unverifiable
reconciliation to Degraded instead of Halted fails it on the halted log,
and only on it
(`TestAFillOrHaltDecidedDifferentlyFailsOnlyItsCommittedLog`). The
replay re-decides the resumed log from its first input through the same
handler a resume uses, but it never resumes: a defect confined to the
resume's own reading of a log is left to the engine's resume tests. A build
that no longer refuses a price 9.1% from its mark, or moves a hard-limit
breach to Halted instead of Degraded, fails the committed replay on the two
refused logs, and only on them. The one price deviation either log records
is 9.1%, and every other committed mark equals its close, so a price band
widened past 9.1% is caught, but a narrowed band, or one widened to under
9.1%, replays identically; the gate's own limit tests cover those. `TestARefusalOrStateDecidedDifferentlyFailsTheCommittedReplay` in
`cmd/engine` shows a candidate refusing for another reason, or moving to
another state, failing it, naming the record. Each log's SHA-256 is pinned in
`cmd/engine/testdata/shadow-replay/SHA256SUMS`. The replay script checks
every `*.log` entry the engine will read in that folder, including hidden
logs and names beginning with `-`. `make check` fails, and
the release's and the nightly run's replay script stops before the engine
runs, when a log is cut short, edited, missing from that list or listed
but not committed, or a name is listed twice, so a torn log cannot pass by
replaying fewer sessions.

They prove the released program decides as the engine that recorded them;
they do not prove it decides the server's sessions as production did. That
is still the replay of the copied logs on the Mac mini, above, before a
fresh-run approval.

- **A rules version change** adds a log for each strategy under the new
  rules: `go test ./cmd/engine -run
  TestEveryLiveStrategyHasACommittedLogUnderItsCurrentRules
  -add-shadow-logs`, which records only the logs missing, writes each to a
  temporary file linked into place when whole, adds its SHA-256 to
  `SHA256SUMS` and never rewrites one. Without it that test fails. The older logs stay and are reported,
  not gated (below). If that run stops after a log is linked into place
  but before its SHA-256 is added, the new log is left unlisted: `make
  check` reports it as not pinned, and a second `-add-shadow-logs` run
  does not pin it, because the log already exists. One run can add up to
  five logs (Boost short, long and held, Momentum short and held), so a stop
  part of the way through leaves the earlier logs, already pinned, untracked as well.
  Delete only the log `make check` names as not pinned and leave the other
  new logs: deleting them all and running again writes their lines to
  `SHA256SUMS` a second time, which the check and the committed-log replay
  both refuse. A run that was killed (Ctrl-C, a kill, a test timeout) can
  also leave a temporary file named `.adding-` followed by digits in the same
  folder, which the `*.log` listing never shows. `make check` names it as a
  leftover: delete it before running the command again.
- **A change that decides a committed log differently** under the same
  rules version declares it, as below, in
  `cmd/engine/testdata/shadow-replay/expected.json`, which the release, the
  nightly run and `make check` all pass with `-expected` when it exists.
  A declaration there must name its `session`, one exact `record_id`
  (no trailing `*`) and, in `log`, the committed log it covers (its file
  name in this folder). It covers exactly one difference, in that log only.
  If the same record changes in two logs, add one entry per log, each
  naming its own log, so a single entry never covers a second difference
  unseen; a resumed log's copy of the log it resumed counts as a log of its
  own. The committed logs are never rewritten, so a broader declaration
  would exempt every later change of that kind in that log for as long as
  its rules version is current. `make check` refuses a broader one, or one
  whose `log` is missing or is not a committed log
  (`TestTheCommittedDeclarationsAreNarrow`).
- **When an entry is removed.** An entry stays while the log it covers is
  under the current rules: that log still differs, and always will, so
  removing the entry fails the replay. Remove an entry in the pull request
  that adds the logs of a new rules version for its strategy. The old log
  is then reported, not gated, and its differences are not declared, so
  the entry covers nothing and the report lists it as "declared but not
  seen". Left in place it would cover nothing, since it names the old log,
  and no gated log's difference can match it; but it would tell a reader of
  the file that a gated log differs where none does, and the check stays as
  a second guard behind the binding to a log. So
  `make check` fails while the committed logs' report lists any entry as
  "declared but not seen" (`TestTheCommittedShadowLogsPassOnThisBuild`),
  and that pull request cannot pass until the entry is gone. Remove the
  file when it holds no entry, since the engine refuses an empty one.

## Reading the result

The report has one paragraph per log: the strategy, the account (masked),
the mode, the rules version its header records, the build that recorded it
and the candidate re-deciding it, and how many records, inputs and
decisions it holds; when the replay stopped, the input and decision counts
are those it reached before the stop, and say so. Its session count and span (`over N session(s), A to
B`) cover only the closes the candidate recorded and accepted, not every
close the log holds. The paragraph lists refusals as described below,
then gives each decision difference its own line.

```text
difference: account <account …67>, session 2026-12-01, record 4182 (strategy.order.planned order-planned:…): changed, in the group of input session:… (market.session.closed): payload.quantity: recorded 12, candidate 11
```

That names the account, the session (its New York date), the record's place
in the log, the record, what kind of difference it is, the input that caused
it, and the first field that differs. The kinds are:

| Kind | Means |
| --- | --- |
| changed | both made the record, with different content |
| not re-decided | production made it; the candidate did not |
| new | the candidate made a record production did not |
| reordered | the same records, in another order |
| configuration | the candidate reads the run's configuration input differently, under the same configuration hash |
| strategy identity | the candidate's configuration input or decision has an unreadable strategy version or names the wrong strategy or rules. This difference cannot be declared |
| input not recorded | the candidate could not apply the input or record all its decisions. Comparison stops at that input if any decision is invalid or the candidate exceeds the per-input limit, even if earlier decisions match |

After the logs, one line per account and strategy: how many sessions were compared for
it under the current rules, the first and the last, for example `account
joint (boost): 41 session(s) compared, the first 2026-10-20, the last
2026-12-10`. Check that the last is the most recent close; the first shows
how far back the gate reaches. An account whose copied logs are all under
older rules (its running log not copied, say, while another account of the
same strategy sets the newest rules) shows `no session compared under the
current rules` and fails the replay, even when this build can replay none
of those logs: the account is read from the configuration each log opens
with, before anything else in it is decoded. A session held by two logs is counted once: a resumed run's log
begins with a copy of the log it resumed (ADR 0027 §6).
A refused close adds no session to the count, even when neither side made
a decision. If the candidate records and accepts another close on the same
New York date, that date counts. The unmatched refusal still fails the log
under the current rules.

**Every candidate refusal needs evidence.** The line `the candidate refused
N input(s)` counts each committed refusal once. It appears only when the
count is positive. A refusal with an empty reason is never committed, so it
adds nothing to this count or to the refused-close count (see the last item
below). Under the current rules,
a refusal without the evidence required for its input type fails the log.
This holds even if every decision matches or every difference is declared.
The replay still compares all decisions of the refused input and continues
to the next input, except after a processing failure or a refused broker
snapshot or reconciliation.

- **Fills, order lifecycle reports, retirements and clearances** require
  exactly one readable version 1 `strategy.input.refused` mark in the
  **candidate's own committed group** for that input. The mark must name
  its ID and type. A missing, unreadable, misplaced or duplicate mark fails
  the check even if production recorded the same reason, and so does a
  mark that states a field twice (two `input_id`s, say) or states any field
  other than `input_id`, `input_type` and `reason` in that exact case
  (`INPUT_TYPE`, say), which is read as unreadable. With a valid
  mark, ordinary decision comparison judges any change to the record.
  A version 2 processing failure means the engine counted the report
  before it failed, which blocks restart
  ([engine](engine.md#a-report-counted-before-the-engine-failed), ADR 0027).
  Under current rules this fails the log even if production recorded the
  same failure or a declaration covers the new mark. The candidate's books
  then hold the report and not what follows from it, so, as the engine
  does, the replay applies nothing further, whether the candidate's engine
  returned its typed failure or only wrote the version 2 mark: it compares that input's
  records, then stops with `the candidate's engine failed processing input
  …`, and no later input or session close of that log is compared
  (ADR 0027, note of 2026-12-17).
- **Broker snapshots and reconciliations** stop replay if the candidate
  refuses them. Replay compares that input's records and stops there.
  Under current rules the stop fails the log even if the refusal matches.
- **Every other input, including a session close**, requires a readable
  refusal in production's log for that input with the same non-empty reason.
  The six inputs above are the only ones the engine marks, so a candidate
  refusal of any other input fails the check.
- **A refusal with an empty reason** is not recorded at all, as in the
  engine ([engine](engine.md), "Apply error inspection"): the input is
  reported as `input not recorded`, the replay of that log stops there,
  and it counts as no refusal and no refused close.

The report names each refused close once per New York date. It lists
other refusals that failed the check individually by record, input type,
ID and reason, for example `record 12 ("market.mark.recorded" "mark:a"): "stale"`.
The label `[no single readable candidate mark]` identifies a venue report
that failed the version 1 check. The final line counts each affected log once,
even if it contains both kinds of refusal. A copied prefix counts in each
log that holds it. Under older rules both lists are for investigation
only and consume no declarations.

A log holding only a valid header is reported as `abandoned start, nothing to
compare`: a start that crashed or was refused before its first record
leaves one, kept as evidence ([restart](restart.md)). It decided nothing, so
it neither fails the replay nor counts as a log compared. If the rules
version is not dot-separated numbers, the report names the log and the
invalid version, and the replay fails even if another run matches. A
header is valid only if it names a strategy this build's registry holds
(ADR 0029, point 2): a header-only log naming any other strategy fails the
replay, as the same log holding records does, so a log this build cannot
re-decide is never passed over as an abandoned start.

The last line is the result:

- **PASS** means every decision of every session in every log under the
  current rules matched production's, except for differences declared in
  advance, each shown with its declaration. Every candidate refusal under
  the current rules passed the evidence check. The session count is of
  distinct account sessions whose close the candidate accepted.
- **FAIL** means at least one undeclared difference, or a log that could
  not be read or replayed to its end, or a candidate refusal without the
  required evidence under current rules, or an account with no session
  compared under the current rules, or a log under older rules that names no
  account, or a refused candidate identity under any rules version, or
  no log holding a run at all. A
  missing or damaged log is never read as "no sessions": it fails.

The single final `FAIL: ` line lists the causes and says `Do not approve
installing this build.` It includes each instruction that applies.

| Cause | Instruction on the FAIL line |
| --- | --- |
| A log cannot be replayed to its end, an older log names no account, the replay found a `strategy identity` difference, or the candidate's strategy identity was refused | `Repair the defect or obtain complete, valid evidence.` |
| An input failed the refusal check under current rules | `Repair the defect or obtain complete, valid evidence.` If production refused the same input too, [take the result to the owner](#at-a-fresh-run-approval) before any install. |
| An undeclared difference that a declaration can cover | `Fix unintended differences. Declare only reviewed, intentional changes.` |
| A log is missing (when named or when opened), no log holds a run, or an account lacks a compared session | `Copy the complete running logs and re-run.` |
| An account lacks a compared session | Also: `For an account with no session compared: after an upgrade with no session closed yet, wait for one close; for an account name no engine runs any more, follow "Logs under a former account name".` (the [section below](#logs-under-a-former-account-name)) |

## Logs recorded under older rules

Every log's header records the rules version it was recorded under (the
middle of its strategy version, `boost/1.34.0+<build>`, ADR 0016). A rule
change is a new rules version (AGENTS.md rule 4), and a log recorded under
an older one may decide differently for reasons that were already decided
and installed: the IRA's logs under 1.31.0 rounded each fill's commission,
where 1.32.0 rounds once per order, for example. A declaration cannot be
scoped by rules version, so those logs would fail every later replay.

So, for each strategy, the replay takes the **newest rules version any of
the copied logs records** as the rules production runs now:

- Logs recorded under that version **must match**, or differ only as
  declared. Every candidate refusal must also pass the evidence check.
- Logs recorded under an **older** version are still replayed, and printed
  after the others under `Logs recorded under older rules`, each with its
  rules version (`rules 1.31.0, older than 1.34.0, …`). Differences appear
  as `reported difference` lines. Declarations do not apply. A candidate
  refusal, changed decision, stop or inability to replay an older log does not by
  itself fail the replay.

The following checks still apply to older logs, even if replay stops early.

- **Account coverage.** The replay fails if a log `names no account that
  can be read` or if the account has no session compared under the current
  rules of that strategy. Sessions under another strategy prove nothing
  for this one.
- **Strategy identity.** A strategy identity difference or a refused
  candidate identity fails the replay. No rules change explains a
  configuration input or decision that carries a different strategy ID or
  rules version from the candidate's own. A configuration identity
  mismatch still fails the replay if the candidate cannot wait for the
  recorded approval or replay returns an error. For both current and
  older rules, the `cannot be replayed` line lists each configuration
  difference found before the error, including the identity mismatch.

An interrupted replay never reaches a verdict. A log whose header and
configuration name different strategies, or whose configuration's
`strategy_id` cannot be read, always fails. It never counts as older, and
its header's rules version, however new, never makes another log older.

Read the older section anyway: a difference there that its rules change
does not explain is worth a question. Copy the running log too: if only
older runs are copied, the newest of them is taken as current and must
match. An abandoned start never sets the newest version. A header whose
rules version is not dot-separated numbers fails its log.

### Logs under a former account name

One engine's folder can hold logs under more than one account name. A paper
run must name a paper account (its ID begins `DU`) and a live run must not,
so going from paper to live always changes the name; a dry run may name
either, or a placeholder such as `joint`. After the next rules version,
every log under the former name is older, no new one will ever be recorded,
and the replay fails with `no session compared` for that name every time.
Waiting for a close does not help. The failure is deliberate: the replay
cannot tell a name no longer used from an account whose running log you
forgot to copy. You can:

1. Read `account_id` and `strategy_id` in each engine's installed
   configuration on the server (`/etc/trend-investing/engines/*.config`).
   Go on only if no engine runs that strategy under that name.
2. Leave the logs under the former name out of the copy you replay, and run
   it again. Leave out the copies only: never delete or edit the originals
   on the server, which are evidence (AGENTS.md rule 6).

**Never leave out the logs of an account an engine still runs.** If that
account fails, copy its running log, or wait for its first close under the
new rules. The `FAIL` line for an account with no session compared names
this section and that wait.

## Declaring an expected difference

A change that is meant to decide differently (a rule change, a fixed
defect) declares each expected difference **before** the replay runs, in a
file committed with the change and tied to the ADR or manual section that
decides it:

```json
{"declarations": [
  {"reference": "docs/adr/0026-target-weight-strategies-decide-targets-and-limits-are-checked-outside-them.md#amendment-2026-10-31-owner-decision--momentum-ira-cash-buffer",
   "reason": "the IRA now keeps 1% of net liquidation in cash, so each buy is smaller",
   "strategy": "momentum", "record_type": "strategy.order.planned", "kind": "changed"}
]}
```

`reference`, `reason`, `strategy` (`boost` or `momentum`), `record_type`
and `kind` are required; `session` (a New York date) and `record_id` (an
exact ID, or a prefix ending in `*`) narrow it. `log`, the base name of one
log file (`boost-1.49.0.log`, never a folder), binds it to that log: it
covers no difference in any other log, whatever folder the log was passed
in. A `log` with a folder, a `.` or `..`, a backslash or surrounding space
is refused. Without `log` a declaration covers matching differences in
every log; the committed logs' declarations must name theirs ("In the
release and nightly on main", above).

A declaration naming one `session` and one exact `record_id` covers
**exactly one difference** across the replay. A second match in the same
log or another log fails the replay unless another declaration covers it.
If the same record is meant to change in two logs, list the declaration
twice, once per log, best with each entry naming its log in `log`.
A difference is offered first to the exact entries (one `session` and one
exact `record_id`), then to the broader ones, and within each, to the
entries naming its log before those naming none, each in file order. So a
broader entry never takes the one difference an exact entry names, whether
either names a log, and an entry naming no log never takes a difference
another entry of its kind is bound to, whatever order the entries are
listed in. An exact entry naming no log covers the first matching
difference in the order the logs are given, and is then spent. When it
takes the difference a broader entry naming the log would have covered,
the broader entry is listed as "declared but not seen" if it covered no
other difference, and an identical difference in a log given later stays
undeclared and fails the replay rather than passing unseen. When the log
the broader entry does not name is given first, the exact entry takes that
log's difference and the broader entry covers its own log's, so both pass:
to hold an exact entry to one log, name the log in it. A `log` is matched by base name, so when an entry names a log
and two of the logs given have that file name (copies from two folders, or
the same log named twice, as a file and in its folder), the replay is
refused before any result: name each log once, and replay copies
separately or rename one and name it, so each entry is held to one log.
A resumed run's log begins with a copy of the log it resumed (ADR 0027 §6),
so a record committed before a crash appears again in each later log of
the chain that copied it. A record committed after a resume is not in the
log that was resumed, and a record past the end of an abandoned attempt's
copy is not in that attempt's log. Each log under the current rules that
reports the differing record needs its own exact entry, and no more (logs
under older rules are reported, not declared); for copied server logs, a
declaration without `session`, or with a `record_id` prefix, may be used
instead.
A declaration that omits either field or ends its `record_id` in `*` still
covers every matching difference.

The kind is required so a declaration of changed records never covers
records the candidate stops making (a candidate that stops planning orders
shows `not re-decided`, which a `changed` declaration does not cover).
A declaration names a strategy, never an account.
The replay refuses a declaration whose section is not a
heading of the cited file (its anchor as GitHub links it), a file the
candidate does not hold, a reference with a `.` or `..` segment, or a field
it does not know. Records made in another order are named `reordered` even
when the same records also changed, so a declared change never hides a
change of order. A declaration
that matched nothing is listed as "declared but not seen", with `in` and
its log when it names one (so two entries that differ only by log can be
told apart), which does not
fail the replay but tells you the change did not do what it said it would;
for the committed logs' declarations `make check` fails on it (above).
A `strategy identity` difference can never be declared.
A declaration can cover a difference in a refusal mark. It cannot supply
missing evidence for the refusal itself. For example, if the candidate
refuses a fill for the same reason as production but omits the mark,
declaring the `not re-decided` mark still leaves the log failing.
Neither `input not recorded` nor a configuration this build hashes
differently can be declared. The `configuration` kind covers only a
configuration input read differently under the same hash.

Declarations for the server's logs, which are never committed, are kept
apart from the committed logs' `expected.json`, one file per rules version,
in `cmd/engine/testdata/shadow-replay-declared/`. `1.43.0.json` declares one
change for each strategy: a venue report the engine refuses gains its
`strategy.input.refused` record ([engine](engine.md), "A venue report the
engine refuses"). Pass it with `-expected` when the copied logs were recorded
under rules before 1.43.0. It declares that record alone: a log of rules
before 1.42.0 that holds a refused fill or order status can also differ in how
its order's retirement or a later Boost decision is read ([engine](engine.md),
"A refused report from IBKR, and the order it names"), and that still fails
until you have looked at it. If none of them holds a refused report it is
listed as "declared but not seen", which is the usual case and not a fault.

`1.44.0.json` declares the new record of a report the engine counted before it
failed ([engine](engine.md), "A report counted before the engine failed"), for
each strategy. A log of 1.43.0 holding only plain refusals replays with no
difference and needs no declaration. One where the engine failed that way holds a
refusal this build does not make. That missing record is not declared, so such a
log still fails until you have looked at it: an engine defect is never declared
away. `TestAPlainRefusalReplaysUnchangedFromTheRulesBefore` checks the first.

1.45.0 has no file. It changes a decision only where IBKR listed a sell of the
program's as larger than expected, or still working after its end
([the one sale back to 98%](states-and-kill-switch.md#the-one-sale-back-to-98)).
A log in which that changed a decision fails until you have looked at it.

`1.47.0.json` declares, for Momentum only, the new record of a retirement the
engine now refuses because an accepted IRA broker snapshot listed the order
([momentum](momentum.md), "IBKR lists an order, and its retirement"). Pass it
with `-expected` when the copied IRA logs were recorded under rules before
1.47.0. It declares that record alone, and its pattern matches any refused
retirement whatever the reason: a log that goes on to a decision after the
refusal (the order now stays working, so a later month is withheld) still
fails until you have looked at it, and so does a log whose snapshot is newly
refused because it lists an order already retired. A declaration matches a
record's type, kind, session and ID only, never its reason, so check by hand
that each record it declares gives the reason `... which a venue record
names, so it was sent or may have been`; one with any other reason is a
change to look at, not this one.

1.53.0 (Boost) has no file. It changes a decision only where a joint-account
broker snapshot lists an order the run retired earlier as never sent: 1.50.0
read it, or refused it for another reason, where 1.53.0 refuses it and stops
([boost](boost.md#ibkr-lists-a-retired-order)). A dry run retires nothing,
so no dry-run log changes. A copied log in which a joint snapshot lists an
order retired earlier stops at that snapshot, and no declaration makes it
pass: it fails until you have looked at it.

1.49.0 (Boost) has no file. It changes a decision only where an incident's or
kill-switch engagement's sale back to 98% was decided from a broker snapshot
listing a sell of the instrument: 1.47.0 netted a sell this program released,
or withheld for another reason, where 1.49.0 withholds as
`unknown-working-sell`
([the one sale back to 98%](states-and-kill-switch.md#the-one-sale-back-to-98)).
A log in which that changed a decision fails until you have looked at it.

1.46.0 has no file either. It can change a decision where a reconciliation
(`account.reconciliation`) left out, or sent as `null`, its total cash; where
a broker snapshot (`account.broker.snapshot`) did the same with net
liquidation or excess liquidity, or left net liquidation out beside IBKR's
figure at the read; or where a record of either kind repeated a top-level
field ([reconciliation](reconciliation.md), "What the adapter sends"). No
writer in this project sends such a record. A refused broker snapshot or
reconciliation now [stops the run](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation).
The engine records the refusal and neither the engine nor the adapter
will start on that log. A declaration broad enough to
cover these would also cover unrelated changes to the same records, so none
is made: a log under the newest recorded rules for its strategy in which this
change altered a decision fails until a person has looked at it. A change in
a log under older rules is reported only (see "Logs recorded under older
rules" above).

## At a fresh-run approval

Run it before you approve a fresh run on a new build
([durable-log runbook](../runbooks/durable-log.md), "Upgrading the build").

Investigate every refusal the report lists before approving, even on a
PASS. A log under older rules can show refusals and changed decisions
without failing the replay. Under current rules even a refusal that
production made too can block installation. For example, given the same
initial state and rules, the candidate may refuse a kill switch older
than the one in force. Production recorded the input but has no mark to
prove it refused it. If production made the same refusal, there is
nothing to repair in the candidate. The log cannot vouch for it. Keep
the log intact, investigate the refusal and take the result to the owner
before any install.

- **PASS, nothing declared:** the candidate's decision records match
  production's in every log under the current rules. The candidate accepted
  every close counted as compared. When the candidate accepts an input
  and production left no mark, matching records alone cannot show whether
  production accepted it or refused it.
- **PASS with declared differences:** read each one. Each should be what the
  cited ADR or manual section says the change does, and nothing else.
- **FAIL:** do not approve the install. If the candidate refused a close
  under the current rules, [stop and take the report and the copied logs to the supervisor or owner](#what-can-go-wrong).
  Otherwise follow each instruction on the [final line](#reading-the-result)
  and run the replay again. Review each difference and declare only
  intentional changes in their PR. A declaration cannot repair a defect
  or supply missing evidence.

## What it never prints

The replay uses the [operator tool's mask](operator.md#checking-the-switch)
in the report and in errors (`docs/live-trading/lessons-2026-10.md`, L12).
It replaces a quoted JSON `account_id` value with `<account>`. Elsewhere
it keeps the last two characters of a recognised number.

The upper-case account shapes in `internal/accountid` match both whole words
and IDs inside longer words. For example, `boost/runDU0000001.log` prints
as `boost/run<account …01>.log`. Lower- and mixed-case matches must start
a word with a paper prefix (`du` or `df`, with letters allowed before the
first digit) or `u` followed by at least seven digits. An escape ends before
the next word, so `\ndu0000001` prints as `\n<account …01>`. A literal backslash,
even when doubled in quoted text, can also precede an account. The mask checks for numbers
starting inside a possible escape too. After a malformed escape it can
hide the whole run, even when letters follow a lower-case live number.

The mask preserves valid inbox timestamps and [labelled hexadecimal values](operator.md#checking-the-switch)
in recognised contexts. These include `sha256:` digests, first-run approval
hashes, short or full commits after `build ` and full commits in Boost and
Momentum strategy versions. A short commit that looks like an account
when upper-cased stays masked. The mask also keeps the 12 hex digits
after `-dirty-` in the heading's dirty build stamp when the stamp
before `-dirty-` is a hex commit, a `vMAJOR.MINOR.PATCH` release tag, or
such a tag followed by `-<count>-g<commit>` (as in
`build v0.1.375-5-g58863d011-dirty-<fingerprint>`). For this exemption
the mask requires each tag number and commit count to have at most nine
digits and no leading zeros. The count must be at least 1. With a tag in
any other form the fingerprint is masked if it is account-shaped (`df`
with a digit anywhere after it). An `incomplete-read`
delivery key keeps its value only when its start time is a real UTC time.
Ambiguous backslashes can cause masking even in these formats. A long
`df` account still gets masked even if it has the same length as a hash.

The replay compares the original values and masks each complete display
value before shortening it to 160 bytes at a character boundary. Check
names before sharing a report, since a lower-case ID inside a file name
such as `rundu0000001.log` can still show in full. The copied logs keep
the full IDs. Keep them out of the repository, issues and iCloud.

## What it does not check

- **Who sent an input.** A serving engine refuses any adapter but its own
  and records nothing of it ([engine](engine.md), "What can go wrong"), so
  a copied log holds no such refusal to compare. The replay does not judge
  a recorded input's source: a log recorded from another source replays as
  it was decided.
- **The adapter, the data job and IBKR.** It re-decides the engine only;
  the inputs are taken as production recorded them. The whole-day
  [scenario tests](scenario-tests.md) cover the other programs.
- **A run before the first log you copy.** Copy every log in the account's
  folder, with one exception: logs under an account name no engine runs any
  more ("Logs under a former account name", above).
- **Sessions recorded under older rules, as a gate.** Those logs are
  re-decided and their differences printed, but they do not fail the
  replay, except for a strategy identity difference, a refused candidate
  identity, a log naming no readable account, or an account left with no
  session compared (the full list is under "Logs recorded under older
  rules"). Only sessions recorded under the current rules version are
  proved; the per-account line names the first of them.

## Where it is tested

`internal/shadow/refused_input_test.go` checks both versions of venue
marks, missing or damaged evidence, empty errors, declarations and the
older-rules result. Together with `internal/shadow/refused_close_test.go`
it checks that the report counts inputs, names each refused close date
once and counts each affected log once.

`cmd/engine/shadow_folder_listing_test.go` checks the folder listing: a folder named with glob characters lists only its own logs, hidden `*.log` entries are kept in name order, a folder reached through a link and `..` yields paths that open the folder listed, an unreadable folder or one with no log fails, and a `*.log` folder, named pipe, dangling link or link to a regular file fails, and a named pipe given directly as an argument fails the same way. `TestAReplayHoldsOneLogOpenAtATime` replays 64 recorded logs in full, each matching, and checks that exactly two descriptors are held while each is replayed, that log and the folder it was listed from, so each log is closed before the next is opened, and none is left open; only its first count of open descriptors may skip it, where they cannot be counted at all. `TestEachLogIsCheckedWhenItIsOpenedNotWhenTheFolderIsListed` replaces a later log while an earlier one is replayed, and the current log just after it is opened: the later log is read as the file then at its path, never refused against a stat taken earlier, and the current log is read whole from the file opened. `TestOpeningANamedPipeIsRefusedAtOnce` opens a named pipe with no writer: it is refused at once as not a regular file and no descriptor is left open. `TestALogSwappedAfterItIsListedIsRefused` replaces a listed log's path after the listing, by a named pipe and by a new file, while the listed file is kept under another name: each is refused unread, and nothing blocks on the pipe. `TestALogTruncatedInPlaceDuringTheReplayIsRefused` cuts a listed log in place, just after it is opened, to a valid committed prefix, and puts its modification time back: it is refused by the size found when read, never PASS. `cmd/engine/shadow_folder_identity_test.go` checks the held folder. `TestATestHookExitingWhileAFolderIsHeldLeavesNothingOpen` exits from a test hook while the folder is listed and while one of its logs is replayed: no descriptor is left open either way. `TestAFolderReplacedBetweenItsArgumentStatAndItsOpenIsRefused` points the link a folder is named through at another folder between the look-up of the argument and the folder's open: it is refused as replaced since it was named, and no descriptor is left open. `TestAFolderVisitRefusesAFolderReplacedSinceItsArgumentWasStated` does the same through the folder visit, given the stat taken of the argument before the link was re-pointed: the refusal is reported as the folder's failure and none of its logs is visited. `TestAFolderRetargetedAfterItIsListedIsRefused` points the link a folder was named through at another folder holding logs of the same names while the first log is replayed: the next log is refused as read from a folder replaced since it was listed, never PASS. `TestAFolderRetargetedWithLinkedEntriesIsRefused` swaps a listed log for a link to the same file while the first log is replayed and points the folder link, for good, at another folder whose entry is a hard link to that file: the log is refused as a symbolic link in the folder, never PASS. `TestALogCutAndRestoredWhileItIsReadIsRefused` cuts a listed log to a committed prefix once it is open and restores its contents and modification time exactly before its end is checked: it is refused by the count of bytes read, never PASS. `cmd/engine/shadow_digest_test.go` checks the second read. `TestALogCutZeroExtendedAndRestoredWhileItIsReadIsRefused` cuts a listed log to a committed prefix once it is open, grows it back to its size with zeros, and restores its contents and modification time before it is read again: it is refused as `its bytes differ when read again`, never PASS. `TestARunCutToItsHeaderZeroExtendedAndRestoredIsRefused` does the same with the cut at the end of the header, beside an untouched run: it is refused the same way, never reported as an abandoned start, and the replay fails. `TestALogEditedOnlyForTheSecondReadIsRefused` changes one committed byte after recovery, keeping the size and modification time: it is refused the same way and the replay fails. `TestAnUntouchedCrashedLogWithATornTailStillPasses` and `TestAHeaderOnlyLogWithATornTailIsStillAnAbandonedStart` check that an untouched crashed log still passes with its torn tail reported, and an untouched header with a fragment is still an abandoned start. `TestALogGrownWhileItIsReadAndRestoredIsRefusedByItsCount` grows a crashed log while it is read and restores it: it is refused by the count of bytes read, above the size listed. `TestALogGrownAfterRecoveryIsRefused`, `TestALogTouchedAfterRecoveryIsRefused` and `TestALogCutAfterRecoveryIsRefusedByItsSize` change a log after recovery and leave it changed: each is refused as changed while it was read, a cut by the size found when read. `TestALogDamagedEarlyIsRefusedAsDamaged` damages the first record of a full run: it is refused as damaged, never as changed while it was read. `TestSameBytesAgainAcceptsTheSameBytes`, `TestSameBytesAgainRefusesAShortRead`, `TestSameBytesAgainRefusesDifferentBytes`, `TestSameBytesAgainStopsAtTheListedSize` and `TestASecondReadErrorIsRefused` check the second read itself: the same bytes pass; a short read gives both counts; different bytes are refused; it never asks for a byte past the listed size; and a read error, also one returned with the last bytes, is refused as `the log cannot be read` with its cause, while the last bytes returned with the end of the file pass. `TestATestHookFailingInsideTheOpenLeavesNothingOpen` checks that the open closes its file on every way out but returning it.

`cmd/engine/shadow_test.go` records synthetic Boost and Momentum runs with
the real engine (invented prices, never market data) and replays them: the
same build passes on both; a deliberately changed decision fails and the
report names its account, session and record; the same change declared in
advance passes with its declaration shown; a missing, empty, cut-short or
hash-chain-broken log, a folder with no log, and naming nothing all fail,
while a log with a torn tail is replayed to its last commit, and a log
holding a valid header alone is reported as an abandoned start, while one
whose header names a strategy the registry does not hold fails; a log under
older rules, a changed recorded decision or configuration hash included, is
reported without failing, and fails when it is its strategy's newest; an
older-rules log this build cannot replay does not fail beside a current log
of the same account, and fails when it names a second account of that
strategy, or none, or does not open with a configuration; an account with
current sessions under one strategy and only older logs under another
fails; a
changed configuration hash is never declared; two copies of one run count
each session once, and an account with no session fails; a declaration
citing a missing section, or climbing out with `..`, is refused; a paper
account's ID is never printed, even in a mistyped flag; every strategy in
the engine's registry has a synthetic run that replays, the replay composes
each log through the registry entry its `strategy_id` names, a log
naming a strategy the registry does not hold is refused, a log whose
`strategy_id` names one registry strategy but which opens with another's
configuration input type is refused, a log whose header names another
strategy than its configuration is refused under current, older and newer
rules alike, a log whose configuration input or a decision carries another
strategy or rules version than its header, its hash chain intact, is refused
alone and beside a passing current run under older and newer rules, while
another build alone passes and a torn tail's identity is not judged
(`cmd/engine/shadow_recorded_identity_test.go`; refusal marks, later
groups and later inputs, the run approval and Flex inputs among them, in
`internal/shadow/recorded_identity_test.go`), and a log opening with no live
strategy's configuration input is refused with the registry's types and ids
named; every registry entry reads a recorded configuration back with no
load-time default applied (a Momentum configuration with no cash buffer
keeps none, while the load path gives it the default; the test checks
target-weight configurations, so a strategy with another configuration type
must extend its decode and its absent-field check). `internal/shadow/shadow_test.go`
covers the pairing of records and the declarations file, and
`internal/shadow/mask_table_test.go` the masking of account IDs in the
report. `internal/shadow/rules_test.go` covers a long value masked whole
before it is shortened (`TestShowMasksTheWholeValueBeforeItShortensIt`), an
input recorded twice, the rules classification, valid and
malformed abandoned starts beside a matching run, and a malformed one alone;
`cmd/engine/shadow_test.go` covers a header-only log whose strategy version
cannot be read, alone. `internal/shadow/edges_test.go`
checks the final instruction for each cause and for combined failures.

`cmd/engine/shadow_fixtures_test.go` replays the committed synthetic logs
with the build under test, and fails when a live strategy has no committed
log under its current rules version, or when one of its further logs
(Boost's long, held and refused, Momentum's held and refused) is missing
under it.
`TestEveryCommittedLogIsWholeAsRecorded` checks every committed log against the SHA-256 pinned for it in `SHA256SUMS`, and
`TestTheSumsCheckRefusesALogNotAsRecorded` proves that check fails on a log
cut short or edited, a log the list does not name, a listed log that is
missing, a name listed twice and a malformed line.
`TestTheCommittedLogsReachBoostsRules` checks that Boost's long log holds
decisions with the trend ready, the boost latched and its exit.
`TestTheCommittedLogsReachBoostsSale` checks that Boost's held log sells
part of the book it opened with, and
`TestTheCommittedLogsReachMomentumsRules` that Momentum's held log decides a
risk-on and a risk-off month, each with a glide share, sells a whole
holding, trims another and leaves one inside the rebalance band alone.
`TestTheCommittedLogsReachARiskRefusalAndADegradedState` and
`TestTheCommittedLogsReachMomentumsRefusalAndDegradedState` check that each
refused log holds the price-band refusal, the one move to Degraded with the
refused instrument as its scope, and what Degraded then does (Boost plans
nothing more; Momentum's next buy is refused `engine-degraded`), and
`TestARefusalOrStateDecidedDifferentlyFailsTheCommittedReplay` that a build
refusing for another reason, or moving to another state, fails the replay
of each, naming the record.
`scripts/shadow-replay/test-replay-committed-logs.sh`
(`make shadow-replay-test`) checks that the script refuses, before the
engine runs, a log that does not match `SHA256SUMS` (cut, edited, unlisted,
listed but missing, a name listed twice, a malformed line, or no list at
all); that `engine-program.sh` names `ti-engine` from the real program list
and refuses a list without it, with it twice or in another class, or that
cannot be read, and that both workflows replay the program it names; that
the script runs the named engine on those logs, passes the declarations only when they exist, prints the report
and writes it to the run's summary page, and preserves a non-zero engine
status, and that the summary page shows the check's own result. Both scripts reject a missing, incomplete, repeated or contradictory
verdict (one after punctuation included), a count the engine cannot print, a report holding anything but printable ASCII, tabs and "…", and any line after a PASS, even on exit 0; the replay script also rejects a verdict line, or any such character, on the engine's standard error. The writer records
`FAIL` in each case and for a difference, an engine that could not run or
a refused log. For a missing engine, the test checks that both the replay
script's message and the recorded result name it. The test also checks that the release workflow records the
replay of the engine it built before attesting it, attests and publishes
the result and keeps it out of
`checksums.txt`, and the nightly workflow replays main's build; and that in
both the replay is the step's last command, with no `|| true`, no
continue-on-error and no `if:` on the step, on any later step or on the
job (the release's separate failure alert job apart, which cannot publish),
and the step has its own `timeout-minutes`, checked against copies of
the release workflow broken each of those ways.
`deploy/rehearsal/test-release.sh` checks what `ti-release` does with the
result: with `--engine` a PASS installs, and a FAIL, a missing or malformed
result, one that does not match its checksum and one attested for another
commit are each refused with nothing changed, while the same release installs
without `--engine`. In
`cmd/engine/shadow_fixtures_test.go`, `TestTheCommittedDeclarationsAreNarrow`
refuses a committed declaration that does not name its session, record and
committed log, and `TestACommittedDeclarationNoGatedLogUsesFailsTheReplay`
checks that a committed declaration bound to a committed log under older
rules, which no log under the current rules uses, fails the committed logs'
replay as "declared but not seen". In `cmd/engine/shadow_test.go`,
`TestAnExactDeclarationCoversOneDifferenceAcrossTheLogs` checks that an
entry naming one log never covers the same record in another. In `cmd/engine/input_refused_test.go`,
`TestTheDeclaredRefusalRecordPassesALogOfTheRulesBefore` checks that a log
of the rules before holding a refused fill fails undeclared and passes with
`1.43.0.json`.

## What can go wrong

| What you see | What the program does | What you do |
| --- | --- | --- |
| `cannot be replayed: the log cannot be read` | Fails the replay; nothing read from that log is replayed. It can come after the log has been read once, when a second read of it fails | Check the path; copy the logs again |
| `cannot be replayed: it is damaged, not as a crash leaves a log` | Fails the replay: the log does not follow its record hash chain, so nothing in it is trusted (ADR 0027 §5) | Copy it again from the server as the engine wrote it; never edit a log. If the server's copy is damaged too, follow "An unrecoverable log" in the [durable-log runbook](../runbooks/durable-log.md) |
| `left out a torn tail of N byte(s) at byte M` | Re-decides the committed records before the tail, as a resume does (ADR 0027); the tail itself was never committed and nothing of it was released | Nothing, if the run crashed or the log was copied while its engine ran. If the engine had stopped cleanly, copy the log again: the copy is incomplete |
| `cannot be replayed: the folder holds no durable log` | Fails the replay | Name the folder the logs were copied into |
| `cannot be replayed: the folder cannot be read: the folder was replaced since it was named` | Fails the replay: the folder opened is not the one the argument named when the replay looked it up (it, or the link naming it, was replaced in between); nothing in it is read | Find what is changing the link or folder and stop it; copy the logs again into a folder nothing else changes, name that folder itself rather than a link to it, and re-run |
| `cannot be replayed: the folder cannot be read` | Fails the replay: the folder's entries cannot be listed | Check the folder's permissions and path; copy the logs again |
| `cannot be replayed: the log is not a regular file` | Fails the replay: an entry named `*.log` in the folder is a folder, a named pipe or another special file, or an argument given directly is a named pipe or device; it is not opened, or, if it became one after it was listed, it is closed unread | Check what the path is (`ls -la` on the folder, or on the argument) and whether it should be a log; only then leave it out of the copy, or replace it with the log it should be |
| `cannot be replayed: the log was replaced since it was listed` | Fails the replay: the file at the path when it was opened is not the one listed there; it is closed unread | Find what is changing the copied logs while the replay runs and stop it; copy the logs again into a folder nothing else writes, and re-run |
| `cannot be replayed: the log was replaced while it was opened` | Fails the replay: the file at the path just after it was opened is not the file opened; it is closed unread | Find what is changing the copied logs while the replay runs and stop it; copy the logs again into a folder nothing else writes, and re-run |
| `cannot be replayed: the log is a symbolic link in the folder` | Fails the replay: the entry of that name in the folder is a symbolic link, when the folder is listed or once the log is open; it is never read | Copy the log itself into the folder, not a link to it, and re-run |
| `cannot be replayed: the log changed while it was read` | Fails the replay: the log's size or modification time, once read, is not what it was when the log was found, or fewer or more bytes were read than that size, or a second read of the open log, after recovery, did not give the same bytes, so what was read may have lost committed sessions; the line gives the listed size and the size found when read, or the count of bytes read (or read again); when the log was read whole twice but the two reads differ, it says `its bytes differ when read again` and gives no sizes | Find what is changing the copied logs while the replay runs and stop it; copy the logs again into a folder nothing else writes, and re-run |
| `cannot be replayed: the folder was replaced since it was listed` (alone, or after `the log opened is not the folder's:`), or `the log is no longer in the folder listed` | Fails the replay: once a log was opened, it was not the entry of its name in the folder held open since the listing, or that entry was gone (a link to it was pointed elsewhere, the folder was moved or replaced, or the entry was replaced inside it); that log is closed unread | Find what is changing the link or folder and stop it; copy the logs again into a folder nothing else changes, name that folder itself rather than a link to it, and re-run |
| `it does not open with a live strategy's configuration input (…)` | Fails the replay: it is not a run of any strategy in this build's registry (today Boost or Momentum, whose configuration input is `strategy.target-weight.configuration`); the message lists the input types and strategy ids the registry holds | Leave out files that are not engine logs |
| `its header records strategy "…", but its configuration names strategy_id "…"`, or `its configuration's strategy_id cannot be read` | Fails the replay, whatever rules version the header records: rules are classified by the header's strategy and the sessions are re-decided as the configuration's, so a log whose two names cannot be shown to agree proves nothing for either. The engine writes both from one configuration | Copy the log again from the server, never edited. If the server's copy is the same, do not approve the install, and report it as a defect |
| `does not carry its header's strategy identity`, or `its header's strategy version cannot be read`, or `the log's header records rules version "…", which is not dot-separated numbers` (for a log holding only its header: `its header records rules version "…", which is not dot-separated numbers, so it cannot be ordered against the other logs' rules`) | Fails the replay before any input is applied, whatever rules version the header records and whatever is declared: a committed record, input or decision, names another strategy or rules version than the header, `1.2` and `1.2.0` counted as different, or a version that cannot be read. Every committed record is checked: the opening configuration input, every later input (the run approval and Flex inputs the engine stamps, and the adapter's inputs, all of which carry the run's own strategy version) and every decision, refusal marks included. Only the build may differ. The candidate is compared with the recorded version, so such a log proves nothing, and its rules are not classified, so it never makes other logs look older. The message names the first such record by its position. A torn tail is not checked, as it is never replayed (ADR 0027) | Copy the log again from the server, never edited. If the server's copy is the same, do not approve the install, and report it as a defect |
| `its header's strategy "…" is not a live strategy` | Fails the replay: a log holding only its header names a strategy this build's registry does not hold, so it is not an abandoned start of this build's strategies (ADR 0029, point 2) | Check the log came from this system's engine; a strategy removed from the build cannot be shadow-replayed by it |
| `its configuration's strategy_id "…" is not a live strategy` | Fails the replay: the log names a strategy this build's registry does not hold (ADR 0029, point 2), so there is nothing to re-decide it with; there is no fallback strategy | Check the log came from this system's engine; a strategy removed from the build cannot be shadow-replayed by it |
| `the candidate composed strategy_id "…" and version "…" for a configuration naming strategy_id "…"` | Refuses the log before replay because the composed ID or the ID in the version differs from the recorded configuration | Fix the candidate so both IDs match the configuration and replay again |
| `cannot read the candidate's composed strategy version` or `the candidate's composed rules version "…" is not dot-separated numbers` | Refuses the log before applying any input | Fix the candidate's version to use `<strategy-id>/<rules-version>+<build>` with dot-separated numbers for the rules (ADR 0016) and replay again |
| `difference: …` and `FAIL` | Fails the replay; lists every difference | Do not approve the install; fix the build, or declare an intended change in its PR and run again |
| `input not recorded` and `stopped:` | The candidate could not apply or finish recording an input production read, so the rest of that log is not compared. In a log under the current rules this fails the replay; in a log under older rules it is reported and does not decide the result, though that log's account still needs a session compared under the current rules ("Logs recorded under older rules" above) | Treat it as a defect in the candidate (often an input version it no longer reads, ADR 0015) |
| `the candidate refused the close of N session(s) production's log does not record as refused the same way, so this log fails: …` | Under the current rules the log fails unless production recorded that it refused the same input for the same reason. Production records no close refusals today, so the log fails even if both builds agreed and every difference was declared. Under older rules the report says `reported for investigation, and the refused close itself does not decide the result` | On this FAIL, stop the upgrade. Re-running the same build on the same logs cannot clear it. Take the report and the copied logs to the supervisor or owner. Do not edit, delete or set aside any log by hand |
| `the candidate refused N input(s) without sufficient evidence` | Lists each affected input. Under current rules the log fails even when all decision differences are declared. Under older rules the line says `reported for investigation` | Check each record and input ID. For a venue report, inspect the candidate's mark. For other inputs, investigate why the candidate refused them. Preserve the original logs |
| `N log(s) lack sufficient evidence for a candidate refusal` and `FAIL` | Counts each affected current log once, including refused closes | Do not approve the install. For a refused close, follow the close row above. If production made the same refusal on another input, [investigate and take the result to the owner](#at-a-fresh-run-approval). Otherwise repair the defect or obtain complete, valid evidence and replay again |
| `abandoned start, nothing to compare` | Reports the log; does not fail the replay or count it | Nothing: it is the evidence a start that never recorded anything leaves |
| `this build hashes the recorded configuration as …` and `stopped:` | Fails the replay for a log under the current rules: the run is identified by its configuration hash, so this build cannot re-decide it. No declaration covers it. Under older rules it is reported only | Treat it as a defect in the candidate, unless the configuration's format was changed on purpose by a new rules version |
| `the candidate's engine failed processing input …` and `stopped:` | The candidate refused a broker snapshot or reconciliation, or counted an input and then failed. The rest of the log is not compared. Under current rules either stop fails the replay | Investigate a [refused observation](restart.md#when-the-engine-refuses-a-broker-snapshot-or-reconciliation). Treat a [failure after counting](engine.md#a-report-counted-before-the-engine-failed) as an engine defect. |
| `is recorded more than once in this log` and `stopped:` | Fails the replay: the engine never commits one input twice, so the rest of that log cannot be compared | Copy the log again; if the server's copy holds it too, report it as a defect |
| `account …: no session compared` and `FAIL` | Fails the replay: nothing was proved for that account under the current rules | For an account an engine still runs, copy its logs that hold a session; after an upgrade with no session closed yet, wait for one close. Never leave its logs out. For a name no engine runs any more, follow "Logs under a former account name", above |
| `… log(s) recorded under older rules name no account` and `FAIL` | Fails the replay: those logs cannot be replayed and the account cannot be read from the configuration they open with, so an account with no session compared may be missed. Each such log's own line says `names no account that can be read` | Find which account's folder it came from and copy it again. If the server's copy is the same, copying cannot help: the log is in a format that records no `account_id` where this build reads it. Check in that engine's installed configuration which account it runs, and that the report compares a session for that account and strategy up to the most recent close; only then leave that one log out of the copy and run again, keeping the original. If you cannot tell whose log it is, do not approve the install, and report it as a defect |
| `a log recorded under older rules holds a strategy identity difference` and `FAIL` | Any of these, in a log under older rules: the candidate's composed strategy version cannot be read, or its rules version is not dot-separated numbers; the candidate's composed strategy ID, or the ID in its composed version, is not the `strategy_id` the recorded configuration names; the configuration input the candidate composes has an unreadable strategy version, or one naming another strategy ID or rules version than the candidate's composed version; or a decision the candidate made, a new one or a refusal mark included, has such a version. Only the build may differ (ADR 0016) | Do not approve the install. Fix the candidate so its composed identity is readable and names the configuration's `strategy_id`, and its configuration input and every decision carry that identity (ADR 0016) |
| `the candidate's strategy identity was refused, which no rules change explains, so this log fails the replay` | The candidate's composed identity or the identity on its configuration input was refused. This fails the replay even under older rules | Do not approve the install. Fix the candidate's composition (ADR 0016) |
| `interrupted before the verdict, so nothing is proved` | If interrupted before report output starts, the command withholds the whole report. If interrupted while writing the body, it finishes that write and withholds the verdict. In both cases it fails without printing a verdict | Run it again to its end |
| `Logs recorded under older rules` | The replay reports those logs and their differences. They do not decide the result except as the `no session compared`, `name no account`, `strategy identity difference` and `the candidate's strategy identity was refused` rows say | Check that a subsequent rules change explains each difference |
| `declared but not seen` | Lists the declaration; does not fail the replay. For the committed logs' `expected.json`, `make check` fails on it | Check the change does what its declaration says; for the committed logs, remove the entry |
| `declaration 1 cites …, which the candidate tree … does not hold` | Stops before reading any log | Run from the candidate's root, or name it with `-repo` |
| `declaration 1 cites section "…" of …, which has no heading with that anchor` | Stops before reading any log | Cite the heading's anchor as GitHub links it (lower case, punctuation dropped, spaces as `-`) |
| `ti-release --engine` says `shadow-replay.txt does not end in PASS`, or the nightly run fails | Installs nothing. The release's other programs still install without `--engine` | Read the report: the release's `shadow-replay.txt`, or the run's summary. A defect: fix it in a pull request. An intended change: declare it in `cmd/engine/testdata/shadow-replay/expected.json`, naming its session and record, or, for a new rules version, add its logs with `-add-shadow-logs`. That merge gets a new tag and its own release; running the same tag's release again gives the same FAIL |
| `ti-release --engine` says it could not fetch `shadow-replay.txt` | Installs nothing: the release was made before results were published, or the download failed | Try again if the network failed; otherwise install the engine from a newer release |
| The release run fails at `Shadow-replay the engine it built` | No release is published: the replay hung past 10 minutes, or its result could not be written | Read the run's log; re-run it if the fault was passing |
