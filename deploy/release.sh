#!/bin/bash
# ti-release: put a tagged release of the server's eight Go programs on the
# server, or put the previous build back. Pull-based: the owner runs it over
# Tailscale; nothing is pushed to the server and nothing deploys on a merge.
#
#   sudo ti-release v1.2.3     fetch release v1.2.3 from the public repository
#                              (no token), check its checksums, that each
#                              program is a Linux program for this machine,
#                              and its build attestation, keep the build now
#                              installed as the previous one, install every
#                              program but ti-engine and operator, restart the
#                              dashboard, and say what changed; operator too
#                              when the release's engine build is the installed one
#   sudo ti-release --auto-only v1.2.3
#                              the same, but install only the auto-class
#                              programs; the weekend-class ones stay on their
#                              current build (docs/manual/server.md,
#                              "Installing by class")
#   sudo ti-release [--auto-only] --confirm PROGRAM v1.2.3
#                              the same as without it, but run PROGRAM just
#                              before the swap with the tag and the names to
#                              replace as arguments, and go on only if it
#                              exits 0; 11 means held, and ti-release then exits
#                              11 too, with nothing installed
#                              (docs/manual/server.md, "Asking again before the swap")
#   sudo ti-release --engine v1.2.3
#                              also install the engine and operator, only with all engine
#                              instances stopped for an approved fresh run, and
#                              only when the release's shadow replay says PASS
#   sudo ti-release --rollback put the previous non-engine build back
#   sudo ti-release --engine --rollback install the previous programs release's
#                              engine and operator too, only when its shadow replay says PASS
#                              (the hand-installed build has none and needs none)
#   ti-release --programs [DIR] print all release programs or those verified in DIR and
#                              each one's install class; read-only
#   ti-release --installed     print each program and the release tag it is
#                              shown to be on, or unknown; read-only
#   ti-release --status        print each program's tag, the programs and engine builds separately,
#                              an --engine install that did not finish,
#                              whether operator is shown to match the engine,
#                              the previous programs tag, and whether a
#                              kept build (.replaced or .rescue-*) is waiting;
#                              read-only, takes no lock, needs no root; run it
#                              with sudo when deciding whether to clear a lock
#                              (under hidepid=2 a plain user cannot see a live
#                              root release and would call its lock stale)
#   sudo deploy/release.sh --install
#                              copy this script to /usr/local/sbin/ti-release
#   ti-release --unverified v1.2.3
#                              the rehearsal container only (it works only
#                              where TI_REHEARSAL=1, which the rehearsal sets;
#                              the server refuses it): install without
#                              checking the build attestation, with a warning
#
# The release is built by .github/workflows/release.yml from the tagged commit
# with deploy/build-engine.sh, stamped (ADR 0016), and carries checksums.txt
# and a build attestation, with the result of its engine's shadow replay
# (shadow-replay.txt), which every install keeps with the build and only
# --engine judges. The programs are installed the way
# `provision.sh services` installs them: refused unless each is a Linux ELF
# program for this machine, then /opt/trend-investing/bin, mode 0755, with
# operator and journal-query linked into /usr/local/bin.
#
# Fail closed (AGENTS.md rule 5): without gh the release is refused, since the
# checksums come from the same release and catch a damaged download, not a
# tampered release. The attestation must be signed by this repository's
# release workflow on a GitHub-hosted runner, for the requested tag's ref and
# for the commit the tag names (read from the GitHub API), so an older
# release's programs and attestation cannot be served under a newer tag. That
# commit must also be on main, asked of the API (main resolved to its commit, then compare that...commit is
# identical or behind): the workflow's own on-main check runs from the tagged
# commit, which a moved tag controls. An answer that cannot be read is a
# refusal. The owner protects v* tags with a repository ruleset as well
# (docs/runbooks/lightsail-deployment.md).
#
# The engine is left untouched unless --engine is given: crash recovery must
# use the build that wrote the log (ADR 0027 §6; docs/manual/server.md,
# "Installing a release"). operator stays with it: it writes the fresh-run
# approval that engine reads, so a newer one could write an approval the engine
# cannot read. With --engine every engine instance must be stopped
# for an owner-approved fresh run; this script never stops or starts one.
# The reporter starts afresh at each firing. Only the dashboard is restarted,
# and it must stay active for three checks a second apart. A transitioning
# engine unit, or systemd that cannot be asked, always blocks a release;
# --engine also refuses active and failed units (ADR 0027 §6). The check is repeated before the swap.
#
# Two builds are kept under releases/, each with its checksums.txt: the
# current one and the previous one (the hand-installed build, on the first
# release). A kept build is checked against its checksums before it is put
# back. If any step of an install fails, or the dashboard does not stay up,
# the script tries to put the current build back, reports the outcome and
# exits non-zero (docs/manual/server.md, "If a release fails part way").
#
# Maintenance window: once the release is fetched and checked, ti-release
# opens a maintenance window (ti-maintenance start; deploy/maintenance.sh)
# sized to its own worst case, waits until it is 1 to 3 minutes past a
# 5-minute mark, so a reporter firing rarely overlaps the swap (the window
# covers one that does),
# installs, verifies, and closes the window as it exits, whether the install
# worked or not: a failed one closes it too, so what is still broken pages at
# the reporter's next firing (docs/manual/server.md, "Installing a release";
# ADR 0019, "Alerting"). Without ti-maintenance beside it, nothing is installed.
#
# Settings for tests and rehearsals (the server needs none): TI_MAINTENANCE
# (the ti-maintenance to run), TI_RELEASE_NOW (seconds since the epoch) and
# TI_RELEASE_SLEEP (the sleep to run), TI_RELEASE_URL,
# TI_RELEASE_API, TI_PREFIX, TI_LINK_DIR, TI_SYSTEMCTL, TI_GH,
# TI_PROC (the process table --status reads; default /proc), TI_RELEASE_NO_ROOT, TI_RELEASE_ANY_ARCH, TI_RELEASE_WAIT (seconds to wait
# for the dashboard), TI_RELEASE_SETTLE (seconds between the settle checks),
# TI_RELEASE_MAX_BYTES (the size cap of each download), TI_RELEASE_CONFIRM_WAIT
# (whole seconds --confirm's program may take), TI_RELEASE_CLOSE_WAIT (whole
# seconds the maintenance window's close may take, 1 to 25; default 25).
set -euo pipefail

repo_slug=richard-whittemore/TrendInvesting
base_url=${TI_RELEASE_URL:-https://github.com/$repo_slug/releases/download}
api_url=${TI_RELEASE_API:-https://api.github.com}
prefix=${TI_PREFIX:-/opt/trend-investing}
proc=${TI_PROC:-/proc}
link_dir=${TI_LINK_DIR:-/usr/local/bin}
unit_dir=${TI_UNIT_DIR:-/etc/systemd/system}
systemctl=${TI_SYSTEMCTL:-systemctl}
gh=${TI_GH:-gh}
wait_s=${TI_RELEASE_WAIT:-15}
settle_s=${TI_RELEASE_SETTLE:-1}
max_bytes=${TI_RELEASE_MAX_BYTES:-209715200}
max_time=300
confirm_wait=${TI_RELEASE_CONFIRM_WAIT-20}
close_wait=${TI_RELEASE_CLOSE_WAIT-25}
bin=$prefix/bin
releases=$prefix/releases
# Clear any inherited value so an early snapshot failure cannot mistake it
# for an installed full exit trap (docs/manual/server.md, "Release state").
keep_replaced=
# The one list of the Go programs a release carries, in install order, each
# with exactly one install class (docs/manual/server.md, "Installing a
# release"): auto (non-trading, safe to install on any release), weekend (the
# Gateway path: --auto-only leaves it alone, every other run installs it like
# auto) or engine (never automatic:
# installed only with --engine at an owner-approved fresh run, ADR 0027 §6).
# The class is read at run time: an entry of any other class refuses every
# run, and every engine-class entry is skipped without --engine. operator is
# engine-class because it writes the fresh-run approval the engine reads;
# without --engine it moves only to the installed engine's own build
# (match_operator). Only ti-engine and operator are snapshotted before an
# --engine install and restored after a failed one (keep_engine, put_back), so
# they must stay the only engine-class entries until those keep the others too.
# The release workflow and provision.sh read it with --programs, and
# deploy/rehearsal/test-release-programs.sh fails if they drift from it.
release_programs="ti-engine engine
ti-reporter auto
ti-dashboard auto
operator engine
journal-query auto
universe-rank auto
ti-gateway-start weekend
ti-gateway-heal weekend"
programs=$(printf '%s\n' "$release_programs" | awk '{ print $1 }' | tr '\n' ' ')
programs=${programs% }
# A build saved by an older ti-release carries the programs that release knew,
# named by its .programs marker (none: the five-program release; "six": the
# release before ti-gateway-heal and universe-rank joined it, when
# provision.sh services installed those two). Such a build may lack exactly
# these programs (docs/manual/server.md, "Installing a release").
lacks_five="ti-gateway-start ti-gateway-heal universe-rank"
lacks_six="ti-gateway-heal universe-rank"

die() { printf 'ti-release: %s\n' "$*" >&2; exit 1; }
write_line() { printf 'ti-release: %s\n' "$*"; }
usage() { echo "usage: ti-release [--engine | [--auto-only] [--confirm PROGRAM]] <tag> | [--engine] --rollback | --status | --installed | --programs [DIR] | --install" >&2; exit 1; }

sha() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

# class_of PROGRAM: PROGRAM's install class in the one list.
class_of() { printf '%s\n' "$release_programs" | awk -v f="$1" '$1 == f { print $2 }'; }

# The list fails closed: every entry is one program and one known class, and
# no program is listed twice, or nothing runs.
while read -r -a entry; do
  test "${#entry[@]}" -eq 2 || die "the release program list entry '${entry[*]}' is not one program and one class; nothing installed"
  case ${entry[1]} in
    auto | weekend | engine) ;;
    *) die "${entry[0]} has the install class '${entry[1]}', not auto, weekend or engine; nothing installed" ;;
  esac
done <<<"$release_programs"
test -z "$(printf '%s\n' "$programs" | tr ' ' '\n' | sort | uniq -d)" || die "the release program list names a program twice; nothing installed"

# state_entry PATH TYPE [read|digest|program|record|identity] prints "present" for
# the requested file or directory, nothing for absence and fails on links
# or inspection errors. identity returns device:inode for a directory and
# device:inode:SHA-256 for a file (docs/manual/server.md, "The engine snapshot").
# read checks the entire file and digest returns its SHA-256. The program
# option prefixes that digest with the mode of the same open file
# (docs/manual/server.md, "Installing by class"). Both snapshot
# records fit in 256 bytes (at most three named digests). record rejects NUL
# and appends a dot to preserve final newlines and distinguish an empty list
# from absence in shell substitution (server.md, "If a release fails part way").
state_entry() {
  python3 -I -c '
import os, stat, sys
try:
    info = os.lstat(sys.argv[1])
except FileNotFoundError:
    sys.exit(0)
matches = {"file": stat.S_ISREG, "directory": stat.S_ISDIR}
if not matches[sys.argv[2]](info.st_mode):
    sys.exit(1)
if sys.argv[3] == "identity" and sys.argv[2] == "directory":
    print(f"{info.st_dev}:{info.st_ino}")
    sys.exit(0)
if sys.argv[3] in ("read", "digest", "program", "record", "identity"):
    digest = None
    if sys.argv[3] in ("digest", "program", "identity"):
        import hashlib
        digest = hashlib.sha256()
    fd = os.open(sys.argv[1], os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as f:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode):
            sys.exit(1)
        if sys.argv[3] == "record":
            raw = f.read(257)
            if len(raw) > 256 or b"\0" in raw:
                sys.exit(1)
            sys.stdout.buffer.write(raw + b".")
            sys.exit(0)
        for block in iter(lambda: f.read(65536), b""):
            if digest is not None:
                digest.update(block)
    if digest is not None:
        prefix = f"{info.st_dev}:{info.st_ino}:" if sys.argv[3] == "identity" else ""
        if sys.argv[3] == "program":
            prefix = f"{stat.S_IMODE(info.st_mode):04o} "
        print(prefix + digest.hexdigest())
        sys.exit(0)
print("present")
' "$1" "$2" "${3:-}" 2>/dev/null
}

# dir_identity PATH prints device:inode for a real directory, nothing for
# absence and fails on links, other types or inspection errors
# (docs/manual/server.md, "The engine snapshot").
dir_identity() { state_entry "$1" directory identity; }

# A retry would accept a changed entry as its starting point, so a failed
# recheck needs the owner's inspection (docs/manual/server.md, "The engine snapshot").
snapshot_owner_check="Stop for the owner to check $releases/.engine-before against the installed engine before any retry"
# close_before_owner_line: once the full exit trap exists, close the window
# and remove the lock now, as die_after_put_back does, adding any failure to
# cleanup, so a cleanup ALERT comes before the final line and the owner
# sentence stays last (docs/manual/server.md, "If a release fails part way").
close_before_owner_line() {
  trap '' HUP INT TERM
  trap - EXIT
  close_window || cleanup+=" ALERT: the maintenance window could not be closed."
  cleanup_release full || cleanup+=" ALERT: the release lock could not be removed."
}

# The full exit trap exists once keep_replaced is set with it.
snapshot_changed() {
  local unfinished='' cleanup=''
  if test -n "$state_pending"; then unfinished=" The engine install is still unfinished."; fi
  if test -n "${keep_replaced:-}"; then close_before_owner_line; fi
  die "$1 changed or could not be checked. $2$unfinished$cleanup ${3:-Check the release state before retrying}"
}

# Fail with the first changed or uninspectable path. Check the parent
# before its children so recovery never follows a replaced directory
# after a failed check (docs/manual/server.md, "The engine snapshot").
recheck_engine_snapshot() {
  local parent=$releases/.engine-before snap=$releases/.engine-before/initial got
  if ! got=$(dir_identity "$parent") || test "$got" != "$state_before_id"; then
    printf '%s\n' "$parent"
  elif ! got=$(dir_identity "$snap") || test "$got" != "$state_initial_id"; then
    printf '%s\n' "$snap"
  elif ! got=$(state_entry "$parent/pending" file identity) || test "$got" != "$state_pending"; then
    printf '%s\n' "$parent/pending"
  elif ! got=$(state_entry "$snap/engine-set" file record) || test "$got" != "$state_engine_record"; then
    printf '%s\n' "$snap/engine-set"
  elif ! got=$(state_entry "$snap/checksums.txt" file digest) || test "$got" != "$state_engine_checksums"; then
    printf '%s\n' "$snap/checksums.txt"
  else
    return 0
  fi
  return 1
}

# check_tags DIR [TAG]: DIR/.tags, when there is one, has one well-formed line for
# each program DIR/checksums.txt lists and no other: a lost line would
# otherwise read as a program held back. A line naming this release must
# carry its own digest. In staging the list is required and TAG gives the
# release name (server.md, Installing by class).
check_tags() {
  local own=${2:-} tags
  # A link, a non-regular entry or one that cannot be read to the end is
  # never treated as absent (docs/manual/server.md, "Release state").
  if ! tags=$(state_entry "$1/.tags" file read); then
    echo "cannot verify $1/.tags as a readable regular file" >&2
    return 1
  fi
  if test "$#" = 1; then
    test -n "$tags" || return 0
    own=$(basename "$1") || return 1
  fi
  if test -z "$tags"; then
    echo "the tag list $1/.tags is missing" >&2
    return 1
  fi
  awk -v own="$own" 'NR == FNR { want[$2] = $1; next }
    NF != 3 || !($1 in want) || seen[$1]++ || $2 !~ /^[A-Za-z0-9._-]+$/ || ($3 != "none" && ($3 !~ /^[0-9a-f]+$/ || length($3) != 64)) { bad = 1 }
    $2 == own && $3 "" != want[$1] { bad = 1 }
    END { for (p in want) if (!(p in seen)) bad = 1; exit bad }' "$1/checksums.txt" "$1/.tags" && return 0
  echo "the tag list $1/.tags is damaged" >&2
  return 1
}

# check_dir DIR [strict|inventory]: every program DIR/checksums.txt lists is a known
# program, present and matching, and all are listed; only the hand-installed
# build (initial) may lack one, so a lost line cannot mix two builds. A build
# saved by an older ti-release (its .programs marker: none for five programs,
# "six" for six) is still valid when it is not "strict" and lacks only the
# programs that release did not carry (lacks_five, lacks_six), whether or not
# its checksums.txt lists them: the six-program ti-release kept an
# eight-program release's whole checksums.txt but only its own six files, so
# such a program whose file is absent is not carried. Every program it holds
# is still checked. A freshly fetched release ("strict") must list
# every program, and is saved with the marker "eight", so a full build that
# loses a line is damaged, not old. A five-program build is put back only
# after a failed upgrade (the starter installed before it is restored); a
# deliberate rollback to one is refused. An unknown marker is refused.
check_dir() {
  local dir=$1 strict=${2:-} p want got n=0 carried='' may_lack='' marker='' unknown
  { test ! -L "$dir/checksums.txt" && test -f "$dir/checksums.txt"; } || { echo "no checksums.txt in $dir" >&2; return 1; }
  unknown=$(awk -v known=" $programs " 'NF != 2 || index(known, " " $2 " ") == 0 || seen[$2]++ || length($1) != 64 || $1 !~ /^[0-9a-f]+$/ {
    print ($2 == "" ? "(a line with no name)" : $2)
  }' "$dir/checksums.txt") || return 1
  test -z "$unknown" || { echo "checksums.txt in $dir has an invalid entry for $unknown" >&2; return 1; }
  if test "$strict" != strict && test "$(basename "$dir")" != initial; then
    test ! -L "$dir/.programs" || return 1
    if test ! -e "$dir/.programs"; then
      may_lack=$lacks_five
    else
      test -f "$dir/.programs" || return 1
      marker=$(cat "$dir/.programs") || return 1
      printf '%s\n' "$marker" | cmp -s - "$dir/.programs" || return 1
      case $marker in
        six) may_lack=$lacks_six ;;
        eight) ;;
        *) echo "$dir/.programs names '$marker', not a build this ti-release knows" >&2; return 1 ;;
      esac
    fi
  fi
  # Only a saved eight-program release can hold these records. The
  # hand-installed snapshot (initial) never has them (server.md, Installing a build).
  if test "$strict" != strict && test "$marker" != eight; then
    local record
    for record in .tags shadow-replay.txt shadow-replay.sha256; do
      if test -e "$dir/$record" || test -L "$dir/$record"; then
        echo "$dir/$record is only valid in a saved eight-program release" >&2
        return 1
      fi
    done
  fi
  for p in $programs; do
    want=$(awk -v f="$p" '$2 == f { print $1 }' "$dir/checksums.txt") || return 1
    test ! -L "$dir/$p" || return 1
    if test -z "$want"; then
      if test "$strict" = inventory && test -e "$dir/$p"; then echo "$p has no checksum" >&2; return 1; fi
      test "$(basename "$dir")" != initial || continue
      case " $may_lack " in *" $p "*) continue ;; esac
      echo "$p is not listed in checksums.txt" >&2
      return 1
    fi
    if test ! -f "$dir/$p"; then
      test ! -e "$dir/$p" || return 1
      case " $may_lack " in *" $p "*) continue ;; esac
      echo "$p is missing" >&2
      return 1
    fi
    got=$(sha "$dir/$p") || return 1
    test "$want" = "$got" || { echo "$p does not match its checksum" >&2; return 1; }
    n=$((n + 1))
    carried="$carried $p"
  done
  test "$n" -gt 0 || { echo "checksums.txt in $dir lists no program" >&2; return 1; }
  check_tags "$dir" || return 1
  if test "$strict" = inventory; then
    local class
    while read -r p class; do
      case "$carried " in *" $p "*) printf '%s %s\n' "$p" "$class" || return 1 ;; esac
    done <<<"$release_programs"
  fi
}

# With a kept directory, report only verified programs. Provisioning must
# hold the shared lock throughout selection (server.md, Installing a build).
if test "${1:-}" = --programs; then
  case $# in
    1) printf '%s\n' "$release_programs" ;;
    2) check_dir "$2" inventory || die "cannot verify the programs in $2" ;;
    *) usage ;;
  esac
  exit 0
fi

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
mode=
tag=
unverified=0
engine=0
auto_only=0
confirm=
asks=0
args=()
for arg in "$@"; do
  if test "$asks" = 1; then confirm=$arg; asks=2; continue; fi
  case $arg in
    --confirm) test "$asks" = 0 || usage; asks=1 ;;
    --engine) test "$engine" = 0 || usage; engine=1 ;;
    --auto-only) test "$auto_only" = 0 || usage; auto_only=1 ;;
    --unverified)
      test "${TI_REHEARSAL:-0}" = 1 || die "--unverified is for the rehearsal container only; this is not it, so nothing was installed"
      test "$unverified" = 0 || usage
      unverified=1 ;;
    *) args+=("$arg") ;;
  esac
