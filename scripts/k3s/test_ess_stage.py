import subprocess
import unittest
from unittest.mock import patch

import compute
import ess_stage


class TransferTest(unittest.TestCase):
    @patch.object(ess_stage, "verify")
    @patch.object(subprocess, "Popen")
    @patch.object(subprocess, "run")
    def test_retry_and_failure(self, run, popen, verify):
        args = (["ssh", "root@10.0.0.2"], "i-123", "a"*64)
        run.return_value.stdout = b""
        ess_stage.stage(*args)
        self.assertIn("instance-id", run.call_args.args[0][-1])
        popen.assert_not_called()
        run.return_value.stdout = b"fresh\n"
        src = popen.return_value.__enter__.return_value
        src.wait.return_value = 0
        ess_stage.stage(*args)
        self.assertIn("bundle.py", run.call_args.args[0][-1])
        self.assertIs(run.call_args.kwargs["stdin"], src.stdout)
        src.wait.return_value = 1
        with self.assertRaisesRegex(ValueError, "incomplete"):
            ess_stage.stage(*args)

    @patch.object(compute, "credentials", return_value=b"test")
    @patch.object(ess_stage, "stage", side_effect=subprocess.TimeoutExpired("ssh", 5))
    @patch.object(subprocess, "run")
    def test_no_token_when_identity_or_stage_fails(self, run, stage, credentials):
        cfg = dict(server="https://internal:6443", digest="a"*64, identityFile="/id", knownHosts="/hosts")
        name = compute.ess.ESS.node_name("i-123")
        with self.assertRaisesRegex(ValueError, "wrong ESS target"):
            compute.join_worker(cfg, name, "10.0.0.2", stage_instance="i-456")
        stage.assert_not_called()
        with self.assertRaises(compute.BootstrapUncertain):
            compute.join_worker(cfg, name, "10.0.0.2", stage_instance="i-123")
        self.assertIn("-oStrictHostKeyChecking=yes", stage.call_args.args[0])
        run.assert_not_called()

    @patch.object(subprocess, "Popen")
    def test_no_archive_before_both_checks_pass(self, popen):
        import threading
        probe = threading.Event()
        def local(*args):
            self.assertTrue(probe.wait(3))
            raise ValueError("corrupt bundle")
        def remote(*args, **kwargs):
            probe.set()
            return subprocess.CompletedProcess([], 0, b"fresh\n")
        with patch.object(ess_stage,"verify",side_effect=local), patch.object(subprocess,"run",side_effect=remote):
            with self.assertRaisesRegex(ValueError,"corrupt bundle"):
                ess_stage.stage(["ssh"], "i-123", "a"*64)
        popen.assert_not_called()

    @patch.object(compute, "credentials", return_value=b"test")
    @patch.object(ess_stage, "stage")
    @patch.object(subprocess, "run")
    def test_fast_connection_is_private_and_scoped_to_one_join(self, run, stage, credentials):
        from pathlib import Path
        cfg = dict(server="https://internal:6443", digest="a"*64, identityFile="/id", knownHosts="/hosts")
        name = compute.ess.ESS.node_name("i-123")
        paths = []
        def check(cmd,*args):
            path, = (Path(s.split("=",1)[1]) for s in cmd if s.startswith("-oControlPath="))
            self.assertEqual(path.parent.stat().st_mode & 0o777, 0o700)
            self.assertIn("-oStrictHostKeyChecking=yes",cmd)
            self.assertIn("-oControlMaster=auto",cmd)
            paths.append(path)
        stage.side_effect = check
        for _ in range(2):
            compute.join_worker(cfg,name,"10.0.0.2",stage_instance="i-123",worker_bundle=(Path("/tmp"),"b"*64))
            self.assertEqual(stage.call_args.args[0],run.call_args.args[0][:-1])
            self.assertFalse(paths[-1].parent.exists())
        self.assertNotEqual(*paths)
