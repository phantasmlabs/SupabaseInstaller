"""A changed projection is authorized by one complete, previously reviewed pair only."""
import copy
import unittest
from unittest.mock import patch
import sys
from pathlib import Path

sys.path.insert(0,str(Path(__file__).resolve().parent))
import worker_ledger as ledger


class PairReceipt(unittest.TestCase):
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
        with patch.object(ledger,"_BGS_PAIR_SEAL",ledger.digest([plan,old,new,evidence])):
            self.assertTrue(ledger.revision_matches(old,new,plan,evidence))
            for index,obj in enumerate((old,new,plan,evidence)):
                for field in obj:
                    with self.subTest(index=index,field=field):
                        args=copy.deepcopy([old,new,plan,evidence])
                        args[index][field]="different" if field!="kind" else "placement"
                        if index==1:
                            args[3]["target"]=ledger.digest(args[1])
                        self.assertFalse(ledger.revision_matches(*args))
            ordinary=dict(new,projection=old["projection"])
            self.assertTrue(ledger.revision_matches(old,ordinary,plan,
                                                   dict(evidence,target=ledger.digest(ordinary))))


if __name__=="__main__":
    unittest.main()
