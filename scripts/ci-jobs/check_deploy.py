"""Require a successful matrix and one completed success per deploy shard (docs/development.md, "What CI runs").

The input is the jobs API's pages for this attempt, as gh api --paginate --slurp
writes them. Every page must state the same total_count and the pages together
must hold exactly that many jobs, so a page lost from pagination fails the
check instead of hiding a shard. Any other shape fails closed.
"""
import json
import os
import sys

SHARDS = range(1, 8)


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


def check_deploy(result, pages):
    if result != "success":
        sys.exit(f"Deploy matrix result was {result!r}, expected success")

    found = {f"deploy-amd64-shard ({n})": [] for n in SHARDS}
    for job in jobs_of(pages):
        name = job["name"]
        if name in found:
            found[name].append((job.get("status"), job.get("conclusion")))
        elif name.startswith("deploy-amd64-shard ("):
            sys.exit(f"Unexpected deploy shard {name!r}")

    for name, results in found.items():
        if results != [("completed", "success")]:
            sys.exit(f"{name} expected exactly one completed success, got {results}")


if __name__ == "__main__":
    check_deploy(os.environ["SHARDS_RESULT"], json.load(sys.stdin))
