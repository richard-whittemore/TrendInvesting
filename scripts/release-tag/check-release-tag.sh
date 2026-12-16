#!/bin/bash
# Refuses a release run whose tag is not an annotated v* tag on a commit of
# main, still naming the commit the run started on (docs/manual/server.md,
# "Tagging a release"). The release workflow runs it straight after its
# checkout, in the checkout, with GITHUB_REF and GITHUB_SHA as GitHub sets
# them. Anything it cannot read is a refusal (fail closed, AGENTS.md rule 5).
#
# It reads the tag from origin, never the checkout's own copy:
# actions/checkout overwrites the local tag with the run's bare commit, so
# there every tag looks lightweight. The real tag is left in the checkout,
# where the build stamp needs it (scripts/build-stamp.sh).
set -euo pipefail

refuse() { echo "check-release-tag: $*" >&2; exit 1; }

ref=${GITHUB_REF:-}
sha=${GITHUB_SHA:-}
# A started run must be on a version tag, never a branch: the release is the
# tag.
case $ref in
  refs/tags/v*) ;;
  *) refuse "$ref is not a v* tag: start a release only on a version tag" ;;
esac
test -n "$sha" || refuse "GITHUB_SHA is not set: the commit this run started on is unknown"
tag=${ref#refs/tags/}

git fetch --no-tags --force origin "$ref:$ref" || refuse "$tag could not be read from origin"

# The stamp is `git describe --always --dirty` (ADR 0016), which names only
# annotated tags, so a lightweight tag would be stamped with a commit hash
# and could not be told apart from the tag.
kind=$(git cat-file -t "$ref") || refuse "$tag could not be read"
test "$kind" = tag || refuse "$tag is a lightweight tag: create release tags with git tag -a"

commit=$(git rev-parse --verify --quiet "$ref^{commit}") || refuse "$tag does not name a commit"
test "$commit" = "$sha" || refuse "$tag has moved since this run started: it names $commit, and the run is on $sha"

# By its full name, which origin must list exactly: otherwise git's short-name
# lookup could let a tag called main, or one called refs/heads/main while the
# branch is missing, stand in for the branch.
heads=$(git ls-remote origin refs/heads/main) || refuse "main could not be read from origin"
grep -q $'\trefs/heads/main$' <<<"$heads" || refuse "main could not be read from origin"
git fetch --no-tags origin refs/heads/main || refuse "main could not be read from origin"
git merge-base --is-ancestor "$commit" FETCH_HEAD || refuse "$tag is not on main: only a commit that passed review is released"
