"""A changed projection is authorized by one complete, previously reviewed pair only."""
import copy
import time
import secrets
import unittest
from unittest.mock import patch
import sys
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace

sys.path.insert(0,str(Path(__file__).resolve().parent))
import worker_ledger as ledger
from installer_host import Stop, digest as d


class PairReceipt(unittest.TestCase):
    def test_preexisting_pair_replays_before_new_election_without_resigning(self):
        import installer_host as host
        with TemporaryDirectory() as tmp,patch.object(ledger,"trusted",side_effect=lambda p,**kw:p):
            files=SimpleNamespace(home=Path(tmp))
            ledger.initialize(files)
            scope=dict(journal="single",revision=2,functions="fn",projection="pool5",assets="single")
            log=ledger.Ledger(files,scope)
            source=dict(metadata=dict(uid="uid"))
            original=log.current
            paired=dict(original,projection="pool3",assets="dual")
            plan=dict(kind="topology",name="pair",head=log.head,scope=log.pin,revision=2,grant="grant",
                      origin="single",source="config",references={"config":ledger.digest(source)})
            proof=dict(configUID="uid",source=ledger.digest(source),target=ledger.digest(paired),
                       grant="grant",writer="a",journal="paired",realtime={})
            log.begin(plan,ledger.approval(log.secret,plan)[0])
            log.prepare(source)
            seal=ledger.digest([plan,original,paired,proof])
            with patch.object(ledger.legacy,"_BGS_PAIR_SEAL",seal):
                with self.assertRaises(host.Stop):
                    log.finish(paired,proof)
                log.append("verified",dict(prepared=ledger.digest(log.saved),after=paired,evidence=proof,at=123))
                old={p:p.read_bytes() for p in log.path.iterdir()}
                log=ledger.Ledger(files,scope)
                review=dict(plan,name="election",origin="paired",head=log.head)
                log.begin(review,ledger.approval(log.secret,review)[0])
                log.prepare(source)
                after=dict(paired,assets="elected")
                log.finish(after,dict(proof,journal="elected",writer="b",target=ledger.digest(after)))
                self.assertEqual(ledger.Ledger(files,scope).current,after)
                self.assertEqual(old,{p:p.read_bytes() for p in old})
            with self.assertRaises(host.Stop):
                ledger.Ledger(files,scope)

    def test_pair_identity_is_not_a_generic_projection_exception(self):
        source=ledger.digest("local source")
        old=dict(revision=2,functions="fn",projection="pool5",assets="single")
        new=dict(old,projection="pool3",assets="paired")
        plan=dict(kind="topology",name="pair",head="previous",scope="scope",
                  revision=2,grant="grant",origin="pre",tenant="tenant",source="config",
                  references={"config":source},controller="term",floor="0/1234")
        evidence=dict(configUID="uid",source=source,target=ledger.digest(new),grant="grant",
                      writer="main",journal="paired",realtime={})
        self.assertFalse(ledger.revision_matches(old,new,plan,evidence))
        with patch.object(ledger.legacy,"_BGS_PAIR_SEAL",ledger.digest([plan,old,new,evidence])):
            self.assertFalse(ledger.revision_matches(old,new,plan,evidence))
            self.assertTrue(ledger.revision_matches(old,new,plan,evidence,replay=True))
            for index,obj in enumerate((old,new,plan,evidence)):
                for field in obj:
                    with self.subTest(index=index,field=field):
                        args=copy.deepcopy([old,new,plan,evidence])
                        args[index][field]="different" if field!="kind" else "placement"
                        if index==1:
                            args[3]["target"]=ledger.digest(args[1])
                        self.assertFalse(ledger.revision_matches(*args,replay=True))
            ordinary=dict(new,projection=old["projection"])
            self.assertTrue(ledger.revision_matches(old,ordinary,plan,
                                                   dict(evidence,target=ledger.digest(ordinary))))


