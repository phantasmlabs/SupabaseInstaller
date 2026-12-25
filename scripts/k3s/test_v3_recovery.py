from pathlib import Path
import tempfile
from unittest import TestCase
from unittest.mock import patch,Mock

import v3_recovery as recovery


class Recovery(TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root=Path(self.tmp.name)
        self.record=dict(identity=dict(cluster="kc",namespaceUID="ns"),operation="one",
                         keysUID="keys",name="shop",namespace="lab")
        self.ref="set-"+16*"a"
        self.path=self.root/self.ref
        self.path.mkdir(mode=0o700)
        self.item=dict(ref=self.ref,identity=recovery.bind(self.record),writer="shop-pg",
                       start="2026-12-18T01:00:00Z",end="2026-12-18T01:01:00.120000Z",
                       meta=dict(generation=0),archive=dict(segments=2,baseSHA256="hash"))
        recovery.save(self.path,self.item)

    def test_private_independent_lock(self):
        with recovery.lock(self.root),self.assertRaises(BlockingIOError):
            with recovery.lock(self.root):
                self.fail()
        self.root.chmod(0o755)
        with self.assertRaises(ValueError),recovery.lock(self.root):
            self.fail()

    def test_wrong_inputs_before_any_cluster_access(self):
        call=Mock()
        for target in ("2026-12-18T01:00:01","2026-12-18T01:01:00.120001Z","2026-12-18T00:59:59Z"):
            with self.assertRaises(ValueError):
                recovery.restore(call,self.record,self.root,self.ref,target,"new")
        for opt in (dict(operation="two"),dict(namespace="prod"),dict(keysUID="other")):
            with self.assertRaises(ValueError):
                recovery.catalog(self.root,dict(self.record,**opt),self.ref)
        call.assert_not_called()

    def test_old_term_never_extended(self):
        record=dict(self.record,database=dict(failover=dict(generation=1,primary="shop-pg-b")))
        with patch.object(recovery,"source",return_value=record),self.assertRaises(ValueError):
            recovery.seal(None,record,self.root,self.ref)

    def test_truncated_manifest(self):
        with patch.object(recovery,"check"),patch("v3_archive.verify",return_value=dict(segments=1,baseSHA256="hash")),\
                patch("v3_restore.restore") as pod,self.assertRaises(ValueError):
            recovery.restore(None,self.record,self.root,self.ref,self.item["end"],"new")
        pod.assert_not_called()

    def test_path_escape(self):
        for name in ("..","set-xyz","set-"+"a"*16+"/.."):
            with self.assertRaises(ValueError):
                recovery.directory(self.root,name)
        other="set-"+"b"*16
        (self.root/other).symlink_to(self.path)
        with self.assertRaises(ValueError):
            recovery.directory(self.root,other)


class DatabaseIdentity(TestCase):
    def setUp(self):
        import base64
        self.record=dict(identity=dict(cluster="kc",namespaceUID="ns"),operation="one",
                         keysUID="keys",name="shop",namespace="lab",database=dict(failover=dict(primary="pg")))
        self.secret=dict(metadata=dict(uid="keys",annotations={recovery.elastic_pg.OWNER:"one"}),
                         immutable=True,data={k:base64.b64encode(v*64).decode()
                                              for k,v in [("PGRST_JWT_SECRET",b"k"),("sodium",b"s")]})

    def test_only_pinned_immutable_keys(self):
        sql=recovery.identity_sql(self.record,self.secret,"123")
        for value in ["k"*64,"s"*64,*self.secret["data"].values(),"ALTER DATABASE"]:
            self.assertNotIn(value,sql)
        for change in [dict(uid="other"),dict(deletionTimestamp="now"),dict(annotations={
                recovery.elastic_pg.OWNER:"other"})]:
            with self.assertRaises(ValueError):
                recovery.identity_sql(self.record,dict(self.secret,metadata=dict(self.secret["metadata"],**change)),"123")
        with self.assertRaises(ValueError):
            recovery.identity_sql(self.record,dict(self.secret,immutable=False),"123")

    def test_readback_and_receipt_prevent_reenrollment(self):
        with tempfile.TemporaryDirectory() as folder,patch.object(recovery.v3_evolve,"_get",return_value=self.secret), \
                patch.object(recovery.core_pg,"sql",side_effect=["verified","t","f"]) as sql:
            root=Path(folder)
            recovery.verify_writer(None,self.record,root,"123",initialize=True)
            self.assertIn("ALTER DATABASE",sql.call_args_list[0].args[-1])
            with self.assertRaises(ValueError):
                recovery.verify_writer(None,self.record,root,"123",initialize=True)
            with self.assertRaises(ValueError):
                recovery.verify_writer(None,self.record,root,"456",initialize=True)
            self.assertEqual(sql.call_count,3)
            for query in sql.call_args_list[1:]:
                self.assertNotIn("ALTER DATABASE",query.args[-1])

    def test_receipt_lost_after_publication(self):
        with tempfile.TemporaryDirectory() as folder,patch.object(recovery.core_pg,"sql") as sql:
            root=Path(folder)
            ref="set-"+16*"a"
            (root/ref).mkdir(mode=0o700)
            recovery.save(root/ref,dict(ref=ref,identity=recovery.bind(self.record),meta=dict(jwtBinding=1)))
            with self.assertRaises(ValueError):
                recovery.verify_writer(None,self.record,root,"123",initialize=True)
            sql.assert_not_called()

    def test_api_conflict_stops_before_sql(self):
        api=dict(immutable=True,data=dict(PGRST_JWT_SECRET="different"))
        with tempfile.TemporaryDirectory() as folder,patch.object(recovery.v3_evolve,"_get",side_effect=[self.secret,api]), \
                patch.object(recovery.core_pg,"sql") as sql:
            with self.assertRaisesRegex(ValueError,"disagree"):
                recovery.verify_writer(None,self.record,Path(folder),"123",initialize=True)
            sql.assert_not_called()

    def test_restore_never_registers_or_accepts_missing_evidence(self):
        modern=recovery.identity_sql(self.record,self.secret,"123",restoring=True)
        old=recovery.identity_sql(self.record,self.secret,"123",restoring=True,legacy=True)
        for query in (old,modern):
            self.assertNotIn("ALTER DATABASE",query)
            self.assertIn("pg_is_wal_replay_paused()",query)
        self.assertIn("marker IS NULL THEN old IS NOT NULL",old)
        self.assertIn("marker IS NULL THEN false",modern)
        with self.assertRaises(ValueError):
            recovery.identity_sql(self.record,self.secret,"123",restoring=True,enroll=True)
