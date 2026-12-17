"""Verify the actual OpenSSL Ed25519 output used for regional status reporting."""
import importlib.util
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("report", Path(__file__).with_name("ha-region-report.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class Report(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = self.root = Path(tmp.name).resolve()
        self.key = root / "controller.pem"
        subprocess.run(["openssl", "genpkey", "-algorithm", "ed25519", "-out", self.key], check=True)
        self.key.chmod(0o600)
        site = root / "site.json"
        site.write_bytes(m.encode(dict(authority=str(root), plan="a"*64)))
        site.chmod(0o600)
        self.cfg = dict(site=str(site), key=str(self.key), manager="https://manager.example.org")
        self.event = dict(projectId="project", systemId="123", manifest="c"*64, plan="a"*64,
                          attempt="b"*32, fence="fence1", direction="region", healthy=True, verified=True,
                          oldRegionDenied=True, caughtUp=True, primary="A", standbys=["B", "C"], route="target")
        self.state = dict(config=m.hashlib.sha256(site.read_bytes()).hexdigest(), monitor=self.event.copy(),
                          phase="target", control=dict(controller="east", witness="west", term="7"),
                          attempt=self.event["attempt"], manifest=self.event["manifest"], fence="fence1")
        self.save()

    def save(self):
        path = self.root / "authority.json"
        path.write_bytes(m.encode(self.state))
        path.chmod(0o600)

    def test_signed_bytes_and_promotion(self):
        identity = m.registration(self.cfg)[0]
        self.assertEqual(len(identity), 8)
        pub = self.root / "pub"
        pub.write_bytes(bytes.fromhex("302a300506032b6570032100"+identity["publicKey"]))
        raw, signature = m.sign(self.cfg, self.event)
        self.assertEqual(json.loads(raw)["state"], "healthy")
        message = self.root / "message"
        message.write_bytes(b"SBI-HA-RECOVERY-V1\n" + raw)
        sig = self.root / "signature"
        sig.write_bytes(bytes.fromhex(signature))
        subprocess.run(["openssl", "pkeyutl", "-verify", "-rawin", "-pubin", "-keyform", "DER",
                        "-inkey", pub, "-in", message, "-sigfile", sig], check=True, stdout=subprocess.PIPE)
        self.event.update(primary="B", standbys=["C"], fenced=["A"])
        row = json.loads(m.sign(self.cfg, self.event)[0])
        self.assertEqual((row["state"], row["primary"]), ("degraded", "B"))

    def test_closed_and_wrong_attempt(self):
        self.state["phase"] = "electing"
        self.save()
        with self.assertRaises(ValueError):
            m.sign(self.cfg, self.event)
        self.event.update(route="closed")
        row = json.loads(m.sign(self.cfg, self.event)[0])
        self.assertEqual((row["state"], row["primary"], row["standbys"]), ("fenced", "", []))
        self.event.update(attempt="d"*32)
        with self.assertRaises(ValueError):
            m.sign(self.cfg, self.event)

    def test_https_receipt_must_match_observation(self):
        with patch.object(m.http.client, "HTTPSConnection") as client:
            conn = client.return_value
            response = conn.getresponse.return_value
            response.status = 200
            response.read.side_effect = lambda _: conn.request.call_args.args[2]
            m.send(self.cfg, self.event)
            args = conn.request.call_args.args
            self.assertEqual(args[:2], ("POST", "/api/ha/recoveries/project/report"))
            self.assertEqual(len(args[3]["X-HA-Signature"]), 128)
            response.read.side_effect = lambda _: b"{}"
            with self.assertRaises(KeyError):
                m.send(self.cfg, self.event)
        self.key.chmod(0o644)
        with self.assertRaises(ValueError):
            m.sign(self.cfg, self.event)


if __name__ == "__main__":
    unittest.main()
