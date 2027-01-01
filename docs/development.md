# Development guide

## Principles

1. Keep strategy and risk calculations deterministic and side-effect free.
2. Treat source methodology rules separately from experimental variants.
3. Record enough immutable evidence to explain every accepted and rejected decision.
4. Fail closed on unknown schemas, missing sequences, stale data, or uncertain brokerage state.
5. Prefer table-driven tests and replay fixtures over behavior hidden inside LEAN callbacks.

## Floating-point determinism: never leave a multiply-add fusible

Go permits an implementation to fuse `a + b*c` into a single fused multiply-add, "possibly across statements", and arm64 does while amd64 does not. The fused form keeps the full-precision product, so the two architectures produce results that differ in the last bits — and a platform whose journal must be byte-identical for replay equivalence (ADR 0017) cannot afford that. This is the determinism rule in `.greptile/rules.md` applied to the arithmetic itself: same inputs, same configuration, same code version, same decisions — on any machine.

An explicit conversion is the only barrier the language guarantees, so every product that feeds an addition or subtraction is rounded before it. `internal/sizing.Product` performs that conversion and names the intent; a package that does not import it states the same barrier inline:

```go
total += sizing.Product(risk, dollarsPerPoint)      // an accumulator
level := entryPrice - float64(stopMultiple*campaignN) // inline, same barrier
```

Three things to know:

- **`x += a*b` is the same shape** as `x = x + a*b`, and it is the worst case: the divergence compounds with every term instead of appearing once. The weighted entry and exit prices, and the aggregate open risk, are all accumulators.
- **Assigning the product to a variable first does not help.** The specification allows fusion across statements; only the conversion is a barrier.
- **`a*b*c` with no addition is not fusible** and needs nothing. Do not "fix" it.

Round in the producer *and* in any `event` payload validator that re-derives the same value, or the two will disagree.

It cost a real defect to learn, twice over. The retired Turtle reducer's whole-life exit price fused on arm64, and the committed golden journal — the first artifact in this repository that has to be byte-identical across machines — failed in CI on amd64 while passing locally. The first sweep then missed every `+=` site, because the walk that found the others only looked at expressions and not at assignments; the golden passed anyway, because that fixture's numbers happened not to differ at those sites. That fixture's bars, given enough opening cash, bought four Units whose products need more than 53 bits. The fusion tests that ran that Campaign, and the goldens that held it, left with the backtest command and are kept at the `turtle-final` tag (ADR 0029).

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
Ordinary transport code frames and validates envelopes
without computing prices or risk. The wider guard enforces rounding wherever
future arithmetic is added. See [the scope audit](audits/floating-point-scope.md)
for the exposed sites and regression evidence.

The guard does not trace products across statements or function calls, including
inlined callees. CI runs the Go suite on amd64 and arm64 against the same committed
goldens; sensitive fixtures remain necessary to expose semantic divergence.
The required check `go` succeeds only when every job that gates a merge succeeds
("What CI runs", below), including both architectures on full runs.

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

**Good**, from the retired `internal/indicator/channel.go` (kept at the `turtle-final` tag) — states the rule with its source, then a named invariant that exists because the opposite was a real, shipped bug:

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

`make adapter-test`, `make check` and CI run ruff over `adapter/` with `adapter/ruff.toml` (`scripts/ruff/ruff.sh`). The rule set is deliberately small: Pyflakes (`F`: unused imports and variables, undefined names) and pycodestyle's error classes `E4`, `E7` and `E9`. It ignores `E402` (every test module puts its package on `sys.path` before importing it), `E731` and `E741` (style). Style rules such as `UP032` (f-strings) and pytest rules such as `PT027` are not selected: the suites are `unittest`, and style stays with review. `scripts/ruff/test-ruff.sh` checks that an unused import fails the lint.

Ruff is pinned by version and SHA-256 in `scripts/ruff/requirements.txt` (`docs/dependency-policy.md`, "Ruff") and installed on first use into `~/.cache/trendinvesting/ruff-<version>-<key>/` (`TI_TOOLS_CACHE` moves it), outside the repository, so worktrees share one copy. `scripts/ruff/ruff.sh path/to/file.py` lints one file. With `TI_WHEEL_DIR` (an absolute path) set, the installers of ruff and ruamel.yaml take their wheel from that folder only (`pip --no-index --find-links`), with the same hash check, and fail naming the wheel if it is not there; the triage job's gate, which has no network, sets it (`docs/manual/alerts-and-dashboard.md`, "What the session and the gate can and cannot do").

## Shell lint

`make lint` (and so `make check`) runs shellcheck over every tracked `*.sh` file, the way CI's `workflow-and-shell-lint` job does: the same files, no extra options (`scripts/shellcheck/shellcheck.sh`). The version is pinned in one place, `SHELLCHECK_VERSION` in the workflow-level `env` of `.github/workflows/ci.yml`, and the script reads it from there. CI installs the checksum-verified release in both the `workflow-and-shell-lint` job and the `go-amd64` job (which runs `make check-main-ci`, whose lint this is). The local script checks only the version, not a checksum (CI verifies the release checksum). It fails, with a link to the pinned release, when shellcheck is missing or is any other version, and when `git ls-files` fails; it never skips. An empty file list passes, as in CI. `scripts/shellcheck/test-shellcheck.sh` checks that an unquoted variable (SC2086) fails, that a clean file passes, that a missing or different version fails naming the pin, that a missing pin, a failing git and the no-argument path behave as stated, that the pin is set once and installed in the job that runs `make check-main-ci`, and that the same workflow cancels only the jobs of a pull request's replaced head or of the draft run that marking it ready replaces, and on `main` only a waiting run that a newer one replaces.

## Local checks

Before pushing, run the tests for what you changed and `make lint`. CI gates
the merge (`AGENTS.md`, rule 2). Drafts run the light set. Ready docs-only
pull requests add all deploy jobs. Other ready pull requests run the full
suite ("What CI runs").

Cancellation applies only to unfinished jobs that both runs start in the
same concurrency group. A new push (`synchronize`) can cancel those jobs
on the replaced head. For example, when a code change becomes docs-only,
the new run repeats the light checks and deploy jobs. The old engine,
coverage, arm64 and market-data jobs can finish. The merge reads only the
current head's result. Marking a draft ready (`ready_for_review`) repeats
the light checks on the same head and can cancel the draft's copies.
The final `go` or `go (draft)` job always runs and fails if a required job
was cancelled. A reopened run has its own groups. Opening or reopening a
pull request, editing it or pushing to `main` cancels no running job.

A re-run keeps its original event. Re-running an older `synchronize` or
`ready_for_review` run can therefore cancel jobs the newer run also started.
This can also happen when a push and an immediate mark-ready reach CI in
the opposite order. A failed `go` blocks the merge. Re-run all jobs of the
latest run or push again.

On `main`, one CI run goes at a time and one waits. A run that has started is
never cancelled; a waiting one is dropped when a newer merge's run arrives. So
a merge followed closely by another may have no CI result of its own: the
newest run tests its changes together with the later ones. A dropped run shows
as cancelled, starts no job and never reports `go` as passed. If a run on
`main` fails, the cause may be any merge since the last commit whose run
passed. GitHub does not promise the order of runs that start at nearly the same
moment, so check that the newest commit on `main` has a run; if it was dropped,
re-run it. Don't re-run an older commit's run while a newer one waits: it would
take the newer one's place.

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

`journal-query` checks a journal's hash chain (ADR 0017) before it answers
anything (`docs/manual/journal-query.md`), and the shadow replay feeds a
recorded log through this build and compares the decisions
(`docs/manual/shadow-replay.md`). The Turtle backtest command, with its
`-verify`, `-replay` and `-rerun` checks and its run registry, is retired and
kept at the `turtle-final` tag (ADR 0029; `docs/running-a-backtest.md`).

Go code must be formatted with `gofmt`. New behavior should include focused tests, including failure cases and invariant checks.

### What CI runs

CI splits `make check` across parallel amd64 runners.

A draft starts four jobs. A ready docs-only pull request starts 14 jobs,
including all nine deploy shards and their summary. Other ready pull
requests run 28 jobs. A push to `main` runs the full suite (27 jobs).
CodeQL's `CodeQL` and `Analyze (go)` checks run separately under GitHub's
default setup.

| Set | Jobs | Runs on |
|---|---|---|
| Light | `go-amd64` (including `manualaudit`, `coverageaudit` and the other race-enabled tests outside `cmd/engine`), `workflow-and-shell-lint`, `rule-surface-append-only` and `go` | Every run. The rule-surface job skips pushes to `main`. |
| Deploy | Nine `deploy-amd64-shard` jobs and `deploy-amd64` | Every ready pull request and push to `main`. Deploy tests check runbook instructions in the README and manuals. |
| Full suite additions | Five `go-amd64-engine-shard` jobs, `go-amd64-coverage`, `go-arm64`, five `go-arm64-engine-shard` jobs, `go-arm64-engine` and `marketdata-amd64` | Pushes to `main` and ready pull requests unless confirmed docs-only. |

On docs-only pull requests, CI skips `go-arm64` even when its tests read
the changed documents. Documentation audits run in `go-amd64`
through `make check-main-ci` and `rest-test`. They include the manual and
reconciliation runbook (`internal/manualaudit`), `CONTEXT.md`
(`internal/glossaryaudit`), this guide (`internal/procgroup`), the Lightsail
deployment runbook (`cmd/dashboard`) and the server chapter (`cmd/gateway-start`).
The CI tests scan string literals in tracked Go files, including helpers,
for README names, Markdown suffixes and `docs` path components. They also
look for `ReadDir`, `Readdir`, `Readdirnames`, `Walk`, `WalkDir` and `Glob`.
In `cmd/engine` the separate inventory below checks documentation paths.
For engine files the reader check refuses new uses of these operations and of
`listing`, `listFolder`, `inboxFiles`, `listShadowFolder` and
`committedLogsMatchSums`. It compares lines by file and function, including
selected directory assignments such as `dir := filepath.Dir(opts.logPath)`
in `refusedResume`. It also rejects string literals ending in a path
component that is a nonempty proper prefix of `README`.

