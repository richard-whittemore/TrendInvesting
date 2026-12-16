#!/bin/sh

set -eu

profile=${1:-coverage.out}
# The Makefile sets the floor; there is no default here.
minimum=${COVERAGE_MIN:?the coverage floor is not set: run make coverage}
# awk reads anything else as 0, a floor every run passes.
case $minimum in
*[!0-9.]* | *.*.* | .)
  echo "the coverage floor, COVERAGE_MIN, is not a plain number: $minimum" >&2
  exit 1
  ;;
esac

if ! test -s "$profile"; then
  echo "coverage profile is missing or empty: $profile" >&2
  exit 1
fi

total=$(go tool cover -func="$profile" | awk '/^total:/ {gsub(/%/, "", $3); print $3}')

if test -z "$total"; then
  echo "could not determine total coverage from: $profile" >&2
  exit 1
fi

echo "total coverage: ${total}% (minimum: ${minimum}%)"

awk -v total="$total" -v minimum="$minimum" 'BEGIN {
  if ((total + 0) < (minimum + 0)) {
    printf "coverage %.1f%% is below required %.1f%%\n", total, minimum > "/dev/stderr"
    exit 1
  }
}'
