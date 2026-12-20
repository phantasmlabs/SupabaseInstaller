import json
import unittest
from unittest.mock import patch,Mock

import v3_database_probe as p
import v3_pool


class TestProbe(unittest.TestCase):
    def setUp(self):
        self.pg = dict(maxConnections='100',sharedBuffers='32MB',system='123',restartRequired=False)
        self.data = {k:('postgres://'+user+':'+'e'*64+'@localhost/postgres').encode()
                     for user,k in v3_pool.ROLES.items()}
        self.pod=dict(containers=[],volumes=[])
        v3_pool.attach(self.pod,'shop','sbi-shop',self.data)
        self.dep=dict(metadata=dict(uid='pg',generation=1),status=dict(observedGeneration=1,readyReplicas=1,
                      updatedReplicas=1,availableReplicas=1,replicas=1),spec=dict(template=dict(spec=self.pod)))
        self.binding=dict(name='shop',namespace='sbi-shop',operation='a',cluster='abc')
        self.record=dict(self.binding,identity=dict(cluster='abc'))

    def read(self):
        writer=dict(primary='shop-pg',system='123',uid='pg')
        with patch.object(p.v3_evolve,'_guard',return_value=(writer,self.data)), \
             patch.object(p.v3_evolve,'_get',return_value=self.dep), \
             patch.object(p.core_pg,'sql',return_value=json.dumps(self.pg)) as sql:
            result=p.probe(Mock(),self.binding,self.record)
            self.assertEqual(sql.call_args.args[-1],p.QUERY)
            return result

    def test_whitelist(self):
        self.assertEqual(self.read(),dict(maxConnections='100',sharedBuffers='32MB',
                                          poolSize='16',maxClientConnections='256'))

    def test_refuse_stale(self):
        baseline = dict(self.pg)
        for edit in (dict(restartRequired=True),dict(system='321'),dict(sharedBuffers='private')):
            with self.subTest(edit=edit),self.assertRaises(ValueError):
                self.pg=dict(baseline,**edit)
                self.read()
        self.setUp()
        self.dep['status']['updatedReplicas']=0
        with self.assertRaises(ValueError):
            self.read()

    def test_pool_binding(self):
        self.pod['volumes'][0]['secret']['secretName']='other-pg-keys'
        with self.assertRaises(ValueError):
            self.read()
        self.setUp()
        self.data['pool.ini']+=b'\n[other]\nsecret=private\n'
        with self.assertRaises(ValueError):
            self.read()

    def test_foreign(self):
        self.binding['cluster']='different'
        with self.assertRaises(ValueError):
            self.read()
