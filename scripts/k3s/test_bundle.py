"""Offline CLI regression tests. All inputs are synthetic and never executed."""
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest

TOOL = Path(__file__).with_name("bundle.py")
VERSION = "v1.33.3+k3s1"


def sha(data):
    return hashlib.sha256(data).hexdigest()


class TestBundle(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.source = self.root / "source"
        self.source.mkdir()
        self.output = self.root / "output"
        self.workloads = self.root / "workloads.tar"
        self.installer = b"#!/bin/sh\nexit 1\n"
        (self.source / "install.sh").write_bytes(self.installer)
        self.release("amd64")

    def release(self, arch):
        self.arch = arch
        self.binary = self.source / ("k3s" if arch == "amd64" else "k3s-arm64")
        self.images = self.source / f"k3s-airgap-images-{arch}.tar.zst"
        self.checksums = self.source / f"sha256sum-{arch}.txt"
        code = 62 if arch == "amd64" else 183
        self.binary.write_bytes(b"\x7fELF\x02\x01" + bytes(12) + code.to_bytes(2, "little"))
        self.images.write_bytes(b"\x28\xb5\x2f\xfdexample")
        self.checksums.write_text("".join(f"{sha(p.read_bytes())}  {p.name}\n"
                                          for p in [self.binary, self.images]))

    def workload(self, arch="amd64", extra=None):
        with tarfile.open(self.workloads, "w") as archive:
            files = {
                "manifest.json": [{"Config": "blobs/config", "RepoTags": ["app:1"], "Layers": ["layer"]}],
                "blobs/config": {"os": "linux", "architecture": arch},
                "layer": "data"
            }
            if extra:
                files[extra] = "unexpected"
            for name, data in files.items():
                raw = json.dumps(data).encode()
                entry = tarfile.TarInfo(name)
                entry.size = len(raw)
                archive.addfile(entry, io.BytesIO(raw))

    def run_tool(self, *argv, ok=True):
        result = subprocess.run([sys.executable, "-I", TOOL, *argv],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=10)
        self.assertEqual(result.returncode == 0, ok, result.stderr)
        self.assertNotIn("Traceback", result.stderr)
        if not ok:
            self.assertEqual(result.stdout, "")
        return result.stdout.strip()

    def pack(self, *extra, ok=True):
        return self.run_tool("pack", "--bundle", self.output, "--source", self.source, "--arch",
                             self.arch, "--version", VERSION, "--installer-sha256", sha(self.installer),
                             *extra, ok=ok)

    def verify(self, digest, arch=None, ok=True):
        return self.run_tool("verify", "--bundle", self.output, "--digest", digest, "--arch",
                             arch or self.arch, ok=ok)

    def test_amd64_determinism_and_no_replacement(self):
        digest = self.pack("--checksums-sha256", sha(self.checksums.read_bytes()))
        self.assertEqual(digest, sha((self.output / "manifest.json").read_bytes()))
        self.assertEqual(self.verify(digest), VERSION)
        self.pack(ok=False)
        self.assertEqual(self.verify(digest), VERSION)
        self.output = self.root / "copy"
        self.assertEqual(digest, self.pack())
        self.verify(digest, arch="arm64", ok=False)

    def test_verified_snapshot(self):
        self.workload()
        digest = self.pack("--workloads", self.workloads)
        dest = self.root / "snapshot"
        args = ("verify", "--bundle", self.output, "--digest", digest,
                "--arch", self.arch, "--snapshot", dest)
        for name in self.output.iterdir():
            original = name.read_bytes()
            name.write_bytes(original + b"x")
            self.run_tool(*args, ok=False)
            self.assertFalse(dest.exists())
            name.write_bytes(original)
        self.assertEqual(self.run_tool(*args), VERSION)
        self.run_tool(*args, ok=False)
        (self.output / "k3s").write_bytes(b"changed")
        self.output = dest
        self.assertEqual(self.verify(digest), VERSION)

    def test_arm64_workloads(self):
        self.release("arm64")
        self.workload("arm64")
        digest = self.pack("--workloads", self.workloads)
        self.assertEqual((self.output / "k3s").read_bytes(), self.binary.read_bytes())
        self.assertEqual(self.verify(digest), VERSION)
        (self.output / "workloads.tar").write_bytes(b"broken")
        self.verify(digest, ok=False)

    def test_trust_and_cleanup(self):
        self.pack("--checksums-sha256", "0"*64, ok=False)
        original = self.checksums.read_bytes()
        self.checksums.write_bytes(original * 2)
        self.pack(ok=False)
        self.checksums.write_bytes(original)
        for path in [self.binary, self.images, self.source / "install.sh"]:
            data = path.read_bytes()
            path.write_bytes(data + b"changed")
            self.pack(ok=False)
            self.assertFalse(self.output.exists())
            path.write_bytes(data)

    def test_architecture_and_archive_paths(self):
        self.workload("arm64")
        self.pack("--workloads", self.workloads, ok=False)
        self.workload(extra="../escaped")
        self.pack("--workloads", self.workloads, ok=False)
        self.assertFalse((self.root / "escaped").exists())
        self.workloads.write_bytes(b"not Docker save")
        self.pack("--workloads", self.workloads, ok=False)
        self.assertFalse(self.output.exists())

    def test_manifest_and_payload_tamper(self):
        digest = self.pack()
        self.verify("0"*64, ok=False)
        path = self.output / "manifest.json"
        raw = path.read_bytes()
        path.write_bytes(raw + b" ")
        self.verify(digest, ok=False)
        doc = json.loads(raw)
        doc["files"]["../outside"] = "1"*64
        path.write_text(json.dumps(doc, sort_keys=True, separators=(",", ":")) + "\n")
        self.verify(sha(path.read_bytes()), ok=False)
        path.write_bytes(raw)
        script = self.output / "install.sh"
        script.write_bytes(self.installer + b"\n")
        self.verify(digest, ok=False)
        script.unlink()
        self.verify(digest, ok=False)

    def test_extra_and_linked_files(self):
        digest = self.pack()
        extra = self.output / ".env"
        extra.touch()
        self.verify(digest, ok=False)
        extra.unlink()
        binary = self.output / "k3s"
        binary.unlink()
        binary.symlink_to(self.binary)
        self.verify(digest, ok=False)
        binary.unlink()
        os.link(self.binary, binary)
        self.verify(digest, ok=False)


if __name__ == "__main__":
    unittest.main()
