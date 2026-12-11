#!/bin/sh
# The server's clock rule (docs/manual/server.md).
set -eu
echo "want #100" # a trailing comment after a string is not read
# shellcheck disable=SC2016
printf '%s\n' "#1" '$x'
