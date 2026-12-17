import json
import unittest
from unittest.mock import patch

import v3_backup as b


class TestBackup(unittest.TestCase):
    def setUp(self):
        state=dict(primary="shop-pg",anchor=dict(name="db"),uid="uid",generation=2,path="/host/store")
        self.record=dict(operation="operation",database=dict(failover=state,
                         replication=dict(identity=dict(system="77"))))
        self.meta=dict(uid="uid",annotations={b.elastic_pg.OWNER:"operation"})
        self.wal={"Timeline":4,"Start-LSN":"1/F","End-LSN":"2/1"}
        self.commands=[]
        sql=patch("core_pg.sql",return_value="77|00000004|2/1")
        self.sql=sql.start()
        self.addCleanup(sql.stop)

    def call(self,*args,**opts):
        if args[0]=="get":
            pod=dict(nodeName="db",volumes=[dict(name="data",hostPath=dict(path="/host/store"))])
            return json.dumps(dict(metadata=self.meta,spec=dict(template=dict(spec=pod))))
        self.commands.append(args)
        return (json.dumps(self.wal)+"\n"+"a"*64+"\n").encode()

    def test_verified(self):
        result=b.backup(self.call,self.record,"move-1")
        self.assertEqual(result["path"],"/host/store/backups/g2-move-1")
        self.assertEqual(result["endLSN"],"2/1")
        self.assertIn("pg_verifybackup --exit-on-error",b.SNAPSHOT)
        self.assertIn("-X stream",b.SNAPSHOT)
        self.assertNotIn("--no-parse-wal",b.SNAPSHOT)

    def test_invalid(self):
        for key,value in (("Timeline",3),("End-LSN","2/2"),("Start-LSN","2/1"),("End-LSN","1/100000000")):
            with self.subTest(key=key,value=value), patch.dict(self.wal,{key:value}),self.assertRaises(ValueError):
                b.backup(self.call,self.record,"move")

    def test_replaced_or_unsafe(self):
        for ref in ("../dir","",".","a/b","x\n"):
            with self.assertRaises(ValueError):
                b.backup(self.call,self.record,ref)
        self.sql.return_value=""
        with self.assertRaises(ValueError):
            b.backup(self.call,self.record,"move")
        self.meta["uid"]="new"
        self.sql.reset_mock()
        with self.assertRaises(ValueError):
            b.backup(self.call,self.record,"move")
        self.sql.assert_not_called()
        self.assertFalse(self.commands)
