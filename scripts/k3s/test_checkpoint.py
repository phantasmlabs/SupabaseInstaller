import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import checkpoint


class CheckpointTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.parent = Path(tmp.name)
        self.path = self.parent / "operation"
        self.record = self.path / "checkpoint.json"
        self.data = {"identity": {"uid": "cluster-a"}, "namespace": "test", "name": "shop",
                     "before": {"replicas": 1}, "plan": {"replicas": 2}, "phase": "ready"}

    def save(self):
        with checkpoint.locked(self.path) as state:
            self.assertIsNone(state.read())
            state.write(self.data)

    def test_commit_and_resume(self):
        self.save()
        self.assertEqual(stat.S_IMODE(self.path.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(self.record.stat().st_mode), 0o600)
        with checkpoint.locked(self.path) as state:
            self.assertEqual(state.read(), self.data)
            state.write(dict(self.data, phase="complete", completed=5))
        with self.assertRaises(ValueError):
            state.read()
        with checkpoint.locked(self.path) as state:
            self.assertEqual(state.read()["phase"], "complete")

    def test_immutable_request_and_original(self):
        self.save()
        with checkpoint.locked(self.path) as state:
            for key in ("identity", "namespace", "name", "plan", "before"):
                other = state.read()
                del other[key]
                with self.assertRaises(ValueError):
                    state.write(other)
            other = state.read()
            other["before"]["replicas"] = True
            with self.assertRaises(ValueError):
                state.write(other)
            self.assertEqual(state.read(), self.data)

    def test_damaged_state_never_reinitialized(self):
        self.save()
        bad = json.loads(self.record.read_bytes())
        bad["data"]["phase"] = "complete"
        for content in (checkpoint._encode(bad) + b"\n", b'{"data":', b"{}"):
            self.record.write_bytes(content)
            with checkpoint.locked(self.path) as state:
                with self.assertRaises(ValueError):
                    state.read()
                with self.assertRaises(ValueError):
                    state.write(self.data)
            self.assertEqual(self.record.read_bytes(), content)

    def test_lock_and_path_replacement(self):
        self.save()
        with checkpoint.locked(self.path) as state:
            with self.assertRaisesRegex(ValueError, "lock"):
                with checkpoint.locked(self.path):
                    self.fail("second writer admitted")
            self.path.rename(self.parent / "moved")
            self.path.mkdir(mode=0o700)
            with self.assertRaises(ValueError):
                state.write(self.data)

    def test_private_paths(self):
        self.save()
        alias = self.parent / "alias"
        alias.symlink_to(self.path)
        for path in (alias, self.path):
            self.path.chmod(0o755 if path == self.path else 0o700)
            with self.assertRaises((OSError, ValueError)):
                with checkpoint.locked(path):
                    self.fail("unsafe directory admitted")
        self.path.chmod(0o700)
        with checkpoint.locked(self.path) as state:
            self.record.chmod(0o644)
            with self.assertRaises(ValueError):
                state.read()
            self.record.chmod(0o600)
            os.link(self.record, self.parent / "hard")
            with self.assertRaises(ValueError):
                state.read()
            self.record.unlink()
            self.record.symlink_to(self.parent / "hard")
            with self.assertRaises((ValueError, OSError)):
                state.read()

    def test_directory_is_dedicated(self):
        self.path.mkdir(mode=0o700)
        other = self.path / "config"
        other.touch()
        with self.assertRaises(ValueError):
            with checkpoint.locked(self.path):
                self.fail("unrelated contents accepted")
        self.assertTrue(other.exists())

    def test_crash_before_rename_keeps_previous_commit_and_releases_lock(self):
        self.save()
        code = """
import os, sys, checkpoint
with checkpoint.locked(sys.argv[1]) as state:
    checkpoint.os.replace = lambda *args, **kwargs: os._exit(23)
    state.write(dict(state.read(), phase='committing'))
"""
        result = subprocess.run([sys.executable, "-B", "-c", code, str(self.path)],
                                cwd=Path(__file__).resolve().parent, timeout=10)
        self.assertEqual(result.returncode, 23)
        with checkpoint.locked(self.path) as state:
            self.assertEqual(state.read(), self.data)
            state.write(dict(self.data, phase="retry"))
            self.assertEqual(state.read()["phase"], "retry")

    def test_invalid_json_cannot_poison_a_valid_commit(self):
        self.save()
        with checkpoint.locked(self.path) as state:
            for value in (float("nan"), {"token"}, {1: "bad"}, ("tuple",)):
                with self.assertRaises(ValueError):
                    state.write(dict(self.data, unknown=value))
            self.assertEqual(state.read(), self.data)

    def test_flush_failure(self):
        self.save()
        with checkpoint.locked(self.path) as state:
            with mock.patch.object(checkpoint.os, "fsync", side_effect=OSError("disk error")):
                with self.assertRaises(OSError):
                    state.write(dict(self.data, phase="failed"))
            self.assertEqual(state.read(), self.data)
            state.write(dict(self.data, phase="retry"))


if __name__ == "__main__":
    unittest.main()
