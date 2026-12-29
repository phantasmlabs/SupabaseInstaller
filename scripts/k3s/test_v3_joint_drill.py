import unittest
from unittest.mock import Mock
from pathlib import Path
from tempfile import TemporaryDirectory

from v3_joint_drill import Drill, latest


class JointDrill(unittest.TestCase):
    def test_latest_never_falls_back_on_conflicting_receipt(self):
        with TemporaryDirectory() as tmp:
            policy = Mock(catalog=Path(tmp))
            for name in ("a"*32,"b"*32):
                (policy.catalog/name).mkdir()
            policy.point.side_effect = [dict(point="a"*32,target="2026-12-22T00:00:00Z"),ValueError()]
            with self.assertRaises(ValueError):
                latest(policy)

    def test_no_namespace_cleanup_after_uid_conflict(self):
        drill = Drill("a"*32,{})
        drill.call = Mock(return_value=b'{"metadata":{"uid":"other"}}')
        drill.uid = "original"
        with self.assertRaises(ValueError):
            drill.cleanup()
        self.assertEqual(drill.call.call_count,1)
        self.assertEqual(drill.call.call_args.args[0],"get")

    def test_time_evidence(self):
        report = dict(simulatedFailureAt="2026-12-22T00:01:00Z",lastConfirmedAt="2026-12-22T00:00:45Z")
        drill = Drill("a"*32,report)
        refs = dict(lastConfirmedAt="2026-12-22T00:00:15Z",rows=1,sessions=1,
                    rowsSHA256="a"*64,sessionsSHA256="b"*64)
        doc = dict(target="2026-12-22T00:00:20Z",inventory=dict(references=refs),functionVersion="c"*64)
        drill.validate(doc)
        self.assertEqual(report["rpoSeconds"],40)
        self.assertEqual(report["transactionGapSeconds"],30)
        refs["lastConfirmedAt"] = "2026-12-22T00:00:25Z"
        with self.assertRaises(ValueError):
            drill.validate(doc)
