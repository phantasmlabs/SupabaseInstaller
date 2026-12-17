"""Offline tests. No SSH sessions, Manager credentials or platform calls."""
import contextlib
import io
import json
import runpy
import unittest
from pathlib import Path
from unittest.mock import patch, Mock

live = runpy.run_path(str(Path(__file__).with_name("check-social-ha-live.py")))
validate = live["validate"]
inventory = live["inventory"]
report = live["report"]
row = dict(day_utc="2026-12-15", provider="custom:wechat", logins=2, unique_users=1,
           recorded_links=1, recorded_unlinks=0)


class Checks(unittest.TestCase):
    def test_aggregate(self):
        self.assertEqual(len(validate([row])), 1)
        for data in ([row, row], [dict(row, email="extra")], [dict(row, logins=True)],
                     [dict(row, unique_users=3)], [dict(row, day_utc="invalid")],
                     [dict(row, provider="email")], [dict(row, recorded_links=-1)]):
            with self.assertRaises(ValueError):
                validate(data)

    def test_ssh_scope(self):
        server = "f"*32
        for bound, seats, expected in [(server, 2, server), (server, 1, None), ("bad", 3, None)]:
            def answer(config, role, scope):
                if role == "m":
                    return dict(binding=bound, manager=True, origins=True, cluster=True, auth=True, gateways=True)
                self.assertEqual(scope, server if bound == server else "unbound")
                return dict(agent=True, apps=True, pins=True, database=True, auth="abc".index(role)<seats)
            output = io.StringIO()
            with patch.dict(inventory.__globals__, probe=answer), contextlib.redirect_stdout(output):
                self.assertEqual(inventory("test"), expected)
            self.assertNotIn(server, output.getvalue())
            self.assertEqual("database=unknown" in output.getvalue(), bound != server)

    def test_https_only_no_redirect_no_cache(self):
        server = "a"*32
        with patch("sys.stdin.isatty", return_value=True), patch("getpass.getpass", return_value="test"), \
                patch("http.client.HTTPSConnection") as client:
            with self.assertRaises(ValueError):
                report("http://manager.example.test", server, None)
            client.assert_not_called()
            response = Mock(status=200)
            response.getheader.return_value = "no-store"
            response.headers.get_content_type.return_value = "application/json"
            response.read.return_value = json.dumps({"days":[row]}).encode()
            client.return_value.getresponse.return_value = response
            self.assertEqual(report("https://manager.example.test",server,None), validate([row]))
            client.return_value.request.assert_called_once_with("GET", "/api/ha/servers/"+server+"/auth/login-report",
                                                               headers={"Cookie":"supabase_manager_session=test"})
            for status, cache in [(302, "no-store"), (503, "no-store"), (200, "public")]:
                response.status = status
                response.getheader.return_value = cache
                with self.assertRaises(ValueError), contextlib.redirect_stdout(io.StringIO()):
                    report("https://manager.example.test",server,None)
            self.assertEqual(client.return_value.request.call_count, 4)


if __name__ == "__main__":
    unittest.main()
