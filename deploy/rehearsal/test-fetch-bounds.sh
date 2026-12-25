#!/bin/bash
# Tests for the bounded download both shell scripts share (docs/manual/server.md,
# "Installing a release"): deploy/provision.sh and deploy/release.sh (installed
# as one file, ti-release) each carry bounded_fetch, word for word. Every
# download passes a connect timeout, a time limit and a size cap to curl, and
# provision.sh's `fetch` (the Gateway installer, IBC, the TWS API, protobuf,
# Tailscale and ntfy) goes through it with a generous limit. A curl stand-in
# records its arguments; no network, no root.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }

extract() { sed -n '/^bounded_fetch() {/,/^}/p' "$1"; }

# One function, two files, no drift.
test -n "$(extract "$repo/deploy/provision.sh")" || fail "provision.sh has no bounded_fetch"
test -n "$(extract "$repo/deploy/release.sh")" || fail "release.sh has no bounded_fetch"
test "$(extract "$repo/deploy/provision.sh")" = "$(extract "$repo/deploy/release.sh")" ||
  fail "bounded_fetch differs between provision.sh and release.sh"

# The function passes the three limits and the arguments through.
mkdir -p "$work/path"
cat >"$work/path/curl" <<STUB
#!/bin/bash
printf '%s\n' "\$*" >"$work/curl.args"
# Like a successful curl, write the body to the -o path.
while test "\$#" -gt 0; do
  if test "\$1" = -o; then printf 'body\n' >"\$2"; fi
  shift
done
STUB
chmod +x "$work/path/curl"
eval "$(extract "$repo/deploy/provision.sh")"
PATH="$work/path:$PATH" bounded_fetch https://example.invalid/f "$work/out" 3600 2147483648
args=$(cat "$work/curl.args")
case $args in *"--connect-timeout 20"*) ;; *) fail "no --connect-timeout 20: $args" ;; esac
case $args in *"--max-time 3600"*) ;; *) fail "no --max-time 3600: $args" ;; esac
case $args in *"--max-filesize 2147483648"*) ;; *) fail "no --max-filesize 2147483648: $args" ;; esac
# A stalled transfer (under 1 KiB/s for a minute) ends its attempt, and the
# retries stop once the limit has passed, so all attempts together end within
# twice the limit, not four times it.
case $args in *"--speed-limit 1024 --speed-time 60"*) ;; *) fail "no stall bound (--speed-limit 1024 --speed-time 60): $args" ;; esac
case $args in *"--retry-max-time 3600"*) ;; *) fail "no --retry-max-time 3600: $args" ;; esac
case $args in *"-o $work/out"*"https://example.invalid/f") ;; *) fail "output or URL not passed: $args" ;; esac

# A curl that exits 0 but writes nothing is a failed download.
mkdir -p "$work/silent"
cat >"$work/silent/curl" <<'STUB'
#!/bin/bash
echo "curl: (37) Couldn't open file" >&2
exit 0
STUB
chmod +x "$work/silent/curl"
rm -f "$work/out"
if PATH="$work/silent:$PATH" bounded_fetch file:///missing "$work/out" 600 1048576 2>/dev/null; then
  fail "curl exiting 0 without writing the file was taken as a download"
fi
# A file left at the output path by an earlier fetch does not pass for this one:
# it is removed before curl runs.
printf 'stale\n' >"$work/out"
if PATH="$work/silent:$PATH" bounded_fetch file:///missing "$work/out" 600 1048576 2>/dev/null; then
  fail "a stale file at the output path was taken as a download"
fi
test ! -e "$work/out" || fail "the stale file at the output path was kept"
# A successful download over an existing regular file replaces it (a guard
# against refusing every re-download).
printf 'old\n' >"$work/out"
PATH="$work/path:$PATH" bounded_fetch https://example.invalid/f "$work/out" 600 1048576 2>/dev/null ||
  fail "a download over an existing regular file failed"
test "$(cat "$work/out")" = body || fail "the existing file was not replaced by the download"
rm -f "$work/out"
# A symlink at the output path is refused, and its target is not touched.
printf 'elsewhere\n' >"$work/target"
ln -sf "$work/target" "$work/out"
if PATH="$work/path:$PATH" bounded_fetch https://example.invalid/f "$work/out" 600 1048576 2>/dev/null; then
  fail "a symlink at the output path was downloaded through"
