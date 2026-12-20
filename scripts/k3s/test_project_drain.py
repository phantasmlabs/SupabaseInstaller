import json
import unittest
from unittest.mock import patch

import test_project_balance as fixtures
import project_drain as d


class DrainTests(unittest.TestCase):
    observe = fixtures.BalanceTest.observe

    def setUp(self):
        fixtures.BalanceTest.setUp(self)
        for k in ("pods","volumeattachments","persistentvolumes","deployments","statefulsets"):
            self.objects[k] = dict(items=[])
        d.balance.apply(self.args,self.worker)
        d.balance.apply(self.args,self.other)
        self.patches.clear()

    def kube(self, verb, ref, *args, body=None):
        if ref == "node/worker":
            self.assertEqual(verb,"patch")
            obj = self.nodes[1]
            ops = json.loads(body)
            self.assertEqual([x["value"] for x in ops[:2]],["worker-uid","42"])
            paused = ops[-1]["value"]
            obj["spec"]["unschedulable"]=paused
            obj["metadata"]["annotations"]={d.compute.MARK:ops[-2]["value"]} if paused else {}
            self.patches.append("park" if paused else "resume")
            return
        if verb=="delete":
            self.assertEqual((ref,args[0]),("--raw","/api/v1/nodes/worker"))
            self.assertEqual(json.loads(body)["preconditions"],dict(uid="worker-uid",resourceVersion="42"))
            del self.nodes[1]
            return
        return fixtures.BalanceTest.kube(self,verb,ref,*args)

    def test_nonlast_worker_retries_and_pinned_delete(self):
        self.assertTrue(d.preflight(self.args,self.worker))
        self.assertFalse(self.patches)
        self.assertTrue(d.drain(self.args,self.worker))
        self.assertTrue(d.drain(self.args,self.worker))
        self.assertEqual(self.patches,["park","deployment/shop-rest","deployment/shop-functions"])
        self.nodes[1]["status"]["conditions"][0]["status"]="Unknown"
        self.assertTrue(d.finish(self.args,self.worker))
        self.assertEqual([n["metadata"]["name"] for n in self.nodes],["anchor","more"])

    def test_partial_restart_and_hpa(self):
        fixtures.BalanceTest.enable_hpa(self,3,4,5)
        call,pair,seats,_,_=d._check(self.args,self.worker)
        d._park(call,self.args,self.worker,True)
        d._move(call,self.args,"rest",pair,seats,{})
        d.drain(self.args,self.worker)
        self.assertEqual(self.patches,["park","deployment/shop-rest","deployment/shop-functions"])
        self.assertTrue(d.rollback(self.args,self.worker))
        for role in d.balance.ROLES:
            self.assertEqual(self.objects["deployment/shop-"+role]["spec"]["replicas"],4)
            self.assertEqual(self.objects["horizontalpodautoscaler/shop-"+role]["spec"]["minReplicas"],3)
        self.assertFalse(self.nodes[1]["spec"]["unschedulable"])

    def test_rollout_failure_resumes(self):
        with patch.object(d.balance,"_wait",side_effect=[None,ValueError("not ready"),None,None]),self.assertRaisesRegex(ValueError,"not ready"):
            d.drain(self.args,self.worker)
        self.assertFalse(self.nodes[1]["spec"]["unschedulable"])
        self.assertTrue(d.preflight(self.args,self.worker))

    def test_reject_foreign_volume_and_identity(self):
        for item in [dict(self.worker,uid="changed"),dict(name="anchor",ip=self.args.server,uid="anchor-uid")]:
            with self.assertRaises(ValueError):
                d.drain(self.args,item)
        self.nodes[1]["status"]["volumesInUse"]=["not-empty"]
        with self.assertRaisesRegex(ValueError,"volume"):
            d.preflight(self.args,self.worker)
        self.assertFalse(self.patches)

    def test_never_delete_reporting_worker(self):
        d.drain(self.args,self.worker)
        with patch.object(d.time,"monotonic",side_effect=[0,91]),self.assertRaisesRegex(ValueError,"still reporting"):
            d.finish(self.args,self.worker)
        self.assertEqual(len(self.nodes),3)

    def test_empty_legacy_worker_and_foreign_constraint(self):
        d.balance.rollback(self.args,self.other)
        d.balance.rollback(self.args,self.worker)
        self.patches.clear()
        self.objects["statefulsets"]["items"] = [dict(metadata=dict(uid="foreign"),spec=dict(
            template=dict(spec=dict(nodeName="worker"))))]
        with self.assertRaisesRegex(ValueError,"bound"):
            d.preflight(self.args,self.worker)
        self.objects["statefulsets"]["items"] = []
        d.drain(self.args,self.worker)
        d.rollback(self.args,self.worker)
        self.assertEqual(self.patches,["park","resume"])
