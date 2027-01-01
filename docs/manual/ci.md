# CI checks before a merge

On a ready pull request, look for a successful `go` on the latest head.
A draft's `go (draft)` cannot satisfy that requirement. Marking the draft
ready starts a new run. CodeQL's separate `Analyze (go)` check still applies.

## When a skipped job is expected

A ready docs-only pull request runs 14 jobs in the CI workflow. The deploy
tests check instructions in the README and runbooks, including the Gateway
and remote-access safeguards.

| Job | What it checks |
|---|---|
| `go-amd64` | Runs `make check-main-ci`, including the manual and uncovered-branch audits (`manualaudit` and `coverageaudit`). |
| `workflow-and-shell-lint` | Checks the workflows and shell scripts. |
| `rule-surface-append-only` | Classifies the changed paths and checks that released rule surfaces are intact. |
| Nine `deploy-amd64-shard` jobs | Run the complete deploy test suite. |
| `deploy-amd64` | Requires all nine shards to pass in this attempt. |
| `go` | Requires the first three checks and `deploy-amd64` to pass and its remaining dependencies to be skipped. |

The engine shards on both architectures, their summaries (including the
coverage floor), `marketdata-amd64` and `go-arm64` show as skipped.
Some tests in `go-arm64` read the manual, runbooks, glossary and development
guide. CI skips that second run on docs-only changes because `go-amd64`
still runs the documentation audits. CI checks that the margin alarm
test still contains its directory walk. Outside the engine, CI checks
the amd64 build for files that match its documentation and directory
patterns, along with the test files in those packages. It also checks for test filters
and overrides of the shard command. Review changes to computed paths
and helper calls separately. The file list alone cannot show whether a
test reaches a particular read. A draft also skips deploy.
It runs the first three checks and `go (draft)`.

Markdown (`.md`) qualifies, as do images (`.png`, `.jpg`, `.svg`) under
`docs/`. A filename starting with `README` must be exactly `README.md`
or, outside `docs/`, exactly `README`. Each file must be a regular,
non-executable file on each side of the change where it exists.
CI reads both the old and new versions of Markdown files and extensionless
`README` files where present. An unreadable version, invalid UTF-8 or a
NUL byte requires the full suite on a ready pull request.
The classifier excludes `cmd/`, `internal/`, `adapter/`, `.github/workflows/`
and any `testdata/` directory. It reserves the top-level names
`arm64-manifests`, `engine-*.json`, `engine-*.out`, `coverage.out` and
`coverage.txt` for CI outputs. It also excludes the
[engine](engine.md), [Momentum](momentum.md) and [shadow replay](shadow-replay.md)
chapters that engine tests read, plus three runbooks whose paths the tests
quote (`durable-log.md`, `first-dry-run-day.md` and `first-paper-order.md`).
It excludes everything under `deploy/etc/engines/`, because an engine test
reads the configuration templates it finds there. It excludes the
[IBKR adapter](ibkr-adapter.md) chapter, because adapter tests run shell
commands printed in it.

CI checks the list of excluded chapters and runbooks against engine
source and replay declarations. An `unresolved documentation` failure
means the check could not verify a path. When adding a read under `docs/`,
keep the path in one string and pass it directly to `os.ReadFile` or
`os.Open`. The inventory refuses standalone Markdown paths outside
`docs/`, such as `../../CONTEXT.md`. An `unexpected directory access`
failure means an engine directory operation, helper use or checked
directory assignment needs review against the docs-only exclusions.
Keep heading anchors in replay declarations. A `#` in a filesystem
path is part of the filename, so the inventory rejects it in recognized
documentation paths.

CI checks both the pull request's changes since the branches diverged and
the changes the merge would make to the base branch. Both names of a moved
file count. A rename or permission change on the base branch can therefore
trigger full CI even if the original edit was prose only. A ready pull
request runs the full suite if either list is empty or uncertain, any file
fails these rules, or CI cannot verify the checked-out merge commit and
its two parents against the event. Every push to `main` runs the full suite.

For workflow changes, review the workflow diff itself. The pull request
runs its own workflow, including the steps that select and check jobs.

See [What CI runs](../development.md#what-ci-runs) for the full job list.

## What can go wrong, and what the program does then

| What you see | What the program does | What you do |
| --- | --- | --- |
| Only `go (draft)` is green | The merge gate still waits for `go`. | Mark the pull request ready and check the new run on the current head. |
| All jobs run for a documentation edit | CI runs the full set if it cannot confirm every path. | Check both sides of any rename and the changed-paths step in `rule-surface-append-only`. Let the full run finish. |
| `go` fails after a job skipped unexpectedly or a shard failed | The gate blocks the merge. A partial rerun may lack shards for the current attempt. | Inspect the failed job on the latest run. After fixing the cause, rerun **all jobs** so the summaries see a complete attempt. |
| An engine shard's tests pass, but the job warns or fails on time | Over 12 minutes, the shard warns and stays green. Over 14 minutes, it fails, writes no coverage profile or manifest, and the gate blocks the merge. | Check whether the PR added test time to the slow shard. If so, rebalance `engine-times.json` or split the slow test ([Sharded Go tests](../development.md#sharded-go-tests)). A warning alone needs no rerun. If the shard exceeded 14 minutes and the PR added no test time, open an issue labelled `flaky` with the run link. Rerun **all jobs** whenever the shard fails for exceeding 14 minutes. |
