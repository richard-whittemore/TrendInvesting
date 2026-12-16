#!/bin/bash
# Opens an issue for a release run that failed, or comments on the one already
# open, so a broken release is seen before an install needs it
# (docs/manual/server.md, "When a release fails"). A run that succeeded with a
# shadow replay that is not a PASS gets an issue of its own title instead: the
# release is published and only its engine is held back (the same chapter, "A
# shadow-replay FAIL holds back the engine"). The release workflow's alert job
# runs it with GH_TOKEN, GH_REPO, TAG, RESULT and RUN_URL set, and REPLAY, the
# recorded verdict, empty when the run ended before one. The issue is in this
# public repository: it names only the tag, the result, the verdict and the
# run, which are public already.
set -euo pipefail

: "${GH_TOKEN:?}" "${GH_REPO:?}" "${TAG:?}" "${RESULT:?}" "${RUN_URL:?}"
replay=${REPLAY:-}
if test "$RESULT" = success && test "$replay" = PASS; then
  echo "alert-failed-release: $TAG was released and its shadow replay passed: nothing to report"
  exit 0
fi

body=$(mktemp)
trap 'rm -f "$body"' EXIT
if test "$RESULT" = success; then
  title="Shadow replay FAIL: the release's engine is held back"
  printf 'The release %s is published, but the shadow replay of its engine is not a PASS (recorded verdict: %s). ti-release --engine refuses it; the other programs install as usual.\n\n' "$TAG" "${replay:-not recorded}" >"$body"
  todo='"A shadow-replay FAIL holds back the engine". Close this issue once a later release says PASS.'
else
  title="Release run failed"
  printf 'The Release run on %s ended with the result: %s.\n\n' "$TAG" "$RESULT" >"$body"
  todo='"When a release fails". Close this issue once a later release is published.'
fi
printf 'Run: %s\n\nWhat to do: docs/manual/server.md, %s\n' "$RUN_URL" "$todo" >>"$body"

# Only this workflow's own issue: anyone can open one with the same title.
# If the list cannot be read, a second issue is better than no alert.
number=$(gh issue list --state open --limit 1000 --json number,title,author \
  --jq "[.[] | select(.title == \"$title\" and .author.login == \"app/github-actions\")][0].number // empty") || {
  echo "alert-failed-release: the open issues could not be read: opening a new one" >&2
  number=""
}
if test -n "$number"; then
  gh issue comment "$number" --body-file "$body"
else
  gh issue create --title "$title" --body-file "$body"
fi
