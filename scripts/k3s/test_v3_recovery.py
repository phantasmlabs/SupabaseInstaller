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

    def test_cycle_rotates_only_on_reviewed_build_change(self):
        from runtime_catalog import SERVICE_PAIRS
        old,new=SERVICE_PAIRS["postgres"]
        r=dict(self.record,database=dict(failover=dict(primary="shop-pg",generation=0),
               replication=dict(identity=dict(system="123"))),runtimePostgres=new)
        self.item["meta"].update(jwtBinding=1,system="123",runtimePostgres=old)
        recovery.save(self.path,self.item)
        with patch.object(recovery.core_pg,"sql",return_value="2026-12-18T02:00:00Z"), \
             patch.object(recovery,"source",return_value=r),patch.object(recovery,"create") as create, \
             patch.object(recovery,"seal") as seal:
            recovery.cycle(None,r,self.root,86400)
            create.assert_called_once_with(None,r,self.root)
            seal.assert_not_called()
            with self.assertRaises(ValueError):
                recovery.cycle(None,dict(r,runtimePostgres="unreviewed"),self.root,86400)
            r["database"]["replication"]["identity"]["system"]="999"
            with self.assertRaises(ValueError):
                recovery.cycle(None,r,self.root,86400)
            create.assert_called_once()
            r["database"]["replication"]["identity"]["system"]="123"
            recovery.cycle(None,dict(r,runtimePostgres=old),self.root,86400)
            seal.assert_called_once_with(None,dict(r,runtimePostgres=old),self.root,self.ref)

    def test_manager_backup_requires_installation_handoff(self):
        import checkpoint
        import v3_manager_backup as manager

        state = self.root.resolve() / "installed"
        repo = self.root.resolve() / "independent"
        repo.mkdir(mode=0o700)
        record = dict(self.record, installed=True)
        binding = dict(record, cluster=record["identity"]["cluster"])
        item = dict(self.item, archive=dict(segments=1))

        def submit():
            service.handle(dict(service.binding, action="backup"))
            service.thread.join(timeout=5)
            self.assertFalse(service.thread.is_alive())
            return service.jobs[0]

        with checkpoint.locked(state) as writer:
            writer.write(record)
            service = manager.Backups(binding, state, repo, "/lab")
            with patch.object(recovery, "create") as create:
                failed = submit()
                create.assert_not_called()
                self.assertEqual(failed["status"], "FAILED")
                self.assertFalse(failed["verified"])
        with patch.object(recovery.release, "kubectl", return_value=None), \
                patch.object(recovery, "create", return_value=item) as create, \
                patch.object(recovery, "catalog", return_value=item), \
                patch("v3_archive.verify", return_value=item["archive"]):
            done = submit()
            create.assert_called_once_with(None, record, repo)
            self.assertTrue(done["verified"])
            self.assertEqual(done["status"], "SUCCEEDED")
            self.assertEqual(service.jobs[1], failed)
            self.assertEqual(checkpoint.snapshot(state), record)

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


