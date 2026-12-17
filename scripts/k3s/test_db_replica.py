import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import db_replica as replica


class TestSeed(unittest.TestCase):
    def test_rejoin_and_idempotent_confirmation(self):
        for rejoin, result in ((True, "seeded"), (False, "running"), (False, "restarted")):
            run = Mock(side_effect=["123\n", result, "123", "123"])
            self.assertEqual(replica.seed(run, "db-b", "db-a", rejoin), "123")
            source, install, receiver, sender = [call.args for call in run.call_args_list]
            self.assertEqual(source[0], "db-a")
            self.assertIn("NOT pg_is_in_recovery()", source[-1])
            self.assertEqual(install[0], "db-b")
            self.assertEqual(install[-4:], ("db-a", "db-b", "123", "yes" if rejoin else "no"))
            self.assertIn("sender_host='db-a'", receiver[-1])
            self.assertIn("application_name='db-b'", sender[-1])
            self.assertIn("state='streaming'", sender[-1])

    def test_not_a_source(self):
        for output in ("", "012", "-1", "123\n456", "1.2"):
            run = Mock(return_value=output)
            with self.assertRaises(ValueError):
                replica.seed(run, "db-b", "db-a")
            run.assert_called_once()

    def test_invalid_identity(self):
        run = Mock()
        for target, source in (("db-a", "db-a"), ("db.a", "host"), ("x", "x'"), ("foo", "a"*64)):
            with self.assertRaises(ValueError):
                replica.seed(run, target, source)
        with self.assertRaises(ValueError):
            replica.seed(run, "db-b", "db-a", rejoin="no")
        run.assert_not_called()

    @patch.object(replica.time, "sleep")
    def test_receiver_must_match_and_sender_still_be_primary(self, sleep):
        run = Mock(side_effect=["123", "seeded", "999", "123", "", "123", "123"])
        self.assertEqual(replica.seed(run, "db-b", "db-a"), "123")
        self.assertEqual(sleep.call_count, 2)
        with self.assertRaisesRegex(ValueError, "did not confirm"):
            replica.seed(Mock(side_effect=["123", "running"] + [""]*41), "db-b", "db-a")

    def test_existing_directory_guards(self):
        # Run the actual preflight against temporary state, making all external
        # database calls inert. A fake backup returns an identifiable exit code.
        with tempfile.TemporaryDirectory() as root:
            path = Path(root).resolve()
            data = path / "pgdata"
            data.mkdir()
            (data / "PG_VERSION").write_text("16")
            sentinel = data / "keep"
            sentinel.write_text("saved")
            script = """
realpath() { echo "$2"; }
flock() { :; }
pg_controldata() { echo "Database system identifier: 123"; }
pg_ctl() { return 3; }
pg_basebackup() { exit 77; }
""" + replica._INSTALL.replace("/var/lib/postgresql/data", str(path))

            def invoke(sysid, rejoin):
                return subprocess.run(["bash", "-c", script, "replica", "a", "b", sysid, rejoin],
                                      env={"PGDATA": str(data), "PATH": "/usr/bin:/bin"},
                                      capture_output=True).returncode

            self.assertEqual(invoke("123", "no"), 1)
            self.assertEqual(invoke("999", "yes"), 1)
            self.assertEqual(invoke("123", "yes"), 77)
            self.assertEqual(sentinel.read_text(), "saved")
            data.rename(path / "old")
            data.symlink_to(path / "old")
            self.assertEqual(invoke("123", "yes"), 1)
            self.assertEqual(sentinel.read_text(), "saved")
