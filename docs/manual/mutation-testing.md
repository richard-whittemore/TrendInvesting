# Mutation testing: does a test notice when the order path is wrong?

*For the owner. What the weekly mutation run checks, how to read its
report, and what to do with a survivor.*

## Why it exists

Coverage says a line ran during the tests; it does not say a test would
notice if that line were wrong. On the first paper morning, 2026-11-23, the
adapter retired Boost's first order as "session over" because of a wrong
date on a line the tests ran ([scenario tests](scenario-tests.md), "Why
they exist").

Mutation testing breaks the code on purpose, one small change at a time
(a **mutant**): `<` becomes `<=`, `&&` becomes `||`, a `+` becomes a `-`, a
condition is negated, a value is replaced. Each mutant is run against the
tests. A mutant some test fails on is **killed**: a test noticed. A mutant
every test still passes is a **survivor**: a check nobody really tests.

It is too slow for every pull request, so it runs once a week, and it never
blocks a merge.

## What it covers: the order path only

| Part | Files | Tester |
| --- | --- | --- |
| The adapter's sending and session-date rules | `adapter/ibkr/sender.py` | mutmut |
| The adapter's own check of the hard limits before an order goes to IBKR ([ADR 0026](../adr/0026-target-weight-strategies-decide-targets-and-limits-are-checked-outside-them.md) point 3) | `adapter/ibkr/limits.py` | mutmut |
| The limits that check reads, taken only from a configuration whose hash the run's journal records | `adapter/ibkr/engine_config.py` | mutmut |
| The relay's send, retire and resend rules and its session dates: the relay's settling of each released order, the write-ahead record's marks, resolving, retiring, the session-date helpers, which session a released order belongs to, and whether a limit refusal was recorded (`RELAY_FUNCTIONS` in `scripts/mutation/run.py`). The rest of `relay.py` is left out, since its mutants would take hours: most of it reads and records the engine's log, but some of it decides orders too (see "Not covered yet" below) | `adapter/ibkr/relay.py` | mutmut |
| Order mapping between the engine and IBKR | `adapter/ibkr/orders.py` | mutmut |
| The engine's order planning (Boost, the IRAs, the sale back to 98%) | `internal/orderplan` | gremlins |
| The risk gate that releases or refuses each order | `internal/risklimit` | gremlins |
| Boost's decision rule | `internal/targetweight/boost` | gremlins |
| Momentum's decision rule (its backtest harness and price-history reader excluded) | `internal/targetweight/momentum` | gremlins |
| The glide path | `internal/targetweight/glide` | gremlins |

**Not covered yet in the adapter.** Among the code left out that decides
orders: the part of `relay.py` that settles an ended run's orders or picks the
contract an order goes out on; `margin_reading.py`, whose reading of
Excess Liquidity during the session can make the engine sell; and
`urgent_snapshot.py`, which decides when the extra full snapshot that sale is
sized from is read. A weekly run says nothing about any of them.

Both testers are free and pinned ([dependency policy](../dependency-policy.md),
"Mutation testers"). gremlins runs each package's own tests against each
mutant. mutmut runs, for each mutant, only the adapter tests that reach the
mutated function, from the suites that import one of the five files; the
whole-day scenarios are left out (they start the real engine for every
test, far too slow per mutant; they stay in `make check`). mutmut does not
mutate a line that only raises an error, logs or prints: the wording of a
message is not an order decision, and those survivors would bury the ones
that are. gremlins cannot skip a line, so a Go survivor that only changes
arithmetic inside an error or message (`fmt.Errorf`, `fmt.Sprintf`,
`errors.New`) is counted in the report as "message only" and kept out of
the baseline and the issue.

**Keeping the list true.** `make mutation-test`, part of `make check`, fails
when a file, package or `relay.py` name the run lists no longer exists:
mutmut ignores a name it cannot find, so a renamed function would otherwise
stop being checked without a word. It also fails when a module of
`adapter/ibkr` is neither mutated nor listed in `PY_NOT_COVERED`
(`scripts/mutation/run.py`) with the reason it is left out. A reason that
begins "on the send path" marks a module that sending depends on and the
run does not mutate: today `loop.py`, `real_client.py`, `connection.py`,
`config.py`, `snapshot.py`, `account.py`, `margin_reading.py`,
`urgent_snapshot.py`, `order_id_mark.py`, `flex.py` (for the write the
order-ID mark uses) and `json_names.py` (its repeated-name refusal binds
the engine reply's payload to its hash), and the
small `quantities.py`, `spelling.py`, `values.py` and `wire.py`. Three things the check cannot see:

- a new function in `relay.py`, which must be added to `RELAY_FUNCTIONS` by
  hand;
- a new Go package;
- code outside `adapter/ibkr`: `adapter/marketdata/nyse_calendar.py` gives
  the sender, the relay and the limit check their trading days, and is not
  mutated.

A listed function can also exist and still not be mutated: mutmut skips a
function with a decorator, except a single `staticmethod` or `classmethod`.
The run stops when a listed name or a whole file produced no mutant at all.
It doesn't notice when only some of a file's or class's functions are skipped:
`partially_filled` in `orders.py` is a property, so it is not mutated today.

## When it runs

- **Weekly**: the "Mutation testing" workflow
  (`.github/workflows/mutation.yml`) runs every Saturday at 06:00 UTC, when
  no session is open. GitHub can start it hours late: the first weekly run,
  on 2026-12-12, began at 21:16 UTC. It can also be started by hand from the repository's
  Actions tab ("Run workflow").
- **By hand, on a checkout**: `make mutation`. It needs Go and a Python 3.12
  (`MUTATION_PYTHON=/path/to/python3.12 make mutation` when `python3` is
  another version); it builds mutmut's own environment under `.mutation/`
  the first time. That install has five minutes, pip's retries included;
  past them the run stops and says so, and the next run builds it again.
  The run rebuilds `venv` and `py` under its output directory (`--out`,
  `.mutation/` by default) and so marks that directory with a
  `.mutation-workspace` file, but only when it makes the directory itself or
  finds it empty. It refuses, deleting nothing, any output directory that
  has files in it and no such file (a `.mutation/` left by an older run, for
  one: remove it once by hand, or choose another `--out`). The first run took about 5 minutes for Go and 98 minutes for Python on
  the Mac mini, shared with other work at the time; mutmut's timeout has
  since been cut to five times the tests' own time (it was fifteen), which
  shortens the Python part. The weekly job allows four hours. On 2026-12-12
  it took 1 hour 54 minutes, 102 of them for Python. The limit check, the
  configuration it reads and the released-order session code, added
  2026-12-15, bring 1,528 Python mutants to the 2,327 already there. Most
  are quick to check: a timed sample of 208 took two minutes, its start
  included. Even if each new one took as long as the average old one, the
  run would grow by about 67 minutes, to about 3 hours, so nothing had to be
  left out for time. That total is an estimate, not a full run.

`make check` skips the mutation run itself. It runs `make mutation-test`
to test the driver, check that the listed targets still exist and compare
the one-package command below with the driver's command.

## Reading the report

The run writes `.mutation/report.md` (in CI: the job summary, and the
`mutation-report` artifact, kept 90 days). It has:

1. **Counts** for each tester: how many mutants were killed, lived, not
   covered, timed out, and so on.
2. **New survivors**: survivors the baseline does not list, and any
   baseline `not-run` mutant that now ran and lived. This is the section
   that matters each week.
3. **Baseline entries that no longer survive**: a test now kills them;
   delete those lines from the baseline. An entry whose mutant had no
   verdict in this run is not listed here.
4. **Mutants with no verdict, or suspicious, skipped or crashed**: counted,
   not survivors, each named. A mutant listed here was not shown to be
   killed; where the baseline has an entry for it, the line says to keep
   it. For mutmut: timed out, suspicious, skipped,
   or crashed (a segfault, or killed by the system, out of memory); look at
   one with `mutmut show <name>`. For gremlins, named as
   `file:line KIND@column`: `TIMED OUT` (the whole test command, build
   included, ran past its deadline; which part used the time is unknown),
   `RUN TIMED OUT` (the test binary reported that its tests ran past their
   limit), `ERRORED` (no result: the mutation could not be applied, the
   test command could not start, it passed gremlins' memory limit, the
   tests or a build tool were killed by a signal, or `go test` failed with
   no failing test), `FLAKY` (a kill that did not repeat; the run does not
   ask for repeats today), `SKIPPED` (not tested: a suppression directive in
   the source, or `--diff`, told gremlins to skip it; an interrupted run
   writes no report at all) and `NOT VIABLE` (the mutant did not build).

The run stops with an error, and writes no report, when a gremlins JSON
report is no evidence: it is not a JSON object, its `schema_version` is not the one the driver
reads, its `baseline_verified` is not true (the unmutated tests were not
shown to pass), it has no list of files, a file or mutant record is missing
its name, kind, status, line or column (or holds the wrong type), a file
name is not a plain path inside its package (`./a.go`, `../x/a.go`, an
absolute path) or is not spelled as on disk (`IRA.go` for `ira.go`), any
mutant, killed or not, sits on a line its file does not have or a column
past the end of that line (lines are counted as Go counts them, at each
line feed only), or a mutant has a status that is neither a result nor one
of those above (`RUNNABLE`, for one). It also stops when a package
has no mutant at all while the baseline has entries for it, rather than
report every one of those entries as no longer surviving.

5. **Every survivor, by file and line**, each with the function, the kind
   of mutation, the line as written (or, for mutmut, as mutated) and the
   baseline's verdict.

A survivor's status is one of:

| Status | Meaning |
| --- | --- |
| lived | The mutant ran and every test passed. |
| not covered | gremlins found no test of the package that runs the line, so it did not run the mutant (mutmut: "no tests"). |

For gremlins, the mutation reads `KIND@column`: `CONDITIONALS_BOUNDARY`
(`<` and `<=` swapped), `CONDITIONALS_NEGATION` (`==` and `!=`, `<` and
`>=`), `INVERT_LOGICAL` (`&&` and `||`), `ARITHMETIC_BASE` (`+` and `-`,
`*` and `/`), `INVERT_NEGATIVES` (a minus sign dropped),
`INCREMENT_DECREMENT` (`++` and `--`). gremlins has three more kinds that it turns on by
default and this run turns off (`GO_DISABLED` in
`scripts/mutation/run.py`), because the baseline was recorded without them
and every survivor among them would be reported as new:

| Kind | What it would change | Why it is off |
| --- | --- | --- |
| `INVERT_ASSIGNMENTS` | `+=` and `-=`, `*=` and `/=`, swapped | Not in the baseline: none of its mutants has been triaged |
| `REMOVE_SELF_ASSIGNMENTS` | `+=` and the like replaced by `=` | Not in the baseline: none of its mutants has been triaged |
| `INVERT_BWASSIGN` (bitwise assignments) | `&=` and `\|=`, and the like, swapped | Not in the baseline: none of its mutants has been triaged |

Turning one on means refreshing the baseline in the same change: remove its
flag, run `make mutation` and record the new survivors.

gremlins 0.10 also runs, by default, only the tests that reach a mutant's
line, and sets its timeout from those tests. The baseline was recorded with
each mutant run against the package's whole suite, so the run passes
`--test-selection=false` (`GO_WHOLE_SUITE` in `scripts/mutation/run.py`).
Turning test selection on is a baseline refresh like the kinds above.

`switch` `case` lines cannot be turned off. gremlins 0.6.0 read no coverage
for a case's condition and reported each such mutant as not covered without
running it; the baseline lists those as `not-run`. gremlins 0.9.2 runs them
when a test runs the case. So the first run with 0.9.2 reports each one
that lives as new, once (triage it as any other survivor), and lists each
one that is now killed under "no longer survive". 0.9.2 also no longer
makes some mutants the compiler would reject, and mutates a few
expressions differently, so other counts may move too. For mutmut, the line shown is the
mutated one; `cd .mutation/py/ibkr && ../../venv/bin/mutmut show <name>`
prints the whole change.

## The baseline

`scripts/mutation/baseline.txt` lists every survivor known on the order
path, one per line:

```text
<file> | <function> | <mutation> | <line as written> | <verdict>
```

No line number appears in the key, so moving code does not make an old
survivor look new; changing the line itself does. The verdict is one of:

- `untriaged`: not looked at yet.
- `equivalent: <why>`: the mutant behaves exactly like the original for
  every input the code can receive, so no test can kill it. The reason is
  one line.
- `not-run: <why>`: the tester reported it without running it, for a
  reason of its own (the entries recorded for gremlins' `case` lines, from
  before it could run them). It covers only that:
  if a later run does run the mutant and it lives, it is reported as new.

The first run's survivors were recorded on 2026-12-05: 643 in all. Go: 390
(9 equivalent, 252 not-run, 129 untriaged) out of 1,358 mutants. Python:
253 (3 equivalent, 250 untriaged) out of 2,107. Before the baseline was
recorded, 24 survivors that showed an untested check got a test that now
kills them, among them the session's New York date read on a machine whose
own zone is UTC, a stale order's date one weekday after its release, a
price band of exactly 1 and a zero reference price.

## What to do with a survivor

The weekly job opens one issue, titled "Mutation testing: new surviving
mutants on the order path", listing the new survivors; a later run with new
survivors adds a comment to it while it is open. Nothing pages you. For
each survivor:

1. **Read the line and the mutation.** Ask: if the code were written the
   mutated way, would an order, a refusal, a date or a quantity be wrong?
2. **If yes, it is an untested check.** Write the test first: a test that
   fails against the mutated code and passes against the real code (AGENTS.md
   rule 1). Run `make mutation` again and check that the survivor is gone.
   For a single Go package, you can rerun just that package from the
   repository root. This example checks Momentum. Make sure `TMPDIR`
   points to a writable directory outside the checkout.

   ```sh
   go tool gremlins unleash --silent --invert-logical \
     --invert-assignments=false --invert-bwassign=false \
     --remove-self-assignments=false --test-selection=false \
     --workers 4 --timeout-coefficient 50 --output "$TMPDIR/rerun.json" \
     --exclude-files 'backtest\.go$' --exclude-files 'history\.go$' \
     ./internal/targetweight/momentum
   ```

   For any other Go package in the table above, replace the package path
   and remove the line with both `--exclude-files` flags. Check the JSON
   report for a `KILLED` result for the mutant. Leave production code
   unchanged. If the test shows the real code is wrong, open a separate
   issue for the bug.
3. **If no input can tell the two apart, it is equivalent.** Add its line
   to the baseline with `equivalent:` and the one-line reason (for example:
   "only reached for unequal scores, so `>` and `>=` agree").
4. **If it cannot be dealt with now**, add it to the baseline as
   `untriaged`, so the next run does not report it again, and say so in
   the issue.

Close the issue when every survivor it lists is tested, marked equivalent
or recorded as untriaged. There is no score target yet: the order path's
untriaged survivors come first.

## What can go wrong, and what the program does then

Mutation testing is a check on the tests; nothing it does reaches the
engine, the adapter or the server, and nothing pages you.

| What you see | What the program does | What you do |
| --- | --- | --- |
| The weekly "Mutation testing" run fails before its report (a tester stopped, or mutmut's environment could not be installed) | Writes no report and opens no issue; the run's log says which step failed, and `mutmut.log` or `gremlins.log` in the artifact says why | Run `make mutation` on a checkout to see the same failure; a pin that no longer installs is bumped as `scripts/mutation/requirements.txt`'s header says |
| An issue "Mutation testing: new surviving mutants on the order path" | Lists the new survivors, links the run and its report | Triage each survivor as "What to do with a survivor" says |
| A survivor reported as new that you recorded before | The key changed: the line, its function or the mutation's column changed | Replace the old baseline line with the new one, keeping its verdict if it still holds |
| `make mutation` stops with "mutmut left N mutant(s) on the order path not checked" | mutmut has no result for those mutants: it ended without running them (stopped, or out of time), or pytest stopped on them ("check was interrupted by user", which includes a test file that fails to load). The report would show too few survivors, so no report is written and no issue is opened | Run `make mutation` again; if the same mutants stay unchecked, read `mutmut.log` for why |
| `make mutation` stops with "mutmut made no mutant for N listed pattern(s)" | A listed function was given a decorator mutmut skips, or is no longer there. No report is written and no issue is opened | Take the rule out of the decorated function, or remove the name from `RELAY_FUNCTIONS` (a whole file: from `PY_SOURCES` and `PY_MUTANTS`) and say why |
| `make mutation` stops with "mutmut reported N mutant(s) with a status this driver does not read" | mutmut printed a status that is none of `killed`, `survived`, `no tests`, `timeout`, `suspicious`, `skipped`, `segfault`, `not checked` or `check was interrupted by user` (a new mutmut, or a type checker configured, which gives "caught by type check"). Counted as killed, it could hide a survivor and report its baseline line as gone, so no report is written and no issue is opened | Read the status in `mutmut show <name>`; if it is a real result of the pinned mutmut, add it to the right list in `scripts/mutation/run.py` with its meaning |
| `make mutation` stops with "mutmut results holds a line this driver cannot read" | A non-blank line of `mutmut results` is not of the form `    <mutant>: <status>` (a mutant with no status, or a new mutmut printing something else). Skipped, its mutant would count as never made, so no report is written and no issue is opened | Read the quoted line; if the pinned mutmut really prints it, teach `parse_results` in `scripts/mutation/run.py` to read it |
| `make mutation` stops with "baseline line N" | The baseline has a line with no verdict or an unknown one | Fix that line: `untriaged`, `equivalent: <reason>` or `not-run: <reason>` |

## Where to look

- `scripts/mutation/run.py`: the driver, its targets and the report.
- `scripts/mutation/baseline.txt`: the known survivors and their verdicts.
- `scripts/mutation/requirements.txt`: mutmut and its dependencies, pinned.
- `.github/workflows/mutation.yml`: the weekly job.
