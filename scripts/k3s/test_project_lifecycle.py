import json
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import project_lifecycle as lifecycle
import project_node_guard
import project_control


class Lifecycle(unittest.TestCase):
    def setUp(self):
        self.args = SimpleNamespace(namespace="prod", namespace_uid="ns", project="shop",
                                    operation="a"*32, cluster="east")
        self.identity = ("ns", "database", self.args.operation, "host")
        self.apps = {}
        self.items = {"hpa": [], "replicasets": [], "pods": [], "nodes": []}
        self.writes = []
        for role in lifecycle.ROLES:
            name = "shop-"+role
            meta = dict(namespace="prod", name=name, uid=name+"-uid", resourceVersion="1",
                        generation=1, annotations={lifecycle.cluster_join.OWNER:self.args.operation})
            pod = dict(containers=[dict(name=role, image="fixture", env=[dict(name="CUSTOM",value="keep")])])
            spec = dict(replicas=2, template=dict(metadata={},spec=pod))
            status = dict(observedGeneration=1, updatedReplicas=2, replicas=2, availableReplicas=2, readyReplicas=2)
            self.apps["deployment/"+name] = dict(metadata=meta, spec=spec, status=status)

    def call(self, verb, ref, *args, body=None):
        if verb == "get":
            return json.dumps(self.apps[ref] if ref in self.apps else dict(items=self.items[ref]))
        if verb == "patch" and "--dry-run=server" in args:
            return json.dumps(self.apps[ref])
        self.writes.append((verb, ref, args, json.loads(body)))

    def plan(self, op):
        return lifecycle.guard(self.args, self.call, self.identity, dict(action="lifecycleCheck", operation=op))

    def apply(self, plan):
        lifecycle.guard(self.args, self.call, self.identity,
                        dict(action="lifecycleDeploy", operation=plan["operation"], proof=plan["proof"]))

    def test_ownership_scaling_and_preview_drift(self):
        plan = self.plan("stop")
        self.assertEqual(plan["count"],5)
        self.apps["deployment/shop-rest"]["spec"]["template"]["spec"]["containers"][0]["env"].clear()
        with self.assertRaises(ValueError):
            self.apply(plan)
        self.items["hpa"] = [dict(spec=dict(scaleTargetRef=dict(name="shop-functions")))]
        with self.assertRaises(ValueError):
            self.plan("delete")
        self.apps["deployment/shop-rest"]["metadata"]["annotations"][lifecycle.cluster_join.OWNER] = "other"
        with self.assertRaises(ValueError):
            self.plan("clean")
        self.assertFalse(self.writes)

    def test_scoped_cleanup(self):
        def child(name, kind, parent, uid, phase="Failed"):
            owner = dict(controller=True, kind=kind, name=parent, uid=uid)
            return dict(metadata=dict(namespace="prod",name=name,uid=name,resourceVersion="9",
                                      ownerReferences=[owner]),status=dict(phase=phase))
        self.items["replicasets"] = [child("rs","Deployment","shop-rest","shop-rest-uid")]
        self.items["pods"] = [child("old","ReplicaSet","rs","rs"),child("foreign","ReplicaSet","rs","other"),
                              child("active","ReplicaSet","rs","rs","Running")]
        plan = self.plan("clean")
        self.assertEqual(plan["count"],1)
        self.assertFalse(self.writes)
        self.apply(plan)
        (verb, _, args, opts), = self.writes
        self.assertEqual((verb,args[0]),("delete","/api/v1/namespaces/prod/pods/old"))
        self.assertEqual(opts["preconditions"],dict(uid="old",resourceVersion="9"))

    def test_approved_images_only(self):
        apps=lifecycle.inventory(self.args,self.call)[0]
        for role,pair in lifecycle.workloads.APP_PAIRS.items():
            app=apps[role]["spec"]["template"]["spec"]["containers"][0]
            app.update(image=pair[0],imagePullPolicy="Never")
        with self.assertRaises(ValueError):
            self.plan("update")  # old lifecycle fallback cannot bypass the release lease
        expected={k:v[1] for k,v in lifecycle.workloads.APP_PAIRS.items()}
        self.assertEqual(lifecycle._updates(apps),expected)
        rest=apps["rest"]["spec"]["template"]["spec"]["containers"][0]
        for image in ("postgrest/postgrest:v14.1","postgrest/postgrest:v999.1","custom/rest:v14.1"):
            rest["image"]=image
            with self.assertRaises(ValueError):
                lifecycle._updates(apps)
        self.assertFalse(self.writes)

    def test_witness_requires_live_services(self):
        with patch.object(lifecycle.cluster_join, "_cluster", return_value=(self.call,[dict(role="witness")],self.identity)):
            with self.assertRaises(ValueError):
                project_node_guard.handle(self.args, dict(action="lifecycleCheck", operation="stop",control=project_control.local()))

    def test_guard_requires_the_exact_release_for_preview_and_apply(self):
        good = project_control.local()
        with patch.object(lifecycle.cluster_join,"_cluster",return_value=(self.call,[],self.identity)), \
             patch.object(lifecycle,"guard",return_value="ok") as run:
            for action in ("lifecycleCheck","lifecycleDeploy"):
                request = dict(action=action,operation="clean")
                for bad in (None,dict(good,release="0"*64),dict(good,features=["lifecycle"]),dict(good,protocol=True)):
                    with self.assertRaises(ValueError):
                        project_node_guard.handle(self.args,dict(request,control=bad))
                self.assertEqual(project_node_guard.handle(self.args,dict(request,control=good)),"ok")
                self.assertEqual(run.call_args.args[-1],request)
            self.assertEqual(run.call_count,2)

    def test_one_use_preview(self):
        console = SimpleNamespace(args=self.args,control=project_control.local())
        with patch.object(lifecycle.cluster_join, "_guard", side_effect=[dict(proof="proof"),dict(count=5)]) as guard:
            plan = lifecycle.request(console,dict(action="lifecyclePlan",operation="delete"))
            req = dict(action="lifecycleApply",operation="delete",approval=plan["approval"],confirmation="other")
            with self.assertRaises(ValueError):
                lifecycle.request(console,req)
            req["confirmation"] = "shop"
            self.assertEqual(lifecycle.request(console,req),dict(count=5))
            with self.assertRaises(ValueError):
                lifecycle.request(console,req)
            self.assertEqual(guard.call_count,2)


