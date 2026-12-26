#!/bin/bash
# Idempotent provisioning for the Trend Investing server (Ubuntu 24.04 LTS,
# x86_64, a Lightsail VM), or for the Mac mini's container (TI_TARGET below).
# Check for unfinished installs before retrying (docs/manual/server.md, Installing a build).
#
#   sudo deploy/provision.sh base       users, packages, automatic updates, Tailscale binaries
#   sudo deploy/provision.sh clock      enable time syncing and refuse to finish unless the clock is good
#   sudo deploy/provision.sh gateway    IBC and IB Gateway (pinned, checksummed)
#   sudo deploy/provision.sh twsapi     IBKR's TWS API and the protobuf wheel it imports: fetched,
#                                       verified, installed into the adapter's environment
#                                       (not part of all)
#   sudo deploy/provision.sh adapter    the IBKR adapter's code and pin file (not part of all)
#   sudo deploy/provision.sh services   systemd units, directories, config stubs
#   sudo deploy/provision.sh firewall   close everything except Tailscale
#   sudo deploy/provision.sh ntfy       the owner's own ntfy server (pinned, checksummed), listening
#                                       on the Tailscale address only; run after Tailscale is
#                                       signed in (not part of all)
#   sudo deploy/provision.sh all        base, clock, gateway, services, then firewall
#                                       if Tailscale is already signed in
#
# Secrets: this script never reads, writes or prints a credential. It creates
# root-only stubs, names only, for the owner to fill in under
# /etc/trend-investing/, outside the repository, and has ti-secrets
# (deploy/secrets.sh) encrypt every secret file still in plain text, a stub
# or an earlier server's file, so none rests on disk unencrypted (ADR
# 0028). ti-secrets asks the owner for the passphrase at the
# terminal only when there is something to encrypt. Do not run it with
# `bash -x`.
#
# TI_REHEARSAL=1 (container rehearsal only): skip steps that need a running
# systemd, a kernel firewall or a network identity.
#
# TI_REHEARSAL_INSTALLER_SHA256_GATEWAY and TI_REHEARSAL_INSTALLER_SHA256_TWSAPI
# (container rehearsal only): the checksum to verify the Gateway's or the TWS
# API's Linux installer against instead of its pin in versions.env, for when
# IBKR has replaced the file at the pinned address (docs/runbooks/
# lightsail-deployment.md, "Bumping a pinned version"). Outside TI_REHEARSAL=1
# either setting stops the provisioner before it does anything.
#
# TI_TARGET selects the machine: lightsail (the default) or mac-mini, the
# local rehearsal container with a real systemd that deploy/mac-mini/up.sh
# creates under Docker Desktop on the owner's Mac (docs/manual/mac-mini.md;
# docs/runbooks/mac-mini.md). There IB Gateway is IBKR's macOS app outside the
# container and nothing listens beyond the Mac's loopback, so the target
# accepts arm64, installs no Tailscale, firewall or Linux Gateway, masks the
# Gateway unit, makes systemd's journal persistent, creates the service users
# at fixed IDs, and checks the clock against a reference, at provisioning and
# every 15 minutes, instead of syncing it. Every other step is the same.
set -euo pipefail
set +x

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck disable=SC1091
. "$here/versions.env"

rehearsal=${TI_REHEARSAL:-0}
target=${TI_TARGET:-lightsail}
etc=/etc/trend-investing
unit_dir=/etc/systemd/system
releases=/opt/trend-investing/releases
gateway_home=/var/lib/ti-gateway
# Absolute, because the vendor installers run from "/" (cd / && runuser ...).
dl_cache=${TI_DOWNLOAD_CACHE-/var/cache/trend-investing}
# The Mac mini's volumes that hold files owned by the service users.
volume_roots=(/etc/trend-investing /var/lib/trend-investing /opt/trend-investing)

