#!/bin/bash
# Renders IBC's config.ini for this run from the pinned template and the
# staged login file, into the service's tmpfs runtime directory (mode 0600).
# The password therefore never reaches the disk, the repository or the logs.
# This script never prints a credential value and must never run under
# `set -x`. Runs as ti-gateway from start-gateway.sh, ti-gateway.service's ExecStart.
#
# Inputs (all overridable for the container rehearsal):
#   RUNTIME_DIRECTORY       the service's tmpfs directory
#   IBC_TEMPLATE            the pinned IBC config.ini
#   TI_GATEWAY_RESTART_TIME nightly restart, 12-hour clock, New York time
#   TI_GATEWAY_COLD_RESTART Sunday full re-login (weekly 2FA), 24-hour, New York time
set -euo pipefail
set +x
umask 077

template=${IBC_TEMPLATE:-/opt/ibc/config.ini}
login_file="${RUNTIME_DIRECTORY:?no RuntimeDirectory}/login.env"
if ! test -s "$login_file" || ! test -r "$login_file" || test -L "$login_file"; then
  echo "render-ibc-config: missing, empty, linked or unreadable staged login.env; restart ti-gateway to stage the selected login" >&2
  exit 64
fi
out="${RUNTIME_DIRECTORY:?no RuntimeDirectory}/config.ini"

# Bash read can discard NUL bytes before validation (docs/runbooks/gateway-login.md).
nul_count=$(LC_ALL=C tr -cd '\000' <"$login_file" | wc -c)
if test "$nul_count" -ne 0; then
  echo "render-ibc-config: NUL byte" >&2
  exit 64
fi

# Even the key may be a pasted password. Report only the line number and
# category to the journal (docs/runbooks/gateway-login.md).
userid="" password="" mode="paper" readonly_api="yes" readonly_present=0 second_factor=""
line_number=0
while IFS= read -r line || test -n "$line"; do
  line_number=$((line_number + 1))
  case $line in
    ''|'#'*) continue ;;
    *=*) ;;
    *) echo "render-ibc-config: line $line_number: not a KEY=value assignment" >&2; exit 64 ;;
  esac
  key=${line%%=*}
  value=${line#*=}
  case $key in
    TWS_USERID) userid=$value ;;
    TWS_PASSWORD) password=$value ;;
    TWS_TRADING_MODE) mode=$value ;;
    TWS_READONLY_API) readonly_api=$value; readonly_present=1 ;;
    TWS_SECOND_FACTOR_DEVICE) second_factor=$value ;;
    *) echo "render-ibc-config: line $line_number: unknown key" >&2; exit 64 ;;
  esac
done <"$login_file"

if test -z "$userid" || test -z "$password"; then
  echo "render-ibc-config: TWS_USERID and TWS_PASSWORD are not set in staged login.env (owner step)" >&2
  exit 78
fi
case $mode in paper|live) ;; *) echo "render-ibc-config: TWS_TRADING_MODE must be paper or live" >&2; exit 64 ;; esac
if test "$mode" = live && test "$readonly_present" = 0; then
  echo "render-ibc-config: TWS_READONLY_API must be explicit in live mode in staged login.env" >&2
  exit 64
fi
case $readonly_api in yes|no) ;; *) echo "render-ibc-config: TWS_READONLY_API must be yes or no" >&2; exit 64 ;; esac

if test -n "${TI_GATEWAY_INSTANCE:-}" && test -z "${TI_GATEWAY_API_PORT:-}"; then
  echo "render-ibc-config: TI_GATEWAY_API_PORT is required for a Gateway instance" >&2
  exit 64
fi