Like `rest-test`, the check lists packages without `-race`, removes the
sharded package, then enables `-race` for the remaining packages. Each
candidate reader file and every tracked `_test.go` file in its directory
must appear in that Linux amd64 build. This catches an arm64-only test
file even if it calls a shared helper in the same package. The check also requires the
`TestMarginAlarmSilence` test declaration and its `fs.WalkDir` call in
`internal/manualaudit/margin_alarm_test.go`. It checks that a ready
docs-only run reaches `rest-test` through `go-amd64`, rejects additional
`GO_TEST_SHARDS` assignments (including target-specific overrides) and
restricts test selection flags.

These checks use source patterns and Go's file lists. Review changes to
computed names, directory arguments and callers, especially across
packages. The patterns cannot trace arbitrary values or establish which
code a test executes at run time.

The changed-paths step in `rule-surface-append-only` uses that job's full
checkout. It checks that both event SHAs are 40 lowercase hexadecimal
characters before reading `scripts/ci-jobs/changed_paths.py` from the base
commit. This keeps a change to that script from granting itself a skip.
A change under `.github/workflows/` runs the pull request's own workflow,
so its CI result is only as good as the reviewed diff. Review the job
conditions, classifier step and `go` check in that diff.

The script verifies that the checked-out `HEAD` matches the runner's
`GITHUB_SHA` and has exactly two parents, the event base and PR head in
that order. It checks two diffs, from the merge base to the PR head and
from the event base to the checked-out merge commit. The second catches
changes in how the edit lands after a rename or mode change on the base
branch. Git reports modes and paths in NUL-delimited raw records with
rename detection off so both names count. The script returns `docs_only=true`
only when both diffs are nonempty and every path in both qualifies.

- Markdown (`.md`) qualifies, as do images (`.png`, `.jpg`, `.svg`) under
  `docs/`. A basename starting with `README` must be exactly `README.md`
  or, outside `docs/`, exactly `README`.
- On each side where it exists, a file must be regular and non-executable
  (mode `100644`). Every Markdown or extensionless `README` blob on those
  sides must be readable, valid UTF-8 and free of NUL bytes.
- The classifier excludes `cmd/`, `internal/`, `adapter/`, `.github/workflows/`,
  and any `testdata/` component. A test checks that every `go:embed`
  directive stays in an excluded program tree, covering
  new files matched by existing directory and wildcard patterns.
- It excludes everything under `deploy/etc/engines/`, because an engine test
  reads every file that matches `*.config*` there as a configuration template.
  It excludes `docs/manual/ibkr-adapter.md`, because adapter tests run shell
  commands printed in that chapter.
- The first path component cannot be `arm64-manifests`, `engine-*.json`,
  `engine-*.out`, `coverage.out` or `coverage.txt`. The skipped jobs need
  those names for their outputs at the root of the checkout.
- Recorded and inline shadow-replay declarations name headings in
  `docs/manual/engine.md`, `docs/manual/momentum.md` and `docs/manual/shadow-replay.md`.
  Engine tests also check messages for the paths of `durable-log.md`,
  `first-dry-run-day.md` and `first-paper-order.md` under `docs/runbooks/`.
  Changing any of these six files requires the full suite on a ready pull
  request. A test checks the exclusion list against declarations in
  `cmd/engine/testdata/shadow-replay-declared/*.json` and
  `cmd/engine/testdata/shadow-replay/expected.json` when present. In
  `cmd/engine/*.go` it checks inline declarations, standalone quoted
  docs paths (including relative paths) and simple `filepath.Join` calls
  with a `"docs"` component after `"..", ".."`. It refuses standalone
  Markdown paths outside `docs/` such as `../../CONTEXT.md`, variable
  join roots, `#` in recognized filesystem paths, ambiguous byte escapes
  and escaped join components. It treats prose mentioning a docs path
  separately from a standalone path. Inline references may name a heading.
  The scanner rejects JSON escapes and unfinished quoted `docs` references,
  even in a bound prefix. It pins the existing declaration assembly,
  including the `bound` helper and its uses, and temporary ADR fixtures
  to their specific call sites.

  The scanner accepts direct `os.ReadFile` and `os.Open` arguments. For a
  simple assignment it refuses earlier occurrences of the name in code,
  requires at least one later use and checks that every use is such an
  argument. For bindings that could be package variables or constants,
  the name must also be absent from code in other engine files. The
  scanner does not distinguish Go scopes.
  A string slice or array must be ranged over directly with a single
  direct read in the loop. Message checks may use the second argument of
  `strings.Contains` (including two basename comparisons in
  `processing_failed_test.go`), the refusal loops in `cli_help_approval_test.go` and
  `durable_test.go`, or the runbook returned by `firstRunRunbook` for the
  approval refusal. For `os`, `filepath` and `strings` receivers the scanner
  checks the usual import spelling and rejects signs of shadowing or a
  qualified receiver. Other returns and calls such as `filepath.Dir(path)`
  after a recognized binding fail the inventory test.

On a ready pull request, missing or invalid SHAs, an unverified merge or
parent list, an unavailable base script, a blob read error, an ambiguous
or incomplete diff or a missing output select the full suite.
Job conditions use a status function so the skipped rule-surface check on
`main` never skips its dependents.

The workflow listens to `opened`, `synchronize`, `reopened` and
`ready_for_review`. Marking a draft ready starts a fresh run on the same
head. Editing the title or body or converting back to draft starts no run
and cancels none. The next push uses the new draft status.

A draft's summary is named `go (draft)`. Even a re-run retains its event
and cannot supply the required `go`. Both draft and ready pull requests
must pass the light checks. A draft must skip deploy. Every ready pull
request must pass `deploy-amd64`. For drafts and confirmed docs-only runs,
the remaining full-suite dependencies must report `skipped`. For every
other run they must succeed. A skipped job never serves as evidence of a
draft or a docs-only change.

| Job | Runs |
|---|---|
| `go-amd64` | `make check-main-ci` runs the same checks as local `check-main` with `rest-test` in place of `coverage`. It uploads `rest.out` on ready pull requests and pushes to `main`. |
| `go-amd64-engine-shard` | Five runners each execute `make engine-shard-test SHARD=K` and upload `engine-K.out` and `engine-K.json` together. |
| `go-amd64-coverage` | Requires `go-amd64` and all five engine shards to succeed. Downloads their profiles and runs `make coverage-merge` to sum counters, report coverage and enforce the same floor as `make coverage`. |
| `marketdata-amd64` | `make marketdata-full-test`: the market-data suite, its momentum memory-budget tests on their two-year fixture |
| `deploy-amd64` | Requires all nine `deploy-amd64-shard` jobs (`make deploy-test-1` through `make deploy-test-9`) to pass. `make deploy-shards-check` checks that each shell test, Python module and release section in the suite appears once. Each shard has a 25-minute timeout, and the summary warns about a shard over its 12-minute budget ("Deploy shards"). |
| `go-arm64` | Runs the race-enabled Go tests outside `cmd/engine` with `--select rest`, then `make adapter-test`. |
| `go-arm64-engine-shard` | Five arm64 runners each run one race-enabled `cmd/engine` shard with `--select K` and upload `engine-K.json`. |
| `go-arm64-engine` | Requires all five arm64 engine shards to succeed and their manifests to agree on the partition and select each shard once. |
| `workflow-and-shell-lint` | actionlint and shellcheck |
| `rule-surface-append-only` | on a pull request, the released rule surfaces against the base branch |

The deploy, amd64 coverage and arm64 engine summaries check the matrix
result and the jobs GitHub lists for this run attempt. Each expected shard must appear exactly
once with a completed success. This catches a cancelled shard even if the
matrix reports success. Re-run all jobs after a failure. A partial rerun
that omits a shard cannot pass the summary.

For attempt A, the arm64 engine summary downloads the manifests into a
new `arm64-manifests` directory. It runs `--check-manifests` with
`--attempt "$GITHUB_RUN_ATTEMPT"` and requires exactly five artifact folders
named `go-arm64-manifest-A-engine-K`, each holding only its `engine-K.json`.

The coverage job downloads each artifact into its own folder under
`$RUNNER_TEMP/profiles`, outside the checkout. For attempt A, `make coverage-merge`
passes `--attempt "$GITHUB_RUN_ATTEMPT"` to the runner. It requires exactly
`go-profile-A-rest` with only `rest.out` and `go-profile-A-engine-K` for K
from 1 through 5, each with only `engine-K.out` and its `engine-K.json`
manifest. A missing, extra or misplaced file or folder fails the merge.
Each profile must have an atomic header and counters. The manifests must
agree on the full partition and select each shard once ("Sharded Go tests").
The job adds `coverage.txt` to its summary and keeps it and `coverage.out`
in `go-coverage` for 14 days, including when the floor fails.

The inventory reads the Makefile without running Make. It rejects a root
`GNUmakefile` or `makefile` that would take precedence. Keep the deploy targets
phony, with literal names on `.PHONY` lines, one rule per target and each
test command on its own recipe line. `deploy-shards-check` must run only the
inventory suite. The check rejects conditional directives, includes, definitions
that could hide recipes, and rules with multiple targets. It also rejects
`.IGNORE` and a leading `-` on a shard command, either of which can hide a failure.

The amd64 test jobs use the same wrapper and `TMPDIR` rule as a local
`make check`, whose `check-run` is `check-main`, `marketdata-full-test` and
then `deploy-test`. The main-branch ruleset requires only the job `go`, which
needs nine jobs directly and checks their results against the event and
changed-paths output. Only the full-set conditions above allow a conditional
job's checks to count toward the full suite. `make ci-jobs-test` (part of `make check`) reads
the `Makefile` and `ci.yml` and fails when a check of `check-run` is run by no
job that `go` needs directly or through the deploy summary, when a check in
the test's own list is gone from `check-run`, when a step that runs one has
a condition or may fail unnoticed, when a full-set job's condition is not the
full set's, when either engine matrix or its attempt check is missing, when
the amd64 artifact uploads, download, module prefetch or merge is missing,
when a deploy shard's job has any key or its
test step any line the test does not expect, when `adapter-test` no longer runs both
adapter suites, when `go` differs in any line but a comment from the job the
test expects, or when a job is missing from its `needs`. So a new shared check is added to `check-common` and to
that list, and a new job to `needs`, to `go`'s test and to the test's `RESULTS`,
and to its light, deploy or full set there. The same test evaluates each job's
condition, the summary's name and every concurrency setting for each event.
It checks the four draft jobs, all 14 jobs on ready docs-only runs and the
full suite on other ready runs. It checks that `go` has the required name
only where it can merge and runs the summary script with every result for
each dependency. A push or marking the draft ready cancels only unfinished
jobs both runs start in the same group, and nothing cancels a job on
`main`. It also checks that every action is pinned to a 40-character
commit SHA.

