# Development guide

## Principles

1. Keep strategy and risk calculations deterministic and side-effect free.
2. Treat source methodology rules separately from experimental variants.
3. Record enough immutable evidence to explain every accepted and rejected decision.
4. Fail closed on unknown schemas, missing sequences, stale data, or uncertain brokerage state.
5. Prefer table-driven tests and replay fixtures over behavior hidden inside LEAN callbacks.

## Reducer transactions

`Reducer.Apply` uses one transaction boundary, `transact`. Every input handler
and emission builder is a method of the private `transition` type, which owns
the candidate state. They may mutate that candidate while deriving later
payloads, but every payload must validate and marshal before the builder returns
success. Only then are the candidate and its emission stream published. On any
error the candidate and ordinary emissions are discarded, including fill
acceptance: retrying a rejected fill must fail again, never become a duplicate.

The candidate is copy-on-write, so a transaction's cost follows what the input
touches rather than the size of the universe or the length of the run:

- `Reducer.begin` copies scalars, the Notional Account, the `delisted` map, the
  fill debits and the holds (ADR 0020, as amended 2026-09-24) eagerly for every
  transaction.
- Instrument state is copied on first access. `transition.instrument(id)`
  returns the transaction's own copy of that instrument, deep-copying the
  published state (indicator buffers, all three proposals, the Campaign and its
  Units) with `instrumentState.clone` the first time. `addInstrument` records
  an instrument the transaction creates. `peekInstrument` reads without copying,
  and only for a read that never mutates; `instrumentIDs` lists published and
  newly created instruments together.
- Accepted fills are buffered. `acceptedFill` checks the transaction's own
  fills, then the whole run's history; `recordAcceptedFill` buffers a new one.
  A recorded `acceptedFillState`, including its UnitIDs, is never mutated
  afterwards, which is why the published history is shared rather than copied.
- `commit` writes both overlays into the published maps. A rejection drops
  them, so nothing reaches published state.

Extension rules:

- Never index `r.instruments` or `r.acceptedFills` directly in a handler. Both
  are nil for the whole transaction, so a direct write panics and a direct read
  finds nothing. Use the accessors.
- Add new reducer-level state to `Reducer.begin` if it is small, or behind an
  accessor with an overlay if it grows with the universe or the run. Add new
  instrument state to `instrumentState.clone`.
- Record the new path's mechanism in `TestCloneCoversEveryReferenceTypedField`,
  which fails on any reference-typed path it does not name and checks
  `instrumentState.clone` against a real copy. Immutable `time.Time` location
  metadata may be shared.

This covers configuration, all fill kinds and `openCampaign` (including chained
Adds and Exit Orders), snapshots and cash movements, completed bars (including
indicator advancement and proposal expiries), delistings, and whole-stream
completion across instruments. Pure arithmetic and payload builders need no
separate nested transaction: they execute inside the same candidate. The public
Notional Account arithmetic object is independently usable; reducer-owned calls
always operate on the candidate account.

One existing failure diagnostic is deliberately preserved: finding a Campaign
without a valid Protective Stop emits an engine-state halt while leaving state
unchanged (the safety invariants in `docs/architecture.md`). Only that explicit
halt channel survives rejection; partial business decisions do not.

Transaction tests use the private build callback as their only fault seam. They
run the real handler, invalidate its last payload's required Rule, and reject it
with the real payload validator before returning from the callback. This tests
otherwise construction-unreachable final failures without adding a production
validator override. Separate tests trigger actual builder failures through Apply.
These mechanics do not change strategy rules, decision order or payload bytes
(ADR 0016); the decision corpus and journal/registry goldens stay unchanged.

## Floating-point determinism: never leave a multiply-add fusible

Go permits an implementation to fuse `a + b*c` into a single fused multiply-add, "possibly across statements", and arm64 does while amd64 does not. The fused form keeps the full-precision product, so the two architectures produce results that differ in the last bits — and a platform whose journal must be byte-identical for replay equivalence (ADR 0017) cannot afford that. This is the determinism rule in `.greptile/rules.md` applied to the arithmetic itself: same inputs, same configuration, same code version, same decisions — on any machine.

An explicit conversion is the only barrier the language guarantees, so every product that feeds an addition or subtraction is rounded before it. `internal/sizing.Product` performs that conversion and names the intent; `internal/indicator` and `internal/fills`, which do not import that package, state the same barrier inline:

```go
total += sizing.Product(risk, dollarsPerPoint)      // an accumulator
level := entryPrice - float64(stopMultiple*campaignN) // inline, same barrier
```

Three things to know:

- **`x += a*b` is the same shape** as `x = x + a*b`, and it is the worst case: the divergence compounds with every term instead of appearing once. The weighted entry and exit prices, and the aggregate open risk, are all accumulators.
- **Assigning the product to a variable first does not help.** The specification allows fusion across statements; only the conversion is a barrier.
- **`a*b*c` with no addition is not fusible** and needs nothing. Do not "fix" it.

Round in the producer *and* in any `event` payload validator that re-derives the same value, or the two will disagree.

It cost a real defect to learn, twice over. `internal/strategy`'s whole-life exit price fused on arm64, and the committed golden journal — the first artifact in this repository that has to be byte-identical across machines — failed in CI on amd64 while passing locally. The first sweep then missed every `+=` site, because the walk that found the others only looked at expressions and not at assignments; the golden passed anyway, because that fixture's numbers happened not to differ at those sites. The fixture's bars, given enough opening cash, buy four Units whose products need more than 53 bits; `cmd/backtest`'s fusion tests run that Campaign and hold the sensitivity in place, and the declared Variant's golden commits it.

`internal/floatingpointaudit` enforces the local `+`, `-`, `+=` and `-=` shapes
in production and test Go files throughout the module, using `go/types` to exempt integer
arithmetic and compile-time constant products. Explicit product conversions
are rounding barriers. Generic constraints are checked for permitted floating-point
terms, including mixed integer/float unions; embedded constraints intersect their
type sets. The test uses the Go toolchain's package selection, so each CI
architecture checks its own active files, including internal and external test
packages, packages containing only tests, and `CgoFiles`. Test-package import
remapping uses the corresponding export data. Cgo's generated
Go inputs provide type information for C types and source locations for diagnostics;
the original sources also participate in test-cache invalidation. Test expectations
need the same rounding barriers as production calculations: otherwise both can
fuse and agree locally while concealing cross-architecture differences.