class IdleDenial(unittest.TestCase):
    def test_only_verified_guard_reports_capacity_and_no_token_survives(self):
        import project_runtime
        ctrl=project_control.local()
        args=SimpleNamespace()
        console=SimpleNamespace(args=args,control=ctrl)
        op="realtimeRepair"
        def local(args,action,**kw):
            return project_node_guard.handle(args,dict(kw,action=action))
        with patch.object(lifecycle.cluster_join,"_cluster",return_value=(None,[],("ns","dep","id"))), \
             patch.object(lifecycle.cluster_join,"_guard",side_effect=local), \
             patch.object(project_runtime,"handle") as backend:
            for code in ("cpu","memory","sample"):
                backend.side_effect=project_runtime.realtime_pair.IdleCapacityError(code)
                for preview in (True,False):
                    console.lifecycle_plan=(op,"old",float("inf"),"oldpin",{})
                    req=dict(action="lifecyclePlan",operation=op) if preview else dict(action="lifecycleApply",operation=op,approval="old")
                    result=lifecycle.request(console,req)
                    self.assertEqual(result,dict(operation=op,idleCDCBlocked=code))
                    self.assertIsNone(console.lifecycle_plan)
                    with self.assertRaises(ValueError):
                        lifecycle.request(console,dict(action="lifecycleApply",operation=op,approval="old"))
            with self.assertRaises(ValueError):
                local(args,"lifecycleCheck",control=dict(ctrl,release="unknown"),operation=op)
            with self.assertRaises(ValueError):
                local(args,"lifecycleCheck",control=ctrl,operation="realtimeRenew")
            for reason in ("cpu","memory","sample"):
                backend.side_effect=project_runtime.realtime_pair.MemberCapacityError(reason)
                for action in ("lifecyclePlan","lifecycleApply"):
                    console.lifecycle_plan=("realtimePair","old",float("inf"),"pin",{})
                    request=dict(action=action,operation="realtimePair")
                    if action=="lifecycleApply":
                        request["approval"]="old"
                    self.assertEqual(lifecycle.request(console,request),dict(operation="realtimePair",pairBlocked=reason))
                    self.assertIsNone(console.lifecycle_plan)
                with self.assertRaises(ValueError):
                    local(args,"lifecycleCheck",control=ctrl,operation=op)
            backend.side_effect=ValueError("identity mismatch")
            with self.assertRaises(ValueError):
                local(args,"lifecycleCheck",control=ctrl,operation=op)