The gating check compares the parsed job IDs with `go.needs`. The only
exceptions are `go` itself and two matrices that feed required summaries.
`deploy-amd64-shard` feeds `deploy-amd64` and `go-arm64-engine-shard` feeds
`go-arm64-engine`. An underscore in an ID or a comment after its colon makes no
difference. The check reads conditions, settings and commands from each
job and its own `steps` sequence. A multiline name cannot supply a job,
and a dash inside an environment value cannot separate a command from
its `if`. Use lowercase letters and hyphens for workflow, job and step
keys, starting with a letter. This spelling rule does not apply to job IDs.
The entire parsed `go` job, deploy summary and arm64 engine summary must match their
expected definitions, including the shell commands. Make reads its flags
and extra makefiles from environment variables (`MAKEFLAGS`,
`GNUMAKEFLAGS`, `MFLAGS`, `MAKEFILES` and others), so any name starting
`MAKE` followed by a capital or underscore, `MFLAGS`, or `GITHUB_ENV`
(through which a step sets variables for later steps; also spelled as the
expression `github.env` or `github['env']`, in any case), anywhere in
`ci.yml`, in the raw text or in a value as decoded, an action input or a
comment, counts as no check run. So do the ways a step can build that
name at run time: bash's `${!name}` indirect expansion; the runner's
file-command folder and file names (`_runner_file_commands`, `set_env_`);
`RUNNER_TEMP`, which holds them, except as the exact quoted words
`"$RUNNER_TEMP"`, `"$RUNNER_TEMP/bin"`, `"$RUNNER_TEMP/deploy-jobs.json"`
and `"$RUNNER_TEMP/engine-jobs.json"`
that `ci.yml` uses, followed by a space or the line end and not straight
after `=` (so `"$RUNNER_TEMP";`, `"$RUNNER_TEMP/bin"/..` and
`t="$RUNNER_TEMP"` all count); `_temp` and `RUNNER_WORKSPACE`; the
`runner` context as `runner.temp`, `runner.*` or any `runner[...]` index
except the coverage download's exact `path: ${{ runner.temp }}/profiles` input;
a `github` index that is not one quoted literal, or `github.*`; the words
`printenv` and `eval`; any `fromJSON`, `toJSON` or `format` call (`join(runner.*, ' ')`
fails as `runner.*`); the `github` context used whole, before `)`, `]`, a comma, `||` or
`&&` (`(github).env`); the runner's other file commands beside the environment file,
`GITHUB_OUTPUT`, `GITHUB_PATH`, `GITHUB_STATE` and `GITHUB_STEP_SUMMARY`, except as the
exact quoted word (`"$GITHUB_PATH"`) followed by a space or the line end and not straight
after `=` (so `"$(dirname "$GITHUB_OUTPUT")"` and `"${GITHUB_OUTPUT%/*}"` count); and a
glob path part holding anything besides `*`, `?`, `[`, `]` and `!` that could match
`_temp`, `_runner_file_commands` or a file in it (`set_env_`, `set_output_`,
`add_path_`, `save_state_` or `step_summary_` and a UUID)
(`/home/runner/work/_te*/_r*/set_e*`, `~/work/*/*/se?_env_?[!1]*`; a part of only `*` is
not counted, since it names any file). The check over-approximates and fails closed:
every bracket class is read as `?`, a folder name must match the whole part, and a
file counts when a leading piece of the part matches its prefix and the rest holds
only `?`, `*`, hex digits and hyphens, so any UUID could follow (`*.sh` is not counted,
since no UUID holds `.`, `s` or `h`). Before the parts are read, quotes and
backslashes are removed and every expansion, command substitution or `$` reads as `*`
(`${...}`, `$(...)`, `$NAME`, a backquoted span, `$1`, `$@`); braces and ANSI-C quotes
also read as `*` (a whole `$'...'` span, every `{...}` span, nested ones included, and
any `{`, `}` or `,` left over: `se{t,}_env_*`, `se$'\x74'_env_*`), since
the shell joins quoted pieces and an expansion can hold anything (`se"t"_env_*`,
`se\t_env_*`, `se${Z}t_env_*` and ``se`true`t_env_*`` all count). These are examples, not every way to build the
name. The check still reads only text: a step that reaches the environment file some
other way (a relative glob after `cd "$RUNNER_TEMP"`, a walk up from another folder, a
sibling path kept in a quoted variable and then cut with `${d%/*}`, or a file name
computed rather than globbed) is not seen by it, and is for review to refuse; a robust
text refusal of these would refuse ordinary path handling too. These words are matched in prose and comments too:
a sentence such as "GitHub. Environment" or "on GitHub, a job", or a comment naming `eval`,
`printenv` or a `format(` call, fails the check; reword it.

Separate layout checks use the parser's boundaries to compare the required
job, the deploy and arm64 engine summaries and the deploy test step line by
line, ignoring blank lines and whole-line comments. Keep six spaces before each step dash in
`go-amd64`. Write `if:` with no whitespace before the colon. The download
checks below also refuse whitespace before a key's colon.

The coverage floor is set in one place, `COVERAGE_MIN` in the `Makefile`; a
`COVERAGE_MIN` variable in the environment, the one in `ci.yml` included, does
not change it. Make's own overrides do, up or down, for that run only:
`make check COVERAGE_MIN=95`, `make -e` and `MAKEFLAGS`; CI uses none of them.
`scripts/check-coverage.sh` has no default of its own and refuses a floor that
is not a plain number. The same test checks this, and that a run below the
floor fails.

### Deploy shards

Each of the nine targets in `make deploy-test` runs in its own
`deploy-amd64-shard` job. A section of `deploy/rehearsal/test-release.sh`
is the smallest unit a shard can take. Each section sets up its own server.
The two engine sections share `engine_setup` and the snapshot helpers. Both
durability sections start their own count of parked originals.

| Target | Runs | Step time | Expected job time |
|---|---|---|---|
| `deploy-test-1` | release section `engine-snapshots` | about 7 min | about 8 min |
| `deploy-test-2` | release section `maintenance` | 9.0 min | about 10 min |
| `deploy-test-3` | the other shell tests and Python modules (3.5 min), including `test-build.sh`, the only deploy test that builds Go, then release section `verification` | about 6 min | about 7.5 min, an estimate that includes `test-build.sh`'s Go build, not yet measured in this shard |
| `deploy-test-4` | release sections `rollback` and `confirm` (1.6 min) | about 7.5 min | about 8.5 min |
| `deploy-test-5` | release section `classes` | about 4.5 min | about 6 min |
| `deploy-test-6` | release section `state` | about 6.5 min | about 8 min |
| `deploy-test-7` | release section `durability-records` | about 8 min | about 9 min |
| `deploy-test-8` | release section `engine-recovery` | about 7 min | about 8 min |
| `deploy-test-9` | release section `durability-copies` | about 8 min | about 9 min |

Step times come from the `make` log of main CI run 52979975170
(2026-12-31) where available. Other step times use job medians from the six
main runs 52961844652 to 52986717777 that day, less about 1.3 minutes of
setup. Shards 1, 7, 8 and 9 have only rough estimates. Each uses the average
per section from the former `engine` (14.2 minutes total) or `durability`
(15.7 minutes total) step, plus setup for the job. The two sections in each
pair may take different amounts of time. Once CI has timed them, replace
the estimates with measured medians and check each job against the budget.

The budget for one deploy shard's job is 12 minutes of wall time, as the jobs
API reports it. After all nine shards pass, the `deploy-amd64` summary
(`scripts/ci-jobs/check_shards.py`) prints a warning annotation for each
shard over it, `deploy shard N took Xm (budget 12m): rebalance the deploy-test
targets in the Makefile or split the slow release section`, with the time in
tenths of a minute rounded up. A shard whose job has no usable start or end
time gets a warning that its budget was not checked. Neither warning fails
the check. Each `deploy-amd64-shard` job has `timeout-minutes: 25`, about
twice the budget, so a hung shard fails in 25 minutes; `make ci-jobs-test`
fails if that line is missing.

To rebalance, read the `make` step's log of each shard on a recent `main`
run: each test command is echoed with its timestamp, so the gap to the next
command is its time. Move whole commands or release sections between the
targets; `make deploy-shards-check` fails unless each shell test, Python
module and release section appears exactly once.

### Retried downloads

A failed fetch of a pinned linter or tool is tried again, so one network fault
does not fail a run. The versions and checksums are unchanged by this.

