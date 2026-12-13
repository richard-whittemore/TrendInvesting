#!/bin/bash
# Sourced by deploy/rehearsal/inside.sh and its test
# (deploy/rehearsal/test-installer-override.sh); defines no state.
#
# ibapi_build_verdict IMPORTED WANT PINNED_SHA USED_SHA: the rehearsal's
# check of the ibapi provision.sh twsapi installed. IMPORTED is the imported
# ibapi.VERSION and WANT the pinned release's, both as Python prints them;
# PINNED_SHA is the TWS API installer's pin in versions.env and USED_SHA the
# checksum the installer was verified against (the rehearsal's override,
# docs/runbooks/lightsail-deployment.md, "Bumping a pinned version"). It
# prints what it found and returns non-zero unless IMPORTED is WANT, so a
# different build is refused whichever file was installed, under its own
# name: never as an import failure, never under the pinned release's name.
ibapi_build_verdict() {
  local imported=$1 want=$2 pinned_sha=$3 used_sha=$4
  if test "$used_sha" = "$pinned_sha"; then
    if test "$imported" != "$want"; then
      echo "the pinned TWS API installer ($pinned_sha) installed ibapi $imported; the pinned release is $want"
      return 1
    fi
    echo "ibapi $imported, the pinned release, from the pinned installer"
    return 0
  fi
  if test "$imported" != "$want"; then
    echo "the TWS API installer IBKR serves today ($used_sha) installed ibapi $imported, not the pinned release $want (pinned installer $pinned_sha); the version bump is the runbook's 'Bumping a pinned version'"
    return 1
  fi
  echo "REHEARSAL note: ibapi $imported reports the pinned release, but from the installer IBKR serves today ($used_sha), not the pinned file ($pinned_sha); the install record names the pinned version with the checksum used"
  return 0
}
