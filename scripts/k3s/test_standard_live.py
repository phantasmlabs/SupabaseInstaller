import hashlib
import json
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import standard_live as live


class Probe(unittest.TestCase):
    def test_no_purchase_fails_closed(self):
        cfg=dict(cluster='x')
        expected=dict(name='app',namespace='lab',identity=dict(cluster='x'))
        ledger=dict(name='app',namespace='lab',pending=None,paused=True,
                    identity=hashlib.sha256(json.dumps(cfg).encode()).hexdigest())
        live.no_purchase(cfg,ledger,expected)
        live.no_purchase(cfg,dict(ledger,paused=False,purchases=False),expected)
        for changed in [dict(paused=1),dict(name='other'),dict(pending={}),dict(identity='wrong')]:
            with self.assertRaises(ValueError):
                live.no_purchase(cfg,dict(ledger,**changed),expected)

    def test_engine_absence_requires_both_units_missing(self):
        with patch.object(live.subprocess,'run',return_value=SimpleNamespace(
                returncode=0,stdout='LoadState=loaded\nActiveState=inactive\n')),self.assertRaises(ValueError):
            live.no_controller()

    def test_pg_is_pinned_and_read_only(self):
        project=dict(name='shop',namespace='lab',operation='op',identity=dict(cluster='uid'))
        layout=dict(starterRole='mixed',cluster='uid',namespaceUID='ns')
        writer=dict(phase='watch',armed=True,primary='shop-pg',uid='w')
        project.update(evolution=dict(phase='complete',ha=dict(identity=layout,operation='op',
                                                               database=dict(failover=writer))))
        def call(command,ref,*args):
            self.assertEqual(command,'get')
            uid={'namespace/kube-system':'uid','namespace/lab':'ns','deployment/shop-pg':'w'}[ref]
            return json.dumps(dict(metadata=dict(uid=uid,annotations={live.standard_entry.OWNER:'op'})))
        args=SimpleNamespace(state='s',kubeconfig='/k',policy=None,ess=None,without_controller=True)
        with patch.object(live,'no_controller'), patch.object(live.checkpoint,'snapshot',return_value=project), \
             patch.object(live.release,'kubectl',return_value=call),patch.object(live.starter_evolve,'guard'), \
             patch.object(live.starter_evolve,'live_witness'), patch.object(live.standard_entry,'status',return_value={'phase':'ready'}), \
             patch.object(live.core_pg,'sql') as sql:
            status=dict(dict.fromkeys(live.PG,0),writer=True,safe=True,copies=1)
            sql.return_value=json.dumps(status)
            self.assertEqual(live.database(args,True)['lag_bytes'],0)
            self.assertIn('BEGIN READ ONLY',sql.call_args.args[-1])
            sql.return_value=json.dumps(dict(status,copies=0))
            with self.assertRaises(ValueError):
                live.database(args,False)

    def test_edge_no_authentication_or_payload_capture(self):
        with patch.object(live.http.client,'HTTPSConnection') as conn:
            reply=conn.return_value.getresponse.return_value
            reply.status=401
            reply.getheader.return_value='a'
            self.assertTrue(live.edge('shop.test')['ok'])
            conn.return_value.request.assert_called_once_with('GET','/rest/v1/')
            reply.status=200
            self.assertFalse(live.edge('shop.test')['ok'])
            reply.read.assert_not_called()

    def test_report_alignment(self):
        with tempfile.TemporaryDirectory() as root:
            files=SimpleNamespace(**{k:Path(root)/k for k in ('a','b','c','edge','pg','client')})
            for name in ('a','b','c','pg','edge'):
                row=dict.fromkeys(live.PG if name=='pg' else live.HOST,5)
                data=[dict(row,time=i,role=name,ok=True,ms=2) for i in range(0,602,2)]
                getattr(files,name).write_text(''.join(json.dumps(r)+'\n' for r in data))
            windows=[dict(kind='window',elapsed=10,start=i*10,concurrency=16,
                          ops=[5,3,2],failed_ops=[0,0,0]) for i in range(60)]
            total=dict(windows[-1],start=0,elapsed=600,kind='total',orders=120,ops=[300,180,120],
                       qps=1,p95=100,p99=150,windows=60,stop_reason=None)
            def send():
                files.client.write_text(''.join(json.dumps(r)+'\n' for r in [dict(kind='warmup'),*windows,total]))
            send()
            self.assertEqual(live.report(files)['orders'],120)
            windows[1]['start']=0
            send()
            with self.assertRaises(ValueError):
                live.report(files)
            windows[1]['start']=10
            send()
            files.b.write_text('')
            with self.assertRaises(ValueError):
                live.report(files)
