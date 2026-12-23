"""Require a successful matrix and one success per deploy shard (docs/development.md, "What CI runs")."""
import json
import os
import sys


def check_deploy(result, pages):
    if result != "success":
        sys.exit(f"Deploy matrix result was {result!r}, expected success")

    conclusions = {f"deploy-amd64-shard ({n})": [] for n in range(1, 8)}
    for page in pages:
        for job in page["jobs"]:
            name = job["name"]
            if name in conclusions:
                conclusions[name].append(job["conclusion"])
            elif name.startswith("deploy-amd64-shard ("):
                sys.exit(f"Unexpected deploy shard {name!r}")

    for name, results in conclusions.items():
        if results != ["success"]:
            sys.exit(f"{name} expected exactly one success, got {results}")


if __name__ == "__main__":
    check_deploy(os.environ["SHARDS_RESULT"], json.load(sys.stdin))