- The shellcheck and actionlint releases: `curl --retry 3 --retry-delay 5
  --retry-all-errors --connect-timeout 30 --max-time 300`. Use the default
  shell and start each download block with `set -euo pipefail`; a `shell:`
  key anywhere in a workflow is refused. The guard scans the full text of
  every `.yml` and `.yaml` file in `.github/workflows/` for shell overrides,
  regardless of layout, indentation or comment position. It refuses
  YAML directives (including a switch to YAML 1.1), `defaults`, a `\u`,
  `\x` or `\U` escape, an anchor, alias or tag at the start
  of a token (`&name`, `*name`, `!tag` or bare `!`), an explicit key (`? `),
  certain quoted keys, a carriage return or Unicode line break
  (U+0085, U+2028, U+2029), or any whitespace other than space, tab and
  newline (such as a no-break space, U+00A0). The guard reads workflow files with line endings
  untranslated and scans comments and quoted values too.

  The quoted-key pattern looks for `'key':` or `"key":` at the start of a
  line (after indentation and an optional list dash followed by whitespace)
  or after `{` or `,`. Spaces and tabs may precede the quote and the colon.
  Only double quotes allow a backslash followed by a newline. The pattern
  stops at the next matching quote, even if doubled or escaped. It misses
  `'it''s': ready` and `# "BASH_ENV": example` (the quote follows `#`).

  After these text checks, the guard loads one YAML 1.2 document with
  [ruamel.yaml](dependency-policy.md#ruamelyaml) in pure Python safe mode.
  Invalid YAML, duplicate mapping keys and a second document fail the check.
  The parser also catches quoted keys missed by the text check. Use plain
  keys without `#`, merge keys (`<<`) or whitespace before the colon.

  The guard reads each step's parsed `run` value and compares the download
  count with the raw text. It checks for both spaces and tabs after
  `curl` or `wget`, including a tab decoded from `\t` in a quoted value.
  Either word anywhere in a command outside the recognised download form
  fails the check, even a quoted executable or a second command following
  a valid fetch. A multiline step name cannot supply a download.
  The guard also splits every line of every `run` value into shell words
  with Python's `shlex`, which removes one layer of quotes and backslashes.
  Comment lines are dropped first, since the shell never continues a
  comment onto the next line. A line whose words name `curl` or `wget`
  (alone, at the end of a path, with `${...}` or `$(...)` dropped from the
  word, or as a glob whose last part holds a letter, `?` or `[` and matches the name)
  and is not a recognised download line fails the check, so `c''url`,
  `cu\rl`, `"cu"rl`, `command curl`, `env curl`, `cu${Z}rl` and
  `/usr/bin/cur?` are all refused. A glob of four `?` matches both names,
  so even `echo ????` is refused. Each word is also read as bash's brace
  expansion would make it (`{a,b}` and a one-character `{x..y}`, nested
  braces innermost first; past 64 alternatives, or for a stepped range
  `{x..y..n}`, the word is refused), so
  `{c''url,URL}` and `{cu,}rl` are refused, read whole with a leading `$`
  or the braces of `${NAME}` dropped (`timeout 10 $curl`), and cut at each `${...}`,
  `$(...)` or `$NAME`, since IFS splitting can make a command of the text
  before one (`c''url${IFS}URL`). A brace is read as expanding even when
  quoted, which fails closed. A command named by an expansion is refused
  too: a word holding `$` where the shell looks for a command, at the line
  start or after `;`, `|`, `&`, `(` or `)`, after any `NAME=value` prefixes,
  reserved words (`if`, `then`, `do`, `!` and the like) and the wrappers
  `command`, `builtin`, `exec`, `env`, `nohup` and `nice` with their
  options (`c=cu; ${c}rl URL`, `X=1 $c URL`, `env X=1 $c URL`). A wrapper's
  option argument ends the scan (`nice -n 5 $c`, `timeout 10 $c`); that is
  left to review, since telling option arguments apart needs each tool's
  syntax. A line holding `eval`, `sh -c` or
  `bash -c` (a `c` in any later short-flag word on the line, so `bash -o pipefail -c` too), a backquote outside single quotes, or `$'...'` quoting (a
  `$'` anywhere, even inside single quotes) fails
  it whatever it runs, and so does a line `shlex` cannot split (an unclosed
  quote). The `-c` scan reads every later word on the line, past any
  operator, so `bash a.sh && tar -czf a.tgz d` fails too; split such a line
  in two. It is not limited to the shell's own words because an operator
  inside `$(...)` (`bash $(echo x; echo -c) ...`) would end that scan early.
  These spellings are examples: the guard reads text and is not
  exhaustive, and any other built-up spelling of a command name is for
  review to refuse. The checks fail closed, so an apostrophe in a comment
  after a command (`make lint # don't`) or in a heredoc line leaves an
  unclosed quote and fails them too; reword it. This stays as it is: telling
  a comment or a heredoc body apart from shell text needs a shell parser,
  and a text rule that guessed wrong would let a command through.
  Keep the literal block layout
  used in `ci.yml`. Write exactly `run: |` at eight spaces or `- run: |` at
  six spaces, with no trailing comment. Indent the commands beneath it.
  The checksum check must immediately follow the fetch.
  The URL ends the curl command so the shell cannot exit successfully between
  the fetch and the check.
- The Go tools (golangci-lint, staticcheck, govulncheck, gremlins): the
  `go-amd64` job, each engine shard, `go-amd64-coverage` and the weekly mutation workflow first run
  `./scripts/go-mod-download.sh` in an unconditional step with only `run`
  and an optional `name`. Run all Go commands, make targets (including
  `deps`) and other repository scripts after the fetch.

  The Go prefetch check applies the whole-file refusals above. It also
  refuses the word `BASH_ENV` or `ENV` followed by optional whitespace and a colon
  anywhere in either workflow, even in comments or values. This covers
  block and inline `env` mappings at workflow, job and step level.

  The guard selects `jobs.go-amd64` in `ci.yml` and `jobs.mutation` in
  `mutation.yml` from the parsed document. Only the selected job's own
  `steps` sequence supplies commands. The parser determines where a job,
  step or scalar ends. The prefetch check therefore accepts `jobs:` in
  any position, with a trailing comment or different indentation.
  A single document may have start and end markers. A
  `needs: [build, lint]` list, a quoted name, a multiline plain name
  containing quotes and a `>-` header on the line after `- name:` all work.
  A block scalar can also be a list item. Expressions are scalar text,
  so the guard needs no special rules for braces or quotes inside them.
  The separate gating check still requires its layout above.

  Use lowercase letters and hyphens for workflow and checked job keys,
  starting with a letter. The guard refuses `container` on the checked job
  because a container can change `PATH` before the fetch. At workflow level
  and on the checked job, `env` allows only `COVERAGE_MIN`, `GOTOOLCHAIN`,
  `SHELLCHECK_VERSION` and `SHELLCHECK_SHA256`. For these settings and
  the action inputs below, use a nonempty block or flow mapping. Values
  must be one-line literals made of ASCII letters, digits, dots, underscores
  or hyphens. They may be quoted. The parser separates YAML comments,
  including trailing ones, from values. Expressions cannot supply a
  setting, action input or mapping.

  From the first step through the expected `make check-main-ci` or
  `make mutation` step **inclusive**, use block mappings with exactly
  one direct `run` or `uses` key. A flow-style step still fails, even
  between the fetch and that make step. The guard stops checking step
  layout once it finds that command. Job settings anywhere in the
  mapping, including after the steps, still apply.

  Before the fetch, the guard accepts only these steps.

  - A setup action with a literal `uses: owner/repo@<40 hex digits>`
    on one line, optionally followed by a comment. The only other step
    keys allowed are `name`, `id`, `if` and `with`. A step-level `env` fails.
    The only allowed actions and their optional `with` keys are
    `actions/checkout` (`persist-credentials`), `actions/setup-go`
    (`go-version-file`, `cache`) and `actions/setup-python` (`python-version`).
    `python-version` must be a one-line literal. A `>-` block or an
    expression fails. The guard preserves the spelling of scalars for
    these checks, including `true` as a shell command. GitHub can read
    an unquoted `3.10` as 3.1. Quote it or include the patch number,
    such as `3.10.16`.
  - A `run` step with optional `name`, `id` and `if` and no other keys.
    Use simple `true`, `echo` or `printf` commands. The guard refuses a first
    `printf` argument starting with `-v` after shell quote removal, a line
    that leaves a quote open or ends in an unescaped trailing backslash,
    and a comment inside the command block.
  - The pinned shellcheck install, with the same step keys and all eight
    commands in one `run: |` block in the order in `ci.yml`. Missing,
    reordered, extra or split commands fail. In particular, the line
    adding `$RUNNER_TEMP/bin` to `GITHUB_PATH` cannot run on its own.

  The script tries `go mod download` up to three times, waiting 5 s and then 10 s.
  It stops immediately on `checksum mismatch`, `checksum error`,
  `SECURITY ERROR`, `missing go.sum entry` or `malformed go.sum`. Go also says
  `verifying` when a checksum database lookup times out or returns a 502.
  Those failures get another try. For public modules Go checks `go.sum`
  first and consults the signed checksum database if the sum is missing.
- Ruff and mutmut use `pip install --retries 5` for failed connections.
  The workflow runner uses `pip download --retries 5` to cache the
  ruamel.yaml wheel. Every run checks the wheel's SHA-256 against
  `scripts/ci-jobs/requirements.txt` before installing a verified copy
  into a fresh private directory with `pip install --no-index`.
  A mismatched cache entry stops the run, and so does a cached file over
  1 MiB, refused before it is read (the pinned wheel is about 120 KB), or
  anything at that path but a regular file (a FIFO or a device), refused
  without waiting on it. All
  these pip commands use
  `--require-hashes`. With `TI_WHEEL_DIR` set, neither installer asks an
  index ("Python lint"). The triage job fills that folder with
  `pip download --retries 5 --require-hashes` in up to two attempts: first
  from the wheels already in the folder (`--no-index --find-links`), then,
  if that fails, from the index, each under its own five-minute limit.

Each Go try, Ruff install and ruamel.yaml download or install, including pip's retries, runs under
`timeout -k 10 300`. It sends TERM after 300 s and KILL 10 s later if needed.
The Go script reports which try timed out (124) or was killed (137) on stderr.
The mutmut install in `scripts/mutation/run.py` has the same 300 s deadline,
pip's retries included: past it, pip is killed and the run stops with a
message naming the deadline. The environment's stamp is written only after a
finished install, so the next run rebuilds it.

`make ci-jobs-test` checks the workflow steps, Go retries and pip flags.
`scripts/ruff/test-ruff.sh` checks the Ruff install deadline with a temporary
empty cache. It also checks that when pip or `timeout` fails, a failed cleanup of the
install's temporary directory keeps that nonzero status (124 in the test):
`ruff.sh` tries to report the cleanup failure on stderr, and exits with the
original status even if that message can't be written (a closed pipe).

### Parallel Python suites

`make adapter-test` runs each adapter suite through
`scripts/parallel-tests/run.py`: every `test_*.py` in a process of its own, at
most four at once (or one per processor, if fewer; `-j` sets it). Standard
library only. Each process discovers its module as `python3 -m unittest
discover` does, has its own temporary folder under `TMPDIR`, removed when it
ends. The run prints its name when it starts, so a log cut short still names a
hung one, and its time and test and skip counts when it ends; a failing one, or
one still running when the run is interrupted, prints its whole output. The
interrupt is checked after each finished process's output is read and before
its result is printed, so once it is recorded no further `ok` line is printed.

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
started ("Ending processes", below), even while it is blocked writing to a
full pipe: a child ignoring TERM is sent KILL by a one-shot timer `GRACE`
seconds (10) after the first interrupting signal. The runner itself stays
blocked until the reader drains or closes, and its temporary folders linger
until then. `make parallel-tests-test` runs its tests.

### Sharded Go tests

Local `make test` and both CI architectures use `scripts/go-test-shards/run.py`
with five `cmd/engine` shards, the race detector and a 20-minute timeout per
package. Override `ENGINE_TEST_SHARDS` on make's command line to change the
count locally. Local and amd64 tests pass `-covermode=atomic`.

Pass `go test` flags after the runner's `--` separator. Before starting
even `go list`, the runner checks both single- and double-dash spellings,
including the `test.` aliases that Go supports. It rejects the following.

- A package argument (the runner chooses the packages), a malformed flag
  such as `-` or `---x`, or a flag missing a required value.
- `-args`, a second `--` or any flag outside the known `go test` build and
  test flags. These can send the runner's package arguments to the test
  binary. This includes package-specific flags and `-test.paniconexit0`.
- `-exec` and `-toolexec`, which can bypass test execution.
- `-C`, which would run `go test` in another directory than the one listed.
- `-c` and `-n` unless explicitly set to false. Enabling `-c` only compiles
  the tests. Enabling `-n` only prints the commands that Go would run.
- Explicit boolean values outside Go's `strconv.ParseBool` spellings
  (`1`, `t`, `T`, `TRUE`, `true`, `True`, `0`, `f`, `F`, `FALSE`, `false`, `False`).
- `-run` and `-list`, which replace the shard's selection, and any `-count`
  that isn't an ASCII Go integer from 1 through 2⁶³ − 1. Go's base prefixes
  and digit separators are allowed. Surrounding whitespace is refused.
- In CI modes (`--select rest` and `--select K`), any caller-supplied
  `-skip`, `-test.skip`, `-overlay`, `-tags` or `-compiler`. The runner also
  rejects `-short`, `-test.short`, `-asan` and `-msan` unless explicitly set
  to false. A skip pattern or `-short` (which skips tests that check
  `testing.Short()`) can suppress assigned tests without changing the list
  that `go test -list` reports. An overlay can replace checked-in test files.
  Build tags set by `-tags`, `-compiler`, `-asan` or `-msan` can exclude files
  from both the listing and the run. The runner accepts `-race` because CI
  requires the race detector.

On the command line, a flag that requires a value and has no `=` takes the
next argument even if it looks like a flag. Local runs (`--select all`, the
default) still accept these CI-restricted flags. For example, `-skip --`
and `-skip -c` keep their literal patterns. The listing drops every spelling
of `-json` and `-v`.

For a single engine shard (`--select K`), the runner injects `-json` to
collect timings from the same invocation that writes coverage. This runs
the test binary in `test2json` mode, so `testing.Verbose()` returns true.
The runner's unit tests check that `cmd/engine` tests never call it.

If `go test` fails, the shard log shows the full verbose stream in event
order, including output from passing tests and plain stderr. A passing
shard shows only build output, plain stderr and package summaries (`ok`
or `?`) unless the caller enables `-v` or supplies a nonempty `-bench`
pattern. Either option shows the full verbose stream. An explicit `-json`
request preserves the raw stream on both success and failure.

The runner applies the same checks to each flag in the effective
`GOFLAGS`, as `go env GOFLAGS` reports it, so a value set with `go env -w`
is checked too, before `go list`. Flags are split only on space, tab,
newline and carriage return, as cmd/go splits them; a value holding any
other whitespace or control character is refused. A quoted word, which
cmd/go would unquote, is refused as a non-flag. The lookup runs as
`go env -u=false -w=false -json=false -changed=false GOFLAGS`, because
cmd/go applies `GOFLAGS` to `go env` itself and command-line flags
override it, so a saved `-u` or `-w` cannot change the go env file. Each flag must include
any required value with `=`, as in `-p=2`. The runner also rejects `-json`
and `-v` there, even when set to false, because the listing inherits the
environment. Every subsequent `go list` and `go test` inherits the validated
`GOFLAGS` value. For an empty configuration the runner sets it to a single
space, which supplies no flags and prevents Go from reading a changed value
from the go env file.

The wall-time budget for a single `cmd/engine` shard is **warn 12 / fail 14**.
On 2027-01-01, the fail line returned to 14 minutes after the refit from CI times.

If the tests pass in more than 12 minutes but no more than 14 minutes,
GitHub Actions shows a warning on the run page and the check stays green.
Over 14 minutes, the annotation is an error and the check fails. The runner
keeps the plain message on stderr and appends it to the step summary when
`GITHUB_STEP_SUMMARY` is set. A summary write error is logged without
changing the result.
The 20-minute `go test` timeout is unchanged. A later change may lower
the fail line to 12 minutes, once the times refitted from CI hold on three
runs on `main`. That change also has to set a new warn line below 12, or
the warning band disappears. Until it lands, the budget is warn 12 / fail 14. The budget applies only to a single shard (`--select K`), as run
on both CI architectures for full runs.
Local `make test` and `make check` use `--select all`, where the shards
share processors and the budget does not apply.
The runner times the selected shard's `go test -run` process, excluding
test listing and the other packages (`--select rest`). That process also
links the race and coverage test binary and writes the profile, so its wall
time is longer than the `cmd/engine` package time Go reports. In CI modes
(a selected shard and `--select rest`), `go test` always starts with
`-count=1`, because CI restores Go's build cache, test results included,
and a cached result would pass the job, or a shard and its budget, without
running its tests. It comes before the
caller's flags, so no caller flag can take it as its value, and a `-count`
the caller passes on the command line comes later and wins. A count set
only through `GOFLAGS` is overridden. The runner checks the budget after Go exits and reports Go's output and exit status for failed tests.
With or without `--times`, and with a timing file of `{}`, the same lines
apply. When the runner warns, it writes the profile and manifest as usual.
If a passing shard took more than 14 minutes, the runner fails before writing
either file. Both messages round the time up to a tenth of a minute.

```text
warning: shard 3 took 12.6m (warn above 12m, fail above 14m): rebalance engine-times.json or split the slow test
FAIL: shard 3 took 14.1m (warn above 12m, fail above 14m): rebalance engine-times.json or split the slow test
```

Use the partition from another successful shard's `engine-K.json` to find the
slow shard's tests. Remeasure them and the largest recorded tests with the
commands below. Update `scripts/go-test-shards/engine-times.json` in the
same pull request and check the new shard times on both architectures.
The file holds per-test CI seconds (below), so enter a remeasured or newly
added test from the `times` of a CI manifest (`record_times.py
--manifests`, below), or approximate it until the next refit. After merging
any, check every shard's CI wall time on both architectures against the
budget; if the shards drift apart, refit the whole file (below).
If one test dominates a shard, split it into independent top-level tests.
Subtests always run with their parent.

Local runs use the default `--select all`. On both CI architectures, `--select rest`
runs the other packages without building the engine test listing. Each
engine runner uses `--select K` to compute the full partition and run only
its own group, numbered from 1. This gives each shard its own processors
so contention with other tests cannot consume its timeout. A single-shard
run fails if the partition has fewer groups than requested. After a successful
run, the runner writes the shard count (`shards`), K (`selected`) and all
groups as ordered lists of test names (`partition`) beside the profile in
`engine-K.json`. The manifest also holds `times`, a map from this shard's
top-level test names to elapsed seconds reported by Go. Subtests are
included in their parent. A missing, repeated, negative or non-finite
measurement leaves that test out of `times`. Even an empty map is valid.
Timings are evidence only. They affect neither the result nor the
partition checks, which also accept older manifests without `times`.
Each arm64 shard uploads only the manifest, which GitHub
retains for one day. The arm64 `--select rest` job writes its profile to
`/dev/null` because no arm64 job merges coverage.

The arm64 engine summary and the amd64 coverage merge use the same check.
Within each architecture, every manifest must report the configured count,
select the shard named by its folder and list the same partition as every
other runner. This catches different listings that would otherwise leave
tests out of the combined run.

Slow tests can cluster in one shard and exhaust its timeout. All test runs
pass `--times scripts/go-test-shards/engine-times.json` to balance the
predicted running times. The runner lists top-level tests with `go test -list .`
and assigns the longest first, breaking ties by name. Each test goes to the
shard with the fewest seconds assigned so far, breaking ties by lowest shard
index. With `--times`, the runner prints one warning to stderr naming all
listed tests missing from the file. Each gets the nearest-rank 90th
percentile of the measured times among listed tests. The runner sorts
those times in ascending order, counting ties separately, and takes the
value at one-based rank `ceil(0.9 × n)` for `n` measurements. If there are
no measurements or that value is zero, it uses one second. This limits
the influence of exceptionally slow tests on the estimate for new tests.
Removed tests have no effect.
Without `--times`, the runner splits tests round-robin by name. An unreadable
file, invalid JSON or anything other than an object of finite, non-negative
numbers stops the runner before it starts Go.

**Refitting from CI measurements.** Download the engine artifacts from
both architectures, keeping each run in its own directory and each
artifact in its own subdirectory. For example, with the downloads under
`runs/<run>/<artifact>/`, run this from the repository root.

```bash
python3 scripts/go-test-shards/record_times.py --manifests \
  runs/*/go-profile-*-engine-*/engine-*.json \
  runs/*/go-arm64-manifest-*-engine-*/engine-*.json > engine-times.json.new
```

The recorder takes the largest observed seconds per test across shards,
runs and architectures. It refuses missing or malformed `times`, duplicate
keys within a manifest and a collection with no measurements. After it
succeeds, compare the candidate with the current test listing. Keep the
existing weights for unmeasured tests or collect the missing measurements.
Use measured CI seconds directly in `scripts/go-test-shards/engine-times.json`
without applying the local conversion below. Check the resulting partition
and each shard's wall time on both architectures against the budget.

To fill gaps, replace `TestA|TestB` with the names from the warning. Run
just those tests from the repository root in Bash, without the race
detector, as the full refresh below measures.

```bash
(
  set -eo pipefail
  GOMAXPROCS=3 GOFLAGS=-p=2 go test -count=1 -timeout 20m -json \
    -run '^(TestA|TestB)$' ./cmd/engine |
    python3 scripts/go-test-shards/record_times.py
)
```

After a successful run, the recorder prints raw local seconds. These are
not CI seconds, so treat them only as an approximation: merge them into
`engine-times.json` in name order, keeping the other entries and two
decimal places, and replace them with CI times at the next refit.

The current file holds, for each test, the largest per-test CI seconds seen
in CI runs `53072825341`, `53079857318` and `53080998941`, on both amd64
and arm64, as `record_times.py --manifests` records them. It covers 523
tests. On it the runner predicts 549.8 seconds (about 9.2 minutes) for
each of the five shards. 124 tests weigh 0.00 because their CI time
rounds to zero; adding one does not change a shard's load, so the runner
puts all of them in the same shard. These are predictions from three runs,
not bounds, and they sum test times while the budget times the whole
`go test -run` process (above). CI times vary between runs, so check the
shard times of later runs. Much more growth needs another shard or faster
tests. When a shard goes over, refit from per-test CI measurements as
above. Do not rescale single shards.

**History: the earlier fitted weights.** Before it held measured CI
seconds, the file held weights fitted from shard times, each 3.68 + 0.386 ×
a base weight, mostly local seconds. The rest of this history describes
that earlier file, not the current one. Local measurements used
`GOMAXPROCS=3 GOFLAGS=-p=2` without `-race` and in-process Unix socket
pairs because the measurement sandbox prohibited binding socket paths.
They were first rescaled from CI run `52932866356` (2026-12-31 UTC), which
had four shards and whose shard 1 went over the budget on both
architectures; that run is the reason CI now runs five shards. They were
rescaled again from CI run `52938413384` (2026-12-31 UTC), the first
five-shard run, whose shard 2 went over the budget, and then from CI run
`52944744618`, whose shard 1 went over. Each rescale multiplied a shard's
weights by its CI time over its predicted weight, and each time a different
shard went over: in run `52950303798` every shard was predicted 504.6
seconds but shard 4 took over 12 minutes. Multiplying a test's weight
cannot fix a shard of many short tests, because under the race detector
each test costs a few seconds of its own however short it is locally.

The weights were then fitted from both of the last two runs together. These
were their `cmd/engine` package times in seconds.

| Run | Architecture | Shard 1 | Shard 2 | Shard 3 | Shard 4 | Shard 5 |
|---|---|---:|---:|---:|---:|---:|
| `52944744618` | amd64 | 796.571 | 427.870 | 339.461 | 475.613 | 451.524 |
| `52944744618` | arm64 | 815.684 | 405.625 | 272.832 | 401.817 | 405.557 |
| `52950303798` | amd64 | 280.750 | 149.486 | 550.748 | 738.336 | 604.782 |
| `52950303798` | arm64 | 326.452 | 142.712 | 519.192 | 909.806 | 523.499 |

Run `52950303798`'s partition is from its `engine-1.json`. The manifest of
run `52944744618` had expired, so its partition was recomputed with the
runner's own `partition()` from the weights that run used and the later
run's listing, less the five tests added to `main` after it; that gave
192, 77, 78, 79 and 79 tests, as the run reported. The model was:

> shard seconds ≈ a × (sum of its tests' base weights) + b × (its number of tests)

The base weights were the ones run `52944744618` used, the last before the
per-shard rescale; the five newer tests used their local `-race` seconds.
`TestAmbiguousPayloadInStateLog`, the one test weighted far above the rest,
got a term of its own. Each of the ten shards counted once, at the larger
of its two architectures' times, in an ordinary least-squares fit with no
constant. The fit gave a = 0.386, b = 3.68 seconds per test and 72.9
seconds for `TestAmbiguousPayloadInStateLog`, within the 90.0 seconds left
for it in run `52950303798`'s shard 1 after the model's estimate of that
shard's other 61 tests. Each test's new weight was a × its base weight + b,
and `TestAmbiguousPayloadInStateLog` weighed 72.92, all to two decimal
places. The base weights were therefore about (weight − 3.68) ÷ 0.386.

| Run | Shard | Tests | Observed | Fitted | Residual |
|---|---:|---:|---:|---:|---:|
| `52944744618` | 1 | 192 | 815.7 | 832.8 | −17.1 |
| `52944744618` | 2 | 77 | 427.9 | 416.6 | +11.3 |
| `52944744618` | 3 | 78 | 339.5 | 420.3 | −80.8 |
| `52944744618` | 4 | 79 | 475.6 | 424.0 | +51.7 |
| `52944744618` | 5 | 79 | 451.5 | 424.0 | +27.6 |
| `52950303798` | 1 | 62 | 326.5 | 309.3 | +17.1 |
| `52950303798` | 2 | 82 | 149.5 | 441.0 | −291.5 |
| `52950303798` | 3 | 83 | 550.7 | 452.7 | +98.0 |
| `52950303798` | 4 | 200 | 909.8 | 888.5 | +21.3 |
| `52950303798` | 5 | 83 | 604.8 | 449.4 | +155.4 |

The model explained both failures, the 192-test and the 200-test shard.
Run `52950303798`'s shard 2 ran far faster than any model of these weights
predicted; it was kept in the fit. On the 510-test listing the fit used, the
partition had 101 to 103 tests per shard and predicted 506 to 510 seconds
(8.5 minutes) for each. Those were point estimates, not bounds: the fit's
residuals ran from −291.5 to +155.4 seconds. They were also Go's
`cmd/engine` package times, as were the fit's inputs, while the budget
times the whole `go test -run` process. Refitting with any one of the ten
shards left out kept every shard's prediction well under the 12-minute
warning line.

**Refitting without CI measurements.** If per-test CI measurements are
unavailable, the following procedure reproduces the local refresh and the
earlier fit. Run the package without the race detector so it fits in one
invocation. Replace the file only if both commands succeed.

```bash
(
  set -eo pipefail
  dir=scripts/go-test-shards
  GOMAXPROCS=3 GOFLAGS=-p=2 go test -count=1 -timeout 20m -json ./cmd/engine/ |
    python3 "$dir/record_times.py" > "$dir/engine-times.json.new"
  mv "$dir/engine-times.json.new" "$dir/engine-times.json"
)
```

The refreshed file contains raw local seconds. Before merging, fit it
and verify the new partition.

1. Run CI on both architectures with the refreshed file. Save the partition
   from a successful shard's `engine-K.json` and record the date and each
   shard's `cmd/engine` package time on both architectures. A second run
   with a different partition (for example one with the first fit) makes
   the fit firmer. Whatever weights a run was itself partitioned with,
   fit every run against the same base weights: the refreshed file's.
2. For each shard of each run, take the larger of its two CI times, the sum
   of its tests' base weights (the local seconds) and its number of tests.
   A test that alone holds a large part of a shard gets a term of its own.
3. Fit shard seconds ≈ a × weight sum + b × test count (plus the separate
   test's seconds where it ran) by least squares with no constant, and
   check the residual of every shard. Give the separate test no more than
   its shard's time less the model's estimate of the shard's other tests.
4. Write each test's weight as a × its base weight + b and the separate
   test's fitted seconds, to two decimal places in name order. Check the
   runner's predicted partition, then rerun CI and check each shard's wall
   time on both architectures against the warn 12 / fail 14 budget.

The recorder also accepts a saved `go test -json` log as a path argument.
It counts top-level pass, fail and skip events. Subtest time is already
included in the parent's elapsed time. It refuses a log of more than one
package, or one where a test finished twice (`-count` above 1).
The weights rank tests by relative cost. Check CI's shard times to see
whether that ranking holds under `-race`. The runner never splits a test, so
one that dominates its shard is split into separate top-level tests. Until
the next refit, enter the new entries with their CI times from a manifest,
or share the old entry's weight among them in proportion to their measured
times, so no entry is negative.

Each shard runs in its own `go test -run '^(...)$'` process. Local runs
start one `go test` of every other package alongside the shards.
A test that swaps a package-level hook shares it with no test of another
shard. Within a shard the tests run one at a time as before.

The other-packages `go test` gets `-p` set to the processors the shards
leave (`os.cpu_count()` minus the number of shards on that runner, at least 2), rather than
go's default of one package per processor: with the shards beside it, that
default would run about twice as many race-built test binaries as there are
processors, and `cmd/engine`'s tests hold fixed wall-clock bounds (50 ms to
2 s) that such contention can break. `-p` bounds go's build actions as well
as its test binaries. The floor of 2 keeps a local run with five processors
and five shards from compiling and testing every other package one at a
time. On CI, `--select rest` has all the runner's processors available.

The run fails closed: it stops before any test starts unless every line
`go test -list` printed is a test, example, fuzz or benchmark name or the
package's summary line (so a name run into other output is not silently
dropped), every listed test is in exactly one shard, and no shard is empty
or names a test the listing does not hold; and it fails if any invocation
fails, cannot start, or writes no coverage profile. A failing `go list`
shows go's own error. The runner labels and prints each invocation's
output, including stderr, when it ends. Interrupted by a TERM, HUP or INT,
it ends the `go test` processes it started ("Ending processes", below) and
exits non-zero. A test binary that a `go test` was running can outlive the
interrupted run until its own `-timeout`: neither a TERM nor an INT sent to
`go test` alone makes go end its test binary. Ending that binary as well
would take a signal to a process group; this runner signals only through
its own Popen handles and makes no kill call of its own ("Ending
processes", below), so it does not. The coverage profiles are merged into
`coverage.out`, each block's counters summed, so `make coverage` reads it
as one run's. Standard library only; `make go-test-shards-test` runs its
tests.

## The uncovered-branch audit

A coverage percentage cannot detect a branch that has become unreachable: dead code raises the denominator and moves the score by a fraction of a point, so a defect that makes a path impossible to execute — and any second defect sitting on that path — passes a coverage floor unremarked. That has happened here twice.

`internal/coverageaudit` compares the SET of statements no test executes against `exclusions.json`, a checked-in list of the blocks that cannot be executed. Every entry names a reason, and only two are admissible:

- **unreachable by construction** — a value this code has just built cannot fail its own contract (`json.Marshal` after the validated-payload-json invariant below is established; `Validate` on a payload assembled from already-validated figures a few lines above);
- **unreachable by a named domain invariant** — a rule makes the state the branch tests for impossible, and the reason says which rule. Where the invariant is cheap to assert, a test asserts it, so the day it stops holding the list is forced to be re-read rather than quietly becoming wrong.

"Nobody has got round to it" is not a category. A missing test is a missing test.

Each entry identifies one block by file, enclosing function, statement text and occurrence: its 1-based ordinal among all blocks with identical text in that function, including covered blocks, in source order. An omitted occurrence defaults to 1. The key survives edits outside the function and edits inside it that do not add, remove or reorder identical statements. `TestIdenticalGuardsCannotExchangeCoverage` ensures exchanging which identical guard is covered fails the audit even when the total uncovered count is unchanged; `TestEditsAboveExcludedGuardPreserveExclusion` ensures unrelated edits above a guard preserve its exclusion. The dump lists each occurrence separately and omits the default occurrence; it does not supply reasons for you. Legacy counts of zero (the default) or one remain accepted, but grouped counts are rejected.

The audit reads statement text as Go tokens. It drops comments, leading and trailing whitespace, one leading `{` and one trailing `}`. Between tokens, a run of whitespace or comments becomes one space. Adjacent tokens stay together, and literals keep their exact source text, including spaces and line breaks. The audit rejects execution counts outside the `uint32` range in all modes and counts above one in `mode: set`.

The audit indexes every non-test Go source selected for coverage under `internal/`, even if the profile never names the file. It rejects a `//line` directive that changes the reported basename of a function declaration or outermost function literal. Go uses that basename with physical counter coordinates, so matching counters from two files can merge under one name. The audit also rejects profile records for `_test.go` files, which Go skips during instrumentation.

The audit runs `go list` with its own build settings. It rejects selected sources with a `//go:build` or `// +build` constraint and any file listed in `CgoFiles`. In each audited package it also rejects every non-test file in `IgnoredGoFiles`, including files excluded by platform suffixes, unset tags such as `race`, or disabled cgo. These files could contribute counters under different build settings. The omitted-directory check follows Go's `./internal/...` wildcard, skipping `testdata`, directories whose names start with `.` or `_`, nested modules with their own `go.mod`, and packages beneath a `vendor` directory (a package directly in `vendor` is still checked). In the remaining tree, the audit fails if `go list` omits a directory containing a non-test `.go` file. The ignored-source regression tests run with `GOENV=off`, `GOWORK=off`, empty `GOFLAGS` and cgo disabled so local settings cannot change which fixture files Go selects.

Before assigning occurrences, the audit requires exactly one record for every counter Go derives from each audited file's tokens and syntax tree. Both ends must match the same range, even when a shorter span would contain only complete tokens. The statement count must match Go's count for that range. Go counts statements from the block's own list whose start falls within the range. A missing or repeated counter can shift a later block into another block's exclusion, so the audit reports the file and span and stops.

Go can stop before a header's opening `{` or at the start of the line after the last line of code, even inside a trailing comment. A gap within a statement keeps that statement together. A range with no code can have a zero-width counter, including before a leading nested block. Empty switches and selects have no body counter. The audit rejects an empty `else` when a comment immediately follows the keyword without whitespace because Go starts scanning inside the comment. The audit keeps raw strings whole and reports the file and span for malformed coordinates or a range mismatch.

The audit fails in both directions: an unlisted statement that becomes uncovered, and a listed one that becomes covered or no longer exists. It generates its own coverage profile, so `go test ./...` enforces it. Before starting the nested test run, the parent test registers repository files and directory listings with Go's test cache. This includes `go.mod`, `go.sum`, inputs outside `internal/` such as adapter fixtures, deployment files and manuals, and every inherited environment variable. Optional variables the audited tests read (listed in the audit) are registered even while unset; another variable that goes from unset to set is not seen, so run with `-count=1` after setting one. A symbolic link is registered as the link itself, so a broken link in a local environment does not stop the audit; a directory that can't be listed, or a file whose metadata can't be read, does. The nested run uses `-count=1`, so a package's cached result can't replay counters from an input Go can't see, such as a script a test runs through a shell. Files outside the checkout are not registered: run with `-count=1` after changing one. Prefer this default whenever inputs have changed.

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

## The decision corpus and the retired rule surfaces

`internal/strategy/rules_version.go` is all that is left of the Turtle reducer
in this tree (ADR 0029). Its `RuleSurfaceFingerprints` rows record the rule
surface each released Turtle version declared, and the CI job
`rule-surface-append-only` refuses a pull request that changes or removes one.
No row is added any more. The tests that computed a row, the decision corpus
(`testdata/decision-corpus/`) and the guide to both are kept at the
`turtle-final` tag. Each live strategy declares its own rules version
(ADR 0016, amendment of 2026-11-21; ADR 0026), in
`internal/targetweight/handler.go`:

- `targetweight.BoostRulesVersion` is **Boost's**. Bump it, and only it,
  when a change alters Boost's rules.
- `targetweight.MomentumRulesVersion` is **Momentum's**. Bump it, and only
  it, when a change alters Momentum's rules.

A change to both strategies' rules bumps both. Each bump is a replay
boundary of its own strategy: add that strategy's shadow-replay log under
the new version, and its declarations file when records are expected to
differ ([shadow replay](manual/shadow-replay.md)).

## Ending processes

A program that ends processes ends only the ones it started, never "every
process it may signal" (owner rule, 2026-10-22, after a test's stand-in ran
`kill -KILL -1` as the owner and ended every program of the owner's
session):

- A command started in a group of its own (`Setpgid`) is ended with
  `procgroup.Kill(pid)` (`internal/procgroup`), which refuses any pid of 1 or
  below, so its target is never -1 (every process) or 0 (the caller's own
  group). It also refuses any pid above the largest 32-bit `pid_t`: kill(2)
  narrows a wider Go `int`, so pid 2^32 + 1 (target -(2^32 + 1)) would reach
  the kernel as -1, and pid 2^32 as 0. `procgroup.Kill` and `procgroup.WaitGone` are the only kill(2) callers in Go
  (run.py's `send`, below, is the one Python exception: TERM from its
  interrupt handler, a timed KILL from its SIGALRM handler).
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
  and still holds, and only when it is itself interrupted. Its `send`
  function makes the one direct `os.kill` call outside a `Popen` handle in
  this repository's non-test Python (a test driver may record or forward it),
  and a source test pins it as run.py's only kill call site: `send` is
  defined once at module level and called only as `send(signal.SIGTERM)` from
  the interrupt handler and `send(signal.SIGKILL)` from the SIGALRM handler;
  no other use of the `kill` or `send` name (the one `os.kill` mention must be
  the module-level `kill = os.kill`, and neither name is otherwise bound by a
  def, argument, import, `global` or store, or used as a value),
  `getattr` of a signalling name, `terminate` or
  `kill` on any object but the two `Popen` handles of its ending, `killpg`,
  `send_signal`, `pidfd_send_signal`, `pidfd_open`, `os.wait`, `os.waitpid`,
  and any string that runs `kill`, `pkill` or `killall`. The interrupt
  handler records the first signal and the clock's reading then, then sends
  TERM, by its exact pid, to each child
  it started whose "may be reaped" flag is clear, and only when the pid is an
  exact `int` with 1 < pid <= 2^31 - 1, so never -1, 0, 1 or a pid kill(2)
  would narrow to one; it swallows any error and raises nothing. On the first
  signal only, after that TERM round, it arms a one-shot `setitimer` of
  `GRACE` seconds (10); a later signal sends TERM again but neither re-arms the
  timer nor moves the deadline, and a failing clock or timer stops no TERM.
  The SIGALRM handler does nothing unless the run was interrupted; then it
  sends KILL through `send`, with the same guards, so a child ignoring TERM
  dies even while the run is blocked writing to a pipe nobody reads. SIGALRM's
  handler is installed before the interrupt handlers and is never ignored
  (later children would inherit that across exec) or set back to its default
  (a pending timer would then end the run). The timer is cancelled
  unconditionally at the end of each run of children, in `main`'s `finally`
  before anything else, and again just after `main` puts the default actions
  back, after which nothing can arm it. The flag is
  set just before every `Popen` call that can reap the child (poll, wait,
  terminate, kill) and cleared only when a poll says the child still runs, so
  a pid the run may have reaped is never a target. The handler avoids `Popen`
  itself: CPython's poll reaps the child before it sets `returncode`, and a
  handler run in between would see a running child whose pid is already free.
  This relies on SIGCHLD's default action, under which an ended child stays a
  zombie, its pid not reusable, until the run reaps it; an ignored SIGCHLD
  (inherited across exec on Linux) would let the kernel reap it, free its
  pid and lose its status, so the run sets SIGCHLD to its default before it
  installs its handlers. The run itself ends at its own check between one
  `Popen` call and the next, never from inside the handler: an exception
  raised there can land just after a poll has taken a handle's waitpid lock,
  and the later wait on that child then never returns. It checks right after
  each sweep of polls, before any result is printed, so a child the handler
  skipped because it was being polled is never left behind a write; again
  just before each child's `Popen`, so a signal recorded since the start
  loop's check, up to that check, launches no child; and before its summary,
  so a signal recorded as the last child is read prints no success summary.
  Its ending ignores the signals, sends TERM to every child through its
  `Popen` handle, waits for them to one shared deadline, `GRACE` after the
  first signal (or after the ending began, when no signal was recorded), sends
  KILL to any still running, and only then prints each one's output, so no
  KILL waits behind a print that blocks.
  Before its last check it flushes its output and puts back each signal's
  default action, so a signal after that check ends the run as that signal
  rather than letting it return success. Its tests send TERM, or once
  SIGALRM, to one run or driver process they started, by that process's own
  handle, or raise TERM inside a driver process they started: at exactly that
  point, during the start loop, as a start line is printed, inside a poll,
  between a reap and its status, as the last child is read, after the last
  child ends, during the "discovered but not run" print, during the summary
  print, as the default actions are put back and just after the last check.
  Some leave the run's stdout pipe unread until it is full, so the run is
  blocked writing when the TERM arrives. In a driver, run.py's kill is a
  recorder that records `[name, signal]` and forwards a TERM or KILL only to a
  child that run started and has neither reaped nor is reaping; the
  in-process tests replace run.py's kill, its timer (`arm`) and, where time
  matters, its clock with recorders and fakes, so no real timer is set in the
  test process, and one of them, of the pid bounds, also replaces `os.kill`
  itself; and one driver ignores SIGCHLD and sends no signal at all.
  Known limits: the run itself, blocked in a write, ends only once the
  reader drains or closes (its temporary folders linger until then), or by
  KILL while blocked in its ending's print, where the other
  signals are ignored (every reader here drains: `make`, CI and the factory's
  `mc.sh` logs; a closed reader fails the write and the run ends its
  children). A signal that arrives while the summary itself is being printed
  still lets that line show before the run fails. A signal that arrives
  after the check before a child's `Popen` (while its arguments are built or
  during the call) is only recorded, so that child still starts; the next
  check ends it. A signal that arrives inside one of the `signal.signal`
  calls that put the default actions back, after that call has run any
  pending handler and before the system's action is swapped, can be dropped
  by Python, and the run then returns its own status. Grandchildren are
  never signalled.
