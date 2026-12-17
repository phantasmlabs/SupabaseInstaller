import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import core_fence as f


class Management(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name)/"management.json"
        self.node = dict(uid="node-uid",name="node",ip="10.0.0.1")
        self.path.write_text(json.dumps({"node-uid":dict(name="node",ip="10.0.0.1",managementHost="10.1.0.1",
            identityFile="/private/key",knownHosts="/private/known")}))
        self.path.chmod(0o600)

    @patch.object(f.subprocess, "run")
    def test_ssh_binding(self, run):
        transport = f.management(self.path)
        with self.assertRaisesRegex(ValueError,"binding"):
            transport(dict(self.node,ip="10.0.0.2"),[],b"script")
        run.assert_not_called()
        run.return_value.stdout = b"receipt"
        self.assertEqual(transport(self.node,["args"],b"script"),b"receipt")
        cmd = run.call_args.args[0]
        self.assertIn("root@10.1.0.1",cmd)
        self.assertIn("-oHostKeyAlias=node-uid",cmd)
        self.assertIn("-oStrictHostKeyChecking=yes",cmd)
        self.assertEqual(run.call_args.kwargs["input"],b"script")
        run.side_effect = subprocess.TimeoutExpired("ssh",90)
        with self.assertRaisesRegex(ValueError,"not confirmed"):
            transport(self.node,[],b"script")

    def test_reject_mutable_mapping(self):
        self.path.chmod(0o666)
        with self.assertRaisesRegex(ValueError,"trusted"):
            f.management(self.path)

    def test_confirmation_requires_retired_owner_and_no_pid(self):
        root = self.path.parent
        (root/"retired").write_text("owner")
        (root/"retirement").write_text("nonce")
        (root/"data").mkdir()
        def invoke():
            return subprocess.run(["sh","-s","--",str(root),"owner","container","system","nonce"],
                input="crictl() { return 0; }\n"+f.RETIRE,text=True,capture_output=True,timeout=5)
        self.assertEqual(invoke().stdout.strip(),"nonce")
        (root/"retirement").write_text("another-generation")
        self.assertNotEqual(invoke().returncode,0)
        (root/"owner").write_text("owner")
        self.assertNotEqual(invoke().returncode,0)
