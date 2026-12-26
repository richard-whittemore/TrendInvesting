#!/bin/bash
# deploy/rehearse.sh removes its temporary build directory when it fails early
# (docs/runbooks/lightsail-deployment.md, the rehearsal). It runs from a copy
# of the deploy folder with a stand-in docker and a stand-in build step on
# PATH, so nothing is built and no container is created.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
work=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$work/tree/deploy/rehearsal" "$work/tree/docs" "$work/tmp" "$work/bin"
cp "$here/../rehearse.sh" "$work/tree/deploy/rehearse.sh"
cp "$here/platform.sh" "$work/tree/deploy/rehearsal/platform.sh"
# The step that runs right after the temporary directory is made fails.
printf '#!/bin/bash\nexit 1\n' >"$work/tree/deploy/build-data.sh"
chmod +x "$work/tree/deploy/build-data.sh"
# A docker that reports an arm64 daemon and container, and logs any other use.
cat >"$work/bin/docker" <<STUB
#!/bin/bash
case \$1 in
  info) echo arm64 ;;
  run) echo aarch64 ;;
  *) echo "\$*" >>"$work/docker-calls" ;;
esac
STUB
chmod +x "$work/bin/docker"

status=0
PATH="$work/bin:$PATH" TMPDIR="$work/tmp" TI_REHEARSAL_PLATFORM="" DOCKER_DEFAULT_PLATFORM="" \
  bash "$work/tree/deploy/rehearse.sh" >/dev/null 2>&1 || status=$?
test "$status" -ne 0 || fail "rehearse.sh succeeded although its build step failed"
leftover=$(ls -A "$work/tmp")
test -z "$leftover" || fail "rehearse.sh left its temporary directory behind: $leftover"
test ! -e "$work/docker-calls" || fail "rehearse.sh created containers before the build step: $(cat "$work/docker-calls")"
echo "ok: rehearse.sh cleans its temporary directory after an early failure"
