import hashlib
import importlib.util
import os
from unittest.mock import patch
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("installer", Path(__file__).with_name("install-ha-region.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class Install(unittest.TestCase):
    def test_independent_roles_and_repeat(self):
        for role in m.ROLES:
            with tempfile.TemporaryDirectory() as d:
                root = Path(d).resolve()
                lib = root / "lib"
                result = m.install(role, lib, root)
                self.assertEqual(result, m.install(role, lib, root))
                self.assertEqual((root/"supabase-ha-region@.timer").exists(), role == "site")
                self.assertEqual((root/"supabase-ha-guard@.timer").exists(), role == "guard")
                self.assertEqual((lib/"ha-guard.py").exists(), role == "guard")
                self.assertEqual((root/"supabase-ha-archive@.timer").exists(), role == "site")
                self.assertEqual((lib/"ha-site.py").exists(), role == "site")

    def test_no_overwrite_or_partial_upgrade(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d).resolve()
            lib = root / "lib"
            lib.mkdir()
            (lib/"ha-rebuild.py").write_bytes(b"existing")
            with self.assertRaises(ValueError):
                m.install("site", lib, root)
            self.assertFalse((lib/"ha-site.py").exists())


class Offline(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.lib = self.root / m.LIB.relative_to("/")
        self.units = self.root / m.UNITS.relative_to("/")
        self.lib.mkdir(parents=True)
        self.units.mkdir(parents=True)
        self.files = {
            m.LIB / "ha-site.py": (b"updated", 0o755),
            m.LIB / "check-ha-region.py": (b"added", 0o755),
            m.UNITS / "supabase-ha-region@.timer": (b"new timer", 0o644),
        }
        self.site = self.lib / "ha-site.py"
        self.site.write_bytes(b"old")
        self.site.chmod(0o755)
        self.timer = self.units / "supabase-ha-region@.timer"
        self.timer.write_bytes(b"old timer")
        self.timer.chmod(0o644)
        self.old = {str(m.LIB / self.site.name): hashlib.sha256(b"old").hexdigest(),
                    str(m.UNITS / self.timer.name): hashlib.sha256(b"old timer").hexdigest()}
        self.old_raw = m.encoded(self.old)
        self.old_sha = hashlib.sha256(self.old_raw).hexdigest()
        self.release_sha = hashlib.sha256(m.encoded(m.hashes(self.files))).hexdigest()
        fake = patch.object(m, "release", return_value=self.files)
        fake.start()
        self.addCleanup(fake.stop)

    def apply(self, action="upgrade"):
        with patch.object(m, "check_offline"):
            return m.offline("site", action, self.root, self.release_sha, self.old_raw, self.old_sha)

    def test_refuse_live_root_and_non_mount(self):
        for path in (Path("/"), self.root, Path(".")):
            with self.assertRaises(ValueError):
                m.check_offline(path)
        self.assertEqual(self.site.read_bytes(), b"old")

    def test_upgrade_verify_and_rollback(self):
        for action in ("upgrade", "verify", "upgrade"):
            self.assertEqual(self.apply(action), m.hashes(self.files))
        self.assertEqual(self.timer.read_bytes(), b"new timer")
        self.assertEqual(self.site.read_bytes(), b"updated")
        self.assertEqual((self.lib/"check-ha-region.py").read_bytes(), b"added")
        self.assertEqual(self.apply("rollback"), self.old)
        self.assertEqual(self.apply("rollback"), self.old)
        self.assertFalse((self.lib/"check-ha-region.py").exists())
        self.assertEqual(self.timer.read_bytes(), b"old timer")
        self.assertEqual(self.site.read_bytes(), b"old")

    def test_refuse_conflicts_before_write(self):
        with self.assertRaises(ValueError):
            self.apply("rollback")
        self.old_raw += b" "
        with self.assertRaises(ValueError):
            self.apply()
        self.old_raw = m.encoded(self.old)
        self.files[m.LIB / "ha-site.py"] = b"unexpected release", 0o755
        with self.assertRaises(ValueError):
            self.apply()
        self.files[m.LIB / "ha-site.py"] = b"updated", 0o755
        self.timer.write_bytes(b"local edit")
        with self.assertRaises(ValueError):
            self.apply()
        self.assertEqual(self.site.read_bytes(), b"old")
        self.assertEqual(list(self.lib.iterdir()), [self.site])

    def test_refuse_link_or_untracked_file(self):
        other = self.lib/"check-ha-region.py"
        other.symlink_to(self.site)
        with self.assertRaises(ValueError):
            self.apply()
        other.unlink()
        os.link(self.site, other)
        with self.assertRaises(ValueError):
            self.apply()
        other.unlink()
        other.write_bytes(b"added")
        other.chmod(0o755)
        with self.assertRaises(ValueError):
            self.apply()
        self.assertEqual(self.site.read_bytes(), b"old")

    def test_refuse_changed_snapshot_and_rollback_drift(self):
        self.apply()
        self.timer.write_bytes(b"local edit")
        with self.assertRaises(ValueError):
            self.apply("rollback")
        self.timer.write_bytes(b"new timer")
        backup = next(self.lib.glob(".offline-*")) / "ha-site.py"
        backup.write_bytes(b"changed")
        with self.assertRaises(ValueError):
            self.apply("rollback")
        self.assertEqual(self.site.read_bytes(), b"updated")

    def test_interrupted_upgrade_allows_recovery(self):
        replace = m.replace
        def fail_at_timer(path, data, mode):
            if path == self.timer:
                raise OSError("simulated failure")
            replace(path, data, mode)
        with patch.object(m, "replace", fail_at_timer), self.assertRaises(OSError):
            self.apply()
        self.assertEqual(self.site.read_bytes(), b"updated")
        self.assertEqual(self.timer.read_bytes(), b"old timer")
        self.assertEqual(self.apply("rollback"), self.old)
        self.assertEqual(self.apply(), m.hashes(self.files))


if __name__ == "__main__":
    unittest.main()
