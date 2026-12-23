import hashlib
import json
import unittest
from system_clock import manifests
from system_database import render
from system_edge import dispatcher, REQUIRED
import standard_gateway


class Shared(unittest.TestCase):
    def test_private_clock(self):
        policy,dep=manifests('lab','shop-sys-bgsgs','a'*32,'10.43.0.12','shop-sys-bgsgs-key-v1')
        pod=dep['spec']['template']['spec']
        self.assertEqual(dep['spec']['replicas'],2)
        self.assertFalse(pod['automountServiceAccountToken'])
        self.assertEqual(policy['spec']['ingress'][0]['from'][0]['podSelector']['matchLabels'],
                         dep['spec']['selector']['matchLabels'])
        self.assertEqual(pod['containers'][0]['env'][0]['valueFrom']['secretKeyRef']['key'],'BGSGS_CLOCK_TOKEN')
        self.assertNotIn('DATABASE_URL',json.dumps(dep))
        self.assertNotIn('SERVICE_ROLE',json.dumps(dep))
        for ip in ('127.0.0.1','8.8.8.8','169.254.169.254'):
            with self.assertRaises(ValueError):
                manifests('lab','shop','a'*32,ip,'key')

    def test_gateway(self):
        addresses={key:'10.0.0.1:'+str(port) for key,port in standard_gateway.ROUTES.items()}
        addresses['system-bgsgs']='10.0.0.2:9000'
        config=standard_gateway.configuration('example.test','b',[],addresses).decode()
        for slug in ['poll','reset','match']:
            self.assertIn('/functions/v1/bgsgs/v1/internal/'+slug+' { return 404; }',config)
        self.assertIn('proxy_set_header X-BGSGS-Clock "";',config)
        self.assertIn('if ($request_method != POST) { return 405; }',config)
        main=dispatcher(REQUIRED|{'BGSGS_CLOCK_TOKEN'},'abc')
        self.assertIn('req.headers.get("x-bgsgs-clock")!==key',main)
        self.assertIn('const ready = path==="/ready" && req.method==="GET"',main)
        self.assertIn('if(!startup && !ready && !clock && !await authorized(req))',main)
        self.assertIn('proxy_connect_timeout 1s;',config)

    def test_pinned_database(self):
        sql=b'begin;\nselect 1;\ncommit;\n'
        args=('migrate',sql,hashlib.sha256(sql).hexdigest(),'1234567890123456789','postgres')
        self.assertTrue(render(*args).endswith('rollback;\n'))
        self.assertTrue(render(*args,True).endswith('commit;\n'))
        self.assertLess(render(*args).index('pg_control_system'),render(*args).index('select 1;'))
        with self.assertRaises(ValueError):
            render(*args[:-1],"wrong'")
        with self.assertRaises(ValueError):
            render('migrate',sql+b' ',*args[2:])

    def test_recovery_contract(self):
        sql=b'begin;\nselect 1;\ncommit;\n'
        args=(sql,hashlib.sha256(sql).hexdigest(),'1234567890123456789','postgres')
        for apply in (False,True):
            out=render('schedule',*args,apply,True)
            self.assertIn('has_function_privilege',out)
            self.assertIn('has_table_privilege',out)
            self.assertLess(out.index('select 1;'),out.index('minute_cursor'))
            self.assertTrue(out.endswith('commit;\n' if apply else 'rollback;\n'))
        with self.assertRaises(ValueError):
            render('migrate',*args,require_recovery=True)
