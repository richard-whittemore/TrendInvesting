"""A loopback stand-in for the GitHub REST API's issue endpoints.

The rehearsals point the reporter's github-issues channel at it
(TI_GITHUB_API_URL=http://127.0.0.1:<port>/gh) so the channel's units are
exercised without a real token or a real repository. It keeps issues in
memory, answers only the requests the channel makes, and holds synthetic
data only (ADR 0019, "Alerting"; docs/manual/alerts-and-dashboard.md,
"Alerts as GitHub Issues").
"""

import hashlib
import http.client
import json
import re
import sys
from urllib.parse import parse_qs, unquote, urlsplit

PREFIX = "/gh"
REPO = PREFIX + "/repos/owner/repo"
SELF_ID = 1

issues = []


def _issue_json(i):
    return {
        "number": i["number"],
        "state": i["state"],
        "body": i["body"],
        "comments": len(i["comments"]),
        "labels": [{"name": n} for n in i["labels"]],
    }


def _find(number):
    for i in issues:
        if i["number"] == number:
            return i
    return None


def _unique_members(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise ValueError("duplicate issue edit member")
    return obj


def handle(handler, method, body, log):
    """Answer a request under PREFIX; return False for any other path.

    log is called with "METHOD path" for each write, so a rehearsal can count
    what the channel did without mixing it into the other channels' posts.
    """
    split = urlsplit(handler.path)
    path, query = split.path, parse_qs(split.query)
    if not path.startswith(PREFIX + "/"):
        return False
    if method != "GET":
        log(method + " " + path, body)
    status, out = 404, {"message": "Not Found"}
    m = re.fullmatch(re.escape(REPO) + r"/issues(?:/(\d+))?(?:/(comments|labels)(?:/([^/]+))?)?", path)
    if method == "GET" and path == PREFIX + "/user":
        status, out = 200, {"id": SELF_ID, "login": "rehearsal"}
    elif m:
        number, sub, label = (int(m.group(1)) if m.group(1) else None), m.group(2), m.group(3)
        issue = _find(number) if number else None
        if number is None and method == "GET":
            # The listing filters the reporter uses: every named label, and the state.
            want = [n for v in query.get("labels", []) for n in v.split(",") if n]
            state = query.get("state", ["open"])[0]
            status, out = 200, [
                _issue_json(i)
                for i in reversed(issues)
                if all(n in i["labels"] for n in want) and state in ("all", i["state"])
            ]
        elif number is None and method == "POST":
            data = json.loads(body or b"{}")
            issue = {"number": len(issues) + 1, "state": "open", "body": data.get("body", ""), "comments": [], "labels": list(data.get("labels", []))}
            issues.append(issue)
            status, out = 201, _issue_json(issue)
        elif issue is not None and sub is None and method == "GET":
            status, out = 200, _issue_json(issue)
        elif issue is not None and sub is None and method == "PATCH":
            # The reporter closes with "completed" (cmd/reporter/issues.go,
            # CloseIssue). Validate the reason against the resulting state
            # before applying the edit. The stand-in keeps only the state.
            reasons = {"open": ("reopened",), "closed": ("completed", "not_planned")}
            try:
                change = json.loads(body, object_pairs_hook=_unique_members)
            except ValueError:
                change = None
            state = change.get("state", issue["state"]) if isinstance(change, dict) else None
            if (
                isinstance(state, str) and state in reasons
                and set(change) <= {"state", "state_reason"}
                and ("state_reason" not in change or change["state_reason"] in reasons[state])
            ):
                issue["state"] = state
                status, out = 200, _issue_json(issue)
            else:
                status, out = 422, {"message": "Validation Failed: invalid issue state or reason"}
        elif issue is not None and sub == "comments" and method == "GET":
            status, out = 200, [{"body": c, "user": {"id": SELF_ID}} for c in issue["comments"]]
        elif issue is not None and sub == "comments" and method == "POST":
            issue["comments"].append(json.loads(body or b"{}").get("body", ""))
            status, out = 201, {"id": len(issue["comments"])}
        elif issue is not None and sub == "labels" and label is None and method == "POST":
            for n in json.loads(body or b"{}").get("labels", []):
                if n not in issue["labels"]:
                    issue["labels"].append(n)
            status, out = 200, [{"name": n} for n in issue["labels"]]
        elif issue is not None and sub == "labels" and label is not None and method == "DELETE":
            if unquote(label) in issue["labels"]:
                issue["labels"].remove(unquote(label))
                status, out = 200, [{"name": n} for n in issue["labels"]]
    payload = json.dumps(out).encode()
    handler.send_response(status)
    handler.send_header("Content-Type", "application/json")
    handler.send_header("Content-Length", str(len(payload)))
    handler.end_headers()
    handler.wfile.write(payload)
    return True


def record_page(stream, endpoint, body):
    """Keep each POST with its body on one line (ADR 0019, "Alerting")."""
    stream.write(json.dumps([endpoint, body.decode()]) + "\n")


MARKER_PREFIX = "<!-- ti-alert-key:"


def open_alert(issue, number, key):
    """Check the original incident by number and key (cmd/reporter/issues.go, issueMarker).

    The reporter reads an issue's first marker (markerIn), so the body must
    carry exactly one, on a line of its own, and it must be this key's.
    """
    marker = MARKER_PREFIX + hashlib.sha256(key.encode()).hexdigest() + " -->"
    labels = {label["name"] for label in issue["labels"]}
    body = issue["body"]
    return (
        issue["number"] == number and issue["state"] == "open"
        and "alert" in labels and "alert-resolved" not in labels
        and body.count(MARKER_PREFIX) == 1
        and marker in body.splitlines()
    )


if __name__ == "__main__":
    number = int(sys.argv[1])
    conn = http.client.HTTPConnection("127.0.0.1", 8099, timeout=5)
    conn.request("GET", f"{REPO}/issues/{number}")
    response = conn.getresponse()
    if response.status != 200 or not open_alert(json.load(response), number, sys.argv[2]):
        sys.exit("original GitHub alert missing, resolved or closed")
