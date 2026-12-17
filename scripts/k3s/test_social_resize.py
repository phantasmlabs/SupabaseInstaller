"""Exercise the production resize reconciler against a CAS-checking Kubernetes double."""
import copy
import json
from argparse import Namespace
import unittest
from unittest.mock import patch

import social_gateway as sg
import social_resize as sr


class State:
    data = None

    def write(self,data):
        self.data = copy.deepcopy(data)

    def read(self):
        return copy.deepcopy(self.data)


class SocialResize(unittest.TestCase):
    def setUp(self):
        self.state = State()
        self.project = dict(name="shop",namespace="lab",operation="a"*32,cluster="test-id",
             api="https://api.example.com",site="https://site.example.com",authIP="10.43.1.4",
             tokenFile="/run/project/service")
        self.anchor = dict(name="node-a",ip="10.0.0.1",uid="original")
        self.record = dict(cluster="test-id",database=dict(node=self.anchor))
        self.plan = dict(items=sg.render(self.project,Namespace(manager_image="manager:v1",gateway_image="gateway:v1",
            credentials="credentials",pvc="data",manager_tls="server",gateway_tls="client",grant_tls="etcd",
            manager_origin="https://manager.example.com",login_origin="https://login.example.com",single=False)))
        self.docs = {}
        for doc in copy.deepcopy(self.plan["items"]):
            ref = doc["kind"].lower()+"/"+doc["metadata"]["name"]
            doc["metadata"].update(uid=ref,resourceVersion="1")
            self.docs[ref]=doc
        self.docs["node/node-a"]=dict(metadata=dict(uid="original",name="node-a",labels={
            sr.HOST:"node-a","kubernetes.io/os":"linux","node-role.kubernetes.io/control-plane":"true"}),
            status=dict(conditions=[dict(type="Ready",status="True")],addresses=[dict(type="InternalIP",address="10.0.0.1")]))
        self.docs["node/node-b"]=copy.deepcopy(self.docs["node/node-a"])
        self.docs["node/node-b"]["metadata"].update(uid="secondary",name="node-b")
        self.docs["node/node-b"]["status"]["addresses"][0]["address"]="10.0.0.2"
        self.record["database"]["replication"]=dict(identity=dict(cores=[dict(name="node-b",ip="10.0.0.2",uid="secondary")]))
        self.docs["volumeattachments"]=dict(items=[])
        claim = dict(name="data",uid="claim-uid",namespace="lab")
        self.docs["pvc/data"]=dict(metadata=claim,status=dict(phase="Bound"),spec=dict(volumeName="disk",
                                    accessModes=["ReadWriteOnce"]))
        self.docs["pv/disk"]=dict(metadata=dict(name="disk",uid="disk-uid"),status=dict(phase="Bound"),
            spec=dict(claimRef=claim,csi=dict(volumeHandle="stable")))
        self.history = []
        self.fail = False
        self.source = "node-b"

    def pods(self):
        for name,host in ((sr.MANAGER,self.source),(sr.PRIMARY,"node-c"),(sr.SECONDARY,"node-b")):
            dep = self.docs["deployment/"+name]
            if dep["spec"]["replicas"]:
                pod = copy.deepcopy(dep["spec"]["template"])
                pod["metadata"].update(uid=name,ownerReferences=[dict(kind="ReplicaSet",name=name,uid=name,controller=True)])
                pod["spec"]["nodeName"]=pod["spec"].get("nodeSelector",{}).get(sr.HOST,host)
                pod["status"]=dict(conditions=[dict(type="Ready",status="True")])
                yield pod

    def call(self,action,ref,*args):
        if action=="get":
            if ref=="pods":
                obj=dict(items=list(self.pods()))
            elif ref.startswith("replicaset/"):
                name=ref.split("/")[1]
                obj=dict(metadata=dict(uid=name,ownerReferences=[dict(kind="Deployment",controller=True,uid="deployment/"+name)]))
            elif ref.startswith("endpoints/"):
                name=ref.split("/")[1]
                sel = self.docs["service/"+name]["spec"]["selector"]
                obj=dict(metadata={},subsets=[dict(addresses=[dict(targetRef=dict(uid=p["metadata"]["uid"]))
                    for p in self.pods() if all(p["metadata"]["labels"].get(k)==v for k,v in sel.items())])])
            elif ref.startswith("secret/"):
                obj = self.docs.get(ref,dict(metadata=dict(uid=ref),data=dict(token="fixture")))
            else:
                obj=self.docs[ref]
            return json.dumps(obj).encode()
        if action=="rollout":
            return b"ok"
        self.assertEqual(action,"patch")
        obj=self.docs[ref]
        ops=json.loads(args[-1])
        self.assertEqual(ops[0],dict(op="test",path="/metadata/resourceVersion",value=obj["metadata"]["resourceVersion"]))
        for op in ops[1:]:
            keys = op["path"].split("/")[1:]
            node = obj
            for k in keys[:-1]:
                node=node[int(k) if k.isdigit() else k]
            node[keys[-1]]=op["value"]
        self.history.append(ref)
        obj["metadata"]["resourceVersion"]=str(int(obj["metadata"]["resourceVersion"])+1)
        if self.fail:
            self.fail = False
            raise RuntimeError("lost update response")
        return b""

    def run_mode(self,mode="single",uid="disk-uid",accept=True):
        with patch.object(sg,"binding",return_value=self.project):
            return sr.resize(self.call,self.state,self.record,self.plan,mode,"test-id",accept,uid)

    def test_roundtrip_after_lost_response(self):
        self.fail=True
        with self.assertRaises(RuntimeError):
            self.run_mode()
        with self.assertRaises(ValueError):
            self.run_mode("pair")
        self.assertEqual(self.run_mode(),"single")
        self.assertEqual([p["spec"]["nodeName"] for p in self.pods()],["node-a","node-a"])
        self.assertEqual(self.history,["deployment/"+k for k in (sr.SECONDARY,sr.MANAGER,sr.PRIMARY)])
        self.run_mode(uid=None)
        self.assertEqual(len(self.history),3)
        self.assertEqual(self.run_mode("pair",uid=None),"pair")
        self.assertEqual([p["spec"]["nodeName"] for p in self.pods()],["node-a","node-a","node-b"])
        self.assertEqual(self.history[-1],"deployment/"+sr.SECONDARY)
        self.assertEqual(self.state.data["completed"],"pair")

    def test_no_mutation_without_auth_or_portable_volume(self):
        for uid,accept in (("disk-uid",False),("other",True),(None,True)):
            with self.assertRaises(ValueError):
                self.run_mode(uid=uid,accept=accept)
        pv = self.docs["pv/disk"]["spec"]
        pv.update(nodeAffinity=dict(required=dict(nodeSelectorTerms=[dict(matchExpressions=[
            dict(key=sr.HOST,operator="In",values=["node-b"])])])))
        with self.assertRaises(ValueError):
            self.run_mode()
        pv.pop("nodeAffinity")
        pv["local"]=dict(path="/data")
        with self.assertRaises(ValueError):
            self.run_mode()
        self.assertEqual(self.history,[])

    def test_reject_drift_before_and_after_scaling(self):
        self.docs["service/oauth-gateway-all"]["spec"]["selector"]["x"]="wrong"
        with self.assertRaises(ValueError):
            self.run_mode()
        self.assertFalse(self.history)
        self.docs["service/oauth-gateway-all"]["spec"]["selector"].pop("x")
        self.run_mode()
        self.docs["secret/client"]=dict(metadata=dict(uid="secret/client"),data=dict(token="changed"))
        with self.assertRaises(ValueError):
            self.run_mode("pair")
        self.assertEqual(len(self.history),3)
