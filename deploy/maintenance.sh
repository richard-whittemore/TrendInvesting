#!/bin/bash
# ti-maintenance: open, close or show the host's maintenance window, the
# bounded quiet period in which an install's own noise pages no one.
#
#   sudo ti-maintenance start [--replace] [DURATION]
#                                          open a window: 15 minutes by default,
#                                          30 at most (10m, 90s, or a bare
#                                          number of minutes); prints the
#                                          window's id on a line "id <hex>".
#                                          Refuses (status 3) while a window is
#                                          open; --replace replaces it
#   sudo ti-maintenance end [--id ID]      close it; with --id, only the window
#                                          that has that id (ti-release closes
#                                          only the window it opened). With
#                                          --id it refuses (status 1) unless
#                                          it can confirm the marker: a
#                                          regular file, or none at all.
#                                          Plain end removes the marker file
#                                          or link without checking it
#   ti-maintenance status                  say whether one is open, and until when
#   ti-maintenance left                    print the seconds a window has left, 0 if none
#   ti-maintenance is-open                 exit 0 when one is open, 1 when not
#                                          (what ti-release asks, so it never
#                                          overwrites or ends a window you opened)
#
# While a window is open the reporter still fires and still pings the outside
# heartbeat; it RECORDS failed units and a logged-out Gateway without paging
# them, and pages whatever is still wrong at the first firing after the window
# closes. An order refused, a halt, a Degraded state, a reconciliation that did
# not match and the other capital-safety alerts are never held (internal/report,
# maintenance.go; ADR 0019, "Alerting"). `ti-release` opens and closes a window
# itself (docs/manual/server.md, "Installing a release").
#
# The marker is /run/ti-maintenance/maintenance.json. The folder is made by
# root and writable by root alone, so no other user can replace, swap or link
# anything in it; the reporter, the failed-unit hook and the dashboard only
# read it (they run as another user and see /run read-only). It is on /run, so
# a reboot ends a window, which one of at most 30 minutes may not outlive
# anyway. The file is created exclusively, with the mode root's umask gives
# (0644), under a name no one can guess, and renamed into place; no path is
# chmodded or chowned. It is written by a shell script, not a Go program:
# ti-release is a shell script that must work while the Go programs are being
# replaced, and a seventh program would join the release's checksum, build and
# attestation lists for a dozen lines of work.
#
# Every command takes the lock /run/ti-maintenance/.lock (flock, with a time
# limit), so a start can never land between an
# end --id's check of the window's id and its removal of the file, and two
# starts cannot both pass the check that no window is open.
#
# The marker has ONE layout, written only here and accepted only in this form
# by this script and by internal/maintenance (fixtures:
# internal/maintenance/testdata/markers, run through both): lower-case keys in
# a fixed order and no spaces, UTC times to the second ending in Z, the same
# times as seconds since the epoch (no leading zeros), one object and a newline (see
# read_marker for the newline policy). Anything else, a NUL byte, a read that fails,
# or a window of more than 30 minutes, or one not yet begun, reads as no
# window. The file is read once and every field is taken from that one read. No
# reader removes a marker, expired or not: it reads closed whoever sees it,
# and the next start replaces it, so a start in flight is never undone.
#
# Settings for tests (the server needs none): TI_MAINTENANCE_FILE, TI_MAINTENANCE_FLOCK,
# TI_MAINTENANCE_LOCK_WAIT, TI_MAINTENANCE_AFTER_CHECK,
# TI_MAINTENANCE_NOW (epoch seconds), TI_MAINTENANCE_NO_ROOT.
set -euo pipefail

file=${TI_MAINTENANCE_FILE:-/run/ti-maintenance/maintenance.json}
max_s=1800
default_s=900

die() { printf 'ti-maintenance: %s\n' "$*" >&2; exit 1; }
now() { printf '%s' "${TI_MAINTENANCE_NOW:-$(date +%s)}"; }
iso() { date -u -d "@$1" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -r "$1" +%Y-%m-%dT%H:%M:%SZ; }
need_root() {
  if test "${TI_MAINTENANCE_NO_ROOT:-0}" != 1 && test "$(id -u)" -ne 0; then
    die "run as root (sudo ti-maintenance ...)"
  fi
}

