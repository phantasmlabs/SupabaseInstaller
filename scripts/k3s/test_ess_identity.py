import base64
import hashlib
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import ess_identity as identity


class SignedWorker(unittest.TestCase):
    def test_connect_timeout_is_pending_then_uses_fresh_proof(self):
        from unittest.mock import MagicMock
        conn = MagicMock()
        conn.__enter__.return_value.recv.return_value = b"proof\n"
        with patch.object(identity.socket, "create_connection", side_effect=[TimeoutError(), conn]), \
                patch.object(identity.time, "sleep"), patch.object(identity, "verify", return_value="pin") as verify:
            self.assertEqual(identity.fetch("i-host", "10.0.0.2", "region", "123"), "pin")
            verify.assert_called_once()
        with patch.object(identity.socket, "create_connection", side_effect=TimeoutError()), \
                patch.object(identity.time, "monotonic", side_effect=[0,6]):
            with self.assertRaises(ConnectionError):
                identity.fetch("i-host", "10.0.0.2", "region", "123")

    def test_render(self):
        script = base64.b64decode(identity.userdata("10.0.1.44"))
        self.assertIn(b'ANCHOR = "10.0.1.44"', script)
        self.assertNotIn(b"@ANCHOR@", script)
        self.assertLess(len(script), 32768)
        subprocess.run(["bash", "-n"], input=script, check=True)
        for ip in ("127.0.0.1", "100.100.100.200", "10.0.1.1\nexit"):
            with self.assertRaises(ValueError):
                identity.userdata(ip)

    def test_signed_binding(self):
        nonce = "a"*32
        key = base64.b64encode(b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00 "+bytes(32)).decode()
        target = {"instance-id": "i-test", "private-ipv4": "10.0.0.2",
                  "region-id": "cn-test", "owner-account-id": "123"}
        doc = json.dumps(target)
        audience = hashlib.sha256(("sbi-ess-v1:"+nonce+":"+key).encode()).hexdigest()
        content = doc[:-1]+',"audience":"'+audience+'"}'
        with tempfile.TemporaryDirectory() as folder:
            cert = Path(folder)/"cert.pem"
            secret = Path(folder)/"key.pem"
            subprocess.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-subj","/CN=test",
                            "-keyout",str(secret),"-out",str(cert)],check=True,capture_output=True)
            der = subprocess.check_output(["openssl","x509","-in",str(cert),"-outform","DER"])
            sig = subprocess.check_output(["openssl","smime","-sign","-binary","-signer",str(cert),
                                           "-inkey",str(secret),"-outform","DER"],input=content.encode())
            fields = dict(key=key,document=doc,signature=base64.b64encode(sig).decode())
            response = json.dumps(fields)
            with self.assertRaises(ValueError):
                identity.verify(response, nonce, target)
            with patch.object(identity,"CERT",cert), patch.object(identity,"CERT_HASH",hashlib.sha256(der).hexdigest()):
                self.assertEqual(identity.verify(response, nonce, target), "ssh-ed25519 "+key)
                for field in target:
                    with self.assertRaises(ValueError):
                        identity.verify(response, nonce, {**target,field:"other"})
                for bad, challenge in ((fields,"b"*32), (dict(fields,key=key[:-1]+"B"),nonce),
                                       (dict(fields,document=doc.replace("test","other")),nonce), ({},nonce)):
                    with self.assertRaises(ValueError):
                        identity.verify(json.dumps(bad),challenge,target)
