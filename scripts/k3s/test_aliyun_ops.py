import base64
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import uuid

import aliyun_ops as ops
import elastic_pg
import workloads


class Maintenance(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        (self.root/"lock").touch()
        self.plan = dict(name="shop", mode="single", region="cn-hangzhou", accountId="123456", diskGiB=100,
                         existing=True, instanceId="i-host", nodes=[], profile="test", instanceType="ecs.g7.large",
                         bucket="test", template={}, maxWorkers=0)
        self.done = dict(installed=True, instances=[], cluster="cluster")
        self.commands = []
        self.account = "123456"
        self.anchor = "i-host"
        self.result = dict(nodes=1, readyNodes=1, database=True, watch=True, extra="untrusted",
                           services={role:[1,1] for role in ops.ROLES})

    def run_cli(self, argv):
        action = argv[2]
        self.commands.append(action)
        result = dict(RequestId="r")
        if action == "GetCallerIdentity":
            result["AccountId"] = self.account
        elif action == "GetStack":
            result.update(StackId="stack", StackName="sbi-shop-base", Status="CREATE_COMPLETE", Outputs=[
                dict(OutputKey="DataAId", OutputValue=self.anchor), dict(OutputKey="Bucket", OutputValue="test")])
        elif action == "RunCommand":
            self.assertEqual(argv[argv.index("--InstanceId.1")+1],"i-host")
            cmd = base64.b64decode(argv[argv.index("--CommandContent")+1]).decode()
            self.assertIn("shop cluster inspect", cmd)
            compile(cmd.split("<<'PY'\n")[1].rsplit("\nPY",1)[0], "<ops>", "exec")
            result.update(InvokeId="t-abc", CommandId="c-abc")
        elif action == "DescribeInvocationResults":
            row = dict(InvokeId="t-abc", CommandId="c-abc", InstanceId="i-host", InvocationStatus="Success",
                       ExitCode=0, Dropped=0, Output=base64.b64encode(json.dumps(self.result).encode()).decode())
            result.update(Invocation=dict(InvocationResults=dict(InvocationResult=[row]), TotalCount=1))
        elif action == "DescribeScalingGroups":
            result.update(TotalCount=1, ScalingGroups=[dict(ScalingGroupId="asg-group", TotalCapacity=0,
                          ActiveScalingConfigurationId="asc-project", MaxSize=1, MinSize=0, ScalingPolicy="release",
                          EnableDesiredCapacity=False, HealthCheckType="NONE", LifecycleState="Inactive")])
        elif action == "DescribeScalingInstances":
            result.update(TotalCount=0, ScalingInstances=[])
        else:
            self.fail(action)
        return result

    def invoke(self, action="inspect"):
        token = str(uuid.uuid5(uuid.NAMESPACE_URL, ops.auto.digest([self.plan, "base", {}])))
        for file, obj in [("plan", self.plan), ("base", dict(id="stack", token=token)), ("done", self.done)]:
            (self.root/(file+".json")).write_text(json.dumps(obj))
        return ops.operate(self.root, action, self.run_cli)

    def test_status(self):
        report = self.invoke()
        self.assertTrue(report["healthy"])
        self.assertEqual(report["groupState"], "disabled")
        self.assertNotIn("untrusted", json.dumps(report))
        self.result.update(readyNodes=0, database=False)
        self.result["services"]["auth"] = [0,1]
        self.assertEqual(self.invoke()["issues"], ["nodes","auth","database"])
        self.result["nodes"] = "sensitive"
        with self.assertRaisesRegex(ValueError, "invalid maintenance count"):
            self.invoke()

    def test_drift(self):
        self.plan.update(maxWorkers=1)
        self.done.update(workers=dict(ScalingGroupId="asg-group",ScalingConfigurationId="asc-project"))
        self.assertEqual(self.invoke()["issues"], ["ess"])

    def test_wrong_binding(self):
        with self.assertRaises(ValueError):
            self.invoke("release")
        self.assertFalse(self.commands)
        self.account = "123457"
        with self.assertRaisesRegex(ValueError,"account changed"):
            self.invoke("restart")
        self.account = "123456"
        self.anchor = "i-other"
        with self.assertRaisesRegex(ValueError,"wrong anchor"):
            self.invoke("restart")
        self.assertNotIn("RunCommand",self.commands)


class Remote(unittest.TestCase):
    def setUp(self):
        self.bootstrap = dict(identity=dict(cluster="cluster"), uid="ns", operation="bootstrap", v3Operation="operation")
        self.state = dict(identity=dict(cluster="cluster", namespaceUID="ns"), operation="operation", installed=True,
                          name="shop", namespace="sbi-shop")
        self.app = dict(name="rest", image=workloads.REST_IMAGE)
        self.restarted = []
        self.template = dict(spec=dict(containers=[self.app]))
        self.owner = "operation"

    def kube(self, action, ref, *args, **kwargs):
        if action == "get":
            if ref == "ns/kube-system":
                return json.dumps(dict(metadata=dict(uid="cluster")))
            if ref == "ns/sbi-shop":
                return json.dumps(dict(metadata=dict(uid="ns", labels={"sbi-aliyun-owner":"bootstrap"})))
            if ref == "nodes":
                return json.dumps(dict(items=[dict(metadata={},status=dict(conditions=[dict(type="Ready",status="True")]))]))
            spec = dict(replicas=1, strategy=dict(type="RollingUpdate", rollingUpdate=dict(maxUnavailable=0)),
                        template=self.template)
            meta = dict(uid="uid", namespace="sbi-shop", name=ref.split("/")[1], generation=1,
                        resourceVersion="6",annotations={elastic_pg.OWNER:self.owner})
            return json.dumps(dict(metadata=meta,spec=spec,status=dict(observedGeneration=1,availableReplicas=1,
                                                                      updatedReplicas=1)))
        if action == "patch":
            self.assertEqual(ref,"deployment/shop-rest")
            patchdata = json.loads(args[-1])
            self.assertEqual(patchdata["metadata"], dict(uid="uid",resourceVersion="6"))
            self.template.update(patchdata["spec"]["template"])
            self.restarted.append(ref)
        else:
            self.assertEqual((action, ref, args[0]),("rollout","status","deployment/shop-rest"))

    def invoke(self, action):
        with patch("release.kubectl",return_value=self.kube), patch("v3_metrics.wait_ready"), \
                patch("checkpoint.snapshot",side_effect=[self.bootstrap,self.state]):
            return ops._host("shop","cluster",action,ops.ROLES)

    def test_rest_only(self):
        self.assertEqual(self.invoke("inspect")["readyNodes"], 1)
        self.assertFalse(self.restarted)
        self.invoke("restart")
        self.assertEqual(self.restarted, ["deployment/shop-rest"])

    def test_reject_foreign_or_replaced_deployment(self):
        self.app["image"]="unexpected"
        with self.assertRaises(ValueError):
            self.invoke("restart")
        self.owner = "other"
        with self.assertRaises(ValueError):
            self.invoke("inspect")
        self.bootstrap["uid"]="replaced"
        with self.assertRaises(ValueError):
            self.invoke("restart")
        self.assertFalse(self.restarted)
