import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("capture", Path(__file__).with_name("capture-local-point.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class Capture(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        project = self.root/"demo"
        (project/"volumes/storage").mkdir(parents=True)
        identity = dict(projectId="abc", slug="demo", revision=5)
        meta = dict(identity, configuration=dict(services=dict(storage=True), storage=dict(backend="local")))
        (project/"project.json").write_bytes(m.site.encode(meta))
        self.cfg = dict(projectId="abc", project=str(project),
                        units={k:["supabase-"+k+".service"] for k in ("ingress", "jobs", "storage")})
        self.log = []
        self.mode = "rw"
        self.active = set(sum(self.cfg["units"].values(), []))
        self.job = dict(operationId="capture1", scope="local", coordinateStorage=True, status="SUCCEEDED",
                        backup=dict(identity, scope="local", coordinateStorage=True, storageLockMs=10, backupId="capture1"))
        self.lost = False
        self.submitted = False
        for mod, name, fn in [(m, "manager", self.manager), (m.site, "command", self.command),
                              (m, "mount_info", lambda path: ("42:8:1", self.mode))]:
            obj = patch.object(mod, name, side_effect=fn)
            obj.start()
            self.addCleanup(obj.stop)

    def manager(self, cfg, submit=False):
        if submit:
            self.assertFalse(self.active)
            self.assertEqual(self.mode, "ro")
            self.assertFalse(self.submitted)
            self.submitted = True
            self.log.append("capture")
            if self.lost:
                raise TimeoutError
            return dict(operationId="capture1", projectId="abc")
        return dict(enabled=True, localPointEnabled=True, storageCoordinationEnabled=True,
                    jobs=[self.job] if self.submitted else [])

    def command(self, args):
        if args[0] == "/usr/bin/mount":
            self.mode = args[2].split(",")[1]
            self.log.append(self.mode)
            return
        unit = args[-1]
        if args[1] == "show":
            return (b"ActiveState=active\nUnitFileState=enabled" if unit in self.active
                    else b"ActiveState=inactive\nUnitFileState=masked")
        if args[1] == "mask":
            self.active.discard(unit)
        elif args[1] == "enable":
            self.active.add(unit)
        else:
            self.assertEqual(args[1], "unmask")
            return
        self.log.append(unit.split("-")[1].split(".")[0])

    def go(self, **options):
        return m.Capture(self.cfg, self.root).run(**options)

    def test_remote_project_binding(self):
        name = "remote-" + m.hashlib.sha256(b"supabase-manager/v1\0node-a\0abc\0demo").hexdigest()[:32]
        project = self.root / ".node-node-a" / name
        project.parent.mkdir()
        (self.root / "demo").rename(project)
        meta = m.read(project / "project.json")
        meta["slug"] = name
        (project / "project.json").write_bytes(m.site.encode(meta))
        self.cfg.update(project=str(project), slug="demo", nodeId="node-b")
        with self.assertRaises(ValueError):
            self.go()
        self.assertFalse(self.log)
        self.cfg["nodeId"] = "node-a"
        self.assertEqual(self.go()["result"], "SUCCEEDED")

    def test_capture_then_reopen_once(self):
        self.assertEqual(self.go()["result"], "SUCCEEDED")
        self.go()
        self.assertEqual(self.log, ["ingress", "jobs", "storage", "ro", "capture", "rw", "storage", "jobs", "ingress"])

    def test_lost_response_requires_matching_job(self):
        self.lost = True
        with self.assertRaises(TimeoutError):
            self.go()
        with self.assertRaises(ValueError):
            self.go()
        with self.assertRaises(ValueError):
            self.go(adopt="different")
        self.assertFalse(self.active)
        self.assertEqual(self.mode, "ro")
        self.assertEqual(self.go(adopt="capture1")["result"], "SUCCEEDED")

    def test_unsafe_receipt_keeps_volume_frozen(self):
        self.job["backup"]["revision"] += 1
        with self.assertRaises(ValueError):
            self.go()
        self.assertEqual(self.mode, "ro")
        self.assertFalse(self.active)
        with self.assertRaises(ValueError):
            self.go(cancel=True)

    def test_failed_job_reopens_and_returns_failure(self):
        self.job.update(status="FAILED", backup=None)
        self.assertEqual(self.go()["result"], "FAILED")
        self.assertEqual(self.mode, "rw")
        self.assertEqual(len(self.active), 3)

    def test_wrong_identity_or_mount_never_drains(self):
        with patch.dict(self.cfg, projectId="different"), self.assertRaises(ValueError):
            self.go()
        self.mode = "ro"
        with self.assertRaises(ValueError):
            self.go()
        self.assertFalse(self.log)


if __name__ == "__main__":
    unittest.main()
