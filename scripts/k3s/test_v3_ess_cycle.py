import unittest
import json
from unittest.mock import Mock, patch
import aliyun_runtime
import test_ess
import test_ecs
import v3_ess_cycle as cycle


class V3ESS(unittest.TestCase):
    def test_fixed_rest_burst_needs_cpu_node_pressure_and_pinned_pod(self):
        from test_capacity import CapacityTest
        env = CapacityTest()
        env.setUp()
        env.full()
        node = env.node()
        dep = env.objects["deployment/shop-rest"]
        dep["spec"].update(replicas=1)
        dep["spec"]["template"]["spec"]["nodeName"] = "a"
        dep["status"].update(replicas=1, readyReplicas=1, availableReplicas=1, updatedReplicas=1)
        pod = env.pods[0]
        env.pods[:] = [pod]
        env.hpas.clear()
        pool = Mock(app="shop", ns="lab", cfg=dict(anchor=env.seats[0]))
        def get(verb, ref, *args):
            if ref == "pods":
                return json.dumps(dict(items=[pod]))
            return env.call(verb, ref, *args)
        pool.call = get
        self.assertEqual(cycle.burst_pressure(pool, pod)["signal"], "up")
        with self.assertRaisesRegex(ValueError, "REST changed"):
            cycle.burst_pressure(pool, dict(metadata=dict(uid="other")))
        node["usage"]["cpu"] = "1"
        self.assertEqual(cycle.burst_pressure(pool, pod)["signal"], "hold")
        node["usage"]["memory"] = "14Gi"
        env.cpu[0]["containers"][0]["usage"]["cpu"] = "5m"
        self.assertEqual(cycle.burst_pressure(pool, pod)["signal"], "hold")
        env.hpas.append(dict(spec=dict(scaleTargetRef=dict(name="shop-rest"))))
        with self.assertRaisesRegex(ValueError, "HPA"):
            cycle.burst_pressure(pool, pod)
        pool.reserve.assert_not_called()

    def test_nat_observation(self):
        rows = ["IP 10.42.0.8.3000 > "+peer+": Flags [P.], seq 100:300, ack 99, win 498"
                for peer in ["10.42.0.1.31011","172.25.162.235.57692"]]
        self.assertEqual(cycle.response_count(rows, "10.42.0.8"), 1)
        self.assertEqual(cycle.response_count(rows, "10.42.0.9"), 0)
        self.assertEqual(cycle.response_count(rows+[rows[0].replace("ack 99", "ack 42")], "10.42.0.8"), 2)

    def test_controller_policy(self):
        ecs = dict(test_ecs.CONFIG, imageId="ubuntu_26_04_x64_20G_alibase_20261126.vhd")
        inputs = dict(name="shop",cluster=test_ecs.CLUSTER,anchorIp="10.0.0.1", maxWorkers=1,
                      digest="a"*64,ecs=ecs,ess=test_ess.GROUP)
        node = dict(name="primary",uid="uid",ip="10.0.0.1",ready=True,control=True,schedulable=True)
        cfg = aliyun_runtime.policy(inputs, [node])
        self.assertEqual(cfg["maxNodes"], 2)
        self.assertEqual(cfg["join"]["knownHosts"], "ecs-identity")
        self.assertEqual(cfg["maxMonthlyCents"], 744 * ecs["maxHourlyCents"])
        with self.assertRaises(ValueError):
            aliyun_runtime.policy(inputs, [dict(node,ip="10.0.0.2")])

    def test_failed_join_releases_only_reserved_instance(self):
        pool = Mock()
        w = dict(ip="10.0.0.2", id="i-worker")
        pool.cfg = dict(cluster="uid",anchor={"ip":"10.0.0.1"})
        w["name"]="worker"
        pool.data = dict(pending=dict(action="joining",worker=w),workers=[])
        pool.cloud.remove_worker.side_effect = [False, True]
        pool.cloud.check_group.return_value = {"TotalCapacity":0}
        with patch.object(cycle.c.nodes,"discover",return_value=[]), patch.object(cycle.time,"sleep"), \
                patch.object(cycle.c,"initial_policy",return_value=pool.cfg):
            cycle.cleanup(pool)
        pool.cloud.remove_worker.assert_called_with(w)
        pool.cloud.submit.assert_not_called()
        self.assertIsNone(pool.data["pending"])
