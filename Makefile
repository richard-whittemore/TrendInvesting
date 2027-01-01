export GOTOOLCHAIN := local

# The coverage floor (docs/development.md, "What CI runs"): `:=`, so a plain COVERAGE_MIN variable in the environment,
# as ci.yml has, does not change it. One on make's command line does, for that run.
COVERAGE_MIN := 80.0
COVERAGE_PROFILE ?= coverage.out

.PHONY: adapter-test build check scenario-test coverage deploy-test demo-boost-dry-run deps engine fmt fmt-check golangci lint mutation mutation-test research-test staticcheck test vet vuln

# The build stamp: every envelope's strategy version carries it (ADR 0016),
# and cmd/engine refuses -mode dry-run, paper or live on an unstamped build
# ("dev"). scripts/build-stamp.sh prints `git describe --always --dirty`,
# with a dirty tree's own tree hash appended, and "dev" outside a git
# checkout, which those modes refuse. Expanded only by the targets that
# link a binary.
BUILD_STAMP ?= $(shell ./scripts/build-stamp.sh)
LDFLAGS = -X github.com/richard-whittemore/TrendInvesting/internal/buildinfo.Version=$(BUILD_STAMP)

build:
	go build -ldflags "$(LDFLAGS)" ./...

# The engine binary, stamped, at bin/ti-engine. deploy/build-engine.sh builds
# the server's copy through this target and names its own output in
# TI_ENGINE_BIN, which the shell expands, so make never reads the path.
engine:
	go build -ldflags "$(LDFLAGS)" -o "$${TI_ENGINE_BIN:-bin/ti-engine}" ./cmd/engine

# The one engine in dry-run over a synthetic SPY series, its decision log,
# and its durable log replayed byte for byte (scripts/demo-boost-dry-run.sh).
demo-boost-dry-run:
	./scripts/demo-boost-dry-run.sh

fmt:
	./scripts/fmt-check/gofmt.sh write

fmt-check:
	./scripts/fmt-check/gofmt.sh check

# fmt-check's own tests: a file gofmt cannot parse fails it, and a path with
# a space in it is checked (scripts/fmt-check).
.PHONY: fmt-check-test
fmt-check-test:
	./scripts/fmt-check/test-fmt-check.sh

# The per-package timeout is set here, not left at go test's default of 10
# minutes, so a package that slows down fails at a stated bound.
# cmd/engine's tests run in ENGINE_TEST_SHARDS processes at once beside the
# other packages, each listed test in exactly one, and the coverage profiles
# merged (docs/development.md, "Sharded Go tests"); one process took most of
# the timeout on CI's amd64 runner.
ENGINE_TEST_SHARDS ?= 5
GO_TEST_SHARDS = python3 scripts/go-test-shards/run.py --shards $(ENGINE_TEST_SHARDS) --shard-package ./cmd/engine --times scripts/go-test-shards/engine-times.json
test:
	$(GO_TEST_SHARDS) --profile $(COVERAGE_PROFILE) -- -race -timeout 20m -covermode=atomic

coverage: test
	go tool cover -func=$(COVERAGE_PROFILE) | tee coverage.txt
	COVERAGE_MIN=$(COVERAGE_MIN) ./scripts/check-coverage.sh $(COVERAGE_PROFILE)

# On amd64 CI each runner writes its own profile. Only the combined
# counters can be checked against the floor (docs/development.md, "What CI runs").
.PHONY: rest-test engine-shard-test coverage-merge
rest-test:
	$(GO_TEST_SHARDS) --select rest --profile rest.out -- -race -timeout 20m -covermode=atomic

engine-shard-test:
	$(GO_TEST_SHARDS) --select "$(SHARD)" --profile "engine-$(SHARD).out" -- -race -timeout 20m -covermode=atomic

coverage-merge:
	python3 scripts/go-test-shards/run.py --shards $(ENGINE_TEST_SHARDS) --merge "$$RUNNER_TEMP/profiles" --attempt "$$GITHUB_RUN_ATTEMPT" --profile $(COVERAGE_PROFILE)
	go tool cover -func=$(COVERAGE_PROFILE) | tee coverage.txt
	COVERAGE_MIN=$(COVERAGE_MIN) ./scripts/check-coverage.sh $(COVERAGE_PROFILE)