done
test "${#args[@]}" -gt 0 || usage
set -- "${args[@]}"
test "$asks" != 1 || usage
if test "$auto_only" = 1 || test "$asks" = 2; then
  test "$engine" = 0 || usage
  case $1 in -*) usage ;; esac
fi
# A version tag names a folder, URL path and bounded BUILD identity
# (docs/manual/server.md, "Installing a build" and "Release state").
valid_tag() {
  [[ $1 =~ ^v[0-9][A-Za-z0-9._-]*$ && $1 != *..* ]] && test "${#1}" -le 64
}
valid_release() { test "$1" = initial || valid_tag "$1"; }

case ${1:-} in
  --install) test "$engine" = 0 && test "$unverified" = 0 && test $# -eq 1 || usage; mode=install ;;
  --rollback) test "$unverified" = 0 && test $# -eq 1 || usage; mode=rollback ;;
  --status) test "$engine" = 0 && test "$unverified" = 0 && test $# -eq 1 || usage; mode=status ;;
  --installed) test "$engine" = 0 && test "$unverified" = 0 && test $# -eq 1 || usage; mode=installed ;;
  "" | -*) usage ;;
  *)
    test $# -eq 1 || usage
    mode=release
    tag=$1
    if ! valid_tag "$tag"; then
      die "'$tag' is not a release tag (a version such as v1.2.3)"
    fi
    ;;
esac


# check_state sets state_current and state_previous to the recorded names,
# state_installing and state_replaced to entry presence, state_pending to
# the mark's identity for --engine or its presence otherwise,
# state_before_id and state_initial_id to the snapshot directory identities
# (invalid for an unsafe .replaced, snapshot directory or engine mark),
# for --engine state_engine_record and state_engine_checksums to the
# snapshot's engine-set record and checksums.txt digest (empty for absence),
# stopping at once, before the problem report, when either cannot be
# inspected, so both are set whenever --engine passes check_state,
# and state_recovery to the verified build after an interrupted
# move, if any (docs/manual/server.md, "Release state"). On error --status
# reports the problem and continues where safe, --installed reports it and
# clears both names so all tags are unknown, and install and rollback stop
# before changes. Read each name once, under the lock for writes. Only absence
# means no build. Check raw lines before substitution loses NULs or newlines.
check_state() {
  local name value problem='' saved folder moved links links_status line pending_mode=''
  state_recovery=
  # Never consult records, locks or kept copies through a redirected store.
  if test -L "$releases"; then
    problem="$releases is a symbolic link"
    case $mode in
      status) write_line "$problem"; exit 0 ;;
      installed) printf 'ti-release: %s\n' "$problem" >&2; state_current='' state_previous=''; return ;;
      *) die "$problem. Nothing installed. Check the release directory" ;;
    esac
  fi
  for name in current previous; do
    if ! value=$(python3 -I -c '
import os, re, stat, sys
path = sys.argv[1]
try:
    info = os.lstat(path)
except FileNotFoundError:
    sys.exit(0)
if not stat.S_ISREG(info.st_mode):
    sys.exit(1)
fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
with os.fdopen(fd, "rb") as f:
    if not stat.S_ISREG(os.fstat(fd).st_mode):
        sys.exit(1)
    line = f.read(66)
if not re.fullmatch(rb"[A-Za-z0-9._-]{1,64}\n?", line):
    sys.exit(1)
sys.stdout.buffer.write(line)
' "$releases/$name" 2>/dev/null) || { test -n "$value" && ! valid_release "$value"; }; then
      problem="${problem:+$problem, }malformed $releases/$name"
      value=
    elif test -n "$value"; then
      if ! folder=$(state_entry "$releases/$value" directory); then
        problem="${problem:+$problem, }malformed $releases/$value"
        value=
      elif test -n "$folder" && ! state_entry "$releases/$value/.tags" file read >/dev/null; then
        problem="${problem:+$problem, }malformed $releases/$value/.tags"
        value=
      fi
    fi
    printf -v "state_$name" '%s' "$value"
  done
  # The mark, like the move lists below, is never taken as absent when it
  # cannot be read to the end (docs/manual/server.md, "Release state").
  if ! state_installing=$(state_entry "$releases/installing" file read); then
    problem="${problem:+$problem, }malformed $releases/installing"
  fi
  # Rollback and install read the move lists in every mode, and recovery
  # renames moved.next into moved, so a link, an unstatable entry or a list
  # that cannot be read to the end is refused here too, never taken as
  # absent (docs/manual/server.md, "Release state").
  if ! moved=$(state_entry "$releases/moved" file read); then
    problem="${problem:+$problem, }malformed $releases/moved"
  fi
  if ! state_entry "$releases/moved.next" file read >/dev/null; then
    problem="${problem:+$problem, }malformed $releases/moved.next"
  fi
  if ! state_entry "$releases/moved.done" file read >/dev/null; then
    problem="${problem:+$problem, }malformed $releases/moved.done"
  fi
  if ! state_replaced=$(state_entry "$releases/.replaced" directory); then
    problem="${problem:+$problem, }malformed $releases/.replaced"
    state_replaced=invalid
  fi
  # The engine snapshot put back after an unfinished --engine install is
  # never reached through a link, nor taken from a non-directory: a foreign
  # engine set would be installed as the engine from before
  # (docs/manual/server.md, "Release state").
  if ! state_before_id=$(dir_identity "$releases/.engine-before"); then
    state_before_id=invalid
    state_initial_id=invalid
    state_pending=invalid
    problem="${problem:+$problem, }malformed $releases/.engine-before"
  else
    # Both status lines need the same decision. Only a clean absence
    # rules out an unfinished install (server.md, "Release state").
    if test "$engine" = 1; then pending_mode=identity; fi
    if ! state_pending=$(state_entry "$releases/.engine-before/pending" file "$pending_mode"); then
      state_pending=invalid
      problem="${problem:+$problem, }malformed $releases/.engine-before/pending"
    fi
    if ! state_initial_id=$(dir_identity "$releases/.engine-before/initial"); then
      state_initial_id=invalid
      problem="${problem:+$problem, }malformed $releases/.engine-before/initial"
    elif test "$engine" = 1; then
      # Absence is comparable even for older snapshots. Only put_back
      # requires a whole record (docs/manual/server.md, "The engine snapshot").
      local snap=$releases/.engine-before/initial
      state_engine_record=$(state_entry "$snap/engine-set" file record) || snapshot_changed "$snap/engine-set" "Nothing installed."
      state_engine_checksums=$(state_entry "$snap/checksums.txt" file digest) || snapshot_changed "$snap/checksums.txt" "Nothing installed."
    fi
  fi
  # A link directly in releases is refused in every mode: the prune's rm -rf
  # and writes into a build folder or .engine-before would follow it
  # (docs/manual/server.md, "Release state"). The scan itself decides: it
  # exits 3 when it found one and prints each name escaped, so no name is
  # lost to line splitting.
  links=$(python3 -I -c '
import os, stat, sys
try:
    entries = os.scandir(sys.argv[1])
except (FileNotFoundError, NotADirectoryError):
    sys.exit(0)
found = False
with entries:
    for entry in entries:
        if stat.S_ISLNK(entry.stat(follow_symlinks=False).st_mode):
            found = True
            print("malformed " + os.path.join(sys.argv[1], entry.name.encode("unicode_escape").decode("ascii")))
sys.exit(3 if found else 0)
' "$releases" 2>/dev/null) && links_status=0 || links_status=$?
  if test "$links_status" = 3 && test -n "$links"; then
    while IFS= read -r line; do
      problem="${problem:+$problem, }$line"
    done <<<"$links"
  elif test "$links_status" != 0; then
    problem="${problem:+$problem, }cannot check saved builds in $releases"
  fi
  if test -e "$releases" && test ! -d "$releases"; then
    problem="$releases is not a directory"
  elif test -z "$problem" && test -z "$state_current"; then
    if test -n "$state_previous"; then
      problem="inconsistent release state in $releases: current is missing but previous exists"
    elif test -n "$state_installing"; then
      problem="inconsistent release state in $releases: current and previous are missing but installing exists"
    elif test -n "$moved"; then
      problem="inconsistent release state in $releases: current and previous are missing but moved exists"
    elif ! saved=$(python3 -I -c '
import os, re, stat, sys
try:
    entries = os.scandir(sys.argv[1])
except FileNotFoundError:
    if sys.argv[2] in ("status", "installed"):
        sys.exit(0)
    raise
with entries:
    for entry in entries:
        if re.fullmatch(r"[A-Za-z0-9._-]{1,64}", entry.name):
            mode = entry.stat(follow_symlinks=False).st_mode
            if stat.S_ISDIR(mode) or stat.S_ISLNK(mode):
                print(entry.name)
' "$releases" "$mode" 2>/dev/null); then
      problem="cannot check saved builds in $releases"
    else
      while IFS= read -r name; do
        if valid_release "$name"; then
          problem="inconsistent release state in $releases: current and previous are missing but a saved build exists ($releases/$name)"
          break
        fi
      done <<<"$saved"
    fi
  elif test -z "$problem" && test "$state_current" = "$state_previous" && test -n "$state_installing"; then
    if ! state_recovery=$(recovery_build "$releases/installing"); then
      problem="malformed $releases/installing"
    fi
  fi
  if test -n "$problem"; then
    case $mode in
      status) write_line "$problem" ;;
      installed) printf 'ti-release: %s\n' "$problem" >&2; state_current='' state_previous='' ;;
      *) die "$problem; nothing changed. Check the disk, file permissions, installed programs and saved builds before restoring the records" ;;
    esac
  fi
}

# kept_tag: the tag of the build kept at .replaced: the TAG note beside it, or,
# when the note is missing, the one named build (current or previous) whose
# folder is missing, since only those two folders survive a prune and a run
# that dies between the rename and the note leaves exactly one missing. Two
# missing folders are ambiguous, so no tag is guessed. Only a run installing a
# tag moves that tag's folder to .replaced, after releases/installing names
# that tag and before the note, so the missing folder is named only when
# installing is a readable regular file naming it as the destination; with no
# such record no tag is guessed (fail closed, docs/manual/server.md, "If a
# release fails part way").
kept_tag() {
  local t cur=$state_current prev=$state_previous missing='' to
  t=$(cat "$releases/.replaced/TAG" 2>/dev/null || true)
  if test -n "$t"; then printf '%s' "$t"; return; fi
  if test -n "$prev" && test ! -d "$releases/$prev"; then missing=$prev; fi
  if test -n "$cur" && test "$cur" != "$prev" && test ! -d "$releases/$cur"; then
    if test -n "$missing"; then
      printf 'not recorded (current %s and previous %s are both missing)' "$cur" "$prev"
      return
    fi
    missing=$cur
  fi
  if test -n "$missing"; then
    to=''
    if test -f "$releases/installing" && test ! -L "$releases/installing"; then
      to=$(head -n 1 "$releases/installing" 2>/dev/null | awk '{ print $2 }' || true)
    fi
    if test "$to" != "$missing"; then missing=''; fi
  fi
  if test -n "$missing"; then
    printf 'probably %s, whose folder is missing' "$missing"
  else
    printf 'not recorded'
  fi
}

# Validate the raw identity before shell substitution can discard bytes
# (docs/manual/server.md, "Installing a build"). Accept one ASCII line,
# with an optional final newline, bounded for backup filenames. Return 1
# for a missing or invalid identity and 2 for a failed inspection.
valid_build_identity() {
  local count
  test -f "$1" || return 1
  count=$(wc -c <"$1") || return 2
  test "$count" -le 65 || return 1
  count=$(wc -l <"$1") || return 2
  test "$count" -le 1 || return 1
  count=$(LC_ALL=C awk 'END {print NR}' "$1") || return 2
  test "$count" -eq 1 || return 1
  count=$(LC_ALL=C tr -d 'A-Za-z0-9._\n-' <"$1" | wc -c) || return 2
  test "$count" -eq 0 || return 1
  LC_ALL=C grep -qx '[A-Za-z0-9._-]\{1,64\}' "$1" || { test "$?" = 1 && return 1; return 2; }
}

# same_engine DIR [IDENTITY]: the engine build in DIR is the installed one:
# the installed BUILD is valid and names IDENTITY (default: DIR's name, or the
# hand-installed build's own BUILD), and the ti-engine bytes are equal. An
# unreadable or invalid identity cannot establish a mismatch. Return 1
# for a mismatch, 2 for uncertainty (server.md, Installing by class).
same_engine() {
  local want=${2:-${1##*/}} installed
  if test "$want" = initial; then
    valid_build_identity "$1/BUILD" && want=$(cat "$1/BUILD") || return 2
  fi
  valid_build_identity "$bin/BUILD" && installed=$(cat "$bin/BUILD") || return 2
  test "$installed" = "$want" && cmp -s "$bin/ti-engine" "$1/ti-engine"
}

# operator_source [DIR IDENTITY]: the folder that holds the installed engine's
# own operator, matching its checksum: DIR (a fetched release), else the
# current or the previous build. The hand-installed build (initial) is a copy
# of whatever was in bin, so its operator counts only when its build stamp is
# the engine's. Only 1 proves no source. A failed inspection leaves the
# full install to check again (docs/manual/server.md, "Installing by class").
operator_source() {
  local d name result=1
  if test "$#" -eq 2; then
    if same_engine "$1" "$2"; then
      if operator_intact "$1"; then printf '%s\n' "$1"; return 0; fi
      result=2
    elif test "$?" != 1; then
      result=2
    fi
  fi
  for name in current previous; do
    d=$(build_named "$name") || { result=2; continue; }
    test -n "$d" || continue
    d=$releases/$d
    if test "${d##*/}" = initial; then
      same_stamp "$d/operator" || { test "$?" = 1 || result=2; continue; }
    fi
    same_engine "$d" || { test "$?" = 1 || result=2; continue; }
    operator_intact "$d" || { result=2; continue; }
    printf '%s\n' "$d"
    return 0
  done
  return "$result"
}
operator_intact() {
  local got want
  test -f "$1/operator" && got=$(sha "$1/operator") && test -n "$got" &&
    want=$(awk '$2 == "operator" { print $1 }' "$1/checksums.txt") && test "$got" = "$want"
}

# build_stamp FILE prints the one distinct linker identity and returns 0.
# On failure it returns 1 and prints the reason (none, malformed, or more
# than one distinct stamp) only when the file was readable and its stamps
# were judged; an unreadable file or a failed tr, grep, sed or sort step
# returns 1 with no output (docs/manual/server.md, "Installing a build").
# Check the status before using the output. Keep provision.sh and release.sh
# in step.
build_stamp() {
  local -x LC_ALL=C
  local stamps malformed values
  test -r "$1" || return 1
  # Keep the byte before the symbol. Append an invalid byte before grep
  # can turn an unterminated final value into a complete line.
  # shellcheck disable=SC2020  # each delimiter byte becomes a newline
  stamps=$(
    { tr '\000\t\r "'"'"'`' '\n\n\n\n\n\n\n' <"$1" && printf '!\n'; } |
      { grep -aoE '.?buildinfo\.Version=.*' || test "$?" -eq 1; }
  ) || return 1
  if test -z "$stamps"; then echo none; return 1; fi
  malformed=$(printf '%s\n' "$stamps" |
    { grep -vxE '[^A-Za-z0-9_]?buildinfo\.Version=[A-Za-z0-9._-]{1,64}' || test "$?" -eq 1; }
  ) || return 1
  if test -n "$malformed"; then echo malformed; return 1; fi
  values=$(printf '%s\n' "$stamps" | sed 's/^.*=//' | sort -u) || return 1
  case $values in
    "") return 1 ;;
    *$'\n'*) echo 'more than one distinct stamp'; return 1 ;;
  esac
  printf '%s\n' "$values"
}
# same_stamp OPERATOR: OPERATOR, the installed engine and BUILD are one build.
# Return 1 if a stamp was rejected with a reason or the identities differ.
# Return 2 if a stamp could not be inspected (no reason) or BUILD is invalid
# or unreadable (docs/manual/server.md, "Installing by class").
same_stamp() {
  local op eng installed
  op=$(build_stamp "$1") || { test -n "$op" || return 2; return 1; }
  eng=$(build_stamp "$bin/ti-engine") || { test -n "$eng" || return 2; return 1; }
  test "$op" = "$eng" || return 1
  valid_build_identity "$bin/BUILD" && installed=$(cat "$bin/BUILD") || return 2
  test "$eng" = "$installed"
}

# engine_set_changed: the installed engine, operator or BUILD differs from the
# copy keep_engine made before the last --engine install. An unreadable
# or nonregular entry counts as changed (server.md, "If a release fails part way").
engine_set_changed() {
  local f a b
  for f in ti-engine operator BUILD; do
    a=$(state_entry "$bin/$f" file digest) || return 0
    b=$(state_entry "$releases/.engine-before/initial/$f" file digest) || return 0
    test "$a" = "$b" || return 0
  done
  return 1
}

# read_engine_set DIR: DIR/engine-set, the record keep_engine writes last in
# its snapshot, is a regular file of exactly three lines, "ti-engine X",
# "operator X" and "BUILD X" in that order, each X a SHA-256 or "absent" (not
# kept); set_engine, set_operator and set_build get the three. Anything else
# fails, so a snapshot without a whole record is never trusted
# (docs/manual/server.md, "If a release fails part way").
read_engine_set() {
  local record n1 n2 n3 v
  set_engine='' set_operator='' set_build=''
  record=$(state_entry "$1/engine-set" file record) || return 1
  { read -r n1 set_engine && read -r n2 set_operator && read -r n3 set_build; } <<<"$record" || return 1
  test "$n1 $n2 $n3" = "ti-engine operator BUILD" || return 1
  for v in "$set_engine" "$set_operator" "$set_build"; do
    test "$v" = absent && continue
    test "${#v}" = 64 || return 1
    case $v in *[!0-9a-f]*) return 1 ;; esac
  done
  engine_record_matches "$record"
}

# Compare the exact bytes with the values parsed by read_engine_set
# (server.md, "If a release fails part way").
engine_record_matches() {
  local expected
  printf -v expected 'ti-engine %s\noperator %s\nBUILD %s\n' "$set_engine" "$set_operator" "$set_build" || return 1
  test "$1" = "$expected."
}

# Read the snapshot identity and its digest together. Status takes no lock,
# so a later open could print another snapshot's unchecked BUILD (server.md,
# "If a release fails part way"). Validate the raw bytes before substitution.
snapshot_identity() {
  python3 -I -c '
import hashlib, os, re, stat, sys
path = sys.argv[1]
if not stat.S_ISREG(os.lstat(path).st_mode):
    sys.exit(1)
fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
with os.fdopen(fd, "rb") as f:
    if not stat.S_ISREG(os.fstat(fd).st_mode):
        sys.exit(1)
    raw = f.read(66)
if not re.fullmatch(rb"[A-Za-z0-9._-]{1,64}\n?", raw):
    sys.exit(1)
print(hashlib.sha256(raw).hexdigest(), raw.rstrip(b"\n").decode("ascii"))
' "$1" 2>/dev/null
}

# Keep the parsed record and its exact list in the caller for recovery.
# A failed check sets engine_problem. Status supplies the digest of the BUILD
# it read (server.md, "If a release fails part way").
check_engine_set() {
  if ! read_engine_set "$1"; then
    engine_problem="has no whole, readable engine-set record (an older ti-release made it, or the record was lost or damaged), so it cannot say what it holds; do not restore from it by hand: roll forward with sudo ti-release --engine <tag> at the approved fresh run"
    return 1
  fi
  set_sums=''
  if test "$set_engine" != absent; then set_sums+="$set_engine  ti-engine"$'\n'; fi
  if test "$set_operator" != absent; then set_sums+="$set_operator  operator"$'\n'; fi
  engine_problem=$(engine_set_problem "$@") && test -z "$engine_problem"
}

