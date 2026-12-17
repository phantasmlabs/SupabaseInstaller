import json
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import workloads


class Workloads(unittest.TestCase):
    def render(self, **kwargs):
        doc = workloads.render("staging", "my-api", "db-v4", **kwargs)
        self.assertEqual((doc["apiVersion"], doc["kind"]), ("v1", "List"))
        self.assertEqual(len(doc["items"]), 5)
        return doc["items"]

    def test_kubernetes_bindings(self):
        config, rest_service, rest, fn_service, fn = self.render(rest_replicas=3, functions_replicas=2)
        self.assertTrue(config["immutable"])
        self.assertEqual(config["kind"], "ConfigMap")
        self.assertIn("new Set([])", config["data"]["main.index.ts"])
        for service, deploy, suffix, count, port, probe_port, live, ready in [
            (rest_service, rest, "rest", 3, 3000, 3001, "/live", "/ready"),
            (fn_service, fn, "functions", 2, 9000, 9000, "/health", "/health"),
        ]:
            self.assertEqual((service["kind"], deploy["kind"]), ("Service", "Deployment"))
            self.assertEqual(service["metadata"], deploy["metadata"])
            self.assertEqual(service["metadata"]["name"], "my-api-" + suffix)
            self.assertEqual(service["metadata"]["namespace"], "staging")
            self.assertEqual(service["spec"]["type"], "ClusterIP")
            self.assertEqual(service["spec"]["ports"], [{"port": port, "name": "http", "targetPort": "http"}])
            spec = deploy["spec"]
            self.assertEqual(spec["replicas"], count)
            self.assertEqual(spec["strategy"]["rollingUpdate"], {"maxUnavailable": 0, "maxSurge": 1})
            selector = service["spec"]["selector"]
            self.assertEqual(selector, spec["selector"]["matchLabels"])
            self.assertEqual(selector, spec["template"]["metadata"]["labels"])
            pod = spec["template"]["spec"]
            self.assertFalse(pod["automountServiceAccountToken"])
            self.assertTrue(pod["securityContext"]["runAsNonRoot"])
            container, = pod["containers"]
            self.assertEqual(container["imagePullPolicy"], "Never")
            self.assertEqual(container["ports"][0]["containerPort"], port)
            for key, path in (("startupProbe", live), ("livenessProbe", live), ("readinessProbe", ready)):
                self.assertEqual(container[key]["httpGet"], {"path": path, "port": probe_port})
            env = {e["name"]: e for e in container["env"]}
            if suffix == "rest":
                self.assertEqual(env["PGRST_DB_URI"]["valueFrom"]["secretKeyRef"],
                                 {"name": "db-v4", "key": "PGRST_DB_URI"})
                self.assertEqual(pod["volumes"][0]["secret"]["items"], [{"key": "pg-ca.crt", "path": "pg-ca.crt"}])
                self.assertEqual(container["volumeMounts"][0]["mountPath"], "/etc/pg-ca.crt")
                key = "PGRST_JWT_SECRET"
            else:
                self.assertNotIn("PGRST_DB_URI", json.dumps(pod))
                self.assertEqual(pod["volumes"][0]["configMap"]["name"], config["metadata"]["name"])
                key = "HA_EDGE_JWT_SECRET"
            self.assertEqual(env[key]["valueFrom"]["secretKeyRef"], {"name": "db-v4", "key": "PGRST_JWT_SECRET"})
        self.assertNotEqual(rest_service["spec"]["selector"], fn_service["spec"]["selector"])

    def test_pool_tiers(self):
        for limit, wait, idle in ((1, "4", "30"), (7, "4", "30"), (8, "2", "15"), (16, "1", "10")):
            deploy = self.render(pool=limit)[2]
            container = deploy["spec"]["template"]["spec"]["containers"][0]
            env = {e["name"]: e.get("value") for e in container["env"]}
            self.assertEqual(env["PGRST_DB_POOL"], str(limit))
            self.assertEqual(env["PGRST_DB_POOL_ACQUISITION_TIMEOUT"], wait)
            self.assertEqual(env["PGRST_DB_POOL_MAX_IDLETIME"], idle)

    def test_versioned_modules_and_stable_service(self):
        with tempfile.TemporaryDirectory() as tmp:
            fn = Path(tmp) / "echo"
            fn.mkdir()
            (fn / "index.ts").write_text('import "./helper.ts"')
            helper = fn / "helper.ts"
            helper.write_text("export const v = 1")
            before = self.render(functions_dir=tmp)
            self.assertEqual(before, self.render(functions_dir=tmp))
            self.assertIn('new Set(["echo"])', before[0]["data"]["main.index.ts"])
            self.assertEqual(before[0]["data"]["echo.helper.ts"], helper.read_text())
            container = before[-1]["spec"]["template"]["spec"]["containers"][0]
            mounts = {m["subPath"]: m["mountPath"] for m in container["volumeMounts"] if "subPath" in m}
            self.assertEqual(set(mounts), set(before[0]["data"]))
            self.assertEqual(mounts["echo.helper.ts"], "/home/deno/functions/echo/helper.ts")
            helper.write_text("export const v = 2")
            after = self.render(functions_dir=tmp)
            self.assertNotEqual(before[0]["metadata"]["name"], after[0]["metadata"]["name"])
            self.assertNotEqual(before[-1], after[-1])
            self.assertEqual(before[1:-1], after[1:-1])

    def test_invalid_names_and_limits(self):
        for index, bad in [(0, "A"), (1, "1fn"), (1, "x" * 44), (2, ""), (2, "../path")]:
            values = ["prod", "project", "secret"]
            values[index] = bad
            with self.assertRaises(ValueError):
                workloads.render(*values)
        for args in ({"rest_replicas": 0}, {"functions_replicas": 101}, {"pool": True}, {"pool": 100001}):
            with self.assertRaises(ValueError):
                self.render(**args)

    def test_source_contract(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in ["health", "main", "echo"]:
                fn = root / name
                fn.mkdir()
                code = fn / "index.ts"
                code.write_text("x")
                if name == "echo":
                    break
                with self.assertRaises(ValueError):
                    self.render(functions_dir=root)
                code.unlink()
                fn.rmdir()
            for bad in [b"", b" ", b"\x00", b"\xff", b"x" * 16385]:
                code.write_bytes(bad)
                with self.assertRaises(ValueError):
                    self.render(functions_dir=root)
            code.write_bytes(b"x" * 16384)
            self.render(functions_dir=root)
            extra = fn / "helper.ts"
            extra.write_text("x")
            with self.assertRaises(ValueError):
                self.render(functions_dir=root)
            code.write_text("x")
            extra.unlink()
            extra.symlink_to(code)
            with self.assertRaises(ValueError):
                self.render(functions_dir=root)

    def test_authenticated_worker_and_images_match_ha(self):
        base = HERE.parents[1] / "internal" / "haapps"
        src = (base / "functions.go").read_text() + (base / "jwt.go").read_text()
        parts = ("workerStart", "jwtVerifier", "workerServe", "jwtGuard", "workerFetch")
        script = "".join(re.search("const " + key + r" = (?:edgePrelude \+ )?`([^`]+)`", src).group(1)
                         for key in parts)
        self.assertEqual(script, workloads.DISPATCHER)
        runner = (base / "runner.go").read_text()
        for image in (workloads.REST_IMAGE, workloads.FUNCTIONS_IMAGE):
            self.assertIn('"' + image + '"', runner)

    def test_cli(self):
        args = [sys.executable, str(HERE / "workloads.py"), "render", "--namespace", "staging",
                "--name", "my-api", "--secret", "db-v4"]
        self.assertEqual(json.loads(subprocess.check_output(args))["items"], self.render())
        bad = subprocess.run(args + ["--pool", "0"], capture_output=True)
        self.assertNotEqual(bad.returncode, 0)
        self.assertFalse(bad.stdout)


if __name__ == "__main__":
    unittest.main()
