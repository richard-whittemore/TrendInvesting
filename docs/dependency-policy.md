# Dependency policy

Dependencies increase reproducibility, security, licensing, and operational risk. Prefer the Go standard library when it provides a clear and maintainable solution.

## Runtime dependencies

A new runtime dependency requires a pull-request rationale covering:

- the capability it provides and alternatives considered;
- maintenance activity and release stability;
- license compatibility;
- transitive dependency impact;
- security history and data-access implications; and
- how it affects deterministic replay or production failure modes.

Not every runtime dependency is a Go module. Pinned non-Go runtime dependencies, each fixed by version and SHA-256 in `deploy/versions.env` and verified before use:

- **protobuf 5.29.5** (Python, the pure-Python wheel from PyPI, BSD-3-Clause), imported by IBKR's `ibapi` 10.51.01, which the IBKR adapter uses (ADR 0025). Alternatives considered: Ubuntu 24.04's packaged protobuf 3.21.12 (does not work with `ibapi`); the compiled wheels (one per machine type, no behavioural difference the adapter needs); vendoring `ibapi`'s protobuf stubs (they still import `google.protobuf`). It runs only inside the adapter's own virtual environment, offline-installed by `provision.sh twsapi`, with no transitive dependencies, which records the install only after checking that the venv's protobuf is the pinned version and resolves under the venv (not from a system package that shadows it); the adapter refuses to start on any other version. It parses IBKR's messages and touches no strategy, risk or replay path. Maintenance and stability: the 5.x line is supported by the protobuf project with regular patch releases, and 5.29.5 is a security release of that line; the pin moves only by the runbook's version-bump procedure. Security and data: protobuf has had parser denial-of-service fixes in recent releases, and this package parses untrusted bytes from IB Gateway, only inside the adapter process; a parser defect would therefore be a failure of the live path, which the exact-version pin and the adapter's start-up refusal bound. **Proposed to the owner on 2026-10-20; it is a proposal until the owner ratifies it.**

Commit `go.mod` and `go.sum`. Do not use an unreviewed `replace` or `exclude` directive. A long-lived fork or replacement requires an architecture decision record.

## Development tools

Go-based tools must be tracked with `tool` directives for the Go version this module currently declares and invoked with `go tool`. Pin released, compatible versions; do not install `@latest` in CI. The tools are:

- Staticcheck (pinned to v0.8.2, which requires `go 1.26.0`, under the current floor; it is `honnef.co/go/tools` in `go.mod`, run through the `tool` directive by `make staticcheck`) for repeatable linting;
- `govulncheck` (pinned to v1.11.0, which requires `go 1.26.0`, under the current floor) for reachable known-vulnerability analysis; and
- golangci-lint (**pinned to v2.16.0**) for correctness linting and for mechanically enforcing the architectural and determinism rules in `AGENTS.md` — see `.golangci.yml`.

> **Do not upgrade golangci-lint without checking its Go requirement.** Every release states, in its own `go.mod`, the minimum Go version it needs; check that file (`go mod download` the candidate version and read its `go` directive) before bumping the pin, not the release notes alone. `go get` a newer golangci-lint pulls its own dependency versions along with it under minimum version selection — including a newer `honnef.co/go/tools` (the same module that backs the separate Staticcheck pin above) — so a routine bump can still change what a `go tool` command sees, even when this policy's own Staticcheck pin line is untouched.
>
> **History:** v2.8.0 was the newest release compatible with Go 1.24 (`go 1.24.0`). v2.10.0 onward requires `go >= 1.25`; v2.13 requires `go >= 1.26`. `os.ReadDir`, `os.DirFS`, and `fs.ReadDir` were reachable-vulnerable on 1.24.4 (GO-2026-4602, fixed in 1.25.8), which forced the floor to Go 1.27.1 and, with it, golangci-lint to v2.14.0 (`go 1.26.0`, the newest v2 release at the time and comfortably under the new floor). `.go-version`, `go.mod`'s `go` directive, and the installed toolchain moved together, as this policy requires; `GOTOOLCHAIN=local` was unaffected — it still refuses any toolchain the machine does not already have, it now just refuses anything short of 1.27.1. The floor then moved to Go 1.27.2 when the reporter and dashboard made `net/http` reachable and govulncheck found GO-2026-6617 (an HTTP/2 HPACK encoder race, fixed in 1.27.2); `.go-version` and `go.mod` moved with it. It moved again to Go 1.27.3 when govulncheck found GO-2026-6809 (a `crypto/x509` flaw in 1.27.2, fixed in 1.27.3), again with `.go-version` and `go.mod` together. It moved to Go 1.27.4 when govulncheck found GO-2026-6859 (an HTTP/1 server crash from a `MaxBytesReader` header race in `net/http`, fixed in 1.27.4), `.go-version` and `go.mod` together again. It moved to Go 1.27.5 when govulncheck found GO-2026-7038, GO-2026-7049, GO-2026-7051 and GO-2026-7052 (standard-library flaws, `net/http` and its HTTP/2 implementation among them, all fixed in 1.27.5), with `.go-version` and `go.mod` together. golangci-lint then moved to v2.16.0 (its own `go.mod` says `go 1.26.0`, under the floor; the `honnef.co/go/tools` version it asks for was already selected, so the Staticcheck pin did not move). Its newer errcheck, gosec and predeclared checks raised new issues (six discarded error receives, one chmod, and loop variables named `min`), cleared in the same change.

