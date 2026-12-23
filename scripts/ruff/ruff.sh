#!/bin/sh
# Runs the pinned ruff over the adapters' Python (adapter/ by default, or the
# paths given) with adapter/ruff.toml (docs/development.md, "Python lint").
#
# Ruff is installed once per pin into a cache outside the repository, from
# requirements.txt beside this script with pip --require-hashes, so a
# download whose SHA-256 is not listed there stops the install
# (docs/dependency-policy.md, "Ruff"). TI_TOOLS_CACHE moves the cache.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
requirements="$here/requirements.txt"

version=$(sed -n 's/^ruff==\([0-9.]*\).*/\1/p' "$requirements")
test -n "$version" || { echo "ruff.sh: no ruff== pin in $requirements" >&2; exit 1; }
# The cache key covers the whole file, so a changed hash list reinstalls.
key=$(cksum < "$requirements" | cut -d' ' -f1)
cache=${TI_TOOLS_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/trendinvesting}
dir="$cache/ruff-$version-$key"

# Preserve pip and timeout statuses even if cleanup fails
# (docs/development.md, "Retried downloads").
cleanup() {
  if ! rm -rf "$tmp"; then
    # In a subshell, so a SIGPIPE on stderr cannot end this shell first.
    (printf 'ruff.sh: failed to remove %s\n' "$tmp" >&2) || :
  fi
  exit "$1"
}

if ! test -x "$dir/bin/ruff"; then
  mkdir -p "$cache"
  tmp=$(mktemp -d "$cache/ruff-install.XXXXXX")
  trap 'cleanup "$?"' EXIT
  timeout -k 10 300 python3 -m pip install --quiet --disable-pip-version-check --no-input --retries 5 \
    --require-hashes --only-binary :all: --no-deps \
    --target "$tmp" -r "$requirements"
  # A concurrent run may have installed the same pin first: keep its copy
  # and drop this one (mv onto an existing directory would nest inside it).
  test -d "$dir" || mv "$tmp" "$dir"
  rm -rf "$tmp"
  trap - EXIT
fi

got=$("$dir/bin/ruff" --version)
test "$got" = "ruff $version" || { echo "ruff.sh: $got is not the pinned ruff $version" >&2; exit 1; }

if test $# -eq 0; then
  set -- adapter
fi
cd "$root"
exec "$dir/bin/ruff" check --no-cache --output-format concise --config adapter/ruff.toml "$@"
