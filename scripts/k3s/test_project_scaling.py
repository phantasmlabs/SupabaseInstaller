from copy import deepcopy
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import project_scaling as scaling
from cluster_join import OWNER

POLICY = dict(scaling.DEFAULT,enabled=True)


class ScalingTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.args = SimpleNamespace(project="shop", namespace="shop-ns", namespace_uid="ns",
                                    operation="a"*32, state=Path(tmp.name))
        self.console = SimpleNamespace(args=self.args, binding={"cluster":"kube","project":"shop"})
        self.controller = scaling.Controller(self.console)
        self.identity = ["ns","db",self.args.operation,"anchor"]
        self.nodes = [dict(name="anchor",uid="uid",ip="10.0.0.1",ready=True)]
        self.deployments = {}
        self.metrics = []
        sql = patch.object(scaling.core_pg, "sql", return_value="[100,3,7,2]")
        self.sql = sql.start()
        self.addCleanup(sql.stop)
        for role in scaling.ROLES:
            name = "shop-"+role
            container = dict(name=role, resources=dict(requests={"cpu":"100m"}))
            if role == "rest":
                container["env"] = [dict(name="PGRST_DB_POOL", value="8")]
            pod = dict(nodeName="anchor",containers=[container])
            meta = dict(name=name,namespace="shop-ns",uid="uid-"+role, annotations={OWNER:self.args.operation})
            self.deployments[name] = dict(metadata=meta,spec=dict(replicas=1,strategy=dict(rollingUpdate=dict(maxSurge=1)),template=dict(spec=pod)))
            self.metrics.append(dict(metadata=dict(name=name+"-123"),containers=[dict(name=role,usage={"cpu":"2m"})]))
        self.hpas = {}
        self.scaled_objects = None
        from datetime import datetime,timezone
        for row in self.metrics:
            row["timestamp"]=datetime.now(timezone.utc).isoformat()
        self.operations = []
        mock = patch.object(scaling.cluster_join, "_guard", self.guard)
        mock.start()
        self.addCleanup(mock.stop)

    def guard(self, args, action, **params):
        return scaling.guard(args,self.call,self.nodes,self.identity,dict(action=action,**params))

    def call(self, action, ref, *args, body=None):
        if action=="get":
            if ref=="--raw=/apis":
                groups=[dict(name="apps")]
                if self.scaled_objects is not None:
                    groups.append(dict(name="keda.sh"))
                return json.dumps(dict(kind="APIGroupList",groups=groups))
            if ref=="scaledobjects.keda.sh":
                self.assertIsNotNone(self.scaled_objects)
                return json.dumps(dict(items=self.scaled_objects))
            if ref=="horizontalpodautoscalers.autoscaling":
                return json.dumps(dict(items=list(self.hpas.values())))
            if ref in ("pods","replicasets"):
                items=[]
                for name,dep in self.deployments.items():
                    uid=dep["metadata"]["uid"]
                    role=name[5:]
                    rs=ref=="replicasets"
                    owner=dict(controller=True,apiVersion="apps/v1",kind="Deployment" if rs else "ReplicaSet",
                               uid=uid if rs else "rs-"+uid)
                    for i in range(1 if rs else dep["spec"]["replicas"]):
                        meta=dict(name=name+"-"+str(123+i),uid="rs-"+uid,ownerReferences=[owner],
                                  labels={scaling.topology.COMPONENT:role},creationTimestamp="2020-01-01T00:00:00Z")
                        items.append(dict(metadata=meta,spec=dep["spec"]["template"]["spec"],
                                          status=dict(phase="Running",conditions=[dict(type="Ready",status="True")])))
                return json.dumps(dict(items=items))
            if ref=="--raw":
                self.assertIn("metrics.k8s.io",args[0])
                return json.dumps(dict(items=self.metrics))
            return json.dumps(self.deployments[ref.split("/")[1]])
        obj = json.loads(body)
        dry = "--dry-run=server" in args or "dryRun=All" in args[0]
        if action=="create":
            name = obj["metadata"]["name"]
            self.assertEqual(obj["kind"],"HorizontalPodAutoscaler")
            self.assertNotIn(name,self.hpas)
            if not dry:
                obj["metadata"].update(uid="hpa-"+name,resourceVersion="2")
                self.hpas[name]=obj
        elif action=="patch":
            name=ref.split("/")[1]
            self.assertEqual([op["value"] for op in obj[:2]],["hpa-"+name,"2"])
            self.assertEqual(obj[2]["path"],"/spec")
            if not dry:
                self.hpas[name]["spec"]=obj[2]["value"]
                for op in obj[3:]:
                    self.assertEqual(op["path"],"/metadata/annotations/"+scaling.FLOOR.replace("/","~1"))
                    annotations=self.hpas[name]["metadata"]["annotations"]
                    if op["op"]=="remove":
                        del annotations[scaling.FLOOR]
                    else:
                        annotations[scaling.FLOOR]=op["value"]
        else:
            self.assertEqual((action,ref),("delete","--raw"))
            self.assertEqual(obj.get("dryRun"), ["All"] if dry else None)
            name=args[0].split("?")[0].split("/")[-1]
            self.assertIn("/horizontalpodautoscalers/",args[0])
            self.assertEqual(obj["preconditions"],dict(uid="hpa-"+name,resourceVersion="2"))
            if not dry:
                del self.hpas[name]
        if not dry:
            self.operations.append((action,name))
        return json.dumps(obj).encode()

    def plan(self,**changes):
        return self.controller.request(dict(POLICY,action="scalingPlan",**changes))["preview"]

    def apply(self,plan):
        return self.controller.request(dict(action="scalingApply",approval=plan["approval"]))

    def test_keda_target_protected_before_hpa_exists(self):
        for role in scaling.ROLES:
            self.scaled_objects=[]
            preview=self.plan()
            self.scaled_objects.append(dict(metadata=dict(name="other",namespace="shop-ns"),
                spec=dict(scaleTargetRef=dict(name="shop-"+role))))
            with self.assertRaisesRegex(ValueError,"KEDA"):
                self.apply(preview)
            with self.assertRaisesRegex(ValueError,"KEDA"):
                self.plan()
            self.assertFalse(self.operations)

    def test_keda_unrelated_ignored_but_conflict_after_dry_run_aborts(self):
        self.scaled_objects=[dict(metadata=dict(namespace="shop-ns",name="sibling"),
            spec=dict(scaleTargetRef=dict(name="other-rest")))]
        preview=self.plan()
        original=self.call
        def changed(*args,**kw):
            result=original(*args,**kw)
            if "--dry-run=server" in args:
                self.scaled_objects[0]["spec"]["scaleTargetRef"]["name"]="shop-functions"
            return result
        self.call=changed
        with self.assertRaisesRegex(ValueError,"KEDA"):
            self.apply(preview)
        self.assertFalse(self.operations)

    def test_keda_between_writes_rolls_back_only_our_first_hpa(self):
        self.scaled_objects=[]
        preview=self.plan()
        original=self.call
        def changed(*args,**kw):
            result=original(*args,**kw)
            if self.operations and not self.scaled_objects:
                self.scaled_objects.append(dict(metadata=dict(name="pending",namespace="shop-ns"),
                    spec=dict(scaleTargetRef=dict(name="shop-functions",kind=""))))
            return result
        self.call=changed
        with self.assertRaisesRegex(ValueError,"KEDA"):
            self.apply(preview)
        self.assertFalse(self.hpas)
        self.assertEqual(len(self.scaled_objects),1)
        self.assertEqual(self.operations,[("create",self.operations[0][1]),("delete",self.operations[0][1])])

    def test_unavailable_keda_inventory_does_not_mean_empty(self):
        self.scaled_objects=[]
        self.apply(self.plan())
        old=deepcopy(self.hpas)
        original=self.call
        def truncated(action,ref,*args,**kw):
            if ref=="scaledobjects.keda.sh":
                return json.dumps({"items":[],"metadata":{"continue":"more"}})
            return original(action,ref,*args,**kw)
        self.call=truncated
        with self.assertRaisesRegex(ValueError,"incomplete"):
            self.plan(enabled=False)
        self.assertEqual(old,self.hpas)

    def test_canonical_hpa_target(self):
        metric = scaling.capacity.business_metric("rest","1k")
        self.assertEqual(scaling.capacity.business_target("rest",metric),1000)
        with self.assertRaises(ValueError):
            scaling.capacity.business_target("functions",metric)

    def test_hpa_business_metrics_match_uid_and_stop_on_stale_samples(self):
        original=self.call
        stamp=self.metrics[0]["timestamp"].replace("+00:00","123Z")
        def api(verb,ref,*args,**kw):
            if ref=="--raw" and "custom.metrics" in args[0]:
                metric=args[0].split("?")[0].split("/")[-1]
                role=next(r for r,v in scaling.capacity.BUSINESS.items() if metric in (v[0],"sbi_"+r+"_pressure"))
                labels={}
                if metric.endswith("_pressure"):
                    from urllib.parse import parse_qs,urlsplit
                    query=parse_qs(urlsplit(args[0]).query)
                    labels=dict(matchLabels=dict(s.split("=") for s in query["metricLabelSelector"][0].split(",")))
                target=dict(kind="Pod",namespace="shop-ns",name="shop-"+role+"-123",uid="rs-uid-"+role)
                return json.dumps(dict(items=[dict(describedObject=target,metricName=metric,value="500m",timestamp=stamp,selector=labels)]))
            return original(verb,ref,*args,**kw)
        self.call=api
        plan=self.plan(restRps=25,functionsActive=4)
        current=stamp
        stamp="2020-01-02T00:00:00Z"
        with self.assertRaisesRegex(ValueError,"stale"):
            self.apply(plan)
        self.assertFalse(self.operations)
        stamp=current
        self.apply(plan)
        for role,value in (("rest",25),("functions",4)):
            business,=self.hpas["shop-"+role]["spec"]["metrics"]
            self.assertEqual(business,scaling.capacity.pressure_metric(role,POLICY["cpuPercent"],value))
        self.apply(self.plan())
        self.assertEqual(len(self.hpas["shop-rest"]["spec"]["metrics"]),1)

    def test_budget_boundary_for_every_replica_limit(self):
        spec = self.deployments["shop-rest"]["spec"]
        env = spec["template"]["spec"]["containers"][0]["env"]
        for peak in range(1, 9):
            for size in range(257):
                env[0]["value"] = str(size)
                remaining = 256 - 33 - (peak + 1) * (size + 1)
                self.assertEqual(scaling.v3_pool.fits_rest_budget(spec, peak),
                                 size > 0 and remaining >= 1, (peak, size))

    def test_over_budget_at_apply_cannot_write_hpa(self):
        plan = self.plan(maxReplicas=8)
        spec = self.deployments["shop-rest"]["spec"]
        spec["template"]["spec"]["containers"][0]["env"][0]["value"] = "26"
        with self.assertRaisesRegex(ValueError, "budget"):
            self.apply(plan)
        with self.assertRaisesRegex(ValueError, "budget"):
            self.plan(maxReplicas=8)
        spec["replicas"] = 8
        with self.assertRaisesRegex(ValueError, "budget"):
            self.plan(maxReplicas=2)
        self.assertFalse(self.operations)
        with self.assertRaisesRegex(ValueError, "missing"):
            self.plan(enabled=False)

    def test_preview_apply_redeploy_disable_preserve_workloads(self):
        original=deepcopy(self.deployments)
        plan=self.plan()
        self.assertFalse(self.operations)
        self.assertEqual(self.apply(plan),dict(policy=POLICY))
        with self.assertRaises(ValueError):
            self.apply(plan)
        self.assertEqual(len(self.hpas),2)
        self.controller=scaling.Controller(self.console)
        self.assertEqual(self.controller.request({"action":"scalingStatus"}),dict(policy=POLICY))
        self.apply(self.plan(cpuPercent=55,maxReplicas=5))
        for hpa in self.hpas.values():
            self.assertEqual(hpa["spec"]["maxReplicas"],5)
            self.assertEqual(hpa["spec"]["metrics"][0]["resource"]["target"]["averageUtilization"],55)
        self.apply(self.plan(enabled=False))
        self.assertFalse(self.hpas)
        self.assertEqual(original,self.deployments)

    def test_refuse_billing_and_unsafe_values(self):
        for bad in (dict(maxWorkers=1),dict(budgetCents=1),dict(enabled=1),dict(minReplicas=True),
                    dict(minReplicas=0),dict(maxReplicas=9),dict(minReplicas=4),dict(cpuPercent=99),
                    dict(provider="aliyun")):
            with self.subTest(bad=bad),self.assertRaises(ValueError):
                self.plan(**bad)
        self.assertFalse(self.operations)

    def test_expired_replaced_or_foreign(self):
        old=self.plan()
        new=self.plan()
        with self.assertRaises(ValueError):
            self.apply(old)
        with patch.object(scaling.time,"time",return_value=new["expires"]),self.assertRaises(ValueError):
            self.apply(new)
        self.deployments["shop-rest"]["metadata"]["uid"]="changed"
        with self.assertRaises(ValueError):
            self.apply(new)
        self.deployments["shop-rest"]["metadata"]["annotations"][OWNER]="foreign"
        with self.assertRaises(ValueError):
            self.plan()
        self.assertFalse(self.operations)

    def test_preserve_placement_and_manual_capacity(self):
        self.nodes.append(dict(name="worker",ip="10.0.0.2",uid="uid2",ready=True))
        for dep in self.deployments.values():
            dep["metadata"]["annotations"][scaling.PLACEMENT]=json.dumps(self.nodes)
            del dep["spec"]["template"]["spec"]["nodeName"]
        with self.assertRaises(ValueError):
            self.plan()
        self.apply(self.plan(minReplicas=2))
        self.assertEqual(self.hpas["shop-rest"]["spec"]["minReplicas"],2)

    def test_explicit_floor_supersedes_ess_temporary_floor(self):
        self.apply(self.plan(minReplicas=2))
        for hpa in self.hpas.values():
            hpa["metadata"]["annotations"][scaling.FLOOR]="1"
        self.apply(self.plan(minReplicas=2,cpuPercent=50))
        for hpa in self.hpas.values():
            self.assertEqual(hpa["metadata"]["annotations"][scaling.FLOOR],"1")
        self.apply(self.plan(minReplicas=3))
        for hpa in self.hpas.values():
            self.assertNotIn(scaling.FLOOR,hpa["metadata"]["annotations"])

    def test_transition_blocks_before_database_access(self):
        for extra in (dict(migration=True),dict(evolution=dict(phase="joining")),
                      dict(runtimeRelease=dict(phase="applying"))):
            with self.assertRaisesRegex(ValueError,"frozen"):
                scaling.stable_writer(self.args,self.call,dict(installed=True,**extra))
        self.sql.assert_not_called()

    def test_paired_controller_missing_or_stale_heartbeat_freezes_scaling(self):
        import project_health
        import v3_recovery
        self.args.cluster="kube"
        root=dict(installed=True,pairedController={"uid":"ctrl"},name="shop",
                  namespace=self.args.namespace,operation=self.args.operation,
                  identity=dict(cluster="kube",namespaceUID="ns"))
        def no_call(*args,**kwargs):
            self.fail("readiness or writer request after incomplete controller sample")
        for sample in (dict(controller="recorded"),dict(controller="recorded",heartbeat=12),
                       dict(controller="busy",heartbeat=100),dict(controller="recorded",heartbeat=106)):
            with patch.object(v3_recovery,"bind",return_value={}), patch.object(scaling.time,"time",return_value=100), \
                 patch.object(project_health,"controller",side_effect=lambda *a:a[-1].update(sample)):
                with self.assertRaisesRegex(ValueError,"heartbeat"):
                    scaling.stable_writer(self.args,no_call,root)

    def test_stale_or_over_budget(self):
        plan=self.plan()
        self.sql.return_value="[70,3,3,2]"
        with self.assertRaisesRegex(ValueError,"direct limit"):
            self.apply(plan)
        self.metrics[0]["timestamp"]="2020-01-02T00:00:00Z"
        with self.assertRaisesRegex(ValueError,"stale"):
            self.plan()
        self.assertFalse(self.operations)

    def test_disable_rechecks_both_applications_before_any_write(self):
        self.apply(self.plan())
        before = deepcopy(self.hpas)
        plan = self.plan(enabled=False)
        self.operations.clear()
        for row in self.metrics:
            with patch.dict(row, timestamp="2020-01-02T00:00:00Z"):
                with self.assertRaisesRegex(ValueError, "stale"):
                    self.plan(enabled=False)
                with self.assertRaisesRegex(ValueError, "stale"):
                    self.apply(plan)
        self.metrics.clear()
        with self.assertRaisesRegex(ValueError, "missing"):
            self.plan(enabled=False)
        with self.assertRaisesRegex(ValueError, "missing"):
            self.apply(plan)
        self.assertEqual(self.hpas, before)
        self.assertFalse(self.operations)

    def test_no_metrics_or_other_hpa(self):
        self.metrics.pop()
        with self.assertRaises(ValueError):
            self.plan()
        self.hpas["other"]=dict(metadata={"name":"other"},spec={"scaleTargetRef":{"name":"shop-rest"}})
        with self.assertRaises(ValueError):
            self.plan(enabled=False)
        self.assertFalse(self.operations)

    def test_mutable_counts_do_not_invalidate_proof(self):
        self.apply(self.plan())
        change=self.plan(maxReplicas=4)
        self.deployments["shop-functions"]["spec"]["replicas"]=2
        self.metrics.append(dict(self.metrics[-1],metadata=dict(name="shop-functions-124")))
        self.hpas["shop-rest"]["status"]={"desiredReplicas":2}
        self.apply(change)
        self.assertEqual(self.hpas["shop-rest"]["spec"]["maxReplicas"],4)

    def test_status_refresh_pins_both_verbs_and_dry_runs(self):
        self.apply(self.plan())
        live = self.hpas["shop-rest"]
        before = deepcopy(live)
        live["status"] = {"currentReplicas": 2}
        live["metadata"]["resourceVersion"] = "9"
        writes = []
        def record(action, ref, *args, body=None):
            if action == "get":
                return self.call(action, ref, *args)
            payload = json.loads(body)
            if action == "patch":
                self.assertEqual([op["value"] for op in payload[:2]], ["hpa-shop-rest", "9"])
                writes.append((action, "--dry-run=server" in args))
            else:
                self.assertEqual(payload["preconditions"], dict(uid="hpa-shop-rest", resourceVersion="9"))
                writes.append((action, "dryRun" in payload))
        for enabled in (True, False):
            for dry in (True, False):
                scaling._write(record, before, before, enabled, dry)
        self.assertEqual(writes, [("patch", True), ("patch", False), ("delete", True), ("delete", False)])
        self.assertEqual(before["metadata"]["resourceVersion"], "2")

    def test_refresh_stops_on_real_drift(self):
        self.apply(self.plan())
        before = self.hpas["shop-rest"]
        self.operations.clear()
        for field, value in (("uid","replacement"), ("generation",3), ("labels",{"x":"y"}),
                             ("deletionTimestamp","now"), ("annotations",{}), ("spec",{}), ("version",None)):
            with self.subTest(field=field):
                live = deepcopy(before)
                live["metadata"]["resourceVersion"] = "10"
                if field != "version":
                    live["status"] = {"currentReplicas": 2}
                    if field == "spec":
                        live["spec"]["maxReplicas"] += 1
                    else:
                        live["metadata"][field] = value
                self.hpas["shop-rest"] = live
                with self.assertRaisesRegex(ValueError, "Autoscaler identity"):
                    scaling._write(self.call, before, before, False, False)
        self.assertFalse(self.operations)

    def test_preview_pins_metadata_and_generation(self):
        self.apply(self.plan())
        plan = self.plan(enabled=False)
        self.hpas["shop-rest"]["metadata"]["generation"] = 3
        with self.assertRaisesRegex(ValueError, "Workload changed"):
            self.apply(plan)

    def test_roll_back_first_controller_on_partial_pair_failure(self):
        original = self.call
        def failing(action,ref,*args,body=None):
            if action=="create" and "--dry-run=server" not in args and json.loads(body)["metadata"]["name"]=="shop-functions":
                raise ValueError("admission rejected")
            return original(action,ref,*args,body=body)
        self.call=failing
        with self.assertRaisesRegex(ValueError, "admission rejected"):
            self.apply(self.plan())
        self.assertFalse(self.hpas)
        self.assertEqual(self.operations,[("create","shop-rest"),("delete","shop-rest")])
        self.assertFalse(self.controller.request({"action":"scalingStatus"})["policy"]["enabled"])

    def pooled(self, pool=8):
        app, _ = scaling.workloads._rest("shop-api",pool)
        app.update(name="rest", resources={"requests":{"cpu":"100m"}}, readinessProbe={"httpGet":{"path":"/ready"}})
        app["env"] += scaling.workloads._env(PGRST_DB_PREPARED_STATEMENTS="false",PGRST_DB_CHANNEL_ENABLED="false")
        obj = self.deployments["shop-rest"]
        obj["spec"]["strategy"]["rollingUpdate"]["maxUnavailable"]=0
        obj["spec"]["template"]["spec"]["containers"]=[app]
        obj["metadata"].update(resourceVersion="11",generation=2)
        obj["status"]=dict(observedGeneration=2, replicas=1, updatedReplicas=1, readyReplicas=1, availableReplicas=1)
        original = self.call
        def kube(action,ref,*args,body=None):
            if action=="rollout":
                self.assertEqual((ref,args[0]),("status","deployment/shop-rest"))
                return self.rollout()
            if action=="patch" and ref=="deployment/shop-rest":
                ops=json.loads(body)
                meta=obj["metadata"]
                self.assertEqual([op["value"] for op in ops[:2]], [meta["uid"],meta["resourceVersion"]])
                new = deepcopy(obj)
                for op in ops[2:]:
                    parent = new
                    *path, key = op["path"].split("/")[1:]
                    for step in path:
                        parent = parent[int(step)] if isinstance(parent,list) else parent[step]
                    key = key.replace("~1","/")
                    if op["op"]=="remove":
                        del parent[key]
                    else:
                        parent[key]=op["value"]
                if "--dry-run=server" not in args:
                    new["metadata"]["resourceVersion"]=str(int(meta["resourceVersion"])+1)
                    obj.update(new)
                return json.dumps(new)
            return original(action,ref,*args,body=body)
        self.rollout=lambda: None
        self.call=kube
        return obj

    def test_v3_hpa_ceiling_manages_only_pool_and_restores(self):
        obj = self.pooled()
        before = deepcopy(obj["spec"])
        preview = self.plan(maxReplicas=4)
        self.assertEqual(obj["spec"],before)
        self.apply(preview)
        self.assertEqual(obj["metadata"]["annotations"][scaling.POOL],"4")
        env = obj["spec"]["template"]["spec"]["containers"][0]["env"]
        self.assertEqual(next(e["value"] for e in env if e["name"]=="PGRST_DB_POOL"),"4")
        version=obj["metadata"]["resourceVersion"]
        self.apply(self.plan(maxReplicas=4))
        self.assertEqual(obj["metadata"]["resourceVersion"],version)
        self.apply(self.plan(maxReplicas=2))
        self.assertEqual(obj["spec"],before)

    def test_rollback_v3_and_hpas_on_failed_rollout(self):
        obj=self.pooled()
        before=deepcopy(obj["spec"])
        self.apply(self.plan(maxReplicas=2))
        def fail():
            raise ValueError("REST rollout failed")
        self.rollout=fail
        with self.assertRaisesRegex(ValueError,"rollout failed"):
            self.apply(self.plan(maxReplicas=4))
        self.assertEqual(obj["spec"],before)
        self.assertNotIn(scaling.POOL,obj["metadata"]["annotations"])
        self.assertTrue(all(h["spec"]["maxReplicas"]==2 for h in self.hpas.values()))

    def test_operator_pool_and_in_progress_release(self):
        obj=self.pooled(6)
        before=deepcopy(obj)
        self.apply(self.plan(maxReplicas=4))
        self.assertEqual(obj,before)
        obj["metadata"]["annotations"][scaling.POOL]="6"
        obj["status"]["availableReplicas"]=0
        with self.assertRaisesRegex(ValueError,"existing REST rollout"):
            self.plan(maxReplicas=4)

    def test_split_writer_shares_quota_and_respects_manual_overrides(self):
        obj = self.pooled()
        template = obj["spec"]["template"]
        template["metadata"] = {}
        record = dict(identity=dict(readPolicy=dict(eventualTables=["catalog"])))
        original = deepcopy(obj)
        scaling.v3_pool.configure_writer(obj["spec"], record)
        self.assertEqual(obj, original)  # Older journal, even with a read policy.
        scaling.v3_pool.configure_writer(obj["spec"], dict(record, initialRestPool=16))
        def size():
            env = obj["spec"]["template"]["spec"]["containers"][0]["env"]
            return next(e for e in env if e["name"] == "PGRST_DB_POOL")
        self.assertEqual(size()["value"], "16")
        self.apply(self.plan(maxReplicas=4))
        self.assertEqual(size()["value"], "4")
        self.apply(self.plan(maxReplicas=1))
        self.assertEqual(size()["value"], "16")
        size()["value"] = "6"
        self.apply(self.plan(maxReplicas=3))
        self.assertEqual(size()["value"], "6")

    def test_quota_never_overbooks_at_any_hpa_ceiling(self):
        for peak in range(1,9):
            self.assertLessEqual(scaling.v3_pool.rest_pool_per_replica(peak, 16) * peak, 16)
            per=scaling.v3_pool.rest_pool_per_replica(peak)
            self.assertTrue(1 <= per <= 8)
            self.assertLessEqual(per*peak,16)
            self.assertTrue(per==8 or (per+1)*peak>16)
