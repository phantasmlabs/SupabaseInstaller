import copy
import hashlib
import json
import shutil
import subprocess
import unittest
from unittest.mock import Mock

import v3_capacity as load


class Capacity(unittest.TestCase):
    def test_deny_non_lab(self):
        call=Mock()
        with self.assertRaises(ValueError):
            load.run(call,dict(name="real",namespace="prod"))
        call.assert_not_called()

    def test_never_replace_project_schema(self):
        self.assertNotIn("TRUNCATE",load.SEED)
        self.assertNotIn("OR REPLACE",load.SEED)
        self.assertIn("ENABLE ROW LEVEL SECURITY",load.SEED)
        self.assertIn("RETURNING price INTO STRICT",load.SEED)

    @unittest.skipUnless(shutil.which("node"),"node unavailable")
    def test_real_client_request_mix_and_digest(self):
        stub=r"""
const receipts=[]
global.fetch=async(url,options)=>{
 const token=options.headers.authorization.split('.')[1]
 const customer=JSON.parse(Buffer.from(token,'base64url')).sub
 const count=(n,item)=>Array.from({length:n},()=>item)
 if(options.method==='POST'){
   const {sku,oid}=JSON.parse(options.body)
   receipts.push(oid+':'+customer+':'+sku+':'+(100+sku%9900))
   return {ok:true,json:async()=>oid}
 }
 const rows=url.includes('p5_products')?
   count(12,{category:Number(new URL(url).searchParams.get('category').slice(3))}):
   count(10,{customer})
 return {ok:true,json:async()=>rows}
}
process.on('beforeExit',()=>console.log(JSON.stringify(receipts)))
"""
        lines=subprocess.check_output([shutil.which("node"),"-e",stub+load.CLIENT,"127.0.0.1"],
                env={"AUTH_JWT_SECRET":"test-only"},text=True).splitlines()
        result,receipts=map(json.loads,lines)
        self.assertEqual(len(receipts),624)
        self.assertEqual(len(set(receipts)),624)
        self.assertEqual([(row["catalog"],row["history"],row["orders"]) for row in result["stages"]],
                         [(120,72,48),(480,288,192),(960,576,384)])
        audit=dict(digest=hashlib.sha256(",".join(sorted(receipts)).encode()).hexdigest(),
                   orders=624,history=100000,inventory=True)
        self.assertEqual(load.check(result,audit)["verified_orders"],624)
        for bad in (dict(digest="bad"),dict(history=1),dict(orders=623),dict(inventory=False)):
            with self.assertRaises(ValueError):
                load.check(result,dict(audit,**bad))
        broken=copy.deepcopy(result)
        broken["stages"][0]["failed"]=1
        with self.assertRaises(ValueError):
            load.check(broken,audit)
