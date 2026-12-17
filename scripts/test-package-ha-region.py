import hashlib
import io
from pathlib import Path
import runpy
import subprocess
import sys
import tarfile
import tempfile
import unittest

SCRIPTS = Path(__file__).resolve().parent


class PackageTest(unittest.TestCase):
    def test_offline_delivery(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp).resolve()
            target = Path(tmp) / "delivery.tar.gz"
            cmd = [sys.executable, "-I", "-B", str(SCRIPTS / "package-ha-region.py"), "--output", str(target)]
            digest = subprocess.check_output(cmd).split()[0].decode()
            raw = target.read_bytes()
            self.assertEqual(digest, hashlib.sha256(raw).hexdigest())
            self.assertNotEqual(subprocess.run(cmd, capture_output=True).returncode, 0)
            self.assertEqual(target.read_bytes(), raw)
            self.assertEqual(raw, runpy.run_path(cmd[3])["bundle"]())
            installer = Path(tmp) / "scripts/install-ha-region.py"
            with tarfile.open(fileobj=io.BytesIO(raw)) as archive:
                names = archive.getnames()
                for member in archive:
                    dest = Path(tmp) / member.name
                    self.assertTrue(member.isfile() and dest.resolve().is_relative_to(Path(tmp).resolve()))
                    dest.parent.mkdir(parents=True, exist_ok=True)
                    dest.write_bytes(archive.extractfile(member).read())
            expected = {"scripts/install-ha-region.py"}
            for role in ("site", "guard", "witness"):
                args = [role, "--action", "manifest"]
                receipt = subprocess.check_output([*cmd[:3], str(installer), *args], cwd=tmp)
                self.assertEqual(receipt, subprocess.check_output([*cmd[:3], str(SCRIPTS / installer.name), *args]))
                manifest = f"manifests/{role}.json"
                self.assertEqual(receipt, (Path(tmp) / manifest).read_bytes())
                expected.add(manifest)
                lib, units = Path(tmp) / role / "lib", Path(tmp) / role / "units"
                units.mkdir(parents=True)
                api = runpy.run_path(str(installer))
                self.assertEqual(receipt, api["encoded"](api["hashes"](api["release"](role))))
                api["install"](role, lib, units)
                for directory, prefix in [(lib, "scripts/"), (units, "deploy/systemd/")]:
                    for path in directory.iterdir():
                        expected.add(prefix + path.name)
                        self.assertEqual(path.read_bytes(), (Path(tmp) / prefix / path.name).read_bytes())
            self.assertEqual(sorted(expected), sorted(names))


if __name__ == "__main__":
    unittest.main()
