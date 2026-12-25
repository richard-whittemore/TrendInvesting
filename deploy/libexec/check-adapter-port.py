#!/usr/bin/env python3
"""Check the adapter's Gateway port before startup (docs/manual/server.md)."""
import json
from pathlib import Path
import re
import sys


def main():
    config, gateway = map(Path, sys.argv[1:])
    try:
        if str(gateway) == "4002":
            expected = 4002
        else:
            # Match EnvironmentFile's surrounding whitespace and one matching
            # quote pair (systemd.exec(5), EnvironmentFile=).
            ports = []
            for line in gateway.read_text().splitlines():
                key, separator, value = line.partition("=")
                if separator and key.strip() == "TI_GATEWAY_API_PORT":
                    value = value.strip()
                    if len(value) >= 2 and value[0] in ("'", '"') and value[-1] == value[0]:
                        value = value[1:-1]
                    ports.append(value)
            if len(ports) != 1 or not re.fullmatch(r"[0-9]{1,5}", ports[0]):
                raise ValueError()
            expected = int(ports[0])
            if not 1 <= expected <= 65535:
                raise ValueError()
            # Fail closed: only ports the host guard covers, 4001-4004
            # (deploy/etc/nftables/ti-gateway-guard.nft; docs/manual/server.md,
            # "The server's own guard on the Gateway's ports"); the guard,
            # this check and render-ibc-config.sh must keep the same range.
            # The file is an instance's, which must not take the joint
            # Gateway's 4001 (live) or 4002 (paper) (docs/manual/server.md,
            # "The Traditional IRA's Gateway").
            if not 4001 <= expected <= 4004:
                print(f"adapter port check: {gateway}: TI_GATEWAY_API_PORT {expected} is outside the guarded ports 4001-4004; "
                      "see docs/manual/server.md, \"The server's own guard on the Gateway's ports\"", file=sys.stderr)
                return 64
            if expected <= 4002:
                print(f"adapter port check: {gateway}: TI_GATEWAY_API_PORT {expected} is the joint Gateway's (4001 live, 4002 paper); "
                      "a Gateway instance needs its own; see docs/manual/server.md, \"The Traditional IRA's Gateway\"", file=sys.stderr)
                return 64
    except (OSError, ValueError):
        print(f"adapter port check: {gateway}: requires a valid TI_GATEWAY_API_PORT", file=sys.stderr)
        return 64
    try:
        port = json.loads(config.read_text())["port"]
        if type(port) is not int or port != expected:
            raise ValueError()
    except (OSError, ValueError, KeyError, TypeError):
        print(f"adapter port check: {config}: expected port {expected} for its Gateway ({gateway})", file=sys.stderr)
        return 64
    return 0


if __name__ == "__main__":
    sys.exit(main())