# Check every file against the parsed record before reading checksums.txt.
# Only an engine can have an operator (server.md, "If a release fails part way").
engine_set_problem() {
  local d=$1 f want a got
  if test "$set_engine" = absent && test "$set_operator" != absent; then
    echo "has an engine-set that records an operator but no ti-engine (an operator is kept only beside an engine), so it is damaged"
    return 0
  fi
  for f in ti-engine operator BUILD; do
    case $f in ti-engine) want=$set_engine ;; operator) want=$set_operator ;; BUILD) want=$set_build ;; esac
    a=a
    test "$f" != operator || a=an
    if test -L "$d/$f"; then
      echo "is damaged: its $f is a symbolic link, so it cannot be checked"
      return 0
    elif test "$f" = BUILD && test -n "${3:-}"; then
      if test ! -f "$d/$f" || test "$want" != "$3"; then
        echo "holds a BUILD that does not match its engine-set, so it is damaged"
        return 0
      fi
    elif test "$want" = absent; then
      if test -e "$d/$f"; then echo "holds $a $f its engine-set records as not kept, so it is damaged"; return 0; fi
    elif test "$mode" = status; then
      got=$(state_entry "$d/$f" file digest) && test "$got" = "$want" || return 1
    elif test ! -f "$d/$f"; then
      echo "has lost the $f its engine-set records, so it is damaged"
      return 0
    elif ! got=$(sha "$d/$f") || test "$got" != "$want"; then
      echo "holds $a $f that does not match its engine-set, so it is damaged"
      return 0
    fi
  done
  if test "${2:-}" = checksums; then
    # Status needs only the exact comparison. Never reopen the unlocked
    # path to diagnose a mismatch (server.md, "If a release fails part way").
    if test "$mode" = status; then
      got=$(state_entry "$d/checksums.txt" file record) && test "$got" = "$set_sums." || return 1
    elif test -L "$d/checksums.txt" || test ! -f "$d/checksums.txt"; then
      echo "has no readable checksums.txt, so it cannot say which engine was there before this install"
    elif ! printf '%s' "$set_sums" | cmp -s - "$d/checksums.txt"; then
      # Only diagnose the mismatch. Even a matching pair of digests does
      # not excuse extra lines (server.md, "If a release fails part way").
      local damage="has a missing or damaged checksums.txt"
      for f in ti-engine operator; do
        if test "$f" = ti-engine; then want=$set_engine; else want=$set_operator; fi
        if ! got=$(awk -v f="$f" '$2 == f { print $1 }' "$d/checksums.txt"); then
          echo "has no readable checksums.txt, so it cannot say which engine was there before this install"
          return 0
        fi
        if test "$f" = ti-engine && test -z "$got"; then
          if test "$want" = absent; then
            echo "has no ti-engine but its checksums.txt is not empty or it holds an operator (each is kept only beside an engine), so it is damaged and cannot be trusted"
          else
            echo "$damage: it holds a ti-engine its checksums.txt does not list, so it cannot be checked"
          fi
          return 0
        fi
        test "$want" != absent || want=''
        if test "$got" != "$want"; then
          echo "$damage: its engine-set and checksums.txt disagree about its $f, so it cannot be trusted"
          return 0
        fi
      done
      echo "$damage"
    fi
  fi
}

# say_proved ENGINE CURRENT SOURCE: operator matches the engine; it is held back
# unless the current build is the one that has both, or the hand-installed one
# (initial), or there is none.
say_proved() {
  case $2 in
    "" | initial | "$3") echo "$1, in step with the engine" ;;
    *) echo "held back on the engine's build ($1), not $2's" ;;
  esac
}

# operator_state: one line on which build operator is on, for --status and the
# end of an install. It claims the engine's build only when a kept build or, with
# none to compare, the two programs' build stamps prove it, and warns
# otherwise. An uninspectable engine mark or an unfinished --engine install
# that replaced something comes first, since BUILD cannot then be trusted
# (docs/manual/server.md, "Installing a release").
operator_state() {
  local eng=unknown cur src name d hand see="(docs/manual/server.md, Installing a release)"
  if test "$state_pending" = invalid || test -L "$releases/.engine-before" || { test -n "$state_pending" &&
    { test -L "$releases/.engine-before/initial" || engine_set_changed; }; }; then
    echo "WARNING: an --engine install did not finish (or is running now), so ti-engine, operator and BUILD may be from different builds; do not approve a fresh run until sudo ti-release --engine <tag> completes $see"
    return 0
  fi
  if valid_build_identity "$bin/BUILD"; then eng=$(cat "$bin/BUILD"); fi
  cur=$(current_build)
  if test ! -f "$bin/operator"; then echo "no operator is installed; --engine installs it with its engine"; return 0; fi
  hand="installed by hand beside the engine ($eng), UNPROVED: its own build is not recorded; compare the two before approving a fresh run $see"
  if src=$(operator_source); then
    if cmp -s "$bin/operator" "$src/operator"; then
      say_proved "$eng" "$cur" "${src##*/}"
      return 0
    fi
  elif test "$?" != 1; then
    echo "WARNING: UNPROVED: could not verify the operator source for the engine ($eng); compare the two before approving a fresh run $see"
    return 0
  fi
  for name in current previous; do
    d=$(build_named "$name")
    if test -n "$d" && cmp -s "$bin/operator" "$releases/$d/operator" && ! cmp -s "$bin/ti-engine" "$releases/$d/ti-engine"; then
      echo "WARNING: $d's, but the engine is $eng; do not approve a fresh run with it until they match $see"
      return 0
    fi
  done
  if test -z "$src" && same_stamp "$bin/operator"; then say_proved "$eng" "$cur" ""; return 0; fi
  if test -z "$cur"; then echo "$hand"; return 0; fi
  if { test "$cur" = initial || test "$state_previous" = initial; } &&
    cmp -s "$bin/operator" "$releases/initial/operator" && cmp -s "$bin/ti-engine" "$releases/initial/ti-engine"; then
    if test "$cur" = initial; then echo "$hand"; else echo "held back, not $cur's: $hand"; fi
    return 0
  fi
  echo "WARNING: UNPROVED: no kept build holds this operator with the engine ($eng); compare the two before approving a fresh run $see"
}

# Each build this ti-release installs keeps, in .tags, every program as it was
# installed once that install was done: a "program tag sha256" line each, with
# the tag "unknown" when none is shown and the sha256 "none" when the program
# was not installed. A program that install left alone (a weekend program under
# --auto-only) keeps its own older tag there, so the build does not carry it
# (held_back). It is written before releases/current names the build
# (docs/manual/server.md, "Installing by class").

# recorded DIR PROGRAM: PROGRAM's "tag sha256" in the build DIR: its .tags
# line or, for a build from before .tags, which installed all it carries, its
# folder's name and checksum (the hand-installed build has no tag). Empty when
# DIR says nothing of PROGRAM or says it twice.
recorded() {
  local name=${1##*/}
  # Status can ask before check_dir (server.md, Installing by class).
  test ! -L "$1/.tags" || return 0
  if test -e "$1/.tags"; then
    test -f "$1/.tags" || return 0
    awk -v f="$2" '$1 == f { n++; line = $2 " " $3 } END { if (n == 1) print line }' "$1/.tags" 2>/dev/null || true
    return 0
  fi
  if test "$name" = initial; then name=unknown; fi
  test -f "$1/$2" || return 0
  awk -v f="$2" -v t="$name" '$2 == f { n++; line = t " " $1 } END { if (n == 1) print line }' "$1/checksums.txt" 2>/dev/null || true
}

# held_back DIR PROGRAM: the install of the build DIR left PROGRAM on another
# build. The engine class is judged by its own rules (operator_source), never
# by this.
held_back() {
  local had
  test -e "$1/.tags" && test "$(class_of "$2")" != engine || return 1
  had=$(recorded "$1" "$2")
  test "${had%% *}" != "${1##*/}"
}

# tag_of PROGRAM: the release tag the installed PROGRAM is on, or unknown. The
# installed bytes decide: a tag is said only when a kept build records it with
# this very sha256, or its own checksums do, so an install that was cut short,
# a hand copy or a lost record gives unknown, never a wrong tag.
tag_of() {
  local now d had
  if test -f "$bin/$1" && now=$(sha "$bin/$1" 2>/dev/null) && test -n "$now"; then
    for d in "$state_current" "$state_previous"; do
      test -n "$d" || continue
      had=$(recorded "$releases/$d" "$1")
      if test "${had#* }" = "$now" && test "${had%% *}" != unknown; then printf '%s\n' "${had%% *}"; return 0; fi
      if test "$d" != initial && test "$(awk -v f="$1" '$2 == f { print $1 }' "$releases/$d/checksums.txt" 2>/dev/null)" = "$now"; then
        printf '%s\n' "$d"
        return 0
      fi
    done
  fi
  echo unknown
}

# moved_list FILE: the programs FILE lists; fails unless it is whole: as many
# as its first line says, each one known and named once. A list cut short would
# leave programs behind with nothing said.
moved_list() {
  test -f "$1" || return 1
  awk -v known="$programs" '
    BEGIN { n = split(known, k, " "); for (i = 1; i <= n; i++) ok[k[i]] = 1 }
    NR == 1 { if (NF != 3 || $3 !~ /^[1-9][0-9]*$/) exit 1; want = $3; next }
    NF != 1 || !ok[$1] || seen[$1]++ { exit 1 }
    { got++; list = list $1 "\n" }
    END { if (NR == 0 || got + 0 != want + 0) exit 1; printf "%s", list }' "$1"
}

# recovery_build FILE prints the other build in FILE, or succeeds silently
# if its folder is missing. It fails on a link, an incomplete list, a header
# other than two valid names (one current) and a count in the written format,
# or a saved build it cannot verify (docs/manual/server.md, "Release state").
# Check both names before using either as a path. Install and rollback record
# the build they leave in previous before writing current. Equal records and
# a move between those builds mean the run died between writes with the other
# build installed. An install finding equal records removes previous before
# marking such a move (docs/manual/server.md, "Installing by class").
recovery_build() {
  local from to count other folder
  test ! -L "$1" && moved_list "$1" >/dev/null && read -r from to count <"$1" || return 1
  valid_release "$from" && valid_release "$to" || return 1
  printf '%s %s %s\n' "$from" "$to" "$count" | cmp -s - <(head -n 1 "$1") || return 1
  case $state_current in "$from") other=$to ;; "$to") other=$from ;; *) return 1 ;; esac
  if ! folder=$(state_entry "$releases/$other" directory); then
    echo "cannot verify $releases/$other as a real directory" >&2
    return 1
  fi
  test -n "$folder" || return 0
  check_dir "$releases/$other" || return 1
  printf '%s\n' "$other"
}

current_build() { printf '%s\n' "${state_recovery:-$state_current}"; }

# build_named current|previous: the build that name stands for, with current as
# current_build reads it.
build_named() { if test "$1" = current; then current_build; else printf '%s\n' "$state_previous"; fi; }

# class_flag FILE: " --auto-only" when the list FILE (releases/installing or
# moved) is whole and names no weekend program, else nothing. A printed command
# carries it, so following it never moves the weekend programs a run left alone
# (docs/manual/server.md, "Installing by class").
class_flag() {
  local had p
  had=$(moved_list "$1") || return 0
  for p in $had; do
    if test "$(class_of "$p")" = weekend; then return 0; fi
  done
  printf ' --auto-only'
}

# finish_flag: the flag of the command that finishes the run under way.
finish_flag() { if test "$engine" = 1; then printf ' --engine'; else class_flag "$releases/installing"; fi; }

# --installed: one "program tag" line each, the list deploy/auto_install.py
# reads; it refuses an auto or weekend program whose tag is unknown.
# warn_tags: in the read-only modes, say when a recorded build's .tags fails
# its check, since the tags read from it may be wrong, and fail; --installed
# then reports every tag unknown, as for any bad state (docs/manual/server.md,
# "Installing by class" and "Release state").
warn_tags() {
  local d damaged=0
  for d in "$state_current" "$state_previous"; do
    test -n "$d" && test -d "$releases/$d" || continue
    if ! check_tags "$releases/$d" 2>/dev/null; then
      printf 'ti-release: WARNING: the tag list %s/.tags is damaged, so the tags it records may be wrong (docs/manual/server.md, Installing by class)\n' "$releases/$d" >&2
      damaged=1
    fi
  done
  return "$damaged"
}

if test "$mode" = installed; then
  check_state
  warn_tags || { state_current='' state_previous=''; }
  for p in $programs; do printf '%s %s\n' "$p" "$(tag_of "$p")"; done
  exit 0
fi

if test "$mode" = status; then
  check_state
  warn_tags || true
  echo "current: $(current_build)"
  echo "previous: $state_previous"
  echo "tag of each program:"
  for p in $programs; do
    if test -L "$bin/$p" && test "$(class_of "$p")" = engine; then
      echo "  $p: unknown"
    else
      echo "  $p: $(tag_of "$p")"
    fi
  done
  if installed_build=$(snapshot_identity "$bin/BUILD"); then echo "engine: ${installed_build#* }"; else echo "engine: invalid"; fi
  if test "$state_before_id" = invalid || test -L "$releases/.engine-before" || test -L "$releases/.engine-before/initial"; then
    echo "engine before last --engine: invalid"
  elif test -d "$releases/.engine-before"; then
    # BUILD can survive a partial removal. Only a whole snapshot names the
    # engine before; an older snapshot without engine-set still says invalid
    # until the next --engine (server.md, "If a release fails part way").
    before=$releases/.engine-before/initial
    if saved_build=$(snapshot_identity "$before/BUILD") &&
      check_engine_set "$before" checksums "${saved_build%% *}"; then
      echo "engine before last --engine: ${saved_build#* }"
    else
      echo "engine before last --engine: invalid"
    fi
  else
    echo "engine before last --engine: none"
  fi
  # Status takes no lock. A change while reading the identities makes both
  # the mark and the operator match uncertain (server.md, "Release state").
  if test "$state_pending" != invalid && { test -L "$releases/.engine-before" ||
    ! pending_now=$(state_entry "$releases/.engine-before/pending" file) || test "$pending_now" != "$state_pending"; }; then
    state_pending=invalid
  fi
  if test -n "$state_pending"; then
    echo "engine install: UNFINISHED (or running now, if the lock below is held by a live run); run sudo ti-release --engine <tag> again at the approved fresh run (docs/manual/server.md, If a release fails part way)"
  fi
  if test -n "$state_installing"; then
    echo "programs install: UNFINISHED (or running now, if the lock below is held by a live run); --rollback is refused until sudo ti-release$(class_flag "$releases/installing") <tag> completes (docs/manual/server.md, Installing by class)"
  fi
  echo "operator: $(operator_state)"
  lock_stale=0
  if test -d "$releases/.lock"; then
    lpid=$(cat "$releases/.lock/pid" 2>/dev/null || true)
    lmod=$(stat -c %Y "$releases/.lock" 2>/dev/null || stat -f %m "$releases/.lock" 2>/dev/null || echo "")
    lage=unknown
    if test -n "$lmod"; then lage="$(($(date +%s) - lmod))s"; fi
    if test -z "$lpid"; then
      lstate="pid unknown"
    elif test ! -d "$proc/$lpid"; then
      lstate="pid $lpid is not running: a stale lock; see the runbook before removing it"
    else
      # The release runs as root, so a plain user cannot signal it (kill -0
      # would fail): look at the process table instead, and at what the pid
      # runs, since a dead release's pid may have been given to another program.
      # Either installer can hold the lock (server.md, Installing a build).
      # argv[0] names the installer, or, when it is a shell, the first word after
      # the shell's options does: -o, -O (also +o, +O, and a short-option
      # cluster ending in o or O such as -euo), --rcfile and --init-file take
      # the next word as their argument, -c runs a command string (no script), and
      # a later word never counts, so a script that merely names ti-release
      # in its arguments is not the release.
      a0=""
      rel=0
      {
        IFS= read -r -d '' a0 || true
        case ${a0##*/} in
          ti-release | release.sh | provision.sh) rel=1 ;;
          bash | sh | dash)
            w=""
            skip=0
            while IFS= read -r -d '' w || [ -n "$w" ]; do
              if test "$skip" = 1; then skip=0; w=""; continue; fi
              case $w in
                --rcfile | --init-file) skip=1 ;;
                [-+]*[oO]) case ${w#?} in *[!A-Za-z]*) ;; *) skip=1 ;; esac ;;
                -c | -[a-zA-Z]*c) break ;;
                -*) ;;
                *)
                  case ${w##*/} in ti-release | release.sh | provision.sh) rel=1 ;; esac
                  break
                  ;;
              esac
              w=""
            done
            ;;
        esac
      } <"$proc/$lpid/cmdline" 2>/dev/null || true
      if test -z "$a0"; then
        lstate="pid $lpid is running (its command line cannot be read)"
      elif test "$rel" = 1; then
        lstate="pid $lpid is running"
      else
        lstate="pid $lpid is another program (pid reused; the lock is stale); see the runbook before removing it"
      fi
    fi
    case $lstate in *stale*) lock_stale=1 ;; esac
    echo "lock: held at $releases/.lock (age $lage, $lstate)"
  else
    echo "lock: none"
  fi
  if test "$state_replaced" = invalid; then
    echo ".replaced: cannot verify a real directory. Leave it in place for the owner"
  elif test -n "$state_replaced"; then
    if test -d "$releases/.lock" && test "$lock_stale" = 0; then
      echo ".replaced: kept build $(kept_tag) at $releases/.replaced; while the lock is held it belongs to the running release and must not be touched"
    elif test -d "$releases/.lock"; then
      echo ".replaced: kept build $(kept_tag) at $releases/.replaced, left by a run that died; clear the lock as the runbook says, then move .replaced by hand"
    else
      echo ".replaced: kept build $(kept_tag) at $releases/.replaced (blocks the next run until moved)"
    fi
  else
    echo ".replaced: none"
  fi
  found=0
  for d in "$releases"/.rescue-*; do
    test -e "$d" || continue
    echo "rescue: $d (a kept copy; never blocks a run)"
    found=1
  done
  test "$found" = 1 || echo "rescue: none"
  found=0
  for d in "$releases"/.aside-*; do
    test -e "$d" || continue
    echo "aside: $d (a copy parked by hand; never blocks a run)"
    found=1
  done
  test "$found" = 1 || echo "aside: none"
  exit 0
fi

if test "${TI_RELEASE_NO_ROOT:-0}" != 1 && test "$(id -u)" -ne 0; then
  die "run as root (sudo ti-release ...)"
fi

if test "$mode" = install; then
  install -d -m 0755 /usr/local/sbin
  install -m 0755 "$here/release.sh" /usr/local/sbin/ti-release
  write_line "installed /usr/local/sbin/ti-release"
  install -m 0755 "$here/maintenance.sh" /usr/local/sbin/ti-maintenance
  write_line "installed /usr/local/sbin/ti-maintenance"
  exit 0
fi

if test "${TI_RELEASE_ANY_ARCH:-0}" != 1 && test "$(uname -s)-$(uname -m)" != Linux-x86_64; then
  die "this server is $(uname -s)-$(uname -m); the release programs are linux/amd64"
fi

# Test a real write before the lock (server.md, "If a release fails part way").
# Later progress output must never change a step's result. Isolate each write
# because bash 3.2 can flush a failed printf into the next command substitution.
trap '' PIPE
(write_line "checking ${tag:-rollback}") 2>/dev/null || die "could not write to stdout; nothing replaced"
log() {
  (write_line "$@") 2>/dev/null && return 0
  case "$*" in
    ALERT:*|WARNING:*) (write_line "$@") >&2 2>/dev/null || : ;;
  esac
}

# refuse_if_engine_busy: refuses while an engine unit is mid-restart, since a
# release then could land between its stop and its start; a systemctl that
# fails counts as busy (fail closed).
refuse_if_engine_busy() {
  local busy states=activating,deactivating,reloading
  # An engine build changes only at an owner-approved fresh run (ADR 0027
  # §6; docs/manual/server.md, Installing a release).
  if test "$engine" = 1; then states=active,failed,$states; fi
  if ! busy=$("$systemctl" list-units --plain --no-legend --state="$states" 'ti-engine@*' 2>/dev/null); then
    die "could not ask systemd whether an engine unit is mid-restart; nothing installed"
  fi
  if test -n "$busy"; then
    if test "$engine" = 1; then
      die "engine units are active, failed or mid-restart: $busy. See docs/runbooks/durable-log.md, 'Resume after a crash'; only once the owner has decided it is a fresh run, systemctl reset-failed ti-engine@<instance>. Stop all ti-engine@ instances yourself, then approve a fresh run before retrying --engine; nothing installed"
    fi
    printf 'ti-release: an engine unit is mid-restart; nothing installed. Wait until it is active or stopped:\n%s\n' "$busy" >&2
    exit 1
  fi
}
# The maintenance window. ti-maintenance is beside ti-release once installed
# (sudo deploy/release.sh --install), or beside this script in a checkout.
maint=${TI_MAINTENANCE:-}
if test -z "$maint"; then
  for c in "$here/ti-maintenance" "$here/maintenance.sh"; do
    if test -x "$c"; then maint=$c; break; fi
  done
fi
window_id=
sleep_cmd=${TI_RELEASE_SLEEP:-sleep}

# seconds_to_quiet_mark: how long to wait before replacing a program. The
# reporter's timer fires at every 5-minute mark of the New York clock (an
# offset of whole hours, so the marks are the multiples of 300 seconds since
# the epoch), up to a minute late (systemd's accuracy); a firing can run for
# minutes, so no time is certain to be clear of one. Aim for 60 to 239 seconds
# past a mark. Wait at most 120 seconds to reach that range. A short window
# can mean another wait, and --confirm can delay the swap by up to confirm_wait
# seconds more. The maintenance window covers an overlap.
seconds_to_quiet_mark() {
  local past=$(( ${TI_RELEASE_NOW:-$(date +%s)} % 300 ))
  if test "$past" -lt 60; then echo $((60 - past))
  elif test "$past" -lt 240; then echo 0
  else echo $((360 - past))
  fi
}

# start_window: open a window of our own for the given seconds and keep its id,
# the only window this run ever ends. Returns 3, having opened nothing, when a
# window opened meanwhile by anyone else made start refuse: the caller looks at
# how much of it is left.
start_window() {
  local out rc=0
  out=$("$maint" start "$1s") || rc=$?
  if test "$rc" -eq 3; then return 3; fi
  test "$rc" -eq 0 || die "could not open a maintenance window; nothing installed"
  printf '%s\n' "$out" | grep -v '^id ' || :
  window_id=$(printf '%s\n' "$out" | sed -n 's/^id \([0-9a-f]\{16\}\)$/\1/p' | head -n 1)
  test -n "$window_id" || die "ti-maintenance did not say which window it opened; nothing installed"
}

