#!/usr/bin/env python3
"""Offline regression tests for the node administration CLI."""

import io
import json
import os
import runpy
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from unittest import mock

SCRIPT = Path(__file__).with_name("manage-supabase-nodes.py")
ORIGIN = "https://manager.example.test"
DRAFT = {
    "name": "Example 项目",
    "slug": "example",
    "preset": "LIGHTWEIGHT",
    "configuration": {"general": {"studioPassword": {"action": "replace", "value": "draft-secret"}}},
}


class Response(io.BytesIO):
    def __init__(self, status, result):
        super().__init__(json.dumps(result).encode())
        self.status = status

    def getheader(self, key, default):
        if key == "Set-Cookie":
            return "supabase_manager_session=session-secret; Path=/; Secure; HttpOnly"
        return default


class NodeCLI(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name, "draft.json")
        self.write(DRAFT)
        self.create = ["create", "--id", "node-a", "--generation", "7", "--draft", str(self.path)]

    def write(self, draft):
        self.path.write_text(json.dumps(draft, ensure_ascii=False), encoding="utf-8")
        self.path.chmod(0o600)

    def run_cli(self, *args, status=200, result=None):
        self.calls = []
        out, err = io.StringIO(), io.StringIO()
        argv = [str(SCRIPT), "--manager", ORIGIN, *args]
        with mock.patch("sys.argv", argv), mock.patch("ssl.create_default_context"), \
                mock.patch("getpass.getpass", return_value="admin-secret") as prompt, \
                mock.patch("http.client.HTTPSConnection") as connect, \
                redirect_stdout(out), redirect_stderr(err):
            conn = connect.return_value
            conn.request.side_effect = lambda method, path, body, headers: self.calls.append(
                (method, path, json.loads(body) if body is not None else None, headers.copy()))
            conn.getresponse.side_effect = [
                Response(201, {"csrfToken": "csrf-secret"}),
                Response(status, result),
                Response(204, None),
            ]
            try:
                runpy.run_path(str(SCRIPT), run_name="__main__")
            except SystemExit as exc:
                self.status = exc.code if isinstance(exc.code, int) else 1
                if isinstance(exc.code, str):
                    err.write(exc.code)
            else:
                self.status = 0
            self.prompted = prompt.called
            self.assertEqual(conn.close.call_count, len(self.calls))
        self.stdout, self.stderr = out.getvalue(), err.getvalue()
        for secret in ("admin-secret", "draft-secret", "csrf-secret", "session-secret", "server-secret"):
            self.assertNotIn(secret, self.stdout + self.stderr)

    def assert_session(self, method, path):
        self.assertEqual([(m, p) for m, p, _, _ in self.calls], [
            ("POST", "/api/session"), (method, path), ("DELETE", "/api/session")])
        self.assertEqual(self.calls[0][2], {"username": "admin", "password": "admin-secret"})
        for _, _, _, headers in self.calls[1:]:
            self.assertEqual(headers["Origin"], ORIGIN)
            self.assertEqual(headers["Cookie"], "supabase_manager_session=session-secret")
            self.assertEqual(headers["X-CSRF-Token"], "csrf-secret")

    def test_list_projects_only_prints_project_references(self):
        self.run_cli("projects", "--id", "node-a", result={
            "projects": [{"id": "p", "slug": "example", "credential": "server-secret"}],
        })
        self.assertEqual(self.status, 0)
        self.assert_session("GET", "/api/nodes/node-a/projects")
        self.assertIsNone(self.calls[1][2])
        self.assertEqual(json.loads(self.stdout), {"projects": [{"id": "p", "slug": "example"}]})

    def test_create_exact_standalone_draft_and_accept_only_202(self):
        example = SCRIPT.parent.parent / "docs/examples/node-standalone.json"
        for draft in [DRAFT, dict(DRAFT, deployment={"mode": "standalone"}),
                      json.loads(example.read_text(encoding="utf-8"))]:
            self.write(draft)
            self.run_cli(*self.create, status=202, result={
                "projectId": "p", "operationId": "op", "debug": "server-secret",
            })
            self.assertEqual(self.status, 0)
            self.assert_session("POST", "/api/nodes/node-a/projects?generation=7")
            self.assertEqual(self.calls[1][2], draft)
            self.assertEqual(json.loads(self.stdout), {"projectId": "p", "operationId": "op"})

    def test_failure_never_prints_server_payload_and_always_logs_out(self):
        for status in (200, 201, 204, 307, 409, 503, 202):
            with self.subTest(status=status):
                self.run_cli(*self.create, status=status, result={"error": "server-secret"})
                self.assertNotEqual(self.status, 0)
                self.assert_session("POST", "/api/nodes/node-a/projects?generation=7")
                self.assertEqual(self.stdout, "")

    def assert_invalid(self, *args):
        self.run_cli(*(args or self.create))
        self.assertNotEqual(self.status, 0)
        self.assertFalse(self.prompted)
        self.assertEqual(self.calls, [])

    def test_invalid_targets_and_drafts_never_prompt_or_connect(self):
        for node in ("local", "node/b", "../admin"):
            self.assert_invalid("projects", "--id", node)
        for gen in ("-1", "0", str(2**63)):
            self.assert_invalid("create", "--id", "node-a", "--generation", gen, "--draft", str(self.path))
        for draft in [
            [], {}, dict(DRAFT, target="another"), dict(DRAFT, nodeId="another"),
            dict(DRAFT, deployment={"mode": "ha"}), dict(DRAFT, deployment=None),
            dict(DRAFT, deployment={"mode": "standalone", "generation": 1}),
            dict(DRAFT, configuration={"network": {"nodeId": "other"}}),
            dict(DRAFT, configuration={"target_node": "other"}),
        ]:
            self.write(draft)
            self.assert_invalid()
        encoded = json.dumps(DRAFT)
        for text in [encoded + "{}", encoded.replace('"slug":', '"slug":"bad","slug":'),
                     encoded.replace('"value":', '"value":"bad","value":'),
                     *[encoded.replace('"draft-secret"', constant)
                       for constant in ("NaN", "Infinity", "-Infinity", "1e999")]]:
            self.path.write_text(text, encoding="utf-8")
            self.assert_invalid()

    def test_only_private_regular_single_link_files_are_read(self):
        self.path.chmod(0o644)
        self.assert_invalid()
        self.path.chmod(0o600)
        other = self.path.with_name("original")
        self.path.rename(other)
        self.path.symlink_to(other)
        self.assert_invalid()
        self.path.unlink()
        os.link(other, self.path)
        self.assert_invalid()
        self.path.unlink()
        os.mkfifo(self.path, 0o600)
        self.assert_invalid()
        self.path.unlink()
        self.assert_invalid()
        self.write(DRAFT)
        with self.path.open("ab") as output:
            output.write(b" " * (2 << 20))
        self.assert_invalid()

    def test_existing_node_actions_still_use_session(self):
        self.run_cli("heartbeat", "--id", "node-a", "--generation", "1", status=204)
        self.assertEqual(self.status, 0)
        self.assert_session("POST", "/api/nodes/node-a/heartbeat")
        self.assertEqual(self.calls[1][2], {"generation": 1})
        self.assertEqual(self.stdout, "OK\n")


if __name__ == "__main__":
    unittest.main()
