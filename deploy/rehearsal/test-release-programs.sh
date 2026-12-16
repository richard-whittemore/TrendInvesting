#!/bin/bash
# Tests for the one list of the Go programs a release carries
# (`ti-release --programs`; docs/manual/server.md, "Installing a release"):
# every program has exactly one install class (auto, weekend or engine), the
# class of the engine and of operator, which moves with it, is engine and no
# other program's is, and the release
# workflow, the build script, the provisioner and the rehearsal's fake
# release all take their program list from it, so none of them can carry a
# list of its own that drifts.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
script=$repo/deploy/release.sh
wf=$repo/.github/workflows/release.yml
build=$repo/deploy/build-engine.sh
provision=$repo/deploy/provision.sh
inside=${REHEARSAL_INSIDE:-$repo/deploy/rehearsal/inside.sh}

failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }
expect() { # description expected actual
  if test "$2" != "$3"; then fail "$1: want '$2', got '$3'"; fi
}

# The list itself: what the server runs from a Go build, each with its class.
s=0
list=$("$script" --programs 2>&1) || s=$?
expect "ti-release --programs succeeds without root" 0 "$s"
want="ti-engine engine
ti-reporter auto
ti-dashboard auto
operator engine
journal-query auto
universe-rank auto
ti-gateway-start weekend
ti-gateway-heal weekend"
expect "the release programs and their install classes" "$want" "$list"
names=$(printf '%s\n' "$list" | awk '{ print $1 }')

# Exactly one class per program, from the three classes, and only the engine
# and operator are class engine.
while read -r -a fields; do
  test "${#fields[@]}" -eq 2 || fail "'${fields[*]}' is not one program and one class"
  case ${fields[1]:-} in auto | weekend | engine) ;; *) fail "${fields[0]:-?} has the class '${fields[1]:-}', not auto, weekend or engine" ;; esac
done <<<"$list"
expect "no program is listed twice" "" "$(printf '%s\n' "$names" | sort | uniq -d)"
expect "the engine's class" engine "$(printf '%s\n' "$list" | awk '$1 == "ti-engine" { print $2 }')"
expect "only the engine and operator have the engine class" "ti-engine operator" "$(printf '%s\n' "$list" | awk '$2 == "engine" { print $1 }' | xargs)"

# The workflow's list is ti-release's: it reads the list, and names no
# program itself.
grep -Fq 'deploy/release.sh --programs' "$wf" || fail "the release workflow does not read ti-release's program list"
for p in $names; do
  if grep -Eq "(^|[^A-Za-z0-9_.-])$p([^A-Za-z0-9_-]|$)" "$wf"; then fail "the release workflow names $p itself instead of reading the list"; fi
done
grep -Fq 'subject-checksums:' "$wf" || fail "the release workflow does not attest every program in checksums.txt"
if grep -Fq 'subject-path:' "$wf"; then fail "the release workflow attests a fixed list of paths"; fi

# The build script builds exactly the listed programs: the engine through
# make, the rest in its loop.
built=$({ echo ti-engine; sed -n 's/^for tool in \(.*\); do$/\1/p' "$build" | tr ' ' '\n' | sed 's/^[^:]*://'; } | sort)
expect "deploy/build-engine.sh builds the listed programs" "$(printf '%s\n' "$names" | sort)" "$built"

# The provisioner takes the release-managed programs from the same list.
grep -Fq 'release.sh" --programs' "$provision" || fail "provision.sh does not read ti-release's program list"
if grep -Fq 'release_programs="ti-engine' "$provision"; then fail "provision.sh carries its own copy of the release program list"; fi

# The rehearsal's fake release is built from the same list, so a program added
# to it cannot leave ti-release fetching a file the fake release lacks: inside.sh
# reads the list (comment lines ignored) and names no program where it builds
# it, and its install and rollback verification loops walk the same list.
code=$(grep -Ev '^[[:space:]]*#' "$inside")
section=$(sed -n '/^rel=\/root\/fake-release$/,/^ctl_stub=/p' <<<"$code")
test -n "$section" || fail "deploy/rehearsal/inside.sh has no fake-release section"
grep -Fq 'release.sh --programs' <<<"$section" || fail "the rehearsal's fake release is not built from ti-release's program list"
for p in $names; do
  if grep -Eq "(^|[^A-Za-z0-9_.-])$p([^A-Za-z0-9_-]|$)" <<<"$section"; then fail "the rehearsal's fake-release build names $p itself instead of reading the list"; fi
done
# The list is read by command substitution whose exit status is checked, so a
# command that fails part-way is refused rather than a partial list accepted.
# Every line that runs `release.sh --programs` must be exactly
# `name=$(.../release.sh --programs) || fail ...`: a `|| true` inside the
# substitution, or a `|| fail` in a comment or a string, does not check the
# status and is refused, and so is a second read that does not check it.
read_lines=$(grep -F 'release.sh --programs' <<<"$section" || true)
check_re='^[[:space:]]*[A-Za-z_][A-Za-z0-9_]*=\$\([^|)]*release\.sh --programs\)[[:space:]]*\|\|[[:space:]]+fail[[:space:]]'
while IFS= read -r read_line; do
  test -z "$read_line" && continue
  if grep -Fq '<(' <<<"$read_line"; then fail "the rehearsal reads ti-release's program list through process substitution, which discards its exit status: $read_line"; fi
  grep -Eq '\$\(' <<<"$read_line" || fail "the rehearsal does not read ti-release's program list by command substitution: $read_line"
  grep -Eq "$check_re" <<<"$read_line" || fail "the rehearsal does not check the exit status of ti-release --programs: $read_line"
done <<<"$read_lines"
# Every loop from the build through the rollback verification walks the list,
# whatever its variable is named.
verify=$(sed -n '/^rel=\/root\/fake-release$/,/rollback did not open a maintenance window/p' <<<"$code")
loops=$(grep -E '^[[:space:]]*for [A-Za-z_][A-Za-z0-9_]* in ' <<<"$verify" || true)
test -n "$loops" || fail "the rehearsal's release loops were not found"
while IFS= read -r l; do
  test -z "$l" && continue
  # shellcheck disable=SC2016  # the loop's own source text is searched for, unexpanded
  grep -Fq 'in "${release_programs[@]}"; do' <<<"$l" || fail "a rehearsal release loop does not walk the shared list: $l"
done <<<"$loops"

if test "$failures" -gt 0; then
  echo "test-release-programs: $failures failure(s)" >&2
  exit 1
fi
echo "test-release-programs: ok"