The scope includes `cmd/` and `transport/`, including packages nested under
`transport/`, without a benchmark exception.
An audit of `cmd/backtest` found no floating-point decision arithmetic: it copies
fixture/configuration inputs and delegates calculations to `internal/strategy`
and `internal/fills`. Ordinary transport code frames and validates envelopes
without computing prices or risk. The wider guard enforces rounding wherever
future arithmetic is added. See [the scope audit](audits/floating-point-scope.md)
for the exposed sites and regression evidence.

The guard does not trace products across statements or function calls, including
inlined callees. CI runs the Go suite on amd64 and arm64 against the same committed
goldens; sensitive fixtures remain necessary to expose semantic divergence.
The required check `go` succeeds only when every job that gates a merge succeeds
("What CI runs", below), both architectures' among them.

## Source comment standard

A doc comment states three things and no more:

1. **What the thing does** — one sentence, plainly.
2. **The rule it implements, with its citation** — a page/timestamp reference into `docs/methodology/`, an ADR number, or a `CONTEXT.md` term. Principle 3 above.
3. **Any invariant a caller must uphold** — including a warning that exists because the opposite was once wrong (a look-ahead bug, a schema misread, a risk-multiplication defect). That warning is exactly as load-bearing as the code beside it and must survive any later edit to the comment.

A doc comment does **not**:

- Narrate what the next line plainly does.
- Restate its own rationale in a second or third paragraph once the first has made the point.
- Reference a ticket number, a PR number, a review round, or "call site N". That information is reachable from `git blame` to the commit, the linked issue, and the PR — a comment naming a ticket is stale the day it closes, and it is written for the reviewer of that week, not the maintainer of next year.

