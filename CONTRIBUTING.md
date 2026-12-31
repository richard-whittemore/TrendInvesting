# Contributing

## Toolchain

Use the exact Go version declared in `.go-version` and `go.mod`. The build sets `GOTOOLCHAIN=local` so Go does not silently download or select a different toolchain.

Before pushing, run the tests for what you changed and:

```sh
make lint
```

A merge requires a green `go` (`AGENTS.md`, rule 2). A draft runs
`make check-main-ci` in `go-amd64`, workflow and shell lint, and
`rule-surface-append-only`. Its summary is `go (draft)`. Marking it ready
starts a new run. Every ready pull request adds all seven deploy shards
and `deploy-amd64`, including [docs-only changes](docs/manual/ci.md).
Drafts and docs-only runs skip the engine tests, coverage floor, arm64
and market-data jobs. Other ready pull requests and pushes to `main`
run the full `make check` across CI jobs and the arm64 suites
([What CI runs](docs/development.md#what-ci-runs)).

You can run `make check` locally too. It verifies module integrity, formatting, `go vet`, Staticcheck, golangci-lint, the source-comment standard (no ticket or PR numbers in comments), race-enabled tests, the coverage threshold, known vulnerabilities, compilation, ruff over the adapters' Python, shellcheck over every tracked shell script, and the Python suites. The first run downloads the pinned Ruff linter and ruamel.yaml workflow parser into `~/.cache/trendinvesting/` (`docs/development.md`, "Python lint" and "Retried downloads").

## Changes

- Link each change to its GitHub issue: the PR title begins with the identifier (`#N: <title>`) and the body includes `Closes #N`. See `docs/agents/issue-tracker.md`.
- Keep methodology claims separate from experimental rules.
- Add tests for successful behavior, rejected inputs, and safety invariants.
- Document replay, audit, schema, and configuration effects.
- Do not add live-trading behavior before the corresponding readiness gates pass.

See `docs/dependency-policy.md` before adding or upgrading a dependency.
