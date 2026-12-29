import base64
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock

import v3_apps as apps


class IndependentApps(unittest.TestCase):
    def setUp(self):
        self.call = Mock()
        self.objects = {}
        self.config = dict(shared=True,ca=True,site="https://login.example.test",signup=False,linking=True)
        self.data = {"ca.crt":b"db-ca","server.crt":b"server","server.key":b"never-mount","PGRST_JWT_SECRET":b"jwt",
                     "admin":b"realtime-only","anon":b"anon","service":b"svc","base":b"base",
                     "realtimeKey":b"rtc"}
        for role in ("auth","storage"):
            self.data[role+"URI"] = ("postgres://supabase_"+role+"_admin:"+"a"*64+
                                     "@127.0.0.1:5432/postgres?sslmode=disable").encode()

    def render(self):
        def create(call, kind, ref, owner, **kw):
            self.assertEqual(owner,"owner")
            self.objects[kind,ref] = kw
        apps.install(self.call,"shop","lab","owner","https://app.example.test",self.config,self.data,create,
                     "worker",[dict(ip="10.43.0.1",hostnames=["shop-pg.lab.svc.cluster.local"])])

    def test_isolated_ca_and_service_identity(self):
        host = "shop-pg.lab.svc.cluster.local"
        data = {}
        apps.issue_certificate(data,host)
        self.assertEqual(set(data),{"ca.crt","server.crt","server.key"})
        with tempfile.TemporaryDirectory() as root:
            for key in ("ca.crt","server.crt"):
                (Path(root)/key).write_bytes(data[key])
            for target,valid in ((host,True),("wrong."+host,False)):
                result=subprocess.run(["openssl","verify","-verify_hostname",target,
                    "-CAfile","ca.crt","server.crt"],cwd=root,capture_output=True)
                self.assertEqual(result.returncode==0,valid)

    def test_shared_storage_required(self):
        self.config["shared"] = False
        with self.assertRaisesRegex(ValueError,"shared"):
            self.render()
        self.assertFalse(self.objects)

    def test_isolated_workloads(self):
        self.render()
        self.assertEqual(len(self.objects),9)
        self.assertEqual(self.call.call_count,3)
        for role,port in apps.services.PORTS.items():
            ref="shop-"+role
            secret = self.objects["Secret",ref+"-keys"]
            self.assertTrue(secret["immutable"])
            keys = {k:base64.b64decode(v) for k,v in secret["data"].items()}
            self.assertEqual(keys["ca.crt"],b"db-ca")
            self.assertNotIn("server.key",keys)
            dep=self.objects["Deployment",ref]["spec"]
            service=self.objects["Service",ref]["spec"]
            self.assertEqual(service["selector"],dep["template"]["metadata"]["labels"])
            self.assertEqual(service["ports"][0]["port"],port)
            pod=dep["template"]["spec"]
            self.assertFalse(pod["automountServiceAccountToken"])
            self.assertEqual(pod["nodeName"],"worker")
            self.assertNotIn("hostPath",json.dumps(pod))
            self.assertEqual("shop-s3" in json.dumps(pod),role=="storage")
            app,=pod["containers"]
            self.assertEqual(app["name"],role)
            env={i["name"]:i for i in app["env"]}
            if role=="realtime":
                self.assertEqual(env["DB_HOST"]["value"],"shop-pg.lab.svc.cluster.local")
                self.assertEqual(env["DB_SSL"]["value"],"true")
                self.assertEqual(env["DB_SSL_CA_CERT"]["value"],apps.CA)
                self.assertEqual(env["DB_PORT"]["value"],"5432")
                self.assertEqual(keys["admin"],b"realtime-only")
            else:
                self.assertNotIn("admin",keys)
                uri=keys[role+"URI"]
                self.assertIn(b"@shop-pg.lab.svc.cluster.local:6432/postgres",uri)
                self.assertNotIn(b"disable",uri)
                self.assertIn(b"sslmode=verify-full&sslrootcert=/etc/sbi-db/ca.crt",uri)
                if role=="auth":
                    self.assertEqual(app["image"],apps.services.SOCIAL_AUTH)
                else:
                    self.assertIn("DATABASE_SSL_ROOT_CERT",env)
        self.assertIn(b"127.0.0.1",self.data["authURI"])

    def test_role_mismatch_rejected(self):
        self.data["authURI"]=self.data["storageURI"]
        with self.assertRaisesRegex(ValueError,"binding"):
            self.render()

    def test_reconnect_once_per_term_only_after_binding_check(self):
        c=Mock(record={"name":"shop","identity":{"app":{"name":"app"}}},next="shop-pg-g1")
        annotations={"example.test/keep":"yes"}
        c.owned.return_value={"metadata":{"resourceVersion":"42"},
            "spec":{"template":{"metadata":{"annotations":annotations},"spec":{"nodeName":"app"}}}}
        apps.reconnect(c)
        self.assertEqual({args.args[1] for args in c.call.call_args_list},
                         {"deployment/shop-"+r for r in ("rest","auth","storage","realtime")})
        patch=json.loads(c.call.call_args.args[-1])
        self.assertEqual(patch[0],dict(op="test",path="/metadata/resourceVersion",value="42"))
        self.assertEqual(patch[1]["value"]["example.test/keep"],"yes")
        annotations.update(patch[1]["value"])
        c.call.reset_mock()
        apps.reconnect(c)
        c.call.assert_not_called()
        c.owned.return_value["spec"]["template"]["spec"]["nodeName"]="other"
        with self.assertRaisesRegex(ValueError,"binding"):
            apps.reconnect(c)

    def test_fast_probes_only_on_managed_mixed_rest(self):
        for role, port in (("mixed", 3001), ("mixed", 3002), (None, 3001)):
            with self.subTest(role=role, port=port):
                identity = dict(app=dict(name="app"), starterRole=role)
                c = Mock(record=dict(name="shop", identity=identity), next="shop-pg-g2")
                def probe(path, failures):
                    return dict(httpGet=dict(path=path, port=port), periodSeconds=5,
                                failureThreshold=failures)
                rest = dict(name="rest", startupProbe=probe("/live", 30),
                            readinessProbe=probe("/ready", 2), livenessProbe=probe("/live", 2))
                pod = dict(nodeName="app", containers=[rest])
                c.owned.return_value = dict(metadata=dict(resourceVersion="42"),
                    spec=dict(template=dict(metadata={}, spec=pod)))
                apps.reconnect(c)
                for call in c.call.call_args_list:
                    changes = json.loads(call.args[-1])[2:]
                    if role and port == 3001 and call.args[1].endswith("-rest"):
                        self.assertEqual([(p["path"].split("0/")[-1], p["value"]) for p in changes],
                            [("startupProbe/periodSeconds", 1), ("startupProbe/failureThreshold", 150),
                             ("readinessProbe/periodSeconds", 2)])
                    else:
                        self.assertEqual(changes, [])

    def test_status_conflict_refreshes_cas_without_replaying_template_change(self):
        for change in ({}, {"uid":"replacement"}, {"generation":2},
                       {"annotations":{"changed":"true"}}, {"resourceVersion":"42"}):
            with self.subTest(change=change):
                c = Mock(record={"name":"shop","identity":{"app":{"name":"app"}}}, next="shop-pg-g2")
                attempts = []
                def owned(ref):
                    meta = dict(uid="rest", generation=1, resourceVersion="42")
                    if ref.endswith("-rest") and attempts:
                        meta.update({"resourceVersion":"43", **change})
                    return dict(metadata=meta, spec=dict(template=dict(metadata={}, spec=dict(nodeName="app"))))
                def call(op, ref, *args):
                    if ref.endswith("-rest"):
                        attempts.append(json.loads(args[-1])[0]["value"])
                        if len(attempts)==1:
                            raise ValueError("conflict")
                c.owned.side_effect = owned
                c.call.side_effect = call
                if change:
                    with self.assertRaisesRegex(ValueError, "conflict"):
                        apps.reconnect(c)
                    self.assertEqual(attempts, ["42"])
                else:
                    apps.reconnect(c)
                    self.assertEqual(attempts, ["42","43"])

    def test_repeated_rest_readiness_updates_require_unchanged_identity_and_spec(self):
        for changed in ("none","owner","spec","stalled","busy"):
            with self.subTest(changed=changed):
                c = Mock(record=dict(name="shop",identity=dict(app=dict(name="app"))),next="shop-pg-g1")
                versions = []
                def owned(ref):
                    n = len(versions) if ref.endswith("-rest") else 0
                    meta = dict(uid="original",generation=1,resourceVersion=str(42+n))
                    pod = dict(nodeName="app")
                    if n==2 and changed=="owner":
                        meta["ownerReferences"] = [dict(uid="other")]
                    if n==2 and changed=="spec":
                        pod["containers"] = [dict(name="other")]
                    return dict(metadata=meta,spec=dict(template=dict(metadata={},spec=pod)),
                                status=dict(readyReplicas=min(n,1) if changed=="stalled" else n))
                def patch(op,ref,*args):
                    if ref.endswith("-rest"):
                        versions.append(json.loads(args[-1])[0]["value"])
                        if len(versions)<3 or changed=="busy":
                            raise RuntimeError("CAS")
                c.owned.side_effect = owned
                c.call.side_effect = patch
                if changed=="none":
                    apps.reconnect(c)
                    self.assertEqual(versions,["42","43","44"])
                else:
                    with self.assertRaisesRegex(RuntimeError,"CAS"):
                        apps.reconnect(c)
                    self.assertEqual(versions,["42","43","44","45"] if changed=="busy" else ["42","43"])