### Pinned linter binaries, not `tool` directives

`actionlint` (workflow linting) and `shellcheck` (shell-script linting) run in CI's `workflow-and-shell-lint` job, as release binaries pinned by version **and** SHA-256 in `.github/workflows/ci.yml` (shellcheck's pin is in the workflow-level `env`, set once). The job fails if a download doesn't match its checksum. `actionlint` runs only in CI. `shellcheck` also runs locally in `make lint` (and so `make check`) through `scripts/shellcheck/shellcheck.sh`, which reads the version from `SHELLCHECK_VERSION` in that workflow and fails unless the installed shellcheck is that version. Locally only the version is checked; the SHA-256 is checked only in CI (`docs/development.md`, "Shell lint"). CI's `go-amd64` job installs the same checksum-verified shellcheck before running `make check-main-ci`, even on drafts. Drafts skip the separate engine shards and coverage floor. So every contributor and agent machine needs shellcheck at the pinned version, and none needs actionlint.

- **shellcheck v0.11.0** is a Haskell binary with no Go module, so a `tool` directive isn't possible. Its release publishes no checksum file, so the pinned SHA-256 was computed from the release asset when it was pinned. Re-derive it the same way on a bump.
- **actionlint v1.7.12** is written in Go, but it can't be a `tool` directive here. It needs `go.yaml.in/yaml/v4 v4.0.0-rc.3`, and golangci-lint's dependencies select rc.6, whose API removed types actionlint uses. A shared module graph resolves to one version, and actionlint then fails to compile. Pin its SHA-256 from the release's `actionlint_<version>_checksums.txt`.

Dependabot doesn't see these pins. Bump them by hand, re-deriving both checksums.

### Mutation testers

`make mutation` (`scripts/mutation/run.py`, [mutation testing](manual/mutation-testing.md)) runs two free mutation testers over the order path, weekly in CI and never in `make check`. Neither is a runtime dependency: nothing they install reaches the engine, the adapter or the server.

