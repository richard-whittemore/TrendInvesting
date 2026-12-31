# TrendInvesting — agent instructions

A trading platform that runs declared strategies on US equities through IBKR. Two strategies are live, both target-weight (ADR 0026): **Boost** (SPY, in the joint account, on paper) and **Momentum** (the Traditional IRA, on paper). Each plugs into the engine through one strategy interface (ADR 0029). Go owns strategy, risk, and replay; the IBKR adapter owns live market data and brokerage (ADR 0025); a thin Python adapter joins it to Go. Turtle, Sublime and the LEAN backtest path are retired to history (ADR 0029, the `turtle-final` tag).

**This system will trade real money.** Correctness and auditability outrank speed and cleverness in every trade-off.

## Non-negotiables

1. **TDD.** Write the failing test first, then the code (red–green–refactor). Golden scenarios come from primary sources — transcribe them, don't invent them.
2. **The required checks must pass before any merge.** On ready pull requests except docs-only changes, and on pushes to `main`, CI splits the full `make check` across amd64 jobs (format, vet, staticcheck, race-enabled tests, coverage floor, `govulncheck`, build, and the adapters' Python suites via `make adapter-test`), and runs the Go and adapter suites on arm64. Drafts run the light set, including `make check-main-ci` in `go-amd64`. Ready docs-only pull requests also run all seven deploy shards and `deploy-amd64`. Both skip the engine tests, coverage floor, arm64 and market-data jobs (`docs/development.md`, "What CI runs"). A PR merges only when the `go` job is green (on a draft the job is named `go (draft)` and cannot satisfy it). A docs-only `go` requires the light checks and `deploy-amd64` to pass and the remaining full-suite dependencies to skip. On a full run it requires `go-amd64`, all five `go-amd64-engine-shard` jobs, `go-amd64-coverage`, `go-arm64`, `go-arm64-engine` (which requires all five `go-arm64-engine-shard` jobs), `marketdata-amd64`, `deploy-amd64`, `workflow-and-shell-lint` and `rule-surface-append-only` to succeed (`rule-surface-append-only` is skipped on a push to `main`). Before pushing, run the tests for what you changed and `make lint`. A full local `make check` is optional; use it for a change you can't otherwise verify. CI does not run the deploy rehearsal, and neither does `make check`: for a change to provisioning or the rehearsal, run `deploy/rehearse.sh` (it needs Docker) before the merge (owner decision 2026-12-15).
3. **Cite the source of every strategy rule.** A live strategy's rules are in its ADR and its manual chapters: ADR 0026 for Boost and Momentum, with `docs/manual/boost.md`, `docs/manual/momentum.md`, `docs/manual/momentum-universe.md`, `docs/manual/glide-path.md`, and `docs/manual/momentum-minimum-lot.md` for replaying recorded logs of the retired D7-L only (ADR 0026, "Note (2026-12-23): D7-L is retired"). The research they were backtested in is `docs/research/` and `research/edge-search/`. Never restate a rule from memory. An implementation cannot change a rule — that is a specification change; stop and say so. Source comments follow `docs/development.md`'s comment standard: what it does, the rule and its citation, any invariant — never a ticket number, PR number, or review round.
4. **Keep strategies separate.** Each strategy is its own module behind the strategy interface (ADR 0029). Two strategies share no rule and no state, and are never silently blended. A changed rule is a new rules version of its own strategy, decided in its ADR.
5. **No live-order behaviour** before the paper-trading and limited-live gates. Determinism, replay, and fail-closed states come first.
6. **Preserve evidence.** Never rewrite or delete a recorded configuration, result or its evidence, failed ones included. Evidence of retired work is kept in history — the `turtle-final` tag, the retired ADRs and the research history — and need not stay on the build path.
7. **Domain packages stay pure** — no LEAN, database, or transport imports in `internal/`; `cmd/` is composition only.
8. **Keep the README and the manual current.** Every PR that changes something the README states — what each account runs and where it stands, how the system is built, what runs on the server, the quick start — updates `README.md` in the same PR. Every PR that changes behaviour updates its `docs/manual/` chapter, and the manual's "Built today and not built yet" table when a piece is finished or its status changes: edit that piece's row file under `docs/manual/built/` and regenerate the table (`docs/development.md`), never the table by hand. A PR that needs neither says so in its Evidence. A status change made on the server with no code change (a paper switch, a first order) gets a docs PR of its own.

Rule 7 and the determinism requirement are enforced mechanically by `make lint` (`depguard` and `forbidigo` in `.golangci.yml`), not just by review; rule 4 is enforced by review; rule 8 by the pull-request template's checkbox and review. If a lint rule blocks you, the answer is almost never to add a `//nolint` — say why the rule is wrong instead.

## Working a ticket

Tickets are self-sufficient and are **living records**. Update the Work log as you go (what you did, how, how you tested it), edit Findings in place, and record any concern you discover. Close only when the acceptance criteria are met, testing evidence is recorded, durable findings are committed, and every concern is filed as its own issue. Full standard: `docs/agents/issue-tracker.md`.

## Orchestration

Planning, specs, ADRs, tickets, and reviews are done by the orchestrating session. Implementation is delegated by the ticket's `tier/*` label. Independent frontier tickets are worked **in parallel**, each in its own git worktree, and land as separate PRs.

This workspace runs inside **Herdr** (`herdr --skill` prints its CLI guide) — used for long-running agents that should be visible, and for cross-vendor work in the Codex pane.

## Agent skills

### Issue tracker

GitHub Issues in `richard-whittemore/TrendInvesting`, accessed with the `gh` CLI (installed and logged in on the Mac mini) or the GitHub MCP. See `docs/agents/issue-tracker.md`.

### Triage labels

The five canonical roles, unchanged (`needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`). See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `CONTEXT.md` at the root, ADRs in `docs/adr/`. See `docs/agents/domain.md`.

## Further reading

- `docs/architecture.md` — the adapter ↔ Go boundary and safety invariants (its LEAN parts are retired, ADR 0029)
- `docs/manual/` — the owner's manual: what each live piece does, and what to do when it goes wrong
- `docs/development.md` — engineering principles, package boundaries, source comment standard, PR expectations
- `docs/running-a-backtest.md` — where the retired Turtle backtest command is kept and how to run it there (ADR 0029)
- `docs/dependency-policy.md` — when a runtime dependency is acceptable
- `docs/methodology/` — the Turtle and Sublime source analysis, plan and backlog review (retired, ADR 0029). Third-party source material (the recording, its transcript, vendor PDFs) is deliberately **not** in this repository; the analysis names where it lives.
- `CONTRIBUTING.md` — toolchain and local workflow