# open_window: refuse, installing nothing, without a window; otherwise use the
# one already open (a window the owner opened is theirs: never replaced,
# extended or ended) or open one for the wait plus five minutes (the install,
# the dashboard's three checks, and putting the old build back if it fails), at
# most seven, and wait.
open_window() {
  local wait_for
  test -n "$maint" && test -x "$maint" || die "ti-maintenance is not installed beside ti-release, so no maintenance window can be opened; nothing installed. Run sudo deploy/release.sh --install from the checkout, then try again"
  wait_for=$(seconds_to_quiet_mark)
  if "$maint" is-open; then
    log "a maintenance window is already open; using it (it is not extended and is left open): $("$maint" status)"
  else
    # Refused because one opened meanwhile (3): ensure_window checks its length.
    start_window "$((wait_for + 300))" || log "a maintenance window was opened meanwhile; using it (it is left open)"
  fi
  if test "$wait_for" -gt 0; then
    log "waiting $wait_for seconds for a quiet moment after a 5-minute mark, so a reporter firing rarely overlaps the swap"
    "$sleep_cmd" "$wait_for" 8>&-
  fi
}

# ensure_window: the last wait for a window before the swap. Each time round it first looks
# at the engine (an engine unit mid-restart refuses the install: it may have
# begun during a wait, and the look itself can take time), then at the window:
# at least 120 seconds must be left (the install and its checks take less), plus,
# with --confirm, the confirm_wait seconds its program may take (ask_confirm). A
# window with less, the owner's or this run's own, is waited out, never relied
# on or added to, and then this run opens one of its own for 300 seconds (never
# past the 30 minutes ti-maintenance allows per window): never two windows at
# once, and never an install with none. A window that appears while it waits is
# looked at again, and the install is refused if none holds after four tries.
# With --confirm the caller then asks permission just before the swap.
ensure_window() {
  local left tries=0 need=120
  if test "$asks" = 2; then need=$((need + confirm_wait)); fi
  while test "$tries" -lt 4; do
    tries=$((tries + 1))
    refuse_if_engine_busy
    left=$("$maint" left) || left=0
    test "$left" -ge "$need" && return 0
    if test "$left" -gt 0; then
      log "the maintenance window has only $left seconds left; waiting for it to end before opening one for the install"
      "$sleep_cmd" "$((left + 1))" 8>&-
    else
      log "the maintenance window ended during the wait; opening a new one before installing"
    fi
    start_window 300 || true
  done
  die "could not get a maintenance window with $need seconds left; nothing installed"
}

# close_window: runs as ti-release exits, on every path, and ends only the
# window this run opened, by its id; a window that cannot be closed ends by
# itself at its expiry, and says so. The close is given close_wait seconds
# (then KILL 5 seconds later), so a stalled one cannot hold the run. timeout
# sets its own handlers for HUP, INT and TERM, so the close it runs gets them
# back even where the put-back path ignores them, and a close that honours
# TERM stops at close_wait. A close that fails or overruns returns 1 so the
# final line can name it
# (docs/manual/server.md, "If a release fails part way"). With no window of
# this run's own it returns 0.
close_window() {
  if test -n "$window_id"; then
    local id=$window_id
    window_id=
    if ! timeout -k 5 "$close_wait" "$maint" end --id "$id" >/dev/null; then
      log "ALERT: the maintenance window could not be closed; it ends by itself within 7 minutes, and whatever is still broken pages then"
      return 1
    fi
  fi
}

# check_confirm: PROGRAM of --confirm runs as root, so it must be an absolute
# path to a program of the user running this that no one else can write. The
# caller answers for the folders above it.
check_confirm() {
  local why=
  # Leave 120 seconds of a fresh 300-second window for the install. Reject
  # anything but plain decimal before ensure_window uses shell arithmetic.
  if ! [[ $confirm_wait =~ ^[1-9][0-9]{0,2}$ ]] || test "$confirm_wait" -gt 180; then
    die "TI_RELEASE_CONFIRM_WAIT must be 1 to 180 seconds in decimal without leading zeros; nothing installed"
  fi
  case $confirm in
    /*)
      if test ! -f "$confirm" || test ! -x "$confirm"; then why="is not a program"
      elif test ! -O "$confirm"; then why="belongs to another user"
      elif test -n "$(find -L "$confirm" -prune \( -perm -020 -o -perm -002 \) 2>&1)"; then why="can be written by other users"
      fi ;;
    *) why="is not an absolute path" ;;
  esac
  test -z "$why" || die "the --confirm program '$confirm' $why; nothing installed"
}

# ask_confirm TAG PROGRAM...: ask about every replacement just before the
# swap. A yes given before the download and the waits
# may no longer hold (docs/manual/server.md, "Asking again before the swap").
# Only exit 0, with its output and the line saying so printed, all within
# confirm_wait seconds goes on: a caller that reads slowly can't stretch a yes.
# 11, the decision's "held", ends this run with 11; anything else, no answer
# included, ends it as a failure. Only the program started here is ever stopped.
ask_confirm() {
  local rc=0
  python3 -I -c '
import os, signal, subprocess, sys, tempfile, time
wait = int(sys.argv[1])
end = time.monotonic() + wait

class Late(Exception):
    pass

def late(*_):
    raise Late

def put(data):
    # Unbuffered, so nothing is left to print after the deadline is checked.
    while data:
        data = data[os.write(1, data):]

def show(output):
    # Print only what was written so far, without moving the write position
    # shared with any surviving child.
    fd = output.fileno()
    size = os.fstat(fd).st_size
    for offset in range(0, size, 65536):
        put(os.pread(fd, min(65536, size - offset), offset))

try:
    # A child may outlive PROGRAM. Give it no caller pipe to hold open.
    with tempfile.TemporaryFile() as output:
        try:
            code = subprocess.run(sys.argv[2:], stdin=subprocess.DEVNULL, stdout=output,
                                  stderr=subprocess.STDOUT, timeout=wait).returncode
        except subprocess.TimeoutExpired:
            show(output)
            raise
        if code == 0:
            # The alarm reaches only this process, and ends a blocked write.
            signal.signal(signal.SIGALRM, late)
            signal.setitimer(signal.ITIMER_REAL, max(end - time.monotonic(), 0.001))
            show(output)
            put(f"ti-release: {sys.argv[2]} says the install may go on\n".encode())
            signal.setitimer(signal.ITIMER_REAL, 0)
            if time.monotonic() >= end:
                raise Late
        else:
            show(output)
except Late:
    sys.exit(f"ti-release: the answer was yes, but its output was not read within {wait} seconds, so the yes no longer holds")
except subprocess.TimeoutExpired:
    sys.exit(f"ti-release: no answer within {wait} seconds")
except (OSError, ValueError) as err:
    sys.exit(f"ti-release: the question could not be asked: {err}")
sys.exit(code if code in (0, 11) else f"ti-release: the answer was exit status {code}")
' "$confirm_wait" "$confirm" "$@" 8>&- || rc=$?
  case $rc in
    0) ;;
    11) log "held: $confirm says not now; nothing installed"; exit 11 ;;
    *) die "$confirm did not say the install may go on; nothing installed" ;;
  esac
}

if test "$asks" = 2; then check_confirm; fi
# The close's deadline is capped at 25 seconds (plus timeout's 5-second KILL)
# so a stalled close cannot hold the run's exit or its final line
# (docs/manual/server.md, "If a release fails part way"); reject anything but
# plain decimal before timeout(1) reads it.
if ! [[ $close_wait =~ ^[1-9][0-9]?$ ]] || test "$close_wait" -gt 25; then
  die "TI_RELEASE_CLOSE_WAIT must be 1 to 25 seconds in decimal without leading zeros; nothing installed"
fi
command -v timeout >/dev/null 2>&1 || die "timeout is required to bound the maintenance window's close and is not installed; nothing installed"
refuse_if_engine_busy

# Shared scratch is safe to remove only while the pid still names this
# installer (server.md, Installing a build). Drop the lock last, and only
# after the scratch is gone; any failure returns 1 and keeps the lock.
cleanup_release() {
  require_install_lock || return 1
  if test "${1:-}" = full; then
    rm -rf "$releases/.staging" || return 1
    if test "$keep_replaced" != 1; then
      require_install_lock || return 1
      rm -rf "$releases/.replaced" || return 1
    fi
  fi
  require_install_lock || return 1
  # All callers are exiting. Both children inherit ignored signals so a stop
  # cannot split the removals (docs/manual/server.md, "Installing a build").
  trap '' HUP INT TERM
  rm -f "$lock/pid" && rmdir "$lock"
}

# Check before touching scratch and again before unlinking the pid. A
# manual takeover can happen during cleanup (server.md, Installing a build).
# The pid file is read with the read builtin, in this shell: a pipe from
# printf, a command substitution or a here-string would fail the check of a
# lock this run does own, since on bash 3.2 a failed stdout write stays in the
# shell's buffer and is flushed into a subshell's output, and a here-string
# needs a temporary file, which a full disk refuses. The file must be exactly
# the pid and one newline.
require_install_lock() {
  local owner='' extra=''
  if test -L "$lock" || test ! -f "$lock/pid" || test -L "$lock/pid" \
    || ! { { IFS= read -r owner && ! IFS= read -r extra && test -z "$extra"; } <"$lock/pid"; } 2>/dev/null \
    || test "$owner" != "$$"; then
    log "ALERT: cannot confirm ownership of $lock; leaving it in place. Check both installers with sudo ti-release --status"
    return 1
  fi
}

# take_install_flock: both installers hold an exclusive kernel lock on one
# file that is never removed, so its inode is stable, for the whole run
# including the exit trap; the kernel drops it when the installer ends. A
# second installer refuses at once, even after the pid folder is taken over
# by hand; without flock(1) nothing is installed (server.md, Installing a
# build). Keep provision.sh and release.sh in step.
take_install_flock() {
  local file=$releases/.install.flock rc=0
  command -v flock >/dev/null 2>&1 || die "flock (util-linux) is required to take the install lock and is not installed; nothing installed"
  test ! -L "$file" || die "$file is a symbolic link; leave it for the owner to check; nothing installed"
  # Opening a FIFO or device could block or act, so refuse one before opening.
  if test -e "$file" && test ! -f "$file"; then
    die "$file exists but is not a regular file; leave it for the owner to check; nothing installed"
  fi
  (umask 077; : >>"$releases/.install.flock") || die "cannot create the install lock $file; nothing installed"
  # Descriptor 8 stays open to the end; the rehearsals' bash 3.2 has no {var}.
  exec 8>>"$releases/.install.flock" || die "cannot open the install lock $file; nothing installed"
  test -f "$file" && test ! -L "$file" || die "$file is not a regular file; leave it for the owner to check; nothing installed"
  # flock -n exits 1 only when another holder has the lock.
  flock -n 8 || rc=$?
  case $rc in
    0) ;;
    1) die "another installer holds the kernel lock on $file (its pid record is $lock/pid); run sudo ti-release --status and wait for it to finish; nothing installed" ;;
    *) die "cannot take the kernel lock on $file (flock exit $rc); nothing installed" ;;
  esac
}

# require_publish NAME: recheck ownership just before NAME is renamed, written
# or removed in bin or the release state, since a paused run can resume after a
# takeover. The loss is terminal: nothing more is changed, no build is put
# back, every marker stays, and the exit trap leaves the lock it no longer
# owns (server.md, Installing a build).
require_publish() {
  require_install_lock || die "lost the install lock before publishing $1; $1 unchanged. The install was taken over, so nothing further was changed; follow docs/runbooks/lightsail-deployment.md, Upgrading"
}

# The lock comes first, so a second run during another run's legitimate swap
# (which holds the old build at .replaced for a moment) is told another release
# is running, not given a false ALERT (server.md, If a release fails part way).
# Until the full trap exists, only the lock is removed on exit.
test ! -L "$releases" || die "$releases is a symbolic link, so nothing changed. Check the release directory before retrying"
if test ! -e "$releases"; then install -d -m 0755 "$releases"; fi
test -d "$releases" || die "$releases is not a directory; nothing changed. Check it before retrying"
lock=$releases/.lock
take_install_flock
mkdir "$lock" 2>/dev/null || die "another ti-release is running or provision.sh holds $lock; run sudo ti-release --status and check both before clearing a stale lock (docs/runbooks/lightsail-deployment.md, Upgrading)"
trap cleanup_release EXIT
printf '%s\n' "$$" >"$lock/pid" || die "cannot record the holder of $lock; nothing installed"
check_state
# A build kept at .replaced by an earlier failed save is the only copy: refuse,
# before the full exit trap (which clears .replaced) exists, until it is moved.
if test -n "$state_replaced"; then
  die "ALERT: a kept build (tag $(kept_tag)) is at $releases/.replaced. Stop and ask the owner to check it. Do not move .replaced onto an existing $releases/<tag>. Keep both folders (docs/manual/server.md, Release state). Nothing installed"
fi
keep_replaced=0
trap 'close_window || true; cleanup_release full' EXIT

# write_fresh FILE: write standard input to a fresh temporary record and
# flush it. The file is created with O_EXCL and O_NOFOLLOW, so any entry that
# appears between the removal and the creation, a link to a device or a pipe
# included, is refused rather than written through; the refusal is one line
# naming the path. It does not stop an entry being swapped after the
# creation: that needs write access to releases/ while the run holds its
# lock, and the next run's check_state refuses a link in releases/ (fail
# closed, docs/manual/server.md, "Release state").
write_fresh() {
  rm -f "$1" || return 1
  python3 -I -c '
import os, sys
path = sys.argv[1]
try:
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o666)
    with os.fdopen(fd, "wb") as f:
        f.write(sys.stdin.buffer.read())
except OSError as err:
    sys.exit(f"ti-release: could not write {path}: {err.strerror}")
' "$1" && flush "$1"
}

# Publish a fresh regular file under the lock. Each rename must reach disk
# before the next state change (docs/manual/server.md, "Release state").
write_state() {
  local tmp=$releases/$1.new
  require_publish "releases/$1"
  if ! printf '%s\n' "$2" | write_fresh "$tmp" \
    || ! mv -f "$tmp" "$releases/$1" || ! flush "$releases"; then
    log "could not record $2 in $releases/$1. Check the disk and release state before retrying"
    if test "$keep_replaced" = 1; then
      log "ALERT: the original build $tag is kept at $releases/.replaced. Keep both folders for the owner to check (docs/manual/server.md, Release state)"
    fi
    return 1
  fi
  printf -v "state_$1" '%s' "$2"
  state_recovery=
}

# releases/moved says what the last completed install moved, for the rollback
# that undoes it: the two builds it went between and the number of programs on
# the first line, then the programs it replaced, one a line. A rollback goes between
# the same two builds, so it keeps the list. releases/installing lists what the
# run under way may replace: it is written before the first program is replaced
# and removed as the last step, so one that is there with no run alive means a
# run died and any program it names may be from either build
# (docs/manual/server.md, "Installing by class"). releases/moved.next is written
# with it and becomes moved as the run finishes, or as the next install starts
# when the run was cut short just before that. It names more only when
# --auto-only repeats the tag of an install that moved weekend programs too: a
# rollback still undoes those, but this run leaves them alone.
# releases/moved.done records that the run whose moved.next it names finished:
# it holds that list's SHA-256 and is written, on disk, once every program the
# run moves is in place and the new build is kept, before previous and current
# name it, and it goes before either list is written, so a run that was killed
# before that, or put back, leaves none. Without it moved.next is not taken for
# the last install's list; a run that cannot write it stops unfinished, and a
# run that changes the build removes moved first, so no older list for the same
# two builds outlives it (docs/manual/server.md, "Installing by class").

# moved_between FILE A B: moved_list, when FILE is for the builds A and B in
# either order; fails otherwise.
moved_between() {
  local pair
  test -f "$1" || return 1
  pair=$(head -n 1 "$1")
  case $pair in "$2 $3 "* | "$3 $2 "*) ;; *) return 1 ;; esac
  moved_list "$1"
}

# moved_toward FILE FROM TO: moved_list, when FILE is for the move from FROM to
# TO in that order; fails otherwise.
moved_toward() {
  test -f "$1" || return 1
  case $(head -n 1 "$1") in "$2 $3 "*) ;; *) return 1 ;; esac
  moved_list "$1"
}

# write_list FILE FROM TO PROGRAMS: flush a fresh move list, each program
# named once, without following a link planted after check_state
# (write_fresh; docs/manual/server.md, "Release state").
write_list() {
  local names count
  names=$(printf '%s\n' "$4" | tr ' ' '\n' | sed '/^$/d' | sort -u) || return 1
  count=$(printf '%s\n' "$names" | wc -l) || return 1
  printf '%s %s %d\n%s\n' "$2" "$3" "$count" "$names" | write_fresh "$1"
}

# begin_moves FROM TO PROGRAMS [UNDO]: write releases/installing for PROGRAMS
# and releases/moved.next for UNDO (PROGRAMS when not given). It comes before the
# copies keep_uncarried makes, so a run that died leaves no copy without it, and
# it is on disk before anything is replaced, so a power cut leaves no replaced
# program without it. A refusal leaves only a mark that was there before.
unfinished_before=0
begin_moves() {
  # The first guarded release record after the waits for a window and an answer,
  # bar the removal of a moved that cannot be trusted. The earlier rename of
  # moved.next onto moved, after the answer, is not checked.
  require_publish releases/installing
  if test -e "$releases/installing"; then unfinished_before=1; fi
  # The record of a finished run goes, on disk, before moved.next names this one.
  if test -e "$releases/moved.done" && { ! rm -f "$releases/moved.done" || ! flush "$releases"; }; then
    die "could not remove $releases/moved.done, which says the last run finished; nothing installed"
  fi
  if ! write_list "$releases/moved.next.new" "$1" "$2" "${4:-$3}" || ! write_list "$releases/installing.new" "$1" "$2" "$3" \
    || ! mv -f "$releases/moved.next.new" "$releases/moved.next" || ! mv -f "$releases/installing.new" "$releases/installing" || ! flush "$releases"; then
    rm -f "$releases/installing.new" "$releases/moved.next.new" || true
    if test "$unfinished_before" = 0; then rm -f "$releases/installing" || true; fi
    die "could not record what this run is about to replace; nothing installed"
  fi
}

# record_finished: write releases/moved.done for the moved.next now there,
# its entry forced to disk with the releases folder.
record_finished() {
  local digest
  require_publish releases/moved.done
  digest=$(state_entry "$releases/moved.next" file digest) && test -n "$digest" \
    && printf '%s\n' "$digest" | write_fresh "$releases/moved.done" && flush "$releases"
}

# next_done: how releases/moved.done stands to the moved.next now there, read
# once: none (no moved.next), absent, match or mismatch. One that cannot be
# inspected (check_state has refused a link or a non-file) stops the run before
# any move record changes (fail closed, docs/manual/server.md, "Release state").
next_done() {
  local rec digest
  rec=$(state_entry "$releases/moved.done" file record) \
    || die "could not read $releases/moved.done, which says whether the last run finished; nothing installed. Check the disk (docs/manual/server.md, Release state)"
  if test ! -e "$releases/moved.next"; then echo none; return; fi
  if test -z "$rec"; then echo absent; return; fi
  digest=$(state_entry "$releases/moved.next" file digest) && test -n "$digest" \
    || die "could not read $releases/moved.next to check it against $releases/moved.done; nothing installed. Check the disk (docs/manual/server.md, Release state)"
  if test "$rec" = "$digest"$'\n.'; then echo match; else echo mismatch; fi
}

# unfinished_stop WHY: stop a run whose programs are in, keeping the mark, so
# the install counts as unfinished (docs/manual/server.md, "Release state").
unfinished_stop() {
  if test "$keep_replaced" = 1; then
    die "$tag $1. The install is unfinished. Keep $releases/.replaced and $releases/$tag for the owner to check (docs/manual/server.md, Release state)"
  fi
  die "$tag is installed but $1, so $releases/installing is kept and the install counts as unfinished. Check the disk, then finish it: sudo ti-release$(finish_flag) $tag"
}

# end_moves: the run is finished and on disk. moved is in place before the mark
# goes, so a run cut short between them still knows what a rollback undoes.
end_moves() {
  require_publish releases/moved
  mv -f "$releases/moved.next" "$releases/moved"
  rm -f "$releases/installing"
}

# untouched: the auto and weekend programs this run leaves exactly as they are,
# in an install, a rollback and a put-back alike (docs/manual/server.md,
# "Installing by class").
untouched=
is_untouched() { case " $untouched " in *" $1 "*) return 0 ;; esac; return 1; }

# write_tags DIR TAG: DIR/.tags for the programs as installed now, once the
# staged build DIR of TAG is installed and checked. A program this run left
# alone keeps the tag it is shown to be on.
write_tags() {
  local p now t
  require_publish "$1/.tags"
  : >"$1/.tags.new" || return 1
  for p in $programs; do
    now=none t=unknown
    if test -f "$bin/$p"; then
      now=$(sha "$bin/$p") && test -n "$now" || return 1
      if is_untouched "$p" || { test "$engine" = 0 && test "$(class_of "$p")" = engine; }; then
        t=$(tag_of "$p")
        if test "$t" = unknown && test "$now" = "$(sha "$1/$p")"; then t=$2; fi
      else
        t=$2
      fi
    fi
    printf '%s %s %s\n' "$p" "$t" "$now" >>"$1/.tags.new" || return 1
  done
  mv -f "$1/.tags.new" "$1/.tags"
}

# listed DIR: the programs DIR carries, in install order (see lists).
listed() {
  local p
  for p in $programs; do
    if lists "$1" "$p"; then printf '%s\n' "$p"; fi
  done
}

# lists DIR PROGRAM: DIR carries PROGRAM: holds says so, and the install of
# DIR did not leave PROGRAM on another build (held_back).
lists() { holds "$1" "$2" && ! held_back "$1" "$2"; }

# holds DIR PROGRAM: DIR's checksums.txt lists PROGRAM and its file is in DIR. The six-program ti-release saved an eight-program release's
# whole checksums.txt but only its own six files, so a line alone does not
# mean the build holds the program (docs/manual/server.md, "Installing a
# release"); check_dir decides whether a missing file is allowed. No pipe
# from listed: a reader that stops at the first match would end it early, and
# under pipefail that SIGPIPE reads as "not listed" whenever PROGRAM is not
# the last one.
holds() { awk -v f="$2" '$2 == f { found = 1 } END { exit !found }' "$1/checksums.txt" && test -f "$1/$2"; }

# elf_machine FILE: FILE's ELF e_machine (62 x86-64, 183 AArch64), the two
# little-endian bytes at offset 18; empty if FILE is not an ELF file.
elf_machine() {
  test "$(od -An -tx1 -N4 "$1" | tr -d ' \n')" = 7f454c46 || return 0
  od -An -tu2 -j18 -N2 "$1" | tr -d ' \n'
}

# require_native_programs DIR: every program in DIR is an ELF file for this
# machine's architecture: the check `provision.sh services` makes before it
# installs anything (its require_native_programs; elf_machine is the same
# function, kept identical by deploy/rehearsal/test-release.sh).
require_native_programs() {
  local dir=$1 want p got
  case $(uname -m) in
    x86_64) want=62 ;;
    aarch64 | arm64) want=183 ;;
    *) die "no Go build for $(uname -m); nothing installed" ;;
  esac
  for p in $programs; do
    got=$(elf_machine "$dir/$p")
    test "$got" = "$want" || die "$p in $tag is not a Linux program for this machine ($(uname -m); its ELF machine is ${got:-none, not ELF}); nothing installed"
  done
}

# bounded_fetch URL OUT MAX_SECONDS MAX_BYTES: one download with a connect
# timeout, a time limit per attempt and a size cap, so a stalled or oversized
# transfer ends with an error instead of hanging. An attempt that moves under
# 1 KiB/s for a minute is a stall and ends then; no retry starts once
# MAX_SECONDS have passed, so every attempt together ends within twice
# MAX_SECONDS (curl lets a retry begun inside the limit run its own).
# Success is curl's zero exit and a regular file at OUT: some curl builds
# exit 0 after a failed read (a missing file:// source) and write nothing, so
# the exit status alone would fail open. Any file already at OUT is removed
# first, so one left by an earlier fetch cannot pass for this one; a symlink
# or anything else that is not a regular file at OUT is refused, not removed,
# so nothing outside OUT is deleted or written through.
# The rules are in docs/manual/server.md, "What is pinned".
# deploy/provision.sh carries the same function, word for word (ti-release is
# installed as one file and cannot source anything beside it);
# deploy/rehearsal/test-fetch-bounds.sh keeps the two identical.
bounded_fetch() {
  if test -L "$2" || { test -e "$2" && ! test -f "$2"; }; then
    echo "bounded_fetch: $2 is not a regular file; refusing to download over it" >&2
    return 1
  fi
  rm -f -- "$2" || return 1
  curl -fsSL --retry 3 --retry-max-time "$3" --connect-timeout 20 --speed-limit 1024 --speed-time 60 --max-time "$3" --max-filesize "$4" -o "$2" "$1" || return
  if test -L "$2" || ! test -f "$2"; then
    echo "bounded_fetch: curl left no regular file at $2 for $1" >&2
    return 1
  fi
}

# fetch URL OUT: a download of five minutes per attempt, ten minutes in all
# with the retries, a stall ending an attempt after a minute, and the size cap,
# so a stalled or oversized transfer cannot hold the lock for long.
fetch() {
  bounded_fetch "$1" "$2" "$max_time" "$max_bytes"
}

# tag_commit TAG: the commit TAG names, from the GitHub API, following an
# annotated tag to its commit.
tag_commit() {
  local out=$releases/.staging/api.json kind sha i
  fetch "$api_url/repos/$repo_slug/git/ref/tags/$1" "$out" || return 1
  for i in 1 2 3; do
    read -r kind sha < <(python3 -I -c 'import json, sys; o = json.load(open(sys.argv[1]))["object"]; print(o["type"], o["sha"])' "$out") || return 1
    [[ $sha =~ ^[0-9a-f]{40}$ ]] || return 1
    if test "$kind" = commit; then printf '%s\n' "$sha"; return 0; fi
    test "$kind" = tag || return 1
    fetch "$api_url/repos/$repo_slug/git/tags/$sha" "$out" || return 1
  done
  return 1
}

# commit_on_main COMMIT: the API says COMMIT is main's head or an ancestor of
# it. Main is resolved to its commit first and compared by that commit, never
# by the bare name (a tag called main would stand in for the branch). Returns
# 0 when on main; 1 when the status says it is not (left in main_status); 2
# when the API could not be asked or its answer could not be read.
main_status=
commit_on_main() {
  local out=$releases/.staging/compare.json main
  fetch "$api_url/repos/$repo_slug/git/ref/heads/main" "$out" || return 2
  main=$(python3 -I -c 'import json, sys; o = json.load(open(sys.argv[1]))["object"]; print(o["sha"] if o["type"] == "commit" else "")' "$out" 2>/dev/null) || return 2
  [[ $main =~ ^[0-9a-f]{40}$ ]] || return 2
  fetch "$api_url/repos/$repo_slug/compare/$main...$1" "$out" || return 2
  main_status=$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["status"])' "$out" 2>/dev/null) || return 2
  test "$main_status" = identical || test "$main_status" = behind || return 1
}

# check_replay_result DIR: DIR/shadow-replay.txt matches the one line of
# DIR/shadow-replay.sha256 and its last line is exactly PASS: the release's
# engine re-decided the committed logs as recorded (docs/manual/shadow-replay.md,
# "In the release and nightly on main"). Anything else is no PASS (fail
# closed). The bytes are compared, not a shell's copy of them, which drops NULs.
check_replay_result() {
  local f=$1/shadow-replay.txt
  if test ! -f "$f" || test ! -f "$1/shadow-replay.sha256"; then
    echo "no shadow-replay result in $1" >&2
    return 1
  fi
  if ! printf '%s  shadow-replay.txt\n' "$(sha "$f")" | cmp -s - "$1/shadow-replay.sha256"; then
    echo "shadow-replay.txt does not match its checksum" >&2
    return 1
  fi
  if ! tail -n 1 "$f" | cmp -s - <(echo PASS); then
    echo "shadow-replay.txt does not end in PASS: this release's engine did not pass its shadow replay" >&2
    return 1
  fi
}

# require_gh: gh is there to check an attestation; the caller says what a
# refusal left as it was.
require_gh() {
  command -v "$gh" >/dev/null 2>&1 || die "gh is not installed, so the build attestation cannot be checked; $1. Install gh as in docs/runbooks/lightsail-deployment.md"
}

# verify_attested DIR FILE TAG COMMIT: DIR/FILE is attested, in DIR's bundle, by
# this repository's release workflow on a GitHub-hosted runner for TAG's ref
# and COMMIT. On a failure it shows gh's message, which says why (an older gh,
# a login prompt, no route to the trust root), with a token-shaped string
# masked. $releases/.staging must exist.
verify_attested() {
  local err=$releases/.staging/gh.err
  "$gh" attestation verify "$1/$2" --repo "$repo_slug" --bundle "$1/attestation.sigstore.json" \
    --signer-workflow "$repo_slug/.github/workflows/release.yml" --source-ref "refs/tags/$3" \
    --source-digest "$4" --deny-self-hosted-runners >/dev/null 2>"$err" 8>&- && return 0
  head -c 2000 "$err" | sed -E 's/(gh[pousr]_|github_pat_)[A-Za-z0-9_]+/\1***/g; s/^/gh: /' >&2
  return 1
}