class Restart(unittest.TestCase):
    def setUp(self):
        issued=int(time.time()); self.key=secrets.token_bytes(32)
        old=dict(uid="uid",holder="node/"+'a'*32,term=2,epoch=d("old"))
        new=dict(uid="uid",holder="node/"+'b'*32,term=3,epoch=d("new"))
        def packages(v):return {k:d([v,k]) for k in ('primary','peer')}
        self.state=dict(revision=1,assets=d("pods"),projection=d("bindings"),functions=d("functions"))
        self.plan=dict(kind='topology',name='paired-controller-renewal',origin=d('last'),scope=d('owner'),
            head=d('head'),issued=issued,state=d(self.state),revision=1,grant=d('keep'),writer='node',
            controller=old,packages=packages(1),nextPackages=packages(2),recovery=d('lab'),invariant=d('fixed'),
            floor='0/1A',sourceUID='source',source='code',references={'code':d('code')})
        with patch.object(ledger.time,'time',return_value=issued): token,_=ledger.approval(self.key,self.plan)
        self.entry=dict(at=issued,approved=d(token),review=self.plan,scope=self.plan['scope'],previous=self.plan['head'],before=self.state)
        self.proof=dict(writer='node',controller=new,grant=d('keep'),recovery=d('lab'),invariant=d('fixed'),
            target=d(self.state),realtime={},floor='0/1B',configUID='source',source=d('code'),journal=d('next'),
            packages=packages(2),review=d(self.plan))
    def check(self,entry):
        ledger.legacy.check_restart(ledger.signature,self.key,entry,d('owner'),d('head'),d('last'))
    def test_entry_window(self):
        for delta in (0,1,299,300):self.check(dict(self.entry,at=self.entry['at']+delta))
        for delta in (-1,301):
            with self.assertRaises(Stop):self.check(dict(self.entry,at=self.entry['at']+delta))
    def test_review_pin(self):
        self.check(self.entry)
        for k in ('controller','nextPackages','floor','state','origin','grant','writer','recovery','head','scope'):
            with self.subTest(k=k),self.assertRaises(Stop):self.check(dict(self.entry,review=dict(self.plan,**{k:d('other')})))
    def match(self,evidence):
        return ledger.revision_matches(self.state,copy.deepcopy(self.state),self.plan,evidence,replay=True)
    def test_epoch(self):
        self.assertTrue(self.match(self.proof))
        for k,v in [('term',2),('term',4),('term',True),('holder','peer/'+'e'*32),('uid','other'),('epoch',d('old'))]:
            with self.subTest(k=k):self.assertFalse(self.match(dict(self.proof,controller=dict(self.proof['controller'],**{k:v}))))
    def test_release_scope(self):
        for k,v in [('journal',d('last')),('realtime',{'tenant':'new'}),('source',d('drift')),('configUID','other'),
                    ('grant',d('new')),('floor','0/19'),('packages',self.plan['packages']),('writer','peer'),('invariant',d('new')),('recovery',d('new'))]:
            with self.subTest(k=k):self.assertFalse(self.match(dict(self.proof,**{k:v})))
        self.assertFalse(ledger.revision_matches(self.state,dict(self.state,revision=2),self.plan,self.proof))

    def test_interrupted_restart_cannot_be_reclassified_or_reissued(self):
        import os
        import installer_worker as installer
        import installer_host as host
        import worker_topology as topology
        from unittest.mock import Mock

        with TemporaryDirectory() as tmp, patch.object(ledger,"trusted",side_effect=lambda p,**kw:p):
            files=SimpleNamespace(home=Path(tmp),scope=Path(tmp)/"scope.json")
            ledger.initialize(files)
            scope=dict(self.state,journal=self.plan["origin"],manifest="kit",protocol=2)
            files.scope.write_bytes(host.encode(scope))
            log=ledger.Ledger(files,scope)
            event=dict(action="grant",permissions=["deploy"])
            files.lock=lambda exclusive:os.open(tmp,os.O_RDONLY)
            files.read_scope=lambda pin:scope
            files.access=lambda pin:event
            files.confirmed=lambda pin:dict(active=dict(services={installer.MANAGER:"current"}))
            files.verify_files=Mock()
            plan=dict(self.plan,head=log.head,scope=log.pin,grant=d(event))
            with patch.object(ledger.time,"time",return_value=plan["issued"]):
                token,_=ledger.approval(log.secret,plan)
            entry=dict(self.entry,scope=log.pin,previous=log.head,review=plan,approved=d(token))
            # Only synthetic historical fixtures are written in this temporary directory.
            log.append("intent",entry)
            pending=ledger.Ledger(files,scope,inspect_pending=True)
            with self.assertRaisesRegex(Stop,"cannot be reissued"):
                pending.prepare({})
            saved=dict(intent=d(entry),source=self.proof["source"],uid=self.proof["configUID"])
            log.append("prepared",saved)
            snapshot=lambda:{p.name:p.read_bytes() for p in log.path.iterdir()}
            original=snapshot()
            with patch.object(installer,"trusted",side_effect=lambda p,**kw:p), \
                 patch.object(installer,"manager_peer",return_value=("1",1,"current")), \
                 patch.object(installer,"check_gateway"),patch.object(topology.guard,"project") as project:
                for approval in (None,token):
                    with self.assertRaisesRegex(Stop,"historical topology intent"):
                        installer.reconcile(files,"kit",approval)
                    for action in ledger.TOPOLOGY_ACTIONS:
                        with self.assertRaisesRegex(Stop,"different pending topology approval"):
                            topology.transition(files,scope,event,action,Mock(),approval,True)
                        with self.assertRaisesRegex(Stop,"unverified change"):
                            topology.transition(files,scope,event,action,Mock(),approval,False)
                project.assert_not_called()
            self.assertEqual(snapshot(),original)
            evidence=dict(self.proof,review=d(plan),grant=d(event))
            pending=ledger.Ledger(files,scope,inspect_pending=True)
            with self.assertRaises(Stop):
                pending.finish(log.current,evidence)
            self.assertEqual(snapshot(),original)
            # Model a separately completed historical chain and verify read-only replay.
            log.append("verified",dict(prepared=d(saved),after=log.current,evidence=evidence,at=entry["at"]))
            complete=snapshot()
            for _ in range(2):
                replay=ledger.Ledger(files,scope)
                self.assertEqual((replay.sequence,replay.journal),(1,evidence["journal"]))
                with self.assertRaises(Stop):
                    replay.begin(plan,token)
            self.assertEqual(snapshot(),complete)

    def test_historical_renewals_are_read_only(self):
        self.assertFalse(ledger.revision_matches(self.state,self.state,self.plan,self.proof))
        after=dict(self.state,assets=d("renewed"))
        plan=dict(self.plan,name="renew-compact",prior="previous",members={"a":[1,2,3],"b":[4,5,6]},
                  targets={"realtime":["compact",2]})
        proof=dict(self.proof,review=d(plan),target=d(after),spec="compact",renewed={"a":[7,8,9],"b":[10,11,12]})
        self.assertTrue(ledger.revision_matches(self.state,after,plan,proof,replay=True))
        self.assertFalse(ledger.revision_matches(self.state,after,plan,proof))
        for bad in (dict(spec="other"),dict(renewed=plan["members"]),dict(source="drift"),dict(review="changed")):
            self.assertFalse(ledger.revision_matches(self.state,after,plan,dict(proof,**bad),replay=True))
        with TemporaryDirectory() as tmp,patch.object(ledger,"trusted",side_effect=lambda p,**kw:p):
            files=SimpleNamespace(home=Path(tmp))
            ledger.initialize(files)
            log=ledger.Ledger(files,dict(self.state,journal="origin"))
            for review in (self.plan,plan):
                with self.assertRaisesRegex(Stop,"cannot be reissued"):
                    log.begin(dict(review,head=log.head),"old")
            self.assertEqual(list(log.path.iterdir()),[])


if __name__=="__main__":
    unittest.main()
