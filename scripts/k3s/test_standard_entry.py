import copy
import json
import unittest

import standard_entry as entry


def project():
    def node(n):
        return dict(name='node'+str(n), ip='10.0.0.'+str(n), uid='node-uid-'+str(n))
    layout = dict(db=node(1), replicas=[node(2)], witness=node(3), starterRole='mixed')
    return dict(name='shop',namespace='sbi-shop',operation='a'*32,
                evolution=dict(phase='complete',ha=dict(identity=layout)))


class TestEntry(unittest.TestCase):
    def setUp(self):
        self.record = project()
        self.config = dict(image='haproxy:3.0', api_host='api.test')
        self.items = {}
        self.paired = True
        self.writes = 0

    def call(self, action, ref, *args, body=None):
        if action=='get':
            if ref.startswith('--raw='):
                if not self.paired:
                    raise ValueError('unpaired')
                return b'paired'
            return json.dumps(self.items[ref]).encode() if ref in self.items else b''
        self.assertEqual(action, 'create')
        obj = json.loads(body)
        key = obj['kind'].lower()+'/'+obj['metadata']['name']
        self.assertNotIn(key, self.items)
        if obj['kind']=='Service':
            obj['spec']['clusterIP']='10.43.0.5'
        self.items[key]=obj
        self.writes+=1

    def deploy(self, preview=False):
        return entry.deploy(self.call,self.record,preview=preview,**self.config)

    def status(self):
        return entry.status(self.call,self.record)['phase']

    def test_health_gates_and_safe_resume(self):
        self.assertEqual(self.status(),'absent')
        self.deploy(preview=True)
        self.assertFalse(self.items)
        self.deploy()
        self.assertEqual(list(self.items)[0],'service/shop-entry-c')
        self.assertEqual(self.status(),'starting')
        self.assertFalse(self.deploy()['changed'])
        self.assertEqual(self.writes,8)
        for slot in 'ab':
            self.items['deployment/shop-entry-'+slot]['status']=dict(readyReplicas=1)
        self.assertEqual(self.status(),'starting')
        self.items['deployment/shop-entry-c']['status']=dict(readyReplicas=1)
        self.assertEqual(self.status(),'ready')
        self.paired=False
        self.assertEqual(self.status(),'degraded')
        del self.items['configmap/shop-entry-b']
        self.deploy()
        self.assertEqual(self.writes,9)

    def test_preflight_foreign_or_drifted_resource_blocks_all_writes(self):
        self.deploy()
        del self.items['service/shop-entry-c']
        svc = self.items['service/shop-entry']
        for op in ('b'*32, None):
            svc['metadata']['annotations'][entry.OWNER]=op
            with self.assertRaises(ValueError):
                self.deploy()
        svc['metadata']['annotations'][entry.OWNER]='a'*32
        svc['spec']['type']='NodePort'
        with self.assertRaises(ValueError):
            self.deploy()
        self.assertEqual(self.writes,8)

    def test_tcp_only_and_witness_separation(self):
        self.deploy()
        for slot in 'abc':
            cfg=self.items['configmap/shop-entry-'+slot]['data']['haproxy.cfg']
            self.assertIn('retries 0',cfg)
            self.assertIn('http-check expect status 401',cfg)
            self.assertEqual('SHOP_ENTRY_C_SERVICE_HOST' in cfg, slot!='c')
            self.assertNotIn('10.0.0.3:443',cfg)
            self.assertNotIn('3000',cfg)
            pod=self.items['deployment/shop-entry-'+slot]['spec']['template']['spec']
            self.assertEqual('tolerations' in pod, slot=='c')
            self.assertFalse(pod['automountServiceAccountToken'])

    def test_refuse_missing_voter_and_unsafe_source(self):
        for value in (None,'api\nbackend','-foo','api..test','127.0.0.1:3000'):
            with self.assertRaises(ValueError):
                entry.render(project(), 'haproxy:3.0', value)
        for field,value in [('starterRole','standby'), ('witness',None), ('replicas',[])]:
            record=project()
            record['evolution']['ha']['identity'][field]=value
            with self.assertRaises(ValueError):
                entry.render(record, **self.config)
        for addr in ('127.0.0.1','8.8.8.8','10.0.0.2'):
            record=project()
            record['evolution']['ha']['identity']['db']['ip']=addr
            with self.assertRaises(ValueError):
                entry.render(record, **self.config)

    def test_deployment_drift_rejected_even_when_signed_fields_left_in_place(self):
        self.deploy()
        pod = self.items['deployment/shop-entry-b']['spec']['template']['spec']
        for key,value in [('hostNetwork',True),('automountServiceAccountToken',True)]:
            previous=copy.deepcopy(pod)
            pod[key]=value
            with self.assertRaises(ValueError):
                self.deploy()
            pod.clear()
            pod.update(previous)
        pod['containers'][0]['command']=['false']
        with self.assertRaises(ValueError):
            self.deploy()

    def test_stalled_deployment_retry_is_pinned_and_rate_limited(self):
        self.deploy()
        item = self.items['deployment/shop-entry-a']
        item['metadata'].update(creationTimestamp='2001-01-01T00:00:00Z',resourceVersion='42')
        self.assertEqual(self.status(),'degraded')
        def call(action,ref,*args,**kw):
            if action=='patch':
                self.assertEqual(ref,'deployment/shop-entry-a')
                patch=json.loads(args[-1])
                self.assertEqual(patch['metadata']['resourceVersion'],'42')
                item['spec']['template']['metadata']['annotations'].update(
                    patch['spec']['template']['metadata']['annotations'])
            else:
                return self.call(action,ref,*args,**kw)
        self.assertTrue(entry.deploy(call,self.record,**self.config)['changed'])
        self.assertFalse(entry.deploy(call,self.record,**self.config)['changed'])
