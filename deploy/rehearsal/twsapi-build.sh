#!/bin/bash
# Sourced by deploy/rehearsal/inside.sh and its test
# (deploy/rehearsal/test-installer-override.sh); keeps no state.
#
# IBAPI_VERSION_PY: the Python the rehearsal runs in the adapter's
# environment to read the imported ibapi's release. ibapi.VERSION is a dict;
# the snippet requires exactly the keys major and minor, each a plain int
# (not a float, which %d would truncate, nor a bool), and prints them as
# MAJOR.MINOR (1051.1), so the comparison below is of one plain string and
# never of a dict's printed form, which depends on its key order.
# shellcheck disable=SC2034 # read by the scripts that source this file
IBAPI_VERSION_PY='import ibapi
v = ibapi.VERSION
assert set(v) == {"major", "minor"}, "unexpected ibapi.VERSION keys: %s" % sorted(v)
for k in ("major", "minor"):
    assert type(v[k]) is int, "ibapi.VERSION[%r] is not an int: %r" % (k, v[k])
print("%d.%d" % (v["major"], v["minor"]))'

# ibapi_build_verdict IMPORTED WANT PINNED_SHA USED_SHA: the rehearsal's
# check of the ibapi provision.sh twsapi installed. IMPORTED is the imported
# ibapi release and WANT the pinned release's, both as MAJOR.MINOR;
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