vet:
	go vet ./...

staticcheck:
	go tool staticcheck ./...

# Enforces the architectural and determinism rules from AGENTS.md
# (depguard, forbidigo) alongside the usual correctness linters.
golangci:
	go tool golangci-lint run ./...

# Source comments cite a rule, an ADR, a lesson or the manual, never a
# ticket or PR number or a code review (docs/development.md, "Source
# comment standard"): the checker's own tests, then every tracked source
# file.
.PHONY: comment-refs
comment-refs:
	cd scripts/comment-refs && python3 -m unittest test_comment_refs
	python3 scripts/comment-refs/comment_refs.py

# Check the generator and the manual's status table against its rows (AGENTS.md rule 8).
.PHONY: built-table
built-table:
	cd scripts/built-table && python3 -m unittest test_built_table
	python3 scripts/built-table/built_table.py --check

# The decision whether a merge to main gets a release tag, and the release
# workflow's check of the tag it runs on and its alert when it fails
# (docs/manual/server.md, "Tagging a release", "When a release fails").
.PHONY: release-tag-test
release-tag-test:
	cd scripts/release-tag && python3 -m unittest test_next_tag test_check_release_tag test_alert_failed_release

# The rule-surface append-only check's own tests (docs/development.md, "The
# decision corpus and the retired rule surfaces").
.PHONY: rule-surface-test
rule-surface-test:
	cd scripts && python3 -m unittest test_rule_surface_append_only

# The shadow replay the release and the nightly run on main make of the
# committed synthetic logs, and those workflows' replay steps
# (docs/manual/shadow-replay.md, "In the release and nightly on main").
.PHONY: shadow-replay-test
shadow-replay-test:
	./scripts/shadow-replay/test-replay-committed-logs.sh

# shellcheck, pinned and run as CI's shell lint runs it (scripts/shellcheck).
.PHONY: shellcheck shellcheck-test
shellcheck:
	./scripts/shellcheck/shellcheck.sh

# The shell lint's own tests (scripts/shellcheck).
shellcheck-test:
	./scripts/shellcheck/test-shellcheck.sh

lint: fmt-check fmt-check-test vet staticcheck golangci comment-refs built-table shellcheck shellcheck-test

# GOVULNDB, when set, is a local copy of Go's vulnerability database
# (file:///...), for a check with no network: the triage job's gate
# (docs/manual/alerts-and-dashboard.md, "Alerts analysed by Claude").
vuln:
	go tool govulncheck $(if $(GOVULNDB),-db $(GOVULNDB)) ./...

deps:
	go mod tidy -diff
	go mod verify

# The adapters' suites, standard-library Python only.
# The arm64 CI job, which does not run make check, runs this target itself,
# so it depends on research-test too, rather than skip the research rule
# cores on that job. make check does not run this target: it runs the same
# parts, with the market-data suite on its two-year fixture
# (marketdata-full-test).
# It also runs the IBKR adapter's suite (adapter/ibkr, ADR 0025), against a
# fake TWS API client: ibapi itself is not installed here. That suite
# includes the whole-day scenarios (scenario-test, below).
# It first lints the adapters' Python with the pinned ruff
# (docs/development.md, "Python lint").
# Each suite's modules run in processes of their own, several at once, and
# the run fails unless every discovered test ran (docs/development.md,
# "Parallel Python suites"). An --alone module asserts bounds of about a
# second or less on real elapsed time, so nothing runs beside it.
.PHONY: adapter-lint ibkr-test marketdata-test marketdata-full-test
adapter-test: research-test adapter-lint ibkr-test marketdata-test

adapter-lint:
	./scripts/ruff/test-ruff.sh
	./scripts/ruff/ruff.sh

ibkr-test:
	cd adapter/ibkr && python3 ../../scripts/parallel-tests/run.py -s tests --split test_ira --split test_rehearsal \
		--alone test_maintenance --alone test_real_client --alone test_shutdown

marketdata-test:
	cd adapter && python3 ../scripts/parallel-tests/run.py -s marketdata/tests -t . \
		--split test_memory --split test_memory.MomentumMemoryBudgetTest --alone test_bounded_read

