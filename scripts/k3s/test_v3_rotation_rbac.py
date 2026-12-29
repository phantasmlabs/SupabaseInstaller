import json
import unittest
from unittest.mock import Mock
import v3_rotation_rbac as r


class RbacTest(unittest.TestCase):
    def setUp(self):
        self.b = dict(operation='a'*32, namespace='sbi-shop', name='shop', cluster='x')

    def objects(self, scope, pod='shop-pg-abc'):
        return {o['kind']:o for o in r.resources(self.b,scope,'node',pod)}

    def test_bound_roles(self):
        ids = set()
        for scope in r.SCOPES:
            objs = self.objects(scope)
            ids.add(objs['ServiceAccount']['metadata']['name'])
            self.assertFalse(objs['ServiceAccount']['automountServiceAccountToken'])
            for rule in objs['ClusterRole']['rules']:
                self.assertEqual(rule['verbs'],['get'])
                self.assertTrue(rule['resourceNames'])
            rules = {x['resources'][0]:x for x in objs['Role']['rules'] if 'patch' in x['verbs']}
            names = r.AUTH if scope=='auth-keys' else ['studio','realtime']
            self.assertCountEqual(rules['deployments']['resourceNames'],['shop-'+n for n in names])
            execs = [x for x in objs['Role']['rules'] if 'pods/exec' in x['resources']]
            self.assertEqual([x['resourceNames'] for x in execs],[['shop-pg-abc']] if scope=='rotation' else [])
        self.assertEqual(len(ids),2)

    def test_pod_change(self):
        old = self.objects('rotation')['Role']
        old['metadata']['resourceVersion']='123'
        call = Mock(return_value=json.dumps(old).encode())
        r.sync(call,self.objects('rotation','shop-pg-new')['Role'],False)
        self.assertEqual(call.call_args.args[0],'replace')
        desired = json.loads(call.call_args.kwargs['body'])
        self.assertEqual(desired['rules'][-1]['resourceNames'],['shop-pg-new'])
        self.assertEqual(desired['metadata']['resourceVersion'],'123')

    def test_foreign(self):
        old = self.objects('rotation')['Role']
        old['metadata']['annotations'][r.OWNER]='b'*32
        call = Mock(return_value=json.dumps(old).encode())
        with self.assertRaises(ValueError):
            r.sync(call,self.objects('rotation')['Role'],True)
        self.assertEqual(call.call_count,1)

    def test_missing(self):
        call = Mock(return_value=b'')
        with self.assertRaises(ValueError):
            r.sync(call,self.objects('auth-keys')['Role'],False)
        self.assertEqual(call.call_count,1)

    def test_kubeconfig(self):
        obj=r.kubeconfig(self.b,'https://127.0.0.1:6443','CA','TOKEN')
        self.assertEqual(obj['users'][0]['user'],dict(token='TOKEN'))
        self.assertEqual(obj['contexts'][0]['context']['namespace'],'sbi-shop')
        with self.assertRaises(ValueError):
            r.kubeconfig(self.b,'http://remote','CA','TOKEN')
