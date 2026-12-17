import hashlib
import json
from pathlib import Path
import runpy
import tempfile
from types import SimpleNamespace
import unittest

tool = runpy.run_path(str(Path(__file__).with_name("ha-isolated-apps.py")))


class Drill(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        self.args = SimpleNamespace(release=root / "release", provisioner=root / "provisioner",
                                    key_file=root / "key", target=root)
        self.image = "sha256:" + "a" * 64
        self.rid = "b" * 32
        self.cid = "c" * 64
        self.backup = dict(projectId="bee", backupId="id", revision=1, imageId=self.image, scope="local")
        self.cfg = dict(projectId="bee", backupId="id", revision=1, services={
            name: dict(image=self.image, environment={"VALUE": "$literal"}, healthcheck={"test": ["CMD", "probe"]})
            for name in ("gateway", "rest", "functions", "storage")})
        self.cfg["services"]["storage"]["environment"]["STORAGE_BACKEND"] = "file"
        for name in ("functions", "storage"):
            (root / "project/volumes" / name).mkdir(parents=True)
        self.actions = []
        self.publish()

    def publish(self):
        raw = json.dumps(self.cfg).encode()
        self.args.release.write_bytes(raw)
        self.args.release.chmod(0o600)
        self.args.sha256 = hashlib.sha256(raw).hexdigest()

    def run_local(self, argv, env=None, stdin=None):
        if argv[1] == "recovery-db":
            action = argv[3]
            self.actions.append(action)
            return json.dumps(dict(backup=self.backup, target=str(self.args.target), recoveryId=self.rid,
                                   container="sbi-recovery-" + self.rid, format="isolated-postgres17-v1",
                                   state="stopped" if action in ("verify", "stop") else "running"))
        if argv[1] == "image":
            return self.image.encode()
        if argv[1] == "ps":
            return b""
        if argv[1] == "inspect":
            return json.dumps([dict(Id=self.cid, Image=self.image, HostConfig=dict(NetworkMode="none", PortBindings={}),
                                    Config={"Labels": {"io.supabase-installer.recovery": self.rid}})])
        self.assertEqual(argv[1], "compose")
        self.actions.append(argv[8])
        for service in json.loads(stdin)["services"].values():
            self.assertEqual(service["network_mode"], "container:" + self.cid)
            self.assertNotIn("ports", service)
            self.assertEqual(service["environment"]["VALUE"], "$$literal")
            for mount in service.get("volumes", []):
                self.assertTrue(mount["read_only"])
        if argv[8] == "up" and getattr(self, "fail_up", False):
            raise ValueError("failure")

    def test_isolated(self):
        result = tool["drill"](self.args, self.run_local)
        self.assertEqual(result["state"], "stopped")
        self.assertEqual(self.actions, ["verify", "start-drill", "up", "status", "down", "stop"])

    def test_cleanup(self):
        self.fail_up = True
        with self.assertRaises(ValueError):
            tool["drill"](self.args, self.run_local)
        self.assertEqual(self.actions[-2:], ["down", "stop"])

    def test_forbidden(self):
        for key, value in (("ports", [5432]), ("network_mode", "host"), ("privileged", True),
                           ("volumes", ["/:/host"]), ("image", "latest")):
            rest = self.cfg["services"]["rest"]
            old = rest.copy()
            rest[key] = value
            self.publish()
            with self.assertRaises(ValueError):
                tool["drill"](self.args, self.run_local)
            self.cfg["services"]["rest"] = old
        self.assertNotIn("start-drill", self.actions)

    def test_wrong_point(self):
        self.backup["backupId"] = "other"
        with self.assertRaises(ValueError):
            tool["drill"](self.args, self.run_local)
        self.assertEqual(self.actions, ["verify"])


if __name__ == "__main__":
    unittest.main()