# install_from DIR [IDENTITY [ENGINE [BUILD_FILE]]]: install the selected
# programs DIR/checksums.txt lists, and with ENGINE a BUILD naming IDENTITY,
# or a copy of BUILD_FILE when one is given.
# Every engine-class program, and BUILD, moves only with --engine (server
# manual, "Installing a release"); recovery can explicitly exclude them. Each is
# written under a temporary name and renamed over the old one, so a running
# process keeps the file it started from and no half-written program is ever
# executed; a program the build lacks is left as it is. Every step is checked
# (this runs where set -e is off) and the installed files are compared with
# the checksums, so a failed copy or rename returns non-zero. Each rename
# first checks again that the pid record still names this run, so a run
# that lost the lock while paused publishes nothing (server.md, Installing
# a build).
install_from() {
  local dir=$1 p identity=${2:-${1##*/}} include_engine=${3:-$engine} build_file=${4:-}
  if test "$include_engine" = 1 && test -z "$build_file" && test "$identity" = initial; then
    if valid_build_identity "$dir/BUILD"; then
      identity=$(cat "$dir/BUILD")
    elif test "$?" != 1; then
      echo "could not inspect $dir/BUILD for engine rollback" >&2
      return 1
    fi
  fi
  # Keep the installed identity with the engine for the services backup
  # label (docs/manual/server.md, "Installing a build").
  if test "$include_engine" = 1; then
    require_publish BUILD
    install -m 0644 /dev/null "$bin/.BUILD.new" || return 1
    # A snapshot's BUILD goes back as its exact bytes, even one that is not
    # a valid identity: --engine is what replaces that.
    if test -n "$build_file"; then
      cat "$build_file" >"$bin/.BUILD.new" || return 1
    else
      printf '%s\n' "$identity" >"$bin/.BUILD.new" || return 1
    fi
  fi
  for p in $(listed "$dir"); do
    case $(class_of "$p") in
      engine) test "$include_engine" = 1 || continue ;;
      auto | weekend) ! is_untouched "$p" || continue ;;
      *) echo "$p has no known install class" >&2; return 1 ;;
    esac
    require_publish "$p"
    install -m 0755 "$dir/$p" "$bin/.$p.new" || return 1
    require_publish "$p"
    mv -f "$bin/.$p.new" "$bin/$p" || { rm -f "$bin/.$p.new"; return 1; }
  done
  if test "$include_engine" = 1; then
    require_publish BUILD
    mv -f "$bin/.BUILD.new" "$bin/BUILD" || return 1
  fi
  install -d -m 0755 "$link_dir" || return 1
  for p in operator journal-query; do
    if test -x "$bin/$p"; then ln -sfn "$bin/$p" "$link_dir/$p" || return 1; fi
  done
  for p in $(listed "$dir"); do
    case $(class_of "$p") in
      engine) test "$include_engine" = 1 || continue ;;
      auto | weekend) ! is_untouched "$p" || continue ;;
      *) echo "$p has no known install class" >&2; return 1 ;;
    esac
    test "$(sha "$bin/$p")" = "$(awk -v f="$p" '$2 == f { print $1 }' "$dir/checksums.txt")" || { echo "$bin/$p does not match the build just installed" >&2; return 1; }
  done
}

# match_operator [DIR IDENTITY]: install the installed engine's own operator from
# the folder operator_source names. A plain install may leave operator alone.
# Engine recovery requires the source put_back found because the snapshot
# lacks operator (docs/manual/server.md, "If a release fails part way").
match_operator() {
  local src
  if ! src=$(operator_source "$@"); then
    if test "$engine" = 1; then return 1; fi
    return 0
  fi
  if ! cmp -s "$bin/operator" "$src/operator"; then
    if test "$asks" = 2 && test "$asked_operator" != 1; then
      log "operator now needs replacing but was not in the confirmation request"
      return 1
    fi
    require_publish operator
    install -m 0755 "$src/operator" "$bin/.operator.new" || return 1
    require_publish operator
    mv -f "$bin/.operator.new" "$bin/operator" || { rm -f "$bin/.operator.new"; return 1; }
    cmp -s "$bin/operator" "$src/operator" || { echo "$bin/operator does not match the build just installed" >&2; return 1; }
  fi
  ln -sfn "$bin/operator" "$link_dir/operator"
}

# say_engine_left: what a run without --engine left as it was, and why.
say_engine_left() {
  local state
  state=$(operator_state)
  log "the engine was left on its current build: crash recovery needs the build that wrote its durable log (ADR 0027); use --engine only at an owner-approved fresh run"
  case $state in held*) log "operator was $state; it moves with the engine" ;; *) log "operator: $state" ;; esac
}

# restart_dashboard_verified: restart the dashboard, wait for it to be active,
# then require it to stay active for three checks a second apart (its unit is
# Type=simple, so systemd reports it active before a startup error ends it).
restart_dashboard_verified() {
  local i=0 _
  "$systemctl" restart ti-dashboard || return 1
  while ! "$systemctl" is-active --quiet ti-dashboard; do
    i=$((i + 1))
    test "$i" -lt "$wait_s" || return 1
    if test "$wait_s" -gt 3; then sleep 1 || return 1; fi
  done
  # A delay cut short proves nothing about the dashboard staying up.
  for _ in 1 2 3; do
    sleep "$settle_s" || return 1
    "$systemctl" is-active --quiet ti-dashboard || return 1
  done
}

# flush PATH...: forces files and directories to disk. Where `sync` takes a path
# (GNU coreutils) its error is the answer; where it does not (the Mac), every
# file system is flushed.
flush() {
  if LC_ALL=C sync --help 2>&1 | grep -q 'FILE'; then sync "$@"; else sync; fi
}