# The market-data suite with the momentum memory-budget tests on their
# two-year fixture, as make check and CI's marketdata-amd64 job run it. It has
# a recipe of its own so that the fourteen-month run (go-arm64's) is not
# taken for it by ci-jobs-test.
marketdata-full-test: export TI_MOMENTUM_MEMORY_FULL = 1
marketdata-full-test:
	$(MAKE) marketdata-test

# The whole-day scenarios alone: the data job, the adapter's start command
# and the real engine (built once) on one clock, against the fake gateway
# (docs/manual/scenario-tests.md). adapter-test and check run them too.
scenario-test:
	cd adapter/ibkr && python3 -m unittest discover -s tests -p test_scenarios.py

# The research checks that stay in the build: research/edge-search, the
# search that produced Boost and Momentum. Its scripts that import
# AlgorithmImports cannot be imported outside QuantConnect's own
# environment, so every file under it is syntax-checked here with
# python3 -m compileall (a new script needs no list entry);
# its timing script is also run against a stand-in AlgorithmImports
# (research/edge-search/README.md).
# The Turtle, Sublime and futures research (research/history/) is kept as
# history and is not built or tested here, with one exception: the futures
# studies in research/edge-search/futures import research/history/futures-local
# (and, through it, qc-cloud-futures/rules.py), and test_followup runs them, so
# those files must keep importing (research/history/README.md). To run the
# rest of history, check out the tag turtle-final.
research-test:
	cd research/edge-search/timing && python3 -m unittest discover -s . -p "test_*.py"
	cd research/edge-search && python3 -m unittest test_followup test_parity_remaining test_parity_892_compare
	cd research/edge-search/tax && python3 -m unittest test_tax_drag test_custodial
	cd research/edge-search/universe && python3 -m unittest test_universe
	cd research/edge-search/portfolio && python3 -m unittest test_blend
	cd research/edge-search/sectors && python3 -m unittest test_sectors
	python3 -m compileall -q -f research/edge-search

# Shell and Python tests for the deploy rehearsal, the provisioner's architecture
# rules and the server's build (no Docker needed; test-build.sh
# cross-compiles for linux/amd64 and linux/arm64).
.PHONY: deploy-shards-check deploy-test-1 deploy-test-2 deploy-test-3 deploy-test-4 deploy-test-5 deploy-test-6 deploy-test-7 deploy-test-8 deploy-test-9
deploy-shards-check:
	cd scripts/ci-jobs && python3 -m unittest test_deploy_shards

deploy-test: deploy-test-1 deploy-test-2 deploy-test-3 deploy-test-4 deploy-test-5 deploy-test-6 deploy-test-7 deploy-test-8 deploy-test-9

deploy-test-1: deploy-shards-check
	./deploy/rehearsal/test-release.sh engine-snapshots

deploy-test-2: deploy-shards-check
	./deploy/rehearsal/test-release.sh maintenance

deploy-test-3: deploy-shards-check
	./deploy/rehearsal/test-platform.sh
	./deploy/rehearsal/test-build.sh
	./deploy/rehearsal/test-release-programs.sh
	./deploy/rehearsal/test-fetch-bounds.sh
	./deploy/rehearsal/test-maintenance.sh
	./deploy/rehearsal/test-pages.sh
	./deploy/rehearsal/test-boot-grace.sh
	./deploy/rehearsal/test-provision-arch.sh
	./deploy/rehearsal/test-installer-override.sh
	./deploy/rehearsal/test-provision-programs.sh
	./deploy/rehearsal/test-rehearse-cleanup.sh
	./deploy/rehearsal/test-engine-configs.sh
	./deploy/mac-mini/test-programs-lib.sh
	cd deploy/rehearsal && python3 -m unittest test_twsapi_archive test_github_standin test_feed_month test_roth test_memory test_network_watchdog test_ira_drills test_paper_start test_paper_diagnostic test_gate test_gateway_login test_unit_secrets test_auto_install test_massive_standin
	cd deploy/tailscale && python3 -m unittest test_policy
	./deploy/rehearsal/test-clock.sh
	./deploy/rehearsal/test-target.sh
	./deploy/mac-mini/test-refusals.sh
	./deploy/rehearsal/test-operator-user.sh
	./deploy/rehearsal/test-ibc-modes.sh
	./deploy/rehearsal/test-render-ibc-config.sh
	./deploy/rehearsal/test-gateway-guard.sh
	./deploy/rehearsal/test-adapter-venv.sh
	./deploy/rehearsal/test-release.sh verification