# IBC config.ini's OverrideTwsApiPort isolates paper Gateways (server.md,
# "The Traditional IRA's Gateway"). An unset override preserves the template.
# Fail closed: the override must be a port the host guard covers, 4001-4004
# (deploy/etc/nftables/ti-gateway-guard.nft; server.md, "The server's own
# guard on the Gateway's ports"); the guard, this check and
# check-adapter-port.py must keep the same range. An instance must not take
# the joint Gateway's ports, 4001 live and 4002 paper, and the joint Gateway
# must not take an instance's, 4003 or 4004 (server.md, "The Traditional IRA's
# Gateway").
if test -n "${TI_GATEWAY_API_PORT:-}"; then
  if ! [[ $TI_GATEWAY_API_PORT =~ ^[0-9]{1,5}$ ]] ||
     (( 10#$TI_GATEWAY_API_PORT < 1 || 10#$TI_GATEWAY_API_PORT > 65535 )); then
    echo "render-ibc-config: invalid API port" >&2
    exit 64
  fi
  if (( 10#$TI_GATEWAY_API_PORT < 4001 || 10#$TI_GATEWAY_API_PORT > 4004 )); then
    echo "render-ibc-config: API port $((10#$TI_GATEWAY_API_PORT)) is outside the guarded ports 4001-4004; see docs/manual/server.md, \"The server's own guard on the Gateway's ports\"" >&2
    exit 64
  fi
  if test -n "${TI_GATEWAY_INSTANCE:-}" && (( 10#$TI_GATEWAY_API_PORT <= 4002 )); then
    echo "render-ibc-config: API port $((10#$TI_GATEWAY_API_PORT)) is the joint Gateway's (4001 live, 4002 paper); a Gateway instance needs its own; see docs/manual/server.md, \"The Traditional IRA's Gateway\"" >&2
    exit 64
  fi
  if test -z "${TI_GATEWAY_INSTANCE:-}" && (( 10#$TI_GATEWAY_API_PORT > 4002 )); then
    echo "render-ibc-config: API port $((10#$TI_GATEWAY_API_PORT)) belongs to a Gateway instance; the joint Gateway's are 4001 live and 4002 paper; see docs/manual/server.md, \"The Traditional IRA's Gateway\"" >&2
    exit 64
  fi
  export IBC_V_OverrideTwsApiPort=$TI_GATEWAY_API_PORT
fi

# The Gateway itself refuses API clients that are not on the server (127.0.0.1
# is always allowed): IBC rejects the "incoming connection" dialog and trusts no
# other address. The firewall is not the guard, because Tailscale's own input
# rules accept tailnet traffic before ufw looks. BindAddress is not set: in
# IBC 3.24.2 it is the command server's address, not the API's.
# LoginDialogDisplayTimeout is IBC's documented default, pinned so a template
# change cannot alter it: how long IBC waits for the login dialog to appear
# before restarting TWS. IBC 3.24.2 has no setting for a refused login; the
# bounded retry is start-gateway.sh's.
# primary keeps or recovers the existing session against another TWS or Gateway
# session, as IBC 3.24.2 documents. The same is expected for the IBKR app and
# website, but is not yet confirmed by a real event. If the Gateway's logged-out
# page follows, the setting did not hold, and that page's remedy applies
# (docs/manual/server.md, "When another login takes the Gateway's session").
# Values go to awk through the environment, never the command line (ps).
IBC_V_IbLoginId=$userid \
IBC_V_IbPassword=$password \
IBC_V_TradingMode=$mode \
IBC_V_ReadOnlyApi=$readonly_api \
IBC_V_SecondFactorDevice=$second_factor \
IBC_V_AutoRestartTime=${TI_GATEWAY_RESTART_TIME:-11:45 PM} \
IBC_V_ColdRestartTime=${TI_GATEWAY_COLD_RESTART:-09:00} \
IBC_V_ReloginAfterSecondFactorAuthenticationTimeout=yes \
IBC_V_AcceptNonBrokerageAccountWarning=yes \
IBC_V_LoginDialogDisplayTimeout=60 \
IBC_V_ExistingSessionDetectedAction=primary \
IBC_V_CommandServerPort=0 \
IBC_V_AcceptIncomingConnectionAction=reject \
IBC_V_TrustedTwsApiClientIPs='' \
awk '
  BEGIN { n = 0 }
  {
    eq = index($0, "=")
    if (eq > 1 && substr($0, 1, 1) != "#") {
      key = substr($0, 1, eq - 1)
      env = "IBC_V_" key
      if (env in ENVIRON) { print key "=" ENVIRON[env]; seen[key] = 1; next }
    }
    print
  }
  END {
    for (e in ENVIRON) if (index(e, "IBC_V_") == 1) {
      k = substr(e, 7)
      if (!(k in seen)) { print "render-ibc-config: template has no " k > "/dev/stderr"; exit 65 }
    }
  }' "$template" >"$out"
chmod 0600 "$out"
echo "render-ibc-config: wrote config for trading mode $mode, read-only API $readonly_api"
