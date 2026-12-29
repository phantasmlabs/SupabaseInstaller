import unittest
from unittest.mock import patch

import elastic_pg
import installer_host
import mixed_topology as topology
import worker_topology as bridge


class Election(unittest.TestCase):
    def setUp(self):
        a,b,w=[dict(name=k,uid=k,ip="10.0.0."+str(i)) for i,k in enumerate("abw",1)]
        owner="a"*32
        primary="shop-pg-x1234567890-b"
        next_ref="shop-pg-g1-b"
        path=str(elastic_pg.ROOT/owner/primary)
        self.s=dict(phase="watch",generation=1,primary=primary,winner=primary,selector={"sbi-writer":primary},
                    anchor=b,leader=b,followers=[a],remaining=[a],uid="promoted",path=path,newPath=path,
                    serviceUID="service",fenceUID="fence",receiverNames=[next_ref],nextReceivers=[next_ref],
                    armed=dict(system="42",uids={next_ref:"new"},started={next_ref:"now"},floor="0/22",timeline=2),
                    flush="0/20",failures=0)
        self.r=dict(name="shop",operation=owner,identity=dict(db=a,app=a,replicas=[b],witness=w,starterRole="mixed",
                    cidr="10.42.0.0/24",replicationHBA=["hostssl replication sbi_stream 10.42.1.0/24 scram-sha-256"]),
                    expansion=dict(refs=[primary],uids={primary:"promoted"}),
                    database=dict(replication=dict(synchronous=True,identity=dict(system="42",starter=True,
                        deployment="original",service="service",cores=[b])),failover=self.s),
                    realtimePair=dict(phase="paired",before="old",rules="new",proof=dict(primary="promoted"),
                                      members={"a":"first","b":"second"}))
        self.root=dict(evolution=dict(phase="complete",ha=self.r))
        self.proof=dict(primary="original",winner="promoted",fence="fence")
        self.plan=dict(name="election",generation=0,writer="original",candidate="promoted",timeline=1,
                       floor="0/18",invariant=bridge.invariant(self.root,"election"))

    def call(self,*args):
        self.assertEqual(args,("get","configmap/shop-pg-g1-election","-o","json"))
        return installer_host.encode(dict(metadata=dict(annotations={elastic_pg.OWNER:self.r["operation"]}),
                                          immutable=True,data=self.proof))

    def verify(self):
        bridge.verify_term(self.plan,self.call,self.root,self.r)

    def test_election_fence_and_wal(self):
        self.verify()
        for key,value in (("uid","other"),("primary","other"),("generation",2),("fenceUID","other"),
                          ("anchor",self.r["identity"]["db"]),("flush","0/17"),("flush","0/25")):
            with self.subTest(key=key),patch.dict(self.s,{key:value}),self.assertRaises((ValueError,installer_host.Stop)):
                self.verify()
        for key,value in (("timeline",1),("floor","0/10"),("system","99"),("uids",{})):
            with self.subTest(key=key),patch.dict(self.s["armed"],{key:value}),self.assertRaises((ValueError,installer_host.Stop)):
                self.verify()
        with patch.dict(self.r["realtimePair"]["members"],b="foreign"),self.assertRaises(installer_host.Stop):
            self.verify()
        with patch.dict(self.proof,primary="foreign"),self.assertRaises(ValueError):
            self.verify()

    def test_hba_follows_receiver_without_expanding_realtime(self):
        from realtime_pair import pin_hba
        a,b=topology.seats(self.r)
        ips=["10.42.0.2","10.42.1.7"]
        old=pin_hba(self.r,topology.baseline(self.r,a),ips)
        current=pin_hba(self.r,topology.baseline(self.r,b),ips)
        self.assertEqual(old.replace(b"sbi_stream 10.42.1.",b"sbi_stream 10.42.0."),current)
        self.assertIn(b"supabase_admin 10.42.1.7/32 scram-sha-256",current)
        self.assertNotIn(b"supabase_admin 10.42.1.0/24",current)
        with self.assertRaises(ValueError):
            topology.baseline(self.r,dict(b,uid="other"))

    def test_realtime_rpc_targets_both_members_and_fails_on_inconsistent_defaults(self):
        import worker_services as services
        seat=dict(members={name:dict(name=name) for name in ("a","b")})
        calls=[]
        def call(*args,**kwargs):
            calls.append(args[1])
            return b"tenant:100:100" if args[1]=="pod/a" else b"tenant:100:150"
        with self.assertRaises(installer_host.Stop):
            services.cache(call,seat,dict(id="tenant",value="100"),invalidate=True)
        self.assertEqual(calls,["pod/a","pod/b"])