# flush_finished NAME: forces to disk all a finished run leaves: the installed
# programs, the kept build NAME now installed, and current and previous. It runs
# just before releases/installing goes; while it fails that mark stays, since
# the programs are not known to have reached the disk (docs/manual/server.md,
# "Installing by class").
flush_finished() {
  local f
  require_publish "releases/installing"
  local -a paths=("$bin" "$releases/$1" "$releases")
  for f in $programs BUILD; do
    if test -f "$bin/$f"; then paths+=("$bin/$f"); fi
  done
  for f in "$releases/$1"/* "$releases/$1"/.[!.]* "$releases/current" "$releases/previous"; do
    if test -f "$f"; then paths+=("$f"); fi
  done
  flush "${paths[@]}"
}

# flush_engine: forces to disk the installed ti-engine, operator and BUILD. It
# runs before .engine-before/pending goes; while it fails that mark stays, so
# the next --engine run keeps the snapshot it has (ADR 0027 §6).
flush_engine() {
  local f
  local -a paths=("$bin")
  for f in ti-engine operator BUILD; do
    if test -f "$bin/$f"; then paths+=("$bin/$f"); fi
  done
  flush "${paths[@]}"
}

# Clear only the checked mark, including on a same-tag retry. Until the
# directory reaches disk a crash can bring the mark back and make a later
# run reuse an old snapshot. A changed or uninspectable entry keeps the mark
# and returns failure with its path in pending_changed, so the caller can
# say what is installed before it stops (docs/manual/server.md, "The engine
# snapshot").
clear_pending() {
  pending_changed=$(recheck_engine_snapshot) || return 1
  require_publish releases/.engine-before/pending
  rm -f "$releases/.engine-before/pending" || die "could not remove $releases/.engine-before/pending, so the engine install counts as unfinished. Stop and check the release state"
  flush "$releases/.engine-before" || die "the removal of $releases/.engine-before/pending could not be forced to disk, so the engine install counts as unfinished. Stop and check the disk and release state before retrying"
}

# kept_name PROGRAM: the name, in a saved build's folder, of the copy of
# PROGRAM that was installed when that build does not carry it (kept so a
# failed upgrade can put it back). The starter's keeps its first name.
kept_name() { if test "$1" = ti-gateway-start; then echo .starter-installed; else echo ".$1-installed"; fi; }

# keep_uncarried NAME: keep each program now installed that the saved build
# NAME does not carry (a six-program build lacks ti-gateway-heal and
# universe-rank) in NAME's folder, so a later install of NAME, a put-back or a
# rollback, can put it back (docs/manual/server.md, "Upgrading from the
# six-program ti-release"). A copy already kept is the original and is never
# overwritten. Engine-class programs are skipped: keep_engine keeps ti-engine,
# operator and BUILD, and no other engine-class program is kept anywhere. It runs only
# after the last refusal, just before the install: a refused run must leave no
# copy behind, or a later put-back would install the program kept then instead
# of the one installed at that later run. Each copy's sha256 is recorded beside
# it, as NAME.sha256, before the copy is renamed into place, so a copy is never
# without its checksum; a copy that cannot be kept is removed with the others
# this run kept, and the run is refused with nothing installed.
keep_uncarried() {
  local p k
  local -a made=()
  for p in $programs; do
    test "$(class_of "$p")" != engine || continue
    k=$releases/$1/$(kept_name "$p")
    if ! lists "$releases/$1" "$p" && test -f "$bin/$p" && test ! -f "$k"; then
      # Copied to a name of its own and renamed into place, so a copy that was
      # cut short is never mistaken for the original.
      rm -f "$k.tmp" "$k.sha256.tmp"
      if ! cp -p "$bin/$p" "$k.tmp" || ! flush "$k.tmp" || ! cmp -s "$bin/$p" "$k.tmp" \
        || ! printf '%s\n' "$(sha "$k.tmp")" >"$k.sha256.tmp" || ! flush "$k.sha256.tmp" \
        || ! mv -f "$k.sha256.tmp" "$k.sha256" || ! mv -f "$k.tmp" "$k" || ! flush "$releases/$1"; then
        rm -f "$k" "$k.tmp" "$k.sha256.tmp" "$k.sha256" ${made[@]+"${made[@]}"} || true
        # The copies are gone from the disk before the mark is.
        flush "$releases/$1" || true
        if test "$unfinished_before" = 0; then rm -f "$releases/installing" || true; fi
        die "could not keep the installed $p with $1; nothing installed"
      fi
      made+=("$k" "$k.sha256")
    fi
  done
}

# kept_ok NAME PROGRAM: the copy of PROGRAM kept with NAME matches the sha256
# recorded when it was kept; says which copy failed and why. A missing copy
# fails, and a copy with no
# recorded checksum cannot be told from a damaged one and fails too (fail
# closed, docs/manual/server.md, "Upgrading from the six-program ti-release").
# A run cut short between keep_uncarried's two renames, or between drop_kept's
# two removals, leaves a checksum with no copy though no copy was lost; that is
# refused too, and the refusal says how a person tells the two apart and what
# to remove by hand (docs/manual/server.md, "If a release fails part way").
kept_ok() {
  local k want
  k=$releases/$1/$(kept_name "$2")
  if test ! -f "$k"; then
    echo "the kept copy $k is missing, though its checksum $k.sha256 was recorded when it was kept. If the installed $bin/$2 has the sha256 in $k.sha256, no copy was lost (a run was cut short as it kept or removed that copy): remove $k.sha256, and $k.tmp if it is there, by hand, then run again. If it does not, the copy is lost: stop and ask the owner which $2 should be installed" >&2
    return 1
  fi
  if test ! -f "$k.sha256"; then
    echo "the kept copy $k has no recorded checksum, so it cannot be checked" >&2
    return 1
  fi
  want=$(head -n 1 "$k.sha256")
  if test "$(sha "$k")" != "$want"; then
    echo "the kept copy $k does not match the checksum recorded when it was kept" >&2
    return 1
  fi
}

# drop_legacy_starter NAME: the ti-release before the release program list
# kept the starter with a five-program build NAME with no checksum, and left it
# there after an upgrade that failed and was put back, or was refused. Such a
# copy that is byte-identical to the installed starter stands for nothing the
# installed one does not, so it is removed and keep_uncarried keeps the
# installed one again, with its checksum; one that differs is left, and
# check_kept refuses it (fail closed, docs/manual/server.md, "Upgrading from
# the six-program ti-release"). Run only before anything is installed, while
# the installed starter is still the one that was installed with NAME.
drop_legacy_starter() {
  local k=$releases/$1/.starter-installed
  if test -f "$k" && test ! -e "$k.sha256" && ! lists "$releases/$1" ti-gateway-start \
    && test -f "$bin/ti-gateway-start" && cmp -s "$k" "$bin/ti-gateway-start"; then
    rm -f "$k" || true
  fi
}

# has_kept NAME PROGRAM: NAME's folder holds a copy of PROGRAM, or the
# checksum recorded for one, and NAME does not carry PROGRAM. keep_uncarried
# records a copy's checksum before the copy and the swap, so a checksum whose
# copy is gone may stand for a copy recovery needs and cannot have; it may
# also be left by a run cut short as it kept or removed that copy, which only
# a person can tell apart, so kept_ok fails it either way (fail closed,
# docs/manual/server.md, "Upgrading from the six-program ti-release").
has_kept() {
  local k
  k=$releases/$1/$(kept_name "$2")
  { test -f "$k" || test -e "$k.sha256" || test -L "$k.sha256"; } && ! lists "$releases/$1" "$2"
}

# check_kept NAME: every copy kept with NAME that restore_kept would install
# matches its recorded checksum, so a missing or damaged one refuses the run
# before anything is installed.
check_kept() {
  local p
  for p in $programs; do
    if has_kept "$1" "$p"; then
      kept_ok "$1" "$p" || return 1
    fi
  done
}

# restore_kept NAME: install the copies keep_uncarried kept in NAME's folder,
# for the programs NAME does not carry, each only once it matches its recorded
# checksum (kept_ok). Every copy is checked before any is installed, so a
# missing or damaged one leaves all of them uninstalled rather than half the
# kept set put back; each that failed is named, and put_back keeps the mark
# and the checksums (fail closed, docs/manual/server.md, "Upgrading from the
# six-program ti-release"). An engine-class copy, which an
# older ti-release could keep, is never installed this way.
restore_kept() {
  local p k failed=0 todo=''
  for p in $programs; do
    test "$(class_of "$p")" != engine || continue
    ! is_untouched "$p" || continue
    if has_kept "$1" "$p"; then
      if kept_ok "$1" "$p"; then
        todo+=" $p"
      else
        log "ALERT: the previous $p was NOT put back: its kept copy failed its check"
        failed=1
      fi
    fi
  done
  if test "$failed" = 1; then
    log "ALERT: no copy kept with $1 was put back, because one failed its check"
    return 1
  fi
  for p in $todo; do
    k=$releases/$1/$(kept_name "$p")
    if ! require_publish "$p" || ! install -m 0755 "$k" "$bin/.$p.new" || ! require_publish "$p" || ! mv -f "$bin/.$p.new" "$bin/$p"; then
      log "ALERT: the previous $p could not be put back"
      return 1
    fi
  done
}

# drop_kept NAME: once NAME's kept copies are installed again, the installed
# programs equal them: drop them, so the next upgrade keeps whatever is
# installed then (provision.sh services may install a newer one meanwhile)
# instead of restoring these. That holds for a program this run left alone too:
# what is installed is what the next run must be able to put back. A copy that
# cannot be removed loses its checksum, so kept_ok refuses it: no later
# put-back installs it, and check_kept refuses the next install until it is
# removed by hand. The one exception is the starter's copy: drop_legacy_starter
# removes one with no checksum that is byte-identical to the installed starter,
# since it stands for nothing the installed one does not. A copy left with its
# checksum is refused by left_kept at the next install, but only when that
# install finds no unfinished-run mark; a checksum left alone is refused by
# check_kept at the next install or rollback in every case, mark or no mark
# (fail closed, docs/manual/server.md, "If a release fails part way"). Only
# put_back raises an ALERT naming each copy left with its checksum while the
# mark stays too; the settle step keeps the mark and tries
# drop_kept again at the next run, and --rollback says only that a copy was
# left, as do the WARNING and ALERT here.
# Engine-class copies, which an older ti-release could keep, are never put
# back or looked for by left_kept, so are not removed here either. The call
# fails once every copy has been tried if any copy or checksum was left.
drop_kept() {
  local p k left=0
  require_publish "the copies kept with $1"
  for p in $programs; do
    test "$(class_of "$p")" != engine || continue
    k=$releases/$1/$(kept_name "$p")
    if test -f "$k" && ! rm -f "$k"; then
      left=1
      if rm -f "$k.sha256"; then
        log "WARNING: could not remove the kept copy $k; its checksum was removed, so it will not be put back and the next install is refused until it is removed by hand"
      else
        log "ALERT: could not remove the kept copy $k or its checksum $k.sha256, so a later failed install could put this old copy back; remove both by hand before the next install, which is refused while they are there only if the unfinished-run mark is gone"
      fi
      continue
    fi
    if test -e "$k.sha256" && ! rm -f "$k.sha256"; then
      left=1
      log "WARNING: removed the kept copy $k but not its checksum $k.sha256; remove it by hand before the next install, which is refused while it is there, with or without the unfinished-run mark"
    fi
  done
  test "$left" = 0
}

# left_kept NAME: prints the first copy kept with NAME, or its checksum, that
# is still there, and fails if there is none; it only says whether one is
# there, and may be run at any point. Only at the start of a run with no
# unfinished-run mark does one still there mean a cleanup failed: every run
# that finishes, puts a build back or settles one removes the copies kept with
# the build it leaves current (drop_kept), so one still there then is one it
# could not remove, and a later failed install would put that old copy back
# over a program installed since (fail closed, docs/manual/server.md, "If a
# release fails part way"). A rollback also runs it before drop_kept, only to
# word its message.
# Engine-class copies, which an older ti-release could keep, are never put
# back, so are not looked for.
left_kept() {
  local p k
  for p in $programs; do
    test "$(class_of "$p")" != engine || continue
    k=$releases/$1/$(kept_name "$p")
    if test -e "$k" || test -e "$k.sha256"; then
      printf '%s\n' "$k"
      return 0
    fi
  done
  return 1
}

# paired_kept NAME: prints every copy kept with NAME that is there with its
# checksum, comma-separated on one line, and fails if there is none. Only such
# a copy can pass check_kept (a copy or a checksum left alone fails it), so
# only these could be put back while the unfinished-run mark skips left_kept,
# and each must be removed by hand.
paired_kept() {
  local p k found=''
  for p in $programs; do
    test "$(class_of "$p")" != engine || continue
    k=$releases/$1/$(kept_name "$p")
    if test -f "$k" && test -f "$k.sha256"; then
      found+="${found:+, }$k"
    fi
  done
  test -n "$found" || return 1
  printf '%s\n' "$found"
}

# restored_kept NAME: every program the unfinished run's mark names that NAME
# does not carry and that has a copy, or a recorded checksum, kept with NAME
# (has_kept, as restore_kept) is installed with the bytes that copy was
# recorded with. Prints the first program that is not, then "recorded" when
# its copy is gone but it has the bytes the checksum left records, else
# "lost", then why (its copy is missing, its copy has no recorded checksum, it
# is not installed, or its bytes differ), and fails: a checksum whose copy is
# gone is not passed over, or drop_kept would delete it, even when the
# installed program matches it (fail closed, docs/manual/server.md, "After an
# install or rollback that died"). Engine-class copies are never installed that
# way, so are not checked.
restored_kept() {
  local p k had why kind
  had=$(moved_list "$releases/installing") || had=$programs
  for p in $had; do
    test "$(class_of "$p")" != engine || continue
    k=$releases/$1/$(kept_name "$p")
    if has_kept "$1" "$p"; then
      why='' kind=lost
      if test ! -f "$k"; then
        why="its copy is missing, though its checksum was recorded"
        if test -f "$k.sha256" && test ! -L "$k.sha256" && test -f "$bin/$p" && test ! -L "$bin/$p" \
          && test "$(sha "$bin/$p")" = "$(head -n 1 "$k.sha256")"; then
          kind=recorded
        fi
      elif test ! -f "$k.sha256"; then
        why="no checksum was recorded for that copy"
      elif test ! -f "$bin/$p"; then
        why="it is not in $bin"
      elif test "$(sha "$bin/$p")" != "$(head -n 1 "$k.sha256")"; then
        why="its bytes differ from that copy"
      fi
      if test -n "$why"; then
        printf '%s %s %s\n' "$p" "$kind" "$why"
        return 1
      fi
    fi
  done
}

# put_back NAME REMEDY: re-check the kept build NAME against its checksums and
# restore it. Return failure for a broken restore and record unfinished steps
# in the caller's put_back_unfinished (server.md, "If a release fails part way").
# With --engine, ti-engine, operator and
# BUILD come back from keep_engine's copy. Without it the engine never moved,
# and operator either never moved or is that engine's own (match_operator).
put_back() {
  local restored=1 engine_restored=1 keep_pending=0 trusted=0 remedy=$2 d=$releases/.engine-before/initial engine_problem build_kept=''
  local set_engine='' set_operator='' set_build='' set_sums f want clear_after_restore=0
  if test "$engine" = 1; then
    # keep_engine writes engine-set last, recording each of ti-engine,
    # operator and BUILD by digest or as absent (not kept), and lists ti-engine
    # in checksums.txt exactly when it copied one, keeping and listing an
    # operator only beside it. So only a whole record that matches every file,
    # and says ti-engine absent beside a readable, empty list with no engine
    # and no operator, records that there was no engine. A missing or damaged
    # record, a file it does not vouch for, a listed engine that is gone, a
    # list that cannot be read, an engine the list does not name, a list
    # or operator with no engine, or a record and list that disagree about
    # ti-engine or operator, is a damaged snapshot:
    # recovery fails with pending kept and touches nothing it holds, BUILD
    # included (docs/manual/server.md, "Release state").
    if ! engine_problem=$(recheck_engine_snapshot); then
      # A retry would adopt the changed entry as its own baseline, so this
      # run names none (ADR 0027 §6; server.md, "The engine snapshot").
      snapshot_suspect=$engine_problem
      remedy="sudo ti-release --status only, then stop for the owner to check $releases/.engine-before against the installed engine before any retry"
      log "ALERT: the engine snapshot could NOT be put back. $engine_problem changed or could not be checked. The engine install is still unfinished. $snapshot_owner_check"
      engine_restored=0
    elif ! check_engine_set "$d" checksums; then
      log "ALERT: the engine snapshot $d ${engine_problem:-could not be checked}"
      engine_restored=0
    elif test "$set_engine" != absent && ! check_dir "$d"; then
      engine_restored=0
    else
      # install_from opens the inventory again. Refuse a replacement, even
      # another valid list (server.md, "If a release fails part way").
      local record
      if ! record=$(state_entry "$d/engine-set" file record) || ! engine_record_matches "$record" ||
        test -L "$d/checksums.txt" || test ! -f "$d/checksums.txt" ||
        ! printf '%s' "$set_sums" | cmp -s - "$d/checksums.txt"; then
        die "ALERT: the engine snapshot $d could NOT be put back. Its engine-set or checksums.txt changed or could not be checked again. The install is unfinished. Leave pending in place and stop for the owner to check the release state"
      fi
      if test "$set_engine" = absent; then log "there was no engine before this install"; fi
      if test "$set_build" != absent; then build_kept=$d/BUILD; fi
      trusted=1
      install_from "$d" initial 1 "$build_kept" || engine_restored=0
    fi
    # BUILD absent: there was none before this install.
    if test "$trusted" = 1 && test "$set_build" = absent; then require_publish BUILD; rm -f "$bin/BUILD" || engine_restored=0; fi
    # What install_from left must be what the record vouches for.
    for f in ti-engine operator; do
      test "$trusted" = 1 && test "$engine_restored" = 1 || break
      if test "$f" = ti-engine; then want=$set_engine; else want=$set_operator; fi
      test "$want" != absent || continue
      if test -L "$bin/$f" || test ! -f "$bin/$f" || test "$(sha "$bin/$f")" != "$want"; then
        log "ALERT: $bin/$f does not match the $f the engine snapshot $d records"
        engine_restored=0
      fi
    done
    if test "$trusted" = 1 && test "$engine_restored" = 1 && test "$set_build" != absent &&
      { test -L "$bin/BUILD" || test ! -f "$bin/BUILD" || test "$(sha "$bin/BUILD")" != "$set_build"; }; then
      log "ALERT: $bin/BUILD does not match the BUILD the engine snapshot $d records"
      engine_restored=0
    fi
    # With no saved engine, the installed pair must match the verified
    # target and the restored BUILD must name it (server.md, "If a release
    # fails part way").
    if test "$engine_restored" = 1 && test "$set_engine" = absent; then
      local target=$releases/.staging identity=$tag got
      if test "$mode" = rollback; then target=$releases/$prev identity=$prev; fi
      for f in ti-engine operator; do
        if test "$target" = "$releases/initial" ||
          ! got=$(state_entry "$bin/$f" file digest) || test -z "$got" ||
          ! want=$(awk -v f="$f" '$2 == f { print $1 }' "$target/checksums.txt") || test "$got" != "$want"; then
          put_back_unfinished="the operator may not match the installed engine"
          keep_pending=1
          log "ALERT: there was no saved engine and the installed pair could not be verified against $target. Stop and check both programs; do not approve a fresh run until sudo ti-release --engine <tag> completes"
          break
        fi
      done
      if test "$keep_pending" = 0 && { ! got=$(snapshot_identity "$bin/BUILD") || test "${got#* }" != "$identity"; }; then
        put_back_unfinished="BUILD does not name the installed engine"
        keep_pending=1
        log "ALERT: the installed pair matches $identity but BUILD does not name it. Do not approve a fresh run until sudo ti-release --engine <tag> completes"
      fi
    elif test "$engine_restored" = 1 && test "$set_operator" = absent; then
      if operator_source >/dev/null; then
        match_operator || engine_restored=0
      else
        put_back_unfinished="the operator may not match the engine put back"
        # The engine install stays unfinished until --engine completes.
        keep_pending=1
        log "ALERT: no operator was kept with the engine put back, so the installed operator may not match it; do not approve a fresh run with it until sudo ti-release --engine <tag> completes (docs/manual/server.md, Installing a release)"
      fi
    fi
    if test "$engine_restored" = 1; then
      if flush_engine; then
        if test "$keep_pending" = 1; then
          log "$releases/.engine-before/pending is kept, so the engine install counts as unfinished until sudo ti-release --engine <tag> completes"
        else
          clear_after_restore=1
        fi
      else
        put_back_unfinished+="${put_back_unfinished:+, }the engine could not be forced to disk"
        log "WARNING: the engine put back could not be forced to disk, so $releases/.engine-before/pending is kept and the engine install counts as unfinished; check the disk, then run $remedy at the approved fresh run"
      fi
    fi
    if test "$engine_restored" = 1; then
      if test "$set_engine" != absent; then log "the engine and BUILD from before this install were put back"; fi
      if test "$set_operator" != absent; then log "restored the operator from before this install with its engine"; fi
    else
      log "ALERT: the engine, operator and BUILD could not be put back; run $remedy"
      restored=0
    fi
  fi
  if check_dir "$releases/$1"; then
    if install_from "$releases/$1" "" 0; then
      log "the programs from the kept build $1 were put back"
    else
      log "ALERT: the programs from the kept build $1 could not be put back; run $remedy"
      restored=0
    fi
  else
    log "ALERT: the kept build $1 failed its checksums and was NOT put back; the programs in $bin may be a mix of builds: run $remedy"
    restored=0
  fi
  if test "$restored" = 0; then
    log "ALERT: putting $1 back failed partway; the programs in $bin may be a mix of builds: run $remedy"
  elif ! restore_kept "$1"; then
    log "ALERT: the programs in $bin may be a mix of builds: run $remedy"
    restored=0
  else
    finish_put_back "$1" "$remedy"
  fi
  # Engine recovery is independent, but a failed clear must not cut short
  # program recovery or the dashboard check, and a refused one is reported
  # with the original failure (server.md, "If a release fails part way").
  if test "$clear_after_restore" = 1 && ! clear_pending; then
    snapshot_suspect=$pending_changed
    put_back_unfinished+="${put_back_unfinished:+, }$pending_changed changed or could not be checked, so the pending mark was kept"
    log "ALERT: $pending_changed changed or could not be checked after the engine was put back, so $releases/.engine-before/pending is kept and the engine install counts as unfinished. $snapshot_owner_check"
  fi
  test "$restored" = 1
}

# Finish a restored build and check the dashboard, recording any unfinished
# steps in put_back_unfinished (server.md, "If a release fails part way").
finish_put_back() {
  local remedy=$2
  # The programs restore_kept put back may have no other copy, so they and bin
  # are on disk before the copies kept with NAME go.
  if ! flush_finished "$1"; then
    put_back_unfinished+="${put_back_unfinished:+, }the programs could not be forced to disk"
    log "WARNING: the programs put back could not be forced to disk, so the copies kept with $1 were left and $releases/installing is kept, and the next --rollback will be refused; check the disk, then run $remedy"
  else
    local dropped=1 marked=0
    drop_kept "$1" || { dropped=0; put_back_unfinished+="${put_back_unfinished:+, }a copy kept with $1 could not be removed"; }
    if flush "$releases/$1"; then
      if ! rm -f "$releases/installing"; then
        marked=1
        put_back_unfinished+="${put_back_unfinished:+, }$releases/installing could not be removed"
        log "WARNING: could not remove $releases/installing, so the next --rollback will be refused; run $remedy"
      fi
    else
      marked=1
      put_back_unfinished+="${put_back_unfinished:+, }the build folder could not be forced to disk"
      log "WARNING: the folder $releases/$1 could not be forced to disk after its kept copies were removed, so $releases/installing is kept and the next --rollback will be refused; check the disk, then run $remedy"
    fi
    # The next install skips left_kept while the mark is there, so no copy
    # left with its checksum is refused then, and the ALERT names every one.
    # A copy left without one, or a checksum left without its copy, is still
    # refused by check_kept (docs/manual/server.md, "If a release fails part
    # way").
    local paired
    if test "$dropped" = 0 && test "$marked" = 1 && paired=$(paired_kept "$1"); then
      log "ALERT: these copies kept with $1 could not be removed, nor their checksums: $paired; $releases/installing is kept, so the next install is NOT refused for them and a later failed install could put them back: once the programs installed now are known good, remove each of these copies and its .sha256 by hand before running $remedy"
    fi
  fi
  if ! restart_dashboard_verified; then
    put_back_unfinished+="${put_back_unfinished:+, }the dashboard could not be confirmed active"
    log "WARNING: the dashboard could not be confirmed active on $1 (it failed, or systemctl could not restart or ask about it), and nothing pages for it: check journalctl -u ti-dashboard"
  fi
}

# die_pending_kept WHAT [NOTE]: WHAT is installed and recorded, but the
# snapshot or mark changed before pending could be cleared, so the mark stays
# and no retry is named: one would adopt the change (docs/manual/server.md,
# "The engine snapshot"). It runs under the full exit trap.
die_pending_kept() {
  local cleanup=''
  close_before_owner_line
  die "$1 is installed and recorded, but $pending_changed changed or could not be checked, so the pending mark was kept and the engine install counts as unfinished${2:-}.$cleanup $snapshot_owner_check"
}

# die_after_put_back NAME REASON ROLE [NOTE]: the requested change failed
# even if recovery succeeded (docs/manual/server.md, "If a release fails part way").
die_after_put_back() {
  local put_back_unfinished='' snapshot_suspect='' remedy message="$2; the $3 build ($1)"
  remedy="sudo ti-release$(finish_flag) <a good tag>"
  if ! put_back "$1" "$remedy"; then
    if test -n "$snapshot_suspect"; then
      # A retry would adopt the changed entry (server.md, "The engine snapshot").
      message+=" could NOT be put back; the programs in $bin may be a mix of builds, and $snapshot_suspect changed or could not be checked. See the ALERT above. Do not retry: stop for the owner to check $releases/.engine-before against the installed engine${4:-}"
    else
      message+=" could NOT be put back; the programs in $bin may be a mix of builds. See the ALERT above and run $remedy${4:-}"
    fi
  elif test -n "$put_back_unfinished"; then
    message+=" was not fully put back: recovery is unfinished: $put_back_unfinished; the programs in $bin may not all be the $3 build's. See the WARNING or ALERT above${4:-}"
  else
    message+=" was put back${4:-}"
  fi
  # The window is closed and the lock removed before the final line, which
  # names what failed. After the two traps, every command up to die is an
  # assignment or the left side of ||, so a log that fails to write on a
  # closed or readerless stdout or stderr cannot stop the cleanup. SIGPIPE
  # remains ignored, including in child processes. HUP, INT and TERM are
  # ignored here for the close (bounded by close_wait; timeout gives the close
  # it runs them back) and the cleanup, so a signal cannot leave the lock
  # behind or lose the final line.
  trap '' HUP INT TERM
  trap - EXIT
  close_window || message+="; ALERT: the maintenance window could not be closed"
  cleanup_release full || message+="; ALERT: the release lock could not be removed"
  die "$message"
}

# snapshot_installed: keep the build now in bin, with its checksums, as
# releases/initial, for the first release on a server whose programs were
# installed by hand. It is on disk before current names it, since it may be the
# only copy of that build.
snapshot_installed() {
  local d=$releases/initial p digest
  local failed="could not keep a copy of the programs installed by hand; nothing installed"
  mkdir "$d" || die "$failed. Check $d before retrying"
  failed="$failed. $d was left. The record current may already name initial. Run sudo ti-release --status before retrying (docs/manual/server.md, Release state)"
  if test -f "$bin/BUILD"; then cp "$bin/BUILD" "$d/BUILD" || die "$failed"; fi
  : >"$d/checksums.txt" || die "$failed"
  for p in $programs; do
    test -f "$bin/$p" || continue
    cp "$bin/$p" "$d/$p" || die "$failed"
    digest=$(sha "$d/$p") || die "$failed"
    printf '%s  %s\n' "$digest" "$p" >>"$d/checksums.txt" || die "$failed"
  done
  if ! flush "$d"/* "$d" "$releases" || ! write_state current initial; then
    die "$failed"
  fi
}

prune() { # keep the two named builds, remove the rest
  local d name
  require_publish "the builds pruned"
  for d in "$releases"/*/; do
    name=$(basename "$d")
    if test "$name" != "$1" && test "$name" != "$2"; then rm -rf "$d"; fi
  done
}

