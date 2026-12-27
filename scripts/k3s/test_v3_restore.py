import json
from unittest import TestCase,mock

import elastic_pg
import v3_restore as restore


class PITR(TestCase):
    def setUp(self):
        self.r=dict(name="shop",namespace="lab",operation="a"*32,
                    identity=dict(cluster="cluster",namespaceUID="ns"))
        self.meta=dict(sha256="b"*64,system="137",timeline=3)
        self.target="2026-12-18T14:03:07.012345Z"
        self.obj=restore._manifest(self.r,self.meta,self.target,"lab-n","check")
        self.obj["metadata"]["uid"]="unique"

    def test_invalid(self):
        for date in ["2026-12-18",self.target[:-1],"2026-02-30T00:00:00Z",self.target+"; exit"]:
            with self.assertRaises(ValueError):
                restore._manifest(self.r,self.meta,date,"lab-n","check")
        for ref in ["","A","../dir","n"*64]:
            with self.assertRaises(ValueError):
                restore._manifest(self.r,self.meta,self.target,"lab-n",ref)
        for bad in [dict(sha256="b"),dict(system="0"),dict(timeline=-1)]:
            with self.assertRaises(ValueError):
                restore._manifest(self.r,dict(self.meta,**bad),self.target,"lab-n","check")

    def test_restore_uses_only_reviewed_archive_builds(self):
        self.assertEqual(self.obj["spec"]["containers"][0]["image"],elastic_pg.IMAGE)
        old="supabase/postgres:17.6.1.136"
        def build(tag):
            return restore._manifest(self.r,dict(self.meta,runtimePostgres=tag),self.target,"lab-n","check")
        self.assertEqual(build(old)["spec"]["containers"][0]["image"],old)
        with self.assertRaises(ValueError):
            build(old+"-other")

    def test_no_inplace_or_auto_promotion(self):
        spec=self.obj["spec"]
        self.assertFalse(spec["automountServiceAccountToken"])
        self.assertEqual(spec["restartPolicy"],"Never")
        self.assertIn("emptyDir",spec["volumes"][0])
        self.assertEqual([k["key"] for k in spec["volumes"][1]["secret"]["items"]],["sodium"])
        self.assertNotIn("hostPath",json.dumps(spec))
        env={e["name"]:e["value"] for e in spec["containers"][0]["env"]}
        self.assertEqual(env["TARGET"],"2026-12-18 14:03:07.012345+00")
        self.assertEqual(env["TIMELINE"],"3")
        for rule in ["listen_addresses=''","primary_conninfo=''","recovery_target_action=pause",
                     "pg_verifybackup","default_transaction_read_only=on"]:
            self.assertIn(rule,restore.START)
        self.assertIn("pg_is_in_recovery()",restore.CHECK)
        self.assertIn("pg_get_wal_replay_pause_state()='paused'",restore.CHECK)

    def test_cleanup_uid(self):
        def call(*args,**kw):
            if args[0]=="get":
                if args[1].startswith("namespace/"):
                    return json.dumps(dict(metadata=dict(uid="ns" if args[1]=="namespace/lab" else "cluster")))
                return json.dumps(self.obj)
        spy=mock.Mock(side_effect=call)
        restore.cleanup(spy,self.r,"shop-pitr-check")
        delete,=[x for x in spy.call_args_list if x.args[0]=="delete"]
        self.assertEqual(json.loads(delete.kwargs["body"])["preconditions"]["uid"],"unique")
        with self.assertRaisesRegex(ValueError,"replaced"):
            restore.cleanup(spy,self.r,"shop-pitr-check",expected_uid="old")
        self.obj["metadata"]["annotations"][elastic_pg.OWNER]="foreign"
        for name in ("shop-pitr-check","shop-pg","other-pitr-check"):
            with self.assertRaises(ValueError):
                restore.cleanup(spy,self.r,name)
        self.assertEqual(sum(x.args[0]=="delete" for x in spy.call_args_list),1)
