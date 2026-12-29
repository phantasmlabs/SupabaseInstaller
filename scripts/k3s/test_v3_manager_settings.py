import copy
import json
import threading
import tempfile
from pathlib import Path
import unittest
from types import SimpleNamespace

import v3_manager_settings as settings


class Settings(unittest.TestCase):
    def setUp(self):
        project = "ha.k3s-" + "a"*32
        cfg = dict(project=project, v3View=True, independentApps=True, runtimeWrite=True,
                   dispatcherEnv=True, api="https://shop.test", namespace="prod", application="shop",
                   uid="functions", cluster="live")
        self.resources = {"namespace/kube-system":{"metadata":{"uid":"live"}}}
        for role in (*settings.ROLES, "rest", "runtime", "pg"):
            name = "shop-"+role
            meta = dict(name=name, namespace="prod", generation=1, resourceVersion="1", uid=role,
                        annotations={settings.OWNER:project[7:]})
            if role == "runtime":
                self.resources["secret/"+name] = dict(metadata=meta,type="Opaque")
                continue
            env = [dict(name="OTHER", value="private")]
            if role == "storage":
                env.append(dict(name="FILE_SIZE_LIMIT", value="1048576"))
            if role == "auth":
                env.append(dict(name="GOTRUE_DISABLE_SIGNUP",value="true"))
            self.resources["deployment/"+name] = dict(metadata=meta,
                spec=dict(template=dict(spec=dict(containers=[dict(name=role, env=env)]))),
                status=dict(observedGeneration=1, availableReplicas=1, updatedReplicas=1, replicas=1))
        pg = self.resources["deployment/shop-pg"]["spec"]["template"]["spec"]
        pg["containers"] = [dict(name="postgres", command=["exec postgres -c max_connections=100"]),
                            dict(name="pgbouncer",ports=[dict(name="pool",containerPort=6432)])]
        self.calls = []
        self.worker = SimpleNamespace(cfg=cfg, id=project, lock=threading.Lock(),
                                      get=lambda ref:copy.deepcopy(self.resources[ref]), call=self.patch)

    def patch(self, action, ref, *args, body, timeout):
        self.calls.append((action,ref,args))
        self.assertEqual(action, "patch")
        self.assertIn("--patch-file=/dev/stdin", args)
        obj = self.resources[ref]
        for op in json.loads(body):
            keys = op["path"].split("/")[1:]
            source = obj
            for key in keys[:-1]:
                source = source[int(key) if isinstance(source,list) else key]
            if op["op"] == "test":
                self.assertEqual(source[keys[-1]], op["value"])
            else:
                source[keys[-1]] = op["value"]

    def request(self, changes=None, revision=1):
        req = {}
        if changes:
            req["change"] = dict(key="batch", revision=revision, value=json.dumps(changes))
        result = settings.handle(self.worker,req)["settings"]
        self.assertNotIn("private", json.dumps(result))
        self.assertNotIn("sensitive", json.dumps(result))
        return result

    def test_auth(self):
        self.assertEqual(self.request()["values"]["signup"], "false")
        result = self.request(dict(signup="true", jwtExpiry="123", emailConfirm="false",
                                   redirect="https://app.test/login", site="https://app.test"))
        self.assertEqual(result["revision"],2)
        self.assertEqual(result["values"]["emailConfirm"],"false")
        self.assertEqual(result["values"]["signup"],"true")
        with self.assertRaises(ValueError):
            self.request(dict(signup="false"))
        self.assertEqual(len(self.calls),1)

    def test_bound_view_for_legacy_standard_service(self):
        import standard_config
        import v3_recovery
        record=dict(name="shop",namespace="prod",keysUID="keys",operation="a"*32,
                    identity=dict(cluster="live",namespaceUID="ns"),
                    database=dict(replication=dict(identity=dict(system="1234"))))
        self.request({"secret:PRIVATE_NAME":"sensitive"})
        def read(verb,ref,*args,**kwargs):
            self.assertEqual(verb,"get")
            self.assertFalse(ref.startswith("secret/"))
            return json.dumps(self.resources[ref]).encode()
        def policy(uid):
            return standard_config.policy(v3_recovery.bind(record),"https://shop.test",uid,"1234")
        rights=policy("functions")
        state=standard_config.read(read,record,rights)
        self.assertEqual((state["revision"],state["applied"],state["secrets"]),(2,2,[]))
        self.assertEqual(state["values"]["configurationReadOnly"],"true")
        self.assertEqual(state["values"]["fileLimit"],"1")
        self.assertNotIn("private",json.dumps(state).lower())
        self.assertNotIn("sensitive",json.dumps(state))
        with self.assertRaises(ValueError):
            standard_config.read(read,record,policy("foreign"))
        record["keysUID"]="changed"
        with self.assertRaises(ValueError):
            standard_config.read(read,record,rights)

    def test_secrets(self):
        self.assertEqual(self.request({"secret:FOO":"sensitive"})["secrets"], ["FOO"])
        self.assertEqual(self.request({"secret:FOO":"new sensitive"},2)["secrets"], ["FOO"])
        self.assertEqual(self.request({"secret:FOO":""},3)["secrets"], [])
        self.assertNotIn("sensitive",str(self.calls))
        self.assertNotIn("sensitive",str(self.resources["deployment/shop-functions"]))

    def test_captcha(self):
        payload = dict(enabled=True, provider="turnstile", siteKey="public", secret=dict(action="replace", value="sensitive"))
        result = self.request({"captcha":json.dumps(payload)})
        self.assertTrue(json.loads(result["values"]["captcha"])["secretSet"])
        self.assertNotIn("sensitive",str(result))
        auth = self.resources["deployment/shop-auth"]
        self.assertNotIn("sensitive",str(auth))
        self.assertIn("GOTRUE_SECURITY_CAPTCHA_SECRET",str(auth))
        payload.update(enabled=False,secret=dict(action="retain"))
        result = self.request({"captcha":json.dumps(payload)},2)
        self.assertFalse(json.loads(result["values"]["captcha"])["secretSet"])
        self.assertNotIn("GOTRUE_SECURITY_CAPTCHA_SECRET",str(self.resources["deployment/shop-auth"]))

    def test_oauth_and_smtp(self):
        payload = dict(enabled=True, clientId="web", secret=dict(action="replace",value="sensitive"))
        smtp = dict(enabled=True,host="smtp.test",senderEmail="mail@example.test",
                    password=dict(action="replace",value="sensitive"))
        result = self.request({"oauth.google":json.dumps(payload),"smtp":json.dumps(smtp)})
        self.assertTrue(json.loads(result["values"]["oauth.google"])["secretSet"])
        self.assertNotIn("sensitive",str(self.resources["deployment/shop-auth"]))
        payload.update(clientId="mobile",secret=dict(action="retain"))
        self.assertTrue(json.loads(self.request({"oauth.google":json.dumps(payload)},2)["values"]["oauth.google"])["secretSet"])

    def test_mail(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d).resolve()
            self.worker.cfg.update(mailRoot=str(root),mailOrigin="http://10.0.0.4:18094")
            template = dict(subject="Hello",body="欢迎 {{ .Email }}")
            notice = dict(enabled=True,template=template)
            result = self.request({"mailer.templates.magicLink":json.dumps(template),
                                   "mailer.notifications.passwordChanged":json.dumps(notice)})
            self.assertEqual(json.loads(result["values"]["mailer.notifications.passwordChanged"]),notice)
            self.assertEqual(json.loads(result["values"]["mailer.templates.magicLink"]),template)
            path, = root.glob("*.html")
            self.assertEqual(path.read_text(),template["body"])
            self.assertEqual(path.stat().st_mode & 0o777,0o640)
            with self.assertRaises(ValueError):
                self.request({"mailer.templates.magicLink":json.dumps(dict(template,body="{{ .Bad }}"))},2)
            path.write_text("tampered")
            with self.assertRaises(ValueError):
                self.request()

    def test_managed_settings_do_not_mutate(self):
        for key,reason in [("networkTLS","ingress"),("pooler.poolSize","database"),
                ("database.maxConnections","database"),("verifyJWT","verification")]:
            with self.assertRaisesRegex(settings.ManagedSetting,reason):
                self.request({key:"12"})
        self.assertFalse(self.calls)

    def test_database(self):
        self.worker.cfg["runtimeDatabase"] = dict(poolSize=16,maxClientConnections=256,sharedBuffers="32MB")
        values = self.request()["values"]
        self.assertEqual(values["database.maxConnections"],"100")
        self.assertEqual(values["database.sharedBuffers"],"32MB")
        self.assertEqual(values["pooler.transactionPort"],"6432")
        self.assertEqual(values["pooler.maxClientConnections"],"256")
        self.assertNotIn("pooler.internalDbPoolSize", values)

    def storage_form(self):
        env = self.resources["deployment/shop-storage"]["spec"]["template"]["spec"]["containers"][0]["env"]
        env.append(dict(name="STORAGE_BACKEND", value="s3"))
        env.extend(settings.secret_ref(name,"shop-s3",name) for name in ("AWS_ACCESS_KEY_ID","AWS_SECRET_ACCESS_KEY"))
        self.worker.cfg["runtimeStorage"] = dict(bucket="test-bucket", region="cn-hangzhou", endpoint="https://oss.example.com")
        data = json.loads(self.request()["values"]["storage"])
        self.assertTrue(data["accessKeyId"].strip())
        self.assertTrue(data["secretAccessKeySet"])
        data.update(localPath="/var/lib/storage",accountId="",secretAccessKey=dict(action="retain"),
                    uploadFileSizeLimit=2*1048576)
        return data

    def test_storage_original_form_preserves_secret_refs(self):
        data = self.storage_form()
        result = self.request(dict(fileLimit="2",objectStore=json.dumps(data)))
        self.assertEqual(result["values"]["fileLimit"],"2")
        env = self.resources["deployment/shop-storage"]["spec"]["template"]["spec"]["containers"][0]["env"]
        self.assertEqual([v for v in env if v["name"].startswith("AWS_")],
                         [settings.secret_ref(k,"shop-s3",k) for k in ("AWS_ACCESS_KEY_ID","AWS_SECRET_ACCESS_KEY")])
        self.assertNotIn(settings.RETAINED_ID, str(env))
        self.assertEqual(len(self.calls),1)

    def test_storage_reject_unverified_migration_and_gateway(self):
        data = self.storage_form()
        for change in (dict(bucket="other"),dict(endpoint="https://other.test"),dict(accessKeyId="other"),
                       dict(forcePathStyle=True), dict(uploadFileSizeLimit=123), dict(localPath="/tmp"),
                       dict(s3CompatibleApi=True), dict(secretAccessKey=dict(action="replace",value="sensitive"))):
            with self.assertRaises(ValueError):
                self.request(dict(fileLimit="2",objectStore=json.dumps(dict(data, **change))))
        self.assertFalse(self.calls)
        self.worker.cfg["s3ProtocolGateway"]=True
        data["s3CompatibleApi"]=True
        result=self.request(dict(objectStore=json.dumps(data),fileLimit="2"))
        self.assertTrue(json.loads(result["values"]["storage"])["s3CompatibleApi"])

    def test_rest_dependency_order(self):
        self.worker.cfg["serviceRoles"] = ["storage","rest"]
        with self.assertRaises(ValueError):
            self.request({"services.rest":"false"})
        result=self.request({"services.rest":"false","services.storage":"false"})
        self.assertEqual(result["values"]["services.rest"],"false")
        for role in ("storage","rest"):
            self.resources["deployment/shop-"+role]["status"] = dict(observedGeneration=1)
        with self.assertRaises(ValueError):
            self.request({"services.storage":"true"},2)
        self.request({"services.storage":"true","services.rest":"true"},2)
        self.assertEqual([x[1] for x in self.calls],["deployment/shop-"+r for r in ("storage","rest","rest","storage")])

    def test_network_credentials_never_exposed(self):
        for api in ("https://user:sensitive@app.test", "https://app.test/?key=sensitive","https://app.test/path"):
            self.worker.cfg["api"]=api
            with self.assertRaises(ValueError):
                self.request()

    def test_service_pause_resume_status_and_studio(self):
        self.worker.cfg["serviceRoles"] = ["studio", "auth", "functions"]
        studio = self.resources["deployment/shop-studio"] = copy.deepcopy(self.resources["deployment/shop-auth"])
        studio["metadata"].update(name="shop-studio",uid="studio")
        studio["spec"]["template"]["spec"]["containers"] = [{"name":"meta"},{"name":"studio"}]
        current = self.request()
        form = {k:v for k,v in current["values"].items() if k.startswith("services.")}
        form["services.studio"] = "false"
        pending = self.request(form)
        self.assertEqual(pending["applied"],1)
        self.assertEqual(pending["values"]["services.postgresMeta"],"false")
        self.assertEqual(studio["spec"]["replicas"],0)
        with self.assertRaises(ValueError):
            self.request({"services.studio":"true"},2)
        studio["status"] = dict(observedGeneration=1)
        self.assertEqual(self.request()["applied"],2)
        resume = self.request({"services.studio":"true","services.postgresMeta":"true"},2)
        self.assertEqual(resume["applied"],2)
        self.assertEqual(studio["spec"]["replicas"],1)
        studio["status"].update(availableReplicas=1,replicas=1,updatedReplicas=1)
        self.assertEqual(self.request()["applied"],3)

    def test_service_protections(self):
        self.worker.cfg["serviceRoles"] = ["auth","storage","rest","pg","gateway"]
        for key in ("gateway","database","rest","functions"):
            with self.assertRaises(ValueError):
                self.request({"services."+key:"false"})
        for extra in ({"signup":"true"},{"services.gateway":"false"}):
            with self.assertRaises(ValueError):
                self.request({"services.auth":"false",**extra})
        auth = self.resources["deployment/shop-auth"]
        auth["metadata"]["annotations"]["supabase-manager.io/autoscale"]="active"
        with self.assertRaises(ValueError):
            self.request({"services.auth":"false"})
        self.assertFalse(self.calls)

    def test_service_lost_reply_compensates(self):
        self.worker.cfg["serviceRoles"] = ["auth","storage"]
        def lost(*args,**kwargs):
            self.patch(*args,**kwargs)
            if len(self.calls)==2:
                raise TimeoutError()
        self.worker.call=lost
        with self.assertRaises(ValueError):
            self.request({"services.auth":"false","services.storage":"false"})
        self.assertEqual(len(self.calls),4)
        state=self.request()
        self.assertEqual(state["values"]["services.auth"],"true")
        self.assertEqual(state["values"]["services.storage"],"true")
        self.assertEqual(state["revision"],2)

    def test_guards(self):
        for change in ({"secret:HA_AUTH":"bad"}, {"secret:KEY":"bad","signup":"true"},
                       {"signup":"false","jwtExpiry":"0"}, {"site":"file:///x"}, {"verifyJWT":"false"}):
            with self.assertRaises(ValueError):
                self.request(change)
        self.worker.cfg["runtimeWrite"] = False
        with self.assertRaises(ValueError):
            self.request(dict(signup="true"))
        self.resources["deployment/shop-auth"]["metadata"]["namespace"] = "other"
        with self.assertRaises(ValueError):
            self.request()
        self.assertFalse(self.calls)

    def test_not_converged(self):
        self.resources["deployment/shop-functions"]["status"]["updatedReplicas"]=0
        self.assertEqual(self.request()["applied"],0)
        with self.assertRaises(ValueError):
            self.request({"secret:KEY":"sensitive"})
        self.assertFalse(self.calls)
