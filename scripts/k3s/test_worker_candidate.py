"""The maintenance receipt must never substitute for a deployment or an election."""
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch
import copy
import sys
import tempfile
import unittest

sys.path.insert(0,str(Path(__file__).resolve().parent))
import installer_host as host
import worker_ledger as ledger


class Candidate(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.files=SimpleNamespace(home=Path(tmp.name))
        ledger.initialize(self.files)
        self.scope=dict(journal="a"*64,revision=2,functions="f"*64,assets="e"*64,projection="b"*64)
        trust=patch.object(ledger,"trusted",side_effect=lambda p,**kw:p)
        trust.start()
        self.addCleanup(trust.stop)
        self.log=ledger.Ledger(self.files,self.scope)
        self.source=dict(metadata=dict(uid="fn"))
        old=dict(term=1,uid="ctr",holder="a/"+"a"*32,epoch="5"*64)
        new=dict(term=2,uid="ctr",holder="a/"+"b"*32,epoch="6"*64)
        self.plan=dict(kind="topology",name="candidate-upgrade",revision=2,scope=self.log.pin,
                       head=self.log.head,origin=self.log.journal,controller=old,writer="a",
                       candidate="1"*64,legacy="2"*64,invariant="3"*64,floor="1/FF",previousStart=1000000,
                       state=host.digest(self.log.current),grant="4"*64,recovery="7"*64,
                       source="fn",references={"fn":host.digest(self.source)},issued=1000000000)
        self.proof=dict(journal="c"*64,controller=new,writer="a",candidate="1"*64,invariant="3"*64,
                        floor="2/00",started=2000000,target=self.plan["state"],grant="4"*64,
                        recovery="7"*64,source=host.digest(self.source),configUID="fn",realtime={})

    def test_restart_after_intent_then_after_prepare(self):
        with patch.object(ledger.time,"time",return_value=self.plan["issued"]):
            token,_=ledger.approval(self.log.secret,self.plan)
            self.log.begin(self.plan,token)
        with self.assertRaises(host.Stop):
            ledger.Ledger(self.files,self.scope)
        ledger.Ledger(self.files,self.scope,inspect_pending=True).prepare(self.source)
        log=ledger.Ledger(self.files,self.scope,inspect_pending=True)
        log.finish(log.current,self.proof)
        confirmed=ledger.Ledger(self.files,self.scope)
        self.assertEqual(confirmed.current,self.log.current)
        self.assertEqual(confirmed.journal,self.proof["journal"])
        self.assertEqual(confirmed.sequence,1)
        self.assertNotEqual(confirmed.head,self.log.head)
        with self.assertRaises(host.Stop):
            confirmed.begin(self.plan,token)

    def return_fixture(self):
        self.scope["protocol"]=2
        previous=host.digest(self.scope)
        self.scope["handoffs"]=[dict(sequence=0,head=previous,scope=previous,state=self.log.current)]
        self.log=ledger.Ledger(self.files,self.scope)
        original=dict(primary="writer",standby="standby",identity="project",volumes="data",
                      system="db",timeline=1,primaryUnit="a",peerPackage="b",sourceUID="fn")
        self.plan.update(predecessor=previous,head=self.log.pin,scope=self.log.pin,rollback=original)
        self.proof.update(rollback=copy.deepcopy(original),candidate=self.plan["legacy"])
        fields={k:v for k,v in self.plan.items() if k not in ("issued","scope","head","kind","name","revision","floor")}
        with self.assertRaises(host.Stop):
            self.return_begin()
        seal=patch.object(ledger,"_BGS_RETURN",host.digest(fields))
        seal.start()
        self.addCleanup(seal.stop)

    def return_begin(self):
        with patch.object(ledger.time,"time",return_value=self.plan["issued"]):
            token,_=ledger.approval(self.log.secret,self.plan)
            self.log.begin(self.plan,token)
        self.log.prepare(self.source)

    def test_return_only_to_reviewed_program_and_storage(self):
        self.return_fixture()
        for k in self.plan["rollback"]:
            prior=self.plan["rollback"][k]
            self.plan["rollback"][k]="other"
            with self.assertRaises(host.Stop):
                self.return_begin()
            self.plan["rollback"][k]=prior
        self.return_begin()
        for k in self.proof["rollback"]:
            other=copy.deepcopy(self.proof)
            other["rollback"][k]="different"
            with self.assertRaises(host.Stop):
                self.log.finish(self.log.current,other)
        self.log.finish(self.log.current,self.proof)
        self.assertEqual(ledger.active(self.files,self.scope)["journal"],self.proof["journal"])

    def test_return_without_primary_restart_requires_same_journal_and_start(self):
        self.return_fixture()
        self.return_begin()
        self.proof["controller"]=self.plan["controller"]
        with self.assertRaises(host.Stop):
            self.log.finish(self.log.current,self.proof)
        self.proof["journal"]=self.plan["origin"]
        with self.assertRaises(host.Stop):
            self.log.finish(self.log.current,self.proof)
        self.proof["started"]=self.plan["previousStart"]
        self.log.finish(self.log.current,self.proof)
        self.assertEqual(ledger.Ledger(self.files,self.scope).sequence,1)

    def test_return_second_term_needs_independent_signed_step(self):
        self.return_fixture()
        self.return_begin()
        log=ledger.Ledger(self.files,self.scope,inspect_pending=True)
        mid={k:self.proof[k] for k in ("controller","invariant","writer","floor","candidate")}
        self.proof["controller"]=dict(mid["controller"],term=3,holder="a/"+"c"*32,epoch="7"*64)
        with self.assertRaises(host.Stop):
            log.finish(log.current,self.proof)
        def sign(step):
            return dict(record=step,mac=ledger.signature(log.secret,b"worker-bgs-return-v1",
                       [host.digest(log.pending),host.digest(log.saved),step]))
        for step in (dict(mid,writer="b"),dict(mid,floor="0/1"),dict(mid,candidate="other"),
                     dict(mid,controller=dict(mid["controller"],term=3))):
            with self.assertRaises(host.Stop):
                log.finish(log.current,dict(self.proof,intermediate=sign(step)))
        with self.assertRaises(host.Stop):
            log.finish(log.current,dict(self.proof,intermediate=dict(sign(mid),mac="0"*64)))
        with self.assertRaises(host.Stop):
            ledger.active(self.files,self.scope)
        log.finish(log.current,dict(self.proof,intermediate=sign(mid)))
        self.assertEqual(ledger.active(self.files,self.scope)["journal"],self.proof["journal"])

    def test_reject_drift(self):
        current=self.log.current
        for key,value in dict(journal=self.log.journal,writer="b",candidate="0"*64,invariant="8"*64,
                              floor="1/FE",started=1000000,target="9"*64,grant="0"*64,recovery="1"*64,
                              source="unexpected",realtime={"seed":1}).items():
            with self.subTest(key=key):
                self.assertFalse(ledger.revision_matches(current,current,self.plan,dict(self.proof,**{key:value})))
        for key,value in dict(uid="new",term=3,holder="b/"+"a"*32,epoch="5"*64).items():
            proof=copy.deepcopy(self.proof)
            proof["controller"][key]=value
            with self.subTest(key=key):
                self.assertFalse(ledger.revision_matches(current,current,self.plan,proof))
        for key in ledger.PINS:
            self.assertFalse(ledger.revision_matches(current,dict(current,**{key:None}),self.plan,self.proof))

    def test_reject_unapproved_or_expired_intent(self):
        issued=self.plan["issued"]
        with patch.object(ledger.time,"time",return_value=issued):
            token,_=ledger.approval(self.log.secret,self.plan)
        for at,proof in ((issued+301,token),(issued-1,token),(issued,"wrong")):
            with patch.object(ledger.time,"time",return_value=at),self.assertRaises(host.Stop):
                ledger.Ledger(self.files,self.scope).begin(self.plan,proof)
        self.assertFalse(list(self.log.path.iterdir()))

    def test_signed_but_unrelated_intent_must_not_block_worker(self):
        with patch.object(ledger.time,"time",return_value=self.plan["issued"]):
            for change in (dict(origin="0"*64),dict(role="realtime"),dict(revision=3),dict(source="other")):
                plan=dict(self.plan,**change)
                token,_=ledger.approval(self.log.secret,plan)
                with self.subTest(change=change),self.assertRaises(host.Stop):
                    self.log.begin(plan,token)
                self.assertIsNone(self.log.pending)
            token,_=ledger.approval(self.log.secret,self.plan)
            self.log.realtime={"seed":"existing"}
            with self.assertRaises(host.Stop):
                self.log.begin(self.plan,token)
        self.assertFalse(list(self.log.path.iterdir()))

    def test_bind_prepared_source_and_replayed_uid(self):
        with patch.object(ledger.time,"time",return_value=self.plan["issued"]):
            token,_=ledger.approval(self.log.secret,self.plan)
            self.log.begin(self.plan,token)
        with self.assertRaises(host.Stop):
            self.log.prepare(dict(metadata=dict(uid="different")))
        with self.assertRaises(host.Stop):
            self.log.prepare(self.source,tenant=dict(seed="unexpected"))
        self.assertIsNone(self.log.saved)
        self.log.prepare(self.source)
        record=dict(prepared=host.digest(self.log.saved),after=self.log.current,
                    evidence=dict(self.proof,configUID="other"),at=self.plan["issued"]+30)
        self.log.append("verified",record)
        with self.assertRaises(host.Stop):
            ledger.Ledger(self.files,self.scope)
