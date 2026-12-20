import os
import unittest
from unittest.mock import patch
import project_network as net
import cluster_join

NODES = [dict(ip="10.8.1.1", uid="one", name="primary", control=True)]
TARGET = dict(host="10.8.1.2", role="mixed")


class Network(unittest.TestCase):
    def setUp(self):
        env = patch.dict(os.environ, SBI_JOIN_ALIYUN_GROUPS="i-a:sg-a,i-b:sg-b")
        env.start()
        self.addCleanup(env.stop)
        self.entries = [dict(InstanceId="i-"+name, Status="Running",
            VpcAttributes=dict(VpcId="vpc", PrivateIpAddress=dict(IpAddress=[ip])),
            SecurityGroupIds=dict(SecurityGroupId=["sg-"+name]))
            for name, ip in zip("ab", ["10.8.1.1","10.8.1.2"])]
        self.rules = {"sg-a": [], "sg-b": []}
        self.writes = []
        self.shared = False

    def api(self, action, **kw):
        group = kw.get("SecurityGroupId")
        if action == "DescribeSecurityGroups":
            return dict(TotalCount=2, SecurityGroups=dict(SecurityGroup=[
                dict(SecurityGroupId=g,ResourceGroupId="rg-shop") for g in self.rules]))
        if action == "DescribeInstances":
            rows = [e for e in self.entries if not group or group in e["SecurityGroupIds"]["SecurityGroupId"]]
            return dict(TotalCount=len(rows)+int(bool(group and self.shared)), Instances=dict(Instance=rows))
        if action == "DescribeSecurityGroupAttribute":
            return dict(SecurityGroupId=group, VpcId="vpc", Permissions=dict(Permission=self.rules[group]))
        self.assertEqual(action, "AuthorizeSecurityGroup")
        self.writes.append(group)
        for i in range(1, 10):
            prefix = f"Permissions.{i}."
            rule = {k[len(prefix):]:v for k,v in kw.items() if k.startswith(prefix)}
            if rule:
                self.assertEqual(rule["SourceCidrIp"], ("10.8.1.2" if group == "sg-a" else "10.8.1.1")+"/32")
                self.rules[group].append(rule)

    def test_reconcile_replay_and_worker_isolation(self):
        for role in ("worker","standby","mixed","witness"):
            with self.subTest(role=role):
                self.rules = {"sg-a": [], "sg-b": []}
                self.writes.clear()
                target = dict(TARGET,role=role)
                plan = net.plan(NODES,target,self.api)
                self.assertFalse(self.writes)
                net.apply(plan,NODES,target,self.api)
                self.assertEqual(self.writes,["sg-a","sg-b"])
                if role == "worker":
                    self.assertEqual({r["PortRange"] for r in self.rules["sg-b"]},{"8472/8472","10250/10250"})
                    self.assertNotIn("2379/2380",str(self.rules))
                done = net.plan(NODES,target,self.api)
                self.assertEqual(done["missing"],[])
                net.apply(done,NODES,target,self.api)
                self.assertEqual(len(self.writes),2)

    def test_changed_or_shared_binding_rejected(self):
        original = net.plan(NODES,TARGET,self.api)
        with self.assertRaises(net.CheckFailure):
            net.apply(original,[dict(NODES[0],uid="other")],TARGET,self.api)
        self.shared = True
        with self.assertRaises(net.CheckFailure):
            net.apply(original,NODES,TARGET,self.api)
        self.shared = False
        self.entries[0]["VpcAttributes"]["VpcId"]="other"
        with self.assertRaises(net.CheckFailure):
            net.plan(NODES,TARGET,self.api)
        self.assertFalse(self.writes)

    def test_timed_out_only_if_planned_and_mandatory_on_apply(self):
        from argparse import Namespace
        args = Namespace(server=NODES[0]["ip"])
        def run(cmd):
            return '[{"prefsrc":"10.8.1.2"}]' if cmd.startswith("ip ") else "124"
        report = {"networkPreview": True}
        cluster_join._check_network(run,args,TARGET,report)
        plan = net.plan(NODES,TARGET,self.api)
        self.assertIn("private /32",net.notice(plan,TARGET,report))
        for stale in (None,dict(plan,missing=[])):
            with self.assertRaises(net.CheckFailure):
                net.notice(stale,TARGET,report)
        with self.assertRaises(net.CheckFailure):
            cluster_join._check_network(run,args,TARGET)

    def test_scope_discovery_without_host_configuration(self):
        with patch.dict(os.environ,SBI_JOIN_ALIYUN_GROUPS="",SBI_JOIN_ALIYUN_RESOURCE_GROUP="rg-shop"):
            plan = net.plan(NODES,TARGET,self.api)
            self.assertEqual(len(plan["missing"]),7)
            self.assertEqual(plan["owners"][TARGET["host"]],["i-b","sg-b"])
            self.entries[1]["SecurityGroupIds"]["SecurityGroupId"].append("sg-a")
            with self.assertRaises(net.CheckFailure):
                net.plan(NODES,TARGET,self.api)

    def test_deny_and_unmanaged(self):
        self.rules["sg-a"].append(dict(IpProtocol="ALL",PortRange="-1/-1",Policy="Drop",SourceCidrIp="10.0.0.0/8"))
        with self.assertRaises(net.CheckFailure):
            net.plan(NODES,TARGET,self.api)
        with patch.dict(os.environ,SBI_JOIN_ALIYUN_GROUPS=""):
            self.assertIsNone(net.plan(NODES,TARGET,self.api))
        self.assertFalse(self.writes)


class ConsoleNetwork(unittest.TestCase):
    def test_plan_only_then_missing_grant_blocks_install(self):
        import project_servers as ps
        from pathlib import Path
        from tempfile import TemporaryDirectory
        from argparse import Namespace
        from contextlib import ExitStack, nullcontext
        with TemporaryDirectory() as tmp, ExitStack() as stack:
            args = Namespace(state=Path(tmp), runtime=Path(tmp), cluster="c", namespace="sbi-shop",
                             namespace_uid="uid", operation="a"*32, server="10.8.1.1",
                             project="shop", digest="c"*64)
            service = ps.Console(args)
            def stub(module, name, value=None):
                return stack.enter_context(patch.object(module,name,return_value=value))
            stub(ps.cluster_join,"status",NODES)
            stub(ps.cluster_join,"_guard",True)
            stub(ps.cluster_join,"_check")
            stub(ps.cluster_join,"preview","new")
            stub(ps.aliyun_boot,"release_digest","version")
            stub(ps.ssh,"connect",nullcontext())
            stub(ps.ssh,"preflight","new")
            stub(net,"plan",dict(missing=[["10.8.1.1","10.8.1.2","tcp","6443/6443"]]))
            join = stub(ps.cluster_join,"join")
            apply = stub(net,"apply")
            req = dict(action="plan", provider="ssh", privateKey="example-key", host="10.8.1.2",
                       port=22, user="root", fingerprint="pin")
            response = service.request(dict(service.binding, request=req))
            self.assertIn("TCP 6443", response["progress"])
            apply.assert_not_called()
            with patch.object(ps.threading,"Thread") as thread:
                service.request(dict(service.binding,request=dict(action="apply",
                    approval=response["plan"]["approval"],privateKey="example-key")))
                apply.side_effect = net.CheckFailure("RAM blocked")
                service.execute(*thread.call_args.kwargs["args"])
            join.assert_not_called()
            self.assertEqual(service.record["error"],"RAM blocked")
            self.assertNotIn("example-key",service.path.read_text())
