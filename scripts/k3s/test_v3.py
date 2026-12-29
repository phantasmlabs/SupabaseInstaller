import argparse
import json
import unittest
from unittest.mock import Mock,patch
import v3


class V3(unittest.TestCase):
    def setUp(self):
        self.args=argparse.Namespace(name="shop",namespace="lab",database_node="data",application_node="app",
            project_origin="https://example.test",authorize_cluster="cluster",functions_dir=None,
            s3_files="private",init_supabase=True)
        self.inventory=[dict(name=n,uid=n+"-id",ready=True,schedulable=True) for n in ("app","data")]
        self.call=Mock(side_effect=self.get)
        for obj,attr,value in ((v3.compute.nodes,"discover",self.inventory),(v3.services,"shared_files",{})):
            p=patch.object(obj,attr,return_value=value)
            p.start()
            self.addCleanup(p.stop)

    def get(self,verb,ref,*args,**kwargs):
        self.assertEqual(verb,"get")
        uid={"namespace/kube-system":"cluster","namespace/lab":"namespace","node/app":"app-id"}[ref]
        return json.dumps(dict(metadata=dict(uid=uid),spec=dict(podCIDR="10.42.1.0/24")))

    def test_plan_read_only_and_pinned(self):
        plan=v3.plan(self.call,self.args)
        self.assertEqual(plan["app"]["uid"],"app-id")
        self.assertEqual(plan["db"]["uid"],"data-id")
        self.assertEqual(plan["cidr"],"10.42.1.0/24")
        self.assertNotIn("private",json.dumps(plan))
        self.inventory[0]["uid"]="other"
        with self.assertRaisesRegex(ValueError,"replaced"):
            v3.plan(self.call,self.args)

    def test_unsafe_inputs(self):
        for k,v in [("database_node","app"),("authorize_cluster","other"),("project_origin","http://example.test"),
                    ("s3_files",None),("name","/bad"),("application_node","missing")]:
            with self.subTest(k=k), self.assertRaises(ValueError):
                v3.plan(self.call,argparse.Namespace(**dict(vars(self.args),**{k:v})))

    def test_refuse_changed_binding(self):
        journal=Mock()
        journal.read.return_value=dict(name="shop",namespace="lab",identity=dict(cluster="changed"))
        with self.assertRaisesRegex(ValueError,"identity changed"):
            v3.install(self.call,self.args,journal)
        journal.write.assert_not_called()

    def test_missing_keys_never_reinitialize(self):
        record=dict(identity=dict(db=dict(name="data")),operation="a"*32,prepared=True,keysUID="old")
        with self.assertRaisesRegex(ValueError,"restore missing"):
            v3.database(Mock(return_value=b""),self.args,Mock(),record)

    def test_ha_requires_independent_data_and_application_nodes(self):
        for peers in (["one"],["app","one"],["data","one"],["one","one"],["one","two","three"]):
            self.args.replica_node=peers
            with self.subTest(peers=peers), self.assertRaisesRegex(ValueError,"two distinct"):
                v3.plan(self.call,self.args)

    def test_retired_writer_cannot_be_reinstalled(self):
        for phase,generation in (("watch",1),("elect",0),("returning",0)):
            journal=Mock()
            journal.read.return_value=dict(database=dict(failover=dict(phase=phase,generation=generation)))
            with self.assertRaisesRegex(ValueError,"retired"):
                v3.install(self.call,self.args,journal)
            journal.write.assert_not_called()

    def test_controller_rejects_unfinished_and_single_writer_installations(self):
        for record in (None,dict(installed=False),dict(installed=True,identity={})):
            with self.assertRaisesRegex(ValueError,"completed V3 HA"):
                v3.reconcile(self.call,Mock(read=Mock(return_value=record)))
        self.call.assert_not_called()

    def test_reader_plan_rejects_missing_or_overlapping_nodes(self):
        self.args.reader_node=["read"]
        with self.assertRaisesRegex(ValueError,"independent"):
            v3.plan(self.call,self.args)
        self.args.replica_node=["b","c"]
        self.args.reader_node=["c"]
        with self.assertRaisesRegex(ValueError,"independent"):
            v3.plan(self.call,self.args)
        self.args.reader_node=["read"]
        self.inventory.extend(dict(name=n,uid=n+"-id",ready=True,schedulable=True) for n in ("b","c","read"))
        for i,node in enumerate(self.inventory):
            node["ip"]="10.0.0."+str(i+1)
        cidrs={n["name"]:f"10.42.{i}.0/24" for i,n in enumerate(self.inventory)}
        def get(verb,ref,*args):
            if not ref.startswith("node/"):
                return self.get(verb,ref,*args)
            name=ref.split("/")[1]
            return json.dumps(dict(metadata=dict(uid=name+"-id"),spec=dict(podCIDR=cidrs[name])))
        plan=v3.plan(get,self.args)
        self.assertEqual(plan["readers"][0]["name"],"read")
        self.assertEqual(plan["readPolicy"]["cooldown"],60)
        cidrs["read"]=cidrs["data"]
        with self.assertRaisesRegex(ValueError,"reader binding"):
            v3.plan(get,self.args)

    def test_read_loop_requires_pinned_namespace(self):
        journal=Mock()
        record=dict(installed=True,namespace="lab",identity=dict(readers=[{}],namespaceUID="wrong"))
        with self.assertRaisesRegex(ValueError,"namespace"):
            v3.readers_tick(self.call,record,journal)
        journal.write.assert_not_called()

    def test_fast_shutdown_does_not_reduce_database_grace_or_force_kill(self):
        db=dict(name="postgres",command=["postgres"])
        pool=dict(name="pgbouncer")
        collector=dict(name="db-metrics",command=["node","-e","setInterval(()=>{},100)"])
        pod=dict(containers=[db,pool,collector])
        v3.fast_stop(pod)
        self.assertNotIn("terminationGracePeriodSeconds",pod)
        self.assertEqual(db,dict(name="postgres",command=["postgres"]))
        self.assertEqual(pool["lifecycle"]["preStop"]["exec"]["command"][-1],"kill -INT 1")
        self.assertIn("process.once('SIGTERM'",collector["command"][2])

    def test_only_new_ha_shortens_retired_rest_overlap(self):
        import workloads
        for record,delay in (({},5),({"restMinReadySeconds":1},1)):
            _,deployment=workloads._pair("lab","shop","rest",1,workloads._rest("shop-api",8))
            spec=deployment["spec"]
            v3.ha_rest_rollout(spec,record)
            self.assertEqual(spec["minReadySeconds"],delay)
            self.assertEqual(spec["strategy"]["rollingUpdate"],dict(maxSurge=1,maxUnavailable=0))
            pod=spec["template"]["spec"]
            self.assertEqual(pod["terminationGracePeriodSeconds"],65)
            self.assertEqual(pod["containers"][0]["readinessProbe"],dict(
                httpGet=dict(port=3001,path="/ready"),periodSeconds=1,timeoutSeconds=1,failureThreshold=2))
        for invalid in (True,0,-1,5):
            with self.assertRaises(ValueError):
                v3.ha_rest_rollout(dict(minReadySeconds=5),dict(restMinReadySeconds=invalid))
