"""Project HPA signal and ESS lifecycle with in-memory API fixtures only."""
from datetime import datetime, timedelta, timezone
import json
import unittest
from unittest.mock import Mock, patch

import capacity
import compute
import cluster_join
import project_balance
import topology


class ManagerCapacity(unittest.TestCase):
    def setUp(self):
        self.operation = "a"*32
        self.anchor = dict(name="main", ip="10.0.0.1", uid="one")
        self.mixed = dict(name="mixed", ip="10.0.0.2", uid="two")
        self.worker = dict(name="temp", ip="10.0.0.3", uid="three", id="i-123", operation="worker")
        self.seats = [self.anchor, self.mixed]
        self.pair = {}
        self.pages = {k:dict(items=[]) for k in ("replicasets", "pods", "--raw")}
        self.now = datetime.now(timezone.utc)
        def owner(kind, uid):
            return [dict(controller=True, kind=kind, apiVersion="apps/v1", uid=uid)]
        for role in ("rest", "functions"):
            count = 3 if role=="rest" else 2
            dep = dict(metadata=dict(uid=role), spec=dict(replicas=count))
            metric = dict(type="Resource", resource=dict(name="cpu", target=dict(type="Utilization", averageUtilization=70)))
            usage = dict(type="Resource", resource=dict(name="cpu", current=dict(averageUtilization=90 if role=="rest" else 2)))
            hpa = dict(spec=dict(metrics=[metric], minReplicas=2, maxReplicas=3),
                       status=dict(currentReplicas=count,desiredReplicas=count,currentMetrics=[usage],
                                   conditions=[dict(type=t,status="True") for t in ("AbleToScale","ScalingActive")]))
            self.pair[role] = dep,hpa
            self.pages["replicasets"]["items"].append(dict(metadata=dict(uid=role+"rs", ownerReferences=owner("Deployment", role))))
            for i in range(count):
                name = role+str(i)
                self.pages["pods"]["items"].append(dict(
                    metadata=dict(name=name,labels={topology.COMPONENT:role},ownerReferences=owner("ReplicaSet", role+"rs"),
                                  creationTimestamp=(self.now-timedelta(minutes=2)).isoformat()),
                    spec=dict(nodeName=self.seats[i%2]["name"],containers=[dict(name=role,resources=dict(requests=dict(cpu="100m")))]),
                    status=dict(phase="Running",conditions=[dict(type="Ready",status="True")])))
                self.pages["--raw"]["items"].append(dict(metadata=dict(name=name),timestamp=self.now.isoformat(),
                    containers=[dict(name=role,usage=dict(cpu="90m" if role=="rest" else "2m"))]))
        pressure = patch.object(capacity,"_pressure",return_value=(80,40,False,[],set()))
        self.pressure = pressure.start()
        self.addCleanup(pressure.stop)
        self.api = Mock(side_effect=self.get)
        self.cfg = dict(anchor=self.anchor, cluster="lab", minNodes=1,maxNodes=2,workers=[],proactive=True,
                        ess={"group":"test"}, join={})
        self.pool = compute.Pool(self.api, None, self.cfg, "ns","shop",Mock())
        self.pool.project_hpa = self.operation
        self.sample = dict(uid="db-pod", waiting=0, transactions=10, seconds=0)
        mock = patch.object(capacity, "_pool_sample", side_effect=lambda *args: self.sample.copy())
        mock.start()
        self.addCleanup(mock.stop)
        self.pool.data["poolGuard"] = dict(self.sample, at=90, recovery=2)
        self.pool.journal = Mock()
        self.entries = [(dict(self.anchor, control=True, ready=True, schedulable=True), {}),
                        (dict(self.mixed, control=True, ready=True, schedulable=True),
                         dict(metadata=dict(labels={cluster_join.PROJECT:self.operation, cluster_join.ROLE:"mixed"})))]
        for obj, key, value in [(project_balance,"ess_inspect",(self.pair,self.seats)),
                                (compute.nodes,"_inventory",self.entries)]:
            mock = patch.object(obj,key,return_value=value)
            mock.start()
            self.addCleanup(mock.stop)

    def get(self, action, kind, *args):
        self.assertEqual(action,"get")
        if kind=="deployment/shop-pg":
            return json.dumps(dict(metadata=dict(namespace="ns", uid="db", name="shop-pg",
                                  annotations={cluster_join.OWNER:self.operation})))
        return json.dumps(self.pages[kind])

    def test_mixed_not_a_paid_worker_and_paused_plan_is_read_only(self):
        self.pool.data["paused"] = True
        self.assertEqual(self.pool.tick(1)["action"],"paused")
        result = self.pool.tick(100,preview=True)
        self.assertEqual((result["active"],result["ceiling"],result["signal"],result["action"]), (2,3,"up","hold"))
        self.pool.journal.write.assert_not_called()
        self.assertFalse(self.pool.cloud.mock_calls)
        self.entries[1][1]["metadata"]["labels"][cluster_join.PROJECT]="other"
        with self.assertRaisesRegex(ValueError,"unverified"):
            self.pool.tick(1,preview=True)

    def test_business_pressure_alone_never_requests_a_paid_host(self):
        app=dict(replicas=3,minimum=2,maximum=3,target=70,reported=150,measured=25,
                 pressure=210,measuredPressure=210,business=210,businessTarget=100,sampledAt=5,sampleEnd=5)
        with patch.object(capacity,"_project_cpu",return_value={"rest":app}), \
             patch.object(capacity,"_pressure",return_value=(90,85,False,[],set())):
            def observe():
                return capacity.project_observe(None,"lab","shop",self.anchor,self.operation,[],True)
            self.assertEqual(observe()["signal"],"hold")
            app["measured"]=80
            self.assertEqual(observe()["signal"],"up")

    def test_malformed_stale_and_foreign_metrics_cannot_scale(self):
        self.assertEqual(self.pool.demand()["signal"], "up")
        for sample in self.pages["--raw"]["items"]:
            with patch.dict(sample, timestamp=(self.now-timedelta(seconds=70)).isoformat()):
                self.assertEqual(self.pool.demand()["signal"], "hold")
        for pod in self.pages["pods"]["items"]:
            with patch.dict(pod["metadata"],ownerReferences=[]):
                self.assertEqual(self.pool.demand()["signal"], "hold")
        with patch.dict(self.pair["rest"][1]["status"], desiredReplicas=2):
            self.assertEqual(self.pool.demand()["signal"], "hold")
        self.pool.data["workers"]=[self.worker]
        self.assertEqual(self.pool.demand()["signal"], "hold")

    def test_spare_node_capacity_blocks_purchase(self):
        self.pressure.return_value=(40,50,False,[],set())
        self.assertEqual(self.pool.demand()["signal"],"hold")
        self.pressure.side_effect=ValueError("stale node metrics")
        self.assertEqual(self.pool.demand()["signal"],"hold")

    def test_both_idle_for_down_and_no_room_for_up(self):
        self.pages["pods"]["items"].pop(2)
        dep,hpa = self.pair["rest"]
        dep["spec"]["replicas"]=2
        hpa["status"].update(currentReplicas=2,desiredReplicas=2)
        hpa["spec"]["maxReplicas"]=2
        self.assertEqual(self.pool.demand()["signal"], "hold")
        hpa["status"]["currentMetrics"][0]["resource"]["current"]["averageUtilization"]=1
        self.assertEqual(self.pool.demand()["signal"], "hold")
        for sample in self.pages["--raw"]["items"]:
            sample["containers"][0]["usage"]["cpu"]="1m"
        self.assertEqual(self.pool.demand()["signal"], "down")

    @patch.object(compute.nodes,"can_withdraw",return_value=True)
    @patch.object(compute.nodes,"drain",return_value=False)
    @patch.object(project_balance,"ess_change")
    @patch.object(compute.nodes,"verify")
    def test_restart_pins_worker_before_placement_and_evacuates_before_drain(self,verify,place,drain,withdraw):
        pool = self.pool
        pool.cloud.inspect.return_value=dict(status="Running",ip=self.worker["ip"])
        pool.start("joining",self.worker,1)
        place.side_effect = ValueError("rollout")
        with self.assertRaisesRegex(ValueError,"rollout"):
            pool.advance(2)
        self.assertFalse(pool.data["workers"])
        verify.assert_called_once_with(pool.call,*compute.pin(self.worker))
        place.side_effect = None
        self.assertEqual(pool.advance(3),"joining-complete")
        self.assertEqual(pool.data["workers"],[self.worker])
        pool.start("draining",self.worker,4)
        place.side_effect = ValueError("withdraw")
        with self.assertRaisesRegex(ValueError,"withdraw"):
            pool.advance(5)
        drain.assert_not_called()
        place.side_effect = None
        self.assertEqual(pool.advance(6),"draining")
        self.assertTrue(place.call_args.kwargs["remove"])
        self.assertEqual(place.call_args.kwargs["operation"],self.operation)
        self.assertTrue(pool.data["pending"]["evacuated"])
        drain.assert_called_once()

    @patch.object(compute, "credentials")
    @patch.object(compute.nodes, "prefer_removal")
    def test_sustained_demand_with_mixed_node_submits_once_after_budget(self, prefer, credentials):
        pool = self.pool
        pool.cfg.update(ecs=dict(maxHourlyCents=60),maxMonthlyCents=1,upWindows=2)
        pool.group = pool.cloud
        pool.cloud.quote.return_value = 59
        pool.cloud.submit.return_value = "activity"
        pool.cloud.resolve.return_value = None
        def refresh(seconds):
            for sample in self.pages["--raw"]["items"]:
                sample["timestamp"] = (self.now-timedelta(seconds=seconds)).isoformat()
        refresh(45)
        self.assertEqual(pool.tick(100)["action"],"hold")
        self.assertEqual(pool.tick(109)["action"],"hold")
        self.assertEqual(pool.data["history"]["windows"], 1)
        refresh(30)
        with self.assertRaisesRegex(ValueError,"monthly budget"):
            pool.tick(115)
        pool.cloud.submit.assert_not_called()
        refresh(15)
        pool.no_purchase = True
        self.assertEqual(pool.tick(120)["requested"], "create")
        self.assertIsNone(pool.data["pending"])
        self.assertEqual(pool.data["reserved"], 0)
        pool.cloud.submit.assert_not_called()
        refresh(0)
        pool.no_purchase = False
        pool.cfg["maxMonthlyCents"]=60*744
        self.assertEqual(pool.tick(130)["action"],"provisioning")
        self.assertEqual(pool.tick(145)["action"],"provisioning")
        pool.cloud.submit.assert_called_once()
        pool.cloud.resolve.assert_called_once_with("activity")
        self.assertEqual(pool.data["pending"]["worker"]["activity"],"activity")

    @patch.object(compute.nodes,"prefer_removal")
    def test_queued_writer_blocks_purchase_and_requires_stable_recovery(self, prefer):
        pool = self.pool
        pool.cfg.update(upWindows=1)
        pool.no_purchase = True
        self.sample.update(transactions=110, seconds=.3)
        blocked = pool.tick(100)
        self.assertEqual(blocked["database"]["meanWaitMs"],3)
        self.assertEqual(blocked["signal"],"hold")
        self.sample.update(waiting=1)
        self.assertEqual(pool.tick(115)["database"]["status"],"queued")
        self.sample.update(waiting=0)
        self.assertEqual(pool.tick(130)["database"]["status"],"recovering")
        self.assertEqual(pool.tick(145, preview=True)["action"],"hold")
        self.assertEqual(pool.data["poolGuard"]["recovery"],1)
        self.assertEqual(pool.tick(145)["action"],"hold")
        for row in self.pages["--raw"]["items"]:
            row["timestamp"] = (self.now+timedelta(seconds=1)).isoformat()
        self.assertEqual(pool.tick(155)["requested"],"create")
        self.sample.update(uid="new")
        self.assertEqual(pool.tick(160)["database"]["status"],"baseline")
        self.sample.update(transactions=1)
        self.assertEqual(pool.tick(175)["signal"],"hold")
        self.assertEqual(pool.data["reserved"],0)
        self.assertIsNone(pool.data["pending"])
        pool.cloud.submit.assert_not_called()

    def pressure_fixture(self):
        self.pool.db_aware_hpa = self.pool.no_purchase = True
        self.sample.update(waiting=1)
        for _, obj in self.pair.values():
            obj["spec"]["maxReplicas"] = 4
        hpa = self.pair["rest"][1]
        hpa["metadata"] = dict(name="shop-rest", uid="hpa-rest", resourceVersion="10", annotations={})
        hpa["spec"].update(scaleTargetRef=dict(apiVersion="apps/v1", kind="Deployment", name="shop-rest"),
                           behavior=dict(scaleUp=dict(stabilizationWindowSeconds=15,
                                                      policies=[dict(type="Pods", value=1, periodSeconds=30)])))
        changes = []

        def api(action, resource, *args):
            if action == "get":
                return self.get(action, resource, *args)
            self.assertEqual((action,resource), ("patch","horizontalpodautoscaler/shop-rest"))
            ops = json.loads(args[args.index("-p")+1])
            self.assertEqual(ops[:2], [dict(op="test",path="/metadata/"+k,value=hpa["metadata"][k])
                                       for k in ("uid","resourceVersion")])
            for op in ops[2:]:
                if op["path"] == "/spec/behavior/scaleUp":
                    hpa["spec"]["behavior"]["scaleUp"] = op["value"]
                elif op["path"] == "/spec/behavior/scaleUp/selectPolicy":
                    hpa["spec"]["behavior"]["scaleUp"]["selectPolicy"] = op["value"]
                else:
                    self.assertEqual(op["path"], "/metadata/annotations/supabase-manager.io~1writer-pressure")
                    if op["op"] == "remove":
                        del hpa["metadata"]["annotations"][capacity.PRESSURE]
                    else:
                        hpa["metadata"]["annotations"][capacity.PRESSURE] = op["value"]
            changes.append(ops)
            hpa["metadata"]["resourceVersion"] = str(int(hpa["metadata"]["resourceVersion"])+1)
            return json.dumps(hpa)
        self.api.side_effect = api
        return hpa, changes

    @patch.object(compute.nodes, "prefer_removal")
    def test_rest_growth_recovers_across_restart_with_no_spending(self, prefer):
        hpa, changes = self.pressure_fixture()
        pool = self.pool
        self.assertEqual(pool.tick(100, preview=True)["restGrowth"], "freeze")
        self.assertFalse(changes)
        self.assertEqual(pool.tick(100)["restGrowth"], "freeze")
        self.assertEqual(hpa["spec"]["behavior"]["scaleUp"]["selectPolicy"], "Disabled")
        self.assertEqual(pool.tick(115)["restGrowth"], "frozen")
        pool.journal.read.return_value = pool.data
        restored = compute.Pool(self.api, pool.journal, self.cfg, "ns", "shop", pool.cloud)
        restored.project_hpa = self.operation
        restored.db_aware_hpa = restored.no_purchase = True
        self.sample.update(waiting=0)
        self.assertEqual(restored.tick(130)["restGrowth"], "frozen")
        self.assertEqual(restored.tick(145, preview=True)["restGrowth"], "restore")
        self.assertEqual(len(changes), 1)
        self.assertEqual(restored.tick(145)["restGrowth"], "restore")
        self.assertEqual(hpa["spec"]["behavior"]["scaleUp"]["selectPolicy"], "Max")
        self.assertEqual(hpa["metadata"]["annotations"], {})
        self.assertEqual(len(changes), 2)
        self.assertEqual(restored.data["reserved"], 0)
        self.assertFalse(pool.cloud.mock_calls)

    def test_pressure_opt_in_legacy_and_concurrent_operator_controls(self):
        hpa, changes = self.pressure_fixture()
        pool = self.pool
        pool.db_aware_hpa = False
        self.assertNotIn("restGrowth", pool.guarded_demand(100))
        pool.db_aware_hpa = True
        up = hpa["spec"]["behavior"]["scaleUp"]
        with patch.dict(hpa["spec"],behavior={}):
            self.assertEqual(pool.guarded_demand(110)["restGrowth"], "unavailable")
        for settings in (dict(selectPolicy="Min"),dict(selectPolicy="Disabled"),
                         dict(stabilizationWindowSeconds=20)):
            with patch.dict(up,settings):
                self.assertEqual(pool.guarded_demand(120)["restGrowth"], "external")
        self.assertFalse(changes)
        up["selectPolicy"] = "Max"
        self.assertEqual(pool.guarded_demand(125)["restGrowth"], "freeze")
        self.sample.update(waiting=0)
        pool.guarded_demand(130)
        with patch.dict(hpa["metadata"], uid="replacement"):
            self.assertEqual(pool.guarded_demand(135)["restGrowth"], "external")
        with patch.dict(hpa["spec"],maxReplicas=5):
            self.assertEqual(pool.guarded_demand(140)["restGrowth"], "external")
        self.assertEqual(len(changes), 1)
        # A new Manager policy replaces the spec and retains metadata.
        up["selectPolicy"] = "Max"
        hpa["spec"]["maxReplicas"] = 5
        self.assertEqual(pool.guarded_demand(150)["restGrowth"], "clear")
        self.assertEqual(hpa["spec"]["maxReplicas"], 5)
        self.assertEqual(len(changes[-1]), 3)

    def test_one_prewarm_only_at_healthy_owned_floor(self):
        hpa, _ = self.pressure_fixture()
        dep = self.pair["rest"][0]
        for obj in (dep, hpa):
            obj["metadata"].update(name="shop-rest", resourceVersion="81",
                                   annotations={cluster_join.OWNER: self.operation})
        dep["spec"]["replicas"] = 2
        dep["status"] = dict(readyReplicas=2)
        stats = dict(minimum=2, maximum=4, replicas=2)
        db = dict(status="healthy", transactionsPerSecond=64)
        result = dict(database=db, applications=dict(rest=stats), restGrowth="accelerate")
        api = Mock()
        args = api, "shop", self.operation, self.pair, result
        capacity.prewarm_rest(*args, True)
        self.assertEqual(result.pop("restPrewarm"), 3)
        for obj, changes in [(db, dict(status="queued")), (db, dict(transactionsPerSecond=39)),
                             (stats, dict(replicas=3)), (stats, dict(maximum=2)),
                             (dep["metadata"], dict(annotations={})), (dep["status"], dict(readyReplicas=1)),
                             (result, dict(restGrowth="accelerated"))]:
            with patch.dict(obj, changes):
                capacity.prewarm_rest(*args, False)
                self.assertNotIn("restPrewarm", result)
        api.assert_not_called()
        capacity.prewarm_rest(*args, False)
        api.assert_called_once()
        self.assertEqual(api.call_args[0][:2], ("patch", "deployment/shop-rest"))
        ops = json.loads(api.call_args[0][4])
        self.assertEqual([op["value"] for op in ops], ["rest", "81", 2, 3])
        result.update(restGrowth="restore")
        result.pop("restPrewarm")
        api.reset_mock()
        capacity.prewarm_rest(*args, False)
        self.assertEqual(result.pop("restPrewarm"), 3)
        api.assert_called_once()
        api.reset_mock()
        fresh = json.loads(json.dumps(dep))
        fresh["spec"]["replicas"] = 3
        api.side_effect = [ValueError("conflict"), json.dumps(fresh)]
        capacity.prewarm_rest(*args, False)
        self.assertNotIn("restPrewarm", result)
        self.assertEqual(result["restAlreadyScaled"], 3)
        self.assertEqual([c.args[0] for c in api.call_args_list], ["patch", "get"])
        fresh["metadata"]["uid"] = "new"
        api.side_effect = [ValueError("conflict"), json.dumps(fresh)]
        with self.assertRaises(ValueError):
            capacity.prewarm_rest(*args, False)

    def test_burst_arms_before_cpu_and_pressure_overrides(self):
        hpa, changes = self.pressure_fixture()
        self.pool.fast_rest_hpa = True
        self.sample.update(waiting=0)
        for row in self.pages["--raw"]["items"]:
            row["containers"][0]["usage"]["cpu"] = "10m"
        self.assertEqual(self.pool.guarded_demand(100)["restGrowth"], "normal")
        self.sample.update(transactions=410)
        self.assertEqual(self.pool.guarded_demand(110)["restGrowth"], "accelerate")
        self.sample.update(transactions=810, waiting=1)
        self.assertEqual(self.pool.guarded_demand(120)["restGrowth"], "freeze")
        self.assertEqual(len(changes), 2)

    def test_retry_status_race_only_without_policy_or_replica_change(self):
        hpa, _ = self.pressure_fixture()
        for changed in ("status", "spec", "none"):
            fresh = json.loads(json.dumps(hpa))
            fresh["metadata"]["resourceVersion"] = "11"
            if changed == "status":
                fresh["status"]["desiredReplicas"] += 1
            if changed == "spec":
                fresh["spec"]["maxReplicas"] += 1
            api = Mock(side_effect=[ValueError("conflict"), json.dumps(fresh), "ok"])
            args = (api, "shop", self.operation, self.pair,
                    dict(database=dict(status="queued"), applications=dict(rest=dict(replicas=2, maximum=4))), False)
            if changed == "none":
                capacity.guard_rest_growth(*args)
                self.assertEqual(json.loads(api.call_args[0][4])[1]["value"], "11")
            else:
                with self.assertRaises(ValueError):
                    capacity.guard_rest_growth(*args)
                self.assertEqual(api.call_count, 2)

    def test_accelerate_only_on_warm_cpu_and_healthy_pool(self):
        hpa, changes = self.pressure_fixture()
        pool = self.pool
        pool.fast_rest_hpa = True
        self.sample.update(waiting=0)
        initial = json.dumps(hpa["spec"], sort_keys=True)
        rows = self.pages["--raw"]["items"][:3]
        for row in rows:
            row["containers"][0]["usage"]["cpu"] = "40m"
        self.assertEqual(pool.guarded_demand(100)["restGrowth"], "normal")
        for row in rows:
            row["containers"][0]["usage"]["cpu"] = "55m"
        self.assertEqual(pool.guarded_demand(105, preview=True)["restGrowth"], "accelerate")
        self.assertFalse(changes)
        self.assertEqual(pool.guarded_demand(105)["restGrowth"], "accelerate")
        up = hpa["spec"]["behavior"]["scaleUp"]
        self.assertEqual(up["stabilizationWindowSeconds"], 0)
        self.assertEqual(up["policies"], [dict(type="Pods", value=1, periodSeconds=15)])
        self.assertEqual(pool.guarded_demand(110)["restGrowth"], "accelerated")
        with patch.dict(hpa["spec"], maxReplicas=6):
            self.assertEqual(pool.guarded_demand(115)["restGrowth"], "external")
        pool.fast_rest_hpa = False
        self.assertEqual(pool.guarded_demand(120)["restGrowth"], "normalize")
        self.assertEqual(json.dumps(hpa["spec"], sort_keys=True), initial)
        self.assertEqual(hpa["metadata"]["annotations"], {})
        self.assertEqual(len(changes), 2)
        self.assertFalse(pool.cloud.mock_calls)

    def test_fast_growth_grace_is_bounded_and_does_not_reduce_ess_windows(self):
        hpa, changes = self.pressure_fixture()
        self.pool.fast_rest_hpa = True
        self.sample.update(waiting=0)
        demand = self.pool.guarded_demand
        self.assertEqual(demand(100)["restGrowth"], "accelerate")
        with patch.object(capacity, "_project_cpu", side_effect=ValueError("rolling")):
            self.assertEqual(demand(115)["restGrowth"], "grace")
            self.assertEqual(demand(125)["restGrowth"], "grace")
            self.assertEqual(demand(130)["restGrowth"], "normalize")
        self.assertEqual(len(changes), 2)
        history = {}
        for t in range(0, 31, 5):
            action, history = compute.decision(dict(signal="up", sampledAt=t), history, t,
                                               dict(upWindows=3), min_interval=15)
            self.assertEqual(action, "up" if t == 30 else "hold")

    def test_pressure_overrides_fast_growth_and_recovers_default_timing(self):
        hpa, changes = self.pressure_fixture()
        self.pool.fast_rest_hpa = True
        self.sample.update(waiting=0)
        demand = self.pool.guarded_demand
        self.assertEqual(demand(100)["restGrowth"], "accelerate")
        self.sample.update(waiting=1)
        self.assertEqual(demand(110)["restGrowth"], "freeze")
        up = hpa["spec"]["behavior"]["scaleUp"]
        self.assertEqual(up["selectPolicy"], "Disabled")
        self.assertEqual(up["stabilizationWindowSeconds"], 15)
        self.assertEqual(up["policies"][0]["periodSeconds"], 30)
        self.sample.update(waiting=0)
        self.assertEqual(demand(120)["restGrowth"], "frozen")
        self.assertEqual(demand(130)["restGrowth"], "restore")
        self.assertEqual(up["selectPolicy"], "Max")
        self.assertEqual(len(changes), 3)

    def test_failed_sample_cannot_reuse_previous_health(self):
        with patch.object(capacity,"_pool_sample",side_effect=TimeoutError()):
            result = self.pool.guarded_demand(100)
            self.assertEqual(result["database"]["status"],"unknown")
            self.assertEqual(result["signal"],"hold")
        self.assertEqual(self.pool.guarded_demand(115)["database"]["status"],"baseline")


