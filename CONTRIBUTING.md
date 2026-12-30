# Contributing

## Toolchain

Use the exact Go version declared in `.go-version` and `go.mod`. The build sets `GOTOOLCHAIN=local` so Go does not silently download or select a different toolchain.

Before pushing, run the tests for what you changed and:

```sh
make lint
```

CI runs the complete gate, `make check`, on every push to a pull request that is not a draft, and nothing merges until it is green (`AGENTS.md`, rule 2). A draft runs `make check-main-ci` in `go-amd64`, workflow and shell lint, and `rule-surface-append-only`. It skips the engine tests and coverage floor. Marking it ready starts the full set, including four `go-amd64-engine-shard` jobs and `go-amd64-coverage`, which checks the combined profile (`docs/development.md`, "What CI runs").

You can run `make check` locally too. It verifies module integrity, formatting, `go vet`, Staticcheck, golangci-lint, the source-comment standard (no ticket or PR numbers in comments), race-enabled tests, the coverage threshold, known vulnerabilities, compilation, ruff over the adapters' Python, shellcheck over every tracked shell script, and the Python suites. The first run downloads the pinned Ruff linter and ruamel.yaml workflow parser into `~/.cache/trendinvesting/` (`docs/development.md`, "Python lint" and "Retried downloads").

## Changes

- Link each change to its GitHub issue: the PR title begins with the identifier (`#N: <title>`) and the body includes `Closes #N`. See `docs/agents/issue-tracker.md`.
- Keep methodology claims separate from experimental rules.
- Add tests for successful behavior, rejected inputs, and safety invariants.
- Document replay, audit, schema, and configuration effects.
- Do not add live-trading behavior before the corresponding readiness gates pass.

See `docs/dependency-policy.md` before adding or upgrading a dependency.
