import subprocess
import unittest
from unittest.mock import Mock, patch

import p8_control as control


class ControlBootTests(unittest.TestCase):
    @patch.object(control, "docker", return_value='{"Running":true}')
    @patch.object(control.subprocess, "run")
    def test_no_exec_before_cgroup_setup(self, logs, docker):
        logs.return_value.stdout = b"starting"
        self.assertFalse(control.runtime_ready("server"))
        logs.return_value.stdout = b"containerd is now running"
        self.assertTrue(control.runtime_ready("server"))
        logs.return_value.stdout += b"failed to enable controller"
        with self.assertRaises(RuntimeError):
            control.runtime_ready("server")
        for call in docker.call_args_list:
            self.assertEqual(call.args[0], "inspect")
        for call in logs.call_args_list:
            self.assertEqual(call.args[0], ["docker", "logs", "server"])

    def test_no_retries_after_kill(self):
        check = Mock(side_effect=subprocess.CalledProcessError(137, "kubectl"))
        with self.assertRaises(subprocess.CalledProcessError):
            control.wait(check)
        check.assert_called_once()

    def test_restored_lease_is_not_fresh(self):
        boot = "2026-12-16T06:08:40.191480135Z"
        self.assertFalse(control.fresh_lease("", boot))
        self.assertFalse(control.fresh_lease("2026-12-16T06:08:40.191480Z", boot))
        self.assertTrue(control.fresh_lease("2026-12-16T06:08:40.2Z", boot))
