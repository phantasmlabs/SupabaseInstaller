import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest import TestCase
from unittest.mock import patch

import project_starter as ha
import project_servers
import standard_entry
import standard_gateway
import starter_evolve
import v3_auth_gateway


class StandardManager(TestCase):
    def setUp(self):
        tmp=TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.args=SimpleNamespace(project="shop",cluster="cluster",namespace="lab",namespace_uid="ns",
            operation="a"*32,server="10.0.0.1",state=Path(tmp.name),guard_socket="guard")
        self.nodes=[dict(name=k,uid=k,role=role,ip="10.0.0."+str(i),ready=True)
                    for i,(k,role) in enumerate(zip("abc",("","mixed","witness")),1)]
        a,b,c=self.nodes
        self.record=dict(name="shop",namespace="lab",operation=self.args.operation,installed=True,
            identity=dict(cluster="cluster",namespaceUID="ns",single=True,db=a),
            evolution=dict(phase="complete",ha=dict(identity=dict(db=a,replicas=[b],
                witness=c,starterRole="mixed"),database=dict(failover=dict(
                    phase="watch",anchor=a,armed=True,primary="shop-pg")))))
        self.binding=self.args.state/"binding"
        self.binding.write_text(json.dumps(dict(name="shop",namespace="lab",
            operation=self.args.operation,api="https://shop.test")))
        def stub(obj,key,**kw):
            p=patch.object(obj,key,**kw)
            self.addCleanup(p.stop)
            return p.start()
        stub(v3_auth_gateway,"BINDING",new=self.binding)
        stub(ha.cluster_join,"starter_config",return_value={})
        stub(ha.checkpoint,"snapshot",return_value=self.record)
        stub(starter_evolve,"guard")
        stub(starter_evolve,"live_witness")
        self.sql=stub(starter_evolve.core_pg,"sql",return_value="1")
        stub(ha.subprocess,"run",return_value=SimpleNamespace(returncode=0))
        stub(standard_entry,"status",return_value=dict(phase="absent"))
        stub(standard_entry,"managed",return_value=True)
        self.gateway=stub(standard_gateway,"deploy")
        self.apply=stub(standard_entry,"deploy")
        self.request=dict(action="entryDeploy",uid="c")

    def test_authorized_once(self):
        self.assertTrue(ha.entry_deploy(self.args,None,self.nodes,self.request))
        self.gateway.assert_called_once_with(None,self.record,api_host="shop.test")
        self.assertTrue(self.apply.call_args_list[0].kwargs["preview"])
        self.apply.assert_called_with(None,self.record,image="haproxy:3.0",api_host="shop.test",port=18443)

    def test_external_gateway_preserved(self):
        standard_entry.managed.return_value=False
        self.assertTrue(ha.entry_deploy(self.args,None,self.nodes,self.request))
        self.gateway.assert_not_called()
        self.assertEqual(self.apply.call_args.kwargs["port"],443)

    def test_reject_stale_untrusted_or_unsynchronized(self):
        for request in [dict(self.request,uid="a"),dict(self.request,image="other")]:
            with self.assertRaises(ValueError):
                ha.entry_deploy(self.args,None,self.nodes,request)
        self.sql.return_value="0"
        with self.assertRaises(ValueError):
            ha.entry_deploy(self.args,None,self.nodes,self.request)
        self.sql.return_value="1"
        self.binding.write_text(self.binding.read_text().replace("lab","wrong"))
        with self.assertRaises(ValueError):
            ha.entry_deploy(self.args,None,self.nodes,self.request)
        self.apply.assert_not_called()

    def test_console_forwards_only_pinned_witness(self):
        service=project_servers.Console(self.args)
        with patch.object(ha.cluster_join,"status",return_value=self.nodes),patch.object(
                ha.cluster_join,"_guard",return_value=True) as guard,patch.object(
                service,"status",return_value={"cluster":"cluster"}):
            service.request(dict(service.binding,request=self.request))
            guard.assert_called_once_with(self.args,action="entryDeploy",uid="c")

    def test_havip_binding(self):
        vip="10.0.0.90"
        self.binding.write_text(json.dumps(dict(json.loads(self.binding.read_bytes()),entryHaVip=vip)))
        resources={}
        def call(action,ref,*args,body=None):
            if action=="get":
                return json.dumps(resources[ref]).encode() if ref in resources else b""
            self.assertEqual(action,"create")
            obj=json.loads(body)
            if obj["kind"]=="Service":
                obj["spec"]["clusterIP"]="10.43.0."+str(len(resources)+5)
            resources[obj["kind"].lower()+"/"+obj["metadata"]["name"]]=obj
            return b""
        self.assertTrue(ha.entry_deploy(self.args,call,self.nodes,self.request))
        self.assertEqual(len(resources),5)
        tls=resources["service/shop-havip"]["spec"]
        self.assertEqual(tls["externalIPs"],[vip])
        self.assertEqual(tls["externalTrafficPolicy"],"Local")
        health=resources["service/shop-havip-h"]["spec"]
        self.assertEqual(health["internalTrafficPolicy"],"Local")
        self.assertNotIn("externalIPs",health)
        self.assertEqual(ha.entry_status(self.args,call,self.record)["vipMode"],"aliyun-havip")
        tls["externalIPs"].append("10.0.0.91")
        self.assertEqual(ha.entry_status(self.args,call,self.record)["phase"],"blocked")

    def test_conflicting_announcers_fail_before_changes(self):
        from unittest.mock import Mock
        base=json.loads(self.binding.read_bytes())
        for opts in [dict(entryHaVip="10.0.0.9",entryVIP="10.0.0.9"),
                     dict(entryHaVip="10.0.0.9"),dict(entryVIP="10.0.0.9")]:
            self.binding.write_text(json.dumps(dict(base,**opts)))
            with self.assertRaises(ValueError):
                ha.entry_deploy(self.args,Mock(return_value=b'"conflict"'),self.nodes,self.request)
            self.apply.assert_not_called()
            self.gateway.assert_not_called()