- `scripts/go-test-shards/run.py` (`make test`) ends only the `go test`
  processes it started and still holds, and only when it is itself
  interrupted by a TERM, HUP or INT. Its handler only records the signal; the
  run, at its next check, sends TERM to each through its own `Popen` handle,
  then KILL through the same handle to any still running `GRACE` seconds
  (10) later, prints what each had written, and exits non-zero. It makes no
  `os.kill` call, and never signals a group, grandchildren or a pid it holds
  no handle for. Its test signals only the runner it started, through that
  runner's handle, and checks from files each stand-in `go` writes on TERM
  that every stand-in still running was ended.
- No other source names `kill`, `pkill` or `killall` as a command, and none
  passes `-1` beside one.
- A test never reaches either for real, and, apart from that wrapper
  test and the two runners', signals nothing itself (it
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
- `internal/sizing/` owns the pure risk arithmetic that turns a volatility reading into a whole number of shares and the Risk at Stop it implies (ADR 0003), knowing nothing of events or replay. It is Turtle's, and stays only because `internal/event`'s Turtle payloads re-derive their figures with it (ADR 0029, point 4).
- `internal/strategy/` holds only the retired Turtle reducer's recorded rule surfaces ("The decision corpus and the retired rule surfaces" above).
- `internal/journal/` owns the run's journal: the append-only file of input and decision records, the hash chain that makes an edit to one detectable (ADR 0017), and the `Verify` path that recomputes it — knowing nothing of strategy rules, and deliberately not answering replay equivalence's question.
- `internal/targetweight/` owns the target-weight strategy module (ADR 0026, point 1): a `replay.Handler` that decides each account's target weights and records them as `strategy.targets.decided`. Its rule cores are subpackages (`boost/`, `momentum/` and `glide/`), pure arithmetic over adjusted closes that know nothing of events.
- `internal/orderplan/` owns the strategy-independent order planner (ADR 0026, point 2): it turns a target decision, the account snapshot and configuration into `strategy.order.planned` orders, and knows no strategy rule.
- `internal/risklimit/` owns the hard-limit gate outside the strategy (ADR 0026, points 3 and 4): each planned order is released or refused, and a breach moves the account to Degraded or Halted. It also holds the engine state and its scope, the kill switch, the latest broker snapshot and the margin-cushion alarm, and decides when the sale back to 98% goes; the sale's sizing is `internal/orderplan`'s.
- `internal/reconcile/` owns the reconciliation classifier (ADR 0019, "Explain changes by causing events"): the journal's book, the fills and corporate actions since it, and IBKR's observation give each position and the cash a residual, classified matched, explained, unexplained or unverifiable, with the scope an unexplained result degrades. It is pure and never adopts a broker figure; `internal/risklimit` holds the book and moves the engine state from its result.
- `internal/restart/` owns the restart rules (ADR 0019, "The state survives a restart"; ADR 0026, point 5; ADR 0027 §6): which earlier log is the latest run, which logs are abandoned resume attempts or abandoned starts, how a log that cannot be read is classified, and whether a fresh run's approval restores the latch and incident the approved log ended in without loosening them. It also lists a directory's logs in run order (`ListLogs`) and the quarantine folder's entries that refuse a Boost start (`QuarantineBlockers`), both reading only a directory's entries, never a log's contents. Its other functions are pure over already-recovered records; the commands (`cmd/engine`, `cmd/dashboard`, `cmd/reporter`) read the logs.
- `internal/targetweight/momentum/` owns the IRAs' momentum combination rule (ADR 0026 point 1): universe ranking, 12-1 scores, the sector cap, inverse-volatility weights and risk-off, as plain inputs and outputs with no events, sharing no rule with Boost (AGENTS.md rule 4).
- Future strategy packages must not import LEAN, database, or transport implementations.
- `adapter/ibkr/` and `adapter/marketdata/` are the deliberately thin Python boundaries; the LEAN adapter that was `adapter/lean/` is kept at the `turtle-final` tag (ADR 0029).