class ReceiverBinding(TestCase):
    def record(self,count):
        nodes = [dict(name=n,uid=n,ip="10.1.0."+str(i)) for i,n in enumerate("abc"[:count+1],1)]
        layout = dict(db=nodes[0],replicas=nodes[1:])
        pin = dict(cores=nodes[1:],system="123")
        if count == 1:
            layout.update(starterRole="mixed",witness=None)
            pin.update(starter=True)
        state = dict(anchor=nodes[0],followers=nodes[1:],receiverNames=list("bc"[:count]),generation=0)
        return dict(name="shop",operation="op",identity=layout,database=dict(replication=dict(identity=pin,synchronous=True),failover=state))

    def test_exact_set_and_promoted_writer(self):
        for n in (1,2):
            r = self.record(n)
            recovery.registered_receivers(r)
            s = r["database"]["failover"]
            s["anchor"],s["followers"][0] = s["followers"][0],s["anchor"]
            s["generation"] = 1
            recovery.registered_receivers(r)

    def test_missing_and_foreign_followers(self):
        for edit in (dict(followers=[dict(name="b",uid="b",ip="10.1.0.2")],receiverNames=["b"]),
                     dict(receiverNames=["b","b"]),dict(receiverNames=["b"]),
                     dict(anchor=dict(name="a",uid="replaced",ip="10.1.0.1"))):
            r = self.record(2)
            r["database"]["failover"].update(edit)
            with self.assertRaises(ValueError):
                recovery.registered_receivers(r)

    def test_exact_tls_streams(self):
        import json
        def call(*args):
            b = args[3]=="sbi-standby=b"
            return json.dumps(dict(items=[dict(metadata={},spec=dict(nodeName="b" if b else "c"),
                status=dict(podIP="10.0.0.1" if b else "10.0.0.2",conditions=[dict(type="Ready",status="True")]))]))
        one = "sbi_b|10.0.0.1|sbi_stream|t|streaming|quorum"
        both = one+"\nsbi_c|10.0.0.2|sbi_stream|t|streaming|quorum"
        for n,rows in [(1,one),(2,both)]:
            s = self.record(n)["database"]["failover"]
            def valid(output):
                return recovery.core_pg.verify_receivers(call,lambda _:output,"pg",s["followers"],True,
                                                         receivers=s["receiverNames"])
            self.assertTrue(valid(rows))
            for invalid in (one if n==2 else both,rows.replace("|t|","|f|"),rows.replace("quorum","async"),
                            rows.replace("10.0.0.1","10.0.0.9"),rows.replace("sbi_stream","unknown")):
                self.assertFalse(valid(invalid))

    def test_unregistered_witness_cannot_be_ignored_as_pair(self):
        import starter_evolve
        r = self.record(1)
        nodes = [(dict(name=k),dict(metadata=dict(labels={starter_evolve.ETCD:"true"}))) for k in "abw"]
        sql = Mock()
        with patch("compute_nodes._inventory",return_value=nodes),self.assertRaisesRegex(ValueError,"etcd"):
            recovery.check_streams(None,r,sql)
        sql.assert_not_called()

    def test_witness_conflict_stops_before_sql(self):
        r = self.record(1)
        r["identity"]["witness"] = dict(name="w",uid="original",ip="10.1.0.3")
        for failing in ("guard","live_witness"):
            with self.subTest(failing=failing),patch("starter_evolve.checked_voters") as guard, \
                    patch("starter_evolve.live_witness") as lease:
                sql = Mock()
                (guard if failing=="guard" else lease).side_effect = ValueError("witness conflict")
                with self.assertRaisesRegex(ValueError,"witness conflict"):
                    recovery.check_streams(None,r,sql)
                guard.assert_called_once_with(None,r["identity"],"op",allow_pair=False)
                sql.assert_not_called()

    def test_db_node_replacement_and_replay_failure_stop_capture(self):
        r = self.record(1)
        s = r["database"]["failover"]
        s.update(primary="shop-pg",uid="writer")
        nodes = [(dict(n,ready=True),{}) for n in (s["anchor"],*s["followers"])]
        def resource(call,record,ref):
            return dict(metadata=dict(uid="writer"),spec=dict(
                selector=dict(matchLabels={"sbi-standby":"b"}),
                template=dict(spec=dict(nodeName="b" if ref=="deployment/b" else "a"))))
        with patch("starter_evolve.checked_voters",return_value={n["name"]:(n,obj) for n,obj in nodes}), \
             patch.object(recovery.v3_evolve,"_get",side_effect=resource), \
             patch.object(recovery.core_pg,"verify_receivers",return_value=True), \
             patch.object(recovery.core_pg,"sql",return_value="f") as replay:
            sql = Mock(side_effect=["0/123",recovery.core_pg.SYNC])
            with self.assertRaisesRegex(ValueError,"replay position"):
                recovery.check_streams(None,r,sql)
            query = replay.call_args.args[-1]
            for key in ("system_identifier=123","pg_last_wal_replay_lsn()>='0/123'","pg_is_in_recovery()",
                        "NOT pg_is_wal_replay_paused()"):
                self.assertIn(key,query)
            nodes[1][0]["uid"] = "foreign"
            with self.assertRaisesRegex(ValueError,"replaced"):
                recovery.check_streams(None,r,sql)
            self.assertEqual(sql.call_count,2)

    def test_never_enroll_or_start_backup_on_truncated_topology(self):
        r = self.record(2)
        s = r["database"]["failover"]
        s.update(primary="shop-pg",serviceUID="svc",selector={"owner":"x"},phase="watch",
                 receiverNames=["b"],followers=s["followers"][:1])
        svc = dict(metadata=dict(uid="svc"),spec=dict(selector=s["selector"]))
        with patch.object(recovery,"check"),patch.object(recovery.v3_evolve,"_get",return_value=svc), \
             patch.object(recovery.v3_backup,"backup") as capture,patch.object(recovery,"verify_writer") as enroll:
            with self.assertRaisesRegex(ValueError,"receiver set"):
                recovery.create(None,r,Path("/unused"))
            capture.assert_not_called()
            enroll.assert_not_called()
