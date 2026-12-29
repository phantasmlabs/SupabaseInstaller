from copy import deepcopy
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
from urllib.parse import urlsplit

import checkpoint
import demand_adapter
import network_review as review
import v3_isolation as net
import v3_reads
import v3_route


class Network(unittest.TestCase):
    def setUp(self):
        self.db=dict(ip="10.1.0.1",name="first",uid="a")
        self.b=dict(ip="10.1.0.2",name="second",uid="b")
        self.r=dict(name="shop",namespace="lab",operation="a"*32,keysUID="db-uid",identity=dict(
            cluster="k",namespaceUID="n",starterRole="mixed",db=self.db,app=self.db,replicas=[self.b]))
        self.client=self.db["ip"]
        self.storage=("10.1.0.5",9000)

    def test_mixed_host_and_meter_are_scoped(self):
        opts=dict(ingress="host",meter=True,studio=True,analytics=True,studioAPI=self.client,
                  edge=[dict(ip="1.1.1.1",port=443)])
        plan=net.profile(self.r,self.client,self.storage,review=opts)
        def call(verb,ref,*args):
            if ref=="service/kubernetes":
                return json.dumps(dict(metadata=dict(uid="s"),spec=dict(clusterIP="10.43.0.1",
                    ports=[dict(port=443,targetPort=6443)])))
            return json.dumps(dict(metadata=dict(uid="e"),subsets=[dict(addresses=[dict(ip=self.client)],
                        ports=[dict(port=6443,protocol="TCP")])]))
        args=SimpleNamespace(**{k:self.r[k] for k in ("namespace","operation")},project="shop")
        with patch.object(review.compute_nodes,"_inventory",return_value=[(dict(self.db,ready=True,control=True),{})]):
            rules,_,_=demand_adapter.meter_policies(call,args,self.client)
        review.merge_meter(plan,rules)
        self.assertEqual(review.plan_steps(dict(batches=plan)),["meter","apps","edge","database","monitor","control"])
        self.assertNotIn("0.0.0.0/0",json.dumps(plan))
        self.assertNotIn("4369",json.dumps(plan))
        self.assertNotIn("5432",json.dumps(plan["edge"]))
        policy={p["metadata"]["name"]:p["spec"] for group in plan.values() for p in group}
        self.assertIn("shop-storage",json.dumps(policy["shop-isolate-realtime"]["ingress"]))
        self.assertIn("shop-realtime",json.dumps(policy["shop-isolate-storage"]["egress"]))
        self.assertIn("demand",json.dumps(policy["shop-isolate-functions"]["ingress"]))
        self.assertEqual(policy["shop-isolate-default"],dict(podSelector={},policyTypes=["Ingress","Egress"]))

    def test_protected_ports_foreign_host_and_storage_drift(self):
        for opts in (dict(edge=[dict(ip="1.1.1.1",port=5432)]),dict(redis=True),
                     dict(ingress="paired"),dict(edgeAPI="10.1.0.6"),dict(unknown=True)):
            with self.assertRaises(ValueError):
                review.reviewed(self.r,self.client,{"ingress":"host",**opts})
        with self.assertRaises(ValueError):
            review.reviewed(self.r,"10.1.0.9",dict(ingress="host"))
        pin=dict(storage=dict(host="files.example.org",ips=["10.1.0.5"],port=8443))
        url=urlsplit("https://files.example.org:8443")
        with patch.object(review.socket,"getaddrinfo",return_value=[(None,None,None,None,("10.1.0.5",8443))]):
            self.assertEqual(review.storage_endpoint(url,pin),("10.1.0.5",8443))
            pin["storage"]["ips"]=["10.1.0.6"]
            with self.assertRaises(ValueError):
                review.storage_endpoint(url,pin)

    def test_virtual_bucket_needs_its_actual_addresses(self):
        pin=dict(storage=dict(host="files.example.org",ips=["10.1.0.5"],port=443))
        url=urlsplit("https://files.example.org")
        def resolve(host,port,**kwargs):
            ip="10.1.0.6" if host=="documents.files.example.org" else "10.1.0.5"
            return [(None,None,None,None,(ip,port))]
        with patch.object(review.socket,"getaddrinfo",side_effect=resolve):
            with self.assertRaises(ValueError):
                review.storage_endpoint(url,pin,bucket="documents")
            pin["storage"]["ips"].append("10.1.0.6")
            self.assertEqual(review.storage_endpoint(url,pin,bucket="documents"),("10.1.0.5",443))

    def test_only_reviewed_eventual_tables_and_stopped_slots(self):
        from test_v3_reads import ElasticReads
        fixture=ElasticReads()
        fixture.setUp()
        r=fixture.record
        route=v3_route.manifest(r,"10.43.0.3")
        reader=v3_reads.manifest(r,fixture.member,fixture.vip)
        services={"shop-rest":{"spec":{"clusterIP":"10.43.0.3"}},"shop-pg":{"spec":{"clusterIP":fixture.vip}},
            "shop-read":dict(metadata=dict(annotations={net.entry.OWNER:r["operation"]}),
            spec=dict(type="ClusterIP",selector=route["selector"]["matchLabels"],ports=[dict(port=3000,targetPort=3000)]))}
        def inspect():
            expected=review.extras(r,dict(readers=True))
            review.check_readers(r,expected,services,
                [dict(metadata=dict(name="shop-read"),spec=route),dict(metadata=dict(name="shop-ro-1"),spec=reader)])
            return expected
        self.assertIn("shop-ro-1",inspect())
        reader["replicas"]=0
        self.assertNotIn("shop-ro-1",inspect())
        r["identity"]["readPolicy"]["eventualTables"]=["another_table"]
        with self.assertRaises(ValueError):
            inspect()

    def test_one_batch_then_uid_pinned_rollback(self):
        opts=dict(ingress="host")
        plan=dict(controller={},credentials={},services={},specs={},nodes={},deployments={},
                  storage=list(self.storage),batches=net.profile(self.r,self.client,self.storage,review=opts))
        live={}
        def call(verb,*args,body):
            fields=json.loads(body)
            if verb=="delete":
                key=args[1].split("/")[-1]
                self.assertEqual(fields["preconditions"],{k:live[key]["metadata"][k] for k in ("uid","resourceVersion")})
                del live[key]
                return b""
            self.assertEqual(verb,"create")
            name=fields["metadata"]["name"]
            if "--dry-run=server" not in args:
                self.assertNotIn(name,live)
                fields["metadata"].update(uid="u-"+name,resourceVersion="9")
                live[name]=deepcopy(fields)
            return json.dumps(fields)
        with tempfile.TemporaryDirectory() as tmp,checkpoint.locked(Path(tmp)/"net") as journal, \
             patch.object(review,"build",return_value=(self.r,plan,{})),patch.object(review,"credentials",return_value={}), \
             patch.object(review,"controller",return_value={}),patch.object(review,"guard_bindings",return_value={}), \
             patch.object(net,"audit",return_value=self.storage),patch.object(net,"inventory",return_value={}), \
             patch.object(net.v3_recovery,"check"),patch.object(net,"items",side_effect=lambda _,k:list(live.values()) if k=="networkpolicies" else []):
            def run(**changes):
                return review.operation(call,{},self.client,{},opts,journal,**changes)
            first=run()
            with self.assertRaises(ValueError):
                run(apply="0"*64)
            self.assertEqual(live,{})
            second=run(apply=first["sha256"])
            self.assertEqual((second["next"],second["rollback"]),("edge","apps"))
            uid=next(iter(live.values()))["metadata"]
            prior=uid["uid"]
            uid["uid"]="other"
            with self.assertRaises(ValueError):
                run(undo=second["sha256"])
            self.assertEqual(len(live),len(plan["batches"]["apps"]))
            uid["uid"]=prior
            self.assertEqual(run(undo=second["sha256"]),first)
            self.assertEqual(live,{})
