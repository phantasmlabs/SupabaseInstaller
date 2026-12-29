from copy import deepcopy
import json
import unittest
from unittest.mock import Mock,patch

import project_services
import realtime_pair as pair
import v3
import v3_isolation as net


class RealtimeTransitions(unittest.TestCase):
    def setUp(self):
        from test_v3_apps import IndependentApps
        fixture=IndependentApps()
        fixture.setUp()
        fixture.render()
        self.single=fixture.objects["Deployment","shop-realtime"]["spec"]
        a=dict(name="worker",ip="10.1.0.1")
        b=dict(name="peer",ip="10.1.0.2")
        self.r=dict(name="shop",namespace="lab",operation="e"*32,
                    identity=dict(starterRole="mixed",app=a,db=a,replicas=[b],cidr="10.42.1.0/24"))
        self.pins={n:dict(name="pod-"+n,uid=n,container="container-"+n,ip=f"10.42.{i}.4")
                   for i,n in enumerate(("worker","peer"),1)}

    def test_member_lease_can_only_commit_peer_state(self):
        import project_runtime
        lease=Mock(intent={"nonce":"owner"},pair=True)
        data=dict(runtimeMaintenance=lease.intent,evolution=dict(ha=dict(keysUID="original")))
        lease.journal.read.side_effect=lambda:deepcopy(data)
        journal=project_runtime.MemberJournal(lease)
        with self.assertRaises(ValueError):
            journal.write(dict(journal.read(),installed=False))
        lease.journal.write.assert_not_called()
        current=journal.read()
        self.assertNotIn("runtimeMaintenance",current)
        current["evolution"]["ha"]["realtimePair"]=dict(phase="closing")
        journal.write(current)
        lease.journal.write.assert_called_once_with(dict(current,runtimeMaintenance=lease.intent))
        data["runtimeMaintenance"]=dict(nonce="foreign")
        with self.assertRaises(ValueError):
            journal.read()

    def test_versioned_templates_preserve_customer_input(self):
        original=deepcopy(self.single)
        for image in project_services.PAIRS["realtime"]:
            spec=pair.version_of(self.single,image)
            dual=pair.paired_template(self.r,spec)
            pod=dual["template"]["spec"]
            self.assertEqual(dual["replicas"],2)
            self.assertEqual(dual["template"]["metadata"]["annotations"][pair.PAIR],self.r["operation"])
            self.assertEqual(pod["volumes"],original["template"]["spec"]["volumes"])
            self.assertNotIn("nodeName",pod)
            self.assertIn("podAntiAffinity",pod["affinity"])
            self.assertNotIn("PRIVATE KEY",json.dumps(dual))
            self.assertEqual(pod["containers"][0]["image"],image)
        self.assertEqual(self.single,original)
        self.single["template"]["spec"]["containers"][0]["env"].append(dict(name="RELEASE_COOKIE",value="untrusted"))
        with self.assertRaises(ValueError):
            pair.paired_template(self.r,self.single)

    def test_peer_hba_and_policies(self):
        before=("\n".join(v3.client_rules(self.r["identity"]))+"\n").encode()
        after=pair.pin_hba(self.r,before,["10.42.1.3","10.42.2.4"])
        self.assertTrue(after.startswith(before))
        self.assertEqual(after[len(before):],b"hostssl postgres supabase_admin 10.42.2.4/32 scram-sha-256\n")
        with self.assertRaises(ValueError):
            pair.pin_hba(self.r,after,["10.42.1.3","10.42.2.5"])
        plan=net.profile(self.r,"10.1.0.1",("10.1.0.4",9000),review=dict(ingress="host",realtimePeers=True))
        policies=[p for batch in plan.values() for p in batch]
        for p in policies:
            p["metadata"].update(uid=p["metadata"]["name"],resourceVersion="7")
        with patch.object(pair.topology,"_items",return_value=policies):
            self.assertIn("shop-isolate-realtime",pair.guarded_network(None,self.r))
            plan["control"][0]["spec"]["ingress"]=[{}]
            with self.assertRaises(ValueError):
                pair.guarded_network(None,self.r)

    def test_slot_ownership_and_pending_phases(self):
        hosts={p["ip"] for p in self.pins.values()}
        slots=[dict(name=name,plugin=plugin,owner=self.pins["peer"]["ip"],temporary=True,
                    active=True,database="postgres",status="reserved",tls=True,retained=10,lag=1)
               for name,plugin in pair.SLOTS.items()]
        self.assertEqual(pair.logical_slots(slots,hosts,pair=True)["slots"],2)
        for bad in (slots[:1],[slots[0],dict(slots[1],owner="10.42.2.99")],
                    [slots[0],dict(slots[1],tls=False)],slots+[dict(slots[0],name="another_project")]):
            with self.assertRaises(ValueError):
                pair.logical_slots(bad,hosts,pair=True)
        with self.assertRaises(ValueError):
            pair.logical_slots([dict(slots[0],name="foreign")],hosts)
        with self.assertRaises(ValueError):
            pair.check_wal(dict(lag=1,retained=64*1024*1024))
        pair.transition("provisioning","recover")
        pair.transition("maintenance","resume")
        for phase,action in (("unknown","recover"),("paired","recover"),("closing","pair"),("single","resume")):
            with self.assertRaises(ValueError):
                pair.transition(phase,action)

    def test_writer_restart_needs_idle_verified_singleton_and_same_container(self):
        dep=dict(spec=deepcopy(self.single))
        dep["spec"]["template"]["spec"]["nodeName"]="peer"
        pins={"peer":self.pins["peer"]}
        moved={"peer":dict(self.pins["peer"],container="replacement")}
        with patch.object(pair,"identified_pods",return_value=pins) as identities, \
             patch.object(pair,"clients",return_value=1) as clients, \
             patch.object(pair,"slot_sample",return_value=dict(lag=0,retained=0)) as sample:
            with self.assertRaisesRegex(ValueError,"sessions"):
                pair.before_writer_restart(None,self.r,dep)
            sample.assert_not_called()
            clients.return_value=0
            identities.side_effect=[pins,moved]
            with self.assertRaisesRegex(ValueError,"changed"):
                pair.before_writer_restart(None,self.r,dep)
            identities.side_effect=None
            pair.before_writer_restart(None,self.r,dep)
            sample.return_value=dict(lag=1024*1024,retained=0)
            with self.assertRaisesRegex(ValueError,"WAL"):
                pair.before_writer_restart(None,self.r,dep)
            dep["spec"]["replicas"]=2
            with self.assertRaisesRegex(ValueError,"singleton"):
                pair.before_writer_restart(None,self.r,dep)

    def test_demand_start_checks_both_slots_and_never_repeats_an_unknown_rpc(self):
        both=[dict(name=n,plugin=p,owner=self.pins["worker"]["ip"],database="postgres",
                   active=True,temporary=True,tls=True,status="reserved",lag=0,retained=512)
              for n,p in pair.SLOTS.items()]
        call=Mock(return_value=b"[warning] Starting distributed postgres extension\nsbi_cdc_ab:starting\n")
        with patch.object(pair.secrets,"token_hex",return_value="ab"), \
             patch.object(pair,"sql",side_effect=["[]",json.dumps(both),json.dumps(both)]):
            pair.start_cdc(call,self.r,self.pins)
        call.assert_called_once()
        with patch.object(pair,"sql",return_value=json.dumps(both)):
            pair.start_cdc(call,self.r,self.pins)
        for change in (dict(owner="10.42.2.99"),dict(tls=False),dict(lag=1048576)):
            with patch.object(pair,"sql",return_value=json.dumps([dict(both[0],**change)])), self.assertRaises(ValueError):
                pair.start_cdc(call,self.r,self.pins)
        call.assert_called_once()
        call.reset_mock()
        call.side_effect=TimeoutError()
        with patch.object(pair,"sql",return_value="[]"), self.assertRaises(TimeoutError):
            pair.start_cdc(call,self.r,self.pins)
        call.assert_called_once()

    def test_recover_only_the_same_pod_at_the_closed_gate(self):
        state=dict(dual=dict(replicas=2),members=self.pins)
        current=deepcopy(self.pins)
        current["worker"]["container"]="restarted"
        call=Mock(return_value=b"gated")
        with patch.object(pair,"sql",return_value="[]"):
            pair.safe_to_stop(call,self.r,dict(spec=state["dual"]),current,state,"recover")
            call.return_value=b"started"
            with self.assertRaises(ValueError):
                pair.safe_to_stop(call,self.r,dict(spec=state["dual"]),current,state,"recover")
            call.return_value=b"gated"
            current["worker"]["uid"]="new"
            with self.assertRaises(ValueError):
                pair.safe_to_stop(call,self.r,dict(spec=state["dual"]),current,state,"recover")

    def test_drain_is_an_atomic_compare_and_swap(self):
        m=dict(name="shop-realtime",uid="svc",resourceVersion="31")
        current=dict(metadata=m,spec={"selector":{"sbi-v3-app":"shop-realtime"}})
        desired={"selector":{**current["spec"]["selector"],pair.DRAIN:self.r["operation"]}}
        def update(*args,body):
            changes=json.loads(body)
            self.assertEqual([p["path"] for p in changes if p["op"]=="test"],
                ["/metadata/uid","/metadata/resourceVersion","/metadata/annotations/"+pair.v3_dual.OWNER.replace("/","~1"),"/spec"])
            self.assertEqual(changes[-2]["value"],current["spec"])
            return json.dumps(dict(metadata=m,spec=changes[-1]["value"]))
        self.assertEqual(pair.change(update,self.r,"service",current,desired)["spec"],desired)

    def test_repair_requires_missing_old_peer_closed_replacement_and_no_clients(self):
        members=deepcopy(self.pins)
        current=deepcopy(members)
        current["peer"].update(name="new-peer",uid="new-uid",container="new-id",ip="10.42.2.7")
        state=dict(members=members)
        pair.transition("paired","repair")
        pair.transition("paired","renew")
        with patch.object(pair,"sql",return_value="t") as sql, \
             patch.object(pair,"slot_sample",return_value=dict(retained=7,lag=1)) as slots:
            def repair(*responses):
                call=Mock(side_effect=responses)
                return pair.replacement(call,self.r,current,state)
            self.assertEqual(repair(b"",b"gated",b"0"),{"worker":members["worker"]})
            self.assertEqual(slots.call_args.args[2:],({"worker":members["worker"]},True))
            for bad in ((b"old-alive",),(b"",b"started"),(b"",b"gated",b"1")):
                with self.assertRaises(ValueError):
                    repair(*bad)
            sql.return_value="f"
            with self.assertRaisesRegex(ValueError,"still connected"):
                repair(b"",b"gated")
            sql.return_value="t"
            current["peer"]=dict(members["peer"],container="restarted")
            self.assertEqual(repair(b"gated",b"0"),{"worker":members["worker"]})
            current["peer"]["ip"]="10.42.2.99"
            with self.assertRaises(ValueError):
                repair()

    def test_release_parks_route_and_rejects_member_drift_before_any_write(self):
        bridge=pair.RuntimePair.__new__(pair.RuntimePair)
        bridge.single=self.single
        bridge.call=Mock()
        bridge.cluster="east"
        original=dict(evolution=dict(phase="complete",ha=self.r))
        bridge.source=pair.digest(original)
        bridge.pin="review"
        receipt={"name":"runtime-1"}
        root=dict(original,runtimeBackups=[receipt])
        journal=Mock()
        journal.read.return_value=root
        with patch.object(bridge,"review",return_value=("approval","changed")) as review, \
             patch.object(pair,"execute") as execute, patch.object(pair,"operation",return_value=self.r), \
             patch.object(pair,"owned",return_value={"spec":self.single}),patch.object(pair,"maintenance"):
            with self.assertRaisesRegex(ValueError,"peers changed"):
                bridge.park(journal,root,receipt)
            review.return_value=("approval","review")
            root["unrelated"]="changed"
            with self.assertRaisesRegex(ValueError,"project changed"):
                bridge.park(journal,root,receipt)
            execute.assert_not_called()
            del root["unrelated"]
            execute.return_value=dict(phase="maintenance",parked=True)
            bridge.park(journal,root,receipt)
            execute.assert_called_once_with(bridge.call,journal,"east","maintenance","approval",park=True)
            with self.assertRaisesRegex(ValueError,"backup changed"):
                bridge.park(journal,root,{"name":"other"})

    def test_closed_maintenance_never_routes_traffic_until_resume(self):
        import base64
        dep=dict(metadata=dict(uid="deploy"),spec=self.single)
        before=b"original-rules"
        state=dict(phase="maintenance",parked=True,single=self.single,route=dict(selector={"app":"realtime"}),
                   closed=dict(selector={"app":"realtime",pair.DRAIN:"hold"}),before=base64.b64encode(before).decode(),
                   proof=dict(identity="id",primary="primary",uid="deploy",serviceUID="route"))
        self.r.update(realtimePair=state,database=dict(failover=dict(uid="primary")))
        svc=dict(metadata=dict(uid="route"),spec=state["closed"])
        with patch.object(pair.v3_recovery,"bind",return_value="id"),patch.object(pair,"hba",return_value=before), \
             patch.object(pair,"owned",return_value=svc),patch.object(pair,"endpoints",return_value=True) as check:
            pair.maintenance(None,self.r,dep)
            check.return_value=False
            with self.assertRaisesRegex(ValueError,"still has endpoints"):
                pair.maintenance(None,self.r,dep)
            svc["spec"]=state["route"]
            with self.assertRaisesRegex(ValueError,"service changed"):
                pair.maintenance(None,self.r,dep)

    def test_no_registration_during_election_or_on_an_unknown_host(self):
        state=dict(phase="watch",primary="shop-pg",generation=0)
        self.r["database"]=dict(failover=state)
        pair.supported(self.r)
        for change in (dict(armed={"floor":"0/1"}),dict(generation=1),dict(phase="fence"),dict(failures=1)):
            with self.assertRaises(ValueError):
                pair.supported(dict(self.r,database=dict(failover=dict(state,**change))))
        for change in (dict(witness={"name":"w"}),dict(replicas=[]),dict(readers=[{}])):
            with self.assertRaises(ValueError):
                pair.supported(dict(self.r,identity=dict(self.r["identity"],**change)))
