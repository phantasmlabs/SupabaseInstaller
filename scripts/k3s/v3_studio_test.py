import json
import unittest
from unittest.mock import patch
from types import SimpleNamespace

import v3_studio as studio


class StudioTest(unittest.TestCase):
    def setUp(self):
        self.binding = dict(name='shop',namespace='sbi-shop',operation='a'*32,cluster='cluster-uid',
                            api='https://api.shop.test')
        self.args = ['node-a','10.1.2.3']
        self.dep = studio.deployment(self.binding,*self.args)

    def test_private_and_no_secret_values(self):
        pod = self.dep['spec']['template']['spec']
        self.assertFalse(pod['automountServiceAccountToken'])
        self.assertNotIn('hostNetwork',pod)
        self.assertEqual(pod['hostAliases'],[dict(ip='10.1.2.3',hostnames=['api.shop.test'])])
        meta,web = pod['containers']
        for c,key in [(meta,'PG_META_HOST'),(web,'NITRO_HOST')]:
            self.assertNotIn('ports',c)
            values = {e['name']: e for e in c['env']}
            self.assertEqual(values[key]['value'],'127.0.0.1')
            for field,value in values.items():
                if field.endswith(('PASSWORD','KEY','SECRET')):
                    self.assertIn('secretKeyRef',value['valueFrom'])
        self.assertIn('listen 127.0.0.1:18092;',studio.NGINX)
        self.assertIn('auth_request /_manager_session;',studio.NGINX)
        self.assertIn('/api/host/studio-session;',studio.NGINX)
        self.assertNotIn('/api/session;',studio.NGINX)

    def test_bad_binding(self):
        for field,value in [('api','http://api.shop.test'),('name','../shop'),('operation','wrong')]:
            with self.assertRaises(ValueError):
                studio.deployment(dict(self.binding,**{field:value}),*self.args)
        with self.assertRaises(ValueError):
            studio.deployment(self.binding,'node-a','8.8.8.8')

    def test_foreign_cluster_no_writes(self):
        with patch.object(studio.subprocess,'run',return_value=SimpleNamespace(
                stdout=json.dumps(dict(metadata=dict(uid='other'))).encode())) as run:
            with self.assertRaisesRegex(ValueError,'cluster changed'):
                studio.apply(self.binding,self.dep,*self.args,'kubectl')
            self.assertEqual(run.call_count,1)
            self.assertIn('get',run.call_args.args[0])