## Adding a strategy

The engine runs only the strategies in one registry, `liveStrategies` in
`cmd/engine/compose.go` (ADR 0029, point 2). A configuration names its
strategy by `strategy_id`; the engine looks that id up and refuses to start
on any id the registry does not hold. There is no fallback strategy. Today
the registry holds `boost` and `momentum`, and they are composed the same
way in every mode (`-mode dry-run`, `paper` or `live`).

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

When a piece changes status, edit its row file in [`docs/manual/built/`](manual/built/).
For a new piece, add a new file. Then run `python3 scripts/built-table/built_table.py`
from the repository root. Never edit the "Built today and not built yet" table
in `docs/manual/README.md` by hand. If a merge conflicts inside that
generated table, take either side and run the generator again.

Never hide a failed research result by rewriting or removing its recorded configuration and evidence.

## Review cost

Greptile reviews only when asked (owner decision, 2026-12-16: its free plan allows 50 reviews a month). Comment `@greptileai review` once, on the final head after the Claude review is clean, on every pull request whose issue is `priority/p1` or `priority/p2` and that changes code. `priority/p3`, docs-only and tests-only pull requests don't use it. `.greptile/config.json` turns its automatic reviews off (`skipReview`). CodeRabbit's paid plan ended in October 2026 and it is optional; `review_status: false` in `.coderabbit.yaml` stops its status comments. The review that runs on every pull request is:

