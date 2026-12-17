import json
from unittest import TestCase, mock
import v3_expand as expand


class Expansion(TestCase):
    def setUp(self):
        self.journal=mock.Mock()
        a,b,c=[dict(name=name,ip=f"10.1.1.{i}",uid=name) for i,name in enumerate("abc",1)]
        self.layout=dict(db=a,replicas=[b,c],namespaceUID="lab",cluster="cluster",
                         replicationHBA=["rule"])
        self.record=dict(identity=self.layout,cluster="cluster",operation="aa",keysUID="keys",
                         name="shop",namespace="lab")
        self.data={"stream.pass":b"private-pass","ca.crt":b"ca","sodium":b"sodium"}
        self.deps={}
        self.sync=""
        self.queries=[]
        for obj,name,opts in [
            (expand.v3_sync,"hba",dict(return_value=["rule"])),
            (expand.elastic_host,"create",{}),
            (expand.pg,"sql",dict(side_effect=self.sql)),
            (expand.pg,"standby",dict(side_effect=self.standby)),
            (expand.pg,"verify_receivers",dict(return_value=True)),
            (expand.pg,"wait",dict(side_effect=lambda check:self.assertTrue(check()))),
        ]:
            patch=mock.patch.object(obj,name,**opts)
            patch.start()
            self.addCleanup(patch.stop)

    def standby(self,call,ref,node,*args,**kwargs):
        self.deps[ref]=dict(replicas=1,selector=dict(matchLabels={"sbi-standby":ref}),
          template=dict(spec=dict(nodeName=node["name"],volumes=[dict(hostPath=dict(
            path=str(expand.elastic_pg.ROOT/"aa"/ref)))])))

    def sql(self,call,ref,user,q):
        self.queries.append(q)
        if q.startswith("SELECT system_identifier"):
            return "123"
        if q.startswith("SHOW"):
            return self.sync
        if q.startswith("ALTER SYSTEM"):
            self.sync="" if "RESET" in q else expand.pg.SYNC
        if "pg_current_wal_flush_lsn()" in q:
            return "1/F"
        return "t"

    def call(self,verb,ref,*args,**kwargs):
        if verb=="exec":
            return b""
        if ref=="pods":
            return '{"items":[]}'
        kind,name=ref.split("/")
        if verb=="scale":
            self.deps[name]["replicas"]=0
            return
        spec={}
        uid=name
        if name=="shop-pg-keys":
            uid="keys"
        if name=="kube-system":
            uid="cluster"
        if kind=="service":
            spec=dict(selector={"sbi-v3-database":"aa"},clusterIP="10.43.0.1")
        if kind=="deployment":
            if name!="shop-pg" and name not in self.deps:
                return ""
            spec=self.deps.get(name,dict(replicas=1,template=dict(spec=dict(nodeName="a"))))
        return json.dumps(dict(metadata=dict(annotations={expand.elastic_pg.OWNER:"aa"},uid=uid,
                                            resourceVersion="1"),spec=spec))

    def prepare(self):
        expand.prepare(self.call,self.record,self.journal,self.data)

    def activate(self):
        expand.activate(self.call,self.record,self.journal,self.data)

    def undo(self):
        expand.undo(self.call,self.record,self.journal)

    def test_retry_cancel_and_recreate(self):
        self.prepare()
        self.prepare()
        self.assertNotIn("failover",self.record["database"])
        self.assertEqual(self.sync,"")
        self.assertEqual(len(self.deps),2)
        self.assertNotIn("private-pass",json.dumps(self.record))
        self.activate()
        self.activate()
        self.assertEqual(self.sync,expand.pg.SYNC)
        self.assertEqual(self.record["database"]["failover"]["receiverNames"],list(self.deps))
        self.undo()
        self.undo()
        self.assertFalse(self.sync)
        self.assertTrue(all(not dep["replicas"] for dep in self.deps.values()))
        self.prepare()
        self.assertEqual(len(self.deps),4)

    def test_wrong_candidate_and_wrong_cluster(self):
        self.prepare()
        self.record["cluster"]="changed"
        with self.assertRaises(ValueError):
            self.activate()
        self.record["cluster"]="cluster"
        self.record["expansion"]["uids"][next(iter(self.deps))]="changed"
        with self.assertRaises(ValueError):
            self.activate()
        self.assertEqual(self.sync,"")

    def test_no_rollback_of_committed_ha(self):
        self.prepare()
        self.activate()
        self.record["installed"]=True
        with self.assertRaises(ValueError):
            self.undo()
        self.assertEqual(self.sync,expand.pg.SYNC)

    def test_partial_candidate(self):
        with mock.patch.object(expand.pg,"standby",side_effect=RuntimeError()),self.assertRaises(RuntimeError):
            self.prepare()
        with self.assertRaises(ValueError):
            self.activate()
        self.undo()
        self.assertNotIn("database",self.record)
