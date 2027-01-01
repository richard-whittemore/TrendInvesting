# CI checks before a merge

On a ready pull request, look for a successful `go` on the latest head.
A draft's `go (draft)` cannot satisfy that requirement. Marking the draft
ready starts a new run. CodeQL's separate `Analyze (go)` check still applies.

## When a skipped job is expected

A ready pull request runs the full suite for any change under
`docs/manual/` or `docs/runbooks/`, including a new chapter or an image.
The same applies to any filename starting with `README` at any depth.
Engine tests check replay references and runbook messages. Adapter tests
also run commands from the IBKR manual.

Five other files that Go code or tests read or cite require the full suite.
They are `AGENTS.md`, `CONTEXT.md`, `docs/development.md`,
`docs/live-trading/plan.md` and `docs/research/golden-cases-2026-10.md`.

A change to another Markdown file, such as a new ADR or research note,
can qualify as docs-only. A ready docs-only pull request runs 14 jobs.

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
The documentation audits still run in `go-amd64`, including the margin
alarm test that walks all of `docs/`. A draft also skips deploy. It runs
the first three checks and `go (draft)`.

Outside the excluded paths, Markdown (`.md`) qualifies anywhere. Images
(`.png`, `.jpg`, `.svg`) qualify only under `docs/`. Each file must be
regular and non-executable on each side where it exists. CI reads both
versions of Markdown files where present. An unreadable version, invalid
UTF-8 or a NUL byte requires the full suite.

CI also excludes `cmd/`, `internal/`, `adapter/`, `.github/workflows/`,
any `testdata/` directory and everything under `deploy/etc/engines/`.
It reserves the top-level names `arm64-manifests`, `engine-*.json`,
`engine-*.out`, `coverage.out` and `coverage.txt` for CI outputs.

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
| All jobs run for a documentation edit | CI runs the full set for excluded paths or an uncertain diff. | Check both sides of any rename and the changed-paths step in `rule-surface-append-only`. Let the full run finish. |
| `go` fails after a job skipped unexpectedly or a shard failed | The gate blocks the merge. A partial rerun may lack shards for the current attempt. | Inspect the failed job on the latest run. After fixing the cause, rerun **all jobs** so the summaries see a complete attempt. |
| An engine shard's tests pass, but the job warns or fails on time | Over 10 minutes, the shard warns and stays green. Over 12 minutes, it fails, writes no coverage profile or manifest, and the gate blocks the merge. | A warning alone needs no rerun. If the PR added test time to the slow shard, rebalance `engine-times.json` or split the slow test ([Sharded Go tests](../development.md#sharded-go-tests)). Pushing the fix starts a new run. If the shard exceeded 12 minutes and the PR added no test time, open an issue labelled `flaky` with the run link and rerun **all jobs**. |
