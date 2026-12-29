import json
import unittest
from unittest.mock import patch

import aliyun_console as bridge
from test_aliyun_console import PLAN, REGION
import test_aliyun_auto as flow


class Delegation(unittest.TestCase):
    def setUp(self):
        self.flow = flow.Flow()
        self.flow.setUp()
        self.addCleanup(self.flow.doCleanups)
        self.account = self.flow.inv.account
        self.arn = f"acs:ram::{self.account}:role/Installer"
        self.session = f"acs:ram::{self.account}:assumed-role/installer/sbi-installer"
        self.calls = []
        self.open()
        self.configure_cli = self.console.configure
        for name in ("configure","prerequisites"):
            m=patch.object(bridge.RegionalConsole, name)
            setattr(self,name,m.start())
            self.addCleanup(m.stop)

    def open(self, write=True):
        self.console = bridge.RegionalConsole(self.flow.root, REGION, "source", self.arn,
                                              self.flow.root/"offline","a"*64,self.run_cli,
                                              **(dict(project="shop",target="new",controller="i-controller")
                                                 if write else {}))

    def run_cli(self,argv):
        action,profile = argv[2],argv[4]
        self.calls.append((action,profile))
        if profile == self.console.SOURCE:
            self.assertIn(action,("DescribeInstances","GetCallerIdentity"))
        else:
            self.assertEqual(profile,self.console.DEPLOY)
        if action=="GetCallerIdentity":
            return dict(RequestId="r",AccountId=self.account,Arn=self.session)
        if action=="DescribeInstances" and "--InstanceIds" not in argv:
            return dict(RequestId="r",TotalCount=1,Instances=dict(Instance=[self.flow.inv.anchor]))
        if action == self.flow.fail:
            raise ValueError("hidden")
        return self.flow.run_cli([*argv[:4],"test",*argv[5:]])

    def request(self,**req):
        result=self.console.handle(req)
        self.assertTrue(result.get("busy"),result)
        self.console.thread.join(5)
        state=self.console.handle({"action":"status"})
        self.assertFalse(state["busy"])
        self.assertNotIn("hidden",json.dumps(state))
        self.assertNotIn(self.arn,json.dumps(state))
        return state

    def connect(self):
        return self.request(action="connect",region=REGION)

    def test_inventory_does_not_grant_deployment_and_preserves_job(self):
        self.console.controller = "i-host"
        state = self.connect()
        self.assertEqual(state["hosts"],[])
        self.assertEqual(state["inventory"][0]["id"],"i-host")
        self.flow.inv.anchor["Status"]="Stopped"
        bridge.manager_request(self.console,dict(action="status"))
        self.console.thread.join(5)
        state=self.console.status()
        self.assertFalse(state["busy"])
        self.assertEqual(state["action"],"connect")
        self.assertEqual(state["inventory"][0]["status"],"Stopped")
        self.assertEqual(state["hosts"],[])

    def test_inventory_without_authority(self):
        self.console.arn = ""
        state = self.connect()
        self.assertTrue(state["inventoryOnly"] and state["connected"] and state["hosts"])
        self.assertIn('Read-only',state['error'])
        self.assertTrue(all(c[1]==self.console.SOURCE for c in self.calls))
        self.assertTrue(self.console.handle(PLAN)["blocked"])
        self.assertTrue(self.console.handle(dict(action="connect",region="cn-other"))["blocked"])

    def test_unverified_identity_and_provider_error(self):
        self.session += "-wrong"
        self.assertIn('AssumeRole',self.connect()['error'])
        self.session=self.session.removesuffix("-wrong")
        self.flow.fail='ValidateTemplate'
        state=self.connect()
        self.assertIn('ROS',state['error'])
        self.assertTrue(state['inventoryOnly'] and state['connected'])
        self.assertTrue(self.console.handle(PLAN)["blocked"])
        self.flow.fail=None
        self.prerequisites.side_effect=ValueError('missing verified payload')
        self.assertIn('offline',self.connect()['error'])
        self.assertTrue(self.console.handle(PLAN)["blocked"])

    def test_confirmed_deployment_and_ops(self):
        self.assertNotIn('inventoryOnly',self.connect())
        self.assertTrue(any('ChainableRamRoleArn' in c.args for c in self.configure.call_args_list))
        state=self.request(**PLAN)
        self.assertNotIn("error",state)
        self.assertTrue(all(a.startswith(("Get","Describe","Validate")) for a,_ in self.calls))
        approval=state['projects'][0]['approval']
        req=dict(action="apply",name="shop",approval=approval)
        self.assertTrue(self.console.handle(dict(req,approval="f"*64))["blocked"])
        with patch('aliyun_ops.operate',return_value=dict(healthy=True)),patch.object(flow.boot,'package'), \
                patch.object(flow.boot,'probe'), patch.object(flow.boot,'install',return_value=('cluster','ssh-rsa AAAA')):
            state=self.request(**req)
            self.assertEqual(state["projects"][0]["stage"],"installed",state)
            self.assertTrue(self.request(action='inspect',name='shop')['projects'][0]['health']['healthy'])
        self.assertEqual(sum(a=='CreateStack' for a,_ in self.calls),1)
        self.assertFalse(any(a=='ExecuteScalingRule' for a,_ in self.calls))
        self.open()
        self.assertTrue(self.console.handle(req)['blocked'])
        self.assertEqual(self.connect()['projects'][0]['stage'],'installed')

    def test_lost_role_and_budget_guard(self):
        self.connect()
        state=self.request(**dict(PLAN,budgetCents=0))
        req=dict(action='apply',name='shop',approval=state['projects'][0]['approval'])
        self.assertIn('budget',self.request(**req)['error'])
        self.session='wrong'
        self.assertTrue(self.request(**req)['inventoryOnly'])
        self.assertTrue(self.console.handle(req)['blocked'])
        self.assertFalse(self.flow.stacks)

    def test_default_role_can_plan_but_not_apply(self):
        self.open(write=False)
        self.assertTrue(self.connect()["planOnly"])
        state = self.request(**PLAN)
        plan = state["projects"][0]
        self.assertEqual(plan["stage"], "planned")
        for action in ("apply", "restart", "inspect"):
            req = dict(action=action, name=plan["name"])
            if action != "inspect":
                req.update(approval=plan["approval"])
            self.assertTrue(self.console.handle(req)["blocked"])
        self.assertFalse(self.flow.stacks)
        self.console.delegated = True
        with self.assertRaisesRegex(ValueError, "preview only"):
            self.console.deployment_call(["aliyun","ros","CreateStack","--profile",
                                         self.console.DEPLOY,"--region",REGION])

    def test_pin(self):
        self.connect()
        self.assertTrue(self.console.handle(dict(PLAN, name="foreign"))["blocked"])
        self.assertTrue(self.console.handle(dict(PLAN, existing="i-controller"))["blocked"])
        with self.assertRaises(ValueError):
            bridge.RegionalConsole(self.flow.root, REGION, "source", self.arn,
                                   project="shop", target="i-controller",controller="i-controller")

    def test_cli_profile(self):
        with patch.object(bridge.subprocess, "run") as run:
            self.configure_cli(self.console.DEPLOY,
                "ChainableRamRoleArn", "--source-profile", self.console.SOURCE,
                "--ram-role-arn", self.arn, "--role-session-name", self.console.SESSION)
            self.assertEqual(run.call_args.args[0], ["aliyun","configure","set","--profile",
                "sbi-deploy","--mode","ChainableRamRoleArn","--region",REGION,
                "--source-profile","sbi-inventory","--ram-role-arn",self.arn,
                "--role-session-name","sbi-installer"])


class Policy(unittest.TestCase):
    def test_scope(self):
        from aliyun_permissions import policies
        result = policies("123456", REGION, "ctrl", "deploy")
        self.assertEqual(result["trust"]["Statement"][0]["Principal"], dict(RAM=["acs:ram::123456:role/ctrl"]))
        self.assertEqual(result["source"]["Statement"], [dict(Effect="Allow",Action="sts:AssumeRole",
                                                             Resource="acs:ram::123456:role/deploy")])
        self.assertNotIn("Resource", result["trust"]["Statement"][0])
        for statement in result["deploy"]["Statement"]:
            actions = statement["Action"]
            for action in actions if isinstance(actions, list) else [actions]:
                self.assertTrue(action.startswith("ecs:Describe") and "*" not in action)
                if statement["Resource"] == "*":
                    self.assertIn(action, ("ecs:DescribePrice","ecs:DescribeAvailableResource"))
        for field, value in enumerate(("123*","cn-*","ctrl*","Ctrl")):
            args = ["123456", REGION, "ctrl", "deploy"]
            args[field] = value
            with self.assertRaises(ValueError):
                policies(*args)
