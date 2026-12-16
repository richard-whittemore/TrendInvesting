#!/bin/bash
# Prints the build stamp every envelope's strategy version carries (ADR
# 0016): `git describe --always --dirty`, and for a dirty tree, one with an
# untracked file that is not ignored included, the hash of its whole working
# tree, untracked files included, after "-dirty-". Two
# different uncommitted changes at one commit are then two builds, and a run
# never resumes across builds (ADR 0027, owner decision 2026-10-16). The
# index and working tree are left as they were; the tree's objects are
# written to the repository's object store. Outside a git checkout it
# prints "dev", the unstamped build, which the engine refuses in every mode.
# A tree whose untracked files git cannot list exits 1 and prints no stamp, in
# both forms below. make ignores that exit status, so the Makefile would link
# an empty stamp, which the engine refuses in every mode too.
#
#   scripts/build-stamp.sh                  prints the stamp
#   scripts/build-stamp.sh --require-clean  the same, but a dirty tree is
#                                           refused and no stamp printed: it
#                                           names a commit the build would not
#                                           be made from (docs/manual/server.md,
#                                           "Installing a build").
#                                           TI_ALLOW_DIRTY=1 overrides that for
#                                           a local experiment; never install
#                                           such a build. A tree git cannot
#                                           describe is refused whatever
#                                           TI_ALLOW_DIRTY says: it allows a
#                                           dirty tree, not an unidentified one.
set -euo pipefail

require_clean=0
case $#:${1-} in
  0:) ;;
  1:--require-clean) require_clean=1 ;;
  *) echo "usage: scripts/build-stamp.sh [--require-clean]" >&2; exit 1 ;;
esac

if ! stamp=$(git describe --always --dirty 2>/dev/null); then
  if test "$require_clean" = 1; then
    echo "build-stamp: git cannot describe this tree, so it cannot be shown to be clean; build from a git checkout where \`git describe --always --dirty\` works" >&2
    exit 1
  fi
  echo dev
  exit 0
fi
# `git describe --dirty` ignores untracked files, but `go build` compiles an
# untracked Go file, so an untracked file that is not ignored makes the tree
# dirty too. A listing that fails is refused, never read as "none".
if ! untracked=$(git ls-files --others --exclude-standard); then
  echo "build-stamp: git cannot list the untracked files, so the tree cannot be stamped" >&2
  exit 1
fi
if test "${stamp%-dirty}" = "$stamp" && test -n "$untracked"; then
  stamp=$stamp-dirty
fi
case $stamp in
  *-dirty)
    index=$(mktemp)
    trap 'rm -f "$index"' EXIT
    GIT_INDEX_FILE=$index git read-tree HEAD
    GIT_INDEX_FILE=$index git add -A
    tree=$(GIT_INDEX_FILE=$index git write-tree)
    stamp=$stamp-${tree:0:12}
    if test "$require_clean" = 1 && test "${TI_ALLOW_DIRTY:-0}" != 1; then
      printf 'build-stamp: the working tree is dirty (%s); commit first\n' "$stamp" >&2
      exit 1
    fi
    ;;
esac
echo "$stamp"