- **gremlins v0.10.2** (Go, Apache-2.0) is a `tool` directive like the linters above, run with `go tool gremlins`, so `go.sum` checksums it and its dependencies. The alternative considered was go-mutesting (avito-tech's fork; also maintained, v2.3.1 of 2025-12-26). gremlins was chosen because it targets one package at a time and runs that package's tests, skips code those tests never reach and reports it as "not covered" instead of spending a test run on it, and writes a JSON report with each mutant's file, line, column and kind, which the driver reads as it is. It is maintained: releases v0.7.0 to v0.10.2 followed v0.6.0. v0.10.2 is pinned (raised from v0.9.2; its own `go.mod` is unchanged, so the module graph is the same). The three mutant kinds it turns on by default that the baseline was not recorded with are turned off in the driver until the baseline is refreshed with them, and so is the per-mutant test selection that v0.10.0 turned on by default ([mutation testing](manual/mutation-testing.md), "Reading the report"). Its dependencies share this module's graph: under minimum version selection it raises `github.com/spf13/viper` (v1.12.0 → v1.21.0), `github.com/spf13/cast` and `github.com/subosito/gotenv`, which golangci-lint also links; golangci-lint (v2.14.0 when gremlins was pinned, v2.16.0 now) builds and reports the same result with them. The same graph, unchanged from v0.9.2, also raises `github.com/bluekeyes/go-gitdiff`, `github.com/mattn/go-isatty` and `golang.org/x/text`, and adds `github.com/aymanbagabas/go-udiff`. It moves `github.com/hectane/go-acl`, which only gremlins' own tests import, to v1.0.0 (`go.sum` alone).
- **mutmut 3.8.1** (Python, BSD-3-Clause) is installed into its own virtual environment under `.mutation/` from `scripts/mutation/requirements.txt`, which pins it and every package it needs (pytest, libcst, textual and the rest) by version and SHA-256, for Python 3.12, resolved with `uv pip compile --exclude-newer` two weeks before the pin; pip installs with `--require-hashes --only-binary :all: --no-deps`, so a mismatched or unlisted download stops it. Chosen over cosmic-ray: mutmut runs, for each mutant, only the tests that reach the mutated function (it records which tests call which function first), which keeps the adapter's ten-minute suite affordable per mutant; cosmic-ray runs one whole test command per mutant, and brings aiohttp, SQLAlchemy and GitPython with it. 3.8.1 (2026-10-28) is pinned rather than the newer 3.9.0 and 3.10.0, released within two weeks of the pin. It runs pytest over the adapter's unittest suites unchanged.

Dependabot doesn't see the mutmut pins; bump them by hand with the command in the requirements file's header.

### Ruff

**ruff 0.17.6** (Python's linter, a self-contained Rust binary in a wheel, MIT) lints the adapters' Python in `make adapter-test` (`docs/development.md`, "Python lint"). It is a development tool, not a runtime dependency: nothing it installs reaches the engine, the adapters or the server. `scripts/ruff/requirements.txt` pins it by version and by the SHA-256 of each wheel a contributor or CI machine needs (macOS arm64 and x86_64, Linux x86_64 and aarch64), copied from PyPI's published digests; `scripts/ruff/ruff.sh` installs it with pip `--require-hashes --only-binary :all: --no-deps` (ruff has no dependencies), so an unlisted or mismatched download stops the install, and refuses a binary whose `--version` is not the pin. 0.17.6 was released on 2026-11-19, the newest release at least two weeks old when pinned on 2026-12-05. Alternatives considered: flake8 with pyflakes (three packages to pin for the same `F` and `E` checks) and pyflakes alone (no `E7`/`E9`).

Dependabot doesn't see this pin. Bump it by hand: choose a release at least two weeks old, copy the four wheels' SHA-256 from `https://pypi.org/pypi/ruff/<version>/json`, and change the version in the file; the cache key follows the file, so the new pin installs on the next run.

### ruamel.yaml

**ruamel.yaml 0.19.1** (MIT, released 2026-01-02) reads workflows in
`make ci-jobs-test` ([Retried downloads](development.md#retried-downloads)).
It is a development tool. Nothing it installs reaches the engine, adapters
or server. Its pure Python safe loader reads YAML 1.2, so `on:` stays a
string as it does in GitHub Actions. PyYAML uses YAML 1.1 resolution,
which turns `on:` into `True`, and ships compiled wheels per platform.
Four attempts to repair the line scanner still left cases where text
inside a value could pass for a job or step.

`scripts/ci-jobs/requirements.txt` pins the version and PyPI SHA-256 of the
single pure Python wheel. It requires Python 3.9 or later and no other
packages. On first use `scripts/ci-jobs/run.sh` caches the wheel under
`~/.cache/trendinvesting/` by default. Set `TI_TOOLS_CACHE` to move it.
Every run checks the cached bytes against the pinned SHA-256 with Python's
`hashlib`. A missing wheel in an existing entry or a hash mismatch stops
the run. The runner installs a copy of the checked bytes with
`pip install --no-index` into a fresh private directory named for the
version and wheel hash. Both download and install use
`--require-hashes --only-binary :all: --no-deps`. Only the fresh install
goes on `PYTHONPATH`. The runner and test module both require the pinned
version. The runner removes the install on exit.

Dependabot doesn't see this pin. To bump it by hand, choose a release
at least two weeks old, check that the pure Python wheel still has no
required dependencies, and copy its SHA-256 from
`https://pypi.org/pypi/ruamel.yaml/<version>/json`. Update the version,
hash and source note in the requirements file and run `make ci-jobs-test`.
The cache key includes the file checksum, so the next run installs the new pin.

## GitHub Actions

Third-party Actions must use immutable commit SHAs with the release version recorded in a comment. Grant the workflow only the permissions it needs.

## Updating dependencies

Dependabot checks Go modules and GitHub Actions weekly. Every update must pass `make check`. Major upgrades require explicit review of behavior and migration notes; security updates receive priority but may not bypass tests.

Before merging a dependency change, run:

```sh
go mod tidy -diff
go mod verify
go tool govulncheck ./...
```

Known reachable vulnerabilities block merging unless a time-bounded exception documents exposure, compensating controls, and removal criteria.
