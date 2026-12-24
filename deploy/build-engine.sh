#!/bin/bash
# Builds the server's Go binaries: linux/amd64 by default (the Lightsail
# server), or linux/arm64 with --arch arm64 (the Mac mini's container, which
# runs natively on Apple silicon, never under emulation), stamped with the build
# identity cmd/engine records in every envelope's strategy version
# (scripts/build-stamp.sh: `git describe --always --dirty`, with a dirty
# tree's own tree hash appended; through the Makefile's LDFLAGS). The
# engine refuses -mode dry-run, paper or live on an unstamped build. The
# server has no Go, so the reporter, the dashboard, the owner's tools
# operator and journal-query, and universe-rank, the Go ranker the IRAs' data
# job runs (ti-data@.service), are built here too, from the same commit.
#
#   deploy/build-engine.sh            writes dist/ti-engine, dist/ti-gateway-start, dist/ti-reporter,
#                                     dist/ti-dashboard, dist/operator,
#                                     dist/journal-query, dist/ti-gateway-heal,
#                                     dist/universe-rank, their checksum
#                                     manifest dist/checksums.txt and dist/BUILD
#                                     for linux/amd64, and prints the platform
#                                     and the stamp
#   deploy/build-engine.sh --arch arm64
#                                     the same eight, checksums.txt and BUILD for linux/arm64, from the
#                                     same commit with the same stamp
#   deploy/build-engine.sh ... --out DIR
#                                     writes the eight, checksums.txt and BUILD into DIR instead of
#                                     dist/, which is left as it was
#
# The architecture changes nothing but GOARCH: the default build is the one
# this script always made, byte for byte, and both carry the one stamp of
# the commit. Each run replaces its directory's binaries with that
# architecture's; dist/ is what the Lightsail runbook copies to the server,
# so a build for another machine goes elsewhere with --out.
#
# A dirty working tree is refused: its stamp names a commit the binary was
# not built from. TI_ALLOW_DIRTY=1 overrides that for a local experiment;
# never install such a binary on the server.
#
# Install on the server (docs/manual/server.md, Installing a build).
# On a services-managed server, copy dist/ beside deploy/ and run
# `sudo deploy/provision.sh services`. It validates the architecture of all
# eight programs, requires each to match checksums.txt and the engine's
# embedded stamp to match BUILD.
# On a ti-release-managed server (releases/current exists), install builds
# with ti-release, which installs all eight (its --programs list). Services
# still installs units, settings and ti-data. A running engine picks up the new binary
# at its next fresh run (docs/manual/server.md, Installing a build).
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
usage() { echo "usage: deploy/build-engine.sh [--arch amd64|arm64] [--out DIR]" >&2; exit 1; }
goarch=amd64
out=
while test $# -gt 0; do
  case $1 in
    --arch) test $# -ge 2 || usage; goarch=$2; shift 2 ;;
    --out) test $# -ge 2 && test -n "$2" || usage; out=$2; shift 2 ;;
    *) usage ;;
  esac
done
case $goarch in
  amd64 | arm64) ;;
  *) printf 'build-engine: unsupported architecture %s (amd64 or arm64)\n' "$goarch" >&2; exit 1 ;;
esac
stamp=$(cd "$repo" && scripts/build-stamp.sh --require-clean)
# BUILD carries the stamp, and the services step accepts only this form
# (docs/manual/server.md, "Installing a build").
if ! printf '%s\n' "$stamp" | LC_ALL=C grep -qx '[A-Za-z0-9._-]\{1,64\}'; then
  printf 'build-engine: the stamp %s cannot be a build identity (letters, digits, . _ - only, at most 64); build from a commit without such a tag\n' "$stamp" >&2
  exit 1
fi
out=${out:-$repo/dist}
mkdir -p "$out"
out=$(cd "$out" && pwd)
rm -f "$out/BUILD" "$out/checksums.txt"
cd "$repo"
# The engine is built in a folder of this run's own, never at a path another
# run shares, so builds for two architectures at once cannot take each
# other's binary. The folder is inside the destination, so the move is a
# rename.
stage=$(mktemp -d "$out/.build.XXXXXX")
trap 'rm -rf "$stage"' EXIT
TI_ENGINE_BIN="$stage/ti-engine" GOOS=linux GOARCH=$goarch CGO_ENABLED=0 make --no-print-directory engine BUILD_STAMP="$stamp"
mv "$stage/ti-engine" "$out/ti-engine"
for tool in reporter:ti-reporter dashboard:ti-dashboard operator:operator journal-query:journal-query gateway-start:ti-gateway-start gateway-heal:ti-gateway-heal universe-rank:universe-rank; do
  GOOS=linux GOARCH=$goarch CGO_ENABLED=0 GOTOOLCHAIN=local go build \
    -ldflags "-X github.com/richard-whittemore/TrendInvesting/internal/buildinfo.Version=$stamp" \
    -o "$out/${tool#*:}" "./cmd/${tool%%:*}"
done
# The checksum manifest of the eight and of the BUILD about to be published,
# then the build identity the services step requires beside ti-engine,
# published last: services installs a program only when it and BUILD are the
# ones this manifest lists, so a private copy cannot mix two builds
# (docs/manual/server.md, "Installing a build").
printf '%s\n' "$stamp" >"$out/.BUILD.new"
{
  (cd "$out" && sha256sum ti-engine ti-reporter ti-dashboard operator journal-query ti-gateway-start ti-gateway-heal universe-rank)
  printf '%s  BUILD\n' "$(sha256sum <"$out/.BUILD.new" | cut -d' ' -f1)"
} >"$out/.checksums.txt.new"
mv -f "$out/.checksums.txt.new" "$out/checksums.txt"
mv -f "$out/.BUILD.new" "$out/BUILD"
printf 'build-engine: %s/ti-engine, ti-reporter, ti-dashboard, operator, journal-query, ti-gateway-start, ti-gateway-heal and universe-rank for linux/%s stamped %s\n' "$out" "$goarch" "$stamp"