# seconds DURATION: the duration in seconds, or nothing if it is not one. At
# most five digits are read, so the arithmetic below cannot overflow.
seconds() {
  [[ $1 =~ ^[0-9]{1,5}[ms]?$ ]] || return 1
  case $1 in
    *m) printf '%s' "$(( 10#${1%m} * 60 ))" ;;
    *s) printf '%s' "$(( 10#${1%s} ))" ;;
    *) printf '%s' "$(( 10#$1 * 60 ))" ;;
  esac
}

layout='^\{"id":"([0-9a-f]{16})","opened":"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z)","until":"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z)","opened_unix":(0|[1-9][0-9]{0,11}),"until_unix":(0|[1-9][0-9]{0,11})\}$'

# read_marker: reads the marker once and sets marker_id and marker_until to the
# window open now (empty when there is none or the marker cannot be trusted).
marker_id=
marker_until=
read_marker() {
  local raw body o u t
  marker_id=
  marker_until=
  test -r "$file" || return 0
  # One read of the file: every field below comes from this one snapshot. A
  # failed read (cat's status, kept by pipefail) is no window. Bash drops a NUL
  # byte from a command substitution, which would let a marker with a NUL in it
  # read as the layout, so tr turns each NUL into a byte the layout cannot hold;
  # the trailing x keeps a final newline.
  raw=$(cat -- "$file" 2>/dev/null | LC_ALL=C tr '\000' '\001' && printf x) || return 0
  raw=${raw%x}
  # Newline policy (the same in internal/maintenance, docs/manual/alerts-and-dashboard.md,
  # "Maintenance windows"): one object, then at most one newline; the final newline
  # may be missing. A second line, even blank, is not the layout.
  body=${raw%$'\n'}
  [[ $body != *$'\n'* ]] || return 0
  [[ $body =~ $layout ]] || return 0
  o=${BASH_REMATCH[4]}
  u=${BASH_REMATCH[5]}
  t=$(now)
  test "$u" -ge "$o" && test $((u - o)) -le "$max_s" || return 0
  test "$t" -ge "$o" && test "$t" -lt "$u" || return 0
  test "$(iso "$o")" = "${BASH_REMATCH[2]}" && test "$(iso "$u")" = "${BASH_REMATCH[3]}" || return 0
  marker_id=${BASH_REMATCH[1]}
  marker_until=$u
}

# take_lock: the commands that change or judge the marker run one at a time,
# each waiting at most TI_MAINTENANCE_LOCK_WAIT seconds (10) for its turn and
# failing with "maintenance lock busy" when it cannot have it, so a stalled
# holder never blocks ti-release's cleanup for ever. flock(1) is required: a
# lock that outlives its owner (a lock folder) would block every later command.
# A reader that cannot write the folder takes the lock for reading, or none when
# there is no lock yet (there is then no writer either).
lockfile=$(dirname "$file")/.lock
flock_cmd=${TI_MAINTENANCE_FLOCK:-flock}
take_lock() {
  command -v "$flock_cmd" >/dev/null 2>&1 || die "flock (util-linux) is required and is not installed; nothing changed"
  if ( : >>"$lockfile" ) 2>/dev/null; then
    exec 9>>"$lockfile"
  elif test -r "$lockfile"; then
    exec 9<"$lockfile"
  else
    return 0
  fi
  "$flock_cmd" -w "${TI_MAINTENANCE_LOCK_WAIT:-10}" 9 || die "maintenance lock busy: another ti-maintenance command is holding it; nothing changed"
}

