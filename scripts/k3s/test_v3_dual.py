import base64
from copy import deepcopy
import json
import unittest
from unittest.mock import Mock, patch

import test_v3_apps
import v3_dual as dual


class MixedApplications(unittest.TestCase):
    def setUp(self):
        source = test_v3_apps.IndependentApps()
        source.setUp()
        source.render()
        self.objects = {kind.lower()+"/"+ref:obj for (kind,ref),obj in source.objects.items()}
        self.objects["secret/shop-s3"] = dict(immutable=True, data={k:"c2VjcmV0" for k in dual.S3})
        a, b = dict(name="worker",uid="worker",ip="10.1.1.1"), dict(name="mixed",uid="mixed",ip="10.1.1.2")
        self.objects["service/shop-pg"] = dict(spec=dict(selector={"sbi-writer":"shop-pg"}))
        self.objects["deployment/shop-pg"] = dict(spec=dict(template=dict(spec=dict(nodeName="worker"))))
        for ref, obj in self.objects.items():
            obj["metadata"] = dict(name=ref.split("/")[1], namespace="lab", uid=ref, annotations={dual.OWNER:"owner"})
        self.record = dict(name="shop",namespace="lab",operation="owner",identity=dict(
            starterRole="mixed",app=a,db=a,replicas=[b],config=source.config),
            database=dict(replication=dict(synchronous=True),failover=dict(phase="watch",anchor=a,
                          primary="shop-pg",uid="deployment/shop-pg",serviceUID="service/shop-pg",
                          selector={"sbi-writer":"shop-pg"})))
        self.patches, self.probes = [], []
        health=patch.object(dual.topology,"node_get",side_effect=lambda *a,**kw:self.probes.append(a))
        health.start()
        self.addCleanup(health.stop)
        self.sync = "t"
        for target in ("starter_evolve.guard", "core_pg.sql"):
            stub = patch(target)
            mock = stub.start()
            self.addCleanup(stub.stop)
            if target == "core_pg.sql":
                mock.side_effect = lambda *args:self.sync

    def call(self, action, ref, *args, **kwargs):
        if action == "get" and ref.startswith("--raw="):
            self.fail("pooled proxy would leave a live socket")
            return b"{}"
        ready=[dict(type="Ready",status="True")]
        if ref.startswith("node/"):
            return json.dumps(dict(metadata=dict(uid=ref.split("/")[1]),spec=dict(podCIDR="10.42.0.0/24"),
                                   status=dict(conditions=ready)))
        if ref.startswith("pod/"):
            pod=ref.split("/")[1]
            name,node=pod.rsplit("-",1)
            role=name.split("-")[1]
            idx="1" if node=="worker" else "2"
            return json.dumps(dict(metadata=dict(name=pod,uid=pod,namespace="lab",labels={"sbi-v3-app":name}),
               spec=dict(nodeName=node,containers=[dict(name=role)]),status=dict(conditions=ready,
               hostIP="10.1.1."+idx,podIP="10.42.0."+idx,containerStatuses=[dict(name=role,ready=True,
               containerID=pod,state=dict(running=dict(startedAt="now")))])))
        if action == "rollout":
            return b""
        if action == "get" and ref.startswith("endpoints/"):
            name = ref.split("/")[1]
            desired = self.objects["deployment/"+name]["spec"]["replicas"]
            addresses = [dict(nodeName=n,ip="10.42.0."+("1" if n=="worker" else "2"), targetRef=dict(namespace="lab", kind="Pod", name=name+"-"+n,uid=name+"-"+n))
                         for n in ("worker","mixed")[:desired]]
            return json.dumps(dict(subsets=[dict(addresses=addresses)]))
        obj = self.objects[ref]
        if action == "patch":
            uid, owner, spec, update = json.loads(kwargs["body"])
            self.assertEqual(uid["value"], ref)
            self.assertEqual(owner["value"], "owner")
            self.assertEqual(spec["value"], obj["spec"])
            self.patches.append(ref)
            obj["spec"] = update["value"]
        else:
            self.assertEqual(action,"get")
        return json.dumps(obj)

    def test_health_rejects_foreign_endpoint_and_changed_route(self):
        for when in (1,2):
            self.probes.clear()
            count=0
            def call(action,ref,*args,**kw):
                nonlocal count
                data=self.call(action,ref,*args,**kw)
                if ref.startswith("endpoints/"):
                    count+=1
                    if count==when:
                        doc=json.loads(data)
                        doc["subsets"][0]["addresses"][0]["targetRef"]["uid"]="replaced"
                        return json.dumps(doc)
                return data
            with self.assertRaises(ValueError):
                dual._healthy(call,self.record,"auth",False)
            self.assertEqual(len(self.probes),when-1)

    def test_signed_storage_prevents_partial_background_placement(self):
        self.objects["deployment/shop-storage"]["metadata"]["annotations"][dual.topology.WORKER_RELEASE]="signed"
        with self.assertRaisesRegex(ValueError,"signed change"):
            dual.reconcile(self.call,self.record,dual.LIMITS)
        self.assertFalse(self.patches)

    def test_both_then_auth_then_single(self):
        original = deepcopy(self.objects)
        dual.reconcile(self.call,self.record,dual.LIMITS)
        self.assertEqual(len(self.probes),4)
        for role in dual.LIMITS:
            spec = self.objects["deployment/shop-"+role]["spec"]
            pod = spec["template"]["spec"]
            self.assertNotIn("nodeName",pod)
            aff = pod["affinity"]
            self.assertIn("podAntiAffinity",aff)
            terms = aff["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
            self.assertEqual([t["matchFields"][0]["values"] for t in terms], [["worker"],["mixed"]])
            env = {e["name"]:e for e in pod["containers"][0]["env"]}
            self.assertEqual(int(env[dual.POOL[role]]["value"]) * spec["replicas"],8)
            self.assertEqual(spec["strategy"]["rollingUpdate"]["maxSurge"],0)
        dual.reconcile(self.call,self.record,dual.LIMITS)
        self.assertEqual(len(self.patches),2)
        dual.reconcile(self.call,self.record,{"auth"})
        self.assertEqual(self.objects["deployment/shop-auth"]["spec"]["replicas"],2)
        dual.reconcile(self.call,self.record,set())
        for role in dual.LIMITS:
            ref = "deployment/shop-"+role
            self.assertEqual(original[ref]["spec"]["template"],self.objects[ref]["spec"]["template"])
        self.assertEqual(len(self.patches),4)

    def test_key_rotation_must_complete_and_revision_is_preserved(self):
        name = "shop-jwt-"+"f"*24
        self.objects["secret/"+name] = dict(immutable=True,data=dict(jwtKeys="keys",jwtJwks="jwks"),
            metadata=dict(name=name,namespace="lab",uid="abc",annotations={dual.OWNER:"owner"}))
        for role, var, field in (("auth","GOTRUE_JWT_KEYS","jwtKeys"),("storage","JWT_JWKS","jwtJwks")):
            obj = self.objects["deployment/shop-"+role]
            env = obj["spec"]["template"]["spec"]["containers"][0]["env"]
            env.append(dict(name=var,valueFrom=dict(secretKeyRef=dict(name=name,key=field))))
            if role=="auth":
                with self.assertRaisesRegex(ValueError,"JWT"):
                    dual.reconcile(self.call,self.record,dual.LIMITS)
                self.assertFalse(self.patches)
        dual.reconcile(self.call,self.record,dual.LIMITS)
        for role in dual.LIMITS:
            self.assertIn(name,json.dumps(self.objects["deployment/shop-"+role]["spec"]))

    def test_reconnect_refreshes_both_seats_without_rebinding(self):
        import v3_apps
        dual.reconcile(self.call,self.record,dual.LIMITS)
        self.objects["deployment/shop-rest"] = deepcopy(self.objects["deployment/shop-realtime"])
        for obj in self.objects.values():
            obj["metadata"]["resourceVersion"] = "42"
        controller = Mock(record=self.record,next="shop-pg-g1")
        controller.owned.side_effect = self.objects.__getitem__
        v3_apps.reconnect(controller)
        self.assertEqual(controller.call.call_count,4)
        for item in controller.call.call_args_list:
            ops = json.loads(item.args[-1])
            self.assertEqual(ops[1]["path"],"/spec/template/metadata/annotations")
            self.assertEqual(ops[1]["value"]["supabase-manager.io/writer"],"shop-pg-g1")
        spec = self.objects["deployment/shop-auth"]["spec"]
        spec["template"]["spec"]["nodeName"] = "worker"
        with self.assertRaisesRegex(ValueError,"seats"):
            v3_apps.reconnect(controller)

    def test_invalid_inputs_before_any_write(self):
        original = deepcopy(self.objects)
        for target, key, value in (("secret/shop-s3","immutable",False),
                                   ("secret/shop-storage-keys","PGRST_JWT_SECRET","other"),
                                   ("secret/shop-auth-keys","authURI",base64.b64encode(b"postgres://other").decode())):
            self.objects = deepcopy(original)
            data = self.objects[target]
            (data if key=="immutable" else data["data"])[key] = value
            with self.assertRaises(ValueError):
                dual.reconcile(self.call,self.record,dual.LIMITS)
        self.objects = original
        self.sync = "f"
        with self.assertRaisesRegex(ValueError,"synchronous"):
            dual.reconcile(self.call,self.record,dual.LIMITS)
        self.assertFalse(self.patches)

    def test_no_witness_placement_or_overbudget_pool(self):
        dual.reconcile(self.call,self.record,{"auth"})
        obj = self.objects["deployment/shop-auth"]
        pod = obj["spec"]["template"]["spec"]
        next(e for e in pod["containers"][0]["env"] if e["name"]==dual.POOL["auth"])["value"] = "8"
        with self.assertRaisesRegex(ValueError,"pool size"):
            dual.reconcile(self.call,self.record,dual.LIMITS)
        pod["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"].pop()
        with self.assertRaisesRegex(ValueError,"seats"):
            dual.check_placement(self.record,obj,"auth")

    def test_rolls_back_failed_revision_only(self):
        original = deepcopy(self.objects)
        with patch.object(dual,"_healthy",side_effect=[ValueError("no endpoint"),None]):
            with self.assertRaisesRegex(ValueError,"no endpoint"):
                dual.reconcile(self.call,self.record,dual.LIMITS)
        self.assertEqual(self.objects,original)
        self.assertEqual(self.patches,["deployment/shop-auth"]*2)

    def test_partial_rollout_cannot_overwrite_concurrent_config(self):
        def compete(*args):
            self.objects["deployment/shop-auth"]["spec"]["paused"] = True
            raise ValueError("fail")
        with patch.object(dual,"_healthy",side_effect=compete):
            with self.assertRaisesRegex(ValueError,"refusing"):
                dual.reconcile(self.call,self.record,dual.LIMITS)
        self.assertEqual(self.patches,["deployment/shop-auth"])


if __name__ == "__main__":
    unittest.main()
