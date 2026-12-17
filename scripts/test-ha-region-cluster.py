"""Offline PG and S3 stand-ins, real file manifests and empty-directory preservation."""
import contextlib
import importlib.util
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("regional", Path(__file__).with_name("ha-region-cluster.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class Objects(dict):
    def read(self, key):
        data = self[key]
        return data, m.storage.describe(data, {"content-type": "text/plain"})

    def write(self, key, data, info, old):
        assert old is None and key not in self
        self[key] = data


class TestRegion(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        self.a = SimpleNamespace(bundle=root/"backup", target=root/"candidate", system_id="123",
                                 project_id="project", service_file=root/"service", bin_dir=root,
                                 target_isolated=True, writers_drained=True)
        self.src = Objects({"bucket/a/v": b"text", "bucket/b/v": b""})
        self.dst = Objects()
        cfg = dict(endpoint="https://source", bucket="store", tenant="a"*32, service="catalog")
        self.cfg = {**cfg, "endpoint": "https://s3.eu-west-1.amazonaws.com", "region": "eu-west-1", "kind": "s3"}
        for obj, name, fn in [
            (m.pg, "invoke", lambda *args: "Database system identifier: 123"),
            (m.pg, "copy_database", self.clone),
            (m.storage, "S3", lambda c: self.src if c == cfg else self.dst),
            (m.storage, "frozen", self.catalog),
        ]:
            ctx = patch.object(obj, name, fn)
            ctx.start()
            self.addCleanup(ctx.stop)
        self.a.manifest_sha256 = m.pack(self.a, cfg)["manifestSHA256"]
        self.src.clear()

    @contextlib.contextmanager
    def catalog(self, service):
        rows = [{"bucket_id": "bucket", "name": k.split("/")[1], "version": "v",
                 "metadata": {"size": len(v), "eTag": self.src.read(k)[1]["md5"], "mimetype": "text/plain"}}
                for k, v in self.src.items()]
        yield "123", [], rows

    def clone(self, a, call, binding):
        data = a.output/"pgdata"
        data.mkdir(mode=0o700, parents=True)
        (data/"pg_tblspc").mkdir(mode=0o700)
        (data/"empty").touch()
        manifest = data/"backup_manifest"
        manifest.write_bytes(b"pg backup")
        return {**binding, "phase": "isolated", "pgMajor": 17, "manifestSHA256": m.region.digest(manifest)}

    def test_restore_without_source(self):
        self.assertEqual(m.restore(self.a, self.cfg)["phase"], "isolated")
        self.assertEqual(self.dst, {"bucket/a/v": b"text", "bucket/b/v": b""})
        self.assertTrue((self.a.target/"pgdata/pg_tblspc").is_dir())
        with self.assertRaises(ValueError):
            m.restore(self.a, self.cfg)

    def test_real_recovery_receipt_to_cutover(self):
        cutover = m.sibling("ha-cutover")
        receipt = m.restore(self.a, self.cfg)
        root = self.a.target.parent
        opts = SimpleNamespace(action="stage", confirm="project", state=root/"run",
                               adapter=root/"adapter", plan=root/"plan.json")
        opts.state.mkdir(mode=0o700)
        opts.plan.write_bytes(cutover.canonical(dict(
            direction="region", origin="https://api.example.org", projectId="project",
            systemId="123", manifestSHA256=self.a.manifest_sha256, recovery=str(self.a.target),
            destination=receipt["destination"], signingSHA256="b"*64, pgsodiumSHA256="c"*64)))
        opts.adapter.write_text("""#!/usr/bin/env python3
import json, sys
from pathlib import Path
req = json.load(sys.stdin)
directory = Path(req["clone"])
assert (directory/"pgdata/backup_manifest").is_file()
active = directory.parent/"switched"
if req["action"] == "switch":
    active.touch(exist_ok=False)
req.update(fence="fence01", source="fenced", drained=True, verified=True,
           caughtUp=True, externalFence=True, credentialsVerified=True, healthy=True,
           oldRegionDenied=(directory.parent/"denied").exists(),
           target="active" if active.exists() else "isolated",
           route="target" if active.exists() else "closed")
print(json.dumps(req))
""")
        opts.adapter.chmod(0o700)
        with self.assertRaises(cutover.Blocked):
            cutover.execute(opts)
        (root/"denied").touch()
        self.assertEqual(cutover.execute(opts)["phase"], "ready")
        self.assertFalse((root/"switched").exists())
        opts.action = "commit"
        self.assertEqual(cutover.execute(opts)["phase"], "active")
        self.assertEqual(cutover.execute(opts)["phase"], "active")
        (root/"denied").unlink()
        with self.assertRaises(cutover.Blocked):
            cutover.execute(opts)

    def test_modified_database(self):
        (self.a.bundle/"database/pgdata/empty").write_bytes(b"changed")
        with self.assertRaises(ValueError):
            m.restore(self.a, self.cfg)
        self.assertFalse(self.dst)

    def test_modified_object(self):
        next((self.a.bundle/"objects").iterdir()).write_bytes(b"x")
        with self.assertRaises(ValueError):
            m.restore(self.a, self.cfg)
        self.assertFalse(self.dst)

    def test_wrong_pin_or_tenant(self):
        with self.assertRaises(ValueError):
            m.restore(self.a, {**self.cfg, "tenant": "b"*32})
        self.a.manifest_sha256 = "0"*64
        with self.assertRaises(ValueError):
            m.restore(self.a, self.cfg)
        self.assertFalse(self.a.target.exists())

    def test_nonempty_target(self):
        self.dst["foreign"] = b"keep"
        with self.assertRaises(ValueError):
            m.restore(self.a, self.cfg)
        self.assertEqual(self.dst, {"foreign": b"keep"})
        self.assertFalse((self.a.target/"isolated.json").exists())


if __name__ == "__main__":
    unittest.main()
