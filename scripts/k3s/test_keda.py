import hashlib
import json
import subprocess
import unittest
from unittest.mock import patch

import keda


class KedaInstallTest(unittest.TestCase):
    def setUp(self):
        self.calls = []
        self.found = []

    def call(self, *args, body=None):
        self.calls.append((args, body))
        if args[0] == "get":
            return json.dumps({"kind": "List", "items": self.found}).encode()
        return b""

    def test_only_pinned_manifest(self):
        with self.assertRaisesRegex(ValueError, keda.VERSION):
            keda.render(b"apiVersion: v1\nkind: Namespace")
        source = b"---\n".join(
            f"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  labels:\n    tag: test\n"
            f"spec:\n        image: {image}\n        imagePullPolicy: Always\n".encode()
            for image in keda.IMAGES)
        with patch.object(keda, "SHA256", hashlib.sha256(source).hexdigest()):
            data = keda.render(source)
            self.assertEqual(data.count(b"imagePullPolicy: Never"), 3)
            self.assertEqual(data.count(keda.OWNER.encode()), 3)
            with self.assertRaises(ValueError):
                keda.render(source + b"changed")

    def test_empty_kubectl_output_on_fresh_install(self):
        def fresh(*args, body=None):
            self.calls.append((args, body))
            return b""
        keda.install(fresh, b"verified")
        self.assertEqual(self.calls[1][0][0], "apply")

    def test_single_foreign_object(self):
        def one(*args, body=None):
            self.assertEqual(args[0], "get")
            return b'{"kind":"Namespace","metadata":{"name":"keda"}}'
        with self.assertRaisesRegex(ValueError, "refusing to adopt"):
            keda.install(one, b"checked")

    def test_refuses_foreign_apiservice(self):
        self.found = [{"kind": "APIService", "metadata": {"name": "v1beta1.external.metrics.k8s.io"}}]
        with self.assertRaisesRegex(ValueError, "refusing to adopt"):
            keda.install(self.call, b"test")
        self.assertEqual(len(self.calls), 1)

    def test_refuses_terminating_objects(self):
        self.found = [{"kind": "Namespace", "metadata": {"name": "keda", "deletionTimestamp": "now",
                                                       "labels": {keda.OWNER: keda.VERSION}}}]
        with self.assertRaisesRegex(ValueError, "refusing to adopt"):
            keda.install(self.call, b"test")
        self.assertEqual(len(self.calls), 1)

    def test_install_and_resume(self):
        for found in ([], [{"kind": "Deployment", "metadata": {"labels": {keda.OWNER: keda.VERSION}}}]):
            self.found = found
            self.calls.clear()
            keda.install(self.call, b"checked")
            preflight, apply, *health = self.calls
            self.assertEqual(preflight[1], b"checked")
            self.assertEqual(apply[1], b"checked")
            self.assertEqual(apply[0][:2], ("apply", "--server-side"))
            self.assertNotIn("--force-conflicts", apply[0])
            self.assertEqual(len(health), 5)
            self.assertIn("apiservice/v1beta1.external.metrics.k8s.io", health[-1][0])

    def test_explicit_kubeconfig(self):
        with self.assertRaises(ValueError):
            keda.kubectl("relative")
        with patch("keda.subprocess.run", return_value=subprocess.CompletedProcess([], 1, b"", b"private")) as run:
            with self.assertRaisesRegex(ValueError, "check cluster") as err:
                keda.kubectl("/secure/config")("wait", "crd")
            self.assertNotIn("private", str(err.exception))
            self.assertEqual(run.call_args.args[0][:3], ["kubectl", "--kubeconfig", "/secure/config"])


if __name__ == "__main__":
    unittest.main()
