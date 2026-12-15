#!/bin/bash
# Opens an issue for a release run that failed, or comments on the one already
# open, so a broken release is seen before an install needs it
# (docs/manual/server.md, "When a release fails"). The release workflow's
# alert job runs it with GH_TOKEN, GH_REPO, TAG, RESULT and RUN_URL set. The
# issue is in this public repository: it names only the tag, the result and
# the run, which are public already.
set -euo pipefail

: "${GH_TOKEN:?}" "${GH_REPO:?}" "${TAG:?}" "${RESULT:?}" "${RUN_URL:?}"
title="Release run failed: no release was published"

body=$(mktemp)
trap 'rm -f "$body"' EXIT
{
  printf 'The Release run on %s ended with the result: %s.\n\n' "$TAG" "$RESULT"
  printf 'Run: %s\n\n' "$RUN_URL"
  printf 'What to do: docs/manual/server.md, "When a release fails". Close this issue once a later release is published.\n'
} >"$body"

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
