# Running a backtest (retired)

The Turtle backtest command (`cmd/backtest`), its run registry
(`internal/registry` and `runs/`) and its fixtures and golden journals are
retired (ADR 0029) and no longer in this tree. The git tag `turtle-final`
keeps all of them, with the full version of this guide. The fixtures and golden
journals there are the final ones. Three later fixes to the code (how the
journal's directory is resolved and flushed, and the strict JSON decoder) are
not in the tag: commit `49c7af62` on `main` is the last that changed it.

To read or rerun a backtest, check the tag out beside this repository:

```sh
git worktree add ../turtle-final turtle-final
cd ../turtle-final
go run ./cmd/backtest -verify cmd/backtest/testdata/journal.golden.jsonl
```

The guide there (`docs/running-a-backtest.md`) covers writing, verifying,
replaying and rerunning a journal, recording a run in the registry, the
declared Variants and the regime reports.

Boost and Momentum were not backtested with this command. Their research is in
`docs/research/` and `research/edge-search/`, and the check that the Go code
decides what those backtests decided is `docs/manual/parity.md`.
