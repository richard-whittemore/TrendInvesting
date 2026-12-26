#!/usr/bin/env bash
# gofmt over every .go file under the folder, untracked and git-ignored ones
# included and vendor/ excluded (docs/development.md, "Local checks"):
#   gofmt.sh check [dir]   fails, naming the files, on a file gofmt would change
#                          and on a file gofmt cannot parse; changes nothing
#   gofmt.sh write [dir]   rewrites the files in place
# The file list is NUL-separated, so a path with a space or a newline in it
# stays one argument, and only find's and xargs's -0 forms are used, which GNU
# and BSD (macOS) both have. gofmt's own exit status is kept apart from its
# list of files to change, so a file it cannot parse never reads as clean.
set -euo pipefail

mode=${1:-}
dir=${2:-.}
case "$mode" in
check | write) ;;
*)
  echo "usage: gofmt.sh check|write [dir]" >&2
  exit 2
  ;;
esac

cd "$dir"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

find . -name '*.go' -not -path './vendor/*' -print0 >"$work/files"
# xargs with no input would still run gofmt, which then reads stdin.
if [ ! -s "$work/files" ]; then
  exit 0
fi

if [ "$mode" = write ]; then
  xargs -0 gofmt -w <"$work/files"
  exit 0
fi

status=0
xargs -0 gofmt -l <"$work/files" >"$work/listed" 2>"$work/errors" || status=$?
if [ -s "$work/listed" ]; then
  echo "fmt-check: these files are not gofmt-formatted (run make fmt):" >&2
  cat "$work/listed" >&2
  status=1
fi
if [ -s "$work/errors" ]; then
  echo "fmt-check: gofmt reported errors:" >&2
  cat "$work/errors" >&2
  status=1
fi
if [ "$status" -ne 0 ]; then
  echo "fmt-check: failed" >&2
  exit 1
fi
