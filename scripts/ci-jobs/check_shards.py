"""Require a successful matrix and one completed success per shard (docs/development.md, "What CI runs").

The input is the jobs API's pages for this attempt, as gh api --paginate --slurp
writes them. Every page must state the same total_count and the pages together
must hold exactly that many jobs, so a page lost from pagination fails the
check instead of hiding a shard. Any other shape fails closed.

A deploy shard whose job took more than DEPLOY_BUDGET_MINUTES gets a warning
annotation and the check stays green (docs/development.md, "Deploy shards").
"""
from datetime import datetime
import json
from math import ceil
import os
import sys

# Wall time for one deploy shard's job, as the jobs API times it (docs/development.md, "Deploy shards").
DEPLOY_BUDGET_MINUTES = 12

MATRICES = {
    "deploy": ("deploy-amd64-shard", 7),
    "engine": ("go-amd64-engine-shard", 5),
    "arm64-engine": ("go-arm64-engine-shard", 5),
}


def jobs_of(pages):
    if not isinstance(pages, list) or not pages:
        sys.exit("Jobs listing is not a non-empty list of pages")
    totals = set()
    jobs = []
    for page in pages:
        if not isinstance(page, dict) or type(page.get("total_count")) is not int \
                or not isinstance(page.get("jobs"), list):
            sys.exit("Jobs listing page is malformed")
        totals.add(page["total_count"])
        jobs.extend(page["jobs"])
    if len(totals) != 1 or len(jobs) != totals.pop():
        sys.exit("Jobs listing is incomplete: its pages disagree with total_count")
    for job in jobs:
        if not isinstance(job, dict) or not isinstance(job.get("name"), str):
            sys.exit("Jobs listing holds a malformed job")
    return jobs


def check_shards(matrix, result, pages):
    prefix, count = MATRICES[matrix]
    if result != "success":
        sys.exit(f"{matrix} matrix result was {result!r}, expected success")

    found = {f"{prefix} ({n})": [] for n in range(1, count + 1)}
    jobs = jobs_of(pages)
    for job in jobs:
        name = job["name"]
        if name in found:
            found[name].append((job.get("status"), job.get("conclusion")))
        elif name.startswith(prefix + " ("):
            sys.exit(f"Unexpected {matrix} shard {name!r}")

    for name, results in found.items():
        if results != [("completed", "success")]:
            sys.exit(f"{name} expected exactly one completed success, got {results}")
    if matrix == "deploy":
        warn_over_budget(prefix, jobs)


def warn_over_budget(prefix, jobs):
    """Print a warning annotation for each deploy shard over its budget (docs/development.md, "Deploy shards")."""
    for job in jobs:
        name = job["name"]
        if not name.startswith(prefix + " ("):
            continue
        shard = name[len(prefix) + 2:-1]
        try:
            start, end = (datetime.fromisoformat(job[key].replace("Z", "+00:00"))
                          for key in ("started_at", "completed_at"))
            seconds = (end - start).total_seconds()
            # An end before the start is not a usable time, so it is reported rather than passed as negative.
            if seconds < 0:
                raise ValueError("completed before it started")
        except (KeyError, AttributeError, TypeError, ValueError):
            print(f"::warning::deploy shard {shard} has no usable start or end time, so its budget was not checked")
            continue
        if seconds > DEPLOY_BUDGET_MINUTES * 60:
            # Tenths of a minute rounded up, so an overrun never reads as within budget.
            print(f"::warning::deploy shard {shard} took {ceil(seconds / 6) / 10:.1f}m "
                  f"(budget {DEPLOY_BUDGET_MINUTES}m): rebalance the deploy-test targets in the Makefile "
                  "or split the slow release section")


if __name__ == "__main__":
    check_shards(sys.argv[1], os.environ["SHARDS_RESULT"], json.load(sys.stdin))
