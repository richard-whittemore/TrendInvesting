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

# A cold cache with no network: the wheels come from TI_WHEEL_DIR, still
# hash-checked (docs/development.md, "Python lint"). The wheel and its pin are
# synthetic, so the case installs with the real pip and no index; the index
# URL is one nothing answers.
offline="$work/offline"
mkdir -p "$offline/scripts/ruff" "$offline/adapter" "$offline/wheels" "$offline/empty"
cp "$here/ruff.sh" "$offline/scripts/ruff/ruff.sh"
python3 - "$offline" <<'EOF'
import hashlib
import sys
import zipfile
from pathlib import Path

root = Path(sys.argv[1])
wheel = root / "wheels/ruff-0.0.1-py3-none-any.whl"
info = "ruff-0.0.1.dist-info"
with zipfile.ZipFile(wheel, "w") as z:
    program = zipfile.ZipInfo("ruff-0.0.1.data/scripts/ruff")
    program.external_attr = 0o100755 << 16  # executable, as ruff's own wheel has it
    z.writestr(program, '#!/bin/sh\necho "ruff 0.0.1"\n')
    z.writestr(info + "/METADATA", "Metadata-Version: 2.1\nName: ruff\nVersion: 0.0.1\n")
    z.writestr(info + "/WHEEL", "Wheel-Version: 1.0\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
    z.writestr(info + "/RECORD", "")
digest = hashlib.sha256(wheel.read_bytes()).hexdigest()
(root / "scripts/ruff/requirements.txt").write_text(f"ruff==0.0.1 \\\n    --hash=sha256:{digest}\n")
EOF
offline_ruff() {
  env PIP_CONFIG_FILE=/dev/null PIP_INDEX_URL=http://127.0.0.1:9/simple PIP_RETRIES=0 PIP_NO_INDEX=0 \
    TI_TOOLS_CACHE="$offline/$1" TI_WHEEL_DIR="$2" sh "$offline/scripts/ruff/ruff.sh" > "$work/out" 2>&1
}
# pip only warns about an index it cannot reach, so the output must not name it.
if ! offline_ruff cache "$offline/wheels" || grep -Eq '127\.0\.0\.1|Retrying|/simple/' "$work/out"; then
  echo "test-ruff: a cold cache did not install from TI_WHEEL_DIR alone, without asking the index" >&2
  cat "$work/out" >&2
  exit 1
fi
if offline_ruff cache-empty "$offline/empty" || ! grep -Fq "holds no ruff 0.0.1 wheel" "$work/out"; then
  echo "test-ruff: a TI_WHEEL_DIR without the wheel was not refused by name" >&2
  cat "$work/out" >&2
  exit 1
fi
if offline_ruff cache-relative wheels || ! grep -Fq "TI_WHEEL_DIR must be an absolute path" "$work/out"; then
  echo "test-ruff: a relative TI_WHEEL_DIR was not refused" >&2
  cat "$work/out" >&2
  exit 1
fi
printf 'tampered' >> "$offline/wheels/ruff-0.0.1-py3-none-any.whl"
if offline_ruff cache-tampered "$offline/wheels" || ! grep -qi "hash" "$work/out"; then
  echo "test-ruff: a wheel that does not match its pinned hash was not refused" >&2
  cat "$work/out" >&2
  exit 1
fi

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
