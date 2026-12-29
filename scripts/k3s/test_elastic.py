from contextlib import ExitStack
import argparse
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

import elastic as e


class ElasticInstall(unittest.TestCase):
    def setUp(self):
        stack = ExitStack()
        self.addCleanup(stack.close)
        root = Path(stack.enter_context(TemporaryDirectory()))
        manifest = root / "keda.yaml"
        manifest.write_bytes(b"fixture")
        functions = root / "functions"
        functions.mkdir()
        self.args = argparse.Namespace(action="plan", namespace="private", name="shop", secret="db",
            functions_dir=functions, pool=4, budget=40, rest_max=4, rest_rps=10,
            functions_max=2, functions_rps=5, stabilization=30, kubeconfig="/test",
            keda_manifest=manifest, state=root/"install")
        self.node = dict(name="node-a", ip="10.1.0.1", uid="a", control=True,
                         ready=True, schedulable=True)
        self.keys = b"PGRST_DB_URI PGRST_JWT_SECRET pg-ca.crt"
        def call(*args):
            self.assertEqual(args[0], "get")
            if args[1] == "namespace/kube-system":
                return json.dumps({"metadata": {"uid": "cluster-a"}})
            if args[1].startswith("node/"):
                return json.dumps({"metadata": {"uid": self.node["uid"]}, "status": {
                    "allocatable": {"cpu":"2", "memory":"4Gi", "pods":"110"}}})
            if args[-1].startswith("jsonpath="):
                return b"secret-id/123"
            return self.keys
        stack.enter_context(patch.object(e.release, "kubectl", return_value=call))
        stack.enter_context(patch.object(e.compute.nodes, "discover", return_value=[self.node]))
        stack.enter_context(patch.object(e.keda, "render", return_value=b"manifest"))
        self.keda = stack.enter_context(patch.object(e.keda, "install"))
        self.publish = stack.enter_context(patch.object(e.release, "publish", return_value="v1"))
        self.enable = stack.enter_context(patch.object(e.autoscale, "enable"))
        stack.enter_context(patch.object(e.scaling, "controllers", return_value=True))

    def test_starter_plan_binds_profile(self):
        base = e.install(self.args)
        self.args.starter = True
        small = e.install(self.args)
        self.assertNotEqual(base["digest"],small["digest"])
        self.assertEqual(small["policy"]["minNodes"],2)
        self.assertTrue(small["policy"]["starter"])
        self.assertNotIn("starter",base["policy"])

    def test_plan_and_identity_drift(self):
        self.args.digest = e.install(self.args)["digest"]
        self.assertFalse(self.args.state.exists())
        self.args.action = "install"
        self.node["uid"] = "replacement"
        with self.assertRaisesRegex(ValueError, "plan changed"):
            e.install(self.args)
        self.keda.assert_not_called()

    def test_resume_without_republishing(self):
        self.args.digest = e.install(self.args)["digest"]
        self.args.action = "install"
        self.enable.side_effect = [ValueError("interrupted"), None]
        with self.assertRaisesRegex(ValueError, "interrupted"):
            e.install(self.args)
        for _ in range(2):
            result = e.install(self.args)
            self.assertEqual(result["stage"], "enabled")
            self.assertFalse(result["cloud"])
        self.publish.assert_called_once()
        self.keda.assert_called_once()
        self.assertEqual(self.enable.call_count, 2)

    def test_preflight(self):
        self.args.budget = 39
        with self.assertRaisesRegex(ValueError, "40 available"):
            e.install(self.args)
        self.args.budget = 40
        self.keys = b"PGRST_DB_URI"
        with self.assertRaisesRegex(ValueError, "incomplete"):
            e.install(self.args)
        self.keda.assert_not_called()

    def test_resource_floor(self):
        e.resources(dict(cpu="1800m", memory="2156Mi", pods="9"))
        for key, value in (("cpu", "1799m"), ("memory", "2Gi"), ("pods", "8")):
            with self.subTest(key=key), self.assertRaises(ValueError):
                e.resources(dict({"cpu":"4", "memory":"8Gi", "pods":"100"}, **{key:value}))

    def test_host_bootstrap(self):
        import elastic_host as host
        root = self.args.state.parent
        args = self.args
        args.kubeconfig = "/etc/rancher/k3s/k3s.yaml"
        args.bundle = args.db_files = root
        args.digest = "a"*64
        args.public_origin = "https://manager.example.org"
        args.certificate_key_file = args.certificate_file = args.keda_manifest
        calls = []
        objects = {}
        def call(*argv, body=None):
            if argv[0] == "create":
                obj = json.loads(body)
                objects[obj["kind"].lower()+"/"+obj["metadata"]["name"]] = obj
                return b""
            if argv[1] == "namespace/kube-system":
                return b'{"metadata":{"uid":"cluster-a"}}'
            return json.dumps(objects[argv[1]]) if argv[1] in objects else b""
        images = {host.metrics.ENVOY, host.metrics.PROMETHEUS, *host.keda.IMAGES,
                  host.workloads.REST_IMAGE, host.workloads.FUNCTIONS_IMAGE}
        with patch.object(host.os, "geteuid", return_value=root.stat().st_uid), \
                patch.object(host, "read_secret", return_value={"key":"private-secret"}), \
                patch.object(host.bundle, "verify"), patch.object(host.bundle, "check_workloads", return_value=images), \
                patch.object(host.release, "kubectl", return_value=call), \
                patch.object(host.subprocess, "run", side_effect=lambda cmd, **kw: calls.append(cmd)), \
                patch.object(host.elastic, "install", side_effect=[{"digest":"x"}, {"stage":"enabled"}]), \
                patch.object(host, "is_root", return_value=True):
            self.assertEqual(host.bootstrap(args)["stage"], "enabled")
            self.assertTrue(objects["secret/db"]["immutable"])
            self.assertNotIn("private-secret", str(calls))
            objects["namespace/private"]["metadata"]["annotations"].clear()
            with self.assertRaisesRegex(ValueError, "refusing"):
                host.bootstrap(args)
            self.assertEqual(sum("install-supabase-manager.sh" in cmd[0] for cmd in calls), 1)

    def test_database_never_reinitializes_missing_data(self):
        import elastic_pg as pg
        import subprocess
        root = self.args.state.parent
        (root/"owner").write_text("lab")
        # Replace only the container paths and certificate setup. Never run a database.
        shell = pg.BOOT.replace("cd /store", "cd "+str(root)).replace(
            "cp /keys/server.key /tmp/server.key", ":").replace("chmod 600 /tmp/server.key", ":")
        for interrupted in (False, True):
            if interrupted:
                (root/"first").touch()
                (root/"staging").mkdir()
            result = subprocess.run(["sh", "-ec", shell], env={"OWNER":"lab", "PATH":"/usr/bin:/bin"},
                                    capture_output=True)
            self.assertEqual(result.returncode, 1)
            self.assertFalse((root/"data").exists())

    def test_database_ownership_and_secret_binding(self):
        import elastic_pg as pg
        call = unittest.mock.Mock(return_value=b"")
        record = dict(operation="aa", database=dict(node=self.node, secret="db", phase="bound"))
        with self.assertRaisesRegex(ValueError, "restore the original"):
            pg.install(call, self.args, record, None, self.node, None)
        with self.assertRaisesRegex(ValueError, "binding changed"):
            pg.install(call, self.args, record, None, dict(self.node, uid="new"), None)