fi
test "$(cat "$work/target")" = elsewhere || fail "the symlink's target was changed"
test -L "$work/out" || fail "the refused symlink was removed"
test "$(readlink "$work/out")" = "$work/target" || fail "the refused symlink now names another target"
rm -f "$work/out"
# A dangling symlink is refused too, and kept.
ln -s "$work/nowhere" "$work/out"
if PATH="$work/path:$PATH" bounded_fetch https://example.invalid/f "$work/out" 600 1048576 2>/dev/null; then
  fail "a dangling symlink at the output path was downloaded through"
fi
test -L "$work/out" || fail "the refused dangling symlink was removed"
test "$(readlink "$work/out")" = "$work/nowhere" || fail "the refused dangling symlink now names another target"
test ! -e "$work/nowhere" || fail "a download through the dangling symlink created its target"
rm -f "$work/out"
# A curl that exits 0 after leaving a symlink (to a regular file) at the
# output path does not pass the check after the download.
mkdir -p "$work/linker"
cat >"$work/linker/curl" <<STUB
#!/bin/bash
while test "\$#" -gt 0; do
  if test "\$1" = -o; then ln -s "$work/target" "\$2"; fi
  shift
done
exit 0
STUB
chmod +x "$work/linker/curl"
if PATH="$work/linker:$PATH" bounded_fetch https://example.invalid/f "$work/out" 600 1048576 2>/dev/null; then
  fail "a symlink left by curl at the output path was taken as a download"
fi
rm -f "$work/out"
# A stale regular file that cannot be removed is a failure, and curl never
# runs: it must not pass for the download.
mkdir -p "$work/norm" "$work/norm2" "$work/calls"
printf '#!/bin/bash\nexit 1\n' >"$work/norm/rm"
cat >"$work/norm/curl" <<STUB
#!/bin/bash
echo called >>"$work/calls/curl"
exit 0
STUB
cp "$work/norm/curl" "$work/norm2/curl"
chmod +x "$work/norm/rm" "$work/norm/curl" "$work/norm2/curl"
printf 'stale\n' >"$work/out"
if PATH="$work/norm:$PATH" bounded_fetch https://example.invalid/f "$work/out" 600 1048576 2>/dev/null; then
  fail "a stale file that could not be removed was taken as a download"
fi
test ! -e "$work/calls/curl" || fail "curl ran although the stale file could not be removed"
rm -f "$work/out"
# A directory at the output path is refused, not removed.
mkdir "$work/out"
if PATH="$work/path:$PATH" bounded_fetch https://example.invalid/f "$work/out" 600 1048576 2>/dev/null; then
  fail "a directory at the output path was taken as a download"
fi
test -d "$work/out" || fail "the directory at the output path was removed"
rmdir "$work/out"
# A FIFO at the output path is refused, kept, and curl never runs.
rm -f "$work/calls/curl"
mkfifo "$work/out"
if PATH="$work/norm2:$PATH" bounded_fetch https://example.invalid/f "$work/out" 600 1048576 2>/dev/null; then
  fail "a FIFO at the output path was taken as a download"
fi
test -p "$work/out" || fail "the FIFO at the output path was removed"
test ! -e "$work/calls/curl" || fail "curl ran although the output path was a FIFO"
rm -f "$work/out"
# curl's own nonzero status stays a failure, even with a file written.
mkdir -p "$work/broken"
cat >"$work/broken/curl" <<'STUB'
#!/bin/bash
while test "$#" -gt 0; do
  if test "$1" = -o; then printf 'partial\n' >"$2"; fi
  shift
done
exit 22
STUB
chmod +x "$work/broken/curl"
if PATH="$work/broken:$PATH" bounded_fetch https://example.invalid/f "$work/out" 600 1048576 2>/dev/null; then
  fail "curl's nonzero exit was taken as a download"
fi
rm -f "$work/out"

# provision.sh's fetch downloads through it, and no raw curl download is left.
fetch_body=$(sed -n '/^fetch() {/,/^}/p' "$repo/deploy/provision.sh")
case $fetch_body in *"bounded_fetch \"\$url\" \"\$dest.part\""*) ;; *) fail "provision.sh fetch does not use bounded_fetch" ;; esac
if grep -n 'curl -fsSL' "$repo/deploy/provision.sh" | grep -v "curl -fsSL --retry 3 --retry-max-time \"\\\$3\" --connect-timeout 20 --speed-limit 1024 --speed-time 60 --max-time \"\\\$3\""; then
  fail "provision.sh still has an unbounded curl download"
fi

if test "$failures" -ne 0; then echo "$failures failure(s)" >&2; exit 1; fi
echo "fetch bounds: all passed"
