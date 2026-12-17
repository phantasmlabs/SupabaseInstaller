import json
import unittest

import v3_relocate as relocate


class Relocation(unittest.TestCase):
    def setUp(self):
        self.source=dict(name="a",uid="uid-a")
        self.dest=dict(name="b",uid="uid-b")
        identity=dict(cluster="uid-kube-system",namespaceUID="uid-lab",app=self.source)
        self.record=dict(identity=identity,name="shop",namespace="lab",operation="owner",keysUID="uid-shop-pg-keys")
        self.target=dict(identity,app=self.dest)
        self.resources={}
        self.patches=[]
        self.fail=None
        def put(kind,name,**fields):
            self.resources[kind.lower()+"/"+name]=dict(kind=kind,
                metadata=dict(name=name,uid="uid-"+name,namespace="lab",resourceVersion="12",
                              annotations={relocate.OWNER:"owner"}),**fields)
        for node in ("a","b"):
            put("Node",node,spec={},status=dict(conditions=[dict(type="Ready",status="True")]))
        for ns in ("lab","kube-system"):
            put("Namespace",ns)
        for name in ("auth-keys","realtime-keys","storage-keys","pg-keys","api","s3"):
            put("Secret","shop-"+name,immutable=True,data=dict(key="private-value"))
        put("ConfigMap","shop-fn",immutable=True)
        for role in relocate.ROLES:
            labels=dict(role=role)
            pod=dict(nodeName="a",containers=[dict(name=role)])
            if role=="functions":
                pod["volumes"]=[dict(configMap=dict(name="shop-fn"))]
            put("Service","shop-"+role,spec=dict(selector=labels))
            put("Deployment","shop-"+role,spec=dict(strategy=dict(type="Recreate"),replicas=1,
                selector=dict(matchLabels=labels),template=dict(spec=pod)))
        self.bindings=relocate.capture(self.call,self.record,self.target)

    def call(self,*args,**kwargs):
        if args[0]=="get":
            return json.dumps(dict(items=[self.resources[ref] for ref in args[1:-2]]))
        if args[0]=="patch":
            ref=args[1]
            if ref==self.fail:
                raise RuntimeError("lost request")
            self.patches.append(ref)
            obj=self.resources[ref]
            self.assertEqual(args[-1],"--patch-file=/dev/stdin")
            spec,owner,uid,node=json.loads(kwargs["body"])
            self.assertEqual(spec["path"],"/spec")
            self.assertEqual(spec["value"],obj["spec"])
            self.assertEqual(owner["value"],self.record["operation"])
            self.assertEqual(uid["value"],obj["metadata"]["uid"])
            self.assertEqual(node["path"],"/spec/template/spec/nodeName")
            obj["spec"]["template"]["spec"]["nodeName"]=node["value"]
        else:
            self.assertEqual(args[0:2],("rollout","status"))

    def run_move(self,rollback=False):
        relocate.move(self.call,self.record,self.target,self.bindings,rollback=rollback)

    def test_resume_and_reverse(self):
        self.assertNotIn("private-value",json.dumps(self.bindings))
        self.fail="deployment/shop-auth"
        with self.assertRaises(RuntimeError):
            self.run_move()
        self.fail=None
        self.run_move()
        self.run_move()
        self.assertEqual(len(self.patches),6)
        self.resources["node/b"]["status"]["conditions"][0]["status"]="False"
        self.run_move(True)
        self.run_move(True)
        self.assertEqual(len(self.patches),12)
        for ref in self.patches:
            self.assertEqual(self.resources[ref]["spec"]["template"]["spec"]["nodeName"],"a")

    def test_drift_before_any_patch(self):
        for ref in ("node/b","namespace/lab","service/shop-auth","secret/shop-api",
                    "secret/shop-pg-keys","deployment/shop-db-prom","configmap/shop-fn"):
            meta=self.resources[ref]["metadata"]
            original=meta["uid"]
            meta["uid"]="other"
            with self.subTest(ref=ref),self.assertRaises(ValueError):
                self.run_move()
            meta["uid"]=original
        self.resources["secret/shop-s3"]["immutable"]=False
        with self.assertRaises(ValueError):
            self.run_move()
        self.assertFalse(self.patches)

    def test_reject_realtime_overlap_and_unplanned_destination(self):
        spec=self.resources["deployment/shop-realtime"]["spec"]
        spec["strategy"]["type"]="RollingUpdate"
        with self.assertRaises(ValueError):
            self.run_move()
        spec["strategy"]["type"]="Recreate"
        spec["template"]["spec"]["nodeName"]="db"
        with self.assertRaises(ValueError):
            self.run_move()
        self.assertFalse(self.patches)
