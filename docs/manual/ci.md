# CI checks before a merge

On a ready pull request, look for a successful `go` on the latest head.
A draft's `go (draft)` cannot satisfy that requirement. Marking the draft
ready starts a new run. CodeQL's separate `Analyze (go)` check still applies.

## When a skipped job is expected

A docs-only pull request runs four jobs in the CI workflow.

| Job | What it checks |
|---|---|
| `go-amd64` | Runs `make check-main-ci`, including the manual and uncovered-branch audits (`manualaudit` and `coverageaudit`). |
| `workflow-and-shell-lint` | Checks the workflows and shell scripts. |
| `rule-surface-append-only` | Classifies the changed paths and checks that released rule surfaces are intact. |
| `go` | Requires those three jobs to pass and the full-set jobs it depends on to be skipped. |

The engine shards on both architectures, deploy shards, their summaries
(including the coverage floor), `marketdata-amd64` and `go-arm64` show as
skipped. Drafts use the same light set with the draft check name.

Each changed path must be under `docs/`, end in `.md` or have a filename
starting with `README`. Go, Python and shell source files, `Makefile`,
`go.mod` and workflow changes always require the full set on a ready pull
request. Both names of a moved file count. An empty or uncertain list
also triggers the full set. Every push to `main` runs the full set.

See [What CI runs](../development.md#what-ci-runs) for the full job list.

## What can go wrong, and what the program does then

| What you see | What the program does | What you do |
| --- | --- | --- |
| Only `go (draft)` is green | The merge gate still waits for `go`. | Mark the pull request ready and check the new run on the current head. |
| All jobs run for a documentation edit | CI runs the full set if it cannot confirm every path. | Check both sides of any rename and the changed-paths step in `rule-surface-append-only`. Let the full run finish. |
| `go` fails after a job skipped unexpectedly or a shard failed | The gate blocks the merge. A partial rerun may lack shards for the current attempt. | Inspect the failed job on the latest run. After fixing the cause, rerun **all jobs** so the summaries see a complete attempt. |
