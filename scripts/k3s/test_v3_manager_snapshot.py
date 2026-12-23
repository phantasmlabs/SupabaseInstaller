import json
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import cluster_join
import project_node_guard
import v3_manager_snapshot as report


class MixedSnapshot(unittest.TestCase):
    def setUp(self):
        self.owner = "a"*32
        self.args = SimpleNamespace(project="shop", namespace="lab", operation=self.owner)
        self.ref = "shop-pg-x0123456789-b"
        self.db = self.pod(self.ref, {"sbi-standby":self.ref, "sbi-writer":self.ref}, "b",
                           ["postgres","pgbouncer","db-metrics"])
        self.db["spec"]["volumes"] = [
            dict(name="data",hostPath=dict(path="/var/lib/sbi/elastic-pg/"+self.owner+"/"+self.ref)),
            dict(name="keys",secret=dict(secretName="shop-pg-keys"))]
        self.rest = self.pod("shop-rest",{"sbi-v3-app":"shop-rest"},"b",["rest"])
        self.writer = self.pod("shop-pg",{"sbi-v3-database":self.owner},"a",["postgres","pgbouncer"])

    def pod(self, name, labels, node, services):
        return dict(kind="Pod", metadata=dict(name=name+"-id-1",namespace="lab",labels=labels),
                    spec=dict(nodeName=node), status=dict(conditions=[dict(type="Ready",status="True")],
                    containerStatuses=[dict(name=s,ready=True,state=dict(running={})) for s in services]))

    def deployment(self, name, labels, owner=None):
        return dict(kind="Deployment",metadata=dict(name=name, namespace="lab",
                    annotations={"supabase-manager.io/elastic-install":owner or self.owner}),
                    spec=dict(selector=dict(matchLabels=labels), replicas=1))

    def snapshot(self):
        def get(key):
            if key == "namespace/kube-system":
                return dict(metadata=dict(uid="cluster"))
            if key == "pods":
                return dict(items=[self.writer,self.db,self.rest])
            if key == "pods.metrics.k8s.io":
                return dict(items=[dict(metadata=self.db["metadata"],containers=[
                    dict(name="postgres",usage=dict(cpu="5m",memory="512Mi"))])])
            name = key.split("/")[1]
            labels = {"sbi-v3-database":self.owner} if name=="shop-pg" else {"sbi-v3-app":name}
            return self.deployment(name,labels)
        p = SimpleNamespace(id="ha.k3s-"+self.owner, get=get,
                            cfg=dict(cluster="cluster",application="shop",namespace="lab",singlePrimary=True))
        return report.snapshot(p)

    def test_read_only_snapshot_follows_new_standby_without_claiming_sync(self):
        s = self.snapshot()
        self.assertIsNone(s["database"])
        self.assertEqual(s["metrics"][0]["name"],"b")
        self.assertEqual({w["role"] for w in s["nodes"][1]["workloads"]},{"postgres","pgbouncer","db-metrics","rest"})
        self.db["metadata"]["deletionTimestamp"]="now"
        self.assertEqual(self.snapshot()["database"]["primary"],"a")
        self.db["metadata"].pop("deletionTimestamp")
        self.db["spec"]["volumes"][0]["hostPath"]["path"]="/foreign"
        self.assertEqual(self.snapshot()["metrics"],[])
        self.writer["status"]["containerStatuses"].pop()
        self.assertEqual(self.snapshot()["database"]["pool"],"Pool unconfirmed")
        self.assertEqual(self.snapshot()["infrastructure"][0]["instances"],[])

    def test_live_status_observes_only_owned_deployments_and_never_invents_pool(self):
        self.db["status"]["containerStatuses"][1]["state"]=dict(waiting={})
        items = [self.db,self.rest,self.deployment(self.ref,self.db["metadata"]["labels"]),
                 self.deployment("shop-rest",self.rest["metadata"]["labels"])]
        def call(*argv,timeout):
            self.assertEqual(argv,("get","deployments,pods","-o","json"))
            return json.dumps(dict(items=items))
        n = dict(name="b",uid="uid",role="mixed",ip="10.0.0.2",control=True,schedulable=True,ready=True)
        with patch.object(cluster_join,"_cluster",return_value=(call,[n],())):
            project_node_guard.handle(self.args,dict(action="inventory"))
            node, = cluster_join.status(self.args)
        rows = {w["role"]:w for w in node["workloads"]}
        self.assertEqual(rows["pgbouncer"],dict(role="pgbouncer",running=0,ready=0))
        self.assertEqual(rows["rest"]["ready"],1)
        self.db["status"]["containerStatuses"].pop(1)
        self.assertNotIn("pgbouncer",report.live_workloads(call,self.args)["b"])
        items[2]["metadata"]["annotations"]={}
        self.assertEqual(set(report.live_workloads(call,self.args)["b"]),{"rest"})


if __name__ == "__main__":
    unittest.main()
