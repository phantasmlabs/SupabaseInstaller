import base64
import copy
import json
from unittest import TestCase
from unittest.mock import Mock,patch

import v3_reads as r


class ElasticReads(TestCase):
    def setUp(self):
        self.primary,self.app,self.b,self.c,self.reader=[
            dict(name=s,uid=s+"-uid",ip="10.1.0."+str(i),cidr=f"10.42.{i}.0/24")
            for i,s in enumerate(("primary","app","b","c","reader"),1)]
        self.layout=dict(app=self.app,db=self.primary,replicas=[self.b,self.c],readers=[self.reader],
                         cidr=self.app["cidr"],readPolicy=r.policy(dict(eventualTables=["catalog_items"],upRps=3,downRps=1,upSamples=2,
                         downSamples=3,cooldown=2,maxLagBytes=65536)))
        self.ha=dict(phase="watch",generation=0,selector={"db":"writer"},serviceUID="vip")
        self.record=dict(operation="a"*32,name="shop",namespace="lab",identity=self.layout,
                         database=dict(failover=self.ha,replication=dict(identity=dict(system="123"))))
        self.member=dict(name="shop-ro-1",node=self.reader,generation=0,phase="active")
        self.vip="10.43.0.1"

    def test_isolated_pod(self):
        spec=r.manifest(self.record,self.member,self.vip)
        pod=spec["template"]["spec"]
        self.assertEqual(pod["nodeName"],"reader")
        self.assertFalse(any("hostPath" in v for v in pod["volumes"]))
        self.assertEqual(pod["volumes"][0],dict(name="data",emptyDir={}))
        self.assertEqual(spec["selector"]["matchLabels"],{"sbi-read":"shop-ro-1"})
        pg,pool,rest=pod["containers"]
        self.assertIn("default_transaction_read_only=on",pg["command"][2])
        self.assertIn("listen_addresses=127.0.0.1",pg["command"][2])
        source=next(v["value"] for v in pg["env"] if v["name"]=="SOURCE")
        self.assertIn("sslmode=verify-full",source)
        self.assertIn("user=sbi_read_stream application_name=shop-ro-1",source)
        self.assertNotIn("sbi_stream",source)
        self.assertEqual({v["name"] for v in pod["volumes"]},{"data","replica","pool","ca","tmp"})
        self.assertEqual(pool["name"],"pgbouncer")
        self.assertEqual(rest["name"],"rest")

    def test_dedicated_replication_user_and_pool(self):
        data={key:f"postgres://{user}:{'a'*64}@localhost:5432/postgres".encode()
              for user,key in r.v3_pool.ROLES.items()}
        data.update({"roles.sql":b"","ca.crt":b"ca","sodium":b"sodium",
                     "server.key":b"priv","server.crt":b"pub"})
        r.v3_pool.configure(data)
        r.bootstrap(data)
        self.assertNotIn(data["reader.pass"].split(b":")[-1].strip(),data["roles.sql"])
        self.assertEqual(r.hba(self.layout),["hostssl replication sbi_read_stream 10.42.5.0/24 scram-sha-256"])
        with patch.object(r.elastic_host,"create") as create,patch("v3_route.install"):
            r.install(Mock(),self.record,data)
            keys={k:base64.b64decode(v) for k,v in create.call_args.kwargs["data"].items()}
        self.assertEqual(keys["pool.users"].count(b"\n"),1)
        self.assertIn(b'"authenticator"',keys["pool.users"])
        self.assertIn(b"listen_addr = 127.0.0.1",keys["pool.ini"])
        self.assertIn(b"pool_mode = transaction",keys["pool.ini"])
        for node in (self.primary,self.app,self.b,self.c):
            with self.assertRaises(ValueError):
                r.hba(dict(self.layout,readers=[node]))

    def test_bad_thresholds_and_sample_resets(self):
        for bad in (dict(upRps=20),dict(upSamples=1),dict(cooldown=0),
                    dict(eventualTables=["orders"]),dict(eventualTables=["account_balance"]),
                    dict(eventualTables=["users"]),dict(eventualTables=["products","products"]),
                    dict(upSamples=True),dict(maxLagBytes=-1),dict(other=1)):
            with self.assertRaises(ValueError):
                r.policy(bad)
        state=dict(members=[])
        def tick(t,n,epoch="a"):
            return r.demand(state,dict(requests=n,active=0,epoch=epoch),self.layout["readPolicy"],t)
        self.assertEqual([tick(0,0),tick(1,4),tick(2,8,"b"),tick(3,0),tick(80,400)],5*[0])
        self.assertEqual([tick(81,404),tick(82,408)],[0,1])
        state.update(after=99)
        self.assertEqual(tick(83,500),0)

    def test_lifecycle_lag_and_generation(self):
        content=None
        def save(value):
            nonlocal content
            content=copy.deepcopy(value)
        journal=Mock(read=lambda:copy.deepcopy(content),write=save)
        deployed=[]
        def deploy(call,record,m,address,enable):
            deployed.append(enable)
            m["uid"]="slot"
        routes=[]
        def sample(call,record,readers,max_lag_bytes):
            routes.append(list(readers))
            return dict(epoch="e",active=0,requests=counter,healthy=list(readers) if healthy else [])
        def call(verb,name,*args):
            if name=="pods":
                return json.dumps(dict(items=[]))
            self.assertEqual(name,"service/shop-pg")
            return json.dumps(dict(metadata=dict(uid="vip",annotations={r.elastic_host.OWNER:"a"*32}),
                                   spec=dict(clusterIP=self.vip,selector=self.ha["selector"])))
        healthy=True
        with patch.object(r,"_candidates",side_effect=lambda c,r,ms,a:{m["name"]:"pod" for m in ms}),patch("v3_route.sample",side_effect=sample),patch.object(r,"_deployment",side_effect=deploy), \
                patch.object(r.compute.nodes,"discover",return_value=[dict(self.reader,ready=True,schedulable=True)]), \
                patch.object(r.time,"time") as clock:
            for t,counter in enumerate([0,4,8,12,16,20,20,20,20,20]):
                clock.return_value=t
                healthy=t!=4
                s=r.tick(call,self.record,journal)
                if t==4:
                    self.assertEqual(s["healthy"],[])
                    self.assertEqual(s["members"][0]["phase"],"active")
                if t==5:
                    self.assertEqual(s["healthy"],["shop-ro-1"])
                if t==8:
                    self.assertEqual(s["members"][0]["phase"],"draining")
                    self.assertEqual(deployed,[True])
            self.assertEqual(routes[-1],[])
            self.assertEqual(deployed,[True,False])
            self.assertEqual(s["members"],[])
            for t,counter in enumerate((25,30,35,40),10):
                clock.return_value=t
                r.tick(call,self.record,journal)
            self.ha.update(generation=1)
            clock.return_value=14
            self.assertEqual(r.tick(call,self.record,journal)["members"],[])
            self.assertEqual(deployed,[True,False,True,False])

    def test_never_scale_replaced_deployment(self):
        spec=r.manifest(self.record,self.member,self.vip)
        object_=dict(metadata=dict(uid="wrong",annotations={r.elastic_host.OWNER:"a"*32}),spec=spec)
        call=Mock(return_value=json.dumps(object_))
        with self.assertRaisesRegex(ValueError,"binding"):
            r._deployment(call,self.record,dict(self.member,uid="expected"),self.vip,False)
        call.assert_called_once()

    def test_replaced_pod_chain_is_not_admitted(self):
        m=dict(self.member,uid="pinned")
        def ref(kind,name,uid):
            return dict(kind=kind,name=name,uid=uid,controller=True,apiVersion="apps/v1")
        dep=dict(kind="Deployment",metadata=dict(name=m["name"],uid=m["uid"],
                 annotations={r.elastic_host.OWNER:self.record["operation"]}),
                 spec=r.manifest(self.record,m,self.vip))
        rs=dict(kind="ReplicaSet",metadata=dict(name="rs",uid="rs-uid",
                ownerReferences=[ref("Deployment",m["name"],m["uid"])]))
        pod=dict(metadata=dict(uid="pod",labels={"sbi-read":m["name"]},ownerReferences=[ref("ReplicaSet","rs","rs-uid")]),
                 spec=dict(nodeName="reader"))
        def call(verb,resource,*args,**kw):
            return json.dumps(dict(items=[pod] if resource=="pods" else [dep,rs]))
        self.assertEqual(r._candidates(call,self.record,[m],self.vip),{m["name"]:"pod"})
        second=dict(m,name="shop-ro-2")
        other=copy.deepcopy(pod)
        other["metadata"]["labels"]["sbi-read"]=second["name"]
        batch=Mock(side_effect=[json.dumps(dict(items=[other,pod,other])),json.dumps(dict(items=[rs,dep]))])
        self.assertEqual(r._candidates(batch,self.record,[m,second],self.vip),{m["name"]:"pod"})
        self.assertEqual(batch.call_count,2)
        self.assertEqual(r._candidates(Mock(side_effect=ValueError),self.record,[m],self.vip),{})
        for obj,key in ((rs["metadata"],"uid"),(pod["spec"],"nodeName"),
                        (dep["metadata"],"uid"),(rs["metadata"]["ownerReferences"][0],"uid")):
            with patch.dict(obj,{key:"wrong"}):
                self.assertEqual(r._candidates(call,self.record,[m],self.vip),{})

    def test_batch_isolates_readers_when_an_owner_changes(self):
        members=[]
        pods=[]
        objects=[]
        for index in ("1","2"):
            name="shop-ro-"+index
            m=dict(self.member,name=name,uid="deployment-"+index)
            members.append(m)
            def ref(kind,key,uid):
                return dict(kind=kind,name=key,uid=uid,controller=True,apiVersion="apps/v1")
            pods.append(dict(metadata=dict(uid="pod-"+index,labels={"sbi-read":name},
                ownerReferences=[ref("ReplicaSet","rs-"+index,"rs-uid-"+index)]),spec=dict(nodeName="reader")))
            objects.extend([
                dict(kind="ReplicaSet",metadata=dict(name="rs-"+index,uid="rs-uid-"+index,
                    ownerReferences=[ref("Deployment",name,m["uid"])])),
                dict(kind="Deployment",metadata=dict(name=name,uid=m["uid"],
                    annotations={r.elastic_host.OWNER:self.record["operation"]}),spec=r.manifest(self.record,m,self.vip))])
        def collect():
            call=Mock(side_effect=[json.dumps(dict(items=pods[::-1])),json.dumps(dict(items=objects))])
            result=r._candidates(call,self.record,members,self.vip)
            self.assertEqual(call.call_count,2)
            return result
        self.assertEqual(collect(),{"shop-ro-1":"pod-1","shop-ro-2":"pod-2"})
        objects[2]["metadata"]["ownerReferences"][0]["uid"]="deployment-1"
        self.assertEqual(collect(),{"shop-ro-1":"pod-1"})
        objects.pop(2)
        self.assertEqual(collect(),{"shop-ro-1":"pod-1"})

    def test_stuck_startup_must_withdraw_before_scale_in(self):
        member=dict(self.member,uid="pinned",phase="starting",created=1)
        journal=Mock(read=Mock(return_value=dict(operation=self.record["operation"],members=[member])))
        def call(verb,name,*args):
            if name=="pods":
                return json.dumps(dict(items=[]))
            return json.dumps(dict(metadata=dict(uid="vip",annotations={r.elastic_host.OWNER:"a"*32}),
                                   spec=dict(clusterIP=self.vip,selector=self.ha["selector"])))
        with patch("v3_route.sample",return_value=dict(requests=10,epoch="a",active=0,healthy=[])) as sample, \
                patch.object(r,"_deployment") as deploy,patch.object(r.compute.nodes,"discover",
                return_value=[dict(self.reader,ready=True,schedulable=True)]):
            self.assertEqual(r.tick(call,self.record,journal)["members"],[])
            self.assertFalse(sample.call_args.args[2])
            self.assertFalse(deploy.call_args.args[-1])
