import json
from unittest import TestCase, mock

import v3_audit as audit


class Audit(TestCase):
    def setUp(self):
        self.before = dict(system="123",timeline=1,parent=None,flush="0/FF",
                           tables={"18000":dict(rows=3,digest="a"*64)})
        self.after = dict(self.before,timeline=3,parent=[1,"0/100"],flush="0/110")

    def test_ancestry(self):
        self.assertTrue(audit.verify(self.before,self.after))
        for patch in [dict(system="456"),dict(parent=[2,"0/100"]),dict(parent=[1,"0/FE"]),
                      dict(flush="0/FF"),dict(parent=None),dict(timeline=1),dict(flush="bad")]:
            with self.assertRaises(ValueError):
                audit.verify(self.before,dict(self.after,**patch))

    def test_schema_rows_content(self):
        for table in [{}, {"18000":dict(rows=3,digest="b"*64)},
                      {"18000":dict(rows=2,digest="a"*64)}, {"18000":dict(rows=2,digest="bad")}]:
            with self.assertRaises(ValueError):
                audit.verify(self.before,dict(self.after,tables=table))

    def test_snapshot(self):
        record = {"database":{"replication":{"identity":{"system":"123"}}}}
        call = mock.Mock(return_value=json.dumps(dict(self.after,timeline="00000003",
                       history="1\t0/100\tpromotion\n")).encode())
        self.assertEqual(audit.snapshot(call,record,"shop-pg"),self.after)
        query = call.call_args.kwargs["body"].decode()
        self.assertIn("REPEATABLE READ READ ONLY",query)
        self.assertIn("FROM ONLY %I.%I",query)
        self.assertIn("row_security = off",query)
        record["database"]["replication"]["identity"]["system"]="456"
        with self.assertRaises(ValueError):
            audit.snapshot(call,record,"shop-pg")