cmd=${1:-}
case $cmd in
  start)
    need_root
    shift
    replace=0
    if test "${1-}" = --replace; then replace=1; shift; fi
    test $# -le 1 || die "usage: ti-maintenance start [--replace] [DURATION]"
    d=${1-}
    if test $# -lt 1; then
      secs=$default_s
    else
      secs=$(seconds "$d") || die "'$d' is not a duration (10m, 90s, or a number of minutes up to 30)"
    fi
    test "$secs" -ge 1 || die "the window must be at least a second long"
    test "$secs" -le "$max_s" || die "a window is at most 30 minutes; '$d' is longer, so none was opened"
    dir=$(dirname "$file")
    ( umask 022; mkdir -p "$dir" ) || die "could not make $dir"
    take_lock
    # The window counts from when the lock is got, not from when this command
    # began waiting for it.
    t=$(now)
    end=$((t + secs))
    read_marker
    if test -n "$marker_until" && test "$replace" = 0; then
      echo "ti-maintenance: a window is already open until $(iso "$marker_until") (id $marker_id); nothing changed. End it first, or start --replace" >&2
      exit 3
    fi
    id=$(od -An -tx1 -N8 /dev/urandom | tr -d ' \n')
    pub=$(mktemp -u "$dir/.maintenance.XXXXXXXXXX")
    # Created exclusively with the umask's mode (0644), then renamed over the
    # marker: nothing is ever chmodded or chowned by name.
    ( umask 022; set -o noclobber
      printf '{"id":"%s","opened":"%s","until":"%s","opened_unix":%s,"until_unix":%s}\n' "$id" "$(iso "$t")" "$(iso "$end")" "$t" "$end" >"$pub" ) || { rm -f "$pub"; die "could not write the marker"; }
    # Durable before the rename, and the rename before this returns.
    sync "$pub" 2>/dev/null || sync
    mv -f "$pub" "$file" || { rm -f "$pub"; die "could not write the marker"; }
    sync "$dir" 2>/dev/null || sync
    printf 'id %s\n' "$id"
    printf 'ti-maintenance: maintenance window open until %s (%s seconds); capital-safety alerts still page\n' "$(iso "$end")" "$secs"
    ;;
  end)
    need_root
    take_lock
    if test "${2-}" = --id; then
      test $# -eq 3 && [[ $3 =~ ^[0-9a-f]{16}$ ]] || die "usage: ti-maintenance end [--id ID]"
      # Only the window with that id, checked and removed under the lock: one
      # started since, by anyone else, stays. The marker is looked up with
      # lstat before anything opens it, and only a regular file that is not a
      # symlink is then read, by name. The lookup and the read are two steps:
      # only root can write the marker folder, so only root could swap the
      # entry between them. "Not found" (no marker, or no marker folder) is proof
      # there is no window to close. Anything else at the path (a symlink,
      # folder or FIFO) and any other lookup error (EIO, ELOOP, EACCES, or no
      # python3) confirms neither, so the window is left as it is and the
      # command fails: ti-release must not report a close it cannot prove
      # (fail closed; docs/manual/server.md, "Installing a release").
      raw=
      s=0
      why=$(python3 -I -c 'import errno, os, stat, sys
try:
    st = os.lstat(sys.argv[1])
except OSError as e:
    if e.errno == errno.ENOENT:
        sys.exit(3)
    print(e.strerror)
    sys.exit(4)
if not stat.S_ISREG(st.st_mode):
    print("it is not a regular file")
    sys.exit(4)' "$file" 2>&1) || s=$?
      case $s in
        0) raw=$(cat "$file") || die "could not read $file to close window $3; left as it is" ;;
        3) ;;
        *) die "could not look up $file to close window $3 (${why:-lookup failed}); left as it is" ;;
      esac
      if [[ $raw =~ $layout ]] && test "${BASH_REMATCH[1]}" = "$3"; then
        if test "${TI_MAINTENANCE_NO_ROOT:-0}" = 1 && test -n "${TI_MAINTENANCE_AFTER_CHECK:-}"; then eval "$TI_MAINTENANCE_AFTER_CHECK"; fi
        rm -f "$file"
      else
        echo "ti-maintenance: the open window (if any) is not window $3; left as it is"
        exit 0
      fi
    else
      test $# -eq 1 || die "usage: ti-maintenance end [--id ID]"
      rm -f "$file"
    fi
    # The removal is on disk before success is reported: a power cut must not
    # bring an earlier marker back.
    sync "$(dirname "$file")" 2>/dev/null || sync || die "could not make the close durable"
    echo "ti-maintenance: maintenance window closed; whatever is still broken pages at the reporter's next firing, within 5 minutes"
    ;;
  status)
    take_lock
    read_marker
    if test -z "$marker_until"; then
      echo "maintenance window closed"
    else
      printf 'maintenance window open until %s (%s seconds left, id %s)\n' "$(iso "$marker_until")" "$((marker_until - $(now)))" "$marker_id"
    fi
    ;;
  left)
    take_lock
    read_marker
    if test -z "$marker_until"; then echo 0; else echo $((marker_until - $(now))); fi
    ;;
  is-open)
    take_lock
    read_marker
    test -n "$marker_until"
    ;;
  *)
    echo "usage: ti-maintenance start [--replace] [DURATION] | end [--id ID] | status | left | is-open" >&2
    exit 1
    ;;
esac