class WriterMetrics(unittest.TestCase):
    @patch("http.client.HTTPConnection")
    def test_validate_service_endpoint_and_exporter(self, client):
        service = dict(kind="Service",metadata=dict(name="app-pg",namespace="ns",uid="svc",annotations={cluster_join.OWNER:"op"}),
                       spec=dict(type="ClusterIP",selector={"db":"1"}))
        endpoint = dict(addresses=["10.42.0.8"],targetRef=dict(kind="Pod",namespace="ns",uid="pod"),
                        conditions=dict(ready=True))
        page = dict(kind="EndpointSlice",addressType="IPv4",ports=[dict(name="metrics",port=9187)],endpoints=[endpoint],
                    metadata=dict(namespace="ns",labels={"kubernetes.io/service-name":"app-pg"},
                                  ownerReferences=[dict(controller=True,kind="Service",uid="svc")]))
        def request(*args):
            self.assertEqual(args, ("get","services,endpointslices.discovery.k8s.io","-o","json"))
            return json.dumps(dict(items=[service,page]))
        def read():
            return capacity._pool_sample(request, "ns","app","op")
        response = client.return_value.getresponse.return_value
        response.status = 200
        ok = b"sbi_pool_up 1\nsbi_pg_up 1\nsbi_pool_waiting 0\nsbi_pool_transactions_total 60\nsbi_pool_wait_seconds_total 0.05\n"
        ok += (b"sbi_pg_max_connections 100\nsbi_pg_reserved_connections 3\nsbi_pg_connections 16\nsbi_pg_streaming_replicas 2\n"
               b"sbi_pool_backends 8\nsbi_pool_backend_limit 32\nsbi_pool_clients 15\n")
        response.read.return_value = ok
        self.assertEqual(read(),dict(uid="pod",waiting=0,transactions=60,seconds=.05))
        for raw in (ok.replace(b"connections 100",b"connections 70"),ok+ok,ok.replace(b"0.05",b"nan"),ok.replace(b"0.05",b"1e400"),ok.replace(b"up 1",b"up 0"),b""):
            response.read.return_value = raw
            with self.assertRaises(ValueError):
                read()
        response.read.return_value = ok
        response.status = 503
        with self.assertRaises(ValueError):
            read()
        client.reset_mock()
        for change in (dict(addresses=["169.254.169.254"]),dict(conditions=dict(ready=False))):
            with patch.dict(endpoint,change), self.assertRaises(ValueError):
                read()
        client.assert_not_called()
