import json
import unittest
from argparse import Namespace

import social_gateway as sg


class TestSocialGateway(unittest.TestCase):
    def setUp(self):
        op = "a"*32
        cluster = "9f475f83-8464-4d31-a3a9-41e39747c5e1"
        self.record = dict(name="shop",namespace="lab",cluster=cluster,operation=op,project="https://api.example.com",
                           database=dict(supabase=True,uid="secret",services=dict(site="https://site.example.com")))
        metadata = dict(uid="secret",namespace="lab",annotations={"supabase-manager.io/elastic-install":op})
        self.objs = {"namespace/kube-system":dict(metadata=dict(uid=cluster)),
                     "secret/shop-pg-keys":dict(metadata=metadata,immutable=True,data=dict(service="hidden-value")),
                     "service/shop-auth":dict(metadata=metadata,spec=dict(type="ClusterIP",clusterIP="10.43.1.3",
                        ports=[dict(port=9999,targetPort=9999)],selector={"sbi-elastic-pg":op}))}
        self.args = Namespace(manager_image="manager:v1",gateway_image="gateway:v1",credentials="credentials",
                              pvc="data",manager_tls="server",gateway_tls="client",grant_tls="etcd",
                              manager_origin="https://manager.example.com",login_origin="https://login.example.com",
                              single=False)

    def binding(self):
        def call(op,ref,*args):
            self.assertEqual(op,"get")
            return json.dumps(self.objs[ref])
        return sg.binding(self.record,call)

    def test_projection_and_failover(self):
        self.record["database"]["failover"]=dict(selector={"sbi-writer":"shop-pg-g1"})
        with self.assertRaises(ValueError):
            self.binding()
        self.objs["service/shop-auth"]["spec"]["selector"]={"sbi-writer":"shop-pg-g1"}
        docs = sg.render(self.binding(),self.args)
        self.assertNotIn("hidden-value",json.dumps(docs))
        self.assertEqual([item["metadata"]["name"] for item in docs
                          if item.get("spec",{}).get("publishNotReadyAddresses")],["social-bridge"])
        pods = {x["metadata"]["name"]:x["spec"]["template"]["spec"] for x in docs if x["kind"]=="Deployment"}
        manager = pods.pop("social-manager")
        self.assertNotIn("client", [v["secret"]["secretName"] for v in manager["volumes"] if "secret" in v])
        project = next(v for v in manager["volumes"] if v["name"]=="project")["secret"]
        self.assertEqual(project["items"],[dict(key="service",path="service")])
        self.assertIn("SOCIAL_GRANT_EPOCH",json.dumps(manager))
        self.assertEqual(set(pods),{"oauth-gateway","oauth-gateway-b"})
        for pod in pods.values():
            self.assertEqual(len(pod["volumes"]),1)
            self.assertEqual(pod["volumes"][0]["secret"]["secretName"],"client")
            self.assertFalse(pod["automountServiceAccountToken"])
            self.assertIn("requiredDuringSchedulingIgnoredDuringExecution",pod["affinity"]["podAntiAffinity"])
            self.assertEqual(pod["containers"][0]["env"],[dict(name="SOCIAL_BRIDGE_URL",value="https://social-bridge:8443")])
        self.assertEqual(docs[-1]["spec"]["selector"],{"sbi-social-gateways":"oauth-gateway"})

    def test_single(self):
        self.args.single=True
        self.args.grant_tls=None
        data = json.dumps(sg.render(self.binding(),self.args))
        self.assertNotIn("oauth-gateway-b",data)
        self.assertNotIn("SOCIAL_ETCD_ENDPOINTS",data)
        self.assertIn(json.dumps(dict(name="K3S_SOCIAL_GATEWAYS",value="1")),data)

    def test_foreign_resources(self):
        for key,value in [("clusterIP","192.0.2.1"),("type","ExternalName"),("ports",[])]:
            spec = self.objs["service/shop-auth"]["spec"]
            original = spec[key]
            spec[key]=value
            with self.assertRaises(ValueError):
                self.binding()
            spec[key]=original
        self.record["database"]["uid"]="new"
        with self.assertRaises(ValueError):
            self.binding()
        self.record["cluster"]="other"
        with self.assertRaises(ValueError):
            self.binding()

    def test_refuse_bad_tls_or_colocation(self):
        for origin in ("http://host","https://u:p@host","https://host/path","https://host:0"):
            with self.assertRaises(ValueError):
                sg.gateways("lab","gateway","test",origin,"client")
        with self.assertRaises(ValueError):
            sg.gateways("lab","gateway","test","https://host","client",nodes=["node","node"])
        self.args.gateway_tls = self.args.manager_tls
        with self.assertRaises(ValueError):
            sg.render(self.binding(),self.args)