`make lint` (and so `make check` and CI) enforces the last point mechanically: `scripts/comment-refs/comment_refs.py` fails on a Go or Python comment or docstring, or a whole-line `#` comment in a shell script, Makefile, Dockerfile, workflow, systemd unit, TOML, `.env` or `.conf` file, that contains a ticket or PR reference (`#123`, `PR 45`, `issue 12`, `ticket 12`, `pull request 3`, a GitHub issue or pull URL, `owner/repo#432`, `GH-432`) or review wording (`review round`, `per review`, `this branch`). It reads comments only: strings, hex colours, `# noqa` and shebangs pass. `docs/`, Markdown and `research/history/` (kept as evidence) are not read. There is no allow-list; reword the comment to cite its rule, ADR, lesson or manual chapter. A domain object that happens to be a GitHub issue (the triage job's alert issues) is described without the `#` or the word "issue" before its number, for example "alert numbers 201 down to 1". Consecutive comment lines are read as one block, so a reference broken across a line end is still found. It fails closed: a file passed by name that it cannot read or parse, or of a type it does not read, fails the run with a one-line message. Its tests and fixtures are in `scripts/comment-refs/`.

When trimming an existing comment to this standard, treat every citation and every invariant as a fact, not prose: if removing a sentence would delete a fact recorded nowhere else, move the fact to the relevant ADR or the issue's Findings before deleting the sentence — never delete a fact outright.

**Good**, from `internal/indicator/channel.go` — states the rule with its source, then a named invariant that exists because the opposite was a real, shipped bug:

```go
// EntryChannel is a rolling window that reports the highest high among the
// last Length completed bars Added to it (CONTEXT.md: "Entry Channel"). The
// Turtle Rules p.19: System 2 enters when price exceeds the highest high of
// the preceding 55 completed bars (ADR 0002).
//
// # Evaluate-then-add: the ordering that fixes the prototype's headline bug
//
// Extreme reports the channel high computed from the values Added so far,
// and nothing more. Callers MUST call Extreme to evaluate the bar under
// decision BEFORE calling Add with that same bar's high. Getting this
// backwards — adding the current bar to the window and then reading
// Extreme — is the exact defect the legacy QuantConnect prototype shipped
// with...
```

**Bad** — this codebase's own `event.FillSchemaVersion` comment, before this standard was applied to it:

```go
// Bumped to 2 for #12: Kind and CampaignID were added, and Kind is required
// (an empty Kind decodes from a schema-1 record and is not a recognised
// value, so a schema-1 fill is rejected outright rather than silently
// interpreted as an entry — ADR 0015's rule, applied here at the payload
// level, the same way #10 bumped ConfigurationSchemaVersion for
// DollarsPerPoint and RiskAtStopFraction).
```

The ticket numbers age the moment those tickets close, and the same fact (which field forced which version, and why an old record must be rejected rather than reinterpreted) is stated without them, in the current source: a bulleted, per-version list citing ADR 0015 once, with no ticket number anywhere.

## Python lint

`make adapter-test` (and so `make check` and CI) first runs ruff over `adapter/` with `adapter/ruff.toml` (`scripts/ruff/ruff.sh`). The rule set is deliberately small: Pyflakes (`F`: unused imports and variables, undefined names) and pycodestyle's error classes `E4`, `E7` and `E9`. It ignores `E402` (every test module puts its package on `sys.path` before importing it), `E731` and `E741` (style). Style rules such as `UP032` (f-strings) and pytest rules such as `PT027` are not selected: the suites are `unittest`, and style stays with review. `scripts/ruff/test-ruff.sh` checks that an unused import fails the lint.

Ruff is pinned by version and SHA-256 in `scripts/ruff/requirements.txt` (`docs/dependency-policy.md`, "Ruff") and installed on first use into `~/.cache/trendinvesting/ruff-<version>-<key>/` (`TI_TOOLS_CACHE` moves it), outside the repository, so worktrees share one copy. `scripts/ruff/ruff.sh path/to/file.py` lints one file.

## Shell lint

`make lint` (and so `make check`) runs shellcheck over every tracked `*.sh` file, the way CI's `workflow-and-shell-lint` job does: the same files, no extra options (`scripts/shellcheck/shellcheck.sh`). The version is pinned in one place, `SHELLCHECK_VERSION` in the workflow-level `env` of `.github/workflows/ci.yml`, and the script reads it from there. CI installs the checksum-verified release in both the `workflow-and-shell-lint` job and the `go-amd64` job (which runs `make check-main`, whose lint this is). The local script checks only the version, not a checksum (CI verifies the release checksum). It fails, with a link to the pinned release, when shellcheck is missing or is any other version, and when `git ls-files` fails; it never skips. An empty file list passes, as in CI. `scripts/shellcheck/test-shellcheck.sh` checks that an unquoted variable (SC2086) fails, that a clean file passes, that a missing or different version fails naming the pin, that a missing pin, a failing git and the no-argument path behave as stated, that the pin is set once and installed in the job that runs `make check-main`, and that the same workflow cancels only the jobs of a pull request's replaced head.

## Local checks

Before pushing, run the tests for what you changed and `make lint`. CI runs the
full suite on every push to a pull request, and it gates the merge (`AGENTS.md`,
rule 2). A new push cancels the unfinished jobs of the head it replaced, whose
`go` check then fails; the merge reads only the current head's result. No other
event cancels a job, and a run on `main` is never cancelled. Don't re-run a
replaced head's run by hand while the current head's is going: it would cancel
the current head's jobs, whose `go` would then fail until they are run again.
To run the same checks locally:

```sh
make check
```

`make check` runs its checks (`make check-run`) under its worktree's own
temporary folder, `/tmp/ti.` and eight hex digits (the CRC of the physical
path of the folder `make check` is started in), set as `TMPDIR`
(`scripts/isolated-tmp/run.sh`). The wrapper empties that folder when a run
starts and again when it ends, pass or fail (unless a process the run left
behind still holds the lock, below), and leaves the empty folder in
place, so an unchanged second `make check` in the same worktree sees the
same `TMPDIR` and `go test` shows `(cached)` for packages whose tests read
the temporary folder (`t.TempDir`, `os.TempDir`): `go test` reuses a cached
result only while the environment its tests read is unchanged. Before
emptying, the wrapper refuses, and runs nothing, unless the checksum is all
digits, the path is exactly that shape, is a real folder (not a symlink)
owned by the user (decided in one `find` that follows no symlink; a missing
folder is made first, then checked), and is neither the `TMPDIR` it
inherited nor a parent of it (a run nested in its own worktree's run).
Emptying never follows a symlink out of the folder, and grants the owner
read, write and search on any leftover subfolder that lacks them, so a
folder a killed test left unreadable does not block the next run. Runs in
different worktrees on one machine get different folders and so share no
temporary file or lock file: a test's Flex ledger, for one, takes the token
lock on its folder's parent, which a ledger straight inside a shared
temporary folder would make that shared folder. **A second `make check` in
the same worktree while one is live is refused**: before emptying, the
wrapper takes the kernel's lock (`flock`, through `perl`, since macOS has no
`flock` command) on the sibling file `/tmp/ti.<digits>.lock`, and every
process the run starts inherits it. The kernel drops the lock when the last
of them ends, however it ends, so a crashed run leaves no stale lock, and a
command that outlives a killed wrapper still holds it. A refused run prints
`lsof /tmp/ti.<digits>.lock`, which lists the processes holding the lock:
wait for them, or end them by hand once you have seen they are left over.
**Never remove the lock file**: the empty file stays in place between runs,
and removing it while a run is live would let a second run lock a new file
of the same name. The wrapper refuses, and runs nothing, when the lock
cannot be decided: the path is not a regular file owned by the user (a
symlink or a folder, say), the file was replaced while it was being locked,
or `perl` fails. A process started with its inherited descriptors closed
(Python's `subprocess` closes them by default) does not hold the lock, so
one that outlives every other process of its run is not seen. Use a worktree
per concurrent run.

What `go test`'s cache does not see: a cached result is reused when the
test binary, its flags, the environment variables the test reads and the
files inside the module it opens are unchanged. It does not track the date
or time, files read by a process the test starts (a Python adapter or a
shell script), or files outside the module. A Go package whose tests start
such a process, or depend on today's date, can show `(cached)` in a local
`make check` after that script or the date has changed. Run
`go test -count=1 ./...` to rerun every Go test when one of those inputs
has changed.

A TERM, HUP or INT sent to the wrapper is passed on to the command it
started, the inner `make`, by that pid only (INT as TERM, since a command
the wrapper starts in the background ignores INT; a signal that arrives
before that command has started is held and passed on once it has). What
the inner `make` does with its own children on that signal is up to `make`:
a test process below it that outlives it can be left running in the folder.
While such a process holds the lock, the wrapper's exit leaves the folder
unemptied and says so, and the next run in that worktree is refused. The
folder's name stays short because `cmd/triage` makes a Unix socket inside it
and a socket's path is bounded (104 bytes on macOS); a folder under the
worktree is too long. A test keeps its own files and locks inside its own
temporary folder, and starts no listener on a fixed port.

A failing suite fails `make check`. `make isolated-tmp-test` proves the
wrapper's part of that on a stand-in Makefile, not the real `check-run`: the
wrapper exits non-zero around a stand-in target whose Python unittest fails
and around one whose `TMPDIR` is removed while its test is using it (the
removed folder shows as `FileNotFoundError` in the log), and `make` runs no
later recipe line after the failing one. The real `check-run`'s
prerequisites (the `check-run:` line in the `Makefile`) stop at the first
failure by `make`'s default stop-on-error alone: nothing there passes `-k`,
sets `.IGNORE` or prefixes a recipe line with `-`.
Nothing in this repository removes or empties another worktree's `/tmp/ti.`
folder: `run.sh` empties only the one derived from the folder it is started
in, and every other test or script that removes a temporary folder removes
one it made itself (`mktemp -d`, `mkdtemp`, `TemporaryDirectory`,
`t.TempDir`), never the temporary root or a sibling. The wrapper's own test
starts every `run.sh` run in a stand-in folder of its own (never the
worktree, whose folder is the outer `make check`'s), first checks that the
`/tmp/ti.` folder derived from that stand-in does not exist yet, and removes
on exit only those folders and their lock files. Its one mid-run removal,
of a `run.sh` run it started itself, happens only while that folder is
exactly `/tmp/ti.` and eight hex digits, an existing directory that is not a
symlink, derived from one of its own stand-ins, and neither the test's own
inherited `TMPDIR` nor a parent of it, compared as written and with symlinks
resolved. The test refuses, and fails, removing nothing, for any other
folder a run reports. The test also shows, on a tiny module of its own with
its own build cache and the `Makefile`'s own `go test` flags, that a second
unchanged run shows `go test`'s `(cached)` for a `t.TempDir` test (it prints
a `SKIP:` line when `go` is not installed). A run's folder that vanishes
mid-run was therefore removed by nothing in this repository's checks, for
example by hand or by another program.

Record `make check`'s own exit status, never that of a pipe it feeds: after
`make check | tee log`, `$?` is `tee`'s.

To run a Turtle backtest and verify the journal it writes, see `docs/running-a-backtest.md` (retired with Turtle, ADR 0029).

Three separate journal checks answer different questions:

- `backtest -verify <journal>` checks the hash chain (ADR 0017): was recorded
  evidence altered without repairing the chain? It does not execute the strategy.
- `backtest -replay <journal>` feeds all recorded inputs, **including recorded
  fills**, through a fresh reducer and compares decisions. It checks reducer
  equivalence, so it cannot detect changes in the simulator that produced fills.
- `backtest -rerun <journal>` reconstructs configuration, completed bars,
  corporate actions and the opening cash (the first account snapshot, which
  precedes every fill; the simulated account states the rest), then runs the same
  `drive` pipeline as a backtest, regenerating fills (ADR 0005) and decisions.
  It compares every ordered record, including sequence, kind, chain hash and
  canonical envelope bytes, plus every header field. It reports the first
  record divergence as a **pipeline divergence**. JSON layout and equivalent
  timestamp zones are normalized; payload bytes are exact. No run-specific
  field is dropped: timestamps derive from events and the original build suffix
  is retained after checking the rules version. This is canonical record
  equivalence, not literal file-byte equality.

A changed simulator can fail `-rerun` while `-replay` passes. Since `-rerun`
compares record hashes too, it also detects chain differences; `-verify` remains
useful on its own and does not require a reproducible run. All checks leave the
original evidence untouched. Re-run shares replay's strategy, configuration
hash, rules-version, identity and span refusals. Missing inputs, unsupported
schemas or input types, repeated configurations, a first account snapshot
that follows a fill, and a missing final completion marker fail closed. Every
later account snapshot is accepted as the simulated account's derived output. Incomplete runs may lack the bar that caused an
already-recorded fill, and their interruption/record limit is not journalled;
re-run therefore refuses to guess how they stopped. It bounds regenerated
records at the recorded count plus one input boundary to detect extra output.
The `-variant` registry label is not recorded in the journal and does not affect
execution; all Variant trading settings and strategy identity are reconstructed
from the recorded configuration (ADR 0012). Re-run needs no registry or original
fixture files.

Go code must be formatted with `gofmt`. New behavior should include focused tests, including failure cases and invariant checks.

### What CI runs

CI runs all of `make check` on amd64, in two jobs at once so that the merge
waits for the longer one, not for their sum:

| Job | Runs |
|---|---|
| `go-amd64` | `make check-main`: every check of `make check` but the deploy tests |
| `deploy-amd64` | `make deploy-test`: the shell and Python tests of `deploy/` |
| `go-arm64` | the race-enabled Go tests and `make adapter-test` |
| `workflow-and-shell-lint` | actionlint and shellcheck |
| `rule-surface-append-only` | on a pull request, the released rule surfaces against the base branch |

Both amd64 jobs use the same wrapper and `TMPDIR` rule as a local
`make check`, whose `check-run` is `check-main` and then `deploy-test`. The
main-branch ruleset requires only the job `go`, which needs all five and
fails unless each succeeded. `make ci-jobs-test` (part of `make check`) reads
the `Makefile` and `ci.yml` and fails when a check of `check-run` is run by no
job that `go` needs, when a check in the test's own list is gone from
`check-run`, when a step that runs one has a condition or may fail
unnoticed, when `adapter-test` no longer runs both adapter suites, when `go`
differs in any line but a comment from the job the test expects, or when a job
is missing from its `needs`. So a new check is added to `check-main` and to
that list, and a new job to `needs`, to `go`'s test and to the test's `RESULTS`.

### Parallel Python suites

`make adapter-test` runs each adapter suite through
`scripts/parallel-tests/run.py`: every `test_*.py` in a process of its own, at
most four at once (or one per processor, if fewer; `-j` sets it). Standard
library only. Each process discovers its module as `python3 -m unittest
discover` does, has its own temporary folder under `TMPDIR`, removed when it
ends. The run prints its name when it starts, so a log cut short still names a
hung one, and its time and test and skip counts when it ends; a failing one, or
one still running when the run is interrupted, prints its whole output.

The run fails closed. It passes only when every process exited 0 and reported
at least one test, and the ids of the tests that started are exactly those
one discovery of the whole suite finds. So an import error, a crash, a
signal, an early `os._exit(0)`, a module with no tests, and a class skipped in
its `setUpClass` each fail it. (The last means `make adapter-test` needs Go
installed, as the engine tests do.)

The `Makefile` names the exceptions:

- `--split MODULE` gives each class of a module its own process, and
  `--split MODULE.CLASS` each test of that class: `test_memory`, which takes
  most of the market-data suite's time, and its `MomentumMemoryBudgetTest`,
  which takes most of that; and `test_ira` and `test_rehearsal`, two of
  the longest IBKR modules, whose time is mostly waits. A split module also
  starts before the others. A class split by test runs its `setUpClass` once
  in each process.
- `--alone MODULE` runs a module after the others, with nothing beside it.
  Use it for a module that asserts a bound of about a second or less on real
  elapsed time (`test_maintenance`, `test_real_client`, `test_shutdown`,
  `test_bounded_read`), rather than loosening the bound.

Interrupted by a TERM, HUP or INT, the runner ends only the processes it
started ("Ending processes", below). `make parallel-tests-test` runs its tests.

## The uncovered-branch audit

A coverage percentage cannot detect a branch that has become unreachable: dead code raises the denominator and moves the score by a fraction of a point, so a defect that makes a path impossible to execute — and any second defect sitting on that path — passes a coverage floor unremarked. That has happened here twice.

`internal/coverageaudit` compares the SET of statements no test executes against `exclusions.json`, a checked-in list of the blocks that cannot be executed. Every entry names a reason, and only two are admissible:

- **unreachable by construction** — a value this code has just built cannot fail its own contract (`json.Marshal` after the validated-payload-json invariant below is established; `Validate` on a payload assembled from already-validated figures a few lines above);
- **unreachable by a named domain invariant** — a rule makes the state the branch tests for impossible, and the reason says which rule. Where the invariant is cheap to assert, a test asserts it, so the day it stops holding the list is forced to be re-read rather than quietly becoming wrong.

"Nobody has got round to it" is not a category. A missing test is a missing test.

Each entry identifies one block by file, enclosing function, statement text and occurrence: its 1-based ordinal among all blocks with identical text in that function, including covered blocks, in source order. An omitted occurrence defaults to 1. The key survives edits outside the function and edits inside it that do not add, remove or reorder identical statements. `TestIdenticalGuardsCannotExchangeCoverage` ensures exchanging which identical guard is covered fails the audit even when the total uncovered count is unchanged; `TestEditsAboveExcludedGuardPreserveExclusion` ensures unrelated edits above a guard preserve its exclusion. The dump lists each occurrence separately and omits the default occurrence; it does not supply reasons for you. Legacy counts of zero (the default) or one remain accepted, but grouped counts are rejected.

The audit fails in both directions: an unlisted statement that becomes uncovered, and a listed one that becomes covered or no longer exists. It generates its own coverage profile, so `go test ./...` enforces it. Prefer this default whenever inputs have changed.

`COVERAGE_AUDIT_PROFILE` accepts an existing profile only under a caller-maintained freshness contract: use it immediately after a successful, complete test run against the same checkout, test options, toolchain, environment and external inputs. The audit rejects profiles older than any repository Go source (including tests), `go.mod`, `go.sum`, or file under `testdata/`. This catches a new test even when the production source spans did not move.

That timestamp check is a tripwire, **not proof of freshness**. Deleted files, preserved or coarse timestamps, a checkout restored from an archive, and changed external inputs can leave an old profile looking current. Regenerate after such changes. A stale profile can still report an excluded block as uncovered even though a fresh run would cover it; reuse is not safe unless the caller can uphold the contract. To generate and immediately audit a repository-wide profile from the module root:

```sh
COVERAGE_AUDIT_CHILD=1 go test -race -covermode=atomic -coverprofile=coverage.out ./... &&
COVERAGE_AUDIT_PROFILE=coverage.out go test -count=1 ./internal/coverageaudit/
```

The child marker skips the audit only during profile generation; the second command enforces it. After a refactor renames a function, re-author the list wholesale rather than by hand:

```sh
COVERAGE_AUDIT_DUMP=/tmp/uncovered.json go test ./internal/coverageaudit/
```

The audit covers only `internal/`, where every strategy, risk and reconciliation rule lives. A supplied `./...` profile is filtered to that same scope; entries outside this module are rejected. `cmd/` and `transport/` are held to their own tests. Evidence-retention paths must meet the same testing standard, but are not matched against this exclusion list.

### validated-payload-json

For every event payload `p`, `p.Validate() == nil` implies `json.Marshal(p)`
succeeds, provided the value is not mutated between the two calls. Each
timestamp is checked by `writableTime`, which calls `time.Time.MarshalJSON`;
required timestamps are also checked for zero. Numeric validation checks every
float, including nested structs and slice elements, for finiteness.

`internal/event`'s `TestValidatedPayloadsMarshal` tests this implication for
every payload type with valid fixtures, boundary mutations of every JSON-visible
leaf, and reproducible generated mutations. `TestMarshalInvariantIncludesEveryPayload`
compares the fixtures with the package's declared payload types, so adding a
type requires extending the property test. The traversal fails on unsupported
field types instead of silently skipping them. `TestPayloadTimestampsRejectUnwritableTimes`
independently tests a year outside 0–9999 and a +24:00 offset for every timestamp
field. These are regression checks, not substitutes for asking the encoder.

The timestamp-free payloads are `ConfigurationPayload` (ten finite-checked
floats, including `NotionalAccount` and `Commission`, plus strings and integers),
`EngineStatePayload` (three strings), and `RunCompletedPayload` (empty). They
participate in the same property test. The invariant applies to payloads, not
envelopes or journal headers: `journal.TestWriteReturnsTimestampEncodingErrors`
exercises their encoding-error path, which must not be excluded from coverage.

## The decision corpus: a rule change without a RulesVersion bump

`internal/strategy.RulesVersion` is hand-bumped (ADR 0016). Two guards check that a bump actually happened:

- `RuleSurfaceFingerprints` (`rules_version.go`) hashes every declared `Rule*`/`ADR*` and numeric rule constant. It catches a renamed or re-valued constant.
- `internal/strategy/testdata/decision-corpus/<RulesVersion>.json` pins `{scenario name: hash}` for every scenario `stream.run()` (`campaign_test.go`) drives the reducer through, hashing its emitted decisions and any run error, with `strategy_version` excluded so relabelling a build never trips it. `TestMain` (`decision_corpus_test.go`) compares the current run against the pinned file for the CURRENT `RulesVersion` once every test has finished.

Neither guard reads a rule's own logic. The fingerprint sees a changed CONSTANT; the corpus sees a changed DECISION. Between them they catch a rule change that either renames/re-values a declared constant or alters the outcome of some recorded scenario — but a changed PREDICATE that no recorded scenario happens to exercise is invisible to both, honestly (see the corpus's own doc comment). This is why the fixture set matters: a scenario that never exercises the new behavior gives the corpus nothing to catch it with.

The sharpest form of that gap is **a new rule arriving together with the tests that exercise it**. Those tests are new scenarios, and a new scenario is admitted by `-update-decision-corpus` with no bump, so the corpus stays green. The 1.2.0 -> 1.3.0 withdrawal rule has exactly that shape. Removing the withdrawal debit alone from the current tree changes the decisions of six scenarios — `TestCashMovementSpendable/*` and `TestAWithdrawalReducesTheCashAnAddIsCheckedAgainst` — and every one of them was added in the same change as the rule. No scenario that predates it exercises a withdrawal. (Replaying that change against a 1.2.0 corpus does trip five older cash-skip scenarios, but only because the same change also moved the decline payload to schema 3 and reworded its detail; the rule itself would have passed.)

So when the corpus asks you to add scenarios, ask of each one whether the previous build would have decided the same thing. If not, the behaviour it pins is new, and that is a rule change needing a bump, not an add. No mechanical check answers that question; the failure message asks it so that a reviewer is not the only one who does.

**What trips the corpus:**

- A pinned scenario's hash differs from what this run recorded: the reducer decided something different under an unchanged `RulesVersion`. Per ADR 0016 this is a rule change, not a journal-replay divergence, and needs (1) a `RulesVersion` bump, (2) a new `testdata/decision-corpus/<new-version>.json`, and (3) a new row in `RuleSurfaceFingerprints`.
- A scenario recorded but not pinned (a new test) fails, asking for `-update-decision-corpus` (adds only).
- On an unfiltered run (no `-run`, `-skip` or `-short`) **whose tests all passed**, a pinned scenario that was not recorded at all (a renamed or deleted test) fails, asking for `-update-decision-corpus` to drop it. A filtered run never enforces this, since it recorded only a subset. Neither does a failing run: a test that failed, or that `-failfast` stopped before it ran, may never have reached `stream.run()`.

`-update-decision-corpus` writes nothing from a run with failing tests, since the corpus records what the reducer decides when its tests pass. A run with `-count` other than 1 skips the corpus check entirely: repeated iterations can't be told apart from repeated calls within one test, so checking would only report false new scenarios. `make check` runs with neither.

**After a deliberate rule change:**

1. Bump `internal/strategy.RulesVersion` and append its row to `RuleSurfaceFingerprints` (or record that the fingerprint is unchanged, as the 1.2.0 -> 1.3.0 predicate changes did — see that map's comments).
2. Run `go test ./internal/strategy/... -update-decision-corpus` unfiltered. Because the new version has no pinned file yet, this generates `testdata/decision-corpus/<new-version>.json` from the current tree in full.
3. Review the generated file's diff against the previous version's like any other evidence: it is what the reducer now decides for every scenario in the suite.
4. Never edit a previous version's corpus file — it is append-only history, exactly like `RuleSurfaceFingerprints`.

`-update-decision-corpus` never overwrites a changed hash for the CURRENT version, flag or no flag: that refusal is the tripwire itself. If it fired unexpectedly, the change was not the refactor it looked like; find out what state it changes before touching `RulesVersion`.

## Ending processes

A program that ends processes ends only the ones it started, never "every
process it may signal" (owner rule, 2026-10-22, after a test's stand-in ran
`kill -KILL -1` as the owner and ended every program of the owner's
session):

- A command started in a group of its own (`Setpgid`) is ended with
  `procgroup.Kill(pid)` (`internal/procgroup`), which refuses any pid of 1 or
  below, so its target is never -1 (every process) or 0 (the caller's own
  group). `procgroup.Kill` and `procgroup.WaitGone` are the only kill(2) callers.
  `WaitGone` uses the same pid guard and only probes with signal 0; its
  polling is bounded and never sends a terminating signal. It treats EPERM
  from the probe as the group being gone: every service runs as one
  unprivileged user under `NoNewPrivileges`, so nothing it started can hold
  credentials it cannot signal, and EPERM can only mean the id was reused.
- The triage job's gate ends the gate user's processes in one function,
  `pkillGateUser` (`cmd/triage`), which resolves the gate user's UID and
  refuses unless it exists, is not the job's own and is not root, asks
  `sudo -l` whether the gate's fixed rule allows exactly
  `pkill -KILL -U <that UID>`, runs it, and fails while `ps` still shows a
  live process of that UID's; a failure makes the gate unavailable, never
  a passed check.
- `scripts/isolated-tmp/run.sh`, which runs `make check`'s checks, passes a
  TERM, HUP or INT it receives to the one command it started, by that
  command's exact pid (`kill -TERM "$child"`, refusing a pid of 1 or below),
  and to nothing else: not to that command's own children, and, apart from
  the few steps between the reap and the clearing of its record of the pid,
  not to that pid once the command has been reaped, when the pid may belong
  to another process (the window is narrowed, not closed; the exit status
  survives it, since `wait` returns the remembered status). Its test signals only a wrapper it started itself,
  by its exact pid: TERM or HUP with a `sleep` as the command, asking `ps`
  whether that `sleep` still runs, and KILL to stand for a crash, where the
  command left running ends on a go-ahead file, never on a signal.
- `scripts/parallel-tests/run.py` signals only the test processes it started
  and has not reaped, each through its own `Popen` handle, and only when it is
  itself interrupted: TERM, then KILL after ten seconds. Its test sends TERM
  to one run it started, the same way.
- No other source names `kill`, `pkill` or `killall` as a command, and none
  passes `-1` beside one.
- A test never reaches either for real, and, apart from that wrapper
  test and the parallel runner's, signals nothing itself (it
  asks `ps` whether a process it started still runs): a stand-in `sudo` or
  `sandbox-exec` refuses (exit 97) any command line naming `kill`, `pkill`
  or `killall` anywhere in any argument, a `sh -c` payload included; a gate
  built in a test ends its processes through a fake, and `pkillGateUser`'s
  own test hands it a stand-in `sudo` that records its arguments and runs
  nothing.