deploy-test-4: deploy-shards-check
	./deploy/rehearsal/test-release.sh rollback
	./deploy/rehearsal/test-release.sh confirm

deploy-test-5: deploy-shards-check
	./deploy/rehearsal/test-release.sh classes

deploy-test-6: deploy-shards-check
	./deploy/rehearsal/test-release.sh state

deploy-test-7: deploy-shards-check
	./deploy/rehearsal/test-release.sh durability-records

deploy-test-8: deploy-shards-check
	./deploy/rehearsal/test-release.sh engine-recovery

deploy-test-9: deploy-shards-check
	./deploy/rehearsal/test-release.sh durability-copies

# Mutation testing of the order path (docs/manual/mutation-testing.md):
# gremlins over the engine's order packages and mutmut over the adapter's
# sending, limit-check, relay and order-mapping files, both pinned
# (docs/dependency-policy.md, "Mutation testers"). Slow, so it is not part
# of check: the weekly workflow (.github/workflows/mutation.yml) runs it.
# Writes .mutation/report.md. MUTATION_PYTHON names a Python 3.12 for
# mutmut's environment; MUTATION_WORKERS the parallel mutants.
mutation:
	python3 scripts/mutation/run.py

# The mutation driver's own tests (its keys, baseline and line mapping).
mutation-test:
	cd scripts/mutation && python3 -m unittest test_run

# The isolated temporary folder's runner's own tests (scripts/isolated-tmp).
.PHONY: isolated-tmp-test
isolated-tmp-test:
	./scripts/isolated-tmp/test-isolated-tmp.sh

# The parallel suite runner's own tests (scripts/parallel-tests).
.PHONY: parallel-tests-test
parallel-tests-test:
	cd scripts/parallel-tests && python3 -m unittest test_run

# The sharded Go test runner's own tests (scripts/go-test-shards).
.PHONY: go-test-shards-test
go-test-shards-test:
	cd scripts/go-test-shards && python3 -m unittest test_run

# CI's gating jobs together run every check of check-run
# (docs/development.md, "What CI runs").
.PHONY: ci-jobs-test
ci-jobs-test:
	./scripts/ci-jobs/run.sh

# make check runs its checks (check-run) under its worktree's own temporary
# folder, /tmp/ti. and eight hex digits derived from the worktree's path,
# emptied when a run starts and when it ends and left in place
# (scripts/isolated-tmp/run.sh), so make check runs started at once in
# several worktrees share no temporary file or lock, a second run at once
# in one worktree is refused (a lock the kernel drops when the last process
# of the first has ended), and a later run there keeps go test's cached
# results (docs/development.md, "Local checks", which also lists the inputs
# that cache does not see).
.PHONY: check-run check-main check-main-ci check-setup check-common
check:
	./scripts/isolated-tmp/run.sh $(MAKE) check-run

# The momentum memory-budget tests (adapter/marketdata/tests/test_memory.py)
# run their two-year fixture under make check (TI_MOMENTUM_MEMORY_FULL=1, set
# on marketdata-full-test above and on check-run), so a local run checks
# the same bound CI does; a plain make adapter-test runs its fourteen-month
# fixture in about half the time. Those tests are single-threaded Python
# traced by tracemalloc, which makes them several times slower, and their time
# grows with every other run sharing the machine's cores.
# check-run is everything; CI runs its three parts in parallel
# (docs/development.md, "What CI runs").
check-run: export TI_MOMENTUM_MEMORY_FULL = 1
check-main: check-setup coverage check-common
check-main-ci: check-setup rest-test check-common
check-setup: deps lint
check-common: vuln build adapter-lint ibkr-test research-test mutation-test release-tag-test rule-surface-test shadow-replay-test isolated-tmp-test parallel-tests-test go-test-shards-test ci-jobs-test
check-run: check-main marketdata-full-test deploy-test
