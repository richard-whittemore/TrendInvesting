#!/bin/sh
# The adapter lint's own test: ruff.sh fails on a deliberate violation (an
# unused import, Pyflakes F401) and passes once it is removed.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

printf 'import os\n\nX = 1\n' > "$work/bad.py"
printf 'X = 1\n' > "$work/good.py"

if "$here/ruff.sh" "$work/bad.py" > "$work/out" 2>&1; then
  echo "test-ruff: an unused import passed the adapter lint" >&2
  cat "$work/out" >&2
  exit 1
fi
grep -q F401 "$work/out" || { echo "test-ruff: no F401 in the output" >&2; cat "$work/out" >&2; exit 1; }

"$here/ruff.sh" "$work/good.py" > "$work/out" 2>&1 || {
  echo "test-ruff: a clean file failed the adapter lint" >&2
  cat "$work/out" >&2
  exit 1
}
echo "test-ruff: ok"
