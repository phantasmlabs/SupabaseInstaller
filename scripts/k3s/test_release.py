import json
import subprocess
import unittest
from pathlib import Path

import release
import workloads


class ReleaseTest(unittest.TestCase):
    def setUp(self):
        self.manifest = workloads.render("test-ns", "shop", "creds")
        self.history = []
        self.objects = {}
        self.keys = b"PGRST_DB_URI PGRST_JWT_SECRET pg-ca.crt"

    def cluster(self, *args, body=None):
        self.history.append(args)
        if args[0] == "get":
            if args[1] == "secret/creds":
                return self.keys
            return json.dumps(self.objects[args[1]]).encode() if args[1] in self.objects else b""
        if args[0] == "apply":
            self.assertEqual(json.loads(body), self.manifest)
            self.assertNotIn("--force-conflicts", args)
        return b""

    def publish(self, expected=None):
        return release.publish(self.manifest, "creds", self.cluster, expected)

    def test_release(self):
        digest = self.publish()
        dry, apply, rest, functions = self.history[-4:]
        self.assertEqual(dry, apply + ("--dry-run=server",))
        self.assertEqual(rest[:3], ("rollout", "status", "deployment/shop-rest"))
        self.assertEqual(functions[:3], ("rollout", "status", "deployment/shop-functions"))
        self.assertEqual(digest, self.publish(digest))
        self.manifest = workloads.render("test-ns", "shop", "creds", pool=9)
        self.history.clear()
        with self.assertRaisesRegex(ValueError, "digest"):
            self.publish(digest)
        self.assertFalse(self.history)

    def test_no_foreign_adoption(self):
        self.objects["deployment/shop-functions"] = {"metadata": {}}
        with self.assertRaisesRegex(ValueError, "adopt"):
            self.publish()
        self.assertTrue(all(c[0] == "get" for c in self.history))

    def test_missing_ca(self):
        self.keys = b"PGRST_DB_URI PGRST_JWT_SECRET"
        with self.assertRaisesRegex(ValueError, "missing"):
            self.publish()
        self.assertEqual(len(self.history), 1)

    def test_rejected_preflight(self):
        def reject(*args, body=None):
            if args[0] == "apply":
                self.assertIn("--dry-run=server", args)
                raise ValueError("denied")
            return self.cluster(*args, body=body)
        with self.assertRaisesRegex(ValueError, "denied"):
            release.publish(self.manifest, "creds", reject)

    def test_installer(self):
        cli = str(Path(__file__).resolve().parents[1] / "install-supabase-node.sh")
        flags = ["--name", "shop", "--namespace", "test-ns", "--secret", "creds"]
        result = subprocess.check_output(["bash", cli, "k3s", "render"] + flags)
        self.assertEqual(json.loads(result), self.manifest)
        for action in ("deploy", "rollback", "pack", "verify", "init", "join-agent", "join-server", "unknown"):
            result = subprocess.run(["bash", cli, "k3s", action], capture_output=True)
            self.assertNotEqual(result.returncode, 0)


if __name__ == "__main__":
    unittest.main()
