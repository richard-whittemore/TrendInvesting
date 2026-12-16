#!/bin/bash
# Runs the one engine (cmd/engine, stamped by `make engine`) in dry-run over
# an invented SPY series, played by cmd/boost-demo as the adapter, and prints
# the decision log. Then it checks the durable log the way a restart reads it:
# a second engine resumes it (-resume replays every committed input through a
# fresh handler and requires each group to be reproduced record for record,
# ADR 0027) into a new log, and the two logs and the two journals must be
# identical byte for byte. A cleanly stopped run is never resumed (ADR 0027,
# amended 2026-12-15), so what is resumed is a copy of its log without the mark
# the stop left, the log a crash at that point leaves. Synthetic data only; nothing reaches a broker.
#
#   make demo-boost-dry-run
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repo"
config=deploy/etc/engines/boost.config
as_of=2025-01-02T21:00:00Z

make --no-print-directory engine
go build -o bin/boost-demo ./cmd/boost-demo

work=$(mktemp -d)
sockets=$(mktemp -d /tmp/ti-demo-XXXXXX)
engine_pid=
cleanup() {
  if test -n "$engine_pid"; then kill "$engine_pid" 2>/dev/null || true; fi
  rm -rf "$sockets"
}
trap cleanup EXIT

# start_engine NAME [ARGS...]: start the engine, wait until it listens.
start_engine() {
  local name=$1
  shift
  bin/ti-engine -mode dry-run -config "$config" -as-of "$as_of" -socket "$sockets/engine.sock" \
    -log "$work/$name.log" -out "$work/$name.journal" "$@" >"$work/$name.out" 2>&1 &
  engine_pid=$!
  for _ in $(seq 100); do
    if grep -q "listening on" "$work/$name.out"; then return 0; fi
    if ! kill -0 "$engine_pid" 2>/dev/null; then cat "$work/$name.out" >&2; exit 1; fi
    sleep 0.1
  done
  echo "demo: the engine did not start" >&2
  exit 1
}

# stop_engine NAME: stop the engine cleanly; on an unclean exit, report it
# with the engine's output before failing with its status.
stop_engine() {
  local name=$1 status=0
  kill -TERM "$engine_pid"
  wait "$engine_pid" || status=$?
  engine_pid=
  if test "$status" != 0; then
    echo "demo: the $name engine did not stop cleanly (status $status)" >&2
    cat "$work/$name.out" >&2
    return "$status"
  fi
}

echo "== decision log (engine build $(scripts/build-stamp.sh), dry-run, synthetic SPY)"
start_engine run
bin/boost-demo -socket "$sockets/engine.sock" -log "$work/run.log" -config "$config" -sessions 320
stop_engine run
cat "$work/run.out"

echo "== replay: resume the durable log into a new engine"
tail -n 1 "$work/run.log" | grep -q '^{"stopped":' || { echo "demo: the stopped run's log is not marked" >&2; exit 1; }
mkdir "$work/crashed"
sed '$d' "$work/run.log" >"$work/crashed/run.log"
start_engine crashed/replay -resume "$work/crashed/run.log"
stop_engine crashed/replay
cat "$work/crashed/replay.out"
cmp "$work/run.log" "$work/crashed/replay.log"
cmp "$work/run.journal" "$work/crashed/replay.journal"
released=$(grep -c '"type":"risk.order.released"' "$work/run.log" || true)
sending=$(grep -c '"send":true' "$work/run.log" || true)
held=$(grep -c '"send":false' "$work/run.log" || true)
test "$held" = "$released"
echo "replayed byte for byte: $(wc -c <"$work/run.log" | tr -d ' ') bytes of durable log, $released released orders, $sending marked to send"
test "$sending" = 0
echo "files: $work"
