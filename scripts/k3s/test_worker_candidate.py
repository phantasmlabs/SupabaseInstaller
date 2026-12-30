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
