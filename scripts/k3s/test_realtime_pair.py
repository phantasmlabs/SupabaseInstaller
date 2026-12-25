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
