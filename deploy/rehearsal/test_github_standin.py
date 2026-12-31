"""The GitHub stand-in keeps labels and honours the listing filters the
reporter uses, so a reporter that fails to label its alerts fails a rehearsal
(ADR 0019, "Alerting")."""

import hashlib
import io
import json
import unittest

import github_standin


class Handler:
    def __init__(self, path):
        self.path = path
        self.status = None
        self.wfile = io.BytesIO()

    def send_response(self, status):
        self.status = status

    def send_header(self, *_):
        pass

    def end_headers(self):
        pass


def call(method, path, body=None, raw=None):
    h = Handler(github_standin.PREFIX + "/repos/owner/repo" + path)
    if raw is None:
        raw = json.dumps(body).encode() if body is not None else b""
    github_standin.handle(h, method, raw, lambda line, b: None)
    return h.status, json.loads(h.wfile.getvalue())


class StandIn(unittest.TestCase):
    def setUp(self):
        github_standin.issues.clear()

    def test_pages_pair_the_request_path_with_its_own_body(self):
        pages = io.StringIO()
        for endpoint, raw in [
            ("/rehearsal", b"reason\nsecond line"),
            ("/1/messages.json", b"message=unit+failed"),
            ("/gh/repos/owner/repo/issues", b'{"body":"failed"}'),
        ]:
            github_standin.record_page(pages, endpoint, raw)
        self.assertEqual([json.loads(row) for row in pages.getvalue().splitlines()], [
            ["/rehearsal", "reason\nsecond line"],
            ["/1/messages.json", "message=unit+failed"],
            ["/gh/repos/owner/repo/issues", '{"body":"failed"}'],
        ])

    def test_original_alert_must_still_be_open(self):
        key = "unit-failed:ti-engine@boost.service/first"
        marker = "<!-- ti-alert-key:" + hashlib.sha256(key.encode()).hexdigest() + " -->"
        for _ in range(2):
            call("POST", "/issues", {"body": "failure\n\n" + marker, "labels": ["alert"]})

        def original():
            return call("GET", "/issues/1")[1]

        self.assertTrue(github_standin.open_alert(original(), 1, key))
        self.assertFalse(github_standin.open_alert(original(), 1, key + "-other"))
        self.assertFalse(github_standin.open_alert(call("GET", "/issues/2")[1], 1, key))
        call("PATCH", "/issues/1", {"state": "closed"})
        self.assertFalse(github_standin.open_alert(original(), 1, key))
        call("PATCH", "/issues/1", {"state": "open"})
        call("POST", "/issues/1/labels", {"labels": ["alert-resolved"]})
        self.assertFalse(github_standin.open_alert(original(), 1, key))

    def test_original_alert_is_judged_by_its_one_marker(self):
        # The reporter reads an issue's first marker (cmd/reporter/issues.go,
        # markerIn), so a conflicting marker before the expected one hides it.
        key = "unit-failed:ti-engine@boost.service/first"
        marker = "<!-- ti-alert-key:" + hashlib.sha256(key.encode()).hexdigest() + " -->"
        other = "<!-- ti-alert-key:" + hashlib.sha256(b"other").hexdigest() + " -->"
        call("POST", "/issues", {"body": other + "\n" + marker, "labels": ["alert"]})
        call("POST", "/issues", {"body": marker + "\n" + marker, "labels": ["alert"]})
        self.assertFalse(github_standin.open_alert(call("GET", "/issues/1")[1], 1, key))
        self.assertFalse(github_standin.open_alert(call("GET", "/issues/2")[1], 2, key))

    def test_issue_patch_refuses_fields_it_does_not_apply(self):
        # The reporter's only issue edit is a close (cmd/reporter/issues.go,
        # CloseIssue); any other field would be silently dropped, so it is refused.
        call("POST", "/issues", {"body": "x", "labels": ["alert"]})
        for change in ({"body": "y"}, {"labels": []}, {"state": "closed", "title": "t"}):
            self.assertEqual(call("PATCH", "/issues/1", change)[0], 422)
        issue = call("GET", "/issues/1")[1]
        self.assertEqual((issue["state"], issue["body"], [lb["name"] for lb in issue["labels"]]), ("open", "x", ["alert"]))
        self.assertEqual(call("PATCH", "/issues/1", {"state": "closed", "state_reason": "completed"})[0], 200)
        self.assertEqual(call("GET", "/issues/1")[1]["state"], "closed")

    def test_patch_reason_must_match_the_resulting_state(self):
        _, original = call("POST", "/issues", {"body": "failure", "labels": ["alert"]})
        for reason in (None, False, 1, [], {}, "", "unknown", "reopened"):
            with self.subTest(reason=reason):
                change = {"state": "closed", "state_reason": reason}
                self.assertEqual(call("PATCH", "/issues/1", change)[0], 422)
                self.assertEqual(call("GET", "/issues/1")[1], original)
        self.assertEqual(call("PATCH", "/issues/1", {"state_reason": "completed"})[0], 422)
        self.assertEqual(call("GET", "/issues/1")[1], original)
        for reason in ("completed", "not_planned"):
            status, closed = call("PATCH", "/issues/1", {"state": "closed", "state_reason": reason})
            self.assertEqual((status, closed["state"]), (200, "closed"))
            self.assertEqual(call("PATCH", "/issues/1", {"state": "open", "state_reason": reason})[0], 422)
            self.assertEqual(call("GET", "/issues/1")[1], closed)
            self.assertEqual(call("PATCH", "/issues/1", {"state": "open", "state_reason": "reopened"}), (200, original))

    def test_issue_patch_refuses_duplicate_members(self):
        for raw in (
            b'{"state":false,"state":"closed"}',
            b'{"state":"closed","state_reason":false,"state_reason":"completed"}',
        ):
            with self.subTest(raw=raw):
                _, original = call("POST", "/issues", {"body": "failure", "labels": ["alert"]})
                path = f"/issues/{original['number']}"
                status, _ = call("PATCH", path, raw=raw)
                self.assertEqual((status, call("GET", path)[1]), (422, original))

    def test_issue_patch_refuses_a_body_that_is_not_an_object(self):
        # Each refusal is an answer, never a dropped connection.
        call("POST", "/issues", {"body": "x", "labels": ["alert"]})
        for raw in (b"", b'["state"]', b'"closed"', b"null", b"42", b"{not json"):
            status, out = call("PATCH", "/issues/1", raw=raw)
            self.assertEqual(status, 422, raw)
            self.assertIn("message", out)
        self.assertEqual(call("GET", "/issues/1")[1]["state"], "open")

    def test_issue_patch_accepts_only_open_or_closed(self):
        call("POST", "/issues", {"body": "x", "labels": ["alert"]})
        for state in ("reopened", "", None, 1, ["closed"]):
            self.assertEqual(call("PATCH", "/issues/1", {"state": state})[0], 422, state)
        self.assertEqual(call("GET", "/issues/1")[1]["state"], "open")
        self.assertEqual(call("PATCH", "/issues/1", {"state": "closed"})[0], 200)
        self.assertEqual(call("PATCH", "/issues/1", {"state": "open"})[0], 200)
        self.assertEqual(call("GET", "/issues/1")[1]["state"], "open")

    def test_listing_honours_the_label_filter(self):
        call("POST", "/issues", {"title": "a", "body": "x", "labels": ["alert"]})
        call("POST", "/issues", {"title": "b", "body": "y", "labels": []})
        _, listed = call("GET", "/issues?labels=alert&state=all")
        self.assertEqual([i["number"] for i in listed], [1])
        self.assertEqual([lb["name"] for lb in listed[0]["labels"]], ["alert"])

    def test_listing_honours_the_state_filter(self):
        call("POST", "/issues", {"labels": ["alert"]})
        call("POST", "/issues", {"labels": ["alert"]})
        call("PATCH", "/issues/1", {"state": "closed"})
        self.assertEqual([i["number"] for i in call("GET", "/issues?labels=alert&state=open")[1]], [2])
        self.assertEqual([i["number"] for i in call("GET", "/issues?labels=alert&state=closed")[1]], [1])
        self.assertEqual(len(call("GET", "/issues?labels=alert&state=all")[1]), 2)

    def test_label_changes_move_an_issue_out_of_the_listing(self):
        call("POST", "/issues", {"labels": ["alert"]})
        call("POST", "/issues/1/labels", {"labels": ["alert-resolved"]})
        call("DELETE", "/issues/1/labels/alert")
        self.assertEqual(call("GET", "/issues?labels=alert&state=all")[1], [])
        self.assertEqual(len(call("GET", "/issues?labels=alert-resolved&state=all")[1]), 1)
        self.assertEqual(call("DELETE", "/issues/1/labels/alert")[0], 404)


if __name__ == "__main__":
    unittest.main()
