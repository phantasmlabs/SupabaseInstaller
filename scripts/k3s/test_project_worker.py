import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
from types import SimpleNamespace
import project_worker as worker


class ProjectWorkerTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name).resolve()
        self.binding = dict(project="ha.k3s-" + "b"*32, cluster="east", namespace="prod", application="shop")
        self.p = worker.Project(dict(**self.binding, state=str(root), uid="123", kubeconfig="/unused",
                                    system="12345", repository=str(root), binDir="/bin", serviceFile="/private/pg"))
        (root/".ha-repository").write_text(self.p.id[3:] + "/12345")
        items = worker.workloads.render("prod", "shop", "env")["items"]
        self.dep = next(x for x in items if x["metadata"]["name"] == "shop-functions" and x["kind"] == "Deployment")
        self.dep["metadata"].update(uid="123", resourceVersion="1")
        self.resources = {"deployment/shop-functions": self.dep, "namespace/kube-system": {"metadata": {"uid":"east"}},
                          "configmap/"+items[0]["metadata"]["name"]:items[0]}
        self.p.call = self.kube

    def kube(self, action, ref, *args, body=None, timeout=None):
        if action == "get":
            return json.dumps(self.resources[ref]).encode() if ref in self.resources else b""
        if action == "create":
            obj = json.loads(body)
            obj["metadata"]["creationTimestamp"] = "2026-01-01T00:00:00Z"
            self.resources["configmap/"+obj["metadata"]["name"]] = obj
            return
        self.assertEqual(action, "patch")
        ops = json.loads(body)
        self.assertEqual([op["op"] for op in ops[:2]], ["test", "test"])
        for op in ops:
            target = self.resources[ref]
            *keys, key = op["path"][1:].split("/")
            for k in keys:
                target = target[int(k)] if isinstance(target, list) else target[k]
            if op["op"] == "test":
                self.assertEqual(target[key], op["value"])
            else:
                target[key] = op["value"]

    def request(self, action, **kwargs):
        return self.p.handle({**self.binding, "action":action, "name":"hello", **kwargs})

    def test_joint_job_interlocks_cluster_mutations(self):
        self.p.cfg.update(backupSocket="/private/bridge",v3View=True,functionWrite=True)
        report = dict(jobs=[dict(scope="joint",status="RUNNING")])
        with patch("v3_manager_backup.operation",return_value=report) as check:
            for action in ("deploy","rollback","delete","settings","changeKeys","upgradeDispatcher"):
                with self.assertRaises(ValueError):
                    self.request(action,change={"revision":1})
                check.assert_called_with(self.p.cfg,dict(self.binding,action="history"))
            report["jobs"][0]["status"]="FAILED"
            with patch.object(self.p,"functions",return_value={"ok":True}):
                self.assertTrue(self.request("deploy")["ok"])

    def test_release(self):
        with self.assertRaises(ValueError):
            self.request("list", namespace="other")
        self.request("deploy", files={"index.ts":"first"})
        first = self.request("list")["functions"][0]["current"]
        self.request("deploy", files={"index.ts":"second", "lib.ts":"export {}"})
        self.assertEqual(self.request("list")["functions"][0]["previous"], first)
        self.request("rollback")
        self.assertEqual(self.request("list")["functions"][0]["current"], first)
        self.request("delete")
        self.assertEqual(self.request("list")["functions"], [])
        self.dep["metadata"]["uid"] = "replacement"
        with self.assertRaises(ValueError):
            self.request("deploy", files={"index.ts":"third"})

    def test_services(self):
        meta = {"namespace":"prod", "annotations":{"supabase-manager.io/elastic-install": self.p.id[7:]}}
        pod = {"containers":[{"name":"auth"}, {"name":"realtime"}]}
        self.resources["deployment/shop-pg"] = {"metadata":meta, "spec":{"template":{"spec":pod}}}
        self.assertEqual(self.request("services")["services"], dict(auth=True, database=True, realtime=True, storage=False))
        meta["namespace"] = "foreign"
        with self.assertRaises(ValueError):
            self.request("services")

    def test_v3_runtime_redacts_and_checks_readiness(self):
        self.p.cfg.update(readOnly=True, independentApps=True, v3View=True, gateway="nginx", gatewayHost="shop.test")
        for role in ("pg","auth","rest","storage","realtime","functions"):
            name = "shop-" + role
            meta = dict(name=name, namespace="prod", uid="123", generation=2,
                        annotations={"supabase-manager.io/elastic-install":self.p.id[7:]})
            env = [dict(name="PASSWORD", value="never-return-this")]
            if role == "auth":
                env.append(dict(name="GOTRUE_DISABLE_SIGNUP", value="true"))
            if role == "functions":
                env.append(dict(name="KEY", valueFrom=dict(secretKeyRef=dict(name="never-return-this"))))
            c = dict(name="postgres" if role=="pg" else role, env=env)
            self.resources["deployment/"+name] = dict(metadata=meta, spec=dict(template=dict(spec=dict(containers=[c]))),
                status=dict(observedGeneration=2, readyReplicas=int(role!="rest"), updatedReplicas=1))
        with patch.object(worker.subprocess, "run", return_value=SimpleNamespace(returncode=0,stdout=b"401")):
            result = self.request("services")
        self.assertNotIn("never-return-this", json.dumps(result))
        self.assertEqual(result["settings"]["secrets"], ["KEY"])
        self.assertEqual(result["settings"]["values"]["GOTRUE_DISABLE_SIGNUP"], "true")
        self.assertTrue(result["services"]["gateway"] and result["services"]["functions"])
        self.assertFalse(result["services"]["rest"])
        self.resources["deployment/shop-rest"]["metadata"]["namespace"]="foreign"
        with self.assertRaises(ValueError):
            self.request("services")

    def test_read_only_independent_apps(self):
        self.p.cfg.update(readOnly=True, independentApps=True)
        for role in ("pg", "auth", "storage", "realtime"):
            name = "shop-" + role
            meta = dict(name=name, namespace="prod", annotations={"supabase-manager.io/elastic-install": self.p.id[7:]})
            self.resources["deployment/"+name] = dict(metadata=meta,
                spec=dict(template=dict(spec=dict(containers=[dict(name=role)]))))
        self.assertTrue(all(self.request("services")["services"].values()))
        self.assertTrue(self.request("history")["backupDisabled"])
        fn = self.dep["metadata"]
        del fn["labels"]
        fn["annotations"] = {"supabase-manager.io/elastic-install": self.p.id[7:]}
        self.assertEqual(self.request("list")["functions"], [])
        fn["annotations"]["supabase-manager.io/elastic-install"] = "foreign"
        with self.assertRaises(ValueError):
            self.request("list")
        for action in ("deploy", "backup", "delete", "rollback"):
            with self.assertRaises(ValueError):
                self.request(action)
        meta["namespace"] = "foreign"
        with self.assertRaises(ValueError):
            self.request("services")

    def test_backup(self):
        with patch.object(worker.threading, "Thread"):
            result = self.request("backup")
            with self.assertRaises(ValueError):
                self.request("backup")
        job = self.p.jobs[0]
        self.assertEqual(job["operationId"], result["operationId"])
        receipt = dict(phase="database-backup", projectId=self.p.id[3:], systemId="12345", backupId="day1", manifestSHA256="a"*64)
        with patch.object(worker.subprocess, "run", return_value=SimpleNamespace(stdout=json.dumps(receipt))):
            self.p.complete(job)
        self.assertTrue(worker.Project(self.p.cfg).jobs[0]["verified"])
        with self.assertRaises(ValueError):
            self.request("history", project="other")