hashes() { local p; for p in $programs; do printf '%s %s\n' "$p" "$(test -f "$bin/$p" && sha "$bin/$p" || echo none)"; done; }

report() { # FROM TO BEFORE_HASHES
  local p was now
  log "$1 -> $2"
  for p in $programs; do
    was=$(printf '%s\n' "$3" | awk -v f="$p" '$1 == f { print $2 }')
    now=$(test -f "$bin/$p" && sha "$bin/$p" || echo none)
    if test "$was" = "$now"; then log "  $p: unchanged"; else log "  $p: changed (${was:0:12} -> ${now:0:12})"; fi
  done
  for p in $untouched; do log "$p was left on $(tag_of "$p"), as it was"; done
  log "the dashboard was restarted and is active; the reporter runs the new build at its next firing"
  if test "$engine" = 1; then
    log "the engine build and its operator were installed; no engine was stopped or started. Start it yourself only at the approved fresh run (docs/runbooks/durable-log.md)"
  else
    say_engine_left
  fi
}

# Check the installed entries before trusting a match or copying them.
# Only regular files and absent entries are safe, even on a retry. The
# caller's engine_present lists the files to copy (docs/manual/server.md,
# "If a release fails part way").
check_engine_entries() {
  local f v
  engine_present=''
  for f in ti-engine operator BUILD; do
    if ! v=$(state_entry "$bin/$f" file); then
      if test -n "$state_pending"; then
        die "$bin/$f is a link, is not a regular file or could not be inspected. The engine install is still unfinished. Check the entry before retrying"
      fi
      die "could not keep a copy of the installed engine; nothing installed. Check $bin/$f"
    fi
    if test -n "$v"; then engine_present+=" $f "; fi
  done
}

