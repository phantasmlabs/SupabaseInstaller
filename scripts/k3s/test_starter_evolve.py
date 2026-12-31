import json
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import core_failover as failover
import starter_evolve as ev
import v3_apps


class Starter(unittest.TestCase):
    def setUp(self):
        self.a,self.b,self.w = [dict(name=n,uid=n,ip="10.0.0."+str(i)) for i,n in enumerate("abw",1)]
        self.layout = dict(starterRole="mixed",db=self.a,app=self.a,replicas=[self.b],witness=self.w)
        self.inventory=[]
        for n,role in ((self.a,None),(self.b,"mixed"),(self.w,"witness")):
            labels={ev.ETCD:"true",ev.ROLE:role,"supabase-manager.io/project":"a"*32}
            self.inventory.append((dict(n,ready=True,cordoned=False),dict(metadata=dict(labels=labels),
                spec=dict(taints=[dict(key=ev.ROLE,value=role,effect="NoSchedule")]))))
        self.record = dict(cluster="cluster",namespace="lab",name="shop",operation="a"*32,identity=self.layout,
            database=dict(node=self.a,supabase=True,uid="keys",
                          replication=dict(uid="stream",synchronous=True,
                                           identity=dict(starter=True,system="123",cores=[self.b],deployment="a")),
                          failover=dict(primary="shop-pg",receiverNames=["shop-pg-x-b"],phase="watch",generation=0)))
        self.call=Mock(return_value=b"ok")

    def test_witness_lease_must_be_recent_and_from_pinned_node(self):
        from datetime import datetime, timezone, timedelta
        stamp = datetime(2026, 1, 1, tzinfo=timezone.utc)
        owner = dict(kind="Node",name="w",uid="w")
        obj = dict(kind="Lease",metadata=dict(name="w",namespace="kube-node-lease",ownerReferences=[owner]),
                   spec=dict(holderIdentity="w",renewTime=stamp.isoformat(),leaseDurationSeconds=40))
        def verify(age=0):
            self.call.return_value=json.dumps(obj).encode()
            ev.live_witness(self.call,self.layout,now=stamp+timedelta(seconds=age))
        verify(24)
        self.call.assert_called_once_with("get","--raw=/apis/coordination.k8s.io/v1/namespaces/kube-node-lease/leases/w")
        for age in (-3,25,40):
            with self.assertRaises(ValueError):
                verify(age)
        for target,changes in [(owner,dict(uid="changed")), (obj["metadata"],dict(deletionTimestamp="x")),
                               (obj["spec"],dict(holderIdentity="b")), (obj["spec"],dict(leaseDurationSeconds=5)),
                               (obj["spec"],dict(renewTime="2026-01-01T00:00:00"))]:
            with patch.dict(target,changes), self.assertRaises(ValueError):
                verify(10)

    def test_resumed_promotion_rechecks_wal_before_issuing_sql(self):
        c=failover.Controller(self.call,self.record,Mock())
        winner="shop-pg-x-b"
        c.s.update(winner=winner,fenceUID="fence",uid="a",flush="0/20",
                   armed=dict(uids={winner:"b"},started={winner:11},system=c.system,floor="0/10"))
        c.guard=Mock(return_value=dict(spec=dict(replicas=0)))
        c.owned=Mock(side_effect=lambda ref:dict(metadata=dict(uid="fence" if ref.startswith("pod/") else "b"),
                                                 status=dict(phase="Succeeded")))
        c.sql=Mock()
        for change in (dict(paused="paused"),dict(receive="0/21"),dict(fsync="off")):
            row=dict(recovery=True,receiver=None,system=c.system,started=11,replay="0/20",
                     receive="0/20",fsync="on",paused="not paused")
            row.update(change)
            c.sample=Mock(return_value=row)
            with patch.object(failover.elastic_host,"create"), self.assertRaises(ValueError):
                c.promote()
        c.sql.assert_not_called()

    def test_compact_profile_is_scoped_to_b(self):
        self.layout["compactMixed"]=True
        for node in ("a","b"):
            command=["postgres","-c","synchronous_commit=on"]
            requests=dict(cpu="500m",memory="512Mi")
            pod=dict(nodeName=node,containers=[dict(command=command,resources=dict(requests=requests))])
            ev.v3.compact_mixed(pod,self.layout)
            self.assertEqual(requests,dict(cpu="500m",memory="320Mi" if node=="b" else "512Mi"))
            self.assertEqual("shared_buffers=48MB" in command,node=="b")
            self.assertIn("synchronous_commit=on",command)
            self.assertNotIn("synchronous_commit=off",command)

    def test_compact_profile_preserves_custom_requests_and_non_mixed_candidates(self):
        for label,role,memory in ((True,"mixed","1Gi"),(False,"mixed","512Mi"),
                                  (True,"standby","512Mi"),("false","mixed","512Mi")):
            db=dict(command=["postgres"],resources=dict(requests=dict(cpu="500m",memory=memory)))
            ev.v3.compact_mixed(dict(nodeName="b",containers=[db]),
                                dict(self.layout,compactMixed=label,starterRole=role))
            self.assertEqual(db["resources"]["requests"]["memory"],memory)

    def test_compact_writer_keeps_pool_metrics_and_shutdown(self):
        import v3_pool
        layout = dict(self.layout, compactMixed=True, cidr="10.42.0.0/24",
                      replicationHBA=["hostssl replication sbi_stream 10.42.1.0/24 scram-sha-256"])
        data = {key:("postgres://"+role+":"+"a"*64+"@localhost/postgres").encode()
                for role,key in v3_pool.ROLES.items()}
        data.update({"ca.crt":b"ca","monitor.password":b"test"})
        v3_pool.configure(data)
        for node in ("a","b"):
            db = dict(name="postgres", command=["postgres","-c","synchronous_commit=on"],
                      env=[dict(name="RULES",value=layout["replicationHBA"][0])],
                      resources=dict(requests=dict(cpu="500m",memory="512Mi")))
            pod = dict(nodeName=node,containers=[db],volumes=[])
            ev.v3.attach_writer(pod,dict(self.record,identity=layout),data)
            db,pool,collector = pod["containers"]
            self.assertIn("synchronous_commit=on",db["command"])
            self.assertIn("max_connections=100",db["command"])
            self.assertNotIn("limits",db["resources"])
            self.assertEqual(pool["lifecycle"]["preStop"]["exec"]["command"][-1],"kill -INT 1")
            self.assertIn("process.once('SIGTERM'",collector["command"][-1])
            self.assertEqual(collector["command"][:-2],["node","--jitless","--max-semi-space-size=1"]
                             if node=="b" else ["node"])
            self.assertEqual(collector["resources"]["limits"]["memory"],"128Mi")
            self.assertEqual(sum(int(c["resources"]["requests"]["memory"][:-2])
                                 for c in pod["containers"]),400 if node=="b" else 592)

    def test_pair_promotes_into_replication_only_mode_then_waits_for_return(self):
        winner="shop-pg-x-b"
        self.record["database"]["failover"].update(phase="promote",winner=winner,fenceUID="fence",uid="a",
            flush="0/20",armed=dict(uids={winner:"b"},started={winner:11},timeline=1,system="123",floor="0/10"))
        c=failover.Controller(self.call,self.record,Mock())
        c.guard=Mock(return_value=dict(spec=dict(replicas=0)))
        c.owned=Mock(side_effect=lambda ref:dict(metadata=dict(uid="fence" if ref.startswith("pod/") else "b"),
                                                 status=dict(phase="Succeeded")))
        c.sample=Mock(side_effect=[
            dict(recovery=True,receiver=None,system="123",started=11,replay="0/20",
                 receive="0/20",fsync="on",paused="not paused"),
            dict(recovery=False,system="123",history="1 0/20 promoted")])
        c.sql=Mock(return_value="t")
        c.open_hba=Mock()
        with patch.object(failover.elastic_host,"create"):
            self.assertEqual(c.tick(),"returning")
        c.open_hba.assert_called_once_with(winner,active=False)
        c.offline=True
        self.assertEqual(c.tick(),"returning")
        self.assertEqual(c.open_hba.call_count,1)

    def test_guard_uses_one_live_inventory_per_check(self):
        self.layout["namespaceUID"]="project"
        c=failover.Controller(self.call,self.record,Mock())
        c.s.update(anchor=self.a,uid="a",serviceUID="service")
        def read(*args):
            if args[1]=="--raw=/readyz":
                return b"ok"
            if args[1]=="namespace/kube-system":
                return json.dumps(dict(items=[dict(metadata=dict(name=k,uid=v))
                                  for k,v in (("kube-system","cluster"),("lab","project"))]))
            items=[]
            for ref,uid in zip(args[1:-2],["keys","stream","service","a"]):
                kind,name=ref.split("/")
                items.append(dict(kind=kind,metadata=dict(name=name,uid=uid,
                    annotations={failover.pg.OWNER:self.record["operation"]}),
                    spec=dict(template=dict(spec=dict(nodeName="a")))))
            return json.dumps(dict(items=items))
        self.call.side_effect=read
        with patch.object(ev.compute_nodes,"_inventory",return_value=self.inventory) as fetch, \
             patch.object(ev,"live_witness") as witness:
            self.assertEqual(c.guard()["metadata"]["uid"],"a")
            self.assertEqual(fetch.call_count,1)
            self.assertEqual(self.call.call_count,3)
            witness.assert_called_once()
            self.inventory[-1][0]["ready"]=False
            with self.assertRaisesRegex(ValueError,"voter unavailable"):
                c.guard()
            self.assertEqual(fetch.call_count,2)

    def test_pair_replication_never_allows_automatic_takeover(self):
        self.layout["witness"]=None
        with patch.object(ev.compute_nodes,"_inventory",return_value=self.inventory[:2]):
            ev.guard(self.call,self.layout,self.record["operation"],allow_pair=True)
            with self.assertRaisesRegex(ValueError,"independent witness"):
                failover.Controller(self.call,self.record,Mock()).tick()
            with self.assertRaisesRegex(ValueError,"independent witness"):
                ev.guard(self.call,self.layout,self.record["operation"],allow_pair=True,offline="a")
            self.inventory[0][0]["ready"]=False
            with self.assertRaisesRegex(ValueError,"unavailable"):
                ev.guard(self.call,self.layout,self.record["operation"],allow_pair=True)
        with patch.object(ev.compute_nodes,"_inventory",return_value=self.inventory):
            with self.assertRaisesRegex(ValueError,"distinct"):
                ev.guard(self.call,self.layout,self.record["operation"],allow_pair=True)

    def test_pair_witness_upgrade_keeps_original_expansion_and_refuses_replacement(self):
        self.layout.update(witness=None,cluster="cluster",replicationHBA=["rule"])
        self.record.update(installed=True)
        state=self.record["database"]["failover"]
        state.update(anchor=self.a,followers=[self.b])
        root=dict(identity=dict(db=self.a,app=self.a,cluster="cluster",single=True),installed=True,
                  operation=self.record["operation"],evolution=dict(ha=self.record,phase="complete"))
        journal=Mock()
        journal.read.return_value=root
        with patch.object(ev.compute_nodes,"_inventory",return_value=self.inventory), \
             patch.object(ev.v3_sync,"hba",return_value=["rule"]),patch.object(ev.evolution,"resume") as resume:
            args=(self.call,journal,"b","w","mixed")
            self.assertFalse(ev.start(*args,preview=True)["freeze"])
            self.assertIsNone(self.layout["witness"])
            for key,value in (("phase","promote"),("armed",True),("generation",1)):
                with patch.dict(state,{key:value}),self.assertRaises(ValueError):
                    ev.start(*args)
            with patch.dict(self.inventory[1][0],uid="other"),self.assertRaises(ValueError):
                ev.start(*args)
            journal.write.assert_not_called()
            with self.assertRaisesRegex(ValueError,"controller changed"):
                ev.start(*args,registration=Mock(side_effect=ValueError("controller changed")))
            journal.write.assert_not_called()
            self.assertIsNone(self.record["identity"]["witness"])
            def register(record,target):
                self.assertEqual(target["witness"],self.w)
                record["pairedController"]={"uid":"registered"}
            self.assertEqual(ev.start(*args,registration=register)["stage"],"complete")
            self.assertEqual(root["pairedController"],{"uid":"registered"})
            journal.write.assert_called_once_with(root)
            self.assertEqual(self.record["identity"],dict(self.layout,witness=self.w))
            self.assertIs(state,self.record["database"]["failover"])
            resume.assert_not_called()

    def test_live_quorum_and_replaced_witness(self):
        with patch.object(ev.compute_nodes,"_inventory",return_value=self.inventory):
            ev.guard(self.call,self.layout,"a"*32)
            with self.assertRaisesRegex(ValueError,"ownership"):
                ev.guard(self.call,self.layout,"b"*32)
            for key,value in (("ip","10.0.0.9"),("uid","new"),("ready",False)):
                with patch.dict(self.inventory[2][0],{key:value}), self.assertRaises(ValueError):
                    ev.guard(self.call,self.layout,"a"*32,offline="w")
            with patch.dict(self.inventory[2][1]["spec"],taints=[]), self.assertRaises(ValueError):
                ev.guard(self.call,self.layout,"a"*32)
            self.inventory[0][0]["ready"]=False
            ev.guard(self.call,self.layout,"a"*32,offline="a")
            with self.assertRaises(ValueError):
                ev.guard(self.call,self.layout,"a"*32)
            self.call.return_value=b"error"
            with self.assertRaises(ValueError):
                ev.guard(self.call,self.layout,"a"*32,offline="a")

    def test_no_fallback_to_nonprepared_or_legacy_single_writer(self):
        for field in ("starterRole","receiverNames"):
            target=self.layout if field=="starterRole" else self.record["database"]["failover"]
            with patch.dict(target,{field:None}), self.assertRaises(ValueError):
                failover.Controller(self.call,self.record,Mock())

    def test_sole_survivor_blocks_routing_until_reseed(self):
        c=failover.Controller(self.call,self.record,Mock())
        c.s.update(phase="replicate",external=True,nextReceivers=["shop-pg-g1-b"],remaining=[self.a])
        c.owned=lambda ref:dict(spec=dict(clusterIP="10.43.1.1"),metadata=dict(uid="keys"),immutable=True,data={})
        c.replicate()
        self.assertEqual(c.s["phase"],"returning")
        c.offline=True
        c.returning()
        self.assertEqual(c.s["phase"],"returning")
        c.s["phase"]="route"
        with self.assertRaisesRegex(ValueError,"rebuilt"):
            c.route()
        self.call.assert_not_called()
        c.s["phase"]="returning"
        with patch.object(failover.ha,"standby") as seed:
            c.replicate()
            self.assertEqual(seed.call_args.args[2],self.a)
            self.assertIn("application_name=sbi_b",seed.call_args.args[5])
            self.assertTrue(seed.call_args.kwargs["v3"])
        self.assertEqual(c.s["phase"],"finish")

    def test_preview_does_not_mutate_and_cannot_change_existing_voters(self):
        source=dict(db=self.a,app=self.a,cluster="cluster",single=True)
        r=dict(self.record,identity=source,installed=True,keysUID="keys")
        journal=Mock()
        journal.read.return_value=r
        with patch.object(ev.compute_nodes,"_inventory",return_value=self.inventory), \
             patch.object(ev.evolution,"_guard",return_value=({"primary":"shop-pg"},{"stream.pass":b"fake"})), \
             patch.object(ev.v3_sync,"hba",return_value=["rule"]), \
             patch.object(ev.core_pg,"sql",return_value=""), \
             patch.object(ev.evolution,"resume",return_value={"stage":"complete"}) as resume:
            target=ev.start(self.call,journal,"b","w","mixed",preview=True)["target"]
            self.assertNotIn("single",target)
            self.assertNotIn("evolution",r)
            journal.write.assert_not_called()
            r["runtimePostgres"]="supabase/postgres:17.6.1.136"
            r["runtimeApps"]={"phase":"complete","catalog":"original"}
            ev.start(self.call,journal,"b","w","mixed")
            self.assertEqual(r["evolution"]["ha"]["identity"],target)
            for key in ("runtimePostgres","runtimeApps"):
                self.assertEqual(r["evolution"]["ha"][key],r[key])
            self.assertEqual(r["evolution"]["phase"],"backup")
            resume.assert_called_once()
            ev.start(self.call,journal,"b","w","mixed")
            journal.write.assert_called_once()
            with self.assertRaises(ValueError):
                ev.start(self.call,journal,"w","b","mixed")
            with self.assertRaises(ValueError):
                ev.start(self.call,journal,"b","b","mixed")

    def test_reconnect_managed_rest_only_with_exact_affinity(self):
        seats=[self.a,self.b]
        obj=dict(metadata=dict(resourceVersion="1",annotations={"supabase-manager.io/project-placement":json.dumps(seats)}),
                 spec=dict(template=dict(metadata={},spec=dict(nodeName="a"))))
        terms=[dict(matchFields=[dict(key="metadata.name",operator="In",values=[n["name"]])]) for n in seats]
        rest=dict(obj,spec=dict(template=dict(metadata={},spec=dict(affinity=dict(nodeAffinity=dict(
                  requiredDuringSchedulingIgnoredDuringExecution=dict(nodeSelectorTerms=terms)))))))
        c=SimpleNamespace(call=self.call,record=self.record,next="leader",
                          owned=lambda ref:rest if ref.endswith("-rest") else obj)
        with patch.object(ev.compute_nodes,"discover",return_value=seats):
            v3_apps.reconnect(c)
            self.assertEqual(self.call.call_count,4)
            terms.pop()
            with self.assertRaisesRegex(ValueError,"REST"):
                v3_apps.reconnect(c)


if __name__=="__main__":
    unittest.main()