`internal/procgroup`'s `TestNoKillOutsideTheGuardedFunctions` fails the
build if any source under `cmd/`, `internal/` or `transport/`, tests and
shell scripts included, calls `kill(2)` other than through
`procgroup.Kill` and `procgroup.WaitGone` (`syscall`'s or `x/sys/unix`'s
`Kill`, under any import name), or names a signalling program as a command (a path to one, one
started by `exec`, or one followed by its arguments, in any string a test
writes as a script or hands to `sh -c`) outside its short list of guarded
declarations. The procgroup folder remains exempt from that scan, but the
same audit reads `procgroup.go` and asserts that only `Kill` and `WaitGone`
reference `syscall.Kill`; `TestTheAuditCatchesEverySeededKill` proves it catches each
form, the exact `kill -KILL -1` among them.

A test that binds a Unix socket under `/tmp` (for a path short enough for
the socket's bound) makes its folder under `TI_TEST_SOCKET_DIR` when that
is set and not empty: the triage gate allows sockets only in each run's own
folder.

## Package boundaries

- `cmd/` contains executable composition only.
- `internal/event/` owns the shared event envelope and transport-level validation.
- `internal/replay/` owns deterministic application of recorded events.
- `internal/indicator/` owns pure, side-effect-free strategy arithmetic (True Range, N) with no knowledge of events or replay.
- `internal/sizing/` owns the pure risk arithmetic that turns a volatility reading into a whole number of shares and the Risk at Stop it implies (ADR 0003), kept separate from `internal/indicator/` because sizing commits capital rather than measuring a price series, and likewise knowing nothing of events or replay.
- `internal/strategy/` owns the `replay.Handler` reducers that turn a validated event stream into decision events.
- `internal/journal/` owns the run's journal: the append-only file of input and decision records, the hash chain that makes an edit to one detectable (ADR 0017), and the `Verify` path that recomputes it — knowing nothing of strategy rules, and deliberately not answering replay equivalence's question.
- `internal/registry/` owns the run registry: the record of every run under its configuration hash (ADR 0012), the closed status vocabulary, and the layout that makes the record append-only and mergeable — one file per run, in a directory named for the hash, with no index file for two branches to conflict over. It performs no I/O of its own: like `internal/journal/` it defines the record and where it belongs, and `cmd/` installs it.
- `internal/fills/` owns the intraday fill model (ADR 0005) and the cost model (ADR 0013): the resting orders in force for an instrument, learned from the reducer's own emissions, and the per-Session protocol (`RunSession`, ADR 0021) that turns one Session's completed bars into `execution.fill` events indistinguishable in shape from adapter-produced ones — kept separate from `internal/strategy/` because it decides what a venue did, never what the strategy should do.
- `internal/targetweight/` owns the target-weight strategy module (ADR 0026, point 1): a `replay.Handler` that decides each account's target weights and records them as `strategy.targets.decided`, sharing nothing with `internal/strategy/`. Its rule cores are subpackages (`boost/`, `momentum/` and `glide/`), pure arithmetic over adjusted closes that know nothing of events.
- `internal/orderplan/` owns the strategy-independent order planner (ADR 0026, point 2): it turns a target decision, the account snapshot and configuration into `strategy.order.planned` orders, and knows no strategy rule.
- `internal/risklimit/` owns the hard-limit gate outside the strategy (ADR 0026, points 3 and 4): each planned order is released or refused, and a breach moves the account to Degraded or Halted. It also holds the engine state and its scope, the kill switch, the latest broker snapshot and the margin-cushion alarm, and decides when the sale back to 98% goes; the sale's sizing is `internal/orderplan`'s.
- `internal/reconcile/` owns the reconciliation classifier (ADR 0019, "Explain changes by causing events"): the journal's book, the fills and corporate actions since it, and IBKR's observation give each position and the cash a residual, classified matched, explained, unexplained or unverifiable, with the scope an unexplained result degrades. It is pure and never adopts a broker figure; `internal/risklimit` holds the book and moves the engine state from its result.
- `internal/restart/` owns the restart rules (ADR 0019, "The state survives a restart"; ADR 0026, point 5; ADR 0027 §6): which earlier log is the latest run, which logs are abandoned resume attempts or abandoned starts, how a log that cannot be read is classified, and whether a fresh run's approval restores the latch and incident the approved log ended in without loosening them. Its functions are pure over already-recovered records; the commands (`cmd/engine`, `cmd/dashboard`, `cmd/reporter`) list the logs through `internal/journalquery` and read them.
- `internal/targetweight/momentum/` owns the IRAs' momentum combination rule (ADR 0026 point 1): universe ranking, 12-1 scores, the sector cap, inverse-volatility weights and risk-off, as plain inputs and outputs with no events, sharing nothing with `internal/strategy/` (AGENTS.md rule 4).
- Future strategy packages must not import LEAN, database, or transport implementations.
- `adapter/ibkr/` and `adapter/marketdata/` are the deliberately thin Python boundaries; the LEAN adapter that was `adapter/lean/` is kept at the `turtle-final` tag (ADR 0029).

## Adding a strategy

The engine runs only the strategies in one registry, `liveStrategies` in
`cmd/engine/compose.go` (ADR 0029, point 2). A configuration names its
strategy by `strategy_id`; the engine looks that id up and refuses to start
on any id the registry does not hold. There is no fallback strategy. Today
the registry holds `boost` and `momentum`. The retired Turtle reducer is
composed only under `-mode backtest`, until the backtest path leaves the
tree (ADR 0029, point 4).

A new strategy is three things:

1. **One package.** Its rules, behind the strategy interface: a
   `replay.Handler` that reads the engine's inputs and returns its
   decisions, sharing no rule and no state with another strategy
   (AGENTS.md rules 4 and 7). A target-weight strategy keeps its pure rule
   core in a subpackage of `internal/targetweight/`, as `boost/` and
   `momentum/` do, and decides through that package's handler, so the order
   planner, the risk gate and reconciliation apply to it unchanged
   (ADR 0026).
2. **One registry entry.** Its id and its three composition fields in
   `liveStrategies`: `compose`, which composes it from a configuration file
   with its load-time defaults applied; `configurationType`, the event type
   of the configuration input that opens its log; and `composeRecorded`,
   which composes it from the configuration payload a durable log recorded,
   with **no** load-time default, so the shadow replay re-decides exactly
   what was recorded (`docs/manual/shadow-replay.md`; ADR 0026, amendment of
   2026-10-31). The shadow replay looks a log's recorded `strategy_id` up in
   the same registry and refuses an id it does not hold. The registry test
   (`TestTheRegistryListsExactlyTheLiveStrategies`) lists the live ids, and
   `TestEveryRegistryStrategyCanBeShadowReplayed` needs a synthetic run of
   each id in `shadowRecorders` (`cmd/engine/shadow_test.go`), and
   `TestComposeRecordedAppliesNoLoadTimeDefault` a synthetic configuration
   of each id in `recordedConfigurations`, leaving out a field its load-time
   default fills, so all three change in the same pull request. Its first
   synthetic run is also committed as a log the release replays
   (`TestEveryLiveStrategyHasACommittedLogUnderItsCurrentRules`, recorded
   with `-add-shadow-logs`; `docs/manual/shadow-replay.md`, "In the release
   and nightly on main"). That last
   test checks target-weight configurations only (it decodes each with
   `decodeTargetWeight` and checks the cash buffer is absent); a strategy
   with another configuration type must extend its decode and its
   absent-field check.
3. **One configuration section.** Its parameters, under its own key in the
   configuration, validated for its id and refused for any other (as
   `TargetWeightConfigurationPayload.Validate` does for the `boost` and
   `momentum` sections). A new field is a new configuration schema version.

Before any of that, the rule needs its ADR and its chapter in `docs/manual/`
(ADR 0029, point 1; AGENTS.md rule 3), its golden scenarios transcribed from
its research (AGENTS.md rule 1), and an entry in the manual's "Built today
and not built yet" table. A configuration's hash and strategy version change
with the strategy that composes it, so a strategy's first run on the server
is a fresh run, approved by the owner (ADR 0027).

## Pull requests

Each change should reference its GitHub issue (`#N`) and state:

- the rule, risk, or operational outcome addressed;
- the evidence and tests added;
- replay or audit impact;
- any new schema or configuration version;
- the `README.md` and `docs/manual/` updates it makes, or that it needs none (AGENTS.md rule 8); and
- unresolved assumptions.

Never hide a failed research result by rewriting or removing its recorded configuration and evidence.

## Review cost

Bot reviews are metered, so:

- Push once per review round. Batch all fixes for a round into one push.
- While automatic review is active, do not request a bot review manually.
  Every review event, whether an automatic incremental review on a push or a
  manual request, uses one review from CodeRabbit's per-developer hourly
  allowance (usage charges apply only beyond the included limits, when
  enabled), and that allowance is what has throttled us. Some plans also lower
  the refill rate as a developer's review count over the last 7 days rises.
  `.coderabbit.yaml` sets `auto_pause_after_reviewed_commits: 2`: after two
  reviewed commits CodeRabbit pauses, and `@coderabbitai review` reviews the
  incremental changes when the branch is ready.
- Drafts are not reviewed (`.coderabbit.yaml` and `.greptile/config.json`), so
  stacked work stays draft until its base merges.
- Review scope: both bots review the capital-safety paths (`internal/risklimit`,
  `internal/reconcile`, `internal/orderplan`, `internal/targetweight`, `internal/journal`,
  `internal/event`, `internal/replay`, `cmd/engine`, `adapter/ibkr`,
  `adapter/marketdata/adjust.py`, `adapter/marketdata/history.py`, `transport/`,
  `deploy/`). `transport/` is the live adapter socket path. The review tooling's
  own configuration (`.greptile/`, `.coderabbit.yaml`) is reviewed too: it is
  safety-relevant, so a PR that loosens the Greptile scope must still get a
  Greptile review. Everywhere else CodeRabbit alone reviews. Greptile is scoped
  through `ignorePatterns` in `.greptile/config.json` (a deny list, so a new path
  outside the safety list must be added there); CodeRabbit is unscoped.
- Greptile bills per completed review (1, 3 or 10 credits by review tier; 50
  credits per active developer per billing period, then $1 per credit).
  Skipped reviews are free. Scoping by path therefore saves money only on PRs
  that touch no safety path; a mixed PR still costs a full review. Listed in
  `ignorePatterns` ahead of need: `cmd/reporter/`, `cmd/dashboard/`,
  `cmd/triage/`, `internal/report/`, `internal/procgroup/`, `/tools/` (not
  all exist yet). The Turtle-only packages
  `internal/strategy`, `internal/sizing`, `internal/indicator` and
  `internal/universe` are ignored because they are off the live path (owner
  approved their retirement in principle, 2026-10-17); `/transport/` is the live
  adapter socket path and stays reviewed.
- On non-safety PRs the orchestrator may run a Claude review agent as a second
  reader when warranted.
- Option 3 (owner decision, 2026-10-17): while CodeRabbit is rate-limited, a
  Claude review agent stands in for CodeRabbit on docs-only and config-only PRs.
- The merge rule: every finding from whichever reviewer ran is addressed. The
  merge gate (`tools/gate.py`) currently requires `Greptile Review` to report
  success.
- Open owner decision: Greptile may post no check on a PR whose changed files
  are all ignored, which would leave the required `Greptile Review` check
  missing (the gate would end in `TIMEOUT`, or `REVIEW_STOP` if the check
  description says the review was skipped). Proposed: remove the bot checks from
  the required status checks and let the merge gate enforce review. The ruleset
  is unchanged until decided. Until then a docs-only PR may need a manual
  `@greptileai review` to obtain the check (a single, deliberate exception to
  the no-manual-request rule above).
- The orchestrator's watcher nudges once if no review appears.
