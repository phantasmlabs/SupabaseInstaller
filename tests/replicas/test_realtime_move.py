"""A passing handoff must retire the old service before opening the new gate."""
import sys
import unittest
from pathlib import Path
from unittest.mock import Mock

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts/ha-lab"))
from fixture import Failure
from session_failover import check_handoff, check_seats


class Moves(unittest.TestCase):
    def test_handoff_requires_gap_and_reuse(self):
        lab = Mock()
        lab.d.run.side_effect = ["seed 1\nclosed 2", "", "reuse 10000002"]
        self.assertEqual(check_handoff(lab, "pg-c")["handoffGapMs"], 10)
        for records in (["seed 1", "", "reuse 3"], ["seed 1\nclosed 3", "", "reuse 3"],
                        ["seed 1\nclosed 3", "", "reuse 2"], ["seed 1\nclosed 2", "", "seed 3"],
                        ["seed 1\nclosed 2", "reuse 4", "reuse 3"]):
            lab.d.run.side_effect = records
            with self.assertRaises(Failure):
                check_handoff(lab, "pg-c")

    def test_fail_closed(self):
        lab = Mock()
        lab.lock.return_value = "pg-b"
        lab.role.return_value = "primary"
        lab.d.containers = {k + seat: k + seat for k in ("rt-", "app-") for seat in "abc"}
        lab.d.state.side_effect = lambda role: "exited" if role == "app-a" else "running"
        lab.d.run.side_effect = lambda role, *args: "0" if role == "rt-b" else "111"
        lab.sql.side_effect = lambda role, sql: "t" if "rolsuper" in sql else "1" if role == "pg-b" else "0"
        snapshot = dict(lab.d.containers)
        self.assertEqual(check_seats(lab, "pg-b", snapshot), "rt-b")
        lab.sql.side_effect = lambda role, sql: "t" if "rolsuper" in sql else "1"
        with self.assertRaisesRegex(Failure, "lock"):
            check_seats(lab, "pg-b", snapshot)
        lab.d.run.side_effect = lambda *_: "0"
        with self.assertRaisesRegex(Failure, "port"):
            check_seats(lab, "pg-b", snapshot)
        lab.d.containers["app-a"] = "changed"
        with self.assertRaisesRegex(Failure, "replaced"):
            check_seats(lab, "pg-b", snapshot)
