import base64
import tempfile
import time
import unittest
from test_supabase_sql import use_sql_fixture
from pathlib import Path
from unittest.mock import Mock

import aliyun_single as single
from aliyun_console import RegionalConsole


class SingleTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        use_sql_fixture(self, Path(temp.name))
        self.root = Path(temp.name).resolve()
        self.plan = dict(hourlyCents=57, expires=int(time.time()) + 120)
        self.client = Mock()
        self.client.cfg = {}
        self.client.empty.return_value = 57
        self.client.submit.return_value = "asa-create"
        self.client.resolve.return_value = "i-new"
        self.client.node_name.return_value = "sbi-host"
        self.client.inspect_worker.return_value = dict(ip="10.1.0.2", status="Running")
        self.client.worker_key.return_value = "ssh-ed25519 " + base64.b64encode(b"test").decode()
        self.client.detach.return_value = "asa-detach"
        self.client.detached.return_value = True

    def reserve(self):
        return single.reserve(self.root, self.client, self.plan, "i-manager")

    def test_recovery_never_rebuys(self):
        first = self.reserve()
        self.assertEqual(first, self.reserve())
        self.assertEqual(first["id"], "i-new")
        self.client.submit.assert_called_once()
        self.client.detach.assert_called_once()
        self.assertEqual(self.client.fixed.call_count, 2)

    def test_lost_reply(self):
        self.client.submit.side_effect = TimeoutError
        with self.assertRaises(TimeoutError):
            self.reserve()
        with self.assertRaisesRegex(ValueError, "uncertain"):
            self.reserve()
        self.client.submit.assert_called_once()
        self.client.detach.assert_not_called()

    def test_controller_and_price_guard(self):
        self.client.empty.return_value = 58
        with self.assertRaises(ValueError):
            self.reserve()
        self.client.submit.assert_not_called()
        self.client.empty.return_value = 57
        self.client.resolve.return_value = "i-manager"
        with self.assertRaisesRegex(ValueError, "protected"):
            self.reserve()
        self.client.detach.assert_not_called()

    def test_failure_before_detach(self):
        self.client.worker_key.side_effect = ValueError("invalid signature")
        with self.assertRaisesRegex(ValueError, "invalid signature"):
            self.reserve()
        self.client.detach.assert_not_called()
        self.client.fixed.assert_not_called()

    def test_detach_never_releases(self):
        job = self.reserve()
        c = Mock()
        c.resolve.return_value = job["id"]
        c.members.return_value = {job["id"]: {}}
        c.api.return_value = {"ScalingActivityId":"asa-ok"}
        single.Launcher.detach(c,job)
        args,kw = c.api.call_args
        self.assertEqual(args, ("DetachInstances",))
        self.assertNotIn("RemovePolicy", kw)
        self.assertEqual(kw["InstanceIds.1"],job["id"])
        c.members.return_value = {"i-another":{}}
        with self.assertRaises(ValueError):
            single.Launcher.detach(c,job)
        c.api.assert_called_once()

    def test_only_approved_rule_can_be_submitted(self):
        cloud = Mock()
        b = RegionalConsole(self.root,"cn-hangzhou","anchor",run=cloud,
                            controller="i-manager",project="sbi-demo",target="new")
        b.single = Mock(cfg={"ess":{"ruleAri":"expected","groupId":"asg-project"}})
        b.delegated = True
        def call(action,*args):
            b.deployment_call(["aliyun","ess",action,"--profile",b.DEPLOY,"--region",b.region,*args])
        with self.assertRaises(ValueError):
            call("ExecuteScalingRule","--ScalingRuleAri","expected")
        b.operation="apply"
        for params in [("ExecuteScalingRule","--ScalingRuleAri","other"),("RemoveInstances",),
                       ("DetachInstances","--ScalingGroupId","asg-project","--InstanceIds.1","i-manager")]:
            with self.assertRaises(ValueError):
                call(*params)
        cloud.assert_not_called()
        call("ExecuteScalingRule","--ScalingRuleAri","expected")
        cloud.assert_called_once()

    def test_manager_apply_and_inspect_using_simulated_provider(self):
        from unittest.mock import patch, MagicMock
        from contextlib import ExitStack
        import json
        bridge = Mock(controller="i-manager", region="cn-hangzhou", profile="sbi-deploy")
        bridge.binding.return_value = dict(accountId="123456")
        bridge.identity.return_value = (None, "123456")
        bridge.directory.return_value = self.root
        bridge.approval.return_value = "approved"
        project = single.Project.__new__(single.Project)
        project.console = bridge
        project.cfg = dict(name="sbi-demo", account="123456",
                           ecs=dict(zone="cn-hangzhou-h", instanceType="ecs.u1-c1m2.large",systemDiskGiB=100))
        project.client = Mock(return_value=self.client)
        project.credentials = self.root
        (self.root/"login").write_text("dummy")
        project.inputs = Mock(return_value={})
        session = MagicMock()
        run = session.__enter__.return_value
        report = dict(nodes=1,readyNodes=1,database=True,watch=True,
                      services={r:[1,1] for r in single.aliyun_ops.ROLES})
        run.return_value = json.dumps(report)
        plan = dict(action="plan",name="sbi-demo",region=bridge.region,mode="single",
                    instanceType="ecs.u1-c1m2.large",diskGiB=100,maxWorkers=0,
                    origin="https://sbi-demo.test",budgetCents=0)
        apply = dict(action="apply",name=plan["name"],approval="approved")
        with ExitStack() as stack:
            stack.enter_context(patch.object(single.ssh,"connect",return_value=session))
            stack.enter_context(patch.object(single.ssh,"package"))
            stack.enter_context(patch.object(single.ssh,"preflight",return_value="node"))
            install = stack.enter_context(patch.object(single.ssh,"install",return_value="cluster"))
            project.execute(plan)
            with self.assertRaisesRegex(ValueError,"budget"):
                project.execute(apply)
            self.client.submit.assert_not_called()
            project.execute(dict(plan,budgetCents=57))
            with self.assertRaisesRegex(ValueError,"stale"):
                project.execute(dict(apply,approval="other"))
            self.client.submit.assert_not_called()
            project.execute(apply)
            project.execute(dict(action="inspect",name="sbi-demo"))
            self.assertTrue(json.loads((self.root/"sbi-demo"/"health.json").read_text())["healthy"])
            with self.assertRaises(ValueError):
                project.execute(apply)
            self.client.submit.assert_called_once()
            self.client.detach.assert_called_once()
            install.assert_called_once()
