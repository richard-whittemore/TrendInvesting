#!/bin/sh
# Run the workflow checks with the pinned parser (docs/dependency-policy.md, "ruamel.yaml").
set -eu

here=$(cd "$(dirname "$0")" && pwd)
requirements="$here/requirements.txt"
version=$(sed -n 's/^ruamel\.yaml==\([0-9.]*\).*/\1/p' "$requirements")
test -n "$version" || { echo "run.sh: no ruamel.yaml pin in $requirements" >&2; exit 1; }
key=$(cksum < "$requirements" | cut -d' ' -f1)
cache=${TI_TOOLS_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/trendinvesting}
dir="$cache/ruamel-yaml-$version-$key"

if ! test -d "$dir"; then
  mkdir -p "$cache"
  tmp=$(mktemp -d "$cache/ruamel-yaml-install.XXXXXX")
  trap 'rm -rf "$tmp" || :' EXIT
  timeout -k 10 300 python3 -m pip install --quiet --disable-pip-version-check --no-input --retries 5 \
    --require-hashes --only-binary :all: --no-deps \
    --target "$tmp" -r "$requirements"
  # Atomic rename cannot nest the losing install inside a concurrent winner.
  python3 - "$tmp" "$dir" <<'PY'
import errno
import os
import sys

try:
    os.rename(sys.argv[1], sys.argv[2])
except OSError as error:
    if error.errno not in (errno.EEXIST, errno.ENOTEMPTY):
        raise
PY
  rm -rf "$tmp"
  trap - EXIT
fi

PYTHONPATH=$(cd "$dir" && pwd)
export PYTHONPATH
cd "$here"
got=$(python3 -c 'import ruamel.yaml; print(ruamel.yaml.__version__)')
test "$got" = "$version" || { echo "run.sh: expected ruamel.yaml $version, found $got" >&2; exit 1; }
exec python3 -m unittest test_ci_jobs
