import unittest
from unittest.mock import Mock, patch
import ess_peak as peak


class Peak(unittest.TestCase):
    def test_windows(self):
        before = (1, {"a": 3, "b": 5}, 100, 10)
        self.assertEqual(peak.burst(before,(3,{"a":903,"b":105},300,60),400),(True,500,75))
        self.assertFalse(peak.burst(before,(3,{"a":903,"b":105},300,70),400)[0])
        self.assertFalse(peak.burst(before,(3,{"a":303,"b":105},300,30),400)[0])
        for row in [(9,{"a":903,"b":105},300,30),(3,{"a":903,"b":0},300,30),
                    (3,{"a":903,"c":105},300,30),(3,{"a":903,"b":105},100,30)]:
            with self.assertRaises(ValueError):
                peak.burst(before,row,400)

    @patch.object(peak.nodes, "discover")
    @patch.object(peak, "threshold",return_value=400)
    @patch.object(peak, "counters")
    def test_only_fresh_sustained_demand(self, read, limit, discover):
        read.side_effect=[(i,{"a":i*800,"b":0},i*100,i*10) for i in range(4)]
        pool=Mock(data=dict(workers=[],pending=None,history={}),cfg=dict(anchor=dict(name="a",uid="u",ip="10.0.0.1")))
        discover.return_value=[dict(pool.cfg["anchor"], ready=True,control=True,schedulable=True)]
        detector=peak.Detector(Mock(),"ns","shop")
        for i in range(2):
            detector.tick(pool,1000+i)
        pool.reserve.assert_not_called()
        pool.tick.return_value = dict(action="hold")
        self.assertEqual(detector.tick(pool,1002), dict(action="hold"))
        pool.tick.assert_called_once_with(1002)
        pool.reserve.assert_not_called()
        pool.advance.assert_not_called()

    @patch.object(peak.nodes, "verify", return_value={"schedulable":True})
    @patch.object(peak, "threshold")
    @patch.object(peak.autoscale, "get")
    def test_no_eviction_below_three(self,get,threshold,verify):
        get.return_value=dict(spec=dict(replicas=2),status={})
        call=Mock()
        self.assertFalse(peak.spread(call,"ns","shop",dict(name="n",ip="10.0.0.2",uid="u"),"a"))
        call.assert_not_called()

    def test_same_peak_rejects_late_idle_and_audit_mismatch(self):
        import json
        from pathlib import Path
        import tempfile
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            logs = [json.dumps(dict(n=n, writes=1)) for n in [12,96,192,384,768,1536,12]]
            (root/"demand.log").write_text("\n".join(logs + ["AUDIT 7|0|7","CLEAN"]))
            (root/"demand.times").write_text("\n".join(str(n*10) for n in range(1,10)))
            for start, increment, count, expected in [(12,20000,8,True),(61,20000,8,False),
                                                       (12,0,8,False),(12,20000,1,False)]:
                (root/"traffic.log").write_text("".join(
                    f"{start+i} 80 {count} {i*increment} {i*increment}\n" for i in range(4)))
                self.assertEqual(peak.same_peak(root)["shared"],expected)
            (root/"demand.log").write_text("\n".join(logs + ["AUDIT 7|1|7","CLEAN"]))
            with self.assertRaises(ValueError):
                peak.same_peak(root)
