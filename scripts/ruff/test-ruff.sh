#!/bin/sh
# The adapter lint's own test: ruff.sh fails on a deliberate violation (an
# unused import, Pyflakes F401) and passes once it is removed.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

printf 'import os\n\nX = 1\n' > "$work/bad.py"
printf 'X = 1\n' > "$work/good.py"

# Exercise a cold cache without installing anything (docs/development.md,
# "Retried downloads"). An unwrapped pip must never reach the network.
cat > "$work/timeout" <<'EOF'
#!/bin/sh
echo "$*" > "$TI_TOOLS_CACHE/command"
exit 124
EOF
printf '#!/bin/sh\nexit 97\n' > "$work/python3"
chmod +x "$work/timeout" "$work/python3"
status=0
PATH="$work:$PATH" TI_TOOLS_CACHE="$work/cache" "$here/ruff.sh" "$work/good.py" || status=$?
if test "$status" -ne 124 || ! grep -q '^-k 10 300 python3 -m pip install .*--retries 5 .*--require-hashes ' "$work/cache/command"; then
  echo "test-ruff: expected a bounded pip install and timeout status 124, got $status" >&2
  exit 1
fi

if test -n "$(find "$work/cache" -name 'ruff-install.*' -print)"; then
  echo "test-ruff: timed-out install left a temporary directory in the cache" >&2
  exit 1
fi

# Cleanup errors must leave the timeout status intact (docs/development.md,
# "Retried downloads").
printf '#!/bin/sh\nexit 1\n' > "$work/rm"
chmod +x "$work/rm"
status=0
PATH="$work:$PATH" TI_TOOLS_CACHE="$work/cache" "$here/ruff.sh" "$work/good.py" 2> "$work/err" || status=$?
if test "$status" -ne 124; then
  echo "test-ruff: expected timeout status 124 after cleanup failed, got $status" >&2
  exit 1
fi
if ! grep -Fq "ruff.sh: failed to remove $work/cache/ruff-install." "$work/err"; then
  echo "test-ruff: missing cleanup diagnostic on stderr" >&2
  cat "$work/err" >&2
  exit 1
fi

# The diagnostic must not end the wrapper either when stderr is a pipe whose
# reader has gone (SIGPIPE). The read end is closed before the wrapper starts
# and SIGPIPE is reset to its default, so the case can't pass by timing or by
# an inherited ignored signal. The rm stand-in above still fails.
python3 - "$here/ruff.sh" "$work/good.py" "$work" <<'EOF'
import os
import subprocess
import sys

wrapper, target, work = sys.argv[1:]
read_end, write_end = os.pipe()
os.close(read_end)
env = dict(os.environ, PATH=work + os.pathsep + os.environ["PATH"], TI_TOOLS_CACHE=work + "/cache")
status = subprocess.run([wrapper, target], stdout=subprocess.DEVNULL, stderr=write_end, env=env, restore_signals=True).returncode
if status != 124:
    print(f"test-ruff: expected timeout status 124 with a closed stderr pipe, got {status}", file=sys.stderr)
    sys.exit(1)
EOF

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
