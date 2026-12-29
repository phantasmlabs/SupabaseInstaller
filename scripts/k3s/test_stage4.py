import copy
import hashlib
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest

import standard_envoy as envoy
import v3_joint_assets as assets
import v3_worker_limits as limits
import workloads


class Gateway(unittest.TestCase):
    def test_only_reversible_gateway_rules_and_new_private_export(self):
        keys=dict(supabasePublishableKey="sb_publishable_"+"a"*22+"_"+"b"*8,
                  supabaseSecretKey="sb_secret_"+"c"*22+"_"+"d"*8,
                  anonKeyAsymmetric="x.y."+"z"*86,serviceRoleKeyAsymmetric="s.t."+"u"*86)
        raw=envoy.v3_auth_gateway.rules(keys)
        self.assertEqual(envoy.opaque_keys(raw),keys)
        self.assertIsNone(envoy.opaque_keys(envoy.v3_auth_gateway.rules(None)))
        with self.assertRaises(ValueError):
            envoy.opaque_keys(raw+b"additional directive;")
        with TemporaryDirectory() as temp:
            folder=Path(temp).resolve()/"candidate"
            files={"a":b"test-a-private","b":b"test-b-private"}
            plan=dict(sha256="1"*64,configs={k:hashlib.sha256(v).hexdigest() for k,v in files.items()})
            with self.assertRaises(ValueError):
                envoy.write_candidate(folder,files,plan,"incorrect")
            self.assertFalse(folder.exists())
            envoy.write_candidate(folder,files,plan,plan["sha256"])
            for file in folder.iterdir():
                self.assertEqual(file.stat().st_mode&0o777,0o600)
            self.assertNotIn(b"private",(folder/"receipt.json").read_bytes())
            with self.assertRaises(FileExistsError):
                envoy.write_candidate(folder,files,plan,plan["sha256"])

    def test_cache_and_system_isolation(self):
        addresses = {k:"10.1.0.2:"+str(port) for k,port in envoy.gateway.ROUTES.items()}
        cache = dict(table="public_items")
        info = envoy.contract("shop.test",addresses,cache)
        self.assertTrue(info["cacheFallback"]["anonymousExactGetOnly"])
        self.assertFalse(info["mirror"])
        with self.assertRaises(ValueError):
            envoy.configuration("shop.test","a",[],addresses,cache=cache)
        addresses["system-bgsgs"] = addresses["functions"]
        with self.assertRaises(ValueError):
            envoy.contract("shop.test",addresses)

    def test_modified_asset(self):
        with TemporaryDirectory() as root:
            file = Path(root)/"base"
            file.write_text("{}")
            with self.assertRaises(ValueError):
                envoy.official(file)


class Worker(unittest.TestCase):
    def setUp(self):
        items = workloads.render("demo","shop","credentials")["items"]
        self.config = items[0]
        self.dep = next(d for d in items if d["kind"]=="Deployment" and d["metadata"]["name"]=="shop-functions")
        self.dep["metadata"]["annotations"] = {limits.MARK:"{}"}
        self.spec = self.dep["spec"]["template"]["spec"]
        self.p = SimpleNamespace(id="ha.k3s-one",config=lambda ref:self.config,
            cfg=dict(namespace="demo",application="shop",functionWrite=True,
                     workerBudget=dict(parallelism=1,totalMs=410000,idleMs=160000)))

    def test_budget(self):
        c = dict(resources=dict(requests=dict(memory="256Mi")))
        for edits in (dict(memoryLimitMb="161"),dict(workerTimeoutMs="160000"),dict(memoryLimitMb="016")):
            with self.assertRaises(ValueError):
                limits.arguments(c,self.p.cfg,edits)
        self.assertEqual(limits.arguments(c,self.p.cfg,dict(memoryLimitMb="160"))[-1],"1")
        self.p.cfg["workerBudget"]["parallelism"] = 2
        with self.assertRaises(ValueError):
            limits.arguments(c,self.p.cfg,dict(memoryLimitMb="81"))
        self.assertEqual(limits.arguments(c,self.p.cfg,{}),limits.BASE)

    def test_replica_drift_and_foreign_source(self):
        pod = dict(metadata=dict(namespace="demo",labels=self.dep["spec"]["selector"]["matchLabels"]),
                   status=dict(conditions=[dict(type="Ready",status="True")]),spec=copy.deepcopy(self.spec))
        self.p.call = lambda *args,**kwargs:json.dumps(dict(items=[pod]))
        self.assertTrue(limits.applied(self.p,self.dep))
        pod["spec"]["containers"][0]["args"].append("--unexpected")
        self.assertFalse(limits.applied(self.p,self.dep))
        self.config["metadata"]["annotations"]={"supabase-manager.io/elastic-install":"two"}
        with self.assertRaises(ValueError):
            limits.source(self.p,self.dep)

    def test_restore_preserves_customer_and_verifier(self):
        data = {"customer.index.ts":"Deno.serve(()=>new Response('ok'))"}
        data["main.index.ts"] = limits.render(workloads.DISPATCHER.replace("__NAMES__",'["customer"]'),
                                              dict(memoryLimitMb="140",workerTimeoutMs="85000"))
        saved = dict(inputs={"configmap/code":dict(data=data)},functions=dict(config="code"),
                     binding=dict(namespace="demo",name="shop"))
        with TemporaryDirectory() as root:
            assets.materialize(Path(root),saved)
            self.assertEqual((Path(root)/"functions/customer/index.ts").read_text(),data["customer.index.ts"])
        data["main.index.ts"] += "// unexpected"
        with TemporaryDirectory() as root, self.assertRaises(ValueError):
            assets.materialize(Path(root),saved)
