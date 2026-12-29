import json
import unittest
from unittest.mock import patch

import standard_cache as cache
import standard_gateway as gateway
import test_standard_gateway


class Cache(unittest.TestCase):
    def setUp(self):
        self.fixture=test_standard_gateway.Gateway()
        self.fixture.setUp()
        self.addCleanup(self.fixture.doCleanups)
        self.redis=dict(secret='shop-redis',master='sbi',servers=['10.0.0.1:6379','10.0.0.2:6379'],
                        sentinels=['10.0.0.%d:26379'%i for i in (1,2,3)])
        self.policy=dict(table='products',redis=self.redis)

    def test_opt_in_and_remove(self):
        f=self.fixture
        f.deploy()
        def apply():
            return gateway.deploy(f.call,f.r,api_host='shop.test',cache=self.policy)
        self.assertTrue(apply()['changed'])
        self.assertFalse(apply()['changed'])
        for slot in 'ab':
            spec=f.items['deployment/shop-gateway-'+slot]['spec']['template']['spec']
            self.assertEqual([c['name'] for c in spec['containers']],['gateway','read-cache'])
            agent=spec['containers'][1]
            self.assertNotIn('volumeMounts',agent)
            self.assertNotIn(f.keys[0],json.dumps(agent))
            self.assertIn('127.0.0.1:8080',json.dumps(agent))
        self.assertTrue(f.deploy()['changed'])
        self.assertFalse(f.deploy()['changed'])

    def test_binding_only(self):
        for name in ['public.t','products;drop','sbi_cache_version','pg_catalog','x\n','rpc','a'*64,None,True]:
            with self.assertRaises(ValueError):
                cache.sql(self.fixture.r,name)
        sql=cache.sql(self.fixture.r,'products')
        self.assertIn('ENABLE ALWAYS TRIGGER',sql)
        self.assertIn('NOT pg_is_in_recovery()',sql)
        self.assertNotIn('DISABLE ROW LEVEL SECURITY',sql)

    def test_reload_once(self):
        f=self.fixture
        f.r['evolution']['ha']['database']={'failover':dict(phase='watch',armed=True,primary='shop-pg')}
        dep=dict(metadata=dict(resourceVersion='2'),spec=dict(template=dict(metadata={})))
        with patch.object(gateway,'owned',return_value=dep),patch.object(cache.core_pg,'sql'):
            calls=[]
            def call(*args,**kw):
                calls.append(args[0])
                if args[0]=='patch':
                    dep['spec']=json.loads(args[-1])['spec']
            cache.install(call,f.r,'products')
            cache.install(call,f.r,'products')
            self.assertEqual(calls,['patch','rollout','rollout'])
