#!/bin/bash
# Installed as systemctl in the first directory of the rehearsal reporter's
# PATH. Copy only the successful data-job sample returned to showUnit
# (cmd/reporter/unitfailed.go), never a summary or another account's sample.
set -euo pipefail
PATH=${PATH#*:}
if test "$*" != "show -p ActiveState -p SubState -p InvocationID ti-data.service"; then
  exec systemctl "$@"
fi
answer=$(systemctl "$@")
printf '%s\n' "$answer" | tee -a "$TI_REPORTS_DIR/data-sample"
