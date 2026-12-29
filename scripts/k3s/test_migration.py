import base64
import hashlib
import importlib.util
import json
from pathlib import Path
import unittest
from unittest.mock import patch

# Only this pre-V3 integration suite needs the separately installed HA
# coordinator and its simulator. A partial installation must still fail.
scripts = Path(__file__).resolve().parents[1]
if __name__ != "__main__" and not any((scripts / name).exists() for name in
                                      ("ha-cutover.py", "test-ha-cutover.py")):
    raise unittest.SkipTest("optional legacy HA cutover tools not installed")

import migration as m

# Use the same fenced-site simulator as the legacy coordinator without
# inheriting or changing its original test suite.
spec = importlib.util.spec_from_file_location("site_fixture", scripts / "test-ha-cutover.py")
legacy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(legacy)


class MigrationTests(unittest.TestCase):
    def setUp(self):
        f = self.f = legacy.CutoverTests()
        self.addCleanup(f.doCleanups)
        f.setUp()
        o = self.opts = f.opts
        o.kubeconfig, o.namespace, o.name, o.secret, o.target_host = "/cluster", "private", "shop", "db-v1", "target"
        jwt = b"x" * 43
        f.cfg["signingSHA256"] = f.identity["signingSHA256"] = hashlib.sha256(jwt).hexdigest()
        o.plan.write_bytes(m.ha.canonical(f.cfg))
        uri = b"postgresql://api:private@target:5432/postgres?sslmode=verify-full&sslrootcert=/etc/pg-ca.crt"
        self.objects = {
            "Namespace/private": {"kind": "Namespace", "metadata": {"name": o.namespace, "uid": "ns",
                                  "annotations": {"supabase-manager.io/migration-plan": m.ha.sha(o.plan.read_bytes())}},
                                  "status": {"phase": "Active"}},
            "Secret/db-v1": {"kind": "Secret", "metadata": {"name": o.secret, "namespace": o.namespace, "uid": "secret"},
                             "immutable": True, "data": {k: base64.b64encode(v).decode() for k, v in {
                                 "PGRST_DB_URI": uri, "PGRST_JWT_SECRET": jwt, "pg-ca.crt": b"ca"}.items()}}}
        for obj in m.workloads.render(o.namespace, o.name, o.secret)["items"]:
            key = obj["kind"] + "/" + obj["metadata"]["name"]
            self.objects[key] = obj
            obj["metadata"]["uid"] = key
            if obj["kind"] == "Deployment":
                obj["metadata"]["generation"] = 1
                obj["status"] = dict(readyReplicas=1, replicas=1, availableReplicas=1, updatedReplicas=1, observedGeneration=1)
        p = patch.object(m.release, "kubectl", return_value=self.read)
        self.kube = p.start()
        self.addCleanup(p.stop)

    def read(self, verb, ref, *args):
        self.assertEqual(verb, "get")
        if ref.startswith(("Deployment/", "Service/", "ConfigMap/")):
            self.assertIn("start", self.f.calls)
        return json.dumps(self.objects[ref]).encode()

    def run_action(self, action):
        self.opts.action = action
        return m.ha.execute(self.opts, self.f.site, coordinator=m.Migration)["phase"]

    def test_staging_health_and_resume(self):
        status = self.objects["Deployment/shop-rest"]["status"]
        status["readyReplicas"] = 0
        with self.assertRaisesRegex(m.ha.Blocked, "not ready"):
            self.run_action("stage")
        self.assertEqual(self.run_action("status"), "start")
        status["readyReplicas"] = 1
        self.assertEqual(self.run_action("stage"), "ready")
        self.assertEqual(self.f.calls.count("copy"), 1)
        raw = (self.opts.state / "cutover.json").read_text()
        self.assertNotIn("api:private", raw)
        self.assertNotIn(self.objects["Secret/db-v1"]["data"]["PGRST_DB_URI"], raw)
        self.assertEqual(self.run_action("commit"), "active")
        self.assertEqual(self.f.route, "target")

    def test_abort_without_kubeconfig(self):
        self.assertEqual(self.run_action("stage"), "ready")
        self.kube.side_effect = AssertionError("abort attempted to contact cluster")
        self.opts.kubeconfig = None
        self.assertEqual(self.run_action("abort"), "aborted")
        self.assertTrue(self.f.cancelled)
        self.assertEqual(self.f.route, "source")

    def test_separate_pins_and_identity(self):
        self.opts.target_host = "source"
        with self.assertRaisesRegex(m.ha.Blocked, "TLS mismatch"):
            self.run_action("stage")
        self.assertFalse(self.f.calls)
        self.opts.target_host = "target"
        self.assertEqual(self.run_action("stage"), "ready")
        with self.assertRaisesRegex(m.ha.Blocked, "changed"):
            m.ha.execute(self.opts, self.f.site)
        self.objects["Namespace/private"]["metadata"]["uid"] = "foreign"
        with self.assertRaisesRegex(m.ha.Blocked, "changed"):
            self.run_action("commit")
        self.assertNotIn("handoff", self.f.calls)

    def test_application_drift_before_handoff(self):
        self.assertEqual(self.run_action("stage"), "ready")
        self.objects["Deployment/shop-rest"]["metadata"]["uid"] = "different"
        with self.assertRaisesRegex(m.ha.Blocked, "release changed"):
            self.run_action("commit")
        self.assertNotIn("handoff", self.f.calls)
        self.assertEqual(self.run_action("abort"), "aborted")

    def test_wrong_credential_or_tenant_before_isolation(self):
        secret = self.objects["Secret/db-v1"]
        secret["immutable"] = False
        with self.assertRaisesRegex(m.ha.Blocked, "immutable"):
            self.run_action("stage")
        secret["immutable"] = True
        secret["data"]["PGRST_JWT_SECRET"] = base64.b64encode(b"y" * 43).decode()
        with self.assertRaisesRegex(m.ha.Blocked, "signing"):
            self.run_action("stage")
        self.objects["Namespace/private"]["metadata"]["annotations"].clear()
        with self.assertRaisesRegex(m.ha.Blocked, "namespace"):
            self.run_action("stage")
        self.assertFalse(self.f.calls)

    def test_failure_after_handoff_requires_forward_recovery(self):
        self.assertEqual(self.run_action("stage"), "ready")
        status = self.objects["Deployment/shop-functions"]["status"]
        original = self.f.site

        def lose_readiness(cmd, payload=None):
            result = original(cmd, payload)
            if self.f.handed:
                status["readyReplicas"] = 0
            return result
        self.f.site = lose_readiness
        with self.assertRaisesRegex(m.ha.Blocked, "not ready"):
            self.run_action("commit")
        self.assertEqual(self.f.route, "closed")
        self.assertNotIn("switch", self.f.calls)
        with self.assertRaisesRegex(m.ha.Blocked, "past handoff"):
            self.run_action("abort")
        self.f.site = original
        status["readyReplicas"] = 1
        self.assertEqual(self.run_action("commit"), "active")
        self.assertEqual(self.f.calls.count("handoff"), 1)


if __name__ == "__main__":
    unittest.main()
