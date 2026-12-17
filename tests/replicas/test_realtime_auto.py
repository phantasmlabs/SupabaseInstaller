"""The auto-recovery lab may observe a restart, never perform one after injection."""
from pathlib import Path
import sys
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts/ha-lab"))
import session_failover as session
from fixture import Failure


class AutomaticRecovery(unittest.TestCase):
    def setUp(self):
        self.d = Mock()
        self.d.containers = {"rt-a": "owned"}

    def test_inspect_only_after_arming(self):
        self.d.command.side_effect = ["owned", "on-failure 20 running false 0",
                                      "on-failure 20 restarting false 1",
                                      "on-failure 20 running false 2"]
        ident = session.arm_realtime(self.d)
        with patch.object(session.time, "sleep"):
            result = session.observe_realtime(self.d, ident)
        self.assertEqual(result["restartCount"], 2)
        self.assertEqual([c.args[0] for c in self.d.command.call_args_list],
                         ["update", "inspect", "inspect", "inspect"])
        self.d.act.assert_not_called()

    def test_rejected_observations(self):
        for status in ("always 20 running false 1", "on-failure 20 running true 1",
                       "on-failure 20 exited false 20", "on-failure 20 running false -1"):
            with self.subTest(status=status), self.assertRaises(Failure):
                self.d.command.return_value = status
                session.observe_realtime(self.d, "owned")
        with self.assertRaises(Failure):
            session.observe_realtime(self.d, "replacement")
        self.d.act.assert_not_called()

    def test_no_restart_is_not_an_automatic_recovery(self):
        self.d.command.return_value = "on-failure 20 running false 0"
        with patch.object(session.time, "monotonic", side_effect=[0, 46]), self.assertRaises(Failure):
            session.observe_realtime(self.d, "owned")
        self.d.act.assert_not_called()
