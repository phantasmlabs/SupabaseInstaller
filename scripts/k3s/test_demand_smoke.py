"""The disposable HPA drill must distinguish ready replicas from actual traffic."""
import json
import unittest
from unittest.mock import Mock, patch

from demand_smoke import Drill


class BackendTraffic(unittest.TestCase):
    def run_probe(self, counts, ready=("a","b")):
        drill=object.__new__(Drill)
        drill.initial={"one":("meter-1","u1","ip1"),"two":("meter-2","u2","ip2")}
        drill.endpoints=Mock(return_value=drill.initial)
        def call(action,name,*args,**kwargs):
            if action=="get":
                return json.dumps(dict(items=[dict(status=dict(podIP=ip,conditions=[
                    dict(type="Ready",status="True")])) for ip in ready])).encode()
            hosts=[dict(address=dict(socket_address=dict(address=ip)),
                        stats=[dict(name="rq_total",value=value)]) for ip,value in counts[name].items()]
            body=json.dumps(dict(cluster_statuses=[dict(name="rest",host_statuses=hosts)])).encode()
            # kubectl may remove the trailing chunk delimiter.
            return b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"+(
                b"%x\r\n"%len(body))+body+b"\r\n0"
        drill.call=call
        drill.traffic(("rest",))

    def test_aggregate_per_backend(self):
        with patch("builtins.print") as output:
            self.run_probe({"pod/meter-1":{"a":3,"b":0},"pod/meter-2":{"a":1,"b":2}})
            self.assertEqual(output.call_args.args[-1],[2,4])

    def test_reject_idle_stale_or_unready_backend(self):
        for ready,second in [(("a","b"),0),(("a","c"),1),(("a",),1)]:
            with self.subTest(ready=ready,second=second),self.assertRaises(ValueError):
                self.run_probe({"pod/meter-1":{"a":1,"b":0},"pod/meter-2":{"a":1,"b":second}},ready)


class SignalConvergence(unittest.TestCase):
    def test_missing_is_not_idle(self):
        drill=object.__new__(Drill)
        drill.call=Mock(side_effect=RuntimeError("unavailable"))
        self.assertIsNone(drill.signal(settled=True))
        with self.assertRaises(RuntimeError):
            drill.signal()

    def test_require_current_ready_uid_before_idle(self):
        drill=object.__new__(Drill)
        for uid,value,expected in [("old","0",None),("current","1",1),("current","0",0)]:
            with self.subTest(uid=uid,value=value):
                metric=dict(items=[dict(describedObject=dict(uid=uid),value=value)])
                pod=dict(metadata=dict(uid="current"),status=dict(conditions=[dict(type="Ready",status="True")]))
                drill.call=Mock(side_effect=[json.dumps(metric),json.dumps(dict(items=[pod]))])
                self.assertEqual(drill.signal(settled=True),expected)