# Preserve the actual installed engine and its operator for failed-install recovery, since it
# may differ from releases/current (docs/manual/server.md, Installing a release).
# Keep an inherited snapshot until installation or engine recovery completes
# (docs/manual/server.md, "The engine snapshot").
keep_engine() {
  test "$engine" = 1 || return 0
  # It follows the wait for a window (server.md, Installing a build).
  require_publish releases/.engine-before
  local snap=$releases/.engine-before/initial
  local d=$snap.new
  local keep_failed="could not keep a copy of the installed engine; nothing installed"
  local f v engine_present changed
  check_engine_entries
  changed=$(recheck_engine_snapshot) || snapshot_changed "$changed" "Nothing installed." "$snapshot_owner_check"
  if test -n "$state_pending"; then
    # A crash can leave the mark visible before either directory reached
    # disk. Make it durable before replacing any program (ADR 0027 §6).
    flush "$releases/.engine-before" "$releases" || die "$releases/.engine-before/pending could not be forced to disk. The engine install is still unfinished. Check the disk before retrying"
    log "keeping the pending engine snapshot from the unfinished install"
    return 0
  fi
  # The snapshot is the only way back to the engine a crashed run needs, so a
  # copy that does not match the installed bytes stops the install before
  # anything is replaced (ADR 0027 §6). The copy is built in initial.new and
  # swapped in only once it is whole and on disk, so a failed copy leaves the
  # snapshot from before as it was; a leftover initial.new from a failed run is
  # never trusted and is removed first (server.md, "If a release fails part way").
  if ! rm -rf "$d" || ! mkdir -p "$releases/.engine-before" || ! mkdir "$d"; then die "$keep_failed"; fi
  # The record of what was kept, last: a snapshot without it is never whole,
  # and put_back trusts only what it records (server.md, "If a release fails
  # part way"). absent means not kept.
  local record='' sums='' engine_problem set_engine set_operator set_build set_sums kept_engine=0
  for f in ti-engine operator BUILD; do
    v=absent
    # Keep an operator only beside an engine this loop copied and hashed: with
    # none to put back, the new pair stays.
    if [[ $engine_present == *" $f "* ]] && { test "$f" != operator || test "$kept_engine" = 1; }; then
      if ! cp "$bin/$f" "$d/$f" || ! cmp -s "$bin/$f" "$d/$f"; then die "$keep_failed"; fi
      v=$(sha "$d/$f") || die "$keep_failed"
      test -n "$v" || die "$keep_failed"
      if test "$f" = ti-engine; then kept_engine=1; fi
      if test "$f" != BUILD; then sums+="$v  $f"$'\n'; fi
    fi
    record+="$f $v"$'\n'
  done
  printf '%s' "$sums" >"$d/checksums.txt" || die "$keep_failed"
  printf '%s' "$record" >"$d/engine-set" || die "$keep_failed"
  # Follow the checked copy through its rename. Only a new snapshot
  # replaces this run's baseline (docs/manual/server.md, "The engine snapshot").
  if test -z "$state_before_id"; then
    state_before_id=$(dir_identity "$releases/.engine-before") && test -n "$state_before_id" || die "$keep_failed"
  fi
  state_initial_id=$(dir_identity "$d") && test -n "$state_initial_id" || die "$keep_failed"
  state_engine_record=$record.
  state_engine_checksums=$(state_entry "$d/checksums.txt" file digest) && test -n "$state_engine_checksums" || die "$keep_failed"
  check_engine_set "$d" checksums || die "$keep_failed. The staged engine snapshot ${engine_problem:-could not be checked}"
  # On disk before it replaces the snapshot from before. Until pending is
  # written nothing in bin has changed, so a failure between the removal and
  # the rename leaves no snapshot that anything trusts, and the next run
  # rebuilds it from bin. mv onto a directory that is still there would move
  # the copy into it, so the removal is checked first.
  flush "$d"/* "$d" || die "$keep_failed"
  require_publish releases/.engine-before
  if ! rm -rf "$snap" || test -e "$snap"; then die "$keep_failed"; fi
  require_publish releases/.engine-before
  if ! mv "$d" "$snap" || ! flush "$releases/.engine-before"; then die "$keep_failed"; fi
  # Both on disk before anything is replaced.
  require_publish releases/.engine-before/pending
  if ! state_pending=$(python3 -I -c '
import hashlib, os, sys
with open(sys.argv[1], "xb") as mark:
    info = os.fstat(mark.fileno())
    print(f"{info.st_dev}:{info.st_ino}:{hashlib.sha256().hexdigest()}")
' "$releases/.engine-before/pending") || test -z "$state_pending"; then
    die "could not create $releases/.engine-before/pending. Stop and check the release state. Nothing installed"
  fi
  if ! flush "$releases/.engine-before" "$releases"; then
    clear_pending || snapshot_changed "$pending_changed" "Refusing to clear pending." "$snapshot_owner_check"
    die "could not mark the engine copy; nothing installed"
  fi
}

# unknown_unit DIR: the first host watch unit that the installed reporter unit
# names and the ti-reporter in DIR does not know, else nothing. Such a reporter
# fails every firing (docs/manual/server.md, "The network watchdog"). Its names
# are compiled in.
unknown_unit() {
  local watch
  for watch in ti-cpu-steal ti-network-watchdog; do
    if grep -qsF -- "$watch.service" "$unit_dir/ti-reporter@.service" && ! LC_ALL=C grep -aqF -- "$watch" "$1/ti-reporter"; then
      printf '%s\n' "$watch"
      return 0
    fi
  done
}

if test "$engine" = 1; then check_engine_entries; fi
if test "$mode" = rollback; then before=$(hashes); fi

# Finish the records of a run that died between its two state writes, before
# anything reads them: the copies it installed go first, as in a rollback that
# was not cut short, since a later failed install would put them back. The mark
# stays, so the programs still count as unfinished. Those copies may be the only
# ones, so they go only once each program they stand for is shown to be
# installed as put back; otherwise the run stops for a person with the copies,
# the records and the mark as they are (fail closed, docs/manual/server.md,
# "After an install or rollback that died").
settled=$(current_build)
if test "$settled" != "$state_current"; then
  if ! lost=$(restored_kept "$settled"); then
    lost_program=${lost%% *} lost=${lost#* }
    lost_kind=${lost%% *} lost_why=${lost#* }
    lost_copy=$releases/$settled/$(kept_name "$lost_program")
    if test "$lost_kind" = recorded; then
      die "ALERT: the last run died as it recorded $settled, and for $lost_program $lost_why, but the installed $lost_program has the bytes recorded for the copy kept with $settled ($lost_copy), so it is the recorded copy. The copies, their checksums, the records and $releases/installing were left as they are; nothing changed. Once the installed $lost_program is known good, remove $lost_copy.sha256, and $lost_copy.tmp if it is there, by hand, then run ti-release again (docs/manual/server.md, After an install or rollback that died)"
    fi
    die "ALERT: the last run died as it recorded $settled, and the installed $lost_program is not the copy kept with $settled ($lost_copy): $lost_why (it may have been lost, removed or replaced since). The copies, their checksums, the records and $releases/installing were left as they are; nothing changed. Stop and ask the owner to decide which $lost_program should be installed (docs/manual/server.md, After an install or rollback that died)"
  fi
  flush_finished "$settled" || die "the last run died as it recorded $settled, and its programs could not be forced to disk, so the copies kept with $settled were left, the records still name $state_current and $releases/installing is kept; nothing changed. Check the disk, then run ti-release again"
  # A copy or checksum left is not recorded over: the run after this one
  # settles the build again, checking what is left against what is installed
  # then (docs/manual/server.md, "If a release fails part way").
  if ! drop_kept "$settled"; then
    flush "$releases/$settled" || true
    die "the last run died as it recorded $settled, and a copy kept with it could not be removed (see the WARNING or ALERT above), so the records still name $state_current and $releases/installing is kept; nothing installed. Once the programs installed now are known good, remove what is left by hand, then run ti-release again, which checks the copies left against the installed programs first (docs/manual/server.md, After an install or rollback that died)"
  fi
  # The copies are gone from the disk before current names the build, as in
  # put_back, or a power cut could bring them back for a later failed install.
  flush "$releases/$settled" || die "ALERT: the last run died as it recorded $settled, and the folder $releases/$settled could not be forced to disk after the copies kept with it were removed, so the records still name $state_current and $releases/installing is kept. Check the disk, then run ti-release again (docs/manual/server.md, After an install or rollback that died)"
  write_state current "$settled" || die "could not record $settled as the current build; nothing installed"
  log "the last run died as it recorded $settled; it is now recorded as the current build"
fi

if test "$mode" = release; then
  cur=$state_current
  # The saved folder for this tag is replaced by rename and given a TAG note,
  # so neither may lead outside its own entry: refuse before any write
  # (docs/manual/server.md, "Release state").
  state_entry "$releases/$tag" directory >/dev/null \
    || die "$releases/$tag is a link or not a directory; nothing installed. Check it before retrying"
  state_entry "$releases/$tag/TAG" file >/dev/null \
    || die "$releases/$tag/TAG is a link or not a regular file; nothing installed. Check it before retrying"
  # After a run that died, only one that replaces all it could have moved goes
  # on; a list that cannot be read counts as every program.
  if test "$auto_only" = 1 && test -n "$state_installing"; then
    had=$(moved_list "$releases/installing") || had=$(printf '%s\n' "$programs" | tr ' ' '\n')
    for p in $programs; do
      if test "$(class_of "$p")" = weekend && grep -qx "$p" <<<"$had"; then
        die "the last install or rollback did not finish and may have replaced $p, which --auto-only leaves alone; nothing installed. Finish it first: sudo ti-release <tag>"
      fi
    done
  fi
  # Only the selected auto and weekend programs move together
  # (docs/manual/server.md, "Installing by class").
  moving=
  for p in $programs; do
    case $(class_of "$p") in
      engine) continue ;;
      weekend) if test "$auto_only" = 1; then untouched="$untouched $p"; continue; fi ;;
    esac
    moving="$moving $p"
  done
  untouched=${untouched# }
  # The engine and even a comparison with its own operator require the full
  # install. Equal build names or an unfinished move cannot prove what is
  # installed either (docs/manual/server.md, "Installing by class").
  if test "$cur" = "$tag" && test "$cur" != "$state_previous" && test -z "$state_installing" \
    && test "$engine" = 0 && (operator_source >/dev/null; test "$?" = 1); then
    # No staging or window belongs to this run yet. Leave any earlier
    # download alone on refusal, and check links before the report hashes.
    trap cleanup_release EXIT
    test -d "$releases/$cur" || die "the current build's folder $releases/$cur is missing; nothing installed"
    check_dir "$releases/$cur" || die "the kept copy of the current build ($cur) failed its checksums; nothing installed"
    tags=$(state_entry "$releases/$cur/.tags" file read) \
      || die "could not inspect $releases/$cur/.tags; nothing installed. Check that file before retrying"
    still_held=0
    for p in $moving; do
      # Check bin even for a program an older build did not carry.
      why=
      if test -L "$bin/$p"; then
        why="is a symbolic link"
      elif ! got=$(state_entry "$bin/$p" file program); then
        die "$bin/$p is not a regular file or could not be read; nothing changed. Check the entry and its permissions before retrying (docs/manual/server.md, Installing by class)"
      elif test -z "$got"; then
        still_held=1
      elif test "${got%% *}" != 0755; then
        why="has mode ${got%% *}, not 0755"
      fi
      if test -n "$why"; then
        # Legacy builds may contain an unlisted file, and a program held back
        # on an earlier tag has only the newer tag's copy here; an unreadable
        # .tags line counts as held back (server.md, Installing by class).
        if held_back "$releases/$cur" "$p"; then
          die "$bin/$p $why; nothing changed. $p is recorded on another tag, so the kept build has no copy of its version. Please restore a verified regular file of that version with mode 0755 by hand before retrying (docs/manual/server.md, Installing by class)"
        fi
        if want=$(awk -v f="$p" '$2 == f { print $1 }' "$releases/$cur/checksums.txt") && test -n "$want" &&
          kept=$(state_entry "$releases/$cur/$p" file digest) && test "$kept" = "$want"; then
          die "$bin/$p $why; nothing changed. Reinstall by hand with 'sudo install -T -m 0755 $releases/$cur/$p $bin/$p' then retry (docs/manual/server.md, Installing by class)"
        fi
        die "$bin/$p $why; nothing changed. The kept build has no verified copy of $p. Please restore a verified regular file with mode 0755 by hand before retrying (docs/manual/server.md, Installing by class)"
      fi
      # An older build can list a program it did not keep. A weekday
      # install can keep one it left on the previous tag. Read that tag
      # directly because recorded tolerates read errors for status.
      if test ! -f "$releases/$cur/$p"; then still_held=1; continue; fi
      if test -n "$tags"; then
        saved_tag=$(awk -v f="$p" '$1 == f { print $2 }' "$releases/$cur/.tags") && test -n "$saved_tag" \
          || die "the tag of $p could not be read from $releases/$cur/.tags; nothing installed. Check that file before retrying"
        if test "$saved_tag" != "$cur"; then still_held=1; fi
      fi
      want=$(awk -v f="$p" '$2 == f { print $1 }' "$releases/$cur/checksums.txt") && test -n "$want" \
        || die "the checksum of $p could not be read from $releases/$cur/checksums.txt; nothing installed. Check that file before retrying"
      if test "${got#* }" != "$want"; then still_held=1; fi
    done
    trap 'close_window || true; cleanup_release full' EXIT
    if test "$still_held" = 0; then
      log "$tag is already installed; nothing to do"
      say_engine_left
      exit 0
    fi
  fi
  before=$(hashes)
  if test "$engine" = 1 && test "$cur" = "$tag"; then check_engine_entries; fi
  command -v curl >/dev/null 2>&1 || die "curl is not installed"
  if test "$unverified" = 0; then
    require_gh "nothing installed"
  fi
  stage=$releases/.staging
  rm -rf "$stage"
  mkdir -p "$stage"
  log "fetching $tag"
  for f in $programs checksums.txt attestation.sigstore.json; do
    fetch "$base_url/$tag/$f" "$stage/$f" || die "could not fetch $base_url/$tag/$f (or it is over $max_bytes bytes); nothing installed"
  done
  check_dir "$stage" strict || die "$tag failed its checksums; nothing installed"
  # The shadow-replay result blocks the engine alone (docs/manual/server.md,
  # "Installing a release"): --engine checks and verifies it here; any other
  # install keeps it as released, unjudged, for a later --engine --rollback to
  # this build, and goes on without it.
  replay_result=
  if test "$engine" = 1; then
    replay_result=shadow-replay.txt
    for f in shadow-replay.txt shadow-replay.sha256; do
      fetch "$base_url/$tag/$f" "$stage/$f" || die "could not fetch $base_url/$tag/$f, so there is no shadow-replay result to allow the engine (a release made before results were published has none); nothing installed. The other programs install without --engine"
    done
    check_replay_result "$stage" || die "the engine in $tag is not installable (docs/manual/shadow-replay.md); nothing installed. The other programs install without --engine"
  elif ! fetch "$base_url/$tag/shadow-replay.txt" "$stage/shadow-replay.txt" \
    || ! fetch "$base_url/$tag/shadow-replay.sha256" "$stage/shadow-replay.sha256"; then
    rm -f "$stage/shadow-replay.txt" "$stage/shadow-replay.sha256" || die "could not remove a partial shadow-replay download; nothing installed"
    # A repeat replaces the kept folder. Preserve its pair together, still
    # unjudged until --engine --rollback (docs/manual/shadow-replay.md).
    if test "$cur" = "$tag" && { ! report_file=$(state_entry "$releases/$tag/shadow-replay.txt" file) ||
      ! report_sum=$(state_entry "$releases/$tag/shadow-replay.sha256" file); }; then
      die "could not inspect the kept shadow-replay files for $tag; nothing installed"
    fi
    if test "$cur" = "$tag" && test -n "$report_file" && test -n "$report_sum"; then
      cp "$releases/$tag/shadow-replay.txt" "$releases/$tag/shadow-replay.sha256" "$stage/" \
        || die "could not keep the shadow-replay files for $tag; nothing installed"
      log "no shadow-replay result could be fetched for $tag; keeping the existing pair for verification at engine rollback"
    else
      log "no shadow-replay result could be fetched for $tag, so --engine --rollback will refuse this build; the other programs do not need it"
    fi
  fi
  printf 'eight\n' >"$stage/.programs" || die "could not mark the build $tag as a full release build; nothing installed"
  require_native_programs "$stage"
  if test "$unverified" = 0; then
    commit=$(tag_commit "$tag") || die "could not read the commit $tag names from $api_url (a rate limit, the network, or a bad answer); nothing installed; try again later"
    on_main=0
    commit_on_main "$commit" || on_main=$?
    case $on_main in
      0) ;;
      1) die "$tag names commit $commit, which is not on main (the API's status is '$main_status'); nothing installed" ;;
      *) die "could not ask the GitHub API whether $commit is on main (a rate limit or the network); nothing installed; try again later" ;;
    esac
    for p in $programs $replay_result; do
      verify_attested "$stage" "$p" "$tag" "$commit" || die "$p failed its build attestation for $tag (commit $commit); nothing installed"
    done
    log "checksums and build attestation verified ($tag, commit $commit)"
  else
    log "WARNING: --unverified: the build attestation is NOT checked; the checksums come from the same release and catch a damaged download only. Never use this on the trading server."
    log "attestation not verified; checksums verified"
  fi

  unknown=$(unknown_unit "$stage")
  test -z "$unknown" || die "installing $tag is refused: its ti-reporter does not know $unknown, which the installed reporter unit names, and would fail every firing. Install a newer tag instead; nothing installed"

  if test -z "$cur"; then snapshot_installed; cur=initial; fi
  test -d "$releases/$cur" || die "the current build's folder $releases/$cur is missing; nothing installed"
  check_dir "$releases/$cur" || die "the kept copy of the current build ($cur) failed its checksums, so it could not be put back; nothing installed"
  drop_legacy_starter "$cur"
  check_kept "$cur" || die "a copy kept with the current build ($cur) failed its check, so it could not be put back; nothing installed. Remove that copy and its .sha256 by hand only once the program installed now is known good"
  if test -z "$state_installing" && left=$(left_kept "$cur"); then die "a copy kept with the current build ($cur) was left by a run that could not remove it ($left), so a later failed install could put that old copy back; nothing installed. Once the programs installed now are known good, remove it and its .sha256 by hand (docs/manual/server.md, If a release fails part way)"; fi

  open_window
  refuse_if_engine_busy
  ensure_window
  keep_engine
  refuse_if_engine_busy
  if test "$asks" = 2; then
    # Use this run's list before the rollback records add earlier moves.
    # match_operator can also put the installed engine's own operator back.
    read -r -a replacements <<<"$moving"
    asked_operator=0
    if src=$(operator_source "$stage" "$tag") && ! cmp -s "$bin/operator" "$src/operator"; then
      replacements+=(operator)
      asked_operator=1
    fi
    ask_confirm "$tag" "${replacements[@]}"
    refuse_if_engine_busy
  fi
  # An install that made $cur current and was cut short as it ended has its list
  # only in moved.next, which this run is about to overwrite: it becomes moved
  # first, or a put-back would leave the next rollback an older list. One from a
  # repeat of $cur that never finished is not that install's: it names a program
  # $cur left on another build or, where moved is for the same two builds, one
  # that neither moved nor the mark names. A finished install's list never does:
  # beyond its own mark it names only what moved already did. A moved.next that
  # is there but cannot be read may be that install's list, so what it moved is
  # not known: moved goes too, so the next rollback is refused and a repeat of
  # $cur counts every program, whatever its mark names (fail closed,
  # docs/manual/server.md, "Installing by class"). With no moved.next, moved is
  # that install's own. Nor is moved.next that install's without moved.done,
  # since a repeat that was killed or put back writes none: moved stays (a
  # change of build that was cut short removed it). A moved.done that is there
  # but does not name moved.next counts as a list that cannot be read, on every
  # path below; one that cannot be inspected stops the run here.
  from=$state_previous
  unreadable_next=0
  done_next=$(next_done) || exit 1
  if test -e "$releases/moved.next" && ! moved_list "$releases/moved.next" >/dev/null; then unreadable_next=1; fi
  if test "$done_next" = mismatch; then unreadable_next=1; fi
  if moved_toward "$releases/installing" "$from" "$cur" >/dev/null && test "$unreadable_next" = 1 && test -e "$releases/moved"; then
    require_publish releases/moved
    if ! rm -f "$releases/moved" || ! flush "$releases"; then
      die "could not remove $releases/moved, which may not say what the last install replaced; nothing installed"
    fi
  fi
  if test "$done_next" = match && test "$unreadable_next" = 0 && mark=$(moved_toward "$releases/installing" "$from" "$cur") && had=$(moved_toward "$releases/moved.next" "$from" "$cur"); then
    finished=1
    last=$(moved_between "$releases/moved" "$from" "$cur") || last=
    for p in $had; do
      if held_back "$releases/$cur" "$p"; then finished=0; fi
      if test -n "$last" && ! grep -qxF -e "$p" <<<"$mark"$'\n'"$last"; then finished=0; fi
    done
    if test "$finished" = 1 && { ! mv -f "$releases/moved.next" "$releases/moved" || ! flush "$releases"; }; then
      die "could not keep the list of what the last install replaced; nothing installed"
    fi
  fi
  # The same tag again completes the move from the previous build, so a rollback
  # undoes what that move replaced too: all of them, when nothing says which.
  # moved is asked first: the list of a move that finished has become moved by
  # now, so a moved.next still there is from a run that never finished and may
  # name programs that move left alone (docs/manual/server.md, "Installing by
  # class"). Only with no such moved do the lists of an unfinished run from the
  # previous build to this one count, never a moved.next that cannot be read or
  # that moved.done does not name, and its mark alone only when no moved.next
  # is there unread: an --auto-only repeat's mark names fewer programs than that
  # list may. One the other way was leaving this build:
  # its lists are not that move's and may name fewer programs. moved may be in
  # either order, since a rollback keeps it.
  from=$cur
  undo=$moving
  if test "$cur" = "$tag"; then
    from=$state_previous
    # With no previous build the lists are for a move from the tag to itself.
    test -n "$from" || from=$tag
    if had=$(moved_between "$releases/moved" "$from" "$tag") \
      || { test "$unreadable_next" = 0 && moved_toward "$releases/installing" "$from" "$tag" >/dev/null && had=$(moved_toward "$releases/moved.next" "$from" "$tag"); } \
      || { test "$unreadable_next" = 0 && had=$(moved_toward "$releases/installing" "$from" "$tag"); }; then
      undo="$moving $(printf '%s' "$had" | tr '\n' ' ')"
    else
      undo=$(printf '%s\n' "$release_programs" | awk '$2 != "engine" { print $1 }' | tr '\n' ' ')
    fi
    # --auto-only replaces none of the weekend programs, so its mark names none.
    if test "$auto_only" = 0; then moving=$undo; fi
  fi
  # Names alike here are not from this run's own writes, and current_build must
  # not take them for that, so previous goes. A mark naming only the current
  # build comes first: what is installed is not known until this run ends.
  if test "$state_previous" = "$cur"; then
    begin_moves "$cur" "$cur" "$moving"
    if ! rm -f "$releases/previous" || ! flush "$releases"; then
      die "could not remove $releases/previous, which names the current build; nothing installed"
    fi
    state_previous=
  fi
  # A build saved by an older ti-release lacks some programs (the starter,
  # ti-gateway-heal, universe-rank): keep each one now installed with it.
  begin_moves "$from" "$tag" "$moving" "$undo"
  keep_uncarried "$cur"
  if ! install_from "$stage" "$tag" || { test "$engine" = 0 && ! match_operator "$stage" "$tag"; } || ! restart_dashboard_verified; then
    log "$tag did not install, or the dashboard did not stay up on it; putting $cur back"
    die_after_put_back "$cur" "release $tag not installed" previous
  fi
  # Keep the new build; a folder of the same tag (the previous build, when its
  # tag is released again) is replaced only now that the release succeeded.
  # If keeping it fails, try to restore the old build (server.md, "If a release fails part way").
  kept=1
  if ! write_tags "$stage" "$tag" || ! check_tags "$stage" "$tag"; then
    kept=0
  elif test -d "$releases/$tag"; then
    # A signal can run the exit trap as soon as mv returns. Protect the
    # original weekend copies through the final flush (docs/manual/server.md, "Release state").
    keep_replaced=1
    require_publish "releases/$tag"
    if mv "$releases/$tag" "$releases/.replaced"; then
      printf '%s\n' "$tag" >"$releases/.replaced/TAG" || true
    else
      kept=0
    fi
  fi
  if test "$kept" = 1 && ! { require_publish "releases/$tag" && mv "$stage" "$releases/$tag"; }; then
    kept=0
    if test -d "$releases/.replaced" && ! { require_publish "releases/$tag" && mv "$releases/.replaced" "$releases/$tag"; }; then
      printf '%s\n' "$tag" >"$releases/.replaced/TAG" || true
      kept_at=$releases/.replaced
      rescue=$releases/.rescue-$tag
      n=0
      while test -e "$rescue"; do n=$((n + 1)); rescue=$releases/.rescue-$tag.$n; done
      require_publish "$rescue"
      if mv "$releases/.replaced" "$rescue"; then kept_at=$rescue; fi
      log "ALERT: the kept build $tag could not be moved back; its only copy is $kept_at (state still names it as previous); move it to $releases/$tag by hand"
    else
      # Moved back: the note no longer applies there; a failed removal changes nothing.
      keep_replaced=0
      rm -f "$releases/$tag/TAG" || true
    fi
  fi
  if test "$kept" = 0; then
    log "$tag was installed but could not be kept under $releases; putting $cur back"
    die_after_put_back "$cur" "release $tag not recorded" previous "${kept_at:+; ALERT: the kept build is at $kept_at}"
  fi
  # A change of build makes moved, an older list, no list of this run's: it
  # goes, on disk, before anything else records this run, so a run cut short
  # from here on without moved.done leaves the next rollback refused rather
  # than reading an older list for the same two builds (fail closed,
  # docs/manual/server.md, "Installing by class").
  if test "$cur" != "$tag" && test -e "$releases/moved"; then
    require_publish releases/moved
    if ! rm -f "$releases/moved" || ! flush "$releases"; then
      unfinished_stop "could not remove $releases/moved, an older list of what a rollback undoes"
    fi
  fi
  # Every program of moved.next is now in place and nothing after this puts
  # the old build back, so the record goes before the state writes: a run cut
  # short at previous or current leaves a list the next run may take. Without
  # the record the next run does not take moved.next for this run's list, so
  # the run stops unfinished instead, and a record it may have left goes too.
  if ! record_finished; then
    rm -f "$releases/moved.done" || true
    unfinished_stop "could not record in $releases/moved.done that it finished"
  fi
  # previous goes first, as current_build expects.
  if test "$cur" != "$tag"; then write_state previous "$cur" || exit 1; fi
  write_state current "$tag" || exit 1
  if ! flush_finished "$tag"; then
    unfinished_stop "could not be forced to disk"
  fi
  keep_replaced=0
  end_moves
  # The copies kept with $cur stay with it while it is the previous build, so a
  # rollback to it puts them back (docs/manual/server.md, "Upgrading from the
  # six-program ti-release").
  prune "$tag" "$state_previous"
  pending_kept=0
  if test "$engine" = 1 && ! clear_pending; then pending_kept=1; fi
  report "$cur" "$tag" "$before"
  if test "$pending_kept" = 1; then die_pending_kept "release $tag"; fi
  exit 0
fi

# A shell error can skip the rest of the release block. Only an explicit
# rollback may put the previous build back.
test "$mode" = rollback || die "release did not finish; refusing rollback; nothing installed"
cur=$state_current
prev=$state_previous
test -n "$prev" && test -d "$releases/$prev" || die "no previous build to roll back to"
check_dir "$releases/$prev" || die "the previous build ($prev) is damaged; nothing changed"
test -n "$cur" && test -d "$releases/$cur" || die "the current build's folder is missing, so it could not be put back; nothing changed"
finish=$cur
if test "$cur" = initial; then finish='<tag>'; fi
test -z "$state_installing" || die "the last install or rollback did not finish, so the installed programs may be from more than one build and a rollback could leave some of them; nothing changed. Finish it first: sudo ti-release$(class_flag "$releases/installing") $finish, or a newer tag"
test "$prev" != "$cur" || die "no previous build to roll back to: an install of it died before it was recorded; nothing changed"
if ! holds "$releases/$prev" ti-gateway-start; then
  die "rolling back to $prev is refused: it holds no ti-gateway-start (it was saved, or installed by hand, before the starter joined the release), so its ti-reporter predates the flags the installed reporter unit passes and would fail every firing. Roll forward instead: sudo ti-release$(class_flag "$releases/moved") $cur or a newer tag; nothing changed"
fi
unknown=$(unknown_unit "$releases/$prev")
test -z "$unknown" || die "rolling back to $prev is refused: its ti-reporter does not know $unknown, which the installed reporter unit names, and would fail every firing. Roll forward instead: sudo ti-release$(class_flag "$releases/moved") $cur or a newer tag; nothing changed"
check_dir "$releases/$cur" || die "the kept copy of the current build ($cur) failed its checksums, so it could not be put back; nothing changed"
drop_legacy_starter "$cur"
check_kept "$cur" || die "a copy kept with the current build ($cur) failed its check, so it could not be put back; nothing changed. Remove that copy and its .sha256 by hand only once the program installed now is known good"
if left=$(left_kept "$cur"); then die "a copy kept with the current build ($cur) was left by a run that could not remove it ($left), so a later failed install could put that old copy back; nothing changed. Once the programs installed now are known good, remove it and its .sha256 by hand (docs/manual/server.md, If a release fails part way)"; fi
check_kept "$prev" || die "a copy kept with the previous build ($prev) failed its check, so it could not be installed; nothing changed. Roll forward instead, or remove that copy and its .sha256 by hand and install the program it stood for with provision.sh services"
# Only what the last install moved is put back; the rest is left exactly as it
# is. One it moved that the previous build does not carry comes back from its
# kept copy, so it must be there. With no list at all, from before there was
# one, it moved every program.
if test -e "$releases/moved" || test -e "$releases/$cur/.tags"; then
  moving=$(moved_between "$releases/moved" "$prev" "$cur") || die "$releases/moved does not say what the install between $prev and $cur replaced, so a rollback cannot tell what to put back; nothing changed. Roll forward instead: sudo ti-release with a newer tag"
else
  moving=$programs
fi
# A rollback, with or without --engine, whose list names no auto or weekend
# program is refused: it would swap the records with every application program
# left on the current build (docs/manual/server.md, "Release state").
some=0
for p in $moving; do
  if test "$(class_of "$p")" != engine; then some=1; fi
done
test "$some" = 1 || die "$releases/moved names no auto or weekend program, so a rollback would swap the records and leave the application programs behind; nothing changed. Roll forward instead: sudo ti-release with a newer tag"
for p in $programs; do
  test "$(class_of "$p")" != engine || continue
  had=$(recorded "$releases/$prev" "$p")
  if ! printf '%s\n' "$moving" | tr ' ' '\n' | awk -v f="$p" '$1 == f { found = 1 } END { exit !found }'; then
    untouched="$untouched $p"
  elif held_back "$releases/$prev" "$p" && test "${had#* }" != none && test ! -f "$releases/$prev/$(kept_name "$p")"; then
    die "the previous build ($prev) left $p on ${had%% *}, and no copy of it was kept, so it could not be put back; nothing changed. Roll forward instead: sudo ti-release$(class_flag "$releases/moved") $cur or a newer tag"
  fi
done
untouched=${untouched# }
# The pair moves together or not at all; only the hand-installed build can lack one.
if test "$engine" = 1 && { ! lists "$releases/$prev" ti-engine || ! lists "$releases/$prev" operator; }; then
  die "the previous build ($prev) does not hold both ti-engine and operator, so the pair cannot be put back; nothing changed. sudo ti-release --rollback puts back its other programs"
fi
# The previous build's engine passes the check an --engine install makes
# (docs/manual/shadow-replay.md, "In the release and nightly on main"). Only
# the hand-installed build is exempt: it was never a release, and no tag can be
# named initial.
if test "$engine" = 1 && test "$prev" != initial; then
  refusal="the engine of the previous build ($prev) is not installable (docs/manual/shadow-replay.md); nothing changed. sudo ti-release --rollback puts back its other programs"
  check_replay_result "$releases/$prev" || die "$refusal"
  require_gh "nothing changed"
  rm -rf "$releases/.staging"
  mkdir -p "$releases/.staging"
  commit=$(tag_commit "$prev") || die "could not read the commit $prev names from $api_url (a rate limit, the network, or a bad answer); nothing changed; try again later"
  verify_attested "$releases/$prev" shadow-replay.txt "$prev" "$commit" || die "shadow-replay.txt failed its build attestation for $prev (commit $commit): $refusal"
fi
if test "$engine" = 1; then check_engine_entries; fi
if test "$engine" = 1 && test "$(cat "$bin/BUILD" 2>/dev/null || true)" != "$cur"; then
  log "WARNING: installed engine build $(cat "$bin/BUILD" 2>/dev/null || echo unknown) differs from current programs build $cur; --engine --rollback installs the engine from previous programs release $prev, which may not be the engine that was running. Compare engine: with previous: in --status first."
fi
open_window
refuse_if_engine_busy
ensure_window
keep_engine
refuse_if_engine_busy
begin_moves "$prev" "$cur" "$(printf '%s' "$moving" | tr '\n' ' ')"
keep_uncarried "$cur"
if ! install_from "$releases/$prev" || ! restore_kept "$prev" || { test "$engine" = 0 && ! match_operator; } || ! restart_dashboard_verified; then
  log "rolling back to $prev failed, or the dashboard did not stay up on it; putting $cur back"
  die_after_put_back "$cur" "not rolled back: $prev did not install or the dashboard did not come back (check journalctl -u ti-dashboard)" current
fi
# The programs put back from copies kept with $prev may have no other copy, so
# they and bin are on disk before current names $prev or the copies kept with
# it go (docs/manual/server.md, "After an install or rollback that died"). An
# engine is installed only at an approved fresh run (ADR 0027 section 6).
if ! flush_finished "$prev"; then
  at_fresh_run=
  if test "$engine" = 1; then at_fresh_run=" at the approved fresh run"; fi
  # The hand-installed build has no tag to install again, so from it the run is
  # finished by installing the build it was rolling back to.
  redo="$finish$at_fresh_run, and roll back again"
  if test "$cur" = initial; then redo="$prev$at_fresh_run, which finishes the rollback"; fi
  die "$prev is installed but could not be forced to disk, so the records still name $cur, the copies kept with $prev were left, and $releases/installing is kept: the rollback counts as unfinished. Check the disk, then finish it: sudo ti-release$(finish_flag) $redo"
fi
# previous goes first, as current_build expects.
write_state previous "$cur" || exit 1
# Before $prev is the current build: keep_uncarried never replaces a copy kept
# with that one, so a later failed install would put these old ones back.
prev_had=0
if left_kept "$prev" >/dev/null; then prev_had=1; fi
prev_left=0
drop_kept "$prev" || prev_left=1
# The copies are gone from the disk before current names the build, as in
# put_back and the settle step, or a power cut could bring them back. The
# message words the state as it is: previous already names $cur, so --status
# reads the build rolled back to as current through the mark (docs/manual/
# server.md, "After an install or rollback that died"); an engine is installed
# only at an approved fresh run (ADR 0027 section 6).
if ! flush "$releases/$prev"; then
  after=
  if test "$prev_left" = 1; then
    after=" after a kept copy or its checksum could not be removed (see the WARNING or ALERT above)"
  elif test "$prev_had" = 1; then
    after=" after the copies kept with it were removed"
  fi
  at_fresh_run=
  engine_note=
  if test "$engine" = 1; then
    at_fresh_run=" at the approved fresh run"
    engine_note=", and the engine install stays unfinished too"
  fi
  # A copy or checksum left behind can stop the finishing run (restored_kept,
  # drop_kept) until it is removed, so its removal comes first. The finishing
  # command, unless it carries --auto-only, replaces the weekend programs put
  # back from the copies kept with $prev, so it runs at a weekend.
  first=
  if test "$prev_left" = 1; then first="remove what the WARNING or ALERT above names (the copy, its .sha256, or both) by hand once the installed programs are known good, "; fi
  weekend_note=
  if test "$(finish_flag)" != " --auto-only"; then
    for p in $moving; do
      if test "$(class_of "$p")" = weekend && held_back "$releases/$prev" "$p"; then
        weekend_note="; it also replaces the weekend programs put back from the copies kept with $prev with that tag's own, so run it at a weekend"
        break
      fi
    done
  fi
  next="Check the disk, ${first}then finish it: sudo ti-release$(finish_flag) $prev$at_fresh_run, which records it and finishes the rollback$weekend_note"
  # A copy left whose checksum is gone stops the finishing command for the
  # owner (restored_kept), and removing it by hand would pass over that stop,
  # so everything stays in place; a checksum left alone can still be checked
  # against the installed program, so its removal stays above (fail closed,
  # docs/manual/server.md, "After an install or rollback that died"). Only a
  # program the rollback moved is checked there, so only its copy counts here.
  for p in $moving; do
    test "$(class_of "$p")" != engine || continue
    k=$releases/$prev/$(kept_name "$p")
    if test -f "$k" && test ! -e "$k.sha256" && test ! -L "$k.sha256"; then
      next="Check the disk, keep every copy and checksum left in $releases/$prev in place, and stop and ask the owner to decide which program should be installed: a copy kept with $prev has no checksum, so the finishing command, sudo ti-release$(finish_flag) $prev$at_fresh_run, stops until then$weekend_note"
      break
    fi
  done
  # The hand-installed build has no tag to install again, and what is left
  # with it may be the only record of a program, so nothing is removed.
  if test "$prev" = initial; then next="Check the disk, keep any copies and checksums left in $releases/initial, and stop and ask the owner: there is no tag to finish it with"; fi
  die "ALERT: the folder $releases/$prev could not be forced to disk$after, so previous names $cur, current is still $cur on disk, and $releases/installing is kept: sudo ti-release --status shows $prev as current: and the rollback counts as unfinished$engine_note. $next (docs/manual/server.md, After an install or rollback that died)"
fi
write_state current "$prev" || exit 1
finish=$prev
if test "$prev" = initial; then finish='<tag>'; fi
flush_finished "$prev" || die "$prev is installed but could not be forced to disk, so $releases/installing is kept and the rollback counts as unfinished. Check the disk, then finish it: sudo ti-release$(finish_flag) $finish"
end_moves
pending_kept=0
if test "$engine" = 1 && ! clear_pending; then pending_kept=1; fi
report "$cur" "$prev" "$before"
if test "$pending_kept" = 1; then
  note=''
  if test "$prev_left" = 1; then note="; a copy kept with $prev could not be removed: see the WARNING or ALERT above, and remove it by hand before the next install"; fi
  die_pending_kept "the rollback to $prev" "$note"
fi
if test "$prev_left" = 1; then
  die "the rollback to $prev is installed and recorded, but a copy kept with $prev could not be removed; see the WARNING or ALERT above, and remove it by hand before the next install"
fi