- An independent Claude review of every PR head: Fable for a `priority/p1` pull request that touches orders, sales, cash or the risk gate, Opus for every other (owner decision, 2026-12-16, until the usage limit resets on 2026-12-22; before it, Fable reviewed every head). The reviewer reads whole files, not only the diff, and works from the brief in `.greptile/rules.md` (the file keeps its old path because `tools/review.py prepare` reads it there; the brief is the project's review guidance, not a Greptile setting; `tools/review.py` and `tools/gate.py` are the orchestrating session's own tools, kept outside this repository). A fix head gets a review of its delta against the head that was reviewed.
- Every finding is addressed or answered, and no review thread is left unresolved.
- The merge gate (`tools/gate.py`) runs with its Greptile-outage waiver (`--greptile-outage-hours`) on every pull request Greptile wasn't asked to review, a docs-only one included: with `ignorePatterns` gone, no change is exempt without it. The waiver holds only when a posted Claude review covers the exact head and Greptile has not run on that head: any `Greptile Review` check run there, whatever its outcome (a failed or unfinished one included), rules the waiver out. Separately, and with or without the waiver, an earlier commit of the pull request whose newest `Greptile Review` check succeeded counts as Greptile's review of the head, when posted Claude reviews chain from that commit to the head with no gap (a full review reaches back to the merge base, a delta review to the commit it names, and a review that states no base to the previous head `tools/review.py` posted a review of, or the merge base for the first; any other review that states no base covers only its own commit, so a hand-posted review without a base can break the chain). That ancestor cover stands even over a failed or unfinished Greptile run on the head itself, and the gate then neither waits for nor reads that run, so whoever merges reads the head's Greptile result, if any, first. Where Greptile was asked, the gate runs without the waiver, so its review is required; if it answers that its monthly credits are used up, the gate runs with the waiver until they reset, and the waiver still holds only on a head where Greptile left no check run. For CI the merge gate reads `go` ("What CI runs") and CodeQL's `Analyze (go)`.
- Every unresolved review thread among the pull request's latest 60 blocks the gate, whoever opened it (a Claude, Astra, Greptile or CodeRabbit thread alike), and the main ruleset requires every review thread resolved. Whoever merges still confirms that the pull request has no unresolved review thread.
- A Dependabot pull request is never merged as opened. CodeQL runs as GitHub's default setup, which scans pull requests ["excluding pull requests from forks"](https://docs.github.com/en/code-security/concepts/code-scanning/setup-types#about-default-setup). The docs don't name Dependabot there, but GitHub [treats Dependabot's workflow runs like a fork's](https://docs.github.com/en/code-security/reference/supply-chain-security/troubleshoot-dependabot/dependabot-on-actions), and on this repository a Dependabot head gets a neutral `CodeQL` result and no `Analyze (go)` run. `main` requires `Analyze (go)`, so that head can't satisfy it. Instead, carry every pending bump on one normal pull request cut from `main`: pinned and checksummed ([dependency policy](dependency-policy.md)), passing `make check`, with a Claude review of the diff and the changelogs. Once that pull request has merged, close each Dependabot pull request with a link to it: a Dependabot pull request closed earlier is not offered again for that version, so a stalled combined pull request would lose the bump. If Dependabot pull requests should merge directly, the owner can switch CodeQL to [advanced setup](https://docs.github.com/en/code-security/concepts/code-scanning/setup-types#about-advanced-setup): a checked-in workflow that runs on `pull_request` and keeps the required check names. That changes a repository setting, so it is the owner's decision.
- Push once per review round: batch all fixes for a round into one push, so each head costs one review.
- Draft pull requests are reviewed and gated like any other. Stacked work stays draft until its base merges.
- A change to the review brief or the review tooling is safety-relevant: its review is as thorough as a capital-safety path's, by the model the first point names.

History: until 2026-12-11 Greptile reviewed the capital-safety paths (scoped by `ignorePatterns` in `.greptile/config.json`, since removed from it) and CodeRabbit, until its plan ended, reviewed everything; the merge gate required a `Greptile Review` check. From 2026-12-11 to 2026-12-16 Greptile did not review at all. The earlier rules about review metering and `ignorePatterns` no longer apply.