log() { printf 'provision: %s\n' "$*"; }
die() { printf 'provision: %s\n' "$*" >&2; exit 1; }
test -n "$dl_cache" || die "TI_DOWNLOAD_CACHE is set but empty"
case $dl_cache in /*) ;; *) dl_cache=$PWD/$dl_cache ;; esac

need_root() { test "$(id -u)" -eq 0 || die "run as root (sudo)"; }

# The distribution's ID and VERSION_ID, read into the caller's shell.
read_os_release() {
  # shellcheck disable=SC1091
  . /etc/os-release
}

# Whether systemd is the running init (it creates this directory at boot).
systemd_running() { test -d /run/systemd/system; }

mac_mini() { test "$target" = mac-mini; }

check_target() {
  case $target in
    lightsail | mac-mini) ;;
    *) die "TI_TARGET must be lightsail (the default) or mac-mini, not '$target'" ;;
  esac
}

check_platform() {
  if mac_mini; then
    # The Mac mini is Apple silicon: its container is arm64, and runs no x86_64
    # installer (the Gateway is the Mac app).
    test "$(uname -m)" = aarch64 || die "the Mac mini target is an arm64 (aarch64) container; this is $(uname -m)"
  else
    # TI_REHEARSAL_ANY_ARCH=1 lets the rehearsal run on an arm64 Docker host,
    # where the x86_64 installer cannot be executed (see TI_REHEARSAL_SKIP_INSTALLER).
    test "$(uname -m)" = x86_64 || test "${TI_REHEARSAL_ANY_ARCH:-0}" = 1 || die "IB Gateway's Linux installer is x86_64 only; this is $(uname -m)"
  fi
  read_os_release
  test "${ID:-}" = ubuntu || die "Ubuntu LTS only (found ${ID:-unknown})"
  case ${VERSION_ID:-} in 24.04) ;; *) die "pinned and rehearsed on Ubuntu 24.04 only (found ${VERSION_ID:-unknown})" ;; esac
}

# check_installer_overrides: refuses the rehearsal-only installer checksums
# outside the rehearsal, set even if empty, so a production run never
# verifies an installer against anything but its pin; refuses them on the
# Mac mini, which runs neither Linux installer; and refuses a value that is
# not a SHA-256.
check_installer_overrides() {
  local name var
  for name in GATEWAY TWSAPI; do
    var=TI_REHEARSAL_INSTALLER_SHA256_$name
    test -n "${!var+set}" || continue
    test "$rehearsal" = 1 || die "$var is the container rehearsal's only (TI_REHEARSAL=1); outside it every installer is verified against its pin in versions.env. Unset it and run again"
    ! mac_mini || die "$var applies to the Linux installers, which the Mac mini target does not run; unset it"
    [[ ${!var} =~ ^[0-9a-f]{64}$ ]] || die "$var must be a SHA-256 (64 lowercase hexadecimal characters), not '${!var}'"
  done
}

# installer_sha NAME PINNED LABEL: sets installer_sha to the checksum NAME's
# installer is verified against: PINNED, or inside the rehearsal
# TI_REHEARSAL_INSTALLER_SHA256_<NAME>, logging both values
# (check_installer_overrides has already refused it anywhere else).
installer_sha() {
  local var=TI_REHEARSAL_INSTALLER_SHA256_$1
  installer_sha=$2
  if test "$rehearsal" = 1 && test -n "${!var:-}"; then
    installer_sha=${!var}
    log "rehearsal: $3 pinned $2, using ${!var} ($var)"
  fi
}

# bounded_fetch URL OUT MAX_SECONDS MAX_BYTES: one download with a connect
# timeout, a time limit per attempt and a size cap, so a stalled or oversized
# transfer ends with an error instead of hanging. An attempt that moves under
# 1 KiB/s for a minute is a stall and ends then; no retry starts once
# MAX_SECONDS have passed, so every attempt together ends within twice
# MAX_SECONDS (curl lets a retry begun inside the limit run its own).
# Success is curl's zero exit and a regular file at OUT: some curl builds
# exit 0 after a failed read (a missing file:// source) and write nothing, so
# the exit status alone would fail open. Any file already at OUT is removed
# first, so one left by an earlier fetch cannot pass for this one; a symlink
# or anything else that is not a regular file at OUT is refused, not removed,
# so nothing outside OUT is deleted or written through.
# The rules are in docs/manual/server.md, "What is pinned".
# deploy/release.sh carries the same function, word for word (ti-release is
# installed as one file and cannot source anything beside it);
# deploy/rehearsal/test-fetch-bounds.sh keeps the two identical.
bounded_fetch() {
  if test -L "$2" || { test -e "$2" && ! test -f "$2"; }; then
    echo "bounded_fetch: $2 is not a regular file; refusing to download over it" >&2
    return 1
  fi
  rm -f -- "$2" || return 1
  curl -fsSL --retry 3 --retry-max-time "$3" --connect-timeout 20 --speed-limit 1024 --speed-time 60 --max-time "$3" --max-filesize "$4" -o "$2" "$1" || return
  if test -L "$2" || ! test -f "$2"; then
    echo "bounded_fetch: curl left no regular file at $2 for $1" >&2
    return 1
  fi
}

# fetch URL SHA256 DEST: download to a cache, verify, then place. A cached
# file that fails its checksum is deleted and fetched again once. Each attempt
# has an hour (the Gateway installer is hundreds of megabytes), a stall ends
# an attempt after a minute, all attempts end within two hours, and the
# transfer has a 2 GiB cap; the checksum is the integrity check.
fetch() {
  local url=$1 sha=$2 dest=$3
  mkdir -p "$dl_cache"
  if test -f "$dest" && echo "$sha  $dest" | sha256sum -c --status -; then
    return 0
  fi
  rm -f "$dest"
  bounded_fetch "$url" "$dest.part" 3600 2147483648 || die "could not download $url within two hours (an hour per attempt, a stall ends an attempt after a minute) and 2 GiB; nothing installed"
  if ! echo "$sha  $dest.part" | sha256sum -c --status -; then
    rm -f "$dest.part"
    die "checksum mismatch for $url (expected $sha); not installing. See the runbook, 'Bumping a pinned version'."
  fi
  mv "$dest.part" "$dest"
}

# The user that writes the owner's instructions into the operator inboxes
# (ADR 0026, kill-switch amendment): not the engine's user, and no unit runs
# as it, so no network-facing unit can write an instruction. Its group is
# the engine's, so it reaches the engines' state directories (0750), and
# the engine reads its records through that group. The base and services
# steps both ensure it, so a server provisioned before it existed gains it
# on a services upgrade. The tool gives each record the inbox's group, which
# the process may do for any group it belongs to; the step checks the
# primary group is ti-trader anyway, so a record's default group is the
# engine's even where the tool did not set it, and so the user is a member
# on a server where it was made another way. Another primary group is set,
# or the step stops naming the mismatch.
#
# ensure_operator_user [UID]: with UID (the Mac mini, whose /etc/passwd is
# made anew with each container while the inboxes it owns are in a volume),
# ti-operator is created at that UID, and an account already holding it, or a
# ti-operator at another UID, is refused as ensure_user refuses its own.
ensure_operator_user() {
  local want=${1:-} holder uid
  if ! id ti-operator >/dev/null 2>&1; then
    if test -n "$want"; then
      holder=$(getent passwd "$want" | cut -d: -f1) || true
      test -z "$holder" || die "UID $want is held by the account '$holder' in this image, so ti-operator cannot be created at it; the operator inboxes in the volumes are owned by $want. Remove that account from the image (deploy/mac-mini/Dockerfile) and run up.sh --recreate"
      useradd --system --uid "$want" --gid ti-trader --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin ti-operator
    else
      useradd --system --gid ti-trader --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin ti-operator
    fi
  elif test -n "$want"; then
    uid=$(id -u ti-operator)
    test "$uid" = "$want" || die "ti-operator is UID $uid here, not $want: this container was provisioned before the IDs were fixed. Re-creating it does not re-own the files already in the volumes, which stay $uid. Run up.sh --recreate, then re-own them in the new container: docker exec --env TI_TARGET=mac-mini CONTAINER /root/deploy/provision.sh reown ti-operator $uid (CONTAINER is ti unless TI_MAC_NAME is set), then run up.sh again (docs/manual/mac-mini.md, 'What can go wrong')"
  fi
  local group
  group=$(id -gn ti-operator)
  if test "$group" != ti-trader; then
    log "ti-operator's primary group is $group; setting it to ti-trader"
    usermod -g ti-trader ti-operator || die "ti-operator's primary group is $group, not ti-trader, and usermod -g ti-trader ti-operator failed; fix it by hand and run again"
    group=$(id -gn ti-operator)
    test "$group" = ti-trader || die "ti-operator's primary group is still $group, not ti-trader; fix it with usermod -g ti-trader ti-operator and run again"
  fi
}

# ensure_user NAME HOME [ID]: the service user NAME, with its own group, and
# its home. With ID, the user and its group are created at that UID and GID,
# and a user already there at another ID, or another account holding ID, is
# refused rather than adopted.
ensure_user() {
  local name=$1 home=$2 want=${3:-} holder
  if ! id "$name" >/dev/null 2>&1; then
    if test -n "$want"; then
      holder=$(getent passwd "$want" | cut -d: -f1) || true
      test -z "$holder" || die "UID $want is held by the account '$holder' in this image, so $name cannot be created at it; the files in the volumes are owned by $want. Remove that account from the image (deploy/mac-mini/Dockerfile) and run up.sh --recreate"
      # A group of this name at this GID is one an earlier run made before
      # it was cut off: reused, so that a re-run converges.
      holder=$(getent group "$want" | cut -d: -f1) || true
      if test "$holder" != "$name"; then
        test -z "$holder" || die "GID $want is held by the group '$holder' in this image, so $name's group cannot be created at it. Remove that group from the image (deploy/mac-mini/Dockerfile) and run up.sh --recreate"
        groupadd --system --gid "$want" "$name"
      fi
      useradd --system --uid "$want" --gid "$want" --home-dir "$home" --create-home --shell /usr/sbin/nologin "$name"
    else
      useradd --system --user-group --home-dir "$home" --create-home --shell /usr/sbin/nologin "$name"
    fi
  elif test -n "$want"; then
    # A container provisioned before the IDs were fixed: its files in the
    # volumes are owned by the old IDs, and a re-creation, which only makes
    # /etc/passwd anew, leaves them so. The remedy names the re-owning pass,
    # by number, which needs no account to exist.
    local uid gid
    uid=$(id -u "$name")
    gid=$(id -g "$name")
    test "$uid:$gid" = "$want:$want" || die "$name is $uid:$gid here, not $want:$want: this container was provisioned before the IDs were fixed. Re-creating it does not re-own the files already in the volumes, which stay $uid:$gid. Run up.sh --recreate, then re-own them in the new container: docker exec --env TI_TARGET=mac-mini CONTAINER /root/deploy/provision.sh reown $name $uid $gid (CONTAINER is ti unless TI_MAC_NAME is set), then run up.sh again (docs/manual/mac-mini.md, 'What can go wrong')"
  fi
  install -d -o "$name" -g "$name" -m 0750 "$home"
}

step_base() {
  log "needrestart: never restart a trading unit"
  # needrestart restarts services still using an updated library after an
  # update; never a trading unit on its own (an interactive `apt upgrade`
  # lists them unticked): a Gateway restart may need the owner's phone, and
  # an engine or adapter restart belongs to its runbook. They take the library
  # at their nightly or owner-run restart. Written before any package is
  # installed, so this step's own installs restart none either
  # (docs/manual/server.md, "Automatic security updates").
  install -d -m 0755 /etc/needrestart/conf.d
  install -m 0644 /dev/stdin /etc/needrestart/conf.d/50-trend-investing.conf <<'CONF'
# Installed by provision.sh: never restart a trading unit after an update.
$nrconf{override_rc}->{qr(^ti-)} = 0;
CONF

  log "packages"
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq
  if mac_mini; then
    # No Gateway, firewall or X display in the container; sudo for running
    # the owner's tools as ti-trader, and nano for editing the configuration
    # and secret files in place.
    apt-get install -y -qq --no-install-recommends \
      ca-certificates curl unzip unattended-upgrades python3 tzdata sudo nano gnupg >/dev/null
  else
    apt-get install -y -qq --no-install-recommends \
      ca-certificates curl unzip xvfb xauth ufw nftables unattended-upgrades \
      libxtst6 libxrender1 libxi6 libxext6 fontconfig python3 tzdata iptables gnupg >/dev/null
  fi

  log "service users (non-root, no login shell)"
  if mac_mini; then
    # /etc/passwd is on the container's own disk, not in a volume, so a
    # container created again (up.sh --recreate, onto a changed image) creates
    # these users again. Fixed IDs, above the range the image's packages take
    # (system users are 100 to 999, the image's own user 1000), keep them the
    # owners of their files in the volumes.
    ensure_user ti-gateway /var/lib/ti-gateway 2001
    ensure_user ti-trader /var/lib/trend-investing 2002
    ensure_operator_user 2003
  else
    ensure_user ti-gateway /var/lib/ti-gateway
    ensure_user ti-trader /var/lib/trend-investing
    ensure_operator_user
  fi

  log "automatic security updates"
  install -m 0644 /dev/stdin /etc/apt/apt.conf.d/20auto-upgrades <<'CONF'
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
APT::Periodic::AutocleanInterval "7";
CONF
  # Security pocket only. No automatic reboot: a reboot restarts the gateway,
  # which may need the owner's phone. Reboots are a Sunday owner step.
  install -m 0644 /dev/stdin /etc/apt/apt.conf.d/52trend-investing-unattended <<'CONF'
Unattended-Upgrade::Allowed-Origins {
        "${distro_id}:${distro_codename}-security";
        "${distro_id}ESMApps:${distro_codename}-apps-security";
        "${distro_id}ESM:${distro_codename}-infra-security";
};
Unattended-Upgrade::Automatic-Reboot "false";
Unattended-Upgrade::Remove-Unused-Dependencies "true";
CONF

  if mac_mini; then
    step_journal
    log "Mac mini: no Tailscale (nothing listens beyond the Mac's loopback)"
    return 0
  fi

  log "tailscale ${TAILSCALE_VERSION}"
  local tgz="$dl_cache/tailscale_${TAILSCALE_VERSION}_amd64.tgz"
  fetch "$TAILSCALE_URL" "$TAILSCALE_SHA256" "$tgz"
  local tmp
  tmp=$(mktemp -d)
  tar -xzf "$tgz" -C "$tmp" --strip-components=1
  install -m 0755 "$tmp/tailscale" "$tmp/tailscaled" /usr/local/bin/
  if test "$rehearsal" != 1; then
    # tailscaled's own unit, from the pinned tarball, pointed at /usr/local/bin.
    sed 's|/usr/sbin/tailscaled|/usr/local/bin/tailscaled|' "$tmp/systemd/tailscaled.service" >"$unit_dir/tailscaled.service"
    install -m 0644 "$tmp/systemd/tailscaled.defaults" /etc/default/tailscaled
    systemctl daemon-reload
    systemctl enable --now tailscaled
  fi
  rm -rf "$tmp"
}

# systemd's journal kept on disk, in /var/log/journal (a volume of its own on
# the Mac mini), so the reason a unit stopped survives a restart of the
# container and its removal and re-creation (docs/manual/mac-mini.md).
step_journal() {
  log "persistent journal"
  install -d -m 0755 /etc/systemd/journald.conf.d
  install -m 0644 /dev/stdin /etc/systemd/journald.conf.d/50-trend-investing.conf <<'CONF'
[Journal]
Storage=persistent
CONF
  install -d -m 2755 /var/log/journal
  systemd-tmpfiles --create --prefix /var/log/journal
  if test "$rehearsal" != 1 && systemd_running; then
    systemctl restart systemd-journald.service
  fi
}

# The clock (ADR 0019: a clock behind IBKR's makes every snapshot stale and
# withholds every sell). The check is installed first, so the owner can run it
# from /usr/local/libexec/trend-investing after this step even if it fails.
# Where systemd runs, libexec/time-sync.sh keeps a running time daemon or
# installs systemd-timesyncd, and waits for a first sync; the check
# (libexec/clock-check.sh) then refuses unless timedatectl reports the clock
# synchronised or, in a container, unless the clock is within tolerance of an
# outside reference. Re-run safe.
step_clock() {
  install -d -m 0755 /usr/local/libexec/trend-investing
  install -d -m 0755 /etc/trend-investing # holds clock.conf, which the check reads
  install -m 0755 "$here"/libexec/clock-check.sh /usr/local/libexec/trend-investing/
  if mac_mini; then
    # Docker's Linux VM keeps the time (Docker Desktop resynchronises it with
    # the Mac) and the container shares it, so no time daemon runs here even
    # though systemd does; the check always compares the clock with an outside
    # reference (TI_CLOCK_VERIFY=1), since "synchronised" inside the container
    # would describe the VM. ti-clock-check.timer repeats it every 15 minutes.
    log "Mac mini: the Mac keeps the time; checking the clock against a reference"
    TI_CLOCK_VERIFY=1 "$here/libexec/clock-check.sh" || die "the clock is not good: turn on the Mac's automatic date and time, then run 'provision.sh clock' again"
    return 0
  fi
  if test "$rehearsal" != 1 && systemd_running; then
    log "time syncing"
    "$here/libexec/time-sync.sh"
  fi
  log "checking the clock"
  "$here/libexec/clock-check.sh" || die "the clock is not good; fix it and run 'provision.sh clock' again"
}

# fix_ibc_modes DIR: the IBC tree is root's and readable by every service
# user: ti-gateway runs IBC's scripts and reads config.ini, whatever modes the
# zip or root's umask gave the files. The template holds no secrets; the
# credentials are injected into the unit's runtime copy.
fix_ibc_modes() {
  local dir=$1
  chown -R root:root "$dir"
  chmod -R u=rwX,go=rX "$dir"
  chmod 0755 "$dir"/scripts/*.sh "$dir"/*.sh
}

# install_ibc_tree SRC DEST: replaces DEST with SRC's files, then fixes modes.
install_ibc_tree() {
  local src=$1 dest=$2
  rm -rf "$dest"
  install -d -m 0755 "$dest"
  cp -a "$src"/. "$dest"/
  fix_ibc_modes "$dest"
}

step_gateway() {
  if mac_mini; then
    log "Mac mini: no Linux Gateway (the Gateway is IBKR's macOS app, logged in by hand)"
    return 0
  fi
  log "IBC ${IBC_VERSION}"
  local zip="$dl_cache/IBCLinux-${IBC_VERSION}.zip"
  fetch "$IBC_URL" "$IBC_SHA256" "$zip"
  if ! test -f "/opt/ibc/.version-${IBC_VERSION}"; then
    local tmp
    tmp=$(mktemp -d)
    unzip -q "$zip" -d "$tmp"
    install_ibc_tree "$tmp" /opt/ibc
    touch "/opt/ibc/.version-${IBC_VERSION}"
    rm -rf "$tmp"
  else
    # Repairs a tree installed with the zip's own modes, without unpacking it.
    fix_ibc_modes /opt/ibc
  fi

  log "IB Gateway ${GATEWAY_BUILD}"
  local jts=/var/lib/ti-gateway/Jts
  local gateway_dir=$jts/ibgateway/${GATEWAY_MAJOR} sha marker part
  installer_sha GATEWAY "$GATEWAY_SHA256" "the Gateway installer"
  sha=$installer_sha
  marker=$gateway_dir/.installed-${sha}
  # The Gateway tree is ti-gateway's, so root follows no link in it: a linked
  # Jts, ibgateway, Gateway folder or marker stops the step before anything
  # is read, created or installed through it (docs/manual/server.md, "What
  # can go wrong, and what happens then").
  # The check runs again after the download, which can take long enough for
  # a link to be planted meanwhile; Jts itself is made by the service user, so
  # root changes no owner or mode through a link.
  for part in "$jts" "$jts/ibgateway" "$gateway_dir" "$marker"; do
    test ! -L "$part" || die "refusing the Gateway tree: $part is a symbolic link; check what it points at, remove it by hand, and run provision.sh gateway again"
  done
  if ! test -f "$marker"; then
    local installer="$dl_cache/ibgateway-${GATEWAY_BUILD}.sh"
    fetch "$GATEWAY_URL" "$sha" "$installer"
    for part in "$jts" "$jts/ibgateway" "$gateway_dir" "$marker"; do
      test ! -L "$part" || die "refusing the Gateway tree: $part is a symbolic link; check what it points at, remove it by hand, and run provision.sh gateway again"
    done
    (cd / && runuser -u ti-gateway -- install -d -m 0750 "$jts")
    # -q: unattended; -dir: where IBC expects <tws-path>/ibgateway/<major>.
    # Installed as the service user so nothing in the Gateway tree is root's.
    # HOME must be writable: the install4j installer writes there.
    if test "${TI_REHEARSAL_SKIP_INSTALLER:-0}" = 1; then
      log "rehearsal: checksum verified, installer not executed (not x86_64)"
      return 0
    fi
    (cd / && runuser -u ti-gateway -- env HOME=/var/lib/ti-gateway sh "$installer" -q -dir "$gateway_dir" >/dev/null)
    test -x "$gateway_dir/ibgateway" || die "Gateway installer finished but $gateway_dir/ibgateway is missing"
    # The marker is made by the service user with only that user's rights,
    # never by root; set -C makes the creation exclusive, so a file or link
    # that appeared at the path after the check above fails the step instead
    # of being overwritten.
    # shellcheck disable=SC2016 # $1 is the inner shell's, given $marker.
    (cd / && runuser -u ti-gateway -- sh -c 'set -C; : >"$1"' sh "$marker") \
      || die "could not create the Gateway install marker $marker as ti-gateway"
  fi
}

# verify_adapter_venv VENV PINNED_PROTOBUF: the twsapi step's last gate, before
# it records INSTALLED. -I: the venv's own packages only, nothing from the
# current directory. The modules must import; the interpreter must be a real
# venv (sys.prefix is not sys.base_prefix, as the adapter checks at start);
# google.protobuf and ibapi must resolve under the realpath of VENV itself;
# and google.protobuf must be the pinned version. The venv is made with
# --system-site-packages, so a system google/__init__.py (a regular package)
# can shadow the venv's namespace google; the location checks run before the
# version check so that is reported as the shadow it is, not as a version
# mismatch (ibapi_pin.py; ADR 0025).
verify_adapter_venv() {
  local venv=$1 want=$2 py="$1/bin/python3" out real prefix base version pb ib
  real=$(cd "$venv" && pwd -P) || die "$venv does not exist; not recording it"
  "$py" -I -c 'import google.protobuf, ibapi.client, ibapi.contract, ibapi.order, ibapi.wrapper' \
    || die "ibapi did not import from $venv after installing it; not recording it"
  out=$("$py" -I -c 'import os, sys, google.protobuf, ibapi
print(os.path.realpath(sys.prefix)); print(os.path.realpath(sys.base_prefix))
print(google.protobuf.__version__)
print(os.path.realpath(google.protobuf.__file__)); print(os.path.realpath(ibapi.__file__))') \
    || die "could not read where protobuf and ibapi resolve in $venv; not recording it"
  { read -r prefix; read -r base; read -r version; read -r pb; read -r ib; } <<<"$out"
  test "$prefix" != "$base" || die "$venv is not a venv (its interpreter's sys.prefix is the base prefix $base); not recording it"
  case $pb in "$real"/*) ;; *) die "google.protobuf resolves to $pb, outside $venv; not recording it" ;; esac
  case $ib in "$real"/*) ;; *) die "ibapi resolves to $ib, outside $venv; not recording it" ;; esac
  test "$version" = "$want" || die "protobuf $version in $venv, pinned $want; not recording it"
}

# IBKR's TWS API (the adapter's ibapi), fetched and verified against its
# pinned checksum (ADR 0025 point 4, amended 2026-10-16); a mismatch stops
# the step before anything is installed. The one exception is the container
# rehearsal (TI_REHEARSAL=1), where TI_REHEARSAL_INSTALLER_SHA256_TWSAPI
# replaces the x86_64 installer's pin (installer_sha above): the file is then
# verified against that value, which the install record holds as
# TWSAPI_SHA256 beside the pinned TWSAPI_VERSION, so the record names the
# pinned release for a file that may be another build (the rehearsal checks
# the imported version itself; docs/runbooks/lightsail-deployment.md,
# "Bumping a pinned version"). Its own step, run with the
# paper-account test and not by `all`: the pin is IBKR's moving "latest"
# link, so once IBKR replaces the file the checksum fails, and that must not
# block the Gateway or the services.
#
# On Lightsail it runs the verified x86_64 installer unprivileged; on the
# Mac mini's arm64 container (TI_TARGET=mac-mini), where that installer
# cannot run (it starts its own x86_64 Java), it fetches the same release's
# pinned Mac/Unix archive instead and unpacks it with twsapi-archive.py
# (owner decision 2026-10-18: no emulation). Either way it installs the Python client
# (source/pythonclient) as root under $twsapi_root/<version>, then
# into the adapter's own
# environment, $adapter_venv, offline (--no-index, --no-deps: ibapi declares
# no dependencies, but imports protobuf, so the pinned pure-Python protobuf
# wheel is fetched and verified beside the installer, before anything is
# installed, and installed first), and only then writes the install record
# the adapter checks
# at start against the pin installed with its code (adapter/ibkr/ibapi_pin.py):
# a different or missing record and the adapter refuses to start.
twsapi_root=/opt/trend-investing/twsapi
adapter_venv=/opt/trend-investing/adapter-venv
adapter_root=/opt/trend-investing/adapter
step_twsapi() {
  log "TWS API ${TWSAPI_VERSION}"
  # file_sha: the checksum the downloaded file is verified against and
  # recorded with: its pin, or the rehearsal's override.
  local installer file_sha=$TWSAPI_SHA256 artefact=installer
  if mac_mini; then
    artefact=archive
    installer="$dl_cache/twsapi-macunix-${TWSAPI_VERSION}.zip"
    file_sha=$TWSAPI_ARCHIVE_SHA256
    fetch "$TWSAPI_ARCHIVE_URL" "$TWSAPI_ARCHIVE_SHA256" "$installer"
  else
    installer="$dl_cache/tws-api-${TWSAPI_VERSION}-linux-x64.sh"
    installer_sha TWSAPI "$TWSAPI_SHA256" "the TWS API installer"
    file_sha=$installer_sha
    fetch "$TWSAPI_URL" "$file_sha" "$installer"
  fi
  # Both downloads are verified before any file is removed or installed.
  local protobuf="$dl_cache/protobuf-${PROTOBUF_VERSION}-py3-none-any.whl"
  fetch "$PROTOBUF_URL" "$PROTOBUF_SHA256" "$protobuf"
  if ! mac_mini && test "${TI_REHEARSAL_SKIP_INSTALLER:-0}" = 1; then
    log "rehearsal: checksum verified, installer not executed (TI_REHEARSAL_SKIP_INSTALLER)"
    return 0
  fi
  log "the adapter's Python environment"
  export DEBIAN_FRONTEND=noninteractive
  apt-get install -y -qq --no-install-recommends python3-venv python3-setuptools python3-wheel >/dev/null
  local tree="$twsapi_root/$TWSAPI_VERSION"
  rm -rf "$tree" "$twsapi_root/INSTALLED"
  install -d -m 0755 "$twsapi_root"
  if mac_mini; then
    # Verifies the archive against its pin again, then unpacks only its one
    # source/pythonclient, as $tree/pythonclient; refuses with nothing
    # written otherwise.
    python3 -I "$here/twsapi-archive.py" "$installer" "$file_sha" "$tree" \
      || die "the TWS API ${TWSAPI_VERSION} archive was refused; not installing"
  else
    # The vendor installer runs unprivileged (as nobody), into a scratch
    # directory it owns, as step_gateway runs the Gateway's installer as its
    # service user; only the Python client it unpacks is then installed, as
    # root, under $tree. -q: unattended; -dir: where to put the tree. The
    # install4j installer writes under its home, so it gets a scratch one,
    # named to its shell as HOME and to its Java as user.home, which otherwise
    # is nobody's passwd home, /nonexistent. -J is install4j's documented
    # option for an installer; the variable is the one its launchers read.
    local scratch
    scratch=$(mktemp -d)
    chmod 0755 "$scratch"
    install -d -o nobody -g nogroup -m 0700 "$scratch/home" "$scratch/tree"
    install -m 0644 "$installer" "$scratch/installer.sh"
    (cd / && runuser -u nobody -- env HOME="$scratch/home" INSTALL4J_ADD_VM_PARAMS="-Duser.home=$scratch/home" \
      sh "$scratch/installer.sh" -q -dir "$scratch/tree" "-J-Duser.home=$scratch/home" >/dev/null)
    local unpacked
    unpacked=$(find "$scratch/tree" -type d -name pythonclient -path '*/source/*' | head -n 2)
    if test "$(printf '%s\n' "$unpacked" | grep -c .)" != 1; then
      rm -rf "$scratch"
      die "the TWS API ${TWSAPI_VERSION} tree has not exactly one source/pythonclient; not installing"
    fi
    if ! test -f "$unpacked/setup.py" && ! test -f "$unpacked/pyproject.toml"; then
      rm -rf "$scratch"
      die "the TWS API ${TWSAPI_VERSION} pythonclient has no setup.py or pyproject.toml; not installing"
    fi
    install -d -o root -g root -m 0755 "$tree"
    cp -R "$unpacked" "$tree/pythonclient"
    chown -R root:root "$tree"
    chmod -R u=rwX,go=rX "$tree"
    rm -rf "$scratch"
  fi
  local client="$tree/pythonclient"
  # A fresh environment each time: nothing of an earlier ibapi remains. The
  # system site packages give pip the setuptools and wheel it builds with,
  # offline.
  rm -rf "$adapter_venv"
  python3 -m venv --system-site-packages "$adapter_venv"
  "$adapter_venv/bin/pip" install --quiet --no-index --no-deps "$protobuf"
  "$adapter_venv/bin/pip" install --quiet --no-index --no-deps --no-build-isolation "$client"
  verify_adapter_venv "$adapter_venv" "$PROTOBUF_VERSION"
  # Root's umask must not close the environment to the adapter's user.
  chmod -R u=rwX,go=rX "$adapter_venv"
  printf 'TWSAPI_VERSION=%s\nTWSAPI_SHA256=%s\nTWSAPI_ARTEFACT=%s\nPROTOBUF_VERSION=%s\nPROTOBUF_SHA256=%s\n' \
    "$TWSAPI_VERSION" "$file_sha" "$artefact" "$PROTOBUF_VERSION" "$PROTOBUF_SHA256" >"$twsapi_root/INSTALLED.tmp"
  chmod 0644 "$twsapi_root/INSTALLED.tmp"
  mv "$twsapi_root/INSTALLED.tmp" "$twsapi_root/INSTALLED"
  if test "$artefact" = installer && test "$file_sha" != "$TWSAPI_SHA256"; then
    log "rehearsal: ibapi installed into $adapter_venv from the TWS API installer IBKR serves today ($file_sha), not the pinned TWS API ${TWSAPI_VERSION} file ($TWSAPI_SHA256); $twsapi_root/INSTALLED names the pinned version with the checksum used"
  else
    log "ibapi from TWS API ${TWSAPI_VERSION} installed into $adapter_venv; recorded in $twsapi_root/INSTALLED"
  fi
}

# The IBKR adapter's code (adapter/ibkr, without its tests) and the pin file
# it checks the installed ibapi against, from this checkout, under
# $adapter_root, which the adapter's unit runs from (python3 -m adapter.ibkr).
# Replaced whole, so no file of an earlier version remains. Its own step,
# not run by `all`: install the code you mean to run, then start the unit.
step_adapter() {
  local src="$here/../adapter/ibkr"
  test -f "$src/cli.py" || die "no adapter code at $src; run this from a checkout of the repository"
  local checkout
  checkout=$(cd "$here/.." && pwd)
  log "IBKR adapter code from $(git -c safe.directory="$checkout" -C "$checkout" describe --always --dirty 2>/dev/null || echo 'an unversioned tree')"
  rm -rf "$adapter_root.new"
  install -d -m 0755 "$adapter_root.new/adapter/ibkr"
  install -m 0644 "$src"/*.py "$adapter_root.new/adapter/ibkr/"
  # The NYSE calendar, the table of inputs the data job writes and the
  # reader of the engine's durable log, in the same layout, so the adapter
  # states the market's hours from the same committed calendar, refuses any
  # input type the data job does not write (delivery.py) and reads the log
  # exactly as the data job does (relay.py).
  install -d -m 0755 "$adapter_root.new/adapter/marketdata"
  install -m 0644 "$here/../adapter/marketdata/nyse_calendar.py" "$adapter_root.new/adapter/marketdata/"
  install -m 0644 "$here/../adapter/marketdata/kinds.py" "$adapter_root.new/adapter/marketdata/"
  install -m 0644 "$here/../adapter/marketdata/engine_log.py" "$adapter_root.new/adapter/marketdata/"
  install -m 0644 "$here/versions.env" "$adapter_root.new/versions.env"
  rm -rf "$adapter_root"
  mv "$adapter_root.new" "$adapter_root"
}

# write_stub PATH TEMPLATE: root-only, names only, created once when neither
# PATH nor its encrypted copy PATH.gpg exists, and never overwritten, so a
# re-run cannot erase what the owner entered. secrets_migrate then encrypts it.
write_stub() {
  local path=$1 template=$2
  if ! test -e "$path" && ! test -e "$path.gpg"; then
    install -m 0600 -o root -g root "$template" "$path"
    log "created $path (owner step: fill it in with sudo ti-secrets edit)"
  fi
  if test -e "$path"; then
    chmod 0600 "$path"
    chown root:root "$path"
  fi
}

# secrets_migrate: every secret file still in plain text encrypted, checked
# by decrypting it, then shredded (deploy/secrets.sh, "migrate"); a check
# that fails stops provisioning with the plain text kept.
secrets_migrate() { "$here/secrets.sh" migrate; }

# Preserve the owner's non-secret selection on every rerun
# (docs/runbooks/gateway-login.md); gateway.env is separately rewritten.
init_gateway_login() {
  if ! test -e "$etc/gateway-login"; then
    install -m 0644 /dev/stdin "$etc/gateway-login" <<'CONF'
joint
CONF
  fi
}

# elf_machine FILE: FILE's ELF e_machine (62 x86-64, 183 AArch64), the two
# little-endian bytes at offset 18; empty if FILE is not an ELF file.
elf_machine() {
  test "$(od -An -tx1 -N4 "$1" | tr -d ' \n')" = 7f454c46 || return 0
  od -An -tu2 -j18 -N2 "$1" | tr -d ' \n'
}

# Check each private copy in COPY for the target ELF architecture, including
# ti-engine. Name its DIST path on refusal (deploy/build-engine.sh builds
# linux/amd64 for Lightsail and linux/arm64 for the Mac mini with --arch arm64,
# docs/manual/server.md, Installing a build).
require_native_programs() {
  # PROGRAMS is required: the caller reads it from ti-release's one list.
  local copy=$1 programs=$2 dist=$3 machine want b got
  machine=$(uname -m)
  case $machine in
    x86_64) want=62 ;;
    aarch64) want=183 ;;
    *) die "no Go build for $machine; not installing" ;;
  esac
  for b in $programs; do
    test -f "$copy/$b" || continue
    got=$(elf_machine "$copy/$b")
    test "$got" = "$want" || die "$dist/$b is not a Linux program for this machine ($machine; its ELF machine is ${got:-none, not ELF}): build it with deploy/build-engine.sh for this machine and copy dist/ again; nothing installed"
  done
}

# install_engine_settings SRC DEST: installs the engines' settings from SRC
# into DEST. A settings file (*.env: client ID, mode, the adapter's account
# line name; no secret, no account) and a configuration (*.config, which
# names its account, which the owner substitutes on the server and never in
# the repository, and is hashed into its engine's run, ADR 0016) are each
# installed only when DEST has none: an existing one is kept byte for byte,
# an owner's edit included, and the shipped one is installed beside it as
# <name>.env.example or <name>.config.example, to compare; a line the
# shipped file adds is the owner's to copy (docs/runbooks/first-dry-run-day.md,
# "The Traditional IRA"; docs/live-trading/lessons-2026-10.md L7: an earlier
# provisioner copied the shipped configuration over the server's, resetting
# Boost's account to the placeholder).
install_engine_settings() {
  local src=$1 dest=$2 f name
  for f in "$src"/*.env; do
    name=$(basename "$f")
    if test -e "$dest/$name"; then
      install -m 0644 "$f" "$dest/$name.example"
      log "kept $dest/$name; the shipped one is $dest/$name.example (copy any line it adds by hand)"
    else
      # Written whole beside it, then renamed into place: a copy cut short
      # never stands under the file's own name, which a later run would keep.
      install -m 0644 "$f" "$dest/.$name.new"
      mv -f "$dest/.$name.new" "$dest/$name"
    fi
  done
  for f in "$src"/*.config "$src"/*.config.example; do
    test -f "$f" || continue
    name=$(basename "$f")
    name=${name%.example}
    if test -e "$dest/$name"; then
      install -m 0644 "$f" "$dest/$name.example"
      log "kept $dest/$name, which names the server's account; the shipped one is $dest/$name.example"
    else
      # Whole beside it, then renamed into place, as each settings file is.
      install -m 0644 "$f" "$dest/.$name.new"
      mv -f "$dest/.$name.new" "$dest/$name"
      log "installed $dest/$name; name its account on the server (docs/runbooks/first-dry-run-day.md)"
    fi
  done
}

# One adapter per account (ADR 0026 point 8). Examples contain no account;
# an existing server configuration is the owner's and is never replaced
# (docs/live-trading/lessons-2026-10.md L7).
install_adapter_settings() {
  local src=$1 adapter_root=$2 f name
  for f in "$src"/*.json.example; do
    name=$(basename "${f%.example}")
    test ! -e "$adapter_root/$name" || continue
    if mac_mini; then
      sed -e 's/"host": "127.0.0.1"/"host": "host.docker.internal"/' -e 's/"port": 400[34]/"port": 4002/' "$f" >"$adapter_root/.$name.new"
    else
      cat "$f" >"$adapter_root/.$name.new"
    fi
    chmod 0644 "$adapter_root/.$name.new"
    mv "$adapter_root/.$name.new" "$adapter_root/$name"
    log "created $adapter_root/$name; review mode and sending settings before starting"
  done
}

# Keep the relay lock inode across upgrades: the healer flocks it read-only
# under its sandbox (ADR 0026 point 8; docs/manual/server.md, Gateway healer).
install_adapter_lock() {
  local path=$1
  # Exclusive creation as the adapter user cannot replace a live lock inode
  # or grant root metadata authority over an adapter-controlled path
  # (ADR 0026 point 8; docs/manual/server.md, Gateway healer).
  runuser -u ti-trader -- python3 -I -c '
import errno, os, stat, sys
path = sys.argv[1]
try:
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
except OSError as exc:
    if exc.errno != errno.EEXIST:
        raise
else:
    os.close(fd)
fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
try:
    info = os.fstat(fd)
    if not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o600:
        raise SystemExit("refusing unsafe adapter lock: " + path)
finally:
    os.close(fd)
' "$path"
}

# Bound the installed Gateway heap (docs/manual/server.md, "Memory").
# GNU sed preserves the file's owner and mode; the running Gateway is untouched.
set_gateway_heap() {
  local options="$gateway_home/Jts/ibgateway/${GATEWAY_MAJOR}/ibgateway.vmoptions"
  # sed -i.bak renames the original aside before the rewrite takes its place:
  # a backup left behind means an interrupted rewrite, never an absent Gateway.
  if test -e "$options.bak"; then
    die "an interrupted heap rewrite left $options.bak; move it back to $options (keep its owner and mode), then rerun"
  fi
  test -f "$options" || return 0
  test "$(grep -c '^-Xmx' "$options")" = 1 || die "expected one -Xmx line in $options"
  # Fail closed: another way of sizing the heap could override or contradict
  # the cap, and an initial heap is accepted only in megabytes or gigabytes.
  if grep -qE '^-XX:(MaxHeapSize|InitialHeapSize|MinHeapSize|MaxRAM)' "$options"; then
    die "another heap-sizing option in $options; the cap needs -Xmx alone"
  fi
  awk '
    /^-Xms/ {
      if ($0 !~ /^-Xms[0-9]+[mMgG]$/) exit 1
      heap = substr($0, 5, length($0) - 5) + 0
      if ($0 ~ /[gG]$/) heap *= 1024
      if (heap > 512) exit 1
    }
  ' "$options" || die "initial heap above 512 MB, or not in m or g, in $options"
  if grep -qx -- '-Xmx512m' "$options"; then return 0; fi
  sed -i.bak 's/^-Xmx.*$/-Xmx512m/' "$options"
  rm -f "$options.bak"
  log "Gateway heap set to 512 MB (-Xmx512m); applies at its next start"
}

# The Mac adapter uses the external Gateway (docs/manual/server.md,
# "The Traditional IRA's Gateway"). Replace the whole unit so no instance
# Gateway dependency survives; systemd dependencies cannot be removed in drop-ins.
install_mac_adapter_unit() {
  sed -e '/^Wants=ti-gateway@%i.service$/d' \
      -e 's/^After=ti-gateway@%i.service /After=/' \
      -e 's|/etc/trend-investing/gateway-%i.env$|4002|' \
      "$here/systemd/ti-adapter@.service" >"$unit_dir/ti-adapter@.service"
}

# Validate the raw identity before shell substitution can discard bytes
# (docs/manual/server.md, "Installing a build"). Accept one ASCII line,
# with an optional final newline, bounded for backup filenames.
valid_build_identity() {
  test -f "$1" &&
    test "$(wc -c <"$1")" -le 65 &&
    test "$(wc -l <"$1")" -le 1 &&
    test "$(LC_ALL=C awk 'END {print NR}' "$1")" -eq 1 &&
    test "$(LC_ALL=C tr -d 'A-Za-z0-9._\n-' <"$1" | wc -c)" -eq 0 &&
    LC_ALL=C grep -qx '[A-Za-z0-9._-]\{1,64\}' "$1"
}

# build_stamp FILE prints the one distinct linker identity and returns 0.
# On failure it returns 1 and prints the reason (none, malformed, or more
# than one distinct stamp) only when the file was readable and its stamps
# were judged; an unreadable file or a failed tr, grep, sed or sort step
# returns 1 with no output (docs/manual/server.md, "Installing a build").
# Check the status before using the output. Keep provision.sh and release.sh
# in step.
build_stamp() {
  local -x LC_ALL=C
  local stamps malformed values
  test -r "$1" || return 1
  # Keep the byte before the symbol. Append an invalid byte before grep
  # can turn an unterminated final value into a complete line.
  # shellcheck disable=SC2020  # each delimiter byte becomes a newline
  stamps=$(
    { tr '\000\t\r "'"'"'`' '\n\n\n\n\n\n\n' <"$1" && printf '!\n'; } |
      { grep -aoE '.?buildinfo\.Version=.*' || test "$?" -eq 1; }
  ) || return 1
  if test -z "$stamps"; then echo none; return 1; fi
  malformed=$(printf '%s\n' "$stamps" |
    { grep -vxE '[^A-Za-z0-9_]?buildinfo\.Version=[A-Za-z0-9._-]{1,64}' || test "$?" -eq 1; }
  ) || return 1
  if test -n "$malformed"; then echo malformed; return 1; fi
  values=$(printf '%s\n' "$stamps" | sed 's/^.*=//' | sort -u) || return 1
  case $values in
    "") return 1 ;;
    *$'\n'*) echo 'more than one distinct stamp'; return 1 ;;
  esac
  printf '%s\n' "$values"
}

# Install and load the guard without stopping running Gateways
# (docs/manual/server.md, "The server's own guard on the Gateway's ports").
# Rehearsals use their /bin/true stand-in; the Mac mini has no Linux Gateway.
gateway_guard_require_nft() {
  command -v nft >/dev/null 2>&1 || die "nft is required for the Gateway port guard; install nftables and re-run provision.sh firewall"
}

gateway_guard_install() {
  if test "$rehearsal" = 1 || mac_mini; then return 0; fi
  gateway_guard_require_nft
  install -d -m 0755 /etc/nftables
  install -m 0644 "$here/etc/nftables/ti-gateway-guard.nft" /etc/nftables/
  install -m 0644 "$here/systemd/ti-gateway-guard.service" "$unit_dir/"
  systemctl daemon-reload
  systemctl enable ti-gateway-guard.service
  nft -f /etc/nftables/ti-gateway-guard.nft
  systemctl start ti-gateway-guard.service
  install -m 0644 "$here/systemd/ti-gateway.service" "$unit_dir/"
  install -m 0644 "$here/systemd/ti-gateway@.service" "$unit_dir/"
  systemctl daemon-reload
}

# Release only this install's files (docs/manual/server.md, Installing a
# build). The paths must outlive step_services' locals for the EXIT trap.
cleanup_services() {
  require_install_lock || return 1
  if test -n "$staged_program"; then rm -f "$staged_program"; fi
  if test -n "$snapshot"; then rm -rf "$snapshot"; fi
  require_install_lock || return 1
  rm -f "$lock/pid" && rmdir "$lock"
}

# Check before touching scratch and again before unlinking the pid. A
# manual takeover can happen during cleanup (server.md, Installing a build).
require_install_lock() {
  if test -L "$lock" || test ! -f "$lock/pid" || test -L "$lock/pid" || ! printf '%s\n' "$$" | cmp -s - "$lock/pid"; then
    log "ALERT: cannot confirm ownership of $lock; leaving it in place. Check both installers with sudo ti-release --status"
    return 1
  fi
}

# take_install_flock: both installers hold an exclusive kernel lock on one
# file that is never removed, so its inode is stable, for the whole run
# including the exit trap; the kernel drops it when the installer ends. A
# second installer refuses at once, even after the pid folder is taken over
# by hand; without flock(1) nothing is installed (server.md, Installing a
# build). Keep provision.sh and release.sh in step.
take_install_flock() {
  local file=$releases/.install.flock rc=0
  command -v flock >/dev/null 2>&1 || die "flock (util-linux) is required to take the install lock and is not installed; nothing installed"
  test ! -L "$file" || die "$file is a symbolic link; leave it for the owner to check; nothing installed"
  # Opening a FIFO or device could block or act, so refuse one before opening.
  if test -e "$file" && test ! -f "$file"; then
    die "$file exists but is not a regular file; leave it for the owner to check; nothing installed"
  fi
  (umask 077; : >>"$releases/.install.flock") || die "cannot create the install lock $file; nothing installed"
  # Descriptor 8 stays open to the end; the rehearsals' bash 3.2 has no {var}.
  exec 8>>"$releases/.install.flock" || die "cannot open the install lock $file; nothing installed"
  test -f "$file" && test ! -L "$file" || die "$file is not a regular file; leave it for the owner to check; nothing installed"
  # flock -n exits 1 only when another holder has the lock.
  flock -n 8 || rc=$?
  case $rc in
    0) ;;
    1) die "another installer holds the kernel lock on $file (its pid record is $lock/pid); run sudo ti-release --status and wait for it to finish; nothing installed" ;;
    *) die "cannot take the kernel lock on $file (flock exit $rc); nothing installed" ;;
  esac
}

# require_publish NAME: recheck ownership just before NAME replaces an
# installed file, since a paused installer can resume after a takeover. The
# loss is terminal: nothing more is changed and the exit trap leaves the lock
# it no longer owns (server.md, Installing a build).
require_publish() {
  require_install_lock || die "lost the install lock before publishing $1; $1 unchanged. The install was taken over, so nothing further was changed; follow docs/runbooks/lightsail-deployment.md, Upgrading"
}

# Read a pointer exactly as ti-release writes it (server.md, Installing a
# release). A failed read, even one that returned a plausible tag, is fatal.
release_pointer() {
  local name
  test ! -L "$1" && valid_build_identity "$1" && name=$(cat "$1") || return 1
  printf '%s\n' "$name" | cmp -s - "$1" || return 1
  if test "$name" != initial; then
    [[ $name =~ ^v[0-9][A-Za-z0-9._-]*$ && $name != *..* ]] || return 1
  fi
  printf '%s\n' "$name"
}

# Recheck the source after the last copy, including files absent on the
# first pass (server.md, Installing a build).
check_build_copy() {
  if test -f "$1" || test -f "$2"; then
    cmp -s "$1" "$2" || die "$1 changed while copying the build; finish staging it and retry; nothing installed"
  fi
}

# require_one_build COPY PROGRAMS DIST: the private COPY is one build, the
# one its own manifest COPY/checksums.txt describes (deploy/build-engine.sh
# writes it, with a line for BUILD, just before BUILD). COPY/BUILD is the
# file the manifest lists, and so is every program in PROGRAMS (the whole
# selection) that is in COPY. A selected program the manifest lists but COPY
# lacks is a copy cut short and is refused, so no install leaves another
# build's copy of it beside this one; one the manifest does not list is not
# part of this build and stays skipped. Comparing the build directory with
# the private copy cannot see a helper another build replaced before the
# first checksum pass reached it; the manifest can. No manifest, no install
# (server.md, Installing a build).
require_one_build() {
  local copy=$1 programs=$2 dist=$3 p entry n want got staged=''
  for p in $programs; do
    if test -f "$copy/$p"; then staged="$staged $p"; fi
  done
  test -f "$copy/checksums.txt" ||
    die "no checksums.txt in $dist${staged:+ for$staged}; deploy/build-engine.sh writes it, so copy the whole build again; nothing installed"
  for p in BUILD $programs; do
    entry=$(awk -v f="$p" '$2 == f { n++; h = $1 } END { print n + 0, ((n == 1 && length(h) == 64 && h ~ /^[0-9a-f]+$/) ? h : "-") }' "$copy/checksums.txt") ||
      die "cannot read $dist/checksums.txt; nothing installed"
    n=${entry%% *} want=${entry#* }
    if test "$n" = 0 && test "$p" != BUILD && test ! -f "$copy/$p"; then continue; fi
    test "$want" != - || die "$dist/checksums.txt does not list $p once; copy the whole build again; nothing installed"
    test -f "$copy/$p" ||
      die "$dist/checksums.txt lists $p but $dist has no $p: the copy of the build is incomplete; copy the whole build again; nothing installed"
    got=$(cd -- "$copy" && sha256sum -- "$p") || die "cannot checksum the private copy of $p; nothing installed"
    if test "${got%% *}" != "$want"; then
      test "$p" != BUILD ||
        die "$dist/BUILD is not the BUILD $dist/checksums.txt lists: BUILD and the manifest come from different builds; copy the whole build again; nothing installed"
      die "$dist/$p is not the program $dist/checksums.txt lists: another build replaced it, or the build is incomplete; copy the whole build again; nothing installed"
    fi
  done
}

# Publish one checked executable under the shared lock. The reserved name
# beside it is reused after an interruption (server.md, Installing a build).
publish_program() {
  local name=$1 bin=$2 stamp=${3:-} stage=$2/.$1.services
  test ! -d "$bin/$name" || die "cannot replace directory $bin/$name"
  rm -f "$stage" || die "cannot clear $stage"
  staged_program=$stage
  install -m 0755 "$snapshot/$name" "$stage" || die "could not stage $name; $name unchanged"
  cmp -s "$snapshot/$name" "$stage" || die "staged $name differs from the private copy; $name unchanged"
  # The lock excludes ti-release. The installed engine and BUILD must still
  # match the checked operator before it can write approvals (ADR 0027 §6).
  if test "$name" = operator; then
    local installed
    if ! installed=$(build_stamp "$bin/ti-engine") || test "$installed" != "$stamp" ||
      ! valid_build_identity "$bin/BUILD" || ! installed=$(cat "$bin/BUILD") || test "$installed" != "$stamp"; then
      die "the installed engine or $bin/BUILD changed during this run; operator unchanged (docs/manual/server.md, Installing a build)"
    fi
  fi
  sync -- "$stage" || die "could not sync staged $name; $name unchanged"
  require_publish "$name"
  mv -f "$stage" "$bin/$name" || die "could not replace $name"
  staged_program=''
  sync -- "$bin" || die "could not sync installed $name"
}

step_services() {
  local dist=${TI_DIST:-$here/../dist} bin=/opt/trend-investing/bin b
  # The default dist can be absent on a server provisioned without a build.
  if test -n "${TI_DIST:-}" || test -e "$dist"; then
    dist=$(CDPATH='' cd -P -- "$dist" && pwd -P) || die "cannot resolve the build directory; nothing installed"
  fi
  # Refuse transitions and failed queries before any writes
  # (docs/manual/server.md, Installing a build). Rehearsals have no systemd.
  if test "$rehearsal" != 1; then
    local busy
    if ! busy=$(systemctl list-units --plain --no-legend --state=activating,deactivating,reloading 'ti-engine@*' 2>/dev/null); then
      die "could not ask systemd whether an engine unit is mid-restart; nothing installed"
    fi
    if test -n "$busy"; then
      die "an engine unit is mid-restart; nothing installed. Wait until it is active or stopped:
$busy"
    fi
  fi
  # Serialize with ti-release even on the first install. New parents must
  # be traversable by service users (server.md, Installing a build).
  local current='' previous='' mark
  lock=$releases/.lock snapshot='' staged_program=''
  (umask 022; mkdir -p "$releases") || die "cannot create $releases; nothing installed"
  take_install_flock
  mkdir "$lock" 2>/dev/null || die "cannot take $lock; check for ti-release or provision.sh with sudo ti-release --status; nothing installed"
  trap cleanup_services EXIT
  printf '%s\n' "$$" | tee "$lock/pid" >/dev/null || die "cannot record the holder of $lock; nothing installed"
  # A release moves programs before recording both pointers. Only ti-release
  # can finish that operation (server.md, If a release fails part way).
  for mark in installing .engine-before/pending .replaced; do
    if test -e "$releases/$mark" || test -L "$releases/$mark"; then
      die "unfinished release ($releases/$mark); run sudo ti-release --status and finish the release first; nothing installed"
    fi
  done
  if test -e "$releases/current" || test -L "$releases/current"; then
    current=$(release_pointer "$releases/current") || die "cannot verify releases/current; run sudo ti-release --status; nothing installed"
  fi
  if test -z "$current"; then
    # An empty release tree (apart from our locks) is a first install.
    # A missing pointer beside a saved release cannot mean first install.
    local other
    other=$(find "$releases" -mindepth 1 -maxdepth 1 ! -name .lock ! -name .install.flock -print -quit) ||
      die "cannot inspect $releases; nothing installed"
    test -z "$other" || die "missing releases/current but found $other; run sudo ti-release --status; nothing installed"
  elif test -e "$releases/previous" || test -L "$releases/previous"; then
    previous=$(release_pointer "$releases/previous") || die "cannot verify releases/previous; run sudo ti-release --status; nothing installed"
    if test "$current" = "$previous"; then
      die "inconsistent releases/current and previous; run sudo ti-release --status; nothing installed"
    fi
  fi
  # The programs a release carries are ti-release's one list (server.md,
  # Installing a release); on a release-managed server ti-release installs
  # every one the installed release carries. A release saved by an older
  # ti-release may lack some (ti-gateway-heal, universe-rank): services
  # installs those from TI_DIST as before, so no unit is left pointing at a
  # missing program until a release that carries them is installed. A program
  # is carried when the release lists it and its file is in the release
  # folder: the six-program ti-release kept an eight-program release's whole
  # checksums.txt but only its own six files. On a release-managed server
  # services never installs an engine-class program, whatever its name;
  # ti-release installs those only with --engine after a fresh-run approval
  # (ADR 0027 section 6). On a server with no release, services installs every
  # listed program, ti-engine by its own atomic path below. An unknown class
  # is refused.
  local list release_programs='' engine_programs='' entry class
  list=$("$here/release.sh" --programs) || die "could not read the release program list from $here/release.sh"
  while read -r entry class; do
    case $class in
      engine) engine_programs="$engine_programs $entry" ;;
      auto | weekend) ;;
      *) die "$entry has the install class '$class', not auto, weekend or engine, in the release program list from $here/release.sh; nothing installed" ;;
    esac
    release_programs="$release_programs $entry"
  done <<<"$list"
  release_programs=${release_programs# }
  local programs=$release_programs
  if test -n "$current"; then
    local kept carried=''
    test ! -L "$releases/$current" || die "linked release directory for $current; nothing installed"
    kept=$("$here/release.sh" --programs "$releases/$current") || die "cannot verify release $current; run sudo ti-release --status; nothing installed"
    while read -r entry class; do
      test -n "$entry" || die "empty release inventory for $current; nothing installed"
      carried="$carried $entry"
    done <<<"$kept"
    programs=
    for b in $release_programs; do
      case "$engine_programs$carried " in *" $b "*) continue ;; esac
      programs="$programs $b"
    done
    programs=${programs# }
  fi
  # build-engine.sh withdraws BUILD and its checksum manifest first and
  # publishes them last. Check both around the whole copy. Hash the selected
  # files before copying any of them, including helpers a writer could
  # replace before their turn (server.md, Installing a build).
  snapshot=$(mktemp -d "$lock/build.XXXXXXXX") || die "cannot make a private build copy; nothing installed"
  if test -n "$programs"; then
    for b in BUILD checksums.txt; do
      if test -f "$dist/$b"; then
        cp "$dist/$b" "$snapshot/$b" || die "cannot copy $dist/$b; nothing installed"
      fi
    done
  fi
  local data_job=${TI_DATA_BUILD:-$dist/ti-data} before after
  local inputs=()
  for b in $programs; do
    if test -f "$dist/$b"; then inputs+=("$b"); fi
  done
  local selected_go="${inputs[*]:-}"
  if test "$data_job" = "$dist/ti-data" && test -f "$data_job"; then inputs+=(ti-data); fi
  if test -n "${inputs[0]:-}"; then
    before=$(cd -- "$dist" && sha256sum "${inputs[@]}") || die "cannot checksum $dist; nothing installed"
    for b in "${inputs[@]}"; do
      cp "$dist/$b" "$snapshot/$b" || die "cannot copy $dist/$b; nothing installed"
    done
    after=$(cd -- "$snapshot" && sha256sum "${inputs[@]}") || die "cannot checksum private build; nothing installed"
    if test -z "$before" || test "$before" != "$after"; then
      die "build changed while copying $dist; nothing installed"
    fi
  fi
  if test "$data_job" != "$dist/ti-data" && test -f "$data_job"; then
    cp "$data_job" "$snapshot/ti-data" || die "cannot copy $data_job; nothing installed"
  fi
  check_build_copy "$data_job" "$snapshot/ti-data"
  for b in $programs; do check_build_copy "$dist/$b" "$snapshot/$b"; done
  if test -n "$programs"; then
    check_build_copy "$dist/BUILD" "$snapshot/BUILD"
    check_build_copy "$dist/checksums.txt" "$snapshot/checksums.txt"
    require_native_programs "$snapshot" "$programs" "$dist"
  fi
  # A copy holding BUILD or checksums.txt is a build, checked even when no
  # selected program arrived (a copy cut short); only one with neither and no
  # selected program is data-only (docs/manual/server.md, Installing a build).
  if test -n "$selected_go" || test -f "$snapshot/BUILD" || test -f "$snapshot/checksums.txt"; then
    local wanted=$selected_go
    if test -z "$wanted" && test -f "$snapshot/checksums.txt"; then wanted='the build its checksums.txt lists'; fi
    valid_build_identity "$snapshot/BUILD" || die "no valid BUILD in $dist${wanted:+ for $wanted}; deploy/build-engine.sh writes it"
    require_one_build "$snapshot" "$programs" "$dist"
  fi
  # Validate identities before installation (docs/manual/server.md, Installing a build).
  local old_build=none new_build=
  if test -z "$current" && test -f "$snapshot/ti-engine"; then
    local staged_stamp
    new_build=$(cat "$snapshot/BUILD") || die "cannot read the private BUILD; nothing installed"
    if ! staged_stamp=$(build_stamp "$snapshot/ti-engine") || test "$staged_stamp" != "$new_build"; then
      die "ti-engine in $dist was not built as $new_build; copy the whole build again (its build stamp: ${staged_stamp:-check failed})"
    fi
    if test -f "$bin/BUILD"; then
      valid_build_identity "$bin/BUILD" || die "invalid build identity in $bin/BUILD"
      old_build=$(cat "$bin/BUILD")
    fi
  fi
  # With no release, operator goes in only beside the engine build it came
  # with, the rule ti-release follows: a newer operator can write a fresh-run
  # approval at a version an older engine cannot read (docs/manual/server.md,
  # "Installing a build"; ADR 0027 section 6). Decided here, before anything
  # is installed: a staged engine's own stamp and BUILD must both be the build in
  # the operator's stamp. A real build always stages the engine here, since
  # its manifest lists all eight and a copy without one was refused above. The
  # installed-engine branch serves a build whose manifest lists no engine, as
  # the Mac mini container rehearsal trims one to be
  # (deploy/mac-mini/test-container.sh).
  local operator_ok=0
  if test -z "$current" && case " $programs " in *" operator "*) true ;; *) false ;; esac && test -f "$snapshot/operator"; then
    local op_stamp='' op_desc='a build stamp that could not be checked' eng_stamp='' eng_file=$bin/ti-engine build_file=$bin/BUILD build_seen
    if op_stamp=$(build_stamp "$snapshot/operator"); then
      op_desc="build $op_stamp"
    else
      # build_stamp's reason, when it gave one, says why the stamp was refused;
      # with none, the check itself failed (the manual's stamp check says "check failed").
      case $op_stamp in
        none) op_desc='no build stamp' ;;
        malformed) op_desc='a malformed build stamp' ;;
        'more than one distinct stamp') op_desc='more than one distinct build stamp' ;;
      esac
      op_stamp=
    fi
    if test -n "$new_build"; then
      eng_file=$snapshot/ti-engine
      build_file=$dist/BUILD
      build_seen=$new_build
    elif ! test -e "$build_file"; then
      build_seen=missing
    elif valid_build_identity "$build_file"; then
      build_seen=$(cat "$build_file")
    else
      build_seen=invalid
    fi
    eng_stamp=$(build_stamp "$eng_file") || eng_stamp=
    if test -n "$op_stamp" && test "$op_stamp" = "$eng_stamp" && test "$eng_stamp" = "$build_seen"; then
      operator_ok=1
    else
      local eng_desc=none
      if test -e "$eng_file"; then eng_desc=${eng_stamp:+build }${eng_stamp:-one with no build stamp}; fi
      if test -e "$eng_file" && test "$eng_stamp" != "$build_seen"; then eng_desc="$eng_desc; $build_file is $build_seen"; fi
      log "operator in $dist is $op_desc, but the engine it would run beside is $eng_desc; operator left as it is (docs/manual/server.md, \"Installing a build\")"
    fi
  fi
  # The reporter unit installed below names the host watch units, and a
  # reporter that does not know a name fails every firing and cannot page for
  # it, so an older one is refused before anything is written
  # (docs/manual/server.md, "The network watchdog"). Its names are compiled in.
  local reporter=$bin/ti-reporter reporter_dir=$bin watch
  if test -f "$snapshot/ti-reporter"; then
    reporter=$snapshot/ti-reporter
    reporter_dir=$dist
  fi
  if test -f "$reporter"; then
    for watch in ti-cpu-steal ti-network-watchdog; do
      LC_ALL=C grep -aqF -- "$watch" "$reporter" ||
        die "$reporter_dir/ti-reporter does not know $watch, which the reporter's unit file names, so every reporter firing would fail. Install a newer build first (sudo ti-release <tag>, or a newer dist/), then run services again; nothing installed"
    done
  fi
  # Preserve the owner's joint login choice; stale selectors must be resolved
  # before installation (docs/manual/server.md, The Traditional IRA's Gateway).
  if test -e "$etc/gateway-login"; then
    # The exact bytes the staging script accepts: joint or live, with at most
    # one final newline (docs/runbooks/gateway-login.md).
    local accepted=0 word
    for word in joint live; do
      if cmp -s "$etc/gateway-login" <(printf '%s' "$word") || cmp -s "$etc/gateway-login" <(printf '%s\n' "$word"); then
        accepted=1
      fi
    done
    test "$accepted" = 1 || die "unsupported Gateway selector; run sudo ti-gateway-login joint before provisioning services"
  fi
  # The owner's secrets tools: ti-unlock after each boot, ti-secrets to edit
  # a file or change the passphrase (docs/manual/server.md). Installed before
  # the login rename, so an interrupted run cannot leave an old ti-unlock that
  # deletes the unlocked ibkr-login-joint.env (docs/runbooks/gateway-login.md).
  install -m 0755 "$here/secrets.sh" /usr/local/sbin/ti-secrets
  ln -sfn ti-secrets /usr/local/sbin/ti-unlock
  # Complete migration before installing Gateway files (ADR 0028;
  # docs/runbooks/gateway-login.md). A refusal preserves the installed service.
  if ! secrets_migrate; then
    die "migration refused; stopping services before installing Gateway renderer, staging script, unit or selector"
  fi
  # Keep the Gateway handoff together, then load it immediately. Provisioning
  # never restarts Gateway (docs/runbooks/gateway-login.md).
  install -d -m 0755 "$etc" /usr/local/libexec/trend-investing
  init_gateway_login
  install -m 0755 "$here/gateway-login.sh" /usr/local/sbin/ti-gateway-login
  install -m 0755 "$here/libexec/stage-gateway-login.sh" "$here/libexec/render-ibc-config.sh" /usr/local/libexec/trend-investing/
  if ! mac_mini; then
    gateway_guard_install
    install -m 0644 "$here/systemd/ti-gateway.service" "$unit_dir/"
    if test "$rehearsal" != 1; then systemctl daemon-reload; fi
  fi
  if ! mac_mini; then
    set_gateway_heap
  fi
  log "directories and config"
  # Root-only recovery accounting survives Gateway restarts; never overwrite
  # its state on upgrades (docs/manual/server.md, Gateway healer).
  install -d -o root -g root -m 0700 /var/lib/ti-gateway-heal
  if ! mac_mini; then
    install -d -o root -g root -m 0700 /var/lib/ti-gateway-heal/trad-ira
    local directory
    for directory in /run/ti-gateway-trad-ira /var/lib/ti-gateway-trad-ira /var/log/ti-gateway-trad-ira; do
      test ! -L "$directory" || die "refusing symlink instance directory: $directory"
      install -d -o ti-gateway -g ti-gateway -m 0700 "$directory"
    done
    # Below the service-owned home, only the service's own user writes, so no
    # link it plants can redirect a root operation (server.md, "The
    # Traditional IRA's Gateway").
    test ! -L /var/lib/ti-gateway-trad-ira/Jts || die "refusing symlink instance settings folder: /var/lib/ti-gateway-trad-ira/Jts"
    runuser -u ti-gateway -- install -d -m 0700 /var/lib/ti-gateway-trad-ira/Jts
    install -m 0644 /dev/stdin "$etc/gateway-trad-ira.env" <<CONF
GATEWAY_MAJOR=${GATEWAY_MAJOR}
TI_GATEWAY_RESTART_TIME=11:55 PM
TI_GATEWAY_COLD_RESTART=09:20
TI_GATEWAY_API_PORT=4003
TI_GATEWAY_DISPLAY=100
CONF
  fi
  install -d -m 0755 "$etc" "$etc/engines" /usr/local/libexec/trend-investing /opt/trend-investing/bin
  for b in "$here"/libexec/*.sh; do
    case $(basename "$b") in stage-gateway-login.sh|render-ibc-config.sh) continue ;; esac
    install -m 0755 "$b" /usr/local/libexec/trend-investing/
  done
  install -m 0755 "$here/libexec/check-adapter-port.py" /usr/local/libexec/trend-investing/
  # Recorded months now use shadow-replay (docs/runbooks/missed-rebalance.md).
  rm -f /usr/local/libexec/trend-investing/ira-replay.sh /usr/local/libexec/trend-investing/ira-replay.py
  install -m 0755 "$here/memory.py" /usr/local/libexec/trend-investing/
  install -m 0755 "$here/network_watchdog.py" /usr/local/libexec/trend-investing/
  install -d -o ti-trader -g ti-trader -m 0750 /var/lib/trend-investing/memory
  install_engine_settings "$here/etc/engines" "$etc/engines"
  # Non-secret gateway settings. Restart times are New York time (the unit sets TZ).
  install -m 0644 /dev/stdin "$etc/gateway.env" <<CONF
GATEWAY_MAJOR=${GATEWAY_MAJOR}
TI_GATEWAY_RESTART_TIME=11:45 PM
TI_GATEWAY_COLD_RESTART=09:00
CONF
  # The data step comes from TI_DIST (default dist/ beside deploy/), unless
  # TI_DATA_BUILD selects it. A missing staged program leaves any installed
  # copy in place; its unit fails only if none is installed (server.md).
  if test -f "$snapshot/ti-data"; then
    publish_program ti-data "$bin"
    log "installed the data step from $data_job"
  else
    if test -x "$bin/ti-data"; then
      log "no $data_job: the installed ti-data is kept unchanged (deploy/build-data.sh builds a new one)"
    else
      log "no $data_job: the data step is not installed (deploy/build-data.sh builds it)"
    fi
  fi
  # The engine, the reporter, the dashboard, the owner's two tools and universe-rank (the
  # Go ranker the IRAs' data job runs: ti-data@.service), built for the
  # server by deploy/build-engine.sh (the server has no Go)
  # and staged in TI_DIST (default dist/ beside deploy/). A program missing
  # from a data-only install (no BUILD, no checksums.txt) leaves any
  # installed copy in place; its unit fails only if none is installed. One a
  # build's manifest lists but that is missing was refused above, so with no
  # release only a whole build goes in (docs/manual/server.md, Installing a
  # build). The owner records instructions
  # as `sudo -u ti-operator operator ...` and runs `sudo -u ti-trader
  # journal-query ...` and `sudo -u ti-trader operator approve ...`: sudo's
  # PATH includes /usr/local/bin, where each is linked.
  if test -n "$current"; then
    log "programs are managed by ti-release (releases/current names $current); skipping $release_programs${programs:+ except $programs, which that release does not carry} (docs/manual/server.md, Installing a release)"
  fi
  for b in $programs; do
    # operator is installed after this loop, once ti-engine is in place.
    if test "$b" = operator; then continue; fi
    if test -f "$snapshot/$b"; then
      if test "$b" = ti-engine; then
        # Preserve the running inode and a backup before the atomic rename
        # (docs/manual/server.md, "Installing a build"). No engine is restarted.
        if test -f "$bin/ti-engine" && cmp -s "$bin/ti-engine" "$snapshot/ti-engine"; then
          printf '%s\n' "$new_build" | install -m 0644 /dev/stdin "$bin/.BUILD.new" || die "could not stage BUILD"
          sync -- "$bin/.BUILD.new" || die "could not sync staged BUILD"
          require_publish BUILD
          mv -f "$bin/.BUILD.new" "$bin/BUILD" || die "could not replace BUILD"
          sync -- "$bin" || die "could not sync installed BUILD"
          chown root:root "$bin/ti-engine"
          chmod 0755 "$bin/ti-engine"
          log "ti-engine already at $new_build"
          continue
        fi
        # Refuse transitions and failed queries before replacement
        # (docs/manual/server.md, Installing a build). Rehearsals have no systemd.
        if test "$rehearsal" != 1; then
          local busy
          if ! busy=$(systemctl list-units --plain --no-legend --state=activating,deactivating,reloading 'ti-engine@*' 2>/dev/null); then
            die "could not ask systemd whether an engine unit is mid-restart; units, settings, data and Gateway files already provisioned; ti-engine unchanged"
          fi
          if test -n "$busy"; then
            die "an engine unit is mid-restart; units, settings, data and Gateway files already provisioned; ti-engine unchanged. Wait until it is active or stopped:
$busy"
          fi
        fi
        local backup=none
        if test -f "$bin/ti-engine"; then
          backup=ti-engine.bak
          if test -f "$bin/BUILD"; then backup="ti-engine.$old_build.bak"; fi
          if test -e "$bin/$backup" && ! cmp -s "$bin/$backup" "$bin/ti-engine"; then
            backup="${backup%.bak}.$(date -u +%Y%m%dT%H%M%SZ).bak"
            if test -e "$bin/$backup" && ! cmp -s "$bin/$backup" "$bin/ti-engine"; then
              die "backup already exists with different contents: $bin/$backup"
            fi
          fi
        fi
        install -m 0755 "$snapshot/$b" "$bin/.ti-engine.new" || die "could not stage ti-engine"
        printf '%s\n' "$new_build" | install -m 0644 /dev/stdin "$bin/.BUILD.new" || die "could not stage BUILD"
        sync -- "$bin/.ti-engine.new" "$bin/.BUILD.new" || die "could not sync staged ti-engine and BUILD"
        if test "$backup" != none && ! test -e "$bin/$backup"; then
          require_publish "the ti-engine backup"
          cp -p "$bin/ti-engine" "$bin/.ti-engine.bak.new" || die "could not back up ti-engine"
          require_publish "the ti-engine backup"
          mv -f "$bin/.ti-engine.bak.new" "$bin/$backup" || die "could not publish ti-engine backup"
        fi
        # Persist recovery bytes before replacement (server.md, Installing a build).
        if test "$backup" != none; then
          sync -- "$bin/$backup" "$bin" || die "could not sync ti-engine backup"
        fi
        require_publish ti-engine
        mv -f "$bin/.ti-engine.new" "$bin/ti-engine" || die "could not replace ti-engine"
        require_publish BUILD
        mv -f "$bin/.BUILD.new" "$bin/BUILD" || die "could not replace BUILD"
        sync -- "$bin" || die "could not sync installed ti-engine and BUILD"
        log "installed ti-engine $new_build over $old_build (backup $backup)"
        continue
      else
        publish_program "$b" "$bin"
      fi
      log "installed $b from $dist"
    else
      if test -x "$bin/$b"; then
        log "no $dist/$b: the installed $b is kept unchanged (deploy/build-engine.sh builds a new one)"
      else
        log "no $dist/$b: $b is not installed (deploy/build-engine.sh builds it)"
      fi
    fi
  done
  # Only after ti-engine is installed, so a failed engine install never
  # leaves a newer operator beside the older engine (server.md, Installing a build).
  if test "$operator_ok" = 1; then
    publish_program operator "$bin" "$op_stamp"
    log "installed operator from $dist"
  elif test -z "$current" && case " $programs " in *" operator "*) true ;; *) false ;; esac && ! test -f "$snapshot/operator"; then
    if test -x "$bin/operator"; then
      log "no $dist/operator: the installed operator is kept unchanged (deploy/build-engine.sh builds a new one)"
    else
      log "no $dist/operator: operator is not installed (deploy/build-engine.sh builds it)"
    fi
  fi
  for b in operator journal-query; do
    if test -x "/opt/trend-investing/bin/$b"; then
      ln -sfn "/opt/trend-investing/bin/$b" "/usr/local/bin/$b"
    fi
  done
  write_stub "$etc/ibkr-login-joint.env" "$here/etc/ibkr-login-joint.env.example"
  write_stub "$etc/secrets.env" "$here/etc/secrets.env.example"
  # Each adapter's account number in a file of its own, handed only to that
  # adapter (ADR 0026 point 8: one engine per account).
  install -d -o root -g root -m 0700 "$etc/accounts"
  write_stub "$etc/accounts/boost.env" "$here/etc/accounts/boost.env.example"
  # Each IRA's file too, named only: its Flex reader's unit loads it as a
  # credential, and a missing file would end the start at systemd's credential
  # setup ("Failed to set up credentials") before anything says why; present
  # and empty, the reader names the line to fill in (ti-flex@.service).
  write_stub "$etc/accounts/trad-ira.env" "$here/etc/accounts/trad-ira.env.example"
  write_stub "$etc/accounts/roth-ira.env" "$here/etc/accounts/roth-ira.env.example"
  secrets_migrate
  if mac_mini; then ensure_operator_user 2003; else ensure_operator_user; fi
  install -d -o ti-trader -g ti-trader -m 0750 \
    /var/lib/trend-investing/data /var/lib/trend-investing/reports /var/lib/trend-investing/engines \
    /var/lib/trend-investing/flex
  local a
  for a in boost trad-ira roth-ira; do
    install -d -o ti-trader -g ti-trader -m 0750 "/var/lib/trend-investing/engines/$a"
    # The operator inbox (ti-engine@.service passes it as -operator). The owner
    # records into it as ti-operator (sudo -u ti-operator operator ...); the
    # engine reads it through its group and cannot write it, and no other user
    # can (ADR 0026, kill-switch amendment; docs/manual/operator.md).
    install -d -o ti-operator -g ti-trader -m 0750 "/var/lib/trend-investing/engines/$a/operator"
    install -d -o ti-trader -g ti-trader -m 0750 "/var/lib/trend-investing/adapters/$a"
    # Only where a Linux Gateway runs: the lock serves the Gateway healer.
    mac_mini || install_adapter_lock "/var/lib/trend-investing/adapters/$a/pending.json.lock"
    # The Flex reader's ledger of cash movements and its status file
    # (ti-flex@<instance>.service; docs/manual/reconciliation.md).
    install -d -o ti-trader -g ti-trader -m 0750 "/var/lib/trend-investing/flex/$a"
  done
  # The adapter's configuration carries no secret (the account number comes
  # from accounts/boost.env): created once from the example, never overwritten, so
  # the owner's paper settings survive a re-run.
  # On the Mac mini the Gateway listens on the Mac, which the container
  # reaches as host.docker.internal; the adapter accepts any host name.
  install -d -m 0755 "$etc/adapters"
  install_adapter_settings "$here/etc/adapters" "$etc/adapters"
  # Scheduled interruption bounds are owner-editable and kept on reruns
  # (docs/manual/ibkr-adapter.md, scheduled interruptions).
  if test ! -e "$etc/ibkr-maintenance.json"; then
    install -m 0644 "$here/etc/ibkr-maintenance.json.example" "$etc/ibkr-maintenance.json"
    log "installed $etc/ibkr-maintenance.json; review IBKR interruption windows before starting"
  fi

  log "systemd units"
  # The reporter is one instance per engine (ti-reporter@<instance>); an
  # earlier provisioner's single unit and its timer link are removed. It is
  # stopped and disabled first: systemd keeps a running unit loaded after its
  # file is gone, firing a service that no longer exists.
  if test "$rehearsal" != 1; then
    # Stopped when active even if its file is already gone (the unit stays
    # loaded); disabled only while its file exists. The test sits in an if,
    # so its failure does not trip set -e.
    if systemctl is-active --quiet ti-reporter.timer; then systemctl stop ti-reporter.timer; fi
    # A oneshot still starting is "activating", which is-active does not
    # report as active, so the service is stopped unconditionally; stopping a
    # unit that is not loaded fails, which must not trip set -e.
    systemctl stop ti-reporter.service || true
    if test -e "$unit_dir/ti-reporter.timer"; then
      systemctl disable ti-reporter.timer
    fi
  fi
  rm -f "$unit_dir/ti-reporter.service" "$unit_dir/ti-reporter.timer" \
    "$unit_dir/timers.target.wants/ti-reporter.timer"
  # On the Mac mini the Gateway's unit file is not installed: masking puts a
  # link to /dev/null in its place, which a real file there would block.
  local unit instance
  for unit in "$here"/systemd/*.service "$here"/systemd/*.timer; do
    case $(basename "$unit") in
      ti-gateway.service) continue ;;
      ti-gateway@.service) mac_mini && continue ;;
    esac
    install -m 0644 "$unit" "$unit_dir/"
  done
  # One Flex reading runs at a time on the server, whichever account's token it uses, so each reader has
  # its own firing times (docs/manual/reconciliation.md, "The IRA readers fire later than Boost's").
  for instance in boost trad-ira roth-ira; do
    install -d -m 0755 "$unit_dir/ti-flex@$instance.timer.d"
    install -m 0644 "$here/systemd/ti-flex@$instance.timer.d/stagger.conf" "$unit_dir/ti-flex@$instance.timer.d/"
  done
  install -d -m 0755 "$unit_dir/ti-data@roth-ira.timer.d"
  install -m 0644 "$here/systemd/ti-data@roth-ira.timer.d/stagger.conf" "$unit_dir/ti-data@roth-ira.timer.d/"
  # Memory accounting covers the Gateway and every trading service, including
  # short-lived jobs. Counters are read by memory.py (docs/live-trading/lessons-2026-10.md L1).
  # Enabling accounting starts no unit and leaves every owner's config intact.
  for unit in "$here"/systemd/*.service; do
    unit=$(basename "$unit")
    if mac_mini && test "$unit" = ti-gateway.service; then continue; fi
    install -d -m 0755 "$unit_dir/$unit.d"
    printf '[Service]\nMemoryAccounting=yes\n' >"$unit_dir/$unit.d/memory.conf"
  done
  # The measurement timer is installed only. The owner selects its UTC week
  # and enables it by hand (docs/manual/server.md, "Measuring the server").
  # Boost pings using its credential URL (ADR 0019, "Alerting").
  # Disable every IRA reporter: a second pinger would mask the loss of Boost.
  for instance in trad-ira roth-ira; do
    install -d -m 0755 "$unit_dir/ti-reporter@$instance.service.d"
    cat >"$unit_dir/ti-reporter@$instance.service.d/heartbeat.conf" <<'EOF'
[Service]
# A second pinger would mask the loss of Boost (ADR 0019, "Alerting").
Environment=TI_HEARTBEAT=off
EOF
  done
  if mac_mini; then
    for unit in ti-gateway.service ti-gateway@.service; do
      if test -f "$unit_dir/$unit" && ! test -L "$unit_dir/$unit"; then rm -f "$unit_dir/$unit"; fi
    done
    install_mac_adapter_unit
  fi
  # On the Mac mini no time daemon runs in the container (step_clock), so the
  # clock is compared with a reference every 15 minutes too, not only when
  # provisioning runs (ADR 0019); a failed check is a failed unit.
  if mac_mini; then
    install -m 0644 "$here/mac-mini/systemd/ti-clock-check.service" "$here/mac-mini/systemd/ti-clock-check.timer" "$unit_dir/"
  fi
  if test "$rehearsal" != 1; then
    systemctl daemon-reload
    # All three accounts' reporters: until an engine's run.env exists its
    # reporter's firing is a quiet wait (ti-reporter@.service, -run-env), so an enabled one fails
    # nothing, and a reporter that is only started is gone after a reboot
    # (docs/live-trading/lessons-2026-10.md L8).
    # `enable` only links them for the next boot, so the timers and the
    # dashboard are started now too: on a server that is not rebooted the
    # reporter, the owner's one eye on the engine, would otherwise never fire
    # (ADR 0019, "Alerting"). The dashboard is restarted, so it runs the
    # build just installed; the reporter picks a new build up at its next
    # firing. Until the Boost engine's run.env exists the dashboard fails,
    # naming it, and restarts by itself; that is logged here, not fatal.
    if mac_mini; then
      # The Gateway is the Mac app; masked, nothing can start this unit (an
      # engine's or the adapter's Wants= on it is then ignored).
      systemctl mask ti-gateway.service ti-gateway@.service
    else
      systemctl enable ti-gateway.service
      if systemctl is-failed --quiet ti-gateway.service; then
        log "ti-gateway is failed; owner must restart it with sudo systemctl restart ti-gateway after resolving its journal error"
      fi
    fi
    # Both IRAs' data jobs too: until each engine's run.env exists
    # each firing is a quiet wait (ti-data@.service; docs/live-trading/
    # lessons-2026-10.md L8: a timer that should run unattended is enabled).
    systemctl enable --now ti-data.timer ti-data@trad-ira.timer ti-reporter@boost.timer ti-reporter@trad-ira.timer
    systemctl enable --now ti-data@roth-ira.timer ti-reporter@roth-ira.timer
    if mac_mini; then
      systemctl enable --now ti-clock-check.timer
    else
      # Both run unattended in every week (docs/manual/server.md, "The network
      # watchdog" and "CPU steal"); the Mac mini's container has neither a
      # networkd nor CPU credits of its own.
      systemctl enable --now ti-network-watchdog.timer ti-cpu-steal.timer
    fi
    systemctl enable ti-dashboard.service
    if ! systemctl restart ti-dashboard.service; then
      log "ti-dashboard did not start (see journalctl -u ti-dashboard); it fails until the Boost engine has run once"
    fi
    # Engines are not enabled: every engine start is the owner's explicit step
    # (docs/runbooks/durable-log.md, "Restarting an engine"), so a reboot
    # leaves them stopped. An earlier provisioner enabled them, and those
    # links outlive it, so each instance is disabled too (ADR 0027, the
    # restart model). Disabling stops nothing that is running.
    systemctl disable ti-engine@boost.service ti-engine@trad-ira.service ti-engine@roth-ira.service
    # The adapters are started by the owner too, each after its engine and,
    # for an IRA, after its warm-up; never enabled: the engine is never
    # started at boot, so an adapter started then would only fail.
    systemctl disable ti-adapter-boost.service ti-adapter@trad-ira.service ti-adapter@roth-ira.service
    # The gateway starts only once the owner has filled
    # the login file; the unit's own check refuses an empty one. The data
    # step, the reporter and the dashboard fail, each with a message, until
    # their files are installed and the Boost engine's run.env exists; the
    # reporter also until secrets.env holds its channel secrets.
    if mac_mini; then
      log "enabled; started ti-data.timer, ti-data@trad-ira.timer, ti-data@roth-ira.timer, ti-reporter@boost.timer, ti-reporter@trad-ira.timer, ti-reporter@roth-ira.timer and ti-dashboard; ti-gateway is masked (the Gateway is the Mac app)"
    else
      log "enabled; started ti-data.timer, ti-data@trad-ira.timer, ti-data@roth-ira.timer, ti-reporter@boost.timer, ti-reporter@trad-ira.timer, ti-reporter@roth-ira.timer and ti-dashboard; start the gateway with: systemctl start ti-gateway (after the owner enters the IBKR login)"
    fi
  fi
  trap - EXIT
  # The pid folder and the kernel lock go together (server.md, Installing a build).
  cleanup_services
  exec 8>&-
}

# Replaces the whole UFW rule set: `ufw --force reset` removes every existing
# rule, including any added by hand, before the Tailscale-only policy is
# applied. Re-add a manual rule after each run, or add it here. The Gateway's
# API ports stay closed to the tailnet; only the server itself reaches them.
step_firewall() {
  if test "$rehearsal" = 1; then log "rehearsal: skipping firewall"; return 0; fi
  if mac_mini; then
    log "Mac mini: no firewall in the container (the dashboard is published on the Mac's loopback only)"
    return 0
  fi
  # Refuse to close the public SSH door before the Tailscale door works, or
  # the server locks the owner out.
  if ! ip link show tailscale0 >/dev/null 2>&1 || ! tailscale ip -4 >/dev/null 2>&1; then
    log "SKIPPED firewall: Tailscale is not signed in yet (owner step: sudo tailscale up --ssh). Re-run 'provision.sh firewall' after."
    return 0
  fi
  gateway_guard_require_nft
  log "firewall: deny all inbound except Tailscale"
  ufw --force reset >/dev/null
  ufw default deny incoming >/dev/null
  ufw default allow outgoing >/dev/null
  # The Gateway's API ports (4002 paper, 4001 live) are for the server's own
  # engines and adapters on 127.0.0.1, which ufw does not filter. These denies
  # are a second layer: tailscaled can accept before ufw. The dedicated nft
  # table drops non-loopback traffic independently of those accepts; IBC also
  # rejects non-local clients (docs/manual/server.md,
  # "The server's own guard on the Gateway's ports").
  ufw deny in proto tcp to any port 4001 >/dev/null
  ufw deny in proto tcp to any port 4002 >/dev/null
  ufw deny in proto tcp to any port 4003 >/dev/null
  ufw deny in proto tcp to any port 4004 >/dev/null
  ufw allow in on tailscale0 >/dev/null
  ufw --force enable >/dev/null
  gateway_guard_install
  log "also close port 22 in the Lightsail firewall tab (owner step)"
}

# The owner's own ntfy server, which takes the daily summary (it carries
# balances, so it never goes to the public ntfy.sh relay or to Pushover). It
# names ntfy.sh as its upstream, the relay the iOS app is woken through,
# which is told only a message's ID and a hash of its topic. It
# listens on this machine's Tailscale address and nowhere else: the address
# is read from Tailscale, or given as TI_NTFY_ADDRESS (the rehearsal), and
# must be a Tailscale one (100.64.0.0/10), so the server cannot be made to
# listen on a public interface by a mistake here. The server needs no
# secret: the topic the reporter publishes to is in secrets.env
# (TI_NTFY_TOPIC), and the server's URL is TI_NTFY_SERVER, which this step
# prints and does not write. The Mac mini has none: paper trading runs on the
# Lightsail box.
step_ntfy() {
  if mac_mini; then
    log "Mac mini: no ntfy server (the owner's server runs on the Lightsail box)"
    return 0
  fi
  log "ntfy ${NTFY_VERSION}"
  local tgz="$dl_cache/ntfy_${NTFY_VERSION}_linux_amd64.tar.gz" tmp addr
  fetch "$NTFY_URL" "$NTFY_SHA256" "$tgz"
  tmp=$(mktemp -d)
  tar -xzf "$tgz" -C "$tmp" --strip-components=1
  install -m 0755 "$tmp/ntfy" /usr/local/bin/ntfy
  rm -rf "$tmp"
  addr=${TI_NTFY_ADDRESS:-}
  if test -z "$addr" && command -v tailscale >/dev/null 2>&1; then
    addr=$(tailscale ip -4 2>/dev/null | head -n 1) || addr=
  fi
  if test -z "$addr"; then
    log "SKIPPED the ntfy server's configuration: Tailscale is not signed in yet (owner step: sudo tailscale up --ssh). Re-run 'provision.sh ntfy' after."
    return 0
  fi
  # 100.64.0.0/10: 100.64.x.x to 100.127.x.x, each of the last two octets
  # 0 to 255.
  local octet='(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])'
  if ! [[ $addr =~ ^100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.${octet}\.${octet}$ ]]; then
    die "'$addr' is not a Tailscale address (100.64.0.0/10); the ntfy server listens on the tailnet only, so it is not configured"
  fi
  ensure_user ti-ntfy /var/lib/ntfy
  install -d -m 0755 /etc/ntfy
  install -m 0644 /dev/stdin /etc/ntfy/server.yml <<CONF
# Written by provision.sh ntfy; rewritten at each run. Listens on the
# Tailscale address only. No sign-in is needed: only your own devices on the
# tailnet reach it, and the topic is the secret.
base-url: "http://${addr}:2586"
listen-http: "${addr}:2586"
cache-file: "/var/lib/ntfy/cache.db"
cache-duration: "12h"
auth-default-access: "read-write"
# The iOS app shows a self-hosted server's messages at once only when the
# server asks ntfy.sh to wake it: the request carries the message's ID and a
# hash of the topic, never the message or the topic itself, and the phone
# then fetches the message from this server over Tailscale.
upstream-base-url: "https://ntfy.sh"
CONF
  install -m 0644 "$here/systemd/ti-ntfy.service" "$unit_dir/"
  if test "$rehearsal" != 1; then
    systemctl daemon-reload
    systemctl enable ti-ntfy.service
    systemctl restart ti-ntfy.service
  fi
  log "ntfy listens on http://${addr}:2586 (the tailnet only). Owner step: with sudo ti-secrets edit secrets.env set TI_NTFY_SERVER=http://${addr}:2586 and an unguessable TI_NTFY_TOPIC, and subscribe to that topic on that server in the ntfy app on a phone that keeps Tailscale on (always-on VPN); then send a test message to check delivery end to end (docs/manual/server.md, \"Your own ntfy server\")."
}

# reown NAME OLD_UID [OLD_GID] [--force-id] (the Mac mini only): after a container
# provisioned before the service users had fixed IDs is re-created, its
# volumes' files still carry the old numbers. Each file in the volumes owned
# by OLD_UID goes to NAME's fixed UID, and each of group OLD_GID to its fixed
# GID, links themselves and not their targets, within each volume. Only
# once NAME is at its fixed ID, so the pass cannot hand files to a number no
# account holds. ti-operator has no group of its own (it is ti-trader's).
# An old ID that root (0) or a service user's fixed ID (2001 to 2003) holds
# is always refused: those files are that account's own (root's secret stubs
# and installed programs among them), and handing them to a service user
# would expose them. An old ID that only collides with another account the
# new image has (a system account its packages added, at the ID the old
# service user had) is refused too, naming the account, unless --force-id says
# the files at that ID are the old service user's: the pass only ever touches
# the provisioner's own volumes, so they are left-behind files.
step_reown() {
  mac_mini || die "reown is for the Mac mini's container only (TI_TARGET=mac-mini)"
  local name=${1:-} old_uid=${2:-} old_gid=${3:-} want arg
  local -a rest=()
  force_id=0
  for arg in "$@"; do
    if test "$arg" = --force-id; then force_id=1; else rest+=("$arg"); fi
  done
  set -- ${rest[@]+"${rest[@]}"}
  name=${1:-} old_uid=${2:-} old_gid=${3:-}
  case $name in
    ti-gateway) want=2001 ;;
    ti-trader) want=2002 ;;
    ti-operator) want=2003; test -z "$old_gid" || die "ti-operator has no group of its own; give only its old UID" ;;
    *) die "usage: provision.sh reown ti-gateway|ti-trader|ti-operator OLD_UID [OLD_GID] [--force-id]" ;;
  esac
  test "$(id -u "$name" 2>/dev/null || echo none)" = "$want" \
    || die "$name is not at its fixed UID $want in this container: run up.sh --recreate first, then reown"
  old_uid=$(reown_old_id UID passwd "$old_uid") || exit 1
  if test -n "$old_gid"; then old_gid=$(reown_old_id GID group "$old_gid") || exit 1; fi
  local root owned=0 grouped=0 n
  for root in "${volume_roots[@]}"; do
    test -d "$root" || continue
    # find's own failure fails the pipeline (pipefail), so a listing that
    # stopped part way is reported, never counted as nothing left to re-own.
    n=$(find "$root" -xdev -uid "$old_uid" -print0 | reown_listed chown "$want") \
      || die "could not list or re-own the files of UID $old_uid under $root (see find's message above); some of them may have been changed already, and running reown again is safe once the cause is fixed"
    owned=$((owned + n))
    if test -n "$old_gid"; then
      n=$(find "$root" -xdev -gid "$old_gid" -print0 | reown_listed chgrp "$want") \
        || die "could not list or re-group the files of GID $old_gid under $root (see find's message above); some of them may have been changed already, and running reown again is safe once the cause is fixed"
      grouped=$((grouped + n))
    fi
  done
  log "re-owned $owned file(s) from UID $old_uid to $name ($want)${old_gid:+, and $grouped from GID $old_gid to $want}"
}

# reown_old_id KIND DB ID: prints ID as a plain number (leading zeros taken
# out), or dies if it is not a number up to 4294967294 or if root, a fixed
# service ID (2001 to 2003) holds it now, or if another entry of DB (passwd or
# group) holds it and force_id is not 1 (when it is, the holder is named and
# the ID accepted).
reown_old_id() {
  local kind=$1 db=$2 id=$3 holder
  case $id in '' | *[!0-9]*) die "the old $kind must be a number, not '$id'" ;; esac
  id=${id#"${id%%[!0]*}"}
  id=${id:-0}
  test "${#id}" -le 10 && test "$id" -le 4294967294 || die "the old $kind must be at most 4294967294, not '$3'"
  case $id in
    0 | 2001 | 2002 | 2003) die "the old $kind $id is held now (by root or a service user's fixed ID); its files are that account's own, not files left behind" ;;
  esac
  if holder=$(getent "$db" "$id"); then
    if test "${force_id:-0}" != 1; then
      die "the old $kind $id is held now by '${holder%%:*}' in this container, which the new image may have given that number; if the files at $id under /var/lib/trend-investing, /opt/trend-investing and /etc/trend-investing are the old service user's, run the same reown again with --force-id to move them, otherwise remove or renumber '${holder%%:*}' in the image and run up.sh --recreate"
    fi
    log "the old $kind $id is held by '${holder%%:*}' in this container; --force-id: its files in the volumes are taken as the old service user's" >&2
  fi
  printf '%s\n' "$id"
}

# reown_listed CMD ID: runs CMD -h ID on each NUL-separated path read from
# its input, and prints how many.
reown_listed() {
  local f n=0
  while IFS= read -r -d '' f; do
    "$1" -h "$2" "$f" || return 1
    n=$((n + 1))
  done
  printf '%s\n' "$n"
}

main() {
  check_target
  check_installer_overrides
  need_root
  check_platform
  case ${1:-} in
    base) step_base ;;
    clock) step_clock ;;
    gateway) step_gateway ;;
    twsapi) step_twsapi ;;
    adapter) step_adapter ;;
    services) step_services ;;
    firewall) step_firewall ;;
    ntfy) step_ntfy ;;
    reown) shift; step_reown "$@" ;;
    all) step_base; step_clock; step_gateway; step_services; step_firewall ;;
    *) die "usage: provision.sh base|clock|gateway|twsapi|adapter|services|firewall|ntfy|all, or reown NAME OLD_UID [OLD_GID] [--force-id] on the Mac mini" ;;
  esac
  log "done: ${1}"
}

# Run as a program; sourced (by deploy/rehearsal/test-target.sh), it only
# defines the steps.
if test "${BASH_SOURCE[0]}" = "$0"; then
  main "$@"
fi
