#!/bin/sh
# Run the workflow checks with the pinned parser (docs/dependency-policy.md, "ruamel.yaml").
# TI_WHEEL_DIR, when set, is the only source of the wheel: pip uses no index,
# and the hash check is the same (docs/development.md, "Retried downloads").
set -eu

here=$(cd "$(dirname "$0")" && pwd)
requirements="$here/requirements.txt"
version=$(sed -n 's/^ruamel\.yaml==\([0-9.]*\).*/\1/p' "$requirements")
test -n "$version" || { echo "run.sh: no ruamel.yaml pin in $requirements" >&2; exit 1; }
hash=$(sed -n 's/^[[:space:]]*--hash=sha256:\([0-9a-f]*\)$/\1/p' "$requirements")
test -n "$hash" || { echo "run.sh: no wheel hash in $requirements" >&2; exit 1; }
key=$(cksum < "$requirements" | cut -d' ' -f1)
cache=${TI_TOOLS_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/trendinvesting}
mkdir -p "$cache"
cache=$(cd "$cache" && pwd)
dir="$cache/ruamel-yaml-$version-$key"
tmp=$(mktemp -d "$cache/ruamel-yaml-$version-$hash.XXXXXX")
trap 'rm -rf "$tmp" || :' EXIT
unset PYTHONPATH
cd "$here"

if ! test -d "$dir"; then
  case ${TI_WHEEL_DIR:-/} in
    /*) ;;
    *) echo "run.sh: TI_WHEEL_DIR must be an absolute path: $TI_WHEEL_DIR" >&2; exit 1 ;;
  esac
  if test -n "${TI_WHEEL_DIR:-}" && ! test -f "$TI_WHEEL_DIR/ruamel_yaml-$version-py3-none-any.whl"; then
    echo "run.sh: TI_WHEEL_DIR $TI_WHEEL_DIR holds no ruamel.yaml $version wheel" >&2
    exit 1
  fi
  timeout -k 10 300 python3 -m pip download --quiet --disable-pip-version-check --no-input --retries 5 \
    --require-hashes --only-binary :all: --no-deps \
    ${TI_WHEEL_DIR:+--no-index --find-links "$TI_WHEEL_DIR"} \
    --dest "$tmp/download" -r "$requirements"
  # Atomic rename cannot nest the losing download inside a concurrent winner.
  python3 -I -S - "$tmp/download" "$dir" <<'PY'
import errno
import os
import sys

try:
    os.rename(sys.argv[1], sys.argv[2])
except OSError as error:
    if error.errno not in (errno.EEXIST, errno.ENOTEMPTY):
        raise
PY
fi

# Install only the bytes checked here. The shared cache never enters Python's import path.
python3 -I -S - "$dir/ruamel_yaml-$version-py3-none-any.whl" "$hash" "$tmp" <<'PY'
import hashlib
import os
from pathlib import Path
import stat
import sys

# The pinned wheel is about 120 KB. A cached file over 1 MiB is not that wheel, so it is refused before it is
# read, and no more than that is ever read even if the file grows after the size check. Anything but a regular
# file (a FIFO, a device) is refused too: the open does not wait for a FIFO's writer, and the check is made on
# what was opened, so the path cannot be swapped between check and read (docs/development.md, "Retried downloads").
limit = 1024 * 1024
wheel = Path(sys.argv[1])
descriptor = os.open(wheel, os.O_RDONLY | os.O_NONBLOCK)
opened = os.fstat(descriptor)
if not stat.S_ISREG(opened.st_mode):
    sys.exit(f"run.sh: {wheel} is not a regular file")
if opened.st_size > limit:
    sys.exit(f"run.sh: {wheel} is larger than {limit} bytes")
with os.fdopen(descriptor, "rb") as file:
    data = file.read(limit + 1)
if len(data) > limit:
    sys.exit(f"run.sh: {wheel} is larger than {limit} bytes")
if hashlib.sha256(data).hexdigest() != sys.argv[2]:
    sys.exit(f"run.sh: SHA-256 mismatch for {wheel}")
Path(sys.argv[3], wheel.name).write_bytes(data)
PY
unset PIP_FIND_LINKS
timeout -k 10 300 python3 -m pip install --quiet --disable-pip-version-check --no-input --retries 5 \
  --require-hashes --only-binary :all: --no-deps --no-index --find-links "$tmp" \
  --target "$tmp/parser" -r "$requirements"

export PYTHONPATH="$tmp/parser"
got=$(python3 -S -c 'import ruamel.yaml; print(ruamel.yaml.__version__)')
test "$got" = "$version" || { echo "run.sh: expected ruamel.yaml $version, found $got" >&2; exit 1; }
python3 -S -m unittest test_ci_jobs
